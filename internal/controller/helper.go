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

package controller

import (
	"encoding/json"
	"maps"
	"slices"
	"sort"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	readinessv1alpha1 "sigs.k8s.io/node-readiness-controller/api/v1alpha1"
)

//nolint:godot
const (
	// bootstrapAnnotationPrefix is the common prefix for all bootstrap completion
	// annotations on a Node. The suffix is the rule's metadata.uid (RFC 4122 UUID,
	// ~36 chars), which is immutable for the object's lifetime and globally unique.
	//
	// Full key format: readiness.k8s.io/bootstrap-completed-<ruleUID>
	// Value format:    {"rule-name":"<ruleName>"}   (for human readability)
	bootstrapAnnotationPrefix = "readiness.k8s.io/bootstrap-completed-"
)

// bootstrapAnnotationKey returns the annotation key for a rule's bootstrap
// completion state, using the rule's UID as the suffix.
func bootstrapAnnotationKey(uid types.UID) string {
	return bootstrapAnnotationPrefix + string(uid)
}

// bootstrapAnnotationValue returns the JSON-encoded value to store in the
// bootstrap annotation. It includes the rule name for human readability.
func bootstrapAnnotationValue(ruleName string) string {
	v := struct {
		RuleName string `json:"rule-name"`
	}{RuleName: ruleName}
	b, err := json.Marshal(v)
	if err != nil {
		return `{"rule-name":""}` // should never happen
	}
	return string(b)
}

// legacyBootstrapAnnotationKey returns the old-format annotation key used
// before the UID migration: readiness.k8s.io/bootstrap-completed-<ruleName>.
func legacyBootstrapAnnotationKey(ruleName string) string {
	return bootstrapAnnotationPrefix + ruleName
}

// conditionsEqual checks if two condition slices are equal.
func conditionsEqual(a, b []corev1.NodeCondition) bool {
	if len(a) != len(b) {
		return false
	}

	// Create map for quick lookup
	aMap := make(map[corev1.NodeConditionType]corev1.ConditionStatus)
	for _, cond := range a {
		aMap[cond.Type] = cond.Status
	}

	for _, cond := range b {
		if status, exists := aMap[cond.Type]; !exists || status != cond.Status {
			return false
		}
	}

	return true
}

// taintIdentity is the equality-relevant identity of a taint for
// taintsEqual. TimeAdded is intentionally excluded: the predicate in
// node_controller.go only cares whether the taint set changed semantically.
type taintIdentity struct {
	Key    string
	Value  string
	Effect corev1.TaintEffect
}

// taintsEqual checks if two taint slices are equal as multisets.
func taintsEqual(a, b []corev1.Taint) bool {
	if len(a) != len(b) {
		return false
	}

	counts := make(map[taintIdentity]int, len(a))
	for _, taint := range a {
		k := taintIdentity{Key: taint.Key, Value: taint.Value, Effect: taint.Effect}
		counts[k]++
	}

	for _, taint := range b {
		k := taintIdentity{Key: taint.Key, Value: taint.Value, Effect: taint.Effect}
		c, ok := counts[k]
		if !ok || c == 0 {
			return false
		}
		counts[k] = c - 1
	}

	return true
}

// filters nodeEvaluations and failedNodes to keep only existing nodes.
func filterStatusForExistingNodes(
	existingNodes map[string]bool,
	nodeEvaluations []readinessv1alpha1.NodeEvaluation,
	failedNodes []readinessv1alpha1.NodeFailure,
) ([]readinessv1alpha1.NodeEvaluation, []readinessv1alpha1.NodeFailure) {
	filteredEvaluations := make([]readinessv1alpha1.NodeEvaluation, 0, len(nodeEvaluations))
	for _, evaluation := range nodeEvaluations {
		if existingNodes[evaluation.NodeName] {
			filteredEvaluations = append(filteredEvaluations, evaluation)
		}
	}

	filteredFailedNodes := make([]readinessv1alpha1.NodeFailure, 0, len(failedNodes))
	for _, failure := range failedNodes {
		if existingNodes[failure.NodeName] {
			filteredFailedNodes = append(filteredFailedNodes, failure)
		}
	}

	return filteredEvaluations, filteredFailedNodes
}

// labelsEqual checks if two label maps are equal.
func labelsEqual(a, b map[string]string) bool {
	return maps.Equal(a, b)
}

// ruleTrackedNode reports whether nodeName is currently recorded in the rule's
// status (AppliedNodes, NodeEvaluations, or FailedNodes). This distinguishes
// nodes that previously matched the rule and exited its scope from unrelated
// nodes that never matched the rule.
func ruleTrackedNode(rule *readinessv1alpha1.NodeReadinessRule, nodeName string) bool {
	if slices.Contains(rule.Status.AppliedNodes, nodeName) {
		return true
	}
	for i := range rule.Status.NodeEvaluations {
		if rule.Status.NodeEvaluations[i].NodeName == nodeName {
			return true
		}
	}
	for i := range rule.Status.FailedNodes {
		if rule.Status.FailedNodes[i].NodeName == nodeName {
			return true
		}
	}
	return false
}

// nodeStatusDelta captures the per-node NodeEvaluation/NodeFailure changes produced by a single
// processAllNodesForRule sweep or per-node reconcile, keyed by node name. It excludes
// ObservedGeneration and DryRunResults, which have a single writer and are safe to overwrite directly.
//
// A nil value in failures clears any failure recorded for that node. evaluations only holds
// entries for nodes freshly (re-)evaluated this sweep. removedNodes holds nodes that exited
// the rule's scope and should be dropped from NodeEvaluations, FailedNodes, and AppliedNodes.
type nodeStatusDelta struct {
	evaluations  map[string]readinessv1alpha1.NodeEvaluation
	failures     map[string]*readinessv1alpha1.NodeFailure
	removedNodes map[string]struct{}
}

// sortStatusByNodeName sorts rule.Status.NodeEvaluations and rule.Status.FailedNodes by NodeName.
func sortStatusByNodeName(rule *readinessv1alpha1.NodeReadinessRule) {
	sort.Slice(rule.Status.NodeEvaluations, func(i, j int) bool {
		return rule.Status.NodeEvaluations[i].NodeName < rule.Status.NodeEvaluations[j].NodeName
	})
	sort.Slice(rule.Status.FailedNodes, func(i, j int) bool {
		return rule.Status.FailedNodes[i].NodeName < rule.Status.FailedNodes[j].NodeName
	})
}

// applyNodeStatusDelta merges delta into rule's NodeEvaluations/FailedNodes/AppliedNodes,
// replacing or removing only the entries for nodes present in delta and leaving every other
// node's entry untouched.
func applyNodeStatusDelta(rule *readinessv1alpha1.NodeReadinessRule, delta nodeStatusDelta) {
	if len(delta.evaluations) > 0 || len(delta.removedNodes) > 0 {
		merged := make([]readinessv1alpha1.NodeEvaluation, 0, len(rule.Status.NodeEvaluations)+len(delta.evaluations))
		for _, eval := range rule.Status.NodeEvaluations {
			if _, changed := delta.evaluations[eval.NodeName]; changed {
				continue
			}
			if _, removed := delta.removedNodes[eval.NodeName]; removed {
				continue
			}
			merged = append(merged, eval)
		}
		for _, eval := range delta.evaluations {
			merged = append(merged, eval)
		}
		rule.Status.NodeEvaluations = merged
	}

	if len(delta.failures) > 0 || len(delta.removedNodes) > 0 {
		merged := make([]readinessv1alpha1.NodeFailure, 0, len(rule.Status.FailedNodes)+len(delta.failures))
		for _, failure := range rule.Status.FailedNodes {
			if _, changed := delta.failures[failure.NodeName]; changed {
				continue
			}
			if _, removed := delta.removedNodes[failure.NodeName]; removed {
				continue
			}
			merged = append(merged, failure)
		}
		for _, failure := range delta.failures {
			if failure != nil {
				merged = append(merged, *failure)
			}
		}
		rule.Status.FailedNodes = merged
	}

	if len(delta.removedNodes) > 0 && len(rule.Status.AppliedNodes) > 0 {
		filtered := make([]string, 0, len(rule.Status.AppliedNodes))
		for _, nodeName := range rule.Status.AppliedNodes {
			if _, removed := delta.removedNodes[nodeName]; !removed {
				filtered = append(filtered, nodeName)
			}
		}
		rule.Status.AppliedNodes = filtered
	}

	sortStatusByNodeName(rule)
}
