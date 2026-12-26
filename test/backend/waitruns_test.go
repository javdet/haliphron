package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
	"github.com/automagicops/haliphron/fake/controller"
)

// Waiting for child runs without a pod: a run starts others, defers the rest of
// its task until they are done, and ends. What is easy to get wrong is when
// "done" is, who may read what, and what happens to the wait when somebody
// cancels, retries or deletes one of the runs in it.

// waitFor saves a continuation of parent after the given runs.
func (h *harness) waitFor(parent store.Run, runs ...store.Run) app.DeferredRun {
	h.t.Helper()
	d, err := h.App.ScheduleAgent(context.Background(), &parent, waitInput(runs...))
	if err != nil {
		h.t.Fatalf("schedule_agent of %s: %v", parent.ID, err)
	}
	return d
}

func waitInput(runs ...store.Run) app.DeferInput {
	in := app.DeferInput{Prompt: "merge the results"}
	for _, r := range runs {
		in.WaitForRuns = append(in.WaitForRuns, r.ID)
	}
	return in
}

// fire runs one pass over the deferred runs and returns how many started.
func (h *harness) fire() int {
	h.t.Helper()
	result, err := h.App.FireDueDeferred(context.Background())
	if err != nil {
		h.t.Fatalf("fire deferred runs: %v", err)
	}
	return result.Submitted
}

func (h *harness) deferredRow(id runv1.ULID) app.DeferredRun {
	h.t.Helper()
	d, err := h.App.DeferredRun(context.Background(), id, app.Unlimited)
	if err != nil {
		h.t.Fatalf("read deferred run %s: %v", id, err)
	}
	return d
}

func done(summary string) controller.Outcome {
	return controller.Outcome{Summary: summary, CostUSD: "0.10"}
}

func TestAContinuationStartsWhenItsParentAndEveryRunItWaitsForAreDone(t *testing.T) {
	h := newHarness(t)
	c := newController(t, h)
	parent := h.Submit()
	a, b, unrelated := h.child(parent), h.child(parent), h.child(parent)
	stranger := h.Submit()

	text, answer, isError := h.toolText(t, h.aRunToken(parent.ID).Secret, "schedule_agent", map[string]any{
		"prompt": "merge the results", "wait_for_runs": []string{string(a.ID), string(b.ID)},
	})
	if isError {
		t.Fatalf("schedule_agent: %s", text)
	}
	id := runv1.ULID(answer["deferred_id"].(string))

	h.finish(t, c, a.ID, done("answer of a"))
	if n := h.fire(); n != 0 {
		t.Fatal("started with one run and the parent still going")
	}
	h.finish(t, c, b.ID, done("answer of b"))
	if n := h.fire(); n != 0 {
		t.Fatal("started beside a parent that has not ended")
	}
	h.finish(t, c, parent.ID, done("handed off"))
	if n := h.fire(); n != 1 {
		t.Fatalf("%d runs started once everything was done, want 1", n)
	}

	row := h.deferredRow(id)
	next := h.Run(row.RunID)
	if next.ParentRunID != parent.ID || len(next.ReadableRuns) != 2 {
		t.Errorf("continuation = parent %s, may read %v", next.ParentRunID, next.ReadableRuns)
	}
	prompt := h.prompt(t, next.ID)
	if !strings.Contains(prompt, string(a.ID)) || !strings.Contains(prompt, string(b.ID)) ||
		!strings.HasSuffix(prompt, "merge the results") {
		t.Errorf("the continuation is not told what it waited for:\n%s", prompt)
	}
	if strings.Contains(prompt, "answer of a") {
		t.Error("another agent's words were put into the prompt")
	}

	token := h.aRunToken(next.ID).Secret
	if text, _, isError := h.toolText(t, token, "get_run_result", map[string]any{"run_id": string(a.ID)}); isError ||
		!strings.Contains(text, "answer of a") {
		t.Errorf("the continuation cannot read a run it waited for: %s", text)
	}
	for name, other := range map[string]store.Run{"a sibling it did not wait for": unrelated, "a stranger": stranger} {
		if _, _, isError := h.toolText(t, token, "get_run_result", map[string]any{"run_id": string(other.ID)}); !isError {
			t.Errorf("the continuation reads %s", name)
		}
	}
	// Reading is all it was given.
	if _, _, isError := h.toolText(t, token, "cancel_run", map[string]any{"run_id": string(b.ID)}); !isError {
		t.Error("the continuation cancels a run it did not start")
	}

	// Whoever waits for the parent is told that Succeeded is not the end.
	operator := h.Token(store.ScopeRunsRead)
	if text, _, _ := h.toolText(t, operator, "get_run_result", map[string]any{"run_id": string(parent.ID)}); !strings.Contains(text, string(next.ID)) {
		t.Errorf("the parent does not say what continues it: %s", text)
	}
	if n := h.fire(); n != 0 {
		t.Error("the row fired twice")
	}
}

func TestARunThatDeferredItsOwnWorkIsNotDoneUntilThatWorkIs(t *testing.T) {
	h := newHarness(t)
	c := newController(t, h)
	parent := h.Submit()
	a := h.child(parent)
	h.waitFor(parent, a)
	h.finish(t, c, parent.ID, done("handed off"))

	// The child does the same thing one level down.
	grandchild := h.child(a)
	h.waitFor(a, grandchild)
	h.finish(t, c, a.ID, done("handed off too"))
	if n := h.fire(); n != 0 {
		t.Fatal("a child that only handed its work on was taken for done")
	}
	h.finish(t, c, grandchild.ID, done("the work"))
	if n := h.fire(); n != 1 {
		t.Fatalf("%d runs started, want the child's continuation alone", n)
	}
	var rest store.Run
	for _, r := range h.Run(a.ID).ContinuedBy {
		rest = h.Run(r.RunID)
	}
	if n := h.fire(); n != 0 {
		t.Fatal("the parent's continuation started before the child's had ended")
	}
	h.finish(t, c, rest.ID, done("the child's real answer"))
	if n := h.fire(); n != 1 {
		t.Fatal("the parent's continuation did not start when the whole chain was done")
	}
	next := h.Run(h.Run(parent.ID).ContinuedBy[0].RunID)
	text, _, isError := h.toolText(t, h.aRunToken(next.ID).Secret, "get_run_result", map[string]any{"run_id": string(rest.ID)})
	if isError || !strings.Contains(text, "the child's real answer") {
		t.Errorf("the continuation cannot read the end of the chain: %s", text)
	}
}

func TestAContinuationWaitsForAResultThatIsStillBeingCollectedButNotForEver(t *testing.T) {
	h := newHarness(t)
	c := newController(t, h)
	parent := h.Submit()
	a := h.child(parent)
	h.waitFor(parent, a)
	h.finish(t, c, parent.ID, done("handed off"))
	h.finish(t, c, a.ID, controller.Outcome{SkipCompletion: true})
	// finish does not sweep after the end, so the report is not recovered.
	if got := h.Run(a.ID); got.CompletionReceivedAt != nil {
		t.Skip("the report was recovered already")
	}
	if n := h.fire(); n != 0 {
		t.Fatal("started without the result it waits for")
	}
	h.finishedAgo(a.ID, 2*store.ResultGrace)
	if !h.App.ResultSettled(h.Run(a.ID)) {
		t.Fatal("ResultSettled and the store disagree about the grace")
	}
	if n := h.fire(); n != 1 {
		t.Error("a result that never came held the continuation past the grace")
	}
}

func TestGivingUpOnRunsStartsTheContinuationWithWhatIsDone(t *testing.T) {
	h := newHarness(t)
	c := newController(t, h)
	parent := h.Submit()
	a, slow := h.child(parent), h.child(parent)
	d := h.waitFor(parent, a, slow)
	h.finish(t, c, a.ID, done("answer"))
	h.exec(`UPDATE deferred_runs SET give_up_at = now() - interval '1 second'`)

	if result := h.Sweep(); result.DeferredExpired != 0 || h.deferredRow(d.ID).State != store.DeferredWaiting {
		t.Fatal("the wait was expired, and the finished result with it")
	}
	if n := h.fire(); n != 0 {
		t.Fatal("giving up on the runs started the continuation beside its parent")
	}
	h.finish(t, c, parent.ID, done("handed off"))
	if n := h.fire(); n != 1 {
		t.Fatal("the continuation did not start when it gave up waiting")
	}
	if prompt := h.prompt(t, h.deferredRow(d.ID).RunID); !strings.Contains(prompt, "NOT FINISHED") {
		t.Errorf("the continuation is not told that a run is not finished:\n%s", prompt)
	}

	// It may wait for that run again, though it did not start it.
	next := h.Run(h.deferredRow(d.ID).RunID)
	h.waitFor(next, slow)
}

func TestGivingUpWhileALockIsHeldExpiresAWaitForRunsToo(t *testing.T) {
	h := newHarness(t)
	holder, parent := h.Submit(), h.Submit()
	lock, _ := h.setLock(holder, "prod/db")
	in := waitInput(h.child(parent))
	in.WaitForLocks = []runv1.ULID{lock.ID}
	d, err := h.App.ScheduleAgent(context.Background(), &parent, in)
	if err != nil {
		t.Fatal(err)
	}
	h.exec(`UPDATE deferred_runs SET give_up_at = now() - interval '1 second'`)
	if h.Sweep(); h.deferredRow(d.ID).State != store.DeferredExpired {
		t.Errorf("state = %s, want expired: the infrastructure is still busy", h.deferredRow(d.ID).State)
	}
}

func TestCancellingOrRetryingTheParentEndsItsContinuation(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for name, end := range map[string]func(store.Run) error{
		"cancel": func(r store.Run) error {
			_, err := h.App.Cancel(ctx, r.ID, nil, "test", "", app.Unlimited)
			return err
		},
		"retry": func(r store.Run) error {
			_, err := h.App.Retry(ctx, r.ID, nil, "test", app.Unlimited)
			return err
		},
		"cancel tree": func(r store.Run) error {
			_, err := h.App.CancelTree(ctx, r.ID, nil, "test", "api", "", app.Unlimited)
			return err
		},
	} {
		parent := h.Submit()
		child := h.child(parent)
		d := h.waitFor(parent, child)
		if err := end(parent); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := h.deferredRow(d.ID).State; got != store.DeferredCancelled {
			t.Errorf("after a %s of the parent its continuation is %s, want cancelled", name, got)
		}
		if n := h.fire(); n != 0 {
			t.Errorf("after a %s of the parent its continuation started", name)
		}
	}

	// A cancelled run defers nothing, and a retried one may again.
	parent := h.Submit()
	child := h.child(parent)
	h.waitFor(parent, child)
	if _, err := h.App.Retry(ctx, parent.ID, nil, "test", app.Unlimited); err != nil {
		t.Fatal(err)
	}
	h.waitFor(parent, child)
}

func TestARunIsContinuedOnce(t *testing.T) {
	h := newHarness(t)
	parent := h.Submit()
	a, b := h.child(parent), h.child(parent)

	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = h.App.ScheduleAgent(context.Background(), &parent, waitInput(a, b))
		}()
	}
	wg.Wait()
	saved := 0
	for _, err := range errs {
		if err == nil {
			saved++
		} else if !strings.Contains(err.Error(), "already has a continuation") {
			t.Errorf("a second continuation: %v", err)
		}
	}
	if saved != 1 {
		t.Errorf("%d continuations were saved, want 1", saved)
	}
}

func TestARunWaitsOnlyForItsOwnWorkAndOnlyWhenThereIsSomethingToWaitFor(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	parent, stranger := h.Submit(), h.Submit()
	child := h.child(parent)
	for name, other := range map[string]store.Run{
		"a stranger": stranger, "a grandchild": h.child(child), "itself": parent,
		"a run that does not exist": {ID: mustULID(t)},
	} {
		if _, err := h.App.ScheduleAgent(ctx, &parent, waitInput(other)); err == nil ||
			!strings.Contains(err.Error(), "not a run this one started") {
			t.Errorf("waiting for %s: %v", name, err)
		}
	}

	h.endRun(child.ID)
	text, _, isError := h.toolText(t, h.aRunToken(parent.ID).Secret, "schedule_agent", map[string]any{
		"prompt": "later", "wait_for_runs": []string{string(child.ID)},
	})
	if !isError || !strings.Contains(text, "continue the work yourself") {
		t.Errorf("waiting for a run that is done: %s", text)
	}
	if rows, _ := h.App.DeferredRuns(ctx, store.DeferredFilter{}, app.Unlimited); len(rows) != 0 {
		t.Errorf("%d rows were saved", len(rows))
	}
}

func mustULID(t *testing.T) runv1.ULID {
	t.Helper()
	id, err := run.NewULID(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestTwoReplicasStartOneContinuation(t *testing.T) {
	h := newHarness(t)
	c := newController(t, h)
	parent := h.Submit()
	child := h.child(parent)
	h.waitFor(parent, child)
	h.finish(t, c, parent.ID, done("handed off"))
	h.finish(t, c, child.ID, done("answer"))

	var (
		wg      sync.WaitGroup
		results [4]app.DeferredFireResult
	)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], _ = h.App.FireDueDeferred(context.Background())
		}()
	}
	wg.Wait()
	started := 0
	for _, r := range results {
		started += r.Submitted
	}
	if started != 1 || len(h.Run(parent.ID).ContinuedBy) != 1 {
		t.Errorf("%d continuations started, want 1", started)
	}
}

// The previous version picks rows in state 'waiting' whose locks are gone. In a
// rolling update it runs beside this one.
func TestAReplicaOfThePreviousVersionDoesNotStartAContinuationThatWaitsForRuns(t *testing.T) {
	h := newHarness(t)
	parent := h.Submit()
	h.waitFor(parent, h.child(parent))
	if n := h.count(`SELECT count(*) FROM deferred_runs d
		WHERE d.state = 'waiting' AND (d.not_before IS NULL OR d.not_before <= now()) AND d.give_up_at > now()
		  AND NOT EXISTS (SELECT 1 FROM resource_locks l
		                  WHERE l.id = ANY(d.wait_for_locks) AND l.expires_at > now())`); n != 0 {
		t.Error("the previous version's query finds the row, and would start it at once")
	}
	if n := h.count(`SELECT count(*) FROM deferred_runs WHERE state = 'waiting_runs'`); n != 1 {
		t.Errorf("%d rows wait for runs, want 1", n)
	}
	for _, d := range h.Run(parent.ID).ContinuedBy {
		if d.State != store.DeferredWaiting {
			t.Errorf("a caller sees state %q, want waiting", d.State)
		}
	}
}

func TestRetentionKeepsTheRunsAContinuationNeeds(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c := newController(t, h)
	parent := h.Submit()
	a, b := h.child(parent), h.child(parent)
	d := h.waitFor(parent, a, b)
	h.finish(t, c, parent.ID, done("handed off"))
	h.finish(t, c, a.ID, controller.Outcome{ExitCode: 10, Summary: "it broke"})
	old := h.Submit()
	h.endRun(old.ID)
	expire := func() {
		t.Helper()
		for _, id := range []runv1.ULID{parent.ID, a.ID, old.ID} {
			if h.runExists(id) {
				h.finishedAgo(id, 48*time.Hour)
			}
		}
		if _, err := h.App.ExpireRuns(ctx, 24*time.Hour); err != nil {
			t.Fatal(err)
		}
	}

	expire()
	if !h.runExists(parent.ID) || !h.runExists(a.ID) {
		t.Fatal("retention deleted a run somebody waits for")
	}
	if h.runExists(old.ID) {
		t.Error("retention kept a run nobody waits for")
	}

	h.finish(t, c, b.ID, done("answer"))
	if n := h.fire(); n != 1 {
		t.Fatal("the continuation did not start")
	}
	next := h.deferredRow(d.ID).RunID
	expire()
	if !h.runExists(a.ID) {
		t.Fatal("retention deleted a result before the continuation could read it")
	}
	h.finish(t, c, next, done("merged"))
	expire()
	if h.runExists(a.ID) {
		t.Error("retention keeps a run after its continuation has ended")
	}
}

func TestAForbidScheduleWaitsForWorkItsLastRunHandedOn(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c := newController(t, h)
	sch := h.newSchedule(func(in *app.ScheduleInput) { in.ConcurrencyPolicy = app.ConcurrencyForbid })
	slot := func() time.Time { return *h.Schedule(sch.ID).NextRunAt }

	if r := h.FireAt(slot()); r.Submitted != 1 {
		t.Fatalf("first fire: %+v", r)
	}
	first := h.ScheduledRuns(sch.ID)[0]
	child := h.child(first)
	d := h.waitFor(first, child)
	h.finish(t, c, first.ID, done("handed off"))
	if r := h.FireAt(slot()); r.Skipped != 1 {
		t.Errorf("fired while the last run's work waits: %+v", r)
	}
	h.finish(t, c, child.ID, done("answer"))
	h.fire()
	if r := h.FireAt(slot()); r.Skipped != 1 {
		t.Errorf("fired while the last run's continuation works: %+v", r)
	}
	h.finish(t, c, h.deferredRow(d.ID).RunID, done("merged"))
	if r := h.FireAt(slot()); r.Submitted != 1 {
		t.Errorf("did not fire once the work was over: %+v", r)
	}

	// Replace ends the waiting work instead.
	second := h.ScheduledRuns(sch.ID)[0]
	d = h.waitFor(second, h.child(second))
	h.finish(t, c, second.ID, done("handed off"))
	h.exec(`UPDATE schedules SET concurrency_policy = 'Replace'`)
	if r := h.FireAt(slot()); r.Submitted != 1 {
		t.Fatalf("replace: %+v", r)
	}
	if got, _ := h.App.DeferredRun(ctx, d.ID, app.Unlimited); got.State != store.DeferredCancelled {
		t.Errorf("the replaced run's continuation is %s, want cancelled", got.State)
	}
}

func TestAContinuationKeepsItsParentsAgentModelAndBranch(t *testing.T) {
	h := newHarness(t)
	parent := h.Submit(func(r *run.SubmitRequest) {
		r.Agent, r.Model, r.BaseBranch, r.Priority = runv1.AgentCodex, "openai/some-model", "release-1", 7
		r.RepoURL = "https://github.com/acme/app"
	})
	at := time.Now().Add(-time.Minute)
	start := func(in app.DeferInput) store.Run {
		t.Helper()
		in.Prompt, in.NotBefore = "go on", &at
		d, err := h.App.ScheduleAgent(context.Background(), &parent, in)
		if err != nil {
			t.Fatal(err)
		}
		if h.fire() != 1 {
			t.Fatal("the deferred run did not start")
		}
		return h.Run(h.deferredRow(d.ID).RunID)
	}
	if got := start(app.DeferInput{}); got.Agent != parent.Agent || got.Model != parent.Model ||
		got.BaseBranch != "release-1" || got.Priority != 7 {
		t.Errorf("continuation = %s %s on %s, priority %d", got.Agent, got.Model, got.BaseBranch, got.Priority)
	}
	if got := start(app.DeferInput{BaseBranch: "agent/work", Model: "openai/other"}); got.BaseBranch != "agent/work" ||
		got.Model != "openai/other" {
		t.Errorf("continuation = %s on %s, want what the call asked for", got.Model, got.BaseBranch)
	}
}

func TestTheContinuationsPlaceAmongTheChildrenIsKept(t *testing.T) {
	h := newHarness(t)
	c := newController(t, h)
	parent := h.Submit()
	children := make([]store.Run, run.MaxChildren-1)
	for i := range children {
		children[i] = h.child(parent)
	}
	h.waitFor(parent, children[0])
	if _, err := h.App.Submit(context.Background(), run.SubmitRequest{
		Prompt: "one more", ParentRunID: parent.ID, Depth: parent.Depth + 1, CreatedVia: "agent",
	}, app.SubmitOptions{}); err == nil {
		t.Error("a child took the place the continuation was given")
	}
	h.finish(t, c, parent.ID, done("handed off"))
	h.finish(t, c, children[0].ID, done("answer"))
	if h.fire() != 1 {
		t.Error("the continuation was refused by the limit it had been counted against")
	}
}

func TestAPromptTooLargeForTheListOfRunsIsRefusedWhenItIsSaved(t *testing.T) {
	h := newHarness(t)
	parent := h.Submit()
	in := waitInput(h.child(parent))
	in.Prompt = strings.Repeat("x", run.MaxPromptBytes-100)
	if _, err := h.App.ScheduleAgent(context.Background(), &parent, in); err == nil {
		t.Error("a prompt was saved that would be too large with the list of runs in front of it")
	}
}

// The pod's token opens the REST API too.
func TestAnAgentReadsOverRESTOnlyWhatItReadsOverMCP(t *testing.T) {
	h := newHarness(t)
	parent, stranger := h.Submit(), h.Submit()
	child := h.child(parent)
	h.waitFor(stranger, h.child(stranger))
	token := h.aRunToken(parent.ID).Secret

	for _, own := range []store.Run{parent, child} {
		if status := h.call(t, token, http.MethodGet, "/api/v1/runs/"+string(own.ID), nil, nil); status != http.StatusOK {
			t.Errorf("its own run %s = %d", own.ID, status)
		}
	}
	for _, path := range []string{"", "/result", "/logs", "/attempts", "/inputs", "/messages"} {
		if status := h.call(t, token, http.MethodGet, "/api/v1/runs/"+string(stranger.ID)+path, nil, nil); status != http.StatusNotFound {
			t.Errorf("GET %q of a stranger's run = %d, want 404", path, status)
		}
	}
	for _, query := range []string{"", "?parent_run_id=" + string(stranger.ID)} {
		var got struct {
			Runs []struct {
				RunID string `json:"run_id"`
			} `json:"runs"`
		}
		h.call(t, token, http.MethodGet, "/api/v1/runs"+query, nil, &got)
		for _, r := range got.Runs {
			if r.RunID != string(child.ID) {
				t.Errorf("GET runs%s lists %s", query, r.RunID)
			}
		}
	}
	var deferred struct {
		DeferredRuns []json.RawMessage `json:"deferred_runs"`
	}
	h.call(t, token, http.MethodGet, "/api/v1/deferred-runs", nil, &deferred)
	if len(deferred.DeferredRuns) != 0 {
		t.Error("an agent reads the prompt of work another run deferred")
	}
}

func TestOperatorsSeeWhichRunsAContinuationStillWaitsFor(t *testing.T) {
	h := newHarness(t)
	parent := h.Submit()
	a, b := h.child(parent), h.child(parent)
	d := h.waitFor(parent, a, b)
	h.endRun(a.ID)
	var got struct {
		State       string `json:"state"`
		WaitForRuns []struct {
			RunID string `json:"run_id"`
			Done  bool   `json:"done"`
		} `json:"wait_for_runs"`
	}
	h.call(t, h.Token(store.ScopeRunsRead), http.MethodGet, "/api/v1/deferred-runs/"+string(d.ID), nil, &got)
	if want := fmt.Sprintf("[{%s true} {%s false}]", a.ID, b.ID); got.State != "waiting" || fmt.Sprint(got.WaitForRuns) != want {
		t.Errorf("deferred run = %s %v, want waiting %s", got.State, got.WaitForRuns, want)
	}
	if status := h.Run(a.ID).Status; status != clusterv1.StatusCancelled {
		t.Fatalf("a is %s", status)
	}
}
