package store

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Model credential limits: the latest reading of each window of a
// subscription, taken from the usage record of the runs that use the key. The
// semantics are at the top of db/migrations/0038_model_credential_limits.sql.

// ModelCredentialLimit is one window of one key.
type ModelCredentialLimit struct {
	Credential  string
	Window      string
	UsedPercent int32
	// ResetsAt is when the window starts again, nil when the agent did not say.
	ResetsAt   *time.Time
	ObservedAt time.Time
}

// recordRateLimits keeps what a run saw of its key's allowance. A reading out
// of bounds is dropped and never fails the report that carried it: it is a
// convenience, and the report is the result of paid work. So is a reading of a
// run whose key is gone.
func recordRateLimits(ctx context.Context, tx *sql.Tx, id runv1.ULID, usage *runv1.Usage) error {
	if usage == nil || len(usage.RateLimits) == 0 {
		return nil
	}
	limits := slices.Clone(usage.RateLimits[:min(len(usage.RateLimits), runv1.MaxRateLimits)])
	// One order for every run, so that two reports for one key never wait for
	// each other's rows.
	slices.SortFunc(limits, func(a, b runv1.RateLimit) int { return strings.Compare(a.Window, b.Window) })
	for _, l := range limits {
		if !l.Valid() {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO model_credential_limits (credential, limit_window, used_percent, resets_at, observed_at)
			SELECT m.name, $2, $3, to_timestamp(NULLIF($4::bigint, 0)), clock_timestamp()
			  FROM runs r JOIN model_credentials m ON m.name = r.model_credential
			 WHERE r.id = $1
			ON CONFLICT (credential, limit_window) DO UPDATE
			   SET used_percent = EXCLUDED.used_percent, resets_at = EXCLUDED.resets_at,
			       observed_at = EXCLUDED.observed_at`,
			id, l.Window, l.UsedPercent, l.ResetsAt); err != nil {
			return fmt.Errorf("store: record the limits seen by %s: %w", id, err)
		}
	}
	return nil
}

// ModelCredentialLimits returns the readings of every key, or of one when
// credential is not empty, by key and window.
func (s *Store) ModelCredentialLimits(ctx context.Context, credential string) ([]ModelCredentialLimit, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT credential, limit_window, used_percent, resets_at, observed_at
		  FROM model_credential_limits
		 WHERE $1 = '' OR credential = $1
		 ORDER BY credential, limit_window`, credential)
	if err != nil {
		return nil, fmt.Errorf("store: read model credential limits: %w", err)
	}
	defer rows.Close()
	var out []ModelCredentialLimit
	for rows.Next() {
		var (
			l      ModelCredentialLimit
			resets sql.NullTime
		)
		if err := rows.Scan(&l.Credential, &l.Window, &l.UsedPercent, &resets, &l.ObservedAt); err != nil {
			return nil, fmt.Errorf("store: scan model credential limit: %w", err)
		}
		l.ResetsAt = timePtr(resets)
		out = append(out, l)
	}
	return out, rows.Err()
}
