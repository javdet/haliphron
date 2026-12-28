package image_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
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
//
// Its cost is the conversation's so far, every earlier turn's included, while
// tokens and turns are the launch's own: what claude-code 2.1.332 prints when
// it resumes.
type conversation struct {
	h       *harness
	mu      sync.Mutex
	turn    int
	answers []turnAnswer
	prompts []string
	total   float64
}

type turnAnswer struct {
	text     string
	turnJSON string
	exit     int32
	noID     bool
	// cost is what this turn alone spends; 0.25 when nil.
	cost *float64
	// killed is a CLI stopped before it printed a result. What it spent is in
	// the conversation all the same.
	killed bool
	// stopped is one stopped by SIGTERM: no result, and the total is in the
	// transcript.
	stopped bool
	// apiError is an is_error result: no tokens, and the total as it stood.
	apiError bool
	// recount starts the CLI's total over before this turn.
	recount bool
	// noTotal prints a total of zero and leaves the CLI's own as it was.
	noTotal bool
}

func usd(v float64) *float64 { return &v }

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
	if a.recount {
		cv.total = 0
	}
	switch {
	case a.apiError, a.noTotal:
	case a.cost != nil:
		cv.total += *a.cost
	default:
		cv.total += 0.25
	}
	total := cv.total
	cv.mu.Unlock()

	if a.turnJSON != "" {
		if err := os.WriteFile(cv.h.layout.Turn, []byte(a.turnJSON), 0o600); err != nil {
			cv.h.t.Errorf("writing turn.json: %v", err)
		}
	}
	if a.stopped {
		claudeTranscript(cv.h.t, c, fmt.Sprintf(`{"type":"cost-state","totalCostUSD":%g}`, total))
	}
	if a.killed || a.stopped {
		return entrypoint.CommandResult{ExitCode: a.exit}, nil
	}
	tokens := map[string]any{"input_tokens": 1000, "output_tokens": 100}
	if a.apiError {
		tokens = map[string]any{"input_tokens": 0, "output_tokens": 0}
	}
	if a.noTotal {
		total = 0
	}
	body := map[string]any{"result": a.text, "is_error": a.apiError, "num_turns": 3,
		"total_cost_usd": total, "usage": tokens}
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

// converseTo runs a session to its end, sending one message after every turn
// but the last, and returns the turns and the completion report.
func converseTo(t *testing.T, h *harness, turns int32) ([]runv1.TurnReport, *runv1.CompletionReport) {
	t.Helper()
	wait := runSession(t, h)
	for n := int32(1); n < turns; n++ {
		if _, ok := h.cp.WaitForTurn(h.prepared.RunID, n, 30*time.Second); !ok {
			t.Fatalf("turn %d was never reported", n)
		}
		h.cp.PushMessage(h.prepared.RunID, "go on")
	}
	run, _ := wait()
	reported := h.cp.Turns(h.prepared.RunID)
	if len(reported) != int(turns) {
		t.Fatalf("%d turns reported, want %d", len(reported), turns)
	}
	return reported, run.Report()
}

// sameMoney compares amounts rather than spellings: "1" and "1.000000".
func sameMoney(t *testing.T, got runv1.MoneyUSD, want string) bool {
	t.Helper()
	w, _ := new(big.Rat).SetString(want)
	if got == "" {
		return w.Sign() == 0
	}
	g, ok := new(big.Rat).SetString(string(got))
	return ok && g.Cmp(w) == 0
}

// claude-code's cost is the conversation's so far. A turn is charged for what
// it added, and the run for what the conversation came to.
func TestASessionIsChargedForWhatEachTurnAddedAndNotForTheRunningTotal(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answers []turnAnswer
		turns   []string
		total   string
	}{
		{"three turns of a dollar",
			[]turnAnswer{{cost: usd(1)}, {cost: usd(1)}, {cost: usd(1)}},
			[]string{"1", "1", "1"}, "3"},
		{"cents add up exactly",
			[]turnAnswer{{cost: usd(0.4354)}, {cost: usd(0.1)}, {cost: usd(0.2)}},
			[]string{"0.4354", "0.1", "0.2"}, "0.7354"},
		{"a turn the API refused costs nothing",
			[]turnAnswer{{cost: usd(1)}, {apiError: true, exit: 1}, {cost: usd(1)}},
			[]string{"1", "0", "1"}, "2"},
		{"what a killed turn spent is in the next turn's",
			[]turnAnswer{{cost: usd(1)}, {cost: usd(0.5), killed: true, exit: 143}, {cost: usd(1)}},
			[]string{"1", "0", "1.5"}, "2.5"},
		{"what a stopped turn spent is its own",
			[]turnAnswer{{cost: usd(1)}, {cost: usd(0.5), stopped: true, exit: 143}, {cost: usd(1)}},
			[]string{"1", "0.5", "1"}, "2.5"},
		{"a total that starts over is taken as it is",
			[]turnAnswer{{cost: usd(1)}, {cost: usd(0.5), recount: true}, {cost: usd(0.25)}},
			[]string{"1", "0.5", "0.25"}, "1.75"},
		{"a turn with no total does not make the next one pay again",
			[]turnAnswer{{cost: usd(1)}, {noTotal: true}, {cost: usd(1)}},
			[]string{"1", "0", "1"}, "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, sessionRun(600, 3600, 3))
			h.commander.handle = (&conversation{h: h, answers: tc.answers}).handle
			turns, report := converseTo(t, h, 3)

			var tokens int64
			for i, turn := range turns {
				if turn.Usage == nil {
					t.Fatalf("turn %d has no usage", i+1)
				}
				if !sameMoney(t, turn.Usage.TotalCostUSD, tc.turns[i]) {
					t.Errorf("turn %d cost %q, want %s", i+1, turn.Usage.TotalCostUSD, tc.turns[i])
				}
				tokens += turn.Usage.InputTokens
			}
			if !sameMoney(t, report.Usage.TotalCostUSD, tc.total) {
				t.Errorf("the run cost %q, want %s", report.Usage.TotalCostUSD, tc.total)
			}
			// claude-code's tokens are the launch's own and are only added up.
			if report.Usage.InputTokens != tokens {
				t.Errorf("the run has %d input tokens, its turns %d", report.Usage.InputTokens, tokens)
			}
		})
	}
}

// codex counts tokens from the start of the conversation, as claude-code does
// its cost.
func TestACodexSessionCountsEachTurnsTokensOnce(t *testing.T) {
	t.Parallel()
	req := sessionRun(600, 3600, 3)
	req.Agent = runv1.AgentCodex
	h := newHarness(t, req)
	var launches int64
	h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "codex" && len(c.Args) > 0 && c.Args[0] == "exec" {
			launches++
			fmt.Fprint(c.Stdout, codexEvents(fmt.Sprintf("answer %d", launches), launches))
		}
		return entrypoint.CommandResult{}, nil
	}
	turns, report := converseTo(t, h, 3)
	for i, turn := range turns {
		if u := turn.Usage; u.InputTokens != 900 || u.OutputTokens != 100 || u.CacheReadTokens != 40 {
			t.Errorf("turn %d has usage %+v, want its own 900, 100 and 40", i+1, u)
		}
		if want := fmt.Sprintf("answer %d", i+1); turn.Reply.Text != want {
			t.Errorf("turn %d answered %q, want %q", i+1, turn.Reply.Text, want)
		}
	}
	if u := report.Usage; u.InputTokens != 2700 || u.OutputTokens != 300 || u.CacheReadTokens != 120 || u.NumTurns != 3 {
		t.Errorf("the run has usage %+v, want 2700, 300, 120 and 3 turns", u)
	}
	resumed := 0
	for _, c := range h.commander.invocations("codex") {
		if containsPair(c.Args, "resume", codexThread) {
			resumed++
		}
	}
	if launches != 3 || resumed != 2 {
		t.Errorf("%d launches, %d of them resuming the thread; want 3 and 2", launches, resumed)
	}
}

// opencode reports each step's own amounts, in a resumed session as well.
func TestAnOpenCodeSessionAddsItsTurnsUp(t *testing.T) {
	t.Parallel()
	req := sessionRun(600, 3600, 2)
	req.Agent = runv1.AgentOpenCode
	h := openCodeHarness(t, req)
	h.commander.handle = openCodeScript(h)
	turns, report := converseTo(t, h, 2)
	for i, turn := range turns {
		if !sameMoney(t, turn.Usage.TotalCostUSD, "0.375") || turn.Usage.InputTokens != 3000 {
			t.Errorf("turn %d has usage %+v", i+1, turn.Usage)
		}
	}
	if !sameMoney(t, report.Usage.TotalCostUSD, "0.75") || report.Usage.InputTokens != 6000 {
		t.Errorf("the run has usage %+v, want both turns'", report.Usage)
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
