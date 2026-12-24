package entrypoint

import (
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Layout is where everything lives. The constants in run/v1 are the contract
// and the defaults here are those constants; the struct exists so that a test
// can put the whole tree under a temporary directory without the entrypoint
// needing a mode that only tests use.
//
// An entrypoint with a test-only switch in it is an entrypoint whose tested
// path and shipped path are not the same path.
type Layout struct {
	Workspace string
	// Repos holds the extra repositories, one directory each. Beside the
	// workspace, never inside it.
	Repos string
	// Environments holds the read-only environments, one directory each.
	Environments string
	RunIO        string
	Output       string
	// Turn is where the agent of a session says how it left a turn.
	Turn       string
	Inputs     string
	Artifacts  string
	RoleConfig string
	Secrets    string
	RunPrivate string
	// Marketplaces is where the plugins phase clones catalogues. Inside
	// RunPrivate, so it is collected with the pod and never seen by git.
	Marketplaces string
	Home         string
}

// DefaultLayout is the layout inside the image.
func DefaultLayout() Layout {
	return Layout{
		Workspace:    runv1.MountWorkspace,
		Repos:        runv1.MountRepos,
		Environments: runv1.MountEnvironments,
		RunIO:        runv1.DirRunIO,
		Output:       runv1.FileOutput,
		Turn:         runv1.FileTurn,
		Inputs:       runv1.DirInputs,
		Artifacts:    runv1.DirArtifacts,
		RoleConfig:   runv1.MountRoleConfig,
		Secrets:      runv1.MountSecrets,
		RunPrivate:   runv1.DirRunPrivate,
		Marketplaces: runv1.DirMarketplaces,
		Home:         runv1.HomeDir,
	}
}

// LayoutUnder reproduces the image's tree beneath a root, preserving the shape
// that matters: DirRunIO inside the work tree, everything the entrypoint owns
// outside it.
func LayoutUnder(root string) Layout {
	under := func(p string) string { return filepath.Join(root, p) }
	return Layout{
		Workspace:    under(runv1.MountWorkspace),
		Repos:        under(runv1.MountRepos),
		Environments: under(runv1.MountEnvironments),
		RunIO:        under(runv1.DirRunIO),
		Output:       under(runv1.FileOutput),
		Turn:         under(runv1.FileTurn),
		Inputs:       under(runv1.DirInputs),
		Artifacts:    under(runv1.DirArtifacts),
		RoleConfig:   under(runv1.MountRoleConfig),
		Secrets:      under(runv1.MountSecrets),
		RunPrivate:   under(runv1.DirRunPrivate),
		Marketplaces: under(runv1.DirMarketplaces),
		Home:         under(runv1.HomeDir),
	}
}

// Config is the non-secret half of what the pod receives: the environment,
// parsed once and validated before anything costs money.
//
// Everything here is visible in `kubectl describe pod` and inherited by every
// child process. That is a property of the contract rather than an accident,
// and it is why the secret half is a separate type read from files.
type Config struct {
	ContractMajor int
	RunID         runv1.ULID
	Attempt       int32
	ClusterID     string
	CallbackURL   string
	Grace         time.Duration

	Agent          runv1.AgentType
	Model          string
	Role           string
	Timeout        time.Duration
	MaxTurns       int
	PermissionMode string
	AllowedTools   []string
	DeniedTools    []string

	RepoURL     string
	GitProvider runv1.GitProvider
	BaseBranch  string
	CloneDepth  int
	Submodules  bool
	LFS         bool
	// ExtraRepos are the repositories beside the working one, from
	// HALIPHRON_EXTRA_REPOS, already checked: every path is one
	// runv1.ExtraRepoPath accepts and no two are the same.
	ExtraRepos []runv1.ExtraRepoSpec
	// Environments are the names from HALIPHRON_ENVIRONMENTS, in order,
	// already checked by runv1.EnvironmentName and for repeats.
	Environments []string

	// Prompt is the task, from HALIPHRON_PROMPT, which the controller sourced
	// from one key of the per-run Secret. It is the one value in this struct
	// that is not safe in `kubectl describe pod` — and it is not there, because
	// a secretKeyRef puts nothing in the pod's spec.
	//
	// It is in the environment at all because it is the one value the agent is
	// meant to read. ADR 33 keeps credentials out of the environment because
	// the agent inherits it; nothing is protected by withholding from that
	// process the text describing what it is for.
	Prompt       string
	PromptSHA256 string

	// CompletedPhases is what an earlier attempt of this run got through, from
	// HALIPHRON_COMPLETED_PHASES. Absent on a first attempt, which is a normal
	// answer and not a failure.
	CompletedPhases []runv1.RuntimePhase

	// Session is the run's session, nil for a one-shot run (§14a).
	Session *SessionConfig

	LogChunkInterval time.Duration
	OTLPEndpoint     string
	Traceparent      string

	// ArtifactMode is where results go: through the controller, or straight to
	// an object store. Told rather than inferred, so that a phase which fails
	// can say which path it was taking.
	ArtifactMode  runv1.ArtifactMode
	StoragePrefix string
	ImageVersion  string

	// ClaudeSettings are the container's variables runv1.ClaudeSettingName
	// admits, as NAME=value, sorted. They come from the role's env, or from an
	// image built on this one.
	ClaudeSettings []string

	// container is the container's whole environment. LoadSecrets compares the
	// role's variables with it: one that is here as well is not a secret.
	container map[string]string
}

// HasRepo reports whether this run has a repository at all. A run without one
// is a legal case — four phases are skipped and the run succeeds — and the
// alternative reading, that an empty URL is a misconfiguration, would refuse
// every analysis and review task the system exists to run.
func (c *Config) HasRepo() bool { return c.RepoURL != "" }

// defaultLogChunkInterval is used when the controller did not set one. Short
// enough that a pod killed without warning loses seconds of log rather than
// minutes, long enough that a chatty agent does not turn the run into an upload
// benchmark.
const defaultLogChunkInterval = 10 * time.Second

// LoadConfig parses the environment. It answers with a Failure carrying exit
// 30, because every fault it can find is one a retry would reproduce exactly.
//
// The contract check comes first and on its own: an image a major behind, asked
// to parse variables whose meaning has changed underneath it, produces a
// confident wrong answer. With the check it produces ContractMismatch.
//
// It takes the whole environment, in os.Environ's form, because the Claude Code
// settings are recognised by the shape of their names and not listed here.
func LoadConfig(environ []string) (*Config, error) {
	c := &Config{}

	vars := make(map[string]string, len(environ))
	for _, pair := range environ {
		// The first of two wins, as it does for os.Getenv.
		if name, value, ok := strings.Cut(pair, "="); ok {
			if _, seen := vars[name]; !seen {
				vars[name] = value
			}
		}
	}
	c.container = vars
	env := func(name string) string { return vars[name] }

	raw := env(runv1.EnvContract)
	if raw == "" {
		return nil, fail(runv1.ExitConfig, "MissingConfiguration",
			"%s is not set: the controller did not say which contract it expects", runv1.EnvContract)
	}
	major, err := strconv.Atoi(raw)
	if err != nil {
		return nil, failWrap(runv1.ExitConfig, "ContractMismatch", err,
			"%s=%q is not a major version", runv1.EnvContract, raw)
	}
	if major != runv1.ContractMajor {
		return nil, fail(runv1.ExitConfig, "ContractMismatch",
			"the controller expects runtime contract major %d and this image implements %d; "+
				"refusing to start an agent under assumptions nobody holds", major, runv1.ContractMajor)
	}
	c.ContractMajor = major

	var missing []string
	required := func(name string) string {
		v := env(name)
		if v == "" {
			missing = append(missing, name)
		}
		return v
	}

	c.RunID = runv1.ULID(required(runv1.EnvRunID))
	c.CallbackURL = required(runv1.EnvCallbackURL)
	c.Model = required(runv1.EnvModel)
	c.PromptSHA256 = required(runv1.EnvPromptSHA256)
	// Required, and its absence is the clearest possible message. A Secret
	// without the prompt key, or a controller that built the container without
	// the reference, produces an agent with no task; saying so at validate
	// costs nothing, and discovering it at the run phase costs a model call
	// against an empty string.
	c.Prompt = required(runv1.EnvPrompt)
	agent := required(runv1.EnvAgent)
	attempt := required(runv1.EnvAttempt)
	timeout := required(runv1.EnvTimeoutSeconds)
	grace := required(runv1.EnvGraceSeconds)

	if len(missing) > 0 {
		// Reported together. A user who fixes one variable, waits for a pod and
		// learns about the next has been made to pay for our convenience.
		return nil, fail(runv1.ExitConfig, "MissingConfiguration",
			"required variables are not set: %s", strings.Join(missing, ", "))
	}

	if !runv1.AgentType(agent).Known() {
		known := make([]string, len(runv1.AgentTypes))
		for i, a := range runv1.AgentTypes {
			known[i] = string(a)
		}
		return nil, fail(runv1.ExitConfig, "UnknownAgent",
			"%s=%q: this image implements %s", runv1.EnvAgent, agent, strings.Join(known, ", "))
	}
	c.Agent = runv1.AgentType(agent)
	if carries := env(runv1.EnvImageAgent); carries != "" && carries != agent {
		// Each agent has an image of its own. Said here, because the
		// alternative is a clone, and then a CLI that is not on the PATH.
		return nil, fail(runv1.ExitConfig, "WrongAgentImage",
			"the run is for %s and this image carries %s; set the role's image, or the installation's "+
				"image for %s, to one built for it", agent, carries, agent)
	}

	n, err := strconv.Atoi(attempt)
	if err != nil || n < 1 {
		return nil, fail(runv1.ExitConfig, "MissingConfiguration",
			"%s=%q is not an attempt number counting from 1", runv1.EnvAttempt, attempt)
	}
	c.Attempt = int32(n)

	if c.Timeout, err = seconds(runv1.EnvTimeoutSeconds, timeout); err != nil {
		return nil, err
	}
	if c.Grace, err = seconds(runv1.EnvGraceSeconds, grace); err != nil {
		return nil, err
	}

	c.ClusterID = env(runv1.EnvClusterID)
	c.Role = env(runv1.EnvRole)
	c.PermissionMode = env(runv1.EnvPermissionMode)
	c.AllowedTools = splitList(env(runv1.EnvAllowedTools))
	c.DeniedTools = splitList(env(runv1.EnvDeniedTools))
	c.RepoURL = env(runv1.EnvRepoURL)
	c.BaseBranch = env(runv1.EnvBaseBranch)
	c.Submodules = truthy(env(runv1.EnvSubmodules))
	c.LFS = truthy(env(runv1.EnvLFS))
	if c.ExtraRepos, err = parseExtraRepos(env(runv1.EnvExtraRepos)); err != nil {
		return nil, err
	}
	if c.Environments, err = parseEnvironments(env(runv1.EnvEnvironments)); err != nil {
		return nil, err
	}
	c.OTLPEndpoint = env(runv1.EnvOTLPEndpoint)
	c.Traceparent = env(runv1.EnvTraceparent)
	c.StoragePrefix = env(runv1.EnvStoragePrefix)
	c.CompletedPhases = parseCompletedPhases(env(runv1.EnvCompletedPhases))
	if c.Session, err = parseSession(env(runv1.EnvSessionIdleSeconds), env(runv1.EnvSessionMaxSeconds),
		env(runv1.EnvSessionMaxTurns)); err != nil {
		return nil, err
	}

	switch mode := runv1.ArtifactMode(env(runv1.EnvArtifactMode)); mode {
	case "", runv1.ArtifactModeRelay:
		// An unset mode is relay. A controller older than this image belongs to
		// an installation that had no other mode, and defaulting to the one
		// that needs no configuration is the only safe direction.
		c.ArtifactMode = runv1.ArtifactModeRelay
	case runv1.ArtifactModeObjectStore:
		c.ArtifactMode = runv1.ArtifactModeObjectStore
	default:
		return nil, fail(runv1.ExitConfig, "UnknownArtifactMode",
			"%s=%q: this image implements %s and %s",
			runv1.EnvArtifactMode, mode, runv1.ArtifactModeRelay, runv1.ArtifactModeObjectStore)
	}
	c.ImageVersion = env(runv1.EnvImageVersion)
	for _, name := range slices.Sorted(maps.Keys(vars)) {
		if runv1.ClaudeSettingName(name) {
			c.ClaudeSettings = append(c.ClaudeSettings, name+"="+vars[name])
		}
	}
	c.MaxTurns = atoiOr(env(runv1.EnvMaxTurns), 0)
	c.CloneDepth = atoiOr(env(runv1.EnvCloneDepth), 0)

	c.LogChunkInterval = defaultLogChunkInterval
	if v := atoiOr(env(runv1.EnvLogChunkSeconds), 0); v > 0 {
		c.LogChunkInterval = time.Duration(v) * time.Second
	}

	provider := runv1.GitProvider(env(runv1.EnvGitProvider))
	switch provider {
	case "", runv1.GitProviderNone:
		c.GitProvider = runv1.GitProviderNone
	case runv1.GitProviderGitHub, runv1.GitProviderGitLab:
		c.GitProvider = provider
	default:
		return nil, fail(runv1.ExitConfig, "UnknownGitProvider",
			"%s=%q: known providers are %s, %s and %s",
			runv1.EnvGitProvider, provider,
			runv1.GitProviderGitHub, runv1.GitProviderGitLab, runv1.GitProviderNone)
	}
	if len(c.ExtraRepos) > 0 && !c.HasRepo() {
		return nil, fail(runv1.ExitConfig, "MalformedConfiguration",
			"%s is set but %s is not: extra repositories sit beside a working repository",
			runv1.EnvExtraRepos, runv1.EnvRepoURL)
	}

	return c, nil
}

// parseEnvironments reads HALIPHRON_ENVIRONMENTS. Refused rather than
// repaired: a name is a directory under MountEnvironments, and one that is not
// a plain name is a path this pod must not put on anybody's PATH.
func parseEnvironments(raw string) ([]string, error) {
	names := splitList(raw)
	if len(names) == 0 {
		return nil, nil
	}
	if _, err := runv1.ValidateEnvironments(names); err != nil {
		return nil, fail(runv1.ExitConfig, "MalformedConfiguration", "%s: %s", runv1.EnvEnvironments, err)
	}
	return names, nil
}

// parseExtraRepos reads HALIPHRON_EXTRA_REPOS and refuses anything the git
// phases could not act on safely. Refused rather than repaired, by the rule the
// input manifest follows: the controller rendered this from a spec the backend
// checked, so a path that escapes /repos or a provider nobody knows is a
// defect upstream that a retry reproduces exactly.
func parseExtraRepos(raw string) ([]runv1.ExtraRepoSpec, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var repos []runv1.ExtraRepoSpec
	if err := json.Unmarshal([]byte(raw), &repos); err != nil {
		return nil, failWrap(runv1.ExitConfig, "MalformedConfiguration", err,
			"%s is not a JSON array of repositories", runv1.EnvExtraRepos)
	}
	if len(repos) > runv1.MaxExtraRepos {
		return nil, fail(runv1.ExitConfig, "MalformedConfiguration",
			"%s names %d repositories; the contract allows %d", runv1.EnvExtraRepos, len(repos), runv1.MaxExtraRepos)
	}
	seen := make(map[string]bool, len(repos))
	for i, repo := range repos {
		if strings.TrimSpace(repo.URL) == "" {
			return nil, fail(runv1.ExitConfig, "MalformedConfiguration",
				"%s: entry %d has no url", runv1.EnvExtraRepos, i+1)
		}
		if err := runv1.ExtraRepoPath(repo.Path); err != nil {
			return nil, fail(runv1.ExitConfig, "MalformedConfiguration",
				"%s: entry %d: %s", runv1.EnvExtraRepos, i+1, err)
		}
		if seen[repo.Path] {
			return nil, fail(runv1.ExitConfig, "MalformedConfiguration",
				"%s: entry %d repeats the path %q", runv1.EnvExtraRepos, i+1, repo.Path)
		}
		seen[repo.Path] = true
		switch repo.Provider {
		case "":
			repos[i].Provider = runv1.GitProviderNone
		case runv1.GitProviderNone, runv1.GitProviderGitHub, runv1.GitProviderGitLab:
		default:
			return nil, fail(runv1.ExitConfig, "MalformedConfiguration",
				"%s: entry %d has the unknown provider %q", runv1.EnvExtraRepos, i+1, repo.Provider)
		}
		if repo.CloneDepth < 0 {
			return nil, fail(runv1.ExitConfig, "MalformedConfiguration",
				"%s: entry %d has a negative clone depth", runv1.EnvExtraRepos, i+1)
		}
	}
	return repos, nil
}

// LoadConfigFromEnv reads the process environment.
func LoadConfigFromEnv() (*Config, error) { return LoadConfig(os.Environ()) }

func seconds(name, raw string) (time.Duration, error) {
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, fail(runv1.ExitConfig, "MissingConfiguration",
			"%s=%q is not a positive number of seconds", name, raw)
	}
	return time.Duration(n) * time.Second, nil
}

func atoiOr(raw string, fallback int) int {
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return n
}

// truthy accepts what a controller rendering a bool into a string plausibly
// produces. Anything else is false: a tool policy that turns on because someone
// wrote "yes" is a policy that can turn on by accident.
func truthy(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1":
		return true
	default:
		return false
	}
}

func splitList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// Secrets is the material that arrives as files rather than variables.
//
// As a volume and not envFrom, for two independent reasons either of which
// would suffice. Mechanically, not one of the five keys is a valid environment
// variable name, and envFrom skips such keys silently — leaving a pod with no
// git token and no links to storage, whose first intelligible complaint is
// "could not download the prompt". Substantively, variables are inherited by
// every child process, and the agent is the one process here explicitly assumed
// capable of exfiltrating whatever it can read.
type Secrets struct {
	GitToken string
	// GitTokens are the tokens of a run with extra repositories or with a
	// token that expires, by scope (host or host/owner), from
	// SecretKeyGitTokens. Nil when the key is absent: a run with one
	// repository and a stored token, or one whose backend predates the key.
	GitTokens runv1.GitHostTokens
	LLMAPIKey string
	// LLMBaseURL is the gateway the key belongs to, normalised, or empty for
	// the CLIs' own providers. Not a secret, and so not in Values: the log
	// saying where the model was called is worth more than hiding a hostname.
	LLMBaseURL string
	MCPConfig  []byte
	// AgentEnv is what the role adds to the agent's environment, from
	// SecretKeyAgentEnv: its literal env and the values of its secretEnv.
	AgentEnv map[string]string
	// plainEnv names the variables of AgentEnv that are the role's literal env,
	// whose values are not redacted. The file does not say which those are; the
	// container does, because the controller sets the literal env on it and
	// never a secretEnv. Anything not proven literal is a secret.
	plainEnv map[string]bool
	// Bundle is object-store mode only, and nil in relay mode. A pointer rather
	// than a zero value so that "there is no bundle" and "there is an empty
	// bundle" are different states: the second is a defect and would otherwise
	// be indistinguishable from the default mode.
	Bundle        *clusterv1.ArtifactBundle
	CallbackToken string
	// Inputs is the manifest of the files that arrived with the request, from
	// SecretKeyInputs, every key already through runv1.InputKey. Nil when the
	// key is absent, which is the normal case. Not a secret either — the names
	// are the customer's words rather than credentials — and so not in Values.
	Inputs []runv1.InputRef
}

// LoadSecrets reads the mount. A missing file is exit 30 naming the file: the
// alternative — a permission error three phases later, or a 403 from storage —
// sends the operator looking in the wrong place.
func LoadSecrets(dir string, c *Config) (*Secrets, error) {
	s := &Secrets{}

	read := func(key string, required bool) ([]byte, error) {
		path := filepath.Join(dir, key)
		body, err := os.ReadFile(path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if !required {
				return nil, nil
			}
			return nil, fail(runv1.ExitConfig, "MissingSecret",
				"%s is not in the secret mount; the per-run Secret was not created with that key "+
					"or the volume was not mounted", path)
		case err != nil:
			return nil, failWrap(runv1.ExitConfig, "MissingSecret", err, "reading %s", path)
		}
		return body, nil
	}

	// The presigned bundle exists only in object-store mode. Required exactly
	// there, and refused nowhere: in relay mode the pod addresses no object
	// store, and demanding a bundle would make the default mode impossible.
	objectStore := c.ArtifactMode == runv1.ArtifactModeObjectStore
	bundle, err := read(runv1.SecretKeyPresigned, objectStore)
	if err != nil {
		return nil, err
	}
	if len(bundle) > 0 {
		var parsed clusterv1.ArtifactBundle
		if err := json.Unmarshal(bundle, &parsed); err != nil {
			return nil, failWrap(runv1.ExitConfig, "MalformedSecret", err,
				"%s does not parse as an artifact bundle", runv1.SecretKeyPresigned)
		}
		s.Bundle = &parsed
	}

	token, err := read(runv1.SecretKeyCallbackToken, true)
	if err != nil {
		return nil, err
	}
	// Trimmed: a token written by `echo` into a Secret carries a newline, and a
	// bearer header with a newline in it is rejected by net/http before it
	// reaches anything that could explain why.
	s.CallbackToken = strings.TrimSpace(string(token))

	key, err := read(runv1.SecretKeyLLMAPIKey, false)
	if err != nil {
		return nil, err
	}
	if key == nil {
		// Named for what the operator has to do. The backend leaves the key
		// out when it has no model credential stored, so "the volume was not
		// mounted" would send them to the cluster when the fix is in the UI.
		return nil, fail(runv1.ExitConfig, "MissingSecret",
			"%s is not in the secret mount: the control plane has no model credential stored. "+
				"Store one under Secrets → Model keys in the UI, or PUT /api/v1/model-credentials/{name}, "+
				"and make it the default for this run's agent or pick it in the run's role, "+
				"then start a new run", filepath.Join(dir, runv1.SecretKeyLLMAPIKey))
	}
	s.LLMAPIKey = strings.TrimSpace(string(key))

	// Checked again here although the backend checked it when it was saved:
	// the pod is the side that sends the key there, and a malformed endpoint
	// fails now with its name rather than as a DNS error inside the model's
	// first turn.
	baseURL, err := read(runv1.SecretKeyLLMBaseURL, false)
	if err != nil {
		return nil, err
	}
	if s.LLMBaseURL, err = runv1.NormalizeModelEndpoint(string(baseURL)); err != nil {
		return nil, failWrap(runv1.ExitConfig, "MalformedSecret", err,
			"%s is not a usable model endpoint", runv1.SecretKeyLLMBaseURL)
	}

	// The git token is required exactly when there is a repository. Demanding
	// it otherwise would refuse every run that has nothing to clone.
	gitToken, err := read(runv1.SecretKeyGitToken, c.HasRepo())
	if err != nil {
		return nil, err
	}
	s.GitToken = strings.TrimSpace(string(gitToken))

	gitTokens, err := read(runv1.SecretKeyGitTokens, false)
	if err != nil {
		return nil, err
	}
	if gitTokens != nil {
		if err := json.Unmarshal(gitTokens, &s.GitTokens); err != nil {
			return nil, failWrap(runv1.ExitConfig, "MalformedSecret", err,
				"%s is not an object of hosts to tokens", runv1.SecretKeyGitTokens)
		}
		for scope, entry := range s.GitTokens {
			// The scope becomes a case pattern in the credential helper, in
			// single quotes. Refused rather than escaped, like gitHost.
			if _, _, err := runv1.ParseGitScope(scope); err != nil {
				return nil, fail(runv1.ExitConfig, "MalformedSecret",
					"%s names an unusable host", runv1.SecretKeyGitTokens)
			}
			entry.Token = strings.TrimSpace(entry.Token)
			s.GitTokens[scope] = entry
		}
	}

	if s.MCPConfig, err = read(runv1.SecretKeyMCPConfig, false); err != nil {
		return nil, err
	}

	agentEnv, err := read(runv1.SecretKeyAgentEnv, false)
	if err != nil {
		return nil, err
	}
	if agentEnv != nil {
		if err := json.Unmarshal(agentEnv, &s.AgentEnv); err != nil {
			return nil, failWrap(runv1.ExitConfig, "MalformedSecret", err,
				"%s is not an object of variable names to values", runv1.SecretKeyAgentEnv)
		}
		s.plainEnv = make(map[string]bool, len(s.AgentEnv))
		// The backend refuses these names when the role is saved. Refused here
		// as well rather than dropped: a name one side accepts and the other
		// discards is a variable the role believes it set.
		for name, value := range s.AgentEnv {
			if err := runv1.AgentEnvNameFor(c.Agent, name); err != nil {
				return nil, fail(runv1.ExitConfig, "MalformedSecret", "%s: %s", runv1.SecretKeyAgentEnv, err)
			}
			// The value too, not the name alone: a secretEnv that replaces a
			// literal of the same name leaves the literal on the container.
			if literal, ok := c.container[name]; ok && literal == value {
				s.plainEnv[name] = true
			}
		}
	}

	inputs, err := read(runv1.SecretKeyInputs, false)
	if err != nil {
		return nil, err
	}
	if inputs != nil {
		if s.Inputs, err = parseInputManifest(inputs); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// parseInputManifest reads SecretKeyInputs and refuses anything the inputs
// phase could not act on safely.
//
// Refused, never repaired, and refused here rather than in the phase: the
// controller wrote this file from a lease the backend built, so a key outside
// the allow-list or a digest that is not one is a defect upstream that a retry
// reproduces exactly — exit 30, like every other malformed file in the mount.
// The errors name entries by position, never by key or name: the message
// reaches the report, and the names are customer data.
func parseInputManifest(body []byte) ([]runv1.InputRef, error) {
	var manifest runv1.InputManifest
	if err := json.Unmarshal(body, &manifest); err != nil {
		return nil, failWrap(runv1.ExitConfig, "MalformedSecret", err,
			"%s does not parse as an input manifest", runv1.SecretKeyInputs)
	}
	seen := make(map[string]bool, len(manifest.Inputs))
	for i, ref := range manifest.Inputs {
		if _, err := runv1.InputKey(ref.Key); err != nil {
			return nil, fail(runv1.ExitConfig, "MalformedSecret",
				"%s: entry %d has a key no input may have", runv1.SecretKeyInputs, i+1)
		}
		if seen[ref.Key] {
			return nil, fail(runv1.ExitConfig, "MalformedSecret",
				"%s: entry %d repeats the key of an earlier one", runv1.SecretKeyInputs, i+1)
		}
		seen[ref.Key] = true
		if !isSHA256Hex(ref.SHA256) {
			return nil, fail(runv1.ExitConfig, "MalformedSecret",
				"%s: entry %d has no lowercase hex sha256; nothing could verify what is read",
				runv1.SecretKeyInputs, i+1)
		}
		if ref.SizeBytes < 0 {
			return nil, fail(runv1.ExitConfig, "MalformedSecret",
				"%s: entry %d has a negative size", runv1.SecretKeyInputs, i+1)
		}
	}
	if manifest.Inputs == nil {
		manifest.Inputs = []runv1.InputRef{}
	}
	return manifest.Inputs, nil
}

// isSHA256Hex is the digest shape the manifest promises: 64 lowercase hex
// characters.
func isSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// Values returns every secret string worth redacting. Short values are dropped
// by the redactor itself; this is only the inventory.
//
// The prompt is deliberately not in it. It is the customer's text and not a
// credential, redacting it would empty the log of the one thing that explains
// what the agent was asked to do, and it is going into result.md anyway.
//
// Nor is the role's literal env. It is in the pod spec for anyone to read, and
// it is ordinary words — an environment's name, a team's — whose masking would
// blank them everywhere else they appear.
func (s *Secrets) Values() []string {
	values := []string{s.GitToken, s.LLMAPIKey, s.CallbackToken}
	for _, entry := range s.GitTokens {
		values = append(values, entry.Token)
	}
	for name, v := range s.AgentEnv {
		if !s.plainEnv[name] {
			values = append(values, v)
		}
	}
	if s.Bundle == nil {
		return values
	}
	for _, link := range s.Bundle.Put {
		values = append(values, signatureOf(link.URL))
	}
	for _, policy := range s.Bundle.Post {
		values = append(values, policy.Fields["signature"], policy.Fields["policy"])
	}
	return values
}

// signatureOf extracts the signature from a presigned URL. The whole URL is not
// a good redaction target — it contains the key, which is exactly what a log
// line about an upload should say — but the signature is a bearer capability
// and has no business surviving in a thirty-day log.
func signatureOf(rawURL string) string {
	_, query, found := strings.Cut(rawURL, "?")
	if !found {
		return ""
	}
	for _, pair := range strings.Split(query, "&") {
		if name, value, ok := strings.Cut(pair, "="); ok && (name == "sig" || name == "X-Amz-Signature") {
			return value
		}
	}
	return ""
}

// SessionConfig is a run's session (§14a): present only for a run whose spec
// has one, which is what makes the pod wait between turns.
type SessionConfig struct {
	Idle        time.Duration
	MaxLifetime time.Duration
	MaxTurns    int
}

// parseSession reads the three session variables: all of them or none.
func parseSession(idle, lifetime, turns string) (*SessionConfig, error) {
	if idle == "" && lifetime == "" && turns == "" {
		return nil, nil
	}
	if idle == "" || lifetime == "" || turns == "" {
		return nil, fail(runv1.ExitConfig, "MalformedConfiguration",
			"%s, %s and %s are set together or not at all",
			runv1.EnvSessionIdleSeconds, runv1.EnvSessionMaxSeconds, runv1.EnvSessionMaxTurns)
	}
	var (
		s   SessionConfig
		err error
	)
	if s.Idle, err = seconds(runv1.EnvSessionIdleSeconds, idle); err != nil {
		return nil, err
	}
	if s.MaxLifetime, err = seconds(runv1.EnvSessionMaxSeconds, lifetime); err != nil {
		return nil, err
	}
	n, err := strconv.Atoi(turns)
	if err != nil || n < runv1.MinSessionTurns || n > runv1.MaxSessionTurns {
		return nil, fail(runv1.ExitConfig, "MalformedConfiguration",
			"%s=%q is not a number of turns between %d and %d",
			runv1.EnvSessionMaxTurns, turns, runv1.MinSessionTurns, runv1.MaxSessionTurns)
	}
	s.MaxTurns = n
	return &s, nil
}
