package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// The installation's list of allowed repositories, kept as data so an admin
// changes it from the UI. The semantics are at the top of
// db/migrations/0036_repository_policy.sql; the matching is the run package's.

// RepositoryPolicy is the row.
type RepositoryPolicy struct {
	Enabled bool
	// Allowed are the entries as run.AllowedRepoEntry returns them.
	Allowed   []string
	UpdatedBy string
	UpdatedAt time.Time
}

// RepositoryPolicy reads the stored policy, or ErrNotFound when none was ever
// saved — the list is then off.
//
// Read on every admission of a run with a repository and on every poll that
// leases, rather than cached: one row by primary key, and a list narrowed on
// one replica must hold on all of them from the next request.
func (s *Store) RepositoryPolicy(ctx context.Context) (RepositoryPolicy, error) {
	var p RepositoryPolicy
	err := s.db.QueryRowContext(ctx,
		`SELECT enabled, allowed, updated_by, updated_at FROM repository_policy`).
		Scan(&p.Enabled, pgArray(&p.Allowed), &p.UpdatedBy, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return RepositoryPolicy{}, ErrNotFound
	}
	if err != nil {
		return RepositoryPolicy{}, fmt.Errorf("store: read repository policy: %w", err)
	}
	return p, nil
}

// PutRepositoryPolicy saves the policy and records the change, with the list
// before and after, in the same transaction. The table's CHECKs are the last
// word on its shape; the app layer refuses a bad list before it gets here.
func (s *Store) PutRepositoryPolicy(ctx context.Context, p RepositoryPolicy, by string) (RepositoryPolicy, error) {
	out := RepositoryPolicy{Enabled: p.Enabled, Allowed: p.Allowed}
	if out.Allowed == nil {
		out.Allowed = []string{}
	}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		before := RepositoryPolicy{Allowed: []string{}}
		err := tx.QueryRowContext(ctx,
			`SELECT enabled, allowed FROM repository_policy FOR UPDATE`).Scan(&before.Enabled, pgArray(&before.Allowed))
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: read repository policy: %w", err)
		}
		if before.Allowed == nil {
			before.Allowed = []string{}
		}
		err = tx.QueryRowContext(ctx, `
			INSERT INTO repository_policy (enabled, allowed, updated_by, updated_at)
			VALUES ($1, $2::text[], $3, clock_timestamp())
			ON CONFLICT (tenant_id) DO UPDATE SET
			       enabled = EXCLUDED.enabled, allowed = EXCLUDED.allowed,
			       updated_by = EXCLUDED.updated_by, updated_at = EXCLUDED.updated_at
			RETURNING updated_by, updated_at`, out.Enabled, textArray(out.Allowed), by).
			Scan(&out.UpdatedBy, &out.UpdatedAt)
		if err != nil {
			return fmt.Errorf("store: save repository policy: %w", err)
		}
		return appendAudit(ctx, tx, AuditEntry{
			Actor: by, ActorKind: "user", Action: AuditRepositoryPolicySaved,
			SubjectKind: "repository_policy", SubjectID: "allowed",
			Payload: map[string]any{
				"enabled": out.Enabled, "allowed": out.Allowed,
				"enabledBefore": before.Enabled, "allowedBefore": before.Allowed,
			},
		})
	})
	if err != nil {
		return RepositoryPolicy{}, err
	}
	return out, nil
}
