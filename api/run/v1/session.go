package v1

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Sessions (agent runtime contract §14a, architecture §12.5, ADR 40).
//
// A run with a session keeps its pod after the agent's first answer. Each later
// turn is the agent's CLI started again, resuming its own conversation from the
// transcript on the pod's disk, with the person's messages received since as
// its prompt. Between turns the entrypoint waits, pulling messages from its
// controller; nothing connects to the pod.
//
// "Turn" here is one run of the CLI, one answer. It is not the CLI's own notion
// of a turn, which RuntimeSpec.MaxTurns bounds inside each of these.

// SessionSpec keeps the pod for follow-up messages. Absent, the run is one-shot.
// The backend renders it from the role, narrowed by the request and bounded by
// the installation; the values that arrive here are final.
type SessionSpec struct {
	// IdleTimeoutSeconds ends the session when no message has arrived this
	// long after the last turn ended.
	// +kubebuilder:validation:Minimum=60
	// +kubebuilder:validation:Maximum=86400
	IdleTimeoutSeconds int32 `json:"idleTimeoutSeconds"`
	// MaxLifetimeSeconds is counted from the start of the first turn. No turn
	// starts after it; a turn under way when it passes finishes, within its
	// own timeout.
	// +kubebuilder:validation:Minimum=300
	// +kubebuilder:validation:Maximum=86400
	MaxLifetimeSeconds int32 `json:"maxLifetimeSeconds"`
	// MaxTurns counts turn 1. A session that has used them ends after the
	// last one.
	// +kubebuilder:validation:Minimum=2
	// +kubebuilder:validation:Maximum=1000
	MaxTurns int32 `json:"maxTurns"`
}

// The schema's bounds, which the backend's admission enforces before a spec is
// rendered. The installation's limits sit inside them.
const (
	MinSessionIdleSeconds     = 60
	MinSessionLifetimeSeconds = 300
	MaxSessionSeconds         = 86400
	MinSessionTurns           = 2
	MaxSessionTurns           = 1000
)

// Validate checks the spec against the schema's bounds.
func (s SessionSpec) Validate() error {
	switch {
	case s.IdleTimeoutSeconds < MinSessionIdleSeconds || s.IdleTimeoutSeconds > MaxSessionSeconds:
		return fmt.Errorf("idleTimeoutSeconds is %d; it is between %d and %d",
			s.IdleTimeoutSeconds, MinSessionIdleSeconds, MaxSessionSeconds)
	case s.MaxLifetimeSeconds < MinSessionLifetimeSeconds || s.MaxLifetimeSeconds > MaxSessionSeconds:
		return fmt.Errorf("maxLifetimeSeconds is %d; it is between %d and %d",
			s.MaxLifetimeSeconds, MinSessionLifetimeSeconds, MaxSessionSeconds)
	case s.MaxTurns < MinSessionTurns || s.MaxTurns > MaxSessionTurns:
		return fmt.Errorf("maxTurns is %d; it is between %d and %d",
			s.MaxTurns, MinSessionTurns, MaxSessionTurns)
	}
	return nil
}

// Session environment, set by the controller from spec.session. All three or
// none: EnvSessionIdleSeconds being present is what makes the run a session.
const (
	EnvSessionIdleSeconds = "HALIPHRON_SESSION_IDLE_SECONDS"
	EnvSessionMaxSeconds  = "HALIPHRON_SESSION_MAX_SECONDS"
	EnvSessionMaxTurns    = "HALIPHRON_SESSION_MAX_TURNS"
)

// FileTurn is where the agent may say how it left a turn (§14a): a TurnState
// and its questions. Optional; removed by the entrypoint before every turn.
const FileTurn = "/workspace/.haliphron/turn.json"

// Callback paths of a session, beside the four in progress.go.
const (
	// CallbackPathMessages is the pod's long poll for the person's messages:
	// GET with QueryRunID, QueryAfter and QueryWait. The controller answers as
	// soon as it holds a message with a higher seq, or when the session has
	// been asked to close, or after the wait with an empty list.
	CallbackPathMessages = "/messages"
	// CallbackPathTurns is one finished turn, posted before the next one
	// starts. The controller holds it on its volume until the backend has it.
	CallbackPathTurns = "/turns"
)

// Query names on CallbackPathMessages.
const (
	// QueryAfter is the highest seq the pod already has; 0 for none.
	QueryAfter = "after"
	// QueryWait is how long the controller may hold the request, in seconds,
	// at most MaxMessagesWaitSeconds.
	QueryWait = "wait"
)

// MaxMessagesWaitSeconds bounds the long poll on both hops that have one.
const MaxMessagesWaitSeconds = 30

// Message limits. A message is what a person types, so it is bounded like a
// summary rather than like a prompt, and the batch a pod takes at once is
// bounded so that one turn's prompt cannot outgrow the admission ceiling.
const (
	MaxMessageBytes       = 64 << 10
	MaxMessagesPerFetch   = 16
	MaxReplyBytes         = 64 << 10
	MaxReplyQuestions     = 20
	MaxReplyQuestionBytes = 2 << 10
	MaxQuestionOptions    = 10
)

// SessionMessage is one message from a person, as the pod receives it.
//
// +kubebuilder:object:generate=false
type SessionMessage struct {
	// Seq is the message's position among the run's messages from people,
	// from 1, without gaps. A turn answers every message up to the highest seq
	// it took.
	Seq  int64  `json:"seq"`
	Text string `json:"text"`
	// CreatedAt is when the backend accepted it.
	CreatedAt time.Time `json:"createdAt"`
}

// MessagesResponse answers CallbackPathMessages.
//
// +kubebuilder:object:generate=false
type MessagesResponse struct {
	// Messages are those above QueryAfter, in seq order.
	Messages []SessionMessage `json:"messages"`
	// Close means the session has been asked to end: the pod takes no more
	// turns, and ends with SessionEndClosed once any turn under way is done.
	Close bool `json:"close,omitempty"`
}

// TurnState is how the agent left its turn.
type TurnState string

const (
	// TurnNeedsInput: the agent is waiting for the person, typically with
	// questions. Also what a turn is taken to mean when the agent said nothing.
	TurnNeedsInput TurnState = "needsInput"
	// TurnDone: the agent considers the work finished. The session ends after
	// this turn, without waiting out the idle timeout.
	TurnDone TurnState = "done"
)

// TurnQuestion is one question the agent asks the person.
type TurnQuestion struct {
	// ID lets an answer refer to the question; the agent's own, optional.
	ID      string   `json:"id,omitempty"`
	Text    string   `json:"text"`
	Options []string `json:"options,omitempty"`
}

// TurnReply is the agent's answer, as the person reads it.
type TurnReply struct {
	// Text is the agent's final message of the turn, redacted, at most
	// MaxReplyBytes.
	Text      string         `json:"text"`
	State     TurnState      `json:"state"`
	Questions []TurnQuestion `json:"questions,omitempty"`
}

// TurnReport is one finished turn: posted by the pod to CallbackPathTurns and
// forwarded by the controller to the backend unchanged. Like the messages, it
// never travels in a CR, so it has no deep copy.
//
// +kubebuilder:object:generate=false
type TurnReport struct {
	RunID   ULID  `json:"runID"`
	Attempt int32 `json:"attempt"`
	// Turn counts from 1, the turn that took the prompt.
	Turn int32 `json:"turn"`
	// ConsumedSeq is the highest message seq this turn answered: 0 for turn
	// 1, which answered the prompt.
	ConsumedSeq int64 `json:"consumedSeq"`
	// ExitCode is this turn's, classified as a run's would be (§4). A turn
	// that failed does not end the session; the run's exit code is its last
	// turn's.
	ExitCode int32 `json:"exitCode"`
	// Reason is the failure reason of a turn that failed.
	Reason string    `json:"reason,omitempty"`
	Reply  TurnReply `json:"reply"`
	// Usage is this turn's alone. The completion report carries the sum.
	Usage      *Usage    `json:"usage,omitempty"`
	FinishedAt time.Time `json:"finishedAt"`
}

// Validate checks a report against the limits above. Both the controller,
// which takes it from the pod, and the backend, which takes it from the
// controller, apply it: the bytes originate in the least trusted component.
func (t TurnReport) Validate() error {
	if t.Turn < 1 {
		return fmt.Errorf("turn is %d; turns count from 1", t.Turn)
	}
	if t.ConsumedSeq < 0 || (t.Turn == 1 && t.ConsumedSeq != 0) {
		return fmt.Errorf("consumedSeq is %d for turn %d", t.ConsumedSeq, t.Turn)
	}
	if len(t.Reply.Text) > MaxReplyBytes || !utf8.ValidString(t.Reply.Text) {
		return fmt.Errorf("the reply is not UTF-8 of at most %d bytes", MaxReplyBytes)
	}
	switch t.Reply.State {
	case TurnNeedsInput, TurnDone:
	default:
		return fmt.Errorf("reply state %q is not %s or %s", t.Reply.State, TurnNeedsInput, TurnDone)
	}
	if len(t.Reply.Questions) > MaxReplyQuestions {
		return fmt.Errorf("%d questions; at most %d", len(t.Reply.Questions), MaxReplyQuestions)
	}
	for i, q := range t.Reply.Questions {
		size := len(q.ID) + len(q.Text)
		for _, o := range q.Options {
			size += len(o)
		}
		if strings.TrimSpace(q.Text) == "" || size > MaxReplyQuestionBytes || len(q.Options) > MaxQuestionOptions {
			return fmt.Errorf("question %d is empty, over %d bytes or over %d options",
				i+1, MaxReplyQuestionBytes, MaxQuestionOptions)
		}
	}
	return nil
}

// SessionState is where a session is, as the controller observes it.
type SessionState string

const (
	// SessionWorking: a turn is under way, or the first has not started.
	SessionWorking SessionState = "working"
	// SessionAwaiting: the last turn ended and the pod is waiting for a
	// message.
	SessionAwaiting SessionState = "awaiting"
	// SessionClosing: no more turns; the pod is finishing its epilogue.
	SessionClosing SessionState = "closing"
)

// SessionEndReason says why a session ended. It is the reason of a run that
// ended because its session did, never a failure.
type SessionEndReason string

const (
	SessionEndIdle     SessionEndReason = "SessionIdle"
	SessionEndClosed   SessionEndReason = "SessionClosed"
	SessionEndDone     SessionEndReason = "SessionDone"
	SessionEndLifetime SessionEndReason = "SessionLifetime"
	SessionEndTurns    SessionEndReason = "SessionTurns"
	// SessionEndLost: an attempt after the first does not reopen a session
	// (§14a); it finishes the work already paid for and ends here.
	SessionEndLost SessionEndReason = "SessionLost"
)

// SessionEndReasons in the order §14a lists them.
var SessionEndReasons = []SessionEndReason{
	SessionEndIdle, SessionEndClosed, SessionEndDone, SessionEndLifetime, SessionEndTurns, SessionEndLost,
}

// SessionSummary is the session's part of the completion report.
type SessionSummary struct {
	// Turns is how many turns this attempt took. The backend keeps the
	// highest turn it has heard of, from this and from the turn reports.
	Turns     int32            `json:"turns"`
	EndReason SessionEndReason `json:"endReason"`
}
