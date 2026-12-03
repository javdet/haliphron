package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Run analytics: per-run rows that outlive their run, the counters Prometheus
// reads, and the weekly partitions that bound the space they take. The design
// is at the top of db/migrations/0026_run_analytics.sql.
//
// Everything here is safe on several replicas at once: copying a run twice
// writes the same row, counting an attempt is fenced on metered_at, and
// partition changes take one advisory lock.

// analyticsPartitionKey is the advisory lock every partition create and drop
// takes.
const analyticsPartitionKey int64 = 7318604251938406158

// AnalyticsDurationBounds are the duration buckets, in seconds. They are part
// of the stored data: attempts already counted stay in the old buckets.
var AnalyticsDurationBounds = []float64{30, 60, 120, 300, 600, 1200, 1800, 3600, 7200, 14400}

var analyticsPartitionPattern = regexp.MustCompile(`^run_analytics_([0-9]{8})$`)

func analyticsPartitionName(week time.Time) string {
	return "run_analytics_" + week.UTC().Format("20060102")
}

// ---------------------------------------------------------------------------
// settings
// ---------------------------------------------------------------------------

// AnalyticsSettings is the saved row.
type AnalyticsSettings struct {
	// Retention is counted from the run's creation; zero keeps rows forever.
	Retention time.Duration
	// MaxBytes is the most disk the rows may take; zero is no limit.
	MaxBytes  int64
	UpdatedBy string
	UpdatedAt time.Time
}

// AnalyticsSettings reads the row, or ErrNotFound when none was ever saved.
func (s *Store) AnalyticsSettings(ctx context.Context) (AnalyticsSettings, error) {
	var (
		out     AnalyticsSettings
		seconds int64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT retention_seconds, max_bytes, updated_by, updated_at FROM analytics_settings`).
		Scan(&seconds, &out.MaxBytes, &out.UpdatedBy, &out.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return AnalyticsSettings{}, ErrNotFound
	}
	if err != nil {
		return AnalyticsSettings{}, fmt.Errorf("store: read analytics settings: %w", err)
	}
	out.Retention = time.Duration(seconds) * time.Second
	return out, nil
}

// PutAnalyticsSettings saves the row and audits the change together.
func (s *Store) PutAnalyticsSettings(ctx context.Context, in AnalyticsSettings, by string) error {
	seconds := int64(in.Retention / time.Second)
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO analytics_settings (retention_seconds, max_bytes, updated_by, updated_at)
			VALUES ($1, $2, $3, clock_timestamp())
			ON CONFLICT (tenant_id) DO UPDATE SET
			       retention_seconds = EXCLUDED.retention_seconds, max_bytes = EXCLUDED.max_bytes,
			       updated_by = EXCLUDED.updated_by, updated_at = EXCLUDED.updated_at`,
			seconds, in.MaxBytes, by); err != nil {
			return fmt.Errorf("store: save analytics settings: %w", err)
		}
		return appendAudit(ctx, tx, AuditEntry{
			Actor: by, ActorKind: "user", Action: AuditAnalyticsSettingsSaved,
			SubjectKind: "analytics_settings", SubjectID: "analytics",
			Payload: map[string]any{"retentionSeconds": seconds, "maxBytes": in.MaxBytes},
		})
	})
}

// ---------------------------------------------------------------------------
// copying runs
// ---------------------------------------------------------------------------

// pendingAnalyticsSQL selects ended runs whose copy is missing or out of date.
// $1 is the retention in seconds, zero for none.
const pendingAnalyticsSQL = `
	FROM runs r
	LEFT JOIN run_analytics a ON a.run_id = r.id AND a.created_at = r.created_at
	WHERE r.status IN ` + terminalStatuses + `
	  AND a.source_updated_at IS DISTINCT FROM r.updated_at
	  AND ($1::float8 = 0 OR r.created_at >= now() - make_interval(secs => $1::float8))
	  AND r.created_at >= COALESCE((SELECT dropped_before FROM analytics_state), '-infinity')`

// RecordAnalytics copies up to limit ended runs and returns how many.
//
// The runs are locked FOR KEY SHARE, so an operator's delete waits for the
// copy and then removes it, instead of the copy reappearing after the delete.
// SKIP LOCKED leaves a run that is being written to for the next pass.
func (s *Store) RecordAnalytics(ctx context.Context, retention time.Duration, limit int) (int, error) {
	if err := s.ensureAnalyticsPartitions(ctx, retention); err != nil {
		return 0, err
	}
	res, err := s.db.ExecContext(ctx, `
		WITH due AS (
			SELECT r.id `+pendingAnalyticsSQL+`
			ORDER BY r.id LIMIT $2
			FOR KEY SHARE OF r SKIP LOCKED)
		INSERT INTO run_analytics (
			run_id, created_at, source_updated_at, parent_run_id, created_via, role, agent, model,
			model_credential, agent_version, image_version, mcp_servers, repo_url, cluster,
			status, status_reason, failure_class, failed_phase, exit_code, pr_url, pushed,
			attempts, lease_epoch, cost_usd, input_tokens, output_tokens, cache_read_tokens,
			cache_write_tokens, num_turns, queue_wait_seconds, duration_seconds, started_at, finished_at)
		SELECT r.id, r.created_at, r.updated_at, r.parent_run_id, r.created_via::text,
		       COALESCE(r.role_name, ''), r.agent::text, r.model, r.model_credential,
		       left(last.completion->'runtime'->>'agentVersion', 64),
		       left(last.completion->'runtime'->>'imageVersion', 64),
		       ARRAY(SELECT m->>'name' FROM jsonb_array_elements(
		               COALESCE(r.spec->'runtime'->'mcpServers', '[]'::jsonb)) AS m
		             WHERE m->>'name' IS NOT NULL),
		       r.repo_url, COALESCE(c.name, ''),
		       `+reportedStatusSQL+`, r.status_reason, r.failure_class::text,
		       left(last.completion->>'failedPhase', 64), r.exit_code, r.pr_url, r.pushed,
		       (SELECT count(*) FROM run_attempts t WHERE t.run_id = r.id), r.lease_epoch,
		       r.cost_usd, r.input_tokens, r.output_tokens, r.cache_read_tokens,
		       r.cache_write_tokens, r.num_turns,
		       `+queueWaitSQL+`, `+durationSQL+`, r.started_at, r.finished_at
		FROM due JOIN runs r ON r.id = due.id
		LEFT JOIN clusters c ON c.id = r.cluster_id
		LEFT JOIN LATERAL (
			SELECT t.completion FROM run_attempts t
			WHERE t.run_id = r.id AND t.completion IS NOT NULL
			ORDER BY t.lease_epoch DESC, t.attempt DESC LIMIT 1) last ON true
		ON CONFLICT (run_id, created_at) DO UPDATE SET
			source_updated_at = EXCLUDED.source_updated_at, recorded_at = now(),
			agent_version = EXCLUDED.agent_version, image_version = EXCLUDED.image_version,
			cluster = EXCLUDED.cluster, status = EXCLUDED.status,
			status_reason = EXCLUDED.status_reason, failure_class = EXCLUDED.failure_class,
			failed_phase = EXCLUDED.failed_phase, exit_code = EXCLUDED.exit_code,
			pr_url = EXCLUDED.pr_url, pushed = EXCLUDED.pushed, attempts = EXCLUDED.attempts,
			lease_epoch = EXCLUDED.lease_epoch, cost_usd = EXCLUDED.cost_usd,
			input_tokens = EXCLUDED.input_tokens, output_tokens = EXCLUDED.output_tokens,
			cache_read_tokens = EXCLUDED.cache_read_tokens,
			cache_write_tokens = EXCLUDED.cache_write_tokens, num_turns = EXCLUDED.num_turns,
			queue_wait_seconds = EXCLUDED.queue_wait_seconds,
			duration_seconds = EXCLUDED.duration_seconds,
			started_at = EXCLUDED.started_at, finished_at = EXCLUDED.finished_at`,
		retention.Seconds(), limit)
	if err != nil {
		return 0, fmt.Errorf("store: record analytics: %w", err)
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// deleteAnalytics removes one run's row, in the transaction that deletes the
// run at an operator's request.
func deleteAnalytics(ctx context.Context, tx *sql.Tx, id runv1.ULID, createdAt time.Time) error {
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM run_analytics WHERE run_id = $1 AND created_at = $2`, id, createdAt); err != nil {
		return fmt.Errorf("store: delete the analytics of %s: %w", id, err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// partitions
// ---------------------------------------------------------------------------

type analyticsPartition struct {
	name  string
	week  time.Time
	bytes int64
}

func (s *Store) analyticsPartitions(ctx context.Context) ([]analyticsPartition, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.relname, pg_total_relation_size(c.oid)
		FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = 'run_analytics'::regclass ORDER BY c.relname`)
	if err != nil {
		return nil, fmt.Errorf("store: list analytics partitions: %w", err)
	}
	defer rows.Close()
	var out []analyticsPartition
	for rows.Next() {
		var p analyticsPartition
		if err := rows.Scan(&p.name, &p.bytes); err != nil {
			return nil, fmt.Errorf("store: list analytics partitions: %w", err)
		}
		m := analyticsPartitionPattern.FindStringSubmatch(p.name)
		if m == nil {
			// Attached by hand: not ours to drop.
			continue
		}
		if p.week, err = time.Parse("20060102", m[1]); err != nil {
			continue
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ensureAnalyticsPartitions creates the weeks the pending runs fall in.
func (s *Store) ensureAnalyticsPartitions(ctx context.Context, retention time.Duration) error {
	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT date_trunc('week', r.created_at, 'UTC') `+pendingAnalyticsSQL, retention.Seconds())
	if err != nil {
		return fmt.Errorf("store: plan analytics partitions: %w", err)
	}
	var weeks []time.Time
	for rows.Next() {
		var w time.Time
		if err := rows.Scan(&w); err != nil {
			_ = rows.Close()
			return fmt.Errorf("store: plan analytics partitions: %w", err)
		}
		weeks = append(weeks, w.UTC())
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(weeks) == 0 {
		return nil
	}
	existing, err := s.analyticsPartitions(ctx)
	if err != nil {
		return err
	}
	have := make(map[string]bool, len(existing))
	for _, p := range existing {
		have[p.name] = true
	}
	for _, week := range weeks {
		if have[analyticsPartitionName(week)] {
			continue
		}
		if err := s.createAnalyticsPartition(ctx, week); err != nil {
			return err
		}
	}
	return nil
}

// analyticsPartitionTx runs fn under the advisory lock, with the lock timeout
// set, telling it whether the named partition is attached now.
func (s *Store) analyticsPartitionTx(ctx context.Context, name string,
	fn func(tx *sql.Tx, attached bool) error) error {

	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, analyticsPartitionKey); err != nil {
			return fmt.Errorf("store: take the analytics partition lock: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '`+notePartitionLockTimeout+`'`); err != nil {
			return fmt.Errorf("store: set the lock timeout: %w", err)
		}
		var attached bool
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
				WHERE i.inhparent = 'run_analytics'::regclass AND c.relname = $1)`, name).Scan(&attached); err != nil {
			return fmt.Errorf("store: look up analytics partition %s: %w", name, err)
		}
		return fn(tx, attached)
	})
}

// createAnalyticsPartition makes the table on its own and then attaches it:
// CREATE TABLE ... PARTITION OF would block every reader of run_analytics.
func (s *Store) createAnalyticsPartition(ctx context.Context, week time.Time) error {
	name := analyticsPartitionName(week)
	from, to := week.Format(time.RFC3339), week.AddDate(0, 0, 7).Format(time.RFC3339)
	return s.analyticsPartitionTx(ctx, name, func(tx *sql.Tx, attached bool) error {
		if attached {
			return nil
		}
		for _, stmt := range []string{
			`CREATE TABLE ` + name + ` (LIKE run_analytics INCLUDING DEFAULTS INCLUDING CONSTRAINTS)`,
			`ALTER TABLE run_analytics ATTACH PARTITION ` + name +
				` FOR VALUES FROM ('` + from + `') TO ('` + to + `')`,
		} {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("store: create analytics partition %s: %w", name, err)
			}
		}
		return nil
	})
}

// DropAnalyticsPartitions drops the weeks that are wholly older than the
// retention, then the oldest weeks until the rest fits maxBytes. The newest
// week always stays. A week that cannot be locked in time waits for the next
// call.
func (s *Store) DropAnalyticsPartitions(ctx context.Context, retention time.Duration, maxBytes int64) ([]string, error) {
	var cutoff time.Time
	if err := s.db.QueryRowContext(ctx, `
		SELECT GREATEST(
			COALESCE((SELECT dropped_before FROM analytics_state), '0001-01-01Z'),
			CASE WHEN $1::float8 = 0 THEN '0001-01-01Z'::timestamptz
			     ELSE now() - make_interval(secs => $1::float8) END)`,
		retention.Seconds()).Scan(&cutoff); err != nil {
		return nil, fmt.Errorf("store: analytics retention cutoff: %w", err)
	}
	parts, err := s.analyticsPartitions(ctx)
	if err != nil {
		return nil, err
	}
	var total int64
	for _, p := range parts {
		total += p.bytes
	}

	var dropped []string
	for i, p := range parts {
		end := p.week.AddDate(0, 0, 7)
		expired := !end.After(cutoff)
		tooBig := maxBytes > 0 && total > maxBytes && i < len(parts)-1
		if !expired && !tooBig {
			break
		}
		err := s.analyticsPartitionTx(ctx, p.name, func(tx *sql.Tx, attached bool) error {
			if !attached {
				return nil
			}
			if _, err := tx.ExecContext(ctx, `DROP TABLE `+p.name); err != nil {
				return fmt.Errorf("store: drop analytics partition %s: %w", p.name, err)
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO analytics_state (dropped_before) VALUES ($1)
				ON CONFLICT (tenant_id) DO UPDATE SET
				  dropped_before = GREATEST(analytics_state.dropped_before, EXCLUDED.dropped_before)`,
				end); err != nil {
				return fmt.Errorf("store: remember the dropped analytics week: %w", err)
			}
			dropped = append(dropped, p.name)
			return nil
		})
		if pgCode(err) == sqlStateLockNotAvailable {
			return dropped, nil
		}
		if err != nil {
			return dropped, err
		}
		total -= p.bytes
	}
	return dropped, nil
}

// ---------------------------------------------------------------------------
// counters
// ---------------------------------------------------------------------------

// MeterAttempts adds up to limit ended attempts to the counters and returns
// how many. An attempt is counted once its report is in, or after grace when
// no report came.
func (s *Store) MeterAttempts(ctx context.Context, grace time.Duration, limit int) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		WITH due AS (
			SELECT run_id, lease_epoch, attempt FROM run_attempts
			WHERE metered_at IS NULL AND finished_at IS NOT NULL
			  AND (completion_received_at IS NOT NULL
			       OR finished_at < now() - make_interval(secs => $1))
			ORDER BY finished_at LIMIT $2
			FOR UPDATE SKIP LOCKED),
		done AS (
			UPDATE run_attempts t SET metered_at = now() FROM due
			WHERE t.run_id = due.run_id AND t.lease_epoch = due.lease_epoch AND t.attempt = due.attempt
			RETURNING t.run_id, t.cluster_id, t.phase::text AS phase, t.completion, t.cost_usd,
			          t.input_tokens, t.output_tokens, t.cache_read_tokens, t.cache_write_tokens,
			          t.declared_duration_ms, t.completion_received_at),
		m AS (
			SELECT COALESCE(r.role_name, '') AS role, r.agent::text AS agent, r.model AS model,
			       COALESCE(c.name, '') AS cluster,
			       CASE WHEN d.phase NOT IN ('Succeeded', 'Failed', 'TimedOut', 'Cancelled')
			              OR d.phase IS NULL THEN 'Lost'
			            WHEN d.completion_received_at IS NULL THEN 'CompletedWithoutResult'
			            ELSE d.phase END AS status,
			       d.*, d.declared_duration_ms / 1000.0 AS seconds,
			       `+attemptTurnsSQL("d")+` AS turns
			FROM done d JOIN runs r ON r.id = d.run_id LEFT JOIN clusters c ON c.id = d.cluster_id),
		totals AS (
			INSERT INTO analytics_totals AS a (role, agent, model, cluster, status, attempts, cost_usd,
			       input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, turns)
			SELECT role, agent, model, cluster, status, count(*), sum(cost_usd), sum(input_tokens),
			       sum(output_tokens), sum(cache_read_tokens), sum(cache_write_tokens), sum(turns)
			FROM m GROUP BY 1, 2, 3, 4, 5 ORDER BY 1, 2, 3, 4, 5
			ON CONFLICT (role, agent, model, cluster, status) DO UPDATE SET
			       attempts = a.attempts + EXCLUDED.attempts, cost_usd = a.cost_usd + EXCLUDED.cost_usd,
			       input_tokens = a.input_tokens + EXCLUDED.input_tokens,
			       output_tokens = a.output_tokens + EXCLUDED.output_tokens,
			       cache_read_tokens = a.cache_read_tokens + EXCLUDED.cache_read_tokens,
			       cache_write_tokens = a.cache_write_tokens + EXCLUDED.cache_write_tokens,
			       turns = a.turns + EXCLUDED.turns),
		durations AS (
			INSERT INTO analytics_durations AS a (role, agent, le, attempts, seconds)
			SELECT role, agent,
			       COALESCE((SELECT min(b) FROM unnest($3::float8[]) AS b WHERE m.seconds <= b), 0)::integer,
			       count(*), sum(seconds)
			FROM m WHERE seconds > 0 GROUP BY 1, 2, 3 ORDER BY 1, 2, 3
			ON CONFLICT (role, agent, le) DO UPDATE SET
			       attempts = a.attempts + EXCLUDED.attempts, seconds = a.seconds + EXCLUDED.seconds)
		SELECT count(*) FROM done`,
		grace.Seconds(), limit, floatArray(AnalyticsDurationBounds)).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: meter attempts: %w", err)
	}
	return n, nil
}

// attemptTurnsSQL is an attempt's turn count out of its report. The report is
// the pod's, so a negative count is read as none.
func attemptTurnsSQL(alias string) string {
	return `GREATEST(COALESCE((` + alias + `.completion->'usage'->>'numTurns')::bigint, 0), 0)`
}

// AnalyticsTotal is one row of counters.
type AnalyticsTotal struct {
	Role, Agent, Model, Cluster, Status                          string
	Attempts, CostUSD, Turns                                     float64
	InputTokens, OutputTokens, CacheReadTokens, CacheWriteTokens float64
}

// AnalyticsTotals reads the counters.
func (s *Store) AnalyticsTotals(ctx context.Context) ([]AnalyticsTotal, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT role, agent, model, cluster, status, attempts::float8, cost_usd::float8, turns::float8,
		       input_tokens::float8, output_tokens::float8, cache_read_tokens::float8,
		       cache_write_tokens::float8
		FROM analytics_totals`)
	if err != nil {
		return nil, fmt.Errorf("store: analytics totals: %w", err)
	}
	defer rows.Close()
	var out []AnalyticsTotal
	for rows.Next() {
		var t AnalyticsTotal
		if err := rows.Scan(&t.Role, &t.Agent, &t.Model, &t.Cluster, &t.Status, &t.Attempts,
			&t.CostUSD, &t.Turns, &t.InputTokens, &t.OutputTokens, &t.CacheReadTokens,
			&t.CacheWriteTokens); err != nil {
			return nil, fmt.Errorf("store: analytics totals: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// AnalyticsDuration is one role's duration histogram, cumulative.
type AnalyticsDuration struct {
	Role, Agent string
	Histogram   Histogram
}

// AnalyticsDurations reads the histograms.
func (s *Store) AnalyticsDurations(ctx context.Context) ([]AnalyticsDuration, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT role, agent, le, attempts::bigint, seconds::float8
		FROM analytics_durations ORDER BY role, agent`)
	if err != nil {
		return nil, fmt.Errorf("store: analytics durations: %w", err)
	}
	defer rows.Close()
	var out []AnalyticsDuration
	for rows.Next() {
		var (
			role, agent string
			le          int
			n           int64
			seconds     float64
		)
		if err := rows.Scan(&role, &agent, &le, &n, &seconds); err != nil {
			return nil, fmt.Errorf("store: analytics durations: %w", err)
		}
		if len(out) == 0 || out[len(out)-1].Role != role || out[len(out)-1].Agent != agent {
			out = append(out, AnalyticsDuration{Role: role, Agent: agent,
				Histogram: Histogram{Buckets: make([]uint64, len(AnalyticsDurationBounds))}})
		}
		h := &out[len(out)-1].Histogram
		h.Count += uint64(n)
		h.Sum += seconds
		for i, b := range AnalyticsDurationBounds {
			if le > 0 && float64(le) <= b {
				h.Buckets[i] += uint64(n)
			}
		}
	}
	return out, rows.Err()
}

// AnalyticsUsage is what the analytics take and how far behind they are.
type AnalyticsUsage struct {
	Partitions int
	Bytes      int64
	// Lag is how long the oldest run still to be copied has been waiting.
	Lag time.Duration
}

// AnalyticsUsage measures it.
func (s *Store) AnalyticsUsage(ctx context.Context, retention time.Duration) (AnalyticsUsage, error) {
	parts, err := s.analyticsPartitions(ctx)
	if err != nil {
		return AnalyticsUsage{}, err
	}
	out := AnalyticsUsage{Partitions: len(parts)}
	for _, p := range parts {
		out.Bytes += p.bytes
	}
	var lag float64
	if err := s.db.QueryRowContext(ctx, `
		SELECT COALESCE(GREATEST(EXTRACT(EPOCH FROM now() - min(r.updated_at)), 0), 0)::float8 `+
		pendingAnalyticsSQL, retention.Seconds()).Scan(&lag); err != nil {
		return AnalyticsUsage{}, fmt.Errorf("store: analytics lag: %w", err)
	}
	out.Lag = time.Duration(lag * float64(time.Second))
	return out, nil
}

// ---------------------------------------------------------------------------
// reading
// ---------------------------------------------------------------------------

// RoleStats is what one role's runs did in a window.
type RoleStats struct {
	Role, Agent      string
	Runs             int64
	Counts           map[string]int64
	Attempts         int64
	CostUSD          runv1.MoneyUSD
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	Turns            int64
	Duration         Quantiles
}

// RoleStats sums the recorded runs per role and agent, created at or after
// since (all of them when since is nil). Runs already deleted by retention are
// still counted.
func (s *Store) RoleStats(ctx context.Context, since *time.Time) ([]RoleStats, error) {
	var bound any
	if since != nil {
		bound = *since
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT role, agent, count(*), sum(attempts)::bigint, sum(cost_usd)::text,
		       LEAST(sum(input_tokens), 9223372036854775807)::bigint,
		       LEAST(sum(output_tokens), 9223372036854775807)::bigint,
		       LEAST(sum(cache_read_tokens), 9223372036854775807)::bigint,
		       LEAST(sum(cache_write_tokens), 9223372036854775807)::bigint,
		       sum(num_turns)::bigint,
		       percentile_cont(0.5)  WITHIN GROUP (ORDER BY duration_seconds),
		       percentile_cont(0.95) WITHIN GROUP (ORDER BY duration_seconds)
		FROM run_analytics WHERE $1::timestamptz IS NULL OR created_at >= $1::timestamptz
		GROUP BY role, agent ORDER BY sum(cost_usd) DESC, role, agent`, bound)
	if err != nil {
		return nil, fmt.Errorf("store: role stats: %w", err)
	}
	defer rows.Close()
	var (
		out   []RoleStats
		index = map[[2]string]int{}
	)
	for rows.Next() {
		var (
			r        RoleStats
			cost     string
			p50, p95 sql.NullFloat64
		)
		if err := rows.Scan(&r.Role, &r.Agent, &r.Runs, &r.Attempts, &cost, &r.InputTokens,
			&r.OutputTokens, &r.CacheReadTokens, &r.CacheWriteTokens, &r.Turns, &p50, &p95); err != nil {
			return nil, fmt.Errorf("store: role stats: %w", err)
		}
		r.CostUSD, r.Counts = runv1.MoneyUSD(cost), map[string]int64{}
		r.Duration = Quantiles{P50: nullFloat(p50), P95: nullFloat(p95)}
		index[[2]string{r.Role, r.Agent}] = len(out)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: role stats: %w", err)
	}

	counts, err := s.db.QueryContext(ctx, `
		SELECT role, agent, status, count(*) FROM run_analytics
		WHERE $1::timestamptz IS NULL OR created_at >= $1::timestamptz
		GROUP BY 1, 2, 3`, bound)
	if err != nil {
		return nil, fmt.Errorf("store: role status counts: %w", err)
	}
	defer counts.Close()
	for counts.Next() {
		var (
			role, agent, status string
			n                   int64
		)
		if err := counts.Scan(&role, &agent, &status, &n); err != nil {
			return nil, fmt.Errorf("store: role status counts: %w", err)
		}
		if i, ok := index[[2]string{role, agent}]; ok {
			out[i].Counts[status] = n
		}
	}
	return out, counts.Err()
}
