package app

import (
	"context"
	"errors"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// Cancelling a tree: a run, everything it started, and the work any of them
// deferred.
//
// It is a command of its own beside Cancel, which still stops one run and
// leaves its children working, because both are wanted. It also works on a run
// that has ended, which Cancel refuses: a classificator hands its request to
// another run and is over in seconds, and it is its tree somebody wants gone.
//
// The delivery is Cancel's: a queued run ends here, and one a cluster holds is
// told on the next heartbeat. What a run pushed before that is not undone.

// ErrTreeNotYours is an agent naming a run outside its own tree.
var ErrTreeNotYours = errors.New("app: a run's own token reaches only the tree of that run")

// CancelTree cancels a run and everything below it. It answers with what it
// asked to stop, which is nothing when the whole tree had ended; that is a
// success, and so is asking twice.
//
// Runs the caller's role limit does not reach go on, and RunTree.Partial says
// so. The caller learns that they exist and nothing else: reporting a tree as
// stopped while part of it is spending money is the worse of the two answers.
func (s *Service) CancelTree(ctx context.Context, id runv1.ULID, caller *store.Run, by, via, reason string,
	access Access) (store.RunTree, error) {

	if err := s.checkTree(ctx, id, caller, access); err != nil {
		return store.RunTree{}, err
	}
	tree, err := s.store.CancelTree(ctx, store.TreeCancel{
		Root: id, By: by, ActorKind: actorKindFor(via), Reason: reason, Grace: 30, Roles: access.Roles,
	})
	if err != nil {
		return store.RunTree{}, err
	}
	s.log.Info("cancellation of a run tree requested", "run", id, "by", by,
		"runs", len(tree.Runs), "deferred", len(tree.Deferred), "partial", tree.Partial)
	return tree, nil
}

// LiveTree is what CancelTree would stop if it were called now.
func (s *Service) LiveTree(ctx context.Context, id runv1.ULID, caller *store.Run, access Access) (store.RunTree, error) {
	if err := s.checkTree(ctx, id, caller, access); err != nil {
		return store.RunTree{}, err
	}
	return s.store.LiveTree(ctx, id, access.Roles)
}

// checkTree is who may name a run as the top of a tree. An agent may name its
// own run or any below it, so one that a repository's prompt injection took
// over cannot stop work it did not start.
func (s *Service) checkTree(ctx context.Context, id runv1.ULID, caller *store.Run, access Access) error {
	if _, err := s.Run(ctx, id, access.rolesOnly()); err != nil {
		return err
	}
	if caller == nil {
		return nil
	}
	own, err := s.store.InTree(ctx, caller.ID, id)
	if err != nil {
		return err
	}
	if !own {
		return ErrTreeNotYours
	}
	return nil
}

// treeCancelled refuses a child of a run that was cancelled with its tree. It
// is an invalid request like the child limit, so that every caller of admission
// already answers it, a deferred run's fire included.
func treeCancelled() error {
	return &run.InvalidRequestError{Field: "parent_run_id",
		Detail: "this run was cancelled together with everything it started, and cannot start more"}
}
