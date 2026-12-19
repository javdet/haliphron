package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

const (
	// FinalizerRole holds a deleted AgentRole until the control plane has
	// settled what becomes of the role.
	FinalizerRole = "haliphron.io/role"

	// AnnotationRoleDeletionPolicy on an AgentRole says what its deletion does
	// to the role. Absent, the role is deleted too.
	AnnotationRoleDeletionPolicy = "haliphron.io/deletion-policy"
	// RoleDeletionOrphan keeps the role, managed through the API from then on.
	RoleDeletionOrphan = "orphan"

	// ConditionSynced is True while the role in the control plane says what the
	// manifest says.
	ConditionSynced = "Synced"
)

// Reasons of ConditionSynced.
const (
	// ReasonRoleApplied: the role was written from the manifest, or already
	// said the same.
	ReasonRoleApplied = "Applied"
	// ReasonRoleOverridden: the role was changed through the API, and the
	// manifest was rewritten to match it.
	ReasonRoleOverridden = "OverriddenByAPI"
	// ReasonRoleInvalid: the control plane refused the spec. The role is as it
	// was before.
	ReasonRoleInvalid = "Invalid"
	// ReasonNotRoleSource: no admin named this cluster as the role source.
	ReasonNotRoleSource = "NotRoleSource"
	// ReasonRoleNotRepresentable: the role was changed through the API to
	// something this CRD's schema does not admit.
	ReasonRoleNotRepresentable = "NotRepresentable"
	// ReasonControlPlane: the control plane could not be reached, or failed.
	ReasonControlPlane = "ControlPlaneUnavailable"
)

// AgentRoleStatus is what came of the last sync.
type AgentRoleStatus struct {
	// ObservedGeneration is the generation the conditions speak of.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Revision is the role's revision in the control plane the spec last agreed
	// with, 0 before the first agreement. It is how a change made through the
	// API is told from a change of the manifest.
	// +optional
	Revision int64 `json:"revision,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +kubebuilder:resource:shortName=arole,categories=haliphron
// +kubebuilder:printcolumn:name="Agent",type=string,JSONPath=`.spec.agent`
// +kubebuilder:printcolumn:name="Model",type=string,JSONPath=`.spec.model`
// +kubebuilder:printcolumn:name="Synced",type=string,JSONPath=`.status.conditions[?(@.type=="Synced")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Synced")].reason`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// AgentRole is a role of the installation, described by a manifest. The object's
// name is the role's name.
//
// It is read only in the controller's own namespace, and only in the one cluster
// an admin named as the role source. Whoever may write agentroles there is an
// admin as far as roles go: a role names the plugins, the image and the managed
// secrets an agent runs with.
//
// The spec is the object PUT /api/v1/roles/{name} takes. It is atomic: applied
// server-side, a manifest replaces the whole spec, so a field added through the
// API does not outlive the next apply from the repository.
type AgentRole struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +structType=atomic
	// +kubebuilder:pruning:PreserveUnknownFields
	Spec runv1.RoleSpec `json:"spec"`
	// +optional
	Status AgentRoleStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// AgentRoleList is a list of AgentRole.
type AgentRoleList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AgentRole `json:"items"`
}
