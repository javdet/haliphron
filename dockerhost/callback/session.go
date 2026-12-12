package callback

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"

	"github.com/automagicops/haliphron/controller/session"
	"github.com/automagicops/haliphron/controller/spool"

	"github.com/automagicops/haliphron/dockerhost/state"
)

// A session's two paths, controller/callback's with the row in place of the
// AgentRun: the same status codes, the same limits from the same function,
// and the same obligation — a turn is answered only once it is on this host's
// disk. Neither logs a message's text or a turn's reply.

// TurnAck is the answer to an accepted turn: on this host's disk.
type TurnAck struct {
	Accepted bool `json:"accepted"`
}

// handleMessages is the container's long poll for the person's messages.
func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	runID := runv1.ULID(q.Get(runv1.QueryRunID))
	if runID == "" {
		http.Error(w, "a messages poll must name its run", http.StatusBadRequest)
		return
	}
	after, ok := nonNegative(q.Get(runv1.QueryAfter))
	if !ok {
		http.Error(w, "after is the highest seq the container holds, a number", http.StatusBadRequest)
		return
	}
	waitSeconds, ok := nonNegative(q.Get(runv1.QueryWait))
	if !ok {
		http.Error(w, "wait is a number of seconds", http.StatusBadRequest)
		return
	}
	row, ok := s.authenticatedRun(ctx, w, r, runID)
	if !ok {
		return
	}
	if row.Spec.Session == nil {
		http.Error(w, "this run has no session", http.StatusConflict)
		return
	}
	if s.Messages == nil {
		s.log().Error("a session's messages were polled and this host has no spool", "runID", runID)
		http.Error(w, "this host holds no messages", http.StatusServiceUnavailable)
		return
	}

	latest := row
	first := true
	resp, err := session.Poll(ctx, time.Duration(waitSeconds)*time.Second, s.PollInterval,
		func(ctx context.Context) ([]runv1.SessionMessage, bool, bool, error) {
			if !first {
				fresh, err := s.Store.Get(ctx, runID)
				if errors.Is(err, state.ErrNotFound) {
					return nil, false, true, nil
				}
				if err != nil {
					return nil, false, false, err
				}
				if fresh.Epoch != row.Epoch {
					return nil, false, true, nil
				}
				latest = &fresh
			}
			first = false
			if latest.IsAbandoned() {
				return nil, false, true, nil
			}
			msgs, err := s.Messages.Messages(runID, after, runv1.MaxMessagesPerFetch)
			return msgs, latest.IsSessionCloseRequested(), false, err
		})
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		s.log().Error("serving a session's messages", "runID", runID, "error", err)
		http.Error(w, "could not read the session's messages", http.StatusServiceUnavailable)
		return
	}

	if len(resp.Messages) > 0 {
		// The container starts a turn with what it was handed; see
		// session.AfterMessages. Bookkeeping only.
		if _, err := s.Store.Mutate(ctx, runID, func(cur *state.Run) bool {
			if cur.Epoch != row.Epoch {
				return false
			}
			if cur.Status.Session == nil {
				cur.Status.Session = &state.SessionStatus{}
			}
			next := session.AfterMessages(cur.Status.Session.State, cur.IsSessionCloseRequested())
			if cur.Status.Session.State == next {
				return false
			}
			cur.Status.Session.State = next
			return true
		}); err != nil && !errors.Is(err, state.ErrNotFound) {
			s.log().Warn("recording that a session is working", "runID", runID, "error", err)
		}
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

// handleTurn takes one finished turn and answers only once it is on the spool.
func (s *Server) handleTurn(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var report runv1.TurnReport
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, clusterv1.MaxRequestBytes)).Decode(&report); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "the turn exceeds 1 MiB", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "malformed turn report", http.StatusBadRequest)
		return
	}
	if report.RunID == "" || report.Attempt < 1 {
		http.Error(w, "the turn does not name its run and attempt", http.StatusBadRequest)
		return
	}
	row, ok := s.authenticatedRun(ctx, w, r, report.RunID)
	if !ok {
		return
	}
	if row.Spec.Session == nil {
		http.Error(w, "this run has no session", http.StatusConflict)
		return
	}
	if current := row.CurrentAttempt(); report.Attempt != current {
		s.log().Warn("a turn arrived from an attempt that is not the run's current one",
			"runID", report.RunID, "attempt", report.Attempt, "current", current)
		http.Error(w, "the turn is not of the run's current attempt", http.StatusConflict)
		return
	}
	if err := report.Validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if s.Turns == nil {
		s.log().Error("a turn was posted and this host has no spool", "runID", report.RunID)
		http.Error(w, "this host cannot hold turns", http.StatusServiceUnavailable)
		return
	}
	if _, err := s.Turns.Turn(spool.SpooledTurn{
		RunID: row.RunID, Epoch: row.Epoch, Report: report, At: time.Now().UTC(),
	}); err != nil {
		s.log().Error("spooling a turn", "runID", report.RunID, "turn", report.Turn, "error", err)
		http.Error(w, "could not store the turn", http.StatusServiceUnavailable)
		return
	}

	if _, err := s.Store.Mutate(ctx, row.RunID, func(cur *state.Run) bool {
		if cur.Epoch != row.Epoch {
			return false
		}
		if cur.Status.Session == nil {
			cur.Status.Session = &state.SessionStatus{}
		}
		st := cur.Status.Session
		if report.Turn < st.Turn {
			return false
		}
		next := session.AfterTurn(report, cur.Spec.Session, cur.IsSessionCloseRequested())
		if st.Turn == report.Turn && st.State == next {
			return false
		}
		st.Turn, st.State = report.Turn, next
		return true
	}); err != nil && !errors.Is(err, state.ErrNotFound) {
		// The spool is the record that matters; the reporter raises the turn
		// when the backend takes it.
		s.log().Warn("recording a turn on the row", "runID", report.RunID, "error", err)
	}

	s.Sink.Forwarded()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(TurnAck{Accepted: true})
}

// nonNegative parses an optional query number. Absent is zero.
func nonNegative(raw string) (int64, bool) {
	if raw == "" {
		return 0, true
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	return n, err == nil && n >= 0
}
