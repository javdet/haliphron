package spool

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// The session area: a session's traffic in both directions (Cluster API §10a).
//
// Inbound, the person's messages, fetched from the backend on a messages
// command and read back by the run's pod over its messages poll. Outbound, the
// pod's finished turns, written here before the pod is answered and forwarded
// to the backend until it has them. Both live under
// <root>/_sessions/<runID>/, apart from the artifacts for the reason the
// inputs are: neither is an artifact, neither spends the run's artifact budget,
// and neither must ever be picked up by Pending.
//
//	_sessions/<runID>/messages/<seq>.json            one SessionMessage
//	_sessions/<runID>/turns/<attempt>-<turn>.json    one SpooledTurn
//
// The numbers in the names are zero-padded, so that the order of a directory
// listing is the order of the messages and of the turns, and the name alone
// is the idempotency key: a message is its seq, a turn its (attempt, turn).
//
// Nothing here logs or returns a message's text or a turn's reply in an
// error: they are what a person and an agent wrote to each other.

const sessionsDir = "_sessions"

const (
	messagesDir = "messages"
	turnsDir    = "turns"
)

// SpooledTurn is one turn waiting to be forwarded: the pod's report as it
// arrived, and the epoch the run held when it arrived, which is the epoch the
// backend is told.
type SpooledTurn struct {
	RunID  runv1.ULID       `json:"runID"`
	Epoch  int64            `json:"epoch"`
	Report runv1.TurnReport `json:"report"`
	At     time.Time        `json:"at"`
}

// sessionRunDir is the directory holding one run's session traffic.
func (s *Spool) sessionRunDir(id runv1.ULID) (string, error) {
	// runDir is the ULID check; the artifact directory itself is not used.
	if _, err := s.runDir(id); err != nil {
		return "", err
	}
	return filepath.Join(s.root, sessionsDir, string(id)), nil
}

func messageName(seq int64) string { return fmt.Sprintf("%020d.json", seq) }

func turnName(attempt, turn int32) string { return fmt.Sprintf("%010d-%010d.json", attempt, turn) }

// WriteMessage spools one of a session's messages, atomically. A message
// already held under the same seq is left as it is: a seq names one message
// for the life of a run, and a fetch that returned it twice returned the same
// one.
func (s *Spool) WriteMessage(id runv1.ULID, m runv1.SessionMessage) error {
	if m.Seq < 1 {
		return fmt.Errorf("spool: a message of %s has seq %d; seqs count from 1", id, m.Seq)
	}
	dir, err := s.sessionRunDir(id)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, messagesDir, messageName(m.Seq))
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("spool: encode a message of %s: %w", id, err)
	}
	return s.publish(path, raw, "a message of "+string(id))
}

// Messages reads the run's messages above after, at most limit of them, in seq
// order. A run with none is an empty list and no error.
func (s *Spool) Messages(id runv1.ULID, after int64, limit int) ([]runv1.SessionMessage, error) {
	dir, err := s.sessionRunDir(id)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(filepath.Join(dir, messagesDir))
	if errors.Is(err, fs.ErrNotExist) {
		return []runv1.SessionMessage{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("spool: list the messages of %s: %w", id, err)
	}
	out := []runv1.SessionMessage{}
	for _, entry := range entries {
		if limit > 0 && len(out) >= limit {
			break
		}
		seq, ok := seqOf(entry)
		if !ok || seq <= after {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, messagesDir, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("spool: read a message of %s: %w", id, err)
		}
		var m runv1.SessionMessage
		if err := json.Unmarshal(raw, &m); err != nil || m.Seq != seq {
			// Written by publish, so never partial. A file that does not
			// parse was not written by this package; it is skipped, and the
			// pod is not handed something nobody fetched.
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

// HighestMessage is the highest seq the volume holds for a run, 0 for none.
// Messages are fetched and written in seq order and seqs have no gaps, so
// every seq below it is held too: a fetch cut short leaves a prefix.
func (s *Spool) HighestMessage(id runv1.ULID) (int64, error) {
	dir, err := s.sessionRunDir(id)
	if err != nil {
		return 0, err
	}
	entries, err := os.ReadDir(filepath.Join(dir, messagesDir))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("spool: list the messages of %s: %w", id, err)
	}
	var highest int64
	for _, entry := range entries {
		if seq, ok := seqOf(entry); ok && seq > highest {
			highest = seq
		}
	}
	return highest, nil
}

func seqOf(entry fs.DirEntry) (int64, bool) {
	name := entry.Name()
	if entry.IsDir() || !strings.HasSuffix(name, ".json") || strings.HasPrefix(name, ".") {
		return 0, false
	}
	seq, err := strconv.ParseInt(strings.TrimSuffix(name, ".json"), 10, 64)
	return seq, err == nil && seq > 0
}

// WriteTurn spools one finished turn, durably, before the pod is answered. It
// reports whether the spool already held this (attempt, turn), in which case
// nothing is written: the pod repeats a report it got no answer to, and the
// first copy is the one being forwarded.
func (s *Spool) WriteTurn(t SpooledTurn) (existed bool, err error) {
	if t.Report.Attempt < 1 || t.Report.Turn < 1 {
		return false, fmt.Errorf("spool: a turn of %s names attempt %d, turn %d", t.RunID, t.Report.Attempt, t.Report.Turn)
	}
	dir, err := s.sessionRunDir(t.RunID)
	if err != nil {
		return false, err
	}
	path := filepath.Join(dir, turnsDir, turnName(t.Report.Attempt, t.Report.Turn))
	if _, err := os.Stat(path); err == nil {
		return true, nil
	}
	if t.At.IsZero() {
		t.At = s.clock().UTC()
	}
	raw, err := json.Marshal(t)
	if err != nil {
		return false, fmt.Errorf("spool: encode a turn of %s: %w", t.RunID, err)
	}
	return false, s.publish(path, raw, "a turn of "+string(t.RunID))
}

// PendingTurns is every spooled turn, grouped by run and in each run in
// (attempt, turn) order, which is the order they are forwarded in.
func (s *Spool) PendingTurns() ([]SpooledTurn, error) {
	area := filepath.Join(s.root, sessionsDir)
	runs, err := os.ReadDir(area)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("spool: list the session area: %w", err)
	}
	var out []SpooledTurn
	for _, run := range runs {
		id := runv1.ULID(run.Name())
		if _, err := s.runDir(id); err != nil || !run.IsDir() {
			continue
		}
		dir := filepath.Join(area, run.Name(), turnsDir)
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("spool: list the turns of %s: %w", id, err)
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") && !strings.HasPrefix(e.Name(), ".") {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			raw, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				return nil, fmt.Errorf("spool: read a turn of %s: %w", id, err)
			}
			var t SpooledTurn
			if err := json.Unmarshal(raw, &t); err != nil || t.RunID != id ||
				name != turnName(t.Report.Attempt, t.Report.Turn) {
				// Not something this package wrote: publish never leaves a
				// partial file. Dropped rather than re-read on every pass.
				_ = os.Remove(filepath.Join(dir, name))
				continue
			}
			out = append(out, t)
		}
	}
	return out, nil
}

// TurnDone drops one forwarded turn. Called only once the backend has it, or
// has said it never will: the spooled copy is the only one there is.
func (s *Spool) TurnDone(id runv1.ULID, attempt, turn int32) error {
	dir, err := s.sessionRunDir(id)
	if err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, turnsDir, turnName(attempt, turn))); err != nil &&
		!errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("spool: drop a turn of %s: %w", id, err)
	}
	return nil
}

// HasPendingTurns reports whether a run still has turns to forward.
func (s *Spool) HasPendingTurns(id runv1.ULID) bool {
	dir, err := s.sessionRunDir(id)
	if err != nil {
		return false
	}
	entries, err := os.ReadDir(filepath.Join(dir, turnsDir))
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") && !strings.HasPrefix(e.Name(), ".") {
			return true
		}
	}
	return false
}

// ForgetSession drops a run's messages and its unforwarded turns. Called when
// the run is finalised — its pod is gone, and nothing will ask for a message
// again — and when it is abandoned, when its turns belong to an epoch the
// backend no longer takes reports under.
func (s *Spool) ForgetSession(id runv1.ULID) error {
	dir, err := s.sessionRunDir(id)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("spool: discard the session of %s: %w", id, err)
	}
	return nil
}

// SweepSessions drops the session traffic of runs this controller no longer
// holds: those keep reports false for and whose directory has not been
// written since before. It returns how many runs' traffic it dropped.
//
// The net under ForgetSession, for a fetch that landed after the run it was
// for had been finalised. The age keeps it off a run being written right now.
func (s *Spool) SweepSessions(keep func(runv1.ULID) bool, before time.Time) (int, error) {
	area := filepath.Join(s.root, sessionsDir)
	entries, err := os.ReadDir(area)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("spool: list the session area: %w", err)
	}
	dropped := 0
	for _, entry := range entries {
		id := runv1.ULID(entry.Name())
		if _, err := s.runDir(id); err != nil || !entry.IsDir() {
			_ = os.RemoveAll(filepath.Join(area, entry.Name()))
			continue
		}
		if keep(id) || s.touchedSince(filepath.Join(area, entry.Name()), before) {
			continue
		}
		if err := s.ForgetSession(id); err != nil {
			return dropped, err
		}
		dropped++
	}
	return dropped, nil
}

// touchedSince reports whether anything under dir was modified at or after
// before. A directory's own time moves only when an entry is added or
// removed in it, so the two subdirectories are looked at too.
func (s *Spool) touchedSince(dir string, before time.Time) bool {
	for _, d := range []string{dir, filepath.Join(dir, messagesDir), filepath.Join(dir, turnsDir)} {
		if info, err := os.Stat(d); err == nil && !info.ModTime().Before(before) {
			return true
		}
	}
	return false
}

// publish writes raw to path atomically: a temporary file in the same
// directory, synced, then renamed over the name. A reader sees the whole file
// or none of it, and a crash leaves at most a temporary file nothing reads.
func (s *Spool) publish(path string, raw []byte, what string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, s.perm|0o111); err != nil {
		return fmt.Errorf("spool: create the directory for %s: %w", what, err)
	}
	tmp, err := os.CreateTemp(dir, ".partial-*")
	if err != nil {
		return fmt.Errorf("spool: open a temporary file for %s: %w", what, err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("spool: write %s: %w", what, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("spool: sync %s: %w", what, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("spool: close %s: %w", what, err)
	}
	if err := os.Chmod(tmpName, s.perm); err != nil {
		return fmt.Errorf("spool: chmod %s: %w", what, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("spool: publish %s: %w", what, err)
	}
	// The rename is durable only once the directory is: a turn the pod was
	// told is safe must still be there after the node loses power.
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
