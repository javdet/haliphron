-- What a run says it is doing while it is still doing it.
--
-- A run can work for hours, and until it ends nothing outside its log says
-- whether it is getting anywhere. run_progress is the latest status line the
-- agent reported with report_progress: one row per run, overwritten, because
-- the question it answers is "what is it doing now" and the log keeps history.
--
-- A table of its own rather than columns of runs: the lease and report paths
-- update that row all the time, and a line of prose should not contend with
-- them or pass through the guard trigger.
--
-- seq counts the reports of a run. The chat loop compares it with
-- chat_triggers.progress_seq, the last report it showed in the thread, so a
-- report is shown once and several reports between two passes are shown as one.
--
-- progress_post_id is the one post that carries a run's status in its thread:
-- the first report creates it and the later ones edit it. next_progress_at is
-- the loop's lease and the pause between two edits, as next_attempt_at is for
-- the reply.

-- run_secret_marks is how a line is masked before it is stored: for every secret
-- value a run was given, its length and a digest keyed from the KEK, never the
-- value. The pod masks what it uploads, and this line does not pass through it.
-- kek_id says which key the digest was made with: marks of another key cannot be
-- checked, and a line that cannot be checked is refused.

-- +goose Up
CREATE TABLE run_progress (
  run_id      ulid        PRIMARY KEY REFERENCES runs(id) ON DELETE CASCADE,
  message     text        NOT NULL CHECK (message <> '' AND octet_length(message) <= 2000),
  seq         bigint      NOT NULL DEFAULT 1 CHECK (seq > 0),
  reported_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE run_secret_marks (
  run_id ulid  NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
  kek_id text  NOT NULL,
  length int   NOT NULL CHECK (length > 0),
  digest bytea NOT NULL CHECK (octet_length(digest) = 32),
  PRIMARY KEY (run_id, digest)
);

ALTER TABLE chat_triggers
  ADD COLUMN progress_post_id text,
  ADD COLUMN progress_seq     bigint      NOT NULL DEFAULT 0,
  ADD COLUMN next_progress_at timestamptz NOT NULL DEFAULT now();

-- +goose Down
ALTER TABLE chat_triggers
  DROP COLUMN next_progress_at,
  DROP COLUMN progress_seq,
  DROP COLUMN progress_post_id;
DROP TABLE run_secret_marks;
DROP TABLE run_progress;
