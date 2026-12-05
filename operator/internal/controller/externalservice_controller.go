// Package controller contains the ExternalService reconciler.
package controller

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	esv1 "github.com/external-services/operator/api/v1alpha1"
	"github.com/external-services/operator/internal/config"
)

const (
	ConditionReady    = "Ready"
	ConditionDegraded = "Degraded"

	dnsTimeout = 5 * time.Second
)

// Resolver resolves backend hostnames (net.DefaultResolver satisfies it).
type Resolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

// ExternalServiceReconciler reconciles ExternalService objects.
type ExternalServiceReconciler struct {
	client.Client
	// APIReader reads objects that are not cached (health-check pods).
	APIReader          client.Reader
	Scheme             *runtime.Scheme
	Recorder           events.EventRecorder
	Config             *config.Config
	Resolver           Resolver
	HTTPRouteAvailable bool
	// Metrics, if set, publishes backend health for Prometheus.
	Metrics *Metrics
}

// Reconcile brings the Service, EndpointSlices, health-check CronJobs,
// Ingress and HTTPRoute for one ExternalService to the desired state and
// records backend health in the EndpointSlices and in status.
func (r *ExternalServiceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	es := &esv1.ExternalService{}
	if err := r.Get(ctx, req.NamespacedName, es); err != nil {
		if apierrors.IsNotFound(err) {
			r.Metrics.Forget(req.NamespacedName)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !es.DeletionTimestamp.IsZero() {
		// Owned objects are removed by the garbage collector.
		return ctrl.Result{}, nil
	}

	hc := resolvedHealthCheck(es)
	checksEnabled := boolOr(hc.Enabled, true)
	prevByName := map[string]esv1.BackendStatus{}
	for _, b := range es.Status.Backends {
		prevByName[b.Name] = b
	}

	var errs []error
	var endpoints []endpointState
	backends := make([]esv1.BackendStatus, 0, len(es.Spec.Backends))
	wantCronJobs := map[string]bool{}
	newChecks := map[string]checkCounts{}
	usesDNS := false

	for _, b := range es.Spec.Backends {
		raw := prevByName[b.Name]
		hash := backendConfigHash(b, hc)
		prev := raw
		if raw.ConfigHash != hash {
			// Earlier results no longer apply. A new address starts over as
			// Unknown; if only the check settings changed, the backend keeps
			// its current state until results of the new check arrive, so
			// editing a check does not take a working backend out of service.
			prev = esv1.BackendStatus{}
			if raw.Address == b.Address {
				prev.Health = raw.Health
				prev.LastTransitionTime = raw.LastTransitionTime
			}
		}

		st := esv1.BackendStatus{Name: b.Name, Address: b.Address, ConfigHash: hash}

		ips, isHostname, msg := r.resolve(ctx, b, raw)
		usesDNS = usesDNS || isHostname
		st.Message = msg
		for _, ip := range ips {
			st.ResolvedAddresses = append(st.ResolvedAddresses, ip.String())
		}

		switch {
		case !boolOr(b.Enabled, true):
			st.Health = esv1.HealthDisabled
		case !checksEnabled:
			st.Health = esv1.HealthUnchecked
		default:
			name := cronJobName(es.Name, b.Name)
			wantCronJobs[name] = true
			cj, err := r.reconcileCronJob(ctx, es, b, hc, hash, name)
			if err != nil {
				errs = append(errs, err)
			}
			results, jobCount, err := r.checkResults(ctx, es, b.Name, hash)
			if err != nil {
				errs = append(errs, err)
			}
			counted := healthState{
				Health:    prev.Health,
				Successes: prev.ConsecutiveSuccesses,
				Failures:  prev.ConsecutiveFailures,
				LastJob:   prev.LastCheckJob,
			}
			if prev.LastCheckTime != nil {
				counted.LastFinished = prev.LastCheckTime.Time
			}
			next, latest := evaluateHealth(counted, results, hc.FailureThreshold, hc.SuccessThreshold)
			if next.Health == esv1.HealthUnknown && jobCount == 0 && cj != nil {
				// Don't leave a new backend waiting for the next cron slot.
				if err := r.startInitialCheck(ctx, cj, hash); err != nil {
					errs = append(errs, err)
				}
			}
			newChecks[b.Name] = checkCounts{Success: next.NewSuccesses, Failure: next.NewFailures}
			st.Health = next.Health
			st.ConsecutiveSuccesses = next.Successes
			st.ConsecutiveFailures = next.Failures
			st.LastCheckTime, st.LastCheckJob, st.LastCheckMessage = prev.LastCheckTime, prev.LastCheckJob, prev.LastCheckMessage
			if latest != nil {
				st.LastCheckTime = &metav1.Time{Time: latest.Finished}
				st.LastCheckJob = latest.JobName
				st.LastCheckMessage = r.jobMessage(ctx, es.Namespace, latest.JobName)
			}
			if next.Health == esv1.HealthHealthy && next.Successes >= hc.SuccessThreshold {
				// Recovered (or a blip already passed): the failures are
				// counted and no longer relevant, so clear them out.
				if err := r.pruneFailedChecks(ctx, es, b.Name); err != nil {
					errs = append(errs, err)
				}
			}
		}

		st.Ready = isReady(st.Health) && len(ips) > 0
		if prev.Health == st.Health && prev.LastTransitionTime != nil {
			st.LastTransitionTime = prev.LastTransitionTime
		} else {
			now := metav1.Now().Rfc3339Copy()
			st.LastTransitionTime = &now
			r.recordTransition(es, b.Name, prev.Health, st)
		}

		for _, ip := range ips {
			endpoints = append(endpoints, endpointState{IP: ip, Ready: st.Ready})
		}
		backends = append(backends, st)
	}

	if err := r.cleanupCronJobs(ctx, es, wantCronJobs); err != nil {
		errs = append(errs, err)
	}
	svc, err := r.reconcileService(ctx, es)
	if err != nil {
		errs = append(errs, err)
	}
	if err := r.reconcileEndpointSlices(ctx, es, endpoints); err != nil {
		errs = append(errs, err)
	}
	ingressAddrs, err := r.reconcileIngress(ctx, es)
	if err != nil {
		errs = append(errs, err)
	}
	if err := r.reconcileHTTPRoute(ctx, es); err != nil {
		errs = append(errs, err)
	}

	reconcileErr := errors.Join(errs...)
	if err := r.updateStatus(ctx, es, backends, svc, ingressAddrs, reconcileErr); err != nil {
		if apierrors.IsConflict(err) {
			// Nothing was saved; the retry recounts the same results.
			return ctrl.Result{Requeue: true}, nil
		}
		errs = append(errs, err)
		reconcileErr = errors.Join(errs...)
	} else {
		// Publish only what was saved, so retries never double-count checks.
		r.Metrics.Observe(es, newChecks)
	}
	if reconcileErr != nil {
		log.Error(reconcileErr, "reconcile incomplete")
		return ctrl.Result{}, reconcileErr
	}

	next := r.Config.ResyncInterval.Duration
	if usesDNS {
		refresh := r.Config.DNSRefreshInterval.Duration
		if es.Spec.DNSRefreshInterval != nil && es.Spec.DNSRefreshInterval.Duration > 0 {
			refresh = es.Spec.DNSRefreshInterval.Duration
		}
		next = min(next, refresh)
	}
	return ctrl.Result{RequeueAfter: next}, nil
}

// resolve returns the IPs for a backend. Hostnames are looked up; if the
// lookup fails the last known addresses are kept so a DNS blip does not
// remove a working backend.
func (r *ExternalServiceReconciler) resolve(ctx context.Context, b esv1.Backend, prev esv1.BackendStatus) ([]net.IP, bool, string) {
	if ip := net.ParseIP(b.Address); ip != nil {
		return []net.IP{ip}, false, ""
	}
	lctx, cancel := context.WithTimeout(ctx, dnsTimeout)
	defer cancel()
	addrs, err := r.Resolver.LookupIPAddr(lctx, b.Address)
	if err == nil && len(addrs) == 0 {
		err = errors.New("no addresses returned")
	}
	if err != nil {
		var cached []net.IP
		if prev.Address == b.Address {
			for _, s := range prev.ResolvedAddresses {
				if ip := net.ParseIP(s); ip != nil {
					cached = append(cached, ip)
				}
			}
		}
		msg := fmt.Sprintf("DNS lookup of %s failed: %v", b.Address, err)
		if len(cached) > 0 {
			msg += "; keeping last known addresses"
		}
		return cached, true, msg
	}
	seen := map[string]bool{}
	var ips []net.IP
	for _, a := range addrs {
		if !seen[a.IP.String()] {
			seen[a.IP.String()] = true
			ips = append(ips, a.IP)
		}
	}
	sort.Slice(ips, func(i, j int) bool { return ips[i].String() < ips[j].String() })
	return ips, true, ""
}

func (r *ExternalServiceReconciler) recordTransition(es *esv1.ExternalService, backend string, from esv1.BackendHealth, st esv1.BackendStatus) {
	if r.Recorder == nil || from == "" || from == st.Health {
		return
	}
	switch st.Health {
	case esv1.HealthUnhealthy:
		r.Recorder.Eventf(es, nil, corev1.EventTypeWarning, "BackendUnhealthy", "HealthCheck",
			"Backend %s (%s) marked unready after %d failed checks: %s", backend, st.Address, st.ConsecutiveFailures, st.LastCheckMessage)
	case esv1.HealthHealthy:
		r.Recorder.Eventf(es, nil, corev1.EventTypeNormal, "BackendHealthy", "HealthCheck",
			"Backend %s (%s) is healthy and receiving traffic", backend, st.Address)
	case esv1.HealthDisabled:
		r.Recorder.Eventf(es, nil, corev1.EventTypeNormal, "BackendDisabled", "Drain", "Backend %s drained (enabled=false)", backend)
	}
}

// --------------------------------------------------------------- CronJobs

func (r *ExternalServiceReconciler) reconcileCronJob(ctx context.Context, es *esv1.ExternalService, b esv1.Backend, hc esv1.HealthCheck, hash, name string) (*batchv1.CronJob, error) {
	cj := &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: es.Namespace}}
	spec := desiredCronJobSpec(es, b, hc, hash, r.Config.Probe)
	specHash := shortHash(spec)
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, cj, func() error {
		applyLabels(cj, mergeMaps(baseLabels(es, "healthcheck"), map[string]string{LabelBackend: b.Name}))
		if cj.CreationTimestamp.IsZero() || cj.Annotations[AnnotationSpecHash] != specHash {
			cj.Spec = spec
			setAnnotation(cj, AnnotationSpecHash, specHash)
		}
		return controllerutil.SetControllerReference(es, cj, r.Scheme)
	})
	if err != nil {
		return nil, wrapConflict(err, "CronJob", name)
	}
	return cj, nil
}

// startInitialCheck runs the backend's health check right away, as a Job
// created from (and owned by) its CronJob, so the CronJob's history limits
// clean it up like any scheduled run. The name is derived from the config
// hash, so at most one initial check exists per backend configuration.
func (r *ExternalServiceReconciler) startInitialCheck(ctx context.Context, cj *batchv1.CronJob, hash string) error {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:        initialJobName(cj.Name, hash),
			Namespace:   cj.Namespace,
			Labels:      mergeMaps(cj.Spec.JobTemplate.Labels),
			Annotations: map[string]string{AnnotationInitialCheck: "true"},
		},
		Spec: *cj.Spec.JobTemplate.Spec.DeepCopy(),
	}
	if err := controllerutil.SetControllerReference(cj, job, r.Scheme); err != nil {
		return err
	}
	if err := r.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("starting initial health check %q: %w", job.Name, err)
	}
	return nil
}

// pruneFailedChecks deletes a backend's failed health-check Jobs (and, with
// them, their pods). It is only called once the backend has passed
// SuccessThreshold checks in a row, so every failed Job finished before those
// successes and was already counted. Jobs from earlier backend or check
// configurations are included; running and successful Jobs are kept.
func (r *ExternalServiceReconciler) pruneFailedChecks(ctx context.Context, es *esv1.ExternalService, backend string) error {
	var jobs batchv1.JobList
	if err := r.List(ctx, &jobs, client.InNamespace(es.Namespace), client.MatchingLabels{
		LabelName: es.Name, LabelBackend: backend,
	}); err != nil {
		return fmt.Errorf("listing health-check jobs: %w", err)
	}
	pruned := 0
	for i := range jobs.Items {
		j := &jobs.Items[i]
		res, done := jobResult(j)
		if !done || res.Success || !j.DeletionTimestamp.IsZero() || !controlledByCronJob(j) {
			continue
		}
		err := r.Delete(ctx, j,
			client.PropagationPolicy(metav1.DeletePropagationBackground),
			client.Preconditions{UID: &j.UID})
		if client.IgnoreNotFound(err) != nil && !apierrors.IsConflict(err) {
			return fmt.Errorf("deleting failed health-check job %q: %w", j.Name, err)
		}
		pruned++
	}
	if pruned > 0 {
		logf.FromContext(ctx).Info("pruned failed health-check jobs after recovery", "backend", backend, "count", pruned)
	}
	return nil
}

func controlledByCronJob(j *batchv1.Job) bool {
	ref := metav1.GetControllerOf(j)
	return ref != nil && ref.Kind == "CronJob" && strings.HasPrefix(ref.APIVersion, "batch/")
}

// checkResults returns the finished checks for a backend's current
// configuration and how many Jobs (finished or running) exist for it.
func (r *ExternalServiceReconciler) checkResults(ctx context.Context, es *esv1.ExternalService, backend, hash string) ([]checkResult, int, error) {
	var jobs batchv1.JobList
	if err := r.List(ctx, &jobs, client.InNamespace(es.Namespace), client.MatchingLabels{
		LabelName: es.Name, LabelBackend: backend, LabelConfigHash: hash,
	}); err != nil {
		return nil, 0, fmt.Errorf("listing health-check jobs: %w", err)
	}
	var out []checkResult
	for i := range jobs.Items {
		if res, done := jobResult(&jobs.Items[i]); done {
			out = append(out, res)
		}
	}
	return out, len(jobs.Items), nil
}

// jobMessage returns the probe's termination message for a finished Job.
func (r *ExternalServiceReconciler) jobMessage(ctx context.Context, ns, job string) string {
	if r.APIReader == nil {
		return ""
	}
	var pods corev1.PodList
	if err := r.APIReader.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{batchv1.JobNameLabel: job}); err != nil {
		return ""
	}
	for _, p := range pods.Items {
		for _, cs := range p.Status.ContainerStatuses {
			if t := cs.State.Terminated; t != nil && t.Message != "" {
				msg := strings.TrimSpace(t.Message)
				if len(msg) > 256 {
					msg = msg[:256]
				}
				return msg
			}
		}
	}
	return ""
}

func (r *ExternalServiceReconciler) cleanupCronJobs(ctx context.Context, es *esv1.ExternalService, keep map[string]bool) error {
	var list batchv1.CronJobList
	if err := r.List(ctx, &list, client.InNamespace(es.Namespace), client.MatchingLabels{LabelName: es.Name}); err != nil {
		return err
	}
	for i := range list.Items {
		cj := &list.Items[i]
		if keep[cj.Name] || !metav1.IsControlledBy(cj, es) {
			continue
		}
		if err := r.Delete(ctx, cj, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------- Service

func (r *ExternalServiceReconciler) reconcileService(ctx context.Context, es *esv1.ExternalService) (*corev1.Service, error) {
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: es.Name, Namespace: es.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		mutateService(svc, es)
		if svc.Spec.SessionAffinity == corev1.ServiceAffinityNone {
			svc.Spec.SessionAffinityConfig = nil
		}
		return controllerutil.SetControllerReference(es, svc, r.Scheme)
	})
	if err != nil {
		return nil, wrapConflict(err, "Service", es.Name)
	}
	return svc, nil
}

// ---------------------------------------------------------- EndpointSlices

func (r *ExternalServiceReconciler) reconcileEndpointSlices(ctx context.Context, es *esv1.ExternalService, states []endpointState) error {
	desired := desiredEndpoints(states)
	if len(desired) == 0 {
		// Keep an (empty) slice so the Service visibly has no endpoints.
		desired[discoveryv1.AddressTypeIPv4] = nil
	}
	keep := map[string]bool{}
	for fam, eps := range desired {
		slice := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Name: sliceName(es, fam), Namespace: es.Namespace}}
		keep[slice.Name] = true
		_, err := controllerutil.CreateOrUpdate(ctx, r.Client, slice, func() error {
			if !slice.CreationTimestamp.IsZero() && slice.AddressType != fam {
				return fmt.Errorf("EndpointSlice %s has address type %s, expected %s", slice.Name, slice.AddressType, fam)
			}
			mutateEndpointSlice(slice, es, fam, eps)
			return controllerutil.SetControllerReference(es, slice, r.Scheme)
		})
		if err != nil {
			return wrapConflict(err, "EndpointSlice", slice.Name)
		}
	}

	var list discoveryv1.EndpointSliceList
	if err := r.List(ctx, &list, client.InNamespace(es.Namespace), client.MatchingLabels{LabelName: es.Name}); err != nil {
		return err
	}
	for i := range list.Items {
		s := &list.Items[i]
		if keep[s.Name] || !metav1.IsControlledBy(s, es) {
			continue
		}
		if err := r.Delete(ctx, s); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------- Ingress

func (r *ExternalServiceReconciler) reconcileIngress(ctx context.Context, es *esv1.ExternalService) ([]string, error) {
	ing := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: es.Name, Namespace: es.Namespace}}
	if es.Spec.Ingress == nil {
		return nil, r.deleteIfOwned(ctx, es, ing)
	}
	cfg := es.Spec.Ingress
	spec := desiredIngressSpec(es)
	specHash := shortHash(spec)
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, ing, func() error {
		applyLabels(ing, mergeMaps(cfg.Labels, baseLabels(es, "ingress")))
		applyAnnotations(ing, cfg.Annotations)
		if ing.CreationTimestamp.IsZero() || ing.Annotations[AnnotationSpecHash] != specHash {
			ing.Spec = spec
			setAnnotation(ing, AnnotationSpecHash, specHash)
		}
		return controllerutil.SetControllerReference(es, ing, r.Scheme)
	})
	if err != nil {
		return nil, wrapConflict(err, "Ingress", es.Name)
	}
	var addrs []string
	for _, lb := range ing.Status.LoadBalancer.Ingress {
		addrs = append(addrs, firstNonEmpty(lb.IP, lb.Hostname))
	}
	return addrs, nil
}

// -------------------------------------------------------------- HTTPRoute

func (r *ExternalServiceReconciler) reconcileHTTPRoute(ctx context.Context, es *esv1.ExternalService) error {
	route := newHTTPRoute()
	route.SetName(es.Name)
	route.SetNamespace(es.Namespace)
	if es.Spec.HTTPRoute == nil {
		if !r.HTTPRouteAvailable {
			return nil
		}
		return r.deleteIfOwned(ctx, es, route)
	}
	if !r.HTTPRouteAvailable {
		return errors.New("spec.httpRoute is set but the Gateway API HTTPRoute CRD (gateway.networking.k8s.io/v1) is not installed; install it and restart the operator")
	}
	cfg := es.Spec.HTTPRoute
	spec := desiredHTTPRouteSpec(es)
	specHash := shortHash(spec)
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, route, func() error {
		applyLabels(route, mergeMaps(cfg.Labels, baseLabels(es, "httproute")))
		applyAnnotations(route, cfg.Annotations)
		created := route.GetCreationTimestamp()
		if created.IsZero() || route.GetAnnotations()[AnnotationSpecHash] != specHash {
			if err := unstructured.SetNestedField(route.Object, spec, "spec"); err != nil {
				return err
			}
			setAnnotation(route, AnnotationSpecHash, specHash)
		}
		return controllerutil.SetControllerReference(es, route, r.Scheme)
	})
	return wrapConflict(err, "HTTPRoute", es.Name)
}

// ----------------------------------------------------------------- Status

func (r *ExternalServiceReconciler) updateStatus(ctx context.Context, es *esv1.ExternalService, backends []esv1.BackendStatus, svc *corev1.Service, ingressAddrs []string, reconcileErr error) error {
	st := es.Status.DeepCopy()
	st.ObservedGeneration = es.Generation
	st.Backends = backends
	st.ServiceName = es.Name

	// failed: enabled backends not serving because a check failed or the
	// address did not resolve. pending: waiting for a first successful check.
	var ready, failed, pending int
	var notServing []string
	for _, b := range backends {
		switch {
		case b.Ready:
			ready++
		case b.Health == esv1.HealthDisabled:
		case b.Health == esv1.HealthUnknown && len(b.ResolvedAddresses) > 0:
			pending++
			notServing = append(notServing, b.Name+" (pending)")
		default:
			failed++
			notServing = append(notServing, b.Name)
		}
	}
	st.ReadyBackends = fmt.Sprintf("%d/%d", ready, len(backends))

	var ext []string
	if svc != nil {
		for _, lb := range svc.Status.LoadBalancer.Ingress {
			ext = append(ext, firstNonEmpty(lb.IP, lb.Hostname))
		}
	}
	ext = append(ext, ingressAddrs...)
	st.ExternalAddresses = dedupe(ext)

	readyCond := metav1.Condition{Type: ConditionReady, ObservedGeneration: es.Generation}
	switch {
	case reconcileErr != nil:
		readyCond.Status, readyCond.Reason = metav1.ConditionFalse, "ReconcileError"
		readyCond.Message = truncate(reconcileErr.Error(), 1024)
	case ready == 0 && pending > 0 && failed == 0:
		readyCond.Status, readyCond.Reason = metav1.ConditionFalse, "AwaitingHealthChecks"
		readyCond.Message = fmt.Sprintf("Waiting for the first successful health check of %d backend(s); no traffic is forwarded until then", pending)
	case ready == 0:
		readyCond.Status, readyCond.Reason = metav1.ConditionFalse, "NoBackendsAvailable"
		readyCond.Message = "No backend is healthy and resolvable; the Service has no ready endpoints"
	default:
		readyCond.Status, readyCond.Reason = metav1.ConditionTrue, "BackendsAvailable"
		readyCond.Message = fmt.Sprintf("%d of %d backends ready", ready, len(backends))
	}
	meta.SetStatusCondition(&st.Conditions, readyCond)

	degraded := metav1.Condition{Type: ConditionDegraded, ObservedGeneration: es.Generation}
	// The message feeds the "Not Serving" print column, so it always lists
	// every enabled backend without traffic; only failures set Degraded.
	notServingMsg := "none"
	if len(notServing) > 0 {
		notServingMsg = strings.Join(notServing, ", ")
	}
	switch {
	case failed > 0:
		degraded.Status, degraded.Reason = metav1.ConditionTrue, "BackendsUnavailable"
	case pending > 0:
		degraded.Status, degraded.Reason = metav1.ConditionFalse, "AwaitingHealthChecks"
	default:
		degraded.Status, degraded.Reason = metav1.ConditionFalse, "AllBackendsReady"
	}
	degraded.Message = notServingMsg
	meta.SetStatusCondition(&st.Conditions, degraded)

	switch {
	case reconcileErr != nil:
		st.State = esv1.StateError
	case ready == 0 && pending > 0 && failed == 0:
		st.State = esv1.StatePending
	case ready == 0:
		st.State = esv1.StateUnavailable
	case failed > 0:
		st.State = esv1.StateDegraded
	default:
		st.State = esv1.StateHealthy
	}

	if equality.Semantic.DeepEqual(es.Status, *st) {
		return nil
	}
	es.Status = *st
	return r.Status().Update(ctx, es)
}

// ---------------------------------------------------------------- Helpers

func (r *ExternalServiceReconciler) deleteIfOwned(ctx context.Context, es *esv1.ExternalService, obj client.Object) error {
	if err := r.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(obj, es) {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, obj))
}

func setAnnotation(obj metav1.Object, k, v string) {
	a := obj.GetAnnotations()
	if a == nil {
		a = map[string]string{}
	}
	a[k] = v
	obj.SetAnnotations(a)
}

func wrapConflict(err error, kind, name string) error {
	if err == nil {
		return nil
	}
	if apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("%s %q already exists and is not managed by this operator; rename the ExternalService or remove the existing %s", kind, name, kind)
	}
	var owned *controllerutil.AlreadyOwnedError
	if errors.As(err, &owned) {
		return fmt.Errorf("%s %q is owned by another object: %w", kind, name, err)
	}
	return fmt.Errorf("reconciling %s %q: %w", kind, name, err)
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// ------------------------------------------------------------------ Setup

// jobFinished passes only Job events where the Job has just finished.
var jobFinished = predicate.Funcs{
	CreateFunc: func(e event.CreateEvent) bool { return isFinished(e.Object) },
	UpdateFunc: func(e event.UpdateEvent) bool { return isFinished(e.ObjectNew) && !isFinished(e.ObjectOld) },
	DeleteFunc: func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool {
		return false
	},
}

func isFinished(o client.Object) bool {
	j, ok := o.(*batchv1.Job)
	if !ok {
		return false
	}
	_, done := jobResult(j)
	return done
}

func jobToExternalService(_ context.Context, o client.Object) []reconcile.Request {
	name := o.GetLabels()[LabelName]
	if name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: o.GetNamespace(), Name: name}}}
}

// SetupWithManager registers the controller and its watches.
func (r *ExternalServiceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		Named("externalservice").
		For(&esv1.ExternalService{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&corev1.Service{}).
		Owns(&discoveryv1.EndpointSlice{}).
		Owns(&batchv1.CronJob{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&networkingv1.Ingress{}).
		Watches(&batchv1.Job{}, handler.EnqueueRequestsFromMapFunc(jobToExternalService), builder.WithPredicates(jobFinished))
	if r.HTTPRouteAvailable {
		b = b.Owns(newHTTPRoute())
	}
	return b.Complete(r)
}
