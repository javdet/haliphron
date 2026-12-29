package v1

import (
	"encoding/base64"
	"testing"
)

// jwt is an unsigned token with these claims: the predicate reads the issuer
// and leaves the signature to the provider.
func jwt(claims string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"RS256"}`)) + "." + enc([]byte(claims)) + "." + enc([]byte("signature"))
}

func TestASubscriptionTokenIsToldFromAnAPIKeyByItsValue(t *testing.T) {
	for name, tc := range map[string]struct {
		value string
		want  AgentType
	}{
		"a Claude token":             {"sk-ant-oat01-abc", AgentClaudeCode},
		"a Codex token":              {"at-abc", AgentCodex},
		"a Codex token with newline": {" at-abc\n", AgentCodex},
		"a Codex JWT":                {jwt(`{"iss":"https://chatgpt.com/codex-backend/agent-identity"}`), AgentCodex},
		"an Anthropic key":           {"sk-ant-api03-abc", ""},
		"an OpenAI key":              {"sk-proj-abc", ""},
		// A gateway may issue JWTs as its keys. Taken for a Codex token, such
		// a key would stop working on upgrade.
		"a gateway's JWT":          {jwt(`{"iss":"https://gateway.example.com"}`), ""},
		"a JWT without an issuer":  {jwt(`{"sub":"team"}`), ""},
		"three parts and no JSON":  {"a.b.c", ""},
		"nothing":                  {"", ""},
		"the prefix in the middle": {"sk-at-abc", ""},
	} {
		if got := SubscriptionTokenAgent(tc.value); got != tc.want {
			t.Errorf("%s: agent %q, want %q", name, got, tc.want)
		}
	}
}
