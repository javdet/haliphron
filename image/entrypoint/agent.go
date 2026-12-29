package entrypoint

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Four runtimes, one entrypoint.
//
// Each has an image of its own, with one CLI in it, and the same entrypoint in
// all of them: the clone, uploads, notification, the checkpoint and log
// redaction are the same work every way. Four things differ — authentication,
// preparing the MCP configuration, the launch command and the output parser —
// and this file is those four things.
//
// The trap is asymmetry, and it is a security hole rather than a cosmetic
// discrepancy. codex has no analogue of --allowedTools for its built-in tools:
// file and shell access are set wholesale by the sandbox mode. A "read-only"
// role is plan mode plus a deny list on claude-code and -s read-only on codex,
// and if the translation is wrong the same role grants different powers on the
// two runtimes. The table in the contract is normative and the equivalence is
// a test, not an intention.

// Runtime is the per-CLI half of the work.
type Runtime interface {
	// Name is the agent type this runtime serves.
	Name() runv1.AgentType
	// Env is the environment for the agent's child process — built, not
	// inherited. The model key goes in under the name this CLI expects, and
	// the entrypoint's own credentials do not go in at all.
	Env(r *Run) []string
	// PrepareMCP renders the MCP configuration for this CLI, with header values
	// referenced rather than inlined, and returns the values that must reach
	// the child's environment for those references to resolve.
	PrepareMCP(r *Run) (env []string, err error)
	// VerifyMCP is how to prove the servers came up, or nil when this runtime
	// offers no way to check them.
	VerifyMCP(r *Run) (*MCPCheck, error)
	// Launch is the agent CLI itself.
	//
	// A runtime that has files to write first, and must not start without
	// them, also implements LaunchPreparer.
	Launch(r *Run) Command
	// Parse normalises this CLI's own output format into text and usage.
	Parse(stdout []byte) AgentResult
}

// outputFilter is a runtime whose CLI prints more than its result. What it
// returns stands between the CLI and everything that reads its stdout; nil when
// this run's output needs no filter.
type outputFilter interface {
	FilterOutput(r *Run, out io.Writer) agentOutput
}

// agentOutput is a CLI's stdout on its way to the log and the parser.
type agentOutput interface {
	io.Writer
	// Flush passes on what is held back once the CLI has exited.
	Flush()
	// Limits is what the output said about the model subscription.
	Limits() []runv1.RateLimit
}

// LaunchPreparer is a runtime with something to put in place before each
// launch. A failure here is a run that does not start, which is what a launch
// whose restrictions could not be written has to be.
type LaunchPreparer interface {
	PrepareLaunch(r *Run) error
}

// PluginInstaller is the part of a runtime that knows how to register a plugin
// catalogue and install from it.
//
// Separate from Runtime, and asserted for rather than required, because it is
// the one capability a runtime may genuinely lack: an agent added later with no
// plugin system of its own should skip the phase, not fail to compile.
// claude-code and codex implement it; the other two import plugins instead
// (PluginImporter).
type PluginInstaller interface {
	// AddMarketplace registers a catalogue. The argument is normally the local
	// directory the entrypoint has already cloned, for the reason plugins.go
	// gives: the CLI's own clone would not carry the run's git credential. On
	// the one path where that is refused it is called again with the original
	// source — see reservedMarketplaceName.
	AddMarketplace(r *Run, source string) Command
	// InstallPlugin installs one `plugin@marketplace`.
	InstallPlugin(r *Run, id string) Command
}

// AgentResult is what the model run produced, normalised.
//
// Normalised is the point: claude-code reports a cost and codex reports token
// counts, and a backend that had to branch on the runtime to read a usage
// record would grow that branch in four places.
type AgentResult struct {
	Text      string
	SessionID string
	ExitCode  int32
	Usage     *runv1.Usage
	// Running says which amounts of Usage the CLI counted from the start of the
	// conversation it resumed. phaseRun makes them the launch's own (ownUsage).
	Running runningTotals
	// Error is what the CLI itself reported as its failure — claude-code's
	// is_error result, codex's error events — or empty. It is not the model's
	// answer, and it is often the only explanation a crash leaves: a rejected
	// key exits 1 with nothing on stderr.
	Error string
	// Failed is a CLI that exited 0 and said in its output that it did not
	// finish. It is an agent failure all the same.
	Failed bool
}

// runtimeFor picks the implementation. The configuration has already been
// checked, so an unknown agent here is a bug rather than an input.
func runtimeFor(agent runv1.AgentType) (Runtime, error) {
	switch agent {
	case runv1.AgentClaudeCode:
		return claudeCode{}, nil
	case runv1.AgentCodex:
		return codex{}, nil
	case runv1.AgentOpenCode:
		return openCode{}, nil
	case runv1.AgentAntigravity:
		return antigravity{}, nil
	default:
		return nil, fail(runv1.ExitConfig, "UnknownAgent", "no runtime for %q", agent)
	}
}

// phaseAuth wires the model credential and the git credential helper.
//
// The token never goes into .git/config. Cloning through a URL with the token
// in it leaves it in the repository's configuration, which the agent will read
// and may send wherever it sees fit; a credential helper bound to the host does
// the same job and leaves nothing behind.
func phaseAuth(ctx context.Context, r *Run) error {
	rt, err := runtimeFor(r.cfg.Agent)
	if err != nil {
		return err
	}
	if only := runv1.SubscriptionTokenAgent(r.secrets.LLMAPIKey); only != "" {
		token, provider := "a Claude subscription OAuth token", "Anthropic"
		if only == runv1.AgentCodex {
			token, provider = "a Codex access token", "OpenAI"
		}
		if r.cfg.Agent != only {
			// Refused here rather than left to the provider: any other CLI
			// would send the token to a provider API and report a 401 that
			// says nothing about why.
			return fail(runv1.ExitConfig, "CredentialMismatch",
				"the model credential is %s, which authenticates %s only; "+
					"%s needs an API key for its own provider", token, only, r.cfg.Agent)
		}
		if r.secrets.LLMBaseURL != "" {
			// The backend refuses to store this pair. Refused here as well,
			// because the cost of being wrong is the token sent to the
			// gateway.
			return fail(runv1.ExitConfig, "CredentialMismatch",
				"the model credential is %s, which authenticates to %s only, and it has a gateway "+
					"endpoint (%s); store the gateway's API key instead", token, provider, r.secrets.LLMBaseURL)
		}
	}
	// What the agent's child process gets, and the whole of it. Not the
	// callback token, not one presigned link: the entrypoint handles those
	// before and after the run, and the agent has a shell. The run's git token
	// reaches the agent through the credential helper and the gh and glab
	// wrappers (agentGitAccess), never as a variable that would go stale an
	// hour into a session.
	r.agentEnv = rt.Env(r)
	if r.cfg.Agent == runv1.AgentCodex {
		// codex does not create CODEX_HOME and refuses every command without
		// it. Here, because the plugins phase already calls it.
		home := filepath.Join(r.layout.Home, ".codex")
		if err := os.MkdirAll(home, 0o700); err != nil {
			return failWrap(runv1.ExitConfig, "LayoutUnwritable", err, "creating %s", home)
		}
	}
	if r.cfg.Agent == runv1.AgentClaudeCode && len(r.cfg.ClaudeSettings) > 0 {
		names := make([]string, len(r.cfg.ClaudeSettings))
		for i, pair := range r.cfg.ClaudeSettings {
			names[i], _, _ = strings.Cut(pair, "=")
		}
		r.logf("the container sets %d Claude Code setting(s) for the agent: %s",
			len(names), strings.Join(names, ", "))
	}
	// The role's own variables, after the runtime's: a plugin's MCP server
	// that expands ${NAME} in its configuration inherits them from the CLI
	// that starts it. The names cannot shadow the runtime's — LoadSecrets has
	// refused the reserved ones — so the order is only for a stable log.
	if names := slices.Sorted(maps.Keys(r.secrets.AgentEnv)); len(names) > 0 {
		for _, name := range names {
			r.agentEnv = append(r.agentEnv, name+"="+r.secrets.AgentEnv[name])
		}
		r.logf("the role adds %d variable(s) to the agent's environment: %s",
			len(names), strings.Join(names, ", "))
	}
	if r.secrets.LLMBaseURL != "" {
		r.logf("model calls go through %s as %s", r.secrets.LLMBaseURL, r.cfg.Model)
	}

	if err := r.wireGitCredential(); err != nil {
		return err
	}
	// The tokens that expire are kept current for as long as this process
	// lives, which is as long as the pod: a session's later turns get the
	// token of their hour.
	r.startGitRefresher(ctx)
	if r.agentGitAccess() {
		if err := r.writeAgentGitTools(); err != nil {
			return err
		}
		if r.gitCreds.expiring() {
			r.logf("the agent can use git, gh and glab with the run's own token, which opens the run's " +
				"repositories only and is refreshed before it expires")
		} else {
			r.logf("the agent can use git, gh and glab with the stored git token, which does not expire " +
				"and opens whatever its account can")
		}
	}
	return nil
}

// wireGitCredential writes the credential helper for the run's repositories,
// or for its marketplace when it has none.
func (r *Run) wireGitCredential() error {
	if !r.cfg.HasRepo() {
		return r.wireMarketplaceCredential()
	}
	host, err := gitHost(r.cfg.RepoURL)
	if err != nil {
		return fail(runv1.ExitConfig, "RepoURLUnusable", "%s", err)
	}
	if len(r.cfg.ExtraRepos) == 0 && r.secrets.GitTokens == nil {
		if err := r.writeGitCredentialHelper(host); err != nil {
			return err
		}
		r.logf("model credential wired for %s; git credential helper at %s",
			r.cfg.Agent, r.gitCredentialHelperPath())
		return nil
	}
	return r.wireHostCredentials(host)
}

// wireHostCredentials is the git credential of a run with extra repositories
// or with a token that expires: one token per scope the run clones from, each
// in a file of its own, and a helper that answers each scope from its file.
//
// Only the hosts the spec names, and only those with a token. A scope in
// SecretKeyGitTokens on a host no repository of the run is on gets no answer,
// by the same rule that keeps the run's token from a marketplace a repository
// named. A host with tokens per owner (a GitHub App mints one per
// installation) is answered per owner only: its plain host entry, written for
// images that predate owner scopes, is not used.
func (r *Run) wireHostCredentials(primaryHost string) error {
	hosts := []string{primaryHost}
	for _, extra := range r.cfg.ExtraRepos {
		host, err := gitHost(extra.URL)
		if err != nil {
			return fail(runv1.ExitConfig, "RepoURLUnusable", "%s: %s", extra.Path, err)
		}
		if !slices.Contains(hosts, host) {
			hosts = append(hosts, host)
		}
	}
	return r.wireScopes(hosts, primaryHost)
}

// wireScopes writes a token file per scope of the given hosts, records them
// in r.gitCreds and writes the helper that answers them.
func (r *Run) wireScopes(hosts []string, primaryHost string) error {
	creds := &gitCredentials{}
	add := func(scope, host, owner string, entry runv1.GitHostToken) error {
		c := &gitCredential{scope: scope, host: host, owner: owner, provider: entry.Provider,
			path: r.gitTokenFile(scope), token: entry.Token}
		if entry.ExpiresAt != nil {
			expires := *entry.ExpiresAt
			c.expires = &expires
		}
		if err := writeTokenFile(c.path, entry.Token); err != nil {
			return failWrap(runv1.ExitConfig, "LayoutUnwritable", err, "writing %s", c.path)
		}
		creds.list = append(creds.list, c)
		return nil
	}
	for _, host := range hosts {
		var scoped []string
		for scope, entry := range r.secrets.GitTokens {
			h, owner, err := runv1.ParseGitScope(scope)
			if err == nil && owner != "" && strings.EqualFold(h, host) && entry.Token != "" {
				scoped = append(scoped, scope)
			}
		}
		slices.Sort(scoped)
		if len(scoped) > 0 {
			for _, scope := range scoped {
				_, owner, _ := runv1.ParseGitScope(scope)
				if err := add(runv1.GitScope(host, owner), host, owner, r.secrets.GitTokens[scope]); err != nil {
					return err
				}
			}
			continue
		}
		entry, ok := r.secrets.GitTokens[host]
		switch {
		case ok && entry.Token != "":
			if err := add(host, host, "", entry); err != nil {
				return err
			}
		case host == primaryHost && r.secrets.GitToken != "":
			// A backend that wrote no entry for the working repository's
			// host still wrote git-token for it.
			creds.list = append(creds.list, &gitCredential{scope: host, host: host,
				path: filepath.Join(r.layout.Secrets, runv1.SecretKeyGitToken), token: r.secrets.GitToken})
		default:
			r.logf("no git token for %s; its repositories are cloned without one", host)
		}
	}
	r.gitCreds = creds
	answers := make([]credentialAnswer, 0, len(creds.list))
	names := make([]string, 0, len(creds.list))
	for _, c := range creds.list {
		answers = append(answers, credentialAnswer{host: c.host, owner: c.owner, tokenPath: c.path})
		names = append(names, c.scope)
	}
	if err := r.writeCredentialHelper(answers); err != nil {
		return err
	}
	r.logf("model credential wired for %s; git credential helper at %s answers %s",
		r.cfg.Agent, r.gitCredentialHelperPath(), orDefault(strings.Join(names, ", "), "no host"))
	return nil
}

// wireMarketplaceCredential is the git credential of a run with no
// repository.
//
// Such a run is handed a git token only when its role names a marketplace —
// the backend mints it for that catalogue — and the token is then bound to the
// first marketplace's host, the same way a repository's token is bound to the
// repository's. Without one, a role that keeps its plugins in a private
// catalogue could never be used without a repository to clone.
func (r *Run) wireMarketplaceCredential() error {
	if r.secrets.GitToken == "" {
		r.logf("model credential wired for %s; no repository, so no git credential", r.cfg.Agent)
		return nil
	}
	spec, err := r.rolePluginSpec()
	if err != nil {
		return err
	}
	if len(spec.Marketplaces) == 0 {
		r.logf("model credential wired for %s; no repository and no marketplace, "+
			"so the git token is not used", r.cfg.Agent)
		return nil
	}
	host, err := gitHost(marketplaceCloneURL(spec.Marketplaces[0].URL))
	if err != nil {
		return fail(runv1.ExitConfig, "MarketplaceUnusable", "%s", err)
	}
	if r.secrets.GitTokens != nil {
		// A token minted for the catalogue, which expires and is refreshed
		// like a repository's.
		return r.wireScopes([]string{host}, host)
	}
	if err := r.writeGitCredentialHelper(host); err != nil {
		return err
	}
	r.logf("model credential wired for %s; no repository, git credential bound to the marketplace host %s",
		r.cfg.Agent, host)
	return nil
}

func (r *Run) gitCredentialHelperPath() string {
	return filepath.Join(r.layout.RunPrivate, "git-credential-haliphron")
}

// writeGitCredentialHelper writes a helper that answers git's credential
// protocol from the mounted secret.
//
// It reads the token from the file at call time rather than embedding it: the
// script lives in the entrypoint's private directory, but a script with a token
// in it is one `cat` away from a log, and the file it reads is 0400 and mounted
// read-only anyway.
//
// host is the host the token was minted for. Every clone this pod makes passes
// through this helper, and since the plugins phase clones marketplaces whose
// URL may have come out of the cloned repository, "answer whoever asks" would
// hand the run's token to any host a repository cared to name. git tells the
// helper which host it is talking to; the helper answers that one and stays
// silent for the rest.
func (r *Run) writeGitCredentialHelper(host string) error {
	path := filepath.Join(r.layout.Secrets, runv1.SecretKeyGitToken)
	r.gitCreds = &gitCredentials{list: []*gitCredential{
		{scope: host, host: host, path: path, token: r.secrets.GitToken},
	}}
	return r.writeCredentialHelper([]credentialAnswer{{host: host, tokenPath: path}})
}

// credentialAnswer is one scope the credential helper answers — a host, or an
// owner on a host — and the file its token is read from.
type credentialAnswer struct {
	host, owner, tokenPath string
}

// writeCredentialHelper writes the helper for a set of hosts. Each host is a
// quoted case pattern, so a '*' or '?' in it matches itself and nothing else;
// gitHost has already refused a quote or a newline.
func (r *Run) writeCredentialHelper(answers []credentialAnswer) error {
	var owners, hosts strings.Builder
	for _, a := range answers {
		if a.owner != "" {
			owners.WriteString("  '" + a.host + "/" + a.owner + "') token='" + a.tokenPath + "' ;;\n")
			continue
		}
		hosts.WriteString("  '" + a.host + "') token='" + a.tokenPath + "' ;;\n")
	}
	script := "#!/bin/sh\n" +
		"# Answers git's credential protocol for haliphron runs. Only 'get' is\n" +
		"# implemented: there is nothing to store and nothing to erase, because the\n" +
		"# credential lives in a file the entrypoint keeps current for the\n" +
		"# lifetime of the pod.\n" +
		"#\n" +
		"# The answer is bound to the hosts of the run's own repositories, and on a\n" +
		"# host with a token per owner to that owner, which git names as the first\n" +
		"# segment of the path (credential.useHttpPath). A clone of anything else —\n" +
		"# a plugin marketplace on another forge, or one a repository named —\n" +
		"# proceeds unauthenticated rather than with a token.\n" +
		"[ \"$1\" = get ] || exit 0\n" +
		"asked=\n" +
		"path=\n" +
		"while IFS='=' read -r key value; do\n" +
		"  [ -n \"$key\" ] || break\n" +
		"  [ \"$key\" = host ] && asked=$value\n" +
		"  [ \"$key\" = path ] && path=$value\n" +
		"done\n" +
		"token=\n" +
		"case \"$asked/${path%%/*}\" in\n" +
		owners.String() +
		"  *) ;;\n" +
		"esac\n" +
		"if [ -z \"$token\" ]; then\n" +
		"  case \"$asked\" in\n" +
		hosts.String() +
		"  *) exit 0 ;;\n" +
		"  esac\n" +
		"fi\n" +
		"printf 'username=x-access-token\\n'\n" +
		"printf 'password=%s\\n' \"$(cat \"$token\")\"\n"

	path := r.gitCredentialHelperPath()
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		return failWrap(runv1.ExitConfig, "LayoutUnwritable", err, "writing %s", path)
	}
	return nil
}

// gitHost is the host[:port] git will ask the credential helper about.
//
// Rejected rather than defaulted when it cannot be read: a helper bound to the
// empty host answers nobody, and a run whose repository could not be parsed
// would fail at the clone with a confusing authentication error instead of here
// with this one.
func gitHost(repoURL string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(repoURL))
	if err != nil {
		return "", fmt.Errorf("%s is not a usable repository URL: %w", runv1.EnvRepoURL, err)
	}
	if parsed.Host == "" {
		return "", fmt.Errorf("%s names no host: %q", runv1.EnvRepoURL, repoURL)
	}
	// git spells the host without credentials and with the port when there is
	// one, which is exactly url.Host.
	if strings.ContainsAny(parsed.Host, "'\n") {
		return "", fmt.Errorf("%s has an unusable host: %q", runv1.EnvRepoURL, parsed.Host)
	}
	return parsed.Host, nil
}

// phaseMCPPrepare renders the MCP configuration for the chosen runtime.
//
// Header values are not written into the file. They are exported into the child
// process's environment and referenced from the configuration, because the file
// outlives the pod in log chunks and in dumps while the child's environment
// does not.
func phaseMCPPrepare(_ context.Context, r *Run) error {
	if !r.hasMCPServers() {
		return skip("this run declared no MCP servers")
	}
	rt, err := runtimeFor(r.cfg.Agent)
	if err != nil {
		return err
	}
	env, err := rt.PrepareMCP(r)
	if err != nil {
		return err
	}
	r.agentEnv = append(r.agentEnv, env...)

	// Values discovered here were not known when the redactor was built.
	for _, pair := range env {
		if _, value, ok := strings.Cut(pair, "="); ok {
			r.redactor.Add(value)
		}
	}
	r.logf("MCP configuration rendered for %s with %d server(s)", r.cfg.Agent, r.mcpServerCount())
	return nil
}

// phaseMCPVerify proves the servers came up before the model is started.
//
// This is the row of the security table that deserves to be said plainly: an
// agent that did not get the tools it was promised does not fail. It cheerfully
// does something else, and produces a plausible invented result — which costs
// more than an explicit refusal, because the failure is visible immediately and
// the invention only at review, if you are lucky.
func phaseMCPVerify(ctx context.Context, r *Run) error {
	if !r.hasMCPServers() {
		return skip("this run declared no MCP servers")
	}
	rt, err := runtimeFor(r.cfg.Agent)
	if err != nil {
		return err
	}
	check, err := rt.VerifyMCP(r)
	if err != nil {
		return err
	}
	if check == nil {
		return skip("this runtime offers no way to check the servers")
	}
	if check.Probe != nil {
		return mcpServersDown(check.Probe(ctx))
	}
	if check.Scratch != "" {
		if err := os.MkdirAll(check.Scratch, 0o700); err != nil {
			return failWrap(runv1.ExitConfig, "LayoutUnwritable", err, "creating %s", check.Scratch)
		}
		defer func() { _ = os.RemoveAll(check.Scratch) }()
	}

	for _, cmd := range check.Setup {
		if _, err := runMCPCheck(ctx, r, cmd); err != nil {
			return err
		}
	}
	out, err := runMCPCheck(ctx, r, check.List)
	if err != nil {
		return err
	}
	if check.Down == nil {
		return nil
	}
	return mcpServersDown(check.Down(out))
}

func mcpServersDown(names []string) error {
	if len(names) == 0 {
		return nil
	}
	return fail(runv1.ExitConfig, "MCPServersUnavailable",
		"the MCP servers %s did not come up; refusing to start an agent "+
			"that would silently do something else", strings.Join(names, ", "))
}

// MCPCheck is how a runtime proves its MCP servers came up.
//
// More than one command, and more than an exit code, because claude-code says
// neither: `claude mcp list` takes no configuration file — it lists what has
// been registered in its config directory, one add-json at a time — and it
// exits 0 with every server failing. The verdict is in its output.
type MCPCheck struct {
	// Probe is the whole check for a CLI that has no command for one: it asks
	// the servers itself and names those that did not answer.
	Probe func(ctx context.Context) []string
	// Scratch is a directory created before the commands and removed after
	// them, or empty when the check needs none.
	Scratch string
	// Setup runs first, in order. Any of them exiting non-zero fails the phase.
	Setup []Command
	// List is the check itself. Exiting non-zero fails the phase.
	List Command
	// Down names the declared servers List's output does not show connected,
	// or is nil when the exit code is the whole verdict. The output it gets is
	// not redacted: it returns names, and never a piece of the output.
	Down func(output string) []string
}

// runMCPCheck runs one command of an MCPCheck and returns what it printed,
// unredacted.
//
// The verdict is read from this text by server name, and a server may share its
// name with a value the redactor masks: a masked row is a connected server
// reported as down. Only the log gets the redacted copy, so the caller must not
// log or report what this returns.
func runMCPCheck(ctx context.Context, r *Run, cmd Command) (string, error) {
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	result, err := r.commander.Run(ctx, cmd)
	if err != nil {
		return "", failWrap(runv1.ExitConfig, "MCPServersUnavailable", err,
			"could not check the MCP servers")
	}
	printed := out.String()
	r.logf("mcp check: %s", strings.TrimSpace(r.redactor.String(printed)))
	if result.ExitCode != 0 {
		return "", fail(runv1.ExitConfig, "MCPServersUnavailable",
			"the MCP servers did not come up (%s %s exited %d); refusing to start an agent "+
				"that would silently do something else", cmd.Path, strings.Join(cmd.Args[:min(2, len(cmd.Args))], " "),
			result.ExitCode)
	}
	return printed, nil
}

func (r *Run) mcpServers() map[string]json.RawMessage {
	if len(r.secrets.MCPConfig) == 0 {
		return nil
	}
	var cfg struct {
		Servers map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal(r.secrets.MCPConfig, &cfg); err != nil {
		return nil
	}
	return cfg.Servers
}

func (r *Run) hasMCPServers() bool { return len(r.mcpServers()) > 0 }
func (r *Run) mcpServerCount() int { return len(r.mcpServers()) }
func (r *Run) mcpConfigPath() string {
	return filepath.Join(r.layout.RunPrivate, "mcp.json")
}

// agentGraceOnTimeout is how long the agent gets between SIGTERM and SIGKILL
// when its budget runs out. The run is not cut off dry: forty minutes of work
// that did not fit into an hour cost the same as work that did, and there is no
// reason to throw them away.
const agentGraceOnTimeout = 30 * time.Second

// phaseRun is the agent CLI, under its own budget.
//
// HALIPHRON_TIMEOUT_SECONDS is the budget for this phase and not for the pod:
// cloning a monorepo and uploading a two-gigabyte log must not eat into the
// time allotted to the model. The Job's activeDeadlineSeconds is deliberately
// larger, so that the normal timeout still has time to upload what was made.
func phaseRun(ctx context.Context, r *Run) error {
	if r.resumed {
		return skip("attempt %d already completed this phase; the model is not called twice",
			r.cfg.Attempt-1)
	}
	rt, err := runtimeFor(r.cfg.Agent)
	if err != nil {
		return err
	}

	if preparer, ok := rt.(LaunchPreparer); ok {
		if err := preparer.PrepareLaunch(r); err != nil {
			return err
		}
	}
	cmd := rt.Launch(r)
	// Tee'd: the log gets everything as it happens and the parser gets the same
	// bytes at the end. Two readers, one stream, no second chance to collect it.
	//
	// The capture is synchronised even though Commander promises that nothing
	// is still writing when Run returns. The promise is easy to keep for a real
	// process and easy to break for anything else, and the cost of breaking it
	// here is a torn read of the one buffer holding a paid-for result.
	captured := &syncBuffer{}
	cmd.Stdout = multiWriter(captured, r.log)
	var filter agentOutput
	if f, ok := rt.(outputFilter); ok {
		if filter = f.FilterOutput(r, cmd.Stdout); filter != nil {
			cmd.Stdout = filter
		}
	}
	// stderr is not the answer, and it is where a CLI that crashed says why.
	// The whole of it goes to the log as before; the tail is kept for the one
	// case where it has to go further.
	stderrTail := newTailBuffer(agentStderrTail)
	cmd.Stderr = multiWriter(r.log, stderrTail)
	cmd.GraceOnCancel = agentGraceOnTimeout

	budget, cancel := context.WithTimeout(ctx, r.cfg.Timeout)
	defer cancel()

	started := r.clock()
	r.logf("starting %s with a budget of %s", cmd.Path, r.cfg.Timeout)
	result, runErr := r.commander.Run(budget, cmd)
	elapsed := r.clock().Sub(started)

	if filter != nil {
		filter.Flush()
	}
	r.agent = rt.Parse(captured.Bytes())
	r.agent.ExitCode = result.ExitCode
	r.recoverUsage(rt, started)
	if r.agent.Usage == nil {
		r.agent.Usage = &runv1.Usage{}
	}
	r.ownUsage()
	// Measured by the entrypoint rather than taken from the CLI. It is the one
	// number in the usage record the backend can cross-check against the Job
	// duration the controller observed, and a self-reported one would be worth
	// nothing for exactly that purpose.
	r.agent.Usage.DurationMs = elapsed.Milliseconds()
	if r.agent.SessionID != "" {
		r.agent.Usage.SessionID = r.agent.SessionID
	}
	if filter != nil {
		r.agent.Usage.RateLimits = filter.Limits()
	}
	switch {
	case errors.Is(budget.Err(), context.DeadlineExceeded):
		// Exit 11, and the pipeline goes on. parse, output and persist all
		// still run; what the agent managed in its budget is worth exactly as
		// much as what it would have managed in twice it.
		return fail(runv1.ExitAgentTimeout, "AgentTimeout",
			"the agent did not finish within %s and was stopped; the partial result is kept",
			r.cfg.Timeout)
	case runErr != nil:
		r.reportAgentCrash(cmd.Path, stderrTail.Lines())
		return failWrap(runv1.ExitAgentError, "AgentNotStarted", runErr,
			"could not start %s", cmd.Path)
	case result.ExitCode != 0:
		why := r.reportAgentCrash(cmd.Path, stderrTail.Lines())
		return fail(runv1.ExitAgentError, "AgentFailed",
			"%s exited %d after %s%s", cmd.Path, result.ExitCode, elapsed.Round(time.Second), why)
	case r.agent.Failed:
		why := r.reportAgentCrash(cmd.Path, stderrTail.Lines())
		return fail(runv1.ExitAgentError, "AgentFailed",
			"%s did not finish its turn%s", cmd.Path, why)
	}

	r.logf("agent finished in %s", elapsed.Round(time.Second))
	return nil
}

// agentStderrTail is how much of the agent's stderr is kept for a crash
// report. A stack trace and the line that caused it, not a transcript: the
// transcript is in the run log.
const agentStderrTail = 8 << 10

// reportAgentCrash writes the evidence of an agent CLI that failed to the
// container's stderr, and returns the line worth putting into the failure
// message — ": " and the reason, or nothing.
//
// The evidence is the CLI's own error report when it made one, and the tail of
// its stderr. A timeout does not come here: a CLI stopped for running out of
// budget did not crash, and its stderr says nothing about why.
func (r *Run) reportAgentCrash(path string, stderr []string) string {
	if r.agent.Error != "" {
		r.errorf("%s reported an error: %s", path, r.agent.Error)
	}
	if len(stderr) == 0 {
		r.errorf("%s wrote nothing to stderr", path)
	} else {
		r.errorf("%s failed; the last %d line(s) of its stderr follow", path, len(stderr))
		for _, line := range stderr {
			r.errorf("%s stderr: %s", path, line)
		}
	}

	why := r.agent.Error
	if why == "" && len(stderr) > 0 {
		why = stderr[len(stderr)-1]
	}
	if why == "" {
		return ""
	}
	if r.usesCodexAccessToken() && strings.Contains(why, "Not logged in") {
		// What codex says when OpenAI refused the token, and it goes on to
		// advise setting CODEX_API_KEY.
		why = "OpenAI did not accept the Codex access token: it has expired or been revoked, " +
			"or auth.openai.com could not be reached (" + why + ")"
	}
	return ": " + why
}

// phaseParse normalises what the runtime produced into the result text and a
// usage record. The work happens inside phaseRun, where the bytes are; this
// phase exists in its own right because the contract names it, the checkpoint
// is keyed by it, and a run whose time went into parsing a gigabyte of JSON
// should say so in its timings.
func phaseParse(_ context.Context, r *Run) error {
	if r.resumed {
		return skip("an earlier attempt already produced and stored the result")
	}
	r.summary = ResultMarkdown(r.cfg, r.agent.Text, r.exitCodeSoFar(), r.failure, r.timings)
	if r.agent.Usage != nil {
		r.logf("usage: %s turns, cost %s, tokens in %d out %d",
			strconv.Itoa(int(r.agent.Usage.NumTurns)), orDash(string(r.agent.Usage.TotalCostUSD)),
			r.agent.Usage.InputTokens, r.agent.Usage.OutputTokens)
	}
	return nil
}

// exitCodeSoFar is the code the run would exit with if it stopped here. The
// envelope's status derives from it, and the status must say partial for a
// timeout that nevertheless produced work.
func (r *Run) exitCodeSoFar() int32 {
	if r.failure != nil {
		return r.failure.Code
	}
	return runv1.ExitSuccess
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// syncBuffer is a bytes.Buffer that survives being written from one goroutine
// and read from another.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

// multiWriter is io.MultiWriter without the import, and with one behavioural
// difference that matters here: a failing writer does not stop the others. The
// log sink never fails, but if it did, losing the log must not also lose the
// bytes the parser needs.
func multiWriter(writers ...interface{ Write([]byte) (int, error) }) *teeWriter {
	return &teeWriter{writers: writers}
}

// tailBuffer keeps the last bytes written to it.
type tailBuffer struct {
	mu        sync.Mutex
	buf       []byte
	max       int
	truncated bool
}

func newTailBuffer(max int) *tailBuffer { return &tailBuffer{max: max} }

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
		t.truncated = true
	}
	return len(p), nil
}

// Lines is the tail as non-blank lines. When the buffer has dropped bytes, the
// first line is a fragment and is dropped too: it may begin halfway through a
// secret, and a secret's tail is not something the redactor can recognise.
func (t *tailBuffer) Lines() []string {
	t.mu.Lock()
	text := string(t.buf)
	truncated := t.truncated
	t.mu.Unlock()

	lines := strings.Split(text, "\n")
	if truncated {
		lines = lines[1:]
	}
	var out []string
	for _, line := range lines {
		if line = strings.TrimRight(line, "\r \t"); strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

type teeWriter struct {
	writers []interface{ Write([]byte) (int, error) }
}

func (t *teeWriter) Write(p []byte) (int, error) {
	for _, w := range t.writers {
		_, _ = w.Write(p)
	}
	return len(p), nil
}
