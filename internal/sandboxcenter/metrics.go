package sandboxcenter

import (
	"context"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const maxObservedSaveFailures = 4096

// SaveMetrics tracks checkpoint save outcomes by storage mode.
type SaveMetrics struct {
	duration *prometheus.HistogramVec
	total    *prometheus.CounterVec

	mu sync.Mutex

	// The reconciler can see the same failed pod on every pass until intervention.
	failed map[string]string
}

func NewSaveMetrics(reg prometheus.Registerer) (*SaveMetrics, error) {
	m := &SaveMetrics{
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "agentic_layerfs_save_duration_seconds",
			Help:    "Time from durable workspace stop to successful LayerFS checkpoint confirmation.",
			Buckets: []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300},
		}, []string{"mode", "result"}),
		total: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "agentic_layerfs_save_total",
			Help: "LayerFS checkpoint outcomes by storage mode and result.",
		}, []string{"mode", "result"}),
		failed: make(map[string]string),
	}
	if err := reg.Register(m.duration); err != nil {
		return nil, err
	}
	if err := reg.Register(m.total); err != nil {
		reg.Unregister(m.duration)
		return nil, err
	}
	for _, mode := range []string{"hostpath", "pvc"} {
		m.duration.WithLabelValues(mode, "succeeded")
		for _, result := range []string{"succeeded", "retry", "failed_attempt"} {
			m.total.WithLabelValues(mode, result)
		}
	}
	return m, nil
}

var defaultSaveMetrics = sync.OnceValue(func() *SaveMetrics {
	m, err := NewSaveMetrics(prometheus.DefaultRegisterer)
	if err != nil {
		panic(err)
	}
	return m
})

func DefaultSaveMetrics() *SaveMetrics { return defaultSaveMetrics() }

// saveProgress moves observations across the outer Save transaction boundary.
type saveProgress struct {
	podUID       string
	transitioned bool
	duration     time.Duration
	retried      bool
	failedPodUID string
}

func (p *saveProgress) confirm(ctx context.Context, store *Store, sandbox Sandbox, checkpoint string) error {
	var err error
	p.transitioned, p.duration, err = store.confirmRequiredSave(
		ctx,
		sandbox.ID,
		sandbox.Generation,
		sandbox.Version,
		checkpoint,
	)
	return err
}

func (m *SaveMetrics) observe(mode, sandboxID string, progress saveProgress, committed bool) {
	if progress.failedPodUID != "" {
		m.mu.Lock()
		if m.failed[sandboxID] != progress.failedPodUID {
			if len(m.failed) >= maxObservedSaveFailures && m.failed[sandboxID] == "" {
				for id := range m.failed {
					delete(m.failed, id)
					break
				}
			}
			m.failed[sandboxID] = progress.failedPodUID
			m.total.WithLabelValues(mode, "failed_attempt").Inc()
		}
		m.mu.Unlock()
	}
	if !committed || (!progress.transitioned && !progress.retried) {
		return
	}
	m.mu.Lock()
	delete(m.failed, sandboxID)
	m.mu.Unlock()
	if progress.retried {
		m.total.WithLabelValues(mode, "retry").Inc()
	}
	if progress.transitioned {
		m.total.WithLabelValues(mode, "succeeded").Inc()
		m.duration.WithLabelValues(mode, "succeeded").Observe(progress.duration.Seconds())
	}
}
