// Command manager runs the External-Services operator. Invoked as
// "manager probe ..." it instead runs a single backend health check.
package main

import (
	"flag"
	"fmt"
	"net"
	"os"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	esv1 "github.com/external-services/operator/api/v1alpha1"
	"github.com/external-services/operator/internal/config"
	"github.com/external-services/operator/internal/controller"
	"github.com/external-services/operator/internal/probe"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "probe" {
		os.Exit(probe.Main(os.Args[2:]))
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	var (
		metricsAddr     string
		probeAddr       string
		watchNamespaces string
		configPath      string
		leaderElect     bool
	)
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "metrics endpoint address; \"0\" disables it")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "liveness/readiness endpoint address")
	flag.StringVar(&watchNamespaces, "watch-namespaces", "", "comma-separated namespaces to watch; empty watches all")
	flag.StringVar(&configPath, "config", "", "path to the operator config file")
	flag.BoolVar(&leaderElect, "leader-elect", false, "enable leader election (required for more than one replica)")
	zapOpts := zap.Options{}
	zapOpts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))
	log := ctrl.Log.WithName("setup")

	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	if cfg.Probe.Image == "" {
		cfg.Probe.Image = os.Getenv("OPERATOR_IMAGE")
	}
	if cfg.Probe.Image == "" {
		return fmt.Errorf("no health-check image configured (set probe.image or OPERATOR_IMAGE)")
	}

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	if err := esv1.AddToScheme(scheme); err != nil {
		return err
	}

	var nsList []string
	for _, ns := range strings.Split(watchNamespaces, ",") {
		if ns = strings.TrimSpace(ns); ns != "" {
			nsList = append(nsList, ns)
		}
	}
	cacheOpts := controller.CacheOptions(nsList)
	if len(nsList) > 0 {
		log.Info("watching namespaces", "namespaces", nsList)
	} else {
		log.Info("watching all namespaces")
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                        scheme,
		Cache:                         cacheOpts,
		Metrics:                       metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress:        probeAddr,
		LeaderElection:                leaderElect,
		LeaderElectionID:              "external-services-operator.externalservices.io",
		LeaderElectionNamespace:       os.Getenv("POD_NAMESPACE"),
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		return fmt.Errorf("creating manager: %w", err)
	}

	_, err = mgr.GetRESTMapper().RESTMapping(controller.HTTPRouteGVK.GroupKind(), controller.HTTPRouteGVK.Version)
	httpRoute := err == nil
	log.Info("Gateway API HTTPRoute support", "available", httpRoute)

	r := &controller.ExternalServiceReconciler{
		Client:             mgr.GetClient(),
		APIReader:          mgr.GetAPIReader(),
		Scheme:             mgr.GetScheme(),
		Recorder:           mgr.GetEventRecorder("external-services-operator"),
		Config:             cfg,
		Resolver:           net.DefaultResolver,
		HTTPRouteAvailable: httpRoute,
		Metrics:            controller.NewMetrics(metrics.Registry),
	}
	if err := r.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setting up controller: %w", err)
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}

	log.Info("starting manager")
	return mgr.Start(ctrl.SetupSignalHandler())
}
