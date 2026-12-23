package backend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/store"
	"github.com/automagicops/haliphron/fake/controller"
)

// Run progress: the line in which a run says what it is doing now, and the
// places it is shown — one edited post in the thread for a run from chat, and
// the reads of a run for everyone.

func (h *harness) report(t *testing.T, r store.Run, message string) {
	t.Helper()
	if _, err := h.App.ReportProgress(context.Background(), &r, message); err != nil {
		t.Fatalf("report progress of %s: %v", r.ID, err)
	}
}

// progressPass is one pass over the status lines, with the pause between two
// edits already over.
func (h *harness) progressPass(t *testing.T, r *chatReplica) int {
	t.Helper()
	if _, err := h.Store.DB().Exec(`UPDATE chat_triggers SET next_progress_at = now()`); err != nil {
		t.Fatal(err)
	}
	n, err := r.Chat.DeliverProgress(context.Background())
	if err != nil {
		t.Fatalf("deliver progress: %v", err)
	}
	return n
}

func (h *harness) chatRun(t *testing.T, r *chatReplica, m app.ChatMessage) store.Run {
	t.Helper()
	if outcome, err := r.Chat.Handle(context.Background(), m); err != nil || outcome != app.ChatStarted {
		t.Fatalf("handle: %v %v", outcome, err)
	}
	return h.runs(t)[0]
}

func TestARunsProgressIsOnePostInTheThreadEditedAsItReports(t *testing.T) {
	h := newHarness(t)
	h.chatRole(t)
	f := newFakeMattermost(t)
	r := h.chatReplica(t, f)
	c := newController(t, h)
	f.Seed(mmPost{ID: "post0000000000000000000001", ChannelID: mmChannel, UserID: "user-alice", Message: "fix it"})
	run := h.chatRun(t, r, mention("post0000000000000000000001", "fix it"))

	if n := h.progressPass(t, r); n != 0 {
		t.Fatalf("%d posts before the run said anything", n)
	}
	h.report(t, run, "reading the code")
	h.report(t, run, "writing the fix,\n  tests are next @channel")
	if n := h.progressPass(t, r); n != 1 {
		t.Fatalf("the first report made %d posts, want 1", n)
	}
	posts := f.postsOfKind(app.ChatPostProgress)
	if len(posts) != 1 || posts[0].RootID != "post0000000000000000000001" {
		t.Fatalf("progress posts: %+v", posts)
	}
	if got := posts[0].Message; strings.Contains(got, "@channel") || strings.Contains(got, "\n") ||
		!strings.HasPrefix(got, "writing the fix, tests are next") {
		t.Errorf("the status post reads %q", got)
	}

	h.report(t, run, "tests pass")
	if n, err := r.Chat.DeliverProgress(context.Background()); err != nil || n != 0 {
		t.Errorf("the post was edited again inside the pause: %d %v", n, err)
	}
	h.progressPass(t, r)
	posts = f.postsOfKind(app.ChatPostProgress)
	if len(posts) != 1 || posts[0].Message != "tests pass" {
		t.Fatalf("after another report: %+v", posts)
	}
	if n := h.progressPass(t, r); n != 0 {
		t.Errorf("a report already shown was shown again")
	}

	// The answer is a post of its own: an edit notifies nobody.
	h.report(t, run, "too late to matter")
	h.finish(t, c, run.ID, controller.Outcome{ExitCode: runv1.ExitSuccess, Summary: "fixed"})
	if n := h.progressPass(t, r); n != 0 {
		t.Errorf("a run that ended still showed progress")
	}
	r.Deliver(t)
	if got := f.postsOfKind(app.ChatPostResult); len(got) != 1 || got[0].Message != "fixed" {
		t.Errorf("answers: %+v", got)
	}

	// The next message in the thread quotes the answer, not the status line.
	h.chatRun(t, r, func() app.ChatMessage {
		m := mention("post0000000000000000000002", "and the docs?")
		m.RootID = "post0000000000000000000001"
		return m
	}())
	for _, next := range h.runs(t) {
		if next.ID == run.ID {
			continue
		}
		if p := h.prompt(t, next.ID); strings.Contains(p, "tests pass") || !strings.Contains(p, "fixed") {
			t.Errorf("the next prompt is %q", p)
		}
	}
}

func TestAStatusPostThatWasDeletedIsReplacedOnlyByANewReport(t *testing.T) {
	h := newHarness(t)
	h.chatRole(t)
	f := newFakeMattermost(t)
	r := h.chatReplica(t, f)
	run := h.chatRun(t, r, mention("post0000000000000000000001", "fix it"))
	h.report(t, run, "one")
	h.progressPass(t, r)
	f.mu.Lock()
	delete(f.posts, f.botPosts[0].ID)
	f.mu.Unlock()

	h.report(t, run, "two")
	if n := h.progressPass(t, r); n != 0 {
		t.Fatalf("an edit of a deleted post counted as shown")
	}
	if n := h.progressPass(t, r); n != 0 {
		t.Fatalf("the refused report was tried again")
	}
	h.report(t, run, "three")
	h.progressPass(t, r)
	if posts := f.postsOfKind(app.ChatPostProgress); len(posts) != 2 || posts[1].Message != "three" {
		t.Errorf("progress posts: %+v", posts)
	}
}

func TestAStatusPostTheServerCouldNotTakeIsRetried(t *testing.T) {
	h := newHarness(t)
	h.chatRole(t)
	f := newFakeMattermost(t)
	r := h.chatReplica(t, f)
	run := h.chatRun(t, r, mention("post0000000000000000000001", "fix it"))
	h.report(t, run, "one")
	f.mu.Lock()
	f.failPosts, f.failCount = http.StatusBadGateway, 1
	f.mu.Unlock()
	if n := h.progressPass(t, r); n != 0 {
		t.Fatalf("a failed post counted as shown")
	}
	if n := h.progressPass(t, r); n != 1 {
		t.Errorf("the report was not tried again")
	}
}

func TestAChildRunShowsItsOwnProgressInItsParentsThread(t *testing.T) {
	h := newHarness(t)
	h.chatRole(t)
	f := newFakeMattermost(t)
	r := h.chatReplica(t, f)
	parent := h.chatRun(t, r, mention("post0000000000000000000001", "fix it"))
	h.report(t, h.child(parent), "the child is at work")
	h.progressPass(t, r)
	if posts := f.postsOfKind(app.ChatPostProgress); len(posts) != 1 ||
		posts[0].RootID != "post0000000000000000000001" || posts[0].Message != "the child is at work" {
		t.Errorf("progress posts: %+v", posts)
	}
}

func TestProgressReportedOverMCPIsInWhatReadersOfTheRunGet(t *testing.T) {
	h := newHarness(t)
	run := h.Submit()
	own, operator := h.runToken(t, run.ID), h.Token(store.ScopeRunsRead, store.ScopeRunsWrite)

	if !h.toolNames(t, own)["report_progress"] {
		t.Error("a run is not offered report_progress")
	}
	if h.toolNames(t, operator)["report_progress"] {
		t.Error("an operator is offered report_progress")
	}
	if text, _, isError := h.toolText(t, operator, "report_progress", map[string]any{"message": "x"}); !isError {
		t.Errorf("an operator reported progress: %s", text)
	}
	if text, _, isError := h.toolText(t, own, "report_progress", map[string]any{"message": "building"}); isError {
		t.Fatalf("report_progress: %s", text)
	}
	text, view, _ := h.toolText(t, operator, "get_run_result", map[string]any{"run_id": string(run.ID)})
	if !strings.Contains(text, "building") {
		t.Errorf("get_run_result says %q", text)
	}
	progress, _ := view["progress"].(map[string]any)
	if progress["message"] != "building" || progress["reported_at"] == nil {
		t.Errorf("structured progress: %+v", view["progress"])
	}
	var got map[string]json.RawMessage
	h.call(t, operator, http.MethodGet, "/api/v1/runs/"+string(run.ID), nil, &got)
	if !strings.Contains(string(got["progress"]), "building") {
		t.Errorf("REST progress: %s", got["progress"])
	}
}

func TestASessionReadShowsTheProgressOfATurnStillUnderWay(t *testing.T) {
	h := newHarness(t)
	_, lease := startSession(t, h)
	run := h.Run(lease.RunID)
	h.report(t, run, "halfway there")
	text, view, isError := h.toolText(t, h.Token(store.ScopeRunsRead), "get_messages",
		map[string]any{"run_id": string(run.ID)})
	if isError || !strings.Contains(text, "halfway there") {
		t.Errorf("get_messages says %q", text)
	}
	if progress, _ := view["progress"].(map[string]any); progress["message"] != "halfway there" {
		t.Errorf("structured progress: %+v", view["progress"])
	}
}

func TestAProgressReportThatIsNotOneShortLineIsRefused(t *testing.T) {
	h := newHarness(t)
	run := h.Submit()
	own := h.runToken(t, run.ID)
	for _, message := range []string{"", " \n ", strings.Repeat("я", app.MaxProgressRunes+1), "a\x00b", "a\x1b[31mb"} {
		if text, _, isError := h.toolText(t, own, "report_progress", map[string]any{"message": message}); !isError {
			t.Errorf("%q was taken: %s", message, text)
		}
	}
	h.report(t, run, strings.Repeat("я", app.MaxProgressRunes))

	h.endRun(run.ID)
	if _, err := h.App.ReportProgress(context.Background(), &run, "late"); !errors.Is(err, store.ErrRunTerminal) {
		t.Errorf("a run that ended reported progress: %v", err)
	}
}
