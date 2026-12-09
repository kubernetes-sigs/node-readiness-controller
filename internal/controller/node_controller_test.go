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
	"fmt"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	nodereadinessiov1alpha1 "sigs.k8s.io/node-readiness-controller/api/v1alpha1"
	"sigs.k8s.io/node-readiness-controller/internal/metrics"
)

var _ = Describe("Node Controller", func() {
	const (
		nodeName      = "node-controller-test-node"
		ruleName      = "node-controller-test-rule"
		taintKey      = "readiness.k8s.io/test-taint"
		conditionType = "TestCondition"
	)

	// pure function tests
	Context("Helper function tests", func() {
		It("should correctly compare node conditions", func() {
			cond1 := []corev1.NodeCondition{
				{Type: "Ready", Status: corev1.ConditionTrue},
				{Type: "NetworkReady", Status: corev1.ConditionFalse},
			}
			cond2 := []corev1.NodeCondition{
				{Type: "Ready", Status: corev1.ConditionTrue},
				{Type: "NetworkReady", Status: corev1.ConditionFalse},
			}
			cond3 := []corev1.NodeCondition{
				{Type: "Ready", Status: corev1.ConditionFalse},
				{Type: "NetworkReady", Status: corev1.ConditionFalse},
			}
			cond4 := []corev1.NodeCondition{
				{Type: "Ready", Status: corev1.ConditionTrue},
			}

			Expect(conditionsEqual(cond1, cond2)).To(BeTrue(), "identical conditions should be equal")
			Expect(conditionsEqual(cond1, cond3)).To(BeFalse(), "different status should not be equal")
			Expect(conditionsEqual(cond1, cond4)).To(BeFalse(), "different length should not be equal")
		})

		It("should correctly compare node taints", func() {
			taint1 := []corev1.Taint{
				{Key: "readiness.k8s.io/key1", Effect: corev1.TaintEffectNoSchedule, Value: "value1"},
				{Key: "readiness.k8s.io/key2", Effect: corev1.TaintEffectNoExecute, Value: "value2"},
			}
			taint2 := []corev1.Taint{
				{Key: "readiness.k8s.io/key1", Effect: corev1.TaintEffectNoSchedule, Value: "value1"},
				{Key: "readiness.k8s.io/key2", Effect: corev1.TaintEffectNoExecute, Value: "value2"},
			}
			taint3 := []corev1.Taint{
				{Key: "readiness.k8s.io/key1", Effect: corev1.TaintEffectNoSchedule, Value: "different"},
				{Key: "readiness.k8s.io/key2", Effect: corev1.TaintEffectNoExecute, Value: "value2"},
			}
			taint4 := []corev1.Taint{
				{Key: "readiness.k8s.io/key1", Effect: corev1.TaintEffectNoSchedule, Value: "value1"},
			}

			Expect(taintsEqual(taint1, taint2)).To(BeTrue(), "identical taints should be equal")
			Expect(taintsEqual(taint1, taint3)).To(BeFalse(), "different value should not be equal")
			Expect(taintsEqual(taint1, taint4)).To(BeFalse(), "different length should not be equal")
		})

		It("should correctly compare node labels", func() {
			labels1 := map[string]string{"env": "prod", "app": "web"}
			labels2 := map[string]string{"env": "prod", "app": "web"}
			labels3 := map[string]string{"env": "dev", "app": "web"}
			labels4 := map[string]string{"env": "prod"}

			Expect(labelsEqual(labels1, labels2)).To(BeTrue(), "identical labels should be equal")
			Expect(labelsEqual(labels1, labels3)).To(BeFalse(), "different value should not be equal")
			Expect(labelsEqual(labels1, labels4)).To(BeFalse(), "different length should not be equal")
		})
	})

	Context("isBootstrapCompleted tests", func() {
		var (
			ctx                 context.Context
			readinessController *RuleReadinessController
			node                *corev1.Node
			ruleUID             types.UID
			ruleName            string
			nodeName            string
		)

		BeforeEach(func() {
			ctx = context.Background()
			ruleUID = types.UID("test-rule-uid-1234")
			ruleName = "test-rule"
			nodeName = "bootstrap-test-node"

			readinessController = &RuleReadinessController{
				Client: k8sClient,
			}

			node = &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: nodeName,
				},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
		})

		AfterEach(func() {
			_ = k8sClient.Delete(ctx, node)
		})

		It("should return false if no annotations exist", func() {
			Expect(readinessController.isBootstrapCompleted(ctx, nodeName, ruleName, ruleUID)).To(BeFalse())
		})

		It("should return true if only new annotation exists", func() {
			updatedNode := &corev1.Node{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, updatedNode)).To(Succeed())
			updatedNode.Annotations = map[string]string{
				bootstrapAnnotationKey(ruleUID): bootstrapAnnotationValue(ruleName),
			}
			Expect(k8sClient.Update(ctx, updatedNode)).To(Succeed())

			Expect(readinessController.isBootstrapCompleted(ctx, nodeName, ruleName, ruleUID)).To(BeTrue())
		})

		It("should return true if only legacy annotation exists", func() {
			updatedNode := &corev1.Node{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, updatedNode)).To(Succeed())
			updatedNode.Annotations = map[string]string{
				legacyBootstrapAnnotationKey(ruleName): bootstrapAnnotationValue(ruleName),
			}
			Expect(k8sClient.Update(ctx, updatedNode)).To(Succeed())

			Expect(readinessController.isBootstrapCompleted(ctx, nodeName, ruleName, ruleUID)).To(BeTrue())
		})

		It("should return true if both annotations exist", func() {
			updatedNode := &corev1.Node{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, updatedNode)).To(Succeed())
			updatedNode.Annotations = map[string]string{
				bootstrapAnnotationKey(ruleUID):        bootstrapAnnotationValue(ruleName),
				legacyBootstrapAnnotationKey(ruleName): bootstrapAnnotationValue(ruleName),
			}
			Expect(k8sClient.Update(ctx, updatedNode)).To(Succeed())

			Expect(readinessController.isBootstrapCompleted(ctx, nodeName, ruleName, ruleUID)).To(BeTrue())
		})
	})

	// Reconciliation tests need cluster resources
	Context("when reconciling a node", func() {
		var (
			ctx                 context.Context
			readinessController *RuleReadinessController
			nodeReconciler      *NodeReconciler
			fakeClientset       *fake.Clientset
			node                *corev1.Node
			rule                *nodereadinessiov1alpha1.NodeReadinessRule
			namespacedName      types.NamespacedName
		)

		BeforeEach(func() {
			ctx = context.Background()

			fakeClientset = fake.NewSimpleClientset()
			readinessController = &RuleReadinessController{
				Client:        k8sClient,
				Scheme:        k8sClient.Scheme(),
				clientset:     fakeClientset,
				ruleCache:     make(map[string]*nodereadinessiov1alpha1.NodeReadinessRule),
				EventRecorder: events.NewFakeRecorder(10),
			}

			nodeReconciler = &NodeReconciler{
				Client:     k8sClient,
				Scheme:     k8sClient.Scheme(),
				Controller: readinessController,
			}
			namespacedName = types.NamespacedName{Name: nodeName}

			node = &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   nodeName,
					Labels: map[string]string{"env": "test"},
				},
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{
						{Key: taintKey, Effect: corev1.TaintEffectNoSchedule},
					},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: conditionType, Status: corev1.ConditionFalse},
					},
				},
			}

			rule = &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name: ruleName,
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: conditionType, RequiredStatus: corev1.ConditionTrue},
					},
					Taint: corev1.Taint{
						Key:    taintKey,
						Effect: corev1.TaintEffectNoSchedule,
					},
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{"env": "test"},
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}
		})

		JustBeforeEach(func() {
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())

			// Manually add rule to cache to simulate RuleReconciler
			readinessController.updateRuleCache(ctx, rule)
		})

		AfterEach(func() {
			// Delete node first
			_ = k8sClient.Delete(ctx, node)

			// Remove finalizers and delete rule
			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: ruleName}, updatedRule); err == nil {
				updatedRule.Finalizers = nil
				_ = k8sClient.Update(ctx, updatedRule)
				_ = k8sClient.Delete(ctx, updatedRule)
			}

			// Wait for deletion to complete before next test
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: ruleName}, &nodereadinessiov1alpha1.NodeReadinessRule{})
				return apierrors.IsNotFound(err)
			}, time.Second*10).Should(BeTrue())

			// Remove rule from cache
			readinessController.removeRuleFromCache(ctx, ruleName)
		})

		When("in bootstrap-only mode", func() {
			BeforeEach(func() {
				rule.Spec.EnforcementMode = nodereadinessiov1alpha1.EnforcementModeBootstrapOnly
			})

			It("should remove the taint when conditions are met", func() {
				// Initial state: taint exists
				Expect(node.Spec.Taints).ToNot(BeEmpty())

				// Update condition to be satisfied
				node.Status.Conditions[0].Status = corev1.ConditionTrue
				Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())

				// Reconcile
				_, err := nodeReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
				Expect(err).NotTo(HaveOccurred())

				// Verify taint is removed
				Eventually(func() bool {
					updatedNode := &corev1.Node{}
					_ = k8sClient.Get(ctx, namespacedName, updatedNode)
					for _, taint := range updatedNode.Spec.Taints {
						if taint.Key == taintKey {
							return true
						}
					}
					return false
				}, time.Second*5).Should(BeFalse())

				// Verify bootstrap completion annotation is added (UID-based key)
				Eventually(func() map[string]string {
					updatedNode := &corev1.Node{}
					_ = k8sClient.Get(ctx, namespacedName, updatedNode)
					return updatedNode.Annotations
				}).Should(HaveKey(bootstrapAnnotationKey(rule.GetUID())))
			})

			It("should not re-add the taint to a completed node even when conditions are unsatisfied", func() {
				By("Marking the node completed and removing the taint")
				seededNode := &corev1.Node{}
				Expect(k8sClient.Get(ctx, namespacedName, seededNode)).To(Succeed())
				if seededNode.Annotations == nil {
					seededNode.Annotations = map[string]string{}
				}
				seededNode.Annotations[bootstrapAnnotationKey(rule.GetUID())] = bootstrapAnnotationValue(rule.Name)
				seededNode.Spec.Taints = nil
				Expect(k8sClient.Update(ctx, seededNode)).To(Succeed())

				By("Evaluating the rule directly as the rule reconciler")
				Expect(k8sClient.Get(ctx, namespacedName, seededNode)).To(Succeed())
				Expect(readinessController.evaluateRuleForNode(ctx, rule, seededNode)).To(Succeed())

				By("Verifying no taint was added despite unsatisfied conditions")
				Consistently(func() bool {
					updatedNode := &corev1.Node{}
					_ = k8sClient.Get(ctx, namespacedName, updatedNode)
					return readinessController.hasTaintBySpec(updatedNode, rule.Spec.Taint)
				}, time.Second*2).Should(BeFalse())
			})

			It("should not re-add the taint if conditions regress after completion", func() {
				// Step 1: Meet conditions and remove taint
				node.Status.Conditions[0].Status = corev1.ConditionTrue
				Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
				_, err := nodeReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
				Expect(err).NotTo(HaveOccurred())
				Eventually(func() bool {
					updatedNode := &corev1.Node{}
					_ = k8sClient.Get(ctx, namespacedName, updatedNode)
					for _, taint := range updatedNode.Spec.Taints {
						if taint.Key == taintKey {
							return true
						}
					}
					return false
				}, time.Second*5).Should(BeFalse())

				// Step 2: Regress conditions
				updatedNode := &corev1.Node{}
				Expect(k8sClient.Get(ctx, namespacedName, updatedNode)).To(Succeed())
				updatedNode.Status.Conditions[0].Status = corev1.ConditionFalse
				Expect(k8sClient.Status().Update(ctx, updatedNode)).To(Succeed())

				// Reconcile again
				_, err = nodeReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
				Expect(err).NotTo(HaveOccurred())

				// Verify taint is NOT re-added
				Consistently(func() bool {
					recheckedNode := &corev1.Node{}
					_ = k8sClient.Get(ctx, namespacedName, recheckedNode)
					for _, taint := range recheckedNode.Spec.Taints {
						if taint.Key == taintKey {
							return true
						}
					}
					return false
				}, time.Second*2).Should(BeFalse())
			})
		})

		When("in continuous mode", func() {
			BeforeEach(func() {
				rule.Spec.EnforcementMode = nodereadinessiov1alpha1.EnforcementModeContinuous
			})

			It("should remove the taint when conditions are met", func() {
				node.Status.Conditions[0].Status = corev1.ConditionTrue
				Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())

				_, err := nodeReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
				Expect(err).NotTo(HaveOccurred())

				Eventually(func() bool {
					updatedNode := &corev1.Node{}
					_ = k8sClient.Get(ctx, namespacedName, updatedNode)
					for _, taint := range updatedNode.Spec.Taints {
						if taint.Key == taintKey {
							return true
						}
					}
					return false
				}, time.Second*5).Should(BeFalse())
			})

			It("should re-add the taint if conditions regress", func() {
				// Step 1: Meet conditions and remove taint
				node.Status.Conditions[0].Status = corev1.ConditionTrue
				Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
				_, err := nodeReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
				Expect(err).NotTo(HaveOccurred())
				Eventually(func() bool {
					updatedNode := &corev1.Node{}
					_ = k8sClient.Get(ctx, namespacedName, updatedNode)
					for _, taint := range updatedNode.Spec.Taints {
						if taint.Key == taintKey {
							return true
						}
					}
					return false
				}, time.Second*5).Should(BeFalse())

				// Step 2: Regress conditions
				updatedNode := &corev1.Node{}
				Expect(k8sClient.Get(ctx, namespacedName, updatedNode)).To(Succeed())
				updatedNode.Status.Conditions[0].Status = corev1.ConditionFalse
				Expect(k8sClient.Status().Update(ctx, updatedNode)).To(Succeed())

				// Reconcile again
				_, err = nodeReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
				Expect(err).NotTo(HaveOccurred())

				// Verify taint IS re-added
				Eventually(func() bool {
					recheckedNode := &corev1.Node{}
					_ = k8sClient.Get(ctx, namespacedName, recheckedNode)
					for _, taint := range recheckedNode.Spec.Taints {
						if taint.Key == taintKey {
							return true
						}
					}
					return false
				}, time.Second*5).Should(BeTrue())
			})
		})

		When("a rule's node selector does not match", func() {
			BeforeEach(func() {
				rule.Spec.NodeSelector.MatchLabels = map[string]string{"env": "non-existent"}
			})

			It("should not remove the taint", func() {
				node.Status.Conditions[0].Status = corev1.ConditionTrue
				Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())

				_, err := nodeReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
				Expect(err).NotTo(HaveOccurred())

				Consistently(func() []corev1.Taint {
					updatedNode := &corev1.Node{}
					_ = k8sClient.Get(ctx, namespacedName, updatedNode)
					return updatedNode.Spec.Taints
				}, time.Second*2).ShouldNot(BeEmpty())
			})
		})
	})

	// Test for rule deletion race condition
	Context("when processing nodes during rule deletion", func() {

		var (
			ctx                 context.Context
			readinessController *RuleReadinessController
			nodeReconciler      *NodeReconciler
			fakeClientset       *fake.Clientset
			node                *corev1.Node
			rule                *nodereadinessiov1alpha1.NodeReadinessRule
			namespacedName      types.NamespacedName
		)

		BeforeEach(func() {
			ctx = context.Background()

			fakeClientset = fake.NewSimpleClientset()
			readinessController = &RuleReadinessController{
				Client:        k8sClient,
				Scheme:        k8sClient.Scheme(),
				clientset:     fakeClientset,
				ruleCache:     make(map[string]*nodereadinessiov1alpha1.NodeReadinessRule),
				EventRecorder: events.NewFakeRecorder(10),
			}

			nodeReconciler = &NodeReconciler{
				Client:     k8sClient,
				Scheme:     k8sClient.Scheme(),
				Controller: readinessController,
			}
			namespacedName = types.NamespacedName{Name: nodeName}

			rule = &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name: ruleName,
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: conditionType, RequiredStatus: corev1.ConditionTrue},
					},
					Taint: corev1.Taint{
						Key:    taintKey,
						Effect: corev1.TaintEffectNoSchedule,
					},
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{"env": "test"},
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}

			node = &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   nodeName,
					Labels: map[string]string{"env": "test"},
				},
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						// Set expected condition to False - would normally trigger to set taint if rule is active
						{Type: conditionType, Status: corev1.ConditionFalse},
					},
				},
			}
		})

		JustBeforeEach(func() {
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
		})

		AfterEach(func() {
			// Delete node first
			_ = k8sClient.Delete(ctx, node)

			// Remove finalizers and delete rule
			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: ruleName}, updatedRule); err == nil {
				updatedRule.Finalizers = nil
				_ = k8sClient.Update(ctx, updatedRule)
				_ = k8sClient.Delete(ctx, updatedRule)
			}

			// Wait for deletion to complete before next test
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: ruleName}, &nodereadinessiov1alpha1.NodeReadinessRule{})
				return apierrors.IsNotFound(err)
			}, time.Second*10).Should(BeTrue())

			// Remove rule from cache
			readinessController.removeRuleFromCache(ctx, ruleName)
		})

		It("should not add taints when rule has DeletionTimestamp set", func() {
			// mark rule for deletion
			By("Creating rule with DeletionTimestamp")
			Expect(k8sClient.Delete(ctx, rule)).To(Succeed())
			deletingRule := rule.DeepCopy()
			now := metav1.Now()
			deletingRule.DeletionTimestamp = &now
			readinessController.updateRuleCache(ctx, deletingRule)

			By("Triggering NodeReconciler") // should skip because rule is being deleted
			_, err := nodeReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying no taint was added")
			finalNode := &corev1.Node{}
			Expect(k8sClient.Get(ctx, namespacedName, finalNode)).To(Succeed())

			hasTaint := false
			for _, t := range finalNode.Spec.Taints {
				if t.Key == taintKey {
					hasTaint = true
					break
				}
			}
			Expect(hasTaint).To(BeFalse(),
				"Taint should not be added when rule is being deleted")
		})

		It("should skip rule evaluation completely when DeletionTimestamp is set", func() {
			By("Creating rule with DeletionTimestamp")
			deletingRule := rule.DeepCopy()
			now := metav1.Now()
			deletingRule.DeletionTimestamp = &now
			readinessController.updateRuleCache(ctx, deletingRule)

			By("Triggering reconciliation")
			_, err := nodeReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying rule was not evaluated")
			// Check that no NodeEvaluation was added for this node
			checkRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ruleName}, checkRule)).To(Succeed())

			hasEval := false
			for _, eval := range checkRule.Status.NodeEvaluations {
				if eval.NodeName == nodeName {
					hasEval = true
					break
				}
			}
			Expect(hasEval).To(BeFalse(),
				"Rule with DeletionTimestamp should not create node evaluation")
		})
	})

	// Test for status updates
	Context("when NodeReconciler processes a node for the first time", func() {
		var (
			ctx                 context.Context
			readinessController *RuleReadinessController
			nodeReconciler      *NodeReconciler
			fakeClientset       *fake.Clientset
			node                *corev1.Node
			rule                *nodereadinessiov1alpha1.NodeReadinessRule
			namespacedName      types.NamespacedName
		)

		BeforeEach(func() {
			ctx = context.Background()

			fakeClientset = fake.NewSimpleClientset()
			readinessController = &RuleReadinessController{
				Client:        k8sClient,
				Scheme:        k8sClient.Scheme(),
				clientset:     fakeClientset,
				ruleCache:     make(map[string]*nodereadinessiov1alpha1.NodeReadinessRule),
				EventRecorder: events.NewFakeRecorder(10),
			}

			nodeReconciler = &NodeReconciler{
				Client:     k8sClient,
				Scheme:     k8sClient.Scheme(),
				Controller: readinessController,
			}

			namespacedName = types.NamespacedName{Name: "status-test-node"}

			node = &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "status-test-node",
					Labels: map[string]string{"test-group": "status"},
				},
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{
						{Key: "readiness.k8s.io/status-test-taint", Effect: corev1.TaintEffectNoSchedule, Value: "pending"},
					},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "StatusTestCondition", Status: corev1.ConditionFalse},
					},
				},
			}

			rule = &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name: "status-test-rule",
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "StatusTestCondition", RequiredStatus: corev1.ConditionTrue},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/status-test-taint",
						Effect: corev1.TaintEffectNoSchedule,
						Value:  "pending",
					},
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{"test-group": "status"},
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}
		})

		JustBeforeEach(func() {
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())

			// Add rule to cache to simulate RuleReconciler having processed it
			readinessController.updateRuleCache(ctx, rule)
		})

		AfterEach(func() {
			_ = k8sClient.Delete(ctx, node)

			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: "status-test-rule"}, updatedRule); err == nil {
				updatedRule.Finalizers = nil
				_ = k8sClient.Update(ctx, updatedRule)
				_ = k8sClient.Delete(ctx, updatedRule)
			}

			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: "status-test-rule"}, &nodereadinessiov1alpha1.NodeReadinessRule{})
				return apierrors.IsNotFound(err)
			}, time.Second*10).Should(BeTrue())

			readinessController.removeRuleFromCache(ctx, "status-test-rule")
		})

		It("should persist NodeEvaluation with expected structure to rule.status", func() {
			By("Triggering NodeReconciler")
			_, err := nodeReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying NodeEvaluation is persisted in rule status")
			Eventually(func() bool {
				updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: "status-test-rule"}, updatedRule); err != nil {
					return false
				}

				for _, eval := range updatedRule.Status.NodeEvaluations {
					if eval.NodeName == "status-test-node" {
						return true
					}
				}
				return false
			}, time.Second*5).Should(BeTrue(), "NodeEvaluation should be persisted for the node")

			By("Verifying NodeEvaluation has all expected fields")
			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "status-test-rule"}, updatedRule)).To(Succeed())

			var nodeEval *nodereadinessiov1alpha1.NodeEvaluation
			for i := range updatedRule.Status.NodeEvaluations {
				if updatedRule.Status.NodeEvaluations[i].NodeName == "status-test-node" {
					nodeEval = &updatedRule.Status.NodeEvaluations[i]
					break
				}
			}

			Expect(nodeEval).NotTo(BeNil(), "NodeEvaluation should exist")
			Expect(nodeEval.ConditionResults).To(HaveLen(1), "Should have evaluation for 1 condition")
			Expect(nodeEval.ConditionResults[0].Type).To(Equal("StatusTestCondition"))
			Expect(nodeEval.ConditionResults[0].CurrentStatus).To(Equal(corev1.ConditionFalse))
			Expect(nodeEval.ConditionResults[0].RequiredStatus).To(Equal(corev1.ConditionTrue))
			Expect(nodeEval.ConditionResults[0].DefaultStatus).To(Equal(corev1.ConditionUnknown))
			Expect(nodeEval.TaintStatus).To(Equal(nodereadinessiov1alpha1.TaintStatusPresent))
			Expect(nodeEval.LastEvaluationTime.IsZero()).To(BeFalse(), "LastEvaluatedAt should be set")
		})

		It("should update existing NodeEvaluation when node is re-evaluated", func() {
			By("First reconciliation - create initial evaluation")
			_, err := nodeReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
			Expect(err).NotTo(HaveOccurred())

			Eventually(func() int {
				updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: "status-test-rule"}, updatedRule); err != nil {
					return 0
				}
				return len(updatedRule.Status.NodeEvaluations)
			}, time.Second*5).Should(Equal(1))

			By("Updating node condition to satisfy rule")
			updatedNode := &corev1.Node{}
			Expect(k8sClient.Get(ctx, namespacedName, updatedNode)).To(Succeed())
			updatedNode.Status.Conditions[0].Status = corev1.ConditionTrue
			Expect(k8sClient.Status().Update(ctx, updatedNode)).To(Succeed())

			By("Second reconciliation - update existing evaluation")
			_, err = nodeReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: namespacedName})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying NodeEvaluation was updated")
			Eventually(func() bool {
				updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: "status-test-rule"}, updatedRule); err != nil {
					return false
				}

				if len(updatedRule.Status.NodeEvaluations) != 1 {
					return false
				}

				nodeEval := updatedRule.Status.NodeEvaluations[0]
				return nodeEval.ConditionResults[0].CurrentStatus == corev1.ConditionTrue &&
					nodeEval.TaintStatus == nodereadinessiov1alpha1.TaintStatusAbsent
			}, time.Second*5).Should(BeTrue(), "NodeEvaluation should be updated with new condition and taint status")
		})
	})

	// These tests use the controller-runtime fake client (not envtest's
	// k8sClient) with interceptors to simulate concurrent node modifications.
	// The fake client enforces resourceVersion checks, so when
	// MergeFromWithOptimisticLock is used and another write bumps the
	// resourceVersion, the patch fails with a Conflict error — the same
	// behavior a real API server would produce.
	Context("optimistic locking on taint operations", func() {
		var (
			ctx        context.Context
			testScheme *runtime.Scheme
		)

		BeforeEach(func() {
			ctx = context.Background()
			testScheme = runtime.NewScheme()
			Expect(corev1.AddToScheme(testScheme)).To(Succeed())
		})

		It("should retry and succeed when removeTaintBySpec encounters a conflict", func() {
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "ol-remove-conflict"},
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{
						{Key: "readiness.k8s.io/test", Effect: corev1.TaintEffectNoSchedule},
						{Key: "other-controller/taint", Effect: corev1.TaintEffectNoSchedule},
					},
				},
			}

			var patchCount atomic.Int32

			// The interceptor simulates a concurrent modification: on the
			// first Patch call it updates the node (bumping resourceVersion)
			// before delegating to the real Patch. Because
			// MergeFromWithOptimisticLock embeds the original resourceVersion,
			// the fake client detects the mismatch and returns a Conflict.
			// The retry logic should handle this and succeed on the second attempt.
			fc := fakeclient.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(node).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if obj.GetName() == "ol-remove-conflict" && patchCount.Add(1) == 1 {
							// Simulate concurrent modification by another controller.
							current := &corev1.Node{}
							Expect(c.Get(ctx, types.NamespacedName{Name: obj.GetName()}, current)).To(Succeed())
							current.Spec.Taints = append(current.Spec.Taints, corev1.Taint{
								Key: "concurrent-controller/new-taint", Effect: corev1.TaintEffectNoSchedule,
							})
							Expect(c.Update(ctx, current)).To(Succeed())
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()

			controller := &RuleReadinessController{
				Client:        fc,
				Scheme:        testScheme,
				clientset:     fake.NewSimpleClientset(),
				ruleCache:     make(map[string]*nodereadinessiov1alpha1.NodeReadinessRule),
				EventRecorder: events.NewFakeRecorder(10),
			}

			Expect(fc.Get(ctx, types.NamespacedName{Name: node.Name}, node)).To(Succeed())

			err := controller.removeTaintBySpec(ctx, node, corev1.Taint{
				Key:    "readiness.k8s.io/test",
				Effect: corev1.TaintEffectNoSchedule,
			}, "test-rule")

			// Should succeed after retry
			Expect(err).NotTo(HaveOccurred())

			// Verify the taint was removed and concurrent modification was preserved
			updated := &corev1.Node{}
			Expect(fc.Get(ctx, types.NamespacedName{Name: node.Name}, updated)).To(Succeed())
			Expect(updated.Spec.Taints).To(HaveLen(2))

			// Check that our taint was removed but the others remain
			taintKeys := make(map[string]bool)
			for _, taint := range updated.Spec.Taints {
				taintKeys[taint.Key] = true
			}
			Expect(taintKeys).NotTo(HaveKey("readiness.k8s.io/test"))
			Expect(taintKeys).To(HaveKey("other-controller/taint"))
			Expect(taintKeys).To(HaveKey("concurrent-controller/new-taint"))

			// Verify that the patch was attempted twice (first failed, second succeeded)
			Expect(patchCount.Load()).To(BeNumerically(">=", 2))
		})

		It("should retry and succeed when addTaintBySpec encounters a conflict", func() {
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "ol-add-conflict"},
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{
						{Key: "other-controller/taint", Effect: corev1.TaintEffectNoSchedule},
					},
				},
			}

			var patchCount atomic.Int32

			// The interceptor simulates a concurrent modification on the first
			// patch attempt, which should trigger a retry that succeeds.
			fc := fakeclient.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(node).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if obj.GetName() == "ol-add-conflict" && patchCount.Add(1) == 1 {
							current := &corev1.Node{}
							Expect(c.Get(ctx, types.NamespacedName{Name: obj.GetName()}, current)).To(Succeed())
							current.Spec.Taints = append(current.Spec.Taints, corev1.Taint{
								Key: "concurrent-controller/new-taint", Effect: corev1.TaintEffectNoSchedule,
							})
							Expect(c.Update(ctx, current)).To(Succeed())
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()

			controller := &RuleReadinessController{
				Client:        fc,
				Scheme:        testScheme,
				clientset:     fake.NewSimpleClientset(),
				ruleCache:     make(map[string]*nodereadinessiov1alpha1.NodeReadinessRule),
				EventRecorder: events.NewFakeRecorder(10),
			}

			Expect(fc.Get(ctx, types.NamespacedName{Name: node.Name}, node)).To(Succeed())

			addRule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rule"},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Taint:           corev1.Taint{Key: "readiness.k8s.io/test", Effect: corev1.TaintEffectNoSchedule},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}
			added, err := controller.addTaintBySpec(ctx, node, addRule)

			// Should succeed after retry
			Expect(err).NotTo(HaveOccurred())
			Expect(added).To(BeTrue())

			// Verify both taints are present (ours and the concurrent one)
			updated := &corev1.Node{}
			Expect(fc.Get(ctx, types.NamespacedName{Name: node.Name}, updated)).To(Succeed())
			Expect(updated.Spec.Taints).To(HaveLen(3))

			// Check that all expected taints are present
			taintKeys := make(map[string]bool)
			for _, taint := range updated.Spec.Taints {
				taintKeys[taint.Key] = true
			}
			Expect(taintKeys).To(HaveKey("readiness.k8s.io/test"))
			Expect(taintKeys).To(HaveKey("other-controller/taint"))
			Expect(taintKeys).To(HaveKey("concurrent-controller/new-taint"))

			// Verify that the patch was attempted twice (first failed, second succeeded)
			Expect(patchCount.Load()).To(BeNumerically(">=", 2))
		})

		It("should not mark bootstrap completed when the rule taints concurrently", func() {
			Expect(nodereadinessiov1alpha1.AddToScheme(testScheme)).To(Succeed())

			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name: "race-mark-rule",
					UID:  types.UID("77777777-7777-7777-7777-777777777777"),
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Taint:           corev1.Taint{Key: "readiness.k8s.io/race-test", Effect: corev1.TaintEffectNoSchedule},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeBootstrapOnly,
				},
			}
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "race-mark-node"},
			}

			var patchCount atomic.Int32

			// simulate another writer adds rule taint between markBootstrapCompleted's Get and its Patch. The annotation patch must conflict
			// due to optimistic lock and retry and must observe the taint.
			fc := fakeclient.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(node).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if obj.GetName() == "race-mark-node" && patchCount.Add(1) == 1 {
							current := &corev1.Node{}
							Expect(c.Get(ctx, types.NamespacedName{Name: obj.GetName()}, current)).To(Succeed())
							current.Spec.Taints = append(current.Spec.Taints, rule.Spec.Taint)
							Expect(c.Update(ctx, current)).To(Succeed())
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()

			controller := &RuleReadinessController{
				Client:        fc,
				Scheme:        testScheme,
				clientset:     fake.NewSimpleClientset(),
				ruleCache:     make(map[string]*nodereadinessiov1alpha1.NodeReadinessRule),
				EventRecorder: events.NewFakeRecorder(10),
			}

			Expect(controller.markBootstrapCompleted(ctx, node.Name, rule)).To(Succeed())

			updated := &corev1.Node{}
			Expect(fc.Get(ctx, types.NamespacedName{Name: node.Name}, updated)).To(Succeed())
			Expect(updated.Annotations).NotTo(HaveKey(bootstrapAnnotationKey(rule.GetUID())),
				"completion must be deferred when the taint won the race")
			Expect(controller.hasTaintBySpec(updated, rule.Spec.Taint)).To(BeTrue(),
				"the concurrently added taint must survive")
		})

		It("should return an error when bootstrap completion of an untainted ready node cannot be written", func() {
			Expect(nodereadinessiov1alpha1.AddToScheme(testScheme)).To(Succeed())

			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name: "mark-fail-rule",
					UID:  types.UID("99999999-9999-9999-9999-999999999999"),
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "example.com/Ready", RequiredStatus: corev1.ConditionTrue},
					},
					Taint:           corev1.Taint{Key: "readiness.k8s.io/mark-fail", Effect: corev1.TaintEffectNoSchedule},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeBootstrapOnly,
				},
			}
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "mark-fail-node"},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{{Type: "example.com/Ready", Status: corev1.ConditionTrue}},
				},
			}

			// The node is ready and untainted, so evaluation takes the path that only writes the completion annotation.
			// Every patch of the node fails.
			fc := fakeclient.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(node).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if obj.GetName() == "mark-fail-node" {
							return apierrors.NewForbidden(corev1.Resource("nodes"), obj.GetName(), fmt.Errorf("injected"))
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()

			controller := &RuleReadinessController{
				Client:        fc,
				Scheme:        testScheme,
				clientset:     fake.NewSimpleClientset(),
				ruleCache:     make(map[string]*nodereadinessiov1alpha1.NodeReadinessRule),
				EventRecorder: events.NewFakeRecorder(10),
			}

			// The error must reach the caller, so that the node is recorded as failed and the reconcile is retried instead of being reported as a successful evaluation.
			err := controller.evaluateRuleForNode(ctx, rule, node.DeepCopy())
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsForbidden(err)).To(BeTrue())
			Expect(err.Error()).To(ContainSubstring("failed to mark bootstrap as completed"))
			Expect(controller.getPreviousNodeEvaluation(rule, node.Name)).To(BeNil())

			updated := &corev1.Node{}
			Expect(fc.Get(ctx, types.NamespacedName{Name: node.Name}, updated)).To(Succeed())
			Expect(updated.Annotations).NotTo(HaveKey(bootstrapAnnotationKey(rule.GetUID())))
		})

		It("should not add the taint when bootstrap completion annotated concurrently", func() {
			Expect(nodereadinessiov1alpha1.AddToScheme(testScheme)).To(Succeed())

			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name: "race-add-rule",
					UID:  types.UID("88888888-8888-8888-8888-888888888888"),
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Taint:           corev1.Taint{Key: "readiness.k8s.io/race-test", Effect: corev1.TaintEffectNoSchedule},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeBootstrapOnly,
				},
			}
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "race-add-node"},
			}

			var patchCount atomic.Int32

			// another writer marks bootstrap completed Between addTaintBySpec Get and its Patch
			// The taint patch must conflict due to optimistic lock and retry, but the retry must observe the annotation and abort the add.
			fc := fakeclient.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(node).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if obj.GetName() == "race-add-node" && patchCount.Add(1) == 1 {
							current := &corev1.Node{}
							Expect(c.Get(ctx, types.NamespacedName{Name: obj.GetName()}, current)).To(Succeed())
							if current.Annotations == nil {
								current.Annotations = map[string]string{}
							}
							current.Annotations[bootstrapAnnotationKey(rule.GetUID())] = bootstrapAnnotationValue(rule.Name)
							Expect(c.Update(ctx, current)).To(Succeed())
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()

			controller := &RuleReadinessController{
				Client:        fc,
				Scheme:        testScheme,
				clientset:     fake.NewSimpleClientset(),
				ruleCache:     make(map[string]*nodereadinessiov1alpha1.NodeReadinessRule),
				EventRecorder: events.NewFakeRecorder(10),
			}

			Expect(fc.Get(ctx, types.NamespacedName{Name: node.Name}, node)).To(Succeed())
			added, err := controller.addTaintBySpec(ctx, node, rule)
			Expect(err).NotTo(HaveOccurred())
			Expect(added).To(BeFalse(), "the add must yield when completion won the race")

			updated := &corev1.Node{}
			Expect(fc.Get(ctx, types.NamespacedName{Name: node.Name}, updated)).To(Succeed())
			Expect(controller.hasTaintBySpec(updated, rule.Spec.Taint)).To(BeFalse(),
				"a completed node must not end up tainted")
			Expect(updated.Annotations).To(HaveKey(bootstrapAnnotationKey(rule.GetUID())),
				"the concurrently written completion must survive")
		})

		It("should succeed when no concurrent modification occurs", func() {
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "ol-no-conflict"},
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{
						{Key: "readiness.k8s.io/test", Effect: corev1.TaintEffectNoSchedule},
						{Key: "other/taint", Effect: corev1.TaintEffectNoSchedule},
					},
				},
			}

			fc := fakeclient.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(node).
				Build()

			controller := &RuleReadinessController{
				Client:        fc,
				Scheme:        testScheme,
				clientset:     fake.NewSimpleClientset(),
				ruleCache:     make(map[string]*nodereadinessiov1alpha1.NodeReadinessRule),
				EventRecorder: events.NewFakeRecorder(10),
			}

			Expect(fc.Get(ctx, types.NamespacedName{Name: node.Name}, node)).To(Succeed())

			err := controller.removeTaintBySpec(ctx, node, corev1.Taint{
				Key:    "readiness.k8s.io/test",
				Effect: corev1.TaintEffectNoSchedule,
			}, "test-rule")
			Expect(err).NotTo(HaveOccurred())

			updated := &corev1.Node{}
			Expect(fc.Get(ctx, types.NamespacedName{Name: node.Name}, updated)).To(Succeed())
			Expect(updated.Spec.Taints).To(HaveLen(1))
			Expect(updated.Spec.Taints[0].Key).To(Equal("other/taint"))
		})

		It("should skip patch when removing a taint that does not exist", func() {
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "ol-noop"},
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{
						{Key: "other/taint", Effect: corev1.TaintEffectNoSchedule},
					},
				},
			}

			var patchCalled atomic.Bool

			fc := fakeclient.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(node).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if obj.GetName() == "ol-noop" {
							patchCalled.Store(true)
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()

			controller := &RuleReadinessController{
				Client:        fc,
				Scheme:        testScheme,
				clientset:     fake.NewSimpleClientset(),
				ruleCache:     make(map[string]*nodereadinessiov1alpha1.NodeReadinessRule),
				EventRecorder: events.NewFakeRecorder(10),
			}

			Expect(fc.Get(ctx, types.NamespacedName{Name: node.Name}, node)).To(Succeed())

			err := controller.removeTaintBySpec(ctx, node, corev1.Taint{
				Key:    "readiness.k8s.io/nonexistent",
				Effect: corev1.TaintEffectNoSchedule,
			}, "test-rule")
			Expect(err).NotTo(HaveOccurred())
			Expect(patchCalled.Load()).To(BeFalse(),
				"Patch should not be called when taint removal is a no-op")
		})
	})

	Context("when rule status patch fails during node reconciliation", func() {
		It("should return an error when rule status patch fails", func() {
			ctx := context.Background()

			testScheme := runtime.NewScheme()
			Expect(corev1.AddToScheme(testScheme)).To(Succeed())
			Expect(nodereadinessiov1alpha1.AddToScheme(testScheme)).To(Succeed())

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "requeue-test-node",
					Labels: map[string]string{"env": "requeue-test"},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "Ready", Status: corev1.ConditionFalse},
					},
				},
			}

			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: "requeue-test-rule"},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/requeue-test",
						Effect: corev1.TaintEffectNoSchedule,
					},
					NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{"env": "requeue-test"}},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}

			fc := fakeclient.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(node, rule).
				WithStatusSubresource(rule).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						return fmt.Errorf("status patch failed")
					},
				}).
				Build()

			controller := &RuleReadinessController{
				Client:        fc,
				Scheme:        testScheme,
				clientset:     fake.NewSimpleClientset(),
				ruleCache:     make(map[string]*nodereadinessiov1alpha1.NodeReadinessRule),
				EventRecorder: events.NewFakeRecorder(10),
			}
			controller.updateRuleCache(ctx, rule)

			nodeReconciler := &NodeReconciler{
				Client:     fc,
				Scheme:     testScheme,
				Controller: controller,
			}

			_, err := nodeReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "requeue-test-node"},
			})
			Expect(err).To(HaveOccurred(), "Reconcile should return an error when status patch fails")
			Expect(err.Error()).To(ContainSubstring("status patch failed"))
		})
	})

	Context("metrics.Failures counter in node reconciler", func() {
		var (
			ctx        context.Context
			testScheme *runtime.Scheme
		)

		BeforeEach(func() {
			ctx = context.Background()
			testScheme = runtime.NewScheme()
			Expect(corev1.AddToScheme(testScheme)).To(Succeed())
			Expect(nodereadinessiov1alpha1.AddToScheme(testScheme)).To(Succeed())
		})

		It("should increment metrics.Failures when evaluateRuleForNode returns an error", func() {
			// The node has no taint yet; the rule requires conditions not met,
			// so evaluateRuleForNode will call addTaintBySpec. We intercept
			// Patch to return an error, forcing the failure path.
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "metrics-fail-node"},
			}
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: "metrics-fail-rule"},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					NodeSelector: metav1.LabelSelector{},
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "TestCondition", RequiredStatus: corev1.ConditionTrue},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/test",
						Effect: corev1.TaintEffectNoSchedule,
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}

			fc := fakeclient.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(node, rule).
				WithStatusSubresource(rule).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, ok := obj.(*corev1.Node); ok {
							return apierrors.NewInternalError(fmt.Errorf("simulated patch failure"))
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()

			controller := &RuleReadinessController{
				Client:        fc,
				Scheme:        testScheme,
				clientset:     fake.NewSimpleClientset(),
				ruleCache:     map[string]*nodereadinessiov1alpha1.NodeReadinessRule{rule.Name: rule},
				EventRecorder: events.NewFakeRecorder(10),
			}

			// Read the failure counter before the call.
			beforeM := &dto.Metric{}
			_ = metrics.Failures.WithLabelValues(rule.Name, string(metrics.FailureReasonEvaluationError)).Write(beforeM)
			before := beforeM.GetCounter().GetValue()

			err := controller.processNodeAgainstAllRules(ctx, node)
			Expect(err).To(HaveOccurred())

			afterM := &dto.Metric{}
			_ = metrics.Failures.WithLabelValues(rule.Name, string(metrics.FailureReasonEvaluationError)).Write(afterM)
			after := afterM.GetCounter().GetValue()

			Expect(after).To(BeNumerically(">", before),
				"metrics.Failures{rule, EvaluationError} must increment when the node reconciler hits an evaluation error")
		})

		It("should clear FailedNodes entry when node evaluation succeeds after a prior transient failure", func() {
			// Setup: node satisfies the rule condition (TestCondition=True),
			// but has a stale FailedNodes entry from a previous transient error.
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "recovery-node"},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "TestCondition", Status: corev1.ConditionTrue},
					},
				},
			}
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: "recovery-rule"},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					NodeSelector: metav1.LabelSelector{},
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "TestCondition", RequiredStatus: corev1.ConditionTrue},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/recovery-test",
						Effect: corev1.TaintEffectNoSchedule,
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
				Status: nodereadinessiov1alpha1.NodeReadinessRuleStatus{
					FailedNodes: []nodereadinessiov1alpha1.NodeFailure{
						{
							NodeName: "recovery-node",
							Reason:   "EvaluationError",
							Message:  "simulated transient error from prior reconcile",
						},
					},
				},
			}

			fc := fakeclient.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(node, rule).
				WithStatusSubresource(rule).
				Build()

			controller := &RuleReadinessController{
				Client:        fc,
				Scheme:        testScheme,
				clientset:     fake.NewSimpleClientset(),
				ruleCache:     map[string]*nodereadinessiov1alpha1.NodeReadinessRule{rule.Name: rule},
				EventRecorder: events.NewFakeRecorder(10),
			}

			// Pre-condition: the stale failure must exist
			Expect(rule.Status.FailedNodes).To(HaveLen(1))

			err := controller.processNodeAgainstAllRules(ctx, node)
			Expect(err).ToNot(HaveOccurred())

			// Also verify via the API server that the patched status has no stale failures
			latestRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(fc.Get(ctx, client.ObjectKey{Name: rule.Name}, latestRule)).To(Succeed())
			Expect(latestRule.Status.FailedNodes).To(BeEmpty(),
				"FailedNodes must be cleared in the persisted rule status")
		})

		It("should refresh ruleCache after NodeReconciler status patch and emit TaintAdopted only once", func() {
			taint := corev1.Taint{
				Key:    "readiness.k8s.io/adopted-once",
				Effect: corev1.TaintEffectNoSchedule,
			}
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "adopted-once-node",
					Labels: map[string]string{"adopt-test": "true"},
				},
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{taint},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: corev1.NodeReady, Status: corev1.ConditionFalse},
					},
				},
			}

			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name: "adopted-once-rule",
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: string(corev1.NodeReady), RequiredStatus: corev1.ConditionTrue},
					},
					Taint:           taint,
					NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{"adopt-test": "true"}},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}

			fc := fakeclient.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(node, rule).
				WithStatusSubresource(rule).
				Build()

			fakeRecorder := events.NewFakeRecorder(10)
			controller := &RuleReadinessController{
				Client:        fc,
				Scheme:        testScheme,
				clientset:     fake.NewSimpleClientset(),
				ruleCache:     map[string]*nodereadinessiov1alpha1.NodeReadinessRule{rule.Name: rule.DeepCopy()},
				EventRecorder: fakeRecorder,
			}

			Expect(controller.processNodeAgainstAllRules(ctx, node)).To(Succeed())
			Expect(fakeRecorder.Events).To(HaveLen(1))
			Expect(<-fakeRecorder.Events).To(ContainSubstring("TaintAdopted"))

			// Second and third reconciles must see NodeEvaluations in ruleCache and not emit TaintAdopted again.
			Expect(controller.processNodeAgainstAllRules(ctx, node)).To(Succeed())
			Expect(controller.processNodeAgainstAllRules(ctx, node)).To(Succeed())
			Expect(fakeRecorder.Events).To(BeEmpty())

			// updateRuleCacheIfPresent must not resurrect a rule already removed from ruleCache.
			controller.removeRuleFromCache(ctx, rule.Name)
			controller.updateRuleCacheIfPresent(ctx, rule)
			controller.ruleCacheMutex.RLock()
			_, exists := controller.ruleCache[rule.Name]
			controller.ruleCacheMutex.RUnlock()
			Expect(exists).To(BeFalse())
		})

		It("should refresh ruleCache after RuleReconciler updateRuleStatus so NodeReconciler does not re-emit TaintAdopted", func() {
			taint := corev1.Taint{
				Key:    "readiness.k8s.io/rule-sync-adopt",
				Effect: corev1.TaintEffectNoSchedule,
			}
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "rule-sync-adopt-node",
					Labels: map[string]string{"rule-sync-adopt": "true"},
				},
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{taint},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: corev1.NodeReady, Status: corev1.ConditionFalse},
					},
				},
			}

			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name: "rule-sync-adopt-rule",
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: string(corev1.NodeReady), RequiredStatus: corev1.ConditionTrue},
					},
					Taint:           taint,
					NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{"rule-sync-adopt": "true"}},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}

			fc := fakeclient.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(node, rule).
				WithStatusSubresource(rule).
				Build()

			fakeRecorder := events.NewFakeRecorder(10)
			controller := &RuleReadinessController{
				Client:        fc,
				Scheme:        testScheme,
				clientset:     fake.NewSimpleClientset(),
				ruleCache:     map[string]*nodereadinessiov1alpha1.NodeReadinessRule{rule.Name: rule.DeepCopy()},
				EventRecorder: fakeRecorder,
			}

			nodeList := &corev1.NodeList{Items: []corev1.Node{*node}}
			delta, err := controller.processAllNodesForRule(ctx, rule, nodeList)
			Expect(err).ToNot(HaveOccurred())
			Expect(controller.updateRuleStatus(ctx, rule, delta)).To(Succeed())

			Expect(fakeRecorder.Events).To(HaveLen(1))
			Expect(<-fakeRecorder.Events).To(ContainSubstring("TaintAdopted"))

			// Subsequent NodeReconciler reconcile must see the cached NodeEvaluation and emit nothing.
			Expect(controller.processNodeAgainstAllRules(ctx, node)).To(Succeed())
			Expect(fakeRecorder.Events).To(BeEmpty())
		})
	})
})
