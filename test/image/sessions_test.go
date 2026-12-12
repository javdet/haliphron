package image_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/fake/controlplane"
	"github.com/automagicops/haliphron/image/entrypoint"
)

// Sessions (agent runtime contract §14a): the pod waits after turn 1, pulls the
// person's messages from its controller, answers each batch with another turn
// resuming the CLI's conversation, and ends on idle, close, done, turns or
// lifetime — with finalize and notify once, at the end.

func sessionRun(idle, lifetime, turns int32) controlplane.RunRequest {
	return controlplane.RunRequest{
		Prompt: "find the slow query", Agent: runv1.AgentClaudeCode,
		Session: &runv1.SessionSpec{IdleTimeoutSeconds: idle, MaxLifetimeSeconds: lifetime, MaxTurns: turns},
	}
}

// conversation scripts a claude whose turns answer in order. Each answer may
// leave a turn.json; a turn beyond the script answers "nothing more".
type conversation struct {
	h       *harness
	mu      sync.Mutex
	turn    int
	answers []turnAnswer
	prompts []string
	session string
}

type turnAnswer struct {
	text     string
	turnJSON string
	exit     int32
	noID     bool
}

func (cv *conversation) handle(c entrypoint.Command) (entrypoint.CommandResult, error) {
	if c.Path != "claude" || (len(c.Args) > 0 && (c.Args[0] == "mcp" || c.Args[0] == "--version" ||
		c.Args[0] == "plugin")) {
		if c.Path == "claude" {
			fmt.Fprintln(c.Stdout, "1.2.3")
		}
		return entrypoint.CommandResult{}, nil
	}
	cv.mu.Lock()
	a := turnAnswer{text: "nothing more"}
	if cv.turn < len(cv.answers) {
		a = cv.answers[cv.turn]
	}
	cv.turn++
	prompt := ""
	if c.Stdin != nil {
		prompt = readAll(c)
	}
	cv.prompts = append(cv.prompts, prompt)
	cv.mu.Unlock()

	if a.turnJSON != "" {
		if err := os.WriteFile(cv.h.layout.Turn, []byte(a.turnJSON), 0o600); err != nil {
			cv.h.t.Errorf("writing turn.json: %v", err)
		}
	}
	body := map[string]any{"result": a.text, "num_turns": 3, "total_cost_usd": 0.25,
		"usage": map[string]any{"input_tokens": 1000, "output_tokens": 100}}
	if !a.noID {
		body["session_id"] = "sess_conversation"
	}
	raw, _ := json.Marshal(body)
	time.Sleep(2 * time.Millisecond)
	fmt.Fprintln(c.Stdout, string(raw))
	return entrypoint.CommandResult{ExitCode: a.exit}, nil
}

func readAll(c entrypoint.Command) string {
	b := new(strings.Builder)
	buf := make([]byte, 4096)
	for {
		n, err := c.Stdin.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			return b.String()
		}
	}
}

func (cv *conversation) promptOf(turn int) string {
	cv.mu.Lock()
	defer cv.mu.Unlock()
	if turn-1 < len(cv.prompts) {
		return cv.prompts[turn-1]
	}
	return ""
}

// runSession executes the pipeline in the background and returns a function
// that waits for its exit.
func runSession(t *testing.T, h *harness) func() (*entrypoint.Run, int32) {
	t.Helper()
	run := h.build()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	done := make(chan int32, 1)
	go func() { done <- run.Execute(ctx) }()
	return func() (*entrypoint.Run, int32) {
		defer cancel()
		select {
		case code := <-done:
			return run, code
		case <-time.After(90 * time.Second):
			t.Fatal("the session did not end")
			return nil, 0
		}
	}
}

func claudeRuns(h *harness) []entrypoint.Command {
	var out []entrypoint.Command
	for _, c := range h.commander.invocations("claude") {
		if len(c.Args) > 0 && c.Args[0] == "-p" {
			out = append(out, c)
		}
	}
	return out
}

// The whole conversation: turn 1 asks, the person answers, turn 2 resumes the
// same conversation with the answer as its prompt and says it is done; the
// run ends at once, Succeeded, with both turns reported and the session in its
// report.
func TestASessionAnswersAMessageInTheSameConversationAndEndsWhenTheAgentIsDone(t *testing.T) {
	h := newHarness(t, sessionRun(600, 3600, 10))
	cv := &conversation{h: h, answers: []turnAnswer{
		{text: "Which database?", turnJSON: `{"state":"needsInput","questions":[{"id":"db","text":"Which database?","options":["postgres","mysql"]}]}`},
		{text: "Indexed it on postgres.", turnJSON: `{"state":"done"}`},
	}}
	h.commander.handle = cv.handle

	wait := runSession(t, h)
	first, ok := h.cp.WaitForTurn(h.prepared.RunID, 1, 30*time.Second)
	if !ok {
		t.Fatal("turn 1 was never reported")
	}
	if first.Reply.Text != "Which database?" || first.Reply.State != runv1.TurnNeedsInput ||
		len(first.Reply.Questions) != 1 || first.Reply.Questions[0].Options[0] != "postgres" || first.ConsumedSeq != 0 {
		t.Fatalf("turn 1 reported %+v", first)
	}
	h.cp.PushMessage(h.prepared.RunID, "postgres, please")

	run, code := wait()
	if code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	turns := h.cp.Turns(h.prepared.RunID)
	if len(turns) != 2 || turns[1].Turn != 2 || turns[1].ConsumedSeq != 1 || turns[1].Reply.State != runv1.TurnDone {
		t.Fatalf("turns reported: %+v", turns)
	}
	calls := claudeRuns(h)
	if len(calls) != 2 {
		t.Fatalf("claude ran %d times, want 2", len(calls))
	}
	if slices.Contains(calls[0].Args, "--resume") {
		t.Error("turn 1 resumed a conversation")
	}
	if i := slices.Index(calls[1].Args, "--resume"); i < 0 || calls[1].Args[i+1] != "sess_conversation" {
		t.Errorf("turn 2 did not resume the conversation: %v", calls[1].Args)
	}
	if p := cv.promptOf(2); !strings.Contains(p, "--- message 1 ---") || !strings.Contains(p, "postgres, please") {
		t.Errorf("turn 2's prompt is %q", p)
	}
	report := run.Report()
	if report.Session == nil || report.Session.Turns != 2 || report.Session.EndReason != runv1.SessionEndDone {
		t.Fatalf("the report's session is %+v", report.Session)
	}
	if report.Reason != string(runv1.SessionEndDone) {
		t.Errorf("the report's reason is %q", report.Reason)
	}
	if report.Usage == nil || report.Usage.TotalCostUSD != "0.5" || report.Usage.InputTokens != 2000 {
		t.Errorf("the report's usage is %+v, want both turns'", report.Usage)
	}
	if got := len(h.cp.Reports(h.prepared.RunID)); got != 1 {
		t.Errorf("%d completions, want one for the whole session", got)
	}
}

// Nobody answers: the session ends after its idle timeout, a success.
func TestASessionNobodyAnswersEndsWhenIdle(t *testing.T) {
	h := newHarness(t, sessionRun(1, 3600, 10))
	cv := &conversation{h: h, answers: []turnAnswer{{text: "Anything else?"}}}
	h.commander.handle = cv.handle

	run, code := runSession(t, h)()
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if s := run.Report().Session; s == nil || s.EndReason != runv1.SessionEndIdle || s.Turns != 1 {
		t.Fatalf("session %+v, want idle after one turn", s)
	}
	if len(claudeRuns(h)) != 1 {
		t.Errorf("claude ran %d times", len(claudeRuns(h)))
	}
}

// A close ends the session without another turn.
func TestAClosedSessionTakesNoMoreTurns(t *testing.T) {
	h := newHarness(t, sessionRun(600, 3600, 10))
	h.commander.handle = (&conversation{h: h}).handle
	wait := runSession(t, h)
	if _, ok := h.cp.WaitForTurn(h.prepared.RunID, 1, 30*time.Second); !ok {
		t.Fatal("turn 1 was never reported")
	}
	h.cp.CloseSession(h.prepared.RunID)
	run, code := wait()
	if code != 0 || run.Report().Session.EndReason != runv1.SessionEndClosed {
		t.Fatalf("exit %d, session %+v", code, run.Report().Session)
	}
	if len(claudeRuns(h)) != 1 {
		t.Errorf("a closed session ran claude %d times", len(claudeRuns(h)))
	}
}

// A session that has used its turns ends after the last.
func TestASessionEndsAfterItsLastTurn(t *testing.T) {
	h := newHarness(t, sessionRun(600, 3600, 2))
	h.commander.handle = (&conversation{h: h}).handle
	wait := runSession(t, h)
	if _, ok := h.cp.WaitForTurn(h.prepared.RunID, 1, 30*time.Second); !ok {
		t.Fatal("turn 1 was never reported")
	}
	h.cp.PushMessage(h.prepared.RunID, "and one more")
	run, code := wait()
	if code != 0 || run.Report().Session.EndReason != runv1.SessionEndTurns || run.Report().Session.Turns != 2 {
		t.Fatalf("exit %d, session %+v", code, run.Report().Session)
	}
}

// A turn that fails does not end the session, and the run's code is its last
// turn's: a good answer after a failed one is a success.
func TestAFailedTurnDoesNotEndTheSessionAndTheLastTurnDecides(t *testing.T) {
	h := newHarness(t, sessionRun(600, 3600, 10))
	h.commander.handle = (&conversation{h: h, answers: []turnAnswer{
		{text: "first"},
		{text: "crashed", exit: 1},
		{text: "recovered", turnJSON: `{"state":"done"}`},
	}}).handle
	wait := runSession(t, h)
	if _, ok := h.cp.WaitForTurn(h.prepared.RunID, 1, 30*time.Second); !ok {
		t.Fatal("turn 1 was never reported")
	}
	h.cp.PushMessage(h.prepared.RunID, "try something")
	second, ok := h.cp.WaitForTurn(h.prepared.RunID, 2, 30*time.Second)
	if !ok || second.ExitCode != runv1.ExitAgentError {
		t.Fatalf("turn 2 reported %+v (%v), want exit %d", second, ok, runv1.ExitAgentError)
	}
	h.cp.PushMessage(h.prepared.RunID, "try again")
	run, code := wait()
	if code != 0 || run.Report().Session.EndReason != runv1.SessionEndDone || run.Report().Session.Turns != 3 {
		t.Fatalf("exit %d, session %+v", code, run.Report().Session)
	}
}

// A conversation the CLI gave no id cannot be resumed: the session ends after
// its first turn rather than answering the person in a different conversation.
func TestAConversationWithoutAnIDIsNotResumed(t *testing.T) {
	h := newHarness(t, sessionRun(600, 3600, 10))
	h.commander.handle = (&conversation{h: h, answers: []turnAnswer{{text: "hi", noID: true}}}).handle
	run, code := runSession(t, h)()
	if code != 0 || run.Report().Session.EndReason != runv1.SessionEndLost {
		t.Fatalf("exit %d, session %+v", code, run.Report().Session)
	}
}

// A one-shot run is the pipeline it always was: no wait, no turn report, no
// session in its report.
func TestARunWithoutASessionNeitherWaitsNorReportsTurns(t *testing.T) {
	req := sessionRun(600, 3600, 10)
	req.Session = nil
	h := newHarness(t, req)
	h.commander.handle = agentScript(h, "done", "")
	run, code := h.executeRun()
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if run.Report().Session != nil || len(h.cp.TurnDeliveries(h.prepared.RunID)) != 0 ||
		h.cp.MessagePolls(h.prepared.RunID) != 0 {
		t.Fatal("a one-shot run behaved like a session")
	}
}
