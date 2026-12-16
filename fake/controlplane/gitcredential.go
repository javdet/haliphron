package controlplane

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// The callback's git credential route (agent runtime contract §12, "Tokens
// that expire"): a pod asks for the next token of a scope before the one it
// holds expires.
//
// What is faked faithfully: only a scope the run's SecretKeyGitTokens marks as
// expiring is answered, for the run the token is bound to; a run that already
// reported its completion gets nothing more; and a fresh token is a new value
// with a new expiry, an hour on the fake's clock, so a test can tell the
// refreshed token from the one the lease carried.

// GitCredentialTTL is how long a token this fake hands out lives.
const GitCredentialTTL = time.Hour

// handleGitCredential serves GET /git-credential.
func (c *ControlPlane) handleGitCredential(w http.ResponseWriter, r *http.Request) {
	runID := runv1.ULID(r.URL.Query().Get(runv1.QueryRunID))
	scope := r.URL.Query().Get(runv1.QueryScope)
	if runID == "" {
		c.callbackError(w, http.StatusBadRequest, "MissingRun", "a git credential request must name its run")
		return
	}
	if _, _, err := runv1.ParseGitScope(scope); err != nil {
		c.callbackError(w, http.StatusBadRequest, "InvalidScope", err.Error())
		return
	}

	c.mu.Lock()
	run, ok := c.authenticatedRun(w, r)
	if !ok {
		c.mu.Unlock()
		return
	}
	if runID != run.id {
		c.mu.Unlock()
		c.callbackError(w, http.StatusUnauthorized, "RunMismatch",
			"the token is bound to "+string(run.id)+" and the request names "+string(runID))
		return
	}
	run.gitRefreshes++
	if status := c.gitCredentialFault(); status != 0 {
		c.logf("git credential for run %s -> injected %d", run.id, status)
		c.mu.Unlock()
		c.callbackError(w, status, "Injected", "injected fault")
		return
	}
	for _, rep := range run.reports {
		if rep.Status < 300 {
			c.logf("git credential for run %s -> 409 the run reported its end", run.id)
			c.mu.Unlock()
			c.callbackError(w, http.StatusConflict, "RunTerminal", "the run is over")
			return
		}
	}
	var tokens runv1.GitHostTokens
	_ = json.Unmarshal([]byte(run.secrets[runv1.SecretKeyGitTokens]), &tokens)
	if entry, ok := tokens[scope]; !ok || !entry.Refreshable() {
		c.logf("git credential for run %s -> 409 no expiring token for that scope", run.id)
		c.mu.Unlock()
		c.callbackError(w, http.StatusConflict, "GitScopeUnknown", "the run has no expiring token for that scope")
		return
	}
	cred := runv1.GitCredential{
		Scope:     scope,
		Token:     "ghs_refreshed_" + strconv.Itoa(run.gitRefreshes),
		ExpiresAt: c.now().Add(GitCredentialTTL).UTC(),
	}
	run.gitIssued = append(run.gitIssued, cred)
	// The scope is logged and the token never is, as the real controller does.
	c.logf("git credential for run %s scope %s -> 200", run.id, scope)
	c.mu.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	c.writeCallbackJSON(w, http.StatusOK, cred)
}

// GitCredentialsIssued are the tokens this fake handed a run, in order.
func (c *ControlPlane) GitCredentialsIssued(id runv1.ULID) []runv1.GitCredential {
	c.mu.Lock()
	defer c.mu.Unlock()
	run, ok := c.runs[id]
	if !ok {
		return nil
	}
	return append([]runv1.GitCredential(nil), run.gitIssued...)
}

// GitCredentialRequests counts the requests that reached a run, refusals and
// injected faults included.
func (c *ControlPlane) GitCredentialRequests(id runv1.ULID) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if run, ok := c.runs[id]; ok {
		return run.gitRefreshes
	}
	return 0
}

// FailGitCredentials makes the next count requests answer status; a
// non-positive count is every request until cleared, the setup for "the
// controller cannot reach the backend for longer than the token lives".
func (c *ControlPlane) FailGitCredentials(status, count int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if count <= 0 {
		count = forever
	}
	c.faults.gitStatus, c.faults.gitRemaining = status, count
}

// ClearGitCredentialFaults restores the route.
func (c *ControlPlane) ClearGitCredentialFaults() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.faults.gitStatus, c.faults.gitRemaining = 0, 0
}

// gitCredentialFault decides whether this request is refused. The caller
// holds the lock.
func (c *ControlPlane) gitCredentialFault() int {
	if c.faults.gitStatus == 0 || c.faults.gitRemaining == 0 {
		return 0
	}
	if c.faults.gitRemaining > 0 {
		c.faults.gitRemaining--
	}
	return c.faults.gitStatus
}
