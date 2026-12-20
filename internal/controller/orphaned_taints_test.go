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
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	readinessv1alpha1 "sigs.k8s.io/node-readiness-controller/api/v1alpha1"
)

func newOrphanedTaintTestController(t *testing.T, objs ...client.Object) (*RuleReadinessController, client.Client) {
	t.Helper()
	scheme := newTestScheme(t)
	fc := fakeclient.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&readinessv1alpha1.NodeReadinessRule{}, &readinessv1alpha1.NodeReadinessEvaluation{}).
		WithObjects(objs...).
		Build()

	rc := &RuleReadinessController{
		Client:        fc,
		Scheme:        scheme,
		EventRecorder: events.NewFakeRecorder(32),
		EnableNRE:     true,
		ruleCache:     make(map[string]*readinessv1alpha1.NodeReadinessRule),
	}
	return rc, fc
}

func dbTaint() corev1.Taint {
	return corev1.Taint{
		Key:    "readiness.k8s.io/db",
		Value:  "pending",
		Effect: corev1.TaintEffectNoSchedule,
	}
}

func dbRule(name, role string, mode readinessv1alpha1.EnforcementMode) *readinessv1alpha1.NodeReadinessRule {
	return &readinessv1alpha1.NodeReadinessRule{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			UID:        types.UID(name + "-uid"),
			Generation: 1,
			Finalizers: []string{finalizerName},
		},
		Spec: readinessv1alpha1.NodeReadinessRuleSpec{
			NodeSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{"test-role": role},
			},
			Conditions: []readinessv1alpha1.ConditionRequirement{
				{
					Type:           "DatabaseReady",
					RequiredStatus: corev1.ConditionTrue,
				},
			},
			Taint:           dbTaint(),
			EnforcementMode: mode,
		},
	}
}

func TestOrphanedTaint_RemovedWhenNodeLabelsChange(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "worker-1",
			UID:    types.UID("worker-1-uid"),
			Labels: map[string]string{"test-role": "database"},
		},
	}
	rule := dbRule("db-rule", "database", readinessv1alpha1.EnforcementModeContinuous)

	rc, fc := newOrphanedTaintTestController(t, node, rule)
	rc.updateRuleCache(ctx, rule)

	nodeReconciler := &NodeReconciler{
		Client:     fc,
		Scheme:     rc.Scheme,
		Controller: rc,
	}

	// Step 1: Node matches rule -> taint applied and rule status tracks worker-1.
	_, err := nodeReconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: node.Name}})
	g.Expect(err).NotTo(HaveOccurred())

	latestNode := &corev1.Node{}
	g.Expect(fc.Get(ctx, client.ObjectKey{Name: node.Name}, latestNode)).To(Succeed())
	g.Expect(rc.hasTaintBySpec(latestNode, dbTaint())).To(BeTrue(), "taint should be applied while node matches rule")

	latestRule := &readinessv1alpha1.NodeReadinessRule{}
	g.Expect(fc.Get(ctx, client.ObjectKey{Name: rule.Name}, latestRule)).To(Succeed())
	g.Expect(ruleTrackedNode(latestRule, node.Name)).To(BeTrue(), "rule status should track worker-1")

	// Step 2: Remove the matching label -> node exits rule scope -> taint and status cleaned up.
	latestNode.Labels = map[string]string{}
	g.Expect(fc.Update(ctx, latestNode)).To(Succeed())

	_, err = nodeReconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: node.Name}})
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(fc.Get(ctx, client.ObjectKey{Name: node.Name}, latestNode)).To(Succeed())
	g.Expect(rc.hasTaintBySpec(latestNode, dbTaint())).To(BeFalse(), "taint should be removed after node leaves rule scope")

	g.Expect(fc.Get(ctx, client.ObjectKey{Name: rule.Name}, latestRule)).To(Succeed())
	g.Expect(ruleTrackedNode(latestRule, node.Name)).To(BeFalse(), "out-of-scope node should be removed from rule status")

	nre := &readinessv1alpha1.NodeReadinessEvaluation{}
	g.Expect(fc.Get(ctx, client.ObjectKey{Name: node.Name}, nre)).To(Succeed())
	g.Expect(nre.Status.Rules).To(BeEmpty(), "NRE should drop out-of-scope rule")
}

func TestOrphanedTaint_RemovedWhenRuleSelectorChanges(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()

	dbNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "db-node",
			UID:    types.UID("db-node-uid"),
			Labels: map[string]string{"test-role": "database"},
		},
	}
	webNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "web-node",
			UID:    types.UID("web-node-uid"),
			Labels: map[string]string{"test-role": "frontend"},
		},
	}
	rule := dbRule("selector-change-rule", "database", readinessv1alpha1.EnforcementModeContinuous)

	rc, fc := newOrphanedTaintTestController(t, dbNode, webNode, rule)
	ruleReconciler := &RuleReconciler{
		Client:     fc,
		Scheme:     rc.Scheme,
		Controller: rc,
	}

	// Step 1: Rule targets database -> db-node gets tainted, web-node does not.
	_, err := ruleReconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: rule.Name}})
	g.Expect(err).NotTo(HaveOccurred())

	latestDB := &corev1.Node{}
	g.Expect(fc.Get(ctx, client.ObjectKey{Name: dbNode.Name}, latestDB)).To(Succeed())
	g.Expect(rc.hasTaintBySpec(latestDB, dbTaint())).To(BeTrue())

	latestWeb := &corev1.Node{}
	g.Expect(fc.Get(ctx, client.ObjectKey{Name: webNode.Name}, latestWeb)).To(Succeed())
	g.Expect(rc.hasTaintBySpec(latestWeb, dbTaint())).To(BeFalse())

	// Step 2: Update rule selector to frontend -> db-node loses taint, web-node gets taint.
	latestRule := &readinessv1alpha1.NodeReadinessRule{}
	g.Expect(fc.Get(ctx, client.ObjectKey{Name: rule.Name}, latestRule)).To(Succeed())
	latestRule.Spec.NodeSelector.MatchLabels = map[string]string{"test-role": "frontend"}
	latestRule.Generation = 2
	g.Expect(fc.Update(ctx, latestRule)).To(Succeed())

	_, err = ruleReconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: rule.Name}})
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(fc.Get(ctx, client.ObjectKey{Name: dbNode.Name}, latestDB)).To(Succeed())
	g.Expect(rc.hasTaintBySpec(latestDB, dbTaint())).To(BeFalse(), "db-node taint should be removed when selector changes")

	g.Expect(fc.Get(ctx, client.ObjectKey{Name: webNode.Name}, latestWeb)).To(Succeed())
	g.Expect(rc.hasTaintBySpec(latestWeb, dbTaint())).To(BeTrue(), "web-node should receive taint under updated selector")

	g.Expect(fc.Get(ctx, client.ObjectKey{Name: rule.Name}, latestRule)).To(Succeed())
	g.Expect(latestRule.Status.AppliedNodes).To(ConsistOf(webNode.Name))
	g.Expect(latestRule.Status.NodeEvaluations).To(HaveLen(1))
	g.Expect(latestRule.Status.NodeEvaluations[0].NodeName).To(Equal(webNode.Name))

	dbNRE := &readinessv1alpha1.NodeReadinessEvaluation{}
	g.Expect(fc.Get(ctx, client.ObjectKey{Name: dbNode.Name}, dbNRE)).To(Succeed())
	g.Expect(dbNRE.Status.Rules).To(BeEmpty(), "db-node NRE should drop rule after selector change")
}

func TestOrphanedTaint_RemovedOnRuleDeletionWhenNodeExitedScope(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "exited-node",
			UID:    types.UID("exited-node-uid"),
			Labels: map[string]string{}, // label already removed before rule deletion
		},
		Spec: corev1.NodeSpec{
			Taints: []corev1.Taint{dbTaint()},
		},
	}
	rule := dbRule("deleted-rule", "database", readinessv1alpha1.EnforcementModeContinuous)
	rule.Status.AppliedNodes = []string{node.Name}

	rc, fc := newOrphanedTaintTestController(t, node, rule)
	rc.updateRuleCache(ctx, rule)

	nodeList := &corev1.NodeList{Items: []corev1.Node{*node}}
	err := rc.cleanupTaintsForRule(ctx, rule, nodeList)
	g.Expect(err).NotTo(HaveOccurred())

	latestNode := &corev1.Node{}
	g.Expect(fc.Get(ctx, client.ObjectKey{Name: node.Name}, latestNode)).To(Succeed())
	g.Expect(rc.hasTaintBySpec(latestNode, dbTaint())).To(BeFalse(), "cleanupTaintsForRule should clean tracked nodes even if labels no longer match")
}

func TestOrphanedTaint_UntrackedNodeWithSameTaintPreserved(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()

	unrelatedNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "unrelated-node",
			UID:    types.UID("unrelated-node-uid"),
			Labels: map[string]string{"test-role": "other"},
		},
		Spec: corev1.NodeSpec{
			Taints: []corev1.Taint{dbTaint()},
		},
	}
	rule := dbRule("scoped-rule", "database", readinessv1alpha1.EnforcementModeContinuous)

	rc, fc := newOrphanedTaintTestController(t, unrelatedNode, rule)
	ruleReconciler := &RuleReconciler{
		Client:     fc,
		Scheme:     rc.Scheme,
		Controller: rc,
	}

	_, err := ruleReconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: rule.Name}})
	g.Expect(err).NotTo(HaveOccurred())

	latestNode := &corev1.Node{}
	g.Expect(fc.Get(ctx, client.ObjectKey{Name: unrelatedNode.Name}, latestNode)).To(Succeed())
	g.Expect(rc.hasTaintBySpec(latestNode, dbTaint())).To(BeTrue(), "taint on unrelated node never tracked by the rule must not be removed")

	nodeList := &corev1.NodeList{Items: []corev1.Node{*latestNode}}
	g.Expect(rc.cleanupTaintsForRule(ctx, rule, nodeList)).To(Succeed())
	g.Expect(fc.Get(ctx, client.ObjectKey{Name: unrelatedNode.Name}, latestNode)).To(Succeed())
	g.Expect(rc.hasTaintBySpec(latestNode, dbTaint())).To(BeTrue(), "cleanupTaintsForRule must not strip taint from unrelated node")
}

func TestOrphanedTaint_SharedTaintHandoffBetweenDisjointRules(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "handoff-node",
			UID:    types.UID("handoff-node-uid"),
			Labels: map[string]string{"test-role": "database"},
		},
	}
	ruleDB := dbRule("rule-db", "database", readinessv1alpha1.EnforcementModeContinuous)
	ruleWeb := dbRule("rule-web", "frontend", readinessv1alpha1.EnforcementModeContinuous)

	rc, fc := newOrphanedTaintTestController(t, node, ruleDB, ruleWeb)
	rc.updateRuleCache(ctx, ruleDB)
	rc.updateRuleCache(ctx, ruleWeb)

	nodeReconciler := &NodeReconciler{
		Client:     fc,
		Scheme:     rc.Scheme,
		Controller: rc,
	}

	// Step 1: Node matches rule-db -> tainted by rule-db.
	_, err := nodeReconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: node.Name}})
	g.Expect(err).NotTo(HaveOccurred())

	latestNode := &corev1.Node{}
	g.Expect(fc.Get(ctx, client.ObjectKey{Name: node.Name}, latestNode)).To(Succeed())
	g.Expect(rc.hasTaintBySpec(latestNode, dbTaint())).To(BeTrue())

	// Step 2: Node relabels from database to frontend -> rule-web takes over the same taint.
	latestNode.Labels = map[string]string{"test-role": "frontend"}
	g.Expect(fc.Update(ctx, latestNode)).To(Succeed())

	_, err = nodeReconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: node.Name}})
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(fc.Get(ctx, client.ObjectKey{Name: node.Name}, latestNode)).To(Succeed())
	g.Expect(rc.hasTaintBySpec(latestNode, dbTaint())).To(BeTrue(), "taint should remain present because rule-web now manages it")

	latestRuleDB := &readinessv1alpha1.NodeReadinessRule{}
	g.Expect(fc.Get(ctx, client.ObjectKey{Name: ruleDB.Name}, latestRuleDB)).To(Succeed())
	g.Expect(ruleTrackedNode(latestRuleDB, node.Name)).To(BeFalse(), "rule-db should stop tracking handoff-node")

	latestRuleWeb := &readinessv1alpha1.NodeReadinessRule{}
	g.Expect(fc.Get(ctx, client.ObjectKey{Name: ruleWeb.Name}, latestRuleWeb)).To(Succeed())
	g.Expect(ruleTrackedNode(latestRuleWeb, node.Name)).To(BeTrue(), "rule-web should now track handoff-node")

	// Step 3: Deleting rule-db while rule-web still owns the taint must not strip the taint.
	latestRuleDB.Status.AppliedNodes = []string{node.Name}
	nodeList := &corev1.NodeList{Items: []corev1.Node{*latestNode}}
	g.Expect(rc.cleanupTaintsForRule(ctx, latestRuleDB, nodeList)).To(Succeed())
	g.Expect(fc.Get(ctx, client.ObjectKey{Name: node.Name}, latestNode)).To(Succeed())
	g.Expect(rc.hasTaintBySpec(latestNode, dbTaint())).To(BeTrue(), "deleting rule-db must not remove taint owned by active rule-web")
}

func TestOrphanedTaint_BootstrapOnlyRuleRemovesTaintWithoutCompletingBootstrap(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "bootstrap-node",
			UID:    types.UID("bootstrap-node-uid"),
			Labels: map[string]string{"test-role": "database"},
		},
	}
	rule := dbRule("bootstrap-rule", "database", readinessv1alpha1.EnforcementModeBootstrapOnly)

	rc, fc := newOrphanedTaintTestController(t, node, rule)
	rc.updateRuleCache(ctx, rule)

	nodeReconciler := &NodeReconciler{
		Client:     fc,
		Scheme:     rc.Scheme,
		Controller: rc,
	}

	_, err := nodeReconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: node.Name}})
	g.Expect(err).NotTo(HaveOccurred())

	latestNode := &corev1.Node{}
	g.Expect(fc.Get(ctx, client.ObjectKey{Name: node.Name}, latestNode)).To(Succeed())
	g.Expect(rc.hasTaintBySpec(latestNode, dbTaint())).To(BeTrue())

	// Remove matching label before bootstrap finishes.
	latestNode.Labels = map[string]string{}
	g.Expect(fc.Update(ctx, latestNode)).To(Succeed())

	_, err = nodeReconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: node.Name}})
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(fc.Get(ctx, client.ObjectKey{Name: node.Name}, latestNode)).To(Succeed())
	g.Expect(rc.hasTaintBySpec(latestNode, dbTaint())).To(BeFalse(), "bootstrap-only taint should be cleaned up when node exits scope")
	g.Expect(nodeHasBootstrapAnnotation(latestNode, rule)).To(BeFalse(), "exiting rule scope must not mark bootstrap as completed")
}

func TestOrphanedTaint_DryRunRuleDoesNotRemovePreExistingTaint(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "dryrun-node",
			UID:    types.UID("dryrun-node-uid"),
			Labels: map[string]string{},
		},
		Spec: corev1.NodeSpec{
			Taints: []corev1.Taint{dbTaint()},
		},
	}
	rule := dbRule("dryrun-rule", "database", readinessv1alpha1.EnforcementModeContinuous)
	rule.Spec.DryRun = true
	rule.Status.AppliedNodes = []string{node.Name}

	rc, fc := newOrphanedTaintTestController(t, node, rule)
	rc.updateRuleCache(ctx, rule)

	nodeReconciler := &NodeReconciler{
		Client:     fc,
		Scheme:     rc.Scheme,
		Controller: rc,
	}

	_, err := nodeReconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: node.Name}})
	g.Expect(err).NotTo(HaveOccurred())

	latestNode := &corev1.Node{}
	g.Expect(fc.Get(ctx, client.ObjectKey{Name: node.Name}, latestNode)).To(Succeed())
	g.Expect(rc.hasTaintBySpec(latestNode, dbTaint())).To(BeTrue(), "dry-run rule must not remove pre-existing taint when node exits scope")

	nodeList := &corev1.NodeList{Items: []corev1.Node{*latestNode}}
	g.Expect(rc.cleanupTaintsForRule(ctx, rule, nodeList)).To(Succeed())
	g.Expect(fc.Get(ctx, client.ObjectKey{Name: node.Name}, latestNode)).To(Succeed())
	g.Expect(rc.hasTaintBySpec(latestNode, dbTaint())).To(BeTrue(), "deleting a dry-run rule must not remove pre-existing taint")
}

func TestApplyNodeStatusDelta_RemovedNodes(t *testing.T) {
	g := NewWithT(t)

	rule := &readinessv1alpha1.NodeReadinessRule{
		Status: readinessv1alpha1.NodeReadinessRuleStatus{
			AppliedNodes: []string{"node-1", "node-2"},
			NodeEvaluations: []readinessv1alpha1.NodeEvaluation{
				{NodeName: "node-1"},
				{NodeName: "node-2"},
			},
			FailedNodes: []readinessv1alpha1.NodeFailure{
				{NodeName: "node-1", Reason: "Err"},
				{NodeName: "node-2", Reason: "Err"},
			},
		},
	}

	delta := nodeStatusDelta{
		removedNodes: map[string]struct{}{"node-1": {}},
	}

	applyNodeStatusDelta(rule, delta)

	g.Expect(rule.Status.AppliedNodes).To(Equal([]string{"node-2"}))
	g.Expect(rule.Status.NodeEvaluations).To(HaveLen(1))
	g.Expect(rule.Status.NodeEvaluations[0].NodeName).To(Equal("node-2"))
	g.Expect(rule.Status.FailedNodes).To(HaveLen(1))
	g.Expect(rule.Status.FailedNodes[0].NodeName).To(Equal("node-2"))
}
