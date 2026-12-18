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

package metrics

import (
	"context"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	readinessv1alpha1 "sigs.k8s.io/node-readiness-controller/api/v1alpha1"
)

// collectTimeout limits how long a scrape can wait for cached data.
const collectTimeout = 5 * time.Second

// NodeLister lists Nodes for the collector.
type NodeLister interface {
	ListNodes(ctx context.Context) ([]corev1.Node, error)
}

// RuleLister lists NodeReadinessRules for the collector.
type RuleLister interface {
	ListRules(ctx context.Context) ([]*readinessv1alpha1.NodeReadinessRule, error)
}

// RuleNodeCounts holds the number of held and released nodes for a rule.
type RuleNodeCounts struct {
	Held     float64
	Released float64
}

// RuleNodeStateLister lists held and released nodes for each rule.
type RuleNodeStateLister interface {
	ListRuleNodeStates(ctx context.Context, nodes []corev1.Node, rules []*readinessv1alpha1.NodeReadinessRule) (map[string]RuleNodeCounts, error)
}

// RuleBlockedConditions holds blocked node counts by condition.
type RuleBlockedConditions map[string]float64

// BlockedNodesLister lists blocked node counts for each rule and condition.
type BlockedNodesLister interface {
	ListBlockedNodes(ctx context.Context, nodes []corev1.Node, rules []*readinessv1alpha1.NodeReadinessRule) (map[string]RuleBlockedConditions, error)
}

// RuleModeKey identifies a bucket of rules sharing the same enforcement mode and dry-run state.
type RuleModeKey struct {
	EnforcementMode string
	DryRun          bool
}

// RuleInventoryLister counts NodeReadinessRules by enforcement mode and dry-run state.
type RuleInventoryLister interface {
	ListRuleInventory(ctx context.Context, rules []*readinessv1alpha1.NodeReadinessRule) (map[RuleModeKey]float64, error)
}

// RuleMatchedNodesLister lists the number of nodes matching each rule's NodeSelector.
type RuleMatchedNodesLister interface {
	ListRuleMatchedNodes(ctx context.Context, nodes []corev1.Node, rules []*readinessv1alpha1.NodeReadinessRule) (map[string]float64, error)
}

// ReadinessLister aggregates the scrape-time lookups the collector needs.
type ReadinessLister interface {
	NodeLister
	RuleLister
	RuleNodeStateLister
	BlockedNodesLister
	RuleInventoryLister
	RuleMatchedNodesLister
}

var ruleNodesDesc = prometheus.NewDesc(
	"node_readiness_rule_nodes",
	"Number of nodes currently gated or released by the rule.",
	[]string{"rule", "state"},
	nil,
)

var blockedNodesDesc = prometheus.NewDesc(
	"node_readiness_blocked_nodes",
	"Number of held nodes blocked by each unsatisfied required condition. Nodes that already satisfy an anyOf rule are not counted.",
	[]string{"rule", "condition"},
	nil,
)

var ruleInventoryByModeDesc = prometheus.NewDesc(
	"node_readiness_rules",
	"Number of NodeReadinessRules by enforcement mode and dry-run state",
	[]string{"enforcement_mode", "dry_run"},
	nil,
)

var ruleMatchedNodesDesc = prometheus.NewDesc(
	"node_readiness_rule_matched_nodes",
	"Number of nodes matched by a rule's NodeSelector.",
	[]string{"rule"},
	nil,
)

// ReadinessCollector is a prometheus.Collector that reads at scrape time.
type ReadinessCollector struct {
	lister ReadinessLister
}

func NewReadinessCollector(lister ReadinessLister) *ReadinessCollector {
	return &ReadinessCollector{lister: lister}
}

// Describe implements prometheus.Collector.
func (c *ReadinessCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- ruleNodesDesc
	ch <- blockedNodesDesc
	ch <- ruleInventoryByModeDesc
	ch <- ruleMatchedNodesDesc
}

// Collect implements prometheus.Collector.
func (c *ReadinessCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), collectTimeout)
	defer cancel()

	nodes, err := c.lister.ListNodes(ctx)
	if err != nil {
		ctrl.Log.V(2).Info("Failed to list nodes", "error", err)
		return
	}

	rules, err := c.lister.ListRules(ctx)
	if err != nil {
		ctrl.Log.V(2).Info("Failed to list rules", "error", err)
		return
	}

	nodeStatesByRule, err := c.lister.ListRuleNodeStates(ctx, nodes, rules)
	if err != nil {
		ctrl.Log.V(2).Info("Failed to list rule node states", "error", err)
	} else {
		for rule, rc := range nodeStatesByRule {
			ch <- prometheus.MustNewConstMetric(ruleNodesDesc, prometheus.GaugeValue, rc.Held, rule, string(RuleNodeStateHeld))
			ch <- prometheus.MustNewConstMetric(ruleNodesDesc, prometheus.GaugeValue, rc.Released, rule, string(RuleNodeStateReleased))
		}
	}

	blocked, err := c.lister.ListBlockedNodes(ctx, nodes, rules)
	if err != nil {
		ctrl.Log.V(2).Info("Failed to list blocked nodes", "error", err)
	} else {
		for rule, conditions := range blocked {
			for condition, count := range conditions {
				ch <- prometheus.MustNewConstMetric(blockedNodesDesc, prometheus.GaugeValue, count, rule, condition)
			}
		}
	}

	ruleInventory, err := c.lister.ListRuleInventory(ctx, rules)
	if err != nil {
		ctrl.Log.V(2).Info("Failed to list rule inventory", "error", err)
	} else {
		for key, count := range ruleInventory {
			ch <- prometheus.MustNewConstMetric(ruleInventoryByModeDesc, prometheus.GaugeValue, count, key.EnforcementMode, strconv.FormatBool(key.DryRun))
		}
	}

	matched, err := c.lister.ListRuleMatchedNodes(ctx, nodes, rules)
	if err != nil {
		ctrl.Log.V(2).Info("Failed to list rule matched nodes", "error", err)
	} else {
		for rule, count := range matched {
			ch <- prometheus.MustNewConstMetric(ruleMatchedNodesDesc, prometheus.GaugeValue, count, rule)
		}
	}
}
