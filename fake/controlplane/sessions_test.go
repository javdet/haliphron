package controlplane_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/fake/controlplane"
)

// A session's two callback routes (agent runtime contract §14a), as the image
// meets them: the long poll that must return the moment there is something to
// say, close: true once the session is asked to end, and a turn report taken
// once per (attempt, turn) and refused where the controller refuses it.

var session = &runv1.SessionSpec{IdleTimeoutSeconds: 600, MaxLifetimeSeconds: 3600, MaxTurns: 5}

func prepareSession(t *testing.T, cp *controlplane.ControlPlane) *controlplane.Prepared {
	t.Helper()
	return cp.Prepare(controlplane.RunRequest{Prompt: "hello", Session: session})
}

// poll is one GET /messages. wait < 0 leaves the parameter out.
func poll(t *testing.T, p *controlplane.Prepared, token string, runID runv1.ULID, after int64, wait int) (*http.Response, []byte) {
	t.Helper()
	q := url.Values{runv1.QueryRunID: {string(runID)}, runv1.QueryAfter: {strconv.FormatInt(after, 10)}}
	if wait >= 0 {
		q.Set(runv1.QueryWait, strconv.Itoa(wait))
	}
	req, err := http.NewRequest(http.MethodGet, p.CallbackURL+runv1.CallbackPathMessages+"?"+q.Encode(), nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return do(t, req)
}

func mustPoll(t *testing.T, p *controlplane.Prepared, after int64, wait int) runv1.MessagesResponse {
	t.Helper()
	resp, body := poll(t, p, p.CallbackToken, p.RunID, after, wait)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("poll: %d %s", resp.StatusCode, body)
	}
	var out runv1.MessagesResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return out
}

func postTurn(t *testing.T, p *controlplane.Prepared, token string, report runv1.TurnReport) (*http.Response, []byte) {
	t.Helper()
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, p.CallbackURL+runv1.CallbackPathTurns, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return do(t, req)
}

// pollAsync starts a poll in the background. It does not touch t: a failure
// is reported by the waiting test, on its own goroutine.
func pollAsync(p *controlplane.Prepared, after int64, wait int) <-chan polled {
	out := make(chan polled, 1)
	go func() {
		start := time.Now()
		q := url.Values{
			runv1.QueryRunID: {string(p.RunID)}, runv1.QueryAfter: {strconv.FormatInt(after, 10)},
			runv1.QueryWait: {strconv.Itoa(wait)},
		}
		req, err := http.NewRequest(http.MethodGet, p.CallbackURL+runv1.CallbackPathMessages+"?"+q.Encode(), nil)
		if err != nil {
			out <- polled{err: err}
			return
		}
		req.Header.Set("Authorization", "Bearer "+p.CallbackToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			out <- polled{err: err}
			return
		}
		defer resp.Body.Close()
		var body runv1.MessagesResponse
		if resp.StatusCode != http.StatusOK {
			out <- polled{err: fmt.Errorf("status %d", resp.StatusCode)}
			return
		}
		err = json.NewDecoder(resp.Body).Decode(&body)
		out <- polled{resp: body, elapsed: time.Since(start), err: err}
	}()
	return out
}

type polled struct {
	resp    runv1.MessagesResponse
	elapsed time.Duration
	err     error
}

func turnOf(p *controlplane.Prepared, n int32, consumed int64) runv1.TurnReport {
	return runv1.TurnReport{
		RunID: p.RunID, Attempt: p.Attempt, Turn: n, ConsumedSeq: consumed,
		Reply:      runv1.TurnReply{Text: fmt.Sprintf("answer %d", n), State: runv1.TurnNeedsInput},
		FinishedAt: time.Now(),
	}
}

func TestASessionRunIsToldSoInItsEnvironment(t *testing.T) {
	t.Parallel()
	cp := newPlane(t)
	p := prepareSession(t, cp)
	for name, want := range map[string]string{
		runv1.EnvSessionIdleSeconds: "600", runv1.EnvSessionMaxSeconds: "3600", runv1.EnvSessionMaxTurns: "5",
	} {
		if p.Env[name] != want {
			t.Errorf("%s = %q, want %q", name, p.Env[name], want)
		}
	}
	oneShot := cp.Prepare(controlplane.RunRequest{Prompt: "hello"})
	for name := range oneShot.Env {
		if strings.HasPrefix(name, "HALIPHRON_SESSION_") {
			t.Errorf("a one-shot run has %s", name)
		}
	}
}

func TestTheMessagesPollReturnsAsSoonAsAMessageArrives(t *testing.T) {
	t.Parallel()
	cp := newPlane(t)
	p := prepareSession(t, cp)

	done := pollAsync(p, 0, runv1.MaxMessagesWaitSeconds)

	// Let the poll start waiting, then push.
	deadline := time.Now().Add(5 * time.Second)
	for cp.MessagePolls(p.RunID) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if seq := cp.PushMessage(p.RunID, "and the tests too"); seq != 1 {
		t.Fatalf("the first message got seq %d", seq)
	}
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("the poll: %v", r.err)
		}
		if len(r.resp.Messages) != 1 || r.resp.Messages[0].Seq != 1 ||
			r.resp.Messages[0].Text != "and the tests too" || r.resp.Close {
			t.Fatalf("the poll answered %+v", r.resp)
		}
		if r.elapsed > 5*time.Second {
			t.Fatalf("the poll took %s", r.elapsed)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the poll did not return early on a message")
	}

	// Messages already held are answered at once; above after only.
	if seq := cp.PushMessage(p.RunID, "second"); seq != 2 {
		t.Fatalf("the second message got seq %d", seq)
	}
	start := time.Now()
	resp := mustPoll(t, p, 1, runv1.MaxMessagesWaitSeconds)
	if len(resp.Messages) != 1 || resp.Messages[0].Seq != 2 || time.Since(start) > 5*time.Second {
		t.Fatalf("after 1: %+v in %s", resp, time.Since(start))
	}
}

func TestTheMessagesPollAnswersCloseOnceTheSessionIsAskedToEnd(t *testing.T) {
	t.Parallel()
	cp := newPlane(t)
	p := prepareSession(t, cp)

	done := pollAsync(p, 0, runv1.MaxMessagesWaitSeconds)
	deadline := time.Now().Add(5 * time.Second)
	for cp.MessagePolls(p.RunID) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cp.CloseSession(p.RunID)
	select {
	case r := <-done:
		if r.err != nil || !r.resp.Close || len(r.resp.Messages) != 0 {
			t.Fatalf("the waiting poll answered %+v, %v", r.resp, r.err)
		}
		if r.elapsed > 5*time.Second {
			t.Fatalf("the poll took %s", r.elapsed)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the poll did not return early on a close")
	}
	// And every poll after, at once, with whatever messages there are.
	cp.PushMessage(p.RunID, "too late")
	if resp := mustPoll(t, p, 0, runv1.MaxMessagesWaitSeconds); !resp.Close || len(resp.Messages) != 1 {
		t.Fatalf("a later poll answered %+v", resp)
	}
}

func TestTheMessagesPollAnswersSixteenAtMostAndAnEmptyListAfterItsWait(t *testing.T) {
	t.Parallel()
	cp := newPlane(t)
	p := prepareSession(t, cp)
	for i := 1; i <= 20; i++ {
		cp.PushMessage(p.RunID, fmt.Sprintf("message %d", i))
	}
	first := mustPoll(t, p, 0, 0)
	if len(first.Messages) != runv1.MaxMessagesPerFetch || first.Messages[15].Seq != 16 {
		t.Fatalf("the first page: %d messages", len(first.Messages))
	}
	if rest := mustPoll(t, p, 16, 0); len(rest.Messages) != 4 || rest.Messages[0].Seq != 17 {
		t.Fatalf("the rest: %+v", rest.Messages)
	}

	start := time.Now()
	resp, body := poll(t, p, p.CallbackToken, p.RunID, 20, 1)
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"messages":[]`)) {
		t.Fatalf("an empty poll: %d %s", resp.StatusCode, body)
	}
	if waited := time.Since(start); waited < 900*time.Millisecond {
		t.Fatalf("the poll gave up after %s of its 1s", waited)
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control %q", resp.Header.Get("Cache-Control"))
	}
}

func TestTheMessagesPollIsAuthenticatedAndRefusedWithoutASession(t *testing.T) {
	t.Parallel()
	cp := newPlane(t)
	p := prepareSession(t, cp)
	other := prepareSession(t, cp)
	oneShot := cp.Prepare(controlplane.RunRequest{Prompt: "hello"})

	for _, tc := range []struct {
		name  string
		token string
		run   runv1.ULID
		after int64
		want  int
	}{
		{"no token", "", p.RunID, 0, http.StatusUnauthorized},
		{"a token nobody minted", "deadbeef", p.RunID, 0, http.StatusUnauthorized},
		{"another run's token", other.CallbackToken, p.RunID, 0, http.StatusUnauthorized},
		{"a negative after", p.CallbackToken, p.RunID, -1, http.StatusBadRequest},
		{"a run without a session", oneShot.CallbackToken, oneShot.RunID, 0, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := poll(t, p, tc.token, tc.run, tc.after, 0)
			if resp.StatusCode != tc.want {
				t.Fatalf("got %d, want %d (%s)", resp.StatusCode, tc.want, body)
			}
		})
	}
}

func TestAFailedPollIsInjectedAfterAuthenticationAndThenClears(t *testing.T) {
	t.Parallel()
	cp := newPlane(t)
	p := prepareSession(t, cp)
	cp.PushMessage(p.RunID, "hello")
	cp.FailMessages(http.StatusServiceUnavailable, 1)
	if resp, _ := poll(t, p, p.CallbackToken, p.RunID, 0, 0); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("the injected poll got %d", resp.StatusCode)
	}
	if resp := mustPoll(t, p, 0, 0); len(resp.Messages) != 1 {
		t.Fatalf("after the fault: %+v", resp)
	}
	if n := cp.MessagePolls(p.RunID); n != 2 {
		t.Fatalf("%d polls counted", n)
	}
}

func TestATurnIsTakenOnceAndARepeatIsADuplicate(t *testing.T) {
	t.Parallel()
	cp := newPlane(t)
	p := prepareSession(t, cp)

	resp, body := postTurn(t, p, p.CallbackToken, turnOf(p, 1, 0))
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"duplicate":false`)) {
		t.Fatalf("turn 1: %d %s", resp.StatusCode, body)
	}
	repeat := turnOf(p, 1, 0)
	repeat.Reply.Text = "a different answer"
	resp, body = postTurn(t, p, p.CallbackToken, repeat)
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"duplicate":true`)) {
		t.Fatalf("the repeat: %d %s", resp.StatusCode, body)
	}
	cp.PushMessage(p.RunID, "more")
	if resp, body := postTurn(t, p, p.CallbackToken, turnOf(p, 2, 1)); resp.StatusCode != http.StatusOK {
		t.Fatalf("turn 2: %d %s", resp.StatusCode, body)
	}

	turns := cp.Turns(p.RunID)
	if len(turns) != 2 || turns[0].Reply.Text != "answer 1" || turns[1].ConsumedSeq != 1 {
		t.Fatalf("the turns: %+v", turns)
	}
	deliveries := cp.TurnDeliveries(p.RunID)
	if len(deliveries) != 3 || !deliveries[1].Duplicate || deliveries[0].Duplicate {
		t.Fatalf("the deliveries: %+v", deliveries)
	}
	if got, ok := cp.WaitForTurn(p.RunID, 2, time.Second); !ok || got.Turn != 2 {
		t.Fatalf("WaitForTurn: %+v %t", got, ok)
	}
	if _, ok := cp.WaitForTurn(p.RunID, 3, 50*time.Millisecond); ok {
		t.Fatal("WaitForTurn found a turn never posted")
	}
	for _, line := range cp.Log() {
		if strings.Contains(line, "answer 1") || strings.Contains(line, "more") {
			t.Fatalf("a reply or a message reached the log: %q", line)
		}
	}
}

func TestATurnIsRefusedWhereTheControllerRefusesIt(t *testing.T) {
	t.Parallel()
	cp := newPlane(t)
	p := prepareSession(t, cp)
	other := prepareSession(t, cp)
	oneShot := cp.Prepare(controlplane.RunRequest{Prompt: "hello"})

	invalid := turnOf(p, 1, 0)
	invalid.Reply.State = "thinking"
	tooLong := turnOf(p, 2, 0)
	tooLong.Reply.Text = strings.Repeat("x", runv1.MaxReplyBytes+1)
	laterAttempt := turnOf(p, 1, 0)
	laterAttempt.Attempt = 2
	oneShotTurn := turnOf(oneShot, 1, 0)
	oneShotTurn.Attempt = 1

	for _, tc := range []struct {
		name   string
		token  string
		report runv1.TurnReport
		want   int
	}{
		{"no token", "", turnOf(p, 1, 0), http.StatusUnauthorized},
		{"a token nobody minted", "deadbeef", turnOf(p, 1, 0), http.StatusUnauthorized},
		{"another run's token", other.CallbackToken, turnOf(p, 1, 0), http.StatusConflict},
		{"an unknown reply state", p.CallbackToken, invalid, http.StatusBadRequest},
		{"a reply over 64 KiB", p.CallbackToken, tooLong, http.StatusBadRequest},
		{"another attempt", p.CallbackToken, laterAttempt, http.StatusConflict},
		{"a run without a session", oneShot.CallbackToken, oneShotTurn, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := postTurn(t, p, tc.token, tc.report)
			if resp.StatusCode != tc.want {
				t.Fatalf("got %d, want %d (%s)", resp.StatusCode, tc.want, body)
			}
		})
	}
	if turns := cp.Turns(p.RunID); len(turns) != 0 {
		t.Fatalf("a refused turn was taken: %+v", turns)
	}

	// An injected failure, after authentication: the pod retries, and the
	// retry is taken.
	cp.FailTurns(http.StatusServiceUnavailable, 1)
	if resp, _ := postTurn(t, p, p.CallbackToken, turnOf(p, 1, 0)); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("the injected post got %d", resp.StatusCode)
	}
	if resp, _ := postTurn(t, p, p.CallbackToken, turnOf(p, 1, 0)); resp.StatusCode != http.StatusOK {
		t.Fatalf("the retry got %d", resp.StatusCode)
	}
	if turns := cp.Turns(p.RunID); len(turns) != 1 {
		t.Fatalf("%d turns after the retry", len(turns))
	}
}

func TestAPushedMessageTheBackendWouldRefusePanics(t *testing.T) {
	t.Parallel()
	cp := newPlane(t)
	p := prepareSession(t, cp)
	oneShot := cp.Prepare(controlplane.RunRequest{Prompt: "hello"})
	for name, push := range map[string]func(){
		"a blank message":         func() { cp.PushMessage(p.RunID, " ") },
		"a message over 64 KiB":   func() { cp.PushMessage(p.RunID, strings.Repeat("x", runv1.MaxMessageBytes+1)) },
		"a run without a session": func() { cp.PushMessage(oneShot.RunID, "hello") },
		"a run never prepared":    func() { cp.CloseSession("01J00000000000000000000000") },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("no panic")
				}
			}()
			push()
		})
	}
}
