package restapi

import (
	"encoding/json"
	"net/http"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// The configuration endpoints: roles, clusters, secrets and tokens.
//
// They are what makes the platform usable without the UI — the scenario the MCP
// configuration tools exist for too — and they are all admin-scoped except the
// reads, because a role is what decides which tools an agent may run.

// ---------------------------------------------------------------------------
// roles
// ---------------------------------------------------------------------------

type roleResponse struct {
	Name      string          `json:"name"`
	Spec      json.RawMessage `json:"spec"`
	CreatedBy string          `json:"created_by"`
	UpdatedBy string          `json:"updated_by,omitempty"`
	UpdatedAt time.Time       `json:"updated_at"`
	Revision  int64           `json:"revision"`
	// Manifest is set for a role an AgentRole manifest describes.
	Manifest *roleManifest `json:"manifest,omitempty"`
}

type roleManifest struct {
	ClusterID string `json:"cluster_id"`
	Cluster   string `json:"cluster"`
	// Synced false is a role saved through the API whose manifest the
	// controller has not rewritten yet.
	Synced bool `json:"synced"`
}

func roleView(r store.Role) roleResponse {
	view := roleResponse{
		Name: r.Name, Spec: r.Spec, CreatedBy: r.CreatedBy, UpdatedBy: r.UpdatedBy,
		UpdatedAt: r.UpdatedAt, Revision: r.Revision,
	}
	if r.ManifestClusterID != "" {
		view.Manifest = &roleManifest{
			ClusterID: string(r.ManifestClusterID), Cluster: r.ManifestCluster, Synced: !r.ChangedSinceManifest(),
		}
	}
	return view
}

func (s *Server) listRoles(w http.ResponseWriter, r *http.Request, c caller) {
	roles, err := s.app.Roles(r.Context(), c.Access())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	items := make([]roleResponse, 0, len(roles))
	for _, role := range roles {
		items = append(items, roleView(role))
	}
	s.write(w, http.StatusOK, map[string]any{"roles": items})
}

func (s *Server) getRole(w http.ResponseWriter, r *http.Request, c caller) {
	role, err := s.app.Role(r.Context(), r.PathValue("name"), c.Access())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, roleView(role))
}

// putRole creates or replaces a role.
//
// PUT rather than PATCH, and the whole spec every time: a role is edited in a
// UI that holds the whole object, and merge semantics on a document whose
// shape changes with the product is where a half-applied edit becomes a run
// with the wrong tool policy.
func (s *Server) putRole(w http.ResponseWriter, r *http.Request, c caller) {
	var spec json.RawMessage
	if _, ok := s.decode(w, r, &spec); !ok {
		return
	}

	role, err := s.app.PutRole(r.Context(), r.PathValue("name"), spec, c.Name())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, roleView(role))
}

type inspectMarketplaceRequest struct {
	URL string `json:"url"`
	Ref string `json:"ref,omitempty"`
}

// inspectMarketplace reads a marketplace's manifest for the role form. A
// catalogue that cannot be read is a 200 with found false and a problem: the
// request was fine, and the form falls back to being typed into.
func (s *Server) inspectMarketplace(w http.ResponseWriter, r *http.Request, _ caller) {
	var req inspectMarketplaceRequest
	if _, ok := s.decode(w, r, &req); !ok {
		return
	}
	got, err := s.app.InspectMarketplace(r.Context(), req.URL, req.Ref)
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	plugins := make([]map[string]any, 0, len(got.Plugins))
	for _, p := range got.Plugins {
		item := map[string]any{"name": p.Name}
		if p.Description != "" {
			item["description"] = p.Description
		}
		if p.Version != "" {
			item["version"] = p.Version
		}
		plugins = append(plugins, item)
	}
	body := map[string]any{"url": got.URL, "found": got.Found, "plugins": plugins}
	for k, v := range map[string]string{
		"ref": got.Ref, "name": got.Name, "description": got.Description,
		"manifest_path": got.ManifestPath, "problem": got.Problem,
	} {
		if v != "" {
			body[k] = v
		}
	}
	s.write(w, http.StatusOK, body)
}

// deleteRole is a soft delete. Runs admitted under the role keep naming it:
// their specs are frozen, and the role is part of what they froze.
func (s *Server) deleteRole(w http.ResponseWriter, r *http.Request, c caller) {
	if err := s.app.Store().DeleteRole(r.Context(), r.PathValue("name"), c.Name()); err != nil {
		s.failFor(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// clusters
// ---------------------------------------------------------------------------

type clusterResponse struct {
	ClusterID         string            `json:"cluster_id"`
	Name              string            `json:"name"`
	Labels            map[string]string `json:"labels,omitempty"`
	Status            string            `json:"status"`
	AgentNamespace    string            `json:"agent_namespace"`
	ControllerVersion string            `json:"controller_version"`
	// RuntimeKind is kubernetes or docker. For a Docker host agent_namespace
	// is the agents network and docker_version stands where k8s_version does.
	RuntimeKind   string   `json:"runtime_kind"`
	K8sVersion    string   `json:"k8s_version,omitempty"`
	DockerVersion string   `json:"docker_version,omitempty"`
	Runtimes      []string `json:"runtimes,omitempty"`
	// Environments are what the cluster last reported it can mount. Always
	// present, [] for none, so the role editor can tell "none" from "an older
	// backend".
	Environments  []string `json:"environments"`
	CapacitySlots int32    `json:"capacity_slots"`
	FreeSlots     int32    `json:"free_slots"`
	// ActiveRuns is what the backend believes is on the cluster now, Leased
	// through Running and Unknown — beside free_slots, which is what the
	// cluster itself last said.
	ActiveRuns      int64      `json:"active_runs"`
	QuotaExhausted  bool       `json:"quota_exhausted"`
	RegisteredAt    time.Time  `json:"registered_at"`
	LastHeartbeatAt *time.Time `json:"last_heartbeat_at,omitempty"`
	RevokedReason   string     `json:"revoked_reason,omitempty"`
	// RoleSource is the one cluster whose AgentRole manifests write roles.
	RoleSource bool `json:"role_source"`
}

func (s *Server) listClusters(w http.ResponseWriter, r *http.Request, _ caller) {
	clusters, err := s.app.ClusterHealth(r.Context())
	if err != nil {
		s.failFor(w, r, err)
		return
	}

	items := make([]clusterResponse, 0, len(clusters))
	for _, h := range clusters {
		c := h.Cluster
		runtimes := make([]string, 0, len(c.Runtimes))
		for _, rt := range c.Runtimes {
			runtimes = append(runtimes, string(rt))
		}
		items = append(items, clusterResponse{
			ClusterID: string(c.ID), Name: c.Name, Labels: c.Labels, Status: c.Status,
			AgentNamespace: c.AgentNamespace, ControllerVersion: c.ControllerVersion,
			RuntimeKind: string(c.RuntimeKind), K8sVersion: c.K8sVersion,
			DockerVersion: c.DockerVersion, Runtimes: runtimes,
			Environments:  nonNilStrings(c.Environments),
			CapacitySlots: c.CapacitySlots, FreeSlots: c.FreeSlots,
			QuotaExhausted: c.QuotaExhausted, RegisteredAt: c.RegisteredAt,
			LastHeartbeatAt: c.LastHeartbeatAt, RevokedReason: c.RevokedReason,
			ActiveRuns: h.ActiveRuns, RoleSource: c.RoleSource,
		})
	}
	// No public key here, and no credential of any kind: there is none to
	// show. What the control plane holds is the public half of a pair the
	// controller generated, and printing it in an API response would only
	// invite somebody to think it is a secret.
	s.write(w, http.StatusOK, map[string]any{"clusters": items})
}

type bootstrapTokenRequest struct {
	Name       string `json:"name"`
	TTLSeconds int32  `json:"ttl_seconds,omitempty"`
	MaxUses    int    `json:"max_uses,omitempty"`
}

// createBootstrapToken mints the credential a controller registers with. It is
// returned once and stored only as a digest: a dump of that table containing
// the token itself would be a way to register a rogue controller.
func (s *Server) createBootstrapToken(w http.ResponseWriter, r *http.Request, c caller) {
	var req bootstrapTokenRequest
	if _, ok := s.decode(w, r, &req); !ok {
		return
	}
	if req.Name == "" {
		s.fail(w, http.StatusUnprocessableEntity, "invalid_request", "a name is required", "name")
		return
	}
	ttl := time.Duration(req.TTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}

	token, err := s.app.Store().CreateBootstrapToken(r.Context(), req.Name, c.Name(), ttl, req.MaxUses)
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.write(w, http.StatusCreated, map[string]any{
		"token_id":   string(token.ID),
		"name":       token.Name,
		"token":      token.Token,
		"expires_at": token.ExpiresAt,
		"max_uses":   token.MaxUses,
	})
}

func (s *Server) listBootstrapTokens(w http.ResponseWriter, r *http.Request, _ caller) {
	tokens, err := s.app.Store().ListBootstrapTokens(r.Context())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	items := make([]map[string]any, 0, len(tokens))
	for _, t := range tokens {
		items = append(items, map[string]any{
			"token_id": string(t.ID), "name": t.Name, "expires_at": t.ExpiresAt,
			"max_uses": t.MaxUses, "uses": t.Uses,
			"created_by": t.CreatedBy, "created_at": t.CreatedAt, "revoked_at": t.RevokedAt,
		})
	}
	s.write(w, http.StatusOK, map[string]any{"bootstrap_tokens": items})
}

type revokeRequest struct {
	Reason string `json:"reason,omitempty"`
}

// revokeCluster ends a cluster's ability to act, within the life of a token
// already issued. Its runs are left alone: they are the record of work that
// happened, and what to do with the ones still in flight is an operator's
// decision rather than a side effect.
func (s *Server) revokeCluster(w http.ResponseWriter, r *http.Request, c caller) {
	var req revokeRequest
	if _, ok := s.decode(w, r, &req); !ok {
		return
	}
	id := runv1.ULID(r.PathValue("id"))
	if err := s.app.Store().RevokeCluster(r.Context(), id, req.Reason); err != nil {
		s.failFor(w, r, err)
		return
	}
	if err := s.app.Store().Audit(r.Context(), store.AuditEntry{
		Actor: c.Name(), ActorKind: "user", Action: store.AuditClusterRevoked,
		SubjectKind: "cluster", SubjectID: string(id), ClusterID: id,
		Payload: map[string]any{"reason": req.Reason},
	}); err != nil {
		s.internal(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type patchClusterRequest struct {
	RoleSource *bool `json:"role_source"`
}

// patchCluster names the cluster whose AgentRole manifests write the
// installation's roles, or stops it. It is the only thing about a cluster that
// is decided here: everything else is what its controller reports.
func (s *Server) patchCluster(w http.ResponseWriter, r *http.Request, c caller) {
	var req patchClusterRequest
	if _, ok := s.decode(w, r, &req); !ok {
		return
	}
	if req.RoleSource == nil {
		s.fail(w, http.StatusUnprocessableEntity, "invalid_request", "role_source is required: true or false", "role_source")
		return
	}
	cluster, err := s.app.SetRoleSource(r.Context(), runv1.ULID(r.PathValue("id")), *req.RoleSource, c.Name())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, map[string]any{
		"cluster_id": string(cluster.ID), "name": cluster.Name, "role_source": cluster.RoleSource,
	})
}

// deleteCluster removes the row of a cluster that has been revoked and that no
// run records as having run on it. Revoke first, then delete, the order tokens
// follow; and a cluster with runs is kept for as long as they are, because it
// is where they ran.
func (s *Server) deleteCluster(w http.ResponseWriter, r *http.Request, c caller) {
	if err := s.app.Store().DeleteCluster(r.Context(), runv1.ULID(r.PathValue("id")), c.Name()); err != nil {
		s.failFor(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// secrets
// ---------------------------------------------------------------------------

type secretRequest struct {
	// Value is a managed secret: encrypted here under a key of its own, whose
	// wrapping key never enters the database.
	Value string `json:"value,omitempty"`
	// Ref is a referenced secret: a pointer into the customer's Vault or
	// External Secrets, which the backend never resolves itself.
	Ref string `json:"ref,omitempty"`
}

func (s *Server) putSecret(w http.ResponseWriter, r *http.Request, c caller) {
	var req secretRequest
	if _, ok := s.decode(w, r, &req); !ok {
		return
	}
	name := r.PathValue("name")

	switch {
	case req.Value != "" && req.Ref != "":
		s.fail(w, http.StatusUnprocessableEntity, "invalid_request",
			"a secret is either managed or referenced, not both", "value")
	case req.Value != "":
		secret, err := s.app.Store().PutManagedSecret(r.Context(), name, []byte(req.Value), "", c.Name())
		if err != nil {
			s.failFor(w, r, err)
			return
		}
		s.write(w, http.StatusOK, map[string]any{"name": secret.Name, "kind": secret.Kind})
	case req.Ref != "":
		secret, err := s.app.Store().PutReferencedSecret(r.Context(), name, req.Ref, "", c.Name())
		if err != nil {
			s.failFor(w, r, err)
			return
		}
		s.write(w, http.StatusOK, map[string]any{
			"name": secret.Name, "kind": secret.Kind, "ref": secret.RefURI})
	default:
		s.fail(w, http.StatusUnprocessableEntity, "invalid_request",
			"either value or ref is required", "value")
	}
}

func (s *Server) listSecrets(w http.ResponseWriter, r *http.Request, _ caller) {
	secrets, err := s.app.Store().ListSecrets(r.Context())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	items := make([]map[string]any, 0, len(secrets))
	for _, secret := range secrets {
		// Names, kinds and references. Never a value, and never a ciphertext:
		// an endpoint that returns one turns a read scope into a credential.
		item := map[string]any{
			"name": secret.Name, "kind": secret.Kind, "ref": secret.RefURI,
			"updated_at": secret.UpdatedAt, "rotated_at": secret.RotatedAt,
		}
		if secret.Endpoint != "" {
			item["endpoint"] = secret.Endpoint
		}
		items = append(items, item)
	}
	s.write(w, http.StatusOK, map[string]any{"secrets": items})
}

type modelCredentialRequest struct {
	Type    string `json:"type"`
	Value   string `json:"value,omitempty"`
	Ref     string `json:"ref,omitempty"`
	BaseURL string `json:"base_url,omitempty"`
}

func (s *Server) getModelCredential(w http.ResponseWriter, r *http.Request, _ caller) {
	cred, err := s.app.ModelCredential(r.Context())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, modelCredentialBody(cred))
}

func (s *Server) putModelCredential(w http.ResponseWriter, r *http.Request, c caller) {
	var req modelCredentialRequest
	if _, ok := s.decode(w, r, &req); !ok {
		return
	}
	cred, err := s.app.PutModelCredential(r.Context(), app.ModelCredentialRequest{
		Type: req.Type, Value: req.Value, Ref: req.Ref, BaseURL: req.BaseURL,
	}, c.Name())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, modelCredentialBody(cred))
}

func modelCredentialBody(cred app.ModelCredential) map[string]any {
	body := map[string]any{
		"secret_name": cred.SecretName,
		"configured":  cred.Configured,
	}
	for k, v := range map[string]string{
		"name": cred.Name, "kind": cred.Kind, "type": cred.Type, "ref": cred.Ref, "base_url": cred.BaseURL,
		"problem": cred.Problem,
	} {
		if v != "" {
			body[k] = v
		}
	}
	if cred.UpdatedAt != nil {
		body["updated_at"] = cred.UpdatedAt
	}
	return body
}

type gitCredentialRequest struct {
	Provider string `json:"provider,omitempty"`
	Value    string `json:"value,omitempty"`
	Ref      string `json:"ref,omitempty"`
}

func (s *Server) getGitCredential(w http.ResponseWriter, r *http.Request, _ caller) {
	cred, err := s.app.GitCredential(r.Context())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, gitCredentialBody(cred))
}

func (s *Server) putGitCredential(w http.ResponseWriter, r *http.Request, c caller) {
	var req gitCredentialRequest
	if _, ok := s.decode(w, r, &req); !ok {
		return
	}
	cred, err := s.app.PutGitCredential(r.Context(), app.GitCredentialRequest{
		Provider: req.Provider, Value: req.Value, Ref: req.Ref,
	}, c.Name())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, gitCredentialBody(cred))
}

func gitCredentialBody(cred app.GitCredential) map[string]any {
	tokens := make([]map[string]any, 0, len(cred.Tokens))
	for _, token := range cred.Tokens {
		item := map[string]any{"secret_name": token.SecretName, "configured": token.Configured}
		for k, v := range map[string]string{
			"provider": string(token.Provider), "kind": token.Kind, "problem": token.Problem,
		} {
			if v != "" {
				item[k] = v
			}
		}
		if token.UpdatedAt != nil {
			item["updated_at"] = token.UpdatedAt
		}
		tokens = append(tokens, item)
	}
	body := map[string]any{
		"secret_name": cred.SecretName,
		"configured":  cred.Configured(),
		"tokens":      tokens,
	}
	if cred.Problem != "" {
		body["problem"] = cred.Problem
	}
	return body
}

type gitHubAppRequest struct {
	AppID          string `json:"app_id"`
	PrivateKey     string `json:"private_key,omitempty"`
	Host           string `json:"host,omitempty"`
	AllowWorkflows bool   `json:"allow_workflows,omitempty"`
}

func (s *Server) getGitHubApp(w http.ResponseWriter, r *http.Request, _ caller) {
	status, err := s.app.GitHubAppStatus(r.Context())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, gitHubAppBody(status))
}

func (s *Server) putGitHubApp(w http.ResponseWriter, r *http.Request, c caller) {
	var req gitHubAppRequest
	if _, ok := s.decode(w, r, &req); !ok {
		return
	}
	status, err := s.app.PutGitHubApp(r.Context(), app.GitHubAppRequest{
		AppID: req.AppID, PrivateKey: req.PrivateKey, Host: req.Host, AllowWorkflows: req.AllowWorkflows,
	}, c.Name())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, gitHubAppBody(status))
}

func (s *Server) deleteGitHubApp(w http.ResponseWriter, r *http.Request, c caller) {
	if err := s.app.DeleteGitHubApp(r.Context(), c.Name()); err != nil {
		s.failFor(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// gitHubAppBody is the App without its key, which is never sent back.
func gitHubAppBody(status app.GitHubAppStatus) map[string]any {
	body := map[string]any{"configured": status.Configured}
	if !status.Configured {
		return body
	}
	owners := status.Owners
	if owners == nil {
		owners = []string{}
	}
	body["allow_workflows"] = status.AllowWorkflows
	body["owners"] = owners
	for k, v := range map[string]string{
		"source": status.Source, "app_id": status.AppID, "host": status.Host,
		"name": status.Name, "problem": status.Problem,
	} {
		if v != "" {
			body[k] = v
		}
	}
	return body
}

// ---------------------------------------------------------------------------
// run retention
// ---------------------------------------------------------------------------

type runRetentionRequest struct {
	// A pointer so that a body without it is refused rather than read as
	// zero, which keeps failed runs for ever.
	FailedRetentionSeconds *int64 `json:"failed_retention_seconds"`
}

func (s *Server) getRunRetention(w http.ResponseWriter, r *http.Request, _ caller) {
	keep, err := s.app.RunRetention(r.Context())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, runRetentionBody(keep))
}

func (s *Server) putRunRetention(w http.ResponseWriter, r *http.Request, c caller) {
	var req runRetentionRequest
	if _, ok := s.decode(w, r, &req); !ok {
		return
	}
	if req.FailedRetentionSeconds == nil {
		s.fail(w, http.StatusUnprocessableEntity, "invalid_request",
			"failed_retention_seconds is required; 0 keeps failed runs for ever", "failed_retention_seconds")
		return
	}
	seconds := *req.FailedRetentionSeconds
	if seconds < 0 || seconds > int64(app.MaxFailedRunRetention/time.Second) {
		// Bounded here as well as in app so the conversion cannot overflow.
		s.fail(w, http.StatusUnprocessableEntity, "invalid_request",
			"failed_retention_seconds is out of range", "failed_retention_seconds")
		return
	}
	keep, err := s.app.PutFailedRunRetention(r.Context(), time.Duration(seconds)*time.Second, c.Name())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, runRetentionBody(keep))
}

func runRetentionBody(keep app.RunRetention) map[string]any {
	body := map[string]any{
		"failed_retention_seconds": int64(keep.Failed / time.Second),
		"retention_seconds":        int64(keep.All / time.Second),
		"source":                   keep.Source,
	}
	if keep.UpdatedAt != nil {
		body["updated_by"] = keep.UpdatedBy
		body["updated_at"] = keep.UpdatedAt
	}
	return body
}

// ---------------------------------------------------------------------------
// token retention
// ---------------------------------------------------------------------------

type tokenRetentionRequest struct {
	// A pointer so that a body without it is refused rather than read as
	// zero, which keeps per-run tokens for ever.
	RunTokenRetentionSeconds *int64 `json:"run_token_retention_seconds"`
}

func (s *Server) getTokenRetention(w http.ResponseWriter, r *http.Request, _ caller) {
	keep, err := s.app.TokenRetention(r.Context())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, tokenRetentionBody(keep))
}

func (s *Server) putTokenRetention(w http.ResponseWriter, r *http.Request, c caller) {
	var req tokenRetentionRequest
	if _, ok := s.decode(w, r, &req); !ok {
		return
	}
	if req.RunTokenRetentionSeconds == nil {
		s.fail(w, http.StatusUnprocessableEntity, "invalid_request",
			"run_token_retention_seconds is required; 0 keeps per-run tokens for ever", "run_token_retention_seconds")
		return
	}
	seconds := *req.RunTokenRetentionSeconds
	if seconds < 0 || seconds > int64(app.MaxRunTokenRetention/time.Second) {
		// Bounded here as well as in app so the conversion cannot overflow.
		s.fail(w, http.StatusUnprocessableEntity, "invalid_request",
			"run_token_retention_seconds is out of range", "run_token_retention_seconds")
		return
	}
	keep, err := s.app.PutRunTokenRetention(r.Context(), time.Duration(seconds)*time.Second, c.Name())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, tokenRetentionBody(keep))
}

func tokenRetentionBody(keep app.TokenRetention) map[string]any {
	body := map[string]any{
		"run_token_retention_seconds": int64(keep.RunTokens / time.Second),
		"source":                      keep.Source,
	}
	if keep.UpdatedAt != nil {
		body["updated_by"] = keep.UpdatedBy
		body["updated_at"] = keep.UpdatedAt
	}
	return body
}

// ---------------------------------------------------------------------------
// run limits
// ---------------------------------------------------------------------------

type runLimitsRequest struct {
	// A pointer so that a body without it is refused rather than read as zero.
	MaxReposPerRun *int `json:"max_repos_per_run"`
}

// getRunLimits needs only runs:read: the forms that build a run — a schedule's,
// an alert receiver's — have to know the limit to enforce it as the user types.
func (s *Server) getRunLimits(w http.ResponseWriter, r *http.Request, _ caller) {
	limits, err := s.app.RunLimits(r.Context())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, runLimitsBody(limits))
}

func (s *Server) putRunLimits(w http.ResponseWriter, r *http.Request, c caller) {
	var req runLimitsRequest
	if _, ok := s.decode(w, r, &req); !ok {
		return
	}
	if req.MaxReposPerRun == nil {
		s.fail(w, http.StatusUnprocessableEntity, "invalid_request",
			"max_repos_per_run is required", "max_repos_per_run")
		return
	}
	limits, err := s.app.PutRunLimits(r.Context(), *req.MaxReposPerRun, c.Name())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, runLimitsBody(limits))
}

// ---------------------------------------------------------------------------
// repository policy
// ---------------------------------------------------------------------------

type repositoryPolicyRequest struct {
	// Pointers so that a body without them is refused rather than read as
	// "off" and "nothing": a PUT that drops the list by omission is a list
	// that is gone.
	Enabled *bool     `json:"enabled"`
	Allowed *[]string `json:"allowed"`
}

func (s *Server) getRepositoryPolicy(w http.ResponseWriter, r *http.Request, _ caller) {
	policy, err := s.app.RepositoryPolicy(r.Context())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, repositoryPolicyBody(policy))
}

func (s *Server) putRepositoryPolicy(w http.ResponseWriter, r *http.Request, c caller) {
	var req repositoryPolicyRequest
	if _, ok := s.decode(w, r, &req); !ok {
		return
	}
	switch {
	case req.Enabled == nil:
		s.fail(w, http.StatusUnprocessableEntity, "invalid_request", "enabled is required", "enabled")
		return
	case req.Allowed == nil:
		s.fail(w, http.StatusUnprocessableEntity, "invalid_request",
			"allowed is required; send [] for no entries", "allowed")
		return
	}
	policy, err := s.app.PutRepositoryPolicy(r.Context(), *req.Enabled, *req.Allowed, c.Name())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, repositoryPolicyBody(policy))
}

func repositoryPolicyBody(p app.RepositoryPolicy) map[string]any {
	source := "default"
	if p.Saved {
		source = "database"
	}
	body := map[string]any{
		"enabled":     p.Enabled,
		"allowed":     p.Allowed,
		"max_entries": run.MaxAllowedRepoEntries,
		"source":      source,
	}
	if p.UpdatedAt != nil {
		body["updated_by"] = p.UpdatedBy
		body["updated_at"] = p.UpdatedAt
	}
	return body
}

func runLimitsBody(limits app.RunLimits) map[string]any {
	body := map[string]any{
		"max_repos_per_run":         limits.MaxReposPerRun,
		"default_max_repos_per_run": run.DefaultMaxRepos,
		"max_repos_per_run_ceiling": run.MaxReposCeiling,
		"source":                    limits.Source,
	}
	if limits.UpdatedAt != nil {
		body["updated_by"] = limits.UpdatedBy
		body["updated_at"] = limits.UpdatedAt
	}
	return body
}

// ---------------------------------------------------------------------------
// tokens
// ---------------------------------------------------------------------------

type tokenRequest struct {
	Name       string   `json:"name"`
	Scopes     []string `json:"scopes"`
	Subject    string   `json:"subject,omitempty"`
	TTLSeconds int32    `json:"ttl_seconds,omitempty"`
	// AllowedRoles limits the token to these roles. Absent or null is every
	// role.
	AllowedRoles []string `json:"allowed_roles,omitempty"`
}

func (s *Server) createToken(w http.ResponseWriter, r *http.Request, c caller) {
	var req tokenRequest
	if _, ok := s.decode(w, r, &req); !ok {
		return
	}

	token, err := s.app.CreateToken(r.Context(), app.TokenInput{
		Name: req.Name, Scopes: req.Scopes, Subject: req.Subject,
		AllowedRoles: req.AllowedRoles, TTL: time.Duration(req.TTLSeconds) * time.Second,
	}, c.Name())
	if err != nil {
		s.failFor(w, r, err)
		return
	}

	// Returned once. Only the digest is stored, so there is no second chance
	// to read it and no way for this API to show it again.
	w.Header().Set("Cache-Control", "no-store")
	s.write(w, http.StatusCreated, map[string]any{
		"token_id": string(token.ID), "name": token.Name, "token": token.Secret,
		"scopes": token.Scopes, "allowed_roles": token.AllowedRoles, "expires_at": token.ExpiresAt,
	})
}

// patchToken replaces a token's role limit; null lifts it. The role limit is
// the one thing about a token that changes after it is issued, and the field
// is required: a body that leaves it out would otherwise read as "lift the
// limit". The body is read as a map because a struct cannot tell a field set
// to null from a field left out.
func (s *Server) patchToken(w http.ResponseWriter, r *http.Request, c caller) {
	var req map[string]json.RawMessage
	if _, ok := s.decode(w, r, &req); !ok {
		return
	}
	raw, present := req["allowed_roles"]
	if !present {
		s.fail(w, http.StatusUnprocessableEntity, "invalid_request",
			"allowed_roles is required: a list of role names, or null for every role", "allowed_roles")
		return
	}
	// null leaves roles nil, every role; [] decodes to an empty list, which
	// app refuses rather than reading it as every role.
	var roles []string
	if err := json.Unmarshal(raw, &roles); err != nil {
		s.fail(w, http.StatusUnprocessableEntity, "invalid_request",
			"allowed_roles is a list of role names, or null for every role", "allowed_roles")
		return
	}

	token, err := s.app.SetTokenRoles(r.Context(), runv1.ULID(r.PathValue("id")), roles, c.Name())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, tokenView(token))
}

// currentToken describes the caller's own credential, without its secret.
func (s *Server) currentToken(w http.ResponseWriter, r *http.Request, c caller) {
	view := tokenView(c.token)
	// A per-run token is held to its run's limit, which is not on its row.
	view["allowed_roles"] = c.Access().Roles
	s.write(w, http.StatusOK, view)
}

// tokenView is a token as the list shows it. allowed_roles is null for a
// token with no role limit, never absent, so a client can tell "every role"
// from "an older backend".
func tokenView(t store.Token) map[string]any {
	return map[string]any{
		"token_id": string(t.ID), "name": t.Name, "kind": t.Kind, "scopes": t.Scopes,
		"subject": t.Subject, "run_id": string(t.RunID), "allowed_roles": t.AllowedRoles,
		"expires_at": t.ExpiresAt, "created_at": t.CreatedAt, "revoked_at": t.RevokedAt,
	}
}

// listTokens narrows by ?kind= (repeatable) and ?run_id=. An unknown kind is
// refused rather than matching nothing: an empty list read as "no tokens of
// that kind exist" is the wrong answer to a typo.
func (s *Server) listTokens(w http.ResponseWriter, r *http.Request, _ caller) {
	query := r.URL.Query()
	filter := store.TokenFilter{Kinds: query["kind"], RunID: runv1.ULID(query.Get("run_id"))}
	for _, kind := range filter.Kinds {
		switch kind {
		case store.TokenKindUser, store.TokenKindService, store.TokenKindRunMCP:
		default:
			s.fail(w, http.StatusUnprocessableEntity, "invalid_request", "unknown token kind "+kind, "kind")
			return
		}
	}
	tokens, err := s.app.Store().ListTokens(r.Context(), filter)
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	items := make([]map[string]any, 0, len(tokens))
	for _, t := range tokens {
		items = append(items, tokenView(t))
	}
	s.write(w, http.StatusOK, map[string]any{"tokens": items})
}

func (s *Server) revokeToken(w http.ResponseWriter, r *http.Request, _ caller) {
	if err := s.app.Store().RevokeToken(r.Context(), runv1.ULID(r.PathValue("id"))); err != nil {
		s.failFor(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// removeToken deletes the row of a token that has already ended. DELETE on the
// token itself stays what it has always been, revocation: a client written
// against that meaning must not start erasing rows.
func (s *Server) removeToken(w http.ResponseWriter, r *http.Request, c caller) {
	if err := s.app.Store().DeleteToken(r.Context(), runv1.ULID(r.PathValue("id")), c.Name()); err != nil {
		s.failFor(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// nonNilStrings is in, or an empty slice: a JSON array, never null.
func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
