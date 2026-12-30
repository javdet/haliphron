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

// Runs: admission, placement, the operator's two verbs, and the reads the API
// and the UI are built on.
//
// Admission writes the three groups of columns exactly once between them:
// spec and the promoted fields are frozen by the guard trigger from the moment
// of the INSERT, ownership is written by the lease path, and observation by
// the report path. The separation is the whole design of the table, and it is
// why nothing here touches status beyond the initial Queued.

// NewRun is an admitted run, ready to be written.
type NewRun struct {
	ID          runv1.ULID
	ParentRunID runv1.ULID
	Depth       int16

	CreatedBy  string
	CreatedVia string
	Priority   int32

	Spec json.RawMessage
	// Prompt is the task, and the reason the artifact store is not on the path
	// to starting a run any more. Bounded by run.MaxPromptBytes at admission,
	// which is what keeps it insertable and what keeps the per-run Secret the
	// controller builds from it under the 1 MiB Kubernetes cap.
	Prompt       string
	PromptSHA256 []byte

	Agent          runv1.AgentType
	Model          string
	Role           string
	RepoURL        string
	RepoProvider   runv1.GitProvider
	BaseBranch     string
	TimeoutSeconds int32
	MaxCostUSD     runv1.MoneyUSD

	// MaxOpenSessions, for a run with a session, is the installation's limit
	// on open sessions: the insert is refused with SessionLimitError when
	// that many are open. Zero for a one-shot run.
	MaxOpenSessions int

	// ModelCredential is the model key admission chose for the run, empty when
	// it found none. Fixed here, so the key a run is leased with does not
	// change when its role is edited while it waits.
	ModelCredential string

	// AllowedRoles is the role limit of the caller that admitted a root run,
	// nil for none. Ignored for a child, which takes its parent's in the
	// insert statement: a run's own token cannot widen what its children may
	// be, whatever its caller passes here.
	AllowedRoles []string

	// StartableRoles is what the run's role says in canStart: nil when it does
	// not say, and the run takes its parent's in the insert statement; empty
	// for a run that starts nothing.
	StartableRoles []string

	// ReadableRuns are the runs a continuation may read beside its own
	// children: the ones it was started after.
	ReadableRuns []runv1.ULID

	// ClusterID is placement's answer, if there was one at admission. A run
	// admitted while no cluster is eligible waits unassigned rather than being
	// refused: clusters come and go, and a request that fails because a
	// controller is mid-rollout is a request that should have waited.
	ClusterID runv1.ULID

	// MaxChildren is the fan-out ceiling admission is applying, passed in
	// rather than known here: the number is policy and belongs to app, while
	// counting and inserting without a gap between them is something only a
	// transaction can do. Ignored when ParentRunID is empty.
	MaxChildren int32

	// ChatTrigger is the chat message this run answers, claimed beforehand by
	// ClaimChatTrigger. It is linked in the same transaction as the insert: a
	// run that commits without its link is a run nobody will reply about.
	ChatTrigger *ChatTriggerKey

	// ScheduleID is the schedule the run was admitted from, by a fire or by
	// an operator's "run now".
	ScheduleID runv1.ULID
	// ScheduleFire, when set, is the scheduled fire this run is: the schedule
	// is advanced in the same transaction, fenced on what the scheduler read,
	// and the insert is rolled back with ErrScheduleSettled if the fence is
	// lost. Unset for "run now", which leaves the schedule's slot alone.
	ScheduleFire *ScheduleFire

	// DeferredID, when set, is the deferred run this run is the fire of: the
	// row is marked submitted in the same transaction, fenced on its still
	// waiting, and the insert is rolled back with ErrDeferredSettled if the
	// fence is lost.
	DeferredID runv1.ULID

	// AlertReceiverID is the alert receiver whose notification the run was
	// admitted for, and AlertFire the alerts it claims: they are claimed in
	// the same transaction, and the insert is rolled back with
	// AlertSettledError if another run claimed any of them first.
	AlertReceiverID runv1.ULID
	AlertFire       *AlertFire
	// ChatAlertReply is the reply the run owes in the receiver's chat
	// channel, written in the same transaction, right after the claim: a run
	// never commits without the reply it owes, and a reply is never owed for a
	// run that rolled back.
	ChatAlertReply *ChatAlertReply

	// TrackerTriggerID is the tracker trigger whose rule asked for the run, and
	// TrackerFire the issue it is for. The trigger's limits, and that nothing
	// else is working on the issue, are checked in the same transaction, and
	// the insert is rolled back with TrackerSkippedError or TrackerLimitError
	// if they do not hold. Ignored for a child, which takes its parent's.
	TrackerTriggerID runv1.ULID
	TrackerFire      *TrackerFire

	// Inputs is the run's manifest: the files stored under its prefix at
	// admission. Written in the same transaction as the run, which also closes
	// the upload ledger row BeginInputUpload opened, so a run never commits
	// without its manifest and stored objects are never orphaned by a commit.
	Inputs []RunInput
}

// ErrTooManyChildren is a child run refused because its parent has already
// started as many as it may.
var ErrTooManyChildren = errors.New("store: the parent run has started its full complement of children")

// InsertRun writes an admitted run.
//
// It is a transaction for one statement's worth of work because of the second
// one: a child run is admitted only if its parent is under the fan-out ceiling,
// and counting outside the transaction that inserts would let a parent issuing
// concurrent run_agent calls have every one of them read the same count and
// pass. The parent row is locked first, which serialises its siblings against
// each other, and against a cancel of the parent's tree: a parent cancelled that
// way starts nothing more, and the insert is refused with ErrTreeCancelled.
//
// A run admitted from a chat message links that message in the same
// transaction, and is rolled back with ErrChatTriggerSettled if the message
// was answered in the meantime. A child of a run started from chat inherits
// its parent's reply as a follow-up, in the same transaction for the same
// reason.
//
// A scheduled fire advances its schedule here too, and for the same reason
// again: a fire whose run committed without the advance would be fired a
// second time by the next replica to look. A deferred run's fire marks its row
// submitted here, for that reason once more, and a run admitted for an
// Alertmanager notification claims its alerts' throttle windows here, and
// records the reply it owes in its receiver's chat channel.
//
// A run admitted for a tracker's issue checks here that nothing else is working
// on the issue and that its trigger is within its limits, under the trigger's
// row lock, and records the delivery. The issue is written on the run, and a
// child takes its parent's in the insert statement, like the lineage.
//
// A run admitted with input files writes its manifest here, for the same
// reason a chat-started run links its message here.
//
// The run's lineage — its ancestors, root first — is written here and nowhere
// else, from the parent row in the insert statement itself. It is what run
// notes are read along, and it is immutable once written (0018). Its role
// limit is written the same way: a root run's from the request, a child's
// from its parent's row, and immutable once written (0028). What it may start
// is its role's to say, and its parent's row where the role does not (0042).
func (s *Store) InsertRun(ctx context.Context, r NewRun) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if r.MaxOpenSessions > 0 {
			if err := checkOpenSessions(ctx, tx, r.MaxOpenSessions); err != nil {
				return err
			}
		}
		if r.TrackerFire != nil {
			if err := linkTrackerFire(ctx, tx, r.TrackerTriggerID, *r.TrackerFire); err != nil {
				return err
			}
		}
		if r.ParentRunID != "" {
			if err := lockParent(ctx, tx, r.ParentRunID); err != nil {
				return err
			}
		}
		if r.ParentRunID != "" && r.MaxChildren > 0 {
			if err := checkChildBudget(ctx, tx, r.ParentRunID, r.DeferredID, r.MaxChildren); err != nil {
				return err
			}
		}
		if r.ScheduleFire != nil {
			if err := linkScheduleFire(ctx, tx, r.ScheduleID, *r.ScheduleFire); err != nil {
				return err
			}
		}
		if err := insertRun(ctx, tx, r); err != nil {
			if (r.ScheduleID != "" || r.AlertReceiverID != "") && isForeignKeyViolation(err) {
				// "Run now" on a schedule deleted under it, or a
				// notification for a receiver deleted under it.
				return ErrNotFound
			}
			return err
		}
		if len(r.Inputs) > 0 {
			if err := insertRunInputs(ctx, tx, r.ID, r.Inputs); err != nil {
				return err
			}
		}
		if r.TrackerFire != nil {
			d := r.TrackerFire.Delivery
			d.TriggerID, d.Outcome, d.RunID, d.Reason = r.TrackerTriggerID, TrackerSubmitted, r.ID, ""
			if err := recordTrackerDelivery(ctx, tx, d); err != nil {
				return err
			}
		}
		if r.AlertFire != nil {
			if err := linkAlertFire(ctx, tx, r.AlertReceiverID, r.ID, *r.AlertFire); err != nil {
				return err
			}
		}
		if r.ChatAlertReply != nil {
			if err := linkChatAlertReply(ctx, tx, *r.ChatAlertReply, r.ID); err != nil {
				return err
			}
		}
		if r.ScheduleFire != nil {
			if err := recordScheduleRun(ctx, tx, r.ScheduleID, r.ID); err != nil {
				return err
			}
		}
		if r.DeferredID != "" {
			if err := linkDeferredFire(ctx, tx, r.DeferredID, r.ID); err != nil {
				return err
			}
		}
		if r.ChatTrigger != nil {
			return linkChatTrigger(ctx, tx, *r.ChatTrigger, r.ID)
		}
		if r.ParentRunID != "" {
			return linkChatFollowUp(ctx, tx, r.ParentRunID, r.ID)
		}
		return nil
	})
}

// checkChildBudget refuses a child once the parent has started its full
// complement. It counts children ever started rather than children still
// running: a ceiling on the concurrent ones bounds nothing, because an agent
// can start them, wait, and start more for as long as its token lives.
//
// The work it deferred and that has not started counts too, except the row this
// run is the fire of. Otherwise a run could start its last child in the place
// its continuation was given, and the continuation would be refused when it is
// due, with nobody left to tell.
//
// The caller holds the parent's lock (lockParent), and it is what makes the
// count mean anything: a parent making several run_agent calls at once has them
// queue there rather than each reading a count taken before any of them
// inserted.
func checkChildBudget(ctx context.Context, tx *sql.Tx, parent, firing runv1.ULID, limit int32) error {
	var started int32
	if err := tx.QueryRowContext(ctx,
		`SELECT (SELECT count(*) FROM runs WHERE parent_run_id = $1)
		      + (SELECT count(*) FROM deferred_runs
		         WHERE parent_run_id = $1 AND state IN `+waitingStates+` AND id::text <> $2::text)`,
		parent, string(firing)).Scan(&started); err != nil {
		return fmt.Errorf("store: count children of %s: %w", parent, err)
	}
	if started >= limit {
		return ErrTooManyChildren
	}
	return nil
}

func insertRun(ctx context.Context, tx *sql.Tx, r NewRun) error {
	provider := r.RepoProvider
	if provider == "" {
		provider = runv1.GitProviderNone
	}
	var issueKey, issueURL string
	if r.TrackerFire != nil {
		issueKey, issueURL = r.TrackerFire.Delivery.IssueKey, r.TrackerFire.IssueURL
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO runs (id, parent_run_id, depth, created_by, created_via, priority,
		                  spec, prompt, prompt_sha256, agent, model, role_name,
		                  repo_url, repo_provider, base_branch,
		                  timeout_seconds, max_cost_usd, cluster_id, schedule_id, alert_receiver_id,
		                  model_credential, status, lineage, allowed_roles, readable_runs,
		                  startable_roles, tracker_trigger_id, tracker_issue_key, tracker_issue_url)
		VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8, $9, $10, $11, $12,
		        $13, $14, $15, $16, $17::numeric, $18, $19, $21, $22, 'Queued',
		        coalesce((SELECT (p.lineage::text[] || p.id::text)::ulid[]
		                  FROM runs p WHERE p.id = $20), '{}'),
		        CASE WHEN $20 IS NULL THEN $23::text[]
		             ELSE (SELECT p.allowed_roles FROM runs p WHERE p.id = $20) END,
		        $24::text[]::ulid[],
		        coalesce($25::text[], (SELECT p.startable_roles FROM runs p WHERE p.id = $20)),
		        CASE WHEN $20 IS NULL THEN $26::text
		             ELSE (SELECT p.tracker_trigger_id::text FROM runs p WHERE p.id = $20) END,
		        CASE WHEN $20 IS NULL THEN $27::text
		             ELSE (SELECT p.tracker_issue_key FROM runs p WHERE p.id = $20) END,
		        CASE WHEN $20 IS NULL THEN $28::text
		             ELSE (SELECT p.tracker_issue_url FROM runs p WHERE p.id = $20) END)`,
		r.ID, nullString(string(r.ParentRunID)), r.Depth, r.CreatedBy, r.CreatedVia, r.Priority,
		[]byte(r.Spec), r.Prompt, r.PromptSHA256, string(r.Agent), r.Model, nullString(r.Role),
		nullString(r.RepoURL), string(provider), nullString(r.BaseBranch),
		r.TimeoutSeconds, nullString(string(r.MaxCostUSD)), nullString(string(r.ClusterID)),
		nullString(string(r.ScheduleID)), nullString(string(r.ParentRunID)),
		nullString(string(r.AlertReceiverID)), nullString(r.ModelCredential),
		rolesArray(r.AllowedRoles), ulidArray(r.ReadableRuns), rolesArray(r.StartableRoles),
		nullString(string(r.TrackerTriggerID)), nullString(issueKey), nullString(issueURL))
	if err != nil {
		return fmt.Errorf("store: insert run %s: %w", r.ID, err)
	}
	return nil
}

// Run is a run as everything outside the lease path reads it.
type Run struct {
	ID          runv1.ULID
	ParentRunID runv1.ULID
	Depth       int16

	CreatedBy  string
	CreatedVia string
	Priority   int32
	ScheduleID runv1.ULID
	// AlertReceiverID is the alert receiver whose notification started the run.
	AlertReceiverID runv1.ULID
	// TrackerTriggerID is the tracker trigger that started the run, or the
	// first of the runs that started it, and TrackerIssueKey and URL the issue
	// they are for. The issue stays when the trigger is deleted.
	TrackerTriggerID runv1.ULID
	TrackerIssueKey  string
	TrackerIssueURL  string

	Spec         json.RawMessage
	PromptSHA256 []byte

	Agent          runv1.AgentType
	Model          string
	Role           string
	RepoURL        string
	RepoProvider   runv1.GitProvider
	BaseBranch     string
	TimeoutSeconds int32
	MaxCostUSD     runv1.MoneyUSD
	// ModelCredential is the model key the run was admitted with.
	ModelCredential string
	// AllowedRoles is the role limit the run was admitted under, nil for
	// none. Its own per-run token is held to it.
	AllowedRoles []string
	// StartableRoles is the roles the run may start others under: nil for any,
	// empty for none.
	StartableRoles []string
	// ReadableRuns are the runs this one was started to continue after. Its
	// own token reads them, beside itself and its children.
	ReadableRuns []runv1.ULID
	// ContinuedBy is the work the run deferred, started or still waiting: its
	// status says how it exited, and this says that the work goes on.
	ContinuedBy []Continuation

	ClusterID     runv1.ULID
	Epoch         int64
	Attempt       int32
	AckDeadline   *time.Time
	LeaseDeadline *time.Time

	Status        string
	StatusReason  string
	StatusMessage string
	FailureClass  runv1.FailureClass
	ExitCode      *int32
	ObservedPhase runv1.Phase

	CancelRequestedAt *time.Time
	CancelReason      string
	// TreeCancelledAt is when the run was reached by a cancel of a tree it is
	// in. A run that had already ended has it too: it starts nothing more.
	TreeCancelledAt *time.Time

	ResultSummary string
	// ResultRef is a URI carrying its scheme — file://runs/… or s3://bucket/runs/…
	// — so a row read years later says which store wrote it rather than leaving
	// the reader to assume today's mode.
	ResultRef string

	CostUSD          runv1.MoneyUSD
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	NumTurns         int32

	// Progress is the latest status line the run reported, nil before the
	// first.
	Progress *RunProgress

	// RetryPending is whether the last attempt failed and the controller may
	// still start another by itself: the status is terminal and the run is not
	// over.
	RetryPending         bool
	CompletionReceivedAt *time.Time
	CreatedAt            time.Time
	QueuedAt             time.Time
	StartedAt            *time.Time
	FinishedAt           *time.Time
	UpdatedAt            time.Time

	// Session is the run's session, nil for a one-shot run.
	Session *RunSession
}

// Continuation is a deferred run of a run: waiting, or the run it became.
type Continuation struct {
	DeferredID runv1.ULID `json:"deferred_id"`
	State      string     `json:"state"`
	// RunID is empty while it waits, and when that run was deleted.
	RunID runv1.ULID `json:"run_id,omitempty"`
}

// ReportedStatus is the status as a caller outside the database sees it: the
// stored value, except that a terminal run whose report has not arrived is
// CompletedWithoutResult. The run_status domain deliberately has no value for
// that — it is the absence of a completion, not a state of the run — and this
// is the one place the distinction is made visible.
func (r Run) ReportedStatus() string {
	if r.ObservedPhase.IsTerminal() && r.CompletionReceivedAt == nil {
		return clusterv1.StatusCompletedWithoutResult
	}
	return r.Status
}

var runColumns = `
	SELECT id, parent_run_id, depth, created_by, created_via, priority, schedule_id,
	       alert_receiver_id, tracker_trigger_id, tracker_issue_key, tracker_issue_url,
	       spec, prompt_sha256, agent, model, role_name,
	       repo_url, repo_provider, base_branch,
	       timeout_seconds, max_cost_usd, model_credential, allowed_roles, readable_runs::text[],
	       startable_roles,
	       cluster_id, lease_epoch, attempt, ack_deadline, lease_deadline,
	       status, status_reason, status_message, failure_class, exit_code, observed_phase,
	       cancel_requested_at, cancel_reason, tree_cancelled_at,
	       result_summary, result_ref,
	       cost_usd, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, num_turns,
	       completion_received_at, created_at, queued_at, started_at, finished_at, updated_at,
	       spec -> 'session', session_user_seq, session_answered_seq, session_turn, session_state,
	       session_end_reason, session_close_requested_at, session_close_requested_by,
	       (SELECT p.message FROM run_progress p WHERE p.run_id = runs.id),
	       (SELECT p.reported_at FROM run_progress p WHERE p.run_id = runs.id),
	       (SELECT json_agg(json_build_object('deferred_id', d.id, 'run_id', coalesce(d.run_id::text, ''),
	                          'state', CASE d.state WHEN 'waiting_runs' THEN 'waiting' ELSE d.state END)
	                        ORDER BY d.created_at, d.id)
	        FROM deferred_runs d
	        WHERE d.parent_run_id = runs.id AND d.state IN ('waiting', 'waiting_runs', 'submitted')),
	       ` + retryPending("runs")

// RunByID reads one run.
func (s *Store) RunByID(ctx context.Context, id runv1.ULID) (Run, error) {
	row := s.db.QueryRowContext(ctx, runColumns+` FROM runs WHERE id = $1`, id)
	r, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, ErrNotFound
	}
	return r, err
}

// RunFilter is the run list as the API and the UI ask for it.
type RunFilter struct {
	Status []string
	Role   string
	// Roles keeps the runs admitted under one of these roles, for a caller
	// limited to them. Nil keeps every run; a list that is set never keeps
	// a run without a role.
	Roles    []string
	Agent    runv1.AgentType
	Cluster  runv1.ULID
	Parent   runv1.ULID
	Schedule runv1.ULID
	// AlertReceiver is the receiver whose notifications started the runs.
	AlertReceiver runv1.ULID
	// TrackerTrigger and IssueKey find the runs a tracker trigger started and
	// the ones that work on one issue, the runs those started included.
	TrackerTrigger runv1.ULID
	IssueKey       string
	Query          string
	Limit          int
	// Before pages backwards through identifiers. ULIDs sort by mint time, so
	// a cursor is the last id of the previous page and needs no sort key of
	// its own.
	Before runv1.ULID
}

// ListRuns returns a page, newest first.
//
// Neither prompt nor result_summary is selected. Both are up to 64 KiB or more
// and TOAST moves them out of line, so wide columns cost the list nothing —
// provided the list does not ask for them, which is a rule about the query
// rather than about the schema. The prompt in particular is read in exactly two
// places: the lease that hands it to a cluster, and the one detail endpoint
// that shows a user what they asked for.
func (s *Store) ListRuns(ctx context.Context, f RunFilter) ([]Run, error) {
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	var (
		where []string
		args  []any
	)
	add := func(clause string, value any) {
		args = append(args, value)
		where = append(where, fmt.Sprintf(clause, len(args)))
	}
	if len(f.Status) > 0 {
		add("status = ANY($%d::text[]::run_status[])", textArray(f.Status))
	}
	if f.Role != "" {
		add("role_name = $%d", f.Role)
	}
	if f.Roles != nil {
		add("role_name = ANY($%d::text[])", textArray(f.Roles))
	}
	if f.Agent != "" {
		add("agent = $%d::agent_type", string(f.Agent))
	}
	if f.Cluster != "" {
		add("cluster_id = $%d", string(f.Cluster))
	}
	if f.Parent != "" {
		add("parent_run_id = $%d", string(f.Parent))
	}
	if f.Schedule != "" {
		add("schedule_id = $%d", string(f.Schedule))
	}
	if f.AlertReceiver != "" {
		add("alert_receiver_id = $%d", string(f.AlertReceiver))
	}
	if f.TrackerTrigger != "" {
		add("tracker_trigger_id = $%d", string(f.TrackerTrigger))
	}
	if f.IssueKey != "" {
		add("tracker_issue_key = $%d", f.IssueKey)
	}
	if f.Before != "" {
		add("id < $%d", string(f.Before))
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		// A substring match over the two fields an operator actually searches
		// by. It is a scan over the filtered set and is honest about being
		// one: full-text search over runs is a phase 2 feature that comes with
		// an index, and an index added on a hunch is an index nobody measured.
		args = append(args, q)
		n := len(args)
		where = append(where, fmt.Sprintf(
			"(repo_url ILIKE '%%' || $%d || '%%' OR model ILIKE '%%' || $%d || '%%')", n, n))
	}

	query := runColumns + ` FROM runs`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	args = append(args, limit)
	query += fmt.Sprintf(" ORDER BY created_at DESC, id DESC LIMIT $%d", len(args))

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list runs: %w", err)
	}
	defer rows.Close()

	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RequestCancel records the intent. Cancellation is state rather than a
// message: the command is regenerated from this column on every heartbeat
// until the phase is terminal, which is why the contract gives commands no
// acknowledgement and why there is no command queue to keep in agreement.
func (s *Store) RequestCancel(ctx context.Context, id runv1.ULID, by, reason string, grace int32) (Run, error) {
	var out Run
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		locked, err := lockRun(ctx, tx, id)
		if err != nil {
			return err
		}
		if locked.Phase.IsTerminal() || isTerminalStatus(locked.Status) {
			// Already over. Saying so is more useful than accepting an
			// instruction that will never be delivered.
			return ErrRunTerminal
		}

		cancel := requestCancel
		if locked.Status == clusterv1.StatusQueued {
			cancel = cancelQueued
		}
		if err := cancel(ctx, tx, []runv1.ULID{id}, by, reason, grace); err != nil {
			return err
		}
		if err := cancelContinuation(ctx, tx, id, by, "the run that deferred this work was cancelled"); err != nil {
			return err
		}

		if err := appendAudit(ctx, tx, AuditEntry{
			Actor: by, ActorKind: "user", Action: AuditRunCancelled,
			SubjectKind: "run", SubjectID: string(id), RunID: id,
			Payload: map[string]any{"reason": reason, "status": locked.Status},
		}); err != nil {
			return err
		}

		out, err = readRun(ctx, tx, id)
		return err
	})
	return out, err
}

// cancelQueued ends runs that have not been leased yet, here and now: there is
// no Job to kill and nothing to send a command to, and leaving one Queued would
// hand it out afterwards. The caller holds the rows' locks.
func cancelQueued(ctx context.Context, tx *sql.Tx, ids []runv1.ULID, by, reason string, grace int32) error {
	if len(ids) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE runs SET
			status               = 'Cancelled',
			observed_phase       = NULL,
			cancel_requested_at  = now(),
			cancel_requested_by  = $2,
			cancel_reason        = $3,
			cancel_grace_seconds = $4,
			finished_at          = now(),
			status_reason        = 'CancelledBeforeDispatch'
		WHERE id = ANY($1::text[])`, ulidArray(ids), by, nullString(reason), grace); err != nil {
		return fmt.Errorf("store: cancel queued runs: %w", err)
	}
	return nil
}

// requestCancel records the intent on runs a cluster holds. The caller holds
// the rows' locks.
func requestCancel(ctx context.Context, tx *sql.Tx, ids []runv1.ULID, by, reason string, grace int32) error {
	if len(ids) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE runs SET
			cancel_requested_at  = COALESCE(cancel_requested_at, now()),
			cancel_requested_by  = $2,
			cancel_reason        = $3,
			cancel_grace_seconds = $4
		WHERE id = ANY($1::text[])`, ulidArray(ids), by, nullString(reason), grace); err != nil {
		return fmt.Errorf("store: request cancel: %w", err)
	}
	return nil
}

// ErrRunTerminal is an operation on a run that has already ended.
var ErrRunTerminal = errors.New("store: run has already ended")

// Retry starts a new ownership of a finished or stuck run.
//
// The epoch rises because ownership is being revoked, and the attempt resets
// with it: the pair is what makes the previous holder's late report compare as
// stale rather than as equal. The observation is cleared as well — without
// that, the new attempt's Pending would lose to the old attempt's terminal
// rank and the run would never move. The ack-expiry count is cleared too: the
// ceiling is on the scanner repeating itself, and a retry is a person deciding
// to try again. So is a cancel of the tree the run was in: the run retried may
// start children again, and the rest of the tree stays cancelled.
func (s *Store) Retry(ctx context.Context, id runv1.ULID, by string) (Run, error) {
	var out Run
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		locked, err := lockRun(ctx, tx, id)
		if err != nil {
			return err
		}

		agent, err := runAgent(ctx, tx, id)
		if err != nil {
			return err
		}
		needs, err := runEnvironments(ctx, tx, id)
		if err != nil {
			return err
		}
		cluster, err := pickCluster(ctx, tx, id, agent, needs)
		if err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE runs SET
				status              = 'Queued',
				lease_epoch         = lease_epoch + 1,
				attempt             = 1,
				ack_expiries        = 0,
				cluster_id          = $2,
				observed_phase      = NULL,
				status_reason       = 'OperatorRetry',
				status_message      = NULL,
				failure_class       = 'none',
				exit_code           = NULL,
				cancel_requested_at = NULL,
				cancel_requested_by = NULL,
				cancel_reason       = NULL,
				tree_cancelled_at   = NULL,
				tree_cancelled_by   = NULL,
				tree_cancel_reason  = NULL,
				ack_deadline        = NULL,
				lease_deadline      = NULL,
				queued_at           = now(),
				started_at          = NULL,
				finished_at         = NULL,
				completion_received_at = NULL
			WHERE id = $1`, id, nullString(string(cluster))); err != nil {
			return fmt.Errorf("store: retry %s: %w", id, err)
		}
		// The next lease mints its own token. The one of the ownership that just
		// ended may still be live: it is kept while a local retry could use it.
		if err := revokeRunTokens(ctx, tx, id); err != nil {
			return err
		}
		// Its locks as well: they may have been kept for a local retry, and the
		// run now goes back to the queue with nothing working on them.
		if _, err := tx.ExecContext(ctx, `DELETE FROM resource_locks WHERE run_id = $1`, id); err != nil {
			return fmt.Errorf("store: release the locks of %s: %w", id, err)
		}
		if err := cancelContinuation(ctx, tx, id, by, "the run that deferred this work was retried"); err != nil {
			return err
		}

		if err := appendAudit(ctx, tx, AuditEntry{
			Actor: by, ActorKind: "user", Action: AuditRunRetried,
			SubjectKind: "run", SubjectID: string(id), RunID: id,
			Payload: map[string]any{"previousEpoch": locked.Epoch, "previousStatus": locked.Status},
		}); err != nil {
			return err
		}

		out, err = readRun(ctx, tx, id)
		return err
	})
	return out, err
}

// MarkUnknown is the backend losing sight of a run: the cluster it belongs to
// did not mention it in a complete report.
//
// observed_phase is deliberately untouched, exactly as in expire_lease. The
// rank stays where it was, so the report that arrives if the cluster comes back
// compares equal and is applied as an idempotent repeat — which clears Unknown.
// Giving Unknown a rank of its own would make that recovery a phase regression
// and the run would be stuck in it forever.
func (s *Store) MarkUnknown(ctx context.Context, ids []runv1.ULID, reason string) error {
	if len(ids) == 0 {
		return nil
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `
				UPDATE runs SET status = 'Unknown', status_reason = $2
				WHERE id = $1 AND status IN ('Dispatched', 'Starting', 'Running')`,
				id, reason); err != nil {
				return fmt.Errorf("store: mark %s unknown: %w", id, err)
			}
			if err := appendAudit(ctx, tx, AuditEntry{
				Actor: "expiry", ActorKind: "system", Action: AuditRunUnknown,
				SubjectKind: "run", SubjectID: string(id), RunID: id,
				Payload: map[string]any{"reason": reason},
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// ActiveRun is a run the backend believes a cluster is working on.
type ActiveRun struct {
	RunID             runv1.ULID
	Epoch             int64
	Attempt           int32
	Status            string
	Phase             runv1.Phase
	CancelRequestedAt *time.Time
	CancelReason      string
	CancelGrace       int32

	// The session's part, for the messages and closeSession commands.
	HasSession              bool
	SessionUserSeq          int64
	SessionAnsweredSeq      int64
	SessionCloseRequestedAt *time.Time
}

// Acked reports whether the cluster has confirmed it holds this work. Only an
// acknowledged run may be concluded missing from a complete heartbeat: a run
// leased a moment ago is one the controller has not had a chance to mention.
func (a ActiveRun) Acked() bool { return a.Status != clusterv1.StatusLeased }

// ActiveRuns is what the backend considers this cluster to be running. It is
// the left-hand side of the heartbeat reconciliation in section 8.
func (s *Store) ActiveRuns(ctx context.Context, clusterID runv1.ULID) ([]ActiveRun, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, lease_epoch, attempt, status, observed_phase,
		       cancel_requested_at, cancel_reason, cancel_grace_seconds,
		       spec ? 'session', session_user_seq, session_answered_seq, session_close_requested_at
		FROM runs
		WHERE cluster_id = $1
		  AND status IN ('Leased', 'Dispatched', 'Starting', 'Running', 'Unknown')`, clusterID)
	if err != nil {
		return nil, fmt.Errorf("store: active runs for %s: %w", clusterID, err)
	}
	defer rows.Close()

	var out []ActiveRun
	for rows.Next() {
		var (
			a         ActiveRun
			phase     sql.NullString
			cancelled sql.NullTime
			reason    sql.NullString
			grace     sql.NullInt32
			closeAt   sql.NullTime
		)
		if err := rows.Scan(&a.RunID, &a.Epoch, &a.Attempt, &a.Status, &phase,
			&cancelled, &reason, &grace,
			&a.HasSession, &a.SessionUserSeq, &a.SessionAnsweredSeq, &closeAt); err != nil {
			return nil, fmt.Errorf("store: scan active run: %w", err)
		}
		a.Phase = runv1.Phase(phase.String)
		a.CancelRequestedAt = timePtr(cancelled)
		a.CancelReason = reason.String
		a.CancelGrace = grace.Int32
		a.SessionCloseRequestedAt = timePtr(closeAt)
		out = append(out, a)
	}
	return out, rows.Err()
}

// PendingResult is a run that ended without its report. The contents are in
// storage — the pod writes them before it calls back — so this is a read the
// backend owes itself rather than a failure.
type PendingResult struct {
	RunID   runv1.ULID
	Epoch   int64
	Attempt int32
	Phase   runv1.Phase
}

// PendingResults lists them, oldest first.
func (s *Store) PendingResults(ctx context.Context, limit int) ([]PendingResult, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, lease_epoch, attempt, observed_phase
		FROM runs
		WHERE status IN ('Succeeded', 'Failed', 'TimedOut', 'Cancelled')
		  AND completion_received_at IS NULL
		  AND observed_phase IS NOT NULL
		ORDER BY finished_at
		LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("store: pending results: %w", err)
	}
	defer rows.Close()

	var out []PendingResult
	for rows.Next() {
		var (
			p     PendingResult
			phase sql.NullString
		)
		if err := rows.Scan(&p.RunID, &p.Epoch, &p.Attempt, &phase); err != nil {
			return nil, fmt.Errorf("store: scan pending result: %w", err)
		}
		p.Phase = runv1.Phase(phase.String)
		out = append(out, p)
	}
	return out, rows.Err()
}

// PlaceQueued assigns a cluster to runs that are waiting for one, and returns
// how many found a home.
//
// Placement is separate from leasing because the lease statement selects by
// cluster_id: a run with no cluster is invisible to every poll, which is
// exactly the behaviour wanted while no cluster can run it. The partial index
// on (status='Queued' AND cluster_id IS NULL) is this query's index.
func (s *Store) PlaceQueued(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = 100
	}
	placed := 0
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, agent::text, `+runEnvironmentsExpr+` FROM runs
			WHERE status = 'Queued' AND cluster_id IS NULL
			ORDER BY created_at
			FOR UPDATE SKIP LOCKED
			LIMIT $1`, limit)
		if err != nil {
			return fmt.Errorf("store: select runs needing placement: %w", err)
		}
		type pending struct {
			id    runv1.ULID
			agent string
			needs []string
		}
		var waiting []pending
		for rows.Next() {
			var p pending
			if err := rows.Scan(&p.id, &p.agent, pgArray(&p.needs)); err != nil {
				rows.Close()
				return fmt.Errorf("store: scan run needing placement: %w", err)
			}
			waiting = append(waiting, p)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("store: rows needing placement: %w", err)
		}

		for _, p := range waiting {
			cluster, err := pickCluster(ctx, tx, p.id, p.agent, p.needs)
			if err != nil {
				return err
			}
			if cluster == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE runs SET cluster_id = $2 WHERE id = $1`, p.id, cluster); err != nil {
				return fmt.Errorf("store: place %s: %w", p.id, err)
			}
			placed++
		}
		return nil
	})
	return placed, err
}

// pickCluster chooses where a run should go: active, with room, able to run
// this agent, carrying every environment the run needs, and not one that has
// already refused this run.
//
// needs is passed rather than read from the run because admission places a run
// before its row exists.
//
// The exclusion check is the reason placement is a query rather than a column
// on the run. A negative ack that did not exclude would offer the same lease to
// the same cluster forever, and the run would cycle between two states until
// somebody looked at it.
func pickCluster(ctx context.Context, tx *sql.Tx, runID runv1.ULID, agent string, needs []string) (runv1.ULID, error) {
	var id sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT c.id FROM clusters c
		WHERE c.status = 'Active'
		  AND NOT c.quota_exhausted
		  AND (cardinality(c.runtimes) = 0 OR $2 = ANY (c.runtimes::text[]))
		  AND c.environments @> $3::text[]
		  AND NOT EXISTS (
		        SELECT 1 FROM run_cluster_exclusions e
		        WHERE e.run_id = $1 AND e.cluster_id = c.id)
		ORDER BY c.free_slots DESC, c.last_lease_at NULLS FIRST, c.registered_at
		LIMIT 1`, runID, agent, textArray(needs)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("store: pick a cluster for %s: %w", runID, err)
	}
	return runv1.ULID(id.String), nil
}

func runAgent(ctx context.Context, tx *sql.Tx, id runv1.ULID) (string, error) {
	var agent string
	if err := tx.QueryRowContext(ctx, `SELECT agent::text FROM runs WHERE id = $1`, id).Scan(&agent); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("store: read agent of %s: %w", id, err)
	}
	return agent, nil
}

func isTerminalStatus(status string) bool {
	switch status {
	case clusterv1.StatusSucceeded, clusterv1.StatusFailed,
		clusterv1.StatusTimedOut, clusterv1.StatusCancelled:
		return true
	}
	return false
}

func readRun(ctx context.Context, q queryer, id runv1.ULID) (Run, error) {
	row := q.QueryRowContext(ctx, runColumns+` FROM runs WHERE id = $1`, id)
	r, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, ErrNotFound
	}
	return r, err
}

func scanRun(row rowScanner) (Run, error) {
	var (
		r          Run
		parent     sql.NullString
		schedule   sql.NullString
		alertRecv  sql.NullString
		role       sql.NullString
		repoURL    sql.NullString
		baseBranch sql.NullString
		maxCost    sql.NullString
		modelCred  sql.NullString
		cluster    sql.NullString
		ackAt      sql.NullTime
		leaseAt    sql.NullTime
		tracker    sql.NullString
		issueKey   sql.NullString
		issueURL   sql.NullString
		reason     sql.NullString
		message    sql.NullString
		exitCode   sql.NullInt32
		phase      sql.NullString
		cancelAt   sql.NullTime
		cancelWhy  sql.NullString
		treeAt     sql.NullTime
		summary    sql.NullString
		resultRef  sql.NullString
		completed  sql.NullTime
		startedAt  sql.NullTime
		finishedAt sql.NullTime
		sess       sessionColumns
		progress   sql.NullString
		progressAt sql.NullTime
		readable   []string
		continued  []byte
	)
	err := row.Scan(&r.ID, &parent, &r.Depth, &r.CreatedBy, &r.CreatedVia, &r.Priority, &schedule,
		&alertRecv, &tracker, &issueKey, &issueURL, &r.Spec, &r.PromptSHA256, &r.Agent, &r.Model, &role,
		&repoURL, &r.RepoProvider, &baseBranch,
		&r.TimeoutSeconds, &maxCost, &modelCred, pgArray(&r.AllowedRoles), pgArray(&readable),
		pgArrayOrEmpty(&r.StartableRoles),
		&cluster, &r.Epoch, &r.Attempt, &ackAt, &leaseAt,
		&r.Status, &reason, &message, &r.FailureClass, &exitCode, &phase,
		&cancelAt, &cancelWhy, &treeAt,
		&summary, &resultRef,
		&r.CostUSD, &r.InputTokens, &r.OutputTokens, &r.CacheReadTokens, &r.CacheWriteTokens, &r.NumTurns,
		&completed, &r.CreatedAt, &r.QueuedAt, &startedAt, &finishedAt, &r.UpdatedAt,
		&sess.spec, &sess.userSeq, &sess.answeredSeq, &sess.turn, &sess.state,
		&sess.endReason, &sess.closeAt, &sess.closeBy,
		&progress, &progressAt, &continued, &r.RetryPending)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Run{}, err
		}
		return Run{}, fmt.Errorf("store: scan run: %w", err)
	}

	if r.Session, err = sess.decode(); err != nil {
		return Run{}, err
	}
	if len(continued) > 0 {
		if err := json.Unmarshal(continued, &r.ContinuedBy); err != nil {
			return Run{}, fmt.Errorf("store: decode what continues run %s: %w", r.ID, err)
		}
	}
	r.ReadableRuns = toULIDs(readable)
	r.ParentRunID = runv1.ULID(parent.String)
	r.ScheduleID = runv1.ULID(schedule.String)
	r.AlertReceiverID = runv1.ULID(alertRecv.String)
	r.TrackerTriggerID = runv1.ULID(tracker.String)
	r.TrackerIssueKey, r.TrackerIssueURL = issueKey.String, issueURL.String
	r.Role = role.String
	r.RepoURL = repoURL.String
	r.BaseBranch = baseBranch.String
	r.MaxCostUSD = runv1.MoneyUSD(maxCost.String)
	r.ModelCredential = modelCred.String
	r.ClusterID = runv1.ULID(cluster.String)
	r.AckDeadline = timePtr(ackAt)
	r.LeaseDeadline = timePtr(leaseAt)
	r.StatusReason = reason.String
	r.StatusMessage = message.String
	r.ExitCode = int32Ptr(exitCode)
	r.ObservedPhase = runv1.Phase(phase.String)
	r.CancelRequestedAt = timePtr(cancelAt)
	r.CancelReason = cancelWhy.String
	r.TreeCancelledAt = timePtr(treeAt)
	r.ResultSummary = summary.String
	r.ResultRef = resultRef.String
	r.CompletionReceivedAt = timePtr(completed)
	r.StartedAt = timePtr(startedAt)
	r.FinishedAt = timePtr(finishedAt)
	if progress.Valid && progressAt.Valid {
		r.Progress = &RunProgress{Message: progress.String, ReportedAt: progressAt.Time}
	}
	return r, nil
}

// Prompt reads a run's task.
//
// A call of its own rather than a column in runColumns: it is up to 512 KiB,
// every list would carry it, and exactly two callers want it — the lease, which
// gets it from the lease statement, and the detail view, which is one row.
func (s *Store) Prompt(ctx context.Context, id runv1.ULID) (string, error) {
	var prompt string
	err := s.db.QueryRowContext(ctx, `SELECT prompt FROM runs WHERE id = $1`, id).Scan(&prompt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("store: read prompt for %s: %w", id, err)
	}
	return prompt, nil
}

// SetResultRef records where the full result landed, scheme and all.
//
// Written by the artifact path rather than by the completion path: the pod's
// report names a key, and only the backend knows which store that key is in.
func (s *Store) SetResultRef(ctx context.Context, id runv1.ULID, ref string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE runs SET result_ref = $2 WHERE id = $1 AND result_ref IS DISTINCT FROM $2`, id, ref)
	if err != nil {
		return fmt.Errorf("store: set result ref for %s: %w", id, err)
	}
	return nil
}

// SelectCluster picks a cluster for a run that is not yet placed. It is
// pickCluster with a transaction of its own, for the admission path, which
// places a run at the moment it is written rather than waiting for the
// placement loop to come round.
func (s *Store) SelectCluster(ctx context.Context, runID runv1.ULID, agent runv1.AgentType,
	environments []string) (runv1.ULID, error) {
	var out runv1.ULID
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		id, err := pickCluster(ctx, tx, runID, string(agent), environments)
		out = id
		return err
	})
	return out, err
}

// VerifyOwnership is the pair of checks a run-scoped call makes when it is not
// going to write: the epoch is current and the caller is the holder. It reads
// without a lock, because a call that changes nothing has nothing to serialise
// against.
func (s *Store) VerifyOwnership(ctx context.Context, runID, clusterID runv1.ULID, epoch int64) (Run, error) {
	r, err := s.RunByID(ctx, runID)
	if err != nil {
		return Run{}, err
	}
	if epoch != r.Epoch {
		return r, &EpochError{Got: epoch, Current: r.Epoch, Status: r.Status}
	}
	if r.ClusterID != "" && r.ClusterID != clusterID {
		return r, &OwnershipError{Holder: r.ClusterID, Caller: clusterID, Current: r.Epoch}
	}
	return r, nil
}

// Attempt is one row of the ledger: what happened on one try, under one
// ownership, and what it cost.
type Attempt struct {
	Attempt   int32
	Epoch     int64
	ClusterID runv1.ULID
	Phase     runv1.Phase
	Reason    string
	Message   string

	JobName  string
	PodName  string
	NodeName string

	ExitCode     *int32
	FailureClass runv1.FailureClass

	CostUSD      runv1.MoneyUSD
	InputTokens  int64
	OutputTokens int64

	DeclaredMs *int64
	ObservedMs *int64

	StartedAt            *time.Time
	FinishedAt           *time.Time
	CompletionReceivedAt *time.Time
}

// Attempts returns a run's ledger, in the order the attempts happened.
func (s *Store) Attempts(ctx context.Context, id runv1.ULID) ([]Attempt, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT attempt, lease_epoch, cluster_id, phase, reason, message,
		       job_name, pod_name, node_name, exit_code, failure_class,
		       cost_usd, input_tokens, output_tokens,
		       declared_duration_ms, observed_duration_ms,
		       started_at, finished_at, completion_received_at
		FROM run_attempts WHERE run_id = $1
		ORDER BY lease_epoch, attempt`, id)
	if err != nil {
		return nil, fmt.Errorf("store: read attempts of %s: %w", id, err)
	}
	defer rows.Close()

	var out []Attempt
	for rows.Next() {
		var (
			a          Attempt
			phase      sql.NullString
			reason     sql.NullString
			message    sql.NullString
			job        sql.NullString
			pod        sql.NullString
			node       sql.NullString
			exitCode   sql.NullInt32
			declared   sql.NullInt64
			observed   sql.NullInt64
			startedAt  sql.NullTime
			finishedAt sql.NullTime
			completed  sql.NullTime
		)
		if err := rows.Scan(&a.Attempt, &a.Epoch, &a.ClusterID, &phase, &reason, &message,
			&job, &pod, &node, &exitCode, &a.FailureClass,
			&a.CostUSD, &a.InputTokens, &a.OutputTokens,
			&declared, &observed, &startedAt, &finishedAt, &completed); err != nil {
			return nil, fmt.Errorf("store: scan attempt: %w", err)
		}
		a.Phase = runv1.Phase(phase.String)
		a.Reason, a.Message = reason.String, message.String
		a.JobName, a.PodName, a.NodeName = job.String, pod.String, node.String
		a.ExitCode = int32Ptr(exitCode)
		if declared.Valid {
			a.DeclaredMs = &declared.Int64
		}
		if observed.Valid {
			a.ObservedMs = &observed.Int64
		}
		a.StartedAt, a.FinishedAt = timePtr(startedAt), timePtr(finishedAt)
		a.CompletionReceivedAt = timePtr(completed)
		out = append(out, a)
	}
	return out, rows.Err()
}

// runEnvironmentsExpr is the names of a runs row's spec.runtime.environments,
// as text[]. Read from the spec rather than kept in a column of its own: the
// spec is the one place the run's needs are written, and placement is the only
// reader.
const runEnvironmentsExpr = `ARRAY(SELECT e->>'name' FROM jsonb_array_elements(
	COALESCE(spec->'runtime'->'environments', '[]'::jsonb)) e)`

// runEnvironments reads the environments a stored run needs.
func runEnvironments(ctx context.Context, tx *sql.Tx, id runv1.ULID) ([]string, error) {
	var needs []string
	err := tx.QueryRowContext(ctx,
		`SELECT `+runEnvironmentsExpr+` FROM runs WHERE id = $1`, id).Scan(pgArray(&needs))
	if err != nil {
		return nil, fmt.Errorf("store: read the environments of %s: %w", id, err)
	}
	return needs, nil
}

// sessionColumns are the session's columns of a run row, as scanned.
type sessionColumns struct {
	spec                 []byte
	userSeq, answeredSeq int64
	turn                 int32
	state, endReason     sql.NullString
	closeAt              sql.NullTime
	closeBy              sql.NullString
}

func (c sessionColumns) decode() (*RunSession, error) {
	if len(c.spec) == 0 || string(c.spec) == "null" {
		return nil, nil
	}
	out := &RunSession{
		UserSeq: c.userSeq, AnsweredSeq: c.answeredSeq, Turn: c.turn,
		State:            runv1.SessionState(c.state.String),
		EndReason:        runv1.SessionEndReason(c.endReason.String),
		CloseRequestedAt: timePtr(c.closeAt),
		CloseRequestedBy: c.closeBy.String,
	}
	if err := json.Unmarshal(c.spec, &out.Spec); err != nil {
		return nil, fmt.Errorf("store: decode spec.session: %w", err)
	}
	return out, nil
}
