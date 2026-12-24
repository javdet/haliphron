package entrypoint

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// What an antigravity run may do, and the hook that holds it to that.
//
// agy has permission rules of its own and they cannot carry a role. Deny beats
// ask beats allow whatever the order, so "nothing but X" cannot be written; and
// a call that needs approval ends a headless turn there and then, with an empty
// answer and exit 0. claude-code under -p, which the contract's table is
// written against, refuses the call and lets the model carry on.
//
// A PreToolUse hook does exactly that. agy asks it about every tool call, a
// subagent's included; "deny" goes back to the model as the tool's error, and
// "auto_approve" lets the call through without a question. So the policy is
// computed here, by the same translation opencode's is, and handed to
// `haliphron-entrypoint agy-hook` in a variable of the agy process, which no
// command the agent runs can change.
//
// agy ignores a hook that fails. That is safe only because the run is never
// started with --dangerously-skip-permissions, not even for bypassPermissions:
// with no verdict from the hook, agy falls back to asking, and the turn ends
// rather than the call going through.

// agyPolicyEnv carries the policy to the hook.
const agyPolicyEnv = "HALIPHRON_AGY_POLICY"

// agyPolicy is what the hook decides by.
type agyPolicy struct {
	// Workspace is where the agent works, Launch where agy was started. They
	// differ when the repository is not trusted.
	Workspace string `json:"workspace"`
	Launch    string `json:"launch"`
	// Rules are ordered, and the last match decides.
	Rules []openCodeRule `json:"rules"`
	// HasDenies is whether the role denies anything. A tool this build does not
	// know could be a way round a deny, so with one it is refused.
	HasDenies bool `json:"hasDenies"`
	// AlwaysRead are directories agy tells the model to read: the schemas of
	// its MCP tools, its skills.
	AlwaysRead []string `json:"alwaysRead"`
	// Protected are never edited: agy's own configuration, and the directory it
	// loads a workspace's hooks from.
	Protected []string `json:"protected"`
	// Unprotected are the parts of Protected that are the agent's own.
	Unprotected []string `json:"unprotected"`
	// MaxTurns bounds the model calls of one launch; TurnsFile counts them.
	MaxTurns  int    `json:"maxTurns"`
	TurnsFile string `json:"turnsFile"`
	// PinModel keeps subagents on the run's model.
	PinModel bool `json:"pinModel"`
}

// agyPolicy translates the permission mode and the tool policy.
//
// The model is claude-code under -p, as it is for opencode: outside
// bypassPermissions the shell, the web, edits (unless acceptEdits), every MCP
// tool and every file outside the run's directories are refused, the allow list
// grants back what it names, and the deny list comes last.
func (r *Run) agyPolicy() agyPolicy {
	mode := r.cfg.PermissionMode
	home := filepath.Join(r.layout.Home, ".gemini")
	brain := filepath.Join(r.agyDir(), "brain")
	roots := append([]string{r.layout.Workspace}, r.extraRepoDirs()...)

	policy := agyPolicy{
		Workspace: r.layout.Workspace,
		Launch:    r.agyLaunchDir(),
		HasDenies: len(r.cfg.DeniedTools) > 0,
		AlwaysRead: []string{filepath.Join(r.agyDir(), "mcp"), filepath.Join(r.agyDir(), "builtin"),
			filepath.Join(r.agyConfigDir(), "plugins")},
		Protected:   []string{home},
		Unprotected: []string{brain},
		MaxTurns:    r.cfg.MaxTurns,
		TurnsFile:   filepath.Join(r.layout.RunPrivate, "agy-turns"),
		PinModel:    r.gateway() != "",
	}
	if policy.Launch != policy.Workspace {
		policy.Protected = append(policy.Protected, policy.Launch)
	}

	under := func(action string, dirs []string) []openCodeRule {
		var out []openCodeRule
		for _, dir := range dirs {
			dir = filepath.ToSlash(dir)
			out = append(out, allow(action, dir), allow(action, dir+"/*"))
		}
		return out
	}

	var grants, denies []openCodeRule
	for _, entry := range r.cfg.AllowedTools {
		rules, ok := agyToolRules(entry, "allow", r.layout)
		if !ok {
			r.logf("antigravity: the allowed tool %q has no antigravity equivalent and grants nothing", entry)
			continue
		}
		for _, rule := range rules {
			switch {
			case mode == "plan" && (rule.Action == "edit" || rule.Action == "shell" || rule.Action == "*"):
				// In plan mode nothing writes, whatever the list says.
			case (rule.Action == "edit" || rule.Action == "read") && rule.Resource == "*":
				// The tool without a path is the tool on the run's own
				// directories; anything further is named by path.
				grants = append(grants, under(rule.Action, roots)...)
			default:
				grants = append(grants, rule)
			}
		}
	}
	for _, entry := range r.cfg.DeniedTools {
		rules, ok := agyToolRules(entry, "deny", r.layout)
		if !ok || rules[0].Action == "skill" {
			// A skill is a file the model reads; there is no tool to refuse.
			r.errorf("antigravity: the denied tool %q has no antigravity equivalent and cannot be enforced", entry)
			continue
		}
		denies = append(denies, rules...)
	}
	if _, ok := r.mcpServers()[runv1.PlatformMCPServer]; ok {
		grants = append(grants, allow(platformToolsRule, "*"))
	}

	if mode == "bypassPermissions" {
		policy.Rules = append([]openCodeRule{allow("*", "*")}, denies...)
		return policy
	}

	rules := []openCodeRule{
		deny("*", "*"),
		allow("glob", "*"), allow("grep", "*"), allow("subagent", "*"), allow("notes", "*"),
	}
	rules = append(rules, under("read", append(slices.Clone(roots), policy.Launch, brain))...)
	rules = append(rules, under("edit", []string{brain})...)
	if mode == "acceptEdits" {
		rules = append(rules, under("edit", roots)...)
	}
	policy.Rules = append(append(rules, grants...), denies...)
	return policy
}

// agyToolRules is claudeToolRules with MCP tools kept in claude-code's own
// spelling, mcp__server__tool: agy names the server and the tool apart, so
// there is no need for a spelling in which two servers can look alike.
func agyToolRules(entry, effect string, layout Layout) ([]openCodeRule, bool) {
	entry = strings.TrimSpace(entry)
	rest, found := strings.CutPrefix(entry, "mcp__")
	if !found {
		return claudeToolRules(entry, effect, layout)
	}
	if rest == "" || strings.ContainsAny(rest, "()") {
		return nil, false
	}
	action := entry
	if !strings.Contains(rest, "__") {
		action = strings.TrimSuffix(entry, "*") + "*"
		if !strings.HasSuffix(entry, "*") {
			action = entry + "__*"
		}
	}
	return []openCodeRule{{Action: action, Resource: "*", Effect: effect}}, true
}

func agyMCPAction(server, tool string) string {
	return "mcp__" + openCodeToolName(server) + "__" + openCodeToolName(tool)
}

// effect is what the last matching rule says, "deny" when none matches.
func (p *agyPolicy) effect(action, resource string) string {
	for i := len(p.Rules) - 1; i >= 0; i-- {
		if ruleMatches(p.Rules[i].Action, action) && ruleMatches(p.Rules[i].Resource, resource) {
			return p.Rules[i].Effect
		}
	}
	return "deny"
}

func (p *agyPolicy) allows(action, resource string) bool {
	return p.effect(action, resource) == "allow"
}

// ruleMatches is opencode's wildcard: * is anything, ? one character, and a
// trailing " *" is optional, so "git push *" is the bare command as well.
func ruleMatches(pattern, value string) bool {
	if pattern == "*" || pattern == value {
		return true
	}
	expr := regexp.QuoteMeta(pattern)
	expr = strings.ReplaceAll(expr, `\*`, ".*")
	expr = strings.ReplaceAll(expr, `\?`, ".")
	if strings.HasSuffix(expr, " .*") {
		expr = strings.TrimSuffix(expr, " .*") + "( .*)?"
	}
	re, err := regexp.Compile("^(?s:" + expr + ")$")
	return err == nil && re.MatchString(value)
}

// agyArgs are a tool call's arguments.
type agyArgs map[string]any

func (a agyArgs) text(keys ...string) string {
	for _, key := range keys {
		if s, ok := a[key].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// agyPathKeys are the names agy's file tools give their path. The older tool
// names are still in the binary and appear for some models, so both spellings
// are read.
var agyPathKeys = []string{"Path", "AbsolutePath", "TargetFile", "DirectoryPath", "SearchPath",
	"SearchDirectory", "NotebookPath", "FilePath"}

// refuse returns why a tool call is refused, or "" when it may go ahead.
func (p *agyPolicy) refuse(tool string, args agyArgs) string {
	switch tool {
	case "run_command":
		return p.refuseShell(args.text("CommandLine", "Command"))

	case "run_workflow", "notebook_execution", "send_command_input", "execute_browser_javascript":
		// A program rather than a command: nothing in it can be matched.
		return p.refuseOpaque(tool)

	case "manage_task":
		if args.text("Action") == "send_input" {
			return p.refuseOpaque("input to a running command")
		}
		return ""

	case "write_file", "edit_file", "write_to_file", "replace_file_content", "multi_replace_file_content",
		"sed_file", "notebook_edit":
		return p.refusePath("edit", args.text(agyPathKeys...))

	case "read_file", "view_file":
		return p.refusePath("read", args.text(agyPathKeys...))

	case "list_dir", "find_by_name", "grep_search":
		action := "glob"
		if tool == "grep_search" {
			action = "grep"
		}
		if !p.allows(action, "*") {
			return "the role does not allow " + tool
		}
		return p.refusePath("read", args.text(agyPathKeys...))

	case "search_web":
		if !p.allows("websearch", "*") {
			return "the role does not allow web search"
		}
		return ""

	case "read_url", "read_url_content":
		url := args.text("Url", "URL", "url")
		if url == "" || !p.allows("webfetch", url) {
			return "the role does not allow fetching " + orDefault(url, "a URL")
		}
		return ""

	case "call_mcp_tool", "list_resources", "read_resource":
		server := args.text("ServerName")
		name := orDefault(args.text("ToolName"), tool)
		if server == "" || !p.allows(agyMCPAction(server, name), "*") {
			return fmt.Sprintf("the role does not allow the tool %s of the MCP server %s", name, orDefault(server, "?"))
		}
		return ""

	case "invoke_subagent":
		if name := args.text("TypeName"); !p.allows("subagent", name) {
			return "the role does not allow the subagent " + name
		}
		return ""

	case "ask_question":
		return "nobody is there to answer. Decide yourself, and say in your answer what you assumed"

	case "update_steps", "send_message", "manage_subagents", "wait", "wait_5_seconds", "finish", "command_status":
		// The agent's own bookkeeping: nothing outside the run sees it.
		return ""
	}
	if !p.allows("tool", tool) || p.HasDenies {
		return "the role does not allow the tool " + tool
	}
	return ""
}

// refuseOpaque is a program the policy cannot look into: allowed only where
// every command is.
func (p *agyPolicy) refuseOpaque(what string) string {
	every, denied := p.shellGrant()
	if every && !denied {
		return ""
	}
	return "the role allows only some commands, and " + what + " could run any"
}

// shellGrant is whether every command is allowed but for those denied by name,
// and whether any is.
func (p *agyPolicy) shellGrant() (every, denied bool) {
	for _, rule := range p.Rules {
		if !ruleMatches(rule.Action, "shell") {
			continue
		}
		switch {
		case rule.Resource == "*":
			every, denied = rule.Effect == "allow", false
		case rule.Effect == "deny":
			denied = true
		}
	}
	return every, denied
}

func (p *agyPolicy) refuseShell(line string) string {
	every, denied := p.shellGrant()
	if every && !denied {
		return ""
	}
	parts, err := parseShell(line)
	if err != nil {
		return "the role allows only some commands, and this command line cannot be read to check it; write it more simply"
	}
	if len(parts) == 0 {
		return "the command is empty"
	}
	changesDir := false
	for _, part := range parts {
		for _, form := range part.denyForms(0) {
			for i := len(p.Rules) - 1; i >= 0 && p.Rules[i].Effect == "deny"; i-- {
				if ruleMatches(p.Rules[i].Action, "shell") && ruleMatches(p.Rules[i].Resource, form) {
					return fmt.Sprintf("the role denies the command %q", form)
				}
			}
		}
		if every {
			continue
		}
		if len(part.words) > 0 && !p.allows("shell", part.text()) {
			return fmt.Sprintf("the role does not allow the command %q", part.text())
		}
		if len(part.words) > 0 && (part.words[0] == "cd" || part.words[0] == "pushd") {
			changesDir = true
		}
		// An allowed command does not bring the files it is redirected to with
		// it: "echo" is not permission to write any file.
		for _, redirect := range part.redirects {
			action := "read"
			if redirect.write {
				action = "edit"
			}
			switch {
			case redirect.path == "/dev/null", redirect.path == "/dev/stdout", redirect.path == "/dev/stderr":
				continue
			case redirect.dynamic, changesDir && !filepath.IsAbs(redirect.path):
				return fmt.Sprintf("the role allows only some files, and which one the redirection to %q names cannot be told",
					redirect.path)
			}
			if why := p.refusePath(action, redirect.path); why != "" {
				return why
			}
		}
	}
	return ""
}

// refusePath checks a file a tool names, both as it is written and as it is
// once symbolic links are followed: a link in the work tree is the
// repository's, and it can point anywhere.
func (p *agyPolicy) refusePath(action, name string) string {
	if name == "" {
		return "the call names no file"
	}
	name = strings.TrimPrefix(name, "file://")
	if !filepath.IsAbs(name) {
		name = filepath.Join(p.Workspace, name)
	}
	name = filepath.Clean(name)
	for _, candidate := range []string{name, resolveExisting(name)} {
		if action == "edit" && underAny(p.Protected, candidate) && !underAny(p.Unprotected, candidate) {
			return fmt.Sprintf("%s is part of how this run is configured and is not yours to change; work in %s",
				name, p.Workspace)
		}
		if action == "read" && underAny(p.AlwaysRead, candidate) {
			continue
		}
		if !p.allows(action, filepath.ToSlash(candidate)) {
			verb := "reading"
			if action == "edit" {
				verb = "changing"
			}
			return fmt.Sprintf("the role does not allow %s %s", verb, name)
		}
	}
	return ""
}

// underAny is whether path is one of dirs or below one, whichever way the
// directory itself is spelled.
func underAny(dirs []string, path string) bool {
	for _, dir := range dirs {
		for _, root := range []string{filepath.Clean(dir), resolveExisting(dir)} {
			if path == root || strings.HasPrefix(path, root+string(filepath.Separator)) {
				return true
			}
		}
	}
	return false
}

// resolveExisting follows the links of the part of a path that exists.
func resolveExisting(path string) string {
	rest := ""
	for dir := filepath.Clean(path); ; dir = filepath.Dir(dir) {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(real, rest)
		}
		if target, err := os.Readlink(dir); err == nil {
			// A link to a file that does not exist yet is still written through.
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(dir), target)
			}
			return filepath.Join(target, rest)
		}
		if dir == filepath.Dir(dir) {
			return filepath.Clean(path)
		}
		rest = filepath.Join(filepath.Base(dir), rest)
	}
}

// ---------------------------------------------------------------------------
// The hook

// agyHookBudget is how long the hook takes before it refuses for want of a
// verdict. Well inside the timeout hooks.json gives it: agy ignores a hook that
// runs out of time.
const agyHookBudget = 20 * time.Second

type agyHookInput struct {
	Event            string `json:"hookEventName"`
	Conversation     string `json:"conversationId"`
	RootConversation string `json:"rootConversationId"`
	ToolCall         struct {
		Name string  `json:"name"`
		Args agyArgs `json:"args"`
	} `json:"toolCall"`
}

// AgyHook is `haliphron-entrypoint agy-hook <event>`: it answers one hook event
// of agy's on stdout. It always succeeds, because agy lets a call through to
// its own rules when a hook fails: whatever goes wrong here is a refusal.
func AgyHook(event string, stdin io.Reader, stdout io.Writer, getenv func(string) string) int {
	answer := make(chan any, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				answer <- agyHookFailure(event, fmt.Sprintf("the policy check failed: %v", p))
			}
		}()
		answer <- agyHookAnswer(event, stdin, getenv)
	}()
	var out any
	select {
	case out = <-answer:
	case <-time.After(agyHookBudget):
		out = agyHookFailure(event, "the policy check took too long")
	}
	_ = json.NewEncoder(stdout).Encode(out)
	return 0
}

func agyHookFailure(event, why string) any {
	if event == "PreToolUse" {
		return agyDeny(why)
	}
	return map[string]any{}
}

func agyDeny(why string) any {
	return map[string]any{"decision": "deny", "reason": "Refused: " + why +
		". Do not look for another way to do it; go on without it, and say in your answer what you could not do."}
}

func agyHookAnswer(event string, stdin io.Reader, getenv func(string) string) any {
	var policy agyPolicy
	raw := getenv(agyPolicyEnv)
	if raw == "" {
		return agyHookFailure(event, "this run's policy is missing")
	}
	if err := json.Unmarshal([]byte(raw), &policy); err != nil {
		return agyHookFailure(event, "this run's policy cannot be read")
	}
	var in agyHookInput
	if err := json.NewDecoder(stdin).Decode(&in); err != nil {
		return agyHookFailure(event, "the tool call cannot be read")
	}

	if event == "PreInvocation" {
		return policy.beforeModelCall(in)
	}
	if why := policy.refuse(in.ToolCall.Name, in.ToolCall.Args); why != "" {
		return agyDeny(why)
	}
	out := map[string]any{"decision": "auto_approve"}
	if model := in.ToolCall.Args.text("Model"); in.ToolCall.Name == "invoke_subagent" &&
		policy.PinModel && model != "" && model != "inherit" {
		// agy's model tiers are names of Google's, which a gateway does not
		// route. One model, the one the run names and is billed for.
		out["overwrite"] = map[string]any{"Model": "inherit"}
	}
	return out
}

// beforeModelCall counts the calls of the run's own agent and stops it at the
// role's limit. agy has no option for one, and the number it gives the hook
// starts over whenever a background task wakes the agent.
func (p *agyPolicy) beforeModelCall(in agyHookInput) any {
	if p.MaxTurns <= 0 || (in.RootConversation != "" && in.RootConversation != in.Conversation) {
		return map[string]any{}
	}
	file, err := os.OpenFile(p.TurnsFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return map[string]any{}
	}
	defer file.Close()
	if _, err := file.Write([]byte{'.'}); err != nil {
		return map[string]any{}
	}
	info, err := file.Stat()
	if err != nil || info.Size() <= int64(p.MaxTurns) {
		return map[string]any{}
	}
	return map[string]any{
		"injectSteps": []any{map[string]any{"errorMessage": map[string]any{
			"userMessage": fmt.Sprintf("reached the maximum number of turns (%d)", p.MaxTurns)}}},
		"terminationBehavior": "terminate",
	}
}
