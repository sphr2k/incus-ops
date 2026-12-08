// Package telemetry owns the bounded Prometheus metrics exported by the run roles.
package telemetry

import (
	"net/http"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const namespace = "incus_ops"

type Reconcile struct {
	registry             *prometheus.Registry
	attempts             *prometheus.CounterVec
	duration             *prometheus.HistogramVec
	operations           *prometheus.HistogramVec
	sourceFresh          prometheus.Gauge
	lastVerified         prometheus.Gauge
	verifiedAt           atomic.Int64
	observerConnected    prometheus.Gauge
	observerResyncs      *prometheus.CounterVec
	pendingOperations    prometheus.Gauge
	scrapeDiscoveryStale prometheus.Gauge
	certExpiry           *prometheus.GaugeVec
	certErrors           *prometheus.CounterVec
}

func NewReconcile() *Reconcile {
	r := &Reconcile{
		registry:             prometheus.NewRegistry(),
		attempts:             counter("reconcile_attempts_total", "Resource reconciliation attempts.", "outcome"),
		duration:             histogram("reconcile_duration_seconds", "Duration of resource reconciliation attempts.", "outcome"),
		operations:           histogram("native_operation_duration_seconds", "Duration of journaled native operations through verification.", "outcome"),
		sourceFresh:          gauge("source_fresh", "Whether the last Git snapshot verification succeeded."),
		lastVerified:         gauge("source_last_verified_timestamp_seconds", "Time of the last successful Git snapshot verification in Unix seconds, or zero."),
		observerConnected:    gauge("observer_connected", "Whether the native Incus event stream is connected."),
		observerResyncs:      counter("observer_resyncs_total", "Full Incus inventory synchronization attempts.", "outcome"),
		scrapeDiscoveryStale: gauge("scrape_discovery_stale", "Whether the last scrape discovery publication failed."),
		pendingOperations:    gauge("pending_operations", "Number of journaled native operations awaiting settlement."),
		certExpiry:           prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: namespace, Name: "certificate_not_after_timestamp_seconds", Help: "Certificate NotAfter Unix timestamp in seconds."}, []string{"certificate"}),
		certErrors:           counter("certificate_errors_total", "Certificate issuance or renewal errors.", "certificate"),
	}
	r.registry.MustRegister(r.attempts, r.duration, r.operations, r.sourceFresh, r.lastVerified,
		r.observerConnected, r.observerResyncs, r.pendingOperations, r.scrapeDiscoveryStale, r.certExpiry, r.certErrors)
	for _, outcome := range []string{"success", "error", "skipped"} {
		r.attempts.WithLabelValues(outcome)
		r.duration.WithLabelValues(outcome)
	}
	for _, outcome := range []string{"success", "error"} {
		r.operations.WithLabelValues(outcome)
		r.observerResyncs.WithLabelValues(outcome)
	}
	return r
}

func (r *Reconcile) Handler() http.Handler { return metricsHandler(r.registry) }

func (r *Reconcile) Attempt(started time.Time, ready, attempted bool) {
	if r == nil {
		return
	}
	outcome := "skipped"
	if attempted {
		outcome = result(ready)
	}
	r.attempts.WithLabelValues(outcome).Inc()
	r.duration.WithLabelValues(outcome).Observe(time.Since(started).Seconds())
}

func (r *Reconcile) Operation(started time.Time, success bool) {
	if r != nil {
		r.operations.WithLabelValues(result(success)).Observe(time.Since(started).Seconds())
	}
}

func (r *Reconcile) Source(fresh bool, observedAt time.Time) {
	if r == nil {
		return
	}
	if fresh {
		r.lastVerified.Set(float64(observedAt.Unix()))
		r.verifiedAt.Store(observedAt.UnixNano())
	}
	r.sourceFresh.Set(truth(fresh))
}

func (r *Reconcile) SourceRecentlyVerified(now time.Time, maxAge time.Duration) bool {
	if r == nil {
		return false
	}
	verified := r.verifiedAt.Load()
	age := now.Sub(time.Unix(0, verified))
	return verified != 0 && age >= 0 && age <= maxAge
}

func (r *Reconcile) ObserverConnected(connected bool) {
	if r != nil {
		r.observerConnected.Set(truth(connected))
	}
}

func (r *Reconcile) ObserverResync(success bool) {
	if r != nil {
		r.observerResyncs.WithLabelValues(result(success)).Inc()
	}
}

func (r *Reconcile) ScrapeDiscoveryStale(stale bool) {
	if r == nil {
		return
	}
	if stale {
		r.scrapeDiscoveryStale.Set(1)
	} else {
		r.scrapeDiscoveryStale.Set(0)
	}
}

func (r *Reconcile) Pending(count int) {
	if r != nil {
		r.pendingOperations.Set(float64(count))
	}
}

type Broker struct {
	registry *prometheus.Registry
	requests *prometheus.CounterVec
	duration *prometheus.HistogramVec
}

type BrokerOutcome uint8

const (
	BrokerSuccess BrokerOutcome = iota
	BrokerInvalidRequest
	BrokerRevoked
	BrokerRateLimited
	BrokerSecretMissing
	BrokerProviderUnavailable
	BrokerResponseError
)

var brokerOutcomes = [...]string{
	"success", "invalid_request", "revoked", "rate_limited", "secret_missing", "provider_unavailable", "response_error",
}

func NewBroker() *Broker {
	b := &Broker{
		registry: prometheus.NewRegistry(),
		requests: counter("broker_requests_total", "Broker resolution requests.", "outcome"),
		duration: histogram("broker_request_duration_seconds", "Broker resolution request duration.", "outcome"),
	}
	b.registry.MustRegister(b.requests, b.duration)
	for _, outcome := range brokerOutcomes {
		b.requests.WithLabelValues(outcome)
		b.duration.WithLabelValues(outcome)
	}
	return b
}

func (b *Broker) Handler() http.Handler { return metricsHandler(b.registry) }

func (b *Broker) Request(started time.Time, outcome BrokerOutcome) {
	if b == nil || int(outcome) >= len(brokerOutcomes) {
		return
	}
	label := brokerOutcomes[outcome]
	b.requests.WithLabelValues(label).Inc()
	b.duration.WithLabelValues(label).Observe(time.Since(started).Seconds())
}

func counter(name, help, label string) *prometheus.CounterVec {
	return prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: namespace, Name: name, Help: help}, []string{label})
}

func gauge(name, help string) prometheus.Gauge {
	return prometheus.NewGauge(prometheus.GaugeOpts{Namespace: namespace, Name: name, Help: help})
}

func histogram(name, help, label string) *prometheus.HistogramVec {
	return prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: namespace, Name: name, Help: help, Buckets: []float64{0.005, 0.025, 0.1, 0.25, 1, 3, 10, 30, 90},
	}, []string{label})
}

func metricsHandler(registry *prometheus.Registry) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{
		Timeout: 3 * time.Second, MaxRequestsInFlight: 2, DisableCompression: true,
	}))
	return mux
}

func truth(value bool) float64 {
	if value {
		return 1
	}
	return 0
}

func result(success bool) string {
	if success {
		return "success"
	}
	return "error"
}

func (r *Reconcile) CertificateObserved(name string, notAfter time.Time, failed bool) {
	if r == nil {
		return
	}
	if failed {
		r.certErrors.WithLabelValues(name).Inc()
		return
	}
	if !notAfter.IsZero() {
		r.certExpiry.WithLabelValues(name).Set(float64(notAfter.UTC().Unix()))
	}
}
