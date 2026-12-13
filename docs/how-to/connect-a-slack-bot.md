# How to connect a Slack bot

The bot turns a Slack message into a run. Someone writes

> @devops_duty the nightly backup failed again, can you look?

in a channel the app was invited to, often as a reply in a thread where the
problem is already being discussed. Haliphron reads the **whole thread**, and
starts a run under the bot's role with the thread quoted as context and the
message as the request.

The default role is the `classificator`. It does no work itself. It reads the
request, picks the role that fits with `list_roles`, and starts an agent under
that role with `run_agent`. In the thread, the person sees:

1. a 👀 reaction on their message, when the run starts;
2. the answer, when the run that has it ends: the agent's final answer, as it
   wrote it, with no run identifier, status, cost or link.

When the classificator starts another agent, its own answer is one short
sentence saying who will handle the request, posted first, and that agent's
answer follows. When it needs no other agent, its own short answer or
clarifying question is the reply. A run that fails, or ends without
an answer, gets one plain sentence. The details of every run are in the UI.

The agents hold no Slack credentials and never post in Slack. The backend
posts for them, and ties every run to the thread itself.

One app per installation, one role per app, and **anyone who can reach the app
can use the role**. Make it a least-privilege one; the classificator is, since
it only routes.

## Choose where the configuration lives

As with Mattermost, there are two places and only one is in force at a time:

- **The UI, under Integrations → Slack.** This is the usual answer. A change
  reaches every API replica within 15 seconds, and the tokens are kept as the
  managed secrets `slack-bot-token` and `slack-app-token`.
- **The control-plane chart's `slack` values**, which become
  `HALIPHRON_SLACK_*` variables. While `slack.enabled` is on, the UI shows
  that configuration read-only.

The bot runs beside the public API, so `backend.mode` must be `all` or `api`.

## Create the Slack app

The backend reaches Slack over **Socket Mode**: a WebSocket it opens to Slack.
Nothing has to reach the backend, so a control plane with no public address
works. It needs egress to `slack.com` and `wss-*.slack.com`.

1. At <https://api.slack.com/apps>, choose **Create New App → From an app
   manifest**, pick the workspace, and paste:

   ```yaml
   display_information:
     name: devops_duty
   features:
     bot_user:
       display_name: devops_duty
       always_online: true
     app_home:
       messages_tab_enabled: true
       messages_tab_read_only_enabled: false
   oauth_config:
     scopes:
       bot:
         - app_mentions:read
         - chat:write
         - reactions:write
         - channels:history
         - groups:history
         - im:history
         - mpim:history
         - channels:read
         - groups:read
         - im:read
         - mpim:read
         - users:read
         - users:read.email
         - files:read
   settings:
     event_subscriptions:
       bot_events:
         - app_mention
         - message.im
         - message.channels
         - message.groups
         - message.mpim
     socket_mode_enabled: true
     token_rotation_enabled: false
   ```

   The `message.channels`, `message.groups` and `message.mpim` events send
   the app every message in its channels, which is what lets a person go on
   talking to it in a thread without a mention (see
   [a thread keeps listening](#a-thread-keeps-listening)). Leave them out and
   the app sees mentions and direct messages only. The backend acts on nothing
   else they carry.

   The `*:history` scopes let the bot read a thread before it acts. The
   `*:read` and `users:read` scopes let it name the channel and the sender in
   the prompt, by handle and by the full name of their profile.
   `users:read.email` adds the sender's email address, so an agent can find
   the same person in an issue tracker or a git host; without it the prompt's
   `sender_email` is empty and nothing else changes. An app installed before
   this scope was added has to be reinstalled for it to apply. `files:read` lets it download a screenshot or a log attached to
   a message, so the agent can open it; without it the run still starts, and
   the prompt names each attached file as not available for that reason.

2. **Basic Information → App-Level Tokens → Generate Token and Scopes**. Add
   the scope `connections:write` and copy the `xapp-…` token. This token only
   opens the Socket Mode connection.
3. **Install App → Install to Workspace**, then copy the **Bot User OAuth
   Token**, `xoxb-…`. Every read and post uses it.
4. Invite the app to every channel it should answer in. It sees mentions only
   in channels it is a member of:

   ```text
   /invite @devops_duty
   ```

Direct messages to the app need no invitation and no mention. Every message
in the app's Messages tab is a request.

### A thread keeps listening

Once the app has been asked in a thread, the person talking to it can go on
there without mentioning it, for **Thread listening** minutes (240 by default)
after the last message the app acted on or answered. Each such message extends
the window, and when it passes in silence the app needs a mention again. It
lasts only while that person is the thread's only human: from the moment anyone
else posts in the thread, root included, every message needs a mention, and so
does a message that names someone else (`@bob`, `@here`, a user group). Posts by
apps and incoming webhooks do not count as a second person. Every message the
app takes is a run of its own, and a second may start while the first is still
working. `0` switches it off.

## Configure it in the UI

Under **Integrations → Slack**:

1. Paste the bot token and the app-level token.
2. Keep the role `classificator`, which the backend seeds on first start. The
   other roles it chooses from are the ones you defined; give each a
   `description` that says what it is for, because that is what the
   classificator reads.
3. Tick **Enabled** and save. Within 15 seconds the backend logs
   `connected to Slack`.

## Or configure it in the chart

Put both tokens in a Secret and point the chart at it:

```sh
kubectl -n haliphron create secret generic haliphron-slack \
  --from-literal=botToken=xoxb-… --from-literal=appToken=xapp-…
```

```yaml
slack:
  enabled: true
  role: classificator
  existingSecret: haliphron-slack
```

The tokens are read once at startup, so a token rotated inside the Secret
needs a `kubectl rollout restart`.

## An installation that already has a classificator

The default roles are seeded once and never overwritten. A `classificator`
seeded by an earlier version still tells the agent to post in the thread
itself, and to say which role took the request. Open the role under **Roles**,
replace its description and system prompt with the ones in
`backend/app/defaults/classificator.json`, and remove its `MATTERMOST_TOKEN`
secret variable. The current prompt says that the agent never posts, and that
when it starts another agent, that agent's answer is the reply.

## What the agent is told

Every prompt opens with a block the system writes:

```text
--- chat message ---
platform: slack
channel: ops, type O
sender: @alice
sender_name: Alice Smith
sender_email: alice@example.com
Your final answer is posted in the thread as the reply, exactly as you write it, and nothing else about this run is. Write it for the person who asked. If you start another run with run_agent, that run's answer follows yours: make yours one short sentence saying who will handle the request and what they will do. Do not post in the chat yourself.
--- end of chat message ---
```

`sender` is the Slack handle. `sender_name` is the profile's full name and
`sender_email` its email address, read with `users.info`: they are how the
same person is found in other systems, where the handle means nothing. Both
lines are always there, and empty when the profile has no value or the app
lacks `users:read.email`.

The block carries no channel, message or user identifiers. The backend keeps
them, and that is what ties a run, and every run it starts, to the thread.
After the block come the thread's earlier messages, earlier answers included,
bounded by **Thread context**, and then the request. Every new message in the
thread is a new run that reads the whole thread again, so the agent needs no
memory of its own. A child run that the classificator starts gets the same
block, and its answer is posted in the same thread.

Files attached to the message, and to the earlier posts the prompt quotes,
follow the request in an "attached files" block. Each one that arrived is in
`/workspace/.haliphron/inputs/` under the path the block shows; each one that
did not — too large, past the count, a type the agent cannot read, or the app
missing `files:read` — is named as not available, with the reason. The
defaults are 10 files, 10 MiB each and 25 MiB per request.

An [alert receiver](route-alertmanager-alerts.md#reply-in-a-team-chat-thread)
can post its runs' answers in the thread of the alert's channel post through
this app. Invite the app to that channel: it reads the channel's history with
the `channels:history` (or `groups:history`) scope thread reads already use.

## Check it

- Mention the app in a thread. Expect 👀 and nothing else while the work runs.
- In the UI, open the run and read its prompt. The thread should be quoted
  above the request.
- When the classificator ends, expect its sentence saying who took the
  request. When the run it started ends, expect that run's answer, and only
  that.

A reply says nothing about whether the run succeeded: it is the agent's own
words. Whether a run reached `Succeeded`, which means only that the agent
exited with code 0, is on the run's page.

## When it does not answer

- **`Slack refused the bot's token`** in the backend's log: a token is wrong,
  revoked, or the wrong kind. The bot token starts with `xoxb-`, the app-level
  one with `xapp-`.
- **`Socket Mode is disabled in the Slack app's settings`**: turn it on under
  **Socket Mode** in the app's settings.
- **No log line at all for a mention**: the app is not in the channel, or the
  `app_mention` event is not subscribed.
- **A refusal saying the role does not exist**: create the role. The
  `classificator` is seeded only when no role of that name has ever existed,
  so one you deleted is not seeded again by a restart; recreate it from
  `backend/app/defaults/classificator.json`.
