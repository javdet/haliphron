package report

import (
	"context"
	"errors"

	"k8s.io/apimachinery/pkg/types"

	agentrunv1alpha1 "github.com/automagicops/haliphron/api/agentrun/v1alpha1"
	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"

	"github.com/automagicops/haliphron/controller/agentrun"
	"github.com/automagicops/haliphron/controller/clusterapi"
	"github.com/automagicops/haliphron/controller/spool"
)

// Forwarding a session's turns (Cluster API §10a): relay mode's bargain again,
// for the agent's answers. The callback handler writes each turn the pod posts
// to the spool and only then answers it; from that moment the controller owes
// the turn to the backend, for as long as that takes, and a controller restart
// in between finds it on the volume. A turn is dropped from the spool only
// once the backend has it — or has said it never will take it.

// Turn implements callback.TurnSink: it spools one finished turn and reports
// whether the spool already held it.
func (r *Reporter) Turn(t spool.SpooledTurn) (bool, error) {
	if r.Spool == nil {
		return false, errors.New("report: this controller has no spool to hold a session's turns")
	}
	return r.Spool.WriteTurn(t)
}

// flushTurns forwards what is spooled, run by run and in each run in turn
// order. A turn the backend has not taken holds back the later turns of the
// same run — the person reads the answers in the order they were given — and
// leaves the other runs' turns to go ahead.
func (r *Reporter) flushTurns(ctx context.Context) error {
	if r.Spool == nil {
		return nil
	}
	pending, err := r.Spool.PendingTurns()
	if err != nil {
		return err
	}

	held := map[runv1.ULID]bool{}
	var firstErr error
	for _, t := range pending {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if held[t.RunID] {
			continue
		}
		resp, err := r.API.IngestTurn(ctx, clusterv1.TurnIngestRequest{
			ClusterID: r.ClusterID,
			RunID:     t.RunID,
			Epoch:     t.Epoch,
			Attempt:   t.Report.Attempt,
			Turn:      t.Report,
		})
		switch {
		case err == nil:
			r.markReachable()
			r.turnSettled(ctx, t, true)
			r.recordCommands(ctx, resp.Commands)
		case clusterapi.ActionOf(err) == clusterv1.ActionAbandon:
			// The run was reassigned: its turns are of an epoch the backend no
			// longer takes reports under, and its session is not reopened
			// elsewhere. Dropped with the rest of what this cluster held.
			r.Log.Warn("discarding the turns of a run this cluster no longer holds", "runID", t.RunID)
			r.abandon(ctx, t.RunID)
			held[t.RunID] = true
		case clusterapi.ActionOf(err) == clusterv1.ActionFatal:
			// A report the backend refuses outright — a limit it breaks — is
			// refused however often it is offered, and keeping it would hold
			// back every later turn of the run. The reply is not logged.
			r.Log.Error("the control plane refused a turn outright; dropping it",
				"runID", t.RunID, "attempt", t.Report.Attempt, "turn", t.Report.Turn, "error", err)
			r.turnSettled(ctx, t, false)
		default:
			r.markUnreachable()
			held[t.RunID] = true
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// turnSettled drops a turn the backend has answered for and records it in
// status.session. forwardedTurn rises for a refused turn too: it is the mark
// the TTL reaper waits for, and a refused turn is one nothing more will be
// done with.
//
// An accepted turn also queues the run's observation, so the session's new
// state reaches the backend now rather than at the next heartbeat.
func (r *Reporter) turnSettled(ctx context.Context, t spool.SpooledTurn, accepted bool) {
	if err := r.Spool.TurnDone(t.RunID, t.Report.Attempt, t.Report.Turn); err != nil {
		r.Log.Error("could not drop a forwarded turn", "runID", t.RunID, "turn", t.Report.Turn, "error", err)
	}
	var cr agentrunv1alpha1.AgentRun
	if err := r.K8s.Get(ctx, runKey(r.Namespace, t.RunID), &cr); err != nil {
		return
	}
	if cr.Spec.LeaseEpoch != t.Epoch {
		return
	}
	if err := agentrun.PatchSession(ctx, r.K8s, &cr, func(st *agentrunv1alpha1.SessionStatus) bool {
		changed := false
		if st.ForwardedTurn < t.Report.Turn {
			st.ForwardedTurn = t.Report.Turn
			changed = true
		}
		// The callback records the turn as it spools it; a patch that failed
		// there is made good here, so forwardedTurn never passes turn.
		if st.Turn < st.ForwardedTurn {
			st.Turn = st.ForwardedTurn
			changed = true
		}
		return changed
	}); err != nil {
		r.Log.Error("recording a forwarded turn", "runID", t.RunID, "error", err)
		return
	}
	if accepted && !agentrun.IsAbandoned(&cr) && cr.Status.Phase != "" {
		r.Observed(observationOf(&cr, r.Clock()))
	}
}

func runKey(namespace string, id runv1.ULID) types.NamespacedName {
	return types.NamespacedName{Namespace: namespace, Name: agentrunv1alpha1.ObjectName(id)}
}
