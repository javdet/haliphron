# How to call Haliphron from another agent over MCP

The MCP listener exposes the same use cases as the REST API, spoken as tools.
Use it when the caller is an IDE, an agent, or an automation platform that
already speaks MCP and should not grow an HTTP client.

## Point a client at it

The endpoint is `POST /mcp` on the MCP listener — port 8081 by default, and a
separate entrypoint from the REST API.

```json
{
  "mcpServers": {
    "haliphron": {
      "type": "http",
      "url": "https://mcp.haliphron.example.com/mcp",
      "headers": {
        "Authorization": "Bearer hlt_..."
      }
    }
  }
}
```

The transport is JSON-RPC 2.0 over a single HTTP endpoint: one POST per
request, the answer in the body. There is no SSE and no session to keep alive.

## Issue the client a token

Give it the narrowest scope that does the job. A client that only submits and
reads runs does not need `admin`.

```sh
curl -sX POST https://haliphron.example.com/api/v1/tokens \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"ide-alice","scopes":["runs:read","runs:write"],"subject":"alice"}'
```

`subject` is recorded as `created_by` on every run the client starts, which is
what makes the audit log readable later; without one it is `token:<name>`.

To let the client work only under some roles, add `"allowed_roles":
["coder","reviewer"]` (not with `admin`). It then sees only those roles in
`list_roles` and only their runs and schedules, and `run_agent` must name one of
them. The runs it starts keep the limit, and so do the agents' own tokens and
their children.

To let the client read its roles as well, add `roles:read` (`get_role`). It
reaches the roles of `allowed_roles`, every role without it. A token with
`roles:read` alone does not reach runs. Changing a role takes `admin`.

`list_clusters` requires `runs:read` like the rest, but is offered only to
tokens that are not per-run tokens. The same holds for the role configuration
tools: `get_role` with `runs:read` or `roles:read`, and `put_role`,
`delete_role` and `inspect_marketplace` with `admin`; and for the schedule tools:
`list_schedules` with `runs:read`, and `put_schedule`, `delete_schedule` and
`run_schedule` with `runs:write`. An agent that Haliphron started never sees
them.

## Check it from the command line first

```sh
curl -sX POST https://mcp.haliphron.example.com/mcp \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
```

Which tools come back depends on the token. A `runs:read` + `runs:write`
token gets seventeen: `run_agent`, `get_run_result`, `cancel_run`, `cancel_run_tree`, `list_runs`,
`list_roles`, `list_locks`, `get_usage_limits`, `get_role`, `list_schedules`, `put_schedule`,
`delete_schedule`, `run_schedule`, `get_messages`, `send_message`, `close_session` and `list_clusters`. An `admin` token
gets `put_role`, `delete_role` and `inspect_marketplace` as well. A per-run
token gets the first six, the four lock tools (`list_locks`, `set_lock`,
`unset_lock`, `schedule_agent`), the four note tools (`put_note`,
`get_note`, `list_notes`, `delete_note`) and, when its role sets
`reportProgress`, `report_progress`. `initialize` and `ping` need no
token; everything else does.

## Start a run

```sh
curl -sX POST https://mcp.haliphron.example.com/mcp \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{
    "jsonrpc": "2.0", "id": 2,
    "method": "tools/call",
    "params": {
      "name": "run_agent",
      "arguments": {
        "prompt": "Fix the flaky test in internal/queue and add a regression test.",
        "repo": "https://github.com/acme/widgets.git",
        "role": "coder"
      }
    }
  }'
```

The answer carries `structuredContent` — the run object — and a text block
rendering the same thing for a model to read.

`async` defaults to true, so this returns a `run_id` rather than waiting. The
arguments are listed in the [MCP tools
reference](../reference/mcp-tools.md#run_agent).

## Wait for the result instead of polling

```json
{"name": "get_run_result", "arguments": {"run_id": "01J...", "wait_seconds": 600}}
```

Or make the submission itself block:

```json
{"name": "run_agent", "arguments": {"prompt": "...", "async": false, "wait_seconds": 600}}
```

Both hold a connection open. For anything long, submit asynchronously and call
`get_run_result` on a loop. An agent that Haliphron started has a third way, which
holds nothing: [`schedule_agent` with
`wait_for_runs`](../reference/mcp-tools.md#waiting-for-runs).

A run that ended may have handed the rest of its task to another one. Its answer
then has `continued_by`; follow the `run_id` there for the result.

Under a role that keeps a session, the run stays open after its answer, and the
client goes on with `get_messages` and `send_message`. See [how to continue a run
as a conversation](continue-a-run-as-a-conversation.md).

## Let the host do the polling: tasks

If the client supports MCP tasks (revision `2025-11-25`), it can start
`run_agent` as a task. The call returns immediately, and the client itself
polls `tasks/get` and collects the result with `tasks/result`. The model does
not have to remember to call `get_run_result`.

Nothing needs to be configured. A client that sends `2025-11-25` in
`initialize` is offered tasks, and every other client is served as before. To
see the flow from the command line:

```sh
curl -sX POST https://mcp.haliphron.example.com/mcp \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -H 'MCP-Protocol-Version: 2025-11-25' \
  -d '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{
        "name":"run_agent","arguments":{"prompt":"..."},"task":{}}}'

curl -sX POST https://mcp.haliphron.example.com/mcp \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -H 'MCP-Protocol-Version: 2025-11-25' \
  -d '{"jsonrpc":"2.0","id":4,"method":"tasks/get","params":{"taskId":"01J..."}}'
```

The task ID is the run ID, so the run is also visible in `list_runs`, the UI
and the REST API. The status mapping and the errors are in the [MCP tools
reference](../reference/mcp-tools.md#tasks).

## Let agents start their own runs

An agent pod is issued a per-run MCP token for the life of its run, so an
agent can delegate by calling `run_agent` itself.

Such a run is bound to its caller: `parent_run_id` is set, `depth` is one
greater, and an omitted `role`, `repo` or `max_cost_usd` is inherited from the
parent. Only the parent's working repository is inherited, not its extra ones:
a child that should work in several repositories passes `repos` itself. Cost is
charged to the right budget because the chain is recorded. A child also keeps
its parent's role limit, so it can be started only under a role its parent's
team may use. A role may narrow this further with
[`canStart`](../reference/role-spec.md#canstart).

Two ceilings bound this, both on the control-plane chart:

```sh
helm upgrade haliphron deploy/charts/haliphron -n haliphron --reuse-values \
  --set agent.maxRunDepth=4 \
  --set agent.maxRunChildren=10
```

A run past the depth limit, or past the number of children one run may start
over its lifetime, is refused at admission.

To trace a chain afterwards:

```sh
curl -s "https://haliphron.example.com/api/v1/runs?parent_run_id=$RUN_ID" \
  -H "Authorization: Bearer $TOKEN"
```

For the pod's own `mcp.json` to be written, the installation needs to know
where the MCP endpoint is reachable from inside a cluster:

```sh
helm upgrade haliphron ... --set mcpEndpoint=https://mcp.haliphron.example.com/mcp
```

## Expose MCP outward without exposing REST

Install the chart twice against the same database, one release per mode:

```sh
helm install haliphron-mcp deploy/charts/haliphron -n haliphron \
  --set backend.mode=mcp \
  --set ingress.mcp.enabled=true --set ingress.mcp.host=mcp.haliphron.example.com \
  ...
```

The mode is part of the Service selector, so the releases do not select each
other's pods. Exactly one release must serve `cluster` or `all`.

## Read an error

Failures never come back as HTTP status codes. A refusal the caller can act on
— a field admission refused, a role outside the token's limit, a run that does
not exist or has already ended — is a normal tool result with `isError: true`
and the reason as text, so a model reads it and can correct itself.

A call that could not happen at all is a JSON-RPC error:

| Code | Meaning |
|---|---|
| `-32001` | the token is missing or not usable |
| `-32602` | the arguments could not be read |
| `-32601` | no such method, or no such tool |

`-32001` does not distinguish unknown, revoked and expired tokens.
