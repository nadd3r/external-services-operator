package controller

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	esv1 "github.com/external-services/operator/api/v1alpha1"
	"github.com/external-services/operator/internal/config"
)

// ------------------------------------------------------- evaluateHealth

func results(outcomes ...bool) []checkResult {
	// outcomes are oldest first
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	out := make([]checkResult, len(outcomes))
	for i, ok := range outcomes {
		created := base.Add(time.Duration(i) * time.Minute)
		out[i] = checkResult{JobName: fmt.Sprintf("j%02d", i), Created: created, Finished: created.Add(5 * time.Second), Success: ok}
	}
	return out
}

func TestEvaluateHealth(t *testing.T) {
	H, U, X := esv1.HealthHealthy, esv1.HealthUnhealthy, esv1.HealthUnknown
	cases := []struct {
		name   string
		prev   esv1.BackendHealth
		res    []checkResult
		ft, st int32
		want   esv1.BackendHealth
	}{
		{"no results stays unknown", "", nil, 3, 1, X},
		{"first success", "", results(true), 3, 1, H},
		{"one failure keeps healthy", H, results(true, false), 3, 1, H},
		{"two failures keeps healthy", H, results(true, false, false), 3, 1, H},
		{"three failures -> unhealthy", H, results(true, false, false, false), 3, 1, U},
		{"failures interrupted by success", H, results(false, false, true, false, false), 3, 1, H},
		{"recovery needs success threshold", U, results(false, false, false, true), 3, 2, U},
		{"recovery after threshold", U, results(false, false, false, true, true), 3, 2, H},
		{"unknown with few failures stays unknown", "", results(false), 3, 1, X},
		{"unknown reaches failure threshold", "", results(false, false, false), 3, 1, U},
		{"unchecked counts as healthy when checks start", esv1.HealthUnchecked, results(false), 3, 1, H},
		{"unknown needs success threshold", "", results(true), 3, 2, X},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Shuffle order to prove sorting works.
			res := append([]checkResult(nil), c.res...)
			for i, j := 0, len(res)-1; i < j; i, j = i+1, j-1 {
				res[i], res[j] = res[j], res[i]
			}
			got, _ := evaluateHealth(healthState{Health: c.prev}, res, c.ft, c.st)
			if got.Health != c.want {
				t.Fatalf("got %s want %s", got.Health, c.want)
			}
		})
	}
}

// Each result is counted once, so health keeps working when Jobs are pruned
// right after being counted (history smaller than the thresholds).
func TestEvaluateHealthWithPrunedHistory(t *testing.T) {
	all := results(true, false, false, false, true, true)
	st := healthState{Health: esv1.HealthUnknown}
	var health []esv1.BackendHealth
	for i := range all {
		// Only the newest Job of each outcome survives (history limit 1).
		visible := []checkResult{all[i]}
		for j := i - 1; j >= 0; j-- {
			if all[j].Success != all[i].Success {
				visible = append(visible, all[j])
				break
			}
		}
		st, _ = evaluateHealth(st, visible, 3, 2)
		health = append(health, st.Health)
	}
	want := []esv1.BackendHealth{esv1.HealthUnknown, esv1.HealthUnknown, esv1.HealthUnknown, esv1.HealthUnhealthy, esv1.HealthUnhealthy, esv1.HealthHealthy}
	if fmt.Sprint(health) != fmt.Sprint(want) {
		t.Fatalf("health over time %v, want %v", health, want)
	}
	if st.Successes != 2 || st.Failures != 0 {
		t.Errorf("counters %d/%d", st.Successes, st.Failures)
	}
}

// Results already counted are never counted again, even if seen again.
func TestEvaluateHealthCountsOnce(t *testing.T) {
	res := results(false, false)
	st, latest := evaluateHealth(healthState{Health: esv1.HealthHealthy}, res, 3, 1)
	if st.Failures != 2 || latest == nil || latest.JobName != "j01" {
		t.Fatalf("first pass: %+v latest %+v", st, latest)
	}
	again, latest := evaluateHealth(st, res, 3, 1)
	if again.Failures != 2 || again.Health != esv1.HealthHealthy || latest != nil {
		t.Fatalf("recounted: %+v latest %+v", again, latest)
	}
	// Same finish second: ordered by name, both counted.
	tie := []checkResult{
		{JobName: "b", Finished: res[1].Finished.Add(time.Minute)},
		{JobName: "a", Finished: res[1].Finished.Add(time.Minute)},
	}
	third, latest := evaluateHealth(again, tie, 3, 1)
	if third.Health != esv1.HealthUnhealthy || third.Failures != 4 || latest.JobName != "b" {
		t.Fatalf("tie handling: %+v latest %+v", third, latest)
	}
}

func TestCronJobNameLength(t *testing.T) {
	long := "a-very-long-external-service-name-that-goes-on-and-on"
	n := cronJobName(long, "backend-number-one")
	if len(n) > cronJobNameMax {
		t.Fatalf("name too long: %d %s", len(n), n)
	}
	if cronJobName(long, "backend-number-one") != n {
		t.Fatal("name not stable")
	}
	if cronJobName(long, "backend-number-two") == n {
		t.Fatal("names collide")
	}
	if got := cronJobName("web", "a"); got != "web-hc-a" {
		t.Fatalf("short name changed: %s", got)
	}
}

// ------------------------------------------------------------ reconcile

type fakeResolver map[string][]string

func (f fakeResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	ips, ok := f[host]
	if !ok {
		return nil, errors.New("no such host")
	}
	var out []net.IPAddr
	for _, s := range ips {
		out = append(out, net.IPAddr{IP: net.ParseIP(s)})
	}
	return out, nil
}

type harness struct {
	t   *testing.T
	c   client.Client
	r   *ExternalServiceReconciler
	key types.NamespacedName
	n   int
}

func newHarness(t *testing.T, es *esv1.ExternalService, resolver fakeResolver) *harness {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = esv1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(es).
		WithStatusSubresource(&esv1.ExternalService{}).
		Build()
	cfg := config.Default()
	cfg.Probe.Image = "example/operator:test"
	return &harness{
		t: t, c: c,
		key: client.ObjectKeyFromObject(es),
		r:   &ExternalServiceReconciler{Client: c, APIReader: c, Scheme: scheme, Config: cfg, Resolver: resolver},
	}
}

func (h *harness) reconcile() ctrl.Result {
	h.t.Helper()
	res, err := h.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: h.key})
	if err != nil {
		h.t.Fatalf("reconcile: %v", err)
	}
	return res
}

func (h *harness) es() *esv1.ExternalService {
	h.t.Helper()
	es := &esv1.ExternalService{}
	if err := h.c.Get(context.Background(), h.key, es); err != nil {
		h.t.Fatal(err)
	}
	return es
}

// finishJob simulates the CronJob controller running a probe for a backend.
func (h *harness) finishJob(backend string, success bool) {
	h.t.Helper()
	es := h.es()
	var hash string
	for _, b := range es.Status.Backends {
		if b.Name == backend {
			hash = b.ConfigHash
		}
	}
	h.n++
	cond := batchv1.JobFailed
	if success {
		cond = batchv1.JobComplete
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:              fmt.Sprintf("%s-%d", cronJobName(es.Name, backend), h.n),
			Namespace:         es.Namespace,
			CreationTimestamp: metav1.NewTime(time.Date(2026, 1, 1, 0, h.n, 0, 0, time.UTC)),
			Labels: map[string]string{
				LabelManagedBy: ManagedByValue, LabelName: es.Name,
				LabelBackend: backend, LabelConfigHash: hash,
			},
		},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{
			Type: cond, Status: corev1.ConditionTrue,
			LastTransitionTime: metav1.NewTime(time.Date(2026, 1, 1, 0, h.n, 5, 0, time.UTC)),
		}}},
	}
	// Owned by the backend's CronJob, as the CronJob controller does.
	cj := &batchv1.CronJob{}
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: es.Namespace, Name: cronJobName(es.Name, backend)}, cj); err == nil {
		job.OwnerReferences = []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "CronJob", Name: cj.Name, UID: cj.UID, Controller: ptr.To(true)}}
	}
	if err := h.c.Create(context.Background(), job); err != nil {
		h.t.Fatal(err)
	}
	// Termination message as written by the probe.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-pod", Namespace: es.Namespace,
			Labels: map[string]string{batchv1.JobNameLabel: job.Name}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: "probe",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				Message: map[bool]string{true: "TCP connect succeeded", false: "TCP connect failed: refused"}[success],
			}},
		}}},
	}
	if err := h.c.Create(context.Background(), pod); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) sliceReadiness(name string) map[string]bool {
	h.t.Helper()
	s := &discoveryv1.EndpointSlice{}
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: h.key.Namespace, Name: name}, s); err != nil {
		h.t.Fatalf("get slice %s: %v", name, err)
	}
	out := map[string]bool{}
	for _, e := range s.Endpoints {
		out[e.Addresses[0]] = *e.Conditions.Ready
	}
	return out
}

func newES() *esv1.ExternalService {
	return &esv1.ExternalService{
		ObjectMeta: metav1.ObjectMeta{Name: "legacy-api", Namespace: "apps", Generation: 1, UID: "uid-1"},
		Spec: esv1.ExternalServiceSpec{
			Backends: []esv1.Backend{
				{Name: "primary", Address: "10.0.0.10"},
				{Name: "secondary", Address: "api.example.internal"},
			},
			Ports: []esv1.ServicePort{{Name: "https", Port: 443, TargetPort: 8443}},
			HealthCheck: &esv1.HealthCheck{
				Type: esv1.HealthCheckHTTPS, Path: "/healthz", FailureThreshold: 2, SuccessThreshold: 1,
			},
			Service: esv1.ServiceConfig{Type: corev1.ServiceTypeLoadBalancer, LoadBalancerIP: "192.168.50.10"},
		},
	}
}

func TestReconcileLifecycle(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, newES(), fakeResolver{"api.example.internal": {"10.0.0.21", "10.0.0.22"}})

	res := h.reconcile()
	if res.RequeueAfter != 60*time.Second {
		t.Errorf("hostname backend should requeue at DNS refresh interval, got %s", res.RequeueAfter)
	}

	// Service: selector-less LoadBalancer with mapped ports.
	svc := &corev1.Service{}
	if err := h.c.Get(ctx, h.key, svc); err != nil {
		t.Fatal(err)
	}
	if svc.Spec.Selector != nil || svc.Spec.Type != corev1.ServiceTypeLoadBalancer ||
		svc.Spec.Ports[0].TargetPort.IntVal != 8443 || svc.Spec.LoadBalancerIP != "192.168.50.10" { //nolint:staticcheck
		t.Errorf("unexpected service spec: %+v", svc.Spec)
	}
	if svc.Spec.ExternalTrafficPolicy != corev1.ServiceExternalTrafficPolicyCluster {
		t.Errorf("externalTrafficPolicy must be Cluster for external endpoints")
	}

	// EndpointSlice: all three IPs, ready while health is unknown.
	slice := &discoveryv1.EndpointSlice{}
	if err := h.c.Get(ctx, types.NamespacedName{Namespace: "apps", Name: "legacy-api-ipv4"}, slice); err != nil {
		t.Fatal(err)
	}
	if slice.Labels[discoveryv1.LabelServiceName] != "legacy-api" || slice.Labels[discoveryv1.LabelManagedBy] != EndpointSliceManagedBy {
		t.Errorf("slice labels wrong: %v", slice.Labels)
	}
	if *slice.Ports[0].Port != 8443 {
		t.Errorf("slice port should be targetPort")
	}
	// Nothing is ready before the first successful check.
	want := map[string]bool{"10.0.0.10": false, "10.0.0.21": false, "10.0.0.22": false}
	if got := h.sliceReadiness("legacy-api-ipv4"); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("initial readiness %v want %v", got, want)
	}
	es0 := h.es()
	if es0.Status.State != esv1.StatePending {
		t.Errorf("state = %s, want Pending", es0.Status.State)
	}
	if c := meta.FindStatusCondition(es0.Status.Conditions, ConditionReady); c == nil || c.Reason != "AwaitingHealthChecks" {
		t.Errorf("Ready condition: %+v", c)
	}
	if c := meta.FindStatusCondition(es0.Status.Conditions, ConditionDegraded); c == nil || c.Status != metav1.ConditionFalse {
		t.Errorf("waiting for checks is not Degraded: %+v", c)
	}

	// An immediate check Job exists per backend, owned by its CronJob,
	// and another reconcile does not start a second one.
	var jobs batchv1.JobList
	_ = h.c.List(ctx, &jobs, client.InNamespace("apps"))
	if len(jobs.Items) != 2 {
		t.Fatalf("want 2 initial check jobs, got %d", len(jobs.Items))
	}
	for _, j := range jobs.Items {
		if j.Annotations[AnnotationInitialCheck] != "true" || len(j.OwnerReferences) != 1 || j.OwnerReferences[0].Kind != "CronJob" {
			t.Errorf("initial job %s: annotations %v owners %v", j.Name, j.Annotations, j.OwnerReferences)
		}
		if len(j.Name) > 63 {
			t.Errorf("job name too long: %s", j.Name)
		}
	}
	h.reconcile()
	_ = h.c.List(ctx, &jobs, client.InNamespace("apps"))
	if len(jobs.Items) != 2 {
		t.Fatalf("reconcile started duplicate initial checks: %d jobs", len(jobs.Items))
	}

	// One CronJob per backend, running the probe.
	var cjs batchv1.CronJobList
	_ = h.c.List(ctx, &cjs, client.InNamespace("apps"))
	if len(cjs.Items) != 2 {
		t.Fatalf("want 2 cronjobs, got %d", len(cjs.Items))
	}
	cj := &batchv1.CronJob{}
	_ = h.c.Get(ctx, types.NamespacedName{Namespace: "apps", Name: "legacy-api-hc-primary"}, cj)
	args := fmt.Sprint(cj.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Args)
	for _, a := range []string{"probe", "--type=HTTPS", "--address=10.0.0.10", "--port=8443", "--path=/healthz"} {
		if !contains(cj.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Args, a) {
			t.Errorf("probe args %s missing %s", args, a)
		}
	}
	if *cj.Spec.SuccessfulJobsHistoryLimit != 1 || *cj.Spec.FailedJobsHistoryLimit != 2 {
		t.Errorf("default history limits want 1/2, got %d/%d", *cj.Spec.SuccessfulJobsHistoryLimit, *cj.Spec.FailedJobsHistoryLimit)
	}

	// primary fails its first check: stays unavailable. secondary passes and
	// starts receiving traffic on its own.
	h.finishJob("primary", false)
	h.finishJob("secondary", true)
	h.reconcile()
	got0 := h.sliceReadiness("legacy-api-ipv4")
	if got0["10.0.0.10"] || !got0["10.0.0.21"] || !got0["10.0.0.22"] {
		t.Errorf("after first results want only secondary ready, got %v", got0)
	}
	if s := h.es().Status.State; s != esv1.StateHealthy {
		t.Errorf("one serving + one pending backend should be Healthy, got %s", s)
	}

	// primary passes: ready. Then one failure must not drop it (threshold 2).
	h.finishJob("primary", true)
	h.reconcile()
	if !h.sliceReadiness("legacy-api-ipv4")["10.0.0.10"] {
		t.Error("primary should be ready after its first success")
	}
	h.finishJob("primary", false)
	h.reconcile()
	if !h.sliceReadiness("legacy-api-ipv4")["10.0.0.10"] {
		t.Error("one failure must not mark the backend unready")
	}

	// primary fails again: unready, secondary unaffected.
	h.finishJob("primary", false)
	h.reconcile()
	got := h.sliceReadiness("legacy-api-ipv4")
	if got["10.0.0.10"] || !got["10.0.0.21"] || !got["10.0.0.22"] {
		t.Errorf("after 2 failures want primary unready only, got %v", got)
	}
	es := h.es()
	if es.Status.ReadyBackends != "1/2" || es.Status.State != esv1.StateDegraded {
		t.Errorf("readyBackends = %s, state = %s", es.Status.ReadyBackends, es.Status.State)
	}
	if c := meta.FindStatusCondition(es.Status.Conditions, ConditionDegraded); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("Degraded should be true: %+v", c)
	}
	if c := meta.FindStatusCondition(es.Status.Conditions, ConditionReady); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("Ready should stay true with one healthy backend: %+v", c)
	}
	if es.Status.Backends[0].Health != esv1.HealthUnhealthy || es.Status.Backends[0].LastCheckMessage == "" {
		t.Errorf("primary status: %+v", es.Status.Backends[0])
	}

	// primary recovers.
	h.finishJob("primary", true)
	h.reconcile()
	if !h.sliceReadiness("legacy-api-ipv4")["10.0.0.10"] {
		t.Error("primary should be ready again after a success")
	}

	// DNS failure keeps the last known addresses.
	h.r.Resolver = fakeResolver{}
	h.reconcile()
	if len(h.sliceReadiness("legacy-api-ipv4")) != 3 {
		t.Error("DNS failure should keep cached addresses")
	}
	h.r.Resolver = fakeResolver{"api.example.internal": {"10.0.0.21", "10.0.0.22"}}

	// Remove a backend and add an Ingress; then remove the Ingress.
	es = h.es()
	es.Spec.Backends = es.Spec.Backends[:1]
	es.Spec.Ingress = &esv1.IngressConfig{
		ClassName: ptr.To("nginx"),
		Rules:     []esv1.IngressRule{{Host: "legacy.example.com"}},
	}
	if err := h.c.Update(ctx, es); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	_ = h.c.List(ctx, &cjs, client.InNamespace("apps"))
	if len(cjs.Items) != 1 {
		t.Errorf("stale cronjob not removed, have %d", len(cjs.Items))
	}
	if n := len(h.sliceReadiness("legacy-api-ipv4")); n != 1 {
		t.Errorf("slice should only contain primary, has %d", n)
	}
	ing := &networkingv1.Ingress{}
	if err := h.c.Get(ctx, h.key, ing); err != nil {
		t.Fatalf("ingress not created: %v", err)
	}
	if ing.Spec.Rules[0].HTTP.Paths[0].Backend.Service.Port.Number != 443 {
		t.Errorf("ingress should target service port 443")
	}

	es = h.es()
	es.Spec.Ingress = nil
	_ = h.c.Update(ctx, es)
	h.reconcile()
	if err := h.c.Get(ctx, h.key, ing); !apierrors.IsNotFound(err) {
		t.Errorf("ingress should be deleted, got %v", err)
	}

	// Draining a backend marks it unready without a CronJob.
	es = h.es()
	es.Spec.Backends[0].Enabled = ptr.To(false)
	_ = h.c.Update(ctx, es)
	h.reconcile()
	if h.sliceReadiness("legacy-api-ipv4")["10.0.0.10"] {
		t.Error("disabled backend must be unready")
	}
	_ = h.c.List(ctx, &cjs, client.InNamespace("apps"))
	if len(cjs.Items) != 0 {
		t.Errorf("disabled backend should have no cronjob")
	}
	if c := meta.FindStatusCondition(h.es().Status.Conditions, ConditionReady); c.Status != metav1.ConditionFalse {
		t.Errorf("no ready backends -> Ready=False, got %s", c.Status)
	}
	if st := h.es().Status.State; st != esv1.StateUnavailable {
		t.Errorf("state = %s, want Unavailable", st)
	}
}

func TestHTTPRouteWithoutGatewayAPI(t *testing.T) {
	es := newES()
	es.Spec.Backends = es.Spec.Backends[:1]
	es.Spec.HTTPRoute = &esv1.HTTPRouteConfig{ParentRefs: []esv1.ParentReference{{Name: "gw"}}}
	h := newHarness(t, es, fakeResolver{})
	if _, err := h.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: h.key}); err == nil {
		t.Fatal("expected an error when HTTPRoute API is missing")
	}
	c := meta.FindStatusCondition(h.es().Status.Conditions, ConditionReady)
	if c == nil || c.Reason != "ReconcileError" {
		t.Fatalf("expected ReconcileError condition, got %+v", c)
	}
	// The Service and EndpointSlice are still created.
	if err := h.c.Get(context.Background(), h.key, &corev1.Service{}); err != nil {
		t.Fatal(err)
	}
}

func TestHTTPRouteSpec(t *testing.T) {
	es := newES()
	es.Spec.HTTPRoute = &esv1.HTTPRouteConfig{
		ParentRefs: []esv1.ParentReference{{Name: "public", Namespace: "gateways", SectionName: "https"}},
		Hostnames:  []string{"legacy.example.com"},
	}
	spec := desiredHTTPRouteSpec(es)
	route := newHTTPRoute()
	route.Object["spec"] = spec
	// Must be deep-copyable (unstructured requires JSON-compatible types).
	_ = route.DeepCopy()
	got := fmt.Sprint(spec)
	for _, s := range []string{"public", "gateways", "PathPrefix", "legacy-api", "443"} {
		if !strings.Contains(got, s) {
			t.Errorf("route spec %s missing %s", got, s)
		}
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func TestReconcileIsIdempotent(t *testing.T) {
	ctx := context.Background()
	es := newES()
	es.Spec.Ingress = &esv1.IngressConfig{Rules: []esv1.IngressRule{{Host: "a.example.com"}}, Annotations: map[string]string{"x": "y"}}
	h := newHarness(t, es, fakeResolver{"api.example.internal": {"10.0.0.21"}})
	h.reconcile()
	h.finishJob("primary", true)
	h.reconcile()

	versions := func() map[string]string {
		out := map[string]string{}
		objs := map[string]client.Object{
			"svc": &corev1.Service{}, "ing": &networkingv1.Ingress{}, "es": &esv1.ExternalService{},
		}
		for k, o := range objs {
			if err := h.c.Get(ctx, h.key, o); err != nil {
				t.Fatal(err)
			}
			out[k] = o.GetResourceVersion()
		}
		s := &discoveryv1.EndpointSlice{}
		_ = h.c.Get(ctx, types.NamespacedName{Namespace: "apps", Name: "legacy-api-ipv4"}, s)
		out["slice"] = s.ResourceVersion
		var cjs batchv1.CronJobList
		_ = h.c.List(ctx, &cjs)
		for _, c := range cjs.Items {
			out[c.Name] = c.ResourceVersion
		}
		return out
	}
	before := versions()
	h.reconcile()
	h.reconcile()
	after := versions()
	if fmt.Sprint(before) != fmt.Sprint(after) {
		t.Errorf("reconcile is not idempotent:\nbefore %v\nafter  %v", before, after)
	}
}

func TestConfigChangesAndReadiness(t *testing.T) {
	ctx := context.Background()
	es := newES()
	es.Spec.Backends = es.Spec.Backends[:1] // primary 10.0.0.10
	h := newHarness(t, es, fakeResolver{})
	h.reconcile()
	h.finishJob("primary", true)
	h.reconcile()
	if !h.sliceReadiness("legacy-api-ipv4")["10.0.0.10"] {
		t.Fatal("primary should be serving")
	}
	jobsFor := func() int {
		var jobs batchv1.JobList
		_ = h.c.List(ctx, &jobs, client.InNamespace("apps"))
		n := 0
		for _, j := range jobs.Items {
			if j.Annotations[AnnotationInitialCheck] == "true" {
				n++
			}
		}
		return n
	}
	initialJobs := jobsFor()

	// Changing only the check (path) keeps a healthy backend serving.
	cur := h.es()
	cur.Spec.HealthCheck.Path = "/ready"
	_ = h.c.Update(ctx, cur)
	h.reconcile()
	if !h.sliceReadiness("legacy-api-ipv4")["10.0.0.10"] {
		t.Error("editing the health check must not take a healthy backend out of service")
	}
	if b := h.es().Status.Backends[0]; b.Health != esv1.HealthHealthy || b.ConsecutiveSuccesses != 0 {
		t.Errorf("after check edit want Healthy with reset counters, got %+v", b)
	}
	// ...but the new check still marks it down after failureThreshold failures.
	h.finishJob("primary", false)
	h.finishJob("primary", false)
	h.reconcile()
	if h.sliceReadiness("legacy-api-ipv4")["10.0.0.10"] {
		t.Error("new check failing twice should mark the backend unready")
	}

	// A new address starts over: unavailable until its own first success,
	// with a fresh immediate check.
	cur = h.es()
	cur.Spec.Backends[0].Address = "10.0.0.99"
	_ = h.c.Update(ctx, cur)
	h.reconcile()
	if h.sliceReadiness("legacy-api-ipv4")["10.0.0.99"] {
		t.Error("a new address must not receive traffic before its first check")
	}
	if jobsFor() != initialJobs+1 {
		t.Errorf("new address should trigger a new initial check")
	}
	if b := h.es().Status.Backends[0]; b.Health != esv1.HealthUnknown {
		t.Errorf("new address should be Unknown, got %s", b.Health)
	}
}

func TestEnablingChecksKeepsServingBackends(t *testing.T) {
	ctx := context.Background()
	es := newES()
	es.Spec.Backends = es.Spec.Backends[:1]
	es.Spec.HealthCheck.Enabled = ptr.To(false)
	h := newHarness(t, es, fakeResolver{})
	h.reconcile()
	if !h.sliceReadiness("legacy-api-ipv4")["10.0.0.10"] {
		t.Fatal("with checks disabled, backends are ready immediately")
	}
	if s := h.es().Status.State; s != esv1.StateHealthy {
		t.Errorf("state = %s", s)
	}
	cur := h.es()
	cur.Spec.HealthCheck.Enabled = ptr.To(true)
	_ = h.c.Update(ctx, cur)
	h.reconcile()
	if !h.sliceReadiness("legacy-api-ipv4")["10.0.0.10"] {
		t.Error("turning checks on must not interrupt a serving backend")
	}
}

func TestPendingVersusFailedDNS(t *testing.T) {
	es := newES()
	es.Spec.Backends = []esv1.Backend{{Name: "dns", Address: "missing.example.internal"}}
	h := newHarness(t, es, fakeResolver{})
	h.reconcile()
	st := h.es().Status
	if st.State != esv1.StateUnavailable {
		t.Errorf("an unresolvable backend is Unavailable, not Pending; got %s", st.State)
	}
}

func TestHistoryLimitOverride(t *testing.T) {
	ctx := context.Background()
	es := newES()
	es.Spec.Backends = es.Spec.Backends[:1]
	es.Spec.HealthCheck.SuccessfulJobsHistoryLimit = ptr.To[int32](5)
	h := newHarness(t, es, fakeResolver{})
	h.r.Config.Probe.FailedJobsHistoryLimit = 7 // operator-wide setting
	h.reconcile()
	cj := &batchv1.CronJob{}
	if err := h.c.Get(ctx, types.NamespacedName{Namespace: "apps", Name: "legacy-api-hc-primary"}, cj); err != nil {
		t.Fatal(err)
	}
	if *cj.Spec.SuccessfulJobsHistoryLimit != 5 || *cj.Spec.FailedJobsHistoryLimit != 7 {
		t.Fatalf("want 5 (resource) / 7 (operator), got %d/%d", *cj.Spec.SuccessfulJobsHistoryLimit, *cj.Spec.FailedJobsHistoryLimit)
	}
	// Changing the limit updates the CronJob.
	cur := h.es()
	cur.Spec.HealthCheck.SuccessfulJobsHistoryLimit = ptr.To[int32](2)
	_ = h.c.Update(ctx, cur)
	h.reconcile()
	_ = h.c.Get(ctx, types.NamespacedName{Namespace: "apps", Name: "legacy-api-hc-primary"}, cj)
	if *cj.Spec.SuccessfulJobsHistoryLimit != 2 {
		t.Errorf("limit change not applied: %d", *cj.Spec.SuccessfulJobsHistoryLimit)
	}
}

// With history limits of 1, the reconcile still reaches the failure
// threshold because earlier results were counted before being pruned.
func TestReconcileWithPrunedJobs(t *testing.T) {
	ctx := context.Background()
	es := newES()
	es.Spec.Backends = es.Spec.Backends[:1]
	es.Spec.HealthCheck.FailureThreshold = 3
	h := newHarness(t, es, fakeResolver{})
	h.reconcile()
	h.finishJob("primary", true)
	h.reconcile()
	prune := func() { // what the CronJob controller does with limit 1/1
		var jobs batchv1.JobList
		_ = h.c.List(ctx, &jobs, client.InNamespace("apps"))
		newest := map[bool]*batchv1.Job{}
		for i := range jobs.Items {
			j := &jobs.Items[i]
			res, done := jobResult(j)
			if !done {
				continue
			}
			if n := newest[res.Success]; n == nil || n.CreationTimestamp.Before(&j.CreationTimestamp) {
				newest[res.Success] = j
			}
		}
		for i := range jobs.Items {
			j := &jobs.Items[i]
			if res, done := jobResult(j); done && newest[res.Success].Name != j.Name {
				_ = h.c.Delete(ctx, j)
			}
		}
	}
	for i := 1; i <= 3; i++ {
		h.finishJob("primary", false)
		prune()
		h.reconcile()
		b := h.es().Status.Backends[0]
		if b.ConsecutiveFailures != int32(i) {
			t.Fatalf("after failure %d: counted %d", i, b.ConsecutiveFailures)
		}
		if ready := h.sliceReadiness("legacy-api-ipv4")["10.0.0.10"]; ready != (i < 3) {
			t.Fatalf("after failure %d ready=%v", i, ready)
		}
	}
}

// countJobs returns finished successful and failed Jobs for a backend.
func (h *harness) countJobs(backend string) (succeeded, failed int) {
	h.t.Helper()
	var jobs batchv1.JobList
	if err := h.c.List(context.Background(), &jobs, client.InNamespace(h.key.Namespace), client.MatchingLabels{LabelBackend: backend}); err != nil {
		h.t.Fatal(err)
	}
	for i := range jobs.Items {
		if res, done := jobResult(&jobs.Items[i]); done {
			if res.Success {
				succeeded++
			} else {
				failed++
			}
		}
	}
	return
}

// Failed Jobs are removed once a backend passes successThreshold checks again.
func TestFailedJobsPrunedAfterRecovery(t *testing.T) {
	es := newES()
	es.Spec.Backends = es.Spec.Backends[:1]
	es.Spec.HealthCheck.FailureThreshold = 2
	es.Spec.HealthCheck.SuccessThreshold = 2
	h := newHarness(t, es, fakeResolver{})
	h.reconcile()
	h.finishJob("primary", true)
	h.finishJob("primary", true)
	h.reconcile()
	if b := h.es().Status.Backends[0]; b.Health != esv1.HealthHealthy {
		t.Fatalf("setup: %s", b.Health)
	}

	for i := 0; i < 3; i++ {
		h.finishJob("primary", false)
		h.reconcile()
	}
	if b := h.es().Status.Backends[0]; b.Health != esv1.HealthUnhealthy {
		t.Fatalf("want Unhealthy, got %s", b.Health)
	}
	if _, f := h.countJobs("primary"); f != 3 {
		t.Fatalf("failed jobs must be kept while the backend is down, have %d", f)
	}

	// One success is below successThreshold (2): still down, failures kept.
	h.finishJob("primary", true)
	h.reconcile()
	if _, f := h.countJobs("primary"); f != 3 || h.es().Status.Backends[0].Health != esv1.HealthUnhealthy {
		t.Fatalf("pruned before recovery: %d failed, health %s", f, h.es().Status.Backends[0].Health)
	}

	// Second success: recovered, failed Jobs pruned, successful ones kept.
	h.finishJob("primary", true)
	h.reconcile()
	b := h.es().Status.Backends[0]
	if b.Health != esv1.HealthHealthy || !b.Ready {
		t.Fatalf("want Healthy and ready, got %+v", b)
	}
	s, f := h.countJobs("primary")
	if f != 0 || s != 4 {
		t.Fatalf("after recovery want 0 failed / 4 successful jobs, got %d / %d", f, s)
	}
	if b.ConsecutiveSuccesses != 2 || b.ConsecutiveFailures != 0 {
		t.Errorf("counters changed by pruning: %+v", b)
	}

	// Pruning doesn't disturb later counting: two new failures still trip it.
	h.finishJob("primary", false)
	h.reconcile()
	h.finishJob("primary", false)
	h.reconcile()
	if h.es().Status.Backends[0].Health != esv1.HealthUnhealthy {
		t.Error("failures after a prune must still be counted")
	}
}

// A single failure that doesn't reach failureThreshold is cleared by the
// next successful check.
func TestBlipFailurePrunedBySuccess(t *testing.T) {
	es := newES()
	es.Spec.Backends = es.Spec.Backends[:1]
	es.Spec.HealthCheck.FailureThreshold = 3
	h := newHarness(t, es, fakeResolver{})
	h.reconcile()
	h.finishJob("primary", true)
	h.reconcile()
	h.finishJob("primary", false)
	h.reconcile()
	if _, f := h.countJobs("primary"); f != 1 {
		t.Fatalf("the failure should be kept until a success, have %d", f)
	}
	if !h.sliceReadiness("legacy-api-ipv4")["10.0.0.10"] {
		t.Fatal("one failure below the threshold keeps the backend serving")
	}
	h.finishJob("primary", true)
	h.reconcile()
	if _, f := h.countJobs("primary"); f != 0 {
		t.Errorf("failure should be pruned after the next success, have %d", f)
	}
}

// Jobs not owned by a CronJob (e.g. created by hand with our labels) are
// never deleted.
func TestPruneOnlyTouchesCronJobOwnedJobs(t *testing.T) {
	ctx := context.Background()
	es := newES()
	es.Spec.Backends = es.Spec.Backends[:1]
	h := newHarness(t, es, fakeResolver{})
	h.reconcile()
	stray := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "manual-check", Namespace: "apps", Labels: map[string]string{
			LabelManagedBy: ManagedByValue, LabelName: "legacy-api", LabelBackend: "primary", LabelConfigHash: "other",
		}},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}},
	}
	if err := h.c.Create(ctx, stray); err != nil {
		t.Fatal(err)
	}
	h.finishJob("primary", true)
	h.reconcile()
	if err := h.c.Get(ctx, client.ObjectKeyFromObject(stray), &batchv1.Job{}); err != nil {
		t.Errorf("job without a CronJob owner was deleted: %v", err)
	}
}
