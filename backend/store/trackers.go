package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Tracker triggers: what an issue tracker's automation rule may start, and the
// log of what it asked for.
//
// What a delivery means is app's. This file stores the rows and owns the check
// that keeps an issue to one piece of work at a time and a trigger to its
// limits: linkTrackerFire, which runs inside InsertRun's transaction, under the
// trigger's row lock, and nowhere else.

// Delivery outcomes, as tracker_deliveries.outcome and last_outcome record them.
const (
	TrackerSubmitted = "submitted"
	TrackerSkipped   = "skipped"
	TrackerLimited   = "limited"
	TrackerRefused   = "refused"
)

// TrackerKindJira is Jira Cloud, the one tracker there is.
const TrackerKindJira = "jira"

// TrackerCredentialPrefix tells a trigger's credential from a platform token
// and from an alert receiver's.
const TrackerCredentialPrefix = "hlh_"

// TrackerLimits are what a trigger may start.
type TrackerLimits struct {
	// CooldownSeconds is how long after the work on an issue ended another
	// event of it is skipped.
	CooldownSeconds       int32
	MaxRunsPerIssuePerDay int32
	MaxRunsPerHour        int32
	// MaxLiveRuns is how many issues may be worked on at once, runs still in
	// the queue included.
	MaxLiveRuns int32
}

// TrackerTrigger is a row. The credential itself is never stored or read back;
// TokenSHA256 is its digest.
type TrackerTrigger struct {
	ID          runv1.ULID
	Kind        string
	Name        string
	Description string
	Enabled     bool

	SiteURL string
	// Projects are the project keys issues are taken from, empty for any.
	Projects []string
	// Run is the template, in the public API's snake_case shape.
	Run json.RawMessage
	TrackerLimits

	TokenSHA256 []byte

	LastReceivedAt *time.Time
	LastOutcome    string
	LastRunID      runv1.ULID
	LastError      string

	CreatedBy string
	CreatedAt time.Time
	UpdatedBy string
	UpdatedAt time.Time
}

// TrackerDelivery is one request of a tracker's rule and what it did.
type TrackerDelivery struct {
	ID         runv1.ULID
	TriggerID  runv1.ULID
	ReceivedAt time.Time
	IssueKey   string
	// EventMS is the tracker's time of the event, nil when the body had none.
	// It is what tells a repeated request from a new event.
	EventMS *int64
	Outcome string
	RunID   runv1.ULID
	Reason  string
}

// TrackerFire is the issue a run is started for, and the delivery record it
// commits with.
type TrackerFire struct {
	IssueURL string
	Delivery TrackerDelivery
}

// TrackerSkippedError is a fire that started nothing because the issue is
// being worked on, was until a moment ago, or this event already started a run.
type TrackerSkippedError struct{ Reason string }

func (e *TrackerSkippedError) Error() string { return e.Reason }

// TrackerLimitError is a fire refused by one of its trigger's limits.
type TrackerLimitError struct{ Reason string }

func (e *TrackerLimitError) Error() string { return e.Reason }

var (
	// ErrTrackerTriggerNameTaken is a create or rename onto a name another
	// trigger has.
	ErrTrackerTriggerNameTaken = errors.New("store: a tracker trigger with this name exists")
	// ErrTrackerTriggerDisabled is a delivery for a trigger that is switched off.
	ErrTrackerTriggerDisabled = errors.New("store: the tracker trigger is disabled")
)

const trackerTriggerFields = `id, kind, name, description, enabled, site_url, projects, run,
	       cooldown_seconds, max_runs_per_issue_per_day, max_runs_per_hour, max_live_runs, token_sha256,
	       last_received_at, last_outcome, last_run_id, last_error,
	       created_by, created_at, updated_by, updated_at`

// InsertTrackerTrigger writes a new trigger with a freshly minted credential,
// and returns the row and the credential. The credential is returned this once
// and never again.
func (s *Store) InsertTrackerTrigger(ctx context.Context, t TrackerTrigger) (TrackerTrigger, string, error) {
	secret, digest, err := mintCredential(TrackerCredentialPrefix)
	if err != nil {
		return TrackerTrigger{}, "", err
	}
	out, err := scanTrackerTrigger(s.db.QueryRowContext(ctx, `
		INSERT INTO tracker_triggers (id, kind, name, description, enabled, site_url, projects, run,
		                              cooldown_seconds, max_runs_per_issue_per_day, max_runs_per_hour,
		                              max_live_runs, token_sha256, created_by, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7::text[], $8::jsonb, $9, $10, $11, $12, $13, $14, $14)
		RETURNING `+trackerTriggerFields,
		t.ID, t.Kind, t.Name, t.Description, t.Enabled, t.SiteURL, textArray(t.Projects), []byte(t.Run),
		t.CooldownSeconds, t.MaxRunsPerIssuePerDay, t.MaxRunsPerHour, t.MaxLiveRuns, digest, t.CreatedBy))
	if isUniqueViolation(err, "tracker_triggers_name_key") {
		return TrackerTrigger{}, "", ErrTrackerTriggerNameTaken
	}
	if err != nil {
		return TrackerTrigger{}, "", err
	}
	return out, secret, nil
}

// UpdateTrackerTrigger replaces a trigger's definition. Its kind, credential
// and outcome columns are left alone.
func (s *Store) UpdateTrackerTrigger(ctx context.Context, t TrackerTrigger) (TrackerTrigger, error) {
	out, err := scanTrackerTrigger(s.db.QueryRowContext(ctx, `
		UPDATE tracker_triggers SET
			name = $2, description = $3, enabled = $4, site_url = $5, projects = $6::text[], run = $7::jsonb,
			cooldown_seconds = $8, max_runs_per_issue_per_day = $9, max_runs_per_hour = $10,
			max_live_runs = $11, updated_by = $12, updated_at = now()
		WHERE id = $1
		RETURNING `+trackerTriggerFields,
		t.ID, t.Name, t.Description, t.Enabled, t.SiteURL, textArray(t.Projects), []byte(t.Run),
		t.CooldownSeconds, t.MaxRunsPerIssuePerDay, t.MaxRunsPerHour, t.MaxLiveRuns, t.UpdatedBy))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return TrackerTrigger{}, ErrNotFound
	case isUniqueViolation(err, "tracker_triggers_name_key"):
		return TrackerTrigger{}, ErrTrackerTriggerNameTaken
	}
	return out, err
}

// RotateTrackerTriggerToken replaces a trigger's credential and returns the
// new one. The old one stops working when this commits.
func (s *Store) RotateTrackerTriggerToken(ctx context.Context, id runv1.ULID, by string) (TrackerTrigger, string, error) {
	secret, digest, err := mintCredential(TrackerCredentialPrefix)
	if err != nil {
		return TrackerTrigger{}, "", err
	}
	out, err := scanTrackerTrigger(s.db.QueryRowContext(ctx, `
		UPDATE tracker_triggers SET token_sha256 = $2, updated_by = $3, updated_at = now()
		WHERE id = $1
		RETURNING `+trackerTriggerFields, id, digest, by))
	if errors.Is(err, sql.ErrNoRows) {
		return TrackerTrigger{}, "", ErrNotFound
	}
	if err != nil {
		return TrackerTrigger{}, "", err
	}
	return out, secret, nil
}

// TrackerTriggerByID reads one trigger.
func (s *Store) TrackerTriggerByID(ctx context.Context, id runv1.ULID) (TrackerTrigger, error) {
	out, err := scanTrackerTrigger(s.db.QueryRowContext(ctx,
		`SELECT `+trackerTriggerFields+` FROM tracker_triggers WHERE id = $1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return TrackerTrigger{}, ErrNotFound
	}
	return out, err
}

// ListTrackerTriggers returns every trigger, by name. Configuration, like
// schedules, so not paged.
func (s *Store) ListTrackerTriggers(ctx context.Context) ([]TrackerTrigger, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+trackerTriggerFields+` FROM tracker_triggers ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("store: list tracker triggers: %w", err)
	}
	defer rows.Close()

	out := []TrackerTrigger{}
	for rows.Next() {
		t, err := scanTrackerTrigger(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// DeleteTrackerTrigger removes a trigger with its delivery log. Its runs stay,
// and keep the issue they were for.
//
// The runs are unlinked before the trigger goes, not left to the foreign key:
// a child being inserted holds its parent's row and then asks for the
// trigger's, and a delete that took them the other way round would deadlock
// with it.
func (s *Store) DeleteTrackerTrigger(ctx context.Context, id runv1.ULID) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE runs SET tracker_trigger_id = NULL WHERE tracker_trigger_id = $1`, id); err != nil {
			return fmt.Errorf("store: unlink the runs of tracker trigger %s: %w", id, err)
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM tracker_triggers WHERE id = $1`, id)
		if err != nil {
			return fmt.Errorf("store: delete tracker trigger %s: %w", id, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// linkTrackerFire is the check and the record, inside the run's own insert and
// before the run row is written.
//
// The trigger's row lock comes first, and it is what makes the check mean
// anything: two deliveries of one trigger, whichever replicas they reached,
// queue there, and the second reads what the first committed. The limits are
// the locked row's, not the ones app read.
//
// Everything about the runs is read in one statement, so in one snapshot. A
// deferred run stops waiting and becomes a run in one commit; two statements
// could look for the run before it and for the waiting row after it, and take
// the issue for free.
func linkTrackerFire(ctx context.Context, tx *sql.Tx, trigger runv1.ULID, fire TrackerFire) error {
	var (
		enabled bool
		limits  TrackerLimits
	)
	err := tx.QueryRowContext(ctx, `
		SELECT enabled, cooldown_seconds, max_runs_per_issue_per_day, max_runs_per_hour, max_live_runs
		FROM tracker_triggers WHERE id = $1 FOR NO KEY UPDATE`, trigger).
		Scan(&enabled, &limits.CooldownSeconds, &limits.MaxRunsPerIssuePerDay, &limits.MaxRunsPerHour, &limits.MaxLiveRuns)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrNotFound
	case err != nil:
		return fmt.Errorf("store: lock tracker trigger %s: %w", trigger, err)
	case !enabled:
		return ErrTrackerTriggerDisabled
	}

	var (
		repeated             bool
		busy                 sql.NullString
		cooling              bool
		live, hourly, perDay int32
	)
	d := fire.Delivery
	// The clock is clock_timestamp(), not now(): now() is when this transaction
	// began, which may be well before it got the lock.
	if err := tx.QueryRowContext(ctx, `
		WITH live AS (
			SELECT r.id, r.tracker_issue_key AS key
			FROM runs r
			WHERE r.tracker_trigger_id = $1
			  AND (`+settledRun+` IS NOT TRUE
			       OR EXISTS (SELECT 1 FROM deferred_runs n
			                  WHERE n.parent_run_id = r.id AND n.state IN `+waitingStates+`)))
		SELECT EXISTS (SELECT 1 FROM tracker_deliveries
		               WHERE trigger_id = $1 AND issue_key = $2 AND event_ms = $3 AND outcome = 'submitted'),
		       (SELECT min(id::text) FROM live WHERE key = $2),
		       EXISTS (SELECT 1 FROM runs
		               WHERE tracker_trigger_id = $1 AND tracker_issue_key = $2
		                 AND finished_at > clock_timestamp() - make_interval(secs => $4)),
		       (SELECT count(DISTINCT key) FROM live),
		       (SELECT count(*) FROM tracker_deliveries
		        WHERE trigger_id = $1 AND outcome = 'submitted'
		          AND received_at > clock_timestamp() - interval '1 hour'),
		       (SELECT count(*) FROM tracker_deliveries
		        WHERE trigger_id = $1 AND outcome = 'submitted' AND issue_key = $2
		          AND received_at > clock_timestamp() - interval '1 day')`,
		trigger, d.IssueKey, d.EventMS, limits.CooldownSeconds).
		Scan(&repeated, &busy, &cooling, &live, &hourly, &perDay); err != nil {
		return fmt.Errorf("store: check tracker trigger %s: %w", trigger, err)
	}
	switch {
	case repeated:
		return &TrackerSkippedError{Reason: "this event has already started a run"}
	case busy.Valid:
		return &TrackerSkippedError{Reason: fmt.Sprintf("run %s is still working on %s", busy.String, d.IssueKey)}
	case cooling:
		return &TrackerSkippedError{Reason: fmt.Sprintf(
			"the work on %s ended less than %d seconds ago", d.IssueKey, limits.CooldownSeconds)}
	case perDay >= limits.MaxRunsPerIssuePerDay:
		return &TrackerLimitError{Reason: fmt.Sprintf(
			"%s has started %d runs in 24 hours, the trigger's limit for one issue", d.IssueKey, perDay)}
	case hourly >= limits.MaxRunsPerHour:
		return &TrackerLimitError{Reason: fmt.Sprintf(
			"the trigger has started %d runs in an hour, its limit", hourly)}
	case live >= limits.MaxLiveRuns:
		return &TrackerLimitError{Reason: fmt.Sprintf(
			"%d issues are being worked on, the trigger's limit", live)}
	}
	return nil
}

// RecordTrackerDelivery writes a delivery that started no run, and puts its
// outcome on the trigger. A delivery that started one is recorded by InsertRun,
// in the run's own transaction.
//
// A tracker repeats a request it was answered 429 several times within
// seconds; the repeats of one event are one row.
func (s *Store) RecordTrackerDelivery(ctx context.Context, d TrackerDelivery) error {
	if d.Outcome == TrackerSubmitted {
		return fmt.Errorf("store: a submitted delivery is recorded with its run")
	}
	err := s.inTx(ctx, func(tx *sql.Tx) error { return recordTrackerDelivery(ctx, tx, d) })
	if isForeignKeyViolation(err) {
		return ErrNotFound
	}
	return err
}

func recordTrackerDelivery(ctx context.Context, tx *sql.Tx, d TrackerDelivery) error {
	reason := nullString(truncate(d.Reason, 4096))
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO tracker_deliveries (id, trigger_id, issue_key, event_ms, outcome, run_id, reason)
		SELECT $1::text, $2::text, $3::text, $4::bigint, $5::text, $6::text, $7::text
		WHERE $5::text = 'submitted'
		   OR NOT EXISTS (SELECT 1 FROM tracker_deliveries
		                  WHERE trigger_id = $2::text AND issue_key = $3::text
		                    AND event_ms = $4::bigint AND outcome = $5::text)`,
		d.ID, d.TriggerID, d.IssueKey, d.EventMS, d.Outcome, nullString(string(d.RunID)), reason); err != nil {
		return fmt.Errorf("store: record tracker delivery %s: %w", d.ID, err)
	}
	// last_run_id is the last run the trigger started; a delivery that started
	// none leaves it where it was.
	if _, err := tx.ExecContext(ctx, `
		UPDATE tracker_triggers SET
			last_received_at = now(),
			last_outcome     = $2,
			last_run_id      = coalesce($3, last_run_id),
			last_error       = $4
		WHERE id = $1`,
		d.TriggerID, d.Outcome, nullString(string(d.RunID)), reason); err != nil {
		return fmt.Errorf("store: record outcome on tracker trigger %s: %w", d.TriggerID, err)
	}
	return nil
}

// TrackerDeliveries pages through a trigger's delivery log, newest first.
func (s *Store) TrackerDeliveries(ctx context.Context, trigger, before runv1.ULID, limit int) ([]TrackerDelivery, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, trigger_id, received_at, issue_key, event_ms, outcome, run_id, reason
		FROM tracker_deliveries
		WHERE trigger_id = $1 AND ($2::text IS NULL OR id < $2::text)
		ORDER BY id DESC LIMIT $3`, trigger, nullString(string(before)), limit)
	if err != nil {
		return nil, fmt.Errorf("store: deliveries of tracker trigger %s: %w", trigger, err)
	}
	defer rows.Close()

	out := []TrackerDelivery{}
	for rows.Next() {
		var (
			d      TrackerDelivery
			event  sql.NullInt64
			run    sql.NullString
			reason sql.NullString
		)
		if err := rows.Scan(&d.ID, &d.TriggerID, &d.ReceivedAt, &d.IssueKey, &event, &d.Outcome, &run, &reason); err != nil {
			return nil, fmt.Errorf("store: scan tracker delivery: %w", err)
		}
		if event.Valid {
			d.EventMS = &event.Int64
		}
		d.RunID, d.Reason = runv1.ULID(run.String), reason.String
		out = append(out, d)
	}
	return out, rows.Err()
}

// PurgeTrackerDeliveries deletes deliveries received more than age ago. The
// limits look back a day at most, so age must be longer than that.
func (s *Store) PurgeTrackerDeliveries(ctx context.Context, age time.Duration) (int64, error) {
	n, err := s.purgeInBatches(ctx, `
		DELETE FROM tracker_deliveries WHERE id IN (
			SELECT id FROM tracker_deliveries
			WHERE received_at < now() - make_interval(secs => $1)
			LIMIT $2)`, age)
	if err != nil {
		return n, fmt.Errorf("store: purge tracker deliveries: %w", err)
	}
	return n, nil
}

// TrackerUsage is what the metrics endpoint reports about tracker triggers.
type TrackerUsage struct {
	TriggersEnabled  int64
	TriggersDisabled int64
	// Deliveries counts the last day's deliveries by trigger name and outcome.
	Deliveries []TrackerDeliveryCount
}

// TrackerDeliveryCount is one series of TrackerUsage.Deliveries.
type TrackerDeliveryCount struct {
	Trigger string
	Outcome string
	Count   int64
}

// TrackerUsage reads the trigger gauges.
func (s *Store) TrackerUsage(ctx context.Context) (TrackerUsage, error) {
	var u TrackerUsage
	if err := s.db.QueryRowContext(ctx, `
		SELECT count(*) FILTER (WHERE enabled), count(*) FILTER (WHERE NOT enabled)
		FROM tracker_triggers`).Scan(&u.TriggersEnabled, &u.TriggersDisabled); err != nil {
		return TrackerUsage{}, fmt.Errorf("store: tracker usage: %w", err)
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT t.name, d.outcome, count(*)
		FROM tracker_deliveries d JOIN tracker_triggers t ON t.id = d.trigger_id
		WHERE d.received_at > now() - interval '24 hours'
		GROUP BY t.name, d.outcome
		ORDER BY t.name, d.outcome`)
	if err != nil {
		return TrackerUsage{}, fmt.Errorf("store: tracker deliveries by outcome: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var c TrackerDeliveryCount
		if err := rows.Scan(&c.Trigger, &c.Outcome, &c.Count); err != nil {
			return TrackerUsage{}, fmt.Errorf("store: scan tracker delivery count: %w", err)
		}
		u.Deliveries = append(u.Deliveries, c)
	}
	return u, rows.Err()
}

func scanTrackerTrigger(row rowScanner) (TrackerTrigger, error) {
	var (
		t        TrackerTrigger
		received sql.NullTime
		outcome  sql.NullString
		lastRun  sql.NullString
		lastErr  sql.NullString
	)
	err := row.Scan(&t.ID, &t.Kind, &t.Name, &t.Description, &t.Enabled, &t.SiteURL, pgArrayOrEmpty(&t.Projects), &t.Run,
		&t.CooldownSeconds, &t.MaxRunsPerIssuePerDay, &t.MaxRunsPerHour, &t.MaxLiveRuns, &t.TokenSHA256,
		&received, &outcome, &lastRun, &lastErr,
		&t.CreatedBy, &t.CreatedAt, &t.UpdatedBy, &t.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return TrackerTrigger{}, err
		}
		return TrackerTrigger{}, fmt.Errorf("store: scan tracker trigger: %w", err)
	}
	t.LastReceivedAt = timePtr(received)
	t.LastOutcome = outcome.String
	t.LastRunID = runv1.ULID(lastRun.String)
	t.LastError = lastErr.String
	return t, nil
}
