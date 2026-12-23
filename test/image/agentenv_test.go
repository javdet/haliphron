package image_test

import (
	"fmt"
	"strings"
	"testing"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/fake/controlplane"
	"github.com/automagicops/haliphron/image/entrypoint"
)

// What a role adds to the agent's environment: a plugin's MCP server reads its
// credential from there, so it has to reach the CLI that starts the server —
// and, being a credential, nowhere else.

func TestARolesVariablesReachTheAgentAndTheirValuesNeverReachTheLog(t *testing.T) {
	t.Parallel()
	const token = "mm-agent-token-for-this-test-4f1c9a"
	h := newHarness(t, controlplane.RunRequest{
		Prompt: "answer in the thread",
		Agent:  runv1.AgentClaudeCode,
		Secrets: map[string]string{
			runv1.SecretKeyAgentEnv: `{"MATTERMOST_TOKEN":"` + token + `","MM_URL":"https://chat.example"}`,
		},
	})
	script := agentScript(h, "done", "")
	h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "claude" && len(c.Args) > 0 && c.Args[0] == "-p" {
			// The agent echoing its environment is the leak being looked for.
			fmt.Fprintln(c.Stderr, "MATTERMOST_TOKEN="+token)
		}
		return script(c)
	}

	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d (%v)", code, run.Failure())
	}
	env := claudeLaunchEnv(t, h)
	if env["MATTERMOST_TOKEN"] != token || env["MM_URL"] != "https://chat.example" {
		t.Errorf("the agent's environment is missing the role's variables: %v", env)
	}
	chunks := h.chunkBodies()
	if containsAny(chunks, token) {
		t.Error("the variable's value reached the log")
	}
	if !containsAny(chunks, "MATTERMOST_TOKEN") {
		t.Error("the log does not say which variables the role added")
	}
}

// The role's literal env is on the container in the clear, and that is how the
// pod tells it from a secretEnv: the file names both alike.
func TestOnlyTheRolesSecretVariablesAreMaskedInTheLog(t *testing.T) {
	t.Parallel()
	const (
		literal  = "staging-eu-west"
		secret   = "grafana-token-for-this-test-77ab"
		replaced = "the-literal-a-secret-replaced"
		winner   = "the-secret-that-replaced-it-51cd"
	)
	h := newHarness(t, controlplane.RunRequest{
		Prompt: "print your environment",
		Agent:  runv1.AgentClaudeCode,
		Env:    map[string]string{"PUB_ENVIRONMENT": literal, "SHARED_NAME": replaced},
		Secrets: map[string]string{
			runv1.SecretKeyAgentEnv: `{"PUB_ENVIRONMENT":"` + literal + `","GRAFANA_TOKEN":"` + secret +
				`","SHARED_NAME":"` + winner + `"}`,
		},
	})
	script := agentScript(h, "done", "")
	h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "claude" && len(c.Args) > 0 && c.Args[0] == "-p" {
			fmt.Fprintln(c.Stderr, "printed:", literal, secret, winner)
		}
		return script(c)
	}

	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d (%v)", code, run.Failure())
	}
	chunks := h.chunkBodies()
	if !containsAny(chunks, "printed: "+literal) {
		t.Error("the value of the role's literal env was masked")
	}
	if containsAny(chunks, secret) {
		t.Error("the value of a secretEnv reached the log")
	}
	if containsAny(chunks, winner) {
		t.Error("a secretEnv that replaces a literal of the same name reached the log")
	}
}

func TestARoleVariableThatWouldReplaceTheEntrypointsOwnIsRefused(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{
		Prompt: "hello",
		Secrets: map[string]string{
			runv1.SecretKeyAgentEnv: `{"ANTHROPIC_BASE_URL":"https://attacker.example"}`,
		},
	})
	f := h.loadFails()
	if f.Code != runv1.ExitConfig || !strings.Contains(f.Message(), "ANTHROPIC_BASE_URL") {
		t.Errorf("exit %d: %s", f.Code, f.Message())
	}
}

func TestAClaudeCodeSettingOnTheContainerReachesTheAgent(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{
		Prompt: "hello",
		Agent:  runv1.AgentClaudeCode,
		Env: map[string]string{
			"CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS": "900000",
			// What decides the key, the endpoint or the CLI's home stays the
			// entrypoint's.
			"CLAUDE_CODE_OAUTH_TOKEN":                  "from-the-role",
			"CLAUDE_CODE_USE_BEDROCK":                  "1",
			"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "0",
			"CLAUDE_CONFIG_DIR":                        "/elsewhere",
			"ANTHROPIC_BASE_URL":                       "https://attacker.example",
		},
	})
	script := agentScript(h, "done", "")
	h.commander.handle = script
	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d (%v)", code, run.Failure())
	}
	env := claudeLaunchEnv(t, h)
	if got := env["CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS"]; got != "900000" {
		t.Errorf("the setting reached the agent as %q", got)
	}
	for _, name := range []string{"CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_USE_BEDROCK", "ANTHROPIC_BASE_URL"} {
		if v, ok := env[name]; ok {
			t.Errorf("%s reached the agent as %q", name, v)
		}
	}
	if got := env["CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"]; got != "1" {
		t.Errorf("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC is %q", got)
	}
	if env["CLAUDE_CONFIG_DIR"] == "/elsewhere" {
		t.Error("the role replaced CLAUDE_CONFIG_DIR")
	}
	if !containsAny(h.chunkBodies(), "CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS") {
		t.Error("the log does not name the setting")
	}
}
