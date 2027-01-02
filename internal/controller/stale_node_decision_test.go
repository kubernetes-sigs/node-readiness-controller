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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	readinessv1alpha1 "sigs.k8s.io/node-readiness-controller/api/v1alpha1"
)

// TestStaleNodeDecision changes node-b after it was read for evaluation but
// before the resulting patch is written, and checks the state it ends up in.
func TestStaleNodeDecision(t *testing.T) {
	const (
		bootstrap  = readinessv1alpha1.EnforcementModeBootstrapOnly
		continuous = readinessv1alpha1.EnforcementModeContinuous

		unchanged = "unchanged"
		flipped   = "flipped"  // same Node, condition status inverted
		replaced  = "replaced" // Node recreated under the same name, condition not reported yet
	)

	tests := []struct {
		name    string
		mode    readinessv1alpha1.EnforcementMode
		ready   bool // initial condition status
		tainted bool // initial taint, also carried by a replacement node
		change  string
		// ruleSweep runs RuleReconciler and changes node-b while node-a is being
		// patched. Otherwise NodeReconciler runs for node-b, which changes just
		// before its own patch, so that the patch conflicts.
		ruleSweep bool
		// eventPending leaves the node event of the change queued during the sweep
		// instead of having NodeReconciler handle it right away.
		eventPending  bool
		wantTaint     bool
		wantCompleted bool
	}{
		// bootstrap-only, taint removal.
		{name: "bootstrap removal, sweep, unchanged", mode: bootstrap, ready: true, tainted: true, change: unchanged, ruleSweep: true, wantCompleted: true},
		// Meeting the conditions once completes bootstrap, a later flap does not revoke it.
		{name: "bootstrap removal, sweep, flap", mode: bootstrap, ready: true, tainted: true, change: flipped, ruleSweep: true, wantCompleted: true},
		{name: "bootstrap removal, conflict, flap", mode: bootstrap, ready: true, tainted: true, change: flipped, wantCompleted: true},
		// A replacement node never met the conditions.
		{name: "bootstrap removal, sweep, replaced", mode: bootstrap, ready: true, tainted: true, change: replaced, ruleSweep: true, wantTaint: true},
		{name: "bootstrap removal, conflict, replaced", mode: bootstrap, ready: true, tainted: true, change: replaced, wantTaint: true},

		// bootstrap-only, grandfathering of ready nodes without the taint.
		{name: "grandfathering, sweep, unchanged", mode: bootstrap, ready: true, change: unchanged, ruleSweep: true, wantCompleted: true},
		{name: "grandfathering, conflict, flap", mode: bootstrap, ready: true, change: flipped, wantCompleted: true},
		{name: "grandfathering, sweep, replaced", mode: bootstrap, ready: true, change: replaced, ruleSweep: true, eventPending: true, wantTaint: true},
		{name: "grandfathering, conflict, replaced", mode: bootstrap, ready: true, change: replaced, wantTaint: true},

		// bootstrap-only, taint addition.
		{name: "bootstrap addition, sweep, recovered", mode: bootstrap, change: flipped, ruleSweep: true, eventPending: true, wantCompleted: true},
		{name: "bootstrap addition, conflict, recovered", mode: bootstrap, change: flipped, wantCompleted: true},

		// continuous.
		{name: "continuous removal, sweep, unchanged", mode: continuous, ready: true, tainted: true, change: unchanged, ruleSweep: true},
		{name: "continuous removal, sweep, became unready", mode: continuous, ready: true, tainted: true, change: flipped, ruleSweep: true, wantTaint: true},
		{name: "continuous removal, conflict, became unready", mode: continuous, ready: true, tainted: true, change: flipped, wantTaint: true},
		{name: "continuous addition, sweep, unchanged", mode: continuous, change: unchanged, ruleSweep: true, wantTaint: true},
		{name: "continuous addition, sweep, recovered", mode: continuous, change: flipped, ruleSweep: true},
		{name: "continuous addition, conflict, recovered", mode: continuous, change: flipped},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, readinessv1alpha1.AddToScheme} {
				if err := add(scheme); err != nil {
					t.Fatal(err)
				}
			}

			taint := corev1.Taint{Key: "readiness.k8s.io/network", Effect: corev1.TaintEffectNoExecute}
			statusOf := map[bool]corev1.ConditionStatus{true: corev1.ConditionTrue, false: corev1.ConditionFalse}
			newNode := func(name, uid string, conditions ...corev1.NodeCondition) *corev1.Node {
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid), Labels: map[string]string{"role": "worker"}},
					Status:     corev1.NodeStatus{Conditions: conditions},
				}
				if tt.tainted {
					node.Spec.Taints = []corev1.Taint{taint}
				}
				return node
			}
			initial := corev1.NodeCondition{Type: "NetworkReady", Status: statusOf[tt.ready]}
			rule := &readinessv1alpha1.NodeReadinessRule{
				ObjectMeta: metav1.ObjectMeta{Name: "network", UID: types.UID("rule-uid"), Finalizers: []string{finalizerName}},
				Spec: readinessv1alpha1.NodeReadinessRuleSpec{
					Conditions:      []readinessv1alpha1.ConditionRequirement{{Type: "NetworkReady", RequiredStatus: corev1.ConditionTrue}},
					Taint:           taint,
					NodeSelector:    metav1.LabelSelector{MatchLabels: map[string]string{"role": "worker"}},
					EnforcementMode: tt.mode,
				},
			}

			nodeB := ctrl.Request{NamespacedName: types.NamespacedName{Name: "node-b"}}
			changeOnPatchOf := "node-b"
			if tt.ruleSweep {
				changeOnPatchOf = "node-a"
			}
			var nodeReconciler *NodeReconciler
			changeNodeB := func(ctx context.Context, cl client.Client) error {
				latest := &corev1.Node{}
				if err := cl.Get(ctx, nodeB.NamespacedName, latest); err != nil {
					return err
				}
				switch tt.change {
				case flipped:
					latest.Status.Conditions[0].Status = statusOf[!tt.ready]
					return cl.Status().Update(ctx, latest)
				case replaced:
					if err := cl.Delete(ctx, latest); err != nil {
						return err
					}
					return cl.Create(ctx, newNode("node-b", "node-b-new"))
				}
				return nil
			}

			fired := false
			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(newNode("node-a", "node-a", initial), newNode("node-b", "node-b-old", initial), rule).
				WithStatusSubresource(&corev1.Node{}, &readinessv1alpha1.NodeReadinessRule{}).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if node, ok := obj.(*corev1.Node); ok && !fired && node.Name == changeOnPatchOf {
							fired = true
							if err := changeNodeB(ctx, cl); err != nil {
								return err
							}
							if tt.ruleSweep && tt.change != unchanged && !tt.eventPending {
								if _, err := nodeReconciler.Reconcile(ctx, nodeB); err != nil {
									return err
								}
							}
						}
						return cl.Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()

			controller := &RuleReadinessController{
				Client:        c,
				Scheme:        scheme,
				EventRecorder: events.NewFakeRecorder(100),
				ruleCache:     map[string]*readinessv1alpha1.NodeReadinessRule{},
			}
			nodeReconciler = &NodeReconciler{Client: c, Scheme: scheme, Controller: controller}

			check := func(when string) {
				t.Helper()
				got := &corev1.Node{}
				if err := c.Get(ctx, nodeB.NamespacedName, got); err != nil {
					t.Fatal(err)
				}
				if hasTaint := controller.hasTaintBySpec(got, taint); hasTaint != tt.wantTaint {
					t.Errorf("%s: taint present = %v, want %v", when, hasTaint, tt.wantTaint)
				}
				if completed := nodeHasBootstrapAnnotation(got, rule); completed != tt.wantCompleted {
					t.Errorf("%s: bootstrap completed = %v, want %v", when, completed, tt.wantCompleted)
				}
				latestRule := &readinessv1alpha1.NodeReadinessRule{}
				if err := c.Get(ctx, client.ObjectKeyFromObject(rule), latestRule); err != nil {
					t.Fatal(err)
				}
				if len(latestRule.Status.FailedNodes) != 0 {
					t.Errorf("%s: unexpected failedNodes: %v", when, latestRule.Status.FailedNodes)
				}
			}

			if tt.ruleSweep {
				ruleReconciler := &RuleReconciler{Client: c, Scheme: scheme, Controller: controller}
				if _, err := ruleReconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: rule.Name}}); err != nil {
					t.Fatalf("rule reconcile: %v", err)
				}
			} else {
				controller.updateRuleCache(ctx, rule)
				if _, err := nodeReconciler.Reconcile(ctx, nodeB); err != nil {
					t.Fatalf("node reconcile: %v", err)
				}
			}
			if !fired {
				t.Fatal("node-b was never changed")
			}
			check("after reconcile")

			// The node event caused by the change or by the patch itself.
			if _, err := nodeReconciler.Reconcile(ctx, nodeB); err != nil {
				t.Fatalf("follow-up node reconcile: %v", err)
			}
			check("after follow-up node event")
		})
	}
}
