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
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"sigs.k8s.io/node-readiness-controller/internal/daemon"
	"sigs.k8s.io/node-readiness-controller/internal/info"
)

func TestParseFlags(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		args    []string
		wantErr bool
		check   func(t *testing.T, opts cliOptions)
	}{
		{
			name: "valid defaults with NODE_NAME env",
			env:  map[string]string{"NODE_NAME": "node-1"},
			args: nil,
			check: func(t *testing.T, opts cliOptions) {
				t.Helper()
				if opts.nodeName != "node-1" {
					t.Errorf("nodeName = %q, want node-1", opts.nodeName)
				}
				if !opts.impersonateNode {
					t.Errorf("impersonateNode = false, want true by default")
				}
				if opts.reconcileInterval != daemon.DefaultReconcileInterval {
					t.Errorf("reconcileInterval = %v, want %v", opts.reconcileInterval, daemon.DefaultReconcileInterval)
				}
				if opts.resyncInterval != daemon.DefaultResyncInterval {
					t.Errorf("resyncInterval = %v, want %v", opts.resyncInterval, daemon.DefaultResyncInterval)
				}
				if opts.kubeletSocket != daemon.DefaultKubeletPodsAPISocket {
					t.Errorf("kubeletSocket = %q, want %q", opts.kubeletSocket, daemon.DefaultKubeletPodsAPISocket)
				}
			},
		},
		{
			name: "IMPERSONATE_NODE=false disables impersonation",
			env:  map[string]string{"NODE_NAME": "node-1", "IMPERSONATE_NODE": "false"},
			args: nil,
			check: func(t *testing.T, opts cliOptions) {
				t.Helper()
				if opts.impersonateNode {
					t.Errorf("impersonateNode = true, want false")
				}
			},
		},
		{
			name: "explicit flags override defaults",
			args: []string{
				"--node-name=worker-2",
				"--impersonate-node=false",
				"--reconcile-interval=2s",
				"--resync-interval=1m",
				"--metrics-bind-address=0",
			},
			check: func(t *testing.T, opts cliOptions) {
				t.Helper()
				if opts.nodeName != "worker-2" {
					t.Errorf("nodeName = %q, want worker-2", opts.nodeName)
				}
				if opts.impersonateNode {
					t.Errorf("impersonateNode = true, want false")
				}
				if opts.reconcileInterval != 2*time.Second {
					t.Errorf("reconcileInterval = %v, want 2s", opts.reconcileInterval)
				}
				if opts.resyncInterval != time.Minute {
					t.Errorf("resyncInterval = %v, want 1m", opts.resyncInterval)
				}
				if opts.metricsBindAddr != "0" {
					t.Errorf("metricsBindAddr = %q, want 0", opts.metricsBindAddr)
				}
			},
		},
		{
			name:    "missing node-name rejected",
			args:    nil,
			wantErr: true,
		},
		{
			name:    "negative reconcile-interval rejected",
			args:    []string{"--node-name=n1", "--reconcile-interval=-10s"},
			wantErr: true,
		},
		{
			name:    "zero reconcile-interval rejected",
			args:    []string{"--node-name=n1", "--reconcile-interval=0s"},
			wantErr: true,
		},
		{
			name:    "negative resync-interval rejected",
			args:    []string{"--node-name=n1", "--resync-interval=-5m"},
			wantErr: true,
		},
		{
			name:    "zero resync-interval rejected",
			args:    []string{"--node-name=n1", "--resync-interval=0s"},
			wantErr: true,
		},
		{
			name:    "empty kubelet-socket rejected",
			args:    []string{"--node-name=n1", "--kubelet-socket="},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("NODE_NAME", "")
			t.Setenv("IMPERSONATE_NODE", "")
			for k, v := range tt.env {
				t.Setenv(k, v)
			}

			fs := flag.NewFlagSet(tt.name, flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			opts, err := parseFlags(fs, tt.args)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.check != nil {
				tt.check(t, opts)
			}
		})
	}
}

func TestHTTPEndpoints(t *testing.T) {
	reg := prometheus.NewRegistry()
	_ = daemon.NewMetrics(reg)

	var synced atomic.Bool
	h := newHTTPHandler(reg, synced.Load)

	// /healthz is always 200.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("/healthz status = %d, want 200", rec.Code)
	}

	// /readyz is 503 before initial kubelet sync.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("/readyz before sync status = %d, want 503", rec.Code)
	}

	// /readyz flips to 200 once synced.
	synced.Store(true)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("/readyz after sync status = %d, want 200", rec.Code)
	}

	// /metrics exposes build_info with the embedded version.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d, want 200", rec.Code)
	}
	wantMetric := `node_readiness_daemon_build_info{version="` + info.GetVersion() + `"} 1`
	if !strings.Contains(rec.Body.String(), wantMetric) {
		t.Errorf("/metrics output missing %q:\n%s", wantMetric, rec.Body.String())
	}
}
