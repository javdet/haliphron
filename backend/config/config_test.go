package config

import (
	"strings"
	"testing"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// A retention is a decision to delete data, so the value somebody wrote is
// either applied as they meant it or refused at startup — never read as
// "unset", which keeps everything for ever.
func TestARetentionIsAppliedAsWrittenOrRefused(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want time.Duration
		bad  bool
	}{
		{raw: "", want: 0},
		{raw: "0", want: 0},
		{raw: "2160h", want: 90 * 24 * time.Hour},
		{raw: "90d", want: 90 * 24 * time.Hour},
		{raw: " 30d ", want: 30 * 24 * time.Hour},
		{raw: "0d", want: 0},
		{raw: "90 days", bad: true},
		{raw: "1.5d", bad: true},
		{raw: "-1d", bad: true},
		{raw: "-5h", bad: true},
		{raw: "forever", bad: true},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			t.Setenv("HALIPHRON_TEST_RETENTION", tc.raw)
			got, err := retentionEnv("HALIPHRON_TEST_RETENTION")
			switch {
			case tc.bad && err == nil:
				t.Fatalf("%q was accepted as %s", tc.raw, got)
			case tc.bad && !strings.Contains(err.Error(), "HALIPHRON_TEST_RETENTION"):
				t.Fatalf("the error does not name the variable: %v", err)
			case !tc.bad && err != nil:
				t.Fatalf("%q was refused: %v", tc.raw, err)
			case !tc.bad && got != tc.want:
				t.Fatalf("%q read as %s, want %s", tc.raw, got, tc.want)
			}
		})
	}
}

// The image decides what every run executes, so an installation that has not
// said which, or says it the way that is gone, does not start.
func TestTheAgentImagesAreNamedPerAgentAndTheDefaultAgentsIsRequired(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{name: "none", want: "HALIPHRON_AGENT_IMAGE_CLAUDE_CODE is required"},
		{name: "only another agent's", env: map[string]string{"HALIPHRON_AGENT_IMAGE_CODEX": "codex"},
			want: "HALIPHRON_AGENT_IMAGE_CLAUDE_CODE is required"},
		{name: "the default agent is another", env: map[string]string{"HALIPHRON_AGENT_IMAGE_CLAUDE_CODE": "claude",
			"HALIPHRON_DEFAULT_AGENT": "antigravity"}, want: "HALIPHRON_AGENT_IMAGE_ANTIGRAVITY is required"},
		{name: "the variable that is gone", env: map[string]string{"HALIPHRON_AGENT_IMAGE_CLAUDE_CODE": "claude",
			"HALIPHRON_AGENT_IMAGE": "all-in-one"}, want: "HALIPHRON_AGENT_IMAGE is gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HALIPHRON_DSN", "postgres://localhost/haliphron")
			for name, value := range tc.env {
				t.Setenv(name, value)
			}
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load() = %v, want an error saying %q", err, tc.want)
			}
		})
	}

	t.Setenv("HALIPHRON_AGENT_IMAGE_CLAUDE_CODE", "claude")
	t.Setenv("HALIPHRON_AGENT_IMAGE_ANTIGRAVITY", "agy")
	images := agentImages()
	if len(images) != 2 || images[runv1.AgentClaudeCode] != "claude" || images[runv1.AgentAntigravity] != "agy" {
		t.Errorf("images = %v", images)
	}
}
