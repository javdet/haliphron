package store

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"sort"
	"time"
)

// Partitions of the audit log (0030_audit_log_partitions.sql).
//
// One partition per UTC month, created ahead of need and dropped whole once
// every record in it is older than the retention: a DELETE would leave the
// table at its peak size, a DROP gives the space back. The same rules as the
// note partitions, for the same reasons: a month is created standalone and
// ATTACHed, which blocks neither reads nor writes, and every create and drop
// takes one advisory lock, rechecks the catalogue under it and waits at most
// auditPartitionLockTimeout for its table lock.
//
// Unlike a missing note partition, a missing month is not recovered by the
// writer. An audit record is appended inside the transaction of the change it
// records — InsertRun's among them — and a failed INSERT has already aborted
// that transaction. So months are created auditPartitionsAhead in advance, by
// every replica at startup and by the maintenance loop after, and a month
// cannot be missing unless maintenance has failed for that long.

// auditPartitionKey is the advisory lock every audit partition create and
// drop takes. Distinct from the note and analytics keys: the three are
// maintained independently and must not wait for one another.
const auditPartitionKey int64 = 7318604251938406159

// auditPartitionLockTimeout bounds how long partition DDL waits for its table
// lock. Dropping a partition takes ACCESS EXCLUSIVE on audit_log, and while it
// waits, every later INSERT into audit_log queues behind it — run admission
// included — so the wait is short and a drop that cannot get its lock is left
// for the next pass.
const auditPartitionLockTimeout = "2s"

// AuditPartitionDropped is the record a dropped month leaves behind, so that
// the log says what it no longer holds.
const AuditPartitionDropped = "audit_log.partition_dropped"

// AuditPartition is one attached partition of audit_log.
type AuditPartition struct {
	Name string
	// From is the first instant it holds, zero for the partition the
	// migration made of the table as it was, which holds everything before
	// Until.
	From  time.Time
	Until time.Time
	Bytes int64
}

// Holds reports whether the partition's range contains t.
func (p AuditPartition) Holds(t time.Time) bool {
	return (p.From.IsZero() || !t.Before(p.From)) && t.Before(p.Until)
}

// auditPartitionName is the one spelling of a month's partition. Its bounds
// are derived from the name, so nothing but this function produces one.
func auditPartitionName(month time.Time) string {
	return "audit_log_" + month.UTC().Format("200601")
}

// auditPartitionPattern matches both spellings: a month, and the migration's
// audit_log_until_YYYYMM, whose month is its exclusive upper bound.
var auditPartitionPattern = regexp.MustCompile(`^audit_log_(until_)?([0-9]{6})$`)

// AuditPartitions lists the attached partitions of audit_log, oldest first,
// with the space each takes. A partition attached by hand under another name
// is not listed, and so is never dropped.
func (s *Store) AuditPartitions(ctx context.Context) ([]AuditPartition, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.relname, pg_total_relation_size(c.oid)
		FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = 'audit_log'::regclass`)
	if err != nil {
		return nil, fmt.Errorf("store: list audit partitions: %w", err)
	}
	defer rows.Close()

	var out []AuditPartition
	for rows.Next() {
		var p AuditPartition
		if err := rows.Scan(&p.Name, &p.Bytes); err != nil {
			return nil, fmt.Errorf("store: scan an audit partition: %w", err)
		}
		m := auditPartitionPattern.FindStringSubmatch(p.Name)
		if m == nil {
			continue
		}
		month, err := time.Parse("200601", m[2])
		if err != nil {
			continue
		}
		if m[1] == "" {
			p.From, p.Until = month, month.AddDate(0, 1, 0)
		} else {
			p.Until = month
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list audit partitions: %w", err)
	}
	// By upper bound, not by name: the migration's partition sorts after
	// every month by name and ends before all of them.
	sort.Slice(out, func(i, j int) bool { return out[i].Until.Before(out[j].Until) })
	return out, nil
}

// EnsureAuditPartitions creates every month from the current one, by the
// database's clock, to ahead months after it that no attached partition holds
// yet, and returns the names it created. When none is missing it issues no
// DDL at all.
func (s *Store) EnsureAuditPartitions(ctx context.Context, ahead int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT (date_trunc('month', now() AT TIME ZONE 'UTC') + make_interval(months => g))
		       AT TIME ZONE 'UTC'
		FROM generate_series(0, $1) AS g`, ahead)
	if err != nil {
		return nil, fmt.Errorf("store: plan audit partitions: %w", err)
	}
	var months []time.Time
	for rows.Next() {
		var m time.Time
		if err := rows.Scan(&m); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: plan audit partitions: %w", err)
		}
		months = append(months, m.UTC())
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: plan audit partitions: %w", err)
	}

	existing, err := s.AuditPartitions(ctx)
	if err != nil {
		return nil, err
	}
	var created []string
	for _, month := range months {
		if heldBy(existing, month) {
			continue
		}
		made, err := s.createAuditPartition(ctx, month)
		if err != nil {
			return created, err
		}
		if made {
			created = append(created, auditPartitionName(month))
		}
	}
	return created, nil
}

func heldBy(ps []AuditPartition, t time.Time) bool {
	for _, p := range ps {
		if p.Holds(t) {
			return true
		}
	}
	return false
}

// createAuditPartition creates and attaches one month, unless another replica
// did so first. It reports whether this call created it.
func (s *Store) createAuditPartition(ctx context.Context, month time.Time) (bool, error) {
	name := auditPartitionName(month)
	from := month.UTC().Format(time.RFC3339)
	to := month.UTC().AddDate(0, 1, 0).Format(time.RFC3339)

	var made bool
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if err := lockAuditPartitions(ctx, tx); err != nil {
			return err
		}
		attached, err := isAuditPartition(ctx, tx, name)
		if err != nil || attached {
			return err
		}
		// name is auditPartitionName's output and from/to are RFC 3339
		// renderings of a time: nothing here is spliced from outside. The
		// parent's indexes and its append-only trigger are cloned into the
		// table by ATTACH; the primary key is the partition's own.
		if _, err := tx.ExecContext(ctx, `
			CREATE TABLE `+name+` (
				LIKE audit_log INCLUDING DEFAULTS INCLUDING CONSTRAINTS,
				PRIMARY KEY (id)
			)`); err != nil {
			return fmt.Errorf("store: create audit partition %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, `
			ALTER TABLE audit_log ATTACH PARTITION `+name+`
			FOR VALUES FROM ('`+from+`') TO ('`+to+`')`); err != nil {
			return fmt.Errorf("store: attach audit partition %s: %w", name, err)
		}
		made = true
		return nil
	})
	return made, err
}

// DropExpiredAuditPartitions drops every partition whose whole range is older
// than retention by the database's clock, and returns the names it dropped and
// those whose lock it could not get in time. A zero retention keeps every
// record and drops nothing. A record therefore goes between retention and
// retention plus one month after it was written.
func (s *Store) DropExpiredAuditPartitions(ctx context.Context, retention time.Duration) (dropped, busy []string, err error) {
	if retention <= 0 {
		return nil, nil, nil
	}
	var cutoff time.Time
	if err := s.db.QueryRowContext(ctx, `SELECT now() - make_interval(secs => $1)`,
		retention.Seconds()).Scan(&cutoff); err != nil {
		return nil, nil, fmt.Errorf("store: audit retention cutoff: %w", err)
	}
	parts, err := s.AuditPartitions(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, p := range parts {
		if p.Until.After(cutoff) {
			continue
		}
		gone, err := s.dropAuditPartition(ctx, p)
		switch {
		case pgCode(err) == sqlStateLockNotAvailable:
			busy = append(busy, p.Name)
		case err != nil:
			return dropped, busy, err
		case gone:
			dropped = append(dropped, p.Name)
		}
	}
	return dropped, busy, nil
}

// dropAuditPartition drops one partition, after checking under the lock that
// it is still a partition of audit_log, and appends a record of how many
// records went with it. The record lands in the current month, which no drop
// touches, and in the same transaction, so a drop never happens unrecorded.
func (s *Store) dropAuditPartition(ctx context.Context, p AuditPartition) (bool, error) {
	if !auditPartitionPattern.MatchString(p.Name) {
		return false, fmt.Errorf("store: %q is not an audit partition name", p.Name)
	}
	var gone bool
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if err := lockAuditPartitions(ctx, tx); err != nil {
			return err
		}
		attached, err := isAuditPartition(ctx, tx, p.Name)
		if err != nil || !attached {
			return err
		}
		var records int64
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM `+p.Name).Scan(&records); err != nil {
			return fmt.Errorf("store: count audit partition %s: %w", p.Name, err)
		}
		if _, err := tx.ExecContext(ctx, `DROP TABLE `+p.Name); err != nil {
			return fmt.Errorf("store: drop audit partition %s: %w", p.Name, err)
		}
		payload := map[string]any{
			"partition": p.Name,
			"before":    p.Until.UTC().Format(time.RFC3339),
			"records":   records,
		}
		if !p.From.IsZero() {
			payload["from"] = p.From.UTC().Format(time.RFC3339)
		}
		if err := appendAudit(ctx, tx, AuditEntry{
			Actor: "retention", ActorKind: "system", Action: AuditPartitionDropped,
			SubjectKind: "audit_log", SubjectID: p.Name, Payload: payload,
		}); err != nil {
			return err
		}
		gone = true
		return nil
	})
	return gone, err
}

func lockAuditPartitions(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, auditPartitionKey); err != nil {
		return fmt.Errorf("store: take the audit partition lock: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '`+auditPartitionLockTimeout+`'`); err != nil {
		return fmt.Errorf("store: set the lock timeout: %w", err)
	}
	return nil
}

func isAuditPartition(ctx context.Context, tx *sql.Tx, name string) (bool, error) {
	var attached bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
			WHERE i.inhparent = 'audit_log'::regclass AND c.relname = $1)`, name).Scan(&attached); err != nil {
		return false, fmt.Errorf("store: look up audit partition %s: %w", name, err)
	}
	return attached, nil
}

// AuditUsage is the audit log's footprint, for the metrics: what is on disk,
// across every partition.
type AuditUsage struct {
	Partitions int
	Bytes      int64
}

// AuditUsage sums the partitions' sizes.
func (s *Store) AuditUsage(ctx context.Context) (AuditUsage, error) {
	parts, err := s.AuditPartitions(ctx)
	if err != nil {
		return AuditUsage{}, err
	}
	out := AuditUsage{Partitions: len(parts)}
	for _, p := range parts {
		out.Bytes += p.Bytes
	}
	return out, nil
}
