package controlplane

import (
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Sessions: the two callback routes a pod with HALIPHRON_SESSION_* set uses
// between turns (agent runtime contract §14a), served as the controller serves
// them.
//
// A run has a session when its RunRequest.Session is set; Prepare then renders
// the three variables from it, as the controller renders them from
// spec.session. The test plays the backend and the person:
//
//	n := cp.PushMessage(runID, "and the tests too")  // seq n, from 1, gapless
//	cp.CloseSession(runID)                            // the next poll says close: true
//	turns := cp.Turns(runID)                          // accepted TurnReports, by turn
//	t, ok := cp.WaitForTurn(runID, 2, 5*time.Second)  // block until turn 2 arrives
//	cp.TurnDeliveries(runID)                          // every POST /turns, repeats included
//	cp.MessagePolls(runID)                            // how many GET /messages reached the run
//	cp.FailMessages(503, 2); cp.FailTurns(503, 1)     // refuse the next n, after authentication
//
// GET  {callback}/messages?runID=&after=&wait=
//
//	The callback token authenticates, as for /inputs: 401 without one, with an
//	unknown one, or with one bound to another run than runID. 409 NoSession for
//	a run without a session. 400 for an after or a wait that is not a
//	non-negative number. Otherwise it answers runv1.MessagesResponse at once
//	when it holds messages above after (at most runv1.MaxMessagesPerFetch, in
//	seq order) or the session has been asked to close (close: true, with
//	whatever messages there are), and else waits up to wait seconds (at most
//	runv1.MaxMessagesWaitSeconds; absent is 0) for either, answering an empty
//	list if neither comes. A PushMessage or CloseSession releases a waiting
//	poll at once.
//
// POST {callback}/turns
//
//	A runv1.TurnReport. 401 as above; 409 RunMismatch for a report naming
//	another run than the token's, 409 NoSession for a run without one, 409
//	AttemptMismatch for an attempt other than the one prepared; 400
//	InvalidTurn for a report TurnReport.Validate refuses. Otherwise 200
//	{"accepted": true, "duplicate": false}, and a repeat of an (attempt,
//	turn) already accepted is 200 with duplicate: true and changes nothing.
//
// Never logged: a message's text or a reply's. The log names the run, the
// seqs, the turn and the byte counts.

// maxTurnBytes caps a turn report's body: a reply of 64 KiB plus twenty
// questions of 2 KiB is well under it.
const maxTurnBytes = 1 << 20

// ReceivedTurn is one delivery of POST /turns, as it arrived.
type ReceivedTurn struct {
	Report     runv1.TurnReport
	ReceivedAt time.Time
	Status     int
	Duplicate  bool
}

// sessionRun is a run's session as the fake holds it. The caller holds c.mu.
type sessionRun struct {
	spec     runv1.SessionSpec
	messages []runv1.SessionMessage
	close    bool
	// accepted are the turns accepted, keyed by attempt and turn.
	accepted   map[turnKey]runv1.TurnReport
	deliveries []ReceivedTurn
	polls      int
}

type turnKey struct {
	attempt int32
	turn    int32
}

// wakeSessions releases every waiting messages poll. The caller holds c.mu.
func (c *ControlPlane) wakeSessions() {
	if c.sessionWake != nil {
		close(c.sessionWake)
	}
	c.sessionWake = make(chan struct{})
}

// sessionOf is a run's session, panicking as Reissue does for a run that was
// never prepared, and for one prepared without a session. The caller holds
// c.mu.
func (c *ControlPlane) sessionOf(id runv1.ULID) *sessionRun {
	run, ok := c.runs[id]
	if !ok {
		panic("controlplane: no run " + string(id) + " was prepared")
	}
	if run.session == nil {
		panic("controlplane: run " + string(id) + " was prepared without a session")
	}
	return run.session
}

// PushMessage hands the pod a person's message and returns its seq, the next
// one after the last, from 1. A waiting poll is answered at once. The text
// must be one the backend would have accepted — not blank, at most
// runv1.MaxMessageBytes of UTF-8 — or this panics, as Prepare does for an input
// a controller would refuse.
func (c *ControlPlane) PushMessage(id runv1.ULID, text string) int64 {
	if strings.TrimSpace(text) == "" || len(text) > runv1.MaxMessageBytes || !utf8.ValidString(text) {
		panic("controlplane: the backend would refuse this message")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.sessionOf(id)
	seq := int64(len(s.messages)) + 1
	s.messages = append(s.messages, runv1.SessionMessage{Seq: seq, Text: text, CreatedAt: c.now()})
	c.logf("message %d pushed to run %s (%d bytes)", seq, id, len(text))
	c.wakeSessions()
	return seq
}

// CloseSession asks the run's session to end: every messages poll from now on
// answers close: true, and a waiting one is answered at once.
func (c *ControlPlane) CloseSession(id runv1.ULID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.sessionOf(id)
	s.close = true
	c.logf("session of run %s asked to close", id)
	c.wakeSessions()
}

// Turns is every turn the fake accepted for a run, in (attempt, turn) order,
// each once.
func (c *ControlPlane) Turns(id runv1.ULID) []runv1.TurnReport {
	c.mu.Lock()
	defer c.mu.Unlock()
	run, ok := c.runs[id]
	if !ok || run.session == nil {
		return nil
	}
	keys := make([]turnKey, 0, len(run.session.accepted))
	for k := range run.session.accepted {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].attempt != keys[j].attempt {
			return keys[i].attempt < keys[j].attempt
		}
		return keys[i].turn < keys[j].turn
	})
	out := make([]runv1.TurnReport, 0, len(keys))
	for _, k := range keys {
		out = append(out, run.session.accepted[k])
	}
	return out
}

// TurnDeliveries is every POST /turns that authenticated as the run, in arrival
// order, refusals and duplicates included: how a test sees a retry.
func (c *ControlPlane) TurnDeliveries(id runv1.ULID) []ReceivedTurn {
	c.mu.Lock()
	defer c.mu.Unlock()
	run, ok := c.runs[id]
	if !ok || run.session == nil {
		return nil
	}
	return append([]ReceivedTurn(nil), run.session.deliveries...)
}

// WaitForTurn blocks until the run's current attempt has reported turn, or the
// deadline passes.
func (c *ControlPlane) WaitForTurn(id runv1.ULID, turn int32, within time.Duration) (runv1.TurnReport, bool) {
	deadline := time.Now().Add(within)
	for {
		c.mu.Lock()
		if run, ok := c.runs[id]; ok && run.session != nil {
			if t, ok := run.session.accepted[turnKey{attempt: run.attempt, turn: turn}]; ok {
				c.mu.Unlock()
				return t, true
			}
		}
		c.mu.Unlock()
		if time.Now().After(deadline) {
			return runv1.TurnReport{}, false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// MessagePolls counts the GET /messages that authenticated as the run, refused
// and faulted ones included.
func (c *ControlPlane) MessagePolls(id runv1.ULID) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if run, ok := c.runs[id]; ok && run.session != nil {
		return run.session.polls
	}
	return 0
}

// FailMessages makes GET /messages answer status, after the token has been
// checked, for the next count polls. A non-positive count means until cleared.
// The pod retries a failed poll inside its idle window; its failure is never
// the session's end.
func (c *ControlPlane) FailMessages(status, count int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if count <= 0 {
		count = forever
	}
	c.faults.messagesStatus, c.faults.messagesRemaining = status, count
}

// FailTurns makes POST /turns answer status, after the token has been checked,
// for the next count posts. A non-positive count means until cleared.
func (c *ControlPlane) FailTurns(status, count int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if count <= 0 {
		count = forever
	}
	c.faults.turnsStatus, c.faults.turnsRemaining = status, count
}

// ClearSessionFaults restores both routes.
func (c *ControlPlane) ClearSessionFaults() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.faults.messagesStatus, c.faults.messagesRemaining = 0, 0
	c.faults.turnsStatus, c.faults.turnsRemaining = 0, 0
}

// countdown decides whether one call is refused, and counts it. The caller
// holds c.mu.
func countdown(status int, remaining *int) int {
	if status == 0 || *remaining == 0 {
		return 0
	}
	if *remaining > 0 {
		*remaining--
	}
	return status
}

// handleMessages serves the pod's long poll.
func (c *ControlPlane) handleMessages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	runID := runv1.ULID(q.Get(runv1.QueryRunID))
	if runID == "" {
		c.callbackError(w, http.StatusBadRequest, "MissingRun", "a messages poll names its run")
		return
	}
	after, ok := nonNegative(q.Get(runv1.QueryAfter))
	if !ok {
		c.callbackError(w, http.StatusBadRequest, "InvalidAfter", "after is the highest seq taken, a number")
		return
	}
	wait, ok := nonNegative(q.Get(runv1.QueryWait))
	if !ok {
		c.callbackError(w, http.StatusBadRequest, "InvalidWait", "wait is a number of seconds")
		return
	}
	if wait > runv1.MaxMessagesWaitSeconds {
		wait = runv1.MaxMessagesWaitSeconds
	}

	c.mu.Lock()
	run, ok := c.authenticatedRun(w, r)
	if !ok {
		c.mu.Unlock()
		return
	}
	if runID != run.id {
		c.mu.Unlock()
		c.callbackError(w, http.StatusUnauthorized, "RunMismatch",
			"the token is bound to "+string(run.id)+" and the poll names "+string(runID))
		return
	}
	if run.session == nil {
		c.mu.Unlock()
		c.callbackError(w, http.StatusConflict, "NoSession", "the run has no session")
		return
	}
	run.session.polls++
	if status := countdown(c.faults.messagesStatus, &c.faults.messagesRemaining); status != 0 {
		c.mu.Unlock()
		c.logf("messages poll of run %s -> injected %d", run.id, status)
		c.callbackError(w, status, "Injected", "injected fault")
		return
	}
	c.mu.Unlock()

	timeout := time.NewTimer(time.Duration(wait) * time.Second)
	defer timeout.Stop()
	for {
		c.mu.Lock()
		s := run.session
		resp := runv1.MessagesResponse{Messages: []runv1.SessionMessage{}, Close: s.close}
		for _, m := range s.messages {
			if m.Seq > after && len(resp.Messages) < runv1.MaxMessagesPerFetch {
				resp.Messages = append(resp.Messages, m)
			}
		}
		if c.sessionWake == nil {
			c.sessionWake = make(chan struct{})
		}
		wake := c.sessionWake
		if len(resp.Messages) > 0 || resp.Close {
			c.logf("messages poll of run %s after %d -> %d message(s), close=%t",
				run.id, after, len(resp.Messages), resp.Close)
			c.mu.Unlock()
			w.Header().Set("Cache-Control", "no-store")
			c.writeCallbackJSON(w, http.StatusOK, resp)
			return
		}
		c.mu.Unlock()

		select {
		case <-wake:
		case <-timeout.C:
			c.mu.Lock()
			c.logf("messages poll of run %s after %d -> nothing in %ds", run.id, after, wait)
			c.mu.Unlock()
			w.Header().Set("Cache-Control", "no-store")
			c.writeCallbackJSON(w, http.StatusOK, resp)
			return
		case <-r.Context().Done():
			return
		}
	}
}

// nonNegative parses an optional query number; absent is 0.
func nonNegative(raw string) (int64, bool) {
	if raw == "" {
		return 0, true
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	return n, err == nil && n >= 0
}

// handleTurns takes one finished turn.
func (c *ControlPlane) handleTurns(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxTurnBytes+1))
	if err != nil {
		c.callbackError(w, http.StatusBadRequest, "MalformedBody", err.Error())
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	run, ok := c.authenticatedRun(w, r)
	if !ok {
		return
	}
	if run.session != nil {
		if status := countdown(c.faults.turnsStatus, &c.faults.turnsRemaining); status != 0 {
			c.logf("turn post of run %s -> injected %d", run.id, status)
			run.session.deliveries = append(run.session.deliveries, ReceivedTurn{ReceivedAt: c.now(), Status: status})
			c.callbackError(w, status, "Injected", "injected fault")
			return
		}
	}
	if len(body) > maxTurnBytes {
		c.callbackError(w, http.StatusRequestEntityTooLarge, "PayloadTooLarge", "a turn report is at most 1 MiB")
		return
	}
	var report runv1.TurnReport
	if err := json.Unmarshal(body, &report); err != nil {
		c.callbackError(w, http.StatusBadRequest, "MalformedBody", err.Error())
		return
	}
	// The token picks the run; the body may not name another.
	if report.RunID != run.id {
		c.callbackError(w, http.StatusConflict, "RunMismatch",
			"the token is bound to "+string(run.id)+" and the report names "+string(report.RunID))
		return
	}
	if run.session == nil {
		c.callbackError(w, http.StatusConflict, "NoSession", "the run has no session")
		return
	}
	received := ReceivedTurn{Report: report, ReceivedAt: c.now()}
	refuse := func(status int, code, message string) {
		received.Status = status
		run.session.deliveries = append(run.session.deliveries, received)
		c.logf("turn %d of run %s attempt %d -> %d %s", report.Turn, run.id, report.Attempt, status, code)
		c.callbackError(w, status, code, message)
	}
	if report.Attempt != run.attempt {
		refuse(http.StatusConflict, "AttemptMismatch",
			"the run is on attempt "+strconv.Itoa(int(run.attempt))+" and the report names "+strconv.Itoa(int(report.Attempt)))
		return
	}
	if err := report.Validate(); err != nil {
		refuse(http.StatusBadRequest, "InvalidTurn", err.Error())
		return
	}

	key := turnKey{attempt: report.Attempt, turn: report.Turn}
	if run.session.accepted == nil {
		run.session.accepted = map[turnKey]runv1.TurnReport{}
	}
	// The first report of a turn stands, as the backend keeps it.
	_, received.Duplicate = run.session.accepted[key]
	if !received.Duplicate {
		run.session.accepted[key] = report
	}
	received.Status = http.StatusOK
	run.session.deliveries = append(run.session.deliveries, received)
	c.logf("turn %d of run %s attempt %d -> 200 consumed=%d state=%s exit=%d reply=%d bytes duplicate=%t",
		report.Turn, run.id, report.Attempt, report.ConsumedSeq, report.Reply.State, report.ExitCode,
		len(report.Reply.Text), received.Duplicate)
	c.writeCallbackJSON(w, http.StatusOK, map[string]bool{"accepted": true, "duplicate": received.Duplicate})
}
