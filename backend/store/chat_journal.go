package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// The chat journal: what a bot on a platform without a history API was shown,
// so its threads can be read back. The semantics are at the top of
// db/migrations/0029_telegram.sql.
//
// A row's text is what a person wrote. Nothing here logs it, and no error
// carries it.

// ChatJournalTextBytes bounds one row's text, as the column does.
const ChatJournalTextBytes = 65536

// ChatJournalFile is a file attached to a journalled message: what the
// platform said about it, never its bytes.
type ChatJournalFile struct {
	ID        string `json:"id"`
	Name      string `json:"name,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
}

// ChatJournalPost is one journalled message.
type ChatJournalPost struct {
	Platform  string
	MessageID string
	ChannelID string
	// ThreadID is the thread the message belongs to: its own MessageID when
	// it starts one.
	ThreadID  string
	UserID    string
	Username  string
	Text      string
	Files     []ChatJournalFile
	FromSelf  bool
	FromBot   bool
	System    bool
	Kind      string
	CreatedAt time.Time
}

// RecordChatPost writes a message into the journal. A message already there
// keeps its thread and its author and takes the new text, files and kind: a
// second record of the same message is an edit, or a redelivery that changes
// nothing.
func (s *Store) RecordChatPost(ctx context.Context, p ChatJournalPost) error {
	if len(p.Text) > ChatJournalTextBytes {
		p.Text = cutUTF8(p.Text, ChatJournalTextBytes)
	}
	files := p.Files
	if files == nil {
		files = []ChatJournalFile{}
	}
	rawFiles, err := json.Marshal(files)
	if err != nil {
		return fmt.Errorf("store: encode the files of %s: %w", p.MessageID, err)
	}
	created := p.CreatedAt
	if created.IsZero() {
		created = time.Now()
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO chat_journal (platform, message_id, channel_id, thread_id, user_id, username,
		                          text, files, from_self, from_bot, system, kind, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10, $11, $12, $13)
		ON CONFLICT (tenant_id, platform, message_id) DO UPDATE SET
		       text = EXCLUDED.text, files = EXCLUDED.files,
		       kind = CASE WHEN EXCLUDED.kind <> '' THEN EXCLUDED.kind ELSE chat_journal.kind END`,
		p.Platform, p.MessageID, p.ChannelID, p.ThreadID, cutUTF8(p.UserID, 64), cutUTF8(p.Username, 256),
		p.Text, string(rawFiles), p.FromSelf, p.FromBot, p.System, cutUTF8(p.Kind, 32), created)
	if err != nil {
		return fmt.Errorf("store: journal chat message %s: %w", p.MessageID, err)
	}
	return nil
}

// ChatJournalThreadOf is the thread a journalled message belongs to, or
// ErrNotFound when the message is not in the journal.
func (s *Store) ChatJournalThreadOf(ctx context.Context, platform, messageID string) (string, error) {
	var thread string
	err := s.db.QueryRowContext(ctx,
		`SELECT thread_id FROM chat_journal WHERE platform = $1 AND message_id = $2`,
		platform, messageID).Scan(&thread)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("store: read the thread of chat message %s: %w", messageID, err)
	}
	return thread, nil
}

// ChatJournalThread returns a thread's messages, oldest first: its root, when
// the root is a message, and every message in it. At most limit of the newest
// are returned; the prompt quotes the end of a thread, not its beginning.
func (s *Store) ChatJournalThread(ctx context.Context, platform, threadID string, limit int) (
	[]ChatJournalPost, error) {

	rows, err := s.db.QueryContext(ctx, `
		SELECT * FROM (
		  SELECT `+chatJournalColumns+`
		    FROM chat_journal
		   WHERE platform = $1 AND thread_id = $2
		   ORDER BY created_at DESC, message_id DESC
		   LIMIT $3
		) newest ORDER BY created_at, message_id`, platform, threadID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: read chat thread %s: %w", threadID, err)
	}
	return scanChatJournal(rows)
}

// ChatJournalRoots returns a channel's messages that started a thread at or
// after since, oldest first, at most limit.
func (s *Store) ChatJournalRoots(ctx context.Context, platform, channelID string, since time.Time,
	limit int) ([]ChatJournalPost, error) {

	rows, err := s.db.QueryContext(ctx, `
		SELECT `+chatJournalColumns+`
		  FROM chat_journal
		 WHERE platform = $1 AND channel_id = $2 AND thread_id = message_id AND created_at >= $3
		 ORDER BY created_at, message_id
		 LIMIT $4`, platform, channelID, since, limit)
	if err != nil {
		return nil, fmt.Errorf("store: read recent chat posts of %s: %w", channelID, err)
	}
	return scanChatJournal(rows)
}

// PruneChatJournal deletes a platform's rows recorded before the cutoff, in
// batches, and returns how many went.
func (s *Store) PruneChatJournal(ctx context.Context, platform string, before time.Time) (int64, error) {
	var total int64
	for {
		res, err := s.db.ExecContext(ctx, `
			DELETE FROM chat_journal
			 WHERE ctid IN (SELECT ctid FROM chat_journal
			                 WHERE platform = $1 AND recorded_at < $2
			                 LIMIT 1000)`, platform, before)
		if err != nil {
			return total, fmt.Errorf("store: prune the chat journal: %w", err)
		}
		n, _ := res.RowsAffected()
		total += n
		if n < 1000 {
			return total, nil
		}
	}
}

const chatJournalColumns = `platform, message_id, channel_id, thread_id, user_id, username, text, files,
		       from_self, from_bot, system, kind, created_at`

func scanChatJournal(rows *sql.Rows) ([]ChatJournalPost, error) {
	defer rows.Close()
	var out []ChatJournalPost
	for rows.Next() {
		var (
			p     ChatJournalPost
			files []byte
		)
		if err := rows.Scan(&p.Platform, &p.MessageID, &p.ChannelID, &p.ThreadID, &p.UserID, &p.Username,
			&p.Text, &files, &p.FromSelf, &p.FromBot, &p.System, &p.Kind, &p.CreatedAt); err != nil {
			return nil, fmt.Errorf("store: scan the chat journal: %w", err)
		}
		if len(files) > 0 {
			if err := json.Unmarshal(files, &p.Files); err != nil {
				return nil, fmt.Errorf("store: decode the files of %s: %w", p.MessageID, err)
			}
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read the chat journal: %w", err)
	}
	return out, nil
}

// cutUTF8 shortens s to at most n bytes without splitting a character.
func cutUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}

// SessionLock is a session-level advisory lock held on a connection of its
// own. It lasts until Release, or until the connection is lost, which the
// database takes as a release: Alive is how the holder finds out.
type SessionLock struct {
	conn *sql.Conn
	key  int64
}

// TryHoldSessionLock takes the advisory lock key if no other session holds
// it. ok is false, with no error, when another does.
//
// It is for work only one replica may do at a time and that is not a
// transaction: Telegram's long poll, which refuses a second concurrent
// consumer. Correctness never rests on it — whatever the holder does is
// fenced in the store — only the waste of two holders does.
func (s *Store) TryHoldSessionLock(ctx context.Context, key int64) (*SessionLock, bool, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("store: open a connection for a session lock: %w", err)
	}
	var ok bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&ok); err != nil {
		_ = conn.Close()
		return nil, false, fmt.Errorf("store: take session lock: %w", err)
	}
	if !ok {
		_ = conn.Close()
		return nil, false, nil
	}
	return &SessionLock{conn: conn, key: key}, true, nil
}

// Alive reports whether the lock is still held. A session-level lock lasts
// as long as its session, and only Release unlocks it, so the session
// answering is the lock being held.
func (l *SessionLock) Alive(ctx context.Context) error {
	if _, err := l.conn.ExecContext(ctx, `SELECT 1`); err != nil {
		return fmt.Errorf("store: check session lock: %w", err)
	}
	return nil
}

// Release gives the lock up and returns its connection to the pool. The
// connection is closed rather than reused if the unlock fails, which releases
// the lock as surely.
func (l *SessionLock) Release() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := l.conn.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, l.key); err != nil {
		_ = l.conn.Raw(func(any) error { return driver.ErrBadConn })
	}
	_ = l.conn.Close()
}
