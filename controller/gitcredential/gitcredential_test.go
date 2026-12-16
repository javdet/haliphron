package gitcredential

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

type fakeAPI struct {
	gotEpoch int64
	gotScope string
	resp     *clusterv1.LeaseGitCredentialResponse
	err      error
}

func (f *fakeAPI) LeaseGitCredential(_ context.Context, _ runv1.ULID, epoch int64, scope string) (*clusterv1.LeaseGitCredentialResponse, error) {
	f.gotEpoch, f.gotScope = epoch, scope
	return f.resp, f.err
}

func serve(t *testing.T, api API, scope string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	var logs bytes.Buffer
	r := httptest.NewRequest(http.MethodGet, "/git-credential?runID=R&scope="+scope, nil)
	w := httptest.NewRecorder()
	Serve(w, r, api, "R", 7, slog.New(slog.NewTextHandler(&logs, nil)))
	return w, logs.String()
}

func TestATokenIsRelayedUnderTheRunsEpochAndNeverLogged(t *testing.T) {
	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	api := &fakeAPI{resp: &clusterv1.LeaseGitCredentialResponse{RunID: "R",
		GitCredential: runv1.GitCredential{Scope: "github.com/acme", Token: "ghs_relayed", ExpiresAt: expires}}}
	w, logs := serve(t, api, "github.com/acme")
	if w.Code != http.StatusOK || api.gotEpoch != 7 || api.gotScope != "github.com/acme" {
		t.Fatalf("status %d epoch %d scope %q", w.Code, api.gotEpoch, api.gotScope)
	}
	var got runv1.GitCredential
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Token != "ghs_relayed" || !got.ExpiresAt.Equal(expires) {
		t.Errorf("relayed %+v (%v)", got, err)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Error("a credential was served cacheable")
	}
	if strings.Contains(logs, "ghs_relayed") {
		t.Error("the token reached the controller's log")
	}
}

func TestARefusalTellsThePodToKeepItsTokenAndNothingMore(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{
		{&clusterv1.Problem{Code: clusterv1.CodeRunTerminal, Action: clusterv1.ActionFatal}, http.StatusConflict},
		{&clusterv1.Problem{Code: clusterv1.CodeEpochMismatch, Action: clusterv1.ActionAbandon}, http.StatusConflict},
		{&clusterv1.Problem{Code: clusterv1.CodeGitCredentialUnavailable, Action: clusterv1.ActionRetry}, http.StatusServiceUnavailable},
		{errors.New("connection refused"), http.StatusBadGateway},
	} {
		w, _ := serve(t, &fakeAPI{err: tc.err}, "github.com")
		if w.Code != tc.want {
			t.Errorf("%v: status %d, want %d", tc.err, w.Code, tc.want)
		}
	}
	if w, _ := serve(t, nil, "github.com"); w.Code != http.StatusServiceUnavailable {
		t.Errorf("no relay configured: %d", w.Code)
	}
	if w, _ := serve(t, &fakeAPI{}, "github.com/a/b"); w.Code != http.StatusBadRequest {
		t.Errorf("a scope with two segments: %d", w.Code)
	}
}
