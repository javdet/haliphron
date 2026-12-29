package entrypoint

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// The normative translation table from the contract, as code. Every row of it
// is a place where the same haliphron role must grant the same powers on both
// runtimes; where the two cannot be made to agree, the safer reading wins,
// because a role that is stricter than intended produces a complaint and a role
// that is looser produces an incident.

// baseEnv is what both runtimes need: a writable HOME and every cache
// redirected into it. This is what makes readOnlyRootFilesystem achievable
// rather than aspirational — a CLI that writes to /root or /usr/local/share on
// first run turns the security posture into an aspiration, and it does so
// silently until the day the pod has a read-only root.
func baseEnv(r *Run) []string {
	home := r.layout.Home
	return append([]string{
		"HOME=" + home,
		"PATH=" + r.agentPath(),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
		"npm_config_cache=" + filepath.Join(home, ".npm"),
		"TMPDIR=/tmp",
		// A run installs the plugin versions the plugins phase resolved and
		// then keeps them. Without this both CLIs refresh catalogues and
		// upgrade plugins in the background, so the same role could run
		// different code on two attempts of one run — and would reach the
		// network from inside the model's turn, which is the one place this
		// image has no way to report a failure from.
		"DISABLE_AUTOUPDATER=1",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		// The agent is told which run it is, so its own output can reference it.
		// Nothing here is a credential and nothing here is a capability.
		runv1.EnvRunID + "=" + string(r.cfg.RunID),
		runv1.EnvAttempt + "=" + strconv.Itoa(int(r.cfg.Attempt)),
		"HALIPHRON_OUTPUT_FILE=" + r.layout.Output,
		"HALIPHRON_ARTIFACTS_DIR=" + r.layout.Artifacts,
	}, r.safeDirectoryEnv(r.agentGitConfig()...)...)
}

// agentPath is the agent's PATH: the image's, then each environment's bin in
// the role's order.
//
// Appended, never prepended. The image's tools always win: the Claude Code CLI
// is a node script started through /usr/bin/env, and an environment carrying
// an older node first on the PATH would break the agent itself. And this is
// the agent's PATH only — the git, forge and plugin commands the entrypoint
// runs with the token in reach build their own from the image's, so a volume
// can add tools for the agent and never substitute one for the process that
// holds a credential.
//
// The one directory put first is the image's own: the gh and glab wrappers an
// agent with git access gets (gitcreds.go), which hand the CLI the run's token
// of the hour and then run the image's binary.
func (r *Run) agentPath() string {
	path := orDefault(os.Getenv("PATH"), "/usr/local/bin:/usr/bin:/bin")
	if r.agentGitAccess() {
		path = r.agentToolsDir() + string(os.PathListSeparator) + path
	}
	for _, dir := range r.environmentBinDirs() {
		path += string(os.PathListSeparator) + dir
	}
	return path
}

// environmentBinDirs are the bin directories of the run's environments that
// exist, in the role's order. An environment without one adds nothing to the
// PATH and is still mounted: its tools may be reached by path.
func (r *Run) environmentBinDirs() []string {
	var out []string
	for _, name := range r.cfg.Environments {
		dir := filepath.Join(r.layout.Environments, name, runv1.EnvironmentBinDir)
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			out = append(out, dir)
		}
	}
	return out
}

func orDefault(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// modelID is the model identifier the CLI sends. The backend speaks
// anthropic/claude-opus-5 because it places runs across providers. A provider
// called directly wants its own bare identifier, so the qualifier is stripped;
// a gateway wants the qualified one, because the qualifier is how it routes —
// OpenRouter's slugs are the backend's names exactly.
func (r *Run) modelID() string {
	if r.gateway() != "" {
		return r.cfg.Model
	}
	return bareModelID(r.cfg.Model)
}

// gateway is the model endpoint the credential belongs to, or empty when the
// CLIs talk to their own providers.
func (r *Run) gateway() string {
	if r.secrets == nil {
		return ""
	}
	return r.secrets.LLMBaseURL
}

func bareModelID(qualified string) string {
	if _, bare, found := strings.Cut(qualified, "/"); found {
		return bare
	}
	return qualified
}

// systemPrompt is the instruction both runtimes get appended. It is the only
// text this image puts in front of a model, and it says the two things the
// model cannot infer: where structured output goes, and that the branch is not
// its to name.
//
// The role's own system prompt, when it has one, comes after it. Added to, not
// instead of: a role that could replace this text could silently switch off
// the rules the git phases rely on, and a role that could replace the CLI's own
// prompt would lose the tool instructions the CLI ships with — which is why
// claude-code gets --append-system-prompt and never --system-prompt.
func systemPrompt(r *Run) string {
	var b strings.Builder
	b.WriteString("You are running as a haliphron agent run.\n")
	fmt.Fprintf(&b, "Write any structured output as a single JSON object to %s. ", r.layout.Output)
	b.WriteString("Write only the payload: identifiers, timestamps and status are added around it.\n")
	fmt.Fprintf(&b, "Files you want kept beyond this run go in %s.\n", r.layout.Artifacts)
	if r.cfg.HasRepo() {
		fmt.Fprintf(&b, "Work in %s.\n", r.layout.Workspace)
	}
	if r.cfg.HasRepo() && len(r.cfg.ExtraRepos) > 0 {
		b.WriteString("Additional repositories are checked out next to your working directory:\n")
		for _, extra := range r.cfg.ExtraRepos {
			fmt.Fprintf(&b, "- %s — %s", filepath.Join(r.layout.Repos, extra.Path), extra.URL)
			if extra.BaseBranch != "" {
				fmt.Fprintf(&b, " (base branch %s)", extra.BaseBranch)
			}
			b.WriteString("\n")
		}
	}
	if len(r.cfg.Environments) > 0 {
		b.WriteString("These toolchains are mounted read-only and their bin directories are on your PATH:\n")
		for _, name := range r.cfg.Environments {
			fmt.Fprintf(&b, "- %s at %s\n", name, filepath.Join(r.layout.Environments, name))
		}
		b.WriteString("Do not install into them or modify them; put caches and anything you download under $HOME.\n")
	}
	if len(r.nodeSchema) > 0 {
		fmt.Fprintf(&b, "The output object must satisfy this JSON Schema:\n%s\n", r.nodeSchema)
	}
	if r.cfg.Session != nil {
		b.WriteString(sessionPrompt(r.layout.Turn))
	}
	if len(r.missingPlugins) > 0 {
		b.WriteString("Some plugins configured for this run could not be set up and are not available:\n")
		for _, m := range r.missingPlugins {
			fmt.Fprintf(&b, "- %s: %s\n", m.what, m.reason)
		}
		b.WriteString("Do the task as well as you can without them. If the answer is incomplete " +
			"because of a missing plugin, say so in your answer.\n")
	}
	if r.rolePrompt != "" {
		b.WriteString("\n")
		b.WriteString(r.rolePrompt)
		b.WriteString("\n")
	}
	return b.String()
}

// extraRepoDirs are the directories of the extra repositories, which each CLI is
// told it may work in beside its working directory.
func (r *Run) extraRepoDirs() []string {
	if !r.cfg.HasRepo() {
		return nil
	}
	dirs := make([]string, 0, len(r.cfg.ExtraRepos))
	for _, extra := range r.cfg.ExtraRepos {
		dirs = append(dirs, filepath.Join(r.layout.Repos, extra.Path))
	}
	return dirs
}

// ---------------------------------------------------------------------------

// claudeCode is the Claude Code CLI.
type claudeCode struct{}

func (claudeCode) Name() runv1.AgentType { return runv1.AgentClaudeCode }

func (claudeCode) Env(r *Run) []string {
	// The role's Claude Code settings first, so that a name this function also
	// sets keeps this function's value: the last of two wins in a child.
	env := append(slices.Clone(r.cfg.ClaudeSettings), baseEnv(r)...)
	env = append(env,
		"ANTHROPIC_MODEL="+r.modelID(),
		// Into $HOME, or the CLI writes to a read-only root and the pod dies
		// with a permission error nobody expected.
		"CLAUDE_CONFIG_DIR="+filepath.Join(r.layout.Home, ".claude"),
	)
	if r.usesClaudeSubscription() {
		// A subscription token, and nothing under the ANTHROPIC_ names: the
		// CLI prefers those, and would send this token as an API key.
		return append(env, "CLAUDE_CODE_OAUTH_TOKEN="+r.secrets.LLMAPIKey)
	}
	if gateway := r.gateway(); gateway != "" {
		model := r.modelID()
		return append(env,
			// The root: the CLI appends /v1/messages itself.
			"ANTHROPIC_BASE_URL="+gateway,
			"ANTHROPIC_AUTH_TOKEN="+r.secrets.LLMAPIKey,
			// Set, and empty. A gateway authenticates the bearer token, and
			// with a key under this name as well the CLI sends that instead.
			"ANTHROPIC_API_KEY=",
			// Every model class pinned to the run's model. The CLI's own
			// defaults for its background and subagent calls are bare
			// Anthropic identifiers, which a gateway does not route; left
			// alone they fail mid-run, or are routed somewhere the run did
			// not choose. One model, the one the run names and is billed for.
			"ANTHROPIC_DEFAULT_FABLE_MODEL="+model,
			"ANTHROPIC_DEFAULT_OPUS_MODEL="+model,
			"ANTHROPIC_DEFAULT_SONNET_MODEL="+model,
			"ANTHROPIC_DEFAULT_HAIKU_MODEL="+model,
			"ANTHROPIC_SMALL_FAST_MODEL="+model,
		)
	}
	return append(env,
		// ANTHROPIC_AUTH_TOKEN rather than ANTHROPIC_API_KEY: the former is
		// what a gateway in front of the model expects, and the CLI accepts it
		// for a direct key too. One name covers both deployments.
		"ANTHROPIC_AUTH_TOKEN="+r.secrets.LLMAPIKey,
		"ANTHROPIC_API_KEY="+r.secrets.LLMAPIKey,
	)
}

func (claudeCode) PrepareMCP(r *Run) ([]string, error) {
	// claude-code substitutes ${VAR} out of its own environment, so the
	// configuration can name the variables and keep the values out of the file.
	config, env, err := referenceSecrets(r.secrets.MCPConfig, func(name string) string {
		return "${" + name + "}"
	})
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(r.mcpConfigPath(), config, 0o600); err != nil {
		return nil, failWrap(runv1.ExitConfig, "LayoutUnwritable", err, "writing %s", r.mcpConfigPath())
	}
	return env, nil
}

// VerifyMCP registers the rendered servers in a config directory of their own
// and asks `claude mcp list` to health-check them.
//
// A scratch CLAUDE_CONFIG_DIR rather than the agent's: the list would otherwise
// also check whatever the plugins phase installed, and the registrations would
// still be there when the agent starts with --mcp-config, naming every server
// twice. Run from the scratch directory too, so that a .mcp.json the repository
// brings along is not in the list. The rendered file is what is registered, so
// header values stay ${VAR} references and the CLI resolves them from Env.
func (claudeCode) VerifyMCP(r *Run) (*MCPCheck, error) {
	rendered, err := os.ReadFile(r.mcpConfigPath())
	if err != nil {
		return nil, failWrap(runv1.ExitConfig, "LayoutUnwritable", err, "reading %s", r.mcpConfigPath())
	}
	var doc struct {
		Servers map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal(rendered, &doc); err != nil {
		return nil, failWrap(runv1.ExitConfig, "MalformedSecret", err, "reading %s", r.mcpConfigPath())
	}
	names := make([]string, 0, len(doc.Servers))
	for name := range doc.Servers {
		names = append(names, name)
	}
	sort.Strings(names)

	scratch := filepath.Join(r.layout.RunPrivate, "mcp-verify")
	env := make([]string, 0, len(r.agentEnv)+1)
	for _, pair := range r.agentEnv {
		if !strings.HasPrefix(pair, "CLAUDE_CONFIG_DIR=") {
			env = append(env, pair)
		}
	}
	env = append(env, "CLAUDE_CONFIG_DIR="+scratch)

	check := &MCPCheck{
		Scratch: scratch,
		List:    Command{Path: "claude", Args: []string{"mcp", "list"}, Dir: scratch, Env: env},
		Down:    func(output string) []string { return claudeServersDown(output, names) },
	}
	for _, name := range names {
		check.Setup = append(check.Setup, Command{
			Path: "claude",
			Args: []string{"mcp", "add-json", name, string(doc.Servers[name]), "--scope", "user"},
			Dir:  scratch,
			Env:  env,
		})
	}
	return check, nil
}

// claudeServersDown names the servers `claude mcp list` does not show as
// connected.
//
// A row is "name: target - status", and the one status that means the agent
// will have the tools is "✔ Connected". Every other — "✘ Failed to connect",
// "! Needs authentication", "! Connected · tools fetch failed", or no row at all
// — is a server the agent would start without. The mark is matched loosely
// because it is a terminal glyph with fallbacks (✓, √) rather than an
// interface.
func claudeServersDown(output string, names []string) []string {
	connected := map[string]bool{}
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		for _, name := range names {
			if !strings.HasPrefix(line, name+": ") {
				continue
			}
			for _, mark := range []string{"✔", "✓", "√"} {
				if strings.HasSuffix(line, " - "+mark+" Connected") {
					connected[name] = true
				}
			}
		}
	}
	var down []string
	for _, name := range names {
		if !connected[name] {
			down = append(down, name)
		}
	}
	return down
}

// AddMarketplace registers a cloned catalogue.
//
// --scope user rather than project: project scope writes into the cloned
// repository's own .claude/settings.json, which would put the marketplace in
// the diff and then in whatever the agent commits.
func (claudeCode) AddMarketplace(r *Run, source string) Command {
	return Command{
		Path: "claude",
		Args: []string{"plugin", "marketplace", "add", source, "--scope", "user"},
		Dir:  r.layout.Workspace,
		Env:  r.agentEnv,
	}
}

func (claudeCode) InstallPlugin(r *Run, id string) Command {
	return Command{
		Path: "claude",
		Args: []string{"plugin", "install", id, "--scope", "user", "--json"},
		Dir:  r.layout.Workspace,
		Env:  r.agentEnv,
	}
}

// Launch passes the prompt on stdin, as the contract requires. -p is --print, a
// switch and not an option with a value: a prompt after it is a positional
// argument, and one that opens with a dash — every chat prompt opens with
// "--- chat message ---" — is refused as an unknown option before the model is
// called. On the command line it would also be readable in /proc/<pid>/cmdline
// and capped at MAX_ARG_STRLEN, which a long thread reaches.
func (claudeCode) Launch(r *Run) Command {
	args := []string{"-p"}
	if r.usesClaudeSubscription() {
		// The stream, and not the single result object, is where the CLI says
		// how much of a subscription is used; see claudestream.go. With -p it
		// needs --verbose.
		args = append(args, "--output-format", "stream-json", "--verbose")
	} else {
		args = append(args, "--output-format", "json")
	}
	args = append(args, "--append-system-prompt", systemPrompt(r))
	if model := r.modelID(); model != "" {
		args = append(args, "--model", model)
	}
	if r.cfg.MaxTurns > 0 {
		args = append(args, "--max-turns", strconv.Itoa(r.cfg.MaxTurns))
	}
	if r.cfg.PermissionMode != "" {
		args = append(args, "--permission-mode", r.cfg.PermissionMode)
	}
	if allowed := r.claudeAllowedTools(); len(allowed) > 0 {
		args = append(args, "--allowedTools", strings.Join(allowed, ","))
	}
	if len(r.cfg.DeniedTools) > 0 {
		args = append(args, "--disallowedTools", strings.Join(r.cfg.DeniedTools, ","))
	}
	if r.hasMCPServers() {
		args = append(args, "--mcp-config", r.mcpConfigPath())
	}
	// Outside the working directory a write needs approval, and under -p there
	// is nobody to give it: without this the agent can read the extra
	// repositories and change none of them.
	for _, dir := range r.extraRepoDirs() {
		args = append(args, "--add-dir", dir)
	}
	// A later turn of a session continues the conversation of the first:
	// claude finds the transcript under $HOME by its id (§14a).
	if id := r.resumeID(); id != "" {
		r.claudeSession = id
		args = append(args, "--resume", id)
	} else {
		// Named here and not by the CLI, so that the transcript can be found
		// when the CLI is stopped before it prints the id.
		r.claudeSession = newClaudeSession()
		args = append(args, "--session-id", r.claudeSession)
	}
	return Command{Path: "claude", Args: args, Dir: r.layout.Workspace, Env: r.agentEnv,
		Stdin: bytes.NewReader(r.prompt)}
}

// platformToolsRule pre-approves every tool of the platform's own MCP server.
const platformToolsRule = "mcp__" + runv1.PlatformMCPServer + "__*"

// claudeAllowedTools is the role's allow list, plus the platform's own MCP
// tools whenever the run carries that server.
//
// Always, and not left to the role. --allowedTools grants approval; it does not
// narrow what the agent sees. Under -p a call that needs approval is refused, so
// a role whose list does not name the server — or a role with no list at all in
// the default permission mode — gets an agent that sees run_agent and is refused
// every call to it. Nothing is widened by adding it: the server is the
// platform's, its token is this run's, and depth, children and budget are
// enforced behind it. --disallowedTools still wins over this, so a ceiling that
// denies the server or one of its tools is honoured.
func (r *Run) claudeAllowedTools() []string {
	allowed := r.cfg.AllowedTools
	if _, ok := r.mcpServers()[runv1.PlatformMCPServer]; !ok || slices.Contains(allowed, platformToolsRule) {
		return allowed
	}
	return append(slices.Clone(allowed), platformToolsRule)
}

// claudeResult is the shape of `claude -p --output-format json`, and of the
// last event of stream-json.
type claudeResult struct {
	Result     string      `json:"result"`
	IsError    bool        `json:"is_error"`
	Subtype    string      `json:"subtype"`
	SessionID  string      `json:"session_id"`
	NumTurns   int32       `json:"num_turns"`
	TotalCost  float64     `json:"total_cost_usd"`
	DurationMs int64       `json:"duration_ms"`
	Usage      claudeUsage `json:"usage"`
}

// claudeUsage is the tokens of a result, or of one answer in the transcript.
type claudeUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
}

// FilterOutput implements outputFilter, for the runs Launch starts with the
// event stream.
func (claudeCode) FilterOutput(r *Run, out io.Writer) agentOutput {
	if !r.usesClaudeSubscription() {
		return nil
	}
	return newClaudeStream(out, r.clock)
}

// usesClaudeSubscription is a run whose model key is a subscription token.
func (r *Run) usesClaudeSubscription() bool { return runv1.IsClaudeOAuthToken(r.secrets.LLMAPIKey) }

func (claudeCode) Parse(stdout []byte) AgentResult {
	var parsed claudeResult
	if err := json.Unmarshal(lastJSONObject(stdout), &parsed); err != nil {
		// The CLI printed something this build does not recognise. Falling back
		// to the raw text keeps the work and leaves the usage to the transcript
		// (claudetranscript.go). Losing that too is the right way round: a run
		// reported with no cost is a billing question, and a run reported with
		// no result is a lost run.
		return AgentResult{Text: string(stdout)}
	}
	result := AgentResult{
		Text:      parsed.Result,
		SessionID: parsed.SessionID,
		Usage: &runv1.Usage{
			NumTurns: parsed.NumTurns,
			// Money as a decimal string, never a float on the wire: the CLI
			// gives a float and this is the last point at which it can be
			// pinned to six places before it becomes a bill.
			TotalCostUSD:     runv1.MoneyUSD(strconv.FormatFloat(parsed.TotalCost, 'f', 6, 64)),
			InputTokens:      parsed.Usage.InputTokens,
			OutputTokens:     parsed.Usage.OutputTokens,
			CacheReadTokens:  parsed.Usage.CacheReadInputTokens,
			CacheWriteTokens: parsed.Usage.CacheCreationInputTokens,
			SessionID:        parsed.SessionID,
		},
		// With --resume the cost includes every earlier turn's; the tokens and
		// the turns are this launch's alone.
		Running: runningTotals{Cost: true},
	}
	if parsed.IsError {
		// A rejected key or an unreachable API ends here, on stdout, with an
		// empty stderr. The result text is then the CLI's error, not the
		// model's answer.
		result.Error = orDefault(strings.TrimSpace(parsed.Result), parsed.Subtype)
		if result.Error == "" {
			result.Error = "the CLI reported an error and gave no detail"
		}
	}
	return result
}

// ---------------------------------------------------------------------------

// codex is the codex CLI.
type codex struct{}

func (codex) Name() runv1.AgentType { return runv1.AgentCodex }

func (codex) Env(r *Run) []string {
	env := append(baseEnv(r),
		"OPENAI_MODEL="+r.modelID(),
		"CODEX_HOME="+filepath.Join(r.layout.Home, ".codex"),
	)
	if r.usesCodexAccessToken() {
		// Alone: the CLI prefers CODEX_API_KEY, and would send this token as
		// an API key.
		return append(env, "CODEX_ACCESS_TOKEN="+r.secrets.LLMAPIKey)
	}
	env = append(env, "OPENAI_API_KEY="+r.secrets.LLMAPIKey)
	if r.gateway() == "" {
		// The only variable `codex exec` signs in to OpenAI with: given
		// OPENAI_API_KEY alone it is not logged in. Behind a gateway the
		// provider names its own variable, and the gateway's key is no
		// business of OpenAI's.
		env = append(env, "CODEX_API_KEY="+r.secrets.LLMAPIKey)
	}
	return env
}

// usesCodexAccessToken is a run signed in as a member of a ChatGPT workspace.
func (r *Run) usesCodexAccessToken() bool { return runv1.IsCodexAccessToken(r.secrets.LLMAPIKey) }

// codexAccountArgs keeps the token owner's ChatGPT account out of the run, or
// returns nothing for an API key, which has no such account.
//
// Signed in to ChatGPT, codex connects the owner's connectors (their mail,
// their drive) as one more MCP server, and downloads the plugins installed in
// their account. The role allowed neither, and the agent is untrusted.
//
// Turning remote_plugin off does not stop the download: only turning plugins
// off does, and that takes the role's own with it. So a run that installed
// some keeps the feature, and the account's plugins with it;
// docs/how-to/provide-run-credentials.md says what to do about that.
func codexAccountArgs(r *Run) []string {
	if !r.usesCodexAccessToken() {
		return nil
	}
	args := []string{"--disable", "apps", "--disable", "remote_plugin"}
	if !r.pluginsInstalled {
		args = append(args, "--disable", "plugins")
	}
	return args
}

func (codex) PrepareMCP(r *Run) ([]string, error) {
	// codex reads TOML and resolves header values through env_http_headers,
	// which names the variable rather than carrying the value.
	servers, env, err := codexMCPConfig(r.secrets.MCPConfig)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(r.layout.Home, ".codex", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, failWrap(runv1.ExitConfig, "LayoutUnwritable", err, "creating %s", filepath.Dir(path))
	}
	// Appended, not written. The plugins phase runs before this one and records
	// what it installed in this same file — codex keeps its marketplaces and
	// its enabled plugins in config.toml — so a truncating write here would
	// silently undo the whole of it on every codex run.
	existing, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, failWrap(runv1.ExitConfig, "LayoutUnreadable", err, "reading %s", path)
	}
	body := servers
	if len(bytes.TrimSpace(existing)) > 0 {
		body = string(existing) + "\n" + servers
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		return nil, failWrap(runv1.ExitConfig, "LayoutUnwritable", err, "writing %s", path)
	}
	return env, nil
}

func (codex) AddMarketplace(r *Run, source string) Command {
	return Command{
		Path: "codex",
		Args: []string{"plugin", "marketplace", "add", source, "--json"},
		Dir:  r.layout.Workspace,
		Env:  r.agentEnv,
	}
}

func (codex) InstallPlugin(r *Run, id string) Command {
	return Command{
		Path: "codex",
		Args: []string{"plugin", "add", id, "--json"},
		Dir:  r.layout.Workspace,
		Env:  r.agentEnv,
	}
}

func (codex) VerifyMCP(r *Run) (*MCPCheck, error) {
	return &MCPCheck{List: Command{
		Path: "codex",
		Args: []string{"mcp", "list"},
		Dir:  r.layout.Workspace,
		Env:  r.agentEnv,
	}}, nil
}

// sandboxFor translates a permission mode into codex's sandbox. codex has no
// per-tool switch for its built-ins, so the whole of a role's file and shell
// access is decided here — which is why an unknown mode maps to the most
// restrictive setting rather than to the default.
func sandboxFor(mode string) []string {
	switch mode {
	case "plan":
		return []string{"-s", "read-only"}
	case "acceptEdits":
		return []string{"-s", "workspace-write"}
	case "bypassPermissions":
		return []string{"--dangerously-bypass-approvals-and-sandbox"}
	default:
		return []string{"-s", "read-only"}
	}
}

func (codex) Launch(r *Run) Command {
	args := []string{"exec"}
	// Images the request arrived with are attached to the prompt rather than
	// left for the model to find: codex's shell can list them, but only an
	// attachment is something the model sees. One --image per file, and right
	// after exec on purpose: the option takes one or more values, so a
	// positional after it — the "-" below — would be read as one more image.
	// The next argument starting with a dash is what ends its list. PDFs and
	// text are files the agent reads with its shell, and need nothing here.
	for _, path := range r.imageInputs() {
		args = append(args, "--image", path)
	}
	// A run without a repository starts in a directory codex refuses to work in
	// unless told otherwise. The check guards files with no history to go back
	// to, and everything here goes with the pod.
	args = append(args, "--json", "--skip-git-repo-check")
	args = append(args, sandboxFor(r.cfg.PermissionMode)...)
	// workspace-write is the working directory; the extra repositories are
	// writable only when named.
	for _, dir := range r.extraRepoDirs() {
		args = append(args, "--add-dir", dir)
	}
	args = append(args, codexGatewayArgs(r.gateway())...)
	args = append(args, codexAccountArgs(r)...)
	if model := r.modelID(); model != "" {
		args = append(args, "-m", model)
	}
	// codex has no --append-system-prompt: the instruction becomes a prefix of
	// the prompt itself. Same content, different carrier — and the difference is
	// invisible to the role that asked for it, which is the point.
	//
	// Read from stdin, which "-" forces, for the reasons claude-code's is: an
	// argument is visible in ps and capped in length.
	prompt := systemPrompt(r) + "\n\n" + string(r.prompt)
	// A later turn of a session is exec's resume subcommand, after exec's
	// own options, with the conversation's id: the instruction is already in
	// the conversation it resumes, so only the person's messages go in.
	if id := r.resumeID(); id != "" {
		args = append(args, "resume", id)
		prompt = string(r.prompt)
	}
	args = append(args, "-")
	return Command{Path: "codex", Args: args, Dir: r.layout.Workspace, Env: r.agentEnv,
		Stdin: strings.NewReader(prompt)}
}

// codexGatewayProvider names the model provider a gateway is declared as.
const codexGatewayProvider = "haliphron-gateway"

// codexGatewayArgs declares the gateway as a codex model provider and selects
// it, or returns nothing when there is no gateway.
//
// On the command line rather than in config.toml. The plugins phase and
// PrepareMCP both append to that file, and an override here cannot be undone
// by either of them, nor by a config.toml the repository brings along.
//
// The gateway is a root; codex is given the OpenAI-style base under it, and
// appends /responses. wire_api is responses because it is the only one this
// codex speaks — "chat" is a startup error — and env_key reuses the variable
// Env already sets, so the key is in exactly one place.
func codexGatewayArgs(gateway string) []string {
	if gateway == "" {
		return nil
	}
	set := func(key, value string) []string {
		return []string{"-c", key + "=" + tomlString(value)}
	}
	provider := "model_providers." + codexGatewayProvider + "."
	var args []string
	args = append(args, set("model_provider", codexGatewayProvider)...)
	args = append(args, set(provider+"name", codexGatewayProvider)...)
	args = append(args, set(provider+"base_url", gateway+"/v1")...)
	args = append(args, set(provider+"env_key", "OPENAI_API_KEY")...)
	args = append(args, set(provider+"wire_api", "responses")...)
	return args
}

// codexEvent is one line of `codex exec --json`.
type codexEvent struct {
	Type string `json:"type"`
	// ThreadID is thread.started's: the id `exec resume` takes.
	ThreadID string `json:"thread_id"`
	// Item is item.completed's: a message, a command, a warning.
	Item struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"item"`
	// Message is a bare "error" event's; turn.failed uses Error.
	Message string `json:"message"`
	Error   struct {
		Message string `json:"message"`
	} `json:"error"`
	Usage struct {
		InputTokens           int64 `json:"input_tokens"`
		OutputTokens          int64 `json:"output_tokens"`
		CachedInputTokens     int64 `json:"cached_input_tokens"`
		CacheWriteInputTokens int64 `json:"cache_write_input_tokens"`
	} `json:"usage"`
}

// Parse keeps the last message the agent completed: codex prints what it says
// between its commands as messages too, and the answer is the last one, as
// claude-code's result is.
func (codex) Parse(stdout []byte) AgentResult {
	// `exec resume` goes on counting from where the conversation stood.
	result := AgentResult{Usage: &runv1.Usage{}, Running: runningTotals{Tokens: true}}

	for _, line := range strings.Split(string(stdout), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var event codexEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			continue
		}
		switch event.Type {
		case "thread.started":
			result.SessionID = event.ThreadID
			result.Usage.SessionID = event.ThreadID
		case "item.completed":
			// An item of type "error" is a warning the turn goes on after.
			if event.Item.Type == "agent_message" && strings.TrimSpace(event.Item.Text) != "" {
				result.Text = event.Item.Text
			}
		case "error", "turn.failed":
			// The last one wins, as with usage: codex retries and reports each
			// failure, and the one it gave up on is the one that matters.
			if msg := orDefault(event.Error.Message, event.Message); msg != "" {
				result.Error = msg
			}
		}
		if event.Usage.InputTokens > 0 || event.Usage.OutputTokens > 0 {
			// Last one wins: codex reports cumulative usage per turn, so the
			// final event carries the total. Summing would double-count.
			result.Usage.InputTokens = event.Usage.InputTokens
			result.Usage.OutputTokens = event.Usage.OutputTokens
			result.Usage.CacheReadTokens = event.Usage.CachedInputTokens
			result.Usage.CacheWriteTokens = event.Usage.CacheWriteInputTokens
			result.Usage.NumTurns++
		}
	}
	if result.Text == "" {
		// Nothing recognisable. Keeping the raw stream is worth more than an
		// empty result: somebody will read it.
		result.Text = string(stdout)
	}
	return result
}

// ---------------------------------------------------------------------------

// referenceSecrets rewrites an MCP configuration so that header values are
// replaced by references, and returns the variables the child process needs for
// those references to resolve.
//
// The configuration file outlives the pod in log chunks and in dumps. The
// child's environment does not, which is the whole reason for the indirection.
func referenceSecrets(config []byte, reference func(name string) string) ([]byte, []string, error) {
	if len(config) == 0 {
		return config, nil, nil
	}
	var doc struct {
		Servers map[string]map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal(config, &doc); err != nil {
		return nil, nil, failWrap(runv1.ExitConfig, "MalformedSecret", err,
			"%s does not parse", runv1.SecretKeyMCPConfig)
	}

	var env []string
	names := make([]string, 0, len(doc.Servers))
	for name := range doc.Servers {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		server := doc.Servers[name]
		raw, ok := server["headers"]
		if !ok {
			continue
		}
		var headers map[string]string
		if err := json.Unmarshal(raw, &headers); err != nil {
			continue
		}
		headerNames := make([]string, 0, len(headers))
		for h := range headers {
			headerNames = append(headerNames, h)
		}
		sort.Strings(headerNames)

		for _, header := range headerNames {
			variable := envNameFor(name, header)
			env = append(env, variable+"="+headers[header])
			headers[header] = reference(variable)
		}
		replaced, err := json.Marshal(headers)
		if err != nil {
			return nil, nil, failWrap(runv1.ExitConfig, "MalformedSecret", err, "rewriting headers of %s", name)
		}
		server["headers"] = replaced
		doc.Servers[name] = server
	}

	out, err := json.Marshal(doc)
	if err != nil {
		return nil, nil, failWrap(runv1.ExitConfig, "MalformedSecret", err, "rendering the MCP configuration")
	}
	return out, env, nil
}

// envNameFor builds a variable name from a server and a header. Deterministic,
// so the rendered configuration is the same on every attempt and a diff between
// two runs means something.
func envNameFor(server, header string) string {
	clean := func(s string) string {
		var b strings.Builder
		for _, c := range strings.ToUpper(s) {
			switch {
			case c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
				b.WriteRune(c)
			default:
				b.WriteByte('_')
			}
		}
		return b.String()
	}
	return "HALIPHRON_MCP_" + clean(server) + "_" + clean(header)
}

// codexMCPConfig renders the servers as TOML with header values referenced
// through env_http_headers.
func codexMCPConfig(config []byte) (string, []string, error) {
	if len(config) == 0 {
		return "", nil, nil
	}
	var doc struct {
		Servers map[string]struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
			Env     map[string]string `json:"env"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(config, &doc); err != nil {
		return "", nil, failWrap(runv1.ExitConfig, "MalformedSecret", err,
			"%s does not parse", runv1.SecretKeyMCPConfig)
	}

	names := make([]string, 0, len(doc.Servers))
	for name := range doc.Servers {
		names = append(names, name)
	}
	sort.Strings(names)

	var b strings.Builder
	var env []string
	for _, name := range names {
		server := doc.Servers[name]
		fmt.Fprintf(&b, "[mcp_servers.%s]\n", tomlKey(name))
		if server.Command != "" {
			fmt.Fprintf(&b, "command = %s\n", tomlString(server.Command))
			if len(server.Args) > 0 {
				quoted := make([]string, len(server.Args))
				for i, a := range server.Args {
					quoted[i] = tomlString(a)
				}
				fmt.Fprintf(&b, "args = [%s]\n", strings.Join(quoted, ", "))
			}
		}
		if server.URL != "" {
			fmt.Fprintf(&b, "url = %s\n", tomlString(server.URL))
		}
		if len(server.Headers) > 0 {
			headers := make([]string, 0, len(server.Headers))
			for h := range server.Headers {
				headers = append(headers, h)
			}
			sort.Strings(headers)

			pairs := make([]string, 0, len(headers))
			for _, h := range headers {
				variable := envNameFor(name, h)
				env = append(env, variable+"="+server.Headers[h])
				pairs = append(pairs, tomlString(h)+" = "+tomlString(variable))
			}
			// The value is the variable's name, not its contents. codex reads
			// the variable at connect time and the file never holds the secret.
			fmt.Fprintf(&b, "env_http_headers = { %s }\n", strings.Join(pairs, ", "))
		}
		b.WriteString("\n")
	}
	return b.String(), env, nil
}

// tomlKey quotes a table key when it is not a bare one.
func tomlKey(s string) string {
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return tomlString(s)
		}
	}
	return s
}

// tomlString quotes a basic TOML string. json.Marshal produces exactly the
// escaping TOML's basic strings use, which is why this is three lines rather
// than an escape table with a bug in it.
func tomlString(s string) string {
	quoted, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(quoted)
}

// lastJSONObject returns the final top-level JSON object in a stream. The CLIs
// print progress before their summary, and the summary is the last object; a
// parser that took the first would report the usage of the greeting.
func lastJSONObject(stdout []byte) []byte {
	text := strings.TrimSpace(string(stdout))
	if strings.HasPrefix(text, "{") && json.Valid([]byte(text)) {
		return []byte(text)
	}
	lines := strings.Split(text, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if strings.HasPrefix(line, "{") && json.Valid([]byte(line)) {
			return []byte(line)
		}
	}
	return nil
}
