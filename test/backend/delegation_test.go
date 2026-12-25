package backend

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/run"
)

// rolePromptOf leases a run under a role with this spec and returns the prompt
// file it was given, and whether there was one.
func rolePromptOf(t *testing.T, spec string, opts ...func(*app.Options)) (string, bool) {
	t.Helper()
	h := newHarness(t, opts...)
	if _, err := h.Store.UpsertRole(context.Background(), "coder", json.RawMessage(spec), "test"); err != nil {
		t.Fatalf("create role: %v", err)
	}
	p := newProbe(t, h, "east")
	h.Submit(func(r *run.SubmitRequest) { r.Role = "coder" })
	prompt, present := p.LeaseOne().RoleConfig[runv1.RoleConfigKeySystemPrompt]
	return prompt, present
}

func TestARoleWithDelegationIsToldHowToStartOtherAgentsBeforeItsOwnPrompt(t *testing.T) {
	const own = "Have the pull request reviewed."
	prompt, _ := rolePromptOf(t, `{"delegation":true,"systemPrompt":"`+own+`"}`)
	for _, tool := range []string{"list_roles", "run_agent", "get_run_result"} {
		if !strings.Contains(prompt, tool) {
			t.Errorf("the text does not name %s:\n%s", tool, prompt)
		}
	}
	if !strings.HasSuffix(prompt, "\n"+own) {
		t.Errorf("the role's own prompt does not have the last word:\n%s", prompt)
	}
}

func TestARoleWithDelegationAndNoPromptIsStillToldHowToStartOtherAgents(t *testing.T) {
	prompt, _ := rolePromptOf(t, `{"delegation":true}`)
	if !strings.Contains(prompt, "list_roles") {
		t.Errorf("the prompt is %q", prompt)
	}
}

func TestARoleIsNotToldAboutDelegationUnlessItAsks(t *testing.T) {
	for _, spec := range []string{`{}`, `{"delegation":false}`} {
		if prompt, present := rolePromptOf(t, spec); present {
			t.Errorf("a role with spec %s was given a prompt: %q", spec, prompt)
		}
	}
}

func TestDelegationSaysNothingWhenRunsGetNoPlatformMCPServer(t *testing.T) {
	const own = "Have the pull request reviewed."
	prompt, _ := rolePromptOf(t, `{"delegation":true,"systemPrompt":"`+own+`"}`,
		func(o *app.Options) { o.Limits.MCPEndpoint = "" })
	if prompt != own {
		t.Errorf("the agent was told of tools it does not have: %q", prompt)
	}
}
