package dockerhost

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
	fakebackend "github.com/automagicops/haliphron/fake/backend"

	"github.com/automagicops/haliphron/dockerhost/state"
)

// Sessions on a Docker host (docker-host.md §4, Cluster API §10a): carried out
// as on Kubernetes, against the row instead of the AgentRun. The test plays
// the person through sessionBackend and the agent through the callback.

// sessionBackend is the session half of the control plane in front of
// FakeBackend: it holds a person's messages, adds the messages and
// closeSession commands to every heartbeat, serves the epoch-fenced read and
// records the turns that come back.
type sessionBackend struct {
	mu       sync.Mutex
	messages map[runv1.ULID][]runv1.SessionMessage
	closing  map[runv1.ULID]bool
	stale    map[runv1.ULID]bool
	fetches  map[runv1.ULID]int
	turns    []clusterv1.TurnIngestRequest
	features []clusterv1.Feature
}

func newSessionBackend() *sessionBackend {
	return &sessionBackend{
		messages: map[runv1.ULID][]runv1.SessionMessage{},
		closing:  map[runv1.ULID]bool{},
		stale:    map[runv1.ULID]bool{},
		fetches:  map[runv1.ULID]int{},
	}
}

func (sb *sessionBackend) Send(id runv1.ULID, texts ...string) {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	for _, text := range texts {
		seq := int64(len(sb.messages[id]) + 1)
		sb.messages[id] = append(sb.messages[id], runv1.SessionMessage{Seq: seq, Text: text, CreatedAt: time.Now().UTC()})
	}
}

func (sb *sessionBackend) Close(id runv1.ULID) {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	sb.closing[id] = true
}

func (sb *sessionBackend) Stale(id runv1.ULID) {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	sb.stale[id] = true
}

func (sb *sessionBackend) Fetches(id runv1.ULID) int {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return sb.fetches[id]
}

func (sb *sessionBackend) Turns() []clusterv1.TurnIngestRequest {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return append([]clusterv1.TurnIngestRequest(nil), sb.turns...)
}

func (sb *sessionBackend) Features() []clusterv1.Feature {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return append([]clusterv1.Feature(nil), sb.features...)
}

func (sb *sessionBackend) wrap(backend *fakebackend.Backend, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, clusterv1.BasePath)
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/leases/") && strings.HasSuffix(path, "/messages"):
			sb.serveMessages(backend, w, r, runv1.ULID(strings.TrimSuffix(strings.TrimPrefix(path, "/leases/"), "/messages")))
		case r.Method == http.MethodPost && path == "/ingest/turns":
			sb.ingestTurn(w, r)
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/heartbeat"):
			sb.heartbeat(next, w, r)
		case r.Method == http.MethodPost && strings.HasPrefix(path, "/clusters/") && strings.HasSuffix(path, "/leases"):
			raw, _ := io.ReadAll(r.Body)
			var req clusterv1.LeaseRequest
			if json.Unmarshal(raw, &req) == nil {
				sb.mu.Lock()
				sb.features = req.Features
				sb.mu.Unlock()
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			next.ServeHTTP(w, r)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

func (sb *sessionBackend) serveMessages(backend *fakebackend.Backend, w http.ResponseWriter, r *http.Request, id runv1.ULID) {
	epoch, _ := strconv.ParseInt(r.URL.Query().Get(clusterv1.QueryEpoch), 10, 64)
	after, _ := strconv.ParseInt(r.URL.Query().Get(runv1.QueryAfter), 10, 64)
	st, ok := backend.RunState(id)
	sb.mu.Lock()
	defer sb.mu.Unlock()
	sb.fetches[id]++
	if !ok || sb.stale[id] || epoch != st.Epoch {
		writeProblem(w, http.StatusConflict, clusterv1.CodeEpochMismatch, clusterv1.ActionAbandon)
		return
	}
	out := []runv1.SessionMessage{}
	for _, m := range sb.messages[id] {
		if m.Seq > after && len(out) < runv1.MaxMessagesPerFetch {
			out = append(out, m)
		}
	}
	writeJSON(w, clusterv1.LeaseMessagesResponse{RunID: id, Messages: out})
}

func (sb *sessionBackend) ingestTurn(w http.ResponseWriter, r *http.Request) {
	var req clusterv1.TurnIngestRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Turn.Validate() != nil {
		writeProblem(w, http.StatusBadRequest, clusterv1.CodeInvalidRequest, clusterv1.ActionFatal)
		return
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	for _, t := range sb.turns {
		if t.RunID == req.RunID && t.Turn.Turn == req.Turn.Turn {
			writeJSON(w, clusterv1.TurnIngestResponse{RunID: req.RunID, Duplicate: true})
			return
		}
	}
	sb.turns = append(sb.turns, req)
	writeJSON(w, clusterv1.TurnIngestResponse{RunID: req.RunID})
}

func (sb *sessionBackend) heartbeat(next http.Handler, w http.ResponseWriter, r *http.Request) {
	rec := httptest.NewRecorder()
	next.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
		return
	}
	var resp clusterv1.HeartbeatResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sb.mu.Lock()
	for id, msgs := range sb.messages {
		var answered int64
		for _, t := range sb.turns {
			if t.RunID == id && t.Turn.ConsumedSeq > answered {
				answered = t.Turn.ConsumedSeq
			}
		}
		if seq := int64(len(msgs)); seq > answered {
			resp.Commands = append(resp.Commands, clusterv1.Command{Type: clusterv1.CommandMessages, RunID: id, Seq: seq})
		}
	}
	for id := range sb.closing {
		resp.Commands = append(resp.Commands, clusterv1.Command{Type: clusterv1.CommandCloseSession, RunID: id})
	}
	sb.mu.Unlock()
	writeJSON(w, resp)
}

func writeProblem(w http.ResponseWriter, status int, code clusterv1.ProblemCode, action clusterv1.Action) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(clusterv1.Problem{Title: string(code), Status: int32(status), Code: code, Action: action})
}

func writeJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(body)
}

func sessionSpec() runv1.RenderedRunSpec {
	s := spec()
	s.Session = &runv1.SessionSpec{IdleTimeoutSeconds: 900, MaxLifetimeSeconds: 7200, MaxTurns: 5}
	return s
}

// sessionWorld is a world whose control plane has a session half, behind an
// injectable failure.
func sessionWorld(t *testing.T) (*world, *sessionBackend, *failing) {
	t.Helper()
	w := newWorld(t)
	sb := newSessionBackend()
	f := &failing{}
	w.mutate = func(next http.Handler) http.Handler { return f.wrap(sb.wrap(w.Backend, next)) }
	return w, sb, f
}

func (h *harness) row(id runv1.ULID) (state.Run, bool) {
	row, err := h.Store.Get(h.t.Context(), id)
	return row, err == nil
}

func (h *harness) getMessages(id runv1.ULID, after int64, wait int, token string) (int, runv1.MessagesResponse) {
	q := url.Values{runv1.QueryRunID: {string(id)}, runv1.QueryAfter: {fmt.Sprint(after)}, runv1.QueryWait: {fmt.Sprint(wait)}}
	req, _ := http.NewRequest(http.MethodGet, h.Callback.URL+runv1.CallbackPathMessages+"?"+q.Encode(), nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, runv1.MessagesResponse{}
	}
	defer func() { _ = resp.Body.Close() }()
	var out runv1.MessagesResponse
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (h *harness) postTurn(report runv1.TurnReport, token string) int {
	h.t.Helper()
	raw, _ := json.Marshal(report)
	return h.post(runv1.CallbackPathTurns, token, raw, map[string]string{"Content-Type": "application/json"})
}

func hostTurn(id runv1.ULID, turn int32, consumed int64) runv1.TurnReport {
	return runv1.TurnReport{
		RunID: id, Attempt: 1, Turn: turn, ConsumedSeq: consumed,
		Reply:      runv1.TurnReply{Text: "here is what I found", State: runv1.TurnNeedsInput},
		FinishedAt: time.Now().UTC(),
	}
}

func TestAHostDeclaresSessionsAndStartsASessionsContainerWithItsSession(t *testing.T) {
	w, sb, _ := sessionWorld(t)
	h := start(t, w)
	id := w.Backend.Enqueue(sessionSpec())
	name := h.running(id, 1, 1)

	if !slices.Contains(sb.Features(), clusterv1.FeatureSessions) {
		t.Fatalf("the host declared %v, without sessions", sb.Features())
	}
	c, _ := w.Docker.Container(name)
	for _, kv := range []string{
		runv1.EnvSessionIdleSeconds + "=900",
		runv1.EnvSessionMaxSeconds + "=7200",
		runv1.EnvSessionMaxTurns + "=5",
	} {
		if !slices.Contains(c.spec.Env, kv) {
			t.Errorf("the container's environment lacks %s", kv)
		}
	}
}

func TestAHostFetchesMessagesOnceAndServesThemToTheContainer(t *testing.T) {
	w, sb, _ := sessionWorld(t)
	h := start(t, w)
	id := w.Backend.Enqueue(sessionSpec())
	h.running(id, 1, 1)
	token := h.token(id, 1, 1)

	sb.Send(id, "first", "second")
	eventually(t, "the messages fetched", func() bool {
		row, ok := h.row(id)
		return ok && row.Status.Session != nil && row.Status.Session.FetchedSeq == 2
	})
	// The backend repeats the command every heartbeat until a turn answers it.
	time.Sleep(2500 * time.Millisecond)
	if n := sb.Fetches(id); n != 1 {
		t.Fatalf("the messages were read %d times; want once", n)
	}

	code, resp := h.getMessages(id, 0, 0, token)
	if code != http.StatusOK || len(resp.Messages) != 2 || resp.Messages[0].Text != "first" || resp.Close {
		t.Fatalf("the container was handed %d %+v", code, resp)
	}
	if code, resp = h.getMessages(id, 2, 0, token); code != http.StatusOK || len(resp.Messages) != 0 {
		t.Fatalf("after 2 the container was handed %d %+v", code, resp)
	}
	row, _ := h.row(id)
	if row.Status.Session.State != runv1.SessionWorking {
		t.Fatalf("a container handed messages is %q, want working", row.Status.Session.State)
	}
}

func TestAHostsMessagesPollReturnsEarlyWhenAMessageArrives(t *testing.T) {
	w, sb, _ := sessionWorld(t)
	h := start(t, w)
	id := w.Backend.Enqueue(sessionSpec())
	h.running(id, 1, 1)
	token := h.token(id, 1, 1)

	type answer struct {
		code int
		resp runv1.MessagesResponse
		took time.Duration
	}
	done := make(chan answer, 1)
	begin := time.Now()
	go func() {
		code, resp := h.getMessages(id, 0, runv1.MaxMessagesWaitSeconds, token)
		done <- answer{code, resp, time.Since(begin)}
	}()
	time.Sleep(300 * time.Millisecond)
	sb.Send(id, "are you there?")

	select {
	case a := <-done:
		if a.code != http.StatusOK || len(a.resp.Messages) != 1 {
			t.Fatalf("the poll answered %d %+v", a.code, a.resp)
		}
		if a.took > 15*time.Second {
			t.Fatalf("the poll took %s", a.took)
		}
	case <-time.After(25 * time.Second):
		t.Fatal("the poll did not return when the message arrived")
	}
}

func TestAHostAnswersCloseOnceTheSessionIsAskedToClose(t *testing.T) {
	w, sb, _ := sessionWorld(t)
	h := start(t, w)
	id := w.Backend.Enqueue(sessionSpec())
	h.running(id, 1, 1)

	sb.Close(id)
	eventually(t, "the close recorded on the row", func() bool {
		row, ok := h.row(id)
		return ok && row.IsSessionCloseRequested()
	})
	begin := time.Now()
	code, resp := h.getMessages(id, 0, runv1.MaxMessagesWaitSeconds, h.token(id, 1, 1))
	if code != http.StatusOK || !resp.Close || time.Since(begin) > 5*time.Second {
		t.Fatalf("the poll answered %d %+v after %s", code, resp, time.Since(begin))
	}
}

func TestAHostsTurnIsSpooledForwardedAndNotLostAcrossARestart(t *testing.T) {
	w, sb, f := sessionWorld(t)
	h := start(t, w)
	id := w.Backend.Enqueue(sessionSpec())
	h.running(id, 1, 1)
	token := h.token(id, 1, 1)

	f.set("/ingest/turns")
	if code := h.postTurn(hostTurn(id, 1, 0), token); code != http.StatusOK {
		t.Fatalf("the turn was answered %d", code)
	}
	row, _ := h.row(id)
	if row.Status.Session == nil || row.Status.Session.Turn != 1 || row.Status.Session.State != runv1.SessionAwaiting {
		t.Fatalf("the row's session after the turn: %+v", row.Status.Session)
	}
	time.Sleep(1500 * time.Millisecond)
	if len(sb.Turns()) != 0 {
		t.Fatal("a turn arrived through a failing endpoint")
	}

	h.stop()
	h2 := start(t, w)
	f.set("")
	eventually(t, "the turn forwarded after the restart", func() bool { return len(sb.Turns()) == 1 })
	got := sb.Turns()[0]
	if got.RunID != id || got.Turn.Turn != 1 || got.Epoch != 1 || got.Attempt != 1 {
		t.Fatalf("the backend has %+v", got)
	}
	eventually(t, "the forwarded turn recorded", func() bool {
		row, ok := h2.row(id)
		return ok && row.Status.Session != nil && row.Status.Session.ForwardedTurn == 1
	})
	if h2.Spool.HasPendingTurns(id) {
		t.Fatal("a forwarded turn stayed on the spool")
	}
}

func TestAHostRefusesATurnThatBreaksALimit(t *testing.T) {
	w, _, _ := sessionWorld(t)
	h := start(t, w)
	id := w.Backend.Enqueue(sessionSpec())
	h.running(id, 1, 1)
	token := h.token(id, 1, 1)

	tooLong := hostTurn(id, 1, 0)
	tooLong.Reply.Text = strings.Repeat("x", runv1.MaxReplyBytes+1)
	badState := hostTurn(id, 1, 0)
	badState.Reply.State = "thinking"
	if code := h.postTurn(tooLong, token); code != http.StatusBadRequest {
		t.Errorf("a reply over 64 KiB was answered %d", code)
	}
	if code := h.postTurn(badState, token); code != http.StatusBadRequest {
		t.Errorf("an unknown state was answered %d", code)
	}
	other := hostTurn(id, 1, 0)
	other.Attempt = 2
	if code := h.postTurn(other, token); code != http.StatusConflict {
		t.Errorf("a turn of another attempt was answered %d", code)
	}
	if h.Spool.HasPendingTurns(id) {
		t.Fatal("a refused turn was spooled")
	}
}

func TestAStaleEpochOnAHostsMessagesReadAbandonsTheRun(t *testing.T) {
	w, sb, _ := sessionWorld(t)
	h := start(t, w)
	id := w.Backend.Enqueue(sessionSpec())
	h.running(id, 1, 1)

	sb.Stale(id)
	sb.Send(id, "hello")
	eventually(t, "the run abandoned and removed", func() bool {
		row, ok := h.row(id)
		return !ok || row.IsAbandoned()
	})
	if got, _ := h.Spool.Messages(id, 0, 0); len(got) != 0 {
		t.Fatalf("messages were spooled under a stale epoch: %d", len(got))
	}
}

func TestAOneShotRunOnAHostHasNoSessionPaths(t *testing.T) {
	w, _, _ := sessionWorld(t)
	h := start(t, w)
	id := w.Backend.Enqueue(spec())
	name := h.running(id, 1, 1)
	token := h.token(id, 1, 1)
	if code, _ := h.getMessages(id, 0, 0, token); code != http.StatusConflict {
		t.Fatalf("a one-shot run's messages poll answered %d", code)
	}
	if code := h.postTurn(hostTurn(id, 1, 0), token); code != http.StatusConflict {
		t.Fatalf("a one-shot run took a turn: %d", code)
	}
	c, _ := w.Docker.Container(name)
	for _, kv := range c.spec.Env {
		if strings.HasPrefix(kv, "HALIPHRON_SESSION_") {
			t.Errorf("a one-shot container carries %s", kv)
		}
	}
}
