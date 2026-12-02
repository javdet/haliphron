-- Several model credentials, chosen per agent and per role.
--
-- Until now an installation had one model key: the secret named by
-- HALIPHRON_LLM_SECRET, handed to every run. A key is good for some agents
-- and not others — an Anthropic key does not authenticate codex, a Claude
-- subscription token authenticates claude-code only — and one installation
-- often wants different keys for different work. So:
--
--   model_credentials          a named key: which secret holds its value, and
--                              which agents it may be used with.
--   model_credential_defaults  for each agent, the key its runs get when the
--                              role names none.
--   runs.model_credential      the key admission chose for the run. Chosen once,
--                              so a role edited while the run waits does not
--                              change the key it runs with, and so spend can be
--                              counted per key afterwards.
--
-- The value stays in secrets, encrypted as before; this table only names it.
-- A credential row and its secret row are written and deleted together.
--
-- runs.model_credential is a name and not a foreign key: a finished run keeps
-- the name of the key it used after the key is deleted, for the statistics.
-- A key with unfinished runs cannot be deleted (the backend checks), so a run
-- that still needs its key always finds it.
--
-- The rule "a default's key lists that agent" is kept by the backend, under
-- modelCredentialWriteKey, like the other rules that read across rows.

-- +goose Up
CREATE TABLE model_credentials (
  name        text         PRIMARY KEY
                           CHECK (name ~ '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$'),
  secret_id   ulid         NOT NULL UNIQUE REFERENCES secrets (id) ON DELETE RESTRICT,
  agents      agent_type[] NOT NULL CHECK (cardinality(agents) BETWEEN 1 AND 8),
  description text         NOT NULL DEFAULT '' CHECK (length(description) <= 1024),
  created_by  text         NOT NULL,
  created_at  timestamptz  NOT NULL DEFAULT now(),
  updated_at  timestamptz  NOT NULL DEFAULT now()
);

CREATE TRIGGER model_credentials_touch BEFORE UPDATE ON model_credentials
  FOR EACH ROW EXECUTE FUNCTION touch_updated_at();

CREATE TABLE model_credential_defaults (
  agent      agent_type  PRIMARY KEY,
  credential text        NOT NULL REFERENCES model_credentials (name) ON DELETE RESTRICT,
  updated_by text        NOT NULL,
  updated_at timestamptz NOT NULL DEFAULT now()
);

ALTER TABLE runs ADD COLUMN model_credential text
  CHECK (model_credential IS NULL OR length(model_credential) BETWEEN 1 AND 63);

-- What the delete check reads: the unfinished runs that still need a key.
CREATE INDEX runs_model_credential_live ON runs (model_credential)
  WHERE model_credential IS NOT NULL
    AND status NOT IN ('Succeeded', 'Failed', 'TimedOut', 'Cancelled');

-- +goose Down
DROP INDEX runs_model_credential_live;
ALTER TABLE runs DROP COLUMN model_credential;
DROP TABLE model_credential_defaults;
DROP TABLE model_credentials;
