# Cluster API — semantics

Status: ready for implementation
Date: 2026-09-16
Message shape: [api/cluster/v1/openapi.yaml](../../api/cluster/v1/openapi.yaml)
Basis: [architecture.md](../architecture.md), sections 7, 12, 13.2

The OpenAPI describes **what is transmitted**. This document describes **what it
means and how to behave** — the rules that do not fit into a schema: fencing,
deadlines, monotonicity, idempotency, behavior under failure. The two sides are
written in parallel and independently, and they always diverge exactly here
rather than in the shape of the fields.

Section [12](#12-deltas-to-architecturemd) lists the changes this work
introduced into the architecture document; deltas D15–D17 came later, out of the
work on the [CRD contract](agentrun-crd.md). Section [14](#14-deferred) is what
we decided not to do in v1.

---

## 1. Contract boundaries

| What | Where |
|---|---|
| backend ↔ controller | **this contract** |
| controller ↔ kubernetes | [CRD `AgentRun`](agentrun-crd.md), contract 2 |
| controller ↔ agent pod | [the agent image runtime contract](agent-runtime.md), contract 3 (environment variables, exit codes, `/completion`) |
| client ↔ backend | the external REST `/api/v1`, a separate contract |

The Cluster API listens on a **separate port, `:8082`**, and is not exposed
through the ingress when the clusters are inside the perimeter. It is not the
same listener as the public API: they have different authentication models,
different consumers and different reasons to be reachable from outside.

Naming convention: machine contracts (the Cluster API, the CRD, the pod webhook)
use **camelCase**, the public REST uses **snake_case**. The rule is arbitrary but
uniform; at the moment `architecture.md` mixes them inside a single contract, and
that is a guaranteed source of translation bugs.

---

## 2. Authentication

### Why the controller issues its own tokens

The backend stores **only the public key**. The private Ed25519 key is generated
by the controller inside the cluster on first start, written to a Secret, and
never leaves.

The alternative — a shared secret or a refresh token from which the backend
issues access tokens — would give the control plane the ability to issue a valid
token on behalf of any cluster. For a system whose entire threat model is built
on "the control plane has no access inside the cluster" (ADR 1), that is a
contradiction: a compromised backend gets the clusters back.

With self-signed JWTs, compromising the backend gives access to what the backend
already knows, and gives no ability to impersonate a cluster.

### Checks on the backend side

| Check | Failure |
|---|---|
| the signature, by the `kid` from the header | 401 `Unauthenticated` |
| `aud` = `haliphron-cluster-api` | 401 `Unauthenticated` |
| `exp` ≤ `iat` + 300 s, with a 60 s clock tolerance | 401 `Unauthenticated` |
| the cluster exists and is not revoked | 401 `ClusterRevoked`, action=`fatal` |
| `sub` == the `clusterID` in the path / in the body | 403 `ClusterMismatch` |

Revoking a cluster is a status change in the database and takes effect within the
token's lifetime (≤ 5 minutes). A separate revocation list is unnecessary: the
cluster's row is read on every request anyway.

`jti` in the token is mandatory, but the replay check is not performed in
phase 1: a five-minute window under TLS does not justify a cache on the backend
side. The field is in place so the check can be turned on without changing the
contract.

### Clock skew

`/register` returns `serverTime`. The controller is obliged to compare it with
its own clock at startup and **log an error** for a divergence greater than 30
seconds. Otherwise clock skew shows up as random 401s under load — half a day of
diagnostics.

---

## 3. Epoch: the one fencing mechanism

```
epoch is about ownership of the work.  Raised only by the backend, on every issuance.
attempt is about attempts within an ownership. Raised only by the controller.
```

They get confused, hence: **the epoch does not grow on a retry**, and `attempt`
does not grow on reassignment to another cluster.

| Event | epoch | attempt |
|---|---|---|
| the first lease issuance | 1 | 1 |
| `ackDeadline` expired, the work returned to `Queued` | +1 | reset to 1 |
| the controller repeats an `infra` failure locally | unchanged | +1 |
| an operator pressed retry in the UI (`POST /runs/{id}/retry`) | +1 | reset to 1 |
| the cluster disappeared, the run is `Unknown`, an operator reassigned it | +1 | reset to 1 |

**The invariant.** The backend rejects any message whose epoch is lower than the
current one for that run, with 409 `EpochMismatch` and `action: abandon`. A
message with an epoch **higher** than the current one is a defect: the backend
never issued such an epoch, and the answer is 400 `InvalidRequest`.

This is the protection against "zombies": a controller that comes back after a
disconnect, and whose work has meanwhile been reassigned, receives `abandon` and
cleans up after itself instead of appending statuses to somebody else's run.

---

## 4. The lease: two deadlines, not one

`architecture.md` speaks of a single `lease_deadline`. It is not enough: before
the `ack` and after it the risks are directly opposite.

| Deadline | Default | Meaning | Expiry |
|---|---|---|---|
| `ackDeadline` | 60 s | the controller did not manage to create the Secret/ConfigMap/CR | **the work is guaranteed not to have started** → epoch +1, `Queued`, safe to reassign immediately; the fifth such expiry of one run → epoch +1, `Failed` (`AckTimeoutExhausted`) |
| `leaseDeadline` | 120 s, extended by every heartbeat | the controller stopped reporting | the Job may be executing right now → `Unknown`, **do not reassign automatically** |

A single shared deadline would force a choice: either a short one (and then a
slow `ImagePullBackOff` looks like losing the cluster) or a long one (and then a
controller that crashed before creating the Job keeps the work idle for minutes).

### Ack timeouts are bounded

A negative ack ends by itself: every refusal excludes the cluster, and once every
eligible cluster has refused, the run fails with `NoEligibleCluster`. An ack
timeout has no such brake. It keeps the assignment and excludes nothing, so a
controller that materialises the lease and whose ack never reaches the backend
(a proxy dropping the Cluster API, a load balancer cutting the long poll) would
be handed the same run every `ackDeadline`, indefinitely, with a per-run token
minted for every lease.

The backend therefore counts unacknowledged expiries per run. The one that
reaches the ceiling (`HALIPHRON_MAX_ACK_EXPIRIES`, default **5**) fails the run
instead of requeueing it: `Failed`, class `infra`, reason `AckTimeoutExhausted`.
The epoch still rises, so the controller holding the last lease gets `abandon`
on its next message. An operator's retry resets the count. A restart between
lease and ack costs one expiry, a rolling update two or three; five is beyond
anything transient, and at the default timings it gives up after about five
minutes. Every expiry revokes the per-run token its lease carried: nothing
started before the ack, so no pod ever held it.

### Inputs are fetched inside the ack window

A lease may carry `inputs`: files a person sent with the request — a screenshot
attached to a chat message — that the backend stored under the run's prefix at
admission. The bytes are not in the lease. The controller fetches each one with
`GET /leases/{runID}/inputs/{file}?epoch=N` (`file` is the entry's key without its
`inputs/` prefix) **before it acknowledges**, writes it to its own volume, checks
its size and `sha256`, and writes the list into the per-run Secret under
`inputs.json`, where the pod reads it ([agent-runtime.md](agent-runtime.md)
§2.4). The pod later reads each file from the controller, never from here.

That ordering keeps both invariants this section rests on. Nothing starts before
the acknowledgement, so a fetch that fails — transport, a 5xx, a backend
restarting — is simply no ack: the ack deadline expires and the backend
reassigns, which is safe because nothing started. And a run the controller has
acknowledged has everything it needs on the controller's volume, so it still
starts and finishes while the backend is down.

The endpoint requires the run's current epoch, like `/ack`; a stale one is
`EpochMismatch`, `abandon`. An entry the run's manifest does not name, or whose
object is gone from the store, is `404 InputNotFound`, `fatal`: no repeat brings
an object back, and the controller **refuses the lease** with a negative ack
rather than start a run whose agent will be told it has a file it does not. A
body that does not hash to the entry's digest is refused the same way. A lease
whose `inputs` break the limits of section 10, or carry a key outside
`runv1.InputKey`, is refused with `InvalidSpec`.

The limits in section 10 keep the fetch far inside `ackDeadline`: at the
defaults, 25 MiB over an in-datacentre link is seconds, not the minute the ack
allows. The controller gives the whole fetch two thirds of `ackTimeoutSeconds`
and each request 60 s. A stated `Content-Length` that differs from the entry's
size is refused before the transfer, as a mismatch. Rejection messages name
inputs by position, never by name.

Inputs already on the controller's volume and intact are reused — after a
restart, and across epochs of the same run. A controller that restarts between
materialising and acknowledging reads the manifest back from the per-run Secret
(or the Docker host's row) and fetches whatever its volume lost before it
repeats the ack. An acknowledged run's inputs live only on the controller's
volume: an `emptyDir` spool loses them on a restart, and the pod's read then
fails as infra. The spool's `PersistentVolumeClaim` is the answer, as it is for
relayed artifacts, and more than one replica needs it `ReadWriteMany`, because
the pod's read reaches any replica through the Service. Inputs are deleted when
the `AgentRun` is finalised, and orphans with no `AgentRun` after an hour.

### The expiry of `leaseDeadline` does not oblige the controller to stop

A deliberate asymmetry. `leaseDeadline` is authoritative **for the backend** (a
basis for ceasing to regard the work as belonging to the cluster) and merely
informative **for the controller**.

A controller that has lost connectivity plays the work it took through to the end
and accumulates reports — the availability decoupling principle (P4) and ADR 6.
When connectivity returns:

- the epoch matches → the reports are accepted and the run recovers by itself;
- the epoch is stale → `abandon` and local cleanup. Tokens have been spent, and
  two agents may have worked the same task; what each did in the repository is
  its own, and does not converge by itself (ADR 6, 41). That is the reason a
  lease is reassigned only before its ack.

The opposite behavior — "the lease expired, kill the Job" — is worse: it turns a
ten-second network glitch into the loss of an hour of an agent's work.

---

## 5. Report monotonicity

At-least-once delivery with retries and backoff means reports arrive reordered. A
`Running` that arrives after `Succeeded` must not resurrect a run.

**Ordering is by `(attempt, phaseRank)`, not by time.** Cluster clocks are not
synchronized, and ordering cannot be built on them. `observedAt` in the
observations is for diagnostics only.

```
phaseRank:  Pending 10  →  Starting 20  →  Running 30  →  terminal 40
            Succeeded | Failed | TimedOut | Cancelled — all 40
```

The algorithm for applying a report `(runID, epoch, attempt, phase)`:

| Condition | Action | Answer |
|---|---|---|
| epoch < current | ignore | 409 `EpochMismatch`, action=`abandon` |
| epoch > current | ignore | 400 `InvalidRequest`, action=`fatal` |
| attempt < current | ignore | `accepted: false`, code=`AttemptRegression`, action=`abandon` |
| attempt > current | accept, **reset phaseRank**, write `run_attempts` | `accepted: true` |
| attempt = current, rank > current | accept | `accepted: true` |
| attempt = current, rank = current, the same phase | no-op (an idempotent repeat) | `accepted: true` |
| attempt = current, rank = 40, a **different** terminal phase | **the first one won**, write to the audit log | `accepted: false`, code=`RunTerminal`, action=`abandon` |
| attempt = current, rank < current | ignore | `accepted: false`, code=`PhaseRegression`, action=`retry` |

`PhaseRegression` is `retry`, not `abandon`: it is almost always a reordering
within a batch rather than a loss of ownership. The controller simply sends the
current state with the next heartbeat.

### The same path for the heartbeat and for `/ingest/status`

`runs[]` in the heartbeat and `reports[]` in `/ingest/status` are processed by
**the same code**. `/ingest/status` is the low-latency path and the heartbeat is
the periodic reconciliation; they must not diverge in their rules, or the
heartbeat will start rolling back state delivered by ingest.

### Backend statuses versus CR phases

The controller reports only what it sees in the cluster. `Queued`, `Leased`,
`Dispatched` and `Unknown` are backend states, and the controller never names
them.

| Phase from the controller | Run status |
|---|---|
| `Pending` | `Dispatched` |
| `Starting` | `Starting` |
| `Running` | `Running` |
| `Succeeded` / `Failed` / `TimedOut` / `Cancelled` | the same name |
| — | `Unknown` — set only by the backend, on lease expiry or from `unknownRuns` |

---

## 6. Idempotency

| Call | Idempotency key | A repeat returns |
|---|---|---|
| `/register` | (bootstrapToken, publicKey) | the same `clusterID` and the same response |
| `/leases` | none, and there cannot be one | **different** work — this is not a repeat but a new request |
| `/leases/{id}/ack` | (runID, epoch) | 200, the state does not change; a repeat with a different `accepted` does not replay the first |
| `/leases/{id}/artifacts` | none | a new bundle with a new expiry — the call is deliberately not idempotent |
| `/heartbeat` | (runID, epoch, attempt, phase) per row | the current leases and commands |
| `/ingest/status` | the same, per row | per-row results |
| `/ingest/completion` | (runID, attempt) | 200, `duplicate: true` |
| `/ingest/artifacts` | (runID, key) | 200, `duplicate: true` — the same bytes under the same key changed nothing |
| `/leases/{id}/messages` | a read | the same messages; marking them delivered again changes nothing |
| `PUT /clusters/{id}/roles/{name}` | the spec | `unchanged`, the same revision |
| `/clusters/{id}/roles/{name}/withdraw` | the name | `notManaged`: nothing is left to settle |
| `/ingest/turns` | (runID, turn) | 200, `duplicate: true`: the first report of a turn stands, whichever attempt or epoch repeats it |

The idempotency of `/register` keyed on the pair is not decoration. A controller
that received a 200 and crashed before writing the `clusterID` into its Secret
would otherwise be incurable: the token is spent and there is no identity, and a
human with a UI is required. With the binding to the key it simply repeats the
call after a restart.

---

## 7. Errors → controller behavior

The `action` field in `Problem` exists so that the controller **does not infer
behavior from the response code**. That is the most common divergence between two
independently written sides: one treats a 409 as grounds to retry, the other as
grounds to give up.

| action | What the controller does |
|---|---|
| `retry` | exponential backoff with jitter, base 1 s, ceiling 60 s, indefinitely |
| `backoff` | the same, but not before `Retry-After` |
| `abandon` | cancel the Job, delete the CR (the Secret, ConfigMap and Pod go with it by ownerReference), **report nothing further** about this run |
| `resync` | the next heartbeat with `reportComplete: true` |
| `reregister` | the credential is unusable: stop polling, raise an event for the operator |
| `fatal` | stop the operation, record an event, the `reconcile_errors_total` metric. A repeat will not help. On `GET /leases/{runID}/inputs/{file}` (`InputNotFound`) the operation is the lease: the controller refuses it with a negative ack |

Additionally, regardless of `action`:

- **A 204 on `/leases`** is not an error. Poll again immediately, **without**
  backoff. Backoff here would turn a long poll into polling.
- **A dropped long-poll connection** is expected (proxies, backend restarts).
  Repeat at once, but with storm protection: no more than once per second.
- **A network error on `/ingest/status` or `/ingest/completion`** — an
  in-memory queue plus duplication into the heartbeat. Losing a report is not
  critical: the heartbeat will deliver the same state an interval later, and the
  result is already durable.
- **A network error on `/ingest/artifacts`** is the one exception, and it is
  not queued in memory. The object stays in the controller's spool and is
  retried until the backend acknowledges it, because there is no second channel
  that carries it and the controller is holding the only copy. That ordering —
  acknowledge, then delete — is what makes the relay at-least-once.

### Double delivery of the result

`/ingest/completion` and the terminal status are independent channels. The
backend is obliged to work under any combination:

| What arrived | State |
|---|---|
| completion + status | normal |
| status only | `CompletedWithoutResult`: the backend reads `runs/{runID}/` back out of the artifact store itself |
| completion only | the status is awaited; on lease expiry — `Unknown` with the contents already known |
| nothing | lease expiry → `Unknown` |

This is a direct consequence of ADR 15: the result is durable in the data plane
**before** the callback, so the callback is an optimization, not a correctness
condition. "Durable" is the controller's spool in relay mode and the object store
in the other; the rule never required a bucket, and reading it as though it did
is what made one look mandatory.

**Artifacts are forwarded before the completion that names them.** The
controller's flush order is artifacts, then completions, then observations. A
report forwarded first would leave a window in which the control plane holds a
result pointing at objects it does not have, and the `CompletedWithoutResult`
recovery would read that window as a lost result.

---

## 8. State reconciliation

A mechanism that is absent from `architecture.md`, and without which the loss of
a CR is cured only by a ninety-second `staleAfter`.

In the heartbeat the controller sends **all** the non-terminal runs it owns and
sets `reportComplete: true`. The backend can then interpret the absence of an
entry. Without the flag two cases are indistinguishable:

- "I do not have this run" — which requires a reaction;
- "I have not told you about it yet" (the controller has just come up and its
  informer cache is not warm) — which requires silence.

The backend answers with `unknownRuns` — the runs it considers active on this
cluster and the controller did not mention. The controller checks and either
sends the phase or acknowledges the loss, and then `Unknown` is set at once.

The scenario this was built for: the controller was moved with the loss of its PV,
or the agent namespace was recreated. All the CRs are gone. Without the
reconciliation the backend waits out `staleAfter` for every run and gets a batch
of `Unknown`s for manual triage. With it, it finds out in a single heartbeat.

The first heartbeat after startup must be sent with `reportComplete: false` until
the initial CR list has completed.

---

## 9. Secrets in the channel

The lease is the only place in the system where secret material travels over the
network in the clear. The backend cannot create a Secret in the cluster
(pull model), so the controller creates it from what it received.

Requirements, mandatory to check in code review on both sides:

1. `Cache-Control: no-store` on the `/leases`, `/leases/{id}/artifacts`,
   `/leases/{id}/inputs/{file}` and `/leases/{id}/git-credential` responses.
2. The bodies of those responses are **not logged** at any logging level. Only
   `runID`, `epoch`, the scope of a git credential and the number of leases
   are logged.
3. Tracing does not write the body into span attributes.
4. **No value from `secrets` or `artifacts` ends up in the CR's `spec`.** The
   structural schema has no field to put one in, and the contract test checks
   that none does ([CRD contract](agentrun-crd.md), section 3): the
   `get agentruns` permission must not grant the ability to read tokens.
5. The per-run Secret gets an `ownerReference` to the CR. No long-lived secrets
   remain in the agent namespace.
6. Presigned links are secrets too: they are a bearer capability to write into
   somebody's prefix. Their place is in the Secret, not in the CR and not in
   environment variables that show up in `kubectl describe`. They exist only in
   object-store mode; in relay mode there is no signature in the lease at all.
7. **The prompt is not a credential and is handled like one anyway**, for points
   1–3. It is the customer's text: no-store, never logged, never a span
   attribute. Where it differs from the rest is point 4 — it becomes exactly one
   environment variable, through `valueFrom.secretKeyRef` on a single named key
   of the per-run Secret. That is deliberate and is ADR 38: the prompt is the
   one value the agent is *meant* to read, and nothing is protected by
   withholding it from the process whose purpose is to act on it. What
   `secretKeyRef` buys over a literal is that the text stays out of the Job's
   spec and out of `kubectl describe pod`; what it buys over `envFrom` is that
   it names one key rather than spraying a Secret whose other keys are
   credentials.

8. **Input files are customer data**, like the prompt: their names and bytes are
   never logged at any level, never a metric label, never a span attribute, and
   the names stay out of the CR — the manifest goes into the per-run Secret.

A run with `spec.extraRepos` also carries `git-tokens.json` in `secrets`: one
token per host its repositories are on, keyed by host, beside `git-token` for
the working repository. It is handled exactly like `git-token`.

The git token is meant to be hour-long and scoped to the run's repositories
(section 14 of the architecture). That is the main compensating control in the
absence of egress filtering, and it is also what makes points 1–3 acceptable:
the cost of a logging mistake is bounded by an hour. With a GitHub App
configured for a host, every token for that host is such a token: minted per
run and per owner, for the run's repositories of that owner, with `contents`,
`pull_requests` and `metadata` only (write for a run with a repository, since
its agent pushes and proposes), an hour each, refreshed through §10b and
revoked when the run ends. Such an entry of `git-tokens.json` carries
`expiresAt`, and its key is `host/owner` (with the plain `host` beside it for an
image that predates owner keys). For a host without an App the backend still
hands out the operator's stored token unchanged (`StoredGitToken` behind the
`GitTokenMinter` port in `backend/app/materials.go`), and the bound is whatever
scope and expiry the operator gave that token. Either kind reaches the agent
itself, which makes its own branches, pushes and pull requests (agent runtime
contract §2.2): a stored token is the operator's decision to hand a long-lived
credential to a process that runs model-decided commands.

`POST /leases/{id}/git-credential` is the second response that carries a
credential, and the only one outside the lease body. Everything above applies
to it.

### What in the report cannot be trusted

`usage` in `CompletionReport` is assembled by the **pod** — the least trusted
component in the system. Cost and tokens are self-declared. A compromised agent
can understate its spend and bypass the budget.

The phase 1 mitigation: the backend compares `usage.durationMs` with the Job
duration observed by the controller and writes a divergence beyond a threshold
into the audit log. The full solution — accounting on the LLM proxy side — is
outside the bounds of v1.

---

## 10. Limits

| Quantity | Value | Why |
|---|---|---|
| request body | 1 MiB | `summary` is up to 64 KiB, the rest are references |
| `/ingest/artifacts` body | 256 MiB | the one endpoint whose body is an object rather than a message |
| artifact bytes per run | 1 GiB, configurable | enforced by the controller, so an over-large upload is refused one hop from the pod rather than after crossing the network |
| `prompt` | 512 KiB | it has to fit in the per-run Secret beside three credentials, and a Secret is capped at 1 MiB across all its keys |
| `inputs[]` | 32 entries, 100 MiB in all | the ceiling a controller agrees to fetch before it acknowledges; a lease past it is refused with `InvalidSpec`. The backend's admission defaults are lower — 10 files, 10 MiB each, 25 MiB per run (`HALIPHRON_INPUT_MAX_*`) — and may be raised up to it |
| input types | `image/png`, `image/jpeg`, `image/gif`, `image/webp`, `application/pdf`, `text/*` | what both CLIs can read, decided by sniffing the bytes at admission; a file of any other type is named in the prompt as not available and never stored |
| `reports[]` | 100 | the ingest batch |
| `runs[]` in the heartbeat | 500 | the cluster capacity ceiling with room to spare |
| `capacitySlots` | 256 | declared at registration and in the heartbeat; a larger value is a 400 `fatal`. Below the heartbeat's `runs[]` limit, so a full cluster fits in one heartbeat |
| leases per poll | `min(freeSlots, 10, capacitySlots − held)` | the response size and the volume of secrets in one body; `held` is the backend's own count of the cluster's `Leased`, `Dispatched`, `Starting` and `Running` runs. `freeSlots` is the controller's word and the controller re-polls at once after any poll that returned work, so without the third term the cap bounds one answer and not how much of the queue one cluster takes. An undeclared `capacitySlots` (0) counts as 256 |
| `waitSeconds` | ≤ 30 | the ingress `proxy_read_timeout` must be **greater** |
| JWT TTL | ≤ 300 s | |
| `summary` | 64 KiB | duplicated in `runs.result_summary` |

`waitSeconds` ≤ 30 is operational caveat 4 of section 16: if the ingress cuts the
connection sooner, the controller gets disconnects instead of empty responses and
it looks like network instability.

Sessions add four rows: a message is at most 64 KiB and a fetch returns at most
16; a turn's reply is at most 64 KiB, with at most 20 questions of 2 KiB.

---

## 10a. Sessions

A run with `spec.session` keeps its pod between turns and takes the person's
messages (architecture §12.5, agent runtime contract §14a). Nothing in this
contract changes direction for it: the backend still only answers.

**Messages go down as a command and a read.** The backend holds a run's
messages in `run_messages`, each with a `seq` from 1. While any message of a
run has not been answered, every response that carries commands for it — the
heartbeat, the ack, the completion — carries `{type: messages, seq: N}`, `N`
the highest seq it holds. A controller whose volume already holds `N` does
nothing. One that does not calls `GET /leases/{runID}/messages?epoch=E&after=M`,
`M` the highest it holds, and gets the next 16 at most, in order; it writes them
to its volume, records the highest in the run's state (`status.session.fetchedSeq`
on Kubernetes, the row on a Docker host) and serves them to the pod. A command
rather than a payload because commands are rebuilt from the run's columns on
every response and have no queue: a stream of messages would need one, a number
does not. A fetch marks what it returned delivered, which is the only state a
person sees before the answer. The latency is one heartbeat interval, ten
seconds by default.

The read is fenced like `/ack`: a stale epoch is `EpochMismatch`, abandon. A
new epoch is a new attempt that does not reopen the session (runtime contract
§14a), so messages never follow a run to another cluster.

**Closing is a command.** A person's request to close a session is
`{type: closeSession}` in the same responses until the run is terminal. The
controller records it (the annotation `haliphron.io/session-close-requested-at`,
or the row) and answers the pod's next poll with `close: true`.

**Turns go up as a relayed report.** The pod posts each finished turn to its
controller, which writes it to its volume before it answers and forwards it to
`POST /ingest/turns` with the run's epoch and attempt, repeating until it gets
an answer other than a retry; `status.session.forwardedTurn` records the
highest the backend has accepted, and the file is removed then. The backend
validates the report as the pod's word (`TurnReport.Validate`), stores the reply
as the agent's message of that turn, marks every message up to `consumedSeq`
answered and raises the run's turn — each idempotent, so a repeat is
`duplicate: true`. The reply is never in the heartbeat: a heartbeat repeats
every ten seconds, and a 64 KiB reply per session per heartbeat would be most of
its weight. What the heartbeat carries is `RunObservation.session`, the state
between turns (`working`, `awaiting`, `closing`) and the highest turn, so the
backend can show a session waiting for its person.

**Messages nobody will answer are marked, not dropped.** When a run with a
session reaches a terminal status, every message of it not yet answered is
marked undelivered in the same transaction, and the person reading the run's
messages sees that.

**Credentials outlive the session.** Everything the backend issues for a run
with a time bound — the per-run MCP token, the object-store bundle's expiry — is
sized for `maxLifetimeSeconds + timeoutSeconds` rather than `timeoutSeconds`,
so a session's later turns do not find them expired.

---

## 10b. Git credentials

A git token that expires — a GitHub App installation token lives an hour — is
replaced before it does, for as long as the run lives: a session can keep its
pod for hours, and the agent's push in its last turn needs a token as much as
the clone before its first. The pod asks its controller (agent runtime contract
§12, "Tokens that expire"); the controller relays the request to
`POST /leases/{runID}/git-credential?epoch=N` with the scope (a key of the run's
`git-tokens.json`), keeps nothing, and hands the answer back.

- **Fenced like the ack.** A stale epoch is `EpochMismatch`, abandon; a run
  another cluster holds is `RunLeasedByAnotherCluster`, abandon. A pod of a run
  that went elsewhere has no business holding a token for it.
- **A run that is over gets nothing.** A terminal status is `RunTerminal`,
  action fatal. The revocation pass (run store contract §11, "Git tokens minted
  for a run") revokes what the run still holds.
- **Only what was minted is refreshed.** A scope the run was never minted an
  expiring token for is `GitScopeUnknown`, fatal. A refresh mints for the same
  repositories and the same permissions as the token it replaces, never more:
  the request names a scope, not repositories. With the installation's list
  of allowed repositories on, it mints only for those of them the list still
  allows; when it allows none, the answer is `GitCredentialUnavailable`, fatal.
- **A burst mints once.** The newest token of the scope is handed back while it
  has more than fifteen minutes (`runv1.GitCredentialRefreshMargin`) left. A
  token replaced by a fresher one stays usable for another fifteen minutes and
  is then revoked, so a clone that started on it finishes.
- **The forge's failures are the pod's to absorb.** `GitCredentialUnavailable`
  is action retry when the forge failed and fatal when it refused for good (the
  App was uninstalled, or lost the repository). None of these answers is a
  reason for the controller to act on the run: it tells the pod no, and the pod
  keeps the token it holds and asks again shortly.

A controller that cannot reach the backend still finishes the run, as §4
requires; what it cannot do is extend a token past its hour. git commands after
the expiry fail with git's own message and are retried as the git class is.

An older controller has no such route; the pod's request gets a 404 and the pod
keeps the token the lease carried. That is the one-hour bound the run had
before, not a failure.

## 10c. Role manifests

One cluster of an installation may describe its roles as `AgentRole` manifests
in the controller's own namespace ([CRD contract](agentrun-crd.md), §19). The
controller sends what they say; the backend validates and decides. As everywhere
here, the controller calls and the backend answers.

- **An admin names the cluster.** `PATCH /api/v1/clusters/{id}` with
  `role_source`. The controller cannot claim it, in registration or in a
  heartbeat: a role may name any managed secret, so writing roles is reading
  every secret, and a compromised target cluster must not be one step from that.
  Any other cluster gets `403 NotRoleSource`, fatal, on both calls.
- **`PUT /clusters/{clusterID}/roles/{name}` settles a manifest with its role.**
  It carries `spec` and `baseRevision`, the revision the manifest last agreed
  with (0 if never). The answer is an outcome, the role's `revision` and, with
  `superseded`, its `spec`. It may be repeated at any time.

| Outcome | When | The controller |
|---|---|---|
| `applied` | the manifest is new to the role, or only it changed | records the revision |
| `unchanged` | the two say the same | records the revision |
| `superseded` | the role was changed through the API since they agreed, whether or not the manifest changed too | writes `spec` into the manifest, records the revision |
| `deleted` | the role was deleted through the API since they agreed | deletes the manifest |

- **The API wins, and only over a change it made.** The backend remembers the
  revision it last took from the manifest. A controller that died before it
  recorded an `applied` comes back with an old `baseRevision`; the revision it
  has not seen is its own, and its manifest is applied.
- **Never heard of is not deleted.** `deleted` needs the deleted role's row. A
  backend restored from a backup answers `applied` for a role it lost, not an
  instruction to delete a manifest.
- **The comparison is of documents.** Key order means nothing, and `null` is an
  absent key: a manifest cannot hold one.
- **A refused spec is `422 InvalidRole`, fatal**, with the field in `detail`. The
  role stays as it was. The rules are those of `PUT /api/v1/roles/{name}`.
- **`POST …/{name}/withdraw` settles the deletion of a manifest**, with `spec`,
  `baseRevision` and `orphan`. The role is deleted with it (`deleted`), or kept
  and released to the API when `orphan` is set or the API changed the role since
  (`released`). `notManaged` is a role this cluster's manifest never held. Every
  answer lets the manifest go; no answer keeps it.
- **`roleRevisions` in the heartbeat's response** is the current revision of every
  role this cluster's manifests describe. It is present for the role source only,
  `{}` for none. A manifest whose recorded revision differs, or whose name is
  missing, is synced again. Nothing is deleted on the strength of an absence.

A role holds a system prompt and `env` values. Neither body is logged on either
side, and the answer to a sync is `no-store`.

An older backend has no such route and sends no `roleRevisions`: the manifests
report `ControlPlaneUnavailable` and change nothing. An older controller never
calls, and ignores the field. A Docker host has no manifests and never calls.

## 11. Version compatibility

The control plane and the `haliphron-runtime` chart are installed **separately
and upgraded independently**. A version divergence is a normal state, not a
fault.

The rules:

1. `/cluster-api/v1` changes only additively. An incompatible change means `v2`
   and both versions running in parallel for the duration of the migration.
2. **Both sides ignore unknown fields.** Not "may" — must.
3. **Both sides ignore unknown enum values.** An unknown `Command.type` is a no-op
   plus a log entry, not a panic. Otherwise rolling out a control plane with a new
   command takes down every controller of the older version.
4. The backend declares `supportedControllerVersions` in `/register`; outside the
   range it answers 422 `UnsupportedControllerVersion` with `action: fatal`. At
   least N-1 minor versions of the controller are supported.
5. `X-Haliphron-Controller-Version` is mandatory on every request: without it, in
   a multi-cluster installation there is no telling which version sent what.

Points 2 and 3 cost one line of code each and remove a whole class of upgrade
failures. They are skipped just as regularly.

### Features: what an older controller would silently drop

Point 2 has a cost on the controller's side: a lease field an older controller
does not know is a field it ignores, and some fields cannot be ignored without
doing the wrong work while reporting success. Those are gated. A controller
lists, on **every** `LeaseRequest`, the `features` it carries out, and the
backend issues a run that needs one only to a poll that declares it. A run on a
cluster whose controller does not declare it **waits in Queued** until one does
(an upgrade of that cluster's controller); nothing fails.

| Feature | Needed by | What the controller does |
|---|---|---|
| `extraRepos` | a run with `spec.extraRepos` | sets `HALIPHRON_EXTRA_REPOS` from it and mounts a writable `/repos` (agent runtime contract §2) |
| `environments` | a run with `spec.runtime.environments` | mounts each named environment read-only at `/opt/env/<name>` from its own catalogue and sets `HALIPHRON_ENVIRONMENTS` (agent runtime contract §2.3). Declared by the Kubernetes controller only: a Docker host mounts no environments |
| `sessions` | a run with `spec.session` | sets the `HALIPHRON_SESSION_*` variables, sizes the pod's deadline for the session, acts on `messages` and `closeSession`, serves the pod's messages poll and relays its turns (section 10a, agent runtime contract §14a) |

A capability list rather than a version comparison: development builds report a
placeholder version, and a feature is the one thing the backend actually needs
to know. Unknown feature names are ignored by the backend.

**Environments are also placed, not only gated.** A run's environments are
names; what each name is — a PVC, an image volume — is the cluster's own
configuration and never crosses this API. A controller that carries the feature
reports, in **every** heartbeat, `ClusterFacts.environments`: the names it can
mount right now (configured and, for a claim, bound). Unlike `runtimes`, an
empty list is a statement — absent means "unchanged", `[]` means "none" — so the
last environment going away can be reported. Placement puts a run only on a
cluster whose list holds every environment the run names
(`clusters.environments @> needed`), and a run no cluster can take waits in
`Queued`, unplaced. The feature gate is what still holds when a controller is
rolled back to a build without it while the backend keeps the newer build's
list. A list that breaks the naming rule (`[a-z0-9][a-z0-9._-]{0,62}`, no
repeats, at most 64) is ignored and logged, never a refused heartbeat: the
heartbeat renews every lease the cluster holds.

A claim can go between a heartbeat and a lease. The controller checks each
environment again before it acknowledges, and refuses the lease — `InvalidSpec`
for a name its catalogue does not hold, `MaterializationFailed` for a claim that
is missing, unbound or being deleted, or for an image volume the API server
dropped in the dry run — so the run is excluded from this cluster and placed
again.

The report side needs no gate: a `CompletionReport` says nothing about
repositories.

Nor does `spec.runtime.resources.requests`, deliberately: a Kubernetes controller
that does not know it drops it, and the run is requested at its limits — the
behaviour that controller always had, not wrong work. A Docker host ignores
requests in any case ([docker-host.md](docker-host.md) §5.4); a Docker host
build that predates the field refuses the lease with `SpecFieldsPruned`, as it
does any spec field it does not know (§4.1 there), and the run is placed again.

### One protocol, two runtimes: `runtimeKind`

A controller is either a Kubernetes cluster (agents run as Jobs in a namespace)
or a single Docker host (agents run as containers on a network of their own).
Both speak this contract unchanged: the same lease, ack, heartbeat, reports,
epochs and deadlines. The difference is declared once, at registration, and
added to the schema in Cluster API 1.1.0 without breaking anything older:

- **`RegisterRequest.runtimeKind`** is `kubernetes` or `docker`. **Absent means
  `kubernetes`**: every controller written before the field existed is a
  Kubernetes one and registers exactly as before. The backend records the kind
  for the operator. Placement, leasing and report handling do not read it.
- **`agentNamespace` keeps its one meaning, "where agents run".** For a
  Kubernetes cluster it is the agent namespace. For a Docker host it is the
  name of the agents network (`haliphron-agents`). It stays required for both
  kinds, and the backend keeps it in the same `NOT NULL` column.
- **`dockerVersion`** is the Docker Engine version of a Docker host. It sits in
  `RegisterRequest` beside `k8sVersion`, and in `ClusterFacts`, where it is sent
  on change like every other fact (a daemon upgrade). A Kubernetes cluster
  leaves it empty. The kind itself does not drift and is not a heartbeat fact.
- A Docker host sends `crdVersions: ["v1alpha1"]`, meaning the spec shape it
  materialises. The backend stores the value and does not gate on it.

An **unknown `runtimeKind` is refused** at registration with 400
`InvalidRequest`, `action: fatal`. This is a deliberate exception to point 3.
Point 3 is about a value the receiver can safely skip. A registration carrying
a kind the backend cannot name has nothing correct to store: recording it as
`kubernetes` would tell the operator something false about where that
controller's agents run. A controller of a new runtime therefore needs a
backend that knows it, and finds that out at its first call.

---

## 12. Deltas to architecture.md

Working through the contract changed some decisions. **The edits are applied** —
the table is kept as a log: it explains why the architecture document says what
it says, and what to look at during review.

| # | What | Was | Became | Why |
|---|---|---|---|---|
| D1 | The cluster credential | a long-lived credential from the backend, `clusters.credential_hash` | an Ed25519 pair generated by the controller; the backend stores `public_key`, `key_id` | the backend must not be able to impersonate a cluster — otherwise ADR 1 does not hold |
| D2 | The lease deadline | a single `lease_deadline` | `ackDeadline` (60 s) + `leaseDeadline` (120 s) | before the ack the work has not started and can be reassigned safely; after it, not |
| D3 | The prompt | an object in S3 read by presigned GET | `Lease.prompt` in the clear, into the per-run Secret, out as one env var | it put an object store on the path to *starting* a run. The Secret's 1 MiB cap is real and is answered with a stated 512 KiB ceiling and a 413 at admission, not by moving the value back out |
| D4 | The presigned bundle | PUT and GET | PUT and POST only, and only in object-store mode | the two objects the pod read — `prompt.txt`, `state.json` — are both gone from the store. That removes exit 21's most common cause and one whole class of "the run failed and the reason was a URL expiry" |
| D5 | Reissuing presigned links | none | `POST /leases/{runID}/artifacts` | a TTL of timeout × 2 does not survive 3 infra retries; the failure looks like a lost result on successful work |
| D6 | `/ingest/status` | one record | a batch of up to 100 | a reconcile burst produces dozens of events per second |
| D7 | State reconciliation | none | `reportComplete` + `unknownRuns` | the loss of a CR is otherwise cured only through `staleAfter` |
| D8 | Downward commands | `cancel` | `cancel` + `abandon` | "cancel yourself" and "this is no longer your work" require different behavior: in the second case there is nothing to report |
| D9 | Operational parameters | the cluster's values.yaml | issued in `/register` | otherwise `staleAfter` drifts across installations and does not match the server's |
| D10 | `callbackURL` in the CR | a CR field with no stated source | filled in by the controller | the value is cluster-local; the backend cannot know it |
| D11 | `attempt` | implicitly the backend's | the controller's counter, which the backend accepts as monotonically increasing | a local infra retry does not go to the backend for a number |
| D12 | Field names | `run_id` in 13.5, `runID` in 13.2 | camelCase in every machine contract | |
| D13 | Indexes | `runs(status, lease_deadline)` | + `runs(status, ack_deadline)` | two deadlines mean two expiry scanners |
| D14 | Capacity | `free_slots` | + `quotaExhausted` in the heartbeat | an exhausted ResourceQuota is otherwise visible only as a series of `Failed`s with `exceeded quota` |
| D15 | `roleConfig` | a `RenderedRunSpec` field | a `Lease` field, next to `secrets` and `artifacts` | it is material: the controller turns it into a ConfigMap and only the name rides in the CR. It has no place in `spec`, by the same rule as secrets |
| D16 | The ack | positive only | `accepted: false` + `rejection` | otherwise "I cannot materialize this" can only be expressed by a burned run: create the Job, let it fail, report `Failed` |
| D17 | The PUT bundle's keys | `output.json`, `result.md`, `state.json`, `logs/agent.log` | `output.json`, `result.md`, `completion.json`, `logs/agent.log` | the report lives in the controller's memory between the webhook and ingest; without a durable copy, losing it takes the cost with it, and neither `result.md` nor `output.json` carries it. `state.json` is gone: the checkpoint is a column now |
| D18 | Artifact storage | one path, through S3 | a port with two modes; `/ingest/artifacts` is the relay's half | requiring MinIO to run one agent is a tax on every evaluation and every on-prem install. The mode rides in `ArtifactBundle.mode`, and an absent value reads as relay so a newer controller defaults to the path that needs no configuration |
| D19 | The retry checkpoint | `state.json`, read by the pod | `RunObservation.completedPhases` up, `Lease.completedPhases` down | the checkpoint is a fact about the run's progress, and the progress already lives in the control plane. Unioned on write, because reports arrive reordered and a stale heartbeat must not shorten what the fast path grew |
| D20 | `ObjectRef` | carried a `bucket` | key, digest and `uploaded` | which store holds an object is the installation's business; a pod that never learns a bucket name cannot leak one, and `uploaded` is what the backend checks before believing a ref |
| D21 | Input files | an init container in phase 3 with credentials of its own | `Lease.inputs` (a manifest) + `GET /leases/{runID}/inputs/{file}`, fetched by the controller before the ack | the backend already holds the chat credential and the pod must not; fetching before the ack keeps "nothing starts before the ack" and "a held run finishes without the backend" both true. The bytes are in the store, not the Secret, which is capped at 1 MiB beside the prompt |

---

## 13. Contract test checklist

Written before either side is implemented, and run against a fake of the other
side.

**Backend, against a fake controller** — implemented in
[test/backend](../../test/backend), run by `make backend-test` against
`FakeController` and a real PostgreSQL:

- [x] a repeat `/register` with the same key → the same `clusterID`; with a different key → 401
- [x] `/register` without `runtimeKind` → recorded as `kubernetes`; with `docker` → recorded as `docker` with its `dockerVersion`, which a heartbeat's `ClusterFacts` then moves; an unknown kind → 400 `InvalidRequest`, `fatal`
- [x] `/leases` on an empty queue → 204 after exactly `waitSeconds`
- [x] two concurrent leases for one cluster never hand out the same `runID` twice
- [x] `ackDeadline` expiry → epoch +1, `Queued`, the work is offered again **on the same cluster**
- [x] the fifth `ackDeadline` expiry of one run → epoch +1, `Failed`, class `infra`, reason `AckTimeoutExhausted`, no per-run token left live; an operator's retry resets the count
- [x] `leaseDeadline` expiry in `Running` → `Unknown`, **not** `Queued`
- [x] a report with a stale epoch → 409 `abandon`, the run's state unchanged
- [x] `Running` after `Succeeded` → `PhaseRegression`, the run stays terminal
- [x] two different terminal phases → the first wins, the second goes to the audit log
- [x] `attempt` +1 resets phaseRank and creates a `run_attempts` row
- [x] a repeat `/ingest/completion` → `duplicate: true`, the cost is charged once
- [x] a terminal status without a completion → `CompletedWithoutResult`, the contents lifted from the artifact store
- [x] a lease carries the prompt and a digest that matches it, and the digest in `spec` agrees with both
- [x] a prompt over 512 KiB is refused at admission with a 413 naming the limit
- [x] `/ingest/artifacts` stamps the run prefix from the authenticated envelope and refuses a key that tries to escape it
- [x] `/ingest/artifacts` under a stale epoch is refused with `abandon`, so a cluster that lost a run cannot overwrite the result of the one that holds it
- [x] a relayed body that does not match its `X-Haliphron-SHA256` is refused with `retry` and nothing is stored
- [x] `completedPhases` is unioned across observations rather than replaced, and a shorter later report does not shorten it
- [x] a lease in relay mode carries no bucket, no endpoint and no signature
- [x] `reportComplete: true` without a known run → it appears in `unknownRuns`
- [x] `reportComplete: false` without a known run → `unknownRuns` is empty
- [x] `cancel` is redelivered until the phase is terminal
- [x] the `/leases` response body is absent from the logs at debug level
- [x] `ack {accepted: false}` → epoch +1, `Queued`, this cluster excluded from selection for this run
- [x] `ack {accepted: false}` with only one cluster → `Failed`, class `config`, the reason visible in the UI
- [x] a terminal status without a completion but with `completion.json` in storage → the cost is lifted from it
- [x] a lease of a run admitted with files carries their manifest, and `GET /leases/{runID}/inputs/{file}` streams each with its digest and `no-store`
- [x] `GET /leases/{runID}/inputs/{file}` under a stale epoch → 409 `abandon`; for a file the manifest does not name → 404 `InputNotFound`, `fatal`
- [ ] a run with `spec.session` is leased only to a poll that declares `sessions`, and waits in `Queued` otherwise
- [ ] while a message is unanswered every command-carrying response holds `messages` with the highest seq; `GET /leases/{runID}/messages` returns those above `after`, at most 16, marks them delivered, and under a stale epoch is 409 `abandon`
- [ ] a close request is `closeSession` until the run is terminal
- [ ] `/ingest/turns` stores the reply once, marks messages up to `consumedSeq` answered, raises the turn, and a repeat is `duplicate: true`; a report breaking a limit is 400 `fatal`
- [ ] a run with a session reaching a terminal status marks its unanswered messages undelivered

Row 4 is the one that changed while it was being implemented. It read "the work
goes to another cluster"; `expire_ack.sql` keeps the assignment instead, and
the store contract states why: the ordinary cause of a missed ack is a
controller that was restarting, and sending every one of those through
re-placement moves work away from a healthy cluster on the strength of a
rolling update. Reassignment is still what a negative ack and an operator's
retry do — both consult the exclusion table — but it is not what a timeout
means. The test asserts the assignment is kept.

**Controller, against a fake backend** — implemented in
[test/controller](../../test/controller), run by `make controller-test`:

- [x] 409 `abandon` → the Job cancelled, the CR deleted, no further reports
- [x] an unavailable backend → the work taken is played out, reports accumulate and are sent later
- [x] 204 → immediate re-poll without backoff
- [x] a lease with `inputs` is not acknowledged until every input is on the controller's volume and matches its digest; `inputs.json` is in the Secret and nothing of it in the CR
- [x] `InputNotFound` or a digest mismatch on an input → a negative ack, not a launch
- [x] a dropped long poll → a repeat no more than once per second
- [x] an unknown `Command.type` → a no-op, not a panic
- [x] an unknown field in `Lease` → ignored
- [x] a restart between the lease and the ack → a repeat ack with the same epoch
- [x] a restart after the ack → state restored from the CR, heartbeat with `reportComplete: false` until the informer is warm
- [x] the bundle's `expiresAt` earlier than the expected finish → reissued before the Job is created
- [x] values from `secrets` are absent from the created CR's `spec`
- [x] `roleConfig` from the lease ended up in the ConfigMap, and only its name in the CR
- [x] a spec some of whose fields this cluster's CRD prunes gives `ack {accepted: false, code: SpecFieldsPruned}` rather than a run with a silently lost setting

**Role manifests** (§10c; [test/backend](../../test/backend),
[test/controller](../../test/controller)):

- [x] a cluster no admin named is refused, and deleting a manifest there is not held up
- [x] a role changed through the API rewrites its manifest, and a manifest put back afterwards is applied
- [x] a lost answer to `applied` is not a conflict
- [x] a refused spec leaves the role, and the status names the field
- [x] a role the CRD cannot hold is reported, not written back short
- [x] a deleted manifest waits for an unreachable backend

The two fakes — `FakeBackend` and `FakeController` — are part of the contract's
deliverable, not a test utility belonging to one of the teams. They are the only
thing that makes parallel development possible.

The `DockerLauncher` of section 5 of the architecture was not built. What runs
this protocol without a cluster is the Docker host controller
([docker-host.md](docker-host.md)): it leases and reports **by the same path**,
through the same Cluster API client, and executes the work through Docker — on a
development machine too, with its network check disabled (§6.4 there).

---

## 14. Deferred

The decisions are made and require no work in phase 1. The first three are
reflected in section 18 of the architecture document.

| # | Question | Decision | Condition for revisiting |
|---|---|---|---|
| 1 | Rotating the cluster key | Not doing it. A compromise is cured by revocation and reinstalling the chart | A `POST /clusters/{id}/credentials/rotate` endpoint is an additive contract change. Introduce it on the request of a customer with a key rotation policy |
| 2 | Deregistration on `helm uninstall` | Not doing it. `Unreachable` will happen by itself, and a `pre-delete` hook on release deletion is unreliable | If cleaning up the records by hand starts to annoy the operator |
| 3 | mTLS on top of JWT | Not in v1. A JWT on a key that never leaves the cluster gives the same origin guarantee, and distributing client certificates is a separate operational burden on the customer | A customer requirement with a hard perimeter |
| 4 | `abandon` permissions for deleting the CR | The controller deletes the CR itself. It is ephemeral and goes away by TTL in any case (ADR 4), and Postgres remains the system of record | — |
