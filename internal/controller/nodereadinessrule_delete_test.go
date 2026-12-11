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

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	readinessv1alpha1 "sigs.k8s.io/node-readiness-controller/api/v1alpha1"
)

// TestReconcileDeleteFinishesWhenConfigMapSyncFails covers the ConfigMap half of
// #520: reconcileDelete synced the readiness-taints ConfigMap before removing the
// cleanup finalizer and returned on error, so a controller that cannot get or create
// that ConfigMap could never finish deleting a rule and the rule stayed in
// Terminating. Deletion has to finish even when the sync fails.
func TestReconcileDeleteFinishesWhenConfigMapSyncFails(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()

	scheme := runtime.NewScheme()
	g.Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
	g.Expect(readinessv1alpha1.AddToScheme(scheme)).To(Succeed())

	rule := &readinessv1alpha1.NodeReadinessRule{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "rule-stuck",
			Finalizers: []string{finalizerName},
		},
		Spec: readinessv1alpha1.NodeReadinessRuleSpec{
			Taint: corev1.Taint{
				Key:    "readiness.k8s.io/cni-ready",
				Effect: corev1.TaintEffectNoSchedule,
			},
		},
	}

	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rule).Build()

	// Deny ConfigMap access the way a cluster without the ConfigMap RBAC does.
	denied := apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, DefaultConfigMapName, nil)
	deniedClient := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(
			ctx context.Context,
			c client.WithWatch,
			key client.ObjectKey,
			obj client.Object,
			opts ...client.GetOption,
		) error {
			if _, isConfigMap := obj.(*corev1.ConfigMap); isConfigMap {
				return denied
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Create: func(
			ctx context.Context,
			c client.WithWatch,
			obj client.Object,
			opts ...client.CreateOption,
		) error {
			if _, isConfigMap := obj.(*corev1.ConfigMap); isConfigMap {
				return denied
			}
			return c.Create(ctx, obj, opts...)
		},
	})

	// Deleting a rule that carries the cleanup finalizer is what sets the deletion
	// timestamp reconcileDelete reacts to.
	g.Expect(base.Delete(ctx, rule)).To(Succeed())

	terminating := &readinessv1alpha1.NodeReadinessRule{}
	g.Expect(base.Get(ctx, client.ObjectKey{Name: rule.Name}, terminating)).To(Succeed())
	g.Expect(terminating.DeletionTimestamp.IsZero()).To(BeFalse())

	readinessController := &RuleReadinessController{
		Client:             deniedClient,
		Scheme:             scheme,
		configMapNamespace: "test-ns",
		ruleCache:          map[string]*readinessv1alpha1.NodeReadinessRule{},
	}
	reconciler := &RuleReconciler{
		Client:     deniedClient,
		Scheme:     scheme,
		Controller: readinessController,
	}

	_, err := reconciler.reconcileDelete(ctx, terminating, &corev1.NodeList{})
	g.Expect(err).NotTo(HaveOccurred(), "a ConfigMap sync failure must not keep the rule in Terminating")

	stored := &readinessv1alpha1.NodeReadinessRule{}
	err = base.Get(ctx, client.ObjectKey{Name: rule.Name}, stored)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(),
		"removing the finalizer has to let the deletion finish, got err=%v and rule=%+v", err, stored)
}
