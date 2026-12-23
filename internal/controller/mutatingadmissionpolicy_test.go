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
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/yaml"
)

var _ = Describe("MutatingAdmissionPolicy toleration injection", Ordered, func() {
	const taintKey = "readiness.k8s.io/network-ready"

	var (
		policyCtx       context.Context
		policy          *admissionregistrationv1.MutatingAdmissionPolicy
		binding         *admissionregistrationv1.MutatingAdmissionPolicyBinding
		taintsConfigMap *corev1.ConfigMap
		createdDSNames  []string
		injectedTol     corev1.Toleration
	)

	newDaemonSet := func(name, label string, metaAnnotations, podAnnotations map[string]string, tolerations []corev1.Toleration) *appsv1.DaemonSet {
		return &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Namespace:   DefaultControllerNamespace,
				Annotations: metaAnnotations,
			},
			Spec: appsv1.DaemonSetSpec{
				Selector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"app": label},
				},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Labels:      map[string]string{"app": label},
						Annotations: podAnnotations,
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "pause",
								Image: "registry.k8s.io/pause:3.10",
							},
						},
						Tolerations: tolerations,
					},
				},
			},
		}
	}

	// setTaintKeys updates the taint keys in the ConfigMap and waits until the
	// policy injects exactly the expected tolerations.
	setTaintKeys := func(taintKeys string, expected ...corev1.Toleration) {
		GinkgoHelper()
		_, err := controllerutil.CreateOrUpdate(policyCtx, k8sClient, taintsConfigMap, func() error {
			taintsConfigMap.Data = map[string]string{
				"taint-keys": taintKeys,
			}
			return nil
		})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			probe := newDaemonSet("", "map-probe", nil, nil, nil)
			probe.GenerateName = "map-probe-"
			g.Expect(k8sClient.Create(policyCtx, probe)).To(Succeed())
			defer func() {
				_ = k8sClient.Delete(policyCtx, probe)
			}()
			g.Expect(probe.Spec.Template.Spec.Tolerations).To(HaveExactElements(expected))
		}, 10*time.Second, 200*time.Millisecond).Should(Succeed())
	}

	BeforeAll(func() {
		policyCtx = context.Background()
		injectedTol = corev1.Toleration{
			Key:      taintKey,
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoSchedule,
		}

		policyBytes, err := os.ReadFile("../../config/admission-policy/policy.yaml")
		Expect(err).NotTo(HaveOccurred())
		policy = &admissionregistrationv1.MutatingAdmissionPolicy{}
		Expect(yaml.Unmarshal(policyBytes, policy)).To(Succeed())
		Expect(k8sClient.Create(policyCtx, policy)).To(Succeed())

		bindingBytes, err := os.ReadFile("../../config/admission-policy/binding.yaml")
		Expect(err).NotTo(HaveOccurred())
		binding = &admissionregistrationv1.MutatingAdmissionPolicyBinding{}
		Expect(yaml.Unmarshal(bindingBytes, binding)).To(Succeed())
		Expect(k8sClient.Create(policyCtx, binding)).To(Succeed())

		taintsConfigMap = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      DefaultConfigMapName,
				Namespace: DefaultControllerNamespace,
			},
		}
		setTaintKeys(taintKey, injectedTol)
	})

	AfterEach(func() {
		for _, name := range createdDSNames {
			ds := &appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: DefaultControllerNamespace,
				},
			}
			_ = k8sClient.Delete(policyCtx, ds)
		}
		createdDSNames = nil
	})

	AfterAll(func() {
		if taintsConfigMap != nil {
			_ = k8sClient.Delete(policyCtx, taintsConfigMap)
		}
		if binding != nil {
			_ = k8sClient.Delete(policyCtx, binding)
		}
		if policy != nil {
			_ = k8sClient.Delete(policyCtx, policy)
		}
	})

	It("injects NoSchedule Exists toleration when DaemonSet has no tolerations", func() {
		ds := newDaemonSet("map-no-tolerations", "map-no-tolerations", nil, nil, nil)
		createdDSNames = append(createdDSNames, ds.Name)

		Expect(k8sClient.Create(policyCtx, ds)).To(Succeed())
		Expect(ds.Spec.Template.Spec.Tolerations).To(HaveExactElements(injectedTol))
	})

	It("injects NoSchedule Exists toleration when existing toleration for same key has NoExecute effect", func() {
		existing := corev1.Toleration{
			Key:      taintKey,
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoExecute,
		}
		ds := newDaemonSet("map-different-effect", "map-different-effect", nil, nil, []corev1.Toleration{existing})
		createdDSNames = append(createdDSNames, ds.Name)

		Expect(k8sClient.Create(policyCtx, ds)).To(Succeed())
		Expect(ds.Spec.Template.Spec.Tolerations).To(HaveExactElements(existing, injectedTol))
	})

	It("injects NoSchedule Exists toleration when existing toleration for same key uses Equal operator", func() {
		existing := corev1.Toleration{
			Key:      taintKey,
			Operator: corev1.TolerationOpEqual,
			Value:    "foo",
			Effect:   corev1.TaintEffectNoSchedule,
		}
		ds := newDaemonSet("map-equal-operator", "map-equal-operator", nil, nil, []corev1.Toleration{existing})
		createdDSNames = append(createdDSNames, ds.Name)

		Expect(k8sClient.Create(policyCtx, ds)).To(Succeed())
		Expect(ds.Spec.Template.Spec.Tolerations).To(HaveExactElements(existing, injectedTol))
	})

	It("injects NoSchedule Exists toleration when existing Exists NoSchedule toleration has a different key", func() {
		existing := corev1.Toleration{
			Key:      "readiness.k8s.io/storage-ready",
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoSchedule,
		}
		ds := newDaemonSet("map-different-key", "map-different-key", nil, nil, []corev1.Toleration{existing})
		createdDSNames = append(createdDSNames, ds.Name)

		Expect(k8sClient.Create(policyCtx, ds)).To(Succeed())
		Expect(ds.Spec.Template.Spec.Tolerations).To(HaveExactElements(existing, injectedTol))
	})

	It("injects only the missing toleration when DaemonSet already tolerates one of multiple taint keys", func() {
		const otherTaintKey = "readiness.k8s.io/storage-ready"
		otherTol := corev1.Toleration{
			Key:      otherTaintKey,
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoSchedule,
		}
		setTaintKeys(taintKey+","+otherTaintKey, injectedTol, otherTol)

		ds := newDaemonSet("map-multiple-keys", "map-multiple-keys", nil, nil, []corev1.Toleration{injectedTol})
		createdDSNames = append(createdDSNames, ds.Name)

		Expect(k8sClient.Create(policyCtx, ds)).To(Succeed())
		Expect(ds.Spec.Template.Spec.Tolerations).To(HaveExactElements(injectedTol, otherTol))

		// Restore the single key for the remaining specs.
		setTaintKeys(taintKey, injectedTol)
	})

	It("skips injection when DaemonSet already has matching Exists NoSchedule toleration", func() {
		ds := newDaemonSet("map-already-covered", "map-already-covered", nil, nil, []corev1.Toleration{injectedTol})
		createdDSNames = append(createdDSNames, ds.Name)

		Expect(k8sClient.Create(policyCtx, ds)).To(Succeed())
		Expect(ds.Spec.Template.Spec.Tolerations).To(HaveExactElements(injectedTol))
	})

	It("skips injection when DaemonSet has matching Exists toleration with empty effect", func() {
		existing := corev1.Toleration{
			Key:      taintKey,
			Operator: corev1.TolerationOpExists,
		}
		ds := newDaemonSet("map-empty-effect", "map-empty-effect", nil, nil, []corev1.Toleration{existing})
		createdDSNames = append(createdDSNames, ds.Name)

		Expect(k8sClient.Create(policyCtx, ds)).To(Succeed())
		Expect(ds.Spec.Template.Spec.Tolerations).To(HaveExactElements(existing))
	})

	It("skips injection when DaemonSet has wildcard Exists toleration", func() {
		wildcard := corev1.Toleration{
			Operator: corev1.TolerationOpExists,
		}
		ds := newDaemonSet("map-wildcard", "map-wildcard", nil, nil, []corev1.Toleration{wildcard})
		createdDSNames = append(createdDSNames, ds.Name)

		Expect(k8sClient.Create(policyCtx, ds)).To(Succeed())
		Expect(ds.Spec.Template.Spec.Tolerations).To(HaveExactElements(wildcard))
	})

	It("skips injection when DaemonSet opts out via annotation", func() {
		dsMetaOptOut := newDaemonSet("map-optout-meta", "map-optout-meta", map[string]string{
			"readiness.k8s.io/auto-tolerate": "false",
		}, nil, nil)
		dsPodOptOut := newDaemonSet("map-optout-pod", "map-optout-pod", nil, map[string]string{
			"readiness.k8s.io/auto-tolerate": "false",
		}, nil)
		createdDSNames = append(createdDSNames, dsMetaOptOut.Name, dsPodOptOut.Name)

		Expect(k8sClient.Create(policyCtx, dsMetaOptOut)).To(Succeed())
		Expect(dsMetaOptOut.Spec.Template.Spec.Tolerations).To(BeEmpty())

		Expect(k8sClient.Create(policyCtx, dsPodOptOut)).To(Succeed())
		Expect(dsPodOptOut.Spec.Template.Spec.Tolerations).To(BeEmpty())
	})

	It("injects toleration on update once the opt-out annotation is removed, without duplicating it", func() {
		ds := newDaemonSet("map-update", "map-update", map[string]string{
			"readiness.k8s.io/auto-tolerate": "false",
		}, nil, nil)
		createdDSNames = append(createdDSNames, ds.Name)

		Expect(k8sClient.Create(policyCtx, ds)).To(Succeed())
		Expect(ds.Spec.Template.Spec.Tolerations).To(BeEmpty())

		By("removing the opt-out annotation")
		delete(ds.Annotations, "readiness.k8s.io/auto-tolerate")
		Expect(k8sClient.Update(policyCtx, ds)).To(Succeed())
		Expect(ds.Spec.Template.Spec.Tolerations).To(HaveExactElements(injectedTol))

		By("updating the DaemonSet again")
		ds.Labels = map[string]string{"updated": "true"}
		Expect(k8sClient.Update(policyCtx, ds)).To(Succeed())
		Expect(ds.Labels).To(HaveKeyWithValue("updated", "true"))
		Expect(ds.Spec.Template.Spec.Tolerations).To(HaveExactElements(injectedTol))
	})
})
