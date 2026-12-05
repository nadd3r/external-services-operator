//go:build integration

// Package integration runs the operator against a real kube-apiserver and the
// real Job/CronJob controllers (kube-controller-manager). There are no nodes,
// so the test plays the kubelet: it finishes each probe pod as passed or
// failed, and the real Job controller turns that into the Job's result.
//
// Run with: make test-integration (needs kube-apiserver, etcd and
// kube-controller-manager in $KUBEBUILDER_ASSETS).
package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	esv1 "github.com/external-services/operator/api/v1alpha1"
	"github.com/external-services/operator/internal/config"
	"github.com/external-services/operator/internal/controller"
)

const ns = "it"

type env struct {
	t   *testing.T
	c   client.Client
	cfg *rest.Config
	n   int
}

// setup starts the API server, kube-controller-manager and the operator.
// extraCRDs are additional CRD directories (e.g. the Gateway API).
type setupOpts struct {
	// metricsAddr serves the operator's /metrics there ("" disables it).
	metricsAddr string
	extraCRDs   []string
	// clusterRole is a file with the chart's rendered ClusterRole. When set,
	// the operator runs as a user bound only to that role, as in a cluster.
	clusterRole string
}

func setup(t *testing.T, o setupOpts) (*env, context.Context, bool) {
	t.Helper()
	ctrl.SetLogger(zap.New(zap.UseDevMode(true), zap.WriteTo(os.Stderr)))
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		t.Skip("KUBEBUILDER_ASSETS not set")
	}

	testEnv := &envtest.Environment{
		CRDDirectoryPaths:     append([]string{filepath.Join("..", "..", "config", "crd")}, o.extraCRDs...),
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := testEnv.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testEnv.Stop() })

	// Real Job and CronJob controllers.
	admin, err := testEnv.ControlPlane.AddUser(envtest.User{Name: "kcm", Groups: []string{"system:masters"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	kc, err := admin.KubeConfig()
	if err != nil {
		t.Fatal(err)
	}
	kcPath := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kcPath, kc, 0o600); err != nil {
		t.Fatal(err)
	}
	kcmLog, _ := os.Create(filepath.Join(os.TempDir(), "kcm.log"))
	kcm := exec.Command(filepath.Join(assets, "kube-controller-manager"),
		"--kubeconfig="+kcPath, "--controllers=job-controller,cronjob-controller,garbage-collector-controller",
		"--leader-elect=false", "--secure-port="+freePort(t), "--bind-address=127.0.0.1")
	kcm.Stdout, kcm.Stderr = kcmLog, kcmLog
	if err := kcm.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kcm.Process.Kill(); _ = kcm.Wait() })

	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = esv1.AddToScheme(scheme)

	opRest := cfg
	if o.clusterRole != "" {
		opRest = restrictedConfig(t, testEnv, cfg, scheme, o.clusterRole)
	}

	// The operator, configured as in cmd/main.go.
	mgr, err := ctrl.NewManager(opRest, ctrl.Options{
		Scheme:  scheme,
		Cache:   controller.CacheOptions(nil),
		Metrics: metricsserver.Options{BindAddress: metricsAddrOrOff(o.metricsAddr)},
		// Each test starts its own manager in the same process.
		Controller: ctrlconfig.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	opCfg := config.Default()
	opCfg.Probe.Image = "example/operator:test"
	_, mapErr := mgr.GetRESTMapper().RESTMapping(controller.HTTPRouteGVK.GroupKind(), "v1")
	r := &controller.ExternalServiceReconciler{
		Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Scheme: scheme,
		Recorder: mgr.GetEventRecorder("test"), Config: opCfg, Resolver: net.DefaultResolver,
		HTTPRouteAvailable: mapErr == nil,
		Metrics:            sharedMetrics(),
	}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = mgr.Start(ctx) }()

	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, c: c, cfg: cfg}
	must(t, c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))
	// No ServiceAccount controller is running; create the default SA.
	must(t, c.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: ns}}))
	return e, ctx, r.HTTPRouteAvailable
}

func TestHealthCheckFailureMarksBackendUnready(t *testing.T) {
	e, ctx, _ := setup(t, setupOpts{})
	c := e.c

	es := &esv1.ExternalService{
		ObjectMeta: metav1.ObjectMeta{Name: "docs-site", Namespace: ns},
		Spec: esv1.ExternalServiceSpec{
			Backends: []esv1.Backend{{Name: "origin-a", Address: "192.0.2.10"}, {Name: "origin-b", Address: "192.0.2.11"}},
			Ports:    []esv1.ServicePort{{Name: "http", Port: 80}},
			HealthCheck: &esv1.HealthCheck{
				Type: esv1.HealthCheckHTTPS, Path: "/", InsecureSkipVerify: true, FailureThreshold: 2,
			},
		},
	}
	must(t, c.Create(ctx, es))

	e.expectPending("docs-site", "192.0.2.10", "192.0.2.11")
	e.passInitialCheck("origin-a")
	e.passInitialCheck("origin-b")
	e.eventually("both backends ready after their first check", func() error {
		return e.expectReady(map[string]bool{"192.0.2.10": true, "192.0.2.11": true})
	})
	e.eventually("CronJobs created", func() error {
		var l batchv1.CronJobList
		if err := c.List(ctx, &l, client.InNamespace(ns)); err != nil {
			return err
		}
		if len(l.Items) != 2 {
			return fmt.Errorf("have %d cronjobs", len(l.Items))
		}
		return nil
	})

	cj := &batchv1.CronJob{}
	must(t, c.Get(ctx, types.NamespacedName{Namespace: ns, Name: "docs-site-hc-origin-a"}, cj))
	args := fmt.Sprint(cj.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Args)
	if !contains(cj.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Args, "--insecure-skip-verify") {
		t.Errorf("insecureSkipVerify not passed to probe: %s", args)
	}

	// origin-a fails twice (threshold 2), origin-b passes.
	e.runCheck("origin-a", false)
	e.runCheck("origin-b", true)
	e.runCheck("origin-a", false)

	e.eventually("origin-a unready, origin-b still ready", func() error {
		return e.expectReady(map[string]bool{"192.0.2.10": false, "192.0.2.11": true})
	})
	e.eventually("ExternalService status reflects the failure", func() error {
		got := &esv1.ExternalService{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(es), got); err != nil {
			return err
		}
		for _, b := range got.Status.Backends {
			if b.Name == "origin-a" && (b.Health != esv1.HealthUnhealthy || b.Ready) {
				return fmt.Errorf("origin-a status %+v", b)
			}
		}
		if got.Status.ReadyBackends != "1/2" || got.Status.State != esv1.StateDegraded {
			return fmt.Errorf("readyBackends %q state %q", got.Status.ReadyBackends, got.Status.State)
		}
		return nil
	})

	logTable(t, e, "kubectl get extsvc -o wide (one backend failing)")

	// Recovery.
	e.runCheck("origin-a", true)
	e.eventually("origin-a ready again", func() error {
		return e.expectReady(map[string]bool{"192.0.2.10": true, "192.0.2.11": true})
	})
}

// runCheck does what the CronJob controller and kubelet would: start a Job
// from the backend's CronJob and finish its pod with the given result.
func (e *env) runCheck(backend string, success bool) {
	e.t.Helper()
	ctx := context.Background()
	e.n++
	cj := &batchv1.CronJob{}
	must(e.t, e.c.Get(ctx, types.NamespacedName{Namespace: ns, Name: "docs-site-hc-" + backend}, cj))
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("%s-%d", cj.Name, e.n), Namespace: ns,
			Labels: cj.Spec.JobTemplate.Labels, Annotations: cj.Spec.JobTemplate.Annotations,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "CronJob", Name: cj.Name,
				UID: cj.UID, Controller: ptr.To(true), BlockOwnerDeletion: ptr.To(true)}},
		},
		Spec: *cj.Spec.JobTemplate.Spec.DeepCopy(),
	}
	must(e.t, e.c.Create(ctx, job))
	e.finishJob(job, success)
}

// expectPending checks that a new ExternalService forwards no traffic
// until its backends pass their first health check.
func (e *env) expectPending(name string, ips ...string) {
	e.t.Helper()
	want := map[string]bool{}
	for _, ip := range ips {
		want[ip] = false
	}
	e.eventually("no traffic before the first health check", func() error {
		return e.expectReady(want)
	})
	e.eventually("state Pending", func() error {
		got := &esv1.ExternalService{}
		if err := e.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, got); err != nil {
			return err
		}
		if got.Status.State != esv1.StatePending {
			return fmt.Errorf("state %q", got.Status.State)
		}
		return nil
	})
}

// passInitialCheck finishes, as passed, the Job the operator starts for a
// backend's immediate first check (run by the real Job controller).
func (e *env) passInitialCheck(backend string) {
	e.t.Helper()
	var job batchv1.Job
	e.eventually("initial check job for "+backend, func() error {
		var jobs batchv1.JobList
		if err := e.c.List(context.Background(), &jobs, client.InNamespace(ns),
			client.MatchingLabels{controller.LabelBackend: backend}); err != nil {
			return err
		}
		for _, j := range jobs.Items {
			if j.Annotations[controller.AnnotationInitialCheck] == "true" {
				job = j
				return nil
			}
		}
		return fmt.Errorf("none of %d jobs is an initial check", len(jobs.Items))
	})
	e.finishJob(&job, true)
}

// finishJob plays the kubelet: it finishes the Job's pod and waits for the
// Job controller to record the result.
func (e *env) finishJob(job *batchv1.Job, success bool) {
	e.t.Helper()
	ctx := context.Background()
	var pod corev1.Pod
	e.eventually("pod for "+job.Name, func() error {
		var pods corev1.PodList
		if err := e.c.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{batchv1.JobNameLabel: job.Name}); err != nil {
			return err
		}
		if len(pods.Items) == 0 {
			return fmt.Errorf("no pod yet")
		}
		pod = pods.Items[0]
		return nil
	})
	code, phase, msg := int32(0), corev1.PodSucceeded, "ok"
	if !success {
		code, phase, msg = 1, corev1.PodFailed, "GET https://192.0.2.10:80/ failed: connection refused"
	}
	now := metav1.Now()
	pod.Status.Phase = phase
	pod.Status.StartTime = &now
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "probe", Image: "example/operator:test", ImageID: "x",
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			ExitCode: code, Message: msg, StartedAt: now, FinishedAt: now,
		}},
	}}
	must(e.t, e.c.Status().Update(ctx, &pod))

	e.eventually("job "+job.Name+" finished", func() error {
		j := &batchv1.Job{}
		if err := e.c.Get(ctx, client.ObjectKeyFromObject(job), j); err != nil {
			return err
		}
		for _, cond := range j.Status.Conditions {
			if (cond.Type == batchv1.JobComplete || cond.Type == batchv1.JobFailed) && cond.Status == corev1.ConditionTrue {
				return nil
			}
		}
		return fmt.Errorf("conditions %+v", j.Status.Conditions)
	})
}

func (e *env) expectReady(want map[string]bool) error {
	s := &discoveryv1.EndpointSlice{}
	if err := e.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "docs-site-ipv4"}, s); err != nil {
		return err
	}
	got := map[string]bool{}
	for _, ep := range s.Endpoints {
		got[ep.Addresses[0]] = ep.Conditions.Ready != nil && *ep.Conditions.Ready
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		return fmt.Errorf("readiness %v, want %v", got, want)
	}
	return nil
}

func (e *env) eventually(what string, f func() error) {
	e.t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	var err error
	for time.Now().Before(deadline) {
		if err = f(); err == nil {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	e.t.Fatalf("timed out waiting for %s: %v", what, err)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func contains(l []string, s string) bool {
	for _, v := range l {
		if v == s {
			return true
		}
	}
	return false
}

func freePort(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
}

// TestExample03 applies examples/03-httproute.yaml unchanged (except the
// namespace) with the Gateway API installed, and the default thresholds.
func TestExample03(t *testing.T) {
	gw := os.Getenv("GATEWAY_API_CRDS")
	if gw == "" {
		t.Skip("GATEWAY_API_CRDS not set")
	}
	e, ctx, httpRoute := setup(t, setupOpts{extraCRDs: []string{gw}})
	if !httpRoute {
		t.Fatal("HTTPRoute API should be detected")
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "examples", "03-httproute.yaml"))
	must(t, err)
	es := &esv1.ExternalService{}
	must(t, yaml.UnmarshalStrict(raw, es))
	es.Namespace = ns
	must(t, e.c.Create(ctx, es))

	e.eventually("HTTPRoute created", func() error {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(controller.HTTPRouteGVK)
		return e.c.Get(ctx, types.NamespacedName{Namespace: ns, Name: "docs-site"}, u)
	})
	e.expectPending("docs-site", "203.0.113.10", "203.0.113.11")
	e.passInitialCheck("origin-a")
	e.passInitialCheck("origin-b")
	e.eventually("both backends ready", func() error {
		return e.expectReady(map[string]bool{"203.0.113.10": true, "203.0.113.11": true})
	})
	e.eventually("CronJobs created", func() error {
		cj := &batchv1.CronJob{}
		return e.c.Get(ctx, types.NamespacedName{Namespace: ns, Name: "docs-site-hc-origin-b"}, cj)
	})

	// Default failureThreshold is 3.
	for i := 0; i < 3; i++ {
		e.runCheck("origin-a", false)
	}
	e.runCheck("origin-b", true)
	e.eventually("origin-a unready after 3 failures", func() error {
		return e.expectReady(map[string]bool{"203.0.113.10": false, "203.0.113.11": true})
	})
	for i := 0; i < 3; i++ {
		e.runCheck("origin-b", false)
	}
	e.eventually("ExternalService Ready=False when every backend is down", func() error {
		got := &esv1.ExternalService{}
		if err := e.c.Get(ctx, client.ObjectKeyFromObject(es), got); err != nil {
			return err
		}
		for _, c := range got.Status.Conditions {
			if c.Type == "Ready" && c.Status == metav1.ConditionFalse && c.Reason == "NoBackendsAvailable" {
				return e.expectReady(map[string]bool{"203.0.113.10": false, "203.0.113.11": false})
			}
		}
		return fmt.Errorf("conditions %+v", got.Status.Conditions)
	})
}

// restrictedConfig returns a rest.Config for a user that has only the
// permissions in the given ClusterRole file (the chart's RBAC).
func restrictedConfig(t *testing.T, testEnv *envtest.Environment, admin *rest.Config, scheme *runtime.Scheme, rolePath string) *rest.Config {
	t.Helper()
	ctx := context.Background()
	c, err := client.New(admin, client.Options{Scheme: scheme})
	must(t, err)
	raw, err := os.ReadFile(rolePath)
	must(t, err)
	role := &rbacv1.ClusterRole{}
	must(t, yaml.Unmarshal(raw, role))
	role.ResourceVersion = ""
	must(t, c.Create(ctx, role))
	const user = "system:serviceaccount:external-services:external-services"
	must(t, c.Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "operator"},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: role.Name},
		Subjects:   []rbacv1.Subject{{Kind: "User", APIGroup: "rbac.authorization.k8s.io", Name: user}},
	}))
	u, err := testEnv.ControlPlane.AddUser(envtest.User{Name: user, Groups: []string{"system:authenticated"}}, nil)
	must(t, err)
	restricted := u.Config()

	// Prove RBAC is enforced, so passing tests mean the chart's role suffices.
	rc, err := client.New(restricted, client.Options{Scheme: scheme})
	must(t, err)
	if err := rc.List(ctx, &corev1.SecretList{}); !apierrors.IsForbidden(err) {
		t.Fatalf("expected RBAC to forbid listing secrets, got %v", err)
	}
	return restricted
}

// TestRealCronJobsWithChartRBAC lets the real CronJob controller create the
// Jobs on schedule and runs the operator with only the chart's ClusterRole.
func TestRealCronJobsWithChartRBAC(t *testing.T) {
	role := os.Getenv("OPERATOR_CLUSTERROLE")
	if role == "" {
		t.Skip("OPERATOR_CLUSTERROLE not set")
	}
	e, ctx, _ := setup(t, setupOpts{clusterRole: role})
	es := &esv1.ExternalService{
		ObjectMeta: metav1.ObjectMeta{Name: "docs-site", Namespace: ns},
		Spec: esv1.ExternalServiceSpec{
			Backends:    []esv1.Backend{{Name: "origin-a", Address: "192.0.2.10"}, {Name: "origin-b", Address: "192.0.2.11"}},
			Ports:       []esv1.ServicePort{{Name: "http", Port: 80}},
			HealthCheck: &esv1.HealthCheck{Type: esv1.HealthCheckHTTP, FailureThreshold: 1},
		},
	}
	must(t, e.c.Create(ctx, es))
	// The operator creates the first-check Jobs with only the chart's RBAC.
	e.expectPending("docs-site", "192.0.2.10", "192.0.2.11")
	e.passInitialCheck("origin-a")
	e.passInitialCheck("origin-b")
	e.eventually("both backends ready", func() error {
		return e.expectReady(map[string]bool{"192.0.2.10": true, "192.0.2.11": true})
	})

	// Wait for the CronJob controller's next scheduled run (up to ~1 min).
	deadline := time.Now().Add(100 * time.Second)
	finished := map[string]bool{}
	for time.Now().Before(deadline) && len(finished) < 2 {
		var jobs batchv1.JobList
		must(t, e.c.List(ctx, &jobs, client.InNamespace(ns)))
		for i := range jobs.Items {
			j := &jobs.Items[i]
			b := j.Labels[controller.LabelBackend]
			// Skip the operator's immediate first-check Jobs: they are owned by
			// the CronJob too, but this test is about scheduled runs.
			if finished[b] || len(j.OwnerReferences) == 0 || j.OwnerReferences[0].Kind != "CronJob" ||
				j.Annotations[controller.AnnotationInitialCheck] == "true" {
				continue
			}
			t.Logf("CronJob controller created %s with labels %v", j.Name, j.Labels)
			e.finishJob(j, b == "origin-b")
			finished[b] = true
		}
		time.Sleep(500 * time.Millisecond)
	}
	if len(finished) < 2 {
		t.Fatalf("CronJob controller did not create jobs for both backends: %v", finished)
	}
	e.eventually("origin-a unready, origin-b ready", func() error {
		return e.expectReady(map[string]bool{"192.0.2.10": false, "192.0.2.11": true})
	})
	got := &esv1.ExternalService{}
	must(t, e.c.Get(ctx, client.ObjectKeyFromObject(es), got))
	for _, b := range got.Status.Backends {
		t.Logf("status %s: health=%s ready=%v failures=%d message=%q", b.Name, b.Health, b.Ready, b.ConsecutiveFailures, b.LastCheckMessage)
	}
}

// logTable prints what "kubectl get externalservices -o wide" shows.
func logTable(t *testing.T, e *env, title string) {
	t.Helper()
	raw, err := kubernetes.NewForConfigOrDie(e.cfg).CoreV1().RESTClient().Get().AbsPath("/apis/externalservices.io/v1alpha1/namespaces", ns, "externalservices").
		SetHeader("Accept", "application/json;as=Table;v=v1;g=meta.k8s.io").Param("includeObject", "None").DoRaw(context.Background())
	if err != nil {
		t.Logf("table: %v", err)
		return
	}
	var tbl metav1.Table
	if err := json.Unmarshal(raw, &tbl); err != nil {
		t.Logf("table: %v", err)
		return
	}
	var cols []string
	for _, cd := range tbl.ColumnDefinitions {
		cols = append(cols, strings.ToUpper(cd.Name))
	}
	t.Logf("%s\n  %s", title, strings.Join(cols, " | "))
	for _, r := range tbl.Rows {
		t.Logf("  %v", r.Cells)
	}
}

// The metrics registry is process-wide, so every test's operator shares one
// Metrics (registering twice would panic).
var sharedMetrics = sync.OnceValue(func() *controller.Metrics { return controller.NewMetrics(ctrlmetrics.Registry) })

func metricsAddrOrOff(a string) string {
	if a == "" {
		return "0"
	}
	return a
}
