package backend

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Sessions (Cluster API §10a, run store contract §11 "Sessions").
//
// A run whose spec has session keeps its pod for the person's follow-up
// messages. The fake holds what the real backend holds in run_messages and the
// session columns of runs, and applies the same four writers:
//
//   - SendMessage, a person's message: refused for a run whose session is not
//     open (no spec.session, a terminal status, a close requested, an end
//     reason recorded) or that already holds maxPendingMessages unanswered;
//     otherwise the next seq, without gaps.
//   - GET /leases/{runID}/messages, the controller's read: epoch-fenced like
//     /ack, the next runv1.MaxMessagesPerFetch above `after`, marked delivered.
//   - POST /ingest/turns, a relayed turn: TurnReport.Validate (400 fatal),
//     epoch-fenced, the reply stored once per turn, every message up to
//     consumedSeq answered, the turn raised.
//   - a run's status turning terminal: every queued or delivered message is
//     marked undelivered, at the moment the status changes (the trigger).
//
// The commands are functions of this state, as everywhere else: messages while
// a message is unanswered, closeSession while a close is requested, both only
// while the run has not ended.
//
// No message text and no reply text is ever logged here; a line names the run,
// the seq, the turn and the counts.

// maxPendingMessages is how many unanswered messages a session may hold; the
// real backend's app.MaxPendingMessages, restated because a fake must not
// import the thing it stands in for.
const maxPendingMessages = 10

// States of a person's message, as the run store names them.
const (
	MessageQueued      = "queued"
	MessageDelivered   = "delivered"
	MessageAnswered    = "answered"
	MessageUndelivered = "undelivered"
)

// ErrSessionNotOpen refuses a message or a close for a run whose session cannot
// take one: the run has none, has ended, or is closing. The real backend's
// store.ErrSessionNotOpen.
var ErrSessionNotOpen = errors.New("backend: the run's session is not open")

// ErrTooManyPending refuses a message to a session already holding the most
// unanswered messages it may.
var ErrTooManyPending = errors.New("backend: the session already holds the most unanswered messages it may")

// ErrInvalidMessage refuses a message the public API would refuse: empty, over
// runv1.MaxMessageBytes, or not UTF-8.
var ErrInvalidMessage = errors.New("backend: a message has text, of at most 64 KiB of UTF-8")

// sessionState is a run's session as the fake holds it. It exists for every
// run, and means something only for one whose spec has session.
type sessionState struct {
	// messages are the person's, messages[i].seq == i+1.
	messages []*sessionMessage
	// replies are the agent's, one per turn: the first report of a turn
	// stands, as the real store's unique (run_id, turn) makes it.
	replies map[int32]*TurnRecord

	turn        int32
	answeredSeq int64
	state       runv1.SessionState
	endReason   runv1.SessionEndReason

	closeRequestedAt *time.Time
	// fetches counts the controller's reads of this run's messages, refused
	// ones included.
	fetches int
}

type sessionMessage struct {
	seq         int64
	text        string
	state       string
	turn        int32
	createdAt   time.Time
	deliveredAt *time.Time
	answeredAt  *time.Time
}

// TurnRecord is one turn the backend recorded, and under which ownership it
// arrived.
type TurnRecord struct {
	Epoch      int64
	Attempt    int32
	Report     runv1.TurnReport
	RecordedAt time.Time
}

// SessionMessage is a person's message as the fake holds it.
type SessionMessage struct {
	Seq  int64
	Text string
	// State is MessageQueued, MessageDelivered, MessageAnswered or
	// MessageUndelivered.
	State string
	// Turn is the turn that answered it; zero until one did.
	Turn        int32
	CreatedAt   time.Time
	DeliveredAt *time.Time
	AnsweredAt  *time.Time
}

// SessionSnapshot is a run's session, for a test to assert on.
type SessionSnapshot struct {
	// HasSession is whether the run's spec has session.
	HasSession bool
	// UserSeq is the highest seq handed out, AnsweredSeq the highest a turn
	// answered: messages are issued while the first is above the second.
	UserSeq     int64
	AnsweredSeq int64
	// Turn is the highest turn heard of, from turn reports, heartbeats and the
	// completion.
	Turn int32
	// State is the controller's last word on the session; empty once it ended.
	State     runv1.SessionState
	EndReason runv1.SessionEndReason

	CloseRequested bool
	Messages       []SessionMessage
	// Replies are the recorded turns, in turn order.
	Replies []TurnRecord
	// Fetches counts GET /leases/{runID}/messages that reached the run.
	Fetches int
}

// SendMessage is a person's message to a run's session, as the public API would
// accept it, and returns its seq. The controller learns of it from the
// messages command on its next command-carrying response.
func (b *Backend) SendMessage(id runv1.ULID, text string) (int64, error) {
	if strings.TrimSpace(text) == "" || len(text) > runv1.MaxMessageBytes || !utf8.ValidString(text) {
		return 0, ErrInvalidMessage
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sweep()
	r, ok := b.runs[id]
	if !ok {
		return 0, fmt.Errorf("backend: no run %s", id)
	}
	if !b.sessionOpen(r) {
		return 0, ErrSessionNotOpen
	}
	s := &r.sess
	if s.userSeq()-s.answeredSeq >= maxPendingMessages {
		return 0, ErrTooManyPending
	}
	m := &sessionMessage{seq: s.userSeq() + 1, text: text, state: MessageQueued, createdAt: b.now()}
	s.messages = append(s.messages, m)
	// Never the text: it is what a person wrote to an agent.
	b.logf("session message run=%s seq=%d bytes=%d", id, m.seq, len(text))
	return m.seq, nil
}

// CloseSession asks a run's session to take no more turns: closeSession goes
// out in every command-carrying response until the run has ended. The first
// request wins and a repeat changes nothing; a run whose session is not open
// is ErrSessionNotOpen.
func (b *Backend) CloseSession(id runv1.ULID) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sweep()
	r, ok := b.runs[id]
	if !ok {
		return fmt.Errorf("backend: no run %s", id)
	}
	if r.sess.closeRequestedAt != nil {
		return nil
	}
	if !b.sessionOpen(r) {
		return ErrSessionNotOpen
	}
	at := b.now()
	r.sess.closeRequestedAt = &at
	b.logf("session close requested run=%s", id)
	return nil
}

// Session returns the snapshot of a run's session, and whether the run exists.
func (b *Backend) Session(id runv1.ULID) (SessionSnapshot, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sweep()
	r, ok := b.runs[id]
	if !ok {
		return SessionSnapshot{}, false
	}
	s := &r.sess
	out := SessionSnapshot{
		HasSession: r.spec.Session != nil,
		UserSeq:    s.userSeq(), AnsweredSeq: s.answeredSeq, Turn: s.turn,
		State: s.state, EndReason: s.endReason,
		CloseRequested: s.closeRequestedAt != nil,
		Fetches:        s.fetches,
	}
	for _, m := range s.messages {
		out.Messages = append(out.Messages, SessionMessage{
			Seq: m.seq, Text: m.text, State: m.state, Turn: m.turn, CreatedAt: m.createdAt,
			DeliveredAt: copyTime(m.deliveredAt), AnsweredAt: copyTime(m.answeredAt),
		})
	}
	for _, rec := range s.replies {
		out.Replies = append(out.Replies, *rec)
	}
	sort.Slice(out.Replies, func(i, j int) bool { return out.Replies[i].Report.Turn < out.Replies[j].Report.Turn })
	return out, true
}

func copyTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := *t
	return &v
}

func (s *sessionState) userSeq() int64 { return int64(len(s.messages)) }

// ended is whether the run has a terminal status or phase: the point after
// which no session command goes out, as the real backend's heartbeat and
// commandsFor have it.
func (r *run) ended() bool {
	return r.phase.IsTerminal() || terminalStatus(r.status)
}

func terminalStatus(status string) bool {
	switch status {
	case clusterv1.StatusSucceeded, clusterv1.StatusFailed,
		clusterv1.StatusTimedOut, clusterv1.StatusCancelled:
		return true
	}
	return false
}

// sessionOpen is the store's RunSession.Open: the run has a session, has not
// ended, has no close requested and no end reason. The caller holds b.mu.
func (b *Backend) sessionOpen(r *run) bool {
	return r.spec.Session != nil && !terminalStatus(r.status) &&
		r.sess.closeRequestedAt == nil && r.sess.endReason == ""
}

// sessionCommands are a run's session commands, none once the run has ended.
// The caller holds b.mu.
func (b *Backend) sessionCommands(r *run) []clusterv1.Command {
	if r.spec.Session == nil || r.ended() {
		return nil
	}
	var out []clusterv1.Command
	if seq := r.sess.userSeq(); seq > r.sess.answeredSeq {
		out = append(out, clusterv1.Command{
			Type: clusterv1.CommandMessages, RunID: r.id, Epoch: r.epoch, Seq: seq,
		})
	}
	if at := r.sess.closeRequestedAt; at != nil {
		issued := *at
		out = append(out, clusterv1.Command{
			Type: clusterv1.CommandCloseSession, RunID: r.id, Epoch: r.epoch, IssuedAt: &issued,
		})
	}
	return out
}

// settleSession is the runs_session_end trigger: when a run's status is
// terminal, every message of it nobody answered is marked undelivered. Called
// at each place a run's status may turn terminal, under b.mu.
func (b *Backend) settleSession(r *run) {
	if !terminalStatus(r.status) {
		return
	}
	marked := 0
	for _, m := range r.sess.messages {
		if m.state == MessageQueued || m.state == MessageDelivered {
			m.state = MessageUndelivered
			marked++
		}
	}
	if marked > 0 {
		b.logf("session messages undelivered run=%s count=%d", r.id, marked)
	}
}

// observeSession records the state between turns a controller observed: the
// real store's SetSessionState, after the observation was accepted and only
// while the run has not ended. The caller holds b.mu.
func (b *Backend) observeSession(r *run, obs clusterv1.RunObservation) {
	if obs.Session == nil || r.spec.Session == nil || terminalStatus(r.status) || obs.Session.Turn < 0 {
		return
	}
	switch obs.Session.State {
	case runv1.SessionWorking, runv1.SessionAwaiting, runv1.SessionClosing:
	default:
		return
	}
	r.sess.state = obs.Session.State
	if obs.Session.Turn > r.sess.turn {
		r.sess.turn = obs.Session.Turn
	}
}

// endSession records a completion's session summary: the first end reason
// stands, the turn only rises, and the state between turns is gone. A summary
// outside the contract is dropped, as the real backend drops it rather than
// lose the completion over it. The caller holds b.mu.
func (b *Backend) endSession(r *run, sum *runv1.SessionSummary) {
	if sum == nil || r.spec.Session == nil {
		return
	}
	known := false
	for _, reason := range runv1.SessionEndReasons {
		known = known || reason == sum.EndReason
	}
	if !known || sum.Turns < 0 {
		b.logf("session summary outside the contract ignored run=%s", r.id)
		return
	}
	if r.sess.endReason == "" {
		r.sess.endReason = sum.EndReason
	}
	if sum.Turns > r.sess.turn {
		r.sess.turn = sum.Turns
	}
	r.sess.state = ""
}

// ownedBy is the ownership half of the real store's owns, under the run's
// current epoch: a run held by another cluster is not this one's to read or
// report on. The caller holds b.mu and has checked the epoch.
func (b *Backend) ownedBy(w http.ResponseWriter, r *run, c *cluster) bool {
	if r.holder != "" && r.holder != c.id {
		b.writeProblem(w, http.StatusForbidden, clusterv1.Problem{
			Title: "run is leased by another cluster", Code: clusterv1.CodeRunLeasedByAnotherCluster,
			Action: clusterv1.ActionAbandon, RunID: r.id, CurrentEpoch: r.epoch,
		})
		return false
	}
	return true
}

// handleMessages is GET /leases/{runID}/messages?epoch=&after=. The checks are
// the real endpoint's, in its order: a missing or malformed epoch or after is
// 400 fatal before authentication, then the run, the epoch, the holder.
func (b *Backend) handleMessages(w http.ResponseWriter, r *http.Request) {
	runID := runv1.ULID(r.PathValue("runID"))
	q := r.URL.Query()
	epoch, err := strconv.ParseInt(q.Get(clusterv1.QueryEpoch), 10, 64)
	if err != nil || epoch < 1 {
		b.writeProblem(w, http.StatusBadRequest, clusterv1.Problem{
			Title: "messages are read under the run's current epoch",
			Code:  clusterv1.CodeInvalidRequest, Action: clusterv1.ActionFatal, RunID: runID,
		})
		return
	}
	var after int64
	if raw := q.Get(runv1.QueryAfter); raw != "" {
		if after, err = strconv.ParseInt(raw, 10, 64); err != nil || after < 0 {
			b.writeProblem(w, http.StatusBadRequest, clusterv1.Problem{
				Title: "after is the highest seq held, a number",
				Code:  clusterv1.CodeInvalidRequest, Action: clusterv1.ActionFatal, RunID: runID,
			})
			return
		}
	}
	c, ok := b.authenticate(w, r, "")
	if !ok {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	b.sweep()
	run, ok := b.runs[runID]
	if !ok {
		b.runNotFound(w, runID)
		return
	}
	run.sess.fetches++
	if epoch != run.epoch {
		// Stale: abandon. Never issued: fatal. A new epoch is a new attempt
		// that does not reopen the session, so messages never follow a run to
		// another cluster.
		b.epochProblem(w, run, epoch)
		return
	}
	if !b.ownedBy(w, run, c) {
		return
	}

	// Those above after that a turn may still take or has taken; never the
	// undelivered, whose run has ended. A run without a session has none, and
	// gets an empty list, as from the real store.
	out := []runv1.SessionMessage{}
	for _, m := range run.sess.messages {
		if len(out) == runv1.MaxMessagesPerFetch {
			break
		}
		if m.seq > after && m.state != MessageUndelivered {
			out = append(out, runv1.SessionMessage{Seq: m.seq, Text: m.text, CreatedAt: m.createdAt})
		}
	}
	if len(out) > 0 {
		now := b.now()
		last := out[len(out)-1].Seq
		for _, m := range run.sess.messages {
			if m.seq <= last && m.state == MessageQueued {
				m.state = MessageDelivered
				at := now
				m.deliveredAt = &at
			}
		}
	}
	b.logf("session messages fetched run=%s epoch=%d after=%d count=%d", runID, epoch, after, len(out))
	// no-store, like a lease: what a person wrote does not belong in a cache.
	w.Header().Set("Cache-Control", "no-store")
	b.writeJSON(w, http.StatusOK, clusterv1.LeaseMessagesResponse{RunID: runID, Messages: out})
}

// handleIngestTurn is POST /ingest/turns: one finished turn, relayed.
func (b *Backend) handleIngestTurn(w http.ResponseWriter, r *http.Request) {
	var req clusterv1.TurnIngestRequest
	if err := decode(r, &req); err != nil {
		b.badRequest(w, "malformed body")
		return
	}
	c, ok := b.authenticate(w, r, req.ClusterID)
	if !ok {
		return
	}
	if req.Turn.RunID != "" && req.Turn.RunID != req.RunID {
		b.writeProblem(w, http.StatusBadRequest, clusterv1.Problem{
			Title: "turn does not match its envelope", Detail: "turn.runID names a different run",
			Code: clusterv1.CodeInvalidRequest, Action: clusterv1.ActionFatal, RunID: req.RunID,
		})
		return
	}
	if err := req.Turn.Validate(); err != nil {
		// The pod's word, refused rather than trimmed: a reply cut to fit is
		// an answer the person reads as whole.
		b.writeProblem(w, http.StatusBadRequest, clusterv1.Problem{
			Title: "invalid turn report", Detail: err.Error(),
			Code: clusterv1.CodeInvalidRequest, Action: clusterv1.ActionFatal, RunID: req.RunID,
		})
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	b.sweep()
	run, ok := b.runs[req.RunID]
	if !ok {
		b.runNotFound(w, req.RunID)
		return
	}
	if req.Epoch != run.epoch {
		b.epochProblem(w, run, req.Epoch)
		return
	}
	if !b.ownedBy(w, run, c) {
		return
	}

	// Idempotent per turn. The contract names the key (runID, epoch, attempt,
	// turn); under the epoch fence the epoch is the current one, and the real
	// store's unique (run_id, turn) makes a turn reported again by a later
	// attempt — which reruns turn 1 from its checkpoint and ends SessionLost —
	// a duplicate as well. The first report of a turn stands: the person has
	// read it.
	t := req.Turn
	s := &run.sess
	_, duplicate := s.replies[t.Turn]
	if !duplicate {
		now := b.now()
		if s.replies == nil {
			s.replies = map[int32]*TurnRecord{}
		}
		s.replies[t.Turn] = &TurnRecord{Epoch: req.Epoch, Attempt: req.Attempt, Report: t, RecordedAt: now}
		for _, m := range s.messages {
			if m.seq <= t.ConsumedSeq && (m.state == MessageQueued || m.state == MessageDelivered) {
				m.state = MessageAnswered
				m.turn = t.Turn
				at := now
				m.answeredAt = &at
			}
		}
		if t.Turn > s.turn {
			s.turn = t.Turn
		}
		// GREATEST and LEAST, as the store has it: turns arrive in any order,
		// and a turn cannot answer a message that was never sent.
		if answered := min(t.ConsumedSeq, s.userSeq()); answered > s.answeredSeq {
			s.answeredSeq = answered
		}
		b.logf("session turn recorded run=%s epoch=%d attempt=%d turn=%d answered=%d state=%s exit=%d bytes=%d",
			run.id, req.Epoch, req.Attempt, t.Turn, t.ConsumedSeq, t.Reply.State, t.ExitCode, len(t.Reply.Text))
	}

	// Commands on a duplicate too, as the real backend answers: the controller
	// repeating a turn is as good a carrier as any other response.
	b.writeJSON(w, http.StatusOK, clusterv1.TurnIngestResponse{
		RunID: run.id, Duplicate: duplicate, Commands: b.pendingCommands(run),
	})
}
