// Package githubapp mints GitHub App installation tokens: one hour, a named
// set of repositories, a named set of permissions.
//
// That is the whole reason it exists. A token an operator stored is as wide as
// the account that made it and lives until somebody revokes it; a token minted
// here for a run opens that run's repositories, with contents and pull
// requests and nothing else, for an hour, and is revoked when the run ends.
// The agent pod is untrusted code and can read whatever token it holds, so the
// width and the lifetime of that token are the damage a leak can do.
//
// The App's private key never leaves the backend. Only the installation tokens
// do, in a lease or in a refresh, and neither is logged here: errors carry
// GitHub's message and status, never a request or response body with a token.
package githubapp

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultHost is the host an App is for when its configuration names none.
const DefaultHost = "github.com"

const (
	// requestTimeout bounds one call. A lease waits on mints, and a forge that
	// accepts the connection and never answers must not hold the lease past
	// its ack deadline.
	requestTimeout = 10 * time.Second
	// installationTTL is how long an owner's installation id is trusted
	// without asking again. An App removed from an owner shows up sooner, as
	// a refused mint, which drops the entry.
	installationTTL = time.Hour
	// jwtLifetime is under GitHub's ten-minute ceiling with room for clock
	// skew on our side; iat is backdated for skew on theirs.
	jwtLifetime = 9 * time.Minute
	jwtBackdate = 60 * time.Second
	apiVersion  = "2022-11-28"
)

// ErrNotInstalled is an owner the App is not installed on, or a repository
// the installation was not given. Permanent: no repeat installs it.
var ErrNotInstalled = errors.New("the GitHub App is not installed on this repository's owner")

// Error is a refusal from GitHub.
type Error struct {
	Op      string
	Status  int
	Message string
	// Permanent means a repeat will be refused the same way: a key GitHub
	// does not accept, a repository the installation was not given, a
	// permission the App does not have.
	Permanent bool
}

func (e *Error) Error() string {
	return fmt.Sprintf("github app: %s: %d %s", e.Op, e.Status, e.Message)
}

// IsPermanent reports whether err is a refusal no repeat will change.
func IsPermanent(err error) bool {
	if errors.Is(err, ErrNotInstalled) {
		return true
	}
	var e *Error
	return errors.As(err, &e) && e.Permanent
}

// Config is an App's identity.
type Config struct {
	// AppID is the App's numeric id or its client id (Iv1.…); either is a
	// valid JWT issuer.
	AppID string `json:"appID"`
	// PrivateKey is the PEM the App's settings page generated, PKCS#1 or
	// PKCS#8.
	PrivateKey string `json:"privateKey"`
	// Host is github.com or a GitHub Enterprise Server host. Empty is
	// github.com.
	Host string `json:"host,omitempty"`
	// AllowWorkflows adds workflows: write to every token, which GitHub
	// requires of a push that changes .github/workflows. Off by default: it
	// lets an agent change what CI runs with the repository's secrets.
	AllowWorkflows bool `json:"allowWorkflows,omitempty"`
}

// Validate checks the configuration without reaching GitHub.
func (c Config) Validate() error {
	if strings.TrimSpace(c.AppID) == "" {
		return errors.New("an App id or client id is required")
	}
	if strings.ContainsAny(c.AppID, " \t\r\n\"") {
		return errors.New("the App id has whitespace in it")
	}
	if _, err := parseKey(c.PrivateKey); err != nil {
		return err
	}
	if c.Host != "" {
		if u, err := url.Parse("https://" + c.Host); err != nil || u.Host != c.Host {
			return fmt.Errorf("host %q is not a host name", c.Host)
		}
	}
	return nil
}

// Fingerprint identifies a configuration without revealing the key, so that a
// cached App is rebuilt when any of it changes.
func (c Config) Fingerprint() string {
	sum := sha256.Sum256([]byte(c.AppID + "\x00" + c.PrivateKey + "\x00" + c.HostName() +
		"\x00" + strconv.FormatBool(c.AllowWorkflows)))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// HostName is Host, defaulted.
func (c Config) HostName() string {
	if c.Host == "" {
		return DefaultHost
	}
	return strings.ToLower(c.Host)
}

// Token is a minted installation token.
type Token struct {
	Value          string
	ExpiresAt      time.Time
	InstallationID int64
	// Repositories and Permissions are what GitHub says the token carries,
	// which is what is recorded, rather than what was asked for.
	Repositories []string
	Permissions  map[string]string
}

// App mints tokens for one GitHub App on one host. Safe for concurrent use.
type App struct {
	cfg   Config
	key   *rsa.PrivateKey
	api   string
	http  *http.Client
	clock func() time.Time

	mu       sync.Mutex
	jwt      string
	jwtUntil time.Time
	installs map[string]installation
}

type installation struct {
	id int64
	at time.Time
}

// Option adjusts an App, for tests.
type Option func(*App)

// WithAPI replaces the API root.
func WithAPI(root string) Option { return func(a *App) { a.api = strings.TrimSuffix(root, "/") } }

// WithHTTP replaces the transport.
func WithHTTP(c *http.Client) Option { return func(a *App) { a.http = c } }

// WithClock replaces the clock.
func WithClock(f func() time.Time) Option { return func(a *App) { a.clock = f } }

// New builds an App from a validated configuration.
func New(cfg Config, opts ...Option) (*App, error) {
	key, err := parseKey(cfg.PrivateKey)
	if err != nil {
		return nil, err
	}
	a := &App{
		cfg:      cfg,
		key:      key,
		api:      APIRoot(cfg.HostName()),
		http:     &http.Client{Timeout: requestTimeout},
		clock:    time.Now,
		installs: map[string]installation{},
	}
	for _, opt := range opts {
		opt(a)
	}
	return a, nil
}

// APIRoot is the REST root of a host: api.github.com for github.com, /api/v3
// on a GitHub Enterprise Server.
func APIRoot(host string) string {
	if strings.EqualFold(host, DefaultHost) {
		return "https://api.github.com"
	}
	return "https://" + host + "/api/v3"
}

// Host is the host this App mints for, lower case.
func (a *App) Host() string { return a.cfg.HostName() }

// AllowWorkflows is Config.AllowWorkflows.
func (a *App) AllowWorkflows() bool { return a.cfg.AllowWorkflows }

// Permissions is what a run's token is minted with: metadata to read the
// repository at all; for a run that works in a repository, contents to push
// and pull requests to propose what it pushed, both the agent's to use;
// workflows only when the App was configured to grant it. A catalogue's token
// only reads.
func (a *App) Permissions(write bool) map[string]string {
	perms := map[string]string{"metadata": "read", "contents": "read"}
	if write {
		perms["contents"] = "write"
		perms["pull_requests"] = "write"
	}
	if write && a.cfg.AllowWorkflows {
		perms["workflows"] = "write"
	}
	return perms
}

// Describe is what the App says about itself and where it is installed: the
// check an operator gets when the configuration is saved.
func (a *App) Describe(ctx context.Context) (name string, owners []string, err error) {
	var app struct {
		Slug string `json:"slug"`
		Name string `json:"name"`
	}
	if err := a.call(ctx, "read the App", http.MethodGet, "/app", "", nil, &app); err != nil {
		return "", nil, err
	}
	var installs []struct {
		Account struct {
			Login string `json:"login"`
		} `json:"account"`
	}
	if err := a.call(ctx, "list installations", http.MethodGet, "/app/installations?per_page=100",
		"", nil, &installs); err != nil {
		return "", nil, err
	}
	for _, in := range installs {
		owners = append(owners, in.Account.Login)
	}
	sort.Strings(owners)
	name = app.Name
	if name == "" {
		name = app.Slug
	}
	return name, owners, nil
}

// Mint issues a token for repositories of one owner. repos are names without
// the owner, at least one: a token without a list opens every repository the
// installation has, and that is never what a run is given.
func (a *App) Mint(ctx context.Context, owner string, repos []string, perms map[string]string) (Token, error) {
	if owner == "" || len(repos) == 0 {
		return Token{}, errors.New("github app: a token is minted for named repositories of one owner")
	}
	id, err := a.installation(ctx, owner, repos[0])
	if err != nil {
		return Token{}, err
	}
	token, err := a.mint(ctx, id, repos, perms)
	var refused *Error
	if errors.As(err, &refused) && (refused.Status == http.StatusNotFound || refused.Status == http.StatusUnauthorized) {
		// The installation the cache named is gone — the App was removed and
		// perhaps installed again. Ask once more before giving up.
		a.forget(owner)
		if id, err = a.installation(ctx, owner, repos[0]); err != nil {
			return Token{}, err
		}
		token, err = a.mint(ctx, id, repos, perms)
	}
	return token, err
}

func (a *App) mint(ctx context.Context, id int64, repos []string, perms map[string]string) (Token, error) {
	body := struct {
		Repositories []string          `json:"repositories"`
		Permissions  map[string]string `json:"permissions"`
	}{repos, perms}
	var out struct {
		Token        string            `json:"token"`
		ExpiresAt    time.Time         `json:"expires_at"`
		Permissions  map[string]string `json:"permissions"`
		Repositories []struct {
			Name string `json:"name"`
		} `json:"repositories"`
	}
	path := "/app/installations/" + strconv.FormatInt(id, 10) + "/access_tokens"
	if err := a.call(ctx, "mint a token", http.MethodPost, path, "", body, &out); err != nil {
		return Token{}, err
	}
	if out.Token == "" {
		return Token{}, &Error{Op: "mint a token", Status: http.StatusOK, Message: "GitHub answered without a token"}
	}
	t := Token{Value: out.Token, ExpiresAt: out.ExpiresAt, InstallationID: id, Permissions: out.Permissions}
	for _, r := range out.Repositories {
		t.Repositories = append(t.Repositories, r.Name)
	}
	if t.ExpiresAt.IsZero() {
		t.ExpiresAt = a.clock().Add(time.Hour)
	}
	return t, nil
}

// Revoke invalidates a token, authenticating with the token itself. A token
// GitHub no longer accepts is already as revoked as it gets.
func (a *App) Revoke(ctx context.Context, token string) error {
	return a.revoke(ctx, token)
}

// RevokeToken revokes a token minted on host without the App that minted it:
// the request is authenticated by the token, so a token outlives neither a
// removed App nor a changed key.
func RevokeToken(ctx context.Context, host, token string, opts ...Option) error {
	a := &App{api: APIRoot(host), http: &http.Client{Timeout: requestTimeout}, clock: time.Now}
	for _, opt := range opts {
		opt(a)
	}
	return a.revoke(ctx, token)
}

func (a *App) revoke(ctx context.Context, token string) error {
	if token == "" {
		return errors.New("github app: no token to revoke")
	}
	err := a.call(ctx, "revoke a token", http.MethodDelete, "/installation/token", token, nil, nil)
	var refused *Error
	if errors.As(err, &refused) && refused.Status == http.StatusUnauthorized {
		return nil
	}
	return err
}

func (a *App) installation(ctx context.Context, owner, repo string) (int64, error) {
	key := strings.ToLower(owner)
	a.mu.Lock()
	cached, ok := a.installs[key]
	a.mu.Unlock()
	if ok && a.clock().Sub(cached.at) < installationTTL {
		return cached.id, nil
	}

	var out struct {
		ID int64 `json:"id"`
	}
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/installation"
	err := a.call(ctx, "find the installation", http.MethodGet, path, "", nil, &out)
	var refused *Error
	if errors.As(err, &refused) && refused.Status == http.StatusNotFound {
		return 0, fmt.Errorf("%w: %s/%s (install the App on %s and give it the repository)",
			ErrNotInstalled, owner, repo, owner)
	}
	if err != nil {
		return 0, err
	}
	a.mu.Lock()
	a.installs[key] = installation{id: out.ID, at: a.clock()}
	a.mu.Unlock()
	return out.ID, nil
}

func (a *App) forget(owner string) {
	a.mu.Lock()
	delete(a.installs, strings.ToLower(owner))
	a.mu.Unlock()
}

// call makes one request, authenticated with the App's JWT or, when token is
// set, with that installation token.
func (a *App) call(ctx context.Context, op, method, path, token string, body, out any) error {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("github app: encode %s: %w", op, err)
		}
		reader = bytes.NewReader(encoded)
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, a.api+path, reader)
	if err != nil {
		return fmt.Errorf("github app: %s: %w", op, err)
	}
	auth := "token " + token
	if token == "" {
		jwt, err := a.bearer()
		if err != nil {
			return err
		}
		auth = "Bearer " + jwt
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	req.Header.Set("User-Agent", "haliphron")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := a.http.Do(req)
	if err != nil {
		// The transport's error names the URL and nothing secret.
		return &Error{Op: op, Status: 0, Message: err.Error()}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return refusal(op, resp, raw)
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return &Error{Op: op, Status: resp.StatusCode, Message: "an answer that is not JSON"}
	}
	return nil
}

// refusal classifies an error status. Only GitHub's message is kept: an error
// body never holds a token, but it is cut short all the same.
func refusal(op string, resp *http.Response, raw []byte) error {
	var body struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(raw, &body)
	msg := body.Message
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	if len(msg) > 300 {
		msg = msg[:300]
	}
	e := &Error{Op: op, Status: resp.StatusCode, Message: msg}
	limited := resp.StatusCode == http.StatusTooManyRequests ||
		(resp.StatusCode == http.StatusForbidden &&
			(resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != "" ||
				strings.Contains(strings.ToLower(msg), "rate limit")))
	switch {
	case limited, resp.StatusCode >= 500:
		e.Permanent = false
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden,
		resp.StatusCode == http.StatusNotFound, resp.StatusCode == http.StatusUnprocessableEntity:
		e.Permanent = true
	}
	return e
}

// bearer is the App's JWT, reused until a minute before it expires.
func (a *App) bearer() (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.clock()
	if a.jwt != "" && now.Before(a.jwtUntil.Add(-time.Minute)) {
		return a.jwt, nil
	}
	var iss any = a.cfg.AppID
	if n, err := strconv.ParseInt(a.cfg.AppID, 10, 64); err == nil {
		iss = n
	}
	claims := map[string]any{
		"iat": now.Add(-jwtBackdate).Unix(),
		"exp": now.Add(jwtLifetime).Unix(),
		"iss": iss,
	}
	jwt, err := signRS256(a.key, claims)
	if err != nil {
		return "", err
	}
	a.jwt, a.jwtUntil = jwt, now.Add(jwtLifetime)
	return jwt, nil
}

func signRS256(key *rsa.PrivateKey, claims map[string]any) (string, error) {
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("github app: encode claims: %w", err)
	}
	enc := base64.RawURLEncoding
	signing := enc.EncodeToString(header) + "." + enc.EncodeToString(payload)
	digest := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("github app: sign the JWT: %w", err)
	}
	return signing + "." + enc.EncodeToString(sig), nil
}

func parseKey(pemText string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(strings.TrimSpace(pemText)))
	if block == nil {
		return nil, errors.New("the private key is not PEM: paste the whole .pem file, BEGIN and END lines included")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("the private key is neither a PKCS#1 nor a PKCS#8 RSA key")
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("the private key is not an RSA key; GitHub Apps sign with RSA")
	}
	return key, nil
}
