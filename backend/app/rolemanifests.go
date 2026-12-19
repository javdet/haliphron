package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// Roles described by AgentRole manifests.
//
// A team changes its roles by a pull request against a repository of manifests;
// whoever may merge there, and whoever may write agentroles in the source
// cluster, is an admin as far as roles go. The controller of the one cluster an
// admin named sends what the manifests say, and the rules for a role are the
// same ones PutRole applies.
//
// When both sides changed, the API wins: an admin who saved a role in the UI
// sees it take effect, and the manifest is rewritten to match. Where a GitOps
// tool holds the manifest it will put its own version back, which then arrives
// here as an ordinary change of the manifest.

// maxManifestAttempts bounds deciding again after the role moved between the
// read and the write. Each extra turn needs another save of the same role in
// that instant.
const maxManifestAttempts = 3

// SetRoleSource names the cluster whose manifests write roles, or stops it.
func (s *Service) SetRoleSource(ctx context.Context, id runv1.ULID, on bool, by string) (store.Cluster, error) {
	return s.store.SetRoleSource(ctx, id, on, by)
}

// SyncRoleManifest settles a manifest with its role.
func (s *Service) SyncRoleManifest(ctx context.Context, cluster store.Cluster, name string,
	req clusterv1.RoleSyncRequest) (clusterv1.RoleSyncResponse, error) {

	if !cluster.RoleSource {
		return clusterv1.RoleSyncResponse{}, notRoleSource(cluster.ID)
	}
	for range maxManifestAttempts {
		resp, err := s.syncRoleManifest(ctx, cluster, name, req)
		if errors.Is(err, store.ErrRoleChanged) {
			continue
		}
		return resp, manifestProblem(cluster.ID, err)
	}
	return clusterv1.RoleSyncResponse{}, store.ErrRoleChanged
}

func (s *Service) syncRoleManifest(ctx context.Context, cluster store.Cluster, name string,
	req clusterv1.RoleSyncRequest) (clusterv1.RoleSyncResponse, error) {

	current, err := s.store.LatestRole(ctx, name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return clusterv1.RoleSyncResponse{}, err
	}
	live := err == nil && current.DeletedAt == nil
	// Whether the manifest and the role have agreed before. Without that the
	// manifest is new to the role, and a person has just asked for it.
	settled := err == nil && req.BaseRevision != 0 && current.ManifestClusterID == cluster.ID

	if settled && !live {
		return clusterv1.RoleSyncResponse{Outcome: clusterv1.RoleDeleted}, nil
	}

	var from int64
	if live {
		from = current.Revision
		same := sameJSON(req.Spec, current.Spec)
		if same && current.ManifestClusterID == cluster.ID && !current.ChangedSinceManifest() {
			return clusterv1.RoleSyncResponse{Outcome: clusterv1.RoleUnchanged, Revision: current.Revision}, nil
		}
		// ChangedSinceManifest and not BaseRevision alone: a controller that
		// died before recording a sync comes back with an old base, and the
		// revision it has not seen is its own manifest's.
		if settled && !same && current.ChangedSinceManifest() && current.Revision != req.BaseRevision {
			return clusterv1.RoleSyncResponse{
				Outcome: clusterv1.RoleSuperseded, Revision: current.Revision, Spec: current.Spec,
			}, nil
		}
		if same {
			r, err := s.store.ApplyRoleManifest(ctx, cluster.ID, name, current.Spec, from)
			return clusterv1.RoleSyncResponse{Outcome: clusterv1.RoleUnchanged, Revision: r.Revision}, err
		}
	}
	if _, err := s.validateRole(ctx, name, req.Spec); err != nil {
		return clusterv1.RoleSyncResponse{}, err
	}
	r, err := s.store.ApplyRoleManifest(ctx, cluster.ID, name, req.Spec, from)
	return clusterv1.RoleSyncResponse{Outcome: clusterv1.RoleApplied, Revision: r.Revision}, err
}

// WithdrawRoleManifest settles the deletion of a manifest: the role goes with
// it, unless the manifest said to keep it or an admin changed the role since.
// A role this cluster's manifest never held is left alone, so deleting a
// manifest that was never accepted deletes nothing.
func (s *Service) WithdrawRoleManifest(ctx context.Context, cluster store.Cluster, name string,
	req clusterv1.RoleWithdrawRequest) (clusterv1.RoleWithdrawResponse, error) {

	if !cluster.RoleSource {
		return clusterv1.RoleWithdrawResponse{}, notRoleSource(cluster.ID)
	}
	for range maxManifestAttempts {
		current, err := s.store.RoleByName(ctx, name)
		if errors.Is(err, store.ErrNotFound) || err == nil && current.ManifestClusterID != cluster.ID {
			return clusterv1.RoleWithdrawResponse{Outcome: clusterv1.RoleWithdrawNotManaged}, nil
		}
		if err != nil {
			return clusterv1.RoleWithdrawResponse{}, err
		}
		keep := req.Orphan || current.ChangedSinceManifest() &&
			current.Revision != req.BaseRevision && !sameJSON(req.Spec, current.Spec)
		err = s.store.WithdrawRoleManifest(ctx, cluster.ID, name, keep, current.Revision)
		if errors.Is(err, store.ErrRoleChanged) {
			continue
		}
		outcome := clusterv1.RoleWithdrawDeleted
		if keep {
			outcome = clusterv1.RoleWithdrawReleased
		}
		return clusterv1.RoleWithdrawResponse{Outcome: outcome}, manifestProblem(cluster.ID, err)
	}
	return clusterv1.RoleWithdrawResponse{}, store.ErrRoleChanged
}

func notRoleSource(cluster runv1.ULID) error {
	return &clusterv1.Problem{
		Title: "this cluster is not the installation's role source", Status: http.StatusForbidden,
		Detail: "an admin names the cluster whose AgentRole manifests write roles: " +
			"PATCH /api/v1/clusters/{id} with role_source, or Clusters in the UI",
		Code: clusterv1.CodeNotRoleSource, Action: clusterv1.ActionFatal, ClusterID: cluster,
	}
}

// manifestProblem puts the refusals a controller acts on into its terms. The
// detail names a field and what is wrong with it, for the manifest's status.
func manifestProblem(cluster runv1.ULID, err error) error {
	var invalid *run.InvalidRequestError
	switch {
	case errors.Is(err, store.ErrNotRoleSource):
		return notRoleSource(cluster)
	case errors.As(err, &invalid):
		return &clusterv1.Problem{
			Title: "the role is not valid", Status: http.StatusUnprocessableEntity,
			Detail: invalid.Field + ": " + invalid.Detail,
			Code:   clusterv1.CodeInvalidRole, Action: clusterv1.ActionFatal, ClusterID: cluster,
		}
	}
	return err
}

// sameJSON compares two specs as documents, not as bytes: the two sides store
// them with different key orders. A null says what an absent key says, and a
// manifest cannot hold one, so a role saved with a null has to equal the
// manifest it was written into.
func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	return reflect.DeepEqual(withoutNulls(x), withoutNulls(y))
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
