package entrypoint

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Git tokens that expire (agent runtime contract §12, "Tokens that expire").
//
// A GitHub App token lives an hour, and a run — a session above all, whose pod
// waits for the person between turns — may live for many. The credential
// helper stays what it was: a shell script that reads the token from a file
// each time git asks. What changes is who keeps the file current. This
// process lives as long as the pod does, so it watches every token that
// expires and, a margin before it does, asks the controller for the next one
// and replaces the file. Nothing the agent does has to know.
//
// A refresh that fails is tried again shortly, until the token is gone; the
// file keeps the token it had, so a controller or backend that is briefly away
// costs nothing, and one that stays away past the expiry costs the git
// commands after it, which fail with git's own words and are retried as the
// git class is.

// gitCredential is one scope the helper answers: the file it reads, and —
// for a token that expires — when, and the token in hand.
type gitCredential struct {
	scope    string
	host     string
	owner    string
	provider runv1.GitProvider
	path     string

	mu      sync.Mutex
	token   string
	expires *time.Time
}

// gitCredentials are the run's scopes, as the helper was written for them.
type gitCredentials struct {
	list []*gitCredential
}

// lookup is the credential git would be answered with for a repository URL:
// host/owner first, then host.
func (g *gitCredentials) lookup(repoURL string) *gitCredential {
	if g == nil {
		return nil
	}
	host, owner := runv1.RepoOwner(repoURL)
	var hostOnly *gitCredential
	for _, c := range g.list {
		if !strings.EqualFold(c.host, host) {
			continue
		}
		if c.owner == "" {
			hostOnly = c
			continue
		}
		if owner != "" && c.owner == owner {
			return c
		}
	}
	return hostOnly
}

// refreshable are the credentials that expire.
func (g *gitCredentials) refreshable() []*gitCredential {
	if g == nil {
		return nil
	}
	var out []*gitCredential
	for _, c := range g.list {
		c.mu.Lock()
		if c.expires != nil {
			out = append(out, c)
		}
		c.mu.Unlock()
	}
	return out
}

// expiring reports whether any of the scopes is a token that expires: one
// minted for this run rather than one an operator stored.
func (g *gitCredentials) expiring() bool { return len(g.refreshable()) > 0 }

// current is the token in hand.
func (c *gitCredential) current() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.token
}

// due reports whether the token should be replaced now, and when it will be.
func (c *gitCredential) due(now time.Time) (bool, time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.expires == nil {
		return false, time.Time{}
	}
	at := c.expires.Add(-runv1.GitCredentialRefreshMargin)
	return !now.Before(at), at
}

// gitTokenFile is where the helper reads a scope's token. Named after the
// scope so that the wrappers written for the agent can name it too.
func (r *Run) gitTokenFile(scope string) string {
	name := strings.NewReplacer("/", "_", ":", "_").Replace(scope)
	return filepath.Join(r.layout.RunPrivate, "git-tokens", name)
}

// writeTokenFile replaces a token file in one rename, so the helper reading it
// concurrently sees the old token or the new one and never half of either.
func writeTokenFile(path, token string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".token-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.WriteString(token); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o400); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// refreshGitCredential asks the controller for the next token of a scope and
// puts it in place: the file, the redactor, the token in hand.
func (r *Run) refreshGitCredential(ctx context.Context, c *gitCredential) error {
	if r.callback == nil {
		return fmt.Errorf("no controller to ask")
	}
	fresh, err := r.callback.GitCredential(ctx, c.scope)
	if err != nil {
		return err
	}
	if fresh.Token == "" {
		return fmt.Errorf("the controller answered without a token")
	}
	r.redactor.Add(fresh.Token)
	if err := writeTokenFile(c.path, fresh.Token); err != nil {
		return fmt.Errorf("writing %s: %w", c.path, err)
	}
	expires := fresh.ExpiresAt
	c.mu.Lock()
	changed := c.token != fresh.Token
	c.token, c.expires = fresh.Token, &expires
	c.mu.Unlock()
	if changed {
		r.logf("git token for %s refreshed; it expires at %s", c.scope, expires.UTC().Format(time.RFC3339))
	}
	return nil
}

// freshToken is the token for a repository the entrypoint is about to use,
// refreshed first when it is due: a clone in a session's later turn must not
// go out with a token that expired during the one before.
func (r *Run) freshToken(ctx context.Context, repoURL string) (string, bool) {
	c := r.gitCreds.lookup(repoURL)
	if c == nil {
		return "", false
	}
	if due, _ := c.due(r.clock()); due {
		reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		if err := r.refreshGitCredential(reqCtx, c); err != nil {
			r.logf("git token for %s could not be refreshed, using the one in hand: %s",
				c.scope, r.redactor.String(err.Error()))
		}
		cancel()
	}
	return c.current(), true
}

// gitRefreshRetry is how soon a failed refresh is tried again.
const gitRefreshRetry = 30 * time.Second

// startGitRefresher keeps every expiring token current until ctx ends. It
// returns at once when no token expires.
func (r *Run) startGitRefresher(ctx context.Context) {
	creds := r.gitCreds.refreshable()
	if len(creds) == 0 || r.callback == nil {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	r.stopGitRefresh = cancel
	go func() {
		retryAt := map[*gitCredential]time.Time{}
		for {
			now := r.clock()
			next := now.Add(time.Hour)
			for _, c := range creds {
				due, at := c.due(now)
				if retry, ok := retryAt[c]; ok && now.Before(retry) {
					due, at = false, retry
				}
				if due {
					reqCtx, cancelReq := context.WithTimeout(ctx, 20*time.Second)
					err := r.refreshGitCredential(reqCtx, c)
					cancelReq()
					if ctx.Err() != nil {
						return
					}
					if err != nil {
						r.logf("git token for %s could not be refreshed; trying again in %s: %s",
							c.scope, gitRefreshRetry, r.redactor.String(err.Error()))
						retryAt[c] = now.Add(gitRefreshRetry)
						at = retryAt[c]
					} else {
						delete(retryAt, c)
						_, at = c.due(now)
					}
				}
				if at.Before(next) {
					next = at
				}
			}
			wait := next.Sub(r.clock())
			if wait < time.Second {
				wait = time.Second
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
}

// GitCredential asks the controller for a fresh token of one scope.
func (c *Callback) GitCredential(ctx context.Context, scope string) (runv1.GitCredential, error) {
	q := url.Values{runv1.QueryRunID: {string(c.runID)}, runv1.QueryScope: {scope}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.base+runv1.CallbackPathGitCredential+"?"+q.Encode(), nil)
	if err != nil {
		return runv1.GitCredential{}, err
	}
	c.authorise(req, "")
	resp, err := c.client.Do(req)
	if err != nil {
		return runv1.GitCredential{}, fmt.Errorf("%s", c.redactor.String(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return runv1.GitCredential{}, fmt.Errorf("the controller answered %d", resp.StatusCode)
	}
	var out runv1.GitCredential
	if err := json.Unmarshal(body, &out); err != nil {
		return runv1.GitCredential{}, fmt.Errorf("the controller's answer is not a credential")
	}
	if out.Scope != "" && out.Scope != scope {
		return runv1.GitCredential{}, fmt.Errorf("the controller answered for another scope")
	}
	return out, nil
}

// agentGitAccess reports whether the agent is handed the run's git
// credential: the helper in its git configuration and wrappers for gh and
// glab. Every run with a repository and a token for it is: a branch, a commit,
// a push and a pull request are the agent's to make, and none of them can be
// made without it.
//
// Which token that is, is the operator's choice, made where the token is
// configured: one minted for this run, which opens its repositories only and
// expires within the hour, or a token the operator stored, which is as wide as
// the account that made it and never expires. The agent executes what the
// model decides, in a repository that may carry a prompt injection, so a
// stored token is one the agent can be talked into leaking.
//
// Decided from the mounted secrets rather than from the helper's scopes: the
// agent's environment, which carries the helper's configuration, is built
// before the helper is written.
func (r *Run) agentGitAccess() bool {
	if !r.cfg.HasRepo() {
		return false
	}
	if r.secrets.GitToken != "" {
		return true
	}
	for _, entry := range r.secrets.GitTokens {
		if entry.Token != "" {
			return true
		}
	}
	return false
}

// agentToolsDir holds the gh and glab wrappers of an agent with git access.
func (r *Run) agentToolsDir() string { return filepath.Join(r.layout.RunPrivate, "bin") }

// writeAgentGitTools writes gh and glab wrappers that read the working
// repository's token from its file each time they run, so a CLI started three
// hours into a session gets the token of the hour rather than the first one.
func (r *Run) writeAgentGitTools() error {
	c := r.gitCreds.lookup(r.cfg.RepoURL)
	if c == nil {
		return nil
	}
	dir := r.agentToolsDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return failWrap(runv1.ExitConfig, "LayoutUnwritable", err, "creating %s", dir)
	}
	tools := map[string]string{
		"gh":   "GH_TOKEN=\"$token\" GITHUB_TOKEN=\"$token\" exec /usr/local/bin/gh \"$@\"",
		"glab": "GITLAB_TOKEN=\"$token\" GL_TOKEN=\"$token\" exec /usr/local/bin/glab \"$@\"",
	}
	for name, line := range tools {
		script := "#!/bin/sh\n" +
			"# The run's token, read at every call: the file is replaced before the\n" +
			"# token in it expires.\n" +
			"token=$(cat '" + c.path + "' 2>/dev/null)\n" + line + "\n"
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
			return failWrap(runv1.ExitConfig, "LayoutUnwritable", err, "writing %s", path)
		}
	}
	return nil
}

// agentGitConfig is the agent's share of git configuration beyond
// safe.directory, as GIT_CONFIG_KEY/VALUE pairs: the helper, asked with the
// path so an owner's token answers only that owner.
func (r *Run) agentGitConfig() [][2]string {
	if !r.agentGitAccess() {
		return nil
	}
	return [][2]string{
		{"credential.helper", r.gitCredentialHelperPath()},
		{"credential.useHttpPath", "true"},
	}
}
