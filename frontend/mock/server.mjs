// A stand-in for the backend, for working on the UI without a control plane.
//
// It answers the public API's shapes — the ones in src/api/types.ts — from
// memory, and serves the built bundle from the same origin, which is the
// arrangement the packaged nginx produces. It is not a fake in the testing
// sense: nothing asserts against it, and it is not in the build.
//
//   npm run build && npm run mock     → http://127.0.0.1:8099  (token: dev)

import { createServer } from 'node:http'
import { readFile } from 'node:fs/promises'
import { extname, join, normalize } from 'node:path'
import { fileURLToPath } from 'node:url'

const DIST = fileURLToPath(new URL('../dist/', import.meta.url))
const PORT = Number(process.env.PORT ?? 8099)
const TOKEN = process.env.MOCK_TOKEN ?? 'dev'

// Relative to the moment of the request, not of the process start: a mock
// left running for an hour should not report every cluster as unreachable.
const iso = (msAgo) => new Date(Date.now() - msAgo).toISOString()

// Rebuilt per request for the same reason: the fixtures are written as "nine
// minutes ago", and a frozen snapshot turns that into "nine minutes ago plus
// however long the mock has been up".
function snapshot() {
const runs = [
  {
    run_id: '01JD8QK3R4ZP7WN2XA5T6M9BCD', status: 'Running', agent: 'claude-code',
    model: 'claude-opus-5', role: 'coder', repo: 'https://github.com/acme/checkout',
    base_branch: 'main',
    cluster_id: '01JD7A0000CLUSTEREUWEST1', epoch: 3, attempt: 1,
    observed_phase: 'Running', cost_usd: '1.8420', input_tokens: 184203,
    output_tokens: 20114, num_turns: 14, depth: 0,
    created_by: 'maria', created_via: 'api', created_at: iso(9 * 60000), started_at: iso(8 * 60000),
  },
  {
    run_id: '01JD8QJ0X1AA2BB3CC4DD5EEFF', status: 'Succeeded', agent: 'claude-code',
    model: 'claude-sonnet-5', role: 'code-reviewer', repo: 'https://github.com/acme/checkout',
    cluster_id: '01JD7A0000CLUSTEREUWEST1', epoch: 2, attempt: 1, observed_phase: 'Succeeded',
    result_summary: 'Reviewed 14 files; three findings, one blocking.',
    cost_usd: '0.6130', input_tokens: 61004,
    output_tokens: 8210, num_turns: 6, depth: 1,
    parent_run_id: '01JD8QK3R4ZP7WN2XA5T6M9BCD',
    created_by: 'run:01JD8QK3R4ZP7WN2XA5T6M9BCD', created_via: 'agent',
    created_at: iso(41 * 60000), started_at: iso(40 * 60000), finished_at: iso(31 * 60000),
  },
  {
    run_id: '01JD8Q7NN9GG8HH7II6JJ5KKLL', status: 'Failed', agent: 'codex',
    model: 'gpt-5.1-codex', role: 'sre', repo: 'https://github.com/acme/platform',
    cluster_id: '01JD7A0000CLUSTERUSEAST1', epoch: 5, attempt: 3,
    observed_phase: 'Failed', failure_class: 'agent', status_reason: 'AgentExitNonZero',
    status_message: 'the agent exited 1 after the test suite failed twice',
    exit_code: 1, cost_usd: '3.0400', input_tokens: 301992, output_tokens: 44810,
    num_turns: 31, depth: 0, created_by: 'ci-pipeline', created_via: 'api',
    created_at: iso(3 * 3600000), started_at: iso(3 * 3600000 - 30000), finished_at: iso(2.4 * 3600000),
  },
  {
    run_id: '01JD8PZZAA1BB2CC3DD4EE5FFG', status: 'CompletedWithoutResult', agent: 'claude-code',
    model: 'claude-opus-5', role: 'devsecops', repo: 'https://github.com/acme/infra',
    cluster_id: '01JD7A0000CLUSTERUSEAST1', epoch: 4, attempt: 1, observed_phase: 'Succeeded',
    status_reason: 'ReportNotCollected', cost_usd: '0.0000', input_tokens: 0,
    output_tokens: 0, num_turns: 0, depth: 0, created_by: 'slack:dmitri', created_via: 'slack',
    created_at: iso(6 * 3600000), started_at: iso(6 * 3600000 - 20000), finished_at: iso(5.6 * 3600000),
  },
  {
    // Several repositories: the working one first, the rest cloned beside it.
    run_id: '01JD8PM5RR1SS2TT3UU4VV5WWX', status: 'Succeeded', agent: 'claude-code',
    model: 'claude-opus-5', role: 'coder', repo: 'https://github.com/acme/checkout',
    base_branch: 'main',
    cluster_id: '01JD7A0000CLUSTEREUWEST1', epoch: 1, attempt: 1, observed_phase: 'Succeeded',
    exit_code: 0,
    result_summary: 'Bumped the payments SDK in checkout and the shared client; docs untouched. ' +
      'Opened https://github.com/acme/checkout/pull/4830 and https://github.com/acme/payments-client/pull/112.',
    cost_usd: '2.1150', input_tokens: 201877, output_tokens: 23001, num_turns: 19, depth: 0,
    repos: [
      { url: 'https://github.com/acme/checkout', path: '/workspace', base_branch: 'main' },
      { url: 'https://github.com/acme/payments-client', path: '/repos/payments-client', base_branch: 'develop' },
      { url: 'https://github.com/acme/docs.git', path: '/repos/docs' },
    ],
    created_by: 'maria', created_via: 'ui', created_at: iso(2 * 3600000),
    started_at: iso(2 * 3600000 - 40000), finished_at: iso(1.7 * 3600000),
  },
  {
    run_id: '01JD8PQQHH1JJ2KK3LL4MM5NNP', status: 'Queued', agent: 'claude-code',
    model: 'claude-opus-5', role: 'coder', repo: 'https://github.com/acme/billing',
    epoch: 0, attempt: 0, status_reason: 'NoEligibleCluster', cost_usd: '0.0000',
    input_tokens: 0, output_tokens: 0, num_turns: 0, depth: 0,
    created_by: 'maria', created_via: 'api', created_at: iso(70000),
  },
]

const attempts = {
  '01JD8Q7NN9GG8HH7II6JJ5KKLL': [
    { attempt: 1, epoch: 3, cluster_id: '01JD7A0000CLUSTERUSEAST1', phase: 'Failed',
      reason: 'ImagePullBackOff', failure_class: 'infra', job_name: 'hal-01jd8q7-1',
      pod_name: 'hal-01jd8q7-1-hm42x', node_name: 'ip-10-0-3-91',
      cost_usd: '0.0000', input_tokens: 0, output_tokens: 0,
      observed_duration_ms: 124000, started_at: iso(3 * 3600000) },
    { attempt: 2, epoch: 4, cluster_id: '01JD7A0000CLUSTERUSEAST1', phase: 'Failed',
      reason: 'AgentExitNonZero', message: 'go test ./... exited 1', failure_class: 'agent',
      exit_code: 1, job_name: 'hal-01jd8q7-2', pod_name: 'hal-01jd8q7-2-p8vqz',
      node_name: 'ip-10-0-3-91', cost_usd: '1.4100', input_tokens: 140881,
      output_tokens: 20390, declared_duration_ms: 611000, observed_duration_ms: 623400,
      started_at: iso(2.9 * 3600000), finished_at: iso(2.8 * 3600000) },
    { attempt: 3, epoch: 5, cluster_id: '01JD7A0000CLUSTERUSEAST1', phase: 'Failed',
      reason: 'AgentExitNonZero', message: 'the agent exited 1 after the test suite failed twice',
      failure_class: 'agent', exit_code: 1, job_name: 'hal-01jd8q7-3',
      pod_name: 'hal-01jd8q7-3-c2t7m', node_name: 'ip-10-0-4-12',
      cost_usd: '1.6300', input_tokens: 161111, output_tokens: 24420,
      declared_duration_ms: 702000, observed_duration_ms: 715900,
      started_at: iso(2.6 * 3600000), finished_at: iso(2.4 * 3600000),
      completion_received_at: iso(2.4 * 3600000 - 1200) },
  ],
}

const LOG = `[init]     haliphron agent-runtime 0.1.0 (claude-code)
[validate] run 01JD8QK3R4ZP7WN2XA5T6M9BCD, role coder, model claude-opus-5
[clone]    https://github.com/acme/checkout @ main → 9f2c1ab
[plugins]  marketplace acme, installed acme-infra-coder@acme\n[role]     8 skills, 3 mcp servers, tool policy: write-in-workspace
[run]      turn 1 · reading src/checkout/refund.go
[run]      turn 2 · reading src/checkout/refund_test.go
[run]      turn 6 · editing src/checkout/refund.go
[run]      turn 9 · go test ./src/checkout/... → ok (2.104s)
[run]      turn 14 · writing the summary
`

// camelCase inside the spec, snake_case around it — see
// docs/reference/role-spec.md. These fixtures are the shape backend/app/role.go
// actually parses; an earlier set used `allowed_tools`, which is not a field of
// a role spec and which the backend silently discarded.
const roles = [
  { name: 'coder',
    spec: { description: 'Implements a change and opens a pull request.',
      agent: 'claude-code', model: 'anthropic/claude-opus-5',
      permissionMode: 'acceptEdits',
      toolPolicy: { allow: ['Read', 'Edit', 'Bash'] },
      plugins: {
        marketplaces: [{ name: 'acme', url: 'acme/claude-plugin' }],
        enabled: ['acme-infra-coder@acme'],
      } },
    created_by: 'maria', updated_at: iso(9 * 86400000) },
  { name: 'code-reviewer',
    spec: { description: 'Reviews a change and reports problems. Pushes nothing.',
      agent: 'claude-code', model: 'anthropic/claude-sonnet-5',
      permissionMode: 'plan',
      toolPolicy: { allow: ['Read', 'Grep'] } },
    created_by: 'cluster:prod-eu-west-1', updated_by: 'cluster:prod-eu-west-1',
    updated_at: iso(4 * 86400000), revision: 12,
    manifest: { cluster_id: '01JD7A0000CLUSTEREUWEST1', cluster: 'prod-eu-west-1', synced: true } },
  { name: 'sre',
    spec: { agent: 'codex', model: 'openai/gpt-5.1-codex',
      toolPolicy: { allow: ['Read', 'Bash'], deny: ['WebFetch'] } },
    created_by: 'dmitri', updated_at: iso(2 * 86400000) },
  { name: 'devsecops',
    spec: { agent: 'claude-code',
      plugins: { marketplaces: [{ name: 'acme', url: 'acme/claude-plugin' }],
        enabled: ['security-review@acme'] } },
    created_by: 'dmitri', updated_at: iso(86400000) },
]

const clusters = [
  { role_source: true, cluster_id: '01JD7A0000CLUSTEREUWEST1', name: 'prod-eu-west-1', status: 'Active',
    agent_namespace: 'haliphron-agents', controller_version: '0.1.0', runtime_kind: 'kubernetes',
    k8s_version: '1.31.4',
    runtimes: ['claude-code', 'codex', 'opencode', 'antigravity'], capacity_slots: 12, free_slots: 9,
    environments: ['go-1.24', 'node-22', 'terraform-1.9'],
    quota_exhausted: false, registered_at: iso(31 * 86400000), last_heartbeat_at: iso(4000) },
  { cluster_id: '01JD7A0000CLUSTERUSEAST1', name: 'prod-us-east-1', status: 'Active',
    agent_namespace: 'haliphron-agents', controller_version: '0.1.0', runtime_kind: 'kubernetes',
    k8s_version: '1.30.8',
    runtimes: ['claude-code'], capacity_slots: 8, free_slots: 0, quota_exhausted: true,
    environments: ['go-1.24'],
    registered_at: iso(28 * 86400000), last_heartbeat_at: iso(9000) },
  { cluster_id: '01JD7A0000CLUSTERSANDBOX', name: 'sandbox', status: 'Active',
    agent_namespace: 'haliphron-agents', controller_version: '0.0.9', runtime_kind: 'docker',
    docker_version: '28.5.1',
    runtimes: ['claude-code'], capacity_slots: 4, free_slots: 4, quota_exhausted: false,
    registered_at: iso(12 * 86400000), last_heartbeat_at: iso(40 * 60000) },
  { cluster_id: '01JD7A0000CLUSTEROLDDEMO', name: 'demo-2024', status: 'Revoked',
    agent_namespace: 'haliphron-agents', controller_version: '0.0.4', runtime_kind: 'kubernetes',
    capacity_slots: 2, free_slots: 0, quota_exhausted: false,
    registered_at: iso(120 * 86400000), last_heartbeat_at: iso(60 * 86400000),
    revoked_reason: 'decommissioned with the demo account' },
]

return { runs, attempts, LOG, roles, clusters }
}

// The model keys and each agent's default. Kept as state so the Secrets page
// can add, change and delete keys. It starts with one OpenRouter key for every
// agent and one claude-code key that a role uses.
const AGENTS = ['claude-code', 'codex', 'opencode', 'antigravity']
let modelKeys = [
  { name: 'default', description: 'OpenRouter, shared', agents: [...AGENTS], secret_name: 'llm-api-key',
    kind: 'managed', type: 'api_key', base_url: 'https://openrouter.ai/api', created_by: 'system', updated_at: iso(30 * 86400000) },
  { name: 'team-a', description: "Team A's Anthropic account", agents: ['claude-code'], secret_name: 'model-credential-team-a',
    kind: 'managed', type: 'api_key', created_by: 'maria', updated_at: iso(3 * 86400000) },
]
let modelDefaults = { 'claude-code': 'default', codex: 'default', opencode: 'default', antigravity: 'default' }
const modelKeyRoles = { 'team-a': ['reviewer'] }

const modelKeyView = (k) => ({
  ...k,
  default_for: AGENTS.filter((a) => modelDefaults[a] === k.name),
  roles: modelKeyRoles[k.name] ?? [],
})

// The legacy single key: the default agent's default.
const modelCredential = () => {
  const key = modelKeys.find((k) => k.name === modelDefaults['claude-code'])
  return key
    ? { name: key.name, secret_name: key.secret_name, configured: true, kind: key.kind, type: key.type,
        base_url: key.base_url, updated_at: key.updated_at }
    : { secret_name: 'llm-api-key', configured: false }
}

// Never saved, so the page opens on the defaults a new installation sees.
let mattermost = {
  platform: 'mattermost', source: 'none', enabled: false, transport: 'websocket', url: '',
  role: 'classificator', repo: '', base_branch: '',
  max_post_runes: 16383, max_thread_bytes: 65536, thread_window_minutes: 240, allowed_chats: [],
  bot_token_configured: false,
  webhook_token_configured: false, webhook_path: '/api/v1/integrations/mattermost/webhook',
  bot_token_secret: 'mattermost-bot-token', webhook_token_secret: 'mattermost-webhook-token',
  app_token_configured: false, app_token_secret: '',
}
let slack = {
  platform: 'slack', source: 'none', enabled: false, transport: 'websocket', url: '',
  role: 'classificator', repo: '', base_branch: '',
  max_post_runes: 4000, max_thread_bytes: 65536, thread_window_minutes: 240, allowed_chats: [],
  bot_token_configured: false,
  webhook_token_configured: false, app_token_configured: false, webhook_path: '',
  bot_token_secret: 'slack-bot-token', webhook_token_secret: '', app_token_secret: 'slack-app-token',
}
// Long polling is Telegram's one transport; there is no webhook and no app token.
let telegram = {
  platform: 'telegram', source: 'none', enabled: false, transport: 'polling', url: '',
  role: 'classificator', repo: '', base_branch: '',
  max_post_runes: 4000, max_thread_bytes: 65536, thread_window_minutes: 240, allowed_chats: [],
  bot_token_configured: false,
  webhook_token_configured: false, app_token_configured: false, webhook_path: '',
  bot_token_secret: 'telegram-bot-token', webhook_token_secret: '', app_token_secret: '',
}

// Never saved: the backend's default of three days for failed runs, and no
// retention for the rest.
let runRetention = { failed_retention_seconds: 3 * 86400, retention_seconds: 0, source: 'default' }

// Never saved: the backend's default of ten repositories per run.
let analyticsSettings = { retention_seconds: 180 * 86400, max_bytes: 20 * 1024 ** 3, source: 'default' }
let runLimits = { max_repos_per_run: 10, default_max_repos_per_run: 10, max_repos_per_run_ceiling: 32, source: 'default' }
let repositoryPolicy = { enabled: false, allowed: [], max_entries: 1000, source: 'default' }

// The backend's run.AllowedRepoEntry, near enough for the UI: scheme optional
// and https only, a host and at least one whole segment, lower case.
function repoEntry(raw) {
  let s = String(raw ?? '').trim()
  if (!s) return undefined
  if (!s.includes('://')) s = 'https://' + s
  if (!s.startsWith('https://') || /[\s\\%?#@*]/.test(s)) return undefined
  const rest = s.slice('https://'.length).toLowerCase().replace(/\/$/, '').replace(/:443(\/|$)/, '$1')
  const parts = rest.split('/')
  parts[parts.length - 1] = parts[parts.length - 1].replace(/\.git$/, '')
  if (parts.length < 2 || parts.some((p, i) => !p || (i > 0 && (p === '.' || p === '..' || !/^[a-z0-9._-]+$/.test(p))))) {
    return undefined
  }
  return parts.join('/')
}

// The rules runFields applies to a run template's repositories, and the shape a
// stored template comes back in: repos only when there are several.
function checkRepos(run) {
  // Removed from the API and refused, as runFields refuses them: the agent
  // names its own branch and opens its own pull request.
  if (run && 'target_branch' in run) return invalid('target_branch', 'removed: the agent creates and names its own branches')
  if (run && 'create_pr' in run) {
    return invalid('create_pr', 'removed: the agent opens a pull request itself when its task calls for one')
  }
  if (!run?.repos) return null
  if (run.repo || run.base_branch) return invalid('run.repos', 'repos is exclusive with repo and base_branch')
  if (run.repos.length > runLimits.max_repos_per_run) {
    return invalid('run.repos', `a run names at most ${runLimits.max_repos_per_run} repositories, the working one included`)
  }
  for (const [i, r] of run.repos.entries()) {
    if (!r?.url?.trim()) return invalid(`run.repos[${i}].url`, 'a repository needs a url')
    if (i === 0 && (r.name !== undefined || r.depth !== undefined)) {
      return invalid('run.repos[0]', 'the working repository is /workspace: it takes no name or depth')
    }
  }
  if (run.repos.length === 1) {
    const [only] = run.repos
    delete run.repos
    run.repo = only.url
    if (only.base_branch) run.base_branch = only.base_branch
  }
  return null
}

// Starts empty, so the prompt to set one is what the mock shows first.
const apiTokens = [
  { token_id: '01JD7C0000TOKEN000000001', name: 'ci-pipeline', kind: 'service',
    scopes: ['runs:read', 'runs:write'], subject: 'ci', expires_at: iso(-60 * 86400000),
    created_at: iso(30 * 86400000) },
  { token_id: '01JD7C0000TOKEN000000002', name: 'maria-admin', kind: 'service',
    scopes: ['admin'], subject: 'maria', created_at: iso(44 * 86400000) },
  { token_id: '01JD7C0000TOKEN000000003', name: 'run 01JD8QK3R4ZP7WN2XA5T6M9BCD', kind: 'run-mcp',
    scopes: ['runs:write', 'runs:read'], run_id: '01JD8QK3R4ZP7WN2XA5T6M9BCD',
    expires_at: iso(-110 * 60000), created_at: iso(9 * 60000) },
  { token_id: '01JD7C0000TOKEN000000004', name: 'old-laptop', kind: 'service',
    scopes: ['runs:read'], created_at: iso(200 * 86400000), revoked_at: iso(20 * 86400000) },
  { token_id: '01JD7C0000TOKEN000000005', name: 'bootstrap', kind: 'user',
    scopes: ['admin'], created_at: iso(60 * 86400000) },
  { token_id: '01JD7C0000TOKEN000000006', name: 'platform-team', kind: 'service',
    scopes: ['runs:read', 'runs:write', 'roles:read'], subject: 'platform',
    allowed_roles: ['code-reviewer'], created_at: iso(3 * 86400000) },
]

const gitTokens = [
  { secret_name: 'git-token', configured: false },
  { provider: 'github', secret_name: 'git-token-github', configured: false },
  { provider: 'gitlab', secret_name: 'git-token-gitlab', configured: false },
]
const gitCredential = () => ({
  secret_name: 'git-token',
  configured: gitTokens.some((t) => t.configured),
  tokens: gitTokens,
})

// The GitHub App runs on GitHub mint their tokens with; null is none. Its
// private key is never held, as the real backend never sends one back.
let gitHubApp = null
const gitHubAppBody = () => (gitHubApp ? { configured: true, ...gitHubApp } : { configured: false })

// Runs deleted since the mock started, so a deletion is seen to take. The
// fixture is rebuilt on every request, so it is filtered rather than edited.
const deletedRuns = new Set()
const deletedClusters = new Set()

// A refusal the real backend answers with, in its error envelope.
const conflict = (code, message) => ({ status: 409, error: { code, message } })
const invalid = (field, message) => ({ status: 422, error: { code: 'invalid_request', message, field } })

// Schedules are state, unlike the run fixtures: the page is about editing
// them. next_run_at is a rough "the next whole hour" — enough to look alive,
// and the cron itself is the backend's to interpret.
const nextHour = () => {
  const d = new Date()
  d.setUTCMinutes(0, 0, 0)
  d.setUTCHours(d.getUTCHours() + 1)
  return d.toISOString()
}
let scheduleSeq = 0
const schedules = [
  {
    id: '01JD9S0000SCHEDULE000NIGHT', name: 'nightly-deps', description: 'Bump dependencies and open a PR',
    cron: '0 3 * * *', timezone: 'Europe/Berlin', enabled: true, concurrency_policy: 'Forbid',
    starting_deadline_seconds: 3600,
    run: { prompt: 'Update outdated dependencies, run the tests, and open a pull request.',
      agent: 'claude-code', role: 'coder', max_cost_usd: '5',
      repos: [
        { url: 'https://github.com/acme/checkout', base_branch: 'main' },
        { url: 'https://github.com/acme/payments-client', base_branch: 'develop', depth: 0 },
      ] },
    next_run_at: nextHour(), last_fired_at: iso(21 * 3600000), last_run_id: '01JD8Q7NN9GG8HH7II6JJ5KKLL',
    last_outcome: 'submitted', created_by: 'maria', created_at: iso(10 * 86400000),
    updated_by: 'maria', updated_at: iso(2 * 86400000),
  },
  {
    id: '01JD9S0000SCHEDULE00REVIEW', name: 'weekday-review', description: '',
    cron: '30 9 * * 1-5', timezone: 'UTC', enabled: false, concurrency_policy: 'Replace',
    run: { prompt: 'Review the open pull requests and comment on blocking issues.', agent: 'claude-code',
      role: 'code-reviewer', repo: 'https://github.com/acme/platform' },
    last_fired_at: iso(3 * 86400000), last_outcome: 'refused', last_error: 'role: no role named "reviewer"',
    created_by: 'dmitri', created_at: iso(30 * 86400000), updated_by: 'dmitri', updated_at: iso(86400000),
  },
]
const triggeredRuns = []

// Alert receivers: what an Alertmanager notification starts, and the throttle.
// The credential is minted on create and rotate and never shown again.
let receiverSeq = 0
const mintCredential = () => `hla_${Math.random().toString(36).slice(2)}${Math.random().toString(36).slice(2)}`
const alertReceivers = [
  {
    id: '01JD9V0000ALERTRECEIVER001', name: 'on-call-triage', description: 'Production pages from the SRE route',
    enabled: true, throttle_seconds: 3600, webhook_path: '/api/v1/alert-receivers/01JD9V0000ALERTRECEIVER001/alerts',
    run: { prompt: 'Investigate the firing alerts below. Find the likely cause; if it is in this repository, open a pull request.',
      agent: 'claude-code', role: 'coder', repo: 'https://github.com/acme/checkout', max_cost_usd: '3' },
    chat_reply: { platform: 'mattermost', channel_id: '4xp9fdt7pbgium38k5k6p8xxbr', channel_name: 'prod-alerts' },
    last_received_at: iso(7 * 60000), last_outcome: 'throttled', last_run_id: '01JD8Q7NN9GG8HH7II6JJ5KKLL',
    created_by: 'maria', created_at: iso(5 * 86400000), updated_by: 'maria', updated_at: iso(5 * 86400000),
  },
]
const alertDeliveries = {
  '01JD9V0000ALERTRECEIVER001': [
    { id: '01JD9V0000DELIVERY00000003', received_at: iso(7 * 60000), group_key: '{}:{alertname="HighLatency"}',
      status: 'firing', firing: 2, resolved: 0, throttled: ['3f1c9a0b7e2d4c51', 'a90e44c1d2b37f08'], outcome: 'throttled' },
    { id: '01JD9V0000DELIVERY00000002', received_at: iso(12 * 60000), group_key: '{}:{alertname="HighLatency"}',
      status: 'firing', firing: 2, resolved: 0, throttled: ['3f1c9a0b7e2d4c51'], outcome: 'submitted',
      run_id: '01JD8Q7NN9GG8HH7II6JJ5KKLL' },
    { id: '01JD9V0000DELIVERY00000001', received_at: iso(17 * 60000), group_key: '{}:{alertname="HighLatency"}',
      status: 'firing', firing: 1, resolved: 0, throttled: [], outcome: 'submitted', run_id: '01JD8Q7NN9GG8HH7II6JJ5KKLL' },
  ],
}
const alertSuppressions = {
  '01JD9V0000ALERTRECEIVER001': [
    { fingerprint: '3f1c9a0b7e2d4c51', alertname: 'HighLatency', suppressed_until: iso(-43 * 60000),
      run_id: '01JD8Q7NN9GG8HH7II6JJ5KKLL', first_run_at: iso(17 * 60000), last_run_at: iso(17 * 60000), runs: 1, suppressed: 2 },
    { fingerprint: 'a90e44c1d2b37f08', alertname: 'HighLatency', suppressed_until: iso(-48 * 60000),
      run_id: '01JD8Q7NN9GG8HH7II6JJ5KKLL', first_run_at: iso(12 * 60000), last_run_at: iso(12 * 60000), runs: 1, suppressed: 1 },
  ],
}

// Tracker triggers: what a Jira automation rule starts, and what each event did.
let triggerSeq = 1
const trackerTriggers = [
  {
    id: '01JD9V0000TRACKERTRIGG001', kind: 'jira', name: 'shop-development', description: 'Issues labelled ai-agent',
    enabled: true, site_url: 'https://acme.atlassian.net', projects: ['DO', 'SHOP'],
    cooldown_seconds: 120, max_runs_per_issue_per_day: 10, max_runs_per_hour: 20, max_live_runs: 5,
    webhook_path: '/api/v1/hooks/jira/01JD9V0000TRACKERTRIGG001',
    run: { prompt: 'Do what the Jira issue below asks and open a pull request.', agent: 'claude-code', role: 'coder',
      repo: 'https://github.com/acme/checkout', max_cost_usd: '5' },
    last_received_at: iso(3 * 60000), last_outcome: 'skipped', last_run_id: '01JD8QK3R4ZP7WN2XA5T6M9BCD',
    last_error: 'run 01JD8QK3R4ZP7WN2XA5T6M9BCD is still working on DO-640',
    created_by: 'maria', created_at: iso(2 * 86400000), updated_by: 'maria', updated_at: iso(2 * 86400000),
  },
]
const trackerDeliveries = {
  '01JD9V0000TRACKERTRIGG001': [
    { id: '01JD9V0000TRACKDELIV00004', received_at: iso(3 * 60000), issue_key: 'DO-640', outcome: 'skipped',
      reason: 'run 01JD8QK3R4ZP7WN2XA5T6M9BCD is still working on DO-640' },
    { id: '01JD9V0000TRACKDELIV00003', received_at: iso(5 * 60000), issue_key: 'SHOP-12', outcome: 'limited',
      reason: '5 issues are being worked on, the trigger\'s limit' },
    { id: '01JD9V0000TRACKDELIV00002', received_at: iso(6 * 60000), issue_key: 'HR-7', outcome: 'refused',
      reason: 'project HR is not one this trigger takes issues from' },
    { id: '01JD9V0000TRACKDELIV00001', received_at: iso(9 * 60000), issue_key: 'DO-640', outcome: 'submitted',
      run_id: '01JD8QK3R4ZP7WN2XA5T6M9BCD' },
  ],
}
// The fixture runs that stand in for the seeded trigger's.
const trackerIssue = (r) => (r.run_id === '01JD8QK3R4ZP7WN2XA5T6M9BCD' || r.parent_run_id === '01JD8QK3R4ZP7WN2XA5T6M9BCD'
  ? { ...r, tracker_trigger_id: '01JD9V0000TRACKERTRIGG001', issue_key: 'DO-640', issue_url: 'https://acme.atlassian.net/browse/DO-640' }
  : r)

function saveTrackerTrigger(target, payload) {
  const next = { ...target, ...payload }
  if (!/^[a-z0-9]([-a-z0-9_.]*[a-z0-9])?$/.test(next.name ?? '')) {
    return invalid('name', "a name is lower-case letters, digits, '-', '_' and '.'")
  }
  if (!/^https:\/\/[^/?#@]+\/?$/.test(next.site_url ?? '')) {
    return invalid('site_url', "the site's address and nothing after it, such as https://acme.atlassian.net")
  }
  next.site_url = next.site_url.replace(/\/$/, '')
  next.projects = [...new Set((next.projects ?? []).map((p) => p.toUpperCase()))]
  const bad = next.projects.find((p) => !/^[A-Z][A-Z0-9_]{1,31}$/.test(p))
  if (bad) return invalid('projects', `"${bad}" is not a project key; it is what stands before the number in an issue key`)
  if (!next.run?.role) return invalid('run.role', 'a tracker trigger names the role its runs work under')
  if (trackerTriggers.some((t) => t.name === next.name && t.id !== next.id)) {
    return conflict('name_taken', 'a tracker trigger with this name exists')
  }
  return { ...next, updated_by: 'maria-admin', updated_at: iso(0) }
}

// Whether a chat platform's integration is on now, read on every answer so
// that disabling one on the Integrations page shows its warning at once.
const chatEnabled = (platform) => (platform === 'slack' ? slack : platform === 'mattermost' ? mattermost : null)?.enabled === true
const withChat = (r) => ({
  ...r, chat_reply: r.chat_reply ?? null,
  chat_reply_platform_enabled: r.chat_reply ? chatEnabled(r.chat_reply.platform) : true,
})

function saveAlertReceiver(target, payload) {
  const next = { ...target, ...payload, run: payload?.run ?? target.run }
  const badRepos = checkRepos(next.run)
  if (badRepos) return badRepos
  // Absent keeps the stored channel, null clears it; the name is the platform's, never the client's.
  if (payload && 'chat_reply' in payload && payload.chat_reply) {
    const { platform, channel_id: channelID } = payload.chat_reply
    if (platform !== 'mattermost' && platform !== 'slack') return invalid('chat_reply.platform', 'the platform is mattermost or slack')
    if (!chatEnabled(platform)) return invalid('chat_reply.platform', `the ${platform} integration is not enabled`)
    if (!/^[A-Za-z0-9]+$/.test(channelID ?? '')) return invalid('chat_reply.channel_id', 'a channel ID is letters and digits')
    if (channelID.toLowerCase().startsWith('x')) return invalid('chat_reply.channel_id', 'the bot is not a member of this channel')
    next.chat_reply = { platform, channel_id: channelID, channel_name: platform === 'slack' ? 'ops-alerts' : 'prod-alerts' }
  } else {
    next.chat_reply = payload && 'chat_reply' in payload ? null : target.chat_reply ?? null
  }
  if (!/^[a-z0-9]([-a-z0-9_.]*[a-z0-9])?$/.test(next.name ?? '')) {
    return invalid('name', "a name is lower-case letters, digits, '-', '_' and '.'")
  }
  if (!next.run?.role) return invalid('run.role', 'an alert receiver names the role its runs work under')
  if (!next.run?.prompt?.trim()) return invalid('run.prompt', "an alert receiver's prompt is the instruction the alerts are handed over with")
  if (alertReceivers.some((r) => r.name === next.name && r.id !== next.id)) {
    return conflict('name_taken', 'an alert receiver with this name exists')
  }
  next.updated_by = 'maria-admin'
  next.updated_at = iso(0)
  return next
}

// Locks and deferred runs: what agents say they are working on, and the work
// waiting for it. Text in the locks is an agent's own words.
const locks = [
  {
    lock_id: '01JD9T0000LOCK0000000PRODDB', seq: 41, name: 'prod/db/orders',
    description: 'migrating the orders schema (adds refund_state), about 20 minutes',
    acquired_at: iso(6 * 60000), updated_at: iso(6 * 60000), expires_at: iso(-54 * 60000),
    held_by_run: '01JD8Q7NN9GG8HH7II6JJ5KKLL', holder_status: 'Running', holder_role: 'coder',
    holder_created_at: iso(9 * 60000), holder_started_at: iso(8 * 60000), holder_last_activity_at: iso(20000),
  },
]
const deferredRuns = [
  {
    deferred_id: '01JD9T0000DEFERRED00000001', parent_run_id: '01JD8Q7NN9GG8HH7II6JJ5KKLL', state: 'waiting',
    run: { prompt: 'Backfill refund_state for orders created before the migration, then verify the totals.',
      role: 'coder', repo: 'https://github.com/acme/checkout' },
    wait_for_locks: [{ lock_id: '01JD9T0000LOCK0000000PRODDB', live: true }],
    give_up_at: iso(-23 * 3600000), created_by: 'run:01JD8Q7NN9GG8HH7II6JJ5KKLL', created_at: iso(4 * 60000),
  },
]

function saveSchedule(target, payload) {
  const next = { ...target, ...payload, run: payload?.run ?? target.run }
  const badRepos = checkRepos(next.run)
  if (badRepos) return badRepos
  if (!/^[a-z0-9]([-a-z0-9_.]*[a-z0-9])?$/.test(next.name ?? '')) {
    return invalid('name', "a name is lower-case letters, digits, '-', '_' and '.'")
  }
  if (!next.cron?.trim()) return invalid('cron', 'a cron expression is required')
  if (!next.run?.prompt?.trim()) return invalid('run.prompt', 'a run without a prompt has no task')
  if (schedules.some((s) => s.name === next.name && s.id !== next.id)) {
    return conflict('name_taken', 'a schedule with this name exists')
  }
  if (!next.starting_deadline_seconds) delete next.starting_deadline_seconds
  next.next_run_at = next.enabled ? target.next_run_at ?? nextHour() : undefined
  next.updated_by = 'maria-admin'
  next.updated_at = iso(0)
  return next
}

const ACTIVE = new Set(['Leased', 'Dispatched', 'Starting', 'Running', 'Unknown'])
const liveRuns = (runs) => runs.filter((r) => !deletedRuns.has(r.run_id))

// The real backend computes this in SQL; here it is the same arithmetic over
// the in-memory runs, with created_at standing in for queued_at.
function runStats(url, runs, clusters) {
  const since = url.searchParams.get('since')
  if (since && Number.isNaN(Date.parse(since))) {
    return { status: 400, error: { code: 'invalid_request', message: 'since must be an RFC 3339 timestamp', field: 'since' } }
  }
  const quantile = (xs, q) => {
    if (!xs.length) return null
    const s = [...xs].sort((a, b) => a - b)
    const pos = (s.length - 1) * q
    const lo = Math.floor(pos)
    return s[lo] + (s[Math.ceil(pos)] - s[lo]) * (pos - lo)
  }
  const secs = (from, to) => (Date.parse(to) - Date.parse(from)) / 1000
  const groups = new Map()
  for (const r of liveRuns(runs)) {
    if (since && Date.parse(r.created_at) < Date.parse(since)) continue
    const id = r.cluster_id ?? null
    if (!groups.has(id)) groups.set(id, [])
    groups.get(id).push(r)
  }
  return {
    since: since ?? null,
    clusters: [...groups].map(([id, rs]) => {
      const counts = {}
      for (const r of rs) counts[r.status] = (counts[r.status] ?? 0) + 1
      const started = rs.filter((r) => r.started_at)
      const durations = started.filter((r) => r.finished_at).map((r) => secs(r.started_at, r.finished_at))
      const waits = started.map((r) => secs(r.created_at, r.started_at))
      return {
        cluster_id: id,
        cluster_name: clusters.find((c) => c.cluster_id === id)?.name ?? '',
        counts,
        total: rs.length,
        duration_seconds: { p50: quantile(durations, 0.5), p95: quantile(durations, 0.95) },
        queue_wait_seconds: { p50: quantile(waits, 0.5), p95: quantile(waits, 0.95) },
      }
    }),
  }
}

const routes = [
  ['GET', /^\/api\/v1\/runs$/, (_m, url, { runs }) => {
    const wanted = url.searchParams.getAll('status')
    const role = url.searchParams.get('role')
    const agent = url.searchParams.get('agent')
    const cluster = url.searchParams.get('cluster_id')
    const schedule = url.searchParams.get('schedule_id')
    const q = (url.searchParams.get('q') ?? '').toLowerCase()
    let out = [...triggeredRuns, ...runs].filter((r) => !deletedRuns.has(r.run_id)).map(trackerIssue)
    const tracker = url.searchParams.get('tracker_trigger_id')
    if (tracker) out = out.filter((r) => r.tracker_trigger_id === tracker)
    const issue = url.searchParams.get('issue_key')
    if (issue) out = out.filter((r) => r.issue_key === issue)
    if (schedule) out = out.filter((r) => r.schedule_id === schedule)
    // The fixture runs carry no receiver; the one the seeded receiver names stands in for its runs.
    const receiver = url.searchParams.get('alert_receiver_id')
    if (receiver) out = out.filter((r) => alertReceivers.some((a) => a.id === receiver && a.last_run_id === r.run_id))
    if (wanted.length) out = out.filter((r) => wanted.includes(r.status))
    if (role) out = out.filter((r) => r.role === role)
    if (agent) out = out.filter((r) => r.agent === agent)
    if (cluster) out = out.filter((r) => r.cluster_id === cluster)
    if (q) out = out.filter((r) => JSON.stringify(r).toLowerCase().includes(q))
    return { runs: out }
  }],
  ['GET', /^\/api\/v1\/runs\/([^/]+)$/, (m, _u, { runs }) =>
    (!deletedRuns.has(m[1]) && [...triggeredRuns, ...runs].map(trackerIssue).find((r) => r.run_id === m[1])) || 404],
  ['DELETE', /^\/api\/v1\/runs\/([^/]+)$/, (m, _u, { runs }) => {
    if (deletedRuns.has(m[1]) || !runs.some((r) => r.run_id === m[1])) return 404
    deletedRuns.add(m[1])
    return {}
  }],
  ['GET', /^\/api\/v1\/runs\/([^/]+)\/attempts$/, (m, _u, { attempts }) => ({ attempts: attempts[m[1]] ?? [] })],
  // The first run of the list came from a chat message with a screenshot.
  ['GET', /^\/api\/v1\/runs\/([^/]+)\/inputs$/, (m, _u, { runs }) => ({
    inputs: runs[0] && runs[0].run_id === m[1]
      ? [{ file: '1-checkout-error.png', name: 'checkout error.png', media_type: 'image/png',
           size_bytes: 318_204, sha256: 'a'.repeat(64) }]
      : [],
  })],
  ['GET', /^\/api\/v1\/runs\/([^/]+)\/logs$/, (m, _u, { LOG }) => ({
    chunks: [{ key: '000001.log', size_bytes: LOG.length, at: iso(60000), url: `/api/v1/runs/${m[1]}/logs/000001.log` }],
    next_after: '000001.log',
  })],
  ['GET', /^\/api\/v1\/runs\/([^/]+)\/logs\/([^/]+)$/, (_m, _u, { LOG }) => ({ text: LOG })],
  ['GET', /^\/api\/v1\/runs\/([^/]+)\/result$/, (m) => ({
    text: `# ${m[1]}\n\nRefund flow reworked: the partial-refund path now settles against the\noriginal capture instead of opening a second one.\n\n- src/checkout/refund.go — settle against the capture\n- src/checkout/refund_test.go — two cases for the partial path\n\nTests: ok (2.104s)\n`,
  })],
  ['POST', /^\/api\/v1\/runs\/([^/]+)\/(cancel|retry)$/, (m, _u, { runs }) => runs.find((r) => r.run_id === m[1]) ?? 404],
  ['POST', /^\/api\/v1\/runs$/, (_m, _u, { runs }, payload) => checkRepos(payload) ?? runs[0]],
  ['GET', /^\/api\/v1\/roles$/, (_m, _u, { roles }) => ({ roles })],
  // Advisory, like the real one: a source it cannot read is a 200 with a problem.
  ['POST', /^\/api\/v1\/plugin-marketplaces\/inspect$/, (_m, _url, _fx, payload) => {
    const url = String(payload?.url ?? '').trim()
    if (!/^[\w.-]+\/[\w.-]+$/.test(url) && !url.startsWith('https://')) {
      return invalid('url', `${url} is neither owner/repo nor an https:// url`)
    }
    if (url.includes('acme')) {
      return {
        url, found: true, name: 'acme', description: "Acme's agents and skills",
        manifest_path: '.claude-plugin/marketplace.json',
        plugins: [
          { name: 'acme-infra-coder', description: 'Terraform and Helm changes', version: '1.4.0' },
          { name: 'acme-reviewer', description: 'Reviews a pull request against the house rules' },
          { name: 'acme-oncall', description: 'Reads alerts and dashboards' },
        ],
      }
    }
    return { url, found: false, plugins: [], problem: 'no .claude-plugin/marketplace.json on the default branch: the repository may not exist or may not be a marketplace' }
  }],
  ['GET', /^\/api\/v1\/locks$/, (_m, u) => {
    const run = u.searchParams.get('run_id')
    return { locks: locks.filter((l) => !run || l.held_by_run === run) }
  }],
  ['DELETE', /^\/api\/v1\/locks\/([^/]+)$/, (m) => {
    const i = locks.findIndex((l) => l.lock_id === m[1])
    if (i < 0) return 404
    locks.splice(i, 1)
    for (const d of deferredRuns) for (const w of d.wait_for_locks) if (w.lock_id === m[1]) w.live = false
    return {}
  }],
  ['GET', /^\/api\/v1\/deferred-runs$/, (_m, u) => {
    const q = u.searchParams
    return {
      deferred_runs: deferredRuns.filter((d) =>
        (!q.get('state') || d.state === q.get('state')) &&
        (!q.get('parent_run_id') || d.parent_run_id === q.get('parent_run_id')) &&
        (!q.get('run_id') || d.run_id === q.get('run_id'))),
    }
  }],
  ['GET', /^\/api\/v1\/deferred-runs\/([^/]+)$/, (m) => deferredRuns.find((d) => d.deferred_id === m[1]) ?? 404],
  ['POST', /^\/api\/v1\/deferred-runs\/([^/]+)\/cancel$/, (m) => {
    const d = deferredRuns.find((x) => x.deferred_id === m[1])
    if (!d) return 404
    if (d.state !== 'waiting') return conflict('deferred_settled', 'this deferred run is no longer waiting')
    Object.assign(d, { state: 'cancelled', reason: 'cancelled by maria-admin', finished_at: iso(0) })
    return d
  }],
  ['GET', /^\/api\/v1\/tracker-triggers$/, () => ({
    tracker_triggers: [...trackerTriggers].sort((a, b) => a.name.localeCompare(b.name)),
  })],
  ['GET', /^\/api\/v1\/tracker-triggers\/([^/]+)$/, (m) => trackerTriggers.find((t) => t.id === m[1]) ?? 404],
  ['POST', /^\/api\/v1\/tracker-triggers$/, (_m, _u, _fx, payload) => {
    const id = `01JD9V0000TRACKERTRIGG${String(++triggerSeq).padStart(3, '0')}`
    const saved = saveTrackerTrigger({
      id, kind: 'jira', description: '', enabled: true, webhook_path: `/api/v1/hooks/jira/${id}`,
      created_by: 'maria-admin', created_at: iso(0),
    }, payload)
    if (saved.error) return saved
    trackerTriggers.push(saved)
    return { ...saved, token: mintCredential().replace('hla_', 'hlh_') }
  }],
  ['PATCH', /^\/api\/v1\/tracker-triggers\/([^/]+)$/, (m, _u, _fx, payload) => {
    const i = trackerTriggers.findIndex((t) => t.id === m[1])
    if (i < 0) return 404
    const saved = saveTrackerTrigger(trackerTriggers[i], payload)
    if (!saved.error) trackerTriggers[i] = saved
    return saved
  }],
  ['DELETE', /^\/api\/v1\/tracker-triggers\/([^/]+)$/, (m) => {
    const i = trackerTriggers.findIndex((t) => t.id === m[1])
    if (i < 0) return 404
    trackerTriggers.splice(i, 1)
    return {}
  }],
  ['POST', /^\/api\/v1\/tracker-triggers\/([^/]+)\/rotate-token$/, (m) => {
    const t = trackerTriggers.find((x) => x.id === m[1])
    return t ? { ...t, token: mintCredential().replace('hla_', 'hlh_') } : 404
  }],
  ['GET', /^\/api\/v1\/tracker-triggers\/([^/]+)\/deliveries$/, (m) => ({ deliveries: trackerDeliveries[m[1]] ?? [] })],
  ['GET', /^\/api\/v1\/alert-receivers$/, () => ({
    alert_receivers: [...alertReceivers].sort((a, b) => a.name.localeCompare(b.name)).map(withChat),
  })],
  ['GET', /^\/api\/v1\/alert-receivers\/([^/]+)$/, (m) => {
    const r = alertReceivers.find((x) => x.id === m[1])
    return r ? withChat(r) : 404
  }],
  ['POST', /^\/api\/v1\/alert-receivers$/, (_m, _u, _fx, payload) => {
    const id = `01JD9V0000ALERTRECEIVER${String(++receiverSeq + 1).padStart(3, '0')}`
    const saved = saveAlertReceiver({
      id, description: '', enabled: true, throttle_seconds: 3600,
      webhook_path: `/api/v1/alert-receivers/${id}/alerts`, created_by: 'maria-admin', created_at: iso(0),
    }, payload)
    if (saved.error) return saved
    alertReceivers.push(saved)
    return { ...withChat(saved), token: mintCredential() }
  }],
  ['PATCH', /^\/api\/v1\/alert-receivers\/([^/]+)$/, (m, _u, _fx, payload) => {
    const i = alertReceivers.findIndex((r) => r.id === m[1])
    if (i < 0) return 404
    const saved = saveAlertReceiver(alertReceivers[i], payload)
    if (saved.error) return saved
    alertReceivers[i] = saved
    return withChat(saved)
  }],
  ['DELETE', /^\/api\/v1\/alert-receivers\/([^/]+)$/, (m) => {
    const i = alertReceivers.findIndex((r) => r.id === m[1])
    if (i < 0) return 404
    alertReceivers.splice(i, 1)
    return {}
  }],
  ['POST', /^\/api\/v1\/alert-receivers\/([^/]+)\/rotate-token$/, (m) => {
    const r = alertReceivers.find((x) => x.id === m[1])
    return r ? { ...withChat(r), token: mintCredential() } : 404
  }],
  ['GET', /^\/api\/v1\/alert-receivers\/([^/]+)\/deliveries$/, (m) => ({ deliveries: alertDeliveries[m[1]] ?? [] })],
  ['GET', /^\/api\/v1\/alert-receivers\/([^/]+)\/suppressions$/, (m) => ({ suppressions: alertSuppressions[m[1]] ?? [] })],
  ['DELETE', /^\/api\/v1\/alert-receivers\/([^/]+)\/suppressions(?:\/([^/]+))?$/, (m) => {
    const rows = alertSuppressions[m[1]] ?? []
    const keep = m[2] ? rows.filter((s) => s.fingerprint !== m[2]) : []
    alertSuppressions[m[1]] = keep
    return { cleared: rows.length - keep.length }
  }],
  ['GET', /^\/api\/v1\/schedules$/, () => ({ schedules: [...schedules].sort((a, b) => a.name.localeCompare(b.name)) })],
  ['GET', /^\/api\/v1\/schedules\/([^/]+)$/, (m) => schedules.find((s) => s.id === m[1]) ?? 404],
  ['POST', /^\/api\/v1\/schedules$/, (_m, _u, _fx, payload) => {
    const id = `01JD9S0000SCHEDULE${String(++scheduleSeq).padStart(8, '0')}`
    const saved = saveSchedule({
      id, description: '', timezone: 'UTC', enabled: true, concurrency_policy: 'Forbid',
      created_by: 'maria-admin', created_at: iso(0),
    }, payload)
    if (!saved.error) schedules.push(saved)
    return saved
  }],
  ['PATCH', /^\/api\/v1\/schedules\/([^/]+)$/, (m, _u, _fx, payload) => {
    const i = schedules.findIndex((s) => s.id === m[1])
    if (i < 0) return 404
    const saved = saveSchedule(schedules[i], payload)
    if (!saved.error) schedules[i] = saved
    return saved
  }],
  ['DELETE', /^\/api\/v1\/schedules\/([^/]+)$/, (m) => {
    const i = schedules.findIndex((s) => s.id === m[1])
    if (i < 0) return 404
    schedules.splice(i, 1)
    return {}
  }],
  ['POST', /^\/api\/v1\/schedules\/([^/]+)\/run$/, (m) => {
    const schedule = schedules.find((s) => s.id === m[1])
    if (!schedule) return 404
    const run = {
      run_id: `01JD9R${String(Date.now()).slice(-20).padStart(20, '0')}`, status: 'Queued',
      agent: schedule.run.agent ?? 'claude-code', model: schedule.run.model ?? 'claude-opus-5',
      role: schedule.run.role, repo: schedule.run.repos?.[0]?.url ?? schedule.run.repo, epoch: 0, attempt: 0, cost_usd: '0.0000',
      input_tokens: 0, output_tokens: 0, num_turns: 0, depth: 0, schedule_id: schedule.id,
      created_by: 'maria-admin', created_via: 'api', created_at: iso(0),
    }
    triggeredRuns.unshift(run)
    return run
  }],
  ['GET', /^\/api\/v1\/clusters$/, (_m, _u, { runs, clusters }) => ({
    clusters: clusters
      .filter((c) => !deletedClusters.has(c.cluster_id))
      .map((c) => ({
        ...c,
        active_runs: liveRuns(runs).filter(
          (r) => r.cluster_id === c.cluster_id && ACTIVE.has(r.status),
        ).length,
      })),
  })],
  ['GET', /^\/api\/v1\/stats\/runs$/, (_m, url, { runs, clusters }) => runStats(url, runs, clusters)],
  ['PATCH', /^\/api\/v1\/clusters\/([^/]+)$/, (m, _u, { clusters }, payload) => {
    const cluster = clusters.find((c) => c.cluster_id === m[1])
    if (!cluster) return 404
    if (payload?.role_source && clusters.some((c) => c !== cluster && c.role_source)) {
      return conflict('role_source_taken', 'another cluster is the role source; turn it off there first')
    }
    cluster.role_source = !!payload?.role_source
    return { cluster_id: cluster.cluster_id, name: cluster.name, role_source: cluster.role_source }
  }],
  ['DELETE', /^\/api\/v1\/clusters\/([^/]+)$/, (m, _u, { runs, clusters }) => {
    const cluster = clusters.find((c) => c.cluster_id === m[1])
    if (!cluster || deletedClusters.has(m[1])) return 404
    if (cluster.status !== 'Revoked') {
      return conflict('cluster_live', 'this cluster has not been revoked; revoke it before deleting it')
    }
    const n = runs.filter((r) => !deletedRuns.has(r.run_id) && r.cluster_id === m[1]).length
    if (n > 0) {
      return conflict('cluster_in_use',
        `${n} run${n === 1 ? ' still records' : 's still record'} this cluster as where ${n === 1 ? 'it' : 'they'} ran; delete them first, or let run retention remove them`)
    }
    deletedClusters.add(m[1])
    return {}
  }],
  ['GET', /^\/api\/v1\/clusters\/bootstrap-tokens$/, () => ({
    bootstrap_tokens: [
      { token_id: '01JD7B0000BOOTSTRAP00001', name: 'prod-eu-west-1', expires_at: iso(-2 * 86400000),
        max_uses: 1, uses: 1, created_by: 'maria', created_at: iso(31 * 86400000) },
      { token_id: '01JD7B0000BOOTSTRAP00002', name: 'staging', expires_at: iso(-86400000),
        max_uses: 3, uses: 0, created_by: 'dmitri', created_at: iso(2 * 86400000) },
    ],
  })],
  ['GET', /^\/api\/v1\/tokens$/, (_m, url) => {
    // The backend narrows by kind (repeatable) and run_id; so does this.
    const kinds = url.searchParams.getAll('kind')
    const runId = url.searchParams.get('run_id')
    return {
      tokens: apiTokens.filter((t) =>
        !deletedRuns.has(t.run_id) &&
        (kinds.length === 0 || kinds.includes(t.kind)) &&
        (!runId || t.run_id === runId)),
    }
  }],
  ['DELETE', /^\/api\/v1\/tokens\/([^/]+)$/, () => ({})],
  ['POST', /^\/api\/v1\/tokens\/([^/]+)\/remove$/, () => ({})],
  ['GET', /^\/api\/v1\/model-credential$/, () => modelCredential()],
  ['GET', /^\/api\/v1\/model-credentials$/, () => ({
    credentials: modelKeys.map(modelKeyView),
    defaults: Object.fromEntries(Object.entries(modelDefaults).filter(([, v]) => v)),
  })],
  ['PUT', /^\/api\/v1\/model-credentials\/([^/]+)$/, (m, _url, _fx, payload) => {
    const name = decodeURIComponent(m[1])
    const agents = AGENTS.filter((a) => payload?.agents?.includes(a))
    if (agents.length === 0) return invalid('agents', 'name at least one agent the key is for')
    const existing = modelKeys.find((k) => k.name === name)
    const setsKey = !!(payload?.value || payload?.ref)
    if (!existing && !setsKey) return invalid('value', 'either value or ref is required for a new credential')
    const type = setsKey ? payload.type : existing.type
    if (type === 'oauth_token' && agents.some((a) => a !== 'claude-code')) {
      return invalid('agents', 'a Claude subscription OAuth token works with claude-code only')
    }
    const dropped = AGENTS.filter((a) => modelDefaults[a] === name && !agents.includes(a))
    if (dropped.length) {
      return { status: 409, error: { code: 'credential_in_use',
        message: `model credential "${name}" is in use: it is the default key for ${dropped.join(', ')}` } }
    }
    const key = {
      ...(existing ?? { name, secret_name: `model-credential-${name}`, created_by: 'maria-admin' }),
      agents, description: payload?.description ?? '', updated_at: iso(0),
      ...(setsKey ? { type, kind: payload.value ? 'managed' : 'referenced', ref: payload.ref, base_url: payload.base_url } : {}),
    }
    modelKeys = existing ? modelKeys.map((k) => (k.name === name ? key : k)) : [...modelKeys, key]
    return modelKeyView(key)
  }],
  ['DELETE', /^\/api\/v1\/model-credentials\/([^/]+)$/, (m) => {
    const name = decodeURIComponent(m[1])
    if (!modelKeys.some((k) => k.name === name)) return 404
    const defaults = AGENTS.filter((a) => modelDefaults[a] === name)
    const roles = modelKeyRoles[name] ?? []
    if (defaults.length || roles.length) {
      const parts = [
        ...(defaults.length ? [`it is the default key for ${defaults.join(', ')}`] : []),
        ...(roles.length ? [`roles use it: ${roles.join(', ')}`] : []),
      ]
      return { status: 409, error: { code: 'credential_in_use', message: `model credential "${name}" is in use: ${parts.join('; ')}` } }
    }
    modelKeys = modelKeys.filter((k) => k.name !== name)
    return {}
  }],
  ['PUT', /^\/api\/v1\/model-credential-defaults\/([^/]+)$/, (m, _url, _fx, payload) => {
    const agent = decodeURIComponent(m[1])
    const key = modelKeys.find((k) => k.name === payload?.credential)
    if (!key) return invalid('credential', `no model credential named "${payload?.credential}"`)
    if (!key.agents.includes(agent)) return invalid('agent', `model credential "${key.name}" is not for ${agent}`)
    modelDefaults = { ...modelDefaults, [agent]: key.name }
    return {}
  }],
  ['DELETE', /^\/api\/v1\/model-credential-defaults\/([^/]+)$/, (m) => {
    modelDefaults = { ...modelDefaults, [decodeURIComponent(m[1])]: undefined }
    return {}
  }],
  ['GET', /^\/api\/v1\/stats\/model-credentials$/, () => ({
    since: null,
    credentials: [
      { credential: 'default', runs: 42, cost_usd: '18.420000', input_tokens: 5_400_000, output_tokens: 610_000,
        cache_read_tokens: 12_000_000, cache_write_tokens: 900_000 },
      { credential: 'team-a', runs: 7, cost_usd: '3.150000', input_tokens: 820_000, output_tokens: 95_000,
        cache_read_tokens: 1_400_000, cache_write_tokens: 120_000 },
    ],
  })],
  ['GET', /^\/api\/v1\/stats\/roles$/, () => ({
    since: null,
    roles: [
      { role: 'reviewer', agent: 'claude-code', runs: 31, counts: { Succeeded: 28, Failed: 3 }, attempts: 33,
        cost_usd: '14.200000', input_tokens: 4_100_000, output_tokens: 480_000, cache_read_tokens: 9_000_000,
        cache_write_tokens: 700_000, turns: 620, duration_seconds: { p50: 310, p95: 1240 } },
      { role: null, agent: 'codex', runs: 11, counts: { Succeeded: 11 }, attempts: 11,
        cost_usd: '0.000000', input_tokens: 900_000, output_tokens: 120_000, cache_read_tokens: 0,
        cache_write_tokens: 0, turns: 88, duration_seconds: { p50: 95, p95: 400 } },
    ],
  })],
  ['GET', /^\/api\/v1\/analytics-settings$/, () => analyticsSettings],
  ['PUT', /^\/api\/v1\/analytics-settings$/, (_m, _url, _fx, payload) => {
    analyticsSettings = { ...payload, source: 'database', updated_by: 'maria-admin', updated_at: iso(0) }
    return analyticsSettings
  }],
  ['GET', /^\/api\/v1\/run-retention$/, () => runRetention],
  ['PUT', /^\/api\/v1\/run-retention$/, (_m, _url, _fx, payload) => {
    const seconds = payload?.failed_retention_seconds
    if (typeof seconds !== 'number') {
      return invalid('failed_retention_seconds', 'failed_retention_seconds is required; 0 keeps failed runs for ever')
    }
    if (seconds < 0 || (seconds > 0 && seconds < 3600)) {
      return invalid('failed_retention_seconds', 'must be at least 3600 (an hour), or 0 to keep failed runs for ever')
    }
    runRetention = {
      ...runRetention, failed_retention_seconds: seconds, source: 'database',
      updated_by: 'maria-admin', updated_at: iso(0),
    }
    return runRetention
  }],
  ['GET', /^\/api\/v1\/run-limits$/, () => runLimits],
  ['PUT', /^\/api\/v1\/run-limits$/, (_m, _url, _fx, payload) => {
    const n = payload?.max_repos_per_run
    if (!Number.isInteger(n) || n < 1 || n > runLimits.max_repos_per_run_ceiling) {
      return invalid('max_repos_per_run', `max_repos_per_run is a whole number from 1 to ${runLimits.max_repos_per_run_ceiling}`)
    }
    runLimits = { ...runLimits, max_repos_per_run: n, source: 'database', updated_by: 'maria-admin', updated_at: iso(0) }
    return runLimits
  }],
  ['GET', /^\/api\/v1\/repository-policy$/, () => repositoryPolicy],
  ['PUT', /^\/api\/v1\/repository-policy$/, (_m, _url, _fx, payload) => {
    if (typeof payload?.enabled !== 'boolean') return invalid('enabled', 'enabled is required')
    if (!Array.isArray(payload?.allowed)) return invalid('allowed', 'allowed is required; send [] for no entries')
    const allowed = []
    for (const [i, raw] of payload.allowed.entries()) {
      const entry = repoEntry(raw)
      if (!entry) return invalid(`allowed[${i}]`, `${JSON.stringify(raw)} is not https://host/owner or host/owner/repo`)
      if (!allowed.includes(entry)) allowed.push(entry)
    }
    if (payload.enabled && allowed.length === 0) {
      return invalid('allowed', 'a list that is on needs at least one entry; an empty one would refuse every run with a repository')
    }
    repositoryPolicy = { ...repositoryPolicy, enabled: payload.enabled, allowed, source: 'database', updated_by: 'maria-admin', updated_at: iso(0) }
    return repositoryPolicy
  }],
  ['GET', /^\/api\/v1\/integrations\/mattermost$/, () => mattermost],
  ['PUT', /^\/api\/v1\/integrations\/mattermost$/, (_m, _url, _fx, payload) => {
    const { bot_token, webhook_tokens, ...rest } = payload ?? {}
    mattermost = {
      ...mattermost, ...rest, source: 'database', updated_by: 'maria-admin', updated_at: iso(0),
      bot_token_configured: mattermost.bot_token_configured || !!bot_token,
      webhook_token_configured: mattermost.webhook_token_configured || !!webhook_tokens,
    }
    return mattermost
  }],
  ['GET', /^\/api\/v1\/integrations\/slack$/, () => slack],
  ['PUT', /^\/api\/v1\/integrations\/slack$/, (_m, _url, _fx, payload) => {
    const { bot_token, app_token, webhook_tokens: _ignored, ...rest } = payload ?? {}
    slack = {
      ...slack, ...rest, source: 'database', updated_by: 'maria-admin', updated_at: iso(0),
      bot_token_configured: slack.bot_token_configured || !!bot_token,
      app_token_configured: slack.app_token_configured || !!app_token,
    }
    return slack
  }],
  ['GET', /^\/api\/v1\/integrations\/telegram$/, () => telegram],
  ['PUT', /^\/api\/v1\/integrations\/telegram$/, (_m, _url, _fx, payload) => {
    const { bot_token, app_token: _a, webhook_tokens: _w, ...rest } = payload ?? {}
    const chats = Array.isArray(rest.allowed_chats) ? rest.allowed_chats.map((c) => String(c).trim()).filter(Boolean) : []
    const bad = chats.find((c) => !/^-?\d+$/.test(c))
    if (bad) return invalid('allowed_chats', `allowed_chats has ${JSON.stringify(bad)}; a Telegram chat id is an integer`)
    if (rest.enabled && chats.length === 0) return invalid('allowed_chats', 'an enabled Telegram integration needs at least one allowed chat')
    if (rest.transport !== undefined && rest.transport !== 'polling') return invalid('transport', 'the transport for telegram is polling')
    if (Number(rest.max_post_runes) > 4096) return invalid('max_post_runes', 'max_post_runes is at most 4096 for telegram')
    if (rest.enabled && !telegram.bot_token_configured && !bot_token) return invalid('bot_token', 'an enabled integration needs the bot token')
    telegram = {
      ...telegram, ...rest, allowed_chats: chats, transport: 'polling', source: 'database', updated_by: 'maria-admin', updated_at: iso(0),
      bot_token_configured: telegram.bot_token_configured || !!bot_token,
    }
    return telegram
  }],
  ['GET', /^\/api\/v1\/git-credential$/, () => gitCredential()],
  ['GET', /^\/api\/v1\/git-credential\/github-app$/, () => gitHubAppBody()],
  ['PUT', /^\/api\/v1\/git-credential\/github-app$/, (_m, _url, _fx, payload) => {
    if (gitHubApp?.source === 'environment') return invalid('', 'the GitHub App is set by the deployment (HALIPHRON_GITHUB_APP_*) and cannot be changed here')
    const appID = String(payload?.app_id ?? '').trim()
    if (!appID) return invalid('app_id', 'app_id is required')
    const key = String(payload?.private_key ?? '').trim()
    if (key && !key.includes('PRIVATE KEY')) return invalid('private_key', 'private_key is not a PEM private key')
    if (!key && !gitHubApp) return invalid('private_key', 'private_key is required')
    const host = String(payload?.host ?? '').trim().toLowerCase()
    // The key is not kept: the mock only needs to know there is one.
    gitHubApp = {
      source: 'stored', app_id: appID, host: host || 'github.com', allow_workflows: !!payload?.allow_workflows,
      name: 'haliphron-runs', owners: ['acme', 'acme-labs'],
    }
    return gitHubAppBody()
  }],
  ['DELETE', /^\/api\/v1\/git-credential\/github-app$/, () => {
    if (gitHubApp?.source === 'environment') return invalid('', 'the GitHub App is set by the deployment (HALIPHRON_GITHUB_APP_*) and cannot be removed here')
    gitHubApp = null
    return {}
  }],
  ['PUT', /^\/api\/v1\/git-credential$/, (_m, _url, _fx, payload) => {
    const token = gitTokens.find((t) => t.provider === payload?.provider)
    if (token) Object.assign(token, { configured: true, kind: 'managed', updated_at: iso(0) })
    return gitCredential()
  }],
  ['GET', /^\/api\/v1\/secrets$/, () => ({
    secrets: [
      ...modelKeys.map((k) => ({ name: k.secret_name, kind: k.kind, ref: k.ref, updated_at: k.updated_at })),
      ...gitTokens
        .filter((t) => t.configured)
        .map((t) => ({ name: t.secret_name, kind: 'managed', updated_at: t.updated_at })),
      { name: 'anthropic-api-key', kind: 'managed', updated_at: iso(60 * 86400000), rotated_at: iso(9 * 86400000) },
      { name: 'github-app-key', kind: 'managed', updated_at: iso(88 * 86400000) },
      { name: 'openai-api-key', kind: 'referenced', ref: 'vault://kv/data/agents#openai', updated_at: iso(12 * 86400000) },
    ],
  })],
]

const MIME = { '.html': 'text/html', '.js': 'text/javascript', '.css': 'text/css', '.map': 'application/json', '.svg': 'image/svg+xml' }

createServer(async (req, res) => {
  const url = new URL(req.url, 'http://localhost')

  if (url.pathname.startsWith('/api/')) {
    const auth = req.headers.authorization ?? ''
    if (auth !== `Bearer ${TOKEN}`) {
      res.writeHead(401, { 'content-type': 'application/json' })
      return res.end(JSON.stringify({ error: { code: 'unauthenticated', message: 'a bearer token is required' } }))
    }
    let payload
    if (req.method === 'PUT' || req.method === 'POST' || req.method === 'PATCH') {
      let raw = ''
      for await (const chunk of req) raw += chunk
      try {
        payload = raw ? JSON.parse(raw) : undefined
      } catch {
        payload = undefined
      }
    }
    for (const [method, pattern, handle] of routes) {
      const m = url.pathname.match(pattern)
      if (!m || req.method !== method) continue
      const body = handle(m, url, snapshot(), payload)
      if (body === 404) {
        res.writeHead(404, { 'content-type': 'application/json' })
        return res.end(JSON.stringify({ error: { code: 'not_found', message: 'no such object' } }))
      }
      if (body?.error) {
        res.writeHead(body.status, { 'content-type': 'application/json' })
        return res.end(JSON.stringify({ error: body.error }))
      }
      if (body?.text !== undefined) {
        res.writeHead(200, { 'content-type': 'text/plain; charset=utf-8' })
        return res.end(body.text)
      }
      res.writeHead(200, { 'content-type': 'application/json' })
      return res.end(JSON.stringify(body))
    }
    res.writeHead(404, { 'content-type': 'application/json' })
    return res.end(JSON.stringify({ error: { code: 'not_found', message: `no route for ${req.method} ${url.pathname}` } }))
  }

  // Everything else is the bundle, with the SPA fallback nginx also does.
  const path = normalize(url.pathname).replace(/^(\.\.[/\\])+/, '')
  const name = path === '/' ? 'index.html' : path
  try {
    const file = await readFile(join(DIST, name))
    // Keyed off the resolved name, not the request path: "/" has no extension,
    // and answering the document as octet-stream makes the browser download
    // the SPA instead of running it.
    res.writeHead(200, { 'content-type': MIME[extname(name)] ?? 'application/octet-stream' })
    res.end(file)
  } catch {
    try {
      res.writeHead(200, { 'content-type': 'text/html' })
      res.end(await readFile(join(DIST, 'index.html')))
    } catch {
      res.writeHead(500)
      res.end('run `npm run build` first')
    }
  }
}).listen(PORT, '127.0.0.1', () => {
  console.log(`mock haliphron on http://127.0.0.1:${PORT} — token: ${TOKEN}`)
})
