/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	"go.uber.org/zap/zapcore"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/client-go/rest"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	nodereadinessiov1alpha1 "sigs.k8s.io/node-readiness-controller/api/v1alpha1"
	"sigs.k8s.io/node-readiness-controller/internal/controller"
	"sigs.k8s.io/node-readiness-controller/internal/info"
	"sigs.k8s.io/node-readiness-controller/internal/metrics"
	"sigs.k8s.io/node-readiness-controller/internal/webhook"
	// +kubebuilder:scaffold:imports
)

const (
	defaultKubeAPIQPS               = -1
	defaultKubeAPIBurst             = -1
	defaultNodeConcurrentReconciles = 1
	defaultRuleConcurrentReconciles = 1

	// DefaultControllerNamespace is the default namespace where the controller and its ConfigMaps reside.
	DefaultControllerNamespace = "nrr-system"
	// DefaultConfigMapName is the name of the ConfigMap storing readiness taints.
	DefaultConfigMapName = "readiness-taints"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")

	metricsAddr                   string
	enableLeaderElection          bool
	probeAddr                     string
	enableWebhook                 bool
	metricsSecure                 bool
	metricsCertDir                string
	leaderElectionNamespace       string
	enableNodeStateMetrics        bool
	enableNodeReadinessEvaluation bool
	pprofAddr                     string
	kubeAPIQPS                    float64
	kubeAPIBurst                  int
	nodeConcurrentReconciles      int
	ruleConcurrentReconciles      int
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(nodereadinessiov1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

//nolint:gocyclo
func main() {
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.BoolVar(&metricsSecure, "metrics-secure", false,
		"If set, the metrics endpoint is served securely via HTTPS. "+
			"Requires certificate and key.")
	flag.StringVar(&metricsCertDir, "metrics-cert-dir", "",
		"The directory where the certificates for metrics are located.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.StringVar(&pprofAddr, "pprof-bind-address", "", "The address the pprof endpoint binds to. Leave empty to disable.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&enableWebhook, "enable-webhook", false,
		"Enable validation webhook. Requires TLS certificates to be configured.")
	flag.StringVar(&leaderElectionNamespace, "leader-election-namespace", "", "The namespace where the leader election resource will be created.")
	flag.BoolVar(&enableNodeStateMetrics, "enable-node-state-metrics", false,
		"Enable aggregate node state metrics on node updates.")
	flag.BoolVar(&enableNodeReadinessEvaluation, "enable-node-readiness-evaluation", false,
		"Enable NodeReadinessEvaluation writes. When set, one NRE object is created per node")
	flag.Float64Var(&kubeAPIQPS, "kube-api-qps", defaultKubeAPIQPS,
		"Maximum queries per second to the API server from this client. "+
			"Raise together with --kube-api-burst on large clusters.")
	flag.IntVar(&kubeAPIBurst, "kube-api-burst", defaultKubeAPIBurst,
		"Maximum number of queries that should be allowed in one burst.")
	flag.IntVar(&nodeConcurrentReconciles, "node-concurrent-reconciles", defaultNodeConcurrentReconciles,
		"Maximum number of Node objects reconciled concurrently. "+
			"Raise on large clusters to reduce readiness-taint latency during node join/condition updates.")
	flag.IntVar(&ruleConcurrentReconciles, "rule-concurrent-reconciles", defaultRuleConcurrentReconciles,
		"Maximum number of NodeReadinessRule objects reconciled concurrently.")

	opts := zap.Options{
		Development:     true,
		StacktraceLevel: zapcore.PanicLevel,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	ctrl.Log.Info(fmt.Sprintf("version: %s", info.GetVersionString()))

	if err := validateKubeAPIFlags(kubeAPIQPS, kubeAPIBurst); err != nil {
		setupLog.Error(err, "invalid flags")
		os.Exit(1)
	}

	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		CertDir:       metricsCertDir,
		SecureServing: metricsSecure,
		FilterProvider: func() func(c *rest.Config, httpClient *http.Client) (metricsserver.Filter, error) {
			if metricsSecure {
				return filters.WithAuthenticationAndAuthorization
			}
			return nil
		}(),
	}

	controllerNamespace := resolveControllerNamespace()

	restConfig := ctrl.GetConfigOrDie()
	restConfig.QPS = float32(kubeAPIQPS)
	restConfig.Burst = kubeAPIBurst

	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme:                  scheme,
		Metrics:                 metricsServerOptions,
		HealthProbeBindAddress:  probeAddr,
		PprofBindAddress:        pprofAddr,
		LeaderElection:          enableLeaderElection,
		LeaderElectionID:        "ba65f13e.readiness.node.x-k8s.io",
		LeaderElectionNamespace: leaderElectionNamespace,
		Cache: cache.Options{
			ByObject: map[client.Object]cache.ByObject{
				&corev1.ConfigMap{}: {
					Namespaces: map[string]cache.Config{
						controllerNamespace: {},
					},
				},
			},
		},
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	// Initialize readiness-taints ConfigMap on manager startup.
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      DefaultConfigMapName,
				Namespace: controllerNamespace,
			},
			Data: map[string]string{
				"taint-keys": "",
			},
		}
		err := mgr.GetClient().Create(ctx, cm)
		if err != nil && !apierrors.IsAlreadyExists(err) {
			setupLog.Error(err, "unable to initialize readiness-taints configmap; will retry during reconciliation", "namespace", controllerNamespace)
			return nil
		}
		return nil
	})); err != nil {
		setupLog.Error(err, "failed to add readiness-taints ConfigMap initialization to manager")
		os.Exit(1)
	}

	// Create Kubernetes clientset for direct API access
	clientset, err := kubernetes.NewForConfig(mgr.GetConfig())
	if err != nil {
		setupLog.Error(err, "unable to create kubernetes clientset")
		os.Exit(1)
	}

	// Create the main RuleReadinessController
	readinessController := controller.NewRuleReadinessController(mgr, clientset, enableNodeStateMetrics, enableNodeReadinessEvaluation, controllerNamespace)

	// Register the scrape-time collector.
	crmetrics.Registry.MustRegister(metrics.NewReadinessCollector(readinessController))

	// Create reconcilers linked to the main controller
	ruleReconciler := &controller.RuleReconciler{
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		Controller:              readinessController,
		MaxConcurrentReconciles: ruleConcurrentReconciles,
	}

	nodeReconciler := &controller.NodeReconciler{
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		Controller:              readinessController,
		MaxConcurrentReconciles: nodeConcurrentReconciles,
	}

	// Setup controllers with manager
	ctx := ctrl.SetupSignalHandler()
	if err := ruleReconciler.SetupWithManager(ctx, mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "NodeReadinessRule")
		os.Exit(1)
	}
	if err := nodeReconciler.SetupWithManager(ctx, mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Node")
		os.Exit(1)
	}

	if enableNodeReadinessEvaluation {
		setupLog.Info("NodeReadinessEvaluation writing enabled")
	}

	// Setup webhook (conditional based on flag)
	if enableWebhook {
		// Read rules from the API server rather than the informer cache, which
		// lags behind and would miss a conflicting rule created moments earlier.
		nodeReadinessWebhook := webhook.NewNodeReadinessRuleWebhook(mgr.GetAPIReader())
		if err := nodeReadinessWebhook.SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create webhook", "webhook", "NodeReadinessRule")
			os.Exit(1)
		}
		setupLog.Info("webhook enabled")
	} else {
		setupLog.Info("webhook disabled")
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// validateKubeAPIFlags rejects a positive --kube-api-qps without a positive
// --kube-api-burst. client-go refuses that pair when building a clientset, and
// a controller-runtime client built from it fails every request, so the
// controller would exit later with a message that names neither flag.
func validateKubeAPIFlags(qps float64, burst int) error {
	if qps > 0 && burst <= 0 {
		return fmt.Errorf("--kube-api-burst must be greater than 0 when --kube-api-qps is set (got --kube-api-qps=%v --kube-api-burst=%d)", qps, burst)
	}
	return nil
}

// resolveControllerNamespace resolves the namespace where the controller and its ConfigMaps reside.
func resolveControllerNamespace() string {
	if ns := os.Getenv("POD_NAMESPACE"); ns != "" {
		return ns
	}
	if leaderElectionNamespace != "" {
		return leaderElectionNamespace
	}
	return DefaultControllerNamespace
}
