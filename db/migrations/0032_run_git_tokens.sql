-- Git tokens minted for a run (run store contract §11, "Git tokens minted for
-- a run"): a GitHub App installation token, one per (run, epoch, scope) and
-- again whenever the one in hand nears its end. A token stored by an operator is not here: it is
-- a secret, handed out as it is, and nothing about it is per run.
--
-- The row is what lets the backend do the two things a minted token needs
-- after the lease: hand the same token back to a refresh that comes early,
-- and revoke it once the run is over or its lease went elsewhere. GitHub
-- revokes an installation token only on a request authenticated by that
-- token, so the value is kept, encrypted under the KEK, until the token is
-- revoked or expired, and then erased. The rest of the row stays as the record
-- of who could open what, until it ages out.
--
-- ON DELETE CASCADE: a run is deleted long after its tokens expired.

-- +goose Up
CREATE TABLE run_git_tokens (
  id              ulid        PRIMARY KEY,
  run_id          ulid        NOT NULL REFERENCES runs (id) ON DELETE CASCADE,
  lease_epoch     bigint      NOT NULL CHECK (lease_epoch >= 1),
  scope           text        NOT NULL CHECK (length(scope) BETWEEN 1 AND 512),
  kind            text        NOT NULL CHECK (kind IN ('github-app')),
  host            text        NOT NULL CHECK (length(host) BETWEEN 1 AND 255),
  installation_id bigint,
  repositories    text[]      NOT NULL,
  permissions     jsonb       NOT NULL CHECK (jsonb_typeof(permissions) = 'object'),
  kek_id          text,
  nonce           bytea,
  ciphertext      bytea,
  expires_at      timestamptz NOT NULL,
  created_at      timestamptz NOT NULL DEFAULT now(),
  revoked_at      timestamptz,
  CHECK ((nonce IS NULL) = (ciphertext IS NULL)),
  CHECK ((ciphertext IS NULL) OR kek_id IS NOT NULL)
);

-- The newest token of a scope, for a refresh.
CREATE INDEX run_git_tokens_scope ON run_git_tokens (run_id, scope, lease_epoch, created_at DESC);
-- What the revocation pass looks at: tokens whose value is still held.
CREATE INDEX run_git_tokens_held ON run_git_tokens (expires_at) WHERE ciphertext IS NOT NULL;

-- +goose Down
DROP TABLE run_git_tokens;
