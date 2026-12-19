package backend

import (
	"encoding/json"
	"net/http"
	"reflect"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Role manifests (Cluster API §10c).
//
// The rules faked faithfully are the ones a controller meets only when both
// sides moved: the API wins over a manifest it overtook, a revision that is the
// manifest's own is no conflict, a deleted role is told from one never heard of,
// and a cluster nobody named gets nothing. Validation is the simplest thing that
// keeps a test honest: a spec whose model is "refused" is refused.

type role struct {
	spec             json.RawMessage
	revision         int64
	manifest         runv1.ULID
	manifestRevision int64
	deleted          bool
}

// refusedModel is the spec.model the fake refuses as InvalidRole. The agent has
// an enum in the CRD, so a refusal by agent would never reach the fake.
const refusedModel = "refused"

// SetRoleSource names the cluster whose manifests write roles, as an admin does.
func (b *Backend) SetRoleSource(cluster runv1.ULID) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.roleSource = cluster
	for _, r := range b.roles {
		if r.manifest != cluster {
			r.manifest, r.manifestRevision = "", 0
		}
	}
}

// PutRole saves a role through the API.
func (b *Backend) PutRole(name, spec string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.writeRole(name, json.RawMessage(spec))
}

// DeleteRole deletes a role through the API.
func (b *Backend) DeleteRole(name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if r := b.roles[name]; r != nil && !r.deleted {
		b.roleRevision++
		r.deleted, r.revision = true, b.roleRevision
	}
}

// Role reads a live role's spec and revision.
func (b *Backend) Role(name string) (spec json.RawMessage, revision int64, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.roles[name]
	if r == nil || r.deleted {
		return nil, 0, false
	}
	return r.spec, r.revision, true
}

// writeRole stores a spec; an equal one keeps its revision.
func (b *Backend) writeRole(name string, spec json.RawMessage) *role {
	r := b.roles[name]
	if r == nil || r.deleted {
		r = &role{}
		b.roles[name] = r
	} else if sameDocument(r.spec, spec) {
		return r
	}
	b.roleRevision++
	r.spec, r.revision = spec, b.roleRevision
	return r
}

func (b *Backend) roleRevisions(cluster runv1.ULID) *map[string]int64 {
	out := map[string]int64{}
	for name, r := range b.roles {
		if r.manifest == cluster && !r.deleted {
			out[name] = r.revision
		}
	}
	return &out
}

func (b *Backend) handleSyncRole(w http.ResponseWriter, r *http.Request) {
	c, ok := b.authenticate(w, r, runv1.ULID(r.PathValue("clusterID")))
	if !ok {
		return
	}
	var req clusterv1.RoleSyncRequest
	if err := decode(r, &req); err != nil {
		b.badRequest(w, "malformed body")
		return
	}
	name := r.PathValue("name")

	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.isRoleSource(w, c) {
		return
	}
	current := b.roles[name]
	settled := current != nil && req.BaseRevision != 0 && current.manifest == c.id
	if settled && current.deleted {
		b.writeSecret(w, http.StatusOK, clusterv1.RoleSyncResponse{Outcome: clusterv1.RoleDeleted})
		return
	}
	outcome := clusterv1.RoleApplied
	if current != nil && !current.deleted {
		switch {
		case sameDocument(current.spec, req.Spec):
			outcome = clusterv1.RoleUnchanged
		case settled && current.revision != current.manifestRevision && current.revision != req.BaseRevision:
			b.writeSecret(w, http.StatusOK, clusterv1.RoleSyncResponse{
				Outcome: clusterv1.RoleSuperseded, Revision: current.revision, Spec: current.spec,
			})
			return
		}
	}
	var spec runv1.RoleSpec
	if err := json.Unmarshal(req.Spec, &spec); outcome == clusterv1.RoleApplied && (err != nil || spec.Model == refusedModel) {
		b.writeProblem(w, http.StatusUnprocessableEntity, clusterv1.Problem{
			Title: "the role is not valid", Detail: "model: refused by the fake",
			Code: clusterv1.CodeInvalidRole, Action: clusterv1.ActionFatal, ClusterID: c.id,
		})
		return
	}
	stored := b.writeRole(name, req.Spec)
	stored.manifest, stored.manifestRevision = c.id, stored.revision
	b.logf("role %s name=%s revision=%d", outcome, name, stored.revision)
	b.writeSecret(w, http.StatusOK, clusterv1.RoleSyncResponse{Outcome: outcome, Revision: stored.revision})
}

func (b *Backend) handleWithdrawRole(w http.ResponseWriter, r *http.Request) {
	c, ok := b.authenticate(w, r, runv1.ULID(r.PathValue("clusterID")))
	if !ok {
		return
	}
	var req clusterv1.RoleWithdrawRequest
	if err := decode(r, &req); err != nil {
		b.badRequest(w, "malformed body")
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.isRoleSource(w, c) {
		return
	}
	outcome := clusterv1.RoleWithdrawNotManaged
	if current := b.roles[r.PathValue("name")]; current != nil && !current.deleted && current.manifest == c.id {
		changed := current.revision != current.manifestRevision &&
			current.revision != req.BaseRevision && !sameDocument(current.spec, req.Spec)
		if req.Orphan || changed {
			outcome = clusterv1.RoleWithdrawReleased
			current.manifest, current.manifestRevision = "", 0
		} else {
			outcome = clusterv1.RoleWithdrawDeleted
			b.roleRevision++
			current.deleted, current.revision = true, b.roleRevision
		}
	}
	b.writeJSON(w, http.StatusOK, clusterv1.RoleWithdrawResponse{Outcome: outcome})
}

func (b *Backend) isRoleSource(w http.ResponseWriter, c *cluster) bool {
	if c.id == b.roleSource {
		return true
	}
	b.writeProblem(w, http.StatusForbidden, clusterv1.Problem{
		Title: "this cluster is not the installation's role source",
		Code:  clusterv1.CodeNotRoleSource, Action: clusterv1.ActionFatal, ClusterID: c.id,
	})
	return false
}

// sameDocument compares specs as the real backend does: key order means nothing,
// and a null is an absent key.
func sameDocument(a, b json.RawMessage) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil &&
		reflect.DeepEqual(withoutNulls(x), withoutNulls(y))
}

func withoutNulls(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k, item := range v {
			if item == nil {
				delete(v, k)
				continue
			}
			v[k] = withoutNulls(item)
		}
	case []any:
		for i := range v {
			v[i] = withoutNulls(v[i])
		}
	}
	return v
}
