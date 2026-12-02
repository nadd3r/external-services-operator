//go:build integration

package integration

import (
	"context"
	"fmt"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	esv1 "github.com/external-services/operator/api/v1alpha1"
	"github.com/external-services/operator/internal/controller"
)

func tlsES(name string, hc esv1.HealthCheck) *esv1.ExternalService {
	return &esv1.ExternalService{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: esv1.ExternalServiceSpec{
			Backends:    []esv1.Backend{{Name: "origin-a", Address: "192.0.2.10"}},
			Ports:       []esv1.ServicePort{{Name: "https", Port: 443}},
			HealthCheck: &hc,
		},
	}
}

// The CRD's TLS validation rules are enforced by the API server.
func TestTLSValidationRules(t *testing.T) {
	e, ctx, _ := setup(t, setupOpts{})
	ca := &esv1.CABundleSource{ConfigMapName: "corp-ca"}
	cases := []struct {
		name, wantErr string
		hc            esv1.HealthCheck
	}{
		{"tls-on-tcp", "tls requires type HTTPS", esv1.HealthCheck{Type: esv1.HealthCheckTCP, TLS: &esv1.HealthCheckTLS{CABundle: ca}}},
		{"ca-and-skip", "no effect with insecureSkipVerify", esv1.HealthCheck{Type: esv1.HealthCheckHTTPS, InsecureSkipVerify: true, TLS: &esv1.HealthCheckTLS{CABundle: ca}}},
		{"both-sources", "exactly one of configMapName or secretName", esv1.HealthCheck{Type: esv1.HealthCheckHTTPS, TLS: &esv1.HealthCheckTLS{CABundle: &esv1.CABundleSource{ConfigMapName: "a", SecretName: "b"}}}},
		{"no-source", "exactly one of configMapName or secretName", esv1.HealthCheck{Type: esv1.HealthCheckHTTPS, TLS: &esv1.HealthCheckTLS{CABundle: &esv1.CABundleSource{Key: "ca.crt"}}}},
	}
	for _, c := range cases {
		err := e.c.Create(ctx, tlsES(c.name, c.hc))
		if err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s: want error containing %q, got %v", c.name, c.wantErr, err)
		}
	}
	// Client certificate alone (public server cert, mTLS) is valid.
	if err := e.c.Create(ctx, tlsES("mtls-only", esv1.HealthCheck{Type: esv1.HealthCheckHTTPS,
		TLS: &esv1.HealthCheckTLS{ClientCertificateSecretName: "probe-client"}})); err != nil {
		t.Errorf("client certificate without CA bundle should be valid: %v", err)
	}
}

// The operator's probe pod template with TLS volumes is accepted by the API
// server: the CronJob is created and the Job controller creates the
// first-check pod with the mounts, even though the Secret and ConfigMap
// don't exist (the volumes are optional).
func TestTLSProbePodIsAccepted(t *testing.T) {
	e, ctx, _ := setup(t, setupOpts{})
	es := tlsES("internal-api", esv1.HealthCheck{Type: esv1.HealthCheckHTTPS, Path: "/healthz", TLS: &esv1.HealthCheckTLS{
		CABundle:                    &esv1.CABundleSource{SecretName: "corp-ca", Key: "root.pem"},
		ClientCertificateSecretName: "probe-client",
	}})
	must(t, e.c.Create(ctx, es))

	e.eventually("CronJob with TLS volumes", func() error {
		cj := &batchv1.CronJob{}
		if err := e.c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "internal-api-hc-origin-a"}, cj); err != nil {
			return err
		}
		if n := len(cj.Spec.JobTemplate.Spec.Template.Spec.Volumes); n != 2 {
			return fmt.Errorf("%d volumes", n)
		}
		return nil
	})
	e.eventually("first-check pod created with the CA and client-cert mounts", func() error {
		var pods corev1.PodList
		if err := e.c.List(context.Background(), &pods, client.InNamespace(ns),
			client.MatchingLabels{controller.LabelName: "internal-api"}); err != nil {
			return err
		}
		for _, p := range pods.Items {
			var paths []string
			for _, m := range p.Spec.Containers[0].VolumeMounts {
				if !strings.HasPrefix(m.MountPath, "/var/run/secrets") {
					paths = append(paths, m.MountPath)
				}
			}
			if len(paths) == 2 {
				return nil
			}
			return fmt.Errorf("pod %s mounts %v", p.Name, paths)
		}
		return fmt.Errorf("no probe pod yet")
	})
}
