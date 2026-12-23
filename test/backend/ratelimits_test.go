package backend

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/store"
)

// Subscription limits: what a run saw of its key's allowance, kept per key and
// shown with the time it was seen.

const testSubscriptionToken = "sk-ant-oat01-" + "limits-test"

// reportLimits drives a run under the default key to its completion with
// these readings.
func reportLimits(t *testing.T, h *harness, p *probe, limits ...runv1.RateLimit) store.Run {
	t.Helper()
	r := h.Submit()
	lease := p.LeaseOne()
	if _, problem := p.Ack(r.ID, lease.Epoch); problem != nil {
		t.Fatalf("ack: %+v", problem)
	}
	report := completionFor(r.ID, 1, "0.10")
	report.Usage.RateLimits = limits
	if _, problem := p.Complete(r.ID, lease.Epoch, 1, report); problem != nil {
		t.Fatalf("complete: %+v", problem)
	}
	p.Phase(r.ID, lease.Epoch, 1, runv1.PhaseSucceeded)
	return h.Run(r.ID)
}

func TestTheLimitsARunSawAreKeptForItsKeyAndShownToReaders(t *testing.T) {
	h := newHarness(t)
	h.putKey(t, "team", testSubscriptionToken, "claude-code")
	if err := h.App.SetDefaultModelCredential(context.Background(), runv1.AgentClaudeCode, "team", "test"); err != nil {
		t.Fatal(err)
	}
	p := newProbe(t, h, "limits")
	soon := time.Now().Add(2 * time.Hour).Unix()
	token := h.Token(store.ScopeRunsRead)

	if text, _, isError := h.toolText(t, token, "get_usage_limits", nil); isError || !strings.Contains(text, "no run has reported") {
		t.Errorf("before any run: %q", text)
	}
	first := reportLimits(t, h, p,
		runv1.RateLimit{Window: "seven_day", UsedPercent: 70, ResetsAt: soon},
		runv1.RateLimit{Window: "five_hour", UsedPercent: 42, ResetsAt: soon})
	reportLimits(t, h, p,
		runv1.RateLimit{Window: "five_hour", UsedPercent: 55, ResetsAt: soon},
		runv1.RateLimit{Window: "Not A Window", UsedPercent: 1},
		runv1.RateLimit{Window: "negative", UsedPercent: -1})
	// A run whose CLI said nothing leaves the readings alone.
	reportLimits(t, h, p)

	text, view, _ := h.toolText(t, token, "get_usage_limits", nil)
	if !strings.Contains(text, "team:") || !strings.Contains(text, "five_hour: 55% used, 45% left") ||
		!strings.Contains(text, "seven_day: 70% used, 30% left") {
		t.Errorf("get_usage_limits says %q", text)
	}
	if limits, _ := view["limits"].([]any); len(limits) != 2 {
		t.Errorf("structured limits: %+v", view)
	}

	var listed struct {
		Credentials []struct {
			Name   string `json:"name"`
			Limits []struct {
				Window           string `json:"window"`
				RemainingPercent int    `json:"remaining_percent"`
				Reset            bool   `json:"reset"`
			} `json:"limits"`
		} `json:"credentials"`
	}
	h.call(t, token, http.MethodGet, "/api/v1/model-credentials", nil, &listed)
	found := false
	for _, c := range listed.Credentials {
		if c.Name == "team" {
			found = len(c.Limits) == 2 && c.Limits[0].Window == "five_hour" && c.Limits[0].RemainingPercent == 45
		} else if len(c.Limits) != 0 {
			t.Errorf("%s has limits it never reported", c.Name)
		}
	}
	if !found {
		t.Errorf("model credentials: %+v", listed)
	}

	// A run sees its own key; one admitted under another key does not see it.
	if text, _, _ := h.toolText(t, h.runToken(t, first.ID), "get_usage_limits", nil); !strings.Contains(text, "55% used") {
		t.Errorf("the run is told %q", text)
	}
	h.putKey(t, "other", testSubscriptionToken+"-2", "claude-code")
	if err := h.App.SetDefaultModelCredential(context.Background(), runv1.AgentClaudeCode, "other", "test"); err != nil {
		t.Fatal(err)
	}
	if text, _, _ := h.toolText(t, h.runToken(t, h.Submit().ID), "get_usage_limits", nil); strings.Contains(text, "team") {
		t.Errorf("a run under another key is told %q", text)
	}
}

func TestAWindowThatHasResetIsNotShownAsWhatIsLeftNow(t *testing.T) {
	h := newHarness(t)
	h.putKey(t, "team", testSubscriptionToken, "claude-code")
	if err := h.App.SetDefaultModelCredential(context.Background(), runv1.AgentClaudeCode, "team", "test"); err != nil {
		t.Fatal(err)
	}
	reportLimits(t, h, newProbe(t, h, "limits"),
		runv1.RateLimit{Window: "five_hour", UsedPercent: 98, ResetsAt: time.Now().Add(-time.Minute).Unix()})
	text, _, _ := h.toolText(t, h.Token(store.ScopeRunsRead), "get_usage_limits", nil)
	if strings.Contains(text, "left") || !strings.Contains(text, "no run has reported since") {
		t.Errorf("get_usage_limits says %q", text)
	}
}

func TestStoringANewValueForgetsTheLimitsOfTheOldOne(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.putKey(t, "team", testSubscriptionToken, "claude-code")
	if err := h.App.SetDefaultModelCredential(ctx, runv1.AgentClaudeCode, "team", "test"); err != nil {
		t.Fatal(err)
	}
	reportLimits(t, h, newProbe(t, h, "limits"), runv1.RateLimit{Window: "five_hour", UsedPercent: 98})
	if limits, err := h.App.ModelLimits(ctx, "team"); err != nil || len(limits) != 1 {
		t.Fatalf("limits: %+v %v", limits, err)
	}
	h.putKey(t, "team", testSubscriptionToken+"-new", "claude-code")
	if limits, err := h.App.ModelLimits(ctx, "team"); err != nil || len(limits) != 0 {
		t.Errorf("after a new value: %+v %v", limits, err)
	}
}

func TestATurnsLimitsAreKeptWithoutWaitingForTheSessionToEnd(t *testing.T) {
	h := newHarness(t)
	h.putKey(t, "team", testSubscriptionToken, "claude-code")
	if err := h.App.SetDefaultModelCredential(context.Background(), runv1.AgentClaudeCode, "team", "test"); err != nil {
		t.Fatal(err)
	}
	p, lease := startSession(t, h)
	if _, problem := p.turn(lease.RunID, lease.Epoch, runv1.TurnReport{Attempt: 1, Turn: 1,
		Reply: runv1.TurnReply{Text: "Which database?"},
		Usage: &runv1.Usage{RateLimits: []runv1.RateLimit{{Window: "five_hour", UsedPercent: 12}}},
	}); problem != nil {
		t.Fatalf("turn: %+v", problem)
	}
	limits, err := h.App.ModelLimits(context.Background(), "team")
	if err != nil || len(limits) != 1 || limits[0].UsedPercent != 12 {
		t.Errorf("limits: %+v %v", limits, err)
	}
}
