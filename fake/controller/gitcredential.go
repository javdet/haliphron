package controller

import (
	"context"
	"fmt"
	"net/url"
	"strconv"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// RefreshGitCredential is what this controller does when its pod asks for a
// fresh git token (Cluster API §10b): one POST under the run's current epoch,
// relayed, nothing kept. The Problem comes back to the caller as the pod would
// see a refusal; this controller does not act on it, because a pod whose token
// cannot be refreshed keeps the one it holds.
func (c *Controller) RefreshGitCredential(ctx context.Context, id runv1.ULID, scope string) (
	runv1.GitCredential, *clusterv1.Problem, error) {
	c.mu.Lock()
	r, ok := c.runs[id]
	var epoch int64
	if ok {
		epoch = r.epoch
	}
	c.mu.Unlock()
	if !ok {
		return runv1.GitCredential{}, nil, fmt.Errorf("run %s is not held here", id)
	}
	path := "/leases/" + url.PathEscape(string(id)) + "/git-credential?" +
		url.Values{clusterv1.QueryEpoch: {strconv.FormatInt(epoch, 10)}}.Encode()
	var out clusterv1.LeaseGitCredentialResponse
	_, problem, err := c.call(ctx, path, c.authed(), clusterv1.LeaseGitCredentialRequest{Scope: scope}, &out)
	if err != nil || problem != nil {
		return runv1.GitCredential{}, problem, err
	}
	// The scope, never the token.
	c.note("git credential refreshed run=%s epoch=%d scope=%s", id, epoch, scope)
	return out.GitCredential, nil, nil
}
