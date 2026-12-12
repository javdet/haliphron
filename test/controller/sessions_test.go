package controller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
	fakebackend "github.com/automagicops/haliphron/fake/backend"

	"github.com/automagicops/haliphron/controller/agentrun"
)

// Sessions (Cluster API §10a, agent runtime contract §14a): a run that keeps
// its pod between turns. The person's messages come down as a command and a
// read; the pod pulls them over its messages poll; each turn the pod finishes
// goes back up through the controller's volume.

// sessionBackend is the session half of the control plane, in front of
// FakeBackend: it holds a person's messages, adds the messages and
// closeSession commands to every heartbeat, serves the epoch-fenced read and
// records the turns that come back. FakeBackend owns everything else, the
// epoch included, which this reads from it.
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

// Send is a person writing to the run's session.
func (sb *sessionBackend) Send(id runv1.ULID, texts ...string) {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	for _, text := range texts {
		seq := int64(len(sb.messages[id]) + 1)
		sb.messages[id] = append(sb.messages[id], runv1.SessionMessage{Seq: seq, Text: text, CreatedAt: time.Now().UTC()})
	}
}

// Close is a person asking the session to take no more turns.
func (sb *sessionBackend) Close(id runv1.ULID) {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	sb.closing[id] = true
}

// Stale makes every read of the run's messages a stale epoch, which is what
// a controller still holding a run the backend reassigned sees.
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

// answered is the highest seq a recorded turn consumed.
func (sb *sessionBackend) answeredLocked(id runv1.ULID) int64 {
	var seq int64
	for _, t := range sb.turns {
		if t.RunID == id && t.Turn.ConsumedSeq > seq {
			seq = t.Turn.ConsumedSeq
		}
	}
	return seq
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
	state, ok := backend.RunState(id)
	sb.mu.Lock()
	defer sb.mu.Unlock()
	sb.fetches[id]++
	if !ok || sb.stale[id] || epoch != state.Epoch {
		problem(w, http.StatusConflict, clusterv1.CodeEpochMismatch, clusterv1.ActionAbandon)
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
		problem(w, http.StatusBadRequest, clusterv1.CodeInvalidRequest, clusterv1.ActionFatal)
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

// heartbeat lets FakeBackend answer and adds the session's commands, as the
// backend adds them to every response that carries commands.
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
		if seq := int64(len(msgs)); seq > sb.answeredLocked(id) {
			resp.Commands = append(resp.Commands, clusterv1.Command{Type: clusterv1.CommandMessages, RunID: id, Seq: seq})
		}
	}
	for id := range sb.closing {
		resp.Commands = append(resp.Commands, clusterv1.Command{Type: clusterv1.CommandCloseSession, RunID: id})
	}
	sb.mu.Unlock()
	writeJSON(w, resp)
}

func problem(w http.ResponseWriter, status int, code clusterv1.ProblemCode, action clusterv1.Action) {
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
	spec := sampleSpec()
	spec.Session = &runv1.SessionSpec{IdleTimeoutSeconds: 900, MaxLifetimeSeconds: 7200, MaxTurns: 5}
	return spec
}

// startSession leases a session run and gets its Job created.
func (h *harness) startSession(spec runv1.RenderedRunSpec) runv1.ULID {
	h.t.Helper()
	id := h.Backend.Enqueue(spec)
	if n := h.poll(); n != 1 {
		h.t.Fatalf("leased %d runs, want 1", n)
	}
	h.reconcile(id)
	if h.job(id, 1) == nil {
		h.t.Fatal("no Job for the session run")
	}
	return id
}

func (h *harness) getMessages(id runv1.ULID, after int64, wait int, token string) *httptest.ResponseRecorder {
	q := fmt.Sprintf("?%s=%s&%s=%d&%s=%d", runv1.QueryRunID, id, runv1.QueryAfter, after, runv1.QueryWait, wait)
	req := httptest.NewRequest(http.MethodGet, runv1.CallbackPathMessages+q, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.Callback.Handler().ServeHTTP(rec, req)
	return rec
}

func (h *harness) postTurn(report runv1.TurnReport, token string) *httptest.ResponseRecorder {
	h.t.Helper()
	body, err := json.Marshal(report)
	if err != nil {
		h.t.Fatalf("marshal turn: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, runv1.CallbackPathTurns, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.Callback.Handler().ServeHTTP(rec, req)
	return rec
}

func decodeMessages(t *testing.T, rec *httptest.ResponseRecorder) runv1.MessagesResponse {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("messages poll answered %d: %s", rec.Code, rec.Body.String())
	}
	var resp runv1.MessagesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode the messages: %v", err)
	}
	return resp
}

func sampleTurn(id runv1.ULID, turn int32, consumed int64) runv1.TurnReport {
	return runv1.TurnReport{
		RunID: id, Attempt: 1, Turn: turn, ConsumedSeq: consumed,
		Reply:      runv1.TurnReply{Text: "here is what I found", State: runv1.TurnNeedsInput},
		FinishedAt: time.Now().UTC(),
	}
}

func TestTheControllerDeclaresSessionsOnEveryPoll(t *testing.T) {
	sb := newSessionBackend()
	h := newHarness(t, withSessions(sb))
	h.poll()
	found := false
	for _, f := range sb.Features() {
		found = found || f == clusterv1.FeatureSessions
	}
	if !found {
		t.Fatalf("the poll declared %v, without sessions", sb.Features())
	}
}

func TestASessionRunsPodCarriesItsSessionAndADeadlineForItsLifetime(t *testing.T) {
	h := newHarness(t, withSessions(newSessionBackend()))
	id := h.startSession(sessionSpec())
	job := h.job(id, 1)
	if got := *job.Spec.ActiveDeadlineSeconds; got != 3600+7200+600 {
		t.Fatalf("activeDeadlineSeconds is %d, want %d", got, 3600+7200+600)
	}
	env := map[string]string{}
	for _, e := range job.Spec.Template.Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	if env[runv1.EnvSessionIdleSeconds] != "900" || env[runv1.EnvSessionMaxSeconds] != "7200" ||
		env[runv1.EnvSessionMaxTurns] != "5" {
		t.Fatalf("the session variables are %q, %q, %q", env[runv1.EnvSessionIdleSeconds],
			env[runv1.EnvSessionMaxSeconds], env[runv1.EnvSessionMaxTurns])
	}
}

func TestMessagesAreFetchedOnceAndServedToThePod(t *testing.T) {
	sb := newSessionBackend()
	h := newHarness(t, withSessions(sb))
	id := h.startSession(sessionSpec())
	token := h.callbackToken(id)

	sb.Send(id, "first", "second")
	h.beat()
	cr := h.run(id)
	if cr.Status.Session == nil || cr.Status.Session.FetchedSeq != 2 {
		t.Fatalf("status.session after the fetch: %+v", cr.Status.Session)
	}
	// The backend repeats the command until a turn answers it. The controller
	// already holds seq 2, so the repeat reads nothing.
	h.beat()
	h.beat()
	if n := sb.Fetches(id); n != 1 {
		t.Fatalf("the messages were read %d times; want once", n)
	}

	resp := decodeMessages(t, h.getMessages(id, 0, 0, token))
	if len(resp.Messages) != 2 || resp.Messages[0].Text != "first" || resp.Messages[1].Seq != 2 || resp.Close {
		t.Fatalf("the pod was handed %+v", resp)
	}
	resp = decodeMessages(t, h.getMessages(id, 1, 0, token))
	if len(resp.Messages) != 1 || resp.Messages[0].Seq != 2 {
		t.Fatalf("after 1 the pod was handed %+v", resp)
	}
	if obs := agentrun.SessionObservation(h.run(id)); obs.State != runv1.SessionWorking {
		t.Fatalf("a pod handed messages is %s, want working", obs.State)
	}

	// Another message arrives: only it is read.
	sb.Send(id, "third")
	h.beat()
	if n, held := sb.Fetches(id), h.run(id).Status.Session.FetchedSeq; n != 2 || held != 3 {
		t.Fatalf("after a third message: %d reads, fetchedSeq %d", n, held)
	}
}

func TestTheMessagesPollReturnsEarlyWhenAMessageArrives(t *testing.T) {
	sb := newSessionBackend()
	h := newHarness(t, withSessions(sb))
	id := h.startSession(sessionSpec())
	token := h.callbackToken(id)

	type answer struct {
		rec  *httptest.ResponseRecorder
		took time.Duration
	}
	done := make(chan answer, 1)
	start := time.Now()
	go func() {
		rec := h.getMessages(id, 0, runv1.MaxMessagesWaitSeconds, token)
		done <- answer{rec, time.Since(start)}
	}()

	time.Sleep(300 * time.Millisecond)
	select {
	case a := <-done:
		t.Fatalf("the poll answered with nothing to say: %d %s", a.rec.Code, a.rec.Body.String())
	default:
	}
	sb.Send(id, "are you there?")
	h.beat()

	select {
	case a := <-done:
		resp := decodeMessages(t, a.rec)
		if len(resp.Messages) != 1 || resp.Messages[0].Seq != 1 {
			t.Fatalf("the poll answered %+v", resp)
		}
		if a.took > 10*time.Second {
			t.Fatalf("the poll took %s", a.took)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the poll did not return when the message arrived")
	}
}

func TestAnEmptyPollAnswersAnEmptyListAfterItsWait(t *testing.T) {
	h := newHarness(t, withSessions(newSessionBackend()))
	id := h.startSession(sessionSpec())
	start := time.Now()
	resp := decodeMessages(t, h.getMessages(id, 0, 1, h.callbackToken(id)))
	if resp.Messages == nil || len(resp.Messages) != 0 || resp.Close {
		t.Fatalf("an empty poll answered %+v", resp)
	}
	if took := time.Since(start); took < time.Second {
		t.Fatalf("the poll answered after %s, before its wait", took)
	}
}

func TestAClosedSessionAnswersThePodsNextPollWithClose(t *testing.T) {
	sb := newSessionBackend()
	h := newHarness(t, withSessions(sb))
	id := h.startSession(sessionSpec())

	sb.Close(id)
	h.beat()
	cr := h.run(id)
	if !agentrun.IsSessionCloseRequested(cr) {
		t.Fatal("the close was not recorded on the AgentRun")
	}
	start := time.Now()
	resp := decodeMessages(t, h.getMessages(id, 0, runv1.MaxMessagesWaitSeconds, h.callbackToken(id)))
	if !resp.Close || time.Since(start) > 5*time.Second {
		t.Fatalf("the poll answered %+v after %s", resp, time.Since(start))
	}
	if obs := agentrun.SessionObservation(cr); obs.State != runv1.SessionClosing {
		t.Fatalf("a session asked to close is reported %s", obs.State)
	}
	// The command repeats until the run ends; recording it again changes
	// nothing.
	before := cr.Annotations[agentrun.AnnotationSessionCloseRequested]
	h.beat()
	if after := h.run(id).Annotations[agentrun.AnnotationSessionCloseRequested]; after != before {
		t.Fatalf("a repeated close moved the annotation from %s to %s", before, after)
	}
}

func TestACloseForARunWithoutASessionIsIgnored(t *testing.T) {
	sb := newSessionBackend()
	h := newHarness(t, withSessions(sb))
	id := h.startSession(sampleSpec())
	sb.Close(id)
	h.beat()
	if agentrun.IsSessionCloseRequested(h.run(id)) {
		t.Fatal("a one-shot run recorded a close")
	}
	if rec := h.getMessages(id, 0, 0, h.callbackToken(id)); rec.Code != http.StatusConflict {
		t.Fatalf("a one-shot run's messages poll answered %d, want 409", rec.Code)
	}
	if rec := h.postTurn(sampleTurn(id, 1, 0), h.callbackToken(id)); rec.Code != http.StatusConflict {
		t.Fatalf("a one-shot run took a turn: %d", rec.Code)
	}
}

func TestAMessagesPollNeedsTheRunsOwnToken(t *testing.T) {
	h := newHarness(t, withSessions(newSessionBackend()))
	id := h.startSession(sessionSpec())
	other := h.startSession(sessionSpec())
	if rec := h.getMessages(id, 0, 0, h.callbackToken(other)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("another run's token was answered %d", rec.Code)
	}
	if rec := h.postTurn(sampleTurn(id, 1, 0), h.callbackToken(other)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("another run's token posted a turn: %d", rec.Code)
	}
}

func TestATurnIsSpooledForwardedAndNotLostAcrossARestart(t *testing.T) {
	sb := newSessionBackend()
	f := newFaults()
	h := newHarness(t, withSessions(sb), withFaults(f))
	id := h.startSession(sessionSpec())
	token := h.callbackToken(id)

	// The control plane is down for turns; the pod is answered all the same,
	// because the answer means "on the controller's volume".
	f.Fail("/ingest/turns", true)
	if rec := h.postTurn(sampleTurn(id, 1, 0), token); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"accepted":true`) {
		t.Fatalf("the turn was answered %d %s", rec.Code, rec.Body.String())
	}
	cr := h.run(id)
	if cr.Status.Session == nil || cr.Status.Session.Turn != 1 || cr.Status.Session.ForwardedTurn != 0 ||
		cr.Status.Session.State != runv1.SessionAwaiting {
		t.Fatalf("status.session after the turn: %+v", cr.Status.Session)
	}
	if err := h.Reporter.Flush(h.ctx); err == nil {
		t.Fatal("a flush with the turns endpoint down reported success")
	}
	if len(sb.Turns()) != 0 {
		t.Fatal("a turn arrived through a failing endpoint")
	}

	// The controller restarts on the same volume; the control plane returns.
	h2 := h.restart()
	f.Fail("/ingest/turns", false)
	h2.flush()
	turns := sb.Turns()
	if len(turns) != 1 || turns[0].RunID != id || turns[0].Turn.Turn != 1 || turns[0].Attempt != 1 {
		t.Fatalf("the backend has %+v", turns)
	}
	state, _ := h.Backend.RunState(id)
	if turns[0].Epoch != state.Epoch {
		t.Fatalf("the turn was forwarded under epoch %d, the run is at %d", turns[0].Epoch, state.Epoch)
	}
	if got := h2.run(id).Status.Session; got.ForwardedTurn != 1 {
		t.Fatalf("status.session after forwarding: %+v", got)
	}
	if h2.Spool.HasPendingTurns(id) {
		t.Fatal("a forwarded turn stayed on the volume")
	}

	// The pod repeats the post it got no answer to: answered alike, and the
	// backend hears it at most as a duplicate.
	if rec := h2.postTurn(sampleTurn(id, 1, 0), token); rec.Code != http.StatusOK {
		t.Fatalf("a repeated turn was answered %d", rec.Code)
	}
	h2.flush()
	if n := len(sb.Turns()); n != 1 {
		t.Fatalf("the backend recorded the turn %d times", n)
	}
}

func TestTurnsAreForwardedInOrder(t *testing.T) {
	sb := newSessionBackend()
	h := newHarness(t, withSessions(sb))
	id := h.startSession(sessionSpec())
	token := h.callbackToken(id)
	sb.Send(id, "one", "two")
	h.beat()
	for _, tr := range []runv1.TurnReport{sampleTurn(id, 1, 0), sampleTurn(id, 2, 1), sampleTurn(id, 3, 2)} {
		if rec := h.postTurn(tr, token); rec.Code != http.StatusOK {
			t.Fatalf("turn %d answered %d", tr.Turn, rec.Code)
		}
	}
	h.flush()
	turns := sb.Turns()
	if len(turns) != 3 {
		t.Fatalf("%d turns forwarded", len(turns))
	}
	for i, tr := range turns {
		if tr.Turn.Turn != int32(i+1) {
			t.Fatalf("turn %d forwarded in position %d", tr.Turn.Turn, i+1)
		}
	}
	// Every message answered: the backend stops naming them.
	cr := h.run(id)
	if cr.Status.Session.ForwardedTurn != 3 || cr.Status.Session.Turn != 3 {
		t.Fatalf("status.session: %+v", cr.Status.Session)
	}
}

func TestATurnBreakingALimitIsRefusedWith400(t *testing.T) {
	h := newHarness(t, withSessions(newSessionBackend()))
	id := h.startSession(sessionSpec())
	token := h.callbackToken(id)

	tooLong := sampleTurn(id, 1, 0)
	tooLong.Reply.Text = strings.Repeat("x", runv1.MaxReplyBytes+1)
	tooMany := sampleTurn(id, 1, 0)
	for i := 0; i <= runv1.MaxReplyQuestions; i++ {
		tooMany.Reply.Questions = append(tooMany.Reply.Questions, runv1.TurnQuestion{Text: "why?"})
	}
	noState := sampleTurn(id, 1, 0)
	noState.Reply.State = ""
	turnZero := sampleTurn(id, 0, 0)
	firstConsumed := sampleTurn(id, 1, 3)

	for name, tr := range map[string]runv1.TurnReport{
		"a reply over 64 KiB":            tooLong,
		"more questions than allowed":    tooMany,
		"no state":                       noState,
		"turn zero":                      turnZero,
		"a first turn consuming message": firstConsumed,
	} {
		if rec := h.postTurn(tr, token); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: answered %d, want 400", name, rec.Code)
		}
	}
	if h.Spool.HasPendingTurns(id) {
		t.Fatal("a refused turn was spooled")
	}
}

func TestATurnFromAnAttemptThatIsNotTheCurrentOneIsRefused(t *testing.T) {
	h := newHarness(t, withSessions(newSessionBackend()))
	id := h.startSession(sessionSpec())
	tr := sampleTurn(id, 1, 0)
	tr.Attempt = 2
	if rec := h.postTurn(tr, h.callbackToken(id)); rec.Code != http.StatusConflict {
		t.Fatalf("a turn of attempt 2 on attempt 1 was answered %d", rec.Code)
	}
}

func TestAStaleEpochOnAMessagesReadAbandonsTheRun(t *testing.T) {
	sb := newSessionBackend()
	h := newHarness(t, withSessions(sb))
	id := h.startSession(sessionSpec())

	sb.Stale(id)
	sb.Send(id, "hello")
	h.beat()
	if !h.runGone(id) && !agentrun.IsAbandoned(h.run(id)) {
		t.Fatal("a messages read refused under the epoch did not abandon the run")
	}
	if got, _ := h.Spool.Messages(id, 0, 0); len(got) != 0 {
		t.Fatalf("messages were spooled under a stale epoch: %d", len(got))
	}
}

func TestFinalisingARunDropsItsSessionTraffic(t *testing.T) {
	sb := newSessionBackend()
	f := newFaults()
	h := newHarness(t, withSessions(sb), withFaults(f))
	id := h.startSession(sessionSpec())
	sb.Send(id, "hello")
	h.beat()
	f.Fail("/ingest/turns", true)
	if rec := h.postTurn(sampleTurn(id, 1, 0), h.callbackToken(id)); rec.Code != http.StatusOK {
		t.Fatalf("the turn was answered %d", rec.Code)
	}

	if err := h.K8s.Delete(h.ctx, h.run(id)); err != nil {
		t.Fatalf("delete the AgentRun: %v", err)
	}
	h.reconcile(id)
	if got, _ := h.Spool.Messages(id, 0, 0); len(got) != 0 {
		t.Fatalf("%d messages outlived the run", len(got))
	}
	if h.Spool.HasPendingTurns(id) {
		t.Fatal("a turn outlived the run")
	}
}

func TestAnUnforwardedTurnHoldsTheRunAgainstItsTTL(t *testing.T) {
	sb := newSessionBackend()
	f := newFaults()
	h := newHarness(t, withSessions(sb), withFaults(f))
	id := h.startSession(sessionSpec())
	token := h.callbackToken(id)
	pod := h.startPod(id, 1)
	h.podRunning(pod)
	h.reconcile(id)

	f.Fail("/ingest/turns", true)
	if rec := h.postTurn(sampleTurn(id, 1, 0), token); rec.Code != http.StatusOK {
		t.Fatalf("the turn was answered %d", rec.Code)
	}
	h.podExited(pod, 0, "Completed")
	h.reconcile(id)
	h.beat()
	h.Clock.Advance(48 * time.Hour)
	h.reconcile(id)
	if h.runGone(id) {
		t.Fatal("the run was collected with a turn still on the volume")
	}

	f.Fail("/ingest/turns", false)
	h.flush()
	if len(sb.Turns()) != 1 {
		t.Fatalf("the backend has %d turns", len(sb.Turns()))
	}
	h.reconcile(id)
	if !h.runGone(id) {
		t.Fatal("the run was kept after its last turn was forwarded and its TTL passed")
	}
}
