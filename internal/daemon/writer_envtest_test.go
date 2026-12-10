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

package daemon

import (
	"context"
	"os"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// TestNodeConditionWriterAgainstRealAPIServer exercises Server-Side Apply
// ownership, merge, pending carry-over across restart, and pruning (including
// pruning the last remaining condition) against a real kube-apiserver when
// KUBEBUILDER_ASSETS is configured (as in `make test`).
func TestNodeConditionWriterAgainstRealAPIServer(t *testing.T) {
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; skipping real kube-apiserver SSA test")
	}

	env := &envtest.Environment{
		BinaryAssetsDirectory: assets,
		UseExistingCluster:    new(bool),
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	defer func() {
		if stopErr := env.Stop(); stopErr != nil {
			t.Errorf("stop envtest: %v", stopErr)
		}
	}()

	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("new clientset: %v", err)
	}

	ctx := context.Background()
	const nodeName = "envtest-node-1"
	node, err := client.CoreV1().Nodes().Create(ctx, &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("create node: %v", err)
	}
	// Seed kubelet's Ready condition under a distinct field manager.
	node.Status.Conditions = []corev1.NodeCondition{{
		Type:               corev1.NodeReady,
		Status:             corev1.ConditionTrue,
		Reason:             "KubeletReady",
		LastTransitionTime: metav1.NewTime(time.Now().Truncate(time.Second)),
	}}
	if _, err := client.CoreV1().Nodes().UpdateStatus(ctx, node, metav1.UpdateOptions{FieldManager: "kubelet"}); err != nil {
		t.Fatalf("seed kubelet condition: %v", err)
	}

	getConds := func(t *testing.T) (map[string]corev1.NodeCondition, *corev1.Node) {
		t.Helper()
		n, err := client.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get node: %v", err)
		}
		m := make(map[string]corev1.NodeCondition, len(n.Status.Conditions))
		for _, c := range n.Status.Conditions {
			m[string(c.Type)] = c
		}
		return m, n
	}

	clk := clocktesting.NewFakeClock(time.Now().Truncate(time.Second))
	w := NewNodeConditionWriter(client, nodeName, clk, nil)

	// 1. Fresh node with only a pending condition: must not claim managedFields or write.
	if err := w.Sync(ctx, nil, sets.New("cni.example.io/NetworkReady")); err != nil {
		t.Fatalf("initial pending sync: %v", err)
	}
	conds, fresh := getConds(t)
	if hasFieldManager(fresh, fieldManager) {
		t.Fatalf("fieldManager %q unexpectedly claimed on fresh node during pending sync", fieldManager)
	}
	if _, ok := conds["cni.example.io/NetworkReady"]; ok {
		t.Fatalf("pending unpublished condition must remain absent")
	}

	// 2. Publish two conditions via SSA: kubelet's Ready must survive.
	if err := w.Sync(ctx, []DesiredCondition{
		{Type: "cni.example.io/NetworkReady", Status: corev1.ConditionTrue, Reason: "AllCriticalPodsReady", Message: "1/1 ready"},
		{Type: "gpu.example.io/DeviceReady", Status: corev1.ConditionFalse, Reason: "NoMatchingPods", Message: "0/0"},
	}, sets.New[string]()); err != nil {
		t.Fatalf("publish two conditions: %v", err)
	}
	conds, _ = getConds(t)
	if conds[string(corev1.NodeReady)].Status != corev1.ConditionTrue {
		t.Fatalf("kubelet NodeReady was clobbered")
	}
	if conds["cni.example.io/NetworkReady"].Status != corev1.ConditionTrue {
		t.Fatalf("NetworkReady = %v, want True", conds["cni.example.io/NetworkReady"].Status)
	}
	if conds["gpu.example.io/DeviceReady"].Status != corev1.ConditionFalse {
		t.Fatalf("DeviceReady = %v, want False", conds["gpu.example.io/DeviceReady"].Status)
	}
	firstTransition := conds["cni.example.io/NetworkReady"].LastTransitionTime

	// 3. Simulated daemon restart mid-debounce: fresh writer carries pending NetworkReady
	// over unchanged (preserving transition time) and prunes removed DeviceReady.
	clk.Step(2 * time.Minute)
	restarted := NewNodeConditionWriter(client, nodeName, clk, nil)
	if err := restarted.Sync(ctx, nil, sets.New("cni.example.io/NetworkReady")); err != nil {
		t.Fatalf("post-restart pending sync: %v", err)
	}
	conds, _ = getConds(t)
	if _, ok := conds["gpu.example.io/DeviceReady"]; ok {
		t.Errorf("removed DeviceReady was not pruned after restart")
	}
	if got, ok := conds["cni.example.io/NetworkReady"]; !ok || got.Status != corev1.ConditionTrue {
		t.Fatalf("pending NetworkReady lost across restart: ok=%v got=%+v", ok, got)
	} else if !got.LastTransitionTime.Equal(&firstTransition) {
		t.Errorf("LastTransitionTime changed across pending carry-over: %v -> %v", firstTransition, got.LastTransitionTime)
	}

	// 4. Remove the LAST remaining config: empty desired + empty pending must prune
	// NetworkReady on the real apiserver while leaving kubelet's NodeReady intact.
	if err := restarted.Sync(ctx, nil, sets.New[string]()); err != nil {
		t.Fatalf("prune last condition: %v", err)
	}
	conds, _ = getConds(t)
	if _, ok := conds["cni.example.io/NetworkReady"]; ok {
		t.Errorf("last owned condition NetworkReady was NOT pruned by real apiserver SSA")
	}
	if conds[string(corev1.NodeReady)].Status != corev1.ConditionTrue {
		t.Errorf("kubelet NodeReady was clobbered when pruning last daemon condition")
	}
}
