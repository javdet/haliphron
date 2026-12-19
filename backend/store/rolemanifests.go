package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	clusterv1 "github.com/automagicops/haliphron/api/cluster/v1"
	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// Roles written by AgentRole manifests, and the one cluster allowed to.
//
// Both writes here read clusters.role_source inside their own transaction, under
// a lock the switch takes too: an admin who turned a cluster off must not find a
// role it wrote a moment later. What wins when a role and its manifest both
// changed is app's (SyncRoleManifest).

var (
	// ErrNotRoleSource is a manifest write from a cluster that is not the
	// installation's role source.
	ErrNotRoleSource = errors.New("store: this cluster is not the role source")
	// ErrRoleSourceTaken is a second cluster named as the role source.
	ErrRoleSourceTaken = errors.New("store: another cluster is the role source")
	// ErrRoleSourceRevoked is a revoked cluster named as the role source.
	ErrRoleSourceRevoked = errors.New("store: a revoked cluster cannot be the role source")
	// ErrRoleSourceKind is a Docker host named as the role source.
	ErrRoleSourceKind = errors.New("store: only a Kubernetes cluster has role manifests")
	// ErrRoleChanged is a manifest write decided against a revision that is no
	// longer the role's. The caller decides again.
	ErrRoleChanged = errors.New("store: the role changed while its manifest was being applied")
)

// SetRoleSource names a cluster as the installation's role source, or stops it
// being one, which leaves its roles as they are and managed through the API.
func (s *Store) SetRoleSource(ctx context.Context, id runv1.ULID, on bool, by string) (Cluster, error) {
	var out Cluster
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var was, revoked bool
		var kind string
		err := tx.QueryRowContext(ctx, `
			SELECT role_source, status = 'Revoked', runtime_kind FROM clusters WHERE id = $1 FOR UPDATE`, id).
			Scan(&was, &revoked, &kind)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrNotFound
		case err != nil:
			return fmt.Errorf("store: read cluster %s: %w", id, err)
		case on && revoked:
			return ErrRoleSourceRevoked
		case on && kind != string(clusterv1.RuntimeKubernetes):
			return ErrRoleSourceKind
		}
		if was != on {
			if _, err := tx.ExecContext(ctx, `UPDATE clusters SET role_source = $2 WHERE id = $1`, id, on); err != nil {
				if isUniqueViolation(err, "clusters_one_role_source") {
					return ErrRoleSourceTaken
				}
				return fmt.Errorf("store: set role source %s: %w", id, err)
			}
			if !on {
				if err := releaseManifestRoles(ctx, tx, id); err != nil {
					return err
				}
			}
			if err := appendAudit(ctx, tx, AuditEntry{
				Actor: by, ActorKind: "user", Action: AuditClusterRoleSource,
				SubjectKind: "cluster", SubjectID: string(id), ClusterID: id,
				Payload: map[string]any{"roleSource": on},
			}); err != nil {
				return err
			}
		}
		out, err = readCluster(ctx, tx, id)
		return err
	})
	return out, err
}

// releaseManifestRoles ends a cluster's hold on the roles its manifests
// describe. Deleted rows too: a manifest must not be told its role was deleted
// under an arrangement that has since ended.
func releaseManifestRoles(ctx context.Context, tx *sql.Tx, id runv1.ULID) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE roles SET manifest_cluster_id = NULL, manifest_revision = NULL
		WHERE manifest_cluster_id = $1`, id); err != nil {
		return fmt.Errorf("store: release the roles of cluster %s: %w", id, err)
	}
	return nil
}

// requireRoleSource reads the switch under a lock that waits for, and is waited
// for by, SetRoleSource and RevokeCluster.
func requireRoleSource(ctx context.Context, tx *sql.Tx, id runv1.ULID) (string, error) {
	var name string
	var source bool
	err := tx.QueryRowContext(ctx, `SELECT name, role_source FROM clusters WHERE id = $1 FOR SHARE`, id).
		Scan(&name, &source)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("store: read cluster %s: %w", id, err)
	}
	if !source {
		return "", ErrNotRoleSource
	}
	return name, nil
}

// ApplyRoleManifest writes a manifest's spec as the role, live or new, and
// records that the two agree. from is the revision the decision was made
// against, 0 for a name with no live role; a role that has moved since is
// ErrRoleChanged.
func (s *Store) ApplyRoleManifest(ctx context.Context, cluster runv1.ULID, name string,
	spec json.RawMessage, from int64) (Role, error) {

	var r Role
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		clusterName, err := requireRoleSource(ctx, tx, cluster)
		if err != nil {
			return err
		}
		by := "cluster:" + clusterName

		var id runv1.ULID
		if from == 0 {
			err = tx.QueryRowContext(ctx, `
				INSERT INTO roles (id, name, spec, created_by, updated_by)
				VALUES ($1, $2, $3::jsonb, $4, $4)
				ON CONFLICT (tenant_id, name) WHERE deleted_at IS NULL DO NOTHING
				RETURNING id`, newID(), name, []byte(spec), by).Scan(&id)
		} else {
			err = tx.QueryRowContext(ctx, `
				UPDATE roles SET spec = $3::jsonb, updated_by = $4
				WHERE name = $1 AND deleted_at IS NULL AND revision = $2
				RETURNING id`, name, from, []byte(spec), by).Scan(&id)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return ErrRoleChanged
		}
		if err != nil {
			return fmt.Errorf("store: apply role manifest %s: %w", name, err)
		}
		// A statement of its own: the revision the two agree on is the one the
		// trigger gave the write above.
		r, err = scanRole(tx.QueryRowContext(ctx, `
			UPDATE roles SET manifest_cluster_id = $2, manifest_revision = revision
			WHERE id = $1 RETURNING `+roleColumns, id, cluster))
		if err != nil {
			return fmt.Errorf("store: link role %s to its manifest: %w", name, err)
		}
		return appendAudit(ctx, tx, AuditEntry{
			Actor: by, ActorKind: "cluster", Action: AuditRoleManifestApplied,
			SubjectKind: "role", SubjectID: name, ClusterID: cluster, Payload: rolePayload(r),
		})
	})
	if err != nil {
		return Role{}, err
	}
	return r, nil
}

// WithdrawRoleManifest ends a manifest's hold on its role as the manifest is
// deleted, and deletes the role too unless keep says otherwise. from is the
// revision keep was decided against.
func (s *Store) WithdrawRoleManifest(ctx context.Context, cluster runv1.ULID, name string,
	keep bool, from int64) error {

	return s.inTx(ctx, func(tx *sql.Tx) error {
		clusterName, err := requireRoleSource(ctx, tx, cluster)
		if err != nil {
			return err
		}
		by := "cluster:" + clusterName

		// The link of a deleted role stays on its row: a controller that lost
		// this answer asks again and is told there is nothing of its to hold.
		set, action := `deleted_at = now(), updated_by = $4`, AuditRoleDeleted
		if keep {
			set, action = `manifest_cluster_id = NULL, manifest_revision = NULL, updated_by = $4`, AuditRoleManifestReleased
		}
		r, err := scanRole(tx.QueryRowContext(ctx, `
			UPDATE roles SET `+set+`
			WHERE name = $1 AND deleted_at IS NULL AND manifest_cluster_id = $2 AND revision = $3
			RETURNING `+roleColumns, name, cluster, from, by))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrRoleChanged
		}
		if err != nil {
			return fmt.Errorf("store: withdraw role manifest %s: %w", name, err)
		}
		return appendAudit(ctx, tx, AuditEntry{
			Actor: by, ActorKind: "cluster", Action: action,
			SubjectKind: "role", SubjectID: name, ClusterID: cluster, Payload: rolePayload(r),
		})
	})
}

// ManifestRoleRevisions is the revision of every live role a cluster's
// manifests describe, for its heartbeat.
func (s *Store) ManifestRoleRevisions(ctx context.Context, cluster runv1.ULID) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT name, revision FROM roles WHERE manifest_cluster_id = $1 AND deleted_at IS NULL`, cluster)
	if err != nil {
		return nil, fmt.Errorf("store: read role revisions of cluster %s: %w", cluster, err)
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var name string
		var revision int64
		if err := rows.Scan(&name, &revision); err != nil {
			return nil, fmt.Errorf("store: scan role revision: %w", err)
		}
		out[name] = revision
	}
	return out, rows.Err()
}
