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
	"fmt"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	readinessv1alpha1 "sigs.k8s.io/node-readiness-controller/api/v1alpha1"
)

func TestEvaluateCondition_EffectiveStatus(t *testing.T) {
	const condType = "CustomReady"

	tests := []struct {
		name           string
		nodeConditions []corev1.NodeCondition
		req            readinessv1alpha1.ConditionRequirement
		wantCurrent    corev1.ConditionStatus
		wantEffective  corev1.ConditionStatus
		wantDefault    corev1.ConditionStatus
		wantSatisfied  bool
	}{
		{
			name:           "present condition matching requiredStatus",
			nodeConditions: []corev1.NodeCondition{nodeCondition(condType, corev1.ConditionTrue)},
			req: readinessv1alpha1.ConditionRequirement{
				Type:           condType,
				RequiredStatus: corev1.ConditionTrue,
				DefaultStatus:  corev1.ConditionFalse,
			},
			wantCurrent:   corev1.ConditionTrue,
			wantEffective: corev1.ConditionTrue,
			wantDefault:   corev1.ConditionFalse,
			wantSatisfied: true,
		},
		{
			name:           "present condition not matching requiredStatus",
			nodeConditions: []corev1.NodeCondition{nodeCondition(condType, corev1.ConditionFalse)},
			req: readinessv1alpha1.ConditionRequirement{
				Type:           condType,
				RequiredStatus: corev1.ConditionTrue,
			},
			wantCurrent:   corev1.ConditionFalse,
			wantEffective: corev1.ConditionFalse,
			wantDefault:   corev1.ConditionUnknown,
			wantSatisfied: false,
		},
		{
			name:           "missing condition satisfied by defaultStatus True",
			nodeConditions: nil,
			req: readinessv1alpha1.ConditionRequirement{
				Type:           condType,
				RequiredStatus: corev1.ConditionTrue,
				DefaultStatus:  corev1.ConditionTrue,
			},
			wantCurrent:   corev1.ConditionUnknown,
			wantEffective: corev1.ConditionTrue,
			wantDefault:   corev1.ConditionTrue,
			wantSatisfied: true,
		},
		{
			name:           "missing condition satisfied by defaultStatus False",
			nodeConditions: nil,
			req: readinessv1alpha1.ConditionRequirement{
				Type:           condType,
				RequiredStatus: corev1.ConditionFalse,
				DefaultStatus:  corev1.ConditionFalse,
			},
			wantCurrent:   corev1.ConditionUnknown,
			wantEffective: corev1.ConditionFalse,
			wantDefault:   corev1.ConditionFalse,
			wantSatisfied: true,
		},
		{
			name:           "missing condition with omitted defaultStatus defaults effectiveStatus to Unknown",
			nodeConditions: nil,
			req: readinessv1alpha1.ConditionRequirement{
				Type:           condType,
				RequiredStatus: corev1.ConditionTrue,
			},
			wantCurrent:   corev1.ConditionUnknown,
			wantEffective: corev1.ConditionUnknown,
			wantDefault:   corev1.ConditionUnknown,
			wantSatisfied: false,
		},
		{
			name:           "explicit Unknown condition on node ignores defaultStatus True",
			nodeConditions: []corev1.NodeCondition{nodeCondition(condType, corev1.ConditionUnknown)},
			req: readinessv1alpha1.ConditionRequirement{
				Type:           condType,
				RequiredStatus: corev1.ConditionTrue,
				DefaultStatus:  corev1.ConditionTrue,
			},
			wantCurrent:   corev1.ConditionUnknown,
			wantEffective: corev1.ConditionUnknown,
			wantDefault:   corev1.ConditionTrue,
			wantSatisfied: false,
		},
		{
			name:           "missing condition with defaultStatus True does not satisfy requiredStatus Unknown",
			nodeConditions: nil,
			req: readinessv1alpha1.ConditionRequirement{
				Type:           condType,
				RequiredStatus: corev1.ConditionUnknown,
				DefaultStatus:  corev1.ConditionTrue,
			},
			wantCurrent:   corev1.ConditionUnknown,
			wantEffective: corev1.ConditionTrue,
			wantDefault:   corev1.ConditionTrue,
			wantSatisfied: false,
		},
	}

	r := &RuleReadinessController{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			node := withNodeConditions(gpuNode("node-a", false), tc.nodeConditions...)

			got, satisfied := r.evaluateCondition(node, tc.req)
			g.Expect(satisfied).To(Equal(tc.wantSatisfied))
			g.Expect(got).To(Equal(readinessv1alpha1.ReadinessConditionEvaluation{
				ConditionEvaluationResult: readinessv1alpha1.ConditionEvaluationResult{
					Type:           tc.req.Type,
					CurrentStatus:  tc.wantCurrent,
					RequiredStatus: tc.req.RequiredStatus,
					DefaultStatus:  tc.wantDefault,
				},
				EffectiveStatus: tc.wantEffective,
			}))
		})
	}
}

func TestBuildRuleEvaluation_EffectiveStatus(t *testing.T) {
	t.Run("missing condition with defaultStatus True yields Satisfied rule evaluation", func(t *testing.T) {
		g := NewWithT(t)
		r := &RuleReadinessController{}
		node := gpuNode("node-1", false)
		rule := gpuRuleWithConditionReqs(readinessv1alpha1.ConditionRequirement{
			Type:           "StorageReady",
			RequiredStatus: corev1.ConditionTrue,
			DefaultStatus:  corev1.ConditionTrue,
		})

		eval := r.buildRuleEvaluation(t.Context(), node, rule, nil)
		g.Expect(eval.RuleStatus).To(Equal(readinessv1alpha1.RuleStatusSatisfied))
		g.Expect(eval.TaintStatus).To(Equal(readinessv1alpha1.TaintStatusAbsent))
		g.Expect(eval.Reason).To(Equal("NodeReady"))
		g.Expect(eval.ReadinessConditions).To(ConsistOf(readinessv1alpha1.ReadinessConditionEvaluation{
			ConditionEvaluationResult: readinessv1alpha1.ConditionEvaluationResult{
				Type:           "StorageReady",
				CurrentStatus:  corev1.ConditionUnknown,
				RequiredStatus: corev1.ConditionTrue,
				DefaultStatus:  corev1.ConditionTrue,
			},
			EffectiveStatus: corev1.ConditionTrue,
		}))
	})

	t.Run("explicit Unknown with defaultStatus True yields Unsatisfied rule evaluation", func(t *testing.T) {
		g := NewWithT(t)
		r := &RuleReadinessController{}
		node := withNodeConditions(gpuNode("node-2", true), nodeCondition("StorageReady", corev1.ConditionUnknown))
		rule := gpuRuleWithConditionReqs(readinessv1alpha1.ConditionRequirement{
			Type:           "StorageReady",
			RequiredStatus: corev1.ConditionTrue,
			DefaultStatus:  corev1.ConditionTrue,
		})

		eval := r.buildRuleEvaluation(t.Context(), node, rule, nil)
		g.Expect(eval.RuleStatus).To(Equal(readinessv1alpha1.RuleStatusUnsatisfied))
		g.Expect(eval.TaintStatus).To(Equal(readinessv1alpha1.TaintStatusPresent))
		g.Expect(eval.Reason).To(Equal("ConditionsNotSatisfied"))
		g.Expect(eval.Message).To(ContainSubstring("StorageReady (effective=Unknown, required=True)"))
		g.Expect(eval.ReadinessConditions).To(ConsistOf(readinessv1alpha1.ReadinessConditionEvaluation{
			ConditionEvaluationResult: readinessv1alpha1.ConditionEvaluationResult{
				Type:           "StorageReady",
				CurrentStatus:  corev1.ConditionUnknown,
				RequiredStatus: corev1.ConditionTrue,
				DefaultStatus:  corev1.ConditionTrue,
			},
			EffectiveStatus: corev1.ConditionUnknown,
		}))
	})

	t.Run("missing condition with defaultStatus True and requiredStatus Unknown yields Unsatisfied", func(t *testing.T) {
		g := NewWithT(t)
		r := &RuleReadinessController{}
		node := gpuNode("node-3", true)
		rule := gpuRuleWithConditionReqs(readinessv1alpha1.ConditionRequirement{
			Type:           "Maintenance",
			RequiredStatus: corev1.ConditionUnknown,
			DefaultStatus:  corev1.ConditionTrue,
		})

		eval := r.buildRuleEvaluation(t.Context(), node, rule, nil)
		g.Expect(eval.RuleStatus).To(Equal(readinessv1alpha1.RuleStatusUnsatisfied))
		g.Expect(eval.Reason).To(Equal("ConditionsNotSatisfied"))
		g.Expect(eval.Message).To(ContainSubstring("Maintenance (effective=True, required=Unknown)"))
		g.Expect(eval.ReadinessConditions).To(ConsistOf(readinessv1alpha1.ReadinessConditionEvaluation{
			ConditionEvaluationResult: readinessv1alpha1.ConditionEvaluationResult{
				Type:           "Maintenance",
				CurrentStatus:  corev1.ConditionUnknown,
				RequiredStatus: corev1.ConditionUnknown,
				DefaultStatus:  corev1.ConditionTrue,
			},
			EffectiveStatus: corev1.ConditionTrue,
		}))
	})
}

func TestBuildRuleEvalReasonMessage_EffectiveStatus(t *testing.T) {
	tests := []struct {
		name         string
		ruleStatus   readinessv1alpha1.RuleStatus
		taintStatus  readinessv1alpha1.TaintStatus
		conditions   []readinessv1alpha1.ReadinessConditionEvaluation
		wantReason   string
		wantContains []string
		wantExcludes []string
	}{
		{
			name:        "satisfied and taint absent",
			ruleStatus:  readinessv1alpha1.RuleStatusSatisfied,
			taintStatus: readinessv1alpha1.TaintStatusAbsent,
			wantReason:  "NodeReady",
		},
		{
			name:        "satisfied and taint present",
			ruleStatus:  readinessv1alpha1.RuleStatusSatisfied,
			taintStatus: readinessv1alpha1.TaintStatusPresent,
			wantReason:  "TaintPendingRemoval",
		},
		{
			name:        "unsatisfied with taint active excludes condition satisfied via defaultStatus",
			ruleStatus:  readinessv1alpha1.RuleStatusUnsatisfied,
			taintStatus: readinessv1alpha1.TaintStatusPresent,
			conditions: []readinessv1alpha1.ReadinessConditionEvaluation{
				{
					ConditionEvaluationResult: readinessv1alpha1.ConditionEvaluationResult{
						Type:           "DefaultSatisfied",
						CurrentStatus:  corev1.ConditionUnknown,
						RequiredStatus: corev1.ConditionFalse,
						DefaultStatus:  corev1.ConditionFalse,
					},
					EffectiveStatus: corev1.ConditionFalse,
				},
				{
					ConditionEvaluationResult: readinessv1alpha1.ConditionEvaluationResult{
						Type:           "DefaultMismatchUnknown",
						CurrentStatus:  corev1.ConditionUnknown,
						RequiredStatus: corev1.ConditionUnknown,
						DefaultStatus:  corev1.ConditionTrue,
					},
					EffectiveStatus: corev1.ConditionTrue,
				},
			},
			wantReason:   "ConditionsNotSatisfied",
			wantContains: []string{"Unsatisfied condition(s): DefaultMismatchUnknown (effective=True, required=Unknown)."},
			wantExcludes: []string{"DefaultSatisfied"},
		},
		{
			name:        "unsatisfied with taint absent formats effective status when populated",
			ruleStatus:  readinessv1alpha1.RuleStatusUnsatisfied,
			taintStatus: readinessv1alpha1.TaintStatusAbsent,
			conditions: []readinessv1alpha1.ReadinessConditionEvaluation{
				{
					ConditionEvaluationResult: readinessv1alpha1.ConditionEvaluationResult{
						Type:           "ObservedSatisfied",
						CurrentStatus:  corev1.ConditionTrue,
						RequiredStatus: corev1.ConditionTrue,
					},
					EffectiveStatus: corev1.ConditionTrue,
				},
				{
					ConditionEvaluationResult: readinessv1alpha1.ConditionEvaluationResult{
						Type:           "ObservedUnsatisfied",
						CurrentStatus:  corev1.ConditionFalse,
						RequiredStatus: corev1.ConditionTrue,
					},
					EffectiveStatus: corev1.ConditionFalse,
				},
				{
					ConditionEvaluationResult: readinessv1alpha1.ConditionEvaluationResult{
						Type:           "LegacyEmptyEffectiveStatus",
						CurrentStatus:  corev1.ConditionUnknown,
						RequiredStatus: corev1.ConditionTrue,
					},
				},
			},
			wantReason:   "ConditionsNotSatisfied",
			wantContains: []string{"absent but conditions are not satisfied: ObservedUnsatisfied (effective=False, required=True)."},
			wantExcludes: []string{"ObservedSatisfied", "LegacyEmptyEffectiveStatus"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			reason, msg := buildRuleEvalReasonMessage(tc.ruleStatus, tc.taintStatus, "readiness.k8s.io/gpu-ready", tc.conditions)
			g.Expect(reason).To(Equal(tc.wantReason))
			for _, substr := range tc.wantContains {
				g.Expect(msg).To(ContainSubstring(substr))
			}
			for _, substr := range tc.wantExcludes {
				g.Expect(msg).NotTo(ContainSubstring(substr))
			}
		})
	}
}

func TestBuildRuleEvaluation_MessageLengthBoundary(t *testing.T) {
	const numConditions = 32
	reqs := make([]readinessv1alpha1.ConditionRequirement, 0, numConditions)
	nodeConditions := make([]corev1.NodeCondition, 0, numConditions)
	prefixPad := strings.Repeat("a", 280) // 280 + 4 ("-000") = 284 chars (valid condition length <= 316)

	for i := range numConditions {
		condType := fmt.Sprintf("%s-%03d", prefixPad, i)
		reqs = append(reqs, readinessv1alpha1.ConditionRequirement{
			Type:           condType,
			RequiredStatus: corev1.ConditionTrue,
		})
		nodeConditions = append(nodeConditions, nodeCondition(condType, corev1.ConditionFalse))
	}

	for _, tc := range []struct {
		name        string
		taintActive bool
		wantPrefix  string
	}{
		{
			name:        "active taint summarizes excess unsatisfied conditions within 10240 chars",
			taintActive: true,
			wantPrefix:  `Taint "readiness.k8s.io/gpu-ready" is active. Unsatisfied condition(s): `,
		},
		{
			name:        "absent taint summarizes excess unsatisfied conditions within 10240 chars",
			taintActive: false,
			wantPrefix:  `Taint "readiness.k8s.io/gpu-ready" is absent but conditions are not satisfied: `,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			r := &RuleReadinessController{}
			node := withNodeConditions(gpuNode("node-boundary", tc.taintActive), nodeConditions...)
			rule := gpuRuleWithConditionReqs(reqs...)

			eval := r.buildRuleEvaluation(t.Context(), node, rule, nil)
			g.Expect(eval.RuleStatus).To(Equal(readinessv1alpha1.RuleStatusUnsatisfied))
			g.Expect(eval.Reason).To(Equal("ConditionsNotSatisfied"))
			g.Expect(eval.ReadinessConditions).To(HaveLen(numConditions))
			g.Expect(len(eval.Message)).To(BeNumerically("<=", maxRuleEvalMessageLength))
			g.Expect(eval.Message).To(HavePrefix(tc.wantPrefix))
			g.Expect(eval.Message).To(MatchRegexp(`; and [0-9]+ more\.$`))
		})
	}
}

func TestEffectiveStatus_ControllerPaths(t *testing.T) {
	t.Run("NRE distinguishes absent default True from explicit Unknown", func(t *testing.T) {
		g := NewWithT(t)
		scheme := newTestScheme(t)
		rule := gpuRuleWithConditionReqs(
			readinessv1alpha1.ConditionRequirement{
				Type:           "MissingDriverReady",
				RequiredStatus: corev1.ConditionTrue,
				DefaultStatus:  corev1.ConditionTrue,
			},
			readinessv1alpha1.ConditionRequirement{
				Type:           "ReportedUnknownReady",
				RequiredStatus: corev1.ConditionTrue,
				DefaultStatus:  corev1.ConditionTrue,
			},
		)
		node := withNodeConditions(
			gpuNode("worker-1", true),
			nodeCondition("ReportedUnknownReady", corev1.ConditionUnknown),
		)

		fc := fakeclient.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(rule, node).
			WithStatusSubresource(rule, &readinessv1alpha1.NodeReadinessEvaluation{}).
			Build()

		rc := &RuleReadinessController{
			Client:        fc,
			Scheme:        scheme,
			EventRecorder: events.NewFakeRecorder(10),
			EnableNRE:     true,
			ruleCache: map[string]*readinessv1alpha1.NodeReadinessRule{
				rule.Name: rule,
			},
		}

		expectedResults := []readinessv1alpha1.ReadinessConditionEvaluation{
			{
				ConditionEvaluationResult: readinessv1alpha1.ConditionEvaluationResult{
					Type:           "MissingDriverReady",
					CurrentStatus:  corev1.ConditionUnknown,
					RequiredStatus: corev1.ConditionTrue,
					DefaultStatus:  corev1.ConditionTrue,
				},
				EffectiveStatus: corev1.ConditionTrue,
			},
			{
				ConditionEvaluationResult: readinessv1alpha1.ConditionEvaluationResult{
					Type:           "ReportedUnknownReady",
					CurrentStatus:  corev1.ConditionUnknown,
					RequiredStatus: corev1.ConditionTrue,
					DefaultStatus:  corev1.ConditionTrue,
				},
				EffectiveStatus: corev1.ConditionUnknown,
			},
		}

		rc.updateNREForNode(t.Context(), node)

		nre := &readinessv1alpha1.NodeReadinessEvaluation{}
		g.Expect(fc.Get(t.Context(), client.ObjectKey{Name: node.Name}, nre)).To(Succeed())
		g.Expect(nre.Status.Rules).To(HaveLen(1))
		g.Expect(nre.Status.Rules[0].RuleStatus).To(Equal(readinessv1alpha1.RuleStatusUnsatisfied))
		g.Expect(nre.Status.Rules[0].Reason).To(Equal("ConditionsNotSatisfied"))
		g.Expect(nre.Status.Rules[0].Message).To(ContainSubstring("ReportedUnknownReady (effective=Unknown, required=True)"))
		g.Expect(nre.Status.Rules[0].Message).NotTo(ContainSubstring("MissingDriverReady"))
		g.Expect(nre.Status.Rules[0].ReadinessConditions).To(Equal(expectedResults))
	})
}
