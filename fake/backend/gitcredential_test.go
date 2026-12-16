package backend_test

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/fake/backend"
)

func (c *client) gitCredential(id runv1.ULID, epoch int64, scope string) response {
	return c.post("/leases/"+string(id)+"/git-credential?epoch="+strconv.FormatInt(epoch, 10), c.token(),
		clusterv1.LeaseGitCredentialRequest{Scope: scope})
}

func expiringSecrets(t *testing.T) map[string]string {
	t.Helper()
	soon := time.Now().Add(time.Hour)
	raw, _ := json.Marshal(runv1.GitHostTokens{
		"github.com/acme": {Provider: runv1.GitProviderGitHub, Token: "ghs_leased", ExpiresAt: &soon},
		"github.com":      {Provider: runv1.GitProviderGitHub, Token: "ghp_stored"},
	})
	return map[string]string{runv1.SecretKeyGitToken: "ghs_leased", runv1.SecretKeyGitTokens: string(raw)}
}

func TestAGitCredentialIsFencedAndMintedOnceWhileItHasTimeLeft(t *testing.T) {
	t.Parallel()
	b, c := start(t)
	other := join(t, b, c, "kid-b", "cluster-b")
	id := b.Enqueue(sampleSpec(), backend.WithSecrets(expiringSecrets(t)))
	l := c.mustLease()
	c.mustAck(id, l.Epoch)

	var first, second clusterv1.LeaseGitCredentialResponse
	resp := c.gitCredential(id, l.Epoch, "github.com/acme")
	if resp.status != http.StatusOK {
		t.Fatalf("refresh: %d %s", resp.status, resp.body)
	}
	resp.decode(t, &first)
	c.gitCredential(id, l.Epoch, "github.com/acme").decode(t, &second)
	if first.Token == "" || first.Token != second.Token {
		t.Errorf("two refreshes an hour from the end minted twice: %q, %q", first.Token, second.Token)
	}
	if minted, _ := b.GitCredentialMints(id); minted != 1 {
		t.Errorf("minted %d", minted)
	}

	for name, tc := range map[string]struct {
		resp   response
		status int
		code   clusterv1.ProblemCode
		action clusterv1.Action
	}{
		"a token that does not expire": {c.gitCredential(id, l.Epoch, "github.com"), http.StatusNotFound,
			clusterv1.CodeGitScopeUnknown, clusterv1.ActionFatal},
		"an epoch never issued": {c.gitCredential(id, l.Epoch+1, "github.com/acme"), http.StatusBadRequest,
			clusterv1.CodeInvalidRequest, clusterv1.ActionFatal},
		"another cluster": {other.gitCredential(id, l.Epoch, "github.com/acme"), http.StatusForbidden,
			clusterv1.CodeRunLeasedByAnotherCluster, clusterv1.ActionAbandon},
	} {
		if p := tc.resp.problem(t); tc.resp.status != tc.status || p.Code != tc.code || p.Action != tc.action {
			t.Errorf("%s: %d %s/%s", name, tc.resp.status, p.Code, p.Action)
		}
	}

	b.FailGitCredentials(1)
	if p := c.gitCredential(id, l.Epoch, "github.com/acme").problem(t); p.Code != clusterv1.CodeGitCredentialUnavailable ||
		p.Action != clusterv1.ActionRetry {
		t.Errorf("a forge outage: %s/%s", p.Code, p.Action)
	}

	b.Reassign(id)
	resp = c.gitCredential(id, l.Epoch, "github.com/acme")
	if p := resp.problem(t); resp.status != http.StatusConflict || p.Code != clusterv1.CodeEpochMismatch ||
		p.Action != clusterv1.ActionAbandon {
		t.Errorf("a stale epoch: %d %s/%s", resp.status, p.Code, p.Action)
	}
}
