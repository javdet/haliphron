-- A failed attempt its controller will retry is not the end of the run.
--
-- The controller reports the failed attempt's terminal phase and holds it
-- through the pause before the next attempt, so the run is Failed (or TimedOut,
-- when the Job's own deadline fired) for up to a few minutes and then runs
-- again. runs_release_locks took that for the end and released the run's locks:
-- a deferred run waiting for one started on infrastructure the next attempt was
-- about to work on, and the run lost its place in the order.
--
-- run_may_be_retried is the controller's own rule (shouldRetry in
-- controller/agentrun and dockerhost/reconcile): infra and git, while attempts
-- are left. An attempt is raised only by such a retry, so attempt n has had n-1.
-- The status must be the one the controller observed: a run the backend failed
-- by itself has no controller to retry it. It is one function because the
-- trigger, the token revocation and the rule for a settled result must agree;
-- test/backend compares it with runv1.FailureClass.Retriable.
--
-- The pause may never end: the controller is gone, or a cancel reached it. The
-- backend gives up on a retry some time after finished_at
-- (store.LocalRetryGrace), and the sweeper releases the locks then.

-- +goose Up
-- +goose StatementBegin
CREATE FUNCTION run_may_be_retried(status text, observed_phase text, failure_class text,
                                   attempt integer, spec jsonb) RETURNS boolean
LANGUAGE sql IMMUTABLE AS $$
  SELECT coalesce(status IN ('Failed', 'TimedOut')
                  AND observed_phase = status
                  AND failure_class IN ('infra', 'git')
                  AND attempt <= coalesce((spec #>> '{retry,maxInfraRetries}')::integer, 3), false)
$$;
-- +goose StatementEnd

DROP TRIGGER runs_release_locks ON runs;
CREATE TRIGGER runs_release_locks AFTER UPDATE OF status ON runs
  FOR EACH ROW
  WHEN (NEW.status IN ('Succeeded', 'Failed', 'TimedOut', 'Cancelled')
        AND OLD.status IS DISTINCT FROM NEW.status
        AND NOT run_may_be_retried(NEW.status, NEW.observed_phase, NEW.failure_class, NEW.attempt, NEW.spec))
  EXECUTE FUNCTION release_locks_on_terminal();

-- +goose Down
DROP TRIGGER runs_release_locks ON runs;
CREATE TRIGGER runs_release_locks AFTER UPDATE OF status ON runs
  FOR EACH ROW
  WHEN (NEW.status IN ('Succeeded', 'Failed', 'TimedOut', 'Cancelled')
        AND OLD.status IS DISTINCT FROM NEW.status)
  EXECUTE FUNCTION release_locks_on_terminal();
DROP FUNCTION run_may_be_retried(text, text, text, integer, jsonb);
