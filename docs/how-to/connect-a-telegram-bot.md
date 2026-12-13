# How to connect a Telegram bot

The bot turns a Telegram message into a run. In a group with **Topics**,
someone opens a topic for a problem and writes in it

> @duty_bot the nightly backup failed again, can you look?

Haliphron reads **the topic**, starts a run under the bot's role with the topic
quoted as context and the message as the request, and posts the answer in the
same topic. In the thread the person sees:

1. a 👀 reaction on their message, when the run starts;
2. the answer, when the run that has it ends: the agent's final answer, as it
   wrote it, with no run identifier, status, cost or link.

Everything else — the classificator, what a failed run says, what the agent is
told — is as for [Slack](connect-a-slack-bot.md#what-the-agent-is-told), with
`platform: telegram` in the header. Telegram does not show a bot anyone's
email address, so `sender_email` is always empty.

One bot per installation, one role per bot. Unlike in Mattermost and Slack,
**anyone on Telegram can message a bot**, so the bot only ever acts in the
chats you list, and cannot be enabled without that list.

## How Telegram differs

- **Threads are topics.** A group with Topics turned on is a forum: each topic
  is a thread, and the bot answers in the topic it was asked in. In a group
  without topics, and in a forum's General topic, a thread is a chain of
  replies: a message that replies to another belongs to that message's thread.
- **The bot cannot read history.** Telegram gives a bot each message once and
  no way to read it again. The backend keeps what the bot is shown in the
  allowed chats — messages, edits and its own answers — for 14 days, and reads
  threads from that record. A message written before the bot joined, or while
  the backend was away for more than 24 hours, is not in it.
- **The bot must see every message.** Make it an **administrator** of the
  group. A bot that is not an administrator, with privacy mode on (the
  default), sees only commands and replies to its own messages: no mention, no
  context, no thread that keeps listening.
- **One replica polls.** The backend long-polls Telegram for the bot's
  updates, and Telegram allows one consumer at a time, so one API replica
  polls and the others stand by; when it stops, another takes over within
  seconds. Nothing has to reach the backend, but the backend needs egress to
  `api.telegram.org`. A webhook set on the bot is removed when polling starts.

## Create the bot and the group

1. In Telegram, message **@BotFather**, send `/newbot`, choose a name and a
   username ending in `bot`, and copy the token, `123456789:AA…`.
2. Create a group: **New Group**, add at least one person.
3. Turn topics on. You must be the group's owner:
   - **iOS / Android:** open the group, tap its name → **Edit** → **Topics**.
   - **Desktop:** ⋮ → **Manage group** → **Topics**.

   The group becomes a supergroup, shown as a list of topics with **General**
   first. **Its id changes**, so read the id only after this step. If the
   switch is missing, update the Telegram app.
4. Add the bot to the group, then open it in the member list →
   **Promote to admin** (**Назначить администратором**) and leave **Manage
   topics** on. Every other right can be off.

## Configure it in the UI

Under **Integrations → Telegram**:

1. Paste the bot token.
2. Keep the role `classificator`, which the backend seeds on first start.
3. **Allowed chats** needs the group's id, a negative number such as
   `-1001234567890`. To find it:
   1. enter `0` for now, tick **Enabled** and save;
   2. mention the bot in the group;
   3. find the backend's log entry `ignoring a Telegram chat that is not
      among the allowed chats`, logged once per chat, and read its `chat_id`
      (`chat_title` says which group it is);
   4. replace `0` with that id and save again.

   Several chats are one per line. A private chat's id is the person's user
   id; private chats are not covered by this guide yet.
4. Within 15 seconds one replica logs `this replica polls Telegram`.

## Or configure it in the chart

```sh
kubectl -n haliphron create secret generic haliphron-telegram \
  --from-literal=botToken=123456789:AA…
```

```yaml
telegram:
  enabled: true
  role: classificator
  allowedChats: ["-1001234567890"]
  existingSecret: haliphron-telegram
```

The token is read once at startup, so a token rotated inside the Secret needs a
`kubectl rollout restart`. See [Helm values](../reference/helm-values.md) for
the rest.

## What counts as asking the bot

In an allowed chat, a message is a request when it:

- mentions the bot, `@duty_bot …`, or links to it by name;
- addresses a command to it, `/ask@duty_bot …`;
- replies to one of the bot's messages;
- or is the next message of the same person in a thread the bot was asked in,
  within **Thread listening** minutes (240 by default), while no one else has
  written in the thread — exactly as in
  [Slack](connect-a-slack-bot.md#a-thread-keeps-listening).

An edit is not a new request. Messages from other bots, and messages sent on
behalf of the group by an anonymous administrator, are not requests either.

Files attached to a request reach the agent within the installation's limits,
by default 10 files, 10 MiB each and 25 MiB per request
(`HALIPHRON_INPUT_MAX_*`), and never past Telegram's limit for bots, **20 MB**
a file. Images, PDFs and text are delivered; a file that is not — a video, a
voice message, one too large — is named in the prompt as not available.

## Answers

Replies are cut to **4000** characters by default; Telegram refuses a message
past 4096. Bold, code and links in the answer are shown as formatting. If
Telegram refuses the formatting, the same answer is posted as plain text.

## Troubleshooting

| Log line | Meaning |
|---|---|
| `ignoring a Telegram chat that is not among the allowed chats` | The chat's id is not in **Allowed chats**. After turning Topics on, the group has a new id. |
| `an allowed Telegram group became a supergroup and changed its id` | Add `new_chat_id` to **Allowed chats**. |
| `Telegram refused the bot's token` | The token is wrong or was revoked in @BotFather. |
| `another consumer is taking this bot's updates` | Something else uses the same token: another installation, or a script calling `getUpdates`. Give each its own bot. |
| No run, no reaction, nothing logged | The bot is not an administrator and does not see the message. |
