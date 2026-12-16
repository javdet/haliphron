package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/automagicops/haliphron/backend/githubapp"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// The GitHub App: where runs on its host get their git tokens from, in place
// of the token an operator stored.
//
// It comes from one of two places. The deployment's environment
// (HALIPHRON_GITHUB_APP_*), for an installation that puts the private key in
// place with a Vault agent or External Secrets — the backend does not resolve
// a vault:// reference itself. Or the API, which stores it as one managed
// secret, <git secret>-github-app, holding the configuration as JSON. The
// environment wins while it is set, and the UI shows it as read-only.
//
// A configured App is the mode of its host: every GitHub repository there gets
// an App token, and the stored git-token-github is not handed out for it. A
// repository whose owner has not installed the App fails its run with that
// reason rather than falling back to the wide token: the fallback would be the
// one thing an App was configured to stop.

// githubAppSuffix names the managed secret a stored App lives in.
const githubAppSuffix = "-github-app"

// githubAppSource resolves the App and keeps the client built from it, so
// that its JWT and its installation cache outlive one lease.
type githubAppSource struct {
	env  *githubapp.Config
	opts []githubapp.Option

	mu     sync.Mutex
	app    *githubapp.App
	digest string
}

func (g *githubAppSource) build(cfg githubapp.Config) (*githubapp.App, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.app != nil && g.digest == cfg.Fingerprint() {
		return g.app, nil
	}
	app, err := githubapp.New(cfg, g.opts...)
	if err != nil {
		return nil, err
	}
	g.app, g.digest = app, cfg.Fingerprint()
	return app, nil
}

// gitHubApp is the App in force, nil when there is none.
func (s *Service) gitHubApp(ctx context.Context) (*githubapp.App, error) {
	cfg, _, err := s.gitHubAppConfig(ctx)
	if err != nil || cfg == nil {
		return nil, err
	}
	return s.githubApp.build(*cfg)
}

// gitHubAppConfig is the configuration in force and where it came from:
// "environment" or "stored".
func (s *Service) gitHubAppConfig(ctx context.Context) (*githubapp.Config, string, error) {
	if s.githubApp.env != nil {
		return s.githubApp.env, "environment", nil
	}
	if s.limits.GitTokenSecret == "" {
		return nil, "", nil
	}
	raw, err := s.store.ResolveSecret(ctx, s.limits.GitTokenSecret+githubAppSuffix)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, "", nil
	case err != nil:
		return nil, "", fmt.Errorf("read the GitHub App: %w", err)
	}
	var cfg githubapp.Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, "", fmt.Errorf("the stored GitHub App is not readable: %w", err)
	}
	return &cfg, "stored", nil
}

// GitHubAppStatus is the App as the UI shows it, key excluded.
type GitHubAppStatus struct {
	Configured bool
	// Source is environment or stored; empty when not configured.
	Source         string
	AppID          string
	Host           string
	AllowWorkflows bool
	// Name and Owners are what GitHub says: the App's name and the accounts
	// it is installed on. Empty when GitHub could not be asked.
	Name   string
	Owners []string
	// Problem is why the App will not mint, when it will not.
	Problem string
}

// GitHubAppStatus reports the App and asks GitHub whether it works.
func (s *Service) GitHubAppStatus(ctx context.Context) (GitHubAppStatus, error) {
	cfg, source, err := s.gitHubAppConfig(ctx)
	if err != nil {
		return GitHubAppStatus{Configured: true, Problem: err.Error()}, nil
	}
	if cfg == nil {
		return GitHubAppStatus{}, nil
	}
	out := GitHubAppStatus{Configured: true, Source: source, AppID: cfg.AppID,
		Host: cfg.HostName(), AllowWorkflows: cfg.AllowWorkflows}
	if !s.store.HasKEK() {
		out.Problem = "no key encryption key is configured; minted tokens cannot be held until they are revoked"
		return out, nil
	}
	app, err := s.githubApp.build(*cfg)
	if err != nil {
		out.Problem = err.Error()
		return out, nil
	}
	if out.Name, out.Owners, err = app.Describe(ctx); err != nil {
		out.Problem = "GitHub refused the App: " + err.Error()
	} else if len(out.Owners) == 0 {
		out.Problem = "the App is not installed on any account; install it on the owners of the repositories runs use"
	}
	return out, nil
}

// GitHubAppRequest stores an App. An empty PrivateKey keeps the stored one,
// so the form can change the other fields without the key being pasted again.
type GitHubAppRequest struct {
	AppID          string
	PrivateKey     string
	Host           string
	AllowWorkflows bool
}

// PutGitHubApp stores the App, after GitHub has accepted its key: a key it
// refuses would fail every run on the host at lease time.
func (s *Service) PutGitHubApp(ctx context.Context, req GitHubAppRequest, by string) (GitHubAppStatus, error) {
	if s.githubApp.env != nil {
		return GitHubAppStatus{}, &run.InvalidRequestError{Field: "",
			Detail: "the GitHub App is set by the deployment's environment (HALIPHRON_GITHUB_APP_ID); change it there"}
	}
	if s.limits.GitTokenSecret == "" {
		return GitHubAppStatus{}, &run.InvalidRequestError{Field: "",
			Detail: "the deployment names no git credential secret (HALIPHRON_GIT_SECRET is empty)"}
	}
	cfg := githubapp.Config{
		AppID:          strings.TrimSpace(req.AppID),
		PrivateKey:     strings.TrimSpace(req.PrivateKey),
		Host:           strings.ToLower(strings.TrimSpace(req.Host)),
		AllowWorkflows: req.AllowWorkflows,
	}
	if cfg.Host == githubapp.DefaultHost {
		cfg.Host = ""
	}
	if cfg.PrivateKey == "" {
		stored, _, err := s.gitHubAppConfig(ctx)
		if err != nil {
			return GitHubAppStatus{}, err
		}
		if stored == nil {
			return GitHubAppStatus{}, &run.InvalidRequestError{Field: "private_key", Detail: "private_key is required"}
		}
		cfg.PrivateKey = stored.PrivateKey
	}
	if err := cfg.Validate(); err != nil {
		field := "private_key"
		if strings.Contains(err.Error(), "id") {
			field = "app_id"
		} else if strings.Contains(err.Error(), "host") {
			field = "host"
		}
		return GitHubAppStatus{}, &run.InvalidRequestError{Field: field, Detail: err.Error()}
	}
	app, err := githubapp.New(cfg, s.githubApp.opts...)
	if err != nil {
		return GitHubAppStatus{}, &run.InvalidRequestError{Field: "private_key", Detail: err.Error()}
	}
	if _, _, err := app.Describe(ctx); err != nil && githubapp.IsPermanent(err) {
		return GitHubAppStatus{}, &run.InvalidRequestError{Field: "app_id",
			Detail: "GitHub does not accept this App id and key: " + err.Error()}
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		return GitHubAppStatus{}, err
	}
	if _, err := s.store.PutManagedSecret(ctx, s.limits.GitTokenSecret+githubAppSuffix, encoded, "", by); err != nil {
		return GitHubAppStatus{}, err
	}
	s.log.Info("GitHub App stored", "appID", cfg.AppID, "host", cfg.HostName(), "by", by)
	return s.GitHubAppStatus(ctx)
}

// DeleteGitHubApp removes the stored App. Runs on its host go back to the
// stored token, if there is one. Tokens already minted are revoked as their
// runs end, by the App that minted them — which is why the revocation pass
// does not need the App at all: a token revokes itself.
func (s *Service) DeleteGitHubApp(ctx context.Context, by string) error {
	if s.githubApp.env != nil {
		return &run.InvalidRequestError{Field: "",
			Detail: "the GitHub App is set by the deployment's environment (HALIPHRON_GITHUB_APP_ID); remove it there"}
	}
	if s.limits.GitTokenSecret == "" {
		return nil
	}
	if err := s.store.DeleteSecret(ctx, s.limits.GitTokenSecret+githubAppSuffix); err != nil &&
		!errors.Is(err, store.ErrNotFound) {
		return err
	}
	s.log.Info("GitHub App removed", "by", by)
	return nil
}
