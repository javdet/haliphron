package app

import (
	"context"
	"errors"
	"strings"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// The single model credential of the API before keys had names: GET and PUT
// /model-credential. It is now the default key of the installation's default
// agent, and the two calls are kept so scripts written against them still work.
// Everything else is in modelcredentials.go.

// Model credential types, as the public API spells them.
const (
	// ModelCredentialAPIKey is a provider API key, or a gateway's token: what
	// claude-code reads from ANTHROPIC_API_KEY / ANTHROPIC_AUTH_TOKEN and codex
	// from OPENAI_API_KEY.
	ModelCredentialAPIKey = "api_key"
	// ModelCredentialOAuthToken is a Claude subscription token from
	// `claude setup-token`. It authenticates claude-code only.
	ModelCredentialOAuthToken = "oauth_token"
	// ModelCredentialCodexAccessToken is an access token of a ChatGPT
	// workspace. It authenticates codex only.
	ModelCredentialCodexAccessToken = "codex_access_token"
)

// modelCredentialTypes is every type, in the order messages name them.
var modelCredentialTypes = []string{
	ModelCredentialAPIKey, ModelCredentialOAuthToken, ModelCredentialCodexAccessToken,
}

// tokenAgent is the one agent a type of credential works with, and empty for
// an API key. It is runv1.SubscriptionTokenAgent for a type.
func tokenAgent(typ string) runv1.AgentType {
	switch typ {
	case ModelCredentialOAuthToken:
		return runv1.AgentClaudeCode
	case ModelCredentialCodexAccessToken:
		return runv1.AgentCodex
	default:
		return ""
	}
}

// tokenName is what messages call a type of credential.
func tokenName(typ string) string {
	switch typ {
	case ModelCredentialOAuthToken:
		return "a Claude subscription OAuth token"
	case ModelCredentialCodexAccessToken:
		return "a Codex access token"
	default:
		return "an API key"
	}
}

// ModelCredential is the state of the default agent's default key, value
// excluded.
type ModelCredential struct {
	// Name is the credential's name. Empty when the default agent has no
	// default key.
	Name string
	// SecretName is the stored secret the key's value is in. When there is no
	// key, it is the secret HALIPHRON_LLM_SECRET names, which is adopted as
	// the first key once it is stored.
	SecretName string
	Configured bool
	// Kind is managed or referenced.
	Kind string
	// Type is one of modelCredentialTypes, derived from the value. Empty when
	// the value is not here to look at.
	Type string
	Ref  string
	// BaseURL is the gateway the credential belongs to, in the form
	// runv1.NormalizeModelEndpoint gives it.
	BaseURL   string
	UpdatedAt *time.Time
	// Problem is why the key will not reach a pod, in words an operator can
	// act on. Empty when leases will carry it.
	Problem string
}

// ModelCredentialRequest sets the key. Exactly one of Value and Ref. BaseURL
// is set together with the key, and a request that leaves it empty clears it.
type ModelCredentialRequest struct {
	Type    string
	Value   string
	Ref     string
	BaseURL string
}

// ModelCredential reports the default agent's default key.
func (s *Service) ModelCredential(ctx context.Context) (ModelCredential, error) {
	if err := s.adoptModelCredential(ctx); err != nil {
		return ModelCredential{}, err
	}
	defaults, err := s.store.ModelCredentialDefaults(ctx)
	if err != nil {
		return ModelCredential{}, err
	}
	name := defaults[s.defaults.Agent]
	if name == "" {
		out := ModelCredential{SecretName: s.limits.LLMAPIKeySecret}
		if out.SecretName == "" && len(defaults) == 0 {
			out.Problem = "no model credential is stored, and the deployment names no secret to adopt " +
				"(HALIPHRON_LLM_SECRET is empty), so no run receives a model key"
		}
		return out, nil
	}

	cred, err := s.store.ModelCredentialByName(ctx, name)
	if err != nil {
		return ModelCredential{}, err
	}
	info := s.inspectModelCredential(ctx, cred)
	updated := cred.UpdatedAt
	return ModelCredential{
		Name: cred.Name, SecretName: cred.SecretName, Configured: true,
		Kind: cred.Kind, Type: info.Type, Ref: cred.RefURI, BaseURL: cred.Endpoint,
		UpdatedAt: &updated, Problem: info.Problem,
	}, nil
}

// PutModelCredential replaces the default agent's default key. When that agent
// has none, it creates the key AdoptedModelCredentialName under the secret
// HALIPHRON_LLM_SECRET names, for every agent the key works with, and makes it
// the default of each of them that has none.
func (s *Service) PutModelCredential(ctx context.Context, req ModelCredentialRequest, by string) (ModelCredential, error) {
	if err := s.adoptModelCredential(ctx); err != nil {
		return ModelCredential{}, err
	}
	if strings.TrimSpace(req.Value) == "" && strings.TrimSpace(req.Ref) == "" {
		// The named API keeps the value when neither is sent; this one never
		// did, and a script that sends nothing is a mistake.
		return ModelCredential{}, &run.InvalidRequestError{Field: "value",
			Detail: "either value or ref is required"}
	}
	defaults, err := s.store.ModelCredentialDefaults(ctx)
	if err != nil {
		return ModelCredential{}, err
	}

	// A subscription token is for one agent only; any other key is for
	// every agent, as the single key was.
	agents := runv1.AgentTypes
	only := tokenAgent(req.Type)
	if only != "" {
		agents = []runv1.AgentType{only}
	}

	name := defaults[s.defaults.Agent]
	if name == "" {
		name = AdoptedModelCredentialName
	}
	existing, err := s.store.ModelCredentialByName(ctx, name)
	switch {
	case err == nil:
		if only == "" {
			agents = existing.Agents
		}
	case errors.Is(err, store.ErrNotFound):
		if s.limits.LLMAPIKeySecret == "" {
			return ModelCredential{}, &run.InvalidRequestError{Field: "",
				Detail: "the deployment names no model credential secret (HALIPHRON_LLM_SECRET is empty); " +
					"store a named key under /api/v1/model-credentials instead"}
		}
	default:
		return ModelCredential{}, err
	}

	w, err := s.modelCredentialWrite(ctx, name, NamedModelCredentialRequest{
		Type: req.Type, Value: req.Value, Ref: req.Ref, BaseURL: req.BaseURL,
		Agents: agents, Description: existing.Description,
	}, by)
	if err != nil {
		return ModelCredential{}, err
	}
	if existing.Name == "" {
		// A new key is stored under the name the deployment configured,
		// which is where a key stored before this API would have been.
		w.SecretName = s.limits.LLMAPIKeySecret
	}
	if _, err := s.store.PutModelCredential(ctx, w); err != nil {
		return ModelCredential{}, modelCredentialError(err)
	}
	for _, agent := range w.Agents {
		if defaults[agent] != "" {
			continue
		}
		if err := s.store.SetModelCredentialDefault(ctx, agent, name, by); err != nil {
			return ModelCredential{}, modelCredentialError(err)
		}
	}
	return s.ModelCredential(ctx)
}

func modelCredentialType(value string) string {
	switch {
	case runv1.IsClaudeOAuthToken(value):
		return ModelCredentialOAuthToken
	case runv1.IsCodexAccessToken(value):
		return ModelCredentialCodexAccessToken
	default:
		return ModelCredentialAPIKey
	}
}

// mismatchDetail explains a value of type got sent as type declared.
func mismatchDetail(declared, got string) string {
	switch {
	case got != ModelCredentialAPIKey:
		return "this is " + tokenName(got) + ", not " + tokenName(declared) + "; choose " + got
	case declared == ModelCredentialCodexAccessToken:
		return "this is not a Codex access token: those start with " + runv1.CodexAccessTokenPrefix +
			" or are a JWT issued by OpenAI for Codex, and come from the ChatGPT workspace's access tokens page. " +
			"For an API key choose " + ModelCredentialAPIKey
	default:
		return "this is not a Claude OAuth token: those start with " + runv1.ClaudeOAuthTokenPrefix +
			" and come from `claude setup-token`. For an API key choose " + ModelCredentialAPIKey
	}
}
