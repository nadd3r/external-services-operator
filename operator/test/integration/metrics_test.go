//go:build integration

package integration

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	esv1 "github.com/external-services/operator/api/v1alpha1"
)

// The operator's /metrics endpoint reports a failing backend, and drops the
// series when the ExternalService is deleted. The scrape is saved to
// $METRICS_DUMP (if set) for linting with promtool check metrics.
func TestMetricsEndpointReportsBackendFailures(t *testing.T) {
	const addr = "127.0.0.1:18080"
	e, ctx, _ := setup(t, setupOpts{metricsAddr: addr})
	// The registry is shared by the whole suite: clear series that earlier
	// tests' "docs-site" left behind so they can't satisfy the checks below.
	sharedMetrics().Forget(types.NamespacedName{Namespace: ns, Name: "docs-site"})
	es := &esv1.ExternalService{
		ObjectMeta: metav1.ObjectMeta{Name: "docs-site", Namespace: ns},
		Spec: esv1.ExternalServiceSpec{
			Backends:    []esv1.Backend{{Name: "origin-a", Address: "192.0.2.10"}, {Name: "origin-b", Address: "192.0.2.11"}},
			Ports:       []esv1.ServicePort{{Name: "http", Port: 80}},
			HealthCheck: &esv1.HealthCheck{Type: esv1.HealthCheckHTTP, FailureThreshold: 1},
		},
	}
	must(t, e.c.Create(ctx, es))
	e.passInitialCheck("origin-a")
	e.passInitialCheck("origin-b")

	get := func() string {
		resp, err := http.Get("http://" + addr + "/metrics")
		if err != nil {
			return ""
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	lbl := func(backend string) string {
		return fmt.Sprintf(`backend="%s",externalservice="docs-site",namespace="%s"`, backend, ns)
	}
	hasAll := func(body string, want ...string) error {
		for _, w := range want {
			if !strings.Contains(body, w) {
				return fmt.Errorf("missing %s", w)
			}
		}
		return nil
	}

	e.runCheck("origin-a", false)
	var body string
	e.eventually("origin-a reported unhealthy on /metrics", func() error {
		body = get()
		return hasAll(body,
			`externalservices_backend_health{`+lbl("origin-a")+`,state="Unhealthy"} 1`,
			`externalservices_backend_health{`+lbl("origin-b")+`,state="Healthy"} 1`,
			`externalservices_backend_up{address="192.0.2.10",`+lbl("origin-a")+`} 0`,
			`externalservices_backend_consecutive_failures{`+lbl("origin-a")+`} 1`,
			`externalservices_backend_checks_total{`+lbl("origin-a")+`,result="failure"} 1`,
			fmt.Sprintf(`externalservices_state{externalservice="docs-site",namespace="%s",state="Degraded"} 1`, ns),
			fmt.Sprintf(`externalservices_backends_ready{externalservice="docs-site",namespace="%s"} 1`, ns),
		)
	})
	if p := os.Getenv("METRICS_DUMP"); p != "" {
		must(t, os.WriteFile(p, []byte(body), 0o644))
	}

	must(t, e.c.Delete(ctx, es))
	e.eventually("series removed after the ExternalService is deleted", func() error {
		if strings.Contains(get(), `externalservice="docs-site"`) {
			return fmt.Errorf("series still present")
		}
		return nil
	})
}
