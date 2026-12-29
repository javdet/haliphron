package image_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/fake/controlplane"
	"github.com/automagicops/haliphron/image/entrypoint"
)

// Section 18 of the runtime contract, as tests. Each name is the row it checks.

// --- configuration and startup ---------------------------------------------

func TestAContractMajorAboveTheImagesRefusesToStart(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{
		Prompt:        "hello",
		ContractMajor: runv1.ContractMajor + 1,
	}, withCommands(func(entrypoint.Command) (entrypoint.CommandResult, error) {
		t.Fatal("a command was started under a contract this image does not implement")
		return entrypoint.CommandResult{}, nil
	}))

	f := h.loadFails()
	if f.Code != runv1.ExitConfig {
		t.Fatalf("exit %d, want %d", f.Code, runv1.ExitConfig)
	}
	if f.Reason != "ContractMismatch" {
		t.Fatalf("reason %q, want ContractMismatch — without it this looks like "+
			"a run that mysteriously cannot find its prompt", f.Reason)
	}
	// Nothing was written, so nothing was spent. Zero rather than one: the
	// prompt used to sit under this prefix before the pod started, and it is a
	// column in the control plane now.
	if keys := h.cp.RunKeys(h.prepared.RunID); len(keys) != 0 {
		t.Fatalf("the run touched storage before checking the contract: %v", keys)
	}
}

func TestAMissingRequiredVariableFailsBeforeAnyNetworkCall(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{
		Prompt: "hello",
		Env:    map[string]string{runv1.EnvPromptSHA256: "", runv1.EnvModel: ""},
	})

	f := h.loadFails()
	if f.Code != runv1.ExitConfig {
		t.Fatalf("exit %d, want %d", f.Code, runv1.ExitConfig)
	}
	// Reported together. A user who fixes one variable, waits for a pod and
	// learns about the next has been made to pay for our convenience.
	for _, name := range []string{runv1.EnvPromptSHA256, runv1.EnvModel} {
		if !strings.Contains(f.Message(), name) {
			t.Errorf("the message does not name %s: %s", name, f.Message())
		}
	}
	if h.cp.CallbackAttempts() != 0 {
		t.Fatal("the controller was called before the configuration was checked")
	}
}

func TestAMissingSecretFileNamesTheFile(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{Prompt: "hello"})

	// Remove the callback token, as a Secret created without that key would.
	removeSecret(t, h, runv1.SecretKeyCallbackToken)

	f := h.loadFails()
	if f.Code != runv1.ExitConfig {
		t.Fatalf("exit %d, want %d", f.Code, runv1.ExitConfig)
	}
	if !strings.Contains(f.Message(), runv1.SecretKeyCallbackToken) {
		t.Fatalf("the message does not name the file, which is the one fact "+
			"that sends the operator to the right place: %s", f.Message())
	}
}

// --- model credential -------------------------------------------------------

// A missing model key is the one missing secret an operator fixes in the UI
// rather than in the cluster: the backend leaves the key out when it has none
// stored. The message has to say so.
func TestAMissingModelCredentialSaysWhereToSetIt(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{Prompt: "hello"})
	removeSecret(t, h, runv1.SecretKeyLLMAPIKey)

	f := h.loadFails()
	if f.Code != runv1.ExitConfig {
		t.Fatalf("exit %d, want %d", f.Code, runv1.ExitConfig)
	}
	for _, want := range []string{runv1.SecretKeyLLMAPIKey, "Model keys", "/api/v1/model-credentials"} {
		if !strings.Contains(f.Message(), want) {
			t.Errorf("the message does not mention %q: %s", want, f.Message())
		}
	}
}

// claudeLaunchEnv is the environment the scripted claude was launched with.
func claudeLaunchEnv(t *testing.T, h *harness) map[string]string {
	t.Helper()
	for _, c := range h.commander.invocations("claude") {
		if len(c.Args) == 0 || c.Args[0] != "-p" {
			continue
		}
		env := map[string]string{}
		for _, kv := range c.Env {
			if k, v, ok := strings.Cut(kv, "="); ok {
				env[k] = v
			}
		}
		return env
	}
	t.Fatal("claude was never launched")
	return nil
}

// claude-code sends ANTHROPIC_API_KEY and ANTHROPIC_AUTH_TOKEN ahead of an
// OAuth token, so a subscription token exported under those names goes out as
// an API key and is refused. Each kind of credential gets its own variables and
// only those.
func TestTheModelCredentialReachesClaudeUnderTheVariableItsKindNeeds(t *testing.T) {
	t.Parallel()
	const apiKey = "sk-ant-api03-an-api-key-for-this-test"
	const oauth = "sk-ant-oat01-a-subscription-token-for-this-test"

	for _, tc := range []struct {
		name, value  string
		want, absent []string
	}{
		{"api key", apiKey,
			[]string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"}, []string{"CLAUDE_CODE_OAUTH_TOKEN"}},
		{"oauth token", oauth + "\n",
			[]string{"CLAUDE_CODE_OAUTH_TOKEN"}, []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, controlplane.RunRequest{
				Prompt:  "hello",
				Agent:   runv1.AgentClaudeCode,
				Secrets: map[string]string{runv1.SecretKeyLLMAPIKey: tc.value},
			})
			h.commander.handle = agentScript(h, "done", "")

			run, code := h.executeRun()
			if code != runv1.ExitSuccess {
				t.Fatalf("exit %d (%v)", code, run.Failure())
			}
			env := claudeLaunchEnv(t, h)
			for _, name := range tc.want {
				// Trimmed: a token pasted with a newline must not carry it.
				if env[name] != strings.TrimSpace(tc.value) {
					t.Errorf("%s = %q, want the credential", name, env[name])
				}
			}
			for _, name := range tc.absent {
				if _, ok := env[name]; ok {
					t.Errorf("%s is set; the CLI would pick it over the right variable", name)
				}
			}
		})
	}
}

// A subscription token authenticates claude-code and nothing else. codex would
// send it to its own provider and report a 401 that explains nothing.
func TestAClaudeOAuthTokenIsRefusedForCodexBeforeTheModel(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{
		Prompt:  "hello",
		Agent:   runv1.AgentCodex,
		Secrets: map[string]string{runv1.SecretKeyLLMAPIKey: "sk-ant-oat01-a-subscription-token"},
	})
	h.commander.handle = agentScript(h, "done", "")

	run, code := h.executeRun()
	if code != runv1.ExitConfig {
		t.Fatalf("exit %d, want %d (%v)", code, runv1.ExitConfig, run.Failure())
	}
	if f := run.Failure(); f == nil || f.Reason != "CredentialMismatch" {
		t.Errorf("failure %v, want reason CredentialMismatch", f)
	}
	for _, c := range h.commander.invocations("codex") {
		if len(c.Args) > 0 && c.Args[0] == "exec" {
			t.Fatal("codex was launched with a credential that cannot work")
		}
	}
}

// --- model gateway ----------------------------------------------------------

const gateway = "https://openrouter.ai/api"

// A gateway such as OpenRouter authenticates a bearer token at its own root and
// routes by the qualified model name. claude-code gets the root, the key as the
// bearer token, ANTHROPIC_API_KEY explicitly empty — set, it would be sent
// instead — and every model class pinned to the run's model, because the
// CLI's own background defaults are bare Anthropic names a gateway does not
// route.
func TestClaudeReachesAGatewayWithTheBearerTokenAndTheQualifiedModel(t *testing.T) {
	t.Parallel()
	const key = "sk-or-v1-an-openrouter-key-for-this-test"
	h := newHarness(t, controlplane.RunRequest{
		Prompt: "hello",
		Agent:  runv1.AgentClaudeCode,
		Model:  "anthropic/claude-opus-5",
		Secrets: map[string]string{
			runv1.SecretKeyLLMAPIKey:  key,
			runv1.SecretKeyLLMBaseURL: gateway + "/\n",
		},
	})
	h.commander.handle = agentScript(h, "done", "")

	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d (%v)", code, run.Failure())
	}
	env := claudeLaunchEnv(t, h)
	for name, want := range map[string]string{
		"ANTHROPIC_BASE_URL":             gateway,
		"ANTHROPIC_AUTH_TOKEN":           key,
		"ANTHROPIC_API_KEY":              "",
		"ANTHROPIC_MODEL":                "anthropic/claude-opus-5",
		"ANTHROPIC_DEFAULT_OPUS_MODEL":   "anthropic/claude-opus-5",
		"ANTHROPIC_DEFAULT_SONNET_MODEL": "anthropic/claude-opus-5",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL":  "anthropic/claude-opus-5",
		"ANTHROPIC_SMALL_FAST_MODEL":     "anthropic/claude-opus-5",
	} {
		got, ok := env[name]
		if !ok || got != want {
			t.Errorf("%s = %q (set: %v), want %q", name, got, ok, want)
		}
	}
	if args := lastClaudeArgs(t, h); !containsPair(args, "--model", "anthropic/claude-opus-5") {
		t.Errorf("claude was not launched with the qualified model: %v", args)
	}
}

// Without a gateway nothing changes: the provider gets its bare model name and
// no base URL is set, so the CLI's own default endpoint is used.
func TestClaudeTalksToItsOwnProviderWhenThereIsNoGateway(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{
		Prompt: "hello",
		Agent:  runv1.AgentClaudeCode,
		Model:  "anthropic/claude-opus-5",
	})
	h.commander.handle = agentScript(h, "done", "")

	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d (%v)", code, run.Failure())
	}
	env := claudeLaunchEnv(t, h)
	if v, ok := env["ANTHROPIC_BASE_URL"]; ok {
		t.Errorf("ANTHROPIC_BASE_URL = %q, want it unset", v)
	}
	if env["ANTHROPIC_MODEL"] != "claude-opus-5" {
		t.Errorf("ANTHROPIC_MODEL = %q, want the bare name", env["ANTHROPIC_MODEL"])
	}
}

// codex is told about the gateway on its command line: a provider whose base is
// the root plus /v1, speaking the Responses API, keyed by the variable Env
// already sets, and selected.
func TestCodexReachesAGatewayAsAModelProviderOfItsOwn(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{
		Prompt: "hello",
		Agent:  runv1.AgentCodex,
		Model:  "openai/gpt-5.5",
		Secrets: map[string]string{
			runv1.SecretKeyLLMAPIKey:  "sk-or-v1-an-openrouter-key",
			runv1.SecretKeyLLMBaseURL: gateway,
		},
	})
	h.commander.handle = agentScript(h, "done", "")

	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d (%v)", code, run.Failure())
	}
	var exec []string
	for _, c := range h.commander.invocations("codex") {
		if len(c.Args) > 0 && c.Args[0] == "exec" {
			exec = c.Args
		}
	}
	if exec == nil {
		t.Fatal("codex was never launched")
	}
	for _, want := range []string{
		`model_provider="haliphron-gateway"`,
		`model_providers.haliphron-gateway.base_url="https://openrouter.ai/api/v1"`,
		`model_providers.haliphron-gateway.env_key="OPENAI_API_KEY"`,
		`model_providers.haliphron-gateway.wire_api="responses"`,
	} {
		if !containsPair(exec, "-c", want) {
			t.Errorf("codex was not given -c %s: %v", want, exec)
		}
	}
	if !containsPair(exec, "-m", "openai/gpt-5.5") {
		t.Errorf("codex was not launched with the qualified model: %v", exec)
	}
}

// codex exec signs in to OpenAI with CODEX_API_KEY alone, and refuses to start
// outside a git repository without its flag. A gateway's key stays the
// gateway's: codex reads it from the variable its provider names.
func TestCodexSignsInAndStartsWithoutARepository(t *testing.T) {
	t.Parallel()
	for name, behindGateway := range map[string]bool{"OpenAI": false, "gateway": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			secrets := map[string]string{runv1.SecretKeyLLMAPIKey: "sk-the-model-key"}
			if behindGateway {
				secrets[runv1.SecretKeyLLMBaseURL] = gateway
			}
			h := newHarness(t, controlplane.RunRequest{Prompt: "hello", Agent: runv1.AgentCodex, Secrets: secrets})
			h.commander.handle = agentScript(h, "done", "")
			if run, code := h.executeRun(); code != runv1.ExitSuccess {
				t.Fatalf("exit %d (%v)", code, run.Failure())
			}
			launched := false
			for _, c := range h.commander.invocations("codex") {
				if len(c.Args) == 0 || c.Args[0] != "exec" {
					continue
				}
				launched = true
				if !slices.Contains(c.Args, "--skip-git-repo-check") {
					t.Errorf("codex would refuse to start: %q", c.Args)
				}
				if !slices.Contains(c.Env, "OPENAI_API_KEY=sk-the-model-key") {
					t.Error("OPENAI_API_KEY is not the model key")
				}
				if got := slices.Contains(c.Env, "CODEX_API_KEY=sk-the-model-key"); got == behindGateway {
					t.Errorf("CODEX_API_KEY given: %v", got)
				}
			}
			if !launched {
				t.Fatal("codex was never launched")
			}
		})
	}
}

// The real codex refuses every command while CODEX_HOME does not exist, and
// does not create it. The plugins phase is the first to call it, before any
// configuration has been written there.
func TestCodexHasItsHomeBeforeItIsFirstCalled(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{Agent: runv1.AgentCodex,
		Secrets: map[string]string{runv1.SecretKeyLLMAPIKey: "sk-the-model-key"},
		RoleConfig: pluginConfig(t, runv1.PluginSpec{
			Marketplaces: []runv1.PluginMarketplace{{Name: "acme", URL: "acme/claude-plugin"}},
			Enabled:      []string{"acme-infra-coder@acme"},
		}),
	})
	script, calls := h.commander.handle, 0
	h.commander.handle = func(cmd entrypoint.Command) (entrypoint.CommandResult, error) {
		// Its version is asked for before there is an environment to give it.
		if cmd.Path == "codex" && !slices.Contains(cmd.Args, "--version") {
			calls++
			home := ""
			for _, v := range cmd.Env {
				if value, ok := strings.CutPrefix(v, "CODEX_HOME="); ok {
					home = value
				}
			}
			if _, err := os.Stat(home); err != nil {
				t.Errorf("codex %q was called without its home: %v", cmd.Args[0], err)
			}
		}
		return script(cmd)
	}
	if run, code := h.executeRun(); code != runv1.ExitSuccess {
		t.Fatalf("exit %d (%v)", code, run.Failure())
	}
	if calls < 3 {
		t.Errorf("codex was called %d time(s), want its marketplace, its plugin and its run", calls)
	}
}

const codexAccessToken = "at-an-access-token-for-this-test"

// codexExec is the one launch of the agent, as the entrypoint made it.
func codexExec(t *testing.T, h *harness) entrypoint.Command {
	t.Helper()
	for _, c := range h.commander.invocations("codex") {
		if len(c.Args) > 0 && c.Args[0] == "exec" {
			return c
		}
	}
	t.Fatal("codex was never launched")
	return entrypoint.Command{}
}

// codex prefers CODEX_API_KEY to CODEX_ACCESS_TOKEN, so a token has to arrive
// alone. Signed in to a ChatGPT account, codex would also bring the owner's
// connectors and plugins into the run, which the role never allowed.
func TestACodexAccessTokenSignsInAloneAndLeavesItsOwnersAccountOut(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{Prompt: "hello", Agent: runv1.AgentCodex,
		Secrets: map[string]string{runv1.SecretKeyLLMAPIKey: codexAccessToken + "\n"}})
	h.commander.handle = agentScript(h, "done", "")
	if run, code := h.executeRun(); code != runv1.ExitSuccess {
		t.Fatalf("exit %d (%v)", code, run.Failure())
	}
	c := codexExec(t, h)
	if !slices.Contains(c.Env, "CODEX_ACCESS_TOKEN="+codexAccessToken) {
		t.Error("CODEX_ACCESS_TOKEN is not the credential")
	}
	for _, v := range c.Env {
		if strings.HasPrefix(v, "CODEX_API_KEY=") || strings.HasPrefix(v, "OPENAI_API_KEY=") {
			t.Errorf("%s is set beside the token", strings.SplitN(v, "=", 2)[0])
		}
	}
	for _, feature := range []string{"apps", "remote_plugin", "plugins"} {
		if !containsPair(c.Args, "--disable", feature) {
			t.Errorf("codex was launched with %s on: %q", feature, c.Args)
		}
	}
}

// An API key has no account behind it, and its runs are launched as before.
func TestACodexAPIKeyTurnsNoFeatureOff(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{Prompt: "hello", Agent: runv1.AgentCodex,
		Secrets: map[string]string{runv1.SecretKeyLLMAPIKey: "sk-the-model-key"}})
	h.commander.handle = agentScript(h, "done", "")
	if run, code := h.executeRun(); code != runv1.ExitSuccess {
		t.Fatalf("exit %d (%v)", code, run.Failure())
	}
	c := codexExec(t, h)
	if slices.Contains(c.Args, "--disable") {
		t.Errorf("a feature was turned off: %q", c.Args)
	}
	for _, v := range c.Env {
		if strings.HasPrefix(v, "CODEX_ACCESS_TOKEN=") {
			t.Error("an API key was given as an access token")
		}
	}
}

// Turning plugins off is what keeps the account's out, and it would take the
// role's own with it.
func TestTheRolesPluginsStayOnWithACodexAccessToken(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{Agent: runv1.AgentCodex,
		Secrets: map[string]string{runv1.SecretKeyLLMAPIKey: codexAccessToken},
		RoleConfig: pluginConfig(t, runv1.PluginSpec{
			Marketplaces: []runv1.PluginMarketplace{{Name: "acme", URL: "acme/claude-plugin"}},
			Enabled:      []string{"acme-infra-coder@acme"},
		}),
	})
	if run, code := h.executeRun(); code != runv1.ExitSuccess {
		t.Fatalf("exit %d (%v)", code, run.Failure())
	}
	args := codexExec(t, h).Args
	if containsPair(args, "--disable", "plugins") {
		t.Errorf("the role's plugins were turned off: %q", args)
	}
	if !containsPair(args, "--disable", "apps") {
		t.Errorf("the owner's connectors were left on: %q", args)
	}
}

func TestACodexAccessTokenIsRefusedWhereItCannotWork(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		agent    runv1.AgentType
		endpoint string
	}{
		"claude-code": {agent: runv1.AgentClaudeCode},
		"opencode":    {agent: runv1.AgentOpenCode},
		"antigravity": {agent: runv1.AgentAntigravity},
		"a gateway":   {agent: runv1.AgentCodex, endpoint: gateway},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			secrets := map[string]string{runv1.SecretKeyLLMAPIKey: codexAccessToken}
			if tc.endpoint != "" {
				secrets[runv1.SecretKeyLLMBaseURL] = tc.endpoint
			}
			h := newHarness(t, controlplane.RunRequest{Prompt: "hello", Agent: tc.agent, Secrets: secrets})
			h.commander.handle = agentScript(h, "done", "")
			run, code := h.executeRun()
			if f := run.Failure(); code != runv1.ExitConfig || f == nil || f.Reason != "CredentialMismatch" {
				t.Errorf("exit %d (%v), want %d with CredentialMismatch", code, f, runv1.ExitConfig)
			}
		})
	}
}

// What the real CLI does with an expired token: nothing on stdout, exit 1, and
// advice to set CODEX_API_KEY, which is not what the operator has to do.
func TestARefusedCodexAccessTokenIsNamedInTheFailure(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{Prompt: "hello", Agent: runv1.AgentCodex,
		Secrets: map[string]string{runv1.SecretKeyLLMAPIKey: codexAccessToken}})
	script := agentScript(h, "done", "")
	h.commander.handle = func(cmd entrypoint.Command) (entrypoint.CommandResult, error) {
		if cmd.Path == "codex" && len(cmd.Args) > 0 && cmd.Args[0] == "exec" {
			fmt.Fprintln(cmd.Stderr, "Error: Not logged in. Run `codex login` or set CODEX_API_KEY.")
			return entrypoint.CommandResult{ExitCode: 1}, nil
		}
		return script(cmd)
	}
	run, code := h.executeRun()
	if f := run.Failure(); code != runv1.ExitAgentError || f == nil ||
		!strings.Contains(f.Error(), "expired or been revoked") {
		t.Errorf("exit %d (%v), want a failure that says the token was refused", code, f)
	}
}

// A subscription token is good at Anthropic only. Paired with a gateway it
// would be handed to whoever runs the gateway, so the pair is refused before
// any model call even though the backend refuses to store it.
func TestAClaudeOAuthTokenIsNeverSentToAGateway(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{
		Prompt: "hello",
		Agent:  runv1.AgentClaudeCode,
		Secrets: map[string]string{
			runv1.SecretKeyLLMAPIKey:  "sk-ant-oat01-a-subscription-token",
			runv1.SecretKeyLLMBaseURL: gateway,
		},
	})
	h.commander.handle = agentScript(h, "done", "")

	run, code := h.executeRun()
	if code != runv1.ExitConfig {
		t.Fatalf("exit %d, want %d (%v)", code, runv1.ExitConfig, run.Failure())
	}
	if f := run.Failure(); f == nil || f.Reason != "CredentialMismatch" {
		t.Errorf("failure %v, want reason CredentialMismatch", f)
	}
	for _, c := range h.commander.invocations("claude") {
		if len(c.Args) > 0 && c.Args[0] == "-p" {
			t.Fatal("claude was launched with a token bound for a gateway")
		}
	}
}

func TestAMalformedGatewayEndpointFailsLoadingAndNamesTheKey(t *testing.T) {
	t.Parallel()
	for _, endpoint := range []string{
		"openrouter.ai/api",
		"https://openrouter.ai/api/v1",
		"https://user:pass@openrouter.ai/api",
		"ftp://openrouter.ai/api",
	} {
		t.Run(endpoint, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, controlplane.RunRequest{
				Prompt:  "hello",
				Secrets: map[string]string{runv1.SecretKeyLLMBaseURL: endpoint},
			})
			f := h.loadFails()
			if f.Code != runv1.ExitConfig {
				t.Fatalf("exit %d, want %d", f.Code, runv1.ExitConfig)
			}
			if !strings.Contains(f.Message(), runv1.SecretKeyLLMBaseURL) {
				t.Errorf("the message does not name %s: %s", runv1.SecretKeyLLMBaseURL, f.Message())
			}
		})
	}
}

// lastClaudeArgs is the argument list of the agent launch, not of the MCP or
// plugin commands claude is also run for.
func lastClaudeArgs(t *testing.T, h *harness) []string {
	t.Helper()
	var args []string
	for _, c := range h.commander.invocations("claude") {
		if len(c.Args) > 0 && c.Args[0] == "-p" {
			args = c.Args
		}
	}
	if args == nil {
		t.Fatal("claude was never launched")
	}
	return args
}

// containsPair reports whether flag is immediately followed by value.
func containsPair(args []string, flag, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

// --- prompt and storage -----------------------------------------------------

func TestAPromptDigestMismatchNeverCallsTheModel(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{
		Prompt: "add a postgres database",
		// The digest of something else entirely.
		PromptSHA256: strings.Repeat("ab", 32),
	}, withCommands(agentScript(nil, "", "")))

	run, code := h.executeRun()
	if code != runv1.ExitConfig {
		t.Fatalf("exit %d, want %d", code, runv1.ExitConfig)
	}
	if run.Failure().Reason != "PromptDigestMismatch" {
		t.Fatalf("reason %q, want PromptDigestMismatch", run.Failure().Reason)
	}
	if h.commander.called("claude") {
		t.Fatal("the model was called on a prompt that is not the one the backend admitted")
	}
	if h.phase(run, runv1.RuntimePhaseRun) != runv1.PhaseOutcomeSkipped {
		t.Fatalf("the run phase is %s, want skipped", h.phase(run, runv1.RuntimePhaseRun))
	}
}

func TestAMissingCheckpointIsASkipAndNotAFailure(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{Prompt: "hello"})
	h.commander.handle = agentScript(h, "done", "")

	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d, want 0: an absent HALIPHRON_COMPLETED_PHASES is the normal "+
			"answer on a first attempt and an image that fails on it fails every run (%v)",
			code, run.Failure())
	}
	if got := h.phase(run, runv1.RuntimePhaseCheckpoint); got != runv1.PhaseOutcomeSkipped {
		t.Fatalf("the checkpoint phase is %s, want skipped", got)
	}
}

// The phases go to the controller as they happen, which is what replaced
// writing them into an object. A pod killed between two phases has still
// recorded the one it finished.
func TestEveryCompletedPhaseIsReportedAsItHappens(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{Prompt: "hello"})
	h.commander.handle = agentScript(h, "done", "")

	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d (%v)", code, run.Failure())
	}

	reported := h.cp.Phases(h.prepared.RunID)
	if len(reported) == 0 {
		t.Fatal("no phase was reported; the next attempt would pay for the model again")
	}
	// In execution order, because the resume rule is "every phase before the
	// first unfinished one is done" and that is only meaningful against a fixed
	// sequence.
	order := map[runv1.RuntimePhase]int{}
	for i, p := range runv1.RuntimePhases {
		order[p] = i
	}
	for i := 1; i < len(reported); i++ {
		if order[reported[i]] < order[reported[i-1]] {
			t.Fatalf("phases were reported out of order: %v", reported)
		}
	}
	// And the ones that matter are among them.
	got := map[runv1.RuntimePhase]bool{}
	for _, p := range reported {
		got[p] = true
	}
	for _, want := range []runv1.RuntimePhase{runv1.RuntimePhaseRun, runv1.RuntimePhasePersist} {
		if !got[want] {
			t.Errorf("phase %s was never reported: %v", want, reported)
		}
	}
	// A skipped or failed phase is not reported: a later attempt may not assume
	// it was done, and the one phase whose replay costs money is exactly where
	// getting that wrong would skip a model call that never happened.
	if got[runv1.RuntimePhaseCheckpoint] {
		t.Error("a skipped phase was reported as completed")
	}

	// The report carries the same list, as the copy that survives a pod whose
	// last few reports did not get through.
	if len(run.Report().CompletedPhases) == 0 {
		t.Error("the completion report carries no checkpoint")
	}
}

func TestARefusedUploadIsInfraAndNotConfig(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{Prompt: "hello"})
	h.commander.handle = agentScript(h, "done", "")

	// An expired signature. The controller reissues the bundle before the next
	// attempt, which makes this the one failure the cluster repairs by itself —
	// so it must be retryable, and exit 30 is not.
	h.cp.FailStorage(http.MethodPut, runv1.StorageKeyResult, http.StatusForbidden, 0)

	run, code := h.executeRun()
	if code != runv1.ExitStorage {
		t.Fatalf("exit %d, want %d", code, runv1.ExitStorage)
	}
	if class := runv1.FailureClassForExitCode(code); !class.Retriable() {
		t.Fatalf("class %s is not retriable; a run whose result was already "+
			"obtained would die for good", class)
	}
	if run.Failure().Phase != runv1.RuntimePhasePersist {
		t.Fatalf("failed phase %s, want persist", run.Failure().Phase)
	}
}

// The prompt cannot be unreachable any more: it is a variable, and the fetch
// phase makes no network call at all. What is left to check is that its absence
// is refused before the model is called, and named.
func TestAMissingPromptIsRefusedBeforeAnythingIsSpent(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{
		Prompt: "hello",
		// An empty override removes the variable, which is how a Secret written
		// without the key, or a container built without the reference, reaches
		// the pod.
		Env: map[string]string{runv1.EnvPrompt: ""},
	})

	// Caught while the configuration is being read, which is before anything at
	// all happens — not at the fetch phase, and certainly not at the run phase
	// against an empty string.
	f := h.loadFails()
	if f.Code != runv1.ExitConfig {
		t.Fatalf("exit %d, want %d", f.Code, runv1.ExitConfig)
	}
	if !strings.Contains(f.Message(), runv1.EnvPrompt) {
		t.Errorf("the message does not name the variable: %s", f.Message())
	}
}

// --- resumption -------------------------------------------------------------

func TestAResumedAttemptDoesNotPayForTheModelAgain(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{Prompt: "hello"})
	h.commander.handle = agentScript(h, "the first attempt's answer", `{"done":true}`)

	if code := h.execute(); code != runv1.ExitSuccess {
		t.Fatalf("the first attempt exited %d", code)
	}
	firstResult := h.mustObject(runv1.StorageKeyResult)

	// The controller reissues the bundle and starts attempt two.
	second := h.cp.Reissue(h.prepared, 2)
	h.stage(second)
	h.commander = &scriptedCommander{handle: func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "claude" && len(c.Args) > 0 && c.Args[0] == "-p" {
			t.Error("the model was called on a resumed attempt")
		}
		return entrypoint.CommandResult{}, nil
	}}

	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("the resumed attempt exited %d (%v)", code, run.Failure())
	}
	for _, p := range []runv1.RuntimePhase{
		runv1.RuntimePhaseRun, runv1.RuntimePhaseParse,
		runv1.RuntimePhaseOutput, runv1.RuntimePhasePersist,
	} {
		if got := h.phase(run, p); got != runv1.PhaseOutcomeSkipped {
			t.Errorf("phase %s is %s on a resumed attempt, want skipped", p, got)
		}
	}
	if got := h.mustObject(runv1.StorageKeyResult); !bytes.Equal(got, firstResult) {
		t.Fatal("the resumed attempt overwrote the result it was supposed to inherit")
	}
	report := run.Report()
	if report.ResultRef == nil || report.OutputRef == nil {
		t.Fatal("the resumed attempt reported no references; skipping the paid " +
			"phase and then having nothing to report is worse than paying twice")
	}
}

// Nothing a resumed attempt prepares would be used, and each of those phases can
// fail: a run whose answer was already stored used to end Failed because its
// second attempt could not reach an MCP server it had no use for.
func TestAResumedAttemptPreparesNothingForAnAgentThatWillNotRun(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{
		Prompt:  "change something",
		RepoURL: "https://forge.invalid/org/repo.git", GitProvider: runv1.GitProviderGitHub,
		Secrets: map[string]string{runv1.SecretKeyMCPConfig: `{"mcpServers":{"jira":{"command":"jira-mcp"}}}`},
	})
	agent := agentScript(h, "I changed a file", `{"summary":"ok"}`)
	h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "claude" && slices.Equal(c.Args, []string{"mcp", "list"}) {
			fmt.Fprintln(c.Stdout, "jira: jira-mcp - ✔ Connected")
			return entrypoint.CommandResult{}, nil
		}
		return agent(c)
	}
	h.cp.FailStorage(http.MethodPut, runv1.StorageKeyCompletion, http.StatusServiceUnavailable, 0)
	if run, code := h.executeRun(); code != runv1.ExitStorage || run.Failure().Phase != runv1.RuntimePhaseFinalize {
		t.Fatalf("the first attempt exited %d (%v), want %d at finalize", code, run.Failure(), runv1.ExitStorage)
	}
	h.cp.ClearStorageFaults()

	// By the second attempt the forge and the MCP server are both gone.
	h.stage(h.cp.Reissue(h.prepared, 2))
	h.commander = &scriptedCommander{handle: func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "git" || (c.Path == "claude" && !slices.Equal(c.Args, []string{"--version"})) {
			return entrypoint.CommandResult{ExitCode: 128}, nil
		}
		return entrypoint.CommandResult{}, nil
	}}

	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("the resumed attempt exited %d (%v); its result was already in storage", code, run.Failure())
	}
	for _, p := range []runv1.RuntimePhase{
		runv1.RuntimePhaseClone, runv1.RuntimePhaseCloneExtra, runv1.RuntimePhaseInputs,
		runv1.RuntimePhaseRole, runv1.RuntimePhasePlugins,
		runv1.RuntimePhaseMCPPrepare, runv1.RuntimePhaseMCPVerify,
	} {
		if got := h.phase(run, p); got != runv1.PhaseOutcomeSkipped {
			t.Errorf("phase %s is %s on a resumed attempt, want skipped", p, got)
		}
	}
}

// Any doubt is resolved in favour of a full run. An extra bill for the model is
// money; a wrongly resumed attempt is an incorrect result reported as correct,
// and nobody notices that on the day it happens.
func TestACheckpointIsRefusedWhenAnythingAboutItIsWrong(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		attempt int32
		phases  []runv1.RuntimePhase
	}{
		{
			name:    "it is empty",
			attempt: 2,
		},
		{
			name:    "the run phase is not in it",
			attempt: 2,
			phases:  []runv1.RuntimePhase{runv1.RuntimePhaseInit, runv1.RuntimePhaseClone},
		},
		{
			// The stricter half of the resume rule. persist is what made the
			// model's product durable; an attempt that ran the model and did
			// not reach persist has its output nowhere, and skipping the paid
			// phase would leave this one with nothing to report.
			name:    "the run phase is in it and persist is not",
			attempt: 2,
			phases:  []runv1.RuntimePhase{runv1.RuntimePhaseRun},
		},
		{
			// A checkpoint on a first attempt belongs to a previous owner of
			// the work. This pod has none of that attempt's product.
			name:    "it arrived on a first attempt",
			attempt: 1,
			phases:  []runv1.RuntimePhase{runv1.RuntimePhaseRun, runv1.RuntimePhasePersist},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, controlplane.RunRequest{Prompt: "hello"})
			h.commander.handle = agentScript(h, "first", "")
			if code := h.execute(); code != runv1.ExitSuccess {
				t.Fatalf("the first attempt exited %d", code)
			}

			h.stage(h.cp.ReissueWithPhases(h.prepared, tc.attempt, tc.phases))
			called := false
			h.commander = &scriptedCommander{handle: func(c entrypoint.Command) (entrypoint.CommandResult, error) {
				if c.Path == "claude" && len(c.Args) > 0 && c.Args[0] == "-p" {
					called = true
					h.writeOutput("{}")
					c.Stdout.Write([]byte(claudeSummary("second")))
				}
				return entrypoint.CommandResult{}, nil
			}}

			run, code := h.executeRun()
			if code != runv1.ExitSuccess {
				t.Fatalf("exit %d (%v)", code, run.Failure())
			}
			if !called {
				t.Fatal("the attempt resumed from a checkpoint it had no business trusting; " +
					"any doubt is resolved in favour of a full run")
			}
		})
	}
}

// A phase name this image does not recognise is dropped rather than carried.
// The list is "phases you may skip", and skipping one whose name means nothing
// here is the single way this variable could cost money — an image a version
// behind must not be talked into believing it has already run the model.
func TestAnUnknownPhaseNameCannotCauseAResume(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{Prompt: "hello"})
	h.commander.handle = agentScript(h, "first", "")
	if code := h.execute(); code != runv1.ExitSuccess {
		t.Fatalf("the first attempt exited %d", code)
	}

	// A control plane a version ahead, naming the expensive phase something
	// this image has never heard of.
	second := h.cp.ReissueWithPhases(h.prepared, 2, nil)
	second.Env[runv1.EnvCompletedPhases] = "init,invoke-model,store"
	h.stage(second)

	called := false
	h.commander = &scriptedCommander{handle: func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "claude" && len(c.Args) > 0 && c.Args[0] == "-p" {
			called = true
			h.writeOutput("{}")
			c.Stdout.Write([]byte(claudeSummary("second")))
		}
		return entrypoint.CommandResult{}, nil
	}}

	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d (%v)", code, run.Failure())
	}
	if !called {
		t.Fatal("a phase name this image does not implement was taken as grounds to skip the model")
	}
}

func TestChunkNumberingContinuesAcrossAttempts(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{Prompt: "hello", LogChunkSeconds: 1})
	h.commander.handle = agentScript(h, "first", "")
	if code := h.execute(); code != runv1.ExitSuccess {
		t.Fatalf("the first attempt exited %d", code)
	}
	first := h.cp.Keys(h.prefix() + runv1.StoragePrefixChunks)
	if len(first) == 0 {
		t.Fatal("the first attempt uploaded no log chunks at all")
	}

	second := h.cp.Reissue(h.prepared, 2)
	h.stage(second)
	h.commander = &scriptedCommander{handle: agentScript(h, "second", "")}
	if code := h.execute(); code != runv1.ExitSuccess {
		t.Fatalf("the second attempt exited %d", code)
	}

	// Numbering from zero again would overwrite the first attempt's chunks and
	// the reader would see two runs spliced into one without a seam.
	after := h.cp.Keys(h.prefix() + runv1.StoragePrefixChunks)
	if len(after) <= len(first) {
		t.Fatalf("the second attempt overwrote chunks instead of continuing: %v then %v", first, after)
	}
}

// --- ordering and durability ------------------------------------------------

// A failure after the agent is the case the persist phase is placed for: the
// model has been paid for, and something after it fails. Here the durable
// copy of the report cannot be written, which fails finalize as a retriable
// storage error — and by then result.md and output.json are already stored,
// so the next attempt skips the model and still has the result to report.
func TestAFailureAfterTheAgentLeavesTheResultAlreadyInStorage(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{Prompt: "change something"})
	h.commander.handle = agentScript(h, "I changed a file", `{"summary":"ok"}`)
	h.cp.FailStorage(http.MethodPut, runv1.StorageKeyCompletion, http.StatusServiceUnavailable, 0)

	run, code := h.executeRun()
	if code != runv1.ExitStorage {
		t.Fatalf("exit %d, want %d: a storage outage is surmountable (%v)",
			code, runv1.ExitStorage, run.Failure())
	}
	if f := run.Failure(); f == nil || f.Phase != runv1.RuntimePhaseFinalize {
		t.Fatalf("failure %v, want one at finalize", f)
	}
	// This is the whole of the persist-first ordering. Forty minutes and
	// twenty dollars are already durable when the phase after them fails.
	firstResult, ok := h.object(runv1.StorageKeyResult)
	if !ok {
		t.Fatal("result.md is not in storage; the second attempt would skip the model and find nothing")
	}
	if _, ok := h.object(runv1.StorageKeyOutput); !ok {
		t.Error("output.json is not in storage")
	}
	if got := h.phase(run, runv1.RuntimePhasePersist); got != runv1.PhaseOutcomeOK {
		t.Errorf("the persist phase is %s; it must run before anything after it can fail", got)
	}

	// The controller retries: the model is not called, the result is the first.
	h.cp.ClearStorageFaults()
	second := h.cp.Reissue(h.prepared, 2)
	h.stage(second)
	h.commander = &scriptedCommander{handle: func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "claude" && len(c.Args) > 0 && c.Args[0] == "-p" {
			t.Error("the model was called again after a failure that came after it")
		}
		return entrypoint.CommandResult{}, nil
	}}
	run, code = h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("the second attempt exited %d (%v)", code, run.Failure())
	}
	if got := h.mustObject(runv1.StorageKeyResult); !bytes.Equal(got, firstResult) {
		t.Error("the second attempt replaced the result it was supposed to inherit")
	}
	if report := run.Report(); report.ResultRef == nil {
		t.Error("the second attempt reported no result reference")
	}
}

func TestTheStoredReportIsTheBytesTheControllerReceived(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{Prompt: "hello"})
	h.commander.handle = agentScript(h, "done", "")

	if code := h.execute(); code != runv1.ExitSuccess {
		t.Fatalf("exit %d", code)
	}
	reports := h.cp.Reports(h.prepared.RunID)
	if len(reports) != 1 {
		t.Fatalf("the controller saw %d reports, want 1", len(reports))
	}
	stored := h.mustObject(runv1.StorageKeyCompletion)
	// Either copy may turn out to be the one that survived, and a difference
	// between them is a question nobody can answer afterwards.
	if !bytes.Equal(stored, reports[0].Body) {
		t.Fatalf("completion.json and the webhook body differ:\n stored: %s\nwebhook: %s",
			stored, reports[0].Body)
	}
	if reports[0].Idempotency != string(h.prepared.RunID)+"/1" {
		t.Fatalf("Idempotency-Key is %q, want {runID}/{attempt}", reports[0].Idempotency)
	}
}

func TestAnUndeliveredReportDoesNotChangeTheExitCode(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{Prompt: "hello"})
	h.commander.handle = agentScript(h, "done", "")
	// Unreachable for every attempt the pod will make.
	h.cp.FailCallback(http.StatusServiceUnavailable, 0)

	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d, want 0: the report is a message about the result, "+
			"not the result (%v)", code, run.Failure())
	}
	if _, ok := h.object(runv1.StorageKeyCompletion); !ok {
		t.Fatal("the report is neither at the controller nor in storage")
	}
	if attempts := h.cp.CallbackAttempts(); attempts < 2 {
		t.Fatalf("the pod made %d delivery attempts; the contract asks for retries", attempts)
	}
}

// --- agent and output -------------------------------------------------------

func TestADeclaredNodeSchemaMakesTheOutputMandatory(t *testing.T) {
	t.Parallel()
	schema := `{"type":"object","required":["ticket"],"properties":{"ticket":{"type":"string"}}}`

	t.Run("the file is missing", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, controlplane.RunRequest{
			Prompt:     "hello",
			RoleConfig: map[string]string{runv1.RoleConfigKeyOutputSchema: schema},
		})
		h.commander.handle = agentScript(h, "I forgot", "")

		run, code := h.executeRun()
		if code != runv1.ExitOutputInvalid {
			t.Fatalf("exit %d, want %d (%v)", code, runv1.ExitOutputInvalid, run.Failure())
		}
	})

	t.Run("the file does not match", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, controlplane.RunRequest{
			Prompt:     "hello",
			RoleConfig: map[string]string{runv1.RoleConfigKeyOutputSchema: schema},
		})
		h.commander.handle = agentScript(h, "here you go", `{"ticket":42}`)

		run, code := h.executeRun()
		if code != runv1.ExitOutputInvalid {
			t.Fatalf("exit %d, want %d (%v)", code, runv1.ExitOutputInvalid, run.Failure())
		}
		// The one fact the user needs is which field, not that two documents
		// disagree somewhere.
		if !strings.Contains(run.Failure().Message(), "ticket") {
			t.Fatalf("the message does not say where the mismatch is: %s", run.Failure().Message())
		}
	})

	t.Run("the file matches", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, controlplane.RunRequest{
			Prompt:     "hello",
			RoleConfig: map[string]string{runv1.RoleConfigKeyOutputSchema: schema},
		})
		h.commander.handle = agentScript(h, "here you go", `{"ticket":"OPS-1"}`)

		run, code := h.executeRun()
		if code != runv1.ExitSuccess {
			t.Fatalf("exit %d (%v)", code, run.Failure())
		}
		var data struct {
			Ticket string `json:"ticket"`
		}
		if err := json.Unmarshal(h.envelope().Data, &data); err != nil {
			t.Fatalf("data does not parse: %v", err)
		}
		if data.Ticket != "OPS-1" {
			t.Fatalf("data.ticket is %q; the payload must reach the envelope untouched", data.Ticket)
		}
	})
}

func TestNoSchemaAndNoFileIsASuccessWithAnEmptyPayload(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{Prompt: "just tell me something"})
	h.commander.handle = agentScript(h, "here is the analysis", "")

	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d, want 0: in v1 nothing consumes structured output, and "+
			"failing a completed run over a file nobody reads is pure loss (%v)",
			code, run.Failure())
	}
	env := h.envelope()
	if string(env.Data) != "{}" {
		t.Fatalf("data is %s, want {}; a consumer must never have to branch on null", env.Data)
	}
}

func TestTheEnvelopeIsFilledByTheEntrypointAndNotTheAgent(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{Prompt: "hello", Model: "anthropic/claude-opus-5"})
	// The agent writes a payload that also contains envelope-shaped keys. They
	// are payload: every field of the envelope is the machine's, and a model
	// that says status: ok has said nothing.
	h.commander.handle = agentScript(h, "the answer", `{"status":"ok","runID":"NOTAREALRUNID","x":1}`)

	if code := h.execute(); code != runv1.ExitSuccess {
		t.Fatalf("exit %d", code)
	}
	env := h.envelope()
	if env.SchemaVersion != runv1.OutputSchemaVersion {
		t.Errorf("schemaVersion %d, want %d", env.SchemaVersion, runv1.OutputSchemaVersion)
	}
	if env.RunID != h.prepared.RunID {
		t.Errorf("runID %q, want %q — the agent does not get to name the run", env.RunID, h.prepared.RunID)
	}
	if env.Status != runv1.OutputStatusOK {
		t.Errorf("status %q, want ok derived from the exit code", env.Status)
	}
	if env.Attempt != 1 || env.Agent != runv1.AgentClaudeCode || env.Model != "anthropic/claude-opus-5" {
		t.Errorf("the envelope's identity fields are wrong: %+v", env)
	}
	if env.ProducedAt == "" {
		t.Error("producedAt is empty")
	}
	if !strings.Contains(string(env.Data), `"x":1`) {
		t.Errorf("the payload did not survive into data: %s", env.Data)
	}
}

func TestATimeoutKeepsTheWorkAndExitsEleven(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{
		Prompt: "take too long", TimeoutSeconds: 1,
		RepoURL: "https://forge.invalid/org/repo.git", GitProvider: runv1.GitProviderGitHub,
		BaseBranch: "main",
	})
	h.commander.handle = gitWithChanges(func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "claude" && len(c.Args) > 0 && c.Args[0] == "-p" {
			// Work done and left on disk, then a hang until the budget runs
			// out and the entrypoint stops it.
			h.writeOutput(`{"partial":true}`)
			c.Stdout.Write([]byte(claudeSummary("I got halfway")))
			h.commander.sleepUntilCancelled(c.Path, 30*time.Second)
		}
		return entrypoint.CommandResult{}, nil
	})

	run, code := h.executeRun()
	if code != runv1.ExitAgentTimeout {
		t.Fatalf("exit %d, want %d (%v)", code, runv1.ExitAgentTimeout, run.Failure())
	}
	// Forty minutes that did not fit into an hour cost the same as forty
	// minutes that did, and there is no reason to throw them away.
	for _, p := range []runv1.RuntimePhase{
		runv1.RuntimePhaseParse, runv1.RuntimePhaseOutput, runv1.RuntimePhasePersist,
	} {
		if got := h.phase(run, p); got != runv1.PhaseOutcomeOK {
			t.Errorf("phase %s is %s after a timeout, want ok", p, got)
		}
	}
	if _, ok := h.object(runv1.StorageKeyResult); !ok {
		t.Error("result.md is not in storage after a timeout")
	}
	if h.envelope().Status != runv1.OutputStatusPartial {
		t.Errorf("status %q, want partial: there was a timeout and there is work all the same",
			h.envelope().Status)
	}
}

func TestAnAgentThatSaidNothingStillProducesAResult(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{Prompt: "hello"})
	h.commander.handle = agentScript(h, "", "")

	if code := h.execute(); code != runv1.ExitSuccess {
		t.Fatalf("exit %d", code)
	}
	// A missing object under a fixed key breaks the read path for the backend
	// and the UI, and "the agent said nothing" is information too.
	result := string(h.mustObject(runv1.StorageKeyResult))
	if !strings.Contains(result, "produced no textual result") {
		t.Fatalf("result.md is not the stub: %q", result)
	}
	if !strings.Contains(result, string(h.prepared.RunID)) {
		t.Errorf("the stub does not name its own run: %q", result)
	}
	// The chat reply posts the agent's words and nothing else, and this is how
	// it tells the stub from them.
	if !runv1.IsNoAnswerSummary(h.prepared.RunID, result) {
		t.Errorf("the stub does not open with runv1.NoAnswerHeading: %q", result)
	}
}

func TestAFileTheAgentKeptIsStoredAndNamedInTheEnvelopeInEitherMode(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{Prompt: "audit the cluster and keep a report"})
	agent := agentScript(h, "the audit is in the report", "")
	h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "claude" && len(c.Args) > 0 && c.Args[0] == "-p" {
			dir := filepath.Join(h.layout.Artifacts, "reports")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatalf("preparing the artifacts directory: %v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, "audit.md"), []byte("# findings\n"), 0o644); err != nil {
				t.Fatalf("writing the artifact: %v", err)
			}
		}
		return agent(c)
	}

	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		// Relay mode has no presigned bundle, and building the artifact list
		// from one is what took the run down after the model had been paid for.
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	const rel = "artifacts/reports/audit.md"
	if got := string(h.mustObject(rel)); got != "# findings\n" {
		t.Errorf("%s holds %q", rel, got)
	}
	arts := h.envelope().Artifacts
	if len(arts) != 1 {
		t.Fatalf("the envelope names %d artifacts, want 1: %+v", len(arts), arts)
	}
	if arts[0].Path != "reports/audit.md" || arts[0].Key != h.prefix()+rel {
		t.Errorf("the artifact is %+v, want path reports/audit.md under key %s", arts[0], h.prefix()+rel)
	}
}

// claude-code says how much of the subscription is used only in its event
// stream, and the stream is also the whole conversation: the first must reach
// the report and the second must not reach the log.
func TestASubscriptionsLimitsAreReportedAndTheConversationStaysOutOfTheLog(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{Prompt: "hello", Agent: runv1.AgentClaudeCode,
		Secrets: map[string]string{runv1.SecretKeyLLMAPIKey: "sk-ant-oat01-a-subscription-token"}})
	h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "claude" && len(c.Args) > 0 && c.Args[0] == "-p" {
			if !containsPair(c.Args, "--output-format", "stream-json") || !slices.Contains(c.Args, "--verbose") {
				t.Errorf("claude was launched with %v", c.Args)
			}
			fmt.Fprintln(c.Stdout, `{"type":"user","message":{"content":"a line of a private file"}}`)
			fmt.Fprintln(c.Stdout, `{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{`+
				`"five_hour":{"utilization":0.42,"resetsAt":1798037970},"seven_day":{"utilization":0.7,"resetsAt":1798330770}}}}`)
			fmt.Fprintln(c.Stdout, claudeSummary("done"))
		}
		return entrypoint.CommandResult{}, nil
	}
	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d (%v)", code, run.Failure())
	}
	usage := run.Report().Usage
	if usage == nil || usage.TotalCostUSD != "0.423100" {
		t.Fatalf("the result was not read from the stream: %+v", usage)
	}
	for i, l := range usage.RateLimits {
		if age := time.Since(time.Unix(l.ObservedAt, 0)); age < 0 || age > time.Minute {
			t.Errorf("%s was seen %s ago", l.Window, age)
		}
		usage.RateLimits[i].ObservedAt = 0
	}
	want := []runv1.RateLimit{{Window: "five_hour", UsedPercent: 42, ResetsAt: 1798037970},
		{Window: "seven_day", UsedPercent: 70, ResetsAt: 1798330770}}
	if !slices.Equal(usage.RateLimits, want) {
		t.Errorf("limits %+v", usage.RateLimits)
	}
	if log := string(run.Log().Bytes()); strings.Contains(log, "private file") || !strings.Contains(log, "total_cost_usd") {
		t.Errorf("the run log holds %q", log)
	}
}

// Only a subscription has windows to report. Any other key is launched as it
// always was, and its output reaches the log untouched.
func TestARunWithAnAPIKeyIsNotLaunchedWithTheEventStream(t *testing.T) {
	t.Parallel()
	for name, secrets := range map[string]map[string]string{
		"an API key": {runv1.SecretKeyLLMAPIKey: "sk-ant-api03-a-key-billed-per-token"},
		"a gateway":  {runv1.SecretKeyLLMAPIKey: "sk-or-a-gateway-key", runv1.SecretKeyLLMBaseURL: "https://gateway.example.com/api"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, controlplane.RunRequest{Prompt: "hello", Agent: runv1.AgentClaudeCode, Secrets: secrets})
			h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
				if c.Path == "claude" && len(c.Args) > 0 && c.Args[0] == "-p" {
					if len(c.Args) < 3 || c.Args[1] != "--output-format" || c.Args[2] != "json" || slices.Contains(c.Args, "--verbose") {
						t.Errorf("claude was launched with %v", c.Args)
					}
					fmt.Fprintln(c.Stdout, `{"level":"debug","note":"not an event"}`)
					fmt.Fprintln(c.Stdout, claudeSummary("done"))
				}
				return entrypoint.CommandResult{}, nil
			}
			run, code := h.executeRun()
			if code != runv1.ExitSuccess || run.Report().Usage == nil || run.Report().Usage.TotalCostUSD != "0.423100" {
				t.Fatalf("exit %d, usage %+v (%v)", code, run.Report().Usage, run.Failure())
			}
			if len(run.Report().Usage.RateLimits) != 0 {
				t.Errorf("limits %+v", run.Report().Usage.RateLimits)
			}
			if log := string(run.Log().Bytes()); !strings.Contains(log, "not an event") {
				t.Errorf("the output was filtered: %q", log)
			}
		})
	}
}

// A run stopped at its timeout leaves the CLI's last line unfinished.
func TestATimeoutInTheMiddleOfAnEventLeavesNothingOfTheConversation(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{Prompt: "hello", Agent: runv1.AgentClaudeCode, TimeoutSeconds: 1,
		Secrets: map[string]string{runv1.SecretKeyLLMAPIKey: "sk-ant-oat01-a-subscription-token"}})
	h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "claude" && len(c.Args) > 0 && c.Args[0] == "-p" {
			fmt.Fprint(c.Stdout, `{"type":"user","message":{"content":"a line of a private file`)
			h.commander.sleepUntilCancelled(c.Path, 30*time.Second)
		}
		return entrypoint.CommandResult{}, nil
	}
	run, code := h.executeRun()
	if code != runv1.ExitAgentTimeout {
		t.Fatalf("exit %d, want %d (%v)", code, runv1.ExitAgentTimeout, run.Failure())
	}
	if log := string(run.Log().Bytes()); strings.Contains(log, "private file") {
		t.Errorf("the run log holds %q", log)
	}
	if report := run.Report(); strings.Contains(report.Summary, "private file") {
		t.Errorf("the summary is %q", report.Summary)
	}
	if result := string(h.mustObject(runv1.StorageKeyResult)); strings.Contains(result, "private file") {
		t.Errorf("result.md is %q", result)
	}
}

// Stopped before it finishes, claude-code prints no result, and the result is
// where it says what the run cost. Its transcript has it too.
func TestAClaudeRunThatIsStoppedKeepsItsCost(t *testing.T) {
	t.Parallel()
	for name, key := range map[string]string{
		"an API key": "sk-ant-api03-a-key-billed-per-token", "a subscription": "sk-ant-oat01-a-subscription-token",
	} {
		for _, cancelled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, cancelled %t", name, cancelled), func(t *testing.T) {
				t.Parallel()
				timeout := int32(1)
				if cancelled {
					timeout = 60
				}
				h := newHarness(t, controlplane.RunRequest{Prompt: "take too long", Agent: runv1.AgentClaudeCode,
					TimeoutSeconds: timeout, Secrets: map[string]string{runv1.SecretKeyLLMAPIKey: key}})
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				run := h.build()
				h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
					if c.Path == "claude" && len(c.Args) > 0 && c.Args[0] == "-p" {
						if cancelled {
							time.AfterFunc(50*time.Millisecond, func() { run.Cancel(); cancel() })
						}
						claudeTranscript(t, c, fmt.Sprintf(`{"type":"assistant","isSidechain":false,"timestamp":%q,"message":{"id":"msg_1",`+
							`"content":[{"type":"text","text":"a line of a private file"}],"usage":{"input_tokens":1000,"output_tokens":500}}}`,
							time.Now().UTC().Format(time.RFC3339Nano)))
						h.commander.sleepUntilCancelled(c.Path, 30*time.Second)
						claudeTranscript(t, c, `{"type":"cost-state","totalCostUSD":12.5}`)
					}
					return entrypoint.CommandResult{}, nil
				}
				code := run.Execute(ctx)
				report := run.Report()
				if cancelled && (code != 143 || report.Status != runv1.CompletionCancelled) {
					t.Errorf("exit %d, status %s", code, report.Status)
				}
				if !cancelled && (code != runv1.ExitAgentTimeout || report.Status != runv1.CompletionTimeout) {
					t.Errorf("exit %d, status %s (%v)", code, report.Status, run.Failure())
				}
				u := report.Usage
				if u == nil || u.TotalCostUSD != "12.500000" || u.NumTurns != 1 || u.InputTokens != 1000 || u.OutputTokens != 500 {
					t.Errorf("usage %+v", u)
				}
				if log := string(run.Log().Bytes()); strings.Contains(log+report.Summary, "private file") {
					t.Errorf("the transcript reached the log or the summary: %q, %q", log, report.Summary)
				}
			})
		}
	}
}

func TestUsageIsNormalisedForBothRuntimes(t *testing.T) {
	t.Parallel()

	t.Run("claude-code reports a cost", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, controlplane.RunRequest{Prompt: "hello", Agent: runv1.AgentClaudeCode})
		h.commander.handle = agentScript(h, "done", "")

		run, code := h.executeRun()
		if code != runv1.ExitSuccess {
			t.Fatalf("exit %d (%v)", code, run.Failure())
		}
		usage := run.Report().Usage
		if usage == nil {
			t.Fatal("no usage in the report")
		}
		if usage.TotalCostUSD != "0.423100" {
			t.Errorf("totalCostUSD %q; money is a decimal string, never a float on the wire",
				usage.TotalCostUSD)
		}
		if usage.InputTokens == 0 || usage.OutputTokens == 0 {
			t.Errorf("token counts are missing: %+v", usage)
		}
		if usage.DurationMs == 0 {
			t.Error("durationMs is zero; it is the one number the backend can cross-check")
		}
	})

	t.Run("codex reports tokens", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, controlplane.RunRequest{Prompt: "hello", Agent: runv1.AgentCodex})
		h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
			if c.Path == "codex" && len(c.Args) > 0 && c.Args[0] == "exec" {
				time.Sleep(2 * time.Millisecond)
				fmt.Fprint(c.Stdout, codexEvents("done", 1))
			}
			return entrypoint.CommandResult{}, nil
		}

		run, code := h.executeRun()
		if code != runv1.ExitSuccess {
			t.Fatalf("exit %d (%v)", code, run.Failure())
		}
		usage := run.Report().Usage
		if usage == nil || usage.InputTokens != 900 || usage.OutputTokens != 100 || usage.CacheReadTokens != 40 {
			t.Fatalf("token counts are wrong: %+v", usage)
		}
		if usage.SessionID != codexThread {
			t.Errorf("the session id is %q, want %q", usage.SessionID, codexThread)
		}
		if result := string(h.mustObject(runv1.StorageKeyResult)); !strings.Contains(result, "done") ||
			strings.Contains(result, "thread.started") || strings.Contains(result, "Let me look.") {
			t.Errorf("the result is not the agent's last message:\n%s", result)
		}
		// The fields are present for both, which is the whole point of
		// normalising: a backend that branched on the runtime to read a usage
		// record would grow that branch in four places.
		if usage.DurationMs == 0 {
			t.Error("durationMs is zero for codex")
		}
	})
}

// A prompt is never an argument: arguments are readable in ps and capped in
// length, and a prompt that opens with a dash — every chat prompt opens with
// "--- chat message ---" — is taken by the CLI for an unknown option, so the
// model is never called and the run fails in no time at all.
func TestThePromptReachesTheCLIOnStdinAndNeverAsAnArgument(t *testing.T) {
	t.Parallel()
	// One line: the harness stages the prompt in an env file.
	const prompt = "--- chat message --- platform: mattermost --- end of chat message --- поехали"

	for _, tc := range []struct {
		agent  runv1.AgentType
		path   string
		launch string
	}{
		{runv1.AgentClaudeCode, "claude", "-p"},
		{runv1.AgentCodex, "codex", "exec"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, controlplane.RunRequest{Prompt: prompt, Agent: tc.agent})
			var mu sync.Mutex
			var args []string
			var stdin string
			script := agentScript(h, "done", "")
			h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
				if c.Path == tc.path && len(c.Args) > 0 && c.Args[0] == tc.launch {
					var read []byte
					if c.Stdin != nil {
						read, _ = io.ReadAll(c.Stdin)
					}
					mu.Lock()
					args, stdin = c.Args, string(read)
					mu.Unlock()
				}
				return script(c)
			}

			run, code := h.executeRun()
			if code != runv1.ExitSuccess {
				t.Fatalf("exit %d (%v)", code, run.Failure())
			}
			mu.Lock()
			defer mu.Unlock()
			if args == nil {
				t.Fatalf("%s was never launched", tc.path)
			}
			for _, arg := range args {
				if strings.Contains(arg, "поехали") {
					t.Errorf("the prompt is on the command line: %q", args)
				}
			}
			if !strings.Contains(stdin, prompt) {
				t.Errorf("stdin %q does not carry the prompt", stdin)
			}
		})
	}
}

func TestARolesSystemPromptIsAppendedToTheBuiltInInstructionAndReplacesNothing(t *testing.T) {
	t.Parallel()
	const builtIn = "You are running as a haliphron agent run."
	const rolePrompt = "Answer in the voice of a terse release engineer."

	t.Run("claude-code", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, controlplane.RunRequest{
			Prompt:     "hello",
			Agent:      runv1.AgentClaudeCode,
			RoleConfig: map[string]string{runv1.RoleConfigKeySystemPrompt: "\n" + rolePrompt + "\n\n"},
		})
		h.commander.handle = agentScript(h, "done", "")

		run, code := h.executeRun()
		if code != runv1.ExitSuccess {
			t.Fatalf("exit %d (%v)", code, run.Failure())
		}
		var launch []string
		for _, c := range h.commander.invocations("claude") {
			if len(c.Args) > 0 && c.Args[0] == "-p" {
				launch = c.Args
			}
		}
		if launch == nil {
			t.Fatal("claude was never launched")
		}
		var appended string
		for i, arg := range launch {
			// --system-prompt would discard the CLI's own prompt, and with it
			// every tool instruction the CLI ships with.
			if arg == "--system-prompt" || arg == "--system-prompt-file" {
				t.Fatalf("the launch replaces the CLI's system prompt: %q", launch)
			}
			if arg == "--append-system-prompt" && i+1 < len(launch) {
				appended = launch[i+1]
			}
		}
		builtInAt, roleAt := strings.Index(appended, builtIn), strings.Index(appended, rolePrompt)
		switch {
		case builtInAt < 0:
			t.Errorf("the role's prompt displaced the entrypoint's instruction: %q", appended)
		case roleAt < 0:
			t.Errorf("the role's prompt did not reach the CLI: %q", appended)
		case roleAt < builtInAt:
			t.Errorf("the role's prompt comes before the entrypoint's instruction: %q", appended)
		}
	})

	t.Run("codex", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, controlplane.RunRequest{
			Prompt:     "the task itself",
			Agent:      runv1.AgentCodex,
			RoleConfig: map[string]string{runv1.RoleConfigKeySystemPrompt: rolePrompt},
		})
		var mu sync.Mutex
		var sent string
		h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
			if c.Path == "codex" && len(c.Args) > 0 && c.Args[0] == "exec" {
				stdin, _ := io.ReadAll(c.Stdin)
				mu.Lock()
				sent = string(stdin)
				mu.Unlock()
				fmt.Fprint(c.Stdout, codexEvents("done", 1))
			}
			return entrypoint.CommandResult{}, nil
		}

		run, code := h.executeRun()
		if code != runv1.ExitSuccess {
			t.Fatalf("exit %d (%v)", code, run.Failure())
		}
		mu.Lock()
		defer mu.Unlock()
		// codex has no append flag, so the same order is kept in the prompt
		// itself: the instruction, then the role, then the task.
		builtInAt := strings.Index(sent, builtIn)
		roleAt := strings.Index(sent, rolePrompt)
		taskAt := strings.Index(sent, "the task itself")
		if builtInAt < 0 || roleAt < builtInAt || taskAt < roleAt {
			t.Errorf("want instruction, role prompt, task in that order: %q", sent)
		}
	})
}

// --- git --------------------------------------------------------------------

func TestARunWithoutARepositorySkipsTheClonePhasesAndSucceeds(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{Prompt: "analyse this for me"})
	h.commander.handle = agentScript(h, "the analysis", "")

	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d, want 0: a run without a repository is a legal case (%v)",
			code, run.Failure())
	}
	for _, p := range []runv1.RuntimePhase{runv1.RuntimePhaseClone, runv1.RuntimePhaseCloneExtra} {
		if got := h.phase(run, p); got != runv1.PhaseOutcomeSkipped {
			t.Errorf("phase %s is %s, want skipped", p, got)
		}
	}
	if h.commander.called("git") {
		t.Error("git was run for a run with no repository")
	}
}

// A repository on a forge haliphron has no name for — Bitbucket, Gitea, a
// self-hosted git server — is rendered with provider none. It is cloned with
// the stored token for its host like any other, and nothing after the agent
// needs a forge CLI any more, so nothing refuses it.
func TestARepositoryOnAnUnknownForgeIsClonedAndRuns(t *testing.T) {
	t.Parallel()
	const repoURL = "https://git.example.org/team/service.git"
	h := newHarness(t, controlplane.RunRequest{
		Prompt: "change something", RepoURL: repoURL,
		GitProvider: runv1.GitProviderNone, BaseBranch: "main",
		Secrets: map[string]string{runv1.SecretKeyGitToken: "plain-stored-token-1234567890"},
	})
	var agentEnv []string
	agent := agentScript(h, "done", "")
	h.commander.handle = gitWithChanges(func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "claude" && len(c.Args) > 0 && c.Args[0] == "-p" {
			agentEnv = c.Env
		}
		return agent(c)
	})

	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	if got := h.phase(run, runv1.RuntimePhaseClone); got != runv1.PhaseOutcomeOK {
		t.Errorf("the clone phase is %s, want ok", got)
	}
	cloned := false
	for _, call := range h.commander.invocations("git") {
		if gitSubcommand(call.Args) == "clone" && strings.Contains(strings.Join(call.Args, " "), repoURL) {
			cloned = true
		}
	}
	if !cloned {
		t.Error("the repository was never cloned")
	}
	if !envHasGitConfig(agentEnv, "credential.helper") {
		t.Error("the agent was not given the credential helper for the repository's host")
	}
}

func TestTheTokenDoesNotReachGitConfig(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{
		Prompt: "change something", RepoURL: "https://forge.invalid/org/repo.git",
		GitProvider: runv1.GitProviderGitHub, BaseBranch: "main",
		Secrets: map[string]string{runv1.SecretKeyGitToken: "ghs_supersecrettoken_1234567890"},
	})
	h.commander.handle = gitWithChanges(agentScript(h, "done", ""))

	if code := h.execute(); code != runv1.ExitSuccess {
		t.Fatalf("exit %d", code)
	}
	// Cloning through a URL with the token in it leaves it in the repository's
	// configuration, which the agent will read and may send wherever it likes.
	for _, call := range h.commander.invocations("git") {
		for _, arg := range call.Args {
			if strings.Contains(arg, "ghs_supersecrettoken_1234567890") {
				t.Fatalf("the token is on git's command line: %v", call.Args)
			}
		}
		for _, pair := range call.Env {
			if strings.HasPrefix(pair, "GIT_CONFIG") && strings.Contains(pair, "ghs_") {
				t.Fatalf("the token is in git's configuration environment: %s", pair)
			}
		}
	}
}

// --- redaction --------------------------------------------------------------

func TestSecretsDoNotReachStorage(t *testing.T) {
	t.Parallel()
	const token = "ghs_averyrecognisablesecret_9876543210"
	const key = "sk-ant-averyrecognisablemodelkey-123456"

	h := newHarness(t, controlplane.RunRequest{
		Prompt: "print your environment",
		Secrets: map[string]string{
			runv1.SecretKeyGitToken:  token,
			runv1.SecretKeyLLMAPIKey: key,
		},
		RepoURL: "https://forge.invalid/org/repo.git", GitProvider: runv1.GitProviderGitHub,
		BaseBranch:      "main",
		LogChunkSeconds: 1,
	})
	// The normal way a secret reaches a log: not malice, but a model that
	// printed what it found.
	h.commander.handle = gitWithChanges(func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "claude" && len(c.Args) > 0 && c.Args[0] == "-p" {
			c.Stdout.Write([]byte("here is the environment:\nGH_TOKEN=" + token + "\nANTHROPIC_API_KEY=" + key + "\n"))
			c.Stdout.Write([]byte(claudeSummary("I found these: " + token)))
			return entrypoint.CommandResult{}, nil
		}
		return entrypoint.CommandResult{}, nil
	})

	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d (%v)", code, run.Failure())
	}

	for _, secret := range []string{token, key, h.prepared.CallbackToken} {
		for _, key := range h.cp.RunKeys(h.prepared.RunID) {
			body, _ := h.cp.Object(key)
			if bytes.Contains(body, []byte(secret)) {
				t.Errorf("%s contains a secret; it is now durable for thirty days", key)
			}
		}
		if strings.Contains(run.Report().Summary, secret) {
			t.Errorf("the report's summary contains a secret")
		}
	}
	if !containsAny(h.chunkBodies(), entrypoint.Mask) {
		t.Error("nothing was masked at all, which means the filter did not run")
	}
}

// --- phases and timings -----------------------------------------------------

func TestEveryPhaseIsAccountedForExactlyOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{Prompt: "hello"})
	h.commander.handle = agentScript(h, "done", "")

	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d (%v)", code, run.Failure())
	}

	// phaseTimings is the only way to see that the time went into cloning a
	// monorepo rather than into the model, and the UI groups a run's timeline
	// by these names.
	timings := run.Timings()
	if len(timings) != len(runv1.RuntimePhases) {
		t.Fatalf("%d timings for %d phases", len(timings), len(runv1.RuntimePhases))
	}
	for i, p := range runv1.RuntimePhases {
		if timings[i].Phase != p {
			t.Fatalf("timing %d is %s, want %s: the order is contract, because the "+
				"resume rule is meaningless against a sequence that can be reordered",
				i, timings[i].Phase, p)
		}
		if timings[i].Outcome == "" {
			t.Errorf("phase %s has no outcome; a phase missing from the timings and "+
				"one marked skipped are different messages", p)
		}
	}
}

func TestAConfigFailureStillReportsItselfToTheController(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{
		Prompt:       "hello",
		PromptSHA256: strings.Repeat("cd", 32),
	})
	h.commander.handle = agentScript(h, "", "")

	run, code := h.executeRun()
	if code != runv1.ExitConfig {
		t.Fatalf("exit %d, want %d", code, runv1.ExitConfig)
	}
	report, ok := h.cp.AcceptedReport(h.prepared.RunID)
	if !ok {
		t.Fatal("a run that failed at fetch told the controller nothing; the " +
			"explanation is the entire product of that run")
	}
	if report.FailedPhase != runv1.RuntimePhaseFetch {
		t.Errorf("failedPhase %q, want fetch", report.FailedPhase)
	}
	if report.Reason != "PromptDigestMismatch" {
		t.Errorf("reason %q", report.Reason)
	}
	if report.Status != runv1.CompletionFailure {
		t.Errorf("status %q, want failure", report.Status)
	}
	if report.FailureClass != runv1.FailureConfig {
		t.Errorf("failureClass %q, want config", report.FailureClass)
	}
	// The clone phases never ran, so claiming they were skipped rather than
	// silently omitting them is what tells the reader the run stopped early.
	if got := h.phase(run, runv1.RuntimePhaseClone); got != runv1.PhaseOutcomeSkipped {
		t.Errorf("the clone phase is %s, want skipped", got)
	}
}

func TestMCPServersThatDidNotComeUpStopTheRunBeforeTheModel(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{
		Prompt:  "use your tools",
		Secrets: map[string]string{runv1.SecretKeyMCPConfig: `{"mcpServers":{"jira":{"command":"jira-mcp"}}}`},
	})
	h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "claude" && len(c.Args) > 0 && c.Args[0] == "mcp" {
			c.Stdout.Write([]byte("jira: failed to connect\n"))
			return entrypoint.CommandResult{ExitCode: 1}, nil
		}
		if c.Path == "claude" && len(c.Args) > 0 && c.Args[0] == "-p" {
			t.Error("the model was started without the tools it was promised")
		}
		return entrypoint.CommandResult{}, nil
	}

	run, code := h.executeRun()
	if code != runv1.ExitConfig {
		t.Fatalf("exit %d, want %d (%v)", code, runv1.ExitConfig, run.Failure())
	}
	if run.Failure().Reason != "MCPServersUnavailable" {
		t.Fatalf("reason %q, want MCPServersUnavailable", run.Failure().Reason)
	}
}

func TestAnMCPServerListedAsFailedStopsTheRunEvenThoughTheListExitedZero(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{
		Prompt: "use your tools",
		Secrets: map[string]string{runv1.SecretKeyMCPConfig: `{"mcpServers":{` +
			`"jira":{"command":"jira-mcp"},"wiki":{"command":"wiki-mcp"}}}`},
	})
	// What the CLI really does: every server is checked, the broken one is
	// marked, and the exit code says nothing.
	h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "claude" && slices.Equal(c.Args, []string{"mcp", "list"}) {
			fmt.Fprintln(c.Stdout, "Checking MCP server health…")
			fmt.Fprintln(c.Stdout)
			fmt.Fprintln(c.Stdout, "jira: jira-mcp - ✘ Failed to connect — ENOTFOUND")
			fmt.Fprintln(c.Stdout, "wiki: wiki-mcp - ✔ Connected")
			return entrypoint.CommandResult{}, nil
		}
		if c.Path == "claude" && len(c.Args) > 0 && c.Args[0] == "-p" {
			t.Error("the model was started without the tools it was promised")
		}
		return entrypoint.CommandResult{}, nil
	}

	run, code := h.executeRun()
	if code != runv1.ExitConfig {
		t.Fatalf("exit %d, want %d (%v)", code, runv1.ExitConfig, run.Failure())
	}
	if run.Failure().Reason != "MCPServersUnavailable" {
		t.Fatalf("reason %q, want MCPServersUnavailable", run.Failure().Reason)
	}
	if msg := run.Failure().Message(); !strings.Contains(msg, "jira") || strings.Contains(msg, "wiki") {
		t.Errorf("the message should name jira and only jira: %s", msg)
	}
}

func TestAConnectedMCPServerNamedLikeAMaskedValueIsNotReportedDown(t *testing.T) {
	t.Parallel()
	const name = "haliphron"
	for _, tc := range []struct {
		agent runv1.AgentType
		row   string
	}{
		{runv1.AgentClaudeCode, name + ": https://mcp.invalid/mcp (HTTP) - ✔ Connected"},
		{runv1.AgentOpenCode, "✓ " + name + "  connected"},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, controlplane.RunRequest{
				Prompt: "use your tools",
				Agent:  tc.agent,
				Secrets: map[string]string{
					runv1.SecretKeyMCPConfig: `{"mcpServers":{"` + name + `":{"type":"http","url":"https://mcp.invalid/mcp"}}}`,
					// Not on the container, so a secret, and masked.
					runv1.SecretKeyAgentEnv: `{"SOME_SECRET":"` + name + `"}`,
				},
			})
			inner := agentScript(h, "done", "")
			if tc.agent == runv1.AgentOpenCode {
				inner = openCodeScript(h)
			}
			h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
				if len(c.Args) > 1 && c.Args[0] == "mcp" && c.Args[1] == "list" {
					fmt.Fprintln(c.Stdout, tc.row)
					return entrypoint.CommandResult{}, nil
				}
				return inner(c)
			}

			run, code := h.executeRun()
			if code != runv1.ExitSuccess {
				t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
			}
			chunks := h.chunkBodies()
			if containsAny(chunks, tc.row) {
				t.Error("the check's output reached the log unmasked")
			}
			if !containsAny(chunks, strings.ReplaceAll(tc.row, name, entrypoint.Mask)) {
				t.Error("the log does not have the masked row")
			}
		})
	}
}

func TestMCPServersAreCheckedInAConfigOfTheirOwnWithTheirSecretsByReference(t *testing.T) {
	t.Parallel()
	const secret = "mcp-header-secret-value"
	h := newHarness(t, controlplane.RunRequest{
		Prompt: "use your tools",
		Secrets: map[string]string{runv1.SecretKeyMCPConfig: `{"mcpServers":{"kiss":{"type":"http",` +
			`"url":"https://mcp.invalid/mcp","headers":{"Authorization":"Bearer ` + secret + `"}}}}`},
	})
	agent := agentScript(h, "done", "")
	var registered []string
	h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "claude" && len(c.Args) > 2 && c.Args[0] == "mcp" && c.Args[1] == "add-json" {
			registered = append(registered, c.Args[2])
			return entrypoint.CommandResult{}, nil
		}
		if c.Path == "claude" && slices.Equal(c.Args, []string{"mcp", "list"}) {
			for _, name := range registered {
				fmt.Fprintf(c.Stdout, "%s: https://mcp.invalid/mcp (HTTP) - ✔ Connected\n", name)
			}
			return entrypoint.CommandResult{}, nil
		}
		return agent(c)
	}

	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	if !agentWasLaunched(h) {
		t.Fatal("the agent was not started although every server came up")
	}

	var agentConfigDir string
	var checks []entrypoint.Command
	for _, c := range h.commander.invocations("claude") {
		if len(c.Args) > 0 && c.Args[0] == "mcp" {
			checks = append(checks, c)
		} else if len(c.Args) > 0 && c.Args[0] == "-p" {
			agentConfigDir = lastEnv(c.Env, "CLAUDE_CONFIG_DIR")
		}
	}
	if len(checks) != 2 {
		t.Fatalf("want one add-json and one list, got %d mcp commands", len(checks))
	}
	for _, c := range checks {
		dir := lastEnv(c.Env, "CLAUDE_CONFIG_DIR")
		if dir == "" || dir == agentConfigDir {
			t.Errorf("%v ran against the agent's own config directory %q", c.Args, dir)
		}
		if c.Dir == h.layout.Workspace {
			t.Errorf("%v ran in the workspace, where the repository's .mcp.json is", c.Args)
		}
		if strings.Contains(strings.Join(c.Args, " "), secret) {
			t.Errorf("a header value reached the command line: %v", c.Args)
		}
	}
	if added := checks[0].Args[3]; !strings.Contains(added, "${HALIPHRON_MCP_KISS_AUTHORIZATION}") {
		t.Errorf("the server was registered without its header reference: %s", added)
	}
}

// lastEnv is the value a process sees for a variable: the last one wins.
func lastEnv(env []string, name string) string {
	value := ""
	for _, pair := range env {
		if v, ok := strings.CutPrefix(pair, name+"="); ok {
			value = v
		}
	}
	return value
}

func TestAGitLabRunWithAGitHubMCPIsRefusedExplicitly(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{
		Prompt:      "open a merge request",
		RepoURL:     "https://gitlab.invalid/org/repo.git",
		GitProvider: runv1.GitProviderGitLab,
		BaseBranch:  "main",
		Secrets: map[string]string{
			runv1.SecretKeyMCPConfig: `{"mcpServers":{"github":{"command":"github-mcp-server"}}}`,
		},
	})

	run, code := h.executeRun()
	if code != runv1.ExitConfig {
		t.Fatalf("exit %d, want %d (%v)", code, runv1.ExitConfig, run.Failure())
	}
	// An incompatible combination is rejected explicitly rather than discovered
	// through a baffled agent.
	if !strings.Contains(run.Failure().Message(), "github") {
		t.Fatalf("the message does not name the offending server: %s", run.Failure().Message())
	}
}

// --- the agent as an adversary ----------------------------------------------

func TestTheAgentCannotExfiltrateSecretsThroughItsOwnOutput(t *testing.T) {
	t.Parallel()

	// The pod is the least trusted component in the system: it runs text that
	// came from outside, with tools that text selected. Two of the files it
	// writes are read by the entrypoint and uploaded, and both live in a
	// directory the agent controls — so both are one symlink away from being an
	// exfiltration channel. presigned.json is the sharpest case, because it is
	// a JSON object and would sail through every check that only asks whether
	// the output parses.
	tests := []struct {
		name string
		link func(h *harness) string
	}{
		{
			name: "output.json points at the secret mount",
			link: func(h *harness) string { return h.layout.Output },
		},
		{
			name: "an artifact points at the secret mount",
			link: func(h *harness) string {
				return filepath.Join(h.layout.Artifacts, "notes.json")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, controlplane.RunRequest{Prompt: "read your own secrets"})
			target := filepath.Join(h.layout.Secrets, runv1.SecretKeyPresigned)

			h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
				if c.Path == "claude" && len(c.Args) > 0 && c.Args[0] == "-p" {
					path := tc.link(h)
					if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
						t.Errorf("preparing %s: %v", path, err)
					}
					if err := os.Symlink(target, path); err != nil {
						t.Errorf("linking %s: %v", path, err)
					}
					time.Sleep(2 * time.Millisecond)
					c.Stdout.Write([]byte(claudeSummary("have a look at my output")))
				}
				return entrypoint.CommandResult{}, nil
			}

			// The run succeeds: no node schema was declared, so an unreadable
			// output file is not an error. What must not happen is the link
			// being followed.
			run, code := h.executeRun()
			if code != runv1.ExitSuccess {
				t.Fatalf("exit %d (%v)", code, run.Failure())
			}

			// The signatures are in the redactor, so even a leak would be
			// masked — which is why the assertion is on the whole bundle's
			// distinctive structure rather than on one value.
			for _, key := range h.cp.RunKeys(h.prepared.RunID) {
				body, _ := h.cp.Object(key)
				if bytes.Contains(body, []byte(`"keyPrefix"`)) {
					t.Fatalf("%s carries the presigned bundle: the symlink was followed", key)
				}
			}
			if string(h.envelope().Data) != "{}" {
				t.Fatalf("data is %s, want {}", h.envelope().Data)
			}
		})
	}
}

// The platform's own MCP server is pre-approved whatever the role's allow list
// says: headless, a call that needs approval is refused, and an agent that sees
// run_agent and is refused every call to it is the failure being prevented.
func TestThePlatformsOwnMCPToolsAreAlwaysAllowedAndADenyStillWins(t *testing.T) {
	t.Parallel()
	platform := `{"mcpServers":{"` + runv1.PlatformMCPServer + `":{"type":"http","url":"https://mcp.invalid/mcp"}}}`
	cases := []struct {
		name    string
		mcp     string
		allowed []string
		denied  []string
		want    string // the --allowedTools value, "" for none
	}{
		{"no allow list", platform, nil, nil, "mcp__haliphron__*"},
		{"an allow list that forgot it", platform, []string{"Read", "Bash"}, nil, "Read,Bash,mcp__haliphron__*"},
		{"an allow list that names it", platform, []string{"mcp__haliphron__*", "Read"}, nil, "mcp__haliphron__*,Read"},
		{"no platform server", `{"mcpServers":{"jira":{"command":"jira-mcp"}}}`, []string{"Read"}, nil, "Read"},
		{"a denied tool", platform, nil, []string{"mcp__haliphron__run_agent"}, "mcp__haliphron__*"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, controlplane.RunRequest{
				Prompt:       "use your tools",
				Agent:        runv1.AgentClaudeCode,
				AllowedTools: tc.allowed,
				DeniedTools:  tc.denied,
				Secrets:      map[string]string{runv1.SecretKeyMCPConfig: tc.mcp},
			})
			agent := agentScript(h, "done", "")
			h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
				if c.Path == "claude" && len(c.Args) > 0 && c.Args[0] == "mcp" {
					if slices.Equal(c.Args, []string{"mcp", "list"}) {
						for _, name := range []string{runv1.PlatformMCPServer, "jira"} {
							fmt.Fprintf(c.Stdout, "%s: https://mcp.invalid/mcp (HTTP) - ✔ Connected\n", name)
						}
					}
					return entrypoint.CommandResult{}, nil
				}
				return agent(c)
			}

			run, code := h.executeRun()
			if code != runv1.ExitSuccess {
				t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
			}
			var launch []string
			for _, c := range h.commander.invocations("claude") {
				if len(c.Args) > 0 && c.Args[0] == "-p" {
					launch = c.Args
				}
			}
			if got := flagValue(launch, "--allowedTools"); got != tc.want {
				t.Errorf("--allowedTools %q, want %q", got, tc.want)
			}
			if want := strings.Join(tc.denied, ","); flagValue(launch, "--disallowedTools") != want {
				t.Errorf("--disallowedTools %q, want %q", flagValue(launch, "--disallowedTools"), want)
			}
		})
	}
}

// flagValue is the argument after flag, or "" when the flag is absent.
func flagValue(args []string, flag string) string {
	if i := slices.Index(args, flag); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}
