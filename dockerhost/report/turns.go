package report

import (
	"context"
	"errors"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"

	"github.com/automagicops/haliphron/controller/clusterapi"
	"github.com/automagicops/haliphron/controller/spool"

	"github.com/automagicops/haliphron/dockerhost/reconcile"
	"github.com/automagicops/haliphron/dockerhost/state"
)

// A session's turns, forwarded from the spool as controller/report forwards
// them: run by run, in turn order, each dropped only once the backend has it
// or has said it never will, and none lost to a restart, because the spool is
// the queue.

// Turn implements callback.TurnSink.
func (r *Reporter) Turn(t spool.SpooledTurn) (bool, error) {
	if r.Spool == nil {
		return false, errors.New("report: this host has no spool to hold a session's turns")
	}
	return r.Spool.WriteTurn(t)
}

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
			ClusterID: r.ClusterID, RunID: t.RunID, Epoch: t.Epoch, Attempt: t.Report.Attempt, Turn: t.Report,
		})
		switch {
		case err == nil:
			r.markReachable()
			r.turnSettled(ctx, t, true)
			r.recordCommands(ctx, resp.Commands)
		case clusterapi.ActionOf(err) == clusterv1.ActionAbandon:
			r.log().Warn("discarding the turns of a run this host no longer holds", "runID", t.RunID)
			r.abandon(ctx, t.RunID)
			held[t.RunID] = true
		case clusterapi.ActionOf(err) == clusterv1.ActionFatal:
			r.log().Error("the control plane refused a turn outright; dropping it",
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

// turnSettled drops a turn the backend has answered for and raises
// status.session.forwardedTurn, the mark the reaper waits for. An accepted
// turn also queues the run's observation, so its new state goes out now.
func (r *Reporter) turnSettled(ctx context.Context, t spool.SpooledTurn, accepted bool) {
	if err := r.Spool.TurnDone(t.RunID, t.Report.Attempt, t.Report.Turn); err != nil {
		r.log().Error("could not drop a forwarded turn", "runID", t.RunID, "turn", t.Report.Turn, "error", err)
	}
	row, err := r.Store.Mutate(ctx, t.RunID, func(cur *state.Run) bool {
		if cur.Epoch != t.Epoch {
			return false
		}
		if cur.Status.Session == nil {
			cur.Status.Session = &state.SessionStatus{}
		}
		st := cur.Status.Session
		changed := false
		if st.ForwardedTurn < t.Report.Turn {
			st.ForwardedTurn = t.Report.Turn
			changed = true
		}
		if st.Turn < st.ForwardedTurn {
			st.Turn = st.ForwardedTurn
			changed = true
		}
		return changed
	})
	if err != nil {
		if !errors.Is(err, state.ErrNotFound) {
			r.log().Error("recording a forwarded turn", "runID", t.RunID, "error", err)
		}
		return
	}
	if r.Kicker != nil {
		r.Kicker.Enqueue(t.RunID)
	}
	if accepted && row.Epoch == t.Epoch && !row.IsAbandoned() && row.Status.Phase != "" {
		r.Observed(reconcile.ObservationFor(&row, r.Clock()))
	}
}
