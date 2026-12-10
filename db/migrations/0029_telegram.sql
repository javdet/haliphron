-- The Telegram bot: a third chat platform, the allow-list every integration
-- may carry, and the journal a platform without a history API reads its
-- threads from.
--
-- chat_triggers, chat_integrations and created_via are widened to 'telegram'
-- the way 0011 widened them to 'slack'. A Telegram message is claimed,
-- answered and retried by exactly the rules the other two are. Telegram
-- numbers a message within its chat only, so the adapter writes message_id as
-- '<chat_id>:<message_id>' and thread_id as either that (a reply chain's root)
-- or '<chat_id>:t<message_thread_id>' (a forum topic); both fit the existing
-- 64-character bound.
--
-- transport gains 'polling'. Telegram hands a bot's updates to one consumer:
-- getUpdates and a webhook exclude each other, and two concurrent getUpdates
-- calls are refused. The backend long-polls from one replica at a time, which
-- is a transport of its own rather than a WebSocket.
--
-- allowed_chats is the chats an integration acts in. Empty is every channel
-- the bot is in, which is what Mattermost and Slack have always done: their
-- workspace bounds who can reach the bot. A Telegram bot can be messaged by
-- anyone on Telegram, so the app refuses to enable one with an empty list.
-- Entries are the platform's channel identifiers as text.
--
-- chat_journal is what the bot was shown. Telegram's Bot API has no call that
-- reads a chat's history, and the rules read the thread of every message they
-- act on, so the adapter records each message it receives from an allowed
-- chat, each edit, and each post of its own, and reads threads back from here.
-- A message sent before the bot joined, or while no replica polled for longer
-- than Telegram keeps updates (24 hours), is not in it.
--
-- The journal holds what people wrote. Its text is never logged at any level.
-- Rows are deleted after a fixed age by the polling replica. The table is a
-- steady flow, not a growing one, so a DELETE whose space the next inserts
-- reuse is enough; run_notes drops partitions because its peak is unbounded.
-- thread_id of a row never changes once written: an edit replaces the text and
-- nothing else.

-- +goose Up
ALTER TABLE chat_triggers DROP CONSTRAINT chat_triggers_platform_check;
ALTER TABLE chat_triggers ADD CONSTRAINT chat_triggers_platform_check
  CHECK (platform IN ('mattermost', 'slack', 'telegram'));

ALTER TABLE chat_integrations DROP CONSTRAINT chat_integrations_platform_check;
ALTER TABLE chat_integrations ADD CONSTRAINT chat_integrations_platform_check
  CHECK (platform IN ('mattermost', 'slack', 'telegram'));

ALTER TABLE chat_integrations DROP CONSTRAINT chat_integrations_transport_check;
ALTER TABLE chat_integrations ADD CONSTRAINT chat_integrations_transport_check
  CHECK (transport IN ('websocket', 'webhook', 'both', 'polling'));

ALTER TABLE chat_integrations
  ADD COLUMN allowed_chats text[] NOT NULL DEFAULT '{}'
    CHECK (cardinality(allowed_chats) <= 256);

ALTER DOMAIN created_via DROP CONSTRAINT created_via_check;
ALTER DOMAIN created_via ADD CONSTRAINT created_via_check
  CHECK (VALUE IN ('api', 'mcp', 'ui', 'slack', 'mattermost', 'telegram',
                   'schedule', 'workflow', 'agent', 'alertmanager')) NOT VALID;

CREATE TABLE chat_journal (
  tenant_id   uuid        NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  platform    text        NOT NULL CHECK (platform IN ('telegram')),
  message_id  text        NOT NULL CHECK (length(message_id) BETWEEN 1 AND 64),
  channel_id  text        NOT NULL CHECK (length(channel_id) BETWEEN 1 AND 64),
  -- The thread the message belongs to: its own message_id when it starts one.
  thread_id   text        NOT NULL CHECK (length(thread_id) BETWEEN 1 AND 64),
  user_id     text        NOT NULL DEFAULT '' CHECK (length(user_id) <= 64),
  username    text        NOT NULL DEFAULT '' CHECK (length(username) <= 256),
  text        text        NOT NULL DEFAULT '' CHECK (octet_length(text) <= 65536),
  -- The files attached, as the adapter described them: identifier, name,
  -- media type and size. Never their bytes.
  files       jsonb       NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(files) = 'array'),
  from_self   boolean     NOT NULL DEFAULT false,
  from_bot    boolean     NOT NULL DEFAULT false,
  system      boolean     NOT NULL DEFAULT false,
  -- The kind this process gave its own post; empty for every other.
  kind        text        NOT NULL DEFAULT '' CHECK (length(kind) <= 32),
  created_at  timestamptz NOT NULL,
  recorded_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, platform, message_id)
);

CREATE INDEX chat_journal_thread ON chat_journal (platform, thread_id, created_at);
CREATE INDEX chat_journal_roots ON chat_journal (platform, channel_id, created_at)
  WHERE thread_id = message_id;
CREATE INDEX chat_journal_age ON chat_journal (recorded_at);

-- +goose Down
DROP TABLE chat_journal;

-- Telegram's rows go first, or the narrower constraints could not be added
-- back; a run it started keeps its history under the nearest older value.
DELETE FROM chat_triggers WHERE platform = 'telegram';
DELETE FROM chat_integrations WHERE platform = 'telegram';
UPDATE runs SET created_via = 'api' WHERE created_via = 'telegram';

ALTER DOMAIN created_via DROP CONSTRAINT created_via_check;
ALTER DOMAIN created_via ADD CONSTRAINT created_via_check
  CHECK (VALUE IN ('api', 'mcp', 'ui', 'slack', 'mattermost',
                   'schedule', 'workflow', 'agent', 'alertmanager')) NOT VALID;

ALTER TABLE chat_integrations DROP COLUMN allowed_chats;

UPDATE chat_integrations SET transport = 'websocket' WHERE transport = 'polling';
ALTER TABLE chat_integrations DROP CONSTRAINT chat_integrations_transport_check;
ALTER TABLE chat_integrations ADD CONSTRAINT chat_integrations_transport_check
  CHECK (transport IN ('websocket', 'webhook', 'both'));

ALTER TABLE chat_integrations DROP CONSTRAINT chat_integrations_platform_check;
ALTER TABLE chat_integrations ADD CONSTRAINT chat_integrations_platform_check
  CHECK (platform IN ('mattermost', 'slack'));

ALTER TABLE chat_triggers DROP CONSTRAINT chat_triggers_platform_check;
ALTER TABLE chat_triggers ADD CONSTRAINT chat_triggers_platform_check
  CHECK (platform IN ('mattermost', 'slack'));
