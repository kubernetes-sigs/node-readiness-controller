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
	"testing"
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

		It("should reconcile an admitted rule and record observedGeneration", func() {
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

			Eventually(func() int64 {
				updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
				_ = k8sClient.Get(ctx, types.NamespacedName{Name: "test-rule"}, updatedRule)
				return updatedRule.Status.ObservedGeneration
			}, time.Second*5).Should(BeNumerically(">", 0))

			// Cleanup
			Expect(k8sClient.Delete(ctx, rule)).To(Succeed())
		})

		It("should release the finalizer on deletion when no node holds the taint", func() {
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

			// Second reconcile should release the finalizer as no node holds the taint.
			Eventually(func() bool {
				_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: types.NamespacedName{Name: "test-rule-delete"},
				})
				Expect(err).NotTo(HaveOccurred())

				err = k8sClient.Get(ctx, types.NamespacedName{Name: "test-rule-delete"}, &nodereadinessiov1alpha1.NodeReadinessRule{})
				return apierrors.IsNotFound(err)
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

			// Trigger reconciliation manually to simulate CREATE event handling:
			// NodeReconciler enforces the taint, RuleReconciler reports the status.
			_, err := nodeReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "immediate-test-node"},
			})
			Expect(err).NotTo(HaveOccurred())
			_, err = ruleReconciler.Reconcile(ctx, reconcile.Request{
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

				_, err := nodeReconciler.Reconcile(ctx, reconcile.Request{
					NamespacedName: types.NamespacedName{Name: nodeName},
				})
				Expect(err).NotTo(HaveOccurred())
				_, err = ruleReconciler.Reconcile(ctx, reconcile.Request{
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
			admitRule(ctx, rule)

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

			// Create a node for testing
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: nodeName,
				},
			}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, node) }()

			// Initially not completed
			Expect(nodeHasBootstrapAnnotation(node, rule)).To(BeFalse())

			// Mark as completed; the passed node is refreshed with the annotation.
			Expect(readinessController.markBootstrapCompleted(ctx, node, rule)).To(Succeed())

			// Should now be completed, both on the refreshed node and as stored.
			Expect(nodeHasBootstrapAnnotation(node, rule)).To(BeTrue())
			Eventually(func() bool {
				stored := &corev1.Node{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, stored)).To(Succeed())
				return nodeHasBootstrapAnnotation(stored, rule)
			}).Should(BeTrue())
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
			Expect(readinessController.markBootstrapCompleted(ctx, node, rule)).To(Succeed())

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

			Expect(readinessController.markBootstrapCompleted(ctx, node, rule)).To(Succeed())
			Expect(readinessController.markBootstrapCompleted(ctx, node, rule)).To(Succeed())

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
			Expect(readinessController.markBootstrapCompleted(ctx, node, rule)).To(Succeed())

			updatedNode := &corev1.Node{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, updatedNode)).To(Succeed())
			Expect(updatedNode.Annotations).NotTo(HaveKey(bootstrapAnnotationKey(rule.GetUID())))

			// Once the taint is gone, marking succeeds.
			updatedNode.Spec.Taints = nil
			Expect(k8sClient.Update(ctx, updatedNode)).To(Succeed())

			Expect(readinessController.markBootstrapCompleted(ctx, node, rule)).To(Succeed())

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

			// NodeReconciler enforces the taint, RuleReconciler reports the status.
			_, err := nodeReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "node1"}})
			Expect(err).NotTo(HaveOccurred())
			_, err = ruleReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "db-rule"}})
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
			admitRule(ctx, rule)

			// Manually trigger reconciliation to simulate watch behavior
			_, err := nodeReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "new-node"},
			})
			Expect(err).NotTo(HaveOccurred())
			_, err = ruleReconciler.Reconcile(ctx, reconcile.Request{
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

			// NodeReconciler releases the taint of the deleting rule.
			_, err = nodeReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "cleanup-test-node"}})
			Expect(err).NotTo(HaveOccurred())

			// RuleReconciler then drops the finalizer once no node holds the taint.
			Eventually(func() error {
				_, err := ruleReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "cleanup-rule"}})
				return err
			}, time.Second*10).Should(Succeed())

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

		It("should reject attempts to clear taint.value", func() {
			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "immutability-test-rule"}, updatedRule)).To(Succeed())
			updatedRule.Spec.Taint.Value = ""
			err := k8sClient.Update(ctx, updatedRule)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("taint value is immutable"))
			Expect(err.Error()).NotTo(ContainSubstring("no such key"))
		})

		It("should reject attempts to add taint.value when omitted on creation", func() {
			omittedRule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name: "immutability-test-rule-omitted-add",
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/immutable-omitted-add",
						Effect: corev1.TaintEffectNoSchedule,
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeBootstrapOnly,
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{"test": "immutable"},
					},
				},
			}
			Expect(k8sClient.Create(ctx, omittedRule)).To(Succeed())
			defer func() {
				_ = k8sClient.Delete(ctx, omittedRule)
			}()

			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: omittedRule.Name}, updatedRule)).To(Succeed())
			updatedRule.Spec.Taint.Value = "added-value"
			err := k8sClient.Update(ctx, updatedRule)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("taint value is immutable"))
		})

		It("should allow updating mutable fields when taint.value remains omitted", func() {
			omittedRule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{
					Name: "immutability-test-rule-omitted-noop",
				},
				Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
					Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
						{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
					},
					Taint: corev1.Taint{
						Key:    "readiness.k8s.io/immutable-omitted-noop",
						Effect: corev1.TaintEffectNoSchedule,
					},
					EnforcementMode: nodereadinessiov1alpha1.EnforcementModeContinuous,
					DryRun:          true,
					NodeSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{"test": "immutable"},
					},
				},
			}
			Expect(k8sClient.Create(ctx, omittedRule)).To(Succeed())
			defer func() {
				_ = k8sClient.Delete(ctx, omittedRule)
			}()

			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: omittedRule.Name}, updatedRule)).To(Succeed())
			updatedRule.Spec.DryRun = false
			Expect(k8sClient.Update(ctx, updatedRule)).To(Succeed())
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

		It("should reject attempts to change dryRun from omitted to true", func() {
			// dryRun: omitted -> true
			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "immutability-test-rule"}, updatedRule)).To(Succeed())
			updatedRule.Spec.DryRun = true
			err := k8sClient.Update(ctx, updatedRule)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("dryRun cannot be changed from false to true"))
		})

		It("should reject attempts to change dryRun from explicit false to true", func() {
			// dryRun: false -> true
			updatedRule := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "immutability-test-rule"}, updatedRule)).To(Succeed())
			// Merge patch stores an explicit false, as kubectl apply does; the typed client would omit it.
			Expect(k8sClient.Patch(ctx, updatedRule, client.RawPatch(
				types.MergePatchType,
				[]byte(`{"spec":{"dryRun":false}}`),
			))).To(Succeed())

			updatedRule.Spec.DryRun = true
			err := k8sClient.Update(ctx, updatedRule)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("dryRun cannot be changed from false to true"))
		})

		It("should allow changing dryRun from true to explicit false", func() {
			// dryRun: true -> false
			dryRunRule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: "dryrun-true-to-false-rule"},
				Spec:       *rule.Spec.DeepCopy(),
			}
			dryRunRule.Spec.DryRun = true
			Expect(k8sClient.Create(ctx, dryRunRule)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, dryRunRule) }()

			Expect(k8sClient.Patch(ctx, dryRunRule, client.RawPatch(
				types.MergePatchType,
				[]byte(`{"spec":{"dryRun":false}}`),
			))).To(Succeed())
		})

		It("should allow changing dryRun from true to omitted", func() {
			// dryRun: true -> omitted
			dryRunRule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: "dryrun-true-to-omitted-rule"},
				Spec:       *rule.Spec.DeepCopy(),
			}
			dryRunRule.Spec.DryRun = true
			Expect(k8sClient.Create(ctx, dryRunRule)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, dryRunRule) }()

			// null removes the key, as kubectl apply does when the field is deleted from the manifest.
			Expect(k8sClient.Patch(ctx, dryRunRule, client.RawPatch(
				types.MergePatchType,
				[]byte(`{"spec":{"dryRun":null}}`),
			))).To(Succeed())
		})

		It("should allow updating a rule that stays in dry-run", func() {
			// dryRun: true -> true
			dryRunRule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: "dryrun-true-to-true-rule"},
				Spec:       *rule.Spec.DeepCopy(),
			}
			dryRunRule.Spec.DryRun = true
			Expect(k8sClient.Create(ctx, dryRunRule)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, dryRunRule) }()

			// The spec rule runs on every update, including metadata-only ones.
			Expect(k8sClient.Patch(ctx, dryRunRule, client.RawPatch(
				types.MergePatchType,
				[]byte(`{"metadata":{"annotations":{"test":"value"}}}`),
			))).To(Succeed())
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
					DryRun:          true,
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
			updatedRule.Spec.DryRun = false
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
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			admitRule(ctx, rule)
			defer removeRule(ctx, rule)

			Expect(k8sClient.Create(ctx, anyOfNode)).To(Succeed())
			defer func() { Expect(k8sClient.Delete(ctx, anyOfNode)).To(Succeed()) }()
			Expect(readinessController.evaluateRuleForNode(ctx, rule, anyOfNode)).To(Succeed())

			// Taint should have been removed because HardwareDriverReady=True satisfies anyOf
			Expect(readinessController.hasTaintBySpec(anyOfNode, rule.Spec.Taint)).To(BeFalse())
		})

		It("anyOf: adds taint when no conditions are satisfied", func() {
			rule.Name = "anyof-rule-adds-taint"
			// Node has no taint; controller should add one
			anyOfNode.Spec.Taints = nil
			anyOfNode.Status.Conditions[0].Status = corev1.ConditionFalse

			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			admitRule(ctx, rule)
			defer removeRule(ctx, rule)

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

			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			admitRule(ctx, rule)
			defer removeRule(ctx, rule)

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

			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			admitRule(ctx, rule)
			defer removeRule(ctx, rule)

			Expect(k8sClient.Create(ctx, anyOfNode)).To(Succeed())
			defer func() { Expect(k8sClient.Delete(ctx, anyOfNode)).To(Succeed()) }()
			Expect(readinessController.evaluateRuleForNode(ctx, rule, anyOfNode)).To(Succeed())

			// Taint should be removed because all conditions are satisfied
			Expect(readinessController.hasTaintBySpec(anyOfNode, rule.Spec.Taint)).To(BeFalse())
		})
	})

	Context("rule status write", func() {
		It("should retry updateRuleStatus on a genuine conflict and keep the derived status", func() {
			testScheme := runtime.NewScheme()
			Expect(corev1.AddToScheme(testScheme)).To(Succeed())
			Expect(nodereadinessiov1alpha1.AddToScheme(testScheme)).To(Succeed())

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
							// Another writer bumps the resourceVersion between our Get and our Patch.
							current := &nodereadinessiov1alpha1.NodeReadinessRule{}
							Expect(c.Get(ctx, types.NamespacedName{Name: r.Name}, current)).To(Succeed())
							current.Status.AppliedNodes = []string{"someone-else"}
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
				EventRecorder: events.NewFakeRecorder(10),
			}

			nodeList := &corev1.NodeList{Items: []corev1.Node{*node}}
			controller.deriveRuleStatus(rule, nodeList)
			Expect(controller.updateRuleStatus(ctx, rule)).To(Succeed())
			Expect(patchCount.Load()).To(BeNumerically(">=", 2),
				"the first patch attempt should hit a conflict and force a retry")

			final := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(fc.Get(ctx, types.NamespacedName{Name: rule.Name}, final)).To(Succeed())
			Expect(final.Status.AppliedNodes).To(Equal([]string{"conflict-node"}))
			Expect(findNodeEvaluation(final.Status.NodeEvaluations, "conflict-node")).NotTo(BeNil())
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

		It("should return the error from NodeReconciler so the node is retried, and leave the rule status to RuleReconciler", func() {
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
				EventRecorder: events.NewFakeRecorder(10),
			}

			nodeReconciler := &NodeReconciler{
				Client:     errClient,
				Scheme:     scheme,
				Controller: controller,
			}

			res, err := nodeReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: node.Name},
			})
			Expect(err).To(MatchError(ContainSubstring("eval-error-node")))
			Expect(res).To(Equal(reconcile.Result{}))

			final := &nodereadinessiov1alpha1.NodeReadinessRule{}
			Expect(fc.Get(ctx, types.NamespacedName{Name: rule.Name}, final)).To(Succeed())
			Expect(final.Status.FailedNodes).To(BeEmpty(), "NodeReconciler must not write the rule status")
		})

		It("should keep the NRE fresh when one rule fails and another succeeds", func() {
			newRule := func(name, taintKey string) *nodereadinessiov1alpha1.NodeReadinessRule {
				return &nodereadinessiov1alpha1.NodeReadinessRule{
					ObjectMeta: metav1.ObjectMeta{Name: name, Finalizers: []string{finalizerName}},
					Spec: nodereadinessiov1alpha1.NodeReadinessRuleSpec{
						Conditions: []nodereadinessiov1alpha1.ConditionRequirement{
							{Type: "Ready", RequiredStatus: corev1.ConditionTrue},
						},
						Taint:        corev1.Taint{Key: taintKey, Effect: corev1.TaintEffectNoSchedule},
						NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{"role": "partial"}},
					},
				}
			}
			okRule := newRule("partial-a-rule", "readiness.k8s.io/partial-a")
			failingRule := newRule("partial-b-rule", "readiness.k8s.io/partial-b")

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "partial-node", Labels: map[string]string{"role": "partial"}},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{{Type: "Ready", Status: corev1.ConditionFalse}},
				},
			}

			fc := fakeclient.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(node, okRule, failingRule).
				WithStatusSubresource(&nodereadinessiov1alpha1.NodeReadinessEvaluation{}).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						// Fail only the patch that adds the second rule's taint.
						if n, ok := obj.(*corev1.Node); ok {
							for _, t := range n.Spec.Taints {
								if t.Key == failingRule.Spec.Taint.Key {
									return fmt.Errorf("patch failed for node %s", n.Name)
								}
							}
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()

			controller := &RuleReadinessController{
				Client:        fc,
				Scheme:        scheme,
				clientset:     fake.NewSimpleClientset(),
				EventRecorder: events.NewFakeRecorder(10),
				EnableNRE:     true,
			}
			nodeReconciler := &NodeReconciler{Client: fc, Scheme: scheme, Controller: controller}

			_, err := nodeReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: node.Name}})
			Expect(err).To(MatchError(ContainSubstring("partial-node")), "the failure must still be returned for a retry")

			nre := &nodereadinessiov1alpha1.NodeReadinessEvaluation{}
			Expect(fc.Get(ctx, types.NamespacedName{Name: node.Name}, nre)).To(Succeed(),
				"the NRE must be written even though one rule failed")

			byRule := map[string]nodereadinessiov1alpha1.RuleEvaluation{}
			for _, re := range nre.Status.Rules {
				byRule[re.RuleName] = re
			}
			Expect(byRule).To(HaveKey(okRule.Name))
			Expect(byRule[okRule.Name].TaintStatus).To(Equal(nodereadinessiov1alpha1.TaintStatusPresent),
				"the NRE must reflect the taint the succeeding rule just added")
			Expect(byRule).To(HaveKey(failingRule.Name))
			Expect(byRule[failingRule.Name].TaintStatus).To(Equal(nodereadinessiov1alpha1.TaintStatusAbsent))
		})
	})

	Context("Metric: failures_total (reason=AnnotationPatchFailed)", func() {
		It("should increment counter when annotation write fails", func() {
			ruleName := "bce-error-rule"
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: ruleName, UID: types.UID("33333333-3333-3333-3333-333333333333")},
			}

			before := counterValue(metrics.Failures.WithLabelValues(ruleName, string(metrics.FailureReasonAnnotationPatchFailed)))

			missing := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "nonexistent-node-for-bce-test"}}
			Expect(readinessController.markBootstrapCompleted(ctx, missing, rule)).NotTo(Succeed(),
				"the failure must be returned so the node is requeued with backoff")

			Expect(counterValue(metrics.Failures.WithLabelValues(ruleName, string(metrics.FailureReasonAnnotationPatchFailed)))).To(Equal(before + 1))
		})

		It("should refresh the node so later steps observe the new annotation", func() {
			nodeName := "bce-refresh-node"
			rule := &nodereadinessiov1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: "bce-refresh-rule", UID: types.UID("55555555-aaaa-aaaa-aaaa-555555555555")},
			}

			created := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}
			Expect(k8sClient.Create(ctx, created)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, created) }()

			// The caller holds a pre-patch copy of the node.
			stale := created.DeepCopy()
			Expect(stale.Annotations).NotTo(HaveKey(bootstrapAnnotationKey(rule.GetUID())))

			Expect(readinessController.markBootstrapCompleted(ctx, stale, rule)).To(Succeed())

			Expect(stale.Annotations).To(HaveKey(bootstrapAnnotationKey(rule.GetUID())),
				"the caller's node must carry the annotation, as the NRE update reads it afterwards")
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

			Expect(readinessController.markBootstrapCompleted(ctx, node, rule)).To(Succeed())

			Expect(counterValue(metrics.Failures.WithLabelValues(ruleName, string(metrics.FailureReasonAnnotationPatchFailed)))).To(Equal(before))
		})
	})
})

func TestEnsureFinalizer(t *testing.T) {
	const otherFinalizer = "example.com/other"

	t.Run("adds the finalizer to a live rule", func(t *testing.T) {
		g := NewWithT(t)
		stored := &nodereadinessiov1alpha1.NodeReadinessRule{ObjectMeta: metav1.ObjectMeta{Name: "live"}}
		fc := fakeclient.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(stored).Build()
		r := &RuleReconciler{Client: fc}

		rule := stored.DeepCopy()
		added, err := r.ensureFinalizer(t.Context(), rule, finalizerName)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(added).To(BeTrue())
		g.Expect(rule.Finalizers).To(ContainElement(finalizerName))
	})

	t.Run("does not add the finalizer when the rule started deleting after it was read", func(t *testing.T) {
		g := NewWithT(t)
		now := metav1.Now()
		// What the API server holds: the rule is already deleting.
		stored := &nodereadinessiov1alpha1.NodeReadinessRule{ObjectMeta: metav1.ObjectMeta{
			Name: "deleting", DeletionTimestamp: &now, Finalizers: []string{otherFinalizer},
		}}
		fc := fakeclient.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(stored).Build()
		r := &RuleReconciler{Client: fc}

		// What the reconcile read earlier: a live rule, which passes the check before the retry loop.
		stale := &nodereadinessiov1alpha1.NodeReadinessRule{ObjectMeta: metav1.ObjectMeta{Name: "deleting"}}
		added, err := r.ensureFinalizer(t.Context(), stale, finalizerName)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(added).To(BeFalse())

		latest := &nodereadinessiov1alpha1.NodeReadinessRule{}
		g.Expect(fc.Get(t.Context(), types.NamespacedName{Name: "deleting"}, latest)).To(Succeed())
		g.Expect(latest.Finalizers).To(ConsistOf(otherFinalizer), "no finalizer may be added to a deleting rule")
	})
}
