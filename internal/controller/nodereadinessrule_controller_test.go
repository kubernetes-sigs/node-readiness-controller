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
	"github.com/prometheus/client_golang/prometheus"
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

const (
	selectorChangeTaintKey = "readiness.k8s.io/selector-change-taint"
)

func counterValue(counter interface{ Write(*dto.Metric) error }) float64 {
	metric := &dto.Metric{}
	Expect(counter.Write(metric)).To(Succeed())
	return metric.GetCounter().GetValue()
}

func histogramSampleCount(histogram interface{ Write(*dto.Metric) error }) uint64 {
	metric := &dto.Metric{}
	Expect(histogram.Write(metric)).To(Succeed())
	return metric.GetHistogram().GetSampleCount()
}

func histogramSampleSum(histogram interface{ Write(*dto.Metric) error }) float64 {
	metric := &dto.Metric{}
	Expect(histogram.Write(metric)).To(Succeed())
	return metric.GetHistogram().GetSampleSum()
}

// errorInjectingClient forces Patch to fail for selected nodes.
type errorInjectingClient struct {
	client.Client
	failNodeNames map[string]bool
}

func (c *errorInjectingClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if node, ok := obj.(*corev1.Node); ok && c.failNodeNames[node.Name] {
		return fmt.Errorf("patch failed for node %s", node.Name)
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

func findNodeEvaluation(evals []nodereadinessiov1alpha1.NodeEvaluation, nodeName string) *nodereadinessiov1alpha1.NodeEvaluation {
	for i := range evals {
		if evals[i].NodeName == nodeName {
			return &evals[i]
		}
	}
	return nil
}

var _ = Describe("NodeReadinessRule Controller", func() {
	var (
		ctx                 context.Context
		readinessController *RuleReadinessController
		ruleReconciler      *RuleReconciler
		nodeReconciler      *NodeReconciler
		scheme              *runtime.Scheme
		fakeClientset       *fake.Clientset
	)

	BeforeEach(func() {
		ctx = context.Background()
		scheme = runtime.NewScheme()
		Expect(nodereadinessiov1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(corev1.AddToScheme(scheme)).To(Succeed())

		fakeClientset = fake.NewSimpleClientset()
		readinessController = &RuleReadinessController{
			Client:             k8sClient,
			Scheme:             scheme,
			clientset:          fakeClientset,
			configMapNamespace: "default",
			ruleCache:          make(map[string]*nodereadinessiov1alpha1.NodeReadinessRule),
			EventRecorder:      events.NewFakeRecorder(10),
		}

		ruleReconciler = &RuleReconciler{
			Client:     k8sClient,
			Scheme:     scheme,
			Controller: readinessController,
		}

		nodeReconciler = &NodeReconciler{
			Client:     k8sClient,
			Scheme:     scheme,
			Controller: readinessController,
		}
	})

	Context("Rule Reconciliation", func() {
		It("should handle rule creation and add the finalizer to the rule", func() {
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-rule-finalizer",
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{
							"node-role.kubernetes.io/worker": "",
						},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/test-taint",
						Effect: corev1.TaintEffectNoSchedule,
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeBootstrapOnly,
				},
			}

			Expect(k8sClient.Create(ctx, rule)).To(Succeed())

			Eventually(func() error {
				_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: types.NamespacedName{Name: "test-rule-finalizer"},
				})
				return err
			}).Should(Succeed())

			// Verify finalizer is added to the rule
			Eventually(func() []string {
				updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
				_ = k8sClient.Get(ctx, types.NamespacedName{Name: "test-rule-finalizer"}, updatedRule)
				return updatedRule.Finalizers
			}, time.Second*5).Should(ConsistOf(finalizerName))

			// Cleanup
			Expect(k8sClient.Delete(ctx, rule)).To(Succeed())
		})

		It("should handle rule creation and update cache", func() {
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-rule",
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{
							"node-role.kubernetes.io/worker": "",
						},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/test-taint",
						Effect: corev1.TaintEffectNoSchedule,
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeBootstrapOnly,
				},
			}

			Expect(k8sClient.Create(ctx, rule)).To(Succeed())

			Eventually(func() error {
				_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: types.NamespacedName{Name: "test-rule"},
				})
				return err
			}).Should(Succeed())

			// Verify rule is in cache
			readinessController.ruleCacheMutex.RLock()
			cachedRule, exists := readinessController.ruleCache["test-rule"]
			readinessController.ruleCacheMutex.RUnlock()
			Expect(exists).To(BeTrue())
			Expect(cachedRule.Spec.Taint.Key).To(Equal("readiness.k8s.io/test-taint"))

			// Cleanup
			Expect(k8sClient.Delete(ctx, rule)).To(Succeed())
		})

		It("should handle rule deletion and remove from cache", func() {
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-rule-delete",
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{
							"node-role.kubernetes.io/worker": "",
						},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/test-taint",
						Effect: corev1.TaintEffectNoSchedule,
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeBootstrapOnly,
				},
			}

			Expect(k8sClient.Create(ctx, rule)).To(Succeed())

			// First reconcile to add to cache
			_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "test-rule-delete"},
			})
			Expect(err).NotTo(HaveOccurred())

			// Delete the rule
			Expect(k8sClient.Delete(ctx, rule)).To(Succeed())

			// Second reconcile should remove from cache
			Eventually(func() bool {
				_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: types.NamespacedName{Name: "test-rule-delete"},
				})
				Expect(err).NotTo(HaveOccurred())

				readinessController.ruleCacheMutex.RLock()
				_, exists := readinessController.ruleCache["test-rule-delete"]
				readinessController.ruleCacheMutex.RUnlock()
				return !exists
			}).Should(BeTrue())
		})

		It("should immediately process existing nodes on rule creation", func() {
			// Create a test node first
			testNode := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "immediate-test-node",
					Labels: map[string]string{
						"immediate-test": "true",
					},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "TestCondition", Status: corev1.ConditionFalse},
					},
				},
			}
			Expect(k8sClient.Create(ctx, testNode)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, testNode) }()

			// Now create a rule - this should immediately evaluate the existing node
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "immediate-test-rule",
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "TestCondition", RequiredStatus: corev1.ConditionTrue},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/immediate-test-taint",
						Effect: corev1.TaintEffectNoSchedule,
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{
							"immediate-test": "true",
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, rule) }()

			// Trigger reconciliation manually to simulate CREATE event handling
			_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "immediate-test-rule"},
			})
			Expect(err).NotTo(HaveOccurred())

			// Verify the node gets tainted immediately due to unmet condition
			Eventually(func() bool {
				updatedNode := &corev1.Node{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: "immediate-test-node"}, updatedNode)
				if err != nil {
					return false
				}
				for _, taint := range updatedNode.Spec.Taints {
					if taint.Key == "readiness.k8s.io/immediate-test-taint" && taint.Effect == corev1.TaintEffectNoSchedule {
						return true
					}
				}
				return false
			}, time.Second*5).Should(BeTrue())

			// Verify rule status includes the node
			Eventually(func() []string {
				updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: "immediate-test-rule"}, updatedRule)
				if err != nil {
					return nil
				}
				return updatedRule.Status.AppliedNodes
			}, time.Second*5).Should(ContainElement("immediate-test-node"))
		})

		It("should handle dry run mode", func() {
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "dry-run-rule",
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{
							"node-role.kubernetes.io/worker": "",
						},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/dry-run-taint",
						Effect: corev1.TaintEffectNoSchedule,
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeBootstrapOnly,
					DryRun:          true,
				},
			}

			Expect(k8sClient.Create(ctx, rule)).To(Succeed())

			_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "dry-run-rule"},
			})
			Expect(err).NotTo(HaveOccurred())

			// Verify dry run results are populated
			Eventually(func() nodereadinessiov1alpha1.DryRunResults {
				updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: "dry-run-rule"}, updatedRule)
				if err != nil {
					return nodereadinessiov1alpha1.DryRunResults{}
				}
				return updatedRule.Status.DryRunResults
			}).ShouldNot(BeZero())

			// Cleanup
			Expect(k8sClient.Delete(ctx, rule)).To(Succeed())
		})

		It("should count taintsToAdd when conditions unmet and taint absent", func() {
			// Node matches selector, condition NOT satisfied, no pre-existing taint
			// → shouldRemoveTaint=false, currentlyHasTaint=false → taintsToAdd++
			testNode := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "dry-run-add-node",
					Labels: map[string]string{"env": "test"},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   "Ready",
							Status: corev1.ConditionFalse, // does NOT satisfy RequiredStatus=True
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, testNode)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, testNode) }()

			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "dry-run-add-rule",
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					DryRun: true,
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{"env": "test"},
					},
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/dry-run-add",
						Effect: corev1.TaintEffectNoSchedule,
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, rule) }()

			_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "dry-run-add-rule"},
			})
			Expect(err).NotTo(HaveOccurred())

			Eventually(func() *int32 {
				updated := &nodereadinessiov1alpha1.NodeReadinessRule{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: "dry-run-add-rule"}, updated); err != nil {
					return nil
				}
				return updated.Status.DryRunResults.TaintsToAdd
			}, time.Second*5).Should(SatisfyAll(
				Not(BeNil()),
				HaveValue(BeNumerically(">=", int32(1))),
			))

			Eventually(func() *int32 {
				updated := &nodereadinessiov1alpha1.NodeReadinessRule{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: "dry-run-add-rule"}, updated); err != nil {
					return nil
				}
				return updated.Status.DryRunResults.TaintsToRemove
			}, time.Second*5).Should(SatisfyAll(
				Not(BeNil()),
				HaveValue(BeNumerically("==", int32(0))),
			))
		})

		It("should count taintsToRemove when conditions met and taint present", func() {
			// Node matches selector, condition IS satisfied, taint pre-exists
			// → shouldRemoveTaint=true, currentlyHasTaint=true → taintsToRemove++
			testNode := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "dry-run-remove-node",
					Labels: map[string]string{"env": "remove-test"},
				},
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{
						{
							Key:    "readiness.k8s.io/dry-run-remove",
							Effect: corev1.TaintEffectNoSchedule,
						},
					},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   "Ready",
							Status: corev1.ConditionTrue, // satisfies RequiredStatus=True
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, testNode)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, testNode) }()

			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "dry-run-remove-rule",
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					DryRun: true,
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{"env": "remove-test"},
					},
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/dry-run-remove",
						Effect: corev1.TaintEffectNoSchedule,
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, rule) }()

			_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "dry-run-remove-rule"},
			})
			Expect(err).NotTo(HaveOccurred())

			Eventually(func() *int32 {
				updated := &nodereadinessiov1alpha1.NodeReadinessRule{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: "dry-run-remove-rule"}, updated); err != nil {
					return nil
				}
				return updated.Status.DryRunResults.TaintsToRemove
			}, time.Second*5).Should(SatisfyAll(
				Not(BeNil()),
				HaveValue(BeNumerically(">=", int32(1))),
			))

			Eventually(func() *int32 {
				updated := &nodereadinessiov1alpha1.NodeReadinessRule{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: "dry-run-remove-rule"}, updated); err != nil {
					return nil
				}
				return updated.Status.DryRunResults.TaintsToAdd
			}, time.Second*5).Should(SatisfyAll(
				Not(BeNil()),
				HaveValue(BeNumerically("==", int32(0))),
			))
		})

		It("should count riskyOps when a condition is missing from a node", func() {
			// Node matches selector but has NO Ready condition at all → conditionFound=false
			// → missingConditions++ → riskyOps++
			// Condition not found falls back to GetDefaultStatus() (Unknown), which doesn't
			// satisfy RequiredStatus=True → taintsToAdd++ as well (no pre-existing taint)
			testNode := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "dry-run-risky-node",
					Labels: map[string]string{"env": "risky-test"},
				},
				// Intentionally no Status.Conditions — the Ready condition is absent
			}
			Expect(k8sClient.Create(ctx, testNode)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, testNode) }()

			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "dry-run-risky-rule",
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					DryRun: true,
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{"env": "risky-test"},
					},
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/dry-run-risky",
						Effect: corev1.TaintEffectNoSchedule,
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, rule) }()

			_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "dry-run-risky-rule"},
			})
			Expect(err).NotTo(HaveOccurred())

			Eventually(func() *int32 {
				updated := &nodereadinessiov1alpha1.NodeReadinessRule{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: "dry-run-risky-rule"}, updated); err != nil {
					return nil
				}
				return updated.Status.DryRunResults.RiskyOperations
			}, time.Second*5).Should(SatisfyAll(
				Not(BeNil()),
				HaveValue(BeNumerically(">=", int32(1))),
			))

			// Summary must mention missing conditions
			Eventually(func() string {
				updated := &nodereadinessiov1alpha1.NodeReadinessRule{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: "dry-run-risky-rule"}, updated); err != nil {
					return ""
				}
				return updated.Status.DryRunResults.Summary
			}, time.Second*5).Should(ContainSubstring("missing conditions"))
		})

		It("should count riskyOps and taintsToRemove when absent condition is satisfied via defaultStatus", func() {
			// Absent condition + defaultStatus:False + requiredStatus:False:
			// conditionFound=false → missingConditions++ → riskyOps++ (condition absent = risky)
			// effectiveStatus=False == requiredStatus=False → allConditionsSatisfied=true
			// node already has the taint → taintsToRemove++
			const (
				nodeName = "dry-run-default-status-node"
				ruleName = "dry-run-default-status-rule"
				labelKey = "env"
				labelVal = "default-status-dry-run"
				taintKey = "readiness.k8s.io/maintenance"
			)

			testNode := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   nodeName,
					Labels: map[string]string{labelKey: labelVal},
				},
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{
						{Key: taintKey, Effect: corev1.TaintEffectNoSchedule},
					},
				},
				// Intentionally NO Status.Conditions — MaintenanceRequired is absent.
			}
			Expect(k8sClient.Create(ctx, testNode)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, testNode) }()

			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       ruleName,
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					DryRun: true,
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{labelKey: labelVal},
					},
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{
							Type:           "MaintenanceRequired",
							RequiredStatus: corev1.ConditionFalse,
							DefaultStatus:  corev1.ConditionFalse, // absent → False → satisfied, but still risky
						},
					},
					Taint: corev1.Taint{
						Key:    taintKey,
						Effect: corev1.TaintEffectNoSchedule,
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, rule) }()

			_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: ruleName},
			})
			Expect(err).NotTo(HaveOccurred())

			// Absent condition is always risky even if the default satisfies the rule.
			Eventually(func() *int32 {
				updated := &nodereadinessiov1alpha1.NodeReadinessRule{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: ruleName}, updated); err != nil {
					return nil
				}
				return updated.Status.DryRunResults.RiskyOperations
			}, time.Second*5).Should(SatisfyAll(
				Not(BeNil()),
				HaveValue(BeNumerically(">=", int32(1))),
			))

			// Condition is satisfied via default → taint would be removed.
			Eventually(func() *int32 {
				updated := &nodereadinessiov1alpha1.NodeReadinessRule{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: ruleName}, updated); err != nil {
					return nil
				}
				return updated.Status.DryRunResults.TaintsToRemove
			}, time.Second*5).Should(SatisfyAll(
				Not(BeNil()),
				HaveValue(BeNumerically(">=", int32(1))),
			))

			// Taints to add should remain 0
			Eventually(func() *int32 {
				updated := &nodereadinessiov1alpha1.NodeReadinessRule{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: ruleName}, updated); err != nil {
					return nil
				}
				return updated.Status.DryRunResults.TaintsToAdd
			}, time.Second*5).Should(SatisfyAll(
				Not(BeNil()),
				HaveValue(BeNumerically("==", int32(0))),
			))
		})

		It("should not count a node that does not match the selector", func() {
			// Node exists but its labels do NOT match the rule's NodeSelector → continue (skip)
			// affectedNodes should be 0; all counters 0; summary "No changes needed"
			nonMatchingNode := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "dry-run-skip-node",
					Labels: map[string]string{"env": "unrelated"},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "Ready", Status: corev1.ConditionFalse},
					},
				},
			}
			Expect(k8sClient.Create(ctx, nonMatchingNode)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, nonMatchingNode) }()

			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "dry-run-skip-rule",
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					DryRun: true,
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{"env": "no-match-ever"},
					},
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/dry-run-skip",
						Effect: corev1.TaintEffectNoSchedule,
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, rule) }()

			_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "dry-run-skip-rule"},
			})
			Expect(err).NotTo(HaveOccurred())

			Eventually(func() nodereadinessiov1alpha1.DryRunResults {
				updated := &nodereadinessiov1alpha1.NodeReadinessRule{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: "dry-run-skip-rule"}, updated); err != nil {
					return nodereadinessiov1alpha1.DryRunResults{}
				}
				return updated.Status.DryRunResults
			}, time.Second*5).Should(SatisfyAll(
				Not(BeZero()),
				// All counters must be 0 — skipped node contributes nothing
				WithTransform(func(r nodereadinessiov1alpha1.DryRunResults) int32 {
					if r.TaintsToAdd == nil {
						return 0
					}
					return *r.TaintsToAdd
				}, BeNumerically("==", int32(0))),
				WithTransform(func(r nodereadinessiov1alpha1.DryRunResults) int32 {
					if r.TaintsToRemove == nil {
						return 0
					}
					return *r.TaintsToRemove
				}, BeNumerically("==", int32(0))),
				WithTransform(func(r nodereadinessiov1alpha1.DryRunResults) int32 {
					if r.RiskyOperations == nil {
						return 0
					}
					return *r.RiskyOperations
				}, BeNumerically("==", int32(0))),
				WithTransform(func(r nodereadinessiov1alpha1.DryRunResults) string {
					return r.Summary
				}, Equal("No changes needed")),
			))
		})

		It("should handle multiple nodes hitting different branches in the same dry run", func() {
			nodeAdd := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "dry-run-multi-add",
					Labels: map[string]string{"env": "multi-test"},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "Ready", Status: corev1.ConditionFalse}, // add branch
					},
				},
			}
			nodeRemove := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "dry-run-multi-remove",
					Labels: map[string]string{"env": "multi-test"},
				},
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{
						{Key: "readiness.k8s.io/dry-run-multi", Effect: corev1.TaintEffectNoSchedule},
					},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "Ready", Status: corev1.ConditionTrue}, // remove branch
					},
				},
			}
			nodeRisky := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "dry-run-multi-risky",
					Labels: map[string]string{"env": "multi-test"},
				},
				// Intentionally no Status.Conditions — the Ready condition is absent,
				// making this a genuinely missing condition (riskyOps branch)
			}
			nodeSkip := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "dry-run-multi-skip",
					Labels: map[string]string{"env": "other"}, // does NOT match selector
				},
			}

			for _, n := range []*corev1.Node{nodeAdd, nodeRemove, nodeRisky, nodeSkip} {
				Expect(k8sClient.Create(ctx, n)).To(Succeed())
			}
			defer func() {
				for _, n := range []*corev1.Node{nodeAdd, nodeRemove, nodeRisky, nodeSkip} {
					_ = k8sClient.Delete(ctx, n)
				}
			}()

			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "dry-run-multi-rule",
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					DryRun: true,
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{"env": "multi-test"},
					},
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/dry-run-multi",
						Effect: corev1.TaintEffectNoSchedule,
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, rule) }()

			_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "dry-run-multi-rule"},
			})
			Expect(err).NotTo(HaveOccurred())

			Eventually(func() nodereadinessiov1alpha1.DryRunResults {
				updated := &nodereadinessiov1alpha1.NodeReadinessRule{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: "dry-run-multi-rule"}, updated); err != nil {
					return nodereadinessiov1alpha1.DryRunResults{}
				}
				return updated.Status.DryRunResults
			}, time.Second*5).Should(SatisfyAll(
				WithTransform(func(r nodereadinessiov1alpha1.DryRunResults) int32 {
					if r.AffectedNodes == nil {
						return 0
					}
					return *r.AffectedNodes
				}, BeNumerically("==", int32(3))), // nodeSkip excluded
				WithTransform(func(r nodereadinessiov1alpha1.DryRunResults) int32 {
					if r.TaintsToAdd == nil {
						return 0
					}
					return *r.TaintsToAdd
				}, BeNumerically(">=", int32(1))),
				WithTransform(func(r nodereadinessiov1alpha1.DryRunResults) int32 {
					if r.TaintsToRemove == nil {
						return 0
					}
					return *r.TaintsToRemove
				}, BeNumerically(">=", int32(1))),
				WithTransform(func(r nodereadinessiov1alpha1.DryRunResults) int32 {
					if r.RiskyOperations == nil {
						return 0
					}
					return *r.RiskyOperations
				}, BeNumerically(">=", int32(1))),
			))
		})

		It(
			"should satisfy a rule when an absent condition matches via defaultStatus (problem-gate scenario)",
			func() {
				// Scenario: NPD-style gate — taint is added when a problem condition fires.
				// When the condition is completely absent (node just bootstrapped, NPD hasn't
				// written it yet), defaultStatus:False makes it satisfy requiredStatus:False
				// and the taint should NOT be added (or be removed if pre-existing).
				const (
					nodeName = "default-status-gate-node"
					ruleName = "default-status-gate-rule"
					labelKey = "app"
					labelVal = "default-status-test"
					taintKey = "readiness.k8s.io/problem-gate"
				)

				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:   nodeName,
						Labels: map[string]string{labelKey: labelVal},
						// Pre-add the taint so we can observe it being removed.
					},
					Spec: corev1.NodeSpec{
						Taints: []corev1.Taint{
							{Key: taintKey, Effect: corev1.TaintEffectNoSchedule},
						},
					},
					// Intentionally NO Status.Conditions — MaintenanceRequired is absent.
				}
				Expect(k8sClient.Create(ctx, node)).To(Succeed())
				defer func() { _ = k8sClient.Delete(ctx, node) }()

				rule := &nodereadinessiov1alpha1.NodeReadinessRule{
					ObjectMeta: metav1.ObjectMeta{
						Name:       ruleName,
						Finalizers: []string{finalizerName},
					},
					Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
						NodeSelector: metav1.LabelSelector{
							MatchLabels: map[string]string{labelKey: labelVal},
						},
						Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
							{
								Type:           "MaintenanceRequired",
								RequiredStatus: corev1.ConditionFalse,
								DefaultStatus:  corev1.ConditionFalse, // absent → treated as False → satisfied
							},
						},
						Taint: corev1.Taint{
							Key:    taintKey,
							Effect: corev1.TaintEffectNoSchedule,
						},
						EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
					},
				}
				Expect(k8sClient.Create(ctx, rule)).To(Succeed())
				defer func() { _ = k8sClient.Delete(ctx, rule) }()

				_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: types.NamespacedName{Name: ruleName},
				})
				Expect(err).NotTo(HaveOccurred())

				// The pre-existing taint should be removed because the absent condition
				// is satisfied via defaultStatus:False.
				Eventually(func() bool {
					updatedNode := &corev1.Node{}
					if err := k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, updatedNode); err != nil {
						return true // assume taint still there on error
					}
					for _, taint := range updatedNode.Spec.Taints {
						if taint.Key == taintKey {
							return true
						}
					}
					return false
				}, time.Second*5).Should(BeFalse(), "taint should be removed when absent condition satisfies via defaultStatus")

				// Validate that CurrentStatus is Unknown (observed status), RequiredStatus is False, and DefaultStatus is False.
				Eventually(func() nodereadinessiov1alpha1.ConditionEvaluationResult {
					updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
					if err := k8sClient.Get(ctx, types.NamespacedName{Name: ruleName}, updatedRule); err != nil {
						return nodereadinessiov1alpha1.ConditionEvaluationResult{}
					}
					for _, ne := range updatedRule.Status.NodeEvaluations {
						if ne.NodeName == nodeName && len(ne.ConditionResults) > 0 {
							return ne.ConditionResults[0]
						}
					}
					return nodereadinessiov1alpha1.ConditionEvaluationResult{}
				}, time.Second*5).Should(SatisfyAll(
					WithTransform(func(r nodereadinessiov1alpha1.ConditionEvaluationResult) corev1.ConditionStatus {
						return r.CurrentStatus
					}, Equal(corev1.ConditionUnknown)),
					WithTransform(func(r nodereadinessiov1alpha1.ConditionEvaluationResult) corev1.ConditionStatus {
						return r.RequiredStatus
					}, Equal(corev1.ConditionFalse)),
					WithTransform(func(r nodereadinessiov1alpha1.ConditionEvaluationResult) corev1.ConditionStatus {
						return r.DefaultStatus
					}, Equal(corev1.ConditionFalse)),
				))
			})
	})

	Context("Node Processing", func() {
		var testNode *corev1.Node

		BeforeEach(func() {
			testNode = &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-node",
					Labels: map[string]string{
						"node-role.kubernetes.io/worker": "",
					},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   "Ready",
							Status: corev1.ConditionTrue,
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, testNode)).To(Succeed())
		})

		AfterEach(func() {
			if testNode != nil {
				_ = k8sClient.Delete(ctx, testNode)
			}
		})

		It("should process node changes", func() {
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "node-test-rule",
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/node-test-taint",
						Effect: corev1.TaintEffectNoSchedule,
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeBootstrapOnly,
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{
							"node-role.kubernetes.io/worker": "",
						},
					},
				},
			}

			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, rule) }()

			// First add rule to cache
			readinessController.updateRuleCache(ctx, rule)

			// Process node
			_, err := nodeReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "test-node"},
			})
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("Core Logic Tests", func() {
		It("should evaluate conditions correctly", func() {
			node := &corev1.Node{
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "Ready", Status: corev1.ConditionTrue},
						{Type: "NetworkReady", Status: corev1.ConditionFalse},
					},
				},
			}

			// Test condition exists and matches
			status, ok := readinessController.getConditionStatus(
				node, "Ready", corev1.ConditionUnknown,
			)
			Expect(status).To(Equal(corev1.ConditionTrue))
			Expect(ok).To(BeTrue())

			// Test condition exists but doesn't match
			status, ok = readinessController.getConditionStatus(
				node, "NetworkReady", corev1.ConditionUnknown,
			)
			Expect(status).To(Equal(corev1.ConditionFalse))
			Expect(ok).To(BeTrue())

			// Test missing condition
			status, ok = readinessController.getConditionStatus(
				node, "StorageReady", corev1.ConditionUnknown,
			)
			Expect(status).To(Equal(corev1.ConditionUnknown))
			Expect(ok).To(BeFalse())

			// Test missing condition with a non-Unknown default — condition is absent so
			// conditionFound=false, but the returned status equals the supplied default.
			status, ok = readinessController.getConditionStatus(
				node, "NewCondition", corev1.ConditionTrue,
			)
			Expect(status).To(Equal(corev1.ConditionTrue))
			Expect(ok).To(BeFalse())
		})

		It("should detect taints correctly", func() {
			node := &corev1.Node{
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{
						{Key: "readiness.k8s.io/test-key", Effect: corev1.TaintEffectNoSchedule, Value: "test-value"},
						{Key: "readiness.k8s.io/another-key", Effect: corev1.TaintEffectNoExecute},
					},
				},
			}

			taintSpec := corev1.Taint{
				Key:    "readiness.k8s.io/test-key",
				Effect: corev1.TaintEffectNoSchedule,
			}

			hasTaint := readinessController.hasTaintBySpec(node, taintSpec)
			Expect(hasTaint).To(BeTrue())

			// Test non-existent taint
			nonExistentTaint := corev1.Taint{
				Key:    "readiness.k8s.io/missing-key",
				Effect: corev1.TaintEffectNoSchedule,
			}
			hasTaint = readinessController.hasTaintBySpec(node, nonExistentTaint)
			Expect(hasTaint).To(BeFalse())
		})

		It("should check rule applicability correctly", func() {
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{
							"node-role.kubernetes.io/worker": "",
						},
					},
				},
			}

			// Node that matches
			matchingNode := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"node-role.kubernetes.io/worker": "",
					},
				},
			}

			applies := readinessController.ruleAppliesTo(ctx, rule, matchingNode)
			Expect(applies).To(BeTrue())

			// Node that doesn't match
			nonMatchingNode := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"node-role.kubernetes.io/control-plane": "",
					},
				},
			}

			applies = readinessController.ruleAppliesTo(ctx, rule, nonMatchingNode)
			Expect(applies).To(BeFalse())

			// Rule without selector should apply to all nodes
			ruleWithoutSelector := &nodereadinessiov1alpha1.NodeReadinessRule{
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{},
			}

			applies = readinessController.ruleAppliesTo(ctx, ruleWithoutSelector, nonMatchingNode)
			Expect(applies).To(BeTrue())
		})

		It("should handle bootstrap completion tracking", func() {
			nodeName := "bootstrap-test-node"
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name: "bootstrap-test-rule",
					UID:  types.UID("11111111-1111-1111-1111-111111111111"),
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Taint: corev1.Taint{Key: "readiness.k8s.io/bootstrap-test", Effect: corev1.TaintEffectNoSchedule},
				},
			}

			// Initially not completed
			completed := readinessController.isBootstrapCompleted(ctx, nodeName, rule.Name, rule.GetUID())
			Expect(completed).To(BeFalse())

			// Create a node for testing
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: nodeName,
				},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, node) }()

			// Mark as completed
			Expect(readinessController.markBootstrapCompleted(ctx, nodeName, rule)).To(Succeed())

			// Should now be completed
			Eventually(func() bool {
				return readinessController.isBootstrapCompleted(ctx, nodeName, rule.Name, rule.GetUID())
			}).Should(BeTrue())
		})

		It("should return false when context is cancelled", func() {
			nodeName := "bootstrap-ctx-test-node"
			ruleName := "bootstrap-ctx-test-rule"
			ruleUID := types.UID("22222222-2222-2222-2222-222222222222")

			// Create a node with the UID-based bootstrap annotation already set
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: nodeName,
					Annotations: map[string]string{
						bootstrapAnnotationKey(ruleUID): `{"rule-name":"bootstrap-ctx-test-rule"}`,
					},
				},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, node) }()

			// Verify it returns true with a valid context
			Expect(readinessController.isBootstrapCompleted(ctx, nodeName, ruleName, ruleUID)).To(BeTrue())

			// A cancelled context should cause the Get to fail, returning false
			cancelledCtx, cancel := context.WithCancel(ctx)
			cancel()
			Expect(readinessController.isBootstrapCompleted(cancelledCtx, nodeName, ruleName, ruleUID)).To(BeFalse())
		})

		It("should set bootstrap annotation via patch in markBootstrapCompleted", func() {
			nodeName := "bootstrap-patch-test-node"
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name: "bootstrap-patch-test-rule",
					UID:  types.UID("33333333-3333-3333-3333-333333333333"),
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Taint: corev1.Taint{Key: "readiness.k8s.io/bootstrap-patch-test", Effect: corev1.TaintEffectNoSchedule},
				},
			}

			// Create a node with existing annotations that should be preserved
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: nodeName,
					Annotations: map[string]string{
						"existing-annotation": "should-be-preserved",
					},
				},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, node) }()

			// Mark bootstrap completed
			Expect(readinessController.markBootstrapCompleted(ctx, nodeName, rule)).To(Succeed())

			// Verify UID-based annotation was added and existing annotation is preserved
			Eventually(func(g Gomega) {
				updatedNode := &corev1.Node{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, updatedNode)).To(Succeed())
				g.Expect(updatedNode.Annotations).To(HaveKey(
					bootstrapAnnotationKey(rule.GetUID())))
				g.Expect(updatedNode.Annotations[bootstrapAnnotationKey(rule.GetUID())]).To(
					ContainSubstring(rule.Name))
				g.Expect(updatedNode.Annotations).To(HaveKeyWithValue(
					"existing-annotation", "should-be-preserved"))
			}).Should(Succeed())
		})

		It("should increment bootstrap completed metric only when newly marked", func() {
			nodeName := "bootstrap-metric-test-node"
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name: "bootstrap-metric-test-rule",
					UID:  types.UID("44444444-4444-4444-4444-444444444444"),
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Taint: corev1.Taint{Key: "readiness.k8s.io/bootstrap-metric-test", Effect: corev1.TaintEffectNoSchedule},
				},
			}

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: nodeName,
				},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, node) }()

			counter := metrics.BootstrapCompleted.WithLabelValues(rule.Name)
			before := counterValue(counter)

			Expect(readinessController.markBootstrapCompleted(ctx, nodeName, rule)).To(Succeed())
			Expect(readinessController.markBootstrapCompleted(ctx, nodeName, rule)).To(Succeed())

			Expect(counterValue(counter)).To(Equal(before + 1))
		})

		It("should refuse to mark bootstrap completed while the rule's taint is on the node", func() {
			nodeName := "bootstrap-defer-test-node"
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name: "bootstrap-defer-test-rule",
					UID:  types.UID("55555555-5555-5555-5555-555555555555"),
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Taint: corev1.Taint{Key: "readiness.k8s.io/bootstrap-defer-test", Effect: corev1.TaintEffectNoSchedule},
				},
			}

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: nodeName},
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{
						{Key: "readiness.k8s.io/bootstrap-defer-test", Effect: corev1.TaintEffectNoSchedule},
					},
				},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, node) }()

			// Marking must be deferred: completion with the bootstrap taint still
			// present would orphan the taint forever.
			Expect(readinessController.markBootstrapCompleted(ctx, nodeName, rule)).To(Succeed())

			updatedNode := &corev1.Node{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, updatedNode)).To(Succeed())
			Expect(updatedNode.Annotations).NotTo(HaveKey(bootstrapAnnotationKey(rule.GetUID())))

			// Once the taint is gone, marking succeeds.
			updatedNode.Spec.Taints = nil
			Expect(k8sClient.Update(ctx, updatedNode)).To(Succeed())

			Expect(readinessController.markBootstrapCompleted(ctx, nodeName, rule)).To(Succeed())

			Eventually(func() map[string]string {
				recheckedNode := &corev1.Node{}
				_ = k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, recheckedNode)
				return recheckedNode.Annotations
			}).Should(HaveKey(bootstrapAnnotationKey(rule.GetUID())))
		})

		It("should remove the taint and write the completion annotation in a single patch", func() {
			nodeName := "bootstrap-atomic-test-node"
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name: "bootstrap-atomic-test-rule",
					UID:  types.UID("66666666-6666-6666-6666-666666666666"),
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Taint: corev1.Taint{Key: "readiness.k8s.io/bootstrap-atomic-test", Effect: corev1.TaintEffectNoSchedule},
				},
			}

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: nodeName},
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{
						{Key: "readiness.k8s.io/bootstrap-atomic-test", Effect: corev1.TaintEffectNoSchedule},
						{Key: "other-controller/taint", Effect: corev1.TaintEffectNoSchedule},
					},
				},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, node) }()

			counter := metrics.BootstrapCompleted.WithLabelValues(rule.Name)
			before := counterValue(counter)

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())
			Expect(readinessController.removeTaintAndCompleteBootstrap(ctx, node, rule)).To(Succeed())

			// Taint gone, annotation present, unrelated taint preserved.
			// (envtest's admission plugins may add taints of their own, e.g.
			// node.kubernetes.io/not-ready, so assert by key.)
			updatedNode := &corev1.Node{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, updatedNode)).To(Succeed())
			Expect(readinessController.hasTaintBySpec(updatedNode, rule.Spec.Taint)).To(BeFalse())
			Expect(updatedNode.Annotations).To(HaveKey(bootstrapAnnotationKey(rule.GetUID())))
			taintKeys := make([]string, 0, len(updatedNode.Spec.Taints))
			for _, t := range updatedNode.Spec.Taints {
				taintKeys = append(taintKeys, t.Key)
			}
			Expect(taintKeys).To(ContainElement("other-controller/taint"))

			Expect(counterValue(counter)).To(Equal(before + 1))

			// A second call is a no-op and does not double-count the metric.
			Expect(readinessController.removeTaintAndCompleteBootstrap(ctx, node, rule)).To(Succeed())
			Expect(counterValue(counter)).To(Equal(before + 1))
		})

		It("should observe bootstrap duration metric exactly once on taint removal", func() {
			ruleName := "bootstrap-duration-metric-rule"
			nodeName := "bootstrap-duration-metric-node"
			taintKey := "readiness.k8s.io/bootstrap-duration-test"

			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       ruleName,
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					Taint: corev1.Taint{
						Key:    taintKey,
						Effect: corev1.TaintEffectNoSchedule,
					},
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{"env": "bootstrap-duration"},
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeBootstrapOnly,
				},
			}
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, rule) }()

			transitionTime := metav1.NewTime(time.Now().Add(5 * time.Second))
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   nodeName,
					Labels: map[string]string{"env": "bootstrap-duration"},
				},
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{
						{Key: taintKey, Effect: corev1.TaintEffectNoSchedule},
					},
				},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, node) }()

			Eventually(func() error {
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node); err != nil {
					return err
				}
				node.Status.Conditions = []corev1.NodeCondition{
					{
						Type:               "Ready",
						Status:             corev1.ConditionTrue,
						LastTransitionTime: transitionTime,
					},
				}
				return k8sClient.Status().Update(ctx, node)
			}, time.Second*5, time.Millisecond*100).Should(Succeed())

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ruleName}, rule)).To(Succeed())

			histogram := metrics.BootstrapDuration.WithLabelValues(ruleName).(prometheus.Histogram)
			before := histogramSampleCount(histogram)

			Expect(readinessController.evaluateRuleForNode(ctx, rule, node)).To(Succeed())

			Expect(histogramSampleCount(histogram)).To(Equal(before + 1))
		})
	})

	Context("when a new rule is created", func() {
		var node *corev1.Node
		var rule *nodereadinessiov1alpha1.NodeReadinessRule

		BeforeEach(func() {
			node = &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "node1", Labels: map[string]string{"app": "backend"}},
				Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: "DBReady", Status: corev1.ConditionFalse}}},
			}
			rule = &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "db-rule",
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions:      []nodereadinessiov1alpha1.ConditionRequirement{{Type: "DBReady", RequiredStatus: corev1.ConditionTrue}},
					Taint:           corev1.Taint{Key: "readiness.k8s.io/db-unready", Effect: corev1.TaintEffectNoSchedule},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
					NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{"app": "backend"}},
				},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
		})

		AfterEach(func() {
			Expect(k8sClient.Delete(ctx, node)).To(Succeed())
			Expect(k8sClient.Delete(ctx, rule)).To(Succeed())
		})

		It("should evaluate the rule against existing nodes and add taints if necessary", func() {
			// Create the rule
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())

			// Reconcile the rule
			_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "db-rule"}})
			Expect(err).NotTo(HaveOccurred())

			// Verify that the taint has been added to the node
			Eventually(func() bool {
				updatedNode := &corev1.Node{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: "node1"}, updatedNode); err != nil {
					return false
				}
				for _, taint := range updatedNode.Spec.Taints {
					if taint.Key == rule.Spec.Taint.Key && taint.Effect == rule.Spec.Taint.Effect {
						return true
					}
				}
				return false
			}, time.Second*5).Should(BeTrue())

			// Verify the status of the rule
			Eventually(func() []string {
				updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
				_ = k8sClient.Get(ctx, types.NamespacedName{Name: "db-rule"}, updatedRule)
				return updatedRule.Status.AppliedNodes
			}, time.Second*5).Should(ContainElement("node1"))
		})
	})

	Context("when an existing rule is updated", func() {
		var rule *nodereadinessiov1alpha1.NodeReadinessRule

		BeforeEach(func() {
			rule = &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "metadata-gen-test-rule",
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/metadata-gen-test-taint",
						Effect: corev1.TaintEffectNoSchedule,
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{
							"node-role.kubernetes.io/worker": "",
						},
					},
				},
			}

			Expect(k8sClient.Create(ctx, rule)).To(Succeed())

			_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "metadata-gen-test-rule"},
			})
			Expect(err).NotTo(HaveOccurred())
		})

		AfterEach(func() {
			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: "metadata-gen-test-rule"}, updatedRule); err == nil {
				updatedRule.Finalizers = nil
				_ = k8sClient.Update(ctx, updatedRule)
				_ = k8sClient.Delete(ctx, updatedRule)
			}

			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: "metadata-gen-test-rule"}, &nodereadinessiov1alpha1.NodeReadinessRule{})
				return apierrors.IsNotFound(err)
			}, time.Second*10).Should(BeTrue())
		})

		It("should not update ObservedGeneration for metadata-only changes", func() {
			createdRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "metadata-gen-test-rule"}, createdRule)).To(Succeed())
			initialObservedGeneration := createdRule.Status.ObservedGeneration
			initialGeneration := createdRule.Generation

			patch := client.MergeFrom(createdRule.DeepCopy())
			createdRule.Labels = map[string]string{"test-label": "value"}
			Expect(k8sClient.Patch(ctx, createdRule, patch)).To(Succeed())

			_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "metadata-gen-test-rule"},
			})
			Expect(err).NotTo(HaveOccurred())

			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "metadata-gen-test-rule"}, updatedRule)).To(Succeed())

			Expect(updatedRule.Generation).To(Equal(initialGeneration))
			Expect(updatedRule.Status.ObservedGeneration).To(Equal(initialObservedGeneration))
		})
	})

	Context("when a new node is added", func() {
		var rule *nodereadinessiov1alpha1.NodeReadinessRule
		var newNode *corev1.Node

		BeforeEach(func() {
			rule = &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "new-node-rule",
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions:      []nodereadinessiov1alpha1.ConditionRequirement{{Type: "TestReady", RequiredStatus: corev1.ConditionTrue}},
					Taint:           corev1.Taint{Key: "readiness.k8s.io/test-unready", Effect: corev1.TaintEffectNoSchedule},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
					NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{"node-group": "new-workers"}},
				},
			}
			newNode = &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "new-node",
					Labels: map[string]string{"node-group": "new-workers"},
				},
				Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: "TestReady", Status: corev1.ConditionFalse}}},
			}
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
		})

		AfterEach(func() {
			Expect(k8sClient.Delete(ctx, rule)).To(Succeed())
			Expect(k8sClient.Delete(ctx, newNode)).To(Succeed())
		})

		It("should trigger reconciliation for existing rules", func() {
			// Create the new node, which should trigger the watch
			Expect(k8sClient.Create(ctx, newNode)).To(Succeed())

			// Add the rule to the cache
			readinessController.updateRuleCache(ctx, rule)

			// Manually trigger rule reconciliation to simulate watch behavior
			_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "new-node-rule"},
			})
			Expect(err).NotTo(HaveOccurred())

			// Verify that the rule's status is updated to include the new node
			Eventually(func() []string {
				updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: "new-node-rule"}, updatedRule)
				if err != nil {
					return nil
				}
				return updatedRule.Status.AppliedNodes
			}, time.Second*5, time.Millisecond*250).Should(ContainElement("new-node"))

			// Verify that the new node gets tainted
			Eventually(func() bool {
				updatedNode := &corev1.Node{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: "new-node"}, updatedNode)
				if err != nil {
					return false
				}
				for _, taint := range updatedNode.Spec.Taints {
					if taint.Key == rule.Spec.Taint.Key {
						return true
					}
				}
				return false
			}, time.Second*10, time.Millisecond*250).Should(BeTrue())
		})
	})

	Context("when a rule is deleted", func() {
		var rule *nodereadinessiov1alpha1.NodeReadinessRule
		var testNode *corev1.Node

		BeforeEach(func() {
			testNode = &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "cleanup-test-node",
					Labels: map[string]string{
						"kubernetes.io/hostname": "cleanup-test-node",
					},
				},
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{
						{Key: "readiness.k8s.io/cleanup-taint", Effect: corev1.TaintEffectNoSchedule, Value: "pending"},
					},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{{Type: "TestReady", Status: corev1.ConditionFalse}},
				},
			}
			rule = &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "cleanup-rule",
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions:      []nodereadinessiov1alpha1.ConditionRequirement{{Type: "TestReady", RequiredStatus: corev1.ConditionTrue}},
					NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/hostname": "cleanup-test-node"}},
					Taint:           corev1.Taint{Key: "readiness.k8s.io/cleanup-taint", Effect: corev1.TaintEffectNoSchedule},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}

			Expect(k8sClient.Create(ctx, testNode)).To(Succeed())
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
		})

		AfterEach(func() {
			_ = k8sClient.Delete(ctx, testNode)
			_ = k8sClient.Delete(ctx, rule)
		})

		It("should remove taints from nodes when rule is deleted", func() {
			// Initial reconcile to add finalizer
			_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "cleanup-rule"}})
			Expect(err).NotTo(HaveOccurred())

			// Verify finalizer was added
			Eventually(func() []string {
				updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
				_ = k8sClient.Get(ctx, types.NamespacedName{Name: "cleanup-rule"}, updatedRule)
				return updatedRule.Finalizers
			}, time.Second*5).Should(ContainElement("readiness.node.x-k8s.io/cleanup-taints"))

			// Verify node still has taint
			updatedNode := &corev1.Node{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "cleanup-test-node"}, updatedNode)).To(Succeed())
			hasTaint := false
			for _, taint := range updatedNode.Spec.Taints {
				if taint.Key == "readiness.k8s.io/cleanup-taint" {
					hasTaint = true
					break
				}
			}
			Expect(hasTaint).To(BeTrue(), "Node should have taint before rule deletion")

			// Delete the rule
			Expect(k8sClient.Delete(ctx, rule)).To(Succeed())

			// Trigger reconciliation to process deletion
			_, err = ruleReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "cleanup-rule"}})
			Expect(err).NotTo(HaveOccurred())

			// Verify taint is removed from node
			Eventually(func() bool {
				updatedNode := &corev1.Node{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: "cleanup-test-node"}, updatedNode); err != nil {
					return false
				}
				for _, taint := range updatedNode.Spec.Taints {
					if taint.Key == "readiness.k8s.io/cleanup-taint" {
						return false // Taint still exists
					}
				}
				return true // Taint removed
			}, time.Second*10).Should(BeTrue(), "Taint should be removed after rule deletion")

			// Verify rule is actually deleted (finalizer removed)
			Eventually(func() bool {
				deletedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: "cleanup-rule"}, deletedRule)
				return err != nil && client.IgnoreNotFound(err) == nil
			}, time.Second*10).Should(BeTrue(), "Rule should be fully deleted")
		})
	})

	Context("when a node is deleted", func() {
		var rule *nodereadinessiov1alpha1.NodeReadinessRule
		var node1, node2 *corev1.Node

		BeforeEach(func() {
			rule = &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "delete-node-rule",
					Finalizers: []string{finalizerName}},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{{Type: "Ready", RequiredStatus: corev1.ConditionTrue}},
					NodeSelector: metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{
							{
								Key:      "kubernetes.io/hostname",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{"node1", "node2"},
							},
						},
					},
					Taint:           corev1.Taint{Key: "readiness.k8s.io/unready", Effect: corev1.TaintEffectNoSchedule},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}
			node1 = &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1", Labels: map[string]string{"kubernetes.io/hostname": "node1"}}}
			node2 = &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node2", Labels: map[string]string{"kubernetes.io/hostname": "node2"}}}

			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			Expect(k8sClient.Create(ctx, node1)).To(Succeed())
			Expect(k8sClient.Create(ctx, node2)).To(Succeed())
		})

		AfterEach(func() {
			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: "delete-node-rule"}, updatedRule); err == nil {
				updatedRule.Finalizers = nil
				_ = k8sClient.Update(ctx, updatedRule)
				_ = k8sClient.Delete(ctx, updatedRule)
			}

			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: "delete-node-rule"}, &nodereadinessiov1alpha1.NodeReadinessRule{})
				return apierrors.IsNotFound(err)
			}, time.Second*10).Should(BeTrue())

			// node1 is already deleted in the test
			_ = k8sClient.Delete(ctx, node2)
		})

		It("should remove the node from the rule's status", func() {
			// Initial reconcile to populate status
			_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "delete-node-rule"}})
			Expect(err).NotTo(HaveOccurred())

			Eventually(func() int {
				updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
				_ = k8sClient.Get(ctx, types.NamespacedName{Name: "delete-node-rule"}, updatedRule)
				return len(updatedRule.Status.NodeEvaluations)
			}, time.Second*5).Should(Equal(2))

			// Delete node1
			Expect(k8sClient.Delete(ctx, node1)).To(Succeed())

			// Reconcile again to trigger cleanup
			_, err = ruleReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "delete-node-rule"}})
			Expect(err).NotTo(HaveOccurred())

			// Verify node1 is removed from status
			Eventually(func() bool {
				updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
				_ = k8sClient.Get(ctx, types.NamespacedName{Name: "delete-node-rule"}, updatedRule)
				for _, eval := range updatedRule.Status.NodeEvaluations {
					if eval.NodeName == "node1" {
						return false
					}
				}
				return true
			}, time.Second*5).Should(BeTrue())

			// Verify node2 is still in status
			Eventually(func() bool {
				updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
				_ = k8sClient.Get(ctx, types.NamespacedName{Name: "delete-node-rule"}, updatedRule)
				for _, eval := range updatedRule.Status.NodeEvaluations {
					if eval.NodeName == "node2" {
						return true
					}
				}
				return false
			}, time.Second*5).Should(BeTrue())
		})

		It("removes failedNodes entries for deleted nodes", func() {
			_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "delete-node-rule"}})
			Expect(err).NotTo(HaveOccurred())

			Eventually(func() int {
				updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
				_ = k8sClient.Get(ctx, types.NamespacedName{Name: "delete-node-rule"}, updatedRule)
				return len(updatedRule.Status.NodeEvaluations)
			}, time.Second*5).Should(Equal(2))

			seededRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "delete-node-rule"}, seededRule)).To(Succeed())
			statusPatch := client.MergeFrom(seededRule.DeepCopy())
			seededRule.Status.FailedNodes = append(seededRule.Status.FailedNodes, nodereadinessiov1alpha1.NodeFailure{
				NodeName:           "node1",
				Reason:             "EvaluationError",
				Message:            "test failure",
				LastEvaluationTime: metav1.Now(),
			})
			Expect(k8sClient.Status().Patch(ctx, seededRule, statusPatch)).To(Succeed())

			Eventually(func() bool {
				updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
				_ = k8sClient.Get(ctx, types.NamespacedName{Name: "delete-node-rule"}, updatedRule)
				for _, f := range updatedRule.Status.FailedNodes {
					if f.NodeName == "node1" {
						return true
					}
				}
				return false
			}, time.Second*5).Should(BeTrue())
			verifyRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "delete-node-rule"}, verifyRule)).To(Succeed())
			for _, f := range verifyRule.Status.FailedNodes {
				Expect(f.NodeName).NotTo(Equal("node2"), "setup should not add a failure for node2")
			}

			Expect(k8sClient.Delete(ctx, node1)).To(Succeed())

			_, err = ruleReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "delete-node-rule"}})
			Expect(err).NotTo(HaveOccurred())

			Eventually(func() bool {
				updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
				_ = k8sClient.Get(ctx, types.NamespacedName{Name: "delete-node-rule"}, updatedRule)
				for _, f := range updatedRule.Status.FailedNodes {
					if f.NodeName == "node1" {
						return false
					}
				}
				return true
			}, time.Second*5).Should(BeTrue())
			patchedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "delete-node-rule"}, patchedRule)).To(Succeed())
			for _, f := range patchedRule.Status.FailedNodes {
				Expect(f.NodeName).NotTo(Equal("node2"), "cleanup should not introduce a failure for node2")
			}
		})
	})

	Context("when a rule's nodeSelector is modified", func() {
		var rule *nodereadinessiov1alpha1.NodeReadinessRule
		var prodNode, devNode *corev1.Node

		BeforeEach(func() {
			prodNode = &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "prod-node",
					Labels: map[string]string{"env": "prod"},
				},
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{
						{Key: selectorChangeTaintKey, Effect: corev1.TaintEffectNoSchedule, Value: "pending"},
					},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{{Type: "TestReady", Status: corev1.ConditionFalse}},
				},
			}

			devNode = &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "dev-node",
					Labels: map[string]string{"env": "dev"},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{{Type: "TestReady", Status: corev1.ConditionFalse}},
				},
			}

			rule = &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "selector-change-rule",
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "TestReady", RequiredStatus: corev1.ConditionTrue},
					},
					Taint:           corev1.Taint{Key: selectorChangeTaintKey, Effect: corev1.TaintEffectNoSchedule},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{"env": "prod"},
					},
				},
			}

			Expect(k8sClient.Create(ctx, prodNode)).To(Succeed())
			Expect(k8sClient.Create(ctx, devNode)).To(Succeed())
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
		})

		AfterEach(func() {
			_ = k8sClient.Delete(ctx, prodNode)
			_ = k8sClient.Delete(ctx, devNode)
			_ = k8sClient.Delete(ctx, rule)
		})

		It("should reject attempts to change the nodeSelector (immutable)", func() {
			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "selector-change-rule"}, updatedRule)).To(Succeed())
			updatedRule.Spec.NodeSelector = metav1.LabelSelector{
				MatchLabels: map[string]string{"env": "dev"},
			}
			err := k8sClient.Update(ctx, updatedRule)
			By(fmt.Sprintf("CEL X-validation rejection error: %v", err))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("nodeSelector is immutable"))
		})
	})

	Context("when attempting to modify immutable fields", func() {
		var rule *nodereadinessiov1alpha1.NodeReadinessRule

		BeforeEach(func() {
			rule = &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name: "immutability-test-rule",
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/immutable",
						Effect: corev1.TaintEffectNoSchedule,
						Value:  "test-value",
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeBootstrapOnly,
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{"test": "immutable"},
					},
				},
			}
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
		})

		AfterEach(func() {
			_ = k8sClient.Delete(ctx, rule)
		})

		It("should reject attempts to change taint.key", func() {
			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "immutability-test-rule"}, updatedRule)).To(Succeed())
			updatedRule.Spec.Taint.Key = "readiness.k8s.io/different-key"
			err := k8sClient.Update(ctx, updatedRule)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("taint key is immutable"))
		})

		It("should reject attempts to change taint.effect", func() {
			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "immutability-test-rule"}, updatedRule)).To(Succeed())
			updatedRule.Spec.Taint.Effect = corev1.TaintEffectNoExecute
			err := k8sClient.Update(ctx, updatedRule)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("taint effect is immutable"))
		})

		It("should reject attempts to change taint.value", func() {
			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "immutability-test-rule"}, updatedRule)).To(Succeed())
			updatedRule.Spec.Taint.Value = "different-value"
			err := k8sClient.Update(ctx, updatedRule)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("taint value is immutable"))
		})

		It("should reject attempts to change conditions", func() {
			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "immutability-test-rule"}, updatedRule)).To(Succeed())
			updatedRule.Spec.Conditions = []nodereadinessiov1alpha1.ConditionRequirement{
				{Type: "DiskPressure", RequiredStatus: corev1.ConditionFalse},
			}
			err := k8sClient.Update(ctx, updatedRule)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("conditions is immutable"))
		})

		It("should reject attempts to change enforcementMode", func() {
			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "immutability-test-rule"}, updatedRule)).To(Succeed())
			updatedRule.Spec.EnforcementMode = nodereadinessiov1alpha1.EnforcementModeContinuous
			err := k8sClient.Update(ctx, updatedRule)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("enforcementMode is immutable"))
		})

		It("should reject attempts to change conditionPolicy", func() {
			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "immutability-test-rule"}, updatedRule)).To(Succeed())
			updatedRule.Spec.ConditionPolicy = nodereadinessiov1alpha1.ConditionPolicyAnyOf
			err := k8sClient.Update(ctx, updatedRule)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("conditionPolicy is immutable"))
		})
	})

	Context("CEL Validation for anyOf and defaultStatus", func() {
		It("should reject rule creation when conditionPolicy is anyOf and defaultStatus is set", func() {
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: "cel-test-reject-anyof-defaultstatus"},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
					Taint:           corev1.Taint{Key: "readiness.k8s.io/cel-test", Effect: corev1.TaintEffectNoSchedule},
					ConditionPolicy: nodereadinessiov1alpha1.ConditionPolicyAnyOf,
					NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{"foo": "bar"}},
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "TestReady", RequiredStatus: corev1.ConditionTrue, DefaultStatus: corev1.ConditionFalse},
					},
				},
			}
			err := k8sClient.Create(ctx, rule)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("defaultStatus is not supported when conditionPolicy is anyOf"))
		})

		It("should allow rule creation when conditionPolicy is anyOf and defaultStatus is omitted", func() {
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: "cel-test-allow-anyof-no-defaultstatus"},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
					Taint:           corev1.Taint{Key: "readiness.k8s.io/cel-test", Effect: corev1.TaintEffectNoSchedule},
					ConditionPolicy: nodereadinessiov1alpha1.ConditionPolicyAnyOf,
					NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{"foo": "bar"}},
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "TestReady", RequiredStatus: corev1.ConditionTrue},
					},
				},
			}
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			_ = k8sClient.Delete(ctx, rule)
		})

		It("should allow rule creation when conditionPolicy is allOf and defaultStatus is set", func() {
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: "cel-test-allow-allof-defaultstatus"},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
					Taint:           corev1.Taint{Key: "readiness.k8s.io/cel-test", Effect: corev1.TaintEffectNoSchedule},
					ConditionPolicy: nodereadinessiov1alpha1.ConditionPolicyAllOf,
					NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{"foo": "bar"}},
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "TestReady", RequiredStatus: corev1.ConditionTrue, DefaultStatus: corev1.ConditionFalse},
					},
				},
			}
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			_ = k8sClient.Delete(ctx, rule)
		})

		It("should allow rule creation when conditionPolicy is omitted and defaultStatus is set", func() {
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: "cel-test-allow-omitted-policy-defaultstatus"},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
					Taint:           corev1.Taint{Key: "readiness.k8s.io/cel-test", Effect: corev1.TaintEffectNoSchedule},
					NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{"foo": "bar"}},
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "TestReady", RequiredStatus: corev1.ConditionTrue, DefaultStatus: corev1.ConditionFalse},
					},
				},
			}
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			_ = k8sClient.Delete(ctx, rule)
		})
	})

	Context("CEL Validation for bootstrap-only constraints", func() {
		It("should reject rule creation when enforcementMode is bootstrap-only and defaultStatus is set", func() {
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: "cel-test-reject-bootstrap-defaultstatus"},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeBootstrapOnly,
					Taint:           corev1.Taint{Key: "readiness.k8s.io/cel-test", Effect: corev1.TaintEffectNoSchedule},
					NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{"foo": "bar"}},
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "TestReady", RequiredStatus: corev1.ConditionTrue, DefaultStatus: corev1.ConditionFalse},
					},
				},
			}
			err := k8sClient.Create(ctx, rule)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("defaultStatus should not be used with bootstrap-only enforcementMode"))
		})

		It("should reject rule creation when enforcementMode is bootstrap-only and conditionPolicy is anyOf", func() {
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: "cel-test-reject-bootstrap-anyof"},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeBootstrapOnly,
					Taint:           corev1.Taint{Key: "readiness.k8s.io/cel-test", Effect: corev1.TaintEffectNoSchedule},
					ConditionPolicy: nodereadinessiov1alpha1.ConditionPolicyAnyOf,
					NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{"foo": "bar"}},
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "TestReady", RequiredStatus: corev1.ConditionTrue},
					},
				},
			}
			err := k8sClient.Create(ctx, rule)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("anyOf conditionPolicy is not supported with bootstrap-only enforcementMode"))
		})
	})

	Context("CEL Validation for taint value format", func() {
		It("should reject rule creation when taint.value contains invalid characters", func() {
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: "cel-test-reject-invalid-taint-value"},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/cel-test",
						Effect: corev1.TaintEffectNoSchedule,
						Value:  "not a valid value!",
					},
					NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{"foo": "bar"}},
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "TestReady", RequiredStatus: corev1.ConditionTrue},
					},
				},
			}
			err := k8sClient.Create(ctx, rule)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("taint value must consist of alphanumeric characters"))
		})

		It("should allow rule creation when taint.value is empty or valid format", func() {
			for i, val := range []string{"", "valid-value", "valid.value_123", "value"} {
				rule := &nodereadinessiov1alpha1.NodeReadinessRule{
					ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("cel-test-allow-taint-val-%d", i)},
					Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
						EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
						Taint: corev1.Taint{
							Key:    "readiness.k8s.io/cel-test",
							Effect: corev1.TaintEffectNoSchedule,
							Value:  val,
						},
						NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{"foo": "bar"}},
						Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
							{Type: "TestReady", RequiredStatus: corev1.ConditionTrue},
						},
					},
				}
				Expect(k8sClient.Create(ctx, rule)).To(Succeed())
				_ = k8sClient.Delete(ctx, rule)
			}
		})
	})

	Context("when existing rule is updated", func() {
		var rule *nodereadinessiov1alpha1.NodeReadinessRule
		var node *corev1.Node

		BeforeEach(func() {
			node = &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "observed-gen-test-node",
					Labels: map[string]string{"app": "test"},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "Ready", Status: corev1.ConditionTrue},
					},
				},
			}

			rule = &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "observed-gen-test-rule",
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/observed-gen-test-taint",
						Effect: corev1.TaintEffectNoSchedule,
					},
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{"app": "test"},
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}

			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
		})

		AfterEach(func() {
			_ = k8sClient.Delete(ctx, node)

			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: "observed-gen-test-rule"}, updatedRule); err == nil {
				updatedRule.Finalizers = nil
				_ = k8sClient.Update(ctx, updatedRule)
				_ = k8sClient.Delete(ctx, updatedRule)
			}

			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: "observed-gen-test-rule"}, &nodereadinessiov1alpha1.NodeReadinessRule{})
				return apierrors.IsNotFound(err)
			}, time.Second*10).Should(BeTrue())
		})

		It("should set ObservedGeneration to match rule Generation after reconciliation", func() {
			By("Running initial reconciliation")
			_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "observed-gen-test-rule"},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying ObservedGeneration matches Generation")
			Eventually(func() bool {
				updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: "observed-gen-test-rule"}, updatedRule); err != nil {
					return false
				}
				return updatedRule.Status.ObservedGeneration == updatedRule.Generation
			}, time.Second*5).Should(BeTrue(), "ObservedGeneration should match Generation")
		})

		It("should update ObservedGeneration when spec changes", func() {
			By("Running initial reconciliation")
			_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "observed-gen-test-rule"},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Getting initial generation")
			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "observed-gen-test-rule"}, updatedRule)).To(Succeed())
			initialGeneration := updatedRule.Generation
			Expect(updatedRule.Status.ObservedGeneration).To(Equal(initialGeneration))

			By("Updating rule spec to trigger generation increment")
			updatedRule.Spec.Taint.Value = "new-value"
			Expect(k8sClient.Update(ctx, updatedRule)).To(Succeed())

			By("Running reconciliation after spec change")
			Eventually(func() error {
				_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: types.NamespacedName{Name: "observed-gen-test-rule"},
				})
				return err
			}, time.Second*5).Should(Succeed())

			By("Verifying ObservedGeneration updated to new Generation")
			Eventually(func() bool {
				latestRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: "observed-gen-test-rule"}, latestRule); err != nil {
					return false
				}
				return latestRule.Status.ObservedGeneration == latestRule.Generation &&
					latestRule.Generation > initialGeneration
			}, time.Second*5).Should(BeTrue(), "ObservedGeneration should update when Generation changes")
		})

		It("should not update ObservedGeneration for metadata-only changes", func() {
			By("Running initial reconciliation")
			_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "observed-gen-test-rule"},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Getting initial generation and observedGeneration")
			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "observed-gen-test-rule"}, updatedRule)).To(Succeed())
			initialGeneration := updatedRule.Generation
			initialObservedGeneration := updatedRule.Status.ObservedGeneration
			Expect(initialObservedGeneration).To(Equal(initialGeneration))

			By("Updating only metadata (adding annotation)")
			updatedRule.Annotations = map[string]string{"test": "value"}
			Expect(k8sClient.Update(ctx, updatedRule)).To(Succeed())

			By("Verifying Generation did not change")
			Eventually(func() int64 {
				latestRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
				_ = k8sClient.Get(ctx, types.NamespacedName{Name: "observed-gen-test-rule"}, latestRule)
				return latestRule.Generation
			}, time.Second*2).Should(Equal(initialGeneration), "Generation should not change for metadata updates")

			By("Running reconciliation after metadata change")
			_, err = ruleReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "observed-gen-test-rule"},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying ObservedGeneration remains unchanged")
			latestRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "observed-gen-test-rule"}, latestRule)).To(Succeed())
			Expect(latestRule.Status.ObservedGeneration).To(Equal(initialObservedGeneration),
				"ObservedGeneration should not change when Generation doesn't change")
		})
	})

	Context("when applied nodes for a rule are changed", func() {
		var rule *nodereadinessiov1alpha1.NodeReadinessRule
		var node1, node2, node3 *corev1.Node

		BeforeEach(func() {
			node1 = &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "applied-node-1",
					Labels: map[string]string{"group": "applied"},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{{Type: "Ready", Status: corev1.ConditionTrue}},
				},
			}
			node2 = &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "applied-node-2",
					Labels: map[string]string{"group": "applied"},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{{Type: "Ready", Status: corev1.ConditionFalse}},
				},
			}
			node3 = &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "applied-node-3",
					Labels: map[string]string{"group": "other"},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{{Type: "Ready", Status: corev1.ConditionTrue}},
				},
			}

			rule = &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "applied-nodes-rule",
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/applied-test-taint",
						Effect: corev1.TaintEffectNoSchedule,
					},
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{"group": "applied"},
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}

			Expect(k8sClient.Create(ctx, node1)).To(Succeed())
			Expect(k8sClient.Create(ctx, node2)).To(Succeed())
			Expect(k8sClient.Create(ctx, node3)).To(Succeed())
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
		})

		AfterEach(func() {
			_ = k8sClient.Delete(ctx, node1)
			_ = k8sClient.Delete(ctx, node2)
			_ = k8sClient.Delete(ctx, node3)

			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: "applied-nodes-rule"}, updatedRule); err == nil {
				updatedRule.Finalizers = nil
				_ = k8sClient.Update(ctx, updatedRule)
				_ = k8sClient.Delete(ctx, updatedRule)
			}

			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: "applied-nodes-rule"}, &nodereadinessiov1alpha1.NodeReadinessRule{})
				return apierrors.IsNotFound(err)
			}, time.Second*10).Should(BeTrue())
		})

		It("should list only nodes matching the selector in AppliedNodes", func() {
			By("Running reconciliation")
			_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "applied-nodes-rule"},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying AppliedNodes contains only matching nodes")
			Eventually(func() []string {
				updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
				_ = k8sClient.Get(ctx, types.NamespacedName{Name: "applied-nodes-rule"}, updatedRule)
				return updatedRule.Status.AppliedNodes
			}, time.Second*5).Should(And(
				ContainElement("applied-node-1"),
				ContainElement("applied-node-2"),
				Not(ContainElement("applied-node-3")),
			), "AppliedNodes should only contain nodes matching selector")
		})

		It("should have matching NodeEvaluations for all AppliedNodes", func() {
			By("Running reconciliation")
			_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "applied-nodes-rule"},
			})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying NodeEvaluations exist for all AppliedNodes")
			Eventually(func() bool {
				updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: "applied-nodes-rule"}, updatedRule); err != nil {
					return false
				}

				for _, appliedNode := range updatedRule.Status.AppliedNodes {
					found := false
					for _, eval := range updatedRule.Status.NodeEvaluations {
						if eval.NodeName == appliedNode {
							found = true
							break
						}
					}
					if !found {
						return false
					}
				}
				return len(updatedRule.Status.AppliedNodes) > 0
			}, time.Second*5).Should(BeTrue(), "All AppliedNodes should have corresponding NodeEvaluations")
		})
	})

	Context("when evaluation fails for a node", func() {
		It("should not include the failed node in appliedNodes and include in failedNodes", func() {
			failNode := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "fail-path-node",
					Labels: map[string]string{"fail-path": "true"},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "Ready", Status: corev1.ConditionFalse},
					},
				},
			}
			Expect(k8sClient.Create(ctx, failNode)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, failNode) }()

			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: "fail-path-rule"},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					Taint:           corev1.Taint{Key: "readiness.k8s.io/fail-path-taint", Effect: corev1.TaintEffectNoSchedule},
					NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{"fail-path": "true"}},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}

			errClient := &errorInjectingClient{
				Client:        k8sClient,
				failNodeNames: map[string]bool{"fail-path-node": true},
			}
			failController := &RuleReadinessController{
				Client:        errClient,
				Scheme:        scheme,
				clientset:     fakeClientset,
				ruleCache:     make(map[string]*nodereadinessiov1alpha1.NodeReadinessRule),
				EventRecorder: events.NewFakeRecorder(10),
			}

			nodeList := &corev1.NodeList{Items: []corev1.Node{*failNode}}
			_, err := failController.processAllNodesForRule(ctx, rule, nodeList)
			Expect(err).To(MatchError(ContainSubstring("fail-path-node")))

			Expect(rule.Status.AppliedNodes).NotTo(ContainElement("fail-path-node"))

			failedNames := make([]string, 0, len(rule.Status.FailedNodes))
			for _, f := range rule.Status.FailedNodes {
				failedNames = append(failedNames, f.NodeName)
			}
			Expect(failedNames).To(ContainElement("fail-path-node"))
		})

		It("should remove stale failedNodes entry when evaluation succeeds and include the node in appliedNodes", func() {
			successNode := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "stale-recovery-node",
					Labels: map[string]string{"stale-recovery": "true"},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "Ready", Status: corev1.ConditionTrue},
					},
				},
			}
			Expect(k8sClient.Create(ctx, successNode)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, successNode) }()

			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: "stale-recovery-rule"},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					Taint:           corev1.Taint{Key: "readiness.k8s.io/stale-recovery-taint", Effect: corev1.TaintEffectNoSchedule},
					NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{"stale-recovery": "true"}},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
				Status: nodereadinessiov1alpha1.NodeReadinessRuleStatus{
					FailedNodes: []nodereadinessiov1alpha1.NodeFailure{
						{
							NodeName:           "stale-recovery-node",
							Reason:             "EvaluationError",
							Message:            "stale from previous reconcile",
							LastEvaluationTime: metav1.Now(),
						},
					},
				},
			}

			successController := &RuleReadinessController{
				Client:        k8sClient,
				Scheme:        scheme,
				clientset:     fakeClientset,
				ruleCache:     make(map[string]*nodereadinessiov1alpha1.NodeReadinessRule),
				EventRecorder: events.NewFakeRecorder(10),
			}

			nodeList := &corev1.NodeList{Items: []corev1.Node{*successNode}}
			_, err := successController.processAllNodesForRule(ctx, rule, nodeList)
			Expect(err).NotTo(HaveOccurred())

			Expect(rule.Status.AppliedNodes).To(ContainElement("stale-recovery-node"))

			failedNames := make([]string, 0, len(rule.Status.FailedNodes))
			for _, f := range rule.Status.FailedNodes {
				failedNames = append(failedNames, f.NodeName)
			}
			Expect(failedNames).NotTo(ContainElement("stale-recovery-node"))
		})
	})

	Context("ConditionPolicy", func() {
		var (
			anyOfNode *corev1.Node
			rule      *nodereadinessiov1alpha1.NodeReadinessRule
		)

		BeforeEach(func() {
			anyOfNode = &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "anyof-test-node",
					Labels: map[string]string{"anyof-test": "true"},
				},
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{
						{Key: "readiness.k8s.io/condition-policy", Effect: corev1.TaintEffectNoSchedule},
					},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "gpu.example.com/HardwareDriverReady", Status: corev1.ConditionTrue},
						{Type: "gpu.example.com/SoftwareFallbackReady", Status: corev1.ConditionFalse},
					},
				},
			}

			rule = &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: "anyof-rule-removes-taint"},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					ConditionPolicy: nodereadinessiov1alpha1.ConditionPolicyAnyOf,
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "gpu.example.com/HardwareDriverReady", RequiredStatus: corev1.ConditionTrue},
						{Type: "gpu.example.com/SoftwareFallbackReady", RequiredStatus: corev1.ConditionTrue},
					},
					Taint:           corev1.Taint{Key: "readiness.k8s.io/condition-policy", Effect: corev1.TaintEffectNoSchedule},
					NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{"anyof-test": "true"}},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}
		})

		It("anyOf: removes taint when at least one condition is satisfied", func() {
			readinessController.updateRuleCache(ctx, rule)

			Expect(k8sClient.Create(ctx, anyOfNode)).To(Succeed())
			defer func() { Expect(k8sClient.Delete(ctx, anyOfNode)).To(Succeed()) }()
			Expect(readinessController.evaluateRuleForNode(ctx, rule, anyOfNode)).To(Succeed())

			// Taint should have been removed because HardwareDriverReady=True satisfies anyOf
			Expect(readinessController.hasTaintBySpec(anyOfNode, rule.Spec.Taint)).To(BeFalse())

			// conditionResults in status should reflect actual observed values
			eval := readinessController.getPreviousNodeEvaluation(rule, anyOfNode.Name)
			Expect(eval).NotTo(BeNil())
			Expect(eval.ConditionResults).To(HaveLen(2))
		})

		It("anyOf: adds taint when no conditions are satisfied", func() {
			rule.Name = "anyof-rule-adds-taint"
			// Node has no taint; controller should add one
			anyOfNode.Spec.Taints = nil
			anyOfNode.Status.Conditions[0].Status = corev1.ConditionFalse

			readinessController.updateRuleCache(ctx, rule)

			Expect(k8sClient.Create(ctx, anyOfNode)).To(Succeed())
			defer func() { Expect(k8sClient.Delete(ctx, anyOfNode)).To(Succeed()) }()
			Expect(readinessController.evaluateRuleForNode(ctx, rule, anyOfNode)).To(Succeed())

			// Taint should have been added because neither condition is satisfied
			Expect(readinessController.hasTaintBySpec(anyOfNode, rule.Spec.Taint)).To(BeTrue())
		})

		It("allOf (explicit): adds taint when not all conditions are satisfied", func() {
			rule.Name = "allof-explicit-rule"
			rule.Spec.ConditionPolicy = nodereadinessiov1alpha1.ConditionPolicyAllOf

			// Node has no taint; controller should add one
			anyOfNode.Spec.Taints = nil

			readinessController.updateRuleCache(ctx, rule)

			Expect(k8sClient.Create(ctx, anyOfNode)).To(Succeed())
			defer func() { Expect(k8sClient.Delete(ctx, anyOfNode)).To(Succeed()) }()
			Expect(readinessController.evaluateRuleForNode(ctx, rule, anyOfNode)).To(Succeed())

			// Taint should have been added because SoftwareFallbackReady is still False
			Expect(readinessController.hasTaintBySpec(anyOfNode, rule.Spec.Taint)).To(BeTrue())
		})
		It("allOf (explicit): removes taint when all conditions are satisfied", func() {
			rule.Name = "allof-explicit-removes-taint"
			rule.Spec.ConditionPolicy = nodereadinessiov1alpha1.ConditionPolicyAllOf

			// Set both conditions to True to satisfy allOf
			anyOfNode.Status.Conditions[1].Status = corev1.ConditionTrue

			readinessController.updateRuleCache(ctx, rule)

			Expect(k8sClient.Create(ctx, anyOfNode)).To(Succeed())
			defer func() { Expect(k8sClient.Delete(ctx, anyOfNode)).To(Succeed()) }()
			Expect(readinessController.evaluateRuleForNode(ctx, rule, anyOfNode)).To(Succeed())

			// Taint should be removed because all conditions are satisfied
			Expect(readinessController.hasTaintBySpec(anyOfNode, rule.Spec.Taint)).To(BeFalse())
		})
	})

	Context("concurrent status writes between RuleReconciler and NodeReconciler", func() {
		var testScheme *runtime.Scheme

		BeforeEach(func() {
			testScheme = runtime.NewScheme()
			Expect(corev1.AddToScheme(testScheme)).To(Succeed())
			Expect(nodereadinessiov1alpha1.AddToScheme(testScheme)).To(Succeed())
		})

		It("should not discard a NodeReconciler-written evaluation for a node outside the RuleReconciler sweep", func() {
			nodeA := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "concurrent-node-a", Labels: map[string]string{"role": "worker"}},
				Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: "Ready", Status: corev1.ConditionTrue}}},
			}
			nodeB := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "concurrent-node-b", Labels: map[string]string{"role": "worker"}},
				Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: "Ready", Status: corev1.ConditionTrue}}},
			}

			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: "concurrent-status-rule"},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					Taint:           corev1.Taint{Key: "readiness.k8s.io/concurrent-test", Effect: corev1.TaintEffectNoSchedule},
					NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{"role": "worker"}},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}

			fc := fakeclient.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(nodeA, nodeB, rule).
				WithStatusSubresource(rule).
				Build()

			controller := &RuleReadinessController{
				Client:        fc,
				Scheme:        testScheme,
				clientset:     fake.NewSimpleClientset(),
				ruleCache:     make(map[string]*nodereadinessiov1alpha1.NodeReadinessRule),
				EventRecorder: events.NewFakeRecorder(10),
			}
			controller.updateRuleCache(ctx, rule)

			// Simulate RuleReconciler starting a sweep from a nodeList snapshot that
			// only knows about node-a (e.g. node-b joined after the snapshot was taken).
			staleNodeList := &corev1.NodeList{Items: []corev1.Node{*nodeA}}
			delta, err := controller.processAllNodesForRule(ctx, rule, staleNodeList)
			Expect(err).NotTo(HaveOccurred())

			// While that sweep is "in flight", NodeReconciler independently reconciles
			// node-b and persists its own evaluation into the same rule's status.
			Expect(controller.processNodeAgainstAllRules(ctx, nodeB)).To(Succeed())

			afterConcurrentWrite := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(fc.Get(ctx, types.NamespacedName{Name: rule.Name}, afterConcurrentWrite)).To(Succeed())
			Expect(findNodeEvaluation(afterConcurrentWrite.Status.NodeEvaluations, "concurrent-node-b")).
				NotTo(BeNil(), "NodeReconciler should have persisted an evaluation for node-b")

			// RuleReconciler now finishes its (stale) sweep and patches the rule status.
			Expect(controller.updateRuleStatus(ctx, rule, delta)).To(Succeed())

			final := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(fc.Get(ctx, types.NamespacedName{Name: rule.Name}, final)).To(Succeed())

			Expect(findNodeEvaluation(final.Status.NodeEvaluations, "concurrent-node-a")).NotTo(BeNil(),
				"node-a's freshly computed evaluation should be present")
			Expect(findNodeEvaluation(final.Status.NodeEvaluations, "concurrent-node-b")).NotTo(BeNil(),
				"node-b's evaluation, written concurrently by NodeReconciler outside this sweep, must not be discarded")
		})

		It("should retry updateRuleStatus on a genuine conflict instead of silently clobbering it", func() {
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "conflict-node", Labels: map[string]string{"role": "worker"}},
				Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: "Ready", Status: corev1.ConditionTrue}}},
			}

			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: "conflict-rule"},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					Taint:           corev1.Taint{Key: "readiness.k8s.io/conflict-test", Effect: corev1.TaintEffectNoSchedule},
					NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{"role": "worker"}},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}

			var patchCount atomic.Int32

			fc := fakeclient.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(node, rule).
				WithStatusSubresource(rule).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if r, ok := obj.(*nodereadinessiov1alpha1.NodeReadinessRule); ok && r.Name == "conflict-rule" && patchCount.Add(1) == 1 {
							// Simulate a concurrent NodeReconciler write for a different
							// node landing in between our Get and our Patch.
							current := &nodereadinessiov1alpha1.NodeReadinessRule{}
							Expect(c.Get(ctx, types.NamespacedName{Name: r.Name}, current)).To(Succeed())
							current.Status.NodeEvaluations = append(current.Status.NodeEvaluations, nodereadinessiov1alpha1.NodeEvaluation{
								NodeName:    "conflict-other-node",
								TaintStatus: nodereadinessiov1alpha1.TaintStatusAbsent,
							})
							Expect(c.Status().Update(ctx, current)).To(Succeed())
						}
						return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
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

			nodeList := &corev1.NodeList{Items: []corev1.Node{*node}}
			delta, err := controller.processAllNodesForRule(ctx, rule, nodeList)
			Expect(err).NotTo(HaveOccurred())

			Expect(controller.updateRuleStatus(ctx, rule, delta)).To(Succeed())
			Expect(patchCount.Load()).To(BeNumerically(">=", 2),
				"the first patch attempt should hit a conflict and force a retry")

			final := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(fc.Get(ctx, types.NamespacedName{Name: rule.Name}, final)).To(Succeed())
			Expect(findNodeEvaluation(final.Status.NodeEvaluations, "conflict-node")).NotTo(BeNil())
			Expect(findNodeEvaluation(final.Status.NodeEvaluations, "conflict-other-node")).NotTo(BeNil(),
				"the concurrently-written evaluation must survive the retried patch")
		})
	})

	Context("when reconciliation fails", func() {
		It("should return an empty result with no RequeueAfter alongside the error", func() {
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "error-reconcile-rule",
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/error-test",
						Effect: corev1.TaintEffectNoSchedule,
					},
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{"role": "worker"},
					},
				},
			}

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "worker-node",
					Labels: map[string]string{"role": "worker"},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "Ready", Status: corev1.ConditionTrue},
					},
				},
			}

			fc := fakeclient.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(node, rule).
				WithStatusSubresource(rule).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						return fmt.Errorf("injected status patch failure")
					},
				}).
				Build()

			controller := &RuleReadinessController{
				Client:        fc,
				Scheme:        scheme,
				clientset:     fake.NewSimpleClientset(),
				ruleCache:     make(map[string]*nodereadinessiov1alpha1.NodeReadinessRule),
				EventRecorder: events.NewFakeRecorder(10),
			}

			reconciler := &RuleReconciler{
				Client:     fc,
				Scheme:     scheme,
				Controller: controller,
			}

			res, err := reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: rule.Name},
			})
			Expect(err).To(HaveOccurred())
			Expect(res).To(Equal(reconcile.Result{}))
			Expect(res.RequeueAfter).To(Equal(time.Duration(0)))
		})

		It("should persist failedNodes and return the error when a node evaluation fails", func() {
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "eval-error-reconcile-rule",
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/eval-error-test",
						Effect: corev1.TaintEffectNoSchedule,
					},
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{"role": "eval-error"},
					},
				},
			}

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "eval-error-node",
					Labels: map[string]string{"role": "eval-error"},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "Ready", Status: corev1.ConditionFalse},
					},
				},
			}

			fc := fakeclient.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(node, rule).
				WithStatusSubresource(rule).
				Build()
			errClient := &errorInjectingClient{
				Client:        fc,
				failNodeNames: map[string]bool{"eval-error-node": true},
			}

			controller := &RuleReadinessController{
				Client:        errClient,
				Scheme:        scheme,
				clientset:     fake.NewSimpleClientset(),
				ruleCache:     make(map[string]*nodereadinessiov1alpha1.NodeReadinessRule),
				EventRecorder: events.NewFakeRecorder(10),
			}

			reconciler := &RuleReconciler{
				Client:     errClient,
				Scheme:     scheme,
				Controller: controller,
			}

			res, err := reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: rule.Name},
			})
			Expect(err).To(MatchError(ContainSubstring("eval-error-node")))
			Expect(res).To(Equal(reconcile.Result{}))

			final := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(fc.Get(ctx, types.NamespacedName{Name: rule.Name}, final)).To(Succeed())
			failedNames := make([]string, 0, len(final.Status.FailedNodes))
			for _, f := range final.Status.FailedNodes {
				failedNames = append(failedNames, f.NodeName)
			}
			Expect(failedNames).To(ContainElement("eval-error-node"),
				"status should be persisted before the evaluation error is returned")
		})
	})

	Context("Metric: failures_total (reason=AnnotationPatchFailed)", func() {
		It("should increment counter when annotation write fails", func() {
			ruleName := "bce-error-rule"
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: ruleName, UID: types.UID("33333333-3333-3333-3333-333333333333")},
			}

			before := counterValue(metrics.Failures.WithLabelValues(ruleName, string(metrics.FailureReasonAnnotationPatchFailed)))

			Expect(readinessController.markBootstrapCompleted(ctx, "nonexistent-node-for-bce-test", rule)).NotTo(Succeed())

			Expect(counterValue(metrics.Failures.WithLabelValues(ruleName, string(metrics.FailureReasonAnnotationPatchFailed)))).To(Equal(before + 1))
		})

		It("should not increment counter on successful annotation write", func() {
			nodeName := "bce-success-node"
			ruleName := "bce-success-rule"
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: ruleName, UID: types.UID("44444444-4444-4444-4444-444444444444")},
			}

			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, node) }()

			before := counterValue(metrics.Failures.WithLabelValues(ruleName, string(metrics.FailureReasonAnnotationPatchFailed)))

			Expect(readinessController.markBootstrapCompleted(ctx, nodeName, rule)).To(Succeed())

			Expect(counterValue(metrics.Failures.WithLabelValues(ruleName, string(metrics.FailureReasonAnnotationPatchFailed)))).To(Equal(before))
		})
	})

	Context("Metric: bootstrap_hold_duration_seconds", func() {
		const (
			nrcTaintKey = "readiness.k8s.io/nrc-duration-taint"
		)

		newBootstrapOnlyRule := func(name, labelKey string) *nodereadinessiov1alpha1.NodeReadinessRule {
			return &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       name,
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions:      []nodereadinessiov1alpha1.ConditionRequirement{{Type: "Ready", RequiredStatus: corev1.ConditionTrue}},
					Taint:           corev1.Taint{Key: nrcTaintKey, Effect: corev1.TaintEffectNoSchedule},
					NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{labelKey: "true"}},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeBootstrapOnly,
				},
			}
		}

		// taintAppliedAtIsZero reports whether TaintAppliedAt is unset for nodeName.
		taintAppliedAtIsZero := func(rule *nodereadinessiov1alpha1.NodeReadinessRule, nodeName string) bool {
			for i := range rule.Status.NodeEvaluations {
				if rule.Status.NodeEvaluations[i].NodeName == nodeName {
					return rule.Status.NodeEvaluations[i].TaintAppliedAt.IsZero()
				}
			}
			return true
		}

		// taintObservedAtIsZero reports whether TaintObservedAt is unset for nodeName.
		taintObservedAtIsZero := func(rule *nodereadinessiov1alpha1.NodeReadinessRule, nodeName string) bool {
			for i := range rule.Status.NodeEvaluations {
				if rule.Status.NodeEvaluations[i].NodeName == nodeName {
					return rule.Status.NodeEvaluations[i].TaintObservedAt.IsZero()
				}
			}
			return true
		}

		It("should stamp TaintAppliedAt in status when NRC adds a taint", func() {
			ruleName := "nrc-dur-stamp-rule"
			nodeName := "nrc-dur-stamp-node"
			labelKey := "nrc-dur-stamp"

			rule := newBootstrapOnlyRule(ruleName, labelKey)
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, rule) }()

			// Node without taint, condition NOT satisfied
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   nodeName,
					Labels: map[string]string{labelKey: "true"},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "Ready", Status: corev1.ConditionFalse},
					},
				},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, node) }()

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ruleName}, rule)).To(Succeed())
			Expect(readinessController.evaluateRuleForNode(ctx, rule, node)).To(Succeed())

			Expect(taintAppliedAtIsZero(rule, nodeName)).To(BeFalse())
		})

		It("should emit a histogram observation when bootstrap completes with a TaintAppliedAt anchor", func() {
			ruleName := "nrc-dur-observe-rule"
			nodeName := "nrc-dur-observe-node"
			labelKey := "nrc-dur-observe"

			rule := newBootstrapOnlyRule(ruleName, labelKey)
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, rule) }()

			// Node without taint, condition NOT satisfied
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   nodeName,
					Labels: map[string]string{labelKey: "true"},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "Ready", Status: corev1.ConditionFalse},
					},
				},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, node) }()

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ruleName}, rule)).To(Succeed())
			Expect(readinessController.evaluateRuleForNode(ctx, rule, node)).To(Succeed())

			Expect(taintAppliedAtIsZero(rule, nodeName)).To(BeFalse())

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())
			node.Status.Conditions = []corev1.NodeCondition{
				{Type: "Ready", Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(time.Now().Add(2 * time.Second))},
			}
			Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())

			histogram := metrics.BootstrapHoldDuration.WithLabelValues(ruleName, "controller").(prometheus.Histogram)
			before := histogramSampleCount(histogram)

			Expect(readinessController.evaluateRuleForNode(ctx, rule, node)).To(Succeed())

			Expect(histogramSampleCount(histogram)).To(Equal(before + 1))
		})

		It("should not re-observe the histogram when the taint is manually re-added after bootstrap already completed", func() {
			ruleName := "nrc-dur-readd-rule"
			nodeName := "nrc-dur-readd-node"
			labelKey := "nrc-dur-readd"

			rule := newBootstrapOnlyRule(ruleName, labelKey)
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, rule) }()

			// Node without taint, condition NOT satisfied
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   nodeName,
					Labels: map[string]string{labelKey: "true"},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "Ready", Status: corev1.ConditionFalse},
					},
				},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, node) }()

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ruleName}, rule)).To(Succeed())
			Expect(readinessController.evaluateRuleForNode(ctx, rule, node)).To(Succeed())

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())
			node.Status.Conditions = []corev1.NodeCondition{
				{Type: "Ready", Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(time.Now().Add(2 * time.Second))},
			}
			Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())

			histogram := metrics.BootstrapHoldDuration.WithLabelValues(ruleName, "controller").(prometheus.Histogram)
			before := histogramSampleCount(histogram)

			Expect(readinessController.evaluateRuleForNode(ctx, rule, node)).To(Succeed())
			Expect(histogramSampleCount(histogram)).To(Equal(before + 1))

			afterFirstCompletion := histogramSampleCount(histogram)

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())
			node.Spec.Taints = append(node.Spec.Taints, corev1.Taint{Key: nrcTaintKey, Effect: corev1.TaintEffectNoSchedule})
			Expect(k8sClient.Update(ctx, node)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())

			Expect(readinessController.evaluateRuleForNode(ctx, rule, node)).To(Succeed())

			Expect(histogramSampleCount(histogram)).To(Equal(afterFirstCompletion))
		})

		It("should stamp TaintObservedAt when adopting a pre-existing taint", func() {
			ruleName := "nrc-dur-adopt-rule"
			nodeName := "nrc-dur-adopt-node"
			labelKey := "nrc-dur-adopt"

			rule := newBootstrapOnlyRule(ruleName, labelKey)
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, rule) }()

			// Node already has the taint, condition NOT satisfied
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   nodeName,
					Labels: map[string]string{labelKey: "true"},
				},
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{
						{Key: nrcTaintKey, Effect: corev1.TaintEffectNoSchedule},
					},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "Ready", Status: corev1.ConditionFalse},
					},
				},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, node) }()

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ruleName}, rule)).To(Succeed())
			Expect(readinessController.evaluateRuleForNode(ctx, rule, node)).To(Succeed())

			Expect(taintAppliedAtIsZero(rule, nodeName)).To(BeTrue())
			Expect(taintObservedAtIsZero(rule, nodeName)).To(BeFalse())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())
			node.Status.Conditions = []corev1.NodeCondition{
				{Type: "Ready", Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(time.Now().Add(2 * time.Second))},
			}
			Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())

			appliedHistogram := metrics.BootstrapHoldDuration.WithLabelValues(ruleName, "controller").(prometheus.Histogram)
			appliedBefore := histogramSampleCount(appliedHistogram)
			adoptedHistogram := metrics.BootstrapHoldDuration.WithLabelValues(ruleName, "adopted").(prometheus.Histogram)
			adoptedBefore := histogramSampleCount(adoptedHistogram)

			Expect(readinessController.evaluateRuleForNode(ctx, rule, node)).To(Succeed())

			Expect(taintAppliedAtIsZero(rule, nodeName)).To(BeTrue())
			Expect(histogramSampleCount(appliedHistogram)).To(Equal(appliedBefore))
			Expect(histogramSampleCount(adoptedHistogram)).To(Equal(adoptedBefore + 1))
		})

		It("should stamp TaintObservedAt when a taint appears after the first evaluation", func() {
			ruleName := "nrc-dur-adopt-later-rule"
			nodeName := "nrc-dur-adopt-later-node"
			labelKey := "nrc-dur-adopt-later"

			rule := newBootstrapOnlyRule(ruleName, labelKey)
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, rule) }()

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   nodeName,
					Labels: map[string]string{labelKey: "true"},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "Ready", Status: corev1.ConditionFalse},
					},
				},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, node) }()

			// The taint is added externally after the first evaluation.
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ruleName}, rule)).To(Succeed())
			rule.Status.NodeEvaluations = []nodereadinessiov1alpha1.NodeEvaluation{
				{
					NodeName: nodeName,
					ConditionResults: []nodereadinessiov1alpha1.ConditionEvaluationResult{
						{
							Type:           "Ready",
							CurrentStatus:  corev1.ConditionFalse,
							RequiredStatus: corev1.ConditionTrue,
							DefaultStatus:  corev1.ConditionUnknown,
						},
					},
					TaintStatus:        nodereadinessiov1alpha1.TaintStatusAbsent,
					LastEvaluationTime: metav1.Now(),
				},
			}
			Expect(k8sClient.Status().Update(ctx, rule)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ruleName}, rule)).To(Succeed())
			Expect(readinessController.getPreviousNodeEvaluation(rule, nodeName)).NotTo(BeNil(),
				"precondition: isFirstEvaluation must be false for the reconcile below")

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())
			node.Spec.Taints = append(node.Spec.Taints, corev1.Taint{Key: nrcTaintKey, Effect: corev1.TaintEffectNoSchedule})
			Expect(k8sClient.Update(ctx, node)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())

			Expect(readinessController.evaluateRuleForNode(ctx, rule, node)).To(Succeed())

			Expect(taintAppliedAtIsZero(rule, nodeName)).To(BeTrue())
			Expect(taintObservedAtIsZero(rule, nodeName)).To(BeFalse())

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())
			node.Status.Conditions = []corev1.NodeCondition{
				{Type: "Ready", Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(time.Now().Add(2 * time.Second))},
			}
			Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())

			appliedHistogram := metrics.BootstrapHoldDuration.WithLabelValues(ruleName, "controller").(prometheus.Histogram)
			appliedBefore := histogramSampleCount(appliedHistogram)
			adoptedHistogram := metrics.BootstrapHoldDuration.WithLabelValues(ruleName, "adopted").(prometheus.Histogram)
			adoptedBefore := histogramSampleCount(adoptedHistogram)

			Expect(readinessController.evaluateRuleForNode(ctx, rule, node)).To(Succeed())

			Expect(taintAppliedAtIsZero(rule, nodeName)).To(BeTrue())
			Expect(histogramSampleCount(appliedHistogram)).To(Equal(appliedBefore))
			Expect(histogramSampleCount(adoptedHistogram)).To(Equal(adoptedBefore + 1))
		})

		It("should not re-observe an adopted taint after bootstrap completes", func() {
			ruleName := "nrc-dur-adopt-readd-rule"
			nodeName := "nrc-dur-adopt-readd-node"
			labelKey := "nrc-dur-adopt-readd"

			rule := newBootstrapOnlyRule(ruleName, labelKey)
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, rule) }()

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   nodeName,
					Labels: map[string]string{labelKey: "true"},
				},
				Spec: corev1.NodeSpec{
					Taints: []corev1.Taint{
						{Key: nrcTaintKey, Effect: corev1.TaintEffectNoSchedule},
					},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "Ready", Status: corev1.ConditionFalse},
					},
				},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, node) }()

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ruleName}, rule)).To(Succeed())
			Expect(readinessController.evaluateRuleForNode(ctx, rule, node)).To(Succeed())

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())
			node.Status.Conditions = []corev1.NodeCondition{
				{Type: "Ready", Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(time.Now().Add(2 * time.Second))},
			}
			Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())

			histogram := metrics.BootstrapHoldDuration.WithLabelValues(ruleName, "adopted").(prometheus.Histogram)
			before := histogramSampleCount(histogram)

			Expect(readinessController.evaluateRuleForNode(ctx, rule, node)).To(Succeed())
			Expect(histogramSampleCount(histogram)).To(Equal(before + 1))

			afterFirstCompletion := histogramSampleCount(histogram)

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())
			node.Spec.Taints = append(node.Spec.Taints, corev1.Taint{Key: nrcTaintKey, Effect: corev1.TaintEffectNoSchedule})
			Expect(k8sClient.Update(ctx, node)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())

			Expect(readinessController.evaluateRuleForNode(ctx, rule, node)).To(Succeed())

			Expect(histogramSampleCount(histogram)).To(Equal(afterFirstCompletion))
		})

		It("should NOT stamp TaintAppliedAt for a Continuous mode rule", func() {
			ruleName := "nrc-dur-continuous-rule"
			nodeName := "nrc-dur-continuous-node"
			labelKey := "nrc-dur-continuous"

			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name:       ruleName,
					Finalizers: []string{finalizerName},
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions:      []nodereadinessiov1alpha1.ConditionRequirement{{Type: "Ready", RequiredStatus: corev1.ConditionTrue}},
					Taint:           corev1.Taint{Key: nrcTaintKey, Effect: corev1.TaintEffectNoSchedule},
					NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{labelKey: "true"}},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
				},
			}
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, rule) }()

			// Node without taint, condition NOT satisfied.
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   nodeName,
					Labels: map[string]string{labelKey: "true"},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "Ready", Status: corev1.ConditionFalse},
					},
				},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, node) }()

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ruleName}, rule)).To(Succeed())
			Expect(readinessController.evaluateRuleForNode(ctx, rule, node)).To(Succeed())

			Expect(taintAppliedAtIsZero(rule, nodeName)).To(BeTrue())
		})

		It("should use LastTransitionTime to calculate BootstrapHoldDuration", func() {
			ruleName := "nrc-dur-clock-anchor-rule"
			nodeName := "nrc-dur-clock-anchor-node"
			labelKey := "nrc-dur-clock-anchor"

			rule := newBootstrapOnlyRule(ruleName, labelKey)
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, rule) }()

			// Node without taint, condition NOT satisfied.
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   nodeName,
					Labels: map[string]string{labelKey: "true"},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "Ready", Status: corev1.ConditionFalse},
					},
				},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, node) }()

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ruleName}, rule)).To(Succeed())
			Expect(readinessController.evaluateRuleForNode(ctx, rule, node)).To(Succeed())
			Expect(taintAppliedAtIsZero(rule, nodeName)).To(BeFalse())

			// Backdate TaintAppliedAt to verify the duration uses LastTransitionTime
			backdated := metav1.NewTime(time.Now().Add(-1 * time.Hour))
			for i := range rule.Status.NodeEvaluations {
				if rule.Status.NodeEvaluations[i].NodeName == nodeName {
					rule.Status.NodeEvaluations[i].TaintAppliedAt = backdated
				}
			}

			transitionTime := metav1.NewTime(backdated.Add(2 * time.Second))
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())
			node.Status.Conditions = []corev1.NodeCondition{
				{Type: "Ready", Status: corev1.ConditionTrue, LastTransitionTime: transitionTime},
			}
			Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())

			histogram := metrics.BootstrapHoldDuration.WithLabelValues(ruleName, "controller").(prometheus.Histogram)
			sumBefore := histogramSampleSum(histogram)
			countBefore := histogramSampleCount(histogram)

			Expect(readinessController.evaluateRuleForNode(ctx, rule, node)).To(Succeed())

			Expect(histogramSampleCount(histogram)).To(Equal(countBefore + 1))
			observed := histogramSampleSum(histogram) - sumBefore

			Expect(observed).To(BeNumerically(">=", 0))
			Expect(observed).To(BeNumerically("<", 10))
		})

		It("should skip BootstrapHoldDuration when LastTransitionTime is unset", func() {
			ruleName := "nrc-dur-zero-transition-rule"
			nodeName := "nrc-dur-zero-transition-node"
			labelKey := "nrc-dur-zero-transition"

			rule := newBootstrapOnlyRule(ruleName, labelKey)
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, rule) }()

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   nodeName,
					Labels: map[string]string{labelKey: "true"},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: "Ready", Status: corev1.ConditionFalse},
					},
				},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, node) }()

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ruleName}, rule)).To(Succeed())
			Expect(readinessController.evaluateRuleForNode(ctx, rule, node)).To(Succeed())
			Expect(taintAppliedAtIsZero(rule, nodeName)).To(BeFalse())

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())
			node.Status.Conditions = []corev1.NodeCondition{
				{Type: "Ready", Status: corev1.ConditionTrue},
			}
			Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node)).To(Succeed())

			histogram := metrics.BootstrapHoldDuration.WithLabelValues(ruleName, "controller").(prometheus.Histogram)
			before := histogramSampleCount(histogram)

			Expect(readinessController.evaluateRuleForNode(ctx, rule, node)).To(Succeed())

			Expect(histogramSampleCount(histogram)).To(Equal(before))
		})

		It("should clean up BootstrapHoldDuration label values on rule deletion", func() {
			ruleName := "nrc-dur-del-rule"
			labelKey := "nrc-dur-del"

			rule := newBootstrapOnlyRule(ruleName, labelKey)
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())

			metrics.BootstrapHoldDuration.WithLabelValues(ruleName, "controller").Observe(1.0)

			histogram := metrics.BootstrapHoldDuration.WithLabelValues(ruleName, "controller").(prometheus.Histogram)
			Expect(histogramSampleCount(histogram)).To(BeNumerically(">", 0))

			// Trigger reconcile to populate cache, then delete the rule.
			_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: ruleName}})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Delete(ctx, rule)).To(Succeed())

			Eventually(func() bool {
				_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: ruleName}})
				Expect(err).NotTo(HaveOccurred())
				readinessController.ruleCacheMutex.RLock()
				_, exists := readinessController.ruleCache[ruleName]
				readinessController.ruleCacheMutex.RUnlock()
				return !exists
			}).Should(BeTrue())

			// After DeleteLabelValues, GetMetricWith returns a fresh zero value series.
			freshHistogram := metrics.BootstrapHoldDuration.WithLabelValues(ruleName, "controller").(prometheus.Histogram)
			Expect(histogramSampleCount(freshHistogram)).To(Equal(uint64(0)))
		})
	})
})
