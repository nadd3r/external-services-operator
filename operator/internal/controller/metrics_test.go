package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	esv1 "github.com/external-services/operator/api/v1alpha1"
)

// scrape returns every series in reg as `name{k="v",...}` -> value.
func scrape(t *testing.T, reg *prometheus.Registry) map[string]float64 {
	t.Helper()
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]float64{}
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			var ls []string
			for _, l := range m.GetLabel() {
				ls = append(ls, fmt.Sprintf("%s=%q", l.GetName(), l.GetValue()))
			}
			sort.Strings(ls)
			v := m.GetGauge().GetValue()
			if m.GetCounter() != nil {
				v = m.GetCounter().GetValue()
			}
			out[mf.GetName()+"{"+strings.Join(ls, ",")+"}"] = v
		}
	}
	return out
}

func series(name string, kv ...string) string {
	var ls []string
	for i := 0; i < len(kv); i += 2 {
		ls = append(ls, fmt.Sprintf("%s=%q", kv[i], kv[i+1]))
	}
	sort.Strings(ls)
	return name + "{" + strings.Join(ls, ",") + "}"
}

func bk(b string, extra ...string) []string {
	return append([]string{"namespace", "apps", "externalservice", "legacy-api", "backend", b}, extra...)
}

func expect(t *testing.T, got map[string]float64, name string, want float64, labels ...string) {
	t.Helper()
	k := series(name, labels...)
	v, ok := got[k]
	if !ok {
		t.Errorf("missing series %s", k)
		return
	}
	if v != want {
		t.Errorf("%s = %v, want %v", k, v, want)
	}
}

func absent(t *testing.T, got map[string]float64, name string, labels ...string) {
	t.Helper()
	if _, ok := got[series(name, labels...)]; ok {
		t.Errorf("series %s should not exist", series(name, labels...))
	}
}

func TestMetricsFollowBackendHealth(t *testing.T) {
	es := newES() // HTTPS, failureThreshold 2
	es.Spec.Backends = es.Spec.Backends[:1]
	h := newHarness(t, es, fakeResolver{})
	reg := prometheus.NewRegistry()
	h.r.Metrics = NewMetrics(reg)

	h.reconcile()
	m := scrape(t, reg)
	expect(t, m, "externalservices_backend_health", 1, bk("primary", "state", "Unknown")...)
	expect(t, m, "externalservices_backend_health", 0, bk("primary", "state", "Unhealthy")...)
	expect(t, m, "externalservices_backend_up", 0, bk("primary", "address", "10.0.0.10")...)
	expect(t, m, "externalservices_state", 1, "namespace", "apps", "externalservice", "legacy-api", "state", "Pending")
	expect(t, m, "externalservices_backend_checks_total", 0, bk("primary", "result", "failure")...)
	absent(t, m, "externalservices_backend_last_check_timestamp_seconds", bk("primary")...)

	h.finishJob("primary", true)
	h.reconcile()
	m = scrape(t, reg)
	expect(t, m, "externalservices_backend_health", 1, bk("primary", "state", "Healthy")...)
	expect(t, m, "externalservices_backend_up", 1, bk("primary", "address", "10.0.0.10")...)
	expect(t, m, "externalservices_backend_checks_total", 1, bk("primary", "result", "success")...)
	expect(t, m, "externalservices_backends_ready", 1, "namespace", "apps", "externalservice", "legacy-api")
	if v := m[series("externalservices_backend_last_check_timestamp_seconds", bk("primary")...)]; v < 1.7e9 {
		t.Errorf("last check timestamp not set: %v", v)
	}

	h.finishJob("primary", false)
	h.reconcile()
	h.finishJob("primary", false)
	h.reconcile()
	m = scrape(t, reg)
	expect(t, m, "externalservices_backend_health", 1, bk("primary", "state", "Unhealthy")...)
	expect(t, m, "externalservices_backend_health", 0, bk("primary", "state", "Healthy")...)
	expect(t, m, "externalservices_backend_up", 0, bk("primary", "address", "10.0.0.10")...)
	expect(t, m, "externalservices_backend_consecutive_failures", 2, bk("primary")...)
	expect(t, m, "externalservices_backend_checks_total", 2, bk("primary", "result", "failure")...)
	expect(t, m, "externalservices_state", 1, "namespace", "apps", "externalservice", "legacy-api", "state", "Unavailable")
	expect(t, m, "externalservices_backends_ready", 0, "namespace", "apps", "externalservice", "legacy-api")

	// Reconciling again without new results counts nothing.
	h.reconcile()
	h.reconcile()
	expect(t, scrape(t, reg), "externalservices_backend_checks_total", 2, bk("primary", "result", "failure")...)

	// Draining: health Disabled, no last-check series (no stale alerts).
	cur := h.es()
	cur.Spec.Backends[0].Enabled = ptr.To(false)
	_ = h.c.Update(context.Background(), cur)
	h.reconcile()
	m = scrape(t, reg)
	expect(t, m, "externalservices_backend_health", 1, bk("primary", "state", "Disabled")...)
	absent(t, m, "externalservices_backend_last_check_timestamp_seconds", bk("primary")...)
}

func TestMetricsCleanup(t *testing.T) {
	ctx := context.Background()
	es := newES()
	es.Spec.Backends = []esv1.Backend{{Name: "primary", Address: "10.0.0.10"}, {Name: "spare", Address: "10.0.0.11"}}
	h := newHarness(t, es, fakeResolver{})
	reg := prometheus.NewRegistry()
	h.r.Metrics = NewMetrics(reg)
	h.reconcile()

	// Address change: the old address's up series disappears.
	cur := h.es()
	cur.Spec.Backends[0].Address = "10.0.0.99"
	_ = h.c.Update(ctx, cur)
	h.reconcile()
	m := scrape(t, reg)
	absent(t, m, "externalservices_backend_up", bk("primary", "address", "10.0.0.10")...)
	expect(t, m, "externalservices_backend_up", 0, bk("primary", "address", "10.0.0.99")...)

	// Removing a backend removes all its series.
	cur = h.es()
	cur.Spec.Backends = cur.Spec.Backends[:1]
	_ = h.c.Update(ctx, cur)
	h.reconcile()
	for k := range scrape(t, reg) {
		if strings.Contains(k, `backend="spare"`) {
			t.Errorf("series left for removed backend: %s", k)
		}
	}

	// Deleting the ExternalService removes everything it published.
	_ = h.c.Delete(ctx, h.es())
	h.reconcile()
	if left := scrape(t, reg); len(left) != 0 {
		t.Errorf("series left after delete: %v", left)
	}
}

// A status save that hits a conflict is retried; results must not be
// counted twice.
func TestMetricsNotDoubleCountedOnConflict(t *testing.T) {
	es := newES()
	es.Spec.Backends = es.Spec.Backends[:1]
	h := newHarness(t, es, fakeResolver{})
	h.reconcile()
	h.finishJob("primary", false)

	conflicts := 1
	h.r.Client = interceptor.NewClient(h.c.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if conflicts > 0 {
				conflicts--
				return apierrors.NewConflict(schema.GroupResource{Group: "externalservices.io", Resource: "externalservices"}, obj.GetName(), fmt.Errorf("stale"))
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	reg := prometheus.NewRegistry()
	h.r.Metrics = NewMetrics(reg)

	res, err := h.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: h.key})
	if err != nil || !res.Requeue { //nolint:staticcheck
		t.Fatalf("expected a requeue after the conflict, got %+v %v", res, err)
	}
	if n := len(scrape(t, reg)); n != 0 {
		t.Fatalf("nothing should be published when the save failed, got %d series", n)
	}
	h.reconcile()
	h.reconcile()
	expect(t, scrape(t, reg), "externalservices_backend_checks_total", 1, bk("primary", "result", "failure")...)
}
