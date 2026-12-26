package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// Materials: the parts of a lease the controller turns into Kubernetes objects
// instead of copying into the AgentRun.
//
// The rule is mechanical and it is checked on both sides: if `kubectl get
// agentrun -o yaml` must not show it, it is not a spec field. Secret values,
// the presigned bundle and the role's config files are assembled here, travel
// beside the spec in the lease, and become a Secret and a ConfigMap with an
// ownerReference to the CR — so deleting the CR collects them and no
// long-lived secret is left in the agent namespace.

// GitTokenMinter is the GitProvider port, reduced to the one call the lease
// path makes.
//
// The GitHub App path does not go through it: an App token is minted per
// owner rather than per host, expires, refreshes and is revoked, and all of
// that is in gittokens.go. This port is what every other host uses.
type GitTokenMinter interface {
	MintToken(ctx context.Context, repoURL string, provider runv1.GitProvider, ttl time.Duration) (string, error)
}

// StoredGitToken is the phase 1 implementation: a credential an operator put
// in the secrets table, handed out as it is.
//
// It does not narrow anything — the token is as wide and as long-lived as the
// one that was stored. A host with a GitHub App configured never reaches it.
type StoredGitToken struct {
	Store *store.Store
	// Name is the secret to resolve. Per-provider names are tried first, so an
	// installation with both GitHub and GitLab repositories does not have to
	// share one credential between them.
	Name string
}

// MintToken resolves the stored credential for a repository's provider.
func (g StoredGitToken) MintToken(ctx context.Context, _ string, provider runv1.GitProvider, _ time.Duration) (string, error) {
	names := []string{g.Name + "-" + string(provider), g.Name}
	for _, name := range names {
		value, err := g.Store.ResolveSecret(ctx, name)
		switch {
		case err == nil:
			return string(value), nil
		case errors.Is(err, store.ErrNotFound):
			continue
		default:
			return "", fmt.Errorf("resolve git credential %s: %w", name, err)
		}
	}
	// No credential is not a failure: a run that only reads a public
	// repository needs none, and refusing here would make the absence of a
	// secret a class of run that cannot start.
	return "", nil
}

// materials builds the secret map and the role files for one lease.
func (s *Service) materials(ctx context.Context, lease leaseRef, runID runv1.ULID, spec runv1.RenderedRunSpec) (
	secrets map[string]string, roleConfig map[string]string, err error) {

	secrets = map[string]string{}

	// The role first: what it says decides whether a run with no repository
	// still needs a git token, for a private plugin catalogue.
	var role *run.Role
	if spec.Role != "" {
		stored, err := s.store.RoleByName(ctx, spec.Role)
		switch {
		case err == nil:
			if role, err = parseRole(stored); err != nil {
				return nil, nil, err
			}
		case errors.Is(err, store.ErrNotFound):
			// The role was deleted after the run was admitted. The spec is
			// frozen and still describes what to run, so the run proceeds
			// without the fallback files rather than failing on a record that
			// is no longer there.
			s.log.Warn("role named by an admitted run no longer exists",
				"run", runID, "role", spec.Role)
		default:
			return nil, nil, fmt.Errorf("read role %s: %w", spec.Role, err)
		}
	}
	// A run without a role has no files, and still has the decision about the
	// repository's plugins to carry.
	rendered := role
	if rendered == nil {
		rendered = &run.Role{Name: spec.Role}
	}
	if roleConfig, err = s.renderRoleConfig(runID, rendered); err != nil {
		return nil, nil, err
	}

	if err := s.gitTokens(ctx, lease, runID, spec, role, secrets); err != nil {
		return nil, nil, err
	}

	if err := s.leaseModelCredential(ctx, runID, secrets); err != nil {
		return nil, nil, err
	}

	mcp, runToken, err := s.mcpConfig(ctx, runID, spec)
	if err != nil {
		return nil, nil, err
	}
	if mcp != "" {
		secrets[runv1.SecretKeyMCPConfig] = mcp
	}

	agentEnv, secretValues, err := s.agentEnv(ctx, runID, spec, role)
	if err != nil {
		return nil, nil, err
	}
	if agentEnv != "" {
		secrets[runv1.SecretKeyAgentEnv] = agentEnv
	}

	given := append(secretValues, runToken, secrets[runv1.SecretKeyLLMAPIKey], secrets[runv1.SecretKeyGitToken])
	if encoded := secrets[runv1.SecretKeyGitTokens]; encoded != "" {
		var hosts runv1.GitHostTokens
		if err := json.Unmarshal([]byte(encoded), &hosts); err != nil {
			return nil, nil, fmt.Errorf("read back the git tokens of %s: %w", runID, err)
		}
		for _, entry := range hosts {
			given = append(given, entry.Token)
		}
	}
	// Before the lease goes out, so there is no moment when the agent holds a
	// secret the backend would not recognise in what it reports.
	if err := s.store.MarkRunSecrets(ctx, runID, given...); err != nil {
		return nil, nil, err
	}

	return secrets, roleConfig, nil
}

// repoHost is host[:port] of a repository URL, as git names it to a credential
// helper; empty when the URL has none.
func repoHost(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return parsed.Host
}

// gitTokenTarget is the repository a run's git token is minted for: the run's
// own, or — for a run with no repository whose role installs plugins — the
// first plugin catalogue, which the pod binds the token to and nothing else.
func gitTokenTarget(spec runv1.RenderedRunSpec, role *run.Role) string {
	if spec.Repo.URL != "" {
		return spec.Repo.URL
	}
	if role == nil || role.Plugins == nil || len(role.Plugins.Marketplaces) == 0 {
		return ""
	}
	url := role.Plugins.Marketplaces[0].URL
	if !strings.HasPrefix(url, "https://") {
		// The owner/repo shorthand is GitHub's, as the pod reads it.
		url = "https://github.com/" + url
	}
	return url
}

// agentEnv renders what the role adds to the agent's environment: its literal
// env, which until now reached only the container, and the values of the
// managed secrets its secretEnv names.
//
// A literal name the agent environment reserves is left out rather than
// refused. It reaches the container as it always has, and a role saved before
// this key existed must not stop running because of it. A secret that is gone
// is left out too, loudly: the run still has work it can do, and refusing the
// lease would make one deleted secret a queue of runs that cannot start.
//
// secretValues are the values that came from secrets, the literal ones left out.
func (s *Service) agentEnv(ctx context.Context, runID runv1.ULID, spec runv1.RenderedRunSpec,
	role *run.Role) (encodedEnv string, secretValues []string, err error) {

	vars := map[string]string{}
	for _, v := range spec.Runtime.Env {
		if runv1.AgentEnvNameFor(spec.Agent, v.Name) == nil {
			vars[v.Name] = v.Value
		}
	}
	if role != nil {
		for _, v := range role.SecretEnv {
			if err := runv1.AgentEnvNameFor(spec.Agent, v.Name); err != nil {
				s.log.Warn("a role's secretEnv names a reserved variable; it is left out",
					"run", runID, "role", role.Name, "variable", v.Name)
				continue
			}
			value, err := s.store.ResolveSecret(ctx, v.Secret)
			switch {
			case err == nil:
				vars[v.Name] = string(value)
				secretValues = append(secretValues, string(value))
			case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrSecretNotManaged):
				s.log.Warn("a role's secretEnv names a secret this backend cannot read; "+
					"the variable is left out", "run", runID, "role", role.Name,
					"variable", v.Name, "secret", v.Secret, "error", err)
			default:
				return "", nil, fmt.Errorf("resolve secret %s for %s: %w", v.Secret, runID, err)
			}
		}
	}
	if len(vars) == 0 {
		return "", nil, nil
	}
	encoded, err := json.Marshal(vars)
	if err != nil {
		return "", nil, fmt.Errorf("render agent environment for %s: %w", runID, err)
	}
	return string(encoded), secretValues, nil
}

// delegationPrompt is what a role with delegation set is told about starting
// other agents. It says how, and leaves when to the role: the tools are offered
// to every run, and what an agent cannot infer from them is that a child
// without a role gets the caller's, that it sees none of the caller's work, and
// that its result is not delivered.
//
// Rendered here rather than in the image, so that it reaches a role pinned to
// an older image too.
const delegationPrompt = `You may hand work to other agents through the haliphron MCP server:
- Call list_roles to see the roles you can start an agent under, and choose by their descriptions.
- Start the agent with run_agent. Always set role: left out, the new run gets your own role.
- The new agent sees neither this conversation nor your files. Write a prompt that stands on its own. If it needs your changes, push them first and name the branch in the prompt and in base_branch.
- run_agent returns before the work is done, and the result is not sent to you. If you need it, either call get_run_result with wait_seconds until the run has ended, or, when the work may take longer than a few minutes, call schedule_agent with wait_for_runs and finish: a new run then starts with your prompt when those runs are done. Waiting yourself uses your own time limit and holds the place another run could start in.
Do this when your instructions ask for it, or when another role clearly fits a part of the task better than yours. Otherwise do the work yourself.
`

// renderRoleConfig is the role's files plus the documents the control plane
// renders from the role itself, each under its reserved key.
//
// The reserved keys are taken off the operator's own files unconditionally,
// not only when the role has something to render there. A file left under one
// of those names would be read by the pod as the control plane's document — an
// operator-supplied plugins.json deciding which code the agent runs — which is
// the whole of what the reservation is for.
func (s *Service) renderRoleConfig(runID runv1.ULID, role *run.Role) (map[string]string, error) {
	rendered := map[string]string{}

	// Rendered rather than referenced: the pod reads one file and never learns
	// that a roles table exists.
	//
	// Always, and always with the repository's say written out. The pod applies
	// a default of its own to a document that is silent, and images older than
	// the change of that default would trust the repository: an image a role
	// pinned months ago must not be the reason a run's caller chooses its code.
	plugins := runv1.PluginSpec{}
	if role.Plugins != nil {
		plugins = *role.Plugins
	}
	trust := plugins.TrustsRepository()
	plugins.TrustRepositorySources = &trust
	encoded, err := json.Marshal(plugins)
	if err != nil {
		return nil, fmt.Errorf("render plugins for %s: %w", runID, err)
	}
	rendered[runv1.RoleConfigKeyPlugins] = string(encoded)

	// Only when it says something. An empty file would tell the pod the role
	// had an opinion, and the log line would say a prompt was appended when
	// nothing was.
	prompt := role.SystemPrompt
	if strings.TrimSpace(prompt) == "" {
		prompt = ""
	}
	// Only with an endpoint: without one the pod gets no haliphron server, and
	// the text would send the agent looking for tools it does not have.
	if role.Delegation && s.limits.MCPEndpoint != "" {
		// In front, so that the role has the last word on when to delegate.
		prompt = strings.TrimSpace(delegationPrompt + "\n" + prompt)
	}
	if prompt != "" {
		rendered[runv1.RoleConfigKeySystemPrompt] = prompt
	}

	reserved := []string{runv1.RoleConfigKeyPlugins, runv1.RoleConfigKeySystemPrompt}
	for _, key := range reserved {
		if _, ok := role.ConfigFiles[key]; ok {
			s.log.Warn("a role ships a file under a reserved key; it is dropped",
				"run", runID, "role", role.Name, "key", key)
		}
	}
	// Copied into a fresh map: ConfigFiles came from the decoded role and is
	// not this function's to mutate.
	merged := make(map[string]string, len(role.ConfigFiles)+len(rendered))
	for name, body := range role.ConfigFiles {
		if !slices.Contains(reserved, name) {
			merged[name] = body
		}
	}
	for name, body := range rendered {
		merged[name] = body
	}
	return merged, nil
}

// mcpConfig renders the MCP configuration, including the per-run token.
//
// The token is why this is a secret rather than a ConfigMap, and why it is
// per-run rather than global: when an agent calls run_agent, the platform has
// to know which run is calling, so the child can be bound to its parent,
// checked against the depth limit and charged to the right budget. A global
// token makes all three impossible at once. It is returned beside the document
// as well, for the caller to mark.
func (s *Service) mcpConfig(ctx context.Context, runID runv1.ULID, spec runv1.RenderedRunSpec) (
	config, runToken string, err error) {
	servers := map[string]any{}

	if s.limits.MCPEndpoint != "" {
		ttl := time.Duration(float32(runSeconds(spec))*s.limits.RunTokenTTLMultiplier) * time.Second
		token, err := s.store.CreateToken(ctx, store.Token{
			Name:      "run " + string(runID),
			Kind:      store.TokenKindRunMCP,
			Scopes:    []string{store.ScopeRunsWrite, store.ScopeRunsRead},
			RunID:     runID,
			CreatedBy: "system",
		}, ttl)
		if err != nil {
			return "", "", fmt.Errorf("mint per-run MCP token for %s: %w", runID, err)
		}
		runToken = token.Secret
		servers[runv1.PlatformMCPServer] = map[string]any{
			"type":    "http",
			"url":     s.limits.MCPEndpoint,
			"headers": map[string]string{"Authorization": "Bearer " + token.Secret},
		}
	}

	// The role's own servers are already in the spec, without header values.
	// They are rendered here too so the pod reads one file rather than merging
	// two sources with different trust levels.
	for _, srv := range spec.Runtime.MCPServers {
		entry := map[string]any{"type": srv.Transport}
		if srv.URL != "" {
			entry["url"] = srv.URL
		}
		if srv.Command != "" {
			entry["command"] = srv.Command
		}
		if len(srv.Args) > 0 {
			entry["args"] = srv.Args
		}
		servers[srv.Name] = entry
	}

	if len(servers) == 0 {
		return "", "", nil
	}
	encoded, err := json.Marshal(map[string]any{"mcpServers": servers})
	if err != nil {
		return "", "", fmt.Errorf("render MCP configuration for %s: %w", runID, err)
	}
	return string(encoded), runToken, nil
}

// bundleTTL sizes the presigned capabilities against the run's own timeout.
//
// Deliberately not "long enough to be safe": a signature that outlives the work
// it was minted for is a capability lying in a Secret, and the controller can
// ask for a fresh bundle whenever the one it holds falls short of the next
// attempt.
func (s *Service) bundleTTL(timeoutSeconds int32) time.Duration {
	multiplier := s.timings.ArtifactTTLMultiplier
	if multiplier <= 0 {
		multiplier = 2
	}
	if timeoutSeconds <= 0 {
		timeoutSeconds = 3600
	}
	return time.Duration(float32(timeoutSeconds)*multiplier) * time.Second
}

// runSeconds is how long a run's pod may work: its timeout, and for a run with
// a session the session's lifetime on top, since a later turn starts up to
// that late and has a timeout of its own. Every credential and signature the
// run carries is sized on it (Cluster API §10a), or a session's later turns
// would find them expired.
func runSeconds(spec runv1.RenderedRunSpec) int32 {
	seconds := spec.Runtime.TimeoutSeconds
	if spec.Session != nil {
		seconds += spec.Session.MaxLifetimeSeconds
	}
	return seconds
}
