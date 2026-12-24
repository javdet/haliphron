package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/automagicops/haliphron/backend/store"
)

// Run progress: one line in which a run says what it is doing now.
//
// The agent reports it; where it is shown is decided here and never by the
// agent. A run that came from chat has it in the thread, in one post that is
// edited as the work moves on. Every run has it in what get_run_result,
// get_messages and the REST API answer.
//
// Only the latest line is kept. The line is untrusted text, like an answer: it
// is posted with its mentions defused and it is never logged.
//
// Only a run whose role sets reportProgress is offered it. And unlike an answer
// the line does not pass through the pod's redactor, so the secrets the run was
// given are masked here, before it is stored: every reader gets the masked text.

// MaxProgressRunes bounds a status line. It is a line, not a report.
const MaxProgressRunes = 500

const (
	// chatProgressPause is the least time between two edits of a status post.
	// The reports in between are not lost: the next edit shows the latest.
	chatProgressPause = 15 * time.Second
	// chatProgressRetry is the wait after a post that did not go through.
	chatProgressRetry = time.Minute
)

// ErrProgressNeedsRun is a report from a credential that is not a run's own.
var ErrProgressNeedsRun = errors.New("app: only a run's own token reports progress")

// ErrProgressOff is a report from a run whose role does not report progress.
var ErrProgressOff = errors.New("app: the run's role does not report progress")

// ProgressRefusal is a report refused for a reason the agent can act on.
type ProgressRefusal struct{ Detail string }

func (e *ProgressRefusal) Error() string { return "invalid_argument: " + e.Detail }

// ReportProgress records what the calling run is doing now.
func (s *Service) ReportProgress(ctx context.Context, caller *store.Run, message string) (time.Time, error) {
	if caller == nil {
		return time.Time{}, ErrProgressNeedsRun
	}
	on, err := s.ReportsProgress(ctx, caller)
	if err != nil {
		return time.Time{}, err
	}
	if !on {
		return time.Time{}, ErrProgressOff
	}
	line, err := progressLine(message)
	if err != nil {
		return time.Time{}, err
	}
	// Marks that cannot be read refuse the report: a line nobody checked is
	// not worth a token in a chat thread.
	marks, err := s.store.RunSecretMarks(ctx, caller.ID)
	if err != nil {
		return time.Time{}, err
	}
	return s.store.PutProgress(ctx, caller.ID, marks.Mask(line))
}

// ReportsProgress is whether a run is offered report_progress: its own role
// says so, as the role is now. A run without a role is not, and neither is one
// whose role was deleted. A child's role is its own, never its parent's.
func (s *Service) ReportsProgress(ctx context.Context, caller *store.Run) (bool, error) {
	if caller == nil || caller.Role == "" {
		return false, nil
	}
	stored, err := s.store.RoleByName(ctx, caller.Role)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read role %s: %w", caller.Role, err)
	}
	role, err := parseRole(stored)
	if err != nil {
		return false, err
	}
	return role.ReportProgress, nil
}

// progressLine is the message as one line, or why it cannot be one.
func progressLine(message string) (string, error) {
	if !utf8.ValidString(message) {
		return "", &ProgressRefusal{Detail: "message is not valid UTF-8"}
	}
	line := strings.Join(strings.Fields(message), " ")
	if line == "" {
		return "", &ProgressRefusal{Detail: "message is empty"}
	}
	if utf8.RuneCountInString(line) > MaxProgressRunes {
		return "", &ProgressRefusal{Detail: "message is over 500 characters; report one short line"}
	}
	if strings.ContainsFunc(line, unicode.IsControl) {
		return "", &ProgressRefusal{Detail: "message holds a control character"}
	}
	return line, nil
}

// DeliverProgress makes one pass over the status lines that threads do not
// show yet, and returns how many posts were made or edited. An error is the
// store failing, not the chat server.
func (c *Chat) DeliverProgress(ctx context.Context) (int, error) {
	due, err := c.svc.store.DueChatProgress(ctx, c.platform.Name(), chatBatch, chatReplyLease)
	if err != nil {
		return 0, err
	}
	shown := 0
	for _, p := range due {
		postID, err := c.showProgress(ctx, p)
		if err == nil {
			shown++
			if err := c.svc.store.MarkChatProgress(ctx, p.ChatTriggerKey, postID, p.Seq, chatProgressPause); err != nil {
				return shown, err
			}
			continue
		}
		c.log.Warn("could not show a run's progress", "message", p.MessageID, "run", p.RunID, "error", err)
		// A status line is worth one retry later and never a fight: it is
		// superseded by the next report, and the answer has a loop of its own.
		// A refused edit usually means the post was deleted, so it is
		// forgotten, and only a new report makes another.
		keep, seq := p.PostID, p.Seq-1
		if isPermanent(err) {
			keep, seq = "", p.Seq
		}
		if err := c.svc.store.MarkChatProgress(ctx, p.ChatTriggerKey, keep, seq, chatProgressRetry); err != nil {
			return shown, err
		}
	}
	return shown, nil
}

func (c *Chat) showProgress(ctx context.Context, p store.ChatProgress) (string, error) {
	post := ChatPost{
		ChannelID: p.ChannelID, RootID: p.ThreadID, RunID: p.RunID, Kind: ChatPostProgress,
		Text: cutRunes(neutralizeMentions(p.Message), c.platform.MaxPostRunes()),
	}
	if p.PostID == "" {
		return c.platform.Post(ctx, post)
	}
	return p.PostID, c.platform.Edit(ctx, p.PostID, post)
}
