package v1

import "time"

// Materials are the parts of a lease that the controller turns into Kubernetes
// objects instead of copying into the AgentRun: the secret values, the prompt,
// the presigned bundle of object-store mode and the role config files. They
// never appear in a spec, and the key names below are the only names either
// side may use.
//
// The constants live in the shared package for the same reason the spec types
// do: the backend fills these keys and the controller reads them, and a typo
// discovered at runtime looks like "the agent silently had no git token".
const (
	// SecretKeyGitToken is a short-lived token scoped to the single repository
	// of this run. The entrypoint re-exports it under GH_TOKEN and GL_TOKEN as
	// well, because gh and glab each insist on their own name.
	SecretKeyGitToken = "git-token"
	// SecretKeyGitTokens holds a token for every scope the run clones from,
	// GitHostTokens as JSON. It is absent for a run without extraRepos whose
	// token does not expire. SecretKeyGitToken is still written beside it with
	// the working repository's token, so an image that predates this key
	// keeps working on the repository it knows about.
	//
	// Keyed by scope (GitScope): host, which is what git names when it asks
	// the credential helper, or host/owner for a token that opens one owner's
	// repositories only — the helper is asked with the path then. The helper
	// answers each scope from its own entry and every other host not at all.
	SecretKeyGitTokens = "git-tokens.json"
	// SecretKeyLLMAPIKey authenticates the agent CLI to the model provider.
	// It holds a provider API key, a Claude subscription OAuth token or a
	// Codex access token; SubscriptionTokenAgent tells them apart.
	SecretKeyLLMAPIKey = "llm-api-key"
	// SecretKeyLLMBaseURL is the root of the gateway the model key belongs
	// to, such as https://openrouter.ai/api, and is absent when the CLIs talk
	// to their own provider. NormalizeModelEndpoint defines the form.
	//
	// Not a credential, and in the Secret anyway: it travels beside the key
	// it belongs to, in the same lease and the same object, so a pod can never
	// pair a new key with an old endpoint. An Anthropic key sent to a gateway
	// is a key handed to a third party.
	SecretKeyLLMBaseURL = "llm-base-url"
	// SecretKeyMCPConfig holds the rendered MCP configuration including header
	// values, which is why it is a secret and not a ConfigMap.
	SecretKeyMCPConfig = "mcp.json"

	// SecretKeyPrompt holds the task itself, and is the one key in this Secret
	// that is not a credential.
	//
	// It is here rather than in the spec because prompts carry customer
	// context: a field in the spec would put them into
	// `kubectl get agentrun -o yaml` and into every GitOps diff. It reaches
	// the container as an environment variable through valueFrom.secretKeyRef
	// — one named key, not envFrom — so the value shows up in neither the
	// Job's spec nor `kubectl describe pod` (ADR 38).
	//
	// ADR 33 is not contradicted by that. It keeps secret *material* out of
	// the environment because the agent inherits the pod's environment and is
	// assumed able to exfiltrate whatever it can read. The prompt is the one
	// value the agent is meant to read; nothing is protected by withholding it
	// from the process whose entire purpose is to act on it.
	SecretKeyPrompt = "prompt"

	// SecretKeyPresigned holds the presigned bundle, and exists only in
	// object-store mode. Presigned URLs are bearer capabilities on someone
	// else's bucket prefix, so they belong in a Secret and never in the CR or
	// in a variable visible to `kubectl describe`. In relay mode the key is
	// absent, because the pod addresses no object store at all.
	SecretKeyPresigned = "presigned.json"

	// SecretKeyAgentEnv holds the variables a role adds to the agent's own
	// environment, as a JSON object of name to value: the role's literal env
	// and the values of the managed secrets its secretEnv names. Absent when the
	// role adds none. The pod redacts every value the container's environment
	// does not hold under the same name, which is where the literal env also is.
	//
	// The one deliberate exception to ADR 33. A plugin's MCP server that needs
	// a credential — a chat bot's token, say — can only be given one through
	// the environment of the CLI that starts it, and the agent can read that
	// environment. The role is the decision to accept that; the names that
	// would let it replace the model key or the control plane's own variables
	// are refused when the role is saved (ReservedAgentEnvName).
	SecretKeyAgentEnv = "agent-env.json"

	// SecretKeyCallbackToken authenticates the pod's completion callback and
	// its artifact uploads to the controller. Unlike every other key it is
	// minted by the controller, not the backend: without it any pod in the
	// agents namespace could post a forged completion for another run.
	SecretKeyCallbackToken = "callback-token"

	// SecretKeyInputs holds the run's input manifest, InputManifest as JSON:
	// the files a person attached to the request, which the pod fetches from
	// its controller in RuntimePhaseInputs. Absent when the run has none, which
	// is the normal case.
	//
	// Written by the controller from Lease.Inputs, not passed through from
	// Lease.Secrets. In the Secret rather than the CR because the names are
	// the customer's words — "salary-review.pdf" in `kubectl get agentrun`
	// is a leak — and so that reconciliation remembers nothing: the callback
	// endpoint checks a requested key against this copy, not against memory.
	SecretKeyInputs = "inputs.json"
)

// GitHostTokens is SecretKeyGitTokens: a scope — host[:port], as git spells it
// to a credential helper, or host[:port]/owner — to the token for that scope
// and the forge it belongs to.
//
// Not a spec type: it travels in a Secret and nothing deep-copies it.
// +kubebuilder:object:generate=false
type GitHostTokens map[string]GitHostToken

// GitHostToken is one entry of GitHostTokens. Provider is which forge CLI on
// that host the token is handed to.
//
// +kubebuilder:object:generate=false
type GitHostToken struct {
	Provider GitProvider `json:"provider,omitempty"`
	Token    string      `json:"token"`
	// ExpiresAt is set on a token minted for this run, which stops working
	// then. The pod asks the controller for a fresh one before it does
	// (CallbackPathGitCredential); a token without it never expires and is
	// never asked for.
	// +optional
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
}

// PlatformMCPServer is the name the backend gives its own MCP server in
// SecretKeyMCPConfig, the one that carries the per-run token for run_agent
// and the other orchestration tools. The image pre-approves every tool of a
// server by this name: the agent runs headless, where a tool call that needs
// approval is refused, and a role's allow list that forgot it would leave the
// agent seeing the server and refused every call. A deny still wins.
const PlatformMCPServer = "haliphron"

// ArtifactMode selects how a run's results reach durable storage. One port,
// two implementations, and nothing above the port knows which is in force —
// the callback path, the report ordering and the CompletedWithoutResult
// recovery are identical in both.
//
// +kubebuilder:validation:Enum=relay;object-store
// +kubebuilder:validation:MaxLength=16
type ArtifactMode string

const (
	// ArtifactModeRelay is the default: pod → controller → backend → a PVC on
	// the backend. No object storage anywhere, which is the point — an
	// installation should not have to stand up MinIO to run its first agent.
	ArtifactModeRelay ArtifactMode = "relay"
	// ArtifactModeObjectStore is pod → S3/MinIO directly, by presigned URL.
	// The better answer at volume, and never a requirement.
	ArtifactModeObjectStore ArtifactMode = "object-store"
)

// Artifact store layout. Fixed, and identical in both modes, because three
// components address it independently: the pod produces the objects, the
// controller stamps their run prefix in relay mode, and the backend reads the
// fallback back out. The mode changes the path the bytes take and nothing
// about what they are called.
//
// There is no prompt.txt and no state.json. Both moved into PostgreSQL — the
// prompt to runs.prompt, the checkpoint to run_attempts.completed_phases — and
// what remains here is what actually has no ceiling: outputs, logs and
// artifacts. That is what makes the object store optional: nothing on the path
// to *starting* a run touches this store any more, only the path to finishing
// one.
const (
	// StoragePrefixRun is the per-run prefix. In object-store mode presigned
	// capabilities are scoped to it; in relay mode the controller stamps it
	// from the CR, so the key is not the pod's to choose. Either way a
	// compromised pod cannot name another run's prefix.
	StoragePrefixRun = "runs/%s/"

	StorageKeyResult       = "result.md"
	StorageKeyOutput       = "output.json"
	StorageKeyCompletion   = "completion.json"
	StorageKeyAgentLog     = "logs/agent.log"
	StoragePrefixChunks    = "logs/chunks/"
	StoragePrefixArtifacts = "artifacts/"
	// StoragePrefixInputs is what a person sent with the request, written by
	// the backend at admission and never by a run: ArtifactKey refuses it.
	StoragePrefixInputs = "inputs/"
)

// URI schemes for runs.result_ref. A stored row says which store wrote it, so
// an installation that migrates from one mode to the other keeps its old runs
// readable instead of orphaning them.
const (
	SchemeFile = "file"
	SchemeS3   = "s3"
)
