package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Deferred runs: a run request waiting for locks to go, for a time, for other
// runs to be done, or for several of these.
//
// What a deferred run may be is app's. This file stores the row and owns the
// one statement that makes firing safe across replicas: the fence in
// linkDeferredFire, which runs inside InsertRun's transaction and nowhere
// else. A row becomes 'submitted' there or not at all.

// Deferred run states.
const (
	DeferredWaiting   = "waiting"
	DeferredSubmitted = "submitted"
	DeferredExpired   = "expired"
	DeferredCancelled = "cancelled"
)

// waitingStates are the two states of a row that has not ended. A row that
// waits for runs is stored as 'waiting_runs', so that a replica of the version
// before 0041 does not fire it, and read back as DeferredWaiting: the
// difference is nobody else's business.
const waitingStates = `('waiting', 'waiting_runs')`

// ResultGrace is how long after a run ended its report is waited for before the
// run is taken as it stands.
const ResultGrace = 5 * time.Minute

// settledRun is app.ResultSettled over a row r of runs: it ended, with
// everything it is going to have, and its controller will not retry it. Compare it with IS TRUE: a run that was never
// observed has a NULL phase.
var settledRun = fmt.Sprintf(`(NOT %[3]s AND (
	(r.observed_phase IN %[1]s
	 AND (r.completion_received_at IS NOT NULL
	      OR coalesce(r.finished_at, r.updated_at) <= now() - make_interval(secs => %[2]d)))
	OR (r.observed_phase IS NULL AND r.status IN ('Failed', 'Cancelled') AND r.finished_at IS NOT NULL)))`,
	terminalStatuses, int(ResultGrace/time.Second), retryPending("r"))

// unfinishedOf is the subset of a ulid[] expression whose work is not done, in
// the order given. The work of a run is the run and every run that continues
// it: one that deferred the rest of its task and ended has not finished it. A
// run that no longer exists is finished.
func unfinishedOf(runs string) string {
	return `ARRAY(
	SELECT u.id FROM unnest(` + runs + `::text[]) WITH ORDINALITY AS u(id, ord)
	WHERE EXISTS (
		WITH RECURSIVE work(id) AS (
			SELECT u.id
			UNION
			SELECT n.run_id::text FROM work w JOIN deferred_runs n ON n.parent_run_id = w.id
			WHERE n.run_id IS NOT NULL)
		SELECT 1 FROM work w
		WHERE EXISTS (SELECT 1 FROM deferred_runs n
		              WHERE n.parent_run_id = w.id AND n.state IN ` + waitingStates + `)
		   OR EXISTS (SELECT 1 FROM runs r WHERE r.id = w.id AND ` + settledRun + ` IS NOT TRUE))
	ORDER BY u.ord)`
}

// DeferredRun is a row, with which of its waited locks are still live.
type DeferredRun struct {
	ID          runv1.ULID
	ParentRunID runv1.ULID
	// Template is the run request, in the public API's snake_case shape.
	Template     json.RawMessage
	WaitForLocks []runv1.ULID
	// LiveLocks is the subset of WaitForLocks that is still held, computed on
	// read. The row is due when it is empty and NotBefore has passed.
	LiveLocks []runv1.ULID
	// WaitForRuns are the runs whose work the row waits for. A row that has
	// any also waits for its parent to end, and starts anyway when it gives
	// up waiting for them.
	WaitForRuns []runv1.ULID
	// UnfinishedRuns is the subset of WaitForRuns whose work is not done,
	// computed on read for a waiting row.
	UnfinishedRuns []runv1.ULID
	NotBefore      *time.Time
	GiveUpAt       time.Time
	State          string
	RunID          runv1.ULID
	Reason         string
	CreatedBy      string
	CreatedAt      time.Time
	FinishedAt     *time.Time
}

// ErrDeferredSettled is a fire or a cancel that found the row no longer
// waiting: another replica fired it, it expired, or it was cancelled.
var ErrDeferredSettled = errors.New("store: the deferred run is no longer waiting")

// ContinuationExistsError is a run that already has a continuation waiting for
// runs. It is continued once.
type ContinuationExistsError struct{ ID runv1.ULID }

func (e *ContinuationExistsError) Error() string {
	return fmt.Sprintf("store: the run already has a continuation waiting, deferred run %s", e.ID)
}

var deferredColumns = `
	SELECT d.id, d.parent_run_id, d.template, d.wait_for_locks::text[],
	       ARRAY(SELECT l.id FROM resource_locks l
	             WHERE l.id = ANY(d.wait_for_locks) AND l.expires_at > now()
	             ORDER BY l.seq)::text[],
	       d.wait_for_runs::text[],
	       CASE WHEN d.state = 'waiting_runs' THEN ` + unfinishedOf("d.wait_for_runs") + ` ELSE '{}' END,
	       d.not_before, d.give_up_at,
	       CASE WHEN d.state = 'waiting_runs' THEN 'waiting' ELSE d.state END,
	       d.run_id, d.reason,
	       d.created_by, d.created_at, d.finished_at
	FROM deferred_runs d`

// InsertDeferred writes a waiting row.
//
// It is counted against the parent's fan-out the way a child is, in the same
// transaction as the insert and under the parent's row lock, for the reason
// InsertRun counts children that way: an agent issuing several calls at once
// must not have every one of them read the same count. Children already
// started and rows still waiting both count; InsertRun checks again at fire
// time against the children alone. A parent cancelled with its tree defers
// nothing: ErrTreeCancelled.
func (s *Store) InsertDeferred(ctx context.Context, d DeferredRun, maxChildren int32) (DeferredRun, error) {
	var out DeferredRun
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if err := lockParent(ctx, tx, d.ParentRunID); err != nil {
			return err
		}
		if len(d.WaitForRuns) > 0 {
			if err := checkContinuation(ctx, tx, d.ParentRunID); err != nil {
				return err
			}
		}
		if maxChildren > 0 {
			var used int32
			if err := tx.QueryRowContext(ctx, `
				SELECT (SELECT count(*) FROM runs WHERE parent_run_id = $1)
				     + (SELECT count(*) FROM deferred_runs WHERE parent_run_id = $1 AND state IN `+waitingStates+`)`,
				d.ParentRunID).Scan(&used); err != nil {
				return fmt.Errorf("store: count children of %s: %w", d.ParentRunID, err)
			}
			if used >= maxChildren {
				return ErrTooManyChildren
			}
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO deferred_runs (id, parent_run_id, template, wait_for_locks,
			                           not_before, give_up_at, created_by, wait_for_runs, state)
			VALUES ($1, $2, $3::jsonb, $4::text[]::ulid[], $5, $6, $7, $8::text[]::ulid[],
			        CASE WHEN cardinality($8::text[]) > 0 THEN 'waiting_runs' ELSE 'waiting' END)`,
			d.ID, d.ParentRunID, []byte(d.Template), ulidArray(d.WaitForLocks),
			nullTime(d.NotBefore), d.GiveUpAt, d.CreatedBy, ulidArray(d.WaitForRuns)); err != nil {
			return fmt.Errorf("store: insert deferred run %s: %w", d.ID, err)
		}
		var err error
		out, err = scanDeferred(tx.QueryRowContext(ctx, deferredColumns+` WHERE d.id = $1`, d.ID))
		return err
	})
	return out, err
}

// checkContinuation refuses a second continuation of one run, and one for a run
// that is over or was told to stop. The caller holds the run's lock, which is
// what RequestCancel cancels the waiting continuation under.
func checkContinuation(ctx context.Context, tx *sql.Tx, parent runv1.ULID) error {
	var (
		over    bool
		waiting sql.NullString
	)
	err := tx.QueryRowContext(ctx, `
		SELECT status IN `+terminalStatuses+` OR cancel_requested_at IS NOT NULL,
		       (SELECT d.id FROM deferred_runs d
		        WHERE d.parent_run_id = runs.id AND d.state = 'waiting_runs')
		FROM runs WHERE id = $1`, parent).Scan(&over, &waiting)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrNotFound
	case err != nil:
		return fmt.Errorf("store: read the continuation of %s: %w", parent, err)
	case over:
		return ErrRunTerminal
	case waiting.Valid:
		return &ContinuationExistsError{ID: runv1.ULID(waiting.String)}
	}
	return nil
}

// cancelContinuation ends the continuation of a run that waits for runs, when
// the run is cancelled or retried: the first means the work is not wanted, the
// second that it starts over. A row waiting only for locks or a time is left
// alone, as Cancel leaves the run's children. The caller holds the run's lock.
func cancelContinuation(ctx context.Context, tx *sql.Tx, parent runv1.ULID, by, reason string) error {
	var id runv1.ULID
	err := tx.QueryRowContext(ctx, `
		UPDATE deferred_runs SET state = 'cancelled', reason = $2, finished_at = now()
		WHERE parent_run_id = $1 AND state = 'waiting_runs' RETURNING id`, parent, reason).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: cancel the continuation of %s: %w", parent, err)
	}
	return appendAudit(ctx, tx, AuditEntry{
		Actor: by, ActorKind: "user", Action: AuditDeferredCancelled,
		SubjectKind: "deferred_run", SubjectID: string(id), RunID: parent,
		Payload: map[string]any{"parent_run_id": string(parent), "state": DeferredCancelled, "reason": reason},
	})
}

// UnfinishedRuns is the subset of ids whose work is not done.
func (s *Store) UnfinishedRuns(ctx context.Context, ids []runv1.ULID) ([]runv1.ULID, error) {
	var out []string
	if err := s.db.QueryRowContext(ctx, `SELECT `+unfinishedOf("$1"), ulidArray(ids)).Scan(pgArray(&out)); err != nil {
		return nil, fmt.Errorf("store: unfinished runs: %w", err)
	}
	return toULIDs(out), nil
}

// WaitedRun is one run of the work a continuation waited for.
type WaitedRun struct {
	ID runv1.ULID
	// Of is the run that was named; it differs from ID for a run that
	// continues it.
	Of   runv1.ULID
	Role string
	// Status is as ReportedStatus gives it, empty for a run that was deleted.
	Status string
	// Finished is whether the run ended with its result collected.
	Finished bool
	// Waiting is whether it has deferred work that has not started.
	Waiting bool
}

// WaitedRuns lists the named runs and every run that continues them, the way
// unfinishedOf walks them.
func (s *Store) WaitedRuns(ctx context.Context, ids []runv1.ULID) ([]WaitedRun, error) {
	rows, err := s.db.QueryContext(ctx, `
		WITH RECURSIVE work(root, ord, id, hop) AS (
			SELECT u.id, u.ord, u.id, 0 FROM unnest($1::text[]) WITH ORDINALITY AS u(id, ord)
			UNION
			SELECT w.root, w.ord, n.run_id::text, w.hop + 1
			FROM work w JOIN deferred_runs n ON n.parent_run_id = w.id
			WHERE n.run_id IS NOT NULL)
		SELECT w.id, w.root, coalesce(r.role_name, ''),
		       CASE WHEN r.observed_phase IN `+terminalStatuses+` AND r.completion_received_at IS NULL
		            THEN $2 ELSE coalesce(r.status::text, '') END,
		       r.id IS NULL OR `+settledRun+` IS TRUE,
		       EXISTS (SELECT 1 FROM deferred_runs n
		               WHERE n.parent_run_id = w.id AND n.state IN `+waitingStates+`)
		FROM work w LEFT JOIN runs r ON r.id = w.id
		ORDER BY w.ord, w.hop, w.id`, ulidArray(ids), clusterv1.StatusCompletedWithoutResult)
	if err != nil {
		return nil, fmt.Errorf("store: waited runs: %w", err)
	}
	defer rows.Close()

	var out []WaitedRun
	for rows.Next() {
		var w WaitedRun
		if err := rows.Scan(&w.ID, &w.Of, &w.Role, &w.Status, &w.Finished, &w.Waiting); err != nil {
			return nil, fmt.Errorf("store: scan a waited run: %w", err)
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// DeferredByID reads one row.
func (s *Store) DeferredByID(ctx context.Context, id runv1.ULID) (DeferredRun, error) {
	d, err := scanDeferred(s.db.QueryRowContext(ctx, deferredColumns+` WHERE d.id = $1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return DeferredRun{}, ErrNotFound
	}
	return d, err
}

// DeferredFilter is the list as the API asks for it.
type DeferredFilter struct {
	State  string
	Parent runv1.ULID
	// RunID finds the row a run was fired from.
	RunID runv1.ULID
	// Roles keeps the rows whose run will be admitted under one of these
	// roles, for a caller limited to them. Nil keeps every row.
	Roles []string
	Limit int
}

// ListDeferred returns rows, newest first.
func (s *Store) ListDeferred(ctx context.Context, f DeferredFilter) ([]DeferredRun, error) {
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	var (
		where []string
		args  []any
	)
	add := func(clause string, value any) {
		args = append(args, value)
		where = append(where, fmt.Sprintf(clause, len(args)))
	}
	switch f.State {
	case "":
	case DeferredWaiting:
		where = append(where, "d.state IN "+waitingStates)
	default:
		add("d.state = $%d", f.State)
	}
	if f.Parent != "" {
		add("d.parent_run_id = $%d", f.Parent)
	}
	if f.RunID != "" {
		add("d.run_id = $%d", f.RunID)
	}
	if f.Roles != nil {
		// The template's role is its parent's, and the row's run is admitted
		// under it.
		add("d.template->>'role' = ANY($%d::text[])", textArray(f.Roles))
	}
	query := deferredColumns
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	args = append(args, limit)
	query += fmt.Sprintf(" ORDER BY d.created_at DESC, d.id DESC LIMIT $%d", len(args))
	return s.queryDeferred(ctx, query, args...)
}

// DueDeferred returns waiting rows that may fire now: not_before passed or
// unset, give_up_at not yet passed, and none of the waited locks live. Oldest
// first. The clock is the database's, like the expiry of the locks it reads.
//
// A row that waits for runs is due when, besides, its parent has ended — it is
// what the parent becomes, never something beside it — and the runs' work is
// done. give_up_at ends only that last wait: the runs that did finish have been
// paid for, and the continuation is told which did not.
//
// Every condition is in the statement, so a row that cannot fire does not take
// a place in the batch from one that can.
//
// It takes no lock: the fence in InsertRun decides which replica fires a row.
func (s *Store) DueDeferred(ctx context.Context, limit int) ([]DeferredRun, error) {
	return s.queryDeferred(ctx, deferredColumns+`
		WHERE d.state IN `+waitingStates+`
		  AND (d.not_before IS NULL OR d.not_before <= now())
		  AND CASE d.state
		      WHEN 'waiting' THEN d.give_up_at > now()
		      ELSE EXISTS (SELECT 1 FROM runs r WHERE r.id = d.parent_run_id AND `+settledRun+`)
		           AND (d.give_up_at <= now() OR cardinality(`+unfinishedOf("d.wait_for_runs")+`) = 0)
		      END
		  AND NOT EXISTS (SELECT 1 FROM resource_locks l
		                  WHERE l.id = ANY(d.wait_for_locks) AND l.expires_at > now())
		ORDER BY d.created_at, d.id
		LIMIT $1`, limit)
}

// CancelDeferred ends a waiting row. It answers ErrNotFound for no row and
// ErrDeferredSettled for one that is no longer waiting.
func (s *Store) CancelDeferred(ctx context.Context, id runv1.ULID, reason string) (DeferredRun, error) {
	return s.endDeferred(ctx, id, DeferredCancelled, reason)
}

// ExpireDeferredRun ends a waiting row that cannot become a run — admission
// refused it at fire time — with the reason, where the operator looks.
func (s *Store) ExpireDeferredRun(ctx context.Context, id runv1.ULID, reason string) (DeferredRun, error) {
	return s.endDeferred(ctx, id, DeferredExpired, reason)
}

func (s *Store) endDeferred(ctx context.Context, id runv1.ULID, state, reason string) (DeferredRun, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE deferred_runs SET state = $2, reason = $3, finished_at = now()
		WHERE id = $1 AND state IN `+waitingStates, id, state, truncate(reason, 1024))
	if err != nil {
		return DeferredRun{}, fmt.Errorf("store: end deferred run %s: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := s.DeferredByID(ctx, id); err != nil {
			return DeferredRun{}, err
		}
		return DeferredRun{}, ErrDeferredSettled
	}
	return s.DeferredByID(ctx, id)
}

// ExpireDeferred ends every waiting row whose give_up_at has passed, and
// returns them. A row that waits for runs is not ended by that alone, since it
// starts then; it is when a lock it also waits for is still held.
func (s *Store) ExpireDeferred(ctx context.Context) ([]DeferredRun, error) {
	rows, err := s.db.QueryContext(ctx, `
		UPDATE deferred_runs SET state = 'expired', finished_at = now(),
		       reason = 'gave up waiting: give_up_at passed before the run could start'
		WHERE give_up_at <= now()
		  AND (state = 'waiting'
		       OR (state = 'waiting_runs'
		           AND EXISTS (SELECT 1 FROM resource_locks l
		                       WHERE l.id = ANY(deferred_runs.wait_for_locks) AND l.expires_at > now())))
		RETURNING id`)
	if err != nil {
		return nil, fmt.Errorf("store: expire deferred runs: %w", err)
	}
	ids, err := scanIDs(rows)
	rows.Close()
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	out := make([]DeferredRun, 0, len(ids))
	for _, id := range ids {
		d, err := s.DeferredByID(ctx, id)
		if err != nil {
			return out, err
		}
		out = append(out, d)
	}
	return out, nil
}

// linkDeferredFire is the fence, inside the run's own insert and after it:
// run_id has a foreign key to the run. Zero rows means another replica fired
// the row first, or it was cancelled or expired meanwhile, and the run is
// rolled back. Two concurrent fires serialise on the row lock this UPDATE
// takes; the second re-reads state after the first commits and changes
// nothing.
func linkDeferredFire(ctx context.Context, tx *sql.Tx, id, runID runv1.ULID) error {
	res, err := tx.ExecContext(ctx, `
		UPDATE deferred_runs SET state = 'submitted', run_id = $2, finished_at = now()
		WHERE id = $1 AND state IN `+waitingStates, id, runID)
	if err != nil {
		return fmt.Errorf("store: fire deferred run %s: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrDeferredSettled
	}
	return nil
}

func (s *Store) queryDeferred(ctx context.Context, query string, args ...any) ([]DeferredRun, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list deferred runs: %w", err)
	}
	defer rows.Close()

	out := []DeferredRun{}
	for rows.Next() {
		d, err := scanDeferred(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func scanDeferred(row rowScanner) (DeferredRun, error) {
	var (
		d         DeferredRun
		waits     []string
		live      []string
		runs      []string
		open      []string
		notBefore sql.NullTime
		runID     sql.NullString
		finished  sql.NullTime
	)
	err := row.Scan(&d.ID, &d.ParentRunID, &d.Template, pgArray(&waits), pgArray(&live),
		pgArray(&runs), pgArray(&open), &notBefore, &d.GiveUpAt, &d.State, &runID, &d.Reason,
		&d.CreatedBy, &d.CreatedAt, &finished)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return DeferredRun{}, err
		}
		return DeferredRun{}, fmt.Errorf("store: scan deferred run: %w", err)
	}
	d.WaitForLocks = toULIDs(waits)
	d.LiveLocks = toULIDs(live)
	d.WaitForRuns = toULIDs(runs)
	d.UnfinishedRuns = toULIDs(open)
	d.NotBefore = timePtr(notBefore)
	d.RunID = runv1.ULID(runID.String)
	d.FinishedAt = timePtr(finished)
	return d, nil
}

func ulidArray(ids []runv1.ULID) string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, string(id))
	}
	return textArray(out)
}

func toULIDs(in []string) []runv1.ULID {
	out := make([]runv1.ULID, 0, len(in))
	for _, s := range in {
		out = append(out, runv1.ULID(s))
	}
	return out
}
