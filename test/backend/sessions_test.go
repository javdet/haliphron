package backend

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"testing"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// Sessions: a run whose role keeps its pod, the person's messages to it, and
// the agent's answers back (architecture §12.5, Cluster API §10a). The
// controller's side is played by the probe, which says exactly what a test
// tells it to.

const sessionRole = `{"description": "keeps a session", "session": {}}`

// leaseWith polls declaring features, as a controller of this build does.
func (p *probe) leaseWith(features ...clusterv1.Feature) []clusterv1.Lease {
	p.t.Helper()
	var out clusterv1.LeaseResponse
	_, problem := p.post("/clusters/"+string(p.clusterID)+"/leases", p.token(),
		clusterv1.LeaseRequest{FreeSlots: 5, WaitSeconds: 1, Features: features}, &out)
	if problem != nil {
		p.t.Fatalf("lease: %+v", problem)
	}
	return out.Leases
}

// messages reads a session's messages the way a controller does.
func (p *probe) messages(runID runv1.ULID, epoch, after int64) (int, clusterv1.LeaseMessagesResponse) {
	p.t.Helper()
	req, err := http.NewRequest(http.MethodGet, p.base+clusterv1.BasePath+"/leases/"+string(runID)+
		"/messages?epoch="+strconv.FormatInt(epoch, 10)+"&after="+strconv.FormatInt(after, 10), nil)
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+p.token())
	req.Header.Set(clusterv1.HeaderControllerVersion, p.version)
	resp, err := p.http.Do(req)
	if err != nil {
		p.t.Fatalf("read messages: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var out clusterv1.LeaseMessagesResponse
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(body, &out); err != nil {
			p.t.Fatalf("decode messages: %v (%s)", err, body)
		}
		if resp.Header.Get("Cache-Control") != "no-store" {
			p.t.Error("messages were answered without no-store")
		}
	}
	return resp.StatusCode, out
}

// turn relays one finished turn.
func (p *probe) turn(runID runv1.ULID, epoch int64, t runv1.TurnReport) (clusterv1.TurnIngestResponse, *clusterv1.Problem) {
	p.t.Helper()
	t.RunID = runID
	if t.FinishedAt.IsZero() {
		t.FinishedAt = time.Now()
	}
	if t.Reply.State == "" {
		t.Reply.State = runv1.TurnNeedsInput
	}
	var out clusterv1.TurnIngestResponse
	_, problem := p.post("/ingest/turns", p.token(), clusterv1.TurnIngestRequest{
		ClusterID: p.clusterID, RunID: runID, Epoch: epoch, Attempt: t.Attempt, Turn: t,
	}, &out)
	return out, problem
}

func commandsOf(cmds []clusterv1.Command, runID runv1.ULID, typ clusterv1.CommandType) []clusterv1.Command {
	var out []clusterv1.Command
	for _, c := range cmds {
		if c.RunID == runID && c.Type == typ {
			out = append(out, c)
		}
	}
	return out
}

// startSession registers a cluster, saves a session role, admits a run under
// it and takes the lease as a controller with the sessions feature.
func startSession(t *testing.T, h *harness) (*probe, clusterv1.Lease) {
	t.Helper()
	p := newProbe(t, h, "sessions")
	if err := h.putRole(t, "talker", sessionRole); err != nil {
		t.Fatalf("save the session role: %v", err)
	}
	submitted := h.Submit(func(r *run.SubmitRequest) { r.Role = "talker" })
	leases := p.leaseWith(clusterv1.FeatureSessions)
	if len(leases) != 1 || leases[0].RunID != submitted.ID {
		t.Fatalf("leased %d runs, want the session run", len(leases))
	}
	if _, problem := p.Ack(submitted.ID, leases[0].Epoch); problem != nil {
		t.Fatalf("ack: %+v", problem)
	}
	return p, leases[0]
}

// A run with a session goes only to a controller that carries sessions out.
// The spec it carries is the role's, held at the defaults.
func TestASessionRunIsLeasedOnlyToAControllerThatCarriesSessions(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	p := newProbe(t, h, "old")
	if err := h.putRole(t, "talker", sessionRole); err != nil {
		t.Fatal(err)
	}
	submitted := h.Submit(func(r *run.SubmitRequest) { r.Role = "talker" })

	if leases := p.leaseWith(clusterv1.FeatureExtraRepos, clusterv1.FeatureEnvironments); len(leases) != 0 {
		t.Fatalf("a controller without the sessions feature was leased %d runs", len(leases))
	}
	leases := p.leaseWith(clusterv1.FeatureSessions)
	if len(leases) != 1 || leases[0].RunID != submitted.ID {
		t.Fatalf("the sessions controller was leased %d runs", len(leases))
	}
	got := leases[0].Spec.Session
	want := runv1.SessionSpec{IdleTimeoutSeconds: 900, MaxLifetimeSeconds: 7200, MaxTurns: 20}
	if got == nil || *got != want {
		t.Fatalf("spec.session is %+v, want %+v", got, want)
	}
}

// A request narrows a role's session or turns it off; it raises nothing, and
// it cannot open one its role does not keep.
func TestARequestOnlyNarrowsItsRolesSession(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	newProbe(t, h, "c")
	writer := h.Token(store.ScopeRunsWrite, store.ScopeRunsRead)
	if err := h.putRole(t, "talker", `{"session": {"idleTimeoutSeconds": 600, "maxTurns": 10}}`); err != nil {
		t.Fatal(err)
	}
	if err := h.putRole(t, "plain", `{}`); err != nil {
		t.Fatal(err)
	}

	submit := func(body map[string]any) (int, map[string]any) {
		var out map[string]any
		body["prompt"] = "go"
		return h.call(t, writer, http.MethodPost, "/api/v1/runs", body, &out), out
	}

	status, out := submit(map[string]any{"role": "talker", "session": map[string]any{"idle_timeout_seconds": 300, "max_turns": 3}})
	if status != http.StatusAccepted && status != http.StatusCreated {
		t.Fatalf("a narrowing request answered %d: %v", status, out)
	}
	sess, _ := out["session"].(map[string]any)
	if sess["idle_timeout_seconds"] != 300.0 || sess["max_turns"] != 3.0 || sess["max_lifetime_seconds"] != 7200.0 {
		t.Fatalf("the narrowed session is %v", sess)
	}
	if sess["state"] != "starting" {
		t.Errorf("a session not yet started is %v", sess["state"])
	}

	if status, out := submit(map[string]any{"role": "talker", "session": map[string]any{"max_turns": 11}}); status != http.StatusUnprocessableEntity {
		t.Fatalf("a request above the role's turns answered %d: %v", status, out)
	}
	if status, out := submit(map[string]any{"role": "plain", "session": map[string]any{}}); status != http.StatusUnprocessableEntity {
		t.Fatalf("a session on a role without one answered %d: %v", status, out)
	}
	status, out = submit(map[string]any{"role": "talker", "session": false})
	if status != http.StatusAccepted && status != http.StatusCreated {
		t.Fatalf("turning the session off answered %d: %v", status, out)
	}
	if out["session"] != nil {
		t.Fatalf("a run with session false has a session: %v", out["session"])
	}
	if err := h.putRole(t, "wild", `{"session": {"idleTimeoutSeconds": 5}}`); err == nil {
		t.Error("a role with a five-second idle timeout was saved")
	}
}

// Only a person on the other end gets a session: what an agent, a schedule, an
// alert or a chat bot starts is one-shot whatever its role says.
func TestOnlyAPersonsRunKeepsASession(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	if err := h.putRole(t, "talker", sessionRole); err != nil {
		t.Fatal(err)
	}
	for _, via := range []string{"agent", "schedule", "alertmanager", "mattermost", "slack", "telegram"} {
		r := h.Submit(func(r *run.SubmitRequest) { r.Role = "talker"; r.CreatedVia = via })
		if r.Session != nil {
			t.Errorf("a run started by %s keeps a session", via)
		}
	}
	for _, via := range []string{"api", "mcp", "ui"} {
		r := h.Submit(func(r *run.SubmitRequest) { r.Role = "talker"; r.CreatedVia = via })
		if r.Session == nil {
			t.Errorf("a run started by %s has no session", via)
		}
	}
}

// The whole round: a person's message reaches the controller as a command and
// a read, the agent's turns come back, the person reads the conversation.
func TestAMessageReachesTheControllerAndTheAnswerComesBack(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	p, lease := startSession(t, h)
	id := lease.RunID
	person := h.Token(store.ScopeRunsWrite, store.ScopeRunsRead)

	if hb := p.Heartbeat(false); len(commandsOf(hb.Commands, id, clusterv1.CommandMessages)) != 0 {
		t.Fatal("a session with no messages was sent a messages command")
	}
	if _, problem := p.turn(id, lease.Epoch, runv1.TurnReport{Attempt: 1, Turn: 1,
		Reply: runv1.TurnReply{Text: "Which database?", Questions: []runv1.TurnQuestion{
			{ID: "db", Text: "Which database?", Options: []string{"postgres", "mysql"}}}}}); problem != nil {
		t.Fatalf("turn 1: %+v", problem)
	}

	var sent map[string]any
	if status := h.call(t, person, http.MethodPost, "/api/v1/runs/"+string(id)+"/messages",
		map[string]any{"text": "postgres"}, &sent); status != http.StatusAccepted {
		t.Fatalf("send answered %d: %v", status, sent)
	}
	if sent["seq"] != 1.0 || sent["state"] != store.MessageQueued {
		t.Fatalf("the message is %v", sent)
	}

	cmds := commandsOf(p.Heartbeat(false).Commands, id, clusterv1.CommandMessages)
	if len(cmds) != 1 || cmds[0].Seq != 1 || cmds[0].Epoch != lease.Epoch {
		t.Fatalf("the heartbeat carried %+v, want messages up to seq 1", cmds)
	}
	status, got := p.messages(id, lease.Epoch, 0)
	if status != http.StatusOK || len(got.Messages) != 1 || got.Messages[0].Text != "postgres" || got.Messages[0].Seq != 1 {
		t.Fatalf("the controller read %d %+v", status, got)
	}
	if status, got := p.messages(id, lease.Epoch, 1); status != http.StatusOK || len(got.Messages) != 0 {
		t.Fatalf("a read above what the controller holds returned %+v", got)
	}

	resp, problem := p.turn(id, lease.Epoch, runv1.TurnReport{Attempt: 1, Turn: 2, ConsumedSeq: 1,
		Reply: runv1.TurnReply{Text: "Done, on postgres.", State: runv1.TurnDone}})
	if problem != nil || resp.Duplicate {
		t.Fatalf("turn 2: %+v %+v", problem, resp)
	}
	if len(commandsOf(resp.Commands, id, clusterv1.CommandMessages)) != 0 {
		t.Error("an answered message is still a messages command")
	}
	if again, _ := p.turn(id, lease.Epoch, runv1.TurnReport{Attempt: 1, Turn: 2, ConsumedSeq: 1,
		Reply: runv1.TurnReply{Text: "a second copy", State: runv1.TurnDone}}); !again.Duplicate {
		t.Error("a repeated turn was not a duplicate")
	}

	var conv struct {
		Session struct {
			Turn       int   `json:"turn"`
			Unanswered int64 `json:"unanswered_messages"`
		} `json:"session"`
		Messages []struct {
			Author    string `json:"author"`
			Text      string `json:"text"`
			State     string `json:"state"`
			Turn      int    `json:"turn"`
			Questions []struct {
				Text string `json:"text"`
			} `json:"questions"`
		} `json:"messages"`
	}
	if status := h.call(t, person, http.MethodGet, "/api/v1/runs/"+string(id)+"/messages", nil, &conv); status != http.StatusOK {
		t.Fatalf("read answered %d", status)
	}
	if len(conv.Messages) != 3 {
		t.Fatalf("the conversation has %d messages, want the first answer, the person's and the second", len(conv.Messages))
	}
	first, mine, last := conv.Messages[0], conv.Messages[1], conv.Messages[2]
	if first.Author != "agent" || len(first.Questions) != 1 || mine.Author != "person" ||
		mine.State != store.MessageAnswered || mine.Turn != 2 || last.Text != "Done, on postgres." {
		t.Fatalf("the conversation is %+v", conv.Messages)
	}
	if conv.Session.Turn != 2 || conv.Session.Unanswered != 0 {
		t.Fatalf("the session is %+v", conv.Session)
	}
}

// Nothing a person sends is lost silently: what the run never answered is
// marked undelivered when it ends, and a message after the end is refused.
func TestMessagesNobodyWillAnswerAreMarkedAndRefused(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	p, lease := startSession(t, h)
	id := lease.RunID
	person := h.Token(store.ScopeRunsWrite, store.ScopeRunsRead)

	h.call(t, person, http.MethodPost, "/api/v1/runs/"+string(id)+"/messages", map[string]any{"text": "one more thing"}, nil)
	p.Phase(id, lease.Epoch, 1, runv1.PhaseRunning)
	if _, problem := p.Complete(id, lease.Epoch, 1, runv1.CompletionReport{
		RunID: id, Attempt: 1, Status: runv1.CompletionSuccess, ExitCode: 0,
		Reason:  string(runv1.SessionEndIdle),
		Session: &runv1.SessionSummary{Turns: 1, EndReason: runv1.SessionEndIdle},
	}); problem != nil {
		t.Fatalf("complete: %+v", problem)
	}
	p.Phase(id, lease.Epoch, 1, runv1.PhaseSucceeded)

	msgs, err := h.Store.Messages(context.Background(), id, "", 10)
	if err != nil || len(msgs) != 1 || msgs[0].State != store.MessageUndelivered {
		t.Fatalf("the unanswered message is %+v (%v), want undelivered", msgs, err)
	}
	var refusal map[string]map[string]any
	if status := h.call(t, person, http.MethodPost, "/api/v1/runs/"+string(id)+"/messages",
		map[string]any{"text": "hello?"}, &refusal); status != http.StatusConflict || refusal["error"]["code"] != "session_not_open" {
		t.Fatalf("a message to an ended session answered %d %v", status, refusal)
	}
	r := h.Run(id)
	if r.Session == nil || r.Session.EndReason != runv1.SessionEndIdle {
		t.Fatalf("the run's session is %+v", r.Session)
	}
}

// A close is a command until the run ends; a second close changes nothing.
func TestClosingASessionIsACommandUntilTheRunEnds(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	p, lease := startSession(t, h)
	id := lease.RunID
	person := h.Token(store.ScopeRunsWrite, store.ScopeRunsRead)

	var view map[string]any
	if status := h.call(t, person, http.MethodPost, "/api/v1/runs/"+string(id)+"/session/close", nil, &view); status != http.StatusAccepted {
		t.Fatalf("close answered %d: %v", status, view)
	}
	if sess, _ := view["session"].(map[string]any); sess["state"] != "closing" {
		t.Fatalf("a closed session is %v", view["session"])
	}
	if status := h.call(t, person, http.MethodPost, "/api/v1/runs/"+string(id)+"/session/close", nil, nil); status != http.StatusAccepted {
		t.Fatalf("a second close answered %d", status)
	}
	if cmds := commandsOf(p.Heartbeat(false).Commands, id, clusterv1.CommandCloseSession); len(cmds) != 1 {
		t.Fatalf("the heartbeat carried %d closeSession commands", len(cmds))
	}
	if status := h.call(t, person, http.MethodPost, "/api/v1/runs/"+string(id)+"/messages",
		map[string]any{"text": "wait"}, nil); status != http.StatusConflict {
		t.Fatalf("a message to a closing session answered %d", status)
	}
}

// A person may hold only so many unanswered messages, and the installation only
// so many open sessions.
func TestPendingMessagesAndOpenSessionsAreBounded(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	_, lease := startSession(t, h)
	person := h.Token(store.ScopeRunsWrite, store.ScopeRunsRead)

	for i := 0; i < 10; i++ {
		if status := h.call(t, person, http.MethodPost, "/api/v1/runs/"+string(lease.RunID)+"/messages",
			map[string]any{"text": "and " + strconv.Itoa(i)}, nil); status != http.StatusAccepted {
			t.Fatalf("message %d answered %d", i+1, status)
		}
	}
	var refusal map[string]map[string]any
	if status := h.call(t, person, http.MethodPost, "/api/v1/runs/"+string(lease.RunID)+"/messages",
		map[string]any{"text": "eleven"}, &refusal); status != http.StatusConflict || refusal["error"]["code"] != "too_many_pending" {
		t.Fatalf("the eleventh unanswered message answered %d %v", status, refusal)
	}

	// One session is open; nine more fill the default limit of ten.
	for i := 0; i < 9; i++ {
		h.Submit(func(r *run.SubmitRequest) { r.Role = "talker" })
	}
	if status := h.call(t, person, http.MethodPost, "/api/v1/runs",
		map[string]any{"prompt": "one too many", "role": "talker"}, &refusal); status != http.StatusTooManyRequests ||
		refusal["error"]["code"] != "session_limit" {
		t.Fatalf("the eleventh open session answered %d %v", status, refusal)
	}
	var ok map[string]any
	if status := h.call(t, person, http.MethodPost, "/api/v1/runs",
		map[string]any{"prompt": "one-shot instead", "role": "talker", "session": false}, &ok); status != http.StatusAccepted &&
		status != http.StatusCreated {
		t.Fatalf("a one-shot run of the same role answered %d %v", status, ok)
	}
}

// A run's own token cannot write to a session, its own or another, over REST
// or MCP, and does not see the tools.
func TestARunsOwnTokenCannotWriteToASession(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	_, lease := startSession(t, h)
	agent := h.runToken(t, lease.RunID)

	var refusal map[string]map[string]any
	if status := h.call(t, agent, http.MethodPost, "/api/v1/runs/"+string(lease.RunID)+"/messages",
		map[string]any{"text": "talk to yourself"}, &refusal); status != http.StatusForbidden {
		t.Fatalf("an agent's message answered %d %v", status, refusal)
	}
	if status := h.call(t, agent, http.MethodPost, "/api/v1/runs/"+string(lease.RunID)+"/session/close", nil, nil); status != http.StatusForbidden {
		t.Fatalf("an agent's close answered %d", status)
	}
	tools := h.toolNames(t, agent)
	for _, name := range []string{"send_message", "get_messages", "close_session"} {
		if tools[name] {
			t.Errorf("a run's own token is offered %s", name)
		}
	}
}

// The MCP tools do what REST does, for a person's agent.
func TestAPersonsAgentHoldsTheConversationOverMCP(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	p, lease := startSession(t, h)
	person := h.Token(store.ScopeRunsWrite, store.ScopeRunsRead)

	tools := h.toolNames(t, person)
	for _, name := range []string{"send_message", "get_messages", "close_session"} {
		if !tools[name] {
			t.Fatalf("a person's token is not offered %s", name)
		}
	}
	if _, isErr := h.callTool(t, person, "send_message", map[string]any{"run_id": lease.RunID, "text": "use postgres"}); isErr {
		t.Fatal("send_message failed")
	}
	if _, problem := p.turn(lease.RunID, lease.Epoch, runv1.TurnReport{Attempt: 1, Turn: 2, ConsumedSeq: 1,
		Reply: runv1.TurnReply{Text: "switched to postgres"}}); problem != nil {
		t.Fatalf("turn: %+v", problem)
	}
	text, structured, isErr := h.toolText(t, person, "get_messages", map[string]any{"run_id": lease.RunID})
	if isErr {
		t.Fatalf("get_messages failed: %s", text)
	}
	if msgs, _ := structured["messages"].([]any); len(msgs) != 2 {
		t.Fatalf("get_messages returned %v", structured["messages"])
	}
	if _, isErr := h.callTool(t, person, "close_session", map[string]any{"run_id": lease.RunID}); isErr {
		t.Fatal("close_session failed")
	}
}

// The read and the turn are fenced by the epoch — one the backend never issued
// is a defect, refused as fatal by the rule every lease call follows — and a
// turn breaking a limit is refused as the pod's word.
func TestSessionTrafficIsFencedAndChecked(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	p, lease := startSession(t, h)

	if status, _ := p.messages(lease.RunID, lease.Epoch+1, 0); status != http.StatusBadRequest {
		t.Fatalf("a read under an epoch never issued answered %d", status)
	}
	if _, problem := p.turn(lease.RunID, lease.Epoch+1, runv1.TurnReport{Attempt: 1, Turn: 1,
		Reply: runv1.TurnReply{Text: "x"}}); problem == nil || problem.Action != clusterv1.ActionFatal {
		t.Fatalf("a turn under an epoch never issued was %+v", problem)
	}
	_, problem := p.turn(lease.RunID, lease.Epoch, runv1.TurnReport{Attempt: 1, Turn: 1,
		Reply: runv1.TurnReply{Text: "x", State: "maybe"}})
	if problem == nil || problem.Action != clusterv1.ActionFatal {
		t.Fatalf("a turn with an unknown state was %+v", problem)
	}
	if msgs, _ := h.Store.Messages(context.Background(), lease.RunID, "", 10); len(msgs) != 0 {
		t.Fatalf("a refused turn left %d messages", len(msgs))
	}
}
