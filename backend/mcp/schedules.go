package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/restapi"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// The schedule tools: list_schedules, put_schedule, delete_schedule and
// run_schedule.
//
// They are the REST schedule endpoints under other names, by the same scopes,
// so that an operator's own agent can set up "every night, check the
// dependencies of X" without the UI. Every rule is app's (CreateSchedule,
// UpdateSchedule, DeleteSchedule, TriggerSchedule): a schedule saved here and
// one saved from the UI are admitted alike, and a fire goes through InsertRun
// whichever door the schedule came in by.
//
// A schedule is addressed by its name, which is unique, rather than by its
// identifier: the name is what a person asked for and what the agent will be
// told about.
//
// They are never offered to a per-run token. A schedule outlives the run that
// would have created it and spends on its own for as long as nobody notices —
// exactly what a prompt injection in a repository would ask an agent for. app
// refuses an agent's token as well (ErrScheduleFromAgent); this is the first
// of the two doors.

const scheduleTemplateHint = `run is the template every fire submits: the fields of run_agent except ` +
	`async, wait_seconds and idempotency_key — prompt (required), agent, model, role, repo, base_branch, ` +
	`target_branch, create_pr, repos, timeout_seconds, max_cost_usd, max_turns, priority. It is checked by ` +
	`the rules a run is admitted by when the schedule is saved, so a role that does not exist is refused now.`

// scheduleToolDefinitions are offered to an operator's token, never to a run's.
func scheduleToolDefinitions(c Caller) []tool {
	if c.Parent != nil {
		return nil
	}
	var tools []tool
	if c.Token.Allows(store.ScopeRunsRead) {
		tools = append(tools, tool{
			Name:  "list_schedules",
			Title: "List schedules",
			Description: "Every schedule this token reaches, by name: its cron expression and timezone, whether it " +
				"is enabled, its next fire, what its last fire did, and its whole run template. Read a schedule " +
				"here before put_schedule: put_schedule replaces it whole.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		})
	}
	if c.Token.Allows(store.ScopeRunsWrite) {
		name := map[string]any{"type": "string", "description": "The schedule's name, as list_schedules gives it."}
		tools = append(tools,
			tool{
				Name:  "put_schedule",
				Title: "Create or replace a schedule",
				Description: "Create a schedule — a run admitted on a cron expression — or replace the one with " +
					"this name whole: nothing is merged, so a field left out takes its default. To edit, read " +
					"it with list_schedules and send it back changed. The next fire is kept when the cron, the " +
					"timezone and enabled are unchanged. Missed slots are never replayed. " + scheduleTemplateHint,
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"name": map[string]any{"type": "string", "maxLength": 253,
							"pattern":     "^[a-z0-9]([-a-z0-9_.]*[a-z0-9])?$",
							"description": "Lower-case letters, digits, '-', '_' and '.'. Unique."},
						"description": map[string]any{"type": "string", "maxLength": app.MaxScheduleDescriptionBytes},
						"cron": map[string]any{"type": "string",
							"description": "Five fields (minute hour day-of-month month day-of-week), or @hourly, " +
								"@daily, @weekly, @monthly, @yearly. Example: \"0 3 * * 1-5\" is 03:00 on weekdays."},
						"timezone": map[string]any{"type": "string",
							"description": "An IANA name such as Europe/Berlin; the cron is read in it, across " +
								"daylight saving. Default UTC."},
						"enabled": map[string]any{"type": "boolean", "description": "Default true."},
						"concurrency_policy": map[string]any{"type": "string",
							"enum": []string{app.ConcurrencyAllow, app.ConcurrencyForbid, app.ConcurrencyReplace},
							"description": "What a fire does while an earlier run of the schedule is live: Forbid " +
								"(the default) skips it, Replace cancels the earlier run, Allow runs both."},
						"starting_deadline_seconds": map[string]any{"type": "integer", "minimum": 1,
							"description": "A fire later than this after its slot — after an outage — is dropped. " +
								"Default none."},
						"run": map[string]any{"type": "object", "description": "The run template."},
					},
					"required": []string{"name", "cron", "run"},
				},
			},
			tool{
				Name:  "delete_schedule",
				Title: "Delete a schedule",
				Description: "Delete a schedule. Runs it already started are kept and keep running. To pause a " +
					"schedule instead, put_schedule it with enabled false.",
				InputSchema: map[string]any{
					"type":       "object",
					"properties": map[string]any{"name": name},
					"required":   []string{"name"},
				},
			},
			tool{
				Name:  "run_schedule",
				Title: "Run a schedule now",
				Description: "Start a schedule's run now, once, as a run of your own: it ignores the concurrency " +
					"policy, works on a disabled schedule, and leaves the next fire where it was. Returns the " +
					"run; follow it with get_run_result.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"name": name,
						"idempotency_key": map[string]any{"type": "string",
							"description": "Send the same key when you retry after a timeout, and get the first " +
								"run back instead of a second one."},
					},
					"required": []string{"name"},
				},
			},
		)
	}
	return tools
}

type scheduleNameArgs struct {
	Name string `json:"name"`
}

type putScheduleArgs struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`

	Cron     string `json:"cron"`
	Timezone string `json:"timezone,omitempty"`
	Enabled  *bool  `json:"enabled,omitempty"`

	ConcurrencyPolicy       string `json:"concurrency_policy,omitempty"`
	StartingDeadlineSeconds *int32 `json:"starting_deadline_seconds,omitempty"`

	Run json.RawMessage `json:"run"`
}

type runScheduleArgs struct {
	Name           string `json:"name"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

func (s *Server) listSchedules(r *http.Request, c Caller) (any, *rpcError) {
	if refused := operatorOnlyFor(c, store.ScopeRunsRead, "schedule management"); refused != nil {
		return *refused, nil
	}
	schedules, err := s.app.Schedules(r.Context(), c.Access())
	if err != nil {
		return s.scheduleError("", err), nil
	}
	views := make([]any, 0, len(schedules))
	lines := make([]string, 0, len(schedules))
	for _, sch := range schedules {
		views = append(views, restapi.ScheduleView(sch))
		lines = append(lines, scheduleLine(sch))
	}
	text := "(none)"
	if len(lines) > 0 {
		text = strings.Join(lines, "\n")
	}
	return ok(text, map[string]any{"schedules": views}), nil
}

func (s *Server) putSchedule(r *http.Request, c Caller, raw json.RawMessage) (any, *rpcError) {
	if refused := operatorOnlyFor(c, store.ScopeRunsWrite, "schedule management"); refused != nil {
		return *refused, nil
	}
	var args putScheduleArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: "arguments could not be read"}
	}
	name := strings.TrimSpace(args.Name)
	if name == "" {
		return failed("name: a schedule needs a name"), nil
	}

	template := bytes.TrimSpace(args.Run)
	if len(template) > 0 && template[0] == '"' {
		// A model sometimes passes an object argument as its JSON text, as
		// put_role's spec allows for the same reason.
		var text string
		if err := json.Unmarshal(template, &text); err == nil {
			template = bytes.TrimSpace([]byte(text))
		}
	}
	if len(template) == 0 || template[0] != '{' {
		return failed("run: the template is an object with the fields of a run: prompt, role, repo, ..."), nil
	}
	req, err := restapi.RunTemplate(json.RawMessage(template))
	if err != nil {
		var invalid *run.InvalidRequestError
		if errorsAs(err, &invalid) && !strings.HasPrefix(invalid.Field, "run") {
			return failed("run." + invalid.Field + ": " + invalid.Detail), nil
		}
		return s.scheduleError(name, err), nil
	}

	// Replaced whole, as put_role replaces a role: an argument left out is its
	// default, not the value the schedule had.
	enabled := true
	if args.Enabled != nil {
		enabled = *args.Enabled
	}
	deadline := args.StartingDeadlineSeconds
	if deadline != nil && *deadline <= 0 {
		return failed("starting_deadline_seconds: a starting deadline is a positive number of seconds"), nil
	}

	existing, found, err := s.scheduleByName(r, c, name)
	if err != nil {
		return s.scheduleError(name, err), nil
	}

	var saved app.Schedule
	if !found {
		saved, err = s.app.CreateSchedule(r.Context(), app.ScheduleInput{
			Name:                    name,
			Description:             args.Description,
			Cron:                    args.Cron,
			Timezone:                args.Timezone,
			Enabled:                 enabled,
			ConcurrencyPolicy:       args.ConcurrencyPolicy,
			StartingDeadlineSeconds: deadline,
			Run:                     req,
		}, c.Name(), c.Via(), c.Access())
	} else {
		// UpdateSchedule reads a zero deadline as "clear it", which is what
		// an argument left out means here.
		if deadline == nil {
			zero := int32(0)
			deadline = &zero
		}
		saved, err = s.app.UpdateSchedule(r.Context(), existing.ID, app.SchedulePatch{
			Name:                    &name,
			Description:             &args.Description,
			Cron:                    &args.Cron,
			Timezone:                &args.Timezone,
			Enabled:                 &enabled,
			ConcurrencyPolicy:       &args.ConcurrencyPolicy,
			StartingDeadlineSeconds: deadline,
			Run:                     &req,
		}, c.Name(), c.Via(), c.Access())
	}
	if err != nil {
		return s.scheduleError(name, err), nil
	}

	verb := "created"
	if found {
		verb = "replaced"
	}
	return ok("schedule "+verb+"\n\n"+scheduleLine(saved), restapi.ScheduleView(saved)), nil
}

func (s *Server) deleteSchedule(r *http.Request, c Caller, raw json.RawMessage) (any, *rpcError) {
	if refused := operatorOnlyFor(c, store.ScopeRunsWrite, "schedule management"); refused != nil {
		return *refused, nil
	}
	var args scheduleNameArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: "arguments could not be read"}
	}
	sch, found, err := s.scheduleByName(r, c, args.Name)
	if err != nil {
		return s.scheduleError(args.Name, err), nil
	}
	if !found {
		return s.scheduleError(args.Name, store.ErrNotFound), nil
	}
	if err := s.app.DeleteSchedule(r.Context(), sch.ID, c.Name(), c.Via(), c.Access()); err != nil {
		return s.scheduleError(args.Name, err), nil
	}
	return ok("schedule "+sch.Name+" deleted; the runs it started are kept",
		map[string]any{"name": sch.Name, "id": string(sch.ID), "deleted": true}), nil
}

func (s *Server) runSchedule(r *http.Request, c Caller, raw json.RawMessage) (any, *rpcError) {
	if refused := operatorOnlyFor(c, store.ScopeRunsWrite, "schedule management"); refused != nil {
		return *refused, nil
	}
	var args runScheduleArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: "arguments could not be read"}
	}
	sch, found, err := s.scheduleByName(r, c, args.Name)
	if err != nil {
		return s.scheduleError(args.Name, err), nil
	}
	if !found {
		return s.scheduleError(args.Name, store.ErrNotFound), nil
	}

	opts := app.SubmitOptions{Scope: "mcp.run_schedule"}
	if args.IdempotencyKey != "" {
		opts.Key = args.IdempotencyKey
		opts.Body = raw
	}
	submitted, err := s.app.TriggerSchedule(r.Context(), sch.ID, c.Name(), c.Via(), opts, c.Access())
	if err != nil {
		return s.scheduleError(args.Name, err), nil
	}

	view := restapi.RunView(submitted.Run)
	s.recordSubmission(r, opts, submitted, view)
	return ok(fmt.Sprintf("schedule %s started run %s, which is %s",
		sch.Name, submitted.Run.ID, submitted.Run.ReportedStatus()), view), nil
}

// scheduleByName finds the schedule with this name among those the caller
// reaches. One the caller's role limit does not reach is not found, as over
// REST.
func (s *Server) scheduleByName(r *http.Request, c Caller, name string) (app.Schedule, bool, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return app.Schedule{}, false, &run.InvalidRequestError{Field: "name", Detail: "a schedule needs a name"}
	}
	schedules, err := s.app.Schedules(r.Context(), c.Access())
	if err != nil {
		return app.Schedule{}, false, err
	}
	for _, sch := range schedules {
		if sch.Name == name {
			return sch, true, nil
		}
	}
	return app.Schedule{}, false, nil
}

// scheduleLine is one schedule rendered for a model: what it runs, when, and
// how its last fire went.
func scheduleLine(sch app.Schedule) string {
	state := "enabled"
	if !sch.Enabled {
		state = "disabled"
	}
	line := fmt.Sprintf("%s  %q %s  %s  %s", sch.Name, sch.Cron, sch.Timezone, state, sch.ConcurrencyPolicy)
	if sch.Template.Role != "" {
		line += "  role " + sch.Template.Role
	}
	if sch.NextRunAt != nil {
		line += "  next " + sch.NextRunAt.UTC().Format(time.RFC3339)
	}
	if sch.LastOutcome != "" {
		line += "  last " + sch.LastOutcome
		if sch.LastRunID != "" {
			line += " (run " + string(sch.LastRunID) + ")"
		}
		if sch.LastError != "" {
			line += ": " + sch.LastError
		}
	}
	if sch.Description != "" {
		line += "\n  " + sch.Description
	}
	return line
}

func (s *Server) scheduleError(name string, err error) toolResult {
	var invalid *run.InvalidRequestError
	if errorsAs(err, &invalid) {
		return failed(invalid.Field + ": " + invalid.Detail)
	}
	var tooLarge *run.PromptTooLargeError
	if errorsAs(err, &tooLarge) {
		return failed("run.prompt: " + tooLarge.Error())
	}
	var notAllowed *app.RoleNotPermittedError
	if errorsAs(err, &notAllowed) {
		return failed("run.role: " + notAllowed.Error())
	}
	switch {
	case errorsIs(err, store.ErrNotFound):
		return failed(fmt.Sprintf("no schedule named %q", name))
	case errorsIs(err, store.ErrScheduleNameTaken):
		return failed(fmt.Sprintf("name: a schedule named %q already exists", name))
	case errorsIs(err, app.ErrScheduleFromAgent):
		return failed("schedule management is not offered to an agent's token")
	case errorsIs(err, store.ErrIdempotencyConflict):
		return failed("idempotency_key: this key was used with a different request")
	case errorsIs(err, app.ErrSubmissionInFlight):
		return failed("a request with this idempotency key is still being admitted; retry it")
	}
	s.log.Error("MCP schedule tool failed", "schedule", name, "error", err)
	return failed("the request could not be completed")
}
