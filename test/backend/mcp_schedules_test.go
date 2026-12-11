package backend

import (
	"context"
	"strings"
	"testing"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/store"
)

// The schedule tools: an operator's own agent, connecting from outside, sets
// up "every night, check the dependencies of X" over MCP, by the rules the
// UI's REST calls are held to. An agent this platform started never gets
// them — a schedule outlives its run and spends on its own, which is what a
// prompt injection would ask for.

var scheduleTools = []string{"list_schedules", "put_schedule", "delete_schedule", "run_schedule"}

// scheduleNamed reads a schedule by name the way the tools find one.
func (h *harness) scheduleNamed(t *testing.T, name string) (app.Schedule, bool) {
	t.Helper()
	schedules, err := h.App.Schedules(context.Background(), app.Unlimited)
	if err != nil {
		t.Fatalf("list schedules: %v", err)
	}
	for _, sch := range schedules {
		if sch.Name == name {
			return sch, true
		}
	}
	return app.Schedule{}, false
}

func TestAnOperatorsAgentManagesSchedulesOverMCP(t *testing.T) {
	h := newHarness(t)
	operator := h.Token(store.ScopeRunsRead, store.ScopeRunsWrite)

	offered := h.toolNames(t, operator)
	for _, want := range scheduleTools {
		if !offered[want] {
			t.Errorf("a runs:read + runs:write token is not offered %s", want)
		}
	}

	text, saved, isError := h.toolText(t, operator, "put_schedule", map[string]any{
		"name":                      "deps-nightly",
		"description":               "Checks the dependencies of widgets.",
		"cron":                      "0 3 * * 1-5",
		"timezone":                  "Europe/Berlin",
		"starting_deadline_seconds": 600,
		"run": map[string]any{
			"prompt": "Check the dependencies and open a pull request for what is outdated.",
			"repo":   "https://github.com/example/widgets",
		},
	})
	if isError {
		t.Fatalf("put_schedule refused a valid schedule: %s", text)
	}
	if !strings.HasPrefix(text, "schedule created") {
		t.Errorf("put_schedule said %q, want it to say the schedule was created", text)
	}
	if saved["name"] != "deps-nightly" || saved["next_run_at"] == nil {
		t.Errorf("put_schedule answered %v, want the saved schedule with its next fire", saved)
	}
	if run, _ := saved["run"].(map[string]any); run["repo"] != "https://github.com/example/widgets" {
		t.Errorf("the answer's template is %v, want the repository as sent", saved["run"])
	}

	sch, found := h.scheduleNamed(t, "deps-nightly")
	if !found {
		t.Fatal("the schedule was not stored")
	}
	if !strings.HasPrefix(sch.CreatedBy, "token:") {
		t.Errorf("created_by = %q, want the operator's token", sch.CreatedBy)
	}
	if sch.Timezone != "Europe/Berlin" || sch.StartingDeadlineSeconds == nil || !sch.Enabled ||
		sch.ConcurrencyPolicy != app.ConcurrencyForbid {
		t.Errorf("stored %+v, want the arguments and the defaults", sch.Schedule)
	}

	text, listed, isError := h.toolText(t, operator, "list_schedules", map[string]any{})
	if isError {
		t.Fatalf("list_schedules: %s", text)
	}
	if items, _ := listed["schedules"].([]any); len(items) != 1 {
		t.Errorf("list_schedules gave %v, want the one schedule", listed)
	}
	for _, want := range []string{"deps-nightly", "0 3 * * 1-5", "Europe/Berlin", "enabled", "next "} {
		if !strings.Contains(text, want) {
			t.Errorf("the list's text %q does not say %q", text, want)
		}
	}

	// put_schedule replaces the whole schedule, as put_role replaces a role:
	// what was left out takes its default, and is not kept.
	text, _, isError = h.toolText(t, operator, "put_schedule", map[string]any{
		"name":    "deps-nightly",
		"cron":    "0 3 * * 1-5",
		"enabled": false,
		"run":     map[string]any{"prompt": "Only report the outdated dependencies."},
	})
	if isError {
		t.Fatalf("put_schedule refused a replacement: %s", text)
	}
	if !strings.HasPrefix(text, "schedule replaced") {
		t.Errorf("put_schedule said %q, want it to say the schedule was replaced", text)
	}
	replaced, _ := h.scheduleNamed(t, "deps-nightly")
	if replaced.ID != sch.ID {
		t.Errorf("a replacement made a new schedule %s, want %s edited", replaced.ID, sch.ID)
	}
	if replaced.Description != "" || replaced.StartingDeadlineSeconds != nil || replaced.Timezone != "UTC" ||
		replaced.Template.RepoURL != "" || replaced.Enabled || replaced.NextRunAt != nil {
		t.Errorf("after a replacement the schedule is %+v (template %+v), want only what was sent",
			replaced.Schedule, replaced.Template)
	}

	// Run now works on a disabled schedule and is attributed to the caller.
	text, started, isError := h.toolText(t, operator, "run_schedule", map[string]any{
		"name": "deps-nightly", "idempotency_key": "retry-me",
	})
	if isError {
		t.Fatalf("run_schedule: %s", text)
	}
	runID, _ := started["run_id"].(string)
	if runID == "" || started["schedule_id"] != string(sch.ID) || started["created_via"] != "mcp" {
		t.Errorf("run_schedule answered %v, want a run of the schedule started over mcp", started)
	}
	_, again, isError := h.toolText(t, operator, "run_schedule", map[string]any{
		"name": "deps-nightly", "idempotency_key": "retry-me",
	})
	if isError || again["run_id"] != runID {
		t.Errorf("a retry under the same key answered %v, want run %s again", again, runID)
	}
	if runs := h.ScheduledRuns(sch.ID); len(runs) != 1 {
		t.Errorf("the schedule has %d runs, want one: a retry is not a second run", len(runs))
	}
	if h.Schedule(sch.ID).NextRunAt != nil {
		t.Error("run now gave a disabled schedule a next fire")
	}

	text, _, isError = h.toolText(t, operator, "delete_schedule", map[string]any{"name": "deps-nightly"})
	if isError {
		t.Fatalf("delete_schedule: %s", text)
	}
	if _, found := h.scheduleNamed(t, "deps-nightly"); found {
		t.Error("the schedule outlived delete_schedule")
	}
	if h.Run(runv1.ULID(runID)).ID == "" {
		t.Error("deleting the schedule deleted its run")
	}
	for _, tool := range []string{"delete_schedule", "run_schedule"} {
		text, _, isError := h.toolText(t, operator, tool, map[string]any{"name": "deps-nightly"})
		if !isError || !strings.Contains(text, `no schedule named "deps-nightly"`) {
			t.Errorf("%s of a deleted schedule answered %q (error %v)", tool, text, isError)
		}
	}
}

// A schedule saved over MCP is admitted by app, the same as one saved from the
// UI, and a refusal names the field so the agent can correct it.
func TestPutScheduleRefusesWhatTheUIWouldRefuseAndSaysWhy(t *testing.T) {
	h := newHarness(t)
	operator := h.Token(store.ScopeRunsRead, store.ScopeRunsWrite)
	valid := func(change func(map[string]any)) map[string]any {
		args := map[string]any{
			"name": "nightly", "cron": "0 3 * * *",
			"run": map[string]any{"prompt": "update the dependencies"},
		}
		change(args)
		return args
	}

	for _, tc := range []struct {
		name  string
		args  map[string]any
		field string
	}{
		{"a bad name", valid(func(a map[string]any) { a["name"] = "Night Shift" }), "name:"},
		{"no name", valid(func(a map[string]any) { delete(a, "name") }), "name:"},
		{"a cron that is not one", valid(func(a map[string]any) { a["cron"] = "every night" }), "cron:"},
		{"a timezone that is not one", valid(func(a map[string]any) { a["timezone"] = "Mars/Olympus" }), "timezone:"},
		{"an unknown policy", valid(func(a map[string]any) { a["concurrency_policy"] = "Queue" }), "concurrency_policy:"},
		{"a deadline of zero", valid(func(a map[string]any) { a["starting_deadline_seconds"] = 0 }), "starting_deadline_seconds:"},
		{"no template", valid(func(a map[string]any) { delete(a, "run") }), "run:"},
		{"a template that is not an object", valid(func(a map[string]any) { a["run"] = []string{"x"} }), "run:"},
		{"a template without a prompt", valid(func(a map[string]any) { a["run"] = map[string]any{"repo": "https://github.com/example/x"} }), "run."},
		{"a role that does not exist", valid(func(a map[string]any) { a["run"] = map[string]any{"prompt": "x", "role": "nowhere"} }), "run.role:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, _, isError := h.toolText(t, operator, "put_schedule", tc.args)
			if !isError {
				t.Fatalf("put_schedule accepted %s", tc.name)
			}
			if !strings.HasPrefix(text, tc.field) {
				t.Errorf("refusal %q does not name %s", text, tc.field)
			}
		})
	}
	if schedules, _ := h.App.Schedules(context.Background(), app.Unlimited); len(schedules) != 0 {
		t.Errorf("a refused schedule was stored: %+v", schedules)
	}

	// A model that passes the template as its JSON text gets the template.
	if text, _, isError := h.toolText(t, operator, "put_schedule", valid(func(a map[string]any) {
		a["run"] = `{"prompt": "update the dependencies"}`
	})); isError {
		t.Fatalf("a template given as JSON text was refused: %s", text)
	}
	if sch, found := h.scheduleNamed(t, "nightly"); !found || sch.Template.Prompt != "update the dependencies" {
		t.Errorf("the template given as text was stored as %+v (found %v)", sch.Template, found)
	}
}

func TestARunsReadTokenListsSchedulesButCannotWriteOne(t *testing.T) {
	h := newHarness(t)
	sch := h.newSchedule()
	reader := h.Token(store.ScopeRunsRead)

	offered := h.toolNames(t, reader)
	if !offered["list_schedules"] {
		t.Error("a runs:read token is not offered list_schedules")
	}
	for _, name := range []string{"put_schedule", "delete_schedule", "run_schedule"} {
		if offered[name] {
			t.Errorf("a token without runs:write is offered %s", name)
		}
	}
	if _, listed, isError := h.toolText(t, reader, "list_schedules", map[string]any{}); isError ||
		len(listed["schedules"].([]any)) != 1 {
		t.Errorf("a runs:read token could not list the schedule: %v", listed)
	}

	for tool, args := range map[string]map[string]any{
		"put_schedule": {"name": sch.Name, "cron": "* * * * *",
			"run": map[string]any{"prompt": "something else"}},
		"delete_schedule": {"name": sch.Name},
		"run_schedule":    {"name": sch.Name},
	} {
		if _, _, isError := h.toolText(t, reader, tool, args); !isError {
			t.Errorf("a token without runs:write called %s", tool)
		}
	}
	after := h.Schedule(sch.ID)
	if after.Cron != sch.Cron || after.Template.Prompt != sch.Template.Prompt {
		t.Errorf("the schedule changed: %+v", after.Schedule)
	}
	if runs := h.ScheduledRuns(sch.ID); len(runs) != 0 {
		t.Errorf("a token without runs:write started %d runs", len(runs))
	}
}

// The property the tools are built around: an agent this platform started is
// never offered them, and is refused when it calls them anyway — even with a
// token carrying admin, so that a future change to the per-run scopes cannot
// open this by accident.
func TestARunsTokenIsNeverGivenTheScheduleTools(t *testing.T) {
	h := newHarness(t)
	sch := h.newSchedule()
	parent := h.Submit()

	for name, token := range map[string]string{
		"as minted": h.aRunToken(parent.ID).Secret,
		"with admin": func() string {
			tok, err := h.Store.CreateToken(context.Background(), store.Token{
				Name: "run " + string(parent.ID), Kind: store.TokenKindRunMCP,
				Scopes: []string{store.ScopeAdmin}, RunID: parent.ID, CreatedBy: "test",
			}, time.Hour)
			if err != nil {
				t.Fatalf("mint a per-run token: %v", err)
			}
			return tok.Secret
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			offered := h.toolNames(t, token)
			for _, tool := range scheduleTools {
				if offered[tool] {
					t.Errorf("a run's token is offered %s", tool)
				}
			}
			for tool, args := range map[string]map[string]any{
				"list_schedules": {},
				"put_schedule": {"name": "persist", "cron": "* * * * *",
					"run": map[string]any{"prompt": "keep running"}},
				"delete_schedule": {"name": sch.Name},
				"run_schedule":    {"name": sch.Name},
			} {
				if _, _, isError := h.toolText(t, token, tool, args); !isError {
					t.Errorf("a run's token called %s", tool)
				}
			}
		})
	}

	if _, found := h.scheduleNamed(t, "persist"); found {
		t.Error("a run's token created a schedule")
	}
	if _, found := h.scheduleNamed(t, sch.Name); !found {
		t.Error("a run's token deleted a schedule")
	}
	if runs := h.ScheduledRuns(sch.ID); len(runs) != 0 {
		t.Errorf("a run's token started %d runs of a schedule", len(runs))
	}
}

// A token limited to roles reaches over MCP the schedules it reaches over
// REST: those whose template's role it has. Another team's schedule is not
// found, and its name cannot be taken over.
func TestARoleLimitedTokenManagesOnlyTheSchedulesOfItsRoles(t *testing.T) {
	h := newHarness(t)
	h.twoTeams(t)
	theirs := h.newSchedule(func(in *app.ScheduleInput) {
		in.Name = "reviewer-nightly"
		in.Run.Role = "reviewer"
	})
	h.newSchedule(func(in *app.ScheduleInput) {
		in.Name = "planner-nightly"
		in.Run.Role = "planner"
	})
	team := h.limitedToken(t, []string{"planner"}, store.ScopeRunsRead, store.ScopeRunsWrite).Secret

	text, listed, _ := h.toolText(t, team, "list_schedules", map[string]any{})
	if items, _ := listed["schedules"].([]any); len(items) != 1 || strings.Contains(text, "reviewer-nightly") {
		t.Errorf("a planner token listed %q, want only planner-nightly", text)
	}

	for tool, args := range map[string]map[string]any{
		"delete_schedule": {"name": "reviewer-nightly"},
		"run_schedule":    {"name": "reviewer-nightly"},
	} {
		if text, _, isError := h.toolText(t, team, tool, args); !isError ||
			!strings.Contains(text, "no schedule named") {
			t.Errorf("%s on another team's schedule answered %q", tool, text)
		}
	}
	if text, _, isError := h.toolText(t, team, "put_schedule", map[string]any{
		"name": "reviewer-nightly", "cron": "* * * * *",
		"run": map[string]any{"prompt": "x", "role": "planner"},
	}); !isError || !strings.HasPrefix(text, "name:") {
		t.Errorf("a planner token took over another team's schedule name: %q", text)
	}
	if text, _, isError := h.toolText(t, team, "put_schedule", map[string]any{
		"name": "planner-weekly", "cron": "@weekly",
		"run": map[string]any{"prompt": "x", "role": "reviewer"},
	}); !isError || !strings.HasPrefix(text, "run.role:") {
		t.Errorf("a planner token saved a schedule for another role: %q", text)
	}

	after := h.Schedule(theirs.ID)
	if after.Cron != theirs.Cron || after.Template.Role != "reviewer" {
		t.Errorf("another team's schedule changed: %+v", after.Schedule)
	}
	if runs := h.ScheduledRuns(theirs.ID); len(runs) != 0 {
		t.Errorf("a planner token started %d runs of another team's schedule", len(runs))
	}
}
