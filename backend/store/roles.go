package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Roles, stored whole.
//
// The spec is jsonb rather than columns because it is a product object whose
// shape changes with the product: phase 2 adds the repository resolution chain
// to it without touching this table. Admission reads the parts it understands
// and ignores the rest, which is the same compatibility rule the wire
// contracts follow.
//
// There is no foreign key from runs.role_name to this table, deliberately. A
// run records which role it was admitted under, and that record has to survive
// the role being renamed or deleted — the run's spec is frozen, and its role is
// part of what it froze.

// Role is a row.
type Role struct {
	ID        runv1.ULID
	Name      string
	Spec      json.RawMessage
	CreatedBy string
	// UpdatedBy is who last saved it; empty for a row nobody has saved since
	// the column was added.
	UpdatedBy string
	CreatedAt time.Time
	UpdatedAt time.Time
	DeletedAt *time.Time

	// Revision changes with every change of the spec and with deletion, and is
	// never repeated, not even by a role created again under the name.
	Revision int64
	// ManifestClusterID is the cluster whose AgentRole manifest describes the
	// role, empty for a role managed through the API alone; ManifestCluster is
	// its name. ManifestRevision is the revision the manifest last agreed with.
	ManifestClusterID runv1.ULID
	ManifestCluster   string
	ManifestRevision  int64
}

// ChangedSinceManifest reports that the role was changed through the API after
// its manifest last agreed with it.
func (r Role) ChangedSinceManifest() bool { return r.Revision != r.ManifestRevision }

const roleColumns = `roles.id, roles.name, roles.spec, roles.created_by, roles.updated_by,
	roles.created_at, roles.updated_at, roles.deleted_at, roles.revision,
	roles.manifest_cluster_id, roles.manifest_revision,
	(SELECT c.name FROM clusters c WHERE c.id = roles.manifest_cluster_id) AS manifest_cluster`

func scanRole(row rowScanner) (Role, error) {
	var (
		r           Role
		deleted     sql.NullTime
		cluster     sql.NullString
		clusterName sql.NullString
		manifest    sql.NullInt64
	)
	err := row.Scan(&r.ID, &r.Name, &r.Spec, &r.CreatedBy, &r.UpdatedBy, &r.CreatedAt, &r.UpdatedAt,
		&deleted, &r.Revision, &cluster, &manifest, &clusterName)
	if err != nil {
		return Role{}, err
	}
	r.DeletedAt = timePtr(deleted)
	r.ManifestClusterID = runv1.ULID(cluster.String)
	r.ManifestCluster = clusterName.String
	r.ManifestRevision = manifest.Int64
	return r, nil
}

// UpsertRole creates a role or replaces its spec, returning the stored row, and
// records who did in the same transaction. The audit payload names the role and
// nothing of the spec, which holds a system prompt and env values.
//
// A role a manifest describes keeps that link: its revision moves past the
// manifest's, which is what makes the controller rewrite the manifest.
func (s *Store) UpsertRole(ctx context.Context, name string, spec json.RawMessage, by string) (Role, error) {
	var r Role
	err := s.inTx(ctx, func(tx *sql.Tx) (err error) {
		r, err = scanRole(tx.QueryRowContext(ctx, `
			INSERT INTO roles (id, name, spec, created_by, updated_by)
			VALUES ($1, $2, $3::jsonb, $4, $4)
			ON CONFLICT (tenant_id, name) WHERE deleted_at IS NULL
			DO UPDATE SET spec = EXCLUDED.spec, updated_by = EXCLUDED.updated_by
			RETURNING `+roleColumns, newID(), name, []byte(spec), by))
		if err != nil {
			return fmt.Errorf("store: upsert role %s: %w", name, err)
		}
		return appendAudit(ctx, tx, AuditEntry{
			Actor: by, ActorKind: "user", Action: AuditRoleSaved,
			SubjectKind: "role", SubjectID: name, Payload: rolePayload(r),
		})
	})
	if err != nil {
		return Role{}, err
	}
	return r, nil
}

func rolePayload(r Role) map[string]any {
	p := map[string]any{"name": r.Name, "revision": r.Revision}
	if r.ManifestClusterID != "" {
		p["manifestClusterId"] = string(r.ManifestClusterID)
	}
	return p
}

// RoleByName reads a live role.
func (s *Store) RoleByName(ctx context.Context, name string) (Role, error) {
	r, err := scanRole(s.db.QueryRowContext(ctx, `
		SELECT `+roleColumns+` FROM roles WHERE name = $1 AND deleted_at IS NULL`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return Role{}, ErrNotFound
	}
	if err != nil {
		return Role{}, fmt.Errorf("store: read role %s: %w", name, err)
	}
	return r, nil
}

// LatestRole reads the live role of a name or, when there is none, the one
// deleted last: a role that was deleted and a role that never existed are
// different answers to a manifest.
func (s *Store) LatestRole(ctx context.Context, name string) (Role, error) {
	r, err := scanRole(s.db.QueryRowContext(ctx, `
		SELECT `+roleColumns+` FROM roles WHERE name = $1
		ORDER BY (deleted_at IS NULL) DESC, revision DESC LIMIT 1`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return Role{}, ErrNotFound
	}
	if err != nil {
		return Role{}, fmt.Errorf("store: read role %s: %w", name, err)
	}
	return r, nil
}

// ListRoles returns the live roles, by name.
func (s *Store) ListRoles(ctx context.Context) ([]Role, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+roleColumns+` FROM roles WHERE deleted_at IS NULL ORDER BY roles.name`)
	if err != nil {
		return nil, fmt.Errorf("store: list roles: %w", err)
	}
	defer rows.Close()

	var out []Role
	for rows.Next() {
		r, err := scanRole(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan role: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteRole is a soft delete, recorded in the same transaction. Runs admitted
// under the role keep naming it, and the partial unique index lets the name be
// used again. A manifest that describes the role is deleted by its controller,
// which finds the role gone.
func (s *Store) DeleteRole(ctx context.Context, name, by string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		r, err := scanRole(tx.QueryRowContext(ctx, `
			UPDATE roles SET deleted_at = now(), updated_by = $2
			WHERE name = $1 AND deleted_at IS NULL RETURNING `+roleColumns, name, by))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("store: delete role %s: %w", name, err)
		}
		return appendAudit(ctx, tx, AuditEntry{
			Actor: by, ActorKind: "user", Action: AuditRoleDeleted,
			SubjectKind: "role", SubjectID: name, Payload: rolePayload(r),
		})
	})
}

// InsertRoleIfNeverExisted creates a role only when no role of that name was
// ever stored — live or deleted — and reports whether it did.
//
// It is how a default role is seeded. Deleted rows count, so a default an
// operator removed stays removed across restarts, and one statement does the
// check and the insert, so replicas starting together seed it once.
func (s *Store) InsertRoleIfNeverExisted(ctx context.Context, name string, spec json.RawMessage, by string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO roles (id, name, spec, created_by, updated_by)
		SELECT $1, $2, $3::jsonb, $4, $4
		 WHERE NOT EXISTS (SELECT 1 FROM roles WHERE name = $2)
		ON CONFLICT DO NOTHING`,
		newID(), name, []byte(spec), by)
	if err != nil {
		return false, fmt.Errorf("store: seed role %s: %w", name, err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}
