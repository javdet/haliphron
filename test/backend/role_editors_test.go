package backend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/automagicops/haliphron/backend/store"
)

// Role editors: tokens that read or edit roles without being admin.
//
// roles:read and roles:write reach the roles of the token's limit, every role
// without one. roles:write edits an existing role and nothing more: it does
// not create or delete one, and it cannot change secretEnv or modelCredential,
// the two fields through which a role hands its runs an installation
// credential — an editor that could name any managed secret in a role it then
// starts a run under would read every secret there is.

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

func TestARolesWriteTokenEditsOnlyTheExistingRolesOfItsLimitOverMCP(t *testing.T) {
	h := newHarness(t)
	for _, name := range []string{"planner", "reviewer"} {
		if err := h.putRole(t, name, `{"agent": "claude-code", "model": "m1"}`); err != nil {
			t.Fatalf("create role %s: %v", name, err)
		}
	}
	// "ghost" is in the limit but has no role: a limit set before a role was
	// deleted keeps naming it.
	editor := h.limitedToken(t, []string{"planner", "ghost"}, store.ScopeRolesWrite).Secret

	offered := h.toolNames(t, editor)
	for _, want := range []string{"list_roles", "get_role", "put_role"} {
		if !offered[want] {
			t.Errorf("a roles:write token is not offered %s", want)
		}
	}
	for _, name := range []string{"delete_role", "inspect_marketplace"} {
		if offered[name] {
			t.Errorf("a roles:write token is offered %s, which stays admin's", name)
		}
	}

	if text, _, isError := h.toolText(t, editor, "get_role", map[string]any{"name": "planner"}); isError {
		t.Fatalf("get_role of a role in the limit: %s", text)
	}
	if text, _, isError := h.toolText(t, editor, "get_role", map[string]any{"name": "reviewer"}); !isError ||
		!strings.Contains(text, `no role named "reviewer"`) {
		t.Errorf("get_role of a role outside the limit answered %q (error %v), want not found", text, isError)
	}

	text, saved, isError := h.toolText(t, editor, "put_role", map[string]any{
		"name": "planner", "spec": map[string]any{"agent": "claude-code", "model": "m2", "systemPrompt": "Plan."},
	})
	if isError {
		t.Fatalf("put_role of a role in the limit was refused: %s", text)
	}
	if saved["name"] != "planner" {
		t.Errorf("put_role answered %v, want the saved role", saved)
	}
	if spec := h.roleSpecOf(t, "planner"); spec["model"] != "m2" || spec["systemPrompt"] != "Plan." {
		t.Errorf("the edit was not stored: %v", spec)
	}
	if !h.hasAuditAction(t, store.AuditRoleEdited) {
		t.Errorf("an edit by a token without admin left no %s record", store.AuditRoleEdited)
	}

	if _, _, isError := h.toolText(t, editor, "put_role", map[string]any{
		"name": "reviewer", "spec": map[string]any{"model": "m2"},
	}); !isError {
		t.Error("a roles:write token edited a role outside its limit")
	}
	if spec := h.roleSpecOf(t, "reviewer"); spec["model"] != "m1" {
		t.Errorf("a role outside the limit changed: %v", spec)
	}

	text, _, isError = h.toolText(t, editor, "put_role", map[string]any{
		"name": "ghost", "spec": map[string]any{"model": "m2"},
	})
	if !isError || !strings.Contains(text, `no role named "ghost"`) {
		t.Errorf("put_role of a role that does not exist answered %q (error %v), want not found", text, isError)
	}
	if _, err := h.Store.RoleByName(context.Background(), "ghost"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a roles:write token created a role: %v", err)
	}

	if _, _, isError := h.toolText(t, editor, "delete_role", map[string]any{"name": "planner"}); !isError {
		t.Error("a roles:write token deleted a role")
	}
}

func TestARoleEditorCannotChangeTheCredentialsARoleHandsItsRuns(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for _, name := range []string{"deploy-key", "prod-db-password"} {
		if _, err := h.Store.PutManagedSecret(ctx, name, []byte("value of "+name), "", "test"); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.putRole(t, "deployer",
		`{"agent": "claude-code", "secretEnv": [{"name": "DEPLOY_KEY", "secret": "deploy-key"}]}`); err != nil {
		t.Fatalf("create role: %v", err)
	}
	editor := h.Token(store.ScopeRolesWrite)

	keep := []map[string]string{{"name": "DEPLOY_KEY", "secret": "deploy-key"}}
	for _, tc := range []struct {
		name  string
		spec  map[string]any
		field string
	}{
		{"another secret", map[string]any{"agent": "claude-code",
			"secretEnv": []map[string]string{{"name": "DEPLOY_KEY", "secret": "prod-db-password"}}}, "secretEnv:"},
		{"one more secret", map[string]any{"agent": "claude-code", "secretEnv": append(keep,
			map[string]string{"name": "DB", "secret": "prod-db-password"})}, "secretEnv:"},
		{"the secret left out", map[string]any{"agent": "claude-code"}, "secretEnv:"},
		// Refused for the field, not for the name: "no secret named" for one
		// name and not another would list the installation's secrets.
		{"a secret that does not exist", map[string]any{"agent": "claude-code",
			"secretEnv": []map[string]string{{"name": "X", "secret": "nowhere"}}}, "secretEnv:"},
		{"a model credential", map[string]any{"agent": "claude-code", "secretEnv": keep,
			"modelCredential": "default"}, "modelCredential:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, _, isError := h.toolText(t, editor, "put_role", map[string]any{"name": "deployer", "spec": tc.spec})
			if !isError {
				t.Fatalf("a roles:write token saved %s", tc.name)
			}
			if !strings.HasPrefix(text, tc.field) {
				t.Errorf("refusal %q does not name %s", text, tc.field)
			}
			if strings.Contains(text, "nowhere") {
				t.Errorf("the refusal looked the secret up: %q", text)
			}
		})
	}
	if spec := h.roleSpecOf(t, "deployer"); len(spec) != 2 {
		t.Errorf("a refused edit changed the role: %v", spec)
	}

	// Everything else is the editor's, with the credentials sent back as they were.
	if text, _, isError := h.toolText(t, editor, "put_role", map[string]any{"name": "deployer",
		"spec": map[string]any{"agent": "claude-code", "secretEnv": keep, "permissionMode": "acceptEdits"}}); isError {
		t.Fatalf("an edit that kept the credentials was refused: %s", text)
	}
	if spec := h.roleSpecOf(t, "deployer"); spec["permissionMode"] != "acceptEdits" {
		t.Errorf("the edit was not stored: %v", spec)
	}

	// An admin is not held to it.
	admin := h.Token(store.ScopeAdmin)
	if text, _, isError := h.toolText(t, admin, "put_role", map[string]any{"name": "deployer",
		"spec": map[string]any{"agent": "claude-code"}}); isError {
		t.Fatalf("an admin could not remove a role's secret: %s", text)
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

// The REST PUT is the same use case as put_role: roles:write edits the
// existing roles of its limit, and creating one stays admin's.
func TestARolesWriteTokenEditsARoleOverREST(t *testing.T) {
	h := newHarness(t)
	for _, name := range []string{"planner", "reviewer"} {
		if err := h.putRole(t, name, `{"agent": "claude-code"}`); err != nil {
			t.Fatalf("create role %s: %v", name, err)
		}
	}
	editor := h.limitedToken(t, []string{"planner"}, store.ScopeRolesWrite).Secret

	if status := h.call(t, editor, http.MethodPut, "/api/v1/roles/planner",
		map[string]any{"agent": "claude-code", "model": "m2"}, nil); status != http.StatusOK {
		t.Fatalf("PUT a role in the limit: %d", status)
	}
	if spec := h.roleSpecOf(t, "planner"); spec["model"] != "m2" {
		t.Errorf("the edit was not stored: %v", spec)
	}
	if status := h.call(t, editor, http.MethodPut, "/api/v1/roles/reviewer",
		map[string]any{"agent": "claude-code", "model": "m2"}, nil); status != http.StatusNotFound {
		t.Errorf("PUT a role outside the limit: %d, want 404", status)
	}
	unlimited := h.Token(store.ScopeRolesWrite)
	if status := h.call(t, unlimited, http.MethodPut, "/api/v1/roles/brand-new",
		map[string]any{"agent": "claude-code"}, nil); status != http.StatusNotFound {
		t.Errorf("PUT a new role with roles:write: %d, want 404", status)
	}
	if status := h.call(t, unlimited, http.MethodDelete, "/api/v1/roles/planner", nil, nil); status != http.StatusForbidden {
		t.Errorf("DELETE a role with roles:write: %d, want 403", status)
	}
	admin := h.Token(store.ScopeAdmin)
	if status := h.call(t, admin, http.MethodPut, "/api/v1/roles/brand-new",
		map[string]any{"agent": "claude-code"}, nil); status != http.StatusOK {
		t.Errorf("an admin creating a role: %d", status)
	}
}

// An edit is checked against the spec it replaces: one saved by someone else
// in between is refused, not overwritten, and a role deleted in between is
// not brought back.
func TestARoleEditCheckedAgainstAnOlderSpecIsRefused(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if err := h.putRole(t, "planner", `{"model": "m1"}`); err != nil {
		t.Fatalf("create role: %v", err)
	}
	read, err := h.Store.RoleByName(ctx, "planner")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.putRole(t, "planner", `{"model": "by-admin"}`); err != nil {
		t.Fatalf("admin save: %v", err)
	}
	if _, err := h.Store.EditRole(ctx, "planner", read.Spec, json.RawMessage(`{"model": "m2"}`), "editor"); !errors.Is(err, store.ErrRoleChanged) {
		t.Errorf("an edit against a stale spec: %v, want ErrRoleChanged", err)
	}
	if spec := h.roleSpecOf(t, "planner"); spec["model"] != "by-admin" {
		t.Errorf("the admin's save was overwritten: %v", spec)
	}

	current, _ := h.Store.RoleByName(ctx, "planner")
	if err := h.Store.DeleteRole(ctx, "planner"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Store.EditRole(ctx, "planner", current.Spec, json.RawMessage(`{"model": "m2"}`), "editor"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("an edit of a deleted role: %v, want ErrNotFound", err)
	}
}

// The token form takes the role scopes, and a role limit with them; admin is
// still never limited.
func TestATokenIsMintedWithTheRoleScopes(t *testing.T) {
	h := newHarness(t)
	admin := h.Token(store.ScopeAdmin)
	if err := h.putRole(t, "planner", `{"agent": "claude-code"}`); err != nil {
		t.Fatalf("create role: %v", err)
	}

	var minted struct {
		Token  string   `json:"token"`
		Scopes []string `json:"scopes"`
	}
	if status := h.call(t, admin, http.MethodPost, "/api/v1/tokens", map[string]any{
		"name": "platform-team", "scopes": []string{store.ScopeRolesRead, store.ScopeRolesWrite},
		"allowed_roles": []string{"planner"},
	}, &minted); status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("mint a token with the role scopes: %d", status)
	}
	if minted.Token == "" || len(minted.Scopes) != 2 {
		t.Errorf("minted %+v", minted)
	}
	if status := h.call(t, minted.Token, http.MethodPut, "/api/v1/roles/planner",
		map[string]any{"agent": "claude-code", "model": "m2"}, nil); status != http.StatusOK {
		t.Errorf("the minted token could not edit its role: %d", status)
	}
	if status := h.call(t, admin, http.MethodPost, "/api/v1/tokens", map[string]any{
		"name": "typo", "scopes": []string{"roles:edit"},
	}, nil); status != http.StatusUnprocessableEntity {
		t.Errorf("an unknown scope: %d, want 422", status)
	}
}
