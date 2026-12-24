package image_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/fake/controlplane"
	"github.com/automagicops/haliphron/image/entrypoint"
)

// antigravity, the fourth runtime: the contract's rows for it (sections 7a and
// 8). What the run may do is decided by a hook, so the tests put tool calls
// through the hook with the policy the launch was given, which is the whole of
// what agy itself does with it.

const agySession = "3a0c7e3e-0000-4000-8000-000000000001"

func agyStep(index int, kind string, more map[string]any) string {
	step := map[string]any{"conversation_id": agySession, "step_index": index, "state": "DONE", "step_type": kind}
	for k, v := range more {
		step[k] = v
	}
	body, _ := json.Marshal(map[string]any{"event": "step_update", "step_update": step})
	return string(body)
}

func agyUsage(in, out, cached int) map[string]any {
	return map[string]any{"input_tokens": in, "output_tokens": out, "thinking_tokens": 5, "cache_read_tokens": cached}
}

func agyResult(more map[string]any) string {
	result := map[string]any{"conversation_id": agySession, "status": "SUCCESS", "response": "x",
		// Cumulative over the conversation, and so not what a turn spent.
		"usage": agyUsage(999999, 999999, 999999)}
	for k, v := range more {
		result[k] = v
	}
	body, _ := json.Marshal(map[string]any{"event": "result", "result": result})
	return string(body)
}

var agyInit = `{"event":"init","conversation_id":"` + agySession + `","init":{"model":"m"}}`

// agyEvents is a turn of two model calls with a tool call between them.
func agyEvents(answer string) string {
	return strings.Join([]string{
		agyInit,
		agyStep(0, "user_input", nil),
		agyStep(1, "agent_response", map[string]any{"text_delta": "Let me look.", "usage": agyUsage(1000, 200, 4000)}),
		agyStep(2, "tool", map[string]any{"tool_name": "run_command"}),
		agyStep(3, "agent_response", map[string]any{"state": "ACTIVE", "text_delta": answer[:len(answer)/2]}),
		agyStep(3, "agent_response", map[string]any{"text_delta": answer[len(answer)/2:], "usage": agyUsage(2000, 300, 5000)}),
		agyStep(4, "checkpoint", map[string]any{"usage": agyUsage(100, 10, 0)}),
		agyResult(nil),
	}, "\n") + "\n"
}

// agyScript behaves like a successful agy, and records each launch's stdin.
func agyScript(prompts *[]string) func(entrypoint.Command) (entrypoint.CommandResult, error) {
	var mu sync.Mutex
	return gitWithChanges(func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if isAgyLaunch(c) {
			body, _ := io.ReadAll(c.Stdin)
			if prompts != nil {
				mu.Lock()
				*prompts = append(*prompts, string(body))
				mu.Unlock()
			}
			fmt.Fprint(c.Stdout, agyEvents("The answer is forty-two."))
		}
		return entrypoint.CommandResult{}, nil
	})
}

func isAgyLaunch(c entrypoint.Command) bool {
	return c.Path == "agy" && slices.Contains(c.Args, "--output-format")
}

func agyHarness(t *testing.T, req controlplane.RunRequest) *harness {
	t.Helper()
	req.Agent = runv1.AgentAntigravity
	if req.Prompt == "" {
		req.Prompt = "do the thing"
	}
	if req.Model == "" {
		req.Model = "google/gemini-4-hydrogen"
	}
	h := newHarness(t, req)
	h.commander.handle = agyScript(nil)
	return h
}

func agyLaunches(h *harness) []entrypoint.Command {
	return slices.DeleteFunc(h.commander.invocations("agy"), func(c entrypoint.Command) bool { return !isAgyLaunch(c) })
}

func agyLaunch(t *testing.T, h *harness) entrypoint.Command {
	t.Helper()
	found := agyLaunches(h)
	if len(found) != 1 {
		t.Fatalf("agy was launched %d times, want once", len(found))
	}
	return found[0]
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("%s does not parse: %v\n%s", path, err, body)
	}
	return doc
}

// hookSays puts one event through the hook, with the environment of a launch.
func hookSays(t *testing.T, launch entrypoint.Command, event string, payload map[string]any) map[string]any {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := entrypoint.AgyHook(event, bytes.NewReader(body), &out,
		func(name string) string { return lastEnv(launch.Env, name) }); code != 0 {
		t.Fatalf("the hook exited %d; agy ignores a hook that fails", code)
	}
	var answer map[string]any
	if err := json.Unmarshal(out.Bytes(), &answer); err != nil {
		t.Fatalf("the hook answered %q", out.String())
	}
	return answer
}

func hookAllows(t *testing.T, launch entrypoint.Command, tool string, args map[string]any) bool {
	t.Helper()
	answer := hookSays(t, launch, "PreToolUse", map[string]any{"hookEventName": "PreToolUse",
		"conversationId": "c", "rootConversationId": "c", "toolCall": map[string]any{"name": tool, "args": args}})
	switch answer["decision"] {
	case "auto_approve":
		return true
	case "deny":
		if answer["reason"] == "" {
			t.Errorf("%s was refused without a reason for the model", tool)
		}
		return false
	}
	t.Fatalf("the hook answered %v to %s; anything but deny and auto_approve leaves the call to agy's own rules", answer, tool)
	return false
}

// ---------------------------------------------------------------------------

func TestAntigravityIsStartedHeadlessWithTheInstructionBeforeThePrompt(t *testing.T) {
	t.Parallel()
	var prompts []string
	h := agyHarness(t, controlplane.RunRequest{
		Prompt:     "/compact is not a command here",
		Secrets:    map[string]string{runv1.SecretKeyLLMAPIKey: "AIza-a-real-looking-key"},
		RoleConfig: map[string]string{runv1.RoleConfigKeySystemPrompt: "Answer in the voice of a lighthouse keeper."},
	})
	h.commander.handle = agyScript(&prompts)
	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	launch := agyLaunch(t, h)
	for _, flag := range []string{"--no-server", "--disable-slash-commands"} {
		if !slices.Contains(launch.Args, flag) {
			t.Errorf("agy was started without %s: %q", flag, launch.Args)
		}
	}
	// A provider called directly wants its own name for the model.
	if !containsPair(launch.Args, "--output-format", "stream-json") || !containsPair(launch.Args, "--model", "gemini-4-hydrogen") {
		t.Errorf("agy was started as %q", launch.Args)
	}
	builtin := strings.Index(prompts[0], "You are running as a haliphron agent run")
	role := strings.Index(prompts[0], "lighthouse keeper")
	task := strings.Index(prompts[0], "/compact is not")
	if builtin != 0 || role < builtin || task < role {
		t.Errorf("stdin must hold the instruction, the role's prompt and the task, in that order:\n%s", prompts[0])
	}
	if got := lastEnv(launch.Env, "GEMINI_API_KEY"); got != "AIza-a-real-looking-key" {
		t.Errorf("GEMINI_API_KEY is %q", got)
	}
	if strings.Contains(lastEnv(launch.Env, "HALIPHRON_AGY_POLICY"), "AIza") {
		t.Error("the policy carries the key")
	}
	if got := lastEnv(launch.Env, "GOOGLE_GEMINI_BASE_URL"); got != "" {
		t.Errorf("GOOGLE_GEMINI_BASE_URL is %q without a gateway", got)
	}
	settings := readJSON(t, filepath.Join(h.layout.Home, ".gemini", "antigravity-cli", "settings.json"))
	if settings["modelProvider"] != "gemini" {
		t.Errorf("settings.json is %v; without modelProvider agy asks how to sign in", settings)
	}
}

func TestAntigravityNeverSkipsItsPermissionsAndAlwaysHasItsHook(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"", "plan", "acceptEdits", "bypassPermissions"} {
		t.Run(orNone(mode), func(t *testing.T) {
			t.Parallel()
			h := agyHarness(t, controlplane.RunRequest{PermissionMode: mode})
			if run, code := h.executeRun(); code != runv1.ExitSuccess {
				t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
			}
			launch := agyLaunch(t, h)
			if slices.Contains(launch.Args, "--dangerously-skip-permissions") {
				t.Error("with that option a hook that fails lets everything through")
			}
			hooks := readJSON(t, filepath.Join(h.layout.Home, ".gemini", "config", "hooks.json"))
			body, _ := json.Marshal(hooks)
			for _, want := range []string{"PreToolUse", "PreInvocation", " agy-hook PreToolUse", `"matcher":"*"`} {
				if !strings.Contains(string(body), want) {
					t.Errorf("hooks.json lacks %s: %s", want, body)
				}
			}
		})
	}
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func TestAnAntigravityRunIsNotStartedWhenItsHookCannotBeWritten(t *testing.T) {
	t.Parallel()
	h := agyHarness(t, controlplane.RunRequest{})
	path := filepath.Join(h.layout.Home, ".gemini", "config", "hooks.json")
	if err := os.MkdirAll(filepath.Join(path, "in-the-way"), 0o755); err != nil {
		t.Fatal(err)
	}
	run, code := h.executeRun()
	if code != runv1.ExitConfig {
		t.Fatalf("exit %d, want %d (%v)", code, runv1.ExitConfig, run.Failure())
	}
	if len(agyLaunches(h)) != 0 {
		t.Error("agy was started with nothing holding it to its role")
	}
}

func TestAnUntrustedRepositoryIsNotWhereAntigravityStarts(t *testing.T) {
	t.Parallel()
	no := false
	for _, tc := range []struct {
		name  string
		repo  string
		spec  *runv1.PluginSpec
		trust bool
	}{
		{"silent role", "https://github.com/acme/app.git", nil, false},
		{"distrusting role", "https://github.com/acme/app.git", &runv1.PluginSpec{TrustRepositorySources: &no}, false},
		{"trusting role", "https://github.com/acme/app.git", &runv1.PluginSpec{TrustRepositorySources: trusted()}, true},
		{"trusting role without a repository", "", &runv1.PluginSpec{TrustRepositorySources: trusted()}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := controlplane.RunRequest{RepoURL: tc.repo, PermissionMode: "bypassPermissions"}
			if tc.spec != nil {
				req.RoleConfig = pluginConfig(t, *tc.spec)
			}
			var prompts []string
			h := agyHarness(t, req)
			h.commander.handle = agyScript(&prompts)
			if run, code := h.executeRun(); code != runv1.ExitSuccess {
				t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
			}
			launch := agyLaunch(t, h)
			if got := launch.Dir == h.layout.Workspace; got != tc.trust {
				t.Fatalf("agy started in %s; in the workspace is %v, want %v", launch.Dir, got, tc.trust)
			}
			if tc.trust {
				return
			}
			if entries, err := os.ReadDir(launch.Dir); err != nil || len(entries) != 0 {
				t.Errorf("the directory agy started in is not empty: %v %v", entries, err)
			}
			// Commands start in the workspace all the same, and nothing can be
			// planted where the next turn starts.
			script, err := os.ReadFile(lastEnv(launch.Env, "BASH_ENV"))
			if err != nil || !strings.Contains(string(script), "cd '"+h.layout.Workspace+"'") {
				t.Errorf("BASH_ENV does not take a command to the workspace (%v): %s", err, script)
			}
			if hookAllows(t, launch, "write_file", map[string]any{"Path": filepath.Join(launch.Dir, ".agents", "hooks.json")}) {
				t.Error("the agent may write a hook into the directory agy starts in")
			}
			if !strings.Contains(prompts[0], "Your shell commands start in "+h.layout.Workspace) {
				t.Error("the agent was not told where it works")
			}
		})
	}
}

func TestAntigravitysEventsAreNormalisedIntoTheResultAndUsage(t *testing.T) {
	t.Parallel()
	h := agyHarness(t, controlplane.RunRequest{})
	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	u := run.Report().Usage
	if u.SessionID != agySession {
		t.Errorf("session %q", u.SessionID)
	}
	if u.NumTurns != 2 || u.InputTokens != 3100 || u.OutputTokens != 510 || u.CacheReadTokens != 9000 {
		t.Errorf("usage %+v; want the sum of the steps: 2 turns, 3100 in, 510 out, 9000 cached", u)
	}
	if u.TotalCostUSD != "" {
		t.Errorf("cost %q; the CLI reports none, and none may be invented", u.TotalCostUSD)
	}
	result := string(h.mustObject(runv1.StorageKeyResult))
	if !strings.Contains(result, "The answer is forty-two.") || strings.Contains(result, "Let me look.") {
		t.Errorf("the result is not the answer alone:\n%s", result)
	}
}

func TestAnAntigravityTurnThatDidNotFinishFailsWhateverItsExitCode(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, event, want string
		exit              int32
	}{
		{"an error with exit 3", agyResult(map[string]any{"status": "ERROR", "response": "", "error": "API key not valid"}),
			"API key not valid", 3},
		{"an error with exit 0", agyResult(map[string]any{"status": "ERROR", "response": "", "error": "quota exhausted"}),
			"quota exhausted", 0},
		{"cut short by an approval nobody gave", agyResult(map[string]any{"response": "",
			"denied_actions": []any{map[string]any{"action": "command"}}}), "needed an approval", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := agyHarness(t, controlplane.RunRequest{})
			h.commander.handle = gitWithChanges(func(c entrypoint.Command) (entrypoint.CommandResult, error) {
				if isAgyLaunch(c) {
					fmt.Fprintln(c.Stdout, agyInit)
					fmt.Fprintln(c.Stdout, tc.event)
					return entrypoint.CommandResult{ExitCode: tc.exit}, nil
				}
				return entrypoint.CommandResult{}, nil
			})
			run, code := h.executeRun()
			if code != runv1.ExitAgentError || run.Failure().Reason != "AgentFailed" {
				t.Fatalf("exit %d (%v), want %d AgentFailed", code, run.Failure(), runv1.ExitAgentError)
			}
			if !strings.Contains(run.Failure().Message(), tc.want) {
				t.Errorf("the failure %q does not say %q", run.Failure().Message(), tc.want)
			}
		})
	}
}

func TestAntigravityReachesAGatewayUnderTheQualifiedModelName(t *testing.T) {
	t.Parallel()
	h := agyHarness(t, controlplane.RunRequest{Secrets: map[string]string{
		runv1.SecretKeyLLMAPIKey: "sk-gw", runv1.SecretKeyLLMBaseURL: "https://gateway.example.com"}})
	if run, code := h.executeRun(); code != runv1.ExitSuccess {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	launch := agyLaunch(t, h)
	if !containsPair(launch.Args, "--model", "google/gemini-4-hydrogen") ||
		lastEnv(launch.Env, "GOOGLE_GEMINI_BASE_URL") != "https://gateway.example.com" {
		t.Errorf("agy was not pointed at the gateway: %q", launch.Args)
	}
	settings, _ := json.Marshal(readJSON(t, filepath.Join(h.layout.Home, ".gemini", "antigravity-cli", "settings.json")))
	if !strings.Contains(string(settings), `"google/gemini-4-hydrogen":{"label":"google/gemini-4-hydrogen","modelName":"gemini-api://google/gemini-4-hydrogen"}`) {
		t.Errorf("the gateway's model is not declared: %s", settings)
	}
	// A subagent on one of Google's own tiers would ask the gateway for a model
	// it does not route.
	answer := hookSays(t, launch, "PreToolUse", map[string]any{"toolCall": map[string]any{"name": "invoke_subagent",
		"args": map[string]any{"TypeName": "general", "Prompt": "x", "Model": "flash"}}})
	if answer["decision"] != "auto_approve" || fmt.Sprint(answer["overwrite"]) != "map[Model:inherit]" {
		t.Errorf("a subagent may leave the run's model: %v", answer)
	}
}

func TestARunOfAnotherAgentsImageIsRefusedBeforeAnythingIsCloned(t *testing.T) {
	t.Parallel()
	h := agyHarness(t, controlplane.RunRequest{Env: map[string]string{runv1.EnvImageAgent: "codex"}})
	f := h.loadFails()
	if f.Code != runv1.ExitConfig || f.Reason != "WrongAgentImage" {
		t.Fatalf("%d %s, want %d WrongAgentImage", f.Code, f.Reason, runv1.ExitConfig)
	}
	for _, want := range []string{"antigravity", "codex"} {
		if !strings.Contains(f.Message(), want) {
			t.Errorf("%q does not name %s", f.Message(), want)
		}
	}
	h = agyHarness(t, controlplane.RunRequest{Env: map[string]string{runv1.EnvImageAgent: "antigravity"}})
	if run, code := h.executeRun(); code != runv1.ExitSuccess {
		t.Errorf("exit %d in the agent's own image (%v)", code, run.Failure())
	}
}

func TestALaterAntigravityTurnResumesTheConversationWithTheMessageAlone(t *testing.T) {
	t.Parallel()
	req := sessionRun(600, 3600, 2)
	var prompts []string
	h := agyHarness(t, req)
	h.commander.handle = agyScript(&prompts)
	wait := runSession(t, h)
	h.cp.PushMessage(h.prepared.RunID, "and now the other thing")
	if run, code := wait(); code != runv1.ExitSuccess {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	launches := agyLaunches(h)
	if len(launches) != 2 {
		t.Fatalf("%d launches, want 2", len(launches))
	}
	if slices.Contains(launches[0].Args, "--conversation") || !containsPair(launches[1].Args, "--conversation", agySession) {
		t.Errorf("the turns were started as %q and %q", launches[0].Args, launches[1].Args)
	}
	if strings.Contains(prompts[1], "You are running as") || !strings.Contains(prompts[1], "and now the other thing") {
		t.Errorf("the second turn's stdin is not the message alone:\n%s", prompts[1])
	}
}

func TestAntigravityStopsAtTheRolesTurnLimit(t *testing.T) {
	t.Parallel()
	h := agyHarness(t, controlplane.RunRequest{MaxTurns: 2})
	if run, code := h.executeRun(); code != runv1.ExitSuccess {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	launch := agyLaunch(t, h)
	call := func(root string) map[string]any {
		// invocationNum is 0 throughout: it starts over when a background task
		// wakes the agent, and the count must not.
		return hookSays(t, launch, "PreInvocation", map[string]any{"hookEventName": "PreInvocation",
			"conversationId": "c", "rootConversationId": root, "invocationNum": 0})
	}
	for i, want := range []any{nil, nil} {
		if got := call("c")["terminationBehavior"]; got != want {
			t.Errorf("model call %d: %v", i+1, got)
		}
		if got := call("the-parent")["terminationBehavior"]; got != nil {
			t.Errorf("a subagent's call was counted: %v", got)
		}
	}
	third := call("c")
	if third["terminationBehavior"] != "terminate" || !strings.Contains(fmt.Sprint(third), "maximum number of turns (2)") {
		t.Errorf("the third of two model calls got %v", third)
	}
}

// ---------------------------------------------------------------------------
// The policy

func TestAntigravitysHookGrantsWhatClaudeCodeWouldAndNothingMore(t *testing.T) {
	t.Parallel()
	server := mcpServer(t, nil)
	platform := `{"mcpServers":{"` + runv1.PlatformMCPServer + `":{"type":"http","url":"` + server.URL + `/mcp"},` +
		`"jira":{"type":"http","url":"` + server.URL + `/mcp"}}}`
	type call struct {
		tool string
		args map[string]any
		want bool
	}
	sh := func(line string, want bool) call {
		return call{"run_command", map[string]any{"CommandLine": line}, want}
	}
	write := func(path string, want bool) call { return call{"write_file", map[string]any{"Path": path}, want} }
	read := func(path string, want bool) call { return call{"read_file", map[string]any{"Path": path}, want} }
	mcp := func(server, tool string, want bool) call {
		return call{"call_mcp_tool", map[string]any{"ServerName": server, "ToolName": tool}, want}
	}
	fetch := func(url string, want bool) call { return call{"read_url", map[string]any{"Url": url}, want} }

	for _, tc := range []struct {
		name    string
		mode    string
		allowed []string
		denied  []string
		calls   []call
	}{
		{
			name: "default mode, no lists",
			calls: []call{
				read("/workspace/src/main.go", true), read("/etc/passwd", false), read("/workspace/../etc/passwd", false),
				sh("ls", false), write("/workspace/a", false), fetch("https://example.com/", false),
				mcp("jira", "search", false), mcp(runv1.PlatformMCPServer, "run_agent", true),
				{"invoke_subagent", map[string]any{"TypeName": "general"}, true},
				{"search_web", map[string]any{"Query": "x"}, false},
				{"grep_search", map[string]any{"SearchPath": "/workspace"}, true},
				{"grep_search", map[string]any{"SearchPath": "/"}, false},
				{"run_workflow", map[string]any{"Script": "x"}, false},
				{"ask_question", map[string]any{}, false},
				{"a_tool_of_next_year", map[string]any{}, false},
				{"update_steps", map[string]any{}, true},
			},
		},
		{
			name:    "an allow list and a deny list",
			allowed: []string{"Bash(git:*)", "Bash(cd:*)", "Edit", "mcp__jira__search", "WebFetch(domain:docs.example.com)", "Read(//etc/hosts)"},
			denied:  []string{"Bash(git push:*)", "mcp__" + runv1.PlatformMCPServer + "__run_agent"},
			calls: []call{
				sh("git status", true), sh("git", true), sh("git push origin main", false), sh("rm -rf /", false),
				sh("git status; rm -rf /", false), sh("git log | sh", false), sh("git log $(rm -rf /)", false),
				sh("git add -A && git commit -m 'a; b && c'", true), sh("git status && git push", false),
				sh("git log > /workspace/log.txt", true), sh("git log > /etc/cron.d/x", false),
				sh("git log > \"$HOME/.bashrc\"", false), sh("git log 2>&1 > /dev/null", true),
				sh("cd /etc && make", false), sh("git log 'unfinished", false),
				// Once the line has changed directory, a relative name is not
				// the file it looks like. An absolute one still is.
				sh("git log > log.txt", true), sh("cd /workspace/sub && git log > /workspace/log.txt", true),
				sh("cd /etc && git log > log.txt", false), sh("cd src && git log > log.txt", false),
				write("/workspace/a", true), write("/etc/a", false),
				read("/etc/hosts", true), read("/etc/passwd", false),
				mcp("jira", "search", true), mcp("jira", "delete", false),
				mcp(runv1.PlatformMCPServer, "run_agent", false), mcp(runv1.PlatformMCPServer, "list_roles", true),
				fetch("https://docs.example.com/page", true), fetch("https://evil.example.org/", false),
				{"send_command_input", map[string]any{}, false},
				{"manage_task", map[string]any{"Action": "send_input"}, false},
				{"manage_task", map[string]any{"Action": "status"}, true},
			},
		},
		{
			name:  "acceptEdits",
			mode:  "acceptEdits",
			calls: []call{write("/workspace/a", true), write("/etc/a", false), sh("make", false)},
		},
		{
			name:    "plan mode cannot be widened by the allow list",
			mode:    "plan",
			allowed: []string{"Edit", "Bash", "Read"},
			calls:   []call{write("/workspace/a", false), sh("ls", false), read("/workspace/README.md", true)},
		},
		{
			name:   "bypassPermissions, and a deny still wins",
			mode:   "bypassPermissions",
			denied: []string{"Bash(rm:*)", "WebFetch"},
			calls: []call{
				sh("make test", true), write("/etc/a", true), mcp("jira", "delete", true),
				sh("rm -rf /workspace", false), sh("make; sudo rm x", false), sh("/bin/rm x", false),
				sh("FOO=1 rm x", false), sh("bash -c 'rm x'", false), sh("ls | xargs rm", false),
				sh("if true; then rm x; fi", false), sh("echo 'rm x'", true), sh("echo $(rm x)", false),
				fetch("https://example.com/", false),
				// Either could be a way round the list.
				{"run_workflow", map[string]any{"Script": "x"}, false},
				{"a_tool_of_next_year", map[string]any{}, false},
			},
		},
		{
			name: "bypassPermissions alone",
			mode: "bypassPermissions",
			calls: []call{
				sh("rm -rf /workspace; echo 'unfinished", true), write("/etc/a", true), read("/etc/passwd", true),
				{"run_workflow", map[string]any{"Script": "x"}, true},
				{"a_tool_of_next_year", map[string]any{}, true},
				{"ask_question", map[string]any{}, false},
				write("/home/agent/.gemini/config/hooks.json", false),
				write("/home/agent/.gemini/antigravity-cli/settings.json", false),
				write("/home/agent/.gemini/antigravity-cli/brain/c/plan.md", true),
			},
		},
		{
			name:  "an unknown mode is read as the most restrictive",
			mode:  "whatever-comes-next",
			calls: []call{write("/workspace/a", false), sh("ls", false)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := agyHarness(t, controlplane.RunRequest{PermissionMode: tc.mode, AllowedTools: tc.allowed,
				DeniedTools: tc.denied, Secrets: map[string]string{runv1.SecretKeyMCPConfig: platform}})
			if run, code := h.executeRun(); code != runv1.ExitSuccess {
				t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
			}
			launch := agyLaunch(t, h)
			place := strings.NewReplacer("/workspace", h.layout.Workspace, "/home/agent", h.layout.Home)
			for _, c := range tc.calls {
				args := map[string]any{}
				for k, v := range c.args {
					args[k] = place.Replace(v.(string))
				}
				if got := hookAllows(t, launch, c.tool, args); got != c.want {
					t.Errorf("%s %v: allowed %v, want %v", c.tool, c.args, got, c.want)
				}
			}
		})
	}
}

func TestALinkInTheWorkTreeDoesNotLeadAntigravityOutOfIt(t *testing.T) {
	t.Parallel()
	h := agyHarness(t, controlplane.RunRequest{PermissionMode: "acceptEdits"})
	if run, code := h.executeRun(); code != runv1.ExitSuccess {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	launch := agyLaunch(t, h)
	outside := t.TempDir()
	link := filepath.Join(h.layout.Workspace, "vendor")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if hookAllows(t, launch, "write_file", map[string]any{"Path": filepath.Join(link, "new.txt")}) {
		t.Error("a write through the link was allowed")
	}
	if hookAllows(t, launch, "read_file", map[string]any{"Path": filepath.Join(link, "secret")}) {
		t.Error("a read through the link was allowed")
	}
	if err := os.Symlink(filepath.Join(outside, "not-there-yet"), filepath.Join(h.layout.Workspace, "out")); err != nil {
		t.Fatal(err)
	}
	if hookAllows(t, launch, "write_file", map[string]any{"Path": filepath.Join(h.layout.Workspace, "out")}) {
		t.Error("a write through a dangling link was allowed")
	}
}

func TestTheAntigravityHookRefusesWhateverItCannotJudge(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ policy, payload string }{
		"no policy":          {"", `{"toolCall":{"name":"read_file"}}`},
		"a broken policy":    {"{", `{"toolCall":{"name":"read_file"}}`},
		"a broken payload":   {`{"rules":[{"action":"*","resource":"*","effect":"allow"}]}`, `{`},
		"a call without one": {`{"rules":[]}`, `{}`},
	} {
		var out bytes.Buffer
		code := entrypoint.AgyHook("PreToolUse", strings.NewReader(tc.payload), &out, func(string) string { return tc.policy })
		if code != 0 || !strings.Contains(out.String(), `"decision":"deny"`) {
			t.Errorf("%s: exit %d, %s; want exit 0 and a refusal", name, code, out.String())
		}
	}
}

// ---------------------------------------------------------------------------
// MCP

// mcpServer is a small MCP server over streamable HTTP. It answers in SSE,
// keeps a session, and reports each request's headers to seen.
func mcpServer(t *testing.T, seen func(*http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if seen != nil {
			seen(req)
		}
		if req.Method == http.MethodDelete {
			return
		}
		var msg struct {
			ID     *int   `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(req.Body).Decode(&msg)
		if msg.Method != "initialize" && req.Header.Get("Mcp-Session-Id") != "s1" {
			http.Error(w, "no session", http.StatusBadRequest)
			return
		}
		w.Header().Set("Mcp-Session-Id", "s1")
		if msg.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\"}\n\n")
		result := `{"protocolVersion":"2025-06-18"}`
		if msg.Method == "tools/list" {
			result = `{"tools":[{"name":"search"}]}`
		}
		fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":%s}\n\n", *msg.ID, result)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// answerMCPOverStdio is a stdio server's side of the same check.
func answerMCPOverStdio(c entrypoint.Command) (entrypoint.CommandResult, error) {
	lines := bufio.NewScanner(c.Stdin)
	for lines.Scan() {
		var msg struct {
			ID *int `json:"id"`
		}
		if json.Unmarshal(lines.Bytes(), &msg) == nil && msg.ID != nil {
			fmt.Fprintf(c.Stdout, "{\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"tools\":[]}}\n", *msg.ID)
		}
	}
	return entrypoint.CommandResult{}, nil
}

func TestAntigravitysMCPServersKeepTheirSecretsOutOfTheFileAndAreChecked(t *testing.T) {
	t.Parallel()
	const secret = "mcp-header-secret-value"
	var mu sync.Mutex
	var authorised, methods []string
	server := mcpServer(t, func(req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		authorised = append(authorised, req.Header.Get("Authorization"))
		methods = append(methods, req.Method+" "+req.URL.RequestURI())
	})
	h := agyHarness(t, controlplane.RunRequest{TimeoutSeconds: 1234,
		Secrets: map[string]string{runv1.SecretKeyMCPConfig: `{"mcpServers":{"kiss":{"type":"http",` +
			`"url":"` + server.URL + `/mcp?tenant=a","headers":{"Authorization":"Bearer ` + secret + `"}},` +
			`"jira":{"command":"jira-mcp","args":["--stdio"],"env":{"JIRA_TOKEN":"jira-literal","REGION":"${REGION:-eu}"}}}}`}})
	config := filepath.Join(h.layout.Home, ".gemini", "config", "mcp_config.json")
	var throughProxy int
	script := agyScript(nil)
	h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		switch {
		case len(c.Args) > 0 && c.Args[0] == "mcp-exec":
			return answerMCPOverStdio(c)
		case isAgyLaunch(c):
			// What agy would do mid-run, and what the proxy is not for.
			servers := readJSON(t, config)["mcpServers"].(map[string]any)
			address := servers["kiss"].(map[string]any)["serverUrl"].(string)
			resp, err := http.Post(address, "application/json", strings.NewReader(`{"id":1,"method":"initialize"}`))
			if err != nil {
				t.Error(err)
			} else {
				throughProxy = resp.StatusCode
				_ = resp.Body.Close()
			}
			if resp, err := http.Get(strings.TrimSuffix(address, "/mcp/kiss") + "/mcp/other"); err != nil || resp.StatusCode != http.StatusNotFound {
				t.Errorf("an unknown server got %v %v", resp, err)
			}
		}
		return script(c)
	}
	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}

	body, _ := os.ReadFile(config)
	if strings.Contains(string(body), secret) {
		t.Fatalf("the header value is in mcp_config.json:\n%s", body)
	}
	for _, pair := range agyLaunch(t, h).Env {
		if strings.Contains(pair, secret) {
			t.Errorf("the header value is in the agent's environment: %s", pair[:20])
		}
	}
	servers := readJSON(t, config)["mcpServers"].(map[string]any)
	kiss, jira := servers["kiss"].(map[string]any), servers["jira"].(map[string]any)
	if !strings.HasPrefix(kiss["serverUrl"].(string), "http://127.0.0.1:") || kiss["timeoutSeconds"] != float64(1234) {
		t.Errorf("kiss is %v; want the local proxy and the run's budget", kiss)
	}
	if got := fmt.Sprint(jira["args"]); got != "[mcp-exec REGION=${REGION:-eu} -- jira-mcp --stdio]" {
		t.Errorf("jira is started with %s", got)
	}
	if got := fmt.Sprint(jira["env"]); got != "map[JIRA_TOKEN:jira-literal]" {
		t.Errorf("jira's env is %s", got)
	}
	mu.Lock()
	authorised, methods = slices.Clone(authorised), slices.Clone(methods)
	mu.Unlock()
	if throughProxy != http.StatusOK || len(authorised) < 4 {
		t.Fatalf("the proxy answered %d; the server saw %v", throughProxy, methods)
	}
	for i, got := range authorised {
		if got != "Bearer "+secret || !strings.HasSuffix(methods[i], "/mcp?tenant=a") {
			t.Errorf("%s arrived with Authorization %q", methods[i], got)
		}
	}
	// The proxy ends with the run.
	if _, err := http.Get(kiss["serverUrl"].(string)); err == nil {
		t.Error("the proxy still answers after the run")
	}
}

func TestAnAntigravityServerThatDoesNotAnswerStopsTheRunBeforeTheModel(t *testing.T) {
	t.Parallel()
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "who are you", http.StatusUnauthorized)
	}))
	defer down.Close()
	for name, server := range map[string]string{
		"refuses":      `{"type":"http","url":"` + down.URL + `"}`,
		"is not there": `{"type":"http","url":"http://127.0.0.1:1/mcp"}`,
		"exits":        `{"command":"no-such-server"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := agyHarness(t, controlplane.RunRequest{Secrets: map[string]string{
				runv1.SecretKeyMCPConfig: `{"mcpServers":{"jira":` + server + `}}`}})
			script := agyScript(nil)
			h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
				if len(c.Args) > 0 && c.Args[0] == "mcp-exec" {
					return entrypoint.CommandResult{ExitCode: 127}, nil
				}
				return script(c)
			}
			run, code := h.executeRun()
			if code != runv1.ExitConfig || run.Failure().Reason != "MCPServersUnavailable" {
				t.Fatalf("exit %d (%v), want %d MCPServersUnavailable", code, run.Failure(), runv1.ExitConfig)
			}
			if !strings.Contains(run.Failure().Message(), "jira") {
				t.Errorf("%q does not name the server", run.Failure().Message())
			}
			if len(agyLaunches(h)) != 0 {
				t.Error("the model was started without the tools it was promised")
			}
		})
	}
}

func TestAnSSEServerIsRefusedForAntigravityByName(t *testing.T) {
	t.Parallel()
	h := agyHarness(t, controlplane.RunRequest{Secrets: map[string]string{
		runv1.SecretKeyMCPConfig: `{"mcpServers":{"old":{"type":"sse","url":"https://mcp.invalid/sse"}}}`}})
	run, code := h.executeRun()
	if code != runv1.ExitConfig || run.Failure().Reason != "MCPTransportUnsupported" ||
		!strings.Contains(run.Failure().Message(), "old") {
		t.Fatalf("exit %d (%v), want %d MCPTransportUnsupported naming the server", code, run.Failure(), runv1.ExitConfig)
	}
}

// ---------------------------------------------------------------------------
// Plugins

func TestAMarketplacePluginReachesAntigravityWithItsRiskyPartsMadePlain(t *testing.T) {
	t.Parallel()
	h := agyHarness(t, controlplane.RunRequest{
		RoleConfig: pluginConfig(t, runv1.PluginSpec{
			Marketplaces: []runv1.PluginMarketplace{{Name: "acme", URL: "acme/claude-plugin"}},
			Enabled:      []string{"infra@acme", "absent@acme"},
			OpenCode:     []string{"opencode-wakatime"},
		}),
		Secrets: map[string]string{runv1.SecretKeyAgentEnv: `{"GRAFANA_TOKEN":"glsa-role-secret"}`},
	})
	installed := map[string]string{}
	var prompts []string
	script := agyScript(&prompts)
	h.commander.handle = cloneCatalogue(t, func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "agy" && len(c.Args) == 3 && c.Args[0] == "plugin" && c.Args[1] == "install" {
			_ = filepath.WalkDir(c.Args[2], func(path string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					body, _ := os.ReadFile(path)
					rel, _ := filepath.Rel(c.Args[2], path)
					installed[rel] = string(body)
				}
				return err
			})
		}
		return script(c)
	})
	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	root := filepath.Join(h.layout.Home, ".gemini", "config", "plugins", "infra")

	if skill := installed["skills/deploy-check/SKILL.md"]; !strings.Contains(skill, root+"/scripts/check.sh") {
		t.Errorf("the skill does not name its script where it will be:\n%s", skill)
	}
	agent := installed["agents/reviewer.md"]
	if !strings.Contains(agent, `description: "Reviews infrastructure changes."`) || !strings.Contains(agent, "You review changes.") ||
		strings.Contains(agent, "tools:") || strings.Contains(agent, "model:") {
		t.Errorf("the agent was not translated:\n%s", agent)
	}
	if command := installed["commands/rollout.md"]; !strings.Contains(command, "Roll out $ARGUMENTS.") ||
		strings.Contains(command, "allowed-tools") {
		t.Errorf("the command was not translated:\n%s", command)
	}
	for name := range installed {
		if strings.Contains(name, "hooks") || strings.Contains(name, "mcp") {
			t.Errorf("%s was handed to agy", name)
		}
	}
	if !containsAny(h.chunkBodies(), "does not run claude-code hooks") {
		t.Error("the run log does not say the plugin's hooks were left out")
	}

	config, _ := os.ReadFile(filepath.Join(h.layout.Home, ".gemini", "config", "mcp_config.json"))
	if !strings.Contains(string(config), `"plugin_infra_grafana"`) || strings.Contains(string(config), "glsa-role-secret") ||
		strings.Contains(string(config), "GRAFANA_TOKEN") {
		t.Errorf("the plugin's server is not configured through the proxy:\n%s", config)
	}
	launch := agyLaunch(t, h)
	if hookAllows(t, launch, "call_mcp_tool", map[string]any{"ServerName": "plugin_infra_grafana", "ToolName": "query"}) {
		t.Error("the plugin's MCP tools are allowed in the default mode, which claude-code refuses")
	}
	if !hookAllows(t, launch, "read_file", map[string]any{"Path": filepath.Join(root, "skills", "deploy-check", "SKILL.md")}) {
		t.Error("the agent may not read the plugin's skill")
	}
	if !strings.Contains(prompts[0], "absent@acme") {
		t.Error("the agent was not told what is missing")
	}
}
