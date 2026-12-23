-- How much of a subscription's allowance was used, as the last run to use the
-- key saw it.
--
-- A Claude subscription has no price per token but windows: five hours, a
-- week. When one is used up every run with that key fails, and until now
-- nothing here could say how close that is. claude-code is told after each
-- model call and prints it; the agent image passes it on in the usage record,
-- and this table keeps the latest reading of each window of each key.
--
-- A reading is as old as the last run with the key: the allowance is also
-- spent by whoever uses the same subscription elsewhere, and nothing here asks
-- the provider. It is the pod's own word, like the cost, and is shown to
-- people; no decision is made on it.
--
-- A key stored with a new value is another allowance, so the backend deletes
-- the readings with it.

-- +goose Up
CREATE TABLE model_credential_limits (
  credential   text        NOT NULL REFERENCES model_credentials (name) ON DELETE CASCADE,
  limit_window text        NOT NULL CHECK (limit_window ~ '^[a-z0-9_]{1,64}$'),
  used_percent integer     NOT NULL CHECK (used_percent BETWEEN 0 AND 1000),
  resets_at    timestamptz,
  observed_at  timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (credential, limit_window)
);

-- +goose Down
DROP TABLE model_credential_limits;
