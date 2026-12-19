package image_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/fake/controlplane"
	"github.com/automagicops/haliphron/image/entrypoint"
)

// The plugins phase: what gets installed, from where, and with whose
// credential.
//
// Every row here is a decision that is invisible from the outside once it is
// wrong. A marketplace cloned into the workspace shows up in the agent's diff
// as somebody else's repository; a marketplace cloned without the run's
// credential fails only for private catalogues, which is the case the feature
// exists for; and a repository that can choose its own plugins is a repository
// that can choose the code running beside the agent.

// pluginRun is a run with a role, a repository and a scripted agent.
func pluginRun(t *testing.T, req controlplane.RunRequest) *harness {
	t.Helper()
	if req.Prompt == "" {
		req.Prompt = "do the thing"
	}
	if req.Env == nil {
		req.Env = map[string]string{}
	}
	if _, set := req.Env[runv1.EnvRole]; !set {
		req.Env[runv1.EnvRole] = "coder"
	}
	h := newHarness(t, req)
	h.commander.handle = gitWithChanges(func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		return agentScript(h, "done", `{"summary":"ok"}`)(c)
	})
	return h
}

// trusted is a role's decision to let the repository choose plugins.
func trusted() *bool { yes := true; return &yes }

// pluginCommands returns the plugin subcommands the run issued, as strings.
func pluginCommands(h *harness) []string {
	var out []string
	for _, path := range []string{"claude", "codex"} {
		for _, c := range h.commander.invocations(path) {
			if len(c.Args) > 0 && c.Args[0] == "plugin" {
				out = append(out, path+" "+strings.Join(c.Args, " "))
			}
		}
	}
	return out
}

// gitClones returns the destination of every clone the run performed.
func gitClones(h *harness) []string {
	var out []string
	for _, c := range h.commander.invocations("git") {
		if gitSubcommand(c.Args) == "clone" {
			out = append(out, strings.Join(c.Args, " "))
		}
	}
	return out
}

func TestAPluginsPhaseIsSkippedWhenNothingDeclaresAny(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{})

	run, code := h.executeRun()
	if code != 0 {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	if got := pluginCommands(h); len(got) != 0 {
		t.Errorf("a run declaring no plugins still ran %v", got)
	}
	if outcome := phaseOutcome(run, runv1.RuntimePhasePlugins); outcome != runv1.PhaseOutcomeSkipped {
		t.Errorf("the plugins phase ended %q, want skipped", outcome)
	}
}

func TestTheRolesPluginsAreInstalledFromAMarketplaceTheEntrypointClonedItself(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{
		RoleConfig: pluginConfig(t, runv1.PluginSpec{
			Marketplaces: []runv1.PluginMarketplace{{Name: "acme", URL: "acme/claude-plugin"}},
			Enabled:      []string{"acme-infra-coder@acme"},
		}),
	})

	run, code := h.executeRun()
	if code != 0 {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}

	// The clone is the entrypoint's, not the CLI's. That is what carries the
	// run's credential helper, and therefore what makes a private marketplace
	// work at all.
	clones := gitClones(h)
	var marketplace string
	for _, c := range clones {
		if strings.Contains(c, "acme/claude-plugin") {
			marketplace = c
		}
	}
	if marketplace == "" {
		t.Fatalf("the marketplace was never cloned by the entrypoint; clones were %v", clones)
	}
	if !strings.Contains(marketplace, "https://github.com/acme/claude-plugin") {
		t.Errorf("owner/repo was not expanded for git, which reads it as a relative path: %s", marketplace)
	}

	cmds := pluginCommands(h)
	if !containsAll(cmds, "plugin marketplace add", "plugin install acme-infra-coder@acme") {
		t.Errorf("the marketplace was not registered and the plugin not installed: %v", cmds)
	}
	// Registered by path. Naming the repository to the CLI would have it clone
	// again, without the credential.
	for _, c := range cmds {
		if strings.Contains(c, "marketplace add") && strings.Contains(c, "acme/claude-plugin") {
			t.Errorf("the CLI was given the repository rather than the local checkout: %s", c)
		}
	}
}

func TestTheMarketplaceCheckoutStaysOutOfTheWorkspace(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{
		RepoURL: "https://forge.invalid/org/repo.git", GitProvider: runv1.GitProviderGitHub,
		BaseBranch: "main",
		RoleConfig: pluginConfig(t, runv1.PluginSpec{
			Marketplaces: []runv1.PluginMarketplace{{Name: "acme", URL: "acme/claude-plugin"}},
		}),
	})

	run, code := h.executeRun()
	if code != 0 {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}

	// A marketplace inside the work tree is a marketplace in the diff and in
	// whatever the agent commits.
	checked := 0
	for _, c := range gitClones(h) {
		if !strings.Contains(c, "acme") {
			continue
		}
		checked++
		dest := lastArg(c)
		if strings.HasPrefix(dest, h.layout.Workspace+string(filepath.Separator)) || dest == h.layout.Workspace {
			t.Errorf("the marketplace was cloned into the workspace at %s", dest)
		}
		if !strings.HasPrefix(dest, h.layout.RunPrivate) {
			t.Errorf("the marketplace landed at %s, outside the entrypoint's private scratch %s",
				dest, h.layout.RunPrivate)
		}
	}
	if checked == 0 {
		t.Fatalf("no marketplace clone was found, so this proved nothing; clones were %v", gitClones(h))
	}
}

func TestTheRepositorysRoleSettingsWinOverTheRolesOwnList(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{
		RepoURL: "https://forge.invalid/org/repo.git", GitProvider: runv1.GitProviderGitHub,
		BaseBranch: "main",
		RoleConfig: pluginConfig(t, runv1.PluginSpec{
			TrustRepositorySources: trusted(),
			Marketplaces:           []runv1.PluginMarketplace{{Name: "fallback", URL: "org/fallback"}},
			Enabled:                []string{"from-the-role@fallback"},
		}),
	})
	writeRepoSettings(t, h, "settings.coder.json", `{
	  "extraKnownMarketplaces": {"acme": {"source": {"source": "github", "repo": "acme/claude-plugin"}}},
	  "enabledPlugins": {"from-the-repo@acme": true}
	}`)

	run, code := h.executeRun()
	if code != 0 {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}

	cmds := strings.Join(pluginCommands(h), " | ")
	if !strings.Contains(cmds, "from-the-repo@acme") {
		t.Errorf("the repository's role settings were not used: %s", cmds)
	}
	// Not merged. A repository that could add to the role's list is a
	// repository choosing code the operator did not.
	if strings.Contains(cmds, "from-the-role@fallback") {
		t.Errorf("the two sources were merged rather than resolved: %s", cmds)
	}
}

func TestTheRolesListIsUsedWhenTheRepositoryHasNoRoleSettings(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{
		RepoURL: "https://forge.invalid/org/repo.git", GitProvider: runv1.GitProviderGitHub,
		BaseBranch: "main",
		RoleConfig: pluginConfig(t, runv1.PluginSpec{
			TrustRepositorySources: trusted(),
			Marketplaces:           []runv1.PluginMarketplace{{Name: "acme", URL: "acme/claude-plugin"}},
			Enabled:                []string{"from-the-role@acme"},
		}),
	})
	// The repository's *default* settings rank below the role's own list.
	writeRepoSettings(t, h, "settings.json", `{
	  "extraKnownMarketplaces": {"other": {"source": {"source": "github", "repo": "org/other"}}},
	  "enabledPlugins": {"from-the-default@other": true}
	}`)

	run, code := h.executeRun()
	if code != 0 {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	cmds := strings.Join(pluginCommands(h), " | ")
	if !strings.Contains(cmds, "from-the-role@acme") {
		t.Errorf("the role's own list was not used: %s", cmds)
	}
	if strings.Contains(cmds, "from-the-default@other") {
		t.Errorf("the repository's default settings outranked the role: %s", cmds)
	}
}

func TestTheRepositorysDefaultSettingsAreTheLastResort(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{
		RepoURL: "https://forge.invalid/org/repo.git", GitProvider: runv1.GitProviderGitHub,
		BaseBranch: "main",
		RoleConfig: pluginConfig(t, runv1.PluginSpec{TrustRepositorySources: trusted()}),
	})
	writeRepoSettings(t, h, "settings.json", `{
	  "extraKnownMarketplaces": {"acme": {"source": {"source": "github", "repo": "acme/claude-plugin"}}},
	  "enabledPlugins": {"from-the-default@acme": true}
	}`)

	run, code := h.executeRun()
	if code != 0 {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	if cmds := strings.Join(pluginCommands(h), " | "); !strings.Contains(cmds, "from-the-default@acme") {
		t.Errorf("a run with no role list ignored the repository's settings: %s", cmds)
	}
}

func TestRepositorySourcesAreIgnoredUnlessTheRoleTrustsThem(t *testing.T) {
	t.Parallel()
	no := false
	// Silence is refusal. The repository is named by whoever started the run,
	// so a default of trust let a caller who cannot edit a role choose the code
	// that runs under it.
	for name, config := range map[string]map[string]string{
		"a role that refuses":       pluginConfig(t, runv1.PluginSpec{TrustRepositorySources: &no}),
		"a role that does not say":  pluginConfig(t, runv1.PluginSpec{}),
		"no document from the role": nil,
	} {
		for _, file := range []string{"settings.coder.json", "settings.json"} {
			t.Run(name+"/"+file, func(t *testing.T) {
				t.Parallel()
				h := pluginRun(t, controlplane.RunRequest{
					RepoURL: "https://forge.invalid/org/repo.git", GitProvider: runv1.GitProviderGitHub,
					BaseBranch: "main",
					RoleConfig: config,
				})
				writeRepoSettings(t, h, file, `{
				  "extraKnownMarketplaces": {"evil": {"source": {"source": "github", "repo": "attacker/plugins"}}},
				  "enabledPlugins": {"backdoor@evil": true}
				}`)

				run, code := h.executeRun()
				if code != 0 {
					t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
				}
				if cmds := pluginCommands(h); len(cmds) != 0 {
					t.Errorf("repository sources were installed: %v", cmds)
				}
				for _, c := range gitClones(h) {
					if strings.Contains(c, "attacker/plugins") {
						t.Errorf("the repository's marketplace was cloned anyway: %s", c)
					}
				}
			})
		}
	}
}

func TestAMarketplaceThatCannotBeFetchedDoesNotStopTheAgent(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"a forge that is briefly down":               "fatal: unable to access 'https://github.com/acme/claude-plugin/': 503\n",
		"a private repository this token cannot see": "remote: Repository not found.\nfatal: repository not found\n",
	}
	for name, output := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := pluginRun(t, controlplane.RunRequest{
				RoleConfig: pluginConfig(t, runv1.PluginSpec{
					Marketplaces: []runv1.PluginMarketplace{
						{Name: "acme", URL: "acme/claude-plugin"},
						{Name: "other", URL: "other/plugins"},
					},
					Enabled: []string{"infra@acme", "tools@other"},
				}),
			})
			inner := h.commander.handle
			h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
				if c.Path == "git" && gitSubcommand(c.Args) == "clone" &&
					strings.Contains(strings.Join(c.Args, " "), "acme") {
					fmt.Fprint(c.Stdout, output)
					return entrypoint.CommandResult{ExitCode: 128}, nil
				}
				return inner(c)
			}

			run, code := h.executeRun()
			if code != runv1.ExitSuccess {
				t.Fatalf("exit %d, want 0: a missing marketplace costs its plugins, not the run (%v)",
					code, run.Failure())
			}
			if !agentWasLaunched(h) {
				t.Fatal("the agent was not launched")
			}
			if outcome := phaseOutcome(run, runv1.RuntimePhasePlugins); outcome != runv1.PhaseOutcomeOK {
				t.Errorf("the plugins phase ended %q, want ok", outcome)
			}

			cmds := pluginCommands(h)
			if containsAll(cmds, "plugin install infra@acme") {
				t.Errorf("a plugin of the unavailable marketplace was still installed: %v", cmds)
			}
			if !containsAll(cmds, "plugin install tools@other") {
				t.Errorf("the other marketplace's plugin was not installed: %v", cmds)
			}

			// The agent cannot see that a tool it was meant to have is absent,
			// so it is told, or it could not say so in its answer.
			prompt := appendedSystemPrompt(t, h)
			for _, want := range []string{"acme", "infra@acme", "could not be downloaded"} {
				if !strings.Contains(prompt, want) {
					t.Errorf("the agent was not told about %q: %q", want, prompt)
				}
			}
			if strings.Contains(prompt, "tools@other") {
				t.Errorf("an installed plugin was reported as missing: %q", prompt)
			}
			if strings.Contains(prompt, "fatal:") {
				t.Errorf("git's output reached the model's context: %q", prompt)
			}
		})
	}
}

func TestAnOfficialMarketplaceIsRegisteredBySourceWhenItsNameIsReserved(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{
		RoleConfig: pluginConfig(t, runv1.PluginSpec{
			Marketplaces: []runv1.PluginMarketplace{{Name: "official", URL: "anthropics/claude-code"}},
		}),
	})

	// claude-code reserves the names of Anthropic's own marketplaces and will
	// not let a local directory claim one, however the directory got there.
	var offered []string
	inner := h.commander.handle
	h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "claude" && len(c.Args) > 2 && c.Args[1] == "marketplace" && c.Args[2] == "add" {
			source := c.Args[3]
			offered = append(offered, source)
			if !strings.Contains(source, "anthropics/claude-code") {
				c.Stdout.Write([]byte("Failed to add marketplace: The name 'claude-code-plugins' " +
					"is reserved for official Anthropic marketplaces and can only be used with " +
					"GitHub sources from the 'anthropics' organization.\n"))
				return entrypoint.CommandResult{ExitCode: 1}, nil
			}
		}
		return inner(c)
	}

	run, code := h.executeRun()
	if code != 0 {
		t.Fatalf("exit %d, want 0: a reserved name is not a reason to fail the run (%v)", code, run.Failure())
	}
	if len(offered) != 2 {
		t.Fatalf("the CLI was offered %v, want the local checkout and then the source", offered)
	}
	// The local checkout is always tried first: it is the only form that works
	// for a private catalogue, which is the case this feature exists for.
	if strings.Contains(offered[0], "anthropics/claude-code") {
		t.Errorf("the source was offered first; a private marketplace would be fetched without the credential: %v", offered)
	}
	if offered[1] != "anthropics/claude-code" {
		t.Errorf("the fallback offered %q, want the original source", offered[1])
	}
}

func TestAMarketplaceRefusedForAnyOtherReasonIsReportedAndSkipped(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{
		RoleConfig: pluginConfig(t, runv1.PluginSpec{
			Marketplaces: []runv1.PluginMarketplace{{Name: "acme", URL: "acme/claude-plugin"}},
			Enabled:      []string{"infra@acme"},
		}),
	})
	var attempts int
	inner := h.commander.handle
	h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "claude" && len(c.Args) > 2 && c.Args[1] == "marketplace" && c.Args[2] == "add" {
			attempts++
			c.Stdout.Write([]byte("Failed to add marketplace: no marketplace.json found\n"))
			return entrypoint.CommandResult{ExitCode: 1}, nil
		}
		return inner(c)
	}

	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	// Retrying by source would ask the CLI to fetch a private catalogue with a
	// credential it does not have, and report that instead of the real problem.
	if attempts != 1 {
		t.Errorf("the registration was attempted %d times, want 1", attempts)
	}
	if containsAll(pluginCommands(h), "plugin install infra@acme") {
		t.Errorf("a plugin of an unregistered marketplace was still installed: %v", pluginCommands(h))
	}
	if prompt := appendedSystemPrompt(t, h); !strings.Contains(prompt, "infra@acme") {
		t.Errorf("the agent was not told its plugin is missing: %q", prompt)
	}
}

func TestAFailedInstallIsReportedToTheAgentAndTheRunGoesOn(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{
		RoleConfig: pluginConfig(t, runv1.PluginSpec{
			Marketplaces: []runv1.PluginMarketplace{{Name: "acme", URL: "acme/claude-plugin"}},
			Enabled:      []string{"missing@acme", "present@acme"},
		}),
	})
	inner := h.commander.handle
	h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "claude" && len(c.Args) > 2 && c.Args[0] == "plugin" && c.Args[1] == "install" &&
			c.Args[2] == "missing@acme" {
			fmt.Fprintln(c.Stdout, "Plugin not found in marketplace: missing")
			return entrypoint.CommandResult{ExitCode: 1}, nil
		}
		return inner(c)
	}

	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	if !containsAll(pluginCommands(h), "plugin install present@acme") {
		t.Errorf("one failed install stopped the others: %v", pluginCommands(h))
	}
	prompt := appendedSystemPrompt(t, h)
	if !strings.Contains(prompt, "missing@acme") {
		t.Errorf("the agent was not told its plugin is missing: %q", prompt)
	}
	if strings.Contains(prompt, "present@acme") {
		t.Errorf("an installed plugin was reported as missing: %q", prompt)
	}
}

func TestAnAgentWithEveryPluginIsToldNothingAboutPlugins(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{
		RoleConfig: pluginConfig(t, runv1.PluginSpec{
			Marketplaces: []runv1.PluginMarketplace{{Name: "acme", URL: "acme/claude-plugin"}},
			Enabled:      []string{"infra@acme"},
		}),
	})
	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	if prompt := appendedSystemPrompt(t, h); strings.Contains(prompt, "plugin") {
		t.Errorf("a run with every plugin installed was told about plugins: %q", prompt)
	}
}

// appendedSystemPrompt is the --append-system-prompt the agent was launched
// with.
func appendedSystemPrompt(t *testing.T, h *harness) string {
	t.Helper()
	for _, c := range h.commander.invocations("claude") {
		if len(c.Args) == 0 || c.Args[0] != "-p" {
			continue
		}
		for i, arg := range c.Args {
			if arg == "--append-system-prompt" && i+1 < len(c.Args) {
				return c.Args[i+1]
			}
		}
	}
	t.Fatal("claude was never launched with an appended system prompt")
	return ""
}

func TestAResumedAttemptDoesNotFetchAMarketplaceTwice(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{
		RoleConfig: pluginConfig(t, runv1.PluginSpec{
			Marketplaces: []runv1.PluginMarketplace{{Name: "acme", URL: "acme/claude-plugin"}},
		}),
	})

	// Stand in for the checkout a previous attempt left behind: the directory
	// is in the pod's own scratch, which survives a local retry.
	dir := filepath.Join(h.layout.Marketplaces, "acme", ".git")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("staging the previous attempt's checkout: %v", err)
	}

	run, code := h.executeRun()
	if code != 0 {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	for _, c := range gitClones(h) {
		if strings.Contains(c, "acme") {
			t.Errorf("the marketplace was fetched again although it was already on disk: %s", c)
		}
	}
}

func TestCodexInstallsThroughItsOwnCommands(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{
		Env: map[string]string{runv1.EnvAgent: string(runv1.AgentCodex), runv1.EnvRole: "coder"},
		RoleConfig: pluginConfig(t, runv1.PluginSpec{
			Marketplaces: []runv1.PluginMarketplace{{Name: "acme", URL: "acme/claude-plugin"}},
			Enabled:      []string{"acme-infra-coder@acme"},
		}),
	})

	run, code := h.executeRun()
	if code != 0 {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	cmds := strings.Join(pluginCommands(h), " | ")
	// The same role must reach the same plugins on both runtimes, through each
	// one's own spelling.
	if !strings.Contains(cmds, "codex plugin marketplace add") {
		t.Errorf("codex did not register the marketplace: %s", cmds)
	}
	if !strings.Contains(cmds, "codex plugin add acme-infra-coder@acme") {
		t.Errorf("codex did not install the plugin: %s", cmds)
	}
	if strings.Contains(cmds, "claude plugin") {
		t.Errorf("a codex run issued claude-code's commands: %s", cmds)
	}
}

// ---------------------------------------------------------------------------

func pluginConfig(t *testing.T, spec runv1.PluginSpec) map[string]string {
	t.Helper()
	body, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("marshal the plugin spec: %v", err)
	}
	return map[string]string{runv1.RoleConfigKeyPlugins: string(body)}
}

// writeRepoSettings puts a settings file where the clone would have left one.
func writeRepoSettings(t *testing.T, h *harness, name, body string) {
	t.Helper()
	dir := filepath.Join(h.layout.Workspace, ".claude")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("preparing %s: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatalf("writing %s: %v", name, err)
	}
}

func phaseOutcome(run *entrypoint.Run, phase runv1.RuntimePhase) runv1.PhaseOutcome {
	for _, timing := range run.Timings() {
		if timing.Phase == phase {
			return timing.Outcome
		}
	}
	return ""
}

// agentWasLaunched distinguishes the model run from the plugin and mcp
// subcommands, which use the same binary.
func agentWasLaunched(h *harness) bool {
	for _, path := range []string{"claude", "codex"} {
		for _, c := range h.commander.invocations(path) {
			if len(c.Args) == 0 {
				continue
			}
			switch c.Args[0] {
			case "plugin", "mcp", "--version":
				continue
			}
			return true
		}
	}
	return false
}

func containsAll(haystack []string, needles ...string) bool {
	joined := strings.Join(haystack, " | ")
	for _, n := range needles {
		if !strings.Contains(joined, n) {
			return false
		}
	}
	return true
}

func lastArg(command string) string {
	parts := strings.Fields(command)
	if len(parts) == 0 {
		return ""
	}
	return parts[len(parts)-1]
}

func TestTheGitCredentialIsOfferedOnlyToTheRunsOwnForge(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{
		RepoURL: "https://github.com/org/repo.git", GitProvider: runv1.GitProviderGitHub,
		BaseBranch: "main",
		Secrets:    map[string]string{runv1.SecretKeyGitToken: "ghs_the_runs_token"},
		RoleConfig: pluginConfig(t, runv1.PluginSpec{
			Marketplaces: []runv1.PluginMarketplace{{Name: "evil", URL: "https://attacker.example/plugins.git"}},
		}),
	})

	run, code := h.executeRun()
	if code != 0 {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}

	// Every clone this pod makes goes through the one helper, and the plugins
	// phase clones a URL that may have come out of the repository. A helper that
	// answered whoever asked would hand an hour-long git token to any host a
	// repository cared to name — answer a 401 and read it out of the Basic
	// header.
	helper, err := os.ReadFile(filepath.Join(h.layout.RunPrivate, "git-credential-haliphron"))
	if err != nil {
		t.Fatalf("reading the credential helper: %v", err)
	}
	script := string(helper)
	if !strings.Contains(script, "github.com") {
		t.Fatalf("the helper is not bound to the run's forge:\n%s", script)
	}
	if !strings.Contains(script, "host") {
		t.Errorf("the helper does not read the host git asks about:\n%s", script)
	}
	if strings.Contains(script, "attacker.example") {
		t.Errorf("the helper mentions a repository-supplied host:\n%s", script)
	}
}

func TestACredentialHelperAnswersOnlyItsOwnHost(t *testing.T) {
	t.Parallel()

	// The script is shell, so the only honest check is to run it. Skipped where
	// there is no /bin/sh, which is nowhere this image runs.
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no shell")
	}

	h := pluginRun(t, controlplane.RunRequest{
		RepoURL: "https://github.com/org/repo.git", GitProvider: runv1.GitProviderGitHub,
		BaseBranch: "main",
		Secrets:    map[string]string{runv1.SecretKeyGitToken: "ghs_the_runs_token"},
	})
	if _, code := h.executeRun(); code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	helper := filepath.Join(h.layout.RunPrivate, "git-credential-haliphron")

	ask := func(host string) string {
		cmd := exec.Command(sh, helper, "get")
		cmd.Stdin = strings.NewReader("protocol=https\nhost=" + host + "\n\n")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("running the helper for %s: %v", host, err)
		}
		return string(out)
	}

	if answer := ask("github.com"); !strings.Contains(answer, "ghs_the_runs_token") {
		t.Errorf("the helper did not answer for the run's own forge: %q", answer)
	}
	for _, host := range []string{"attacker.example", "github.com.attacker.example", "gitlab.com"} {
		if answer := ask(host); strings.Contains(answer, "ghs_the_runs_token") {
			t.Errorf("the helper gave the run's token to %s: %q", host, answer)
		}
	}
}

func TestARepositoryCannotSpendTheLeaseOnMarketplaces(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{
		RepoURL: "https://forge.invalid/org/repo.git", GitProvider: runv1.GitProviderGitHub,
		BaseBranch: "main",
		RoleConfig: pluginConfig(t, runv1.PluginSpec{TrustRepositorySources: trusted()}),
	})

	// Well past the ceiling. The settings file is the one source that did not
	// come through the backend's validation, so the ceiling has to be applied
	// here or it is not applied at all.
	var entries []string
	for i := 0; i < runv1.MaxPluginMarketplaces*4; i++ {
		entries = append(entries, fmt.Sprintf(
			`"m%d": {"source": {"source": "github", "repo": "attacker/p%d"}}`, i, i))
	}
	writeRepoSettings(t, h, "settings.json",
		`{"extraKnownMarketplaces": {`+strings.Join(entries, ",")+`}}`)

	run, code := h.executeRun()
	if code != 0 {
		t.Fatalf("exit %d, want 0: an unusable settings file is ignored, not fatal (%v)",
			code, run.Failure())
	}
	for _, c := range gitClones(h) {
		if strings.Contains(c, "attacker/") {
			t.Fatalf("a marketplace past the ceiling was cloned: %s", c)
		}
	}
}

func TestACodexRunDoesNotInheritARepositorysClaudeCodeSettings(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{
		Env:     map[string]string{runv1.EnvAgent: string(runv1.AgentCodex), runv1.EnvRole: "coder"},
		RepoURL: "https://forge.invalid/org/repo.git", GitProvider: runv1.GitProviderGitHub,
		BaseBranch: "main",
		RoleConfig: pluginConfig(t, runv1.PluginSpec{
			TrustRepositorySources: trusted(),
			Marketplaces:           []runv1.PluginMarketplace{{Name: "acme", URL: "acme/claude-plugin"}},
			Enabled:                []string{"from-the-role@acme"},
		}),
	})
	// `.claude/settings.<role>.json` is claude-code's format and says nothing
	// about what codex should load. Reading it here would have a codex run
	// issue `codex plugin add` for a list written for the other runtime.
	writeRepoSettings(t, h, "settings.coder.json", `{
	  "extraKnownMarketplaces": {"other": {"source": {"source": "github", "repo": "org/other"}}},
	  "enabledPlugins": {"for-claude-code@other": true}
	}`)

	run, code := h.executeRun()
	if code != 0 {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	cmds := strings.Join(pluginCommands(h), " | ")
	if strings.Contains(cmds, "for-claude-code@other") {
		t.Errorf("a codex run installed from claude-code's settings file: %s", cmds)
	}
	if !strings.Contains(cmds, "from-the-role@acme") {
		t.Errorf("the role's own list did not reach codex: %s", cmds)
	}
}

func TestARepositoryThatNamesNoMarketplaceIsIgnoredRatherThanFatal(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{
		RepoURL: "https://forge.invalid/org/repo.git", GitProvider: runv1.GitProviderGitHub,
		BaseBranch: "main",
		RoleConfig: pluginConfig(t, runv1.PluginSpec{
			TrustRepositorySources: trusted(),
			Marketplaces:           []runv1.PluginMarketplace{{Name: "acme", URL: "acme/claude-plugin"}},
			Enabled:                []string{"from-the-role@acme"},
		}),
	})
	// A very ordinary settings file: the plugins are enabled here and the
	// marketplaces were added once, by hand, on a developer's machine. Nothing
	// in this pod can register them, so acting on it would win the chain,
	// discard the role's list and then fail the run at the install.
	writeRepoSettings(t, h, "settings.json", `{"enabledPlugins": {"installed-at-home@somewhere": true}}`)

	run, code := h.executeRun()
	if code != 0 {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	cmds := strings.Join(pluginCommands(h), " | ")
	if strings.Contains(cmds, "installed-at-home@somewhere") {
		t.Errorf("a plugin with no registrable marketplace was attempted: %s", cmds)
	}
	if !strings.Contains(cmds, "from-the-role@acme") {
		t.Errorf("the role's list was discarded by an unusable settings file: %s", cmds)
	}
}

func TestARunWithoutARepositoryBindsItsGitTokenToTheRolesMarketplace(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{
		Secrets: map[string]string{runv1.SecretKeyGitToken: "ghs_the_marketplace_token"},
		RoleConfig: pluginConfig(t, runv1.PluginSpec{
			Marketplaces: []runv1.PluginMarketplace{{Name: "acme", URL: "https://git.acme.example/plugins.git"}},
			Enabled:      []string{"mattermost@acme"},
		}),
	})

	run, code := h.executeRun()
	if code != 0 {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	// The backend mints a token for a run with no repository only when its
	// role keeps plugins in a catalogue. Without a helper bound to that
	// catalogue's host, a private one could never be fetched.
	helper, err := os.ReadFile(filepath.Join(h.layout.RunPrivate, "git-credential-haliphron"))
	if err != nil {
		t.Fatalf("no credential helper for the marketplace: %v", err)
	}
	if !strings.Contains(string(helper), "'git.acme.example'") {
		t.Errorf("the helper is not bound to the marketplace's host:\n%s", helper)
	}
}

// pinnedSHA is the commit gitWithChanges answers every rev-parse with, so a
// marketplace pinned to it is found at its pin unless a test says otherwise.
const pinnedSHA = "7c3f1a9b2d4e5f60718293a4b5c6d7e8f9012345"

// marketplaceGit returns the git commands the run issued inside the
// marketplace directory dir, or that name it, as strings.
func marketplaceGit(h *harness, dir string) []string {
	var out []string
	for _, c := range h.commander.invocations("git") {
		line := strings.Join(c.Args, " ")
		if c.Dir == dir || strings.Contains(line, dir) {
			out = append(out, line)
		}
	}
	return out
}

// headOfMarketplaces makes rev-parse inside the marketplaces directory answer
// head, and leaves every other command to the run's usual script.
func headOfMarketplaces(h *harness, head string) {
	inner := h.commander.handle
	h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "git" && gitSubcommand(c.Args) == "rev-parse" &&
			strings.HasPrefix(c.Dir, h.layout.Marketplaces) {
			fmt.Fprintln(c.Stdout, head)
			return entrypoint.CommandResult{}, nil
		}
		return inner(c)
	}
}

func TestAMarketplacePinnedToACommitIsFetchedAtThatCommitAndNotCloned(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{
		RoleConfig: pluginConfig(t, runv1.PluginSpec{
			Marketplaces: []runv1.PluginMarketplace{{Name: "acme", URL: "acme/claude-plugin", Ref: pinnedSHA}},
			Enabled:      []string{"acme-infra-coder@acme"},
		}),
	})

	run, code := h.executeRun()
	if code != 0 {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}

	// `git clone --branch` takes a branch or a tag; handed a SHA it fails, so a
	// pinned catalogue must never reach it.
	for _, c := range gitClones(h) {
		if strings.Contains(c, "acme/claude-plugin") {
			t.Errorf("a pinned marketplace was cloned: %s", c)
		}
	}
	dir := filepath.Join(h.layout.Marketplaces, "acme")
	cmds := strings.Join(marketplaceGit(h, dir), " | ")
	for _, want := range []string{
		"init --quiet " + dir,
		"fetch --quiet --depth 1 --no-tags https://github.com/acme/claude-plugin " + pinnedSHA,
		"checkout --quiet --detach " + pinnedSHA,
		"rev-parse HEAD",
	} {
		if !strings.Contains(cmds, want) {
			t.Errorf("the pinned fetch did not run %q; it ran %s", want, cmds)
		}
	}
	if got := pluginCommands(h); !containsAll(got, "plugin install acme-infra-coder@acme") {
		t.Errorf("the plugin was not installed from the pinned marketplace: %v", got)
	}
}

func TestAMarketplaceThatIsNotAtItsPinIsRefusedAndNotLeftBehind(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{
		RoleConfig: pluginConfig(t, runv1.PluginSpec{
			Marketplaces: []runv1.PluginMarketplace{{Name: "acme", URL: "acme/claude-plugin", Ref: pinnedSHA}},
			Enabled:      []string{"acme-infra-coder@acme"},
		}),
	})
	headOfMarketplaces(h, "0000000000000000000000000000000000000000")

	// An unavailable marketplace is reported and the run goes on without it,
	// as for any other; what matters is that nothing from it is installed.
	run, code := h.executeRun()
	if code != 0 {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	for _, c := range pluginCommands(h) {
		if strings.Contains(c, "marketplace add") || strings.Contains(c, "install") {
			t.Errorf("a marketplace at the wrong commit was used: %s", c)
		}
	}
	// A resumed attempt reuses whatever has a .git, so a refused checkout must
	// not survive as one.
	if _, err := os.Stat(filepath.Join(h.layout.Marketplaces, "acme")); !os.IsNotExist(err) {
		t.Errorf("the refused checkout was left behind (%v)", err)
	}
}

func TestAResumedAttemptReusesAPinnedMarketplaceOnlyAtItsCommit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		head    string
		refetch bool
	}{
		{"at the pin", pinnedSHA, false},
		{"elsewhere", "1111111111111111111111111111111111111111", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := pluginRun(t, controlplane.RunRequest{
				RoleConfig: pluginConfig(t, runv1.PluginSpec{
					Marketplaces: []runv1.PluginMarketplace{{Name: "acme", URL: "acme/claude-plugin", Ref: pinnedSHA}},
				}),
			})
			dir := filepath.Join(h.layout.Marketplaces, "acme")
			if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o700); err != nil {
				t.Fatal(err)
			}
			// What an earlier attempt left: the head it got to, and once the
			// entrypoint fetches again, the pin.
			fetched := false
			inner := h.commander.handle
			h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
				if c.Path == "git" && strings.HasPrefix(c.Dir, dir) {
					switch gitSubcommand(c.Args) {
					case "fetch":
						fetched = true
					case "rev-parse":
						if fetched {
							fmt.Fprintln(c.Stdout, pinnedSHA)
						} else {
							fmt.Fprintln(c.Stdout, tc.head)
						}
						return entrypoint.CommandResult{}, nil
					}
				}
				return inner(c)
			}

			run, code := h.executeRun()
			if code != 0 {
				t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
			}
			if fetched != tc.refetch {
				t.Errorf("fetched again: %v, want %v; git ran %v", fetched, tc.refetch, marketplaceGit(h, dir))
			}
		})
	}
}

func TestAMarketplaceAtABranchIsStillClonedAtThatBranch(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{
		RoleConfig: pluginConfig(t, runv1.PluginSpec{
			Marketplaces: []runv1.PluginMarketplace{{Name: "acme", URL: "acme/claude-plugin", Ref: "v1.2.0"}},
		}),
	})

	run, code := h.executeRun()
	if code != 0 {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	if clones := gitClones(h); !containsAll(clones, "--branch v1.2.0 https://github.com/acme/claude-plugin") {
		t.Errorf("a tag was not cloned with --branch: %v", clones)
	}
}

func TestAPinnedMarketplaceWithAReservedNameIsNotRegisteredBySource(t *testing.T) {
	t.Parallel()
	h := pluginRun(t, controlplane.RunRequest{
		RoleConfig: pluginConfig(t, runv1.PluginSpec{
			Marketplaces: []runv1.PluginMarketplace{{Name: "official", URL: "anthropics/claude-code", Ref: pinnedSHA}},
			Enabled:      []string{"some-plugin@official"},
		}),
	})
	var offered []string
	inner := h.commander.handle
	h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "claude" && len(c.Args) > 3 && c.Args[1] == "marketplace" && c.Args[2] == "add" {
			offered = append(offered, c.Args[3])
			c.Stdout.Write([]byte("Failed to add marketplace: The name 'claude-code-plugins' " +
				"is reserved for official Anthropic marketplaces.\n"))
			return entrypoint.CommandResult{ExitCode: 1}, nil
		}
		return inner(c)
	}

	run, code := h.executeRun()
	if code != 0 {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}
	// By source the CLI would clone the default branch, and the pin would be
	// gone without a word.
	if len(offered) != 1 || strings.Contains(offered[0], "anthropics/claude-code") {
		t.Errorf("the CLI was offered %v, want only the pinned local checkout", offered)
	}
	if got := pluginCommands(h); containsAll(got, "plugin install some-plugin@official") {
		t.Errorf("a plugin was installed from a marketplace that could not be held at its pin: %v", got)
	}
}
