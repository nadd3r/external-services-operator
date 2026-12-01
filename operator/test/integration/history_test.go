//go:build integration

package integration

import (
	"context"
	"fmt"
	"os"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	esv1 "github.com/external-services/operator/api/v1alpha1"
	"github.com/external-services/operator/internal/controller"
)

// The real CronJob controller prunes finished Jobs to the default limits
// (1 successful, 2 failed), and a failureThreshold of 3 is still reached
// because each result is counted before it is pruned. When the backend
// recovers, the operator deletes the failed Jobs. With OPERATOR_CLUSTERROLE
// set, the operator runs with only the chart's RBAC.
func TestJobHistoryIsPrunedToLimits(t *testing.T) {
	e, ctx, _ := setup(t, setupOpts{clusterRole: os.Getenv("OPERATOR_CLUSTERROLE")})
	es := &esv1.ExternalService{
		ObjectMeta: metav1.ObjectMeta{Name: "docs-site", Namespace: ns},
		Spec: esv1.ExternalServiceSpec{
			Backends:    []esv1.Backend{{Name: "origin-a", Address: "192.0.2.10"}},
			Ports:       []esv1.ServicePort{{Name: "http", Port: 80}},
			HealthCheck: &esv1.HealthCheck{Type: esv1.HealthCheckHTTP, FailureThreshold: 3},
		},
	}
	must(t, e.c.Create(ctx, es))

	finished := func() (succeeded, failed int, err error) {
		var jobs batchv1.JobList
		if err := e.c.List(context.Background(), &jobs, client.InNamespace(ns),
			client.MatchingLabels{controller.LabelBackend: "origin-a"}); err != nil {
			return 0, 0, err
		}
		for _, j := range jobs.Items {
			for _, c := range j.Status.Conditions {
				if c.Status != "True" {
					continue
				}
				switch c.Type {
				case batchv1.JobComplete:
					succeeded++
				case batchv1.JobFailed:
					failed++
				}
			}
		}
		return succeeded, failed, nil
	}
	waitFor := func(health esv1.BackendHealth, failures int32) {
		t.Helper()
		e.eventually(fmt.Sprintf("origin-a %s with %d failures counted", health, failures), func() error {
			got := &esv1.ExternalService{}
			if err := e.c.Get(context.Background(), client.ObjectKeyFromObject(es), got); err != nil {
				return err
			}
			if len(got.Status.Backends) == 0 {
				return fmt.Errorf("no status")
			}
			b := got.Status.Backends[0]
			if b.Health != health || b.ConsecutiveFailures != failures {
				return fmt.Errorf("health %s failures %d", b.Health, b.ConsecutiveFailures)
			}
			return nil
		})
	}

	cj := &batchv1.CronJob{}
	e.eventually("CronJob with default history limits", func() error {
		if err := e.c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "docs-site-hc-origin-a"}, cj); err != nil {
			return err
		}
		if *cj.Spec.SuccessfulJobsHistoryLimit != 1 || *cj.Spec.FailedJobsHistoryLimit != 2 {
			return fmt.Errorf("limits %d/%d", *cj.Spec.SuccessfulJobsHistoryLimit, *cj.Spec.FailedJobsHistoryLimit)
		}
		return nil
	})

	// Two successes: the first-check Job and one more. Only 1 is kept.
	e.passInitialCheck("origin-a")
	waitFor(esv1.HealthHealthy, 0)
	e.runCheck("origin-a", true)
	e.eventually("successful Jobs pruned to 1", func() error {
		s, _, err := finished()
		if err != nil || s != 1 {
			return fmt.Errorf("%d successful jobs (err %v)", s, err)
		}
		return nil
	})

	// Three failures with only 2 failed Jobs kept: the third must still
	// mark the backend unhealthy.
	for i := int32(1); i <= 3; i++ {
		e.runCheck("origin-a", false)
		want := esv1.HealthHealthy
		if i == 3 {
			want = esv1.HealthUnhealthy
		}
		waitFor(want, i)
	}
	e.eventually("failed Jobs pruned to 2, successful still 1", func() error {
		s, f, err := finished()
		if err != nil || s != 1 || f != 2 {
			return fmt.Errorf("%d successful, %d failed (err %v)", s, f, err)
		}
		return nil
	})
	e.eventually("origin-a out of the EndpointSlice rotation", func() error {
		return e.expectReady(map[string]bool{"192.0.2.10": false})
	})

	// Recovery (successThreshold 1): failed Jobs and their pods are deleted.
	e.runCheck("origin-a", true)
	waitFor(esv1.HealthHealthy, 0)
	e.eventually("failed Jobs deleted after recovery", func() error {
		s, f, err := finished()
		if err != nil || f != 0 || s != 1 {
			return fmt.Errorf("%d successful, %d failed (err %v)", s, f, err)
		}
		return nil
	})
	e.eventually("failed probe pods deleted with their Jobs", func() error {
		var pods corev1.PodList
		if err := e.c.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{controller.LabelBackend: "origin-a"}); err != nil {
			return err
		}
		for _, p := range pods.Items {
			if p.Status.Phase == corev1.PodFailed && p.DeletionTimestamp.IsZero() {
				return fmt.Errorf("failed pod %s still present", p.Name)
			}
		}
		return nil
	})
	e.eventually("origin-a back in rotation", func() error {
		return e.expectReady(map[string]bool{"192.0.2.10": true})
	})
}
