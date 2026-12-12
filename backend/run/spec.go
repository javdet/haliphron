package run

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Admission: turning a request into a RenderedRunSpec.
//
// The spec is rendered once and handed out byte-for-byte on every lease
// afterwards, including a lease to a different cluster after a reassignment.
// Re-rendering between attempts would let an edited role change what attempt 2
// executes, and attempt 2 would stop being a replay of attempt 1 — the property
// the CRD spends a CEL immutability rule on and the image spends a digest pin
// on. The store enforces it with a trigger; this is the code that must
// therefore get it right the first time.

// SubmitRequest is one admitted run, in the terms a caller uses. The REST body
// and the MCP tool arguments both decode into this, which is what keeps them
// from being two policies.
type SubmitRequest struct {
	Prompt string

	Agent runv1.AgentType
	Model string
	Role  string

	RepoURL      string
	BaseBranch   string
	TargetBranch string
	CreatePR     *bool

	// ExtraRepos are the repositories after the first of a request's repos:
	// cloned beside the working one and changed, pushed and proposed like it.
	// RepoURL and BaseBranch are the first. SetRepos is how a transport fills
	// the three from one list, so REST and MCP cannot split it differently.
	ExtraRepos []RepoRequest

	TimeoutSeconds int32
	MaxCostUSD     runv1.MoneyUSD
	MaxTurns       int32
	Priority       int32

	// Session narrows the role's session, or turns it off with Off. Nil is
	// the role's as it stands; a request cannot open a session its role does
	// not keep (session.go).
	Session *SessionRequest

	// ParentRunID and Depth are set when the caller is an agent holding a
	// per-run MCP token. They are what make a child run accountable: bound to
	// its parent, checked against the depth limit, charged to the right budget.
	ParentRunID runv1.ULID
	Depth       int16

	CreatedBy  string
	CreatedVia string

	// AllowedRoles is the role limit of the caller admitting the run, nil
	// for none. Admission refuses a Role it does not reach, a run without a
	// role included, and a root run records it as its own limit; a child
	// records its parent's instead, whatever this says. A transport sets it
	// from the caller's token, and nothing stores it in a template.
	AllowedRoles []string

	// Inputs are files sent with the request — today the files attached to a
	// chat message — that the agent finds under runv1.DirInputs. Admission
	// checks them against the installation's caps, sniffs their type, stores
	// them under the run's prefix and writes the manifest in the run's insert.
	Inputs []InputFile
}

// RepoRequest is one repository of a request's repos list, in the caller's
// terms.
type RepoRequest struct {
	URL        string
	BaseBranch string
	// Name is the directory under runv1.MountRepos. Empty is the URL's
	// basename, made unique within the run.
	Name string
	// Depth nil is a shallow clone of depth 1; zero is a full clone.
	Depth *int32
}

// SetRepos fills RepoURL, BaseBranch and ExtraRepos from a request's repos
// list. repos[0] is the working repository, the one a single repo names, and
// takes neither a name nor a depth: it is always /workspace and is cloned the
// way a single repository always was.
func (r *SubmitRequest) SetRepos(repos []RepoRequest) error {
	if len(repos) == 0 {
		return nil
	}
	switch {
	case r.RepoURL != "":
		return invalid("repos", "give repo or repos, not both; repos[0] is the working repository")
	case r.BaseBranch != "":
		return invalid("base_branch", "with repos, the working repository's base branch is repos[0].base_branch")
	case repos[0].Name != "":
		return invalid("repos[0].name", "the first repository is the working directory, %s, and takes no name",
			runv1.MountWorkspace)
	case repos[0].Depth != nil:
		return invalid("repos[0].depth", "the first repository is cloned in full; depth applies to the others")
	case strings.TrimSpace(repos[0].URL) == "":
		return invalid("repos[0].url", "a repository needs a url")
	}
	r.RepoURL = strings.TrimSpace(repos[0].URL)
	r.BaseBranch = repos[0].BaseBranch
	r.ExtraRepos = append([]RepoRequest(nil), repos[1:]...)
	return nil
}

// Repos is the inverse of SetRepos: the request's repositories as one list,
// working repository first, or nil for a request with at most one. A request
// with only RepoURL is left to say it the way it always did.
func (r SubmitRequest) Repos() []RepoRequest {
	if len(r.ExtraRepos) == 0 {
		return nil
	}
	out := []RepoRequest{{URL: r.RepoURL, BaseBranch: r.BaseBranch}}
	return append(out, r.ExtraRepos...)
}

// ExtraReposOf turns a rendered spec's extraRepos back into the requests that
// would render them again, for a run admitted on behalf of another — a
// deferred continuation — which must work in the same repositories.
func ExtraReposOf(spec []runv1.ExtraRepoSpec) []RepoRequest {
	if len(spec) == 0 {
		return nil
	}
	out := make([]RepoRequest, len(spec))
	for i, e := range spec {
		depth := e.CloneDepth
		out[i] = RepoRequest{URL: e.URL, BaseBranch: e.BaseBranch, Name: e.Path, Depth: &depth}
	}
	return out
}

// InputFile is one file sent with a request, as admission receives it. Its
// type is not here on purpose: admission sniffs it from the bytes, and a type
// the sender declared is not believed.
type InputFile struct {
	// Name is what the person called the file. Display only.
	Name string
	Body []byte
	// SourceMessageID is the chat message the file was attached to.
	SourceMessageID string
}

// Defaults are the installation-wide values admission fills in. They live in
// configuration rather than in the request because a caller that has to name
// an image digest to start a run is a caller that pins an old image forever.
type Defaults struct {
	Image           string
	ImagePullPolicy string
	Model           string
	Agent           runv1.AgentType
	TimeoutSeconds  int32
	TTLSeconds      int32
	MaxInfraRetries int32

	// ToolPolicyCeiling is intersected with the role's policy. A deny here
	// cannot be lifted by a role, which is what makes it a ceiling rather than
	// a default.
	ToolPolicyCeiling *runv1.ToolPolicy

	OTLPEndpoint            string
	LogChunkIntervalSeconds int32

	// NodeSelector and Tolerations place the agent pods for every run whose
	// role does not place them itself. They are installation-wide because the
	// node group that may run untrusted code is a property of the cluster
	// fleet, not of a request — and a caller that has to name a node label to
	// start a run is a caller that pins a node pool forever.
	NodeSelector map[string]runv1.LabelValue
	Tolerations  []runv1.Toleration

	MaxPromptBytes int
	MaxDepth       int16
	MaxChildren    int32

	// MaxRepos is how many repositories a run may name, the working one
	// included. It is not configuration: admission reads it from the store on
	// every request, where the UI saves it, and sets it on its copy of the
	// defaults. Zero is DefaultMaxRepos.
	MaxRepos int

	// Session is the installation's limits on sessions. Zero fields are
	// SessionLimits.WithDefaults'.
	Session SessionLimits
}

// RepoLimit is the repository limit in force, with zero meaning the default.
func (d Defaults) RepoLimit() int {
	if d.MaxRepos <= 0 {
		return DefaultMaxRepos
	}
	return d.MaxRepos
}

// ChildLimit is the fan-out ceiling in force, with zero meaning the built-in
// one. It is resolved here rather than at each call site so that admission and
// the message a refused agent reads cannot name two different numbers.
func (d Defaults) ChildLimit() int32 {
	if d.MaxChildren <= 0 {
		return MaxChildren
	}
	return d.MaxChildren
}

// TooManyChildren is the refusal a run gets once it has spent its fan-out
// budget. The limit is named in the message because the caller is usually a
// model, and a refusal it cannot interpret is one it will simply retry.
func TooManyChildren(parent runv1.ULID, limit int32) error {
	return invalid("parent_run_id",
		"run %s has already started %d child runs, which is the limit", parent, limit)
}

// Role is a role as admission uses it: the runtime shape it implies, the
// policy it asks for, and the files that become a ConfigMap in the cluster.
//
// It is the parsed form of roles.spec, which is stored whole as jsonb because
// it is a product object whose shape changes with the product. Admission reads
// the parts it understands and ignores the rest, by the same compatibility rule
// the wire contracts follow.
type Role struct {
	Name string

	Agent runv1.AgentType
	Model string
	Image string

	PermissionMode runv1.PermissionMode
	MaxTurns       int32
	Env            []runv1.EnvVar
	Resources      runv1.Resources
	MCPServers     []runv1.MCPServer
	NodeSelector   map[string]runv1.LabelValue
	Tolerations    []runv1.Toleration

	// Environments are the names of the prepared toolchains the role's runs
	// mount. Spec, not material: the name is all that travels, and the cluster
	// decides what it is.
	Environments []string

	ToolPolicy *runv1.ToolPolicy

	// Session, when set, keeps the pod of the role's runs for follow-up
	// messages (session.go). Spec, rendered into spec.session at admission.
	Session *RoleSession

	// ConfigFiles become the per-run ConfigMap, keyed by the filename mounted
	// into /haliphron/role/. They travel beside the spec in the lease and never
	// inside it: whatever the controller materialises is not a spec field.
	ConfigFiles map[string]string

	// ClusterSelector restricts placement to clusters carrying these labels.
	ClusterSelector map[string]string

	// Plugins are the role's marketplaces and the plugins to enable. Like
	// ConfigFiles they are material rather than spec: they become a key of the
	// per-run ConfigMap and never appear in the CR.
	Plugins *runv1.PluginSpec

	// SystemPrompt is appended to the agent's system prompt, after the CLI's
	// own and the entrypoint's instruction; it replaces neither. Material, like
	// Plugins: it becomes the RoleConfigKeySystemPrompt key of the per-run
	// ConfigMap and never appears in the CR.
	SystemPrompt string

	// ModelCredential names the model key the role's runs use instead of their
	// agent's default. Material: only the backend reads it, at admission, and
	// the key's value reaches the pod as llm-api-key like any other.
	ModelCredential string

	// SecretEnv are variables for the agent's own environment whose values are
	// managed secrets, resolved at lease time into the SecretKeyAgentEnv key of
	// the per-run Secret. Material: neither the names' values nor the secrets'
	// names appear in the CR.
	SecretEnv []SecretEnvVar
}

// SecretEnvVar is one variable of a role's secretEnv.
type SecretEnvVar struct {
	Name string `json:"name"`
	// Secret is the managed secret whose value the variable takes.
	Secret string `json:"secret"`
}

var (
	moneyPattern = regexp.MustCompile(`^[0-9]{1,12}(\.[0-9]{1,6})?$`)
	// Branch names are generated, never taken from the request when absent,
	// but a caller may name one and this is the shape git will accept without
	// argument.
	branchPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,254}$`)
)

// Limits the contract and the schema already state, restated where admission
// can refuse a request instead of the database refusing a write.
const (
	MinTimeoutSeconds = 60
	MaxTimeoutSeconds = 86400
	MaxDepth          = 8

	// MaxChildren is how many child runs one run may start over its whole
	// lifetime, and it is the breadth half of a limit whose depth half is
	// MaxDepth.
	//
	// Depth alone does not bound the tree. An agent holding a per-run token
	// can call run_agent in a loop, and each child can do the same, so the
	// work a single submitted run can create is breadth to the power of depth
	// — unbounded in practice long before the depth ceiling is reached. The
	// pod runs model-generated commands in a repository that may carry prompt
	// injection, so "the agent would not do that" is not a limit.
	//
	// It counts children ever started, not children still running. A ceiling
	// on concurrent children would be no ceiling at all: start ten, wait, start
	// ten more, forever.
	MaxChildren = 10

	// MaxPromptBytes is 512 KiB, and the number is not arbitrary.
	//
	// The prompt reaches the pod as an environment variable sourced from the
	// per-run Secret, and a Secret is hard-capped at 1 MiB across all of its
	// keys together — this one also carries the git token, the model key and
	// mcp.json. The ceiling is stated here so that a caller gets a 413 naming
	// the limit at admission, rather than a failed Secret create on a run that
	// was already accepted, minutes later, in a cluster.
	//
	// It is a real constraint and it is paid deliberately. A workflow step
	// whose accumulated context outgrows it is a genuine case; the answer is to
	// summarise upstream output into the step's input rather than to grow the
	// envelope, and the alternative — an object in a bucket, as before — bought
	// the missing headroom at the price of making an object store a
	// prerequisite for starting any run at all.
	MaxPromptBytes = 512 << 10

	// DefaultMaxRepos is how many repositories a run may name, the working
	// one included, until an operator saves another number in the UI.
	DefaultMaxRepos = 10
	// MaxReposCeiling is the most that may be saved: the working repository
	// plus runv1.MaxExtraRepos, the CRD's own ceiling. A limit above it would
	// admit runs the cluster's API server refuses.
	MaxReposCeiling = runv1.MaxExtraRepos + 1

	// DefaultExtraCloneDepth is the depth of an extra repository's clone when
	// the request names none. Shallow, because ten full clones are what fills
	// a pod's ephemeral storage; pushing a new branch from a shallow clone to
	// the remote it came from works, because the remote has the base.
	DefaultExtraCloneDepth = 1
)

// PromptTooLargeError is a prompt over the ceiling.
//
// Separate from InvalidRequestError because the answer is a different status:
// a 413 says the request was well formed and too big, which is the one refusal
// here a caller can act on mechanically, by summarising and trying again. A 422
// invites them to look for a typo.
type PromptTooLargeError struct {
	Size  int
	Limit int
}

func (e *PromptTooLargeError) Error() string {
	return fmt.Sprintf("prompt: %d bytes exceeds the limit of %d", e.Size, e.Limit)
}

// TargetBranch is the branch name for a run, derived from its identifier.
//
// Generated rather than invented by the agent, and that is a correctness
// decision rather than a naming one: a name the agent chooses is a different
// name on the second attempt, so the retry pushes a second branch and opens a
// second pull request instead of updating the first. Determinism here is half
// of what makes a retry idempotent; create-or-update on the PR is the other.
func TargetBranch(id runv1.ULID) string {
	return "haliphron/run-" + strings.ToLower(string(id))
}

// Render validates a request and produces the spec that will be stored, leased
// and materialised.
func Render(id runv1.ULID, req SubmitRequest, role *Role, def Defaults) (runv1.RenderedRunSpec, error) {
	if err := validate(req, def); err != nil {
		return runv1.RenderedRunSpec{}, err
	}

	spec := runv1.RenderedRunSpec{
		Agent:           pickAgent(req, role, def),
		Model:           pickModel(req, role, def),
		Role:            req.Role,
		Image:           pickImage(role, def),
		ImagePullPolicy: def.ImagePullPolicy,
		// PromptSHA256 is filled in by the caller, which is where the prompt
		// itself is: this function renders the shape of the run, and the digest
		// is a fact about the request it was rendered from.
		Repo:       renderRepo(id, req),
		ExtraRepos: renderExtraRepos(req),
		Runtime:    renderRuntime(req, role, def),
	}

	session, err := renderSession(req, role, def)
	if err != nil {
		return runv1.RenderedRunSpec{}, err
	}
	spec.Session = session

	if policy := intersect(def.ToolPolicyCeiling, roleToolPolicy(role)); policy != nil {
		spec.ToolPolicy = policy
	}
	if req.MaxCostUSD != "" {
		spec.Budget = &runv1.BudgetSpec{MaxCostUSD: req.MaxCostUSD}
	}
	// Always rendered, zero included: an absent field is the CRD's default of
	// three, so "no retries" left out would quietly become three of them.
	retries := def.MaxInfraRetries
	spec.Retry = &runv1.RetrySpec{MaxInfraRetries: &retries}
	if def.OTLPEndpoint != "" || def.LogChunkIntervalSeconds > 0 {
		obs := &runv1.ObservabilitySpec{OTLPEndpoint: def.OTLPEndpoint}
		if def.LogChunkIntervalSeconds > 0 {
			interval := def.LogChunkIntervalSeconds
			obs.LogChunkIntervalSeconds = &interval
		}
		spec.Observability = obs
	}
	if def.TTLSeconds > 0 {
		ttl := def.TTLSeconds
		spec.TTLSecondsAfterFinished = &ttl
	}
	return spec, nil
}

// InvalidRequestError is a request admission refused. It is a distinct type so
// that the REST layer answers 422 and the MCP layer answers a tool error
// without either of them inspecting strings.
type InvalidRequestError struct {
	Field  string
	Detail string
}

func (e *InvalidRequestError) Error() string { return e.Field + ": " + e.Detail }

func invalid(field, format string, args ...any) error {
	return &InvalidRequestError{Field: field, Detail: fmt.Sprintf(format, args...)}
}

func validate(req SubmitRequest, def Defaults) error {
	maxPrompt := def.MaxPromptBytes
	if maxPrompt <= 0 {
		maxPrompt = MaxPromptBytes
	}
	maxDepth := def.MaxDepth
	if maxDepth <= 0 {
		maxDepth = MaxDepth
	}

	switch {
	case strings.TrimSpace(req.Prompt) == "":
		return invalid("prompt", "a run without a prompt has no task")
	case len(req.Prompt) > maxPrompt:
		return &PromptTooLargeError{Size: len(req.Prompt), Limit: maxPrompt}
	}

	if req.Agent != "" && !req.Agent.Known() {
		return invalid("agent", "%q is not a known runtime", req.Agent)
	}
	if req.TimeoutSeconds != 0 && (req.TimeoutSeconds < MinTimeoutSeconds || req.TimeoutSeconds > MaxTimeoutSeconds) {
		return invalid("timeout_seconds", "must be between %d and %d", MinTimeoutSeconds, MaxTimeoutSeconds)
	}
	if req.MaxCostUSD != "" && !moneyPattern.MatchString(string(req.MaxCostUSD)) {
		// The store refuses a negative cost outright; refusing it here is the
		// difference between a 422 naming the field and a 500 naming a domain.
		return invalid("max_cost_usd", "must be a non-negative decimal with at most 6 fractional digits")
	}
	for field, branch := range map[string]string{
		"base_branch": req.BaseBranch, "target_branch": req.TargetBranch,
	} {
		if branch != "" && !branchPattern.MatchString(branch) {
			return invalid(field, "%q is not a usable git branch name", branch)
		}
	}
	if req.RepoURL != "" && len(req.RepoURL) > 2048 {
		return invalid("repo", "url exceeds 2048 characters")
	}
	if req.RepoURL != "" {
		if err := checkRepoURL("repo", req.RepoURL, false); err != nil {
			return err
		}
	}
	if req.RepoURL == "" && req.TargetBranch != "" {
		return invalid("target_branch", "a run without a repository has no branch to create")
	}
	if err := validateExtraRepos(req, def.RepoLimit()); err != nil {
		return err
	}
	if req.Depth > maxDepth {
		// The failure mode of an unbounded chain is spend, not incorrectness,
		// which is exactly why it is refused rather than watched.
		return invalid("depth", "run nesting depth %d exceeds the limit of %d", req.Depth, maxDepth)
	}
	if req.Priority < -1000 || req.Priority > 1000 {
		return invalid("priority", "must be between -1000 and 1000")
	}
	return nil
}

func pickAgent(req SubmitRequest, role *Role, def Defaults) runv1.AgentType {
	switch {
	case req.Agent != "":
		return req.Agent
	case role != nil && role.Agent != "":
		return role.Agent
	case def.Agent != "":
		return def.Agent
	default:
		return runv1.AgentClaudeCode
	}
}

func pickModel(req SubmitRequest, role *Role, def Defaults) string {
	switch {
	case req.Model != "":
		return req.Model
	case role != nil && role.Model != "":
		return role.Model
	default:
		return def.Model
	}
}

func pickImage(role *Role, def Defaults) string {
	if role != nil && role.Image != "" {
		return role.Image
	}
	return def.Image
}

func renderRepo(id runv1.ULID, req SubmitRequest) runv1.RepoSpec {
	if req.RepoURL == "" {
		return runv1.RepoSpec{Provider: runv1.GitProviderNone}
	}
	repo := runv1.RepoSpec{
		URL:          req.RepoURL,
		Provider:     ProviderFor(req.RepoURL),
		BaseBranch:   req.BaseBranch,
		TargetBranch: req.TargetBranch,
		CreatePR:     req.CreatePR,
	}
	if repo.BaseBranch == "" {
		repo.BaseBranch = "main"
	}
	if repo.TargetBranch == "" {
		repo.TargetBranch = TargetBranch(id)
	}
	return repo
}

// validateExtraRepos applies the rules for the repositories after the first:
// the limit, a usable URL for each, no repository twice, and names the pod can
// make a directory of.
//
// The limit is named in the refusal because the caller is often a model, and a
// number it can read is a request it can split rather than retry.
func validateExtraRepos(req SubmitRequest, limit int) error {
	if len(req.ExtraRepos) == 0 {
		return nil
	}
	total := len(req.ExtraRepos) + 1
	if total > limit {
		return invalid("repos", "%d repositories exceeds the limit of %d", total, limit)
	}
	if total > MaxReposCeiling {
		return invalid("repos", "%d repositories exceeds the limit of %d", total, MaxReposCeiling)
	}
	if req.RepoURL == "" {
		return invalid("repos", "extra repositories need a working repository to sit beside")
	}

	seen := map[string]int{normalizeRepoURL(req.RepoURL): 0}
	names := map[string]int{}
	for i, extra := range req.ExtraRepos {
		at := i + 1 // the index in the caller's repos list
		field := func(name string) string { return fmt.Sprintf("repos[%d].%s", at, name) }
		repoURL := strings.TrimSpace(extra.URL)
		switch {
		case repoURL == "":
			return invalid(field("url"), "a repository needs a url")
		case len(repoURL) > 2048:
			return invalid(field("url"), "url exceeds 2048 characters")
		}
		if err := checkRepoURL(field("url"), repoURL, true); err != nil {
			return err
		}
		key := normalizeRepoURL(repoURL)
		if first, dup := seen[key]; dup {
			return invalid(field("url"), "is the same repository as repos[%d]", first)
		}
		seen[key] = at
		if extra.BaseBranch != "" && !branchPattern.MatchString(extra.BaseBranch) {
			return invalid(field("base_branch"), "%q is not a usable git branch name", extra.BaseBranch)
		}
		if extra.Depth != nil && *extra.Depth < 0 {
			return invalid(field("depth"), "must be 0 for a full clone, or a positive depth")
		}
		if extra.Name != "" {
			if err := runv1.ExtraRepoPath(extra.Name); err != nil {
				return invalid(field("name"), "%s", err)
			}
			if first, dup := names[extra.Name]; dup {
				return invalid(field("name"), "%q is already the name of repos[%d]", extra.Name, first)
			}
			names[extra.Name] = at
		}
	}
	return nil
}

// checkRepoURL refuses a repository URL that would carry a credential, and —
// for an extra repository, whose token is minted per host — one with no host
// to mint it for.
//
// A credential in the URL is refused rather than stripped: it would otherwise
// be in the CR, in `kubectl describe pod`, in the agent's system prompt and in
// every log line that names the repository, and the platform has a place for
// it that is none of those.
func checkRepoURL(field, raw string, needHost bool) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		if needHost {
			return invalid(field, "%q is not a repository URL", raw)
		}
		// A single repository has always been taken as given; one that is not
		// a URL fails at the clone with git's own words.
		return nil
	}
	if parsed.User != nil {
		return invalid(field, "a repository URL must not carry credentials; store the token under Secrets instead")
	}
	if needHost && (parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http")) {
		return invalid(field, "%q is not an http(s) repository URL", raw)
	}
	return nil
}

// normalizeRepoURL is what two spellings of one repository have in common: the
// host case-folded, and the path without a trailing slash or ".git".
func normalizeRepoURL(raw string) string {
	raw = strings.TrimSpace(raw)
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(raw), "/"), ".git")
	}
	path := strings.TrimSuffix(strings.TrimSuffix(parsed.Path, "/"), ".git")
	return strings.ToLower(parsed.Host) + path
}

// renderExtraRepos renders the repositories after the first. validate has
// already refused anything it would have to guess about.
func renderExtraRepos(req SubmitRequest) []runv1.ExtraRepoSpec {
	if len(req.ExtraRepos) == 0 || req.RepoURL == "" {
		return nil
	}
	taken := map[string]bool{}
	for _, extra := range req.ExtraRepos {
		if extra.Name != "" {
			taken[extra.Name] = true
		}
	}
	out := make([]runv1.ExtraRepoSpec, len(req.ExtraRepos))
	for i, extra := range req.ExtraRepos {
		repoURL := strings.TrimSpace(extra.URL)
		path := extra.Name
		if path == "" {
			path = uniqueName(defaultRepoName(repoURL), taken)
			taken[path] = true
		}
		depth := int32(DefaultExtraCloneDepth)
		if extra.Depth != nil {
			depth = *extra.Depth
		}
		out[i] = runv1.ExtraRepoSpec{
			URL: repoURL, Provider: ProviderFor(repoURL), BaseBranch: extra.BaseBranch,
			Path: path, CloneDepth: depth,
		}
	}
	return out
}

// defaultRepoName is the last segment of the URL's path without ".git", with
// anything ExtraRepoPath would refuse replaced: a name made up by the platform
// is the platform's to make valid, where a name the caller chose is refused.
func defaultRepoName(raw string) string {
	path := raw
	if parsed, err := url.Parse(raw); err == nil {
		path = parsed.Path
	}
	path = strings.TrimSuffix(strings.TrimSuffix(path, "/"), ".git")
	if i := strings.LastIndex(path, "/"); i >= 0 {
		path = path[i+1:]
	}
	var b strings.Builder
	for _, c := range path {
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
			b.WriteRune(c)
		default:
			b.WriteByte('-')
		}
	}
	name := strings.TrimLeft(b.String(), "._-")
	if len(name) > 56 {
		// Room for a "-NN" suffix inside the 64 the pattern allows.
		name = name[:56]
	}
	if name == "" {
		return "repo"
	}
	return name
}

// uniqueName is base, or base-2, base-3 … — the first one not taken.
func uniqueName(base string, taken map[string]bool) string {
	if !taken[base] {
		return base
	}
	for n := 2; ; n++ {
		candidate := fmt.Sprintf("%s-%d", base, n)
		if !taken[candidate] {
			return candidate
		}
	}
}

// ProviderFor infers the hosting API from the clone URL. It is a guess with one
// safe fallback: an unrecognised host gets "none", so the run works in the
// repository and does not try to open a pull request through an API it cannot
// speak.
func ProviderFor(url string) runv1.GitProvider {
	host := strings.ToLower(url)
	switch {
	case strings.Contains(host, "github."):
		return runv1.GitProviderGitHub
	case strings.Contains(host, "gitlab."):
		return runv1.GitProviderGitLab
	default:
		return runv1.GitProviderNone
	}
}

func renderRuntime(req SubmitRequest, role *Role, def Defaults) runv1.RuntimeSpec {
	rt := runv1.RuntimeSpec{TimeoutSeconds: req.TimeoutSeconds}
	if rt.TimeoutSeconds == 0 {
		rt.TimeoutSeconds = def.TimeoutSeconds
	}
	if rt.TimeoutSeconds == 0 {
		rt.TimeoutSeconds = 3600
	}
	if role != nil {
		rt.PermissionMode = role.PermissionMode
		rt.MaxTurns = role.MaxTurns
		rt.Env = role.Env
		rt.Resources = role.Resources
		rt.MCPServers = role.MCPServers
		rt.NodeSelector = role.NodeSelector
		rt.Tolerations = role.Tolerations
		for _, name := range role.Environments {
			rt.Environments = append(rt.Environments, runv1.EnvironmentRef{Name: name})
		}
	}
	if req.MaxTurns > 0 {
		rt.MaxTurns = req.MaxTurns
	}
	// The installation's placement, for a run whose role named none. A role
	// that places its runs replaces this rather than adding to it: merging two
	// node selectors produces a conjunction nobody wrote down, and the first
	// unschedulable run is where it would be discovered.
	if len(rt.NodeSelector) == 0 {
		rt.NodeSelector = def.NodeSelector
	}
	if len(rt.Tolerations) == 0 {
		rt.Tolerations = def.Tolerations
	}
	return rt
}

func roleToolPolicy(role *Role) *runv1.ToolPolicy {
	if role == nil {
		return nil
	}
	return role.ToolPolicy
}

// intersect applies the policy ceiling to a role's policy.
//
// The asymmetry is the point. An allow is the intersection — a role cannot
// grant a tool the installation withholds — while a deny is the union, because
// a ceiling that a role could lift by not mentioning a tool is not a ceiling.
func intersect(ceiling, role *runv1.ToolPolicy) *runv1.ToolPolicy {
	switch {
	case ceiling == nil:
		return role
	case role == nil:
		return copyPolicy(ceiling)
	}

	out := &runv1.ToolPolicy{Deny: append(append([]string{}, ceiling.Deny...), role.Deny...)}
	switch {
	case len(ceiling.Allow) == 0:
		out.Allow = append([]string(nil), role.Allow...)
	case len(role.Allow) == 0:
		out.Allow = append([]string(nil), ceiling.Allow...)
	default:
		permitted := make(map[string]bool, len(ceiling.Allow))
		for _, tool := range ceiling.Allow {
			permitted[tool] = true
		}
		for _, tool := range role.Allow {
			if permitted[tool] {
				out.Allow = append(out.Allow, tool)
			}
		}
	}
	return out
}

func copyPolicy(p *runv1.ToolPolicy) *runv1.ToolPolicy {
	if p == nil {
		return nil
	}
	return &runv1.ToolPolicy{
		Allow: append([]string(nil), p.Allow...),
		Deny:  append([]string(nil), p.Deny...),
	}
}
