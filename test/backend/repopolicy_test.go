package backend

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// The installation's list of allowed repositories: saved by an admin, applied
// at admission whichever way a run is asked for, at the lease to what was
// queued before, and at a git token's refresh.

type repositoryPolicyBody struct {
	Enabled    bool     `json:"enabled"`
	Allowed    []string `json:"allowed"`
	MaxEntries int      `json:"max_entries"`
	Source     string   `json:"source"`
	UpdatedBy  string   `json:"updated_by"`
}

func (h *harness) allowOnly(t *testing.T, entries ...string) {
	t.Helper()
	admin := h.Token(store.ScopeAdmin)
	var out repositoryPolicyBody
	if status := h.call(t, admin, http.MethodPut, "/api/v1/repository-policy",
		map[string]any{"enabled": true, "allowed": entries}, &out); status != http.StatusOK {
		t.Fatalf("PUT /repository-policy = %d", status)
	}
}

func TestTheListOfAllowedRepositoriesIsOffUntilAnAdminSavesIt(t *testing.T) {
	h := newHarness(t)
	admin := h.Token(store.ScopeAdmin)

	var policy repositoryPolicyBody
	if status := h.call(t, admin, http.MethodGet, "/api/v1/repository-policy", nil, &policy); status != http.StatusOK {
		t.Fatalf("GET /repository-policy = %d", status)
	}
	if policy.Enabled || policy.Source != "default" || policy.Allowed == nil || len(policy.Allowed) != 0 ||
		policy.MaxEntries != run.MaxAllowedRepoEntries {
		t.Fatalf("before any save: %+v, want off and empty", policy)
	}

	h.Submit(withRepos("https://github.com/anyone/anything"))

	if status := h.call(t, admin, http.MethodPut, "/api/v1/repository-policy", map[string]any{
		"enabled": true, "allowed": []string{"https://GitHub.com/Acme/", "gitlab.example.com/platform/api.git", "github.com/acme"},
	}, &policy); status != http.StatusOK {
		t.Fatalf("PUT /repository-policy = %d", status)
	}
	if !policy.Enabled || policy.Source != "database" || policy.UpdatedBy == "" ||
		strings.Join(policy.Allowed, " ") != "github.com/acme gitlab.example.com/platform/api" {
		t.Errorf("after the save: %+v, want the entries as they are compared, once each", policy)
	}

	if n := h.count(`SELECT count(*) FROM audit_log WHERE action = $1
		AND payload->'allowed' = '["github.com/acme", "gitlab.example.com/platform/api"]'::jsonb
		AND payload->'allowedBefore' = '[]'::jsonb`, store.AuditRepositoryPolicySaved); n != 1 {
		t.Errorf("%d audit records of the save with the list before and after, want 1", n)
	}
}

func TestOnlyAnAdminReadsOrChangesTheListOfAllowedRepositories(t *testing.T) {
	h := newHarness(t)
	writer := h.Token(store.ScopeRunsRead, store.ScopeRunsWrite, store.ScopeRolesRead)

	if status := h.call(t, writer, http.MethodGet, "/api/v1/repository-policy", nil, nil); status != http.StatusForbidden {
		t.Errorf("GET without admin = %d, want 403: the list is a map of where a token could go", status)
	}
	if status := h.call(t, writer, http.MethodPut, "/api/v1/repository-policy",
		map[string]any{"enabled": false, "allowed": []string{}}, nil); status != http.StatusForbidden {
		t.Errorf("PUT without admin = %d, want 403", status)
	}
	if _, err := h.Store.RepositoryPolicy(context.Background()); err == nil {
		t.Error("a refused PUT saved a policy")
	}
}

func TestAListThatCouldBeMisreadIsRefused(t *testing.T) {
	h := newHarness(t)
	admin := h.Token(store.ScopeAdmin)

	cases := []struct {
		name  string
		body  map[string]any
		field string
	}{
		{"on and empty", map[string]any{"enabled": true, "allowed": []string{}}, "allowed"},
		{"no enabled", map[string]any{"allowed": []string{"github.com/acme"}}, "enabled"},
		{"no allowed", map[string]any{"enabled": false}, "allowed"},
		{"a bare host", map[string]any{"enabled": true, "allowed": []string{"github.com/acme", "github.com"}}, "allowed[1]"},
		{"ssh", map[string]any{"enabled": true, "allowed": []string{"ssh://github.com/acme"}}, "allowed[0]"},
		{"a dot segment", map[string]any{"enabled": true, "allowed": []string{"github.com/acme/../x"}}, "allowed[0]"},
		{"a wildcard", map[string]any{"enabled": true, "allowed": []string{"github.com/acme-*"}}, "allowed[0]"},
	}
	for _, tc := range cases {
		var refused errorResponse
		status := h.call(t, admin, http.MethodPut, "/api/v1/repository-policy", tc.body, &refused)
		if status != http.StatusUnprocessableEntity || refused.Error.Field != tc.field {
			t.Errorf("%s: %d on %q, want 422 on %s (%s)", tc.name, status, refused.Error.Field, tc.field,
				refused.Error.Message)
		}
	}
	if _, err := h.Store.RepositoryPolicy(context.Background()); err == nil {
		t.Error("a refused PUT saved a policy")
	}

	// The table's CHECK is the last word, past every layer above it.
	if _, err := h.Store.PutRepositoryPolicy(context.Background(), store.RepositoryPolicy{Enabled: true}, "test"); err == nil {
		t.Error("the store saved a list that is on and empty")
	}

	// Off with entries is a list kept for later, and saves.
	if status := h.call(t, admin, http.MethodPut, "/api/v1/repository-policy",
		map[string]any{"enabled": false, "allowed": []string{"github.com/acme"}}, nil); status != http.StatusOK {
		t.Errorf("off with entries = %d, want 200", status)
	}
	h.Submit(withRepos("https://github.com/anyone/anything"))
}

func TestARunNamingARepositoryOffTheListIsRefusedWhicheverWayItIsAskedFor(t *testing.T) {
	h := newHarness(t)
	h.allowOnly(t, "github.com/acme")
	writer := h.Token(store.ScopeRunsRead, store.ScopeRunsWrite)

	refusals := []struct {
		name  string
		body  map[string]any
		field string
	}{
		{"the working repository", map[string]any{"prompt": "x", "repo": "https://github.com/evil/app"}, "repo"},
		{"an owner that only starts the same", map[string]any{"prompt": "x", "repo": "https://github.com/acme-evil/app"}, "repo"},
		{"ssh", map[string]any{"prompt": "x", "repo": "git@github.com:acme/app.git"}, "repo"},
		{"a dot segment", map[string]any{"prompt": "x", "repo": "https://github.com/acme/../evil/app"}, "repo"},
		{"an extra repository", reposBody("https://github.com/acme/app", "https://github.com/evil/payload"), "repos[1].url"},
	}
	for _, tc := range refusals {
		var refused errorResponse
		status := h.call(t, writer, http.MethodPost, "/api/v1/runs", tc.body, &refused)
		if status != http.StatusUnprocessableEntity || refused.Error.Field != tc.field {
			t.Errorf("%s: %d on %q, want 422 on %s (%s)", tc.name, status, refused.Error.Field, tc.field,
				refused.Error.Message)
		}
		if strings.Contains(refused.Error.Message, "github.com/acme ") {
			t.Errorf("%s: the refusal shows the list: %q", tc.name, refused.Error.Message)
		}
	}

	for name, body := range map[string]map[string]any{
		"a listed repository":         {"prompt": "x", "repo": "https://github.com/Acme/App.git"},
		"several listed repositories": reposBody("https://github.com/acme/app", "https://github.com/acme/lib"),
		"a run without a repository":  {"prompt": "x"},
	} {
		if status := h.call(t, writer, http.MethodPost, "/api/v1/runs", body, nil); status != http.StatusAccepted {
			t.Errorf("%s = %d, want 202", name, status)
		}
	}

	// MCP, the tool an agent uses to start a child.
	if _, isError := h.callTool(t, writer, "run_agent", map[string]any{
		"prompt": "x", "repo": "https://github.com/evil/app"}); !isError {
		t.Error("run_agent admitted a repository off the list")
	}

	// A schedule is checked when it is saved, so that one that saves fires.
	var refused errorResponse
	if status := h.call(t, writer, http.MethodPost, "/api/v1/schedules", map[string]any{
		"name": "nightly", "cron": "0 3 * * *",
		"run": map[string]any{"prompt": "x", "repo": "https://github.com/evil/app"},
	}, &refused); status != http.StatusUnprocessableEntity || refused.Error.Field != "run.repo" {
		t.Errorf("a schedule off the list: %d on %q, want 422 on run.repo", status, refused.Error.Field)
	}

	// And the app's own path, which every other caller shares.
	_, err := h.App.Submit(context.Background(), run.SubmitRequest{
		Prompt: "x", RepoURL: "https://github.com/evil/app", CreatedBy: "test", CreatedVia: "slack",
	}, app.SubmitOptions{})
	if err == nil {
		t.Error("a chat-shaped request admitted a repository off the list")
	}
	if !h.Logs.Contains("off the list of allowed repositories") {
		t.Error("a refusal left no line in the log")
	}
}

func TestARunQueuedBeforeTheListWasNarrowedIsFailedAtItsLeaseNotStarted(t *testing.T) {
	h := newHarness(t)
	p := newProbe(t, h, "east")
	stale := h.Submit(withRepos("https://github.com/evil/app"))
	smuggled := h.Submit(withRepos("https://github.com/acme/app", "https://github.com/evil/payload"))
	fine := h.Submit(withRepos("https://github.com/acme/app"))
	noRepo := h.Submit(func(r *run.SubmitRequest) { r.RepoURL = "" })

	h.allowOnly(t, "github.com/acme")

	leases := p.leaseDeclaring(clusterv1.ControllerFeatures)
	got := map[runv1.ULID]bool{}
	for _, l := range leases {
		got[l.RunID] = true
	}
	if len(leases) != 2 || !got[fine.ID] || !got[noRepo.ID] {
		t.Fatalf("leased %v; want the listed run and the run without a repository", got)
	}
	for _, id := range []runv1.ULID{stale.ID, smuggled.ID} {
		r := h.Run(id)
		if r.Status != clusterv1.StatusFailed || r.StatusReason != app.ReasonRepositoryNotAllowed {
			t.Errorf("run %s is %s/%s, want Failed/%s", id, r.Status, r.StatusReason, app.ReasonRepositoryNotAllowed)
		}
		if !h.HasAudit(id, store.AuditRunLeaseFailed) {
			t.Errorf("run %s: no audit record of the failed lease", id)
		}
	}
	if msg := h.Run(smuggled.ID).StatusMessage; !strings.Contains(msg, "evil/payload") {
		t.Errorf("the message does not name the repository: %q", msg)
	}

	// A retry puts it back in the queue without an admission; the lease
	// still refuses it.
	writer := h.Token(store.ScopeRunsRead, store.ScopeRunsWrite)
	if status := h.call(t, writer, http.MethodPost, "/api/v1/runs/"+string(stale.ID)+"/retry", nil, nil); status != http.StatusAccepted {
		t.Fatalf("retry = %d", status)
	}
	if leases := p.leaseDeclaring(clusterv1.ControllerFeatures); len(leases) != 0 {
		t.Fatalf("a retried run off the list was leased")
	}
	if r := h.Run(stale.ID); r.Status != clusterv1.StatusFailed || r.StatusReason != app.ReasonRepositoryNotAllowed {
		t.Errorf("the retried run is %s/%s, want Failed again", r.Status, r.StatusReason)
	}
}

func TestARefreshMintsOnlyForRepositoriesStillOnTheList(t *testing.T) {
	h, gh := newAppHarness(t, map[string]int64{"acme": 11})
	p := newProbe(t, h, "east")
	admitted := h.Submit(withRepos("https://github.com/acme/app", "https://github.com/acme/lib"))
	leases := p.leaseDeclaring(clusterv1.ControllerFeatures)
	if len(leases) != 1 {
		t.Fatalf("got %d leases", len(leases))
	}
	lease := leases[0]
	if _, problem := p.Ack(admitted.ID, lease.Epoch); problem != nil {
		t.Fatalf("ack: %+v", problem)
	}
	refresh := func() (clusterv1.LeaseGitCredentialResponse, *clusterv1.Problem) {
		h.exec(`UPDATE run_git_tokens SET expires_at = now() + interval '5 minutes' WHERE run_id = $1`, admitted.ID)
		var out clusterv1.LeaseGitCredentialResponse
		_, problem := p.post("/leases/"+string(admitted.ID)+"/git-credential?epoch="+strconv.FormatInt(lease.Epoch, 10),
			p.token(), clusterv1.LeaseGitCredentialRequest{Scope: "github.com/acme"}, &out)
		return out, problem
	}

	h.allowOnly(t, "github.com/acme/app")
	if _, problem := refresh(); problem != nil {
		t.Fatalf("refresh: %+v", problem)
	}
	mints, _ := gh.snapshot()
	if got := strings.Join(mints[len(mints)-1].Repositories, ","); got != "app" {
		t.Errorf("the refresh asked for %q, want only the repository still on the list", got)
	}

	h.allowOnly(t, "github.com/other")
	before := len(mints)
	_, problem := refresh()
	if problem == nil || problem.Code != clusterv1.CodeGitCredentialUnavailable || problem.Action != clusterv1.ActionFatal {
		t.Errorf("a refresh with nothing left on the list = %+v, want GitCredentialUnavailable, fatal", problem)
	}
	if mints, _ := gh.snapshot(); len(mints) != before {
		t.Error("a token was minted for repositories off the list")
	}
}
