package entrypoint

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Sessions (agent runtime contract §14a).
//
// Turn 1 is the pipeline as it always was. When its persist phase is done and
// the run has a session, Execute calls converse instead of going on to
// finalize: the turn is reported, and then the entrypoint waits for the
// person's messages, pulled from the controller, and answers each batch with
// another turn — run, parse, output, persist — until the session ends. finalize and notify then run once, as for any run.
//
// The CLI exits between turns; this process is what waits. A later turn starts
// the CLI again resuming its own conversation by id, from the transcript the
// CLI keeps under $HOME. Nothing about the conversation travels anywhere.

// sessionState is a session's progress inside this pod.
type sessionState struct {
	// turn is the turn under way or last finished, from 1.
	turn int
	// id is the CLI's conversation id, from the latest turn that reported one.
	id string
	// consumed is the highest message seq a turn has answered.
	consumed int64
	// started is when turn 1's run phase began: the lifetime counts from it.
	started time.Time
	// usage is the sum of every turn's, for the completion report.
	usage runv1.Usage
	// counted is the CLI's own running totals as it last gave them.
	counted runv1.Usage
	// end is why the session ended, once it has.
	end runv1.SessionEndReason
}

// turnPhases are the phases a later turn goes through, in order.
var turnPhases = map[runv1.RuntimePhase]bool{
	runv1.RuntimePhaseRun: true, runv1.RuntimePhaseParse: true, runv1.RuntimePhaseOutput: true,
	runv1.RuntimePhasePersist: true,
}

// sessionGiveUp is how long a turn report is retried before it is given up:
// the turn is persisted whatever happens to its report.
const sessionGiveUp = 60 * time.Second

// resumeID is the conversation a launch resumes: set only for a later turn of
// a session.
func (r *Run) resumeID() string {
	if r.session == nil || r.session.turn < 2 {
		return ""
	}
	return r.session.id
}

// markSessionStart notes when the first turn's run phase began.
func (r *Run) markSessionStart() {
	if r.cfg.Session == nil {
		return
	}
	if r.session == nil {
		r.session = &sessionState{turn: 1}
	}
	if r.session.started.IsZero() {
		r.session.started = r.clock()
	}
}

// converse is everything between turn 1's persist phase and finalize.
func (r *Run) converse(ctx context.Context, steps []step) {
	r.markSessionStart()
	s := r.session
	if r.resumed {
		// An earlier attempt answered turn 1 and reported it; this one did
		// not call the model and has no answer of its own to report.
		s.end = runv1.SessionEndLost
		return
	}
	r.closeTurn(ctx)
	if r.cfg.Attempt > 1 {
		// A session is not reopened on a new attempt: the transcript was on
		// the pod that died. The turn this attempt redid is reported above;
		// the conversation ends here (§14a).
		s.end = runv1.SessionEndLost
		return
	}

	for s.end == "" {
		msgs, closed := r.awaitMessages(ctx)
		switch {
		case ctx.Err() != nil:
			// Cancellation or eviction while waiting: section 14's shutdown
			// takes it from here.
			s.end = runv1.SessionEndClosed
			return
		case closed:
			s.end = runv1.SessionEndClosed
			return
		case len(msgs) == 0:
			// awaitMessages returned for the idle or the lifetime clock and set
			// the reason.
			return
		}

		s.turn++
		r.prompt = turnPrompt(msgs)
		consumed := msgs[len(msgs)-1].Seq
		r.logf("session turn %d answers messages %d to %d", s.turn, msgs[0].Seq, consumed)
		r.runTurn(ctx, steps)
		s.consumed = consumed
		r.closeTurn(ctx)
	}
}

// runTurn is one later turn: the turn phases, with nothing reported as a phase — phase reports and the checkpoint are
// turn 1's (§14a), and phaseTimings stays a record of the pipeline rather than
// growing by four entries a turn.
func (r *Run) runTurn(ctx context.Context, steps []step) {
	r.failure = nil
	r.agent = AgentResult{}
	r.summary = ""
	r.payload = nil
	r.envelope = nil
	r.artifacts = nil
	_ = os.Remove(r.layout.Turn)

	for _, st := range steps {
		if !turnPhases[st.phase] {
			continue
		}
		if err := r.runStep(ctx, st); err != nil && !errors.Is(err, errSkip) {
			f := classify(err, st.defaultCode)
			if f.Phase == "" {
				f.Phase = st.phase
			}
			r.errorf("turn %d: phase %s failed: %s (%s, exit %d)",
				r.session.turn, st.phase, f.Message(), f.Reason, f.Code)
			if r.failure == nil {
				r.failure = f
			}
		}
	}
}

// closeTurn reports the turn just finished, adds its usage, and decides
// whether the session goes on.
func (r *Run) closeTurn(ctx context.Context) {
	s := r.session
	if r.agent.SessionID != "" {
		s.id = r.agent.SessionID
	}
	addUsage(&s.usage, r.agent.Usage)

	reply := r.turnReply()
	report := runv1.TurnReport{
		RunID: r.cfg.RunID, Attempt: r.cfg.Attempt, Turn: int32(s.turn),
		ConsumedSeq: s.consumed, ExitCode: r.exitCodeSoFar(), Reply: reply,
		Usage: r.agent.Usage, FinishedAt: r.clock().UTC(),
	}
	if r.failure != nil {
		report.Reason = r.failure.Reason
	}
	r.postTurn(ctx, report)

	switch {
	case r.failure != nil && (r.failure.Code == runv1.ExitStorage || r.failure.Code == runv1.ExitConfig):
		// The next turn would meet the same failure with the model paid for.
		s.end = runv1.SessionEndLost
	case s.id == "":
		r.logf("turn %d reported no conversation id; the session cannot be resumed", s.turn)
		s.end = runv1.SessionEndLost
	case reply.State == runv1.TurnDone:
		s.end = runv1.SessionEndDone
	case s.turn >= r.cfg.Session.MaxTurns:
		s.end = runv1.SessionEndTurns
	case !r.clock().Before(s.started.Add(r.cfg.Session.MaxLifetime)):
		s.end = runv1.SessionEndLifetime
	}
}

// awaitMessages long-polls the controller until messages arrive, the session
// is closed, or a clock runs out — the idle one from now, or the lifetime. A
// poll that fails is retried with backoff inside the window: the controller
// being unreachable for a while is not the session's end, only the clock is.
func (r *Run) awaitMessages(ctx context.Context) ([]runv1.SessionMessage, bool) {
	s := r.session
	idle := r.clock().Add(r.cfg.Session.Idle)
	lifetime := s.started.Add(r.cfg.Session.MaxLifetime)
	backoff := time.Second
	for {
		now := r.clock()
		switch {
		case !now.Before(lifetime):
			s.end = runv1.SessionEndLifetime
			return nil, false
		case !now.Before(idle):
			s.end = runv1.SessionEndIdle
			return nil, false
		}
		wait := min(idle.Sub(now), lifetime.Sub(now), runv1.MaxMessagesWaitSeconds*time.Second)
		resp, err := r.callback.Messages(ctx, s.consumed, wait)
		if ctx.Err() != nil {
			return nil, false
		}
		if err != nil {
			r.logf("polling for messages: %v; retrying in %s", err, backoff)
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return nil, false
			}
			backoff = min(backoff*2, 15*time.Second)
			continue
		}
		backoff = time.Second
		var fresh []runv1.SessionMessage
		for _, m := range resp.Messages {
			if m.Seq > s.consumed {
				fresh = append(fresh, m)
			}
		}
		if resp.Close {
			return nil, true
		}
		if len(fresh) > 0 {
			return fresh, false
		}
	}
}

// turnPrompt is a later turn's prompt: the messages it takes, oldest first,
// as the person wrote them.
func turnPrompt(msgs []runv1.SessionMessage) []byte {
	var b strings.Builder
	for _, m := range msgs {
		fmt.Fprintf(&b, "--- message %d ---\n%s\n\n", m.Seq, strings.TrimRight(m.Text, "\n"))
	}
	return []byte(b.String())
}

// turnFile is what the agent may leave in /workspace/.haliphron/turn.json.
type turnFile struct {
	State     runv1.TurnState      `json:"state"`
	Questions []runv1.TurnQuestion `json:"questions"`
}

// turnReply is the turn's answer: the CLI's final message, redacted and
// bounded, with what the agent said in turn.json. A turn.json that does not
// parse, or breaks a limit, is logged and ignored, never the turn's failure.
func (r *Run) turnReply() runv1.TurnReply {
	reply := runv1.TurnReply{
		Text:  truncateUTF8(r.redactor.String(r.agent.Text), runv1.MaxReplyBytes),
		State: runv1.TurnNeedsInput,
	}
	raw, err := readCapped(r.layout.Turn, runv1.MaxReplyBytes)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return reply
	case err != nil:
		r.logf("ignoring %s: %v", r.layout.Turn, err)
		return reply
	}
	var tf turnFile
	if err := json.Unmarshal(raw, &tf); err != nil {
		r.logf("ignoring %s: it is not the object §14a describes: %v", r.layout.Turn, err)
		return reply
	}
	candidate := reply
	if tf.State != "" {
		candidate.State = tf.State
	}
	for _, q := range tf.Questions {
		q.ID = r.redactor.String(q.ID)
		q.Text = r.redactor.String(q.Text)
		for i, o := range q.Options {
			q.Options[i] = r.redactor.String(o)
		}
		candidate.Questions = append(candidate.Questions, q)
	}
	probe := runv1.TurnReport{Turn: 1, Reply: candidate}
	if err := probe.Validate(); err != nil {
		r.logf("ignoring %s: %v", r.layout.Turn, err)
		return reply
	}
	return candidate
}

// postTurn delivers a turn report to the controller, retried like the
// completion and then given up: the turn is durable already.
func (r *Run) postTurn(ctx context.Context, report runv1.TurnReport) {
	if r.callback == nil {
		return
	}
	body, err := json.Marshal(report)
	if err != nil {
		r.errorf("encoding turn %d: %v", report.Turn, err)
		return
	}
	deadline := r.clock().Add(sessionGiveUp)
	wait := 500 * time.Millisecond
	for try := 1; ; try++ {
		status, err := r.callback.Turn(ctx, report, body)
		switch {
		case err == nil && status < 300:
			return
		case status == http.StatusBadRequest || status == http.StatusConflict:
			r.errorf("the controller refused turn %d with %d; it is persisted and the session goes on",
				report.Turn, status)
			return
		}
		if try >= 5 || !r.clock().Add(wait).Before(deadline) || ctx.Err() != nil {
			r.errorf("turn %d was not delivered (%v, status %d); it is persisted and the session goes on",
				report.Turn, err, status)
			return
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
		}
		wait *= 2
	}
}

// Messages long-polls the controller for the session's messages above after.
func (c *Callback) Messages(ctx context.Context, after int64, wait time.Duration) (runv1.MessagesResponse, error) {
	q := url.Values{
		runv1.QueryRunID: {string(c.runID)},
		runv1.QueryAfter: {strconv.FormatInt(after, 10)},
		runv1.QueryWait:  {strconv.Itoa(int(wait / time.Second))},
	}
	// The poll's own deadline is the wait plus room for the answer, on the
	// streaming client: the short client's 30 seconds would cut a wait of 30.
	poll, cancel := context.WithTimeout(ctx, wait+15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(poll, http.MethodGet,
		c.base+runv1.CallbackPathMessages+"?"+q.Encode(), nil)
	if err != nil {
		return runv1.MessagesResponse{}, err
	}
	c.authorise(req, "")
	resp, err := c.stream.Do(req)
	if err != nil {
		return runv1.MessagesResponse{}, errorf("%s", c.redactor.String(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, (runv1.MaxMessagesPerFetch+1)*(runv1.MaxMessageBytes+512)))
	if err != nil {
		return runv1.MessagesResponse{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return runv1.MessagesResponse{}, errorf("the controller answered %d: %s", resp.StatusCode, summarise(body))
	}
	var out runv1.MessagesResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return runv1.MessagesResponse{}, errorf("the controller's messages do not parse: %v", err)
	}
	return out, nil
}

// Turn posts one turn report and returns the controller's status.
func (c *Callback) Turn(ctx context.Context, report runv1.TurnReport, body []byte) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.base+runv1.CallbackPathTurns, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	c.authorise(req, "application/json")
	req.Header.Set("Idempotency-Key", fmt.Sprintf("%s/%d/%d", report.RunID, report.Attempt, report.Turn))
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, errorf("%s", c.redactor.String(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	return resp.StatusCode, nil
}

// sessionSummary is the completion report's session part.
func (r *Run) sessionSummary() *runv1.SessionSummary {
	if r.cfg.Session == nil {
		return nil
	}
	if r.session == nil {
		// The pipeline never reached the first turn's end: no turn, and the
		// session never opened.
		return &runv1.SessionSummary{Turns: 0, EndReason: runv1.SessionEndLost}
	}
	end := r.session.end
	if end == "" {
		end = runv1.SessionEndLost
	}
	return &runv1.SessionSummary{Turns: int32(r.session.turn), EndReason: end}
}

// sessionPrompt is the system prompt's paragraph for a run with a session.
func sessionPrompt(turnPath string) string {
	return "You are in a session with a person. Your final message of each turn is shown to them as your " +
		"answer, and they can reply; their reply starts your next turn, in this same conversation and " +
		"working tree. Ask when something is unclear rather than guess. To say how you left the turn, " +
		fmt.Sprintf("write %s as {\"state\": \"needsInput\" or \"done\", \"questions\": ", turnPath) +
		"[{\"id\": \"...\", \"text\": \"...\", \"options\": [\"...\"]}]}: needsInput when you wait for " +
		"the person, with the questions they should answer; done when the work is finished and the " +
		"session can end.\n"
}

// runningTotals names the amounts a CLI counts from the start of the
// conversation, in a launch that resumes it as well: claude-code its cost,
// codex its tokens (§14a).
type runningTotals struct {
	Cost, Tokens bool
}

// ownUsage turns the CLI's running totals into what this launch added to them,
// so that a turn's usage is its own and the session's is the sum of its turns'.
//
// A total of zero says nothing and leaves the last one standing. So does a turn
// killed before the CLI printed or recorded one: what it spent, if the CLI kept
// it, shows in the next turn's. A total lower than the last one is a count that
// started over, and is this launch's whole.
func (r *Run) ownUsage() {
	if r.session == nil {
		return
	}
	u, last := r.agent.Usage, &r.session.counted
	if r.agent.Running.Cost {
		if total, ok := parseMoney(u.TotalCostUSD); ok && total.Sign() > 0 {
			if before, ok := parseMoney(last.TotalCostUSD); ok && total.Cmp(before) >= 0 {
				u.TotalCostUSD, last.TotalCostUSD = formatMoney(new(big.Rat).Sub(total, before)), u.TotalCostUSD
			} else {
				last.TotalCostUSD = u.TotalCostUSD
			}
		}
	}
	if r.agent.Running.Tokens && (u.InputTokens > 0 || u.OutputTokens > 0) {
		total := *u
		if u.InputTokens >= last.InputTokens && u.OutputTokens >= last.OutputTokens &&
			u.CacheReadTokens >= last.CacheReadTokens && u.CacheWriteTokens >= last.CacheWriteTokens {
			u.InputTokens -= last.InputTokens
			u.OutputTokens -= last.OutputTokens
			u.CacheReadTokens -= last.CacheReadTokens
			u.CacheWriteTokens -= last.CacheWriteTokens
		}
		last.InputTokens, last.OutputTokens = total.InputTokens, total.OutputTokens
		last.CacheReadTokens, last.CacheWriteTokens = total.CacheReadTokens, total.CacheWriteTokens
	}
}

// addUsage adds one turn's usage to the session's sum.
func addUsage(sum *runv1.Usage, u *runv1.Usage) {
	if u == nil {
		return
	}
	sum.DurationMs += u.DurationMs
	sum.NumTurns += u.NumTurns
	sum.InputTokens += u.InputTokens
	sum.OutputTokens += u.OutputTokens
	sum.CacheReadTokens += u.CacheReadTokens
	sum.CacheWriteTokens += u.CacheWriteTokens
	sum.TotalCostUSD = addMoney(sum.TotalCostUSD, u.TotalCostUSD)
	if u.SessionID != "" {
		sum.SessionID = u.SessionID
	}
	// A reading, not an amount: the latest one stands.
	if len(u.RateLimits) > 0 {
		sum.RateLimits = u.RateLimits
	}
}

// addMoney adds two decimal amounts exactly: a float would drift across a
// session's turns, and the sum is what the run is charged.
func addMoney(a, b runv1.MoneyUSD) runv1.MoneyUSD {
	if b == "" {
		return a
	}
	if a == "" {
		return b
	}
	x, ok1 := parseMoney(a)
	y, ok2 := parseMoney(b)
	if !ok1 || !ok2 {
		return a
	}
	return formatMoney(new(big.Rat).Add(x, y))
}

func parseMoney(m runv1.MoneyUSD) (*big.Rat, bool) { return new(big.Rat).SetString(string(m)) }

func formatMoney(v *big.Rat) runv1.MoneyUSD {
	return runv1.MoneyUSD(strings.TrimRight(strings.TrimRight(v.FloatString(6), "0"), "."))
}

// truncateUTF8 cuts s to at most n bytes without splitting a character.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
