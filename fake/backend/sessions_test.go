package backend_test

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/fake/backend"
)

// Sessions (Cluster API §10a): the fake must hold a run with a session back
// from a controller that cannot carry it out, issue messages and closeSession
// as functions of its state, fence the messages read like /ack, record each
// turn once, and mark what nobody answered undelivered when the run ends. Each
// test is one row of the section's checklist.

func sessionSpec() runv1.RenderedRunSpec {
	spec := sampleSpec()
	spec.Session = &runv1.SessionSpec{IdleTimeoutSeconds: 600, MaxLifetimeSeconds: 3600, MaxTurns: 10}
	return spec
}

// leaseSession polls declaring sessions, as a controller that carries them out
// does, and expects one lease.
func (c *client) leaseSession() clusterv1.Lease {
	c.t.Helper()
	resp := c.lease(clusterv1.LeaseRequest{
		FreeSlots: 1, WaitSeconds: 1, Features: []clusterv1.Feature{clusterv1.FeatureSessions},
	})
	if resp.status != http.StatusOK {
		c.t.Fatalf("lease: status %d body %s", resp.status, resp.body)
	}
	var out clusterv1.LeaseResponse
	resp.decode(c.t, &out)
	if len(out.Leases) != 1 {
		c.t.Fatalf("want one lease, got %d", len(out.Leases))
	}
	return out.Leases[0]
}

func (c *client) getMessages(runID runv1.ULID, epoch, after int64) response {
	c.t.Helper()
	target := c.baseURL + clusterv1.BasePath + "/leases/" + string(runID) + "/messages?" + url.Values{
		clusterv1.QueryEpoch: {strconv.FormatInt(epoch, 10)},
		runv1.QueryAfter:     {strconv.FormatInt(after, 10)},
	}.Encode()
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set(clusterv1.HeaderControllerVersion, c.version)
	req.Header.Set("Authorization", "Bearer "+c.token())
	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatalf("GET messages: %v", err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return response{status: resp.StatusCode, body: out, headers: resp.Header}
}

func (c *client) mustGetMessages(runID runv1.ULID, epoch, after int64) []runv1.SessionMessage {
	c.t.Helper()
	resp := c.getMessages(runID, epoch, after)
	if resp.status != http.StatusOK {
		c.t.Fatalf("messages: status %d body %s", resp.status, resp.body)
	}
	var out clusterv1.LeaseMessagesResponse
	resp.decode(c.t, &out)
	if out.RunID != runID {
		c.t.Fatalf("the answer names run %s", out.RunID)
	}
	return out.Messages
}

func (c *client) ingestTurn(l clusterv1.Lease, turn runv1.TurnReport) response {
	return c.post("/ingest/turns", c.token(), clusterv1.TurnIngestRequest{
		ClusterID: c.cluster, RunID: l.RunID, Epoch: l.Epoch, Attempt: l.Attempt, Turn: turn,
	})
}

func (c *client) mustIngestTurn(l clusterv1.Lease, turn runv1.TurnReport) clusterv1.TurnIngestResponse {
	c.t.Helper()
	resp := c.ingestTurn(l, turn)
	if resp.status != http.StatusOK {
		c.t.Fatalf("ingest turn: status %d body %s", resp.status, resp.body)
	}
	var out clusterv1.TurnIngestResponse
	resp.decode(c.t, &out)
	return out
}

func turnReport(l clusterv1.Lease, turn int32, consumed int64, text string) runv1.TurnReport {
	return runv1.TurnReport{
		RunID: l.RunID, Attempt: l.Attempt, Turn: turn, ConsumedSeq: consumed,
		Reply:      runv1.TurnReply{Text: text, State: runv1.TurnNeedsInput},
		FinishedAt: time.Now(),
	}
}

func mustSend(t *testing.T, b *backend.Backend, id runv1.ULID, text string) int64 {
	t.Helper()
	seq, err := b.SendMessage(id, text)
	if err != nil {
		t.Fatalf("send %q: %v", text, err)
	}
	return seq
}

// sessionCommands picks the session's commands for one run out of a response.
func sessionCommands(cmds []clusterv1.Command, id runv1.ULID) (messages *clusterv1.Command, closing bool) {
	for i, cmd := range cmds {
		if cmd.RunID != id {
			continue
		}
		switch cmd.Type {
		case clusterv1.CommandMessages:
			messages = &cmds[i]
		case clusterv1.CommandCloseSession:
			closing = true
		}
	}
	return messages, closing
}

func messageStates(t *testing.T, b *backend.Backend, id runv1.ULID) string {
	t.Helper()
	s, ok := b.Session(id)
	if !ok {
		t.Fatalf("no run %s", id)
	}
	var out []string
	for _, m := range s.Messages {
		out = append(out, fmt.Sprintf("%d:%s", m.Seq, m.State))
	}
	return strings.Join(out, " ")
}

// end drives a leased run to Succeeded, with a session summary.
func end(t *testing.T, c *client, l clusterv1.Lease, reason runv1.SessionEndReason, turns int32) {
	t.Helper()
	c.ingest(observation(l, runv1.PhaseSucceeded))
	req := completionFor(l, "0.1000")
	req.Completion.Session = &runv1.SessionSummary{Turns: turns, EndReason: reason}
	if resp := c.completion(req); resp.status != http.StatusOK {
		t.Fatalf("completion: status %d body %s", resp.status, resp.body)
	}
}

func TestARunWithASessionIsLeasedOnlyToAPollThatDeclaresSessions(t *testing.T) {
	t.Parallel()
	b, c := start(t)
	id := b.Enqueue(sessionSpec())

	// Every other feature, but not this one: the run waits in Queued.
	resp := c.lease(clusterv1.LeaseRequest{
		FreeSlots: 1, WaitSeconds: 1,
		Features: []clusterv1.Feature{clusterv1.FeatureExtraRepos, clusterv1.FeatureEnvironments},
	})
	if resp.status != http.StatusNoContent {
		t.Fatalf("a poll without sessions got status %d body %s", resp.status, resp.body)
	}
	if st, _ := b.RunState(id); st.Status != clusterv1.StatusQueued {
		t.Fatalf("the run is %s, not Queued", st.Status)
	}

	l := c.leaseSession()
	if l.RunID != id || l.Spec.Session == nil || l.Spec.Session.MaxTurns != 10 {
		t.Fatalf("the lease: run %s session %+v", l.RunID, l.Spec.Session)
	}
}

func TestARunWithoutASessionIsLeasedWithoutTheFeature(t *testing.T) {
	t.Parallel()
	b, c := start(t)
	id := b.Enqueue(sampleSpec())
	if l := c.mustLease(); l.RunID != id {
		t.Fatalf("leased %s", l.RunID)
	}
}

func TestAMessageIsIssuedInEveryCommandCarryingResponseUntilATurnAnswersIt(t *testing.T) {
	t.Parallel()
	b, c := start(t)
	id := b.Enqueue(sessionSpec())
	l := c.leaseSession()

	// A message that arrives while the work is being materialised rides on
	// the ack, with the highest seq the backend holds.
	mustSend(t, b, id, "first")
	mustSend(t, b, id, "second")
	ack := c.mustAck(id, l.Epoch)
	if cmd, _ := sessionCommands(ack.Commands, id); cmd == nil || cmd.Seq != 2 || cmd.Epoch != l.Epoch {
		t.Fatalf("the ack carries %+v", ack.Commands)
	}

	// The heartbeat repeats it: commands have no queue and no acknowledgement.
	for i := 0; i < 2; i++ {
		hb := c.heartbeat(clusterv1.HeartbeatRequest{Runs: []clusterv1.RunObservation{observation(l, runv1.PhaseRunning)}})
		if cmd, _ := sessionCommands(hb.Commands, id); cmd == nil || cmd.Seq != 2 {
			t.Fatalf("heartbeat %d carries %+v", i+1, hb.Commands)
		}
	}

	// Turn 1 answered the prompt, not the messages: still issued.
	resp := c.mustIngestTurn(l, turnReport(l, 1, 0, "here is the plan"))
	if cmd, _ := sessionCommands(resp.Commands, id); cmd == nil || cmd.Seq != 2 {
		t.Fatalf("after turn 1 the turn ingest carries %+v", resp.Commands)
	}

	// Turn 2 answered both: no more.
	resp = c.mustIngestTurn(l, turnReport(l, 2, 2, "done both"))
	if cmd, _ := sessionCommands(resp.Commands, id); cmd != nil {
		t.Fatalf("an answered session is still issued %+v", cmd)
	}
	hb := c.heartbeat(clusterv1.HeartbeatRequest{Runs: []clusterv1.RunObservation{observation(l, runv1.PhaseRunning)}})
	if cmd, _ := sessionCommands(hb.Commands, id); cmd != nil {
		t.Fatalf("the heartbeat still carries %+v", cmd)
	}

	// A third message starts it again, with its own seq.
	mustSend(t, b, id, "third")
	hb = c.heartbeat(clusterv1.HeartbeatRequest{Runs: []clusterv1.RunObservation{observation(l, runv1.PhaseRunning)}})
	if cmd, _ := sessionCommands(hb.Commands, id); cmd == nil || cmd.Seq != 3 {
		t.Fatalf("after a third message the heartbeat carries %+v", hb.Commands)
	}

	// And the completion is a command-carrying response like any other.
	req := completionFor(l, "0.1000")
	cresp := c.completion(req)
	var out clusterv1.CompletionIngestResponse
	cresp.decode(t, &out)
	if cmd, _ := sessionCommands(out.Commands, id); cmd == nil || cmd.Seq != 3 {
		t.Fatalf("the completion carries %+v", out.Commands)
	}
}

func TestACloseRequestIsCloseSessionUntilTheRunIsTerminal(t *testing.T) {
	t.Parallel()
	b, c := start(t)
	id := b.Enqueue(sessionSpec())
	l := c.leaseSession()
	c.mustAck(id, l.Epoch)

	if err := b.CloseSession(id); err != nil {
		t.Fatalf("close: %v", err)
	}
	// The first request wins; a repeat is not an error and changes nothing.
	if err := b.CloseSession(id); err != nil {
		t.Fatalf("a repeated close: %v", err)
	}
	// A closing session takes no more messages.
	if _, err := b.SendMessage(id, "one more thing"); !errors.Is(err, backend.ErrSessionNotOpen) {
		t.Fatalf("a message to a closing session: %v", err)
	}

	for i := 0; i < 2; i++ {
		hb := c.heartbeat(clusterv1.HeartbeatRequest{Runs: []clusterv1.RunObservation{observation(l, runv1.PhaseRunning)}})
		if _, closing := sessionCommands(hb.Commands, id); !closing {
			t.Fatalf("heartbeat %d carries %+v", i+1, hb.Commands)
		}
	}
	resp := c.mustIngestTurn(l, turnReport(l, 1, 0, "the answer"))
	if _, closing := sessionCommands(resp.Commands, id); !closing {
		t.Fatalf("the turn ingest carries %+v", resp.Commands)
	}

	end(t, c, l, runv1.SessionEndClosed, 1)
	hb := c.heartbeat(clusterv1.HeartbeatRequest{})
	if _, closing := sessionCommands(hb.Commands, id); closing {
		t.Fatal("closeSession went out for a terminal run")
	}
	resp = c.mustIngestTurn(l, turnReport(l, 1, 0, "the answer"))
	if _, closing := sessionCommands(resp.Commands, id); closing || !resp.Duplicate {
		t.Fatalf("a repeated turn after the end: duplicate=%t commands %+v", resp.Duplicate, resp.Commands)
	}
	if s, _ := b.Session(id); s.EndReason != runv1.SessionEndClosed || s.Turn != 1 {
		t.Fatalf("the session ended %q after %d turns", s.EndReason, s.Turn)
	}
}

func TestMessagesAreReadAboveAfterSixteenAtATimeAndMarkedDelivered(t *testing.T) {
	t.Parallel()
	b, c := start(t)
	id := b.Enqueue(sessionSpec())
	l := c.leaseSession()
	c.mustAck(id, l.Epoch)

	// Ten is the most a session holds unanswered, so twenty takes a turn
	// in between.
	for i := 1; i <= 10; i++ {
		mustSend(t, b, id, fmt.Sprintf("message %d", i))
	}
	c.mustIngestTurn(l, turnReport(l, 2, 10, "answered ten"))
	for i := 11; i <= 20; i++ {
		mustSend(t, b, id, fmt.Sprintf("message %d", i))
	}

	resp := c.getMessages(id, l.Epoch, 0)
	if resp.headers.Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control %q", resp.headers.Get("Cache-Control"))
	}
	page := c.mustGetMessages(id, l.Epoch, 0)
	if len(page) != runv1.MaxMessagesPerFetch || page[0].Seq != 1 || page[15].Seq != 16 ||
		page[15].Text != "message 16" || page[15].CreatedAt.IsZero() {
		t.Fatalf("the first page: %d messages, %+v", len(page), page)
	}
	want := "1:answered 2:answered 3:answered 4:answered 5:answered 6:answered 7:answered 8:answered " +
		"9:answered 10:answered 11:delivered 12:delivered 13:delivered 14:delivered 15:delivered " +
		"16:delivered 17:queued 18:queued 19:queued 20:queued"
	if got := messageStates(t, b, id); got != want {
		t.Fatalf("after one page:\n got %s\nwant %s", got, want)
	}

	page = c.mustGetMessages(id, l.Epoch, 16)
	if len(page) != 4 || page[0].Seq != 17 || page[3].Seq != 20 {
		t.Fatalf("the second page: %+v", page)
	}
	// A read is a read: the same page again changes nothing.
	if again := c.mustGetMessages(id, l.Epoch, 16); len(again) != 4 {
		t.Fatalf("the page again: %d messages", len(again))
	}
	if page := c.mustGetMessages(id, l.Epoch, 20); len(page) != 0 {
		t.Fatalf("above the last: %+v", page)
	}
	if s, _ := b.Session(id); s.Messages[19].State != backend.MessageDelivered || s.Messages[19].DeliveredAt == nil {
		t.Fatalf("message 20: %+v", s.Messages[19])
	}
}

func TestAMessagesReadIsFencedByTheEpoch(t *testing.T) {
	t.Parallel()
	b, c := start(t)
	other := join(t, b, c, "kid-b", "cluster-b")
	id := b.Enqueue(sessionSpec())
	l := c.leaseSession()
	c.mustAck(id, l.Epoch)
	mustSend(t, b, id, "hello")

	t.Run("an epoch never issued is fatal", func(t *testing.T) {
		resp := c.getMessages(id, l.Epoch+1, 0)
		if p := resp.problem(t); resp.status != http.StatusBadRequest ||
			p.Code != clusterv1.CodeInvalidRequest || p.Action != clusterv1.ActionFatal {
			t.Fatalf("%d %s/%s", resp.status, p.Code, p.Action)
		}
	})
	t.Run("a malformed epoch or after is fatal", func(t *testing.T) {
		for _, resp := range []response{c.getMessages(id, 0, 0), c.getMessages(id, l.Epoch, -1)} {
			if p := resp.problem(t); resp.status != http.StatusBadRequest || p.Action != clusterv1.ActionFatal {
				t.Fatalf("%d %s/%s", resp.status, p.Code, p.Action)
			}
		}
	})
	t.Run("another cluster is told to abandon", func(t *testing.T) {
		resp := other.getMessages(id, l.Epoch, 0)
		if p := resp.problem(t); resp.status != http.StatusForbidden ||
			p.Code != clusterv1.CodeRunLeasedByAnotherCluster || p.Action != clusterv1.ActionAbandon {
			t.Fatalf("%d %s/%s", resp.status, p.Code, p.Action)
		}
	})
	if got := messageStates(t, b, id); got != "1:queued" {
		t.Fatalf("a refused read marked something: %s", got)
	}

	// A new epoch is a new attempt that does not reopen the session: the old
	// holder's read is an abandon, and nothing was delivered by it.
	b.Reassign(id)
	resp := c.getMessages(id, l.Epoch, 0)
	if p := resp.problem(t); resp.status != http.StatusConflict ||
		p.Code != clusterv1.CodeEpochMismatch || p.Action != clusterv1.ActionAbandon {
		t.Fatalf("a stale epoch: %d %s/%s", resp.status, p.Code, p.Action)
	}
	if got := messageStates(t, b, id); got != "1:queued" {
		t.Fatalf("a stale read marked something: %s", got)
	}
}

func TestATurnIsRecordedOnceAndARepeatIsADuplicate(t *testing.T) {
	t.Parallel()
	b, c := start(t)
	id := b.Enqueue(sessionSpec())
	l := c.leaseSession()
	c.mustAck(id, l.Epoch)
	mustSend(t, b, id, "add the tests")
	mustSend(t, b, id, "and the docs")
	c.mustGetMessages(id, l.Epoch, 0)

	turn := turnReport(l, 2, 1, "added the tests")
	turn.Reply.Questions = []runv1.TurnQuestion{{ID: "docs", Text: "Which docs?", Options: []string{"README", "all"}}}
	if resp := c.mustIngestTurn(l, turn); resp.Duplicate || resp.RunID != id {
		t.Fatalf("the first report: %+v", resp)
	}
	if got := messageStates(t, b, id); got != "1:answered 2:delivered" {
		t.Fatalf("after turn 2: %s", got)
	}

	// The same turn again, from a controller that did not hear the answer —
	// even with different words, the first stands: the person has read it.
	repeat := turn
	repeat.Reply.Text = "something else"
	repeat.ConsumedSeq = 2
	if resp := c.mustIngestTurn(l, repeat); !resp.Duplicate {
		t.Fatal("a repeated turn is not a duplicate")
	}
	s, _ := b.Session(id)
	if len(s.Replies) != 1 || s.Replies[0].Report.Reply.Text != "added the tests" ||
		s.Replies[0].Report.Reply.Questions[0].ID != "docs" || s.Replies[0].Epoch != l.Epoch {
		t.Fatalf("the replies: %+v", s.Replies)
	}
	if s.Turn != 2 || s.AnsweredSeq != 1 || s.Messages[0].Turn != 2 || s.Messages[0].AnsweredAt == nil {
		t.Fatalf("turn %d answered %d, message 1 %+v", s.Turn, s.AnsweredSeq, s.Messages[0])
	}
	if got := messageStates(t, b, id); got != "1:answered 2:delivered" {
		t.Fatalf("a duplicate changed the messages: %s", got)
	}

	// An earlier turn arriving late is recorded and lowers nothing.
	c.mustIngestTurn(l, turnReport(l, 1, 0, "the plan"))
	if s, _ := b.Session(id); s.Turn != 2 || s.AnsweredSeq != 1 || len(s.Replies) != 2 || s.Replies[0].Report.Turn != 1 {
		t.Fatalf("after a late turn 1: turn %d answered %d replies %d", s.Turn, s.AnsweredSeq, len(s.Replies))
	}
}

func TestATurnReportBreakingALimitIsRefusedAsFatal(t *testing.T) {
	t.Parallel()
	b, c := start(t)
	id := b.Enqueue(sessionSpec())
	l := c.leaseSession()
	c.mustAck(id, l.Epoch)

	tooMany := make([]runv1.TurnQuestion, runv1.MaxReplyQuestions+1)
	for i := range tooMany {
		tooMany[i] = runv1.TurnQuestion{Text: "why?"}
	}
	for name, mutate := range map[string]func(*runv1.TurnReport){
		"turn zero":                  func(r *runv1.TurnReport) { r.Turn = 0 },
		"turn 1 answering a message": func(r *runv1.TurnReport) { r.ConsumedSeq = 1 },
		"a reply over 64 KiB":        func(r *runv1.TurnReport) { r.Reply.Text = strings.Repeat("x", runv1.MaxReplyBytes+1) },
		"an unknown state":           func(r *runv1.TurnReport) { r.Reply.State = "thinking" },
		"too many questions":         func(r *runv1.TurnReport) { r.Reply.Questions = tooMany },
		"an empty question":          func(r *runv1.TurnReport) { r.Reply.Questions = []runv1.TurnQuestion{{Text: " "}} },
		"another run in the report":  func(r *runv1.TurnReport) { r.RunID = "01J0000000000000000000OTHER" },
	} {
		t.Run(name, func(t *testing.T) {
			report := turnReport(l, 1, 0, "fine")
			mutate(&report)
			resp := c.ingestTurn(l, report)
			if p := resp.problem(t); resp.status != http.StatusBadRequest ||
				p.Code != clusterv1.CodeInvalidRequest || p.Action != clusterv1.ActionFatal {
				t.Fatalf("%d %s/%s %s", resp.status, p.Code, p.Action, p.Detail)
			}
		})
	}
	if s, _ := b.Session(id); len(s.Replies) != 0 || s.Turn != 0 {
		t.Fatalf("a refused report was recorded: %+v", s.Replies)
	}

	// And under a stale epoch, a valid one is an abandon.
	b.Reassign(id)
	resp := c.ingestTurn(l, turnReport(l, 1, 0, "fine"))
	if p := resp.problem(t); resp.status != http.StatusConflict || p.Action != clusterv1.ActionAbandon {
		t.Fatalf("a stale turn: %d %s/%s", resp.status, p.Code, p.Action)
	}
}

func TestAnEndedRunMarksItsUnansweredMessagesUndelivered(t *testing.T) {
	t.Parallel()
	b, c := start(t)
	id := b.Enqueue(sessionSpec())
	l := c.leaseSession()
	c.mustAck(id, l.Epoch)
	mustSend(t, b, id, "one")
	mustSend(t, b, id, "two")
	c.mustGetMessages(id, l.Epoch, 0)
	mustSend(t, b, id, "three")
	c.mustIngestTurn(l, turnReport(l, 2, 1, "did one"))
	if got := messageStates(t, b, id); got != "1:answered 2:delivered 3:queued" {
		t.Fatalf("before the end: %s", got)
	}

	// The status, not the phase: Succeeded without its completion is
	// CompletedWithoutResult, which is not yet the end.
	c.ingest(observation(l, runv1.PhaseSucceeded))
	if got := messageStates(t, b, id); got != "1:answered 2:delivered 3:queued" {
		t.Fatalf("before the completion: %s", got)
	}
	req := completionFor(l, "0.1000")
	req.Completion.Session = &runv1.SessionSummary{Turns: 2, EndReason: runv1.SessionEndIdle}
	c.completion(req)

	if got := messageStates(t, b, id); got != "1:answered 2:undelivered 3:undelivered" {
		t.Fatalf("after the end: %s", got)
	}
	s, _ := b.Session(id)
	if s.EndReason != runv1.SessionEndIdle || s.State != "" || s.UserSeq != 3 {
		t.Fatalf("the session: %+v", s)
	}
	// Nobody fetches an undelivered message, nothing is issued for it, and the
	// session takes no new one.
	if page := c.mustGetMessages(id, l.Epoch, 0); len(page) != 1 || page[0].Seq != 1 {
		t.Fatalf("after the end the read returns %+v", page)
	}
	hb := c.heartbeat(clusterv1.HeartbeatRequest{})
	if cmd, _ := sessionCommands(hb.Commands, id); cmd != nil {
		t.Fatalf("messages issued for an ended run: %+v", cmd)
	}
	if _, err := b.SendMessage(id, "four"); !errors.Is(err, backend.ErrSessionNotOpen) {
		t.Fatalf("a message to an ended session: %v", err)
	}
}

func TestARunFailedWithoutAClusterMarksItsMessagesUndelivered(t *testing.T) {
	t.Parallel()
	b, c := start(t, backend.WithMaxAckExpiries(1))
	id := b.Enqueue(sessionSpec())
	c.leaseSession()
	mustSend(t, b, id, "are you there?")
	// The ack never comes: the run fails on the ack ceiling, a terminal status
	// no controller reported.
	b.AdvanceClock(time.Hour)
	if st, _ := b.RunState(id); st.Status != clusterv1.StatusFailed {
		t.Fatalf("the run is %s", st.Status)
	}
	if got := messageStates(t, b, id); got != "1:undelivered" {
		t.Fatalf("after the failure: %s", got)
	}
}

func TestAMessageIsRefusedWhereThePublicAPIWouldRefuseIt(t *testing.T) {
	t.Parallel()
	b, c := start(t)
	// The session first: it is the one leased below, in queue order.
	id := b.Enqueue(sessionSpec())
	plain := b.Enqueue(sampleSpec())
	if _, err := b.SendMessage(plain, "hello"); !errors.Is(err, backend.ErrSessionNotOpen) {
		t.Fatalf("a run without a session: %v", err)
	}
	if err := b.CloseSession(plain); !errors.Is(err, backend.ErrSessionNotOpen) {
		t.Fatalf("closing a run without a session: %v", err)
	}

	for name, text := range map[string]string{
		"blank":     "  \n",
		"too large": strings.Repeat("x", runv1.MaxMessageBytes+1),
		"not UTF-8": "\xff",
	} {
		if _, err := b.SendMessage(id, text); !errors.Is(err, backend.ErrInvalidMessage) {
			t.Errorf("%s: %v", name, err)
		}
	}

	// Seq is gapless from 1, and ten unanswered is the most.
	for i := int64(1); i <= 10; i++ {
		if seq := mustSend(t, b, id, "again"); seq != i {
			t.Fatalf("message %d got seq %d", i, seq)
		}
	}
	if _, err := b.SendMessage(id, "eleven"); !errors.Is(err, backend.ErrTooManyPending) {
		t.Fatalf("the eleventh unanswered: %v", err)
	}
	// A turn answering them makes room.
	l := c.leaseSession()
	c.mustAck(id, l.Epoch)
	c.mustIngestTurn(l, turnReport(l, 2, 10, "all of them"))
	if seq := mustSend(t, b, id, "eleven"); seq != 11 {
		t.Fatalf("after the turn, seq %d", seq)
	}
}

func TestTheSessionStateComesFromTheControllersObservations(t *testing.T) {
	t.Parallel()
	b, c := start(t)
	id := b.Enqueue(sessionSpec())
	l := c.leaseSession()
	c.mustAck(id, l.Epoch)

	obs := observation(l, runv1.PhaseRunning)
	obs.Session = &clusterv1.SessionObservation{State: runv1.SessionAwaiting, Turn: 3}
	c.heartbeat(clusterv1.HeartbeatRequest{Runs: []clusterv1.RunObservation{obs}})
	if s, _ := b.Session(id); s.State != runv1.SessionAwaiting || s.Turn != 3 {
		t.Fatalf("after the heartbeat: %+v", s)
	}

	// A state outside the contract is ignored, and the turn never falls.
	obs.Session = &clusterv1.SessionObservation{State: "napping", Turn: 1}
	c.heartbeat(clusterv1.HeartbeatRequest{Runs: []clusterv1.RunObservation{obs}})
	obs.Session = &clusterv1.SessionObservation{State: runv1.SessionWorking, Turn: 1}
	c.ingest(obs)
	if s, _ := b.Session(id); s.State != runv1.SessionWorking || s.Turn != 3 {
		t.Fatalf("after the ingest: %+v", s)
	}
}

func TestALeaseOfASessionCarriesLinksThatOutliveIt(t *testing.T) {
	t.Parallel()
	b, c := start(t, backend.WithArtifactMode(runv1.ArtifactModeObjectStore))
	b.Enqueue(sessionSpec())
	l := c.leaseSession()
	// timeout 3600 + lifetime 3600, times the default multiplier of 2.
	if left := time.Until(l.Artifacts.ExpiresAt); left < 3*time.Hour+50*time.Minute {
		t.Fatalf("the bundle expires in %s", left)
	}
}
