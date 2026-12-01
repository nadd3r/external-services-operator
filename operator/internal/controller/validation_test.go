package controller

import (
	"context"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	esv1 "github.com/external-services/operator/api/v1alpha1"
)

// The fake client does not run API-server validation, so check the metadata
// of every generated object with the same validators the API server uses.
func TestGeneratedMetadataIsValid(t *testing.T) {
	es := newES()
	es.Name = "a-fairly-long-external-service-name-to-stress-limits"
	es.Spec.Backends = append(es.Spec.Backends, esv1.Backend{Name: "backend-with-a-long-name-xx", Address: "2001:db8::10"})
	es.Spec.Ingress = &esv1.IngressConfig{
		ClassName:   ptr.To("nginx"),
		Annotations: map[string]string{"cert-manager.io/cluster-issuer": "le"},
		Labels:      map[string]string{"team": "web"},
		Rules:       []esv1.IngressRule{{Host: "a.example.com"}},
	}
	h := newHarness(t, es, fakeResolver{"api.example.internal": {"10.0.0.21"}})
	h.reconcile()

	ctx := context.Background()
	var objs []client.Object
	var svcs corev1.ServiceList
	var slices discoveryv1.EndpointSliceList
	var cjs batchv1.CronJobList
	var ings networkingv1.IngressList
	for _, l := range []client.ObjectList{&svcs, &slices, &cjs, &ings} {
		if err := h.c.List(ctx, l); err != nil {
			t.Fatal(err)
		}
	}
	for i := range svcs.Items {
		objs = append(objs, &svcs.Items[i])
	}
	for i := range slices.Items {
		objs = append(objs, &slices.Items[i])
	}
	for i := range ings.Items {
		objs = append(objs, &ings.Items[i])
	}
	for i := range cjs.Items {
		objs = append(objs, &cjs.Items[i])
		tmpl := cjs.Items[i].Spec.JobTemplate
		check(t, "jobTemplate of "+cjs.Items[i].Name, "", tmpl.Labels, tmpl.Annotations)
		check(t, "podTemplate of "+cjs.Items[i].Name, "", tmpl.Spec.Template.Labels, tmpl.Spec.Template.Annotations)
	}
	if len(slices.Items) != 2 || len(cjs.Items) != 3 {
		t.Fatalf("expected 2 slices and 3 cronjobs, got %d and %d", len(slices.Items), len(cjs.Items))
	}
	for _, o := range objs {
		check(t, o.GetObjectKind().GroupVersionKind().Kind+" "+o.GetName(), o.GetName(), o.GetLabels(), o.GetAnnotations())
	}
	for _, cj := range cjs.Items {
		if len(cj.Name) > cronJobNameMax {
			t.Errorf("CronJob name %q longer than %d", cj.Name, cronJobNameMax)
		}
	}
}

func check(t *testing.T, what, name string, labels, annotations map[string]string) {
	t.Helper()
	var errs field.ErrorList
	if name != "" {
		for _, msg := range apivalidation.NameIsDNSSubdomain(name, false) {
			errs = append(errs, field.Invalid(field.NewPath("metadata", "name"), name, msg))
		}
	}
	errs = append(errs, metav1validation.ValidateLabels(labels, field.NewPath("metadata", "labels"))...)
	errs = append(errs, apivalidation.ValidateAnnotations(annotations, field.NewPath("metadata", "annotations"))...)
	for _, e := range errs {
		t.Errorf("%s: %v", what, e)
	}
}
