package main

import (
	"context"
	"encoding/json"
	"errors"
	"expvar"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

// observedStorage counts real target calls. The staging volume and verified local cache are not targets.
type observedStorage struct {
	probedStorage
	metrics *app.FileMetrics
}

func (s observedStorage) Open(ctx context.Context, name string) (app.BlobReader, error) {
	s.metrics.StorageOp("get")
	return s.probedStorage.Open(ctx, name)
}

func (s observedStorage) Put(ctx context.Context, name string, blob app.StagedBlob) error {
	s.metrics.StorageOp("put")
	return s.probedStorage.Put(ctx, name, blob)
}

type fileReplicaMetrics struct {
	registry *prometheus.Registry
	objects  *prometheus.CounterVec
	bytes    *prometheus.CounterVec
	timeout  prometheus.Counter
	lost     prometheus.Counter
	errors   prometheus.Counter
}

func newFileReplicaMetrics() *fileReplicaMetrics {
	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	factory := promauto.With(registry)
	return &fileReplicaMetrics{
		registry: registry,
		objects: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "filebackup_objects_total", Help: "Replica operations by result and target.",
		}, []string{"result", "target"}),
		bytes: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "filebackup_bytes_stored_total", Help: "Bytes successfully copied or verified by the replica worker.",
		}, []string{"target"}),
		timeout: factory.NewCounter(prometheus.CounterOpts{
			Name: "filebackup_object_timeout_total", Help: "Replica attempts that exhausted the object or destination idle deadline.",
		}),
		lost: factory.NewCounter(prometheus.CounterOpts{
			Name: "filebackup_source_gone_total", Help: "Replica jobs with no readable and verified source.",
		}),
		errors: factory.NewCounter(prometheus.CounterOpts{
			Name: "filebackup_metrics_sample_errors_total", Help: "Failed replica ledger samples.",
		}),
	}
}

func (m *fileReplicaMetrics) observe(work app.BlobReplication, err error) {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, app.ErrReplicaTargetStalled) {
		m.timeout.Inc()
	}
	switch {
	case err == nil:
		m.objects.WithLabelValues("stored", work.Target).Inc()
		m.bytes.WithLabelValues(work.Target).Add(float64(work.Size))
	case errors.Is(err, app.ErrReplicaSource):
		m.lost.Inc()
	default:
		m.objects.WithLabelValues("failed", work.Target).Inc()
	}
}

type replicaMetricSampler interface {
	SampleFileReplicaMetrics(context.Context, []string) (app.ReplicaMetrics, error)
}

// observeFileRoutes exposes the legacy scrape paths to the internal listener. Each scrape uses an independent ledger sample;
// a failed sample increments its counter and omits the unavailable gauges.
func observeFileRoutes(r chi.Router, service app.ActorContext, targets map[string]app.BlobStorage, circuit *app.CircuitBreaker,
	sampler replicaMetricSampler, operations *app.FileMetrics, replication *fileReplicaMetrics, logger *zap.Logger,
) {
	r.Get("/internal/debug/vars", func(w http.ResponseWriter, _ *http.Request) {
		vars := map[string]json.RawMessage{}
		expvar.Do(func(kv expvar.KeyValue) { vars[kv.Key] = json.RawMessage(kv.Value.String()) })
		for name, value := range operations.Vars() {
			vars[name] = json.RawMessage(value.String())
		}
		states := map[string]string{}
		for name := range targets {
			states[name] = "closed"
			if circuit.Down(name) {
				states[name] = "open"
			}
		}
		state, _ := json.Marshal(states)
		vars["resilience_breaker_state"] = state
		writeJSON(w, vars)
	})
	r.Get("/metrics", func(w http.ResponseWriter, req *http.Request) {
		ctx, cancel := context.WithTimeout(app.WithActor(req.Context(), service), 5*time.Second)
		defer cancel()
		var open []string
		for name := range targets {
			if circuit.Down(name) {
				open = append(open, name)
			}
		}
		sample, err := sampler.SampleFileReplicaMetrics(ctx, open)
		gauges := prometheus.NewRegistry()
		metricGauge(gauges, "filebackup_targets_circuit_open", "Configured targets with an open circuit.", float64(len(open)))
		if err != nil {
			replication.errors.Inc()
			logger.Warn("replica metrics sample failed", zap.Error(err))
		} else {
			registerLedgerSample(gauges, sample)
		}
		promhttp.HandlerFor(prometheus.Gatherers{replication.registry, gauges}, promhttp.HandlerOpts{}).ServeHTTP(w, req)
	})
}

func metricGauge(reg *prometheus.Registry, name, help string, value float64) {
	promauto.With(reg).NewGauge(prometheus.GaugeOpts{Name: name, Help: help}).Set(value)
}

func registerLedgerSample(reg *prometheus.Registry, sample app.ReplicaMetrics) {
	metricGauge(reg, "filebackup_outbox_pending", "Committed blobs with retryable replica work in the ledger.", float64(sample.Pending))
	metricGauge(reg, "filebackup_oldest_pending_age_seconds", "Age of the oldest pending blob with work on a target whose circuit is closed.", sample.OldestPendingSeconds)
	metricGauge(reg, "filebackup_last_success_age_seconds", "Age of the stalest enabled target's latest recorded verification.", sample.LastSuccessAgeSeconds)
	metricGauge(reg, "filebackup_under_replicated_objects", "Committed blobs with an absent replica on any enabled target.", float64(sample.UnderReplicated))
	metricGauge(reg, "filebackup_targets_never_verified", "Enabled targets with no present replica in the ledger.", float64(sample.NeverVerified))
	metricGauge(reg, "filebackup_terminal_replicas", "Committed replica rows that exhausted their attempts.", float64(sample.Terminal))
}
