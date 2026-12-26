package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// A run's tree: the run, everything it started, everything those started, and
// the deferred runs any of them left waiting (migration 0040).
//
// Cancelling one is kill for a process group, with the two problems kill has.
// The group outlives its leader, so membership is read from runs.lineage, which
// survives the end and the deletion of an ancestor. And a member may be forking
// while the signal is sent, so the command marks every row it reaches under the
// row's lock, and InsertRun and InsertDeferred check the parent's mark under
// the same lock (lockParent).

// TreeMember is one run of a tree.
type TreeMember struct {
	ID          runv1.ULID
	ParentRunID runv1.ULID
	Role        string
	Status      string

	phase runv1.Phase
}

// live reports whether the run has not ended, by the rule RequestCancel uses.
func (m TreeMember) live() bool {
	return !m.phase.IsTerminal() && !isTerminalStatus(m.Status)
}

// RunTree is the part of a tree that is not over: the runs that have not ended
// and the deferred runs still waiting.
type RunTree struct {
	Runs     []TreeMember
	Deferred []runv1.ULID
	// Partial says that something in the tree is not over and is outside the
	// caller's role limit, so it is not in the lists and was not cancelled.
	Partial bool
}

// TreeCancel is a request to cancel a tree.
type TreeCancel struct {
	Root      runv1.ULID
	By        string
	ActorKind string
	Reason    string
	Grace     int32
	// Roles is the caller's role limit, nil for none.
	Roles []string
}

// treeQueryer is what both a transaction and the pool can do.
type treeQueryer interface {
	queryer
	rowsQueryer
}

// ErrTreeCancelled is a run, or a deferred run, that a cancelled run tried to
// start.
var ErrTreeCancelled = errors.New("store: the parent run was cancelled with its tree")

// inTree keeps the runs r of the tree below $1, $1 included. The first element
// of a lineage is the root, which is what runs_tree indexes.
const inTree = `(r.id = $1::text
	OR (cardinality(r.lineage) > 0
	    AND r.lineage[1] = (SELECT coalesce(t.lineage[1], t.id) FROM runs t WHERE t.id = $1::text)
	    AND $1::text = ANY(r.lineage::text[])))`

// InTree reports whether a run is root or descends from it.
func (s *Store) InTree(ctx context.Context, root, id runv1.ULID) (bool, error) {
	var in bool
	if err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM runs
		               WHERE id = $2::text AND (id = $1::text OR $1::text = ANY(lineage::text[])))`,
		root, id).Scan(&in); err != nil {
		return false, fmt.Errorf("store: is %s in the tree of %s: %w", id, root, err)
	}
	return in, nil
}

// LiveTree reads what CancelTree would stop. It takes no lock, so it is a
// preview and not a promise.
func (s *Store) LiveTree(ctx context.Context, root runv1.ULID, roles []string) (RunTree, error) {
	members, err := treeMembers(ctx, s.db, root, nil, "")
	if err != nil {
		return RunTree{}, err
	}
	if len(members) == 0 {
		return RunTree{}, ErrNotFound
	}
	reached, out := splitTree(members, roles)

	rows, err := s.db.QueryContext(ctx, `
		SELECT id FROM deferred_runs
		WHERE parent_run_id = ANY($1::text[]) AND state IN `+waitingStates+` ORDER BY id`, ulidArray(reached))
	if err != nil {
		return RunTree{}, fmt.Errorf("store: waiting deferred runs of the tree of %s: %w", root, err)
	}
	out.Deferred, err = scanIDs(rows)
	rows.Close()
	if err != nil {
		return RunTree{}, err
	}
	if !out.Partial {
		out.Partial, err = waitingOutside(ctx, s.db, members, reached)
	}
	return out, err
}

// CancelTree cancels a run, every run below it, and every deferred run they
// left waiting, in one transaction. The run itself may be over, and repeating
// the command is harmless.
//
// A run under another role than the caller's limit reaches is left alone, mark
// included, and RunTree.Partial says when that left something going.
//
// Several statements elsewhere update more than one run at a time, in no
// particular order (the ack and lease expiries), and this holds many rows at
// once: a deadlock is possible, PostgreSQL resolves it by failing one side, and
// this side starts again.
func (s *Store) CancelTree(ctx context.Context, c TreeCancel) (RunTree, error) {
	const tries = 3
	var (
		out RunTree
		err error
	)
	for range tries {
		err = s.inTx(ctx, func(tx *sql.Tx) (err error) {
			out, err = cancelTree(ctx, tx, c)
			return err
		})
		if !isDeadlock(err) {
			break
		}
	}
	return out, err
}

func cancelTree(ctx context.Context, tx *sql.Tx, c TreeCancel) (RunTree, error) {
	members, err := lockTree(ctx, tx, c.Root)
	if err != nil {
		return RunTree{}, err
	}
	reached, out := splitTree(members, c.Roles)
	c.Reason = truncate(c.Reason, 1024)

	// Everything reached, ended runs included: the mark is what refuses the
	// child being started right now, and what stops a Failed run whose
	// controller is about to try again.
	if _, err := tx.ExecContext(ctx, `
		UPDATE runs SET
			tree_cancelled_at  = COALESCE(tree_cancelled_at, now()),
			tree_cancelled_by  = $2,
			tree_cancel_reason = $3
		WHERE id = ANY($1::text[])`,
		ulidArray(reached), c.By, nullString(c.Reason)); err != nil {
		return RunTree{}, fmt.Errorf("store: mark the tree of %s: %w", c.Root, err)
	}

	var queued, running []runv1.ULID
	for _, m := range out.Runs {
		if m.Status == clusterv1.StatusQueued {
			queued = append(queued, m.ID)
		} else {
			running = append(running, m.ID)
		}
	}
	if err := cancelQueued(ctx, tx, queued, c.By, c.Reason, c.Grace); err != nil {
		return RunTree{}, err
	}
	if err := requestCancel(ctx, tx, running, c.By, c.Reason, c.Grace); err != nil {
		return RunTree{}, err
	}
	for i := range out.Runs {
		m := &out.Runs[i]
		if err := appendAudit(ctx, tx, AuditEntry{
			Actor: c.By, ActorKind: c.ActorKind, Action: AuditRunCancelled,
			SubjectKind: "run", SubjectID: string(m.ID), RunID: m.ID,
			Payload: map[string]any{"reason": c.Reason, "status": m.Status, "tree": string(c.Root)},
		}); err != nil {
			return RunTree{}, err
		}
		if m.Status == clusterv1.StatusQueued {
			m.Status = clusterv1.StatusCancelled
		}
	}

	// After the runs' locks, which is the order a fire takes them in.
	if out.Deferred, err = cancelDeferredOf(ctx, tx, reached, c); err != nil {
		return RunTree{}, err
	}
	if !out.Partial {
		if out.Partial, err = waitingOutside(ctx, tx, members, reached); err != nil {
			return RunTree{}, err
		}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE api_tokens SET revoked_at = now()
		WHERE run_id = ANY($1::text[]) AND revoked_at IS NULL`, ulidArray(reached)); err != nil {
		return RunTree{}, fmt.Errorf("store: revoke the tokens of the tree of %s: %w", c.Root, err)
	}

	return out, appendAudit(ctx, tx, AuditEntry{
		Actor: c.By, ActorKind: c.ActorKind, Action: AuditRunTreeCancelled,
		SubjectKind: "run", SubjectID: string(c.Root), RunID: c.Root,
		Payload: map[string]any{"reason": c.Reason, "runs": len(out.Runs),
			"deferred": len(out.Deferred), "partial": out.Partial},
	})
}

// lockTree locks every run of the tree, ended ones included, and returns them.
//
// One pass is not enough. A child inserted while the first pass waited for its
// parent's lock is not in that pass's snapshot, so the tree is read again until
// a pass finds nothing new. That ends: once a run is locked here, no child of it
// can be inserted until this transaction does.
func lockTree(ctx context.Context, tx *sql.Tx, root runv1.ULID) ([]TreeMember, error) {
	var (
		all   []TreeMember
		known []runv1.ULID
	)
	for {
		found, err := treeMembers(ctx, tx, root, known, "FOR UPDATE OF r")
		if err != nil {
			return nil, err
		}
		if len(found) == 0 {
			break
		}
		for _, m := range found {
			known = append(known, m.ID)
		}
		all = append(all, found...)
	}
	if len(all) == 0 {
		return nil, ErrNotFound
	}
	return all, nil
}

func treeMembers(ctx context.Context, q treeQueryer, root runv1.ULID, except []runv1.ULID, lock string) ([]TreeMember, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT r.id, coalesce(r.parent_run_id::text, ''), coalesce(r.role_name, ''), r.status,
		       coalesce(r.observed_phase::text, '')
		FROM runs r
		WHERE `+inTree+` AND NOT (r.id = ANY($2::text[]))
		ORDER BY r.id `+lock, root, ulidArray(except))
	if err != nil {
		return nil, fmt.Errorf("store: read the tree of %s: %w", root, err)
	}
	defer rows.Close()

	var out []TreeMember
	for rows.Next() {
		var m TreeMember
		if err := rows.Scan(&m.ID, &m.ParentRunID, &m.Role, &m.Status, &m.phase); err != nil {
			return nil, fmt.Errorf("store: scan a run of the tree of %s: %w", root, err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// splitTree applies a role limit: the ids it reaches, ended runs included, and
// the live runs among them.
func splitTree(members []TreeMember, roles []string) ([]runv1.ULID, RunTree) {
	var (
		reached []runv1.ULID
		out     RunTree
	)
	for _, m := range members {
		if !RoleAllowed(roles, m.Role) {
			out.Partial = out.Partial || m.live()
			continue
		}
		reached = append(reached, m.ID)
		if m.live() {
			out.Runs = append(out.Runs, m)
		}
	}
	return reached, out
}

// waitingOutside reports whether a run the limit does not reach left a deferred
// run waiting.
func waitingOutside(ctx context.Context, q treeQueryer, members []TreeMember, reached []runv1.ULID) (bool, error) {
	if len(members) == len(reached) {
		return false, nil
	}
	all := make([]runv1.ULID, 0, len(members))
	for _, m := range members {
		all = append(all, m.ID)
	}
	var waiting bool
	if err := q.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM deferred_runs
		               WHERE state IN `+waitingStates+` AND parent_run_id = ANY($1::text[])
		                 AND NOT (parent_run_id = ANY($2::text[])))`,
		ulidArray(all), ulidArray(reached)).Scan(&waiting); err != nil {
		return false, fmt.Errorf("store: deferred runs outside a role limit: %w", err)
	}
	return waiting, nil
}

// cancelDeferredOf ends the waiting rows of the given runs. A row being fired
// at this moment has either committed its run, which lockTree then found, or is
// waiting for the parent's lock and will be refused.
func cancelDeferredOf(ctx context.Context, tx *sql.Tx, parents []runv1.ULID, c TreeCancel) ([]runv1.ULID, error) {
	reason := truncate(fmt.Sprintf("cancelled by %s with the tree of run %s", c.By, c.Root), 1024)
	rows, err := tx.QueryContext(ctx, `
		UPDATE deferred_runs SET state = 'cancelled', reason = $2, finished_at = now()
		WHERE parent_run_id = ANY($1::text[]) AND state IN `+waitingStates+`
		RETURNING id, parent_run_id`, ulidArray(parents), reason)
	if err != nil {
		return nil, fmt.Errorf("store: cancel the deferred runs of the tree of %s: %w", c.Root, err)
	}
	defer rows.Close()

	var ids, of []runv1.ULID
	for rows.Next() {
		var id, parent runv1.ULID
		if err := rows.Scan(&id, &parent); err != nil {
			return nil, fmt.Errorf("store: scan a cancelled deferred run: %w", err)
		}
		ids, of = append(ids, id), append(of, parent)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()

	for i, id := range ids {
		if err := appendAudit(ctx, tx, AuditEntry{
			Actor: c.By, ActorKind: c.ActorKind, Action: AuditDeferredCancelled,
			SubjectKind: "deferred_run", SubjectID: string(id), RunID: of[i],
			Payload: map[string]any{"parent_run_id": string(of[i]), "state": DeferredCancelled,
				"reason": reason, "tree": string(c.Root)},
		}); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

// lockParent takes the parent's row lock for the insert of a child or of a
// deferred run, and refuses a parent that was cancelled with its tree. The lock
// is what makes the check mean anything: CancelTree marks under the same one.
//
// A parent that no longer exists is not refused here; the insert's foreign key
// does that.
func lockParent(ctx context.Context, tx *sql.Tx, parent runv1.ULID) error {
	var cancelled bool
	err := tx.QueryRowContext(ctx,
		`SELECT tree_cancelled_at IS NOT NULL FROM runs WHERE id = $1 FOR UPDATE`, parent).Scan(&cancelled)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("store: lock parent %s: %w", parent, err)
	case cancelled:
		return ErrTreeCancelled
	}
	return nil
}
