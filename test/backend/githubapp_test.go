package backend

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/githubapp"
	"github.com/automagicops/haliphron/backend/store"
)

// A GitHub App in place of the stored token: what a lease carries, what a
// refresh hands back, what is revoked, and what fails a run.
//
// GitHub is faked at its REST surface, the three calls the backend makes.
// The fake is strict where GitHub is: an owner without the App installed is a
// 404, and a token is minted only for the repositories named.

type fakeGitHub struct {
	mu       sync.Mutex
	installs map[string]int64 // owner -> installation id
	ttl      time.Duration
	status   int // non-zero: every mint answers this
	mints    []ghMint
	revoked  []string
	n        int
}

type ghMint struct {
	installation string
	Repositories []string          `json:"repositories"`
	Permissions  map[string]string `json:"permissions"`
	token        string
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	auth := r.Header.Get("Authorization")
	switch {
	case r.Method == http.MethodDelete && r.URL.Path == "/installation/token":
		f.revoked = append(f.revoked, strings.TrimPrefix(auth, "token "))
		w.WriteHeader(http.StatusNoContent)
		return
	case !strings.HasPrefix(auth, "Bearer ") || strings.Count(auth, ".") != 2:
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/app":
		_ = json.NewEncoder(w).Encode(map[string]string{"name": "haliphron-test", "slug": "haliphron-test"})
	case r.Method == http.MethodGet && r.URL.Path == "/app/installations":
		var out []map[string]any
		for owner := range f.installs {
			out = append(out, map[string]any{"account": map[string]string{"login": owner}})
		}
		_ = json.NewEncoder(w).Encode(out)
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/installation"):
		owner := strings.Split(r.URL.Path, "/")[2]
		id, ok := f.installs[owner]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/access_tokens"):
		if f.status != 0 {
			w.WriteHeader(f.status)
			_, _ = w.Write([]byte(`{"message":"refused by the test"}`))
			return
		}
		var m ghMint
		_ = json.NewDecoder(r.Body).Decode(&m)
		m.installation = strings.Split(r.URL.Path, "/")[3]
		f.n++
		m.token = "ghs_app_" + m.installation + "_" + strconv.Itoa(f.n)
		f.mints = append(f.mints, m)
		ttl := f.ttl
		if ttl == 0 {
			ttl = time.Hour
		}
		var repos []map[string]string
		for _, name := range m.Repositories {
			repos = append(repos, map[string]string{"name": name})
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token": m.token, "expires_at": time.Now().Add(ttl).UTC().Format(time.RFC3339),
			"permissions": m.Permissions, "repositories": repos,
		})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeGitHub) snapshot() ([]ghMint, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ghMint(nil), f.mints...), append([]string(nil), f.revoked...)
}

func testAppKey(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

// newAppHarness is a harness whose deployment configures a GitHub App on
// github.com, pointed at a fake GitHub.
func newAppHarness(t *testing.T, installs map[string]int64) (*harness, *fakeGitHub) {
	t.Helper()
	gh := &fakeGitHub{installs: installs}
	srv := httptest.NewServer(gh)
	t.Cleanup(srv.Close)
	h := newHarness(t, func(o *app.Options) {
		o.GitHubApp = &githubapp.Config{AppID: "4242", PrivateKey: testAppKey(t)}
		o.GitHubAppOptions = []githubapp.Option{githubapp.WithAPI(srv.URL)}
	})
	return h, gh
}

func leasedGitTokens(t *testing.T, lease clusterv1.Lease) runv1.GitHostTokens {
	t.Helper()
	var tokens runv1.GitHostTokens
	raw := lease.Secrets[runv1.SecretKeyGitTokens]
	if raw == "" {
		t.Fatalf("the lease carries no %s", runv1.SecretKeyGitTokens)
	}
	if err := json.Unmarshal([]byte(raw), &tokens); err != nil {
		t.Fatalf("decode %s: %v", runv1.SecretKeyGitTokens, err)
	}
	return tokens
}

func TestARunOnTheAppsHostGetsATokenPerOwnerForItsOwnRepositoriesOnly(t *testing.T) {
	h, gh := newAppHarness(t, map[string]int64{"acme": 11, "other": 22})
	p := newProbe(t, h, "east")
	admitted := h.Submit(withRepos("https://github.com/acme/app", "https://github.com/acme/lib",
		"https://github.com/other/tool"))

	leases := p.leaseDeclaring(clusterv1.ControllerFeatures)
	if len(leases) != 1 {
		t.Fatalf("got %d leases", len(leases))
	}
	lease := leases[0]
	mints, _ := gh.snapshot()
	if len(mints) != 2 {
		t.Fatalf("GitHub was asked for %d tokens, want one per owner: %+v", len(mints), mints)
	}
	byInstall := map[string]ghMint{}
	for _, m := range mints {
		byInstall[m.installation] = m
	}
	if got := strings.Join(byInstall["11"].Repositories, ","); got != "app,lib" {
		t.Errorf("acme's token opens %q, want app,lib", got)
	}
	if got := strings.Join(byInstall["22"].Repositories, ","); got != "tool" {
		t.Errorf("other's token opens %q, want tool", got)
	}
	perms := byInstall["11"].Permissions
	if perms["contents"] != "write" || perms["pull_requests"] != "write" || perms["metadata"] != "read" ||
		len(perms) != 3 {
		t.Errorf("permissions %v, want contents and pull requests to write and metadata to read, nothing more", perms)
	}

	if got := lease.Secrets[runv1.SecretKeyGitToken]; got != byInstall["11"].token {
		t.Errorf("git-token is %q, want the working repository's App token", got)
	}
	tokens := leasedGitTokens(t, lease)
	acme, other := tokens["github.com/acme"], tokens["github.com/other"]
	if acme.Token != byInstall["11"].token || other.Token != byInstall["22"].token {
		t.Errorf("owner entries %+v", tokens)
	}
	if !acme.Refreshable() || acme.ExpiresAt.Before(time.Now().Add(50*time.Minute)) {
		t.Errorf("acme's entry does not say when it expires: %+v", acme)
	}
	if tokens["github.com"].Token != acme.Token {
		t.Errorf("the plain host entry, for older images, is %q, want the working repository's token",
			tokens["github.com"].Token)
	}
	for _, v := range lease.Secrets {
		if strings.Contains(v, "ghs_test_repository_token") {
			t.Fatal("the stored token went out for a host the App mints for")
		}
	}
	if !h.HasAudit(admitted.ID, store.AuditGitTokenMinted) {
		t.Error("no audit record of the mint")
	}
	for _, rec := range h.Audit(admitted.ID) {
		if strings.Contains(mustJSON(t, rec), "ghs_app_") {
			t.Fatal("a token's value reached the audit log")
		}
	}
}

func TestAWorkingRepositoryWhoseOwnerHasNoInstallationFailsItsRunAtLease(t *testing.T) {
	h, _ := newAppHarness(t, map[string]int64{"acme": 11})
	p := newProbe(t, h, "east")
	admitted := h.Submit(withRepos("https://github.com/stranger/app"))

	if leases := p.leaseDeclaring(clusterv1.ControllerFeatures); len(leases) != 0 {
		t.Fatalf("a run whose token GitHub refuses was leased: %d", len(leases))
	}
	got := h.Run(admitted.ID)
	if got.Status != clusterv1.StatusFailed || got.StatusReason != "GitCredentialUnavailable" {
		t.Fatalf("status %s/%s, want Failed/GitCredentialUnavailable", got.Status, got.StatusReason)
	}
	if !strings.Contains(got.StatusMessage, "stranger") {
		t.Errorf("the message does not name the owner to install the App on: %q", got.StatusMessage)
	}
	if !h.HasAudit(admitted.ID, store.AuditRunLeaseFailed) {
		t.Error("no audit record of the failed lease")
	}
}

func TestAnExtraRepositoryOfAnOwnerWithoutTheAppIsClonedWithoutAToken(t *testing.T) {
	h, gh := newAppHarness(t, map[string]int64{"acme": 11})
	p := newProbe(t, h, "east")
	h.Submit(withRepos("https://github.com/acme/app", "https://github.com/public/reference"))

	leases := p.leaseDeclaring(clusterv1.ControllerFeatures)
	if len(leases) != 1 {
		t.Fatalf("a run with a public extra repository was not leased: %d", len(leases))
	}
	tokens := leasedGitTokens(t, leases[0])
	if _, ok := tokens["github.com/public"]; ok {
		t.Error("an owner without the App got a token")
	}
	if mints, _ := gh.snapshot(); len(mints) != 1 {
		t.Errorf("%d tokens minted, want acme's only", len(mints))
	}
}

func TestAForgeOutageHoldsBackOnlyTheRunsThatNeedTheForge(t *testing.T) {
	h, gh := newAppHarness(t, map[string]int64{"acme": 11})
	p := newProbe(t, h, "east")
	gh.status = http.StatusBadGateway
	onGitHub := h.Submit(withRepos("https://github.com/acme/app"))
	onGitLab := h.Submit(withRepos("https://gitlab.example.com/ops/infra"))

	leases := p.leaseDeclaring(clusterv1.ControllerFeatures)
	if len(leases) != 1 || leases[0].RunID != onGitLab.ID {
		t.Fatalf("leased %d run(s); want the GitLab run alone, the batch not held hostage", len(leases))
	}
	if got := h.Run(onGitHub.ID); got.Status != clusterv1.StatusLeased {
		t.Errorf("the GitHub run is %s, want it Leased until its ack deadline returns it", got.Status)
	}
}

func TestARefreshHandsBackTheSameTokenUntilItNearsItsEnd(t *testing.T) {
	h, gh := newAppHarness(t, map[string]int64{"acme": 11})
	p := newProbe(t, h, "east")
	admitted := h.Submit(withRepos("https://github.com/acme/app"))
	lease := p.LeaseOne()
	if _, problem := p.Ack(admitted.ID, lease.Epoch); problem != nil {
		t.Fatalf("ack: %+v", problem)
	}
	leased := leasedGitTokens(t, lease)["github.com/acme"].Token

	refresh := func(epoch int64, scope string) (clusterv1.LeaseGitCredentialResponse, *clusterv1.Problem) {
		var out clusterv1.LeaseGitCredentialResponse
		_, problem := p.post("/leases/"+string(admitted.ID)+"/git-credential?epoch="+strconv.FormatInt(epoch, 10),
			p.token(), clusterv1.LeaseGitCredentialRequest{Scope: scope}, &out)
		return out, problem
	}

	got, problem := refresh(lease.Epoch, "github.com/acme")
	if problem != nil || got.Token != leased {
		t.Fatalf("a refresh an hour early = %q (%+v), want the leased token back", got.Token, problem)
	}

	// Tokens that live ten minutes are inside the margin from birth: each
	// refresh mints the next, for the same repositories and permissions.
	gh.mu.Lock()
	gh.ttl = 10 * time.Minute
	gh.mu.Unlock()
	h.exec(`UPDATE run_git_tokens SET expires_at = now() + interval '5 minutes' WHERE run_id = $1`, admitted.ID)
	first, problem := refresh(lease.Epoch, "github.com/acme")
	if problem != nil || first.Token == leased || first.Token == "" {
		t.Fatalf("a refresh near the end = %q (%+v), want a new token", first.Token, problem)
	}
	// The agent holds both by now, and neither may reach a progress line.
	marks, err := h.Store.RunSecretMarks(context.Background(), admitted.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := marks.Mask("pushed with " + leased + ", then " + first.Token); got != "pushed with ***, then ***" {
		t.Errorf("masked to %q", got)
	}
	mints, _ := gh.snapshot()
	last := mints[len(mints)-1]
	if strings.Join(last.Repositories, ",") != "app" || last.Permissions["contents"] != "write" ||
		last.Permissions["pull_requests"] != "write" {
		t.Errorf("the refresh asked for %+v, want what the lease's token had", last)
	}

	if _, problem := refresh(lease.Epoch, "github.com/elsewhere"); problem == nil ||
		problem.Code != clusterv1.CodeGitScopeUnknown || problem.Action != clusterv1.ActionFatal {
		t.Errorf("a scope the run was never minted = %+v, want GitScopeUnknown, fatal", problem)
	}
	if _, problem := refresh(lease.Epoch-1+2, "github.com/acme"); problem == nil {
		t.Error("an epoch never issued was answered with a token")
	}
}

func TestTheTokenOfAnExpiredLeaseIsRevokedAndItsValueErased(t *testing.T) {
	h, gh := newAppHarness(t, map[string]int64{"acme": 11})
	p := newProbe(t, h, "east")
	admitted := h.Submit(withRepos("https://github.com/acme/app"))
	lease := p.LeaseOne()
	token := lease.Secrets[runv1.SecretKeyGitToken]

	// Never acknowledged: the ack deadline returns the run, its epoch rises,
	// and the token that went out with the dead lease must not stay live.
	time.Sleep(time.Duration(testTimings().AckTimeoutSeconds)*time.Second + 200*time.Millisecond)
	h.Sweep()
	if got := h.Run(admitted.ID); got.Epoch <= lease.Epoch {
		t.Fatalf("the epoch did not rise: %d", got.Epoch)
	}
	revoked, err := h.App.RevokeGitTokens(context.Background())
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	_, done := gh.snapshot()
	if revoked != 1 || len(done) != 1 || done[0] != token {
		t.Fatalf("revoked %d, GitHub saw %v; want the dead lease's token", revoked, done)
	}
	if n := h.count(`SELECT count(*) FROM run_git_tokens WHERE run_id = $1 AND ciphertext IS NOT NULL`, admitted.ID); n != 0 {
		t.Errorf("%d revoked token value(s) still held", n)
	}
	if !h.HasAudit(admitted.ID, store.AuditGitTokenRevoked) {
		t.Error("no audit record of the revocation")
	}
	// A second pass revokes nothing more.
	if again, _ := h.App.RevokeGitTokens(context.Background()); again != 0 {
		t.Errorf("a second pass revoked %d", again)
	}
}

// The controller holds a failed attempt's terminal phase through the pause
// before its local retry, and the next attempt clones with the Secret the lease
// wrote. A pass in that pause that took the run for over revoked the token the
// next attempt clones with: an evicted session came back to "Invalid username
// or token".
func TestATokenSurvivesThePauseBeforeAControllersLocalRetry(t *testing.T) {
	h, gh := newAppHarness(t, map[string]int64{"acme": 11})
	p := newProbe(t, h, "east")
	admitted := h.Submit(withRepos("https://github.com/acme/app"))
	lease := p.LeaseOne()
	if _, problem := p.Ack(admitted.ID, lease.Epoch); problem != nil {
		t.Fatalf("ack: %+v", problem)
	}
	token := lease.Secrets[runv1.SecretKeyGitToken]
	revoke := func() int {
		t.Helper()
		n, err := h.App.RevokeGitTokens(context.Background())
		if err != nil {
			t.Fatalf("revoke: %v", err)
		}
		return n
	}
	fail := func(attempt int32, class runv1.FailureClass) {
		t.Helper()
		finished := time.Now()
		if _, problem := p.Report(clusterv1.RunObservation{
			RunID: admitted.ID, Epoch: lease.Epoch, Attempt: attempt, Phase: runv1.PhaseFailed,
			Reason: "Evicted", FailureClass: class, FinishedAt: &finished, ObservedAt: &finished,
		}); problem != nil {
			t.Fatalf("report attempt %d failed: %+v", attempt, problem)
		}
	}

	if _, problem := p.Phase(admitted.ID, lease.Epoch, 1, runv1.PhaseRunning); problem != nil {
		t.Fatalf("running: %+v", problem)
	}
	fail(1, runv1.FailureInfra)
	if got := h.Run(admitted.ID).Status; got != "Failed" {
		t.Fatalf("the run is %s after attempt 1 failed, want Failed", got)
	}
	if n := revoke(); n != 0 {
		t.Fatalf("a pass during the retry pause revoked %d token(s); the next attempt clones with it", n)
	}

	if _, problem := p.Phase(admitted.ID, lease.Epoch, 2, runv1.PhasePending); problem != nil {
		t.Fatalf("attempt 2 pending: %+v", problem)
	}
	if n := revoke(); n != 0 {
		t.Fatalf("a pass during attempt 2 revoked %d token(s)", n)
	}

	// Attempt 2 fails the same way and the controller has no retry left: the
	// token goes once the pause any retry would have taken is over.
	fail(2, runv1.FailureInfra)
	if n := revoke(); n != 0 {
		t.Fatalf("revoked %d at once after a retriable failure", n)
	}
	h.exec(`UPDATE runs SET finished_at = now() - interval '16 minutes' WHERE id = $1`, admitted.ID)
	if n := revoke(); n != 1 {
		t.Fatalf("revoked %d once the pause was long over, want the lease's token", n)
	}
	if _, done := gh.snapshot(); len(done) != 1 || done[0] != token {
		t.Fatalf("GitHub saw %v revoked, want the lease's token", done)
	}
}

// A failure the controller does not retry ends the run, and its token goes on
// the next pass.
func TestATokenIsRevokedAtOnceWhenTheRunFailsForGood(t *testing.T) {
	h, gh := newAppHarness(t, map[string]int64{"acme": 11})
	p := newProbe(t, h, "east")
	admitted := h.Submit(withRepos("https://github.com/acme/app"))
	lease := p.LeaseOne()
	if _, problem := p.Ack(admitted.ID, lease.Epoch); problem != nil {
		t.Fatalf("ack: %+v", problem)
	}
	if _, problem := p.Phase(admitted.ID, lease.Epoch, 1, runv1.PhaseRunning); problem != nil {
		t.Fatalf("running: %+v", problem)
	}
	finished := time.Now()
	if _, problem := p.Report(clusterv1.RunObservation{
		RunID: admitted.ID, Epoch: lease.Epoch, Attempt: 1, Phase: runv1.PhaseFailed,
		Reason: "CloneFailed", FailureClass: runv1.FailureConfig, FinishedAt: &finished, ObservedAt: &finished,
	}); problem != nil {
		t.Fatalf("report failed: %+v", problem)
	}
	n, err := h.App.RevokeGitTokens(context.Background())
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, done := gh.snapshot(); n != 1 || len(done) != 1 || done[0] != lease.Secrets[runv1.SecretKeyGitToken] {
		t.Fatalf("revoked %d, GitHub saw %v; want the run's token", n, done)
	}
}

func TestTheGitHubAppIsStoredOnlyWhenGitHubAcceptsItAndItsKeyNeverComesBack(t *testing.T) {
	gh := &fakeGitHub{installs: map[string]int64{"acme": 11}}
	srv := httptest.NewServer(gh)
	t.Cleanup(srv.Close)
	h := newHarness(t, func(o *app.Options) {
		o.GitHubAppOptions = []githubapp.Option{githubapp.WithAPI(srv.URL)}
	})
	admin := h.Token(store.ScopeAdmin)
	key := testAppKey(t)

	var raw json.RawMessage
	if status := h.call(t, admin, http.MethodPut, "/api/v1/git-credential/github-app",
		map[string]any{"app_id": "4242", "private_key": "not a key"}, nil); status != http.StatusUnprocessableEntity {
		t.Errorf("an unparsable key = %d, want 422", status)
	}
	if status := h.call(t, admin, http.MethodPut, "/api/v1/git-credential/github-app",
		map[string]any{"app_id": "4242", "private_key": key}, &raw); status != http.StatusOK {
		t.Fatalf("put = %d: %s", status, raw)
	}
	var got struct {
		Configured bool     `json:"configured"`
		Source     string   `json:"source"`
		Owners     []string `json:"owners"`
		Problem    string   `json:"problem"`
	}
	if status := h.call(t, admin, http.MethodGet, "/api/v1/git-credential/github-app", nil, &raw); status != http.StatusOK {
		t.Fatalf("get = %d", status)
	}
	if strings.Contains(string(raw), "PRIVATE KEY") {
		t.Fatal("the App's key came back from the API")
	}
	_ = json.Unmarshal(raw, &got)
	if !got.Configured || got.Source != "stored" || len(got.Owners) != 1 || got.Owners[0] != "acme" || got.Problem != "" {
		t.Errorf("the stored App reads as %+v", got)
	}

	// Stored, it is what the next lease mints from.
	p := newProbe(t, h, "east")
	h.Submit(withRepos("https://github.com/acme/app"))
	lease := p.LeaseOne()
	if !strings.HasPrefix(lease.Secrets[runv1.SecretKeyGitToken], "ghs_app_") {
		t.Errorf("the lease after storing the App carries %q", lease.Secrets[runv1.SecretKeyGitToken])
	}

	if status := h.call(t, admin, http.MethodDelete, "/api/v1/git-credential/github-app", nil, nil); status != http.StatusNoContent {
		t.Errorf("delete = %d, want 204", status)
	}
	if status := h.call(t, admin, http.MethodGet, "/api/v1/git-credential/github-app", nil, &raw); status != http.StatusOK ||
		strings.Contains(string(raw), `"configured":true`) {
		t.Errorf("after delete: %d %s", status, raw)
	}
}
