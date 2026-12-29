import { Fragment, useState } from 'react'
import {
  useDeleteGitHubApp,
  useDeleteModelCredential,
  useGitCredential,
  useGitHubApp,
  useModelCredentials,
  usePutGitCredential,
  usePutGitHubApp,
  usePutNamedModelCredential,
  usePutSecret,
  useSecrets,
  useSetModelCredentialDefault,
} from '../api/hooks'
import { Card, Dialog, Empty, ErrorBanner, Field, Spinner, Time } from '../components/ui'
import { AGENT_TYPES } from '../api/types'
import type {
  AgentType,
  GitCredential,
  GitHubApp,
  GitToken,
  GitTokenProvider,
  ModelCredentials,
  ModelCredentialType,
  NamedModelCredential,
  Secret,
} from '../api/types'
import { FORGE_LABEL, forgeOf } from '../api/gitToken'
import { ApiError } from '../api/client'

type Kind = 'managed' | 'referenced'

/** The prefix of a Claude subscription token; the backend and the pod test the same one. */
const OAUTH_PREFIX = 'sk-ant-oat'
/** The same for a Codex access token, which may also be a JWT with this issuer. */
const CODEX_PREFIX = 'at-'
const CODEX_ISSUER = 'https://chatgpt.com/codex-backend/agent-identity'

const TYPE_LABEL: Record<ModelCredentialType, string> = {
  api_key: 'API key',
  oauth_token: 'Claude subscription (OAuth)',
  codex_access_token: 'Codex access token',
}

/** The one agent a type of token works with. An API key is not tied to one. */
const TOKEN_AGENT: Partial<Record<ModelCredentialType, AgentType>> = {
  oauth_token: 'claude-code',
  codex_access_token: 'codex',
}

const VALUE_FIELD: Record<ModelCredentialType, { label: string; placeholder: string }> = {
  api_key: { label: 'API key', placeholder: 'sk-ant-api03-…' },
  oauth_token: { label: 'OAuth token', placeholder: 'sk-ant-oat01-…' },
  codex_access_token: { label: 'Access token', placeholder: 'at-…' },
}

/** The type of a pasted value, as the backend and the pod tell it. */
function typeOf(value: string): ModelCredentialType {
  if (value.startsWith(OAUTH_PREFIX)) return 'oauth_token'
  if (value.startsWith(CODEX_PREFIX)) return 'codex_access_token'
  const parts = value.split('.')
  if (parts.length === 3) {
    try {
      const claims = JSON.parse(atob(parts[1].replace(/-/g, '+').replace(/_/g, '/')))
      if (claims?.iss === CODEX_ISSUER) return 'codex_access_token'
    } catch {
      // Not a JWT.
    }
  }
  return 'api_key'
}

/** What is wrong with a pasted value for the chosen type, before the backend says the same. */
function mismatch(type: ModelCredentialType, value: string): string | undefined {
  const v = value.trim()
  if (!v) return undefined
  const got = typeOf(v)
  if (got === type) return undefined
  if (got !== 'api_key') return `This is another kind of key. Choose “${TYPE_LABEL[got]}”.`
  return type === 'oauth_token'
    ? `Not an OAuth token: those start with ${OAUTH_PREFIX}… and come from \`claude setup-token\`.`
    : `Not a Codex access token: those start with ${CODEX_PREFIX}… and come from the ChatGPT workspace.`
}

/** What is wrong with a gateway endpoint, before the backend says the same. Empty is no gateway. */
function endpointProblem(raw: string): string | undefined {
  const v = raw.trim()
  if (!v) return undefined
  let u: URL
  try {
    u = new URL(v)
  } catch {
    return 'Not a URL. Start it with https://, for example https://openrouter.ai/api.'
  }
  if (u.protocol !== 'https:' && u.protocol !== 'http:') return 'Use an http or https URL.'
  if (u.username || u.password) return 'No credentials in the URL; the key goes in the field above.'
  if (u.search || u.hash) return 'No query or fragment.'
  if (/\/v1\/?$/.test(u.pathname)) return 'The gateway’s root, without /v1 — the CLIs add it themselves.'
  return undefined
}

const AGENT_LABEL: Record<AgentType, string> = {
  'claude-code': 'claude-code',
  codex: 'codex',
  opencode: 'opencode',
  antigravity: 'antigravity',
}

/** What the backend accepts as a key's name. */
const NAME_PATTERN = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/

function ModelKeyDialog({ existing, onClose }: { existing?: NamedModelCredential; onClose: () => void }) {
  const put = usePutNamedModelCredential()
  const [name, setName] = useState(existing?.name ?? '')
  const [description, setDescription] = useState(existing?.description ?? '')
  const [agents, setAgents] = useState<AgentType[]>(existing?.agents ?? ['claude-code'])
  // Editing an existing key may leave the key itself alone and change only
  // which agents it is for.
  const [replaceKey, setReplaceKey] = useState(!existing)
  const [type, setType] = useState<ModelCredentialType>(existing?.type ?? 'api_key')
  const [kind, setKind] = useState<Kind>(existing?.kind === 'referenced' ? 'referenced' : 'managed')
  const [value, setValue] = useState('')
  const [ref, setRef] = useState(existing?.ref ?? '')
  const [baseURL, setBaseURL] = useState(existing?.base_url ?? '')

  const tokenType = replaceKey ? type : existing?.type
  const onlyAgent = tokenType && TOKEN_AGENT[tokenType]
  const badName = name && !NAME_PATTERN.test(name) ? 'Lowercase letters, digits and dashes; up to 63.' : undefined
  const badAgents =
    agents.length === 0
      ? 'Pick at least one agent.'
      : onlyAgent && agents.some((a) => a !== onlyAgent)
        ? `This type of key works with ${onlyAgent} only.`
        : undefined
  const wrong = replaceKey && kind === 'managed' ? mismatch(type, value) : undefined
  // A subscription token is good at its own provider only, so it never has a gateway.
  const endpoint = replaceKey && type === 'api_key' ? baseURL.trim() : ''
  const badEndpoint = endpointProblem(endpoint)
  const keyReady = !replaceKey || (kind === 'managed' ? value.trim().length > 0 && !wrong : ref.trim().length > 0)
  const ready = name.trim() && !badName && !badAgents && keyReady && !badEndpoint

  const toggleAgent = (a: AgentType) =>
    setAgents((cur) => (cur.includes(a) ? cur.filter((x) => x !== a) : AGENT_TYPES.filter((x) => x === a || cur.includes(x))))

  const save = () =>
    put.mutate(
      {
        name: name.trim(),
        agents,
        description: description.trim(),
        ...(replaceKey
          ? {
              type,
              ...(kind === 'managed' ? { value: value.trim() } : { ref: ref.trim() }),
              ...(endpoint ? { base_url: endpoint } : {}),
            }
          : {}),
      },
      { onSuccess: onClose },
    )

  return (
    <Dialog
      title={existing ? `Edit key ${existing.name}` : 'Add a model key'}
      onClose={onClose}
      footer={
        <>
          <button className="ghost" onClick={onClose}>
            Cancel
          </button>
          <button className="primary" onClick={save} disabled={!ready || put.isPending}>
            {put.isPending ? 'Saving…' : 'Save key'}
          </button>
        </>
      }
    >
      <ErrorBanner error={put.error} what="save the model key" />

      <Field label="Name" error={badName} hint="Roles pick a key by this name. It cannot be changed later.">
        <input value={name} disabled={!!existing} placeholder="team-a" onChange={(e) => setName(e.target.value)} />
      </Field>

      <Field label="Description (optional)">
        <input value={description} placeholder="Team A's Anthropic account" onChange={(e) => setDescription(e.target.value)} />
      </Field>

      <Field label="Agents this key works with" error={badAgents}>
        <div className="checks">
          {AGENT_TYPES.map((a) => (
            <label key={a} className={agents.includes(a) ? 'check on' : 'check'}>
              <input type="checkbox" checked={agents.includes(a)} onChange={() => toggleAgent(a)} />
              {AGENT_LABEL[a]}
            </label>
          ))}
        </div>
      </Field>
      <div className="hint">
        An Anthropic key works with claude-code, an OpenAI key with codex. A gateway key such as OpenRouter’s
        works with all three.
      </div>

      {existing && (
        <label className={replaceKey ? 'check on' : 'check'}>
          <input type="checkbox" checked={replaceKey} onChange={() => setReplaceKey(!replaceKey)} />
          Replace the key itself
        </label>
      )}

      {replaceKey && (
        <>
          <Field label="Key type">
            <div className="checks">
              {(Object.keys(TYPE_LABEL) as ModelCredentialType[]).map((t) => (
                <label key={t} className={type === t ? 'check on' : 'check'}>
                  <input type="radio" checked={type === t} onChange={() => setType(t)} />
                  {TYPE_LABEL[t]}
                </label>
              ))}
            </div>
          </Field>
          <div className="hint">
            {type === 'api_key' ? (
              <>
                A provider key (<span className="mono">sk-ant-api…</span>, <span className="mono">sk-proj-…</span>) or
                a gateway’s token. Billed per token by the provider.
              </>
            ) : type === 'codex_access_token' ? (
              <>
                An access token created in a ChatGPT Business or Enterprise workspace. Works for codex only, and runs
                act as the member who created it. The agent can read the token: give it a short expiry, and prefer a
                member with no connectors or plugins of their own.
              </>
            ) : (
              <>
                Run <span className="mono">claude setup-token</span> on a machine signed in to a Pro or Max plan and
                paste the <span className="mono">sk-ant-oat…</span> token it prints. Works for claude-code only, and
                runs count against the plan’s usage limits.
              </>
            )}
          </div>

          <div className="checks">
            <label className={kind === 'managed' ? 'check on' : 'check'}>
              <input type="radio" checked={kind === 'managed'} onChange={() => setKind('managed')} />
              Managed here
            </label>
            <label className={kind === 'referenced' ? 'check on' : 'check'}>
              <input type="radio" checked={kind === 'referenced'} onChange={() => setKind('referenced')} />
              Referenced
            </label>
          </div>

          {kind === 'managed' ? (
            <Field
              label={VALUE_FIELD[type].label}
              error={wrong}
              hint="Encrypted under a key of its own. No endpoint can read it back."
            >
              <input
                type="password"
                value={value}
                autoComplete="off"
                placeholder={VALUE_FIELD[type].placeholder}
                onChange={(e) => setValue(e.target.value)}
              />
            </Field>
          ) : (
            <Field
              label="Reference"
              hint="The backend does not resolve references, so leases cannot carry one yet. Prefer a managed value."
            >
              <input value={ref} onChange={(e) => setRef(e.target.value)} placeholder="vault://kv/data/agents#llm" />
            </Field>
          )}

          {type === 'api_key' && (
            <Field
              label="Gateway endpoint (optional)"
              error={badEndpoint}
              hint="Empty for Anthropic or OpenAI directly. For OpenRouter: https://openrouter.ai/api. Saved with the key; replacing the key without it clears it."
            >
              <input
                value={baseURL}
                autoComplete="off"
                placeholder="https://openrouter.ai/api"
                onChange={(e) => setBaseURL(e.target.value)}
              />
            </Field>
          )}
        </>
      )}
    </Dialog>
  )
}

function DeleteModelKeyDialog({ cred, onClose }: { cred: NamedModelCredential; onClose: () => void }) {
  const del = useDeleteModelCredential()
  return (
    <Dialog
      title={`Delete key ${cred.name}`}
      onClose={onClose}
      footer={
        <>
          <button className="ghost" onClick={onClose}>
            Cancel
          </button>
          <button className="danger" onClick={() => del.mutate(cred.name, { onSuccess: onClose })} disabled={del.isPending}>
            {del.isPending ? 'Deleting…' : 'Delete key'}
          </button>
        </>
      }
    >
      <ErrorBanner error={del.error} what="delete the key" />
      <p className="small">
        The key and its stored value are removed. This cannot be undone. A key that is an agent’s default, that a
        role uses, or that an unfinished run uses cannot be deleted.
      </p>
    </Dialog>
  )
}

/** For each agent, the key its runs get when their role picks none. */
function DefaultKeys({ data }: { data: ModelCredentials }) {
  const set = useSetModelCredentialDefault()
  return (
    <div className="stack">
      <ErrorBanner error={set.error} what="change the default key" />
      <dl className="kv">
        {AGENT_TYPES.map((agent) => {
          const options = data.credentials.filter((c) => c.agents.includes(agent))
          const current = data.defaults[agent] ?? ''
          return (
            <Fragment key={agent}>
              <dt>Default for {AGENT_LABEL[agent]}</dt>
              <dd>
                <select
                  value={current}
                  disabled={set.isPending}
                  onChange={(e) => set.mutate({ agent, credential: e.target.value || null })}
                >
                  <option value="">— no default —</option>
                  {options.map((c) => (
                    <option key={c.name} value={c.name}>
                      {c.name}
                    </option>
                  ))}
                </select>
                {!current && (
                  <span className="small muted"> runs of this agent fail unless their role picks a key</span>
                )}
              </dd>
            </Fragment>
          )
        })}
      </dl>
    </div>
  )
}

/** Every model key, and which one each agent uses by default. */
function ModelKeysCard({
  editing,
  setEditing,
}: {
  editing: NamedModelCredential | 'new' | null
  setEditing: (v: NamedModelCredential | 'new' | null) => void
}) {
  const creds = useModelCredentials()
  const [deleting, setDeleting] = useState<NamedModelCredential | null>(null)
  const data = creds.data

  return (
    <Card
      title="Model keys"
      actions={
        <button className={data?.credentials.length ? 'sm ghost' : 'sm primary'} onClick={() => setEditing('new')}>
          Add key
        </button>
      }
    >
      <ErrorBanner error={creds.error} what="read the model keys" />
      {data && data.credentials.length === 0 && (
        <div className="banner" role="alert">
          <div>
            <div className="banner-title">No model key — every run will fail</div>
            <div className="small muted">
              Runs are leased without a model key and the agent pod stops in its validate phase with{' '}
              <span className="mono">MissingSecret</span>.
            </div>
          </div>
        </div>
      )}
      {data && data.credentials.length > 0 && (
        <div className="stack">
          <div className="small muted">Each agent uses its default key. A role can pick another key for its agent.</div>
          <DefaultKeys data={data} />
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>Name</th>
                  <th>Agents</th>
                  <th>Default for</th>
                  <th>Roles</th>
                  <th>Type</th>
                  <th>Endpoint</th>
                  <th>Status</th>
                  <th>Updated</th>
                  <th />
                </tr>
              </thead>
              <tbody>
                {data.credentials.map((c) => (
                  <tr key={c.name}>
                    <td className="small">
                      <span className="mono">{c.name}</span>
                      {c.description && <div className="small muted">{c.description}</div>}
                    </td>
                    <td className="small">{c.agents.join(', ')}</td>
                    <td className="small">{c.default_for.length ? c.default_for.join(', ') : '—'}</td>
                    <td className="small">{c.roles.length ? c.roles.join(', ') : '—'}</td>
                    <td className="small">{c.type ? TYPE_LABEL[c.type] : '—'}</td>
                    <td className="small">
                      {c.base_url ? <span className="mono">{c.base_url}</span> : <span className="muted">provider’s own</span>}
                    </td>
                    <td>
                      <span className={c.problem ? 'badge bad' : 'badge ok'} title={c.problem}>
                        {c.problem ? 'unusable' : 'ready'}
                      </span>
                    </td>
                    <td className="small muted">
                      <Time at={c.updated_at} />
                    </td>
                    <td className="nowrap">
                      <button className="sm ghost" onClick={() => setEditing(c)}>
                        Edit
                      </button>{' '}
                      <button className="sm ghost" onClick={() => setDeleting(c)}>
                        Delete
                      </button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
          {data.credentials
            .filter((c) => c.problem)
            .map((c) => (
              <div className="banner" role="alert" key={c.name}>
                <div>
                  <div className="banner-title">Key {c.name} is stored, but runs will not receive it</div>
                  <div className="small muted">{c.problem}</div>
                </div>
              </div>
            ))}
        </div>
      )}
      {editing && <ModelKeyDialog existing={editing === 'new' ? undefined : editing} onClose={() => setEditing(null)} />}
      {deleting && <DeleteModelKeyDialog cred={deleting} onClose={() => setDeleting(null)} />}
    </Card>
  )
}

function GitTokenDialog({
  initial,
  cred,
  onClose,
}: {
  initial?: GitTokenProvider
  cred: GitCredential
  onClose: () => void
}) {
  const put = usePutGitCredential()
  const [provider, setProvider] = useState<GitTokenProvider | undefined>(initial)
  const [value, setValue] = useState('')

  const target = cred.tokens.find((t) => t.provider === provider)
  const v = value.trim()
  const forge = forgeOf(v)
  const wrong = /\s/.test(v)
    ? 'Paste the token alone — a token has no whitespace in it.'
    : provider && forge && forge !== provider
      ? `This looks like a ${FORGE_LABEL[forge]} token, not a ${FORGE_LABEL[provider]} one.`
      : undefined
  const ready = v.length > 0 && !wrong

  const save = () => put.mutate({ provider, value: v }, { onSuccess: onClose })

  return (
    <Dialog
      title={target?.configured ? `Replace ${target.secret_name}` : 'Set a git token'}
      onClose={onClose}
      footer={
        <>
          <button className="ghost" onClick={onClose}>
            Cancel
          </button>
          <button className="primary" onClick={save} disabled={!ready || put.isPending}>
            {put.isPending ? 'Saving…' : 'Save token'}
          </button>
        </>
      }
    >
      <ErrorBanner error={put.error} what="save the git token" />

      <Field label="Used for">
        <div className="checks">
          {cred.tokens.map((t) => (
            <label key={t.secret_name} className={provider === t.provider ? 'check on' : 'check'}>
              <input type="radio" checked={provider === t.provider} onChange={() => setProvider(t.provider)} />
              {t.provider ? `${FORGE_LABEL[t.provider]} only` : 'Every forge'}
            </label>
          ))}
        </div>
      </Field>
      <div className="hint">
        {provider === 'gitlab' ? (
          <>
            A project or group access token (<span className="mono">glpat-…</span>) with{' '}
            <span className="mono">write_repository</span>, and <span className="mono">api</span> if agents open merge
            requests.
          </>
        ) : provider === 'github' ? (
          <>
            A fine-grained personal access token (<span className="mono">github_pat_…</span>) limited to the
            repositories runs touch, with Contents and Pull requests set to read and write.
          </>
        ) : (
          <>
            Used for every repository whose forge has no token of its own. Give it the least access the agents need on
            the repositories runs touch.
          </>
        )}
      </div>

      <Field
        label="Token"
        error={wrong}
        hint="Encrypted under a key of its own and handed to a pod for one run. No endpoint can read it back."
      >
        <input
          type="password"
          value={value}
          autoComplete="off"
          placeholder={provider === 'gitlab' ? 'glpat-…' : 'github_pat_…'}
          onChange={(e) => setValue(e.target.value)}
        />
      </Field>
      <div className="banner warn" role="status">
        <div className="small">
          The agent gets this token: it runs git, <span className="mono">gh</span> and{' '}
          <span className="mono">glab</span> with it to push and open pull requests, and it can read it. A
          prompt-injected agent could leak it. Store the narrowest, shortest-lived token that does the job, and use a
          GitHub App for GitHub, which gives each run its own token that expires within the hour.
        </div>
      </div>
    </Dialog>
  )
}

function gitTokenStatus(token: GitToken, fallback?: GitToken): { label: string; className: string } {
  if (token.configured) return token.problem ? { label: 'unusable', className: 'badge bad' } : { label: 'ready', className: 'badge ok' }
  if (token.provider && fallback?.configured) return { label: 'uses fallback', className: 'badge idle' }
  return { label: 'missing', className: token.provider ? 'badge idle' : 'badge warn' }
}

/**
 * The secret most runs need and nothing asks for: its absence is allowed at
 * admission and found at clone, or by the agent at push. Shown on its own so it is set before
 * the first run rather than after the first failure.
 */
function GitCredentialCard() {
  const cred = useGitCredential()
  const app = useGitHubApp().data
  const [editing, setEditing] = useState<{ provider?: GitTokenProvider } | null>(null)
  const c = cred.data
  const fallback = c?.tokens.find((t) => !t.provider)

  return (
    <Card
      title="Git token"
      actions={
        c?.secret_name ? (
          <button className={c.configured ? 'sm ghost' : 'sm primary'} onClick={() => setEditing({})}>
            {c.configured ? 'Add or replace' : 'Set token'}
          </button>
        ) : undefined
      }
    >
      <ErrorBanner error={cred.error} what="read the git token" />
      {c && (
        <div className="stack">
          {c.problem && (
            <div className="banner" role="alert">
              <div>
                <div className="banner-title">Runs will not receive a git token</div>
                <div className="small muted">{c.problem}</div>
              </div>
            </div>
          )}
          {!c.configured && c.secret_name && app?.configured && (
            <div className="banner info" role="status">
              <div>
                <div className="banner-title">No stored token — runs on {app.host || 'github.com'} use the GitHub App</div>
                <div className="small muted">
                  A repository on any other host has no token: a private one fails at <span className="mono">clone</span>{' '}
                  with exit code 20, and the agent cannot push to it.
                </div>
              </div>
            </div>
          )}
          {!c.configured && c.secret_name && !app?.configured && (
            <div className="banner warn" role="alert">
              <div>
                <div className="banner-title">Not set — most runs with a repository will fail</div>
                <div className="small muted">
                  A private repository fails at <span className="mono">clone</span> with exit code 20, and the agent
                  cannot push or open a pull request. Only runs that read a public repository work without one.
                </div>
              </div>
            </div>
          )}
          {c.tokens.map(
            (t) =>
              t.problem && (
                <div key={t.secret_name} className="banner" role="alert">
                  <div>
                    <div className="banner-title">
                      {t.secret_name} is stored, but runs{t.provider ? ` on ${FORGE_LABEL[t.provider]}` : ''} will not
                      receive it
                    </div>
                    <div className="small muted">{t.problem}</div>
                  </div>
                </div>
              ),
          )}
          {c.tokens.length > 0 && (
            <div className="table-wrap">
              <table>
                <thead>
                  <tr>
                    <th>Used for</th>
                    <th>Stored as</th>
                    <th>Status</th>
                    <th>Updated</th>
                    <th />
                  </tr>
                </thead>
                <tbody>
                  {c.tokens.map((t) => {
                    const status = gitTokenStatus(t, fallback)
                    return (
                      <tr key={t.secret_name}>
                        <td className="small">{t.provider ? FORGE_LABEL[t.provider] : 'Every forge (fallback)'}</td>
                        <td className="small">
                          <span className="mono">{t.secret_name}</span>
                          {t.kind && <span className="muted"> · {t.kind}</span>}
                        </td>
                        <td>
                          <span className={status.className}>{status.label}</span>
                        </td>
                        <td className="small muted">
                          <Time at={t.updated_at} />
                        </td>
                        <td className="nowrap">
                          <button className="sm ghost" onClick={() => setEditing({ provider: t.provider })}>
                            {t.configured ? 'Replace' : 'Set'}
                          </button>
                        </td>
                      </tr>
                    )
                  })}
                </tbody>
              </table>
            </div>
          )}
        </div>
      )}
      {editing && c && <GitTokenDialog initial={editing.provider} cred={c} onClose={() => setEditing(null)} />}
    </Card>
  )
}

/** The PEM armour GitHub's .pem files carry; the backend parses the rest. */
const PEM_MARK = 'PRIVATE KEY'

/** The fields the backend names in a 422, shown under their input rather than in the banner. */
const GITHUB_APP_FIELDS = ['app_id', 'private_key', 'host']

function GitHubAppDialog({ existing, onClose }: { existing?: GitHubApp; onClose: () => void }) {
  const put = usePutGitHubApp()
  const [appID, setAppID] = useState(existing?.app_id ?? '')
  // The key is held here and only here: it is never read back, and the
  // mutation that carries it is dropped with this dialog.
  const [privateKey, setPrivateKey] = useState('')
  const [host, setHost] = useState(existing?.host && existing.host !== 'github.com' ? existing.host : '')
  const [allowWorkflows, setAllowWorkflows] = useState(existing?.allow_workflows ?? false)

  // A stored App whose row could not be read has no app_id; its key is not worth keeping either.
  const keepsKey = !!existing?.configured && !!existing.app_id
  const key = privateKey.trim()
  const badKey = key && !key.includes(PEM_MARK) ? 'Paste the whole .pem file, from -----BEGIN … PRIVATE KEY----- to its END line.' : undefined
  const badHost = /[/\s]/.test(host.trim()) ? 'The host name alone, without https:// or a path.' : undefined
  const ready = appID.trim() && (keepsKey || key) && !badKey && !badHost

  const error = put.error
  const fieldError = (field: string) => (error instanceof ApiError && error.field === field ? error.message : undefined)
  const unplaced = error instanceof ApiError && error.field && GITHUB_APP_FIELDS.includes(error.field) ? null : error

  const save = () =>
    put.mutate(
      {
        app_id: appID.trim(),
        ...(key ? { private_key: key } : {}),
        ...(host.trim() ? { host: host.trim() } : {}),
        allow_workflows: allowWorkflows,
      },
      {
        onSuccess: () => {
          setPrivateKey('')
          onClose()
        },
      },
    )

  return (
    <Dialog
      title={existing?.configured ? 'Edit the GitHub App' : 'Configure a GitHub App'}
      onClose={onClose}
      footer={
        <>
          <button className="ghost" onClick={onClose}>
            Cancel
          </button>
          <button className="primary" onClick={save} disabled={!ready || put.isPending}>
            {put.isPending ? 'Checking with GitHub…' : 'Save App'}
          </button>
        </>
      }
    >
      <ErrorBanner error={unplaced} what="save the GitHub App" />

      <Field
        label="App ID"
        error={fieldError('app_id')}
        hint="From the App’s settings page on GitHub: its App ID, or its client ID."
      >
        <input value={appID} autoComplete="off" placeholder="123456" onChange={(e) => setAppID(e.target.value)} />
      </Field>

      <Field
        label={keepsKey ? 'Private key (leave empty to keep the current one)' : 'Private key'}
        error={fieldError('private_key') ?? badKey}
        hint={
          keepsKey
            ? 'Leave it empty to keep the stored key. A new one replaces it. Encrypted under a key of its own; no endpoint can read it back.'
            : 'The .pem file GitHub generated for the App, pasted whole. Encrypted under a key of its own; no endpoint can read it back.'
        }
      >
        <textarea
          rows={6}
          value={privateKey}
          spellCheck={false}
          autoComplete="off"
          placeholder={'-----BEGIN RSA PRIVATE KEY-----\n…\n-----END RSA PRIVATE KEY-----'}
          onChange={(e) => setPrivateKey(e.target.value)}
        />
      </Field>

      <Field label="Host (optional)" error={fieldError('host') ?? badHost} hint="Only for GitHub Enterprise Server.">
        <input value={host} autoComplete="off" placeholder="github.com" onChange={(e) => setHost(e.target.value)} />
      </Field>

      <label className={allowWorkflows ? 'check on' : 'check'}>
        <input type="checkbox" checked={allowWorkflows} onChange={(e) => setAllowWorkflows(e.target.checked)} />
        Allow workflows
      </label>
      <div className="hint">
        Without it, GitHub refuses a push that changes <span className="mono">.github/workflows/</span>. With it, an
        agent can change what CI runs with the repository’s secrets.
      </div>
      {allowWorkflows && (
        <div className="banner warn" role="status">
          <div className="small">
            Grant this only if runs are meant to edit workflows: a prompt-injected agent could push a workflow that
            reads the repository’s secrets.
          </div>
        </div>
      )}
    </Dialog>
  )
}

function DeleteGitHubAppDialog({ app, onClose }: { app: GitHubApp; onClose: () => void }) {
  const del = useDeleteGitHubApp()
  return (
    <Dialog
      title="Remove the GitHub App"
      onClose={onClose}
      footer={
        <>
          <button className="ghost" onClick={onClose}>
            Cancel
          </button>
          <button className="danger" onClick={() => del.mutate(undefined, { onSuccess: onClose })} disabled={del.isPending}>
            {del.isPending ? 'Removing…' : 'Remove App'}
          </button>
        </>
      }
    >
      <ErrorBanner error={del.error} what="remove the GitHub App" />
      <p className="small">
        The App’s id and private key are removed. Runs leased from now on that use a repository on{' '}
        <span className="mono">{app.host || 'github.com'}</span> are handed a stored git token again, if there is one.
        The App itself stays on GitHub.
      </p>
    </Dialog>
  )
}

/**
 * The GitHub App, when there is one, is where every run on its host gets its
 * git token from: minted per run, narrowed to the run's repositories, and
 * never the stored one.
 */
function GitHubAppCard() {
  const q = useGitHubApp()
  const [editing, setEditing] = useState(false)
  const [removing, setRemoving] = useState(false)
  const app = q.data
  const managed = app?.source === 'environment'
  const owners = app?.owners ?? []

  return (
    <Card
      title="GitHub App"
      actions={
        app && !managed ? (
          app.configured ? (
            <>
              <button className="sm ghost" onClick={() => setEditing(true)}>
                Edit
              </button>
              <button className="sm ghost" onClick={() => setRemoving(true)}>
                Remove
              </button>
            </>
          ) : (
            <button className="sm ghost" onClick={() => setEditing(true)}>
              Configure GitHub App
            </button>
          )
        ) : undefined
      }
    >
      <ErrorBanner error={q.error} what="read the GitHub App" />
      {q.isLoading && <Spinner />}
      {app && !app.configured && (
        <div className="small muted">
          With a GitHub App, every run on GitHub gets a token for its own repositories only, for an hour at a time,
          refreshed while the run lives and revoked when it ends. The stored tokens above keep working for GitLab and
          other hosts, and their agents get those tokens as they are: wide and without an expiry.
        </div>
      )}
      {app?.configured && (
        <div className="stack">
          {app.problem && (
            <div className="banner" role="alert">
              <div>
                <div className="banner-title">
                  The App is configured, but runs on {app.host || 'github.com'} will not receive a token
                </div>
                <div className="small muted">{app.problem}</div>
              </div>
            </div>
          )}
          {managed && (
            <div className="banner warn" role="status">
              <div>
                <div className="banner-title">Configured by the deployment</div>
                <div className="small muted">
                  The backend’s environment (<span className="mono">HALIPHRON_GITHUB_APP_*</span>, the chart’s{' '}
                  <span className="mono">githubApp</span> values) sets the App, so it is read-only here. Unset{' '}
                  <span className="mono">githubApp.enabled</span> to manage it from this page.
                </div>
              </div>
            </div>
          )}
          <dl className="kv">
            <dt>App ID</dt>
            <dd className="mono">{app.app_id ?? '—'}</dd>
            <dt>Name</dt>
            <dd>{app.name ? <span className="mono">{app.name}</span> : <span className="muted">—</span>}</dd>
            <dt>Host</dt>
            <dd className="mono">{app.host || 'github.com'}</dd>
            <dt>Installed on</dt>
            <dd>
              {owners.length ? (
                owners.map((o, i) => (
                  <Fragment key={o}>
                    {i > 0 && ' '}
                    <span className="badge idle">{o}</span>
                  </Fragment>
                ))
              ) : (
                <span className="small muted">no account</span>
              )}
            </dd>
            <dt>Workflows</dt>
            <dd>
              {app.allow_workflows ? (
                <span className="badge warn">allowed</span>
              ) : (
                <span className="small muted">not allowed — a push that changes .github/workflows/ is refused</span>
              )}
            </dd>
            <dt>Stored</dt>
            <dd className="small">{managed ? 'in the deployment’s environment' : 'here, encrypted'}</dd>
          </dl>
          <div className="small muted">
            Runs on {app.host || 'github.com'} get a token for their own repositories only, for an hour at a time,
            refreshed while the run lives and revoked when it ends. Only repositories whose owner the App is installed
            on can be reached.
          </div>
        </div>
      )}
      {editing && app && <GitHubAppDialog existing={app.configured ? app : undefined} onClose={() => setEditing(false)} />}
      {removing && app && <DeleteGitHubAppDialog app={app} onClose={() => setRemoving(false)} />}
    </Card>
  )
}

function SecretDialog({ existing, onClose }: { existing: Secret | null; onClose: () => void }) {
  const put = usePutSecret()
  const [name, setName] = useState(existing?.name ?? '')
  const [kind, setKind] = useState<Kind>(existing?.ref ? 'referenced' : 'managed')
  const [value, setValue] = useState('')
  const [ref, setRef] = useState(existing?.ref ?? '')

  const save = () =>
    put.mutate(
      kind === 'managed'
        ? { name: name.trim(), value }
        : { name: name.trim(), ref: ref.trim() },
      { onSuccess: onClose },
    )

  const ready = name.trim() && (kind === 'managed' ? value.length > 0 : ref.trim().length > 0)

  return (
    <Dialog
      title={existing ? `Edit ${existing.name}` : 'New secret'}
      onClose={onClose}
      footer={
        <>
          <button className="ghost" onClick={onClose}>
            Cancel
          </button>
          <button className="primary" onClick={save} disabled={!ready || put.isPending}>
            {put.isPending ? 'Saving…' : 'Save secret'}
          </button>
        </>
      }
    >
      <ErrorBanner error={put.error} what="save the secret" />
      <Field label="Name">
        <input value={name} disabled={!!existing} onChange={(e) => setName(e.target.value)} />
      </Field>

      <div className="checks">
        <label className={kind === 'managed' ? 'check on' : 'check'}>
          <input type="radio" checked={kind === 'managed'} onChange={() => setKind('managed')} />
          Managed here
        </label>
        <label className={kind === 'referenced' ? 'check on' : 'check'}>
          <input type="radio" checked={kind === 'referenced'} onChange={() => setKind('referenced')} />
          Referenced
        </label>
      </div>

      {kind === 'managed' ? (
        <Field
          label="Value"
          hint="Encrypted under a key of its own. No endpoint can read it back — not this one either."
        >
          <input type="password" value={value} autoComplete="off" onChange={(e) => setValue(e.target.value)} />
        </Field>
      ) : (
        <Field label="Reference" hint="A pointer into your Vault or External Secrets. The backend never resolves it.">
          <input value={ref} onChange={(e) => setRef(e.target.value)} placeholder="vault://kv/data/agents#token" />
        </Field>
      )}
    </Dialog>
  )
}

export function SecretsPage() {
  const secrets = useSecrets()
  const modelKeys = useModelCredentials().data?.credentials ?? []
  const gitSecrets = new Set(useGitCredential().data?.tokens.map((t) => t.secret_name))
  const [editing, setEditing] = useState<Secret | null>(null)
  const [editingModel, setEditingModel] = useState<NamedModelCredential | 'new' | null>(null)
  const [creating, setCreating] = useState(false)

  return (
    <>
      <header className="topbar">
        <div className="topbar-title">
          <h1>Secrets</h1>
          {secrets.isFetching && <Spinner />}
        </div>
        <div className="topbar-actions">
          <button className="primary" onClick={() => setCreating(true)}>
            New secret
          </button>
        </div>
      </header>

      <div className="content">
        <ErrorBanner error={secrets.error} what="load the secrets" />
        <ModelKeysCard editing={editingModel} setEditing={setEditingModel} />
        <GitCredentialCard />
        <GitHubAppCard />
        <div className="banner info">
          <div>
            <div className="banner-title">Values are never shown</div>
            <div className="small muted">
              The API returns names, kinds and references only. A secret can be replaced — with Edit on its row — but not read.
            </div>
          </div>
        </div>

        <Card tight>
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>Name</th>
                  <th>Kind</th>
                  <th>Reference</th>
                  <th>Updated</th>
                  <th>Rotated</th>
                  <th />
                </tr>
              </thead>
              <tbody>
                {(secrets.data ?? []).map((secret) => {
                  const modelKey = modelKeys.find((c) => c.secret_name === secret.name)
                  return (
                  <tr key={secret.name}>
                    <td className="small">
                      <span className="mono">{secret.name}</span>
                      {modelKey && (
                        <>
                          {' '}
                          <span className="badge idle">model key {modelKey.name}</span>
                        </>
                      )}
                      {gitSecrets.has(secret.name) && (
                        <>
                          {' '}
                          <span className="badge idle">git token</span>
                        </>
                      )}
                    </td>
                    <td>
                      <span className="badge idle">{secret.kind}</span>
                    </td>
                    <td className="small muted">
                      <span className="trunc">{secret.ref || '—'}</span>
                    </td>
                    <td className="small muted">
                      <Time at={secret.updated_at} />
                    </td>
                    <td className="small muted">
                      <Time at={secret.rotated_at} />
                    </td>
                    <td className="nowrap">
                      {/* The plain dialog would drop the gateway endpoint and skip the type check. */}
                      <button
                        className="sm ghost"
                        onClick={() => (modelKey ? setEditingModel(modelKey) : setEditing(secret))}
                      >
                        Edit
                      </button>
                    </td>
                  </tr>
                  )
                })}
              </tbody>
            </table>
          </div>
          {(secrets.data?.length ?? 0) === 0 && !secrets.isLoading && (
            <Empty>No secret is stored.</Empty>
          )}
        </Card>
      </div>

      {(creating || editing) && (
        <SecretDialog
          existing={editing}
          onClose={() => {
            setCreating(false)
            setEditing(null)
          }}
        />
      )}
    </>
  )
}
