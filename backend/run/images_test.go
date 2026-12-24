package run

import (
	"testing"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Each agent has an image of its own, and the one a run gets follows from the
// agent it was admitted with.
func TestARunGetsTheImageOfItsAgent(t *testing.T) {
	images := map[runv1.AgentType]string{runv1.AgentClaudeCode: "claude", runv1.AgentAntigravity: "agy"}
	for _, tc := range []struct {
		name  string
		agent runv1.AgentType
		role  *Role
		want  string
	}{
		{name: "the default agent", want: "claude"},
		{name: "the request's agent", agent: runv1.AgentAntigravity, want: "agy"},
		{name: "the role's agent", role: &Role{Agent: runv1.AgentAntigravity}, want: "agy"},
		{name: "the role's own image wins", agent: runv1.AgentAntigravity, role: &Role{Image: "team"}, want: "team"},
		{name: "a role's image serves an agent the installation has none for", agent: runv1.AgentCodex,
			role: &Role{Image: "team"}, want: "team"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := Render(reposRunID, SubmitRequest{Prompt: "p", Agent: tc.agent}, tc.role,
				Defaults{Images: images, Agent: runv1.AgentClaudeCode})
			if err != nil {
				t.Fatal(err)
			}
			if spec.Image != tc.want {
				t.Errorf("image %q, want %q", spec.Image, tc.want)
			}
		})
	}
}

func TestARunOfAnAgentWithoutAnImageIsRefusedAtAdmission(t *testing.T) {
	_, err := Render(reposRunID, SubmitRequest{Prompt: "p", Agent: runv1.AgentCodex}, nil, Defaults{Images: testImages})
	refusedOn(t, err, "agent", "no image for codex")
}
