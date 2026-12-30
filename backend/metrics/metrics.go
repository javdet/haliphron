// Package metrics is the backend's Prometheus endpoint, served on the health
// listener at /metrics.
//
// Every series about runs and clusters is read from the database at scrape
// time, not counted in process. Replicas share the work, split installs serve
// different listeners from different Deployments, and a counter in memory
// would hold only the share its own process saw and lose it on restart. The
// consequence is that every replica reports the same values: aggregate with
// max without(instance, pod), never sum.
//
// A scrape costs a handful of aggregate queries, so the result is cached for a
// short while: several replicas each scraped every thirty seconds must not
// become load on the database the runs themselves depend on. A query that fails
// does not fail the scrape; haliphron_stats_up says the numbers are missing.
package metrics

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/automagicops/haliphron/backend/app"
	"github.com/automagicops/haliphron/backend/store"
)

// Bounds, in seconds. Runs last minutes to hours; queue waits are seconds when
// a cluster has room and minutes to an hour when it does not.
var (
	DurationBounds  = []float64{30, 60, 120, 300, 600, 1200, 1800, 3600, 7200, 14400}
	QueueWaitBounds = []float64{1, 5, 15, 30, 60, 120, 300, 900, 3600}
)

// ClusterStatuses is the cluster_status domain, so that the status gauge has a
// zero for every state a cluster is not in and an alert can match on == 1.
var ClusterStatuses = []string{"Registering", "Active", "Unreachable", "Revoked"}

const (
	cacheFor     = 15 * time.Second
	queryTimeout = 5 * time.Second
)

var (
	descRuns = prometheus.NewDesc("haliphron_runs",
		"Runs in the store, by cluster and reported status. A gauge: deleting a run lowers it.",
		[]string{"cluster", "status"}, nil)
	descDuration = prometheus.NewDesc("haliphron_run_duration_seconds",
		"How long finished runs ran, from first Running to terminal, by cluster.",
		[]string{"cluster"}, nil)
	descQueueWait = prometheus.NewDesc("haliphron_run_queue_wait_seconds",
		"How long started runs waited from queued to Running, by cluster.",
		[]string{"cluster"}, nil)
	descActive = prometheus.NewDesc("haliphron_cluster_active_runs",
		"Runs the backend believes are on the cluster (Leased through Running, and Unknown).",
		[]string{"cluster"}, nil)
	descCapacity = prometheus.NewDesc("haliphron_cluster_capacity_slots",
		"Agent slots the cluster last reported.", []string{"cluster"}, nil)
	descFree = prometheus.NewDesc("haliphron_cluster_free_slots",
		"Free agent slots the cluster last reported.", []string{"cluster"}, nil)
	descHeartbeat = prometheus.NewDesc("haliphron_cluster_last_heartbeat_timestamp_seconds",
		"When the cluster's controller last heartbeated, as a Unix time.", []string{"cluster"}, nil)
	descClusterStatus = prometheus.NewDesc("haliphron_cluster_status",
		"1 for the status the cluster is in, 0 for the others.", []string{"cluster", "status"}, nil)
	descNotePartitions = prometheus.NewDesc("haliphron_note_partitions",
		"Day partitions of the run notes table. Steady at about the note retention in days plus four; "+
			"more means expired partitions are not being dropped.", nil, nil)
	descNoteBytes = prometheus.NewDesc("haliphron_note_bytes",
		"Disk taken by the run notes table: heap, TOAST and index of every partition.", nil, nil)
	descNotes = prometheus.NewDesc("haliphron_notes",
		"Run notes stored, expired ones included until their partition is dropped.", nil, nil)
	descAuditPartitions = prometheus.NewDesc("haliphron_audit_log_partitions",
		"Partitions of the audit log: one per month, plus the one the migration made of the table as it was. "+
			"With HALIPHRON_AUDIT_RETENTION set it is steady; growing past the retention in months plus three "+
			"means expired months are not being dropped.", nil, nil)
	descAuditBytes = prometheus.NewDesc("haliphron_audit_log_bytes",
		"Disk taken by the audit log: heap, TOAST and indexes of every partition.", nil, nil)
	descAlertReceivers = prometheus.NewDesc("haliphron_alert_receivers",
		"Alertmanager receivers configured, by whether they are enabled.", []string{"enabled"}, nil)
	descAlertSuppressions = prometheus.NewDesc("haliphron_alert_suppressions",
		"Alerts currently suppressed because a run started for them within their receiver's throttle window.",
		nil, nil)
	descAlertDeliveries = prometheus.NewDesc("haliphron_alert_deliveries_24h",
		"Alertmanager notifications received in the last 24 hours, by receiver and outcome.",
		[]string{"receiver", "outcome"}, nil)
	descTrackerTriggers = prometheus.NewDesc("haliphron_tracker_triggers",
		"Issue tracker triggers configured, by whether they are enabled.", []string{"enabled"}, nil)
	descTrackerDeliveries = prometheus.NewDesc("haliphron_tracker_deliveries_24h",
		"Issue tracker events received in the last 24 hours, by trigger and outcome.",
		[]string{"trigger", "outcome"}, nil)
	descChatAlertThreads = prometheus.NewDesc("haliphron_chat_alert_threads_24h",
		"Alert runs of the last 24 hours that owe a reply in a team-chat channel, by platform and by whether "+
			"the alert's post was found (found), the search gave up and the answer went out as a new post "+
			"(not_found), or the search is still running (searching).",
		[]string{"platform", "outcome"}, nil)
	agentLabels = []string{"role", "agent", "model", "cluster"}

	descAgentAttempts = prometheus.NewDesc("haliphron_agent_attempts_total",
		"Ended run attempts, by how they ended. Lost is an attempt that never reported an end.",
		append(agentLabels[:4:4], "status"), nil)
	descAgentTokens = prometheus.NewDesc("haliphron_agent_tokens_total",
		"Tokens used by ended attempts, as the agent reported them.",
		append(agentLabels[:4:4], "type"), nil)
	descAgentCost = prometheus.NewDesc("haliphron_agent_cost_usd_total",
		"Cost of ended attempts in US dollars, as the agent reported it. codex reports none.", agentLabels, nil)
	descAgentTurns = prometheus.NewDesc("haliphron_agent_turns_total",
		"Model turns of ended attempts, as the agent reported them.", agentLabels, nil)
	descAgentDuration = prometheus.NewDesc("haliphron_agent_duration_seconds",
		"How long the agent worked in ended attempts.", []string{"role", "agent"}, nil)
	descAnalyticsBytes = prometheus.NewDesc("haliphron_analytics_bytes",
		"Disk taken by the per-run analytics.", nil, nil)
	descAnalyticsPartitions = prometheus.NewDesc("haliphron_analytics_partitions",
		"Weeks of per-run analytics stored.", nil, nil)
	descAnalyticsLag = prometheus.NewDesc("haliphron_analytics_lag_seconds",
		"How long the oldest ended run not yet copied into the analytics has been waiting.", nil, nil)
	descUp = prometheus.NewDesc("haliphron_stats_up",
		"1 if the run and cluster statistics were read from the database, 0 if not.", nil, nil)
)

// Handler is /metrics over a registry of its own: the run and cluster series,
// plus the Go runtime and process collectors.
func Handler(service *app.Service, logger *slog.Logger) http.Handler {
	reg := prometheus.NewRegistry()
	reg.MustRegister(
		NewCollector(service, logger),
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return promhttp.HandlerFor(reg, promhttp.HandlerOpts{ErrorLog: slogErrorLog{logger}})
}

// Collector reads run and cluster statistics through the app layer.
type Collector struct {
	service *app.Service
	log     *slog.Logger
	now     func() time.Time

	mu     sync.Mutex
	at     time.Time
	cached []prometheus.Metric
}

// NewCollector builds it.
func NewCollector(service *app.Service, logger *slog.Logger) *Collector {
	if logger == nil {
		logger = slog.Default()
	}
	return &Collector{service: service, log: logger, now: time.Now}
}

// Describe implements prometheus.Collector.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{descRuns, descDuration, descQueueWait, descActive,
		descCapacity, descFree, descHeartbeat, descClusterStatus,
		descNotePartitions, descNoteBytes, descNotes, descAuditPartitions, descAuditBytes,
		descAlertReceivers, descAlertSuppressions, descAlertDeliveries, descChatAlertThreads,
		descTrackerTriggers, descTrackerDeliveries,
		descAgentAttempts, descAgentTokens, descAgentCost, descAgentTurns, descAgentDuration,
		descAnalyticsBytes, descAnalyticsPartitions, descAnalyticsLag, descUp} {
		ch <- d
	}
}

// Collect implements prometheus.Collector.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.cached == nil || c.now().Sub(c.at) >= cacheFor {
		c.cached = c.read()
		c.at = c.now()
	}
	for _, m := range c.cached {
		ch <- m
	}
}

// read queries everything once. A failure is logged and reported as
// haliphron_stats_up 0 with no other series: partial numbers that look whole
// are worse than none.
func (c *Collector) read() []prometheus.Metric {
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	defer cancel()

	out, err := c.series(ctx)
	if err != nil {
		c.log.Warn("metrics: reading statistics failed", "error", err)
		return []prometheus.Metric{prometheus.MustNewConstMetric(descUp, prometheus.GaugeValue, 0)}
	}
	return append(out, prometheus.MustNewConstMetric(descUp, prometheus.GaugeValue, 1))
}

func (c *Collector) series(ctx context.Context) ([]prometheus.Metric, error) {
	var out []prometheus.Metric

	stats, err := c.service.RunStats(ctx, nil, app.Unlimited)
	if err != nil {
		return nil, err
	}
	for _, s := range stats {
		for status, n := range s.Counts {
			out = append(out, prometheus.MustNewConstMetric(descRuns, prometheus.GaugeValue,
				float64(n), s.ClusterName, status))
		}
	}

	hists, err := c.service.RunHistograms(ctx, DurationBounds, QueueWaitBounds)
	if err != nil {
		return nil, err
	}
	for _, h := range hists {
		out = append(out,
			prometheus.MustNewConstHistogram(descDuration, h.Duration.Count, h.Duration.Sum,
				buckets(DurationBounds, h.Duration.Buckets), h.ClusterName),
			prometheus.MustNewConstHistogram(descQueueWait, h.QueueWait.Count, h.QueueWait.Sum,
				buckets(QueueWaitBounds, h.QueueWait.Buckets), h.ClusterName))
	}

	health, err := c.service.ClusterHealth(ctx)
	if err != nil {
		return nil, err
	}
	for _, h := range health {
		name := h.Cluster.Name
		out = append(out,
			prometheus.MustNewConstMetric(descActive, prometheus.GaugeValue, float64(h.ActiveRuns), name),
			prometheus.MustNewConstMetric(descCapacity, prometheus.GaugeValue, float64(h.Cluster.CapacitySlots), name),
			prometheus.MustNewConstMetric(descFree, prometheus.GaugeValue, float64(h.Cluster.FreeSlots), name))
		if h.Cluster.LastHeartbeatAt != nil {
			out = append(out, prometheus.MustNewConstMetric(descHeartbeat, prometheus.GaugeValue,
				float64(h.Cluster.LastHeartbeatAt.UnixNano())/1e9, name))
		}
		for _, status := range ClusterStatuses {
			v := 0.0
			if h.Cluster.Status == status {
				v = 1
			}
			out = append(out, prometheus.MustNewConstMetric(descClusterStatus, prometheus.GaugeValue, v, name, status))
		}
	}

	notes, err := c.service.NoteUsage(ctx)
	if err != nil {
		return nil, err
	}
	out = append(out,
		prometheus.MustNewConstMetric(descNotePartitions, prometheus.GaugeValue, float64(notes.Partitions)),
		prometheus.MustNewConstMetric(descNoteBytes, prometheus.GaugeValue, float64(notes.Bytes)),
		prometheus.MustNewConstMetric(descNotes, prometheus.GaugeValue, float64(notes.Notes)))

	audit, err := c.service.AuditUsage(ctx)
	if err != nil {
		return nil, err
	}
	out = append(out,
		prometheus.MustNewConstMetric(descAuditPartitions, prometheus.GaugeValue, float64(audit.Partitions)),
		prometheus.MustNewConstMetric(descAuditBytes, prometheus.GaugeValue, float64(audit.Bytes)))

	alerts, err := c.service.AlertUsage(ctx)
	if err != nil {
		return nil, err
	}
	out = append(out,
		prometheus.MustNewConstMetric(descAlertReceivers, prometheus.GaugeValue, float64(alerts.ReceiversEnabled), "true"),
		prometheus.MustNewConstMetric(descAlertReceivers, prometheus.GaugeValue, float64(alerts.ReceiversDisabled), "false"),
		prometheus.MustNewConstMetric(descAlertSuppressions, prometheus.GaugeValue, float64(alerts.Suppressions)))
	for _, d := range alerts.Deliveries {
		out = append(out, prometheus.MustNewConstMetric(descAlertDeliveries, prometheus.GaugeValue,
			float64(d.Count), d.Receiver, d.Outcome))
	}

	trackers, err := c.service.TrackerUsage(ctx)
	if err != nil {
		return nil, err
	}
	out = append(out,
		prometheus.MustNewConstMetric(descTrackerTriggers, prometheus.GaugeValue, float64(trackers.TriggersEnabled), "true"),
		prometheus.MustNewConstMetric(descTrackerTriggers, prometheus.GaugeValue, float64(trackers.TriggersDisabled), "false"))
	for _, d := range trackers.Deliveries {
		out = append(out, prometheus.MustNewConstMetric(descTrackerDeliveries, prometheus.GaugeValue,
			float64(d.Count), d.Trigger, d.Outcome))
	}

	threads, err := c.service.ChatAlertThreadUsage(ctx)
	if err != nil {
		return nil, err
	}
	for _, t := range threads {
		out = append(out, prometheus.MustNewConstMetric(descChatAlertThreads, prometheus.GaugeValue,
			float64(t.Count), t.Platform, t.Outcome))
	}

	agents, err := c.agentSeries(ctx)
	if err != nil {
		return nil, err
	}
	return append(out, agents...), nil
}

// agentSeries are the counters per role. They are stored, so they survive
// restarts and the deletion of runs.
func (c *Collector) agentSeries(ctx context.Context) ([]prometheus.Metric, error) {
	totals, err := c.service.AnalyticsTotals(ctx)
	if err != nil {
		return nil, err
	}
	// Tokens, cost and turns are stored per status and exported without it.
	type key struct{ role, agent, model, cluster string }
	sums := map[key]store.AnalyticsTotal{}
	var out []prometheus.Metric
	counter := func(d *prometheus.Desc, v float64, labels ...string) {
		out = append(out, prometheus.MustNewConstMetric(d, prometheus.CounterValue, v, labels...))
	}
	for _, t := range totals {
		counter(descAgentAttempts, t.Attempts, t.Role, t.Agent, t.Model, t.Cluster, t.Status)
		k := key{t.Role, t.Agent, t.Model, t.Cluster}
		sum := sums[k]
		sum.CostUSD += t.CostUSD
		sum.Turns += t.Turns
		sum.InputTokens += t.InputTokens
		sum.OutputTokens += t.OutputTokens
		sum.CacheReadTokens += t.CacheReadTokens
		sum.CacheWriteTokens += t.CacheWriteTokens
		sums[k] = sum
	}
	for k, t := range sums {
		labels := []string{k.role, k.agent, k.model, k.cluster}
		counter(descAgentCost, t.CostUSD, labels...)
		counter(descAgentTurns, t.Turns, labels...)
		for kind, v := range map[string]float64{
			"input": t.InputTokens, "output": t.OutputTokens,
			"cache_read": t.CacheReadTokens, "cache_write": t.CacheWriteTokens,
		} {
			counter(descAgentTokens, v, k.role, k.agent, k.model, k.cluster, kind)
		}
	}

	durations, err := c.service.AnalyticsDurations(ctx)
	if err != nil {
		return nil, err
	}
	for _, d := range durations {
		out = append(out, prometheus.MustNewConstHistogram(descAgentDuration, d.Histogram.Count, d.Histogram.Sum,
			buckets(store.AnalyticsDurationBounds, d.Histogram.Buckets), d.Role, d.Agent))
	}

	usage, err := c.service.AnalyticsUsage(ctx)
	if err != nil {
		return nil, err
	}
	return append(out,
		prometheus.MustNewConstMetric(descAnalyticsBytes, prometheus.GaugeValue, float64(usage.Bytes)),
		prometheus.MustNewConstMetric(descAnalyticsPartitions, prometheus.GaugeValue, float64(usage.Partitions)),
		prometheus.MustNewConstMetric(descAnalyticsLag, prometheus.GaugeValue, usage.Lag.Seconds())), nil
}

func buckets(bounds []float64, counts []uint64) map[float64]uint64 {
	out := make(map[float64]uint64, len(bounds))
	for i, b := range bounds {
		out[b] = counts[i]
	}
	return out
}

// slogErrorLog adapts promhttp's error log to slog.
type slogErrorLog struct{ log *slog.Logger }

func (l slogErrorLog) Println(v ...any) { l.log.Error("metrics: serving /metrics failed", "error", v) }
