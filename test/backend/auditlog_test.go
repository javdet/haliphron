package backend

import (
	"context"
	"testing"
	"time"

	"github.com/automagicops/haliphron/backend/store"
)

// The audit log's months: created ahead of need, dropped whole once they are
// older than the retention, and each drop leaving a record of itself.

func auditPartitionNames(t *testing.T, h *harness) []string {
	t.Helper()
	parts, err := h.Store.AuditPartitions(context.Background())
	if err != nil {
		t.Fatalf("list audit partitions: %v", err)
	}
	names := make([]string, 0, len(parts))
	for _, p := range parts {
		names = append(names, p.Name)
	}
	return names
}

// installedLongAgo replaces the migration's partition, which holds everything
// up to next month, with the partitions stmts create, then has maintenance
// create this month and the two after it.
func installedLongAgo(t *testing.T, h *harness, stmts ...string) {
	t.Helper()
	conn := h.Store.DB()
	var legacy string
	if err := conn.QueryRow(`
		SELECT c.relname FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = 'audit_log'::regclass`).Scan(&legacy); err != nil {
		t.Fatal(err)
	}
	stmts = append([]string{`ALTER TABLE audit_log DETACH PARTITION ` + legacy, `DROP TABLE ` + legacy}, stmts...)
	for _, stmt := range stmts {
		if _, err := conn.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if _, err := h.Store.EnsureAuditPartitions(context.Background(), 2); err != nil {
		t.Fatalf("create this month and the next two: %v", err)
	}
}

func monthName(t time.Time, months int) string {
	m := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, months, 0)
	return "audit_log_" + m.Format("200601")
}

// Freshly migrated, the migration's partition holds this month; maintenance
// adds the two after it, and a second pass changes nothing.
func TestAuditMonthsAreCreatedAheadOfNeedAndOnlyOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	now := time.Now().UTC()

	m, err := h.App.MaintainAuditLog(ctx)
	if err != nil {
		t.Fatalf("maintain: %v", err)
	}
	want := []string{monthName(now, 1), monthName(now, 2)}
	if len(m.Created) != 2 || m.Created[0] != want[0] || m.Created[1] != want[1] {
		t.Fatalf("created %v, want %v", m.Created, want)
	}
	again, err := h.App.MaintainAuditLog(ctx)
	if err != nil || len(again.Created) != 0 || len(again.Dropped) != 0 {
		t.Fatalf("a second pass did %+v (%v), want nothing", again, err)
	}
	names := auditPartitionNames(t, h)
	if len(names) != 3 || names[1] != want[0] || names[2] != want[1] {
		t.Fatalf("partitions are %v, want the migration's and then %v", names, want)
	}

	// Records land in the month they are dated, through the parent.
	if err := h.Store.Audit(ctx, store.AuditEntry{Actor: "test", Action: "test.recorded"}); err != nil {
		t.Fatalf("append a record now: %v", err)
	}
	next := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 1, 3)
	if _, err := h.Store.DB().Exec(`
		INSERT INTO audit_log (id, at, actor, actor_kind, action, subject_kind)
		VALUES ('01JAAAAAAAAAAAAAAAAAAAAAAG', $1, 'test', 'system', 'test.recorded', 'run')`, next); err != nil {
		t.Fatalf("append a record dated next month: %v", err)
	}
	var n int
	if err := h.Store.DB().QueryRow(`SELECT count(*) FROM ` + want[0]).Scan(&n); err != nil || n != 1 {
		t.Fatalf("next month's partition holds %d records (%v), want 1", n, err)
	}
}

// An installation whose oldest months are long past: both spellings of a
// partition are dropped once their whole range is older than the retention,
// the drop is recorded with how many records went, and no retention drops
// nothing.
func TestAuditMonthsOlderThanTheRetentionAreDroppedAndTheDropIsRecorded(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	conn := h.Store.DB()

	// The partitions of an installation that has been up since 2019.
	installedLongAgo(t, h,
		`CREATE TABLE audit_log_until_202001 PARTITION OF audit_log
			FOR VALUES FROM (MINVALUE) TO ('2020-01-01T00:00:00Z')`,
		`CREATE TABLE audit_log_202001 PARTITION OF audit_log
			FOR VALUES FROM ('2020-01-01T00:00:00Z') TO ('2020-02-01T00:00:00Z')`,
		`INSERT INTO audit_log (id, at, actor, actor_kind, action, subject_kind) VALUES
			('01JAAAAAAAAAAAAAAAAAAAAAAH', '2019-06-01T00:00:00Z', 'test', 'system', 'test.recorded', 'run'),
			('01JAAAAAAAAAAAAAAAAAAAAAAJ', '2019-07-01T00:00:00Z', 'test', 'system', 'test.recorded', 'run'),
			('01JAAAAAAAAAAAAAAAAAAAAAAK', '2020-01-15T00:00:00Z', 'test', 'system', 'test.recorded', 'run')`)

	if dropped, busy, err := h.Store.DropExpiredAuditPartitions(ctx, 0); err != nil || len(dropped)+len(busy) != 0 {
		t.Fatalf("a zero retention dropped %v, busy %v (%v)", dropped, busy, err)
	}
	dropped, busy, err := h.Store.DropExpiredAuditPartitions(ctx, 365*24*time.Hour)
	if err != nil || len(busy) != 0 {
		t.Fatalf("drop: busy %v, %v", busy, err)
	}
	if len(dropped) != 2 || dropped[0] != "audit_log_until_202001" || dropped[1] != "audit_log_202001" {
		t.Fatalf("dropped %v, want both 2019's and January 2020's", dropped)
	}
	if names := auditPartitionNames(t, h); len(names) != 3 {
		t.Fatalf("partitions left are %v, want this month and the next two", names)
	}

	rows, err := conn.Query(`
		SELECT subject_id, (payload->>'records')::int FROM audit_log
		WHERE action = $1 ORDER BY subject_id`, store.AuditPartitionDropped)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]int{}
	for rows.Next() {
		var name string
		var n int
		if err := rows.Scan(&name, &n); err != nil {
			t.Fatal(err)
		}
		got[name] = n
	}
	if got["audit_log_until_202001"] != 2 || got["audit_log_202001"] != 1 || len(got) != 2 {
		t.Fatalf("drop records are %v, want 2 records for 2019 and 1 for January 2020", got)
	}
}

// A drop needs ACCESS EXCLUSIVE on audit_log. One that cannot have it within
// its lock timeout — here an append is in flight — gives up, reports the
// partition busy and leaves it for the next pass, rather than holding every
// later append, run admission's included, in a queue behind it.
func TestAnExpiredAuditMonthInUseIsLeftForTheNextPass(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	conn := h.Store.DB()

	installedLongAgo(t, h, `CREATE TABLE audit_log_190001 PARTITION OF audit_log
		FOR VALUES FROM ('1900-01-01T00:00:00Z') TO ('1900-02-01T00:00:00Z')`)
	holder, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	if _, err := holder.Exec(`INSERT INTO audit_log (id, actor, actor_kind, action, subject_kind)
		VALUES ('01JAAAAAAAAAAAAAAAAAAAAAAM', 'test', 'system', 'test.recorded', 'run')`); err != nil {
		t.Fatal(err)
	}

	dropped, busy, err := h.Store.DropExpiredAuditPartitions(ctx, 365*24*time.Hour)
	if err != nil {
		t.Fatalf("drop: %v", err)
	}
	if len(dropped) != 0 || len(busy) != 1 || busy[0] != "audit_log_190001" {
		t.Fatalf("dropped %v, busy %v; want 1900's partition busy", dropped, busy)
	}

	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	dropped, busy, err = h.Store.DropExpiredAuditPartitions(ctx, 365*24*time.Hour)
	if err != nil || len(busy) != 0 || len(dropped) != 1 {
		t.Fatalf("the next pass dropped %v, busy %v (%v)", dropped, busy, err)
	}
}
