package image_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/fake/controlplane"
)

// Git tokens that expire (agent runtime contract §12, "Tokens that expire"):
// the helper reads a file the entrypoint keeps current, answers each owner
// from its own token, and the agent gets the helper rather than a variable.

func expiringTokens(t *testing.T, acmeIn time.Duration) string {
	t.Helper()
	soon := time.Now().Add(acmeIn).UTC()
	later := time.Now().Add(2 * time.Hour).UTC()
	raw, err := json.Marshal(runv1.GitHostTokens{
		"github.com/acme":  {Provider: runv1.GitProviderGitHub, Token: "ghs_leased_acme", ExpiresAt: &soon},
		"github.com/other": {Provider: runv1.GitProviderGitHub, Token: "ghs_leased_other", ExpiresAt: &later},
		"github.com":       {Provider: runv1.GitProviderGitHub, Token: "ghs_leased_acme", ExpiresAt: &soon},
		"evil.example":     {Provider: runv1.GitProviderGitHub, Token: "ghs_not_a_host_of_this_run"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func appTokenRun(t *testing.T, acmeIn time.Duration) *harness {
	t.Helper()
	h := newHarness(t, controlplane.RunRequest{
		Prompt: "x", RepoURL: appURL, GitProvider: runv1.GitProviderGitHub, TargetBranch: branch,
		ExtraRepos: []runv1.ExtraRepoSpec{{URL: "https://github.com/other/tool", Provider: runv1.GitProviderGitHub, Path: "tool"}},
		Secrets: map[string]string{
			runv1.SecretKeyGitToken:  "ghs_leased_acme",
			runv1.SecretKeyGitTokens: expiringTokens(t, acmeIn),
		},
	})
	h.commander.handle = agentScript(h, "done", `{"ok":true}`)
	return h
}

// askHelper runs the credential helper the way git does with useHttpPath.
func askHelper(t *testing.T, h *harness, host, path string) string {
	t.Helper()
	cmd := exec.Command(filepath.Join(h.layout.RunPrivate, "git-credential-haliphron"), "get")
	in := "protocol=https\nhost=" + host + "\n"
	if path != "" {
		in += "path=" + path + "\n"
	}
	cmd.Stdin = strings.NewReader(in + "\n")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("the helper failed for %s %s: %v", host, path, err)
	}
	return strings.TrimPrefix(strings.TrimSpace(strings.SplitN(string(out)+"\n", "\n", 3)[1]), "password=")
}

func TestATokenNearItsEndIsReplacedAndEachOwnerIsAnsweredFromItsOwn(t *testing.T) {
	t.Parallel()
	h := appTokenRun(t, 5*time.Minute)
	run, code := h.executeRun()
	if code != 0 {
		t.Fatalf("exit %d (%v)", code, run.Failure())
	}

	issued := h.cp.GitCredentialsIssued(h.prepared.RunID)
	if len(issued) == 0 {
		t.Fatal("a token five minutes from its end was not refreshed")
	}
	var fresh []string
	for _, c := range issued {
		if c.Scope != "github.com/acme" {
			t.Errorf("a token two hours from its end was refreshed: %s", c.Scope)
		}
		fresh = append(fresh, c.Token)
	}

	if got := askHelper(t, h, "github.com", "acme/app.git"); !slices.Contains(fresh, got) {
		t.Errorf("acme is answered with %q, want a refreshed token %v", got, fresh)
	}
	if got := askHelper(t, h, "github.com", "other/tool"); got != "ghs_leased_other" {
		t.Errorf("other is answered with %q, want its own token", got)
	}
	// The plain host entry is for older images: an owner nobody minted for
	// gets nothing, not the working repository's token.
	for _, ask := range [][2]string{{"github.com", "stranger/x.git"}, {"github.com", ""}, {"evil.example", "acme/app.git"}} {
		if got := askHelper(t, h, ask[0], ask[1]); got != "" {
			t.Errorf("the helper answered %s %s with %q", ask[0], ask[1], got)
		}
	}

	// git in the working repository ran with a token of the hour, not the
	// leased one, and asked the helper with the path.
	fresher, withPath := false, false
	for _, c := range h.commander.invocations("git") {
		if c.Dir != h.layout.Workspace {
			continue
		}
		if slices.Contains(c.Args, "credential.useHttpPath=true") {
			withPath = true
		}
		for _, kv := range c.Env {
			if v, ok := strings.CutPrefix(kv, "GH_TOKEN="); ok && slices.Contains(fresh, v) {
				fresher = true
			}
		}
	}
	if !fresher {
		t.Error("git in the working repository never ran with the refreshed token")
	}
	if !withPath {
		t.Error("git is not asked to give the helper the path")
	}

	// The agent gets the helper and the wrappers, and no token in a variable.
	env := claudeLaunchEnv(t, h)
	helper := false
	for k, v := range env {
		if strings.HasPrefix(k, "GIT_CONFIG_VALUE_") && v == filepath.Join(h.layout.RunPrivate, "git-credential-haliphron") {
			helper = true
		}
		if strings.HasPrefix(v, "ghs_") {
			t.Errorf("a git token is in the agent's environment as %s", k)
		}
	}
	if !helper {
		t.Error("the agent's git is not configured with the run's credential helper")
	}
	tools := filepath.Join(h.layout.RunPrivate, "bin")
	if !strings.HasPrefix(env["PATH"], tools+string(os.PathListSeparator)) {
		t.Errorf("the agent's PATH does not start with the gh wrapper: %s", env["PATH"])
	}
	if wrapper, err := os.ReadFile(filepath.Join(tools, "gh")); err != nil || !strings.Contains(string(wrapper), "GH_TOKEN") ||
		strings.Contains(string(wrapper), "ghs_") {
		t.Errorf("the gh wrapper is %q (%v): it must read the token, not hold it", wrapper, err)
	}

	for _, token := range fresh {
		if containsAny(h.chunkBodies(), token) {
			t.Fatal("a refreshed token reached the log")
		}
	}
}

func TestARefusedRefreshKeepsTheTokenInHand(t *testing.T) {
	t.Parallel()
	h := appTokenRun(t, 5*time.Minute)
	h.cp.FailGitCredentials(503, 0)
	run, code := h.executeRun()
	if code != 0 {
		t.Fatalf("exit %d (%v): a controller that cannot refresh must not fail a run whose token still works",
			code, run.Failure())
	}
	if h.cp.GitCredentialRequests(h.prepared.RunID) == 0 {
		t.Fatal("no refresh was asked for")
	}
	if got := askHelper(t, h, "github.com", "acme/app.git"); got != "ghs_leased_acme" {
		t.Errorf("after a refused refresh the helper answers %q, want the leased token", got)
	}
}

func TestAStoredTokenIsNeverRefreshedAndNeverReachesTheAgent(t *testing.T) {
	t.Parallel()
	h := newHarness(t, controlplane.RunRequest{
		Prompt: "x", RepoURL: appURL, GitProvider: runv1.GitProviderGitHub, TargetBranch: branch,
		Secrets: map[string]string{runv1.SecretKeyGitToken: "ghp_stored_for_this_test"},
	})
	h.commander.handle = agentScript(h, "done", `{"ok":true}`)
	run, code := h.executeRun()
	if code != 0 {
		t.Fatalf("exit %d (%v)", code, run.Failure())
	}
	if n := h.cp.GitCredentialRequests(h.prepared.RunID); n != 0 {
		t.Errorf("a token that does not expire was refreshed %d time(s)", n)
	}
	env := claudeLaunchEnv(t, h)
	for k, v := range env {
		if v == "credential.helper" || strings.Contains(v, "ghp_stored") {
			t.Errorf("the stored token's helper or value reached the agent as %s", k)
		}
	}
	if strings.Contains(env["PATH"], filepath.Join(h.layout.RunPrivate, "bin")) {
		t.Error("the agent got the gh wrapper for a stored token")
	}
}
