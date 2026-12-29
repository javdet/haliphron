# Statuses, phases and exit codes

The vocabulary a run is described in. Four separate sets, owned by four
different parts of the system, and they are not interchangeable.

| Set | Owner | Where it appears |
|---|---|---|
| [Backend statuses](#backend-statuses) | the control plane | `status` in the REST API |
| [CR phases](#cr-phases) | the controller | `observed_phase` in the REST API; `status.phase` on an `AgentRun` |
| [Runtime phases](#runtime-phases) | the agent pod | the run timeline, phase timings, the checkpoint |
| [Exit codes](#exit-codes) | the agent pod | `exit_code` in the REST API |

Defined in [`api/run/v1/phase.go`](../../api/run/v1/phase.go),
[`api/run/v1/runtime.go`](../../api/run/v1/runtime.go) and
[`db/migrations/0001_domains.sql`](../../db/migrations/0001_domains.sql); the
`runtime_phase` domain gained `plugins` in `0006`, `inputs` in `0020` and
`clone-extra` in `0023`.

---

## Backend statuses

The control plane's state machine. Four of these are backend-owned and cannot
be observed from a cluster; the rest are named identically to the CR phases
they are set from.

| Status | Owner | Meaning |
|---|---|---|
| `Queued` | backend | admitted, not yet leased to a cluster |
| `Leased` | backend | handed to a cluster, not yet acknowledged |
| `Dispatched` | backend | acknowledged, no phase reported yet |
| `Starting` | from the CR | the Job exists; the pod has not reached Running |
| `Running` | from the CR | the agent container is running |
| `Unknown` | backend | the holding cluster has stopped reporting |
| `Succeeded` | from the CR | the container exited 0 |
| `Failed` | from the CR | the container exited non-zero, or never ran |
| `TimedOut` | from the CR | the run exceeded its budget |
| `Cancelled` | from the CR | a cancel command was carried out |

`Unknown` is not a phase and has no rank. It is a statement about the
reporting channel, not about the run, and it is undone when the cluster
returns.

### `CompletedWithoutResult`

The REST API's `status` field can also read `CompletedWithoutResult`. It is
not a stored status: it is what the API reports when a run has reached a
terminal phase but its completion report has never arrived.

The pod writes the report to storage as `completion.json` before it calls
back, so the backend reads it from there: at once when the terminal phase
arrives, and again on every sweep. Once it is read, `status` shows the stored
status. Until then the run has a recorded cost of zero.

A pod that fails before its first phase — its configuration or its secret mount
cannot be read, or the model key is missing — exits 30 without a report, so its
run reads `CompletedWithoutResult` too.

### Reasons the backend sets

`status_reason` usually carries the pod's failure reason (`CloneFailed`,
`EnvironmentMissing`, …) or the controller's (`DeadlineExceeded`,
`PodLost`, …). The backend sets these itself:

| `status_reason` | Status | Meaning |
|---|---|---|
| `MaterializationRefused` | `Queued` | a controller refused the lease; the run went to another cluster, and `status_message` says why |
| `NoEligibleCluster` | `Failed`, class `config`, no exit code | a controller refused the lease and no other cluster was left to try; `status_message` carries the refusal, such as `InvalidSpec: …` |
| `RepositoryNotAllowed` | `Failed`, class `config`, no exit code | the run names a repository off the [list of allowed repositories](rest-api.md#repository-policy); found when a cluster leased it |
| `GitCredentialUnavailable` | `Failed`, class `config`, no exit code | the forge refused to mint the run's git token for a reason a retry would not change; `status_message` says which |
| `AckDeadlineExceeded` | `Queued` | a lease was not acknowledged in time and is offered again |
| `AckTimeoutExhausted` | `Failed`, class `infra`, no exit code | leases kept expiring unacknowledged until the ceiling |
| `LeaseDeadlineExceeded` | `Unknown` | the holding cluster stopped reporting |
| `NotReportedByCluster` | `Unknown` | the holding cluster sent a complete report that did not mention the run |
| `CancelledBeforeDispatch` | `Cancelled` | cancelled before any cluster took it |
| `OperatorRetry` | `Queued` | an operator retried the run |

A run with a [session](rest-api.md#sessions) carries what ended the session as
its reason, and is still `Succeeded` after a good last turn: `SessionIdle`,
`SessionClosed`, `SessionDone`, `SessionLifetime`, `SessionTurns` or
`SessionLost`.

### Cluster statuses

A registered cluster is one of:

| Status | Meaning |
|---|---|
| `Registering` | the record exists; registration is not complete |
| `Active` | heartbeating |
| `Unreachable` | silent for longer than the stale threshold |
| `Revoked` | ended by an operator |

---

## CR phases

What the controller observes in the cluster, and the only phases it ever
names.

| Phase | Rank | Meaning |
|---|---|---|
| `Pending` | 10 | the `AgentRun` exists; no Job yet |
| `Starting` | 20 | the Job exists; the pod has not reached Running |
| `Running` | 30 | the agent container is running |
| `Succeeded` | 40 | the container exited 0 |
| `Failed` | 40 | the container exited non-zero, or the pod never got far enough |
| `TimedOut` | 40 | exit 11, or the Job's `activeDeadlineSeconds` backstop |
| `Cancelled` | 40 | a cancel command was carried out |

Reports are ordered by `(attempt, rank)` and never by time.

A phase this build has never heard of ranks 0, and so loses every comparison.

Rank 40 is terminal: no successor within the same attempt.

**`Succeeded` means the container exited 0 and nothing more.** It does not
mean the task was solved. See [what "Succeeded"
means](../explanation/what-succeeded-means.md).

---

## Runtime phases

The eighteen phases of the agent image entrypoint, in execution order. The
order is contract: the checkpoint's resume rule is "every phase before the
first unfinished one is done", which is only meaningful against a fixed
sequence.

| # | Phase | What it does |
|---|---|---|
| 1 | `init` | establishes identity and the writable layout |
| 2 | `validate` | checks configuration before anything costs money |
| 3 | `fetch` | reads the prompt and verifies it against its digest |
| 4 | `checkpoint` | reads which phases a previous attempt completed |
| 5 | `auth` | wires the model credential and the git credential helper |
| 6 | `clone` | clones the working repository into `/workspace`, on its base branch |
| 7 | `clone-extra` | clones each extra repository into `/repos/<name>`, on its base branch; skipped for a run with one repository or none |
| 8 | `inputs` | fetches the files sent with the request from the controller into `.haliphron/inputs/`; skipped when there are none |
| 9 | `role` | resolves the role chain and intersects it with the policy ceiling |
| 10 | `plugins` | registers the role's marketplaces and installs its plugins |
| 11 | `mcp-prepare` | renders MCP configuration, referencing secrets rather than inlining them |
| 12 | `mcp-verify` | proves the MCP servers came up |
| 13 | `run` | the agent CLI, under the timeout |
| 14 | `parse` | normalises the runtime's output into `result.md` and usage |
| 15 | `output` | wraps the payload in the envelope and validates any declared schema |
| 16 | `persist` | uploads the result, output and log so far |
| 17 | `finalize` | uploads the final log and the completion report |
| 18 | `notify` | posts the report to the controller |

No phase commits, pushes or opens a pull request: the agent does that itself,
during `run`, when its task calls for it.

`persist` runs right after the result exists, so what the model produced is
durable before anything else allowed to fail. See [what "Succeeded"
means](../explanation/what-succeeded-means.md#persist-first).

`notify` is last and cannot change the exit code.

A failure before `run` abandons every later phase except the epilogue —
`parse`, `output`, `persist`, `finalize` and `notify` — which still runs, so a
failed run leaves a result object and a report. A failure from `run` onwards
abandons nothing: the later phases still run, and the first failure is the one
reported.

A failure before the pipeline starts — the pod's configuration or its secret
mount cannot be read, or the model key is missing — is exit 30 with no phase
and no report; the cause is only on the container's stderr.

### Phase outcomes

| Outcome | Meaning |
|---|---|
| `ok` | the phase ran and succeeded |
| `skipped` | the phase did not apply |
| `failed` | the phase ran and failed |

`skipped` is a first-class answer, not a synonym for failure. A run without a
repository skips two phases (`clone` and `clone-extra`), a run with one repository skips `clone-extra`, and a run without input files
skips `inputs`. A resumed attempt — a later attempt whose predecessor completed
both `run` and `persist` — skips everything from `clone` to `persist`: the result
is already stored, and there is no agent to prepare a workspace or MCP servers
for.

---

## Exit codes

Produced deliberately by the image entrypoint.

| Code | Name | Meaning | Failure class |
|---|---|---|---|
| 0 | success | | `none` |
| 10 | agent error | the agent CLI exited non-zero | `agent` |
| 11 | agent timeout | the entrypoint killed the agent at its timeout | `agent` |
| 12 | output invalid | `output.json` is missing or fails the declared schema | `agent` |
| 20 | git | a clone failed for a reason a retry could change | `git` |
| 21 | storage | an artifact upload, or an input file's download from the controller, failed | `infra` |
| 30 | config | incomplete configuration, an access failure a retry cannot change (a clone refused with 403, say), MCP servers that did not come up, or an environment that is not mounted | `config` |

The reason, in `status_reason`, names the specific cause. Common ones for exit
30: `MissingSecret` (no model key, or a per-run Secret key absent),
`MalformedSecret`, `CredentialMismatch` (a Claude subscription token on an
agent other than claude-code, a Codex access token on one other than codex, or
either with a gateway), `ProviderMismatch` (an MCP server for the
other forge), `EnvironmentMissing`, `MCPServersUnavailable`,
`MCPTransportUnsupported` (an `sse` server on antigravity), `WrongAgentImage`
(the image carries another agent; only on the container's stderr),
`PromptDigestMismatch`, `ContractMismatch`, and a git reason (`CloneFailed`,
`ExtraCloneFailed`, `SubmodulesFailed`, …) whose refusal was permanent — a 401,
403 or 404.

Codes above 128 are signals and are not produced by the entrypoint. 137 is
SIGKILL (OOMKilled, eviction); 143 is SIGTERM (drain, preemption). All of them
mean the platform stopped the process rather than the agent finishing badly,
so all of them classify as `infra`.

With several repositories, failures in more than one are reported as one: exit
30 only if every one of them is a permanent refusal, 20 otherwise, so the
controller retries whenever a retry could change something.

An unrecognised code below 128 is the agent's own and classifies as `agent`.

Exit 21 is `infra` in both artifact modes. See [artifact
modes](../explanation/artifact-modes.md).

### Exit code to phase

| Code | Terminal phase |
|---|---|
| 0 | `Succeeded` |
| 11 | `TimedOut` |
| anything else | `Failed` |

Cancellation is not derivable from the exit code — a cancelled pod is killed
and reports 143 like any other eviction. The controller overrides the mapping
with `Cancelled` when it was the one that asked for the kill.

---

## Failure classes

Which failures the controller may retry on its own, without asking the control
plane.

| Class | Retried locally | Meaning |
|---|---|---|
| `none` | — | no failure |
| `infra` | **yes** | the platform failed: eviction, storage, a node going away |
| `git` | **yes** | a clone failed for a surmountable reason |
| `agent` | no | the agent ran and did not succeed |
| `config` | no | the run was misconfigured |
| `budget` | no | the run exhausted a ceiling |

A retry inside one lease raises the **attempt**, not the epoch. See [leases,
epochs and attempts](../explanation/leases-epochs-and-attempts.md).
