package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Sessions (0031_sessions.sql, run store contract §11 "Sessions").
//
// run_messages has four writers and no others: AppendMessage (a person's
// message), FetchMessages (a controller took them), RecordTurn (a turn
// answered them) and the runs_session_end trigger (the run ended first). Each
// of the three statements here takes the run's row lock, the one the report
// paths serialise on, so a message is never accepted by a run that is ending
// and the person's seq never has a gap.

// sessionAdmitKey is the advisory lock admission takes to count the open
// sessions and insert one more, so two admissions cannot both take the last
// place.
const sessionAdmitKey int64 = 5502817734019264411

// Message authors.
const (
	AuthorPerson = "person"
	AuthorAgent  = "agent"
)

// States of a person's message.
const (
	MessageQueued      = "queued"
	MessageDelivered   = "delivered"
	MessageAnswered    = "answered"
	MessageUndelivered = "undelivered"
)

// ErrSessionNotOpen is a message or a close for a run whose session cannot
// take one: the run has none, has ended, or is closing.
var ErrSessionNotOpen = errors.New("store: the run's session is not open")

// TooManyPendingError is a message refused because the run already holds the
// most unanswered ones it may.
type TooManyPendingError struct{ Limit int }

func (e *TooManyPendingError) Error() string {
	return fmt.Sprintf("store: the session already holds %d unanswered messages", e.Limit)
}

// SessionLimitError is a run with a session refused at admission because the
// installation already has its maximum open.
type SessionLimitError struct{ Limit int }

func (e *SessionLimitError) Error() string {
	return fmt.Sprintf("store: %d sessions are open, the installation's limit", e.Limit)
}

// RunSession is a run's session as the run row records it.
type RunSession struct {
	Spec             runv1.SessionSpec
	UserSeq          int64
	AnsweredSeq      int64
	Turn             int32
	State            runv1.SessionState
	EndReason        runv1.SessionEndReason
	CloseRequestedAt *time.Time
	CloseRequestedBy string
}

// Open reports whether the session can still take a message, given the run's
// status.
func (s RunSession) Open(status string) bool {
	return !isTerminalStatus(status) && s.CloseRequestedAt == nil && s.EndReason == ""
}

// Message is one message of a run's session.
type Message struct {
	ID     runv1.ULID
	RunID  runv1.ULID
	Author string
	// Seq is a person's message's; zero for the agent's.
	Seq int64
	// Turn is the agent's message's turn, or the turn that answered a
	// person's; zero for a person's not yet answered.
	Turn int32
	Text string
	// State is a person's message's; empty for the agent's.
	State       string
	ReplyState  runv1.TurnState
	Questions   []runv1.TurnQuestion
	ExitCode    *int32
	CreatedBy   string
	CreatedAt   time.Time
	DeliveredAt *time.Time
	AnsweredAt  *time.Time
}

// checkOpenSessions refuses a run with a session once limit are open. Called
// by InsertRun, in its transaction.
func checkOpenSessions(ctx context.Context, tx *sql.Tx, limit int) error {
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, sessionAdmitKey); err != nil {
		return fmt.Errorf("store: take the session admission lock: %w", err)
	}
	var open int
	if err := tx.QueryRowContext(ctx, `
		SELECT count(*) FROM runs
		WHERE spec ? 'session'
		  AND status IN ('Queued', 'Leased', 'Dispatched', 'Starting', 'Running', 'Unknown')`).
		Scan(&open); err != nil {
		return fmt.Errorf("store: count open sessions: %w", err)
	}
	if open >= limit {
		return &SessionLimitError{Limit: limit}
	}
	return nil
}

// AppendMessage stores a person's message to a run's session and returns it.
// It refuses with ErrNotFound for no such run, ErrSessionNotOpen for a run
// whose session cannot take it, and TooManyPendingError when maxPending are
// already unanswered.
func (s *Store) AppendMessage(ctx context.Context, runID runv1.ULID, text, by string, maxPending int) (Message, error) {
	var m Message
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var (
			hasSession       bool
			status           string
			closeAt          sql.NullTime
			endReason        sql.NullString
			userSeq, answerd int64
		)
		err := tx.QueryRowContext(ctx, `
			SELECT spec ? 'session', status, session_close_requested_at, session_end_reason,
			       session_user_seq, session_answered_seq
			FROM runs WHERE id = $1 FOR UPDATE`, runID).
			Scan(&hasSession, &status, &closeAt, &endReason, &userSeq, &answerd)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("store: lock run %s for a message: %w", runID, err)
		}
		if !hasSession || isTerminalStatus(status) || closeAt.Valid || endReason.Valid {
			return ErrSessionNotOpen
		}
		if maxPending > 0 && userSeq-answerd >= int64(maxPending) {
			return &TooManyPendingError{Limit: maxPending}
		}

		m = Message{ID: newID(), RunID: runID, Author: AuthorPerson, Seq: userSeq + 1,
			Text: text, State: MessageQueued, CreatedBy: by}
		if _, err := tx.ExecContext(ctx,
			`UPDATE runs SET session_user_seq = $2 WHERE id = $1`, runID, m.Seq); err != nil {
			return fmt.Errorf("store: advance the message seq of %s: %w", runID, err)
		}
		if err := tx.QueryRowContext(ctx, `
			INSERT INTO run_messages (id, run_id, author, seq, text, state, created_by)
			VALUES ($1, $2, 'person', $3, $4, 'queued', $5)
			RETURNING created_at`, m.ID, runID, m.Seq, text, by).Scan(&m.CreatedAt); err != nil {
			return fmt.Errorf("store: insert a message of %s: %w", runID, err)
		}
		return nil
	})
	return m, err
}

// Messages lists a run's session in order, those after the message `after`
// (empty for the start), at most limit.
func (s *Store) Messages(ctx context.Context, runID, after runv1.ULID, limit int) ([]Message, error) {
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, run_id, author, seq, turn, text, state, reply_state, questions, exit_code,
		       created_by, created_at, delivered_at, answered_at
		FROM run_messages
		WHERE run_id = $1 AND ($2::text = '' OR id > $2::text)
		ORDER BY id LIMIT $3`, runID, string(after), limit)
	if err != nil {
		return nil, fmt.Errorf("store: list the messages of %s: %w", runID, err)
	}
	defer rows.Close()

	var out []Message
	for rows.Next() {
		var (
			m                       Message
			seq                     sql.NullInt64
			turn, exit              sql.NullInt32
			state, replyState       sql.NullString
			questions               []byte
			delivered, answeredTime sql.NullTime
		)
		if err := rows.Scan(&m.ID, &m.RunID, &m.Author, &seq, &turn, &m.Text, &state, &replyState,
			&questions, &exit, &m.CreatedBy, &m.CreatedAt, &delivered, &answeredTime); err != nil {
			return nil, fmt.Errorf("store: scan a message: %w", err)
		}
		m.Seq = seq.Int64
		m.Turn = turn.Int32
		m.State = state.String
		m.ReplyState = runv1.TurnState(replyState.String)
		m.ExitCode = int32Ptr(exit)
		m.DeliveredAt = timePtr(delivered)
		m.AnsweredAt = timePtr(answeredTime)
		if len(questions) > 0 {
			if err := json.Unmarshal(questions, &m.Questions); err != nil {
				return nil, fmt.Errorf("store: decode the questions of message %s: %w", m.ID, err)
			}
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// FetchMessages is the controller's read: the person's messages above after,
// in seq order, at most limit, for the cluster that holds the run at epoch.
// What it returns is marked delivered.
func (s *Store) FetchMessages(ctx context.Context, runID, clusterID runv1.ULID, epoch, after int64,
	limit int) ([]runv1.SessionMessage, error) {
	var out []runv1.SessionMessage
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		locked, err := lockRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		if err := owns(locked, clusterID, epoch); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT seq, text, created_at FROM run_messages
			WHERE run_id = $1 AND author = 'person' AND seq > $2
			  AND state IN ('queued', 'delivered', 'answered')
			ORDER BY seq LIMIT $3`, runID, after, limit)
		if err != nil {
			return fmt.Errorf("store: read the messages of %s: %w", runID, err)
		}
		for rows.Next() {
			var m runv1.SessionMessage
			if err := rows.Scan(&m.Seq, &m.Text, &m.CreatedAt); err != nil {
				rows.Close()
				return fmt.Errorf("store: scan a message of %s: %w", runID, err)
			}
			out = append(out, m)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("store: read the messages of %s: %w", runID, err)
		}
		if len(out) == 0 {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE run_messages SET state = 'delivered', delivered_at = now()
			WHERE run_id = $1 AND author = 'person' AND state = 'queued' AND seq <= $2`,
			runID, out[len(out)-1].Seq); err != nil {
			return fmt.Errorf("store: mark the messages of %s delivered: %w", runID, err)
		}
		return nil
	})
	return out, err
}

// RecordTurn applies one finished turn reported by the cluster holding the run
// at epoch: the agent's reply becomes its message for the turn, every person's
// message up to the turn's consumedSeq is answered by it, and the run's turn
// and answered seq rise. A turn already recorded changes nothing, and reports
// that duplicate is true; the rises are GREATEST, so turns may arrive in any
// order.
func (s *Store) RecordTurn(ctx context.Context, runID, clusterID runv1.ULID, epoch int64,
	t runv1.TurnReport) (duplicate bool, err error) {
	questions, err := marshalQuestions(t.Reply.Questions)
	if err != nil {
		return false, err
	}
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		locked, err := lockRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		if err := owns(locked, clusterID, epoch); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO run_messages (id, run_id, author, turn, text, reply_state, questions,
			                          exit_code, created_by)
			VALUES ($1, $2, 'agent', $3, $4, $5, $6::jsonb, $7, 'agent')
			ON CONFLICT (run_id, turn) WHERE author = 'agent' DO NOTHING`,
			newID(), runID, t.Turn, t.Reply.Text, string(t.Reply.State), questions, t.ExitCode)
		if err != nil {
			return fmt.Errorf("store: record turn %d of %s: %w", t.Turn, runID, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			duplicate = true
			return nil
		}
		if t.ConsumedSeq > 0 {
			if _, err := tx.ExecContext(ctx, `
				UPDATE run_messages SET state = 'answered', turn = $3, answered_at = now()
				WHERE run_id = $1 AND author = 'person' AND seq <= $2
				  AND state IN ('queued', 'delivered')`, runID, t.ConsumedSeq, t.Turn); err != nil {
				return fmt.Errorf("store: mark the messages of %s answered: %w", runID, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE runs SET session_turn = GREATEST(session_turn, $2),
			                session_answered_seq = GREATEST(session_answered_seq, LEAST($3, session_user_seq))
			WHERE id = $1`, runID, t.Turn, t.ConsumedSeq); err != nil {
			return fmt.Errorf("store: advance the turn of %s: %w", runID, err)
		}
		return recordRateLimits(ctx, tx, runID, t.Usage)
	})
	return duplicate, err
}

func marshalQuestions(qs []runv1.TurnQuestion) ([]byte, error) {
	if len(qs) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(qs)
	if err != nil {
		return nil, fmt.Errorf("store: encode questions: %w", err)
	}
	return b, nil
}

// owns is VerifyOwnership's rule against a locked row.
func owns(l lockedRun, clusterID runv1.ULID, epoch int64) error {
	if epoch != l.Epoch {
		return &EpochError{Got: epoch, Current: l.Epoch, Status: l.Status}
	}
	if l.ClusterID != "" && l.ClusterID != clusterID {
		return &OwnershipError{Holder: l.ClusterID, Caller: clusterID, Current: l.Epoch}
	}
	return nil
}

// RequestSessionClose records that a run's session is to take no more turns.
// The first request wins; a repeat changes nothing and is not an error. A run
// whose session is not open is ErrSessionNotOpen, and no run ErrNotFound.
func (s *Store) RequestSessionClose(ctx context.Context, runID runv1.ULID, by string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var (
			hasSession bool
			status     string
			closeAt    sql.NullTime
			endReason  sql.NullString
		)
		err := tx.QueryRowContext(ctx, `
			SELECT spec ? 'session', status, session_close_requested_at, session_end_reason
			FROM runs WHERE id = $1 FOR UPDATE`, runID).Scan(&hasSession, &status, &closeAt, &endReason)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("store: lock run %s for a close: %w", runID, err)
		}
		if closeAt.Valid {
			return nil
		}
		if !hasSession || isTerminalStatus(status) || endReason.Valid {
			return ErrSessionNotOpen
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE runs SET session_close_requested_at = now(), session_close_requested_by = $2
			WHERE id = $1`, runID, by); err != nil {
			return fmt.Errorf("store: record the close of %s: %w", runID, err)
		}
		return nil
	})
}

// SetSessionState records where a session is, from an observation the
// cluster holding the run at epoch made. A stale epoch changes nothing.
func (s *Store) SetSessionState(ctx context.Context, runID runv1.ULID, epoch int64, obs clusterv1.SessionObservation) error {
	if _, err := s.db.ExecContext(ctx, `
		UPDATE runs SET session_state = $3, session_turn = GREATEST(session_turn, $4)
		WHERE id = $1 AND lease_epoch = $2 AND spec ? 'session'
		  AND status NOT IN ('Succeeded', 'Failed', 'TimedOut', 'Cancelled')`,
		runID, epoch, string(obs.State), obs.Turn); err != nil {
		return fmt.Errorf("store: record the session state of %s: %w", runID, err)
	}
	return nil
}

// endSession records the session summary of a completion, in its transaction.
func endSession(ctx context.Context, tx *sql.Tx, runID runv1.ULID, sum *runv1.SessionSummary) error {
	if sum == nil {
		return nil
	}
	var reason any
	if sum.EndReason != "" {
		reason = string(sum.EndReason)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE runs SET session_end_reason = COALESCE(session_end_reason, $2),
		                session_turn = GREATEST(session_turn, $3),
		                session_state = NULL
		WHERE id = $1 AND spec ? 'session'`, runID, reason, sum.Turns); err != nil {
		return fmt.Errorf("store: record the end of the session of %s: %w", runID, err)
	}
	return nil
}
