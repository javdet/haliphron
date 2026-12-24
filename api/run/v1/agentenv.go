package v1

import (
	"fmt"
	"regexp"
	"strings"
)

// The agent environment a role may add to, under SecretKeyAgentEnv.
//
// The entrypoint builds the agent's environment rather than inheriting the
// pod's, and the names it builds — the model key under each CLI's spelling, the
// gateway, the CLIs' own homes — are what make the run the run the control
// plane leased. A role that could set ANTHROPIC_BASE_URL could send the model
// key to a host of its choosing. So the names below are refused when the role
// is saved, and dropped by the pod if one arrives anyway: both sides, one list,
// by the rule ArtifactKey states.

var agentEnvNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// reservedAgentEnvPrefixes and reservedAgentEnvNames are the names a role may
// not set in the agent's environment.
var (
	reservedAgentEnvPrefixes = []string{
		"ANTHROPIC_", "CLAUDE_", "CODEX_", "OPENAI_", "OPENCODE_", "HALIPHRON_", "GIT_",
	}
	reservedAgentEnvNames = []string{
		"PATH", "HOME", "USER", "SHELL", "TMPDIR", "GH_TOKEN", "GL_TOKEN", "GITHUB_TOKEN",
		"GITLAB_TOKEN", "LD_PRELOAD", "LD_LIBRARY_PATH", "NODE_OPTIONS",
	}
)

// MaxAgentEnvVars bounds how many variables a role adds.
const MaxAgentEnvVars = 64

// AgentEnvName reports why a name may not be added to the agent's
// environment, or nil when it may.
func AgentEnvName(name string) error {
	if len(name) > 128 || !agentEnvNamePattern.MatchString(name) {
		return fmt.Errorf("%q is not an environment variable name", name)
	}
	upper := strings.ToUpper(name)
	for _, reserved := range reservedAgentEnvNames {
		if upper == reserved {
			return fmt.Errorf("%q is set by the entrypoint and cannot be replaced by a role", name)
		}
	}
	for _, prefix := range reservedAgentEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return fmt.Errorf("%q is reserved: names starting %s are set by the entrypoint "+
				"and cannot be replaced by a role", name, prefix)
		}
	}
	return nil
}

// antigravityEnvPrefixes and antigravityEnvNames are reserved in a run of
// AgentAntigravity, and only there: GEMINI_API_KEY in a claude-code role is a
// key for a tool the agent calls, and in an antigravity run it is the model
// key. The rest of GOOGLE_ is left to the role, because gcloud and the Google
// SDKs read it.
var (
	antigravityEnvPrefixes = []string{"GEMINI_", "AGY_", "ANTIGRAVITY_"}
	antigravityEnvNames    = []string{"GOOGLE_GEMINI_BASE_URL"}
)

// AgentEnvNameFor is AgentEnvName for a run of one agent: the names every run
// reserves, and the ones that agent's CLI takes its own configuration from.
// agent is empty when it is not known yet, as in a role that leaves it to the
// request.
func AgentEnvNameFor(agent AgentType, name string) error {
	if err := AgentEnvName(name); err != nil {
		return err
	}
	if agent != AgentAntigravity {
		return nil
	}
	upper := strings.ToUpper(name)
	for _, reserved := range antigravityEnvNames {
		if upper == reserved {
			return fmt.Errorf("%q is set by the entrypoint for an antigravity run and cannot be replaced by a role", name)
		}
	}
	for _, prefix := range antigravityEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return fmt.Errorf("%q is reserved in an antigravity run: names starting %s are set by the "+
				"entrypoint and cannot be replaced by a role", name, prefix)
		}
	}
	return nil
}

// claudeSettingPrefix starts the names Claude Code reads its own settings from.
const claudeSettingPrefix = "CLAUDE_CODE_"

// ClaudeSettingName reports whether a container variable is a Claude Code
// setting the entrypoint passes on to the CLI: a timeout, an output limit, a
// feature switch.
//
// These names stay refused by AgentEnvName, so they never travel in
// SecretKeyAgentEnv: an older image fails the pod on one that does. They need
// no file. The role's env is already on the container, and it is not secret.
//
// What is left out decides who the CLI authenticates as, or where it sends the
// model key. Those are the lease's to decide. They are matched by shape, not
// listed, because the CLI adds names faster than a list here would follow.
// Names are case-sensitive, as the CLI's own are.
func ClaudeSettingName(name string) bool {
	if len(name) > 128 || !agentEnvNamePattern.MatchString(name) {
		return false
	}
	rest, ok := strings.CutPrefix(name, claudeSettingPrefix)
	if !ok || rest == "" || rest == "DISABLE_NONESSENTIAL_TRAFFIC" {
		return false
	}
	for _, part := range []string{"OAUTH", "API_KEY", "CREDENTIAL"} {
		if strings.Contains(rest, part) {
			return false
		}
	}
	for _, prefix := range []string{"USE_", "SKIP_"} {
		// USE_BEDROCK and the like choose another provider; SKIP_*_AUTH
		// leaves that provider's authentication out.
		if strings.HasPrefix(rest, prefix) {
			return false
		}
	}
	for _, suffix := range []string{"_URL", "_TOKEN", "_AUTH"} {
		if strings.HasSuffix(rest, suffix) {
			return false
		}
	}
	return true
}
