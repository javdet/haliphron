package agentrun

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentrunv1alpha1 "github.com/automagicops/haliphron/api/agentrun/v1alpha1"
	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"

	"github.com/automagicops/haliphron/controller/clusterapi"
	"github.com/automagicops/haliphron/controller/session"
)

// Sessions (Cluster API §10a, CRD contract §7 and §10). status.session is the
// bookkeeping: fetchedSeq, the highest of the person's messages on this
// controller's volume; turn, the highest turn the pod has posted; and
// forwardedTurn, the highest the backend has accepted. The messages and the
// turns themselves are on the volume, never here: one message is up to 64 KiB.

// MessageFetcher brings a session's messages onto the volume. It is
// session.Fetcher; an interface so that the reconciler's package does not
// need a Cluster API client to be tested.
type MessageFetcher interface {
	Fetch(ctx context.Context, runID runv1.ULID, epoch, want int64) (int64, error)
}

// Apply carries out one command from the backend: a messages command is
// fetched, every other one is recorded. fetcher may be nil, and then a
// messages command is a no-op — a controller with nowhere to keep messages
// does not declare sessions, and is never leased a run that has one.
func Apply(ctx context.Context, c client.Client, fetcher MessageFetcher, cr *agentrunv1alpha1.AgentRun,
	cmd clusterv1.Command, now time.Time, log *slog.Logger) error {
	if cmd.Type == clusterv1.CommandMessages {
		return FetchMessages(ctx, c, fetcher, cr, cmd, now, log)
	}
	return Record(ctx, c, cr, cmd, now)
}

// FetchMessages carries out a messages command: when the volume does not hold
// cmd.Seq yet it reads the messages above what it holds onto the volume, and
// raises status.session.fetchedSeq to the highest there. A command naming
// what is already here does nothing — not even a request — which is what lets
// the backend repeat it on every response until the turn that answers it
// arrives.
//
// The read is fenced by the run's epoch. A stale one is abandon, recorded as
// any abandon is, and a session's messages never follow a run to another
// cluster. Any other failure is returned: the command is repeated on the next
// response, and the next fetch asks only for what is still missing.
func FetchMessages(ctx context.Context, c client.Client, fetcher MessageFetcher, cr *agentrunv1alpha1.AgentRun,
	cmd clusterv1.Command, now time.Time, log *slog.Logger) error {
	if log == nil {
		log = slog.Default()
	}
	if fetcher == nil || cr.Spec.Session == nil || IsAbandoned(cr) || cr.DeletionTimestamp != nil ||
		cr.Status.Phase.IsTerminal() {
		// Nothing would read them: no pod polls a run without a session, and
		// the pod of a finished run is gone. The backend marks what such a run
		// never answered undelivered.
		return nil
	}
	held := fetchedSeq(cr)
	got, err := fetcher.Fetch(ctx, cr.Spec.RunID, cr.Spec.LeaseEpoch, cmd.Seq)
	if got > held {
		if patchErr := PatchSession(ctx, c, cr, func(st *agentrunv1alpha1.SessionStatus) bool {
			if st.FetchedSeq >= got {
				return false
			}
			st.FetchedSeq = got
			return true
		}); patchErr != nil {
			// The messages are on the volume, where the pod reads them; this
			// is only the record of how far, and the next command repeats
			// the fetch, which writes nothing twice.
			log.Error("recording fetched messages", "runID", cr.Spec.RunID, "error", patchErr)
		}
	}
	if err != nil {
		if clusterapi.ActionOf(err) == clusterv1.ActionAbandon {
			log.Info("a session's messages were refused under this epoch; the run is no longer ours",
				"runID", cr.Spec.RunID, "epoch", cr.Spec.LeaseEpoch)
			return Record(ctx, c, cr, clusterv1.Command{Type: clusterv1.CommandAbandon, RunID: cr.Spec.RunID}, now)
		}
		return fmt.Errorf("fetch the messages of %s: %w", cr.Spec.RunID, err)
	}
	return nil
}

func fetchedSeq(cr *agentrunv1alpha1.AgentRun) int64 {
	if cr.Status.Session == nil {
		return 0
	}
	return cr.Status.Session.FetchedSeq
}

// PatchSession applies a change to status.session with a merge patch, which
// touches only the fields that changed: the lease loop, the callback server
// and the reporter each write a part of it. mutate reports whether it changed
// anything; a false skips the write.
func PatchSession(ctx context.Context, c client.Client, cr *agentrunv1alpha1.AgentRun,
	mutate func(*agentrunv1alpha1.SessionStatus) bool) error {
	patch := client.MergeFrom(cr.DeepCopy())
	if cr.Status.Session == nil {
		cr.Status.Session = &agentrunv1alpha1.SessionStatus{}
	}
	if !mutate(cr.Status.Session) {
		return nil
	}
	if err := c.Status().Patch(ctx, cr, patch); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("patch the session status of %s: %w", cr.Name, err)
	}
	return nil
}

// SessionObservation is RunObservation.session for a run, nil for a run
// without a session. The rule that says which state is session.Reported.
func SessionObservation(cr *agentrunv1alpha1.AgentRun) *clusterv1.SessionObservation {
	if cr.Spec.Session == nil {
		return nil
	}
	var recorded runv1.SessionState
	var turn int32
	if st := cr.Status.Session; st != nil {
		recorded, turn = st.State, st.Turn
	}
	return session.Observation(recorded, IsSessionCloseRequested(cr), turn)
}
