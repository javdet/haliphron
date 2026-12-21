-- The installation's list of allowed repositories.
--
-- Whoever may start a run names its repository, and the agent works in what
-- that repository says. repository_policy is an admin's list of the
-- repositories, or owners and groups of them, that runs may name; with it on,
-- admission refuses any other, and a run already queued that names one is
-- failed when it is leased rather than started.
--
-- One row per tenant, saved from the UI's Settings page or PUT
-- /api/v1/repository-policy, and read on every admission and every poll that
-- leases, with no cache: a value saved on one replica applies to the next
-- request on all of them. No row is the list off, as it was before this table.
--
-- Its own table rather than a column of run_limits: saving one must not pin
-- the other's default.
--
-- allowed holds entries as run.AllowedRepoEntry returns them — host/path,
-- case-folded, no scheme. The app layer refuses anything else first; the
-- CHECKs here are the last word on the shape that matters: a list that is on
-- is never empty, because an empty list that is on is an installation that
-- starts nothing, and the bound matches run.MaxAllowedRepoEntries.
--
-- A save appends repository_policy.saved to the audit log in its own
-- transaction, with the list before and after.

-- +goose Up
CREATE TABLE repository_policy (
  tenant_id  uuid        PRIMARY KEY DEFAULT '00000000-0000-0000-0000-000000000000',
  enabled    boolean     NOT NULL,
  allowed    text[]      NOT NULL DEFAULT '{}'
             CHECK (cardinality(allowed) <= 1000 AND array_position(allowed, NULL) IS NULL),
  updated_by text        NOT NULL,
  updated_at timestamptz NOT NULL DEFAULT now(),
  CHECK (NOT enabled OR cardinality(allowed) > 0)
);

-- +goose Down
DROP TABLE repository_policy;
