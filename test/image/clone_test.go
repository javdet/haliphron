package image_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/fake/controlplane"
	"github.com/automagicops/haliphron/image/entrypoint"
)

// The clone phases against real git.
//
// Everywhere else git is scripted, and a scripted clone succeeds whatever the
// directory it is pointed at looks like. The real one refuses a destination
// that is not empty — and the workspace never is by the time the clone runs,
// because phaseInit has already created the run's exchange directory inside it.
// Every run with a repository failed on that, on every attempt, and no scripted
// test could have noticed.

func TestTheCloneSucceedsIntoAWorkspaceTheInitPhaseAlreadyPopulated(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("this test needs a real git on PATH: %v", err)
	}

	upstream := filepath.Join(t.TempDir(), "upstream")
	gitIn(t, "", "init", "--quiet", "--initial-branch=main", upstream)
	writeFile(t, filepath.Join(upstream, "README.md"), "hello\n")
	gitIn(t, upstream, "add", "-A")
	gitIn(t, upstream, "commit", "--quiet", "-m", "initial")

	const repoURL = "https://forge.invalid/org/repo.git"
	h := newHarness(t, controlplane.RunRequest{
		Prompt: "change something", RepoURL: repoURL,
		GitProvider: runv1.GitProviderGitHub, BaseBranch: "main", CloneDepth: 1,
	})
	// git's HOME is the layout's, so this is the one place a test can point the
	// run's https URL at a local repository without the entrypoint knowing.
	writeFile(t, filepath.Join(h.layout.Home, ".gitconfig"),
		"[url \"file://"+upstream+"\"]\n\tinsteadOf = "+repoURL+"\n")

	agent := agentScript(h, "done", `{"ok":true}`)
	h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "git" {
			return entrypoint.ExecCommander{}.Run(context.Background(), c)
		}
		if c.Path == "claude" && len(c.Args) > 0 && c.Args[0] == "-p" {
			writeFile(t, filepath.Join(h.layout.Workspace, "README.md"), "hello, changed\n")
		}
		return agent(c)
	}

	run, code := h.executeRun()
	if got := h.phase(run, runv1.RuntimePhaseClone); got != runv1.PhaseOutcomeOK {
		t.Fatalf("the clone phase is %s, want ok (%v)", got, run.Failure())
	}
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}

	// The clone is the workspace itself, and the exchange directory survived it.
	if _, err := os.Stat(filepath.Join(h.layout.Workspace, ".git")); err != nil {
		t.Errorf("the workspace is not the repository: %v", err)
	}
	if _, err := os.Stat(h.layout.Output); err != nil {
		t.Errorf("the agent's output did not survive: %v", err)
	}
	if _, err := os.Stat(filepath.Join(h.layout.RunPrivate, "clone")); !os.IsNotExist(err) {
		t.Errorf("the clone's scratch work tree was left behind: %v", err)
	}
	if got := gitIn(t, h.layout.Workspace, "rev-parse", "--is-shallow-repository"); got != "true" {
		t.Errorf("a clone with depth 1 is not shallow: %q", got)
	}

	// The work tree is on the base, and what git sees there is the agent's
	// change and nothing of the run's own: the exchange directory is excluded,
	// so an agent's own `git add -A` cannot commit it.
	if got := gitIn(t, h.layout.Workspace, "rev-parse", "--abbrev-ref", "HEAD"); got != "main" {
		t.Errorf("the workspace is on %q, want the base main", got)
	}
	if got := gitIn(t, h.layout.Workspace, "status", "--porcelain", "--untracked-files=all"); got != "M README.md" {
		t.Errorf("git status in the workspace is %q, want only the agent's README.md", got)
	}

	// The entrypoint commits, pushes and proposes nothing: that is the agent's.
	if got := gitIn(t, upstream, "for-each-ref", "--format=%(refname)", "refs/heads"); got != "refs/heads/main" {
		t.Errorf("the upstream has the branches %q, want only main", got)
	}
	if got := gitIn(t, upstream, "show", "main:README.md"); got != "hello" {
		t.Errorf("the upstream README is %q; the entrypoint pushed the agent's change", got)
	}
}

// gitIn runs the test's own git — the upstream's, never the run's — isolated
// from whatever configuration the machine running the suite has.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{
		"-c", "user.name=test", "-c", "user.email=test@invalid",
	}, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{
		"HOME=" + t.TempDir(), "PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("preparing %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
}

// In the pod the workspace is the root of an emptyDir, which belongs to root
// while the entrypoint runs as 1000: fsGroup changes the group, never the owner.
// git refuses a work tree owned by anyone else, so the clone succeeded and the
// checkout after it failed with "detected dubious ownership" on every run. The
// suites run as root, so the test reproduces the same mismatch from the other
// side by handing the workspace to somebody else.
func TestTheCheckoutSucceedsInAWorkspaceOwnedBySomebodyElse(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("this test needs a real git on PATH: %v", err)
	}
	if os.Geteuid() != 0 {
		t.Skip("handing the workspace to another owner needs root, which the Makefile's container has")
	}

	upstream := filepath.Join(t.TempDir(), "upstream")
	gitIn(t, "", "init", "--quiet", "--initial-branch=main", upstream)
	writeFile(t, filepath.Join(upstream, "README.md"), "hello\n")
	gitIn(t, upstream, "add", "-A")
	gitIn(t, upstream, "commit", "--quiet", "-m", "initial")

	const repoURL = "https://forge.invalid/org/repo.git"
	h := newHarness(t, controlplane.RunRequest{
		Prompt: "change something", RepoURL: repoURL,
		GitProvider: runv1.GitProviderGitHub, BaseBranch: "main",
	})
	writeFile(t, filepath.Join(h.layout.Home, ".gitconfig"),
		"[url \"file://"+upstream+"\"]\n\tinsteadOf = "+repoURL+"\n")
	if err := os.MkdirAll(h.layout.Workspace, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(h.layout.Workspace, 65534, 65534); err != nil {
		t.Fatalf("handing the workspace to another owner: %v", err)
	}
	t.Cleanup(func() { _ = os.Chown(h.layout.Workspace, 0, 0) })

	var agentEnv []string
	agent := agentScript(h, "done", `{"ok":true}`)
	h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "git" {
			return entrypoint.ExecCommander{}.Run(context.Background(), c)
		}
		if c.Path == "claude" && len(c.Args) > 0 && c.Args[0] == "-p" {
			agentEnv = c.Env
		}
		return agent(c)
	}

	run, _ := h.executeRun()
	if got := h.phase(run, runv1.RuntimePhaseClone); got != runv1.PhaseOutcomeOK {
		t.Fatalf("the clone phase is %s, want ok (%v)", got, run.Failure())
	}

	// The agent runs git in the same work tree, and is refused the same way
	// unless its environment carries the same exception.
	cmd := exec.Command("git", "status", "--porcelain")
	cmd.Dir = h.layout.Workspace
	cmd.Env = agentEnv
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("git in the agent's environment is refused the workspace: %v\n%s", err, out)
	}
}

// A run based on a branch other than the default still has the default branch
// locally. `git clone --branch dev` leaves only dev, and a shallow clone is
// single-branch as well — no origin/main, no origin/HEAD — so every script or
// skill an agent runs that does `git diff main...` failed on a missing ref, in
// whichever role. The working repository is cloned in full, the extra here with
// depth 1: both must come out with main, origin/main and origin/HEAD.
func TestACloneOfAnotherBaseAlsoHasTheDefaultBranchLocally(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("this test needs a real git on PATH: %v", err)
	}

	const (
		devAppURL = "https://forge.invalid/org/app.git"
		devLibURL = "https://forge.invalid/org/lib.git"
	)
	var gitconfig strings.Builder
	upstreams := map[string]string{}
	for _, u := range []string{devAppURL, devLibURL} {
		dir := filepath.Join(t.TempDir(), strings.TrimSuffix(filepath.Base(u), ".git"))
		gitIn(t, "", "init", "--quiet", "--initial-branch=main", dir)
		writeFile(t, filepath.Join(dir, "README.md"), "hello\n")
		gitIn(t, dir, "add", "-A")
		gitIn(t, dir, "commit", "--quiet", "-m", "initial")
		gitIn(t, dir, "checkout", "--quiet", "-b", "dev")
		writeFile(t, filepath.Join(dir, "README.md"), "hello from dev\n")
		gitIn(t, dir, "commit", "--quiet", "-am", "on dev")
		gitIn(t, dir, "checkout", "--quiet", "main")
		upstreams[u] = dir
		gitconfig.WriteString("[url \"file://" + dir + "\"]\n\tinsteadOf = " + u + "\n")
	}

	h := newHarness(t, controlplane.RunRequest{
		Prompt: "look around", RepoURL: devAppURL,
		GitProvider: runv1.GitProviderGitHub, BaseBranch: "dev",
		ExtraRepos: []runv1.ExtraRepoSpec{
			{URL: devLibURL, Provider: runv1.GitProviderGitHub, BaseBranch: "dev", Path: "lib", CloneDepth: 1},
		},
	})
	writeFile(t, filepath.Join(h.layout.Home, ".gitconfig"), gitconfig.String())

	agent := agentScript(h, "done", `{"ok":true}`)
	h.commander.handle = func(c entrypoint.Command) (entrypoint.CommandResult, error) {
		if c.Path == "git" {
			return entrypoint.ExecCommander{}.Run(context.Background(), c)
		}
		return agent(c)
	}

	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d, want 0 (%v)", code, run.Failure())
	}

	for url, dir := range map[string]string{
		devAppURL: h.layout.Workspace,
		devLibURL: filepath.Join(h.layout.Repos, "lib"),
	} {
		upstreamMain := gitIn(t, upstreams[url], "rev-parse", "main")
		if got := gitIn(t, dir, "rev-parse", "--abbrev-ref", "HEAD"); got != "dev" {
			t.Errorf("%s is on %q, want the base dev", url, got)
		}
		if got := gitIn(t, dir, "rev-parse", "refs/heads/main"); got != upstreamMain {
			t.Errorf("%s: local main is %q, want the upstream's %q", url, got, upstreamMain)
		}
		if got := gitIn(t, dir, "rev-parse", "--abbrev-ref", "main@{upstream}"); got != "origin/main" {
			t.Errorf("%s: main tracks %q, want origin/main", url, got)
		}
		if got := gitIn(t, dir, "symbolic-ref", "refs/remotes/origin/HEAD"); got != "refs/remotes/origin/main" {
			t.Errorf("%s: origin/HEAD is %q, want origin/main", url, got)
		}
		// What is checked out is still the base, not the default.
		if got, want := gitIn(t, dir, "rev-parse", "HEAD"), gitIn(t, upstreams[url], "rev-parse", "dev"); got != want {
			t.Errorf("%s: HEAD is at %q, want dev's %q", url, got, want)
		}
	}

	// In full, the three-dot diff any review script runs now has both ends.
	if got := gitIn(t, h.layout.Workspace, "diff", "--name-only", "main...HEAD"); got != "README.md" {
		t.Errorf("git diff main...HEAD names %q, want README.md", got)
	}
	// Shallow and single-branch, a later fetch keeps main as well.
	lib := filepath.Join(h.layout.Repos, "lib")
	if got := gitIn(t, lib, "config", "--get-all", "remote.origin.fetch"); !strings.Contains(got, "refs/heads/main:refs/remotes/origin/main") {
		t.Errorf("lib's fetch refspecs leave main out: %q", got)
	}
}
