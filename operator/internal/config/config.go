// Package config holds operator-wide settings supplied by the Helm chart.
package config

import (
	"fmt"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	esv1 "github.com/external-services/operator/api/v1alpha1"
)

// ProbePod configures the pods that run health checks.
type ProbePod struct {
	// Image that runs "<command> probe ...". Defaults to the operator image.
	Image            string                        `json:"image,omitempty"`
	Command          []string                      `json:"command,omitempty"`
	ImagePullPolicy  corev1.PullPolicy             `json:"imagePullPolicy,omitempty"`
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
	Resources        corev1.ResourceRequirements   `json:"resources,omitempty"`
	NodeSelector     map[string]string             `json:"nodeSelector,omitempty"`
	Tolerations      []corev1.Toleration           `json:"tolerations,omitempty"`
	Affinity         *corev1.Affinity              `json:"affinity,omitempty"`
	PriorityClass    string                        `json:"priorityClassName,omitempty"`
	PodLabels        map[string]string             `json:"podLabels,omitempty"`
	PodAnnotations   map[string]string             `json:"podAnnotations,omitempty"`
	// ServiceAccountName in the ExternalService namespace; empty uses
	// "default". The token is never mounted.
	ServiceAccountName string `json:"serviceAccountName,omitempty"`
	// StartingDeadlineSeconds for the CronJobs.
	StartingDeadlineSeconds int64 `json:"startingDeadlineSeconds,omitempty"`
	// SuccessfulJobsHistoryLimit and FailedJobsHistoryLimit are how many
	// finished health-check Jobs of each outcome are kept per backend; older
	// ones are deleted. Defaults 1 and 2. ExternalServices can override them.
	SuccessfulJobsHistoryLimit int32 `json:"successfulJobsHistoryLimit,omitempty"`
	FailedJobsHistoryLimit     int32 `json:"failedJobsHistoryLimit,omitempty"`
	// DefaultCABundle is trusted by every HTTPS check that doesn't set
	// tls.caBundle (and doesn't skip verification). It must exist in each
	// ExternalService namespace; where it doesn't, checks use the system
	// roots only.
	DefaultCABundle *esv1.CABundleSource `json:"defaultCABundle,omitempty"`
}

// Config is the operator configuration file.
type Config struct {
	Probe ProbePod `json:"probe"`
	// DNSRefreshInterval is the default re-resolution interval for hostname backends.
	DNSRefreshInterval metav1.Duration `json:"dnsRefreshInterval,omitempty"`
	// ResyncInterval is how often every ExternalService is reconciled even
	// without changes.
	ResyncInterval metav1.Duration `json:"resyncInterval,omitempty"`
}

// Default returns a config with every default filled in.
func Default() *Config {
	c := &Config{}
	c.applyDefaults()
	return c
}

func (c *Config) applyDefaults() {
	if c.DNSRefreshInterval.Duration <= 0 {
		c.DNSRefreshInterval.Duration = 60 * time.Second
	}
	if c.ResyncInterval.Duration <= 0 {
		c.ResyncInterval.Duration = 5 * time.Minute
	}
	if len(c.Probe.Command) == 0 {
		c.Probe.Command = []string{"/manager"}
	}
	if c.Probe.ImagePullPolicy == "" {
		c.Probe.ImagePullPolicy = corev1.PullIfNotPresent
	}
	if c.Probe.StartingDeadlineSeconds <= 0 {
		c.Probe.StartingDeadlineSeconds = 60
	}
	if c.Probe.SuccessfulJobsHistoryLimit <= 0 {
		c.Probe.SuccessfulJobsHistoryLimit = 1
	}
	if c.Probe.FailedJobsHistoryLimit <= 0 {
		c.Probe.FailedJobsHistoryLimit = 2
	}
}

// Load reads the config file at path (an empty path yields defaults).
func Load(path string) (*Config, error) {
	c := &Config{}
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading config: %w", err)
		}
		if err := yaml.UnmarshalStrict(b, c); err != nil {
			return nil, fmt.Errorf("parsing config: %w", err)
		}
	}
	c.applyDefaults()
	return c, nil
}
