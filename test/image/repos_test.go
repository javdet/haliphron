package image_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/fake/controlplane"
	"github.com/automagicops/haliphron/image/entrypoint"
)

// Several repositories on one run, against real git: the working repository in
// the workspace, the others beside it under /repos, each on its base. What
// becomes of a change in any of them is the agent's: the entrypoint commits,
// pushes and proposes nothing.

const (
	appURL  = "https://github.com/acme/app.git"
	libURL  = "https://github.com/acme/lib.git"
	docsURL = "https://github.com/acme/docs.git"
)

// multiRepo is a run over three upstreams, each a local repository the run's
// https URLs are redirected to.
type multiRepo struct {
	h         *harness
	upstreams map[string]string // URL → directory
}

func newMultiRepo(t *testing.T) *multiRepo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("this test needs a real git on PATH: %v", err)
	}
	m := &multiRepo{upstreams: map[string]string{}}
	var gitconfig strings.Builder
	for _, u := range []string{appURL, libURL, docsURL} {
		dir := filepath.Join(t.TempDir(), strings.TrimSuffix(filepath.Base(u), ".git"))
		gitIn(t, "", "init", "--quiet", "--initial-branch=main", dir)
		writeFile(t, filepath.Join(dir, "README.md"), "hello\n")
		gitIn(t, dir, "add", "-A")
		gitIn(t, dir, "commit", "--quiet", "-m", "initial")
		writeFile(t, filepath.Join(dir, "README.md"), "hello again\n")
		gitIn(t, dir, "commit", "--quiet", "-am", "second")
		m.upstreams[u] = dir
		fmt.Fprintf(&gitconfig, "[url \"file://%s\"]\n\tinsteadOf = %s\n", dir, u)
	}

	m.h = newHarness(t, controlplane.RunRequest{
		Prompt: "change the API and its client", RepoURL: appURL,
		GitProvider: runv1.GitProviderGitHub, BaseBranch: "main",
		ExtraRepos: []runv1.ExtraRepoSpec{
			{URL: libURL, Provider: runv1.GitProviderGitHub, Path: "lib", CloneDepth: 1},
			{URL: docsURL, Provider: runv1.GitProviderGitHub, BaseBranch: "main", Path: "docs"},
		},
	})
	writeFile(t, filepath.Join(m.h.layout.Home, ".gitconfig"), gitconfig.String())
	return m
}

// script runs real git and an agent that edits the working repository and lib
// and leaves docs alone.
func (m *multiRepo) script(edit func()) {
	agent := agentScript(m.h, "done", `{"ok":true}`)
	m.h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		switch {
		case c.Path == "git":
			return entrypoint.ExecCommander{}.Run(context.Background(), c)
		case c.Path == "gh" || c.Path == "glab":
			m.h.t.Errorf("the entrypoint ran %s %v; the forge CLIs are the agent's", c.Path, c.Args)
		case c.Path == "claude" && len(c.Args) > 0 && c.Args[0] == "-p":
			edit()
		}
		return agent(c)
	}
}

func (m *multiRepo) editAppAndLib() {
	writeFile(m.h.t, filepath.Join(m.h.layout.Workspace, "README.md"), "app, changed\n")
	writeFile(m.h.t, filepath.Join(m.h.layout.Repos, "lib", "README.md"), "lib, changed\n")
}

func TestExtraRepositoriesAreClonedBesideTheWorkspaceOnTheirBase(t *testing.T) {
	t.Parallel()
	m := newMultiRepo(t)
	m.script(func() {})

	run, code := m.h.executeRun()
	if got := m.h.phase(run, runv1.RuntimePhaseCloneExtra); got != runv1.PhaseOutcomeOK {
		t.Fatalf("clone-extra is %s, want ok (%v)", got, run.Failure())
	}
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d (%v)", code, run.Failure())
	}
	for _, path := range []string{"lib", "docs"} {
		dir := filepath.Join(m.h.layout.Repos, path)
		if got := gitIn(t, dir, "rev-parse", "--abbrev-ref", "HEAD"); got != "main" {
			t.Errorf("%s is on %q, want its base main", path, got)
		}
		if strings.HasPrefix(dir, m.h.layout.Workspace) {
			t.Errorf("%s is inside the workspace", dir)
		}
	}
	if got := gitIn(t, filepath.Join(m.h.layout.Repos, "lib"), "rev-parse", "--is-shallow-repository"); got != "true" {
		t.Errorf("lib, with depth 1, is not shallow: %q", got)
	}
	if got := gitIn(t, filepath.Join(m.h.layout.Repos, "docs"), "rev-parse", "--is-shallow-repository"); got != "false" {
		t.Errorf("docs, with depth 0, is shallow: %q", got)
	}
}

// The agent changed two repositories and said nothing about git. The changes
// stay in the work trees, uncommitted, and no upstream gets a branch, a commit
// or a pull request from the entrypoint.
func TestTheEntrypointLeavesTheAgentsChangesWhereTheAgentLeftThem(t *testing.T) {
	t.Parallel()
	m := newMultiRepo(t)
	m.script(m.editAppAndLib)

	run, code := m.h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d (%v)", code, run.Failure())
	}
	for url, dir := range map[string]string{
		appURL: m.h.layout.Workspace,
		libURL: filepath.Join(m.h.layout.Repos, "lib"),
	} {
		if got := gitIn(t, dir, "status", "--porcelain"); got != "M README.md" {
			t.Errorf("%s: git status is %q, want the agent's uncommitted README.md", url, got)
		}
	}
	for _, u := range []string{appURL, libURL, docsURL} {
		if got := gitIn(t, m.upstreams[u], "for-each-ref", "--format=%(refname)", "refs/heads"); got != "refs/heads/main" {
			t.Errorf("%s has the branches %q, want only main", u, got)
		}
	}
	for _, p := range run.Report().CompletedPhases {
		if strings.Contains(string(p), "push") || p == "commit" || p == "pr" {
			t.Errorf("the report names a phase %q the image no longer has", p)
		}
	}
}

func TestTheCredentialHelperAnswersEveryHostOfTheRunAndNoOther(t *testing.T) {
	t.Parallel()
	tokens, _ := json.Marshal(runv1.GitHostTokens{
		"github.com":         {Provider: runv1.GitProviderGitHub, Token: "ghs_working_repository"},
		"gitlab.example.com": {Provider: runv1.GitProviderGitLab, Token: "glpat-extra-repository"},
		"evil.example":       {Provider: runv1.GitProviderGitHub, Token: "ghs_not_a_host_of_this_run"},
	})
	h := newHarness(t, controlplane.RunRequest{
		Prompt: "x", RepoURL: appURL, GitProvider: runv1.GitProviderGitHub,
		ExtraRepos: []runv1.ExtraRepoSpec{{URL: "https://gitlab.example.com/ops/infra", Provider: runv1.GitProviderGitLab, Path: "infra"}},
		Secrets:    map[string]string{runv1.SecretKeyGitTokens: string(tokens)},
	})
	h.commander.handle = agentScript(h, "done", `{"ok":true}`)
	run, _ := h.executeRun()
	if got := h.phase(run, runv1.RuntimePhaseAuth); got != runv1.PhaseOutcomeOK {
		t.Fatalf("auth is %s (%v)", got, run.Failure())
	}

	ask := func(host string) string {
		cmd := exec.Command(filepath.Join(h.layout.RunPrivate, "git-credential-haliphron"), "get")
		cmd.Stdin = strings.NewReader("protocol=https\nhost=" + host + "\n\n")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("the helper failed for %s: %v", host, err)
		}
		return string(out)
	}
	if got := ask("github.com"); !strings.Contains(got, "password=ghs_working_repository") {
		t.Errorf("github.com: %q", got)
	}
	if got := ask("gitlab.example.com"); !strings.Contains(got, "password=glpat-extra-repository") {
		t.Errorf("gitlab.example.com: %q", got)
	}
	for _, host := range []string{"evil.example", "example.com", "*"} {
		if got := ask(host); got != "" {
			t.Errorf("the helper answered %s, which no repository of the run is on: %q", host, got)
		}
	}

	// git for each repository gets its own host's token.
	gotToken := false
	for _, c := range h.commander.invocations("git") {
		if gitSubcommand(c.Args) == "clone" && slices.Contains(c.Args, "https://gitlab.example.com/ops/infra") &&
			slices.Contains(c.Env, "GL_TOKEN=glpat-extra-repository") {
			gotToken = true
		}
	}
	if !gotToken {
		t.Error("the clone of the gitlab repository did not get the gitlab token")
	}
	if log := h.mustObject(runv1.StorageKeyAgentLog); bytes.Contains(log, []byte("glpat-extra-repository")) {
		t.Error("a per-host token reached the uploaded log")
	}
}

func TestEveryRuntimeIsGivenTheExtraRepositoriesAsWritableDirectories(t *testing.T) {
	t.Parallel()
	for _, agent := range []runv1.AgentType{runv1.AgentClaudeCode, runv1.AgentCodex} {
		t.Run(string(agent), func(t *testing.T) {
			h := newHarness(t, controlplane.RunRequest{
				Prompt: "x", Agent: agent, RepoURL: appURL, GitProvider: runv1.GitProviderGitHub,
				PermissionMode: "acceptEdits",
				ExtraRepos:     []runv1.ExtraRepoSpec{{URL: libURL, Provider: runv1.GitProviderGitHub, Path: "lib"}},
			})
			h.commander.handle = agentScript(h, "done", `{"ok":true}`)
			h.executeRun()

			lib := filepath.Join(h.layout.Repos, "lib")
			path := map[runv1.AgentType]string{runv1.AgentClaudeCode: "claude", runv1.AgentCodex: "codex"}[agent]
			for _, c := range h.commander.invocations(path) {
				i := slices.Index(c.Args, "--add-dir")
				if i < 0 {
					continue
				}
				if c.Args[i+1] != lib {
					t.Errorf("--add-dir %s, want %s", c.Args[i+1], lib)
				}
				prompt := strings.Join(c.Args, " ")
				if c.Stdin != nil {
					var b bytes.Buffer
					_, _ = b.ReadFrom(c.Stdin)
					prompt += b.String()
				}
				if !strings.Contains(prompt, lib+" — "+libURL) {
					t.Errorf("the agent is not told where lib is")
				}
				return
			}
			t.Fatalf("%s was launched without --add-dir for the extra repository", path)
		})
	}
}
