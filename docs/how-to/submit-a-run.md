# How to submit a run and collect its result

The primary act. A run takes a prompt, optionally a repository, and produces a
result. When the task calls for a branch or a pull request, the agent makes it
itself; say in the prompt what you want.

You need a token carrying `runs:write`.

## Submit a run against a repository

```sh
curl -sX POST https://haliphron.example.com/api/v1/runs \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{
    "prompt": "The retry in internal/queue/worker.go drops the last item when the buffer is full. Fix it, add a regression test, and open a pull request against main.",
    "repo": "https://github.com/acme/widgets.git",
    "base_branch": "main"
  }'
```

You get `202` and a run object immediately. `run_id` is what everything else
hangs off.

The repository is cloned on `base_branch` and handed to the agent with the
run's git token. Haliphron creates no branch and pushes nothing: the agent
branches, commits, pushes and opens the pull request, and names them, when the
task asks for it. There is no `target_branch` or `create_pr`; a request that
sends either is refused.

Everything except `prompt` is optional. Unstated fields come from the role, or
from the installation defaults. See the [REST API
reference](../reference/rest-api.md#post-apiv1runs) for the full list.

## Choose the role and the agent

```sh
-d '{"prompt":"...","repo":"...","role":"coder","agent":"opencode","model":"openai/gpt-5.5"}'
```

`role` names a [role](define-a-role.md), which supplies the tools, MCP
servers, plugins, resources and model key. `agent` is `claude-code`, `codex`, `antigravity` or
`opencode`, and with `model` and `max_turns` it overrides the role; nothing
else in the role can be overridden from a run. A run cannot choose its model
key: it gets the role's, or the default key of its agent.

A token limited to some roles must name one of them: a run without a `role`,
or under any other role, is refused with `403`.

## Submit without a repository

Omit `repo`. The run skips the clone and produces a result rather than a
branch. It carries no git token, unless its role installs plugins from a
marketplace; then it gets a token for that marketplace's host only.

```sh
curl -sX POST https://haliphron.example.com/api/v1/runs \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"prompt":"Draft release notes from this changelog: ..."}'
```

## Submit against several repositories

Send `repos`, a list of `{url, base_branch, name, depth}`, instead of `repo`
and `base_branch`. The first is the working repository; the others are cloned
beside it under `/repos/<name>`, each on its base branch. See [how to run an agent across several
repositories](run-across-several-repositories.md).

## Bound what it may spend

```sh
-d '{
  "prompt": "...",
  "repo": "...",
  "max_cost_usd": "5.00",
  "timeout_seconds": 1800,
  "max_turns": 40
}'
```

`timeout_seconds` is between 60 and 86400. `max_cost_usd` is a decimal string,
not a number.

## Make a retry safe

If your caller retries on a network error, send an `Idempotency-Key`. The same
key with the same body returns the first run's response verbatim, with `200`
instead of `202`.

```sh
curl -sX POST https://haliphron.example.com/api/v1/runs \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -H "Idempotency-Key: deploy-4417-fix-retry" \
  -d '{"prompt":"...","repo":"..."}'
```

The same key with a *different* body is refused with `422`
`idempotency_conflict` rather than silently handing back the earlier run. Keys
are remembered for 24 hours by default.

## Wait for it inline

For a short run, when a connection held open is cheaper than polling:

```sh
-d '{"prompt":"...","async":false,"wait_seconds":600}'
```

You get `200` if it finished within the wait, and `202` with the run still in
flight if it did not. Without `wait_seconds` the wait is 5 minutes. A synchronous call holds a connection open for minutes;
most callers should poll instead.

## Poll for the outcome

```sh
curl -s https://haliphron.example.com/api/v1/runs/$RUN_ID \
  -H "Authorization: Bearer $TOKEN"
```

Watch `status`. It is terminal at `Succeeded`, `Failed`, `TimedOut` or
`Cancelled` — and `CompletedWithoutResult`, which means the run ended but its
report never arrived.

`Succeeded` means the container exited 0. It does not mean the task was
solved; read the result before you act on it. See [what "Succeeded"
means](../explanation/what-succeeded-means.md).

A pull request the agent opened is in its result, in its own words; the run
object carries no pull request field.

A run that ended may have handed the rest of its task to another one. It then has
`continued_by`; follow the `run_id` there for the result.

## Fetch the result

```sh
curl -sL https://haliphron.example.com/api/v1/runs/$RUN_ID/result \
  -H "Authorization: Bearer $TOKEN"
```

Use `-L`. In object-store mode this answers `302` with a presigned link valid
for 15 minutes; in relay mode it streams the bytes directly. Your client
should not care which.

## Reply to the agent

Under a role that keeps a session, the run does not end with its first answer:
the pod waits for your reply. See [how to continue a run as a
conversation](continue-a-run-as-a-conversation.md).

## Read the logs

The logs are chunks, not a stream. List them, then fetch what you want:

```sh
curl -s "https://haliphron.example.com/api/v1/runs/$RUN_ID/logs?limit=100" \
  -H "Authorization: Bearer $TOKEN"
```

Each chunk carries a `url`. Page with `after=` set to the previous response's
`next_after`. There is no SSE.

## Find runs again

```sh
# everything that failed under one role
curl -s "https://haliphron.example.com/api/v1/runs?role=coder&status=Failed" \
  -H "Authorization: Bearer $TOKEN"

# full-text
curl -s "https://haliphron.example.com/api/v1/runs?q=queue+worker" \
  -H "Authorization: Bearer $TOKEN"
```

`status` repeats for several. Page with `before=` set to the previous
response's `next_before`; its absence means you have reached the end.

## Stop one

```sh
curl -sX POST https://haliphron.example.com/api/v1/runs/$RUN_ID/cancel \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"reason":"superseded"}'
```

You get `202`. A run no cluster has taken yet is cancelled at once. Otherwise
delivery is asynchronous: the instruction reaches the cluster on its next
heartbeat, within 10 seconds by default. A run that finishes first
finishes — cancellation does not override a successful exit.

## Stop everything it started

Cancelling a run leaves its children working. When a run handed the task on —
a classificator does, and ends in seconds — cancel its tree instead. It works
whether or not the run itself is over:

```sh
curl -sX POST https://haliphron.example.com/api/v1/runs/$RUN_ID/cancel-tree \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"reason":"wrong task"}'
```

The answer lists the runs asked to stop and the deferred runs that will not
start. `GET …/runs/$RUN_ID/tree` shows the same list without stopping anything.
Runs a cluster holds stop after its next heartbeat, and until then they can
still push. See the
[reference](../reference/rest-api.md#post-apiv1runsidcancel-tree).

## Start it again

```sh
curl -sX POST https://haliphron.example.com/api/v1/runs/$RUN_ID/retry \
  -H "Authorization: Bearer $TOKEN"
```

Use this after an `agent` or `config` failure, which the cluster does not
retry on its own. `infra` and `git` failures are already retried in the
cluster without being asked.

A retry replays the run as it was admitted — the same prompt, spec and model
key. If the fix was to the role's model, resources, MCP servers, tool policy
or environments, or to the request itself, submit a new run instead. See
[how to diagnose a failed run](diagnose-a-failed-run.md#retry-it).
