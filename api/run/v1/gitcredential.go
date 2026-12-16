package v1

import (
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Git credentials that expire: a GitHub App installation token lives an hour,
// and a run — a session above all — may live for many. The token the lease
// carried is what the pod starts with; a fresh one is asked for through the
// controller whenever the one in hand is near its end (agent runtime contract
// §12, Cluster API §10b). The pod never reaches the backend for it.

// CallbackPathGitCredential is the pod's request for a fresh token of one
// scope: GET, named by QueryRunID and QueryScope, answered with a
// GitCredential. Only a scope whose SecretKeyGitTokens entry has an ExpiresAt
// is asked for; a token that does not expire is never refreshed.
const CallbackPathGitCredential = "/git-credential"

// QueryScope names the scope of a git credential request: a key of
// SecretKeyGitTokens.
const QueryScope = "scope"

// GitCredentialRefreshMargin is how long before its expiry a token is
// replaced. Both sides apply it: the pod asks once a token has less than this
// left, and the backend hands back a token it already minted only when it has
// more. Fifteen minutes covers a clone or a push that started on the old one.
const GitCredentialRefreshMargin = 15 * time.Minute

// GitCredential is a token for one scope and when it stops working.
//
// +kubebuilder:object:generate=false
type GitCredential struct {
	Scope     string    `json:"scope"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// GitScope is the key of a SecretKeyGitTokens entry: host[:port] for a token
// that opens a whole host as far as git is concerned, or host[:port]/owner for
// one that opens only repositories under that owner — a GitHub App token is
// minted per installation, and an installation is one owner.
func GitScope(host, owner string) string {
	if owner == "" {
		return host
	}
	return host + "/" + owner
}

// ParseGitScope splits a scope into its host and owner, refusing anything a
// credential helper could not match safely: no scheme, no credentials, no
// quote or whitespace, at most one path segment.
func ParseGitScope(scope string) (host, owner string, err error) {
	if scope == "" || strings.ContainsAny(scope, "'\"\\ \t\r\n@?#") {
		return "", "", fmt.Errorf("git token scope %q is unusable", scope)
	}
	host, owner, _ = strings.Cut(scope, "/")
	if host == "" || strings.Contains(owner, "/") || strings.HasPrefix(owner, ".") {
		return "", "", fmt.Errorf("git token scope %q is not host or host/owner", scope)
	}
	if parsed, err := url.Parse("https://" + host); err != nil || parsed.Host != host {
		return "", "", fmt.Errorf("git token scope %q has an unusable host", scope)
	}
	return host, owner, nil
}

// RepoOwner is the host[:port] and the first path segment of a repository URL:
// what GitScope is built from, and what a credential helper given the request
// path matches a scope against. owner is empty when the URL has no path.
func RepoOwner(repoURL string) (host, owner string) {
	parsed, err := url.Parse(strings.TrimSpace(repoURL))
	if err != nil {
		return "", ""
	}
	owner, _, _ = strings.Cut(strings.TrimPrefix(parsed.Path, "/"), "/")
	return parsed.Host, owner
}

// Refreshable reports whether an entry is one the pod may ask to replace.
func (t GitHostToken) Refreshable() bool { return t.ExpiresAt != nil }
