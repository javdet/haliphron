package restapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// Sessions over REST: a person's messages to a run that keeps its pod, the
// agent's answers, and closing it (architecture §12.5). The rules are app's.

// SessionField is a request's session: false turns off the role's session for
// this run, an object narrows it, and true or absent leave it as the role has
// it.
type SessionField struct {
	Off                bool  `json:"-"`
	IdleTimeoutSeconds int32 `json:"idle_timeout_seconds,omitempty"`
	MaxLifetimeSeconds int32 `json:"max_lifetime_seconds,omitempty"`
	MaxTurns           int32 `json:"max_turns,omitempty"`
}

func (f *SessionField) UnmarshalJSON(b []byte) error {
	trimmed := bytes.TrimSpace(b)
	if bytes.Equal(trimmed, []byte("true")) || bytes.Equal(trimmed, []byte("false")) {
		*f = SessionField{Off: bytes.Equal(trimmed, []byte("false"))}
		return nil
	}
	type plain SessionField
	var p plain
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return &run.InvalidRequestError{Field: "session",
			Detail: "is false, true, or an object of idle_timeout_seconds, max_lifetime_seconds and max_turns"}
	}
	*f = SessionField(p)
	return nil
}

func (f SessionField) MarshalJSON() ([]byte, error) {
	if f.Off {
		return []byte("false"), nil
	}
	type plain SessionField
	return json.Marshal(plain(f))
}

func (f *SessionField) Request() *run.SessionRequest {
	if f == nil {
		return nil
	}
	return &run.SessionRequest{Off: f.Off, IdleTimeoutSeconds: f.IdleTimeoutSeconds,
		MaxLifetimeSeconds: f.MaxLifetimeSeconds, MaxTurns: f.MaxTurns}
}

func sessionFieldOf(r *run.SessionRequest) *SessionField {
	if r == nil {
		return nil
	}
	return &SessionField{Off: r.Off, IdleTimeoutSeconds: r.IdleTimeoutSeconds,
		MaxLifetimeSeconds: r.MaxLifetimeSeconds, MaxTurns: r.MaxTurns}
}

// sessionView is a run's session in the run object.
type sessionView struct {
	// State is starting (the first turn has not been reported), working,
	// awaiting (the agent answered and waits for the person), closing, or
	// ended.
	State              string     `json:"state"`
	Turn               int32      `json:"turn"`
	UnansweredMessages int64      `json:"unanswered_messages"`
	IdleTimeoutSeconds int32      `json:"idle_timeout_seconds"`
	MaxLifetimeSeconds int32      `json:"max_lifetime_seconds"`
	MaxTurns           int32      `json:"max_turns"`
	EndReason          string     `json:"end_reason,omitempty"`
	CloseRequestedAt   *time.Time `json:"close_requested_at,omitempty"`
}

func sessionViewOf(r store.Run) *sessionView {
	sess := r.Session
	if sess == nil {
		return nil
	}
	v := &sessionView{
		State:              string(sess.State),
		Turn:               sess.Turn,
		UnansweredMessages: sess.UserSeq - sess.AnsweredSeq,
		IdleTimeoutSeconds: sess.Spec.IdleTimeoutSeconds,
		MaxLifetimeSeconds: sess.Spec.MaxLifetimeSeconds,
		MaxTurns:           sess.Spec.MaxTurns,
		EndReason:          string(sess.EndReason),
		CloseRequestedAt:   sess.CloseRequestedAt,
	}
	switch r.Status {
	case clusterv1.StatusSucceeded, clusterv1.StatusFailed, clusterv1.StatusTimedOut, clusterv1.StatusCancelled:
		v.State = "ended"
	default:
		switch {
		case sess.EndReason != "":
			v.State = "ended"
		case sess.CloseRequestedAt != nil:
			v.State = string(runv1.SessionClosing)
		case v.State == "":
			v.State = "starting"
		}
	}
	if v.UnansweredMessages < 0 {
		v.UnansweredMessages = 0
	}
	return v
}

// messageView is one message of a session.
type messageView struct {
	MessageID   runv1.ULID           `json:"message_id"`
	Author      string               `json:"author"`
	Seq         int64                `json:"seq,omitempty"`
	Turn        int32                `json:"turn,omitempty"`
	Text        string               `json:"text"`
	State       string               `json:"state,omitempty"`
	ReplyState  string               `json:"reply_state,omitempty"`
	Questions   []runv1.TurnQuestion `json:"questions,omitempty"`
	ExitCode    *int32               `json:"exit_code,omitempty"`
	CreatedBy   string               `json:"created_by"`
	CreatedAt   time.Time            `json:"created_at"`
	DeliveredAt *time.Time           `json:"delivered_at,omitempty"`
	AnsweredAt  *time.Time           `json:"answered_at,omitempty"`
}

// MessageView renders a message; exported for the MCP listener.
func MessageView(m store.Message) messageView {
	return messageView{
		MessageID: m.ID, Author: m.Author, Seq: m.Seq, Turn: m.Turn, Text: m.Text, State: m.State,
		ReplyState: string(m.ReplyState), Questions: m.Questions, ExitCode: m.ExitCode,
		CreatedBy: m.CreatedBy, CreatedAt: m.CreatedAt, DeliveredAt: m.DeliveredAt, AnsweredAt: m.AnsweredAt,
	}
}

// conversationView answers a read of a session's messages.
type conversationView struct {
	RunID    runv1.ULID    `json:"run_id"`
	Status   string        `json:"status"`
	Session  *sessionView  `json:"session"`
	Progress *progressView `json:"progress,omitempty"`
	Messages []messageView `json:"messages"`
}

// ConversationView renders a page of a session; exported for the MCP listener.
func ConversationView(c app.Conversation) conversationView {
	out := conversationView{RunID: c.Run.ID, Status: c.Run.ReportedStatus(), Session: sessionViewOf(c.Run),
		Progress: progressViewOf(c.Run),
		Messages: make([]messageView, 0, len(c.Messages))}
	for _, m := range c.Messages {
		out.Messages = append(out.Messages, MessageView(m))
	}
	return out
}

type messageRequest struct {
	Text string `json:"text"`
}

func (s *Server) postMessage(w http.ResponseWriter, r *http.Request, c caller) {
	var req messageRequest
	if _, ok := s.decode(w, r, &req); !ok {
		return
	}
	m, err := s.app.SendMessage(r.Context(), runv1.ULID(r.PathValue("id")), req.Text, c.Name(), c.Via(), c.Access())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusAccepted, MessageView(m))
}

func (s *Server) listMessages(w http.ResponseWriter, r *http.Request, c caller) {
	q := r.URL.Query()
	var wait time.Duration
	if raw := q.Get("wait_seconds"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			s.fail(w, http.StatusUnprocessableEntity, "invalid_request", "is a whole number of seconds", "wait_seconds")
			return
		}
		wait = time.Duration(n) * time.Second
	}
	conv, err := s.app.Messages(r.Context(), runv1.ULID(r.PathValue("id")), runv1.ULID(q.Get("after")),
		wait, c.Access())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, ConversationView(conv))
}

func (s *Server) closeSession(w http.ResponseWriter, r *http.Request, c caller) {
	item, err := s.app.CloseSession(r.Context(), runv1.ULID(r.PathValue("id")), c.Name(), c.Via(), c.Access())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusAccepted, RunView(item))
}

// failForSession maps the session's refusals, and reports whether it did.
func (s *Server) failForSession(w http.ResponseWriter, err error) bool {
	var (
		pending *store.TooManyPendingError
		limit   *store.SessionLimitError
	)
	switch {
	case errors.Is(err, app.ErrSessionFromAgent):
		s.fail(w, http.StatusForbidden, "forbidden",
			"a person writes to a session; a run's own token cannot send messages or close one", "")
	case errors.Is(err, store.ErrSessionNotOpen):
		s.fail(w, http.StatusConflict, "session_not_open",
			"this run has no session that can take this: it has none, has ended, or is closing", "")
	case errors.As(err, &pending):
		s.fail(w, http.StatusConflict, "too_many_pending",
			"the session already holds "+strconv.Itoa(pending.Limit)+
				" unanswered messages; wait for the agent's answer", "")
	case errors.As(err, &limit):
		w.Header().Set("Retry-After", "60")
		s.fail(w, http.StatusTooManyRequests, "session_limit",
			strconv.Itoa(limit.Limit)+" sessions are open, the installation's limit; "+
				"close one, or start this run with \"session\": false", "session")
	default:
		return false
	}
	return true
}
