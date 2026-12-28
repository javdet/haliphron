package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/githubapp"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// A run's git tokens: what the lease carries, what a refresh hands back, and
// what is revoked when the run is over.
//
// Two kinds. A token an operator stored (StoredGitToken) is handed out as it
// is, one per host, and never expires or refreshes. A GitHub App token is
// minted for the run: one per (host, owner) — an installation is one owner —
// for the run's repositories of that owner, with contents and pull requests
// and nothing else, for an hour. The lease carries the first; the pod asks
// its controller for the next before that one ends (Cluster API §10b), for as
// long as the run lives, a session's idle hours included. When the run ends,
// or its lease goes to another epoch, the revocation pass revokes what is
// still live.

// GitCredentialError is a lease the backend could not give its git token.
// Permanent is a refusal no repeat changes — the App is not installed on the
// repository's owner, or not given the repository — and fails the run; the
// rest leave the lease to its ack deadline, which returns it to the queue.
type GitCredentialError struct {
	Permanent bool
	Err       error
}

func (e *GitCredentialError) Error() string { return "git credential: " + e.Err.Error() }
func (e *GitCredentialError) Unwrap() error { return e.Err }

// gitTokenRevokeGrace is how long a token replaced by a fresher one of the
// same scope stays usable: a clone or a push that started on it finishes.
const gitTokenRevokeGrace = 15 * time.Minute

// localRetryGrace is how long a run that failed with a class its controller
// retries on its own keeps its per-run MCP token. It is longer than any pause
// between two attempts, five minutes at most, and the same as for git tokens:
// both sit in the one Secret the next attempt starts with.
const localRetryGrace = gitTokenRevokeGrace

// gitTokenKeep is how long a minted token's row outlives its expiry, as the
// record of which repositories a run could open.
const gitTokenKeep = 30 * 24 * time.Hour

// leaseRef is what materials need to know about the lease they equip.
type leaseRef struct {
	cluster runv1.ULID
	epoch   int64
}

// gitTarget is one repository a run's token must open.
type gitTarget struct {
	url      string
	provider runv1.GitProvider
	primary  bool
}

// appGroup is the repositories of one owner on the App's host: one token.
type appGroup struct {
	scope, host, owner string
	repos              []string
	primary            bool
}

// gitTokens puts the run's git credentials into secrets: SecretKeyGitToken
// for the working repository (or the marketplace of a run without one), and
// SecretKeyGitTokens, one entry per scope, for a run with extraRepos or with
// any token that expires.
//
// Stored tokens are resolved one per host rather than per repository: git asks
// the credential helper by host, so two tokens for one host could not both be
// offered. App tokens are per owner, and the pod asks with the path to tell
// them apart.
func (s *Service) gitTokens(ctx context.Context, lease leaseRef, runID runv1.ULID, spec runv1.RenderedRunSpec,
	role *run.Role, secrets map[string]string) error {

	app, err := s.gitHubApp(ctx)
	if err != nil {
		return &GitCredentialError{Err: err}
	}

	targets := gitTargets(spec, role)
	if len(targets) == 0 {
		return nil
	}

	var (
		groups []*appGroup
		byKey  = map[string]*appGroup{}
		stored []gitTarget
	)
	for _, t := range targets {
		if g := appGroupFor(app, t); g != nil {
			if existing, ok := byKey[g.scope]; ok {
				existing.repos = appendUnique(existing.repos, g.repos[0])
				existing.primary = existing.primary || t.primary
				continue
			}
			g.primary = t.primary
			byKey[g.scope] = g
			groups = append(groups, g)
			continue
		}
		stored = append(stored, t)
	}
	// A private plugin catalogue of an owner the run already has a token for
	// rides in that token, read with the run's contents permission. One of an
	// owner the run has no repository of gets nothing, as before: the pod
	// clones it without a token.
	if spec.Repo.URL != "" && app != nil && role != nil && role.Plugins != nil {
		for _, m := range role.Plugins.Marketplaces {
			g := appGroupFor(app, gitTarget{url: marketplaceURL(m.URL), provider: runv1.GitProviderGitHub})
			if g == nil {
				continue
			}
			if existing, ok := byKey[g.scope]; ok {
				existing.repos = appendUnique(existing.repos, g.repos[0])
			}
		}
	}

	hosts := runv1.GitHostTokens{}
	if err := s.storedGitTokens(ctx, runID, spec, stored, secrets, hosts); err != nil {
		return err
	}
	minted, err := s.mintAppTokens(ctx, lease, runID, spec, app, groups, secrets, hosts)
	if err != nil {
		return err
	}

	if len(hosts) == 0 || (len(spec.ExtraRepos) == 0 && !minted) {
		return nil
	}
	encoded, err := json.Marshal(hosts)
	if err != nil {
		return fmt.Errorf("render git tokens for %s: %w", runID, err)
	}
	secrets[runv1.SecretKeyGitTokens] = string(encoded)
	return nil
}

// gitTargets are the repositories a run clones with a token: the working one
// and its extras, or — for a run with no repository whose role installs
// plugins — the first plugin catalogue, which the pod binds the token to and
// nothing else.
func gitTargets(spec runv1.RenderedRunSpec, role *run.Role) []gitTarget {
	if spec.Repo.URL == "" {
		target := gitTokenTarget(spec, role)
		if target == "" {
			return nil
		}
		return []gitTarget{{url: target, provider: run.ProviderFor(target), primary: true}}
	}
	out := []gitTarget{{url: spec.Repo.URL, provider: providerOr(spec.Repo.Provider, spec.Repo.URL), primary: true}}
	for _, extra := range spec.ExtraRepos {
		out = append(out, gitTarget{url: extra.URL, provider: providerOr(extra.Provider, extra.URL)})
	}
	return out
}

func providerOr(p runv1.GitProvider, url string) runv1.GitProvider {
	if p == "" {
		return run.ProviderFor(url)
	}
	return p
}

// marketplaceURL is a plugin source as a URL: owner/repo is GitHub's
// shorthand, as the pod reads it.
func marketplaceURL(source string) string {
	if strings.HasPrefix(source, "https://") {
		return source
	}
	return "https://github.com/" + source
}

// appGroupFor is the App group a repository belongs to; nil when the App does
// not mint for it.
func appGroupFor(app *githubapp.App, t gitTarget) *appGroup {
	if app == nil || t.provider != runv1.GitProviderGitHub {
		return nil
	}
	parsed, err := url.Parse(strings.TrimSpace(t.url))
	if err != nil || !strings.EqualFold(parsed.Host, app.Host()) {
		return nil
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return nil
	}
	name := strings.TrimSuffix(parts[1], ".git")
	return &appGroup{
		scope: runv1.GitScope(parsed.Host, parts[0]),
		host:  parsed.Host, owner: parts[0], repos: []string{name},
	}
}

func appendUnique(list []string, v string) []string {
	for _, have := range list {
		if strings.EqualFold(have, v) {
			return list
		}
	}
	return append(list, v)
}

// storedGitTokens resolves the stored token of every host the App does not
// mint for, as the phase 1 path always has.
func (s *Service) storedGitTokens(ctx context.Context, runID runv1.ULID, spec runv1.RenderedRunSpec,
	targets []gitTarget, secrets map[string]string, hosts runv1.GitHostTokens) error {
	if s.git == nil {
		return nil
	}
	ttl := time.Duration(runSeconds(spec)) * time.Second * 2
	minted := map[string]bool{}
	for _, t := range targets {
		host := repoHost(t.url)
		if t.primary {
			token, err := s.git.MintToken(ctx, t.url, t.provider, ttl)
			if err != nil {
				return fmt.Errorf("mint git token for %s: %w", runID, err)
			}
			if token == "" {
				continue
			}
			secrets[runv1.SecretKeyGitToken] = token
			if host != "" && spec.Repo.URL != "" {
				hosts[host] = runv1.GitHostToken{Provider: t.provider, Token: token}
				minted[host] = true
			}
			continue
		}
		if host == "" || minted[host] {
			continue
		}
		minted[host] = true
		token, err := s.git.MintToken(ctx, t.url, t.provider, ttl)
		if err != nil {
			return fmt.Errorf("mint git token for %s on %s: %w", runID, host, err)
		}
		if token != "" {
			hosts[host] = runv1.GitHostToken{Provider: t.provider, Token: token}
		}
	}
	return nil
}

// mintAppTokens mints one App token per group and records each. It reports
// whether any token was minted.
func (s *Service) mintAppTokens(ctx context.Context, lease leaseRef, runID runv1.ULID, spec runv1.RenderedRunSpec,
	app *githubapp.App, groups []*appGroup, secrets map[string]string, hosts runv1.GitHostTokens) (bool, error) {

	if len(groups) == 0 {
		return false, nil
	}
	write := spec.Repo.URL != ""
	perms := app.Permissions(write)
	minted := false
	for _, g := range groups {
		token, err := app.Mint(ctx, g.owner, g.repos, perms)
		if errors.Is(err, githubapp.ErrNotInstalled) && !g.primary {
			// An extra repository or a catalogue of an owner the App is not
			// installed on: a public one clones without a token, and a push
			// to it fails at the push with git's own words. Only the working
			// repository is worth failing the run over.
			s.log.Warn("the GitHub App is not installed on an owner of the run's repositories; "+
				"they are cloned without a token", "run", runID, "scope", g.scope)
			continue
		}
		if err != nil {
			return minted, &GitCredentialError{Permanent: githubapp.IsPermanent(err), Err: err}
		}
		if _, err := s.store.RecordGitToken(ctx, store.GitToken{
			RunID: runID, Epoch: lease.epoch, Scope: g.scope, Kind: store.GitTokenKindGitHubApp,
			Host: app.Host(), InstallationID: token.InstallationID,
			Repositories: orRequested(token.Repositories, g.repos), Permissions: orPerms(token.Permissions, perms),
			ExpiresAt: token.ExpiresAt, Value: token.Value,
		}, lease.cluster); err != nil {
			// Unrecorded is unrevocable: take it back now rather than hand it
			// out and lose track of it.
			if rerr := app.Revoke(ctx, token.Value); rerr != nil {
				s.log.Error("a minted git token could not be recorded or revoked; it expires on its own",
					"run", runID, "scope", g.scope, "expiresAt", token.ExpiresAt, "error", rerr)
			}
			if errors.Is(err, store.ErrNoKEK) {
				return minted, &GitCredentialError{Permanent: true, Err: err}
			}
			return minted, err
		}
		minted = true
		expires := token.ExpiresAt.UTC()
		entry := runv1.GitHostToken{Provider: runv1.GitProviderGitHub, Token: token.Value, ExpiresAt: &expires}
		hosts[g.scope] = entry
		if g.primary {
			secrets[runv1.SecretKeyGitToken] = token.Value
		}
		// The plain host as well, for an image that predates owner scopes:
		// it looks up by host, and the working repository's token is the
		// one it should find there.
		if _, ok := hosts[g.host]; !ok || g.primary {
			hosts[g.host] = entry
		}
	}
	return minted, nil
}

func orRequested(got, asked []string) []string {
	if len(got) > 0 {
		return got
	}
	return asked
}

func orPerms(got, asked map[string]string) map[string]string {
	if len(got) > 0 {
		return got
	}
	return asked
}

// LeaseGitCredential is the controller relaying a pod's request for a fresh
// token of one scope. It hands back the newest token of that scope when it has
// more than the refresh margin left, so a burst of git commands mints once,
// and mints the next one otherwise — for the same repositories and the same
// permissions as the token it replaces, never more.
func (s *Service) LeaseGitCredential(ctx context.Context, cluster store.Cluster, runID runv1.ULID,
	epoch int64, scope string) (clusterv1.LeaseGitCredentialResponse, error) {

	current, err := s.store.VerifyOwnership(ctx, runID, cluster.ID, epoch)
	if err != nil {
		return clusterv1.LeaseGitCredentialResponse{}, s.problemFor(runID, err)
	}
	if isTerminal(current.Status) {
		return clusterv1.LeaseGitCredentialResponse{}, &clusterv1.Problem{
			Title: "the run is over; it gets no more git tokens", Status: http.StatusConflict,
			Code: clusterv1.CodeRunTerminal, Action: clusterv1.ActionFatal, RunID: runID,
			CurrentStatus: current.Status,
		}
	}
	latest, err := s.store.LatestGitToken(ctx, runID, epoch, scope)
	if errors.Is(err, store.ErrNotFound) {
		return clusterv1.LeaseGitCredentialResponse{}, &clusterv1.Problem{
			Title: "this run was minted no refreshable token for that scope", Status: http.StatusNotFound,
			Code: clusterv1.CodeGitScopeUnknown, Action: clusterv1.ActionFatal, RunID: runID,
		}
	}
	if err != nil {
		return clusterv1.LeaseGitCredentialResponse{}, err
	}
	now := s.now()
	if latest.Value != "" && latest.ExpiresAt.After(now.Add(runv1.GitCredentialRefreshMargin)) {
		return gitCredentialResponse(runID, scope, latest.Value, latest.ExpiresAt), nil
	}

	unavailable := func(permanent bool, detail string) error {
		p := &clusterv1.Problem{
			Title: "no git token could be minted", Detail: detail, Status: http.StatusServiceUnavailable,
			Code: clusterv1.CodeGitCredentialUnavailable, Action: clusterv1.ActionRetry, RunID: runID,
		}
		if permanent {
			p.Status, p.Action = http.StatusUnprocessableEntity, clusterv1.ActionFatal
		}
		return p
	}
	app, err := s.gitHubApp(ctx)
	if err != nil {
		return clusterv1.LeaseGitCredentialResponse{}, unavailable(false, err.Error())
	}
	if app == nil || !strings.EqualFold(app.Host(), latest.Host) {
		return clusterv1.LeaseGitCredentialResponse{}, unavailable(true,
			"the GitHub App that minted this run's token is no longer configured")
	}
	host, owner, _ := runv1.ParseGitScope(scope)
	// Only the repositories the list of allowed repositories still allows: a
	// list narrowed while the run works stops its access at the next refresh
	// rather than at the end of a session hours away. Never wider than the
	// token it replaces.
	policy, err := s.repoPolicy(ctx)
	if err != nil {
		return clusterv1.LeaseGitCredentialResponse{}, unavailable(false, "the list of allowed repositories could not be read")
	}
	repos := allowedRepositories(policy, host, owner, latest.Repositories)
	if len(repos) == 0 {
		s.log.Warn("a git token was not refreshed: none of its repositories is on the list of allowed repositories",
			"run", runID, "scope", scope)
		return clusterv1.LeaseGitCredentialResponse{}, unavailable(true,
			"none of this token's repositories is on the installation's list of allowed repositories")
	}
	token, err := app.Mint(ctx, owner, repos, latest.Permissions)
	if err != nil {
		s.log.Warn("a git token could not be refreshed", "run", runID, "scope", scope, "error", err)
		return clusterv1.LeaseGitCredentialResponse{}, unavailable(githubapp.IsPermanent(err), err.Error())
	}
	if _, err := s.store.RecordGitToken(ctx, store.GitToken{
		RunID: runID, Epoch: epoch, Scope: scope, Kind: latest.Kind, Host: latest.Host,
		InstallationID: token.InstallationID, Repositories: orRequested(token.Repositories, repos),
		Permissions: orPerms(token.Permissions, latest.Permissions), ExpiresAt: token.ExpiresAt, Value: token.Value,
	}, cluster.ID); err != nil {
		if rerr := app.Revoke(ctx, token.Value); rerr != nil {
			s.log.Error("a refreshed git token could not be recorded or revoked; it expires on its own",
				"run", runID, "scope", scope, "error", rerr)
		}
		return clusterv1.LeaseGitCredentialResponse{}, err
	}
	s.log.Info("git token refreshed", "run", runID, "epoch", epoch, "scope", scope,
		"expiresAt", token.ExpiresAt.UTC())
	return gitCredentialResponse(runID, scope, token.Value, token.ExpiresAt), nil
}

// allowedRepositories are the repositories of one owner's token that the list
// allows, in their order. With the list off, all of them.
func allowedRepositories(policy run.RepoPolicy, host, owner string, repos []string) []string {
	if !policy.Enabled {
		return repos
	}
	out := make([]string, 0, len(repos))
	for _, name := range repos {
		if policy.Allows("https://" + host + "/" + owner + "/" + name) {
			out = append(out, name)
		}
	}
	return out
}

func gitCredentialResponse(runID runv1.ULID, scope, token string, expires time.Time) clusterv1.LeaseGitCredentialResponse {
	return clusterv1.LeaseGitCredentialResponse{RunID: runID,
		GitCredential: runv1.GitCredential{Scope: scope, Token: token, ExpiresAt: expires.UTC()}}
}

// RevokeGitTokens is one revocation pass: every token still held that no pod
// should be using is revoked, and the values of expired ones are erased. A
// revocation that fails is tried again on the next pass, until the token
// expires on its own. It returns how many were revoked.
func (s *Service) RevokeGitTokens(ctx context.Context) (int, error) {
	tokens, err := s.store.RevocableGitTokens(ctx, gitTokenRevokeGrace, 100)
	if err != nil {
		return 0, err
	}
	revoked := 0
	for _, t := range tokens {
		if err := githubapp.RevokeToken(ctx, t.Host, t.Value, s.githubApp.opts...); err != nil {
			s.log.Warn("a git token could not be revoked; it is tried again, and expires on its own",
				"run", t.RunID, "scope", t.Scope, "expiresAt", t.ExpiresAt, "error", err)
			continue
		}
		if err := s.store.MarkGitTokenRevoked(ctx, t, "no longer in use"); err != nil {
			return revoked, err
		}
		revoked++
	}
	if _, _, err := s.store.EraseExpiredGitTokens(ctx, gitTokenKeep); err != nil {
		return revoked, err
	}
	return revoked, nil
}

// RunGitTokenRevoker runs RevokeGitTokens every interval. Every replica runs
// it: two revocations of one token are harmless.
func (s *Service) RunGitTokenRevoker(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if n, err := s.RevokeGitTokens(ctx); err != nil && !ctxDone(ctx) {
				s.log.Error("git token revocation failed", "error", err)
			} else if n > 0 {
				s.log.Info("git tokens revoked", "count", n)
			}
		}
	}
}

// inspectionToken is the token a marketplace read uses: with an App on the
// source's host, a read-only token for that one repository, revoked once the
// read is done; otherwise the stored token. release is never nil.
func (s *Service) inspectionToken(ctx context.Context, source string, provider runv1.GitProvider) (string, func()) {
	noop := func() {}
	app, err := s.gitHubApp(ctx)
	if err != nil {
		s.log.Warn("inspecting a marketplace without a git token", "url", source, "err", err)
		return "", noop
	}
	if g := appGroupFor(app, gitTarget{url: marketplaceURL(source), provider: provider}); g != nil {
		token, err := app.Mint(ctx, g.owner, g.repos, app.Permissions(false))
		if err != nil {
			s.log.Warn("inspecting a marketplace without a git token", "url", source, "err", err)
			return "", noop
		}
		return token.Value, func() {
			if err := app.Revoke(context.WithoutCancel(ctx), token.Value); err != nil {
				s.log.Warn("an inspection token could not be revoked; it expires within the hour", "err", err)
			}
		}
	}
	if s.git == nil {
		return "", noop
	}
	token, err := s.git.MintToken(ctx, source, provider, 0)
	if err != nil {
		s.log.Warn("inspecting a marketplace without a git token", "url", source, "err", err)
		return "", noop
	}
	return token, noop
}
