package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Run progress: the latest status line a run reported, and the chat post that
// shows it. The semantics are in docs/contracts/run-store.md and at the top of
// db/migrations/0037_run_progress.sql.

// MaxProgressBytes bounds a status line, the column's own bound.
const MaxProgressBytes = 2000

// RunProgress is a status line and when it was reported.
type RunProgress struct {
	Message    string
	ReportedAt time.Time
}

// PutProgress overwrites a run's status line. ErrRunTerminal is a run that has
// already ended, and ErrNotFound one that does not exist.
func (s *Store) PutProgress(ctx context.Context, id runv1.ULID, message string) (time.Time, error) {
	var at time.Time
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO run_progress (run_id, message)
		SELECT id, $2 FROM runs
		 WHERE id = $1 AND status NOT IN ('Succeeded', 'Failed', 'TimedOut', 'Cancelled')
		ON CONFLICT (run_id) DO UPDATE
		   SET message = EXCLUDED.message, seq = run_progress.seq + 1, reported_at = now()
		RETURNING reported_at`, id, message).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := s.RunByID(ctx, id); err != nil {
			return time.Time{}, err
		}
		return time.Time{}, ErrRunTerminal
	}
	if err != nil {
		// The run, never the line: it is text an agent wrote.
		return time.Time{}, fmt.Errorf("store: write the progress of %s: %w", id, err)
	}
	return at, nil
}

// ChatProgress is a status line due in a thread.
type ChatProgress struct {
	ChatTriggerKey
	ChannelID string
	ThreadID  string
	RunID     runv1.ULID
	// PostID is the post that already shows the run's status, empty before
	// the first report is shown.
	PostID  string
	Seq     int64
	Message string
}

// DueChatProgress claims up to limit of a platform's rows whose run has
// reported something the thread does not show yet, and leases each for the
// given duration.
//
// Only runs still working are selected: once a run ends its answer is what the
// thread is owed. A row whose thread is not known yet — an alert's — waits for
// it, and never starts a thread of its own.
func (s *Store) DueChatProgress(ctx context.Context, platform string, limit int,
	lease time.Duration) ([]ChatProgress, error) {

	rows, err := s.db.QueryContext(ctx, `
		WITH due AS (
		    SELECT c.tenant_id, c.platform, c.message_id,
		           coalesce(c.thread_id, o.thread_id) AS thread_id, p.seq, p.message
		      FROM chat_triggers c
		      JOIN runs r ON r.id = c.run_id
		      JOIN run_progress p ON p.run_id = c.run_id
		      LEFT JOIN chat_triggers o
		             ON o.tenant_id = c.tenant_id AND o.platform = c.platform
		            AND o.message_id = c.origin_message_id
		     WHERE c.platform = $3
		       AND c.replied_at IS NULL AND c.abandoned_at IS NULL
		       AND c.next_progress_at <= now()
		       AND p.seq > c.progress_seq
		       AND r.status NOT IN ('Succeeded', 'Failed', 'TimedOut', 'Cancelled')
		       AND coalesce(c.thread_id, o.thread_id) IS NOT NULL
		     ORDER BY c.next_progress_at
		     LIMIT $1
		       FOR UPDATE OF c SKIP LOCKED)
		UPDATE chat_triggers t
		   SET next_progress_at = now() + make_interval(secs => $2)
		  FROM due
		 WHERE t.tenant_id = due.tenant_id AND t.platform = due.platform
		   AND t.message_id = due.message_id
		RETURNING t.platform, t.message_id, t.channel_id, due.thread_id, t.run_id,
		          coalesce(t.progress_post_id, ''), due.seq, due.message`,
		limit, lease.Seconds(), platform)
	if err != nil {
		return nil, fmt.Errorf("store: claim due chat progress: %w", err)
	}
	defer rows.Close()

	var out []ChatProgress
	for rows.Next() {
		var p ChatProgress
		if err := rows.Scan(&p.Platform, &p.MessageID, &p.ChannelID, &p.ThreadID, &p.RunID,
			&p.PostID, &p.Seq, &p.Message); err != nil {
			return nil, fmt.Errorf("store: scan chat progress: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// MarkChatProgress records that the thread shows a run's report seq in postID,
// and holds the next edit back for the given pause. An empty postID forgets
// the post, so the next report makes a new one.
func (s *Store) MarkChatProgress(ctx context.Context, k ChatTriggerKey, postID string, seq int64,
	pause time.Duration) error {

	if _, err := s.db.ExecContext(ctx, `
		UPDATE chat_triggers
		   SET progress_post_id = $3, progress_seq = greatest(progress_seq, $4),
		       next_progress_at = now() + make_interval(secs => $5)
		 WHERE platform = $1 AND message_id = $2`,
		k.Platform, k.MessageID, nullString(postID), seq, pause.Seconds()); err != nil {
		return fmt.Errorf("store: mark chat progress %s: %w", k.MessageID, err)
	}
	return nil
}
