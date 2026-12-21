import { useEffect, useState } from 'react'
import {
  useAnalyticsSettings,
  useCurrentToken,
  usePutAnalyticsSettings,
  usePutRepositoryPolicy,
  usePutRunLimits,
  usePutRunRetention,
  usePutTokenRetention,
  useRepositoryPolicy,
  useRunLimits,
  useRunRetention,
  useTokenRetention,
} from '../api/hooks'
import { Card, ErrorBanner, Field, Spinner, Time } from '../components/ui'
import type { RunRetention, TokenRetention } from '../api/types'
import { ApiTokensCard } from '../components/ApiTokens'

/**
 * Installation-wide settings an operator changes from here rather than from the
 * deployment: how long failed runs are kept, how long ended per-run tokens
 * are, how many repositories one run may name, and which repositories runs may
 * name at all.
 */

const HOUR = 3600
const DAY = 24 * HOUR

type Unit = 'days' | 'hours'

interface FormState {
  forever: boolean
  amount: string
  unit: Unit
}

/** Days when the stored age is whole days, hours otherwise. */
function fromSeconds(s: number, foreverDays: number): FormState {
  if (s === 0) return { forever: true, amount: String(foreverDays), unit: 'days' }
  if (s % DAY === 0) return { forever: false, amount: String(s / DAY), unit: 'days' }
  return { forever: false, amount: String(Math.round((s / HOUR) * 100) / 100), unit: 'hours' }
}

const fromRetention = (r: RunRetention) => fromSeconds(r.failed_retention_seconds, 3)
const fromTokenRetention = (r: TokenRetention) => fromSeconds(r.run_token_retention_seconds, 14)

function toSeconds(form: FormState): number {
  if (form.forever) return 0
  return Math.round(Number(form.amount) * (form.unit === 'days' ? DAY : HOUR))
}

/** An age in words, for what the deployment sets and this page only shows. */
function age(seconds: number): string {
  if (seconds % DAY === 0) return `${seconds / DAY} day${seconds === DAY ? '' : 's'}`
  if (seconds % HOUR === 0) return `${seconds / HOUR} hour${seconds === HOUR ? '' : 's'}`
  return `${seconds} seconds`
}

/** The radio pair and the amount, shared by both retention cards. */
function AgeField({
  form,
  set,
  label,
  hint,
  error,
}: {
  form: FormState
  set: (next: Partial<FormState>) => void
  label: string
  hint: string
  error?: string
}) {
  return (
    <Field label={label} error={error} hint={hint}>
      <div className="checks">
        <label className={!form.forever ? 'check on' : 'check'}>
          <input type="radio" checked={!form.forever} onChange={() => set({ forever: false })} />
          Delete after
        </label>
        <label className={form.forever ? 'check on' : 'check'}>
          <input type="radio" checked={form.forever} onChange={() => set({ forever: true })} />
          Keep forever
        </label>
      </div>
      {!form.forever && (
        <div className="row" style={{ gap: 6, flexWrap: 'nowrap', maxWidth: 260 }}>
          <input
            value={form.amount}
            inputMode="decimal"
            aria-label="How long"
            onChange={(e) => set({ amount: e.target.value.replace(/[^0-9.]/g, '') })}
          />
          <select value={form.unit} aria-label="Unit" onChange={(e) => set({ unit: e.target.value as Unit })}>
            <option value="days">days</option>
            <option value="hours">hours</option>
          </select>
        </div>
      )}
    </Field>
  )
}

function RunRetentionCard() {
  const current = useRunRetention()
  const put = usePutRunRetention()
  const [form, setForm] = useState<FormState | undefined>()
  const [saved, setSaved] = useState(false)

  useEffect(() => {
    if (current.data && !form) setForm(fromRetention(current.data))
  }, [current.data, form])

  const r = current.data
  if (!r || !form) {
    return (
      <Card title="Run retention">
        <ErrorBanner error={current.error} what="read the run retention" />
        {current.isLoading && <Spinner />}
      </Card>
    )
  }

  const set = (next: Partial<FormState>) => {
    setSaved(false)
    setForm((f) => (f ? { ...f, ...next } : f))
  }
  const seconds = toSeconds(form)
  const problem =
    !form.forever && (!form.amount.trim() || !Number.isFinite(seconds) || seconds < HOUR)
      ? 'At least one hour. A failed run still owes a chat reply and a task result, and somebody the time to look at it.'
      : undefined
  const changed = seconds !== r.failed_retention_seconds

  const save = () =>
    put.mutate(seconds, {
      onSuccess: (next) => {
        setForm(fromRetention(next))
        setSaved(true)
      },
    })

  return (
    <Card
      title="Run retention"
      actions={<span className="badge">{r.source === 'default' ? 'default' : 'saved'}</span>}
    >
      <div className="stack">
        <ErrorBanner error={put.error} what="save the run retention" />
        {saved && !put.error && (
          <div className="banner good" role="status">
            <div className="small">Saved. The next retention pass, within the reap interval (an hour by default), applies it.</div>
          </div>
        )}

        <AgeField
          form={form}
          set={set}
          label="Failed runs"
          error={problem}
          hint="A run whose status is Failed is deleted this long after it finished, with its attempts, logs, results and artifacts. The audit log keeps a record of each one. Timed-out and cancelled runs are not affected."
        />

        <div className="small muted">
          {r.retention_seconds > 0 ? (
            <>
              Every finished run, whatever its status, is also deleted after {age(r.retention_seconds)} — the
              deployment’s <span className="mono">runRetention</span>. A failed run goes at whichever comes first.
            </>
          ) : (
            <>
              Runs of every other status are kept forever: the deployment’s{' '}
              <span className="mono">runRetention</span> is not set.
            </>
          )}
        </div>

        <div className="row" style={{ justifyContent: 'space-between' }}>
          <span className="small muted">
            {r.updated_at ? (
              <>
                Last saved by {r.updated_by} <Time at={r.updated_at} />
              </>
            ) : (
              'Never saved: the default of 3 days applies.'
            )}
          </span>
          <button
            className="primary"
            onClick={save}
            // The default can be saved unchanged, to pin it.
            disabled={!!problem || (!changed && r.source === 'database') || put.isPending}
          >
            {put.isPending ? 'Saving…' : 'Save'}
          </button>
        </div>
      </div>
    </Card>
  )
}

function TokenRetentionCard() {
  const current = useTokenRetention()
  const put = usePutTokenRetention()
  const [form, setForm] = useState<FormState | undefined>()
  const [saved, setSaved] = useState(false)

  useEffect(() => {
    if (current.data && !form) setForm(fromTokenRetention(current.data))
  }, [current.data, form])

  const r = current.data
  if (!r || !form) {
    return (
      <Card title="Token retention">
        <ErrorBanner error={current.error} what="read the token retention" />
        {current.isLoading && <Spinner />}
      </Card>
    )
  }

  const set = (next: Partial<FormState>) => {
    setSaved(false)
    setForm((f) => (f ? { ...f, ...next } : f))
  }
  const seconds = toSeconds(form)
  const problem =
    !form.forever && (!form.amount.trim() || !Number.isFinite(seconds) || seconds < HOUR)
      ? 'At least one hour.'
      : undefined
  const changed = seconds !== r.run_token_retention_seconds

  const save = () =>
    put.mutate(seconds, {
      onSuccess: (next) => {
        setForm(fromTokenRetention(next))
        setSaved(true)
      },
    })

  return (
    <Card
      title="Token retention"
      actions={<span className="badge">{r.source === 'default' ? 'default' : 'saved'}</span>}
    >
      <div className="stack">
        <ErrorBanner error={put.error} what="save the token retention" />
        {saved && !put.error && (
          <div className="banner good" role="status">
            <div className="small">Saved. The next retention pass, within the reap interval (an hour by default), applies it.</div>
          </div>
        )}

        <AgeField
          form={form}
          set={set}
          label="Per-run tokens"
          error={problem}
          hint="Every run gets its own MCP token, which stops working when the run ends. An ended per-run token is deleted this long after it was created, or with its run if that goes first. Tokens minted by hand are never deleted automatically."
        />

        <div className="row" style={{ justifyContent: 'space-between' }}>
          <span className="small muted">
            {r.updated_at ? (
              <>
                Last saved by {r.updated_by} <Time at={r.updated_at} />
              </>
            ) : (
              'Never saved: the default of 14 days applies.'
            )}
          </span>
          <button
            className="primary"
            onClick={save}
            // The default can be saved unchanged, to pin it.
            disabled={!!problem || (!changed && r.source === 'database') || put.isPending}
          >
            {put.isPending ? 'Saving…' : 'Save'}
          </button>
        </div>
      </div>
    </Card>
  )
}

function RunLimitsCard() {
  const current = useRunLimits()
  const put = usePutRunLimits()
  const [amount, setAmount] = useState<string | undefined>()
  const [saved, setSaved] = useState(false)

  useEffect(() => {
    if (current.data && amount === undefined) setAmount(String(current.data.max_repos_per_run))
  }, [current.data, amount])

  const l = current.data
  if (!l || amount === undefined) {
    return (
      <Card title="Run limits">
        <ErrorBanner error={current.error} what="read the run limits" />
        {current.isLoading && <Spinner />}
      </Card>
    )
  }

  const value = Number(amount)
  const ceiling = l.max_repos_per_run_ceiling
  const problem =
    !amount.trim() || !Number.isInteger(value) || value < 1 || value > ceiling
      ? `A whole number from 1 to ${ceiling}.`
      : undefined
  const changed = value !== l.max_repos_per_run

  const save = () =>
    put.mutate(value, {
      onSuccess: (next) => {
        setAmount(String(next.max_repos_per_run))
        setSaved(true)
      },
    })

  return (
    <Card title="Run limits" actions={<span className="badge">{l.source === 'default' ? 'default' : 'saved'}</span>}>
      <div className="stack">
        <ErrorBanner error={put.error} what="save the run limits" />
        {saved && !put.error && (
          <div className="banner good" role="status">
            <div className="small">Saved. Runs submitted from now on are held to it; runs already admitted are not.</div>
          </div>
        )}

        <Field
          label="Max repositories per run"
          error={problem}
          hint={`How many repositories one run, schedule or alert receiver may name, the working repository included. 1 allows only the working repository. At most ${ceiling}.`}
        >
          <input
            type="number"
            min={1}
            max={ceiling}
            step={1}
            value={amount}
            style={{ maxWidth: 120 }}
            onChange={(e) => {
              setSaved(false)
              setAmount(e.target.value)
            }}
          />
        </Field>

        <div className="row" style={{ justifyContent: 'space-between' }}>
          <span className="small muted">
            {l.updated_at ? (
              <>
                Last saved by {l.updated_by} <Time at={l.updated_at} />
              </>
            ) : (
              `Never saved: the default of ${l.default_max_repos_per_run} applies.`
            )}
          </span>
          <button
            className="primary"
            onClick={save}
            // The default can be saved unchanged, to pin it.
            disabled={!!problem || (!changed && l.source === 'database') || put.isPending}
          >
            {put.isPending ? 'Saving…' : 'Save'}
          </button>
        </div>
      </div>
    </Card>
  )
}

const GIB = 1024 ** 3

function AnalyticsCard() {
  const current = useAnalyticsSettings()
  const put = usePutAnalyticsSettings()
  const [form, setForm] = useState<FormState | undefined>()
  const [gib, setGib] = useState('')
  const [saved, setSaved] = useState(false)

  useEffect(() => {
    if (current.data && !form) {
      setForm(fromSeconds(current.data.retention_seconds, 180))
      setGib(String(current.data.max_bytes / GIB))
    }
  }, [current.data, form])

  const a = current.data
  if (!a || !form) {
    return (
      <Card title="Analytics">
        <ErrorBanner error={current.error} what="read the analytics settings" />
        {current.isLoading && <Spinner />}
      </Card>
    )
  }

  const set = (next: Partial<FormState>) => {
    setSaved(false)
    setForm((f) => (f ? { ...f, ...next } : f))
  }
  const seconds = toSeconds(form)
  const bytes = Math.round(Number(gib) * GIB)
  const ageProblem =
    !form.forever && (!form.amount.trim() || !Number.isFinite(seconds) || seconds < 7 * DAY)
      ? 'At least seven days.'
      : undefined
  const sizeProblem =
    !gib.trim() || !Number.isFinite(bytes) || (bytes !== 0 && bytes < GIB) ? 'At least 1 GiB, or 0 for no limit.' : undefined
  const changed = seconds !== a.retention_seconds || bytes !== a.max_bytes

  const save = () =>
    put.mutate(
      { retention_seconds: seconds, max_bytes: bytes },
      {
        onSuccess: (next) => {
          setForm(fromSeconds(next.retention_seconds, 180))
          setGib(String(next.max_bytes / GIB))
          setSaved(true)
        },
      },
    )

  return (
    <Card title="Analytics" actions={<span className="badge">{a.source === 'default' ? 'default' : 'saved'}</span>}>
      <div className="stack">
        <ErrorBanner error={put.error} what="save the analytics settings" />
        {saved && !put.error && (
          <div className="banner good" role="status">
            <div className="small">Saved. Old data is removed within the reap interval (an hour by default).</div>
          </div>
        )}
        <AgeField
          form={form}
          set={set}
          label="Run analytics"
          error={ageProblem}
          hint="Cost, tokens and status of each run, kept even after the run is deleted by retention. Counted from the run's creation. Data goes a whole week at a time, so it may stay up to seven days longer. Deleting a run by hand removes its analytics too."
        />
        <Field
          label="Size limit, GiB"
          error={sizeProblem}
          hint="When the analytics grow past this, the oldest weeks are removed early. 0 is no limit."
        >
          <input
            value={gib}
            inputMode="decimal"
            style={{ maxWidth: 120 }}
            onChange={(e) => {
              setSaved(false)
              setGib(e.target.value.replace(/[^0-9.]/g, ''))
            }}
          />
        </Field>
        <div className="row" style={{ justifyContent: 'space-between' }}>
          <span className="small muted">
            {a.updated_at ? (
              <>
                Last saved by {a.updated_by} <Time at={a.updated_at} />
              </>
            ) : (
              'Never saved: the defaults of 180 days and 20 GiB apply.'
            )}
          </span>
          <button
            className="primary"
            onClick={save}
            disabled={!!ageProblem || !!sizeProblem || (!changed && a.source === 'database') || put.isPending}
          >
            {put.isPending ? 'Saving…' : 'Save'}
          </button>
        </div>
      </div>
    </Card>
  )
}

/** One entry per line, blank lines and surrounding spaces dropped. */
const linesOf = (text: string) =>
  text
    .split('\n')
    .map((l) => l.trim())
    .filter(Boolean)

function RepositoryPolicyCard() {
  const current = useRepositoryPolicy()
  const put = usePutRepositoryPolicy()
  const [enabled, setEnabled] = useState<boolean | undefined>()
  const [text, setText] = useState<string | undefined>()
  const [saved, setSaved] = useState(false)

  useEffect(() => {
    if (current.data && enabled === undefined) {
      setEnabled(current.data.enabled)
      setText(current.data.allowed.join('\n'))
    }
  }, [current.data, enabled])

  const p = current.data
  if (!p || enabled === undefined || text === undefined) {
    return (
      <Card title="Allowed repositories">
        <ErrorBanner error={current.error} what="read the list of allowed repositories" />
        {current.isLoading && <Spinner />}
      </Card>
    )
  }

  const entries = linesOf(text)
  const problem =
    enabled && entries.length === 0
      ? 'Add at least one entry, or turn the list off.'
      : entries.length > p.max_entries
        ? `At most ${p.max_entries} entries.`
        : undefined
  const changed = enabled !== p.enabled || entries.join('\n') !== p.allowed.join('\n')

  const save = () =>
    put.mutate(
      { enabled, allowed: entries },
      {
        onSuccess: (next) => {
          setEnabled(next.enabled)
          setText(next.allowed.join('\n'))
          setSaved(true)
        },
      },
    )

  return (
    <Card title="Allowed repositories" actions={<span className="badge">{p.enabled ? 'on' : 'off'}</span>}>
      <div className="stack">
        <ErrorBanner error={put.error} what="save the list of allowed repositories" />
        {saved && !put.error && (
          <div className="banner good" role="status">
            <div className="small">
              Saved. New runs, schedules and alert receivers are checked against it now. A queued run it does not allow
              fails when a cluster takes it; a run already started keeps going, and its GitHub App token is renewed only
              for repositories still on the list.
            </div>
          </div>
        )}

        <label className={enabled ? 'check on' : 'check'}>
          <input
            type="checkbox"
            checked={enabled}
            onChange={(e) => {
              setSaved(false)
              setEnabled(e.target.checked)
            }}
          />
          Only allow the repositories listed below
        </label>

        <Field
          label="Entries"
          error={problem}
          hint="One per line: an owner or group (github.com/acme), or a repository (github.com/acme/app). An entry also allows what is under it, by whole path segments: github.com/acme allows github.com/acme/app, not github.com/acme-tools. With the list on, runs name repositories by their https:// URL. Runs without a repository are not affected."
        >
          <textarea
            rows={6}
            spellCheck={false}
            className="mono"
            value={text}
            placeholder={'github.com/acme\ngitlab.example.com/platform/api'}
            onChange={(e) => {
              setSaved(false)
              setText(e.target.value)
            }}
          />
        </Field>

        {enabled && (
          <div className="banner warn" role="note">
            <div className="small">
              The list decides which repositories a run may name. It does not narrow a stored git token: an agent holds
              the run&apos;s token and can use it on any repository the token opens. On GitHub, use the App, whose tokens
              open only the run&apos;s own repositories.
            </div>
          </div>
        )}

        <div className="row" style={{ justifyContent: 'space-between' }}>
          <span className="small muted">
            {p.updated_at ? (
              <>
                Last saved by {p.updated_by} <Time at={p.updated_at} />
              </>
            ) : (
              'Never saved: every repository may be named.'
            )}
          </span>
          <button className="primary" onClick={save} disabled={!!problem || !changed || put.isPending}>
            {put.isPending ? 'Saving…' : 'Save'}
          </button>
        </div>
      </div>
    </Card>
  )
}

export function SettingsPage() {
  // Only an admin reads the list: it is a map of where a token could point an
  // agent, and the backend answers anyone else 403.
  const admin = !!useCurrentToken().data?.scopes.includes('admin')
  return (
    <>
      <header className="topbar">
        <div className="topbar-title">
          <h1>Settings</h1>
        </div>
      </header>
      <div className="content">
        <ApiTokensCard />
        <RunRetentionCard />
        <TokenRetentionCard />
        <RunLimitsCard />
        {admin && <RepositoryPolicyCard />}
        <AnalyticsCard />
      </div>
    </>
  )
}
