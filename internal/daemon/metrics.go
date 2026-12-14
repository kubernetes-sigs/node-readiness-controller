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

package daemon

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"sigs.k8s.io/node-readiness-controller/internal/info"
)

const (
	// WriteResultSuccess labels a completed Node status apply.
	WriteResultSuccess = "success"
	// WriteResultError labels a failed Node status apply.
	WriteResultError = "error"
	// WriteResultSkipped labels a no-op Sync that avoided an API write.
	WriteResultSkipped = "skipped"
)

// Metrics holds the Prometheus collectors exposed by the Node Readiness Daemon.
// All recording methods are nil-safe so tests and callers that do not configure
// metrics can leave Options.Metrics nil.
type Metrics struct {
	BuildInfo              prometheus.GaugeFunc
	KubeletSynced          prometheus.Gauge
	KubeletReconnectsTotal prometheus.Counter
	ConditionsLoaded       prometheus.Gauge
	ConfigErrorsTotal      prometheus.Counter
	ConditionWritesTotal   *prometheus.CounterVec
	ConditionWriteDuration prometheus.Histogram
}

// NewMetrics constructs and registers all daemon Prometheus collectors on reg.
// If reg is nil, collectors are constructed without registering them.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		BuildInfo: prometheus.NewGaugeFunc(
			prometheus.GaugeOpts{
				Name: "node_readiness_daemon_build_info",
				Help: "Daemon binary version.",
				ConstLabels: prometheus.Labels{
					"version": info.GetVersion(),
				},
			},
			func() float64 { return 1 },
		),
		KubeletSynced: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "node_readiness_daemon_kubelet_synced",
			Help: "Whether the daemon's kubelet PodsAPI watch cache has completed initial sync (1 = synced, 0 = not synced).",
		}),
		KubeletReconnectsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "node_readiness_daemon_kubelet_reconnects_total",
			Help: "Total number of kubelet PodsAPI watch failures and stream reconnects.",
		}),
		ConditionsLoaded: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "node_readiness_daemon_conditions_loaded",
			Help: "Number of active valid condition configurations currently loaded.",
		}),
		ConfigErrorsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "node_readiness_daemon_config_errors_total",
			Help: "Total number of non-fatal configuration load or validation errors encountered during reloads.",
		}),
		ConditionWritesTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "node_readiness_daemon_condition_writes_total",
				Help: "Total Node condition sync outcomes handled by the daemon.",
			},
			[]string{"result"},
		),
		ConditionWriteDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "node_readiness_daemon_condition_write_duration_seconds",
			Help:    "Duration of API server Node status condition writes.",
			Buckets: []float64{0.005, 0.025, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
		}),
	}

	if reg != nil {
		reg.MustRegister(
			m.BuildInfo,
			m.KubeletSynced,
			m.KubeletReconnectsTotal,
			m.ConditionsLoaded,
			m.ConfigErrorsTotal,
			m.ConditionWritesTotal,
			m.ConditionWriteDuration,
		)
	}
	return m
}

// SetKubeletSynced records whether the pod cache has completed initial sync.
func (m *Metrics) SetKubeletSynced(synced bool) {
	if m == nil {
		return
	}
	if synced {
		m.KubeletSynced.Set(1)
		return
	}
	m.KubeletSynced.Set(0)
}

// IncKubeletReconnect increments the kubelet reconnect counter.
func (m *Metrics) IncKubeletReconnect() {
	if m == nil {
		return
	}
	m.KubeletReconnectsTotal.Inc()
}

// SetConditionsLoaded records the number of active valid condition configs.
func (m *Metrics) SetConditionsLoaded(n int) {
	if m == nil {
		return
	}
	m.ConditionsLoaded.Set(float64(n))
}

// AddConfigErrors adds n to the config error counter.
func (m *Metrics) AddConfigErrors(n int) {
	if m == nil || n <= 0 {
		return
	}
	m.ConfigErrorsTotal.Add(float64(n))
}

// RecordConditionWrite records one condition sync outcome and, when an API
// write was attempted (result != skipped), observes its duration.
func (m *Metrics) RecordConditionWrite(result string, dur time.Duration) {
	if m == nil {
		return
	}
	m.ConditionWritesTotal.WithLabelValues(result).Inc()
	if result != WriteResultSkipped {
		m.ConditionWriteDuration.Observe(dur.Seconds())
	}
}
