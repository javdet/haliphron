// The wire shapes of the public API, transcribed from backend/restapi.
//
// Hand-written because the backend publishes an OpenAPI document for the
// cluster and runtime contracts but not for this one. Where a name here
// disagrees with a `json:` tag over there, this file is the one that is wrong.

export type RunStatus =
  | 'Queued'
  | 'Leased'
  | 'Dispatched'
  | 'Starting'
  | 'Running'
  | 'Succeeded'
  | 'Failed'
  | 'TimedOut'
  | 'Cancelled'
  | 'CompletedWithoutResult'
  | 'Unknown'

export const RUN_STATUSES: RunStatus[] = [
  'Queued',
  'Leased',
  'Dispatched',
  'Starting',
  'Running',
  'Succeeded',
  'Failed',
  'TimedOut',
  'Cancelled',
  'CompletedWithoutResult',
]

/** The statuses after which nothing more arrives, so polling can stop. */
export const TERMINAL_STATUSES: ReadonlySet<string> = new Set<RunStatus>([
  'Succeeded',
  'Failed',
  'TimedOut',
  'Cancelled',
  'CompletedWithoutResult',
])

export type FailureClass = 'none' | 'infra' | 'agent' | 'git' | 'config' | 'budget'

export type AgentType = 'claude-code' | 'codex' | 'opencode' | 'antigravity'

export const AGENT_TYPES: AgentType[] = ['claude-code', 'codex', 'opencode', 'antigravity']

export interface Run {
  run_id: string
  status: RunStatus
  agent: AgentType | string
  model: string
  role?: string
  /** The name of the model key the run was admitted with. Never its value. */
  model_credential?: string

  repo?: string
  base_branch?: string

  cluster_id?: string
  epoch: number
  attempt: number

  observed_phase?: string
  failure_class?: FailureClass
  status_reason?: string
  status_message?: string
  exit_code?: number

  result_summary?: string

  /**
   * Every repository of a run that has more than one, the working repository
   * first (path /workspace). Absent for a run with one repository or none,
   * which the single fields above describe completely.
   */
  repos?: RunRepo[]

  /** Decimal money as a string; never parsed into a float for display. */
  cost_usd: string
  input_tokens: number
  output_tokens: number
  num_turns: number

  parent_run_id?: string
  depth: number
  /** When it was cancelled with its tree; set on a run that had already ended too. */
  tree_cancelled_at?: string
  /** Work it deferred, waiting or started: its own status says only how it exited. */
  continued_by?: { deferred_id: string; state: DeferredState; run_id?: string }[]
  /** The schedule that fired it, or that an operator ran now. */
  schedule_id?: string
  /** The alert receiver whose Alertmanager notification started it. */
  alert_receiver_id?: string
  /** The tracker trigger it came from, itself or through the run that started it. */
  tracker_trigger_id?: string
  /** The issue it works on, and its page in the tracker. */
  issue_key?: string
  issue_url?: string

  created_by: string
  created_via: string
  created_at: string
  started_at?: string
  finished_at?: string
}

/** The part of a run's tree that is not over: what cancelling the tree stops. */
export interface RunTree {
  run_id: string
  runs: { run_id: string; parent_run_id?: string; role?: string; status: RunStatus | string }[]
  deferred_run_ids: string[]
  /** Part of the tree is outside this token's roles, and is neither listed nor cancelled. */
  partial: boolean
}

/** One repository of a run with several, as it was asked for. */
export interface RunRepo {
  url: string
  /** /workspace for the working repository, /repos/<name> for the others. */
  path: string
  base_branch?: string
}

/**
 * One entry of a run request's repos. repos[0] is the working repository,
 * cloned to /workspace, and carries neither name nor depth; the others are
 * cloned to /repos/<name>.
 */
export interface RepoRequest {
  url: string
  base_branch?: string
  /** The directory under /repos; the URL's basename when absent. */
  name?: string
  /** Clone depth: 1 when absent, 0 for a full clone. */
  depth?: number
}

export interface RunList {
  runs: Run[]
  next_before?: string
}

/** What a run is, as opposed to how the caller wants to be answered about it. */
export interface RunTemplate {
  prompt: string
  agent?: string
  model?: string
  role?: string
  repo?: string
  base_branch?: string
  /**
   * Several repositories, the working one first. Exclusive with repo and
   * base_branch: a template with one repository uses those instead, and the
   * backend answers a stored template that way too.
   */
  repos?: RepoRequest[]
  timeout_seconds?: number
  max_cost_usd?: string
  max_turns?: number
  priority?: number
}

export interface CreateRunRequest extends RunTemplate {
  async?: boolean
  wait_seconds?: number
}

/** batch/v1 CronJob's policies, with its names. */
export type ConcurrencyPolicy = 'Allow' | 'Forbid' | 'Replace'

export const CONCURRENCY_POLICIES: { value: ConcurrencyPolicy; label: string }[] = [
  { value: 'Forbid', label: 'Forbid — skip while a run is live' },
  { value: 'Allow', label: 'Allow — runs may overlap' },
  { value: 'Replace', label: 'Replace — cancel the live run' },
]

/** What a schedule's last fire did. */
export type ScheduleOutcome = 'submitted' | 'skipped' | 'missed' | 'refused'

export interface Schedule {
  id: string
  name: string
  description: string

  cron: string
  timezone: string
  enabled: boolean

  concurrency_policy: ConcurrencyPolicy
  starting_deadline_seconds?: number

  run: RunTemplate

  /** Absent exactly when the schedule is disabled. */
  next_run_at?: string
  last_fired_at?: string
  last_run_id?: string
  last_outcome?: ScheduleOutcome
  /** Why the last fire admitted no run. */
  last_error?: string

  created_by: string
  created_at: string
  updated_by: string
  updated_at: string
}

export interface ScheduleRequest {
  name: string
  description?: string
  cron: string
  timezone?: string
  enabled?: boolean
  concurrency_policy?: ConcurrencyPolicy
  /** On a PATCH, 0 clears the deadline. */
  starting_deadline_seconds?: number
  run: RunTemplate
}

/** What an event of an issue tracker did. */
export type TrackerOutcome = 'submitted' | 'skipped' | 'limited' | 'refused'

/** What a Jira automation rule may start: the role, the instruction and the limits. */
export interface TrackerTrigger {
  id: string
  kind: 'jira'
  name: string
  description: string
  enabled: boolean
  site_url: string
  /** Project keys issues are taken from. Empty: any. */
  projects: string[]

  cooldown_seconds: number
  max_runs_per_issue_per_day: number
  max_runs_per_hour: number
  max_live_runs: number

  /** The template every event submits; its prompt is the instruction the issue is appended to. */
  run: RunTemplate
  /** Where the tracker delivers, relative to the API's origin. */
  webhook_path: string

  last_received_at?: string
  last_outcome?: TrackerOutcome
  last_run_id?: string
  last_error?: string

  created_by: string
  created_at: string
  updated_by: string
  updated_at: string
}

/** Create and rotate-token answer with the credential, once. */
export interface TrackerTriggerWithToken extends TrackerTrigger {
  token: string
}

export type TrackerTriggerRequest = Pick<
  TrackerTrigger,
  | 'name'
  | 'description'
  | 'enabled'
  | 'site_url'
  | 'projects'
  | 'cooldown_seconds'
  | 'max_runs_per_issue_per_day'
  | 'max_runs_per_hour'
  | 'max_live_runs'
  | 'run'
>

export interface TrackerDelivery {
  id: string
  received_at: string
  issue_key: string
  event_at?: string
  outcome: TrackerOutcome
  run_id?: string
  /** Why nothing was started. */
  reason?: string
}

/** What an Alertmanager notification did. */
export type AlertOutcome = 'submitted' | 'throttled' | 'resolved' | 'refused'

/** An Alertmanager webhook receiver: what a notification starts, and the throttle. */
export interface AlertReceiver {
  id: string
  name: string
  description: string
  enabled: boolean

  /** The template every notification submits; its prompt is the instruction the alerts are appended to. */
  run: RunTemplate
  /** How long an alert that started a run is suppressed. 0: never. */
  throttle_seconds: number
  /** Where Alertmanager delivers, relative to the API's origin. */
  webhook_path: string
  /** The channel whose alert post each run's answer is replied under. null: none. */
  chat_reply?: AlertChatReply | null
  /** False when chat_reply names a platform whose integration is not enabled now: nothing is posted. */
  chat_reply_platform_enabled?: boolean

  last_received_at?: string
  last_outcome?: AlertOutcome
  last_run_id?: string
  last_error?: string

  created_by: string
  created_at: string
  updated_by: string
  updated_at: string
}

/** Create and rotate-token answer with the credential, once. */
export interface AlertReceiverWithToken extends AlertReceiver {
  token: string
}

/**
 * Where a receiver's runs reply: one channel on one platform. The answer goes
 * in the thread of the channel post that announced the same alert, matched by
 * Alertmanager fingerprint.
 */
export interface AlertChatReply {
  platform: ChatPlatform
  channel_id: string
  /** Read from the chat platform on save; never sent. */
  channel_name?: string
}

export interface AlertReceiverRequest {
  name: string
  description?: string
  enabled?: boolean
  throttle_seconds?: number
  run: RunTemplate
  /** On patch, null clears it and an absent key keeps it. */
  chat_reply?: Pick<AlertChatReply, 'platform' | 'channel_id'> | null
}

export interface AlertDelivery {
  id: string
  received_at: string
  group_key: string
  status: 'firing' | 'resolved'
  firing: number
  resolved: number
  /** Fingerprints left out because an earlier run still suppressed them. */
  throttled: string[]
  outcome: AlertOutcome
  run_id?: string
  error?: string
}

export interface AlertSuppression {
  fingerprint: string
  alertname: string
  suppressed_until: string
  run_id?: string
  first_run_at: string
  last_run_at: string
  /** Runs this alert has started. */
  runs: number
  /** Deliveries of it that were suppressed. */
  suppressed: number
}

/** A file a person sent with the request, as the agent received it. */
export interface RunInput {
  /** The name under /workspace/.haliphron/inputs/, and the download path's last segment. */
  file: string
  /** What the person called it. */
  name: string
  /** What the bytes sniffed as, not what the chat platform claimed. */
  media_type: string
  size_bytes: number
  sha256: string
}

export interface Attempt {
  attempt: number
  epoch: number
  cluster_id: string

  phase?: string
  reason?: string
  message?: string
  exit_code?: number
  failure_class?: FailureClass

  job_name?: string
  pod_name?: string
  node_name?: string

  cost_usd: string
  input_tokens: number
  output_tokens: number

  declared_duration_ms?: number
  observed_duration_ms?: number

  started_at?: string
  finished_at?: string
  completion_received_at?: string
}

export interface LogChunk {
  key: string
  size_bytes: number
  at: string
  /**
   * Relative in relay mode (this backend's own chunk endpoint, which wants the
   * bearer token) and absolute in object-store mode (a presigned link, which
   * must not be sent one). See fetchArtifact.
   */
  url: string
}

export interface LogPage {
  chunks: LogChunk[]
  next_after?: string
}

export type PermissionMode = '' | 'plan' | 'acceptEdits' | 'bypassPermissions'

export const PERMISSION_MODES: { value: PermissionMode; label: string }[] = [
  { value: '', label: 'Platform default' },
  { value: 'plan', label: 'plan — read only' },
  { value: 'acceptEdits', label: 'acceptEdits — write in the workspace' },
  { value: 'bypassPermissions', label: 'bypassPermissions — no sandbox' },
]

export type McpTransport = 'stdio' | 'http' | 'sse'

export interface McpServer {
  name: string
  transport: McpTransport
  url?: string
  command?: string
  args?: string[]
}

export interface PluginMarketplace {
  /** The name the catalogue declares for itself — the `@suffix` in `enabled`. */
  name?: string
  /** `owner/repo` or an https git URL. */
  url: string
  /** A branch, a tag or a full commit SHA, which pins the catalogue; empty means the default branch. */
  ref?: string
}

/** One plugin a marketplace's manifest offers. */
export interface MarketplacePluginInfo {
  name: string
  description?: string
  version?: string
}

/**
 * What POST /plugin-marketplaces/inspect read from a repository. Advisory: when
 * `found` is false, `problem` says why and the form is typed into instead.
 */
export interface MarketplaceInspection {
  url: string
  ref?: string
  found: boolean
  /** The name the catalogue gives itself — the `@suffix` of its plugins. */
  name?: string
  description?: string
  manifest_path?: string
  plugins: MarketplacePluginInfo[]
  problem?: string
}

export interface PluginSpec {
  marketplaces?: PluginMarketplace[]
  /** `plugin@marketplace`, one per plugin. */
  enabled?: string[]
  /**
   * opencode's own packages — npm (`name@version`) or git (`github:owner/repo#ref`) —
   * installed with `opencode plugin add`. Read by opencode runs only.
   */
  opencode?: string[]
  /** Unset means false: only a role that says true lets the repository choose plugins. */
  trustRepositorySources?: boolean
}

export interface ToolPolicy {
  allow?: string[]
  deny?: string[]
}

/**
 * A role spec, as the backend parses it.
 *
 * camelCase, unlike the rest of this file: the envelope around a role is the
 * public API's snake_case, and the document inside it is the same vocabulary
 * the machine contracts use. See docs/reference/role-spec.md.
 *
 * The index signature is not laziness. The backend ignores keys it does not
 * understand so that a role written for a newer control plane still runs, and
 * the form preserves them for the same reason — it round-trips what it cannot
 * render rather than dropping it on save.
 */
export interface RoleSpec {
  /**
   * What the role is for. Configures nothing; it is what an agent reads from
   * list_roles to choose a role for a child run.
   */
  description?: string
  agent?: AgentType | string
  model?: string
  image?: string

  permissionMode?: PermissionMode
  maxTurns?: number
  /**
   * Appended to the agent's system prompt, after the CLI's own and after
   * haliphron's instruction. It replaces neither.
   */
  systemPrompt?: string
  env?: { name: string; value: string }[]
  /**
   * Variables for the agent's own environment whose values are managed
   * secrets — the credential a plugin's MCP server expands from ${NAME}.
   */
  secretEnv?: { name: string; secret: string }[]
  /**
   * The model key the role's runs use instead of their agent's default. The
   * key must be one for the role's agent, so a role that sets it sets agent too.
   */
  modelCredential?: string
  mcpServers?: McpServer[]

  toolPolicy?: ToolPolicy
  plugins?: PluginSpec

  configFiles?: Record<string, string>
  clusterSelector?: Record<string, string>
  /**
   * Prepared toolchains, by name, mounted read-only at /opt/env/<name> with
   * their bin on the agent's PATH. What a name is — a PVC, an image — is each
   * cluster's configuration; a run waits for a cluster that reports them all.
   */
  environments?: string[]
  resources?: RoleResources
  /** Offers the role's runs report_progress: a status line while they work. */
  reportProgress?: boolean
  /** Tells the role's agent how to start other agents. It grants nothing. */
  delegation?: boolean
  /** The only roles its runs may start. Left out is not empty: [] starts none. */
  canStart?: string[]

  [key: string]: unknown
}

/** Kubernetes quantity strings. cpu "2" or "500m", memory "4Gi". */
export interface ResourceQuantities {
  cpu?: string
  memory?: string
  ephemeralStorage?: string
  [key: string]: unknown
}

/**
 * The agent container's limits, and optionally lower requests. A resource
 * whose request is not stated is requested at its limit (QoS Guaranteed); a
 * lower request is the role's choice of Burstable. A request above its limit is
 * refused by the controller. A Docker host enforces and counts limits only.
 */
export interface RoleResources extends ResourceQuantities {
  requests?: ResourceQuantities
}

export interface Role {
  name: string
  /** Stored and replaced whole; unknown keys survive a round trip. */
  spec: RoleSpec
  created_by: string
  updated_by?: string
  updated_at: string
  revision?: number
  /** Set for a role an AgentRole manifest describes, in the cluster named here. */
  manifest?: {
    cluster_id: string
    cluster: string
    /** False until the controller has rewritten the manifest after a save here. */
    synced: boolean
  }
}

export type RuntimeKind = 'kubernetes' | 'docker'

export interface Cluster {
  cluster_id: string
  name: string
  labels?: Record<string, string>
  status: string
  /** Where agents run: a namespace, or for a Docker host the agents network. */
  agent_namespace: string
  controller_version: string
  /** What executes agents behind the controller. */
  runtime_kind: RuntimeKind
  k8s_version?: string
  docker_version?: string
  runtimes?: string[]
  capacity_slots: number
  free_slots: number
  /** Runs the backend believes are on the cluster now. */
  active_runs: number
  quota_exhausted: boolean
  /**
   * The environments the cluster last reported it can mount. Absent from an
   * older backend; [] for none.
   */
  environments?: string[]
  registered_at: string
  last_heartbeat_at?: string
  revoked_reason?: string
  /** The one cluster whose AgentRole manifests write the installation's roles. */
  role_source?: boolean
}

/** A p50 and a p95, in seconds; null when nothing in the window was measured. */
export interface Quantiles {
  p50: number | null
  p95: number | null
}

/** One cluster's runs in a window. cluster_id is null for runs no cluster has taken. */
export interface ClusterRunStats {
  cluster_id: string | null
  cluster_name: string
  counts: Partial<Record<RunStatus, number>>
  total: number
  duration_seconds: Quantiles
  queue_wait_seconds: Quantiles
}

export interface RunStats {
  since: string | null
  clusters: ClusterRunStats[]
}

/** Runs and spend of the runs admitted with one model key. */
export interface ModelCredentialStatsEntry {
  /** Null for runs admitted with no key. */
  credential: string | null
  runs: number
  cost_usd: string
  input_tokens: number
  output_tokens: number
  cache_read_tokens: number
  cache_write_tokens: number
}

export interface ModelCredentialStats {
  since: string | null
  credentials: ModelCredentialStatsEntry[]
}

/** One role's runs on one agent. role is null for runs started without one. */
export interface RoleStatsEntry {
  role: string | null
  agent: string
  runs: number
  counts: Partial<Record<RunStatus, number>>
  attempts: number
  cost_usd: string
  input_tokens: number
  output_tokens: number
  cache_read_tokens: number
  cache_write_tokens: number
  turns: number
  duration_seconds: Quantiles
}

export interface RoleStats {
  since: string | null
  roles: RoleStatsEntry[]
}

/** How long the per-run analytics are kept, and how much disk they may take. */
export interface AnalyticsSettings {
  /** 0 keeps them forever. */
  retention_seconds: number
  /** 0 is no limit. */
  max_bytes: number
  source: 'default' | 'database'
  updated_by?: string
  updated_at?: string
}

export interface BootstrapToken {
  token_id: string
  name: string
  expires_at?: string
  max_uses: number
  uses: number
  created_by: string
  created_at: string
  revoked_at?: string
}

/** The one-time answer to a bootstrap-token creation. */
export interface BootstrapTokenSecret {
  token_id: string
  name: string
  token: string
  expires_at?: string
  max_uses: number
}

/**
 * roles:read reads the roles of the token's limit (every role without one).
 * Only admin, which implies every scope, changes a role.
 */
export type Scope = 'runs:read' | 'runs:write' | 'roles:read' | 'admin'

export const SCOPES: Scope[] = ['runs:read', 'runs:write', 'roles:read', 'admin']

/** user and service tokens are minted by hand; run-mcp is minted for each run. */
export type TokenKind = 'user' | 'service' | 'run-mcp'

export interface ApiToken {
  token_id: string
  name: string
  kind: TokenKind
  scopes: Scope[]
  subject?: string
  run_id?: string
  /**
   * The roles the token is limited to: it reaches only the runs admitted under
   * one of them, and never a run without a role. Null is every role; absent is
   * a backend from before role limits, which is every role too.
   */
  allowed_roles?: string[] | null
  expires_at?: string
  created_at: string
  revoked_at?: string
}

/** The one-time answer to a token creation. */
export interface ApiTokenSecret {
  token_id: string
  name: string
  token: string
  scopes: Scope[]
  allowed_roles?: string[] | null
  expires_at?: string
}

/**
 * The caller's own token, from GET /token. For a run's own token,
 * allowed_roles is its run's limit.
 */
export type CurrentToken = ApiToken

export interface Secret {
  name: string
  kind: string
  ref?: string
  updated_at?: string
  rotated_at?: string
}

/**
 * What a model credential is: a provider API key (or a gateway's token), or a
 * Claude subscription token from `claude setup-token`, which works for
 * claude-code runs only.
 */
export type ModelCredentialType = 'api_key' | 'oauth_token'

/** One named model key, without its value. */
export interface NamedModelCredential {
  name: string
  description?: string
  /** The agents the key may be used with. */
  agents: AgentType[]
  /** The agents whose runs get this key when their role names none. */
  default_for: AgentType[]
  /** The roles that use this key. */
  roles: string[]
  secret_name: string
  kind: 'managed' | 'referenced'
  /** Absent when the value is not there to classify: a reference, or undecryptable. */
  type?: ModelCredentialType
  ref?: string
  base_url?: string
  /** Why the key will not reach a pod. */
  problem?: string
  created_by: string
  updated_at: string
}

export interface ModelCredentials {
  credentials: NamedModelCredential[]
  /** Each agent that has a default key, mapped to the key's name. */
  defaults: Partial<Record<AgentType, string>>
}

/** The default key of the installation's default agent, without its value. */
export interface ModelCredential {
  /** The key's name. Absent when the default agent has no default key. */
  name?: string
  /** The stored secret every lease reads the model key from. */
  secret_name: string
  configured: boolean
  kind?: 'managed' | 'referenced'
  /** Absent when the value is not there to classify: a reference, or undecryptable. */
  type?: ModelCredentialType
  ref?: string
  /**
   * The root of the gateway the key belongs to, such as https://openrouter.ai/api.
   * Absent when the CLIs talk to their own providers.
   */
  base_url?: string
  updated_at?: string
  /** Why a stored credential will not reach a pod. */
  problem?: string
}

/** A forge with a git token of its own; the fallback has none. */
export type GitTokenProvider = 'github' | 'gitlab'

/** One of the names a lease tries for a run's git token, without its value. */
export interface GitToken {
  /** Absent for the fallback, which every forge uses when it has no token of its own. */
  provider?: GitTokenProvider
  secret_name: string
  configured: boolean
  kind?: 'managed' | 'referenced'
  updated_at?: string
  /** Why a stored token will not reach a pod. */
  problem?: string
}

/** The installation's git tokens: the fallback first, then one per forge. */
export interface GitCredential {
  /** The fallback name, `git-token` by default. */
  secret_name: string
  /** Whether any token is stored, usable or not. */
  configured: boolean
  tokens: GitToken[]
  problem?: string
}

/**
 * The GitHub App the backend mints per-run git tokens with, in place of a
 * stored token, for runs on GitHub. The private key is never returned.
 */
export interface GitHubApp {
  configured: boolean
  /** environment: HALIPHRON_GITHUB_APP_*, read-only here. Absent when the App could not be read at all. */
  source?: 'environment' | 'stored'
  app_id?: string
  /** github.com, or a GitHub Enterprise Server's host. */
  host?: string
  /** Whether minted tokens may change .github/workflows/. */
  allow_workflows?: boolean
  /** The App's slug, once GitHub has answered. */
  name?: string
  /** The accounts the App is installed on. */
  owners?: string[]
  /** Why runs on GitHub will not receive a minted token. */
  problem?: string
}

/** What PUT /git-credential/github-app takes. An empty private_key keeps the stored one. */
export interface PutGitHubApp {
  app_id: string
  private_key?: string
  host?: string
  allow_workflows: boolean
}

/**
 * How long finished runs are kept. Failed runs have an age of their own, set
 * here; every other run is kept for the deployment's retention_seconds.
 */
export interface RunRetention {
  /** 0 keeps failed runs forever. */
  failed_retention_seconds: number
  /** HALIPHRON_RUN_RETENTION, read-only here. 0 keeps runs forever. */
  retention_seconds: number
  /** default: never saved, so the backend's three days apply. */
  source: 'default' | 'database'
  updated_by?: string
  updated_at?: string
}

/**
 * How long a per-run token is kept once it has ended. Every run mints one, so
 * without this the tokens list grows by one dead entry per run.
 */
export interface TokenRetention {
  /** 0 keeps per-run tokens forever. */
  run_token_retention_seconds: number
  /** default: never saved, so the backend's two weeks apply. */
  source: 'default' | 'database'
  updated_by?: string
  updated_at?: string
}

/** Installation-wide limits on what one run may ask for. */
export interface RunLimits {
  /** How many repositories one run may name, the working one included. */
  max_repos_per_run: number
  default_max_repos_per_run: number
  /** The most max_repos_per_run may be set to. */
  max_repos_per_run_ceiling: number
  /** default: never saved, so default_max_repos_per_run applies. */
  source: 'default' | 'database'
  updated_by?: string
  updated_at?: string
}

/**
 * The installation's list of allowed repositories. Off, every repository may be
 * named; on, a run may name only repositories under an entry. Admin only.
 */
export interface RepositoryPolicy {
  enabled: boolean
  /** Entries as they are compared: host/owner or host/owner/repo, lower case, no scheme. */
  allowed: string[]
  max_entries: number
  /** default: never saved, so the list is off. */
  source: 'default' | 'database'
  updated_by?: string
  updated_at?: string
}

/** The error envelope every non-2xx answer carries. */
export interface ErrorBody {
  error: { code: string; message: string; field?: string }
}

/**
 * How messages reach the bot. Mattermost: websocket, webhook or both; Slack:
 * websocket (Socket Mode); Telegram: polling (long polling of getUpdates).
 */
export type ChatTransport = 'websocket' | 'webhook' | 'both' | 'polling'

export type ChatPlatform = 'mattermost' | 'slack' | 'telegram'

/**
 * A chat integration, tokens excluded: they are write-only. A field the
 * platform has no use for — Mattermost's app token, Slack's webhook, both for
 * Telegram — is empty.
 */
export interface ChatIntegration {
  platform: ChatPlatform
  /** environment: pinned by the deployment and read-only here. none: never saved. */
  source: 'environment' | 'database' | 'none'
  enabled: boolean
  transport: ChatTransport
  url: string
  role: string
  repo: string
  base_branch: string
  max_post_runes: number
  max_thread_bytes: number
  /** How long a thread keeps listening without a mention while one person talks to the bot. 0 is never. */
  thread_window_minutes: number
  /**
   * The chats the bot answers in. Empty is any chat for Mattermost and Slack;
   * Telegram needs at least one while enabled. Telegram chat ids are integers
   * written as strings ("-1001234567890").
   */
  allowed_chats: string[]
  bot_token_configured: boolean
  webhook_token_configured: boolean
  /** Slack's app-level token, which opens its Socket Mode connection. */
  app_token_configured: boolean
  /** Where the outgoing webhook is served, relative to this UI's origin. Empty for Slack. */
  webhook_path: string
  bot_token_secret: string
  webhook_token_secret: string
  app_token_secret: string
  updated_by?: string
  updated_at?: string
}

export interface ChatIntegrationRequest {
  enabled: boolean
  transport: ChatTransport
  url: string
  role: string
  repo: string
  base_branch: string
  max_post_runes: number
  max_thread_bytes: number
  /** Absent is the default, 240. */
  thread_window_minutes?: number
  /** See ChatIntegration.allowed_chats. Sent always by this UI. */
  allowed_chats?: string[]
  /** Absent keeps the stored token. */
  bot_token?: string
  /** One per line. Absent keeps the stored tokens. */
  webhook_tokens?: string
  /** Slack only. Absent keeps the stored token. */
  app_token?: string
}

/**
 * A resource lock: a run saying it is working on a piece of shared
 * infrastructure. Advisory — the name and description are free-form text an
 * agent wrote, and the backend never compares two locks.
 */
export interface Lock {
  lock_id: string
  seq: number
  name: string
  description: string
  acquired_at: string
  updated_at: string
  expires_at: string

  held_by_run: string
  holder_status: RunStatus | string
  holder_role?: string
  holder_created_at: string
  holder_started_at?: string
  /** Moves with every heartbeat the holder's cluster sends. */
  holder_last_activity_at: string
}

export type DeferredState = 'waiting' | 'submitted' | 'expired' | 'cancelled'

/** A run request waiting for locks to be released, for runs to be done, for a time, or for several of these. */
export interface DeferredRun {
  deferred_id: string
  /** The run that deferred the work; the run this becomes is its child. */
  parent_run_id: string
  state: DeferredState
  run: RunTemplate
  wait_for_locks: { lock_id: string; live: boolean }[]
  /** With any of these it also waits for its parent to end, and starts anyway at give_up_at. */
  wait_for_runs: { run_id: string; done: boolean }[]
  not_before?: string
  give_up_at: string
  /** The run it became, once submitted. */
  run_id?: string
  reason?: string
  created_by: string
  created_at: string
  finished_at?: string
}
