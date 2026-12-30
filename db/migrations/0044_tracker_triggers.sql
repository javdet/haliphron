-- Tracker triggers: an issue tracker's automation rule that starts agent runs.
--
-- A trigger is the backend's object, like an alert receiver: a run template
-- checked by admission's rules when it is saved, limits, and the digest of a
-- credential the tracker presents as a bearer token. One delivery is one issue
-- and at most one run, created_via 'jira', admitted by the rules a REST run is.
-- kind is the tracker; only Jira Cloud exists, and a second one is a new value
-- here and a decoder in the backend.
--
-- There is no table of busy issues. An issue is busy while any run that carries
-- its key is not done, or left deferred work waiting, and that is read from runs
-- and deferred_runs inside the transaction that inserts the next run, under the
-- trigger's row lock. For it to be the whole tree and not the root alone,
-- runs.tracker_trigger_id, tracker_issue_key and tracker_issue_url are copied to
-- a child from its parent's row in the insert statement, the way lineage is: a
-- dispatcher that starts another agent and ends has not finished the issue, and
-- it stays unfinished when the dispatcher's row is deleted.
--
-- The limits count tracker_deliveries and not runs: a run deleted by an
-- operator or by retention must not give the trigger another one.
--
-- tracker_deliveries is what arrived and what was done about it. event_ms is
-- the tracker's own time of the event. Jira repeats a request it was answered
-- 429 or 503 with the same body, so (issue_key, event_ms) tells a repeat from a
-- new event. The body itself is never stored: it carries people's addresses.
--
-- None of the runs columns is frozen by runs_guard, which is what lets the
-- SET NULL through on a terminal run. The key and the URL outlive the trigger.
--
-- created_via is widened by the drop-and-re-add 0007 uses, with the whole list
-- written out.

-- +goose Up
ALTER DOMAIN created_via DROP CONSTRAINT created_via_check;
ALTER DOMAIN created_via ADD CONSTRAINT created_via_check
  CHECK (VALUE IN ('api', 'mcp', 'ui', 'slack', 'mattermost', 'telegram',
                   'schedule', 'workflow', 'agent', 'alertmanager', 'jira')) NOT VALID;

CREATE TABLE tracker_triggers (
  tenant_id                   uuid        NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  id                          ulid        PRIMARY KEY,
  kind                        text        NOT NULL CHECK (kind IN ('jira')),
  name                        text        NOT NULL
                              CHECK (length(name) <= 253
                                     AND name ~ '^[a-z0-9]([-a-z0-9_.]*[a-z0-9])?$'),
  description                 text        NOT NULL DEFAULT '' CHECK (length(description) <= 1024),
  enabled                     boolean     NOT NULL DEFAULT true,

  -- The tracker's address, for the link to an issue. Nothing is fetched from it.
  site_url                    text        NOT NULL CHECK (length(site_url) BETWEEN 1 AND 256),
  -- The projects issues are taken from; empty is any.
  projects                    text[]      NOT NULL DEFAULT '{}' CHECK (cardinality(projects) <= 100),

  run                         jsonb       NOT NULL CHECK (jsonb_typeof(run) = 'object'),

  cooldown_seconds            integer     NOT NULL DEFAULT 120
                              CHECK (cooldown_seconds BETWEEN 0 AND 86400),
  max_runs_per_issue_per_day  integer     NOT NULL DEFAULT 10
                              CHECK (max_runs_per_issue_per_day BETWEEN 1 AND 1000),
  max_runs_per_hour           integer     NOT NULL DEFAULT 20
                              CHECK (max_runs_per_hour BETWEEN 1 AND 1000),
  max_live_runs               integer     NOT NULL DEFAULT 5
                              CHECK (max_live_runs BETWEEN 1 AND 1000),

  token_sha256                bytea       NOT NULL CHECK (length(token_sha256) = 32),

  last_received_at            timestamptz,
  last_outcome                text        CHECK (last_outcome IN ('submitted', 'skipped', 'limited', 'refused')),
  last_run_id                 ulid        REFERENCES runs(id) ON DELETE SET NULL,
  last_error                  text        CHECK (length(last_error) <= 4096),

  created_by                  text        NOT NULL,
  created_at                  timestamptz NOT NULL DEFAULT now(),
  updated_by                  text        NOT NULL,
  updated_at                  timestamptz NOT NULL DEFAULT now(),

  CONSTRAINT tracker_triggers_name_key UNIQUE (tenant_id, name),
  CONSTRAINT tracker_triggers_token_key UNIQUE (token_sha256)
);

CREATE INDEX tracker_triggers_last_run ON tracker_triggers (last_run_id) WHERE last_run_id IS NOT NULL;

CREATE TABLE tracker_deliveries (
  id           ulid        PRIMARY KEY,
  trigger_id   ulid        NOT NULL REFERENCES tracker_triggers(id) ON DELETE CASCADE,
  received_at  timestamptz NOT NULL DEFAULT now(),
  issue_key    text        NOT NULL CHECK (length(issue_key) BETWEEN 1 AND 64),
  event_ms     bigint,
  outcome      text        NOT NULL CHECK (outcome IN ('submitted', 'skipped', 'limited', 'refused')),
  run_id       ulid        REFERENCES runs(id) ON DELETE SET NULL,
  -- Why nothing was started; NULL for a delivery that started a run.
  reason       text        CHECK (length(reason) <= 4096),
  CHECK (outcome = 'submitted' OR run_id IS NULL)
);

CREATE INDEX tracker_deliveries_trigger ON tracker_deliveries (trigger_id, id DESC);
-- The hourly and daily limits.
CREATE INDEX tracker_deliveries_submitted ON tracker_deliveries (trigger_id, received_at)
  WHERE outcome = 'submitted';
CREATE INDEX tracker_deliveries_age ON tracker_deliveries (received_at);
CREATE INDEX tracker_deliveries_run ON tracker_deliveries (run_id) WHERE run_id IS NOT NULL;

ALTER TABLE runs
  ADD COLUMN tracker_trigger_id ulid REFERENCES tracker_triggers(id) ON DELETE SET NULL,
  ADD COLUMN tracker_issue_key  text CHECK (length(tracker_issue_key) BETWEEN 1 AND 64),
  ADD COLUMN tracker_issue_url  text CHECK (length(tracker_issue_url) <= 512);

CREATE INDEX runs_tracker_trigger ON runs (tracker_trigger_id, tracker_issue_key)
  WHERE tracker_trigger_id IS NOT NULL;
CREATE INDEX runs_tracker_issue ON runs (tracker_issue_key, created_at DESC)
  WHERE tracker_issue_key IS NOT NULL;

-- +goose Down
DROP INDEX runs_tracker_issue;
DROP INDEX runs_tracker_trigger;
ALTER TABLE runs
  DROP COLUMN tracker_issue_url,
  DROP COLUMN tracker_issue_key,
  DROP COLUMN tracker_trigger_id;
DROP TABLE tracker_deliveries;
DROP TABLE tracker_triggers;

-- Narrowing: the rows that carry the value are rewritten first, as 0019 does.
UPDATE runs SET created_via = 'api' WHERE created_via = 'jira';

ALTER DOMAIN created_via DROP CONSTRAINT created_via_check;
ALTER DOMAIN created_via ADD CONSTRAINT created_via_check
  CHECK (VALUE IN ('api', 'mcp', 'ui', 'slack', 'mattermost', 'telegram',
                   'schedule', 'workflow', 'agent', 'alertmanager')) NOT VALID;
