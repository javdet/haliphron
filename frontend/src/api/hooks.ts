// The query layer. Every server read is a query key here, so that a mutation
// can say precisely what it invalidated instead of refetching the world.

import {
  useInfiniteQuery,
  useMutation,
  useQuery,
  useQueryClient,
  type UseQueryResult,
} from '@tanstack/react-query'
import { fetchArtifact, fetchResult, newIdempotencyKey, request } from './client'
import {
  TERMINAL_STATUSES,
  type AlertDelivery,
  type AlertReceiver,
  type AlertReceiverRequest,
  type AlertReceiverWithToken,
  type AlertSuppression,
  type ApiToken,
  type ApiTokenSecret,
  type CurrentToken,
  type Attempt,
  type RunInput,
  type BootstrapToken,
  type BootstrapTokenSecret,
  type ChatIntegration,
  type ChatPlatform,
  type ChatIntegrationRequest,
  type Cluster,
  type CreateRunRequest,
  type DeferredRun,
  type DeferredState,
  type GitCredential,
  type GitTokenProvider,
  type GitHubApp,
  type PutGitHubApp,
  type Lock,
  type LogPage,
  type MarketplaceInspection,
  type AgentType,
  type ModelCredential,
  type ModelCredentials,
  type AnalyticsSettings,
  type ModelCredentialStats,
  type ModelCredentialType,
  type NamedModelCredential,
  type Role,
  type Run,
  type RoleStats,
  type RunLimits,
  type RepositoryPolicy,
  type RunList,
  type RunRetention,
  type RunTree,
  type RunStats,
  type Schedule,
  type ScheduleRequest,
  type Secret,
  type TokenKind,
  type TokenRetention,
  type TrackerDelivery,
  type TrackerTrigger,
  type TrackerTriggerRequest,
  type TrackerTriggerWithToken,
} from './types'

export interface RunFilter {
  status?: string[]
  role?: string
  agent?: string
  cluster_id?: string
  parent_run_id?: string
  schedule_id?: string
  alert_receiver_id?: string
  tracker_trigger_id?: string
  issue_key?: string
  q?: string
  limit?: number
}

export const keys = {
  runs: (filter: RunFilter) => ['runs', filter] as const,
  run: (id: string) => ['run', id] as const,
  attempts: (id: string) => ['run', id, 'attempts'] as const,
  inputs: (id: string) => ['run', id, 'inputs'] as const,
  tree: (id: string) => ['run', id, 'tree'] as const,
  logs: (id: string) => ['run', id, 'logs'] as const,
  result: (id: string, key?: string) => ['run', id, 'result', key ?? ''] as const,
  roles: () => ['roles'] as const,
  marketplace: (url: string, ref: string) => ['plugin-marketplaces', url, ref] as const,
  schedules: () => ['schedules'] as const,
  schedule: (id: string) => ['schedules', id] as const,
  alertReceivers: () => ['alert-receivers'] as const,
  alertReceiver: (id: string) => ['alert-receivers', id] as const,
  alertDeliveries: (id: string) => ['alert-receivers', id, 'deliveries'] as const,
  alertSuppressions: (id: string) => ['alert-receivers', id, 'suppressions'] as const,
  trackerTriggers: () => ['tracker-triggers'] as const,
  trackerTrigger: (id: string) => ['tracker-triggers', id] as const,
  trackerDeliveries: (id: string) => ['tracker-triggers', id, 'deliveries'] as const,
  clusters: () => ['clusters'] as const,
  runStats: (since: string | null) => ['stats', 'runs', since ?? 'all'] as const,
  bootstrapTokens: () => ['bootstrap-tokens'] as const,
  tokens: (filter?: TokenFilter) => (filter ? (['tokens', filter] as const) : (['tokens'] as const)),
  currentToken: () => ['token'] as const,
  secrets: () => ['secrets'] as const,
  modelCredential: () => ['model-credential'] as const,
  modelCredentials: () => ['model-credentials'] as const,
  modelCredentialStats: (since: string | null) => ['stats', 'model-credentials', since ?? 'all'] as const,
  gitCredential: () => ['git-credential'] as const,
  gitHubApp: () => ['git-credential', 'github-app'] as const,
  runRetention: () => ['run-retention'] as const,
  tokenRetention: () => ['token-retention'] as const,
  roleStats: (since: string | null) => ['stats', 'roles', since ?? 'all'] as const,
  analyticsSettings: () => ['analytics-settings'] as const,
  runLimits: () => ['run-limits'] as const,
  repositoryPolicy: () => ['repository-policy'] as const,
  chatIntegration: (platform: ChatPlatform) => ['integrations', platform] as const,
  locks: (runId?: string) => ['locks', runId ?? ''] as const,
  deferred: (filter: DeferredFilter) => ['deferred-runs', filter] as const,
}

export interface DeferredFilter {
  state?: DeferredState
  parent_run_id?: string
  run_id?: string
}

/** How often a run that has not finished is re-read. */
const LIVE_MS = 4000

export function isLive(run: Run | undefined): boolean {
  return !!run && !TERMINAL_STATUSES.has(run.status)
}

// ---------------------------------------------------------------------------
// runs
// ---------------------------------------------------------------------------

export function useRuns(filter: RunFilter) {
  const limit = filter.limit ?? 50
  return useInfiniteQuery({
    queryKey: keys.runs(filter),
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam, signal }) =>
      request<RunList>('/runs', {
        signal,
        query: { ...filter, limit, before: pageParam },
      }),
    // The backend omits next_before on a short page, which is how a listing
    // says it has reached the end.
    getNextPageParam: (last) => last.next_before,
    // A run list is a dashboard: it is stale the moment it is drawn.
    refetchInterval: LIVE_MS,
  })
}

export function useRun(id: string): UseQueryResult<Run> {
  return useQuery({
    queryKey: keys.run(id),
    queryFn: ({ signal }) => request<Run>(`/runs/${encodeURIComponent(id)}`, { signal }),
    // Polling stops the moment the run is terminal: a finished run does not
    // change, and a tab left open on one should not keep a cluster's worth of
    // operators' browsers talking to the control plane.
    refetchInterval: (query) => (isLive(query.state.data) ? LIVE_MS : false),
  })
}

export function useAttempts(id: string, live: boolean) {
  return useQuery({
    queryKey: keys.attempts(id),
    queryFn: ({ signal }) =>
      request<{ attempts: Attempt[] }>(`/runs/${encodeURIComponent(id)}/attempts`, { signal }).then(
        (r) => r.attempts,
      ),
    refetchInterval: live ? LIVE_MS : false,
  })
}

/** The files sent with a run. They never change once the run exists. */
export function useInputs(id: string) {
  return useQuery({
    queryKey: keys.inputs(id),
    queryFn: ({ signal }) =>
      request<{ inputs: RunInput[] }>(`/runs/${encodeURIComponent(id)}/inputs`, { signal }).then(
        (r) => r.inputs,
      ),
    staleTime: Infinity,
  })
}

/**
 * A run's log, assembled from its chunks.
 *
 * The listing is paged and the bytes live behind a second request per chunk,
 * so this fetches the page and then the chunks it names. There is no streaming
 * endpoint; while the run is live the whole thing is re-read on a timer, which
 * is honest about what the API offers.
 */
export function useLogs(id: string, live: boolean, enabled: boolean) {
  return useQuery({
    queryKey: keys.logs(id),
    enabled,
    queryFn: async ({ signal }) => {
      const page = await request<LogPage>(`/runs/${encodeURIComponent(id)}/logs`, {
        signal,
        query: { limit: 200 },
      })
      const bodies = await Promise.all(
        page.chunks.map((chunk) =>
          fetchArtifact(chunk.url, signal).catch(
            (err: unknown) => `\n[chunk ${chunk.key} could not be read: ${String(err)}]\n`,
          ),
        ),
      )
      return { chunks: page.chunks, text: bodies.join('') }
    },
    refetchInterval: live ? LIVE_MS : false,
  })
}

export function useResult(id: string, key: string | undefined, enabled: boolean) {
  return useQuery({
    queryKey: keys.result(id, key),
    enabled,
    queryFn: ({ signal }) => fetchResult(id, key, signal),
    retry: false,
  })
}

export function useCreateRun() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (body: CreateRunRequest) =>
      request<Run>('/runs', { method: 'POST', body, idempotencyKey: newIdempotencyKey() }),
    onSuccess: (run) => {
      qc.setQueryData(keys.run(run.run_id), run)
      void qc.invalidateQueries({ queryKey: ['runs'] })
    },
  })
}

export function useCancelRun(id: string) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (reason: string) =>
      request<Run>(`/runs/${encodeURIComponent(id)}/cancel`, {
        method: 'POST',
        body: { reason },
      }),
    onSuccess: (run) => {
      qc.setQueryData(keys.run(id), run)
      void qc.invalidateQueries({ queryKey: ['runs'] })
    },
  })
}

/**
 * What is still going in a run's tree. Polled whatever the run's own state: a
 * run that ended may have children that go on for hours, and starting more.
 */
export function useRunTree(id: string) {
  return useQuery({
    queryKey: keys.tree(id),
    queryFn: ({ signal }) => request<RunTree>(`/runs/${encodeURIComponent(id)}/tree`, { signal }),
    refetchInterval: LOCKS_MS,
  })
}

export function useCancelRunTree(id: string) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (reason: string) =>
      request<RunTree>(`/runs/${encodeURIComponent(id)}/cancel-tree`, {
        method: 'POST',
        body: { reason },
      }),
    onSuccess: () => {
      // Any run may have been in the tree, so every run is read again.
      void qc.invalidateQueries({ queryKey: ['run'] })
      void qc.invalidateQueries({ queryKey: ['runs'] })
      void qc.invalidateQueries({ queryKey: ['deferred-runs'] })
    },
  })
}

export function useRetryRun(id: string) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: () => request<Run>(`/runs/${encodeURIComponent(id)}/retry`, { method: 'POST' }),
    onSuccess: (run) => {
      qc.setQueryData(keys.run(id), run)
      void qc.invalidateQueries({ queryKey: keys.attempts(id) })
      void qc.invalidateQueries({ queryKey: ['runs'] })
    },
  })
}

/**
 * Deletes a run that has ended. Only the list is invalidated: the run's own
 * query may still be mounted on the page that asked, and refetching it now
 * would draw a 404 in the moment before that page navigates away.
 */
export function useDeleteRun() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => request<void>(`/runs/${encodeURIComponent(id)}`, { method: 'DELETE' }),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ['runs'] })
      // The run's own tokens are deleted with it.
      void qc.invalidateQueries({ queryKey: keys.tokens() })
    },
  })
}

// ---------------------------------------------------------------------------
// schedules
// ---------------------------------------------------------------------------

/**
 * Re-read on a timer like the run list: next_run_at and the last outcome move
 * on their own, and a schedule page left open should show the fire happen.
 */
const SCHEDULE_MS = 15000

export function useSchedules() {
  return useQuery({
    queryKey: keys.schedules(),
    queryFn: ({ signal }) =>
      request<{ schedules: Schedule[] }>('/schedules', { signal }).then((r) => r.schedules),
    refetchInterval: SCHEDULE_MS,
  })
}

export function useSchedule(id: string) {
  return useQuery({
    queryKey: keys.schedule(id),
    queryFn: ({ signal }) => request<Schedule>(`/schedules/${encodeURIComponent(id)}`, { signal }),
    refetchInterval: SCHEDULE_MS,
  })
}

export function useCreateSchedule() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (body: ScheduleRequest) => request<Schedule>('/schedules', { method: 'POST', body }),
    onSuccess: () => void qc.invalidateQueries({ queryKey: keys.schedules() }),
  })
}

/** A partial edit: what is sent changes, what is left out stays. */
export function useUpdateSchedule() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ id, patch }: { id: string; patch: Partial<ScheduleRequest> }) =>
      request<Schedule>(`/schedules/${encodeURIComponent(id)}`, { method: 'PATCH', body: patch }),
    onSuccess: (saved) => {
      qc.setQueryData(keys.schedule(saved.id), saved)
      void qc.invalidateQueries({ queryKey: keys.schedules() })
    },
  })
}

export function useDeleteSchedule() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (id: string) =>
      request<void>(`/schedules/${encodeURIComponent(id)}`, { method: 'DELETE' }),
    // The list only: the schedule's own page may still be mounted, and
    // refetching it would draw a 404 in the moment before it navigates away.
    onSuccess: () => void qc.invalidateQueries({ queryKey: keys.schedules(), exact: true }),
  })
}

/** "Run now": the template admitted at once, outside the cron and the policy. */
export function useTriggerSchedule() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (id: string) =>
      request<Run>(`/schedules/${encodeURIComponent(id)}/run`, {
        method: 'POST',
        idempotencyKey: newIdempotencyKey(),
      }),
    onSuccess: (run) => {
      qc.setQueryData(keys.run(run.run_id), run)
      void qc.invalidateQueries({ queryKey: ['runs'] })
    },
  })
}

// ---------------------------------------------------------------------------
// tracker triggers
// ---------------------------------------------------------------------------

/** Re-read like schedules: events arrive while nobody is looking. */
const TRACKER_MS = 15000

export function useTrackerTriggers() {
  return useQuery({
    queryKey: keys.trackerTriggers(),
    queryFn: ({ signal }) =>
      request<{ tracker_triggers: TrackerTrigger[] }>('/tracker-triggers', { signal }).then((r) => r.tracker_triggers),
    refetchInterval: TRACKER_MS,
  })
}

export function useTrackerTrigger(id: string) {
  return useQuery({
    queryKey: keys.trackerTrigger(id),
    queryFn: ({ signal }) => request<TrackerTrigger>(`/tracker-triggers/${encodeURIComponent(id)}`, { signal }),
    refetchInterval: TRACKER_MS,
  })
}

export function useTrackerDeliveries(id: string) {
  return useQuery({
    queryKey: keys.trackerDeliveries(id),
    queryFn: ({ signal }) =>
      request<{ deliveries: TrackerDelivery[] }>(`/tracker-triggers/${encodeURIComponent(id)}/deliveries`, {
        signal,
        query: { limit: 100 },
      }).then((r) => r.deliveries),
    refetchInterval: TRACKER_MS,
  })
}

export function useCreateTrackerTrigger() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (body: TrackerTriggerRequest) =>
      request<TrackerTriggerWithToken>('/tracker-triggers', { method: 'POST', body }),
    onSuccess: () => void qc.invalidateQueries({ queryKey: keys.trackerTriggers(), exact: true }),
  })
}

/** A partial edit: what is sent changes, what is left out stays. */
export function useUpdateTrackerTrigger() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ id, patch }: { id: string; patch: Partial<TrackerTriggerRequest> }) =>
      request<TrackerTrigger>(`/tracker-triggers/${encodeURIComponent(id)}`, { method: 'PATCH', body: patch }),
    onSuccess: (saved) => {
      qc.setQueryData(keys.trackerTrigger(saved.id), saved)
      void qc.invalidateQueries({ queryKey: keys.trackerTriggers(), exact: true })
    },
  })
}

export function useDeleteTrackerTrigger() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => request<void>(`/tracker-triggers/${encodeURIComponent(id)}`, { method: 'DELETE' }),
    // The list only, for the reason useDeleteSchedule gives.
    onSuccess: () => void qc.invalidateQueries({ queryKey: keys.trackerTriggers(), exact: true }),
  })
}

export function useRotateTrackerTriggerToken() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (id: string) =>
      request<TrackerTriggerWithToken>(`/tracker-triggers/${encodeURIComponent(id)}/rotate-token`, { method: 'POST' }),
    onSuccess: (saved) => void qc.invalidateQueries({ queryKey: keys.trackerTrigger(saved.id), exact: true }),
  })
}

// ---------------------------------------------------------------------------
// alert receivers
// ---------------------------------------------------------------------------

/** Re-read like schedules: deliveries arrive while nobody is looking. */
const ALERT_MS = 15000

export function useAlertReceivers() {
  return useQuery({
    queryKey: keys.alertReceivers(),
    queryFn: ({ signal }) =>
      request<{ alert_receivers: AlertReceiver[] }>('/alert-receivers', { signal }).then((r) => r.alert_receivers),
    refetchInterval: ALERT_MS,
  })
}

export function useAlertReceiver(id: string) {
  return useQuery({
    queryKey: keys.alertReceiver(id),
    queryFn: ({ signal }) => request<AlertReceiver>(`/alert-receivers/${encodeURIComponent(id)}`, { signal }),
    refetchInterval: ALERT_MS,
  })
}

export function useAlertDeliveries(id: string) {
  return useQuery({
    queryKey: keys.alertDeliveries(id),
    queryFn: ({ signal }) =>
      request<{ deliveries: AlertDelivery[] }>(`/alert-receivers/${encodeURIComponent(id)}/deliveries`, {
        signal,
        query: { limit: 100 },
      }).then((r) => r.deliveries),
    refetchInterval: ALERT_MS,
  })
}

export function useAlertSuppressions(id: string) {
  return useQuery({
    queryKey: keys.alertSuppressions(id),
    queryFn: ({ signal }) =>
      request<{ suppressions: AlertSuppression[] }>(`/alert-receivers/${encodeURIComponent(id)}/suppressions`, {
        signal,
      }).then((r) => r.suppressions),
    refetchInterval: ALERT_MS,
  })
}

export function useCreateAlertReceiver() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (body: AlertReceiverRequest) =>
      request<AlertReceiverWithToken>('/alert-receivers', { method: 'POST', body }),
    onSuccess: () => void qc.invalidateQueries({ queryKey: keys.alertReceivers(), exact: true }),
  })
}

/** A partial edit: what is sent changes, what is left out stays. */
export function useUpdateAlertReceiver() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ id, patch }: { id: string; patch: Partial<AlertReceiverRequest> }) =>
      request<AlertReceiver>(`/alert-receivers/${encodeURIComponent(id)}`, { method: 'PATCH', body: patch }),
    onSuccess: (saved) => {
      qc.setQueryData(keys.alertReceiver(saved.id), saved)
      void qc.invalidateQueries({ queryKey: keys.alertReceivers(), exact: true })
    },
  })
}

export function useDeleteAlertReceiver() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => request<void>(`/alert-receivers/${encodeURIComponent(id)}`, { method: 'DELETE' }),
    // The list only, for the reason useDeleteSchedule gives.
    onSuccess: () => void qc.invalidateQueries({ queryKey: keys.alertReceivers(), exact: true }),
  })
}

export function useRotateAlertReceiverToken() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (id: string) =>
      request<AlertReceiverWithToken>(`/alert-receivers/${encodeURIComponent(id)}/rotate-token`, { method: 'POST' }),
    onSuccess: (saved) => void qc.invalidateQueries({ queryKey: keys.alertReceiver(saved.id), exact: true }),
  })
}

/** Lifts one suppression, or every live one when no fingerprint is given. */
export function useClearAlertSuppressions(id: string) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (fingerprint?: string) =>
      request<{ cleared: number }>(
        `/alert-receivers/${encodeURIComponent(id)}/suppressions` +
          (fingerprint ? `/${encodeURIComponent(fingerprint)}` : ''),
        { method: 'DELETE' },
      ),
    onSuccess: () => void qc.invalidateQueries({ queryKey: keys.alertSuppressions(id) }),
  })
}

// ---------------------------------------------------------------------------
// locks and deferred runs
// ---------------------------------------------------------------------------

/** Locks come and go with runs; a page left open should follow them. */
const LOCKS_MS = 5000

export function useLocks(runId?: string, enabled = true) {
  return useQuery({
    enabled,
    queryKey: keys.locks(runId),
    queryFn: ({ signal }) =>
      request<{ locks: Lock[] }>(runId ? `/locks?run_id=${encodeURIComponent(runId)}` : '/locks', {
        signal,
      }).then((r) => r.locks),
    refetchInterval: LOCKS_MS,
  })
}

/** The operator's force-release. Admin only; an agent never reaches it. */
export function useForceReleaseLock() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (id: string) => request<void>(`/locks/${encodeURIComponent(id)}`, { method: 'DELETE' }),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ['locks'] })
      void qc.invalidateQueries({ queryKey: ['deferred-runs'] })
    },
  })
}

export function useDeferredRuns(filter: DeferredFilter = {}) {
  const params = new URLSearchParams()
  if (filter.state) params.set('state', filter.state)
  if (filter.parent_run_id) params.set('parent_run_id', filter.parent_run_id)
  if (filter.run_id) params.set('run_id', filter.run_id)
  const qs = params.toString()
  return useQuery({
    queryKey: keys.deferred(filter),
    queryFn: ({ signal }) =>
      request<{ deferred_runs: DeferredRun[] }>(`/deferred-runs${qs ? `?${qs}` : ''}`, { signal }).then(
        (r) => r.deferred_runs,
      ),
    refetchInterval: LOCKS_MS,
  })
}

export function useCancelDeferred() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (id: string) =>
      request<DeferredRun>(`/deferred-runs/${encodeURIComponent(id)}/cancel`, { method: 'POST' }),
    onSuccess: () => void qc.invalidateQueries({ queryKey: ['deferred-runs'] }),
  })
}

// ---------------------------------------------------------------------------
// roles
// ---------------------------------------------------------------------------

export function useRoles() {
  return useQuery({
    queryKey: keys.roles(),
    queryFn: ({ signal }) =>
      request<{ roles: Role[] }>('/roles', { signal }).then((r) => r.roles),
  })
}

export function usePutRole() {
  const qc = useQueryClient()
  return useMutation({
    // The whole spec every time: the endpoint is a PUT because a role is
    // edited as one document.
    mutationFn: ({ name, spec }: { name: string; spec: unknown }) =>
      request<Role>(`/roles/${encodeURIComponent(name)}`, { method: 'PUT', body: spec }),
    onSuccess: () => void qc.invalidateQueries({ queryKey: keys.roles() }),
  })
}

export function useDeleteRole() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (name: string) =>
      request<void>(`/roles/${encodeURIComponent(name)}`, { method: 'DELETE' }),
    onSuccess: () => void qc.invalidateQueries({ queryKey: keys.roles() }),
  })
}

// ---------------------------------------------------------------------------
// clusters
// ---------------------------------------------------------------------------

export function useClusters() {
  return useQuery({
    queryKey: keys.clusters(),
    queryFn: ({ signal }) =>
      request<{ clusters: Cluster[] }>('/clusters', { signal }).then((r) => r.clusters),
    refetchInterval: 15000,
  })
}

/** Run counts per cluster and status, created since a moment (or ever, given null). */
export function useRunStats(since: string | null) {
  return useQuery({
    queryKey: keys.runStats(since),
    queryFn: ({ signal }) =>
      request<RunStats>('/stats/runs', { signal, query: since ? { since } : undefined }),
    refetchInterval: 15000,
  })
}

/** Runs and spend per model key. */
export function useModelCredentialStats(since: string | null) {
  return useQuery({
    queryKey: keys.modelCredentialStats(since),
    queryFn: ({ signal }) =>
      request<ModelCredentialStats>('/stats/model-credentials', { signal, query: since ? { since } : undefined }),
    refetchInterval: 15000,
  })
}

/** Runs and spend per role, including runs already deleted by retention. */
export function useRoleStats(since: string | null) {
  return useQuery({
    queryKey: keys.roleStats(since),
    queryFn: ({ signal }) =>
      request<RoleStats>('/stats/roles', { signal, query: since ? { since } : undefined }),
    refetchInterval: 15000,
  })
}

export function useRevokeCluster() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ id, reason }: { id: string; reason: string }) =>
      request<void>(`/clusters/${encodeURIComponent(id)}/revoke`, {
        method: 'POST',
        body: { reason },
      }),
    onSuccess: () => void qc.invalidateQueries({ queryKey: keys.clusters() }),
  })
}

/** Names the cluster whose AgentRole manifests write roles, or stops it. */
export function useSetRoleSource() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ id, on }: { id: string; on: boolean }) =>
      request<void>(`/clusters/${encodeURIComponent(id)}`, { method: 'PATCH', body: { role_source: on } }),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: keys.clusters() })
      void qc.invalidateQueries({ queryKey: keys.roles() })
    },
  })
}

export function useDeleteCluster() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (id: string) =>
      request<void>(`/clusters/${encodeURIComponent(id)}`, { method: 'DELETE' }),
    onSuccess: () => void qc.invalidateQueries({ queryKey: keys.clusters() }),
  })
}

export function useBootstrapTokens() {
  return useQuery({
    queryKey: keys.bootstrapTokens(),
    queryFn: ({ signal }) =>
      request<{ bootstrap_tokens: BootstrapToken[] }>('/clusters/bootstrap-tokens', {
        signal,
      }).then((r) => r.bootstrap_tokens),
  })
}

export function useCreateBootstrapToken() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (body: { name: string; ttl_seconds?: number; max_uses?: number }) =>
      request<BootstrapTokenSecret>('/clusters/bootstrap-tokens', { method: 'POST', body }),
    onSuccess: () => void qc.invalidateQueries({ queryKey: keys.bootstrapTokens() }),
  })
}

// ---------------------------------------------------------------------------
// tokens and secrets
// ---------------------------------------------------------------------------

/**
 * Narrows the token list. Each kind is shown where it belongs: the tokens
 * minted by hand in the settings, a run's own token on the run.
 */
export interface TokenFilter {
  kind?: TokenKind[]
  run_id?: string
}

/** Admin only; `enabled` lets a page that is not about tokens skip the call. */
export function useTokens(filter: TokenFilter, enabled = true) {
  return useQuery({
    queryKey: keys.tokens(filter),
    queryFn: ({ signal }) =>
      request<{ tokens: ApiToken[] }>('/tokens', {
        signal,
        query: { kind: filter.kind, run_id: filter.run_id },
      }).then((r) => r.tokens),
    enabled,
  })
}

export function useCreateToken() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (body: {
      name: string
      scopes: string[]
      subject?: string
      ttl_seconds?: number
      allowed_roles?: string[]
    }) => request<ApiTokenSecret>('/tokens', { method: 'POST', body }),
    onSuccess: () => void qc.invalidateQueries({ queryKey: keys.tokens() }),
  })
}

/** Replaces a token's role limit; null lifts it. Admin only. */
export function useSetTokenRoles() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ id, roles }: { id: string; roles: string[] | null }) =>
      request<ApiToken>(`/tokens/${encodeURIComponent(id)}`, {
        method: 'PATCH',
        body: { allowed_roles: roles },
      }),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: keys.tokens() })
      // The browser may hold the very token whose limit changed.
      void qc.invalidateQueries({ queryKey: keys.currentToken() })
    },
  })
}

/**
 * The token this browser signed in with: its scopes and its role limit. Read
 * once a session; a limit changed meanwhile shows on the next reload, and the
 * backend applies it from the next request whatever this says.
 */
export function useCurrentToken() {
  return useQuery({
    queryKey: keys.currentToken(),
    queryFn: ({ signal }) => request<CurrentToken>('/token', { signal }),
    staleTime: Infinity,
    retry: false,
  })
}

export function useRevokeToken() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (id: string) =>
      request<void>(`/tokens/${encodeURIComponent(id)}`, { method: 'DELETE' }),
    onSuccess: () => void qc.invalidateQueries({ queryKey: keys.tokens() }),
  })
}

/** Deletes the row of a token that has already been revoked or has expired. */
export function useRemoveToken() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (id: string) =>
      request<void>(`/tokens/${encodeURIComponent(id)}/remove`, { method: 'POST' }),
    onSuccess: () => void qc.invalidateQueries({ queryKey: keys.tokens() }),
  })
}

/**
 * Reads a marketplace's manifest, for the role form. Keyed by source and ref, so
 * the same repository typed into two rows, or reopened, is read once.
 *
 * Not retried: an unreadable catalogue is an answer (`found: false`), and a
 * refusal — a 422 for a source still being typed, a 403 for a reader — will not
 * change by asking again.
 */
export function useMarketplaceInspection(url: string, ref: string, enabled: boolean) {
  return useQuery({
    queryKey: keys.marketplace(url, ref),
    queryFn: ({ signal }) =>
      request<MarketplaceInspection>('/plugin-marketplaces/inspect', {
        method: 'POST',
        body: ref ? { url, ref } : { url },
        signal,
      }),
    enabled: enabled && !!url,
    staleTime: 5 * 60_000,
    retry: false,
  })
}

export function useSecrets() {
  return useQuery({
    queryKey: keys.secrets(),
    queryFn: ({ signal }) =>
      request<{ secrets: Secret[] }>('/secrets', { signal }).then((r) => r.secrets),
  })
}

export function usePutSecret() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ name, value, ref }: { name: string; value?: string; ref?: string }) =>
      request<Secret>(`/secrets/${encodeURIComponent(name)}`, {
        method: 'PUT',
        body: value ? { value } : { ref },
      }),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: keys.secrets() })
      // The generic dialog can write the model credential's or a git token's row too.
      void qc.invalidateQueries({ queryKey: keys.modelCredential() })
      void qc.invalidateQueries({ queryKey: keys.modelCredentials() })
      void qc.invalidateQueries({ queryKey: keys.gitCredential() })
    },
  })
}

/**
 * The one secret every run needs. Read on every page, because without it
 * every run fails in the pod and nothing else in the UI would say why.
 */
export function useModelCredential() {
  return useQuery({
    queryKey: keys.modelCredential(),
    queryFn: ({ signal }) => request<ModelCredential>('/model-credential', { signal }),
    staleTime: 60_000,
  })
}

/** Every named model key, and each agent's default. */
export function useModelCredentials() {
  return useQuery({
    queryKey: keys.modelCredentials(),
    queryFn: ({ signal }) => request<ModelCredentials>('/model-credentials', { signal }),
    staleTime: 60_000,
  })
}

/** Everything a change to the keys can change. */
function invalidateModelCredentials(qc: ReturnType<typeof useQueryClient>) {
  void qc.invalidateQueries({ queryKey: keys.modelCredentials() })
  void qc.invalidateQueries({ queryKey: keys.modelCredential() })
  void qc.invalidateQueries({ queryKey: keys.secrets() })
}

export interface PutNamedModelCredential {
  name: string
  agents: AgentType[]
  description?: string
  /** Leave value and ref out to change only the agents and the description. */
  type?: ModelCredentialType
  value?: string
  ref?: string
  base_url?: string
}

export function usePutNamedModelCredential() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ name, ...body }: PutNamedModelCredential) =>
      request<NamedModelCredential>(`/model-credentials/${encodeURIComponent(name)}`, { method: 'PUT', body }),
    onSuccess: () => invalidateModelCredentials(qc),
  })
}

export function useDeleteModelCredential() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (name: string) =>
      request<void>(`/model-credentials/${encodeURIComponent(name)}`, { method: 'DELETE' }),
    onSuccess: () => invalidateModelCredentials(qc),
  })
}

/** Sets an agent's default key, or clears it when credential is null. */
export function useSetModelCredentialDefault() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ agent, credential }: { agent: AgentType; credential: string | null }) =>
      request<void>(`/model-credential-defaults/${encodeURIComponent(agent)}`, {
        method: credential ? 'PUT' : 'DELETE',
        ...(credential ? { body: { credential } } : {}),
      }),
    onSuccess: () => invalidateModelCredentials(qc),
  })
}

export function useGitCredential() {
  return useQuery({
    queryKey: keys.gitCredential(),
    queryFn: ({ signal }) => request<GitCredential>('/git-credential', { signal }),
    staleTime: 60_000,
  })
}

export function usePutGitCredential() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ provider, value }: { provider?: GitTokenProvider; value: string }) =>
      request<GitCredential>('/git-credential', {
        method: 'PUT',
        body: provider ? { provider, value } : { value },
      }),
    onSuccess: (cred) => {
      qc.setQueryData(keys.gitCredential(), cred)
      void qc.invalidateQueries({ queryKey: keys.secrets() })
    },
  })
}

export function useGitHubApp() {
  return useQuery({
    queryKey: keys.gitHubApp(),
    queryFn: ({ signal }) => request<GitHubApp>('/git-credential/github-app', { signal }),
    staleTime: 60_000,
  })
}

/**
 * Saves the GitHub App. The body carries the private key, so the mutation is
 * dropped from the cache as soon as the dialog that owns it is gone (gcTime 0):
 * the key lives in the form and nowhere after it. The answer never has the key.
 */
export function usePutGitHubApp() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (body: PutGitHubApp) =>
      request<GitHubApp>('/git-credential/github-app', { method: 'PUT', body }),
    gcTime: 0,
    onSuccess: (app) => {
      qc.setQueryData(keys.gitHubApp(), app)
      void qc.invalidateQueries({ queryKey: keys.gitCredential(), exact: true })
      void qc.invalidateQueries({ queryKey: keys.secrets() })
    },
  })
}

export function useDeleteGitHubApp() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: () => request<void>('/git-credential/github-app', { method: 'DELETE' }),
    onSuccess: () => {
      qc.setQueryData<GitHubApp>(keys.gitHubApp(), { configured: false })
      void qc.invalidateQueries({ queryKey: keys.gitCredential() })
      void qc.invalidateQueries({ queryKey: keys.secrets() })
    },
  })
}

// ---------------------------------------------------------------------------
// retention
// ---------------------------------------------------------------------------

export function useRunRetention() {
  return useQuery({
    queryKey: keys.runRetention(),
    queryFn: ({ signal }) => request<RunRetention>('/run-retention', { signal }),
  })
}

export function usePutRunRetention() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (failed_retention_seconds: number) =>
      request<RunRetention>('/run-retention', { method: 'PUT', body: { failed_retention_seconds } }),
    onSuccess: (saved) => qc.setQueryData(keys.runRetention(), saved),
  })
}

export function useTokenRetention() {
  return useQuery({
    queryKey: keys.tokenRetention(),
    queryFn: ({ signal }) => request<TokenRetention>('/token-retention', { signal }),
  })
}

export function usePutTokenRetention() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (run_token_retention_seconds: number) =>
      request<TokenRetention>('/token-retention', {
        method: 'PUT',
        body: { run_token_retention_seconds },
      }),
    onSuccess: (saved) => qc.setQueryData(keys.tokenRetention(), saved),
  })
}

// ---------------------------------------------------------------------------
// analytics settings
// ---------------------------------------------------------------------------

export function useAnalyticsSettings() {
  return useQuery({
    queryKey: keys.analyticsSettings(),
    queryFn: ({ signal }) => request<AnalyticsSettings>('/analytics-settings', { signal }),
  })
}

export function usePutAnalyticsSettings() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (body: { retention_seconds: number; max_bytes: number }) =>
      request<AnalyticsSettings>('/analytics-settings', { method: 'PUT', body }),
    onSuccess: (saved) => qc.setQueryData(keys.analyticsSettings(), saved),
  })
}

// ---------------------------------------------------------------------------
// run limits
// ---------------------------------------------------------------------------

export function useRunLimits() {
  return useQuery({
    queryKey: keys.runLimits(),
    queryFn: ({ signal }) => request<RunLimits>('/run-limits', { signal }),
  })
}

export function usePutRunLimits() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (max_repos_per_run: number) =>
      request<RunLimits>('/run-limits', { method: 'PUT', body: { max_repos_per_run } }),
    onSuccess: (saved) => qc.setQueryData(keys.runLimits(), saved),
  })
}

// ---------------------------------------------------------------------------
// repository policy
// ---------------------------------------------------------------------------

/** Admin only: a token without admin is answered 403, so ask only with one. */
export function useRepositoryPolicy(enabled = true) {
  return useQuery({
    queryKey: keys.repositoryPolicy(),
    queryFn: ({ signal }) => request<RepositoryPolicy>('/repository-policy', { signal }),
    enabled,
  })
}

export function usePutRepositoryPolicy() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (body: { enabled: boolean; allowed: string[] }) =>
      request<RepositoryPolicy>('/repository-policy', { method: 'PUT', body }),
    onSuccess: (saved) => qc.setQueryData(keys.repositoryPolicy(), saved),
  })
}

// ---------------------------------------------------------------------------
// integrations
// ---------------------------------------------------------------------------

export function useChatIntegration(platform: ChatPlatform) {
  return useQuery({
    queryKey: keys.chatIntegration(platform),
    queryFn: ({ signal }) => request<ChatIntegration>(`/integrations/${platform}`, { signal }),
  })
}

export function usePutChatIntegration(platform: ChatPlatform) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (body: ChatIntegrationRequest) =>
      request<ChatIntegration>(`/integrations/${platform}`, { method: 'PUT', body }),
    onSuccess: (saved) => {
      qc.setQueryData(keys.chatIntegration(platform), saved)
      // The tokens are rows on the Secrets page.
      void qc.invalidateQueries({ queryKey: keys.secrets() })
    },
  })
}
