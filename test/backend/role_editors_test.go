package backend

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/automagicops/haliphron/backend/store"
)

// Who may change a role: an admin token and nothing less. A role names the
// plugins, the image and the secrets an agent runs with, so whoever can edit
// one can run code of their choosing with them.

// roleSpecOf reads a stored role's spec back as a map.
func (h *harness) roleSpecOf(t *testing.T, name string) map[string]any {
	t.Helper()
	stored, err := h.Store.RoleByName(context.Background(), name)
	if err != nil {
		t.Fatalf("read role %s: %v", name, err)
	}
	var spec map[string]any
	if err := json.Unmarshal(stored.Spec, &spec); err != nil {
		t.Fatalf("decode role %s: %v", name, err)
	}
	return spec
}

func TestOnlyAnAdminTokenChangesARole(t *testing.T) {
	h := newHarness(t)
	if err := h.putRole(t, "planner", `{"agent": "claude-code", "model": "m1"}`); err != nil {
		t.Fatalf("create role: %v", err)
	}
	// roles:write is a scope tokens were minted with in 0.8.2. A row that still
	// carries it, whatever the reason, opens nothing.
	for name, token := range map[string]string{
		"runs:write":          h.Token(store.ScopeRunsRead, store.ScopeRunsWrite),
		"roles:read":          h.Token(store.ScopeRolesRead),
		"the old roles:write": h.Token("roles:write", store.ScopeRunsRead),
		"limited":             h.limitedToken(t, []string{"planner"}, store.ScopeRunsWrite, store.ScopeRolesRead).Secret,
	} {
		offered := h.toolNames(t, token)
		for _, tool := range []string{"put_role", "delete_role", "inspect_marketplace"} {
			if offered[tool] {
				t.Errorf("%s: offered %s", name, tool)
			}
		}
		if _, _, isError := h.toolText(t, token, "put_role", map[string]any{
			"name": "planner", "spec": map[string]any{"model": "m2"}}); !isError {
			t.Errorf("%s: put_role changed a role", name)
		}
		if _, _, isError := h.toolText(t, token, "delete_role", map[string]any{"name": "planner"}); !isError {
			t.Errorf("%s: delete_role deleted a role", name)
		}
		if status := h.call(t, token, http.MethodPut, "/api/v1/roles/planner",
			map[string]any{"model": "m2"}, nil); status != http.StatusForbidden {
			t.Errorf("%s: PUT a role: %d, want 403", name, status)
		}
		if status := h.call(t, token, http.MethodDelete, "/api/v1/roles/planner", nil, nil); status != http.StatusForbidden {
			t.Errorf("%s: DELETE a role: %d, want 403", name, status)
		}
	}
	if spec := h.roleSpecOf(t, "planner"); spec["model"] != "m1" {
		t.Errorf("the role changed: %v", spec)
	}

	admin := h.Token(store.ScopeAdmin)
	if status := h.call(t, admin, http.MethodPut, "/api/v1/roles/planner", map[string]any{"model": "m2"}, nil); status != http.StatusOK {
		t.Errorf("an admin's PUT: %d", status)
	}
	if !h.hasAuditAction(t, store.AuditRoleSaved) {
		t.Errorf("an admin's save left no %s record", store.AuditRoleSaved)
	}
	if status := h.call(t, admin, http.MethodDelete, "/api/v1/roles/planner", nil, nil); status != http.StatusNoContent {
		t.Errorf("an admin's DELETE: %d", status)
	}
	if !h.hasAuditAction(t, store.AuditRoleDeleted) {
		t.Errorf("an admin's delete left no %s record", store.AuditRoleDeleted)
	}
}

// A roles:read token reads roles and nothing else: it cannot write one, and it
// does not reach runs.
func TestARolesReadTokenReadsRolesAndChangesNothing(t *testing.T) {
	h := newHarness(t)
	if err := h.putRole(t, "planner", `{"agent": "claude-code", "systemPrompt": "Plan."}`); err != nil {
		t.Fatalf("create role: %v", err)
	}
	reader := h.Token(store.ScopeRolesRead)

	offered := h.toolNames(t, reader)
	if !offered["get_role"] || !offered["list_roles"] {
		t.Errorf("a roles:read token is not offered get_role and list_roles: %v", offered)
	}
	for _, name := range []string{"put_role", "delete_role", "inspect_marketplace"} {
		if offered[name] {
			t.Errorf("a roles:read token is offered %s", name)
		}
	}
	if text, got, isError := h.toolText(t, reader, "get_role", map[string]any{"name": "planner"}); isError {
		t.Fatalf("get_role: %s", text)
	} else if spec, _ := got["spec"].(map[string]any); spec["systemPrompt"] != "Plan." {
		t.Errorf("get_role spec = %v, want the whole spec", spec)
	}
	if _, _, isError := h.toolText(t, reader, "put_role", map[string]any{
		"name": "planner", "spec": map[string]any{"agent": "claude-code"},
	}); !isError {
		t.Error("a roles:read token replaced a role")
	}

	if status := h.call(t, reader, http.MethodGet, "/api/v1/roles/planner", nil, nil); status != http.StatusOK {
		t.Errorf("GET a role with roles:read: %d", status)
	}
	if status := h.call(t, reader, http.MethodGet, "/api/v1/roles", nil, nil); status != http.StatusOK {
		t.Errorf("GET the roles with roles:read: %d", status)
	}
	if status := h.call(t, reader, http.MethodPut, "/api/v1/roles/planner",
		map[string]any{"agent": "claude-code"}, nil); status != http.StatusForbidden {
		t.Errorf("PUT a role with roles:read: %d, want 403", status)
	}
	if status := h.call(t, reader, http.MethodGet, "/api/v1/runs", nil, nil); status != http.StatusForbidden {
		t.Errorf("list runs with roles:read alone: %d, want 403", status)
	}
	if spec := h.roleSpecOf(t, "planner"); spec["systemPrompt"] != "Plan." {
		t.Errorf("the role changed: %v", spec)
	}
}

// The token form takes roles:read and names what became of roles:write.
func TestATokenIsMintedWithTheRoleReadScopeOnly(t *testing.T) {
	h := newHarness(t)
	admin := h.Token(store.ScopeAdmin)
	if err := h.putRole(t, "planner", `{"agent": "claude-code"}`); err != nil {
		t.Fatalf("create role: %v", err)
	}
	if status := h.call(t, admin, http.MethodPost, "/api/v1/tokens", map[string]any{
		"name": "team", "scopes": []string{store.ScopeRolesRead}, "allowed_roles": []string{"planner"},
	}, nil); status != http.StatusCreated && status != http.StatusOK {
		t.Errorf("mint a token with roles:read: %d", status)
	}
	for scope, says := range map[string]string{"roles:write": "AgentRole manifest", "roles:edit": "unknown scope"} {
		var out struct {
			Error struct{ Message string }
		}
		status := h.call(t, admin, http.MethodPost, "/api/v1/tokens", map[string]any{
			"name": "x", "scopes": []string{scope}}, &out)
		if status != http.StatusUnprocessableEntity || !strings.Contains(out.Error.Message, says) {
			t.Errorf("mint %s: %d %q, want a 422 saying %q", scope, status, out.Error.Message, says)
		}
	}
}
