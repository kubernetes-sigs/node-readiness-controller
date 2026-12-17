//go:build e2e
// +build e2e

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

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"sigs.k8s.io/node-readiness-controller/test/utils"
)

const (
	admissionPolicyTestNamespace  = "e2e-admission-policy-test"
	readinessTaintsConfigMapName  = "readiness-taints"
	admissionPolicyTaintKey       = "readiness.k8s.io/e2e-map-taint-one"
	admissionPolicySecondTaintKey = "readiness.k8s.io/e2e-map-taint-two"
	preferNoScheduleTaintKey      = "readiness.k8s.io/e2e-prefer-taint"
	unrelatedTolerationKey        = "node-role.kubernetes.io/control-plane"
)

type tolerationSpec struct {
	Key      string `json:"key"`
	Operator string `json:"operator"`
	Value    string `json:"value"`
	Effect   string `json:"effect"`
}

var _ = Describe("MutatingAdmissionPolicy DaemonSet Auto-Toleration", Ordered, func() {
	var skippedDueToUnsupportedAPI bool

	SetDefaultEventuallyTimeout(2 * time.Minute)
	SetDefaultEventuallyPollingInterval(2 * time.Second)

	BeforeAll(func() {
		By("checking whether MutatingAdmissionPolicy v1 API is available on the cluster")
		cmd := exec.Command("kubectl", "get", "--raw", "/apis/admissionregistration.k8s.io/v1")
		apiResourceList, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to query admissionregistration.k8s.io/v1 API resources")
		if !strings.Contains(apiResourceList, `"MutatingAdmissionPolicy"`) {
			if os.Getenv("CI") != "" {
				Fail("MutatingAdmissionPolicy v1 API is required in CI but not enabled on this cluster")
			}
			skippedDueToUnsupportedAPI = true
			Skip("MutatingAdmissionPolicy v1 API is not enabled on this cluster")
		}

		By("waiting for any prior manager namespace deletion to complete")
		Eventually(func() bool {
			checkCmd := exec.Command("kubectl", "get", "ns", namespace)
			_, checkErr := checkCmd.CombinedOutput()
			return checkErr != nil
		}, 2*time.Minute, 2*time.Second).Should(BeTrue(), "Timed out waiting for previous nrr-system namespace termination")

		By("creating manager namespace")
		_, err = utils.Run(exec.Command("kubectl", "create", "ns", namespace))
		Expect(err).NotTo(HaveOccurred(), "Failed to create manager namespace")

		By("labeling the namespace to enforce the restricted security policy")
		_, err = utils.Run(exec.Command("kubectl", "label", "--overwrite", "ns", namespace,
			"pod-security.kubernetes.io/enforce=restricted"))
		Expect(err).NotTo(HaveOccurred(), "Failed to label namespace with restricted policy")

		By("installing CRDs")
		_, err = utils.Run(exec.Command("make", "install"))
		Expect(err).NotTo(HaveOccurred(), "Failed to install CRDs")

		By("deploying the controller-manager")
		_, err = utils.Run(exec.Command("make", "deploy",
			fmt.Sprintf("IMG_PREFIX=%s", imagePrefix),
			fmt.Sprintf("IMG_TAG=%s", imageTag)))
		Expect(err).NotTo(HaveOccurred(), "Failed to deploy controller-manager")

		By("waiting for the controller-manager deployment to become available")
		_, err = utils.Run(exec.Command("kubectl", "wait",
			"--for=condition=Available", "deployment/nrr-controller-manager",
			"-n", namespace, "--timeout=2m"))
		Expect(err).NotTo(HaveOccurred(), "Controller deployment did not become available")

		By("creating isolated namespace for test DaemonSets")
		_, err = utils.Run(exec.Command("kubectl", "create", "ns", admissionPolicyTestNamespace))
		Expect(err).NotTo(HaveOccurred(), "Failed to create test namespace")

		By("applying MutatingAdmissionPolicy manifests")
		_, err = utils.Run(exec.Command("kubectl", "apply", "-k", "config/admission-policy"))
		Expect(err).NotTo(HaveOccurred(), "Failed to apply MutatingAdmissionPolicy manifests")
	})

	AfterAll(func() {
		if skippedDueToUnsupportedAPI {
			return
		}

		if artifactsDir := os.Getenv("ARTIFACTS"); artifactsDir != "" {
			By("collecting controller-manager logs to ARTIFACTS")
			if logsOut, err := utils.Run(exec.Command("kubectl", "logs", "-n", namespace,
				"deployment/nrr-controller-manager", "--all-containers")); err == nil {
				if writeErr := os.WriteFile(filepath.Join(artifactsDir, "admission-policy-controller-manager.log"),
					[]byte(logsOut), 0o600); writeErr != nil {
					_, _ = fmt.Fprintf(GinkgoWriter, "warning: failed to write controller-manager logs: %v\n", writeErr)
				}
			}
		}

		By("deleting MutatingAdmissionPolicy manifests")
		_, _ = utils.Run(exec.Command("kubectl", "delete", "-k", "config/admission-policy", "--ignore-not-found=true"))

		By("deleting test DaemonSet namespace")
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", admissionPolicyTestNamespace, "--ignore-not-found=true"))

		By("cleaning up any remaining NodeReadinessRules")
		_, _ = utils.Run(exec.Command("kubectl", "delete", "nodereadinessrule", "--all", "--ignore-not-found=true"))

		By("undeploying the controller-manager")
		_, _ = utils.Run(exec.Command("make", "undeploy"))

		By("uninstalling CRDs")
		_, _ = utils.Run(exec.Command("make", "uninstall"))

		By("removing manager namespace")
		_, _ = utils.Run(exec.Command("kubectl", "delete", "ns", namespace, "--ignore-not-found=true"))
	})

	AfterEach(func() {
		if skippedDueToUnsupportedAPI {
			return
		}

		if CurrentSpecReport().Failed() {
			By("fetching controller-manager logs and admission state on failure")
			if logsOut, err := utils.Run(exec.Command("kubectl", "logs", "-n", namespace,
				"deployment/nrr-controller-manager", "--all-containers")); err == nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "Controller logs:\n%s\n", logsOut)
			}
			if eventsOut, err := utils.Run(exec.Command("kubectl", "get", "events",
				"-n", admissionPolicyTestNamespace, "--sort-by=.lastTimestamp")); err == nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "Test namespace events:\n%s\n", eventsOut)
			}
			if cmOut, err := utils.Run(exec.Command("kubectl", "get", "configmap", readinessTaintsConfigMapName,
				"-n", namespace, "-o", "yaml")); err == nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "ConfigMap readiness-taints:\n%s\n", cmOut)
			}
			if policyOut, err := utils.Run(exec.Command("kubectl", "get",
				"mutatingadmissionpolicy,mutatingadmissionpolicybinding", "-o", "yaml")); err == nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "MutatingAdmissionPolicy state:\n%s\n", policyOut)
			}
		}

		By("cleaning up test DaemonSets and NodeReadinessRules")
		_, dsDelErr := utils.Run(exec.Command("kubectl", "delete", "daemonset", "--all",
			"-n", admissionPolicyTestNamespace, "--ignore-not-found=true"))
		_, ruleDelErr := utils.Run(exec.Command("kubectl", "delete", "nodereadinessrule", "--all", "--ignore-not-found=true"))
		Expect(dsDelErr).NotTo(HaveOccurred(), "Failed to delete test DaemonSets in AfterEach")
		Expect(ruleDelErr).NotTo(HaveOccurred(), "Failed to delete NodeReadinessRules in AfterEach")

		// Ensure the controller cleared readiness-taints and the API server admission
		// informer observed the cleared ConfigMap before the next spec starts.
		cmName, cmErr := utils.Run(exec.Command("kubectl", "get", "configmap", readinessTaintsConfigMapName,
			"-n", namespace, "--ignore-not-found=true", "-o", "jsonpath={.metadata.name}"))
		Expect(cmErr).NotTo(HaveOccurred(), "Failed to check readiness-taints ConfigMap in AfterEach")
		if strings.TrimSpace(cmName) != "" {
			By("waiting for readiness-taints ConfigMap to be cleared")
			Eventually(func(g Gomega) {
				taintKeys, err := getReadinessTaintsConfigMapData()
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(strings.TrimSpace(taintKeys)).To(BeEmpty())
			}, 30*time.Second, 2*time.Second).Should(Succeed())

			By("waiting for MutatingAdmissionPolicy to stop injecting cleared taint keys")
			waitForAdmissionToleration(false, admissionPolicyTaintKey, admissionPolicySecondTaintKey, preferNoScheduleTaintKey)
		}
	})

	It("should initialize readiness-taints ConfigMap on controller startup", func() {
		By("verifying readiness-taints ConfigMap exists in controller namespace")
		Eventually(func() error {
			_, err := utils.Run(exec.Command("kubectl", "get", "configmap", readinessTaintsConfigMapName, "-n", namespace))
			return err
		}, 1*time.Minute, 2*time.Second).Should(Succeed())
	})

	It("should inject readiness tolerations into DaemonSets on create and update", func() {
		By("creating a DaemonSet before any active readiness rule exists")
		dsUpdateName := "ds-auto-tolerate-update"
		Expect(applyYAMLManifest(buildTestDaemonSetManifest(dsUpdateName, daemonSetOptions{}))).To(Succeed())

		initialTolerations, err := getDaemonSetTolerations(dsUpdateName)
		Expect(err).NotTo(HaveOccurred())
		Expect(countTolerationsForKey(initialTolerations, admissionPolicyTaintKey)).To(Equal(0))

		By("creating an active NoSchedule NodeReadinessRule")
		Expect(applyYAMLManifest(buildAdmissionTestRuleManifest("e2e-map-rule", admissionPolicyTaintKey, "NoSchedule"))).To(Succeed())

		By("waiting for taint key to sync to readiness-taints ConfigMap")
		waitForConfigMapTaintKey(admissionPolicyTaintKey, true)

		By("waiting for MutatingAdmissionPolicy to inject the taint key on server-side dry-run CREATE")
		waitForAdmissionToleration(true, admissionPolicyTaintKey)

		By("creating a new DaemonSet without readiness tolerations")
		dsCreateName := "ds-auto-tolerate-create"
		Expect(applyYAMLManifest(buildTestDaemonSetManifest(dsCreateName, daemonSetOptions{}))).To(Succeed())

		By("verifying MutatingAdmissionPolicy injected the readiness toleration on CREATE")
		tolerations, err := getDaemonSetTolerations(dsCreateName)
		Expect(err).NotTo(HaveOccurred())
		Expect(countTolerationsForKey(tolerations, admissionPolicyTaintKey)).To(Equal(1))

		By("updating the pre-existing DaemonSet")
		Expect(applyYAMLManifest(buildTestDaemonSetManifest(dsUpdateName, daemonSetOptions{
			dsAnnotationKey: "e2e-updated",
			dsAnnotationVal: "true",
		}))).To(Succeed())

		By("verifying MutatingAdmissionPolicy injected the readiness toleration on UPDATE")
		updatedTolerations, err := getDaemonSetTolerations(dsUpdateName)
		Expect(err).NotTo(HaveOccurred())
		Expect(countTolerationsForKey(updatedTolerations, admissionPolicyTaintKey)).To(Equal(1))
	})

	It("should preserve existing tolerations and inject multiple active taint keys", func() {
		By("creating two active NoSchedule NodeReadinessRules")
		Expect(applyYAMLManifest(buildAdmissionTestRuleManifest("e2e-map-multi-one", admissionPolicyTaintKey, "NoSchedule"))).To(Succeed())
		Expect(applyYAMLManifest(buildAdmissionTestRuleManifest("e2e-map-multi-two", admissionPolicySecondTaintKey, "NoSchedule"))).To(Succeed())

		By("waiting for both taint keys to sync to readiness-taints ConfigMap")
		waitForConfigMapTaintKey(admissionPolicyTaintKey, true)
		waitForConfigMapTaintKey(admissionPolicySecondTaintKey, true)

		By("waiting for MutatingAdmissionPolicy to inject both taint keys on server-side dry-run CREATE")
		waitForAdmissionToleration(true, admissionPolicyTaintKey, admissionPolicySecondTaintKey)

		By("creating a DaemonSet with an existing unrelated toleration")
		dsPreserveName := "ds-preserve-and-multi-inject"
		Expect(applyYAMLManifest(buildTestDaemonSetManifest(dsPreserveName, daemonSetOptions{
			tolerations: []tolerationSpec{{Key: unrelatedTolerationKey, Operator: "Exists", Effect: "NoSchedule"}},
		}))).To(Succeed())

		By("verifying the unrelated toleration is preserved and both readiness tolerations are injected")
		tolerations, err := getDaemonSetTolerations(dsPreserveName)
		Expect(err).NotTo(HaveOccurred())
		Expect(countTolerationsForKey(tolerations, unrelatedTolerationKey)).To(Equal(1))
		Expect(countTolerationsForKey(tolerations, admissionPolicyTaintKey)).To(Equal(1))
		Expect(countTolerationsForKey(tolerations, admissionPolicySecondTaintKey)).To(Equal(1))

		By("creating a DaemonSet that already tolerates one of the two active readiness keys")
		dsPartialName := "ds-partial-overlap"
		Expect(applyYAMLManifest(buildTestDaemonSetManifest(dsPartialName, daemonSetOptions{
			tolerations: []tolerationSpec{{Key: admissionPolicyTaintKey, Operator: "Exists", Effect: "NoSchedule"}},
		}))).To(Succeed())

		By("verifying only the missing readiness toleration is appended without duplicating the existing one")
		partialTolerations, err := getDaemonSetTolerations(dsPartialName)
		Expect(err).NotTo(HaveOccurred())
		Expect(countTolerationsForKey(partialTolerations, admissionPolicyTaintKey)).To(Equal(1))
		Expect(countTolerationsForKey(partialTolerations, admissionPolicySecondTaintKey)).To(Equal(1))
	})

	It("should skip toleration injection when DaemonSet opts out via annotation", func() {
		By("creating an active NoSchedule NodeReadinessRule")
		Expect(applyYAMLManifest(buildAdmissionTestRuleManifest("e2e-map-optout-rule", admissionPolicyTaintKey, "NoSchedule"))).To(Succeed())

		By("waiting for taint key to sync to readiness-taints ConfigMap")
		waitForConfigMapTaintKey(admissionPolicyTaintKey, true)

		By("waiting for MutatingAdmissionPolicy to inject the taint key on server-side dry-run CREATE")
		waitForAdmissionToleration(true, admissionPolicyTaintKey)

		By("creating a DaemonSet opted out on metadata.annotations")
		dsMetaOptOut := "ds-optout-metadata"
		Expect(applyYAMLManifest(buildTestDaemonSetManifest(dsMetaOptOut, daemonSetOptions{
			dsAnnotationKey: "readiness.k8s.io/auto-tolerate",
			dsAnnotationVal: "false",
		}))).To(Succeed())

		tolerations, err := getDaemonSetTolerations(dsMetaOptOut)
		Expect(err).NotTo(HaveOccurred())
		Expect(countTolerationsForKey(tolerations, admissionPolicyTaintKey)).To(Equal(0))

		By("creating a DaemonSet opted out on spec.template.metadata.annotations")
		dsPodOptOut := "ds-optout-pod-template"
		Expect(applyYAMLManifest(buildTestDaemonSetManifest(dsPodOptOut, daemonSetOptions{
			podAnnotationKey: "readiness.k8s.io/auto-tolerate",
			podAnnotationVal: "false",
		}))).To(Succeed())

		podOptOutTolerations, err := getDaemonSetTolerations(dsPodOptOut)
		Expect(err).NotTo(HaveOccurred())
		Expect(countTolerationsForKey(podOptOutTolerations, admissionPolicyTaintKey)).To(Equal(0))
	})

	It("should ignore non-NoSchedule rules and avoid duplicating existing tolerations", func() {
		By("creating both NoSchedule and PreferNoSchedule NodeReadinessRules")
		Expect(applyYAMLManifest(buildAdmissionTestRuleManifest("e2e-map-noschedule", admissionPolicyTaintKey, "NoSchedule"))).To(Succeed())
		Expect(applyYAMLManifest(buildAdmissionTestRuleManifest("e2e-map-prefer", preferNoScheduleTaintKey, "PreferNoSchedule"))).To(Succeed())

		By("waiting for both rules to be reconciled by the controller")
		Eventually(func(g Gomega) {
			finalizers, err := utils.Run(exec.Command("kubectl", "get", "nodereadinessrule", "e2e-map-prefer",
				"-o", "jsonpath={.metadata.finalizers}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(finalizers).To(ContainSubstring("readiness.node.x-k8s.io/cleanup-taints"))
		}, 30*time.Second, 2*time.Second).Should(Succeed())

		By("verifying only the NoSchedule taint key is synced and PreferNoSchedule remains absent")
		waitForConfigMapTaintKey(admissionPolicyTaintKey, true)
		consistentlyMissingFromConfigMap(preferNoScheduleTaintKey)
		waitForAdmissionToleration(true, admissionPolicyTaintKey)
		waitForAdmissionToleration(false, preferNoScheduleTaintKey)

		By("creating a DaemonSet that already defines the readiness toleration")
		dsDedup := "ds-existing-toleration"
		Expect(applyYAMLManifest(buildTestDaemonSetManifest(dsDedup, daemonSetOptions{
			tolerations: []tolerationSpec{{Key: admissionPolicyTaintKey, Operator: "Exists", Effect: "NoSchedule"}},
		}))).To(Succeed())

		By("verifying the toleration is present exactly once")
		tolerations, err := getDaemonSetTolerations(dsDedup)
		Expect(err).NotTo(HaveOccurred())
		Expect(countTolerationsForKey(tolerations, admissionPolicyTaintKey)).To(Equal(1))
	})

	It("should keep existing keyless Exists tolerations without adding per-key readiness tolerations", func() {
		By("creating two active NoSchedule NodeReadinessRules")
		Expect(applyYAMLManifest(buildAdmissionTestRuleManifest("e2e-map-wildcard-one", admissionPolicyTaintKey, "NoSchedule"))).To(Succeed())
		Expect(applyYAMLManifest(buildAdmissionTestRuleManifest("e2e-map-wildcard-two", admissionPolicySecondTaintKey, "NoSchedule"))).To(Succeed())

		By("waiting for both taint keys to sync to readiness-taints ConfigMap and admission")
		waitForConfigMapTaintKey(admissionPolicyTaintKey, true)
		waitForConfigMapTaintKey(admissionPolicySecondTaintKey, true)
		waitForAdmissionToleration(true, admissionPolicyTaintKey, admissionPolicySecondTaintKey)

		By("creating a DaemonSet with a keyless Exists NoSchedule toleration")
		dsKeylessNoSchedule := "ds-keyless-exists-noschedule"
		Expect(applyYAMLManifest(buildTestDaemonSetManifest(dsKeylessNoSchedule, daemonSetOptions{
			tolerations: []tolerationSpec{{Operator: "Exists", Effect: "NoSchedule"}},
		}))).To(Succeed())

		By("verifying the keyless NoSchedule toleration is kept without adding per-key readiness tolerations")
		tolerations, err := getDaemonSetTolerations(dsKeylessNoSchedule)
		Expect(err).NotTo(HaveOccurred())
		Expect(tolerations).To(HaveLen(1))
		Expect(tolerations[0]).To(Equal(tolerationSpec{Operator: "Exists", Effect: "NoSchedule"}))

		By("updating the DaemonSet with a keyless Exists NoSchedule toleration")
		Expect(applyYAMLManifest(buildTestDaemonSetManifest(dsKeylessNoSchedule, daemonSetOptions{
			dsAnnotationKey: "e2e-updated",
			dsAnnotationVal: "true",
			tolerations:     []tolerationSpec{{Operator: "Exists", Effect: "NoSchedule"}},
		}))).To(Succeed())

		By("verifying UPDATE keeps the keyless NoSchedule toleration without adding per-key readiness tolerations")
		updatedTolerations, err := getDaemonSetTolerations(dsKeylessNoSchedule)
		Expect(err).NotTo(HaveOccurred())
		Expect(updatedTolerations).To(HaveLen(1))
		Expect(updatedTolerations[0]).To(Equal(tolerationSpec{Operator: "Exists", Effect: "NoSchedule"}))

		By("creating a DaemonSet with a keyless Exists toleration omitting effect")
		dsKeylessAllEffects := "ds-keyless-exists-all-effects"
		Expect(applyYAMLManifest(buildTestDaemonSetManifest(dsKeylessAllEffects, daemonSetOptions{
			tolerations: []tolerationSpec{{Operator: "Exists"}},
		}))).To(Succeed())

		By("verifying the wildcard toleration is kept without adding per-key readiness tolerations")
		allEffectsTolerations, err := getDaemonSetTolerations(dsKeylessAllEffects)
		Expect(err).NotTo(HaveOccurred())
		Expect(allEffectsTolerations).To(HaveLen(1))
		Expect(allEffectsTolerations[0]).To(Equal(tolerationSpec{Operator: "Exists"}))

		By("creating a DaemonSet with a keyless Exists NoExecute toleration")
		dsKeylessNoExecute := "ds-keyless-exists-noexecute"
		Expect(applyYAMLManifest(buildTestDaemonSetManifest(dsKeylessNoExecute, daemonSetOptions{
			tolerations: []tolerationSpec{{Operator: "Exists", Effect: "NoExecute"}},
		}))).To(Succeed())

		By("verifying the non-matching NoExecute wildcard still receives both per-key NoSchedule tolerations")
		noExecuteTolerations, err := getDaemonSetTolerations(dsKeylessNoExecute)
		Expect(err).NotTo(HaveOccurred())
		Expect(noExecuteTolerations).To(HaveLen(3))
		Expect(noExecuteTolerations).To(ContainElement(tolerationSpec{Operator: "Exists", Effect: "NoExecute"}))
		Expect(countTolerationsForKey(noExecuteTolerations, admissionPolicyTaintKey)).To(Equal(1))
		Expect(countTolerationsForKey(noExecuteTolerations, admissionPolicySecondTaintKey)).To(Equal(1))
	})

	It("should remove taint key from ConfigMap when NodeReadinessRule is deleted", func() {
		By("creating an active NoSchedule NodeReadinessRule")
		Expect(applyYAMLManifest(buildAdmissionTestRuleManifest("e2e-map-delete-rule", admissionPolicyTaintKey, "NoSchedule"))).To(Succeed())

		By("waiting for taint key to appear in readiness-taints ConfigMap")
		waitForConfigMapTaintKey(admissionPolicyTaintKey, true)

		By("waiting for MutatingAdmissionPolicy to inject the taint key before deleting the rule")
		waitForAdmissionToleration(true, admissionPolicyTaintKey)

		By("deleting the NodeReadinessRule")
		_, err := utils.Run(exec.Command("kubectl", "delete", "nodereadinessrule", "e2e-map-delete-rule"))
		Expect(err).NotTo(HaveOccurred())

		By("verifying taint key is removed from readiness-taints ConfigMap")
		waitForConfigMapTaintKey(admissionPolicyTaintKey, false)

		By("waiting for MutatingAdmissionPolicy to stop injecting the deleted rule's taint key")
		waitForAdmissionToleration(false, admissionPolicyTaintKey)

		By("verifying newly created DaemonSets no longer receive the deleted rule's toleration")
		dsAfterDelete := "ds-after-rule-delete"
		Expect(applyYAMLManifest(buildTestDaemonSetManifest(dsAfterDelete, daemonSetOptions{}))).To(Succeed())

		tolerations, err := getDaemonSetTolerations(dsAfterDelete)
		Expect(err).NotTo(HaveOccurred())
		Expect(countTolerationsForKey(tolerations, admissionPolicyTaintKey)).To(Equal(0))
	})
})

type daemonSetOptions struct {
	dsAnnotationKey  string
	dsAnnotationVal  string
	podAnnotationKey string
	podAnnotationVal string
	tolerations      []tolerationSpec
}

func hasConfigMapTaintKey(taintKeys, key string) bool {
	return slices.Contains(strings.Split(strings.TrimSpace(taintKeys), ","), key)
}

func waitForConfigMapTaintKey(key string, shouldExist bool) {
	Eventually(func(g Gomega) {
		taintKeys, err := getReadinessTaintsConfigMapData()
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(hasConfigMapTaintKey(taintKeys, key)).To(Equal(shouldExist))
	}, 30*time.Second, 2*time.Second).Should(Succeed())
}

func waitForAdmissionToleration(shouldExist bool, keys ...string) {
	Eventually(func(g Gomega) {
		tolerations, err := dryRunDaemonSetTolerations()
		g.Expect(err).NotTo(HaveOccurred())
		for _, key := range keys {
			wantCount := 0
			if shouldExist {
				wantCount = 1
			}
			g.Expect(countTolerationsForKey(tolerations, key)).To(Equal(wantCount),
				"unexpected admission dry-run toleration count for key %s", key)
		}
	}, 30*time.Second, 2*time.Second).Should(Succeed())
}

func consistentlyMissingFromConfigMap(key string) {
	Consistently(func(g Gomega) {
		taintKeys, err := getReadinessTaintsConfigMapData()
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(hasConfigMapTaintKey(taintKeys, key)).To(BeFalse())
	}, 5*time.Second, 1*time.Second).Should(Succeed())
}

func applyYAMLManifest(manifest string) error {
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	_, err := utils.Run(cmd)
	return err
}

func buildAdmissionTestRuleManifest(name, taintKey, effect string) string {
	return fmt.Sprintf(`
apiVersion: readiness.node.x-k8s.io/v1alpha1
kind: NodeReadinessRule
metadata:
  name: %s
spec:
  conditions:
    - type: "e2e.admission/Ready"
      requiredStatus: "True"
  taint:
    key: %q
    effect: %q
  enforcementMode: "continuous"
  nodeSelector:
    matchLabels:
      e2e-test: "admission-policy"
`, name, taintKey, effect)
}

func buildTestDaemonSetManifest(name string, opts daemonSetOptions) string {
	dsAnnSection := ""
	if opts.dsAnnotationKey != "" {
		dsAnnSection = fmt.Sprintf("\n  annotations:\n    %s: %q", opts.dsAnnotationKey, opts.dsAnnotationVal)
	}
	podAnnSection := ""
	if opts.podAnnotationKey != "" {
		podAnnSection = fmt.Sprintf("\n      annotations:\n        %s: %q", opts.podAnnotationKey, opts.podAnnotationVal)
	}
	tolerationsSection := formatTolerationsSection(opts.tolerations)
	return fmt.Sprintf(`
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: %s
  namespace: %s%s
spec:
  selector:
    matchLabels:
      app: %s
  template:
    metadata:
      labels:
        app: %s%s
    spec:%s
      containers:
        - name: pause
          image: registry.k8s.io/pause:3.10
          imagePullPolicy: IfNotPresent
`, name, admissionPolicyTestNamespace, dsAnnSection, name, name, podAnnSection, tolerationsSection)
}

func formatTolerationsSection(tolerations []tolerationSpec) string {
	var items []string
	for _, t := range tolerations {
		var fields []string
		if t.Key != "" {
			fields = append(fields, fmt.Sprintf("key: %q", t.Key))
		}
		if t.Operator != "" {
			fields = append(fields, fmt.Sprintf("operator: %q", t.Operator))
		}
		if t.Value != "" {
			fields = append(fields, fmt.Sprintf("value: %q", t.Value))
		}
		if t.Effect != "" {
			fields = append(fields, fmt.Sprintf("effect: %q", t.Effect))
		}
		if len(fields) == 0 {
			continue
		}
		items = append(items, "\n        - "+strings.Join(fields, "\n          "))
	}
	if len(items) == 0 {
		return ""
	}
	return "\n      tolerations:" + strings.Join(items, "")
}

func getReadinessTaintsConfigMapData() (string, error) {
	cmd := exec.Command("kubectl", "get", "configmap", readinessTaintsConfigMapName,
		"-n", namespace, "-o", "jsonpath={.data.taint-keys}")
	return utils.Run(cmd)
}

func getDaemonSetTolerations(name string) ([]tolerationSpec, error) {
	cmd := exec.Command("kubectl", "get", "daemonset", name,
		"-n", admissionPolicyTestNamespace, "-o", "jsonpath={.spec.template.spec.tolerations}")
	output, err := utils.Run(cmd)
	if err != nil {
		return nil, err
	}
	return parseTolerationsOutput(output)
}

func dryRunDaemonSetTolerations() ([]tolerationSpec, error) {
	manifest := buildTestDaemonSetManifest("admission-probe", daemonSetOptions{})
	cmd := exec.Command("kubectl", "create", "--dry-run=server", "-f", "-", "-o", "jsonpath={.spec.template.spec.tolerations}")
	cmd.Stdin = strings.NewReader(manifest)
	output, err := utils.Run(cmd)
	if err != nil {
		return nil, err
	}
	return parseTolerationsOutput(output)
}

func parseTolerationsOutput(output string) ([]tolerationSpec, error) {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return nil, nil
	}
	var tolerations []tolerationSpec
	if err := json.Unmarshal([]byte(trimmed), &tolerations); err != nil {
		return nil, fmt.Errorf("failed to parse DaemonSet tolerations %q: %w", trimmed, err)
	}
	return tolerations, nil
}

func countTolerationsForKey(tolerations []tolerationSpec, key string) int {
	count := 0
	for _, t := range tolerations {
		if t.Key == key && t.Operator == "Exists" && t.Effect == "NoSchedule" {
			count++
		}
	}
	return count
}
