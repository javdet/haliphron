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

// Git tokens minted for a run (migration 0032, run store contract §11, "Git
// tokens minted for a run").
//
// One writer for a row's birth — RecordGitToken, which appends the audit
// record in the same transaction — and two for its value's death: a revocation
// (MarkGitTokenRevoked) and expiry (EraseExpiredGitTokens). The value is
// encrypted under the KEK directly: a row is written once, never rotated, and
// erased within the hour, so the data-key layer the secrets table needs for
// re-keying buys nothing here.

// GitTokenKindGitHubApp is a GitHub App installation token.
const GitTokenKindGitHubApp = "github-app"

// Audit actions of minted git tokens. The payload names the scope, the
// repositories, the permissions and the expiry; never the value.
const (
	AuditGitTokenMinted  = "git_token.minted"
	AuditGitTokenRevoked = "git_token.revoked"
)

// GitToken is one minted token. Value is empty once the token was revoked or
// expired, and on a row read without it.
type GitToken struct {
	ID             runv1.ULID
	RunID          runv1.ULID
	Epoch          int64
	Scope          string
	Kind           string
	Host           string
	InstallationID int64
	Repositories   []string
	Permissions    map[string]string
	ExpiresAt      time.Time
	CreatedAt      time.Time
	RevokedAt      *time.Time
	Value          string
}

// RecordGitToken stores a token minted for a run, and its audit record, in
// one transaction. The actor is the cluster the lease or the refresh was for.
func (s *Store) RecordGitToken(ctx context.Context, t GitToken, actor runv1.ULID) (runv1.ULID, error) {
	if len(s.kek) == 0 {
		return "", ErrNoKEK
	}
	nonce, ciphertext, err := sealAESGCM(s.kek, []byte(t.Value))
	if err != nil {
		return "", err
	}
	perms, err := json.Marshal(t.Permissions)
	if err != nil {
		return "", fmt.Errorf("store: encode git token permissions: %w", err)
	}
	id := newID()
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO run_git_tokens (id, run_id, lease_epoch, scope, kind, host, installation_id,
			                            repositories, permissions, kek_id, nonce, ciphertext, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, 0), $8::text[], $9, $10, $11, $12, $13)`,
			id, t.RunID, t.Epoch, t.Scope, t.Kind, t.Host, t.InstallationID,
			textArray(t.Repositories), perms, s.kekID, nonce, ciphertext, t.ExpiresAt); err != nil {
			return fmt.Errorf("store: record git token for %s: %w", t.RunID, err)
		}
		// Here rather than at the callers: a refreshed token is a secret the
		// run was given as much as the first one.
		if err := s.markRunSecrets(ctx, tx, t.RunID, t.Value); err != nil {
			return err
		}
		return appendAudit(ctx, tx, AuditEntry{
			Actor: string(actor), ActorKind: "cluster", Action: AuditGitTokenMinted,
			SubjectKind: "run", SubjectID: string(t.RunID), RunID: t.RunID, ClusterID: actor,
			Payload: map[string]any{
				"scope": t.Scope, "kind": t.Kind, "epoch": t.Epoch,
				"repositories": t.Repositories, "permissions": t.Permissions,
				"installationID": t.InstallationID, "expiresAt": t.ExpiresAt.UTC().Format(time.RFC3339),
			},
		})
	})
	return id, err
}

// gitTokenColumns is the column list scanGitToken reads, qualified by alias
// (with its dot, or empty).
func gitTokenColumns(alias string) string {
	return fmt.Sprintf(`%[1]sid, %[1]srun_id, %[1]slease_epoch, %[1]sscope, %[1]skind, %[1]shost,
		COALESCE(%[1]sinstallation_id, 0), %[1]srepositories::text[], %[1]spermissions,
		%[1]sexpires_at, %[1]screated_at, %[1]srevoked_at, %[1]skek_id, %[1]snonce, %[1]sciphertext`, alias)
}

// scanGitToken reads a row and opens its value when it is held.
func (s *Store) scanGitToken(row rowScanner) (GitToken, error) {
	var (
		t          GitToken
		perms      []byte
		kekID      sql.NullString
		nonce      []byte
		ciphertext []byte
	)
	if err := row.Scan(&t.ID, &t.RunID, &t.Epoch, &t.Scope, &t.Kind, &t.Host, &t.InstallationID,
		pgArray(&t.Repositories), &perms, &t.ExpiresAt, &t.CreatedAt, nullTimeScanner(&t.RevokedAt),
		&kekID, &nonce, &ciphertext); err != nil {
		return GitToken{}, err
	}
	if err := json.Unmarshal(perms, &t.Permissions); err != nil {
		return GitToken{}, fmt.Errorf("store: decode git token permissions: %w", err)
	}
	if ciphertext == nil {
		return t, nil
	}
	if len(s.kek) == 0 {
		return GitToken{}, ErrNoKEK
	}
	if kekID.String != s.kekID {
		return GitToken{}, fmt.Errorf("store: git token %s is sealed under key %q, this process holds %q",
			t.ID, kekID.String, s.kekID)
	}
	value, err := openAESGCM(s.kek, nonce, ciphertext)
	if err != nil {
		return GitToken{}, fmt.Errorf("store: open git token %s: %w", t.ID, err)
	}
	t.Value = string(value)
	return t, nil
}

// LatestGitToken is the newest token of a scope minted under an epoch, value
// included when it is still held. ErrNotFound when there is none.
func (s *Store) LatestGitToken(ctx context.Context, runID runv1.ULID, epoch int64, scope string) (GitToken, error) {
	t, err := s.scanGitToken(s.db.QueryRowContext(ctx, `
		SELECT `+gitTokenColumns("")+` FROM run_git_tokens
		WHERE run_id = $1 AND lease_epoch = $2 AND scope = $3
		ORDER BY created_at DESC LIMIT 1`, runID, epoch, scope))
	if errors.Is(err, sql.ErrNoRows) {
		return GitToken{}, ErrNotFound
	}
	return t, err
}

// GitTokens lists a run's tokens, newest first, values excluded: what the run
// page shows of who could open what.
func (s *Store) GitTokens(ctx context.Context, runID runv1.ULID) ([]GitToken, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+gitTokenColumns("")+` FROM run_git_tokens WHERE run_id = $1 ORDER BY created_at DESC`, runID)
	if err != nil {
		return nil, fmt.Errorf("store: list git tokens of %s: %w", runID, err)
	}
	defer rows.Close()
	var out []GitToken
	for rows.Next() {
		t, err := s.scanGitToken(rows)
		if err != nil {
			return nil, err
		}
		t.Value = ""
		out = append(out, t)
	}
	return out, rows.Err()
}

// retriedFailureClasses are the classes a controller retries on its own
// (runv1.FailureClass.Retriable), as a text[] literal.
var retriedFailureClasses = func() string {
	var out []string
	for _, c := range []runv1.FailureClass{runv1.FailureNone, runv1.FailureInfra, runv1.FailureAgent,
		runv1.FailureGit, runv1.FailureConfig, runv1.FailureBudget} {
		if c.Retriable() {
			out = append(out, string(c))
		}
	}
	return textArray(out)
}()

// runOver is the condition that a run is terminal and no local retry of it can
// still come, over a runs alias. grace and classes are the placeholders of the
// seconds a retry is waited for and of retriedFailureClasses.
//
// A run that is Failed with a class its controller retries on its own (infra,
// git) is not over yet: the controller reports the failed attempt's terminal
// phase and holds it through the pause before the next attempt, which comes
// under the same epoch with the Secret the lease wrote, the credentials in it
// included. The next attempt's first report takes the run out of its terminal
// status; one that never comes leaves the run over once grace has passed.
func runOver(alias, grace, classes string) string {
	return fmt.Sprintf(`(%[1]s.status IN `+terminalStatuses+`
		           AND NOT (%[1]s.status = 'Failed'
		                    AND %[1]s.failure_class = ANY(%[3]s::text[])
		                    AND COALESCE(%[1]s.finished_at > now() - make_interval(secs => %[2]s), false)))`,
		alias, grace, classes)
}

// RevocableGitTokens are tokens still held that no pod should be using any
// more: the run is over, its lease went to another epoch, or a
// newer token of the same scope has been out for longer than grace — long
// enough for a clone or a push that started on the old one to finish.
//
// A run whose controller may still retry it is not over (runOver): its tokens
// are kept for grace after it failed, which is longer than any pause between
// attempts (five minutes at most).
//
// Not claimed: two replicas may revoke the same token, and the second
// revocation is a no-op GitHub answers 401 to.
func (s *Store) RevocableGitTokens(ctx context.Context, grace time.Duration, limit int) ([]GitToken, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+gitTokenColumns("t.")+`
		FROM run_git_tokens t
		LEFT JOIN runs r ON r.id = t.run_id
		WHERE t.ciphertext IS NOT NULL
		  AND t.expires_at > now()
		  AND (r.id IS NULL
		       OR `+runOver("r", "$1", "$3")+`
		       OR r.lease_epoch > t.lease_epoch
		       OR EXISTS (SELECT 1 FROM run_git_tokens n
		                  WHERE n.run_id = t.run_id AND n.lease_epoch = t.lease_epoch
		                    AND n.scope = t.scope AND n.created_at > t.created_at
		                    AND n.created_at < now() - make_interval(secs => $1)))
		ORDER BY t.expires_at
		LIMIT $2`, grace.Seconds(), limit, retriedFailureClasses)
	if err != nil {
		return nil, fmt.Errorf("store: list revocable git tokens: %w", err)
	}
	defer rows.Close()
	var out []GitToken
	for rows.Next() {
		t, err := s.scanGitToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// MarkGitTokenRevoked erases a token's value after its revocation, with the
// audit record in the same transaction. A row whose value was already erased
// is left alone and records nothing.
func (s *Store) MarkGitTokenRevoked(ctx context.Context, t GitToken, reason string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE run_git_tokens SET kek_id = NULL, nonce = NULL, ciphertext = NULL, revoked_at = now()
			WHERE id = $1 AND ciphertext IS NOT NULL`, t.ID)
		if err != nil {
			return fmt.Errorf("store: mark git token %s revoked: %w", t.ID, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		return appendAudit(ctx, tx, AuditEntry{
			Actor: "git-token-revoker", ActorKind: "system", Action: AuditGitTokenRevoked,
			SubjectKind: "run", SubjectID: string(t.RunID), RunID: t.RunID,
			Payload: map[string]any{"scope": t.Scope, "kind": t.Kind, "epoch": t.Epoch, "reason": reason},
		})
	})
}

// EraseExpiredGitTokens drops the value of every token past its expiry, which
// GitHub no longer accepts anyway, and deletes rows older than keep. It
// returns how many values were erased and how many rows deleted.
func (s *Store) EraseExpiredGitTokens(ctx context.Context, keep time.Duration) (erased, deleted int64, err error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE run_git_tokens SET kek_id = NULL, nonce = NULL, ciphertext = NULL
		WHERE ciphertext IS NOT NULL AND expires_at <= now()`)
	if err != nil {
		return 0, 0, fmt.Errorf("store: erase expired git tokens: %w", err)
	}
	erased, _ = res.RowsAffected()
	res, err = s.db.ExecContext(ctx, `
		DELETE FROM run_git_tokens WHERE expires_at < now() - make_interval(secs => $1)`, keep.Seconds())
	if err != nil {
		return erased, 0, fmt.Errorf("store: delete old git tokens: %w", err)
	}
	deleted, _ = res.RowsAffected()
	return erased, deleted, nil
}

// FailLeasedRun ends a run the backend leased and then would not or could not
// equip: the forge refused its git token for a reason no repeat changes, or
// the list of allowed repositories no longer allows one of its repositories
// (RepositoryNotAllowed). The lease is
// fenced like any other transition — the epoch rises, so the controller that
// may have received it is told to abandon — and nothing ever started, because
// nothing starts before the ack.
func (s *Store) FailLeasedRun(ctx context.Context, runID runv1.ULID, epoch int64, reason, message string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		state, err := lockRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		if state.Epoch != epoch || state.Status != "Leased" {
			// Expired, cancelled or reassigned meanwhile: whoever moved it
			// decides what it is now.
			return nil
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE runs SET
				status         = 'Failed',
				lease_epoch    = lease_epoch + 1,
				attempt        = 1,
				ack_deadline   = NULL,
				lease_deadline = NULL,
				failure_class  = 'config',
				status_reason  = $2,
				status_message = $3,
				finished_at    = now()
			WHERE id = $1`, runID, reason, nullString(message)); err != nil {
			return fmt.Errorf("store: fail leased run %s: %w", runID, err)
		}
		return appendAudit(ctx, tx, AuditEntry{
			Actor: "lease", ActorKind: "system", Action: AuditRunLeaseFailed,
			SubjectKind: "run", SubjectID: string(runID), RunID: runID,
			Payload: map[string]any{"reason": reason, "message": message, "epoch": epoch},
		})
	})
}

// AuditRunLeaseFailed is a run the backend failed while leasing it.
const AuditRunLeaseFailed = "run.lease_failed"

// HasKEK reports whether managed secrets, and minted git tokens, can be held.
func (s *Store) HasKEK() bool { return len(s.kek) > 0 }

// DeleteSecret removes a secret by name. ErrNotFound when there is none.
func (s *Store) DeleteSecret(ctx context.Context, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM secrets WHERE name = $1`, name)
	if err != nil {
		return fmt.Errorf("store: delete secret %s: %w", name, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
