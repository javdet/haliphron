package store

import (
	"testing"
)

// tracker_triggers and tracker_deliveries: an issue tracker's rule that starts
// runs, and the log its limits are counted from. The check itself is a
// statement in backend/store and is exercised by test/backend.

func TestATrackerTriggerBoundsItsLimitsAndKnowsItsTracker(t *testing.T) {
	t.Parallel()
	conn := newDB(t)
	insert := func(name, kind string) (string, error) {
		id := newULID(t)
		_, err := conn.Exec(`
			INSERT INTO tracker_triggers (id, kind, name, site_url, run, token_sha256, created_by, updated_by)
			VALUES ($1, $2, $3::text, 'https://acme.atlassian.net', '{}', sha256(convert_to($3::text, 'UTF8')), 'test', 'test')`,
			id, kind, name)
		return id, err
	}
	id, err := insert("shop", "jira")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := insert("shop", "jira"); err == nil {
		t.Error("two triggers share a name")
	}
	if _, err := insert("other", "linear"); err == nil {
		t.Error("a trigger of an unknown tracker was accepted")
	}

	var cooldown, day, hour, live int
	if err := conn.QueryRow(`SELECT cooldown_seconds, max_runs_per_issue_per_day, max_runs_per_hour, max_live_runs
		FROM tracker_triggers WHERE id = $1`, id).Scan(&cooldown, &day, &hour, &live); err != nil {
		t.Fatal(err)
	}
	if cooldown != 120 || day != 10 || hour != 20 || live != 5 {
		t.Errorf("defaults: %d, %d, %d, %d; want 120, 10, 20, 5", cooldown, day, hour, live)
	}
	for _, bad := range []string{"cooldown_seconds = -1", "cooldown_seconds = 86401",
		"max_runs_per_issue_per_day = 0", "max_runs_per_hour = 0", "max_live_runs = 0", "max_live_runs = 1001"} {
		if _, err := conn.Exec(`UPDATE tracker_triggers SET `+bad+` WHERE id = $1`, id); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}

func TestATrackersRunsOutliveItAndItsLogOutlivesTheRuns(t *testing.T) {
	t.Parallel()
	conn := newDB(t)
	f := seed(t, conn)
	id := newULID(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`INSERT INTO tracker_triggers (id, kind, name, site_url, run, token_sha256, created_by, updated_by, last_run_id)
		VALUES ($1, 'jira', 'shop', 'https://acme.atlassian.net', '{}', sha256('x'::bytea), 'test', 'test', $2)`, id, f.runID)
	exec(`INSERT INTO tracker_deliveries (id, trigger_id, issue_key, outcome, run_id) VALUES ($1, $2, 'DO-1', 'submitted', $3)`,
		newULID(t), id, f.runID)
	if _, err := conn.Exec(`INSERT INTO tracker_deliveries (id, trigger_id, issue_key, outcome, run_id)
		VALUES ($1, $2, 'DO-1', 'skipped', $3)`, newULID(t), id, f.runID); err == nil {
		t.Error("a skipped delivery carries a run")
	}

	// Terminal first: the unlink is an UPDATE runs_guard sees.
	exec(`UPDATE runs SET tracker_trigger_id = $2, tracker_issue_key = 'DO-1', created_via = 'jira',
		status = 'Succeeded', observed_phase = 'Succeeded' WHERE id = $1`, f.runID, id)
	second := newULID(t)
	exec(`INSERT INTO tracker_triggers (id, kind, name, site_url, run, token_sha256, created_by, updated_by)
		VALUES ($1, 'jira', 'second', 'https://acme.atlassian.net', '{}', sha256('y'::bytea), 'test', 'test')`, second)
	exec(`UPDATE runs SET tracker_trigger_id = $2 WHERE id = $1`, f.runID, second)
	exec(`DELETE FROM tracker_triggers WHERE id = $1`, second)
	var unlinked bool
	if err := conn.QueryRow(`SELECT tracker_trigger_id IS NULL AND tracker_issue_key = 'DO-1' FROM runs WHERE id = $1`, f.runID).
		Scan(&unlinked); err != nil || !unlinked {
		t.Errorf("the run lost its issue or kept a deleted trigger: %t, %v", unlinked, err)
	}

	exec(`DELETE FROM run_attempts WHERE run_id = $1`, f.runID)
	exec(`DELETE FROM runs WHERE id = $1`, f.runID)
	var kept int
	if err := conn.QueryRow(`SELECT count(*) FROM tracker_deliveries d JOIN tracker_triggers t ON t.id = d.trigger_id
		WHERE d.outcome = 'submitted' AND d.run_id IS NULL AND t.last_run_id IS NULL`).Scan(&kept); err != nil || kept != 1 {
		t.Errorf("deleting the run left %d records of it, %v; the limits need the one", kept, err)
	}
}
