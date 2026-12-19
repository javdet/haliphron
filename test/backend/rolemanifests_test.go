package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	"github.com/automagicops/haliphron/backend/store"
)

// Roles described by AgentRole manifests, from the backend's side: who may send
// them, and what happens when the role and the manifest both changed.

func (p *probe) roleCall(method, path string, body, into any) *clusterv1.Problem {
	p.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		p.t.Fatal(err)
	}
	req, err := http.NewRequest(method,
		p.base+clusterv1.BasePath+"/clusters/"+string(p.clusterID)+"/roles/"+path, bytes.NewReader(raw))
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+p.token())
	req.Header.Set(clusterv1.HeaderControllerVersion, p.version)
	resp, err := p.http.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		var problem clusterv1.Problem
		if err := json.NewDecoder(resp.Body).Decode(&problem); err != nil {
			p.t.Fatalf("status %d with no problem: %v", resp.StatusCode, err)
		}
		return &problem
	}
	if err := json.NewDecoder(resp.Body).Decode(into); err != nil {
		p.t.Fatal(err)
	}
	return nil
}

func (p *probe) trySync(name, spec string, base int64) (clusterv1.RoleSyncResponse, *clusterv1.Problem) {
	p.t.Helper()
	var out clusterv1.RoleSyncResponse
	problem := p.roleCall(http.MethodPut, name,
		clusterv1.RoleSyncRequest{Spec: json.RawMessage(spec), BaseRevision: base}, &out)
	return out, problem
}

func (p *probe) sync(name, spec string, base int64, want clusterv1.RoleSyncOutcome) clusterv1.RoleSyncResponse {
	p.t.Helper()
	out, problem := p.trySync(name, spec, base)
	if problem != nil {
		p.t.Fatalf("sync %s: %+v", name, problem)
	}
	if out.Outcome != want {
		p.t.Fatalf("sync %s: outcome %s, want %s", name, out.Outcome, want)
	}
	return out
}

func (p *probe) withdraw(name string, req clusterv1.RoleWithdrawRequest, want clusterv1.RoleWithdrawOutcome) {
	p.t.Helper()
	var out clusterv1.RoleWithdrawResponse
	if problem := p.roleCall(http.MethodPost, name+"/withdraw", req, &out); problem != nil {
		p.t.Fatalf("withdraw %s: %+v", name, problem)
	}
	if out.Outcome != want {
		p.t.Fatalf("withdraw %s: outcome %s, want %s", name, out.Outcome, want)
	}
}

// roleSource registers a cluster and names it the role source.
func roleSource(t *testing.T, h *harness) *probe {
	t.Helper()
	p := newProbe(t, h, "main")
	if status := h.call(t, h.Token(store.ScopeAdmin), http.MethodPatch, "/api/v1/clusters/"+string(p.clusterID),
		map[string]any{"role_source": true}, nil); status != http.StatusOK {
		t.Fatalf("name the role source: %d", status)
	}
	return p
}

func TestOnlyTheClusterAnAdminNamedWritesRoles(t *testing.T) {
	h := newHarness(t)
	main := roleSource(t, h)
	other := newProbe(t, h, "other")
	admin := h.Token(store.ScopeAdmin)

	if _, problem := other.trySync("coder", `{"model":"m"}`, 0); problem == nil ||
		problem.Code != clusterv1.CodeNotRoleSource || problem.Action != clusterv1.ActionFatal {
		t.Errorf("a cluster nobody named wrote a role: %+v", problem)
	}
	patch := func(token string, p *probe, on bool) int {
		return h.call(t, token, http.MethodPatch, "/api/v1/clusters/"+string(p.clusterID),
			map[string]any{"role_source": on}, nil)
	}
	if status := patch(h.Token(store.ScopeRunsWrite), other, true); status != http.StatusForbidden {
		t.Errorf("a token without admin named the role source: %d", status)
	}
	if status := patch(admin, other, true); status != http.StatusConflict {
		t.Errorf("a second role source: %d, want 409", status)
	}
	docker := newProbe(t, h, "dockerhost", func(r *clusterv1.RegisterRequest) { r.RuntimeKind = clusterv1.RuntimeDocker })
	main.sync("coder", `{"model":"m"}`, 0, clusterv1.RoleApplied)
	if main.Heartbeat(true).RoleRevisions == nil || other.Heartbeat(true).RoleRevisions != nil {
		t.Error("role revisions go to the role source and to no other cluster")
	}

	// Turned off, its role stays and is the API's.
	if status := patch(admin, main, false); status != http.StatusOK {
		t.Fatalf("turn the role source off: %d", status)
	}
	if _, problem := main.trySync("coder", `{"model":"m2"}`, 0); problem == nil || problem.Code != clusterv1.CodeNotRoleSource {
		t.Errorf("a cluster turned off still wrote a role: %+v", problem)
	}
	role, err := h.Store.RoleByName(context.Background(), "coder")
	if err != nil || role.ManifestClusterID != "" {
		t.Errorf("the role after its source was turned off: %+v, %v", role, err)
	}
	if status := patch(admin, docker, true); status != http.StatusUnprocessableEntity {
		t.Errorf("a Docker host as the role source: %d, want 422", status)
	}
	// Revoking frees the place.
	if status := patch(admin, other, true); status != http.StatusOK {
		t.Fatalf("name another role source: %d", status)
	}
	h.revoke(t, other.clusterID)
	if status := patch(admin, main, true); status != http.StatusOK {
		t.Errorf("a revoked cluster still holds the place of the role source: %d", status)
	}
	if status := patch(admin, other, true); status != http.StatusConflict {
		t.Errorf("a revoked cluster as the role source: %d, want 409", status)
	}
}

func TestAManifestAndARoleSettleOnOneSpec(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	p := roleSource(t, h)

	first := p.sync("coder", `{"model":"m1","futureField":{"a":1}}`, 0, clusterv1.RoleApplied)
	if spec := h.roleSpecOf(t, "coder"); spec["model"] != "m1" || spec["futureField"] == nil {
		t.Fatalf("the manifest's role: %v", spec)
	}
	if !h.hasAuditAction(t, store.AuditRoleManifestApplied) {
		t.Error("a role written by a manifest left no audit record")
	}
	again := p.sync("coder", `{"futureField":{"a":1},"model":"m1"}`, first.Revision, clusterv1.RoleUnchanged)
	if again.Revision != first.Revision {
		t.Errorf("an equal spec moved the revision from %d to %d", first.Revision, again.Revision)
	}

	// The manifest alone changed.
	second := p.sync("coder", `{"model":"m2"}`, first.Revision, clusterv1.RoleApplied)

	// The controller died before recording that, and the manifest changed again.
	// The revision it has not seen is its own: nobody used the API.
	third := p.sync("coder", `{"model":"m3"}`, first.Revision, clusterv1.RoleApplied)
	if second.Revision == third.Revision {
		t.Error("a changed spec kept its revision")
	}

	// The API changed the role: the manifest is the one rewritten, whether or
	// not it changed too.
	if err := h.putRole(t, "coder", `{"model":"by-admin"}`); err != nil {
		t.Fatal(err)
	}
	role, _ := h.Store.RoleByName(ctx, "coder")
	if got := (*p.Heartbeat(true).RoleRevisions)["coder"]; got != role.Revision || got == third.Revision {
		t.Errorf("the heartbeat says revision %d, the role is at %d", got, role.Revision)
	}
	for _, spec := range []string{`{"model":"m3"}`, `{"model":"m4"}`} {
		lost := p.sync("coder", spec, third.Revision, clusterv1.RoleSuperseded)
		if lost.Revision != role.Revision || !bytes.Contains(lost.Spec, []byte("by-admin")) {
			t.Errorf("superseded answers %+v, want the role as the admin saved it", lost)
		}
	}
	// A null the admin sent is an absent key to a manifest, which cannot hold it.
	if err := h.putRole(t, "coder", `{"model":"by-admin","image":null}`); err != nil {
		t.Fatal(err)
	}
	role, _ = h.Store.RoleByName(ctx, "coder")
	// The controller wrote the role into the manifest, and then git put its own
	// version back.
	p.sync("coder", `{"model":"by-admin"}`, role.Revision, clusterv1.RoleUnchanged)
	p.sync("coder", `{"model":"m4"}`, role.Revision, clusterv1.RoleApplied)
	if spec := h.roleSpecOf(t, "coder"); spec["model"] != "m4" {
		t.Errorf("a manifest put back by its repository was not applied: %v", spec)
	}
}

func TestANewManifestTakesOverAnExistingRole(t *testing.T) {
	h := newHarness(t)
	p := roleSource(t, h)
	if err := h.putRole(t, "coder", `{"model":"by-admin"}`); err != nil {
		t.Fatal(err)
	}
	p.sync("coder", `{"model":"m1"}`, 0, clusterv1.RoleApplied)
	if spec := h.roleSpecOf(t, "coder"); spec["model"] != "m1" {
		t.Errorf("the role is %v", spec)
	}
}

func TestAManifestTheRulesRefuseLeavesTheRoleAsItWas(t *testing.T) {
	h := newHarness(t)
	p := roleSource(t, h)
	first := p.sync("coder", `{"model":"m1"}`, 0, clusterv1.RoleApplied)
	for name, spec := range map[string]string{
		"a secret that does not exist": `{"secretEnv":[{"name":"X","secret":"nowhere"}]}`,
		"a plugin with no marketplace": `{"plugins":{"enabled":["a@b"]}}`,
		"a wrong type":                 `{"maxTurns":"many"}`,
	} {
		if _, problem := p.trySync("coder", spec, first.Revision); problem == nil ||
			problem.Code != clusterv1.CodeInvalidRole || problem.Action != clusterv1.ActionFatal || problem.Detail == "" {
			t.Errorf("%s: %+v, want InvalidRole with a detail", name, problem)
		}
	}
	if spec := h.roleSpecOf(t, "coder"); spec["model"] != "m1" {
		t.Errorf("a refused manifest changed the role: %v", spec)
	}
}

func TestDeletingAManifestDeletesOnlyTheRoleItHeld(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	p := roleSource(t, h)
	live := func(name string) bool {
		_, err := h.Store.RoleByName(ctx, name)
		return err == nil
	}
	spec := `{"model":"m1"}`
	raw := json.RawMessage(spec)

	held := p.sync("held", spec, 0, clusterv1.RoleApplied)
	p.withdraw("held", clusterv1.RoleWithdrawRequest{Spec: raw, BaseRevision: held.Revision}, clusterv1.RoleWithdrawDeleted)
	p.withdraw("held", clusterv1.RoleWithdrawRequest{Spec: raw, BaseRevision: held.Revision}, clusterv1.RoleWithdrawNotManaged)
	if live("held") {
		t.Error("the role outlived its manifest")
	}
	// Created again, the manifest is new and so is the role.
	p.sync("held", spec, 0, clusterv1.RoleApplied)

	orphan := p.sync("orphan", spec, 0, clusterv1.RoleApplied)
	p.withdraw("orphan", clusterv1.RoleWithdrawRequest{Spec: raw, BaseRevision: orphan.Revision, Orphan: true},
		clusterv1.RoleWithdrawReleased)

	edited := p.sync("edited", spec, 0, clusterv1.RoleApplied)
	if err := h.putRole(t, "edited", `{"model":"by-admin"}`); err != nil {
		t.Fatal(err)
	}
	p.withdraw("edited", clusterv1.RoleWithdrawRequest{Spec: raw, BaseRevision: edited.Revision}, clusterv1.RoleWithdrawReleased)

	// A manifest that was never accepted holds nothing.
	if err := h.putRole(t, "apis-own", spec); err != nil {
		t.Fatal(err)
	}
	p.withdraw("apis-own", clusterv1.RoleWithdrawRequest{Spec: raw}, clusterv1.RoleWithdrawNotManaged)

	for _, name := range []string{"orphan", "edited", "apis-own"} {
		if !live(name) {
			t.Errorf("the role %s was deleted with a manifest that did not hold it", name)
		}
	}
}

func TestARoleDeletedThroughTheAPITakesItsManifestWithIt(t *testing.T) {
	h := newHarness(t)
	p := roleSource(t, h)
	first := p.sync("coder", `{"model":"m1"}`, 0, clusterv1.RoleApplied)
	if err := h.Store.DeleteRole(context.Background(), "coder", "test"); err != nil {
		t.Fatal(err)
	}
	if _, listed := (*p.Heartbeat(true).RoleRevisions)["coder"]; listed {
		t.Error("the heartbeat still lists a deleted role")
	}
	p.sync("coder", `{"model":"m1"}`, first.Revision, clusterv1.RoleDeleted)
	// A name the backend has no trace of is not a deletion: a database restored
	// from a backup must not delete manifests.
	p.sync("unheard-of", `{"model":"m1"}`, 4711, clusterv1.RoleApplied)
}

func TestTheRoleAPISaysWhichRolesAManifestDescribes(t *testing.T) {
	h := newHarness(t)
	p := roleSource(t, h)
	p.sync("coder", `{"model":"m1"}`, 0, clusterv1.RoleApplied)
	type view struct {
		Revision int64
		Manifest *struct {
			Cluster string
			Synced  bool
		}
	}
	read := func() (v view) {
		if status := h.call(t, h.Token(store.ScopeRunsRead), http.MethodGet, "/api/v1/roles/coder", nil, &v); status != http.StatusOK {
			t.Fatalf("GET the role: %d", status)
		}
		return v
	}
	if v := read(); v.Manifest == nil || v.Manifest.Cluster != "main" || !v.Manifest.Synced || v.Revision == 0 {
		t.Errorf("the role reads %+v", v)
	}
	if err := h.putRole(t, "coder", `{"model":"m2"}`); err != nil {
		t.Fatal(err)
	}
	if v := read(); v.Manifest == nil || v.Manifest.Synced {
		t.Errorf("a role saved through the API reads as synced: %+v", v)
	}
}
