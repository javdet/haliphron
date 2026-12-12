package callback

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	agentrunv1alpha1 "github.com/automagicops/haliphron/api/agentrun/v1alpha1"
	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"

	"github.com/automagicops/haliphron/controller/agentrun"
	"github.com/automagicops/haliphron/controller/session"
	"github.com/automagicops/haliphron/controller/spool"
)

// A session's two paths (agent runtime contract §14a). Both authenticate as
// every other path here does — the run is held by this cluster, and the caller
// holds its callback token — and both answer 409 for a run without a session:
// a pod that polls for messages it was never told to expect is a pod built
// against another contract, and no repeat changes that.
//
// Neither logs a message's text or a turn's reply, at any level.

// TurnAck is the answer to an accepted turn. Accepted means on this
// controller's volume, never "the backend has it": that is the controller's
// to see to from here on.
type TurnAck struct {
	Accepted bool `json:"accepted"`
}

// handleMessages is the pod's long poll for the person's messages. It answers
// as soon as the volume holds messages above the pod's after, or the session
// has been asked to close, and otherwise after the wait with an empty list.
// It reads only the volume and the AgentRun, never the backend: a session
// whose control plane is down still serves what was already fetched.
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
		http.Error(w, "after is the highest seq the pod holds, a number", http.StatusBadRequest)
		return
	}
	waitSeconds, ok := nonNegative(q.Get(runv1.QueryWait))
	if !ok {
		http.Error(w, "wait is a number of seconds", http.StatusBadRequest)
		return
	}

	cr, ok := s.authenticatedRun(ctx, w, r, runID)
	if !ok {
		return
	}
	if cr.Spec.Session == nil {
		http.Error(w, "this run has no session", http.StatusConflict)
		return
	}
	if s.Messages == nil {
		s.Log.Error("a session's messages were polled and this controller has no spool", "runID", runID)
		http.Error(w, "this controller holds no messages", http.StatusServiceUnavailable)
		return
	}

	latest := cr
	first := true
	resp, err := session.Poll(ctx, time.Duration(waitSeconds)*time.Second, s.PollInterval,
		func(ctx context.Context) ([]runv1.SessionMessage, bool, bool, error) {
			if !first {
				var fresh agentrunv1alpha1.AgentRun
				err := s.K8s.Get(ctx, types.NamespacedName{Namespace: s.Namespace,
					Name: agentrunv1alpha1.ObjectName(runID)}, &fresh)
				if apierrors.IsNotFound(err) {
					return nil, false, true, nil
				}
				if err != nil {
					return nil, false, false, err
				}
				latest = &fresh
			}
			first = false
			if agentrun.IsAbandoned(latest) || latest.DeletionTimestamp != nil {
				// The pod is about to be stopped; there is nothing more for it.
				return nil, false, true, nil
			}
			msgs, err := s.Messages.Messages(runID, after, runv1.MaxMessagesPerFetch)
			return msgs, agentrun.IsSessionCloseRequested(latest), false, err
		})
	if err != nil {
		if ctx.Err() != nil {
			// The pod hung up; it polls again.
			return
		}
		s.Log.Error("serving a session's messages", "runID", runID, "error", err)
		http.Error(w, "could not read the session's messages", http.StatusServiceUnavailable)
		return
	}

	if len(resp.Messages) > 0 {
		// The pod starts a turn with what it was handed: the session is
		// working, unless it is closing. Bookkeeping, and only a log line if
		// it fails; the pod has what it needs either way.
		closing := agentrun.IsSessionCloseRequested(latest)
		if err := agentrun.PatchSession(ctx, s.K8s, latest, func(st *agentrunv1alpha1.SessionStatus) bool {
			next := session.AfterMessages(st.State, closing)
			if st.State == next {
				return false
			}
			st.State = next
			return true
		}); err != nil {
			s.Log.Warn("recording that a session is working", "runID", runID, "error", err)
		}
	}

	w.Header().Set("Cache-Control", "no-store")
	s.write(w, resp)
}

// handleTurn takes one finished turn and answers only once it is on this
// controller's volume. That answer is what lets the pod start its next turn,
// and the turn is the agent's answer to a person: the copy on the volume is
// the one the backend will get, whatever happens to the pod or to this
// process in between.
//
// A repeat of a turn already held is answered as the first was and writes
// nothing: the pod retries a post it got no answer to, and the key is (run,
// attempt, turn).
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

	cr, ok := s.authenticatedRun(ctx, w, r, report.RunID)
	if !ok {
		return
	}
	if cr.Spec.Session == nil {
		http.Error(w, "this run has no session", http.StatusConflict)
		return
	}
	if current := max(cr.Status.Attempt, 1); report.Attempt != current {
		// A pod of an attempt this controller has moved on from. Its session
		// ended with its pod, and nothing it says now belongs to the run.
		s.Log.Warn("a turn arrived from an attempt that is not the run's current one",
			"runID", report.RunID, "attempt", report.Attempt, "current", current)
		http.Error(w, "the turn is not of the run's current attempt", http.StatusConflict)
		return
	}
	// The limits the backend applies too, from the same function: a turn
	// this controller accepted and the backend refused would be an answer
	// spooled, forwarded and dropped, with the pod told it was safe.
	if err := report.Validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if s.Turns == nil {
		s.Log.Error("a turn was posted and this controller has no spool", "runID", report.RunID)
		http.Error(w, "this controller cannot hold turns", http.StatusServiceUnavailable)
		return
	}

	if _, err := s.Turns.Turn(spool.SpooledTurn{
		RunID: cr.Spec.RunID, Epoch: cr.Spec.LeaseEpoch, Report: report, At: s.Clock(),
	}); err != nil {
		s.Log.Error("spooling a turn", "runID", report.RunID, "turn", report.Turn, "error", err)
		http.Error(w, "could not store the turn", http.StatusServiceUnavailable)
		return
	}

	closing := agentrun.IsSessionCloseRequested(cr)
	if err := agentrun.PatchSession(ctx, s.K8s, cr, func(st *agentrunv1alpha1.SessionStatus) bool {
		if report.Turn < st.Turn {
			// A repeat of an earlier turn says nothing about where the
			// session is now.
			return false
		}
		next := session.AfterTurn(report, cr.Spec.Session, closing)
		if st.Turn == report.Turn && st.State == next {
			return false
		}
		st.Turn, st.State = report.Turn, next
		return true
	}); err != nil {
		// The spool is the record that matters: the reporter forwards from
		// it, and raises status.session.turn when the backend takes the turn.
		s.Log.Warn("recording a turn on the AgentRun", "runID", report.RunID, "error", err)
	}

	// The forwarding happens after the answer, as for an artifact.
	s.Sink.Forwarded()
	s.write(w, TurnAck{Accepted: true})
}

// nonNegative parses an optional query number. Absent is zero.
func nonNegative(raw string) (int64, bool) {
	if raw == "" {
		return 0, true
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	return n, err == nil && n >= 0
}
