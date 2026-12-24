package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Model credentials: named keys for the model provider, each usable with a
// set of agents, and for each agent the key its runs get by default. See
// migration 0025.
//
// The value lives in secrets, encrypted like every other secret. A credential
// row only names that secret, and the two rows are written and deleted in one
// transaction, so a credential never points at a missing value.
//
// Every write here takes modelCredentialWriteKey. The rules that read across
// rows — a default's key lists the agent, a key in use is not deleted, a role's
// agent stays in its key's list — hold only if no two writes interleave.

// modelCredentialWriteKey is the advisory lock every model credential write
// takes. Chosen once and written down, like lockWriteKey.
const modelCredentialWriteKey int64 = 6170358214820937453

// RoleModelCredentialKey is the role spec field that names a model
// credential. The store reads it to find the roles that use a key.
const RoleModelCredentialKey = "modelCredential"

// ModelCredential is a stored model credential, value excluded.
type ModelCredential struct {
	Name string
	// SecretName is the secrets row that holds the value.
	SecretName  string
	Agents      []runv1.AgentType
	Description string

	// Kind, RefURI and Endpoint are the secret's: managed or referenced, the
	// reference when there is one, and the gateway root when there is one.
	Kind     string
	RefURI   string
	Endpoint string

	// DefaultFor are the agents whose runs get this key when their role names
	// none.
	DefaultFor []runv1.AgentType
	// Roles are the live roles that name this key.
	Roles []string

	CreatedBy string
	CreatedAt time.Time
	// UpdatedAt is the later of the credential's change and its value's.
	UpdatedAt time.Time
}

// Allows reports whether the key may be used with an agent.
func (m ModelCredential) Allows(agent runv1.AgentType) bool {
	return slices.Contains(m.Agents, agent)
}

// ModelCredentialInUseError is a change refused because something still
// depends on the key: an agent's default, a role, or a run that has not
// finished.
type ModelCredentialInUseError struct {
	Name       string
	DefaultFor []runv1.AgentType
	Roles      []string
	Runs       int
}

func (e *ModelCredentialInUseError) Error() string {
	var parts []string
	if len(e.DefaultFor) > 0 {
		agents := make([]string, 0, len(e.DefaultFor))
		for _, a := range e.DefaultFor {
			agents = append(agents, string(a))
		}
		parts = append(parts, "it is the default key for "+strings.Join(agents, ", "))
	}
	if len(e.Roles) > 0 {
		parts = append(parts, "roles use it: "+strings.Join(e.Roles, ", "))
	}
	if e.Runs > 0 {
		parts = append(parts, fmt.Sprintf("%d unfinished runs use it", e.Runs))
	}
	return fmt.Sprintf("model credential %q is in use: %s", e.Name, strings.Join(parts, "; "))
}

// ModelCredentialAgentError is a key asked to serve an agent it does not
// list.
type ModelCredentialAgentError struct {
	Name  string
	Agent runv1.AgentType
}

func (e *ModelCredentialAgentError) Error() string {
	return fmt.Sprintf("model credential %q is not for %s", e.Name, e.Agent)
}

const modelCredentialColumns = `
	SELECT m.name, s.name, m.agents::text[], m.description,
	       s.kind, COALESCE(s.ref_uri, ''), COALESCE(s.endpoint, ''),
	       COALESCE((SELECT array_agg(d.agent::text ORDER BY d.agent::text)
	                   FROM model_credential_defaults d WHERE d.credential = m.name), '{}'),
	       COALESCE((SELECT array_agg(r.name ORDER BY r.name)
	                   FROM roles r
	                  WHERE r.deleted_at IS NULL AND r.spec->>'` + RoleModelCredentialKey + `' = m.name), '{}'),
	       m.created_by, m.created_at, GREATEST(m.updated_at, s.updated_at)
	FROM model_credentials m JOIN secrets s ON s.id = m.secret_id`

func scanModelCredential(row rowScanner) (ModelCredential, error) {
	var (
		m        ModelCredential
		agents   []string
		defaults []string
	)
	err := row.Scan(&m.Name, &m.SecretName, pgArray(&agents), &m.Description,
		&m.Kind, &m.RefURI, &m.Endpoint, pgArray(&defaults), pgArray(&m.Roles),
		&m.CreatedBy, &m.CreatedAt, &m.UpdatedAt)
	if err != nil {
		return ModelCredential{}, err
	}
	m.Agents = agentTypes(agents)
	m.DefaultFor = agentTypes(defaults)
	return m, nil
}

func agentTypes(in []string) []runv1.AgentType {
	out := make([]runv1.AgentType, 0, len(in))
	for _, a := range in {
		out = append(out, runv1.AgentType(a))
	}
	return out
}

func agentStrings(in []runv1.AgentType) []string {
	out := make([]string, 0, len(in))
	for _, a := range in {
		out = append(out, string(a))
	}
	return out
}

// ListModelCredentials returns every model credential, by name.
func (s *Store) ListModelCredentials(ctx context.Context) ([]ModelCredential, error) {
	rows, err := s.db.QueryContext(ctx, modelCredentialColumns+` ORDER BY m.name`)
	if err != nil {
		return nil, fmt.Errorf("store: list model credentials: %w", err)
	}
	defer rows.Close()
	var out []ModelCredential
	for rows.Next() {
		m, err := scanModelCredential(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan model credential: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ModelCredentialByName reads one model credential.
func (s *Store) ModelCredentialByName(ctx context.Context, name string) (ModelCredential, error) {
	m, err := scanModelCredential(s.db.QueryRowContext(ctx, modelCredentialColumns+` WHERE m.name = $1`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return ModelCredential{}, ErrNotFound
	}
	if err != nil {
		return ModelCredential{}, fmt.Errorf("store: read model credential %s: %w", name, err)
	}
	return m, nil
}

// ModelCredentialDefaults maps each agent that has a default key to its name.
func (s *Store) ModelCredentialDefaults(ctx context.Context) (map[runv1.AgentType]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT agent::text, credential FROM model_credential_defaults`)
	if err != nil {
		return nil, fmt.Errorf("store: read model credential defaults: %w", err)
	}
	defer rows.Close()
	out := map[runv1.AgentType]string{}
	for rows.Next() {
		var agent, name string
		if err := rows.Scan(&agent, &name); err != nil {
			return nil, fmt.Errorf("store: scan model credential default: %w", err)
		}
		out[runv1.AgentType(agent)] = name
	}
	return out, rows.Err()
}

// HasModelCredentials reports whether any model credential is stored.
func (s *Store) HasModelCredentials(ctx context.Context) (bool, error) {
	var exists bool
	if err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM model_credentials)`).Scan(&exists); err != nil {
		return false, fmt.Errorf("store: look up model credentials: %w", err)
	}
	return exists, nil
}

// ResolveModelCredential returns a credential's value and endpoint, read the
// way ResolveCredential reads them: in one statement.
func (s *Store) ResolveModelCredential(ctx context.Context, name string) (value []byte, endpoint string, err error) {
	var secret string
	err = s.db.QueryRowContext(ctx, `
		SELECT s.name FROM model_credentials m JOIN secrets s ON s.id = m.secret_id
		WHERE m.name = $1`, name).Scan(&secret)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrNotFound
	}
	if err != nil {
		return nil, "", fmt.Errorf("store: read model credential %s: %w", name, err)
	}
	return s.ResolveCredential(ctx, secret)
}

// ModelCredentialWrite creates or changes a model credential.
type ModelCredentialWrite struct {
	Name string
	// SecretName is where a new credential's value is stored. An existing
	// credential keeps the secret it has.
	SecretName  string
	Agents      []runv1.AgentType
	Description string

	// At most one of Value and Ref. Neither keeps the stored value and its
	// endpoint, and is allowed only for a credential that exists.
	Value    []byte
	Ref      string
	Endpoint string

	By string
}

// PutModelCredential creates a credential or replaces it. It refuses to take
// an agent off a key that is that agent's default, or that a role of that
// agent uses.
func (s *Store) PutModelCredential(ctx context.Context, w ModelCredentialWrite) (ModelCredential, error) {
	keep := len(w.Value) == 0 && w.Ref == ""
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, modelCredentialWriteKey); err != nil {
			return fmt.Errorf("store: lock model credentials: %w", err)
		}

		var secretName string
		err := tx.QueryRowContext(ctx, `
			SELECT s.name FROM model_credentials m JOIN secrets s ON s.id = m.secret_id
			WHERE m.name = $1`, w.Name).Scan(&secretName)
		exists := err == nil
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if keep {
				return ErrNotFound
			}
			secretName = w.SecretName
		case err != nil:
			return fmt.Errorf("store: read model credential %s: %w", w.Name, err)
		}

		if exists {
			if err := dropsUsedAgent(ctx, tx, w.Name, w.Agents); err != nil {
				return err
			}
		}

		var secretID runv1.ULID
		switch {
		case len(w.Value) > 0:
			sec, err := s.putManagedSecret(ctx, tx, secretName, w.Value, w.Endpoint, w.By)
			if err != nil {
				return err
			}
			secretID = sec.ID
		case w.Ref != "":
			sec, err := putReferencedSecret(ctx, tx, secretName, w.Ref, w.Endpoint, w.By)
			if err != nil {
				return err
			}
			secretID = sec.ID
		}

		if exists {
			_, err = tx.ExecContext(ctx, `
				UPDATE model_credentials SET agents = $2::text[]::agent_type[], description = $3
				WHERE name = $1`, w.Name, textArray(agentStrings(w.Agents)), w.Description)
		} else {
			_, err = tx.ExecContext(ctx, `
				INSERT INTO model_credentials (name, secret_id, agents, description, created_by)
				VALUES ($1, $2, $3::text[]::agent_type[], $4, $5)`,
				w.Name, string(secretID), textArray(agentStrings(w.Agents)), w.Description, w.By)
		}
		if err != nil {
			return fmt.Errorf("store: write model credential %s: %w", w.Name, err)
		}
		if exists && !keep {
			// Another value is another allowance.
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM model_credential_limits WHERE credential = $1`, w.Name); err != nil {
				return fmt.Errorf("store: forget the limits of model credential %s: %w", w.Name, err)
			}
		}
		return nil
	})
	if err != nil {
		return ModelCredential{}, err
	}
	return s.ModelCredentialByName(ctx, w.Name)
}

// dropsUsedAgent refuses an agent list that leaves out an agent the key is
// the default for, or the agent of a role that uses the key.
func dropsUsedAgent(ctx context.Context, tx *sql.Tx, name string, agents []runv1.AgentType) error {
	kept := textArray(agentStrings(agents))
	inUse := &ModelCredentialInUseError{Name: name}

	var defaults []string
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(array_agg(agent::text ORDER BY agent::text), '{}')
		FROM model_credential_defaults
		WHERE credential = $1 AND NOT (agent::text = ANY ($2::text[]))`,
		name, kept).Scan(pgArray(&defaults)); err != nil {
		return fmt.Errorf("store: check model credential defaults: %w", err)
	}
	inUse.DefaultFor = agentTypes(defaults)

	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(array_agg(name ORDER BY name), '{}')
		FROM roles
		WHERE deleted_at IS NULL AND spec->>'`+RoleModelCredentialKey+`' = $1
		  AND NOT (COALESCE(spec->>'agent', '') = ANY ($2::text[]))`,
		name, kept).Scan(pgArray(&inUse.Roles)); err != nil {
		return fmt.Errorf("store: check roles using model credential: %w", err)
	}

	if len(inUse.DefaultFor) > 0 || len(inUse.Roles) > 0 {
		return inUse
	}
	return nil
}

// DeleteModelCredential removes a credential and its value. It refuses while
// the key is an agent's default, a role uses it, or an unfinished run was
// admitted with it.
func (s *Store) DeleteModelCredential(ctx context.Context, name string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, modelCredentialWriteKey); err != nil {
			return fmt.Errorf("store: lock model credentials: %w", err)
		}

		var secretID string
		err := tx.QueryRowContext(ctx,
			`SELECT secret_id FROM model_credentials WHERE name = $1`, name).Scan(&secretID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("store: read model credential %s: %w", name, err)
		}

		// An empty list keeps no agent, so every default and every role that
		// names the key is reported.
		err = dropsUsedAgent(ctx, tx, name, nil)
		var inUse *ModelCredentialInUseError
		switch {
		case errors.As(err, &inUse):
		case err != nil:
			return err
		default:
			inUse = &ModelCredentialInUseError{Name: name}
		}
		if err := tx.QueryRowContext(ctx, `
			SELECT count(*) FROM runs
			WHERE model_credential = $1
			  AND status NOT IN ('Succeeded', 'Failed', 'TimedOut', 'Cancelled')`,
			name).Scan(&inUse.Runs); err != nil {
			return fmt.Errorf("store: count runs using model credential %s: %w", name, err)
		}
		if len(inUse.DefaultFor) > 0 || len(inUse.Roles) > 0 || inUse.Runs > 0 {
			return inUse
		}

		if _, err := tx.ExecContext(ctx, `DELETE FROM model_credentials WHERE name = $1`, name); err != nil {
			return fmt.Errorf("store: delete model credential %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM secrets WHERE id = $1`, secretID); err != nil {
			return fmt.Errorf("store: delete the value of model credential %s: %w", name, err)
		}
		return nil
	})
}

// SetModelCredentialDefault makes a key the default for an agent.
func (s *Store) SetModelCredentialDefault(ctx context.Context, agent runv1.AgentType, name, by string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, modelCredentialWriteKey); err != nil {
			return fmt.Errorf("store: lock model credentials: %w", err)
		}
		var allowed bool
		err := tx.QueryRowContext(ctx, `
			SELECT $2::text = ANY (agents::text[]) FROM model_credentials WHERE name = $1`,
			name, string(agent)).Scan(&allowed)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("store: read model credential %s: %w", name, err)
		}
		if !allowed {
			return &ModelCredentialAgentError{Name: name, Agent: agent}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO model_credential_defaults (agent, credential, updated_by)
			VALUES ($1, $2, $3)
			ON CONFLICT (agent) DO UPDATE SET
				credential = EXCLUDED.credential, updated_by = EXCLUDED.updated_by, updated_at = now()`,
			string(agent), name, by); err != nil {
			return fmt.Errorf("store: set the default model credential for %s: %w", agent, err)
		}
		return nil
	})
}

// UnsetModelCredentialDefault leaves an agent without a default key.
func (s *Store) UnsetModelCredentialDefault(ctx context.Context, agent runv1.AgentType) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, modelCredentialWriteKey); err != nil {
			return fmt.Errorf("store: lock model credentials: %w", err)
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM model_credential_defaults WHERE agent = $1`, string(agent))
		if err != nil {
			return fmt.Errorf("store: unset the default model credential for %s: %w", agent, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// AdoptModelCredential turns the single key of an installation that predates
// model credentials into the first one: a credential named name over the
// existing secret, the default for each of agents.
//
// It does nothing when any credential exists, or when the secret does not, and
// reports whether it adopted. Every replica may call it at once: the lock makes
// one of them the one that adopts.
func (s *Store) AdoptModelCredential(ctx context.Context, name, secretName string,
	agents []runv1.AgentType, by string) (bool, error) {

	adopted := false
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, modelCredentialWriteKey); err != nil {
			return fmt.Errorf("store: lock model credentials: %w", err)
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO model_credentials (name, secret_id, agents, created_by)
			SELECT $1, s.id, $3::text[]::agent_type[], $4
			FROM secrets s
			WHERE s.name = $2 AND NOT EXISTS (SELECT 1 FROM model_credentials)`,
			name, secretName, textArray(agentStrings(agents)), by)
		if err != nil {
			return fmt.Errorf("store: adopt model credential %s: %w", secretName, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		adopted = true
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO model_credential_defaults (agent, credential, updated_by)
			SELECT a, $1, $3 FROM unnest($2::text[]::agent_type[]) AS a
			ON CONFLICT (agent) DO NOTHING`,
			name, textArray(agentStrings(agents)), by); err != nil {
			return fmt.Errorf("store: set adopted model credential as default: %w", err)
		}
		return nil
	})
	return adopted, err
}

// RunModelCredential returns the key a run was admitted with, empty when it
// was admitted with none, and the run's agent.
func (s *Store) RunModelCredential(ctx context.Context, id runv1.ULID) (string, runv1.AgentType, error) {
	var (
		name  sql.NullString
		agent string
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT model_credential, agent::text FROM runs WHERE id = $1`, string(id)).Scan(&name, &agent)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	if err != nil {
		return "", "", fmt.Errorf("store: read model credential of run %s: %w", id, err)
	}
	return name.String, runv1.AgentType(agent), nil
}

// ModelCredentialStats is the spend of the runs admitted with one key.
type ModelCredentialStats struct {
	// Name is empty for runs admitted with no key.
	Name             string
	Runs             int64
	CostUSD          runv1.MoneyUSD
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
}

// ModelCredentialStats sums runs per key, created at or after since (every
// run when since is nil). Runs that reported no cost add nothing to the cost.
func (s *Store) ModelCredentialStats(ctx context.Context, since *time.Time) ([]ModelCredentialStats, error) {
	var bound any
	if since != nil {
		bound = *since
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT COALESCE(r.model_credential, ''), count(*),
		       COALESCE(sum(r.cost_usd), 0)::text,
		       COALESCE(sum(r.input_tokens), 0)::bigint, COALESCE(sum(r.output_tokens), 0)::bigint,
		       COALESCE(sum(r.cache_read_tokens), 0)::bigint, COALESCE(sum(r.cache_write_tokens), 0)::bigint
		FROM runs r
		WHERE $1::timestamptz IS NULL OR r.created_at >= $1::timestamptz
		GROUP BY 1
		ORDER BY 1`, bound)
	if err != nil {
		return nil, fmt.Errorf("store: model credential stats: %w", err)
	}
	defer rows.Close()
	var out []ModelCredentialStats
	for rows.Next() {
		var (
			m    ModelCredentialStats
			cost string
		)
		if err := rows.Scan(&m.Name, &m.Runs, &cost, &m.InputTokens, &m.OutputTokens,
			&m.CacheReadTokens, &m.CacheWriteTokens); err != nil {
			return nil, fmt.Errorf("store: model credential stats: %w", err)
		}
		m.CostUSD = runv1.MoneyUSD(cost)
		out = append(out, m)
	}
	return out, rows.Err()
}
