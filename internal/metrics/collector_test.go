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
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	readinessv1alpha1 "sigs.k8s.io/node-readiness-controller/api/v1alpha1"
)

// stubLister is a test double for ReadinessLister.
type stubLister struct {
	nodes    []corev1.Node
	nodesErr error

	rules    []*readinessv1alpha1.NodeReadinessRule
	rulesErr error

	counts map[string]RuleNodeCounts
	err    error

	blocked    map[string]RuleBlockedConditions
	blockedErr error

	inventory    map[RuleModeKey]float64
	inventoryErr error

	matched    map[string]float64
	matchedErr error

	mu                    sync.Mutex
	gotNodesForRuleStates []corev1.Node
	gotNodesForBlocked    []corev1.Node
	gotNodesForMatched    []corev1.Node
	gotRulesForRuleStates []*readinessv1alpha1.NodeReadinessRule
	gotRulesForBlocked    []*readinessv1alpha1.NodeReadinessRule
	gotRulesForInventory  []*readinessv1alpha1.NodeReadinessRule
	gotRulesForMatched    []*readinessv1alpha1.NodeReadinessRule
}

func (s *stubLister) ListNodes(_ context.Context) ([]corev1.Node, error) {
	if s.nodesErr != nil {
		return nil, s.nodesErr
	}
	return s.nodes, nil
}

func (s *stubLister) ListRules(_ context.Context) ([]*readinessv1alpha1.NodeReadinessRule, error) {
	if s.rulesErr != nil {
		return nil, s.rulesErr
	}
	return s.rules, nil
}

func (s *stubLister) ListRuleNodeStates(_ context.Context, nodes []corev1.Node, rules []*readinessv1alpha1.NodeReadinessRule) (map[string]RuleNodeCounts, error) {
	s.mu.Lock()
	s.gotNodesForRuleStates = nodes
	s.gotRulesForRuleStates = rules
	s.mu.Unlock()
	if s.err != nil {
		return nil, s.err
	}
	return s.counts, nil
}

func (s *stubLister) ListBlockedNodes(_ context.Context, nodes []corev1.Node, rules []*readinessv1alpha1.NodeReadinessRule) (map[string]RuleBlockedConditions, error) {
	s.mu.Lock()
	s.gotNodesForBlocked = nodes
	s.gotRulesForBlocked = rules
	s.mu.Unlock()
	if s.blockedErr != nil {
		return nil, s.blockedErr
	}
	return s.blocked, nil
}

func (s *stubLister) ListRuleInventory(_ context.Context, rules []*readinessv1alpha1.NodeReadinessRule) (map[RuleModeKey]float64, error) {
	s.mu.Lock()
	s.gotRulesForInventory = rules
	s.mu.Unlock()
	if s.inventoryErr != nil {
		return nil, s.inventoryErr
	}
	return s.inventory, nil
}

func (s *stubLister) ListRuleMatchedNodes(_ context.Context, nodes []corev1.Node, rules []*readinessv1alpha1.NodeReadinessRule) (map[string]float64, error) {
	s.mu.Lock()
	s.gotNodesForMatched = nodes
	s.gotRulesForMatched = rules
	s.mu.Unlock()
	if s.matchedErr != nil {
		return nil, s.matchedErr
	}
	return s.matched, nil
}

func TestReadinessCollector_NoRules(t *testing.T) {
	c := NewReadinessCollector(&stubLister{counts: map[string]RuleNodeCounts{}})

	expected := ``
	if err := testutil.CollectAndCompare(c, strings.NewReader(expected), "node_readiness_rule_nodes"); err != nil {
		t.Fatalf("unexpected collect mismatch: %v", err)
	}
}

func TestReadinessCollector_ZeroMatches(t *testing.T) {
	c := NewReadinessCollector(&stubLister{counts: map[string]RuleNodeCounts{
		"gpu-ready": {Held: 0, Released: 0},
	}})

	expected := `
		# HELP node_readiness_rule_nodes Number of nodes currently gated or released by the rule.
		# TYPE node_readiness_rule_nodes gauge
		node_readiness_rule_nodes{rule="gpu-ready",state="held"} 0
		node_readiness_rule_nodes{rule="gpu-ready",state="released"} 0
	`
	if err := testutil.CollectAndCompare(c, strings.NewReader(expected), "node_readiness_rule_nodes"); err != nil {
		t.Fatalf("unexpected collect mismatch: %v", err)
	}
}

func TestReadinessCollector_MixedHeldReleased(t *testing.T) {
	c := NewReadinessCollector(&stubLister{counts: map[string]RuleNodeCounts{
		"gpu-ready": {Held: 3, Released: 7},
		"cni-ready": {Held: 0, Released: 10},
	}})

	expected := `
		# HELP node_readiness_rule_nodes Number of nodes currently gated or released by the rule.
		# TYPE node_readiness_rule_nodes gauge
		node_readiness_rule_nodes{rule="gpu-ready",state="held"} 3
		node_readiness_rule_nodes{rule="gpu-ready",state="released"} 7
		node_readiness_rule_nodes{rule="cni-ready",state="held"} 0
		node_readiness_rule_nodes{rule="cni-ready",state="released"} 10
	`
	if err := testutil.CollectAndCompare(c, strings.NewReader(expected), "node_readiness_rule_nodes"); err != nil {
		t.Fatalf("unexpected collect mismatch: %v", err)
	}
}

func TestReadinessCollector_PassesThroughLister(t *testing.T) {
	c := NewReadinessCollector(&stubLister{counts: map[string]RuleNodeCounts{
		"active-rule": {Held: 1, Released: 1},
	}})

	expected := `
		# HELP node_readiness_rule_nodes Number of nodes currently gated or released by the rule.
		# TYPE node_readiness_rule_nodes gauge
		node_readiness_rule_nodes{rule="active-rule",state="held"} 1
		node_readiness_rule_nodes{rule="active-rule",state="released"} 1
	`
	if err := testutil.CollectAndCompare(c, strings.NewReader(expected), "node_readiness_rule_nodes"); err != nil {
		t.Fatalf("unexpected collect mismatch: %v", err)
	}
}

func TestReadinessCollector_ListError(t *testing.T) {
	c := NewReadinessCollector(&stubLister{err: errors.New("cache not synced")})

	expected := ``
	if err := testutil.CollectAndCompare(c, strings.NewReader(expected), "node_readiness_rule_nodes"); err != nil {
		t.Fatalf("unexpected collect mismatch: %v", err)
	}
}

func TestReadinessCollector_MatchedNodes(t *testing.T) {
	c := NewReadinessCollector(&stubLister{
		counts:  map[string]RuleNodeCounts{},
		matched: map[string]float64{"gpu-ready": 3, "dry-run-rule": 5},
	})

	expected := `
		# HELP node_readiness_rule_matched_nodes Number of nodes matched by a rule's NodeSelector.
		# TYPE node_readiness_rule_matched_nodes gauge
		node_readiness_rule_matched_nodes{rule="gpu-ready"} 3
		node_readiness_rule_matched_nodes{rule="dry-run-rule"} 5
	`
	if err := testutil.CollectAndCompare(c, strings.NewReader(expected), "node_readiness_rule_matched_nodes"); err != nil {
		t.Fatalf("unexpected collect mismatch: %v", err)
	}
}

func TestReadinessCollector_MatchedNodesListError_DoesNotBlockRuleNodes(t *testing.T) {
	c := NewReadinessCollector(&stubLister{
		counts:     map[string]RuleNodeCounts{"gpu-ready": {Held: 1, Released: 2}},
		matchedErr: errors.New("cache not synced"),
	})

	expected := `
		# HELP node_readiness_rule_nodes Number of nodes currently gated or released by the rule.
		# TYPE node_readiness_rule_nodes gauge
		node_readiness_rule_nodes{rule="gpu-ready",state="held"} 1
		node_readiness_rule_nodes{rule="gpu-ready",state="released"} 2
	`
	if err := testutil.CollectAndCompare(c, strings.NewReader(expected), "node_readiness_rule_nodes"); err != nil {
		t.Fatalf("unexpected collect mismatch: %v", err)
	}

	expectedMatched := ``
	if err := testutil.CollectAndCompare(c, strings.NewReader(expectedMatched), "node_readiness_rule_matched_nodes"); err != nil {
		t.Fatalf("unexpected collect mismatch: %v", err)
	}
}

func TestReadinessCollector_RuleNodesListError_DoesNotBlockMatchedNodes(t *testing.T) {
	c := NewReadinessCollector(&stubLister{
		err:     errors.New("cache not synced"),
		matched: map[string]float64{"gpu-ready": 4},
	})

	expected := ``
	if err := testutil.CollectAndCompare(c, strings.NewReader(expected), "node_readiness_rule_nodes"); err != nil {
		t.Fatalf("unexpected collect mismatch: %v", err)
	}

	expectedMatched := `
		# HELP node_readiness_rule_matched_nodes Number of nodes matched by a rule's NodeSelector.
		# TYPE node_readiness_rule_matched_nodes gauge
		node_readiness_rule_matched_nodes{rule="gpu-ready"} 4
	`
	if err := testutil.CollectAndCompare(c, strings.NewReader(expectedMatched), "node_readiness_rule_matched_nodes"); err != nil {
		t.Fatalf("unexpected collect mismatch: %v", err)
	}
}

func TestReadinessCollector_BlockedNodes_NoRules(t *testing.T) {
	c := NewReadinessCollector(&stubLister{blocked: map[string]RuleBlockedConditions{}})

	expected := ``
	if err := testutil.CollectAndCompare(c, strings.NewReader(expected), "node_readiness_blocked_nodes"); err != nil {
		t.Fatalf("unexpected collect mismatch: %v", err)
	}
}

func TestReadinessCollector_BlockedNodes_MixedAndZero(t *testing.T) {
	c := NewReadinessCollector(&stubLister{blocked: map[string]RuleBlockedConditions{
		"gpu-ready": {"GPUDriverReady": 2, "CNIReady": 0},
	}})

	expected := `
		# HELP node_readiness_blocked_nodes Number of held nodes blocked by each unsatisfied required condition. Nodes that already satisfy an anyOf rule are not counted.
		# TYPE node_readiness_blocked_nodes gauge
		node_readiness_blocked_nodes{condition="GPUDriverReady",rule="gpu-ready"} 2
		node_readiness_blocked_nodes{condition="CNIReady",rule="gpu-ready"} 0
	`
	if err := testutil.CollectAndCompare(c, strings.NewReader(expected), "node_readiness_blocked_nodes"); err != nil {
		t.Fatalf("unexpected collect mismatch: %v", err)
	}
}

func TestReadinessCollector_BlockedNodes_ListError(t *testing.T) {
	c := NewReadinessCollector(&stubLister{
		counts:     map[string]RuleNodeCounts{"gpu-ready": {Held: 1, Released: 0}},
		blockedErr: errors.New("cache not synced"),
	})

	expected := ``
	if err := testutil.CollectAndCompare(c, strings.NewReader(expected), "node_readiness_blocked_nodes"); err != nil {
		t.Fatalf("unexpected collect mismatch: %v", err)
	}
}

func collectAll(t *testing.T, c *ReadinessCollector) map[string][]*dto.Metric {
	t.Helper()

	ch := make(chan prometheus.Metric, 16)
	c.Collect(ch)
	close(ch)

	out := make(map[string][]*dto.Metric)
	for m := range ch {
		name := "node_readiness_rule_nodes"
		switch m.Desc() {
		case blockedNodesDesc:
			name = "node_readiness_blocked_nodes"
		case ruleInventoryByModeDesc:
			name = "node_readiness_rules"
		case ruleMatchedNodesDesc:
			name = "node_readiness_rule_matched_nodes"
		}

		pb := &dto.Metric{}
		if err := m.Write(pb); err != nil {
			t.Fatalf("unexpected error writing metric %s: %v", name, err)
		}
		out[name] = append(out[name], pb)
	}
	return out
}

func TestReadinessCollector_RuleNodesErrorDoesNotBlockBlockedNodes(t *testing.T) {
	c := NewReadinessCollector(&stubLister{
		err:          errors.New("cache not synced"),
		blocked:      map[string]RuleBlockedConditions{"gpu-ready": {"GPUDriverReady": 2}},
		inventoryErr: errors.New("rule inventory cache not synced"),
	})

	got := collectAll(t, c)

	if len(got["node_readiness_rule_nodes"]) != 0 {
		t.Fatalf("expected no node_readiness_rule_nodes metrics when ListRuleNodeStates fails, got %v", got["node_readiness_rule_nodes"])
	}

	blockedMetrics := got["node_readiness_blocked_nodes"]
	if len(blockedMetrics) != 1 {
		t.Fatalf("expected node_readiness_blocked_nodes to still be emitted despite ListRuleNodeStates failing, got %v", blockedMetrics)
	}
	if got, want := blockedMetrics[0].GetGauge().GetValue(), 2.0; got != want {
		t.Fatalf("blocked_nodes value = %v, want %v", got, want)
	}
}

func TestReadinessCollector_BlockedNodesErrorDoesNotBlockRuleNodes(t *testing.T) {
	c := NewReadinessCollector(&stubLister{
		counts:       map[string]RuleNodeCounts{"gpu-ready": {Held: 3, Released: 1}},
		blockedErr:   errors.New("cache not synced"),
		inventoryErr: errors.New("rule inventory cache not synced"),
	})

	got := collectAll(t, c)

	ruleNodesMetrics := got["node_readiness_rule_nodes"]
	if len(ruleNodesMetrics) != 2 {
		t.Fatalf("expected node_readiness_rule_nodes (held+released) to still be emitted despite ListBlockedNodes failing, got %v", ruleNodesMetrics)
	}

	if len(got["node_readiness_blocked_nodes"]) != 0 {
		t.Fatalf("expected no node_readiness_blocked_nodes metrics when ListBlockedNodes fails, got %v", got["node_readiness_blocked_nodes"])
	}
}

func TestReadinessCollector_NodeListErrorSkipsBothMetrics(t *testing.T) {
	stub := &stubLister{
		nodesErr:  errors.New("node cache not synced"),
		counts:    map[string]RuleNodeCounts{"gpu-ready": {Held: 1, Released: 1}},
		blocked:   map[string]RuleBlockedConditions{"gpu-ready": {"GPUDriverReady": 1}},
		inventory: map[RuleModeKey]float64{{EnforcementMode: "continuous", DryRun: false}: 1},
		matched:   map[string]float64{"gpu-ready": 1},
	}
	c := NewReadinessCollector(stub)

	got := collectAll(t, c)

	if len(got["node_readiness_rule_nodes"]) != 0 {
		t.Fatalf("expected no node_readiness_rule_nodes metrics when ListNodes fails, got %v", got["node_readiness_rule_nodes"])
	}
	if len(got["node_readiness_blocked_nodes"]) != 0 {
		t.Fatalf("expected no node_readiness_blocked_nodes metrics when ListNodes fails, got %v", got["node_readiness_blocked_nodes"])
	}
	if len(got["node_readiness_rules"]) != 0 {
		t.Fatalf("expected no node_readiness_rules metrics when ListNodes fails, got %v", got["node_readiness_rules"])
	}
	if len(got["node_readiness_rule_matched_nodes"]) != 0 {
		t.Fatalf("expected no node_readiness_rule_matched_nodes metrics when ListNodes fails, got %v", got["node_readiness_rule_matched_nodes"])
	}

	if stub.gotNodesForRuleStates != nil || stub.gotNodesForBlocked != nil || stub.gotNodesForMatched != nil || stub.gotRulesForInventory != nil {
		t.Fatalf("expected Collect to short-circuit before calling any counting method, but ListRuleNodeStates got %v, ListBlockedNodes got %v, ListRuleMatchedNodes got %v, ListRuleInventory got %v",
			stub.gotNodesForRuleStates, stub.gotNodesForBlocked, stub.gotNodesForMatched, stub.gotRulesForInventory)
	}
}

func TestReadinessCollector_NodesSharedBetweenAllListers(t *testing.T) {
	nodes := []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}}
	stub := &stubLister{
		nodes:   nodes,
		counts:  map[string]RuleNodeCounts{},
		blocked: map[string]RuleBlockedConditions{},
		matched: map[string]float64{},
	}
	c := NewReadinessCollector(stub)

	ch := make(chan prometheus.Metric, 4)
	c.Collect(ch)
	close(ch)
	for range ch {
	}

	if len(stub.gotNodesForRuleStates) != 1 || stub.gotNodesForRuleStates[0].Name != "node-a" {
		t.Fatalf("ListRuleNodeStates did not receive the shared node snapshot: %v", stub.gotNodesForRuleStates)
	}
	if len(stub.gotNodesForBlocked) != 1 || stub.gotNodesForBlocked[0].Name != "node-a" {
		t.Fatalf("ListBlockedNodes did not receive the shared node snapshot: %v", stub.gotNodesForBlocked)
	}
	if len(stub.gotNodesForMatched) != 1 || stub.gotNodesForMatched[0].Name != "node-a" {
		t.Fatalf("ListRuleMatchedNodes did not receive the shared node snapshot: %v", stub.gotNodesForMatched)
	}
}

func TestReadinessCollector_RuleListErrorSkipsBothMetrics(t *testing.T) {
	stub := &stubLister{
		rulesErr:  errors.New("rule cache not synced"),
		counts:    map[string]RuleNodeCounts{"gpu-ready": {Held: 1, Released: 1}},
		blocked:   map[string]RuleBlockedConditions{"gpu-ready": {"GPUDriverReady": 1}},
		inventory: map[RuleModeKey]float64{{EnforcementMode: "continuous", DryRun: false}: 1},
		matched:   map[string]float64{"gpu-ready": 1},
	}
	c := NewReadinessCollector(stub)

	got := collectAll(t, c)

	if len(got["node_readiness_rule_nodes"]) != 0 {
		t.Fatalf("expected no node_readiness_rule_nodes metrics when ListRules fails, got %v", got["node_readiness_rule_nodes"])
	}
	if len(got["node_readiness_blocked_nodes"]) != 0 {
		t.Fatalf("expected no node_readiness_blocked_nodes metrics when ListRules fails, got %v", got["node_readiness_blocked_nodes"])
	}
	if len(got["node_readiness_rules"]) != 0 {
		t.Fatalf("expected no node_readiness_rules metrics when ListRules fails, got %v", got["node_readiness_rules"])
	}
	if len(got["node_readiness_rule_matched_nodes"]) != 0 {
		t.Fatalf("expected no node_readiness_rule_matched_nodes metrics when ListRules fails, got %v", got["node_readiness_rule_matched_nodes"])
	}

	if stub.gotRulesForRuleStates != nil || stub.gotRulesForBlocked != nil || stub.gotRulesForMatched != nil || stub.gotRulesForInventory != nil {
		t.Fatalf("expected Collect to short-circuit before calling any counting method, but ListRuleNodeStates got %v, ListBlockedNodes got %v, ListRuleMatchedNodes got %v, ListRuleInventory got %v",
			stub.gotRulesForRuleStates, stub.gotRulesForBlocked, stub.gotRulesForMatched, stub.gotRulesForInventory)
	}
}

func TestReadinessCollector_RulesSharedBetweenAllListers(t *testing.T) {
	rules := []*readinessv1alpha1.NodeReadinessRule{{ObjectMeta: metav1.ObjectMeta{Name: "gpu-ready"}}}
	stub := &stubLister{
		rules:     rules,
		counts:    map[string]RuleNodeCounts{},
		blocked:   map[string]RuleBlockedConditions{},
		inventory: map[RuleModeKey]float64{},
		matched:   map[string]float64{},
	}
	c := NewReadinessCollector(stub)

	ch := make(chan prometheus.Metric, 4)
	c.Collect(ch)
	close(ch)
	for range ch {
	}

	if len(stub.gotRulesForRuleStates) != 1 || stub.gotRulesForRuleStates[0].Name != "gpu-ready" {
		t.Fatalf("ListRuleNodeStates did not receive the shared rule snapshot: %v", stub.gotRulesForRuleStates)
	}
	if len(stub.gotRulesForBlocked) != 1 || stub.gotRulesForBlocked[0].Name != "gpu-ready" {
		t.Fatalf("ListBlockedNodes did not receive the shared rule snapshot: %v", stub.gotRulesForBlocked)
	}
	if len(stub.gotRulesForMatched) != 1 || stub.gotRulesForMatched[0].Name != "gpu-ready" {
		t.Fatalf("ListRuleMatchedNodes did not receive the shared rule snapshot: %v", stub.gotRulesForMatched)
	}
	if len(stub.gotRulesForInventory) != 1 || stub.gotRulesForInventory[0].Name != "gpu-ready" {
		t.Fatalf("ListRuleInventory did not receive the shared rule snapshot: %v", stub.gotRulesForInventory)
	}
}

func TestReadinessCollector_RuleInventory_ByModeAndDryRun(t *testing.T) {
	c := NewReadinessCollector(&stubLister{
		counts:  map[string]RuleNodeCounts{},
		blocked: map[string]RuleBlockedConditions{},
		inventory: map[RuleModeKey]float64{
			{EnforcementMode: "bootstrap-only", DryRun: false}: 2,
			{EnforcementMode: "continuous", DryRun: true}:      1,
		},
	})

	expected := `
		# HELP node_readiness_rules Number of NodeReadinessRules by enforcement mode and dry-run state
		# TYPE node_readiness_rules gauge
		node_readiness_rules{dry_run="false",enforcement_mode="bootstrap-only"} 2
		node_readiness_rules{dry_run="true",enforcement_mode="continuous"} 1
	`
	if err := testutil.CollectAndCompare(c, strings.NewReader(expected), "node_readiness_rules"); err != nil {
		t.Fatalf("unexpected collect mismatch: %v", err)
	}
}

func TestReadinessCollector_RuleInventoryErrorSkipsBothInventoryMetrics(t *testing.T) {
	stub := &stubLister{
		counts:       map[string]RuleNodeCounts{},
		blocked:      map[string]RuleBlockedConditions{},
		inventoryErr: errors.New("cache not synced"),
	}
	c := NewReadinessCollector(stub)

	ch := make(chan prometheus.Metric, 8)
	c.Collect(ch)
	close(ch)

	for m := range ch {
		if m.Desc() == ruleInventoryByModeDesc {
			t.Fatalf("expected no rule inventory metrics when ListRuleInventory fails, got %v", m.Desc())
		}
	}
}

func TestReadinessCollector_RuleInventoryReceivesSharedRules(t *testing.T) {
	rules := []*readinessv1alpha1.NodeReadinessRule{{ObjectMeta: metav1.ObjectMeta{Name: "gpu-ready"}}}
	stub := &stubLister{
		rules:     rules,
		counts:    map[string]RuleNodeCounts{},
		blocked:   map[string]RuleBlockedConditions{},
		inventory: map[RuleModeKey]float64{},
	}
	c := NewReadinessCollector(stub)

	ch := make(chan prometheus.Metric, 8)
	c.Collect(ch)
	close(ch)
	for range ch {
	}

	if len(stub.gotRulesForInventory) != 1 || stub.gotRulesForInventory[0].Name != "gpu-ready" {
		t.Fatalf("ListRuleInventory did not receive the shared rule snapshot: %v", stub.gotRulesForInventory)
	}
}

func TestReadinessCollector_CollectAndLint(t *testing.T) {
	c := NewReadinessCollector(&stubLister{
		nodes: []corev1.Node{{}},
		counts: map[string]RuleNodeCounts{
			"gpu-ready": {Held: 3, Released: 7},
		},
		blocked: map[string]RuleBlockedConditions{
			"gpu-ready": {"GPUDriverReady": 2, "CNIReady": 0},
		},
		inventory: map[RuleModeKey]float64{
			{EnforcementMode: "bootstrap-only", DryRun: false}: 1,
		},
		matched: map[string]float64{
			"gpu-ready": 10,
		},
	})

	problems, err := testutil.CollectAndLint(c)
	if err != nil {
		t.Fatalf("CollectAndLint error: %v", err)
	}
	for _, p := range problems {
		t.Errorf("lint problem: metric=%s text=%s", p.Metric, p.Text)
	}
}

func TestReadinessCollector_ConcurrentCollect(t *testing.T) {
	c := NewReadinessCollector(&stubLister{
		counts:  map[string]RuleNodeCounts{"gpu-ready": {Held: 3, Released: 7}},
		blocked: map[string]RuleBlockedConditions{"gpu-ready": {"GPUDriverReady": 3}},
		inventory: map[RuleModeKey]float64{
			{EnforcementMode: "continuous", DryRun: false}: 1,
		},
		matched: map[string]float64{"gpu-ready": 10},
	})

	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Exercise concurrent Collect calls for race detection.
			ch := make(chan prometheus.Metric, 4)
			done := make(chan struct{})
			go func() {
				for range ch {
				}
				close(done)
			}()
			c.Collect(ch)
			close(ch)
			<-done
		}()
	}
	wg.Wait()
}
