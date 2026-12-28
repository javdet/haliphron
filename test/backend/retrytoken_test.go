package backend

import (
	"context"
	"errors"
	"testing"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/store"
)

// A controller's local retry starts the next attempt with the Secret the lease
// wrote, the per-run MCP token in it included. Every automatic retry used to
// start with that token already revoked, and ended MCPServersUnavailable.

// runningWithToken takes a run to Running on attempt 1.
func runningWithToken(t *testing.T, h *harness, p *probe) (runv1.ULID, int64, string) {
	t.Helper()
	admitted := h.Submit()
	lease := p.LeaseOne()
	if _, problem := p.Ack(admitted.ID, lease.Epoch); problem != nil {
		t.Fatalf("ack: %+v", problem)
	}
	if _, problem := p.Phase(admitted.ID, lease.Epoch, 1, runv1.PhaseRunning); problem != nil {
		t.Fatalf("running: %+v", problem)
	}
	return admitted.ID, lease.Epoch, h.aRunToken(admitted.ID).Secret
}

func failAttempt(t *testing.T, p *probe, id runv1.ULID, epoch int64, attempt int32, class runv1.FailureClass) {
	t.Helper()
	finished := time.Now()
	if _, problem := p.Report(clusterv1.RunObservation{
		RunID: id, Epoch: epoch, Attempt: attempt, Phase: runv1.PhaseFailed,
		Reason: "Evicted", FailureClass: class, FinishedAt: &finished, ObservedAt: &finished,
	}); problem != nil {
		t.Fatalf("report attempt %d failed: %+v", attempt, problem)
	}
}

func (h *harness) tokenWorks(secret string) bool {
	h.t.Helper()
	_, err := h.Store.AuthenticateToken(context.Background(), secret)
	if err != nil && !errors.Is(err, store.ErrTokenInvalid) {
		h.t.Fatalf("authenticate: %v", err)
	}
	return err == nil
}

func failedCompletion(id runv1.ULID, attempt int32, class runv1.FailureClass, code int32) runv1.CompletionReport {
	return runv1.CompletionReport{RunID: id, Attempt: attempt, Status: runv1.CompletionFailure, ExitCode: code, FailureClass: class, Agent: runv1.AgentClaudeCode}
}

func TestTheMCPTokenSurvivesAControllersLocalRetry(t *testing.T) {
	for _, class := range []runv1.FailureClass{runv1.FailureInfra, runv1.FailureGit} {
		t.Run(string(class), func(t *testing.T) {
			h := newHarness(t)
			p := newProbe(t, h, "east")
			id, epoch, token := runningWithToken(t, h, p)

			failAttempt(t, p, id, epoch, 1, class)
			h.Sweep()
			if !h.tokenWorks(token) {
				t.Fatal("the token was revoked in the pause before the retry that needs it")
			}
			if _, problem := p.Phase(id, epoch, 2, runv1.PhaseRunning); problem != nil {
				t.Fatalf("attempt 2 running: %+v", problem)
			}

			// Attempt 1's callback, delivered late.
			if _, problem := p.Complete(id, epoch, 1, failedCompletion(id, 1, class, runv1.ExitStorage)); problem != nil {
				t.Fatalf("late completion of attempt 1: %+v", problem)
			}
			if !h.tokenWorks(token) {
				t.Fatal("a late report about attempt 1 revoked the token attempt 2 is using")
			}

			if _, problem := p.Phase(id, epoch, 2, runv1.PhaseSucceeded); problem != nil {
				t.Fatalf("attempt 2 succeeded: %+v", problem)
			}
			if h.tokenWorks(token) {
				t.Fatal("the token outlived the run")
			}
		})
	}
}

func TestTheMCPTokenIsRevokedWhenTheLocalRetryNeverComes(t *testing.T) {
	h := newHarness(t)
	p := newProbe(t, h, "east")
	id, epoch, token := runningWithToken(t, h, p)

	failAttempt(t, p, id, epoch, 1, runv1.FailureInfra)
	h.exec(`UPDATE runs SET finished_at = now() - interval '16 minutes' WHERE id = $1`, id)
	h.Sweep()
	if h.tokenWorks(token) {
		t.Fatal("the token is still live long after any retry would have started")
	}
}

func TestTheMCPTokenIsRevokedAtOnceWhenTheRunFailsForGood(t *testing.T) {
	h := newHarness(t)
	p := newProbe(t, h, "east")
	id, epoch, token := runningWithToken(t, h, p)

	failAttempt(t, p, id, epoch, 1, runv1.FailureConfig)
	if h.tokenWorks(token) {
		t.Fatal("the token outlived a run no controller retries")
	}
}

func TestAnOperatorsRetryRevokesTheMCPTokenOfTheEndedOwnership(t *testing.T) {
	h := newHarness(t)
	p := newProbe(t, h, "east")
	id, epoch, token := runningWithToken(t, h, p)

	failAttempt(t, p, id, epoch, 1, runv1.FailureInfra)
	if _, err := h.App.Retry(context.Background(), id, nil, "operator", app.Unlimited); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if h.tokenWorks(token) {
		t.Fatal("the previous ownership's token survived an operator's retry")
	}
}
