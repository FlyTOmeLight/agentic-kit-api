package service

import (
	"context"
	"maps"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/FlyTOmeLight/server-go/conf"
	frameworkdb "github.com/FlyTOmeLight/server-go/db"
	"github.com/FlyTOmeLight/server-go/host"
	"github.com/FlyTOmeLight/server-go/logger"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
)

func TestMetricsRoutingAndReload(t *testing.T) {
	DefaultMetrics()
	for _, admin := range []string{"", "127.0.0.1:0"} {
		name := "main listener"
		if admin != "" {
			name = "admin listener"
		}
		t.Run(name, func(t *testing.T) {
			settings, err := conf.FromSettings(map[string]any{
				"AppName": "agentic", "AppCode": 100, "RunMode": "release",
				"HTTPServer": map[string]any{"Listen": "127.0.0.1:0", "AdminListen": admin},
			})
			if err != nil {
				t.Fatal(err)
			}
			manager, err := conf.NewManagerFromConfig(settings)
			if err != nil {
				t.Fatal(err)
			}
			defer manager.Close(context.Background())
			manager.Subscribe(prepareHTTPConfig)
			log, err := logger.NewLogger(
				&logger.Config{Outputs: []logger.Output{{Type: "Console", Level: "Error"}}},
			)
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			h, err := host.NewHTTPHost(manager, log, SetupHTTP)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- h.Run(ctx) }()
			defer func() {
				cancel()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}()
			waitForObservation(
				t,
				func() bool { return h.Address() != "" && (admin == "" || h.AdminAddress() != "") },
			)
			client := &http.Client{Timeout: time.Second}
			defer client.CloseIdleConnections()
			check := func(address string, want int) {
				t.Helper()
				resp, err := client.Get("http://" + address + "/metrics")
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				if resp.StatusCode != want {
					t.Fatalf("%s/metrics: status %d, want %d", address, resp.StatusCode, want)
				}
			}
			check(h.Address(), http.StatusNotFound)
			if admin != "" {
				check(h.AdminAddress(), http.StatusNotFound)
			}
			for _, enabled := range []bool{true, false, true} {
				next := manager.Snapshot()
				next.HTTPServer.MetricsEnable = enabled
				if err := manager.Update(next); err != nil {
					t.Fatal(err)
				}
				status := http.StatusNotFound
				if enabled {
					status = http.StatusOK
				}
				if admin == "" {
					check(h.Address(), status)
				} else {
					check(h.Address(), http.StatusNotFound)
					check(h.AdminAddress(), status)
				}
			}
		})
	}
}

func TestReloadRejectsChangedTelemetry(t *testing.T) {
	settings := func(enabled bool) *conf.Config {
		t.Helper()
		cfg, err := conf.FromSettings(map[string]any{
			"AppName":   "agentic",
			"AppCode":   100,
			"RunMode":   "release",
			"Telemetry": map[string]any{"Enabled": enabled},
		})
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	manager, err := conf.NewManagerFromConfig(settings(false))
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close(context.Background())
	manager.Subscribe(prepareHTTPConfig)
	if err := manager.Update(settings(true)); err == nil {
		t.Fatal("allowed changing tracing configuration without a restart")
	}
}

func TestQueueMetricsRefreshRetainsLastGoodSnapshot(t *testing.T) {
	store := integrationStore(t)
	registry := prometheus.NewPedanticRegistry()
	metrics, err := NewMetrics(registry)
	if err != nil {
		t.Fatal(err)
	}
	a := &API{store: store, metrics: metrics}
	const owner = "owner"
	run := createDurableRun(t, store)
	if err = a.RefreshQueueMetrics(t.Context()); err != nil {
		t.Fatal(err)
	}
	before := gatherQueueGauges(t, registry)
	if before["agentic_queue_depth/ready"] != 1 || before["agentic_outbox_pending_events"] != 1 ||
		before["agentic_queue_metrics_last_success_timestamp_seconds"] <= 0 {
		t.Fatal("new run and outbox event were not counted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err = a.RefreshQueueMetrics(ctx); err == nil {
		t.Fatal("refresh with canceled context succeeded")
	}
	if !maps.Equal(before, gatherQueueGauges(t, registry)) || testutil.ToFloat64(metrics.scrapeErrors) != 1 {
		t.Fatal("failed read did not retain the last successful values or count the error")
	}
	if err = store.Cancel(t.Context(), owner, run.ID); err != nil {
		t.Fatal(err)
	}
	if err = a.RefreshQueueMetrics(t.Context()); err != nil {
		t.Fatal(err)
	}
	after := gatherQueueGauges(t, registry)
	if after["agentic_queue_depth/ready"] != 0 || after["agentic_outbox_pending_events"] != 2 {
		t.Fatalf("metrics did not remove the %s run or include both pending events", durable.Canceled)
	}
}

// snapshotSwapCollector forces a refresh after collection has emitted its first gauge.
type snapshotSwapCollector struct {
	*queueCollector
	next *queueSnapshot
}

func (c snapshotSwapCollector) Collect(ch chan<- prometheus.Metric) {
	metrics := make(chan prometheus.Metric)
	go func() {
		defer close(metrics)
		c.queueCollector.Collect(metrics)
	}()
	first, ok := <-metrics
	if !ok {
		return
	}
	c.snapshot.Store(c.next)
	ch <- first
	for metric := range metrics {
		ch <- metric
	}
}

func TestQueueCollectorUsesOneSnapshotAcrossRefresh(t *testing.T) {
	sample := func(id int64) *queueSnapshot {
		return &queueSnapshot{
			stats: durable.QueueStats{
				Ready: id, Delayed: id, Running: id, ExpiredLease: id, WaitingClarification: id,
				NeedsReview: id, WaitingExternal: id, Blocked: id,
				OutboxPendingEvents: id, OutboxOldestPendingAgeSeconds: float64(id),
			},
			lastSuccess: float64(id),
		}
	}
	collector := newQueueCollector()
	collector.snapshot.Store(sample(1))
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(snapshotSwapCollector{queueCollector: collector, next: sample(2)})
	for _, expected := range []float64{1, 2} {
		gauges := gatherQueueGauges(t, registry)
		if len(gauges) != len(queueStates)+3 {
			t.Fatalf("got %d gauges, want %d", len(gauges), len(queueStates)+3)
		}
		for name, value := range gauges {
			if value != expected {
				t.Errorf("%s = %v, want %v from the same snapshot", name, value, expected)
			}
		}
	}
}

func gatherQueueGauges(t *testing.T, gatherer prometheus.Gatherer) map[string]float64 {
	t.Helper()
	families, err := gatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	values := make(map[string]float64)
	for _, family := range families {
		for _, metric := range family.Metric {
			if metric.GetGauge() == nil {
				continue
			}
			name := family.GetName()
			if name == "agentic_queue_depth" {
				name += "/" + metric.Label[0].GetValue()
			}
			values[name] = metric.GetGauge().GetValue()
		}
	}
	return values
}

func TestQueueMetricsCollectorLifecycle(t *testing.T) {
	store, cache := integrationStore(t), eventRedis(t)
	metrics, err := NewMetrics(prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	log, err := logger.NewLogger(&logger.Config{Outputs: []logger.Output{{Type: "Console", Level: "Error"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	artifactServer, _ := newFakeArtifact(t)
	var cfg Config
	cfg.DB.Driver, cfg.DB.DSN = frameworkdb.DriverPostgreSQL, os.Getenv("TEST_DATABASE_URL")
	cfg.HTTPServer.Listen, cfg.HTTPServer.AdminListen = "127.0.0.1:0", "127.0.0.1:0"
	cfg.Redis.Addrs = []string{cache.Options().Addr}
	cfg.Tenant.Endpoint = "https://tenant.example.test"
	cfg.Tenant.ServiceAPIKey = "test-service-key-at-least-32-characters"
	cfg.AgentArtifact.Endpoint = artifactServer.URL
	a, err := New(cfg, log, store, cache, newArtifactClient(t, artifactServer), nil, newTestAuthentication(nil))
	if err != nil {
		t.Fatal(err)
	}
	a.metrics = metrics
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := a.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := a.Stop(ctx); err != nil {
			t.Error(err)
		}
	}()
	if a.queueMetricsDone != nil || a.metricsEnabled {
		t.Fatal("the admin listener started collection with MetricsEnable=false")
	}
	a.setQueueMetricsEnabled(true)
	waitForObservation(t, func() bool { return metrics.queue.snapshot.Load().lastSuccess > 0 })
	first := a.queueMetricsDone
	a.setQueueMetricsEnabled(false)
	select {
	case <-first:
	default:
		t.Fatal("disabling metrics did not join the collector")
	}
	metrics.queue.snapshot.Store(&queueSnapshot{})
	a.setQueueMetricsEnabled(true)
	waitForObservation(t, func() bool { return metrics.queue.snapshot.Load().lastSuccess > 0 })
	if err := a.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-a.queueMetricsDone:
	default:
		t.Fatal("stopping the API did not join the collector")
	}
}

func waitForObservation(t *testing.T, predicate func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for !predicate() {
		select {
		case <-ctx.Done():
			t.Fatal("observation did not arrive before the deadline")
		case <-ticker.C:
		}
	}
}
