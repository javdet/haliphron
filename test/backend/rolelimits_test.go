package backend

import (
	"context"
	"encoding/json"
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

// Tokens limited to roles.
//
// A limited token reaches the runs admitted under one of its roles and nothing
// else: not the runs of other roles, and not runs without a role. What it
// does not reach is not found rather than forbidden. The rules that only show
// themselves on the way round are the ones checked hardest: a run's own token
// is held to the limit its run was admitted under, so an agent a team started
// cannot reach the roles the team cannot; and a schedule's fires keep the
// limit of whoever saved it.

// twoTeams creates the roles "planner" and "reviewer", and admits one run under
// each and one without a role.
func (h *harness) twoTeams(t *testing.T) (planner, reviewer, bare store.Run) {
	t.Helper()
	for _, name := range []string{"planner", "reviewer"} {
		if err := h.putRole(t, name, `{"agent": "claude-code"}`); err != nil {
			t.Fatalf("create role %s: %v", name, err)
		}
	}
	planner = h.Submit(func(r *run.SubmitRequest) { r.Role = "planner" })
	reviewer = h.Submit(func(r *run.SubmitRequest) { r.Role = "reviewer" })
	bare = h.Submit()
	return planner, reviewer, bare
}

// limitedToken mints a service token limited to roles.
func (h *harness) limitedToken(t *testing.T, roles []string, scopes ...string) store.Token {
	t.Helper()
	token, err := h.Store.CreateToken(context.Background(), store.Token{
		Name: "team", Kind: store.TokenKindService, Scopes: scopes,
		AllowedRoles: roles, CreatedBy: "test",
	}, time.Hour)
	if err != nil {
		t.Fatalf("create limited token: %v", err)
	}
	return token
}

// runToken mints the per-run token a pod of the run would hold.
func (h *harness) runToken(t *testing.T, id runv1.ULID) string {
	t.Helper()
	token, err := h.Store.CreateToken(context.Background(), store.Token{
		Name: "run " + string(id), Kind: store.TokenKindRunMCP,
		Scopes: []string{store.ScopeRunsWrite, store.ScopeRunsRead},
		RunID:  id, CreatedBy: "test",
	}, time.Hour)
	if err != nil {
		t.Fatalf("mint a per-run token: %v", err)
	}
	return token.Secret
}

type runList struct {
	Runs []struct {
		RunID string `json:"run_id"`
		Role  string `json:"role"`
	} `json:"runs"`
}

func (h *harness) listedRuns(t *testing.T, token string) []string {
	t.Helper()
	var got runList
	if status := h.call(t, token, http.MethodGet, "/api/v1/runs", nil, &got); status != http.StatusOK {
		t.Fatalf("list runs: %d", status)
	}
	ids := make([]string, 0, len(got.Runs))
	for _, r := range got.Runs {
		ids = append(ids, r.RunID)
	}
	return ids
}

func TestATokenWithoutARoleLimitStillReachesEveryRun(t *testing.T) {
	h := newHarness(t)
	planner, reviewer, bare := h.twoTeams(t)
	reader := h.Token(store.ScopeRunsRead)

	listed := h.listedRuns(t, reader)
	for _, id := range []runv1.ULID{planner.ID, reviewer.ID, bare.ID} {
		if !slices.Contains(listed, string(id)) {
			t.Errorf("run %s is missing from the list of an unlimited token", id)
		}
	}
	if status := h.call(t, reader, http.MethodGet, "/api/v1/runs/"+string(bare.ID), nil, nil); status != http.StatusOK {
		t.Errorf("an unlimited token reading a run without a role: %d", status)
	}
}

func TestARoleLimitedTokenReachesOnlyTheRunsOfItsRoles(t *testing.T) {
	h := newHarness(t)
	planner, reviewer, bare := h.twoTeams(t)
	team := h.limitedToken(t, []string{"planner"}, store.ScopeRunsRead, store.ScopeRunsWrite).Secret

	if listed := h.listedRuns(t, team); !slices.Equal(listed, []string{string(planner.ID)}) {
		t.Errorf("a token limited to planner lists %v, want only %s", listed, planner.ID)
	}
	var none runList
	h.call(t, team, http.MethodGet, "/api/v1/runs?role=reviewer", nil, &none)
	if len(none.Runs) != 0 {
		t.Errorf("asking for another role by name listed %+v", none.Runs)
	}

	if status := h.call(t, team, http.MethodGet, "/api/v1/runs/"+string(planner.ID), nil, nil); status != http.StatusOK {
		t.Errorf("reading a run of its own role: %d", status)
	}
	for _, hidden := range []runv1.ULID{reviewer.ID, bare.ID} {
		for _, path := range []string{"", "/result", "/logs", "/attempts", "/inputs"} {
			if status := h.call(t, team, http.MethodGet, "/api/v1/runs/"+string(hidden)+path, nil, nil); status != http.StatusNotFound {
				t.Errorf("GET %s%s of a run it does not reach: %d, want 404", hidden, path, status)
			}
		}
		for _, verb := range []string{"/cancel", "/retry"} {
			if status := h.call(t, team, http.MethodPost, "/api/v1/runs/"+string(hidden)+verb, map[string]any{}, nil); status != http.StatusNotFound {
				t.Errorf("POST %s%s of a run it does not reach: %d, want 404", hidden, verb, status)
			}
		}
	}
	if got := h.Run(reviewer.ID); got.CancelRequestedAt != nil {
		t.Error("a run the token does not reach was cancelled")
	}
}

func TestARoleLimitedTokenStartsRunsOnlyUnderItsRoles(t *testing.T) {
	h := newHarness(t)
	h.twoTeams(t)
	team := h.limitedToken(t, []string{"planner"}, store.ScopeRunsRead, store.ScopeRunsWrite).Secret

	for _, body := range []map[string]any{
		{"prompt": "review it", "role": "reviewer"},
		{"prompt": "do anything", "repo": "https://github.com/example/repo"},
		{"prompt": "and a role nobody made", "role": "ghost"},
	} {
		if status := h.call(t, team, http.MethodPost, "/api/v1/runs", body, nil); status != http.StatusForbidden {
			t.Errorf("POST /runs %v: %d, want 403", body, status)
		}
	}

	var created struct {
		RunID string `json:"run_id"`
	}
	if status := h.call(t, team, http.MethodPost, "/api/v1/runs",
		map[string]any{"prompt": "plan it", "role": "planner"}, &created); status != http.StatusAccepted {
		t.Fatalf("POST /runs under its own role: %d", status)
	}
	if got := h.Run(runv1.ULID(created.RunID)).AllowedRoles; !slices.Equal(got, []string{"planner"}) {
		t.Errorf("the run records the limit %v, want [planner]", got)
	}
}

func TestARoleLimitedTokenSeesOnlyItsRoles(t *testing.T) {
	h := newHarness(t)
	h.twoTeams(t)
	team := h.limitedToken(t, []string{"planner"}, store.ScopeRunsRead).Secret

	var got struct {
		Roles []struct {
			Name string `json:"name"`
		} `json:"roles"`
	}
	if status := h.call(t, team, http.MethodGet, "/api/v1/roles", nil, &got); status != http.StatusOK {
		t.Fatalf("list roles: %d", status)
	}
	if len(got.Roles) != 1 || got.Roles[0].Name != "planner" {
		t.Errorf("a token limited to planner lists the roles %+v", got.Roles)
	}
	if status := h.call(t, team, http.MethodGet, "/api/v1/roles/reviewer", nil, nil); status != http.StatusNotFound {
		t.Errorf("reading a role outside the limit: %d, want 404", status)
	}

	listed, _ := h.callTool(t, team, "list_roles", map[string]any{})
	if roles, _ := listed["roles"].([]any); len(roles) != 1 {
		t.Errorf("list_roles offers %v to a token limited to planner", listed["roles"])
	}
	if _, isError := h.callTool(t, team, "get_role", map[string]any{"name": "reviewer"}); !isError {
		t.Error("get_role read a role outside the limit")
	}
}

// The way round the limit that matters: the agent a team starts holds a token
// of its own with runs:write, and run_agent is one tool call away.
func TestARunsOwnTokenIsHeldToTheRolesOfTheTokenThatStartedIt(t *testing.T) {
	h := newHarness(t)
	_, reviewer, _ := h.twoTeams(t)
	team := h.limitedToken(t, []string{"planner"}, store.ScopeRunsRead, store.ScopeRunsWrite).Secret

	var started struct {
		RunID string `json:"run_id"`
	}
	if status := h.call(t, team, http.MethodPost, "/api/v1/runs",
		map[string]any{"prompt": "plan it", "role": "planner"}, &started); status != http.StatusAccepted {
		t.Fatalf("start the parent: %d", status)
	}
	agent := h.runToken(t, runv1.ULID(started.RunID))

	if result, isError := h.callTool(t, agent, "run_agent",
		map[string]any{"prompt": "review what I planned", "role": "reviewer"}); !isError {
		t.Fatalf("an agent of a limited team started a run under another role: %+v", result)
	}
	if status := h.call(t, agent, http.MethodPost, "/api/v1/runs",
		map[string]any{"prompt": "review what I planned", "role": "reviewer"}, nil); status != http.StatusForbidden {
		t.Errorf("the same through REST: %d, want 403", status)
	}
	if status := h.call(t, agent, http.MethodGet, "/api/v1/runs/"+string(reviewer.ID), nil, nil); status != http.StatusNotFound {
		t.Errorf("the agent read a run of another role through REST: %d, want 404", status)
	}
	listed, _ := h.callTool(t, agent, "list_roles", map[string]any{})
	if roles, _ := listed["roles"].([]any); len(roles) != 1 {
		t.Errorf("list_roles offers the agent %v", listed["roles"])
	}

	child, isError := h.callTool(t, agent, "run_agent", map[string]any{"prompt": "plan the next part"})
	if isError {
		t.Fatalf("a child under the parent's own role was refused: %+v", child)
	}
	childID, _ := child["run_id"].(string)
	if got := h.Run(runv1.ULID(childID)).AllowedRoles; !slices.Equal(got, []string{"planner"}) {
		t.Errorf("the child records the limit %v, want its parent's [planner]", got)
	}
}

// A child's limit is its parent's, written from the parent's row in the
// insert, whatever the request carries.
func TestAChildTakesItsParentsRoleLimitWhateverItIsAdmittedWith(t *testing.T) {
	h := newHarness(t)
	h.twoTeams(t)
	ctx := context.Background()

	limited := h.Submit(func(r *run.SubmitRequest) {
		r.Role = "planner"
		r.AllowedRoles = []string{"planner"}
	})
	open := h.Submit(func(r *run.SubmitRequest) { r.Role = "planner" })

	for _, tc := range []struct {
		parent store.Run
		asks   []string
		want   []string
	}{
		{limited, nil, []string{"planner"}},
		{limited, []string{"planner", "reviewer"}, []string{"planner"}},
		{open, []string{"planner"}, nil},
	} {
		id := run.MustULID(time.Now())
		if err := h.Store.InsertRun(ctx, store.NewRun{
			ID: id, ParentRunID: tc.parent.ID, Depth: 1, CreatedBy: "test", CreatedVia: "agent",
			Spec: []byte(`{}`), Prompt: "p", PromptSHA256: make([]byte, 32), Agent: runv1.AgentClaudeCode,
			Model: "m", Role: "planner", TimeoutSeconds: 60, AllowedRoles: tc.asks,
		}); err != nil {
			t.Fatalf("insert child: %v", err)
		}
		if got := h.Run(id).AllowedRoles; !slices.Equal(got, tc.want) {
			t.Errorf("parent limit %v, child asked for %v: recorded %v, want %v",
				tc.parent.AllowedRoles, tc.asks, got, tc.want)
		}
	}
}

func TestATokenRoleLimitIsRefusedForAdminAndForRolesThatDoNotExist(t *testing.T) {
	h := newHarness(t)
	h.twoTeams(t)
	admin := h.Token(store.ScopeAdmin)

	for _, body := range []map[string]any{
		{"name": "x", "scopes": []string{"admin"}, "allowed_roles": []string{"planner"}},
		{"name": "x", "scopes": []string{"runs:read"}, "allowed_roles": []string{"ghost"}},
		{"name": "x", "scopes": []string{"runs:read"}, "allowed_roles": []string{}},
		{"name": "x", "scopes": []string{"runs:read"}, "allowed_roles": []string{"Not A Name"}},
	} {
		var got errorEnvelope
		if status := h.call(t, admin, http.MethodPost, "/api/v1/tokens", body, &got); status != http.StatusUnprocessableEntity {
			t.Errorf("POST /tokens %v: %d, want 422", body, status)
		} else if got.Error.Field != "allowed_roles" {
			t.Errorf("POST /tokens %v: field %q, want allowed_roles", body, got.Error.Field)
		}
	}

	adminToken, err := h.Store.CreateToken(context.Background(), store.Token{
		Name: "ops", Kind: store.TokenKindService, Scopes: []string{store.ScopeAdmin}, CreatedBy: "test",
	}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if status := h.call(t, admin, http.MethodPatch, "/api/v1/tokens/"+string(adminToken.ID),
		map[string]any{"allowed_roles": []string{"planner"}}, nil); status != http.StatusUnprocessableEntity {
		t.Errorf("limiting an admin token: %d, want 422", status)
	}
}

// A team's roles change more often than its people do: the limit is changed in
// place, takes effect on the next request, and is audited.
func TestATokensRoleLimitIsChangedAndLiftedWithoutReissuingIt(t *testing.T) {
	h := newHarness(t)
	planner, reviewer, bare := h.twoTeams(t)
	admin := h.Token(store.ScopeAdmin)

	var created struct {
		TokenID      string   `json:"token_id"`
		Token        string   `json:"token"`
		AllowedRoles []string `json:"allowed_roles"`
	}
	if status := h.call(t, admin, http.MethodPost, "/api/v1/tokens", map[string]any{
		"name": "reviewers", "scopes": []string{"runs:read"},
		"allowed_roles": []string{"planner", "planner"},
	}, &created); status != http.StatusCreated {
		t.Fatalf("create a limited token: %d", status)
	}
	if !slices.Equal(created.AllowedRoles, []string{"planner"}) {
		t.Errorf("created with the limit %v, want [planner]", created.AllowedRoles)
	}
	if listed := h.listedRuns(t, created.Token); !slices.Equal(listed, []string{string(planner.ID)}) {
		t.Errorf("before the change it lists %v", listed)
	}

	path := "/api/v1/tokens/" + created.TokenID
	if status := h.call(t, admin, http.MethodPatch, path, map[string]any{}, nil); status != http.StatusUnprocessableEntity {
		t.Errorf("a PATCH without allowed_roles: %d, want 422 rather than a lifted limit", status)
	}
	if status := h.call(t, admin, http.MethodPatch, path,
		map[string]any{"allowed_roles": []string{"reviewer"}}, nil); status != http.StatusOK {
		t.Fatalf("change the limit: %d", status)
	}
	if listed := h.listedRuns(t, created.Token); !slices.Equal(listed, []string{string(reviewer.ID)}) {
		t.Errorf("after the change it lists %v, want only %s", listed, reviewer.ID)
	}

	if status := h.call(t, admin, http.MethodPatch, path, map[string]any{"allowed_roles": nil}, nil); status != http.StatusOK {
		t.Fatalf("lift the limit: %d", status)
	}
	if listed := h.listedRuns(t, created.Token); !slices.Contains(listed, string(bare.ID)) {
		t.Errorf("a lifted limit still hides the run without a role: %v", listed)
	}

	var tokens struct {
		Tokens []map[string]any `json:"tokens"`
	}
	h.call(t, admin, http.MethodGet, "/api/v1/tokens", nil, &tokens)
	for _, tok := range tokens.Tokens {
		if tok["token_id"] == created.TokenID {
			if v, present := tok["allowed_roles"]; !present || v != nil {
				t.Errorf("the list shows allowed_roles %v (present %v), want null", v, present)
			}
		}
	}

	var changes int
	if err := h.Store.DB().QueryRowContext(context.Background(), `
		SELECT count(*) FROM audit_log WHERE action = $1 AND subject_id = $2`,
		store.AuditTokenRolesChanged, created.TokenID).Scan(&changes); err != nil {
		t.Fatal(err)
	}
	if changes != 2 {
		t.Errorf("%d audit records of the changes, want 2", changes)
	}

	if status := h.call(t, admin, http.MethodPatch, "/api/v1/tokens/"+string(run.MustULID(time.Now())),
		map[string]any{"allowed_roles": nil}, nil); status != http.StatusNotFound {
		t.Errorf("PATCH of an unknown token: %d, want 404", status)
	}
}

func TestTheCallersOwnTokenDescribesItsRoleLimit(t *testing.T) {
	h := newHarness(t)
	h.twoTeams(t)
	team := h.limitedToken(t, []string{"planner"}, store.ScopeRunsRead)

	var got map[string]any
	if status := h.call(t, team.Secret, http.MethodGet, "/api/v1/token", nil, &got); status != http.StatusOK {
		t.Fatalf("GET /token: %d", status)
	}
	if roles, _ := got["allowed_roles"].([]any); len(roles) != 1 || roles[0] != "planner" {
		t.Errorf("allowed_roles is %v", got["allowed_roles"])
	}
	if got["token_id"] != string(team.ID) {
		t.Errorf("token_id is %v, want %s", got["token_id"], team.ID)
	}
	if _, leaked := got["token"]; leaked {
		t.Error("the secret came back")
	}

	h.call(t, h.Token(store.ScopeRunsRead), http.MethodGet, "/api/v1/token", nil, &got)
	if v, present := got["allowed_roles"]; !present || v != nil {
		t.Errorf("an unlimited token reads allowed_roles %v (present %v), want null", v, present)
	}
	if status := h.call(t, "", http.MethodGet, "/api/v1/token", nil, nil); status != http.StatusUnauthorized {
		t.Errorf("GET /token without a token: %d, want 401", status)
	}
}

func TestARoleLimitedTokensSchedulesFireUnderItsLimit(t *testing.T) {
	h := newHarness(t)
	h.twoTeams(t)
	team := h.limitedToken(t, []string{"planner"}, store.ScopeRunsRead, store.ScopeRunsWrite).Secret
	others := h.newSchedule(func(in *app.ScheduleInput) {
		in.Name = "review-nightly"
		in.Run.Role = "reviewer"
	})

	schedule := func(role string) map[string]any {
		return map[string]any{"name": "plan-" + role, "cron": "0 3 * * *",
			"run": map[string]any{"prompt": "plan", "role": role}}
	}
	if status := h.call(t, team, http.MethodPost, "/api/v1/schedules", schedule("reviewer"), nil); status != http.StatusForbidden {
		t.Errorf("a schedule under another role: %d, want 403", status)
	}
	var created struct {
		ID string `json:"id"`
	}
	if status := h.call(t, team, http.MethodPost, "/api/v1/schedules", schedule("planner"), &created); status != http.StatusCreated {
		t.Fatalf("a schedule under its own role: %d", status)
	}

	var listed struct {
		Schedules []struct {
			ID string `json:"id"`
		} `json:"schedules"`
	}
	h.call(t, team, http.MethodGet, "/api/v1/schedules", nil, &listed)
	if len(listed.Schedules) != 1 || listed.Schedules[0].ID != created.ID {
		t.Errorf("the team lists the schedules %+v", listed.Schedules)
	}
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		if status := h.call(t, team, method, "/api/v1/schedules/"+string(others.ID), nil, nil); status != http.StatusNotFound {
			t.Errorf("%s of another role's schedule: %d, want 404", method, status)
		}
	}
	if status := h.call(t, team, http.MethodPost, "/api/v1/schedules/"+string(others.ID)+"/run", map[string]any{}, nil); status != http.StatusNotFound {
		t.Errorf("run now of another role's schedule: %d, want 404", status)
	}

	sch := h.Schedule(runv1.ULID(created.ID))
	if !slices.Equal(sch.AllowedRoles, []string{"planner"}) {
		t.Fatalf("the schedule records the limit %v", sch.AllowedRoles)
	}
	h.FireAt(sch.NextRunAt.Add(time.Second))
	fired := h.Schedule(sch.ID)
	if fired.LastRunID == "" {
		t.Fatalf("the schedule did not fire: %s %s", fired.LastOutcome, fired.LastError)
	}
	if got := h.Run(fired.LastRunID).AllowedRoles; !slices.Equal(got, []string{"planner"}) {
		t.Errorf("the fire records the limit %v, want the schedule's [planner]", got)
	}
}

func TestARoleLimitedTokenCountsOnlyItsRolesInTheStatistics(t *testing.T) {
	h := newHarness(t)
	h.twoTeams(t)
	team := h.limitedToken(t, []string{"planner"}, store.ScopeRunsRead).Secret

	var got struct {
		Clusters []struct {
			Total int64 `json:"total"`
		} `json:"clusters"`
	}
	if status := h.call(t, team, http.MethodGet, "/api/v1/stats/runs", nil, &got); status != http.StatusOK {
		t.Fatalf("run stats: %d", status)
	}
	var total int64
	for _, c := range got.Clusters {
		total += c.Total
	}
	if total != 1 {
		t.Errorf("a token limited to planner counts %d runs, want 1", total)
	}
}

func TestARoleLimitedTokenReachesOnlyItsRunsThroughMCP(t *testing.T) {
	h := newHarness(t)
	planner, reviewer, _ := h.twoTeams(t)
	team := h.limitedToken(t, []string{"planner"}, store.ScopeRunsRead, store.ScopeRunsWrite).Secret

	listed, _ := h.callTool(t, team, "list_runs", map[string]any{})
	runs, _ := listed["runs"].([]any)
	if len(runs) != 1 || runs[0].(map[string]any)["run_id"] != string(planner.ID) {
		t.Errorf("list_runs answers %v", runs)
	}
	for _, tool := range []string{"get_run_result", "cancel_run"} {
		if _, isError := h.callTool(t, team, tool, map[string]any{"run_id": string(reviewer.ID)}); !isError {
			t.Errorf("%s reached a run of another role", tool)
		}
	}
	if result, isError := h.callTool(t, team, "run_agent",
		map[string]any{"prompt": "review", "role": "reviewer"}); !isError {
		t.Errorf("run_agent started a run under another role: %+v", result)
	}
}

func TestAnAgentReadsNoConfigurationOverREST(t *testing.T) {
	h := newHarness(t)
	const secret = "the reviewer's own instructions"
	if _, err := h.Store.UpsertRole(context.Background(), "reviewer", json.RawMessage(
		`{"description":"Reviews a change","systemPrompt":"`+secret+`","env":[{"name":"A","value":"`+secret+`"}]}`),
		"someone@example.com"); err != nil {
		t.Fatal(err)
	}
	rc := h.alertReceiver(t, nil)
	var schedule struct {
		ID string `json:"id"`
	}
	if status := h.call(t, h.Token(store.ScopeAdmin), http.MethodPost, "/api/v1/schedules", map[string]any{
		"name": "nightly", "cron": "0 3 * * *", "run": map[string]any{"prompt": secret, "role": "reviewer"},
	}, &schedule); status != http.StatusCreated || schedule.ID == "" {
		t.Fatalf("create a schedule: status %d, id %q", status, schedule.ID)
	}

	agent := h.runToken(t, h.Submit().ID)
	paths := []string{
		"/api/v1/roles/reviewer", "/api/v1/roles/nobody", "/api/v1/schedules", "/api/v1/schedules/" + schedule.ID,
		"/api/v1/alert-receivers", "/api/v1/alert-receivers/" + rc.ID,
		"/api/v1/alert-receivers/" + rc.ID + "/deliveries", "/api/v1/alert-receivers/" + rc.ID + "/suppressions",
	}
	for _, path := range paths {
		if status := h.call(t, agent, http.MethodGet, path, nil, nil); status != http.StatusForbidden {
			t.Errorf("GET %s with a run's token: status %d, want 403", path, status)
		}
	}

	var list json.RawMessage
	if status := h.call(t, agent, http.MethodGet, "/api/v1/roles", nil, &list); status != http.StatusOK {
		t.Fatalf("list roles: status %d", status)
	}
	if !strings.Contains(string(list), "Reviews a change") {
		t.Errorf("an agent cannot choose a role by its description: %s", list)
	}
	for _, kept := range []string{secret, "someone@example.com"} {
		if strings.Contains(string(list), kept) {
			t.Errorf("an agent was shown %q: %s", kept, list)
		}
	}

	// An operator's token with the same scope reads all of it.
	for _, path := range append(paths[:1:1], paths[2:]...) {
		if status := h.call(t, h.Token(store.ScopeRunsRead), http.MethodGet, path, nil, nil); status != http.StatusOK {
			t.Errorf("GET %s with runs:read: status %d, want 200", path, status)
		}
	}
}
