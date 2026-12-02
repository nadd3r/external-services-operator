package controller

import (
	"context"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	esv1 "github.com/external-services/operator/api/v1alpha1"
	"github.com/external-services/operator/internal/config"
)

func probePod(t *testing.T, h *harness) corev1.PodSpec {
	t.Helper()
	cj := &batchv1.CronJob{}
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "legacy-api-hc-primary"}, cj); err != nil {
		t.Fatal(err)
	}
	return cj.Spec.JobTemplate.Spec.Template.Spec
}

func args(p corev1.PodSpec) string { return strings.Join(p.Containers[0].Args, " ") }

func TestProbeTLSFromResource(t *testing.T) {
	es := newES() // HTTPS check
	es.Spec.Backends = es.Spec.Backends[:1]
	es.Spec.HealthCheck.TLS = &esv1.HealthCheckTLS{
		CABundle:                    &esv1.CABundleSource{SecretName: "corp-ca", Key: "root.pem"},
		ClientCertificateSecretName: "probe-client",
	}
	h := newHarness(t, es, fakeResolver{})
	h.r.Config.Probe.DefaultCABundle = &esv1.CABundleSource{ConfigMapName: "org-bundle"} // must not be used
	h.reconcile()
	p := probePod(t, h)

	if len(p.Volumes) != 2 {
		t.Fatalf("want CA and client-cert volumes, got %+v", p.Volumes)
	}
	ca := p.Volumes[0].Secret
	if ca == nil || ca.SecretName != "corp-ca" || ca.Items[0].Key != "root.pem" || !*ca.Optional || *ca.DefaultMode != 0o440 {
		t.Errorf("CA volume: %+v", p.Volumes[0])
	}
	cc := p.Volumes[1].Secret
	if cc == nil || cc.SecretName != "probe-client" || cc.Items[0].Key != "tls.crt" || cc.Items[1].Key != "tls.key" {
		t.Errorf("client cert volume: %+v", p.Volumes[1])
	}
	for _, m := range p.Containers[0].VolumeMounts {
		if !m.ReadOnly {
			t.Errorf("mount %s must be read-only", m.Name)
		}
	}
	a := args(p)
	for _, want := range []string{"--ca-file=/etc/external-services/ca/ca.crt", `--ca-source=Secret "corp-ca" key "root.pem"`,
		"--cert-file=/etc/external-services/client-cert/tls.crt", "--key-file=/etc/external-services/client-cert/tls.key", `--cert-source=Secret "probe-client"`} {
		if !strings.Contains(a, want) {
			t.Errorf("args %q missing %q", a, want)
		}
	}
	if strings.Contains(a, "--ca-optional") || strings.Contains(a, "org-bundle") {
		t.Errorf("an explicit CA must be required and replace the default: %s", a)
	}
	if p.SecurityContext.FSGroup == nil || *p.SecurityContext.FSGroup != 65532 {
		t.Errorf("fsGroup needed to read 0440 secret files")
	}
}

func TestProbeTLSDefaultBundle(t *testing.T) {
	es := newES()
	es.Spec.Backends = es.Spec.Backends[:1]
	h := newHarness(t, es, fakeResolver{})
	h.r.Config.Probe.DefaultCABundle = &esv1.CABundleSource{ConfigMapName: "org-bundle", Key: "trust-bundle.pem"}
	h.reconcile()
	p := probePod(t, h)
	if len(p.Volumes) != 1 || p.Volumes[0].ConfigMap == nil || p.Volumes[0].ConfigMap.Name != "org-bundle" || !*p.Volumes[0].ConfigMap.Optional {
		t.Fatalf("default bundle volume: %+v", p.Volumes)
	}
	if a := args(p); !strings.Contains(a, "--ca-optional") || !strings.Contains(a, `ConfigMap "org-bundle" key "trust-bundle.pem"`) {
		t.Errorf("default bundle must be optional: %s", a)
	}

	// Not used with insecureSkipVerify, or for non-HTTPS checks.
	for _, mutate := range []func(*esv1.HealthCheck){
		func(hc *esv1.HealthCheck) { hc.InsecureSkipVerify = true },
		func(hc *esv1.HealthCheck) { hc.Type = esv1.HealthCheckHTTP },
		func(hc *esv1.HealthCheck) { hc.Type = esv1.HealthCheckTCP },
	} {
		hc := resolvedHealthCheck(es)
		mutate(&hc)
		if v, m, a := probeTLS(hc, h.r.Config.Probe); len(v)+len(m)+len(a) != 0 {
			t.Errorf("unexpected TLS wiring for %+v: %v %v", hc.Type, v, a)
		}
	}
	// Default key is ca.crt.
	v, _, _ := probeTLS(esv1.HealthCheck{Type: esv1.HealthCheckHTTPS}, config.ProbePod{DefaultCABundle: &esv1.CABundleSource{SecretName: "s"}})
	if v[0].Secret.Items[0].Key != "ca.crt" {
		t.Errorf("default key: %+v", v[0].Secret.Items)
	}
}

// Upgrading the operator must not change existing backends' config hash
// (that would reset their health): with no tls set, the hash is the same as
// the one computed before TLS support existed.
func TestConfigHashUnchangedWithoutTLS(t *testing.T) {
	b := esv1.Backend{Name: "a", Address: "10.0.0.1"}
	hc := resolvedHealthCheck(newES())
	before := shortHash(struct {
		Address string
		Type    esv1.HealthCheckType
		Port    int32
		Path    string
		Method  string
		Host    string
		Headers map[string]string
		Expect  string
		TLSSkip bool
		Timeout int32
	}{b.Address, hc.Type, hc.Port, hc.Path, hc.Method, hc.Host, hc.Headers, hc.ExpectedStatus, hc.InsecureSkipVerify, hc.TimeoutSeconds})
	if got := backendConfigHash(b, hc); got != before {
		t.Fatalf("hash changed for a backend without tls: %s != %s", got, before)
	}
	hc.TLS = &esv1.HealthCheckTLS{ClientCertificateSecretName: "x"}
	if backendConfigHash(b, hc) == before {
		t.Error("changing TLS settings must change the hash")
	}
}

// Changing TLS settings on a healthy backend keeps it serving (same rules as
// other check edits) but makes the new check's results count.
func TestTLSChangeKeepsServing(t *testing.T) {
	ctx := context.Background()
	es := newES()
	es.Spec.Backends = es.Spec.Backends[:1]
	h := newHarness(t, es, fakeResolver{})
	h.reconcile()
	h.finishJob("primary", true)
	h.reconcile()
	cur := h.es()
	cur.Spec.HealthCheck.TLS = &esv1.HealthCheckTLS{CABundle: &esv1.CABundleSource{ConfigMapName: "corp-ca"}}
	if err := h.c.Update(ctx, cur); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if !h.sliceReadiness("legacy-api-ipv4")["10.0.0.10"] {
		t.Error("adding a CA bundle must not take a healthy backend out of service")
	}
	if !strings.Contains(args(probePod(t, h)), "corp-ca") {
		t.Error("CronJob not updated with the CA bundle")
	}
}
