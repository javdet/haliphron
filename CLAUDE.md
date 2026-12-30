# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

Haliphron runs headless coding agents (claude-code, codex, opencode, antigravity) as one-shot Kubernetes Jobs — or as
containers on one Docker host, through the second controller in `dockerhost/` — on
request from REST, MCP, a chat bot (Mattermost, Slack, Telegram), an Alertmanager alert, a Jira
automation rule, a schedule or a UI, and orchestrates them into workflows. On-prem, single tenant, delivered as
two Helm charts, plus an install bundle for the Docker host runtime (`deploy/dockerhost/`).

The repository is currently phase 1 of five (see section 19 of `docs/architecture.md`): the
vertical `run_agent` slice. `frontend/` is the React UI, served by nginx that proxies `/api`
to the backend. The scheduler (section 12.4) is built ahead of its phase and targets runs only;
there is no workflow engine yet — its domain model is designed but unimplemented.

## Commands

Everything builds and tests **inside a container**. Neither a laptop nor CI is expected to
have a Go toolchain, and the generated contract artifacts must come out byte-identical in
both. Do not run `go build` / `go test` on the host as a shortcut — the module set is a
`go.work` of thirteen modules and several suites need envtest binaries or PostgreSQL that only
the Makefile wires up.

```sh
make generate         # deepcopy + AgentRun CRD + controller RBAC, from the Go types
make chart-gen        # copy the generated CRD/RBAC into the runtime chart
make verify           # fails if any committed generated artifact is stale

make test             # contract tests (test/contract) — needs envtest
make backend-test     # backend/... then test/backend — needs a real PostgreSQL
make controller-test  # controller/... then test/controller — needs envtest
make image-test       # image/... then test/image — against fake/controlplane, in-process
make fake-test        # fake/...
make db-test          # test/store — needs a real PostgreSQL

make backend-build backend-image
make controller-build controller-image
make dockerhost-test                  # dockerhost/... then test/dockerhost — no daemon needed
make dockerhost-build dockerhost-image
make dockerhost-e2e                   # opt-in, Linux, root: a real daemon and real iptables
make image-build                      # the four agent images; image-build-codex for one
make chart-lint chart-template chart-package
make frontend-check frontend-build    # the UI, in a node container: typecheck, bundle
```

`make generate` also runs `gofmt -l`, `go build` and `go vet` over `api/` and `controller/`.
There `gofmt -l` only lists unformatted files, it does not fail the target: treat a non-empty
list as a failure all the same. `make dockerhost-test` does fail on one. There is no
golangci-lint.

### Running a single test

Reuse the Makefile's container invocation rather than inventing one — the named volumes are
what keep the module and build caches warm, and `GOMAXPROCS=2` is deliberate.

```sh
# a plain suite (no cluster, no database)
docker run --rm -e GOMAXPROCS=2 \
  -v haliphron-gomod:/go/pkg/mod -v haliphron-gocache:/root/.cache/go-build \
  -v "$PWD":/w -w /w golang:1.26 \
  sh -c 'cd /w/test/image && go test -count=1 -race -run TestAFailureAfterTheAgentLeavesTheResultAlreadyInStorage ./...'
```

For a suite that needs envtest (`test/contract`, `controller/...`, `test/controller`), add
`-v haliphron-envtest:/envtest -v haliphron-gobin:/go/bin` and export `KUBEBUILDER_ASSETS`
the way `hack/test.sh` does. For a suite that needs PostgreSQL (`test/store`, `test/backend`),
it is less trouble to run the whole `make db-test` / `make backend-test` target: they start
and tear down a `postgres:18.1-bookworm` container on a throwaway network and set
`HALIPHRON_TEST_DSN`.

Test names are full sentences (`TestAControllersLocalRetryIsANewAttemptAndNotANewEpoch`), and
`-run` works against them.

## Architecture

### The one thing that shapes everything: the pull model

The control plane never connects to a cluster. The controller leases work outward, drives it
to completion on its own, and reports back. Consequences that show up everywhere: clusters
behind NAT need no VPN, the backend stores no kubeconfig, the Cluster API long-polls for up
to 30 s (every proxy in front of it must tolerate that), and the controller must finish a run
it has taken **even while the backend is down**.

A second constraint: the agent pod executes model-generated commands in a repository that may
contain prompt injection. It is untrusted code. Nothing is accepted from it directly by the
control plane; it has no ServiceAccount token, no storage credentials and a default-deny
NetworkPolicy.

### Modules (`go.work`)

| Module | What |
|---|---|
| `api/` | the four wire contracts as Go types + OpenAPI/JSON Schema. Depends on nothing internal |
| `backend/` | control plane: `restapi` `mcp` `clusterapi` listeners and the `mattermost` `slack` `telegram` bot adapters → `app` use cases → `store` (pgx) |
| `controller/` | the in-cluster controller: `lease` → `materialize` → `agentrun` reconciler → `launcher` (Job) |
| `dockerhost/` | the second runtime, one Docker host: `lease` → `materialize` (SQLite row) → `reconcile` → `launcher` (container); reuses `controller/`'s Kubernetes-free packages and its env builder. Contract: `docs/contracts/docker-host.md` |
| `image/` | the agent images, one per agent CLI, and their one entrypoint: eighteen phases, `entrypoint/runner.go` is the spine |
| `db/` | migrations and the contract queries (`lease.sql`, `expire_*.sql`, `lock_run.sql`) |
| `fake/` | `backend`, `controller`, `controlplane` — one faithful implementation of each contract side |
| `test/*` | cross-module contract suites, one per track, kept out of the shipping modules |

Backend layering is hexagonal and enforced by convention: listeners are transport only, `app`
holds every rule, `store` is SQL. The reason is stated in the package comment of
`backend/app/service.go` — the REST path and the MCP path must not admit runs by different
rules, and the ingest path and the heartbeat path must not apply reports by different ones.
Put a new rule in `app`, not in a handler. The chat bots follow the same split:
`backend/mattermost` decodes WebSocket events and outgoing-webhook deliveries and makes REST
calls (`backend/slack` and `backend/telegram` do the same for Socket Mode and the Bot API's long
poll), and `app/chat.go` with `chatprompt.go` and `chatreply.go` decides what is a request,
builds the prompt and renders replies. Every API replica holds its own socket (Telegram's one
poller is the exception, below), and a webhook may deliver the same post again, so the
`chat_triggers` claim (keyed by post id) is what makes one run per message.

The HTTP stack is stdlib `net/http`, not gin, despite what `docs/architecture.md` says.

### Five contracts, and `docs/` is normative

`docs/contracts/*.md` are not commentary. The schema says what is transmitted; the contract
document says what it means and how to behave — fencing, deadlines, monotonicity, idempotency,
failure behaviour. When code and a contract document disagree, that is a bug in one of them,
not a stale doc.

| Contract | Semantics | Shape |
|---|---|---|
| Cluster API (backend ↔ controller) | `docs/contracts/cluster-api.md` | `api/cluster/v1/openapi.yaml` |
| `AgentRun` and `AgentRole` CRDs (controller ↔ k8s) | `docs/contracts/agentrun-crd.md` | `api/agentrun/v1alpha1` |
| Agent runtime (controller ↔ pod) | `docs/contracts/agent-runtime.md` | `api/runtime/v1`, `api/run/v1` |
| State store | `docs/contracts/run-store.md` | `db/migrations`, `db/queries` |
| Docker host runtime (controller ↔ Docker, the host's network) | `docs/contracts/docker-host.md` | `dockerhost/state`, `dockerhost/launcher`, `deploy/dockerhost` |

`test/contract/` enforces the joins between them: `drift_test.go` compares the hand-written
OpenAPI against the generated CRD key by key, and `runtime_test.go` parses the tables in
`agent-runtime.md` and asserts them against the Go constants. Editing a documented table
without editing the Go, or the reverse, fails a test.

Naming convention across the wire: machine contracts (Cluster API, CRD, pod webhook) are
**camelCase**; the public REST API is **snake_case**.

### Generated artifacts, never hand-edited

`api/**/zz_generated.deepcopy.go`, `config/crd/bases/`, `config/rbac/role.yaml`, and the
runtime chart's `templates/crd.yaml`, `templates/crd-agentroles.yaml` + `templates/rbac-controller.yaml`. Change the Go types
or the `+kubebuilder:` markers, then `make generate chart-gen`, and commit the results —
`make verify` is what catches a miss.

The CRD ships in the chart's `templates/`, not `crds/`, on purpose: Helm installs `crds/` once
and never updates it, so an additive schema change would silently be pruned out of `spec`.

### The fakes are a deliverable, not test utilities

`fake/` implements each contract side faithfully enough that the other side can be built
against it, including the rules that only fire on failure (epoch fencing, report monotonicity,
the two deadlines). A permissive fake is worse than none. `controller/` deliberately does not
depend on `fake/`, so nothing that ships to a customer can carry a test double.

Known divergence worth checking before asserting against it: `fake/controller/materialize.go`'s
`containerEnv` omits `HALIPHRON_LOG_CHUNK_SECONDS`, which the real `controller/launcher` sets
from the spec's `observability.logChunkIntervalSeconds`, so a run under the fake controller
uploads log chunks at the image's default interval. It sets `HALIPHRON_SUBMODULES` and `HALIPHRON_LFS`
explicitly, as the launcher does: the image reads an absent boolean as false.

## Invariants that are easy to break

**Epoch and attempt have different owners.** `lease_epoch` is ownership of the work and is
raised only by the backend. `attempt` is a retry inside one ownership and is raised only by the
controller, without asking. An attempt is the triple `(run_id, lease_epoch, attempt)`, and
`attempt` resets to 1 on every epoch increase.

**Two places must close an open `run_attempts` row**, or the `run_attempts_one_live` partial
unique index makes the run permanently unrunnable. An epoch rise is handled by the
`runs_close_attempt` trigger on `runs`; an attempt rise inside an epoch is handled by
`closeSupersededAttempts` in `backend/store/report.go`, which closes rows with a *strictly
lower* attempt — reports arrive reordered, and a late attempt-1 observation must not close
attempt 2. Never write the row directly from a new path.

**A `Failed` run is not over while its controller may still retry it.** The controller reports the
failed attempt's terminal phase, holds it through the pause, and starts the next attempt under the same
epoch with the Secret the lease wrote. So a run `Failed` with a class `FailureClass.Retriable` accepts
(`infra`, `git`) can go back to `Running`, and a late report about attempt 1 can arrive while attempt 2
works. Whatever ends, revokes, releases or answers something because a run turned terminal must allow for
both, and decide from the run's current state, not from the report in hand. Revoking at the terminal
status broke these retries twice: the git tokens (fixed in 0.8.3), then the MCP token (#18).

**Artifact keys are refused, never sanitised.** `filepath.Clean("/" + "../escaped.md")` is
`/escaped.md`: nothing escapes the volume, and the object has silently left the run's prefix.
The single allow-list is `runv1.ArtifactKey` in `api/run/v1/progress.go`, called by both the
controller's callback handler and the backend's ingest. A key one side accepts and the other
refuses is an object spooled, forwarded, rejected and dropped with the pod gone.

**Nothing starts before the acknowledgement.** The backend reassigns an unacknowledged lease
on the grounds that the work cannot have started, so the Job waits for the ack (recorded as a
CR annotation) and a run that never gets one is discarded rather than launched.

**The lease body is never logged, and neither is a git credential refresh.** They are the two
messages carrying secret material in the clear — the lease with a git token (an App-minted one, or
the operator's stored one unnarrowed), a model key, bucket capabilities; `POST
/leases/{id}/git-credential` with a fresh App token. There is no debug mode that prints either, and
`controller/clusterapi/client_test.go` asserts so for the lease. The controller relays a refresh and
keeps nothing (`controller/gitcredential`).

**A minted git token is a `run_git_tokens` row, and it is revoked, not forgotten.** Only
`RecordGitToken` (`backend/store/gittokens.go`) inserts one, with its `git_token.minted` audit record
in the same transaction; a token that cannot be recorded is revoked at once rather than handed out.
Its value is erased only by `MarkGitTokenRevoked` or `EraseExpiredGitTokens`. A refresh mints for the
repositories and permissions the replaced token had, never from the request. With an App on a host,
that host never falls back to the stored token.

**The entrypoint clones and does nothing else with git; the agent holds the run's git credential.**
There is no commit, push or pull request phase, no backend-named branch, and nothing about git in the
report or the system prompt: a branch, a commit, a push and a PR are the agent's own decisions. So every
run with a repository and a token gives the agent its credential — a minted one or the operator's stored
one alike — through the credential helper and the `gh`/`glab` wrappers (`agentGitAccess` in
`image/entrypoint/gitcreds.go`), never as an environment variable and never in `.git/config`. A stored
token is therefore the operator's decision to hand a long-lived credential to an untrusted process, and
`docs/how-to/provide-run-credentials.md` says so; do not reintroduce a git step after the agent, and do
not soften that warning. GitLab per-run tokens are planned, not built.

**A failure is acted on by its `Problem.action`, never by its status code.** Two independently
written sides always diverge on what a 409 means. `controller/clusterapi/client.go` is the only
place that reads the action.

**Reconciliation remembers nothing.** Anything that must survive a restart is in the CR status;
anything arriving from outside, including backend commands, arrives as an annotation.

**A chat-started run's reply is owed through `chat_triggers`, and so is its children's.** A
run admitted from a chat message links its claimed row; a run whose parent has a row gets a
follow-up row (`message_id` `run:<child id>`, `origin_message_id` set). A run admitted for an
alert receiver that names a chat channel gets an alert row (`message_id` `alert:<run id>`,
`thread_id` NULL until the search pass finds the alert's channel post or its window closes).
All three are written only inside `InsertRun`'s transaction (`linkChatTrigger`,
`linkChatFollowUp`, `linkChatAlertReply` in `backend/store/chat.go`). A run committed without its
row is a run whose end nobody is told about — never insert a run, or one of these rows, from
another path. An alert row's `thread_id` is set only by `ResolveChatThread` (`WHERE thread_id IS
NULL`, one winner, who alone reacts) or by `MarkChatRootPosted` after the fallback root post.

**A scheduled fire advances its schedule only inside `InsertRun`.** There is no scheduler
leader: every replica running the background loops fires due schedules, and what makes a slot
one run is `linkScheduleFire` (`backend/store/schedules.go`) — an `UPDATE … WHERE next_run_at =
<read> AND revision = <read>` in the run's own transaction, which rolls the run back when it
changes no row. A fire that admits nothing advances through the same fenced statement
(`AdvanceSchedule`). Never write `next_run_at` from another path, and keep it whole-second UTC:
the fence compares it for equality. `Replace` cancels the earlier runs only after its own run has
won the fence, or a replica that lost would cancel the winner's run.

**A resource lock is a registry entry, never a judgement, and every lock write takes the advisory
lock.** The backend never compares locks or holds a run back because of one. `SetLock`
(`backend/store/locks.go`) takes `pg_advisory_xact_lock(lockWriteKey)` and returns the live locks
of other runs with a lower `seq` from inside that transaction; that is what makes "the later of any
two locks sees the earlier one" true. Drop the advisory lock and two agents can each miss the
other. A lock row goes only four ways: its holder's `UnsetLocks` (`WHERE run_id = holder`), an
operator's admin `ForceUnsetLock` or `Retry`, the `runs_release_locks` trigger when the run ends (a failure
its controller will retry, `run_may_be_retried` in 0043, is not an end), and expiry plus the sweeper. Never add an agent path that removes another run's lock,
and never revive an expired lock's `seq`.

**A deferred run becomes a run only inside `InsertRun`.** `linkDeferredFire`
(`backend/store/deferred.go`), `UPDATE … SET state = 'submitted' WHERE id = $1 AND state =
'waiting'`, runs in the run's own transaction and rolls the run back when it changes no row.
Every replica's scheduler loop fires due rows, with no leader. Never write `state = 'submitted'`
from another path.

**A cancelled tree has no survivors, because a child's insert and the cancel take the same lock.**
`CancelTree` (`backend/store/tree.go`) finds a tree by `runs.lineage`, locks every run of it, ended
ones included, re-reads until a pass finds nothing new, and marks each with `tree_cancelled_at`.
`InsertRun` and `InsertDeferred` call `lockParent` first and refuse a marked parent. Never insert a
child or a deferred row without it, and never collapse the re-read into one pass: a child committed
while the first pass waited is not in its snapshot. The mark is not `cancel_requested_at`: it is set
on ended runs too, becomes a cancel request when a controller's own retry brings a `Failed` run back,
and is cleared only by an operator's `Retry`. `Cancel` still stops one run and leaves its children.

**A run that waits for runs is replaced, never resumed, and "done" is the work and not the run.** A
`deferred_runs` row with `wait_for_runs` (0041) fires when its parent has ended and every named run, and
every run that continues one, has settled (`unfinishedOf`, `settledRun` in `backend/store/deferred.go`;
the latter is `app.ResultSettled` in SQL, change them together). `give_up_at` ends only the wait for the
runs. It is stored as `waiting_runs`, which the version before does not fire, and read as `waiting`: use
`waitingStates` in SQL, never the literal. One per parent. `runs.readable_runs` is written only by
`InsertRun` and only grants reading; what a run's own token reads is `Access.reads` in `app/access.go`,
for REST and MCP alike. Never put a waited run's answer into the continuation's prompt.

**An alert's suppression window advances only inside `InsertRun`.** `linkAlertFire`
(`backend/store/alerts.go`) claims a run's alerts with `INSERT … ON CONFLICT (receiver_id,
fingerprint) DO UPDATE … WHERE suppressed_until <= now()`, in fingerprint order, in the run's own
transaction; a fingerprint it does not return was claimed by another run, and the whole insert rolls
back with `AlertSettledError`. That is what makes concurrent Alertmanager deliveries, across
replicas and HA peers, carry each alert in one run per window. Never write `suppressed_until` from
another path; the only other writes are deletes (an operator's "clear suppression", and retention of
rows long expired), which can cause an extra run and never a lost one. The delivery endpoint, like a
tracker trigger's, is outside `scoped`: it authenticates with the receiver's own `hla_` credential in app.

**An issue has one piece of work at a time, and only `linkTrackerFire` decides it.** A Jira rule's event
starts a run through a tracker trigger (`app/trackers.go`; `app/trackerjira.go` alone knows Jira's format).
`linkTrackerFire` (`backend/store/trackers.go`) runs in `InsertRun`, takes the trigger's row lock first, and
reads the issue's runs, their waiting deferred work and the limits in one statement: split it and a deferred
run being fired is seen by neither half. A child takes `tracker_trigger_id` and the issue from its parent's
row in the insert, so "busy" is the whole tree. The limits count `tracker_deliveries`, never `runs`: a
deleted run must not give the trigger another. The backend never calls the tracker, never logs or stores the
body, and serves nothing but deliveries under `/api/v1/hooks/`, the one prefix published to the internet.

**Telegram has one poller, a journal instead of history, and an allow-list.** Telegram refuses a
second concurrent `getUpdates`, so one API replica polls, holding a session advisory lock
(`HoldChatPoller`); correctness never rests on it — a batch's offset is confirmed only after every
message in it is journalled and handled, and the claim dedupes a redelivery. The Bot API cannot read
history, so `backend/telegram` records what it is shown in `chat_journal` and `Thread` reads that;
record only chats `Chat.Allows`, never log a journalled text. A Telegram integration cannot be
enabled with an empty `allowed_chats`: anyone on Telegram can message a bot.

**Run notes are never deleted row by row to bound their size, and `runs.lineage` has one writer.**
`run_notes` is partitioned by the owner run's `created_at`, one UTC day each, and space is reclaimed
only by dropping a whole partition (`DropExpiredNotePartitions` in `backend/store/notes.go`); a
`DELETE` of expired rows would leave the file at its peak size. Partitions are created standalone and
`ATTACH`ed, never `CREATE … PARTITION OF` (that locks `run_notes` exclusively), and every create or
drop takes `notePartitionKey` and sets `lock_timeout`. Never add a foreign key from `run_notes` to
`runs`: partition DDL would then lock `runs`. A note goes only three ways: its owner's
`delete_note` (`WHERE run_id = caller`), the `runs_delete_notes` trigger when the run is deleted, and
a partition drop. `lineage` is written only by `InsertRun`, from the parent row in the insert
statement, and a trigger refuses any change to it. A note's value is never logged at any level,
and never put into a prompt by the platform.

**Run analytics never affect a run, and outlive it.** `run_analytics` is filled by a background
loop (`backend/store/analytics.go`), never from the report path, and has no foreign key to `runs`.
Retention leaves its rows; only the operator's `DeleteRun` removes one. Space is freed only by
dropping a whole week (`DropAnalyticsPartitions`), which moves `analytics_state.dropped_before` in
the same transaction. `analytics_totals` only grows, and only in the statement that sets
`run_attempts.metered_at`, which is what counts an attempt once.

**A session's conversation has four writers, and a session is a person's.** `run_messages` is
written only by `AppendMessage`, `FetchMessages`, `RecordTurn` (`backend/store/sessions.go`), each
under the run's row lock, and by the `runs_session_end` trigger that marks what a run never answered
undelivered when it ends; a person's `seq` is gapless because `AppendMessage` raises
`runs.session_user_seq` under that lock. Never write a message from another path. The `messages` and
`closeSession` commands are functions of the run's columns, like `cancel`. Only a run created via
`api`, `mcp` or `ui` keeps a session (`sessionTransport` in `app/admission.go`), and a per-run token
can neither send nor close (`ErrSessionFromAgent`). Never log a message's or a reply's text.

**The audit log is never deleted row by row, and never has a month missing.** `audit_log` is
partitioned by UTC month (0030); retention (`HALIPHRON_AUDIT_RETENTION`, zero keeps everything)
only drops whole months, through `DropExpiredAuditPartitions` (`backend/store/auditlog.go`), which
records each drop in the same transaction. A record is appended inside the transaction it records,
run admission's included, so the current month and two ahead are created at startup in every mode
and by the maintenance loop; there is deliberately no default partition. Months are created
standalone and `ATTACH`ed under `auditPartitionKey`, like note partitions. The parent has no primary
key; never add a foreign key to or from it.

**A role limit only ever narrows, and `runs.allowed_roles` has one writer.** A token's
`allowed_roles` (NULL is every role, never with `admin`) is applied in `app` (`access.go`), never in
a listener: every use case that reads or acts on a run, role, schedule, deferred run or alert
receiver takes an `app.Access`, and a run it does not reach is `ErrNotFound`, not forbidden. A
limited token never reaches a run without a role. `runs.allowed_roles` is written only by
`InsertRun`, from the request for a root run and from the parent's row for a child, and a trigger
refuses any change; a per-run token is held to its run's value (`app.AccessOf`), so an agent cannot
start a role its team cannot. A schedule's fires use `schedules.allowed_roles`, the limit of whoever
last saved it. Never filter `SetLock`'s answer by role: the later of two locks must see the earlier.

**What an agent may start is recorded on its run, and an empty list is not "no list".**
`runs.startable_roles` (0042) is written only by `InsertRun`: the role's `canStart`, or, for a role
without one, the parent's value from the parent's row, so a role with no list is no way round. NULL is
any role and `'{}'` is none: read it with `pgArrayOrEmpty`, never `pgArray`, and never give `CanStart`
an `omitempty`. `submit` checks every child (`checkStartable`, `app/access.go`) from the parent's row and
before the role is looked up; only a deferred row's fire is exempt, because it runs under its parent's
own role. Any new way for an agent to start a run must pass it.

**Only an admin writes a role, or the one cluster an admin named.** There is no
`roles:write` scope: a role names plugins, an image and secrets, so editing any
part of it is running code with them. `AgentRole` manifests are the other way in
(`controller/rolemanifest`, `app/rolemanifests.go`, `cluster-api.md` §10c).
`clusters.role_source` is set only by `SetRoleSource`, never from a controller's
word. `roles.revision` is raised only by its trigger. When both sides changed the
API wins, but only over a revision that is not the manifest's own
(`manifest_revision`). The controller reads an `AgentRole` as a document, never
through the Go type, and dry-runs the write back: a dropped key would be sent up
as a change. Never log a role's spec. A repository chooses plugins only under
`trustRepositorySources: true`, and the backend writes that decision into every
lease.

**The list of allowed repositories is applied in `app`, in three places, and a list that cannot be read
is never "off".** `repository_policy` (0036) is written only by `PutRepositoryPolicy`, with its audit
record. Admission (`prepare`, after `Render`) checks every repository of the spec; `issue` reads the list
before `Lease` takes any row and fails a run off it with `FailLeasedRun` (`RepositoryNotAllowed`) before
any token is minted — that is what holds against a run queued before the list narrowed, and a retry, which
is not an admission; `LeaseGitCredential` mints only for repositories still allowed. Matching is
`run.RepoPolicy` (`backend/run/repopolicy.go`): https only, whole segments, case-folded, anything ambiguous
refused, never repaired. A new path that clones a repository, or puts a run in the queue, must pass one of
these. Refusals name the repository, never the list, and the list is readable only with `admin`.

**An antigravity run is held to its role by a hook, and never by `agy`'s own permissions.** `agy` ends a
headless turn on a call that needs approval, with exit 0, and ignores a hook that fails. So
`haliphron-entrypoint agy-hook` (`image/entrypoint/antigravity_policy.go`) answers every call `deny` or
`auto_approve` and turns its own failures into `deny`; the run is never started with
`--dangerously-skip-permissions`, `bypassPermissions` included. `agy` also runs whatever hooks and MCP
servers it finds where it starts, so under a role that does not trust the repository it starts outside
the work tree and gets no `--add-dir`. The stand-in in `test/image` proves none of this about a new `agy`
version: run the real CLI before raising it.

**In the image, `persist` runs right after the result exists** — what has been paid for is made
durable before anything else allowed to fail, so a retry never pays for the model twice.
`TestAFailureAfterTheAgentLeavesTheResultAlreadyInStorage` is what keeps that true.

**`Succeeded` means exit code 0 and nothing more.** Not "the task was solved". Wording in any
UI or report must reflect that, or the system systematically claims success it did not have.

## Before calling a change done

Four bugs fixed in December 2026 (#18 to #21) lived in `main` for weeks with every suite green. These are
the questions that would have found them:

1. **What does the second attempt find?** For anything a run holds, reports or costs, walk through: the
   pod evicted, the agent stopped at its timeout, a failure after `persist`, attempt 2 starting with the
   same Secret, and attempt 1's report arriving late.
2. **Is it absent, or only not seen?** The manager's client reads informer caches that do not move
   together, so its `NotFound` or empty list is not proof: ask `mgr.GetAPIReader()` before failing a run or
   reporting it stopped on the strength of one. In the same way, usage a CLI did not print is unknown, not
   zero: find where else the CLI keeps it, and log it when it cannot be found.
3. **What if the other goroutine comes between these two steps?** A lock around each step does not protect
   the sequence, and `-race` is silent about it. Where a background loop and a phase share state, write a
   test that holds one of them in the middle of its I/O and runs the other. Never make `persist` wait for
   an upload that has no deadline.
4. **Does the test double fail the way the real thing does?** The stand-in `claude` in the
   timeout test printed its result and then hung; the real CLI prints none when it is stopped, and its cost
   was lost. The controller's suite read the API server directly, so no cache ever lagged. Watch the real
   CLI fail, against a stub model API, before scripting its failure.
5. **Who else assumes the same?** A bug is a wrong assumption, and the place it surfaced is one of its
   uses. Search for the others: every caller, SQL trigger, credential in the same Secret, phase, runtime.
   Fix them or name them in the pull request. The 0.8.3 fix kept the git tokens and missed the MCP token
   beside them; `inputs` was skipped on a resumed attempt for a reason that held for every phase from
   `clone` to `mcp-verify`.

## Further reading

`docs/architecture.md` is the rationale for all of the above (section 7 for the pull model,
9.1–9.3 for the stores and the duplicate guard, 11 for the image, 14 for security, 19 for
phasing). The original requirements source, `agent-orkestrator.md`, was removed from the
repository in 353a500 and survives only in git history. Each of `controller/`, `dockerhost/`,
`image/`, `fake/`, `frontend/` and `deploy/` has a README with the rules specific to it.
