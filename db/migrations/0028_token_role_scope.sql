-- Tokens limited to a list of roles.
--
-- An installation hands different teams different tokens, and a team should
-- see and start only the roles it works with. api_tokens.allowed_roles is that
-- list; NULL is every role, which is what every token issued before this
-- migration keeps meaning. A token limited to roles reaches only runs admitted
-- under one of them, and never a run without a role: a run without a role is
-- one the caller configured by hand, which is exactly what the list is there
-- to stop. An admin token is never limited — admin writes roles, and a limit
-- it could lift itself would be decoration.
--
-- runs.allowed_roles is the limit a run was admitted under, recorded once by
-- InsertRun and never changed. It is what the run's own per-run token is held
-- to: without it, a team limited to "planner" starts a planner, and the planner
-- starts any role it likes through run_agent. A root run takes it from the
-- caller's token, a child from its parent's row in the insert statement
-- itself, the way lineage is written, so a chain of agent-started runs can only
-- narrow, never widen. Existing rows are left NULL, which is what they were
-- admitted under.
--
-- schedules.allowed_roles is the limit of whoever last saved the schedule.
-- Its fires are root runs with no caller, and they take it from here.
--
-- The lists hold role names, not identifiers: a run records its role by name
-- (there is deliberately no foreign key from runs.role_name to roles), so a
-- role deleted and created again under the same name is the same role to a
-- token, as it is to the runs.

-- +goose Up
ALTER TABLE api_tokens
  ADD COLUMN allowed_roles text[],
  ADD CONSTRAINT api_tokens_allowed_roles_nonempty
    CHECK (allowed_roles IS NULL OR cardinality(allowed_roles) > 0),
  ADD CONSTRAINT api_tokens_admin_unlimited
    CHECK (allowed_roles IS NULL OR NOT ('admin' = ANY(scopes)));

ALTER TABLE runs
  ADD COLUMN allowed_roles text[],
  ADD CONSTRAINT runs_allowed_roles_nonempty
    CHECK (allowed_roles IS NULL OR cardinality(allowed_roles) > 0);

-- A trigger of its own, like runs_lineage_guard and for the same reason.
-- +goose StatementBegin
CREATE FUNCTION runs_allowed_roles_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION 'run %: allowed_roles is immutable', OLD.id
    USING ERRCODE = 'integrity_constraint_violation';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER runs_allowed_roles_guard BEFORE UPDATE OF allowed_roles ON runs
  FOR EACH ROW
  WHEN (OLD.allowed_roles IS DISTINCT FROM NEW.allowed_roles)
  EXECUTE FUNCTION runs_allowed_roles_guard();

ALTER TABLE schedules
  ADD COLUMN allowed_roles text[],
  ADD CONSTRAINT schedules_allowed_roles_nonempty
    CHECK (allowed_roles IS NULL OR cardinality(allowed_roles) > 0);

-- +goose Down
ALTER TABLE schedules
  DROP CONSTRAINT schedules_allowed_roles_nonempty,
  DROP COLUMN allowed_roles;
DROP TRIGGER runs_allowed_roles_guard ON runs;
DROP FUNCTION runs_allowed_roles_guard();
ALTER TABLE runs
  DROP CONSTRAINT runs_allowed_roles_nonempty,
  DROP COLUMN allowed_roles;
ALTER TABLE api_tokens
  DROP CONSTRAINT api_tokens_admin_unlimited,
  DROP CONSTRAINT api_tokens_allowed_roles_nonempty,
  DROP COLUMN allowed_roles;
