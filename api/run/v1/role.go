package v1

// RoleSpec is a role: a reusable set of defaults for a run.
//
// It is one shape on three carriers — the body of PUT /api/v1/roles/{name}, the
// roles table, and the spec of an AgentRole manifest — and it lives here so that
// the manifest's schema is generated from the type the backend reads.
//
// The wire shape is deliberately close to RenderedRunSpec's own fields:
// inventing a second vocabulary for the same settings is how "the role says
// memory 4Gi and the run got 2Gi" becomes a support conversation. Keys a build
// does not understand are ignored rather than refused, by the rule the wire
// contracts follow.
//
// No field has a default marker. The API server would write a default into the
// manifest's spec, and that would read as somebody's edit of the role.
type RoleSpec struct {
	// Description says what the role is for, in words written for whoever is
	// choosing between roles. It configures nothing.
	// +optional
	Description string `json:"description,omitempty"`

	// +optional
	Agent AgentType `json:"agent,omitempty"`
	// +optional
	Model string `json:"model,omitempty"`
	// +optional
	Image string `json:"image,omitempty"`

	// +optional
	PermissionMode PermissionMode `json:"permissionMode,omitempty"`
	// +optional
	MaxTurns int32 `json:"maxTurns,omitempty"`
	// +optional
	Env []EnvVar `json:"env,omitempty"`
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	Resources Resources `json:"resources,omitempty"`
	// +optional
	MCPServers []MCPServer `json:"mcpServers,omitempty"`

	// +optional
	NodeSelector map[string]LabelValue `json:"nodeSelector,omitempty"`
	// +optional
	Tolerations []Toleration `json:"tolerations,omitempty"`

	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	ToolPolicy *ToolPolicy `json:"toolPolicy,omitempty"`

	// Environments name the prepared toolchains every run under the role
	// mounts read-only at /opt/env/<name>. Only the name is the role's: what
	// it is — a PVC, an image — is each cluster's configuration, and a run is
	// placed only on a cluster that reported all of them.
	// +optional
	Environments []string `json:"environments,omitempty"`

	// ConfigFiles are the fallback role files, by flat file name. They become
	// a ConfigMap's data keys verbatim, so a key with a separator is refused
	// when the role is saved rather than rewritten.
	// +optional
	ConfigFiles map[string]string `json:"configFiles,omitempty"`

	// ClusterSelector is stored and not applied by placement.
	// +optional
	ClusterSelector map[string]string `json:"clusterSelector,omitempty"`

	// Plugins are the marketplaces to register and the plugins to install
	// before the agent starts.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	Plugins *PluginSpec `json:"plugins,omitempty"`

	// SystemPrompt is added to the agent's system prompt — after the CLI's own
	// and after the entrypoint's instruction, never instead of them.
	// +optional
	SystemPrompt string `json:"systemPrompt,omitempty"`

	// SecretEnv adds variables to the agent's own environment from managed
	// secrets, named here and never valued. It is the role's decision to hand
	// the agent that credential; see SecretKeyAgentEnv for what it may not name.
	// +optional
	SecretEnv []SecretEnvVar `json:"secretEnv,omitempty"`

	// ModelCredential names the model key the role's runs use, instead of the
	// default key of their agent. A role that names one names its agent too.
	// +optional
	ModelCredential string `json:"modelCredential,omitempty"`

	// Session keeps the pod of the role's runs after the agent's answer, for
	// follow-up messages. Present enables it; a bound left out is its default,
	// held under the installation's limit when a run is admitted.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	Session *RoleSessionSpec `json:"session,omitempty"`

	// ReportProgress offers the role's runs the report_progress tool, with
	// which the agent says what it is doing while it works. Off when absent.
	// +optional
	ReportProgress bool `json:"reportProgress,omitempty"`

	// Delegation tells the role's agent that it may start other agents, and
	// how: a short text in front of SystemPrompt. It grants nothing, and a role
	// without it can still call run_agent. Off when absent.
	// +optional
	Delegation bool `json:"delegation,omitempty"`

	// CanStart is the roles the role's runs may start others under, its own
	// included only when named. Absent is not empty: absent takes the limit of
	// the run that started this one, or none for a run nobody's agent started;
	// empty starts nothing. A continuation of the run itself is not counted.
	// +optional
	CanStart []string `json:"canStart,omitzero"` // omitempty would drop the empty list, and say "any"
}

// SecretEnvVar is one variable of a role's secretEnv.
type SecretEnvVar struct {
	Name string `json:"name"`
	// Secret is the managed secret whose value the variable takes.
	Secret string `json:"secret"`
}

// RoleSessionSpec is a role's session block.
type RoleSessionSpec struct {
	// +optional
	IdleTimeoutSeconds int32 `json:"idleTimeoutSeconds,omitempty"`
	// +optional
	MaxLifetimeSeconds int32 `json:"maxLifetimeSeconds,omitempty"`
	// +optional
	MaxTurns int32 `json:"maxTurns,omitempty"`
}
