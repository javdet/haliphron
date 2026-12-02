package app

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// Model credentials: several named model keys instead of one.
//
// Each key lists the agents it may be used with. Each agent has at most one
// default key, which its runs get when their role names none. A role may name
// a key of its own, and that key must list the role's agent.
//
// The key is chosen once, at admission, and written on the run. The lease
// then hands that key's value to the pod as llm-api-key, exactly as it handed
// the single key before, so nothing past the backend changed.
//
// A run cannot choose its key. Only a role can, and only an operator writes
// roles: run_agent is called by agents too, and an agent must not be able to
// move its work onto a more expensive key.

// AdoptedModelCredentialName is what the single key of an installation that
// predates model credentials is called once it becomes the first credential.
const AdoptedModelCredentialName = "default"

// modelCredentialSecretPrefix starts the name of the secret that holds a new
// credential's value. The adopted key keeps the secret it already had.
const modelCredentialSecretPrefix = "model-credential-"

// MaxModelCredentialDescriptionBytes matches the column.
const MaxModelCredentialDescriptionBytes = 1024

var modelCredentialNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ModelCredentialName admits what the model_credentials table admits.
func ModelCredentialName(name string) error {
	if !modelCredentialNamePattern.MatchString(name) {
		return fmt.Errorf("%q is not a usable name: 1 to 63 lowercase letters, digits and dashes, "+
			"starting and ending with a letter or digit", name)
	}
	return nil
}

// ModelCredentialInfo is a stored key as the API shows it.
type ModelCredentialInfo struct {
	store.ModelCredential
	// Type is ModelCredentialAPIKey or ModelCredentialOAuthToken, read from
	// the value. Empty when the value is not here to read: a reference, or a
	// value this process cannot decrypt.
	Type string
	// Problem is why the key will not reach a pod, in words an operator can
	// act on. Empty when leases will carry it.
	Problem string
}

// ModelCredentials is every key and every agent's default.
type ModelCredentials struct {
	Credentials []ModelCredentialInfo
	Defaults    map[runv1.AgentType]string
}

// ModelCredentials lists the keys without resolving anything outside this
// process.
func (s *Service) ModelCredentials(ctx context.Context) (ModelCredentials, error) {
	if err := s.adoptModelCredential(ctx); err != nil {
		return ModelCredentials{}, err
	}
	stored, err := s.store.ListModelCredentials(ctx)
	if err != nil {
		return ModelCredentials{}, err
	}
	defaults, err := s.store.ModelCredentialDefaults(ctx)
	if err != nil {
		return ModelCredentials{}, err
	}
	out := ModelCredentials{Defaults: defaults, Credentials: make([]ModelCredentialInfo, 0, len(stored))}
	for _, m := range stored {
		out.Credentials = append(out.Credentials, s.inspectModelCredential(ctx, m))
	}
	return out, nil
}

// inspectModelCredential decrypts a key to classify it. Only the class leaves.
// The lease decrypts the same row the same way, so a key reported healthy is
// one a lease can resolve.
func (s *Service) inspectModelCredential(ctx context.Context, m store.ModelCredential) ModelCredentialInfo {
	out := ModelCredentialInfo{ModelCredential: m}
	value, _, err := s.store.ResolveModelCredential(ctx, m.Name)
	switch {
	case err == nil:
		out.Type = modelCredentialType(string(value))
	case errors.Is(err, store.ErrSecretNotManaged):
		out.Problem = "the credential is a reference, and the backend does not resolve references; " +
			"leases cannot carry it. Store the value here instead"
	case errors.Is(err, store.ErrNoKEK):
		out.Problem = "no key encryption key is configured, so the stored value cannot be decrypted"
	default:
		// A KEK mismatch or a corrupt row. The message names the key ids,
		// which is what the operator needs, and never the value.
		out.Problem = err.Error()
	}
	return out
}

// NamedModelCredentialRequest creates or changes one key.
//
// Value or Ref sets the key, with Type saying which kind it is and BaseURL
// the gateway it goes to; a request that leaves BaseURL empty clears it. A
// request with neither, for a key that exists, changes only Agents and
// Description and keeps the value and its gateway.
type NamedModelCredentialRequest struct {
	Type        string
	Value       string
	Ref         string
	BaseURL     string
	Agents      []runv1.AgentType
	Description string
}

// PutNamedModelCredential creates a key or replaces it.
func (s *Service) PutNamedModelCredential(ctx context.Context, name string, req NamedModelCredentialRequest,
	by string) (ModelCredentialInfo, error) {

	if err := ModelCredentialName(name); err != nil {
		return ModelCredentialInfo{}, &run.InvalidRequestError{Field: "name", Detail: err.Error()}
	}
	if err := s.adoptModelCredential(ctx); err != nil {
		return ModelCredentialInfo{}, err
	}
	w, err := s.modelCredentialWrite(ctx, name, req, by)
	if err != nil {
		return ModelCredentialInfo{}, err
	}
	stored, err := s.store.PutModelCredential(ctx, w)
	if err != nil {
		return ModelCredentialInfo{}, modelCredentialError(err)
	}
	return s.inspectModelCredential(ctx, stored), nil
}

// modelCredentialWrite checks a request and turns it into a store write.
func (s *Service) modelCredentialWrite(ctx context.Context, name string, req NamedModelCredentialRequest,
	by string) (store.ModelCredentialWrite, error) {

	agents, err := normalizeAgents(req.Agents)
	if err != nil {
		return store.ModelCredentialWrite{}, err
	}
	description := strings.TrimSpace(req.Description)
	if n := len(description); n > MaxModelCredentialDescriptionBytes {
		return store.ModelCredentialWrite{}, &run.InvalidRequestError{Field: "description", Detail: fmt.Sprintf(
			"%d bytes is over the %d-byte limit", n, MaxModelCredentialDescriptionBytes)}
	}
	w := store.ModelCredentialWrite{
		Name: name, SecretName: modelCredentialSecretPrefix + name,
		Agents: agents, Description: description, By: by,
	}

	value, ref := strings.TrimSpace(req.Value), strings.TrimSpace(req.Ref)
	if value == "" && ref == "" {
		// Only the list of agents and the description change. The key must
		// exist, and its gateway is not touched: the gateway is changed only
		// together with the key it belongs to.
		existing, err := s.store.ModelCredentialByName(ctx, name)
		if errors.Is(err, store.ErrNotFound) {
			return store.ModelCredentialWrite{}, &run.InvalidRequestError{Field: "value",
				Detail: "either value or ref is required for a new credential"}
		}
		if err != nil {
			return store.ModelCredentialWrite{}, err
		}
		if strings.TrimSpace(req.BaseURL) != "" {
			return store.ModelCredentialWrite{}, &run.InvalidRequestError{Field: "base_url",
				Detail: "the gateway is changed only together with the key; send the key again with it"}
		}
		if info := s.inspectModelCredential(ctx, existing); info.Type == ModelCredentialOAuthToken {
			if err := oauthAgents(agents); err != nil {
				return store.ModelCredentialWrite{}, err
			}
		}
		return w, nil
	}

	if req.Type != ModelCredentialAPIKey && req.Type != ModelCredentialOAuthToken {
		return store.ModelCredentialWrite{}, &run.InvalidRequestError{Field: "type",
			Detail: "type is " + ModelCredentialAPIKey + " or " + ModelCredentialOAuthToken}
	}
	baseURL, err := runv1.NormalizeModelEndpoint(req.BaseURL)
	if err != nil {
		return store.ModelCredentialWrite{}, &run.InvalidRequestError{Field: "base_url", Detail: err.Error()}
	}
	if req.Type == ModelCredentialOAuthToken {
		if baseURL != "" {
			// A subscription token is good at Anthropic and nowhere else. Sent
			// to a gateway it is a 401 at best, and at worst the token handed
			// to whoever runs the gateway.
			return store.ModelCredentialWrite{}, &run.InvalidRequestError{Field: "base_url",
				Detail: "a Claude subscription OAuth token authenticates to Anthropic only and cannot be " +
					"sent to a gateway; leave base_url empty, or store the gateway's API key as " + ModelCredentialAPIKey}
		}
		if err := oauthAgents(agents); err != nil {
			return store.ModelCredentialWrite{}, err
		}
	}
	w.Endpoint = baseURL

	switch {
	case value != "" && ref != "":
		return store.ModelCredentialWrite{}, &run.InvalidRequestError{Field: "value",
			Detail: "a credential is either managed or referenced, not both"}
	case value != "":
		// The pod tells the two kinds apart by prefix whatever is declared, so
		// a mismatch is a paste into the wrong box. Refused now rather than
		// becoming a 401 in a pod.
		if got := modelCredentialType(value); got != req.Type {
			return store.ModelCredentialWrite{}, &run.InvalidRequestError{Field: "value",
				Detail: mismatchDetail(req.Type)}
		}
		w.Value = []byte(value)
	default:
		// A reference cannot be checked against its type; the pod classifies
		// whatever arrives.
		w.Ref = ref
	}
	return w, nil
}

// normalizeAgents checks a key's list of agents and puts it in the one order
// the API reports.
func normalizeAgents(agents []runv1.AgentType) ([]runv1.AgentType, error) {
	if len(agents) == 0 {
		return nil, &run.InvalidRequestError{Field: "agents",
			Detail: "name at least one agent the key is for"}
	}
	for i, a := range agents {
		if !a.Known() {
			return nil, &run.InvalidRequestError{Field: fmt.Sprintf("agents[%d]", i),
				Detail: fmt.Sprintf("%q is not an agent; the agents are %s", a, agentList())}
		}
	}
	out := make([]runv1.AgentType, 0, len(agents))
	for _, a := range runv1.AgentTypes {
		if slices.Contains(agents, a) {
			out = append(out, a)
		}
	}
	return out, nil
}

// oauthAgents refuses a subscription token listed for an agent other than
// claude-code: no other CLI can use it.
func oauthAgents(agents []runv1.AgentType) error {
	for _, a := range agents {
		if a != runv1.AgentClaudeCode {
			return &run.InvalidRequestError{Field: "agents", Detail: fmt.Sprintf(
				"a Claude subscription OAuth token works with %s only, not with %s",
				runv1.AgentClaudeCode, a)}
		}
	}
	return nil
}

func agentList() string {
	names := make([]string, 0, len(runv1.AgentTypes))
	for _, a := range runv1.AgentTypes {
		names = append(names, string(a))
	}
	return strings.Join(names, ", ")
}

// DeleteModelCredential removes a key and its value. A key that is an agent's
// default, that a role names, or that an unfinished run was admitted with, is
// refused with what uses it.
func (s *Service) DeleteModelCredential(ctx context.Context, name string) error {
	return modelCredentialError(s.store.DeleteModelCredential(ctx, name))
}

// SetDefaultModelCredential makes a key the default for an agent.
func (s *Service) SetDefaultModelCredential(ctx context.Context, agent runv1.AgentType, name, by string) error {
	if !agent.Known() {
		return &run.InvalidRequestError{Field: "agent",
			Detail: fmt.Sprintf("%q is not an agent; the agents are %s", agent, agentList())}
	}
	if err := s.adoptModelCredential(ctx); err != nil {
		return err
	}
	err := s.store.SetModelCredentialDefault(ctx, agent, name, by)
	if errors.Is(err, store.ErrNotFound) {
		return &run.InvalidRequestError{Field: "credential", Detail: fmt.Sprintf("no model credential named %q", name)}
	}
	return modelCredentialError(err)
}

// UnsetDefaultModelCredential leaves an agent without a default key. Its runs
// then need a role that names one.
func (s *Service) UnsetDefaultModelCredential(ctx context.Context, agent runv1.AgentType) error {
	if !agent.Known() {
		return &run.InvalidRequestError{Field: "agent",
			Detail: fmt.Sprintf("%q is not an agent; the agents are %s", agent, agentList())}
	}
	return s.store.UnsetModelCredentialDefault(ctx, agent)
}

// ModelCredentialStats sums the runs admitted with each key.
func (s *Service) ModelCredentialStats(ctx context.Context, since *time.Time) ([]store.ModelCredentialStats, error) {
	return s.store.ModelCredentialStats(ctx, since)
}

// modelCredentialError turns the store's refusals into the ones the API
// reports. An in-use refusal passes through as it is.
func modelCredentialError(err error) error {
	var agent *store.ModelCredentialAgentError
	if errors.As(err, &agent) {
		return &run.InvalidRequestError{Field: "agent", Detail: fmt.Sprintf(
			"model credential %q is not for %s; add the agent to the credential first", agent.Name, agent.Agent)}
	}
	return err
}

// adoptModelCredential makes the key of an installation that predates model
// credentials — the secret HALIPHRON_LLM_SECRET names — the first credential
// and the default for every agent it works with, so an upgrade changes no
// run's key.
//
// It runs on the paths that read credentials rather than once at startup, so
// a key stored after the process started is adopted too. Once any credential
// exists it never runs again in this process.
func (s *Service) adoptModelCredential(ctx context.Context) error {
	if s.modelCredentialsAdopted.Load() {
		return nil
	}
	has, err := s.store.HasModelCredentials(ctx)
	if err != nil {
		return err
	}
	if has {
		s.modelCredentialsAdopted.Store(true)
		return nil
	}
	secret := s.limits.LLMAPIKeySecret
	if secret == "" {
		return nil
	}

	// A subscription token works with claude-code only. Anything else —
	// an API key, a reference, a value this process cannot read — is given
	// to every agent, which is what the single key was.
	agents := runv1.AgentTypes
	value, err := s.store.ResolveSecret(ctx, secret)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil
	case err == nil && runv1.IsClaudeOAuthToken(string(value)):
		agents = []runv1.AgentType{runv1.AgentClaudeCode}
	}

	adopted, err := s.store.AdoptModelCredential(ctx, AdoptedModelCredentialName, secret, agents, "system")
	if err != nil {
		return err
	}
	if adopted {
		s.log.Info("the installation's model key became the model credential "+AdoptedModelCredentialName,
			"secret", secret)
	}
	s.modelCredentialsAdopted.Store(true)
	return nil
}

// chooseModelCredential picks the key for a run at admission: the role's, if
// it names one, or else the agent's default. Empty means there is none, and
// the run is admitted anyway: its pod refuses it with a message that says
// where to store a key, as it did before keys had names.
func (s *Service) chooseModelCredential(ctx context.Context, role *run.Role, agent runv1.AgentType) (string, error) {
	if err := s.adoptModelCredential(ctx); err != nil {
		return "", err
	}
	if role != nil && role.ModelCredential != "" {
		cred, err := s.store.ModelCredentialByName(ctx, role.ModelCredential)
		if errors.Is(err, store.ErrNotFound) {
			return "", &run.InvalidRequestError{Field: "role", Detail: fmt.Sprintf(
				"role %q uses model credential %q, which does not exist; fix the role", role.Name, role.ModelCredential)}
		}
		if err != nil {
			return "", err
		}
		if !cred.Allows(agent) {
			return "", &run.InvalidRequestError{Field: "agent", Detail: fmt.Sprintf(
				"role %q uses model credential %q, which is not for agent %s; "+
					"leave the agent to the role, or use another role", role.Name, cred.Name, agent)}
		}
		return cred.Name, nil
	}
	defaults, err := s.store.ModelCredentialDefaults(ctx)
	if err != nil {
		return "", err
	}
	return defaults[agent], nil
}

// leaseModelCredential resolves the key a run is leased with into secrets.
//
// A run admitted before keys had names, or while its agent had no default,
// has none written on it, and gets its agent's default as it is now.
func (s *Service) leaseModelCredential(ctx context.Context, runID runv1.ULID, secrets map[string]string) error {
	name, agent, err := s.store.RunModelCredential(ctx, runID)
	if err != nil {
		return fmt.Errorf("read the model credential of %s: %w", runID, err)
	}
	if name == "" {
		if err := s.adoptModelCredential(ctx); err != nil {
			return err
		}
		defaults, err := s.store.ModelCredentialDefaults(ctx)
		if err != nil {
			return err
		}
		if name = defaults[agent]; name == "" {
			// Not a lease failure: the run is leased without the key and the
			// pod refuses it in its validate phase, with a message that points
			// at Secrets → Model credentials. The UI warns about the same
			// absence before any run is tried.
			return nil
		}
	}

	// The key and its endpoint come out of one read, so a lease never pairs a
	// new key with an old endpoint.
	value, endpoint, err := s.store.ResolveModelCredential(ctx, name)
	switch {
	case err == nil:
		secrets[runv1.SecretKeyLLMAPIKey] = string(value)
		if endpoint != "" {
			secrets[runv1.SecretKeyLLMBaseURL] = endpoint
		}
		return nil
	case errors.Is(err, store.ErrNotFound):
		// Deleting a key is refused while an unfinished run uses it, so this
		// is a race with that check. The pod says what is missing.
		s.log.Warn("the model credential a run was admitted with no longer exists",
			"run", runID, "credential", name)
		return nil
	default:
		return fmt.Errorf("resolve model credential %s: %w", name, err)
	}
}

// validateRoleModelCredential checks the key a role names: the role names its
// agent too, and the key exists and is for that agent.
func (s *Service) validateRoleModelCredential(ctx context.Context, parsed roleSpec) error {
	name := parsed.ModelCredential
	if name == "" {
		return nil
	}
	if parsed.Agent == "" {
		return &run.InvalidRequestError{Field: "modelCredential",
			Detail: "a role that chooses a model credential chooses its agent too: a key works with some agents only"}
	}
	if err := s.adoptModelCredential(ctx); err != nil {
		return err
	}
	cred, err := s.store.ModelCredentialByName(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return &run.InvalidRequestError{Field: "modelCredential",
			Detail: fmt.Sprintf("no model credential named %q; store it under Secrets first", name)}
	}
	if err != nil {
		return err
	}
	if !cred.Allows(parsed.Agent) {
		return &run.InvalidRequestError{Field: "modelCredential", Detail: fmt.Sprintf(
			"model credential %q is not for agent %s", name, parsed.Agent)}
	}
	return nil
}
