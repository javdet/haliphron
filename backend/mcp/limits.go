package mcp

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/restapi"
	"github.com/automagicops/haliphron/backend/store"
)

// get_usage_limits: how much of the model subscriptions is left. An operator's
// token sees every key; a run sees the key it runs with and no other.

func limitsToolDefinitions(c Caller) []tool {
	if c.Parent == nil && !c.Token.Allows(store.ScopeRunsRead) {
		return nil
	}
	return []tool{{
		Name:  "get_usage_limits",
		Title: "See how much of the model subscriptions is left",
		Description: "For each Claude subscription key, how much of its five-hour and weekly allowance is used " +
			"and left, and when each window resets. The numbers are what the last run with the key saw, at " +
			"observed_at: they do not move between runs. A key billed per token has no such allowance and is " +
			"not listed.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	}}
}

func (s *Server) usageLimits(r *http.Request, c Caller) (any, *rpcError) {
	credential := ""
	switch {
	case c.Parent != nil:
		if credential = c.Parent.ModelCredential; credential == "" {
			return ok(limitsText(nil), map[string]any{"limits": []any{}}), nil
		}
	case !c.Token.Allows(store.ScopeRunsRead):
		return failed("this token does not carry " + store.ScopeRunsRead), nil
	}
	limits, err := s.app.ModelLimits(r.Context(), credential)
	if err != nil {
		return toolError(err), nil
	}
	return ok(limitsText(limits), map[string]any{"limits": restapi.ModelLimitViews(limits, true)}), nil
}

func limitsText(limits []app.ModelLimit) string {
	if len(limits) == 0 {
		return "no run has reported a subscription limit yet: keys billed per token have none, and a " +
			"subscription key reports after its next claude-code run"
	}
	var b strings.Builder
	last := ""
	for _, l := range limits {
		if l.Credential != last {
			fmt.Fprintf(&b, "%s:\n", l.Credential)
			last = l.Credential
		}
		seen := l.ObservedAt.UTC().Format(time.RFC3339)
		switch {
		case l.Reset:
			fmt.Fprintf(&b, "- %s: reset at %s, no run has reported since (%d%% used when seen at %s)\n",
				l.Window, l.ResetsAt.UTC().Format(time.RFC3339), l.UsedPercent, seen)
		case l.ResetsAt != nil:
			fmt.Fprintf(&b, "- %s: %d%% used, %d%% left, resets at %s (seen at %s)\n",
				l.Window, l.UsedPercent, l.RemainingPercent(), l.ResetsAt.UTC().Format(time.RFC3339), seen)
		default:
			fmt.Fprintf(&b, "- %s: %d%% used, %d%% left (seen at %s)\n",
				l.Window, l.UsedPercent, l.RemainingPercent(), seen)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
