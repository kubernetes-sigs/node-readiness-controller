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

// Command node-readiness-daemon is the Node Readiness Daemon (NRD): a node-local
// component that watches pod health via the Kubelet PodsAPI (KEP-4188) and
// publishes Node.status.conditions consumed by the Node Readiness Controller.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"

	"sigs.k8s.io/node-readiness-controller/internal/daemon"
	"sigs.k8s.io/node-readiness-controller/internal/info"
)

const (
	defaultMetricsBindAddr = ":9446"
	httpReadHeaderTimeout  = 10 * time.Second
	httpShutdownTimeout    = 5 * time.Second
	kubeClientTimeout      = 30 * time.Second
)

type cliOptions struct {
	nodeName          string
	configDir         string
	kubeletSocket     string
	kubeconfig        string
	impersonateNode   bool
	reconcileInterval time.Duration
	resyncInterval    time.Duration
	metricsBindAddr   string
}

func main() {
	klog.InitFlags(nil)
	err := run(os.Args[1:])
	klog.Flush()
	if err != nil {
		os.Exit(1)
	}
}

func parseFlags(fs *flag.FlagSet, args []string) (cliOptions, error) {
	var opts cliOptions
	fs.StringVar(&opts.nodeName, "node-name", os.Getenv("NODE_NAME"), "Name of the node this daemon runs on (defaults to NODE_NAME env).")
	fs.StringVar(&opts.configDir, "config-dir", "/etc/node-readiness/conditions.d", "Directory of drop-in condition config YAML files.")
	fs.StringVar(&opts.kubeletSocket, "kubelet-socket", daemon.DefaultKubeletPodsAPISocket, "Path to the Kubelet PodsAPI unix socket (KEP-4188; Beta and enabled by default in Kubernetes 1.37+).")
	fs.StringVar(&opts.kubeconfig, "kubeconfig", "", "Path to kubeconfig (out-of-cluster). Empty uses in-cluster config.")
	fs.BoolVar(&opts.impersonateNode, "impersonate-node", os.Getenv("IMPERSONATE_NODE") != "false", "Write conditions as system:node:<node-name> for constrained impersonation (enabled by default; set to false or IMPERSONATE_NODE=false to disable).")
	fs.DurationVar(&opts.reconcileInterval, "reconcile-interval", daemon.DefaultReconcileInterval, "Periodic reconcile interval (must be > 0).")
	fs.DurationVar(&opts.resyncInterval, "resync-interval", daemon.DefaultResyncInterval, "Slow resync interval: force-reapply owned conditions even if unchanged to repair external edits (must be > 0).")
	fs.StringVar(&opts.metricsBindAddr, "metrics-bind-address", defaultMetricsBindAddr, "Bind address for /metrics, /healthz, and /readyz HTTP endpoints (set to \"0\" to disable).")

	if err := fs.Parse(args); err != nil {
		return cliOptions{}, err
	}
	if err := validateOptions(opts); err != nil {
		return cliOptions{}, err
	}
	return opts, nil
}

func validateOptions(opts cliOptions) error {
	if opts.nodeName == "" {
		return fmt.Errorf("node-name is required (set --node-name or NODE_NAME)")
	}
	if opts.kubeletSocket == "" {
		return fmt.Errorf("kubelet-socket must not be empty")
	}
	if opts.reconcileInterval <= 0 {
		return fmt.Errorf("reconcile-interval must be positive (got %v)", opts.reconcileInterval)
	}
	if opts.resyncInterval <= 0 {
		return fmt.Errorf("resync-interval must be positive (got %v)", opts.resyncInterval)
	}
	return nil
}

// run holds main's body so deferred cleanups execute before the process exits
// (os.Exit in main would skip them).
func run(args []string) error {
	opts, err := parseFlags(flag.CommandLine, args)
	if err != nil {
		klog.ErrorS(err, "invalid flags")
		return err
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()

	registry := prometheus.NewRegistry()
	metrics := daemon.NewMetrics(registry)

	client, err := buildClient(opts.kubeconfig, opts.impersonateNode, opts.nodeName)
	if err != nil {
		klog.ErrorS(err, "failed to build kubernetes client")
		return err
	}
	writer := daemon.NewNodeConditionWriter(client, opts.nodeName, clock.RealClock{}, metrics)

	d := daemon.New(daemon.Options{
		Source:            daemon.NewKubeletPodSource(opts.kubeletSocket),
		Store:             daemon.NewConfigStore(opts.configDir),
		Writer:            writer,
		Clock:             clock.RealClock{},
		Metrics:           metrics,
		ReconcileInterval: opts.reconcileInterval,
		ResyncInterval:    opts.resyncInterval,
	})

	if opts.metricsBindAddr != "" && opts.metricsBindAddr != "0" {
		srv := &http.Server{
			Addr:              opts.metricsBindAddr,
			Handler:           newHTTPHandler(registry, d.Synced),
			ReadHeaderTimeout: httpReadHeaderTimeout,
		}
		go func() {
			klog.InfoS("serving metrics and health endpoints", "address", opts.metricsBindAddr)
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				klog.ErrorS(err, "HTTP server failed", "address", opts.metricsBindAddr)
			}
		}()
		defer func() {
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), httpShutdownTimeout)
			defer shutdownCancel()
			if err := srv.Shutdown(shutdownCtx); err != nil {
				klog.ErrorS(err, "HTTP server shutdown failed")
			}
		}()
	}

	klog.InfoS("starting node-readiness-daemon",
		"version", info.GetVersionString(),
		"node", opts.nodeName,
		"configDir", opts.configDir,
		"kubeletSocket", opts.kubeletSocket,
		"impersonateNode", opts.impersonateNode,
		"reconcileInterval", opts.reconcileInterval,
		"resyncInterval", opts.resyncInterval,
	)
	if err := d.Run(ctx); err != nil && ctx.Err() == nil {
		klog.ErrorS(err, "daemon exited with error")
		return err
	}
	klog.InfoS("node-readiness-daemon stopped")
	return nil
}

func newHTTPHandler(reg prometheus.Gatherer, synced func() bool) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if synced != nil && synced() {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Error(w, "kubelet pod cache not synced", http.StatusServiceUnavailable)
	})
	return mux
}

func buildClient(kubeconfig string, impersonate bool, nodeName string) (kubernetes.Interface, error) {
	var cfg *rest.Config
	var err error
	if kubeconfig != "" {
		cfg, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	} else {
		cfg, err = rest.InClusterConfig()
	}
	if err != nil {
		return nil, err
	}
	cfg.Timeout = kubeClientTimeout
	if impersonate {
		cfg.Impersonate = rest.ImpersonationConfig{UserName: "system:node:" + nodeName}
		klog.InfoS("impersonating node identity for writes", "as", cfg.Impersonate.UserName)
	}
	return kubernetes.NewForConfig(cfg)
}
