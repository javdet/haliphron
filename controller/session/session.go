// Package session is the controller's half of a session (Cluster API §10a,
// agent runtime contract §14a) that does not depend on where the run is held:
// the fetch of a person's messages onto the spool, the pod's long poll for
// them, and the rule that says what state a session is in. Both controllers
// use it — the Kubernetes one against the AgentRun, the Docker host against
// its row — because the rules are the contract's and not either runtime's.
//
// Nothing here logs a message's text or a turn's reply, or puts one into an
// error: they are what a person and an agent wrote to each other.
package session

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"

	"github.com/automagicops/haliphron/controller/spool"
)

// API is the part of the Cluster API a fetch uses.
type API interface {
	LeaseMessages(ctx context.Context, runID runv1.ULID, epoch, after int64) (*clusterv1.LeaseMessagesResponse, error)
}

// DefaultRequestTimeout bounds one read of a session's messages. The read is
// made from the loop that received the command — the heartbeat, the ack — and
// a backend that hangs on it must not hold that loop for longer than this.
const DefaultRequestTimeout = 15 * time.Second

// Fetcher brings a session's messages onto the spool.
type Fetcher struct {
	API            API
	Spool          *spool.Spool
	RequestTimeout time.Duration
	Log            *slog.Logger
}

// Fetch brings the run's messages up to want onto the volume: it reads the
// messages above the highest the volume already holds until it has want, or
// until the backend has no more, and writes each to the spool. A volume that
// already holds want is the contract's "does nothing": no request is made.
//
// What the volume holds decides, not the run's record of it: a spool that lost
// its contents — an emptyDir across a restart — fetches again what the pod
// has not been able to read.
//
// It returns the highest seq now on the volume together with whatever went
// wrong: a fetch that wrote some messages and then failed still reports those,
// so the caller can record them, and the next command asks only for the rest.
//
// The error carries the Cluster API's verdict untouched. A stale epoch is
// abandon, and acting on it is the caller's: only it knows how to record an
// abandon against what holds the run.
func (f *Fetcher) Fetch(ctx context.Context, runID runv1.ULID, epoch, want int64) (int64, error) {
	if f == nil || f.API == nil || f.Spool == nil {
		return 0, errors.New("session: this controller has nowhere to keep a session's messages")
	}
	held, err := f.Spool.HighestMessage(runID)
	if err != nil {
		return 0, err
	}
	timeout := f.RequestTimeout
	if timeout <= 0 {
		timeout = DefaultRequestTimeout
	}
	// A page per MaxMessagesPerFetch plus one, so that a backend that keeps
	// answering with the same page cannot hold the loop forever.
	pages := (want-held)/runv1.MaxMessagesPerFetch + 2
	for page := int64(0); held < want && page < pages; page++ {
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		resp, err := f.API.LeaseMessages(reqCtx, runID, epoch, held)
		cancel()
		if err != nil {
			return held, err
		}
		progressed := false
		for _, m := range resp.Messages {
			if m.Seq <= held {
				// Already on the volume, or out of order. Seqs only rise, so
				// the first of these is the backend repeating itself.
				continue
			}
			if err := f.Spool.WriteMessage(runID, m); err != nil {
				return held, fmt.Errorf("session: spool message %d of %s: %w", m.Seq, runID, err)
			}
			held = m.Seq
			progressed = true
		}
		if !progressed || len(resp.Messages) < runv1.MaxMessagesPerFetch {
			break
		}
	}
	return held, nil
}

// MessagesSource is what a long poll reads on each look: the messages above
// the pod's after, and whether the session has been asked to close. done is
// set when the run can never have anything more for the pod — it is gone, or
// no longer held here — and the poll answers at once with what it has.
type MessagesSource func(ctx context.Context) (msgs []runv1.SessionMessage, closing, done bool, err error)

// DefaultPollInterval is how often a waiting poll looks again.
//
// A look rather than a wake-up, deliberately. The messages arrive by the
// leader's heartbeat and the close by an annotation or a column, while the
// pod's poll lands on whichever replica its Service picked; the spool's
// volume and the run's record are the one place the two meet. A second is
// far below the heartbeat interval that bounds the latency anyway.
const DefaultPollInterval = time.Second

// Poll answers the pod's messages poll: at once when there is something to
// say, otherwise when something arrives, and after wait with an empty list.
// The list is never nil, so the pod reads `[]` rather than `null`.
func Poll(ctx context.Context, wait, interval time.Duration, look MessagesSource) (runv1.MessagesResponse, error) {
	if interval <= 0 {
		interval = DefaultPollInterval
	}
	if max := time.Duration(runv1.MaxMessagesWaitSeconds) * time.Second; wait > max {
		wait = max
	}
	deadline := time.Now().Add(wait)
	for {
		msgs, closing, done, err := look(ctx)
		if err != nil {
			return runv1.MessagesResponse{}, err
		}
		if msgs == nil {
			msgs = []runv1.SessionMessage{}
		}
		if len(msgs) > 0 || closing || done {
			return runv1.MessagesResponse{Messages: msgs, Close: closing}, nil
		}
		left := time.Until(deadline)
		if left <= 0 {
			return runv1.MessagesResponse{Messages: msgs}, nil
		}
		timer := time.NewTimer(min(left, interval))
		select {
		case <-ctx.Done():
			timer.Stop()
			return runv1.MessagesResponse{Messages: msgs}, ctx.Err()
		case <-timer.C:
		}
	}
}

// The state a session is reported in (RunObservation.session) is the pod's
// last word, as the controller heard it, and nothing the controller guesses:
//
//   - working: a turn is under way. The first turn is under way from the
//     start, so a session with nothing recorded is working; and a pod that
//     takes messages from its poll is starting a turn with them, so handing
//     it messages records working.
//   - awaiting: the pod posted a turn and is waiting for a message.
//   - closing: no more turns will start. Either the person asked to close,
//     which wins over anything the pod said, or the turn the pod posted was
//     its last — the agent said done, or the session has used its turns.
//
// The terminal phase of the run says the rest; the state is not reset when
// the run ends.

// Reported is the state to report for a session: recorded is what the
// controller last wrote down, closeRequested whether a close was recorded.
func Reported(recorded runv1.SessionState, closeRequested bool) runv1.SessionState {
	switch {
	case closeRequested:
		return runv1.SessionClosing
	case recorded == "":
		return runv1.SessionWorking
	default:
		return recorded
	}
}

// AfterTurn is the state a finished turn leaves the session in.
func AfterTurn(report runv1.TurnReport, spec *runv1.SessionSpec, closeRequested bool) runv1.SessionState {
	switch {
	case closeRequested, report.Reply.State == runv1.TurnDone:
		return runv1.SessionClosing
	case spec != nil && spec.MaxTurns > 0 && report.Turn >= spec.MaxTurns:
		return runv1.SessionClosing
	default:
		return runv1.SessionAwaiting
	}
}

// AfterMessages is the state once the pod has been handed messages: it starts
// a turn with them, unless the session is already closing.
func AfterMessages(recorded runv1.SessionState, closeRequested bool) runv1.SessionState {
	if closeRequested || recorded == runv1.SessionClosing {
		return runv1.SessionClosing
	}
	return runv1.SessionWorking
}

// Observation is RunObservation.session.
func Observation(recorded runv1.SessionState, closeRequested bool, turn int32) *clusterv1.SessionObservation {
	return &clusterv1.SessionObservation{State: Reported(recorded, closeRequested), Turn: max(turn, 0)}
}
