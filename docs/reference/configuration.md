# Configuration

All three processes are configured entirely from the environment. Every
variable is prefixed `HALIPHRON_`.

The Helm charts set these from their values; see the [Helm values
reference](helm-values.md) for the mapping. The Docker host controller has no
chart: its install script writes them into a `.env` file.

- Backend: [`backend/config/`](../../backend/config/)
- Controller: [`controller/config/`](../../controller/config/)
- Docker host controller: [`dockerhost/config/`](../../dockerhost/config/)

---

## Backend

### Listeners

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_MODE` | `all` | which listeners run: `all`, `api`, `mcp`, `cluster` |
| `HALIPHRON_PUBLIC_ADDR` | `:8080` | the REST API |
| `HALIPHRON_MCP_ADDR` | `:8081` | the MCP endpoint |
| `HALIPHRON_CLUSTER_ADDR` | `:8082` | the Cluster API |
| `HALIPHRON_METRICS_ADDR` | `:9090` | health probes, version and Prometheus metrics; served in every mode |

Exactly one release must serve `cluster` or `all`: the expiry scanners run
wherever the Cluster API does.

### Database

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_DSN` | — | PostgreSQL connection string; required |
| `HALIPHRON_DB_MAX_CONNS` | `16` | maximum open connections |
| `HALIPHRON_DB_IDLE_CONNS` | `4` | maximum idle connections |
| `HALIPHRON_DB_CONN_LIFETIME` | `1h` | connection maximum lifetime |
| `HALIPHRON_MIGRATE` | `true` | apply the schema at startup |

Every replica calls the migration; an advisory lock serialises them.

### Artifacts

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_ARTIFACT_MODE` | `relay` | `relay` or `object-store`; any other value refuses to start |
| `HALIPHRON_ARTIFACT_PATH` | `/var/lib/haliphron/artifacts` | the volume, in relay mode |
| `HALIPHRON_ARTIFACT_MAX_BYTES_PER_RUN` | `1073741824` (1 GiB) | per-run byte budget, enforced in the cluster |
| `HALIPHRON_ARTIFACT_RETAIN_LOGS` | `720h` (30 days) | |
| `HALIPHRON_ARTIFACT_RETAIN_RESULTS` | `4320h` (180 days) | |
| `HALIPHRON_ARTIFACT_RETAIN_ARTIFACTS` | `2160h` (90 days) | everything else |
| `HALIPHRON_ARTIFACT_TTL_MULTIPLIER` | `2` | artifact credential lifetime, as a multiple of the lease TTL |

In relay mode the backend's reaper walks the volume by prefix age. In
object-store mode these three retentions are rendered into ILM or S3 lifecycle
rules by the chart instead.

### Object storage

Object-store mode only. The process refuses to start in object-store mode
without an access key and a secret key.

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_S3_BUCKET` | `haliphron` | |
| `HALIPHRON_S3_REGION` | `us-east-1` | |
| `HALIPHRON_S3_ENDPOINT` | — | set for MinIO or any non-AWS endpoint |
| `HALIPHRON_S3_ACCESS_KEY` | — | |
| `HALIPHRON_S3_SECRET_KEY` | — | |
| `HALIPHRON_S3_SESSION_TOKEN` | — | |
| `HALIPHRON_S3_PATH_STYLE` | `false` | required by MinIO |

### Encryption

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_KEK_ID` | `default` | names the wrapping key |
| `HALIPHRON_KEK_FILE` | — | path to the key encryption key; checked first |
| `HALIPHRON_KEK` | — | the key itself: 32 bytes as base64 or hex, or a passphrase of at least 16 characters that a key is derived from (SHA-256) |

`HALIPHRON_KEK_FILE` is checked before `HALIPHRON_KEK`.

With no key at all, the backend starts and says so. Writing a managed secret
is then refused with `409 no_kek`, and nothing that needs one — a model key, the
git token, a role's secret variables — can be handed to a run. Referenced
secrets do not stand in: the backend never resolves a reference into a lease.

### The first admin token

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_BOOTSTRAP_TOKEN_FILE` | — | path to the token; checked first |
| `HALIPHRON_BOOTSTRAP_TOKEN` | — | the token itself |
| `HALIPHRON_BOOTSTRAP_TOKEN_TTL` | `0` | zero means no expiry |

Both forms are whitespace-trimmed. Empty means the installation already has a
token: nothing is written and nothing is said.

### Cluster protocol timings

Set here and handed to every controller at registration.

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_HEARTBEAT_INTERVAL_SECONDS` | `10` | how often a controller reports |
| `HALIPHRON_STALE_AFTER_SECONDS` | `90` | silence after which a cluster is `Unreachable` |
| `HALIPHRON_LEASE_TTL_SECONDS` | `120` | how long a lease is held |
| `HALIPHRON_ACK_TIMEOUT_SECONDS` | `60` | how long an unacknowledged lease is kept |
| `HALIPHRON_MAX_WAIT_SECONDS` | `30` | the long poll's ceiling |
| `HALIPHRON_MAX_LEASES_PER_POLL` | `10` | leases handed out in one poll |
| `HALIPHRON_MAX_ACK_EXPIRIES` | `5` | ack expiries before a run is failed |

`HALIPHRON_MAX_WAIT_SECONDS` is the number every proxy in front of the Cluster
API must tolerate on a read. Above 30 the process refuses to start.

### Controller version range

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_MIN_CONTROLLER_VERSION` | `0.1.0` | below this, a controller is told it is fatal |
| `HALIPHRON_MAX_CONTROLLER_VERSION` | `99.0.0` | above this, likewise |

### Run defaults

Filled in at admission when the request does not state them.

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_AGENT_IMAGE_CLAUDE_CODE`, `…_CODEX`, `…_OPENCODE`, `…_ANTIGRAVITY` | — | the image of each agent, by digest. The default agent's is required; a run of an agent without one is refused with `422`. The former `HALIPHRON_AGENT_IMAGE` stops the start |
| `HALIPHRON_AGENT_IMAGE_PULL_POLICY` | `IfNotPresent` | |
| `HALIPHRON_DEFAULT_AGENT` | `claude-code` | |
| `HALIPHRON_DEFAULT_MODEL` | `anthropic/claude-opus-5` | |
| `HALIPHRON_DEFAULT_TIMEOUT_SECONDS` | `3600` | |
| `HALIPHRON_RUN_TTL_SECONDS` | `86400` | how long a finished run's objects survive in the cluster |
| `HALIPHRON_MAX_INFRA_RETRIES` | `3` | controller-local retries per run, 0 to 10; the pause before each doubles from 30 s |
| `HALIPHRON_LOG_CHUNK_INTERVAL_SECONDS` | `5` | how often the pod uploads a log chunk |
| `HALIPHRON_OTLP_ENDPOINT` | — | passed to the pod |
| `HALIPHRON_AGENT_NODE_SELECTOR` | — | JSON object |
| `HALIPHRON_AGENT_TOLERATIONS` | — | JSON array |

### Limits

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_MAX_PROMPT_BYTES` | `524288` (512 KiB) | over this, admission answers 413 |
| `HALIPHRON_INPUT_MAX_FILES` | `10` | files attached to a chat request that are delivered to the agent, at most 32 |
| `HALIPHRON_INPUT_MAX_FILE_BYTES` | `10485760` (10 MiB) | one attached file, at most 100 MiB; a larger one is named in the prompt as not available |
| `HALIPHRON_INPUT_MAX_BYTES_PER_RUN` | `26214400` (25 MiB) | all attached files of one run together, at most 100 MiB |
| `HALIPHRON_MAX_RUN_DEPTH` | `8` | how deep agent-started runs may nest |
| `HALIPHRON_MAX_RUN_CHILDREN` | `10` | children one run may start |
| `HALIPHRON_IDEMPOTENCY_TTL` | `24h` | how long an `Idempotency-Key` is remembered |
| `HALIPHRON_RUN_TOKEN_TTL_MULTIPLIER` | `2` | per-run MCP token life, as a multiple of the run timeout |

The prompt ceiling follows from the Kubernetes Secret the prompt is delivered
in, which is capped at 1 MiB across all its keys together.

### Tool policy ceiling

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_TOOL_DENY` | — | comma-separated; a deny here cannot be lifted by a role |
| `HALIPHRON_TOOL_ALLOW` | — | comma-separated |

### Secret names

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_LLM_SECRET` | `llm-api-key` | the stored secret an older installation kept its single model key in. It becomes the model key `default` the first time keys are read; after that, keys are managed under Secrets → Model keys |
| `HALIPHRON_GIT_SECRET` | `git-token` | which stored secret carries the git credential; `<name>-github` and `<name>-gitlab` are tried first |
| `HALIPHRON_MCP_ENDPOINT` | — | the MCP URL written into a pod's `mcp.json` |

### GitHub App

Set these to give the App in the deployment rather than through the API; they
take precedence over a stored App. See [mint a token per run with a GitHub
App](../how-to/provide-run-credentials.md#mint-a-token-per-run-with-a-github-app).

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_GITHUB_APP_ID` | — | the App ID or client ID; unset means no App from the environment |
| `HALIPHRON_GITHUB_APP_PRIVATE_KEY_FILE` | — | path to the App's private key (PEM); read before `HALIPHRON_GITHUB_APP_PRIVATE_KEY` |
| `HALIPHRON_GITHUB_APP_PRIVATE_KEY` | — | the PEM itself |
| `HALIPHRON_GITHUB_APP_HOST` | `github.com` | a GitHub Enterprise Server host |
| `HALIPHRON_GITHUB_APP_ALLOW_WORKFLOWS` | `false` | grant `workflows: write`, without which a push changing `.github/workflows/` is refused |

An App id with a key that does not parse, or without a key encryption key,
refuses to start.

### Background work and logging

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_SWEEP_INTERVAL` | `5s` | the expiry scan: leases, acks, silent clusters, expired resource locks and deferred runs; it also places queued runs |
| `HALIPHRON_REAP_INTERVAL` | `1h` | the housekeeping loops: artifact retention (relay mode), run retention, note and audit log partitions and run analytics |
| `HALIPHRON_SCHEDULE_INTERVAL` | `10s` | how often due schedules and deferred runs are fired; the most a fire can be late |
| `HALIPHRON_RUN_RETENTION` | `0` (keep forever) | delete a run this long after it finished: a Go duration (`2160h`) or a number of days (`90d`); anything else refuses to start |
| `HALIPHRON_AUDIT_RETENTION` | `0` (keep forever) | drop the audit log's records once they are this old, a whole month at a time; same syntax, `0` or at least `720h` (`30d`), anything else refuses to start |
| `HALIPHRON_SESSION_MAX_IDLE_SECONDS` | `3600` | the longest idle timeout a role's [session](role-spec.md#session) may have; 60 to 86400 |
| `HALIPHRON_SESSION_MAX_LIFETIME_SECONDS` | `7200` | the longest lifetime a session may have; 300 to 86400 |
| `HALIPHRON_SESSION_MAX_TURNS` | `100` | the most turns a session may have; 2 to 1000 |
| `HALIPHRON_SESSION_MAX_OPEN` | `10` | how many sessions may be open at once; admission refuses one more with `429 session_limit`; 1 to 1000 |
| `HALIPHRON_NOTE_RETENTION` | `168h` | how long a run's [notes](mcp-tools.md#run-notes) stay readable, counted from the run's admission; `48h` to `720h`, anything else refuses to start |
| `HALIPHRON_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` |
| `HALIPHRON_LOG_FORMAT` | `json` | `json` or `text` |

`HALIPHRON_RUN_RETENTION` deletes the run and everything stored for it:
attempts, logs, result and artifacts. It is separate from the retention of
failed runs, which is not an environment variable: it is three days by default
and set on the UI's Settings page or with
[`PUT /api/v1/run-retention`](rest-api.md#run-retention). A failed run goes at
whichever of the two comes first. It counts from `finished_at`. Runs that
have not ended are never deleted. The scan runs where the Cluster API runs
(`HALIPHRON_MODE` `all` or `cluster`), in both artifact modes, and writes a
`run.deleted` audit record for every run it removes. The artifact retentions
above still apply on their own terms. A run can outlive its logs, but no
object outlives its run.

`HALIPHRON_AUDIT_RETENTION` drops the audit log's months. The log is
partitioned by UTC month, and a month is dropped whole once all of it is older
than the retention, which gives its disk space back, so a record is kept between
the retention and one month more. Each drop appends an
`audit_log.partition_dropped` record with the number of records it removed. It
is zero by default: the audit log is the record of what happened to runs that
run retention has already deleted, and it is kept until somebody chooses an age.
Months are created ahead of need at startup and every `HALIPHRON_REAP_INTERVAL`;
`haliphron_audit_log_partitions` and `haliphron_audit_log_bytes` show the result.

`HALIPHRON_NOTE_RETENTION` counts from a run's admission, not from its end. All
notes of one run expire together, and deleting a run deletes its notes at once.
Notes are stored in one partition per UTC day. A partition is dropped whole once
every run in it is older than the retention, which gives its disk space back to
the operating system. The partitions are created ahead of need and dropped every
`HALIPHRON_REAP_INTERVAL` where the Cluster API runs, and once at startup where
MCP is served.

### Mattermost bot

The bot is configured here or from the UI (Integrations → Mattermost, stored in
`chat_integrations`), never both. When `HALIPHRON_MATTERMOST_URL` is set, these
variables are the configuration: the UI shows it read-only and refuses a save
with `409 managed_by_environment`. When it is unset, the stored configuration is
used, and every replica checks it for a change every 15 seconds and restarts the
bot when it finds one. Either way the bot runs only in a process that serves the
public API (`HALIPHRON_MODE` `all` or `api`); any other mode logs a warning and
leaves it off.

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_MATTERMOST_URL` | — | the server, as a browser opens it; setting it enables the bot |
| `HALIPHRON_MATTERMOST_TOKEN_FILE` | — | path to the bot account's access token; checked first |
| `HALIPHRON_MATTERMOST_TOKEN` | — | the token itself |
| `HALIPHRON_MATTERMOST_ROLE` | — | required; the role every run from the bot is admitted under |
| `HALIPHRON_MATTERMOST_REPO` | — | the repository runs are pointed at; empty runs without one |
| `HALIPHRON_MATTERMOST_BASE_BRANCH` | — | needs `HALIPHRON_MATTERMOST_REPO` |
| `HALIPHRON_MATTERMOST_MAX_POST_RUNES` | `16383` | the server's post length limit; between 1000 and 65535 |
| `HALIPHRON_MATTERMOST_MAX_THREAD_BYTES` | `65536` | how much thread history is quoted into a prompt |
| `HALIPHRON_MATTERMOST_THREAD_WINDOW_MINUTES` | `240` | how long a thread keeps listening without a mention while one person talks to the bot; between 0 (never) and 10080 |
| `HALIPHRON_MATTERMOST_TRANSPORT` | `websocket` | `websocket` (the backend dials the server), `webhook` (the server calls `POST /api/v1/integrations/mattermost/webhook`) or `both` |
| `HALIPHRON_MATTERMOST_WEBHOOK_TOKEN_FILE` | — | path to the outgoing webhooks' tokens, one per line; checked first |
| `HALIPHRON_MATTERMOST_WEBHOOK_TOKEN` | — | the tokens themselves, separated by newlines or commas |

The process refuses to start when the URL is set and the token or the role is
missing, when the transport is not one of its values, and when a `webhook` or
`both` transport has no webhook token. A role that does not exist yet is only a
warning: every mention is refused until it is created.

The bot reacts to a request and, when the run ends, posts the agent's answer in
the thread and nothing else; there is no setting for it.
`HALIPHRON_MATTERMOST_REPLY_POLICY` and `HALIPHRON_MATTERMOST_RUN_URL` no longer
exist, and a deployment that still sets them is not refused: they are ignored. See [connect a Mattermost
bot](../how-to/connect-a-mattermost-bot.md).

### Slack bot

The Slack bot follows the same rule: configured here or from the UI
(Integrations → Slack), never both. When `HALIPHRON_SLACK_ENABLED` is `true`,
these variables are the configuration and the UI shows it read-only. It runs
only in a process that serves the public API. Slack is reached over Socket
Mode, a connection the backend opens, so nothing has to reach the backend.

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_SLACK_ENABLED` | `false` | turns the bot on; Slack needs no address, so nothing else can |
| `HALIPHRON_SLACK_API_URL` | — | the Web API's address; empty is `https://slack.com/api` |
| `HALIPHRON_SLACK_BOT_TOKEN_FILE` | — | path to the app's bot token (`xoxb-`); checked first |
| `HALIPHRON_SLACK_BOT_TOKEN` | — | the bot token itself |
| `HALIPHRON_SLACK_APP_TOKEN_FILE` | — | path to the app-level token (`xapp-`, `connections:write`); checked first |
| `HALIPHRON_SLACK_APP_TOKEN` | — | the app-level token itself |
| `HALIPHRON_SLACK_ROLE` | — | required; the role every run from the bot is admitted under |
| `HALIPHRON_SLACK_REPO` | — | the repository runs are pointed at; empty runs without one |
| `HALIPHRON_SLACK_BASE_BRANCH` | — | needs `HALIPHRON_SLACK_REPO` |
| `HALIPHRON_SLACK_MAX_POST_RUNES` | `4000` | the longest reply; between 1000 and 65535 |
| `HALIPHRON_SLACK_MAX_THREAD_BYTES` | `65536` | how much thread history is quoted into a prompt |
| `HALIPHRON_SLACK_THREAD_WINDOW_MINUTES` | `240` | how long a thread keeps listening without a mention while one person talks to the bot; between 0 (never) and 10080. Needs the channel message events in the app's manifest |

The process refuses to start when the bot is enabled and either token or the
role is missing, or when a value is not one of its values. See [connect a Slack
bot](../how-to/connect-a-slack-bot.md).

### Telegram bot

The Telegram bot follows the same rule: configured here or from the UI
(Integrations → Telegram), never both. When `HALIPHRON_TELEGRAM_ENABLED` is
`true`, these variables are the configuration and the UI shows it read-only. It
runs only in a process that serves the public API. The bot long-polls the Bot
API, a connection the backend opens, so nothing has to reach the backend; one
API replica polls at a time and the others stand by. Anyone can message a bot,
so it answers only in the chats listed in `HALIPHRON_TELEGRAM_ALLOWED_CHATS`.

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_TELEGRAM_ENABLED` | `false` | turns the bot on |
| `HALIPHRON_TELEGRAM_API_URL` | — | the Bot API's base address; empty is `https://api.telegram.org`. Set it only for a local Bot API server or a proxy |
| `HALIPHRON_TELEGRAM_BOT_TOKEN_FILE` | — | path to the bot token from @BotFather (`123456:ABC-…`); checked first |
| `HALIPHRON_TELEGRAM_BOT_TOKEN` | — | the bot token itself |
| `HALIPHRON_TELEGRAM_ROLE` | — | required; the role every run from the bot is admitted under |
| `HALIPHRON_TELEGRAM_REPO` | — | the repository runs are pointed at; empty runs without one |
| `HALIPHRON_TELEGRAM_BASE_BRANCH` | — | needs `HALIPHRON_TELEGRAM_REPO` |
| `HALIPHRON_TELEGRAM_ALLOWED_CHATS` | — | required; the chat ids the bot answers in, comma separated, whole numbers (`-1001234567890`; a private chat's id is the user's id), at most 256. A message from another chat is ignored, and its chat id is logged at info level |
| `HALIPHRON_TELEGRAM_MAX_POST_RUNES` | `4000` | the longest reply; between 1000 and 4096, Telegram's own limit |
| `HALIPHRON_TELEGRAM_MAX_THREAD_BYTES` | `65536` | how much topic history is quoted into a prompt |
| `HALIPHRON_TELEGRAM_THREAD_WINDOW_MINUTES` | `240` | how long a topic keeps listening without a mention while one person talks to the bot; between 0 (never) and 10080 |

The process refuses to start when the bot is enabled and the token, the role or
the allowed chats are missing, or when a value is not one of its values. See
[connect a Telegram bot](../how-to/connect-a-telegram-bot.md).

---

## Controller

### Required

The process refuses to start without all four.

| Variable | Meaning |
|---|---|
| `HALIPHRON_BACKEND_URL` | the control plane's Cluster API root; a trailing slash is trimmed |
| `HALIPHRON_CLUSTER_NAME` | this cluster's name |
| `HALIPHRON_CALLBACK_URL` | where agent pods post their completion report |
| `HALIPHRON_AGENT_NAMESPACE` | where agent Jobs are created |

`HALIPHRON_AGENT_NAMESPACE` falls back to the controller's own namespace, so
it is effectively required only when the two differ — which they should.

### Identity and registration

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_BOOTSTRAP_TOKEN_FILE` | — | the one-time registration token; keeps it out of `kubectl describe`. Wins over the variable |
| `HALIPHRON_BOOTSTRAP_TOKEN` | — | the same, as a variable |
| `HALIPHRON_IDENTITY_SECRET` | `haliphron-controller-identity` | the Secret holding the Ed25519 pair |
| `HALIPHRON_NAMESPACE` | the service account's namespace | where the controller's own Secret lives |
| `HALIPHRON_CLUSTER_LABELS` | — | `key=value` pairs, comma separated; reported at registration, not used for placement by this release |

When `HALIPHRON_NAMESPACE` is unset the controller reads
`/var/run/secrets/kubernetes.io/serviceaccount/namespace`.

### Capacity

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_CAPACITY_SLOTS` | `8` | concurrent runs this cluster accepts; maximum 256 |
| `HALIPHRON_RUNTIMES` | — | comma-separated agent types this cluster will run; empty runs every type |

A `HALIPHRON_CAPACITY_SLOTS` above 256 is a startup failure, not a clamp.

### Agent Jobs

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_AGENT_SERVICE_ACCOUNT` | — | the ServiceAccount agent pods run as |
| `HALIPHRON_GRACE_SECONDS` | `60` | the pod's shutdown budget |
| `HALIPHRON_DEADLINE_SLACK_SECONDS` | `600` | added to the run timeout for the Job's backstop |
| `HALIPHRON_STARTUP_DEADLINE_SECONDS` | `600` | how long a pod may fail to start before the run fails |
| `HALIPHRON_PREFLIGHT_JOB` | `true` | check the cluster can create a Job before accepting work |
| `HALIPHRON_ARTIFACT_MAX_BYTES_PER_RUN` | `1073741824` (1 GiB) | per-run byte budget |

After `HALIPHRON_STARTUP_DEADLINE_SECONDS`, a pod that has not started fails
the run. A permanent `ImagePullBackOff` ends there rather than waiting.

### Role manifests

| Variable | Default | Notes |
|---|---|---|
| `HALIPHRON_ROLE_MANIFESTS` | `false` | watch `AgentRole` manifests in the controller's own namespace; needs the `agentroles` CRD and `HALIPHRON_NAMESPACE` |

### Agent environments

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_AGENT_ENVIRONMENTS` | — | the catalogue of agent environments: a JSON list of `{name, pvc: {claimName}}` or `{name, image: {reference, pullPolicy, pullSecrets}}` |
| `HALIPHRON_IMAGE_VOLUMES` | `false` | states that this cluster mounts Kubernetes image volumes; without it an `image` entry refuses to start |

A catalogue with any defect — an invalid or repeated name, an entry with no
source or with both, an unknown field — refuses to start, rather than starting
with part of it. Only names in the catalogue are ever mounted.

### Callback, spool and links

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_CALLBACK_ADDR` | `:8083` | where the callback endpoint is served |
| `HALIPHRON_SPOOL_PATH` | `/var/lib/haliphron/spool` | where reports queue during a control-plane outage |
| `HALIPHRON_RUN_URL_TEMPLATE` | — | how a run's UI link is built |

Reports queue in the spool while the control plane is unreachable. It needs
durable storage.

### Observability

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_METRICS_ADDR` | `:9090` | Prometheus metrics |
| `HALIPHRON_HEALTH_ADDR` | `:8081` | health probes |
| `HALIPHRON_LOG_LEVEL` | `info` | |

---

## Docker host controller

The second runtime, one Docker host. A name it shares with the Kubernetes
controller keeps that controller's meaning; the defaults are not always the
same.

### Required

| Variable | Meaning |
|---|---|
| `HALIPHRON_BACKEND_URL` | the control plane's Cluster API root; a trailing slash is trimmed |
| `HALIPHRON_CLUSTER_NAME` | this host's name, as a cluster |
| `HALIPHRON_AGENT_DNS` | the resolvers agent containers use, comma or space separated IP addresses. Not defaulted: the firewall allows exactly these |
| `HALIPHRON_NETCHECK_IMAGE` | the image the network check probes from, normally the agent image; needs `curl`. Not required with `HALIPHRON_INSECURE_SKIP_NETCHECK` |

### Identity and registration

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_BOOTSTRAP_TOKEN_FILE` | — | the one-time registration token; wins over the variable |
| `HALIPHRON_BOOTSTRAP_TOKEN` | — | the same, as a variable |
| `HALIPHRON_CLUSTER_LABELS` | — | `key=value` pairs, comma separated; reported at registration, not used for placement by this release |
| `HALIPHRON_CAPACITY_SLOTS` | `4` | concurrent runs this host accepts; maximum 256 |
| `HALIPHRON_RUNTIMES` | — | comma-separated agent types this host will run; empty runs every type |

The key pair is kept in `identity.json` under the state directory.

### Host layout

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_STATE_DIR` | `/var/lib/haliphron` | the SQLite state (`state.db`), the identity and the single-instance lock |
| `HALIPHRON_RUN_DIR` | `/run/haliphron` | each attempt's secret and role files; must be a tmpfs, so the git token never touches a disk |
| `HALIPHRON_SPOOL_PATH` | `<state dir>/spool` | where reports queue during a control-plane outage |
| `HALIPHRON_DISK_PATH` | the state directory | the filesystem whose free space is measured |
| `HALIPHRON_DOCKER_HOST` | `unix:///var/run/docker.sock` | the Docker daemon |
| `HALIPHRON_DOCKER_CONFIG` | `/root/.docker/config.json` | registry credentials for pulling agent images |

The state and run directories are bind-mounted into the controller's container
at the same path as on the host, because the daemon resolves the paths it
mounts into agent containers on the host.

### Agents network

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_AGENT_NETWORK` | `haliphron-agents` | the Docker network agent containers join |
| `HALIPHRON_AGENT_SUBNET` | `172.31.250.0/24` | its IPv4 subnet; the first host address is the gateway |
| `HALIPHRON_AGENT_BRIDGE` | `br-haliphron` | the bridge interface's name |
| `HALIPHRON_CALLBACK_ADDR` | `<gateway>:8083` | where the callback endpoint is served |
| `HALIPHRON_CALLBACK_URL` | `http://<callback addr>` | what agent containers are told to post their report to |

### Agent containers

Limits the run's spec does not carry, and the size of a run whose spec states
none.

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_AGENT_PIDS_LIMIT` | `4096` | |
| `HALIPHRON_AGENT_NOFILE` | `65536` | open-file limit |
| `HALIPHRON_AGENT_LOG_DRIVER` | `local` | |
| `HALIPHRON_AGENT_LOG_MAX_SIZE` | `10m` | |
| `HALIPHRON_AGENT_LOG_MAX_FILE` | `2` | |
| `HALIPHRON_AGENT_DEFAULT_CPU` | `2` | |
| `HALIPHRON_AGENT_DEFAULT_MEMORY` | `4Gi` | |
| `HALIPHRON_AGENT_DEFAULT_EPHEMERAL_STORAGE` | `10Gi` | |
| `HALIPHRON_GRACE_SECONDS` | `60` | the container's shutdown budget |
| `HALIPHRON_DEADLINE_SLACK_SECONDS` | `600` | added to the run timeout for the backstop |
| `HALIPHRON_STARTUP_DEADLINE_SECONDS` | `600` | how long a container may fail to start before the run fails |
| `HALIPHRON_ARTIFACT_MAX_BYTES_PER_RUN` | `1073741824` (1 GiB) | per-run byte budget, when the lease does not state one |

### Capacity and disk

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_RESERVE_CPU` | `1` | kept back for the OS, the daemon and the controller |
| `HALIPHRON_RESERVE_MEMORY` | `2Gi` | likewise |
| `HALIPHRON_DISK_FLOOR` | `20Gi` | below this much free disk, no new leases |
| `HALIPHRON_DISK_CRITICAL` | `5Gi` | below this, a warning on every heartbeat; running runs are not killed |
| `HALIPHRON_IMAGE_KEEP` | `3` | most recently used agent images that image collection always keeps |

Sizes take `Ki`, `Mi`, `Gi` or `Ti`, or a plain number of bytes.

### Network check

The host takes no work until a probe container on the agents network has shown
that the isolation holds: the callback reachable; the host's other ports, the
cloud metadata address and other agents blocked.

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_NETCHECK_INTERVAL_SECONDS` | `600` | how often the check runs again |
| `HALIPHRON_NETCHECK_PUBLIC_URL` | — | a URL that must be reachable, such as the git host |
| `HALIPHRON_NETCHECK_BLOCKED` | — | further hosts or `host:port` targets that must be blocked, comma or space separated |
| `HALIPHRON_CONTROL_PLANE_HOST` | — | the address the control plane's published ports answer on when it shares the host; empty means it does not, and its ports are not checked |
| `HALIPHRON_CONTROL_PLANE_PORTS` | `8080,8081,8082,9090,5432` | the control plane's ports that must be blocked |
| `HALIPHRON_CONTROL_PLANE_MCP` | — | `host:port` of the control plane's MCP endpoint as an agent reaches it on this host; must be reachable, and is removed from the ports that must be blocked |
| `HALIPHRON_INSECURE_SKIP_NETCHECK` | `false` | development only: no check, and the host registers with the label `haliphron.io/insecure-network=true` |

### Observability

| Variable | Default | Meaning |
|---|---|---|
| `HALIPHRON_METRICS_ADDR` | `127.0.0.1:9091` | Prometheus metrics |
| `HALIPHRON_HEALTH_ADDR` | `127.0.0.1:8084` | health probes |
| `HALIPHRON_LOG_LEVEL` | `info` | |
