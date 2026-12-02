package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	esv1 "github.com/external-services/operator/api/v1alpha1"
	"github.com/external-services/operator/internal/config"
)

const (
	LabelManagedBy  = "app.kubernetes.io/managed-by"
	ManagedByValue  = "external-services-operator"
	LabelComponent  = "app.kubernetes.io/component"
	LabelName       = "externalservices.io/name"
	LabelBackend    = "externalservices.io/backend"
	LabelConfigHash = "externalservices.io/config-hash"

	// AnnotationSpecHash stores a hash of the desired spec so objects with
	// server-side defaults are only rewritten when the desired spec changes.
	AnnotationSpecHash = "externalservices.io/spec-hash"
	// AnnotationAppliedAnnotations lists user annotation keys copied to an
	// object, so removed keys can be cleaned up.
	AnnotationAppliedAnnotations = "externalservices.io/applied-annotations"

	// AnnotationInitialCheck marks the Job that checks a new backend
	// immediately instead of waiting for the CronJob schedule.
	AnnotationInitialCheck = "externalservices.io/initial-check"

	// EndpointSliceManagedBy keeps the built-in EndpointSlice controllers
	// away from the slices this operator writes. It is a label value, so it
	// follows the "<controller>.<domain>" form Kubernetes uses
	// (endpointslice-controller.k8s.io) and must not contain "/".
	EndpointSliceManagedBy = "external-services-operator.externalservices.io"

	cronJobNameMax = 52
)

// HTTPRouteGVK is the Gateway API HTTPRoute kind.
var HTTPRouteGVK = schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "HTTPRoute"}

func boolOr(b *bool, def bool) bool {
	if b == nil {
		return def
	}
	return *b
}

func shortHash(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:10]
}

func baseLabels(es *esv1.ExternalService, component string) map[string]string {
	return map[string]string{
		LabelManagedBy: ManagedByValue,
		LabelName:      es.Name,
		LabelComponent: component,
	}
}

func mergeMaps(maps ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range maps {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

// applyAnnotations sets the user's annotations on obj and removes keys that
// were applied previously but are no longer requested, leaving annotations
// added by other controllers alone.
func applyAnnotations(obj metav1.Object, desired map[string]string) {
	ann := obj.GetAnnotations()
	if ann == nil {
		ann = map[string]string{}
	}
	if prev, ok := ann[AnnotationAppliedAnnotations]; ok && prev != "" {
		for _, k := range strings.Split(prev, ",") {
			if _, keep := desired[k]; !keep {
				delete(ann, k)
			}
		}
	}
	keys := make([]string, 0, len(desired))
	for k, v := range desired {
		ann[k] = v
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) > 0 {
		ann[AnnotationAppliedAnnotations] = strings.Join(keys, ",")
	} else {
		delete(ann, AnnotationAppliedAnnotations)
	}
	obj.SetAnnotations(ann)
}

func applyLabels(obj metav1.Object, desired map[string]string) {
	l := obj.GetLabels()
	if l == nil {
		l = map[string]string{}
	}
	for k, v := range desired {
		l[k] = v
	}
	obj.SetLabels(l)
}

func targetPort(p esv1.ServicePort) int32 {
	if p.TargetPort > 0 {
		return p.TargetPort
	}
	return p.Port
}

func protocol(p esv1.ServicePort) corev1.Protocol {
	if p.Protocol == "" {
		return corev1.ProtocolTCP
	}
	return p.Protocol
}

// ---------------------------------------------------------------- Service

func mutateService(svc *corev1.Service, es *esv1.ExternalService) {
	cfg := es.Spec.Service
	applyLabels(svc, mergeMaps(cfg.Labels, baseLabels(es, "service")))
	applyAnnotations(svc, cfg.Annotations)

	svcType := cfg.Type
	if svcType == "" {
		svcType = corev1.ServiceTypeClusterIP
	}
	// Keep node ports the API server allocated so updates don't churn them.
	allocated := map[string]int32{}
	for _, p := range svc.Spec.Ports {
		allocated[p.Name] = p.NodePort
	}
	ports := make([]corev1.ServicePort, 0, len(es.Spec.Ports))
	for _, p := range es.Spec.Ports {
		sp := corev1.ServicePort{
			Name:        p.Name,
			Port:        p.Port,
			TargetPort:  intstr.FromInt32(targetPort(p)),
			Protocol:    protocol(p),
			AppProtocol: p.AppProtocol,
		}
		if svcType != corev1.ServiceTypeClusterIP {
			sp.NodePort = p.NodePort
			if sp.NodePort == 0 {
				sp.NodePort = allocated[p.Name]
			}
		}
		ports = append(ports, sp)
	}

	svc.Spec.Type = svcType
	svc.Spec.Ports = ports
	svc.Spec.Selector = nil // selector-less: endpoints come from our EndpointSlices
	svc.Spec.SessionAffinity = cfg.SessionAffinity
	if svc.Spec.SessionAffinity == "" {
		svc.Spec.SessionAffinity = corev1.ServiceAffinityNone
	}
	if svcType == corev1.ServiceTypeClusterIP {
		svc.Spec.ExternalTrafficPolicy = ""
		svc.Spec.HealthCheckNodePort = 0
	} else {
		// "Local" would drop all traffic: external endpoints have no node.
		svc.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyCluster
	}
	if svcType == corev1.ServiceTypeLoadBalancer {
		svc.Spec.LoadBalancerIP = cfg.LoadBalancerIP //nolint:staticcheck // still the most portable way to request an IP
		svc.Spec.LoadBalancerSourceRanges = cfg.LoadBalancerSourceRanges
		if cfg.LoadBalancerClass != nil {
			svc.Spec.LoadBalancerClass = cfg.LoadBalancerClass
		}
	} else {
		svc.Spec.LoadBalancerIP = "" //nolint:staticcheck
		svc.Spec.LoadBalancerSourceRanges = nil
		svc.Spec.LoadBalancerClass = nil
		svc.Spec.AllocateLoadBalancerNodePorts = nil
	}
}

// ---------------------------------------------------------- EndpointSlice

// endpointState is one IP and whether it should receive traffic.
type endpointState struct {
	IP    net.IP
	Ready bool
}

func sliceName(es *esv1.ExternalService, family discoveryv1.AddressType) string {
	return es.Name + "-" + strings.ToLower(string(family))
}

// desiredEndpoints groups endpoint IPs by address family. An IP shared by
// several backends is ready if any of those backends is ready.
func desiredEndpoints(states []endpointState) map[discoveryv1.AddressType][]discoveryv1.Endpoint {
	merged := map[string]endpointState{}
	for _, s := range states {
		k := s.IP.String()
		if prev, ok := merged[k]; ok {
			s.Ready = s.Ready || prev.Ready
		}
		merged[k] = s
	}
	out := map[discoveryv1.AddressType][]discoveryv1.Endpoint{}
	for k, s := range merged {
		fam := discoveryv1.AddressTypeIPv6
		if s.IP.To4() != nil {
			fam = discoveryv1.AddressTypeIPv4
		}
		out[fam] = append(out[fam], discoveryv1.Endpoint{
			Addresses: []string{k},
			Conditions: discoveryv1.EndpointConditions{
				Ready:       ptr.To(s.Ready),
				Serving:     ptr.To(s.Ready),
				Terminating: ptr.To(false),
			},
		})
	}
	for fam := range out {
		eps := out[fam]
		sort.Slice(eps, func(i, j int) bool { return eps[i].Addresses[0] < eps[j].Addresses[0] })
	}
	return out
}

func mutateEndpointSlice(slice *discoveryv1.EndpointSlice, es *esv1.ExternalService, family discoveryv1.AddressType, eps []discoveryv1.Endpoint) {
	applyLabels(slice, mergeMaps(baseLabels(es, "endpointslice"), map[string]string{
		discoveryv1.LabelServiceName: es.Name,
		discoveryv1.LabelManagedBy:   EndpointSliceManagedBy,
	}))
	slice.AddressType = family
	if eps == nil {
		eps = []discoveryv1.Endpoint{}
	}
	slice.Endpoints = eps
	ports := make([]discoveryv1.EndpointPort, 0, len(es.Spec.Ports))
	for _, p := range es.Spec.Ports {
		ports = append(ports, discoveryv1.EndpointPort{
			Name:        ptr.To(p.Name),
			Port:        ptr.To(targetPort(p)),
			Protocol:    ptr.To(protocol(p)),
			AppProtocol: p.AppProtocol,
		})
	}
	slice.Ports = ports
}

// ----------------------------------------------------------- Health checks

// resolvedHealthCheck is the HealthCheck with defaults applied (the CRD
// applies the same defaults; this protects against objects created before a
// default existed).
func resolvedHealthCheck(es *esv1.ExternalService) esv1.HealthCheck {
	hc := esv1.HealthCheck{}
	if es.Spec.HealthCheck != nil {
		hc = *es.Spec.HealthCheck.DeepCopy()
	}
	if hc.Enabled == nil {
		hc.Enabled = ptr.To(true)
	}
	if hc.Schedule == "" {
		hc.Schedule = "* * * * *"
	}
	if hc.Type == "" {
		hc.Type = esv1.HealthCheckTCP
	}
	if hc.Port == 0 && len(es.Spec.Ports) > 0 {
		hc.Port = targetPort(es.Spec.Ports[0])
	}
	if hc.Path == "" {
		hc.Path = "/"
	}
	if hc.Method == "" {
		hc.Method = "GET"
	}
	if hc.ExpectedStatus == "" {
		hc.ExpectedStatus = "200-399"
	}
	if hc.TimeoutSeconds <= 0 {
		hc.TimeoutSeconds = 5
	}
	if hc.FailureThreshold <= 0 {
		hc.FailureThreshold = 3
	}
	if hc.SuccessThreshold <= 0 {
		hc.SuccessThreshold = 1
	}
	return hc
}

// backendConfigHash changes whenever a result from an older check would no
// longer describe the backend (new address or different probe).
func backendConfigHash(b esv1.Backend, hc esv1.HealthCheck) string {
	return shortHash(struct {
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
		TLS     *esv1.HealthCheckTLS `json:",omitempty"`
	}{b.Address, hc.Type, hc.Port, hc.Path, hc.Method, hc.Host, hc.Headers, hc.ExpectedStatus, hc.InsecureSkipVerify, hc.TimeoutSeconds, hc.TLS})
}

func cronJobName(esName, backend string) string {
	name := esName + "-hc-" + backend
	if len(name) <= cronJobNameMax {
		return name
	}
	h := shortHash(name)[:8]
	keep := cronJobNameMax - len(h) - 1
	return strings.TrimRight(name[:keep], "-") + "-" + h
}

// initialJobName is the Job name for a backend's immediate first check:
// at most 52 + 1 + 10 = 63 characters, the limit for a Job name.
func initialJobName(cronJob, hash string) string {
	return cronJob + "-" + hash
}

// Where TLS material is mounted in probe pods.
const (
	caMountDir         = "/etc/external-services/ca"
	clientCertMountDir = "/etc/external-services/client-cert"
)

// probeTLS returns the volumes, mounts and probe arguments that give an
// HTTPS check its CA bundle and client certificate. Volumes are optional, so
// a missing Secret or ConfigMap doesn't block the pod; the probe reports it
// as a failed check naming the object instead. The operator never reads them.
func probeTLS(hc esv1.HealthCheck, pc config.ProbePod) ([]corev1.Volume, []corev1.VolumeMount, []string) {
	if hc.Type != esv1.HealthCheckHTTPS {
		return nil, nil, nil
	}
	var vols []corev1.Volume
	var mounts []corev1.VolumeMount
	var args []string

	ca, defaultCA := (*esv1.CABundleSource)(nil), false
	switch {
	case hc.TLS != nil && hc.TLS.CABundle != nil:
		ca = hc.TLS.CABundle
	case pc.DefaultCABundle != nil && !hc.InsecureSkipVerify:
		ca, defaultCA = pc.DefaultCABundle, true
	}
	if ca != nil {
		key := ca.Key
		if key == "" {
			key = "ca.crt"
		}
		items := []corev1.KeyToPath{{Key: key, Path: "ca.crt"}}
		vol := corev1.Volume{Name: "ca-bundle"}
		var source string
		if ca.SecretName != "" {
			vol.Secret = &corev1.SecretVolumeSource{SecretName: ca.SecretName, Items: items, Optional: ptr.To(true), DefaultMode: ptr.To[int32](0o440)}
			source = fmt.Sprintf("Secret %q key %q", ca.SecretName, key)
		} else {
			vol.ConfigMap = &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: ca.ConfigMapName},
				Items:                items, Optional: ptr.To(true), DefaultMode: ptr.To[int32](0o444),
			}
			source = fmt.Sprintf("ConfigMap %q key %q", ca.ConfigMapName, key)
		}
		vols = append(vols, vol)
		mounts = append(mounts, corev1.VolumeMount{Name: vol.Name, MountPath: caMountDir, ReadOnly: true})
		args = append(args, "--ca-file="+caMountDir+"/ca.crt", "--ca-source="+source)
		if defaultCA {
			args = append(args, "--ca-optional")
		}
	}
	if hc.TLS != nil && hc.TLS.ClientCertificateSecretName != "" {
		name := hc.TLS.ClientCertificateSecretName
		vols = append(vols, corev1.Volume{Name: "client-cert", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: name, Optional: ptr.To(true), DefaultMode: ptr.To[int32](0o440),
			Items: []corev1.KeyToPath{{Key: corev1.TLSCertKey, Path: "tls.crt"}, {Key: corev1.TLSPrivateKeyKey, Path: "tls.key"}},
		}}})
		mounts = append(mounts, corev1.VolumeMount{Name: "client-cert", MountPath: clientCertMountDir, ReadOnly: true})
		args = append(args,
			"--cert-file="+clientCertMountDir+"/tls.crt",
			"--key-file="+clientCertMountDir+"/tls.key",
			fmt.Sprintf("--cert-source=Secret %q", name))
	}
	return vols, mounts, args
}

func probeArgs(b esv1.Backend, hc esv1.HealthCheck) []string {
	args := []string{
		"probe",
		"--type=" + string(hc.Type),
		"--address=" + b.Address,
		"--port=" + strconv.Itoa(int(hc.Port)),
		"--timeout=" + strconv.Itoa(int(hc.TimeoutSeconds)) + "s",
	}
	if hc.Type == esv1.HealthCheckHTTP || hc.Type == esv1.HealthCheckHTTPS {
		args = append(args, "--path="+hc.Path, "--method="+hc.Method, "--expected-status="+hc.ExpectedStatus)
		if hc.Host != "" {
			args = append(args, "--host="+hc.Host)
		}
		if hc.InsecureSkipVerify {
			args = append(args, "--insecure-skip-verify")
		}
		keys := make([]string, 0, len(hc.Headers))
		for k := range hc.Headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			args = append(args, "--header="+k+": "+hc.Headers[k])
		}
	}
	return args
}

// desiredCronJobSpec returns the CronJob spec for one backend.
func desiredCronJobSpec(es *esv1.ExternalService, b esv1.Backend, hc esv1.HealthCheck, hash string, pc config.ProbePod) batchv1.CronJobSpec {
	// History only needs to outlive the reconcile that counts each result;
	// health itself is tracked in status. Minimum 1 keeps the newest result
	// of each outcome around for its termination message.
	successful, failed := pc.SuccessfulJobsHistoryLimit, pc.FailedJobsHistoryLimit
	if hc.SuccessfulJobsHistoryLimit != nil {
		successful = *hc.SuccessfulJobsHistoryLimit
	}
	if hc.FailedJobsHistoryLimit != nil {
		failed = *hc.FailedJobsHistoryLimit
	}
	successful, failed = max(successful, 1), max(failed, 1)
	tlsVolumes, tlsMounts, tlsArgs := probeTLS(hc, pc)
	jobLabels := mergeMaps(pc.PodLabels, baseLabels(es, "healthcheck"), map[string]string{
		LabelBackend:    b.Name,
		LabelConfigHash: hash,
	})
	return batchv1.CronJobSpec{
		Schedule:                   hc.Schedule,
		ConcurrencyPolicy:          batchv1.ForbidConcurrent,
		StartingDeadlineSeconds:    ptr.To(pc.StartingDeadlineSeconds),
		SuccessfulJobsHistoryLimit: ptr.To(successful),
		FailedJobsHistoryLimit:     ptr.To(failed),
		JobTemplate: batchv1.JobTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: jobLabels},
			Spec: batchv1.JobSpec{
				BackoffLimit:          ptr.To[int32](0),
				ActiveDeadlineSeconds: ptr.To(int64(hc.TimeoutSeconds) + 50),
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: jobLabels, Annotations: pc.PodAnnotations},
					Spec: corev1.PodSpec{
						RestartPolicy:                corev1.RestartPolicyNever,
						AutomountServiceAccountToken: ptr.To(false),
						ServiceAccountName:           pc.ServiceAccountName,
						ImagePullSecrets:             pc.ImagePullSecrets,
						NodeSelector:                 pc.NodeSelector,
						Tolerations:                  pc.Tolerations,
						Affinity:                     pc.Affinity,
						PriorityClassName:            pc.PriorityClass,
						EnableServiceLinks:           ptr.To(false),
						SecurityContext: &corev1.PodSecurityContext{
							RunAsNonRoot:   ptr.To(true),
							RunAsUser:      ptr.To[int64](65532), // the image's nonroot user
							RunAsGroup:     ptr.To[int64](65532),
							FSGroup:        ptr.To[int64](65532), // lets the probe read 0440 Secret files
							SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
						},
						Volumes: tlsVolumes,
						Containers: []corev1.Container{{
							Name:                     "probe",
							Image:                    pc.Image,
							ImagePullPolicy:          pc.ImagePullPolicy,
							Command:                  pc.Command,
							Args:                     append(probeArgs(b, hc), tlsArgs...),
							VolumeMounts:             tlsMounts,
							Resources:                pc.Resources,
							TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
							SecurityContext: &corev1.SecurityContext{
								AllowPrivilegeEscalation: ptr.To(false),
								ReadOnlyRootFilesystem:   ptr.To(true),
								Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
							},
						}},
					},
				},
			},
		},
	}
}

// ----------------------------------------------------------------- Ingress

func servicePortFor(es *esv1.ExternalService, port int32) int32 {
	if port > 0 {
		return port
	}
	return es.Spec.Ports[0].Port
}

func defaultPaths(paths []esv1.RoutePath) []esv1.RoutePath {
	if len(paths) == 0 {
		return []esv1.RoutePath{{Path: "/", PathType: "Prefix"}}
	}
	out := make([]esv1.RoutePath, len(paths))
	for i, p := range paths {
		if p.Path == "" {
			p.Path = "/"
		}
		if p.PathType == "" {
			p.PathType = "Prefix"
		}
		out[i] = p
	}
	return out
}

func desiredIngressSpec(es *esv1.ExternalService) networkingv1.IngressSpec {
	cfg := es.Spec.Ingress
	spec := networkingv1.IngressSpec{IngressClassName: cfg.ClassName, TLS: cfg.TLS}
	for _, r := range cfg.Rules {
		var paths []networkingv1.HTTPIngressPath
		for _, p := range defaultPaths(r.Paths) {
			pt := networkingv1.PathTypePrefix
			if p.PathType == "Exact" {
				pt = networkingv1.PathTypeExact
			}
			paths = append(paths, networkingv1.HTTPIngressPath{
				Path:     p.Path,
				PathType: ptr.To(pt),
				Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{
					Name: es.Name,
					Port: networkingv1.ServiceBackendPort{Number: servicePortFor(es, p.Port)},
				}},
			})
		}
		spec.Rules = append(spec.Rules, networkingv1.IngressRule{
			Host:             r.Host,
			IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{Paths: paths}},
		})
	}
	return spec
}

// --------------------------------------------------------------- HTTPRoute

func desiredHTTPRouteSpec(es *esv1.ExternalService) map[string]any {
	cfg := es.Spec.HTTPRoute
	parents := make([]any, 0, len(cfg.ParentRefs))
	for _, p := range cfg.ParentRefs {
		ref := map[string]any{"name": p.Name}
		if p.Namespace != "" {
			ref["namespace"] = p.Namespace
		}
		if p.SectionName != "" {
			ref["sectionName"] = p.SectionName
		}
		if p.Port > 0 {
			ref["port"] = int64(p.Port)
		}
		parents = append(parents, ref)
	}
	rules := []any{}
	for _, p := range defaultPaths(cfg.Rules) {
		pt := "PathPrefix"
		if p.PathType == "Exact" {
			pt = "Exact"
		}
		rules = append(rules, map[string]any{
			"matches":     []any{map[string]any{"path": map[string]any{"type": pt, "value": p.Path}}},
			"backendRefs": []any{map[string]any{"name": es.Name, "port": int64(servicePortFor(es, p.Port))}},
		})
	}
	spec := map[string]any{"parentRefs": parents, "rules": rules}
	if len(cfg.Hostnames) > 0 {
		hs := make([]any, len(cfg.Hostnames))
		for i, h := range cfg.Hostnames {
			hs[i] = h
		}
		spec["hostnames"] = hs
	}
	return spec
}

func newHTTPRoute() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(HTTPRouteGVK)
	return u
}
