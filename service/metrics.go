package service

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
)

const queueMetricsInterval = 15 * time.Second

var queueStates = [...]string{
	"ready",
	"delayed",
	"running",
	"expired_lease",
	"waiting_clarification",
	"needs_review",
	"waiting_external",
	"blocked",
}

// Metrics holds API queue and outbox collectors for a Prometheus registry.
type Metrics struct {
	queue           *queueCollector
	publishTotal    *prometheus.CounterVec
	publishDuration prometheus.Histogram
	scrapeErrors    prometheus.Counter
}

type queueSnapshot struct {
	buckets     []durable.RunBucketCount
	stats       durable.QueueStats
	lastSuccess float64
}

// queueCollector serves all gauges from one immutable sample per scrape.
type queueCollector struct {
	buckets     *prometheus.Desc
	snapshot    atomic.Pointer[queueSnapshot]
	depth       *prometheus.Desc
	pending     *prometheus.Desc
	oldestAge   *prometheus.Desc
	lastSuccess *prometheus.Desc
}

func newQueueCollector() *queueCollector {
	c := &queueCollector{
		buckets: prometheus.NewDesc(
			"agentic_runs_by_bucket",
			"Stored runs by state, routing bucket and execution mode.",
			[]string{"status", "routing_bucket", "mode"},
			nil,
		),
		depth: prometheus.NewDesc(
			"agentic_queue_depth",
			"Durable runs by queue state across the database.",
			[]string{"state"},
			nil,
		),
		pending: prometheus.NewDesc(
			"agentic_outbox_pending_events",
			"Unpublished durable events across the database.",
			nil,
			nil,
		),
		oldestAge: prometheus.NewDesc(
			"agentic_outbox_oldest_pending_age_seconds",
			"Age of the oldest unpublished durable event in seconds.",
			nil,
			nil,
		),
		lastSuccess: prometheus.NewDesc(
			"agentic_queue_metrics_last_success_timestamp_seconds",
			"Unix timestamp of the last successful queue metrics refresh.",
			nil,
			nil,
		),
	}
	c.snapshot.Store(&queueSnapshot{})
	return c
}

func (c *queueCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.buckets
	ch <- c.depth
	ch <- c.pending
	ch <- c.oldestAge
	ch <- c.lastSuccess
}

func (c *queueCollector) Collect(ch chan<- prometheus.Metric) {
	snapshot := c.snapshot.Load()
	stats := snapshot.stats
	for _, b := range snapshot.buckets {
		ch <- prometheus.MustNewConstMetric(c.buckets, prometheus.GaugeValue, float64(b.Count), b.Status, b.RoutingBucket, b.Mode)
	}
	counts := [...]int64{
		stats.Ready, stats.Delayed, stats.Running, stats.ExpiredLease,
		stats.WaitingClarification, stats.NeedsReview, stats.WaitingExternal, stats.Blocked,
	}
	for i, state := range queueStates {
		ch <- prometheus.MustNewConstMetric(c.depth, prometheus.GaugeValue, float64(counts[i]), state)
	}
	ch <- prometheus.MustNewConstMetric(c.pending, prometheus.GaugeValue, float64(stats.OutboxPendingEvents))
	ch <- prometheus.MustNewConstMetric(c.oldestAge, prometheus.GaugeValue, stats.OutboxOldestPendingAgeSeconds)
	ch <- prometheus.MustNewConstMetric(c.lastSuccess, prometheus.GaugeValue, snapshot.lastSuccess)
}

func NewMetrics(reg prometheus.Registerer) (*Metrics, error) {
	m := &Metrics{
		queue: newQueueCollector(),
		publishTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "agentic_outbox_publish_total", Help: "Outbox publish attempts by result.",
		}, []string{"result"}),
		publishDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "agentic_outbox_publish_duration_seconds",
			Help: "Duration of successful outbox publish attempts, including commit.",
		}),
		scrapeErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "agentic_queue_metrics_scrape_errors_total", Help: "Failed queue metrics refreshes.",
		}),
	}
	collectors := []prometheus.Collector{
		m.queue,
		m.publishTotal,
		m.publishDuration,
		m.scrapeErrors,
	}
	for i, collector := range collectors {
		if err := reg.Register(collector); err != nil {
			for _, registered := range collectors[:i] {
				reg.Unregister(registered)
			}
			return nil, err
		}
	}
	m.publishTotal.WithLabelValues("ok")
	m.publishTotal.WithLabelValues("error")
	return m, nil
}

var defaultMetrics = sync.OnceValue(func() *Metrics {
	m, err := NewMetrics(prometheus.DefaultRegisterer)
	if err != nil {
		panic(err)
	}
	return m
})

func DefaultMetrics() *Metrics { return defaultMetrics() }

// RefreshQueueMetrics refreshes every queue bucket from the same database snapshot.
// A failed read keeps the last successful gauges intact.
func (a *API) RefreshQueueMetrics(ctx context.Context) error {
	a.queueRefreshMu.Lock()
	defer a.queueRefreshMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	stats, err := a.store.QueueStats(ctx)
	if err != nil {
		a.metrics.scrapeErrors.Inc()
		return err
	}
	buckets, err := a.store.RunBucketCounts(ctx)
	if err != nil {
		a.metrics.scrapeErrors.Inc()
		return err
	}
	a.metrics.queue.snapshot.Store(
		&queueSnapshot{stats: stats, buckets: buckets, lastSuccess: float64(time.Now().UnixNano()) / 1e9},
	)
	return nil
}

// setQueueMetricsEnabled is called by the configuration commit callback.
func (a *API) setQueueMetricsEnabled(enabled bool) {
	a.metricsMu.Lock()
	defer a.metricsMu.Unlock()
	a.metricsEnabled = enabled
	if enabled {
		a.startQueueMetrics()
	} else if a.queueMetricsCancel != nil {
		a.queueMetricsCancel()
		<-a.queueMetricsDone
		a.queueMetricsCancel, a.queueMetricsDone = nil, nil
	}
}

// startQueueMetrics is called with metricsMu held.
func (a *API) startQueueMetrics() {
	if a.metricsCtx == nil || a.metricsCtx.Err() != nil || a.queueMetricsCancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(a.metricsCtx)
	done := make(chan struct{})
	a.queueMetricsCancel, a.queueMetricsDone = cancel, done
	go func() {
		defer close(done)
		ticker := time.NewTicker(queueMetricsInterval)
		defer ticker.Stop()
		for ctx.Err() == nil {
			_ = a.RefreshQueueMetrics(ctx) // The error counter reports failed refreshes.
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}
