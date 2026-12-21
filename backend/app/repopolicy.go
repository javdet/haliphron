package app

import (
	"context"
	"errors"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// The installation's list of allowed repositories (run/repopolicy.go has the
// matching, db/migrations/0036 the table).
//
// It is applied in three places, all of them here:
//
//   - admission (prepare), so a run, a schedule, a deferred run or an alert
//     receiver naming a repository off the list is refused when it is asked
//     for, whichever transport asked;
//   - the lease (issue), so a run admitted before the list was narrowed — or
//     put back in the queue by a retry, which is not an admission — is failed
//     rather than started;
//   - a git token's refresh (LeaseGitCredential), which mints only for the
//     repositories still on the list.
//
// A policy that cannot be read is not read as "off": admission fails, and a
// poll leases nothing.

// RepositoryPolicy is the list in force, as the API shows it.
type RepositoryPolicy struct {
	Enabled bool
	Allowed []string
	// Saved is false before the first save: the list is then off.
	Saved     bool
	UpdatedBy string
	UpdatedAt *time.Time
}

// RepositoryPolicy reads the list in force.
func (s *Service) RepositoryPolicy(ctx context.Context) (RepositoryPolicy, error) {
	stored, err := s.store.RepositoryPolicy(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return RepositoryPolicy{Allowed: []string{}}, nil
	}
	if err != nil {
		return RepositoryPolicy{}, err
	}
	allowed := stored.Allowed
	if allowed == nil {
		allowed = []string{}
	}
	return RepositoryPolicy{
		Enabled: stored.Enabled, Allowed: allowed, Saved: true,
		UpdatedBy: stored.UpdatedBy, UpdatedAt: &stored.UpdatedAt,
	}, nil
}

// PutRepositoryPolicy saves the list. Each entry is checked and stored in the
// form it is compared in; a list that is on must have an entry. Runs already
// admitted are held to the new list when they are next leased; a run already
// started keeps its pod, and its git token is refreshed only for repositories
// still on the list.
func (s *Service) PutRepositoryPolicy(ctx context.Context, enabled bool, allowed []string, by string) (RepositoryPolicy, error) {
	entries, err := run.NormalizeAllowedRepos("allowed", allowed)
	if err != nil {
		return RepositoryPolicy{}, err
	}
	if enabled && len(entries) == 0 {
		return RepositoryPolicy{}, &run.InvalidRequestError{Field: "allowed",
			Detail: "a list that is on needs at least one entry; an empty one would refuse every run with a repository"}
	}
	if _, err := s.store.PutRepositoryPolicy(ctx, store.RepositoryPolicy{Enabled: enabled, Allowed: entries}, by); err != nil {
		return RepositoryPolicy{}, err
	}
	s.log.Info("the list of allowed repositories was saved", "by", by, "enabled", enabled, "entries", len(entries))
	return s.RepositoryPolicy(ctx)
}

// repoPolicy is the list as the checks apply it.
func (s *Service) repoPolicy(ctx context.Context) (run.RepoPolicy, error) {
	p, err := s.RepositoryPolicy(ctx)
	if err != nil {
		return run.RepoPolicy{}, err
	}
	return run.RepoPolicy{Enabled: p.Enabled, Allowed: p.Allowed}, nil
}

// checkRepoPolicy refuses a rendered spec that names a repository off the
// list. The store is read only for a spec with a repository: a run without
// one has nothing to check, and should not fail on a read it does not need.
func (s *Service) checkRepoPolicy(ctx context.Context, spec runv1.RenderedRunSpec) error {
	if spec.Repo.URL == "" {
		return nil
	}
	policy, err := s.repoPolicy(ctx)
	if err != nil {
		return err
	}
	return policy.CheckSpec(spec)
}

// ReasonRepositoryNotAllowed is the status reason of a run failed at its lease
// because the list no longer allows one of its repositories.
const ReasonRepositoryNotAllowed = "RepositoryNotAllowed"
