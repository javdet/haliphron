package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// Sessions: a person's messages to a run that keeps its pod, and the agent's
// answers (architecture §12.5, Cluster API §10a). Every rule is here, for the
// REST and the MCP path alike; the listeners only translate.

// MaxPendingMessages is how many of a person's messages a session may hold
// unanswered. A turn takes them all at once, so more would only make one
// enormous prompt; fewer would refuse a person correcting themselves twice.
const MaxPendingMessages = 10

// MaxMessagesWait bounds how long a read of a session's messages may wait for
// a new one. Below the read timeouts of the proxies in front of the API, and
// below the tool-call timeouts of the MCP clients that call get_messages.
const MaxMessagesWait = 25 * time.Second

// ErrSessionFromAgent refuses a run's own token. A person steers a session; an
// agent that could write into another run's session would be a channel for a
// prompt injection to travel from one agent to the next.
var ErrSessionFromAgent = errors.New("app: a run's own token cannot write to a session")

// ErrSessionNotOpen is a message or a close for a run whose session cannot take
// one: the run has no session, has ended, or is closing.
var ErrSessionNotOpen = store.ErrSessionNotOpen

// SessionCommands are the session's commands for a run in the responses that
// carry commands: messages while a message is unanswered, closeSession while a
// close is requested. Functions of the row, like cancel; nothing queues them.
func sessionCommands(runID runv1.ULID, epoch, userSeq, answeredSeq int64, closeAt *time.Time) []clusterv1.Command {
	var out []clusterv1.Command
	if userSeq > answeredSeq {
		out = append(out, clusterv1.Command{
			Type: clusterv1.CommandMessages, RunID: runID, Epoch: epoch, Seq: userSeq,
		})
	}
	if closeAt != nil {
		at := *closeAt
		out = append(out, clusterv1.Command{
			Type: clusterv1.CommandCloseSession, RunID: runID, Epoch: epoch, IssuedAt: &at,
		})
	}
	return out
}

// sessionSeconds is how much longer a run with this session may work than its
// timeout alone.
func sessionSeconds(sess *store.RunSession) int32 {
	if sess == nil {
		return 0
	}
	return sess.Spec.MaxLifetimeSeconds
}

func validSessionState(st runv1.SessionState) bool {
	switch st {
	case runv1.SessionWorking, runv1.SessionAwaiting, runv1.SessionClosing:
		return true
	}
	return false
}

// SendMessage hands a person's message to a run's session. via is the
// caller's transport, "agent" for a run's own token, which is refused.
func (s *Service) SendMessage(ctx context.Context, id runv1.ULID, text, by, via string,
	access Access) (store.Message, error) {
	if via == "agent" {
		return store.Message{}, ErrSessionFromAgent
	}
	if err := validateMessage(text); err != nil {
		return store.Message{}, err
	}
	if _, err := s.Run(ctx, id, access); err != nil {
		return store.Message{}, err
	}
	m, err := s.store.AppendMessage(ctx, id, text, by, MaxPendingMessages)
	if err != nil {
		return store.Message{}, err
	}
	// The text is never logged: it is what a person wrote to an agent.
	s.log.Info("message to a session", "run", id, "seq", m.Seq, "bytes", len(text), "by", by)
	return m, nil
}

func validateMessage(text string) error {
	switch {
	case strings.TrimSpace(text) == "":
		return &run.InvalidRequestError{Field: "text", Detail: "a message has text"}
	case len(text) > runv1.MaxMessageBytes:
		return &run.InvalidRequestError{Field: "text",
			Detail: fmt.Sprintf("%d bytes is over the %d-byte limit of a message", len(text), runv1.MaxMessageBytes)}
	case !utf8.ValidString(text):
		return &run.InvalidRequestError{Field: "text", Detail: "a message is UTF-8"}
	}
	return nil
}

// Conversation is a page of a session's messages and the run they belong to.
type Conversation struct {
	Run      store.Run
	Messages []store.Message
}

// Messages lists a run's session after the message `after` (empty for the
// start). With a wait, a read that would return nothing waits up to it for a
// message to arrive or for the run to end, whichever comes first.
func (s *Service) Messages(ctx context.Context, id, after runv1.ULID, wait time.Duration,
	access Access) (Conversation, error) {
	if after != "" && !run.ValidULID(after) {
		return Conversation{}, &run.InvalidRequestError{Field: "after", Detail: "is not a message id"}
	}
	if wait > MaxMessagesWait {
		wait = MaxMessagesWait
	}
	deadline := time.Now().Add(wait)
	for {
		r, err := s.Run(ctx, id, access)
		if err != nil {
			return Conversation{}, err
		}
		msgs, err := s.store.Messages(ctx, id, after, 200)
		if err != nil {
			return Conversation{}, err
		}
		if len(msgs) > 0 || r.Session == nil || isEnded(r) || !time.Now().Before(deadline) {
			return Conversation{Run: r, Messages: msgs}, nil
		}
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return Conversation{Run: r}, ctx.Err()
		}
	}
}

func isEnded(r store.Run) bool {
	return r.ObservedPhase.IsTerminal() || r.Status == clusterv1.StatusSucceeded ||
		r.Status == clusterv1.StatusFailed || r.Status == clusterv1.StatusTimedOut ||
		r.Status == clusterv1.StatusCancelled
}

// CloseSession asks a run's session to take no more turns. The run ends once a
// turn under way is done, with reason SessionClosed.
func (s *Service) CloseSession(ctx context.Context, id runv1.ULID, by, via string, access Access) (store.Run, error) {
	if via == "agent" {
		return store.Run{}, ErrSessionFromAgent
	}
	if _, err := s.Run(ctx, id, access); err != nil {
		return store.Run{}, err
	}
	if err := s.store.RequestSessionClose(ctx, id, by); err != nil {
		return store.Run{}, err
	}
	s.log.Info("session close requested", "run", id, "by", by)
	return s.store.RunByID(ctx, id)
}

// LeaseMessages is the controller's read of a session's messages above after.
func (s *Service) LeaseMessages(ctx context.Context, cluster store.Cluster, runID runv1.ULID,
	epoch, after int64) (clusterv1.LeaseMessagesResponse, error) {
	if after < 0 {
		after = 0
	}
	msgs, err := s.store.FetchMessages(ctx, runID, cluster.ID, epoch, after, runv1.MaxMessagesPerFetch)
	if err != nil {
		return clusterv1.LeaseMessagesResponse{}, s.problemFor(runID, err)
	}
	if msgs == nil {
		msgs = []runv1.SessionMessage{}
	}
	return clusterv1.LeaseMessagesResponse{RunID: runID, Messages: msgs}, nil
}

// IngestTurn records one finished turn the controller relayed.
func (s *Service) IngestTurn(ctx context.Context, cluster store.Cluster,
	req clusterv1.TurnIngestRequest) (clusterv1.TurnIngestResponse, error) {
	if req.Turn.RunID != "" && req.Turn.RunID != req.RunID {
		return clusterv1.TurnIngestResponse{}, &clusterv1.Problem{
			Title: "turn does not match its envelope", Status: 400,
			Detail: "turn.runID names a different run",
			Code:   clusterv1.CodeInvalidRequest, Action: clusterv1.ActionFatal, RunID: req.RunID,
		}
	}
	if req.Turn.Attempt != 0 && req.Turn.Attempt != req.Attempt {
		return clusterv1.TurnIngestResponse{}, &clusterv1.Problem{
			Title: "turn does not match its envelope", Status: 400,
			Detail: "turn.attempt names a different attempt",
			Code:   clusterv1.CodeInvalidRequest, Action: clusterv1.ActionFatal, RunID: req.RunID,
		}
	}
	if err := req.Turn.Validate(); err != nil {
		// The pod's word, refused rather than trimmed: a reply cut to fit is
		// an answer the person reads as whole.
		return clusterv1.TurnIngestResponse{}, &clusterv1.Problem{
			Title: "invalid turn report", Status: 400, Detail: err.Error(),
			Code: clusterv1.CodeInvalidRequest, Action: clusterv1.ActionFatal, RunID: req.RunID,
		}
	}
	dup, err := s.store.RecordTurn(ctx, req.RunID, cluster.ID, req.Epoch, req.Turn)
	if err != nil {
		return clusterv1.TurnIngestResponse{}, s.problemFor(req.RunID, err)
	}
	if !dup {
		s.log.Info("session turn recorded", "run", req.RunID, "cluster", cluster.ID,
			"turn", req.Turn.Turn, "answered", req.Turn.ConsumedSeq, "state", req.Turn.Reply.State,
			"exit_code", req.Turn.ExitCode)
	}
	cmds, err := s.commandsFor(ctx, req.RunID)
	if err != nil {
		return clusterv1.TurnIngestResponse{}, err
	}
	return clusterv1.TurnIngestResponse{RunID: req.RunID, Duplicate: dup, Commands: cmds}, nil
}

// knownEndReason keeps a completion's session summary to the reasons the
// schema has: the pod is the least trusted component, and an unknown value
// would fail the whole completion at the column's CHECK.
func knownEndReason(r runv1.SessionEndReason) bool {
	for _, k := range runv1.SessionEndReasons {
		if r == k {
			return true
		}
	}
	return false
}
