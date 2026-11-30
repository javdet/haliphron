-- The environments a cluster can mount.
--
-- An environment is a prepared toolchain a role names — go-1.24, terraform-1.9
-- — that the controller mounts read-only into the agent pod. Its source, a PVC
-- or an image, is the cluster's configuration and never reaches this side; the
-- controller reports only the names it can mount right now, in every
-- heartbeat, and placement puts a run that needs environments only on a
-- cluster whose list holds all of them (`environments @> needed`).
--
-- An empty array, not NULL, for a cluster that has none: a controller that
-- predates the field never reports it, and '{}' contains nothing, so such a
-- cluster is never handed a run that needs an environment. Placement reads the
-- column per run with a containment test against a handful of clusters, which
-- needs no index.

-- +goose Up
ALTER TABLE clusters
  ADD COLUMN environments text[] NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE clusters
  DROP COLUMN environments;
