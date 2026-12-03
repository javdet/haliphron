package image_test

import (
	"testing"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/fake/controlplane"
)

// The agent's name is not always the CLI's command: claude-code's is claude.
func TestTheReportCarriesClaudeCodesVersion(t *testing.T) {
	h := newHarness(t, controlplane.RunRequest{Prompt: "hello", Agent: runv1.AgentClaudeCode})
	h.commander.handle = agentScript(h, "done", "")
	run, _ := h.executeRun()
	for _, c := range h.commander.invocations("claude-code") {
		t.Errorf("ran a command that does not exist: %v", c.Args)
	}
	if got := run.Report().Runtime.AgentVersion; got != "1.2.3" {
		t.Errorf("agent version = %q, want the CLI's answer", got)
	}
}
