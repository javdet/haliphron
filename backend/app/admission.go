package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// Admission: the one path into the system.
//
// REST, MCP and the chat bot all arrive here, and that is the point — three
// callers with three shapes of request and one set of rules about what a run is
// allowed to be.
//
// It used to begin by writing the prompt into object storage and then insert a
// row pointing at it: two stores, two failure modes, and an object store on the
// critical path of *starting* a run rather than finishing one. The prompt is
// now a column, written in the same INSERT as everything else, and the whole
// step is gone. What remains:
//
//  1. the request is validated, and a prompt over the ceiling is a 413 naming
//     the limit — refused here, where the caller can summarise and try again,
//     rather than later as a Secret the controller cannot create on a run that
//     was already accepted;
//  2. the spec is rendered once and carries the prompt's digest, so "the run
//     executed what was admitted" is provable after the fact;
//  3. placement happens at admission when a cluster is eligible, and is left
//     to the placement loop when none is — a request that fails because a
//     controller is mid-rollout is a request that should have waited.

// SubmitOptions carries the idempotency claim, which belongs to the transport
// rather than to the run.
type SubmitOptions struct {
	// Key is the caller's Idempotency-Key. A repeat with the same key returns
	// the first run rather than creating a second one: Slack and n8n retry on
	// a timeout, and a timeout is exactly when a run has already started.
	Key string
	// Body is what the digest is taken over. The same key with a different
	// body is a client defect and must not be answered with the first run.
	Body []byte
	// Scope separates the key spaces of the callers, so an MCP client and a
	// REST client cannot collide on "1".
	Scope string
}

// Submitted is the outcome of admission.
type Submitted struct {
	Run store.Run
	// Replayed means this was a repeat under a known idempotency key and no
	// new run was created.
	Replayed bool
	// Response is what the first request answered, when Replayed is set.
	Response json.RawMessage
}

// Submit admits a run.
func (s *Service) Submit(ctx context.Context, req run.SubmitRequest, opts SubmitOptions) (Submitted, error) {
	return s.admit(ctx, req, opts, submitLinks{})
}

// admit is Submit with the links a run is admitted on behalf of: the
// idempotency claim around the admission that every caller with a key shares.
func (s *Service) admit(ctx context.Context, req run.SubmitRequest, opts SubmitOptions, links submitLinks) (Submitted, error) {
	scope := opts.Scope
	if scope == "" {
		scope = "runs.create"
	}

	if opts.Key != "" {
		replay, err := s.store.ClaimIdempotencyKey(ctx, scope, opts.Key, opts.Body, s.limits.IdempotencyTTL)
		if err != nil {
			return Submitted{}, err
		}
		if replay != nil {
			if replay.RunID == "" {
				// The first request claimed the key and has not finished. A
				// second answer would be a second run; the caller retries.
				return Submitted{}, ErrSubmissionInFlight
			}
			r, err := s.store.RunByID(ctx, replay.RunID)
			if err != nil {
				return Submitted{}, err
			}
			return Submitted{Run: r, Replayed: true, Response: replay.Response}, nil
		}
	}

	submitted, err := s.submit(ctx, req, links)
	if err != nil {
		// The claim is released so the caller's retry is a retry rather than a
		// permanent replay of a failure.
		if opts.Key != "" {
			if releaseErr := s.store.ReleaseIdempotencyKey(ctx, scope, opts.Key); releaseErr != nil {
				s.log.Error("could not release an idempotency claim",
					"scope", scope, "error", releaseErr)
			}
		}
		return Submitted{}, err
	}
	return submitted, nil
}

// ErrSubmissionInFlight is a repeat that arrived while the first request is
// still being admitted.
var ErrSubmissionInFlight = errors.New("app: a request with this idempotency key is in flight")

// submitLinks are what a run answers to, each written in the run's own insert
// so that a run never commits without them.
type submitLinks struct {
	// chat is the claimed chat message the run answers.
	chat *store.ChatTriggerKey
	// schedule is the schedule the run was admitted from; fire, when set,
	// makes the admission that schedule's fenced fire rather than a "run now".
	schedule runv1.ULID
	fire     *store.ScheduleFire
	// deferred is the deferred run this admission is the fire of.
	deferred runv1.ULID
	// readable are the runs that deferred run waited for, which its run may
	// read. Not a field of the request: no caller names them.
	readable []runv1.ULID
	// alertReceiver is the alert receiver whose notification the run
	// answers, and alert the alerts it claims for the receiver's window.
	alertReceiver runv1.ULID
	alert         *store.AlertFire
	// chatAlert is the reply the alert's run owes in the receiver's chat
	// channel.
	chatAlert *store.ChatAlertReply
	// trackerTrigger is the tracker trigger whose rule asked for the run, and
	// tracker the issue it is for.
	trackerTrigger runv1.ULID
	tracker        *store.TrackerFire
}

// prepared is a request that passed admission's rules: its id, its spec, and
// the model key it will run with.
type prepared struct {
	id   runv1.ULID
	spec runv1.RenderedRunSpec
	// modelCredential is empty when neither the role nor the agent's default
	// gives one.
	modelCredential string
	// startable is the role's canStart, nil when it does not say.
	startable []string
}

// prepare applies admission's rules to a request and renders its spec,
// writing nothing. It is the half of admission a schedule is checked against
// when it is saved, so that a schedule which saves is one whose fires admit.
func (s *Service) prepare(ctx context.Context, req run.SubmitRequest) (prepared, error) {
	if err := checkRole(req.AllowedRoles, req.Role); err != nil {
		return prepared{}, err
	}
	if !sessionTransport(req.CreatedVia) {
		// A session is for a person who reads the answer and replies, over
		// REST, the UI or MCP. Anything else that starts a run — an agent, a
		// schedule, an alert, a chat bot — has nobody on the other end who
		// may write to it, and its pod would hold a slot through an idle
		// window for nothing. Such a run is one-shot whatever its role says.
		req.Session = &run.SessionRequest{Off: true}
	}
	var role *run.Role
	if req.Role != "" {
		stored, err := s.store.RoleByName(ctx, req.Role)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return prepared{}, &run.InvalidRequestError{
					Field: "role", Detail: fmt.Sprintf("no role named %q", req.Role)}
			}
			return prepared{}, err
		}
		if role, err = parseRole(stored); err != nil {
			return prepared{}, err
		}
	}

	id, err := run.NewULID(s.now())
	if err != nil {
		return prepared{}, err
	}

	// Read only for a request that names extra repositories: every other
	// admission is unaffected by the limit, and should not take a store read
	// it does not need, nor fail on one.
	def := s.defaults
	if len(req.ExtraRepos) > 0 {
		if def, err = s.admissionDefaults(ctx); err != nil {
			return prepared{}, err
		}
	}
	spec, err := run.Render(id, req, role, def)
	if err != nil {
		return prepared{}, err
	}
	// After rendering, so that what is checked is what will be cloned: every
	// repository of the spec, whichever caller and whichever shape of request
	// named it.
	if err := s.checkRepoPolicy(ctx, spec); err != nil {
		var refused *run.InvalidRequestError
		if errors.As(err, &refused) {
			// Worth a line of its own: either a typo, or a token being used
			// to point an agent somewhere it was never meant to go.
			s.log.Warn("a run was refused: it names a repository off the list of allowed repositories",
				"by", req.CreatedBy, "via", req.CreatedVia, "field", refused.Field)
		}
		return prepared{}, err
	}

	// After rendering, because the agent is the rendered one: the request's,
	// the role's or the installation's.
	credential, err := s.chooseModelCredential(ctx, role, spec.Agent)
	if err != nil {
		return prepared{}, err
	}
	p := prepared{id: id, spec: spec, modelCredential: credential}
	if role != nil {
		p.startable = role.CanStart
	}
	return p, nil
}

// submit admits one run, with whatever it answers to linked in its own insert.
func (s *Service) submit(ctx context.Context, req run.SubmitRequest, links submitLinks) (Submitted, error) {
	chat := links.chat
	// Not for a deferred row's fire. That run is its parent going on, under the
	// role the parent already has, and a role that starts nobody may still wait.
	// First, so that an agent is not told whether a role it may not start exists.
	if req.ParentRunID != "" && links.deferred == "" {
		if err := s.checkStartable(ctx, req); err != nil {
			return Submitted{}, err
		}
	}
	if req.ParentRunID != "" && chat == nil {
		// A child of a run started from chat answers the same person, and is
		// told where they are the way its parent was. Done here rather than
		// left to the parent's prompt so that it holds whatever the parent
		// chose to write — and before the digest, which is over what runs.
		origin, err := s.store.ChatTriggerForRun(ctx, req.ParentRunID)
		switch {
		case err == nil:
			req.Prompt = RenderChatHeader(chatOriginOfTrigger(origin)) + req.Prompt
		case !errors.Is(err, store.ErrNotFound):
			return Submitted{}, err
		}
	}

	p, err := s.prepare(ctx, req)
	if err != nil {
		return Submitted{}, err
	}
	id, spec := p.id, p.spec

	// The digest is over the bytes as admitted, and it is the only thing about
	// the prompt that travels in the spec. The pod checks the value it is given
	// against it and refuses to run on a mismatch, which is the one property
	// the old presigned GET bought and the one worth keeping.
	digest := sha256.Sum256([]byte(req.Prompt))
	spec.PromptSHA256 = hex.EncodeToString(digest[:])

	encoded, err := json.Marshal(spec)
	if err != nil {
		return Submitted{}, fmt.Errorf("encode spec for %s: %w", id, err)
	}

	cluster, err := s.store.SelectCluster(ctx, id, spec.Agent, runv1.EnvironmentNames(spec.Runtime.Environments))
	if err != nil {
		return Submitted{}, err
	}

	// The files go into the store before the row, because the row's
	// transaction must not be held open across an upload; the manifest goes in
	// with the row, so a run never commits without it. What a refused insert
	// leaves behind is deleted here, and what a crash leaves behind the
	// sweeper finds through the ledger storeInputs opened.
	inputs, err := s.storeInputs(ctx, id, req.Inputs)
	if err != nil {
		return Submitted{}, err
	}

	maxOpen := 0
	if spec.Session != nil {
		maxOpen = s.defaults.Session.WithDefaults().MaxOpen
	}
	if err := s.store.InsertRun(ctx, store.NewRun{
		MaxOpenSessions: maxOpen,
		ID:              id,
		ParentRunID:     req.ParentRunID,
		Depth:           req.Depth,
		CreatedBy:       req.CreatedBy,
		CreatedVia:      req.CreatedVia,
		Priority:        req.Priority,
		Spec:            encoded,
		Prompt:          req.Prompt,
		PromptSHA256:    digest[:],
		Agent:           spec.Agent,
		Model:           spec.Model,
		Role:            req.Role,
		RepoURL:         spec.Repo.URL,
		RepoProvider:    spec.Repo.Provider,
		BaseBranch:      spec.Repo.BaseBranch,
		TimeoutSeconds:  spec.Runtime.TimeoutSeconds,
		MaxCostUSD:      req.MaxCostUSD,
		ModelCredential: p.modelCredential,
		AllowedRoles:    req.AllowedRoles,
		StartableRoles:  p.startable,
		ClusterID:       cluster,
		MaxChildren:     s.defaults.ChildLimit(),
		ChatTrigger:     chat,
		ScheduleID:      links.schedule,
		ScheduleFire:    links.fire,
		DeferredID:      links.deferred,
		ReadableRuns:    links.readable,

		AlertReceiverID: links.alertReceiver,
		AlertFire:       links.alert,
		ChatAlertReply:  links.chatAlert,

		TrackerTriggerID: links.trackerTrigger,
		TrackerFire:      links.tracker,

		Inputs: inputs,
	}); err != nil {
		if len(inputs) > 0 {
			s.discardInputs(ctx, id, inputs)
		}
		if errors.Is(err, store.ErrTreeCancelled) {
			s.log.Info("a run was refused because its parent was cancelled with its tree", "parent", req.ParentRunID)
			return Submitted{}, treeCancelled()
		}
		if errors.Is(err, store.ErrTooManyChildren) {
			// Worth a line of its own: a run that hits this is either a
			// workflow that wants a bigger ceiling or an agent that has been
			// talked into a fan-out bomb by the repository it was pointed at,
			// and the two are told apart by how often it happens.
			s.log.Warn("a run was refused because its parent has started its full complement of children",
				"parent", req.ParentRunID, "limit", s.defaults.ChildLimit())
			return Submitted{}, run.TooManyChildren(req.ParentRunID, s.defaults.ChildLimit())
		}
		var limit *store.SessionLimitError
		if errors.As(err, &limit) {
			s.log.Warn("a run with a session was refused: the installation's open sessions are at their limit",
				"limit", limit.Limit, "role", req.Role)
		}
		return Submitted{}, err
	}

	if err := s.store.Audit(ctx, store.AuditEntry{
		Actor: req.CreatedBy, ActorKind: actorKindFor(req.CreatedVia),
		Action: store.AuditRunSubmitted, SubjectKind: "run", SubjectID: string(id),
		RunID: id, ClusterID: cluster,
		Payload: map[string]any{
			"agent": spec.Agent, "model": spec.Model, "role": req.Role,
			"repo": spec.Repo.URL, "extra_repos": len(spec.ExtraRepos), "via": req.CreatedVia, "parent": string(req.ParentRunID),
			"schedule": string(links.schedule), "deferred": string(links.deferred),
			"alert_receiver": string(links.alertReceiver), "tracker_trigger": string(links.trackerTrigger),
			"inputs":           len(inputs),
			"model_credential": p.modelCredential,
		},
	}); err != nil {
		return Submitted{}, err
	}

	// A cluster that is sitting in a long poll gets the work now rather than
	// when its poll expires. Without this the first run of a quiet
	// installation waits out a full waitSeconds for no reason.
	s.work.broadcast()

	stored, err := s.store.RunByID(ctx, id)
	if err != nil {
		return Submitted{}, err
	}
	return Submitted{Run: stored}, nil
}

// CompleteSubmission records what the caller answered, so a retry under the
// same key is given the same thing. It is separate from Submit because only
// the transport knows what it rendered.
func (s *Service) CompleteSubmission(ctx context.Context, opts SubmitOptions, id runv1.ULID,
	status int, response json.RawMessage) error {

	scope := opts.Scope
	if scope == "" {
		scope = "runs.create"
	}
	return s.store.CompleteIdempotencyKey(ctx, scope, opts.Key, id, status, response)
}

// actorKindFor maps how a run arrived to who is recorded as having started it.
// The distinction that matters is 'agent': a run started from inside another
// run is the one case where the actor is not a person or a service.
func actorKindFor(via string) string {
	switch via {
	case "agent":
		return "agent"
	case "ui", "slack", "mattermost", "telegram":
		return "user"
	case "schedule", "alertmanager", "jira":
		// The fire is the scheduler's own, the alert receiver's or the
		// tracker trigger's; the
		// person who created either is in its audit record, not here.
		return "system"
	default:
		return "token"
	}
}

// sessionTransport reports whether a run started this way may keep a session.
func sessionTransport(via string) bool {
	return via == "api" || via == "mcp" || via == "ui"
}
