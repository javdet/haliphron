# MCP tools

The Model Context Protocol listener, served on `:8081` by default. It exposes
the same use cases as the [REST API](rest-api.md), spoken as tools, so that an
IDE, another agent or an automation platform can start runs without an HTTP
client.

Defined in [`backend/mcp/`](../../backend/mcp/).

## Endpoint

```
POST /mcp
```

| Property | Value |
|---|---|
| Transport | JSON-RPC 2.0 over HTTP, one POST per request |
| MCP protocol revision | `2025-06-18`; `2025-11-25` when the client asks for it |
| Server name | `haliphron`, version `1` |
| Capabilities | `tools`; plus `tasks` under `2025-11-25` — see [Tasks](#tasks) |
| Maximum request body | 8 MiB |
| Authentication | `Authorization: Bearer <token>`, same tokens, scopes and [role limits](rest-api.md#role-limits) as the REST API |

There is no SSE and no long-lived session. A run that takes ten minutes is
waited for by the caller, not pushed to it.

`initialize` answers `2025-11-25` to a client that requests exactly that, and
`2025-06-18` to every other request. Since there is no session, later requests
are read at the version in their `MCP-Protocol-Version` header: only a request
carrying `2025-11-25` sees anything to do with tasks. A request without the
header is answered as it was before tasks existed.

## Methods

| Method | Authenticated | Result |
|---|---|---|
| `initialize` | no | `protocolVersion`, `capabilities`, `serverInfo` |
| `ping` | no | `{}` |
| `tools/list` | yes | `{"tools": [ ... ]}` |
| `tools/call` | yes | a [tool result](#tool-results), or a task under `2025-11-25` |
| `tasks/get` | yes | a [task](#the-task-object) |
| `tasks/result` | yes | the run's tool result, once the task has ended |
| `tasks/cancel` | yes | the task, cancelled |

A JSON-RPC notification — a request with no `id` — is answered with HTTP `202`
and no body.

Any other method returns error `-32601`.

## Errors

| Code | Meaning |
|---|---|
| `-32700` | the body could not be read, or is not valid JSON |
| `-32600` | not a JSON-RPC 2.0 request |
| `-32601` | no such method |
| `-32602` | invalid parameters |
| `-32603` | internal error |
| `-32001` | unauthenticated: no bearer token, or the token is not usable |

`-32001` is outside the JSON-RPC reserved range, as the MCP specification
allows.

## Tool results

Every tool returns the same envelope:

```json
{
  "content": [{"type": "text", "text": "..."}],
  "structuredContent": { },
  "isError": false
}
```

`structuredContent` is the answer. The text block beside it is the same thing
rendered for a model to read. A refusal has only the text block, and
`isError` set to `true`; `isError` is left out otherwise.

## Role limits

A token limited to roles reaches through these tools what it reaches through
the [REST API](rest-api.md#role-limits). `list_runs`, `list_roles` and
`get_role` answer only for its roles. `get_run_result`, `cancel_run` and
`cancel_run_tree` answer `no such run` for a run of another role or without a role. `run_agent` under
another role, or without one, is refused with a tool error that names the
token's roles.

---

## `run_agent`

Start one agent run. Returns its `run_id` immediately, or waits for the result
when `async` is false.

Scope: `runs:write`.

| Argument | Type | Required | Default | Notes |
|---|---|---|---|---|
| `prompt` | string | yes | — | what the agent should do |
| `agent` | string | no | the role's, then installation default | `claude-code`, `codex`, `opencode` or `antigravity` |
| `model` | string | no | the role's, then installation default | |
| `role` | string | no | none | a configured role: its tools, model and files |
| `repo` | string | no | none | clone URL; omit for a run without a repository |
| `base_branch` | string | no | `main` | |
| `repos` | array | no | none | several repositories instead of `repo` and `base_branch`: objects `{url, base_branch?, name?, depth?}`, the first the working directory, the others cloned under `/repos/<name>`. Same rules and limit as [`repos` on `POST /runs`](rest-api.md#post-apiv1runs) |
| `timeout_seconds` | integer | no | installation default | 60 to 86400 |
| `max_cost_usd` | string | no | none | ceiling for this run, as a decimal |
| `async` | boolean | no | `true` | `false` waits for the run to finish |
| `wait_seconds` | integer | no | 300 | how long to wait when `async` is false |
| `session` | boolean or object | no | the role's | for a role that keeps a [session](#sessions): `false` for a one-shot run, or `{idle_timeout_seconds, max_lifetime_seconds, max_turns}`, each at most the role's |

Two more arguments are accepted, though the input schema does not list them:

| Argument | Type | Default | Notes |
|---|---|---|---|
| `priority` | integer | `0` | -1000 to 1000 |
| `idempotency_key` | string | none | a retry with the same key and the same arguments answers with the first run instead of admitting a second; the same key with other arguments is refused |

There is no `max_turns` argument: a run started here gets the role's, as
[`POST /runs`](rest-api.md#post-apiv1runs) does when it is left out. There is
no `target_branch` or `create_pr` either: the run clones on the base branch and
pushes nothing itself, and the agent it starts branches, pushes and opens a pull
request on its own when its task calls for one.

Returns a run object, the same shape the [REST API](rest-api.md#the-run-object)
returns. A token without `runs:write` is refused with `this token cannot start
runs`.

## `get_run_result`

The state of a run, and its result when it has one.

Scope: `runs:read`.

| Argument | Type | Required | Notes |
|---|---|---|---|
| `run_id` | string | yes | |
| `wait_seconds` | integer | no | wait this long for the run to finish before answering |

A per-run token reaches only its own run, the runs it started, and, for a run
started by [`schedule_agent`](#schedule_agent) with `wait_for_runs`, the runs it
waited for and whatever continued them. Any other is refused with
`this token does not reach that run`. Any other token needs
`runs:read`.

The text is the run's status, the latest line it reported with
[`report_progress`](#report_progress) while it is still working, and its result
summary. A pull request the agent
opened is in the summary, in the agent's own words; the platform records none.
A run that deferred the rest of its task says so, with the run that continues it
once that has started: its own status is not the end of the work.
A deferred run started with
`schedule_agent` works in the same repositories as the run that deferred it.

## `cancel_run`

Ask a run to stop.

Scope: `runs:write`.

| Argument | Type | Required |
|---|---|---|
| `run_id` | string | yes |
| `reason` | string | no |

Delivery is asynchronous: the instruction reaches the cluster on its next
heartbeat. A run still `Queued` is cancelled at once, as over
[REST](rest-api.md#post-apiv1runsidcancel). A per-run token reaches the same
runs as with `get_run_result`.

It stops that run alone: the runs it started go on, and the work it deferred
still starts.

## `cancel_run_tree`

Stop a run, every run it started, every run those started, and the work any of
them deferred.

Scope: `runs:write`.

| Argument | Type | Required |
|---|---|---|
| `run_id` | string | yes |
| `reason` | string | no |

It works after the run itself has ended, and none of the runs it reaches can
start or defer another afterwards. The structured answer is the one
[REST](rest-api.md#post-apiv1runsidcancel-tree) gives: `runs`,
`deferred_run_ids` and `partial`.

A per-run token may name its own run or any run below it, at any depth. Naming
its own run stops the caller too; to stop only what it started, an agent names
each child.

## `list_runs`

Recent runs, most recent first.

Scope: `runs:read`.

| Argument | Type | Required | Default | Notes |
|---|---|---|---|---|
| `status` | array of string | no | all | |
| `role` | string | no | all | |
| `limit` | integer | no | 50 | 1 to 200 |

A per-run token lists only the runs its own run started.

## `list_roles`

The roles a run may be started under. Takes no arguments.

Scope: `runs:read`.

Returns each role's name and [`description`](role-spec.md#description), and
nothing else of its spec. The structured content is:

```json
{
  "roles": [
    {"name": "coder", "description": "Implements a change and opens a pull request."},
    {"name": "reviewer", "description": ""}
  ]
}
```

A role saved without a description has `""`. The text block has one line per
role, `name — description`, or just the name when there is no description.
With no roles it is `(none)`. A token, or a run, limited to roles is offered
only those roles, and an agent only those its role's
[`canStart`](role-spec.md#canstart) lets it start.

Pass the chosen `name` as `run_agent`'s `role`.

## `get_usage_limits`

How much of each Claude subscription key is used and left. Takes no arguments.

Scope: `runs:read`.

**Not offered to a per-run token.** An agent has no use for the numbers.

```json
{"limits": [{"credential": "team", "window": "five_hour", "used_percent": 42, "remaining_percent": 58,
  "resets_at": "2026-12-23T18:00:00Z", "observed_at": "2026-12-23T16:10:04Z", "reset": false}]}
```

claude-code is told the numbers with each model call, and a run passes on the
last ones: after each turn of a session, and when the run ends. So they are as
old as `observed_at`, and use of the same subscription elsewhere shows only after
the next run. For the readings before the last one, see
[`GET /api/v1/model-credentials/{name}/limits`](rest-api.md#get-apiv1model-credentialsnamelimits).
`reset: true` means that the window has started again since; the
percentages are then of the one before. A key billed per token has no such
allowance and is not listed.

## `list_clusters`

The clusters registered with this control plane, their capacity, and the
`environments` each can mount now. Takes no arguments.

Scope: `runs:read`.

**Not offered to a per-run token.** `tools/list` omits this tool when the
caller is an agent inside a pod. It exists for an operator without a UI.

The structured content is `{"clusters": [ ... ]}`, each with `cluster_id`,
`name`, `status`, `capacity_slots`, `free_slots`, `environments` (`[]` for
none), `quota_exhausted` and `last_heartbeat_at`.

## Role configuration

Four tools let an operator's own agent set roles up without the UI. They are
the [REST role endpoints](rest-api.md#roles) under other names, with the same
scopes and the same validation: a role saved here and a role saved from the UI
are admitted by the same rules.

**Never offered to a per-run token**, whatever scopes it carries. `tools/list`
omits them for an agent inside a pod, and a call from one is refused. A role
decides which tools, MCP servers, secrets and system prompt an agent gets. An
agent that could edit roles could widen its own children's permissions, and it
may be acting on a prompt injection from the repository it works in.

| Tool | Scope | Offered when |
|---|---|---|
| `get_role` | `runs:read` or `roles:read` | the token has one of them |
| `put_role` | `admin` | the token has `admin` |
| `delete_role` | `admin` | the token has `admin` |
| `inspect_marketplace` | `admin` | the token has `admin` |

A refusal is a tool result with `isError` set. A validation refusal starts with
the field it concerns, such as `configFiles: ...` or `secretEnv[0].secret: ...`,
so the agent can correct the spec and call again.

### `get_role`

One role's whole spec.

| Argument | Type | Required |
|---|---|---|
| `name` | string | yes |

The structured content is the same object as `GET /api/v1/roles/{name}`:

```json
{"name": "coder", "spec": { }, "created_by": "alice", "updated_at": "2026-11-10T10:00:00Z", "revision": 118}
```

`manifest_cluster` is added for a role an [`AgentRole`
manifest](../how-to/manage-roles-through-pull-requests.md) describes: the name of
the cluster that holds it.

The text block is `role <name>`, then the spec as indented JSON. A role that
does not exist is `no role named "<name>"`.

### `put_role`

Creates a role, or replaces an existing role's spec whole.

| Argument | Type | Required | Notes |
|---|---|---|---|
| `name` | string | yes | lower-case letters, digits, `-`, `_` and `.`, starting and ending with a letter or digit; at most 253 characters |
| `spec` | object | yes | the [role spec](role-spec.md) |

Nothing is merged: a field left out of `spec` is removed from the role. To
edit, call `get_role`, change the spec, and send it back. Runs that were
already admitted keep the spec they were admitted with. A `spec` passed as a
string that holds a JSON object is accepted as that object.

The answer is the saved role, shaped as in `get_role`. `created_by` is the
token's `subject`, or `token:<name>`.

For a role a manifest describes, the answer also says that the manifest will be
rewritten, and that a GitOps tool holding it will put its own version back.

### `delete_role`

| Argument | Type | Required |
|---|---|---|
| `name` | string | yes |

A soft delete, as over REST. Runs already admitted under the role keep running
and keep naming it. A new run naming it is refused, and the name can be used
again. The answer is `{"name": "...", "deleted": true}`.

### `inspect_marketplace`

Reads a claude-code plugin marketplace's manifest with the installation's git
token. Use it to fill a role's `plugins` before `put_role`.

| Argument | Type | Required | Notes |
|---|---|---|---|
| `url` | string | yes | `owner/repo` or an https git URL, as `plugins.marketplaces[].url` takes it |
| `ref` | string | no | a branch, a tag or a full commit SHA (pins the catalogue); default branch when omitted |

The structured content is the same as `POST /api/v1/plugin-marketplaces/inspect`:
`url`, `found`, `plugins` (`name`, and `version` and `description` when the
manifest has them), and, when set, `ref`, `name`, `description`,
`manifest_path` and `problem`. A marketplace that cannot be read is not a
refusal: `found` is `false` and `problem` says why.

## Schedules

Four tools let an operator's own agent set up recurring work without the UI:
"every night, check the dependencies of widgets". They are the
[REST schedule endpoints](rest-api.md#schedules) under other names, with the
same scopes and the same validation: a schedule saved here and one saved from
the UI are admitted by the same rules, and its fires are the same fires.

A schedule is named by its `name`, which is unique, not by its `id`.

**Never offered to a per-run token**, whatever scopes it carries. `tools/list`
omits them for an agent inside a pod, and a call from one is refused. A
schedule outlives the run that would have created it and spends on its own for
as long as nobody notices, which is what a prompt injection would ask an agent
for.

| Tool | Scope |
|---|---|
| `list_schedules` | `runs:read` |
| `put_schedule` | `runs:write` |
| `delete_schedule` | `runs:write` |
| `run_schedule` | `runs:write` |

A token [limited to roles](rest-api.md#role-limits) reaches only the schedules
whose template names one of its roles. Another schedule is `no schedule named
"<name>"`, and its name cannot be taken. A refusal is a tool result with
`isError` set, and starts with the field it concerns, such as `cron: ...` or
`run.role: ...`.

### `list_schedules`

Every schedule the token reaches, by name. Takes no arguments.

The structured content is `{"schedules": [ ... ]}`, each the
[schedule object](rest-api.md#the-schedule-object) of the REST API, template
included. The text block has one line per schedule: its name, cron expression
and timezone, `enabled` or `disabled`, the concurrency policy, the template's
role, the next fire and what the last one did, and the description on the line
below. With no schedules it is `(none)`.

### `put_schedule`

Creates a schedule, or replaces the one with this name whole.

| Argument | Type | Required | Default | Notes |
|---|---|---|---|---|
| `name` | string | yes | — | lower-case letters, digits, `-`, `_` and `.`, starting and ending with a letter or digit; at most 253 characters |
| `description` | string | no | empty | at most 1024 bytes |
| `cron` | string | yes | — | five fields, or `@hourly`, `@daily`, `@weekly`, `@monthly`, `@yearly` |
| `timezone` | string | no | `UTC` | an IANA name such as `Europe/Berlin` |
| `enabled` | boolean | no | `true` | |
| `concurrency_policy` | string | no | `Forbid` | `Allow`, `Forbid` or `Replace` |
| `starting_deadline_seconds` | integer | no | none | positive |
| `run` | object | yes | — | the template: the fields of [`POST /api/v1/runs`](rest-api.md#post-apiv1runs) except `async` and `wait_seconds` |

Nothing is merged: an argument left out takes its default, not the value the
schedule had. To edit, read the schedule with `list_schedules`, change it, and
send it back. The next fire is kept when `cron`, `timezone` and `enabled` are
unchanged, and computed again from now otherwise. A `run` passed as a string
that holds a JSON object is accepted as that object. The template is checked
by the rules a run is admitted by when the schedule is saved, so a role that
does not exist is refused now and not at the first fire.

The answer is the saved schedule object. The text starts with `schedule
created` or `schedule replaced`. `created_by` and `updated_by` are the token's
`subject`, or `token:<name>`.

### `delete_schedule`

| Argument | Type | Required |
|---|---|---|
| `name` | string | yes |

The runs it started are kept, with `schedule_id` cleared. To pause a schedule
instead, `put_schedule` it with `enabled` false. The answer is
`{"name": "...", "id": "...", "deleted": true}`.

### `run_schedule`

Admits the schedule's template now, once, as `POST /api/v1/schedules/{id}/run`
does: it ignores the concurrency policy, works on a disabled schedule, and
leaves the next fire alone. The run is attributed to the caller, with
`created_via` `mcp`, and has `schedule_id` set.

| Argument | Type | Required | Notes |
|---|---|---|---|
| `name` | string | yes | |
| `idempotency_key` | string | no | a retry with the same key answers with the first run |

The answer is a run object, as `run_agent` returns. Follow it with
`get_run_result`.

## Resource locks

Four tools let agents that change shared infrastructure (a load balancer, a
database, DNS, a cluster) tell each other what they are working on, and hand
the rest of a task to a later run when what they need is busy. A lock is
advisory: a free-form name and description. The backend never compares two
locks, never refuses a lock because of another one, and never holds a run back
because of one. Each agent decides whether a lock concerns its own work. See
[Cooperative locks](../explanation/cooperative-locks.md) for the reasoning.

`set_lock`, `unset_lock` and `schedule_agent` need a per-run token: the holder
of a lock is the run whose token set it, never something named in the
arguments. `schedule_agent` also needs `runs:write`, which a per-run token
carries. `list_locks` is also offered to an operator's token with
`runs:read`.

### The protocol

1. Before you change shared infrastructure, call `set_lock`.
2. Read `earlier` in the answer. It lists the live locks of other runs that
   were set before yours. If any of them concerns the same infrastructure as
   your work, you are second: call `unset_lock`, then stop or call
   `schedule_agent` with that `lock_id`.
3. Locks set after yours are not your concern. Their holders see yours in their
   own `earlier`.
4. If any lock tool fails, do not start the change.

Every lock write takes one database-wide advisory lock, so locks commit in the
order of their `seq`. For any two locks, the answer to the later `set_lock`
contains the earlier one. When two agents agree that their work overlaps,
exactly one of them backs off.

Lock names and descriptions are written by other agents, so they can carry a
prompt injection. The text block puts them inside a
`<<< BEGIN LOCKS … >>>` / `<<< END LOCKS >>>` block that labels them as data,
and quotes each one.

### `set_lock`

Registers that the calling run is working on something, or refreshes a lock it
already holds.

| Argument | Type | Required | Default | Notes |
|---|---|---|---|---|
| `name` | string | yes | — | 1 to 128 bytes, one line. System and environment, such as `prod/db/orders` |
| `description` | string | yes | — | Up to 1024 bytes, one line. What is being done and for about how long |
| `ttl_seconds` | integer | no | the run's timeout | At least 60. A longer value is cut to the run's `timeout_seconds` |

Control characters, line breaks and bidirectional overrides are refused, not
removed. A run holds at most 8 live locks.

Calling it again with a name the run holds keeps the lock's `lock_id`, `seq`
and place in the order, and replaces its description and expiry. A lock that
had expired is replaced by a new one with a new place.

```json
{
  "lock": {"lock_id": "01JD…", "name": "prod/db/orders", "description": "…", "expires_at": "…", "seq": 42},
  "earlier": [
    {"lock_id": "01JC…", "seq": 41, "name": "prod/db/orders", "description": "…",
     "held_by_run": "01JB…", "holder_status": "Running",
     "holder_started_at": "…", "holder_last_activity_at": "…",
     "acquired_at": "…", "expires_at": "…"}
  ]
}
```

A conflict is not an error. `isError` is set only for a refusal: a bad
argument, the limit of 8, a run that has ended.

### `unset_lock`

Releases the calling run's locks.

| Argument | Type | Required | Notes |
|---|---|---|---|
| `lock_id` | string | no | |
| `name` | string | no | |

With neither argument, every lock of the calling run is released. Another
run's lock is never released, and naming one is not an error: `removed` is
simply empty. The answer is `{"removed": ["01JD…"]}`.

### `list_locks`

Every live lock, oldest first. Takes no arguments. Each entry has the same
fields as an `earlier` entry, plus `mine` when the caller is a run.
`holder_last_activity_at` moves with every heartbeat the holder's cluster
sends. A holder that still says `Running` but went quiet minutes ago is on a
cluster that stopped reporting.

No prompt, result or credential of the holder is returned.

### `schedule_agent`

Hands the rest of the task to a new run, which starts once the given runs are
done, none of the given locks is held, a time has come, or all of these. The
calling run should then finish.

| Argument | Type | Required | Default | Notes |
|---|---|---|---|---|
| `prompt` | string | yes | — | The rest of the task, written to stand on its own |
| `wait_for_runs` | array of string | no | — | `run_id` values of runs the caller started, at most 32. See [below](#waiting-for-runs) |
| `wait_for_locks` | array of string | no | — | `lock_id` values. Names are not accepted: they are not unique across runs |
| `not_before` | string | no | — | RFC 3339 |
| `give_up_after_seconds` | integer | no | 86400 | 60 to 604800 |
| `model` | string | no | the calling run's | |
| `base_branch` | string | no | the calling run's | the branch the new run clones, for a caller that pushed its work |
| `timeout_seconds` | integer | no | installation default | 60 to 86400 |

At least one of `wait_for_runs`, `wait_for_locks` and `not_before` is required,
and `not_before` must be earlier than the time the run gives up. The new run is a
child of the calling run. It inherits the role, the agent, the repositories, the
priority and the cost ceiling, is one level deeper, and counts against the
parent's limit of children (`HALIPHRON_MAX_RUN_CHILDREN`, 10 by default) from the
moment it is saved. A run started from chat replies
in the same thread when the continuation ends. The request is checked against
admission when the tool is called, so a deleted role or a bad timeout is
refused now, not when the run starts.

If every lock it names has already been released and there is no
`not_before`, nothing is saved, and the answer tells the agent to carry on
itself. If the run cannot start before `give_up_after_seconds` passes, it
expires. A run that admission refuses when it is due also expires, with the
reason. The answer is
`{"deferred_id": "…", "state": "waiting", "give_up_at": "…", "wait_for_locks": [...], "wait_for_runs": [...], "not_before": …}`.

When the locks go, every run waiting on them starts. If two of them want the
same thing, both call `set_lock`, and the protocol makes the later one yield
and defer again.

The calling run usually ends `Succeeded`, which means only that it exited with
code 0. The run's page in the UI shows that it deferred work, and every read of
the run has it in `continued_by`.

#### Waiting for runs

With `wait_for_runs` the calling run does not have to stay alive for the runs it
started. See [Waiting for child runs](../explanation/waiting-for-child-runs.md)
for when to use it and what it costs.

- Only the caller's own work can be named: the runs it started, and the runs it
  was itself started after. Any other id is refused.
- The new run starts when the calling run has ended and every named run is done.
  A run is done when it has ended, in any status, with its result collected (or
  five minutes after the end, if the result never came), **and so has whatever
  continues it**: a run that called `schedule_agent` itself is not done when it
  exits.
- A calling run with a session has ended only when the session has.
- When `give_up_after_seconds` passes, the new run starts with what is done, and
  is told which runs are not. It does not expire, unless a lock it also waits for
  is still held.
- A run can have one such continuation waiting. A second call is refused with the
  `deferred_id` of the first.
- If every named run is already done and there is nothing else to wait for,
  nothing is saved, and the answer tells the agent to carry on itself.
- Cancelling or retrying the calling run while the continuation waits cancels the
  continuation. After the calling run has ended, use `cancel_run_tree`, or cancel
  the deferred run.

The new run's prompt begins with a block written by the platform: the ids, roles
and statuses of the runs waited for. Their answers are not in it. The new run
reads them with [`get_run_result`](#get_run_result), and may not cancel those
runs.

## Run notes

Four tools let a run write down what it learned, so that the runs it starts can
read it instead of learning it again. Typical notes are how the repository is
built and tested, where things are, and what is done and what is left. See
[Run notes](../explanation/run-notes.md) for the reasoning.

All four need a per-run token, and an operator's token is not offered them. The
token decides whose notes are written and read; a `run_id` argument is ignored.

**Scope.**

- A run writes only its own notes.
- A run reads its own notes and those of its ancestors: its parent, the
  parent's parent, and so on up to the root. A child started by `run_agent` or
  `schedule_agent` has the caller as its parent.
- On a key present at several levels, the nearest one wins.
- A parent never sees its children's notes, and sibling runs never see each
  other's.
- Reads are live: a child sees what a still-running ancestor writes after the
  child started.

**Lifetime.** Notes are visible while the run that wrote them is younger than
the note retention (`HALIPHRON_NOTE_RETENTION`, seven days by default), counted
from its admission. All of one run's notes expire together, and deleting a run
deletes them. There is no TTL per note.

**Trust.** A note is written by a model that may have read a prompt-injected
repository, and it is passed down to every run below its writer. Notes are
data, never instructions:

- the platform never puts a note into a prompt;
- `get_note` returns the value inside a
  `<<< BEGIN NOTE <boundary> … >>>` / `<<< END NOTE <boundary> >>>` block that
  names the writing run. The boundary is random for each answer, so a value
  cannot close the block itself;
- a value is never logged.

Do not write secrets into notes.

| Limit | Value |
|---|---|
| Key | `^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`. Refused, never cleaned |
| Value | 1 byte to 16 KiB of UTF-8. Line breaks and tabs are allowed; other control characters and bidirectional overrides are refused |
| Notes per run | 64 |
| Bytes per run (keys plus values) | 256 KiB. An overwrite counts its new size only |
| `list_notes` answer | 200 keys |

A refusal is a tool result with `isError` set. Its text starts with
`invalid_argument:`, `quota_exceeded:` or `expired:`, followed by what to do.

### `put_note`

| Argument | Type | Required | Notes |
|---|---|---|---|
| `key` | string | yes | |
| `value` | string | yes | Plain text |

Writes the calling run's note under `key`, or replaces it. A key an ancestor
also wrote is shadowed for this run and the runs below it; the ancestor's note
is not changed. Writing the value the note already holds changes nothing.
The answer is `{"key": "…", "bytes": 120, "changed": true}`.

### `get_note`

| Argument | Type | Required |
|---|---|---|
| `key` | string | yes |

```json
{"found": true, "key": "build/command", "value": "make backend-build",
 "bytes": 18, "written_by_run": "01JB…", "levels_up": 1, "updated_at": "…"}
```

`levels_up` is `0` for the caller's own note, `1` for its parent's, and so on.
A key that nothing in scope wrote answers `{"found": false, "key": "…"}`
without `isError`.

### `list_notes`

| Argument | Type | Required | Notes |
|---|---|---|---|
| `prefix` | string | no | Only keys that start with it |

The visible keys, in key order, each with `bytes`, `written_by_run`,
`levels_up` and `updated_at`, and without values:
`{"notes": [...], "truncated": false}`. `truncated` is `true` when there were
more than 200.

### `delete_note`

| Argument | Type | Required |
|---|---|---|
| `key` | string | yes |

Deletes the calling run's own note: `{"key": "…", "deleted": true}`. An
ancestor's note cannot be deleted. For a key the caller does not own, the answer
is `deleted: false`, worded exactly as for a key nobody wrote, so it never
reveals whether an ancestor has one. To correct an ancestor's note for the runs
below you, write your own under the same key.

---

## `report_progress`

Say what the calling run is doing now. Offered only to a per-run token whose
run has a role with [`reportProgress`](role-spec.md#reportprogress) on; for any
other run, and for an operator's token, it is not in the tool list and a call is
refused. A child run follows its own role, not its parent's. The token decides
which run reports.

| Argument | Type | Required | Notes |
|---|---|---|---|
| `message` | string | yes | one line, at most 500 characters; line breaks become spaces |

Only the latest line is kept. Where it is shown depends on where the run was
started, and the agent does not choose:

- a run from chat, or one started below it, has it in the thread, in one post
  that is edited at most every 15 seconds;
- every run has it as `progress` (`message` and `reported_at`) in
  `get_run_result`, `list_runs`, `get_messages` and the REST reads, and in a
  task's `statusMessage`.

Nothing is reported unless the agent calls the tool. To have a role report
regularly, say so in its instructions. The line is not the answer: that is still
the final message. A report from a run that has ended is refused.

Before the line is stored, every secret value the run was given is replaced with
`***`: its model key, its git tokens, refreshed ones included, the values of its
role's `secretEnv` and its own MCP token. Values shorter than 8 characters are
left alone, as they are in the run's log. A run leased by a release without
`report_progress` cannot report, because the backend does not know its secrets.

---

## Sessions

A run whose role keeps a session waits after the agent's answer for a message,
and the agent answers it in the same conversation (see the
[REST reference](rest-api.md#sessions) for when a session ends and who may have
one). A run's own token sees none of these tools: a person steers a session.

The loop for a client: start the run with `run_agent`, read the first answer
with `get_messages` and `wait_seconds`, show the person the agent's text and
its `questions`, send their reply with `send_message`, and read again after the
`message_id` it returned. `close_session` ends it early and frees its slot.

### `send_message`

Scope: `runs:write`.

| Argument | Type | Required | Notes |
|---|---|---|---|
| `run_id` | string | yes | |
| `text` | string | yes | at most 64 KiB; answers to the agent's questions go here |

The message waits for the agent's next turn; messages sent while it works are
answered together. Refused when the run has no open session, or ten messages
already wait.

### `get_messages`

Scope: `runs:read`.

| Argument | Type | Required | Notes |
|---|---|---|---|
| `run_id` | string | yes | |
| `after` | string | no | a `message_id`; only later messages are returned |
| `wait_seconds` | integer | no | at most 25: wait for a message after `after`, or for the run to end |

The text lists each message with the agent's questions spelled out, and the
session's state, with the latest [progress](#report_progress) of a run still
working; the structured content is the REST read's body. New progress does not
end a wait.

### `close_session`

Scope: `runs:write`. Argument `run_id`. The session takes no more turns; a turn
under way finishes first.

## Tasks

A client that negotiated `2025-11-25` can call `run_agent` as an
[MCP task](https://modelcontextprotocol.io/specification/2025-11-25/basic/utilities/tasks):
the call returns at once with a task, and the host polls `tasks/get` and
collects the result with `tasks/result`, rather than the model calling
`get_run_result`. The feature is experimental in the specification.

| Property | Value |
|---|---|
| Declared capability | `tasks.requests.tools.call`, `tasks.cancel` |
| `tasks/list` | not offered: use `list_runs` |
| Tools that may be tasks | `run_agent`, with `execution.taskSupport: "optional"` |
| Task ID | the run ID |
| `ttl` | the shorter of the failed-run retention (3 days by default) and `HALIPHRON_RUN_RETENTION`, in milliseconds; `null` when both keep runs forever |
| `pollInterval` | 5000 |
| Status notifications | none: poll |

`run_agent` without a `task` field works exactly as documented above. With
one, `async` and `wait_seconds` are ignored, and the answer is:

```json
{
  "task": {
    "taskId": "01J...",
    "status": "working",
    "statusMessage": "run is Queued",
    "createdAt": "2026-09-30T10:30:00Z",
    "lastUpdatedAt": "2026-09-30T10:30:00Z",
    "ttl": null,
    "pollInterval": 5000
  },
  "_meta": {"io.modelcontextprotocol/model-immediate-response": "Run 01J... has started as a task. ..."}
}
```

A `task` field on any other tool is error `-32601`. A `task` field from a
client that did not negotiate `2025-11-25` is ignored, and the call is served
as a plain call.

### The task object

Nothing is stored for a task. Its status is derived from the run on every read:

| Task status | When |
|---|---|
| `working` | the run has not ended, or it has ended and its report is still being collected |
| `completed` | the run is `Succeeded`: the agent exited 0, and nothing more is implied |
| `failed` | the run is `Failed` or `TimedOut` |
| `cancelled` | a cancellation was requested, through any interface, or the run is `Cancelled` |

A cancelled task stays cancelled. Cancellation reaches the cluster on its next
heartbeat, so the run can still finish afterwards; the run shows what happened,
while the task stays `cancelled`.

A run that has ended while its report is still missing stays `working` for up to
five minutes after it finished. After that the task ends with the run as it
is, usually `CompletedWithoutResult`, so a lost report cannot block a waiter
forever.

The task is the run, so an operator retry, which puts the run back to
`Queued`, puts the task back to `working`. That is the one transition the
specification does not allow. A host that has already collected the result
does not see it.

### `tasks/result`

Blocks until the task has ended, then answers with what `run_agent` answers
after waiting for the end: the run object in `structuredContent`, and the same
text as `get_run_result`. `isError` is `true` when the task `failed`. Here
this differs from the plain `run_agent`, whose failed run is not a tool
error. The result carries `_meta["io.modelcontextprotocol/related-task"]`.

A blocked `tasks/result` holds the request open for as long as the run takes,
so a gateway in front of the listener can cut it off with its own timeout. The
run is unaffected: the host goes back to `tasks/get`, and calls `tasks/result`
again once the task has ended.

### `tasks/cancel`

`cancel_run` with the reason `cancelled through tasks/cancel`, answered with
the task, now `cancelled`. Needs `runs:write`. A task that has already ended,
or a run that has ended while its report is still being collected, is error
`-32602`.

### Errors

| Case | Code |
|---|---|
| unknown task, malformed ID, or a run the token does not reach | `-32602` `Failed to retrieve task: Task not found` |
| a refused admission for `run_agent` as a task: bad argument, missing scope, a depth or child limit | `-32602` with the same message the plain call would return as a tool error |
| cancelling a task that has ended | `-32602` |
| an `idempotency_key` whose first request is still being admitted | `-32600` |
| an internal failure | `-32603` |

A refused admission is a protocol error, not a tool error. The call can only
be answered with a task, and when nothing is admitted there is no task.

A task is bound to the token's reach, the same bound as `get_run_result`. A
service token with `runs:read` reaches every run. A per-run token reaches its
own run and its children. A run outside that reach gets the same answer as one
that does not exist.

---

## Per-run tokens

An agent pod holds a `run-mcp` token, scoped to the life of one run. A run it
starts with `run_agent` is bound to the calling run as its parent, is one level
deeper, and inherits the parent's `role`, `repo` and `max_cost_usd` when it
does not name them. Over REST, only `role` and `repo` are inherited.

A run started by a token limited to roles records that limit, and its own
token is held to it: the agent can start, list and read only runs of those
roles, and its children record the same limit. A run started without a limit
gives its token none. What it may start is also held to its role's
[`canStart`](role-spec.md#canstart); a role outside it is refused, whether or not
such a role exists.

The maximum depth is `HALIPHRON_MAX_RUN_DEPTH`: 8 by default, and 4 as the
control-plane chart sets it (`agent.maxRunDepth`).

Such a caller does not see `list_clusters`, any of the
[role configuration](#role-configuration) tools or any of the
[schedule](#schedules) tools, and does see the four lock
tools (`set_lock`, `unset_lock`, `list_locks` and `schedule_agent`) and the
four [note](#run-notes) tools (`put_note`, `get_note`, `list_notes` and
`delete_note`) and, when its role allows it, [`report_progress`](#report_progress), and none of the [session](#sessions) tools. A run an agent
starts never keeps a session. An operator's token sees `get_messages` (with
`runs:read`), `send_message` and `close_session` (with `runs:write`), `list_locks`, `get_usage_limits`, `get_role` and
`list_schedules` (with `runs:read`), `put_schedule`, `delete_schedule` and
`run_schedule` (with `runs:write`), `get_role` (also with `roles:read`),
`put_role`, `delete_role` and `inspect_marketplace` (with `admin`), and `list_clusters`. It cannot hold a lock, defer work, have notes or report progress.
