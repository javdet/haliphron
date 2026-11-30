package image_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/fake/controlplane"
)

// Environments: read-only toolchains the controller mounted under
// /opt/env/<name>. The image checks they are there, puts each bin on the
// agent's PATH — after its own tools — and on nobody else's.

func environmentRun(t *testing.T, names string) *harness {
	t.Helper()
	return newHarness(t, controlplane.RunRequest{
		Prompt: "build it", RepoURL: "https://forge.invalid/org/repo.git",
		GitProvider: runv1.GitProviderGitHub, BaseBranch: "main",
		TargetBranch: "haliphron/abc-change",
		Agent:        runv1.AgentClaudeCode,
		Env:          map[string]string{runv1.EnvEnvironments: names},
	})
}

// mountEnvironment lays out what a prepared volume holds: a file, and a bin
// directory when withBin.
func mountEnvironment(t *testing.T, h *harness, name string, withBin bool) string {
	t.Helper()
	root := filepath.Join(h.layout.Environments, name)
	dir := root
	if withBin {
		dir = filepath.Join(root, runv1.EnvironmentBinDir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tool"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestAnEnvironmentsBinIsAppendedToTheAgentsPathAndToNobodyElses(t *testing.T) {
	t.Parallel()
	h := environmentRun(t, "go-1.24,docs,terraform-1.9")
	goRoot := mountEnvironment(t, h, "go-1.24", true)
	mountEnvironment(t, h, "docs", false)
	tfRoot := mountEnvironment(t, h, "terraform-1.9", true)
	h.commander.handle = gitWithChanges(agentScript(h, "done", ""))

	run, code := h.executeRun()
	if code != runv1.ExitSuccess {
		t.Fatalf("exit %d (%v)", code, run.Failure())
	}

	path := claudeLaunchEnv(t, h)["PATH"]
	dirs := strings.Split(path, string(os.PathListSeparator))
	want := []string{filepath.Join(goRoot, "bin"), filepath.Join(tfRoot, "bin")}
	if len(dirs) < 3 || strings.Join(dirs[len(dirs)-2:], ",") != strings.Join(want, ",") {
		t.Fatalf("PATH %q: want the image's own directories first, then %v in the role's order", path, want)
	}
	if strings.Contains(path, filepath.Join(h.layout.Environments, "docs")) {
		t.Error("an environment without a bin directory put something on the PATH")
	}

	// The entrypoint's own commands run with the token in reach. A volume must
	// never be able to put a git in front of them.
	gits := h.commander.invocations("git")
	if len(gits) == 0 {
		t.Fatal("git never ran; the check below would prove nothing")
	}
	for _, c := range gits {
		for _, kv := range c.Env {
			if strings.HasPrefix(kv, "PATH=") && strings.Contains(kv, h.layout.Environments) {
				t.Fatalf("git %v ran with the environments on its PATH: %s", c.Args, kv)
			}
		}
	}

	var prompt string
	for _, c := range h.commander.invocations("claude") {
		for i, a := range c.Args {
			if a == "--append-system-prompt" && i+1 < len(c.Args) {
				prompt = c.Args[i+1]
			}
		}
	}
	if !strings.Contains(prompt, "go-1.24 at "+goRoot) || !strings.Contains(prompt, "read-only") {
		t.Errorf("the system prompt does not tell the agent about its toolchains:\n%s", prompt)
	}
}

// TestAnEnvironmentThatIsNotThereStopsTheRunBeforeTheModel: an image volume
// the API server dropped, or a claim bound to an empty volume, gives an agent
// without the tools its role promised — and an agent without its tools does
// not fail, it does something else.
func TestAnEnvironmentThatIsNotThereStopsTheRunBeforeTheModel(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(*harness){
		"not mounted": func(*harness) {},
		"empty": func(h *harness) {
			if err := os.MkdirAll(filepath.Join(h.layout.Environments, "go-1.24"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := environmentRun(t, "go-1.24")
			prepare(h)
			run, code := h.executeRun()
			if code != runv1.ExitConfig {
				t.Fatalf("exit %d, want %d", code, runv1.ExitConfig)
			}
			if f := run.Failure(); f == nil || f.Reason != "EnvironmentMissing" || f.Phase != runv1.RuntimePhaseValidate {
				t.Fatalf("failure %+v, want EnvironmentMissing in validate", f)
			}
			for _, c := range h.commander.invocations("claude") {
				if len(c.Args) > 0 && c.Args[0] == "-p" {
					t.Fatal("the model was called without the environment")
				}
			}
		})
	}
}

func TestAnEnvironmentNameThatIsNotAPlainNameIsRefused(t *testing.T) {
	t.Parallel()
	for _, names := range []string{"../../usr", "Go", "go,go"} {
		h := environmentRun(t, names)
		f := h.loadFails()
		if f.Code != runv1.ExitConfig || f.Reason != "MalformedConfiguration" {
			t.Errorf("%q: exit %d reason %q", names, f.Code, f.Reason)
		}
	}
}
