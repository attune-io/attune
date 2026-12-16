/*
Copyright 2026.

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
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
	"github.com/attune-io/attune/internal/lifecycle"
	rsmetrics "github.com/attune-io/attune/internal/metrics"
	"github.com/attune-io/attune/internal/operatormetrics"
	"github.com/attune-io/attune/internal/resize"
	"github.com/attune-io/attune/internal/safety"
	"github.com/attune-io/attune/internal/throttle"
)

// runImmediateSafetyCheck performs an immediate post-apply safety check on a
// freshly resized pod. Only critical statuses (OOMKill, restart+2) revert
// immediately; NotReady, throttle, and SLO wait for the observation period.
// If auto-revert is not enabled it returns ("", nil). A non-nil error means
// the check itself failed (the caller should defer to the observation cycle).
// A non-empty revertReason means the pod is unsafe and should be reverted.
func (r *AttunePolicyReconciler) runImmediateSafetyCheck(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	record safety.ResizeRecord,
) (revertReason string, err error) {
	if !autoRevertEnabled(policy.Spec.UpdateStrategy) {
		return "", nil
	}

	logger := log.FromContext(ctx)
	pod, getErr := r.Clientset.CoreV1().Pods(record.Namespace).Get(ctx, record.PodName, metav1.GetOptions{})
	if getErr != nil {
		logger.Error(getErr, "Safety check failed, deferring to observation cycle",
			"pod", record.PodName)
		return "", getErr
	}
	if v := safety.CheckCriticalStatuses(pod, record); v != nil {
		if _, suppress := r.oomBumpRevertGate(ctx, policy, pod, record, v.Reason, r.now()); suppress {
			logger.Info("OOM bump hold suppresses revert",
				"pod", record.PodName, "container", record.Container, "reason", v.Reason)
			return "", nil
		}
		logger.Info("Safety violation detected, reverting",
			"pod", record.PodName, "reason", v.Reason)
		return v.Reason, nil
	}
	return "", nil
}

const (
	reasonEvictionLastReplica = "eviction_last_replica"
	reasonEvictionListFailed  = "eviction_list_failed"
	reasonEvictionNoSelector  = "eviction_no_selector"
	reasonEvictionDenied      = "eviction_denied"

	// evictionReplicaPageSize is the live last-replica List page size.
	// Count stops as soon as two Ready pods are visible.
	evictionReplicaPageSize = int64(50)
)

// tryEvictionFallback attempts to evict a pod as a fallback when in-place
// resize fails. It checks safety guards before evicting:
//   - Never evict the last replica of a workload
//   - The Eviction API itself enforces PodDisruptionBudgets
//
// Returns evicted=true when the eviction was submitted. When evicted is
// false, reason is a free-form history token: eviction_last_replica,
// eviction_list_failed, eviction_no_selector, or eviction_denied.
func (r *AttunePolicyReconciler) tryEvictionFallback(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	pod *corev1.Pod,
	workload client.Object,
	workloadName, containerName string,
	resizer *resize.PodResizer,
) (evicted bool, reason string) {
	logger := log.FromContext(ctx)

	// Safety: never evict the last Ready replica. Pending and NotReady
	// pods do not count, even when their phase is Running.
	podSel, selErr := r.podSelector(workload)
	if selErr != nil || podSel == nil {
		logger.Info("Skipping eviction fallback: workload has no pod selector labels",
			"pod", pod.Name, "workload", workloadName)
		operatormetrics.EvictionTotal.WithLabelValues(pod.Namespace, workloadName, "no_selector").Inc()
		r.emitEventOnce(policy, corev1.EventTypeWarning, "EvictionBlocked", "resize",
			"Eviction fallback blocked for pod %s in workload %s: workload has no pod selector",
			pod.Name, workloadName)
		return false, reasonEvictionNoSelector
	}
	if r.Clientset == nil {
		logger.Info("Cannot list pods for eviction safety check, skipping eviction",
			"reason", "clientset is nil")
		operatormetrics.EvictionTotal.WithLabelValues(pod.Namespace, workloadName, "list_failed").Inc()
		r.emitEventOnce(policy, corev1.EventTypeWarning, "EvictionBlocked", "resize",
			"Eviction fallback blocked for pod %s in workload %s: cannot list live Running pods (clientset unavailable)",
			pod.Name, workloadName)
		return false, reasonEvictionListFailed
	}

	// Serialize List + count + Evict per workload so two resize goroutines
	// cannot both observe two Ready pods and take the Deployment to zero.
	lockKey := pod.Namespace + "/" + workloadName
	mu := r.acquireEvictionLock(lockKey)
	defer r.releaseEvictionLock(lockKey, mu)

	ready, err := r.countLiveReadyReplicas(ctx, pod.Namespace, podSel)
	if err != nil {
		logger.Error(err, "Cannot list pods for eviction safety check, skipping eviction")
		operatormetrics.EvictionTotal.WithLabelValues(pod.Namespace, workloadName, "list_failed").Inc()
		r.emitEventOnce(policy, corev1.EventTypeWarning, "EvictionBlocked", "resize",
			"Eviction fallback blocked for pod %s in workload %s: cannot list live Running pods: %v",
			pod.Name, workloadName, err)
		return false, reasonEvictionListFailed
	}
	if ready <= 1 {
		logger.Info("Skipping eviction fallback: would evict the last Ready replica",
			"pod", pod.Name, "workload", workloadName, "readyReplicas", ready)
		operatormetrics.EvictionTotal.WithLabelValues(pod.Namespace, workloadName, "last_replica").Inc()
		r.emitEventOnce(policy, corev1.EventTypeWarning, "EvictionBlocked", "resize",
			"Eviction fallback blocked for pod %s in workload %s: %d Ready replica(s); spec.replicas, Pending, and NotReady pods do not count",
			pod.Name, workloadName, ready)
		return false, reasonEvictionLastReplica
	}

	// The Eviction API respects PDBs. If the eviction is denied, the error
	// will be a 429 TooManyRequests or 500. We just log and skip.
	if err := resizer.EvictPod(ctx, pod); err != nil {
		logger.Error(err, "Eviction fallback denied (PDB or other constraint)",
			"pod", pod.Name, "workload", workloadName)
		operatormetrics.EvictionTotal.WithLabelValues(pod.Namespace, workloadName, "denied").Inc()
		r.emitEventOnce(policy, corev1.EventTypeWarning, "EvictionDenied", "resize",
			"Eviction fallback denied for pod %s in workload %s: %v (check PodDisruptionBudgets)",
			pod.Name, workloadName, err)
		return false, reasonEvictionDenied
	}

	operatormetrics.EvictionTotal.WithLabelValues(pod.Namespace, workloadName, "success").Inc()
	if r.Recorder != nil {
		r.Recorder.Eventf(policy, nil, corev1.EventTypeWarning, "Evicted", "resize",
			"Evicted pod %s for workload %s container %s: in-place resize failed, falling back to eviction",
			pod.Name, workloadName, containerName)
	}
	logger.Info("Eviction fallback successful",
		"pod", pod.Name, "workload", workloadName, "container", containerName)
	return true, ""
}

// evictionLockEntry is one workload's eviction mutex. refs counts
// goroutines inside List+Evict and is changed only while mu is held.
type evictionLockEntry struct {
	mu   sync.Mutex
	refs int
}

// acquireEvictionLock returns the per-workload lock and holds it. Release
// with releaseEvictionLock. The map entry is removed only after the last
// holder unlocks, so a second goroutine cannot lock a replacement mutex
// while the first critical section is still open.
func (r *AttunePolicyReconciler) acquireEvictionLock(key string) *evictionLockEntry {
	for {
		v, _ := r.evictionLocks.LoadOrStore(key, &evictionLockEntry{})
		e := v.(*evictionLockEntry)
		e.mu.Lock()
		cur, ok := r.evictionLocks.Load(key)
		if !ok || cur != e {
			e.mu.Unlock()
			continue
		}
		e.refs++
		return e
	}
}

func (r *AttunePolicyReconciler) releaseEvictionLock(key string, e *evictionLockEntry) {
	e.refs--
	if e.refs > 0 {
		e.mu.Unlock()
		return
	}
	if r.evictionLockGap != nil {
		r.evictionLockGap()
	}
	e.mu.Unlock()
	e.mu.Lock()
	if e.refs == 0 {
		r.evictionLocks.CompareAndDelete(key, e)
	}
	e.mu.Unlock()
}

// countLiveReadyReplicas lists matching pods through the typed Clientset
// (live API, not the informer cache). A pod counts only when it is
// Running, Ready, and has no deletion timestamp. Pending and NotReady
// pods do not count, and spec.replicas is not consulted. Pages with
// Limit and returns as soon as the count is greater than one.
// ResourceVersion is left empty (not "0") so the list is consistent.
// A list error is returned so the caller can fail closed.
func (r *AttunePolicyReconciler) countLiveReadyReplicas(
	ctx context.Context,
	namespace string,
	selector labels.Selector,
) (int, error) {
	if selector == nil {
		return 0, fmt.Errorf("missing pod selector")
	}
	selectorString := selector.String()
	continueToken := ""
	ready := 0
	for {
		podList, err := r.Clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
			LabelSelector: selectorString,
			Limit:         evictionReplicaPageSize,
			Continue:      continueToken,
		})
		if err != nil {
			return 0, err
		}
		for i := range podList.Items {
			p := &podList.Items[i]
			if podCountsTowardLastReplica(p) {
				ready++
				if ready > 1 {
					return ready, nil
				}
			}
		}
		if podList.Continue == "" {
			return ready, nil
		}
		continueToken = podList.Continue
	}
}

// podCountsTowardLastReplica reports whether evicting this pod would
// remove a serving replica. Phase Running is not enough: a NotReady
// pod is not serving traffic, so it must not keep the last Ready pod
// eligible for eviction.
func podCountsTowardLastReplica(p *corev1.Pod) bool {
	if p == nil || p.Status.Phase != corev1.PodRunning || p.DeletionTimestamp != nil {
		return false
	}
	for i := range p.Status.Conditions {
		c := &p.Status.Conditions[i]
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// checkPendingSafetyObservations checks pods that were previously resized and
// annotated with tracking annotations. For each pod whose observation period
// has elapsed, it runs a safety check. Unsafe pods are reverted to their
// original resource values and the annotations are removed. A throttle grace
// period or an SLO evaluation window that is still open keeps the annotations.
// safetyKeepTrackingKey marks a pass that may revert OOM and crashes but
// must not clear tracking. The metrics source was rejected, so throttle
// and SLO did not run.
type safetyKeepTrackingKey struct{}

func contextWithSafetyKeepTracking(ctx context.Context) context.Context {
	return context.WithValue(ctx, safetyKeepTrackingKey{}, true)
}

func safetyKeepTracking(ctx context.Context) bool {
	keep, _ := ctx.Value(safetyKeepTrackingKey{}).(bool)
	return keep
}

func (r *AttunePolicyReconciler) checkPendingSafetyObservations(ctx context.Context, policy *attunev1alpha1.AttunePolicy, collector rsmetrics.MetricsCollector, workloads []client.Object) (observationsPending bool) {
	logger := log.FromContext(ctx)
	if r.Clientset == nil {
		r.setSafetyObservationCondition(policy, lifecycle.Summary{})
		return false
	}

	// List only pods with the tracking label (set during resize).
	var podList corev1.PodList
	if err := r.List(ctx, &podList, client.InNamespace(policy.Namespace), client.MatchingLabels{labelTracked: "true"}); err != nil {
		logger.Error(err, "Failed to list pods for safety observation")
		operatormetrics.ReconcileErrorsTotal.WithLabelValues("safety_observation").Inc()
		// Fail safe: assume observations are pending so the reconciler
		// requeues at the short observation interval instead of the full
		// cooldown, avoiding a delayed safety detection window.
		r.setSafetyObservationCondition(policy, lifecycle.Summary{})
		observationsPending = true
		return
	}

	monitor := r.newSafetyMonitorIn(ctx, logger, policy, collector, policy.Spec.UpdateStrategy.SLOGuardrails).
		WithSLOQueryMemo()
	observationPeriod := getObservationPeriod(policy)

	// Revert must not inherit a spent PrometheusTimeout. PromQL/throttle
	// checks use ctx (workloadCtx); rollback uses a fresh deadline.
	revertPod := func(record safety.ResizeRecord) error {
		revertCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), safetyRevertTimeout)
		defer cancel()
		return monitor.RevertPod(revertCtx, record)
	}

	// Build a set of workload names this policy targets for provenance checks.
	workloadNames := make(map[string]bool, len(workloads))
	for _, w := range workloads {
		workloadNames[w.GetName()] = true
	}

	// Prefetch throttle ratios in one PromQL vector when the collector supports
	// batch queries (reduces QPS during multi-pod safety observation).
	if bc, ok := collector.(throttle.BatchChecker); ok {
		now := r.now()
		var keys []throttle.Key
		seen := map[throttle.Key]bool{}
		for i := range podList.Items {
			pod := &podList.Items[i]
			if _, ok := trackedWorkloadForPolicy(pod, policy.Name, workloadNames); !ok {
				continue
			}
			records, err := parseResizeRecords(pod, observationPeriod, now)
			if err != nil {
				continue
			}
			for _, rec := range records {
				if now.Sub(rec.ResizedAt) < 5*time.Minute {
					continue // still in throttle grace
				}
				k := throttle.Key{Pod: rec.PodName, Container: rec.Container}
				if !seen[k] {
					seen[k] = true
					keys = append(keys, k)
				}
			}
		}
		if len(keys) > 0 {
			if ratios, err := bc.GetThrottleRatios(ctx, policy.Namespace, keys, now); err != nil {
				logger.V(1).Info("Batch throttle prefetch failed; falling back to per-pod checks", "err", err)
			} else {
				monitor = monitor.WithThrottleRatioCache(ratios)
			}
		}
	}

	var safetySummary lifecycle.Summary
	for i := range podList.Items {
		pod := &podList.Items[i]

		// Provenance check: only process pods owned by this policy AND whose
		// tracked workload matches this policy's targets. Prevents cross-policy
		// interference and spoofed annotations from triggering reverts.
		trackedWorkload, ok := trackedWorkloadForPolicy(pod, policy.Name, workloadNames)
		if !ok {
			continue
		}

		safetySummary.Add(lifecycle.Classify(r.safetyLifecycleInput(policy, pod, r.now(), observationPeriod)))

		records, err := parseResizeRecords(pod, observationPeriod, r.now())
		if err != nil {
			if errors.Is(err, errNotReady) {
				// Observation period hasn't elapsed yet. Check for critical
				// events (OOMKill, crash loops) immediately without waiting.
				if earlyRecords, buildErr := buildResizeRecords(pod, observationPeriod); buildErr == nil {
					for _, record := range earlyRecords {
						if v := safety.CheckCriticalStatuses(pod, record); v != nil {
							confirmed, confirmErr := r.confirmCriticalStatuses(ctx, pod, record)
							if confirmErr != nil {
								logger.Error(confirmErr, "Early critical confirm Get failed", "pod", pod.Name)
								operatormetrics.ReconcileErrorsTotal.WithLabelValues("safety_observation").Inc()
								continue
							}
							if confirmed == nil {
								logger.V(1).Info("Cached critical verdict not confirmed on live pod",
									"pod", pod.Name, "container", record.Container, "cachedReason", v.Reason)
								continue
							}
							v = confirmed
							adjusted, suppress := r.oomBumpRevertGate(ctx, policy, pod, record, v.Reason, r.now())
							if suppress {
								logger.Info("OOM bump hold suppresses revert",
									"pod", pod.Name, "container", record.Container, "reason", v.Reason)
								continue
							}
							if latestHistoryIsReverted(policy.Status.ResizeHistory, trackedWorkload, record.Container) &&
								r.liveContainerMatchesOriginal(pod, record) {
								logger.V(1).Info("Container already reverted, skipping another early revert",
									"pod", pod.Name, "container", record.Container)
								continue
							}
							logger.Info("Critical safety event detected during observation period, reverting early",
								"pod", pod.Name, "container", record.Container, "reason", v.Reason)
							if err := r.revertAndRestoreAfterSafety(ctx, revertPod, policy, workloads, adjusted, pod, trackedWorkload,
								v.Reason, v.Message,
								"Failed to revert pod during early critical check",
								"Early safety detection reverted resize on pod %s/%s: %s"); err != nil {
								// Period has not elapsed; the branch sets observationsPending below.
								continue
							}
							r.maybeClearOOMBumpAfterRevert(ctx, policy, workloads, pod, podList.Items, adjusted, v.Reason, trackedWorkload)
						}
					}
				}
				logger.V(1).Info("Safety observation pending, period not yet elapsed",
					"pod", pod.Name, "observationPeriod", observationPeriod)
				observationsPending = true
			} else {
				logger.Error(err, "Failed to parse resize records", "pod", pod.Name)
				operatormetrics.ReconcileErrorsTotal.WithLabelValues("safety_observation").Inc()
			}
			continue
		}

		var revertFailed, throttlePending, sloPending bool
		restoredThisPass := map[string]struct{}{}
		for _, record := range records {
			verdict, err := monitor.CheckPodObject(ctx, pod, record, r.now())
			if err != nil {
				logger.Error(err, "Safety observation check failed", "pod", pod.Name, "container", record.Container)
				operatormetrics.ReconcileErrorsTotal.WithLabelValues("safety_observation").Inc()
				revertFailed = true
				continue
			}

			if verdict.ThrottleDeferred {
				logger.V(1).Info("Throttle check deferred (within grace period), keeping observation",
					"pod", pod.Name, "container", record.Container)
				throttlePending = true
				operatormetrics.ThrottleDeferredTotal.WithLabelValues(pod.Namespace, trackedWorkload).Inc()
			}
			if verdict.SLODeferred {
				logger.V(1).Info("SLO check deferred (evaluation window still open), keeping observation",
					"pod", pod.Name, "container", record.Container)
				sloPending = true
			}

			if !verdict.Safe {
				confirmed, livePod, confirmErr := r.confirmSafetyVerdict(ctx, monitor, pod, record)
				if confirmErr != nil {
					logger.Error(confirmErr, "Safety confirm Get failed", "pod", pod.Name, "container", record.Container)
					operatormetrics.ReconcileErrorsTotal.WithLabelValues("safety_observation").Inc()
					revertFailed = true
					continue
				}
				if confirmed.Safe {
					// The listed pod was unsafe. The live pod is safe, but its
					// throttle grace or SLO window may still be open. Honour
					// those flags before skipping the revert. The listed
					// verdict does not carry them.
					if confirmed.ThrottleDeferred {
						logger.V(1).Info("Throttle check deferred (within grace period), keeping observation",
							"pod", pod.Name, "container", record.Container)
						throttlePending = true
						operatormetrics.ThrottleDeferredTotal.WithLabelValues(pod.Namespace, trackedWorkload).Inc()
					}
					if confirmed.SLODeferred {
						logger.V(1).Info("SLO check deferred (evaluation window still open), keeping observation",
							"pod", pod.Name, "container", record.Container)
						sloPending = true
					}
					logger.V(1).Info("Cached unsafe verdict not confirmed on live pod",
						"pod", pod.Name, "container", record.Container, "cachedReason", verdict.Reason)
					continue
				}
				verdict = confirmed
				adjusted, suppress := r.oomBumpRevertGate(ctx, policy, pod, record, verdict.Reason, r.now())
				if suppress {
					logger.Info("OOM bump hold suppresses revert",
						"pod", pod.Name, "container", record.Container, "reason", verdict.Reason)
					// A missing live pod cannot prove throttle, SLO, and Ready passed.
					if livePod == nil {
						revertFailed = true
						continue
					}
					follow, followErr := monitor.CheckNonCritical(ctx, livePod, record, r.now())
					if followErr != nil {
						logger.Error(followErr, "Safety check after suppressed revert failed",
							"pod", pod.Name, "container", record.Container)
						operatormetrics.ReconcileErrorsTotal.WithLabelValues("safety_observation").Inc()
						revertFailed = true
						continue
					}
					if follow.Safe {
						if follow.ThrottleDeferred {
							logger.V(1).Info("Throttle check deferred (within grace period), keeping observation",
								"pod", pod.Name, "container", record.Container)
							throttlePending = true
							operatormetrics.ThrottleDeferredTotal.WithLabelValues(pod.Namespace, trackedWorkload).Inc()
						}
						if follow.SLODeferred {
							logger.V(1).Info("SLO check deferred (evaluation window still open), keeping observation",
								"pod", pod.Name, "container", record.Container)
							sloPending = true
						}
						continue
					}
					verdict = follow
					adjusted, suppress = r.oomBumpRevertGate(ctx, policy, livePod, record, verdict.Reason, r.now())
					if suppress {
						logger.Info("OOM bump hold suppresses revert",
							"pod", pod.Name, "container", record.Container, "reason", verdict.Reason)
						continue
					}
				}
				// Another container can keep this pod tracked while its SLO
				// window is open. Do not revert a container again once this
				// cycle is already Reverted and the live resources match.
				workloadKey := record.WorkloadName
				if workloadKey == "" {
					workloadKey = trackedWorkload
				}
				if latestHistoryIsReverted(policy.Status.ResizeHistory, workloadKey, record.Container) &&
					r.liveContainerMatchesOriginal(pod, record) {
					logger.V(1).Info("Container already reverted, skipping another revert",
						"pod", pod.Name, "container", record.Container)
					continue
				}
				logger.Info("Deferred safety violation detected, reverting",
					"pod", pod.Name, "container", record.Container, "reason", verdict.Reason)
				if err := r.revertAndRestoreAfterSafety(ctx, revertPod, policy, workloads, adjusted, pod, trackedWorkload,
					verdict.Reason, verdict.Message,
					"Failed to revert pod during safety observation",
					"Safety observation reverted resize on pod %s/%s: %s"); err != nil {
					revertFailed = true
					continue
				}
				r.maybeClearOOMBumpAfterRevert(ctx, policy, workloads, pod, podList.Items, adjusted, verdict.Reason, trackedWorkload)
				restoredThisPass[record.Container] = struct{}{}
			}
		}

		// Only remove tracking annotations if all reverts succeeded and no
		// throttle or SLO checks are still pending. If any condition holds,
		// keep annotations so the next reconciliation retries or completes
		// the deferred check.
		if revertFailed || throttlePending || sloPending {
			observationsPending = true
			continue
		}

		// Safe (or confirm-Safe) after a prior revert: live may already be
		// at OriginalResources while the AfterSuccessfulResize template is
		// still the persisted rec. Restore only; do not revert again.
		restoreFailed := false
		needRestoreRetry := templatePersistenceEnabled(policy.Spec.UpdateStrategy) &&
			templatePersistenceWhen(policy.Spec.UpdateStrategy) == attunev1alpha1.TemplatePersistenceAfterSuccessfulResize
		if needRestoreRetry {
			live, liveErr := r.fetchLivePodForResize(ctx, pod)
			if liveErr != nil {
				logger.Error(liveErr, "Failed to fetch live pod for template restore retry",
					"pod", pod.Name)
				operatormetrics.ReconcileErrorsTotal.WithLabelValues("safety_observation").Inc()
				restoreFailed = true
			} else {
				if live == nil {
					live = pod
				}
				for _, record := range records {
					if _, ok := restoredThisPass[record.Container]; ok {
						continue
					}
					if err := r.retryTemplateRestoreIfAlreadyReverted(ctx, policy, workloads, live, record); err != nil {
						restoreFailed = true
						break
					}
				}
			}
		}
		if restoreFailed {
			observationsPending = true
			continue
		}
		// A resize the kubelet has not applied yet must not be declared
		// safe. A successful revert this pass still clears tracking.
		if len(restoredThisPass) == 0 && resize.ResizeApplyOutstanding(pod) {
			if err := r.markResizeApplyPending(ctx, pod); err != nil {
				logger.Error(err, "Failed to mark safety observation waiting for resize apply", "pod", pod.Name)
				operatormetrics.ReconcileErrorsTotal.WithLabelValues("safety_observation").Inc()
			}
			observationsPending = true
			continue
		}
		if len(restoredThisPass) == 0 &&
			pod.Annotations[annotationResizeApplyPending] == "true" &&
			!resize.IsResizeInfeasible(pod) &&
			!resize.InProgressStale(pod) {
			if err := r.restartSafetyObservationAfterApply(ctx, pod); err != nil {
				logger.Error(err, "Failed to restart safety observation after resize apply", "pod", pod.Name)
				operatormetrics.ReconcileErrorsTotal.WithLabelValues("safety_observation").Inc()
			}
			observationsPending = true
			continue
		}
		// A rejected metrics source still reverts OOM and crash loops, and
		// it retries a template restore, but it does not declare the
		// resize safe by clearing tracking.
		if safetyKeepTracking(ctx) {
			observationsPending = true
			continue
		}
		// Merge-patch nulls tracking keys. No Get and no resourceVersion,
		// so kubelet status churn cannot 409 the cleanup.
		if err := r.patchRemoveTrackingAnnotations(ctx, pod); err != nil {
			logger.Error(err, "Failed to remove resize tracking annotations", "pod", pod.Name)
			operatormetrics.ReconcileErrorsTotal.WithLabelValues("safety_observation").Inc()
			observationsPending = true
		}
	}
	r.recordSLOGuardrailSkips(ctx, policy, collector, monitor.SLOSkipNames(), monitor.SLOEmptyNames(), monitor.SLOSampledNames())
	r.setSafetyObservationCondition(policy, safetySummary)
	return observationsPending
}

// markResizeApplyPending records that the observation period elapsed while
// the kubelet still had the resize in progress or deferred. The marker is
// written once so later reconciles do not patch the pod again.
func (r *AttunePolicyReconciler) markResizeApplyPending(ctx context.Context, pod *corev1.Pod) error {
	if pod.Annotations[annotationResizeApplyPending] == "true" {
		log.FromContext(ctx).V(1).Info("Safety observation still waiting for the kubelet to finish the resize", "pod", pod.Name)
		return nil
	}
	log.FromContext(ctx).Info("Safety observation elapsed while the kubelet has not applied the resize", "pod", pod.Name)
	return r.patchMergeAnnotations(ctx, pod, map[string]any{
		annotationResizeApplyPending: "true",
	})
}

// restartSafetyObservationAfterApply clears the apply marker and moves
// resized-at to now. The next reconcile observes the applied size for a
// full period. Other tracking annotations stay.
func (r *AttunePolicyReconciler) restartSafetyObservationAfterApply(ctx context.Context, pod *corev1.Pod) error {
	stamp := r.now().UTC().Format(time.RFC3339)
	log.FromContext(ctx).Info("Kubelet finished applying the resize; safety observation starts now", "pod", pod.Name)
	return r.patchMergeAnnotations(ctx, pod, map[string]any{
		annotationResizeApplyPending: nil,
		annotationResizedAt:          stamp,
	})
}

// revertAndRestoreAfterSafety reverts the live pod, records the revert
// metric, event, and history mark, then restores the workload template.
// The live revert is recorded even when template restore fails so the
// consecutive-revert circuit breaker still trips. Callers keep
// path-specific continue / revertFailed handling.
func (r *AttunePolicyReconciler) revertAndRestoreAfterSafety(
	ctx context.Context,
	revertFn func(safety.ResizeRecord) error,
	policy *attunev1alpha1.AttunePolicy,
	workloads []client.Object,
	record safety.ResizeRecord,
	pod *corev1.Pod,
	trackedWorkload, reason, message, revertFailMsg, eventFmt string,
) error {
	logger := log.FromContext(ctx)
	if err := revertFn(record); err != nil {
		logger.Error(err, revertFailMsg, "pod", pod.Name)
		operatormetrics.RevertFailuresTotal.WithLabelValues(pod.Namespace, trackedWorkload, reason).Inc()
		markLatestCycleFailed(policy.Status.ResizeHistory, trackedWorkload, record.Container, reason)
		return err
	}
	operatormetrics.RevertsTotal.WithLabelValues(pod.Namespace, trackedWorkload, reason).Inc()
	if r.Recorder != nil {
		r.Recorder.Eventf(policy, nil, corev1.EventTypeWarning, string(attunev1alpha1.ResizeResultReverted), "revert",
			eventFmt, pod.Name, record.Container, message)
	}
	markLatestCycleReverted(policy.Status.ResizeHistory, trackedWorkload, record.Container, reason)
	resetCanaryWatchAfterRevert(policy, trackedWorkload)
	workload := record.WorkloadName
	if workload == "" {
		workload = trackedWorkload
	}
	if err := r.markResizeTime(ctx, policy, workload); err != nil {
		logger.Error(err, "Failed to stamp last-resize-time after safety revert",
			"pod", pod.Name, "workload", workload)
		operatormetrics.ReconcileErrorsTotal.WithLabelValues("safety_observation").Inc()
	}
	if err := r.restoreTemplateAfterSafetyRevert(ctx, policy, workloads, record); err != nil {
		logger.Error(err, "Failed to restore template after safety revert",
			"pod", pod.Name, "workload", record.WorkloadName, "container", record.Container)
		operatormetrics.ReconcileErrorsTotal.WithLabelValues("safety_observation").Inc()
		return err
	}
	return nil
}

// resetCanaryWatchAfterRevert clears one app's canary clock after a
// safety revert. The revert flips that cycle's history rows in place and
// keeps their resize timestamp. When the app resized again after that
// cycle, history alone still shows a success after the newest revert, so
// the resolver would keep the old clock. With StartTime cleared, the
// resolver waits for startCanaryWatch on the next in-place success.
// Other apps' rows and promoted rows stay as they are.
func resetCanaryWatchAfterRevert(policy *attunev1alpha1.AttunePolicy, workload string) {
	ws := policy.Status.Canary.WorkloadStatus(workload)
	if ws == nil || ws.Phase == attunev1alpha1.CanaryPhaseFullRollout {
		return
	}
	ws.StartTime = nil
	ws.Pods = nil
	policy.Status.Canary.SyncRollupClock()
}

// retryTemplateRestoreIfAlreadyReverted restores an AfterSuccessfulResize
// template when the live pod already matches the applied revert target
// (RevertPod clamps memory limits and may raise Guaranteed requests).
// listed must already be the live pod (caller Gets once per pod).
// Restore still writes record.OriginalResources. Returns a non-nil error
// when tracking must stay so the next reconcile retries.
func (r *AttunePolicyReconciler) retryTemplateRestoreIfAlreadyReverted(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	workloads []client.Object,
	listed *corev1.Pod,
	record safety.ResizeRecord,
) error {
	if !templatePersistenceEnabled(policy.Spec.UpdateStrategy) {
		return nil
	}
	if templatePersistenceWhen(policy.Spec.UpdateStrategy) != attunev1alpha1.TemplatePersistenceAfterSuccessfulResize {
		return nil
	}

	logger := log.FromContext(ctx)
	workload := record.WorkloadName
	if workload == "" {
		return nil
	}
	if !latestHistoryIsReverted(policy.Status.ResizeHistory, workload, record.Container) {
		return nil
	}
	if !r.liveContainerMatchesOriginal(listed, record) {
		return nil
	}
	if err := r.restoreTemplateAfterSafetyRevert(ctx, policy, workloads, record); err != nil {
		logger.Error(err, "Failed to restore template after safety revert",
			"pod", listed.Name, "workload", record.WorkloadName, "container", record.Container)
		operatormetrics.ReconcileErrorsTotal.WithLabelValues("safety_observation").Inc()
		return err
	}
	return nil
}

// safetyLifecycleInput fills Classify flags the annotation constructor
// leaves false: persist-after-success and live match to the applied
// revert target (the retry-restore state).
func (r *AttunePolicyReconciler) safetyLifecycleInput(policy *attunev1alpha1.AttunePolicy, pod *corev1.Pod, now time.Time, observationPeriod time.Duration) lifecycle.Input {
	tracked := pod.Labels[labelTracked] == "true"
	resizedAt := ""
	if pod.Annotations != nil {
		resizedAt = pod.Annotations[annotationResizedAt]
	}
	in := lifecycle.InputFromAnnotations(tracked, resizedAt, now, observationPeriod)
	if policy == nil || !templatePersistenceEnabled(policy.Spec.UpdateStrategy) ||
		templatePersistenceWhen(policy.Spec.UpdateStrategy) != attunev1alpha1.TemplatePersistenceAfterSuccessfulResize {
		return in
	}
	in.PersistAfterSuccess = true
	recs, err := buildResizeRecords(pod, observationPeriod)
	if err != nil {
		return in
	}
	for _, rec := range recs {
		if r.liveContainerMatchesOriginal(pod, rec) {
			in.LiveMatchesOriginal = true
			break
		}
	}
	return in
}

// liveContainerMatchesOriginal reports whether the named container's live
// CPU and memory match the applied revert target (clamp + Guaranteed raise),
// not the raw original snapshot.
func (r *AttunePolicyReconciler) liveContainerMatchesOriginal(pod *corev1.Pod, record safety.ResizeRecord) bool {
	if pod == nil {
		return false
	}
	c := findContainerByName(pod, record.Container)
	if c == nil {
		return false
	}
	return resourcesEqual(c.Resources, appliedRevertTarget(pod, record, r.AllowInPlaceMemoryLimitDecrease))
}

// appliedRevertTarget is the resource set RevertPod writes after the
// memory-limit clamp and the Guaranteed memory request raise.
// allowInPlace is true on Kubernetes 1.34 and newer.
func appliedRevertTarget(pod *corev1.Pod, record safety.ResizeRecord, allowInPlace bool) corev1.ResourceRequirements {
	applied, _ := resize.ResolveAppliedTarget(resize.ResolveInput{
		Target:                     record.OriginalResources,
		Pod:                        pod,
		Container:                  record.Container,
		AllowInPlaceMemoryDecrease: allowInPlace,
	})
	return applied
}

// confirmSafetyVerdict re-Gets the pod and re-evaluates before revert so a
// flapping Ready=False on the listed snapshot does not undo a now-healthy pod.
// The returned pod is the object that verdict was computed from.
func (r *AttunePolicyReconciler) confirmSafetyVerdict(
	ctx context.Context,
	monitor *safety.Monitor,
	listed *corev1.Pod,
	record safety.ResizeRecord,
) (safety.SafetyVerdict, *corev1.Pod, error) {
	if r.Clientset == nil {
		return safety.SafetyVerdict{}, nil, fmt.Errorf("confirming safety verdict for %s/%s: no clientset", listed.Namespace, listed.Name)
	}
	fresh, err := r.Clientset.CoreV1().Pods(listed.Namespace).Get(ctx, listed.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return safety.SafetyVerdict{Safe: true}, nil, nil
	}
	if err != nil {
		return safety.SafetyVerdict{}, nil, fmt.Errorf("confirming safety verdict for %s/%s: %w", listed.Namespace, listed.Name, err)
	}
	verdict, err := monitor.CheckPodObject(ctx, fresh, record, r.now())
	if err != nil {
		return safety.SafetyVerdict{}, fresh, err
	}
	return verdict, fresh, nil
}

// confirmCriticalStatuses re-Gets and re-runs only OOM/restart checks.
// Full CheckPodObject is wrong here: observation has not elapsed, so Ready
// flaps and SLO/throttle must not trigger an early revert.
func (r *AttunePolicyReconciler) confirmCriticalStatuses(
	ctx context.Context,
	listed *corev1.Pod,
	record safety.ResizeRecord,
) (*safety.SafetyVerdict, error) {
	if r.Clientset == nil {
		return nil, fmt.Errorf("confirming critical verdict for %s/%s: no clientset", listed.Namespace, listed.Name)
	}
	fresh, err := r.Clientset.CoreV1().Pods(listed.Namespace).Get(ctx, listed.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("confirming critical verdict for %s/%s: %w", listed.Namespace, listed.Name, err)
	}
	return safety.CheckCriticalStatuses(fresh, record), nil
}

func trackedWorkloadForPolicy(pod *corev1.Pod, policyName string, workloadNames map[string]bool) (string, bool) {
	if pod.Annotations[annotationPolicy] != policyName {
		return "", false
	}

	trackedWorkload := pod.Annotations[annotationResizedWorkload]
	if trackedWorkload == "" || !workloadNames[trackedWorkload] {
		return "", false
	}

	return trackedWorkload, true
}

// errNotReady is a sentinel error indicating the pod's observation period hasn't elapsed yet.
var errNotReady = errors.New("observation period not elapsed")

// buildResizeRecords extracts safety.ResizeRecords from a pod's tracking
// annotations, one per resized container. Unlike parseResizeRecords, it does
// NOT check whether the observation period has elapsed. Returns errNotReady
// only if the pod has no tracking annotations.
func buildResizeRecords(pod *corev1.Pod, observationPeriod time.Duration) ([]safety.ResizeRecord, error) {
	resizedAtStr, ok := pod.Annotations[annotationResizedAt]
	if !ok {
		return nil, errNotReady
	}

	resizedAt, err := time.Parse(time.RFC3339, resizedAtStr)
	if err != nil {
		return nil, fmt.Errorf("parsing resized-at annotation: %w", err)
	}

	containerNames := strings.Split(pod.Annotations[annotationResizedContainers], ",")
	var records []safety.ResizeRecord
	for _, containerName := range containerNames {
		containerName = strings.TrimSpace(containerName)
		if containerName == "" {
			continue
		}

		originalCPU, cpuErr := resource.ParseQuantity(pod.Annotations[annotationOriginalCPUPrefix+containerName])
		if cpuErr != nil {
			return nil, fmt.Errorf("parsing original CPU for %s: %w", containerName, cpuErr)
		}
		originalMem, memErr := resource.ParseQuantity(pod.Annotations[annotationOriginalMemoryPrefix+containerName])
		if memErr != nil {
			return nil, fmt.Errorf("parsing original memory for %s: %w", containerName, memErr)
		}

		var currentResources corev1.ResourceRequirements
		if c := findContainerByName(pod, containerName); c != nil {
			currentResources = c.Resources
		}

		var origRestartCount int32
		if rcStr := pod.Annotations[annotationOriginalRestartCountPrefix+containerName]; rcStr != "" {
			rc, parseErr := strconv.ParseInt(rcStr, 10, 32)
			if parseErr != nil {
				return nil, fmt.Errorf("parsing original restart count for %s: %w", containerName, parseErr)
			}
			origRestartCount = int32(rc)
		}

		origResources := corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    originalCPU,
				corev1.ResourceMemory: originalMem,
			},
		}
		// Restore original limits if they were saved (pods that had limits set before resize).
		if cpuLimStr := pod.Annotations[annotationOriginalCPULimitPrefix+containerName]; cpuLimStr != "" {
			cpuLim, err := resource.ParseQuantity(cpuLimStr)
			if err != nil {
				return nil, fmt.Errorf("parsing original CPU limit for %s: %w", containerName, err)
			}
			if origResources.Limits == nil {
				origResources.Limits = make(corev1.ResourceList)
			}
			origResources.Limits[corev1.ResourceCPU] = cpuLim
		}
		if memLimStr := pod.Annotations[annotationOriginalMemoryLimitPrefix+containerName]; memLimStr != "" {
			memLim, err := resource.ParseQuantity(memLimStr)
			if err != nil {
				return nil, fmt.Errorf("parsing original memory limit for %s: %w", containerName, err)
			}
			if origResources.Limits == nil {
				origResources.Limits = make(corev1.ResourceList)
			}
			origResources.Limits[corev1.ResourceMemory] = memLim
		}

		records = append(records, safety.ResizeRecord{
			PodName:           pod.Name,
			Namespace:         pod.Namespace,
			Container:         containerName,
			OriginalResources: origResources,
			NewResources:      currentResources,
			ResizedAt:         resizedAt,
			ObservationEnd:    resizedAt.Add(observationPeriod),
			RestartCount:      origRestartCount,
			WorkloadName:      pod.Annotations[annotationResizedWorkload],
		})
	}

	if len(records) == 0 {
		return nil, errNotReady
	}
	return records, nil
}

// parseResizeRecords extracts safety.ResizeRecords from a pod's tracking
// annotations, one per resized container. Returns errNotReady if the
// observation period hasn't elapsed or the pod has no tracking annotations.
func parseResizeRecords(pod *corev1.Pod, observationPeriod time.Duration, now time.Time) ([]safety.ResizeRecord, error) {
	records, err := buildResizeRecords(pod, observationPeriod)
	if err != nil {
		return nil, err
	}
	// All records share the same resizedAt; check the first.
	if now.Sub(records[0].ResizedAt) < observationPeriod {
		return nil, errNotReady
	}
	return records, nil
}
