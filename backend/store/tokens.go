package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// API, MCP and per-run tokens. Only digests are stored.
//
// run-mcp is the class that makes child runs accountable. The token handed to
// a pod carries its run_id and dies with the run, so a run_agent call arriving
// from inside an agent can be attributed to a parent, checked against the depth
// limit and charged to the right budget. A global MCP token makes all three
// impossible at once, which is the detail the original specification missed.

// Token kinds, as the token_kind domain spells them.
const (
	TokenKindUser    = "user"
	TokenKindService = "service"
	TokenKindRunMCP  = "run-mcp"
)

// Scopes. Three matching the three platform roles in v1, and one that shows a
// team its own roles without admin; a fine-grained model is phase 4 and gets a
// table rather than more strings.
//
// roles:read reaches the roles of the token's role limit, every role without
// one, as everything else a limited token does. Nothing short of admin writes a
// role: a role names the plugins, the image and the secrets an agent runs with,
// so whoever can edit one can run any code with them. There was a roles:write
// scope in 0.8.2; migration 0034 turned it into roles:read, and a team proposes
// changes through an AgentRole manifest in a reviewed repository instead.
const (
	ScopeRunsRead  = "runs:read"
	ScopeRunsWrite = "runs:write"
	ScopeRolesRead = "roles:read"
	ScopeAdmin     = "admin"
)

// TokenPrefix tells a platform token from a cluster JWT at a glance, in a log
// line and in a paste into an issue.
const TokenPrefix = "hlt_"

// Token is an issued credential. Secret is set only by Create, and only once.
type Token struct {
	ID      runv1.ULID
	Name    string
	Kind    string
	Scopes  []string
	Subject string
	RunID   runv1.ULID
	// AllowedRoles limits the token to runs admitted under these roles. Nil
	// is every role, and runs without one; a token limited to roles never
	// reaches a run without a role. A per-run token carries none of its own:
	// it is held to its run's runs.allowed_roles instead.
	AllowedRoles []string
	ExpiresAt    *time.Time
	CreatedBy    string
	CreatedAt    time.Time
	RevokedAt    *time.Time

	Secret string
}

// Allows reports whether the token carries a scope. admin implies the rest:
// the alternative is an admin token that cannot read a run, which is a rule
// nobody remembers and everybody works around by granting all three.
func (t Token) Allows(scope string) bool {
	return slices.Contains(t.Scopes, ScopeAdmin) || slices.Contains(t.Scopes, scope)
}

// MayReadRoles reports whether the token may read a role's whole spec. runs:read
// does, as it did before the role scopes: whoever starts runs under a role may
// see what it configures.
func (t Token) MayReadRoles() bool {
	return t.Allows(ScopeRunsRead) || t.Allows(ScopeRolesRead)
}

// RoleAllowed reports whether a role limit reaches a role. A nil limit reaches
// every role and the runs without one; a limit that is set reaches only the
// roles it names, and never the empty role.
func RoleAllowed(limit []string, role string) bool {
	if limit == nil {
		return true
	}
	return role != "" && slices.Contains(limit, role)
}

// rolesArray renders a role limit for a nullable text[] column: NULL for no
// limit, a literal for a list. An empty list that is not nil is written as
// '{}' and refused by the column's CHECK rather than read as "every role".
// Read back with pgArray, NULL is nil and a list a non-nil slice.
func rolesArray(roles []string) any {
	if roles == nil {
		return nil
	}
	return textArray(roles)
}

// ErrTokenInvalid is an unknown, revoked or expired credential. The three are
// one error on purpose: telling a caller which of them it was is telling an
// attacker which guess was closer.
var ErrTokenInvalid = errors.New("store: token is unknown, revoked or expired")

// CreateToken mints a credential and returns it once.
func (s *Store) CreateToken(ctx context.Context, t Token, ttl time.Duration) (Token, error) {
	secret, err := randomToken()
	if err != nil {
		return Token{}, err
	}
	t.ID = newID()
	t.Secret = TokenPrefix + secret
	digest := sha256.Sum256([]byte(t.Secret))

	if ttl > 0 {
		expires := time.Now().Add(ttl)
		t.ExpiresAt = &expires
	}
	if t.Kind == TokenKindRunMCP && t.ExpiresAt == nil {
		return Token{}, fmt.Errorf("store: a run-mcp token must expire")
	}

	err = s.db.QueryRowContext(ctx, `
		INSERT INTO api_tokens (id, name, kind, token_sha256, scopes, subject, run_id,
		                        expires_at, created_by, allowed_roles)
		VALUES ($1, $2, $3, $4, $5::text[], $6, $7, $8, $9, $10::text[])
		RETURNING created_at`,
		t.ID, t.Name, t.Kind, digest[:], textArray(t.Scopes), nullString(t.Subject),
		nullString(string(t.RunID)), nullTime(t.ExpiresAt), t.CreatedBy,
		rolesArray(t.AllowedRoles)).Scan(&t.CreatedAt)
	if err != nil {
		return Token{}, fmt.Errorf("store: create token %s: %w", t.Name, err)
	}
	return t, nil
}

// AuthenticateToken resolves a presented credential.
//
// last_used_at is written at most once a minute. The column exists so an
// operator can spot a token nobody uses, and minute resolution answers that
// question exactly as well as microsecond resolution does — while keeping
// every authentication from being a write, and keeping the write HOT, since
// nothing indexed changes.
func (s *Store) AuthenticateToken(ctx context.Context, presented string) (Token, error) {
	digest := sha256.Sum256([]byte(presented))

	var (
		t       Token
		subject sql.NullString
		runID   sql.NullString
		expires sql.NullTime
		revoked sql.NullTime
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT id, name, kind, scopes, subject, run_id, expires_at, created_by, created_at, revoked_at,
		       allowed_roles
		FROM api_tokens WHERE token_sha256 = $1`, digest[:]).Scan(
		&t.ID, &t.Name, &t.Kind, pgArray(&t.Scopes), &subject, &runID,
		&expires, &t.CreatedBy, &t.CreatedAt, &revoked, pgArray(&t.AllowedRoles))
	if errors.Is(err, sql.ErrNoRows) {
		return Token{}, ErrTokenInvalid
	}
	if err != nil {
		return Token{}, fmt.Errorf("store: authenticate token: %w", err)
	}

	t.Subject = subject.String
	t.RunID = runv1.ULID(runID.String)
	t.ExpiresAt = timePtr(expires)
	t.RevokedAt = timePtr(revoked)

	if t.RevokedAt != nil || (t.ExpiresAt != nil && t.ExpiresAt.Before(time.Now())) {
		return Token{}, ErrTokenInvalid
	}

	if _, err := s.db.ExecContext(ctx, `
		UPDATE api_tokens SET last_used_at = now()
		WHERE id = $1
		  AND (last_used_at IS NULL OR last_used_at < now() - interval '1 minute')`, t.ID); err != nil {
		return Token{}, fmt.Errorf("store: record token use: %w", err)
	}
	return t, nil
}

// TokenFilter narrows ListTokens. The zero value lists every token.
//
// The UI shows each kind where it belongs — user and service tokens in the
// settings, a run's own token on the run — and one list of every kind grows by
// a row per run, so the narrowing is done here rather than in a browser.
type TokenFilter struct {
	// Kinds keeps the tokens of any of these kinds. Empty keeps every kind.
	Kinds []string
	// RunID keeps the per-run tokens of one run.
	RunID runv1.ULID
}

// ListTokens returns the issued credentials, without a secret among them.
func (s *Store) ListTokens(ctx context.Context, filter TokenFilter) ([]Token, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, kind, scopes, subject, run_id, expires_at, created_by, created_at, revoked_at,
		       allowed_roles
		FROM api_tokens
		WHERE (cardinality($1::text[]) = 0 OR kind = ANY($1::text[]))
		  AND ($2::text IS NULL OR run_id = $2::text)
		ORDER BY created_at DESC`, textArray(filter.Kinds), nullString(string(filter.RunID)))
	if err != nil {
		return nil, fmt.Errorf("store: list tokens: %w", err)
	}
	defer rows.Close()

	var out []Token
	for rows.Next() {
		var (
			t       Token
			subject sql.NullString
			runID   sql.NullString
			expires sql.NullTime
			revoked sql.NullTime
		)
		if err := rows.Scan(&t.ID, &t.Name, &t.Kind, pgArray(&t.Scopes), &subject, &runID,
			&expires, &t.CreatedBy, &t.CreatedAt, &revoked, pgArray(&t.AllowedRoles)); err != nil {
			return nil, fmt.Errorf("store: scan token: %w", err)
		}
		t.Subject = subject.String
		t.RunID = runv1.ULID(runID.String)
		t.ExpiresAt = timePtr(expires)
		t.RevokedAt = timePtr(revoked)
		out = append(out, t)
	}
	return out, rows.Err()
}

// SetTokenRoles replaces the role limit of a user or service token, live or
// not, and records the change in the same transaction. Nil lifts the limit.
//
// It is the one thing about a token that changes after it is issued. A team's
// roles change more often than its people do, and reissuing a token means
// handing a new secret to everybody who holds the old one; the scopes stay
// fixed, because widening what a secret already in circulation can do is the
// change worth a new secret.
//
// A per-run token's limit is its run's and is not stored on the token, and an
// admin token is never limited: the first is refused as not found, and the
// second with ErrAdminTokenUnlimited.
func (s *Store) SetTokenRoles(ctx context.Context, id runv1.ULID, roles []string, actor string) (Token, error) {
	var t Token
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var (
			subject  sql.NullString
			runID    sql.NullString
			expires  sql.NullTime
			revoked  sql.NullTime
			previous []string
			scopes   []string
		)
		err := tx.QueryRowContext(ctx, `
			SELECT allowed_roles, scopes FROM api_tokens
			WHERE id = $1 AND kind <> $2 FOR UPDATE`, id, TokenKindRunMCP).Scan(pgArray(&previous), pgArray(&scopes))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("store: read token %s: %w", id, err)
		}
		if roles != nil && slices.Contains(scopes, ScopeAdmin) {
			return ErrAdminTokenUnlimited
		}
		err = tx.QueryRowContext(ctx, `
			UPDATE api_tokens SET allowed_roles = $2::text[]
			WHERE id = $1
			RETURNING id, name, kind, scopes, subject, run_id, expires_at, created_by, created_at,
			          revoked_at, allowed_roles`, id, rolesArray(roles)).Scan(
			&t.ID, &t.Name, &t.Kind, pgArray(&t.Scopes), &subject, &runID,
			&expires, &t.CreatedBy, &t.CreatedAt, &revoked, pgArray(&t.AllowedRoles))
		if err != nil {
			return fmt.Errorf("store: set roles of token %s: %w", id, err)
		}
		t.Subject = subject.String
		t.RunID = runv1.ULID(runID.String)
		t.ExpiresAt = timePtr(expires)
		t.RevokedAt = timePtr(revoked)
		return appendAudit(ctx, tx, AuditEntry{
			Actor: actor, ActorKind: "user", Action: AuditTokenRolesChanged,
			SubjectKind: "token", SubjectID: string(id),
			Payload: map[string]any{"name": t.Name, "from": rolesPayload(previous), "to": rolesPayload(roles)},
		})
	})
	return t, err
}

// ErrAdminTokenUnlimited is a role limit asked of an admin token. admin writes
// roles, so a limit on it would be one it could lift itself.
var ErrAdminTokenUnlimited = errors.New("store: an admin token cannot be limited to roles")

// rolesPayload is a role limit as the audit log records it: null for none.
func rolesPayload(roles []string) any {
	if roles == nil {
		return nil
	}
	return roles
}

// RevokeToken ends a credential.
func (s *Store) RevokeToken(ctx context.Context, id runv1.ULID) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE api_tokens SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL`, id)
	if err != nil {
		return fmt.Errorf("store: revoke token %s: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ErrTokenLive is a removal asked of a credential that still works. Removing
// one is revoke first, then remove: a live token that vanishes from the list
// leaves no row saying it was ever ended, only that it is gone.
var ErrTokenLive = errors.New("store: token is still live; revoke it before removing it")

// ErrBootstrapTokenPinned is a removal asked of the bootstrap row. That row is
// the only thing that keeps a revoked bootstrap credential revoked: without
// it, the next start finds no digest for the value still in the Secret and
// installs it again as a fresh admin token.
var ErrBootstrapTokenPinned = errors.New("store: the bootstrap token's row keeps it revoked and cannot be removed")

// DeleteToken removes the row of a credential that has already ended, revoked
// or expired, and records the removal in the same transaction: once the row is
// gone the audit log is the only place left that says it existed.
//
// The conditions are in the DELETE itself rather than checked beforehand.
// Revocation and expiry only ever move one way, so a row that qualifies cannot
// stop qualifying, but a row that does not yet can start to, and the statement
// is what decides.
func (s *Store) DeleteToken(ctx context.Context, id runv1.ULID, actor string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var name, kind string
		err := tx.QueryRowContext(ctx, `
			DELETE FROM api_tokens
			WHERE id = $1
			  AND (revoked_at IS NOT NULL OR expires_at <= now())
			  AND NOT (kind = $2 AND name = $3)
			RETURNING name, kind`, id, TokenKindUser, BootstrapTokenName).Scan(&name, &kind)
		if errors.Is(err, sql.ErrNoRows) {
			return whyTokenNotDeleted(ctx, tx, id)
		}
		if err != nil {
			return fmt.Errorf("store: delete token %s: %w", id, err)
		}
		return appendAudit(ctx, tx, AuditEntry{
			Actor: actor, ActorKind: "user", Action: AuditTokenRemoved,
			SubjectKind: "token", SubjectID: string(id),
			Payload: map[string]any{"name": name, "kind": kind},
		})
	})
}

// whyTokenNotDeleted tells a missing row from one the DELETE declined.
//
// Anything else the DELETE declined was live when it looked, including a row
// revoked by a concurrent request after it: the answer describes the token the
// caller asked about, and asking again will find it ended.
func whyTokenNotDeleted(ctx context.Context, tx *sql.Tx, id runv1.ULID) error {
	var kind, name string
	err := tx.QueryRowContext(ctx,
		`SELECT kind, name FROM api_tokens WHERE id = $1`, id).Scan(&kind, &name)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrNotFound
	case err != nil:
		return fmt.Errorf("store: look up token %s: %w", id, err)
	case kind == TokenKindUser && name == BootstrapTokenName:
		return ErrBootstrapTokenPinned
	}
	return ErrTokenLive
}

// RevokeRunTokens ends every per-run token of a run, whatever state the run is
// in: for a cancelled run and a dead lease. A run that ended by itself goes
// through RevokeOverRunTokens, because its controller may be about to retry it.
func (s *Store) RevokeRunTokens(ctx context.Context, runID runv1.ULID) error {
	return revokeRunTokens(ctx, s.db, runID)
}

func revokeRunTokens(ctx context.Context, q interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, runID runv1.ULID) error {
	if _, err := q.ExecContext(ctx, `
		UPDATE api_tokens SET revoked_at = now()
		WHERE run_id = $1 AND revoked_at IS NULL`, runID); err != nil {
		return fmt.Errorf("store: revoke tokens of %s: %w", runID, err)
	}
	return nil
}

// RevokeOverRunTokens ends the per-run tokens of runs that are over, and
// returns how many: a token that outlives its run is a token that can start
// work charged to a budget nobody is watching any more. runID narrows it to one
// run; empty is every run.
//
// It reads the run's state rather than taking the caller's word for it, for two
// reasons. A failed run its controller may still retry is not over (runOver),
// and the next attempt calls the platform's MCP server with the token the lease
// carried. And reports arrive reordered: a late one about attempt 1 must not
// end the token attempt 2 is using.
func (s *Store) RevokeOverRunTokens(ctx context.Context, runID runv1.ULID, grace time.Duration) (int, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE api_tokens t SET revoked_at = now()
		FROM runs r
		WHERE r.id = t.run_id AND t.revoked_at IS NULL AND t.expires_at > now()
		  AND ($1::text IS NULL OR t.run_id = $1::text)
		  AND `+runOver("r", "$2", "$3"),
		nullString(string(runID)), grace.Seconds(), retriedFailureClasses)
	if err != nil {
		return 0, fmt.Errorf("store: revoke the tokens of runs that are over: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// ---------------------------------------------------------------------------
// the first one
// ---------------------------------------------------------------------------

// The bootstrap credential.
//
// Every endpoint of the public API needs a bearer token, and the endpoint that
// issues tokens is itself admin-scoped. A fresh installation therefore has no
// way in: the first credential cannot come from the API that the first
// credential is needed to call. It has to be installed from outside, and the
// chart is what installs it — a random token generated into a Secret, mounted
// as a file, and written here at startup.

// BootstrapTokenName is what the row is called, so that the credential an
// installation started with is obvious in the tokens list rather than being
// one more entry nobody can account for.
const BootstrapTokenName = "bootstrap"

// MinBootstrapTokenLength is the floor. This is an admin credential reachable
// over the network, and one supplied by hand is the case worth checking: the
// chart's own is 32 random characters.
const MinBootstrapTokenLength = 16

// ErrBootstrapTokenWeak is a bootstrap credential too short to be one.
var ErrBootstrapTokenWeak = errors.New("store: the bootstrap token is too short")

// BootstrapOutcome is what EnsureBootstrapToken found. It is returned rather
// than logged here, because what an operator needs to be told differs by case
// and the store is not where that is decided.
type BootstrapOutcome string

const (
	// BootstrapCreated: there was no row for this credential, and one was
	// written. A first install says this once.
	BootstrapCreated BootstrapOutcome = "created"

	// BootstrapPresent: the row is already there and usable. Every restart
	// after the first says this.
	BootstrapPresent BootstrapOutcome = "present"

	// BootstrapSpent: the row is there and revoked or expired, and is left
	// exactly as it is. An operator who revoked the bootstrap credential did
	// so on purpose — normally because a token of their own now exists — and
	// a restart that quietly reinstated it would be a back door that reopens
	// on every node drain.
	BootstrapSpent BootstrapOutcome = "spent"
)

// EnsureBootstrapToken installs the admin credential an installation starts
// with, once.
//
// It is keyed on the digest and not on the name, which is what makes the
// recovery path work: a bootstrap token that was revoked or allowed to expire
// is never resurrected, and changing the value in the Secret is a different
// digest and therefore a new row. That is the documented way back into an
// installation whose first credential has lapsed, and it leaves the lapsed one
// lapsed.
func (s *Store) EnsureBootstrapToken(ctx context.Context, secret string, ttl time.Duration) (BootstrapOutcome, error) {
	if len(secret) < MinBootstrapTokenLength {
		return "", fmt.Errorf("%w: %d characters, and %d is the floor",
			ErrBootstrapTokenWeak, len(secret), MinBootstrapTokenLength)
	}
	digest := sha256.Sum256([]byte(secret))

	var expires, revoked sql.NullTime
	err := s.db.QueryRowContext(ctx,
		`SELECT expires_at, revoked_at FROM api_tokens WHERE token_sha256 = $1`,
		digest[:]).Scan(&expires, &revoked)
	switch {
	case err == nil:
		if revoked.Valid || (expires.Valid && !expires.Time.After(time.Now())) {
			return BootstrapSpent, nil
		}
		return BootstrapPresent, nil
	case !errors.Is(err, sql.ErrNoRows):
		return "", fmt.Errorf("store: look up the bootstrap token: %w", err)
	}

	var expiresAt *time.Time
	if ttl > 0 {
		at := time.Now().Add(ttl)
		expiresAt = &at
	}

	// admin and nothing else. The scope exists so that the first thing this
	// credential can do is mint a narrower one.
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO api_tokens (id, name, kind, token_sha256, scopes, subject,
		                        expires_at, created_by)
		VALUES ($1, $2, $3, $4, $5::text[], $2, $6, $2)
		ON CONFLICT (token_sha256) DO NOTHING`,
		newID(), BootstrapTokenName, TokenKindUser, digest[:],
		textArray([]string{ScopeAdmin}), nullTime(expiresAt))
	if err != nil {
		return "", fmt.Errorf("store: create the bootstrap token: %w", err)
	}
	// DO NOTHING rather than a unique-violation: every replica runs this at
	// startup, and the one that loses the race wanted the row that is now
	// there.
	if n, _ := res.RowsAffected(); n == 0 {
		return BootstrapPresent, nil
	}
	return BootstrapCreated, nil
}
