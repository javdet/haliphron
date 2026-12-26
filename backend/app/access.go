package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
	"github.com/automagicops/haliphron/backend/run"
	"github.com/automagicops/haliphron/backend/store"
)

// Role limits: the part of a caller's authority that is about roles.
//
// A token may be limited to a list of roles, so that a team holding it sees
// and starts only the roles it works with. The scopes still say what kind of
// thing a token may do; the limit says to which runs. A limited token reaches
// the runs admitted under one of its roles and nothing else — not the runs of
// other roles, and not runs without a role, which are runs configured by hand.
//
// The rule is applied here, in every use case that reads or acts on a run, a
// role, a schedule, a deferred run or an alert receiver, and never in a
// listener: the REST path and the MCP path must not reach different runs with
// the same token. A run the limit does not reach is not found rather than
// forbidden, so a limited token does not learn which runs exist.
//
// A run's own token is held to the limit its run was admitted under
// (runs.allowed_roles), which a child takes from its parent in InsertRun. That
// is what stops a team limited to one role from reaching every other through
// the run_agent calls of an agent it started.

// Access is what a caller reaches: a role limit, and for a run's own token the
// runs that run may read.
type Access struct {
	// Roles is the limit, nil for none. A limit that is set is never empty.
	Roles []string
	// Caller is the run whose own token is asking, nil for anybody else. It
	// reads itself, the runs it started, and the runs it was started to
	// continue after (store.Run.ReadableRuns) — nothing else, or one
	// compromised agent reads every result in the installation. The rule is
	// here and not in a listener because the pod's token opens REST and MCP
	// alike.
	Caller *store.Run
}

// Unlimited is the access of a caller with no role limit: an admin's or an
// unlimited token, and the platform's own loops.
var Unlimited = Access{}

// AccessOf is the access of an authenticated caller. A per-run token is held
// to its run's limit rather than to anything stored on the token.
func AccessOf(token store.Token, parent *store.Run) Access {
	if parent != nil {
		return Access{Roles: parent.AllowedRoles, Caller: parent}
	}
	return Access{Roles: token.AllowedRoles}
}

// Limited reports whether the access has a role limit.
func (a Access) Limited() bool { return a.Roles != nil }

// bounded reports whether some run may be out of the access's reach, so that
// a use case which would not otherwise read the run has to.
func (a Access) bounded() bool { return a.Limited() || a.Caller != nil }

// rolesOnly is the access without the bound on what an agent reads, for the
// commands that have a rule of their own about whose runs an agent may name:
// Cancel, and the tree commands, which reach any depth.
func (a Access) rolesOnly() Access { return Access{Roles: a.Roles} }

// reads reports whether the access reaches a run.
func (a Access) reads(r store.Run) bool {
	if !a.AllowsRole(r.Role) {
		return false
	}
	return a.Caller == nil || r.ID == a.Caller.ID || r.ParentRunID == a.Caller.ID ||
		slices.Contains(a.Caller.ReadableRuns, r.ID)
}

// AllowsRole reports whether the limit reaches a role. The empty role, a run
// without one, is reached only without a limit.
func (a Access) AllowsRole(role string) bool { return store.RoleAllowed(a.Roles, role) }

// RoleNotPermittedError is a run asked for under a role the caller's limit
// does not reach, or without a role by a caller that has a limit.
type RoleNotPermittedError struct {
	Role    string
	Allowed []string
}

func (e *RoleNotPermittedError) Error() string {
	limit := strings.Join(e.Allowed, ", ")
	if e.Role == "" {
		return fmt.Sprintf("this token is limited to the roles %s; name one of them as the role", limit)
	}
	return fmt.Sprintf("this token is limited to the roles %s, and %q is not one of them", limit, e.Role)
}

// NotStartableError is a role the calling run may not start others under: its
// own role's canStart, or the one it inherited, does not name it.
type NotStartableError struct {
	Role string
	// Own is set when Role is the calling run's own, which is also what a
	// request that names none gets.
	Own       bool
	Startable []string
}

func (e *NotStartableError) Error() string {
	if len(e.Startable) == 0 {
		return "this run may not start other runs"
	}
	what := fmt.Sprintf("this run may start others only under the roles %s", strings.Join(e.Startable, ", "))
	switch {
	case e.Role == "":
		return what + "; name one of them as the role"
	case e.Own:
		return what + fmt.Sprintf(", and %q, its own role, is not one of them; name one of them as the role", e.Role)
	}
	return what + fmt.Sprintf(", and %q is not one of them", e.Role)
}

// checkStartable holds a child to what its parent may start. The limit is the
// one recorded on the parent when it was admitted (runs.startable_roles), read
// here from its row rather than taken from the request, so that no transport
// can leave it out.
func (s *Service) checkStartable(ctx context.Context, req run.SubmitRequest) error {
	parent, err := s.store.RunByID(ctx, req.ParentRunID)
	if err != nil {
		return err
	}
	if store.RoleAllowed(parent.StartableRoles, req.Role) {
		return nil
	}
	// Worth a line of its own: an agent reaching for a role it was not given
	// is what a prompt injection looks like from here. The name is the agent's
	// text, so it is cut to the length a role's name may have.
	s.log.Warn("a run was refused: its parent may not start runs under this role",
		"parent", parent.ID, "parentRole", parent.Role, "role", fmt.Sprintf("%.253s", req.Role))
	return &NotStartableError{Role: req.Role, Own: req.Role == parent.Role, Startable: parent.StartableRoles}
}

// checkRole refuses a request whose role the limit does not reach. It runs
// before the role is looked up, so a limited caller is not told whether a role
// outside its limit exists.
func checkRole(limit []string, role string) error {
	if store.RoleAllowed(limit, role) {
		return nil
	}
	return &RoleNotPermittedError{Role: role, Allowed: limit}
}

// ---------------------------------------------------------------------------
// roles
// ---------------------------------------------------------------------------

// ErrConfigurationFromAgent is a run's own token reading what an operator
// configured: a role's spec, a schedule or an alert receiver.
//
// They hold system prompts, env values and MCP server addresses, and say what
// else in the installation is worth reaching. The pod's token carries runs:read
// for the results of its children, so the scope alone does not stop it, and the
// token opens REST and MCP alike, so the refusal is here.
var ErrConfigurationFromAgent = errors.New("app: a run's own token cannot read the platform's configuration")

// Roles lists the live roles the access reaches, by name. A run's own token is
// choosing one for a child: it gets the names and what each is for, and nothing
// of how it is configured.
func (s *Service) Roles(ctx context.Context, access Access) ([]store.Role, error) {
	roles, err := s.store.ListRoles(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]store.Role, 0, len(roles))
	for _, r := range roles {
		if !access.AllowsRole(r.Name) {
			continue
		}
		if access.Caller != nil {
			// One it may not start is not a choice worth offering.
			if !store.RoleAllowed(access.Caller.StartableRoles, r.Name) {
				continue
			}
			if r, err = roleForAgent(r); err != nil {
				return nil, err
			}
		}
		out = append(out, r)
	}
	return out, nil
}

// roleForAgent is a role with everything but its name and description left out.
func roleForAgent(r store.Role) (store.Role, error) {
	spec, err := json.Marshal(map[string]string{"description": RoleDescription(r)})
	if err != nil {
		return store.Role{}, fmt.Errorf("describe role %s: %w", r.Name, err)
	}
	return store.Role{Name: r.Name, Spec: spec, UpdatedAt: r.UpdatedAt, Revision: r.Revision}, nil
}

// Role reads one live role. A role the access does not reach is not found.
func (s *Service) Role(ctx context.Context, name string, access Access) (store.Role, error) {
	if access.Caller != nil {
		return store.Role{}, ErrConfigurationFromAgent
	}
	if !access.AllowsRole(name) {
		return store.Role{}, store.ErrNotFound
	}
	return s.store.RoleByName(ctx, name)
}

// ---------------------------------------------------------------------------
// tokens
// ---------------------------------------------------------------------------

// TokenInput is a service token as an operator asks for one.
type TokenInput struct {
	Name    string
	Scopes  []string
	Subject string
	// AllowedRoles limits the token to these roles; nil is every role.
	AllowedRoles []string
	TTL          time.Duration
}

// CreateToken validates and issues a service token. The secret is in the
// returned token and nowhere else.
func (s *Service) CreateToken(ctx context.Context, in TokenInput, by string) (store.Token, error) {
	if in.Name == "" {
		return store.Token{}, &run.InvalidRequestError{Field: "name", Detail: "a name is required"}
	}
	if len(in.Scopes) == 0 {
		return store.Token{}, &run.InvalidRequestError{Field: "scopes", Detail: "a token with no scopes can do nothing"}
	}
	for _, scope := range in.Scopes {
		switch scope {
		case store.ScopeRunsRead, store.ScopeRunsWrite, store.ScopeRolesRead, store.ScopeAdmin:
		case "roles:write":
			// Named rather than "unknown": a script that minted it under
			// 0.8.2 is owed what replaced it.
			return store.Token{}, &run.InvalidRequestError{Field: "scopes", Detail: "roles:write was removed: " +
				"only an admin token changes a role; propose a change through an AgentRole manifest, and use roles:read to read roles"}
		default:
			return store.Token{}, &run.InvalidRequestError{Field: "scopes", Detail: "unknown scope " + scope}
		}
	}
	roles, err := s.validateRoleLimit(ctx, in.AllowedRoles, slices.Contains(in.Scopes, store.ScopeAdmin))
	if err != nil {
		return store.Token{}, err
	}
	return s.store.CreateToken(ctx, store.Token{
		Name: in.Name, Kind: store.TokenKindService, Scopes: in.Scopes,
		Subject: in.Subject, AllowedRoles: roles, CreatedBy: by,
	}, in.TTL)
}

// SetTokenRoles replaces the role limit of a user or service token; nil lifts
// it. The change reaches the token's next request, and runs it already started
// keep the limit they were admitted under.
func (s *Service) SetTokenRoles(ctx context.Context, id runv1.ULID, roles []string, by string) (store.Token, error) {
	// The admin check is the store's, read in the transaction that writes:
	// the scopes are fixed, but a check made before it on a separate read is
	// a check about some other moment.
	roles, err := s.validateRoleLimit(ctx, roles, false)
	if err != nil {
		return store.Token{}, err
	}
	t, err := s.store.SetTokenRoles(ctx, id, roles, by)
	if errors.Is(err, store.ErrAdminTokenUnlimited) {
		return store.Token{}, adminUnlimited()
	}
	return t, err
}

// validateRoleLimit checks a role limit and returns it deduplicated and in
// name order. Every role must exist now: a limit naming a role nobody has
// created is a typo that would otherwise surface as a token that sees nothing.
// A role deleted afterwards stays in the limit, as it stays on its runs.
func (s *Service) validateRoleLimit(ctx context.Context, roles []string, admin bool) ([]string, error) {
	if roles == nil {
		return nil, nil
	}
	if admin {
		return nil, adminUnlimited()
	}
	if len(roles) == 0 {
		return nil, &run.InvalidRequestError{Field: "allowed_roles",
			Detail: "a token limited to no roles can reach nothing; leave allowed_roles out, or null, for every role"}
	}
	out := slices.Clone(roles)
	slices.Sort(out)
	out = slices.Compact(out)
	for _, name := range out {
		if err := RoleName(name); err != nil {
			return nil, &run.InvalidRequestError{Field: "allowed_roles", Detail: err.Error()}
		}
		if _, err := s.store.RoleByName(ctx, name); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil, &run.InvalidRequestError{Field: "allowed_roles",
					Detail: fmt.Sprintf("no role named %q", name)}
			}
			return nil, err
		}
	}
	return out, nil
}

func adminUnlimited() error {
	return &run.InvalidRequestError{Field: "allowed_roles",
		Detail: "an admin token reaches every role and cannot be limited; issue a token without admin"}
}
