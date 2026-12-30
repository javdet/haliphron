# The state store — semantics

Status: ready for implementation
Date: 2026-09-17
Schema: [db/migrations](../../db/migrations), the contract queries —
[db/queries](../../db/queries)
Basis: [architecture.md](../architecture.md), sections 6, 7, 9.1, 12;
[Cluster API](cluster-api.md), sections 3–6

The DDL describes **what is stored**. This document describes **what it means**:
who writes each column, which invariants the schema holds structurally and which
remain code, and why the boundary is drawn where it is.

This is the fourth contract of phase 1 and the first with no second party across
a network. A divergence here looks different from the first three: not "two teams
understood a field differently" but "the ingest path and the heartbeat path,
written weeks apart, apply the same observation differently, and the run ends up
terminal twice with different outcomes". The schema therefore takes on exactly
those rules that can be checked on write.

Section [14](#14-deltas-to-architecturemd) lists the changes this work
introduced into the architecture document. Section [16](#16-deferred) is what we
decided not to do in phase 1.

---

## 1. Contract boundaries

| What | Where |
|---|---|
| the schema, the invariants, applying migrations | **this contract** |
| backend ↔ controller | [Cluster API](cluster-api.md) |
| controller ↔ kubernetes | [CRD `AgentRun`](agentrun-crd.md) |
| controller ↔ pod | [the agent image runtime contract](agent-runtime.md) |
| controller ↔ Docker, on a Docker host | [Docker host runtime](docker-host.md) |
| unbounded content (logs, results, artifacts) | the artifact store, key layout in section 9.2 of the architecture |

There is no *unbounded* content anywhere in the schema. There are three
deliberate bounded cases:

- `runs.prompt` (512 KiB), which is here because the alternative — an object in
  a bucket — made an object store a prerequisite for *starting* a run rather
  than for finishing one;
- `runs.result_summary` (64 KiB), a duplicate so that the run list does not hit
  storage row by row;
- `run_attempts.completion` (the pod's report in full, see section 8).

Later tables keep to the rule: a run note's value is at most 16 KiB (0018) and a
journalled chat message's text at most 64 KiB (0029), each a `CHECK`.

Everything else is references, and references are derived from `runs.id`: the
`runs/{id}/` layout is fixed by the contract, so there are no columns for keys.
`runs.result_ref` is the one exception, and it holds a URI with its scheme —
`file://…` or `s3://…` — so a row says which store wrote it.

The schema is the **system of record**, and it became more so. The CR is
ephemeral and goes away by TTL, the pod's report lives in the controller's
memory between the webhook and the forwarding, and the artifact store holds
content without relationships. Two facts that used to live in that store are now
columns here — the prompt and the retry checkpoint — because both are facts
about a run, and a run's facts belong where the rest of them are.

---

## 2. The source of truth and applying migrations

The migrations are ordinary SQL under goose, baked into the binary through
`go:embed` ([db/migrations.go](../../db/migrations.go)). The schema the build
applies is the one the build was tested against; a directory mounted next to the
binary is something the operator can mix up.

Numbering is sequential (`0001`, `0002`, …) rather than time-based. The review
order matches the application order, and that matters more than avoiding merge
conflicts in a team this size.

**Locking.** `Migrate` takes a `pg_advisory_lock` on a fixed identifier before
running goose. Without it, rolling out N replicas at once produces a race on
`CREATE TABLE`, N−1 replicas fail on "duplicate object", and it gets diagnosed as
a broken migration. The lock is session-scoped rather than transactional: a
migration with `NO TRANSACTION` (a concurrent index build, once the schema grows
into one) runs outside a transaction and would lose a transactional lock halfway.

**No extensions.** Not a single `CREATE EXTENSION`: an on-prem installation is not
guaranteed a role permitted to do that. `gen_random_uuid()` has been in the core
since version 13, and ULIDs are minted by the backend.

**Domains instead of `CREATE TYPE ... AS ENUM`.** `ALTER TYPE ... ADD VALUE`
cannot be used in the same transaction where the value was added — a data
migration becomes a two-release affair; an enum value cannot be removed at all;
and the ordering an enum brings with it is a trap here — the only significant
ordering in this schema (the phase rank) is not alphabetical and is set
explicitly.

A domain is widened — or narrowed — by dropping its `CHECK` and adding it back,
`NOT VALID`, with the whole list written out: `runtime_phase` in 0006, 0020,
0023 and 0033 (which removes `commit`, `push` and `pr`, after removing them from
every checkpoint),
`created_via` in 0007, 0019, 0029 and 0044, and `agent_type`, which gains `opencode`
in 0022 and `antigravity` in 0039. Their down migrations remove the agent from
`clusters.runtimes` before narrowing back, and leave a run's `agent` alone.

---

## 3. Identifiers, money, time

**A ULID is stored as text, in the form it travels on the wire.** The `ulid`
domain checks the same regex as `components.schemas.ULID` in the OpenAPI. The
`uuid`/`bytea` option saves 10 bytes per row and costs a conversion at four
boundaries — the identifier in a log line, the `AgentRun` object name, the S3
prefix, and `sub` in the JWT. That is exactly where the identifier in the log
stops matching the identifier in the bucket. Crockford base32 sorts
lexicographically by minting time, so index locality is not lost, unlike with
uuidv4.

**`numeric(18,6)` was derived from the contract, not chosen.** The wire pattern
`^-?[0-9]{1,12}(\.[0-9]{1,6})?$` is exactly twelve digits before the point and
six after, that is, precision 18, scale 6. A test checks the derivation, so
widening the pattern without widening the column fails here rather than on the
first bill that does not fit. The schema does not accept a minus sign: a negative
self-declared spend is a broken or hostile pod, and it must fail on write rather
than quietly subtract from somebody else's run inside a `SUM`.

**`timestamptz` everywhere, and every deadline is computed from the server's
clock.** Cluster clocks are not synchronized; no ordering in this schema is built
on a time a cluster sent. The only column holding somebody else's time is called
`run_attempts.cluster_observed_at` — the name was chosen so that a query that
takes it into its head to order by it would look wrong.

---

## 4. Three groups of columns in `runs`, and who writes them

| Group | Columns | Written by | When |
|---|---|---|---|
| admission | `spec`, `prompt`, `prompt_sha256`, `agent`, `model`, `timeout_seconds`, `repo_*`, `model_credential`, `lineage`, `allowed_roles`, `startable_roles`, `readable_runs` | backend | once, at `INSERT` |
| ownership | `cluster_id`, `lease_epoch`, `attempt`, `ack_deadline`, `lease_deadline`, `ack_expiries` | backend | lease, ack, heartbeat, expiry; `ack_expiries` is reset only by an operator's retry |
| observation | `status`, `observed_phase`, the result, the cost | backend, from the controller's reports | ingest |

**Admission is immutable, and a trigger checks it.** `spec` is rendered once and
handed out byte-for-byte on every lease — including a lease after reassignment.
Re-rendering between attempts would silently pick up an edited role, and attempt
2 would stop being a repeat of attempt 1 — exactly the property for which the CRD
makes `spec` immutable with a CEL rule and for which the image is pinned by
digest.

`spec` sits whole in `jsonb` rather than being shredded into columns: it is
already a versioned, additively evolving contract with its own schema and its own
drift test, and shredding it into forty columns would mean a migration for every
new optional field. Only the fields the UI filters and sorts by, and placement
selects by, are duplicated outward; the trigger freezes them together with `spec`,
so they cannot diverge.

**Extra repositories** (0023) are in `spec.extraRepos` only; the `repo_*` columns
describe the working repository. `runtime_phase` gains `clone-extra`, between
`clone` and `inputs`.

**Nothing records what became of a repository** (0033). The entrypoint pushes
nothing and opens no pull request — the agent does either, itself, when its
task calls for it — so there is no result of the entrypoint's to store: 0033
drops `target_branch`, `pr_url`, `pr_number`, `pr_action`, `commit_sha`,
`pushed` and `extra_repo_results` from `runs`, `pr_url` and `pushed` from
`run_analytics`, and the `pr_action` domain; it narrows `runtime_phase`, and
removes `target_branch` and `create_pr` from every stored run template
(`schedules.run`, `deferred_runs.template`, `alert_receivers.run`, `tracker_triggers.run`). `runs.spec`
keeps whatever it was admitted with: `runs_guard` freezes it, and it is read
into a `RenderedRunSpec` that has neither field.

The lease statement issues a run with `spec ? 'extraRepos'` only to a poll that
declared the `extraRepos` feature (`lease.sql`, `$6`); the run otherwise stays
`Queued`. Likewise a run with `spec -> 'runtime' ? 'environments'` only to a
poll that declared `environments` (`$7`).

---

## 5. The epoch rises on the revocation of ownership, not on issuance

Section 12.1 of the architecture showed `status=Leased, epoch++` at the moment of
the lease. That is wrong, and the schema and its queries correct it.

Section 3 of the Cluster API enumerates the events that raise the epoch:
`ackDeadline` expiry, a negative ack, an operator retry, reassignment. All of
them are **revocations of ownership**. Issuing work to a cluster that did not own
it yet revokes nothing.

The difference is not cosmetic. If the epoch rises on issuance, a run returned to
`Queued` sits in the queue with the very epoch the abandoned controller still
holds. A report from it would compare as **equal** and would be applied to a run
it no longer owns — precisely the zombie fencing exists to prevent, in the window
between the return to the queue and the next issuance. The window is longer the
longer no free cluster is available.

Raising it at the moment of revocation leaves no window. As a side effect it
makes the table in section 3 literally true: the first lease issues epoch 1,
because `lease_epoch` starts at one on `INSERT` and `lease.sql` reads it without
touching it.

The reverse asymmetry is in `expire_lease.sql`: there the epoch is **not** raised.
`leaseDeadline` is authoritative for the backend and informative for the
controller — one that has lost connectivity plays the work out and sends its
reports with its own epoch, and the run recovers by itself. Raising the epoch
here would turn a ten-second disconnect into a discarded hour of an agent's work.

---

## 6. `Unknown` is not a phase, and therefore has no rank

`status` and `observed_phase` are different columns, and the split was made for a
single transition: `Unknown → Running`.

`Unknown` means "the backend lost sight of the run". That is a statement about
visibility, not about the progress of the work, and it must be reversible once
the cluster comes back with a matching epoch. If `Unknown` occupied its own rank
in the monotonic sequence, a returning `Running` would either roll the state back
(a lower rank → `PhaseRegression`, and the run is stuck in `Unknown` forever) or
require an exception to the monotonicity rule — and an exception to the
monotonicity rule is precisely the bug that rule prevents.

The solution: `expire_lease` changes `status` and **does not touch**
`observed_phase`. The rank stays 30, a `Running` report from the returning
controller compares as equal and is applied as an idempotent repeat, clearing
`Unknown` along the way.

`observed_rank` is a generated column, a `CASE` over the phase. Generated so that
it cannot drift from `observed_phase`, the way every application-maintained
column drifts eventually. `ELSE 0` mirrors `Phase.Rank()` in `api/run/v1`: a
phase this build does not know about loses every comparison rather than moving
the run backwards. A test executes both copies and compares them.

---

## 7. The attempt key carries the epoch

```
PRIMARY KEY (run_id, lease_epoch, attempt)
```

Not `(run_id, attempt)`, as in the sketch in section 9.1 of the architecture.
`attempt` resets to 1 on every epoch increase, so under the shorter key the
second owner's first attempt collides with the first owner's first — and the row
it collides with is the accounting record of an attempt that has already spent
money.

The idempotency of `/ingest/completion` in section 6 of the Cluster API is
declared on the `(runID, attempt)` pair. After an epoch increase that pair is
ambiguous; the envelope carries the epoch too, and the epoch check happens
earlier in any case, so in practice the sides agree — but the key in the store is
obliged to carry all three.

`runs.cost_usd` is a maintained sum over `run_attempts`, not truth in its own
right. The unit of accounting is the attempt; "charged once" holds because the
row exists at most once per `(run, epoch, attempt)`.

### One live attempt per run, as a constraint

```sql
CREATE UNIQUE INDEX run_attempts_one_live ON run_attempts (run_id)
  WHERE finished_at IS NULL;
```

Preventing two live attempts is a constraint, not a convention. Kubernetes
already contributes `restartPolicy: Never` and `backoffLimit: 0`, so every
attempt is a Job some controller created deliberately — but `backoffLimit`
constrains one Job, not two controllers, and a rule that lives only in a
controller's code is a rule the *second* controller does not know about. A
constraint in the system of record is the only place it cannot be forgotten.

The controller is the monitor in the sense that it is the side that finds out.
The row is opened by the lease and by the first observation of a new attempt, so
a conflict comes back as a refusal it can act on. A conflict means somebody
else's attempt is still open, which is either a zombie controller — answered by
the epoch — or its own duplicate reconcile, which is answered by doing nothing.

This bounds duplicate *attempts*. It does not and cannot bound duplicate
*execution* across a fencing boundary; that is what the epoch is for, and the
honest formulation of section 7 of the architecture still stands: at-least-once
execution with converging side effects.

### Raising the epoch closes the open attempt

Without this the index above is a trap. A controller that vanished mid-run
leaves `finished_at IS NULL` behind, and the cluster the work is reassigned to
can never open its own row — the run becomes permanently unrunnable by the very
mechanism meant to keep it from running twice.

So every event that raises `lease_epoch` — ack expiry, negative ack,
reassignment, operator retry — finishes the outstanding attempt. It is a
trigger, `runs_close_attempt`, rather than a line in each of those statements,
for the same reason the rule above is a constraint: there are four call sites
today and the fifth is the one that forgets.

The accounting record survives, which is the point of keeping the epoch in the
attempt key: what is released is the claim, not the history of what was spent.
`failure_class` becomes `infra` because the attempt was ended by the platform's
fence rather than by anything the agent or the user did, and the reason names
the fence so that "why does this attempt say Failed when the run succeeded on
the next cluster" has an answer in the row itself.

### `completed_phases`: the checkpoint, as a column

`run_attempts.completed_phases` is `runtime_phase[]` and holds the entrypoint
phases an attempt got through. It is what used to be `runs/{id}/state.json`.

It moved here because it is a fact about the run's progress, and the run's
progress already lives in this schema — `observed_phase`, `observed_rank`, the
`phase` column beside it. Keeping a second copy in an object store meant two
writers for one piece of state, the thing D2 rejects for workflows, and it put
that store on the critical path of *starting* an attempt rather than finishing
one.

Two properties fall out that the object never had. The checkpoint survives the
pod's prefix being unreadable, because it never lived there. And it is visible:
`SELECT completed_phases FROM run_attempts` answers "how far did this get before
it died", which previously required fetching an object out of a bucket.

It is **unioned on write, never replaced**. Reports arrive reordered, and a
heartbeat carrying an earlier snapshot must not shorten a list the ingest path
already grew — which would hand the next attempt a checkpoint saying the model
had not run when it had. The read that assembles a lease's `completedPhases`
unions across every attempt of the current epoch, because that is what makes a
retry cheap: attempt 2 skips the model precisely because attempt 1 ran it.

---

## 8. What the schema guarantees structurally, and what stays in Go

The `runs_guard` trigger holds **assertions, not logic**. It fixes nothing and
fills in nothing except `updated_at`. It rejects writes that no correct path
produces:

| Rule | Line of the contract |
|---|---|
| `spec`, the prompt and the admission fields are immutable | CRD, section 4 |
| `lease_epoch` does not decrease | Cluster API, section 3 |
| `attempt` does not decrease within an epoch | Cluster API, section 3 |
| a terminal status changes only when the epoch or the attempt grows | Cluster API, section 5 |

Columns written once by `InsertRun` have triggers of their own rather than a
clause in `runs_guard`: `lineage` (`runs_lineage_guard`, 0018), `allowed_roles`
(`runs_allowed_roles_guard`, 0028), `readable_runs` (`runs_readable_runs_guard`,
0041) and `startable_roles` (`runs_startable_roles_guard`, 0042). Each refuses any
change; see section 11.

The last rule is a precise retelling of two rows of the report application table:
"attempt greater than current → accept, reset phaseRank" and "attempt equal,
rank 40, a different terminal phase → the first one won". Without it a defect in
the ordering produces a run whose cost and result belong to somebody else — and it gets
noticed a week later.

**The decision table in section 5 stays in Go.** It is domain logic: it decides
what a run means, and it is what the ingest path and the heartbeat path are
obliged to share. A stored procedure would put the domain into the schema and
make every refinement of the rule a migration. The database gives something else:
a row lock (`db/queries/lock_run.sql`) that makes read-decide-write atomic, and a
trigger that rejects what the rule should not produce. There is no contention on
that lock — a run is owned by one cluster at a time; it orders the low-latency
ingest against a heartbeat carrying the same observation.

`audit_log` is immutable, through a trigger on `UPDATE`. `DELETE` is left open:
retention is a real operation with a boundary set by the chart, and an audit
record that can be edited in place is not an audit record.

**`audit_log` is partitioned by month** (0030), and its retention drops months,
never rows. Every admitted run, fired alert and deleted run appends a record, so
it is the one table that grows for as long as the installation runs; a `DELETE`
would leave it at its peak size for the reasons run notes give (below). The
partitions are `RANGE` on `at`, one UTC month each, named `audit_log_YYYYMM`.
The migration made the table as it was into one partition,
`audit_log_until_YYYYMM`, holding everything before the first day of that month:
it was attached under a validated `CHECK` implying its bound, so no record was
copied and no index built. The parent has no primary key, because one would have
to include `at`; each partition has its own on `id`, and nothing needs `id`
unique across months. The `UPDATE` trigger is on the parent and is cloned into
every partition.

The backend's audit maintenance ([backend/store/auditlog.go](../../backend/store/auditlog.go))
creates the current month and the two after it, once at startup in every mode and
every `HALIPHRON_REAP_INTERVAL` where the Cluster API runs, standalone and then
`ATTACH`ed under the advisory lock `auditPartitionKey`. A record is appended inside
the transaction it records, run admission's among them, so a month that does not
exist fails that transaction; there is no default partition to catch it, because
a row in one would stop the month it belongs to from being attached later. With
`HALIPHRON_AUDIT_RETENTION` set, a partition whose whole range is older than it is
dropped, with `lock_timeout` 2 s: a drop takes `ACCESS EXCLUSIVE` on `audit_log`
and every later append waits behind it, so one that cannot have its lock is left
for the next pass. The same transaction appends an `audit_log.partition_dropped`
record naming the partition and how many records went with it. Zero, the default,
keeps every record. A record therefore goes between the retention and one month
after it.

**Deleting a run** is done only by
[backend/store/deletion.go](../../backend/store/deletion.go), and only for a
run whose `status` is terminal. The condition is part of the `DELETE`
statement, so a retry that has already requeued the run wins. Everything keyed
by the run cascades: `run_attempts`, `run_cluster_exclusions`, the per-run
`api_tokens` row, the `idempotency_keys` row, the `chat_triggers` row that
links it, its `run_inputs`, its `resource_locks` and the `deferred_runs` it
saved. Its notes go through the trigger `runs_delete_notes` (Run notes, below).
A child run's `parent_run_id` is set to NULL, and so is every other reference
that only names the run: `schedules.last_run_id`, `alert_receivers.last_run_id`,
`tracker_triggers.last_run_id`, and `run_id` in `deferred_runs`,
`alert_fingerprints`, `alert_deliveries` and `tracker_deliveries`.
`runs_guard` allows the first because the parent link is not part of
the admission group. `audit_log` has no foreign key, so it keeps the run's
history. The same transaction appends a `run.deleted` record with the final
status and cost; an operator's delete (`DeleteRun`) also removes the run's
`run_analytics` row there, and retention does not. Retention selects on `finished_at`, oldest first, in batches
with `SKIP LOCKED`, so a run held under `lock_run.sql` is skipped until the
next pass. The run's objects are removed after the row is gone, never before.

**Failed runs have a retention of their own** (0012). `run_retention` holds one
row per tenant, `failed_seconds`, saved from the UI; no row means the backend's
default of three days, and `0` keeps failed runs forever. The same batched
`DELETE`, restricted to `status = 'Failed'`, runs on the same pass as the
general retention and is audited with reason `failed_retention`. The row is read
again on every pass, so a save on one replica is applied by whichever replica
runs the next one. A save appends a `run_retention.saved` audit record in its
own transaction.

**Deleting a cluster** is done only by `DeleteCluster` in
[backend/store/clusters.go](../../backend/store/clusters.go), and only for a
cluster whose `status` is `Revoked` and that no `runs` row and no
`run_attempts` row references. The conditions are part of the `DELETE`
statement. The `RESTRICT` foreign keys from `runs` and `run_attempts` still
stand behind them: an attempt written concurrently fails the statement, and
that failure gets the same answer. `run_cluster_exclusions` cascades. The
`cluster_bootstrap_tokens` row is kept, because it is the registration record
of every cluster it admitted. The same transaction appends a
`cluster.deleted` record with the name, the revocation reason and the
bootstrap token.

**What runs a cluster's agents is recorded, not acted on** (0017).
`clusters.runtime_kind` is `kubernetes` or `docker` (a `CHECK`, default
`kubernetes`, so every row from before the column and every registration
that names no kind is a Kubernetes cluster), and `clusters.docker_version` is
the Docker host's engine version, stored as `k8s_version` is: nullable, set at
registration and overwritten by a heartbeat's facts. Both are written only by
`Register` and `RecordHeartbeat` in
[backend/store/clusters.go](../../backend/store/clusters.go). No placement,
lease, expiry or report statement reads them, and no contract query changed.
For a Docker host `agent_namespace` holds the agents network name, and its
`NOT NULL` stands.

**What a cluster can mount is placed by** (0024). `clusters.environments` is
`text[] NOT NULL DEFAULT '{}'`: the environment names the controller last
reported. Written only by `RecordHeartbeat`, with `COALESCE($11, environments)`
— a heartbeat without the field leaves it alone, and `{}` clears it. Placement
(`pickCluster`) reads it with `environments @> needed`, where `needed` is taken
from the run's own `spec -> 'runtime' -> 'environments'` — not a column, the
spec is the one place the run's needs are written — or, at admission, before the
row exists, from the rendered spec. A cluster that never reported any holds
`{}`, which contains nothing, so it is never handed a run that needs one.

---

## 9. The contract queries

The four queries are not ordinary data access but the shape that sections 4 and 5
of the Cluster API describe. They live in [db/queries](../../db/queries) next to
the schema they depend on, and the backend and the contract tests execute **the
same text**: a test that retypes the lease query is checking its own copy.

| Query | What in it is contract |
|---|---|
| `lease.sql` | `FOR UPDATE SKIP LOCKED`; the ordering matches the index; the epoch is read, not raised; cancelled runs are not handed out; a run that needs `extraRepos` or `environments` goes only to a poll that declared the feature |
| `expire_ack.sql` | `→ Queued`, epoch +1 **in the same statement**, the assignment is preserved; `ack_expiries` +1, and the expiry that reaches the ceiling (`$1`) goes `→ Failed` (`AckTimeoutExhausted`, class `infra`) instead |
| `expire_lease.sql` | `→ Unknown`, the epoch is untouched, `observed_phase` is untouched |
| `lock_run.sql` | the single entry point of all three report application paths |

`SKIP LOCKED` is not an optimization. Two simultaneous polls are not a rare race:
a controller reconnects before the previous long poll has unwound, and a
controller rollout gives two replicas asking at the same moment. Without
`SKIP LOCKED` one blocks until the other commits and then receives the same run.

---

## 10. Indexes: all partial, and for one and the same reason

| Index | Path |
|---|---|
| `runs_lease_queue (cluster_id, priority DESC, created_at) WHERE status='Queued'` | leasing |
| `runs_needs_placement (created_at) WHERE status='Queued' AND cluster_id IS NULL` | cluster assignment |
| `runs_ack_expiry (ack_deadline) WHERE status='Leased'` | scanner 1 |
| `runs_lease_expiry (lease_deadline) WHERE status IN ('Dispatched','Starting','Running')` | scanner 2 |
| `runs_active_by_cluster (cluster_id) WHERE status IN (…non-terminal…)` | heartbeat reconciliation |
| `runs_cancel_pending (cluster_id) WHERE cancel_requested_at IS NOT NULL AND …` | cancellation delivery |
| `runs_tree ((lineage[1])) WHERE cardinality(lineage) > 0` | the runs of a tree, by its root |

What is selective in each of these paths is the status, which almost every row
left long ago. A year of operation means millions of terminal rows; the queue and
the two scanners look at dozens. The composite `runs(status, ack_deadline)` from
the architecture sketch indexes those millions too.

There are two deadlines, so there are two indexes: their consequences are
opposite — one expiry returns the run to the queue, the other deliberately does
not — so they will never become a single query.

**There are no indexes on `clusters` at all**, apart from the keys. The table
holds dozens of rows, and `free_slots` and `last_heartbeat_at` are rewritten by
every heartbeat, once every ten seconds per cluster. An index on a column written
that often costs more than the scan it saves, and it would also break the HOT
update.

---

## 11. Secrets, tokens, idempotency

**Secrets come in two modes behind the `SecretResolver` port.** `managed`: the
value is encrypted by the application under the row's DEK, the DEK is stored
wrapped under a KEK that lives in an env var, a file or a KMS and **never appears
in the database**. The property being bought is narrow and worth naming plainly:
a database dump is not a credential leak. `referenced`: the value lives in the
customer's Vault or External Secrets, the database holds only a reference, and
the backend never sees the value. **`referenced` is not yet implemented past
storage:** a reference can be written and listed, but no resolver for it exists,
and `ResolveSecret` answers `ErrSecretNotManaged` for it before it looks for a KEK
(`backend/store/secrets.go`). A lease therefore cannot carry a referenced model
key or git token, and a role's `secretEnv` naming one is left out of the agent's
environment. The mutual exclusivity and the completeness of
each mode are `CHECK`s, because a half-filled managed secret is a failure in the
pod at the `auth` phase, five minutes and one image pull after the mistake.

**There is not a single credential granting access INTO a cluster.** `clusters`
holds the public half of a pair the controller generated for itself, and the
`key_id` used to find the row when verifying a JWT. There is no private key and
there never will be — ADR 1 rests on that. Revocation is a status change and
takes effect within the token's lifetime (≤ 5 minutes); no revocation list is
needed.

The uniqueness of `(bootstrap_token_id, public_key)` is the idempotency of
`/register` exactly as section 6 of the Cluster API defines it. Without it a
controller that received a `clusterID` and crashed before writing it into its
Secret is incurable: the token is spent and there is no identity.

**Tokens are stored as digests only.** The `run-mcp` class is the one that makes
child runs accountable: the token carries a `run_id` and dies with the run, so a
`run_agent` arriving from inside an agent is bound to its parent, checked against
the depth limit and charged to the right budget. A global token makes all three
impossible at once.

**"Dies with the run" allows for the controller's own retry.** A run whose last
attempt its controller may still retry (`run_may_be_retried`) keeps its `run-mcp` token
for fifteen minutes after its `finished_at`, by the same condition as its git
tokens (`runOver` in `backend/store/gittokens.go`): the next attempt runs under
the same epoch with the Secret the lease wrote, the token in it included.
`RevokeOverRunTokens` reads the run's current state on every terminal
observation and completion, so a late report about attempt 1 does not end the
token attempt 2 is using, and the sweep calls it for the retry that never comes.
Any other end revokes at once, and so do a cancellation, an expired ack and an
operator's retry, whose next lease mints a new token.

**Ended per-run tokens have a retention** (0014). Revoking a `run-mcp` token
when its run ends leaves the row, so a kept run would keep a dead token for
ever. `token_retention` holds one row per tenant, `run_token_seconds`, saved
from the UI; no row means the backend's default of two weeks, and `0` keeps
them forever. On the same pass as run retention, a batched `DELETE` removes
`run-mcp` rows created before the cutoff whose `revoked_at` is set or whose
`expires_at` has passed; the partial index `api_tokens_run_created` serves it.
`user` and `service` rows are never selected. The deletion is not audited per
row; a save appends a `token_retention.saved` audit record in its own
transaction.

**A run's limits are data too** (0023). `run_limits` holds one row per tenant,
`max_repos_per_run` (1–32, a `CHECK`; 32 is the CRD's ceiling on
`spec.extraRepos` plus the working repository), saved from the UI's Settings page
and nowhere else; no row means the backend's default of ten. Admission reads the
row by primary key for every request that names extra repositories, with no
cache, so a value saved on one replica applies to the next admission on all of
them. A lower limit does not touch runs already admitted: their spec is frozen.
A save appends a `run_limits.saved` audit record in its own transaction.

**The list of allowed repositories is data too** (0036). `repository_policy` holds
one row per tenant: `enabled` and `allowed`, the entries as
`run.AllowedRepoEntry` returns them (`host/path`, case-folded, no scheme), saved
by an admin from the UI's Settings page or `PUT /api/v1/repository-policy` and
nowhere else. No row is the list off. Two `CHECK`s are the last word on its
shape: a list that is on has an entry, and no list has more than 1000. A save
appends `repository_policy.saved`, with the list before and after, in its own
transaction. The row is read with no cache in three places, all in
`backend/app`:

- admission (`prepare`), for every request that names a repository, after the
  spec is rendered: each of the spec's repositories must be under an entry, or
  the request is refused on the field that named it;
- every poll that leases, before `Lease` takes any row: a run of the batch that
  names a repository the list no longer allows is failed by `FailLeasedRun`
  with `status_reason` `RepositoryNotAllowed`, before any token is minted for
  it. That is what holds the list against a run queued before it was narrowed,
  and against a retry, which is not an admission;
- a GitHub App token's refresh, which mints only for the token's repositories
  the list still allows, and for none if it allows none.

A list that cannot be read is never read as off: admission fails, and the poll
leases nothing.

**Run analytics outlive their run** (0026). `run_analytics` holds one row per
ended run, copied from `runs` about once a minute and again whenever
`runs.updated_at` differs from the copy. The rules:

- The copying is separate from the report path. Its failure never affects a run.
- There is no foreign key to `runs`. Retention leaves the row; `DeleteRun`, the
  operator's delete, removes it in the same transaction. The copy locks its runs
  `FOR KEY SHARE`, so a deleted run's row cannot reappear.
- The table is partitioned by the run's `created_at`, one UTC week each. Space is
  freed only by dropping a week, under `analyticsPartitionKey` with
  `lock_timeout`, and `analytics_state.dropped_before` moves in the same
  transaction so that the week is not copied back.
- `analytics_settings` holds the retention (default 180 days) and the size limit
  (default 20 GiB). A save appends `analytics_settings.saved` to the audit log.
- `analytics_totals` and `analytics_durations` are the Prometheus counters and
  only grow. `run_attempts.metered_at` is set in the statement that adds the
  attempt to them, so each attempt is counted once across replicas.

`runs.num_turns` is the sum over the run's attempts, like its tokens and cost.

`api_tokens.last_used_at` is written on authentication, which means every read of
this table is potentially a write. Update it no more than once a minute
(`WHERE last_used_at IS NULL OR last_used_at < now() - interval '1 minute'`): the
column exists so an operator can spot an unused token, and minute resolution
answers that question exactly as well as microsecond resolution. Nothing indexed
changes in the process, so the update stays HOT.

**The first row in `api_tokens` cannot come from the API.** Every endpoint needs
a bearer token and `POST /tokens` is admin-scoped, so a fresh installation has
no way in. The control-plane chart generates a token into a Secret and the
backend writes it at startup: `kind = 'user'`, `name = 'bootstrap'`,
`scopes = {admin}`, `created_by = 'bootstrap'`.

The write is keyed on `token_sha256`, never on the name, and that is the whole
of its semantics. A row that already exists is left exactly as it is — including
when it is revoked or expired, which is the case worth stating: an operator who
revoked the bootstrap credential did so because a real one now exists, and a
startup path that reinstated it would be a back door that reopens on every node
drain. Installing a replacement is therefore a *different token*, which is a
different digest and a new row, and the spent one stays spent. Nothing in this
schema makes `name = 'bootstrap'` unique, and nothing should: the spent rows are
the record of which credentials an installation has been through.

**A token may be limited to roles, and a run records the limit it was admitted
under** (0028). `api_tokens.allowed_roles` is NULL for every role, and
otherwise a non-empty list of role names (`api_tokens_allowed_roles_nonempty`).
A token carrying `admin` is never limited (`api_tokens_admin_unlimited`): admin
writes roles, so it could lift its own limit. A limited token reaches only the
runs whose `role_name` is in its list. It never reaches a run with no role.
Which reads and verbs that applies to is `app`'s, in `backend/app/access.go`,
and is listed in the REST reference.

The limit is the only thing about a token that changes after it is issued.
`SetTokenRoles` changes it and writes the `token.roles_changed` audit record in
the same transaction. A `run-mcp` row stores no limit of its own and cannot be
changed.

**Only `admin` writes a role through the API.** `roles:read` is a value of
`api_tokens.scopes` and reaches the roles of the token's limit. `roles:write`
(0.8.2) is no longer one: 0034 turned it into `roles:read` on every token. Every
save and deletion writes its audit record (`role.saved`, `role.deleted`) in the
same transaction, with the role's name and revision and never its spec.

**A role has a revision, and a manifest records the one it agreed with** (0035).
`roles.revision` comes from one sequence for the whole table and is raised by the
trigger `roles_revision` when the spec or `deleted_at` changes, whichever
statement writes; saving an equal spec does not move it. It is never repeated,
not even by a role deleted and created again, so two equal revisions are one
state. `manifest_cluster_id` is the cluster whose `AgentRole` manifest describes
the role, and `manifest_revision` the revision the two last agreed on:
`revision <> manifest_revision` is "changed through the API since". Only
`ApplyRoleManifest` and `WithdrawRoleManifest` (`backend/store/rolemanifests.go`)
set them, each fenced on the revision the decision was made against
(`ErrRoleChanged` decides again).

**At most one cluster writes roles from manifests, and an admin names it.**
`clusters.role_source` is held to one row by `clusters_one_role_source`, is never
true for a Docker host or a revoked cluster, and is never set from anything a
controller says. Both manifest writes read it under `FOR SHARE` in their own
transaction, which `SetRoleSource` and `RevokeCluster` wait for: a cluster turned
off writes nothing afterwards. Turning it off clears `manifest_cluster_id` and
`manifest_revision` and leaves the roles.

`runs.allowed_roles` is the limit of the caller that admitted the run, and it is
what the run's own `run-mcp` token is held to. Like `lineage`, it is written
only by `InsertRun`, in the insert statement itself. A root run takes it from
the request. A child takes it from the parent's row, whatever the request
carries. A chain of agent-started runs can therefore never widen the limit of
the token that started its root. The trigger `runs_allowed_roles_guard` refuses
any later change. The column has no backfill: a run admitted before 0028 is
NULL, which is the limit it was admitted under.

**`runs.startable_roles` is the roles a run may start others under** (0042). NULL is
any, and an empty list is none, so unlike `allowed_roles` it may be empty, and a
reader must not take one for the other. `InsertRun` writes it, in the insert
statement: the role's `canStart` when it has one, a wider one than the parent's
included, and otherwise the parent's value from the parent's row. A role without a
list is therefore no way round the list of the run that started it. It is recorded
rather than looked up along `lineage`, because retention deletes an ancestor while
its descendants run. `app` checks a child against its parent's row before it looks
the role up, and does not check a deferred row's fire, which is its parent going on
under the same role. A run admitted before 0042 is NULL.

`schedules.allowed_roles` is the limit of whoever last saved the schedule. A
fire has no caller and is admitted under it. "Run now" is admitted under the
caller's limit.

The lists hold role names, not identifiers, as `runs.role_name` does. A role
deleted and created again under the same name is the same role to a token.

**`idempotency_keys` carries a digest of the body.** The same key with a
different body is a client defect, and answering with the first `run_id` would
return the result of work nobody ordered. That is a 422, and it is told apart by
this column.

**`chat_triggers` is the chat bot's claim and the reply it owes.** Every API
replica holds its own connection to the chat server as the bot, so every message
arrives once per replica — and with the outgoing-webhook transport switched on
beside the socket, once more through the webhook. The first statement executed about a message is an
`INSERT … ON CONFLICT DO NOTHING` keyed by `(tenant_id, platform, message_id)`,
and the replica that loses it does nothing more: no thread fetch, no admission,
no reply. `idempotency_keys` does not do this job. It expires after a day, a
failed request releases its key, and it has no reply state.

A claimed row has exactly one of two answers, enforced by a `CHECK`:

- `run_id` — written by `UPDATE … WHERE run_id IS NULL AND refusal IS NULL`
  inside the transaction that inserts the run. If that update touches no row,
  the run is rolled back. A run committed without its link would be a run
  nobody is ever told about.
- `refusal` — the text to post instead, under the same condition.

A row with neither once `next_attempt_at` has passed is an orphan: its handler
died between the claim and the answer. The claim sets `next_attempt_at` to five
minutes ahead, past the handler's own one-minute deadline. The reply loop
converts the orphan into a refusal, "mention me again", and uses the same
condition to do it. A slow admission and the loop therefore cannot both answer.

The reply loop leases rows rather than locking them. It moves
`next_attempt_at` forward under `FOR UPDATE … SKIP LOCKED` and posts outside
any transaction, so no row lock is held across a call to the chat server.
It selects only refusals, orphans and runs in a terminal status, which means
a long run costs the loop nothing per tick. Delivery is at-least-once: a
crash between a successful post and `replied_at` posts the reply again.
`replied_at` and `abandoned_at` exclude each other.

`run_id` is unique when set and cascades on delete: a deleted run takes the
reply it owed with it, retention included. Rows without a run are purged by the
reaper 30 days after they were claimed, once answered.

`created_via` gains `mattermost`. The domain is widened the way `runtime_phase`
is in 0006: the constraint is dropped and re-added with the whole list written
out.

**The reply is the agent's answer and nothing else** (0013). The bot reacts to
the message when the run is admitted and, apart from the progress an agent
reports (below), posts nothing else until a run ends.
Then the reply loop posts the run's summary, the agent's final answer, as it
was written: no run identifier, status, cost or link. A run that did not reach
`Succeeded`, one whose report never arrived, and one whose summary is empty or
is the entrypoint's no-answer stub (`runv1.IsNoAnswerSummary`) get one plain
sentence instead. Whatever a failed run wrote before it stopped is not the
answer it was on its way to, and exit code 0 is all `Succeeded` means. A
cancelled run is told as cancelled. **A run that started a run of its own
posts only what it said**: the reply loop selects, with each row, whether any
run names its run as `parent_run_id`. Such a run's answer, the classificator's
sentence saying who takes the request, is posted like any other, except that
every run identifier in it is taken out first (`routingLine`): the prompt asks
for none and a small model appends one anyway. Its child's answer follows from
the child's own follow-up row. When it has no
answer, or did not succeed, the row is marked replied with no `reply_post_id`
rather than given the no-answer sentence: the person is still owed an answer,
and the child gives it. Agents never post in chat, so nothing in the thread is
read to decide.
0009's `reply_policy` column, on both `chat_triggers` and `chat_integrations`,
is dropped with the choice it carried, and so is `chat_integrations.run_url`.

**A child of a chat run owes the same person a reply, through a follow-up
row.** When `InsertRun` inserts a run with a parent, it inserts — in the same
transaction, for the same reason the claim is linked there — a row copying the
parent's row: platform, channel, thread, sender (`user_id`, `username`,
`user_full_name`, `user_email`), `channel_name` and `channel_type`. Its `message_id` is `run:` and the child's
identifier, which is not a chat message and is never claimed;
`origin_message_id` is the message the whole tree answers; `run_id` is the
child. A parent with no row gives its child none, and a grandchild inherits
through its parent's follow-up by the same statement. A follow-up is due at once
and selected only when its run ends, like any row with a run. Admission reads
the same row to prepend the chat header to a child's prompt. The header names
the platform, the channel and the sender, and carries no identifiers: what ties
the child to the thread is this row, not anything the agent repeats back. A follow-up is never written from anywhere but
`InsertRun`: a child committed without one is a child whose failure nobody is
told about.

**A run's progress is the one thing the bot posts before the run ends**
(0037), and only if the agent reports it. `run_progress` holds the latest line a
run reported with `report_progress`, one row per run, overwritten; `seq` counts
its reports. It is written only under the identity of the per-run token, only
while the run is not terminal and its role has `reportProgress` on, and cascades
with the run. A reader of the run gets it from every read of the run.

The line does not pass through the pod's redactor, so it is masked before it is
stored. `run_secret_marks` holds, for every secret value handed to the run — at
a lease and at a git token's refresh, each before the value leaves the backend —
its length and an HMAC of it, keyed from the KEK and bound to the run. No value
is stored. A line whose run has no marks, or marks made under another KEK, is
refused rather than stored unmasked.

For a run with a `chat_triggers` row the reply loop shows the line in the
thread, in one post: the first report creates it (`progress_post_id`) and the
later ones edit it. A row is selected when its run is still working, its thread
is known and `run_progress.seq` is above `progress_seq`, the last report shown.
`next_progress_at` is both the loop's lease and the pause between two edits, 15
seconds, so several reports in that time are shown as the latest one. This is
separate from the reply's own columns, so a status post that fails never counts
against the reply's attempts. A refused edit, which usually means that the post
was deleted, forgets the post; only a new report makes another. A child run has
a row of its own and so a status post of its own. The post stays in the thread
after the answer, and prompts built from the thread leave it out.

`channel_name` and `channel_type` are what a prompt says about where a message
came from, kept so a child run can be told the same. `user_full_name` and
`user_email` (0027) are, likewise, the sender's profile name and email address
as the prompt states them, at most 256 characters each and empty when the
platform has none or hides them; a row from before 0027 has them empty.

**`chat_integrations` is the bot's configuration when an operator keeps it in
the UI** (0009), one row per platform. It holds no credential: the bot's token
and the outgoing-webhook tokens are managed secrets under fixed names,
`mattermost-bot-token` and `mattermost-webhook-token`, encrypted like every
other. The environment wins when it names a server, so there is never a
question of which of two sources is in force. `updated_at` is the version every
API replica polls, every 15 seconds, to notice a change. It is written by the
statement that saves the row, never by a trigger, so a save that changes
nothing is still a restart an operator can ask for. The credentials are written
before the row, so a replica that sees the version move finds the credentials
it is about to read.

**Slack is the second platform** (0011). `chat_triggers.platform` and
`chat_integrations.platform` accept `slack` beside `mattermost`; nothing else
about either table changes, and `created_via` has accepted `slack` since 0001.
A Slack message is identified by its channel and its timestamp together, so the
adapter writes `message_id` and `thread_id` as `<channel>:<ts>`, within the
existing 64-character bound. Slack's credentials are the managed secrets
`slack-bot-token` (`xoxb-`, every read and post) and `slack-app-token` (`xapp-`,
which only opens the Socket Mode connection). The down migration deletes Slack's
rows before narrowing the constraints back.

**Telegram is the third platform** (0029). `chat_triggers.platform`,
`chat_integrations.platform` and `created_via` accept `telegram`.
`chat_integrations.transport` gains `polling`, Telegram's only transport and no
other platform's: Telegram hands a bot's updates to one consumer, so one API
replica at a time long-polls, chosen by a session-level advisory lock
(`TryHoldSessionLock`) that ends with the replica's database session. Nothing
rests on there being one poller: an update is confirmed only after its batch is
journalled and handled, and a redelivery is a second claim of the same message,
which loses. A Telegram message is numbered within its chat, so `message_id` is
`<chat_id>:<message_id>`; `thread_id` is either a reply chain's root, in the same
form, or a forum topic, `<chat_id>:t<message_thread_id>`. The credential is the
managed secret `telegram-bot-token`.

`chat_integrations.allowed_chats` (0029) is the channels an integration acts in,
as the platform identifies them; empty is every channel the bot is in, which is
what Mattermost and Slack have always done. A Telegram bot can be messaged by
anyone, so an enabled Telegram integration needs at least one entry, each a
whole number. The rule is `app.Chat.Allows`: a message from any other channel is
ignored without an answer and is not journalled.

**`chat_journal` is what a bot without a history API was shown** (0029).
Telegram's Bot API cannot read a chat back, and the rules read the thread of
every message they act on, so the adapter records each message from an allowed
chat, each edit (which replaces the text and never the thread), and each post
of its own, and reads threads (`ChatJournalThread`) and a channel's recent roots
(`ChatJournalRoots`) from it. Its text is what people wrote and is never logged.
Rows are deleted 14 days after they were recorded, by the polling replica, with
batched `DELETE`s: the table is a steady flow, and the space the deletes free is
reused by the next inserts.

**A thread keeps listening for a while** (0016). In a channel, a message that
does not name the bot is still a request when it is a person's reply in a
thread that is listening. A thread is listening for a sender while two things
hold. First, some row of `chat_triggers` with its `thread_id` was claimed, or
replied to, within `chat_integrations.thread_window_minutes` (default 240, `0`
never), measured from the later of `claimed_at` and `replied_at`. Second, every
row in the thread carries the sender's `user_id`. That is one read over the
`chat_triggers_thread` index (`ChatThreadListening`), done on every replica
before the claim. It is only the first filter. The table holds only the
messages that were requests, so a second person who never named the bot cannot
be seen in it. After winning the claim, the handler reads the thread from the
chat server, and the message stands only if no human but the sender posted in
it, root included, up to the message. Posts by bots, incoming webhooks and the
server do not count. A message naming anyone else is never taken this way.
When the thread says no, or cannot be read, the handler deletes its own claim
(`ReleaseChatTrigger`), which is conditional on the row having no answer, run or
refusal. That is the one statement that removes an unanswered claim. Without
it, the reply loop would take the claim for an orphan and post "mention me
again" under a message that asked for nothing. Nothing is subscribed or
expired: whether a thread listens is computed from rows that exist anyway.

**A default role is seeded once.** The `classificator` role is inserted at
startup by `INSERT … WHERE NOT EXISTS` over any row of that name, deleted ones
included. A default an operator edits keeps the edits, one an operator deletes
stays deleted across restarts, and one statement does the check and the insert,
so replicas starting together seed it once.

### Schedules

**A schedule is a run template, a cron expression and an IANA timezone**
(0010). `run` is the template in the public API's own snake_case request shape,
checked against admission's rules when the schedule is saved, so a schedule that
saves is one whose fires admit. The backend fires it; there is no schedule
custom resource (architecture ADR 2).

**`next_run_at` is the fence, and it is advanced only inside `InsertRun`.** A
fire reads a due schedule (`enabled AND next_run_at <= now`, no lock), and
admits its run with the `next_run_at` and `revision` it read. In the run's own
transaction, before the run row is written, `linkScheduleFire` runs

```sql
UPDATE schedules SET next_run_at = $next, last_fired_at = $at, last_outcome = 'submitted', …
WHERE id = $id AND enabled AND next_run_at = $expected AND revision = $revision
```

and a statement that changes no row rolls the whole insert back with
`ErrScheduleSettled`. That is what makes N replicas safe with no leader: two
replicas due on one slot admit one run between them. `revision` is raised by
every edit, so a fire computed from a schedule that has since been edited loses
to the edit even when the edit kept the slot. The UPDATE takes the schedule's
row lock, so a concurrent `DELETE` waits for the fire and then clears the new
run's `schedule_id` rather than failing the insert. `last_run_id` is written by a
second statement in the same transaction, once the run exists for its foreign
key. A fire that admits nothing — skipped by the policy, missed past the
deadline, refused by admission — advances by the same fenced statement
(`AdvanceSchedule`). Never write `next_run_at` from another path: a run
committed without its advance is a slot the next replica fires again.

**`next_run_at` is NULL exactly when the schedule is disabled**, and a CHECK
says so. It is stored in whole seconds, UTC, because the fence compares it for
equality.

**`runs.schedule_id`** links a run to the schedule that fired it, or that an
operator ran now. It is not part of the admission group and `runs_guard` does
not freeze it, which is what lets `ON DELETE SET NULL` clear it on a terminal
run when the schedule is deleted. `schedules.last_run_id` is `ON DELETE SET
NULL` for the same reason in the other direction: run retention deletes runs.
The partial index `runs_schedule` serves the Forbid and Replace policies and
the UI's list of a schedule's runs.

### Alert receivers

**An alert receiver is a run template, a throttle window and the digest of a
credential** (0019). Prometheus Alertmanager delivers its `webhook_config`
notifications to the receiver with that credential as a bearer token, and each
notification is one run, `created_via = 'alertmanager'`, carrying the
notification's firing alerts that no earlier run is still handling. `run` is
the same snake_case template a schedule stores, checked by admission's rules
when the receiver is saved; its prompt is the operator's instruction, and the
alerts are appended to it at admission. The credential (`hla_…`) is minted by
the backend, returned once by create and by rotate-token, and only its sha256
is stored (`alert_receivers_token_key` keeps two receivers from sharing one).

**`alert_fingerprints.suppressed_until` is the throttle's fence, and it is
advanced only inside `InsertRun`.** An alert's identity is Alertmanager's
`fingerprint` (a hash of its full label set). App reads which of a
notification's alerts are suppressed (`suppressed_until > now()`, no lock),
admits a run for the rest, and in the run's own transaction, after the run row
is written, `linkAlertFire` runs

```sql
INSERT INTO alert_fingerprints AS f (receiver_id, fingerprint, alertname, suppressed_until, run_id, …)
SELECT $receiver, fp, an, now() + make_interval(secs => $window), $run, now(), now()
FROM unnest($fingerprints, $alertnames) AS t(fp, an) ORDER BY fp
ON CONFLICT (receiver_id, fingerprint) DO UPDATE SET suppressed_until = EXCLUDED.suppressed_until, …
WHERE f.suppressed_until <= now()
RETURNING f.fingerprint
```

Any fingerprint the statement does not return was claimed by another run since
app read it, and the whole insert rolls back with `AlertSettledError` naming
them; app drops them and admits again with the rest, at most ten times, each
time with strictly fewer alerts. In READ COMMITTED the conflicting statement
waits for the other transaction and re-evaluates the `WHERE` against what it
committed, so N replicas and Alertmanager's HA peers delivering one group admit
one run per alert per window without a leader. Rows are claimed in fingerprint
order, so overlapping deliveries cannot deadlock. `now()` is the transaction's:
the fence compares database times only. A window of 0 writes `suppressed_until
= now()`, which suppresses nothing and keeps the bookkeeping. The same
transaction writes the `alert_deliveries` row and the receiver's `last_*`
columns, so a run never commits without its claim and its record.

**Never write `suppressed_until` from another path.** Two paths delete rows:
the operator's "clear suppression", which can only cause an extra run, and
retention, which deletes rows that stopped suppressing more than seven days
ago. The `suppressed` counter is bookkeeping for the UI, incremented outside
the fence with the rows locked in the same fingerprint order.

**`alert_deliveries` is what arrived and what was done about it**: one row per
notification, with `outcome` `submitted`, `throttled` (every firing alert was
suppressed), `resolved` (no firing alert) or `refused` (admission refused the
template, with the reason). Only a submitted delivery carries a run, and a
CHECK says so. Retention deletes rows older than fourteen days, in batches;
the table's peak size is bounded by the delivery rate, which is why a plain
`DELETE` is the right tool here and not the partition drop run notes need.

**`runs.alert_receiver_id`** links a run to the receiver whose notification
started it. Like `schedule_id` it is not frozen by `runs_guard`, so deleting a
receiver keeps its runs and clears the link; deleting a receiver deletes its
throttle rows and delivery log with it. Every `run_id` column that points at
`runs` from these tables is `ON DELETE SET NULL` and indexed, because run
retention deletes runs in batches. Deleting a run does not lift the
suppression its alerts claimed: the window is a fact about time, not about the
run.

**An alert receiver may answer in a team-chat thread** (0021).
`alert_receivers.chat_platform` and `chat_channel_id` name one channel, both or
neither (`alert_receivers_chat_pair`), and the platform is `mattermost` or
`slack` — 0029 did not widen it to `telegram`; `chat_channel_name` is what the platform
called it when the receiver was saved, for display only. The channel is
checked against the running bot when it is set or changed: the integration is
enabled, the channel exists, and the bot is a member. When a notification is
admitted and the receiver names a channel whose platform's integration is
enabled at that moment, the run owes its answer there, in the thread of the
channel post that announced the same alerts. With the integration off, no reply
is owed and no row is written. The agent never touches the chat: it gets no
chat credential, and the backend posts the reply through `chat_triggers` like
any other.

The reply is a `chat_triggers` row written by `linkChatAlertReply`, right after
`linkAlertFire` inside `InsertRun`'s transaction, so a run never commits without
the reply it owes and a reply is never owed for a run that rolled back. Its
shape: `message_id` `alert:<run id>`, `channel_id` the receiver's, `thread_id`
NULL, `user_id` `alert-receiver:<receiver id>` (never a chat account, so
`ChatThreadListening` never matches it and a person must mention the bot to
continue in the alert's thread), `username` and `channel_name` the receiver's
name and the stored channel name, `run_id` the run, `alert_fingerprints` and
`alert_names` the alerts the run carries (not the throttled ones),
`thread_search_since` / `thread_search_until` admission − 5 minutes / admission +
10 minutes, and `next_search_at` and `next_attempt_at` `now()`.
`thread_id` may be NULL only while `thread_search_until` is set
(`chat_triggers_thread_known`).

The two notifications are matched by Alertmanager's fingerprints, which the
chat notification must print. Each replica's reply loop runs a search pass
before its deliver pass. `DueChatThreadSearches` leases due rows (`thread_id IS
NULL`, not a follow-up, window open, `next_search_at <= now()`) by pushing
`next_search_at` 15 seconds forward, the same leasing idea as
`DueChatReplies`. App reads the channel's root posts since
`thread_search_since` and picks the match: a root post by automation other than
the bot, holding a fingerprint as a whole token, created nearest admission.
`ResolveChatThread` sets `thread_id` and `thread_found_at` with `WHERE thread_id
IS NULL`, and only the replica that changed the row reacts to the post.

`DueChatReplies` holds an alert row, and a follow-up of one, until
`coalesce(thread_id, origin.thread_id)` is known or `thread_search_until` has
passed, where `origin` is the row `origin_message_id` names, and returns the
coalesced thread. A child inserted while the search ran therefore replies in
the thread its origin found, with no second write to its own row.
`linkChatFollowUp` copies the NULL thread, the fingerprints, the names and the
window; follow-ups never search. A row whose window closed with no thread posts
a new root post in the channel, headed by the alert names, and
`MarkChatRootPosted` makes that post the thread of the row and, when it has
none yet, of its origin's row, so the rest of the tree replies under it.


### Tracker triggers

**A tracker trigger is a run template, limits and the digest of a credential**
(0044). An issue tracker's automation rule delivers one issue at a time to
`POST /api/v1/hooks/<kind>/<id>` with that credential (`hlh_…`) as a bearer
token, and a delivery starts at most one run, `created_via = 'jira'`. `kind` is
the tracker; `jira`, Jira Cloud, is the only one. `run` is the same template an
alert receiver stores, checked by admission when it is saved; the issue is
appended to its prompt. The backend never calls the tracker and holds no
credential for it. The body is never stored or logged: it names people.

**An issue has one piece of work at a time, and that is decided only inside
`InsertRun`.** `linkTrackerFire` (`backend/store/trackers.go`) runs before the
run row is written:

1. It takes the trigger's row `FOR NO KEY UPDATE`. Deliveries of one trigger
   queue there, whichever replicas they reached, and each reads what the one
   before it committed. The limits applied are the locked row's.
2. In **one statement**, so in one snapshot, it reads whether this event already
   started a run, whether a run that carries the issue is not settled
   (`settledRun`) or has a deferred run waiting, whether one ended within
   `cooldown_seconds`, and the three counts. Two statements could look for a
   deferred run's run before it was inserted and for its waiting row after it was
   marked, and take the issue for free.
3. The first that holds rolls the insert back: `TrackerSkippedError` for the
   first three, `TrackerLimitError` for a limit.

App then records the delivery as `skipped` or `limited`. Nothing is queued, and
an event that was skipped is not looked at again. The run, its delivery record
and the trigger's `last_*` columns commit together.

**`runs.tracker_trigger_id`, `tracker_issue_key` and `tracker_issue_url` are
written only by `InsertRun`**, from the delivery for a root run and from the
parent's row for a child, in the insert statement itself. That is what makes the
rule about the whole tree: a run that starts another agent and ends has not
finished the issue, and the issue stays busy when that run's row is deleted.
Deleting a trigger clears `tracker_trigger_id` and leaves the issue.
`DeleteTrackerTrigger` clears it itself, before the trigger's row goes: a child
being inserted holds its parent's row and then asks for the trigger's, and the
other order would deadlock with it. An operator's `Retry` is not an admission, so
it can put a second run on a busy issue.

**The limits are counted from `tracker_deliveries`, not from `runs`**: a deleted
run must not give its trigger another. `max_runs_per_hour` and
`max_runs_per_issue_per_day` count `submitted` rows; `max_live_runs` counts the
issues with unfinished work. Retention deletes rows older than fourteen days and
must never go below the day the limits look back. `event_ms` is the tracker's own
time of the event. Jira Cloud repeats a request answered 429 or 503 three times
within about eight seconds, with the same body, so the repeats of an event that
started nothing are one row, and a repeat of one that started a run is skipped.

### Resource locks and deferred runs

**A lock is a registration, not a lock manager** (0015). `resource_locks` holds
a free-form `name` and `description`, written by an agent, and the run that
holds them. Nothing in the schema or the backend compares two locks, refuses
one because of another, or holds a run back because of one. What the store
guarantees is housekeeping and order.

**A lock dies with its run, in the same transaction.** The trigger
`runs_release_locks` (`AFTER UPDATE OF status ON runs`, when the new status is
`Succeeded`, `Failed`, `TimedOut` or `Cancelled`, differs from the old, and the
controller will not retry the run by itself) deletes the run's locks. It is a trigger and not a line next to
`RevokeRunTokens` for the reason `runs_close_attempt` is one: there are several
paths to a terminal status, and the next one is the one that forgets. A
requested cancellation sets `cancel_requested_at`, not the status, and releases
nothing: the pod is alive until the heartbeat delivers the cancel. An operator's
retry releases them too: the run goes back to the queue. A lock belongs to the run, not the epoch: an epoch rise
releases nothing, because the old pod on a partitioned cluster may still be
working. `run_id` cascades on delete.

**A failed attempt the controller will retry is not the end of the run** (0043).
The controller reports it terminal and holds that through the pause before the
next attempt. `run_may_be_retried` is its rule in SQL: `Failed` or `TimedOut` as
the controller observed it, class `infra` or `git`, and an attempt number not
above `spec.retry.maxInfraRetries`. While it holds, and for at most fifteen
minutes after `finished_at` (`LocalRetryGrace`), the run keeps its locks, its
MCP token and its git tokens, and `ResultSettled` is false: no chat reply, no end
of an MCP task or of a wait for the result, no start of a run that waits for it.
The last attempt's failure is the end at once. When the retry never comes, the
sweeper releases the locks and revokes the token.

**Every lock expires.** `expires_at` defaults to `now() + runs.timeout_seconds`
and is never later than that. Every read filters on `expires_at > now()`, so an
expired lock is invisible at once. The sweeper deletes the rows later. Time is
the database's `now()`, never a replica's clock.

**Lock writes serialise on one advisory lock, and that is what makes `earlier`
correct.** `SetLock` (in `backend/store/locks.go`) takes
`pg_advisory_xact_lock(4729105830174629183)`, locks the holder's run row
`FOR SHARE`, deletes the holder's own expired lock of that name, checks the
limit of 8 live locks per run, and runs
`INSERT … ON CONFLICT (run_id, name) DO UPDATE`. The upsert keeps `id`, `seq`
and `acquired_at`, and replaces `description`, `expires_at` and `lease_epoch`.
Then, in the same transaction, it reads every live lock of another run with a
lower `seq`. Without the advisory lock, identity order and commit order can
differ: a lower `seq` can commit after a higher one has already read, and the
two agents each miss the other. With it, for any two locks, the later one's
`earlier` contains the earlier one. Lock writes are rare, so serialising them
costs nothing that can be measured. The `FOR SHARE` makes a terminal status
racing the insert wait for it, so its trigger then deletes the new lock rather
than missing it. An expired lock is deleted before the upsert, not revived:
reviving its old `seq` would put it ahead of locks set while it was invisible,
and their holders never saw it.

**Only the holder removes a lock through an agent's path.** `UnsetLocks` is
`DELETE … WHERE run_id = $holder`, so another run's lock cannot match.
`ForceUnsetLock` is the operator's path (REST, `admin`). The trigger, the expiry
and the sweeper are the only other ways a lock row goes.

**A deferred run is a request waiting for locks, a time, runs (below), or
several of these.**
`deferred_runs.template` is the run request in the public snake_case shape,
like `schedules.run`. It is checked against admission when the row is saved.
`wait_for_locks` holds lock ids, not names, because names are not unique across
runs. A waited id with no live row counts as gone. A CHECK requires at least one
lock, run or `not_before`, and another says `finished_at` is NULL exactly while
the row waits (`waiting` or `waiting_runs`). The row is not a `runs.status`: nothing a cluster could
lease exists until it fires, so no contract changes.

**A deferred row becomes a run only inside `InsertRun`.** A fire reads due rows
(waiting, `not_before` passed or unset, `give_up_at` not yet passed, none of
`wait_for_locks` live, oldest first, no lock) and admits each as a child of
`parent_run_id`. In the run's own transaction, after the run row is written,
`linkDeferredFire` runs

```sql
UPDATE deferred_runs SET state = 'submitted', run_id = $run, finished_at = now()
WHERE id = $id AND state IN ('waiting', 'waiting_runs')
```

and a statement that changes no row rolls the insert back with
`ErrDeferredSettled`. Two replicas firing one row admit one run. A cancel or
an expiry that lands first also wins. Never write `state = 'submitted'` from
another path. Saving a row counts it against the parent's fan-out with the
children already started, under the parent's row lock. `InsertRun` counts again,
for every child, the children and the rows still waiting, without the row it is
the fire of: a place given to a continuation is not taken by a later child.

**A row may wait for runs, and then it is what its parent becomes** (0041).
`wait_for_runs` holds ids of runs the parent started or may read. The fire's
conditions are all in `DueDeferred`:

- the parent has ended. A continuation never runs beside its parent;
- the *work* of every named run is done: the run, and every run reached from it
  through `deferred_runs.parent_run_id → run_id`, has settled, and none of them
  has a row still waiting. Settled is `app.ResultSettled` in SQL (`settledRun`), false while a local retry is pending:
  ended with the report collected, ended without ever having been dispatched, or
  ended five minutes ago. Change the two together;
- or, instead of the second, `give_up_at` has passed. It ends the wait for runs,
  not the wait for the parent, and `ExpireDeferred` ends such a row only while a
  lock it also waits for is live.

Nothing signals the end of a run. The scheduler loop of every replica reads the
state, so there is no event to lose and no order of ending and saving to get
wrong.

**Such a row is stored as `waiting_runs`, and read as `waiting`.** In a rolling
update the previous version fires any row in `waiting` whose locks are gone. No
reader outside the store sees the second name.

**One per parent**, by the partial unique index `deferred_runs_one_continuation`;
`InsertDeferred` refuses the second under the parent's lock. A second attempt of
the parent starts from nothing and defers again, and would otherwise be continued
twice. `RequestCancel` and `Retry` of the parent end the row in their own
transaction. A row waiting only for locks or a time is left alone by both.

**`runs.readable_runs` is what a continuation may read beside its own children.**
`InsertRun` writes it from the runs that were waited for and whatever continued
them, and nothing else does; the trigger `runs_readable_runs_guard` refuses any
change. It grants reading and nothing more.

**Retention keeps what is waited for.** `deleteEndedRuns` skips every run under
the parent of a `waiting_runs` row, the parent, the runs the row names and those
below them, and the `readable_runs` of a run that has not ended. An operator's
`DeleteRun` does not ask: a named run that is gone counts as done, and deleting
the parent deletes the row.

**A schedule sees through a hand-off.** `LiveContinuationsOfSchedule` walks up
from the live runs and waiting rows to the schedule's runs, for deferred rows of
every kind, so `Forbid` skips and `Replace` cancels work a run of the schedule
handed on.

### Cancelling a run tree

**`CancelTree` stops a run, every run below it and every deferred run they left
waiting, in one transaction** (0040). The run named may have ended. Members are
found by `runs.lineage`, never by walking `parent_run_id`, which deleting a run
clears on its children.

**Every run it reaches is marked, ended ones included.** `tree_cancelled_at`,
`tree_cancelled_by` and `tree_cancel_reason` are written only by `CancelTree`
and cleared only by an operator's `Retry`, for the run retried. The mark is not
`cancel_requested_at`: that column says a live run was asked to stop. Beside the
mark, a `Queued` run becomes `Cancelled` at once, any other live run gets
`cancel_requested_at`, waiting deferred rows become `cancelled`, and per-run
tokens are revoked.

**No child outlives it.** `InsertRun` and `InsertDeferred` take the parent's row
lock before anything else and refuse a marked parent with `ErrTreeCancelled`
(`lockParent`). `CancelTree` locks the whole tree `FOR UPDATE` before it marks,
and reads the tree again until a pass finds no run it has not locked: a child
inserted while it waited for the parent's lock is not in the first pass's
snapshot. A child is therefore committed and found, or refused. Never insert a
child or a deferred row without `lockParent`, and never mark after one pass.

**The mark outlives an attempt.** A `Failed` run may be between two attempts of
its controller. The first accepted report of a higher attempt copies the mark
into `cancel_requested_at`, and the `cancel` command follows from there.

**A role limit applies to each run.** A run the caller's limit does not reach is
neither cancelled nor marked, and `RunTree.Partial` reports that something
outside the limit is not over. `run.cancelled` is recorded for each run stopped,
with the tree's top in `tree`, and `run.tree_cancelled` once on the run named.

A transaction that holds many runs can deadlock with the expiry statements,
which update several runs in no fixed order. `CancelTree` then starts again, up
to three times.

### Run notes

**A note is written by a run and read down its lineage** (0018). `run_notes`
holds a key and a value written by a run through MCP. That run reads its own
notes and its ancestors', and on a key present at several levels the nearest
wins. Siblings never see each other's notes, a parent never sees its children's,
and reads are live: a child sees what an ancestor writes after the child was
admitted. Only `put_note` writes a note, under the identity of the per-run token.
No REST, UI or admission path writes one.

**`runs.lineage` is the run's ancestors, root first, written once by
`InsertRun`.** The insert statement itself computes it from the parent row as
`parent.lineage || parent.id`. The trigger `runs_lineage_guard` refuses any
later change, and `runs_lineage_depth` checks `cardinality(lineage) <= depth`.
It is `<=` and not `=` because the column was added without a backfill:
updating every row of `runs` would create the bloat this design avoids. A run
admitted before 0018 has `'{}'`, so its descendants do not see the notes of
ancestors admitted before the migration. A read walks `lineage`, not
`parent_run_id`, because deleting a run sets its children's `parent_run_id` to
NULL, which would cut the chain at that run. With `lineage`, only the deleted
run's own notes go.

**The table is bounded physically, so expired notes are never deleted row by
row.** A `DELETE` leaves dead tuples, and vacuum makes their space reusable
inside the same file without returning it. TOAST and the index bloat the same
way. `VACUUM FULL` returns the space but holds `ACCESS EXCLUSIVE`, and
`pg_repack` is an extension (section 2). Instead, `run_notes` is
`PARTITION BY RANGE (owner_created_at)`, where `owner_created_at` is the owner
run's `created_at`. There is one partition per UTC day, named
`run_notes_YYYYMMDD`. All notes of one run live in one partition, and they
expire together at a time fixed at admission: a note is visible while
`owner_created_at > now() - retention`. Once its whole day is past retention, a
partition is dropped with `DROP TABLE`, which removes the heap, its TOAST table
and its index at once and returns the space to the operating system.

- **The primary key is `(run_id, owner_created_at, key)`.** It has to include
  the partition key, and since `owner_created_at` is a function of `run_id`, it
  is exactly as unique as `(run_id, key)`. There is no other index, because
  every read is by owner run. Partitions are created with `fillfactor = 90`, so
  overwriting a value is a HOT update with no new index entry.
- **An unchanged write changes nothing.** The write is
  `INSERT … ON CONFLICT … DO UPDATE … WHERE run_notes.value IS DISTINCT FROM
  EXCLUDED.value`, so rewriting the same value creates no row version.
- **The migration creates no partitions.** The backend's maintenance
  (`MaintainNotes`) creates the days from `now() - retention` to `now() + 3
  days`, and drops every partition whose upper bound is `<= now() - retention`.
  It runs every `HALIPHRON_REAP_INTERVAL` where the Cluster API runs, and once
  before the MCP listener serves.
- **Each create and each drop is one transaction.** Every such transaction
  takes `pg_advisory_xact_lock(7318604251938406157)`, rechecks `pg_inherits`,
  and sets `lock_timeout = '2s'`. So every replica can run the maintenance
  without a leader, and each partition is still created once.
- **A partition is created standalone and then attached.** It is first a
  `CREATE TABLE … (LIKE run_notes INCLUDING DEFAULTS INCLUDING CONSTRAINTS,
  PRIMARY KEY …)` and then attached with `ATTACH PARTITION`. `CREATE TABLE …
  PARTITION OF` would take `ACCESS EXCLUSIVE` on `run_notes`, while `ATTACH`
  takes `SHARE UPDATE EXCLUSIVE`, which blocks neither reads nor writes.
- **A blocked drop gives up and is retried.** A drop holds `ACCESS EXCLUSIVE`
  on `run_notes` for milliseconds. One that cannot get the lock within 2 s
  gives up and is retried on the next pass, so it never queues every note read
  behind one slow statement.
- **Only real partitions are dropped.** A drop touches only tables that
  `pg_inherits` lists as partitions of `run_notes` and whose names parse as a
  day.
- **An insert that finds no partition repairs it.** The insert fails with
  SQLSTATE `23514` and no constraint name. `put_note` then runs the
  create step once and tries again.

**There is no foreign key to `runs`, on purpose.** A foreign key from a
partition ties the partition's DDL to the referenced table. Dropping a
partition would then lock `runs`, the busiest table in the schema. Notes go with
their run through the trigger `runs_delete_notes` (`AFTER DELETE ON runs`). It
deletes `WHERE run_id = OLD.id AND owner_created_at = OLD.created_at`, which
prunes the delete to one partition, and it covers every path that deletes runs.
`PutNote` reads the run `FOR KEY SHARE`, so a concurrent delete waits for the
write and its trigger then sees the new note. `FOR KEY SHARE` does not conflict
with a heartbeat's update.

**A run's quota is counted under a per-run advisory lock.** `PutNote` takes
`pg_advisory_xact_lock(0x4e54, hashtext(run_id))`. It then reads the run and
checks the expiry against `clock_timestamp()`, so a partition dropped while the
write waited is reported as expired, not as missing. Next it counts the run's
other keys and bytes, and only then upserts. Parallel tool calls from one agent
therefore cannot overshoot 64 notes or 256 KiB. An overwrite is charged its new
size only.

**A note is removed in exactly three ways:**

- its owner's `delete_note` (`WHERE run_id = $caller`, so an ancestor's note
  cannot match);
- the trigger, when the run is deleted;
- a partition drop.

The footprint is at most the runs admitted within `retention + 1 day`, times
256 KiB.

---

### Run inputs

**A run's input files are its manifest, written once by `InsertRun`** (0020).
`run_inputs` is one row per file a person sent with the request — `ordinal`,
`key` (`inputs/<n>-<name>`, relative to the run's prefix), `name` (what the
person called it, display only), `media_type` (what the bytes sniffed as),
`size_bytes`, `sha256` (32 bytes) and the chat message it came from. The rows
are written by `insertRunInputs` inside `InsertRun`'s transaction, like a chat
trigger's link, so a run never commits without its manifest. Nothing updates
them, and they go with the run by `ON DELETE CASCADE`; the primary key
`(run_id, ordinal)` leads with `run_id`, which is the index run retention's batch
deletes need. The `key` CHECK is the database's copy of the part of
`runv1.InputKey` a regex can say.

**The bytes are stored before the row exists**, under the run's prefix in the
artifact store, because the row's transaction is the run's and must not be held
open across an upload. That makes the store part of starting a run that has
inputs — and only such a run. An admission that stored files and then did not
insert — refused, or a process that died between the two — would leave objects
under a prefix no run owns. **`run_input_uploads` is the ledger that finds them
without listing a bucket.** A row is written before the first object
(`BeginInputUpload`), deleted by `InsertRun` in the run's own transaction, and
otherwise found by the reaper once it is an hour old: a row whose run exists is
closed, and the rest name prefixes whose `inputs/` objects are deleted before
the row is (`OrphanInputUploads`, `ForgetInputUpload`). It has no foreign key,
because its point is to outlive a run that never came to be. An admission that
fails in-process deletes what it stored at once, and the ledger is only the
backstop for a crash.

**`runtime_phase` gains `inputs`**, between `clone` and `role`, by the
drop-and-re-add 0006 uses (`NOT VALID`, widening only).

---

### Model keys

**An installation can hold several model keys** (0025). Three pieces:

- `model_credentials`: one row per key. It has a `name`, the `agents` the key
  works with, and `secret_id`, which points at the `secrets` row that holds the
  encrypted value. The two rows are written and deleted in one transaction.
- `model_credential_defaults`: for each agent, at most one default key.
- `runs.model_credential`: the name of the key the run was accepted with.

**The key is chosen once, at admission, by `InsertRun`'s caller.** It is the
role's `modelCredential` when the role sets one, and otherwise the default key
of the run's agent. It is written in the run's `INSERT`, so editing a role does
not change the key of a run that is already waiting. A run with `NULL` here (one
accepted before 0025, or while its agent had no default) is leased with its
agent's default as it is at lease time. The lease hands the value to the pod as
`llm-api-key`, as it always did.

`runs.model_credential` is a name, not a foreign key, so a finished run keeps
the name for the statistics after its key is deleted.

**Every write to the two tables takes the advisory lock
`modelCredentialWriteKey`.** Three rules read across rows and hold only if no two
writes overlap:

- a default key lists its agent;
- a key is not deleted while it is a default, a role names it, or an unfinished
  run (`runs_model_credential_live`) was accepted with it;
- an agent is not taken off a key while a role of that agent names the key, or
  the key is that agent's default.

**An installation upgraded from a single key keeps it.** The first time keys are
read, the secret named by `HALIPHRON_LLM_SECRET` becomes the key `default`, for
every agent (or for `claude-code` alone if it is a subscription token), and the
default of each. This happens only while `model_credentials` is empty, under the
same lock, so two replicas cannot both do it.

**`model_credential_limits` is how much of a subscription was used, as the last
run with the key saw it** (0038): one row per key and window (`five_hour`,
`seven_day`), with the percentage, when the window resets and when it was seen.
`model_credential_limit_readings` keeps every reading for 90 days, one row per
key, window and time. The time in both is `observedAt`, when the agent was told;
absent, or ahead of the database's clock, it is the time of the write.
It is written from `usage.rateLimits` of a completion or a turn report, in the
same transaction, under the key in `runs.model_credential`. The latest reading is
overwritten only by one seen at the same time or later, so a report that arrives
late adds to the history and changes nothing else. A reading out of bounds, or of a run whose key is gone, is
dropped: it never fails the report that carried it. It is the pod's own word, like the
cost, and no decision is made on it. A key stored with a new value is another
allowance, so its latest readings are deleted in the write that stores the value,
and its history stays; deleting the key deletes both. Nothing asks the provider, so use of the same
subscription outside this installation shows only after the next run.

### Sessions

**A session's conversation is `run_messages`** (0031): one row per message,
from the person or from the agent (architecture §12.5, Cluster API §10a).

| Column | Meaning |
|---|---|
| `id` | a ULID; the order messages are listed in, and the cursor a reader pages by |
| `run_id` | the run, `ON DELETE CASCADE`: a message goes with its run and never outlives it |
| `author` | `person` or `agent` |
| `seq` | a person's message only: its position from 1, without gaps, which the controller fetches by and a turn answers up to |
| `turn` | an agent's message: the turn it answered; a person's, once answered: the turn that answered it |
| `text` | at most 64 KiB, a `CHECK` |
| `state` | a person's message only: `queued`, `delivered` (a controller fetched it), `answered` or `undelivered`; NULL for the agent's |
| `reply_state`, `questions`, `exit_code` | an agent's message only: how the agent left the turn, its questions (a JSON array), the turn's exit code |
| `created_by`, `created_at`, `delivered_at`, `answered_at` | who sent it and when it moved |

Two partial unique indexes carry the rules the protocol depends on:
`(run_id, seq)` for the person's messages, and `(run_id, turn)` for the agent's,
which is what makes a repeated turn report change nothing (`ON CONFLICT DO
NOTHING`). The table is not partitioned: a session is bounded by its turns, and
its messages go with the run, by run retention.

`runs` gains a session's state as observation columns, which `runs_guard` does
not constrain: `session_user_seq` (the last seq handed out), `session_answered_seq`
(the highest seq a turn answered), `session_turn` (the highest turn reported),
`session_state` (`working`, `awaiting`, `closing`, from the heartbeat),
`session_end_reason` (from the completion), and `session_close_requested_at` and
`_by`. `spec.session` itself is admission, frozen with the rest of `spec`.

**Four writers, and no other.**

- `AppendMessage` (backend/store/sessions.go) takes the run's row lock, refuses a
  run whose session is not open — no `spec.session`, a terminal status, a close
  requested, or an end reason recorded — or which already holds the maximum of
  unanswered messages, raises `session_user_seq` and inserts the row with that
  seq, in one transaction. The row lock is what keeps the seq free of gaps and
  the message from being accepted by a run that is ending.
- `FetchMessages`, behind `GET /leases/{runID}/messages`, verifies ownership at
  the epoch, returns the next messages above the controller's `after` and marks
  them `delivered`.
- `RecordTurn`, behind `/ingest/turns`, verifies ownership at the epoch, inserts
  the agent's row for the turn, marks every person's message up to
  `consumedSeq` `answered` with that turn, and raises `session_turn` and
  `session_answered_seq` with `GREATEST`, so reports may arrive in any order.
- The trigger `runs_session_end`, when a run's status turns terminal, marks every
  `queued` or `delivered` message of the run `undelivered`, on every path that
  ends a run, as `runs_release_locks` does for locks.

**The number of open sessions is bounded at admission.** `InsertRun` for a run
with `spec.session` takes the advisory lock `sessionAdmitKey` and counts the
runs with a session and a status that is not terminal; at the installation's
limit it refuses with `SessionLimitError` and inserts nothing. The lock
serialises the count with the insert, so two admissions cannot both take the
last place. The partial index `runs_session_open` keeps the count off the rest
of `runs`.

### Git tokens minted for a run

**A GitHub App token handed to a run is a row of `run_git_tokens`** (0032):
one per (run, epoch, scope) and again at every refresh (Cluster API §10b). A
token an operator stored is not here: it is a secret, handed out as it is, and
nothing about it is per run.

| Column | Meaning |
|---|---|
| `id` | a ULID |
| `run_id` | the run, `ON DELETE CASCADE`: a run is deleted long after its tokens expired |
| `lease_epoch` | the epoch the token was minted under; a token of an earlier epoch is revoked |
| `scope` | `host` or `host/owner`, the key of the run's `git-tokens.json` |
| `kind` | `github-app` |
| `host`, `installation_id` | where it was minted |
| `repositories`, `permissions` | what GitHub says the token opens, as it said it |
| `kek_id`, `nonce`, `ciphertext` | the value, sealed under the KEK; NULL once revoked or expired |
| `expires_at`, `created_at`, `revoked_at` | its life |

The value is kept because GitHub revokes an installation token only on a
request authenticated by that token, and because a refresh hands back the
newest token while it has time left. It is sealed under the KEK directly: a row
is written once, never rotated, and erased within the hour, so the data-key
layer the secrets table needs for re-keying buys nothing here. Without a KEK no
App token is minted; the lease fails the run with `GitCredentialUnavailable`.

**One writer for a row's birth, two for its value's death.**

- `RecordGitToken` (backend/store/gittokens.go) inserts the row and appends
  `git_token.minted` to the audit log — scope, repositories, permissions,
  expiry, never the value — in one transaction. The lease path and the refresh
  path both go through it; a token that cannot be recorded is revoked at once
  rather than handed out.
- `MarkGitTokenRevoked` erases the value after a successful revocation and
  appends `git_token.revoked`, in one transaction.
- `EraseExpiredGitTokens` erases the value of every token past its expiry, and
  deletes rows thirty days after it.

**What is revoked** is decided in one query, `RevocableGitTokens`: a token whose
value is still held and which has not expired, of a run that is terminal
or gone, or whose epoch has risen past the token's, or which a newer
token of the same scope replaced more than fifteen minutes ago. A run `Failed`
with a class its controller retries on its own (`infra`, `git`) counts as
terminal only fifteen minutes after its `finished_at`: the controller reports
the failed attempt's terminal phase and holds it through the pause before the
next attempt (five minutes at most), and that attempt runs under the same epoch
with the Secret the lease wrote, the token in it included. Its first report
takes the run out of its terminal status; a retry that never comes leaves the
token to the next pass after the fifteen minutes. Every replica
runs the pass every thirty seconds, without a leader and without claiming rows:
a second revocation of one token is a no-op GitHub answers 401 to, and the
second `MarkGitTokenRevoked` changes no row and records nothing.

**A lease the forge refuses for good fails the run** in `FailLeasedRun`, and so
does a lease whose run names a repository off the list of allowed repositories
(`status_reason` `RepositoryNotAllowed`, above): under
the row lock, only while the run is still `Leased` at the lease's epoch, the
epoch rises, the status turns `Failed` with `status_reason`
`GitCredentialUnavailable` and `failure_class` `config`, and `run.lease_failed`
is appended to the audit log. Nothing had started: nothing starts before the
ack.

---

## 12. There is no table of downward commands

Every Cluster API command is a function of the current state:

- `cancel` — while `runs.cancel_requested_at` is set and the phase is not
  terminal;
- `abandon` — when a report arrived under a stale epoch, or a cluster mentioned a
  run it no longer owns;
- `messages` — while `runs.session_user_seq` is above `session_answered_seq`,
  carrying the former;
- `closeSession` — while `runs.session_close_requested_at` is set and the status
  is not terminal.

That is also why the contract gives the commands no acknowledgements: an
acknowledgement would have to be stored and to expire. A command queue table would
add exactly the state that was decided against, plus the need to keep it in
agreement with `runs`. Cancellation is four columns in `runs` and a partial index.
Cancelling a tree adds no command: it sets the same four columns on each run
([Cancelling a run tree](#cancelling-a-run-tree)).

---

## 13. What did not make it into phase 1

The schema covers `run_agent` end to end and nothing beyond it.

| Not created | When | Why not now |
|---|---|---|
| `workflows`, `workflow_versions`, `workflow_instances`, `workflow_steps` | phase 3 | the engine is a separate piece of work; the shape of a step depends on decisions about branch joins, and there is nothing to guess it from four months ahead |
| `mcp_servers` | phase 2 | in phase 1 MCP servers are declared inside `roles.spec`; the registry appears together with the role resolution chain |
| `budgets` | phase 4 | `runs.max_cost_usd` covers the ceiling of a single run, and that is all phase 1 admission checks |
| users and RBAC | phase 4 | `api_tokens.scopes` is enough for the three v1 roles |
| `artifacts` | phase 3 | the key layout is derived from `runs.id`; enumerating artifacts and chunks is a `LIST` by prefix, not a table that must be kept in agreement with the bucket |
| partitioning `runs` | by measurement | hundreds to thousands of runs a day; a run's rows are deleted by retention in batches, and its many foreign keys would all have to carry the partition key. `audit_log` is partitioned by month (0030) |

`tenant_id` exists everywhere and takes part in no key and no index. A column
constant across all rows is dead weight in an index; adding it to the indexes
later is a migration, whereas adding it to every `INSERT` later is an edit to
every write path. So the column is there and there are no indexes on it.

---

## 14. Deltas to architecture.md

**The edits are applied** — the table is kept as a log: it explains why the
architecture document says what it says, and what to look at during review.

| # | What | Was (9.1, 12.1) | Became | Why |
|---|---|---|---|---|
| D1 | Raising the epoch | `status=Leased, epoch++` on issuance | on the revocation of ownership; issuance reads it | otherwise, between the return to the queue and the next issuance, an abandoned controller's report compares as equal (section 5) |
| D2 | The attempt key | `run_attempts(id, run_id, attempt)` | `PRIMARY KEY (run_id, lease_epoch, attempt)` | `attempt` resets when the epoch rises and collides with the previous owner's accounting |
| D3 | Status and phase | a single `status` column | `status` + `observed_phase` + a generated `observed_rank` | `Unknown` is about visibility, not about progress; with a rank of its own the `Unknown → Running` transition is unachievable |
| D4 | Indexes | `runs(cluster_id, status, priority, created_at)`, `runs(status, ack_deadline)` | the same paths, but as partial indexes on the status | terminal rows number in the millions over time, and dozens are actually looked at |
| D5 | Commands | a command queue was implied | no table; both commands are derived from the state | which is also why the contract gives them no acknowledgements (section 12) |
| D6 | The attempt report | columns for exit_code/cost | `completion jsonb` in full, plus fields promoted outward | `CompletionReport` is a contract with a schema of its own; shredding it means a migration for every new field |
| D7 | The negative ack | did not exist | `run_cluster_exclusions` with a code and a message | a consequence of Cluster API D16: exclude the cluster and show the reason, rather than accumulating the run in the queue forever |
| D8 | The cluster credential | `credential_hash` | `public_key`, `key_id`, `bootstrap_token_id`, and uniqueness of the pair | a consequence of Cluster API D1, materialized here |
| D9 | Money | `cost_usd` with no type | `numeric(18,6)`, derived from the wire pattern | precision and scale are not taste but a recomputation of `^-?[0-9]{1,12}(\.[0-9]{1,6})?$` |
| D10 | Identifiers | unspecified | a `ulid` domain over `text` with the same regex | the conversion at four boundaries is where the id in the log stops matching the id in the bucket |
| D11 | Idempotency | `Idempotency-Key` with no storage | `idempotency_keys` with a digest of the body | the same key with a different body must be a 422, not somebody else's `run_id` |
| D12 | Artifacts | `artifacts(id, run_id, kind, s3_key, …)` | no table in phase 1 | the keys are derived from `runs.id`; a table that must be kept in agreement with the bucket is a source of divergence, not an index |
| D13 | Invariants | entirely in code | four of them, through the `runs_guard` trigger | the decision table stays in Go, but its conclusions are checked on write (section 8) |
| D14 | The prompt | an object in S3, referenced by `prompt_sha256` | `runs.prompt`, 512 KiB, frozen with the admission group | an object store was a prerequisite for *starting* a run rather than for finishing one. The ceiling is real and is paid deliberately: the value has to fit in the per-run Secret beside three credentials, and a Secret is capped at 1 MiB |
| D15 | The retry checkpoint | `runs/{id}/state.json`, written and read by the pod | `run_attempts.completed_phases`, unioned on write | progress is already this schema's to hold; a second copy meant two writers for one fact. It is also queryable now — "how far did this get" is a `SELECT` |
| D16 | Duplicate attempts | a convention plus `backoffLimit: 0` | `run_attempts_one_live`, a partial unique index, plus `runs_close_attempt` | `backoffLimit` constrains one Job, not two controllers. The trigger is what keeps the index from becoming a trap that makes a run permanently unrunnable |
| D17 | Where the result is | implied to be S3 | `runs.result_ref`, a URI carrying its scheme | an installation that switches artifact modes keeps its old runs readable instead of orphaning them |
| D18 | The scheduler's single runner | a Postgres advisory lock for leadership | no leader; each fire fenced on `next_run_at` and `revision` inside `InsertRun` | the fence and the run commit or roll back together, so a lost lock, a pool connection that held it, or a fire racing an edit cannot produce a second run (section 11, Schedules) |
| D19 | Input files | an init container reading previous steps' artifacts, phase 3 | `run_inputs`, written in `InsertRun`, plus the `run_input_uploads` ledger for objects stored before an insert that never came | a run never commits without its manifest, and an orphaned upload is found by a query rather than a listing of the store (section 11, Run inputs) |

---

## 15. Contract test checklist

Implemented in [test/store](../../test/store), run by `make db-test` against a
real PostgreSQL — generated columns, domains, partial indexes,
`FOR UPDATE SKIP LOCKED` and the trigger live in the database and nowhere else.

- [x] every domain's values match the enum in `api/cluster/v1/openapi.yaml`, in both directions
- [x] every controller phase has a corresponding `run_status`
- [x] `observed_rank` from the schema matches `Phase.Rank()` from `api/run/v1` for every phase, and 0 for an unobserved one
- [x] the `ulid` domain accepts and rejects exactly what the wire pattern does, including I, L, O and U
- [x] the precision and scale of `money_usd` are derived from the `MoneyUSD` pattern; the maximum permitted value survives a round trip without rounding; a negative one is rejected
- [x] eight simultaneous polls of one cluster drain the queue without a single duplicate
- [x] the first lease issues epoch 1
- [x] `run_inputs` refuses a key outside `inputs/<n>-<name>`, a digest that is not 32 bytes, two inputs under one key, and a row for a run that does not exist; its rows go with their run
- [x] `run_input_uploads` accepts a run that does not exist yet, and `runtime_phase` accepts `inputs`
- [x] `ackDeadline` expiry → `Queued`, the epoch raised **in the same statement**, the deadlines cleared, the assignment preserved
- [x] `leaseDeadline` expiry → `Unknown`, the epoch untouched, the rank still 30
- [x] `runs_guard`: an epoch regression, an attempt regression, a second terminal phase, an edit to `spec`, an edit to the prompt or its digest — all rejected; an attempt reset under a new epoch, an attempt increase out of a terminal state, an operator retry — all accepted
- [x] `run_attempts_one_live` refuses a second open attempt for one run, and permits one after the first has finished
- [x] raising `lease_epoch` by any path — ack expiry, negative ack, reassignment, operator retry — closes the outstanding attempt with `failure_class = 'infra'`, keeps its accounting, and lets the next owner open a row
- [x] `completed_phases` is unioned rather than replaced: an observation carrying a shorter list does not shorten what is stored
- [x] the checkpoint a lease carries unions across every attempt of the current epoch, and is empty for a new epoch
- [x] `prompt` over 512 KiB is refused by the check constraint, and admission refuses it first with a 413 naming the limit
- [x] `result_ref` round-trips both schemes
- [x] `(run_id, lease_epoch, attempt)` separates the attempts of two owners, and the total cost adds up
- [x] `audit_log` cannot be edited but can be deleted by retention
- [x] partitioning `audit_log` keeps the existing records in their files, under one partition, without rebuilding an index; a later month inherits the `UPDATE` trigger; a record with no month for it is refused
- [x] audit months are created ahead, once; with a retention, months wholly older than it are dropped and the drop is recorded with its count; a drop that cannot get its lock is left for the next pass
- [x] `idempotency_keys` is separated by scope, and a different body gives a different digest
- [x] a chat message can be claimed once; a second claim of the same message by another replica loses
- [x] a chat trigger cannot carry both a run and a refusal, nor be both replied and abandoned; one run answers at most one message
- [x] deleting a run deletes the chat trigger linked to it
- [x] `created_via` accepts `mattermost`
- [x] a Slack message is claimed under its own platform, and an unknown platform is refused
- [x] a Telegram message is claimed under its own platform; `polling` and `allowed_chats` are saved, and an unknown transport is refused
- [x] the chat journal holds a message once, refuses a text past 64 KiB, and refuses a platform that has a history API
- [x] `created_via` accepts `alertmanager`
- [x] an alert receiver's window defaults to an hour and is bounded to a week; a name is taken once; a fingerprint is lower-case hex
- [x] only a submitted alert delivery carries a run
- [x] deleting an alert receiver keeps its runs, clears their `alert_receiver_id`, and takes its throttle rows and delivery log; deleting a run clears every alert reference to it and keeps the suppression it claimed
- [x] an alert receiver's chat channel is a platform and an ID or neither; an alert row may lack a thread only while it has a search window
- [x] `created_via` accepts `jira`; a tracker trigger's limits have defaults and bounds, a name is taken once, and an unknown tracker is refused
- [x] only a submitted tracker delivery carries a run; it outlives the run; deleting a trigger keeps its runs and the issue on them
- [x] a status that becomes terminal deletes the run's locks in the same statement, and a rollback keeps them
- [x] a requested cancellation and `Unknown` keep the locks; a new attempt after a terminal one does not bring them back and can set them again
- [x] deleting a run deletes its locks and its deferred runs
- [x] a run holds a lock name once, two runs may hold the same name, and a name outside 1 to 128 bytes or an already expired lock is refused
- [x] a deferred run waits for a lock or a time, has `finished_at` exactly when it is not waiting, and waits only on lock ids
- [x] the migrations apply from scratch, roll back to an empty database and apply again
- [x] `Migrate` is idempotent (every replica calls it at startup)
- [x] every contract query `PREPARE`s against the schema it ships with

The chat rules 0009 added are store and `app` together, so they are exercised
in [test/backend](../../test/backend) (`chatintegration_test.go`) against the
same real PostgreSQL rather than here:

- [x] a run that succeeded without an answer gets one plain sentence, with no run identifier
- [x] a child and a grandchild of a chat run are told where the message came from; the classificator's sentence is posted, a run that handed the request on without a word is settled without a post, and the grandchild's failure is posted in the parent's thread
- [x] a run not started from chat gives its children no chat header

The lock statements are store and `app` together, so they are exercised in
[test/backend](../../test/backend) (`locks_test.go`):

- [x] sixteen concurrent `SetLock` calls: every answer's `earlier` is exactly the locks with a lower `seq`, and no pair of locks misses each other
- [x] setting a held name again keeps `id`, `seq` and `acquired_at` and replaces the text and expiry; an expired lock set again is a new lock with a new place
- [x] the limit of 8 per run, the expiry cut to the run's timeout, and the text limits
- [x] `UnsetLocks` with another run's id or name removes nothing
- [x] two concurrent fires of one deferred row admit one run; a deferred row fires only after its lock goes, as a child with the parent, depth, cost ceiling and chat follow-up row; one past `give_up_at` expires
- [x] deferred rows count against the parent's child limit

Waiting for runs is store and `app` together too (`waitruns_test.go`, and
`locks_test.go` in `test/store` for the schema):

- [x] a continuation starts only when its parent and every run it waits for are done, once across four replicas, and is told their ids and statuses but none of their words
- [x] a run that deferred its own work is not done until that work is, and the end of the chain is readable
- [x] a report still on its way holds the continuation, for the grace and no longer
- [x] giving up starts it with what is done, after the parent has ended; a held lock expires it instead
- [x] cancelling, retrying or tree-cancelling the parent ends it; a run is continued once
- [x] only the caller's own work can be waited for, and only it is readable afterwards, over MCP and REST
- [x] the previous version's query does not find the row
- [x] retention keeps what a waiting or live continuation needs, and nothing after it
- [x] `Forbid` skips while handed-on work waits or runs, and `Replace` cancels it

Cancelling a tree is store and `app` together, so it is exercised in
[test/backend](../../test/backend) (`tree_test.go`):

- [x] a tree whose root and a middle run have ended: every live descendant stops, the deferred row never fires, ended runs keep their status, and another tree is untouched; a second cancel stops nothing and succeeds
- [x] a subtree stops alone, and a tree is whole after a middle run is deleted
- [x] a run the cancel reached starts and defers nothing more, until an operator retries it
- [x] children, grandchildren and deferred fires racing the cancel: nothing in the tree is live afterwards
- [x] a running descendant is told on the next heartbeat and its token is revoked; a run between two attempts is cancelled when the next one reports
- [x] an agent cancels its own run and those below it, and no other, over MCP and REST; a role-limited token stops its part and is told there is more

The schema half of run notes is checked here (`notes_test.go`):

- [x] deleting a run deletes its notes and no other run's
- [x] a key outside 1 to 128 bytes, an empty value and a value over 16 KiB are refused by the schema
- [x] a note for a day with no partition is refused, not stored elsewhere
- [x] creating, attaching and dropping a note partition does not wait for a lock on `runs`
- [x] `lineage` cannot change after admission, a root run has no ancestors, and a lineage shorter than the depth is allowed

The schema half of role limits is checked here (`role_limits_test.go`):

- [x] `runs.allowed_roles` cannot be set, changed or lifted after admission, and is never an empty list
- [x] `api_tokens.allowed_roles` is never an empty list and never set on a token carrying `admin`
- [x] `runs.startable_roles` cannot be set, changed or lifted after admission, and may be an empty list

Role limits are store and `app` together, so they are exercised in
[test/backend](../../test/backend) (`rolelimits_test.go`):

- [x] a token without a limit still reaches every run, a run without a role included
- [x] a limited token lists, reads, cancels and retries only runs of its roles; any other run is not found
- [x] a limited token starts runs only under its roles, never without one, and the run records the limit
- [x] a run's own token reads no role spec, schedule or alert receiver over REST, only the names and descriptions of roles
- [x] a run's own token is held to the limit its run was admitted under, through MCP and REST alike, and its children record the same limit
- [x] a child records its parent's limit whatever the request carries
- [x] a schedule saved by a limited token records the limit, and its fire is admitted under it
- [x] a limit is refused for an admin token, for a role that does not exist and when empty; it is changed and lifted in place, and every change is audited

What a run may start is exercised there too (`canstart_test.go`):

- [x] an agent starts only the roles its role names, over MCP and REST; `list_roles` offers no other, and a role that does not exist gets the same answer
- [x] a role without a list passes on its parent's limit, also after the ancestor it came from is deleted; a role with a list uses its own
- [x] an empty list starts nothing and is read back empty; no list, or a null, starts anything
- [x] a role that starts nobody may still defer its own work, and the run that continues it has the same limit
- [x] a child has to pass the start limit and the token's role limit; an edit of the role does not reach a run already admitted

The note statements are store and `app` together, so they are exercised in
[test/backend](../../test/backend) (`notes_test.go`):

- [x] a run sees its own and its ancestors' notes, nearest first, with `levels_up`; siblings, children and unrelated runs see nothing of each other's
- [x] a child sees what an ancestor writes and overwrites after the child was admitted
- [x] `lineage` is recorded at admission, and deleting a middle ancestor keeps the notes of those above it visible
- [x] concurrent writes from one run never exceed 64 notes or 256 KiB, and an overwrite at the limit is allowed
- [x] rewriting the same value leaves the row version (`xmin`, `ctid`) unchanged
- [x] the notes of a run older than the retention are invisible, and it cannot write more
- [x] maintenance creates the days from `now() - retention` to `now() + 3 days`, drops exactly the expired ones, never drops a table that is not a partition of `run_notes`, and a second pass does no DDL
- [x] a drop blocked by a reader gives up after its lock timeout and succeeds on the next pass
- [x] four replicas maintaining at once create each partition once
- [x] a write that meets a missing partition creates it

The alert receiver claim is store and `app` together, so it is exercised in
[test/backend](../../test/backend) (`alerts_test.go`), through the public
listener as Alertmanager would deliver:

- [x] a firing notification starts one run under the receiver's role, with the alerts in a delimited block after the operator's instruction
- [x] the same alert inside the window is throttled with no second run; a group that gains an alert runs again for the new alert only
- [x] eight concurrent deliveries of one group start one run; twelve concurrent overlapping deliveries carry each alert in exactly one run, with no deadlock
- [x] a zero window suppresses nothing; an expired window lets the next delivery run; clearing a suppression lets the next delivery run
- [x] no, a wrong, another receiver's, a rotated-away or a platform credential, and an unknown receiver, are all 401; a disabled receiver is 404; an unreadable payload is 400; a notification admission refuses is recorded and answered 200
- [x] receivers are managed with `admin`, read with `runs:read`, never show the credential when read, and are refused to a run's own token

Alert replies in a team-chat thread are exercised in the same suite
(`chatalerts_test.go`), against the fake Mattermost server:

- [x] a post that arrives after the notification is found on a later search, reacted to once, and the answer is posted in its thread; a second resolve loses
- [x] with no matching post (a longer fingerprint does not match), the answer is held until the window closes and then posted as a new post headed by the alert names, which becomes the thread
- [x] a delegated child started while the search ran replies in the thread its origin found; a child whose origin found nothing makes the first root post, and the parent replies under it
- [x] with the receiver's platform switched off no row is written and the prompt says nothing about chat; an edit that leaves the channel alone is not refused, and `null` clears it
- [x] an unknown channel, a channel without the bot, a platform that is not enabled and an unknown platform are refused at save
- [x] eight concurrent deliveries of one group owe one chat reply, with the run that committed

The Slack adapter is exercised end to end in the same suite
(`slack_test.go`), against a fake workspace:

- [x] a mention inside a thread starts a classificator run whose prompt quotes the whole thread
- [x] the classificator's sentence and the answer of the run it started are both posted in the thread, as mrkdwn, with mentions defused
- [x] the same event handled by two replicas starts one run
- [x] the integration keeps both tokens write-only
- [x] the default roles are seeded once and stay deleted when deleted

Role manifests are store and `app` together
(`rolemanifests_test.go` there, `role_manifests_test.go` for the migrations):

- [x] only the cluster an admin named writes roles, and there is at most one
- [x] a role changed through the API wins over its manifest, changed or not; a revision that is the manifest's own is no conflict
- [x] a manifest the rules refuse leaves the role as it was
- [x] deleting a manifest deletes only a role it held, unless it is orphaned or the API changed it
- [x] `roles:write` becomes `roles:read`, and every role gets a revision of its own
- [x] an integration configured by the environment cannot be saved from the UI, and its tokens are never returned

The Telegram adapter is exercised end to end in the same suite
(`telegram_test.go`), against a fake Bot API:

- [x] a mention in a forum topic starts a classificator run whose prompt quotes the topic from the journal; a chat outside the allow-list starts nothing, is not journalled, and its id is logged; the token is never logged
- [x] the answer is posted in the topic, rendered and with mentions defused, and journalled so the next read sees it
- [x] a reply chain is one thread, and a reply to the bot needs no mention
- [x] two replicas never poll at once, and the one standing by takes over when the poller stops
- [x] the integration keeps its token write-only, refuses to be enabled without allowed chats, and keeps the list when a save omits it

Not covered, and cannot be covered here: the decision table in section 5 of the
Cluster API. It lives in the backend
([backend/run/report.go](../../backend/run/report.go)) and is tested against
`FakeController` in [test/backend](../../test/backend) — the schema only checks
that its conclusions do not produce impossible states.

One thing the backend does that this schema cannot express, and which is worth
finding here rather than in the code: `CompletedWithoutResult` is not a value of
the `run_status` domain and never will be. A terminal run whose report has not
arrived is stored as the terminal status it observed, with
`completion_received_at` still NULL, and the composite name is derived on the
way out. It is the absence of a collected result, not a state of the run, and
giving it a value of its own would put a run into a status no phase maps back
from.

---

## 16. Deferred

| # | Question | Decision | Condition for revisiting |
|---|---|---|---|
| 1 | Partitioning `runs` | Not doing it. The order of the load is hundreds to thousands of runs a day, and retention deletes runs in batches. `audit_log`, which nothing deleted, is partitioned by month (0030) | A measured `VACUUM` time or index size |
| 2 | A separate queue (NATS/Redis) | Not doing it. `SKIP LOCKED` gives a correct queue on the same Postgres and adds no component to the chart | A measured throughput ceiling, not a hunch |
| 3 | KEK rotation | The `kek_id` column is in place, the re-encryption procedure is not | A customer's key rotation policy |
| 4 | A read replica for the UI | Not in v1 | When the run list starts to get in the way of the lease path — and it runs on different indexes, so not soon |
| 5 | Cost accounting on the LLM proxy | Outside the bounds of v1. `declared_duration_ms` and `observed_duration_ms` sit side by side, and a divergence is written to the audit log | A billing requirement for which self-declaration is not enough |
