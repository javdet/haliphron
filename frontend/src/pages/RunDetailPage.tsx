import { useEffect, useRef, useState } from 'react'
import { Link, useNavigate, useParams } from 'react-router-dom'
import {
  isLive,
  useAttempts,
  useCancelRun,
  useCancelRunTree,
  useInputs,
  useClusters,
  useDeferredRuns,
  useLocks,
  useLogs,
  useResult,
  useRetryRun,
  useRun,
  useRunTree,
} from '../api/hooks'
import { DeleteRunDialog } from '../components/DeleteRunDialog'
import { RunTokensCard } from '../components/ApiTokens'
import { DeferredRunsTable } from './LocksPage'
import { FailureBadge, StatusBadge } from '../components/StatusBadge'
import {
  Card,
  CopyButton,
  Dialog,
  Empty,
  ErrorBanner,
  Field,
  Spinner,
  Time,
  duration,
  elapsed,
  money,
  tokens,
} from '../components/ui'
import { downloadInput } from '../api/client'
import type { Attempt, Run, RunRepo, RunTree } from '../api/types'

type Tab = 'result' | 'logs' | 'attempts'

/**
 * What the run holds and what it handed on. A run that deferred its work ends
 * Succeeded — exit code 0 and nothing more — so the hand-off is shown here,
 * where someone would otherwise read that status as "the task is done".
 */
function LocksAndDeferrals({ id, live }: { id: string; live: boolean }) {
  const locks = useLocks(id, live)
  const deferred = useDeferredRuns({ parent_run_id: id })
  const origin = useDeferredRuns({ run_id: id })
  const held = live ? (locks.data ?? []) : []
  const handed = deferred.data ?? []
  const from = origin.data?.[0]
  if (held.length === 0 && handed.length === 0 && !from) return null
  return (
    <Card title="Locks and deferred work" tight>
      {from && (
        <div className="banner" role="status">
          <div className="small">
            This run continues work deferred by run{' '}
            <Link to={`/runs/${from.parent_run_id}`} className="mono">
              {from.parent_run_id}
            </Link>
            .
          </div>
        </div>
      )}
      {handed.length > 0 && (
        <div className="banner warn" role="status">
          <div className="small">
            This run deferred {handed.length === 1 ? 'part of its task' : `${handed.length} parts of its task`} to
            a later run. Its own status says only how it exited, not that the task is done.
          </div>
        </div>
      )}
      {held.length > 0 && (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>Holds</th>
                <th>Acquired</th>
                <th>Expires</th>
              </tr>
            </thead>
            <tbody>
              {held.map((l) => (
                <tr key={l.lock_id}>
                  <td>
                    {l.name}
                    {l.description && <div className="small muted">{l.description}</div>}
                  </td>
                  <td className="small nowrap">
                    <Time at={l.acquired_at} />
                  </td>
                  <td className="small nowrap">
                    <Time at={l.expires_at} />
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {handed.length > 0 && <DeferredRunsTable rows={handed} compact />}
    </Card>
  )
}

function Summary({ run }: { run: Run }) {
  const clusters = useClusters()
  // A run records the cluster by identifier only. Until the cluster list has
  // loaded, or if it fails, the identifier is still an answer.
  const clusterName = clusters.data?.find((c) => c.cluster_id === run.cluster_id)?.name
  return (
    <div className="grid-2">
      <Card title="Run">
        <dl className="kv">
          <dt>Status</dt>
          <dd className="inline">
            <StatusBadge status={run.status} />
            <FailureBadge failureClass={run.failure_class} />
          </dd>
          <dt>Phase</dt>
          <dd>{run.observed_phase || <span className="faint">—</span>}</dd>
          {run.status_reason && (
            <>
              <dt>Reason</dt>
              <dd>{run.status_reason}</dd>
            </>
          )}
          {run.status_message && (
            <>
              <dt>Message</dt>
              <dd className="small muted">{run.status_message}</dd>
            </>
          )}
          {run.exit_code !== undefined && (
            <>
              <dt>Exit code</dt>
              <dd className="mono">{run.exit_code}</dd>
            </>
          )}
          <dt>Attempt</dt>
          <dd>
            {run.attempt} <span className="faint">epoch {run.epoch}</span>
          </dd>
          <dt>Agent</dt>
          <dd>
            {run.agent} <span className="faint">{run.model}</span>
          </dd>
          <dt>Role</dt>
          <dd>
            {run.role ? <Link to="/roles">{run.role}</Link> : <span className="faint">default</span>}
          </dd>
          <dt>Model key</dt>
          <dd>
            {run.model_credential ? (
              <Link to="/secrets" className="mono">{run.model_credential}</Link>
            ) : (
              <span className="faint">none</span>
            )}
          </dd>
          <dt>Cluster</dt>
          <dd>
            {!run.cluster_id ? (
              <span className="faint">unassigned</span>
            ) : clusterName ? (
              <Link to="/clusters" title={run.cluster_id}>
                {clusterName}
              </Link>
            ) : (
              <Link to="/clusters" className="mono small">
                {run.cluster_id}
              </Link>
            )}
          </dd>
        </dl>
      </Card>

      <Card title="Accounting">
        <dl className="kv">
          <dt>Cost</dt>
          <dd>{money(run.cost_usd)}</dd>
          <dt>Tokens</dt>
          <dd>
            {tokens(run.input_tokens)} in · {tokens(run.output_tokens)} out
          </dd>
          <dt>Turns</dt>
          <dd>{run.num_turns}</dd>
          <dt>Created</dt>
          <dd>
            <Time at={run.created_at} /> <span className="faint">by {run.created_by} via {run.created_via}</span>
          </dd>
          <dt>Started</dt>
          <dd>
            <Time at={run.started_at} />
          </dd>
          <dt>Finished</dt>
          <dd>
            <Time at={run.finished_at} />
          </dd>
          <dt>Elapsed</dt>
          <dd>{elapsed(run.started_at, run.finished_at)}</dd>
          {run.parent_run_id && (
            <>
              <dt>Parent</dt>
              <dd>
                <Link className="mono small" to={`/runs/${run.parent_run_id}`}>
                  {run.parent_run_id}
                </Link>{' '}
                <span className="faint">depth {run.depth}</span>
              </dd>
            </>
          )}
          {run.tree_cancelled_at && (
            <>
              <dt>Tree cancelled</dt>
              <dd>
                <Time at={run.tree_cancelled_at} />
              </dd>
            </>
          )}
          {run.schedule_id && (
            <>
              <dt>Schedule</dt>
              <dd>
                <Link className="mono small" to={`/schedules/${run.schedule_id}`}>
                  {run.schedule_id}
                </Link>{' '}
                <span className="faint">{run.created_via === 'schedule' ? 'fired' : 'run now'}</span>
              </dd>
            </>
          )}
          {run.alert_receiver_id && (
            <>
              <dt>Alert receiver</dt>
              <dd>
                <Link className="mono small" to={`/alert-receivers/${run.alert_receiver_id}`}>
                  {run.alert_receiver_id}
                </Link>{' '}
                <span className="faint">an Alertmanager notification</span>
              </dd>
            </>
          )}
          {run.issue_key && (
            <>
              <dt>Issue</dt>
              <dd>
                {run.issue_url ? (
                  <a className="mono" href={run.issue_url} target="_blank" rel="noreferrer">
                    {run.issue_key}
                  </a>
                ) : (
                  <span className="mono">{run.issue_key}</span>
                )}{' '}
                <Link className="small" to={`/runs?issue_key=${encodeURIComponent(run.issue_key)}`}>
                  all its runs
                </Link>
                {run.tracker_trigger_id && (
                  <>
                    {' · '}
                    <Link className="small" to={`/tracker-triggers/${run.tracker_trigger_id}`}>
                      trigger
                    </Link>
                  </>
                )}
              </dd>
            </>
          )}
        </dl>
      </Card>

      {!run.repos && run.repo && (
        <Card title="Source">
          <dl className="kv">
            {run.repo && (
              <>
                <dt>Repository</dt>
                <dd className="small">{run.repo}</dd>
              </>
            )}
            {run.base_branch && (
              <>
                <dt>Base</dt>
                <dd className="mono small">{run.base_branch}</dd>
              </>
            )}
          </dl>
        </Card>
      )}
    </div>
  )
}

/**
 * Each repository of a run with several: where the agent found it. What the
 * agent pushed from it, if anything, is the agent's to say in its result.
 */
function ReposCard({ repos }: { repos: RunRepo[] }) {
  return (
    <Card title={`Repositories (${repos.length})`} tight>
      <div className="table-wrap">
        <table>
          <thead>
            <tr>
              <th>Repository</th>
              <th>Path</th>
              <th>Base</th>
            </tr>
          </thead>
          <tbody>
            {repos.map((r) => (
              <tr key={r.path}>
                <td className="small trunc" title={r.url}>
                  {r.url}
                </td>
                <td className="mono small muted nowrap">{r.path}</td>
                <td className="mono small nowrap">{r.base_branch || <span className="faint">default</span>}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </Card>
  )
}

function humanBytes(n: number): string {
  if (n >= 1 << 20) return `${(n / (1 << 20)).toFixed(1)} MiB`
  if (n >= 1 << 10) return `${Math.round(n / (1 << 10))} KiB`
  return `${n} bytes`
}

/**
 * The files a person sent with the request, as the agent received them. A
 * file the person attached that is not listed here did not reach the agent:
 * the prompt names it as not available, with the reason.
 */
function InputsCard({ id }: { id: string }) {
  const inputs = useInputs(id)
  const [error, setError] = useState<unknown>(null)
  const files = inputs.data ?? []
  if (files.length === 0) return null
  return (
    <Card title={`Attached files (${files.length})`} tight>
      <ErrorBanner error={error} what="download the file" />
      <div className="table-wrap">
        <table>
          <thead>
            <tr>
              <th>Name</th>
              <th>Type</th>
              <th className="num">Size</th>
              <th>In the workspace</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {files.map((f) => (
              <tr key={f.file}>
                <td className="trunc">{f.name}</td>
                <td className="small muted">{f.media_type.split(';')[0]}</td>
                <td className="num small">{humanBytes(f.size_bytes)}</td>
                <td className="mono small muted">.haliphron/inputs/{f.file}</td>
                <td className="num">
                  <button
                    className="small"
                    onClick={() => {
                      setError(null)
                      downloadInput(id, f.file, f.name).catch(setError)
                    }}
                  >
                    Download
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </Card>
  )
}

function AttemptsTable({ attempts }: { attempts: Attempt[] }) {
  if (attempts.length === 0) return <Empty>No attempt has been recorded yet.</Empty>
  return (
    <div className="table-wrap">
      <table>
        <thead>
          <tr>
            <th className="num">#</th>
            <th>Phase</th>
            <th>Reason</th>
            <th>Pod</th>
            <th className="num">Cost</th>
            <th className="num">Declared</th>
            <th className="num">Observed</th>
            <th>Started</th>
          </tr>
        </thead>
        <tbody>
          {attempts.map((a) => (
            <tr key={`${a.attempt}-${a.epoch}`}>
              <td className="num">{a.attempt}</td>
              <td className="nowrap">
                {a.phase} <FailureBadge failureClass={a.failure_class} />
              </td>
              <td className="small muted">
                {a.reason}
                {a.message && <div className="faint trunc">{a.message}</div>}
              </td>
              <td className="mono small muted">
                <span className="trunc">{a.pod_name || '—'}</span>
                {a.node_name && <div className="faint trunc">{a.node_name}</div>}
              </td>
              <td className="num nowrap">{money(a.cost_usd)}</td>
              {/* Declared next to observed, because the check the contract
                  asks for is the comparison between them. */}
              <td className="num nowrap">{duration(a.declared_duration_ms)}</td>
              <td className="num nowrap">{duration(a.observed_duration_ms)}</td>
              <td className="small muted">
                <Time at={a.started_at} />
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  )
}

function LogsPane({ id, live }: { id: string; live: boolean }) {
  const logs = useLogs(id, live, true)
  const [follow, setFollow] = useState(true)
  const paneRef = useRef<HTMLPreElement>(null)

  useEffect(() => {
    if (follow && paneRef.current) paneRef.current.scrollTop = paneRef.current.scrollHeight
  }, [logs.data?.text, follow])

  if (logs.isLoading) {
    return (
      <Empty>
        <Spinner />
      </Empty>
    )
  }
  if (logs.error) return <div style={{ padding: 14 }}><ErrorBanner error={logs.error} what="read the log" /></div>
  if (!logs.data?.text) return <Empty>No log chunks have been collected for this run.</Empty>

  return (
    <>
      <div className="spread" style={{ padding: '10px 14px' }}>
        <span className="small faint">
          {logs.data.chunks.length} chunk{logs.data.chunks.length === 1 ? '' : 's'}
          {live && ' · refreshing'}
        </span>
        <div className="inline">
          <label className={follow ? 'check on' : 'check'}>
            <input type="checkbox" checked={follow} onChange={(e) => setFollow(e.target.checked)} />
            Follow
          </label>
          <CopyButton value={logs.data.text} label="Copy log" />
        </div>
      </div>
      <pre className="pane" ref={paneRef}>
        {logs.data.text}
      </pre>
    </>
  )
}

function ResultPane({ id, enabled }: { id: string; enabled: boolean }) {
  const [key, setKey] = useState<string | undefined>(undefined)
  const result = useResult(id, key, enabled)

  if (!enabled) return <Empty>The result appears once the run has finished.</Empty>

  return (
    <>
      <div className="spread" style={{ padding: '10px 14px' }}>
        <div className="inline">
          {/* The only keys the backend will serve. Anything else is refused
              as "not a result of a run", so they are offered rather than typed. */}
          {[
            { value: undefined, label: 'result.md' },
            { value: 'output.json', label: 'output.json' },
            { value: 'completion.json', label: 'completion.json' },
          ].map((choice) => (
            <button
              key={choice.label}
              className={key === choice.value ? 'sm primary' : 'sm ghost'}
              onClick={() => setKey(choice.value)}
            >
              {choice.label}
            </button>
          ))}
        </div>
        {result.data && <CopyButton value={result.data} />}
      </div>
      {result.isLoading && (
        <Empty>
          <Spinner />
        </Empty>
      )}
      {result.error && (
        <div style={{ padding: 14 }}>
          <ErrorBanner error={result.error} what="read the result" />
        </div>
      )}
      {/* Plain text, never HTML: a result is whatever an agent wrote, and
          rendering it as markup would run it. */}
      {result.data !== undefined && <pre className="pane">{result.data}</pre>}
    </>
  )
}

function CancelDialog({ id, onClose }: { id: string; onClose: () => void }) {
  const cancel = useCancelRun(id)
  const [reason, setReason] = useState('')
  return (
    <Dialog
      title="Cancel this run"
      onClose={onClose}
      footer={
        <>
          <button className="ghost" onClick={onClose}>
            Keep running
          </button>
          <button
            className="danger"
            disabled={cancel.isPending}
            onClick={() => cancel.mutate(reason, { onSuccess: onClose })}
          >
            {cancel.isPending ? 'Cancelling…' : 'Cancel run'}
          </button>
        </>
      }
    >
      <ErrorBanner error={cancel.error} what="cancel the run" />
      <p className="small muted" style={{ margin: 0 }}>
        The control plane has no path into a cluster: the instruction is recorded here and
        delivered on the cluster's next heartbeat.
      </p>
      <Field label="Reason" hint="Recorded in the audit log.">
        <input value={reason} onChange={(e) => setReason(e.target.value)} />
      </Field>
    </Dialog>
  )
}

function CancelTreeDialog({ id, tree, onClose }: { id: string; tree: RunTree; onClose: () => void }) {
  const cancel = useCancelRunTree(id)
  const [reason, setReason] = useState('')
  const deferred = tree.deferred_run_ids.length
  return (
    <Dialog
      title="Cancel this run and everything it started"
      onClose={onClose}
      footer={
        <>
          <button className="ghost" onClick={onClose}>
            Keep running
          </button>
          <button
            className="danger"
            disabled={cancel.isPending}
            onClick={() => cancel.mutate(reason, { onSuccess: onClose })}
          >
            {cancel.isPending ? 'Cancelling…' : 'Cancel tree'}
          </button>
        </>
      }
    >
      <ErrorBanner error={cancel.error} what="cancel the run tree" />
      {tree.runs.length > 0 && (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>Stops</th>
                <th>Role</th>
                <th>Status</th>
              </tr>
            </thead>
            <tbody>
              {tree.runs.map((r) => (
                <tr key={r.run_id}>
                  <td className="mono small">{r.run_id === id ? 'this run' : r.run_id}</td>
                  <td>{r.role || <span className="faint">default</span>}</td>
                  <td>
                    <StatusBadge status={r.status} />
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {deferred > 0 && (
        <p className="small" style={{ margin: 0 }}>
          {deferred} deferred run{deferred === 1 ? '' : 's'} will not start.
        </p>
      )}
      {tree.partial && (
        <div className="banner warn" role="status">
          <div className="small">
            Part of this tree is outside your token's roles. It is not listed, and it will keep running.
          </div>
        </div>
      )}
      <p className="small muted" style={{ margin: 0 }}>
        Runs a cluster holds stop after its next heartbeat. What they already pushed stays pushed. None of
        these runs can start another one, including any started since this list was read.
      </p>
      <Field label="Reason" hint="Recorded in the audit log.">
        <input value={reason} onChange={(e) => setReason(e.target.value)} />
      </Field>
    </Dialog>
  )
}

export function RunDetailPage() {
  const { id = '' } = useParams()
  const navigate = useNavigate()
  const run = useRun(id)
  const live = isLive(run.data)
  const attempts = useAttempts(id, live)
  const retry = useRetryRun(id)
  const [tab, setTab] = useState<Tab>('result')
  const [cancelling, setCancelling] = useState(false)
  const tree = useRunTree(id)
  const [cancellingTree, setCancellingTree] = useState(false)
  // Offered when there is more to stop than the run itself, which has a button
  // of its own while it is live.
  const hasTree =
    !!tree.data && (tree.data.runs.some((r) => r.run_id !== id) || tree.data.deferred_run_ids.length > 0)
  const [deleting, setDeleting] = useState(false)

  if (run.isLoading) {
    return (
      <div className="content">
        <Empty>
          <Spinner />
        </Empty>
      </div>
    )
  }
  if (run.error || !run.data) {
    return (
      <div className="content">
        <ErrorBanner error={run.error} what="load the run" />
      </div>
    )
  }

  const data = run.data
  const finished = !!data.finished_at || !live

  return (
    <>
      <header className="topbar">
        <div className="topbar-title">
          <Link to="/runs" className="muted small">
            Runs
          </Link>
          <h1 className="mono" style={{ fontSize: 15 }}>
            {data.run_id}
          </h1>
          <CopyButton value={data.run_id} label="Copy id" />
        </div>
        <div className="topbar-actions">
          {live && <Spinner />}
          {live && (
            <button className="danger" onClick={() => setCancelling(true)}>
              Cancel
            </button>
          )}
          {hasTree && (
            <button className="danger" onClick={() => setCancellingTree(true)}>
              Cancel tree
            </button>
          )}
          {!live && (
            <button onClick={() => retry.mutate()} disabled={retry.isPending}>
              {retry.isPending ? 'Retrying…' : 'Retry'}
            </button>
          )}
          {!live && (
            <button className="danger" onClick={() => setDeleting(true)}>
              Delete
            </button>
          )}
        </div>
      </header>

      <div className="content">
        <ErrorBanner error={retry.error} what="retry the run" />
        <Summary run={data} />
        <LocksAndDeferrals id={id} live={live} />
        {data.repos && data.repos.length > 0 && <ReposCard repos={data.repos} />}
        <InputsCard id={id} />
        <RunTokensCard runId={id} live={live} />

        <Card tight>
          <div className="tabs">
            <button className={tab === 'result' ? 'active' : ''} onClick={() => setTab('result')}>
              Result
            </button>
            <button className={tab === 'logs' ? 'active' : ''} onClick={() => setTab('logs')}>
              Logs
            </button>
            <button className={tab === 'attempts' ? 'active' : ''} onClick={() => setTab('attempts')}>
              Attempts {attempts.data ? `(${attempts.data.length})` : ''}
            </button>
          </div>
          {tab === 'result' && <ResultPane id={id} enabled={finished} />}
          {tab === 'logs' && <LogsPane id={id} live={live} />}
          {tab === 'attempts' && <AttemptsTable attempts={attempts.data ?? []} />}
        </Card>
      </div>

      {cancelling && <CancelDialog id={id} onClose={() => setCancelling(false)} />}
      {cancellingTree && tree.data && (
        <CancelTreeDialog id={id} tree={tree.data} onClose={() => setCancellingTree(false)} />
      )}
      {deleting && (
        <DeleteRunDialog
          runId={id}
          onClose={() => setDeleting(false)}
          onDeleted={() => navigate('/runs', { replace: true })}
        />
      )}
    </>
  )
}
