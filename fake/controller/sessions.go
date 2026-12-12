package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"time"

	agentrunv1alpha1 "github.com/automagicops/haliphron/api/agentrun/v1alpha1"
	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Sessions (Cluster API §10a, CRD contract §10, agent runtime contract §14a).
//
// What this fake does, as the controller's half of the Cluster API:
//
//   - declares clusterv1.FeatureSessions on every poll, so a run with a session
//     is leased to it;
//   - renders the three HALIPHRON_SESSION_* variables and sizes the Job's
//     deadline for the session's lifetime (materialize.go);
//   - on `messages`, when seq is above status.session.fetchedSeq, reads
//     GET /leases/{runID}/messages under the run's epoch from fetchedSeq on,
//     keeps what it got (in memory, standing in for the volume) and raises
//     fetchedSeq in the CR's status;
//   - on `closeSession`, records the annotation
//     haliphron.io/session-close-requested-at, first one wins;
//   - relays a turn: ReportTurn takes a TurnReport as the pod would post it,
//     refuses what the controller's /turns would refuse, holds it, and forwards
//     it to POST /ingest/turns with the run's epoch until the backend answers
//     anything but a retry; status.session.forwardedTurn records what it has;
//   - reports the session's state between turns in RunObservation.session.
//
// What it does not do: there is no pod and no callback server, so nothing
// serves GET /messages or takes POST /turns. A test plays the pod instead —
// SessionMessages and SessionCloseRequested are what the poll would answer,
// ReportTurn is the pod's post, ObserveSession is the state the pod's polls and
// turns would show, and Finish with Outcome.Session is the pod's end. The
// pod-facing routes are faked by fake/controlplane, for the image.

// annotationSessionCloseRequestedAt records a received closeSession, named by
// the CRD contract's command table. api/agentrun does not define a constant for
// it yet, so the name is spelled here from the group.
const annotationSessionCloseRequestedAt = agentrunv1alpha1.GroupName + "/session-close-requested-at"

// maxFetchRounds bounds one messages command's reads. The backend returns at
// most runv1.MaxMessagesPerFetch per read and a session holds at most ten
// unanswered, so two rounds is the most a correct backend needs; the bound is
// what keeps a backend that answers the same page forever from wedging Sync.
const maxFetchRounds = 8

// features is what this fake declares on every poll: the Kubernetes
// controller's, plus sessions, which this fake carries out and the shipping
// list does not declare yet.
func features() []clusterv1.Feature {
	out := slices.Clone(clusterv1.ControllerFeatures)
	if !slices.Contains(out, clusterv1.FeatureSessions) {
		out = append(out, clusterv1.FeatureSessions)
	}
	return out
}

// sessionEnv is the session's three variables, all or none: the first being
// present is what makes the run a session to the pod.
func sessionEnv(spec runv1.RenderedRunSpec, vals map[string]string) {
	if spec.Session == nil {
		return
	}
	vals[runv1.EnvSessionIdleSeconds] = strconv.Itoa(int(spec.Session.IdleTimeoutSeconds))
	vals[runv1.EnvSessionMaxSeconds] = strconv.Itoa(int(spec.Session.MaxLifetimeSeconds))
	vals[runv1.EnvSessionMaxTurns] = strconv.Itoa(int(spec.Session.MaxTurns))
}

// sessionStatus is the CR's status.session for a run that has one.
func sessionStatus(r *runState) *agentrunv1alpha1.SessionStatus {
	if r.lease.Spec.Session == nil {
		return nil
	}
	return &agentrunv1alpha1.SessionStatus{
		State: r.sessionState, FetchedSeq: r.fetchedSeq,
		Turn: r.turn, ForwardedTurn: r.forwardedTurn,
	}
}

// sessionObservation is what a heartbeat says about a session: its state
// between turns and the highest turn the pod reported. Nothing once the run has
// ended; working until the pod said otherwise, the state before turn 1.
func sessionObservation(r *runState) *clusterv1.SessionObservation {
	if r.lease.Spec.Session == nil || r.terminal != "" {
		return nil
	}
	state := r.sessionState
	if state == "" {
		state = runv1.SessionWorking
	}
	return &clusterv1.SessionObservation{State: state, Turn: r.turn}
}

// fetchMessages acts on a messages command. A command whose seq this controller
// already holds changes nothing; so does one for a run it does not hold, a run
// without a session, or one that has ended: the pod that would take them is
// gone, and fetching would mark delivered what nobody will answer.
func (c *Controller) fetchMessages(ctx context.Context, cmd clusterv1.Command) {
	for round := 0; round < maxFetchRounds; round++ {
		c.mu.Lock()
		r, ok := c.runs[cmd.RunID]
		switch {
		case !ok || c.abandoned[cmd.RunID]:
			c.mu.Unlock()
			return
		case r.lease.Spec.Session == nil:
			c.noteLocked("messages for run=%s ignored: it has no session", cmd.RunID)
			c.mu.Unlock()
			return
		case r.terminal != "":
			c.noteLocked("messages for run=%s ignored: already %s", cmd.RunID, r.terminal)
			c.mu.Unlock()
			return
		case cmd.Seq <= r.fetchedSeq:
			c.mu.Unlock()
			return
		}
		after, epoch := r.fetchedSeq, r.epoch
		auth := c.authed()
		c.mu.Unlock()

		resp, problem, err := c.getMessages(ctx, auth, cmd.RunID, epoch, after)
		if err != nil {
			// The next command-carrying response repeats the command.
			c.note("messages of run=%s not fetched: %v", cmd.RunID, err)
			return
		}
		if problem != nil {
			_ = c.onProblem(cmd.RunID, problem)
			return
		}

		c.mu.Lock()
		r, ok = c.runs[cmd.RunID]
		if !ok || c.abandoned[cmd.RunID] || r.epoch != epoch || r.fetchedSeq != after {
			c.mu.Unlock()
			return
		}
		took := 0
		for _, m := range resp.Messages {
			// Gapless, in order: a turn answers every message up to the highest
			// it took, so a message skipped here would be answered unread.
			if m.Seq != r.fetchedSeq+1 {
				c.noteLocked("messages of run=%s: seq %d after %d, stopping", cmd.RunID, m.Seq, r.fetchedSeq)
				break
			}
			c.sessionMessages[cmd.RunID] = append(c.sessionMessages[cmd.RunID], m)
			r.fetchedSeq = m.Seq
			took++
		}
		c.updateStatus(r)
		// Counts, never the text.
		c.noteLocked("messages fetched run=%s epoch=%d count=%d fetchedSeq=%d", cmd.RunID, epoch, took, r.fetchedSeq)
		c.mu.Unlock()
		if took == 0 {
			return
		}
	}
}

// getMessages is one GET /leases/{runID}/messages.
func (c *Controller) getMessages(ctx context.Context, auth string, id runv1.ULID, epoch, after int64) (
	clusterv1.LeaseMessagesResponse, *clusterv1.Problem, error) {
	var out clusterv1.LeaseMessagesResponse
	target := c.baseURL + clusterv1.BasePath + "/leases/" + url.PathEscape(string(id)) + "/messages?" + url.Values{
		clusterv1.QueryEpoch: {strconv.FormatInt(epoch, 10)},
		runv1.QueryAfter:     {strconv.FormatInt(after, 10)},
	}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return out, nil, err
	}
	req.Header.Set(clusterv1.HeaderControllerVersion, c.version)
	req.Header.Set("Authorization", "Bearer "+auth)
	resp, err := c.http.Do(req)
	if err != nil {
		return out, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, clusterv1.MaxRequestBytes+1))
	if err != nil {
		return out, nil, err
	}
	if resp.StatusCode >= 400 {
		var p clusterv1.Problem
		if err := json.Unmarshal(raw, &p); err != nil || p.Code == "" {
			return out, nil, fmt.Errorf("messages: status %d, unparsable body", resp.StatusCode)
		}
		return out, &p, nil
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, nil, fmt.Errorf("decode messages: %w", err)
	}
	return out, nil, nil
}

// requestClose acts on a closeSession command: the annotation, once. The pod's
// next messages poll would answer close: true.
func (c *Controller) requestClose(cmd clusterv1.Command) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.runs[cmd.RunID]
	if !ok || c.abandoned[cmd.RunID] {
		return
	}
	if r.lease.Spec.Session == nil || r.terminal != "" {
		c.noteLocked("closeSession for run=%s ignored: no open session", cmd.RunID)
		return
	}
	cr, ok := c.objects.getAgentRun(agentrunv1alpha1.ObjectName(cmd.RunID))
	if !ok {
		return
	}
	if _, done := cr.Annotations[annotationSessionCloseRequestedAt]; done {
		return
	}
	at := c.now()
	if cmd.IssuedAt != nil {
		at = *cmd.IssuedAt
	}
	if cr.Annotations == nil {
		cr.Annotations = map[string]string{}
	}
	cr.Annotations[annotationSessionCloseRequestedAt] = at.UTC().Format(time.RFC3339)
	c.objects.replaceStatus(cr)
	c.noteLocked("session close recorded run=%s", cmd.RunID)
}

// ReportTurn is the pod posting a finished turn to the controller's /turns. It
// is refused as that route refuses: a run this controller does not hold or that
// has no session, a report naming another run or attempt, a report breaking a
// limit. Otherwise the turn is held — what answering 200 promises — and
// forwarded to the backend; a turn the backend could not take yet stays held,
// and the next Heartbeat or Finish forwards it again.
func (c *Controller) ReportTurn(ctx context.Context, id runv1.ULID, report runv1.TurnReport) error {
	c.mu.Lock()
	r, ok := c.runs[id]
	switch {
	case !ok || c.abandoned[id]:
		c.mu.Unlock()
		return fmt.Errorf("turn for %s: not held by this cluster", id)
	case r.lease.Spec.Session == nil:
		c.mu.Unlock()
		return fmt.Errorf("turn for %s: the run has no session", id)
	case report.RunID != id || report.Attempt != r.attempt:
		c.mu.Unlock()
		return fmt.Errorf("turn for %s: the report names run %s attempt %d", id, report.RunID, report.Attempt)
	}
	if err := report.Validate(); err != nil {
		c.mu.Unlock()
		return fmt.Errorf("turn for %s: %w", id, err)
	}
	if c.heldTurns[id] == nil {
		c.heldTurns[id] = map[int32]runv1.TurnReport{}
	}
	if _, held := c.heldTurns[id][report.Turn]; !held && report.Turn > r.forwardedTurn {
		c.heldTurns[id][report.Turn] = report
	}
	if report.Turn > r.turn {
		r.turn = report.Turn
	}
	c.updateStatus(r)
	c.noteLocked("turn held run=%s attempt=%d turn=%d", id, report.Attempt, report.Turn)
	c.mu.Unlock()

	c.forwardTurns(ctx, id)
	return nil
}

// forwardTurns sends a run's held turns, oldest first, until one cannot go yet.
func (c *Controller) forwardTurns(ctx context.Context, id runv1.ULID) {
	for {
		c.mu.Lock()
		r, ok := c.runs[id]
		held := c.heldTurns[id]
		if !ok || c.abandoned[id] || len(held) == 0 {
			c.mu.Unlock()
			return
		}
		turns := make([]int32, 0, len(held))
		for t := range held {
			turns = append(turns, t)
		}
		sort.Slice(turns, func(i, j int) bool { return turns[i] < turns[j] })
		report := held[turns[0]]
		req := clusterv1.TurnIngestRequest{
			ClusterID: c.clusterID, RunID: id, Epoch: r.epoch, Attempt: report.Attempt, Turn: report,
		}
		auth := c.authed()
		c.mu.Unlock()

		var resp clusterv1.TurnIngestResponse
		_, problem, err := c.call(ctx, "/ingest/turns", auth, req, &resp)
		if err != nil {
			c.note("turn %d of run=%s not forwarded: %v", report.Turn, id, err)
			return
		}
		if problem != nil {
			switch problem.Action {
			case clusterv1.ActionFatal:
				// A report the backend refuses for good. Held, it would be
				// sent forever; the pod is the least trusted component, and its
				// turn is persisted and pushed whatever happens to the report.
				c.mu.Lock()
				delete(c.heldTurns[id], report.Turn)
				c.noteLocked("turn %d of run=%s refused: %s; dropped", report.Turn, id, problem.Code)
				c.mu.Unlock()
				continue
			default:
				_ = c.onProblem(id, problem)
				return
			}
		}

		c.mu.Lock()
		delete(c.heldTurns[id], report.Turn)
		if r, ok := c.runs[id]; ok {
			if report.Turn > r.forwardedTurn {
				r.forwardedTurn = report.Turn
			}
			c.updateStatus(r)
		}
		c.noteLocked("turn forwarded run=%s turn=%d duplicate=%t", id, report.Turn, resp.Duplicate)
		c.mu.Unlock()
		c.applyCommands(ctx, resp.Commands)
	}
}

// forwardAllTurns sends every run's held turns.
func (c *Controller) forwardAllTurns(ctx context.Context) {
	c.mu.Lock()
	var ids []runv1.ULID
	for id, held := range c.heldTurns {
		if len(held) > 0 {
			ids = append(ids, id)
		}
	}
	c.mu.Unlock()
	sortULIDs(ids)
	for _, id := range ids {
		c.forwardTurns(ctx, id)
	}
}

// ObserveSession is the state between turns the pod's polls and posts would
// show: awaiting while it waits for a message, working during a turn, closing
// once it takes no more. The next heartbeat carries it.
func (c *Controller) ObserveSession(id runv1.ULID, state runv1.SessionState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r, ok := c.runs[id]; ok && r.lease.Spec.Session != nil {
		r.sessionState = state
		c.updateStatus(r)
	}
}

// SessionMessages is what this controller holds of a run's messages, in seq
// order: what the pod's GET /messages would be served from.
func (c *Controller) SessionMessages(id runv1.ULID) []runv1.SessionMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]runv1.SessionMessage(nil), c.sessionMessages[id]...)
}

// SessionCloseRequested is whether a closeSession was recorded for the run:
// whether the pod's next poll would answer close: true.
func (c *Controller) SessionCloseRequested(id runv1.ULID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	cr, ok := c.objects.getAgentRun(agentrunv1alpha1.ObjectName(id))
	if !ok {
		return false
	}
	_, closed := cr.Annotations[annotationSessionCloseRequestedAt]
	return closed
}

// HeldTurns is how many of a run's turns are waiting to be forwarded.
func (c *Controller) HeldTurns(id runv1.ULID) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.heldTurns[id])
}
