package restapi

import (
	"errors"
	"net/http"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/store"
)

// The tracker trigger endpoints: an operator configures what an event of an
// issue tracker starts, and the tracker's automation rule delivers events. What
// the fields mean and which events start a run are app's; this file translates
// them.

// trackerTriggerRequest is a trigger as a create body and, with every field
// optional, as a patch. A limit left out of a create is the default's.
type trackerTriggerRequest struct {
	// Kind is the tracker, "jira" when absent. It cannot be patched.
	Kind        *string `json:"kind,omitempty"`
	Name        *string `json:"name,omitempty"`
	Description *string `json:"description,omitempty"`
	// Enabled defaults to true.
	Enabled  *bool     `json:"enabled,omitempty"`
	SiteURL  *string   `json:"site_url,omitempty"`
	Projects *[]string `json:"projects,omitempty"`

	CooldownSeconds       *int32 `json:"cooldown_seconds,omitempty"`
	MaxRunsPerIssuePerDay *int32 `json:"max_runs_per_issue_per_day,omitempty"`
	MaxRunsPerHour        *int32 `json:"max_runs_per_hour,omitempty"`
	MaxLiveRuns           *int32 `json:"max_live_runs,omitempty"`

	// Run, when present in a patch, replaces the whole template.
	Run *runFields `json:"run,omitempty"`
}

// trackerTriggerResponse is a trigger as the API shows it. Token is set only in
// the answers of create and rotate-token.
type trackerTriggerResponse struct {
	ID          string   `json:"id"`
	Kind        string   `json:"kind"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Enabled     bool     `json:"enabled"`
	SiteURL     string   `json:"site_url"`
	Projects    []string `json:"projects"`

	CooldownSeconds       int32 `json:"cooldown_seconds"`
	MaxRunsPerIssuePerDay int32 `json:"max_runs_per_issue_per_day"`
	MaxRunsPerHour        int32 `json:"max_runs_per_hour"`
	MaxLiveRuns           int32 `json:"max_live_runs"`

	Run runFields `json:"run"`

	// WebhookPath is where the tracker delivers, relative to the origin that
	// serves the hooks.
	WebhookPath string `json:"webhook_path"`

	LastReceivedAt *time.Time `json:"last_received_at,omitempty"`
	LastOutcome    string     `json:"last_outcome,omitempty"`
	LastRunID      string     `json:"last_run_id,omitempty"`
	LastError      string     `json:"last_error,omitempty"`

	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedBy string    `json:"updated_by"`
	UpdatedAt time.Time `json:"updated_at"`

	Token string `json:"token,omitempty"`
}

type trackerDeliveryResponse struct {
	ID         string    `json:"id"`
	ReceivedAt time.Time `json:"received_at"`
	IssueKey   string    `json:"issue_key"`
	// EventAt is the tracker's own time of the event.
	EventAt *time.Time `json:"event_at,omitempty"`
	Outcome string     `json:"outcome"`
	RunID   string     `json:"run_id,omitempty"`
	Reason  string     `json:"reason,omitempty"`
}

func trackerTriggerView(t app.TrackerTrigger, credential string) trackerTriggerResponse {
	return trackerTriggerResponse{
		ID:                    string(t.ID),
		Kind:                  t.Kind,
		Name:                  t.Name,
		Description:           t.Description,
		Enabled:               t.Enabled,
		SiteURL:               t.SiteURL,
		Projects:              t.Projects,
		CooldownSeconds:       t.CooldownSeconds,
		MaxRunsPerIssuePerDay: t.MaxRunsPerIssuePerDay,
		MaxRunsPerHour:        t.MaxRunsPerHour,
		MaxLiveRuns:           t.MaxLiveRuns,
		Run:                   runFieldsOf(t.Template),
		WebhookPath:           HooksPath + "/" + t.Kind + "/" + string(t.ID),
		LastReceivedAt:        t.LastReceivedAt,
		LastOutcome:           t.LastOutcome,
		LastRunID:             string(t.LastRunID),
		LastError:             t.LastError,
		CreatedBy:             t.CreatedBy,
		CreatedAt:             t.CreatedAt,
		UpdatedBy:             t.UpdatedBy,
		UpdatedAt:             t.UpdatedAt,
		Token:                 credential,
	}
}

func (s *Server) listTrackerTriggers(w http.ResponseWriter, r *http.Request, c caller) {
	triggers, err := s.app.TrackerTriggers(r.Context(), c.Access())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	items := make([]trackerTriggerResponse, 0, len(triggers))
	for _, t := range triggers {
		items = append(items, trackerTriggerView(t, ""))
	}
	s.write(w, http.StatusOK, map[string]any{"tracker_triggers": items})
}

func (s *Server) getTrackerTrigger(w http.ResponseWriter, r *http.Request, c caller) {
	t, err := s.app.TrackerTrigger(r.Context(), runv1.ULID(r.PathValue("id")), c.Access())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, trackerTriggerView(t, ""))
}

func (s *Server) createTrackerTrigger(w http.ResponseWriter, r *http.Request, c caller) {
	var req trackerTriggerRequest
	if _, ok := s.decode(w, r, &req); !ok {
		return
	}
	in := app.TrackerTriggerInput{
		Kind:        valueOr(req.Kind, ""),
		Name:        valueOr(req.Name, ""),
		Description: valueOr(req.Description, ""),
		Enabled:     valueOr(req.Enabled, true),
		SiteURL:     valueOr(req.SiteURL, ""),
		Projects:    valueOr(req.Projects, nil),
		Limits: store.TrackerLimits{
			CooldownSeconds:       valueOr(req.CooldownSeconds, app.DefaultTrackerLimits.CooldownSeconds),
			MaxRunsPerIssuePerDay: valueOr(req.MaxRunsPerIssuePerDay, app.DefaultTrackerLimits.MaxRunsPerIssuePerDay),
			MaxRunsPerHour:        valueOr(req.MaxRunsPerHour, app.DefaultTrackerLimits.MaxRunsPerHour),
			MaxLiveRuns:           valueOr(req.MaxLiveRuns, app.DefaultTrackerLimits.MaxLiveRuns),
		},
	}
	var err error
	if in.Run, err = valueOr(req.Run, runFields{}).templateRequest(); err != nil {
		s.failFor(w, r, err)
		return
	}
	t, credential, err := s.app.CreateTrackerTrigger(r.Context(), in, c.Name(), c.Via())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.write(w, http.StatusCreated, trackerTriggerView(t, credential))
}

func valueOr[T any](value *T, fallback T) T {
	if value == nil {
		return fallback
	}
	return *value
}

func (s *Server) patchTrackerTrigger(w http.ResponseWriter, r *http.Request, c caller) {
	var req trackerTriggerRequest
	if _, ok := s.decode(w, r, &req); !ok {
		return
	}
	if req.Kind != nil {
		s.fail(w, http.StatusUnprocessableEntity, "invalid_request",
			"a trigger's tracker is fixed when it is created", "kind")
		return
	}
	patch := app.TrackerTriggerPatch{
		Name:                  req.Name,
		Description:           req.Description,
		Enabled:               req.Enabled,
		SiteURL:               req.SiteURL,
		Projects:              req.Projects,
		CooldownSeconds:       req.CooldownSeconds,
		MaxRunsPerIssuePerDay: req.MaxRunsPerIssuePerDay,
		MaxRunsPerHour:        req.MaxRunsPerHour,
		MaxLiveRuns:           req.MaxLiveRuns,
	}
	if req.Run != nil {
		template, err := req.Run.templateRequest()
		if err != nil {
			s.failFor(w, r, err)
			return
		}
		patch.Run = &template
	}
	t, err := s.app.UpdateTrackerTrigger(r.Context(), runv1.ULID(r.PathValue("id")), patch, c.Name(), c.Via())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, trackerTriggerView(t, ""))
}

func (s *Server) deleteTrackerTrigger(w http.ResponseWriter, r *http.Request, c caller) {
	if err := s.app.DeleteTrackerTrigger(r.Context(), runv1.ULID(r.PathValue("id")), c.Name(), c.Via()); err != nil {
		s.failFor(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) rotateTrackerTriggerToken(w http.ResponseWriter, r *http.Request, c caller) {
	t, credential, err := s.app.RotateTrackerTriggerToken(r.Context(), runv1.ULID(r.PathValue("id")), c.Name(), c.Via())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.write(w, http.StatusOK, trackerTriggerView(t, credential))
}

func (s *Server) listTrackerDeliveries(w http.ResponseWriter, r *http.Request, c caller) {
	deliveries, err := s.app.TrackerDeliveries(r.Context(), runv1.ULID(r.PathValue("id")),
		runv1.ULID(r.URL.Query().Get("before")), intParam(r, "limit", 50), c.Access())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	items := make([]trackerDeliveryResponse, 0, len(deliveries))
	for _, d := range deliveries {
		item := trackerDeliveryResponse{
			ID: string(d.ID), ReceivedAt: d.ReceivedAt, IssueKey: d.IssueKey,
			Outcome: d.Outcome, RunID: string(d.RunID), Reason: d.Reason,
		}
		if d.EventMS != nil {
			at := time.UnixMilli(*d.EventMS).UTC()
			item.EventAt = &at
		}
		items = append(items, item)
	}
	s.write(w, http.StatusOK, map[string]any{"deliveries": items})
}

// receiveTracker is the URL of a tracker's "send web request" action.
//
// It answers once the run is admitted and never waits for it to end. The status
// is chosen for the person who reads the rule's log, and for what Jira Cloud
// does with it: it repeats a 429 and a 503, three times within about eight
// seconds, and nothing else. So the store failing is a 503, and a delivery
// refused for good is a 422.
func (s *Server) receiveTracker(w http.ResponseWriter, r *http.Request) {
	credential, _ := bearer(r)

	outcome, err := s.app.ReceiveTracker(r.Context(), r.PathValue("kind"), runv1.ULID(r.PathValue("id")), credential, r.Body)
	var payload *app.TrackerPayloadError
	switch {
	case errors.Is(err, app.ErrTrackerCredentialInvalid):
		// The same answer for an unknown trigger. The format is spelled out
		// because leaving out the word Bearer is the easiest mistake to make in
		// the rule's form.
		s.fail(w, http.StatusUnauthorized, "unauthenticated",
			"the tracker trigger credential is not valid; the Authorization header is the word Bearer, a space and the token", "")
		return
	case errors.Is(err, store.ErrTrackerTriggerDisabled), errors.Is(err, store.ErrNotFound):
		s.fail(w, http.StatusNotFound, "not_found", "this tracker trigger is disabled or gone", "")
		return
	case errors.As(err, &payload) && payload.TooLarge:
		s.fail(w, http.StatusRequestEntityTooLarge, "too_large", payload.Detail, "")
		return
	case errors.As(err, &payload):
		s.fail(w, http.StatusBadRequest, "invalid_request", payload.Detail, "")
		return
	case err != nil:
		s.log.Error("a tracker event could not be handled", "path", r.URL.Path, "error", err)
		s.fail(w, http.StatusServiceUnavailable, "unavailable", "the event could not be handled; retry", "")
		return
	}

	switch outcome.Outcome {
	case store.TrackerLimited:
		s.fail(w, http.StatusTooManyRequests, "limited", outcome.Reason, "")
	case store.TrackerRefused:
		s.fail(w, http.StatusUnprocessableEntity, "refused", outcome.Reason, "")
	default:
		answer := map[string]any{"outcome": outcome.Outcome, "issue_key": outcome.IssueKey}
		if outcome.RunID != "" {
			answer["run_id"] = string(outcome.RunID)
		}
		if outcome.Reason != "" {
			answer["reason"] = outcome.Reason
		}
		s.write(w, http.StatusOK, answer)
	}
}
