-- Roles described by AgentRole manifests.
--
-- One cluster, named by an admin, may send the installation its roles: the
-- manifests in its controller's namespace. clusters.role_source is that naming.
-- It is never taken from the controller's own word, because it is a large thing
-- to hold: a role may name any managed secret under secretEnv, so whoever writes
-- roles can read every secret. One cluster rather than several, so that two
-- manifests never claim one name.
--
-- roles.revision is what the two sides compare. It comes from one sequence for
-- the whole table, so a role deleted and created again never repeats a revision
-- a controller remembers. The trigger raises it on every change of the spec and
-- on deletion, and on nothing else, whichever statement made the change.
--
-- manifest_cluster_id says a manifest describes the role; manifest_revision is
-- the revision the manifest last agreed with. revision <> manifest_revision is
-- therefore "changed through the API since", which is what decides that the
-- manifest is the one to be rewritten.

-- +goose Up
CREATE SEQUENCE role_revision_seq;

ALTER TABLE roles
  ADD COLUMN revision bigint NOT NULL DEFAULT nextval('role_revision_seq'),
  ADD COLUMN updated_by text NOT NULL DEFAULT '',
  ADD COLUMN manifest_cluster_id ulid REFERENCES clusters(id) ON DELETE SET NULL,
  ADD COLUMN manifest_revision bigint;

-- +goose StatementBegin
CREATE FUNCTION roles_next_revision() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  NEW.revision := nextval('role_revision_seq');
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER roles_revision BEFORE UPDATE ON roles
  FOR EACH ROW
  WHEN (OLD.spec IS DISTINCT FROM NEW.spec OR OLD.deleted_at IS DISTINCT FROM NEW.deleted_at)
  EXECUTE FUNCTION roles_next_revision();

ALTER TABLE clusters
  ADD COLUMN role_source boolean NOT NULL DEFAULT false,
  -- A Docker host has no manifests, and a revoked cluster says nothing.
  ADD CONSTRAINT clusters_role_source_kind CHECK (NOT role_source OR runtime_kind = 'kubernetes'),
  ADD CONSTRAINT clusters_role_source_live CHECK (NOT role_source OR status <> 'Revoked');
CREATE UNIQUE INDEX clusters_one_role_source ON clusters (tenant_id) WHERE role_source;

-- +goose Down
DROP INDEX clusters_one_role_source;
ALTER TABLE clusters
  DROP CONSTRAINT clusters_role_source_live,
  DROP CONSTRAINT clusters_role_source_kind,
  DROP COLUMN role_source;
DROP TRIGGER roles_revision ON roles;
DROP FUNCTION roles_next_revision();
ALTER TABLE roles
  DROP COLUMN manifest_revision,
  DROP COLUMN manifest_cluster_id,
  DROP COLUMN updated_by,
  DROP COLUMN revision;
DROP SEQUENCE role_revision_seq;
