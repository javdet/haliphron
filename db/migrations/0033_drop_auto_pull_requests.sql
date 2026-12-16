-- The entrypoint no longer commits, pushes or opens a pull request after the
-- agent. A branch, a commit, a push and a pull request are the agent's own, made
-- with the run's git credential, and nothing about them comes back through the
-- report: there is no result of the entrypoint's to store.
--
-- So the columns that held that result go: the working repository's
-- (target_branch, pr_url, pr_number, pr_action, commit_sha, pushed), the extra
-- repositories' (extra_repo_results), and their copies in run_analytics. The
-- pr_action domain goes with the last column that used it.
--
-- runtime_phase loses 'commit', 'push' and 'pr' by the drop-and-re-add 0023
-- uses, with the whole list written out, after every checkpoint has had them
-- removed: a checkpoint that names a phase the image no longer has is a retry
-- the image cannot read.
--
-- A stored run template (a schedule's, a deferred run's, an alert receiver's)
-- loses target_branch and create_pr. The backend would ignore them; removing
-- them keeps the row reading the way a request written today would.
--
-- runs.spec is left as it was admitted: runs_guard freezes it, and a spec is
-- read into the current RenderedRunSpec, which has neither field.

-- +goose Up
UPDATE run_attempts
   SET completed_phases = (
         SELECT coalesce(array_agg(p ORDER BY o), '{}')
           FROM unnest(completed_phases::text[]) WITH ORDINALITY AS t (p, o)
          WHERE p NOT IN ('commit', 'push', 'pr')
       )::runtime_phase[]
 WHERE completed_phases::text[] && ARRAY['commit', 'push', 'pr'];

ALTER DOMAIN runtime_phase DROP CONSTRAINT runtime_phase_check;

ALTER DOMAIN runtime_phase ADD CONSTRAINT runtime_phase_check
  CHECK (VALUE IN ('init', 'validate', 'fetch', 'checkpoint', 'auth', 'clone',
                   'clone-extra', 'inputs', 'role', 'plugins', 'mcp-prepare',
                   'mcp-verify', 'run', 'parse', 'output', 'persist',
                   'finalize', 'notify')) NOT VALID;

ALTER TABLE runs
  DROP COLUMN target_branch,
  DROP COLUMN pr_url,
  DROP COLUMN pr_number,
  DROP COLUMN pr_action,
  DROP COLUMN commit_sha,
  DROP COLUMN pushed,
  DROP COLUMN extra_repo_results;

ALTER TABLE run_analytics
  DROP COLUMN pr_url,
  DROP COLUMN pushed;

DROP DOMAIN pr_action;

UPDATE schedules SET run = run - 'target_branch' - 'create_pr'
 WHERE run ?| ARRAY['target_branch', 'create_pr'];
UPDATE deferred_runs SET template = template - 'target_branch' - 'create_pr'
 WHERE template ?| ARRAY['target_branch', 'create_pr'];
UPDATE alert_receivers SET run = run - 'target_branch' - 'create_pr'
 WHERE run ?| ARRAY['target_branch', 'create_pr'];

-- +goose Down
-- The columns come back empty: what they held is gone, and no image of this
-- release would fill them.
CREATE DOMAIN pr_action AS text
  CHECK (VALUE IN ('created', 'updated', 'none'));

ALTER TABLE run_analytics
  ADD COLUMN pr_url text,
  ADD COLUMN pushed boolean;

ALTER TABLE runs
  ADD COLUMN target_branch text,
  ADD COLUMN pr_url text CHECK (length(pr_url) <= 512),
  ADD COLUMN pr_number integer,
  ADD COLUMN pr_action pr_action,
  ADD COLUMN commit_sha text CHECK (commit_sha ~ '^[0-9a-f]{40}$'),
  ADD COLUMN pushed boolean,
  ADD COLUMN extra_repo_results jsonb
    CHECK (extra_repo_results IS NULL OR jsonb_typeof(extra_repo_results) = 'array');

ALTER DOMAIN runtime_phase DROP CONSTRAINT runtime_phase_check;

ALTER DOMAIN runtime_phase ADD CONSTRAINT runtime_phase_check
  CHECK (VALUE IN ('init', 'validate', 'fetch', 'checkpoint', 'auth', 'clone',
                   'clone-extra', 'inputs', 'role', 'plugins', 'mcp-prepare',
                   'mcp-verify', 'run', 'parse', 'output', 'persist', 'commit',
                   'push', 'pr', 'finalize', 'notify')) NOT VALID;
