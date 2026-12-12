package run

import (
	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Sessions at admission (architecture §12.5, ADR 40).
//
// Three layers, each only narrowing the one above: the installation's limits,
// then the role, which is what enables a session at all, then the request,
// which may shorten any bound or turn the session off and may raise nothing.
// The result is frozen into spec.session like the rest of the spec.

// The bounds a role gets when it enables a session without stating them.
const (
	DefaultSessionIdleSeconds     = 15 * 60
	DefaultSessionLifetimeSeconds = 2 * 60 * 60
	DefaultSessionTurns           = 20
)

// The installation's limits when configuration states none.
const (
	DefaultSessionMaxIdleSeconds     = 60 * 60
	DefaultSessionMaxLifetimeSeconds = 2 * 60 * 60
	DefaultSessionMaxTurns           = 100
	DefaultSessionMaxOpen            = 10
)

// SessionLimits are the installation's: no role or request goes above them,
// and no more than MaxOpen sessions are open at once.
type SessionLimits struct {
	MaxIdleSeconds     int32
	MaxLifetimeSeconds int32
	MaxTurns           int32
	MaxOpen            int
}

// WithDefaults fills every zero with its default.
func (l SessionLimits) WithDefaults() SessionLimits {
	if l.MaxIdleSeconds <= 0 {
		l.MaxIdleSeconds = DefaultSessionMaxIdleSeconds
	}
	if l.MaxLifetimeSeconds <= 0 {
		l.MaxLifetimeSeconds = DefaultSessionMaxLifetimeSeconds
	}
	if l.MaxTurns <= 0 {
		l.MaxTurns = DefaultSessionMaxTurns
	}
	if l.MaxOpen <= 0 {
		l.MaxOpen = DefaultSessionMaxOpen
	}
	return l
}

// RoleSession is a role's session block. Its presence enables sessions for the
// role's runs; a zero field is the default above.
type RoleSession struct {
	IdleTimeoutSeconds int32
	MaxLifetimeSeconds int32
	MaxTurns           int32
}

// SessionRequest is what a request says about a session: Off for a one-shot
// run of a role that keeps sessions, or bounds below the role's. A zero bound
// is the role's.
type SessionRequest struct {
	Off                bool
	IdleTimeoutSeconds int32
	MaxLifetimeSeconds int32
	MaxTurns           int32
}

// renderSession is spec.session for a request, or nil for a one-shot run.
func renderSession(req SubmitRequest, role *Role, def Defaults) (*runv1.SessionSpec, error) {
	asked := req.Session != nil && !req.Session.Off
	if role == nil || role.Session == nil {
		if asked {
			return nil, invalid("session", "the run's role does not keep a session")
		}
		return nil, nil
	}
	if req.Session != nil && req.Session.Off {
		return nil, nil
	}

	limits := def.Session.WithDefaults()
	spec := &runv1.SessionSpec{
		IdleTimeoutSeconds: pick(role.Session.IdleTimeoutSeconds, DefaultSessionIdleSeconds, limits.MaxIdleSeconds),
		MaxLifetimeSeconds: pick(role.Session.MaxLifetimeSeconds, DefaultSessionLifetimeSeconds, limits.MaxLifetimeSeconds),
		MaxTurns:           pick(role.Session.MaxTurns, DefaultSessionTurns, limits.MaxTurns),
	}
	if asked {
		for _, b := range []struct {
			field string
			want  int32
			have  *int32
		}{
			{"session.idle_timeout_seconds", req.Session.IdleTimeoutSeconds, &spec.IdleTimeoutSeconds},
			{"session.max_lifetime_seconds", req.Session.MaxLifetimeSeconds, &spec.MaxLifetimeSeconds},
			{"session.max_turns", req.Session.MaxTurns, &spec.MaxTurns},
		} {
			switch {
			case b.want < 0:
				return nil, invalid(b.field, "is negative")
			case b.want > *b.have:
				return nil, invalid(b.field, "is %d, above the %d the role allows; a request may only narrow a session",
					b.want, *b.have)
			case b.want > 0:
				*b.have = b.want
			}
		}
	}
	if err := spec.Validate(); err != nil {
		return nil, invalid("session", "%s", err.Error())
	}
	return spec, nil
}

// pick is the role's value, or the default, held under the installation's
// limit.
func pick(role, fallback, limit int32) int32 {
	v := role
	if v <= 0 {
		v = fallback
	}
	if v > limit {
		v = limit
	}
	return v
}
