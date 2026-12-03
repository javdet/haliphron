package backend

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/metrics"
	"github.com/automagicops/haliphron/backend/store"
)

// Run analytics: the numbers must outlive the run, be counted once, and take
// bounded space.

// aReportedRun ends one run with its report in.
func aReportedRun(t *testing.T, p *probe, h *harness) runv1.ULID {
	t.Helper()
	h.Submit()
	lease := p.LeaseOne()
	_, problem := p.Ack(lease.RunID, lease.Epoch)
	fatalIfProblem(t, "ack", problem)
	for _, phase := range []runv1.Phase{runv1.PhaseRunning, runv1.PhaseSucceeded} {
		_, problem := p.Phase(lease.RunID, lease.Epoch, 1, phase)
		fatalIfProblem(t, string(phase), problem)
	}
	_, problem = p.Complete(lease.RunID, lease.Epoch, 1, completionFor(lease.RunID, 1, "0.250000", ""))
	fatalIfProblem(t, "completion", problem)
	return lease.RunID
}

func (h *harness) collectAnalytics() {
	h.t.Helper()
	if err := h.App.CollectAnalytics(context.Background()); err != nil {
		h.t.Fatalf("collect analytics: %v", err)
	}
}

func (h *harness) count(query string, args ...any) int {
	h.t.Helper()
	var n int
	if err := h.Store.DB().QueryRow(query, args...).Scan(&n); err != nil {
		h.t.Fatalf("%s: %v", query, err)
	}
	return n
}

func (h *harness) exec(query string, args ...any) {
	h.t.Helper()
	if _, err := h.Store.DB().Exec(query, args...); err != nil {
		h.t.Fatalf("%s: %v", query, err)
	}
}

func (h *harness) analyticsRows(id runv1.ULID) int {
	return h.count(`SELECT count(*) FROM run_analytics WHERE run_id = $1`, id)
}

func TestARunsAnalyticsOutliveRetentionButNotAnOperatorsDelete(t *testing.T) {
	h := newHarness(t)
	p := newProbe(t, h, "east")
	ctx := context.Background()
	expired, deleted := aReportedRun(t, p, h), aReportedRun(t, p, h)
	h.collectAnalytics()

	h.exec(`UPDATE runs SET finished_at = now() - interval '2 days' WHERE id = $1`, expired)
	if n, err := h.App.ExpireRuns(ctx, 24*time.Hour); err != nil || n != 1 {
		t.Fatalf("expire: %d, %v", n, err)
	}
	if err := h.App.Delete(ctx, deleted, "op"); err != nil {
		t.Fatal(err)
	}
	h.collectAnalytics()
	if h.analyticsRows(expired) != 1 {
		t.Error("retention took the analytics with the run")
	}
	if h.analyticsRows(deleted) != 0 {
		t.Error("an operator's delete left the analytics behind")
	}
}

func TestAReportThatArrivesLaterUpdatesTheAnalyticsRow(t *testing.T) {
	h := newHarness(t)
	p := newProbe(t, h, "east")
	h.Submit()
	lease := p.LeaseOne()
	_, problem := p.Ack(lease.RunID, lease.Epoch)
	fatalIfProblem(t, "ack", problem)
	_, problem = p.Phase(lease.RunID, lease.Epoch, 1, runv1.PhaseSucceeded)
	fatalIfProblem(t, "phase", problem)
	h.collectAnalytics()
	status := func() (s string) {
		if err := h.Store.DB().QueryRow(`SELECT status FROM run_analytics WHERE run_id = $1`, lease.RunID).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if got := status(); got != "CompletedWithoutResult" {
		t.Fatalf("status before the report = %s", got)
	}
	_, problem = p.Complete(lease.RunID, lease.Epoch, 1, completionFor(lease.RunID, 1, "0.250000", ""))
	fatalIfProblem(t, "completion", problem)
	h.collectAnalytics()
	if got := status(); got != "Succeeded" {
		t.Errorf("status after the report = %s", got)
	}
	if n := h.count(`SELECT num_turns FROM run_analytics WHERE run_id = $1`, lease.RunID); n != 5 {
		t.Errorf("turns = %d, want 5", n)
	}
}

func TestARunThatNeverStartedIsRecorded(t *testing.T) {
	h := newHarness(t)
	r := h.aFinishedRun()
	h.collectAnalytics()
	if h.analyticsRows(r.ID) != 1 {
		t.Error("a run cancelled in the queue has no analytics row")
	}
}

func TestSeveralReplicasCountAnAttemptOnce(t *testing.T) {
	h := newHarness(t)
	p := newProbe(t, h, "east")
	for range 4 {
		aReportedRun(t, p, h)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := h.App.CollectAnalytics(context.Background()); err != nil {
				t.Errorf("collect: %v", err)
			}
		}()
	}
	wg.Wait()
	h.collectAnalytics()
	if n := h.count(`SELECT sum(attempts)::int FROM analytics_totals`); n != 4 {
		t.Errorf("counted %d attempts, want 4", n)
	}
	if n := h.count(`SELECT count(*) FROM run_analytics`); n != 4 {
		t.Errorf("%d analytics rows, want 4", n)
	}
}

func TestAnAttemptWithoutAReportWaitsBeforeItIsCounted(t *testing.T) {
	h := newHarness(t)
	p := newProbe(t, h, "east")
	h.Submit()
	lease := p.LeaseOne()
	_, problem := p.Ack(lease.RunID, lease.Epoch)
	fatalIfProblem(t, "ack", problem)
	_, problem = p.Phase(lease.RunID, lease.Epoch, 1, runv1.PhaseFailed)
	fatalIfProblem(t, "phase", problem)

	h.collectAnalytics()
	if n := h.count(`SELECT count(*) FROM analytics_totals`); n != 0 {
		t.Fatal("counted before its report had time to arrive")
	}
	h.exec(`UPDATE run_attempts SET finished_at = now() - interval '11 minutes'`)
	h.collectAnalytics()
	if n := h.count(`SELECT attempts::int FROM analytics_totals WHERE status = 'CompletedWithoutResult'`); n != 1 {
		t.Errorf("counted %d, want 1", n)
	}
}

func TestTurnsAreSummedOverARunsAttemptsLikeTokens(t *testing.T) {
	h := newHarness(t)
	p := newProbe(t, h, "east")
	h.Submit()
	lease := p.LeaseOne()
	_, problem := p.Ack(lease.RunID, lease.Epoch)
	fatalIfProblem(t, "ack", problem)
	for attempt := int32(1); attempt <= 2; attempt++ {
		_, problem = p.Phase(lease.RunID, lease.Epoch, attempt, runv1.PhaseRunning)
		fatalIfProblem(t, "running", problem)
		_, problem = p.Complete(lease.RunID, lease.Epoch, attempt,
			completionFor(lease.RunID, attempt, "0.100000", ""))
		fatalIfProblem(t, "completion", problem)
	}
	if n := h.count(`SELECT num_turns FROM runs WHERE id = $1`, lease.RunID); n != 10 {
		t.Errorf("turns = %d, want 10", n)
	}
}

func TestOldAnalyticsAreDroppedByWeekAndDoNotComeBack(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	old, recent := h.aFinishedRun(), h.aFinishedRun()
	h.exec(`UPDATE runs SET created_at = now() - interval '60 days' WHERE id = $1`, old.ID)
	h.collectAnalytics()
	if n := h.count(`SELECT count(*) FROM pg_inherits WHERE inhparent = 'run_analytics'::regclass`); n != 2 {
		t.Fatalf("%d partitions, want 2", n)
	}

	dropped, err := h.Store.DropAnalyticsPartitions(ctx, 90*24*time.Hour, 0)
	if err != nil || len(dropped) != 0 {
		t.Fatalf("a retention longer than the age dropped %v, %v", dropped, err)
	}
	// One byte is less than any week, so everything but the newest goes.
	dropped, err = h.Store.DropAnalyticsPartitions(ctx, 0, 1)
	if err != nil || len(dropped) != 1 {
		t.Fatalf("the size limit dropped %v, %v", dropped, err)
	}
	h.collectAnalytics()
	if h.analyticsRows(old.ID) != 0 {
		t.Error("a dropped run was copied back")
	}
	if h.analyticsRows(recent.ID) != 1 {
		t.Error("the newest week was dropped")
	}
	if dropped, err = h.Store.DropAnalyticsPartitions(ctx, 0, 0); err != nil || len(dropped) != 0 {
		t.Errorf("no retention and no limit dropped %v, %v", dropped, err)
	}
}

func TestTheRetentionDropsExpiredWeeks(t *testing.T) {
	h := newHarness(t)
	old := h.aFinishedRun()
	h.exec(`UPDATE runs SET created_at = now() - interval '100 days' WHERE id = $1`, old.ID)
	h.collectAnalytics()
	dropped, err := h.Store.DropAnalyticsPartitions(context.Background(), 90*24*time.Hour, 0)
	if err != nil || len(dropped) != 1 {
		t.Fatalf("dropped %v, %v", dropped, err)
	}
}

func TestABrokenAnalyticsTableDoesNotAffectARun(t *testing.T) {
	h := newHarness(t)
	p := newProbe(t, h, "east")
	h.exec(`ALTER TABLE run_analytics RENAME TO broken`)
	id := aReportedRun(t, p, h)
	if err := h.App.CollectAnalytics(context.Background()); err == nil {
		t.Error("the failure was not reported")
	}
	if got := h.Run(id); got.Status != "Succeeded" {
		t.Errorf("status = %s", got.Status)
	}
	if n := h.count(`SELECT count(*) FROM analytics_totals`); n != 1 {
		t.Error("one half failing stopped the other")
	}
}

func TestTheRoleStatisticsAndTheMetricsShowTheSpend(t *testing.T) {
	h := newHarness(t)
	p := newProbe(t, h, "east")
	aReportedRun(t, p, h)
	h.collectAnalytics()

	var body struct {
		Roles []struct {
			Role   *string          `json:"role"`
			Runs   int64            `json:"runs"`
			Cost   string           `json:"cost_usd"`
			Turns  int64            `json:"turns"`
			Counts map[string]int64 `json:"counts"`
		} `json:"roles"`
	}
	if code := h.call(t, h.Token(store.ScopeRunsRead), http.MethodGet, "/api/v1/stats/roles", nil, &body); code != 200 {
		t.Fatalf("stats: %d", code)
	}
	if len(body.Roles) != 1 || body.Roles[0].Runs != 1 || body.Roles[0].Cost != "0.250000" ||
		body.Roles[0].Turns != 5 || body.Roles[0].Counts["Succeeded"] != 1 {
		t.Errorf("roles = %+v", body.Roles)
	}

	srv := httptest.NewServer(metrics.Handler(h.App, nil))
	defer srv.Close()
	resp, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	for _, want := range []string{
		`haliphron_agent_attempts_total{agent="claude-code",cluster="east",`,
		`status="Succeeded"} 1`,
		`type="input"} 1200`,
		`haliphron_agent_duration_seconds_bucket{agent="claude-code",role="",le="30"} 0`,
		`haliphron_agent_duration_seconds_bucket{agent="claude-code",role="",le="60"} 1`,
		`haliphron_analytics_lag_seconds 0`,
		`haliphron_analytics_partitions 1`,
		`haliphron_stats_up 1`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("scrape lacks %s", want)
		}
	}
	if !strings.Contains(string(raw), "haliphron_agent_cost_usd_total{") {
		t.Error("scrape lacks the cost")
	}
}

func TestTheAnalyticsSettingsAreValidatedAndNeedAdminToChange(t *testing.T) {
	h := newHarness(t)
	const path = "/api/v1/analytics-settings"
	admin, reader := h.Token(store.ScopeAdmin), h.Token(store.ScopeRunsRead)
	var got struct {
		Retention int64  `json:"retention_seconds"`
		MaxBytes  int64  `json:"max_bytes"`
		Source    string `json:"source"`
	}
	if code := h.call(t, reader, http.MethodGet, path, nil, &got); code != 200 {
		t.Fatalf("get: %d", code)
	}
	if got.Retention != 180*86400 || got.MaxBytes != 20<<30 || got.Source != "default" {
		t.Errorf("defaults = %+v", got)
	}
	ok := map[string]any{"retention_seconds": 30 * 86400, "max_bytes": 0}
	if code := h.call(t, reader, http.MethodPut, path, ok, nil); code != http.StatusForbidden {
		t.Errorf("put as reader: %d", code)
	}
	for _, bad := range []map[string]any{
		{}, {"retention_seconds": 60, "max_bytes": 0}, {"retention_seconds": 0, "max_bytes": 5},
		{"retention_seconds": -1, "max_bytes": 0}, {"retention_seconds": 0},
		{"retention_seconds": int64(9223372036854775807), "max_bytes": 0},
	} {
		if code := h.call(t, admin, http.MethodPut, path, bad, nil); code != http.StatusUnprocessableEntity {
			t.Errorf("put %v: %d", bad, code)
		}
	}
	if code := h.call(t, admin, http.MethodPut, path, ok, &got); code != 200 || got.Source != "database" || got.Retention != 30*86400 {
		t.Errorf("put: %d %+v", code, got)
	}
}
