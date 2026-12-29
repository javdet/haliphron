package entrypoint

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// The plugins phase: marketplaces registered, plugins installed, before the
// agent starts and after the repository is on disk.
//
// Two decisions shape everything here.
//
// The marketplace is cloned by this process and handed to the CLI as a local
// directory, rather than named to the CLI and cloned by it. Both CLIs would do
// the clone themselves and neither would do it with the run's credential: the
// token lives in a file that only the helper configured in git.go knows how to
// read, and it is kept out of the agent's environment on purpose. Cloning here
// is what makes a private marketplace work at all, and it is also what keeps
// the token on this side of the line — see run.go for why the agent's
// environment is built rather than inherited.
//
// The checkout goes under DirRunPrivate and not into the workspace. A
// marketplace in the work tree is a marketplace in the diff and in whatever the
// agent commits.

// pluginSources is the resolution chain's answer: where the plugins came from
// and what they are.
type pluginSources struct {
	spec   *runv1.PluginSpec
	origin string
}

// phasePlugins installs the role's plugins.
func phasePlugins(ctx context.Context, r *Run) error {
	rt, err := runtimeFor(r.cfg.Agent)
	if err != nil {
		return err
	}
	importer, imports := rt.(PluginImporter)
	installer, installs := rt.(PluginInstaller)
	if !imports && !installs {
		return skip("this runtime does not install plugins")
	}

	found, err := r.resolvePlugins()
	if err != nil {
		return err
	}
	if _, native := rt.(NativeInstaller); !native && len(found.spec.OpenCode) > 0 {
		// Packages for opencode's own plugin system. Nothing else can load
		// them, so a role shared between runtimes keeps them without making
		// every other run fail on them.
		r.logf("plugins: ignoring %d opencode package(s): this run is %s", len(found.spec.OpenCode), r.cfg.Agent)
		found.spec.OpenCode = nil
	}
	if found.spec.IsEmpty() {
		return skip("no marketplace or plugin is declared by the role or the repository")
	}
	r.logf("plugins: %d marketplace(s), %d plugin(s), %d opencode package(s), from %s",
		len(found.spec.Marketplaces), len(found.spec.Enabled), len(found.spec.OpenCode), found.origin)

	if imports {
		return r.importPlugins(ctx, importer, found.spec)
	}

	// Best effort, all of it. A marketplace that cannot be fetched or a plugin
	// that will not install costs the run that plugin and nothing else: the
	// agent still starts, is told what it is missing, and answers with what it
	// has. Failing the run instead turns an unreachable catalogue into a
	// request nobody gets an answer to — in chat, a bare "couldn't finish" —
	// when the agent could have done most of the work, or said itself which
	// tool it lacked.
	unavailable := map[string]string{}
	for _, m := range found.spec.Marketplaces {
		if err := r.addMarketplace(ctx, installer, m); err != nil {
			reason := pluginProblemReason(err)
			r.errorf("plugins: the marketplace %s is unavailable, continuing without it: %v", m.URL, err)
			r.missingPlugins = append(r.missingPlugins,
				missingPlugin{what: "the marketplace " + marketplaceLabel(m), reason: reason})
			unavailable[m.Name] = reason
		}
	}

	for _, id := range found.spec.Enabled {
		if reason, gone := unavailable[pluginMarketplace(id)]; gone {
			r.logf("plugins: not installing %s: its marketplace is unavailable", id)
			r.missingPlugins = append(r.missingPlugins, missingPlugin{what: "the plugin " + id, reason: reason})
			continue
		}
		out, err := r.runPluginCommand(ctx, installer.InstallPlugin(r, id))
		if err != nil {
			r.errorf("plugins: installing %s failed, continuing without it: %s", id, firstLines(out, 6))
			r.missingPlugins = append(r.missingPlugins,
				missingPlugin{what: "the plugin " + id, reason: "it did not install"})
			continue
		}
		r.pluginsInstalled = true
		r.logf("plugins: installed %s", id)
	}
	return nil
}

// missingPlugin is something the plugins phase was asked for and could not
// deliver, in the words the agent is told it in.
type missingPlugin struct {
	what   string
	reason string
}

// pluginMarketplace is the marketplace half of `plugin@marketplace`.
func pluginMarketplace(id string) string {
	if i := strings.LastIndex(id, "@"); i >= 0 {
		return id[i+1:]
	}
	return ""
}

func marketplaceLabel(m runv1.PluginMarketplace) string {
	if m.Name != "" {
		return m.Name + " (" + m.URL + ")"
	}
	return m.URL
}

// pluginProblemReason is the short cause the agent is given. Deliberately not
// the CLI's or git's output: that stays in the run log, where a person reads
// it, and out of the model's context.
func pluginProblemReason(err error) string {
	var f *Failure
	if errors.As(err, &f) {
		switch f.Reason {
		case "MarketplaceUnreachable":
			return "it could not be downloaded"
		case "MarketplaceUnusable":
			return "it could not be registered"
		}
	}
	return "it could not be set up"
}

// addMarketplace fetches a catalogue and registers it with the runtime.
//
// The local checkout is offered first, always. The fallback exists for one
// case: claude-code reserves the names of Anthropic's official marketplaces and
// refuses to let a local directory claim one, so a role naming
// `anthropics/claude-code` would fail on a path that has nothing to do with
// credentials. Those catalogues are public, so handing the CLI the original
// source costs nothing and needs no token.
//
// Only that case falls back. A private marketplace that fails for any other
// reason is reported as unavailable, rather than quietly retried in a way that
// would ask the CLI for a credential it does not have and produce a worse
// error.
func (r *Run) addMarketplace(ctx context.Context, installer PluginInstaller, m runv1.PluginMarketplace) error {
	dir, err := r.fetchMarketplace(ctx, m)
	if err != nil {
		return err
	}

	out, err := r.runPluginCommand(ctx, installer.AddMarketplace(r, dir))
	if err == nil {
		r.logf("plugins: registered the marketplace from %s", m.URL)
		return nil
	}
	if !reservedMarketplaceName(out) {
		return fail(runv1.ExitConfig, "MarketplaceUnusable",
			"registering the marketplace from %s: %s", m.URL, firstLines(out, 6))
	}

	// By source the CLI clones the default branch itself, and a pin it is
	// never told about is a pin silently dropped.
	if runv1.IsCommitSHA(m.Ref) {
		return fail(runv1.ExitConfig, "MarketplaceUnusable",
			"the marketplace from %s declares a reserved name, which the CLI registers only from its "+
				"own clone of the default branch; it cannot be held at %s", m.URL, m.Ref)
	}
	r.logf("plugins: %s declares a reserved marketplace name; registering it by source", m.URL)
	if out, err := r.runPluginCommand(ctx, installer.AddMarketplace(r, m.URL)); err != nil {
		return fail(runv1.ExitConfig, "MarketplaceUnusable",
			"registering the marketplace from %s: %s", m.URL, firstLines(out, 6))
	}
	r.logf("plugins: registered the marketplace from %s", m.URL)
	return nil
}

// runPluginCommand runs one CLI invocation, logging and redacting its output.
// The output comes back because the one retry this phase makes is decided by
// what the CLI said.
func (r *Run) runPluginCommand(ctx context.Context, cmd Command) (string, error) {
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf

	result, runErr := r.commander.Run(ctx, cmd)
	out := r.redactor.String(buf.String())
	if strings.TrimSpace(out) != "" {
		r.logf("plugins: %s", firstLines(out, 20))
	}
	switch {
	case runErr != nil:
		return out, runErr
	case result.ExitCode != 0:
		return out, fmt.Errorf("%s exited %d", cmd.Path, result.ExitCode)
	}
	return out, nil
}

// reservedMarketplaceName recognises the one refusal worth retrying.
//
// Matching on text is unpleasant and it is what the CLI gives us, the same
// bargain isPermanentGitRefusal makes. Both halves must match, so an unrelated
// message mentioning either word does not trigger the fallback.
func reservedMarketplaceName(output string) bool {
	lower := strings.ToLower(output)
	return strings.Contains(lower, "reserved") && strings.Contains(lower, "marketplace")
}

// resolvePlugins walks the chain, most specific first.
//
// The order is the role chain's own, extended by one: the repository's settings
// for this role, then what the control plane sent, then the repository's
// default settings. The first source that declares anything wins outright —
// sources are not merged, because a repository that adds a marketplace to the
// role's list is a repository choosing code the operator did not.
func (r *Run) resolvePlugins() (pluginSources, error) {
	role, err := r.rolePluginSpec()
	if err != nil {
		return pluginSources{}, err
	}

	// The role decides whether the repository may speak at all, and a role
	// that is silent on the question does not allow it: the repository is named
	// by whoever started the run, not by whoever wrote the role.
	//
	// The files in question are `.claude/settings*.json`, which is claude-code's
	// own format and says nothing about what another runtime should load. A run
	// of any other agent therefore takes its plugins from the role and nowhere
	// else, rather than inheriting a list written for claude-code. (An opencode
	// or antigravity run that trusts the repository still loads what the
	// repository keeps for that CLI, .opencode/ or .agents/: the CLI does that
	// itself; see openCode.Env and agyLaunchDir.)
	repoReadable := role.TrustsRepository() && r.cfg.HasRepo() &&
		r.cfg.Agent == runv1.AgentClaudeCode
	repoSource := func(path string) (pluginSources, bool, error) {
		if !repoReadable || path == "" {
			return pluginSources{}, false, nil
		}
		spec, err := r.readSettingsPlugins(path)
		if err != nil {
			return pluginSources{}, false, err
		}
		return pluginSources{spec: spec, origin: path}, !spec.IsEmpty(), nil
	}

	if found, ok, err := repoSource(r.repositoryRoleSettingsPath()); err != nil {
		return pluginSources{}, err
	} else if ok {
		return found, nil
	}
	if !role.IsEmpty() {
		return pluginSources{spec: role, origin: "the role"}, nil
	}
	if found, ok, err := repoSource(r.repositoryDefaultSettingsPath()); err != nil {
		return pluginSources{}, err
	} else if ok {
		return found, nil
	}
	return pluginSources{spec: &runv1.PluginSpec{}}, nil
}

func (r *Run) repositoryRoleSettingsPath() string {
	if r.cfg.Role == "" {
		return ""
	}
	return filepath.Join(r.layout.Workspace, ".claude", "settings."+r.cfg.Role+".json")
}

func (r *Run) repositoryDefaultSettingsPath() string {
	return filepath.Join(r.layout.Workspace, ".claude", "settings.json")
}

// rolePluginSpec reads what the backend rendered into the ConfigMap.
func (r *Run) rolePluginSpec() (*runv1.PluginSpec, error) {
	path := filepath.Join(r.layout.RoleConfig, runv1.RoleConfigKeyPlugins)
	body, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return &runv1.PluginSpec{}, nil
	case err != nil:
		return nil, failWrap(runv1.ExitConfig, "RoleConfigUnreadable", err, "reading %s", path)
	}

	var spec runv1.PluginSpec
	if err := json.Unmarshal(body, &spec); err != nil {
		return nil, failWrap(runv1.ExitConfig, "RoleConfigUnreadable", err, "parsing %s", path)
	}
	// Validated on the way in as well as on the way out. The backend checks the
	// same document when the role is saved; this is the other half of the rule
	// ArtifactKey states, that a value one side accepts and the other refuses is
	// a failure nobody can see from either end.
	if field, err := runv1.ValidatePluginSpec(&spec); err != nil {
		return nil, fail(runv1.ExitConfig, "RoleConfigInvalid", "%s: %s", field, err)
	}
	return &spec, nil
}

// readSettingsPlugins turns a repository's settings file into a PluginSpec.
//
// Everything it returns came out of the cloned repository, so everything it
// returns goes through the same validation the role's own list does — including
// the ceilings on how many catalogues a run will clone and how many plugins it
// will install. The parser is the one the backend uses for a role's own
// settings.json (runv1.PluginSpecFromSettings), read leniently here.
//
// What it cannot use it drops, with a line in the log, rather than failing the
// run. A settings file is written for a developer's machine: it may name a
// marketplace kind this pod has no credential for, or a shape a newer CLI
// understands and this build does not, and neither is a reason to throw away a
// run that was going to succeed.
func (r *Run) readSettingsPlugins(path string) (*runv1.PluginSpec, error) {
	if path == "" {
		return &runv1.PluginSpec{}, nil
	}
	body, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return &runv1.PluginSpec{}, nil
	case err != nil:
		return nil, failWrap(runv1.ExitConfig, "RoleConfigUnreadable", err, "reading %s", path)
	}

	spec, dropped, err := runv1.PluginSpecFromSettings(body, false)
	if err != nil {
		// The whole file is dropped rather than repaired. A settings file this
		// build will not act on is a normal thing to find, and half of one is
		// not — and the agent is about to read it for itself anyway.
		r.logf("plugins: ignoring %s — %s", path, err)
		return &runv1.PluginSpec{}, nil
	}
	for _, reason := range dropped {
		r.logf("plugins: %s: skipped %s", path, reason)
	}
	return spec, nil
}

// fetchMarketplace clones one catalogue and returns the directory.
func (r *Run) fetchMarketplace(ctx context.Context, m runv1.PluginMarketplace) (string, error) {
	name, err := marketplaceDirName(m)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(r.layout.Marketplaces, name)

	// A resumed attempt may find it already there. Re-cloning would be correct
	// and would also pay for the download twice.
	//
	// The marker is .git rather than .claude-plugin: this process did the
	// clone, so .git is always present, whereas a catalogue is free to keep its
	// manifest in a subdirectory and several do.
	//
	// A pinned catalogue is reused only if it is at its commit. Its fetch is
	// three commands, not one, and an attempt cut short between them leaves a
	// .git with nothing, or something else, checked out.
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		if !runv1.IsCommitSHA(m.Ref) || r.marketplaceAt(ctx, dir, m.Ref) {
			r.logf("plugins: %s is already fetched", m.URL)
			return dir, nil
		}
		r.logf("plugins: %s is not at %s; fetching it again", m.URL, m.Ref)
	}
	if err := os.MkdirAll(r.layout.Marketplaces, 0o700); err != nil {
		return "", failWrap(runv1.ExitConfig, "LayoutUnwritable", err,
			"creating %s", r.layout.Marketplaces)
	}
	if err := os.RemoveAll(dir); err != nil {
		return "", failWrap(runv1.ExitConfig, "LayoutUnwritable", err, "clearing %s", dir)
	}

	if runv1.IsCommitSHA(m.Ref) {
		if err := r.fetchMarketplaceCommit(ctx, m, dir); err != nil {
			// Nothing half-made is left for the check above to mistake for
			// a finished fetch.
			_ = os.RemoveAll(dir)
			return "", err
		}
		return dir, nil
	}

	args := []string{"clone", "--depth", "1"}
	if m.Ref != "" {
		args = append(args, "--branch", m.Ref)
	}
	args = append(args, marketplaceCloneURL(m.URL), dir)

	out, code, err := r.git(ctx, args...)
	if err != nil {
		return "", gitFailure("MarketplaceUnreachable", out, "cloning the marketplace %s", m.URL)
	}
	if code != 0 {
		return "", gitFailure("MarketplaceUnreachable", out,
			"cloning the marketplace %s (git exited %d)", m.URL, code)
	}
	return dir, nil
}

// fetchMarketplaceCommit fetches a catalogue pinned to a commit.
//
// `git clone --branch` takes a branch or a tag and nothing else, so a commit is
// fetched into an empty repository instead: by its full name, which GitHub,
// GitLab and Gitea all serve for any commit reachable from a ref, at depth 1
// like the clone. The URL is given to fetch directly, so no remote — and no
// URL — is written to the checkout's configuration. HEAD is read back
// afterwards: the pin is the point of the feature, and a checkout that is not
// at it is refused rather than used.
func (r *Run) fetchMarketplaceCommit(ctx context.Context, m runv1.PluginMarketplace, dir string) error {
	steps := []struct {
		at   string
		args []string
	}{
		{r.layout.Marketplaces, []string{"init", "--quiet", dir}},
		{dir, []string{"fetch", "--quiet", "--depth", "1", "--no-tags", marketplaceCloneURL(m.URL), m.Ref}},
		{dir, []string{"checkout", "--quiet", "--detach", m.Ref}},
	}
	for _, step := range steps {
		out, code, err := r.gitAt(ctx, step.at, r.primaryRepo(), step.args...)
		if err != nil {
			return gitFailure("MarketplaceUnreachable", out,
				"fetching the marketplace %s at %s", m.URL, m.Ref)
		}
		if code != 0 {
			return gitFailure("MarketplaceUnreachable", out,
				"fetching the marketplace %s at %s (git %s exited %d)", m.URL, m.Ref, step.args[0], code)
		}
	}
	if !r.marketplaceAt(ctx, dir, m.Ref) {
		return fail(runv1.ExitGit, "MarketplaceUnreachable",
			"the marketplace %s was fetched but is not at %s", m.URL, m.Ref)
	}
	return nil
}

// marketplaceAt reports whether the checkout in dir is at commit sha.
func (r *Run) marketplaceAt(ctx context.Context, dir, sha string) bool {
	out, code, err := r.gitAt(ctx, dir, r.primaryRepo(), "rev-parse", "HEAD")
	return err == nil && code == 0 && strings.TrimSpace(out) == sha
}

// marketplaceCloneURL expands the owner/repo shorthand both CLIs accept.
//
// git does not: to git, "owner/repo" is a relative path. The provider is not
// consulted because the shorthand is GitHub's and the CLIs read it as GitHub's;
// a GitLab marketplace is named by its full URL.
func marketplaceCloneURL(url string) string {
	if strings.HasPrefix(url, "https://") {
		return url
	}
	return "https://github.com/" + url
}

// marketplaceDirName is a stable directory name for a source.
//
// It is built rather than taken, because the name it is built from reaches
// os.RemoveAll. "https://.." passes for a URL in more parsers than one would
// like, and a directory called ".." would make the removal delete the whole of
// DirRunPrivate — the credential helper, the prompt and the log with it. So
// every character outside a small set becomes a dash, and a name that is only
// dots is refused rather than cleaned.
func marketplaceDirName(m runv1.PluginMarketplace) (string, error) {
	base := m.Name
	if base == "" {
		base = strings.TrimSuffix(m.URL, ".git")
		base = strings.TrimPrefix(base, "https://")
		base = strings.ReplaceAll(base, "/", "-")
	}

	var b strings.Builder
	for _, c := range base {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '-', c == '_':
			b.WriteRune(c)
		default:
			b.WriteRune('-')
		}
	}
	name := b.String()
	if strings.Trim(name, ".") == "" {
		return "", fail(runv1.ExitConfig, "MarketplaceUnusable",
			"%q gives no usable directory name", m.URL)
	}
	return name, nil
}
