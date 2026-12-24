package entrypoint

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// antigravity is Google's Antigravity CLI, agy, 1.6.
//
// Four things set it apart, and each decided something here.
//
// Its permission rules cannot carry a role, so a hook does: see
// antigravity_policy.go.
//
// It loads code from the directory it starts in — hooks, MCP servers, plugins,
// agents — with no switch that turns that off. So a repository the role does
// not trust is never that directory: agy starts in an empty one of the
// entrypoint's, and the agent works in the workspace by absolute path.
//
// It never expands ${VAR} in its MCP configuration, so a header value would
// have to be written to the file. The entrypoint keeps the values and forwards
// the calls instead: see mcp_proxy.go.
//
// It has no option for a system prompt. The instruction goes in front of the
// first prompt, as codex's does.
type antigravity struct{}

func (antigravity) Name() runv1.AgentType { return runv1.AgentAntigravity }

// agyCommand is the CLI's name; the agent's is the product's.
const agyCommand = "agy"

// agyConfigDir is what agy shares with Google's other clients: MCP servers,
// hooks, plugins. agyDir is the CLI's own: settings, conversations, the
// agent's notes.
func (r *Run) agyConfigDir() string { return filepath.Join(r.layout.Home, ".gemini", "config") }
func (r *Run) agyDir() string       { return filepath.Join(r.layout.Home, ".gemini", "antigravity-cli") }
func (r *Run) agyMCPConfigPath() string {
	return filepath.Join(r.agyConfigDir(), "mcp_config.json")
}
func (r *Run) agyBashEnvPath() string { return filepath.Join(r.layout.RunPrivate, "agy-bash-env") }

// agyLaunchDir is the directory agy starts in: the workspace when the role
// trusts its repositories, otherwise an empty one.
func (r *Run) agyLaunchDir() string {
	if r.agyTrustsWorkspace() {
		return r.layout.Workspace
	}
	return filepath.Join(r.layout.RunPrivate, "agy-start")
}

// agyTrustsWorkspace is whether what lies in the workspace may configure agy.
// Without a repository there is nobody to have trusted, and a file the agent
// wrote there in one turn would be a hook in the next.
func (r *Run) agyTrustsWorkspace() bool {
	if !r.cfg.HasRepo() {
		return false
	}
	spec, err := r.rolePluginSpec()
	return err == nil && spec.TrustsRepository()
}

func (antigravity) Env(r *Run) []string {
	env := append(baseEnv(r),
		"GEMINI_API_KEY="+r.secrets.LLMAPIKey,
		// The image's version is the one that was tested, and $HOME is not
		// where a second one should appear mid-run.
		"AGY_CLI_DISABLE_AUTO_UPDATE=1",
		// The image has ripgrep; the embedded copy is unpacked into $HOME.
		"ANTIGRAVITY_DISABLE_EMBEDDED_RIPGREP=true",
	)
	if gateway := r.gateway(); gateway != "" {
		env = append(env, "GOOGLE_GEMINI_BASE_URL="+gateway)
	}
	return env
}

// ---------------------------------------------------------------------------
// MCP

func (antigravity) PrepareMCP(r *Run) ([]string, error) {
	servers, err := r.roleMCPServers()
	if err != nil {
		return nil, err
	}
	// Header values stay in this process, so there is nothing for the child's
	// environment.
	return nil, r.addAgyMCPServers(servers, false)
}

// roleMCPServers is the role's mcp.json.
func (r *Run) roleMCPServers() (map[string]claudeMCPServer, error) {
	var doc struct {
		Servers map[string]claudeMCPServer `json:"mcpServers"`
	}
	if err := json.Unmarshal(r.secrets.MCPConfig, &doc); err != nil {
		return nil, failWrap(runv1.ExitConfig, "MalformedSecret", err,
			"%s does not parse", runv1.SecretKeyMCPConfig)
	}
	return doc.Servers, nil
}

// addAgyMCPServers writes servers into agy's configuration, beside those
// already there. expandHeaders is for a plugin's servers, whose header values
// are references to the role's variables; the role's own are the values.
func (r *Run) addAgyMCPServers(servers map[string]claudeMCPServer, expandHeaders bool) error {
	rendered := map[string]any{}
	for name, server := range servers {
		entry, err := r.agyMCPServer(name, server, expandHeaders)
		if err != nil {
			return err
		}
		// The default is three minutes a call, and a call of the platform's own
		// server waits for a run. The run's budget is the bound.
		entry["timeoutSeconds"] = max(int(r.cfg.Timeout.Seconds()), 1)
		rendered[name] = entry
	}
	return updateJSONFile(r.agyMCPConfigPath(), func(doc map[string]any) {
		into := objectAt(doc, "mcpServers")
		for name, entry := range rendered {
			into[name] = entry
		}
	})
}

func (r *Run) agyMCPServer(name string, s claudeMCPServer, expandHeaders bool) (map[string]any, error) {
	if s.Type == "sse" {
		return nil, fail(runv1.ExitConfig, "MCPTransportUnsupported",
			"the MCP server %s uses the legacy sse transport, which antigravity does not speak; "+
				"use its streamable HTTP endpoint (type http)", name)
	}
	lookup := lookupIn(r.agentEnv)
	if s.URL != "" || s.Type == "http" {
		headers := map[string]string{}
		for header, value := range s.Headers {
			if expandHeaders {
				value = expandVars(value, lookup)
			}
			headers[header] = value
			r.redactor.Add(value)
		}
		if r.mcpProxy == nil {
			proxy, err := startMCPProxy(r.logf)
			if err != nil {
				return nil, failWrap(runv1.ExitConfig, "MCPServersUnavailable", err, "starting the local MCP proxy")
			}
			r.mcpProxy = proxy
		}
		local, err := r.mcpProxy.add(name, expandVars(s.URL, lookup), headers)
		if err != nil {
			return nil, fail(runv1.ExitConfig, "MalformedSecret", "the MCP server %s: %s", name, err)
		}
		return map[string]any{"serverUrl": local}, nil
	}
	command, args, env, err := mcpExecCommand(s)
	if err != nil {
		return nil, failWrap(runv1.ExitConfig, "LayoutUnreadable", err, "locating the entrypoint")
	}
	out := map[string]any{"command": command, "args": args}
	if len(env) > 0 {
		out["env"] = env
	}
	return out, nil
}

// VerifyMCP asks the servers itself: `agy mcp list` prints the configuration
// without connecting to anything, and a run whose servers are down succeeds.
func (antigravity) VerifyMCP(r *Run) (*MCPCheck, error) {
	servers, err := r.roleMCPServers()
	if err != nil {
		return nil, err
	}
	return &MCPCheck{Probe: r.probeMCPServers(servers)}, nil
}

// ---------------------------------------------------------------------------
// Launch

// PrepareLaunch writes what holds the run to its role, before every turn: the
// agent may have a shell, and these files are in its home. The run is not
// started when they cannot be written.
func (antigravity) PrepareLaunch(r *Run) error {
	launch := r.agyLaunchDir()
	if launch != r.layout.Workspace {
		if err := os.RemoveAll(launch); err != nil {
			return failWrap(runv1.ExitConfig, "LayoutUnwritable", err, "clearing %s", launch)
		}
		if err := os.MkdirAll(launch, 0o700); err != nil {
			return failWrap(runv1.ExitConfig, "LayoutUnwritable", err, "creating %s", launch)
		}
	}
	// The turn limit is each launch's own, as it is for the other runtimes.
	if err := os.RemoveAll(r.agyPolicy().TurnsFile); err != nil {
		return failWrap(runv1.ExitConfig, "LayoutUnwritable", err, "resetting the turn count")
	}

	settings := map[string]any{
		// The key in GEMINI_API_KEY, and no question about how to sign in.
		"modelProvider": "gemini",
		// No mode of agy's own: the hook decides.
		"agentMode": "",
	}
	if r.gateway() != "" {
		// A name outside Google's catalogue has to be declared.
		model := r.modelID()
		settings["customModelsConfig"] = map[string]any{"customModels": map[string]any{
			model: map[string]any{"modelName": "gemini-api://" + model, "label": model},
		}}
	}
	if err := writeJSONFile(filepath.Join(r.agyDir(), "settings.json"), settings); err != nil {
		return err
	}

	self, err := os.Executable()
	if err != nil {
		return failWrap(runv1.ExitConfig, "LayoutUnreadable", err, "locating the entrypoint")
	}
	hook := func(event string) map[string]any {
		return map[string]any{"type": "command", "command": shellQuote(self) + " " + SubcommandAgyHook + " " + event,
			"timeout": int(3 * agyHookBudget.Seconds())}
	}
	if err := writeJSONFile(filepath.Join(r.agyConfigDir(), "hooks.json"), map[string]any{
		"haliphron": map[string]any{
			"PreToolUse":    []any{map[string]any{"matcher": "*", "hooks": []any{hook("PreToolUse")}}},
			"PreInvocation": []any{hook("PreInvocation")},
		},
	}); err != nil {
		return err
	}

	var script strings.Builder
	if own := r.secrets.AgentEnv["BASH_ENV"]; own != "" {
		fmt.Fprintf(&script, "[ -f %[1]s ] && . %[1]s\n", shellQuote(own))
	}
	if launch != r.layout.Workspace {
		// agy starts a command where it was itself started. The agent is told
		// it works in the workspace, and its commands should.
		fmt.Fprintf(&script, "if [ \"$PWD\" = %s ]; then cd %s; fi\n", shellQuote(launch), shellQuote(r.layout.Workspace))
	}
	if err := os.WriteFile(r.agyBashEnvPath(), []byte(script.String()), 0o600); err != nil {
		return failWrap(runv1.ExitConfig, "LayoutUnwritable", err, "writing %s", r.agyBashEnvPath())
	}
	return nil
}

// Launch passes the prompt on stdin, for the reasons claude-code's is.
//
// --dangerously-skip-permissions is never here, bypassPermissions included: the
// hook approves what the role allows, and without the option a hook that fails
// ends the turn instead of letting everything through.
func (antigravity) Launch(r *Run) Command {
	args := []string{"--no-server", "--disable-slash-commands", "--output-format", "stream-json"}
	if model := r.modelID(); model != "" {
		args = append(args, "--model", model)
	}
	if r.agyTrustsWorkspace() {
		// Only then: agy loads configuration from an added directory too.
		for _, dir := range r.extraRepoDirs() {
			args = append(args, "--add-dir", dir)
		}
	}
	prompt := systemPrompt(r) + r.agyInstructions() + "\n\n" + string(r.prompt)
	if id := r.resumeID(); id != "" {
		args = append(args, "--conversation", id)
		prompt = string(r.prompt)
	}

	policy, err := json.Marshal(r.agyPolicy())
	if err != nil {
		// Strings, numbers and booleans; there is no input that fails.
		panic(fmt.Sprintf("encoding the antigravity policy: %v", err))
	}
	env := append(slices.Clone(r.agentEnv),
		agyPolicyEnv+"="+string(policy),
		"BASH_ENV="+r.agyBashEnvPath(),
	)
	return Command{Path: agyCommand, Args: args, Dir: r.agyLaunchDir(), Env: env,
		Stdin: strings.NewReader(prompt)}
}

// agyInstructions is what this CLI needs said on top of the common instruction.
func (r *Run) agyInstructions() string {
	var b strings.Builder
	fmt.Fprintf(&b, "File tools take absolute paths. Your shell commands start in %s.\n", r.layout.Workspace)
	if r.agyTrustsWorkspace() {
		return b.String()
	}
	for _, name := range []string{"AGENTS.md", "GEMINI.md"} {
		path := filepath.Join(r.layout.Workspace, name)
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			// agy reads these from the directory it starts in, which this is not.
			fmt.Fprintf(&b, "The repository's notes for agents are in %s; read them before you start.\n", path)
		}
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// Output

// agyEvent is one line of `agy --output-format stream-json`.
type agyEvent struct {
	Event          string `json:"event"`
	ConversationID string `json:"conversation_id"`
	Step           struct {
		ConversationID string `json:"conversation_id"`
		Index          int    `json:"step_index"`
		State          string `json:"state"`
		Type           string `json:"step_type"`
		Text           string `json:"text_delta"`
		Usage          *struct {
			Input     int64 `json:"input_tokens"`
			Output    int64 `json:"output_tokens"`
			CacheRead int64 `json:"cache_read_tokens"`
		} `json:"usage"`
	} `json:"step_update"`
	Result struct {
		ConversationID string `json:"conversation_id"`
		Status         string `json:"status"`
		Response       string `json:"response"`
		Error          string `json:"error"`
		Denied         []struct {
			Action string `json:"action"`
		} `json:"denied_actions"`
	} `json:"result"`
}

// Parse reads the events of one launch.
//
// Usage is the sum over its steps and not the result's own total, which for a
// resumed conversation counts the earlier turns again. The CLI reports no cost,
// and nothing about what subagents spent.
//
// The answer is every message of the run's own agent that no tool call
// followed: a turn has more than one when a background task woke the agent
// after it had answered.
func (antigravity) Parse(stdout []byte) AgentResult {
	result := AgentResult{Usage: &runv1.Usage{}}
	type step struct {
		index int
		kind  string
		text  strings.Builder
	}
	var steps []*step
	byIndex := map[int]*step{}
	recognised, finished := false, false

	for _, line := range strings.Split(string(stdout), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var event agyEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			continue
		}
		switch event.Event {
		case "init":
			recognised = true
			result.SessionID = event.ConversationID
		case "step_update":
			recognised = true
			s := event.Step
			if s.Usage != nil && s.State != "ACTIVE" {
				result.Usage.InputTokens += s.Usage.Input
				// Thinking is already in the output count.
				result.Usage.OutputTokens += s.Usage.Output
				result.Usage.CacheReadTokens += s.Usage.CacheRead
				if s.Type == "agent_response" {
					result.Usage.NumTurns++
				}
			}
			if result.SessionID != "" && s.ConversationID != result.SessionID {
				continue
			}
			known := byIndex[s.Index]
			if known == nil {
				known = &step{index: s.Index, kind: s.Type}
				byIndex[s.Index] = known
				steps = append(steps, known)
			}
			known.text.WriteString(s.Text)
		case "result":
			recognised, finished = true, true
			result.SessionID = orDefault(event.Result.ConversationID, result.SessionID)
			result.Error = event.Result.Error
			switch {
			case event.Result.Status != "SUCCESS":
				result.Failed = true
				result.Error = orDefault(result.Error, "the turn ended with status "+event.Result.Status)
			case strings.TrimSpace(event.Result.Response) == "" && len(event.Result.Denied) > 0:
				// How a turn ends when a call needed an approval nobody could
				// give, which the hook should have prevented.
				result.Failed = true
				result.Error = orDefault(result.Error,
					"the turn was cut short: "+event.Result.Denied[0].Action+" needed an approval")
			}
		}
	}
	result.Usage.SessionID = result.SessionID
	if !recognised {
		result.Text = string(stdout)
		return result
	}

	slices.SortStableFunc(steps, func(a, b *step) int { return a.index - b.index })
	var answers []string
	last := ""
	for i, s := range steps {
		text := strings.TrimSpace(s.text.String())
		if s.kind != "agent_response" || text == "" {
			continue
		}
		last = text
		if i+1 < len(steps) && (steps[i+1].kind == "tool" || steps[i+1].kind == "subagent") {
			continue
		}
		answers = append(answers, text)
	}
	if result.Text = strings.Join(answers, "\n\n"); result.Text == "" || !finished {
		// Stopped half way: the last thing it said is what there is.
		result.Text = orDefault(result.Text, last)
	}
	return result
}
