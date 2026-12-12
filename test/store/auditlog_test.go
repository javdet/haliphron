package store

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/automagicops/haliphron/db"
)

// audit_log, partitioned by month (0030): the claims of the migration itself.
// Creating and dropping months is backend/store/auditlog.go's, and is tested
// against it in test/backend.

func appendAuditAt(t *testing.T, conn *sql.DB, id string, at time.Time) {
	t.Helper()
	if _, err := conn.Exec(`
		INSERT INTO audit_log (id, at, actor, actor_kind, action, subject_kind)
		VALUES ($1, $2, 'test', 'system', 'test.recorded', 'run')`, id, at); err != nil {
		t.Fatalf("append audit record %s: %v", id, err)
	}
}

// relfilenode is the file a relation's data lives in. A table that is copied
// or rewritten, or an index that is rebuilt, gets a new one.
func relfilenode(t *testing.T, conn *sql.DB, name string) int64 {
	t.Helper()
	var n int64
	if err := conn.QueryRow(`SELECT relfilenode FROM pg_class WHERE relname = $1`, name).Scan(&n); err != nil {
		t.Fatalf("relfilenode of %s: %v", name, err)
	}
	return n
}

// The records already there become one partition, in the very files they were
// in: nothing copied, no index rebuilt, every record still read through
// audit_log, and still impossible to edit.
func TestPartitioningTheAuditLogKeepsEveryRecordWhereItWas(t *testing.T) {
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
		if v < 30 {
			break
		}
		if err := db.Down(ctx, conn); err != nil {
			t.Fatalf("roll back %d: %v", v, err)
		}
	}
	now := time.Now().UTC()
	appendAuditAt(t, conn, "01JAAAAAAAAAAAAAAAAAAAAAAA", time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC))
	appendAuditAt(t, conn, "01JAAAAAAAAAAAAAAAAAAAAAAB", now)
	// A clock running ahead of the database's: the partition's bound is past
	// the newest record, whatever now() says.
	ahead := now.AddDate(0, 2, 0)
	appendAuditAt(t, conn, "01JAAAAAAAAAAAAAAAAAAAAAAC", ahead)
	table := relfilenode(t, conn, "audit_log")
	pkey := relfilenode(t, conn, "audit_log_pkey")
	byRun := relfilenode(t, conn, "audit_log_run")

	if err := db.Migrate(ctx, conn); err != nil {
		t.Fatalf("migrate 0030 over existing records: %v", err)
	}

	bound := time.Date(ahead.Year(), ahead.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 1, 0)
	legacy := "audit_log_until_" + bound.Format("200601")
	var parts []string
	rows, err := conn.Query(`
		SELECT c.relname FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = 'audit_log'::regclass`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		parts = append(parts, name)
	}
	rows.Close()
	if len(parts) != 1 || parts[0] != legacy {
		t.Fatalf("partitions after the migration are %v, want [%s]", parts, legacy)
	}
	if got := relfilenode(t, conn, legacy); got != table {
		t.Errorf("the records were copied: the partition is in file %d, the table was in %d", got, table)
	}
	if got := relfilenode(t, conn, legacy+"_pkey"); got != pkey {
		t.Errorf("the primary key was rebuilt: file %d, was %d", got, pkey)
	}
	if got := relfilenode(t, conn, legacy+"_run"); got != byRun {
		t.Errorf("the run index was rebuilt: file %d, was %d", got, byRun)
	}

	var n int
	if err := conn.QueryRow(`SELECT count(*) FROM audit_log`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("audit_log reads %d records (%v), want 3", n, err)
	}
	if _, err := conn.Exec(`UPDATE audit_log SET actor = 'someone else'`); err == nil ||
		!strings.Contains(err.Error(), "append-only") {
		t.Errorf("an existing record was edited after the migration: %v", err)
	}
	// The migration's partition still takes this month's records.
	appendAuditAt(t, conn, "01JAAAAAAAAAAAAAAAAAAAAAAD", time.Now())
}

// A month created after the migration inherits the parent's rule.
func TestEveryAuditMonthIsAppendOnly(t *testing.T) {
	t.Parallel()
	conn := newDB(t)
	if _, err := conn.Exec(`CREATE TABLE audit_log_210001 PARTITION OF audit_log
		FOR VALUES FROM ('2100-01-01T00:00:00Z') TO ('2100-02-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	appendAuditAt(t, conn, "01JAAAAAAAAAAAAAAAAAAAAAAE", time.Date(2100, 1, 2, 0, 0, 0, 0, time.UTC))
	if _, err := conn.Exec(`UPDATE audit_log SET actor = 'x' WHERE at >= '2100-01-01'`); err == nil ||
		!strings.Contains(err.Error(), "append-only") {
		t.Errorf("a record in a later month was edited: %v", err)
	}
}

// Nothing is written into a month no partition holds: maintenance makes the
// months ahead, and a write past them fails rather than landing somewhere a
// later partition could not be attached over.
func TestAnAuditRecordWithNoMonthForItIsRefused(t *testing.T) {
	t.Parallel()
	conn := newDB(t)
	if _, err := conn.Exec(`
		INSERT INTO audit_log (id, at, actor, actor_kind, action, subject_kind)
		VALUES ('01JAAAAAAAAAAAAAAAAAAAAAAF', '2200-01-01T00:00:00Z', 'test', 'system', 'test.recorded', 'run')`); err == nil {
		t.Fatal("a record was stored with no partition for its month")
	}
}
