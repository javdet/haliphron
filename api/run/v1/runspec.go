package v1

import "fmt"

// AgentType selects the agent CLI. Each has an image of its own, and the
// variable switches authentication, MCP config rendering, the command line and
// the output parser in the entrypoint all of them share.
//
// +kubebuilder:validation:Enum=claude-code;codex;opencode;antigravity
// +kubebuilder:validation:MaxLength=32
type AgentType string

const (
	AgentClaudeCode  AgentType = "claude-code"
	AgentCodex       AgentType = "codex"
	AgentOpenCode    AgentType = "opencode"
	AgentAntigravity AgentType = "antigravity"
)

// AgentTypes is every runtime this contract defines, in the order the UI and
// the error messages list them. One list, so that the backend's admission, the
// lease's "no restriction" and the image's own check cannot disagree about
// which runtimes exist.
var AgentTypes = []AgentType{AgentClaudeCode, AgentCodex, AgentOpenCode, AgentAntigravity}

// Known reports whether a is one of AgentTypes.
func (a AgentType) Known() bool {
	for _, known := range AgentTypes {
		if a == known {
			return true
		}
	}
	return false
}

// GitProvider names the forge a repository is on: which kind of git token the
// backend issues for it and which forge CLI the token is handed to. "none" is
// a legitimate case: a run without a repository.
//
// +kubebuilder:validation:Enum=github;gitlab;none
// +kubebuilder:validation:MaxLength=16
type GitProvider string

const (
	GitProviderGitHub GitProvider = "github"
	GitProviderGitLab GitProvider = "gitlab"
	GitProviderNone   GitProvider = "none"
)

// PermissionMode is the agent CLI permission level, already reconciled with the
// policy ceiling by the backend. The controller does not recompute it.
//
// +kubebuilder:validation:Enum=default;acceptEdits;bypassPermissions;plan
// +kubebuilder:validation:MaxLength=32
type PermissionMode string

// MoneyUSD is a decimal string. Money is never a float64 here, and never a
// Kubernetes Quantity either: Quantity would round 0.4231 into a form nobody
// expects to see in a bill.
//
// +kubebuilder:validation:Pattern=`^-?[0-9]{1,12}(\.[0-9]{1,6})?$`
// +kubebuilder:validation:MaxLength=32
type MoneyUSD string

// ULID is the identifier shared with the backend's runs.id. Uppercase Crockford
// base32 on the wire; lowercased when it becomes a Kubernetes object name,
// which is lossless because the alphabet is case-insensitive.
//
// +kubebuilder:validation:Pattern=`^[0-9A-HJKMNP-TV-Z]{26}$`
// +kubebuilder:validation:MaxLength=26
type ULID string

// ObjectRef points at an object in the artifact store. Content never travels
// through these contracts; only the pointer does.
//
// There is deliberately no bucket. Which store holds the object is the
// installation's business — a PVC on the backend in relay mode, S3 in
// object-store mode — and the pod is told neither. A pod that never learns a
// bucket name cannot leak one, and a key that means the same thing in both
// modes is what lets the mode stay invisible above the ArtifactStore port.
type ObjectRef struct {
	// Key is relative to nothing: it is the full key under the layout in
	// section 9.2, runs/{runID}/result.md and so on.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	Key string `json:"key"`
	// +optional
	// +kubebuilder:validation:Minimum=0
	SizeBytes int64 `json:"sizeBytes,omitempty"`
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-f0-9]{64}$`
	// +kubebuilder:validation:MaxLength=64
	SHA256 string `json:"sha256,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=128
	ContentType string `json:"contentType,omitempty"`

	// Uploaded is what the backend checks before believing a ref. In relay
	// mode it is the controller's acknowledgement that the bytes reached a
	// disk that is not the pod's; in object-store mode it is the pod's own
	// PUT. A ref without it names a key nothing was ever written to.
	// +optional
	Uploaded bool `json:"uploaded,omitempty"`
}

// RenderedRunSpec is one run, fully resolved: role applied, policy intersected,
// nothing left that would require a call back to the
// backend to interpret (principle P4).
//
// The same value travels as Lease.spec over the Cluster API and as the body of
// AgentRunSpec in the CRD. That is the whole point: one schema on two carriers,
// so the two contracts stay synchronised by construction.
//
// What is deliberately not here: secrets, the prompt text, the presigned bundle
// of object-store mode and the role config files. Those are materials — the
// controller turns them into a Secret and a ConfigMap — and they travel beside
// the spec in the lease, never inside it. The rule is mechanical: if
// `kubectl get agentrun -o yaml` must not show it, it is not a spec field.
type RenderedRunSpec struct {
	Agent AgentType `json:"agent"`

	// PromptSHA256 is the digest of the prompt as the backend admitted it.
	// The prompt text itself is not here and is not anywhere else in this
	// type: it lives in runs.prompt in PostgreSQL, travels beside the spec in
	// the lease, and reaches the pod as an environment variable sourced from
	// the per-run Secret (ADR 30, 38).
	//
	// Leaving a field for it here would put customer prompts into
	// `kubectl get agentrun -o yaml` and into every GitOps diff. The digest is
	// enough to reason about which task a CR describes, and it is what the
	// entrypoint verifies before it calls a model — a run that executes
	// something other than what was admitted is worse than one that does not
	// start.
	// +kubebuilder:validation:Pattern=`^[a-f0-9]{64}$`
	// +kubebuilder:validation:MaxLength=64
	PromptSHA256 string `json:"promptSHA256"`

	// Model is a provider-qualified identifier, e.g. anthropic/claude-opus-5.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Model string `json:"model"`

	// Role is the platform-level role name. Informational for the controller;
	// the role has already been resolved into runtime, toolPolicy and the role
	// config files.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Role string `json:"role,omitempty"`

	// Image should be pinned by digest: reproducing attempt 2 matters more
	// than the convenience of a moving tag.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Image string `json:"image"`

	// +optional
	// +kubebuilder:validation:Enum=Always;IfNotPresent
	ImagePullPolicy string `json:"imagePullPolicy,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=253
	ImagePullSecrets []string `json:"imagePullSecrets,omitempty"`

	Repo RepoSpec `json:"repo"`

	// ExtraRepos are cloned beside the workspace, under MountRepos/<path>,
	// before the agent starts. Repo stays the working repository; these are
	// the others the task spans. Submodules and LFS are Repo's and apply to
	// all of them. What happens to a change in any of them — a branch, a
	// commit, a pull request — is the agent's to decide, as in Repo.
	//
	// A list beside Repo rather than Repo turned into a list: the field is
	// additive, so every stored spec and every existing CR stays valid, and
	// everything that describes "the run's repository" keeps describing the
	// same one. MaxItems is the schema's ceiling; the limit in force is the
	// installation's, set in the UI and never above it.
	// +optional
	// +kubebuilder:validation:MaxItems=31
	ExtraRepos []ExtraRepoSpec `json:"extraRepos,omitempty"`

	Runtime RuntimeSpec `json:"runtime"`

	// Session keeps the pod after the agent's first answer, for follow-up
	// messages (agent runtime contract §14a). Absent, the run is one-shot.
	// A controller that does not declare the sessions feature is never leased
	// a run with one.
	// +optional
	Session *SessionSpec `json:"session,omitempty"`

	// +optional
	ToolPolicy *ToolPolicy `json:"toolPolicy,omitempty"`
	// +optional
	Budget *BudgetSpec `json:"budget,omitempty"`
	// +optional
	Retry *RetrySpec `json:"retry,omitempty"`
	// +optional
	Observability *ObservabilitySpec `json:"observability,omitempty"`

	// TTLSecondsAfterFinished is how long the AgentRun survives its terminal
	// phase. The owned Job, pod, Secret and ConfigMap go with it.
	// +optional
	// +kubebuilder:default=86400
	// +kubebuilder:validation:Minimum=0
	TTLSecondsAfterFinished *int32 `json:"ttlSecondsAfterFinished,omitempty"`
}

// RepoSpec describes the repository the agent works in. An empty URL means a
// run without a repository, which is legal.
type RepoSpec struct {
	// +optional
	// +kubebuilder:validation:MaxLength=2048
	URL string `json:"url,omitempty"`
	// +optional
	Provider GitProvider `json:"provider,omitempty"`
	// +optional
	// +kubebuilder:default=main
	// +kubebuilder:validation:MaxLength=255
	BaseBranch string `json:"baseBranch,omitempty"`

	// CloneDepth 0 means a full clone.
	// +optional
	// +kubebuilder:validation:Minimum=0
	CloneDepth int32 `json:"cloneDepth,omitempty"`
	// +optional
	Submodules bool `json:"submodules,omitempty"`
	// +optional
	LFS bool `json:"lfs,omitempty"`
}

// MaxExtraRepos is the schema's ceiling on RenderedRunSpec.ExtraRepos: 32
// repositories with the working one. The installation's own limit is set in the
// UI, defaults lower and can never be raised above this.
const MaxExtraRepos = 31

// ExtraRepoSpec is one repository a run works in beside the working one.
//
// The same value reaches the pod as one element of the JSON in EnvExtraRepos,
// which is why it carries no secret: the token for its host travels in
// SecretKeyGitTokens, like the working repository's.
type ExtraRepoSpec struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	URL string `json:"url"`
	// +optional
	Provider GitProvider `json:"provider,omitempty"`
	// BaseBranch empty is the remote's default branch, origin/HEAD.
	// +optional
	// +kubebuilder:validation:MaxLength=255
	BaseBranch string `json:"baseBranch,omitempty"`
	// Path is the directory under MountRepos the repository is cloned into,
	// unique within the run. ExtraRepoPath is the rule both sides apply.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`
	Path string `json:"path"`
	// CloneDepth 0 means a full clone. Admission renders 1 unless the request
	// asked otherwise: ten full clones are what fills ephemeral storage.
	// +optional
	// +kubebuilder:validation:Minimum=0
	CloneDepth int32 `json:"cloneDepth,omitempty"`
}

// ExtraRepoPath checks a directory name for MountRepos. Refused, never
// sanitised, by the rule artifact keys follow: a name one side repairs and the
// other does not is a repository cloned somewhere the other side does not
// look. "." and ".." start with a dot, which the pattern does not allow, and a
// slash is not in its alphabet.
func ExtraRepoPath(name string) error {
	if len(name) == 0 || len(name) > 64 {
		return fmt.Errorf("repository name %q must be 1 to 64 characters", name)
	}
	for i, c := range name {
		alnum := c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
		if i == 0 && !alnum {
			return fmt.Errorf("repository name %q must start with a letter or a digit", name)
		}
		if !alnum && c != '.' && c != '_' && c != '-' {
			return fmt.Errorf("repository name %q may contain only letters, digits, '.', '_' and '-'", name)
		}
	}
	return nil
}

// RuntimeSpec is everything that shapes the pod.
type RuntimeSpec struct {
	// TimeoutSeconds is the agent's own budget, enforced by the entrypoint,
	// which exits 11 when it is exceeded. The Job's activeDeadlineSeconds is
	// derived from it as a backstop and is deliberately larger, so that a
	// normal timeout still gets to upload its partial result.
	// +kubebuilder:default=3600
	// +kubebuilder:validation:Minimum=60
	// +kubebuilder:validation:Maximum=86400
	TimeoutSeconds int32 `json:"timeoutSeconds"`

	// +optional
	// +kubebuilder:validation:Minimum=1
	MaxTurns int32 `json:"maxTurns,omitempty"`
	// +optional
	PermissionMode PermissionMode `json:"permissionMode,omitempty"`

	// Env carries non-secret variables only. Secrets arrive through envFrom on
	// the per-run Secret, which is why this list is safe to read with
	// `kubectl get agentrun`.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	Env []EnvVar `json:"env,omitempty"`

	// +optional
	Resources Resources `json:"resources,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxProperties=16
	NodeSelector map[string]LabelValue `json:"nodeSelector,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxItems=16
	Tolerations []Toleration `json:"tolerations,omitempty"`

	// MCPServers are rendered server descriptions. Headers carrying tokens are
	// not here; they live in the mcp.json key of the per-run Secret.
	// +optional
	// +kubebuilder:validation:MaxItems=32
	MCPServers []MCPServer `json:"mcpServers,omitempty"`

	// Environments are prepared toolchains the role asked for: each is
	// mounted read-only at MountEnvironments/<name>, and its bin directory is
	// appended to the agent's PATH. Only the name travels. Where an
	// environment comes from — a PersistentVolumeClaim, an image volume — is
	// the cluster's own fact, named in the controller's configuration, so the
	// same role runs on clusters with different storage and the control plane
	// can never ask for a volume the operator did not list.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=8
	Environments []EnvironmentRef `json:"environments,omitempty"`
}

// MaxEnvironments is the schema's ceiling on RuntimeSpec.Environments.
const MaxEnvironments = 8

// EnvironmentRef names one environment. A struct rather than a string so a
// later field — an optional mount, say — does not change the list's type.
type EnvironmentRef struct {
	// Name is the directory under MountEnvironments as well as the key into
	// the cluster's catalogue. EnvironmentName is the rule every side applies.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9][a-z0-9._-]{0,62}$`
	Name string `json:"name"`
}

// EnvironmentNames lists the names of refs, in order.
func EnvironmentNames(refs []EnvironmentRef) []string {
	if len(refs) == 0 {
		return nil
	}
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = r.Name
	}
	return out
}

// EnvironmentName checks an environment name. Refused, never sanitised, by the
// rule artifact keys follow: the name is a directory under MountEnvironments
// and a key in the cluster's catalogue, and a name one side repairs and the
// other does not is a toolchain mounted where the agent is not told to look.
// Lower case only, so two names cannot differ only by case on one side and
// collide on the other; "." and ".." start with a dot, which is not allowed,
// and a slash is not in the alphabet.
func EnvironmentName(name string) error {
	if len(name) == 0 || len(name) > 63 {
		return fmt.Errorf("environment name %q must be 1 to 63 characters", name)
	}
	for i, c := range name {
		alnum := c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
		if i == 0 && !alnum {
			return fmt.Errorf("environment name %q must start with a lower-case letter or a digit", name)
		}
		if !alnum && c != '.' && c != '_' && c != '-' {
			return fmt.Errorf("environment name %q may contain only lower-case letters, digits, '.', '_' and '-'", name)
		}
	}
	return nil
}

// ValidateEnvironments checks a list of names: each well formed, none
// repeated, no more than MaxEnvironments. It returns the index of the first
// offending entry, or -1 when the problem is the length.
func ValidateEnvironments(names []string) (int, error) {
	if len(names) > MaxEnvironments {
		return -1, fmt.Errorf("%d environments is over the limit of %d", len(names), MaxEnvironments)
	}
	seen := make(map[string]bool, len(names))
	for i, n := range names {
		if err := EnvironmentName(n); err != nil {
			return i, err
		}
		if seen[n] {
			return i, fmt.Errorf("environment %q is listed twice", n)
		}
		seen[n] = true
	}
	return -1, nil
}

type EnvVar struct {
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]*$`
	// +kubebuilder:validation:MaxLength=128
	Name string `json:"name"`
	// +kubebuilder:validation:MaxLength=4096
	Value string `json:"value"`
}

// Resources are container limits, and optionally lower requests. A resource
// whose request is not stated is requested at its limit, so a spec that states
// no requests at all puts the pod in the Guaranteed QoS class: an agent evicted
// halfway through under node pressure costs an hour of work and a second LLM
// bill. Stating a lower request is the role's explicit choice of Burstable —
// denser packing, paid for with the eviction risk.
//
// The values are Kubernetes quantity strings, kept as strings so that this
// package stays free of apimachinery. The controller parses them; a malformed
// value is a config failure, reported before the Job is created.
type Resources struct {
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?(m)?$`
	// +kubebuilder:validation:MaxLength=32
	CPU string `json:"cpu,omitempty"`
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?(Ki|Mi|Gi|Ti|k|M|G|T)?$`
	// +kubebuilder:validation:MaxLength=32
	Memory string `json:"memory,omitempty"`

	// EphemeralStorage is not decorative. A clone plus dependencies plus logs
	// fills the node's disk, and an unbounded agent pod shows up as random
	// other pods being evicted.
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?(Ki|Mi|Gi|Ti|k|M|G|T)?$`
	// +kubebuilder:validation:MaxLength=32
	EphemeralStorage string `json:"ephemeralStorage,omitempty"`

	// Requests are what the scheduler reserves, where they should be less
	// than the limits above. A request may not exceed its limit; the
	// controller refuses the spec rather than raising the limit to match.
	// +optional
	Requests *ResourceRequests `json:"requests,omitempty"`
}

// ResourceRequests are container requests, as Kubernetes quantity strings. An
// empty field means "request the limit", not "request nothing".
type ResourceRequests struct {
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?(m)?$`
	// +kubebuilder:validation:MaxLength=32
	CPU string `json:"cpu,omitempty"`
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?(Ki|Mi|Gi|Ti|k|M|G|T)?$`
	// +kubebuilder:validation:MaxLength=32
	Memory string `json:"memory,omitempty"`
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?(Ki|Mi|Gi|Ti|k|M|G|T)?$`
	// +kubebuilder:validation:MaxLength=32
	EphemeralStorage string `json:"ephemeralStorage,omitempty"`
}

// Toleration mirrors the Kubernetes toleration rather than importing it: k8s.io/api
// is a large dependency to hand the backend for five fields, and an explicit
// struct keeps the CRD schema structural instead of preserve-unknown-fields.
type Toleration struct {
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Key string `json:"key,omitempty"`
	// +optional
	// +kubebuilder:validation:Enum=Exists;Equal
	// +kubebuilder:validation:MaxLength=16
	Operator string `json:"operator,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Value string `json:"value,omitempty"`
	// +optional
	// +kubebuilder:validation:Enum=NoSchedule;PreferNoSchedule;NoExecute
	// +kubebuilder:validation:MaxLength=32
	Effect string `json:"effect,omitempty"`
	// +optional
	TolerationSeconds *int64 `json:"tolerationSeconds,omitempty"`
}

type MCPServer struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Name string `json:"name"`
	// +kubebuilder:validation:Enum=stdio;http;sse
	// +kubebuilder:validation:MaxLength=16
	Transport string `json:"transport"`
	// +optional
	// +kubebuilder:validation:MaxLength=2048
	URL string `json:"url,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=512
	Command string `json:"command,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=1024
	Args []string `json:"args,omitempty"`
}

// ToolPolicy is already intersected with the policy ceiling. The controller
// passes it through and never recomputes it.
type ToolPolicy struct {
	// +optional
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MaxLength=256
	Allow []string `json:"allow,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MaxLength=256
	Deny []string `json:"deny,omitempty"`
}

type BudgetSpec struct {
	// +optional
	MaxCostUSD MoneyUSD `json:"maxCostUSD,omitempty"`
}

type RetrySpec struct {
	// MaxInfraRetries is how many extra attempts the controller starts on its
	// own, without asking the backend. Only infra and git classes are retried,
	// and the retry is idempotent thanks to the attempt checkpoint of section
	// 9.3 — the phases the previous attempt got through, replayed into the next
	// Job as HALIPHRON_COMPLETED_PHASES. A run that already finished the agent
	// phase resumes after it, and does not pay for the model twice.
	// +optional
	// +kubebuilder:default=3
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=10
	MaxInfraRetries *int32 `json:"maxInfraRetries,omitempty"`
}

type ObservabilitySpec struct {
	// +optional
	// +kubebuilder:validation:MaxLength=2048
	OTLPEndpoint string `json:"otlpEndpoint,omitempty"`
	// Traceparent is the W3C parent context: workflow instance to step to attempt.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Traceparent string `json:"traceparent,omitempty"`
	// +optional
	// +kubebuilder:default=5
	// +kubebuilder:validation:Minimum=1
	LogChunkIntervalSeconds *int32 `json:"logChunkIntervalSeconds,omitempty"`
}

// Usage is what the run cost. Every field is self-declared by the pod, which is
// the least trusted component in the system: a compromised agent can understate
// its spend. The backend cross-checks durationMs against the Job duration
// observed by the controller and audits the difference; the real fix is
// metering at an LLM proxy, which is out of scope for v1.
type Usage struct {
	// +optional
	DurationMs int64 `json:"durationMs,omitempty"`
	// +optional
	NumTurns int32 `json:"numTurns,omitempty"`
	// +optional
	TotalCostUSD MoneyUSD `json:"totalCostUSD,omitempty"`
	// +optional
	InputTokens int64 `json:"inputTokens,omitempty"`
	// +optional
	OutputTokens int64 `json:"outputTokens,omitempty"`
	// +optional
	CacheReadTokens int64 `json:"cacheReadTokens,omitempty"`
	// +optional
	CacheWriteTokens int64 `json:"cacheWriteTokens,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=256
	SessionID string `json:"sessionID,omitempty"`
	// RateLimits is how much of a model subscription's allowance was used at
	// the agent's last model call, one entry per window. Empty for a key billed
	// per token, and for a CLI that does not say.
	// +optional
	// +kubebuilder:validation:MaxItems=8
	RateLimits []RateLimit `json:"rateLimits,omitempty"`
}

// LabelValue is a Kubernetes label value. It is a named type only so that the
// schema can bound it: an unbounded map is the one shape whose comparison cost
// the API server cannot estimate, and the immutability rule on the spec is
// priced against exactly that estimate.
//
// +kubebuilder:validation:MaxLength=63
// +kubebuilder:validation:Pattern=`^(|[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?)$`
type LabelValue string
