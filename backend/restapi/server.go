// Package restapi is the public API on :8080 — the listener clients, the UI
// and the chat adapters speak to.
//
// It is transport and nothing else: every decision about what a run may be
// lives in app, so that a run started from REST, from MCP and from Slack is the
// same run admitted by the same rules. What belongs here is the shape of the
// wire — snake_case, cursor pagination, Idempotency-Key, an error envelope with
// a field name in it — and the authentication model, which is a bearer token
// with scopes rather than the self-signed cluster JWTs of the other listener.
//
// Two exceptions to the bearer token. A chat server's outgoing webhook cannot
// hold one, and authenticates with the shared secret the chat server issued
// instead; such a handler is mounted by the package that owns the platform
// (Mount), and checks that secret itself. And Alertmanager delivers to an
// alert receiver, and an issue tracker to a tracker trigger, with that object's
// own credential, which app checks.
package restapi

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// Server is the public API.
type Server struct {
	app *app.Service
	log *slog.Logger
	// mounts are handlers another package serves on this listener under its
	// own authentication: today, the chat platforms' webhooks.
	mounts []mount
}

type mount struct {
	pattern string
	handler http.Handler
}

// Mount serves a handler on this listener outside the bearer-token scheme.
// It is for a caller that cannot hold one of this API's tokens — a chat
// server's outgoing webhook, which authenticates with a shared secret of its
// own that the handler checks — and the handler is the whole of the check.
func (s *Server) Mount(pattern string, h http.Handler) *Server {
	s.mounts = append(s.mounts, mount{pattern: pattern, handler: h})
	return s
}

// New builds it over the use cases.
func New(service *app.Service, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{app: service, log: logger}
}

// BasePath is the versioned prefix. The version is in the path rather than in a
// header because it is the thing a customer's script pins, and a pinned version
// that is invisible in a URL is a version nobody notices changing.
const BasePath = "/api/v1"

// HooksPath is where issue trackers deliver.
const HooksPath = BasePath + "/hooks"

// maxRequestBytes bounds a public request. Larger than the Cluster API's ceiling
// because a prompt legitimately grows — a workflow step's prompt carries the
// output of the steps before it — and still finite.
const maxRequestBytes = 8 << 20

// Handler is the routed API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST "+BasePath+"/runs", s.scoped(store.ScopeRunsWrite, s.createRun))
	mux.HandleFunc("GET "+BasePath+"/runs", s.scoped(store.ScopeRunsRead, s.listRuns))
	mux.HandleFunc("GET "+BasePath+"/runs/{id}", s.scoped(store.ScopeRunsRead, s.getRun))
	mux.HandleFunc("GET "+BasePath+"/runs/{id}/result", s.scoped(store.ScopeRunsRead, s.runResult))
	mux.HandleFunc("GET "+BasePath+"/runs/{id}/logs", s.scoped(store.ScopeRunsRead, s.runLogs))
	// One chunk by name. It exists only for relay mode, where the listing has
	// no presigned link to hand out and the volume this process holds is the
	// only place the bytes are.
	mux.HandleFunc("GET "+BasePath+"/runs/{id}/logs/{chunk}", s.scoped(store.ScopeRunsRead, s.runLogChunk))
	mux.HandleFunc("GET "+BasePath+"/runs/{id}/attempts", s.scoped(store.ScopeRunsRead, s.runAttempts))
	mux.HandleFunc("GET "+BasePath+"/runs/{id}/inputs", s.scoped(store.ScopeRunsRead, s.runInputs))
	mux.HandleFunc("GET "+BasePath+"/runs/{id}/inputs/{file}", s.scoped(store.ScopeRunsRead, s.runInput))
	mux.HandleFunc("POST "+BasePath+"/runs/{id}/cancel", s.scoped(store.ScopeRunsWrite, s.cancelRun))
	mux.HandleFunc("GET "+BasePath+"/runs/{id}/tree", s.scoped(store.ScopeRunsRead, s.runTree))
	mux.HandleFunc("POST "+BasePath+"/runs/{id}/cancel-tree", s.scoped(store.ScopeRunsWrite, s.cancelTree))
	mux.HandleFunc("POST "+BasePath+"/runs/{id}/retry", s.scoped(store.ScopeRunsWrite, s.retryRun))
	mux.HandleFunc("POST "+BasePath+"/runs/{id}/messages", s.scoped(store.ScopeRunsWrite, s.postMessage))
	mux.HandleFunc("GET "+BasePath+"/runs/{id}/messages", s.scoped(store.ScopeRunsRead, s.listMessages))
	mux.HandleFunc("POST "+BasePath+"/runs/{id}/session/close", s.scoped(store.ScopeRunsWrite, s.closeSession))
	// admin, not runs:write. Every agent pod holds a per-run token carrying
	// runs:write, and the pod runs whatever a repository's prompt injection
	// tells it to: erasing the record of runs is not a thing it gets to do.
	mux.HandleFunc("DELETE "+BasePath+"/runs/{id}", s.scoped(store.ScopeAdmin, s.deleteRun))

	mux.HandleFunc("GET "+BasePath+"/stats/runs", s.scoped(store.ScopeRunsRead, s.runStats))
	mux.HandleFunc("GET "+BasePath+"/stats/model-credentials", s.scoped(store.ScopeRunsRead, s.modelCredentialStats))

	// Readable with runs:read, like the model credential: whoever submits runs
	// may know how long a failed one will be there. Changing it is admin's.
	mux.HandleFunc("GET "+BasePath+"/run-retention", s.scoped(store.ScopeRunsRead, s.getRunRetention))
	mux.HandleFunc("PUT "+BasePath+"/run-retention", s.scoped(store.ScopeAdmin, s.putRunRetention))
	mux.HandleFunc("GET "+BasePath+"/token-retention", s.scoped(store.ScopeRunsRead, s.getTokenRetention))
	mux.HandleFunc("PUT "+BasePath+"/token-retention", s.scoped(store.ScopeAdmin, s.putTokenRetention))
	mux.HandleFunc("GET "+BasePath+"/run-limits", s.scoped(store.ScopeRunsRead, s.getRunLimits))
	mux.HandleFunc("GET "+BasePath+"/stats/roles", s.scoped(store.ScopeRunsRead, s.roleStats))
	mux.HandleFunc("GET "+BasePath+"/analytics-settings", s.scoped(store.ScopeRunsRead, s.getAnalyticsSettings))
	mux.HandleFunc("PUT "+BasePath+"/analytics-settings", s.scoped(store.ScopeAdmin, s.putAnalyticsSettings))
	mux.HandleFunc("PUT "+BasePath+"/run-limits", s.scoped(store.ScopeAdmin, s.putRunLimits))
	// Admin for reading too, unlike the run limits: the list is a map of where
	// a token could point an agent, and a caller refused by it is told which
	// repository was refused, not what would have been allowed.
	mux.HandleFunc("GET "+BasePath+"/repository-policy", s.scoped(store.ScopeAdmin, s.getRepositoryPolicy))
	mux.HandleFunc("PUT "+BasePath+"/repository-policy", s.scoped(store.ScopeAdmin, s.putRepositoryPolicy))

	// runs:write, like starting a run, and refused to a run's own token in
	// app: a schedule outlives the run that would have created it.
	mux.HandleFunc("GET "+BasePath+"/schedules", s.scoped(store.ScopeRunsRead, s.listSchedules))
	mux.HandleFunc("POST "+BasePath+"/schedules", s.scoped(store.ScopeRunsWrite, s.createSchedule))
	mux.HandleFunc("GET "+BasePath+"/schedules/{id}", s.scoped(store.ScopeRunsRead, s.getSchedule))
	mux.HandleFunc("PATCH "+BasePath+"/schedules/{id}", s.scoped(store.ScopeRunsWrite, s.patchSchedule))
	mux.HandleFunc("DELETE "+BasePath+"/schedules/{id}", s.scoped(store.ScopeRunsWrite, s.deleteSchedule))
	mux.HandleFunc("POST "+BasePath+"/schedules/{id}/run", s.scoped(store.ScopeRunsWrite, s.triggerSchedule))

	// Alert receivers. Managing one is admin, not runs:write: creating or
	// rotating one mints a credential that starts runs on its own, and every
	// agent pod holds runs:write. Reading them is runs:read, and never shows
	// the credential.
	mux.HandleFunc("GET "+BasePath+"/alert-receivers", s.scoped(store.ScopeRunsRead, s.listAlertReceivers))
	mux.HandleFunc("POST "+BasePath+"/alert-receivers", s.scoped(store.ScopeAdmin, s.createAlertReceiver))
	mux.HandleFunc("GET "+BasePath+"/alert-receivers/{id}", s.scoped(store.ScopeRunsRead, s.getAlertReceiver))
	mux.HandleFunc("PATCH "+BasePath+"/alert-receivers/{id}", s.scoped(store.ScopeAdmin, s.patchAlertReceiver))
	mux.HandleFunc("DELETE "+BasePath+"/alert-receivers/{id}", s.scoped(store.ScopeAdmin, s.deleteAlertReceiver))
	mux.HandleFunc("POST "+BasePath+"/alert-receivers/{id}/rotate-token",
		s.scoped(store.ScopeAdmin, s.rotateAlertReceiverToken))
	mux.HandleFunc("GET "+BasePath+"/alert-receivers/{id}/deliveries",
		s.scoped(store.ScopeRunsRead, s.listAlertDeliveries))
	mux.HandleFunc("GET "+BasePath+"/alert-receivers/{id}/suppressions",
		s.scoped(store.ScopeRunsRead, s.listAlertSuppressions))
	mux.HandleFunc("DELETE "+BasePath+"/alert-receivers/{id}/suppressions",
		s.scoped(store.ScopeAdmin, s.clearAlertSuppressions))
	mux.HandleFunc("DELETE "+BasePath+"/alert-receivers/{id}/suppressions/{fingerprint}",
		s.scoped(store.ScopeAdmin, s.clearAlertSuppressions))
	// Alertmanager's delivery: outside the scopes, authenticated by the
	// receiver's own credential in app.
	mux.HandleFunc("POST "+BasePath+"/alert-receivers/{id}/alerts", s.receiveAlerts)

	// Tracker triggers: admin to manage and runs:read to read, for the reasons
	// alert receivers are.
	mux.HandleFunc("GET "+BasePath+"/tracker-triggers", s.scoped(store.ScopeRunsRead, s.listTrackerTriggers))
	mux.HandleFunc("POST "+BasePath+"/tracker-triggers", s.scoped(store.ScopeAdmin, s.createTrackerTrigger))
	mux.HandleFunc("GET "+BasePath+"/tracker-triggers/{id}", s.scoped(store.ScopeRunsRead, s.getTrackerTrigger))
	mux.HandleFunc("PATCH "+BasePath+"/tracker-triggers/{id}", s.scoped(store.ScopeAdmin, s.patchTrackerTrigger))
	mux.HandleFunc("DELETE "+BasePath+"/tracker-triggers/{id}", s.scoped(store.ScopeAdmin, s.deleteTrackerTrigger))
	mux.HandleFunc("POST "+BasePath+"/tracker-triggers/{id}/rotate-token",
		s.scoped(store.ScopeAdmin, s.rotateTrackerTriggerToken))
	mux.HandleFunc("GET "+BasePath+"/tracker-triggers/{id}/deliveries",
		s.scoped(store.ScopeRunsRead, s.listTrackerDeliveries))
	// The deliveries: outside the scopes, authenticated by the trigger's own
	// credential in app. The prefix is what an installation publishes to the
	// internet for a cloud tracker, so nothing but deliveries is ever served
	// under it.
	mux.HandleFunc("POST "+HooksPath+"/{kind}/{id}", s.receiveTracker)

	// Locks are set by agents through MCP. Reading them is runs:read; the
	// force-release is admin, because every agent pod holds runs:write and
	// one prompt injection must not clear every lock in the installation.
	mux.HandleFunc("GET "+BasePath+"/locks", s.scoped(store.ScopeRunsRead, s.listLocks))
	mux.HandleFunc("DELETE "+BasePath+"/locks/{id}", s.scoped(store.ScopeAdmin, s.deleteLock))
	mux.HandleFunc("GET "+BasePath+"/deferred-runs", s.scoped(store.ScopeRunsRead, s.listDeferred))
	mux.HandleFunc("GET "+BasePath+"/deferred-runs/{id}", s.scoped(store.ScopeRunsRead, s.getDeferred))
	mux.HandleFunc("POST "+BasePath+"/deferred-runs/{id}/cancel", s.scoped(store.ScopeRunsWrite, s.cancelDeferred))

	// Reading a role is runs:read, as before the role scopes, or roles:read;
	// changing one is admin and nothing less.
	roleReaders := []string{store.ScopeRunsRead, store.ScopeRolesRead}
	mux.HandleFunc("GET "+BasePath+"/roles", s.scopedAny(roleReaders, s.listRoles))
	mux.HandleFunc("PUT "+BasePath+"/roles/{name}", s.scoped(store.ScopeAdmin, s.putRole))
	mux.HandleFunc("GET "+BasePath+"/roles/{name}", s.scopedAny(roleReaders, s.getRole))
	mux.HandleFunc("DELETE "+BasePath+"/roles/{name}", s.scoped(store.ScopeAdmin, s.deleteRole))
	// Admin, like the role write it serves: it spends the installation's git
	// token on a repository the caller names.
	mux.HandleFunc("POST "+BasePath+"/plugin-marketplaces/inspect",
		s.scoped(store.ScopeAdmin, s.inspectMarketplace))

	mux.HandleFunc("GET "+BasePath+"/clusters", s.scoped(store.ScopeRunsRead, s.listClusters))
	mux.HandleFunc("POST "+BasePath+"/clusters/bootstrap-tokens", s.scoped(store.ScopeAdmin, s.createBootstrapToken))
	mux.HandleFunc("GET "+BasePath+"/clusters/bootstrap-tokens", s.scoped(store.ScopeAdmin, s.listBootstrapTokens))
	mux.HandleFunc("POST "+BasePath+"/clusters/{id}/revoke", s.scoped(store.ScopeAdmin, s.revokeCluster))
	mux.HandleFunc("PATCH "+BasePath+"/clusters/{id}", s.scoped(store.ScopeAdmin, s.patchCluster))
	mux.HandleFunc("DELETE "+BasePath+"/clusters/{id}", s.scoped(store.ScopeAdmin, s.deleteCluster))

	mux.HandleFunc("GET "+BasePath+"/secrets", s.scoped(store.ScopeAdmin, s.listSecrets))
	mux.HandleFunc("PUT "+BasePath+"/secrets/{name}", s.scoped(store.ScopeAdmin, s.putSecret))
	// Readable with runs:read: whoever submits runs is owed the reason they
	// will all fail, and the answer carries no value.
	mux.HandleFunc("GET "+BasePath+"/model-credential", s.scoped(store.ScopeRunsRead, s.getModelCredential))
	mux.HandleFunc("PUT "+BasePath+"/model-credential", s.scoped(store.ScopeAdmin, s.putModelCredential))
	// The named keys. The list is readable with runs:read for the same reason,
	// and because whoever picks a role is owed which key it runs with.
	mux.HandleFunc("GET "+BasePath+"/model-credentials", s.scoped(store.ScopeRunsRead, s.listModelCredentials))
	mux.HandleFunc("GET "+BasePath+"/model-credentials/{name}/limits", s.scoped(store.ScopeRunsRead, s.modelLimitHistory))
	mux.HandleFunc("PUT "+BasePath+"/model-credentials/{name}", s.scoped(store.ScopeAdmin, s.putNamedModelCredential))
	mux.HandleFunc("DELETE "+BasePath+"/model-credentials/{name}", s.scoped(store.ScopeAdmin, s.deleteModelCredential))
	mux.HandleFunc("PUT "+BasePath+"/model-credential-defaults/{agent}", s.scoped(store.ScopeAdmin, s.putModelCredentialDefault))
	mux.HandleFunc("DELETE "+BasePath+"/model-credential-defaults/{agent}", s.scoped(store.ScopeAdmin, s.deleteModelCredentialDefault))
	mux.HandleFunc("GET "+BasePath+"/git-credential", s.scoped(store.ScopeRunsRead, s.getGitCredential))
	mux.HandleFunc("PUT "+BasePath+"/git-credential", s.scoped(store.ScopeAdmin, s.putGitCredential))
	mux.HandleFunc("GET "+BasePath+"/git-credential/github-app", s.scoped(store.ScopeAdmin, s.getGitHubApp))
	mux.HandleFunc("PUT "+BasePath+"/git-credential/github-app", s.scoped(store.ScopeAdmin, s.putGitHubApp))
	mux.HandleFunc("DELETE "+BasePath+"/git-credential/github-app", s.scoped(store.ScopeAdmin, s.deleteGitHubApp))

	mux.HandleFunc("GET "+BasePath+"/integrations/mattermost", s.scoped(store.ScopeAdmin, s.getMattermost))
	mux.HandleFunc("PUT "+BasePath+"/integrations/mattermost", s.scoped(store.ScopeAdmin, s.putMattermost))
	mux.HandleFunc("GET "+BasePath+"/integrations/slack", s.scoped(store.ScopeAdmin, s.getSlack))
	mux.HandleFunc("PUT "+BasePath+"/integrations/slack", s.scoped(store.ScopeAdmin, s.putSlack))
	mux.HandleFunc("GET "+BasePath+"/integrations/telegram", s.scoped(store.ScopeAdmin, s.getTelegram))
	mux.HandleFunc("PUT "+BasePath+"/integrations/telegram", s.scoped(store.ScopeAdmin, s.putTelegram))
	for _, m := range s.mounts {
		mux.Handle(m.pattern, m.handler)
	}

	mux.HandleFunc("POST "+BasePath+"/tokens", s.scoped(store.ScopeAdmin, s.createToken))
	mux.HandleFunc("GET "+BasePath+"/tokens", s.scoped(store.ScopeAdmin, s.listTokens))
	mux.HandleFunc("PATCH "+BasePath+"/tokens/{id}", s.scoped(store.ScopeAdmin, s.patchToken))
	// The caller's own token: what the UI reads to know which of its pages
	// and choices apply. Any scope may ask about itself.
	mux.HandleFunc("GET "+BasePath+"/token", s.authenticated(s.currentToken))
	mux.HandleFunc("DELETE "+BasePath+"/tokens/{id}", s.scoped(store.ScopeAdmin, s.revokeToken))
	mux.HandleFunc("POST "+BasePath+"/tokens/{id}/remove", s.scoped(store.ScopeAdmin, s.removeToken))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
		mux.ServeHTTP(w, r)
	})
}

// caller is an authenticated client.
type caller struct {
	token store.Token
	// Parent is set when the credential is a per-run token: an agent calling
	// from inside a pod. It is what makes a child run attributable.
	Parent *store.Run
}

// Name is who a run created by this caller is recorded as having been created
// by. A per-run token names its run, so a chain of agent-started runs is
// readable from the audit log alone.
func (c caller) Name() string {
	if c.Parent != nil {
		return "run:" + string(c.Parent.ID)
	}
	if c.token.Subject != "" {
		return c.token.Subject
	}
	return "token:" + c.token.Name
}

// Access is what the caller's role limit reaches: its token's, or for a
// per-run token its run's.
func (c caller) Access() app.Access { return app.AccessOf(c.token, c.Parent) }

// Via is how the run arrived, which is the value the depth and parent
// accounting hang off.
func (c caller) Via() string {
	if c.Parent != nil {
		return "agent"
	}
	return "api"
}

// authenticated authenticates and hands over, whatever the token's scopes.
func (s *Server) authenticated(next func(http.ResponseWriter, *http.Request, caller)) http.HandlerFunc {
	return s.scoped("", next)
}

// scoped authenticates and checks a scope before handing over. An empty scope
// checks none.
func (s *Server) scoped(scope string, next func(http.ResponseWriter, *http.Request, caller)) http.HandlerFunc {
	if scope == "" {
		return s.scopedAny(nil, next)
	}
	return s.scopedAny([]string{scope}, next)
}

// scopedAny is scoped for a route any of several scopes opens: reading roles,
// which roles:read opens beside runs:read and admin.
func (s *Server) scopedAny(scopes []string, next func(http.ResponseWriter, *http.Request, caller)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		presented, ok := bearer(r)
		if !ok {
			s.fail(w, http.StatusUnauthorized, "unauthenticated", "a bearer token is required", "")
			return
		}
		token, err := s.app.Store().AuthenticateToken(r.Context(), presented)
		if err != nil {
			if errors.Is(err, store.ErrTokenInvalid) {
				// Unknown, revoked and expired are one answer: telling a
				// caller which of them it was is telling an attacker which
				// guess was closer.
				s.fail(w, http.StatusUnauthorized, "unauthenticated", "the token is not usable", "")
				return
			}
			s.internal(w, r, err)
			return
		}
		if len(scopes) > 0 && !slices.ContainsFunc(scopes, token.Allows) {
			s.fail(w, http.StatusForbidden, "forbidden", "this token does not carry "+strings.Join(scopes, " or "), "")
			return
		}

		c := caller{token: token}
		if token.Kind == store.TokenKindRunMCP {
			parent, err := s.app.ResolveParent(r.Context(), token)
			if err != nil {
				s.internal(w, r, err)
				return
			}
			c.Parent = &parent
		}
		next(w, r, c)
	}
}

// errorBody is the public error shape. snake_case, like the rest of this API,
// and with the field name in it: a caller that is told which field was refused
// fixes the request, and one that is told "invalid request" opens a ticket.
type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Field   string `json:"field,omitempty"`
}

func (s *Server) fail(w http.ResponseWriter, status int, code, message, field string) {
	s.write(w, status, errorBody{Error: errorDetail{Code: code, Message: message, Field: field}})
}

// failFor maps the errors the layers below produce onto the public API's
// answers, in one place rather than per handler.
func (s *Server) failFor(w http.ResponseWriter, r *http.Request, err error) {
	var (
		invalid  *run.InvalidRequestError
		tooLarge *run.PromptTooLargeError
		inUse    *store.ClusterInUseError
		keyInUse *store.ModelCredentialInUseError
		// notAllowed is a role the caller's limit does not reach.
		notAllowed *app.RoleNotPermittedError
		// notStartable is a role the calling run may not start others under.
		notStartable *app.NotStartableError
	)
	if s.failForSession(w, err) {
		return
	}
	switch {
	case errors.As(err, &invalid):
		s.fail(w, http.StatusUnprocessableEntity, "invalid_request", invalid.Detail, invalid.Field)
	case errors.As(err, &tooLarge):
		s.fail(w, http.StatusRequestEntityTooLarge, "too_large", tooLarge.Error(), "prompt")
	case errors.Is(err, store.ErrScheduleNameTaken):
		s.fail(w, http.StatusConflict, "name_taken", "a schedule with this name exists", "name")
	case errors.Is(err, app.ErrScheduleFromAgent):
		s.fail(w, http.StatusForbidden, "forbidden",
			"schedules are managed by operators; a run's own token cannot create, change or start one", "")
	case errors.Is(err, store.ErrAlertReceiverNameTaken):
		s.fail(w, http.StatusConflict, "name_taken", "an alert receiver with this name exists", "name")
	case errors.Is(err, app.ErrAlertReceiverFromAgent):
		s.fail(w, http.StatusForbidden, "forbidden",
			"alert receivers are managed by operators; a run's own token cannot create or change one", "")
	case errors.Is(err, store.ErrTrackerTriggerNameTaken):
		s.fail(w, http.StatusConflict, "name_taken", "a tracker trigger with this name exists", "name")
	case errors.Is(err, app.ErrTrackerTriggerFromAgent):
		s.fail(w, http.StatusForbidden, "forbidden",
			"tracker triggers are managed by operators; a run's own token cannot create or change one", "")
	case errors.Is(err, app.ErrConfigurationFromAgent):
		s.fail(w, http.StatusForbidden, "forbidden",
			"a run's own token cannot read the platform's configuration; GET /roles lists the roles it can start a run under", "")
	case errors.Is(err, app.ErrLockFromAgent):
		s.fail(w, http.StatusForbidden, "forbidden",
			"a run's own token cannot remove another run's lock", "")
	case errors.As(err, &notAllowed):
		s.fail(w, http.StatusForbidden, "forbidden", notAllowed.Error(), "role")
	case errors.As(err, &notStartable):
		s.fail(w, http.StatusForbidden, "forbidden", notStartable.Error(), "role")
	case errors.Is(err, app.ErrDeferredNotYours):
		s.fail(w, http.StatusForbidden, "forbidden",
			"a run's own token cancels only the deferred runs that run created", "")
	case errors.Is(err, app.ErrRetryFromAgent):
		s.fail(w, http.StatusForbidden, "forbidden",
			"a retry is an operator's decision; a run's own token cannot retry a run", "")
	case errors.Is(err, app.ErrRunNotYours):
		s.fail(w, http.StatusForbidden, "forbidden",
			"a run's own token cancels only that run and the runs it started", "")
	case errors.Is(err, app.ErrTreeNotYours):
		s.fail(w, http.StatusForbidden, "forbidden",
			"a run's own token reaches only its own tree: the run and what it started", "")
	case errors.Is(err, store.ErrDeferredSettled):
		s.fail(w, http.StatusConflict, "deferred_settled",
			"this deferred run is no longer waiting", "")
	case errors.Is(err, store.ErrRoleSourceTaken):
		s.fail(w, http.StatusConflict, "role_source_taken",
			"another cluster is the role source; turn it off there first", "role_source")
	case errors.Is(err, store.ErrRoleSourceRevoked):
		s.fail(w, http.StatusConflict, "cluster_revoked",
			"a revoked cluster cannot be the role source", "role_source")
	case errors.Is(err, store.ErrRoleSourceKind):
		s.fail(w, http.StatusUnprocessableEntity, "invalid_request",
			"a Docker host has no AgentRole manifests; only a Kubernetes cluster can be the role source", "role_source")
	case errors.Is(err, store.ErrNotFound):
		s.fail(w, http.StatusNotFound, "not_found", "no such object", "")
	case errors.Is(err, store.ErrNoKEK):
		// A deployment gap, not a server fault: a 500 would hide the one
		// sentence that says what to configure.
		s.fail(w, http.StatusConflict, "no_kek",
			"no key encryption key is configured, so a secret value cannot be stored", "value")
	case errors.Is(err, store.ErrRunTerminal):
		s.fail(w, http.StatusConflict, "run_terminal", "this run has already ended", "")
	case errors.Is(err, store.ErrRunLive):
		s.fail(w, http.StatusConflict, "run_live",
			"this run has not ended; cancel it before deleting it", "")
	case errors.Is(err, store.ErrTokenLive):
		s.fail(w, http.StatusConflict, "token_live",
			"this token still works; revoke it before removing it", "")
	case errors.Is(err, store.ErrClusterLive):
		s.fail(w, http.StatusConflict, "cluster_live",
			"this cluster has not been revoked; revoke it before deleting it", "")
	case errors.As(err, &keyInUse):
		s.write(w, http.StatusConflict, modelCredentialInUseBody{
			Error: errorDetail{Code: "credential_in_use", Message: keyInUse.Error()},
			Roles: keyInUse.Roles, DefaultFor: agentNames(keyInUse.DefaultFor), Runs: keyInUse.Runs,
		})
	case errors.As(err, &inUse):
		s.fail(w, http.StatusConflict, "cluster_in_use", clusterInUseDetail(inUse.Runs), "")
	case errors.Is(err, store.ErrBootstrapTokenPinned):
		s.fail(w, http.StatusConflict, "bootstrap_token",
			"the bootstrap token's row is what keeps it revoked, and is never removed", "")
	case errors.Is(err, store.ErrIdempotencyConflict):
		// The same key with a different body. Answering with the first run
		// would hand back the result of work nobody ordered.
		s.fail(w, http.StatusUnprocessableEntity, "idempotency_conflict",
			"this Idempotency-Key was used with a different request body", "Idempotency-Key")
	case errors.Is(err, app.ErrChatIntegrationManaged):
		s.fail(w, http.StatusConflict, "managed_by_environment",
			"this integration is configured by the deployment's environment (HALIPHRON_MATTERMOST_*, HALIPHRON_SLACK_* or HALIPHRON_TELEGRAM_*); "+
				"change it there, or unset it to manage it here", "")
	case errors.Is(err, app.ErrSubmissionInFlight):
		w.Header().Set("Retry-After", "1")
		s.fail(w, http.StatusConflict, "in_flight",
			"a request with this Idempotency-Key is still being processed", "Idempotency-Key")
	default:
		s.internal(w, r, err)
	}
}

// clusterInUseDetail says what keeps a cluster, and what would release it.
func clusterInUseDetail(runs int) string {
	what := "runs still record this cluster as where they ran"
	switch {
	case runs == 1:
		what = "1 run still records this cluster as where it ran"
	case runs > 1:
		what = strconv.Itoa(runs) + " runs still record this cluster as where they ran"
	}
	return what + "; delete them first, or let run retention remove them"
}

func (s *Server) internal(w http.ResponseWriter, r *http.Request, err error) {
	s.log.Error("request failed", "path", r.URL.Path, "method", r.Method, "error", err)
	s.fail(w, http.StatusInternalServerError, "internal", "the request could not be completed", "")
}

func (s *Server) write(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (s *Server) decode(w http.ResponseWriter, r *http.Request, into any) ([]byte, bool) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			s.fail(w, http.StatusRequestEntityTooLarge, "too_large",
				"the request body exceeds "+strconv.Itoa(maxRequestBytes)+" bytes", "")
			return nil, false
		}
		s.fail(w, http.StatusBadRequest, "invalid_request", "the request body could not be read", "")
		return nil, false
	}
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	if err := json.Unmarshal(raw, into); err != nil {
		s.fail(w, http.StatusBadRequest, "invalid_request", "the request body is not valid JSON", "")
		return nil, false
	}
	return raw, true
}

func bearer(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	if len(h) < 8 || !strings.EqualFold(h[:7], "bearer ") {
		return "", false
	}
	return strings.TrimSpace(h[7:]), true
}

func intParam(r *http.Request, name string, fallback int) int {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}
