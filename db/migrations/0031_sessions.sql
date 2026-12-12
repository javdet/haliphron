-- Sessions: a run that keeps its pod after the agent's answer and takes the
-- person's follow-up messages (architecture §12.5, Cluster API §10a, run
-- store contract §11 "Sessions").
--
-- run_messages is the conversation after the prompt: the person's messages,
-- each with a seq from 1 without gaps, which the controller fetches by and a
-- turn answers up to; and the agent's reply to each turn. It is not
-- partitioned: a session is bounded by its turns, and its messages go with
-- the run by ON DELETE CASCADE, under run retention.
--
-- The session's state lives on runs, as observation columns runs_guard does
-- not constrain. spec.session itself is admission and is frozen with spec.
-- The columns are added with constant defaults, which rewrites nothing.

-- +goose Up
ALTER TABLE runs
  ADD COLUMN session_user_seq           bigint      NOT NULL DEFAULT 0 CHECK (session_user_seq >= 0),
  ADD COLUMN session_answered_seq       bigint      NOT NULL DEFAULT 0 CHECK (session_answered_seq >= 0),
  ADD COLUMN session_turn               integer     NOT NULL DEFAULT 0 CHECK (session_turn >= 0),
  ADD COLUMN session_state              text        CHECK (session_state IN ('working', 'awaiting', 'closing')),
  ADD COLUMN session_end_reason         text        CHECK (session_end_reason IN
    ('SessionIdle', 'SessionClosed', 'SessionDone', 'SessionLifetime', 'SessionTurns', 'SessionLost')),
  ADD COLUMN session_close_requested_at timestamptz,
  ADD COLUMN session_close_requested_by text;

-- What admission counts, under sessionAdmitKey, to bound the open sessions.
CREATE INDEX runs_session_open ON runs (id)
  WHERE spec ? 'session'
    AND status IN ('Queued', 'Leased', 'Dispatched', 'Starting', 'Running', 'Unknown');

CREATE TABLE run_messages (
  id            ulid        PRIMARY KEY,
  run_id        ulid        NOT NULL REFERENCES runs (id) ON DELETE CASCADE,
  author        text        NOT NULL CHECK (author IN ('person', 'agent')),
  seq           bigint      CHECK (seq >= 1),
  turn          integer     CHECK (turn >= 1),
  text          text        NOT NULL CHECK (octet_length(text) <= 65536),
  state         text        CHECK (state IN ('queued', 'delivered', 'answered', 'undelivered')),
  reply_state   text        CHECK (reply_state IN ('needsInput', 'done')),
  questions     jsonb       CHECK (questions IS NULL OR jsonb_typeof(questions) = 'array'),
  exit_code     integer,
  created_by    text        NOT NULL CHECK (length(created_by) BETWEEN 1 AND 256),
  created_at    timestamptz NOT NULL DEFAULT now(),
  delivered_at  timestamptz,
  answered_at   timestamptz,
  -- A person's message has a seq and a state and none of the reply's fields;
  -- the agent's has a turn and none of the person's.
  CHECK ((author = 'person') = (seq IS NOT NULL)),
  CHECK ((author = 'person') = (state IS NOT NULL)),
  CHECK (author = 'person' OR (turn IS NOT NULL AND reply_state IS NOT NULL)),
  CHECK (author = 'agent' OR (reply_state IS NULL AND questions IS NULL AND exit_code IS NULL)),
  CHECK (state IS DISTINCT FROM 'answered' OR turn IS NOT NULL)
);

-- The seq a fetch pages by and a turn answers up to, once per run.
CREATE UNIQUE INDEX run_messages_seq ON run_messages (run_id, seq) WHERE author = 'person';
-- One reply per turn: what makes a repeated turn report change nothing.
CREATE UNIQUE INDEX run_messages_turn ON run_messages (run_id, turn) WHERE author = 'agent';
-- Listing a run's conversation in order, from a cursor.
CREATE INDEX run_messages_run ON run_messages (run_id, id);

-- Every path that ends a run marks what nobody will answer, as
-- runs_release_locks releases what nobody holds any more. Not only the
-- report path: a cancel before dispatch, an operator's retry exhaustion and
-- anything written later end runs too.
-- +goose StatementBegin
CREATE FUNCTION runs_session_end() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  UPDATE run_messages SET state = 'undelivered'
  WHERE run_id = NEW.id AND author = 'person' AND state IN ('queued', 'delivered');
  RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER runs_session_end AFTER UPDATE OF status ON runs
  FOR EACH ROW
  WHEN (NEW.status IN ('Succeeded', 'Failed', 'TimedOut', 'Cancelled')
        AND OLD.status IS DISTINCT FROM NEW.status
        AND NEW.session_user_seq > NEW.session_answered_seq)
  EXECUTE FUNCTION runs_session_end();

-- +goose Down
DROP TRIGGER runs_session_end ON runs;
DROP FUNCTION runs_session_end();
DROP TABLE run_messages;
DROP INDEX runs_session_open;
ALTER TABLE runs
  DROP COLUMN session_close_requested_by,
  DROP COLUMN session_close_requested_at,
  DROP COLUMN session_end_reason,
  DROP COLUMN session_state,
  DROP COLUMN session_turn,
  DROP COLUMN session_answered_seq,
  DROP COLUMN session_user_seq;
