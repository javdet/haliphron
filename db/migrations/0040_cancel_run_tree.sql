-- Cancelling a run together with everything it started.
--
-- A cancel (runs.cancel_requested_at) stops one run. The runs it started go on
-- spending money and pushing code, the work it deferred still starts, and a
-- run that already ended cannot be cancelled at all, though its children may
-- be hours from done. Cancelling a tree is the other command: it reaches a run
-- in any state, every descendant, and every deferred run they left waiting.
--
-- Who is in the tree is read from runs.lineage (0018), not by walking
-- parent_run_id: deleting a run sets its children's parent_run_id to NULL, and
-- a walk would stop at the first ancestor somebody deleted.
--
-- tree_cancelled_at is a mark on each run the command reached, ended ones
-- included, and it does two things that cancel_requested_at cannot:
--
--   - It closes the race with a run that is starting a child at this moment.
--     InsertRun and InsertDeferred take the parent's row lock and refuse a
--     parent that carries the mark, and the command holds the same locks while
--     it marks. A child is either committed before the mark and found by it, or
--     refused after it.
--   - It outlives an attempt. A run that is Failed may come back by itself,
--     because its controller retries an infra failure without asking. The next
--     attempt's first report turns the mark into a cancel request.
--
-- It is not cancel_requested_at set on a run that ended: that column says a
-- live run was asked to stop, and callers read it that way.
--
-- The mark is on the run and not on the tree. An operator's retry clears it for
-- the run retried, which may then start children again; the others keep theirs.

-- +goose Up
ALTER TABLE runs
  ADD COLUMN tree_cancelled_at  timestamptz,
  ADD COLUMN tree_cancelled_by  text,
  ADD COLUMN tree_cancel_reason text CHECK (length(tree_cancel_reason) <= 1024);

-- lineage[1] is the root of the tree, so this finds a whole tree, and the query
-- then keeps the part below the run it was asked about. A btree on one element
-- rather than a GIN over the array: runs is updated on every report, and trees
-- are small.
CREATE INDEX runs_tree ON runs ((lineage[1])) WHERE cardinality(lineage) > 0;

-- +goose Down
DROP INDEX runs_tree;
ALTER TABLE runs
  DROP COLUMN tree_cancel_reason,
  DROP COLUMN tree_cancelled_by,
  DROP COLUMN tree_cancelled_at;
