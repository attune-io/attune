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
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
	"github.com/attune-io/attune/internal/operatormetrics"
	"github.com/attune-io/attune/internal/resize"
)

// startupBoostBlocksCPUDecrease is true when the pod still has an in-window
// CREATE or /resize boost annotation and target CPU is below live CPU.
// Without this, executeResizes shrinks CREATE-boosted pods back to the rec
// on the next reconcile.
func startupBoostBlocksCPUDecrease(
	policy *attunev1alpha1.AttunePolicy,
	pod *corev1.Pod,
	containerName string,
	target corev1.ResourceRequirements,
	now time.Time,
) string {
	if policy == nil || pod == nil || policy.Spec.CPU.StartupBoost == nil {
		return ""
	}
	boostAtStr := ""
	if pod.Annotations != nil {
		boostAtStr = pod.Annotations[annotationStartupBoostAt]
	}
	if boostAtStr == "" {
		return ""
	}
	boostAt, err := time.Parse(time.RFC3339, boostAtStr)
	if err != nil {
		return ""
	}
	dur := policy.Spec.CPU.StartupBoost.Duration.Duration
	if dur <= 0 {
		return ""
	}
	if dur > time.Hour {
		dur = time.Hour
	}
	if !now.Before(boostAt.Add(dur)) {
		return ""
	}
	c := findContainerByName(pod, containerName)
	if c == nil {
		return ""
	}
	if target.Requests.Cpu().MilliValue() < c.Resources.Requests.Cpu().MilliValue() {
		return "startup boost window"
	}
	return ""
}

type startupBoostExpiryOnlyKey struct{}

func contextWithStartupBoostExpiryOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, startupBoostExpiryOnlyKey{}, true)
}

func startupBoostExpiryOnly(ctx context.Context) bool {
	only, _ := ctx.Value(startupBoostExpiryOnlyKey{}).(bool)
	return only
}

// applyStartupBoosts checks for recently created pods that need a temporary
// CPU boost. Pods within the boost duration that don't have the boost annotation
// get inflated CPU; pods with an expired boost get reduced to steady-state.
func (r *AttunePolicyReconciler) applyStartupBoosts(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	podsByWorkload map[string][]corev1.Pod,
	recommendations []attunev1alpha1.WorkloadRecommendation,
	resizer *resize.PodResizer,
	checks *resizePreChecks,
) {
	boostConfig := policy.Spec.CPU.StartupBoost
	if boostConfig == nil || r.Clientset == nil {
		return
	}
	logger := log.FromContext(ctx)
	multiplier, err := strconv.ParseFloat(boostConfig.Multiplier, 64)
	if err != nil || math.IsNaN(multiplier) || math.IsInf(multiplier, 0) || multiplier <= 1 {
		logger.V(1).Info("Startup boost multiplier invalid or <= 1, skipping boost",
			"multiplier", boostConfig.Multiplier, "parseError", err)
		return
	}
	boostDuration := boostConfig.Duration.Duration
	// Defense-in-depth: clamp to 1h even if the webhook was bypassed.
	if boostDuration > time.Hour {
		boostDuration = time.Hour
	}
	now := r.now()
	hpas, err := listNamespaceHPAs(ctx, r.Client, policy.Namespace)
	if err != nil {
		logger.Error(err, "Failed to list HPAs; skipping startup boost")
		return
	}

	for _, rec := range recommendations {
		// Stale recs stay in the slice after Prometheus gaps; do not
		// boost from last-known CPU the way resize already skips.
		if rec.Stale {
			logger.V(1).Info("Skipping startup boost for workload with stale recommendation",
				"workload", rec.Workload)
			continue
		}
		// Batch workloads are recommend-only; executeResizes already
		// skips them. Recs still exist, so skip here too.
		if rec.Kind == "Job" || rec.Kind == "CronJob" {
			logger.V(1).Info("Skipping startup boost for batch workload",
				"workload", rec.Workload, "kind", rec.Kind)
			continue
		}
		if r.Client != nil {
			// Get errors cannot classify idle; keep boosting (same as
			// tests and persist, which use already-listed objects).
			if obj, err := r.getWorkloadByName(ctx, policy.Namespace, rec.Kind, rec.Workload); err == nil &&
				classifyObjectScale(obj, hpas).idle() {
				logger.V(1).Info("Skipping startup boost for idle workload",
					"workload", rec.Workload)
				continue
			}
		}
		pods := podsByWorkload[rec.Workload]
		// Request plus dest: dest-cap uses rec dest when limits are controlled.
		recMap := make(map[string]startupBoostCPU, len(rec.Containers))
		for _, c := range rec.Containers {
			recMap[c.Name] = startupBoostCPU{
				request:     c.Recommended.CPURequest,
				dest:        c.Recommended.CPULimit,
				memoryLimit: c.Recommended.MemoryLimit,
			}
		}

		for i := range pods {
			pod := &pods[i]
			if pod.Status.Phase != corev1.PodRunning {
				continue
			}
			if policy.Spec.UpdateStrategy != nil &&
				policy.Spec.UpdateStrategy.Type == attunev1alpha1.UpdateTypeCanary &&
				!policy.Status.Canary.AllowsStartupBoost(rec.Workload, pod.Name) {
				continue
			}

			boostAtStr := pod.Annotations[annotationStartupBoostAt]
			podAge := now.Sub(pod.CreationTimestamp.Time)
			// podsByWorkload is listed before executeResizes. That resize
			// can already have lowered CPU below the boost target, or
			// changed the memory request, while this object still has the
			// earlier spec. Decide from the live pod. A Get error keeps
			// the listed object.
			if boostAtStr != "" || podAge < boostDuration {
				fresh, err := r.fetchLivePodForResize(ctx, pod)
				if err != nil {
					logger.Info("Startup boost live pod read failed; using the listed pod",
						"pod", pod.Name, "namespace", pod.Namespace, "error", err.Error())
				} else if fresh != nil {
					pods[i] = *fresh
					pod = &pods[i]
					if pod.Status.Phase != corev1.PodRunning {
						continue
					}
					boostAtStr = pod.Annotations[annotationStartupBoostAt]
					podAge = now.Sub(pod.CreationTimestamp.Time)
				}
			}

			keepStamp := false
			applyNow := boostAtStr == "" && podAge < boostDuration
			var boostAt time.Time
			var boostAtOK bool
			if boostAtStr != "" {
				var parseErr error
				boostAt, parseErr = time.Parse(time.RFC3339, boostAtStr)
				if parseErr != nil {
					logger.Error(parseErr, "Malformed startup boost annotation, clearing stamp",
						"pod", pod.Name, "value", boostAtStr)
					if clearErr := r.clearStartupBoostStamp(ctx, pod); clearErr != nil {
						logger.Error(clearErr, "Failed to clear malformed startup boost annotation",
							"pod", pod.Name)
					}
					continue
				}
				boostAtOK = true
				// A partial list means an earlier pass stopped early.
				// Keep boosting names that are still missing until the
				// original stamp expires. Legacy stamps have no list.
				if _, hasList := pod.Annotations[annotationStartupBoostContainers]; hasList && now.Before(boostAt.Add(boostDuration)) {
					applyNow = true
					keepStamp = true
				}
			}
			// A rejected metrics source still expires a boost that already
			// landed. It must not raise a new pod from a stored recommendation.
			if startupBoostExpiryOnly(ctx) {
				applyNow = false
			}

			if applyNow {
				// New pod within boost window: apply boosted CPU.
				// Persist the boost timestamp when we resized or when
				// current CPU is already at the target. Without this,
				// a persist miss after a successful resize leaves the
				// next reconcile with current >= boosted, no persist
				// retry, and expiry never runs.
				persistAnnotation := false
				var boostedContainers []string
				alreadyListed := ""
				if keepStamp {
					alreadyListed = pod.Annotations[annotationStartupBoostContainers]
					for _, part := range strings.Split(alreadyListed, ",") {
						part = strings.TrimSpace(part)
						if part != "" {
							boostedContainers = append(boostedContainers, part)
						}
					}
				}
				stopResizing := false
				for _, c := range append(nativeSidecars(pod.Spec.InitContainers), pod.Spec.Containers...) {
					recCPU, ok := recMap[c.Name]
					if !ok {
						continue
					}
					if alreadyListed != "" && startupBoostContainerListed(alreadyListed, c.Name) {
						continue
					}
					if stopResizing {
						// The live read failed. Requests for containers
						// we have not resized are still the ones in hand.
						effCPU, _ := attunev1alpha1.EffectiveContainerResources(policy, c.Name)
						target, _ := startupBoostCPUTarget(effCPU, c, recCPU, multiplier)
						if c.Resources.Requests.Cpu().Cmp(target) == 0 {
							persistAnnotation = true
							boostedContainers = append(boostedContainers, c.Name)
						}
						continue
					}
					effCPU, effMem := attunev1alpha1.EffectiveContainerResources(policy, c.Name)
					boostedCPU, raiseDest := startupBoostCPUTarget(effCPU, c, recCPU, multiplier)
					// RequestsAndLimits raises dest with the boosted request
					// so Guaranteed (request==dest at rec dest) still gets
					// headroom. RequestsOnly dest-caps leftover dest.
					boostDest := boostedCPU.DeepCopy()
					if raiseDest && boostDest.Cmp(recCPU.dest) < 0 {
						boostDest = recCPU.dest.DeepCopy()
					}
					if c.Resources.Requests.Cpu().Cmp(boostedCPU) > 0 {
						// Already above the boost target. This container was
						// not boosted, so it must not stamp the pod by itself.
						continue
					}
					if c.Resources.Requests.Cpu().Cmp(boostedCPU) == 0 {
						// Exact match: persist so a missed stamp after a
						// successful boost resize can still expire.
						persistAnnotation = true
						boostedContainers = append(boostedContainers, c.Name)
						continue
					}
					// Safety check: verify the boosted target does not violate
					// node allocatable, ResourceQuota, LimitRange, or QoS class.
					boostRec := attunev1alpha1.ContainerRecommendation{
						Name: c.Name,
						Current: attunev1alpha1.ResourceValues{
							CPURequest:    c.Resources.Requests.Cpu().DeepCopy(),
							MemoryRequest: c.Resources.Requests.Memory().DeepCopy(),
						},
						Recommended: attunev1alpha1.ResourceValues{
							CPURequest:    boostedCPU.DeepCopy(),
							MemoryRequest: c.Resources.Requests.Memory().DeepCopy(),
						},
					}
					boostTarget := corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    boostedCPU,
							corev1.ResourceMemory: c.Resources.Requests.Memory().DeepCopy(),
						},
					}
					if raiseDest {
						boostRec.Recommended.CPULimit = boostDest.DeepCopy()
						boostTarget.Limits = corev1.ResourceList{
							corev1.ResourceCPU: boostDest.DeepCopy(),
						}
						// PreservesQoS on Guaranteed needs a memory limit on
						// this hand-built target. A failed live read can
						// still be the pre-resize limit. RequestsAndLimits
						// uses the recommendation limit.
						if memLim, ok := boostMemoryLimit(effMem.ControlledValues, c.Resources.Limits, recCPU.memoryLimit); ok {
							boostRec.Recommended.MemoryLimit = memLim.DeepCopy()
							boostTarget.Limits[corev1.ResourceMemory] = memLim.DeepCopy()
						}
					}
					if dec := r.evaluatePodEnvelope(policy, pod, c.Name, boostTarget); dec.Skip {
						logger.Info("Skipping startup boost: "+resize.EnvelopeSkipMessage,
							"pod", pod.Name, "container", c.Name,
							"boostedCPU", boostedCPU.String())
						continue
					}
					if skip, reason := r.shouldSkipResize(ctx, pod, boostRec, boostTarget, checks); skip {
						if reason == "" {
							reason = "already at target"
						}
						logger.Info("Skipping startup boost: "+reason,
							"pod", pod.Name, "container", c.Name,
							"boostedCPU", boostedCPU.String())
						continue
					}
					quotaCurrent := resourceRequirementsFromValues(liveContainerCurrent(pod, boostRec))
					inPlace := r.inPlacePodLevelResources()
					chargeCPU, chargeMem, chargeCPULim, chargeMemLim, scopePod := podQuotaCharge(pod, c.Name, inPlace, quotaCurrent, boostTarget)
					if err := tryReserveQuotaForPod(checks, pod, c.Name, inPlace, quotaCurrent, boostTarget); err != nil {
						logger.Info("Skipping startup boost: quota/limitrange violation: "+err.Error(),
							"pod", pod.Name, "container", c.Name,
							"boostedCPU", boostedCPU.String())
						continue
					}
					cpuIncrease, memIncrease := budgetIncrease(pod, c.Name, boostTarget)
					rateBucket := r.sharedIncreaseRateBucket(policy)
					cpuCap, memCap := increaseTotals(policy)
					if budgetBlockPermanent(cpuIncrease, memIncrease, cpuCap, memCap, rateBucket) ||
						(rateBucket != nil && !rateBucket.tryDraw(cpuIncrease, memIncrease, r.now())) {
						r.recordBudgetBlock(logger, policy, pod.Name, c.Name, cpuIncrease, memIncrease, cpuCap, memCap, rateBucket)
						continue
					}
					refreshed, err := r.boostResizeAndRefetch(ctx, resizer, pod, c.Name, boostTarget)
					if err != nil {
						// A non-nil pod means ResizePod rejected the write.
						// A nil pod means the write landed and the re-fetch failed.
						if refreshed != nil {
							refundQuotaCharged(checks, scopePod, chargeCPU, chargeMem, chargeCPULim, chargeMemLim)
							if rateBucket != nil {
								rateBucket.refund(cpuIncrease, memIncrease)
							}
						}
						operatormetrics.StartupBoostTotal.WithLabelValues(pod.Namespace, rec.Workload, "failed").Inc()
						logger.Error(err, "Failed to apply startup CPU boost",
							"pod", pod.Name, "container", c.Name,
							"boostedCPU", boostedCPU.String(),
							"currentCPU", c.Resources.Requests.Cpu().String())
						if refreshed == nil {
							// ResizePod stored the request. The follow-up
							// read failed. Expiry still has to undo it.
							persistAnnotation = true
							boostedContainers = append(boostedContainers, c.Name)
							fresh, getErr := r.Clientset.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
							if getErr != nil {
								stopResizing = true
								continue
							}
							*pod = *fresh
							continue
						}
						continue
					}
					persistAnnotation = true
					boostedContainers = append(boostedContainers, c.Name)
					operatormetrics.StartupBoostTotal.WithLabelValues(pod.Namespace, rec.Workload, "applied").Inc()
					logger.Info("Applied startup CPU boost",
						"pod", pod.Name, "container", c.Name,
						"boostedCPU", boostedCPU.String(), "steadyState", recCPU.request.String())
					*pod = *refreshed
				}
				// Persist when a resize succeeded or the pod is already
				// at the boosted target inside the window. A top-up
				// keeps the original stamp time.
				if persistAnnotation {
					newList := formatStartupBoostContainers(boostedContainers)
					if !keepStamp || newList != alreadyListed {
						// A full pod Update conflicts with kubelet status writes
						// and can leave the stamp unset, so the boost never expires.
						stamp := now.UTC().Format(time.RFC3339)
						if keepStamp {
							stamp = boostAtStr
						}
						if err := r.persistStartupBoostStamp(ctx, pod, stamp, policy.Name, newList, keepStamp); err != nil {
							logger.Error(err, "Failed to persist startup boost annotation", "pod", pod.Name)
						}
					}
				}
			} else if boostAtOK && now.Sub(boostAt) >= boostDuration {
				// Boost expired: resize back to steady-state.
				// Read the list once. A later refetch must not widen
				// expiry to containers that were not boosted.
				boostContainers, hasBoostList := pod.Annotations[annotationStartupBoostContainers]
				var boostReduceFailed bool
				for _, c := range append(nativeSidecars(pod.Spec.InitContainers), pod.Spec.Containers...) {
					recCPU, ok := recMap[c.Name]
					if !ok {
						continue
					}
					if hasBoostList && !startupBoostContainerListed(boostContainers, c.Name) {
						// Named at stamp time. A sibling that was not
						// boosted must not be shrunk here, and that skip
						// is not a failed reduction.
						continue
					}
					effCPU, effMem := attunev1alpha1.EffectiveContainerResources(policy, c.Name)
					// Pre-check: verify the steady-state target doesn't
					// violate LimitRange or quota constraints.
					expireRec := attunev1alpha1.ContainerRecommendation{
						Name: c.Name,
						Current: attunev1alpha1.ResourceValues{
							CPURequest:    c.Resources.Requests.Cpu().DeepCopy(),
							MemoryRequest: c.Resources.Requests.Memory().DeepCopy(),
						},
						Recommended: attunev1alpha1.ResourceValues{
							CPURequest:    recCPU.request.DeepCopy(),
							MemoryRequest: c.Resources.Requests.Memory().DeepCopy(),
						},
					}
					expireTarget := corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    recCPU.request.DeepCopy(),
							corev1.ResourceMemory: c.Resources.Requests.Memory().DeepCopy(),
						},
					}
					if effCPU.ControlledValues != nil &&
						*effCPU.ControlledValues == attunev1alpha1.ControlledRequestsAndLimits &&
						!recCPU.dest.IsZero() {
						expireRec.Recommended.CPULimit = recCPU.dest.DeepCopy()
						expireTarget.Limits = corev1.ResourceList{
							corev1.ResourceCPU: recCPU.dest.DeepCopy(),
						}
						if memLim, ok := boostMemoryLimit(effMem.ControlledValues, c.Resources.Limits, recCPU.memoryLimit); ok {
							expireRec.Recommended.MemoryLimit = memLim.DeepCopy()
							expireTarget.Limits[corev1.ResourceMemory] = memLim.DeepCopy()
						}
					}
					if dec := r.evaluatePodEnvelope(policy, pod, c.Name, expireTarget); dec.Skip {
						logger.Info("Skipping boost expiry reduction: "+resize.EnvelopeSkipMessage,
							"pod", pod.Name, "container", c.Name,
							"targetCPU", recCPU.request.String())
						boostReduceFailed = true
						continue
					}
					if skip, reason := r.shouldSkipResize(ctx, pod, expireRec, expireTarget, checks); skip {
						blocking := reason != ""
						if reason == "" {
							reason = "already at target"
						}
						logger.Info("Skipping boost expiry reduction: "+reason,
							"pod", pod.Name, "container", c.Name,
							"targetCPU", recCPU.request.String())
						if blocking {
							boostReduceFailed = true
						}
						continue
					}
					quotaCurrent := resourceRequirementsFromValues(liveContainerCurrent(pod, expireRec))
					inPlace := r.inPlacePodLevelResources()
					chargeCPU, chargeMem, chargeCPULim, chargeMemLim, scopePod := podQuotaCharge(pod, c.Name, inPlace, quotaCurrent, expireTarget)
					if err := tryReserveQuotaForPod(checks, pod, c.Name, inPlace, quotaCurrent, expireTarget); err != nil {
						logger.Info("Skipping boost expiry reduction: quota/limitrange violation: "+err.Error(),
							"pod", pod.Name, "container", c.Name,
							"targetCPU", recCPU.request.String())
						boostReduceFailed = true
						continue
					}
					refreshed, err := r.boostResizeAndRefetch(ctx, resizer, pod, c.Name, expireTarget)
					if err != nil {
						if refreshed != nil {
							refundQuotaCharged(checks, scopePod, chargeCPU, chargeMem, chargeCPULim, chargeMemLim)
						}
						operatormetrics.StartupBoostTotal.WithLabelValues(pod.Namespace, rec.Workload, "failed").Inc()
						logger.Error(err, "Failed to reduce startup boost",
							"pod", pod.Name, "container", c.Name,
							"targetCPU", recCPU.request.String(),
							"currentCPU", c.Resources.Requests.Cpu().String())
						boostReduceFailed = true
						if refreshed == nil {
							break // re-fetch failed
						}
						continue
					}
					operatormetrics.StartupBoostTotal.WithLabelValues(pod.Namespace, rec.Workload, "expired").Inc()
					logger.Info("Startup boost expired, reduced to steady-state",
						"pod", pod.Name, "container", c.Name, "cpu", recCPU.request.String())
					*pod = *refreshed
				}
				// Only remove the boost annotation if all containers were
				// successfully reduced. If any failed, keep the annotation
				// so the next reconciliation retries. Without this guard, a
				// transient failure would leave the pod permanently at
				// boosted CPU with no future expiry attempt.
				// Skip the clear when nothing changed (all containers
				// skipped or already at target) to avoid API churn.
				if boostReduceFailed {
					continue
				}
				if err := r.clearStartupBoostStamp(ctx, pod); err != nil {
					logger.Error(err, "Failed to clear startup boost annotation", "pod", pod.Name)
				}
			}
		}
	}
}

// startupBoostCPU is the steady recommendation used while a boost window
// is open. memoryLimit is already scaled when memory is RequestsAndLimits.
type startupBoostCPU struct {
	request     resource.Quantity
	dest        resource.Quantity
	memoryLimit resource.Quantity
}

// startupBoostCPUTarget is the CPU request apply would write.
// MaxAllowed always caps it. A RequestsOnly CPU limit caps it too.
// RequestsAndLimits does not cap the request by the live limit; raiseDest
// tells the caller to raise the limit with the request instead.
func startupBoostCPUTarget(effCPU attunev1alpha1.ResourceConfig, c corev1.Container, rec startupBoostCPU, multiplier float64) (resource.Quantity, bool) {
	boostedMillis := int64(float64(rec.request.MilliValue()) * multiplier)
	boostedCPU := *resource.NewMilliQuantity(boostedMillis, resource.DecimalSI)
	if effCPU.MaxAllowed != nil && boostedCPU.Cmp(*effCPU.MaxAllowed) > 0 {
		boostedCPU = effCPU.MaxAllowed.DeepCopy()
	}
	raiseDest := effCPU.ControlledValues != nil &&
		*effCPU.ControlledValues == attunev1alpha1.ControlledRequestsAndLimits &&
		!rec.dest.IsZero()
	if !raiseDest {
		if cpuLim, hasLim := c.Resources.Limits[corev1.ResourceCPU]; hasLim && boostedCPU.Cmp(cpuLim) > 0 {
			boostedCPU = cpuLim.DeepCopy()
		}
	}
	return boostedCPU, raiseDest
}

// formatStartupBoostContainers is the stamp value expiry reads back.
// Names are sorted so a retry writes the same annotation.
func formatStartupBoostContainers(names []string) string {
	if len(names) == 0 {
		return ""
	}
	sorted := append([]string(nil), names...)
	sort.Strings(sorted)
	return strings.Join(sorted, ",")
}

// startupBoostContainerListed reports whether name was on the stamp.
// Container names cannot contain a comma.
func startupBoostContainerListed(raw, name string) bool {
	for _, part := range strings.Split(raw, ",") {
		if strings.TrimSpace(part) == name {
			return true
		}
	}
	return false
}

// boostMemoryLimit chooses the memory limit copied onto a boost or expiry
// target. A failed live read can still see the pre-resize limit. Use the
// recommendation when memory is RequestsAndLimits and that limit is already
// set. Otherwise keep the container limit so the QoS check still sees one.
func boostMemoryLimit(memoryCV *string, live corev1.ResourceList, recommended resource.Quantity) (resource.Quantity, bool) {
	if memoryCV != nil && *memoryCV == attunev1alpha1.ControlledRequestsAndLimits && !recommended.IsZero() {
		return recommended.DeepCopy(), true
	}
	if memLim, ok := live[corev1.ResourceMemory]; ok {
		return memLim.DeepCopy(), true
	}
	return resource.Quantity{}, false
}

// persistStartupBoostStamp records the boost window with a metadata merge
// patch. The patch has no resourceVersion, so a kubelet status write does
// not drop the stamp. The local pod is updated only after the patch lands.
func (r *AttunePolicyReconciler) persistStartupBoostStamp(ctx context.Context, pod *corev1.Pod, stamp, policyName, containers string, keepStamp bool) error {
	annotations := map[string]any{
		annotationPolicy: policyName,
	}
	if !keepStamp {
		annotations[annotationStartupBoostAt] = stamp
	}
	if containers != "" {
		annotations[annotationStartupBoostContainers] = containers
	}
	payload := map[string]any{
		"metadata": map[string]any{
			"annotations": annotations,
			"labels": map[string]any{
				labelTracked: "true",
			},
		},
	}
	if err := r.patchPodMerge(ctx, pod, payload); err != nil {
		return err
	}
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	if !keepStamp {
		pod.Annotations[annotationStartupBoostAt] = stamp
	}
	pod.Annotations[annotationPolicy] = policyName
	if containers != "" {
		pod.Annotations[annotationStartupBoostContainers] = containers
	}
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	pod.Labels[labelTracked] = "true"
	return nil
}

// clearStartupBoostStamp removes the boost stamp. A missing stamp is success.
// The delete is a merge patch, not a full pod Update.
func (r *AttunePolicyReconciler) clearStartupBoostStamp(ctx context.Context, pod *corev1.Pod) error {
	fresh, err := r.Clientset.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if fresh.Annotations[annotationStartupBoostAt] == "" {
		*pod = *fresh
		return nil
	}
	payload := map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]any{
				annotationStartupBoostAt:         nil,
				annotationStartupBoostContainers: nil,
			},
		},
	}
	if err := r.patchPodMerge(ctx, fresh, payload); err != nil {
		return err
	}
	delete(fresh.Annotations, annotationStartupBoostAt)
	delete(fresh.Annotations, annotationStartupBoostContainers)
	*pod = *fresh
	return nil
}

// patchPodMerge writes one metadata merge patch. Conflicts retry with
// backoff. Any other error returns immediately. A cancelled context
// stops the wait.
func (r *AttunePolicyReconciler) patchPodMerge(ctx context.Context, pod *corev1.Pod, payload map[string]any) error {
	if r.Client == nil {
		return fmt.Errorf("patching pod %s/%s: no client", pod.Namespace, pod.Name)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	const maxRetries = 3
	backoff := retry.DefaultBackoff
	logger := log.FromContext(ctx)
	var last error
	for attempt := range maxRetries {
		if attempt > 0 {
			wait := backoff.Step()
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				if last != nil {
					return last
				}
				return ctx.Err()
			case <-timer.C:
			}
		}
		last = r.Patch(ctx, pod, client.RawPatch(types.MergePatchType, raw))
		if last == nil || !apierrors.IsConflict(last) {
			return last
		}
		logger.V(1).Info("Pod metadata patch conflict, retrying",
			"pod", pod.Name, "attempt", attempt+1)
	}
	return last
}

// boostResizeAndRefetch resizes a single container to target (CPU request,
// optional dest so RequestsAndLimits can raise leftover dest, and current
// memory request) and re-fetches the pod from the API server. On resize
// failure it returns (original pod, err) so the caller can continue to the
// next container. On re-fetch failure it returns (nil, err), signaling the
// caller should break the container loop. On success it returns the
// refreshed pod.
func (r *AttunePolicyReconciler) boostResizeAndRefetch(
	ctx context.Context,
	resizer *resize.PodResizer,
	pod *corev1.Pod,
	containerName string,
	target corev1.ResourceRequirements,
) (*corev1.Pod, error) {
	if target.Requests == nil {
		target.Requests = corev1.ResourceList{}
	}
	if c := findContainerByName(pod, containerName); c != nil {
		if memReq, ok := c.Resources.Requests[corev1.ResourceMemory]; ok {
			if _, has := target.Requests[corev1.ResourceMemory]; !has {
				target.Requests[corev1.ResourceMemory] = memReq
			}
		}
	}
	results, err := resizer.ResizePod(ctx, pod, containerName, target)
	if err != nil {
		// Return the original pod (non-nil) so the caller knows this is a
		// resize failure (continue to next container), not a re-fetch failure
		// (break the loop). A nil pod signals an unrecoverable re-fetch error.
		return pod, err
	}
	noteResizeSubmitted(ctx, podAfterResize(pod, results))
	r.stampBoostEnvelope(ctx, pod, results)
	freshPod, err := r.Clientset.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("re-fetch after boost resize: %w", err)
	}
	return freshPod, nil
}

// findContainerByName searches both regular and init containers for the named
// container and returns a pointer to it, or nil if not found.
func findContainerByName(pod *corev1.Pod, name string) *corev1.Container {
	for i := range pod.Spec.InitContainers {
		if pod.Spec.InitContainers[i].Name == name {
			return &pod.Spec.InitContainers[i]
		}
	}
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == name {
			return &pod.Spec.Containers[i]
		}
	}
	return nil
}

// findContainerStatusByName searches both regular and init container statuses
// for the named container. Returns nil if not found.
func findContainerStatusByName(pod *corev1.Pod, name string) *corev1.ContainerStatus {
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == name {
			return &pod.Status.ContainerStatuses[i]
		}
	}
	for i := range pod.Status.InitContainerStatuses {
		if pod.Status.InitContainerStatuses[i].Name == name {
			return &pod.Status.InitContainerStatuses[i]
		}
	}
	return nil
}
