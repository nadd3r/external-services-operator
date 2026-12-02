package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ExternalServiceSpec describes an external server (or pool of servers) that
// should be reachable from inside, and optionally from outside, the cluster.
// Backend and port names must be unique (enforced by listType=map).
type ExternalServiceSpec struct {
	// Backends are the external servers that traffic is load balanced across.
	// Each backend is health checked on its own; an unhealthy backend is marked
	// not-ready in the EndpointSlice without affecting the healthy ones.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=100
	// +listType=map
	// +listMapKey=name
	Backends []Backend `json:"backends"`

	// Ports exposed by the generated Service. Traffic arriving on Port is
	// forwarded to TargetPort on every backend.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=20
	// +listType=map
	// +listMapKey=name
	Ports []ServicePort `json:"ports"`

	// HealthCheck configures the CronJobs that probe each backend.
	// +optional
	HealthCheck *HealthCheck `json:"healthCheck,omitempty"`

	// Service controls how the generated Service listens for traffic
	// (ClusterIP, NodePort or LoadBalancer).
	// +optional
	Service ServiceConfig `json:"service,omitempty"`

	// Ingress, when set, creates a networking.k8s.io/v1 Ingress that routes to
	// the generated Service.
	// +optional
	Ingress *IngressConfig `json:"ingress,omitempty"`

	// HTTPRoute, when set, creates a Gateway API HTTPRoute attached to an
	// existing Gateway. Requires the Gateway API CRDs in the cluster.
	// +optional
	HTTPRoute *HTTPRouteConfig `json:"httpRoute,omitempty"`

	// DNSRefreshInterval is how often backends given as hostnames are
	// re-resolved to IP addresses. Defaults to the operator's setting (60s).
	// +optional
	DNSRefreshInterval *metav1.Duration `json:"dnsRefreshInterval,omitempty"`
}

// Backend is one external server.
type Backend struct {
	// Name identifies the backend. Used in the health-check CronJob name and
	// in status.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=30
	Name string `json:"name"`

	// Address is an IPv4/IPv6 address or a DNS hostname. Hostnames are
	// resolved by the operator and every resolved IP is added to the
	// EndpointSlice.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Address string `json:"address"`

	// Enabled set to false drains the backend: it stays defined but is marked
	// not-ready and is not health checked.
	// +kubebuilder:default=true
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
}

// ServicePort maps a Service port to a port on the backends.
type ServicePort struct {
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=15
	Name string `json:"name"`

	// Port the Service listens on.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`

	// TargetPort on the backends. Defaults to Port.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	TargetPort int32 `json:"targetPort,omitempty"`

	// +kubebuilder:validation:Enum=TCP;UDP;SCTP
	// +kubebuilder:default=TCP
	// +optional
	Protocol corev1.Protocol `json:"protocol,omitempty"`

	// AppProtocol hint (for example "http", "https", "kubernetes.io/h2c").
	// +optional
	AppProtocol *string `json:"appProtocol,omitempty"`

	// NodePort to request when service.type is NodePort or LoadBalancer.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	NodePort int32 `json:"nodePort,omitempty"`
}

// HealthCheckType selects the probe used against each backend.
// +kubebuilder:validation:Enum=TCP;HTTP;HTTPS
type HealthCheckType string

const (
	HealthCheckTCP   HealthCheckType = "TCP"
	HealthCheckHTTP  HealthCheckType = "HTTP"
	HealthCheckHTTPS HealthCheckType = "HTTPS"
)

// HealthCheck configures backend probing. One CronJob is created per backend.
//
// A backend receives no traffic until it has passed SuccessThreshold checks
// in a row. The first check runs immediately when a backend is added or its
// address changes; later checks follow Schedule.
// +kubebuilder:validation:XValidation:rule="!has(self.path) || self.path.startsWith('/')",message="path must start with /"
// +kubebuilder:validation:XValidation:rule="!has(self.tls) || self.type == 'HTTPS'",message="tls requires type HTTPS"
// +kubebuilder:validation:XValidation:rule="!(has(self.insecureSkipVerify) && self.insecureSkipVerify && has(self.tls) && has(self.tls.caBundle))",message="tls.caBundle has no effect with insecureSkipVerify; remove one of them"
type HealthCheck struct {
	// Enabled set to false skips health checking; every enabled backend is
	// then marked ready immediately and always. Turning checks on for
	// backends that are already serving keeps them serving until a check
	// actually fails.
	// +kubebuilder:default=true
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// Schedule in cron format. Kubernetes CronJobs run at most once per minute.
	// +kubebuilder:default="* * * * *"
	// +optional
	Schedule string `json:"schedule,omitempty"`

	// +kubebuilder:default=TCP
	// +optional
	Type HealthCheckType `json:"type,omitempty"`

	// Port to probe on each backend. Defaults to the first port's targetPort.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`

	// Path for HTTP/HTTPS checks.
	// +kubebuilder:default="/"
	// +optional
	Path string `json:"path,omitempty"`

	// Method for HTTP/HTTPS checks.
	// +kubebuilder:validation:Enum=GET;HEAD;POST;OPTIONS
	// +kubebuilder:default=GET
	// +optional
	Method string `json:"method,omitempty"`

	// Host header (and TLS SNI) for HTTP/HTTPS checks. Defaults to the
	// backend address.
	// +optional
	Host string `json:"host,omitempty"`

	// Headers added to HTTP/HTTPS check requests.
	// +optional
	Headers map[string]string `json:"headers,omitempty"`

	// ExpectedStatus is a comma-separated list of status codes and ranges
	// that count as healthy, for example "200-299,301".
	// +kubebuilder:validation:Pattern=`^[0-9]{3}(-[0-9]{3})?(,[0-9]{3}(-[0-9]{3})?)*$`
	// +kubebuilder:default="200-399"
	// +optional
	ExpectedStatus string `json:"expectedStatus,omitempty"`

	// InsecureSkipVerify disables TLS certificate verification for HTTPS
	// checks. Prefer tls.caBundle to trust an internal CA instead.
	// +optional
	InsecureSkipVerify bool `json:"insecureSkipVerify,omitempty"`

	// TLS configures certificates for HTTPS checks: an internal CA to trust
	// and an optional client certificate for backends that require mTLS.
	// +optional
	TLS *HealthCheckTLS `json:"tls,omitempty"`

	// TimeoutSeconds for a single probe.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=50
	// +kubebuilder:default=5
	// +optional
	TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"`

	// FailureThreshold is how many consecutive failed checks mark a healthy
	// backend unhealthy.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10
	// +kubebuilder:default=3
	// +optional
	FailureThreshold int32 `json:"failureThreshold,omitempty"`

	// SuccessfulJobsHistoryLimit is how many successful health-check Jobs
	// (and their pods) are kept per backend; older ones are deleted
	// automatically. Defaults to the operator setting (chart value
	// healthCheckPods.successfulJobsHistoryLimit, 1). Health is tracked in
	// status, so this does not affect the thresholds.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	SuccessfulJobsHistoryLimit *int32 `json:"successfulJobsHistoryLimit,omitempty"`

	// FailedJobsHistoryLimit is how many failed health-check Jobs (and their
	// pods) are kept per backend; older ones are deleted automatically.
	// Once the backend passes SuccessThreshold checks in a row again, all of
	// its failed Jobs are deleted. Defaults to the operator setting (chart
	// value healthCheckPods.failedJobsHistoryLimit, 2).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	FailedJobsHistoryLimit *int32 `json:"failedJobsHistoryLimit,omitempty"`

	// SuccessThreshold is how many consecutive successful checks a new
	// backend needs before it first receives traffic, and an unhealthy
	// backend needs before it receives traffic again.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10
	// +kubebuilder:default=1
	// +optional
	SuccessThreshold int32 `json:"successThreshold,omitempty"`
}

// HealthCheckTLS configures certificates for HTTPS health checks. The
// referenced Secrets and ConfigMaps must be in the ExternalService's
// namespace. They are mounted into the probe pod; the operator itself never
// reads them. If one is missing, the check fails with a message saying which.
type HealthCheckTLS struct {
	// CABundle holds PEM CA certificates to trust, for example your
	// organization's internal root and intermediate CAs. They are trusted in
	// addition to the public CAs in the image. Defaults to the chart's
	// healthCheckPods.defaultCABundle, if set.
	// +optional
	CABundle *CABundleSource `json:"caBundle,omitempty"`

	// ClientCertificateSecretName is a kubernetes.io/tls Secret (keys
	// tls.crt and tls.key) presented to backends that require client
	// certificates (mTLS).
	// +kubebuilder:validation:MaxLength=253
	// +optional
	ClientCertificateSecretName string `json:"clientCertificateSecretName,omitempty"`
}

// CABundleSource points at PEM CA certificates in a ConfigMap or Secret.
// +kubebuilder:validation:XValidation:rule="has(self.configMapName) != has(self.secretName)",message="set exactly one of configMapName or secretName"
type CABundleSource struct {
	// ConfigMapName holding the bundle (for example one distributed by
	// cert-manager trust-manager).
	// +kubebuilder:validation:MaxLength=253
	// +optional
	ConfigMapName string `json:"configMapName,omitempty"`

	// SecretName holding the bundle.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	SecretName string `json:"secretName,omitempty"`

	// Key in the ConfigMap or Secret that contains the PEM bundle.
	// +kubebuilder:default="ca.crt"
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Key string `json:"key,omitempty"`
}

// ServiceConfig controls the generated Service.
// +kubebuilder:validation:XValidation:rule="!has(self.loadBalancerIP) || self.type == 'LoadBalancer'",message="loadBalancerIP requires type LoadBalancer"
type ServiceConfig struct {
	// +kubebuilder:validation:Enum=ClusterIP;NodePort;LoadBalancer
	// +kubebuilder:default=ClusterIP
	// +optional
	Type corev1.ServiceType `json:"type,omitempty"`

	// LoadBalancerIP requests a specific IP (honoured by MetalLB, kube-vip and
	// some cloud providers; others use annotations instead).
	// +optional
	LoadBalancerIP string `json:"loadBalancerIP,omitempty"`

	// +optional
	LoadBalancerClass *string `json:"loadBalancerClass,omitempty"`

	// +optional
	LoadBalancerSourceRanges []string `json:"loadBalancerSourceRanges,omitempty"`

	// +kubebuilder:validation:Enum=None;ClientIP
	// +optional
	SessionAffinity corev1.ServiceAffinity `json:"sessionAffinity,omitempty"`

	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`

	// +optional
	Labels map[string]string `json:"labels,omitempty"`
}

// IngressConfig describes an Ingress that routes to the generated Service.
type IngressConfig struct {
	// +optional
	ClassName *string `json:"className,omitempty"`

	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`

	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// +kubebuilder:validation:MinItems=1
	Rules []IngressRule `json:"rules"`

	// +optional
	TLS []networkingv1.IngressTLS `json:"tls,omitempty"`
}

// IngressRule is a host plus the paths routed for it.
type IngressRule struct {
	// Host, or empty for all hosts.
	// +optional
	Host string `json:"host,omitempty"`

	// Paths routed to the Service. Defaults to a single "/" Prefix path.
	// +optional
	Paths []RoutePath `json:"paths,omitempty"`
}

// RoutePath is one path routed to a Service port.
type RoutePath struct {
	// +kubebuilder:default="/"
	// +optional
	Path string `json:"path,omitempty"`

	// PathType: Prefix or Exact.
	// +kubebuilder:validation:Enum=Prefix;Exact
	// +kubebuilder:default=Prefix
	// +optional
	PathType string `json:"pathType,omitempty"`

	// Port is the Service port to route to. Defaults to the first port.
	// +optional
	Port int32 `json:"port,omitempty"`
}

// HTTPRouteConfig describes a Gateway API HTTPRoute.
type HTTPRouteConfig struct {
	// ParentRefs are the Gateways (or listeners) this route attaches to.
	// +kubebuilder:validation:MinItems=1
	ParentRefs []ParentReference `json:"parentRefs"`

	// +optional
	Hostnames []string `json:"hostnames,omitempty"`

	// Rules default to a single "/" PathPrefix match on the first port.
	// +optional
	Rules []RoutePath `json:"rules,omitempty"`

	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`

	// +optional
	Labels map[string]string `json:"labels,omitempty"`
}

// ParentReference identifies a Gateway API parent.
type ParentReference struct {
	Name string `json:"name"`
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// +optional
	SectionName string `json:"sectionName,omitempty"`
	// +optional
	Port int32 `json:"port,omitempty"`
}

// BackendHealth is the health state of one backend.
type BackendHealth string

const (
	HealthHealthy   BackendHealth = "Healthy"
	HealthUnhealthy BackendHealth = "Unhealthy"
	HealthUnknown   BackendHealth = "Unknown"
	HealthDisabled  BackendHealth = "Disabled"
	HealthUnchecked BackendHealth = "Unchecked"
)

// ExternalServiceState is the overall state of an ExternalService.
// +kubebuilder:validation:Enum=Pending;Healthy;Degraded;Unavailable;Error
type ExternalServiceState string

const (
	StatePending     ExternalServiceState = "Pending"
	StateHealthy     ExternalServiceState = "Healthy"
	StateDegraded    ExternalServiceState = "Degraded"
	StateUnavailable ExternalServiceState = "Unavailable"
	StateError       ExternalServiceState = "Error"
)

// BackendStatus reports the observed state of one backend.
type BackendStatus struct {
	Name    string `json:"name"`
	Address string `json:"address"`

	// ResolvedAddresses are the IPs currently in the EndpointSlice for this backend.
	// +optional
	ResolvedAddresses []string `json:"resolvedAddresses,omitempty"`

	// Health is Unknown (not checked yet; no traffic), Healthy, Unhealthy,
	// Disabled (drained with enabled=false) or Unchecked (health checks off).
	Health BackendHealth `json:"health"`
	// Ready is true when the backend's endpoints are marked ready in the
	// EndpointSlice and it receives traffic.
	Ready bool `json:"ready"`

	// +optional
	ConsecutiveSuccesses int32 `json:"consecutiveSuccesses,omitempty"`
	// +optional
	ConsecutiveFailures int32 `json:"consecutiveFailures,omitempty"`

	// +optional
	LastCheckTime *metav1.Time `json:"lastCheckTime,omitempty"`
	// +optional
	LastCheckJob string `json:"lastCheckJob,omitempty"`
	// +optional
	LastCheckMessage string `json:"lastCheckMessage,omitempty"`
	// +optional
	LastTransitionTime *metav1.Time `json:"lastTransitionTime,omitempty"`

	// ConfigHash ties the health state to the backend address and check
	// settings; changing either resets the state.
	// +optional
	ConfigHash string `json:"configHash,omitempty"`

	// +optional
	Message string `json:"message,omitempty"`
}

// ExternalServiceStatus is the observed state of an ExternalService.
type ExternalServiceStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// +optional
	Backends []BackendStatus `json:"backends,omitempty"`

	// State summarizes the resource: Pending (no backend has passed its first
	// health check yet, so no traffic is forwarded), Healthy (no enabled
	// backend is failing), Degraded (some backends are failing while others
	// serve traffic), Unavailable (no backend can receive traffic) or Error
	// (the operator could not reconcile every owned resource).
	// +optional
	State ExternalServiceState `json:"state,omitempty"`

	// ReadyBackends is a "ready/total" summary, for example "2/3".
	// +optional
	ReadyBackends string `json:"readyBackends,omitempty"`

	// +optional
	ServiceName string `json:"serviceName,omitempty"`

	// ExternalAddresses are the LoadBalancer IPs or hostnames, if any.
	// +optional
	ExternalAddresses []string `json:"externalAddresses,omitempty"`
}

// ExternalService forwards traffic received by the cluster to one or more
// servers outside it, with per-backend health checking.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=extsvc;exsvc,categories=all
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.service.type`
// +kubebuilder:printcolumn:name="Backends",type=string,JSONPath=`.status.readyBackends`
// +kubebuilder:printcolumn:name="Status",type=string,JSONPath=`.status.state`
// +kubebuilder:printcolumn:name="Not Serving",type=string,priority=1,JSONPath=`.status.conditions[?(@.type=="Degraded")].message`
// +kubebuilder:printcolumn:name="External",type=string,JSONPath=`.status.externalAddresses[0]`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z]([-a-z0-9]*[a-z0-9])?$') && size(self.metadata.name) <= 63",message="name must be a valid DNS-1035 label (it is used as the Service name)"
type ExternalService struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ExternalServiceSpec   `json:"spec,omitempty"`
	Status ExternalServiceStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ExternalServiceList contains a list of ExternalService.
type ExternalServiceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ExternalService `json:"items"`
}

func init() {
	SchemeBuilder.Register(&ExternalService{}, &ExternalServiceList{})
}
