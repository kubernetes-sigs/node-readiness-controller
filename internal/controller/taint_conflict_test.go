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
	"context"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	nodereadinessiov1alpha1 "sigs.k8s.io/node-readiness-controller/api/v1alpha1"
)

// Rules that share a taint over overlapping node selectors are rejected by the
// validating webhook, but the webhook is optional and cannot serialize
// concurrent creates. These tests cover the controller's behavior when such
// rules coexist anyway.
var _ = Describe("Rules sharing a taint on the same node", func() {
	const (
		nodeName      = "taint-conflict-node"
		pendingRule   = "taint-conflict-pending"
		satisfiedRule = "taint-conflict-satisfied"
		taintKey      = "readiness.k8s.io/taint-conflict"
		pendingCond   = "TaintConflictPending"
		satisfiedCond = "TaintConflictSatisfied"
	)

	var (
		ctx                 context.Context
		readinessController *RuleReadinessController
		nodeReconciler      *NodeReconciler
		pending             *nodereadinessiov1alpha1.NodeReadinessRule
		satisfied           *nodereadinessiov1alpha1.NodeReadinessRule
	)

	nodeKey := types.NamespacedName{Name: nodeName}
	sharedTaint := corev1.Taint{Key: taintKey, Effect: corev1.TaintEffectNoSchedule}

	newRule := func(name, conditionType string) *nodereadinessiov1alpha1.NodeReadinessRule {
		return &nodereadinessiov1alpha1.NodeReadinessRule{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
				Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
					{Type: conditionType, RequiredStatus: corev1.ConditionTrue},
				},
				Taint:           sharedTaint,
				NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{"env": "taint-conflict"}},
				EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
			},
		}
	}

	getNode := func() *corev1.Node {
		node := &corev1.Node{}
		ExpectWithOffset(1, k8sClient.Get(ctx, nodeKey, node)).To(Succeed())
		return node
	}

	reconcileNode := func() {
		_, err := nodeReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nodeKey})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
	}

	setCondition := func(conditionType string, status corev1.ConditionStatus) {
		node := getNode()
		for i := range node.Status.Conditions {
			if string(node.Status.Conditions[i].Type) == conditionType {
				node.Status.Conditions[i].Status = status
			}
		}
		ExpectWithOffset(1, k8sClient.Status().Update(ctx, node)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()

		readinessController = &RuleReadinessController{
			Client:        k8sClient,
			Scheme:        k8sClient.Scheme(),
			ruleCache:     make(map[string]*nodereadinessiov1alpha1.NodeReadinessRule),
			EventRecorder: events.NewFakeRecorder(100),
		}
		nodeReconciler = &NodeReconciler{
			Client:     k8sClient,
			Scheme:     k8sClient.Scheme(),
			Controller: readinessController,
		}

		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   nodeName,
				Labels: map[string]string{"env": "taint-conflict"},
			},
		}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		node.Status.Conditions = []corev1.NodeCondition{
			{Type: pendingCond, Status: corev1.ConditionFalse},
			{Type: satisfiedCond, Status: corev1.ConditionTrue},
		}
		Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())

		pending = newRule(pendingRule, pendingCond)
		satisfied = newRule(satisfiedRule, satisfiedCond)
	})

	JustBeforeEach(func() {
		for _, rule := range []*nodereadinessiov1alpha1.NodeReadinessRule{pending, satisfied} {
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			readinessController.updateRuleCache(ctx, rule)
		}
	})

	AfterEach(func() {
		for _, name := range []string{pendingRule, satisfiedRule} {
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: name}, rule); err == nil {
				rule.Finalizers = nil
				_ = k8sClient.Update(ctx, rule)
				_ = k8sClient.Delete(ctx, rule)
			}
		}
		_ = k8sClient.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}})
	})

	It("keeps the taint without rewriting the node while one rule is unsatisfied", func() {
		reconcileNode()
		node := getNode()
		Expect(readinessController.hasTaintBySpec(node, sharedTaint)).To(BeTrue())

		// Rule cache iteration order is random, so repeat to cover both orders.
		for range 10 {
			reconcileNode()
			Expect(getNode().ResourceVersion).To(Equal(node.ResourceVersion),
				"conflicting rules must not add and remove the taint on every reconcile")
		}

		By("reporting the taint as present on the satisfied rule")
		rule := &nodereadinessiov1alpha1.NodeReadinessRule{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: satisfiedRule}, rule)).To(Succeed())
		Expect(rule.Status.NodeEvaluations).To(HaveLen(1))
		Expect(rule.Status.NodeEvaluations[0].TaintStatus).To(Equal(nodereadinessiov1alpha1.TaintStatusPresent))
	})

	It("removes the taint once every rule is satisfied", func() {
		reconcileNode()
		Expect(readinessController.hasTaintBySpec(getNode(), sharedTaint)).To(BeTrue())

		setCondition(pendingCond, corev1.ConditionTrue)
		reconcileNode()
		Expect(readinessController.hasTaintBySpec(getNode(), sharedTaint)).To(BeFalse())

		setCondition(pendingCond, corev1.ConditionFalse)
		reconcileNode()
		Expect(readinessController.hasTaintBySpec(getNode(), sharedTaint)).To(BeTrue())
	})

	It("keeps the taint when the satisfied rule is reconciled", func() {
		reconcileNode()
		node := getNode()

		nodeList := &corev1.NodeList{}
		Expect(k8sClient.List(ctx, nodeList)).To(Succeed())
		_, err := readinessController.processAllNodesForRule(ctx, satisfied, nodeList)
		Expect(err).NotTo(HaveOccurred())

		Expect(getNode().ResourceVersion).To(Equal(node.ResourceVersion))
	})

	It("only removes the taint on rule deletion when no other rule requires it", func() {
		reconcileNode()
		node := getNode()

		nodeList := &corev1.NodeList{}
		Expect(k8sClient.List(ctx, nodeList)).To(Succeed())

		By("deleting the satisfied rule while the other rule is unsatisfied")
		Expect(readinessController.cleanupTaintsForRule(ctx, satisfied, nodeList)).To(Succeed())
		Expect(getNode().ResourceVersion).To(Equal(node.ResourceVersion))

		By("deleting the unsatisfied rule")
		Expect(readinessController.cleanupTaintsForRule(ctx, pending, nodeList)).To(Succeed())
		Expect(readinessController.hasTaintBySpec(getNode(), sharedTaint)).To(BeFalse())
	})

	Context("when the satisfied rule is bootstrap-only", func() {
		BeforeEach(func() {
			satisfied.Spec.EnforcementMode = nodereadinessiov1alpha1.EnforcementModeBootstrapOnly
		})

		It("completes bootstrap only after the shared taint is removed", func() {
			By("tainting the node for the unsatisfied rule")
			node := getNode()
			Expect(readinessController.evaluateRuleForNode(ctx, pending, node)).To(Succeed())
			Expect(readinessController.hasTaintBySpec(getNode(), sharedTaint)).To(BeTrue())

			reconcileNode()
			node = getNode()
			Expect(readinessController.hasTaintBySpec(node, sharedTaint)).To(BeTrue())
			Expect(nodeHasBootstrapAnnotation(node, satisfied)).To(BeFalse())

			setCondition(pendingCond, corev1.ConditionTrue)
			reconcileNode() // Removes the taint.
			reconcileNode() // Runs for the taint change, as the node watch would.
			node = getNode()
			Expect(readinessController.hasTaintBySpec(node, sharedTaint)).To(BeFalse())
			Expect(nodeHasBootstrapAnnotation(node, satisfied)).To(BeTrue())
		})
	})
})

func TestTaintRequiredByOtherRule(t *testing.T) {
	const (
		taintKey      = "readiness.k8s.io/shared"
		conditionType = "Ready"
	)

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node",
			Labels: map[string]string{"pool": "a"},
		},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: conditionType, Status: corev1.ConditionFalse}},
		},
	}

	newRule := func(name string, mutate func(*nodereadinessiov1alpha1.NodeReadinessRule)) *nodereadinessiov1alpha1.NodeReadinessRule {
		rule := &nodereadinessiov1alpha1.NodeReadinessRule{
			ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name + "-uid")},
			Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
				Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
					{Type: conditionType, RequiredStatus: corev1.ConditionTrue},
				},
				Taint:           corev1.Taint{Key: taintKey, Effect: corev1.TaintEffectNoSchedule},
				NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{"pool": "a"}},
				EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
			},
		}
		if mutate != nil {
			mutate(rule)
		}
		return rule
	}

	tests := []struct {
		name     string
		other    func(*nodereadinessiov1alpha1.NodeReadinessRule)
		nodeAnno map[string]string
		want     string
	}{
		{
			name: "unsatisfied rule with the same taint",
			want: "other",
		},
		{
			name: "unsatisfied bootstrap-only rule that has not completed",
			other: func(r *nodereadinessiov1alpha1.NodeReadinessRule) {
				r.Spec.EnforcementMode = nodereadinessiov1alpha1.EnforcementModeBootstrapOnly
			},
			want: "other",
		},
		{
			name: "unsatisfied anyOf rule",
			other: func(r *nodereadinessiov1alpha1.NodeReadinessRule) {
				r.Spec.ConditionPolicy = nodereadinessiov1alpha1.ConditionPolicyAnyOf
			},
			want: "other",
		},
		{
			name: "satisfied rule",
			other: func(r *nodereadinessiov1alpha1.NodeReadinessRule) {
				r.Spec.Conditions[0].RequiredStatus = corev1.ConditionFalse
			},
		},
		{
			name: "anyOf rule with one satisfied condition",
			other: func(r *nodereadinessiov1alpha1.NodeReadinessRule) {
				r.Spec.ConditionPolicy = nodereadinessiov1alpha1.ConditionPolicyAnyOf
				r.Spec.Conditions = append(r.Spec.Conditions, nodereadinessiov1alpha1.ConditionRequirement{
					Type: conditionType, RequiredStatus: corev1.ConditionFalse,
				})
			},
		},
		{
			name: "different taint key",
			other: func(r *nodereadinessiov1alpha1.NodeReadinessRule) {
				r.Spec.Taint.Key = "readiness.k8s.io/other"
			},
		},
		{
			name: "different taint effect",
			other: func(r *nodereadinessiov1alpha1.NodeReadinessRule) {
				r.Spec.Taint.Effect = corev1.TaintEffectNoExecute
			},
		},
		{
			name: "rule that does not select the node",
			other: func(r *nodereadinessiov1alpha1.NodeReadinessRule) {
				r.Spec.NodeSelector.MatchLabels = map[string]string{"pool": "b"}
			},
		},
		{
			name: "dry-run rule",
			other: func(r *nodereadinessiov1alpha1.NodeReadinessRule) {
				r.Spec.DryRun = true
			},
		},
		{
			name: "rule being deleted",
			other: func(r *nodereadinessiov1alpha1.NodeReadinessRule) {
				r.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			},
		},
		{
			name: "bootstrap-only rule that has completed",
			other: func(r *nodereadinessiov1alpha1.NodeReadinessRule) {
				r.Spec.EnforcementMode = nodereadinessiov1alpha1.EnforcementModeBootstrapOnly
			},
			nodeAnno: map[string]string{bootstrapAnnotationKey("other-uid"): bootstrapAnnotationValue("other")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			rule := newRule("rule", nil)
			other := newRule("other", tt.other)
			r := &RuleReadinessController{
				ruleCache: map[string]*nodereadinessiov1alpha1.NodeReadinessRule{
					rule.Name:  rule,
					other.Name: other,
				},
			}

			n := node.DeepCopy()
			n.Annotations = tt.nodeAnno

			g.Expect(r.taintRequiredByOtherRule(context.Background(), rule, n)).To(Equal(tt.want))
		})
	}
}
