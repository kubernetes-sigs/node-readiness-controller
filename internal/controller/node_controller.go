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
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	readinessv1alpha1 "sigs.k8s.io/node-readiness-controller/api/v1alpha1"
	"sigs.k8s.io/node-readiness-controller/internal/metrics"
)

// NodeReconciler reconciles a Node object.
type NodeReconciler struct {
	client.Client
	Scheme                  *runtime.Scheme
	Controller              *RuleReadinessController
	MaxConcurrentReconciles int // caps how many nodes are reconciled concurrently
}

// SetupWithManager sets up the controller with the Manager.
func (r *NodeReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	concurrency := max(r.MaxConcurrentReconciles, 1)
	return ctrl.NewControllerManagedBy(mgr).
		Named("node").
		WithOptions(controller.Options{MaxConcurrentReconciles: concurrency}).
		For(&corev1.Node{}, builder.WithPredicates(predicate.Funcs{
			CreateFunc: func(e event.CreateEvent) bool {
				log := ctrl.LoggerFrom(ctx)
				n, ok := e.Object.(*corev1.Node)
				if !ok {
					log.V(4).Info("Expected Node", "type", fmt.Sprintf("%T", e.Object))
					return false
				}
				log.V(4).Info("NodeReconciler processing node create event", "node", n.GetName())
				return true
			},
			UpdateFunc: func(e event.UpdateEvent) bool {
				log := ctrl.LoggerFrom(ctx)
				oldNode := e.ObjectOld.(*corev1.Node)
				newNode := e.ObjectNew.(*corev1.Node)

				conditionsChanged := !conditionsEqual(oldNode.Status.Conditions, newNode.Status.Conditions)
				taintsChanged := !taintsEqual(oldNode.Spec.Taints, newNode.Spec.Taints)
				labelsChanged := !labelsEqual(oldNode.Labels, newNode.Labels)

				shouldReconcile := conditionsChanged || taintsChanged || labelsChanged

				if shouldReconcile {
					log.V(4).Info("NodeReconciler processing node update event",
						"node", newNode.Name,
						"conditionsChanged", conditionsChanged,
						"taintsChanged", taintsChanged,
						"labelsChanged", labelsChanged)
				}

				return shouldReconcile
			},
		})).
		Complete(r)
}

// +kubebuilder:rbac:groups=core,resources=nodes,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=core,resources=nodes/status,verbs=get

// NodeReconciler handles node changes

func (r *NodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	log.Info("Reconciling node", "node", req.Name)

	// Fetch the node
	node := &corev1.Node{}
	if err := r.Get(ctx, req.NamespacedName, node); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Process node against all applicable rules
	if err := r.Controller.processNodeAgainstAllRules(ctx, node); err != nil {
		return ctrl.Result{}, err
	}

	// Update the NodeReadinessEvaluation for this node.
	if r.Controller.EnableNRE {
		r.Controller.updateNREForNode(ctx, node)
	}

	return ctrl.Result{}, nil
}

// processNodeAgainstAllRules processes a single node against all applicable rules.
func (r *RuleReadinessController) processNodeAgainstAllRules(ctx context.Context, node *corev1.Node) error {
	log := ctrl.LoggerFrom(ctx)

	// Get all known (cached) applicable rules for this node
	applicableRules := r.getApplicableRulesForNode(ctx, node)
	var errs []error
	log.Info("Processing node against rules", "node", node.Name, "ruleCount", len(applicableRules))

	for _, rule := range applicableRules {
		log.V(4).Info("Processing rule from cache",
			"node", node.Name,
			"rule", rule.Name,
			"resourceVersion", rule.ResourceVersion,
			"generation", rule.Generation)

		if !rule.DeletionTimestamp.IsZero() {
			log.V(4).Info("Skipping rule being deleted",
				"node", node.Name,
				"rule", rule.Name)
			continue
		}

		// Skip if bootstrap-only and already completed
		if rule.Spec.EnforcementMode == readinessv1alpha1.EnforcementModeBootstrapOnly && r.isBootstrapCompleted(ctx, node.Name, rule.Name, rule.GetUID()) {
			log.Info("Skipping bootstrap-only rule - already completed",
				"node", node.Name, "rule", rule.Name)
			continue
		}

		// Skip if dry run
		if rule.Spec.DryRun {
			log.Info("Skipping rule - dry run mode",
				"node", node.Name, "rule", rule.Name)
			continue
		}

		// Recover a missing TaintAppliedAt/TaintObservedAt anchor before evaluating the rule.
		// Skip repeated recovery checks once attempts are exhausted.
		if rule.Spec.EnforcementMode == readinessv1alpha1.EnforcementModeBootstrapOnly &&
			r.hasTaintBySpec(node, rule.Spec.Taint) &&
			r.taintAnchorMissing(rule, node.Name) &&
			r.shouldAttemptTaintAppliedAtRecovery(rule.Name, node.Name) {
			recovered := r.recoverTaintAppliedAtFromAPI(ctx, rule, node.Name)
			r.recordTaintAppliedAtRecoveryOutcome(rule.Name, node.Name, recovered)
		}

		log.Info("Evaluating rule for node",
			"node", node.Name,
			"rule", rule.Name,
			"ruleResourceVersion", rule.ResourceVersion)

		evalErr := r.evaluateRuleForNode(ctx, rule, node)
		if evalErr != nil {
			log.Error(evalErr, "Failed to evaluate rule for node",
				"node", node.Name, "rule", rule.Name)
			// Continue with other rules even if one fails
			r.recordNodeFailure(rule, node.Name, string(metrics.FailureReasonEvaluationError), evalErr.Error())
			errs = append(errs, evalErr)
			metrics.Failures.WithLabelValues(rule.Name, string(metrics.FailureReasonEvaluationError)).Inc()
		} else {
			// Clear any stale failures from previous reconciliation attempts.
			r.clearNodeFailure(rule, node.Name)
		}

		// Persist the rule status
		log.V(4).Info("Attempting to persist rule status",
			"node", node.Name,
			"rule", rule.Name,
			"resourceVersion", rule.ResourceVersion)

		var successfullyPatchedRule *readinessv1alpha1.NodeReadinessRule

		delta := nodeStatusDelta{
			evaluations: make(map[string]readinessv1alpha1.NodeEvaluation),
			failures:    make(map[string]*readinessv1alpha1.NodeFailure),
		}

		if evalErr != nil {
			// On evaluation failure, record the failure in delta and do not populate delta.evaluations
			// so any stale evaluation isn't persisted.
			for _, failure := range rule.Status.FailedNodes {
				if failure.NodeName == node.Name {
					failureCopy := failure
					delta.failures[node.Name] = &failureCopy
					break
				}
			}
		} else {
			// On evaluation success, clear any previously-recorded failure for this node and record the fresh evaluation.
			delta.failures[node.Name] = nil

			var updatedFailedNodes []readinessv1alpha1.NodeFailure
			for _, failure := range rule.Status.FailedNodes {
				if failure.NodeName != node.Name {
					updatedFailedNodes = append(updatedFailedNodes, failure)
				}
			}
			rule.Status.FailedNodes = updatedFailedNodes

			for _, eval := range rule.Status.NodeEvaluations {
				if eval.NodeName == node.Name {
					delta.evaluations[node.Name] = eval
					break
				}
			}
		}

		err := r.patchRuleStatusWithOptimisticLock(ctx, rule.Name, func(latestRule *readinessv1alpha1.NodeReadinessRule) {
			applyNodeStatusDelta(latestRule, preserveTaintAnchors(latestRule, delta))
			successfullyPatchedRule = latestRule
		})

		if err != nil {
			log.Error(err, "Failed to update rule status after node evaluation",
				"node", node.Name,
				"rule", rule.Name,
				"resourceVersion", rule.ResourceVersion)
			// continue with other rules
			errs = append(errs, err)
		} else {
			log.V(4).Info("Successfully persisted rule status from node reconciler",
				"node", node.Name,
				"rule", rule.Name,
				"newResourceVersion", rule.ResourceVersion)

			if r.EnableNodeStateMetrics {
				if successfullyPatchedRule != nil {
					r.SyncNodeStateMetrics(ctx, successfullyPatchedRule)
				}
			}
		}
	}

	return errors.Join(errs...)
}

// preserveTaintAnchors returns a copy of delta in which each evaluation keeps the
// TaintAppliedAt/TaintObservedAt already persisted on latest for the same node.
// Each field is handled independently: a zero value in delta is filled from latest,
// a non-zero value in delta is never overwritten, and an anchor is never cleared.
// latest must be the freshly fetched rule inside the patch closure; delta is not mutated,
// so it is safe to call once per retry attempt.
func preserveTaintAnchors(latest *readinessv1alpha1.NodeReadinessRule, delta nodeStatusDelta) nodeStatusDelta {
	if len(delta.evaluations) == 0 {
		return delta
	}

	preserved := nodeStatusDelta{
		evaluations: make(map[string]readinessv1alpha1.NodeEvaluation, len(delta.evaluations)),
		failures:    delta.failures,
	}
	for name, eval := range delta.evaluations {
		preserved.evaluations[name] = eval
	}

	for _, existing := range latest.Status.NodeEvaluations {
		eval, ok := preserved.evaluations[existing.NodeName]
		if !ok {
			continue
		}
		if eval.TaintAppliedAt.IsZero() && !existing.TaintAppliedAt.IsZero() {
			eval.TaintAppliedAt = existing.TaintAppliedAt
		}
		if eval.TaintObservedAt.IsZero() && !existing.TaintObservedAt.IsZero() {
			eval.TaintObservedAt = existing.TaintObservedAt
		}
		preserved.evaluations[existing.NodeName] = eval
	}
	return preserved
}

const maxTaintAnchorRecoveryAttempts = 2

// Reports whether the cached evaluation is missing TaintAppliedAt or TaintObservedAt.
func (r *RuleReadinessController) taintAnchorMissing(rule *readinessv1alpha1.NodeReadinessRule, nodeName string) bool {
	r.ruleCacheMutex.Lock()
	defer r.ruleCacheMutex.Unlock()

	prevEval := r.getPreviousNodeEvaluation(rule, nodeName)
	return prevEval == nil || prevEval.TaintAppliedAt.IsZero() && prevEval.TaintObservedAt.IsZero()
}

// Reports whether recovery should still be attempted.
func (r *RuleReadinessController) shouldAttemptTaintAppliedAtRecovery(ruleName, nodeName string) bool {
	r.taintAnchorRecoveryMutex.Lock()
	defer r.taintAnchorRecoveryMutex.Unlock()

	return r.taintAnchorRecoveryAttempts[ruleName+"/"+nodeName] < maxTaintAnchorRecoveryAttempts
}

// Records the outcome of a recovery attempt.
func (r *RuleReadinessController) recordTaintAppliedAtRecoveryOutcome(ruleName, nodeName string, recovered bool) {
	key := ruleName + "/" + nodeName

	r.taintAnchorRecoveryMutex.Lock()
	defer r.taintAnchorRecoveryMutex.Unlock()

	if recovered {
		delete(r.taintAnchorRecoveryAttempts, key)
		return
	}
	if r.taintAnchorRecoveryAttempts == nil {
		r.taintAnchorRecoveryAttempts = make(map[string]int)
	}
	r.taintAnchorRecoveryAttempts[key]++
}

// Clears recovery tracking for a deleted rule.
func (r *RuleReadinessController) clearTaintAppliedAtRecoveryForRule(ruleName string) {
	prefix := ruleName + "/"

	r.taintAnchorRecoveryMutex.Lock()
	defer r.taintAnchorRecoveryMutex.Unlock()

	for key := range r.taintAnchorRecoveryAttempts {
		if strings.HasPrefix(key, prefix) {
			delete(r.taintAnchorRecoveryAttempts, key)
		}
	}
}

// Clears recovery tracking for a rule/node pair.
func (r *RuleReadinessController) clearTaintAppliedAtRecoveryForNode(ruleName, nodeName string) {
	r.taintAnchorRecoveryMutex.Lock()
	defer r.taintAnchorRecoveryMutex.Unlock()

	delete(r.taintAnchorRecoveryAttempts, ruleName+"/"+nodeName)
}

// Recovers a missing TaintAppliedAt/TaintObservedAt from the API and updates the cached rule.
// Returns true if an existing anchor was found.
func (r *RuleReadinessController) recoverTaintAppliedAtFromAPI(ctx context.Context, rule *readinessv1alpha1.NodeReadinessRule, nodeName string) bool {
	log := ctrl.LoggerFrom(ctx)

	const (
		attempts = 3
		delay    = 500 * time.Millisecond
	)

	for i := range attempts {
		if i > 0 {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(delay):
			}
		}

		latestRule := &readinessv1alpha1.NodeReadinessRule{}
		if err := r.Get(ctx, client.ObjectKey{Name: rule.Name}, latestRule); err != nil {
			log.V(4).Info("Failed to refresh rule for TaintAppliedAt recovery",
				"rule", rule.Name, "node", nodeName, "error", err.Error())
			continue
		}

		for _, eval := range latestRule.Status.NodeEvaluations {
			if eval.NodeName != nodeName {
				continue
			}
			if eval.TaintAppliedAt.IsZero() && eval.TaintObservedAt.IsZero() {
				continue
			}

			r.ruleCacheMutex.Lock()
			nodeEval := r.getOrCreateNodeEvaluation(rule, nodeName)
			if nodeEval.TaintAppliedAt.IsZero() && !eval.TaintAppliedAt.IsZero() {
				nodeEval.TaintAppliedAt = eval.TaintAppliedAt
			}
			if nodeEval.TaintObservedAt.IsZero() && !eval.TaintObservedAt.IsZero() {
				nodeEval.TaintObservedAt = eval.TaintObservedAt
			}

			if cachedRule, ok := r.ruleCache[rule.Name]; ok {
				cachedNodeEval := r.getOrCreateNodeEvaluation(cachedRule, nodeName)
				if cachedNodeEval.TaintAppliedAt.IsZero() && !eval.TaintAppliedAt.IsZero() {
					cachedNodeEval.TaintAppliedAt = eval.TaintAppliedAt
				}
				if cachedNodeEval.TaintObservedAt.IsZero() && !eval.TaintObservedAt.IsZero() {
					cachedNodeEval.TaintObservedAt = eval.TaintObservedAt
				}
			}
			r.ruleCacheMutex.Unlock()

			log.V(4).Info("Recovered taint anchor(s) from API into stale cache entry",
				"rule", rule.Name, "node", nodeName,
				"taintAppliedAt", eval.TaintAppliedAt, "taintObservedAt", eval.TaintObservedAt)
			return true
		}
	}
	return false
}

// getConditionStatus gets the status of a condition on a node.
// If the condition is not present, defaultStatus is returned with found=false.
func (r *RuleReadinessController) getConditionStatus(
	node *corev1.Node,
	conditionType string,
	defaultStatus corev1.ConditionStatus,
) (corev1.ConditionStatus, bool) {
	for _, condition := range node.Status.Conditions {
		if string(condition.Type) == conditionType {
			return condition.Status, true
		}
	}
	return defaultStatus, false
}

// hasTaintBySpec checks if a node has a specific taint.
func (r *RuleReadinessController) hasTaintBySpec(node *corev1.Node, taintSpec corev1.Taint) bool {
	for _, taint := range node.Spec.Taints {
		if taint.Key == taintSpec.Key && taint.Effect == taintSpec.Effect {
			return true
		}
	}
	return false
}

// addTaintBySpec adds the rule's taint to a node. It returns whether the
// taint was added. For bootstrap-only rule, if completion annotation is
// already on the node, the add is refused.
// We use client.MergeFromWithOptimisticLock because patching a list with a
// JSON merge patch can cause races due to the fact that it fully replaces
// the list on a change. Optimistic locking ensures the patch fails with a
// conflict error if the node was modified concurrently, allowing the
// controller to retry with fresh state.
func (r *RuleReadinessController) addTaintBySpec(ctx context.Context, node *corev1.Node, rule *readinessv1alpha1.NodeReadinessRule) (bool, error) {
	log := ctrl.LoggerFrom(ctx)
	taintSpec := rule.Spec.Taint
	added := false

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		added = false

		// Fetch latest node state
		latestNode := &corev1.Node{}
		if err := r.Get(ctx, client.ObjectKey{Name: node.Name}, latestNode); err != nil {
			return err
		}

		// Check if taint already exists
		if r.hasTaintBySpec(latestNode, taintSpec) {
			return nil
		}

		if rule.Spec.EnforcementMode == readinessv1alpha1.EnforcementModeBootstrapOnly &&
			nodeHasBootstrapAnnotation(latestNode, rule) {
			log.Info("Skipping taint addition - bootstrap already completed",
				"node", latestNode.Name, "rule", rule.Name, "taint", taintSpec.Key)
			return nil
		}

		stored := latestNode.DeepCopy()
		latestNode.Spec.Taints = append(latestNode.Spec.Taints, taintSpec)
		if err := r.Patch(ctx, latestNode, client.MergeFromWithOptions(stored, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}

		message := fmt.Sprintf("Taint '%s:%s' added by rule '%s'", taintSpec.Key, taintSpec.Effect, rule.Name)
		r.EventRecorder.Eventf(latestNode, nil, corev1.EventTypeNormal, "TaintAdded", "AddTaint", "%s", message)

		// Update the original node reference with the latest state
		*node = *latestNode

		added = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return added, nil
}

// removeTaintBySpec removes a taint from a node.
func (r *RuleReadinessController) removeTaintBySpec(ctx context.Context, node *corev1.Node, taintSpec corev1.Taint, ruleName string) error {
	_, err := r.removeTaint(ctx, node, taintSpec, ruleName, nil)
	return err
}

// removeTaintAndCompleteBootstrap removes the rule's taint and writes the
// bootstrap completion annotation.
func (r *RuleReadinessController) removeTaintAndCompleteBootstrap(ctx context.Context, node *corev1.Node, rule *readinessv1alpha1.NodeReadinessRule) error {
	log := ctrl.LoggerFrom(ctx)

	annotations := map[string]string{
		bootstrapAnnotationKey(rule.GetUID()): bootstrapAnnotationValue(rule.Name),
	}
	marked, err := r.removeTaint(ctx, node, rule.Spec.Taint, rule.Name, annotations)
	if err != nil {
		return err
	}
	if marked {
		log.Info("Marked bootstrap completed", "node", node.Name, "rule", rule.Name, "uid", rule.GetUID())
		metrics.BootstrapCompleted.WithLabelValues(rule.Name).Inc()
	}
	return nil
}

// removeTaint removes taintSpec from the node and sets any of the given
// annotations if not already present atomically in the same patch
// It returns whether any annotation was newly written.
// We use client.MergeFromWithOptimisticLock because patching a list with a
// JSON merge patch can cause races due to the fact that it fully replaces
// the list on a change. Optimistic locking ensures the patch fails with a
// conflict error if the node was modified concurrently, allowing the
// controller to retry with fresh state.
func (r *RuleReadinessController) removeTaint(ctx context.Context, node *corev1.Node, taintSpec corev1.Taint, ruleName string, annotations map[string]string) (bool, error) {
	hasNewAnnotations := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		// Fetch latest node state
		latestNode := &corev1.Node{}
		if err := r.Get(ctx, client.ObjectKey{Name: node.Name}, latestNode); err != nil {
			return err
		}

		hasTaint := r.hasTaintBySpec(latestNode, taintSpec)
		var missing []string
		for key := range annotations {
			if _, exists := latestNode.Annotations[key]; !exists {
				missing = append(missing, key)
			}
		}

		hasNewAnnotations = len(missing) > 0
		// Check if taint is already absent and no annotations to add
		if !hasTaint && !hasNewAnnotations {
			return nil
		}

		stored := latestNode.DeepCopy()
		if hasTaint {
			var newTaints []corev1.Taint
			for _, taint := range latestNode.Spec.Taints {
				if taint.Key != taintSpec.Key || taint.Effect != taintSpec.Effect {
					newTaints = append(newTaints, taint)
				}
			}
			latestNode.Spec.Taints = newTaints
		}
		if latestNode.Annotations == nil && hasNewAnnotations {
			latestNode.Annotations = make(map[string]string)
		}
		for _, key := range missing {
			latestNode.Annotations[key] = annotations[key]
		}
		if err := r.Patch(ctx, latestNode, client.MergeFromWithOptions(stored, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}

		if hasTaint {
			message := fmt.Sprintf("Taint '%s:%s' removed by rule '%s'", taintSpec.Key, taintSpec.Effect, ruleName)
			r.EventRecorder.Eventf(latestNode, nil, corev1.EventTypeNormal, "TaintRemoved", "RemoveTaint", "%s", message)
		}

		// Update the original node reference with the latest state
		*node = *latestNode

		return nil
	})
	if err != nil {
		return false, err
	}
	return hasNewAnnotations, nil
}

// nodeHasBootstrapAnnotation reports whether the given node object carries
// the rule's bootstrap completion annotation (UID-based or legacy key).
func nodeHasBootstrapAnnotation(node *corev1.Node, rule *readinessv1alpha1.NodeReadinessRule) bool {
	_, existsNew := node.Annotations[bootstrapAnnotationKey(rule.GetUID())]
	_, existsLegacy := node.Annotations[legacyBootstrapAnnotationKey(rule.Name)]
	return existsNew || existsLegacy
}

func (r *RuleReadinessController) isBootstrapCompleted(ctx context.Context, nodeName string, ruleName string, ruleUID types.UID) bool {
	node := &corev1.Node{}
	if err := r.Get(ctx, client.ObjectKey{Name: nodeName}, node); err != nil {
		return false
	}
	_, existsNew := node.Annotations[bootstrapAnnotationKey(ruleUID)]
	_, existsLegacy := node.Annotations[legacyBootstrapAnnotationKey(ruleName)]
	return existsNew || existsLegacy
}

// markBootstrapCompleted records bootstrap completion for a rule when a
// node didnt have a taint remove action. For the nodes already carrying taint,
// it is deferred and handled eventually by removeTaintAndCompleteBootstrap.
// It returns the error that prevented the annotation from being written, so that the caller records a node failure and the reconcile is retried.
func (r *RuleReadinessController) markBootstrapCompleted(ctx context.Context, nodeName string, rule *readinessv1alpha1.NodeReadinessRule) error {
	log := ctrl.LoggerFrom(ctx)
	marked := false
	deferred := false
	annotationKey := bootstrapAnnotationKey(rule.GetUID())

	// The optimistic lock here protects from a race-condition adding a taint between hasTaintBySpec
	// check and mark completed annotation patch from concurrent reconciliations.
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		node := &corev1.Node{}
		if err := r.Get(ctx, client.ObjectKey{Name: nodeName}, node); err != nil {
			return err
		}

		// Check if already marked to avoid unnecessary updates.
		if _, exists := node.Annotations[annotationKey]; exists {
			return nil
		}

		if r.hasTaintBySpec(node, rule.Spec.Taint) {
			deferred = true
			return nil
		}
		deferred = false

		stored := node.DeepCopy()

		// Initialize annotations map if nil.
		if node.Annotations == nil {
			node.Annotations = make(map[string]string)
		}

		node.Annotations[annotationKey] = bootstrapAnnotationValue(rule.Name)
		if err := r.Patch(ctx, node, client.MergeFromWithOptions(stored, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}

		marked = true
		return nil
	})

	switch {
	case err != nil:
		log.Error(err, "Failed to mark bootstrap completed", "node", nodeName, "rule", rule.Name, "uid", rule.GetUID())
		metrics.Failures.WithLabelValues(rule.Name, string(metrics.FailureReasonAnnotationPatchFailed)).Inc()
		return err
	case deferred:
		log.Info("Deferring bootstrap completion - rule taint still present on node",
			"node", nodeName, "rule", rule.Name, "taint", rule.Spec.Taint.Key)
	case marked:
		log.Info("Marked bootstrap completed", "node", nodeName, "rule", rule.Name, "uid", rule.GetUID())
		metrics.BootstrapCompleted.WithLabelValues(rule.Name).Inc()
	default:
		log.V(4).Info("Bootstrap already completed", "node", nodeName, "rule", rule.Name, "uid", rule.GetUID())
	}
	return nil
}

// recordNodeFailure records a failure for a specific node.
func (r *RuleReadinessController) recordNodeFailure(
	rule *readinessv1alpha1.NodeReadinessRule,
	nodeName, reason, message string,
) {
	// Remove any existing failure for this node
	var failedNodes []readinessv1alpha1.NodeFailure
	for _, failure := range rule.Status.FailedNodes {
		if failure.NodeName != nodeName {
			failedNodes = append(failedNodes, failure)
		}
	}

	// Add new failure
	failedNodes = append(failedNodes, readinessv1alpha1.NodeFailure{
		NodeName:           nodeName,
		Reason:             reason,
		Message:            message,
		LastEvaluationTime: metav1.Now(),
	})

	rule.Status.FailedNodes = failedNodes
}

// clearNodeFailure removes any failure record for a specific node from the rule status.
func (r *RuleReadinessController) clearNodeFailure(rule *readinessv1alpha1.NodeReadinessRule, nodeName string) {
	var failedNodes []readinessv1alpha1.NodeFailure
	for _, failure := range rule.Status.FailedNodes {
		if failure.NodeName != nodeName {
			failedNodes = append(failedNodes, failure)
		}
	}
	rule.Status.FailedNodes = failedNodes
}

// SyncNodeStateMetrics synchronizes the NodesByState Prometheus metrics with the current rule status.
func (r *RuleReadinessController) SyncNodeStateMetrics(ctx context.Context, rule *readinessv1alpha1.NodeReadinessRule) {
	var ready, notReady, bootstrapping float64

	for _, eval := range rule.Status.NodeEvaluations {
		if eval.TaintStatus == readinessv1alpha1.TaintStatusAbsent {
			ready++
		} else {
			// The taint is still present.
			if rule.Spec.EnforcementMode == readinessv1alpha1.EnforcementModeBootstrapOnly {
				// In BootstrapOnly mode, if the taint is present, it is still bootstrapping.
				bootstrapping++
			} else {
				notReady++
			}
		}
	}

	metrics.NodesByState.WithLabelValues(rule.Name, string(metrics.NodeStateReady)).Set(ready)
	metrics.NodesByState.WithLabelValues(rule.Name, string(metrics.NodeStateNotReady)).Set(notReady)
	metrics.NodesByState.WithLabelValues(rule.Name, string(metrics.NodeStateBootstrapping)).Set(bootstrapping)
}
