package backend

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// POST /leases/{runID}/git-credential (Cluster API §10b): the controller asks,
// for its pod, for a fresh token of a scope whose token expires.
//
// The rules faked faithfully are the ones a permissive fake would drop: the
// request is fenced by epoch and holder like the ack; a run that has reached
// a terminal phase gets no more tokens; only a scope the lease marked as
// expiring is answered; and a token with more than the refresh margin left is
// handed back unchanged, so a burst of requests mints once.

// gitTokenTTL is how long a token this fake mints lives.
const gitTokenTTL = time.Hour

// handleGitCredential is POST /leases/{runID}/git-credential?epoch=.
func (b *Backend) handleGitCredential(w http.ResponseWriter, r *http.Request) {
	runID := runv1.ULID(r.PathValue("runID"))
	epoch, err := strconv.ParseInt(r.URL.Query().Get(clusterv1.QueryEpoch), 10, 64)
	if err != nil || epoch < 1 {
		b.writeProblem(w, http.StatusBadRequest, clusterv1.Problem{
			Title: "a git credential is asked for under the run's current epoch",
			Code:  clusterv1.CodeInvalidRequest, Action: clusterv1.ActionFatal, RunID: runID,
		})
		return
	}
	var req clusterv1.LeaseGitCredentialRequest
	if err := decode(r, &req); err != nil {
		b.badRequest(w, "malformed body")
		return
	}
	if _, _, err := runv1.ParseGitScope(req.Scope); err != nil {
		b.writeProblem(w, http.StatusBadRequest, clusterv1.Problem{
			Title: "scope is a key of the run's git tokens", Detail: err.Error(),
			Code: clusterv1.CodeInvalidRequest, Action: clusterv1.ActionFatal, RunID: runID,
		})
		return
	}
	c, ok := b.authenticate(w, r, "")
	if !ok {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	b.sweep()
	run, ok := b.runs[runID]
	if !ok {
		b.runNotFound(w, runID)
		return
	}
	run.gitRequests++
	if epoch != run.epoch {
		b.epochProblem(w, run, epoch)
		return
	}
	if !b.ownedBy(w, run, c) {
		return
	}
	if run.phase.IsTerminal() || run.terminalPhase != "" {
		b.writeProblem(w, http.StatusConflict, clusterv1.Problem{
			Title: "the run is over; it gets no more git tokens",
			Code:  clusterv1.CodeRunTerminal, Action: clusterv1.ActionFatal, RunID: runID,
		})
		return
	}
	var leased runv1.GitHostTokens
	_ = json.Unmarshal([]byte(run.secrets[runv1.SecretKeyGitTokens]), &leased)
	if entry, ok := leased[req.Scope]; !ok || !entry.Refreshable() {
		b.writeProblem(w, http.StatusNotFound, clusterv1.Problem{
			Title: "this run was minted no refreshable token for that scope",
			Code:  clusterv1.CodeGitScopeUnknown, Action: clusterv1.ActionFatal, RunID: runID,
		})
		return
	}
	if b.gitUnavailable > 0 {
		b.gitUnavailable--
		b.writeProblem(w, http.StatusServiceUnavailable, clusterv1.Problem{
			Title: "no git token could be minted",
			Code:  clusterv1.CodeGitCredentialUnavailable, Action: clusterv1.ActionRetry, RunID: runID,
		})
		return
	}

	now := b.now()
	key := gitTokenKey{epoch: epoch, scope: req.Scope}
	held, ok := run.gitTokens[key]
	if !ok || !held.ExpiresAt.After(now.Add(runv1.GitCredentialRefreshMargin)) {
		run.gitMinted++
		held = runv1.GitCredential{
			Scope:     req.Scope,
			Token:     "ghs_fake_" + string(runID) + "_" + strconv.Itoa(run.gitMinted),
			ExpiresAt: now.Add(gitTokenTTL).UTC(),
		}
		if run.gitTokens == nil {
			run.gitTokens = map[gitTokenKey]runv1.GitCredential{}
		}
		run.gitTokens[key] = held
	}
	// The scope and the count; never the token.
	b.logf("git credential run=%s epoch=%d scope=%s minted=%d", runID, epoch, req.Scope, run.gitMinted)
	w.Header().Set("Cache-Control", "no-store")
	b.writeJSON(w, http.StatusOK, clusterv1.LeaseGitCredentialResponse{RunID: runID, GitCredential: held})
}

type gitTokenKey struct {
	epoch int64
	scope string
}

// FailGitCredentials makes the next count git credential requests that pass
// the fence answer GitCredentialUnavailable, action retry: the forge is down.
func (b *Backend) FailGitCredentials(count int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.gitUnavailable = count
}

// GitCredentialMints is how many tokens a run was minted through the refresh
// route, and GitCredentialRequests how many requests reached it.
func (b *Backend) GitCredentialMints(id runv1.ULID) (minted, requests int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if run, ok := b.runs[id]; ok {
		return run.gitMinted, run.gitRequests
	}
	return 0, 0
}
