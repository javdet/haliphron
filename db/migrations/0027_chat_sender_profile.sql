-- The sender's name and email address, as their chat profile states them.
--
-- A prompt from chat named its sender by handle only, and on Mattermost by
-- whatever the server's "teammate name display" setting made of the post's
-- sender_name — often a display name, not the handle. Neither is how the same
-- person is known in an issue tracker, a git host or a pager, so an agent asked
-- "assign it to me" had nothing to match on. The prompt now also carries the
-- profile's full name and email address, read from the platform's users API.
--
-- Both are stored on the row, not only rendered, because a child run's prompt
-- is rendered from its parent's row (a follow-up copies them with the rest of
-- the sender). Empty means the profile has none, or the platform does not show
-- it to the bot: Mattermost's privacy settings, Slack's users:read.email scope.
-- Rows from before this migration read as empty, which is what they were.

-- +goose Up
ALTER TABLE chat_triggers
  ADD COLUMN user_full_name text NOT NULL DEFAULT '' CHECK (length(user_full_name) <= 256),
  ADD COLUMN user_email     text NOT NULL DEFAULT '' CHECK (length(user_email) <= 256);

-- +goose Down
ALTER TABLE chat_triggers
  DROP COLUMN user_email,
  DROP COLUMN user_full_name;
