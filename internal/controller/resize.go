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
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
	rsmetrics "github.com/attune-io/attune/internal/metrics"
	"github.com/attune-io/attune/internal/operatormetrics"
	"github.com/attune-io/attune/internal/resize"
	"github.com/attune-io/attune/internal/safety"
)

// recordBudgetBlock emits the metric and event for a resize the budget
// gate refused. An increase larger than the configured cap is permanent:
// the next cycle has the same cap, so the event does not say it was deferred.
func (r *AttunePolicyReconciler) recordBudgetBlock(
	logger logr.Logger,
	policy *attunev1alpha1.AttunePolicy,
	podName, container string,
	cpuInc, memInc, cpuCap, memCap int64,
	bucket *increaseRateBucket,
) {
	operatormetrics.BudgetExhaustedTotal.WithLabelValues(policy.Namespace, policy.Name).Inc()
	if budgetBlockPermanent(cpuInc, memInc, cpuCap, memCap, bucket) {
		logger.Info("Resize increase exceeds configured budget cap",
			"pod", podName, "container", container,
			"cpuIncreaseMilli", cpuInc, "memoryIncreaseBytes", memInc)
		if r.Recorder != nil {
			r.Recorder.Eventf(policy, nil, corev1.EventTypeWarning, "IncreaseExceedsBudget", "resize",
				"Resize blocked for pod %s container %s: increase is larger than maxCpuIncreasePerMinute, maxMemoryIncreasePerMinute, maxTotalCpuIncrease, or maxTotalMemoryIncrease and will not run until that cap is raised or the recommendation shrinks",
				podName, container)
		}
		return
	}
	logger.Info("Budget exhausted, deferring resize to next cycle",
		"pod", podName, "container", container)
	if r.Recorder != nil {
		r.Recorder.Eventf(policy, nil, corev1.EventTypeWarning, "BudgetExhausted", "resize",
			"Resize deferred for pod %s container %s: remaining per-cycle or per-minute budget exhausted",
			podName, container)
	}
}

// selectPodsForResize selects pods eligible for resize based on the update mode.
func selectPodsForResize(pods []corev1.Pod, mode attunev1alpha1.UpdateType, canaryPercentage int32) []corev1.Pod {
	var eligible []corev1.Pod
	for _, p := range pods {
		if resize.IsEligibleForResize(&p) {
			eligible = append(eligible, p)
		}
	}
	if len(eligible) == 0 {
		return nil
	}

	switch mode {
	case attunev1alpha1.UpdateTypeOneShot:
		return eligible[:1]
	case attunev1alpha1.UpdateTypeCanary:
		count := int(canaryPercentage) * len(eligible) / 100
		if count < 1 {
			count = 1
		}
		if count > len(eligible) {
			count = len(eligible)
		}
		return eligible[:count]
	case attunev1alpha1.UpdateTypeAuto:
		return eligible // resize all in Auto mode
	default:
		return nil
	}
}

// selectCanaryPods keeps the recorded canary wave until promotion.
// The API list order is not stable. A later reconcile must not swap in
// a different pod and grow the wave past the percentage. Recorded pods
// that are still in the list fill the wave first, including a pod whose
// resize is still in progress and therefore not eligible. A new pod is
// added only when a recorded name is absent. Names are sorted so the
// first wave is the same if the list comes back in another order.
func selectCanaryPods(pods []corev1.Pod, percentage int32, recorded []string) []corev1.Pod {
	if len(pods) == 0 {
		return nil
	}
	sorted := append([]corev1.Pod(nil), pods...)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Name < sorted[j].Name
	})
	eligible := make([]corev1.Pod, 0, len(sorted))
	for i := range sorted {
		if resize.IsEligibleForResize(&sorted[i]) {
			eligible = append(eligible, sorted[i])
		}
	}
	count := 0
	if len(eligible) > 0 {
		count = int(percentage) * len(eligible) / 100
		if count < 1 {
			count = 1
		}
		if count > len(eligible) {
			count = len(eligible)
		}
	}
	if len(recorded) == 0 {
		if count == 0 {
			return nil
		}
		return append([]corev1.Pod(nil), eligible[:count]...)
	}
	want := make(map[string]struct{}, len(recorded))
	for _, name := range recorded {
		if name != "" {
			want[name] = struct{}{}
		}
	}
	pinned := make([]corev1.Pod, 0, count)
	held := 0
	for i := range sorted {
		p := &sorted[i]
		if _, ok := want[p.Name]; !ok {
			continue
		}
		if resize.IsEligibleForResize(p) {
			pinned = append(pinned, *p)
			continue
		}
		held++
	}
	if len(pinned) > count {
		pinned = pinned[:count]
	}
	open := count - len(pinned) - held
	if open <= 0 {
		return pinned
	}
	for _, p := range eligible {
		if open == 0 {
			break
		}
		if _, ok := want[p.Name]; ok {
			continue
		}
		pinned = append(pinned, p)
		open--
	}
	return pinned
}

// firstOneShotPodNeedingResize returns the first eligible pod whose live
// requests/limits still differ from the post-clamp post-floor target (at
// most one). Unblocked needing replicas are preferred. If every needing
// replica is blocked (envelope, boost, QoS, ...), the first blocked
// needing live pod is returned so resizeContainer can emit ResizeSkipped
// and a Failed history row. Already-at-target replicas are skipped.
func (r *AttunePolicyReconciler) firstOneShotPodNeedingResize(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	pods []corev1.Pod,
	rec attunev1alpha1.WorkloadRecommendation,
	checks *resizePreChecks,
) []corev1.Pod {
	return r.firstOneShotPodNeedingResizePinned(ctx, policy, pods, rec, checks, false)
}

func (r *AttunePolicyReconciler) firstOneShotPodNeedingResizePinned(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	pods []corev1.Pod,
	rec attunev1alpha1.WorkloadRecommendation,
	checks *resizePreChecks,
	pinLive bool,
) []corev1.Pod {
	pods = preferPendingOOMBumpPods(r, policy, pods, rec)
	var firstBlocked *corev1.Pod
	for i := range pods {
		p := &pods[i]
		if !resize.IsEligibleForResize(p) {
			continue
		}
		// Screen the listed snapshot first so a converged OneShot
		// fleet does not live-Get every replica every reconcile.
		if r.oneShotPodAlreadyAtTargetPinned(policy, p, rec, pinLive) {
			continue
		}
		// Live Get before Infeasible / shouldSkipResize, matching apply.
		// Get errors fail closed: do not select the listed snapshot.
		live, err := r.fetchLivePodForResize(ctx, p)
		if err != nil {
			log.FromContext(ctx).V(1).Info("OneShot: skipping pod after live Get error",
				"pod", p.Name, "namespace", p.Namespace, "error", err)
			continue
		}
		if live != nil {
			p = live
		}
		if r.oneShotPodAlreadyAtTargetPinned(policy, p, rec, pinLive) {
			continue
		}
		if r.oneShotPodAllNeedingContainersBlockedPinned(ctx, policy, p, rec, checks, pinLive) {
			if firstBlocked == nil {
				firstBlocked = p
			}
			continue
		}
		return []corev1.Pod{*p}
	}
	if firstBlocked != nil {
		return []corev1.Pod{*firstBlocked}
	}
	return nil
}

// liveResizeApplyMeta is the clamp/floor result of applyLiveResizeTarget
// so callers can emit events and metrics without re-deriving decisions.
type liveResizeApplyMeta struct {
	PreClamped              corev1.ResourceRequirements
	PlatformClamped         bool
	RequestedMemLimit       resource.Quantity
	ClampedMemLimit         resource.Quantity
	GuaranteedRequestRaised bool
	FloorApplied            bool
	FloorFromLimit          resource.Quantity
	FloorToLimit            resource.Quantity
	FloorUsage              resource.Quantity
	FloorMargin             float64
	FloorEqualsCurrent      bool
	// DestClamped is resource names whose requests were capped to leftover
	// live container limits after ResolveAppliedTarget (LimitRange).
	DestClamped []string
}

// applyLiveResizeTarget applies ClampMemoryLimitForPolicy, the Guaranteed
// request raise when platform-clamped, the usage floor otherwise, then
// leftover dest limits (RequestsOnly overwrites template limits; RequestsAndLimits
// fills omitted keys) and ClampRequestsToLimits. OneShot compare and
// resizeContainer must share
// this so they cannot drift.
func (r *AttunePolicyReconciler) applyLiveResizeTarget(
	policy *attunev1alpha1.AttunePolicy,
	pod *corev1.Pod,
	containerRec attunev1alpha1.ContainerRecommendation,
	target corev1.ResourceRequirements,
) (corev1.ResourceRequirements, liveResizeApplyMeta) {
	usage, hasUsage := recentMemoryUsage(containerRec)
	margin := float64(attunev1alpha1.DefaultDecreaseUsageMarginPercent)
	if policy != nil && policy.Spec.Memory.DecreaseUsageMarginPercent != nil {
		margin = float64(*policy.Spec.Memory.DecreaseUsageMarginPercent)
	}
	current := liveContainerCurrent(pod, containerRec).MemoryLimit
	target = pinOOMMemoryWhenDecreaseBlocked(policy, pod, containerRec, target)
	applied, resMeta := resize.ResolveAppliedTarget(resize.ResolveInput{
		Target:                     target,
		Pod:                        pod,
		Container:                  containerRec.Name,
		AllowInPlaceMemoryDecrease: r.AllowInPlaceMemoryLimitDecrease,
		ApplyUsageFloor:            hasUsage,
		CurrentMemoryLimit:         current,
		RecentUsage:                usage,
		UsageMarginPercent:         margin,
	})
	meta := liveResizeApplyMeta{
		PreClamped:              resMeta.PreClamped,
		PlatformClamped:         resMeta.PlatformClamped,
		RequestedMemLimit:       resMeta.RequestedMemLimit,
		ClampedMemLimit:         resMeta.ClampedMemLimit,
		GuaranteedRequestRaised: resMeta.GuaranteedRequestRaised,
		FloorApplied:            resMeta.FloorApplied,
		FloorFromLimit:          resMeta.FloorFromLimit,
		FloorToLimit:            resMeta.FloorToLimit,
		FloorUsage:              usage,
		FloorMargin:             margin,
	}
	if resMeta.FloorApplied {
		meta.FloorEqualsCurrent = resMeta.FloorToLimit.Equal(current)
	}
	if dest := findContainerByName(pod, containerRec.Name); dest != nil {
		// RequestsOnly must keep dest leftover limits even when the rec
		// copied template limits onto Recommended.*Limit. RequestsAndLimits
		// still fills only omitted keys.
		if len(dest.Resources.Limits) > 0 {
			if applied.Limits == nil {
				applied.Limits = corev1.ResourceList{}
			}
			for _, res := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
				destLim, ok := dest.Resources.Limits[res]
				if !ok || destLim.IsZero() {
					continue
				}
				if containerControlledRequestsOnly(policy, containerRec.Name, res) {
					applied.Limits[res] = destLim.DeepCopy()
					continue
				}
				if _, set := applied.Limits[res]; set {
					continue
				}
				applied.Limits[res] = destLim.DeepCopy()
			}
		}
		meta.DestClamped = resize.ClampRequestsToLimits(&applied)
	}
	return applied, meta
}

// pinOOMMemoryWhenDecreaseBlocked runs before ResolveAppliedTarget.
// An oomBump publish must not lower a live memory request while decrease
// is blocked, and must not raise a replica above maxAllowed. A later
// Guaranteed multiplier can still raise the request above that cap.
func pinOOMMemoryWhenDecreaseBlocked(
	policy *attunev1alpha1.AttunePolicy,
	pod *corev1.Pod,
	containerRec attunev1alpha1.ContainerRecommendation,
	target corev1.ResourceRequirements,
) corev1.ResourceRequirements {
	if pod == nil || target.Requests == nil {
		return target
	}
	if containerRec.Explanation == nil || containerRec.Explanation.Memory == nil {
		return target
	}
	if !strings.Contains(containerRec.Explanation.Memory.FinalAdjustment, "oomBump") {
		return target
	}
	_, memOK := containerDecreaseAllowed(policy, containerRec.Name)
	if memOK {
		return target
	}
	desired, ok := target.Requests[corev1.ResourceMemory]
	if !ok {
		return target
	}
	var live resource.Quantity
	if c := findContainerByName(pod, containerRec.Name); c != nil && c.Resources.Requests != nil {
		if q, exists := c.Resources.Requests[corev1.ResourceMemory]; exists {
			live = q
		}
	}
	if live.Cmp(desired) > 0 {
		target.Requests[corev1.ResourceMemory] = live.DeepCopy()
		return target
	}
	cap := oomBumpMaxAllowed(effectiveMemoryMaxAllowed(policy, containerRec.Name))
	if cap == nil || desired.Value() <= *cap {
		return target
	}
	if live.Value() >= *cap {
		target.Requests[corev1.ResourceMemory] = live.DeepCopy()
		return target
	}
	target.Requests[corev1.ResourceMemory] = *resource.NewQuantity(*cap, resource.BinarySI)
	return target
}

// resourceControlledRequestsOnly is true when the policy does not manage
// that resource's limits (unset, empty, or RequestsOnly).
func resourceControlledRequestsOnly(policy *attunev1alpha1.AttunePolicy, res corev1.ResourceName) bool {
	if policy == nil {
		return true
	}
	var cv *string
	switch res {
	case corev1.ResourceCPU:
		cv = policy.Spec.CPU.ControlledValues
	case corev1.ResourceMemory:
		cv = policy.Spec.Memory.ControlledValues
	default:
		return true
	}
	if cv == nil || *cv == "" || *cv == attunev1alpha1.DefaultControlledValues || *cv == attunev1alpha1.ControlledRequestsOnly {
		return true
	}
	return false
}

// appliedResizeTargetPinned is the clamp + Guaranteed QoS raise + usage floor
// that resizeContainer applies before shouldSkipResize. OneShot selection
// must compare and skip against this same applied target. pinLive keeps CPU
// and the memory limit on the live container for a stale OOM bump.
func (r *AttunePolicyReconciler) appliedResizeTargetPinned(
	policy *attunev1alpha1.AttunePolicy,
	pod *corev1.Pod,
	containerRec attunev1alpha1.ContainerRecommendation,
	pinLive bool,
) corev1.ResourceRequirements {
	if pinLive {
		containerRec = pinStaleOOMToLiveRequest(pod, containerRec)
	}
	target, _ := buildResizeTarget(containerRec)
	applied, _ := r.applyLiveResizeTarget(policy, pod, containerRec, target)
	return applied
}

// oneShotPodAlreadyAtTargetPinned is true when every recommended container
// already matches the applied (clamped/floored) target from applyLiveResizeTarget.
func (r *AttunePolicyReconciler) oneShotPodAlreadyAtTargetPinned(
	policy *attunev1alpha1.AttunePolicy,
	pod *corev1.Pod,
	rec attunev1alpha1.WorkloadRecommendation,
	pinLive bool,
) bool {
	if len(rec.Containers) == 0 {
		return true
	}
	for _, containerRec := range rec.Containers {
		target := r.appliedResizeTargetPinned(policy, pod, containerRec, pinLive)
		c := findContainerByName(pod, containerRec.Name)
		if c == nil || !containerMatchesAppliedTarget(c, target) {
			return false
		}
	}
	return true
}

func resizeMethodIsInPlaceOnly(policy *attunev1alpha1.AttunePolicy) bool {
	if policy == nil || policy.Spec.UpdateStrategy == nil {
		return true
	}
	m := policy.Spec.UpdateStrategy.ResizeMethod
	return m == "" || m == attunev1alpha1.ResizeMethodInPlaceOnly
}

func containerMatchesAppliedTarget(c *corev1.Container, target corev1.ResourceRequirements) bool {
	return c.Resources.Requests.Cpu().MilliValue() == target.Requests.Cpu().MilliValue() &&
		c.Resources.Requests.Memory().Value() == target.Requests.Memory().Value() &&
		targetLimitsMatchLive(c.Resources.Limits, target.Limits)
}

// oneShotPodAllNeedingContainersBlockedPinned is true when every container
// that still differs from the applied target would no-op in resizeContainer
// (Infeasible+InPlaceOnly, or shouldSkipResize with a non-empty reason).
// A pod with any unblocked needing container is still selected.
func (r *AttunePolicyReconciler) oneShotPodAllNeedingContainersBlockedPinned(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	pod *corev1.Pod,
	rec attunev1alpha1.WorkloadRecommendation,
	checks *resizePreChecks,
	pinLive bool,
) bool {
	infeasibleBlocked := resize.IsResizeInfeasible(pod) && resizeMethodIsInPlaceOnly(policy)
	needing := 0
	blocked := 0
	for _, containerRec := range rec.Containers {
		target := r.appliedResizeTargetPinned(policy, pod, containerRec, pinLive)
		c := findContainerByName(pod, containerRec.Name)
		if c != nil && containerMatchesAppliedTarget(c, target) {
			continue
		}
		needing++
		if infeasibleBlocked {
			blocked++
			continue
		}
		if dec := r.evaluatePodEnvelope(policy, pod, containerRec.Name, target); dec.Skip {
			blocked++
			continue
		}
		if reason := startupBoostBlocksCPUDecrease(policy, pod, containerRec.Name, target, r.now()); reason != "" {
			blocked++
			continue
		}
		skip, reason := r.shouldSkipResize(ctx, pod, containerRec, target, checks)
		if skip && reason != "" {
			blocked++
		}
	}
	return needing > 0 && blocked == needing
}

// budgetIncrease returns the positive live-pod request increase needed to
// reach the clamped resize target. Decreases do not consume per-cycle budget.
func budgetIncrease(pod *corev1.Pod, containerName string, target corev1.ResourceRequirements) (cpuMilli int64, memBytes int64) {
	c := findContainerByName(pod, containerName)
	if c == nil {
		return 0, 0
	}
	cpuMilli = target.Requests.Cpu().MilliValue() - c.Resources.Requests.Cpu().MilliValue()
	memBytes = target.Requests.Memory().Value() - c.Resources.Requests.Memory().Value()
	if cpuMilli < 0 {
		cpuMilli = 0
	}
	if memBytes < 0 {
		memBytes = 0
	}
	return cpuMilli, memBytes
}

// executeResizes performs the actual pod resizes for all workloads with recommendations.
func (r *AttunePolicyReconciler) executeResizes(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	workloads []client.Object,
	recommendations []attunev1alpha1.WorkloadRecommendation,
	podsByWorkload map[string][]corev1.Pod,
	collector rsmetrics.MetricsCollector,
	checks *resizePreChecks,
) (int, []attunev1alpha1.ResizeHistoryEntry) {
	logger := log.FromContext(ctx)
	if r.Clientset == nil {
		logger.Info("No clientset configured, skipping resize execution")
		return 0, nil
	}
	if resizeCycleErr(ctx) != nil {
		logger.Info("skipping resize; confirm store failed")
		return 0, nil
	}
	ctx = r.contextWithPreemption(ctx, policy)
	confirmBatch := &resizeConfirmBatch{}

	mode := policy.Spec.UpdateStrategy.Type
	canaryPct := int32(10)
	canaryAutoPromote := false
	if policy.Spec.UpdateStrategy.Canary != nil {
		canaryPct = policy.Spec.UpdateStrategy.Canary.Percentage
		canaryAutoPromote = policy.Spec.UpdateStrategy.Canary.AutoPromote
	}

	// Pre-build name→Object map for O(1) workload lookups.
	workloadMap := make(map[string]client.Object, len(workloads))
	for _, w := range workloads {
		workloadMap[w.GetName()] = w
	}

	// Canary auto-promotion: a clean watch promotes to full rollout.
	// The wait is the observation period, or the longest SLO window
	// when this collector can run a guardrail query.
	if mode == attunev1alpha1.UpdateTypeCanary && canaryAutoPromote {
		if policy.Status.Canary == nil {
			policy.Status.Canary = &attunev1alpha1.CanaryStatus{
				Phase:              attunev1alpha1.CanaryPhaseInProgress,
				ObservedGeneration: policy.Generation,
			}
		}
		for _, rec := range recommendations {
			if rec.Stale {
				continue
			}
			w := workloadMap[rec.Workload]
			if w == nil || isBatchWorkload(w) {
				continue
			}
			policy.Status.Canary.UpsertWorkload(rec.Workload)
		}
		// Drop leftover #571 rows (Job/CronJob, unmatched names) so they
		// cannot keep RollupPhase in InProgress forever. If that empties
		// the table, skip the legacy policy-wide clock: leftover Success
		// history would FullRollout and instantly promote the next app.
		emptied := pruneStaleCanaryWorkloads(policy.Status.Canary, workloadMap)
		if !emptied {
			hasSLOQuerier := false
			if policy.Spec.UpdateStrategy != nil {
				hasSLOQuerier = r.sloQuerierActive(ctx, collector, policy.Namespace, policy.Spec.UpdateStrategy.SLOGuardrails)
			}
			mode = r.resolveCanaryPhase(ctx, policy, mode, hasSLOQuerier)
		}
	}

	resizer := resize.NewPodResizer(r.Clientset, logger)
	resizer.AllowInPlaceMemoryLimitDecrease = r.AllowInPlaceMemoryLimitDecrease
	resizer.InPlacePodLevelResources = r.inPlacePodLevelResources()
	monitor := r.newSafetyMonitorIn(ctx, logger, policy, collector, policy.Spec.UpdateStrategy.SLOGuardrails)

	var totalResized int
	var history []attunev1alpha1.ResizeHistoryEntry
	now := metav1.NewTime(r.now())

	// Per-cycle budget caps. Protected by budgetMu for concurrent access.
	var budgetMu sync.Mutex
	cpuCap := int64(-1)
	memCap := int64(-1)
	cpuBudget := int64(-1)
	memBudget := int64(-1)
	if policy.Spec.UpdateStrategy.MaxTotalCPUIncrease != nil {
		cpuCap = policy.Spec.UpdateStrategy.MaxTotalCPUIncrease.MilliValue()
		cpuBudget = cpuCap
	}
	if policy.Spec.UpdateStrategy.MaxTotalMemoryIncrease != nil {
		memCap = policy.Spec.UpdateStrategy.MaxTotalMemoryIncrease.Value()
		memBudget = memCap
	}
	rateBucket := r.sharedIncreaseRateBucket(policy)
	reserveBudget := func(cpuIncrease, memIncrease int64) bool {
		budgetMu.Lock()
		defer budgetMu.Unlock()

		budgetExceeded := (cpuBudget >= 0 && cpuIncrease > cpuBudget) ||
			(memBudget >= 0 && memIncrease > memBudget)
		if budgetExceeded {
			return false
		}
		if rateBucket != nil && !rateBucket.tryDraw(cpuIncrease, memIncrease, r.now()) {
			return false
		}
		if cpuBudget >= 0 {
			cpuBudget -= cpuIncrease
		}
		if memBudget >= 0 {
			memBudget -= memIncrease
		}
		return true
	}
	refundBudget := func(cpuRefund, memRefund int64) {
		budgetMu.Lock()
		defer budgetMu.Unlock()

		if rateBucket != nil {
			rateBucket.refund(cpuRefund, memRefund)
		}
		if cpuBudget >= 0 {
			cpuBudget += cpuRefund
		}
		if memBudget >= 0 {
			memBudget += memRefund
		}
	}
	// Concurrency control: semaphore limits parallel resize calls.
	concurrency := int(policy.Spec.UpdateStrategy.MaxConcurrentResizes)
	if concurrency <= 0 {
		concurrency = 1
	}
	sem := make(chan struct{}, concurrency)

	var historyMu sync.Mutex
	var wg sync.WaitGroup
	var hpas []autoscalingv2.HorizontalPodAutoscaler
	if checks != nil && checks.hpasKnown {
		hpas = checks.hpas
	} else {
		listed, err := listNamespaceHPAs(ctx, r.Client, policy.Namespace)
		if err != nil {
			logger.Error(err, "Failed to list HPAs; skipping apply")
			return 0, nil
		}
		hpas = listed
	}

	for _, rec := range recommendations {
		if ctx.Err() != nil {
			logger.Info("Context cancelled, aborting remaining resizes")
			break
		}
		matchedWorkload := workloadMap[rec.Workload]
		if matchedWorkload == nil {
			continue
		}
		// Capped and timestamp-fill stamps are not resizes. Write them
		// before cooldown, rollout, and selection can skip the pod.
		r.persistPendingAnnotationOnlyOOMBumps(ctx, policy, matchedWorkload)

		// Batch workloads (Job/CronJob) are recommend-only; skip resize.
		if isBatchWorkload(matchedWorkload) {
			continue
		}

		if state := classifyObjectScale(matchedWorkload, hpas); state.idle() {
			logger.Info("Skipping resize for idle workload",
				"workload", rec.Workload, "scaleState", state.String())
			switch state {
			case scaleHPAZero:
				r.emitEventOnce(policy, corev1.EventTypeNormal, "WorkloadIdle", "resize",
					"Skipping apply for workload %s: HPA ScaledToZero", rec.Workload)
			case scaleManualZero:
				r.emitEventOnce(policy, corev1.EventTypeNormal, "WorkloadIdle", "resize",
					"Skipping apply for workload %s: spec.replicas is 0", rec.Workload)
			}
			continue
		}

		if r.isWorkloadCooldownActive(policy, rec.Workload) {
			logger.V(1).Info("Skipping resize, workload cooldown active",
				"workload", rec.Workload)
			continue
		}

		// Skip workloads with stale recommendations. A pending OOM bump,
		// or an in-hold floor still above a live memory request, still
		// applies. That path pins CPU and memory limits to the live pod.
		var (
			pods       []corev1.Pod
			podsLoaded bool
			pinLiveCPU bool
		)
		if rec.Stale && policy.Spec.Memory.OOMBump != nil {
			if podsByWorkload != nil {
				if stored, ok := podsByWorkload[rec.Workload]; ok && stored != nil {
					pods = stored
					podsLoaded = true
				}
			}
			if !podsLoaded {
				loaded, err := r.getPodsForWorkload(ctx, matchedWorkload)
				if err != nil {
					logger.Error(err, "Failed to get pods for workload", "workload", rec.Workload)
					operatormetrics.ReconcileErrorsTotal.WithLabelValues("get_pods").Inc()
					continue
				}
				pods = loaded
				podsLoaded = true
			}
			if filtered, qualify := r.staleOOMBumpRecommendation(policy, matchedWorkload, pods, rec); qualify {
				logger.V(1).Info("Applying OOM bump from a stale recommendation", "workload", rec.Workload)
				rec = filtered
				pinLiveCPU = true
			}
		}
		if rec.Stale && !pinLiveCPU {
			logger.Info("Skipping resize for workload with stale recommendation", "workload", rec.Workload)
			operatormetrics.StaleRecommendationsTotal.WithLabelValues(policy.Namespace, policy.Name).Inc()
			r.emitEventOnce(policy, corev1.EventTypeWarning, "StaleRecommendation", "resize",
				"Resize deferred for workload %s: recommendation is stale (metrics source may be unavailable)", rec.Workload)
			continue
		}

		if r.isRollingOut(matchedWorkload) {
			logger.Info("Skipping resize mid-rollout", "workload", rec.Workload)
			r.emitRolloutInProgress(policy, matchedWorkload)
			continue
		}

		if !podsLoaded {
			if podsByWorkload != nil {
				pods = podsByWorkload[rec.Workload]
			}
			if pods == nil {
				var err error
				pods, err = r.getPodsForWorkload(ctx, matchedWorkload)
				if err != nil {
					logger.Error(err, "Failed to get pods for workload", "workload", rec.Workload)
					operatormetrics.ReconcileErrorsTotal.WithLabelValues("get_pods").Inc()
					continue
				}
			}
		}
		if len(pods) == 0 {
			logger.Info("No pods found for workload", "workload", rec.Workload)
			continue
		}
		wlMode := mode
		if policy.Spec.UpdateStrategy.Type == attunev1alpha1.UpdateTypeCanary {
			if policy.Status.Canary.WorkloadPromoted(rec.Workload) {
				wlMode = attunev1alpha1.UpdateTypeAuto
			} else {
				wlMode = attunev1alpha1.UpdateTypeCanary
			}
		}
		// Filter before selection. OneShot and Canary otherwise pick a pod
		// that the rollout filter then drops, and the cycle resizes nothing.
		eligiblePods := r.filterRolloutPods(ctx, policy, matchedWorkload, rec.Workload, pods)
		if len(eligiblePods) == 0 {
			continue
		}
		var selectedPods []corev1.Pod
		switch wlMode {
		case attunev1alpha1.UpdateTypeOneShot:
			// OneShot walks remaining replicas; selectPodsForResize OneShot
			// is eligible[:1] and would pin the first replica forever (#682).
			selectedPods = r.firstOneShotPodNeedingResizePinned(ctx, policy, eligiblePods, rec, checks, pinLiveCPU)
		case attunev1alpha1.UpdateTypeCanary:
			var recorded []string
			if policy.Status.Canary != nil {
				recorded = policy.Status.Canary.Pods
			}
			selectedPods = selectCanaryPods(eligiblePods, canaryPct, recorded)
		default:
			selectedPods = selectPodsForResize(eligiblePods, wlMode, canaryPct)
		}
		logger.V(1).Info("Pod selection for resize",
			"workload", rec.Workload, "total", len(pods),
			"eligible", len(eligiblePods),
			"selected", len(selectedPods), "type", wlMode)
		if len(selectedPods) == 0 {
			continue
		}

		// Track canary pod names so users can identify the subset.
		if policy.Spec.UpdateStrategy.Type == attunev1alpha1.UpdateTypeCanary &&
			policy.Status.Canary != nil &&
			policy.Status.Canary.Phase == attunev1alpha1.CanaryPhaseInProgress {
			for _, p := range selectedPods {
				policy.Status.Canary.Pods = appendUnique(policy.Status.Canary.Pods, p.Name)
			}
		}

		var workloadResized int32 // atomic for concurrent access
		var planned []plannedPod
		for _, pod := range selectedPods {
			item, err := r.observeAndPlanPodWithLivePin(ctx, policy, pod, rec, matchedWorkload, pinLiveCPU)
			if err != nil {
				reason := "pod status unavailable; skipping resize"
				for _, containerRec := range rec.Containers {
					logger.Info("Skipping resize: "+reason,
						"pod", pod.Name, "namespace", pod.Namespace,
						"container", containerRec.Name, "error", err)
					r.emitEventOnce(policy, corev1.EventTypeWarning, "ResizeSkipped", "resize",
						"Resize blocked for pod %s container %s: %s", pod.Name, containerRec.Name, reason)
					recordCapacitySkip(policy, reason)
				}
				continue
			}
			planned = append(planned, item)
		}

		budgetMu.Lock()
		snapCPU, snapMem := cpuBudget, memBudget
		budgetMu.Unlock()
		var deferred []resizeAction
		observed := planned
		planned, deferred = filterPlannedByBudget(planned, snapCPU, snapMem)
		for _, d := range deferred {
			r.recordBudgetBlock(logger, policy, d.PodName, d.Container, d.CPUIncrease, d.MemIncrease, cpuCap, memCap, rateBucket)
			podNS := ""
			if matchedWorkload != nil {
				podNS = matchedWorkload.GetNamespace()
			}
			for _, item := range observed {
				if item.Pod.Name == d.PodName {
					podNS = item.Pod.Namespace
					break
				}
			}
			r.dropOOMBumpStamp(policy, matchedWorkload, d.Container, podNS, d.PodName, true)
		}

		for _, item := range planned {
			item, workloadName := item, rec.Workload
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer wg.Done()
				defer func() { <-sem }()

				pod := item.Pod
				actions := item.Actions
				var podHistory []attunev1alpha1.ResizeHistoryEntry
				var podReservedCPU, podReservedMem int64
				podResized := false
				skipEviction := false

				for i, action := range actions {
					// Dest leftover clamp stays on the plan after converge
					// (rec 500m, leftover 200m, live already 200m). Count
					// only when this cycle still needs to apply.
					if len(action.Clamped) > 0 && !action.AtTarget {
						logger.V(1).Info("Requests clamped to limits",
							"pod", pod.Name, "container", action.Container,
							"clampedResources", action.Clamped)
						for _, res := range action.Clamped {
							operatormetrics.RequestClampedTotal.WithLabelValues(
								policy.Namespace, policy.Name, action.Container, res).Inc()
						}
					}
					r.emitLiveResizeApply(ctx, policy, &pod, action.ContainerRec, action.ApplyMeta)
					if action.AtTarget {
						r.emitResizeUnchangedIfFilteredOrClamped(ctx, policy, &pod, action.ContainerRec, action.Target, action.ApplyMeta.PreClamped)
						r.settleUnchangedOOMBump(ctx, policy, &pod, matchedWorkload, action.Container, action.Target)
						continue
					}
					cpuIncrease, memIncrease := action.CPUIncrease, action.MemIncrease

					// Reserve budget before resizing so concurrent goroutines cannot
					// overspend the cap. Refund it below if the resize did not stick.
					if !reserveBudget(cpuIncrease, memIncrease) {
						r.recordBudgetBlock(logger, policy, pod.Name, action.Container, cpuIncrease, memIncrease, cpuCap, memCap, rateBucket)
						r.dropOOMBumpStamp(policy, matchedWorkload, action.Container, pod.Namespace, pod.Name, true)
						continue
					}

					entries, outcome := r.resizeContainer(ctx, resizeParams{
						Policy:       policy,
						Pod:          &pod,
						Workload:     matchedWorkload,
						WorkloadName: workloadName,
						ContainerRec: action.ContainerRec,
						Target:       action.Target,
						Resizer:      resizer,
						Monitor:      monitor,
						Now:          now,
						Checks:       checks,
						SkipEviction: skipEviction,
						LiveApplied:  true,
						ApplyMeta:    action.ApplyMeta,
						Confirm:      confirmBatch,
					})
					if outcome == resizeOutcomeConfirmPending {
						podHistory = append(podHistory, entries...)
						if resizeHistoryReverted(entries) {
							refundBudget(cpuIncrease, memIncrease)
						}
						// One confirm owns the pod. A second container would
						// raise the envelope again before the first Get.
						break
					}
					if outcome == resizeOutcomeNone {
						podHistory = append(podHistory, entries...)
						refundBudget(cpuIncrease, memIncrease)
						continue
					}
					if outcome == resizeOutcomeEvicted {
						refundBudget(cpuIncrease+podReservedCPU, memIncrease+podReservedMem)
						podHistory = removeSuccessfulInPlaceHistory(podHistory)
						podHistory = append(podHistory, entries...)
						podResized = false
						break
					}
					if outcome == resizeOutcomeEvictionBlocked {
						// Eviction was attempted and failed. Do not retry the
						// same List+Evict for remaining containers, but still
						// let siblings take the in-place path.
						// Leave podResized as-is so a prior in-place success
						// still counts (unlike Evicted, which clears it).
						refundBudget(cpuIncrease, memIncrease)
						podHistory = append(podHistory, entries...)
						skipEviction = true
						continue
					}
					podHistory = append(podHistory, entries...)
					podReservedCPU += cpuIncrease
					podReservedMem += memIncrease
					podResized = true
					// persistResizeAnnotations refreshes RV and annotations.
					// Re-Get so a kubelet Infeasible from this apply is
					// visible to the next container. Skip on Get error:
					// the persist copy is enough to continue.
					if i < len(actions)-1 {
						if live, err := r.fetchLivePodForResize(ctx, &pod); err == nil && live != nil {
							pod = *live
						}
					}
				}
				if len(podHistory) > 0 {
					historyMu.Lock()
					history = append(history, podHistory...)
					if podResized {
						r.startCanaryWatch(policy, pod.Name, workloadName)
					}
					historyMu.Unlock()
				}
				if podResized {
					atomic.AddInt32(&workloadResized, 1)
				}
			}()
		}
		wg.Wait() // wait for all pods in this workload before moving to the next
		r.storeAppliedOOMBumps(ctx, policy, matchedWorkload, rec)
		if atomic.LoadInt32(&workloadResized) > 0 {
			totalResized++
		}
	}
	if err := r.storeResizeConfirmBatch(ctx, policy, confirmBatch); err != nil {
		logger.Error(err, "Failed to store resize confirm entries")
		noteConfirmStoreErr(ctx, err)
	}

	return totalResized, history
}

// resizeParams groups parameters for resizeContainer, reducing the function
// signature from 9 parameters to 2 (ctx + params).
type resizeParams struct {
	Policy       *attunev1alpha1.AttunePolicy
	Pod          *corev1.Pod
	Workload     client.Object
	WorkloadName string
	ContainerRec attunev1alpha1.ContainerRecommendation
	Target       corev1.ResourceRequirements
	Resizer      *resize.PodResizer
	Monitor      *safety.Monitor
	Now          metav1.Time
	Checks       *resizePreChecks
	// SkipEviction is set after a sibling on this pod already failed
	// eviction fallback, so later containers still try in-place but do
	// not repeat List+Evict.
	SkipEviction bool
	// LiveApplied means executeResizes already ran applyLiveResizeTarget
	// (after at most one live Get for the pod). Target is the applied value.
	LiveApplied bool
	// ApplyMeta is the clamp/floor result from plan when LiveApplied is set.
	ApplyMeta liveResizeApplyMeta
	// Confirm collects grows that must not record Success until a later Get.
	Confirm *resizeConfirmBatch
}

// resizeOutcome tells executeResizes whether a container resize succeeded
// in-place, fell back to eviction, or did not stick.
type resizeOutcome int

const (
	resizeOutcomeNone resizeOutcome = iota
	resizeOutcomeInPlace
	resizeOutcomeEvicted
	// resizeOutcomeEvictionBlocked means eviction fallback ran and did not
	// evict (last replica, list failure, no selector, or PDB denial).
	resizeOutcomeEvictionBlocked
	// resizeOutcomeConfirmPending means UpdateResize was sent and Success
	// waits for reconcileResizeConfirm. Do not mark the resize time.
	resizeOutcomeConfirmPending
)

// resizeContainer performs a single container resize on a pod, including
// skip checks, the resize call, annotation persistence, and safety checks.
// It returns the history entries produced and the outcome so callers can
// distinguish in-place success, eviction fallback, and no-op/failure.
func (r *AttunePolicyReconciler) resizeContainer(
	ctx context.Context,
	p resizeParams,
) ([]attunev1alpha1.ResizeHistoryEntry, resizeOutcome) {
	logger := log.FromContext(ctx)
	policy, pod, workload, workloadName := p.Policy, p.Pod, p.Workload, p.WorkloadName
	containerRec, resizer, monitor, now := p.ContainerRec, p.Resizer, p.Monitor, p.Now
	target := p.Target
	if r.resizeConfirmBlocks(ctx, policy, pod, p.Confirm) {
		logger.V(1).Info("Skipping resize: preemption confirm is still pending",
			"pod", pod.Name, "container", containerRec.Name)
		return nil, resizeOutcomeNone
	}

	// Live-Get before floor and pressure gates unless executeResizes already
	// applied the live target for budget accounting. The listed/informer pod
	// can lag a prior in-place resize: a stale-low limit clips the usage
	// floor below live usage; a stale-high request classifies a live
	// increase as a decrease and skips MemoryPressure / unavailable /
	// neighbor gates. Fail-closed on Get error.
	var applyMeta liveResizeApplyMeta
	if !p.LiveApplied {
		if live, err := r.fetchLivePodForResize(ctx, pod); err != nil {
			reason := "pod status unavailable; skipping resize"
			logger.Info("Skipping resize: "+reason,
				"pod", pod.Name, "namespace", pod.Namespace, "container", containerRec.Name, "error", err)
			r.emitEventOnce(policy, corev1.EventTypeWarning, "ResizeSkipped", "resize",
				"Resize blocked for pod %s container %s: %s", pod.Name, containerRec.Name, reason)
			recordCapacitySkip(policy, reason)
			return nil, resizeOutcomeNone
		} else if live != nil {
			pod = live
		}
		target, applyMeta = r.applyLiveResizeTarget(policy, pod, containerRec, target)
		r.emitLiveResizeApply(ctx, policy, pod, containerRec, applyMeta)
	} else {
		applyMeta = p.ApplyMeta
	}
	preClamped := applyMeta.PreClamped

	if reason := startupBoostBlocksCPUDecrease(policy, pod, containerRec.Name, target, r.now()); reason != "" {
		logger.Info("Skipping resize: "+reason,
			"pod", pod.Name, "container", containerRec.Name)
		r.emitEventOnce(policy, corev1.EventTypeWarning, "ResizeSkipped", "resize",
			"Resize blocked for pod %s container %s: %s", pod.Name, containerRec.Name, reason)
		return nil, resizeOutcomeNone
	}

	if dec := r.evaluatePodEnvelope(policy, pod, containerRec.Name, target); dec.Skip {
		logger.Info("Skipping resize: "+resize.EnvelopeSkipMessage,
			"pod", pod.Name, "container", containerRec.Name)
		r.emitEventOnce(policy, corev1.EventTypeWarning, "ResizeSkipped", "resize",
			"Resize blocked for pod %s container %s: %s", pod.Name, containerRec.Name, resize.EnvelopeSkipMessage)
		return []attunev1alpha1.ResizeHistoryEntry{{
			Timestamp: now, Workload: workloadName, Container: containerRec.Name,
			Resource: "cpu+memory", Method: resize.MethodInPlace,
			Result: attunev1alpha1.ResizeResultFailed, Reason: resize.ReasonEnvelopeConstraint,
		}}, resizeOutcomeNone
	}

	skip, reason := r.shouldSkipResize(ctx, pod, containerRec, target, p.Checks)
	if skip {
		if reason != "" {
			logger.Info("Skipping resize: "+reason,
				"pod", pod.Name, "container", containerRec.Name)
			r.emitEventOnce(policy, corev1.EventTypeWarning, "ResizeSkipped", "resize",
				"Resize blocked for pod %s container %s: %s", pod.Name, containerRec.Name, reason)
			recordCapacitySkip(policy, reason)
			if strings.Contains(reason, "QoS class") {
				r.dropOOMBumpStamp(policy, workload, containerRec.Name, pod.Namespace, pod.Name, true)
			}
		} else {
			r.emitResizeUnchangedIfFilteredOrClamped(ctx, policy, pod, containerRec, target, preClamped)
			r.settleUnchangedOOMBump(ctx, policy, pod, workload, containerRec.Name, target)
		}
		return nil, resizeOutcomeNone
	}

	// Last-moment live pressure re-check. Per-cycle nodeCache can hold a
	// pre-flip snapshot, and k3s/kubelet can clear or set conditions between
	// shouldSkipResize and UpdateResize. Always re-Get for pressure so we do
	// not apply a memory (or disk/PID) increase under active pressure.
	if pod.Spec.NodeName != "" {
		live := r.getNodeForResize(ctx, pod.Spec.NodeName)
		if live != nil {
			if reason := nodePressureBlocksIncrease(live, pod, containerRec.Name, target); reason != "" {
				logger.Info("Skipping resize (live re-check): "+reason,
					"pod", pod.Name, "container", containerRec.Name,
					"node", pod.Spec.NodeName,
					"memoryPressure", nodeConditionStatus(live, corev1.NodeMemoryPressure),
					"diskPressure", nodeConditionStatus(live, corev1.NodeDiskPressure),
					"pidPressure", nodeConditionStatus(live, corev1.NodePIDPressure))
				r.emitEventOnce(policy, corev1.EventTypeWarning, "ResizeSkipped", "resize",
					"Resize blocked for pod %s container %s: %s", pod.Name, containerRec.Name, reason)
				recordCapacitySkip(policy, reason)
				return nil, resizeOutcomeNone
			}
			// Forensic: nightlies that race synthetic MemoryPressure need to
			// see which condition status authorized the apply (#481).
			logger.V(1).Info("live node pressure re-check clear; applying resize",
				"pod", pod.Name, "container", containerRec.Name,
				"node", pod.Spec.NodeName,
				"memoryPressure", nodeConditionStatus(live, corev1.NodeMemoryPressure),
				"diskPressure", nodeConditionStatus(live, corev1.NodeDiskPressure),
				"pidPressure", nodeConditionStatus(live, corev1.NodePIDPressure),
				"memTarget", target.Requests.Memory().String(),
				"cpuTarget", target.Requests.Cpu().String())
		} else if targetIncreasesRequests(pod, containerRec.Name, target) {
			// Fail-closed: cannot verify pressure/allocatable (#483).
			reason := "node status unavailable; skipping request increase"
			logger.Info("Skipping resize (live re-check): "+reason,
				"pod", pod.Name, "container", containerRec.Name, "node", pod.Spec.NodeName)
			r.emitEventOnce(policy, corev1.EventTypeWarning, "ResizeSkipped", "resize",
				"Resize blocked for pod %s container %s: %s", pod.Name, containerRec.Name, reason)
			recordCapacitySkip(policy, reason)
			return nil, resizeOutcomeNone
		} else {
			logger.V(1).Info("node unavailable for live re-check; allowing non-increase resize",
				"pod", pod.Name, "container", containerRec.Name, "node", pod.Spec.NodeName)
		}
	}

	evictionHistory := func() []attunev1alpha1.ResizeHistoryEntry {
		return []attunev1alpha1.ResizeHistoryEntry{
			{
				Timestamp: now, Workload: workloadName, Container: containerRec.Name,
				Resource: "cpu+memory", Method: "Eviction", Result: attunev1alpha1.ResizeResultEvicted,
			},
		}
	}

	// Pods already marked Infeasible cannot be resized in-place on the current node.
	if resize.IsResizeInfeasible(pod) {
		if policy.Spec.UpdateStrategy.ResizeMethod == attunev1alpha1.ResizeMethodInPlaceOrRecreate && !p.SkipEviction {
			logger.Info("Pod resize is Infeasible, attempting eviction fallback",
				"pod", pod.Name, "container", containerRec.Name)
			evicted, reason := r.tryEvictionFallback(ctx, policy, pod, workload, workloadName, containerRec.Name, resizer)
			if evicted {
				return evictionHistory(), resizeOutcomeEvicted
			}
			if reason == "" {
				reason = "infeasible"
			}
			return []attunev1alpha1.ResizeHistoryEntry{{
				Timestamp: now, Workload: workloadName, Container: containerRec.Name,
				Resource: "cpu+memory", Method: resize.MethodInPlace,
				Result: attunev1alpha1.ResizeResultFailed, Reason: reason,
			}}, resizeOutcomeEvictionBlocked
		}
		if p.SkipEviction {
			return []attunev1alpha1.ResizeHistoryEntry{{
				Timestamp: now, Workload: workloadName, Container: containerRec.Name,
				Resource: "cpu+memory", Method: resize.MethodInPlace,
				Result: attunev1alpha1.ResizeResultFailed, Reason: "infeasible",
			}}, resizeOutcomeNone
		}
		logger.Info("Pod resize is Infeasible and resizeMethod is InPlaceOnly, skipping",
			"pod", pod.Name, "container", containerRec.Name)
		operatormetrics.InfeasibleSkippedTotal.WithLabelValues(pod.Namespace, workloadName).Inc()
		r.emitEventOnce(policy, corev1.EventTypeWarning, "InfeasibleBlocked", "resize",
			"Pod %s cannot be resized in-place (Infeasible) and resizeMethod is InPlaceOnly; consider InPlaceOrRecreate or free node capacity",
			pod.Name)
		return []attunev1alpha1.ResizeHistoryEntry{{
			Timestamp: now, Workload: workloadName, Container: containerRec.Name,
			Resource: "cpu+memory", Method: resize.MethodInPlace,
			From: "", To: "",
			Result: attunev1alpha1.ResizeResultFailed, Reason: "infeasible",
		}}, resizeOutcomeNone
	}

	if restartResources := resize.RestartContainerResources(pod, containerRec.Name); len(restartResources) > 0 {
		logger.Info("Container has RestartContainer resize policy; resize will trigger container restart",
			"pod", pod.Name, "container", containerRec.Name, "restartResources", restartResources)
		r.emitEventOnce(policy, corev1.EventTypeWarning, "RestartOnResize", "resize",
			"Container %s in pod %s has RestartContainer resize policy for %v; resize will restart the container",
			containerRec.Name, pod.Name, restartResources)
	}

	// Snapshot the charge before ResizePod. A later persist replaces
	// *pod, and recomputing the delta from that object is zero.
	inPlace := r.inPlacePodLevelResources()
	quotaCurrent := resourceRequirementsFromValues(liveContainerCurrent(pod, containerRec))
	chargeCPU, chargeMem, chargeCPULim, chargeMemLim, scopePod := podQuotaCharge(pod, containerRec.Name, inPlace, quotaCurrent, target)
	if err := tryReserveQuotaForPod(p.Checks, pod, containerRec.Name, inPlace, quotaCurrent, target); err != nil {
		reason := "quota/limitrange violation: " + err.Error()
		logger.Info("Skipping resize: "+reason,
			"pod", pod.Name, "container", containerRec.Name)
		r.emitEventOnce(policy, corev1.EventTypeWarning, "ResizeSkipped", "resize",
			"Resize blocked for pod %s container %s: %s", pod.Name, containerRec.Name, reason)
		recordCapacitySkip(policy, reason)
		return nil, resizeOutcomeNone
	}
	keepQuota := false
	defer func() {
		if !keepQuota {
			refundQuotaCharged(p.Checks, scopePod, chargeCPU, chargeMem, chargeCPULim, chargeMemLim)
		}
	}()

	resizeStart := r.now()
	results, err := resizer.ResizePod(ctx, pod, containerRec.Name, target)
	if err == nil {
		noteResizeSubmitted(ctx, podAfterResize(pod, results))
	}
	if err != nil {
		evictionFailReason := ""
		if policy.Spec.UpdateStrategy.ResizeMethod == attunev1alpha1.ResizeMethodInPlaceOrRecreate && !p.SkipEviction {
			evicted, reason := r.tryEvictionFallback(ctx, policy, pod, workload, workloadName, containerRec.Name, resizer)
			if evicted {
				return evictionHistory(), resizeOutcomeEvicted
			}
			evictionFailReason = reason
		}

		logger.Error(err, "Failed to resize pod",
			"pod", pod.Name, "container", containerRec.Name, "evictionReason", evictionFailReason)
		var entries []attunev1alpha1.ResizeHistoryEntry
		for _, res := range results {
			entry := newHistoryEntry(now, workloadName, containerRec.Name, res, attunev1alpha1.ResizeResultFailed)
			if evictionFailReason != "" {
				entry.Reason = evictionFailReason
			}
			entries = append(entries, entry)
			operatormetrics.ResizeTotal.WithLabelValues(pod.Namespace, workloadName, res.Resource, "failed").Inc()
		}
		if r.Recorder != nil {
			if evictionFailReason != "" {
				r.Recorder.Eventf(policy, nil, corev1.EventTypeWarning, "ResizeFailed", "resize",
					"Failed to resize pod %s container %s: %v (eviction fallback: %s)",
					pod.Name, containerRec.Name, err, evictionFailReason)
			} else {
				r.Recorder.Eventf(policy, nil, corev1.EventTypeWarning, "ResizeFailed", "resize",
					"Failed to resize pod %s container %s: %v", pod.Name, containerRec.Name, err)
			}
		}
		if evictionFailReason != "" {
			return entries, resizeOutcomeEvictionBlocked
		}
		return entries, resizeOutcomeNone
	}

	if r.resizePreemptionRefusalApplies(ctx, policy, pod) && targetIncreasesRequests(pod, containerRec.Name, target) {
		var restartCount int32
		if cs := findContainerStatusByName(pod, containerRec.Name); cs != nil {
			restartCount = cs.RestartCount
		}
		oomStamp := ""
		if pending, ok := r.peekOOMBump(policy, workload, containerRec.Name, pod); ok {
			if !pending.AnnotationOnly && !memoryTargetRaisesLive(pod, containerRec.Name, target) {
				r.dropOOMBumpStamp(policy, workload, containerRec.Name, pod.Namespace, pod.Name, true)
			} else if raw, fmtErr := formatOOMBumpRecord(pending.Stamp); fmtErr == nil {
				oomStamp = raw
			}
		}
		hist, outcome := r.observeSubmittedResize(ctx, policy, pod, containerRec, workloadName, now, results, restartCount, oomStamp, p.Confirm)
		if outcome == resizeOutcomeConfirmPending && !resizeHistoryReverted(hist) {
			keepQuota = true
		}
		return hist, outcome
	}

	operatormetrics.ResizeDuration.WithLabelValues(pod.Namespace, workloadName).Observe(time.Since(resizeStart).Seconds())

	var history []attunev1alpha1.ResizeHistoryEntry
	for _, res := range results {
		result := attunev1alpha1.ResizeResultSuccess
		if !res.Success {
			result = attunev1alpha1.ResizeResultFailed
		}
		history = append(history, newHistoryEntry(now, workloadName, containerRec.Name, res, result))
		if res.Success {
			operatormetrics.ResizeTotal.WithLabelValues(pod.Namespace, workloadName, res.Resource, "success").Inc()
			if r.Recorder != nil {
				r.Recorder.Eventf(policy, nil, corev1.EventTypeNormal, "Resized", "resize",
					"Resized %s %s/%s: %s %s -> %s",
					res.Resource, workloadName, containerRec.Name, res.Resource, res.From.String(), res.To.String())
			}
		}
	}
	// Observability: successful in-place apply of a lower memory limit.
	anySuccess := false
	for _, res := range results {
		if res.Success {
			anySuccess = true
			break
		}
	}
	current := liveContainerCurrent(pod, containerRec)

	if anySuccess {
		if curLim := current.MemoryLimit; !curLim.IsZero() {
			if newLim, ok := target.Limits[corev1.ResourceMemory]; ok && newLim.Cmp(curLim) < 0 {
				operatormetrics.MemoryLimitDecreaseTotal.WithLabelValues(
					policy.Namespace, policy.Name, "applied").Inc()
			}
		}
	}

	originalResources := resourceRequirementsFromValues(current)

	var restartCount int32
	if cs := findContainerStatusByName(pod, containerRec.Name); cs != nil {
		restartCount = cs.RestartCount
	}

	// revert reverts the resize and marks all history entries as Reverted.
	// Returns true when RevertPod failed and the higher requests are still
	// on the pod. Callers must not refund the cycle budget in that case.
	revert := func(reason string) bool {
		revertRecord := safety.ResizeRecord{
			PodName:           pod.Name,
			Namespace:         pod.Namespace,
			Container:         containerRec.Name,
			OriginalResources: originalResources,
			WorkloadName:      workloadName,
			ResizedAt:         now.Time,
		}
		adjusted, suppress := r.oomBumpRevertGate(ctx, policy, pod, revertRecord, reason, r.now())
		if suppress {
			logger.Info("OOM bump hold suppresses revert",
				"pod", pod.Name, "container", containerRec.Name, "reason", reason)
			// The bumped request stays. Callers must not refund the cycle budget.
			return true
		}
		revertRecord = adjusted
		revertFailed := false
		revertCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), safetyRevertTimeout)
		revertErr := monitor.RevertPod(revertCtx, revertRecord)
		if revertErr == nil {
			if fresh, ferr := r.fetchLivePodForResize(revertCtx, pod); ferr == nil && fresh != nil {
				*pod = *fresh
			}
		}
		cancel()
		if revertErr != nil {
			logger.Error(revertErr, "Failed to revert pod after "+reason, "pod", pod.Name)
			operatormetrics.RevertFailuresTotal.WithLabelValues(pod.Namespace, workloadName, reason).Inc()
			revertFailed = true
		}
		if !revertFailed {
			operatormetrics.RevertsTotal.WithLabelValues(pod.Namespace, workloadName, reason).Inc()
			for _, res := range results {
				if res.Success {
					operatormetrics.ResizeTotal.WithLabelValues(pod.Namespace, workloadName, res.Resource, "reverted").Inc()
				}
			}
			if r.Recorder != nil {
				r.Recorder.Eventf(policy, nil, corev1.EventTypeWarning, string(attunev1alpha1.ResizeResultReverted), "revert",
					"Reverted resize on %s/%s: %s", workloadName, containerRec.Name, reason)
			}
			if err := r.markResizeTime(ctx, policy, workloadName); err != nil {
				logger.Error(err, "Failed to stamp last-resize-time after apply revert",
					"pod", pod.Name, "workload", workloadName)
			}
			// A non-OOM full revert must not keep the floor. Drop the new
			// stamp before storeApplied. baseHeld still rewrites the previous hold.
			if oomBumpShouldClearAfterRevert(pod, containerRec.Name, reason, now.Time, r.now(), oomBumpMaxBumps(policy)) {
				r.clearOOMBumpAfterFullRevert(ctx, policy, workload, pod, containerRec.Name, nil, false)
			}
		}
		// Always mark history entries regardless of whether the revert succeeded.
		// On revert failure, mark as Failed so the resize is not recorded as Success.
		resultStatus := attunev1alpha1.ResizeResultReverted
		if revertFailed {
			resultStatus = attunev1alpha1.ResizeResultFailed
		}
		for i := range history {
			if history[i].Workload == workloadName && history[i].Container == containerRec.Name {
				history[i].Result = resultStatus
				history[i].Reason = reason
			}
		}
		return revertFailed
	}

	oomStamp := ""
	if pending, ok := r.peekOOMBump(policy, workload, containerRec.Name, pod); ok {
		// A limit clamp can leave memory at the live request while CPU
		// still changes. That resize must not spend a maxBumps step.
		if !pending.AnnotationOnly && !memoryTargetRaisesLive(pod, containerRec.Name, target) {
			r.dropOOMBumpStamp(policy, workload, containerRec.Name, pod.Namespace, pod.Name, true)
		} else if raw, fmtErr := formatOOMBumpRecord(pending.Stamp); fmtErr == nil {
			oomStamp = raw
		}
	}
	trackCtx := ctx
	if len(results) > 0 {
		trackCtx = withAppliedEnvelope(ctx, results[0].AppliedPodResources)
	}
	if reason, err := r.persistResizeAnnotations(trackCtx, pod, containerRec, policy.Name, workloadName, now, restartCount, oomStamp); err != nil {
		// Tracking was not written. Stamp the pre-resize envelope so
		// this revert, or a later one if it fails, can put it back.
		// An earlier container may already own the open window's snapshot.
		// A successful revert of this container must not delete that copy.
		ownsSnapshot := r.patchOriginalPodEnvelope(ctx, pod)
		if revert(reason) {
			// Revert did not land. One tracking write records the resize that is still applied.
			if _, trackErr := r.writeResizeTracking(trackCtx, pod, containerRec, policy.Name, workloadName, now, restartCount, oomStamp); trackErr != nil {
				logger.Error(trackErr, "Failed to write resize tracking after revert failed",
					"pod", pod.Name, "reason", reason)
			}
			keepQuota = true
			return history, resizeOutcomeInPlace
		}
		if ownsSnapshot {
			r.clearOriginalPodEnvelope(ctx, pod)
		}
		return history, resizeOutcomeNone
	}

	record := safety.ResizeRecord{
		PodName:           pod.Name,
		Namespace:         pod.Namespace,
		Container:         containerRec.Name,
		OriginalResources: originalResources,
		NewResources:      target,
		ResizedAt:         now.Time,
		RestartCount:      restartCount,
		WorkloadName:      workloadName,
	}
	// Count the bump only when this resize is still the live request.
	// A successful immediate revert drops the stamp and must not increment.
	stuck := func() {
		if oomStamp == "" {
			return
		}
		r.finishStoredOOMBump(policy, workload, containerRec.Name, pod)
	}
	if reason, err := r.runImmediateSafetyCheck(ctx, policy, record); err != nil {
		stuck()
		keepQuota = true
		return history, resizeOutcomeInPlace
	} else if reason != "" {
		if revert(reason) {
			stuck()
			keepQuota = true
			return history, resizeOutcomeInPlace
		}
		return history, resizeOutcomeNone
	}
	stuck()

	keepQuota = true
	return history, resizeOutcomeInPlace
}

// errTrackingRefetch is a Clientset Get failure from writeResizeTracking.
// persistResizeAnnotations returns it immediately as re-fetch-failed.
var errTrackingRefetch = errors.New("re-fetch pod for resize tracking")

// persistResizeAnnotations re-fetches the pod from the API server and writes
// tracking labels and annotations with a metadata merge patch. The patch
// carries only keys this write changed and has no resourceVersion, so a
// kubelet status write does not conflict with it and a concurrent annotation
// update is left alone. A conflict on the patch itself is retried with
// backoff. On exhaustion the caller reverts the resize.
//
// A non-conflict write error (timeout after the apiserver committed) is not
// treated as failure when a follow-up Get shows this persist's tracking
// annotations already landed. Reverting in that case would roll the spec
// back and leave stale tracking annotations.
func (r *AttunePolicyReconciler) persistResizeAnnotations(
	ctx context.Context,
	pod *corev1.Pod,
	containerRec attunev1alpha1.ContainerRecommendation,
	policyName string,
	workloadName string,
	now metav1.Time,
	restartCount int32,
	oomStamp string,
) (revertReason string, err error) {
	logger := log.FromContext(ctx)

	const maxRetries = 3
	backoff := retry.DefaultBackoff
	for attempt := range maxRetries {
		if attempt > 0 {
			wait := backoff.Step()
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return "annotation-persist-failed", ctx.Err()
			case <-timer.C:
			}
		}
		freshPod, writeErr := r.writeResizeTracking(ctx, pod, containerRec, policyName, workloadName, now, restartCount, oomStamp)
		if writeErr == nil {
			// Propagate the patched pod so later containers on this pod
			// see the tracking keys and the resourceVersion from the patch.
			*pod = *freshPod
			return "", nil
		}
		if errors.Is(writeErr, errTrackingRefetch) {
			logger.Error(writeErr, "Failed to re-fetch pod after resize, reverting to avoid untracked resize", "pod", pod.Name)
			return "re-fetch-failed", writeErr
		}
		if apierrors.IsConflict(writeErr) {
			logger.Info("Annotation update conflict, retrying", "pod", pod.Name, "attempt", attempt+1, "maxRetries", maxRetries)
			continue
		}
		// Timeout and other non-conflict errors can race a successful write.
		// Confirm via Clientset Get (not the informer cache) before revert.
		confirmed, confirmErr := r.confirmTrackingAnnotations(ctx, pod.Namespace, pod.Name, freshPod, containerRec.Name)
		if confirmErr != nil {
			logger.Error(confirmErr, "Failed to confirm annotation persist after write error",
				"pod", pod.Name, "writeError", writeErr.Error())
			return "annotation-persist-failed", writeErr
		}
		if confirmed != nil {
			logger.Info("Annotation persist write error after committed tracking annotations; treating as success",
				"pod", pod.Name, "writeError", writeErr.Error())
			*pod = *confirmed
			return "", nil
		}
		logger.Error(writeErr, "Failed to persist resize tracking annotations, reverting resize", "pod", pod.Name)
		return "annotation-persist-failed", writeErr
	}
	logger.Error(nil, "Exhausted annotation persist retries, reverting resize", "pod", pod.Name, "maxRetries", maxRetries)
	return "annotation-persist-conflict", fmt.Errorf("exhausted %d annotation persist retries", maxRetries)
}

// writeResizeTracking reads the live pod and merge-patches tracking
// labels and annotations. The patch does not include resourceVersion.
func (r *AttunePolicyReconciler) writeResizeTracking(
	ctx context.Context,
	pod *corev1.Pod,
	containerRec attunev1alpha1.ContainerRecommendation,
	policyName string,
	workloadName string,
	now metav1.Time,
	restartCount int32,
	oomStamp string,
) (*corev1.Pod, error) {
	freshPod, getErr := r.Clientset.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
	if getErr != nil {
		return nil, fmt.Errorf("%w: %w", errTrackingRefetch, getErr)
	}

	beforeAnn := maps.Clone(freshPod.Annotations)
	beforeLabels := maps.Clone(freshPod.Labels)
	freshPod.Annotations = ensureAnnotations(freshPod.Annotations)
	freshPod.Annotations[annotationResizedAt] = now.UTC().Format(time.RFC3339)
	freshPod.Annotations[annotationResizedWorkload] = workloadName
	if freshPod.Labels == nil {
		freshPod.Labels = make(map[string]string)
	}
	freshPod.Labels[labelTracked] = "true"
	freshPod.Annotations[annotationPolicy] = policyName
	appendResizedContainer(freshPod, containerRec.Name)
	// Snapshot the pre-resize live container. rec.Current is the
	// pod-template value and is stale after an earlier in-place resize.
	current := liveContainerCurrent(pod, containerRec)
	freshPod.Annotations[annotationOriginalCPUPrefix+containerRec.Name] = current.CPURequest.String()
	freshPod.Annotations[annotationOriginalMemoryPrefix+containerRec.Name] = current.MemoryRequest.String()
	if !current.CPULimit.IsZero() {
		freshPod.Annotations[annotationOriginalCPULimitPrefix+containerRec.Name] = current.CPULimit.String()
	}
	if !current.MemoryLimit.IsZero() {
		freshPod.Annotations[annotationOriginalMemoryLimitPrefix+containerRec.Name] = current.MemoryLimit.String()
	}
	freshPod.Annotations[annotationOriginalRestartCountPrefix+containerRec.Name] = strconv.FormatInt(int64(restartCount), 10)
	observationOpen := beforeAnn[annotationResizedAt] != ""
	sets, clears := resize.PodEnvelopePatch(pod, beforeAnn, r.inPlacePodLevelResources(), observationOpen)
	for k, v := range sets {
		freshPod.Annotations[k] = v
	}
	for _, k := range clears {
		delete(freshPod.Annotations, k)
	}
	if oomStamp != "" {
		if key, keyOK := oomBumpKey(containerRec.Name); keyOK {
			freshPod.Annotations[key] = oomStamp
		}
	}
	// Baseline is the pre-resize envelope. Last-written is the envelope
	// ResizePod returned, not a second RaiseToCover and not the resize body.
	stampResizeEnvelopeAnnotations(freshPod, pod, beforeAnn, appliedEnvelopeFrom(ctx))

	raw, err := resizeTrackingMergePatch(beforeAnn, beforeLabels, freshPod, clears)
	if err != nil {
		return freshPod, err
	}
	if err := r.Patch(ctx, freshPod, client.RawPatch(types.MergePatchType, raw)); err != nil {
		return freshPod, err
	}
	return freshPod, nil
}

// resizeTrackingMergePatch sends only keys this write changed. A nil value
// would delete a key, so unchanged keys are omitted rather than copied.
// Copying the whole map would overwrite a concurrent annotation update
// with the Get snapshot.
func resizeTrackingMergePatch(beforeAnn, beforeLabels map[string]string, pod *corev1.Pod, clears []string) ([]byte, error) {
	anns := map[string]any{}
	for k, v := range pod.Annotations {
		if beforeAnn[k] != v {
			anns[k] = v
		}
	}
	for _, k := range clears {
		anns[k] = nil
	}
	labels := map[string]any{}
	for k, v := range pod.Labels {
		if beforeLabels[k] != v {
			labels[k] = v
		}
	}
	return json.Marshal(map[string]any{
		"metadata": map[string]any{
			"annotations": anns,
			"labels":      labels,
		},
	})
}

// Confirm uses a detached budget so a cancelled or timed-out persist ctx
// cannot force a revert after the write may already have committed.
const (
	confirmTrackingAttempts = 3
	confirmTrackingTimeout  = 5 * time.Second
	confirmTrackingBackoff  = 50 * time.Millisecond
	// safetyRevertTimeout is used with context.WithoutCancel so a spent
	// PrometheusTimeout cannot cancel rollback.
	safetyRevertTimeout = 5 * time.Second
)

// confirmTrackingAnnotations returns the live pod when a Clientset Get shows
// that intended tracking annotations from this persist attempt already landed.
// A nil pod and nil error means the write did not land after retries.
// Get errors are retried; the parent ctx is not used so a dead deadline
// cannot skip confirmation.
func (r *AttunePolicyReconciler) confirmTrackingAnnotations(
	ctx context.Context, namespace, name string, intended *corev1.Pod, container string,
) (*corev1.Pod, error) {
	logger := log.FromContext(ctx)
	confirmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), confirmTrackingTimeout)
	defer cancel()

	var lastErr error
	for attempt := 0; attempt < confirmTrackingAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-confirmCtx.Done():
				if lastErr != nil {
					return nil, lastErr
				}
				return nil, confirmCtx.Err()
			case <-time.After(confirmTrackingBackoff):
			}
		}
		got, err := r.Clientset.CoreV1().Pods(namespace).Get(confirmCtx, name, metav1.GetOptions{})
		if err != nil {
			lastErr = err
			logger.V(1).Info("Annotation persist confirm Get failed, retrying",
				"pod", name, "attempt", attempt+1, "maxAttempts", confirmTrackingAttempts, "error", err.Error())
			continue
		}
		if trackingAnnotationsApplied(got, intended, container) {
			return got, nil
		}
		// Object is visible but this persist's keys are not. Retry in case
		// the write is still in flight; lastErr stays nil so a clean miss
		// after retries means revert, not a Get error.
		lastErr = nil
		logger.V(1).Info("Annotation persist confirm Get missed this persist, retrying",
			"pod", name, "attempt", attempt+1, "maxAttempts", confirmTrackingAttempts)
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, nil
}

func trackingAnnotationsApplied(got, intended *corev1.Pod, container string) bool {
	if got == nil || intended == nil || got.Annotations == nil || intended.Annotations == nil {
		return false
	}
	keys := []string{
		annotationResizedAt,
		annotationResizedWorkload,
		annotationPolicy,
		annotationOriginalCPUPrefix + container,
		annotationOriginalMemoryPrefix + container,
		annotationOriginalRestartCountPrefix + container,
	}
	for _, k := range keys {
		if intended.Annotations[k] == "" || got.Annotations[k] != intended.Annotations[k] {
			return false
		}
	}
	if key, keyOK := oomBumpKey(container); keyOK {
		if want := intended.Annotations[key]; want != "" && got.Annotations[key] != want {
			return false
		}
	}
	if lim := intended.Annotations[annotationOriginalCPULimitPrefix+container]; lim != "" &&
		got.Annotations[annotationOriginalCPULimitPrefix+container] != lim {
		return false
	}
	if lim := intended.Annotations[annotationOriginalMemoryLimitPrefix+container]; lim != "" &&
		got.Annotations[annotationOriginalMemoryLimitPrefix+container] != lim {
		return false
	}
	if intended.Annotations[resize.AnnotationOriginalPodResources] != "" {
		for _, k := range []string{
			resize.AnnotationOriginalPodResources,
			resize.AnnotationOriginalPodCPURequest,
			resize.AnnotationOriginalPodMemoryRequest,
			resize.AnnotationOriginalPodCPULimit,
			resize.AnnotationOriginalPodMemoryLimit,
		} {
			if got.Annotations[k] != intended.Annotations[k] {
				return false
			}
		}
	}
	if !resizedContainersContains(got.Annotations[annotationResizedContainers], container) {
		return false
	}
	if got.Labels[labelTracked] != "true" {
		return false
	}
	return true
}

func resizedContainersContains(list, container string) bool {
	for _, name := range strings.Split(list, ",") {
		if strings.TrimSpace(name) == container {
			return true
		}
	}
	return false
}

// pinStaleOOMToLiveRequest keeps CPU request, CPU limit, and memory limit
// on the live container. A live memory request already at or above the
// recommendation is kept so the bump does not decrease it. A missing
// memory request counts as zero and can still be raised.
func pinStaleOOMToLiveRequest(pod *corev1.Pod, containerRec attunev1alpha1.ContainerRecommendation) attunev1alpha1.ContainerRecommendation {
	live := liveContainerCurrent(pod, containerRec)
	containerRec.Recommended.CPURequest = live.CPURequest.DeepCopy()
	containerRec.Recommended.CPULimit = live.CPULimit.DeepCopy()
	containerRec.Recommended.MemoryLimit = live.MemoryLimit.DeepCopy()
	var liveMem resource.Quantity
	if pod != nil {
		if c := findContainerByName(pod, containerRec.Name); c != nil && c.Resources.Requests != nil {
			if q, ok := c.Resources.Requests[corev1.ResourceMemory]; ok {
				liveMem = q
			}
		}
	}
	if liveMem.Cmp(containerRec.Recommended.MemoryRequest) >= 0 {
		containerRec.Recommended.MemoryRequest = liveMem.DeepCopy()
	}
	return containerRec
}

// liveContainerCurrent returns the live container's requests/limits when
// the named container exists on the pod. rec.Current is the workload
// template and is stale after an in-place resize. Undo annotations and
// quota deltas must use live values. Falls back to rec.Current when the
// pod is nil or the container is missing. Keys absent on the live
// container keep rec.Current (do not invent zero).
func liveContainerCurrent(pod *corev1.Pod, rec attunev1alpha1.ContainerRecommendation) attunev1alpha1.ResourceValues {
	if pod == nil {
		return rec.Current
	}
	c := findContainerByName(pod, rec.Name)
	if c == nil {
		return rec.Current
	}
	// Start from rec.Current so missing live keys (no limit) do not invent
	// zero and wipe the snapshot used for quota deltas and undo.
	cur := rec.Current
	if req, ok := c.Resources.Requests[corev1.ResourceCPU]; ok {
		cur.CPURequest = req.DeepCopy()
	}
	if req, ok := c.Resources.Requests[corev1.ResourceMemory]; ok {
		cur.MemoryRequest = req.DeepCopy()
	}
	if lim, ok := c.Resources.Limits[corev1.ResourceCPU]; ok {
		cur.CPULimit = lim.DeepCopy()
	}
	if lim, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
		cur.MemoryLimit = lim.DeepCopy()
	}
	return cur
}

// resourceRequirementsFromValues copies request/limit quantities into a
// ResourceRequirements. Zero limits are omitted so pods without limits
// stay limit-free.
func resourceRequirementsFromValues(v attunev1alpha1.ResourceValues) corev1.ResourceRequirements {
	req := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    v.CPURequest.DeepCopy(),
			corev1.ResourceMemory: v.MemoryRequest.DeepCopy(),
		},
	}
	if !v.CPULimit.IsZero() || !v.MemoryLimit.IsZero() {
		req.Limits = corev1.ResourceList{}
		if !v.CPULimit.IsZero() {
			req.Limits[corev1.ResourceCPU] = v.CPULimit.DeepCopy()
		}
		if !v.MemoryLimit.IsZero() {
			req.Limits[corev1.ResourceMemory] = v.MemoryLimit.DeepCopy()
		}
	}
	return req
}

// buildResizeTarget constructs the target ResourceRequirements from a container recommendation.
// Limits are included when non-zero: for RequestsOnly they equal the current limits (no-op),
// for RequestsAndLimits they are scaled proportionally. Pods that never had limits produce
// zero-valued limit fields, which are omitted to avoid Kubernetes rejecting the resize.
// Returns the target resources and the list of resource names that were clamped.
func buildResizeTarget(rec attunev1alpha1.ContainerRecommendation) (corev1.ResourceRequirements, []string) {
	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    rec.Recommended.CPURequest.DeepCopy(),
			corev1.ResourceMemory: rec.Recommended.MemoryRequest.DeepCopy(),
		},
	}
	if !rec.Recommended.CPULimit.IsZero() || !rec.Recommended.MemoryLimit.IsZero() {
		target.Limits = corev1.ResourceList{}
		if !rec.Recommended.CPULimit.IsZero() {
			target.Limits[corev1.ResourceCPU] = rec.Recommended.CPULimit.DeepCopy()
		}
		if !rec.Recommended.MemoryLimit.IsZero() {
			target.Limits[corev1.ResourceMemory] = rec.Recommended.MemoryLimit.DeepCopy()
		}
	}
	// Clamp requests to not exceed limits. When ControlledValues is
	// RequestsOnly, limits stay at current values and a growing request
	// can exceed them, causing the API server to reject the resize.
	clamped := resize.ClampRequestsToLimits(&target)
	return target, clamped
}

// canaryPromotionWait is how long a canary watch must run before promotion.
// Without an SLO querier the wait is the observation period. With a querier
// and at least one guardrail, it is the longer of that period and the longest
// evaluation window. A missing or non-positive window counts as 5m.
func canaryPromotionWait(policy *attunev1alpha1.AttunePolicy, period time.Duration, hasSLOQuerier bool) time.Duration {
	if !hasSLOQuerier || policy == nil || policy.Spec.UpdateStrategy == nil || len(policy.Spec.UpdateStrategy.SLOGuardrails) == 0 {
		return period
	}
	var longest time.Duration
	for _, guardrail := range policy.Spec.UpdateStrategy.SLOGuardrails {
		window := safety.DefaultSLOEvaluationWindow
		if guardrail.EvaluationWindow != nil && guardrail.EvaluationWindow.Duration > 0 {
			window = guardrail.EvaluationWindow.Duration
		}
		if window > longest {
			longest = window
		}
	}
	if longest > period {
		return longest
	}
	return period
}

// resolveCanaryPhase checks whether canary pods have passed the promotion
// wait without reverts. If so, it promotes to FullRollout and returns
// ModeAuto so selectPodsForResize resizes all pods.
//
// Observation starts after a successful in-place canary resize (see
// startCanaryWatch), not on the first executeResizes attempt. A premature
// StartTime from an earlier cycle is re-anchored to the first real success.
// A revert clears the clock so the next in-place success starts a new watch
// instead of freezing or promoting immediately. hasSLOQuerier is the collector
// type assert for this call. A field on the reconciler would race across policies.
func (r *AttunePolicyReconciler) resolveCanaryPhase(ctx context.Context, policy *attunev1alpha1.AttunePolicy, currentMode attunev1alpha1.UpdateType, hasSLOQuerier bool) attunev1alpha1.UpdateType {
	logger := log.FromContext(ctx)
	observationPeriod := getObservationPeriod(policy)
	promotionWait := canaryPromotionWait(policy, observationPeriod, hasSLOQuerier)

	cs := policy.Status.Canary

	// Spec changed since this canary cycle started: reset so the new
	// configuration is re-validated from scratch.
	if cs != nil && cs.ObservedGeneration != 0 && cs.ObservedGeneration != policy.Generation {
		logger.Info("Policy spec changed, resetting canary observation",
			"policy", policy.Name,
			"oldGeneration", cs.ObservedGeneration,
			"newGeneration", policy.Generation)
		policy.Status.Canary = nil
		cs = nil
	}

	// Phase: FullRollout already active from a prior reconcile.
	// If per-app rows exist, still resolve so a newly matched app can
	// start its own watch instead of inheriting fleet promote.
	if cs != nil && cs.Phase == attunev1alpha1.CanaryPhaseFullRollout && len(canaryWorkloadNames(policy)) == 0 {
		return attunev1alpha1.UpdateTypeAuto
	}

	if cs == nil || cs.Phase != attunev1alpha1.CanaryPhaseInProgress {
		return currentMode
	}

	named := canaryWorkloadNames(policy)
	if len(named) > 0 {
		for _, name := range named {
			r.resolveOneCanaryWorkload(policy, cs, name, observationPeriod, hasSLOQuerier)
		}
		cs.SyncRollupClock()
		cs.RollupPhase()
		if cs.Phase == attunev1alpha1.CanaryPhaseFullRollout {
			logger.Info("Canary observation passed for all apps, promoting to full rollout",
				"policy", policy.Name, "observationPeriod", observationPeriod, "promotionWait", promotionWait)
			return attunev1alpha1.UpdateTypeAuto
		}
		return currentMode
	}

	lastRevert := latestMatchingHistoryTime(policy.Status.ResizeHistory, func(h attunev1alpha1.ResizeHistoryEntry) bool {
		return h.Result == attunev1alpha1.ResizeResultReverted
	})
	firstSuccess := earliestSuccessfulInPlaceAfter(policy.Status.ResizeHistory, "", lastRevert)
	if firstSuccess == nil {
		// Production reverts flip the Success row in place and keep its
		// original timestamp, which is often not after StartTime. Reset
		// whenever there is no live in-place success after the last revert.
		if cs.StartTime != nil || len(cs.Pods) > 0 {
			logger.Info("Canary observation has no successful in-place resize yet, resetting watch",
				"policy", policy.Name, "observationPeriod", observationPeriod)
			cs.StartTime = nil
			cs.Pods = nil
		}
		return currentMode
	}

	if cs.StartTime == nil || cs.StartTime.Time.Before(firstSuccess.Time) {
		t := *firstSuccess
		cs.StartTime = &t
		logger.V(1).Info("Canary observation clock anchored to in-place resize",
			"policy", policy.Name, "startTime", cs.StartTime.Time)
	}

	if r.now().Sub(cs.StartTime.Time) < promotionWait {
		return currentMode
	}
	logger.Info("Canary observation passed, promoting to full rollout",
		"policy", policy.Name, "observationPeriod", observationPeriod, "promotionWait", promotionWait)
	cs.Phase = attunev1alpha1.CanaryPhaseFullRollout
	return attunev1alpha1.UpdateTypeAuto
}

// pruneStaleCanaryWorkloads removes per-app rows that can never promote:
// batch (Job/CronJob) and names that are not in the current workload list.
// Returns true when the table went from nonempty to empty.
func pruneStaleCanaryWorkloads(cs *attunev1alpha1.CanaryStatus, workloadMap map[string]client.Object) bool {
	if cs == nil || len(cs.Workloads) == 0 {
		return false
	}
	before := len(cs.Workloads)
	kept := make([]attunev1alpha1.CanaryWorkloadStatus, 0, len(cs.Workloads))
	for _, row := range cs.Workloads {
		obj := workloadMap[row.Workload]
		if obj == nil || isBatchWorkload(obj) {
			continue
		}
		kept = append(kept, row)
	}
	cs.Workloads = kept
	return before > 0 && len(kept) == 0
}

func canaryWorkloadNames(policy *attunev1alpha1.AttunePolicy) []string {
	seen := map[string]struct{}{}
	var names []string
	add := func(name string) {
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	if policy.Status.Canary != nil {
		for _, w := range policy.Status.Canary.Workloads {
			add(w.Workload)
		}
	}
	return names
}

func (r *AttunePolicyReconciler) resolveOneCanaryWorkload(
	policy *attunev1alpha1.AttunePolicy,
	cs *attunev1alpha1.CanaryStatus,
	workload string,
	observationPeriod time.Duration,
	hasSLOQuerier bool,
) {
	logger := log.FromContext(context.Background())
	promotionWait := canaryPromotionWait(policy, observationPeriod, hasSLOQuerier)
	ws := cs.UpsertWorkload(workload)
	if ws.Phase == attunev1alpha1.CanaryPhaseFullRollout {
		return
	}
	lastRevert := latestMatchingHistoryTime(policy.Status.ResizeHistory, func(h attunev1alpha1.ResizeHistoryEntry) bool {
		return h.Result == attunev1alpha1.ResizeResultReverted && h.Workload == workload
	})
	firstSuccess := earliestSuccessfulInPlaceAfter(policy.Status.ResizeHistory, workload, lastRevert)
	if firstSuccess == nil {
		if ws.StartTime != nil || len(ws.Pods) > 0 {
			logger.V(1).Info("Canary observation has no successful in-place resize yet, resetting watch",
				"policy", policy.Name, "workload", workload)
			ws.StartTime = nil
			ws.Pods = nil
		}
		return
	}
	// Do not adopt leftover Success rows from before this app's canary
	// watch started (prior Auto/OneShot history).
	if ws.StartTime == nil {
		return
	}
	if ws.StartTime.Time.Before(firstSuccess.Time) {
		t := *firstSuccess
		ws.StartTime = &t
	}
	if r.now().Sub(ws.StartTime.Time) < promotionWait {
		return
	}
	logger.Info("Canary observation passed for workload, promoting",
		"policy", policy.Name, "workload", workload, "observationPeriod", observationPeriod, "promotionWait", promotionWait)
	ws.Phase = attunev1alpha1.CanaryPhaseFullRollout
}

// startCanaryWatch records the first successful in-place canary resize as the
// observation start. It is a no-op when autoPromote is off or the cycle is
// already in FullRollout.
func (r *AttunePolicyReconciler) startCanaryWatch(policy *attunev1alpha1.AttunePolicy, podName, workload string) {
	if policy.Spec.UpdateStrategy.Type != attunev1alpha1.UpdateTypeCanary {
		return
	}
	if policy.Spec.UpdateStrategy.Canary == nil || !policy.Spec.UpdateStrategy.Canary.AutoPromote {
		return
	}
	if policy.Status.Canary.WorkloadPromoted(workload) {
		return
	}
	if policy.Status.Canary == nil {
		policy.Status.Canary = &attunev1alpha1.CanaryStatus{
			Phase:              attunev1alpha1.CanaryPhaseInProgress,
			ObservedGeneration: policy.Generation,
		}
	}
	now := metav1.NewTime(r.now())
	if policy.Status.Canary.StartTime == nil {
		policy.Status.Canary.StartTime = &now
		policy.Status.Canary.ObservedGeneration = policy.Generation
	}
	if podName != "" {
		policy.Status.Canary.Pods = appendUnique(policy.Status.Canary.Pods, podName)
	}
	if workload != "" {
		ws := policy.Status.Canary.UpsertWorkload(workload)
		if ws.StartTime == nil {
			ws.StartTime = &now
			ws.Phase = attunev1alpha1.CanaryPhaseInProgress
		}
		if podName != "" {
			ws.Pods = appendUnique(ws.Pods, podName)
		}
	}
}

func latestMatchingHistoryTime(
	history []attunev1alpha1.ResizeHistoryEntry,
	match func(attunev1alpha1.ResizeHistoryEntry) bool,
) *metav1.Time {
	var latest *metav1.Time
	for i := range history {
		h := history[i]
		if !match(h) {
			continue
		}
		if latest == nil || h.Timestamp.After(latest.Time) {
			t := h.Timestamp
			latest = &t
		}
	}
	return latest
}

func earliestSuccessfulInPlaceAfter(history []attunev1alpha1.ResizeHistoryEntry, workload string, after *metav1.Time) *metav1.Time {
	var earliest *metav1.Time
	for i := range history {
		h := history[i]
		if !isSuccessfulInPlaceHistory(h) {
			continue
		}
		if workload != "" && h.Workload != workload {
			continue
		}
		if after != nil && !h.Timestamp.After(after.Time) {
			continue
		}
		if earliest == nil || h.Timestamp.Before(earliest) {
			t := h.Timestamp
			earliest = &t
		}
	}
	return earliest
}

// resizePreChecks holds per-cycle cached data for shouldSkipResize,
// avoiding redundant API calls when checking many pods in the same namespace.
// nodeCache uses sync.Map for safe concurrent access when MaxConcurrentResizes > 1.
// neighborReq is the compact per-pod request total used for self-exclusion.
type neighborReq struct {
	ns, name           string
	cpu, mem           int64
	cpuUpper, memUpper int64
}

// nodeNeighborCache holds per-cycle neighbor request sums for one node.
// Full pod objects are not retained after the List is reduced.
// Upper totals are max(spec, status.allocatedResources) and are used only
// when a Deferred grow would be refused.
type nodeNeighborCache struct {
	totalCPU, totalMem           int64
	totalCPUUpper, totalMemUpper int64
	byUID                        map[types.UID]neighborReq
	byName                       map[string]neighborReq // namespace/name for empty-UID tests
	err                          error
}

type resizePreChecks struct {
	nodeCache   sync.Map // string -> *corev1.Node
	nodePods    sync.Map // string -> nodeNeighborCache
	limitRanges []corev1.LimitRange
	quotas      []corev1.ResourceQuota
	// quotaMu guards quotas. Pod goroutines share this snapshot.
	quotaMu           sync.Mutex
	limitRangeListErr error
	quotaListErr      error
	hpas              []autoscalingv2.HorizontalPodAutoscaler
	hpasKnown         bool
}

// buildResizePreChecks pre-fetches namespace-scoped LimitRanges and
// ResourceQuotas so that both executeResizes and applyStartupBoosts can
// share the data without duplicate API calls.
func (r *AttunePolicyReconciler) buildResizePreChecks(ctx context.Context, policy *attunev1alpha1.AttunePolicy) *resizePreChecks {
	logger := log.FromContext(ctx)
	checks := &resizePreChecks{}
	var limitRanges corev1.LimitRangeList
	if err := r.List(ctx, &limitRanges, client.InNamespace(policy.Namespace)); err != nil {
		logger.Info("Could not pre-fetch LimitRanges, quota pre-checks skipped", "error", err)
		checks.limitRangeListErr = err
	} else {
		checks.limitRanges = limitRanges.Items
	}
	var quotas corev1.ResourceQuotaList
	if err := r.List(ctx, &quotas, client.InNamespace(policy.Namespace)); err != nil {
		logger.Info("Could not pre-fetch ResourceQuotas, quota pre-checks skipped", "error", err)
		checks.quotaListErr = err
	} else {
		checks.quotas = quotas.Items
	}
	return checks
}

// targetLimitsMatchLive reports whether every resource in targetLimits is
// present on the live container at the same quantity. An empty target
// limits map always matches (request-only already-at-target). A missing
// live limit is not a match.
func targetLimitsMatchLive(live, target corev1.ResourceList) bool {
	for res, targetQty := range target {
		liveQty, ok := live[res]
		if !ok || !limitQuantityEqual(res, liveQty, targetQty) {
			return false
		}
	}
	return true
}

// limitQuantityEqual compares a limit exactly, except memory at whole-byte
// precision: Value() rounds up, so a fractional limit written by an earlier
// build equals its rounded-up byte and rounding alone resizes nothing.
func limitQuantityEqual(name corev1.ResourceName, a, b resource.Quantity) bool {
	if name == corev1.ResourceMemory {
		return a.Value() == b.Value()
	}
	return a.Cmp(b) == 0
}

// shouldSkipResize runs pre-checks and returns whether to skip the resize
// and an optional reason string. An empty reason with skip=true means the
// pod already matches the recommendation (no log needed).
func (r *AttunePolicyReconciler) shouldSkipResize(
	ctx context.Context,
	pod *corev1.Pod,
	containerRec attunev1alpha1.ContainerRecommendation,
	target corev1.ResourceRequirements,
	checks *resizePreChecks,
) (skip bool, reason string) {
	// Already at target (compare against clamped target, not raw recommendation,
	// so requests clamped to limits are correctly detected as no-ops).
	if c := findContainerByName(pod, containerRec.Name); c != nil {
		if containerMatchesAppliedTarget(c, target) {
			return true, ""
		}
	}

	// Node allocatable / pressure (use per-cycle cached node data when available).
	// Prefer the typed Clientset so we read live API status rather than a
	// potentially stale informer snapshot. Node conditions (MemoryPressure)
	// and allocatable can change between reconciles; acting on stale False
	// allows request increases under real pressure.
	if pod.Spec.NodeName != "" {
		var node *corev1.Node
		if checks != nil {
			if cached, ok := checks.nodeCache.Load(pod.Spec.NodeName); ok {
				node, _ = cached.(*corev1.Node)
			} else {
				node = r.getNodeForResize(ctx, pod.Spec.NodeName)
				if node != nil {
					checks.nodeCache.Store(pod.Spec.NodeName, node)
				}
			}
		} else {
			node = r.getNodeForResize(ctx, pod.Spec.NodeName)
		}
		if node != nil {
			// Skip request *increases* when the node is under pressure so we
			// do not worsen packing on a stressed node (#372).
			if reason := nodePressureBlocksIncrease(node, pod, containerRec.Name, target); reason != "" {
				return true, reason
			}
			if len(node.Status.Allocatable) > 0 {
				// The pod's effective request after this resize, as the
				// scheduler sizes it: regular init containers, pod-level
				// requests and overhead count, and the planned pod carries
				// the envelope PodResizer would raise.
				planned := resize.PlannedPod(pod, containerRec.Name, target, r.inPlacePodLevelResources())
				totalCPU, totalMem := resize.PodRequestTotals(planned)
				if totalCPU > node.Status.Allocatable.Cpu().MilliValue() ||
					totalMem > node.Status.Allocatable.Memory().Value() {
					return true, "total pod requests would exceed node allocatable"
				}
				// Neighbor request budget: skip *increases* that would not
				// fit after other pods already reserved allocatable.
				// Decreases stay allowed. A failed neighbor list is
				// fail-closed for increases (see nErr below).
				if holdSkip, holdReason := r.preemptionHoldSkip(ctx, pod, containerRec.Name, target, node, checks); holdSkip {
					return true, holdReason
				}
				if targetIncreasesRequests(pod, containerRec.Name, target) {
					var nCPU, nMem int64
					var nErr error
					if preemptionUpperBound(ctx, pod, node) {
						nCPU, nMem, nErr = r.neighborRequestUpperBound(ctx, pod, checks)
					} else {
						nCPU, nMem, nErr = r.neighborRequestTotals(ctx, pod, checks)
					}
					if nErr != nil {
						return true, "node neighbor list unavailable; skipping request increase"
					}
					allocCPU := node.Status.Allocatable.Cpu().MilliValue()
					allocMem := node.Status.Allocatable.Memory().Value()
					if totalCPU+nCPU > allocCPU || totalMem+nMem > allocMem {
						return true, "node free request budget exceeded by neighbors"
					}
				}
			}
		} else if targetIncreasesRequests(pod, containerRec.Name, target) {
			// Fail-closed for increases when node status is unavailable (#483).
			// Decreases still proceed (same philosophy as pressure gates).
			return true, "node status unavailable; skipping request increase"
		}
	}

	// Quota/LimitRange violation. Headroom is target minus live requests;
	// the template (rec.Current) is stale after an in-place resize.
	currentRes := resourceRequirementsFromValues(liveContainerCurrent(pod, containerRec))
	if checks != nil {
		checks.quotaMu.Lock()
		listUnavailable := targetIncreasesRequests(pod, containerRec.Name, target) &&
			(checks.quotaListErr != nil || checks.limitRangeListErr != nil)
		var quotaErr error
		if !listUnavailable {
			quotaErr = checkQuotaForPod(checks.limitRanges, checks.quotas, pod, containerRec.Name, r.inPlacePodLevelResources(), currentRes, target)
		}
		checks.quotaMu.Unlock()
		if listUnavailable {
			return true, "quota list unavailable; skipping request increase; check RBAC list/watch on resourcequotas and limitranges"
		}
		if quotaErr != nil {
			return true, "quota/limitrange violation: " + quotaErr.Error()
		}
	} else {
		if err := r.checkQuotaCompatibility(ctx, pod.Namespace, pod, containerRec.Name, currentRes, target); err != nil {
			return true, "quota/limitrange violation: " + err.Error()
		}
	}

	// QoS class change. Callers emit the user-visible event from the reason.
	// A Burstable or BestEffort change must not suggest RequestsAndLimits:
	// that is how those charts become the other class.
	from, to := resize.QoSClasses(pod, containerRec.Name, target, resize.QoSPlan{
		AllowInPlaceMemoryLimitDecrease: r.AllowInPlaceMemoryLimitDecrease,
		InPlacePodLevelResources:        r.inPlacePodLevelResources(),
	})
	if from != to {
		if from == corev1.PodQOSGuaranteed {
			return true, "would change QoS class from Guaranteed. Use controlledValues: RequestsAndLimits, or on K8s v1.33 set resizePolicy to RestartContainer for memory"
		}
		return true, "would change QoS class from " + string(from) + " to " + string(to)
	}

	return false, ""
}

func (r *AttunePolicyReconciler) inPlacePodLevelResources() bool {
	return r.Capabilities != nil && r.Capabilities.InPlacePodLevelResources
}

// patchOriginalPodEnvelope writes the pre-resize envelope snapshot when
// persist failed before writeResizeTracking. It reports true only when
// this call stored a snapshot and the observation window was not already
// open. A failed patch is logged and returns false. The next successful
// persist refreshes a leftover marker because resized-at is still absent.
func (r *AttunePolicyReconciler) patchOriginalPodEnvelope(ctx context.Context, pre *corev1.Pod) bool {
	if pre == nil || r.Clientset == nil || r.Client == nil {
		return false
	}
	logger := log.FromContext(ctx)
	live, err := r.Clientset.CoreV1().Pods(pre.Namespace).Get(ctx, pre.Name, metav1.GetOptions{})
	if err != nil {
		logger.Error(err, "Failed to read pod before envelope snapshot", "pod", pre.Name)
		return false
	}
	observationOpen := live.Annotations[annotationResizedAt] != ""
	sets, clears := resize.PodEnvelopePatch(pre, live.Annotations, r.inPlacePodLevelResources(), observationOpen)
	if len(sets) == 0 && len(clears) == 0 {
		return false
	}
	anns := map[string]any{}
	for k, v := range sets {
		anns[k] = v
	}
	for _, k := range clears {
		anns[k] = nil
	}
	if err := r.patchMergeAnnotations(ctx, pre, anns); err != nil {
		logger.Error(err, "Failed to patch original pod envelope", "pod", pre.Name)
		return false
	}
	return !observationOpen
}

// clearOriginalPodEnvelope drops a snapshot written only for a
// persist-failure revert that succeeded. Tracking was not kept.
func (r *AttunePolicyReconciler) clearOriginalPodEnvelope(ctx context.Context, pod *corev1.Pod) {
	if pod == nil || r.Client == nil {
		return
	}
	err := r.patchMergeAnnotations(ctx, pod, map[string]any{
		resize.AnnotationOriginalPodResources:     nil,
		resize.AnnotationOriginalPodCPURequest:    nil,
		resize.AnnotationOriginalPodMemoryRequest: nil,
		resize.AnnotationOriginalPodCPULimit:      nil,
		resize.AnnotationOriginalPodMemoryLimit:   nil,
	})
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to clear original pod envelope after persist-failure revert", "pod", pod.Name)
	}
}

func (r *AttunePolicyReconciler) evaluatePodEnvelope(
	policy *attunev1alpha1.AttunePolicy,
	pod *corev1.Pod,
	container string,
	target corev1.ResourceRequirements,
) resize.EnvelopeDecision {
	return resize.EvaluateEnvelope(resize.EnvelopeInput{
		Pod:             pod,
		Container:       container,
		Target:          target,
		InPlace:         r.inPlacePodLevelResources(),
		RequestsOnlyCPU: containerControlledRequestsOnly(policy, container, corev1.ResourceCPU),
		RequestsOnlyMem: containerControlledRequestsOnly(policy, container, corev1.ResourceMemory),
	})
}

// recordCapacitySkip increments capacity/pressure skip metrics when the skip
// reason matches node headroom or pressure gates (#445).
func recordCapacitySkip(policy *attunev1alpha1.AttunePolicy, reason string) {
	if policy == nil || reason == "" {
		return
	}
	switch {
	case strings.Contains(reason, "exceed node allocatable"):
		operatormetrics.CapacitySkipTotal.WithLabelValues(policy.Namespace, policy.Name, "allocatable").Inc()
	case strings.Contains(reason, "neighbors"), strings.Contains(reason, "free request budget"),
		strings.Contains(reason, "neighbor list unavailable"):
		operatormetrics.CapacitySkipTotal.WithLabelValues(policy.Namespace, policy.Name, "neighbors").Inc()
	case strings.Contains(reason, "MemoryPressure"),
		strings.Contains(reason, "DiskPressure"),
		strings.Contains(reason, "PIDPressure"),
		strings.Contains(reason, "node pressure"):
		operatormetrics.CapacitySkipTotal.WithLabelValues(policy.Namespace, policy.Name, "pressure").Inc()
	case strings.Contains(reason, "node status unavailable"),
		strings.Contains(reason, "pod status unavailable"):
		operatormetrics.CapacitySkipTotal.WithLabelValues(policy.Namespace, policy.Name, "unavailable").Inc()
	}
}

const nodeNeighborPageSize = int64(200)

// loadNodeNeighbors returns compact neighbor request totals for nodeName.
// The List is live (Clientset, not the informer cache) so --watch-namespaces
// cannot under-count neighbors in unwatched namespaces.
func (r *AttunePolicyReconciler) loadNodeNeighbors(ctx context.Context, nodeName string, checks *resizePreChecks) (nodeNeighborCache, error) {
	if nodeName == "" {
		return nodeNeighborCache{}, nil
	}
	if checks != nil {
		if v, ok := checks.nodePods.Load(nodeName); ok {
			if cached, ok := v.(nodeNeighborCache); ok {
				return cached, cached.err
			}
		}
	}
	v, _, _ := r.nodeNeighborFlight.Do(nodeName, func() (any, error) {
		return r.listNodeNeighbors(ctx, nodeName), nil
	})
	cached, _ := v.(nodeNeighborCache)
	if checks != nil {
		checks.nodePods.Store(nodeName, cached)
	}
	return cached, cached.err
}

func (r *AttunePolicyReconciler) listNodeNeighbors(ctx context.Context, nodeName string) nodeNeighborCache {
	if r.Clientset == nil {
		// Unit paths without a Clientset keep the this-pod check only.
		return nodeNeighborCache{}
	}
	out := nodeNeighborCache{
		byUID:  make(map[types.UID]neighborReq),
		byName: make(map[string]neighborReq),
	}
	continueToken := ""
	for {
		list, err := r.Clientset.CoreV1().Pods("").List(ctx, metav1.ListOptions{
			FieldSelector:   "spec.nodeName=" + nodeName,
			ResourceVersion: "0",
			Limit:           nodeNeighborPageSize,
			Continue:        continueToken,
		})
		if err != nil {
			out.err = err
			return out
		}
		for i := range list.Items {
			p := &list.Items[i]
			if p.Spec.NodeName != nodeName {
				continue
			}
			if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
				continue
			}
			// Effective request from the spec, the scheduler's formula.
			// Kubelet sizes a pod with a pending resize from its
			// allocated resources instead; spec-only is kept on purpose
			// (see resize.PodRequestTotals). The target pod's own entry
			// is computed here too, so exclude subtracts it exactly.
			req := neighborReq{ns: p.Namespace, name: p.Name}
			req.cpu, req.mem = resize.PodRequestTotals(p)
			req.cpuUpper, req.memUpper = resize.PodAllocatedRequestUpperBound(p)
			out.totalCPU += req.cpu
			out.totalMem += req.mem
			out.totalCPUUpper += req.cpuUpper
			out.totalMemUpper += req.memUpper
			if p.UID != "" {
				out.byUID[p.UID] = req
			}
			out.byName[p.Namespace+"/"+p.Name] = req
		}
		if list.Continue == "" {
			return out
		}
		continueToken = list.Continue
	}
}

func (c nodeNeighborCache) exclude(pod *corev1.Pod) (cpu, mem int64) {
	if pod.UID != "" {
		if e, ok := c.byUID[pod.UID]; ok {
			return c.totalCPU - e.cpu, c.totalMem - e.mem
		}
	}
	if e, ok := c.byName[pod.Namespace+"/"+pod.Name]; ok {
		return c.totalCPU - e.cpu, c.totalMem - e.mem
	}
	return c.totalCPU, c.totalMem
}

// neighborRequestTotals sums the effective requests (resize.PodRequestTotals)
// of other pods on the same node. The target pod is excluded. Empty nodeName returns zeros.
// A list error is returned so increases can fail closed.
func (r *AttunePolicyReconciler) neighborRequestTotals(ctx context.Context, pod *corev1.Pod, checks *resizePreChecks) (cpu, mem int64, err error) {
	if pod.Spec.NodeName == "" {
		return 0, 0, nil
	}
	cached, err := r.loadNodeNeighbors(ctx, pod.Spec.NodeName, checks)
	if err != nil {
		return 0, 0, err
	}
	cpu, mem = cached.exclude(pod)
	return cpu, mem, nil
}

// neighborRequestUpperBound is neighborRequestTotals using the allocated
// upper bound. PodRequestTotals stays spec-only for every other caller.
func (r *AttunePolicyReconciler) neighborRequestUpperBound(ctx context.Context, pod *corev1.Pod, checks *resizePreChecks) (cpu, mem int64, err error) {
	if pod.Spec.NodeName == "" {
		return 0, 0, nil
	}
	cached, err := r.loadNodeNeighbors(ctx, pod.Spec.NodeName, checks)
	if err != nil {
		return 0, 0, err
	}
	cpu, mem = cached.excludeUpper(pod)
	return cpu, mem, nil
}

func (c nodeNeighborCache) excludeUpper(pod *corev1.Pod) (cpu, mem int64) {
	if pod != nil && pod.UID != "" {
		if e, ok := c.byUID[pod.UID]; ok {
			return c.totalCPUUpper - e.cpuUpper, c.totalMemUpper - e.memUpper
		}
	}
	if pod != nil {
		if e, ok := c.byName[pod.Namespace+"/"+pod.Name]; ok {
			return c.totalCPUUpper - e.cpuUpper, c.totalMemUpper - e.memUpper
		}
	}
	return c.totalCPUUpper, c.totalMemUpper
}

// targetIncreasesRequests reports whether target raises CPU and/or memory
// requests for the named container relative to the live pod spec.
func targetIncreasesRequests(pod *corev1.Pod, containerName string, target corev1.ResourceRequirements) bool {
	c := findContainerByName(pod, containerName)
	if c == nil {
		return false
	}
	cpuInc := target.Requests.Cpu().MilliValue() > c.Resources.Requests.Cpu().MilliValue()
	memInc := target.Requests.Memory().Value() > c.Resources.Requests.Memory().Value()
	return cpuInc || memInc
}

// emitResizeUnchangedIfFilteredOrClamped emits ResizeUnchanged when a no-op
// is due to a change filter or a memory clamp/floor, not a true at-target.
func (r *AttunePolicyReconciler) emitResizeUnchangedIfFilteredOrClamped(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	pod *corev1.Pod,
	containerRec attunev1alpha1.ContainerRecommendation,
	target corev1.ResourceRequirements,
	preClamped corev1.ResourceRequirements,
) {
	logger := log.FromContext(ctx)
	cpuFiltered := containerRec.Explanation != nil && containerRec.Explanation.CPU != nil &&
		containerRec.Explanation.CPU.ChangeFilterApplied != ""
	memFiltered := containerRec.Explanation != nil && containerRec.Explanation.Memory != nil &&
		containerRec.Explanation.Memory.ChangeFilterApplied != ""
	cpuClamped := !preClamped.Requests.Cpu().Equal(*target.Requests.Cpu())
	memoryClamped := !preClamped.Requests.Memory().Equal(*target.Requests.Memory())
	if cpuFiltered || memFiltered || cpuClamped || memoryClamped {
		logger.Info("Resize unchanged: resources at target after filtering/clamping",
			"pod", pod.Name, "container", containerRec.Name,
			"cpuTarget", target.Requests.Cpu().String(),
			"memTarget", target.Requests.Memory().String(),
			"cpuChangeFilter", cpuFiltered,
			"memChangeFilter", memFiltered,
			"cpuClamped", cpuClamped,
			"memoryClamped", memoryClamped)
		r.emitEventOnce(policy, corev1.EventTypeNormal, "ResizeUnchanged", "resize",
			"Container %s in pod %s: resources unchanged after change filtering and/or request clamping (cpu=%s, mem=%s)",
			containerRec.Name, pod.Name, target.Requests.Cpu().String(), target.Requests.Memory().String())
		return
	}
	logger.V(1).Info("Skipping resize: already at target",
		"pod", pod.Name, "container", containerRec.Name,
		"cpuTarget", target.Requests.Cpu().String(),
		"memTarget", target.Requests.Memory().String())
}

// emitLiveResizeApply writes clamp/floor events and metrics from apply meta.
func (r *AttunePolicyReconciler) emitLiveResizeApply(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	pod *corev1.Pod,
	containerRec attunev1alpha1.ContainerRecommendation,
	meta liveResizeApplyMeta,
) {
	logger := log.FromContext(ctx)
	if meta.PlatformClamped {
		logger.Info("Memory limit decrease clamped by resize policy",
			"pod", pod.Name, "container", containerRec.Name,
			"requestedLimit", meta.RequestedMemLimit.String(),
			"clampedLimit", meta.ClampedMemLimit.String())
		r.emitEventOnce(policy, corev1.EventTypeWarning, "MemoryLimitClamped", "resize",
			"Container %s in pod %s: memory limit decrease blocked (NotRequired resize policy); limit preserved at %s",
			containerRec.Name, pod.Name, meta.ClampedMemLimit.String())
		operatormetrics.MemoryLimitDecreaseTotal.WithLabelValues(
			policy.Namespace, policy.Name, "clamped_platform").Inc()
		if meta.GuaranteedRequestRaised {
			logger.Info("Memory request raised to match clamped limit for Guaranteed QoS",
				"pod", pod.Name, "container", containerRec.Name,
				"request", meta.ClampedMemLimit.String())
		}
	}
	if meta.FloorApplied {
		logger.Info("Memory limit decrease floored above recent usage",
			"pod", pod.Name, "container", containerRec.Name,
			"requestedLimit", meta.FloorFromLimit.String(),
			"usage", meta.FloorUsage.String(),
			"marginPercent", meta.FloorMargin,
			"flooredLimit", meta.FloorToLimit.String())
		r.emitEventOnce(policy, corev1.EventTypeWarning, "MemoryLimitUsageFloor", "resize",
			"Container %s in pod %s: memory limit decrease raised from %s to %s (usage %s + %.0f%% margin)",
			containerRec.Name, pod.Name, meta.FloorFromLimit.String(), meta.FloorToLimit.String(),
			meta.FloorUsage.String(), meta.FloorMargin)
		if meta.FloorEqualsCurrent {
			operatormetrics.MemoryLimitDecreaseTotal.WithLabelValues(
				policy.Namespace, policy.Name, "skipped_unsafe").Inc()
		} else {
			operatormetrics.MemoryLimitDecreaseTotal.WithLabelValues(
				policy.Namespace, policy.Name, "clamped_usage").Inc()
		}
	}
}

// recentMemoryUsage returns the raw usage percentile from the recommendation
// explanation when available.
func recentMemoryUsage(containerRec attunev1alpha1.ContainerRecommendation) (resource.Quantity, bool) {
	if containerRec.Explanation == nil || containerRec.Explanation.Memory == nil {
		return resource.Quantity{}, false
	}
	u := containerRec.Explanation.Memory.RawPercentile
	if u.IsZero() || u.Sign() <= 0 {
		return resource.Quantity{}, false
	}
	return u, true
}

// fetchLivePodForResize returns the named pod from the typed Clientset.
// Get errors are returned so callers can fail-closed and skip apply.
// When Clientset is unset, listed is returned with a nil error.
func (r *AttunePolicyReconciler) fetchLivePodForResize(ctx context.Context, listed *corev1.Pod) (*corev1.Pod, error) {
	if r.Clientset == nil || listed == nil {
		return listed, nil
	}
	fresh, err := r.Clientset.CoreV1().Pods(listed.Namespace).Get(ctx, listed.Name, metav1.GetOptions{})
	if err != nil {
		return listed, err
	}
	return fresh, nil
}

// getNodeForResize returns the named node for capacity/pressure checks.
// Prefer Clientset (live apiserver) when configured; fall back to the
// controller-runtime client (informer cache). Returns nil on error.
func (r *AttunePolicyReconciler) getNodeForResize(ctx context.Context, nodeName string) *corev1.Node {
	if r.Clientset != nil {
		n, err := r.Clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		if err == nil {
			return n
		}
	}
	if r.Client != nil {
		var n corev1.Node
		if err := r.Get(ctx, types.NamespacedName{Name: nodeName}, &n); err == nil {
			return &n
		}
	}
	return nil
}

// nodePressureBlocksIncrease returns a skip reason when the node is under
// MemoryPressure, DiskPressure, or PIDPressure and the target would increase
// requests for the named container. Decreases remain allowed.
func nodePressureBlocksIncrease(node *corev1.Node, pod *corev1.Pod, containerName string, target corev1.ResourceRequirements) string {
	if node == nil {
		return ""
	}
	c := findContainerByName(pod, containerName)
	if c == nil {
		return ""
	}
	cpuInc := target.Requests.Cpu().MilliValue() > c.Resources.Requests.Cpu().MilliValue()
	memInc := target.Requests.Memory().Value() > c.Resources.Requests.Memory().Value()
	if !cpuInc && !memInc {
		return ""
	}
	for _, cond := range node.Status.Conditions {
		if cond.Status != corev1.ConditionTrue {
			continue
		}
		switch cond.Type {
		case corev1.NodeMemoryPressure:
			if memInc {
				return "node has MemoryPressure; skipping memory request increase (CPU increases and all decreases still apply; retry when the node condition clears)"
			}
		case corev1.NodeDiskPressure:
			return "node has DiskPressure; skipping resource request increase (every increase is blocked; all decreases still apply; retry when the node condition clears)"
		case corev1.NodePIDPressure:
			return "node has PIDPressure; skipping resource request increase (every increase is blocked; all decreases still apply; retry when the node condition clears)"
		}
	}
	return ""
}

// nodeConditionStatus returns the Status string for condType on node, or
// "absent" / "unknown" when the condition or node is missing.
func nodeConditionStatus(node *corev1.Node, condType corev1.NodeConditionType) string {
	if node == nil {
		return "unknown"
	}
	for _, c := range node.Status.Conditions {
		if c.Type == condType {
			if c.Status == "" {
				return "empty"
			}
			return string(c.Status)
		}
	}
	return "absent"
}
