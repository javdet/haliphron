# Helm values

Two charts. They are versioned and upgraded independently, and a version
divergence between them is a normal state.

| Chart | Installed | What it installs |
|---|---|---|
| [`haliphron`](#the-control-plane-chart) | once | the backend, its Service and ingresses, optionally the frontend, PostgreSQL and MinIO |
| [`haliphron-runtime`](#the-runtime-chart) | in every target cluster | the controller, the `AgentRun` and `AgentRole` CRDs, the agents' namespace and the RBAC for both |

Sources: [`deploy/charts/haliphron/values.yaml`](../../deploy/charts/haliphron/values.yaml)
and [`deploy/charts/haliphron-runtime/values.yaml`](../../deploy/charts/haliphron-runtime/values.yaml).

Values map onto the environment variables in the [configuration
reference](configuration.md).

---

## The control-plane chart

### Image

| Value | Default |
|---|---|
| `image.registry` | `""` |
| `image.repository` | `javdet/haliphron-backend` |
| `image.tag` | `""` — empty means the chart's `appVersion` |
| `image.digest` | `""` — wins over `tag` |
| `image.pullPolicy` | `IfNotPresent` |
| `imagePullSecrets` | `[]` |
| `nameOverride`, `fullnameOverride` | `""` |

An empty `image.registry` means Docker Hub, which is where CI publishes.

### Backend

| Value | Default | Notes |
|---|---|---|
| `backend.mode` | `all` | `all`, `api`, `mcp` or `cluster` |
| `backend.replicaCount` | `1` | |
| `backend.migrate` | `true` | apply the schema at startup |
| `backend.logLevel` | `info` | `debug`, `info`, `warn`, `error` |
| `backend.logFormat` | `json` | `json` or `text` |
| `backend.sweepInterval` | `5s` | the expiry scan: leases, acks, silent clusters, expired resource locks and deferred runs |
| `backend.reapInterval` | `1h` | the housekeeping loops: artifact retention (relay mode), run retention, note and audit log partitions and run analytics |
| `backend.scheduleInterval` | `10s` | how often due schedules and deferred runs are fired, and so how late a fire may be; empty is `10s` |
| `backend.runRetention` | `""` | delete a run this long after it finished, e.g. `2160h` or `90d`; empty keeps runs forever, and the install notes warn about it. Failed runs have their own, shorter retention (3 days by default), set in the UI |
| `backend.auditRetention` | `""` | drop the audit log's records once they are this old, a whole month at a time; `0` or at least `720h` (`30d`); empty keeps every record |
| `backend.noteRetention` | `""` | how long a run's notes stay readable by the runs below it, from the run's admission; `48h` to `720h`, empty is `168h` |
| `backend.terminationGracePeriodSeconds` | `60` | |
| `backend.extraEnv`, `backend.extraEnvFrom` | `[]` | |
| `backend.extraVolumes`, `backend.extraVolumeMounts` | `[]` | |

`backend.mode` is part of the Service selector, so two releases installed
against the same database do not select each other's pods. Exactly one release
must serve `cluster` or `all`.

### Database

| Value | Default |
|---|---|
| `database.dsn` | `""` |
| `database.existingSecret` | `""` |
| `database.existingSecretKey` | `dsn` |
| `database.maxConns` | `16` |
| `database.idleConns` | `4` |
| `database.connLifetime` | `1h` |

`existingSecret` wins over `dsn`. With neither, the DSN is derived from the
bundled PostgreSQL; with neither and `postgresql.enabled` false, the chart
refuses to render. A value passed here is written to a Secret
by the chart **and** kept in the release's own storage, where `helm get
values` reads it.

### Artifacts

| Value | Default | Notes |
|---|---|---|
| `artifacts.mode` | `relay` | `relay` or `object-store`; anything else is a render failure |
| `artifacts.pvc.enabled` | `true` | |
| `artifacts.pvc.accessMode` | `ReadWriteOnce` | |
| `artifacts.pvc.size` | `50Gi` | |
| `artifacts.pvc.storageClass` | `""` | |
| `artifacts.pvc.existingClaim` | `""` | |
| `artifacts.mountPath` | `/var/lib/haliphron/artifacts` | |
| `artifacts.maxBytesPerRun` | `1Gi` | a plain number of bytes or a `Ki`, `Mi`, `Gi` or `Ti` quantity |
| `artifacts.retention.logs` | `720h` | 30 days |
| `artifacts.retention.results` | `4320h` | 180 days |
| `artifacts.retention.artifacts` | `2160h` | 90 days |

The chart refuses to render relay mode with `artifacts.pvc.enabled` off and no
`existingClaim`, and relay mode with more than one `backend.replicaCount` on a
`ReadWriteOnce` claim. Object-store mode needs `objectStorage.accessKey`,
`objectStorage.existingSecret` or `minio.enabled`.

### Object storage

| Value | Default |
|---|---|
| `objectStorage.bucket` | `haliphron` |
| `objectStorage.region` | `us-east-1` |
| `objectStorage.endpoint` | `""` |
| `objectStorage.pathStyle` | `false` |
| `objectStorage.accessKey`, `objectStorage.secretKey`, `objectStorage.sessionToken` | `""` |
| `objectStorage.existingSecret` | `""` |
| `objectStorage.existingSecretAccessKeyKey` | `accessKey` |
| `objectStorage.existingSecretSecretKeyKey` | `secretKey` |

### Encryption

| Value | Default | Notes |
|---|---|---|
| `encryption.keyId` | `default` | |
| `encryption.autoGenerate` | `true` | generates 32 random bytes on the first install only |
| `encryption.key` | `""` | |
| `encryption.existingSecret` | `""` | |
| `encryption.existingSecretKey` | `kek` | |

`encryption.key` together with `encryption.existingSecret` is a render
failure, not a resolution, and so is an `encryption.key` under 16 characters.

The generated key is read back on every later render, so `helm upgrade` does
not rotate it. `helm template` cannot perform the read-back; under GitOps, set
`existingSecret` or `key` and leave `autoGenerate` off.

`helm uninstall` leaves the Secret behind (`helm.sh/resource-policy: keep`).

### The first admin token

| Value | Default | Notes |
|---|---|---|
| `bootstrapToken.enabled` | `true` | |
| `bootstrapToken.value` | `""` | |
| `bootstrapToken.existingSecret` | `""` | |
| `bootstrapToken.existingSecretKey` | `token` | |
| `bootstrapToken.ttl` | `""` | empty means no expiry |

`bootstrapToken.value` together with `bootstrapToken.existingSecret` is a
render failure, and so is a `bootstrapToken.value` under 16 characters. A
generated token is `hlt_` and 32 random characters, read back on every later
render like the key.

The token is installed once, by digest. A revoked or expired bootstrap row is
not reinstated on the next start.

### Agent defaults

| Value | Default |
|---|---|
| `agent.images.claude-code` | `javdet/haliphron-agent-claude-code:{{ .Chart.AppVersion }}`, rendered with `tpl` |
| `agent.images.codex` | `javdet/haliphron-agent-codex:{{ .Chart.AppVersion }}`, likewise |
| `agent.images.opencode` | `javdet/haliphron-agent-opencode:{{ .Chart.AppVersion }}`, likewise |
| `agent.images.antigravity` | `javdet/haliphron-agent-antigravity:{{ .Chart.AppVersion }}`, likewise |
| `agent.imagePullPolicy` | `IfNotPresent` |
| `agent.nodeSelector` | `{}` |
| `agent.tolerations` | `[]` |
| `agent.defaultModel` | `anthropic/claude-opus-5` |
| `agent.defaultAgentType` | `claude-code` |
| `agent.timeoutSeconds` | `3600` |

An agent whose image is empty is one this installation does not run: a request
for it is refused with `422`, unless its role names an `image`. An empty image
for `agent.defaultAgentType` is a render failure, and so are a key that is not
an agent and the former `agent.image`.
| `agent.ttlSeconds` | `86400` |
| `agent.maxInfraRetries` | `3` — 0 to 10; the pause before each retry doubles from 30 s |
| `agent.maxRunDepth` | `4` — the backend's own default, without the chart, is 8 |
| `agent.maxRunChildren` | `10` |
| `agent.maxPromptBytes` | `0` — keeps the backend's own limit |
| `agent.inputs.maxFiles` | `0` — keeps the backend's own limit, 10 files; at most 32 |
| `agent.inputs.maxFileBytes` | `0` — keeps the backend's own limit, 10 MiB; at most 100 MiB |
| `agent.inputs.maxBytesPerRun` | `0` — keeps the backend's own limit, 25 MiB; at most 100 MiB |
| `agent.logChunkIntervalSeconds` | `5` |
| `agent.otlpEndpoint` | `""` |
| `agent.toolPolicy.allow`, `agent.toolPolicy.deny` | `[]` |

`agent.inputs` bounds the files attached to a chat request that are delivered
to the agent under `/workspace/.haliphron/inputs/`. A file over a cap is named
in the prompt as not available instead.

`agent.toolPolicy` is the installation's policy ceiling. A deny here cannot be
lifted by a role.

`agent.nodeSelector` and `agent.tolerations` decide where **agent pods** land,
and they are set on this chart rather than on the runtime chart: placement
travels in the lease, and the spec the controller materialises is rendered by
the control plane. A role's own `nodeSelector` and `tolerations` replace these
outright rather than merging with them.

### Secret names

| Value | Default |
|---|---|
| `secretNames.llmApiKey` | `llm-api-key` |
| `secretNames.gitToken` | `git-token` |
| `githubApp.enabled` | `false` |
| `githubApp.appId` | `""` |
| `githubApp.host` | `""` (github.com) |
| `githubApp.allowWorkflows` | `false` |
| `githubApp.existingSecret` | `""`: the Secret with the App's private key; required when enabled |
| `githubApp.privateKeyKey` | `private-key.pem` |

These name entries in the backend's own secret store, not Kubernetes Secrets.

### Cluster protocol

| Value | Default | Notes |
|---|---|---|
| `clusterProtocol.timings.heartbeatIntervalSeconds` | `0` | 0 keeps the contract default, 10 |
| `clusterProtocol.timings.staleAfterSeconds` | `0` | contract default 90 |
| `clusterProtocol.timings.leaseTTLSeconds` | `0` | contract default 120 |
| `clusterProtocol.timings.ackTimeoutSeconds` | `0` | contract default 60 |
| `clusterProtocol.timings.maxWaitSeconds` | `0` | contract default 30 |
| `clusterProtocol.timings.maxLeasesPerPoll` | `0` | contract default 10 |
| `clusterProtocol.timings.artifactTTLMultiplier` | `0` | contract default 2 |
| `clusterProtocol.minControllerVersion` | `0.1.0` | |
| `clusterProtocol.maxControllerVersion` | `99.0.0` | |

`maxWaitSeconds` is the value every proxy in front of the cluster entrypoint
must tolerate on a read. The chart refuses to render an ingress or route
timeout below it.

### Limits

| Value | Default |
|---|---|
| `mcpEndpoint` | `""` — the MCP URL as an agent pod reaches it; needed for `run_agent` from inside a run, and so for the chat bot's `classificator`. Agent egress excludes RFC1918, so this is a public hostname |
| `limits.runTokenTTLMultiplier` | `2` |
| `limits.idempotencyTTL` | `24h` |
| `limits.maxAckExpiries` | `0` — contract default 5 |

### Mattermost bot

| Value | Default | Notes |
|---|---|---|
| `mattermost.enabled` | `false` | needs `backend.mode` `all` or `api` |
| `mattermost.url` | `""` | required when enabled |
| `mattermost.role` | `""` | required when enabled; anyone who can reach the bot can use it |
| `mattermost.repo` | `""` | empty runs without a repository |
| `mattermost.baseBranch` | `""` | needs `mattermost.repo` |
| `mattermost.token` | `""` | written to the credentials Secret |
| `mattermost.existingSecret` | `""` | preferred over `token` |
| `mattermost.existingSecretKey` | `token` | |
| `mattermost.maxPostRunes` | `16383` | |
| `mattermost.maxThreadBytes` | `65536` | |
| `mattermost.threadWindowMinutes` | `240` | how long a thread keeps listening without a mention; `0` is never |
| `mattermost.transport` | `websocket` | `websocket`, `webhook` or `both` |
| `mattermost.webhookToken` | `""` | the outgoing webhooks' tokens, one per line; written to the credentials Secret |
| `mattermost.existingSecretWebhookKey` | `webhookToken` | the key of `mattermost.existingSecret` holding the webhook tokens |

These values are one of two ways to configure the bot. The other is the UI
(Integrations → Mattermost), which needs no rollout and keeps the tokens with
the other managed secrets. Leave `mattermost.enabled` off to use the UI; while
it is on, the UI shows this configuration read-only.

Exactly one of `mattermost.token` and `mattermost.existingSecret` must be set.
The token is mounted as a file at `/haliphron/mattermost/`. It is read once at
startup, so a token rotated inside an existing Secret needs a rollout restart.
With `mattermost.transport` `webhook` or `both`, the chart refuses to render
without the webhook tokens, taken from `mattermost.existingSecret` under
`mattermost.existingSecretWebhookKey` when that is set and from
`mattermost.webhookToken` otherwise; they are mounted beside the bot's token.
The webhook transport needs the Mattermost server to reach the public API, and
fires only in public channels. With `networkPolicy.enabled`, the Mattermost
server has to be added to `networkPolicy.egressTo` for the WebSocket, and its
traffic admitted by `networkPolicy.ingressFrom` for the webhook.

### Slack bot

| Value | Default | Notes |
|---|---|---|
| `slack.enabled` | `false` | needs `backend.mode` `all` or `api` |
| `slack.apiURL` | `""` | empty is `https://slack.com/api` |
| `slack.role` | `""` | required when enabled; anyone who can reach the app can use it |
| `slack.repo` | `""` | empty runs without a repository |
| `slack.baseBranch` | `""` | needs `slack.repo` |
| `slack.botToken` | `""` | `xoxb-`; written to the credentials Secret |
| `slack.appToken` | `""` | `xapp-`; written to the credentials Secret |
| `slack.existingSecret` | `""` | preferred over the literals |
| `slack.existingSecretBotTokenKey` | `botToken` | |
| `slack.existingSecretAppTokenKey` | `appToken` | |
| `slack.maxPostRunes` | `4000` | |
| `slack.maxThreadBytes` | `65536` | |
| `slack.threadWindowMinutes` | `240` | how long a thread keeps listening without a mention; `0` is never |

As with Mattermost, the UI (Integrations → Slack) is the other way to configure
the bot, and is read-only while `slack.enabled` is on. Either
`slack.existingSecret` or both literal tokens must be set, never both. The
tokens are mounted as files at `/haliphron/slack/` and read once at startup.
Socket Mode needs egress to `slack.com` and `wss-*.slack.com`; nothing calls
in.

### Telegram bot

| Value | Default | Notes |
|---|---|---|
| `telegram.enabled` | `false` | needs `backend.mode` `all` or `api` |
| `telegram.apiURL` | `""` | the Bot API's base address; empty is `https://api.telegram.org`. Set it only for a local Bot API server or a proxy |
| `telegram.role` | `""` | required when enabled; anyone who can reach the bot can use it |
| `telegram.repo` | `""` | empty runs without a repository |
| `telegram.baseBranch` | `""` | needs `telegram.repo` |
| `telegram.allowedChats` | `[]` | required when enabled, at least one; Telegram chat ids such as `"-1001234567890"` (a private chat's id is the user's id). Quote them |
| `telegram.botToken` | `""` | from @BotFather, `123456:ABC-…`; written to the credentials Secret |
| `telegram.existingSecret` | `""` | preferred over the literal |
| `telegram.existingSecretBotTokenKey` | `botToken` | |
| `telegram.maxPostRunes` | `4000` | at most `4096`, Telegram's own limit |
| `telegram.maxThreadBytes` | `65536` | |
| `telegram.threadWindowMinutes` | `240` | how long a topic keeps listening without a mention; `0` is never |

As with the other bots, the UI (Integrations → Telegram) is the other way to
configure it, and is read-only while `telegram.enabled` is on. Either
`telegram.existingSecret` or `telegram.botToken` must be set, never both. The
token is mounted as a file at `/haliphron/telegram/` and read once at startup.
The chart refuses an enabled bot with an empty `telegram.allowedChats`, an entry
that is not an integer, or a `maxPostRunes` over 4096. The bot long-polls the
Bot API: it needs egress to `api.telegram.org` (or `telegram.apiURL`), and
nothing calls in. Only one API replica polls at a time; the others stand by.
Make the bot an administrator of a supergroup with Topics enabled, so it sees
every message. See [connect a Telegram bot](../how-to/connect-a-telegram-bot.md).

### Frontend

| Value | Default |
|---|---|
| `frontend.enabled` | `false` |
| `frontend.image.repository` | `javdet/haliphron-frontend` |
| `frontend.image.registry`, `.tag`, `.digest` | `""` |
| `frontend.image.pullPolicy` | `IfNotPresent` |
| `frontend.replicaCount` | `1` |
| `frontend.service.type` | `ClusterIP` |
| `frontend.service.port` | `80` |
| `frontend.service.annotations` | `{}` |
| `frontend.cspConnectSrc` | `'self'` |
| `frontend.resources.requests.cpu` | `10m` |
| `frontend.resources.requests.memory` | `32Mi` |
| `frontend.resources.limits.memory` | `64Mi` |
| `frontend.podAnnotations`, `.nodeSelector`, `.affinity` | `{}` |
| `frontend.tolerations` | `[]` |

Enabling the frontend points the `api` entrypoint at the UI, which proxies
`/api` through to the backend. It needs `backend.mode` `all` or `api`; in any
other mode it is a render failure.

### Service and networking

| Value | Default |
|---|---|
| `service.type` | `ClusterIP` |
| `service.annotations` | `{}` |
| `service.ports.api` | `8080` |
| `service.ports.mcp` | `8081` |
| `service.ports.cluster` | `8082` |
| `service.ports.health` | `9090` |

Three entrypoints — `api`, `mcp`, `cluster` — each exposable as an Ingress or
as an `HTTPRoute`, independently.

| Value | Default |
|---|---|
| `ingress.<entrypoint>.enabled` | `false` |
| `ingress.<entrypoint>.className` | `nginx` |
| `ingress.<entrypoint>.annotations` | `{}`, except `cluster` |
| `ingress.<entrypoint>.host` | `haliphron.example.com`, `mcp.haliphron.example.com`, `clusters.haliphron.example.com` |
| `ingress.<entrypoint>.path` | `/` |
| `ingress.<entrypoint>.pathType` | `Prefix` |
| `ingress.<entrypoint>.tls` | `[]` |

`ingress.cluster.annotations` defaults to `proxy-read-timeout: "120"` and
`proxy-send-timeout: "120"`.

| Value | Default |
|---|---|
| `httpRoute.apiVersion` | `gateway.networking.k8s.io/v1` |
| `httpRoute.<entrypoint>.enabled` | `false` |
| `httpRoute.<entrypoint>.parentRefs` | `[]` — a route with none is a render failure |
| `httpRoute.<entrypoint>.hostnames` | as for `ingress` |
| `httpRoute.<entrypoint>.matches` | `PathPrefix: /` |
| `httpRoute.<entrypoint>.timeouts` | `{}`, except `cluster` |
| `httpRoute.<entrypoint>.annotations`, `.labels`, `.filters` | `{}` / `[]` |

`httpRoute.cluster.timeouts` defaults to `request: 120s` and
`backendRequest: 120s`. Leaving it unset is a render failure, not a default.

The chart writes routes and never writes a Gateway.

### Scheduling, resources and security

| Value | Default |
|---|---|
| `resources.requests.cpu` | `100m` |
| `resources.requests.memory` | `256Mi` |
| `resources.limits.memory` | `1Gi` |
| `autoscaling.enabled` | `false` |
| `autoscaling.minReplicas` | `2` |
| `autoscaling.maxReplicas` | `10` |
| `autoscaling.targetCPUUtilizationPercentage` | `70` |
| `autoscaling.targetMemoryUtilizationPercentage` | `""` |
| `podDisruptionBudget.enabled` | `true` |
| `podDisruptionBudget.minAvailable` | `1` |
| `podDisruptionBudget.maxUnavailable` | `""` |
| `serviceAccount.create` | `true` |
| `serviceAccount.name`, `.annotations` | `""` / `{}` |
| `serviceAccount.automountServiceAccountToken` | `false` |
| `podSecurityContext.runAsNonRoot` | `true` |
| `podSecurityContext.runAsUser`, `.runAsGroup`, `.fsGroup` | `65532` |
| `podSecurityContext.seccompProfile.type` | `RuntimeDefault` |
| `securityContext.allowPrivilegeEscalation`, `.privileged` | `false` |
| `securityContext.readOnlyRootFilesystem` | `true` |
| `securityContext.capabilities.drop` | `["ALL"]` |
| `podAnnotations`, `podLabels`, `nodeSelector`, `affinity` | `{}` |
| `tolerations` | `[]` |
| `topologySpreadConstraints` | one `maxSkew: 1` over `kubernetes.io/hostname`, `ScheduleAnyway` |
| `priorityClassName` | `""` |
| `networkPolicy.enabled` | `false` |
| `networkPolicy.ingressFrom`, `.egressTo` | `[]` |

### Metrics

| Value | Default |
|---|---|
| `metrics.serviceMonitor.enabled` | `false` |
| `metrics.serviceMonitor.namespace` | `""` |
| `metrics.serviceMonitor.interval` | `30s` |
| `metrics.serviceMonitor.scrapeTimeout` | `10s` |
| `metrics.serviceMonitor.labels` | `{}` |
| `metrics.serviceMonitor.relabelings`, `.metricRelabelings` | `[]` |
| `metrics.dashboard.enabled` | `false` |
| `metrics.dashboard.namespace` | `""` |
| `metrics.dashboard.labels` | `grafana_dashboard: "1"` |
| `metrics.prometheusRule.enabled` | `false` |
| `metrics.prometheusRule.namespace` | `""` |
| `metrics.prometheusRule.labels` | `{}` |
| `metrics.prometheusRule.costJumpRatio` | `2` |
| `metrics.networkPolicy.from` | `[]` |

The backend serves Prometheus metrics at `/metrics` on the health port. The
series are listed in [the REST API reference](rest-api.md).

`metrics.serviceMonitor` and `metrics.prometheusRule` need the
prometheus-operator CRDs; the install fails on a cluster without them. An empty
`namespace` installs the object beside the release.

`metrics.dashboard` installs a ConfigMap holding a Grafana dashboard of cost,
tokens and durations per role, for the Grafana sidecar of kube-prometheus-stack.
The sidecar must watch the namespace it lands in and select on its `labels`.

`metrics.prometheusRule` installs two alerts: `HaliphronAnalyticsBehind`
(warning), when the run analytics are more than 30 minutes behind for 15
minutes, and `HaliphronRoleCostJump` (info), when a role's cost per attempt
over the last day is more than `costJumpRatio` times the week before, for a
role that spent more than a dollar that day.

`metrics.networkPolicy.from` lists who may scrape the health port when
`networkPolicy.enabled` is set and `ingressFrom` is narrowed. It opens that
port alone.

### Subcharts

| Value | Default |
|---|---|
| `postgresql.enabled` | `enable` |
| `postgresql.auth.username` | `haliphron` |
| `postgresql.auth.password` | a literal in `values.yaml` |
| `postgresql.auth.database` | `haliphron` |
| `postgresql.primary.persistence.enabled` | `true` |
| `postgresql.primary.persistence.size` | `20Gi` |
| `minio.enabled` | `false` |
| `minio.auth.rootUser` | `haliphron` |
| `minio.auth.rootPassword` | `""` |
| `minio.defaultBuckets` | `haliphron` |
| `minio.persistence.enabled` | `true` |
| `minio.persistence.size` | `50Gi` |

`postgresql.enabled` is the string `enable`, which Helm treats as true: the
subchart is installed unless the value is set to `false`. Its default password
is a literal in `values.yaml`.

`helm dependency build` must run before install regardless of these
conditions. Helm resolves declared dependencies whether or not their condition
is met.

---

## The runtime chart

### Image

| Value | Default |
|---|---|
| `image.registry` | `""` |
| `image.repository` | `javdet/haliphron-controller` |
| `image.tag` | `""` — empty means the chart's `appVersion` |
| `image.digest` | `""` — wins over `tag`, and is the reproducible one |
| `image.pullPolicy` | `IfNotPresent` |
| `imagePullSecrets` | `[]` |
| `nameOverride`, `fullnameOverride` | `""` |

### Cluster identity

| Value | Default | Notes |
|---|---|---|
| `cluster.name` | `""` | required |
| `cluster.labels` | `{}` | reported at registration; this release's placement does not match them against a role's [`clusterSelector`](role-spec.md#clusterselector) |
| `cluster.capacitySlots` | `8` | concurrent runs; maximum 256 |
| `cluster.runtimes` | `[claude-code, codex, opencode, antigravity]` | the agent types this cluster accepts; empty is a render failure |
| `identity.secretName` | `haliphron-cluster-identity` | holds the Ed25519 pair |

### Backend connection

| Value | Default | Notes |
|---|---|---|
| `backend.url` | `""` | required; the Cluster API root |
| `backend.bootstrapToken` | `""` | |
| `backend.bootstrapTokenExistingSecret` | `""` | keeps the token out of `kubectl describe` |
| `backend.bootstrapTokenExistingSecretKey` | `token` | |

One of `backend.bootstrapToken` and `backend.bootstrapTokenExistingSecret` must
be set, or the chart refuses to render. Either way the token reaches the
controller as a file.

### The agents' namespace

| Value | Default |
|---|---|
| `agents.namespace` | `haliphron-agents` |
| `agents.createNamespace` | `true` |
| `agents.serviceAccount.create` | `true` |
| `agents.serviceAccount.name` | `haliphron-agent` |
| `agents.serviceAccount.annotations` | `{}` |

This namespace must stay separate from the controller's; its NetworkPolicy
applies to everything in it. See [the untrusted agent
pod](../explanation/the-untrusted-agent-pod.md).

#### Resource quota

`agents.resourceQuota.enabled` defaults to `true`.

| `agents.resourceQuota.hard` key | Default |
|---|---|
| `pods` | `50` |
| `requests.cpu` | `20` |
| `requests.memory` | `64Gi` |
| `limits.cpu` | `40` |
| `limits.memory` | `128Gi` |
| `count/agentruns.haliphron.io` | `1000` |
| `count/jobs.batch` | `2000` |
| `count/secrets` | `1016` |
| `count/configmaps` | `1016` |

#### Limit range

`agents.limitRange.enabled` defaults to `true`.

| Value | Default |
|---|---|
| `agents.limitRange.default.cpu` | `1` |
| `agents.limitRange.default.memory` | `2Gi` |
| `agents.limitRange.defaultRequest.cpu` | `250m` |
| `agents.limitRange.defaultRequest.memory` | `512Mi` |
| `agents.limitRange.max.cpu` | `8` |
| `agents.limitRange.max.memory` | `32Gi` |

#### Network policy

`agents.networkPolicy.enabled` defaults to `true`. It denies all ingress and
allows egress only to DNS, to the controller's callback, and to the CIDRs
below.

| Value | Default |
|---|---|
| `agents.networkPolicy.allowedCIDRs` | `[0.0.0.0/0]` |
| `agents.networkPolicy.exceptCIDRs` | `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `169.254.0.0/16` |
| `agents.networkPolicy.ports` | 443/TCP and 80/TCP |

The exceptions exclude the cluster's own private ranges, and so exclude the
API server.

There is no filtering by hostname: NetworkPolicy matches addresses. An agent
that can reach a permitted CIDR can reach any host inside it.

#### Environments

Prepared toolchains a role names in [`environments`](role-spec.md#environments).
The controller mounts each read-only at `/opt/env/<name>`, and reports in every
heartbeat the ones it can mount now; runs that need an environment are placed
only on clusters that reported it.

| Value | Default | Notes |
|---|---|---|
| `agents.environments.imageVolumes` | `false` | set `true` only on a cluster whose API server and kubelets have the `ImageVolume` feature (beta, off by default before 1.35) and whose runtime supports it (containerd 2.1+, CRI-O). An API server without it drops an image volume silently, so the controller refuses to start with an `image` entry unless this is `true` |
| `agents.environments.items` | `[]` | a list of `{name, pvc: {claimName}}` or `{name, image: {reference, pullPolicy, pullSecrets}}` |

They reach the controller as `HALIPHRON_AGENT_ENVIRONMENTS` (the list as JSON)
and `HALIPHRON_IMAGE_VOLUMES`. A list with any defect stops the controller from
starting.

`name` is `^[a-z0-9][a-z0-9._-]{0,62}$` and unique. A `pvc` claim lives in the
agent namespace and is mounted read-only by every agent pod that names it, on
whichever node, so on a cluster of more than one node it has to be
`ReadOnlyMany` or `ReadWriteMany`; it is reported only once it is `Bound`. An
`image` reference should be pinned by digest, and its `pullSecrets` are added to
the pod's. Contents must be readable by uid 1000 and hold nothing secret. Treat an
environment as immutable: a new version is a new name.

### Controller

| Value | Default | Notes |
|---|---|---|
| `controller.replicaCount` | `1` | |
| `controller.callbackURL` | `""` | empty is the callback Service, `http://<service>.<release namespace>.svc.cluster.local:<callbackPort>` |
| `controller.callbackPort` | `8083` | |
| `controller.healthPort` | `8081` | |
| `controller.metricsPort` | `9090` | |
| `controller.spool.persistence.enabled` | `true` | |
| `controller.spool.persistence.accessMode` | `ReadWriteOnce` | |
| `controller.spool.persistence.size` | `20Gi` | |
| `controller.spool.persistence.storageClass`, `.existingClaim` | `""` | |
| `controller.spool.mountPath` | `/var/lib/haliphron/spool` | |
| `controller.runURLTemplate` | `""` | |
| `controller.graceSeconds` | `60` | the pod's shutdown budget |
| `controller.deadlineSlackSeconds` | `600` | added to the run timeout for the Job backstop |
| `controller.startupDeadlineSeconds` | `600` | how long a pod may fail to start |
| `controller.preflightJob` | `true` | |
| `controller.logLevel` | `info` | |
| `controller.terminationGracePeriodSeconds` | `60` | |
| `controller.extraEnv`, `.extraEnvFrom` | `[]` | |
| `controller.resources.requests.cpu` | `50m` | |
| `controller.resources.requests.memory` | `128Mi` | |
| `controller.resources.limits.memory` | `512Mi` | |
| `controller.podAnnotations`, `.podLabels`, `.nodeSelector`, `.affinity` | `{}` | |
| `controller.tolerations` | `[]` | |
| `controller.priorityClassName` | `""` | |
| `controller.podSecurityContext`, `.securityContext` | as below | |
| `controller.networkPolicy.enabled` | `false` | when on, an ingress policy: only the agents' namespace may reach the controller, and only its callback port, so a Prometheus scrape of the metrics port is refused too. Egress is not restricted |

The spool is where reports queue while the control plane is unreachable.
Disabling its persistence means a controller restart during an outage loses
them.

Security contexts match the control-plane chart: non-root 65532, read-only
root filesystem, all capabilities dropped, `RuntimeDefault` seccomp.

### RBAC, CRD and metrics

| Value | Default | Notes |
|---|---|---|
| `serviceAccount.create` | `true` | |
| `serviceAccount.name`, `.annotations` | `""` / `{}` | |
| `rbac.create` | `true` | |
| `rbac.scope` | `namespaced` | `namespaced` binds the controller's ClusterRole with a RoleBinding in each of its two namespaces; `cluster` binds it cluster-wide. Anything else is a render failure |
| `roleManifests.enabled` | `false` | watch `AgentRole` manifests in the release's namespace; takes effect once an admin names the cluster as the role source. See [manage roles through pull requests](../how-to/manage-roles-through-pull-requests.md) |
| `crd.install` | `true` | both CRDs, `agentruns` and `agentroles` |
| `crd.conversionWebhook.enabled` | `false` | needs `crd.install` |
| `crd.conversionWebhook.issuerRef` | `{}` | |
| `metrics.serviceMonitor.enabled` | `false` | |
| `metrics.serviceMonitor.namespace` | `""` | |
| `metrics.serviceMonitor.interval` | `30s` | |
| `metrics.serviceMonitor.scrapeTimeout` | `10s` | |
| `metrics.serviceMonitor.labels` | `{}` | |

`crd.conversionWebhook.enabled` must stay `false` until the controller serves
`/convert`. Turning it on points the API server at a webhook that is not
there, and every read of an `AgentRun` then fails.

The CRD ships in `templates/` with `helm.sh/resource-policy: keep`, not in
`crds/`. `helm uninstall` therefore leaves the CRD and the agents' namespace
in place.

The controller serves Prometheus metrics too.
