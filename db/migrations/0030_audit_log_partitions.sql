-- The audit log, partitioned by month, so that its retention gives the space
-- back.
--
-- audit_log only grows: a record for every admitted run, every alert fired,
-- every deletion — retention of runs itself writes one per run it removes.
-- Rows could be deleted, but under MVCC a DELETE leaves dead tuples whose
-- space vacuum makes reusable inside the same file and never returns (0018
-- says the rest). So the table is partitioned by RANGE on at, one UTC month
-- per partition, and retention drops whole months: HALIPHRON_AUDIT_RETENTION,
-- zero by default, which keeps every record for ever, as before this
-- migration. The backend's audit maintenance (backend/store/auditlog.go)
-- creates the months ahead of need, standalone and then ATTACHed for the same
-- reason as run_notes, and drops the months wholly older than the retention.
--
-- What is already there is not copied. The existing table becomes one
-- partition, audit_log_until_YYYYMM, holding everything before the first day
-- of the month after this migration ran. A validated CHECK that implies the
-- partition bound is added first, which lets ATTACH skip its own scan; the
-- CHECK is redundant once the table is a partition and is dropped. No row is
-- rewritten and no index is built: the partition keeps its primary key and
-- its two indexes, which the parent's indexes adopt as their partitions.
--
-- The parent has no primary key. PostgreSQL would require it to include at,
-- and the old table's key on id alone could not then stay, so keeping one
-- would mean building a new unique index over every existing record inside
-- this migration. Nothing needs global uniqueness of id: no foreign key
-- points here, no statement conflicts on it, and identifiers are ULIDs minted
-- by the backend. Each partition carries a primary key on id of its own,
-- which is also its replica identity.
--
-- The append-only trigger moves to the parent, which clones it into every
-- partition, present and future (BEFORE row triggers on a partitioned table
-- need PostgreSQL 13; this schema needs 16).

-- +goose Up
-- +goose StatementBegin
DO $$
DECLARE
  bound  timestamptz;
  legacy text;
BEGIN
  -- The first day of the month after the newest record, or after now if no
  -- record is newer. A record dated in the future by a skewed clock still
  -- falls inside the bound, and the CHECK below cannot fail on it.
  SELECT (date_trunc('month', greatest(now(), coalesce(max(at), now())) AT TIME ZONE 'UTC')
          + interval '1 month') AT TIME ZONE 'UTC'
    INTO bound FROM audit_log;
  legacy := 'audit_log_until_' || to_char(bound AT TIME ZONE 'UTC', 'YYYYMM');

  DROP TRIGGER audit_log_no_update ON audit_log;
  EXECUTE format('ALTER TABLE audit_log RENAME TO %I', legacy);
  EXECUTE format('ALTER INDEX audit_log_pkey RENAME TO %I', legacy || '_pkey');
  EXECUTE format('ALTER INDEX audit_log_at RENAME TO %I', legacy || '_at');
  EXECUTE format('ALTER INDEX audit_log_run RENAME TO %I', legacy || '_run');

  -- LIKE copies the columns, their defaults and the three CHECKs under their
  -- names, which ATTACH requires every partition to carry.
  EXECUTE format('CREATE TABLE audit_log (LIKE %I INCLUDING DEFAULTS INCLUDING CONSTRAINTS)
                  PARTITION BY RANGE (at)', legacy);
  CREATE INDEX audit_log_at ON audit_log (at DESC);
  CREATE INDEX audit_log_run ON audit_log (run_id, at DESC) WHERE run_id IS NOT NULL;
  CREATE TRIGGER audit_log_no_update BEFORE UPDATE ON audit_log
    FOR EACH ROW EXECUTE FUNCTION audit_log_append_only();

  EXECUTE format('ALTER TABLE %I ADD CONSTRAINT audit_log_legacy_bound CHECK (at < %L)',
                 legacy, bound);
  EXECUTE format('ALTER TABLE audit_log ATTACH PARTITION %I FOR VALUES FROM (MINVALUE) TO (%L)',
                 legacy, bound);
  EXECUTE format('ALTER TABLE %I DROP CONSTRAINT audit_log_legacy_bound', legacy);
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- Back to one table. This direction does copy: the records are gathered from
-- every partition into a plain table, which then takes the old name, key,
-- indexes and trigger.
CREATE TABLE audit_log_flat (LIKE audit_log INCLUDING DEFAULTS INCLUDING CONSTRAINTS);
INSERT INTO audit_log_flat SELECT * FROM audit_log;
DROP TABLE audit_log;
ALTER TABLE audit_log_flat RENAME TO audit_log;
ALTER TABLE audit_log ADD PRIMARY KEY (id);
CREATE INDEX audit_log_at ON audit_log (at DESC);
CREATE INDEX audit_log_run ON audit_log (run_id, at DESC) WHERE run_id IS NOT NULL;
CREATE TRIGGER audit_log_no_update BEFORE UPDATE ON audit_log
  FOR EACH ROW EXECUTE FUNCTION audit_log_append_only();
