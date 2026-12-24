package store

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Marks of the secrets a run was given (migration 0037).
//
// The pod masks everything it uploads, but a progress line goes from the agent
// straight to the backend. To mask it here the backend has to recognise the
// values this run was handed, and reading them again would not do: a key may
// have been rotated since the lease, a git token erased, and the run's own MCP
// token is kept only as a hash.
//
// So each value leaves a mark when it is handed out: its length and a keyed
// digest. A line is searched by digesting every piece of it that has the length
// of a mark. No value is stored, and without the KEK the marks say nothing
// about one.

const (
	// minMarkedBytes is the shortest value worth masking, the image's own
	// floor (image/entrypoint/redact.go): below it the false positives cost
	// more than the protection.
	minMarkedBytes = 8
	// secretMask is what replaces a secret, the image's own mask.
	secretMask = "***"
)

// ErrNoSecretMarks is a run whose secrets this process cannot recognise: it was
// leased before marks were kept, or under another KEK.
var ErrNoSecretMarks = errors.New("store: the secrets of this run are not known")

// SecretMarks recognises the secrets one run was given.
type SecretMarks struct {
	runID    runv1.ULID
	key      []byte
	byLength map[int]map[string]bool
}

// foldSpace is text as a status line holds it: one line, single spaces. Values
// are folded the same way before they are marked, or one with a line break in
// it would never be found.
func foldSpace(text string) string { return strings.Join(strings.Fields(text), " ") }

// secretMarkKey is derived from the KEK rather than being it. An installation
// without a KEK holds no managed secret and mints no git token; what is left to
// mark there is the run's own random token, which a plain digest protects.
func (s *Store) secretMarkKey() []byte {
	mac := hmac.New(sha256.New, s.kek)
	mac.Write([]byte("haliphron run secret mark v1"))
	return mac.Sum(nil)
}

func secretDigest(key []byte, runID runv1.ULID, value string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(runID))
	mac.Write([]byte{0})
	mac.Write([]byte(value))
	return mac.Sum(nil)
}

// MarkRunSecrets records that a run was given these values. A value too short
// to mask, or too long to fit in a status line, leaves no mark.
func (s *Store) MarkRunSecrets(ctx context.Context, runID runv1.ULID, values ...string) error {
	return s.markRunSecrets(ctx, s.db, runID, values...)
}

func (s *Store) markRunSecrets(ctx context.Context, q execer, runID runv1.ULID, values ...string) error {
	key := s.secretMarkKey()
	for _, value := range values {
		value = foldSpace(value)
		if len(value) < minMarkedBytes || len(value) > MaxProgressBytes {
			continue
		}
		if _, err := q.ExecContext(ctx, `
			INSERT INTO run_secret_marks (run_id, kek_id, length, digest)
			VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
			runID, s.kekID, len(value), secretDigest(key, runID, value)); err != nil {
			return fmt.Errorf("store: mark the secrets of %s: %w", runID, err)
		}
	}
	return nil
}

// RunSecretMarks reads a run's marks. ErrNoSecretMarks when it has none, or has
// one this process cannot check: every lease leaves at least the mark of the
// run's own MCP token, so an empty answer means "unknown" and never "none".
func (s *Store) RunSecretMarks(ctx context.Context, runID runv1.ULID) (SecretMarks, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT kek_id, length, digest FROM run_secret_marks WHERE run_id = $1`, runID)
	if err != nil {
		return SecretMarks{}, fmt.Errorf("store: read the secret marks of %s: %w", runID, err)
	}
	defer rows.Close()

	marks := SecretMarks{runID: runID, key: s.secretMarkKey(), byLength: map[int]map[string]bool{}}
	for rows.Next() {
		var (
			kekID  string
			length int
			digest []byte
		)
		if err := rows.Scan(&kekID, &length, &digest); err != nil {
			return SecretMarks{}, fmt.Errorf("store: scan a secret mark of %s: %w", runID, err)
		}
		if kekID != s.kekID {
			return SecretMarks{}, ErrNoSecretMarks
		}
		if marks.byLength[length] == nil {
			marks.byLength[length] = map[string]bool{}
		}
		marks.byLength[length][string(digest)] = true
	}
	if err := rows.Err(); err != nil {
		return SecretMarks{}, fmt.Errorf("store: read the secret marks of %s: %w", runID, err)
	}
	if len(marks.byLength) == 0 {
		return SecretMarks{}, ErrNoSecretMarks
	}
	return marks, nil
}

// Mask returns text, folded to one line, with every marked value replaced.
//
// Longest first, so that a secret containing another one is masked whole rather
// than leaving its tail exposed.
func (m SecretMarks) Mask(text string) string {
	text = foldSpace(text)
	lengths := make([]int, 0, len(m.byLength))
	for length := range m.byLength {
		lengths = append(lengths, length)
	}
	slices.Sort(lengths)
	slices.Reverse(lengths)

	for _, length := range lengths {
		var out strings.Builder
		at := 0
		for at+length <= len(text) {
			if m.byLength[length][string(secretDigest(m.key, m.runID, text[at:at+length]))] {
				out.WriteString(secretMask)
				at += length
				continue
			}
			out.WriteByte(text[at])
			at++
		}
		out.WriteString(text[at:])
		text = out.String()
	}
	return text
}
