-- Waiting for child runs without a pod.
--
-- A run that starts others and waits for them in its pod holds a slot and
-- spends its own timeout on it, and when every slot is held by a run that
-- waits, the runs waited for have nowhere to start. A deferred run
-- (0015) may now wait for runs too: the parent starts them, writes down what is
-- left to do, and ends; its continuation starts when they are done. It is exec
-- and not wait(2): the continuation is a new run, and what the parent had in
-- memory is gone.
--
-- What it waits for is work, not a run: a run that ended after deferring the
-- rest of its task has not done it. So a waited run counts as done when it, and
-- every run that continues it, has ended with its result collected, and none of
-- them has a row still waiting (backend/store/deferred.go).
--
-- state 'waiting_runs' is 'waiting' for such a row, and callers of the API see
-- 'waiting'. It is a value of its own because of a rolling update: a replica of
-- the previous version fires a row in 'waiting' as soon as its locks are gone,
-- and it does not know that this one waits for anything else.
--
-- One per parent: a run is continued once. It is also what makes a second
-- attempt of the parent, which starts from nothing and defers again, find the
-- first attempt's row rather than add a second continuation.
--
-- runs.readable_runs is what the continuation may read beside its own children:
-- the runs it was started after. Written by InsertRun and by nothing else, and
-- immutable, like lineage and allowed_roles. It is a column and not a join to
-- deferred_runs because that row is deleted with the parent.

-- +goose Up
ALTER TABLE deferred_runs
  ADD COLUMN wait_for_runs ulid[] NOT NULL DEFAULT '{}',
  DROP CONSTRAINT deferred_runs_state_check,
  DROP CONSTRAINT deferred_runs_check,
  DROP CONSTRAINT deferred_runs_check1,
  ADD CONSTRAINT deferred_runs_state_check
    CHECK (state IN ('waiting', 'waiting_runs', 'submitted', 'expired', 'cancelled')),
  ADD CONSTRAINT deferred_runs_waits_for_something
    CHECK (cardinality(wait_for_locks) > 0 OR not_before IS NOT NULL OR cardinality(wait_for_runs) > 0),
  ADD CONSTRAINT deferred_runs_finished_unless_waiting
    CHECK ((state IN ('waiting', 'waiting_runs')) = (finished_at IS NULL)),
  ADD CONSTRAINT deferred_runs_waiting_kind
    CHECK (CASE state WHEN 'waiting' THEN cardinality(wait_for_runs) = 0
                      WHEN 'waiting_runs' THEN cardinality(wait_for_runs) > 0
                      ELSE true END);

CREATE UNIQUE INDEX deferred_runs_one_continuation ON deferred_runs (parent_run_id)
  WHERE state = 'waiting_runs';
-- From a run to the row it was fired from: a chain of continuations is walked
-- upwards when a schedule asks whether its last run's work is over.
CREATE INDEX deferred_runs_run ON deferred_runs (run_id) WHERE run_id IS NOT NULL;

ALTER TABLE runs ADD COLUMN readable_runs ulid[] NOT NULL DEFAULT '{}';
-- Retention asks which runs a live continuation still has to read.
CREATE INDEX runs_readable ON runs (id) WHERE cardinality(readable_runs) > 0;

-- +goose StatementBegin
CREATE FUNCTION runs_readable_runs_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION 'run %: readable_runs is immutable', OLD.id
    USING ERRCODE = 'integrity_constraint_violation';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER runs_readable_runs_guard BEFORE UPDATE OF readable_runs ON runs
  FOR EACH ROW
  WHEN (OLD.readable_runs IS DISTINCT FROM NEW.readable_runs)
  EXECUTE FUNCTION runs_readable_runs_guard();

-- +goose Down
DROP TRIGGER runs_readable_runs_guard ON runs;
DROP FUNCTION runs_readable_runs_guard();
DROP INDEX runs_readable;
ALTER TABLE runs DROP COLUMN readable_runs;

DROP INDEX deferred_runs_run;
DROP INDEX deferred_runs_one_continuation;
-- The previous version has no row that waits for runs alone, waiting or ended.
DELETE FROM deferred_runs WHERE cardinality(wait_for_runs) > 0;
ALTER TABLE deferred_runs
  DROP CONSTRAINT deferred_runs_waiting_kind,
  DROP CONSTRAINT deferred_runs_finished_unless_waiting,
  DROP CONSTRAINT deferred_runs_waits_for_something,
  DROP CONSTRAINT deferred_runs_state_check,
  DROP COLUMN wait_for_runs,
  ADD CONSTRAINT deferred_runs_state_check
    CHECK (state IN ('waiting', 'submitted', 'expired', 'cancelled')),
  ADD CONSTRAINT deferred_runs_check
    CHECK (cardinality(wait_for_locks) > 0 OR not_before IS NOT NULL),
  ADD CONSTRAINT deferred_runs_check1
    CHECK ((state = 'waiting') = (finished_at IS NULL));
