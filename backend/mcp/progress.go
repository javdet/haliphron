package mcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/store"
)

// report_progress: transport only, and offered to a run's own token alone, when
// the run's role turns it on.
// Which run is reporting comes from the token, never from the arguments, and
// where the line is shown is app's to decide.

func (s *Server) progressToolDefinitions(r *http.Request, c Caller) []tool {
	on, err := s.app.ReportsProgress(r.Context(), c.Parent)
	if err != nil {
		// The other tools are worth more than this one.
		s.log.Error("could not tell whether a run reports progress", "run", c.Parent.ID, "error", err)
		return nil
	}
	if !on {
		return nil
	}
	return []tool{{
		Name:  "report_progress",
		Title: "Say what you are doing now",
		Description: "Tell the person waiting for this run what it is doing now, in one short line in their " +
			"language: the stage, and what is left. Each call replaces the line before it. The platform shows it " +
			"where the run was started from: in the chat thread, or to whoever reads the run. It is not the " +
			"answer, which is still your final message, and nobody replies to it.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"message": map[string]any{"type": "string", "maxLength": app.MaxProgressRunes,
					"description": "One line, e.g. \"Plan is ready, writing the migration; tests are next\"."},
			},
			"required": []string{"message"},
		},
	}}
}

func (s *Server) reportProgress(r *http.Request, c Caller, raw json.RawMessage) (any, *rpcError) {
	var args struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: "arguments could not be read"}
	}
	at, err := s.app.ReportProgress(r.Context(), c.Parent, args.Message)
	if err != nil {
		var refusal *app.ProgressRefusal
		switch {
		case errorsAs(err, &refusal):
			return failed(refusal.Error()), nil
		case errorsIs(err, app.ErrProgressNeedsRun):
			return failed("progress belongs to runs: only a run's own token can report it"), nil
		case errorsIs(err, app.ErrProgressOff):
			return failed("this run's role does not report progress; carry on with the work"), nil
		case errorsIs(err, store.ErrRunTerminal), errorsIs(err, store.ErrNotFound):
			return failed("the calling run has already ended"), nil
		}
		s.log.Error("a progress report failed", "run", c.Parent.ID, "error", err)
		return failed("the progress could not be recorded; carry on with the work"), nil
	}
	return ok("progress recorded.", map[string]any{"reported_at": at}), nil
}

// progressText is a run's latest status line as a model reads it, empty when
// there is none or the run has ended and its result says more.
func progressText(item store.Run) string {
	if item.Progress == nil || item.FinishedAt != nil {
		return ""
	}
	return fmt.Sprintf("last progress, reported by the agent at %s: %s",
		item.Progress.ReportedAt.UTC().Format(time.RFC3339), item.Progress.Message)
}
