-- Run analytics: what each run cost and how it ended, kept after the run is
-- deleted.
--
-- run_analytics has one row per run. The backend copies it from runs about
-- once a minute, outside the path that takes reports, so a failure here never
-- affects a run. It has no foreign key to runs, because failed runs are
-- deleted after three days by default and are the ones worth studying.
-- Retention leaves the row. An operator deleting a run by hand takes the row
-- with it.
--
-- The table is split by the run's created_at, one partition per UTC week, and
-- old weeks are dropped whole: a DELETE would not give the disk space back
-- (see 0018). This migration creates no partitions; the backend creates each
-- week when it first needs it.
--
-- analytics_state.dropped_before remembers which weeks were dropped. Without
-- it, a run still in runs would be copied back into a week just dropped for
-- being over the size limit.
--
-- analytics_totals and analytics_durations are the Prometheus counters. They
-- only grow. run_attempts.metered_at marks an attempt as counted, and is set
-- in the transaction that counts it, so several replicas count it once.
-- Amounts are numeric: they add up what untrusted pods reported, and a bigint
-- that overflowed would stop the counting for good.
--
-- Attempts that ended before this migration are marked as counted. Otherwise
-- the first scrape would show months of history as one jump.

-- +goose Up
CREATE TABLE run_analytics (
  run_id             ulid          NOT NULL,
  created_at         timestamptz   NOT NULL,
  -- runs.updated_at at the time of the copy. A different value means the run
  -- has changed and the row is copied again.
  source_updated_at  timestamptz   NOT NULL,
  recorded_at        timestamptz   NOT NULL DEFAULT now(),

  parent_run_id      ulid,
  created_via        text          NOT NULL,
  role               text          NOT NULL DEFAULT '',
  agent              text          NOT NULL,
  model              text          NOT NULL,
  model_credential   text,
  agent_version      text,
  image_version      text,
  mcp_servers        text[]        NOT NULL DEFAULT '{}',
  repo_url           text,
  cluster            text          NOT NULL DEFAULT '',

  status             text          NOT NULL,
  status_reason      text,
  failure_class      text          NOT NULL,
  failed_phase       text,
  exit_code          integer,
  pr_url             text,
  pushed             boolean,

  attempts           integer       NOT NULL,
  lease_epoch        bigint        NOT NULL,
  cost_usd           money_usd     NOT NULL,
  input_tokens       token_count   NOT NULL,
  output_tokens      token_count   NOT NULL,
  cache_read_tokens  token_count   NOT NULL,
  cache_write_tokens token_count   NOT NULL,
  num_turns          integer       NOT NULL,
  queue_wait_seconds double precision,
  duration_seconds   double precision,
  started_at         timestamptz,
  finished_at        timestamptz,

  PRIMARY KEY (run_id, created_at)
) PARTITION BY RANGE (created_at);

CREATE INDEX run_analytics_role ON run_analytics (role, created_at);

CREATE TABLE analytics_settings (
  tenant_id         uuid        PRIMARY KEY DEFAULT '00000000-0000-0000-0000-000000000000',
  retention_seconds bigint      NOT NULL CHECK (retention_seconds >= 0),
  max_bytes         bigint      NOT NULL CHECK (max_bytes >= 0),
  updated_by        text        NOT NULL,
  updated_at        timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE analytics_state (
  tenant_id      uuid        PRIMARY KEY DEFAULT '00000000-0000-0000-0000-000000000000',
  dropped_before timestamptz NOT NULL
);

CREATE TABLE analytics_totals (
  role               text    NOT NULL,
  agent              text    NOT NULL,
  model              text    NOT NULL,
  cluster            text    NOT NULL,
  status             text    NOT NULL,
  attempts           numeric NOT NULL DEFAULT 0,
  cost_usd           numeric NOT NULL DEFAULT 0,
  input_tokens       numeric NOT NULL DEFAULT 0,
  output_tokens      numeric NOT NULL DEFAULT 0,
  cache_read_tokens  numeric NOT NULL DEFAULT 0,
  cache_write_tokens numeric NOT NULL DEFAULT 0,
  turns              numeric NOT NULL DEFAULT 0,
  PRIMARY KEY (role, agent, model, cluster, status)
);

-- le is the bucket's upper bound in seconds; 0 stands for +Inf. Each attempt
-- is in exactly one bucket here and the reader adds them up.
CREATE TABLE analytics_durations (
  role     text    NOT NULL,
  agent    text    NOT NULL,
  le       integer NOT NULL,
  attempts numeric NOT NULL DEFAULT 0,
  seconds  numeric NOT NULL DEFAULT 0,
  PRIMARY KEY (role, agent, le)
);

-- The default fills the existing rows without rewriting the table. It is
-- dropped at once, so new attempts start out uncounted.
ALTER TABLE run_attempts ADD COLUMN metered_at timestamptz DEFAULT now();
ALTER TABLE run_attempts ALTER COLUMN metered_at DROP DEFAULT;
UPDATE run_attempts SET metered_at = NULL WHERE finished_at IS NULL;

CREATE INDEX run_attempts_unmetered ON run_attempts (finished_at)
  WHERE metered_at IS NULL;

-- +goose Down
DROP INDEX run_attempts_unmetered;
ALTER TABLE run_attempts DROP COLUMN metered_at;
DROP TABLE analytics_durations;
DROP TABLE analytics_totals;
DROP TABLE analytics_state;
DROP TABLE analytics_settings;
DROP TABLE run_analytics;
