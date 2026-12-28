# The controller

The only haliphron component that runs inside a customer's cluster. It pulls
work over the [Cluster API](../docs/contracts/cluster-api.md), materialises it
into the [`AgentRun` CRD](../docs/contracts/agentrun-crd.md) and the Job that
executes it, receives the pod's completion report, and tells the control plane
what it saw.

Nothing connects inward. The backend has no route into this process, no
credential for this cluster and no way to create an object in it. That is not a
deployment detail — it is the assumption the rest of the design is built on, and
every awkward thing here (the long poll, the epoch, the two deadlines, the
reports that queue during an outage) is what it costs.

## Layout

| Path | What |
|---|---|
| `clusterapi/` | contract 1 as a client: transport, token, and the action a failure carries |
| `identity/` | the Ed25519 pair, its Secret, and the one-time registration |
| `lease/` | the long poll, and making a lease durable — its input files fetched first — before acknowledging it |
| `inputs/` | fetching a lease's input files into the spool and verifying them, shared with `dockerhost/` |
| `materialize/` | lease → Secret, ConfigMap, AgentRun, and the pruning read-back |
| `environments/` | this cluster's catalogue of agent environments (a PVC or an image volume per name), and which of them can be mounted now |
| `agentrun/` | the reconciler: the phase table, retries, cancellation, the finalizer, the TTL |
| `launcher/` | section 11 of the CRD contract, executable: the Job |
| `rolemanifest/` | `AgentRole` manifests and the installation's roles, kept saying the same thing (section 10c of the Cluster API) |
| `session/` | a session's messages, fetched onto the spool and handed to the pod's poll, and the rule for what state a session is in; shared with `dockerhost/` |
| `gitcredential/` | the pod's request for a fresh git token, relayed to the backend and kept nowhere; shared with `dockerhost/` |
| `report/` | the outbound queue, the ingest path and the heartbeat |
| `callback/` | the endpoint the agent pod posts its reports and session turns to, and reads its input files (`GET /inputs`), a session's messages (`GET /messages`) and a fresh git token (`GET /git-credential`) from |
| `spool/` | what a pod handed this controller until the backend has it, and, apart, the inputs fetched for a run until its pod has read them |
| `config/` | what the chart sets, and what the control plane overrides at runtime |
| `kmeta/` | the labels and owner reference every object the controller creates carries |

The contract tests live in [test/controller](../test/controller); this module
does not depend on `fake`, so what ships to a customer cannot carry a test
double.

## The rules

**Nothing starts before the acknowledgement.** The backend reassigns an
unacknowledged lease on the grounds that the work cannot have started. The Job
therefore waits for the ack, recorded as an annotation on the CR, and a run that
never gets one is discarded rather than launched. Without that, the one case
that matters — the ack was lost, the backend reassigned the run — ends with two
clusters running the same agent against the same branch.

**Reconciliation remembers nothing.** Everything that must survive a restart is
in the status; everything that arrives from outside, including the backend's
commands, arrives as an annotation. A cancellation held in a map would be
forgotten by a rescheduled pod, and commands have no acknowledgement by design,
so nobody would ever find out.

**A failure is acted on by its action, never by its status code.** Two
independently written sides always diverge on what a 409 means. `Problem.action`
is what removes the question, and [`clusterapi`](clusterapi/client.go) is the
only place that reads it.

**A lease with input files is acknowledged only once every one is spooled.**
The controller fetches each file from the backend, checks it against the size
and SHA-256 in the lease, and only then materialises and acks; the pod later
reads them from this controller over the callback, never from the backend. That
is what keeps the first rule and the outage rule both true for a run that has
attachments. A file the backend says is gone (`InputNotFound`, action fatal), or
bytes that do not match, refuse the lease with `MaterializationFailed`; a
backend that cannot be reached means no ack at all. The manifest goes into the
per-run Secret as `inputs.json` and nothing about inputs goes into the CR. Input
names and bytes are customer data: never logged, never in a rejection message,
never a metric label — an input is named by its position.

**The lease body is never logged, and neither is a git credential refresh.** They
are the two messages in the system carrying secret material in the clear. The
lease carries a git token (minted for the run by a GitHub App, or the operator's
stored one, not narrowed to the run), a model key and bearer capabilities on a
bucket prefix; the refresh carries a fresh git token. There is no debug mode that
prints either, and [a test](clusterapi/client_test.go) says so for the lease.

## Configuration

Set by the chart, all prefixed `HALIPHRON_`:

| Variable | Meaning |
|---|---|
| `BACKEND_URL` | the control plane's Cluster API root |
| `BOOTSTRAP_TOKEN` / `BOOTSTRAP_TOKEN_FILE` | the one-time registration token; the file form keeps it out of `kubectl describe` |
| `CLUSTER_NAME`, `CLUSTER_LABELS` | the identity and the placement facts |
| `AGENT_NAMESPACE`, `NAMESPACE` | where runs go, and where the controller's own Secret lives |
| `IDENTITY_SECRET` | the name of that Secret, which holds the Ed25519 pair |
| `AGENT_SERVICE_ACCOUNT` | the agent pods' ServiceAccount |
| `CALLBACK_URL`, `CALLBACK_ADDR` | where pods report, and where that is served |
| `SPOOL_PATH` | where what pods hand over waits for the control plane; a PVC by default |
| `RUN_URL_TEMPLATE` | the link back into the UI annotated on each `AgentRun`, `%s` for the run ID; empty is no annotation |
| `CAPACITY_SLOTS`, `RUNTIMES` | what this cluster will accept |
| `GRACE_SECONDS`, `DEADLINE_SLACK_SECONDS`, `STARTUP_DEADLINE_SECONDS` | the pod's shutdown budget, the Job's backstop, and how long a pod may fail to start |
| `PREFLIGHT_JOB` | dry-run the Job before acknowledging, to refuse quota and policy failures before anything is spent |
| `METRICS_ADDR`, `HEALTH_ADDR`, `LOG_LEVEL` | the listeners and the log level |
| `AGENT_ENVIRONMENTS`, `IMAGE_VOLUMES` | the catalogue of agent environments, and the operator's statement that this cluster mounts image volumes — without it an image environment is refused at startup |
| `ROLE_MANIFESTS` | read `AgentRole` manifests in the controller's namespace; off by default |
| `ARTIFACT_MAX_BYTES_PER_RUN` | how much one run may put on the spool |

The intervals — heartbeat, lease TTL, ack timeout, long poll ceiling — are
**not** here. They come from `/register` and may be replaced by any heartbeat,
because a value that drifts between installations means no two clusters agree on
what "stale" means.

## Running it

```
make controller-test    # unit tests under -race, then the contract tests
make controller-build   # the binary
make generate           # the CRD and this controller's RBAC, from the markers
```

The generated `config/rbac/role.yaml` is a ClusterRole because that is what
controller-gen emits. The chart is expected to bind it as a **Role** in the
agents namespace and a second one in the controller's own: the permissions on
Secrets and ConfigMaps are namespace-scoped by design, and `pods/log` is absent
on purpose — the pod uploads its own logs, and the controller must not become a
log delivery channel by accident.
