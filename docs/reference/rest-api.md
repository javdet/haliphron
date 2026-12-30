# REST API

The public HTTP API, served on `:8080` by default. It is the surface used by
scripts, CI, Alertmanager and the web UI. The chat bots run inside the backend
and call the same use cases directly, not over this API.

Defined in [`backend/restapi/`](../../backend/restapi/).

## Base path

```
/api/v1
```

The version is in the path, not in a header.

## Conventions

| Property | Value |
|---|---|
| Field naming | `snake_case` |
| Request and response media type | `application/json` |
| Maximum request body | 8 MiB (8388608 bytes) |
| Authentication | `Authorization: Bearer <token>` on every endpoint but the [Mattermost webhook](#post-apiv1integrationsmattermostwebhook) and [Alertmanager's delivery](#post-apiv1alert-receiversidalerts) |
| Time format | RFC 3339 |
| Money | decimal string, e.g. `"1.250000"` |
| Identifiers | ULID strings |

The machine contracts — the Cluster API, the `AgentRun` CRD and the pod
webhook — use `camelCase`. This API does not.

## Authentication and scopes

Every request carries a bearer token, with two exceptions. The Mattermost
outgoing-webhook endpoint's caller is a chat server that cannot hold one of
these tokens; it authenticates with the webhook's own token instead (see
[below](#post-apiv1integrationsmattermostwebhook)). Alertmanager delivers to an
alert receiver with that receiver's own credential (see
[below](#post-apiv1alert-receiversidalerts)). There are five scopes;
`admin` implies the other three.

| Scope | Value |
|---|---|
| Read runs, roles and clusters | `runs:read` |
| Create, cancel and retry runs | `runs:write` |
| Read roles, without reaching runs | `roles:read` |
| Everything, including creating, changing and deleting roles, deleting runs, secrets, tokens and clusters | `admin` |

`roles:read` reaches the roles of the token's [role limit](#role-limits), every
role without one. Nothing short of `admin` changes a role; there was a
`roles:write` scope in 0.8.2, and asking for it is a `422`.

Tokens have three kinds: `user`, `service` and `run-mcp`. The installation's
bootstrap admin token is a `user` token, and every token
[`POST /api/v1/tokens`](#post-apiv1tokens) issues is a `service` token. A
`run-mcp` token is issued to an agent pod for the life of one run; requests made
with it record the run as the parent of anything it creates. It does not read
what an operator configured: `GET /roles/{name}`, and every read of `/schedules`
and `/alert-receivers`, is `403 forbidden`. `GET /roles` gives it each role's
name and `description`, and leaves out the rest of the spec and who saved it.

### Role limits

A token without `admin` may also be limited to a list of roles
(`allowed_roles`). A limited token reaches only the runs admitted under one of
those roles. It never reaches a run without a role.

| What | A limited token |
|---|---|
| `GET /runs`, `GET /stats/runs`, `GET /stats/roles`, `GET /deferred-runs` | lists or counts only the runs of its roles; a `role` filter outside them lists nothing |
| `GET /runs/{id}` and its `result`, `logs`, `attempts` and `inputs`; `GET /runs/{id}/tree`; `POST /runs/{id}/cancel`, `/cancel-tree` and `/retry` | `404 not_found` for a run of another role or without a role |
| `GET /roles`, `GET /roles/{name}` | only its roles; another role is `404 not_found` |
| `POST /runs` | `403 forbidden`, `field` `role`, for a role outside the limit or no role |
| `/schedules`, `/tracker-triggers`, `/alert-receivers` and their deliveries and suppressions (reads) | only those whose template names one of its roles; another is `404 not_found` |
| `PATCH`, `DELETE` and `POST …/run` on a schedule | `404 not_found` for a schedule outside the limit |
| `POST` and `PATCH /schedules` | `403 forbidden`, `field` `role`, for a template whose role is outside the limit or empty |
| `GET /deferred-runs/{id}`, `POST /deferred-runs/{id}/cancel` | `404 not_found` for a row whose run would be of another role |

A run records the limit it was admitted under. Its `run-mcp` token is held to
that limit, not to anything on the token's own row: an agent started by a
limited token reaches the same roles as the token, and so do the children it
starts. A schedule records the limit of whoever last saved it, and its fires
are admitted under that limit. "Run now" is admitted under the caller's limit.

A `run-mcp` token is also held to its role's
[`canStart`](role-spec.md#canstart): `POST /runs` under another role is
`403 forbidden` with `field` `role`, and `GET /roles` leaves that role out.

A `run-mcp` token has a second bound, on which runs it reads: its own run, the
runs it started, and the runs it was started to continue after. `GET /runs/{id}`
and everything below it, except `/tree`, answer `404 not_found` for any other,
`GET /runs` lists the runs it started, and `GET /deferred-runs` lists the work it
deferred.

Locks, clusters, model credentials (including
[`GET /stats/model-credentials`](#get-apiv1statsmodel-credentials)) and the
installation's settings are not limited by role.

## Errors

Every failure returns this envelope:

```json
{
  "error": {
    "code": "invalid_request",
    "message": "a name is required",
    "field": "name"
  }
}
```

`field` is present when the refusal is attributable to one request field.

| Status | `code` | Meaning |
|---|---|---|
| 400 | `invalid_request` | the body could not be read or is not valid JSON, or a `since` query parameter is not RFC 3339 |
| 401 | `unauthenticated` | no bearer token, or the token is not usable |
| 403 | `forbidden` | the token does not carry the required scope, its [role limit](#role-limits) does not reach the role asked for, or a `run-mcp` token tried an operator's write (a schedule, an alert receiver, another run's deferred work) |
| 404 | `not_found` | no such object |
| 409 | `run_terminal` | the run has already ended |
| 409 | `run_live` | the run has not ended, so it cannot be deleted |
| 409 | `token_live` | the token has not been revoked and has not expired, so it cannot be removed |
| 409 | `bootstrap_token` | the bootstrap token's row is never removed |
| 409 | `cluster_live` | the cluster has not been revoked, so it cannot be deleted |
| 409 | `role_source_taken` | another cluster is the role source |
| 409 | `cluster_revoked` | a revoked cluster cannot be the role source |
| 409 | `cluster_in_use` | runs still record the cluster, so it cannot be deleted |
| 409 | `credential_in_use` | a model key is a default, used by a role or by an unfinished run; see [below](#delete-apiv1model-credentialsname) |
| 409 | `deferred_settled` | the deferred run is no longer waiting |
| 409 | `in_flight` | a request with this `Idempotency-Key` is still being processed; `Retry-After: 1` is set |
| 409 | `no_kek` | a managed secret was sent to an installation with no key encryption key |
| 409 | `managed_by_environment` | the integration is configured by the deployment's environment and cannot be saved here |
| 409 | `name_taken` | another schedule, alert receiver or tracker trigger has this name |
| 413 | `too_large` | the request body exceeds 8 MiB, or the prompt exceeds its limit (512 KiB by default) |
| 422 | `invalid_request` | the request is well formed and refused |
| 422 | `idempotency_conflict` | this `Idempotency-Key` was used with a different body |
| 500 | `internal` | the request could not be completed |
| 503 | `unavailable` | Alertmanager's delivery only: the notification could not be handled; `Retry-After: 5` is set |

401 does not distinguish unknown, revoked and expired tokens.

A path or method this API does not serve is answered by the router itself, with
a plain-text `404` or `405` and no envelope.

## Idempotency

`POST /api/v1/runs` and `POST /api/v1/schedules/{id}/run` accept an
`Idempotency-Key` request header. A repeat with
the same key and the same body returns the first request's response verbatim
with status `200`. The same key with a different body is refused with `422`
`idempotency_conflict`. A repeat that arrives while the first request is still
being admitted is refused with `409 in_flight` and `Retry-After: 1`.

A key is remembered for `HALIPHRON_IDEMPOTENCY_TTL` (24 hours by default). A
request that is refused releases its key, so a corrected retry under the same
key is a new request. The two endpoints keep separate key spaces.

---

## Runs

### `POST /api/v1/runs`

Scope: `runs:write`. Admits one run.

Request fields:

| Field | Type | Required | Default | Notes |
|---|---|---|---|---|
| `prompt` | string | yes | — | not blank; maximum 512 KiB unless `HALIPHRON_MAX_PROMPT_BYTES` sets another, `413 too_large` over it |
| `agent` | string | no | the role's, then installation default | `claude-code`, `codex`, `opencode` or `antigravity` |
| `model` | string | no | the role's, then installation default | |
| `role` | string | no | none | a configured role name; an unknown one is `422`, `field: "role"` |
| `repo` | string | no | none | clone URL, at most 2048 characters, without credentials; omitted means a run with no repository |
| `base_branch` | string | no | `main` | must match `^[A-Za-z0-9][A-Za-z0-9._/-]{0,254}$`; the branch the clone checks out |
| `repos` | array | no | none | several repositories instead of `repo` and `base_branch`; see below |
| `timeout_seconds` | integer | no | installation default | 60 to 86400 |
| `max_cost_usd` | string | no | none | decimal, `^[0-9]{1,12}(\.[0-9]{1,6})?$` |
| `max_turns` | integer | no | role or none | |
| `priority` | integer | no | 0 | -1000 to 1000 |
| `session` | boolean or object | no | the role's | for a role that keeps a [session](#sessions): `false` for a one-shot run, or `{idle_timeout_seconds, max_lifetime_seconds, max_turns}`, each at most the role's. A session on a role without one is `422` |
| `async` | boolean | no | `true` | `false` holds the connection until the run ends |
| `wait_seconds` | integer | no | 300 | bounds a synchronous call |

Returns a [run object](#the-run-object). A refused field is `422
invalid_request` naming it.

There is no `target_branch` and no `create_pr`. The run clones the repository on
its base branch and pushes nothing itself: the agent creates and names a branch,
commits, pushes and opens a pull request when its task calls for one, with the
run's git credential (see [provide run
credentials](../how-to/provide-run-credentials.md#the-agent-holds-the-git-token)).
A request that still sends either field is refused with `422 invalid_request`
naming it, rather than ignored: a caller sending `create_pr` expects a pull
request nobody will open. A schedule's or an alert receiver's `run` template is
refused the same way.

**Several repositories.** `repos` lists the repositories of a run that works in
more than one. `repos[0]` is the working repository — the one `repo` names, cloned
to `/workspace` — and the rest are cloned beside it under `/repos/<name>` before
the agent starts, each on its base branch. What the agent does in each — a
branch, a push, a pull request — is its own decision, as in the working
repository. `repos` cannot be combined with `repo` or `base_branch`.

| Entry field | Type | Required | Default | Notes |
|---|---|---|---|---|
| `url` | string | yes | — | `http(s)` clone URL without credentials, at most 2048 characters; no repository twice |
| `base_branch` | string | no | `main` for the first, the remote's default for the others | |
| `name` | string | no | the URL's last segment, without `.git`, made unique with `-2`, `-3` | directory under `/repos`, `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`; not allowed on `repos[0]` |
| `depth` | integer | no | `1` | clone depth, `0` for a full clone; not allowed on `repos[0]` |

The number of entries is bounded by [`max_repos_per_run`](#get-apiv1run-limits)
(default 10). A request over it is refused with `422 invalid_request`, `field:
"repos"`, naming the limit. A repository URL that carries credentials is
refused for `repo` as well as for `repos`.

A run with extra repositories is leased only to a controller that declares the
`extraRepos` feature; on a cluster with an older controller it stays `Queued`.

| Status | When |
|---|---|
| 202 | admitted; `async` was true, or the wait elapsed first |
| 200 | `async` was false and the run finished within the wait, or the request was an idempotent replay |

When the caller presents a `run-mcp` token, `parent_run_id` is set to that
token's run and `depth` to the parent's depth plus one. An omitted `role` or
`repo` is inherited from the parent. The maximum depth is
`HALIPHRON_MAX_RUN_DEPTH` (8 by default, 4 as the control-plane chart sets it),
and one run may start at most `HALIPHRON_MAX_RUN_CHILDREN` children over its
whole life (10 by default); past either, the request is refused with `422
invalid_request` (`field` `depth` or `parent_run_id`).

### `GET /api/v1/runs`

Scope: `runs:read`. Most recent first.

| Query parameter | Type | Default | Notes |
|---|---|---|---|
| `status` | string, repeatable | all | a stored status, such as `Queued`, `Running` or `Failed` |
| `role` | string | all | |
| `agent` | string | all | |
| `cluster_id` | ULID | all | |
| `parent_run_id` | ULID | all | |
| `schedule_id` | ULID | all | the runs a schedule fired or was run now for |
| `alert_receiver_id` | ULID | all | the runs an alert receiver's notifications started |
| `tracker_trigger_id` | ULID | all | the runs a tracker trigger started, and the runs those started |
| `issue_key` | string | all | the runs that work on one issue, such as `DO-1`, whichever trigger started them |
| `q` | string | — | a case-insensitive substring of the repository URL or the model |
| `limit` | integer | 50 | at most 200; a larger value is read as 50 |
| `before` | ULID | — | cursor |

```json
{
  "runs": [ /* run objects */ ],
  "next_before": "01J..."
}
```

`next_before` is present only when the page was full. Pass it as `before` for
the next page.

### `GET /api/v1/runs/{id}`

Scope: `runs:read`. Returns a [run object](#the-run-object).

### `GET /api/v1/runs/{id}/result`

Scope: `runs:read`. Serves a stored object.

| Query parameter | Type | Default |
|---|---|---|
| `key` | string | `result.md` |

`key` is one of `result.md` (`text/markdown`), `output.json` and
`completion.json` (`application/json`) and `logs/agent.log` (`text/plain`).
Any other key is refused with `422`, `field: "key"`.

| Status | When |
|---|---|
| 200 | relay mode: the bytes are streamed, with `Cache-Control: no-store` and `X-Content-Type-Options: nosniff` |
| 302 | object-store mode: `Location` carries a presigned link valid for 15 minutes |

Callers must follow redirects.

### `GET /api/v1/runs/{id}/logs`

Scope: `runs:read`. Lists log chunks.

| Query parameter | Type | Default |
|---|---|---|
| `after` | string | — |
| `limit` | integer | 100; at most 500, a larger value is read as 100 |

```json
{
  "chunks": [
    {"key": "...", "size_bytes": 4096, "at": "2026-09-24T10:00:00Z", "url": "..."}
  ],
  "next_after": "..."
}
```

`url` is a presigned GET in object-store mode, valid for 15 minutes, and this
API's own chunk endpoint in relay mode. `next_after` is the last chunk's key
whenever the page is not empty; pass it as `after` until a page comes back
empty. The answer carries `Cache-Control: no-store`.

### `GET /api/v1/runs/{id}/logs/{chunk}`

Scope: `runs:read`. Streams one chunk as `text/plain; charset=utf-8`.

Relay mode only. In object-store mode the listing hands out presigned links
and nothing reaches this endpoint.

### `GET /api/v1/runs/{id}/attempts`

Scope: `runs:read`. The attempt ledger, by epoch and then attempt. For a token
without a [role limit](#role-limits), a run that does not exist answers an
empty list, not `404`.

```json
{"attempts": [ /* attempt objects */ ]}
```

See [the attempt object](#the-attempt-object).

### `GET /api/v1/runs/{id}/inputs`

Scope: `runs:read`. The files a person sent with the request — today, the
attachments of a chat message — which the agent finds under
`/workspace/.haliphron/inputs/`. A run without any has an empty list.

```json
{"inputs": [
  {"file": "…", "name": "screenshot.png", "media_type": "image/png",
   "size_bytes": 48213, "sha256": "…"}
]}
```

| Field | Meaning |
|---|---|
| `file` | the name under `/workspace/.haliphron/inputs/`, and the last segment of the download path below |
| `name` | the name the file was sent with |
| `media_type` | the type sniffed from the bytes, never the one declared |
| `size_bytes`, `sha256` | of the stored bytes |

### `GET /api/v1/runs/{id}/inputs/{file}`

Scope: `runs:read`. Streams one input, always as a download:
`Content-Disposition: attachment`, `Content-Security-Policy: sandbox`,
`Cache-Control: no-store` and `X-Content-Type-Options: nosniff`. The
`Content-Type` is the sniffed type for PNG, JPEG, GIF, WebP and PDF,
`text/plain; charset=utf-8` for any text, and `application/octet-stream`
otherwise. A name the
run does not have is `404`.

### `POST /api/v1/runs/{id}/cancel`

Scope: `runs:write`. Body: `{"reason": "..."}` — `reason` is optional.

Returns `202` and a [run object](#the-run-object). A run that has already ended
is refused with `409 run_terminal`. The run's per-run token is revoked at once.
A `run-mcp` token may cancel its own run and the runs it started; any other is
`403 forbidden`.

A run still `Queued` is cancelled on the spot: no cluster holds it, and it
reads `Cancelled` with `status_reason` `CancelledBeforeDispatch`. For any other
run delivery is asynchronous: the instruction is recorded and reaches the
cluster on its next heartbeat. See [the pull model](../explanation/the-pull-model.md).

It stops this run alone. The runs it started go on, and the work it deferred
until a lock is free or a time comes still starts; to stop those too, cancel the
tree. Work it deferred until [other runs are done](mcp-tools.md#waiting-for-runs)
is what the run itself would have become, and is cancelled with it.

### `POST /api/v1/runs/{id}/cancel-tree`

Scope: `runs:write`. Body: `{"reason": "..."}` — `reason` is optional.

Cancels a run, every run it started, every run those started, and every
[deferred run](#locks-and-deferred-runs) any of them left waiting. The run named may have
ended already, and may be anywhere in a tree: what is above it and beside it is
not touched. Returns `202` and what it asked to stop:

```json
{
  "run_id": "01K…",
  "runs": [
    {"run_id": "01K…", "parent_run_id": "01K…", "role": "coder", "status": "Running"}
  ],
  "deferred_run_ids": ["01K…"],
  "partial": false
}
```

| Field | Meaning |
|---|---|
| `runs` | the runs that had not ended. One still `Queued` is cancelled on the spot and reads `Cancelled`; any other keeps its status until its cluster stops it, as with [`cancel`](#post-apiv1runsidcancel) |
| `deferred_run_ids` | the deferred runs cancelled; they will not start |
| `partial` | `true` when part of the tree is outside the token's [role limit](#role-limits). That part is not listed and goes on |

Empty lists mean that the whole tree had ended. That is not an error, and
neither is asking twice.

Every run reached, ended ones included, gets `tree_cancelled_at`. From then on
it can neither start a run nor defer one (`422 invalid_request`, `field`
`parent_run_id`), so a run starting a child at the moment of the command leaves
nothing behind. A run that had failed and that its cluster was about to try
again is cancelled when the next attempt starts. The per-run tokens are revoked
at once. An operator's [retry](#post-apiv1runsidretry) of one run lifts the mark
from that run.

A `run-mcp` token may name its own run or any run below it; any other is
`403 forbidden`.

What the runs pushed before they stopped stays pushed. A run started with an
ordinary token, even from inside an agent, has no parent and is in no tree.

### `GET /api/v1/runs/{id}/tree`

Scope: `runs:read`. What `cancel-tree` would stop if it were called now, in the
same shape. It changes nothing.

### `POST /api/v1/runs/{id}/retry`

Scope: `runs:write`. No body. Returns `202` and a [run object](#the-run-object).

A retry is a new ownership of the same run, not a new run: the prompt, the
spec and the storage prefix are kept, `epoch` rises, `attempt` goes back to 1,
and the run is `Queued` again with `status_reason` `OperatorRetry`. It keeps the
role limit it was admitted under, whoever retries it.

A `run-mcp` token cannot retry any run, its own included: `403 forbidden`. An
agent that wants the work done again starts a child, which counts against its
limit on children.

## Sessions

A run whose role keeps a **session** stays after the agent's answer: its pod
waits for a message, and the agent answers it in the same conversation, in the
same working tree. The session ends when it has been idle for
`idle_timeout_seconds` (15 minutes by default), when its lifetime or its turns
are spent, when the agent says it is done, when it is closed, or when the run is
cancelled. Ending a session is not a failure: the run is `Succeeded` after a good
last turn, and `status_reason` says why the session ended (`SessionIdle`,
`SessionClosed`, `SessionDone`, `SessionLifetime`, `SessionTurns` or
`SessionLost`).

Only a run started over this API, the UI or MCP keeps a session. A run an agent,
a schedule, an Alertmanager receiver or a chat bot starts is one-shot whatever
its role says. A run's own token cannot send messages or close a session: a
person steers it. At most `HALIPHRON_SESSION_MAX_OPEN` sessions (10 by default)
are open at once; one more is `429 session_limit`, and the same request with
`"session": false` is admitted.

### `POST /api/v1/runs/{id}/messages`

Scope: `runs:write`. Body `{"text": "..."}`, at most 64 KiB. Returns `202` and a
[message](#the-message-object) in state `queued`. The run's controller fetches it
within a heartbeat (10 seconds by default) and the agent answers every message
waiting when its turn starts, together.

| Status | Code | When |
|---|---|---|
| `409` | `session_not_open` | the run has no session, has ended, or its session is closing |
| `409` | `too_many_pending` | ten messages are already waiting for an answer |
| `403` | `forbidden` | a run's own token |

### `GET /api/v1/runs/{id}/messages`

Scope: `runs:read`. The conversation after the prompt, oldest first: the
person's messages and the agent's answer to each turn, turn 1's included.

| Query | Meaning |
|---|---|
| `after` | a `message_id`; only later messages are returned |
| `wait_seconds` | at most 25: wait this long for a message after `after`, or for the run to end, before answering with none |

Returns `{run_id, status, session, progress, messages}`, `progress` as in the
run and absent before the first report, `session` as in the
[run object](#the-run-object). A client reading the agent's answer to what it
sent passes the `message_id` it got back as `after` with a wait, and repeats.

### `POST /api/v1/runs/{id}/session/close`

Scope: `runs:write`. No body. Returns `202` and the
[run object](#the-run-object), its session `closing`. The session takes no more
turns; a turn under way finishes first. A second close changes nothing. `409
session_not_open` for a run without an open session.

### The message object

| Field | Type | Notes |
|---|---|---|
| `message_id` | ULID | the order of the conversation, and the cursor for `after` |
| `author` | string | `person` or `agent` |
| `seq` | integer | a person's message: its position from 1 |
| `turn` | integer | the agent's: the turn it answers; a person's: the turn that answered it |
| `text` | string | |
| `state` | string | a person's message: `queued`, `delivered` (the controller has it), `answered`, or `undelivered` (the run ended first) |
| `reply_state` | string | the agent's: `needsInput`, or `done`, which ends the session |
| `questions` | array | the agent's questions to the person, each `{id, text, options}`; answer them in the next message |
| `exit_code` | integer | the agent's: that turn's exit code |
| `created_by`, `created_at`, `delivered_at`, `answered_at` | | |

### `DELETE /api/v1/runs/{id}`

Scope: `admin`. Deletes a run that has ended. Returns `204`. No request body.

What is deleted: the run, its attempt ledger, its per-run token, and every
object under `runs/{id}/` in artifact storage (logs, result, artifacts). Runs
it started are kept, with `parent_run_id` cleared. The audit log keeps a
`run.deleted` record holding the run's final status, who created it and what
it cost.

A run that has not ended is refused with `409 run_live`. Cancel it first.

The scope is `admin` and not `runs:write` because every agent pod holds a
per-run token carrying `runs:write`.

A controller that reports on the run after it has been deleted gets the
`RunNotFound` code and the `abandon` action, and drops its copy.

Runs can also be deleted automatically, some time after they finish: failed
runs after three days unless changed with
[`PUT /api/v1/run-retention`](#put-apiv1run-retention), and every run after
`HALIPHRON_RUN_RETENTION` in [configuration](configuration.md#background-work-and-logging)
when it is set.

---

## The run object

| Field | Type | Notes |
|---|---|---|
| `run_id` | ULID | |
| `status` | string | see [statuses](statuses-and-exit-codes.md#backend-statuses) |
| `agent` | string | |
| `model` | string | |
| `role` | string | omitted when none |
| `model_credential` | string | the name of the model key the run was accepted with; omitted when none. Never the key itself |
| `repo`, `base_branch` | string | omitted when none |
| `cluster_id` | ULID | omitted until leased |
| `epoch` | integer | ownership generation |
| `attempt` | integer | retry within the epoch |
| `observed_phase` | string | the CR phase last reported |
| `failure_class` | string | see [failure classes](statuses-and-exit-codes.md#failure-classes) |
| `status_reason`, `status_message` | string | |
| `exit_code` | integer | omitted until the pod reports one |
| `result_summary` | string | |
| `repos` | array | only for a run with more than one repository: the working one first, then the others, each `{url, path, base_branch}`. `path` is `/workspace` or `/repos/<name>` |
| `cost_usd` | string | decimal |
| `input_tokens`, `output_tokens`, `num_turns` | integer | |
| `progress` | object | the latest line the agent reported with [`report_progress`](mcp-tools.md#report_progress): `message` and `reported_at`; absent before the first |
| `session` | object | a run with a [session](#sessions) only: `state` (`starting`, `working`, `awaiting` the person, `closing` or `ended`), `turn`, `unanswered_messages`, `idle_timeout_seconds`, `max_lifetime_seconds`, `max_turns`, `end_reason`, `close_requested_at` |
| `parent_run_id` | ULID | omitted when the run has no parent |
| `continued_by` | array | the work the run deferred, waiting or started: `[{"deferred_id", "state", "run_id"}]`, `run_id` empty while it waits; omitted when there is none |
| `tree_cancelled_at` | timestamp | when the run was reached by [`cancel-tree`](#post-apiv1runsidcancel-tree), ended or not; omitted otherwise |
| `depth` | integer | 0 for a run with no parent |
| `schedule_id` | ULID | the schedule that fired the run or was run now; omitted otherwise, and cleared when the schedule is deleted |
| `alert_receiver_id` | ULID | the alert receiver whose Alertmanager notification started the run; omitted otherwise, and cleared when the receiver is deleted |
| `tracker_trigger_id` | ULID | the tracker trigger the run came from, itself or through the run that started it; omitted otherwise, and cleared when the trigger is deleted |
| `issue_key`, `issue_url` | string | the issue the run works on, and its page in the tracker; kept when the trigger is deleted |
| `created_by` | string | the token's `subject`, or `token:<name>` for a token without one; `run:<id>` for a run an agent started or deferred; `<platform>:<username>` (`mattermost:`, `slack:`, `telegram:`) for a chat message; `schedule:<id>` for a scheduled fire; `alert-receiver:<id>` for an Alertmanager notification |
| `created_via` | string | `api`, `mcp`, `agent`, `mattermost`, `slack`, `telegram`, `schedule`, `alertmanager` or `jira` |
| `created_at`, `started_at`, `finished_at` | timestamp | the last two omitted until they exist |

`status` is the reported status, not the stored one. A terminal run whose
report has not been collected reads `CompletedWithoutResult`. See
[statuses](statuses-and-exit-codes.md#completedwithoutresult).

## The attempt object

| Field | Type | Notes |
|---|---|---|
| `attempt` | integer | |
| `epoch` | integer | |
| `cluster_id` | ULID | |
| `phase`, `reason`, `message` | string | |
| `exit_code` | integer | |
| `failure_class` | string | |
| `job_name`, `pod_name`, `node_name` | string | |
| `cost_usd` | string | decimal |
| `input_tokens`, `output_tokens` | integer | |
| `declared_duration_ms` | integer | what the pod reported |
| `observed_duration_ms` | integer | the window the lease covered |
| `started_at`, `finished_at`, `completion_received_at` | timestamp | |

---

## Schedules

A schedule is a run template admitted on a cron expression, by the backend.
Every replica fires due schedules every `HALIPHRON_SCHEDULE_INTERVAL` (10 s),
and each slot admits at most one run however many replicas there are. The
endpoints that create, change, delete or run a schedule refuse a `run-mcp`
token with `403 forbidden`: a schedule outlives the run that would have created
it. Reading schedules is open to it, within its run's [role limit](#role-limits).

### `POST /api/v1/schedules`

Scope: `runs:write`. Returns `201` and a [schedule object](#the-schedule-object).

| Field | Type | Required | Default | Notes |
|---|---|---|---|---|
| `name` | string | yes | — | `^[a-z0-9]([-a-z0-9_.]*[a-z0-9])?$`, at most 253 characters, unique; `409 name_taken` otherwise |
| `description` | string | no | empty | at most 1024 bytes |
| `cron` | string | yes | — | five fields (`minute hour day-of-month month day-of-week`), or `@hourly`, `@daily`, `@weekly`, `@monthly`, `@yearly`. `@every`, a `CRON_TZ=` or `TZ=` prefix, and an expression that never fires are refused |
| `timezone` | string | no | `UTC` | an IANA name such as `Europe/Berlin` (not `Local`); the cron is read in it, across daylight saving |
| `enabled` | boolean | no | `true` | |
| `concurrency_policy` | string | no | `Forbid` | `Allow`, `Forbid` (skip a fire while an earlier run is live) or `Replace` (cancel the earlier live runs). Work an earlier run deferred, waiting or started, counts as that run |
| `starting_deadline_seconds` | integer | no | none | positive; a fire later than this after its slot — after an outage — is dropped as `missed` |
| `run` | object | yes | — | the template: the fields of [`POST /api/v1/runs`](#post-apiv1runs) except `async` and `wait_seconds` |

The template is checked by the same rules as `POST /api/v1/runs` when the
schedule is saved. A refusal names the field with a `run.` prefix, for example
`run.role` for a role that does not exist. A template whose role the caller's
[role limit](#role-limits) does not reach is `403 forbidden`, `field: "role"`.
The schedule records the limit of whoever saved it, and its fires are admitted
under that limit.

Missed slots are not replayed: after an outage a schedule fires once, and then
on its next slot.

### `GET /api/v1/schedules`

Scope: `runs:read`. Every schedule, by name; not paged.

```json
{"schedules": [ /* schedule objects */ ]}
```

### `GET /api/v1/schedules/{id}`

Scope: `runs:read`. Returns a [schedule object](#the-schedule-object).

### `PATCH /api/v1/schedules/{id}`

Scope: `runs:write`. The fields of the create body, all optional. An absent
field is unchanged; `run`, when present, replaces the whole template; a
`starting_deadline_seconds` of `0` clears the deadline. Returns `200` and the
schedule.

`next_run_at` is recomputed from now when `cron`, `timezone` or `enabled`
changes, and kept otherwise. An edit made while a fire is in flight wins: the
fire is discarded.

### `DELETE /api/v1/schedules/{id}`

Scope: `runs:write`. Returns `204`. The runs it started are kept, with
`schedule_id` cleared.

### `POST /api/v1/schedules/{id}/run`

Scope: `runs:write`. No body. Run now: admits the template at once and returns
`202` and a [run object](#the-run-object), with `schedule_id` set and
`created_by` and `created_via` naming the caller. It ignores
`concurrency_policy`, works on a disabled schedule, and leaves `next_run_at`
alone. Accepts an `Idempotency-Key`; one key used on two schedules is a
`422 idempotency_conflict`.

### The schedule object

| Field | Type | Notes |
|---|---|---|
| `id` | ULID | |
| `name`, `description` | string | |
| `cron`, `timezone` | string | |
| `enabled` | boolean | |
| `concurrency_policy` | string | |
| `starting_deadline_seconds` | integer | omitted when none |
| `run` | object | the template |
| `next_run_at` | timestamp | omitted exactly when the schedule is disabled |
| `last_fired_at` | timestamp | the last fire, whether or not it admitted a run |
| `last_outcome` | string | `submitted`, `skipped` (the policy), `missed` (the deadline) or `refused` (admission) |
| `last_error` | string | why the last fire admitted no run |
| `last_run_id` | ULID | the run the last submitted fire admitted |
| `created_by`, `created_at`, `updated_by`, `updated_at` | string, timestamp | |

---

## Alert receivers

An alert receiver is a Prometheus Alertmanager `webhook_config` target. Each
notification Alertmanager delivers to it starts one run from the receiver's
template, carrying the notification's firing alerts. An alert, identified by
Alertmanager's `fingerprint`, that started a run is suppressed for
`throttle_seconds` from that moment: a later notification leaves it out, and a
notification whose alerts are all suppressed starts nothing. This holds across
replicas and Alertmanager's HA peers. See
[Route Alertmanager alerts to agents](../how-to/route-alertmanager-alerts.md).

Managing a receiver needs `admin`, because creating or rotating one mints a
credential that starts runs. Reading needs `runs:read`, and a read never shows
the credential. A `run-mcp` token is refused with `403 forbidden` on every
endpoint that changes a receiver or its suppressions.

### `POST /api/v1/alert-receivers`

Scope: `admin`. Returns `201` and an [alert receiver object](#the-alert-receiver-object)
with one more field, `token`: the receiver's credential, `hla_…`. It is
returned this once, with `Cache-Control: no-store`; only its digest is stored.

| Field | Type | Required | Default | Notes |
|---|---|---|---|---|
| `name` | string | yes | — | `^[a-z0-9]([-a-z0-9_.]*[a-z0-9])?$`, at most 253 characters, unique; `409 name_taken` otherwise |
| `description` | string | no | empty | at most 1024 bytes |
| `enabled` | boolean | no | `true` | a disabled receiver answers deliveries `404` |
| `throttle_seconds` | integer | no | `3600` | 0 to 604800 (a week). `0` suppresses nothing |
| `run` | object | yes | — | the template: the fields of [`POST /api/v1/runs`](#post-apiv1runs) except `async` and `wait_seconds`. `role` is required. `prompt` is required, at most 64 KiB, and is the instruction the alerts are appended to |
| `chat_reply` | object | no | none | `{"platform": "mattermost" \| "slack", "channel_id": "…"}`: the team-chat channel the runs answer in, in the thread of the post that announced the alerts. See below |

The template is checked by the same rules as `POST /api/v1/runs` when the
receiver is saved; a refusal names the field with a `run.` prefix.

`chat_reply` is checked when it is set or changed: the platform is
`mattermost` or `slack` (Telegram is not offered), the channel ID is 1 to 64
characters with no whitespace or slash, the platform's integration must be
enabled and its bot running, and the channel must exist with the bot as a
member. A refusal is `422` naming `chat_reply.platform` or
`chat_reply.channel_id`. The channel's name is read from the platform and
returned as `chat_reply.channel_name`.

**The chat notification must print the fingerprints.** The answer is matched
to the channel post by Alertmanager's alert fingerprints, so the
`slack_configs` that posts to the channel must include them, for example
`footer: 'fp:{{ range .Alerts.Firing }} {{ .Fingerprint }}{{ end }}'`. A post
by automation (an incoming webhook, a bot) that holds one of the run's
fingerprints as a whole token, made from 5 minutes before the run's admission,
is the alert's post; the nearest to admission wins. It is looked for every 15
seconds for 10 minutes. When it is found, the bot reacts with :eyes: and the
answer is posted in its thread when the run ends. When it is not, the answer is
posted as a new post in the channel, headed by the alert names. A notification
admitted while the platform's integration is switched off owes no reply. The
agent itself gets no chat access either way.

### `GET /api/v1/alert-receivers`

Scope: `runs:read`. Every receiver, by name; not paged.

```json
{"alert_receivers": [ /* alert receiver objects */ ]}
```

### `GET /api/v1/alert-receivers/{id}`

Scope: `runs:read`. Returns an [alert receiver object](#the-alert-receiver-object).

### `PATCH /api/v1/alert-receivers/{id}`

Scope: `admin`. The fields of the create body, all optional; `run`, when
present, replaces the whole template. `chat_reply` absent leaves the channel
as it is, `null` clears it, and an object sets it (anything else is `400`,
`field: "chat_reply"`); an unchanged channel is not checked against the
platform again. A new `throttle_seconds` applies to the
alerts claimed after it; live suppressions keep the window they were claimed
with. Returns `200` and the receiver.

### `DELETE /api/v1/alert-receivers/{id}`

Scope: `admin`. Returns `204`. The credential stops working, the suppressions
and the delivery log are deleted, and the runs it started are kept with
`alert_receiver_id` cleared.

### `POST /api/v1/alert-receivers/{id}/rotate-token`

Scope: `admin`. No body. Replaces the credential and returns `200` and the
receiver with the new `token`, once. The old credential stops working at once.

### `GET /api/v1/alert-receivers/{id}/deliveries`

Scope: `runs:read`. The notifications received in the last 14 days, newest
first. `limit` (default 50, at most 200; a larger value is read as 50) and
`before` (a delivery id) page it.

```json
{"deliveries": [{
  "id": "01J...", "received_at": "2026-11-13T10:00:00Z",
  "group_key": "{}:{alertname=\"HighLatency\"}", "status": "firing",
  "firing": 2, "resolved": 0, "throttled": ["3f1c9a0b7e2d4c51"],
  "outcome": "submitted", "run_id": "01J..."
}]}
```

`outcome` is `submitted` (a run started), `throttled` (every firing alert was
suppressed), `resolved` (the notification had no firing alert) or `refused`
(admission refused the template; `error` says why). `throttled` lists the
fingerprints left out because an earlier run still suppressed them.

### `GET /api/v1/alert-receivers/{id}/suppressions`

Scope: `runs:read`. The alerts the receiver suppresses now, latest expiry
first.

```json
{"suppressions": [{
  "fingerprint": "3f1c9a0b7e2d4c51", "alertname": "HighLatency",
  "suppressed_until": "2026-11-13T11:00:00Z", "run_id": "01J...",
  "first_run_at": "2026-11-12T09:00:00Z", "last_run_at": "2026-11-13T10:00:00Z",
  "runs": 2, "suppressed": 14
}]}
```

`runs` counts the runs the alert has started, and `suppressed` the deliveries
of it that were left out.

### `DELETE /api/v1/alert-receivers/{id}/suppressions`

Scope: `admin`. Lifts every live suppression, and
`DELETE /api/v1/alert-receivers/{id}/suppressions/{fingerprint}` lifts one
(`404` when there is none). Returns `200` and `{"cleared": n}`. The next
notification carrying a cleared alert starts a run.

### `POST /api/v1/alert-receivers/{id}/alerts`

**Alertmanager's endpoint.** Authenticated by the receiver's own credential as
`Authorization: Bearer hla_…`, not by an API token. The body is Alertmanager's
webhook payload, version 4, at most 1 MiB and 1000 alerts, each label and
annotation at most 64 KiB.

| Answer | When |
|---|---|
| `200 {"outcome": "submitted", "run_id": "01J…", "alerts": n, "throttled": k}` | a run started, carrying `n` alerts; `k` were suppressed |
| `200 {"outcome": "throttled" \| "resolved" \| "refused", …}` | nothing started; `refused` carries `error`, which is also on the receiver |
| `400 invalid_request` | the body is not a version 4 payload, or is over a bound |
| `401 unauthenticated` | no credential, a wrong one, or an unknown receiver: the two are one answer |
| `404 not_found` | the credential is right and the receiver is disabled |
| `503 unavailable` | the store failed, with `Retry-After: 5`; Alertmanager retries, and a retry of a notification whose first attempt committed is throttled |

A notification admission refuses is a `200`: retrying a configuration problem
changes nothing. The run's prompt is the template's prompt, then a `## Alerts`
section that says how many alerts it carries and which runs handle the
suppressed ones, then the alerts as a JSON block between `<<<ALERTS-<random>`
and `ALERTS-<random>>>>` markers, marked as data rather than instructions. The
block is bounded at 256 KiB; alerts that do not fit are left out, said to be,
and not suppressed, so the group's next notification carries them.

### The alert receiver object

| Field | Type | Notes |
|---|---|---|
| `id` | ULID | |
| `name`, `description` | string | |
| `enabled` | boolean | |
| `run` | object | the template |
| `throttle_seconds` | integer | |
| `chat_reply` | object or null | `platform`, `channel_id` and `channel_name`, the name the platform gave when it was saved |
| `chat_reply_platform_enabled` | boolean | `false` when `chat_reply` is set and its platform's integration is switched off: the runs then owe no reply |
| `webhook_path` | string | where Alertmanager delivers, relative to the API's origin |
| `last_received_at` | timestamp | the last notification, whatever it did |
| `last_outcome` | string | `submitted`, `throttled`, `resolved` or `refused` |
| `last_error` | string | why the last notification was refused |
| `last_run_id` | ULID | the last run a notification started |
| `created_by`, `created_at`, `updated_by`, `updated_at` | string, timestamp | |

---

## Tracker triggers

A tracker trigger is the target of an issue tracker's automation rule; Jira
Cloud's "Send web request" action is the one supported. Each event the rule sends
is one issue, and starts at most one run from the trigger's template, with the
issue appended to the prompt.

An issue has one piece of work at a time. While a run it started, or anything
that run started or deferred, is not done, another event of it is skipped, and so
is one within `cooldown_seconds` after. A skipped event is recorded and not
queued. This holds across replicas.

Managing a trigger needs `admin`, because creating or rotating one mints a
credential that starts runs. Reading needs `runs:read` and never shows the
credential. A `run-mcp` token is refused with `403 forbidden` on every endpoint.

### `POST /api/v1/tracker-triggers`

Scope: `admin`. Returns `201` and a [tracker trigger object](#the-tracker-trigger-object)
with one more field, `token`: the trigger's credential, `hlh_…`. It is returned
this once, with `Cache-Control: no-store`; only its digest is stored.

| Field | Type | Required | Default | Notes |
|---|---|---|---|---|
| `kind` | string | no | `jira` | the tracker; fixed at creation |
| `name` | string | yes | — | `^[a-z0-9]([-a-z0-9_.]*[a-z0-9])?$`, at most 253 characters, unique; `409 name_taken` otherwise |
| `description` | string | no | empty | at most 1024 bytes |
| `enabled` | boolean | no | `true` | a disabled trigger answers deliveries `404` |
| `site_url` | string | yes | — | the site's address, such as `https://acme.atlassian.net`; `https` and no path. Used for links to issues |
| `projects` | array of string | no | empty | project keys issues are taken from, at most 100; empty is any |
| `cooldown_seconds` | integer | no | `120` | 0 to 86400 |
| `max_runs_per_issue_per_day` | integer | no | `10` | 1 to 1000, in the last 24 hours |
| `max_runs_per_hour` | integer | no | `20` | 1 to 1000, in the last hour |
| `max_live_runs` | integer | no | `5` | 1 to 1000: issues worked on at once, queued runs included |
| `run` | object | yes | — | the template, as for an [alert receiver](#post-apiv1alert-receivers): `role` and `prompt` are required, `prompt` at most 64 KiB |

### `GET /api/v1/tracker-triggers`

Scope: `runs:read`. Every trigger, by name; not paged:
`{"tracker_triggers": [ … ]}`.

### `GET /api/v1/tracker-triggers/{id}`

Scope: `runs:read`. Returns a [tracker trigger object](#the-tracker-trigger-object).

### `PATCH /api/v1/tracker-triggers/{id}`

Scope: `admin`. The fields of the create body except `kind`, all optional; `run`,
when present, replaces the whole template. Returns `200` and the trigger.

### `DELETE /api/v1/tracker-triggers/{id}`

Scope: `admin`. Returns `204`. The credential stops working and the delivery log
is deleted. The runs are kept with `tracker_trigger_id` cleared.

### `POST /api/v1/tracker-triggers/{id}/rotate-token`

Scope: `admin`. No body. Returns `200` and the trigger with the new `token`, once.
The old credential stops working at once.

### `GET /api/v1/tracker-triggers/{id}/deliveries`

Scope: `runs:read`. The events received in the last 14 days, newest first. `limit`
(default 50, at most 200) and `before` (a delivery id) page it.

```json
{"deliveries": [{
  "id": "01J...", "received_at": "2026-12-30T09:39:50Z",
  "issue_key": "DO-1", "event_at": "2026-12-30T09:39:48.293Z",
  "outcome": "skipped", "reason": "run 01J... is still working on DO-1"
}]}
```

`outcome` is `submitted` (with `run_id`), `skipped`, `limited` or `refused`;
`reason` says why nothing was started. The repeats of one event are one entry.

### `POST /api/v1/hooks/jira/{id}`

The tracker's delivery. Authentication is the trigger's own credential,
`Authorization: Bearer hlh_…`; platform tokens are not accepted. The body is at
most 4 MiB: "Issue data (Jira format)", or `{"key": "DO-1"}`. Only the issue key
is required. The answer does not wait for the run to end.

| Status | When |
|---|---|
| 200 | `{"outcome": "submitted", "issue_key": …, "run_id": …}`, or `"skipped"` with `reason` |
| 400 | `invalid_request`: the body is not JSON or has no valid issue key |
| 401 | `unauthenticated`: a wrong credential, or no such trigger |
| 404 | `not_found`: the trigger is disabled |
| 413 | `too_large` |
| 422 | `refused`: the project is not in `projects`, or admission refused the template |
| 429 | `limited`: one of the trigger's limits |
| 503 | `unavailable`: the event could not be handled |

Jira Cloud repeats a 429 and a 503 three times within about eight seconds, and
nothing else. An event still refused then is lost.

### The tracker trigger object

The fields of the create body, and:

| Field | Type | Notes |
|---|---|---|
| `id` | ULID | |
| `webhook_path` | string | where the tracker delivers, relative to the API's origin |
| `last_received_at`, `last_outcome`, `last_error` | | the last delivery |
| `last_run_id` | ULID | the last run it started |
| `created_by`, `created_at`, `updated_by`, `updated_at` | | |

## Locks and deferred runs

Agents set locks and defer work through MCP (see
[Resource locks](mcp-tools.md#resource-locks)). These endpoints let an operator
see what agents hold and what is waiting, force-release a lock, and cancel a
waiting run. A deferred run may also wait for other runs to be done (see
[Waiting for runs](mcp-tools.md#waiting-for-runs)).

### `GET /api/v1/locks`

Scope: `runs:read`. Every live lock, in `seq` order (oldest first). `?run_id=`
lists the locks of one run.

```json
{"locks": [ /* lock objects */ ]}
```

### `DELETE /api/v1/locks/{id}`

Scope: `admin`. Force-releases any run's lock and returns `204`. The run is not
stopped: other agents just stop seeing the lock, and runs waiting on it may
start. It is `admin` and not `runs:write` because every agent pod holds
`runs:write`, and an agent must not be able to clear other runs' locks. The
release is audited as `lock.force_unset`.

### The lock object

| Field | Type | Notes |
|---|---|---|
| `lock_id` | ULID | |
| `seq` | integer | the lock's place in the order; a lower `seq` was set earlier |
| `name`, `description` | string | written by an agent; display them as untrusted text |
| `acquired_at`, `updated_at`, `expires_at` | timestamp | `updated_at` moves when the holder sets the same name again |
| `held_by_run` | ULID | |
| `holder_status` | string | the holder run's status |
| `holder_role` | string | omitted when the run has no role |
| `holder_created_at`, `holder_started_at` | timestamp | `holder_started_at` is omitted before the run starts |
| `holder_last_activity_at` | timestamp | moves with every heartbeat the holder's cluster sends |

### `GET /api/v1/deferred-runs`

Scope: `runs:read`. Newest first, up to `limit` (default 100, at most 200; a
larger value is read as 100). Not paged.
Filters: `state` (`waiting`, `submitted`, `expired`, `cancelled`),
`parent_run_id` (the runs a run deferred), `run_id` (the row a run was started
from).

```json
{"deferred_runs": [ /* deferred run objects */ ]}
```

### `GET /api/v1/deferred-runs/{id}`

Scope: `runs:read`. Returns a [deferred run object](#the-deferred-run-object).

### `POST /api/v1/deferred-runs/{id}/cancel`

Scope: `runs:write`. No body. Cancels a waiting row and returns it. A row that
is no longer waiting is `409 deferred_settled`. A `run-mcp` token can cancel
only the rows its own run created; any other is `403 forbidden`.

### The deferred run object

| Field | Type | Notes |
|---|---|---|
| `deferred_id` | ULID | |
| `parent_run_id` | ULID | the run that deferred the work; the run this becomes is its child |
| `state` | string | `waiting`, `submitted`, `expired` or `cancelled` |
| `run` | object | the request, in the shape of [`POST /api/v1/runs`](#post-apiv1runs) |
| `wait_for_locks` | array | `{"lock_id": "…", "live": true}`; it does not start while an entry is `live` |
| `wait_for_runs` | array | `{"run_id": "…", "done": true}`; with any entry it starts when every one is `done` and its parent has ended. A run is `done` when it, and whatever continues it, has ended with its result collected. Always `true` on a row that no longer waits |
| `not_before` | timestamp | omitted when not set |
| `give_up_at` | timestamp | a row still waiting at this time expires; one that waits for runs starts instead, with what is done, unless a lock it waits for is still live |
| `run_id` | ULID | the run it became, once `submitted` |
| `reason` | string | why it expired or was cancelled |
| `created_by`, `created_at`, `finished_at` | string, timestamp | |

---

## Roles

| Endpoint | Scope | Returns |
|---|---|---|
| `GET /api/v1/roles` | `runs:read` or `roles:read` | `{"roles": [ ... ]}` |
| `GET /api/v1/roles/{name}` | `runs:read` or `roles:read` | a role object |
| `PUT /api/v1/roles/{name}` | `admin` | `200` and the role object |
| `DELETE /api/v1/roles/{name}` | `admin` | `204` |

A role object is `{"name", "spec", "created_by", "updated_by", "updated_at",
"revision", "manifest"}`. `spec` is a JSON object, stored as sent; its fields are
listed in the [role spec reference](role-spec.md). `updated_by` is left out for a
role nobody has saved since the field was added. `revision` changes whenever the
spec does.

`manifest` is present for a role an `AgentRole` manifest describes:
`{"cluster_id", "cluster", "synced"}`. `synced` is `false` from a save through
the API until the controller has rewritten the manifest. See [manage roles
through pull requests](../how-to/manage-roles-through-pull-requests.md).

`PUT` replaces the whole spec. There are no merge semantics. The body is the
spec itself. The name is `^[a-z0-9]([-a-z0-9_.]*[a-z0-9])?$`, at most 253
characters. A body that is not a JSON object is refused with `422`, and so is a
spec that breaks a rule checked on save — its plugins and marketplaces,
`description` and `systemPrompt` length, `environments` names, `configFiles`
keys, `secretEnv` secrets that are not stored, a `modelCredential` without an
`agent`, that does not exist or that is not for that agent. The refusal names the spec field, in
the spec's own `camelCase`.

`DELETE` is a soft delete. Runs already admitted under the role keep naming
it.

Saving or deleting a role a manifest describes is allowed and wins: the manifest
is rewritten or deleted in the cluster. Each save writes a `role.saved` audit
record and each deletion a `role.deleted` one, with the role's name and revision
and never its spec. What a manifest writes is `role.manifest_applied`.

### `POST /api/v1/plugin-marketplaces/inspect`

Scope: `admin`. Reads a marketplace's manifest, so the role form can fill in
the marketplace's name and offer its plugins. Nothing is stored, and a role is
validated on save exactly as without it.

| Field | Type | Meaning |
|---|---|---|
| `url` | string | required: `owner/repo` or an `https://` URL, as in a role's `plugins.marketplaces` |
| `ref` | string | a branch, a tag or a full commit SHA (pins the catalogue); absent for the default branch |

A `url` or `ref` a role could not be saved with is refused with `422` naming the
field. Otherwise the answer is `200`:

| Field | Type | Meaning |
|---|---|---|
| `url`, `ref` | string | as checked and trimmed |
| `found` | boolean | whether a manifest was read and declares a usable name |
| `name` | string | the name the catalogue declares — the `@suffix` of its plugins |
| `description` | string | the catalogue's own, clipped to 300 characters |
| `manifest_path` | string | `.claude-plugin/marketplace.json` or `.agents/plugins/marketplace.json`, the first found |
| `plugins` | array | `{name, description?, version?}` per plugin; names a role could not enable are left out |
| `problem` | string | why `found` is false |

The file is read through the forge's API — GitHub (`github.com` and hosts named
`github.*`) and GitLab (hosts named `gitlab.*`) — with the git token a run on
that forge would clone with. Any other host, a missing file, a refusal or an
unreachable forge is `found: false` with a `problem`, not an error: the form
then leaves the name and plugins to be typed. The backend needs outbound HTTPS
to the forge for this; it honours `HTTPS_PROXY`, and with the chart's
`networkPolicy.enabled` the forge must be in `networkPolicy.egressTo`.

---

## Clusters

### `GET /api/v1/clusters`

Scope: `runs:read`. Returns `{"clusters": [ ... ]}`.

Each entry carries `cluster_id`, `name`, `labels`, `status`,
`agent_namespace`, `controller_version`, `runtime_kind`, `k8s_version`,
`docker_version`, `runtimes`, `capacity_slots`, `free_slots`, `active_runs`,
`quota_exhausted`, `environments`, `role_source`, `registered_at`,
`last_heartbeat_at` and `revoked_reason`. `labels`, `runtimes`, `last_heartbeat_at` and
`revoked_reason` are left out when empty.

`environments` is what the cluster last reported it can mount — see
[`environments`](role-spec.md#environments) in a role — and is always an array,
`[]` for none.

`runtime_kind` is `kubernetes` or `docker`, and is always present: a cluster
whose controller did not name a kind is `kubernetes`. For a Docker host,
`agent_namespace` is the name of the agents network and `docker_version` is the
Docker Engine version. `k8s_version` and `docker_version` are left out when the
controller did not report them.

`active_runs` is what the backend believes is on the cluster now: runs that
are `Leased`, `Dispatched`, `Starting`, `Running` or `Unknown`. `free_slots`
is what the cluster itself last reported. The two can disagree for a moment.

No key material is returned.

### `POST /api/v1/clusters/bootstrap-tokens`

Scope: `admin`. Mints the credential a controller registers with.

| Field | Type | Required | Default |
|---|---|---|---|
| `name` | string | yes | — |
| `ttl_seconds` | integer | no | 86400 (24 hours); `0` or less is the default |
| `max_uses` | integer | no | `1`; `0` or less is the default |

Returns `201` with `token_id`, `name`, `token`, `expires_at` and `max_uses`,
and `Cache-Control: no-store`.

`token` is returned once. Only its digest is stored; this API cannot show it
again.

### `GET /api/v1/clusters/bootstrap-tokens`

Scope: `admin`. Returns `{"bootstrap_tokens": [ ... ]}`, with `token_id`,
`name`, `expires_at`, `max_uses`, `uses`, `created_by`, `created_at` and
`revoked_at` per token. Never the token itself.

### `POST /api/v1/clusters/{id}/revoke`

Scope: `admin`. Body: `{"reason": "..."}` — optional. Returns `204`. The
revocation is audited as `cluster.revoked`.

The cluster's runs are left alone.

### `PATCH /api/v1/clusters/{id}`

Scope: `admin`. Body: `{"role_source": true}` or `false`, required. Names the
cluster whose `AgentRole` manifests write the installation's roles, or stops it.
Returns `200` with `cluster_id`, `name` and `role_source`, and is audited as
`cluster.role_source_changed`.

At most one cluster is the source: naming a second is `409` `role_source_taken`.
A revoked cluster is `409` `cluster_revoked`, and a Docker host `422`. Turning it
off, or revoking the cluster, leaves its roles as they are, managed through the
API.

### `DELETE /api/v1/clusters/{id}`

Scope: `admin`. Removes a cluster's row. Returns `204`.

Revoke first, then delete: a cluster that has not been revoked is refused
with `409` `cluster_live`. A cluster that any run records as where it ran,
as its current cluster or as the cluster of one of its attempts, is refused
with `409` `cluster_in_use`, and the message says how many runs. Delete those
runs first, or let run retention remove them. An unknown cluster is `404`.

The bootstrap token that admitted the cluster is kept. With the row gone, the
controller's key is unknown, and a controller that is still installed is told
to `reregister`. If its bootstrap token still has uses left and has not
expired, it comes back as a new cluster. Uninstall the controller first.

---

## Run retention

How long finished runs are kept. A run whose status is `Failed` is deleted
this long after it finished, together with everything `DELETE /api/v1/runs/{id}`
removes, and the audit log keeps a `run.deleted` record with reason
`failed_retention`. `TimedOut` and `Cancelled` runs are not affected. The
deployment's `HALIPHRON_RUN_RETENTION`, when set, still applies to every
finished run, so a failed run goes at whichever age comes first. The setting is
read again on every retention pass, every `HALIPHRON_REAP_INTERVAL` (an hour
by default).

### `GET /api/v1/run-retention`

Scope: `runs:read`.

```json
{
  "failed_retention_seconds": 259200,
  "retention_seconds": 0,
  "source": "default"
}
```

| Field | Meaning |
|---|---|
| `failed_retention_seconds` | the age of a failed run; `0` keeps failed runs forever. `259200` (3 days) until first saved |
| `retention_seconds` | `HALIPHRON_RUN_RETENTION`, for every finished run; `0` when unset. Read-only here |
| `source` | `default` (never saved) or `database` |
| `updated_by`, `updated_at` | who saved it last, and when; absent while `source` is `default` |

### `PUT /api/v1/run-retention`

Scope: `admin`. Body: `{"failed_retention_seconds": 604800}`. The field is
required. `0` keeps failed runs forever; any other value must be between
`3600` (an hour) and `315360000` (ten years), or the request is refused with
`422 invalid_request`. Returns the object `GET` returns. Every save appends a
`run_retention.saved` audit record.

---

## Token retention

How long a per-run token is kept once it has ended. Every run that reaches the
MCP endpoint gets a `run-mcp` token, and the token is revoked when the run ends.
A `run-mcp` token that is revoked or expired is deleted this long after it was
created. User and service tokens are never deleted by retention: remove them
with `POST /api/v1/tokens/{id}/remove`. A deleted per-run token gets no audit
record of its own. The setting is read again on every retention pass, every
`HALIPHRON_REAP_INTERVAL` (an hour by default).

### `GET /api/v1/token-retention`

Scope: `runs:read`.

```json
{
  "run_token_retention_seconds": 1209600,
  "source": "default"
}
```

| Field | Meaning |
|---|---|
| `run_token_retention_seconds` | the age of an ended per-run token; `0` keeps them forever. `1209600` (14 days) until first saved |
| `source` | `default` (never saved) or `database` |
| `updated_by`, `updated_at` | who saved it last, and when; absent while `source` is `default` |

### `PUT /api/v1/token-retention`

Scope: `admin`. Body: `{"run_token_retention_seconds": 604800}`. The field is
required. `0` keeps per-run tokens forever; any other value must be between
`3600` (an hour) and `315360000` (ten years), or the request is refused with
`422 invalid_request`. Returns the object `GET` returns. Every save appends a
`token_retention.saved` audit record.

---

## Run limits

### `GET /api/v1/run-limits`

Scope: `runs:read` — the forms that build a run need the limit.

```json
{
  "max_repos_per_run": 10,
  "default_max_repos_per_run": 10,
  "max_repos_per_run_ceiling": 32,
  "source": "default"
}
```

| Field | Meaning |
|---|---|
| `max_repos_per_run` | how many repositories one run may name, the working one included |
| `default_max_repos_per_run` | what applies while nothing is saved |
| `max_repos_per_run_ceiling` | the most that may be saved |
| `source` | `default` (never saved) or `database` |
| `updated_by`, `updated_at` | who saved it last, and when; absent while `source` is `default` |

### `PUT /api/v1/run-limits`

Scope: `admin`. Body: `{"max_repos_per_run": 5}`. The field is required and must
be between `1` and `32`, or the request is refused with `422 invalid_request`.
It applies to the next admission on every replica; runs already admitted are
not affected. Returns the object `GET` returns. Every save appends a
`run_limits.saved` audit record. This is the only place the limit is set — there
is no environment variable or Helm value for it.

---

## Repository policy

The installation's list of allowed repositories. Off, a run may name any
repository. On, admission refuses a run, schedule, deferred run or alert
receiver that names a repository not under an entry, with `422 invalid_request`
on the field that named it (`repo`, `repos[N].url`, `run.repo`, …) and a message
that names the repository but not the list. See
[Restrict runs to allowed repositories](../how-to/restrict-runs-to-allowed-repositories.md).

### `GET /api/v1/repository-policy`

Scope: `admin`. Unlike the run limits, reading the list needs `admin` too: it is
a map of where a token could point an agent.

```json
{
  "enabled": true,
  "allowed": ["github.com/acme", "gitlab.example.com/platform/api"],
  "max_entries": 1000,
  "source": "database",
  "updated_by": "maria",
  "updated_at": "2026-12-21T10:00:00Z"
}
```

| Field | Meaning |
|---|---|
| `enabled` | whether the list is applied |
| `allowed` | the entries, as they are compared: `host/owner` or `host/owner/repo…`, lower case, no scheme |
| `max_entries` | the most entries a list may have |
| `source` | `default` (never saved: the list is off) or `database` |
| `updated_by`, `updated_at` | who saved it last, and when; absent while `source` is `default` |

### `PUT /api/v1/repository-policy`

Scope: `admin`. Body: `{"enabled": true, "allowed": ["github.com/acme"]}`. Both
fields are required; send `"allowed": []` for no entries. Returns the object
`GET` returns, with the entries as they are stored. Every save appends a
`repository_policy.saved` audit record with the list before and after.

An entry is `host/path` or `https://host/path`: an owner, a group or a
repository, at least one path segment below the host. It covers itself and
everything under it by whole segments (`github.com/acme` covers
`github.com/acme/app` and not `github.com/acme-tools`). Case, a trailing `/`,
`.git` and port `443` do not matter. There are no wildcards. Refused with `422`
on `allowed[N]`: a bare host, a scheme other than `https`, whitespace, `\`, `%`,
`?`, `#`, `@`, an empty or dot segment. Refused on `allowed`: a list that is on
with no entries, or more than `max_entries`.

While the list is on, a run's repositories are compared by their URL, which must
then be `https://host/owner/repo` with the same characters allowed; an
`ssh://` or `git@` URL is refused even for a listed repository.

The list applies to the next admission on every replica. A queued run that it
no longer allows is failed when a cluster leases it, with `status_reason`
`RepositoryNotAllowed`; a retried run is checked the same way. A run already
started is not stopped, but its GitHub App token is renewed only for the
repositories still on the list.

---

## Analytics settings

### `GET /api/v1/analytics-settings`

Scope: `runs:read`. How long the [per-role numbers](#get-apiv1statsroles) are
kept and how much disk they may take.

```json
{"retention_seconds": 15552000, "max_bytes": 21474836480, "source": "default"}
```

- `retention_seconds` counts from the run's creation. `0` keeps the numbers
  forever. `15552000` (180 days) until first saved. Data is removed a whole
  week at a time, so it may stay up to seven days longer.
- `max_bytes` is the size limit. Past it, the oldest weeks are removed early;
  the newest week always stays. `0` is no limit. `21474836480` (20 GiB) until
  first saved.
- `source` is `default` (never saved) or `database`.
- `updated_by` and `updated_at` are present once the settings were saved.

### `PUT /api/v1/analytics-settings`

Scope: `admin`. Body: both `retention_seconds` and `max_bytes`; a missing one
is `422` naming it. The retention is `0` or from `604800` (seven days) to
`315360000` (ten years); the size is `0` or from `1073741824` (1 GiB) to
`109951162777600` (100 TiB). Anything else is `422 invalid_request`. Returns
the object `GET` returns. A save appends an `analytics_settings.saved` audit
record.

---

## Statistics

### `GET /api/v1/stats/runs`

Scope: `runs:read`. Counts runs per cluster and status.

| Query | Meaning |
|---|---|
| `since` | optional, RFC 3339. Counts only runs created at or after it. If you leave it out, every run is counted. A malformed value is a `400` with `field: "since"`. |

```json
{
  "since": "2026-09-25T00:00:00Z",
  "clusters": [
    {
      "cluster_id": "01JD7A0000CLUSTEREUWEST1",
      "cluster_name": "prod-eu-west-1",
      "counts": {"Succeeded": 12, "Failed": 3, "CompletedWithoutResult": 1, "Running": 2},
      "total": 18,
      "duration_seconds": {"p50": 412.0, "p95": 1730.5},
      "queue_wait_seconds": {"p50": 2.1, "p95": 30.0}
    },
    {
      "cluster_id": null,
      "cluster_name": "",
      "counts": {"Queued": 1},
      "total": 1,
      "duration_seconds": {"p50": null, "p95": null},
      "queue_wait_seconds": {"p50": null, "p95": null}
    }
  ]
}
```

- **Status.** `counts` is keyed by reported status, the same value a run
  object shows. A terminal run whose completion never arrived counts as
  `CompletedWithoutResult`, not as the phase it ended in. A status with no
  runs is absent from `counts`.
- **Unplaced runs.** Runs no cluster has taken yet are grouped under
  `cluster_id: null`.
- **`duration_seconds`.** Measured from the first `Running` observation to the
  end, over runs that finished.
- **`queue_wait_seconds`.** Measured from being queued, or queued again by a
  retry, to `Running`, over runs that started.
- Both are `null` when nothing in the window was measured.

### `GET /api/v1/stats/roles`

Scope: `runs:read`. Finished runs per role and agent: `runs`, `counts` by status,
`attempts`, `cost_usd`, the four token counts, `turns`, and the `p50` and `p95` of
`duration_seconds`. `since` works as above, against the run's creation. `role`
is `null` for runs started without one. Entries come most expensive first.

```json
{
  "since": null,
  "roles": [
    {
      "role": "reviewer", "agent": "claude-code",
      "runs": 42, "counts": {"Succeeded": 39, "Failed": 3}, "attempts": 44,
      "cost_usd": "18.400000",
      "input_tokens": 5100000, "output_tokens": 410000,
      "cache_read_tokens": 9800000, "cache_write_tokens": 760000,
      "turns": 1310,
      "duration_seconds": {"p50": 380.0, "p95": 1420.5}
    }
  ]
}
```

Runs already deleted by retention are still counted. A run deleted by hand is
not. A finished run appears within about a minute.

### `GET /api/v1/stats/model-credentials`

Scope: `runs:read`. How many runs used each model key, and what they cost.
`since` works as above.

```json
{
  "since": null,
  "credentials": [
    {
      "credential": "team-a",
      "runs": 7,
      "cost_usd": "3.150000",
      "input_tokens": 820000,
      "output_tokens": 95000,
      "cache_read_tokens": 1400000,
      "cache_write_tokens": 120000
    }
  ]
}
```

Runs accepted with no key are grouped under `credential: null`. A key that was
deleted still has its row while its runs exist. This count is not narrowed by a
token's [role limit](#role-limits).

## Secrets

### `GET /api/v1/secrets`

Scope: `admin`. Returns `{"secrets": [ ... ]}`, with `name`, `kind`, `ref`,
`updated_at` and `rotated_at` per secret, and `endpoint` — the model gateway
stored with a model key, see `base_url` [below](#put-apiv1model-credential) —
when there is one.

Values and ciphertexts are never returned.

### `PUT /api/v1/secrets/{name}`

Scope: `admin`. Exactly one of two fields:

| Field | Type | Meaning |
|---|---|---|
| `value` | string | a managed secret, encrypted under a data key wrapped by the installation's KEK |
| `ref` | string | a referenced secret: a pointer into an external manager, which the backend never resolves |

Both, or neither, is refused with `422`.

Returns `200` with `name` and `kind`, plus `ref` for a referenced secret.

`409` with code `no_kek` when a `value` is sent to an installation with no key
encryption key.

### Model keys

An installation can store several model keys. Each key lists the agents it
works with. Each agent has at most one **default** key. A run gets its role's
key if the role sets [`modelCredential`](role-spec.md#modelcredential), and
otherwise the default key of its agent. No response ever contains a key's value.

### `GET /api/v1/model-credentials`

Scope: `runs:read`.

```json
{
  "credentials": [
    {
      "name": "default",
      "agents": ["claude-code", "codex", "opencode"],
      "default_for": ["claude-code", "codex", "opencode"],
      "roles": [],
      "secret_name": "llm-api-key",
      "kind": "managed",
      "type": "api_key",
      "base_url": "https://openrouter.ai/api",
      "created_by": "system",
      "updated_at": "2026-12-02T10:00:00Z"
    }
  ],
  "defaults": {"claude-code": "default", "codex": "default", "opencode": "default"}
}
```

| Field | Meaning |
|---|---|
| `name` | what roles use to pick the key |
| `description` | optional free text |
| `agents` | the agents the key works with |
| `default_for` | the agents whose default key this is |
| `roles` | the roles that use this key |
| `secret_name` | the stored secret that holds the value |
| `kind`, `type`, `ref`, `base_url`, `problem` | as for `GET /api/v1/model-credential` below |
| `limits` | for a Claude subscription key that a run has used: how much of each window is used, as in [`get_usage_limits`](mcp-tools.md#get_usage_limits) without `credential`; absent otherwise |
| `defaults` | for each agent that has a default key, that key's name |

The first time this list is read on an installation that had a single key,
that key becomes the key `default`, for every agent, and the default of each.
A Claude subscription token becomes a key for `claude-code` only.

### `GET /api/v1/model-credentials/{name}/limits`

Scope: `runs:read`. How the use of a Claude subscription key changed over a
period, oldest reading first.

| Query | Meaning |
|---|---|
| `since` | RFC 3339; readings seen at or after it; 7 days before `until` when absent |
| `until` | RFC 3339; readings seen before it; now when absent |

```json
{
  "credential": "team",
  "since": "2026-12-16T16:00:00Z",
  "until": "2026-12-23T16:00:00Z",
  "readings": [
    {"window": "five_hour", "used_percent": 42, "resets_at": "2026-12-23T18:00:00Z", "observed_at": "2026-12-23T15:10:04Z"},
    {"window": "seven_day", "used_percent": 70, "resets_at": "2026-12-27T00:00:00Z", "observed_at": "2026-12-23T15:10:04Z"}
  ],
  "truncated": false
}
```

A run gives one reading of each window per turn, the last it saw, and
`observed_at` is when the agent saw it rather than when the report arrived.
Readings are kept for 90 days. One answer holds at most 10000: with more in the
period, the oldest are left out and `truncated` is `true`. A key billed per token
has no readings. 400 for a time that does not parse or a `since` that is not
before `until`, 404 for a key that does not exist.

### `PUT /api/v1/model-credentials/{name}`

Scope: `admin`. Creates a key or changes it. The name is 1 to 63 lowercase
letters, digits and dashes, starting and ending with a letter or digit. The
value is stored as the managed secret `model-credential-<name>`.

| Field | Type | Meaning |
|---|---|---|
| `agents` | array | required: one or more of `claude-code`, `codex`, `opencode`, `antigravity` |
| `description` | string | optional, up to 1024 bytes |
| `type` | string | `api_key` or `oauth_token`; required with `value` or `ref` |
| `value` | string | the key itself |
| `ref` | string | a pointer into an external manager |
| `base_url` | string | optional gateway root, with the same rules as below |

- To create a key, send `value` or `ref`, not both.
- To change only `agents` and `description` of an existing key, leave out
  `value`, `ref` and `base_url`. The key and its gateway stay as they are; a
  `base_url` without a key is refused with `422`.
- A `value` whose shape contradicts `type` is refused with `422`, and
  `base_url` follows the rules of [`PUT /api/v1/model-credential`](#put-apiv1model-credential).
- An `oauth_token` may list `claude-code` only, and takes no `base_url`.
- Taking an agent off a key is refused with `409 credential_in_use` while the
  key is that agent's default or a role of that agent uses it.

Returns `200` with the key, as in the list.

### `DELETE /api/v1/model-credentials/{name}`

Scope: `admin`. Deletes the key and its stored value. Returns `204`.

Refused with `409` and code `credential_in_use` while the key is any agent's
default, any role uses it, or a run that has not finished was accepted with
it. The body says what holds it:

```json
{
  "error": {"code": "credential_in_use", "message": "model credential \"team-a\" is in use: roles use it: reviewer"},
  "roles": ["reviewer"]
}
```

`roles`, `default_for` and `runs` (the count of unfinished runs) are each left
out when empty or zero.

### `PUT /api/v1/model-credential-defaults/{agent}`

Scope: `admin`. Body `{"credential": "<name>"}`. Makes the key the default for
the agent. Returns `204`. An unknown agent (`field: "agent"`), an unknown key
(`field: "credential"`) and a key that does not list the agent (`field:
"agent"`) are refused with `422`.

### `DELETE /api/v1/model-credential-defaults/{agent}`

Scope: `admin`. Leaves the agent without a default key. Returns `204`. Runs of
that agent then need a role that picks a key; without one they are accepted
and fail in the pod with `MissingSecret`.

### `GET /api/v1/model-credential`

Scope: `runs:read`. The older single-key view: the default key of the
installation's default agent (`HALIPHRON_DEFAULT_AGENT`), without its value.

| Field | Type | Meaning |
|---|---|---|
| `name` | string | the key's name; absent when that agent has no default key |
| `secret_name` | string | the stored secret that holds the value. With no key yet, the name that will be taken over: `HALIPHRON_LLM_SECRET`, `llm-api-key` by default |
| `configured` | boolean | whether a secret by that name is stored |
| `kind` | string | `managed` or `referenced`; absent when not configured |
| `type` | string | `api_key` or `oauth_token`, derived from the value; absent for a reference or a value this process cannot decrypt |
| `ref` | string | the reference, for a referenced secret |
| `base_url` | string | the root of the gateway the key belongs to, such as `https://openrouter.ai/api`; absent when the CLIs talk to their own providers |
| `updated_at` | timestamp | |
| `problem` | string | why a stored credential will not reach a pod; absent when leases will carry it |

Runs:read rather than admin, because whoever submits runs is owed the reason
they will all fail.

### `PUT /api/v1/model-credential`

Scope: `admin`. Replaces the default key of the installation's default agent.
If that agent has no default key, it creates the key `default` under
`secret_name` and makes it the default of every agent it works with that has
no default yet. Kept so older scripts still work; prefer the calls above.

| Field | Type | Meaning |
|---|---|---|
| `type` | string | required: `api_key` or `oauth_token` |
| `value` | string | the credential, trimmed before it is stored |
| `ref` | string | a pointer into an external manager |
| `base_url` | string | optional: the root of a model gateway, such as `https://openrouter.ai/api` |

Exactly one of `value` and `ref`. A `value` whose shape contradicts `type` is
refused with `422`: an `oauth_token` starts with `sk-ant-oat`, and an
`api_key` does not. Returns `200` with the same body as the `GET`.

`base_url` is stored with the key and replaced with it: a `PUT` without one
clears the stored endpoint, and so does a `PUT /api/v1/secrets/{name}` of the
same secret. It must be an `http` or `https` URL with no credentials, query or
fragment, and it is the gateway's root — a value ending in `/v1` is refused
with `422`, because claude-code appends `/v1/messages` itself, antigravity
`/v1beta/models/…`, and codex and opencode are given the root plus `/v1`. A trailing slash is dropped. An `oauth_token` with a
`base_url` is refused with `422`: a subscription token authenticates to
Anthropic only.

### `GET /api/v1/git-credential`

Scope: `runs:read`. Every name a lease tries for a run's git token, without
any value.

| Field | Type | Meaning |
|---|---|---|
| `secret_name` | string | the fallback name: `HALIPHRON_GIT_SECRET`, `git-token` by default |
| `configured` | boolean | whether any of the names below is stored, usable or not |
| `tokens` | array | the fallback first, then `github` and `gitlab` |
| `problem` | string | set when the deployment names no git secret |

Each entry of `tokens`:

| Field | Type | Meaning |
|---|---|---|
| `provider` | string | `github` or `gitlab`; absent for the fallback, which a forge uses when it has no token of its own |
| `secret_name` | string | `<secret_name>-<provider>`, or `secret_name` for the fallback |
| `configured` | boolean | whether a secret by that name is stored |
| `kind` | string | `managed` or `referenced`; absent when not configured |
| `updated_at` | timestamp | |
| `problem` | string | why a stored token will not reach a pod; absent when leases will carry it |

A lease uses the forge's own token when one is stored and the fallback
otherwise. A stored token with a `problem` fails the lease; the fallback is
not tried.

### `PUT /api/v1/git-credential`

Scope: `admin`. Stores one token.

| Field | Type | Meaning |
|---|---|---|
| `provider` | string | `github` or `gitlab`; absent to store the fallback |
| `value` | string | required: the token, trimmed before it is stored |

A reference is refused with `422`, because a lease fails on one. A value with
whitespace in it, or with a documented prefix naming the other forge
(`ghp_`, `github_pat_`, … for GitHub; `glpat-` for GitLab), is refused with
`422` too. Returns `200` with the same body as the `GET`.

### `GET /api/v1/git-credential/github-app`

Scope: `admin`. The GitHub App runs on its host get their tokens from, without
its key, and what GitHub says about it. See [mint a token per run with a GitHub
App](../how-to/provide-run-credentials.md#mint-a-token-per-run-with-a-github-app).

| Field | Type | Meaning |
|---|---|---|
| `configured` | boolean | the only field when no App is configured |
| `source` | string | `environment` when `HALIPHRON_GITHUB_APP_ID` sets it, `stored` when it was saved here |
| `app_id` | string | |
| `host` | string | `github.com` or a GitHub Enterprise Server host |
| `allow_workflows` | boolean | whether tokens carry `workflows: write` |
| `name` | string | the App's name, from GitHub |
| `owners` | array of string | the accounts the App is installed on |
| `problem` | string | why the App will not mint: GitHub refused it, it is installed nowhere, or there is no key encryption key |

### `PUT /api/v1/git-credential/github-app`

Scope: `admin`. Stores the App.

| Field | Type | Meaning |
|---|---|---|
| `app_id` | string | required: the App ID or its client ID |
| `private_key` | string | the PEM the App generated; omit to keep the stored one |
| `host` | string | a GitHub Enterprise Server host; absent for github.com |
| `allow_workflows` | boolean | default false |

The backend asks GitHub for the App with the key before storing it; an id and
key GitHub refuses is `422`. A configuration set by the environment is `422`
too. Returns `200` with the same body as the `GET`.

### `DELETE /api/v1/git-credential/github-app`

Scope: `admin`. Removes the stored App; runs on its host go back to the stored
token. Tokens already minted are still revoked when their runs end. `204`.

---

## Integrations

The chat bot's configuration, as the UI's Integrations page edits it. The rules
are in [`backend/app/chatintegration.go`](../../backend/app/chatintegration.go);
the guide is [connect a Mattermost bot](../how-to/connect-a-mattermost-bot.md).

### `GET /api/v1/integrations/mattermost`

Scope: `admin`. The configuration in force, without its tokens.

| Field | Type | Meaning |
|---|---|---|
| `platform` | string | `mattermost` |
| `source` | string | `environment` when `HALIPHRON_MATTERMOST_URL` configures the bot, `database` when a configuration was saved here, `none` when neither; with `none` the other fields are the defaults a save would start from |
| `enabled` | boolean | |
| `transport` | string | `websocket`, `webhook` or `both` |
| `url` | string | the server, as a browser opens it |
| `role` | string | the role every run from the bot is admitted under |
| `repo` | string | the repository runs are pointed at; empty runs without one |
| `base_branch` | string | |
| `max_post_runes` | integer | the server's post length limit |
| `max_thread_bytes` | integer | how much of a thread is quoted into a prompt; `0` is the default, 65536 |
| `thread_window_minutes` | integer | how long a thread keeps listening without a mention while one person talks to the bot; `0` is never |
| `allowed_chats` | string array | the chats the bot answers in; empty is any channel. Never null |
| `bot_token_configured` | boolean | whether the bot's token is stored |
| `webhook_token_configured` | boolean | whether at least one webhook token is stored |
| `app_token_configured` | boolean | always `false` here; see Slack below |
| `webhook_path` | string | `/api/v1/integrations/mattermost/webhook`, the callback path to give Mattermost |
| `bot_token_secret` | string | the managed secret holding the bot's token: `mattermost-bot-token` |
| `webhook_token_secret` | string | the managed secret holding the webhook tokens: `mattermost-webhook-token` |
| `app_token_secret` | string | always empty here; see Slack below |
| `updated_by` | string | absent when nothing was saved |
| `updated_at` | timestamp | absent when nothing was saved |

The tokens are never returned.

### `PUT /api/v1/integrations/mattermost`

Scope: `admin`. Saves the configuration, and every API replica restarts the bot
within 15 seconds.

The body takes every field of the `GET` from `enabled` to `allowed_chats`, plus
two write-only ones:

| Field | Type | Meaning |
|---|---|---|
| `bot_token` | string | the bot account's access token; absent or empty keeps the stored one |
| `webhook_tokens` | string | the outgoing webhooks' tokens, one per line (commas also separate); absent keeps the stored ones, a non-empty value replaces them all |

Defaults: `transport` `websocket`, `role` `classificator`, `max_post_runes`
`16383`, `thread_window_minutes` `240` (absent is the default; `0` is a value).
`allowed_chats` absent keeps the stored list; a list sent is trimmed and
deduplicated, and holds at most 256 entries of 1 to 64 characters each.
`url` must be an `http` or `https` address, `base_branch` needs `repo`,
`max_post_runes` is between 1000 and 65535, `max_thread_bytes` is not negative,
and `thread_window_minutes` is between 0 and 10080. The `reply_policy` and
`run_url` fields earlier versions took are gone; a body that still carries them
is accepted and they are ignored. A switched-off configuration is
held to those shape rules only, so it may be saved half finished. An enabled one
also needs `url`, `role` and a bot token, stored or sent, and a `webhook` or
`both` transport needs at least one webhook token. A refusal is `422` naming the
field.

The tokens are stored as the managed secrets named in the `GET`, before the
configuration itself. `409 no_kek` when the installation has no key encryption
key; `409 managed_by_environment` when `HALIPHRON_MATTERMOST_URL` is set. Each
save is audited as `chat_integration.saved`, without the tokens. Returns `200`
with the same body as the `GET`.

### `GET` and `PUT /api/v1/integrations/slack`

Scope: `admin`. The Slack bot's configuration, with the shape and the rules of
the Mattermost endpoints above, and these differences:

- `platform` is `slack`, and `source` is `environment` when
  `HALIPHRON_SLACK_ENABLED` is set.
- `transport` is always `websocket`: Socket Mode, which the backend opens.
  `webhook_path`, `webhook_token_secret` and `webhook_token_configured` are
  empty, and a `PUT` with `webhook_tokens` is refused.
- `url` is optional; empty is `https://slack.com/api`.
- The `GET` fills in `app_token_configured` and `app_token_secret`
  (`slack-app-token`); `bot_token_secret` is `slack-bot-token`. The `PUT` takes
  a write-only `app_token`, the app-level token (`xapp-`), which an enabled
  configuration needs beside the bot token (`xoxb-`).
- `max_post_runes` defaults to `4000`.

Each save is audited as `chat_integration.saved`, without the tokens.

### `GET` and `PUT /api/v1/integrations/telegram`

Scope: `admin`. The Telegram bot's configuration, with the shape and the rules
of the Mattermost endpoints above, and these differences:

- `platform` is `telegram`, and `source` is `environment` when
  `HALIPHRON_TELEGRAM_ENABLED` is set.
- `transport` is always `polling`: long polling of the Bot API, which the
  backend does, from one API replica at a time. `webhook_path`,
  `webhook_token_secret`, `webhook_token_configured`, `app_token_secret` and
  `app_token_configured` are empty, and a `PUT` with `webhook_tokens` or
  `app_token` is refused.
- `url` is the Bot API's base address and optional; empty is
  `https://api.telegram.org`.
- `bot_token_secret` is `telegram-bot-token`; `bot_token` is the token from
  @BotFather (`123456:ABC-…`).
- `allowed_chats` holds Telegram chat ids, integers written as strings
  (`"-1001234567890"`; a private chat's id is the user's id). An enabled
  configuration needs at least one: anyone can message a bot. A message from a
  chat not listed is ignored, and that chat's id is logged at info level.
- `max_post_runes` defaults to `4000`, and is at most `4096`, Telegram's own
  limit.

Each save is audited as `chat_integration.saved`, without the tokens. See
[connect a Telegram bot](../how-to/connect-a-telegram-bot.md).

### `POST /api/v1/integrations/mattermost/webhook`

**No bearer token.** This is Mattermost's outgoing webhook calling in, on the
public listener. Its body is Mattermost's outgoing-webhook payload, as a form or
as JSON, at most 64 KiB.

| Status | Meaning |
|---|---|
| `200` with `{}` | accepted; the post is read and handled after the answer |
| `400` | an unreadable payload, or one that names no post |
| `401` with `{}` | the `token` matches none of the configured webhook tokens |
| `404` | the bot is off, or its transport does not include `webhook` |

The token is compared in constant time against every configured one. The
answer is an empty object so that Mattermost posts nothing itself; the reply is
the run's. After answering, the backend reads the post back with
`GET /api/v4/posts/{id}` and the bot's token, and acts on what the server
reports — author, channel, thread, text and whether a bot wrote it — never on
the payload. A post the bot cannot read starts nothing. The same post arriving
over the WebSocket and here starts one run.

---

## Tokens

### `POST /api/v1/tokens`

Scope: `admin`.

| Field | Type | Required | Notes |
|---|---|---|---|
| `name` | string | yes | |
| `scopes` | array of string | yes | `runs:read`, `runs:write`, `roles:read`, `admin`; an unknown scope or an empty array is refused |
| `subject` | string | no | |
| `ttl_seconds` | integer | no | omitted or zero means no expiry |
| `allowed_roles` | array of string, or null | no | the [role limit](#role-limits); omitted or `null` means every role |

Issues a `service` token. Returns `201` with `token_id`, `name`, `token`,
`scopes`, `allowed_roles` and `expires_at`, and `Cache-Control: no-store`.

`token` is returned once. A missing `name` or an empty `scopes` is `422`
naming the field.

`allowed_roles` is refused with `422 invalid_request` and `field`
`allowed_roles` when it is empty, when it names a role that does not exist, or
when `scopes` include `admin`. Duplicates are dropped and the list is returned
in name order. A role deleted later stays in the limit.

### `GET /api/v1/tokens`

Scope: `admin`. Returns `{"tokens": [ ... ]}`, with `token_id`, `name`,
`kind`, `scopes`, `subject`, `run_id`, `allowed_roles`, `expires_at`,
`created_at` and `revoked_at` per token, newest first. `allowed_roles` is
`null` for a token without a role limit, and for every `run-mcp` token, whose
limit is its run's.

| Query | Notes |
|---|---|
| `kind` | `user`, `service` or `run-mcp`; repeat it to keep several kinds. An unknown kind is refused with `422 invalid_request` |
| `run_id` | keeps the per-run tokens of one run |

Without either, every token is listed. A per-run token is deleted with its run.

### `PATCH /api/v1/tokens/{id}`

Scope: `admin`. Replaces the token's role limit. The secret and the scopes do
not change.

| Field | Type | Required | Notes |
|---|---|---|---|
| `allowed_roles` | array of string, or null | yes | the new limit; `null` lifts it. A body without the field is refused, so that it is never read as "lift the limit" |

Returns `200` with the token as `GET /tokens` shows it. The same refusals as
`POST /tokens` apply. A `run-mcp` token, or an unknown one, is `404`.

The new limit applies from the token's next request. Runs the token already
started keep the limit they were admitted under. Every change writes a
`token.roles_changed` audit record with the old and the new limit.

### `GET /api/v1/token`

Any scope. Returns the caller's own token as `GET /tokens` shows it, without
its secret. For a `run-mcp` token, `allowed_roles` is its run's limit. The UI
reads it to know which choices apply.

### `DELETE /api/v1/tokens/{id}`

Scope: `admin`. Revokes the token. Returns `204`.

The row stays, with `revoked_at` set.

### `POST /api/v1/tokens/{id}/remove`

Scope: `admin`. Deletes the row of a token that has been revoked or has expired.
Returns `204`. No request body.

A token that still works is refused with `409 token_live`. Revoke it first.

The bootstrap token's row is refused with `409 bootstrap_token`, whether or
not it has been revoked. That row stops the next start from installing the
value still in the chart's Secret again.

Every removal writes a `token.removed` audit record naming the token and the
caller.

---

## Health endpoints

Served on the health port (`HALIPHRON_METRICS_ADDR`, `:9090` by default),
outside `/api/v1`, and requiring no token.

| Endpoint | Meaning |
|---|---|
| `GET /healthz` | the process is alive; does not touch the database. `200 ok` |
| `GET /readyz` | `200 ready` when the database answers a ping within 2 seconds, `503` otherwise |
| `GET /version` | the build's version, as plain text |
| `GET /metrics` | Prometheus metrics, below |

### Prometheus metrics

The run and cluster series are read from PostgreSQL at scrape time, not counted
in process. Every replica therefore reports the same values, so aggregate them
with `max without(instance, pod)`, never `sum`. A scrape result is cached for
15 seconds.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `haliphron_runs` | gauge | `cluster`, `status` | Runs in the store. `status` is the reported status. `cluster` is `""` for runs not yet placed. It is a gauge because deleting a run lowers it. |
| `haliphron_run_duration_seconds` | histogram | `cluster` | First `Running` to the end, for finished runs |
| `haliphron_run_queue_wait_seconds` | histogram | `cluster` | Queued to `Running`, for started runs |
| `haliphron_cluster_active_runs` | gauge | `cluster` | `Leased` through `Running`, plus `Unknown` |
| `haliphron_cluster_capacity_slots` | gauge | `cluster` | As last reported by the cluster |
| `haliphron_cluster_free_slots` | gauge | `cluster` | As last reported by the cluster |
| `haliphron_cluster_last_heartbeat_timestamp_seconds` | gauge | `cluster` | Unix time of the last heartbeat |
| `haliphron_cluster_status` | gauge | `cluster`, `status` | `1` for the cluster's status, `0` for the other three |
| `haliphron_note_partitions` | gauge | | Day partitions of the run notes table. Steady at about the note retention in days plus four. |
| `haliphron_note_bytes` | gauge | | Disk taken by the run notes table, counting heap, TOAST and index |
| `haliphron_notes` | gauge | | Notes stored, including expired ones until their partition is dropped |
| `haliphron_audit_log_partitions` | gauge | | Partitions of the audit log, one per month plus the migration's. With `HALIPHRON_AUDIT_RETENTION` set, steady at about the retention in months plus three |
| `haliphron_audit_log_bytes` | gauge | | Disk taken by the audit log, counting heap, TOAST and indexes of every partition |
| `haliphron_alert_receivers` | gauge | `enabled` | Alert receivers, by whether they are enabled |
| `haliphron_alert_suppressions` | gauge | | Alerts suppressed now, across every receiver |
| `haliphron_alert_deliveries_24h` | gauge | `receiver`, `outcome` | Alertmanager notifications received in the last 24 hours |
| `haliphron_chat_alert_threads_24h` | gauge | `platform`, `outcome` | Alert runs of the last 24 hours that owe a reply in a team-chat channel: `found` (the alert's post was found), `not_found` (the answer went out as a new post) or `searching` |
| `haliphron_agent_attempts_total` | counter | `role`, `agent`, `model`, `cluster`, `status` | Ended run attempts. `status` is how the attempt ended; `Lost` never reported an end |
| `haliphron_agent_tokens_total` | counter | `role`, `agent`, `model`, `cluster`, `type` | Tokens: `input`, `output`, `cache_read`, `cache_write` |
| `haliphron_agent_cost_usd_total` | counter | `role`, `agent`, `model`, `cluster` | Cost as the agent reported it. codex reports none |
| `haliphron_agent_turns_total` | counter | `role`, `agent`, `model`, `cluster` | Model turns |
| `haliphron_agent_duration_seconds` | histogram | `role`, `agent` | How long the agent worked in an attempt |
| `haliphron_analytics_bytes`, `haliphron_analytics_partitions` | gauge | | Disk taken by the per-run analytics, and weeks stored |
| `haliphron_analytics_lag_seconds` | gauge | | How long the oldest finished run not yet copied has been waiting |
| `haliphron_stats_up` | gauge | | `0` when the database could not be read. In that case the series above are absent from that scrape. |

The `haliphron_agent_*` counters are stored in the database: they survive
restarts and the deletion of runs. They count attempts, not runs, and each
attempt once: when its report arrives, or ten minutes after it ended without
one. A report later than that reaches `GET /stats/roles` and not the counters.
Attempts from before migration `0026` are not counted.

The Go runtime (`go_*`) and process (`process_*`) collectors are included.
The controller exposes its own metrics, on its own metrics port.

Some queries:

```promql
# runs finished per hour, by cluster and status
sum by (cluster, status) (delta(max without(instance, pod) (haliphron_runs{status=~"Succeeded|Failed|TimedOut|Cancelled|CompletedWithoutResult"})[1h:]))

# p95 run duration per cluster over the last day
histogram_quantile(0.95, sum by (cluster, le) (delta(max without(instance, pod) (haliphron_run_duration_seconds_bucket)[1d:])))

# cost per role over the last day
sum by (role) (increase(max without(instance, pod) (haliphron_agent_cost_usd_total)[1d:]))

# a cluster that has not heartbeated for five minutes
time() - max without(instance, pod) (haliphron_cluster_last_heartbeat_timestamp_seconds) > 300

# expired note partitions are not being dropped (default retention of 7 days)
max without(instance, pod) (haliphron_note_partitions) > 13

# an alert receiver whose notifications admission keeps refusing
max without(instance, pod) (haliphron_alert_deliveries_24h{outcome="refused"}) > 0
```
