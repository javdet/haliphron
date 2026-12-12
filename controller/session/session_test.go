package session

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"

	"github.com/automagicops/haliphron/controller/spool"
)

const testRun = runv1.ULID("01J8X4K2ZQ7YB3M9F0R5W6T8CD")

// backendMessages stands in for GET /leases/{runID}/messages: the messages
// above after, at most MaxMessagesPerFetch, and a chosen failure.
type backendMessages struct {
	mu    sync.Mutex
	held  []runv1.SessionMessage
	calls []int64
	fail  error
	// failAfter fails every call after this many; zero never.
	failAfter int
}

func (b *backendMessages) LeaseMessages(_ context.Context, _ runv1.ULID, _ int64, after int64) (*clusterv1.LeaseMessagesResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, after)
	if b.fail != nil && len(b.calls) > b.failAfter {
		return nil, b.fail
	}
	out := []runv1.SessionMessage{}
	for _, m := range b.held {
		if m.Seq > after && len(out) < runv1.MaxMessagesPerFetch {
			out = append(out, m)
		}
	}
	return &clusterv1.LeaseMessagesResponse{RunID: testRun, Messages: out}, nil
}

func messages(n int) []runv1.SessionMessage {
	out := make([]runv1.SessionMessage, n)
	for i := range out {
		out[i] = runv1.SessionMessage{Seq: int64(i + 1), Text: "message", CreatedAt: time.Now()}
	}
	return out
}

func openSpool(t *testing.T) *spool.Spool {
	t.Helper()
	s, err := spool.Open(spool.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAFetchPagesUntilItHoldsWhatTheCommandNamed(t *testing.T) {
	api := &backendMessages{held: messages(20)}
	sp := openSpool(t)
	f := &Fetcher{API: api, Spool: sp}

	got, err := f.Fetch(context.Background(), testRun, 1, 20)
	if err != nil || got != 20 {
		t.Fatalf("fetched to %d, %v; want 20", got, err)
	}
	if len(api.calls) != 2 || api.calls[0] != 0 || api.calls[1] != 16 {
		t.Fatalf("calls with after = %v; want [0 16]", api.calls)
	}
	onDisk, _ := sp.Messages(testRun, 0, 0)
	if len(onDisk) != 20 {
		t.Fatalf("%d messages on the volume", len(onDisk))
	}
}

func TestAFetchAsksOnlyForWhatTheVolumeDoesNotHoldYet(t *testing.T) {
	api := &backendMessages{held: messages(3)}
	sp := openSpool(t)
	for _, m := range messages(2) {
		if err := sp.WriteMessage(testRun, m); err != nil {
			t.Fatal(err)
		}
	}
	f := &Fetcher{API: api, Spool: sp}
	got, err := f.Fetch(context.Background(), testRun, 1, 3)
	if err != nil || got != 3 || len(api.calls) != 1 || api.calls[0] != 2 {
		t.Fatalf("got %d, %v, calls %v", got, err, api.calls)
	}
	// A volume that holds what the command names makes no request at all.
	if got, err := f.Fetch(context.Background(), testRun, 1, 3); err != nil || got != 3 || len(api.calls) != 1 {
		t.Fatalf("a held seq was fetched again: %d, %v, calls %v", got, err, api.calls)
	}
}

func TestAVolumeThatLostItsMessagesFetchesThemAgain(t *testing.T) {
	// The run's record says 2 were fetched; the volume, an emptyDir across a
	// restart, holds none. The pod reads the volume, so the volume decides.
	api := &backendMessages{held: messages(2)}
	f := &Fetcher{API: api, Spool: openSpool(t)}
	got, err := f.Fetch(context.Background(), testRun, 1, 2)
	if err != nil || got != 2 || api.calls[0] != 0 {
		t.Fatalf("got %d, %v, calls %v", got, err, api.calls)
	}
}

func TestAFetchThatFailsHalfWayReportsWhatItWrote(t *testing.T) {
	stale := &clusterv1.Problem{Code: clusterv1.CodeEpochMismatch, Action: clusterv1.ActionAbandon}
	api := &backendMessages{held: messages(20), fail: stale, failAfter: 1}
	f := &Fetcher{API: api, Spool: openSpool(t)}
	got, err := f.Fetch(context.Background(), testRun, 1, 20)
	if got != 16 {
		t.Fatalf("held %d after a failure on the second page; want 16", got)
	}
	var p *clusterv1.Problem
	if !errors.As(err, &p) || p.Action != clusterv1.ActionAbandon {
		t.Fatalf("the backend's verdict was lost: %v", err)
	}
}

func TestAFetchStopsWhenTheBackendHasNothingMore(t *testing.T) {
	// The command named 5, the backend holds 2: a message can be answered and
	// still be named, and the loop must not spin on an empty page.
	api := &backendMessages{held: messages(2)}
	f := &Fetcher{API: api, Spool: openSpool(t)}
	got, err := f.Fetch(context.Background(), testRun, 1, 5)
	if err != nil || got != 2 || len(api.calls) != 1 {
		t.Fatalf("got %d, %v, calls %v", got, err, api.calls)
	}
}

func TestAPollAnswersAtOnceWhenThereIsSomethingToSay(t *testing.T) {
	start := time.Now()
	resp, err := Poll(context.Background(), 10*time.Second, time.Hour,
		func(context.Context) ([]runv1.SessionMessage, bool, bool, error) {
			return messages(1), false, false, nil
		})
	if err != nil || len(resp.Messages) != 1 || time.Since(start) > time.Second {
		t.Fatalf("got %+v, %v after %s", resp, err, time.Since(start))
	}
}

func TestAPollReturnsEarlyWhenAMessageArrives(t *testing.T) {
	var mu sync.Mutex
	var arrived []runv1.SessionMessage
	go func() {
		time.Sleep(200 * time.Millisecond)
		mu.Lock()
		arrived = messages(1)
		mu.Unlock()
	}()
	start := time.Now()
	resp, err := Poll(context.Background(), 10*time.Second, 20*time.Millisecond,
		func(context.Context) ([]runv1.SessionMessage, bool, bool, error) {
			mu.Lock()
			defer mu.Unlock()
			return arrived, false, false, nil
		})
	if err != nil || len(resp.Messages) != 1 {
		t.Fatalf("got %+v, %v", resp, err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("the poll waited %s for a message that arrived after 200ms", took)
	}
}

func TestAPollWithNothingToSayAnswersAnEmptyListAfterTheWait(t *testing.T) {
	start := time.Now()
	resp, err := Poll(context.Background(), 100*time.Millisecond, 10*time.Millisecond,
		func(context.Context) ([]runv1.SessionMessage, bool, bool, error) { return nil, false, false, nil })
	if err != nil || resp.Messages == nil || len(resp.Messages) != 0 || resp.Close {
		t.Fatalf("got %+v, %v", resp, err)
	}
	if took := time.Since(start); took < 100*time.Millisecond {
		t.Fatalf("answered after %s, before the wait", took)
	}
}

func TestAPollAnswersCloseOnceTheSessionIsAskedToClose(t *testing.T) {
	resp, err := Poll(context.Background(), 10*time.Second, time.Hour,
		func(context.Context) ([]runv1.SessionMessage, bool, bool, error) { return nil, true, false, nil })
	if err != nil || !resp.Close {
		t.Fatalf("got %+v, %v", resp, err)
	}
}

func TestTheStateIsThePodsLastWordAndACloseWins(t *testing.T) {
	spec := &runv1.SessionSpec{IdleTimeoutSeconds: 60, MaxLifetimeSeconds: 300, MaxTurns: 3}
	turn := func(n int32, state runv1.TurnState) runv1.TurnReport {
		return runv1.TurnReport{Turn: n, Reply: runv1.TurnReply{State: state}}
	}
	cases := []struct {
		name string
		got  runv1.SessionState
		want runv1.SessionState
	}{
		{"nothing recorded is the first turn under way", Reported("", false), runv1.SessionWorking},
		{"a close wins over the pod", Reported(runv1.SessionAwaiting, true), runv1.SessionClosing},
		{"a turn that wants input awaits", AfterTurn(turn(1, runv1.TurnNeedsInput), spec, false), runv1.SessionAwaiting},
		{"a turn that is done closes", AfterTurn(turn(1, runv1.TurnDone), spec, false), runv1.SessionClosing},
		{"the last allowed turn closes", AfterTurn(turn(3, runv1.TurnNeedsInput), spec, false), runv1.SessionClosing},
		{"a turn under a close closes", AfterTurn(turn(1, runv1.TurnNeedsInput), spec, true), runv1.SessionClosing},
		{"messages handed over start a turn", AfterMessages(runv1.SessionAwaiting, false), runv1.SessionWorking},
		{"messages do not reopen a closing session", AfterMessages(runv1.SessionClosing, false), runv1.SessionClosing},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, tc.got, tc.want)
		}
	}
}

func TestBothControllersDeclareSessions(t *testing.T) {
	for name, list := range map[string][]clusterv1.Feature{
		"kubernetes": clusterv1.ControllerFeatures, "docker host": clusterv1.DockerHostFeatures,
	} {
		if !slices.Contains(list, clusterv1.FeatureSessions) {
			t.Errorf("the %s controller does not declare sessions: %v", name, list)
		}
	}
}
