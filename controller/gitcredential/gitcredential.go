// Package gitcredential relays a pod's request for a fresh git token to the
// backend: GET /git-credential on the callback port becomes POST
// /leases/{runID}/git-credential on the Cluster API, under the run's epoch.
//
// Kubernetes-free, so that both controllers serve it the same way. Nothing is
// kept: the backend hands back the token it already minted while that one has
// time left, and a controller that remembered tokens would be one more place
// a credential outlives its run. Nothing is logged but the outcome; the token
// is in the body and only there.
package gitcredential

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// API is the one Cluster API call this needs.
type API interface {
	LeaseGitCredential(ctx context.Context, runID runv1.ULID, epoch int64, scope string) (*clusterv1.LeaseGitCredentialResponse, error)
}

// requestTimeout bounds the relay. The pod's helper gives up sooner and uses
// the token it holds; this only keeps an abandoned request from lingering.
const requestTimeout = 20 * time.Second

// Serve answers one request for an authenticated run. The pod reads only the
// status: 200 is a token, anything else means "keep the one you have".
func Serve(w http.ResponseWriter, r *http.Request, api API, runID runv1.ULID, epoch int64, log *slog.Logger) {
	scope := r.URL.Query().Get(runv1.QueryScope)
	if _, _, err := runv1.ParseGitScope(scope); err != nil {
		http.Error(w, "scope is a key of the run's git tokens", http.StatusBadRequest)
		return
	}
	if api == nil {
		http.Error(w, "this controller does not relay git credentials", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
	defer cancel()
	resp, err := api.LeaseGitCredential(ctx, runID, epoch, scope)
	if err != nil {
		var problem *clusterv1.Problem
		status := http.StatusBadGateway
		if errors.As(err, &problem) {
			switch problem.Action {
			case clusterv1.ActionFatal, clusterv1.ActionAbandon:
				// The run is over, moved, or has no such scope: a repeat
				// changes nothing.
				status = http.StatusConflict
			default:
				status = http.StatusServiceUnavailable
			}
			log.Warn("a git credential was not refreshed", "runID", runID, "scope", scope,
				"code", problem.Code, "action", problem.Action)
		} else {
			log.Warn("a git credential was not refreshed", "runID", runID, "scope", scope, "error", err)
		}
		http.Error(w, "no fresh git credential", status)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp.GitCredential)
	log.Info("git credential refreshed", "runID", runID, "scope", scope, "expiresAt", resp.ExpiresAt)
}
