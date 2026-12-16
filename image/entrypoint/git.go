package entrypoint

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Git, and the rule that decides whether a failed clone costs one pod run or
// three.
//
// A failure is classified by whoever has the cause, not the effect. The
// controller sees "exit 20"; this process saw "the forge answered 403 to the
// clone". So the entrypoint distinguishes, inside the clone phases (R11):
//
//   - network, 5xx, an exhausted rate limit → exit 20, retry makes sense;
//   - 401, 403, 404 → exit 30, because a retry would reproduce the same answer
//     three times and spend three pod runs doing it.
//
// The entrypoint clones and nothing more. A branch, a commit, a push or a pull
// request is the agent's to make, with the run's git credential.

// gitFailure classifies what git or the forge said. The output decides the exit
// code, and therefore decides whether the controller spends two more pod runs
// discovering the same 403.
func gitFailure(reason, output, format string, args ...any) *Failure {
	code := runv1.ExitGit
	if isPermanentGitRefusal(output) {
		code = runv1.ExitConfig
	}
	return fail(code, reason, "%s: %s", sprintf(format, args...), firstLines(output, 6))
}

// isPermanentGitRefusal recognises the answers a second attempt would receive
// unchanged. Matching on text is unpleasant and it is what git and the forges
// give us: git exits 128 for almost everything.
func isPermanentGitRefusal(output string) bool {
	lower := strings.ToLower(output)
	permanent := []string{
		"authentication failed",
		"invalid username or password",
		"could not read username",
		"permission denied",
		"403 forbidden",
		"401 unauthorized",
		"repository not found",
		"404 not found",
		// A commit fetched by its SHA that the server does not have, or will
		// not serve: a pinned marketplace whose commit is gone, or a forge
		// that admits only advertised refs.
		"not our ref",
		"unadvertised object",
	}
	for _, needle := range permanent {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// firstLines trims a command's output to something a 1 KiB message can carry
// while keeping the part that says what happened. The full output is in the
// log, which is where a person goes next.
func firstLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "; ")
}

// git runs one git command in the workspace, as the working repository, and
// returns its combined output.
func (r *Run) git(ctx context.Context, args ...string) (string, int32, error) {
	return r.gitAt(ctx, r.layout.Workspace, r.primaryRepo(), args...)
}

// gitAt runs one git command in dir with the environment of repository w.
//
// The credential helper is passed with -c rather than written into the
// repository's configuration: the token must not end up in .git/config, where
// the agent would read it.
func (r *Run) gitAt(ctx context.Context, dir string, w *repoWork, args ...string) (string, int32, error) {
	full := []string{
		"-c", "credential.helper=" + r.gitCredentialHelperPath(),
		// The path is what tells two owners' tokens on one host apart.
		"-c", "credential.useHttpPath=true",
		"-c", "user.name=haliphron",
		"-c", "user.email=haliphron@invalid",
		// Never prompt. A pod waiting on a terminal that does not exist is a
		// pod that burns its whole budget in silence.
		"-c", "core.askpass=",
	}
	full = append(full, args...)

	var out bytes.Buffer
	result, err := r.commander.Run(ctx, Command{
		Path:   "git",
		Args:   full,
		Dir:    dir,
		Env:    r.gitEnvFor(w),
		Stdout: &out,
		Stderr: &out,
	})
	text := r.redactor.String(out.String())
	if strings.TrimSpace(text) != "" {
		r.logf("git %s: %s", strings.Join(args, " "), firstLines(text, 20))
	}
	return text, result.ExitCode, err
}

// gitEnv is the working repository's git environment.
func (r *Run) gitEnv() []string { return r.gitEnvFor(r.primaryRepo()) }

// gitEnvFor is git's environment for one repository. The forge CLIs each insist
// on their own name for the token, so all of them are set from the token of
// that repository's host — and none of this reaches the agent, which gets the
// environment built in the auth phase instead.
func (r *Run) gitEnvFor(w *repoWork) []string {
	env := []string{
		"HOME=" + r.layout.Home,
		"PATH=" + orDefault(os.Getenv("PATH"), "/usr/local/bin:/usr/bin:/bin"),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
	}
	env = append(env, r.safeDirectoryEnv()...)
	token := r.tokenFor(w)
	if token == "" {
		return env
	}
	switch w.Provider {
	case runv1.GitProviderGitLab:
		return append(env, "GL_TOKEN="+token, "GITLAB_TOKEN="+token)
	default:
		return append(env, "GH_TOKEN="+token, "GITHUB_TOKEN="+token)
	}
}

// tokenFor is the token for a repository's host: its entry in
// SecretKeyGitTokens, or — for the working repository, and for a run whose
// backend wrote no such key — SecretKeyGitToken.
func (r *Run) tokenFor(w *repoWork) string {
	repoURL := r.cfg.RepoURL
	if w != nil && w.URL != "" {
		repoURL = w.URL
	}
	// The token the helper answers this repository with, refreshed first if
	// it is about to expire.
	if token, ok := r.freshToken(context.Background(), repoURL); ok {
		return token
	}
	if w == nil {
		return r.secrets.GitToken
	}
	if entry, ok := r.secrets.GitTokens[w.Host]; ok && w.Host != "" {
		return entry.Token
	}
	if w.Path == "" {
		return r.secrets.GitToken
	}
	return ""
}

// safeDirectoryEnv marks the workspace, and every extra repository, as a
// repository git may work in.
//
// The root of an emptyDir belongs to root: fsGroup changes its group and never
// its owner, and a pod with every capability dropped cannot chown it. git
// refuses a work tree owned by anyone but the caller ("detected dubious
// ownership"), so without this the clone succeeds — git created .git itself —
// and the checkout that follows fails on every attempt.
//
// Set through GIT_CONFIG_COUNT rather than -c because the same environment
// reaches gh, glab and the agent, all of which run git in the workspace too.
// It is command scope, which git honours for safe.directory where it ignores
// the repository's own configuration, and it names the run's own work trees
// rather than "*".
//
// extra are further key/value pairs in the same set: GIT_CONFIG_COUNT is one
// variable, so everything set this way is set here.
func (r *Run) safeDirectoryEnv(extra ...[2]string) []string {
	pairs := [][2]string{{"safe.directory", r.layout.Workspace}}
	for _, repo := range r.cfg.ExtraRepos {
		pairs = append(pairs, [2]string{"safe.directory", filepath.Join(r.layout.Repos, repo.Path)})
	}
	pairs = append(pairs, extra...)
	env := []string{"GIT_CONFIG_COUNT=" + strconv.Itoa(len(pairs))}
	for i, pair := range pairs {
		n := strconv.Itoa(i)
		env = append(env, "GIT_CONFIG_KEY_"+n+"="+pair[0], "GIT_CONFIG_VALUE_"+n+"="+pair[1])
	}
	return env
}

// repoWork is one repository the clone phases act on: the working one, at the
// workspace, or one of the extras, under Layout.Repos.
type repoWork struct {
	Dir string
	URL string
	// Path is the directory name under Layout.Repos; empty for the working
	// repository.
	Path       string
	BaseBranch string
	Provider   runv1.GitProvider
	// Host is what git names to the credential helper; empty when the URL
	// names none.
	Host  string
	Depth int
}

// label names the repository in a log line or a failure message.
func (w *repoWork) label() string {
	if w.Path == "" {
		return "the working repository"
	}
	return w.Dir
}

// primaryRepo is the working repository as a repoWork.
func (r *Run) primaryRepo() *repoWork {
	if r.primary == nil {
		host, _ := gitHost(r.cfg.RepoURL)
		r.primary = &repoWork{
			Dir: r.layout.Workspace, URL: r.cfg.RepoURL, BaseBranch: r.cfg.BaseBranch,
			Provider: r.cfg.GitProvider, Host: host, Depth: r.cfg.CloneDepth,
		}
	}
	return r.primary
}

// extraRepos are the extra repositories as repoWorks, in the order the spec
// lists them.
func (r *Run) extraRepos() []*repoWork {
	if r.extras == nil && len(r.cfg.ExtraRepos) > 0 {
		for _, spec := range r.cfg.ExtraRepos {
			host, _ := gitHost(spec.URL)
			r.extras = append(r.extras, &repoWork{
				Dir: filepath.Join(r.layout.Repos, spec.Path), URL: spec.URL, Path: spec.Path,
				BaseBranch: spec.BaseBranch, Provider: spec.Provider, Host: host,
				Depth: int(spec.CloneDepth),
			})
		}
	}
	return r.extras
}

// phaseClone clones the working repository and checks out its base.
func phaseClone(ctx context.Context, r *Run) error {
	if !r.cfg.HasRepo() {
		return skip("this run has no repository")
	}

	// git refuses to clone into a directory that is not empty, and the
	// workspace never is by now: phaseInit has already created DirRunIO inside
	// it. So the repository goes straight to the workspace's .git, the work
	// tree git insists on creating is a throwaway under RunPrivate, and the
	// checkout is done in place afterwards. Everything else — depth, branch,
	// origin/HEAD — comes out exactly as a plain clone would leave it.
	scratch := filepath.Join(r.layout.RunPrivate, "clone")
	_ = os.RemoveAll(scratch)

	args := []string{"clone", "--no-checkout",
		"--separate-git-dir", filepath.Join(r.layout.Workspace, ".git")}
	if r.cfg.CloneDepth > 0 {
		args = append(args, "--depth", strconv.Itoa(r.cfg.CloneDepth))
	}
	if r.cfg.BaseBranch != "" {
		args = append(args, "--branch", r.cfg.BaseBranch)
	}
	args = append(args, r.cfg.RepoURL, scratch)

	out, code, err := r.git(ctx, args...)
	if err != nil {
		return failWrap(runv1.ExitGit, "CloneFailed", err, "running git clone")
	}
	if code != 0 {
		return gitFailure("CloneFailed", out, "cloning %s", r.cfg.RepoURL)
	}
	// All the scratch tree holds is a .git file pointing back at the workspace.
	if err := os.RemoveAll(scratch); err != nil {
		r.logf("could not remove %s: %v", scratch, err)
	}

	// Untracked files are left alone, which is what keeps DirRunIO intact.
	if out, code, err := r.git(ctx, "reset", "--hard", "--quiet"); err != nil {
		return failWrap(runv1.ExitGit, "CheckoutFailed", err, "running git reset")
	} else if code != 0 {
		return gitFailure("CheckoutFailed", out, "checking out %s", r.cfg.RepoURL)
	}
	if r.cfg.Submodules {
		if out, code, err := r.git(ctx, "submodule", "update", "--init", "--recursive"); err != nil {
			return failWrap(runv1.ExitGit, "SubmodulesFailed", err, "running git submodule update")
		} else if code != 0 {
			return gitFailure("SubmodulesFailed", out, "cloning the submodules of %s", r.cfg.RepoURL)
		}
	}

	r.ensureDefaultBranch(ctx, r.primaryRepo())

	// The clone is the first moment .git exists, and the agent must not start
	// before the run's own directory is excluded from it — otherwise the
	// agent's own `git add -A` commits the run's output.
	r.excludeRunIO()

	if r.cfg.LFS {
		if _, code, _ := r.git(ctx, "lfs", "pull"); code != 0 {
			r.logf("git lfs pull failed; large files may be pointers")
		}
	}
	return nil
}

// ensureDefaultBranch gives a clone of a base other than the remote's default
// branch a local branch of the default as well, with its remote-tracking ref and
// origin/HEAD.
//
// `git clone --branch <base>` leaves only <base> local, and with a depth it is
// also single-branch: no origin/<default>, no origin/HEAD, and a fetch refspec
// that will never bring them. Anything the agent runs that names the default
// branch — `git diff main...`, `git log origin/HEAD..`, a role's own script or
// skill — then fails on a ref that does not exist, in every role alike.
//
// Best effort: a repository whose default branch cannot be fetched is still
// the repository the run asked for, so a failure is logged and the run goes on.
func (r *Run) ensureDefaultBranch(ctx context.Context, w *repoWork) {
	if w.BaseBranch == "" {
		return // cloned the default branch itself
	}
	out, code, err := r.gitAt(ctx, w.Dir, w, "ls-remote", "--symref", "origin", "HEAD")
	if err != nil || code != 0 {
		r.logf("could not ask %s for its default branch; %s has only %s", w.URL, w.label(), w.BaseBranch)
		return
	}
	def := remoteDefaultBranch(out)
	if def == "" || def == w.BaseBranch {
		return
	}
	if _, code, err := r.gitAt(ctx, w.Dir, w, "rev-parse", "--verify", "--quiet", "refs/heads/"+def); err == nil && code == 0 {
		return
	}

	var steps [][]string
	// A full clone already fetched every branch; a single-branch one did not.
	if _, code, err := r.gitAt(ctx, w.Dir, w, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+def); err != nil || code != 0 {
		fetch := []string{"fetch", "--quiet", "--no-tags"}
		if w.Depth > 0 {
			fetch = append(fetch, "--depth", strconv.Itoa(w.Depth))
		}
		fetch = append(fetch, "origin", "+refs/heads/"+def+":refs/remotes/origin/"+def)
		steps = append(steps,
			// So that a later `git fetch` by the agent keeps origin/<default> current.
			[]string{"remote", "set-branches", "--add", "origin", def},
			fetch)
	}
	steps = append(steps,
		[]string{"remote", "set-head", "origin", def},
		[]string{"branch", "--track", def, "origin/" + def})
	for _, args := range steps {
		if _, code, err := r.gitAt(ctx, w.Dir, w, args...); err != nil || code != 0 {
			r.logf("could not create the default branch %s in %s (git %s failed)", def, w.label(), args[0])
			return
		}
	}
	r.logf("created the default branch %s in %s beside the base %s", def, w.label(), w.BaseBranch)
}

// remoteDefaultBranch reads the branch HEAD points at from the output of
// `git ls-remote --symref origin HEAD` ("ref: refs/heads/main\tHEAD"). A name
// git would take for an option is not a branch name and is ignored.
func remoteDefaultBranch(lsRemote string) string {
	for _, line := range strings.Split(lsRemote, "\n") {
		ref, ok := strings.CutPrefix(strings.TrimSpace(line), "ref: refs/heads/")
		if !ok {
			continue
		}
		name, rest, _ := strings.Cut(ref, "\t")
		if strings.TrimSpace(rest) != "HEAD" || name == "" || strings.HasPrefix(name, "-") {
			continue
		}
		return name
	}
	return ""
}

// phaseCloneExtra clones the extra repositories beside the workspace, each on
// its base, with the submodules and LFS objects the working repository was
// given.
//
// A failure stops at the repository that failed and abandons the run: nothing
// has been paid for yet, and an agent started without a repository its task
// spans would do part of the work and report success.
func phaseCloneExtra(ctx context.Context, r *Run) error {
	extras := r.extraRepos()
	if len(extras) == 0 {
		return skip("this run has no extra repositories")
	}
	if err := os.MkdirAll(r.layout.Repos, 0o755); err != nil {
		return failWrap(runv1.ExitConfig, "LayoutUnwritable", err, "creating %s", r.layout.Repos)
	}

	for _, w := range extras {
		args := []string{"clone"}
		if w.Depth > 0 {
			args = append(args, "--depth", strconv.Itoa(w.Depth))
		}
		if w.BaseBranch != "" {
			args = append(args, "--branch", w.BaseBranch)
		}
		args = append(args, w.URL, w.Dir)

		out, code, err := r.gitAt(ctx, r.layout.Repos, w, args...)
		if err != nil {
			return failWrap(runv1.ExitGit, "ExtraCloneFailed", err, "running git clone for %s", w.Dir)
		}
		if code != 0 {
			return gitFailure("ExtraCloneFailed", out, "cloning %s into %s", w.URL, w.Dir)
		}
		if r.cfg.Submodules {
			if out, code, err := r.gitAt(ctx, w.Dir, w, "submodule", "update", "--init", "--recursive"); err != nil {
				return failWrap(runv1.ExitGit, "SubmodulesFailed", err, "running git submodule update in %s", w.Dir)
			} else if code != 0 {
				return gitFailure("SubmodulesFailed", out, "cloning the submodules of %s", w.URL)
			}
		}
		r.ensureDefaultBranch(ctx, w)
		if r.cfg.LFS {
			if _, code, _ := r.gitAt(ctx, w.Dir, w, "lfs", "pull"); code != 0 {
				r.logf("git lfs pull failed in %s; large files may be pointers", w.Dir)
			}
		}
		r.logf("cloned %s into %s on %s", w.URL, w.Dir, orDefault(w.BaseBranch, "its default branch"))
	}
	return nil
}
