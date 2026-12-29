package backend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// Named model keys: each lists the agents it works with, each agent has a
// default, and a role may choose its own key. The key is chosen at admission,
// written on the run, and handed to the pod at lease as llm-api-key.

type modelCredentialsBody struct {
	Credentials []struct {
		Name       string   `json:"name"`
		Agents     []string `json:"agents"`
		DefaultFor []string `json:"default_for"`
		Roles      []string `json:"roles"`
		SecretName string   `json:"secret_name"`
		Type       string   `json:"type"`
	} `json:"credentials"`
	Defaults map[string]string `json:"defaults"`
}

type inUseBody struct {
	errorBody
	Roles      []string `json:"roles"`
	DefaultFor []string `json:"default_for"`
	Runs       int      `json:"runs"`
}

// putKey stores a key through the API, failing the test on anything but 200.
func (h *harness) putKey(t *testing.T, name, value string, agents ...string) {
	t.Helper()
	admin := h.Token(store.ScopeAdmin)
	typ := "api_key"
	switch runv1.SubscriptionTokenAgent(value) {
	case runv1.AgentClaudeCode:
		typ = "oauth_token"
	case runv1.AgentCodex:
		typ = "codex_access_token"
	}
	if status := h.call(t, admin, http.MethodPut, "/api/v1/model-credentials/"+name,
		map[string]any{"type": typ, "value": value, "agents": agents}, nil); status != http.StatusOK {
		t.Fatalf("put model credential %s: status %d", name, status)
	}
}

func (h *harness) putRole(t *testing.T, name, spec string) error {
	t.Helper()
	_, err := h.App.PutRole(context.Background(), name, json.RawMessage(spec), "test")
	return err
}

// An installation upgraded from the single key keeps using it: the key becomes
// the credential "default", the default for every agent, under the secret it
// was already in.
func TestTheSingleKeyOfAnOlderInstallationBecomesEveryAgentsDefault(t *testing.T) {
	h := newHarness(t)
	reader := h.Token(store.ScopeRunsRead)

	var got modelCredentialsBody
	if status := h.call(t, reader, http.MethodGet, "/api/v1/model-credentials", nil, &got); status != http.StatusOK {
		t.Fatalf("list: status %d", status)
	}
	if len(got.Credentials) != 1 {
		t.Fatalf("credentials: %+v, want the adopted key alone", got.Credentials)
	}
	c := got.Credentials[0]
	if c.Name != "default" || c.SecretName != "llm-api-key" || c.Type != "api_key" {
		t.Errorf("the adopted key reads as %+v", c)
	}
	for _, agent := range runv1.AgentTypes {
		if got.Defaults[string(agent)] != "default" {
			t.Errorf("the default for %s is %q, want the adopted key", agent, got.Defaults[string(agent)])
		}
	}

	p := newProbe(t, h, "east")
	admitted := h.Submit()
	if admitted.ModelCredential != "default" {
		t.Errorf("the run was admitted with %q, want default", admitted.ModelCredential)
	}
	if lease := p.LeaseOne(); lease.Secrets[runv1.SecretKeyLLMAPIKey] != "sk-test-model-key" {
		t.Error("the lease does not carry the adopted key")
	}
}

// A run admitted before keys had names has none written on it, and is leased
// with its agent's default as it is now.
func TestARunAdmittedWithoutAKeyIsLeasedWithItsAgentsDefault(t *testing.T) {
	h := newHarness(t)
	p := newProbe(t, h, "east")
	admitted := h.Submit()
	if _, err := h.Store.DB().Exec(`UPDATE runs SET model_credential = NULL WHERE id = $1`, admitted.ID); err != nil {
		t.Fatal(err)
	}
	h.putKey(t, "newer", "sk-ant-api03-newer", "claude-code")
	if err := h.Store.SetModelCredentialDefault(context.Background(), runv1.AgentClaudeCode, "newer", "test"); err != nil {
		t.Fatal(err)
	}
	if lease := p.LeaseOne(); lease.Secrets[runv1.SecretKeyLLMAPIKey] != "sk-ant-api03-newer" {
		t.Error("the lease does not carry the agent's current default")
	}
}

// The role's own key wins over the default, and the run keeps that key even if
// the role is changed while the run waits.
func TestARolesKeyIsTheOneItsRunsAreLeasedWith(t *testing.T) {
	h := newHarness(t)
	h.putKey(t, "team-a", "sk-ant-api03-team-a", "claude-code")
	if err := h.putRole(t, "team-a", `{"agent": "claude-code", "modelCredential": "team-a"}`); err != nil {
		t.Fatalf("put role: %v", err)
	}

	p := newProbe(t, h, "east")
	withKey := h.Submit(withRole("team-a"))
	if withKey.ModelCredential != "team-a" {
		t.Fatalf("admitted with %q, want the role's key", withKey.ModelCredential)
	}
	// Changed after admission: the run already has its key.
	if err := h.putRole(t, "team-a", `{"agent": "claude-code"}`); err != nil {
		t.Fatalf("put role: %v", err)
	}
	lease := p.LeaseOne()
	if lease.Secrets[runv1.SecretKeyLLMAPIKey] != "sk-ant-api03-team-a" {
		t.Error("the lease does not carry the key the run was admitted with")
	}

	var view map[string]any
	if status := h.call(t, h.Token(store.ScopeRunsRead), http.MethodGet,
		"/api/v1/runs/"+string(withKey.ID), nil, &view); status != http.StatusOK {
		t.Fatalf("get run: status %d", status)
	}
	if view["model_credential"] != "team-a" {
		t.Errorf("the run shows model_credential %v, want team-a", view["model_credential"])
	}

	if plain := h.Submit(); plain.ModelCredential != "default" {
		t.Errorf("a run with no role was admitted with %q, want the agent's default", plain.ModelCredential)
	}
}

// Each agent has its own default.
func TestEachAgentGetsItsOwnDefault(t *testing.T) {
	h := newHarness(t)
	admin := h.Token(store.ScopeAdmin)
	h.putKey(t, "openai", "sk-proj-an-openai-key", "codex")
	if status := h.call(t, admin, http.MethodPut, "/api/v1/model-credential-defaults/codex",
		map[string]any{"credential": "openai"}, nil); status != http.StatusNoContent {
		t.Fatalf("set default: status %d", status)
	}

	codex := h.Submit(func(r *run.SubmitRequest) { r.Agent = runv1.AgentCodex; r.Model = "gpt-5" })
	if codex.ModelCredential != "openai" {
		t.Errorf("a codex run was admitted with %q, want openai", codex.ModelCredential)
	}
	if claude := h.Submit(); claude.ModelCredential != "default" {
		t.Errorf("a claude-code run was admitted with %q, want default", claude.ModelCredential)
	}

	// A default must be a key for that agent.
	if status := h.call(t, admin, http.MethodPut, "/api/v1/model-credential-defaults/claude-code",
		map[string]any{"credential": "openai"}, nil); status != http.StatusUnprocessableEntity {
		t.Errorf("a codex key as claude-code's default: status %d, want 422", status)
	}
}

// What a role may name: a key that exists, that is for the role's agent, on a
// role that names its agent.
func TestARoleMayNameOnlyAKeyForItsAgent(t *testing.T) {
	h := newHarness(t)
	h.putKey(t, "openai", "sk-proj-an-openai-key", "codex")

	for _, tc := range []struct{ name, spec string }{
		{"a key for another agent", `{"agent": "claude-code", "modelCredential": "openai"}`},
		{"no agent", `{"modelCredential": "openai"}`},
		{"a key that does not exist", `{"agent": "codex", "modelCredential": "missing"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var invalid *run.InvalidRequestError
			if err := h.putRole(t, "r", tc.spec); !errors.As(err, &invalid) || invalid.Field != "modelCredential" {
				t.Errorf("put role: %v, want refused on modelCredential", err)
			}
		})
	}
	if err := h.putRole(t, "r", `{"agent": "codex", "modelCredential": "openai"}`); err != nil {
		t.Errorf("a codex role with a codex key: %v", err)
	}
}

// A run that overrides its role's agent cannot take the role's key to an agent
// the key is not for.
func TestARunCannotTakeItsRolesKeyToAnotherAgent(t *testing.T) {
	h := newHarness(t)
	h.putKey(t, "team-a", "sk-ant-api03-team-a", "claude-code")
	if err := h.putRole(t, "team-a", `{"agent": "claude-code", "modelCredential": "team-a"}`); err != nil {
		t.Fatal(err)
	}
	_, err := h.App.Submit(context.Background(), run.SubmitRequest{
		Prompt: "x", RepoURL: "https://github.com/example/repo", CreatedBy: "test", CreatedVia: "api",
		Role: "team-a", Agent: runv1.AgentCodex, Model: "gpt-5",
	}, app.SubmitOptions{})
	var invalid *run.InvalidRequestError
	if !errors.As(err, &invalid) || invalid.Field != "agent" {
		t.Errorf("submit: %v, want refused on agent", err)
	}
}

// A key is deleted only when nothing needs it: no agent's default, no role, no
// unfinished run. The refusal says what holds it.
func TestAKeyInUseIsNotDeleted(t *testing.T) {
	h := newHarness(t)
	admin := h.Token(store.ScopeAdmin)
	h.putKey(t, "team-a", "sk-ant-api03-team-a", "claude-code")
	if err := h.putRole(t, "team-a", `{"agent": "claude-code", "modelCredential": "team-a"}`); err != nil {
		t.Fatal(err)
	}

	var body inUseBody
	if status := h.call(t, admin, http.MethodDelete, "/api/v1/model-credentials/team-a", nil, &body); status != http.StatusConflict {
		t.Fatalf("delete a key a role uses: status %d, want 409", status)
	}
	if !slices.Equal(body.Roles, []string{"team-a"}) || body.Error.Code != "credential_in_use" {
		t.Errorf("the refusal: %+v, want it to name the role", body)
	}

	if status := h.call(t, admin, http.MethodDelete, "/api/v1/model-credentials/default", nil, &body); status != http.StatusConflict {
		t.Fatalf("delete the default key: status %d, want 409", status)
	}
	if len(body.DefaultFor) != len(runv1.AgentTypes) {
		t.Errorf("the refusal names defaults %v, want every agent", body.DefaultFor)
	}

	// A run admitted with the key holds it until the run ends.
	p := newProbe(t, h, "east")
	admitted := h.Submit(withRole("team-a"))
	if err := h.putRole(t, "team-a", `{"agent": "claude-code"}`); err != nil {
		t.Fatal(err)
	}
	body = inUseBody{}
	if status := h.call(t, admin, http.MethodDelete, "/api/v1/model-credentials/team-a", nil, &body); status != http.StatusConflict {
		t.Fatalf("delete a key an unfinished run uses: status %d, want 409", status)
	}
	if body.Runs != 1 {
		t.Errorf("the refusal counts %d runs, want 1", body.Runs)
	}

	finish(t, p, admitted.ID, h)
	if status := h.call(t, admin, http.MethodDelete, "/api/v1/model-credentials/team-a", nil, nil); status != http.StatusNoContent {
		t.Fatalf("delete an unused key: status %d, want 204", status)
	}
	if exists, _ := h.Store.SecretExists(context.Background(), "model-credential-team-a"); exists {
		t.Error("the key's value outlived the key")
	}
}

// Taking an agent off a key is refused while a role of that agent, or that
// agent's default, uses the key.
func TestAnAgentInUseIsNotTakenOffAKey(t *testing.T) {
	h := newHarness(t)
	admin := h.Token(store.ScopeAdmin)
	h.putKey(t, "shared", "sk-or-v1-shared", "claude-code", "codex")
	if err := h.putRole(t, "coder", `{"agent": "codex", "modelCredential": "shared"}`); err != nil {
		t.Fatal(err)
	}

	var body inUseBody
	if status := h.call(t, admin, http.MethodPut, "/api/v1/model-credentials/shared",
		map[string]any{"agents": []string{"claude-code"}}, &body); status != http.StatusConflict {
		t.Fatalf("take codex off a key a codex role uses: status %d, want 409", status)
	}
	if !slices.Equal(body.Roles, []string{"coder"}) {
		t.Errorf("the refusal names roles %v, want coder", body.Roles)
	}

	// Without a value the key and its gateway are kept.
	if status := h.call(t, admin, http.MethodPut, "/api/v1/model-credentials/shared",
		map[string]any{"agents": []string{"claude-code", "codex", "opencode", "antigravity"}, "description": "OpenRouter"},
		nil); status != http.StatusOK {
		t.Fatalf("add an agent: status %d", status)
	}
	if value, _, err := h.Store.ResolveModelCredential(context.Background(), "shared"); err != nil || string(value) != "sk-or-v1-shared" {
		t.Errorf("after changing only the agents the key is %q (%v)", value, err)
	}
}

// A subscription token works with claude-code only.
func TestASubscriptionTokenIsForClaudeCodeOnly(t *testing.T) {
	h := newHarness(t)
	admin := h.Token(store.ScopeAdmin)
	if status := h.call(t, admin, http.MethodPut, "/api/v1/model-credentials/sub", map[string]any{
		"type": "oauth_token", "value": "sk-ant-oat01-abc", "agents": []string{"claude-code", "codex"},
	}, nil); status != http.StatusUnprocessableEntity {
		t.Errorf("an OAuth token for codex: status %d, want 422", status)
	}
}

// A Codex access token works with codex only, and its list of agents cannot be
// widened later without sending the token again.
func TestACodexAccessTokenIsForCodexOnly(t *testing.T) {
	h := newHarness(t)
	admin := h.Token(store.ScopeAdmin)
	const path = "/api/v1/model-credentials/workspace"
	if status := h.call(t, admin, http.MethodPut, path, map[string]any{
		"type": "codex_access_token", "value": "at-abc", "agents": []string{"codex", "opencode"},
	}, nil); status != http.StatusUnprocessableEntity {
		t.Errorf("a Codex token for opencode: status %d, want 422", status)
	}

	h.putKey(t, "workspace", "at-abc", "codex")
	var got map[string]any
	if status := h.call(t, admin, http.MethodPut, path,
		map[string]any{"agents": []string{"codex"}, "description": "CI"}, &got); status != http.StatusOK {
		t.Fatalf("describe the key: status %d", status)
	}
	if got["type"] != "codex_access_token" {
		t.Errorf("the stored token reads back as %v", got["type"])
	}
	if status := h.call(t, admin, http.MethodPut, path,
		map[string]any{"agents": []string{"codex", "claude-code"}}, nil); status != http.StatusUnprocessableEntity {
		t.Errorf("claude-code added to a Codex token: status %d, want 422", status)
	}
}

// Spend is counted per key.
func TestSpendIsCountedPerKey(t *testing.T) {
	h := newHarness(t)
	h.putKey(t, "team-a", "sk-ant-api03-team-a", "claude-code")
	if err := h.putRole(t, "team-a", `{"agent": "claude-code", "modelCredential": "team-a"}`); err != nil {
		t.Fatal(err)
	}
	p := newProbe(t, h, "east")
	finish(t, p, h.Submit(withRole("team-a")).ID, h)

	var got struct {
		Credentials []struct {
			Credential *string `json:"credential"`
			Runs       int64   `json:"runs"`
			CostUSD    string  `json:"cost_usd"`
		} `json:"credentials"`
	}
	if status := h.call(t, h.Token(store.ScopeRunsRead), http.MethodGet,
		"/api/v1/stats/model-credentials", nil, &got); status != http.StatusOK {
		t.Fatalf("stats: status %d", status)
	}
	found := false
	for _, c := range got.Credentials {
		if c.Credential != nil && *c.Credential == "team-a" {
			found = true
			if c.Runs != 1 || c.CostUSD != "0.100000" {
				t.Errorf("team-a: %d runs costing %s, want 1 costing 0.100000", c.Runs, c.CostUSD)
			}
		}
	}
	if !found {
		t.Errorf("no row for team-a in %+v", got.Credentials)
	}
}

// finish takes a run through lease, ack and a successful completion that cost
// 0.10.
func finish(t *testing.T, p *probe, id runv1.ULID, h *harness) {
	t.Helper()
	lease := p.LeaseOne()
	if lease.RunID != id {
		t.Fatalf("leased %s, want %s", lease.RunID, id)
	}
	if _, problem := p.Ack(lease.RunID, lease.Epoch); problem != nil {
		t.Fatalf("ack: %+v", problem)
	}
	if _, problem := p.Phase(lease.RunID, lease.Epoch, 1, runv1.PhaseSucceeded); problem != nil {
		t.Fatalf("report succeeded: %+v", problem)
	}
	_, problem := p.Complete(lease.RunID, lease.Epoch, 1, completionFor(lease.RunID, 1, "0.100000"))
	fatalIfProblem(t, "completion", problem)
	if status := h.Run(id).Status; status != clusterv1.StatusSucceeded {
		t.Fatalf("run status = %s, want Succeeded", status)
	}
}
