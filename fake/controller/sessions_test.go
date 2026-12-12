package controller_test

import (
	"context"
	"strings"
	"testing"
	"time"

	agentrunv1alpha1 "github.com/automagicops/haliphron/api/agentrun/v1alpha1"
	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/fake/backend"
	"github.com/automagicops/haliphron/fake/controller"
)

// Sessions between the two fakes: the controller's half of Cluster API §10a
// and the CRD contract's command table, read independently of the backend's.

func sessionSpec() runv1.RenderedRunSpec {
	spec := sampleSpec()
	spec.Session = &runv1.SessionSpec{IdleTimeoutSeconds: 900, MaxLifetimeSeconds: 7200, MaxTurns: 12}
	return spec
}

func turn(id runv1.ULID, n int32, consumed int64, text string) runv1.TurnReport {
	return runv1.TurnReport{
		RunID: id, Attempt: 1, Turn: n, ConsumedSeq: consumed,
		Reply:      runv1.TurnReply{Text: text, State: runv1.TurnNeedsInput},
		FinishedAt: time.Now(),
	}
}

func send(t *testing.T, b *backend.Backend, id runv1.ULID, text string) {
	t.Helper()
	if _, err := b.SendMessage(id, text); err != nil {
		t.Fatalf("send: %v", err)
	}
}

func sessionStatus(t *testing.T, c *controller.Controller, id runv1.ULID) agentrunv1alpha1.SessionStatus {
	t.Helper()
	cr, ok := c.AgentRun(id)
	if !ok || cr.Status.Session == nil {
		t.Fatalf("no status.session on the CR of %s", id)
	}
	return *cr.Status.Session
}

func TestTheFakeControllerTakesASessionAndRendersItsEnvironment(t *testing.T) {
	t.Parallel()
	b, c := setup(t)
	// The fake backend leases a session only to a poll that declares the
	// feature, so taking it at all is the declaration's test.
	id := b.Enqueue(sessionSpec())
	sync(t, c, 1)

	job := c.Objects().Jobs[0]
	env := job.Spec.Template.Spec.Containers[0].Env
	for name, want := range map[string]string{
		runv1.EnvSessionIdleSeconds: "900",
		runv1.EnvSessionMaxSeconds:  "7200",
		runv1.EnvSessionMaxTurns:    "12",
	} {
		if got := envOf(env, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	// The backstop covers the whole session plus the last turn's timeout.
	if d := job.Spec.ActiveDeadlineSeconds; d == nil || *d < 7200+3600 {
		t.Errorf("activeDeadlineSeconds = %v", d)
	}
	if s := sessionStatus(t, c, id); s.FetchedSeq != 0 || s.Turn != 0 {
		t.Errorf("a fresh session's status: %+v", s)
	}

	// A one-shot run gets none of the three.
	plain := b.Enqueue(sampleSpec())
	sync(t, c, 1)
	for _, j := range c.Objects().Jobs {
		if j.Name != agentrunv1alpha1.JobName(plain, 1) {
			continue
		}
		for _, e := range j.Spec.Template.Spec.Containers[0].Env {
			if strings.HasPrefix(e.Name, "HALIPHRON_SESSION_") {
				t.Errorf("a one-shot run has %s", e.Name)
			}
		}
	}
}

func TestAMessagesCommandIsFetchedOnceAndRaisesFetchedSeq(t *testing.T) {
	t.Parallel()
	b, c := setup(t)
	ctx := context.Background()
	id := b.Enqueue(sessionSpec())
	send(t, b, id, "first")
	send(t, b, id, "second")

	// The command rides on the ack; the read happens before the Job exists.
	sync(t, c, 1)
	got := c.SessionMessages(id)
	if len(got) != 2 || got[0].Seq != 1 || got[1].Text != "second" {
		t.Fatalf("held after the ack: %+v", got)
	}
	if s := sessionStatus(t, c, id); s.FetchedSeq != 2 {
		t.Fatalf("fetchedSeq %d", s.FetchedSeq)
	}
	if s, _ := b.Session(id); s.Fetches != 1 || s.Messages[1].State != backend.MessageDelivered {
		t.Fatalf("the backend after one read: %+v", s)
	}

	// The heartbeat repeats seq 2, which is held: no read.
	if _, err := c.Heartbeat(ctx); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	if s, _ := b.Session(id); s.Fetches != 1 {
		t.Fatalf("a held seq was fetched again: %d reads", s.Fetches)
	}

	// A third one is fetched from where the controller stands.
	send(t, b, id, "third")
	if _, err := c.Heartbeat(ctx); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	if got := c.SessionMessages(id); len(got) != 3 || got[2].Seq != 3 {
		t.Fatalf("held after the third: %+v", got)
	}
	if s, _ := b.Session(id); s.Fetches != 2 {
		t.Fatalf("%d reads, want 2", s.Fetches)
	}
	for _, note := range c.Notes() {
		if strings.Contains(note, "first") || strings.Contains(note, "third") {
			t.Fatalf("a message's text reached the log: %q", note)
		}
	}
}

func TestASessionCommandForARunWithoutASessionIsIgnored(t *testing.T) {
	t.Parallel()
	b, c := setup(t)
	id := b.Enqueue(sampleSpec())
	sync(t, c, 1)

	// The backend never sends these for a one-shot run; a controller that
	// gets them anyway reads nothing and records nothing.
	b.InjectCommand(id, clusterv1.Command{Type: clusterv1.CommandMessages, Epoch: 1, Seq: 3})
	b.InjectCommand(id, clusterv1.Command{Type: clusterv1.CommandCloseSession, Epoch: 1})
	if _, err := c.Heartbeat(context.Background()); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	if s, _ := b.Session(id); s.Fetches != 0 {
		t.Fatalf("%d reads for a run without a session", s.Fetches)
	}
	if c.SessionCloseRequested(id) || c.Abandoned(id) {
		t.Fatal("a session command changed a run without a session")
	}
	if cr, _ := c.AgentRun(id); cr.Status.Session != nil {
		t.Fatalf("status.session on a one-shot run: %+v", cr.Status.Session)
	}
}

func TestACloseSessionCommandIsRecordedOnTheCR(t *testing.T) {
	t.Parallel()
	b, c := setup(t)
	id := b.Enqueue(sessionSpec())
	sync(t, c, 1)
	if c.SessionCloseRequested(id) {
		t.Fatal("closed before anyone asked")
	}

	if err := b.CloseSession(id); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := c.Heartbeat(context.Background()); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	if !c.SessionCloseRequested(id) {
		t.Fatal("closeSession was not recorded")
	}
	cr, _ := c.AgentRun(id)
	first := cr.Annotations[agentrunv1alpha1.GroupName+"/session-close-requested-at"]
	if _, err := time.Parse(time.RFC3339, first); err != nil {
		t.Fatalf("the annotation %q: %v", first, err)
	}

	// A restart keeps it: the annotation is on the CR, not in memory.
	if err := c.Restart(context.Background()); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if !c.SessionCloseRequested(id) {
		t.Fatal("a restart lost the close")
	}
}

func TestATurnIsRelayedToTheBackendAndHeldWhileItIsAway(t *testing.T) {
	t.Parallel()
	b, c := setup(t)
	ctx := context.Background()
	id := b.Enqueue(sessionSpec())
	sync(t, c, 1)

	// Refused as the controller's /turns refuses: the pod's word is checked
	// before it is held.
	bad := turn(id, 1, 0, "fine")
	bad.Reply.State = "thinking"
	if err := c.ReportTurn(ctx, id, bad); err == nil {
		t.Fatal("an invalid turn was taken")
	}
	wrong := turn(id, 1, 0, "fine")
	wrong.Attempt = 2
	if err := c.ReportTurn(ctx, id, wrong); err == nil {
		t.Fatal("a turn of another attempt was taken")
	}

	if err := c.ReportTurn(ctx, id, turn(id, 1, 0, "here is the plan")); err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if s, _ := b.Session(id); len(s.Replies) != 1 || s.Replies[0].Report.Reply.Text != "here is the plan" {
		t.Fatalf("the backend's replies: %+v", s.Replies)
	}
	if s := sessionStatus(t, c, id); s.Turn != 1 || s.ForwardedTurn != 1 {
		t.Fatalf("status after turn 1: %+v", s)
	}

	// The backend goes away: the turn is held, and the next heartbeat after it
	// returns forwards it.
	send(t, b, id, "now the tests")
	b.SetUnavailable(true)
	if err := c.ReportTurn(ctx, id, turn(id, 2, 1, "added the tests")); err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if c.HeldTurns(id) != 1 {
		t.Fatalf("%d turns held", c.HeldTurns(id))
	}
	if s := sessionStatus(t, c, id); s.Turn != 2 || s.ForwardedTurn != 1 {
		t.Fatalf("status while away: %+v", s)
	}
	b.SetUnavailable(false)
	if _, err := c.Heartbeat(ctx); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	if c.HeldTurns(id) != 0 {
		t.Fatal("the held turn was not forwarded")
	}
	s, _ := b.Session(id)
	if s.Turn != 2 || s.AnsweredSeq != 1 || s.Messages[0].State != backend.MessageAnswered {
		t.Fatalf("the backend after turn 2: %+v", s)
	}
}

func TestTheHeartbeatCarriesTheSessionsStateBetweenTurns(t *testing.T) {
	t.Parallel()
	b, c := setup(t)
	ctx := context.Background()
	id := b.Enqueue(sessionSpec())
	sync(t, c, 1)
	if err := c.ReportTurn(ctx, id, turn(id, 1, 0, "the plan")); err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	c.ObserveSession(id, runv1.SessionAwaiting)
	if _, err := c.Heartbeat(ctx); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	if s, _ := b.Session(id); s.State != runv1.SessionAwaiting || s.Turn != 1 {
		t.Fatalf("the backend's view: %+v", s)
	}
}

func TestASessionEndsWithItsSummaryAndItsUnansweredMessagesUndelivered(t *testing.T) {
	t.Parallel()
	b, c := setup(t)
	ctx := context.Background()
	id := b.Enqueue(sessionSpec())
	sync(t, c, 1)
	if err := c.Start(ctx, id); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := c.ReportTurn(ctx, id, turn(id, 1, 0, "the plan")); err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	send(t, b, id, "never answered")
	if _, err := c.Heartbeat(ctx); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}

	if err := c.Finish(ctx, id, controller.Outcome{
		ExitCode: runv1.ExitSuccess, Summary: "the plan", CostUSD: "0.1000",
		Session: &runv1.SessionSummary{Turns: 1, EndReason: runv1.SessionEndIdle},
	}); err != nil {
		t.Fatalf("finish: %v", err)
	}
	s, _ := b.Session(id)
	if s.EndReason != runv1.SessionEndIdle || len(s.Messages) != 1 || s.Messages[0].State != backend.MessageUndelivered {
		t.Fatalf("the backend after the end: %+v", s)
	}
	if st, _ := b.RunState(id); st.Status != clusterv1.StatusSucceeded {
		t.Fatalf("the run is %s: a session that went idle after a good turn succeeded", st.Status)
	}
}

func TestARestartNeitherFetchesAgainNorLosesAHeldTurn(t *testing.T) {
	t.Parallel()
	b, c := setup(t)
	ctx := context.Background()
	id := b.Enqueue(sessionSpec())
	send(t, b, id, "hello")
	sync(t, c, 1)

	b.SetUnavailable(true)
	if err := c.ReportTurn(ctx, id, turn(id, 2, 1, "hi")); err != nil {
		t.Fatalf("turn: %v", err)
	}
	b.SetUnavailable(false)
	if err := c.Restart(ctx); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if s := sessionStatus(t, c, id); s.FetchedSeq != 1 || s.Turn != 2 || s.ForwardedTurn != 0 {
		t.Fatalf("status after the restart: %+v", s)
	}

	if _, err := c.Heartbeat(ctx); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	s, _ := b.Session(id)
	if s.Fetches != 1 {
		t.Fatalf("%d reads: the restart fetched again", s.Fetches)
	}
	if len(s.Replies) != 1 || s.AnsweredSeq != 1 {
		t.Fatalf("the held turn after the restart: %+v", s)
	}
}
