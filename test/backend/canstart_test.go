package backend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// canStart: which roles a role's runs may start others under. The rule is there
// for an agent a prompt injection has taken over, so what is checked hardest is
// the way round it: through a role that has no list, through an ancestor whose
// row is gone, and through an empty list read as no list.

// startRoles saves roles by name and spec.
func (h *harness) startRoles(t *testing.T, specs map[string]string) {
	t.Helper()
	for name, spec := range specs {
		if err := h.putRole(t, name, spec); err != nil {
			t.Fatalf("save role %s: %v", name, err)
		}
	}
}

func (h *harness) under(role string) store.Run {
	h.t.Helper()
	return h.Submit(func(r *run.SubmitRequest) { r.Role = role })
}

// startChild is run_agent under a role, as the parent's own agent calls it.
func (h *harness) startChild(parent store.Run, role string) (store.Run, error) {
	h.t.Helper()
	submitted, err := h.App.Submit(context.Background(), run.SubmitRequest{
		Prompt: "go on", Role: role, ParentRunID: parent.ID, Depth: parent.Depth + 1,
		CreatedBy: "run:" + string(parent.ID), CreatedVia: "agent",
	}, app.SubmitOptions{})
	return submitted.Run, err
}

func (h *harness) mustStart(parent store.Run, role string) store.Run {
	h.t.Helper()
	child, err := h.startChild(parent, role)
	if err != nil {
		h.t.Fatalf("a run of %q could not start %q: %v", parent.Role, role, err)
	}
	return child
}

func (h *harness) mustNotStart(parent store.Run, role string) {
	h.t.Helper()
	child, err := h.startChild(parent, role)
	var refused *app.NotStartableError
	if !errors.As(err, &refused) {
		h.t.Errorf("a run of %q starting %q: run %q, error %v, want it refused", parent.Role, role, child.ID, err)
	}
}

func TestAnAgentStartsOnlyTheRolesItsRoleNames(t *testing.T) {
	h := newHarness(t)
	h.startRoles(t, map[string]string{
		"reviewer": `{"canStart":["helper"]}`, "helper": `{}`, "sre": `{}`,
	})
	parent := h.under("reviewer")
	agent := h.runToken(t, parent.ID)

	text, _, isError := h.toolText(t, agent, "run_agent", map[string]any{"prompt": "x", "role": "sre"})
	if !isError || !strings.Contains(text, "helper") {
		t.Errorf("run_agent under sre: error %v, %q; want a refusal that names what is allowed", isError, text)
	}
	// Worded alike for a role that does not exist: the agent does not learn which do.
	ghost, _, _ := h.toolText(t, agent, "run_agent", map[string]any{"prompt": "x", "role": "ghost"})
	if strings.ReplaceAll(ghost, "ghost", "sre") != text {
		t.Errorf("a role that does not exist is told apart:\n%s\n%s", ghost, text)
	}
	var refused errorEnvelope
	if status := h.call(t, agent, http.MethodPost, "/api/v1/runs",
		map[string]any{"prompt": "x", "role": "sre"}, &refused); status != http.StatusForbidden || refused.Error.Field != "role" {
		t.Errorf("the same over REST: status %d, field %q, want 403 on role", status, refused.Error.Field)
	}

	// Its own role is not in the list, and is what a call without one gets.
	text, _, isError = h.toolText(t, agent, "run_agent", map[string]any{"prompt": "x"})
	if !isError || !strings.Contains(text, "its own role") {
		t.Errorf("run_agent without a role: error %v, %q", isError, text)
	}

	listed, _ := h.callTool(t, agent, "list_roles", map[string]any{})
	if raw, _ := json.Marshal(listed["roles"]); strings.Count(string(raw), `"name"`) != 1 || !strings.Contains(string(raw), "helper") {
		t.Errorf("list_roles offers %s, want helper alone", raw)
	}
	if _, isError := h.callTool(t, agent, "run_agent", map[string]any{"prompt": "x", "role": "helper"}); isError {
		t.Error("the role it names was refused")
	}

	// The list bounds agents, not the people and services that start runs.
	h.under("sre")
}

func TestARoleWithoutAListPassesOnTheLimitOfTheRunThatStartedIt(t *testing.T) {
	h := newHarness(t)
	h.startRoles(t, map[string]string{
		"reviewer": `{"canStart":["coder","lead"]}`, "coder": `{}`, "sre": `{}`,
		"lead": `{"canStart":["sre"]}`,
	})
	reviewer := h.under("reviewer")

	coder := h.mustStart(reviewer, "coder")
	h.mustNotStart(coder, "sre")
	again := h.mustStart(coder, "coder")
	h.mustNotStart(again, "sre")

	// A role with a list of its own uses that one, a wider one included.
	lead := h.mustStart(reviewer, "lead")
	h.mustStart(lead, "sre")
	h.mustNotStart(lead, "coder")

	// Started by a person, the same role has no limit.
	h.mustStart(h.under("coder"), "sre")
}

// Retention deletes a run that has ended while what it started goes on.
func TestTheLimitOutlivesTheRunItCameFrom(t *testing.T) {
	h := newHarness(t)
	h.startRoles(t, map[string]string{"reviewer": `{"canStart":["coder"]}`, "coder": `{}`, "sre": `{}`})
	reviewer := h.under("reviewer")
	coder := h.mustStart(reviewer, "coder")
	h.endRun(reviewer.ID)
	if err := h.App.Delete(context.Background(), reviewer.ID, "test"); err != nil {
		t.Fatal(err)
	}
	h.mustNotStart(h.mustStart(coder, "coder"), "sre")
}

func TestAnEmptyListStartsNothingAndNoListStartsAnything(t *testing.T) {
	h := newHarness(t)
	h.startRoles(t, map[string]string{
		"none": `{"canStart":[]}`, "any": `{}`, "null": `{"canStart":null}`, "sre": `{}`,
	})
	none := h.under("none")
	if got := h.Run(none.ID).StartableRoles; got == nil || len(got) != 0 {
		t.Errorf("an empty list was read back as %#v", got)
	}
	for _, role := range []string{"sre", "none", ""} {
		h.mustNotStart(none, role)
	}
	listed, _ := h.callTool(t, h.runToken(t, none.ID), "list_roles", map[string]any{})
	if roles, _ := listed["roles"].([]any); len(roles) != 0 {
		t.Errorf("list_roles offers %v to a run that may start nothing", roles)
	}

	for _, role := range []string{"any", "null"} {
		h.mustStart(h.under(role), "sre")
	}
	h.mustStart(h.Submit(), "") // neither has a role, as before
}

// A continuation is the run itself going on, under the role it already has.
func TestARoleThatStartsNobodyMayStillDeferItsOwnWork(t *testing.T) {
	h := newHarness(t)
	h.startRoles(t, map[string]string{"reviewer": `{"canStart":[]}`, "sre": `{}`})
	parent := h.under("reviewer")
	at := time.Now().Add(time.Second)
	d, err := h.App.ScheduleAgent(context.Background(), &parent, app.DeferInput{Prompt: "go on", NotBefore: &at})
	if err != nil {
		t.Fatalf("schedule_agent: %v", err)
	}
	h.endRun(parent.ID)

	deadline := time.Now().Add(10 * time.Second)
	for h.fire() == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the continuation did not start: %+v", h.deferredRow(d.ID))
		}
		time.Sleep(100 * time.Millisecond)
	}
	next := h.Run(h.deferredRow(d.ID).RunID)
	if next.Role != "reviewer" {
		t.Errorf("it runs under %q", next.Role)
	}
	h.mustNotStart(next, "sre")
}

func TestAStartLimitAndATokensRoleLimitBothHold(t *testing.T) {
	h := newHarness(t)
	h.startRoles(t, map[string]string{"planner": `{"canStart":["coder","sre"]}`, "coder": `{}`, "sre": `{}`, "docs": `{}`})
	parent := h.Submit(func(r *run.SubmitRequest) {
		r.Role, r.AllowedRoles = "planner", []string{"coder", "docs", "planner"}
	})
	agent := h.runToken(t, parent.ID)
	for role, want := range map[string]int{
		"coder": http.StatusAccepted,
		"sre":   http.StatusForbidden, // its role may, its team may not
		"docs":  http.StatusForbidden, // its team may, its role may not
	} {
		if status := h.call(t, agent, http.MethodPost, "/api/v1/runs",
			map[string]any{"prompt": "x", "role": role}, nil); status != want {
			t.Errorf("starting %s: status %d, want %d", role, status, want)
		}
	}
}

// An edit reaches the runs admitted after it, as for allowed_roles.
func TestARunKeepsTheStartLimitItWasAdmittedWith(t *testing.T) {
	h := newHarness(t)
	h.startRoles(t, map[string]string{"reviewer": `{"canStart":["sre"]}`, "sre": `{}`})
	before := h.under("reviewer")
	h.startRoles(t, map[string]string{"reviewer": `{"canStart":[]}`})
	if got := h.Run(before.ID).StartableRoles; !slices.Equal(got, []string{"sre"}) {
		t.Errorf("the run's limit is %v after the role was edited", got)
	}
	h.mustNotStart(h.under("reviewer"), "sre")
}

func TestARolesCanStartIsCheckedWhenItIsSaved(t *testing.T) {
	h := newHarness(t)
	many, _ := json.Marshal(slices.Repeat([]string{"a"}, app.MaxCanStart+1))
	for spec, field := range map[string]string{
		`{"canStart":["ok","Not A Name"]}`:  "canStart[1]",
		`{"canStart":[""]}`:                 "canStart[0]",
		`{"canStart":[],"delegation":true}`: "canStart",
		`{"canStart":"reviewer"}`:           "spec",
		`{"canStart":` + string(many) + `}`: "canStart",
	} {
		var invalid *run.InvalidRequestError
		if err := h.putRole(t, "coder", spec); !errors.As(err, &invalid) || invalid.Field != field {
			t.Errorf("%.60s: %v, want it refused on %s", spec, err, field)
		}
	}
	// Two roles may name each other, so the first is saved before the second exists.
	h.startRoles(t, map[string]string{"coder": `{"canStart":["reviewer"],"delegation":true}`})
	h.startRoles(t, map[string]string{"reviewer": `{"canStart":["coder"]}`})

	spec, err := json.Marshal(runv1.RoleSpec{CanStart: []string{}})
	if err != nil || !strings.Contains(string(spec), `"canStart":[]`) {
		t.Errorf("the Go type writes an empty list as %s, %v", spec, err)
	}
}
