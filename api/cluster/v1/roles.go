package v1

import "encoding/json"

// Role manifests: the calls through which the one cluster an admin named as the
// role source tells the control plane what its AgentRole manifests say
// (section 10c of docs/contracts/cluster-api.md).

// RoleSyncRequest is PUT /clusters/{clusterID}/roles/{name}: what the manifest
// says now, and the last revision the controller recorded for it.
type RoleSyncRequest struct {
	// Spec is the manifest's spec as the API server stores it. The backend
	// validates it by the rules of PUT /api/v1/roles/{name}.
	Spec json.RawMessage `json:"spec"`
	// BaseRevision is the manifest's status.revision, 0 for a manifest that
	// was never synced.
	// +optional
	BaseRevision int64 `json:"baseRevision,omitempty"`
}

// RoleSyncOutcome is what the sync came to, and what the controller does next.
// An unknown value is logged and changes nothing.
type RoleSyncOutcome string

const (
	// RoleApplied: the role now says what the manifest says.
	RoleApplied RoleSyncOutcome = "applied"
	// RoleUnchanged: it already did.
	RoleUnchanged RoleSyncOutcome = "unchanged"
	// RoleSuperseded: the role was changed through the API since the manifest
	// last agreed with it. Spec is the role's; the controller writes it into
	// the manifest.
	RoleSuperseded RoleSyncOutcome = "superseded"
	// RoleDeleted: the role was deleted through the API. The controller
	// deletes the manifest.
	RoleDeleted RoleSyncOutcome = "deleted"
)

// RoleSyncResponse answers a sync.
type RoleSyncResponse struct {
	Outcome RoleSyncOutcome `json:"outcome"`
	// Revision is the role's, for the manifest's status. 0 with deleted.
	// +optional
	Revision int64 `json:"revision,omitempty"`
	// Spec travels with superseded only.
	// +optional
	Spec json.RawMessage `json:"spec,omitempty"`
}

// RoleWithdrawRequest is POST /clusters/{clusterID}/roles/{name}/withdraw: the
// manifest is being deleted.
type RoleWithdrawRequest struct {
	Spec json.RawMessage `json:"spec"`
	// +optional
	BaseRevision int64 `json:"baseRevision,omitempty"`
	// Orphan keeps the role and only ends the manifest's hold on it.
	// +optional
	Orphan bool `json:"orphan,omitempty"`
}

// RoleWithdrawOutcome is what became of the role. Every value lets the
// manifest go.
type RoleWithdrawOutcome string

const (
	// RoleWithdrawDeleted: the role was deleted with its manifest.
	RoleWithdrawDeleted RoleWithdrawOutcome = "deleted"
	// RoleWithdrawReleased: the role stays, managed through the API from now
	// on — asked for with Orphan, or changed there since the last sync.
	RoleWithdrawReleased RoleWithdrawOutcome = "released"
	// RoleWithdrawNotManaged: no role is held by this cluster's manifest.
	RoleWithdrawNotManaged RoleWithdrawOutcome = "notManaged"
)

// RoleWithdrawResponse answers a withdrawal.
type RoleWithdrawResponse struct {
	Outcome RoleWithdrawOutcome `json:"outcome"`
}
