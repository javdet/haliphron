package mcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/restapi"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// Sessions over MCP: the same three operations as REST, for a person's agent
// connecting from outside. A run's own token sees none of them: a person
// steers a session, and an agent that could write into another run's session
// would be how a prompt injection travels from one agent to the next.

// sessionSchema is run_agent's session argument.
var sessionSchema = map[string]any{
	"description": "For a role that keeps a session: false for a one-shot run, or bounds below the role's. " +
		"Omit for the role's own session.",
	"oneOf": []any{
		map[string]any{"type": "boolean"},
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"idle_timeout_seconds": map[string]any{"type": "integer", "minimum": runv1.MinSessionIdleSeconds},
				"max_lifetime_seconds": map[string]any{"type": "integer", "minimum": runv1.MinSessionLifetimeSeconds},
				"max_turns":            map[string]any{"type": "integer", "minimum": runv1.MinSessionTurns},
			},
			"additionalProperties": false,
		},
	},
}

func sessionToolDefinitions(c Caller) []tool {
	if c.Parent != nil {
		return nil
	}
	var out []tool
	if c.Token.Allows(store.ScopeRunsWrite) {
		out = append(out, tool{
			Name:  "send_message",
			Title: "Send a message to a run's session",
			Description: "Continue the conversation with the agent of a run whose role keeps a session. " +
				"The agent answers in its next turn; read the answer with get_messages. " +
				"Messages sent while the agent works are answered together in the turn after.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"run_id": map[string]any{"type": "string"},
					"text": map[string]any{"type": "string",
						"description": "The message, as the agent will read it. Answers to the agent's questions go here."},
				},
				"required": []string{"run_id", "text"},
			},
		}, tool{
			Name:  "close_session",
			Title: "Close a run's session",
			Description: "End a run's session now instead of when it falls idle. A turn under way finishes first; " +
				"the run then ends and frees its slot.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"run_id": map[string]any{"type": "string"}},
				"required":   []string{"run_id"},
			},
		})
	}
	if c.Token.Allows(store.ScopeRunsRead) {
		out = append(out, tool{
			Name:  "get_messages",
			Title: "Read a run's session",
			Description: "The conversation of a run's session after the prompt: the person's messages and the agent's " +
				"answers, oldest first, with the session's state and the agent's latest progress line. Pass the last message_id you have as after, " +
				"and wait_seconds to wait for the agent's next answer.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"run_id": map[string]any{"type": "string"},
					"after":  map[string]any{"type": "string", "description": "A message_id; only later messages are returned."},
					"wait_seconds": map[string]any{"type": "integer", "minimum": 0,
						"maximum":     int(app.MaxMessagesWait / time.Second),
						"description": "Wait this long for a message after `after` to arrive, or the session to end."},
				},
				"required": []string{"run_id"},
			},
		})
	}
	return out
}

type sessionArgs struct {
	RunID       string `json:"run_id"`
	Text        string `json:"text,omitempty"`
	After       string `json:"after,omitempty"`
	WaitSeconds int    `json:"wait_seconds,omitempty"`
}

func (s *Server) readSessionArgs(c Caller, raw json.RawMessage, scope string) (sessionArgs, *toolResult, *rpcError) {
	var args sessionArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return args, nil, &rpcError{Code: codeInvalidParams, Message: "arguments could not be read"}
	}
	if c.Parent != nil {
		res := failed("a person writes to a session; a run's own token cannot")
		return args, &res, nil
	}
	if !c.Token.Allows(scope) {
		res := failed("this token does not carry " + scope)
		return args, &res, nil
	}
	if !run.ValidULID(runv1.ULID(args.RunID)) {
		res := failed("run_id is not an identifier this system issues")
		return args, &res, nil
	}
	return args, nil, nil
}

func (s *Server) sendMessage(r *http.Request, c Caller, raw json.RawMessage) (any, *rpcError) {
	args, refused, rpcErr := s.readSessionArgs(c, raw, store.ScopeRunsWrite)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if refused != nil {
		return *refused, nil
	}
	m, err := s.app.SendMessage(r.Context(), runv1.ULID(args.RunID), args.Text, c.Name(), c.Via(), c.Access())
	if err != nil {
		return sessionError(err), nil
	}
	return ok(fmt.Sprintf("message %d sent to the session of run %s; read the answer with get_messages after %s",
		m.Seq, args.RunID, m.ID), restapi.MessageView(m)), nil
}

func (s *Server) getMessages(r *http.Request, c Caller, raw json.RawMessage) (any, *rpcError) {
	args, refused, rpcErr := s.readSessionArgs(c, raw, store.ScopeRunsRead)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if refused != nil {
		return *refused, nil
	}
	conv, err := s.app.Messages(r.Context(), runv1.ULID(args.RunID), runv1.ULID(args.After),
		time.Duration(args.WaitSeconds)*time.Second, c.Access())
	if err != nil {
		return sessionError(err), nil
	}
	view := restapi.ConversationView(conv)
	return ok(conversationText(conv), view), nil
}

func (s *Server) closeSession(r *http.Request, c Caller, raw json.RawMessage) (any, *rpcError) {
	args, refused, rpcErr := s.readSessionArgs(c, raw, store.ScopeRunsWrite)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if refused != nil {
		return *refused, nil
	}
	item, err := s.app.CloseSession(r.Context(), runv1.ULID(args.RunID), c.Name(), c.Via(), c.Access())
	if err != nil {
		return sessionError(err), nil
	}
	return ok(fmt.Sprintf("the session of run %s will close after any turn under way", args.RunID),
		restapi.RunView(item)), nil
}

// conversationText renders a page of a session for a model: each message, the
// agent's questions spelled out, and where the session stands.
func conversationText(conv app.Conversation) string {
	var b strings.Builder
	if conv.Run.Session == nil {
		return fmt.Sprintf("run %s has no session", conv.Run.ID)
	}
	for _, m := range conv.Messages {
		switch m.Author {
		case store.AuthorPerson:
			fmt.Fprintf(&b, "[%s] person, message %d (%s):\n%s\n\n", m.ID, m.Seq, m.State, m.Text)
		default:
			fmt.Fprintf(&b, "[%s] agent, turn %d (%s):\n%s\n", m.ID, m.Turn, m.ReplyState, m.Text)
			for i, q := range m.Questions {
				fmt.Fprintf(&b, "  question %d: %s\n", i+1, q.Text)
				for _, o := range q.Options {
					fmt.Fprintf(&b, "    - %s\n", o)
				}
			}
			b.WriteString("\n")
		}
	}
	if len(conv.Messages) == 0 {
		b.WriteString("no new messages\n\n")
	}
	fmt.Fprintf(&b, "run %s is %s; session turn %d", conv.Run.ID, conv.Run.ReportedStatus(), conv.Run.Session.Turn)
	if progress := progressText(conv.Run); progress != "" {
		b.WriteString("\n" + progress)
	}
	return b.String()
}

func sessionError(err error) toolResult {
	var pending *store.TooManyPendingError
	switch {
	case errorsIs(err, app.ErrSessionFromAgent):
		return failed("a person writes to a session; a run's own token cannot")
	case errorsIs(err, store.ErrSessionNotOpen):
		return failed("that run has no session that can take this: it has none, has ended, or is closing")
	case errorsAs(err, &pending):
		return failed(fmt.Sprintf("the session already holds %d unanswered messages; wait for the agent's answer",
			pending.Limit))
	}
	return toolError(err)
}
