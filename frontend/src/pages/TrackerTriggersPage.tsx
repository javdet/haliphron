import { useState } from 'react'
import { Link, useNavigate } from 'react-router-dom'
import {
  useCreateTrackerTrigger,
  useDeleteTrackerTrigger,
  useRoles,
  useTrackerTriggers,
  useUpdateTrackerTrigger,
} from '../api/hooks'
import type {
  RunTemplate,
  TrackerOutcome,
  TrackerTrigger,
  TrackerTriggerRequest,
  TrackerTriggerWithToken,
} from '../api/types'
import { ApiError } from '../api/client'
import { compact, extraRepoCount, RunSpecFields, workingRepo } from '../components/RunSpecFields'
import { Card, CopyButton, Dialog, Empty, ErrorBanner, Field, Section, Spinner, Time } from '../components/ui'

/**
 * Tracker triggers: a Jira automation rule that starts runs.
 *
 * The rule in Jira decides when; the trigger decides the role, the instruction
 * and how often. Each event is one issue and at most one run, and an issue is
 * worked on once at a time.
 */

type Limits = Pick<
  TrackerTrigger,
  'cooldown_seconds' | 'max_runs_per_issue_per_day' | 'max_runs_per_hour' | 'max_live_runs'
>

interface TriggerForm extends Limits {
  name: string
  description: string
  enabled: boolean
  site_url: string
  projects: string
  run: RunTemplate
}

function formOf(trigger: TrackerTrigger | null): TriggerForm {
  if (!trigger) {
    return {
      name: '',
      description: '',
      enabled: true,
      site_url: '',
      projects: '',
      cooldown_seconds: 120,
      max_runs_per_issue_per_day: 10,
      max_runs_per_hour: 20,
      max_live_runs: 5,
      run: { prompt: 'Work on the Jira issue below and say what you did.', agent: 'claude-code' },
    }
  }
  return {
    name: trigger.name,
    description: trigger.description,
    enabled: trigger.enabled,
    site_url: trigger.site_url,
    projects: trigger.projects.join(', '),
    cooldown_seconds: trigger.cooldown_seconds,
    max_runs_per_issue_per_day: trigger.max_runs_per_issue_per_day,
    max_runs_per_hour: trigger.max_runs_per_hour,
    max_live_runs: trigger.max_live_runs,
    run: { agent: 'claude-code', ...trigger.run },
  }
}

const LIMIT_FIELDS: { key: keyof Limits; label: string; hint: string; min: number; max: number }[] = [
  {
    key: 'max_live_runs',
    label: 'Issues at once',
    hint: 'How many issues may be worked on at the same time, queued runs included.',
    min: 1,
    max: 1000,
  },
  { key: 'max_runs_per_hour', label: 'Runs per hour', hint: 'What a bulk change in Jira may start.', min: 1, max: 1000 },
  {
    key: 'max_runs_per_issue_per_day',
    label: 'Runs per issue per day',
    hint: 'What stops an agent whose own changes trigger the rule again.',
    min: 1,
    max: 1000,
  },
  {
    key: 'cooldown_seconds',
    label: 'Pause after work (s)',
    hint: "Events of the issue are skipped this long after the work on it ended. A person's change in that time is skipped too.",
    min: 0,
    max: 86400,
  },
]

export function TrackerTriggerDialog({
  trigger,
  roles,
  onClose,
  onCreated,
}: {
  trigger: TrackerTrigger | null
  roles: string[]
  onClose: () => void
  onCreated?: (created: TrackerTriggerWithToken) => void
}) {
  const create = useCreateTrackerTrigger()
  const update = useUpdateTrackerTrigger()
  const [form, setForm] = useState<TriggerForm>(() => formOf(trigger))
  const saving = create.isPending || update.isPending
  const saveError = create.error ?? update.error
  const fieldError = (field: string) =>
    saveError instanceof ApiError && saveError.field === field ? saveError.message : undefined

  const set = <K extends keyof TriggerForm>(key: K, value: TriggerForm[K]) => setForm((f) => ({ ...f, [key]: value }))
  const setRun = <K extends keyof RunTemplate>(key: K, value: RunTemplate[K]) =>
    setForm((f) => ({ ...f, run: { ...f.run, [key]: value } }))

  const save = () => {
    const body: TrackerTriggerRequest = {
      name: form.name.trim(),
      description: form.description.trim(),
      enabled: form.enabled,
      site_url: form.site_url.trim(),
      projects: form.projects.split(/[\s,]+/).filter(Boolean),
      cooldown_seconds: form.cooldown_seconds,
      max_runs_per_issue_per_day: form.max_runs_per_issue_per_day,
      max_runs_per_hour: form.max_runs_per_hour,
      max_live_runs: form.max_live_runs,
      run: compact(form.run),
    }
    if (trigger) update.mutate({ id: trigger.id, patch: body }, { onSuccess: onClose })
    else create.mutate(body, { onSuccess: (created) => onCreated?.(created) })
  }

  return (
    <Dialog
      title={trigger ? `Edit ${trigger.name}` : 'New Jira trigger'}
      onClose={onClose}
      footer={
        <>
          <label className={form.enabled ? 'check on' : 'check'}>
            <input type="checkbox" checked={form.enabled} onChange={(e) => set('enabled', e.target.checked)} />
            Enabled
          </label>
          <span className="spacer" />
          <button className="ghost" onClick={onClose}>
            Cancel
          </button>
          <button
            className="primary"
            onClick={save}
            disabled={!form.name.trim() || !form.site_url.trim() || !form.run.prompt.trim() || !form.run.role || saving}
          >
            {saving ? 'Saving…' : 'Save trigger'}
          </button>
        </>
      }
    >
      <ErrorBanner error={saveError} what="save the trigger" />

      <div className="grid-2">
        <Field label="Name" error={fieldError('name')} hint="Lower-case letters, digits, '-', '_' and '.'.">
          <input value={form.name} onChange={(e) => set('name', e.target.value)} placeholder="shop-development" />
        </Field>
        <Field label="Description">
          <input value={form.description} onChange={(e) => set('description', e.target.value)} />
        </Field>
        <Field label="Jira site" error={fieldError('site_url')} hint="Used for links to issues. Jira Cloud only.">
          <input
            value={form.site_url}
            onChange={(e) => set('site_url', e.target.value)}
            placeholder="https://acme.atlassian.net"
          />
        </Field>
        <Field
          label="Projects"
          error={fieldError('projects')}
          hint="Project keys, separated by commas: DO is the key of DO-123. Empty: any project."
        >
          <input className="mono" value={form.projects} onChange={(e) => set('projects', e.target.value)} placeholder="DO" />
        </Field>
      </div>

      <p className="small muted" style={{ margin: 0 }}>
        The prompt is the instruction; the issue's key, link, status, type, priority, summary and description are
        appended to it as data. The role is required: it decides what a run may do. To answer in Jira, the role needs
        its own access to Jira; without it the answer stays in the run.
      </p>
      <RunSpecFields form={form.run} set={setRun} roles={roles} />

      <Section
        title="Limits"
        hint={`${form.max_live_runs} at once, ${form.max_runs_per_hour} per hour`}
        open={LIMIT_FIELDS.some((f) => fieldError(f.key))}
      >
        <div className="grid-2">
          {LIMIT_FIELDS.map((f) => (
            <Field key={f.key} label={f.label} hint={f.hint} error={fieldError(f.key)}>
              <input
                type="number"
                min={f.min}
                max={f.max}
                value={form[f.key]}
                onChange={(e) => set(f.key, Math.max(f.min, Number(e.target.value) || f.min))}
              />
            </Field>
          ))}
        </div>
        <p className="small muted" style={{ margin: 0 }}>
          An event over a limit is refused and not kept for later.
        </p>
      </Section>
    </Dialog>
  )
}

export const webhookURL = (trigger: TrackerTrigger) => `${window.location.origin}${trigger.webhook_path}`

/** What to enter in the Jira rule. The header's value is there only when it was just minted. */
export function JiraRule({ trigger, token }: { trigger: TrackerTrigger; token?: string }) {
  const url = webhookURL(trigger)
  const header = token && `Bearer ${token}`
  return (
    <div className="stack">
      {!url.startsWith('https://') && (
        <div className="banner warn" role="status">
          <div className="small">
            Jira Cloud delivers only to a public https address. This page is open at {window.location.origin}; use the
            address Haliphron has on the internet instead.
          </div>
        </div>
      )}
      <ol className="small" style={{ margin: 0, paddingLeft: 18 }}>
        <li>
          In the Jira project: <b>Space settings → Automation → Create rule</b>.
        </li>
        <li>
          Trigger <b>Work item transitioned</b>, from the backlog status to the one that means "ready for work".
        </li>
        <li>
          Add conditions that keep the wrong work out: a label such as <span className="mono">labels = ai-agent</span>,
          and, if the agent has its own Jira account, that the initiator is not that account.
        </li>
        <li>
          Action <b>Send web request</b>, method <b>POST</b>, body <b>Issue data (Jira format)</b>, with the address
          and the header below.
        </li>
      </ol>
      <Field label="Web request URL">
        <input readOnly className="mono" value={url} onFocus={(e) => e.currentTarget.select()} />
      </Field>
      <CopyButton value={url} label="Copy URL" />
      <Field
        label="Header Authorization"
        hint="Tick Hidden. Copying the rule in Jira may lose a hidden header: enter it again there."
      >
        <input
          readOnly
          className="mono"
          value={header ?? 'Bearer hlh_…  (shown once; rotate the credential for a new one)'}
          onFocus={(e) => e.currentTarget.select()}
        />
      </Field>
      {header && <CopyButton value={header} label="Copy header value" />}
    </div>
  )
}

/** The credential, shown the one time it exists outside a digest. */
export function TrackerCredentialDialog({ trigger, onClose }: { trigger: TrackerTriggerWithToken; onClose: () => void }) {
  return (
    <Dialog
      title={`Connect ${trigger.name} to Jira`}
      onClose={onClose}
      footer={
        <button className="primary" onClick={onClose}>
          Done
        </button>
      }
    >
      <div className="banner good">
        <div>
          <div className="banner-title">Copy the header value now</div>
          <div className="small">
            Only a digest is stored, so there is no second chance to read it. It starts runs on this trigger and
            nothing else.
          </div>
        </div>
      </div>
      <JiraRule trigger={trigger} token={trigger.token} />
    </Dialog>
  )
}

export function DeleteTrackerTriggerDialog({
  trigger,
  onClose,
  onDeleted,
}: {
  trigger: TrackerTrigger
  onClose: () => void
  onDeleted?: () => void
}) {
  const remove = useDeleteTrackerTrigger()
  return (
    <Dialog
      title={`Delete ${trigger.name}`}
      onClose={onClose}
      footer={
        <>
          <button className="ghost" onClick={onClose}>
            Keep it
          </button>
          <button
            className="danger"
            disabled={remove.isPending}
            onClick={() =>
              remove.mutate(trigger.id, {
                onSuccess: () => {
                  onClose()
                  onDeleted?.()
                },
              })
            }
          >
            {remove.isPending ? 'Deleting…' : 'Delete trigger'}
          </button>
        </>
      }
    >
      <ErrorBanner error={remove.error} what="delete the trigger" />
      <p className="small muted" style={{ margin: 0 }}>
        Its credential stops working and the Jira rule's requests are refused. The runs it started are kept with their
        issue; its event log goes. To pause it instead, disable it.
      </p>
    </Dialog>
  )
}

const OUTCOME_CLASS: Record<TrackerOutcome, string> = {
  submitted: 'ok',
  skipped: 'idle',
  limited: 'bad',
  refused: 'bad',
}

export function TrackerOutcomeBadge({ outcome, title }: { outcome: TrackerOutcome; title?: string }) {
  return (
    <span className={`badge ${OUTCOME_CLASS[outcome]}`} title={title}>
      <span className="dot" />
      {outcome}
    </span>
  )
}

/** What the last event did, and why when it started nothing. */
export function LastEvent({ trigger }: { trigger: TrackerTrigger }) {
  if (!trigger.last_outcome) return <span className="faint">nothing received yet</span>
  return (
    <div>
      <TrackerOutcomeBadge outcome={trigger.last_outcome} title={trigger.last_error} />{' '}
      <span className="small muted">
        <Time at={trigger.last_received_at} />
      </span>
      {trigger.last_error && <div className="small muted trunc">{trigger.last_error}</div>}
      {trigger.last_run_id && (
        <div className="small">
          <Link className="mono" to={`/runs/${trigger.last_run_id}`} onClick={(e) => e.stopPropagation()}>
            {trigger.last_run_id}
          </Link>
        </div>
      )}
    </div>
  )
}

export function TrackerTriggersPage() {
  const navigate = useNavigate()
  const triggers = useTrackerTriggers()
  const roles = useRoles()
  const update = useUpdateTrackerTrigger()
  const [creating, setCreating] = useState(false)
  const [minted, setMinted] = useState<TrackerTriggerWithToken | null>(null)
  const [editing, setEditing] = useState<TrackerTrigger | null>(null)
  const [deleting, setDeleting] = useState<TrackerTrigger | null>(null)
  const roleNames = roles.data?.map((r) => r.name) ?? []
  const rows = triggers.data ?? []

  return (
    <>
      <header className="topbar">
        <div className="topbar-title">
          <h1>Jira triggers</h1>
          {triggers.isFetching && <Spinner />}
        </div>
        <div className="topbar-actions">
          <button className="primary" onClick={() => setCreating(true)}>
            New trigger
          </button>
        </div>
      </header>

      <div className="content">
        <ErrorBanner error={triggers.error} what="load the triggers" />
        <ErrorBanner error={update.error} what="change the trigger" />

        <Card tight>
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>Name</th>
                  <th>Projects</th>
                  <th>Run</th>
                  <th>Last event</th>
                  <th>Enabled</th>
                  <th />
                </tr>
              </thead>
              <tbody>
                {rows.map((trigger) => (
                  <tr key={trigger.id} className="clickable" onClick={() => navigate(`/tracker-triggers/${trigger.id}`)}>
                    <td>
                      {trigger.name}
                      {trigger.description && <div className="small muted trunc">{trigger.description}</div>}
                    </td>
                    <td className="small">
                      {trigger.projects.length > 0 ? (
                        <span className="mono">{trigger.projects.join(', ')}</span>
                      ) : (
                        <span className="faint">any</span>
                      )}
                      <div className="muted trunc trunc-sm">{trigger.site_url.replace('https://', '')}</div>
                    </td>
                    <td>
                      {trigger.run.role}
                      <div className="small muted trunc trunc-sm">
                        {workingRepo(trigger.run) || 'no repository'}
                        {extraRepoCount(trigger.run) > 0 && ` +${extraRepoCount(trigger.run)}`}
                      </div>
                    </td>
                    <td>
                      <LastEvent trigger={trigger} />
                    </td>
                    <td onClick={(e) => e.stopPropagation()}>
                      <input
                        type="checkbox"
                        aria-label={trigger.enabled ? `Disable ${trigger.name}` : `Enable ${trigger.name}`}
                        checked={trigger.enabled}
                        disabled={update.isPending}
                        onChange={(e) => update.mutate({ id: trigger.id, patch: { enabled: e.target.checked } })}
                      />
                    </td>
                    <td className="nowrap" onClick={(e) => e.stopPropagation()}>
                      <button className="sm ghost" onClick={() => setEditing(trigger)}>
                        Edit
                      </button>
                      <button className="sm danger" onClick={() => setDeleting(trigger)}>
                        Delete
                      </button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
          {rows.length === 0 && !triggers.isLoading && (
            <Empty>
              No Jira triggers yet. A trigger gives a Jira automation rule an address that starts an agent for an issue,
              for example when it moves from the backlog into work.
            </Empty>
          )}
          {triggers.isLoading && (
            <Empty>
              <Spinner />
            </Empty>
          )}
        </Card>
      </div>

      {creating && (
        <TrackerTriggerDialog
          trigger={null}
          roles={roleNames}
          onClose={() => setCreating(false)}
          onCreated={(created) => {
            setCreating(false)
            setMinted(created)
          }}
        />
      )}
      {minted && <TrackerCredentialDialog trigger={minted} onClose={() => setMinted(null)} />}
      {editing && <TrackerTriggerDialog trigger={editing} roles={roleNames} onClose={() => setEditing(null)} />}
      {deleting && <DeleteTrackerTriggerDialog trigger={deleting} onClose={() => setDeleting(null)} />}
    </>
  )
}
