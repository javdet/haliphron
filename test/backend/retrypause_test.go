package backend

import (
	"context"
	"fmt"
	"testing"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/store"
)

// Between a failed attempt and the controller's own retry the run is Failed and
// not over. What reads the terminal status as the end lets somebody else at what
// the next attempt is about to use, or answers for a run that is still going.

// oneLocalRetry gives a run two attempts, so that the second is the last.
func oneLocalRetry(o *app.Options) { o.Defaults.MaxInfraRetries = 1 }

// failedWithReport ends an attempt with a report collected.
func failedWithReport(t *testing.T, p *probe, id runv1.ULID, epoch int64, attempt int32, class runv1.FailureClass) {
	t.Helper()
	failAttempt(t, p, id, epoch, attempt, class)
	if _, problem := p.Complete(id, epoch, attempt, failedCompletion(id, attempt, class, runv1.ExitStorage)); problem != nil {
		t.Fatalf("completion of attempt %d: %+v", attempt, problem)
	}
}

func (h *harness) holdsLock(id runv1.ULID) bool {
	h.t.Helper()
	locks, err := h.Store.ListLocks(context.Background(), store.LockFilter{RunID: id})
	if err != nil {
		h.t.Fatal(err)
	}
	return len(locks) > 0
}

func pastTheRetryPause(h *harness, id runv1.ULID) {
	h.exec(`UPDATE runs SET finished_at = now() - interval '16 minutes' WHERE id = $1`, id)
}

func TestALockIsKeptThroughAControllersLocalRetry(t *testing.T) {
	h := newHarness(t, oneLocalRetry)
	p := newProbe(t, h, "east")
	id, epoch, _ := runningWithToken(t, h, p)
	lock, _ := h.setLock(h.Run(id), "prod/db")

	other := h.Submit()
	waiting, err := h.App.ScheduleAgent(context.Background(), &other, app.DeferInput{
		Prompt: "after the database", WaitForLocks: []runv1.ULID{lock.ID}})
	if err != nil {
		t.Fatal(err)
	}

	failedWithReport(t, p, id, epoch, 1, runv1.FailureInfra)
	h.Sweep()
	if !h.holdsLock(id) {
		t.Fatal("the lock went in the pause before the attempt that needs it")
	}
	if n := h.fire(); n != 0 {
		t.Fatal("a run waiting for the lock started beside the retry")
	}

	if _, problem := p.Phase(id, epoch, 2, runv1.PhaseRunning); problem != nil {
		t.Fatalf("attempt 2: %+v", problem)
	}
	if again, _ := h.setLock(h.Run(id), "prod/db"); again.Seq != lock.Seq {
		t.Errorf("the retry lost its place: seq %d, had %d", again.Seq, lock.Seq)
	}

	// The last attempt the controller had: this is the end, and at once.
	failedWithReport(t, p, id, epoch, 2, runv1.FailureInfra)
	if h.holdsLock(id) {
		t.Fatal("the lock outlived the last attempt")
	}
	if n := h.fire(); n != 1 {
		t.Fatalf("%d runs started once the lock was free, want %s", n, waiting.ID)
	}
}

func TestALockIsReleasedWhenTheLocalRetryNeverComes(t *testing.T) {
	h := newHarness(t, oneLocalRetry)
	p := newProbe(t, h, "east")
	id, epoch, _ := runningWithToken(t, h, p)
	h.setLock(h.Run(id), "prod/db")
	failAttempt(t, p, id, epoch, 1, runv1.FailureInfra)
	pastTheRetryPause(h, id)
	h.Sweep()
	if h.holdsLock(id) {
		t.Fatal("the lock is held for a retry that will not come")
	}
}

func TestAnOperatorsRetryReleasesTheLocksKeptForALocalOne(t *testing.T) {
	h := newHarness(t, oneLocalRetry)
	p := newProbe(t, h, "east")
	id, epoch, _ := runningWithToken(t, h, p)
	h.setLock(h.Run(id), "prod/db")
	failAttempt(t, p, id, epoch, 1, runv1.FailureInfra)
	if _, err := h.App.Retry(context.Background(), id, nil, "operator", app.Unlimited); err != nil {
		t.Fatal(err)
	}
	if h.holdsLock(id) {
		t.Fatal("a queued run holds a lock nothing is working under")
	}
}

// settled asks both spellings of the rule, which must agree.
func (h *harness) settled(id runv1.ULID) bool {
	h.t.Helper()
	unfinished, err := h.Store.UnfinishedRuns(context.Background(), []runv1.ULID{id})
	if err != nil {
		h.t.Fatal(err)
	}
	inApp := h.App.ResultSettled(h.Run(id))
	if inSQL := len(unfinished) == 0; inSQL != inApp {
		h.t.Fatalf("settled is %t in app and %t in SQL", inApp, inSQL)
	}
	return inApp
}

func TestAnAttemptThatWillBeRetriedSettlesNothing(t *testing.T) {
	h := newHarness(t, oneLocalRetry)
	p := newProbe(t, h, "east")
	id, epoch, _ := runningWithToken(t, h, p)

	failedWithReport(t, p, id, epoch, 1, runv1.FailureInfra)
	if h.settled(id) {
		t.Fatal("the run was taken for finished in the pause before its retry")
	}
	r, err := h.App.WaitForResult(context.Background(), id, 1500*time.Millisecond)
	if err != nil || !r.RetryPending {
		t.Fatalf("the wait ended early: %v, %+v", err, r.Status)
	}

	if _, problem := p.Phase(id, epoch, 2, runv1.PhaseRunning); problem != nil {
		t.Fatalf("attempt 2: %+v", problem)
	}
	failedWithReport(t, p, id, epoch, 2, runv1.FailureInfra)
	if !h.settled(id) {
		t.Fatal("the last attempt's failure waits for a retry the controller does not have")
	}
}

func TestAFailureNobodyRetriesSettlesAtOnceAndAnAbandonedPauseInTime(t *testing.T) {
	h := newHarness(t, oneLocalRetry)
	p := newProbe(t, h, "east")
	id, epoch, _ := runningWithToken(t, h, p)
	failedWithReport(t, p, id, epoch, 1, runv1.FailureAgent)
	if !h.settled(id) {
		t.Error("a failure of the agent waits for a retry")
	}

	id, epoch, _ = runningWithToken(t, h, p)
	failedWithReport(t, p, id, epoch, 1, runv1.FailureInfra)
	pastTheRetryPause(h, id)
	if !h.settled(id) {
		t.Error("the run waits for ever for a retry that did not come")
	}
}

// The database's rule is a second spelling of the controllers'.
func TestTheDatabaseRetriesWhatTheControllersDo(t *testing.T) {
	h := newHarness(t)
	for _, class := range []runv1.FailureClass{runv1.FailureNone, runv1.FailureInfra, runv1.FailureAgent,
		runv1.FailureGit, runv1.FailureConfig, runv1.FailureBudget} {
		for _, tc := range []struct {
			status, phase string
			attempt       int
			spec          string
			left          bool
		}{
			{"Failed", "Failed", 1, `{"retry":{"maxInfraRetries":1}}`, true},
			{"TimedOut", "TimedOut", 1, `{"retry":{"maxInfraRetries":1}}`, true},
			{"Failed", "Failed", 2, `{"retry":{"maxInfraRetries":1}}`, false},
			{"Failed", "Failed", 1, `{"retry":{"maxInfraRetries":0}}`, false},
			{"Failed", "Failed", 3, `{}`, true},
			{"Failed", "Failed", 4, `{}`, false},
			{"Failed", "Running", 1, `{}`, false},
			{"Cancelled", "Failed", 1, `{}`, false},
			{"Succeeded", "Succeeded", 1, `{}`, false},
		} {
			got := h.count(fmt.Sprintf(`SELECT run_may_be_retried('%s', '%s', '%s', %d, '%s')::int`,
				tc.status, tc.phase, class, tc.attempt, tc.spec)) == 1
			if want := tc.left && class.Retriable(); got != want {
				t.Errorf("%s/%s class %s attempt %d of %s: %t, want %t", tc.status, tc.phase, class, tc.attempt, tc.spec, got, want)
			}
		}
	}
}
