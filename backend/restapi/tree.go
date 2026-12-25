package restapi

import (
	"net/http"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/store"
)

// treeResponse is the part of a run's tree that is not over: what cancel-tree
// would stop, or what it just asked to.
type treeResponse struct {
	RunID          string       `json:"run_id"`
	Runs           []treeMember `json:"runs"`
	DeferredRunIDs []string     `json:"deferred_run_ids"`
	// Partial is true when part of the tree is outside the caller's role
	// limit: it is not listed, and cancel-tree leaves it going.
	Partial bool `json:"partial"`
}

type treeMember struct {
	RunID       string `json:"run_id"`
	ParentRunID string `json:"parent_run_id,omitempty"`
	Role        string `json:"role,omitempty"`
	Status      string `json:"status"`
}

// TreeView renders a tree for the public API and for the MCP tool.
func TreeView(id runv1.ULID, tree store.RunTree) treeResponse {
	out := treeResponse{
		RunID: string(id), Partial: tree.Partial,
		Runs:           make([]treeMember, 0, len(tree.Runs)),
		DeferredRunIDs: make([]string, 0, len(tree.Deferred)),
	}
	for _, m := range tree.Runs {
		out.Runs = append(out.Runs, treeMember{
			RunID: string(m.ID), ParentRunID: string(m.ParentRunID), Role: m.Role, Status: m.Status,
		})
	}
	for _, d := range tree.Deferred {
		out.DeferredRunIDs = append(out.DeferredRunIDs, string(d))
	}
	return out
}

func (s *Server) runTree(w http.ResponseWriter, r *http.Request, c caller) {
	id := runv1.ULID(r.PathValue("id"))
	tree, err := s.app.LiveTree(r.Context(), id, c.Parent, c.Access())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusOK, TreeView(id, tree))
}

func (s *Server) cancelTree(w http.ResponseWriter, r *http.Request, c caller) {
	var req cancelRequest
	if _, ok := s.decode(w, r, &req); !ok {
		return
	}
	id := runv1.ULID(r.PathValue("id"))
	tree, err := s.app.CancelTree(r.Context(), id, c.Parent, c.Name(), c.Via(), req.Reason, c.Access())
	if err != nil {
		s.failFor(w, r, err)
		return
	}
	s.write(w, http.StatusAccepted, TreeView(id, tree))
}
