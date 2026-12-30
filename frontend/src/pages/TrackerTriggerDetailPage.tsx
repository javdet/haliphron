import { useState } from 'react'
import { Link, useNavigate, useParams } from 'react-router-dom'
import {
  useRoles,
  useRotateTrackerTriggerToken,
  useRuns,
  useTrackerDeliveries,
  useTrackerTrigger,
  useUpdateTrackerTrigger,
} from '../api/hooks'
import type { TrackerTriggerWithToken } from '../api/types'
import { extraRepoCount, TemplateRepos } from '../components/RunSpecFields'
import { StatusBadge } from '../components/StatusBadge'
import { Card, Dialog, Empty, ErrorBanner, Spinner, Time, elapsed, money } from '../components/ui'
import {
  DeleteTrackerTriggerDialog,
  JiraRule,
  LastEvent,
  TrackerCredentialDialog,
  TrackerOutcomeBadge,
  TrackerTriggerDialog,
  webhookURL,
} from './TrackerTriggersPage'

/** One Jira trigger: what an event starts, what each event did and why, and the runs. */
export function TrackerTriggerDetailPage() {
  const { id = '' } = useParams()
  const navigate = useNavigate()
  const trigger = useTrackerTrigger(id)
  const roles = useRoles()
  const deliveries = useTrackerDeliveries(id)
  const runs = useRuns({ tracker_trigger_id: id })
  const update = useUpdateTrackerTrigger()
  const rotate = useRotateTrackerTriggerToken()
  const [editing, setEditing] = useState(false)
  const [deleting, setDeleting] = useState(false)
  const [rotating, setRotating] = useState(false)
  const [minted, setMinted] = useState<TrackerTriggerWithToken | null>(null)

  const t = trigger.data
  const runRows = runs.data?.pages.flatMap((page) => page.runs) ?? []
  const deliveryRows = deliveries.data ?? []

  return (
    <>
      <header className="topbar">
        <div className="topbar-title">
          <h1>{t?.name ?? 'Jira trigger'}</h1>
          {(trigger.isFetching || runs.isFetching) && <Spinner />}
        </div>
        {t && (
          <div className="topbar-actions">
            <button disabled={update.isPending} onClick={() => update.mutate({ id: t.id, patch: { enabled: !t.enabled } })}>
              {t.enabled ? 'Disable' : 'Enable'}
            </button>
            <button onClick={() => setRotating(true)}>Rotate credential</button>
            <button className="ghost" onClick={() => setEditing(true)}>
              Edit
            </button>
            <button className="danger" onClick={() => setDeleting(true)}>
              Delete
            </button>
          </div>
        )}
      </header>

      <div className="content">
        <ErrorBanner error={trigger.error} what="load the trigger" />
        <ErrorBanner error={update.error} what="change the trigger" />

        {t && (
          <div className="grid-2">
            <Card title="Trigger">
              <dl className="kv">
                {t.description && (
                  <>
                    <dt>About</dt>
                    <dd>{t.description}</dd>
                  </>
                )}
                <dt>Jira site</dt>
                <dd>
                  <a href={t.site_url} target="_blank" rel="noreferrer">
                    {t.site_url}
                  </a>
                </dd>
                <dt>Projects</dt>
                <dd>{t.projects.length > 0 ? <span className="mono">{t.projects.join(', ')}</span> : <span className="faint">any</span>}</dd>
                <dt>Webhook</dt>
                <dd className="mono small">{webhookURL(t)}</dd>
                <dt>Limits</dt>
                <dd>
                  {t.max_live_runs} issues at once, {t.max_runs_per_hour} runs per hour, {t.max_runs_per_issue_per_day}{' '}
                  per issue per day
                  <div className="small faint">Events are skipped for {t.cooldown_seconds} s after the work on an issue ended.</div>
                </dd>
                <dt>Enabled</dt>
                <dd>{t.enabled ? 'yes' : <span className="faint">no — events are answered 404</span>}</dd>
                <dt>Last</dt>
                <dd>
                  <LastEvent trigger={t} />
                </dd>
                <dt>Created</dt>
                <dd>
                  <Time at={t.created_at} /> <span className="faint">by {t.created_by}</span>
                </dd>
                <dt>Updated</dt>
                <dd>
                  <Time at={t.updated_at} /> <span className="faint">by {t.updated_by}</span>
                </dd>
              </dl>
              <details>
                <summary className="small">Jira rule</summary>
                <JiraRule trigger={t} />
              </details>
            </Card>

            <Card title="Each run">
              <dl className="kv">
                <dt>Role</dt>
                <dd>{t.run.role}</dd>
                <dt>Agent</dt>
                <dd>
                  {t.run.agent || <span className="faint">default</span>}{' '}
                  {t.run.model && <span className="faint">{t.run.model}</span>}
                </dd>
                <dt>{extraRepoCount(t.run) > 0 ? 'Repositories' : 'Repository'}</dt>
                <dd className="small">
                  <TemplateRepos template={t.run} />
                </dd>
                {t.run.max_cost_usd && (
                  <>
                    <dt>Max cost</dt>
                    <dd>{money(t.run.max_cost_usd)}</dd>
                  </>
                )}
                <dt>Instruction</dt>
                <dd>
                  <pre className="small" style={{ whiteSpace: 'pre-wrap', margin: 0 }}>
                    {t.run.prompt}
                  </pre>
                  <div className="small faint">The issue is appended.</div>
                </dd>
              </dl>
            </Card>
          </div>
        )}

        <Card title="Events" tight>
          <ErrorBanner error={deliveries.error} what="load the events" />
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>Received</th>
                  <th>Issue</th>
                  <th>Outcome</th>
                  <th>Run</th>
                </tr>
              </thead>
              <tbody>
                {deliveryRows.map((d) => (
                  <tr key={d.id}>
                    <td className="small nowrap">
                      <Time at={d.received_at} />
                    </td>
                    <td className="nowrap">
                      {t ? (
                        <a className="mono" href={`${t.site_url}/browse/${d.issue_key}`} target="_blank" rel="noreferrer">
                          {d.issue_key}
                        </a>
                      ) : (
                        <span className="mono">{d.issue_key}</span>
                      )}
                    </td>
                    <td>
                      <TrackerOutcomeBadge outcome={d.outcome} title={d.reason} />
                      {d.reason && <div className="small muted">{d.reason}</div>}
                    </td>
                    <td className="small">
                      {d.run_id && (
                        <Link className="mono" to={`/runs/${d.run_id}`}>
                          {d.run_id}
                        </Link>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
          {deliveryRows.length === 0 && !deliveries.isLoading && (
            <Empty>
              No event has arrived in the last two weeks. Requests with a wrong credential are not listed here: look for
              401 in the Jira rule's audit log.
            </Empty>
          )}
        </Card>

        <Card title="Runs" tight>
          <ErrorBanner error={runs.error} what="load the runs" />
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>Status</th>
                  <th>Issue</th>
                  <th>Run</th>
                  <th className="num">Cost</th>
                  <th className="num">Elapsed</th>
                  <th>Created</th>
                </tr>
              </thead>
              <tbody>
                {runRows.map((run) => (
                  <tr key={run.run_id} className="clickable" onClick={() => navigate(`/runs/${run.run_id}`)}>
                    <td className="nowrap">
                      <StatusBadge status={run.status} />
                    </td>
                    <td className="mono small nowrap">{run.issue_key}</td>
                    <td>
                      <div className="mono small">{run.run_id}</div>
                      {run.parent_run_id && <div className="small faint">started by another run, as {run.role}</div>}
                      {run.result_summary && <div className="small muted trunc">{run.result_summary}</div>}
                    </td>
                    <td className="num nowrap">{money(run.cost_usd)}</td>
                    <td className="num nowrap">{elapsed(run.started_at, run.finished_at)}</td>
                    <td className="small muted">
                      <Time at={run.created_at} />
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
          {runRows.length === 0 && !runs.isLoading && <Empty>This trigger has not started a run yet.</Empty>}
          {runs.hasNextPage && (
            <div style={{ padding: 12, display: 'flex', justifyContent: 'center' }}>
              <button onClick={() => void runs.fetchNextPage()} disabled={runs.isFetchingNextPage}>
                {runs.isFetchingNextPage ? 'Loading…' : 'Load more'}
              </button>
            </div>
          )}
        </Card>
      </div>

      {editing && t && (
        <TrackerTriggerDialog trigger={t} roles={roles.data?.map((x) => x.name) ?? []} onClose={() => setEditing(false)} />
      )}
      {deleting && t && (
        <DeleteTrackerTriggerDialog trigger={t} onClose={() => setDeleting(false)} onDeleted={() => navigate('/tracker-triggers')} />
      )}
      {rotating && t && (
        <Dialog
          title={`Rotate the credential of ${t.name}`}
          onClose={() => setRotating(false)}
          footer={
            <>
              <button className="ghost" onClick={() => setRotating(false)}>
                Keep it
              </button>
              <button
                className="danger"
                disabled={rotate.isPending}
                onClick={() =>
                  rotate.mutate(t.id, {
                    onSuccess: (saved) => {
                      setRotating(false)
                      setMinted(saved)
                    },
                  })
                }
              >
                {rotate.isPending ? 'Rotating…' : 'Rotate credential'}
              </button>
            </>
          }
        >
          <ErrorBanner error={rotate.error} what="rotate the credential" />
          <p className="small muted" style={{ margin: 0 }}>
            The current credential stops working at once. Events are refused, and lost, until the Jira rule has the new
            one.
          </p>
        </Dialog>
      )}
      {minted && <TrackerCredentialDialog trigger={minted} onClose={() => setMinted(null)} />}
    </>
  )
}
