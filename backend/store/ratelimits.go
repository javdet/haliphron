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
// subscription, and the readings before it, taken from the usage record of the
// runs that use the key. The
// semantics are at the top of db/migrations/0038_model_credential_limits.sql.

// ModelCredentialLimit is one window of one key, as it was seen once.
type ModelCredentialLimit struct {
	Credential  string
	Window      string
	UsedPercent int32
	// ResetsAt is when the window starts again, nil when the agent did not say.
	ResetsAt *time.Time
	// ObservedAt is when the agent was told, not when its report arrived.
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
			WITH seen AS (
			    SELECT m.name, $2::text AS limit_window, $3::int AS used_percent,
			           to_timestamp(NULLIF($4::bigint, 0)) AS resets_at,
			           -- A pod's clock may run ahead. A reading from the future
			           -- would stand as the latest until that time came.
			           least(coalesce(to_timestamp(NULLIF($5::bigint, 0)), clock_timestamp()),
			                 clock_timestamp()) AS observed_at
			      FROM runs r JOIN model_credentials m ON m.name = r.model_credential
			     WHERE r.id = $1
			), kept AS (
			    INSERT INTO model_credential_limit_readings
			           (credential, limit_window, used_percent, resets_at, observed_at)
			    SELECT name, limit_window, used_percent, resets_at, observed_at FROM seen
			    ON CONFLICT DO NOTHING
			)
			INSERT INTO model_credential_limits (credential, limit_window, used_percent, resets_at, observed_at)
			SELECT name, limit_window, used_percent, resets_at, observed_at FROM seen
			ON CONFLICT (credential, limit_window) DO UPDATE
			   SET used_percent = EXCLUDED.used_percent, resets_at = EXCLUDED.resets_at,
			       observed_at = EXCLUDED.observed_at
			 WHERE EXCLUDED.observed_at >= model_credential_limits.observed_at`,
			id, l.Window, l.UsedPercent, l.ResetsAt, l.ObservedAt); err != nil {
			return fmt.Errorf("store: record the limits seen by %s: %w", id, err)
		}
	}
	return nil
}

// ModelCredentialLimits returns the latest readings of every key, by key and
// window.
func (s *Store) ModelCredentialLimits(ctx context.Context) ([]ModelCredentialLimit, error) {
	return s.queryLimits(ctx, `
		SELECT credential, limit_window, used_percent, resets_at, observed_at
		  FROM model_credential_limits
		 ORDER BY credential, limit_window`)
}

// ModelCredentialLimitReadings returns up to limit readings of one key seen in
// [since, until), the newest first.
func (s *Store) ModelCredentialLimitReadings(ctx context.Context, credential string, since, until time.Time,
	limit int) ([]ModelCredentialLimit, error) {

	return s.queryLimits(ctx, `
		SELECT credential, limit_window, used_percent, resets_at, observed_at
		  FROM model_credential_limit_readings
		 WHERE credential = $1 AND observed_at >= $2 AND observed_at < $3
		 ORDER BY observed_at DESC, limit_window DESC
		 LIMIT $4`, credential, since, until, limit)
}

// DeleteModelCredentialLimitReadings deletes the readings seen before a time
// and returns how many there were.
func (s *Store) DeleteModelCredentialLimitReadings(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM model_credential_limit_readings WHERE observed_at < $1`, before)
	if err != nil {
		return 0, fmt.Errorf("store: delete old model credential limits: %w", err)
	}
	return res.RowsAffected()
}

func (s *Store) queryLimits(ctx context.Context, query string, args ...any) ([]ModelCredentialLimit, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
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
