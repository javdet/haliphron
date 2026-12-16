package githubapp

import (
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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeGitHub struct {
	t   *testing.T
	key *rsa.PublicKey

	mu            sync.Mutex
	installations map[string]int64 // owner -> id
	lookups       int
	mints         []mintCall
	revoked       []string
	mintStatus    int
}

type mintCall struct {
	id           string
	Repositories []string          `json:"repositories"`
	Permissions  map[string]string `json:"permissions"`
}

func (f *fakeGitHub) verifyJWT(r *http.Request) bool {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(f.key, crypto.SHA256, digest[:], sig) != nil {
		return false
	}
	payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct {
		Iat, Exp int64
		Iss      any
	}
	if json.Unmarshal(payload, &claims) != nil {
		return false
	}
	now := time.Now().Unix()
	if claims.Iat > now-30 || claims.Exp > now+600 || claims.Exp <= now {
		f.t.Errorf("JWT window iat=%d exp=%d now=%d", claims.Iat, claims.Exp, now)
	}
	if claims.Iss != float64(12345) {
		f.t.Errorf("iss = %v, want the numeric App id", claims.Iss)
	}
	return true
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method == http.MethodDelete && r.URL.Path == "/installation/token" {
		tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "token ")
		f.revoked = append(f.revoked, tok)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !f.verifyJWT(r) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"A JSON web token could not be decoded"}`))
		return
	}
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/") && strings.HasSuffix(r.URL.Path, "/installation"):
		f.lookups++
		owner := strings.Split(r.URL.Path, "/")[2]
		id, ok := f.installations[owner]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/access_tokens"):
		var call mintCall
		_ = json.NewDecoder(r.Body).Decode(&call)
		call.id = strings.Split(r.URL.Path, "/")[3]
		f.mints = append(f.mints, call)
		if f.mintStatus != 0 {
			w.WriteHeader(f.mintStatus)
			_, _ = w.Write([]byte(`{"message":"refused"}`))
			return
		}
		var repos []map[string]string
		for _, name := range call.Repositories {
			repos = append(repos, map[string]string{"name": name})
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token": "ghs_minted" + call.id, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"permissions": call.Permissions, "repositories": repos,
		})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newTestApp(t *testing.T, allowWorkflows bool) (*App, *fakeGitHub) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	gh := &fakeGitHub{t: t, key: &key.PublicKey, installations: map[string]int64{"acme": 7}}
	srv := httptest.NewServer(gh)
	t.Cleanup(srv.Close)
	cfg := Config{AppID: "12345", PrivateKey: pemText, AllowWorkflows: allowWorkflows}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	app, err := New(cfg, WithAPI(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	return app, gh
}

func TestATokenIsMintedForTheNamedRepositoriesAndPermissionsOnly(t *testing.T) {
	app, gh := newTestApp(t, false)
	tok, err := app.Mint(context.Background(), "acme", []string{"api", "web"}, app.Permissions(true, true))
	if err != nil {
		t.Fatal(err)
	}
	if tok.Value != "ghs_minted7" || tok.InstallationID != 7 || tok.ExpiresAt.Before(time.Now().Add(50*time.Minute)) {
		t.Fatalf("token = %+v", tok)
	}
	call := gh.mints[0]
	if strings.Join(call.Repositories, ",") != "api,web" {
		t.Errorf("repositories = %v", call.Repositories)
	}
	want := map[string]string{"metadata": "read", "contents": "write", "pull_requests": "write"}
	if len(call.Permissions) != len(want) {
		t.Errorf("permissions = %v, want %v", call.Permissions, want)
	}
	for k, v := range want {
		if call.Permissions[k] != v {
			t.Errorf("permission %s = %q, want %q", k, call.Permissions[k], v)
		}
	}
}

func TestWorkflowsAreGrantedOnlyWhenTheAppIsConfiguredToAndTheRunWrites(t *testing.T) {
	app, _ := newTestApp(t, true)
	if app.Permissions(true, false)["workflows"] != "write" {
		t.Error("a writing run of a workflows App was not given workflows")
	}
	if _, ok := app.Permissions(false, false)["workflows"]; ok {
		t.Error("a read-only token was given workflows")
	}
	plain, _ := newTestApp(t, false)
	if _, ok := plain.Permissions(true, true)["workflows"]; ok {
		t.Error("workflows granted without being configured")
	}
	if plain.Permissions(false, false)["contents"] != "read" {
		t.Error("a read-only token can write contents")
	}
}

func TestAnInstallationIsLookedUpOncePerOwnerAndAgainWhenItIsGone(t *testing.T) {
	app, gh := newTestApp(t, false)
	ctx := context.Background()
	for range 3 {
		if _, err := app.Mint(ctx, "acme", []string{"api"}, app.Permissions(false, false)); err != nil {
			t.Fatal(err)
		}
	}
	if gh.lookups != 1 {
		t.Fatalf("lookups = %d, want 1", gh.lookups)
	}

	// Reinstalled under a new id: the cached one is refused, and the mint
	// asks again rather than failing the run.
	gh.mu.Lock()
	gh.installations["acme"] = 8
	gh.mintStatus = http.StatusNotFound
	gh.mu.Unlock()
	_, err := app.Mint(ctx, "acme", []string{"api"}, app.Permissions(false, false))
	if err == nil || gh.lookups != 2 {
		t.Fatalf("err = %v lookups = %d", err, gh.lookups)
	}
}

func TestAnOwnerWithoutTheAppIsAPermanentRefusal(t *testing.T) {
	app, _ := newTestApp(t, false)
	_, err := app.Mint(context.Background(), "stranger", []string{"x"}, app.Permissions(true, false))
	if !errors.Is(err, ErrNotInstalled) || !IsPermanent(err) {
		t.Fatalf("err = %v, want a permanent ErrNotInstalled", err)
	}
}

func TestARefusedRepositoryIsPermanentAndAnOutageIsNot(t *testing.T) {
	app, gh := newTestApp(t, false)
	gh.mintStatus = http.StatusUnprocessableEntity
	_, err := app.Mint(context.Background(), "acme", []string{"x"}, app.Permissions(true, false))
	if !IsPermanent(err) {
		t.Fatalf("422: %v, want permanent", err)
	}
	gh.mintStatus = http.StatusBadGateway
	_, err = app.Mint(context.Background(), "acme", []string{"x"}, app.Permissions(true, false))
	if err == nil || IsPermanent(err) {
		t.Fatalf("502: %v, want a transient error", err)
	}
}

func TestATokenIsMintedNeverWithoutARepositoryList(t *testing.T) {
	app, gh := newTestApp(t, false)
	if _, err := app.Mint(context.Background(), "acme", nil, app.Permissions(true, false)); err == nil {
		t.Fatal("a mint without repositories was accepted")
	}
	if len(gh.mints) != 0 {
		t.Fatal("GitHub was asked for an unscoped token")
	}
}

func TestRevokeAuthenticatesWithTheTokenItself(t *testing.T) {
	app, gh := newTestApp(t, false)
	if err := app.Revoke(context.Background(), "ghs_abc"); err != nil {
		t.Fatal(err)
	}
	if len(gh.revoked) != 1 || gh.revoked[0] != "ghs_abc" {
		t.Fatalf("revoked = %v", gh.revoked)
	}
}

func TestAnUnusableKeyIsRefusedBeforeGitHubIsAsked(t *testing.T) {
	for _, key := range []string{"", "not a pem", "-----BEGIN RSA PRIVATE KEY-----\nAAAA\n-----END RSA PRIVATE KEY-----"} {
		if err := (Config{AppID: "1", PrivateKey: key}).Validate(); err == nil {
			t.Errorf("key %q accepted", key)
		}
	}
	if APIRoot("github.com") != "https://api.github.com" || APIRoot("ghe.example.com") != "https://ghe.example.com/api/v3" {
		t.Error("API roots")
	}
}
