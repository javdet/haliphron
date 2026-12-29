# How to diagnose a failed run

A run ended and you need to know why, and whether to retry it. The two
questions are answered by different fields, and the order below is the fastest
route to both.

## Start with the exit code and the failure class

```sh
curl -s https://haliphron.example.com/api/v1/runs/$RUN_ID \
  -H "Authorization: Bearer $TOKEN"
```

Four fields carry the answer:

| Field | What it tells you |
|---|---|
| `exit_code` | what the pod did |
| `failure_class` | whether the cluster retried it, and whether you should |
| `observed_phase` | how far it got |
| `status_reason`, `status_message` | the specific cause |

The failure class decides your next move:

| Class | Retried in the cluster | Your move |
|---|---|---|
| `config` | no | fix the configuration, then retry |
| `agent` | no | read the result and the logs; retrying replays the same prompt |
| `budget` | no | raise the ceiling, or accept the outcome |
| `infra` | yes, already | check whether attempts were exhausted |
| `git` | yes, already | check the forge; the clone comes before the agent, so there is no result and nothing was spent on the model |

Look up the exit code in the [exit code
reference](../reference/statuses-and-exit-codes.md#exit-codes).

## Read the attempt ledger

One run can have several attempts, and the interesting one is rarely the last.

```sh
curl -s https://haliphron.example.com/api/v1/runs/$RUN_ID/attempts \
  -H "Authorization: Bearer $TOKEN"
```

Each row carries `attempt`, `epoch`, `cluster_id`, `job_name`, `pod_name`,
`node_name`, the exit code and the cost.

Read it this way:

- **`attempt` climbing, `epoch` flat** — the cluster retried locally. An
  `infra` or `git` failure it was allowed to handle.
- **`epoch` climbing** — the control plane took ownership back and reassigned
  the work. The cluster stopped reporting, never acknowledged the lease, or
  refused it; or someone used `retry`.
- **`cluster_id` changing** — it moved between clusters. Compare the failures;
  one cluster failing where another succeeds is an infrastructure fault, not
  an agent one.
- **`declared_duration_ms` far below `observed_duration_ms`** — the pod
  finished long before the lease did. The report was delayed, not the work.

Each attempt has its own cost. A run retried three times was paid for three
times.

## Then read the logs

```sh
curl -s "https://haliphron.example.com/api/v1/runs/$RUN_ID/logs" \
  -H "Authorization: Bearer $TOKEN"
```

Fetch the chunks by their `url`, with the same bearer token when it is a path
on the API. Chunk numbering continues across attempts, so one listing covers
the whole run. A page holds 100 chunks (`limit`, at most 500); page with
`after=` set to the previous response's `next_after`.

Everything uploaded has been through the redactor. A secret missing from the
logs is not evidence that it was missing from the run.

## Work through the common causes

### Exit 30, class `config`

The run was misconfigured. The cluster does not retry it, because a retry
would get the same answer. `status_reason` names the cause and
`status_message` says what was wrong; the [exit code
reference](../reference/statuses-and-exit-codes.md#exit-codes) lists the usual
reasons.

Usually one of these, all refused before the model is called, so nothing was
spent:

- **No model key** for the run's agent, or **no git token** stored for a run
  with a repository. The pod stops before its first phase and cannot report,
  so `status` reads `CompletedWithoutResult` and the message (`MissingSecret`,
  naming `llm-api-key` or `git-token`) is only on the pod's stderr (see [Go
  into the cluster](#go-into-the-cluster-if-you-have-to)). See [how to give
  runs a git token and a model key](provide-run-credentials.md).
- **`CredentialMismatch`** — a Claude subscription token given to a run of
  another agent than claude-code, or a Codex access token to one of another
  agent than codex. Point the role at a key for its agent.
- **`OpenAI did not accept the Codex access token`** in the message of an
  `AgentFailed` — the token has expired or been revoked, or the pod cannot reach
  `auth.openai.com`. [Store a new
  one](provide-run-credentials.md#use-a-chatgpt-workspace-instead-of-an-openai-key).
- **`WrongAgentImage`** — the role's `image`, or the installation's image for the
  agent, carries another agent. Like a missing key, it stops the pod before its
  first phase, so it is only on the pod's stderr.
- **`MCPServersUnavailable`** — MCP servers that did not come up, caught by
  the `mcp-verify` phase. For antigravity, `MCPTransportUnsupported` is a server
  of the legacy `sse` type, which that CLI does not speak.
- **`EnvironmentMissing`** — one of the role's
  [environments](../reference/role-spec.md#environments) is not mounted or is
  empty in the pod. Fix the cluster's `agents.environments` entry.

A clone refusal that a retry would repeat is exit 30 too, not 20: a 401, 403 or
404 — a token that cannot open the repository is one. Fix the token's access,
then resubmit.

### Exit 20, class `git`

A clone failed for a reason a retry could change: the network, a 5xx from the
forge, an exhausted rate limit. The cluster retries it on its own. Nothing has
been paid for yet: the clone comes before the agent.

### The agent could not push or open a pull request

Haliphron pushes nothing and opens no pull request; the agent does both itself,
with the run's git token. A push or a pull request the forge refused — a
protected branch, a token without the permission — is a failure of the agent's
command, not a phase: the run ends with whatever the agent made of it, usually
`Succeeded` with the refusal described in its result, or exit 10 if the agent
gave up. Read the result, and the log for the forge's answer:

```sh
curl -sL https://haliphron.example.com/api/v1/runs/$RUN_ID/result \
  -H "Authorization: Bearer $TOKEN"
```

Then fix the token's permissions or the branch protection, and resubmit.

### Exit 11, status `TimedOut`

The entrypoint killed the agent at its own timeout. The work up to that point
is kept. Raise `timeout_seconds` on resubmission if the task genuinely needs
longer.

### Exit 12, class `agent`

`output.json` is missing or fails the declared schema. The agent ran; it did
not produce what was asked for.

### Exit code above 128

The platform stopped the process. 137 is SIGKILL — OOMKilled or eviction; 143
is SIGTERM — a drain or preemption. Both classify `infra` and are retried.

A repeated 137 means the pod needs more memory. Raise `resources.memory` on
the role. A role that requests less memory than its limit
(`resources.requests.memory`) can also be evicted when the node runs short;
raise the request or drop it. Either way, start a new run: a retry replays the
resources the run was admitted with.

### `status` is `CompletedWithoutResult`

The run reached a terminal phase and its completion report never arrived. Its
recorded cost is zero, and that zero is not the truth.

With exit code 30, the pod stopped before its first phase — most often because
no model key or git token reached it — and never had a report to send. Read its stderr
(below). Otherwise, check whether the cluster is still reporting:

```sh
curl -s https://haliphron.example.com/api/v1/clusters \
  -H "Authorization: Bearer $TOKEN"
```

### `status` is `Failed` with no exit code

No pod ran. `status_reason` says why:

- `NoEligibleCluster` — a controller refused the lease and no other cluster
  was left. `status_message` carries the refusal, for example `InvalidSpec:`
  naming a field: a malformed resource quantity, or a request above its limit.
  Fix the role and start a new run.
- `RepositoryNotAllowed` — the run names a repository off the [list of allowed
  repositories](restrict-runs-to-allowed-repositories.md). The list was narrowed
  after the run was admitted, or the run was retried since.
- `GitCredentialUnavailable` — the forge refused to mint the run's git token.
  `status_message` names the cause, usually an owner that has not installed the
  [GitHub App](provide-run-credentials.md).
- `AckTimeoutExhausted` — leases kept expiring without the cluster
  acknowledging them. Check the controller, and that the backend can build the
  lease: a model key or git token stored as a reference cannot be.

### `status` is `Unknown`

The cluster holding the run stopped reporting. This is a statement about the
channel, not about the run — the work may well be continuing. A returning
controller clears it in one heartbeat.

### The run sits in `Queued`

Nothing has leased it. A run is placed only on a cluster that is `Active`, not
`quota_exhausted`, lists the run's agent among its `runtimes`, reports every one
of the role's `environments`, and has not refused this run before. Once placed,
it waits for a free slot on that cluster. It also waits when its cluster's
controller is too old to declare a feature the run needs: `extraRepos` for a
run with [several repositories](run-across-several-repositories.md),
`environments` for a role with environments, `sessions` for a role that keeps a
[session](continue-a-run-as-a-conversation.md).

```sh
curl -s https://haliphron.example.com/api/v1/clusters \
  -H "Authorization: Bearer $TOKEN"
```

Compare `runtimes`, `environments`, `free_slots` and `quota_exhausted` against
the run's agent and role. A `status_reason` of `MaterializationRefused` or
`AckDeadlineExceeded` means a cluster already had it and gave it back;
`status_message` says why.

## Go into the cluster if you have to

Everything above works without cluster access, and should be exhausted first.
When you do need to look:

```sh
kubectl -n haliphron-agents get agentrun ar-$RUN_ID_LOWERCASED -o yaml
kubectl -n haliphron-agents describe job $JOB_NAME
kubectl -n haliphron-agents logs $POD_NAME
```

The AgentRun is named `ar-` and the run identifier, lowercased; each attempt's
Job adds `-j<attempt>`. `job_name` and `pod_name` come from the attempt ledger.

The pod's own log is where a failure before the pipeline is explained — no
model key, an unreadable secret mount — and every failed phase, panic and
crashed agent CLI is repeated there too, redacted. On a Docker host, the same
lines are in `docker logs haliphron-<run id, lowercased>-<epoch>-a<attempt>`.

Everything that had to survive a restart is in the CR's `status`; anything that
arrived from the control plane, including cancellation, is an annotation.

A finished run's objects are kept for `agent.ttlSeconds` — 24 hours by default
— and then removed.

## Retry it

```sh
curl -sX POST https://haliphron.example.com/api/v1/runs/$RUN_ID/retry \
  -H "Authorization: Bearer $TOKEN"
```

This raises the epoch and issues a fresh lease. Do not use it for `infra` or
`git` failures without first checking the ledger — those were already retried,
and if they exhausted their attempts the cause is not transient.

A retry replays what was admitted: the same prompt, the same spec, the same
model key. It picks up a fix to a stored credential's value, to the cluster, or
to the role's files, plugins, system prompt and secret variables, which are read
again at the new lease. A fix to anything else in the role — model, resources,
MCP servers, tool policy, environments — needs a new run.
