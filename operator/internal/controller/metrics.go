package controller

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/types"

	esv1 "github.com/external-services/operator/api/v1alpha1"
)

// Label names. "namespace" is the ExternalService's namespace; scrape it
// with honorLabels so Prometheus doesn't overwrite it with the operator's.
const (
	labelNamespace = "namespace"
	labelES        = "externalservice"
	labelBackend   = "backend"
)

var (
	allBackendHealth = []esv1.BackendHealth{
		esv1.HealthHealthy, esv1.HealthUnhealthy, esv1.HealthUnknown, esv1.HealthDisabled, esv1.HealthUnchecked,
	}
	allStates = []esv1.ExternalServiceState{
		esv1.StatePending, esv1.StateHealthy, esv1.StateDegraded, esv1.StateUnavailable, esv1.StateError,
	}
)

// checkCounts is how many health-check results were newly counted for a
// backend in one reconcile.
type checkCounts struct{ Success, Failure int }

// Metrics publishes ExternalService and backend health for Prometheus.
type Metrics struct {
	backendUp          *prometheus.GaugeVec
	backendHealth      *prometheus.GaugeVec
	backendFailures    *prometheus.GaugeVec
	backendLastCheck   *prometheus.GaugeVec
	backendChecks      *prometheus.CounterVec
	serviceState       *prometheus.GaugeVec
	serviceBackends    *prometheus.GaugeVec
	serviceBackendsRdy *prometheus.GaugeVec

	mu sync.Mutex
	// seen records, per ExternalService, each backend's address as last
	// published, so series for removed backends or old addresses are deleted.
	seen map[types.NamespacedName]map[string]string
}

// NewMetrics creates the metrics and registers them with reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	backend := []string{labelNamespace, labelES, labelBackend}
	service := []string{labelNamespace, labelES}
	m := &Metrics{
		backendUp: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "externalservices_backend_up",
			Help: "1 if the backend is receiving traffic (ready in the EndpointSlice), 0 if not. Also 0 while drained or awaiting its first check; alert on externalservices_backend_health instead.",
		}, append(backend, "address")),
		backendHealth: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "externalservices_backend_health",
			Help: "Backend health: 1 for the current state, 0 for the others. States: Healthy, Unhealthy, Unknown (awaiting first check), Disabled (drained), Unchecked (health checks off).",
		}, append(backend, "state")),
		backendFailures: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "externalservices_backend_consecutive_failures",
			Help: "Health checks failed in a row (0 after a success).",
		}, backend),
		backendLastCheck: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "externalservices_backend_last_check_timestamp_seconds",
			Help: "Unix time the newest counted health check finished. Absent for drained or unchecked backends.",
		}, backend),
		backendChecks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "externalservices_backend_checks_total",
			Help: "Health-check results counted, by result (success or failure).",
		}, append(backend, "result")),
		serviceState: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "externalservices_state",
			Help: "ExternalService state: 1 for the current state, 0 for the others. States: Pending, Healthy, Degraded, Unavailable, Error.",
		}, append(service, "state")),
		serviceBackends: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "externalservices_backends",
			Help: "Backends configured on the ExternalService.",
		}, service),
		serviceBackendsRdy: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "externalservices_backends_ready",
			Help: "Backends currently receiving traffic.",
		}, service),
		seen: map[types.NamespacedName]map[string]string{},
	}
	reg.MustRegister(m.backendUp, m.backendHealth, m.backendFailures, m.backendLastCheck,
		m.backendChecks, m.serviceState, m.serviceBackends, m.serviceBackendsRdy)
	return m
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// Observe publishes the saved status of es. counted holds the results newly
// counted in this reconcile, by backend name.
func (m *Metrics) Observe(es *esv1.ExternalService, counted map[string]checkCounts) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	ns, name := es.Namespace, es.Name
	key := types.NamespacedName{Namespace: ns, Name: name}
	current := map[string]string{}
	ready := 0

	for _, b := range es.Status.Backends {
		current[b.Name] = b.Address
		if b.Ready {
			ready++
		}
		m.backendUp.WithLabelValues(ns, name, b.Name, b.Address).Set(b2f(b.Ready))
		for _, s := range allBackendHealth {
			m.backendHealth.WithLabelValues(ns, name, b.Name, string(s)).Set(b2f(b.Health == s))
		}
		m.backendFailures.WithLabelValues(ns, name, b.Name).Set(float64(b.ConsecutiveFailures))
		checked := b.Health != esv1.HealthDisabled && b.Health != esv1.HealthUnchecked
		if checked && b.LastCheckTime != nil {
			m.backendLastCheck.WithLabelValues(ns, name, b.Name).Set(float64(b.LastCheckTime.Unix()))
		} else {
			m.backendLastCheck.DeleteLabelValues(ns, name, b.Name)
		}
		// Create both series at 0 so rate() and increase() work from the start.
		c := counted[b.Name]
		m.backendChecks.WithLabelValues(ns, name, b.Name, "success").Add(float64(c.Success))
		m.backendChecks.WithLabelValues(ns, name, b.Name, "failure").Add(float64(c.Failure))
	}

	for backend, addr := range m.seen[key] {
		newAddr, still := current[backend]
		switch {
		case !still:
			m.deleteBackend(ns, name, backend)
		case newAddr != addr:
			m.backendUp.DeleteLabelValues(ns, name, backend, addr)
		}
	}
	m.seen[key] = current

	for _, s := range allStates {
		m.serviceState.WithLabelValues(ns, name, string(s)).Set(b2f(es.Status.State == s))
	}
	m.serviceBackends.WithLabelValues(ns, name).Set(float64(len(es.Status.Backends)))
	m.serviceBackendsRdy.WithLabelValues(ns, name).Set(float64(ready))
}

// Forget removes every series of a deleted ExternalService.
func (m *Metrics) Forget(key types.NamespacedName) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	match := prometheus.Labels{labelNamespace: key.Namespace, labelES: key.Name}
	for _, v := range m.vecs() {
		v.DeletePartialMatch(match)
	}
	delete(m.seen, key)
}

func (m *Metrics) deleteBackend(ns, name, backend string) {
	match := prometheus.Labels{labelNamespace: ns, labelES: name, labelBackend: backend}
	m.backendUp.DeletePartialMatch(match)
	m.backendHealth.DeletePartialMatch(match)
	m.backendFailures.DeletePartialMatch(match)
	m.backendLastCheck.DeletePartialMatch(match)
	m.backendChecks.DeletePartialMatch(match)
}

type partialDeleter interface {
	DeletePartialMatch(prometheus.Labels) int
}

func (m *Metrics) vecs() []partialDeleter {
	return []partialDeleter{m.backendUp, m.backendHealth, m.backendFailures, m.backendLastCheck,
		m.backendChecks, m.serviceState, m.serviceBackends, m.serviceBackendsRdy}
}
