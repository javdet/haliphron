package store

import (
	"context"
	"testing"

	"github.com/automagicops/haliphron/db"
)

// Migration 0033 drops the entrypoint's own pull requests: the phases commit,
// push and pr leave every checkpoint, in order, before runtime_phase stops
// accepting them, and a stored template loses target_branch and create_pr.
// Applied over rows written by the release before it.
func TestDroppingAutoPullRequestsKeepsWhatCameBefore(t *testing.T) {
	t.Parallel()
	conn := newEmptyDB(t)
	ctx := context.Background()

	if err := db.Migrate(ctx, conn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	for {
		v, err := db.Version(ctx, conn)
		if err != nil {
			t.Fatal(err)
		}
		if v < 33 {
			break
		}
		if err := db.Down(ctx, conn); err != nil {
			t.Fatalf("roll back %d: %v", v, err)
		}
	}

	fx := seed(t, conn)
	mustExec(t, conn, `UPDATE runs SET pr_url = 'https://github.com/acme/app/pull/1', pushed = true,
	                    target_branch = 'haliphron/run-x' WHERE id = $1`, fx.runID)
	mustExec(t, conn, `
		INSERT INTO run_attempts (run_id, lease_epoch, attempt, cluster_id, completed_phases)
		VALUES ($1, 1, 1, $2, '{init,run,persist,commit,push,pr,finalize}'::text[]::runtime_phase[])`,
		fx.runID, fx.clusterID)
	schedule := newULID(t)
	mustExec(t, conn, `
		INSERT INTO schedules (id, name, cron, run, next_run_at, created_by, updated_by)
		VALUES ($1, 'nightly', '0 3 * * *',
		        '{"prompt": "x", "target_branch": "fix", "create_pr": true, "base_branch": "main"}',
		        now() + interval '1 hour', 'test', 'test')`, schedule)

	if err := db.Migrate(ctx, conn); err != nil {
		t.Fatalf("migrate 0033 over existing rows: %v", err)
	}

	var phases string
	mustQuery(t, conn, `SELECT array_to_string(completed_phases, ',') FROM run_attempts WHERE run_id = $1`,
		fx.runID).Scan(&phases)
	if phases != "init,run,persist,finalize" {
		t.Errorf("the checkpoint is %q, want the other phases in their order", phases)
	}
	if _, err := conn.Exec(`SELECT 'commit'::runtime_phase`); err == nil {
		t.Error("runtime_phase still accepts commit")
	}

	var template string
	mustQuery(t, conn, `SELECT run::text FROM schedules WHERE id = $1`, schedule).Scan(&template)
	if template != `{"prompt": "x", "base_branch": "main"}` {
		t.Errorf("the template is %s, want it without target_branch and create_pr", template)
	}

	var n int
	mustQuery(t, conn, `SELECT count(*) FROM information_schema.columns
	                    WHERE table_name IN ('runs', 'run_analytics')
	                      AND column_name IN ('pr_url', 'pushed', 'target_branch', 'extra_repo_results')`).Scan(&n)
	if n != 0 {
		t.Errorf("%d result columns of the removed phases are still there", n)
	}
}
