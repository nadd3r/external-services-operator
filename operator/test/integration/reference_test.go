//go:build integration

package integration

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	esv1 "github.com/external-services/operator/api/v1alpha1"
)

func readReference(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "examples", "00-full-reference.yaml"))
	must(t, err)
	return string(raw)
}

// uncommentOptional turns every "# key: value" line into "key: value",
// leaving "##" documentation lines alone.
func uncommentOptional(s string) string {
	re := regexp.MustCompile(`^(\s*)# (.*)$`)
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		m := re.FindStringSubmatch(l)
		if m == nil || strings.HasPrefix(m[2], "#") {
			continue
		}
		lines[i] = m[1] + m[2]
	}
	return strings.Join(lines, "\n")
}

// The active (uncommented) values in the reference must be exactly what the
// API server defaults a minimal resource to.
func TestReferenceExampleShowsTheDefaults(t *testing.T) {
	e, ctx, _ := setup(t, setupOpts{})

	ref := &esv1.ExternalService{}
	must(t, yaml.UnmarshalStrict([]byte(readReference(t)), ref))
	ref.Namespace = ns
	must(t, e.c.Create(ctx, ref))

	minimal := &esv1.ExternalService{
		ObjectMeta: metav1.ObjectMeta{Name: "minimal", Namespace: ns},
		Spec: esv1.ExternalServiceSpec{
			Backends:    []esv1.Backend{{Name: "server-1", Address: "10.0.0.10"}, {Name: "server-2", Address: "server-2.example.internal"}},
			Ports:       []esv1.ServicePort{{Name: "https", Port: 443}},
			HealthCheck: &esv1.HealthCheck{},
		},
	}
	must(t, e.c.Create(ctx, minimal))

	gotRef, gotMin := &esv1.ExternalService{}, &esv1.ExternalService{}
	must(t, e.c.Get(ctx, client.ObjectKeyFromObject(ref), gotRef))
	must(t, e.c.Get(ctx, client.ObjectKeyFromObject(minimal), gotMin))
	if !equality.Semantic.DeepEqual(gotRef.Spec, gotMin.Spec) {
		a, _ := yaml.Marshal(gotRef.Spec)
		b, _ := yaml.Marshal(gotMin.Spec)
		t.Fatalf("reference values differ from API defaults\nreference:\n%s\ndefaults:\n%s", a, b)
	}
}

// With every optional setting uncommented the reference must still be valid,
// including the CRD's CEL rules (loadBalancerIP needs type LoadBalancer).
func TestReferenceExampleOptionalSettingsAreValid(t *testing.T) {
	e, ctx, _ := setup(t, setupOpts{})
	full := uncommentOptional(readReference(t))
	full = strings.Replace(full, "    type: ClusterIP\n", "    type: LoadBalancer\n", 1)
	full = strings.Replace(full, "    type: TCP\n", "    type: HTTPS\n", 1) // tls requires HTTPS

	es := &esv1.ExternalService{}
	if err := yaml.UnmarshalStrict([]byte(full), es); err != nil {
		t.Fatalf("uncommented reference is not valid YAML for the type: %v\n%s", err, full)
	}
	if es.Spec.Ingress == nil || es.Spec.HTTPRoute == nil || es.Spec.HealthCheck.Headers == nil ||
		es.Spec.Ports[0].NodePort == 0 || es.Spec.DNSRefreshInterval == nil || es.Spec.Service.LoadBalancerClass == nil ||
		es.Spec.HealthCheck.TLS == nil || es.Spec.HealthCheck.TLS.CABundle == nil || es.Spec.HealthCheck.TLS.ClientCertificateSecretName == "" {
		t.Fatalf("uncommenting did not enable every optional setting: %+v", es.Spec)
	}
	es.Namespace = ns
	es.Name = "full-reference-all"
	if err := e.c.Create(ctx, es); err != nil {
		t.Fatalf("API server rejected the reference with all settings: %v", err)
	}
}

// Every example must be accepted by the API server.
func TestExamplesAreAccepted(t *testing.T) {
	e, ctx, _ := setup(t, setupOpts{})
	files, err := filepath.Glob(filepath.Join("..", "..", "..", "examples", "*.yaml"))
	must(t, err)
	if len(files) < 5 {
		t.Fatalf("expected at least 5 examples, found %d", len(files))
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		must(t, err)
		es := &esv1.ExternalService{}
		if err := yaml.UnmarshalStrict(raw, es); err != nil {
			t.Errorf("%s: %v", filepath.Base(f), err)
			continue
		}
		es.Namespace = ns
		if err := e.c.Create(context.Background(), es); err != nil {
			t.Errorf("%s rejected: %v", filepath.Base(f), err)
		}
	}
	_ = ctx
}
