# How to continue a run as a conversation

A run normally answers once and ends. Under a role that keeps a **session**, the
agent's pod stays after the answer, and you can reply: ask for a change, or
answer the agent's questions. The agent goes on in the same conversation and the
same working tree.

Use it for work a person steers. For a task that needs no reply, a one-shot run
is cheaper, because a waiting session holds a slot on its cluster.

## Before you start

- A token with `admin` to change the role, and one with `runs:write` and
  `runs:read` to talk to the agent.
- The runtime chart, or the Docker host controller, at 0.8.0 or later. On an
  older one the run waits in `Queued`. A role that pins its own `image` needs one
  built on 0.8.0 or later too: an older image answers once and exits.
- For codex, an agent image of 0.8.7 or later. Before that its sessions ended
  after the first turn.

## Turn sessions on for a role

Add a `session` block to the role's spec. An empty one takes the defaults:

```json
{
  "description": "Answers questions about the payments service and makes the changes agreed",
  "session": {"idleTimeoutSeconds": 900, "maxLifetimeSeconds": 7200, "maxTurns": 20}
}
```

A role is replaced whole, so [edit the spec you read
back](define-a-role.md#change-one). In the UI, use **Edit as JSON**: the form has
no fields for sessions. The bounds, and the installation's limits on them, are in
the [role spec](../reference/role-spec.md#session).

## Start the run

Start it as [any other run](submit-a-run.md):

```sh
RUN_ID=$(curl -sX POST https://haliphron.example.com/api/v1/runs \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{
    "prompt": "Propose how to split the billing module. Ask me before you change anything.",
    "repo": "https://github.com/acme/payments.git",
    "role": "payments"
  }' | jq -r .run_id)
```

Only a run started over REST, MCP or the UI keeps a session. One that a chat bot,
a schedule, an alert or another agent starts is one-shot whatever its role says.

To shorten the session for one run, send
`"session": {"idle_timeout_seconds": 300}`. To do without it, send
`"session": false`. A request cannot ask for more than its role allows.

## Read the answer

```sh
curl -s "https://haliphron.example.com/api/v1/runs/$RUN_ID/messages?wait_seconds=25" \
  -H "Authorization: Bearer $TOKEN"
```

The call waits up to 25 seconds for a message, so repeat it until there is one.
The agent's message has its `text` and, when it asks something, `questions`.
`session.state` is `awaiting` when it is your turn.

## Reply

```sh
MESSAGE_ID=$(curl -sX POST "https://haliphron.example.com/api/v1/runs/$RUN_ID/messages" \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"text": "Go with the second option. Open a pull request when the tests pass."}' \
  | jq -r .message_id)

curl -s "https://haliphron.example.com/api/v1/runs/$RUN_ID/messages?after=$MESSAGE_ID&wait_seconds=25" \
  -H "Authorization: Bearer $TOKEN"
```

Answer the agent's questions in the text of your message. The message reaches the
pod within a heartbeat, 10 seconds by default. Messages you send while the agent
works are answered together in its next turn.

From an MCP client, the same steps are `run_agent`, `get_messages` and
`send_message`; see the [MCP tools reference](../reference/mcp-tools.md#sessions).
The UI starts such a run but has no page for the conversation.

## End it

```sh
curl -sX POST "https://haliphron.example.com/api/v1/runs/$RUN_ID/session/close" \
  -H "Authorization: Bearer $TOKEN"
```

A turn under way finishes first. A session also ends by itself: after its idle
timeout, at its lifetime or turn limit, or when the agent says it is done. None
of these is a failure. After a good last turn the run is `Succeeded`, and
`status_reason` says what ended the session. The run's result is the last answer,
and its cost is the sum of all turns.

## When it does not go as expected

| What you see | Why | What to do |
|---|---|---|
| `429 session_limit` on submit | too many sessions are open; the limit is 10 by default | close one, send `"session": false`, or raise [`HALIPHRON_SESSION_MAX_OPEN`](../reference/configuration.md) |
| `409 session_not_open` on a message | the run has no session, has ended, or its session is closing | start a new run |
| `409 too_many_pending` on a message | ten messages already wait for an answer | wait for the agent's next turn |
| `status_reason` is `SessionLost` | the pod was replaced, or a turn failed in a way the next one would repeat. The conversation lived in that pod | start a new run; what the agent pushed is still in the repository |
| a message in state `undelivered` | the run ended before the agent took it | send it as the prompt of a new run |
