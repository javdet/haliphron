import { useCallback, useState } from 'react'
import { Field, Rows, Section, StringList } from './ui'
import { marketplaceIn, marketplaceOut, PluginsEditor, type MarketplaceRow, type PluginsState } from './PluginsEditor'
import { useClusters, useModelCredentials, useRoles, useSecrets } from '../api/hooks'
import {
  AGENT_TYPES,
  type AgentType,
  PERMISSION_MODES,
  type McpServer,
  type McpTransport,
  type RoleSpec,
} from '../api/types'

/**
 * The role editor.
 *
 * This replaced a JSON textarea, and the argument for that textarea is worth
 * answering rather than deleting: a form with a field per key is a second,
 * private schema that goes out of date silently, while a document editor goes
 * out of date loudly, at the backend's own validation.
 *
 * The answer is that this form does not own the document. `split` peels off the
 * keys it can render and keeps the rest verbatim; `merge` puts them back. A key
 * this build has never heard of survives an edit here, which is the same
 * forward-compatibility rule the backend applies when it ignores what it does
 * not understand. The raw editor is still one click away for everything else.
 */

/** The keys this form renders. Everything else is carried through untouched. */
const KNOWN = [
  'description', 'agent', 'model', 'image', 'permissionMode', 'maxTurns', 'systemPrompt', 'env',
  'secretEnv', 'mcpServers', 'toolPolicy', 'plugins', 'configFiles', 'clusterSelector', 'environments',
  'modelCredential', 'resources', 'reportProgress', 'delegation', 'canStart',
] as const

export interface RoleFormState {
  description: string
  agent: string
  model: string
  image: string
  permissionMode: string
  maxTurns: string
  systemPrompt: string
  allow: string[]
  deny: string[]
  marketplaces: MarketplaceRow[]
  plugins: string[]
  openCodePlugins: string[]
  trustRepositorySources: boolean
  mcpServers: McpServer[]
  env: { name: string; value: string }[]
  secretEnv: { name: string; secret: string }[]
  /** The model key the role's runs use; empty for the agent's default. */
  modelCredential: string
  configFiles: { name: string; body: string }[]
  environments: string[]
  reportProgress: boolean
  delegation: boolean
  /** The roles its runs may start; null when the role does not say, which is not the empty list. */
  canStart: string[] | null
  /** The agent container's limits, and the requests below them. Blank is unset. */
  limits: Quantities
  requests: Quantities
  /**
   * Everything this build does not render, kept so it survives a save: the
   * top-level keys, and the nested ones inside the two objects the form
   * rebuilds rather than edits in place.
   */
  rest: Record<string, unknown>
  restToolPolicy: Record<string, unknown>
  restPlugins: Record<string, unknown>
  restResources: Record<string, unknown>
  restRequests: Record<string, unknown>
}

/** The three quantities a role sets, as typed: Kubernetes quantity strings. */
export interface Quantities {
  cpu: string
  memory: string
  ephemeralStorage: string
}

/** The sub-keys the form renders, per nested object. */
const KNOWN_TOOL_POLICY = ['allow', 'deny']
const KNOWN_PLUGINS = ['marketplaces', 'enabled', 'opencode', 'trustRepositorySources']
const KNOWN_QUANTITIES = ['cpu', 'memory', 'ephemeralStorage']
const KNOWN_RESOURCES = [...KNOWN_QUANTITIES, 'requests']

function quantitiesIn(value: unknown): Quantities {
  const v = (typeof value === 'object' && value !== null ? value : {}) as Record<string, unknown>
  const str = (x: unknown) => (typeof x === 'string' ? x : '')
  return { cpu: str(v.cpu), memory: str(v.memory), ephemeralStorage: str(v.ephemeralStorage) }
}

/** The quantities that are set, trimmed; blank ones are left out, not sent empty. */
function quantitiesOut(q: Quantities): Record<string, string> {
  return Object.fromEntries(
    Object.entries(q)
      .map(([k, v]) => [k, v.trim()] as const)
      .filter(([, v]) => v !== ''),
  )
}

function others(value: unknown, known: string[]): Record<string, unknown> {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) return {}
  return Object.fromEntries(Object.entries(value).filter(([k]) => !known.includes(k)))
}

export function split(spec: RoleSpec | undefined): RoleFormState {
  const s = spec ?? {}
  const rest: Record<string, unknown> = {}
  for (const [key, value] of Object.entries(s)) {
    if (!(KNOWN as readonly string[]).includes(key)) rest[key] = value
  }
  return {
    description: s.description ?? '',
    agent: typeof s.agent === 'string' ? s.agent : '',
    model: s.model ?? '',
    image: s.image ?? '',
    permissionMode: s.permissionMode ?? '',
    maxTurns: s.maxTurns ? String(s.maxTurns) : '',
    systemPrompt: s.systemPrompt ?? '',
    allow: s.toolPolicy?.allow ?? [],
    deny: s.toolPolicy?.deny ?? [],
    marketplaces: (s.plugins?.marketplaces ?? []).map(marketplaceIn),
    plugins: s.plugins?.enabled ?? [],
    openCodePlugins: s.plugins?.opencode ?? [],
    // Unset means true. The default is the product decision and the form must
    // not turn "the role never said" into "the role said no".
    trustRepositorySources: s.plugins?.trustRepositorySources ?? false,
    mcpServers: s.mcpServers ?? [],
    env: s.env ?? [],
    secretEnv: s.secretEnv ?? [],
    modelCredential: typeof s.modelCredential === 'string' ? s.modelCredential : '',
    configFiles: Object.entries(s.configFiles ?? {}).map(([name, body]) => ({ name, body })),
    environments: Array.isArray(s.environments) ? s.environments.filter((e) => typeof e === 'string') : [],
    reportProgress: s.reportProgress === true,
    delegation: s.delegation === true,
    canStart: Array.isArray(s.canStart) ? s.canStart.filter((r) => typeof r === 'string') : null,
    rest,
    restToolPolicy: others(s.toolPolicy, KNOWN_TOOL_POLICY),
    restPlugins: others(s.plugins, KNOWN_PLUGINS),
    limits: quantitiesIn(s.resources),
    requests: quantitiesIn(s.resources?.requests),
    restResources: others(s.resources, KNOWN_RESOURCES),
    restRequests: others(s.resources?.requests, KNOWN_QUANTITIES),
  }
}

export function merge(form: RoleFormState): RoleSpec {
  const spec: RoleSpec = { ...form.rest }

  const set = <K extends keyof RoleSpec>(key: K, value: RoleSpec[K], keep: boolean) => {
    if (keep) spec[key] = value
    else delete spec[key]
  }

  set('description', form.description.trim(), !!form.description.trim())
  set('agent', form.agent, !!form.agent)
  // A key is chosen for an agent, so it is kept only with one.
  set('modelCredential', form.modelCredential, !!form.modelCredential && !!form.agent)
  set('model', form.model.trim(), !!form.model.trim())
  set('image', form.image.trim(), !!form.image.trim())
  set('permissionMode', form.permissionMode as RoleSpec['permissionMode'], !!form.permissionMode)

  const turns = Number(form.maxTurns)
  set('maxTurns', turns, !!form.maxTurns && Number.isFinite(turns) && turns > 0)

  // Sent as written, not trimmed: whitespace inside a prompt can be meaningful,
  // and the pod trims the ends itself. Omitted when there is nothing but
  // whitespace, so an emptied field clears the prompt rather than storing "".
  set('systemPrompt', form.systemPrompt, !!form.systemPrompt.trim())

  // Omitted rather than sent empty. An absent toolPolicy means the role adds no
  // narrowing of its own and the installation's ceiling applies — which is what
  // "allow everything" means here. Sending {allow: [], deny: []} would say the
  // same thing today and is one backend change away from meaning "allow
  // nothing", so the form does not say it.
  const policy = {
    ...form.restToolPolicy,
    ...(form.allow.length ? { allow: form.allow } : {}),
    ...(form.deny.length ? { deny: form.deny } : {}),
  }
  set('toolPolicy', policy, Object.keys(policy).length > 0)

  const marketplaces = form.marketplaces.filter((m) => m.url.trim()).map(marketplaceOut)
  const plugins = {
    ...form.restPlugins,
    ...(marketplaces.length ? { marketplaces } : {}),
    ...(form.plugins.length ? { enabled: form.plugins } : {}),
    ...(form.openCodePlugins.length ? { opencode: form.openCodePlugins } : {}),
    // Only sent when it is not the default, so a role that never had an opinion
    // does not acquire one by being opened in this form.
    ...(form.trustRepositorySources ? { trustRepositorySources: true } : {}),
  }
  set('plugins', plugins, Object.keys(plugins).length > 0)

  const servers = form.mcpServers.filter((m) => m.name.trim())
  set('mcpServers', servers, servers.length > 0)

  const env = form.env.filter((e) => e.name.trim())
  set('env', env, env.length > 0)

  const secretEnv = form.secretEnv
    .filter((e) => e.name.trim())
    .map((e) => ({ name: e.name.trim(), secret: e.secret.trim() }))
  set('secretEnv', secretEnv, secretEnv.length > 0)

  set('environments', form.environments, form.environments.length > 0)
  set('reportProgress', true, form.reportProgress)
  set('delegation', true, form.delegation)
  // Kept when empty: [] starts nothing, and leaving it out would say the opposite.
  set('canStart', form.canStart ?? [], form.canStart !== null)

  const requests = { ...form.restRequests, ...quantitiesOut(form.requests) }
  const resources = {
    ...form.restResources,
    ...quantitiesOut(form.limits),
    ...(Object.keys(requests).length ? { requests } : {}),
  }
  set('resources', resources, Object.keys(resources).length > 0)

  const files = form.configFiles.filter((f) => f.name.trim())
  set(
    'configFiles',
    Object.fromEntries(files.map((f) => [f.name.trim(), f.body])),
    files.length > 0,
  )

  return spec
}

/** Mirrors backend/app.MaxRoleDescriptionBytes. Bytes, not characters. */
const MAX_DESCRIPTION_BYTES = 1024

function descriptionError(description: string): string | undefined {
  const bytes = new TextEncoder().encode(description.trim()).length
  if (bytes <= MAX_DESCRIPTION_BYTES) return undefined
  return `${bytes} bytes; the limit is ${MAX_DESCRIPTION_BYTES}`
}

/** Mirrors api/run/v1.MaxRoleSystemPromptBytes. Bytes, not characters. */
const MAX_SYSTEM_PROMPT_BYTES = 32 * 1024

function systemPromptError(prompt: string): string | undefined {
  const bytes = new TextEncoder().encode(prompt).length
  if (bytes <= MAX_SYSTEM_PROMPT_BYTES) return undefined
  return `${bytes} bytes; the limit is ${MAX_SYSTEM_PROMPT_BYTES}`
}

/** Mirrors the patterns on api/run/v1.Resources and ResourceRequests. */
const CPU_QUANTITY = /^([0-9]+(?:\.[0-9]+)?)(m)?$/
const BYTES_QUANTITY = /^([0-9]+(?:\.[0-9]+)?)(Ki|Mi|Gi|Ti|k|M|G|T)?$/
const BYTE_UNITS: Record<string, number> = {
  '': 1, k: 1e3, M: 1e6, G: 1e9, T: 1e12, Ki: 2 ** 10, Mi: 2 ** 20, Gi: 2 ** 30, Ti: 2 ** 40,
}

/** A quantity's value in cores or bytes, or undefined when it does not parse. */
function quantityValue(key: keyof Quantities, value: string): number | undefined {
  const m = (key === 'cpu' ? CPU_QUANTITY : BYTES_QUANTITY).exec(value.trim())
  if (!m) return undefined
  const n = Number(m[1])
  return key === 'cpu' ? (m[2] ? n / 1000 : n) : n * BYTE_UNITS[m[2] ?? '']
}

function limitError(key: keyof Quantities, value: string): string | undefined {
  if (!value.trim() || quantityValue(key, value) !== undefined) return undefined
  return key === 'cpu' ? 'cores, like 2 or 500m' : 'bytes, like 4Gi or 512Mi'
}

/**
 * The controller refuses a request above its limit rather than raising the
 * limit to match, so the form says so before the run is refused.
 */
function requestError(key: keyof Quantities, request: string, limit: string): string | undefined {
  const syntax = limitError(key, request)
  if (syntax || !request.trim()) return syntax
  const r = quantityValue(key, request)
  const l = quantityValue(key, limit)
  if (r !== undefined && l !== undefined && r > l) return `above the limit ${limit.trim()}`
  return undefined
}

const RESOURCE_FIELDS: { key: keyof Quantities; label: string; limit: string; request: string }[] = [
  { key: 'cpu', label: 'CPU', limit: '2', request: '500m' },
  { key: 'memory', label: 'Memory', limit: '4Gi', request: '1Gi' },
  { key: 'ephemeralStorage', label: 'Ephemeral storage', limit: '20Gi', request: '5Gi' },
]

/**
 * Mirrors api/run/v1.AgentEnvName: the names the entrypoint sets itself, which a
 * role may not replace in the agent's environment.
 */
const RESERVED_ENV_PREFIXES = ['ANTHROPIC_', 'CLAUDE_', 'CODEX_', 'OPENAI_', 'OPENCODE_', 'HALIPHRON_', 'GIT_']
const RESERVED_ENV_NAMES = [
  'PATH', 'HOME', 'USER', 'SHELL', 'TMPDIR', 'GH_TOKEN', 'GL_TOKEN', 'GITHUB_TOKEN', 'GITLAB_TOKEN',
  'LD_PRELOAD', 'LD_LIBRARY_PATH', 'NODE_OPTIONS',
]

// A mirror of runv1.OpenCodePlugin, so a package that could not be saved is not
// sent: an npm name with an optional version, or a github: or git+https: package.
const OPENCODE_NPM = /^(@[a-z0-9][a-z0-9._-]*\/)?[a-z0-9][a-z0-9._-]*(@[A-Za-z0-9.^~<>=*+|-]+)?$/
const OPENCODE_GIT = /^(github:|git\+https:\/\/[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]{1,5})?\/)[A-Za-z0-9][A-Za-z0-9._-]*(\/[A-Za-z0-9][A-Za-z0-9._-]*)+(#[A-Za-z0-9][A-Za-z0-9._/-]*)?$/

function openCodePackageError(entry: string): string | undefined {
  if (entry.startsWith('-')) return 'a package cannot start with a dash'
  if (entry.includes('..')) return `${entry} is not a usable package`
  if (OPENCODE_NPM.test(entry) || OPENCODE_GIT.test(entry)) return undefined
  return 'an npm package (name, @scope/name, optionally @version) or github:owner/repo#ref'
}

/** Mirrors api/run/v1.EnvironmentName and MaxEnvironments. */
const ENVIRONMENT_NAME = /^[a-z0-9][a-z0-9._-]{0,62}$/
const MAX_ENVIRONMENTS = 8

function environmentNameError(entry: string): string | undefined {
  if (!ENVIRONMENT_NAME.test(entry)) {
    return "lower-case letters, digits, '.', '_' and '-', starting with a letter or digit"
  }
  return undefined
}

/** Mirrors backend/app.RoleName. */
const ROLE_NAME = /^[a-z0-9]([-a-z0-9_.]*[a-z0-9])?$/

function roleNameError(entry: string): string | undefined {
  if (entry.length > 253 || !ROLE_NAME.test(entry)) {
    return "lower-case letters, digits, '-', '_' and '.', starting and ending with a letter or digit"
  }
  return undefined
}

/** Mirrors api/run/v1.AgentEnvNameFor: reserved in a role that runs antigravity only. */
const ANTIGRAVITY_ENV_PREFIXES = ['GEMINI_', 'AGY_', 'ANTIGRAVITY_']
const ANTIGRAVITY_ENV_NAMES = ['GOOGLE_GEMINI_BASE_URL']

export function agentEnvNameError(name: string, agent = ''): string | undefined {
  const n = name.trim()
  if (!n) return undefined
  if (!/^[A-Za-z_][A-Za-z0-9_]*$/.test(n)) return `${n} is not a variable name`
  const upper = n.toUpperCase()
  const names = agent === 'antigravity' ? [...RESERVED_ENV_NAMES, ...ANTIGRAVITY_ENV_NAMES] : RESERVED_ENV_NAMES
  const prefixes =
    agent === 'antigravity' ? [...RESERVED_ENV_PREFIXES, ...ANTIGRAVITY_ENV_PREFIXES] : RESERVED_ENV_PREFIXES
  if (names.includes(upper) || prefixes.some((p) => upper.startsWith(p))) {
    return `${n} is set by the entrypoint and cannot be replaced`
  }
  return undefined
}

/** Mirrors api/run/v1.ClaudeSettingName: reserved, but passed to claude-code from the container. */
function isClaudeSetting(name: string): boolean {
  const match = /^CLAUDE_CODE_([A-Za-z0-9_]+)$/.exec(name)
  if (!match) return false
  const rest = match[1]
  return !(
    rest === 'DISABLE_NONESSENTIAL_TRAFFIC' ||
    /OAUTH|API_KEY|CREDENTIAL/.test(rest) ||
    /^(USE_|SKIP_)/.test(rest) ||
    /(_URL|_TOKEN|_AUTH)$/.test(rest)
  )
}

/** The names in a role's env that reach the container and not the agent. */
function containerOnlyEnv(env: { name: string }[], agent: string): string[] {
  return env
    .map((row) => row.name.trim())
    .filter((name) => {
      if (!agentEnvNameError(name, agent)) return false
      // A role with no agent may run on claude-code, so it gets no warning.
      return !(isClaudeSetting(name) && (agent === '' || agent === 'claude-code'))
    })
}

export function RoleForm({
  form,
  set,
}: {
  form: RoleFormState
  set: SetRoleForm
}) {
  const updatePlugins = useCallback(
    (fn: (s: PluginsState) => Partial<PluginsState>) => set((f) => fn(f)),
    [set],
  )
  const secrets = useSecrets()
  const modelKeys = useModelCredentials().data
  // Only the keys made for the role's agent can be picked.
  const keyChoices = (modelKeys?.credentials ?? []).filter((c) => c.agents.includes(form.agent as AgentType))
  const agentDefault = form.agent ? modelKeys?.defaults[form.agent as AgentType] : undefined
  const secretEnvErrors = form.secretEnv
    .map((row) => agentEnvNameError(row.name, form.agent))
    .filter((e): e is string => !!e)

  const containerOnly = containerOnlyEnv(form.env, form.agent)

  // What the active clusters can mount now, for suggestions and the warning.
  // Only a hint: a cluster may be offline while the role is edited, so a name
  // nobody reports is allowed, and its runs wait until a cluster does.
  const clusters = useClusters()
  const available = new Set(
    (clusters.data ?? [])
      .filter((c) => c.status === 'Active')
      .flatMap((c) => c.environments ?? []),
  )
  // A name nobody has is allowed, as in the backend: two roles may name each other.
  const roles = useRoles()
  const roleNames = (roles.data ?? []).map((r) => r.name)
  const unknownRoles = roles.data ? (form.canStart ?? []).filter((r) => !roleNames.includes(r)) : []
  const unavailable = clusters.data ? form.environments.filter((e) => !available.has(e)) : []

  return (
    <div className="stack">
      <Field
        label="Description"
        error={descriptionError(form.description)}
        hint="What this role is for. An agent choosing a role for a child run reads this and the name, and nothing else."
      >
        <textarea
          rows={2}
          value={form.description}
          placeholder="Reviews a change and reports problems. Pushes nothing."
          onChange={(e) => set({ description: e.target.value })}
        />
      </Field>

      <div className="grid-3">
        <Field label="Agent" hint="Which CLI runs. A run may override it.">
          <select
            value={form.agent}
            onChange={(e) => {
              const agent = e.target.value
              // A key picked for the old agent may not work with the new one.
              const keep = modelKeys?.credentials.some(
                (c) => c.name === form.modelCredential && c.agents.includes(agent as AgentType),
              )
              set({ agent, ...(keep ? {} : { modelCredential: '' }) })
            }}
          >
            <option value="">Platform default</option>
            {AGENT_TYPES.map((a) => (
              <option key={a} value={a}>{a}</option>
            ))}
          </select>
        </Field>
        <Field label="Model" hint="provider/model, or blank for the default.">
          <input
            value={form.model}
            placeholder="anthropic/claude-opus-5"
            onChange={(e) => set({ model: e.target.value })}
          />
        </Field>
        <Field label="Max turns" hint="Blank for the platform's limit.">
          <input
            value={form.maxTurns}
            inputMode="numeric"
            placeholder="150"
            onChange={(e) => set({ maxTurns: e.target.value.replace(/[^0-9]/g, '') })}
          />
        </Field>
      </div>

      <Field
        label="Model key"
        hint={
          form.agent
            ? 'Which stored key the runs use. Only keys made for this agent are listed.'
            : 'Pick an agent first: each key works with some agents only.'
        }
      >
        <select
          value={form.modelCredential}
          disabled={!form.agent}
          onChange={(e) => set({ modelCredential: e.target.value })}
        >
          <option value="">
            {agentDefault ? `Agent's default (${agentDefault})` : "Agent's default"}
          </option>
          {keyChoices.map((c) => (
            <option key={c.name} value={c.name}>
              {c.name}
              {c.description ? ` — ${c.description}` : ''}
            </option>
          ))}
          {form.modelCredential && !keyChoices.some((c) => c.name === form.modelCredential) && (
            <option value={form.modelCredential}>{form.modelCredential} (not for this agent)</option>
          )}
        </select>
      </Field>

      <Field label="Permission mode" hint="What the agent may do without asking.">
        <select
          value={form.permissionMode}
          onChange={(e) => set({ permissionMode: e.target.value })}
        >
          {PERMISSION_MODES.map((m) => (
            <option key={m.value} value={m.value}>{m.label}</option>
          ))}
        </select>
      </Field>

      <Field
        label="System prompt"
        error={systemPromptError(form.systemPrompt)}
        hint="Added after the agent's built-in system prompt and haliphron's own instructions — it extends them, never replaces them. Blank for none."
      >
        <textarea
          rows={6}
          value={form.systemPrompt}
          placeholder="You are working in someone else's repository…"
          onChange={(e) => set({ systemPrompt: e.target.value })}
        />
      </Field>

      <label className={form.reportProgress ? 'check on' : 'check'}>
        <input
          type="checkbox"
          checked={form.reportProgress}
          onChange={(e) => set({ reportProgress: e.target.checked })}
        />
        Report progress while working
      </label>
      <span className="hint">
        Off unless you turn it on. Gives the agent the <span className="mono">report_progress</span> tool:
        one status line, shown in the chat thread and on the run. Say in the system prompt how often to use it.
      </span>

      <label className={form.delegation ? 'check on' : 'check'}>
        <input
          type="checkbox"
          checked={form.delegation}
          onChange={(e) => set({ delegation: e.target.checked })}
        />
        Tell the agent it can start other agents
      </label>
      <span className="hint">
        Off unless you turn it on. Adds a short text before the system prompt: how to choose a role with{' '}
        <span className="mono">list_roles</span> and start it with <span className="mono">run_agent</span>.
        Say in the system prompt when to do it. Off does not take the tools away; deny{' '}
        <span className="mono">mcp__haliphron__run_agent</span> for that, or limit the roles below.
      </span>

      <label className={form.canStart ? 'check on' : 'check'}>
        <input
          type="checkbox"
          checked={form.canStart !== null}
          onChange={(e) => set({ canStart: e.target.checked ? [] : null })}
        />
        Limit which roles it can start
      </label>
      <span className="hint">
        Turn it on for a role that reads code or text you do not control, so that a prompt injection there cannot
        start a role with more secrets. Off, its runs have the limit of the run that started them, or none.
      </span>
      {form.canStart && (
        <Field
          label="Roles it can start"
          error={
            form.canStart.length === 0 && form.delegation
              ? 'the agent is told it can start other agents, and may start none; add a role or turn one of them off'
              : undefined
          }
          hint="Empty means none. Its own role has to be named too. A role started here that has no list of its own gets this one; a role with a list uses its own."
        >
          <StringList
            value={form.canStart}
            onChange={(canStart) => set({ canStart })}
            placeholder="reviewer…"
            validate={roleNameError}
            suggestions={{ id: 'role-can-start', values: roleNames }}
          />
        </Field>
      )}
      {unknownRoles.length > 0 && (
        <span className="hint">
          No role has the name {unknownRoles.join(', ')} yet; it cannot be started until one does.
        </span>
      )}

      <Section title="Plugins" hint="marketplaces to fetch, and what to install from them" open>
        <PluginsEditor
          state={{ marketplaces: form.marketplaces, plugins: form.plugins }}
          update={updatePlugins}
        />

        <Field
          label="OpenCode packages"
          hint="opencode runs only. Its own plugins, installed with opencode plugin add; the marketplace plugins above reach opencode too, as skills, agents, commands and MCP servers."
        >
          <StringList
            value={form.openCodePlugins}
            onChange={(openCodePlugins) => set({ openCodePlugins })}
            placeholder="opencode-wakatime@1.2.0, github:owner/repo#v1…"
            validate={openCodePackageError}
          />
        </Field>

        <label className={form.trustRepositorySources ? 'check on' : 'check'}>
          <input
            type="checkbox"
            checked={form.trustRepositorySources}
            onChange={(e) => set({ trustRepositorySources: e.target.checked })}
          />
          Let a repository choose its own plugins
        </label>
        <span className="hint">
          Off unless you turn it on. When on, a repository's own <span className="mono">.claude/settings.&lt;role&gt;.json</span>{' '}
          overrides the list above, and an opencode run loads the repository's{' '}
          <span className="mono">opencode.json</span> and <span className="mono">.opencode/</span>{' '}
          (off, it also skips the repository's <span className="mono">AGENTS.md</span>), and an
          antigravity run loads its <span className="mono">.agents/</span>. Whoever starts
          a run names the repository, so this lets them decide which code runs beside the agent, with
          the role's secrets.
        </span>
      </Section>

      <Section title="Environments" hint="prepared toolchains, mounted read-only" open>
        <Field
          label="Environments"
          error={
            form.environments.length > MAX_ENVIRONMENTS
              ? `${form.environments.length} environments; the limit is ${MAX_ENVIRONMENTS}`
              : undefined
          }
          hint="Each is mounted read-only at /opt/env/<name>, and its bin directory is added to the end of the agent's PATH — the image's own tools come first. What a name is on each cluster is that cluster's configuration; runs go only to a cluster that has every one."
        >
          <StringList
            value={form.environments}
            onChange={(environments) => set({ environments })}
            placeholder="go-1.24, terraform-1.9…"
            validate={environmentNameError}
            suggestions={{ id: 'role-environments', values: [...available].sort() }}
          />
        </Field>
        {unavailable.length > 0 && (
          <span className="err">
            No active cluster reports {unavailable.join(', ')}. Runs under this role will wait in Queued until
            one does.
          </span>
        )}
      </Section>

      <Section title="Tools" hint="empty means everything the platform allows" open>
        <Field label="Allow" hint="Empty = no narrowing by this role.">
          <StringList
            value={form.allow}
            onChange={(allow) => set({ allow })}
            placeholder="Read, Edit, Bash(git:*)…"
          />
        </Field>
        <Field label="Deny" hint="Applied on top of the platform's own deny list.">
          <StringList
            value={form.deny}
            onChange={(deny) => set({ deny })}
            placeholder="WebFetch, Bash(curl:*)…"
          />
        </Field>
      </Section>

      <Section title="Resources" hint="the agent container's limits and requests">
        <div className="grid-3">
          {RESOURCE_FIELDS.map(({ key, label, limit }) => (
            <Field
              key={key}
              label={`${label} limit`}
              error={limitError(key, form.limits[key])}
              hint="Blank for the namespace default."
            >
              <input
                value={form.limits[key]}
                placeholder={limit}
                onChange={(e) => set((f) => ({ limits: { ...f.limits, [key]: e.target.value } }))}
              />
            </Field>
          ))}
        </div>
        <div className="grid-3">
          {RESOURCE_FIELDS.map(({ key, label, request }) => (
            <Field
              key={key}
              label={`${label} request`}
              error={requestError(key, form.requests[key], form.limits[key])}
              hint="Blank requests the limit."
            >
              <input
                value={form.requests[key]}
                placeholder={request}
                onChange={(e) => set((f) => ({ requests: { ...f.requests, [key]: e.target.value } }))}
              />
            </Field>
          ))}
        </div>
        <span className="hint">
          With every request blank the pod is Guaranteed: Kubernetes reserves the full limit, and the run
          is the last candidate for eviction under node pressure. A lower request packs more runs on a node, and the kubelet may
          evict a run that uses more memory than it requested when the node runs short — which costs the
          work done so far and a second bill for the model. A Docker host enforces and counts the limits
          only.
        </span>
      </Section>

      <Section title="Advanced" hint="MCP servers, variables, images and files">
        <Field label="Image" hint="Blank for the platform's agent image.">
          <input
            value={form.image}
            placeholder="registry.example.com/agent:1.2.3"
            onChange={(e) => set({ image: e.target.value })}
          />
        </Field>

        <Field
          label="MCP servers"
          hint="Extra servers. The haliphron server is always present — it is how an agent starts child runs."
        >
          <Rows
            value={form.mcpServers}
            onChange={(mcpServers) => set({ mcpServers })}
            empty={(): McpServer => ({ name: '', transport: 'http' })}
            addLabel="Add a server"
          >
            {(row, setRow) => (
              <>
                <input
                  value={row.name}
                  placeholder="name"
                  aria-label="Server name"
                  onChange={(e) => setRow({ ...row, name: e.target.value })}
                />
                <select
                  value={row.transport}
                  aria-label="Transport"
                  onChange={(e) => setRow({ ...row, transport: e.target.value as McpTransport })}
                >
                  <option value="http">http</option>
                  <option value="sse">sse</option>
                  <option value="stdio">stdio</option>
                </select>
                {row.transport === 'stdio' ? (
                  <input
                    value={row.command ?? ''}
                    placeholder="command"
                    aria-label="Command"
                    onChange={(e) => setRow({ ...row, command: e.target.value })}
                  />
                ) : (
                  <input
                    value={row.url ?? ''}
                    placeholder="https://…"
                    aria-label="URL"
                    onChange={(e) => setRow({ ...row, url: e.target.value })}
                  />
                )}
              </>
            )}
          </Rows>
        </Field>

        <Field
          label="Environment"
          hint="Passed to the agent. Non-secret variables only; secrets arrive from the per-run Secret."
          error={
            containerOnly.length > 0
              ? `The agent will not see ${containerOnly.join(', ')}: a role cannot set this name for the agent, so it reaches the container only.`
              : undefined
          }
        >
          <Rows
            value={form.env}
            onChange={(env) => set({ env })}
            empty={() => ({ name: '', value: '' })}
            addLabel="Add a variable"
          >
            {(row, setRow) => (
              <>
                <input
                  value={row.name}
                  placeholder="NAME"
                  aria-label="Variable name"
                  onChange={(e) => setRow({ ...row, name: e.target.value })}
                />
                <input
                  value={row.value}
                  placeholder="value"
                  aria-label="Variable value"
                  onChange={(e) => setRow({ ...row, value: e.target.value })}
                />
              </>
            )}
          </Rows>
        </Field>

        <Field
          label="Secret variables"
          error={secretEnvErrors[0]}
          hint="Added to the agent's own environment from a stored secret — the credential a plugin's MCP server reads as ${NAME}. The agent can read these: give it a narrow credential, never an admin one."
        >
          <Rows
            value={form.secretEnv}
            onChange={(secretEnv) => set({ secretEnv })}
            empty={() => ({ name: '', secret: '' })}
            addLabel="Add a secret variable"
          >
            {(row, setRow) => (
              <>
                <input
                  value={row.name}
                  placeholder="MATTERMOST_TOKEN"
                  aria-label="Variable name"
                  onChange={(e) => setRow({ ...row, name: e.target.value })}
                />
                <input
                  value={row.secret}
                  list="role-secret-names"
                  placeholder="secret name"
                  aria-label="Secret"
                  onChange={(e) => setRow({ ...row, secret: e.target.value })}
                />
              </>
            )}
          </Rows>
          <datalist id="role-secret-names">
            {(secrets.data ?? []).map((s) => (
              <option key={s.name} value={s.name} />
            ))}
          </datalist>
        </Field>

        <Field
          label="Config files"
          hint="Mounted flat into /haliphron/role. A flat file name — settings.coder.json — not a path. A settings.json here declares the role's plugins (enabledPlugins, extraKnownMarketplaces) when the Plugins section above is empty."
        >
          <Rows
            value={form.configFiles}
            onChange={(configFiles) => set({ configFiles })}
            empty={() => ({ name: '', body: '' })}
            addLabel="Add a file"
          >
            {(row, setRow) => (
              <>
                <input
                  value={row.name}
                  placeholder="settings.coder.json"
                  aria-label="File name"
                  onChange={(e) => setRow({ ...row, name: e.target.value })}
                />
                <textarea
                  rows={3}
                  value={row.body}
                  spellCheck={false}
                  aria-label="File contents"
                  onChange={(e) => setRow({ ...row, body: e.target.value })}
                />
              </>
            )}
          </Rows>
        </Field>
      </Section>
    </div>
  )
}

/** The raw editor, kept for whatever the form does not render. */
export function RawSpecEditor({
  text,
  onChange,
  error,
}: {
  text: string
  onChange: (next: string) => void
  error?: string
}) {
  return (
    <Field label="Spec" error={error} hint="Replaced whole on save.">
      <textarea rows={18} value={text} spellCheck={false} onChange={(e) => onChange(e.target.value)} />
    </Field>
  )
}

/**
 * Sets some fields. A function is applied to the state as it is when the update
 * lands, which is what two marketplace rows filling themselves in during the
 * same render need: each from a snapshot, the second would undo the first.
 */
export type SetRoleForm = (
  next: Partial<RoleFormState> | ((f: RoleFormState) => Partial<RoleFormState>),
) => void

export function useRoleForm(spec: RoleSpec | undefined) {
  const [form, setForm] = useState<RoleFormState>(() => split(spec))
  const set: SetRoleForm = useCallback(
    (next) => setForm((f) => ({ ...f, ...(typeof next === 'function' ? next(f) : next) })),
    [],
  )
  const replace = useCallback((next: RoleFormState) => setForm(next), [])
  return { form, set, replace }
}
