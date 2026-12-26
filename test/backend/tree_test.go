package backend

import (
	"context"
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
)

// Cancelling a run with everything it started.
//
// The two properties worth most are the ones a process group's kill is also
// judged by: it reaches the group after its leader is gone, and a member that is
// forking while the signal is sent does not leave a survivor.

// offspring admits a run the way run_agent does from inside parent.
func (h *harness) offspring(parent store.Run, opts ...func(*run.SubmitRequest)) store.Run {
	h.t.Helper()
	return h.Submit(append([]func(*run.SubmitRequest){func(r *run.SubmitRequest) {
		r.ParentRunID, r.Depth = parent.ID, parent.Depth+1
		r.CreatedVia, r.CreatedBy = "agent", "run:"+string(parent.ID)
	}}, opts...)...)
}

func (h *harness) succeed(id runv1.ULID) {
	h.t.Helper()
	if _, err := h.Store.DB().Exec(`UPDATE runs SET status = 'Succeeded', observed_phase = 'Succeeded',
		finished_at = now(), completion_received_at = now() WHERE id = $1`, string(id)); err != nil {
		h.t.Fatalf("finish %s: %v", id, err)
	}
}

func (h *harness) later(parent store.Run) app.DeferredRun {
	h.t.Helper()
	soon := time.Now().Add(time.Hour)
	d, err := h.App.ScheduleAgent(context.Background(), &parent, app.DeferInput{Prompt: "the rest", NotBefore: &soon})
	if err != nil {
		h.t.Fatalf("defer from %s: %v", parent.ID, err)
	}
	return d
}

func (h *harness) cancelTree(id runv1.ULID) store.RunTree {
	h.t.Helper()
	tree, err := h.App.CancelTree(context.Background(), id, nil, "test", "api", "wrong task", app.Unlimited)
	if err != nil {
		h.t.Fatalf("cancel the tree of %s: %v", id, err)
	}
	return tree
}

func TestCancellingATreeStopsEveryDescendantAfterItsRootHasEnded(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	root := h.Submit()
	a, b := h.offspring(root), h.offspring(root)
	a1 := h.offspring(a)
	b1 := h.offspring(b)
	deferred := h.later(b)
	stranger := h.Submit()
	strangersChild := h.offspring(stranger)
	h.succeed(root.ID)
	h.succeed(b.ID)

	token := h.Token(store.ScopeRunsWrite, store.ScopeRunsRead)
	var preview, answer struct {
		RunID string `json:"run_id"`
		Runs  []struct {
			RunID  string `json:"run_id"`
			Status string `json:"status"`
		} `json:"runs"`
		Deferred []string `json:"deferred_run_ids"`
		Partial  bool     `json:"partial"`
	}
	path := "/api/v1/runs/" + string(root.ID)
	if status := h.call(t, token, http.MethodGet, path+"/tree", nil, &preview); status != http.StatusOK {
		t.Fatalf("tree = %d", status)
	}
	if len(preview.Runs) != 3 || len(preview.Deferred) != 1 {
		t.Errorf("the preview has %d runs and %d deferred, want 3 and 1", len(preview.Runs), len(preview.Deferred))
	}
	if got := h.Run(a.ID); got.Status != "Queued" || got.TreeCancelledAt != nil {
		t.Fatal("reading the tree changed it")
	}

	if status := h.call(t, token, http.MethodPost, path+"/cancel-tree",
		map[string]any{"reason": "wrong task"}, &answer); status != http.StatusAccepted {
		t.Fatalf("cancel-tree = %d", status)
	}
	if len(answer.Runs) != 3 || len(answer.Deferred) != 1 || answer.Deferred[0] != string(deferred.ID) || answer.Partial {
		t.Errorf("answer = %+v", answer)
	}
	for _, id := range []runv1.ULID{a.ID, a1.ID, b1.ID} {
		if got := h.Run(id); got.Status != "Cancelled" || got.CancelReason != "wrong task" {
			t.Errorf("run %s is %s (%q), want Cancelled", id, got.Status, got.CancelReason)
		}
		if !h.HasAudit(id, store.AuditRunCancelled) {
			t.Errorf("run %s has no record of its cancellation", id)
		}
	}
	if !h.HasAudit(root.ID, store.AuditRunTreeCancelled) {
		t.Error("the run named has no record of the command")
	}
	for _, id := range []runv1.ULID{root.ID, b.ID} {
		if got := h.Run(id); got.Status != "Succeeded" || got.CancelRequestedAt != nil || got.TreeCancelledAt == nil {
			t.Errorf("ended run %s: status %s, cancel requested %v, tree cancelled %v",
				id, got.Status, got.CancelRequestedAt, got.TreeCancelledAt)
		}
	}
	for _, id := range []runv1.ULID{stranger.ID, strangersChild.ID} {
		if got := h.Run(id); got.Status != "Queued" || got.TreeCancelledAt != nil {
			t.Errorf("run %s of another tree was touched: %s", id, got.Status)
		}
	}

	if _, err := h.Store.DB().Exec(`UPDATE deferred_runs SET not_before = now() - interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	if result, err := h.App.FireDueDeferred(ctx); err != nil || result.Submitted != 0 {
		t.Errorf("work deferred inside a cancelled tree started: %+v %v", result, err)
	}

	// Asking again is a success with nothing left to stop.
	if again := h.cancelTree(root.ID); len(again.Runs) != 0 || len(again.Deferred) != 0 {
		t.Errorf("a second cancel stopped %+v", again)
	}
}

func TestCancellingASubtreeLeavesTheRestOfTheTreeWorking(t *testing.T) {
	h := newHarness(t)
	root := h.Submit()
	a, b := h.offspring(root), h.offspring(root)
	a1 := h.offspring(a)

	h.cancelTree(a.ID)
	if h.Run(a.ID).Status != "Cancelled" || h.Run(a1.ID).Status != "Cancelled" {
		t.Error("the subtree is still going")
	}
	for _, r := range []store.Run{root, b} {
		if got := h.Run(r.ID); got.Status != "Queued" || got.TreeCancelledAt != nil {
			t.Errorf("run %s outside the subtree: %s", r.ID, got.Status)
		}
	}
	h.offspring(root)
}

// Deleting a run clears its children's parent_run_id. The tree must not come
// apart there.
func TestATreeIsWholeAfterAMiddleRunIsDeleted(t *testing.T) {
	h := newHarness(t)
	root := h.Submit()
	middle := h.offspring(root)
	leaf := h.offspring(middle)
	h.succeed(middle.ID)
	if err := h.App.Delete(context.Background(), middle.ID, "test"); err != nil {
		t.Fatal(err)
	}
	if tree := h.cancelTree(root.ID); len(tree.Runs) != 2 {
		t.Errorf("%d runs were stopped, want the root and the leaf", len(tree.Runs))
	}
	if got := h.Run(leaf.ID).Status; got != "Cancelled" {
		t.Errorf("the leaf is %s", got)
	}
}

func TestARunACancelledTreeReachedStartsAndDefersNothingMore(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	root := h.Submit()
	ended := h.offspring(root)
	h.succeed(ended.ID)
	h.cancelTree(root.ID)

	for _, parent := range []store.Run{root, ended} {
		_, err := h.App.Submit(ctx, run.SubmitRequest{
			Prompt: "one more", ParentRunID: parent.ID, Depth: parent.Depth + 1,
			CreatedBy: "run:" + string(parent.ID), CreatedVia: "agent",
		}, app.SubmitOptions{})
		if err == nil || !strings.Contains(err.Error(), "cancelled together") {
			t.Errorf("a child of %s: %v", parent.ID, err)
		}
	}
	soon := time.Now().Add(time.Hour)
	if _, err := h.Store.InsertDeferred(ctx, store.DeferredRun{
		ID: root.ID, ParentRunID: root.ID, Template: []byte(`{}`),
		NotBefore: &soon, GiveUpAt: soon.Add(time.Hour), CreatedBy: "test",
	}, 0); err != store.ErrTreeCancelled {
		t.Errorf("a deferral from a cancelled run: %v", err)
	}

	// An operator's retry is a decision to go on with that run.
	if _, err := h.App.Retry(ctx, root.ID, nil, "test", app.Unlimited); err != nil {
		t.Fatal(err)
	}
	if got := h.Run(root.ID); got.Status != "Queued" || got.TreeCancelledAt != nil {
		t.Errorf("after a retry: %s, tree cancelled %v", got.Status, got.TreeCancelledAt)
	}
	h.offspring(root)
}

// Runs are starting children, and deferred rows are firing, while the tree is
// cancelled. Whatever the order, nothing in it is left alive.
func TestNothingStartedWhileATreeIsCancelledSurvivesIt(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	for round := range 5 {
		root := h.Submit()
		parents := []store.Run{root}
		for range 3 {
			parents = append(parents, h.offspring(root))
		}
		for _, p := range parents {
			h.later(p)
		}
		if _, err := h.Store.DB().Exec(`UPDATE deferred_runs SET not_before = now() - interval '1 minute'
			WHERE state = 'waiting'`); err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		start := make(chan struct{})
		race := func(f func()) {
			wg.Add(1)
			go func() { defer wg.Done(); <-start; f() }()
		}
		for _, p := range parents {
			for i := range 4 {
				race(func() {
					submitted, err := h.App.Submit(ctx, run.SubmitRequest{
						Prompt: fmt.Sprintf("part %d", i), ParentRunID: p.ID, Depth: p.Depth + 1,
						CreatedBy: "run:" + string(p.ID), CreatedVia: "agent",
					}, app.SubmitOptions{})
					if err != nil {
						return
					}
					// And one below it, which the first pass over the tree
					// cannot have seen.
					_, _ = h.App.Submit(ctx, run.SubmitRequest{
						Prompt: "deeper", ParentRunID: submitted.Run.ID, Depth: submitted.Run.Depth + 1,
						CreatedBy: "run:" + string(submitted.Run.ID), CreatedVia: "agent",
					}, app.SubmitOptions{})
				})
			}
		}
		for range 2 {
			race(func() { _, _ = h.App.FireDueDeferred(ctx) })
		}
		race(func() {
			time.Sleep(time.Duration(round*4) * time.Millisecond)
			if _, err := h.App.CancelTree(ctx, root.ID, nil, "test", "api", "", app.Unlimited); err != nil {
				t.Errorf("cancel: %v", err)
			}
		})
		close(start)
		wg.Wait()

		tree, err := h.App.LiveTree(ctx, root.ID, nil, app.Unlimited)
		if err != nil {
			t.Fatal(err)
		}
		if len(tree.Runs) != 0 || len(tree.Deferred) != 0 {
			t.Fatalf("round %d: %d runs and %d deferred runs outlived the cancel", round, len(tree.Runs), len(tree.Deferred))
		}
	}
}

func cancels(commands []clusterv1.Command) map[runv1.ULID]string {
	out := map[runv1.ULID]string{}
	for _, c := range commands {
		if c.Type == clusterv1.CommandCancel {
			out[c.RunID] = c.Reason
		}
	}
	return out
}

func TestARunningDescendantIsToldOnTheNextHeartbeatAndLosesItsToken(t *testing.T) {
	h := newHarness(t)
	p := newProbe(t, h, "tree")
	root := h.Submit()
	h.succeed(root.ID)
	running := h.offspring(root)
	lease := p.LeaseOne()
	if _, problem := p.Ack(running.ID, lease.Epoch); problem != nil {
		t.Fatalf("ack: %+v", problem)
	}
	if _, problem := p.Phase(running.ID, lease.Epoch, 1, runv1.PhaseRunning); problem != nil {
		t.Fatalf("running: %+v", problem)
	}
	token := h.runToken(t, running.ID)

	h.cancelTree(root.ID)
	if got := h.Run(running.ID).Status; got != "Running" {
		t.Errorf("status = %s; a run a cluster holds ends when the cluster says so", got)
	}
	observed := clusterv1.RunObservation{RunID: running.ID, Epoch: lease.Epoch, Attempt: 1, Phase: runv1.PhaseRunning}
	if got := cancels(p.Heartbeat(true, observed).Commands); got[running.ID] != "wrong task" || len(got) != 1 {
		t.Errorf("cancel commands = %v", got)
	}
	if _, err := h.Store.AuthenticateToken(context.Background(), token); err == nil {
		t.Error("the run's own token still works")
	}
}

// A controller retries an infra failure by itself, so a Failed run may be
// between two attempts when its tree is cancelled.
func TestARunBetweenTwoAttemptsIsCancelledWhenTheNextOneStarts(t *testing.T) {
	h := newHarness(t)
	p := newProbe(t, h, "tree-retry")
	admitted := h.Submit()
	lease := p.LeaseOne()
	if _, problem := p.Ack(admitted.ID, lease.Epoch); problem != nil {
		t.Fatalf("ack: %+v", problem)
	}
	finished := time.Now()
	if _, problem := p.Report(clusterv1.RunObservation{
		RunID: admitted.ID, Epoch: lease.Epoch, Attempt: 1, Phase: runv1.PhaseFailed,
		Reason: "Evicted", FailureClass: runv1.FailureInfra, FinishedAt: &finished,
	}); problem != nil {
		t.Fatalf("failed: %+v", problem)
	}

	h.cancelTree(admitted.ID)
	if got := h.Run(admitted.ID); got.Status != "Failed" || got.CancelRequestedAt != nil {
		t.Errorf("after the cancel: %s, cancel requested %v", got.Status, got.CancelRequestedAt)
	}

	second := clusterv1.RunObservation{RunID: admitted.ID, Epoch: lease.Epoch, Attempt: 2, Phase: runv1.PhasePending}
	if got := cancels(p.Heartbeat(true, second).Commands); got[admitted.ID] != "wrong task" {
		t.Errorf("the second attempt was not cancelled: %v", got)
	}
}

func TestAnAgentCancelsOnlyItsOwnTree(t *testing.T) {
	h := newHarness(t)
	root := h.Submit()
	agent, sibling := h.offspring(root), h.offspring(root)
	own := h.offspring(agent)
	grandchild := h.offspring(own)
	token := h.runToken(t, agent.ID)

	for name, id := range map[string]runv1.ULID{"parent": root.ID, "sibling": sibling.ID} {
		if _, isError := h.callTool(t, token, "cancel_run_tree", map[string]any{"run_id": string(id)}); !isError {
			t.Errorf("an agent cancelled the tree of its %s through MCP", name)
		}
		for method, verb := range map[string]string{http.MethodPost: "/cancel-tree", http.MethodGet: "/tree"} {
			if status := h.call(t, token, method, "/api/v1/runs/"+string(id)+verb, nil, nil); status != http.StatusForbidden {
				t.Errorf("%s of its %s over REST = %d, want 403", verb, name, status)
			}
		}
	}

	// A grandchild is not its child, and is in its tree.
	result, isError := h.callTool(t, token, "cancel_run_tree", map[string]any{"run_id": string(grandchild.ID)})
	if isError {
		t.Fatalf("cancel_run_tree of a grandchild: %+v", result)
	}
	if h.Run(grandchild.ID).Status != "Cancelled" || h.Run(own.ID).Status != "Queued" {
		t.Error("cancelling the grandchild's tree reached the wrong runs")
	}
	if _, isError := h.callTool(t, token, "cancel_run_tree", map[string]any{"run_id": string(own.ID)}); isError {
		t.Error("an agent could not cancel the run it started")
	}
	if h.Run(root.ID).Status != "Queued" || h.Run(sibling.ID).Status != "Queued" {
		t.Error("runs outside the agent's tree were cancelled")
	}
}

func TestARoleLimitedTokenCancelsItsPartOfATreeAndIsToldThereIsMore(t *testing.T) {
	h := newHarness(t)
	planner, reviewer, _ := h.twoTeams(t)
	mine := h.offspring(planner, func(r *run.SubmitRequest) { r.Role = "planner" })
	theirs := h.offspring(planner, func(r *run.SubmitRequest) { r.Role = "reviewer" })
	token := h.limitedToken(t, []string{"planner"}, store.ScopeRunsWrite, store.ScopeRunsRead).Secret

	path := func(id runv1.ULID) string { return "/api/v1/runs/" + string(id) + "/cancel-tree" }
	if status := h.call(t, token, http.MethodPost, path(reviewer.ID), nil, nil); status != http.StatusNotFound {
		t.Errorf("the tree of another role's run = %d, want 404", status)
	}
	var answer struct {
		Runs    []map[string]any `json:"runs"`
		Partial bool             `json:"partial"`
	}
	if status := h.call(t, token, http.MethodPost, path(planner.ID), nil, &answer); status != http.StatusAccepted {
		t.Fatalf("cancel-tree = %d", status)
	}
	if len(answer.Runs) != 2 || !answer.Partial {
		t.Errorf("answer = %+v, want two runs and partial", answer)
	}
	if h.Run(mine.ID).Status != "Cancelled" {
		t.Error("a run within the limit is still going")
	}
	if got := h.Run(theirs.ID); got.Status != "Queued" || got.TreeCancelledAt != nil {
		t.Error("a run outside the limit was touched")
	}
}

// The pod's token opens REST as well as MCP, and a plain cancel is held to the
// same runs on both.
func TestAnAgentCancelsOverRESTOnlyItsOwnRunAndTheOnesItStarted(t *testing.T) {
	h := newHarness(t)
	root, stranger := h.Submit(), h.Submit()
	agent, sibling := h.offspring(root), h.offspring(root)
	own := h.offspring(agent)
	grandchild := h.offspring(own)
	token := h.runToken(t, agent.ID)
	path := func(id runv1.ULID) string { return "/api/v1/runs/" + string(id) + "/cancel" }

	for name, id := range map[string]runv1.ULID{
		"parent": root.ID, "sibling": sibling.ID, "stranger": stranger.ID, "grandchild": grandchild.ID,
	} {
		if status := h.call(t, token, http.MethodPost, path(id), nil, nil); status != http.StatusForbidden {
			t.Errorf("cancel of its %s = %d, want 403", name, status)
		}
		if _, isError := h.callTool(t, token, "cancel_run", map[string]any{"run_id": string(id)}); !isError {
			t.Errorf("cancel_run reached its %s", name)
		}
		if got := h.Run(id).Status; got != "Queued" {
			t.Errorf("its %s is %s", name, got)
		}
	}
	// Its child first: cancelling its own run revokes the token.
	for _, id := range []runv1.ULID{own.ID, agent.ID} {
		if status := h.call(t, token, http.MethodPost, path(id), nil, nil); status != http.StatusAccepted {
			t.Errorf("cancel of %s = %d, want 202", id, status)
		}
	}
}

// A retry is an operator's: it pays for a run again, past the limit on children,
// and it lifts the mark of a cancelled tree. No run's own token may ask for one.
func TestAnAgentCannotRetryAnyRun(t *testing.T) {
	h := newHarness(t)
	agent, stranger := h.Submit(), h.Submit()
	child := h.offspring(agent)
	h.endRun(child.ID)
	h.cancelTree(stranger.ID)
	token := h.runToken(t, agent.ID)
	path := func(id runv1.ULID) string { return "/api/v1/runs/" + string(id) + "/retry" }

	for name, r := range map[string]store.Run{"own run": agent, "child": child, "stranger": stranger} {
		before := h.Run(r.ID)
		if status := h.call(t, token, http.MethodPost, path(r.ID), nil, nil); status != http.StatusForbidden {
			t.Errorf("retry of its %s = %d, want 403", name, status)
		}
		if got := h.Run(r.ID); got.Epoch != before.Epoch || got.Status != before.Status {
			t.Errorf("a refused retry changed its %s: %s, epoch %d", name, got.Status, got.Epoch)
		}
	}
	if h.Run(stranger.ID).TreeCancelledAt == nil {
		t.Error("a refused retry lifted the mark of a cancelled tree")
	}

	operator := h.Token(store.ScopeRunsWrite, store.ScopeRunsRead)
	if status := h.call(t, operator, http.MethodPost, path(child.ID), nil, nil); status != http.StatusAccepted {
		t.Errorf("an operator's retry = %d, want 202", status)
	}
}
