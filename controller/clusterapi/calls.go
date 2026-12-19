package clusterapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// The endpoints. Each returns either a decoded response or an error that
// carries an Action; no method interprets a status code on the caller's behalf,
// with the single exception of the 204 on /leases, which is not a failure at
// all and is reported as a nil response.

// MaxClockSkew is how far the controller's clock may differ from the control
// plane's before registration logs an error. Beyond it, tokens start being
// refused under load and the symptom — occasional 401s — costs half a day of
// diagnostics if nobody said so at startup.
const MaxClockSkew = 30 * time.Second

// Register exchanges a one-time bootstrap token for a cluster identity. It is
// idempotent on (bootstrapToken, publicKey), which is what saves a controller
// that received a 200 and crashed before persisting the clusterID: it simply
// calls again with the same key.
func (c *Client) Register(ctx context.Context, bootstrapToken string, req clusterv1.RegisterRequest) (*clusterv1.RegisterResponse, error) {
	var out clusterv1.RegisterResponse
	if _, err := c.do(ctx, "register", "/register", bootstrapToken, req, &out); err != nil {
		return nil, err
	}
	c.checkClockSkew(out.ServerTime)
	c.log.Info("registered with the control plane",
		"clusterID", out.ClusterID, "name", out.Name, "keyID", out.KeyID,
		"heartbeatInterval", out.Timings.HeartbeatIntervalSeconds,
		"leaseTTL", out.Timings.LeaseTTLSeconds, "ackTimeout", out.Timings.AckTimeoutSeconds)
	return &out, nil
}

// checkClockSkew logs, and only logs. Refusing to start on skew would take a
// cluster offline over something an operator can fix in a minute, and the
// backend's 60 second tolerance means small drift is harmless.
func (c *Client) checkClockSkew(serverTime time.Time) {
	if serverTime.IsZero() {
		return
	}
	skew := c.now().Sub(serverTime)
	if skew < 0 {
		skew = -skew
	}
	if skew > MaxClockSkew {
		c.log.Error("clock skew against the control plane exceeds the tolerance; "+
			"expect authentication failures until it is corrected",
			"skew", skew.Round(time.Second), "serverTime", serverTime)
	}
}

// Lease is the long poll. A nil response with a nil error is the contract's 204:
// no work available, and the caller re-polls immediately and without backoff —
// backoff here would turn a long poll back into polling.
//
// The context must carry a deadline longer than req.WaitSeconds; the caller
// owns that arithmetic because only it knows what the backend clamped the wait
// to.
func (c *Client) Lease(ctx context.Context, req clusterv1.LeaseRequest) (*clusterv1.LeaseResponse, error) {
	auth, err := c.authed()
	if err != nil {
		return nil, err
	}
	path := fmt.Sprintf("/clusters/%s/leases", c.signer.ClusterID())
	var out clusterv1.LeaseResponse
	status, err := c.do(ctx, "leases", path, auth, req, &out)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNoContent {
		return nil, nil
	}
	// The count and nothing else. The body holds a git token, a model key and
	// signed URLs into somebody's bucket.
	if len(out.Leases) > 0 {
		c.log.Info("leases received", "count", len(out.Leases))
	}
	return &out, nil
}

// Ack reports that the lease became durable in the cluster: the Secret, the
// ConfigMap and the AgentRun exist, and the work now survives a controller
// restart. A negative ack says the opposite — nothing was created and nothing
// was spent — which before delta D16 could only be expressed by burning a run.
func (c *Client) Ack(ctx context.Context, runID runv1.ULID, req clusterv1.AckRequest) (*clusterv1.AckResponse, error) {
	auth, err := c.authed()
	if err != nil {
		return nil, err
	}
	if req.ClusterID == "" {
		req.ClusterID = c.signer.ClusterID()
	}
	var out clusterv1.AckResponse
	if _, err := c.do(ctx, "ack", "/leases/"+string(runID)+"/ack", auth, req, &out); err != nil {
		return nil, err
	}
	c.log.Info("lease acknowledged",
		"runID", runID, "epoch", req.Epoch, "accepted", req.IsAccepted(), "status", out.Status)
	return &out, nil
}

// Artifacts mints a fresh presigned bundle for an active lease. Deliberately
// not idempotent: the whole point of the call is an expiry later than the one
// the caller already holds, and an expired signature surfaces as a lost result
// on work that actually succeeded.
func (c *Client) Artifacts(ctx context.Context, runID runv1.ULID, req clusterv1.ArtifactBundleRequest) (*clusterv1.ArtifactBundle, error) {
	auth, err := c.authed()
	if err != nil {
		return nil, err
	}
	var out clusterv1.ArtifactBundle
	if _, err := c.do(ctx, "artifacts", "/leases/"+string(runID)+"/artifacts", auth, req, &out); err != nil {
		return nil, err
	}
	c.log.Info("artifact bundle reissued",
		"runID", runID, "epoch", req.Epoch, "attempt", req.Attempt, "expiresAt", out.ExpiresAt)
	return &out, nil
}

// Heartbeat proves the cluster is alive, renews every listed lease, reconciles
// state and collects commands, in one call because they are one interval.
func (c *Client) Heartbeat(ctx context.Context, req clusterv1.HeartbeatRequest) (*clusterv1.HeartbeatResponse, error) {
	auth, err := c.authed()
	if err != nil {
		return nil, err
	}
	path := fmt.Sprintf("/clusters/%s/heartbeat", c.signer.ClusterID())
	var out clusterv1.HeartbeatResponse
	if _, err := c.do(ctx, "heartbeat", path, auth, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// IngestStatus is the low-latency path for a phase change. It carries the same
// observations the next heartbeat would have carried and obeys the same rules
// on the far side; losing one costs an interval, not a report.
func (c *Client) IngestStatus(ctx context.Context, req clusterv1.StatusIngestRequest) (*clusterv1.StatusIngestResponse, error) {
	auth, err := c.authed()
	if err != nil {
		return nil, err
	}
	if req.ClusterID == "" {
		req.ClusterID = c.signer.ClusterID()
	}
	var out clusterv1.StatusIngestResponse
	if _, err := c.do(ctx, "ingest/status", "/ingest/status", auth, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// IngestCompletion forwards the pod's report unchanged. The controller does not
// get to edit what the pod said: the same bytes are in storage as
// completion.json, and three copies that disagree would be worse than none.
func (c *Client) IngestCompletion(ctx context.Context, req clusterv1.CompletionIngestRequest) (*clusterv1.CompletionIngestResponse, error) {
	auth, err := c.authed()
	if err != nil {
		return nil, err
	}
	if req.ClusterID == "" {
		req.ClusterID = c.signer.ClusterID()
	}
	var out clusterv1.CompletionIngestResponse
	if _, err := c.do(ctx, "ingest/completion", "/ingest/completion", auth, req, &out); err != nil {
		return nil, err
	}
	c.log.Info("completion forwarded",
		"runID", req.RunID, "epoch", req.Epoch, "attempt", req.Attempt,
		"accepted", out.Accepted, "duplicate", out.Duplicate)
	return &out, nil
}

// IngestArtifact streams one spooled object to the control plane.
//
// It is the only call in this client that does not marshal a JSON body, because
// the body is the object: the metadata rides in the query and one header, and
// base64 in a field would cost a third of the bytes on the one path here that
// carries gigabytes. It therefore bypasses do() rather than growing it a mode —
// a helper that sometimes streams and sometimes marshals is a helper whose
// callers have to know which.
//
// The reader is consumed once, so a retry is the caller re-opening the spooled
// file rather than this function rewinding anything. That is why the spool
// keeps the object until the backend has acknowledged it.
func (c *Client) IngestArtifact(ctx context.Context, req clusterv1.ArtifactIngestRequest,
	body io.Reader) (*clusterv1.ArtifactIngestResponse, error) {

	auth, err := c.authed()
	if err != nil {
		return nil, err
	}
	if req.ClusterID == "" {
		req.ClusterID = c.signer.ClusterID()
	}

	q := url.Values{
		clusterv1.QueryRunID:   {string(req.RunID)},
		clusterv1.QueryEpoch:   {strconv.FormatInt(req.Epoch, 10)},
		clusterv1.QueryAttempt: {strconv.Itoa(int(req.Attempt))},
		clusterv1.QueryKey:     {req.Key},
	}
	target := c.base + clusterv1.BasePath + "/ingest/artifacts?" + q.Encode()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, target, body)
	if err != nil {
		return nil, fmt.Errorf("cluster-api ingest/artifacts: %w", err)
	}
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set(clusterv1.HeaderControllerVersion, c.version)
	httpReq.Header.Set("Authorization", "Bearer "+auth)
	if req.ContentType != "" {
		httpReq.Header.Set("Content-Type", req.ContentType)
	}
	if req.SHA256 != "" {
		httpReq.Header.Set(clusterv1.HeaderArtifactSHA256, req.SHA256)
	}
	// Stated, so the backend can refuse an oversized object on its headers
	// rather than after receiving it. The spool knows the size exactly: it
	// wrote the file.
	httpReq.ContentLength = req.SizeBytes

	// No client timeout on this one request. c.http bounds a whole exchange,
	// which is right for a message about a run and wrong for a gigabyte of log
	// over a link the controller does not choose: the deadline that applies
	// here is the caller's context, which ends when the controller does.
	resp, err := c.streamer().Do(httpReq)
	if err != nil {
		return nil, &TransportError{Op: "ingest/artifacts", Err: err}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		_ = resp.Body.Close()
	}()

	payload, err := io.ReadAll(io.LimitReader(resp.Body, clusterv1.MaxRequestBytes))
	if err != nil {
		return nil, &TransportError{Op: "ingest/artifacts", Err: err}
	}
	if resp.StatusCode >= 400 {
		return nil, problemFrom("ingest/artifacts", resp.StatusCode, payload)
	}

	var out clusterv1.ArtifactIngestResponse
	if len(payload) > 0 {
		if err := json.Unmarshal(payload, &out); err != nil {
			return nil, fmt.Errorf("cluster-api ingest/artifacts: decode response (%d bytes, status %d): %w",
				len(payload), resp.StatusCode, err)
		}
	}
	c.log.Info("artifact forwarded",
		"runID", req.RunID, "key", req.Key, "bytes", req.SizeBytes, "duplicate", out.Duplicate)
	return &out, nil
}

// InputBody is one input file as the backend streams it. The caller reads it
// to the end, checks it against the lease's InputRef — never against these
// headers, which say only what the backend believes — and closes it.
type InputBody struct {
	io.ReadCloser
	// SizeBytes is the stated Content-Length, or -1 when none was stated.
	SizeBytes int64
	// SHA256 is the digest the backend's manifest records, from the
	// X-Haliphron-SHA256 header. Informational: the lease's own copy is the
	// one the controller verifies against.
	SHA256 string
}

// LeaseInput opens one input file of a leased run, the call the controller
// makes for every entry of Lease.Inputs before it acknowledges.
//
// file is the entry's key without its inputs/ prefix, already checked by the
// caller with runv1.InputKey. The request carries the lease's epoch, and the
// answers that matter come back as Problems like every other call: a stale
// epoch is abandon, an input the run does not have is fatal, and the rest is
// retry. This function interprets none of them.
//
// It streams, for IngestArtifact's reason: the body is the object. And it logs
// nothing on success — not the name, not the size — because an input is what a
// person sent, and its name is their words.
func (c *Client) LeaseInput(ctx context.Context, runID runv1.ULID, epoch int64, file string) (*InputBody, error) {
	auth, err := c.authed()
	if err != nil {
		return nil, err
	}
	q := url.Values{clusterv1.QueryEpoch: {strconv.FormatInt(epoch, 10)}}
	target := c.base + clusterv1.BasePath + "/leases/" + url.PathEscape(string(runID)) +
		"/inputs/" + url.PathEscape(file) + "?" + q.Encode()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("cluster-api leases/inputs: %w", err)
	}
	httpReq.Header.Set("Accept", "application/octet-stream, application/problem+json")
	httpReq.Header.Set(clusterv1.HeaderControllerVersion, c.version)
	httpReq.Header.Set("Authorization", "Bearer "+auth)

	resp, err := c.streamer().Do(httpReq)
	if err != nil {
		// The URL comes off: a *url.Error quotes it, and the URL ends in the
		// file's name.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return nil, &TransportError{Op: "leases/inputs", Err: err}
	}
	if resp.StatusCode >= 400 {
		defer func() {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
			_ = resp.Body.Close()
		}()
		payload, err := io.ReadAll(io.LimitReader(resp.Body, clusterv1.MaxRequestBytes))
		if err != nil {
			return nil, &TransportError{Op: "leases/inputs", Err: err}
		}
		return nil, problemFrom("leases/inputs", resp.StatusCode, payload)
	}
	if resp.StatusCode != http.StatusOK {
		// A 204 or a redirect that was not followed: nothing here is an input,
		// and the backend has no business answering this way. Retry rather
		// than fatal — a proxy in the middle is the likelier author.
		_ = resp.Body.Close()
		return nil, &clusterv1.Problem{
			Title:  fmt.Sprintf("leases/inputs: status %d is not an input", resp.StatusCode),
			Status: int32(resp.StatusCode), Code: clusterv1.CodeInternal, Action: clusterv1.ActionRetry,
		}
	}
	return &InputBody{
		ReadCloser: resp.Body,
		SizeBytes:  resp.ContentLength,
		SHA256:     resp.Header.Get(clusterv1.HeaderArtifactSHA256),
	}, nil
}

// LeaseMessages reads a session's messages above after: the call a controller
// makes when a messages command names a seq it does not hold yet (Cluster API
// §10a). At most runv1.MaxMessagesPerFetch come back, in seq order, and the
// backend marks them delivered.
//
// It is fenced like the ack: a stale epoch comes back as a Problem whose
// action is abandon, and this function interprets that no more than any other
// answer. Nothing about a message is logged, not even its size: it is what a
// person wrote to an agent.
func (c *Client) LeaseMessages(ctx context.Context, runID runv1.ULID, epoch, after int64) (*clusterv1.LeaseMessagesResponse, error) {
	auth, err := c.authed()
	if err != nil {
		return nil, err
	}
	q := url.Values{
		clusterv1.QueryEpoch: {strconv.FormatInt(epoch, 10)},
		runv1.QueryAfter:     {strconv.FormatInt(after, 10)},
	}
	path := "/leases/" + url.PathEscape(string(runID)) + "/messages?" + q.Encode()
	var out clusterv1.LeaseMessagesResponse
	if _, err := c.doMethod(ctx, http.MethodGet, "leases/messages", path, auth, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// LeaseGitCredential asks for a fresh git token of one scope for a run this
// controller holds, on behalf of its pod (Cluster API §10b). Fenced like the
// ack. The response carries a credential and is never logged, not even its
// length; the caller relays it and keeps nothing.
func (c *Client) LeaseGitCredential(ctx context.Context, runID runv1.ULID, epoch int64, scope string) (*clusterv1.LeaseGitCredentialResponse, error) {
	auth, err := c.authed()
	if err != nil {
		return nil, err
	}
	q := url.Values{clusterv1.QueryEpoch: {strconv.FormatInt(epoch, 10)}}
	path := "/leases/" + url.PathEscape(string(runID)) + "/git-credential?" + q.Encode()
	var out clusterv1.LeaseGitCredentialResponse
	if _, err := c.do(ctx, "leases/git-credential", path, auth,
		clusterv1.LeaseGitCredentialRequest{Scope: scope}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// IngestTurn forwards one finished turn of a session, as the pod posted it.
// Idempotent on the far side, so the caller repeats it until it gets an
// answer other than a retry. The reply is the agent's words to a person and
// is never logged; the turn's number and outcome are.
func (c *Client) IngestTurn(ctx context.Context, req clusterv1.TurnIngestRequest) (*clusterv1.TurnIngestResponse, error) {
	auth, err := c.authed()
	if err != nil {
		return nil, err
	}
	if req.ClusterID == "" {
		req.ClusterID = c.signer.ClusterID()
	}
	var out clusterv1.TurnIngestResponse
	if _, err := c.do(ctx, "ingest/turns", "/ingest/turns", auth, req, &out); err != nil {
		return nil, err
	}
	c.log.Info("turn forwarded",
		"runID", req.RunID, "epoch", req.Epoch, "attempt", req.Attempt,
		"turn", req.Turn.Turn, "duplicate", out.Duplicate)
	return &out, nil
}

// SyncRole settles an AgentRole manifest with the role it describes.
func (c *Client) SyncRole(ctx context.Context, name string, req clusterv1.RoleSyncRequest) (*clusterv1.RoleSyncResponse, error) {
	auth, err := c.authed()
	if err != nil {
		return nil, err
	}
	var out clusterv1.RoleSyncResponse
	if _, err := c.doMethod(ctx, http.MethodPut, "sync role", c.rolePath(name), auth, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// WithdrawRole settles the deletion of an AgentRole manifest.
func (c *Client) WithdrawRole(ctx context.Context, name string, req clusterv1.RoleWithdrawRequest) (*clusterv1.RoleWithdrawResponse, error) {
	auth, err := c.authed()
	if err != nil {
		return nil, err
	}
	var out clusterv1.RoleWithdrawResponse
	if _, err := c.do(ctx, "withdraw role", c.rolePath(name)+"/withdraw", auth, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) rolePath(name string) string {
	return fmt.Sprintf("/clusters/%s/roles/%s", c.signer.ClusterID(), url.PathEscape(name))
}
