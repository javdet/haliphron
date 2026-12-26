-- Which roles a run may start others under.
--
-- An agent works on text it did not write. A reviewer that a repository's prompt
-- injection took over can call run_agent, and without a bound it can name the
-- one role that holds production secrets. A role says in its spec which roles
-- its runs may start (canStart), and runs.startable_roles is what that came to
-- for one run, recorded once by InsertRun: the role's own list, and for a role
-- without one the list of the run that started it. Were a role without a list
-- free, the reviewer would start such a role and have it start the rest.
--
-- NULL is no bound, and an empty list is a bound that reaches nothing, so
-- unlike allowed_roles it may be empty. It is a column of its own because
-- allowed_roles also bounds what a run reads, and this bounds only what it starts.
--
-- It is recorded and not looked up along the lineage because an ancestor's row
-- is deleted by retention while its descendants still run, and a bound that
-- goes with the row is a bound that opens by itself.

-- +goose Up
ALTER TABLE runs ADD COLUMN startable_roles text[];

-- +goose StatementBegin
CREATE FUNCTION runs_startable_roles_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION 'run %: startable_roles is immutable', OLD.id
    USING ERRCODE = 'integrity_constraint_violation';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER runs_startable_roles_guard BEFORE UPDATE OF startable_roles ON runs
  FOR EACH ROW
  WHEN (OLD.startable_roles IS DISTINCT FROM NEW.startable_roles)
  EXECUTE FUNCTION runs_startable_roles_guard();

-- +goose Down
DROP TRIGGER runs_startable_roles_guard ON runs;
DROP FUNCTION runs_startable_roles_guard();
ALTER TABLE runs DROP COLUMN startable_roles;
