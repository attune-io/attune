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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
	"github.com/attune-io/attune/internal/lifecycle"
	rsmetrics "github.com/attune-io/attune/internal/metrics"
	"github.com/attune-io/attune/internal/operatormetrics"
	"github.com/attune-io/attune/internal/recommendation"
	"github.com/attune-io/attune/internal/resize"
	"github.com/attune-io/attune/internal/safety"
	"github.com/attune-io/attune/internal/textutil"
)

const (
	// degradedWindowSize is the number of recent resize history entries
	// inspected when evaluating the Degraded condition.
	degradedWindowSize = 5
	// degradedRevertThreshold is the number of reverts in the window that
	// triggers the Degraded condition.
	degradedRevertThreshold = 3
	// maxBackoffDoublings caps exponential cooldown at 2^N x base.
	maxBackoffDoublings = 4
	// maxHistoryEntries is the maximum number of resize history entries
	// kept per policy. Must match the kubebuilder MaxItems marker on
	// AttunePolicyStatus.ResizeHistory.
	maxHistoryEntries = attunev1alpha1.MaxResizeHistoryEntries
)

// capWorkloadErrors keeps at most max status rows. The API server
// rejects a status update above MaxItems. Pod-list and selector rows
// come first. workloadRef rows stay ahead of ordinary errors so the
// TemplatePersistence reason still has a matching status line.
func capWorkloadErrors(existing, extra []attunev1alpha1.WorkloadError, max int) []attunev1alpha1.WorkloadError {
	if max <= 0 {
		return nil
	}
	var pinned, rest []attunev1alpha1.WorkloadError
	for _, e := range existing {
		if strings.HasPrefix(e.Error, "workloadRef ") {
			pinned = append(pinned, e)
			continue
		}
		rest = append(rest, e)
	}
	combined := make([]attunev1alpha1.WorkloadError, 0, len(extra)+len(existing))
	seen := make(map[string]int, len(extra)+len(existing))
	add := func(e attunev1alpha1.WorkloadError) {
		if e.Workload != "" {
			if idx, ok := seen[e.Workload]; ok {
				// A selector or list error can be recorded first. The
				// workloadRef row for that same name must still be the
				// one status keeps, or TemplatePersistence loses its line.
				if strings.HasPrefix(e.Error, "workloadRef ") &&
					!strings.HasPrefix(combined[idx].Error, "workloadRef ") {
					combined[idx] = e
				}
				return
			}
			seen[e.Workload] = len(combined)
		}
		combined = append(combined, e)
	}
	for _, e := range extra {
		add(e)
	}
	for _, e := range pinned {
		add(e)
	}
	for _, e := range rest {
		add(e)
	}
	if len(combined) == 0 {
		return nil
	}
	if len(combined) > max {
		combined = combined[:max]
	}
	out := make([]attunev1alpha1.WorkloadError, len(combined))
	copy(out, combined)
	return out
}

// isResizeMode returns true if the policy mode performs actual pod resizes.
func isResizeMode(mode attunev1alpha1.UpdateType) bool {
	return mode == attunev1alpha1.UpdateTypeOneShot || mode == attunev1alpha1.UpdateTypeCanary || mode == attunev1alpha1.UpdateTypeAuto
}

// newHistoryEntry creates a ResizeHistoryEntry from a resize result.
func newHistoryEntry(now metav1.Time, workload, container string, res resize.ResizeResult, result attunev1alpha1.ResizeResult) attunev1alpha1.ResizeHistoryEntry {
	return attunev1alpha1.ResizeHistoryEntry{
		Timestamp: now,
		Workload:  workload,
		Container: container,
		Resource:  res.Resource,
		From:      res.From.String(),
		To:        res.To.String(),
		Method:    resize.MethodInPlace,
		Result:    result,
	}
}

// removeTrackingAnnotations removes the resize-tracking annotations from a pod.
func removeTrackingAnnotations(pod *corev1.Pod) {
	// Remove per-container annotations for each tracked container.
	if names, ok := pod.Annotations[annotationResizedContainers]; ok {
		for _, name := range strings.Split(names, ",") {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			delete(pod.Annotations, annotationOriginalCPUPrefix+name)
			delete(pod.Annotations, annotationOriginalMemoryPrefix+name)
			delete(pod.Annotations, annotationOriginalCPULimitPrefix+name)
			delete(pod.Annotations, annotationOriginalMemoryLimitPrefix+name)
			delete(pod.Annotations, annotationOriginalRestartCountPrefix+name)
		}
	}
	delete(pod.Annotations, resize.AnnotationOriginalPodResources)
	delete(pod.Annotations, resize.AnnotationOriginalPodCPURequest)
	delete(pod.Annotations, resize.AnnotationOriginalPodMemoryRequest)
	delete(pod.Annotations, resize.AnnotationOriginalPodCPULimit)
	delete(pod.Annotations, resize.AnnotationOriginalPodMemoryLimit)
	delete(pod.Annotations, annotationResizedAt)
	delete(pod.Annotations, annotationResizedContainers)
	delete(pod.Annotations, annotationResizedWorkload)
	delete(pod.Annotations, annotationResizeApplyPending)
	delete(pod.Annotations, annotationPolicy)
	delete(pod.Labels, labelTracked)
}

// patchRemoveTrackingAnnotations clears tracking keys with a merge patch.
// Null-valued keys are deleted; missing keys are a no-op. No Get or
// resourceVersion is required.
func (r *AttunePolicyReconciler) patchRemoveTrackingAnnotations(ctx context.Context, pod *corev1.Pod) error {
	if r.Client == nil {
		return fmt.Errorf("patching tracking annotations on %s/%s: no client", pod.Namespace, pod.Name)
	}
	patch, err := trackingCleanupMergePatch(pod)
	if err != nil {
		return err
	}
	return r.Patch(ctx, pod, client.RawPatch(types.MergePatchType, patch))
}

func trackingCleanupMergePatch(pod *corev1.Pod) ([]byte, error) {
	anns := map[string]any{
		annotationResizedAt:                       nil,
		annotationResizedContainers:               nil,
		annotationResizedWorkload:                 nil,
		annotationResizeApplyPending:              nil,
		annotationPolicy:                          nil,
		resize.AnnotationOriginalPodResources:     nil,
		resize.AnnotationOriginalPodCPURequest:    nil,
		resize.AnnotationOriginalPodMemoryRequest: nil,
		resize.AnnotationOriginalPodCPULimit:      nil,
		resize.AnnotationOriginalPodMemoryLimit:   nil,
	}
	if names, ok := pod.Annotations[annotationResizedContainers]; ok {
		for _, name := range strings.Split(names, ",") {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			anns[annotationOriginalCPUPrefix+name] = nil
			anns[annotationOriginalMemoryPrefix+name] = nil
			anns[annotationOriginalCPULimitPrefix+name] = nil
			anns[annotationOriginalMemoryLimitPrefix+name] = nil
			anns[annotationOriginalRestartCountPrefix+name] = nil
		}
	}
	payload := map[string]any{
		"metadata": map[string]any{
			"annotations": anns,
			"labels":      map[string]any{labelTracked: nil},
		},
	}
	return json.Marshal(payload)
}

// patchMergeAnnotations writes annotation keys with a merge patch.
// A nil value deletes the key. No resourceVersion is required.
func (r *AttunePolicyReconciler) patchMergeAnnotations(ctx context.Context, pod *corev1.Pod, anns map[string]any) error {
	if r.Client == nil {
		return fmt.Errorf("patching annotations on %s/%s: no client", pod.Namespace, pod.Name)
	}
	payload := map[string]any{
		"metadata": map[string]any{
			"annotations": anns,
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return r.Patch(ctx, pod, client.RawPatch(types.MergePatchType, raw))
}

// appendResizedContainer adds a container name to the comma-separated
// resized-containers annotation, avoiding duplicates.
func appendResizedContainer(pod *corev1.Pod, containerName string) {
	existing := pod.Annotations[annotationResizedContainers]
	if existing == "" {
		pod.Annotations[annotationResizedContainers] = containerName
		return
	}
	for _, name := range strings.Split(existing, ",") {
		if strings.TrimSpace(name) == containerName {
			return
		}
	}
	pod.Annotations[annotationResizedContainers] = existing + "," + containerName
}

// failedReadyAlreadySet is true when Ready is already False with this
// reason, message, and generation. setFailedCondition uses this to skip
// a no-op status write on a converged reconcile.
func failedReadyAlreadySet(policy *attunev1alpha1.AttunePolicy, reason, message string) bool {
	cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionReady)
	if cond == nil {
		return false
	}
	return cond.Status == metav1.ConditionFalse &&
		cond.Reason == reason &&
		cond.Message == message &&
		cond.ObservedGeneration == policy.Generation
}

// writeStatusKeepingSpec writes status from a copy. The reply carries the
// stored spec, so only resourceVersion and status are copied back.
// Inherited defaults stay on the in-memory policy for the rest of this pass.
func (r *AttunePolicyReconciler) writeStatusKeepingSpec(ctx context.Context, policy *attunev1alpha1.AttunePolicy) error {
	toWrite := policy.DeepCopy()
	if err := r.Status().Update(ctx, toWrite); err != nil {
		return err
	}
	policy.ResourceVersion = toWrite.ResourceVersion
	policy.Status = toWrite.Status
	return nil
}

// takeStoredMetaAfterConflict re-reads the policy after a status conflict.
// ResourceVersion, status, and annotations come from storage. Spec stays
// merged. A concurrent resize stamp is the usual reason for the conflict.
func (r *AttunePolicyReconciler) takeStoredMetaAfterConflict(ctx context.Context, key types.NamespacedName, policy *attunev1alpha1.AttunePolicy) error {
	var fresh attunev1alpha1.AttunePolicy
	if err := r.Get(ctx, key, &fresh); err != nil {
		return err
	}
	policy.ResourceVersion = fresh.ResourceVersion
	policy.Status = fresh.Status
	policy.Annotations = fresh.Annotations
	return nil
}

// setFailedCondition sets a Ready=False condition on the policy and updates
// the status subresource. A matching Ready=False is left unwritten so a
// second reconcile does not bump LastReconcileTime. Errors from the status
// update are logged but not returned, since the caller typically returns a
// requeue result regardless.
func (r *AttunePolicyReconciler) setFailedCondition(ctx context.Context, policy *attunev1alpha1.AttunePolicy, reason, message string) {
	if failedReadyAlreadySet(policy, reason, message) {
		return
	}
	logger := log.FromContext(ctx)
	key := types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}

	for attempt := range 3 {
		meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
			Type:               attunev1alpha1.ConditionReady,
			Status:             metav1.ConditionFalse,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: policy.Generation,
		})
		err := r.writeStatusKeepingSpec(ctx, policy)
		if err == nil {
			return
		}
		if !apierrors.IsConflict(err) {
			logger.Error(err, "Failed to update status")
			return
		}
		logger.Info("setFailedCondition conflict, retrying", "attempt", attempt+1)
		if fetchErr := r.takeStoredMetaAfterConflict(ctx, key, policy); fetchErr != nil {
			logger.Error(fetchErr, "Failed to re-fetch policy for status retry")
			return
		}
	}
	logger.Error(fmt.Errorf("exhausted retries"), "Failed to set failed condition after retries", "reason", reason)
}

// annotationSuppressWarnings is the annotation key for suppressing specific
// warning event reasons. Value is a comma-separated list of event reason strings
// (e.g., "HPAConflict,ConfigClamped,CooldownActive"). Suppressed warnings are
// still logged at V(1) but do not emit K8s events.
const annotationSuppressWarnings = "attune.io/suppress-warnings"

// isSuppressed returns true if the given event reason is listed in the
// attune.io/suppress-warnings annotation.
func isSuppressed(annotations map[string]string, reason string) bool {
	val, ok := annotations[annotationSuppressWarnings]
	if !ok || val == "" {
		return false
	}
	for _, suppressed := range strings.Split(val, ",") {
		if strings.TrimSpace(suppressed) == reason {
			return true
		}
	}
	return false
}

// eventDedup tracks which events have been emitted per policy to avoid flooding
// the K8s event stream on every reconcile. Events are suppressed until the TTL
// expires or the condition changes. The map is in-memory only; after operator
// restart events re-emit once (acceptable).
type eventDedup struct {
	mu    sync.Mutex
	seen  map[string]time.Time
	ttl   time.Duration
	calls int
	now   func() time.Time
}

func newEventDedup(ttl time.Duration) *eventDedup {
	return &eventDedup{
		seen: make(map[string]time.Time),
		ttl:  ttl,
	}
}

func (d *eventDedup) setNow(fn func() time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.now = fn
}

func (d *eventDedup) nowTime() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

// shouldEmit returns true if the event should be emitted (not recently seen).
// key should be "policyUID/reason" or "policyUID/reason/detail" for uniqueness.
// Every 1000 calls, expired entries are pruned to prevent unbounded map growth
// from messages containing unique identifiers (e.g., pod names).
func (d *eventDedup) shouldEmit(key string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	now := d.nowTime()
	if d.calls%1000 == 0 {
		for k, t := range d.seen {
			if now.Sub(t) >= d.ttl {
				delete(d.seen, k)
			}
		}
	}
	if last, ok := d.seen[key]; ok && now.Sub(last) < d.ttl {
		return false
	}
	d.seen[key] = now
	return true
}

// emitEventOnce emits a K8s event only if it hasn't been emitted recently
// (within the dedup TTL, default 1 hour). This prevents flooding the event
// stream when a condition persists across reconciles.
func (r *AttunePolicyReconciler) emitEventOnce(
	obj runtime.Object, eventType, reason, action, messageFmt string, args ...interface{},
) {
	if r.Recorder == nil {
		return
	}
	var uid string
	if accessor, ok := obj.(metav1.ObjectMetaAccessor); ok {
		uid = string(accessor.GetObjectMeta().GetUID())
		// Check if this warning reason is suppressed via annotation.
		if isSuppressed(accessor.GetObjectMeta().GetAnnotations(), reason) {
			return
		}
	}
	msg := fmt.Sprintf(messageFmt, args...)
	key := uid + "/" + reason + "/" + msg
	if !r.eventDedup.shouldEmit(key) {
		return
	}
	r.Recorder.Eventf(obj, nil, eventType, reason, action, messageFmt, args...)
}

// warnConfigClamping emits K8s events for any config values that are silently
// clamped to valid ranges. Called once per reconcile, early, so users see
// feedback in kubectl get events instead of wondering why their values differ.
func (r *AttunePolicyReconciler) warnConfigClamping(policy *attunev1alpha1.AttunePolicy) {
	if hw := policy.Spec.MetricsSource.HistoryWindow; hw != nil {
		if hw.Duration < time.Hour {
			r.emitEventOnce(policy, corev1.EventTypeWarning, "ConfigClamped", "config",
				"historyWindow %s clamped to 1h (minimum)", hw.Duration)
		} else if hw.Duration > 720*time.Hour {
			r.emitEventOnce(policy, corev1.EventTypeWarning, "ConfigClamped", "config",
				"historyWindow %s clamped to 720h (maximum)", hw.Duration)
		}
	}
	if qs := policy.Spec.MetricsSource.QueryStep; qs != nil {
		if qs.Duration < 10*time.Second {
			r.emitEventOnce(policy, corev1.EventTypeWarning, "ConfigClamped", "config",
				"queryStep %s clamped to 10s (minimum)", qs.Duration)
		} else if qs.Duration > time.Hour {
			r.emitEventOnce(policy, corev1.EventTypeWarning, "ConfigClamped", "config",
				"queryStep %s clamped to 1h (maximum)", qs.Duration)
		}
	}
	if rw := policy.Spec.MetricsSource.RateWindow; rw != nil {
		if rw.Duration < 30*time.Second {
			r.emitEventOnce(policy, corev1.EventTypeWarning, "ConfigClamped", "config",
				"rateWindow %s clamped to 30s (minimum)", rw.Duration)
		}
	} else if qs := r.getQueryStep(policy); qs < 30*time.Second {
		r.emitEventOnce(policy, corev1.EventTypeWarning, "ConfigClamped", "config",
			"queryStep %s used as rateWindow clamped to 30s (minimum)", qs)
	}
	if policy.Spec.UpdateStrategy != nil && policy.Spec.UpdateStrategy.Cooldown != nil {
		cd := policy.Spec.UpdateStrategy.Cooldown
		minCooldown := r.MinCooldown
		if minCooldown == 0 {
			minCooldown = time.Minute
		}
		if cd.Duration > 0 && cd.Duration < minCooldown {
			r.emitEventOnce(policy, corev1.EventTypeWarning, "ConfigClamped", "config",
				"cooldown %s raised to operator minimum %s", cd.Duration, minCooldown)
		}
	}
}

// parseHistoryWindow parses the history window duration from the policy.
// Defense-in-depth: clamps to [1h, 720h] even if webhook validation is bypassed.
// When MaxHistoryWindow is set on the reconciler, also clamps to that ceiling
// (tier-aware operator defaults for large fleets).
func (r *AttunePolicyReconciler) parseHistoryWindow(policy *attunev1alpha1.AttunePolicy) time.Duration {
	var hw time.Duration
	if policy.Spec.MetricsSource.HistoryWindow != nil {
		hw = policy.Spec.MetricsSource.HistoryWindow.Duration
	} else {
		hw = defaultHistoryWindow
	}
	if hw < time.Hour {
		hw = time.Hour
	}
	if hw > 720*time.Hour {
		hw = 720 * time.Hour
	}
	if r != nil && r.MaxHistoryWindow > 0 && hw > r.MaxHistoryWindow {
		hw = r.MaxHistoryWindow
	}
	return hw
}

// getMinimumDataPoints returns the minimum data points threshold from the policy.
func (r *AttunePolicyReconciler) getMinimumDataPoints(policy *attunev1alpha1.AttunePolicy) int32 {
	if policy.Spec.MetricsSource.MinimumDataPoints != nil && *policy.Spec.MetricsSource.MinimumDataPoints > 0 {
		return *policy.Spec.MetricsSource.MinimumDataPoints
	}
	return defaultMinimumDataPoints
}

// recommendationFreshnessBound is how recent the newest finite sample must
// be for a recommendation to count as fresh. Three query steps covers a
// couple of missed scrapes without treating the whole historyWindow as current.
func recommendationFreshnessBound(queryStep time.Duration) time.Duration {
	if queryStep <= 0 {
		queryStep = attunev1alpha1.DefaultQueryStep
	}
	return 3 * queryStep
}

// getQueryStep returns the query step interval from the policy or the default (5m).
// When MinQueryStep is set on the reconciler, enforces that floor (tier-aware).
func (r *AttunePolicyReconciler) getQueryStep(policy *attunev1alpha1.AttunePolicy) time.Duration {
	var qs time.Duration
	if policy.Spec.MetricsSource.QueryStep != nil {
		qs = policy.Spec.MetricsSource.QueryStep.Duration
	} else {
		qs = attunev1alpha1.DefaultQueryStep
	}
	if qs < 10*time.Second {
		qs = 10 * time.Second
	}
	if qs > time.Hour {
		qs = time.Hour
	}
	if r != nil && r.MinQueryStep > 0 && qs < r.MinQueryStep {
		qs = r.MinQueryStep
	}
	return qs
}

// getRateWindow returns the rate window from the policy, or queryStep when
// unset. The 30s floor and the history-window ceiling apply to both. A 10s
// queryStep must not become the PromQL rate() range: that window can contain
// no CPU samples. Admission already rejects an explicit rateWindow under 30s.
func (r *AttunePolicyReconciler) getRateWindow(policy *attunev1alpha1.AttunePolicy) time.Duration {
	rw := r.getQueryStep(policy)
	if policy.Spec.MetricsSource.RateWindow != nil {
		rw = policy.Spec.MetricsSource.RateWindow.Duration
	}
	if rw < 30*time.Second {
		rw = 30 * time.Second
	}
	hw := r.parseHistoryWindow(policy)
	if rw > hw {
		r.emitEventOnce(policy, corev1.EventTypeWarning, "ConfigClamped", "config",
			"rateWindow %s clamped to historyWindow %s", rw, hw)
		rw = hw
	}
	return rw
}

// parseCooldown returns the cooldown duration from the policy's update strategy.
// Zero and negative values are not waits. Admission rejects them. An object
// already stored with those values, or one that bypassed the webhook, falls
// back to the 1h default. A positive duration under the floor is raised to
// that floor (1m unless MinCooldown is set).
func (r *AttunePolicyReconciler) parseCooldown(policy *attunev1alpha1.AttunePolicy) time.Duration {
	if policy.Spec.UpdateStrategy != nil && policy.Spec.UpdateStrategy.Cooldown != nil {
		cd := policy.Spec.UpdateStrategy.Cooldown.Duration
		if cd <= 0 {
			return defaultCooldown
		}
		minCooldown := r.MinCooldown
		if minCooldown == 0 {
			minCooldown = time.Minute
		}
		if cd < minCooldown {
			cd = minCooldown
		}
		return cd
	}
	return defaultCooldown
}

// annotationKeyNameMaxLen is the Kubernetes limit on the name part of an
// annotation key (after the "attune.io/" prefix).
const annotationKeyNameMaxLen = 63

// lastResizeWorkloadMaxLen is how much of the key name is left for the
// workload name (46 characters).
const lastResizeWorkloadMaxLen = annotationKeyNameMaxLen -
	(len(lastResizeAnnotationPrefix) - len("attune.io/"))

// lastResizeAnnotationKey returns the per-workload last-resize annotation.
// Workload names that fit (46 characters) are used as is, so existing
// stamps stay readable. Longer names are cut and suffixed with a hash of
// the full name so the key stays a valid qualified name (#1135).
func lastResizeAnnotationKey(workload string) string {
	return lastResizeAnnotationPrefix + textutil.ShortenWithHash(workload, lastResizeWorkloadMaxLen)
}

// parseLastResizeTime parses an RFC3339 last-resize annotation.
// Malformed values are treated as no previous resize.
func parseLastResizeTime(ann map[string]string, key string) (time.Time, bool) {
	if ann == nil {
		return time.Time{}, false
	}
	lastStr, ok := ann[key]
	if !ok {
		return time.Time{}, false
	}
	last, err := time.Parse(time.RFC3339, lastStr)
	if err != nil {
		return time.Time{}, false
	}
	return last, true
}

// lastResizeTimeForWorkload returns the last resize time for one workload.
// Prefers attune.io/last-resize-time.<workload>, then the policy-wide
// attune.io/last-resize-time key (upgrade fallback).
func hasPerWorkloadResizeKeys(ann map[string]string) bool {
	for k := range ann {
		if strings.HasPrefix(k, lastResizeAnnotationPrefix) {
			return true
		}
	}
	return false
}

func lastResizeTimeForWorkload(policy *attunev1alpha1.AttunePolicy, workload string) (time.Time, bool) {
	ann := policy.Annotations
	if workload != "" && ann != nil {
		if _, exists := ann[lastResizeAnnotationKey(workload)]; exists {
			// Present but malformed: do not fall back to the policy-wide key.
			return parseLastResizeTime(ann, lastResizeAnnotationKey(workload))
		}
		// After the first per-app stamp, a missing key means this app
		// has never resized. Do not inherit the policy-wide last stamp.
		if hasPerWorkloadResizeKeys(ann) {
			return time.Time{}, false
		}
	}
	return parseLastResizeTime(ann, lastResizeAnnotation)
}

// isCooldownActive reports whether the policy-wide last-resize annotation
// is still inside the cooldown window (legacy single-workload / upgrade path).
func (r *AttunePolicyReconciler) isCooldownActive(policy *attunev1alpha1.AttunePolicy) bool {
	return r.isWorkloadCooldownActive(policy, "")
}

// isWorkloadCooldownActive reports whether one workload is still inside
// its cooldown (base duration times 2^N consecutive reverts for that app).
func (r *AttunePolicyReconciler) isWorkloadCooldownActive(policy *attunev1alpha1.AttunePolicy, workload string) bool {
	last, ok := lastResizeTimeForWorkload(policy, workload)
	if !ok {
		return false
	}
	return r.now().Sub(last) < r.getEffectiveCooldown(policy, workload)
}

// allWorkloadsCooling is true when every named workload is still cooling
// down. Empty input is false (nothing to block).
func (r *AttunePolicyReconciler) allWorkloadsCooling(policy *attunev1alpha1.AttunePolicy, workloads []string) bool {
	if len(workloads) == 0 {
		return false
	}
	for _, w := range workloads {
		if !r.isWorkloadCooldownActive(policy, w) {
			return false
		}
	}
	return true
}

// minCooldownRemaining is the soonest remaining cooldown among the named
// workloads. Expired or never-resized apps are ignored. Zero means nobody
// is still cooling. Callers must not pass that zero as RequeueAfter.
func (r *AttunePolicyReconciler) minCooldownRemaining(policy *attunev1alpha1.AttunePolicy, workloads []string) time.Duration {
	var soonest time.Duration
	found := false
	now := r.now()
	for _, w := range workloads {
		last, ok := lastResizeTimeForWorkload(policy, w)
		if !ok {
			continue
		}
		rem := r.getEffectiveCooldown(policy, w) - now.Sub(last)
		if rem <= 0 {
			continue
		}
		if !found || rem < soonest {
			soonest = rem
			found = true
		}
	}
	return soonest
}

// getEffectiveCooldown returns the cooldown with exponential backoff applied
// based on consecutive reverts for the named workload (empty = whole history).
func (r *AttunePolicyReconciler) getEffectiveCooldown(policy *attunev1alpha1.AttunePolicy, workload string) time.Duration {
	base := r.parseCooldown(policy)
	reverts := consecutiveRevertsForWorkload(policy.Status.ResizeHistory, workload)
	if reverts == 0 {
		return base
	}
	if reverts > maxBackoffDoublings {
		reverts = maxBackoffDoublings
	}
	multiplier := 1 << reverts // 2^N
	return base * time.Duration(multiplier)
}

// setCooldownStatus populates the CooldownStatus summary. ConsecutiveReverts
// and backoff are the maximum across workloads so a hot app does not look
// like the whole policy is blocked.
func (r *AttunePolicyReconciler) setCooldownStatus(policy *attunev1alpha1.AttunePolicy) {
	base := r.parseCooldown(policy)
	reverts := maxConsecutiveReverts(policy.Status.ResizeHistory)
	capped := reverts
	if capped > maxBackoffDoublings {
		capped = maxBackoffDoublings
	}
	multiplier := int32(1 << capped) // 2^N
	effective := base * time.Duration(multiplier)
	policy.Status.Cooldown = &attunev1alpha1.CooldownStatus{
		EffectiveCooldown:  &metav1.Duration{Duration: effective},
		BackoffMultiplier:  multiplier,
		ConsecutiveReverts: safeInt32(reverts),
	}
}

// markResizeTime sets last-resize-time on the policy (policy-wide plus each
// named workload) using a merge patch to avoid 409 Conflict with spec updates.
func (r *AttunePolicyReconciler) markResizeTime(ctx context.Context, policy *attunev1alpha1.AttunePolicy, workloads ...string) error {
	base := policy.DeepCopy()
	if policy.Annotations == nil {
		policy.Annotations = make(map[string]string)
	}
	ts := r.now().UTC().Format(time.RFC3339)
	policy.Annotations[lastResizeAnnotation] = ts
	for _, w := range workloads {
		if w == "" {
			continue
		}
		policy.Annotations[lastResizeAnnotationKey(w)] = ts
	}
	// Patch a copy. A metadata MergePatch reply includes stored Status,
	// which would replace in-memory ResizeHistory flips (revert) if we
	// patched the live policy object.
	toPatch := policy.DeepCopy()
	return r.Patch(ctx, toPatch, client.MergeFrom(base))
}

// appendHistory appends new entries to existing history, capping at maxEntries.
func appendHistory(existing []attunev1alpha1.ResizeHistoryEntry,
	newEntries []attunev1alpha1.ResizeHistoryEntry, maxEntries int, //nolint:unparam // parameter kept for configurability
) []attunev1alpha1.ResizeHistoryEntry {
	result := append(existing, newEntries...)
	if len(result) > maxEntries {
		result = result[len(result)-maxEntries:]
	}
	return result
}

func resizeHistoryMethod(entry attunev1alpha1.ResizeHistoryEntry) string {
	if entry.Method != "" {
		return entry.Method
	}
	if entry.Result == attunev1alpha1.ResizeResultEvicted {
		return "Eviction"
	}
	return resize.MethodInPlace
}

func normalizeResizeHistoryMethods(history []attunev1alpha1.ResizeHistoryEntry) bool {
	changed := false
	for i := range history {
		method := resizeHistoryMethod(history[i])
		if method == history[i].Method {
			continue
		}
		history[i].Method = method
		changed = true
	}
	return changed
}

func isSuccessfulInPlaceHistory(entry attunev1alpha1.ResizeHistoryEntry) bool {
	// Blank Method on Success is legacy in-place. resizeHistoryMethod
	// fills that in. A literal Method == "InPlace" check drops those rows.
	// TemplatePersistence, Evicted, Failed, and Reverted do not count.
	return resizeHistoryMethod(entry) == resize.MethodInPlace && entry.Result == attunev1alpha1.ResizeResultSuccess
}

// historyEntryIdentity ignores Timestamp, Result, and Reason. Whole-second
// RFC3339 makes time unstable. Method is normalized so a blank legacy row
// matches InPlace or Eviction. Result and Reason stay out so a revert of a
// row already in the snapshot is not appended again.
func historyEntryIdentity(entry attunev1alpha1.ResizeHistoryEntry) string {
	return strings.Join([]string{
		entry.Workload,
		entry.Container,
		entry.Resource,
		entry.From,
		entry.To,
		resizeHistoryMethod(entry),
	}, "\x00")
}

// resizeHistoryDelta returns fetched rows that exceed the snapshot's count
// of the same normalized identity. History is append-only, so the matching
// prefix consumes that count and a later extra copy is a new row. Timestamp,
// Result, and Reason are not part of the identity, so a revert already in
// the snapshot is not appended again. A fetched row older than the oldest
// timestamp still in the snapshot was trimmed and is not appended at the tail.
func resizeHistoryDelta(saved, fetched []attunev1alpha1.ResizeHistoryEntry) []attunev1alpha1.ResizeHistoryEntry {
	remaining := make(map[string]int, len(saved))
	var oldest time.Time
	for _, entry := range saved {
		remaining[historyEntryIdentity(entry)]++
		if entry.Timestamp.IsZero() {
			continue
		}
		if oldest.IsZero() || entry.Timestamp.Time.Before(oldest) {
			oldest = entry.Timestamp.Time
		}
	}
	delta := make([]attunev1alpha1.ResizeHistoryEntry, 0)
	for _, entry := range fetched {
		id := historyEntryIdentity(entry)
		if remaining[id] > 0 {
			remaining[id]--
			continue
		}
		// A trimmed row is older than anything still in this snapshot.
		// Timestamp stays out of the identity so a revert of a row already
		// in the snapshot is not appended again.
		if !oldest.IsZero() && !entry.Timestamp.IsZero() && entry.Timestamp.Time.Before(oldest) {
			continue
		}
		delta = append(delta, entry)
	}
	return delta
}

// cycleDeltaForCount drops delta rows that finished before this
// reconcile. Status timestamps are whole seconds. A stamp one second
// before cycleStart still belongs to this cycle, and that stamp is
// stored at the start of its second. The cutoff is that whole second.
// A zero cycleStart keeps every row. A zero timestamp has no clock to reject.
func cycleDeltaForCount(delta []attunev1alpha1.ResizeHistoryEntry, cycleStart time.Time) []attunev1alpha1.ResizeHistoryEntry {
	if cycleStart.IsZero() {
		return delta
	}
	cutoff := cycleStart.Add(-time.Second).Truncate(time.Second)
	kept := make([]attunev1alpha1.ResizeHistoryEntry, 0, len(delta))
	for _, entry := range delta {
		if entry.Timestamp.IsZero() || !entry.Timestamp.Time.Before(cutoff) {
			kept = append(kept, entry)
		}
	}
	return kept
}

// successfulInPlaceWorkloadCount is the distinct workloads with a
// successful in-place row across the given slices.
func successfulInPlaceWorkloadCount(groups ...[]attunev1alpha1.ResizeHistoryEntry) int32 {
	seen := make(map[string]struct{})
	for _, entries := range groups {
		for _, entry := range entries {
			if entry.Workload == "" || !isSuccessfulInPlaceHistory(entry) {
				continue
			}
			seen[entry.Workload] = struct{}{}
		}
	}
	return safeInt32(len(seen))
}

func removeSuccessfulInPlaceHistory(entries []attunev1alpha1.ResizeHistoryEntry) []attunev1alpha1.ResizeHistoryEntry {
	return slices.DeleteFunc(entries, isSuccessfulInPlaceHistory)
}

// setResizingCondition sets the Resizing condition based on current state.
func (r *AttunePolicyReconciler) setResizingCondition(policy *attunev1alpha1.AttunePolicy, cooldownActive bool) {
	if !isResizeMode(policy.Spec.UpdateStrategy.Type) {
		// Non-resize modes: clear the condition.
		meta.RemoveStatusCondition(&policy.Status.Conditions, attunev1alpha1.ConditionResizing)
		return
	}

	if policy.Status.Workloads.Resized > 0 {
		meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
			Type:               attunev1alpha1.ConditionResizing,
			Status:             metav1.ConditionTrue,
			Reason:             attunev1alpha1.ReasonInProgress,
			Message:            fmt.Sprintf("%d workload(s) resized this cycle", policy.Status.Workloads.Resized),
			ObservedGeneration: policy.Generation,
		})
	} else if cooldownActive {
		cooldownMsg := "Waiting for cooldown period to expire"
		if cs := policy.Status.Cooldown; cs != nil && cs.EffectiveCooldown != nil {
			if cs.BackoffMultiplier > 1 {
				cooldownMsg = fmt.Sprintf("Waiting for cooldown to expire (effective: %s, backoff: %dx)", cs.EffectiveCooldown.Duration, cs.BackoffMultiplier)
			} else {
				cooldownMsg = fmt.Sprintf("Waiting for cooldown to expire (effective: %s)", cs.EffectiveCooldown.Duration)
			}
		}
		meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
			Type:               attunev1alpha1.ConditionResizing,
			Status:             metav1.ConditionFalse,
			Reason:             attunev1alpha1.ReasonCooldownActive,
			Message:            cooldownMsg,
			ObservedGeneration: policy.Generation,
		})
	} else {
		meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
			Type:               attunev1alpha1.ConditionResizing,
			Status:             metav1.ConditionFalse,
			Reason:             attunev1alpha1.ReasonIdle,
			Message:            "No resizes needed",
			ObservedGeneration: policy.Generation,
		})
	}
}

// setScheduleBlockedCondition sets or removes the ScheduleBlocked condition
// based on whether a resize schedule is configured and whether the current
// time falls within the allowed window.
func scheduleRestrictsTime(schedule *attunev1alpha1.ResizeSchedule) bool {
	if schedule == nil {
		return false
	}
	return len(schedule.Windows) > 0 || len(schedule.DaysOfWeek) > 0
}

func (r *AttunePolicyReconciler) setScheduleBlockedCondition(policy *attunev1alpha1.AttunePolicy, withinWindow bool) {
	var schedule *attunev1alpha1.ResizeSchedule
	if policy.Spec.UpdateStrategy != nil {
		schedule = policy.Spec.UpdateStrategy.Schedule
	}
	if !scheduleRestrictsTime(schedule) {
		meta.RemoveStatusCondition(&policy.Status.Conditions, attunev1alpha1.ConditionScheduleBlocked)
		return
	}

	if !withinWindow {
		message := "Workload changes are deferred: current time is outside the configured schedule window"
		if scheduleWindowsNeverOpen(policy.Spec.UpdateStrategy.Schedule) {
			message = "Workload changes are deferred: schedule window start and end are the same, so the window never opens"
		}
		meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
			Type:               attunev1alpha1.ConditionScheduleBlocked,
			Status:             metav1.ConditionTrue,
			Reason:             attunev1alpha1.ReasonOutsideWindow,
			Message:            message,
			ObservedGeneration: policy.Generation,
		})
	} else {
		meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
			Type:               attunev1alpha1.ConditionScheduleBlocked,
			Status:             metav1.ConditionFalse,
			Reason:             attunev1alpha1.ReasonInsideWindow,
			Message:            "Current time is within the resize schedule window",
			ObservedGeneration: policy.Generation,
		})
	}
}

// maxBlockedPodNames is the max pod names listed in ResizeBlocked messages.
const maxBlockedPodNames = 5

// resizeBlockerSummary aggregates Deferred/Infeasible pods for status and metrics.
type resizeBlockerSummary struct {
	DeferredCount   int
	InfeasibleCount int
	DeferredNames   []string
	InfeasibleNames []string
	DeferredAges    []time.Duration
}

// summarizeResizeBlockers scans discovered pods for kubelet Deferred/Infeasible
// resize conditions. Sample names are capped for status message size.
func summarizeResizeBlockers(podsByWorkload map[string][]corev1.Pod, now time.Time) resizeBlockerSummary {
	var s resizeBlockerSummary
	seenDeferred := make(map[string]struct{})
	seenInfeasible := make(map[string]struct{})
	for _, pods := range podsByWorkload {
		for i := range pods {
			pod := &pods[i]
			key := pod.Namespace + "/" + pod.Name
			if resize.IsResizeDeferred(pod) {
				if _, ok := seenDeferred[key]; !ok {
					seenDeferred[key] = struct{}{}
					s.DeferredCount++
					if len(s.DeferredNames) < maxBlockedPodNames {
						s.DeferredNames = append(s.DeferredNames, pod.Name)
					}
					if since := resize.ResizeDeferredSince(pod); !since.IsZero() && now.After(since) {
						s.DeferredAges = append(s.DeferredAges, now.Sub(since))
					}
				}
			}
			if resize.IsResizeInfeasible(pod) {
				if _, ok := seenInfeasible[key]; !ok {
					seenInfeasible[key] = struct{}{}
					s.InfeasibleCount++
					if len(s.InfeasibleNames) < maxBlockedPodNames {
						s.InfeasibleNames = append(s.InfeasibleNames, pod.Name)
					}
				}
			}
		}
	}
	return s
}

// setSafetyObservationCondition names the in-band tracking-annotation
// lifecycle on the policy. Idle removes the condition so Observe-only
// policies stay quiet.
func (r *AttunePolicyReconciler) setSafetyObservationCondition(policy *attunev1alpha1.AttunePolicy, summary lifecycle.Summary) {
	if summary.Active() == 0 {
		meta.RemoveStatusCondition(&policy.Status.Conditions, attunev1alpha1.ConditionSafetyObservation)
		return
	}

	phase := summary.Dominant()
	reason := attunev1alpha1.ReasonSafetyEvaluating
	switch phase {
	case lifecycle.Observing:
		reason = attunev1alpha1.ReasonSafetyObserving
	case lifecycle.RestorePending:
		reason = attunev1alpha1.ReasonSafetyRestorePending
	case lifecycle.Incomplete:
		reason = attunev1alpha1.ReasonSafetyIncomplete
	}

	meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
		Type:               attunev1alpha1.ConditionSafetyObservation,
		Status:             metav1.ConditionTrue,
		Reason:             reason,
		Message:            safetyObservationMessage(summary),
		ObservedGeneration: policy.Generation,
	})
}

func safetyObservationMessage(summary lifecycle.Summary) string {
	return fmt.Sprintf(
		"%d pod(s) in safety lifecycle (observing=%d evaluating=%d restorePending=%d incomplete=%d)",
		summary.Active(), summary.Observing, summary.Evaluating, summary.RestorePending, summary.Incomplete,
	)
}

// setResizeBlockedCondition sets ResizeBlocked when pods are Deferred or Infeasible.
func (r *AttunePolicyReconciler) setResizeBlockedCondition(policy *attunev1alpha1.AttunePolicy, summary resizeBlockerSummary) {
	if summary.DeferredCount == 0 && summary.InfeasibleCount == 0 {
		meta.RemoveStatusCondition(&policy.Status.Conditions, attunev1alpha1.ConditionResizeBlocked)
		return
	}

	var reason, message string
	switch {
	case summary.DeferredCount > 0 && summary.InfeasibleCount > 0:
		reason = attunev1alpha1.ReasonPodsDeferredAndInfeasible
		message = fmt.Sprintf(
			"%d deferred pod(s) (retry when kubelet clears Pending; e.g. %s); %d infeasible pod(s) (use InPlaceOrRecreate to evict, or free node capacity; e.g. %s)",
			summary.DeferredCount, joinSampleNames(summary.DeferredNames),
			summary.InfeasibleCount, joinSampleNames(summary.InfeasibleNames),
		)
	case summary.DeferredCount > 0:
		reason = attunev1alpha1.ReasonPodsDeferred
		message = fmt.Sprintf(
			"%d pod(s) have Deferred in-place resize; operator retries each reconcile once the condition clears (e.g. %s)",
			summary.DeferredCount, joinSampleNames(summary.DeferredNames),
		)
	default:
		reason = attunev1alpha1.ReasonPodsInfeasible
		message = fmt.Sprintf(
			"%d pod(s) have Infeasible in-place resize on their node; set resizeMethod: InPlaceOrRecreate for eviction fallback or free capacity (e.g. %s)",
			summary.InfeasibleCount, joinSampleNames(summary.InfeasibleNames),
		)
	}

	meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
		Type:               attunev1alpha1.ConditionResizeBlocked,
		Status:             metav1.ConditionTrue,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: policy.Generation,
	})
}

func joinSampleNames(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// setDegradedCondition checks recent resize history for high revert rates.
// If 3+ of the last 5 history entries are reverted, the condition is set.
func (r *AttunePolicyReconciler) setDegradedCondition(policy *attunev1alpha1.AttunePolicy) {
	history := policy.Status.ResizeHistory
	if len(history) == 0 {
		meta.RemoveStatusCondition(&policy.Status.Conditions, attunev1alpha1.ConditionDegraded)
		return
	}

	window := degradedWindowSize
	if len(history) < window {
		window = len(history)
	}
	recent := history[len(history)-window:]
	reverts := 0
	for _, entry := range recent {
		if entry.Result == attunev1alpha1.ResizeResultReverted {
			reverts++
		}
	}

	if reverts >= degradedRevertThreshold {
		meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
			Type:               attunev1alpha1.ConditionDegraded,
			Status:             metav1.ConditionTrue,
			Reason:             attunev1alpha1.ReasonHighRevertRate,
			Message:            fmt.Sprintf("%d of last %d resizes were reverted; consider adjusting overheads", reverts, window),
			ObservedGeneration: policy.Generation,
		})
	} else {
		meta.RemoveStatusCondition(&policy.Status.Conditions, attunev1alpha1.ConditionDegraded)
	}
}

// checkQuotaCompatibility verifies that the target resources don't violate
// LimitRange or ResourceQuota constraints in the namespace.
func (r *AttunePolicyReconciler) checkQuotaCompatibility(ctx context.Context, namespace string, pod *corev1.Pod, container string, currentResources, target corev1.ResourceRequirements) error {
	logger := log.FromContext(ctx)
	requestIncrease := resourcesIncreaseRequests(currentResources, target)
	limitIncrease := resourcesIncreaseLimits(currentResources, target)

	// Check LimitRange per-container min/max.
	var limitRangeList corev1.LimitRangeList
	if err := r.List(ctx, &limitRangeList, client.InNamespace(namespace)); err != nil {
		logger.V(1).Info("Could not list LimitRanges", "error", err)
		if requestIncrease || limitIncrease {
			return fmt.Errorf("LimitRange list unavailable; skipping request or limit increase; check RBAC list/watch on resourcequotas and limitranges")
		}
	}

	var quotaList corev1.ResourceQuotaList
	if err := r.List(ctx, &quotaList, client.InNamespace(namespace)); err != nil {
		logger.V(1).Info("Could not list ResourceQuotas", "error", err)
		if requestIncrease || limitIncrease {
			return fmt.Errorf("ResourceQuota list unavailable; skipping request or limit increase; check RBAC list/watch on resourcequotas and limitranges")
		}
	}

	return checkQuotaForPod(limitRangeList.Items, quotaList.Items, pod, container, r.inPlacePodLevelResources(), currentResources, target)
}

// checkQuotaForPod validates pre-fetched LimitRange and ResourceQuota
// constraints. LimitRange stays per container. ResourceQuota uses the
// change in the pod's quota charge, and skips a quota whose scopes do
// not match the pod. A nil pod keeps the single-container delta.
func checkQuotaForPod(limitRanges []corev1.LimitRange, quotas []corev1.ResourceQuota, pod *corev1.Pod, container string, inPlace bool, currentResources, target corev1.ResourceRequirements) error {
	if err := checkLimitRangeTargets(limitRanges, target); err != nil {
		return err
	}
	cpu, mem, cpuLim, memLim, scopePod := podQuotaCharge(pod, container, inPlace, currentResources, target)
	for _, quota := range quotas {
		if scopePod != nil && !quotaAppliesToPod(quota, scopePod) {
			continue
		}
		if err := checkQuotaHeadroomAmounts(quota, cpu, mem, cpuLim, memLim); err != nil {
			return err
		}
	}
	return nil
}

func checkLimitRangeTargets(limitRanges []corev1.LimitRange, target corev1.ResourceRequirements) error {
	for _, lr := range limitRanges {
		for _, item := range lr.Spec.Limits {
			if item.Type != corev1.LimitTypeContainer {
				continue
			}
			if minCPU, ok := item.Min[corev1.ResourceCPU]; ok {
				if target.Requests.Cpu().Cmp(minCPU) < 0 {
					return fmt.Errorf("CPU request %s below LimitRange minimum %s", target.Requests.Cpu().String(), minCPU.String())
				}
			}
			if minMem, ok := item.Min[corev1.ResourceMemory]; ok {
				if target.Requests.Memory().Cmp(minMem) < 0 {
					return fmt.Errorf("memory request %s below LimitRange minimum %s", target.Requests.Memory().String(), minMem.String())
				}
			}
			if maxCPU, ok := item.Max[corev1.ResourceCPU]; ok {
				if target.Requests.Cpu().Cmp(maxCPU) > 0 {
					return fmt.Errorf("CPU request %s exceeds LimitRange maximum %s", target.Requests.Cpu().String(), maxCPU.String())
				}
			}
			if maxMem, ok := item.Max[corev1.ResourceMemory]; ok {
				if target.Requests.Memory().Cmp(maxMem) > 0 {
					return fmt.Errorf("memory request %s exceeds LimitRange maximum %s", target.Requests.Memory().String(), maxMem.String())
				}
			}
			// Also validate limits against LimitRange maximums. When
			// ControlledValues=RequestsAndLimits the controller scales
			// limits proportionally, which can exceed LimitRange bounds.
			if target.Limits != nil {
				if maxCPU, ok := item.Max[corev1.ResourceCPU]; ok {
					if limCPU := target.Limits.Cpu(); limCPU != nil && limCPU.Cmp(maxCPU) > 0 {
						return fmt.Errorf("CPU limit %s exceeds LimitRange maximum %s", limCPU.String(), maxCPU.String())
					}
				}
				if maxMem, ok := item.Max[corev1.ResourceMemory]; ok {
					if limMem := target.Limits.Memory(); limMem != nil && limMem.Cmp(maxMem) > 0 {
						return fmt.Errorf("memory limit %s exceeds LimitRange maximum %s", limMem.String(), maxMem.String())
					}
				}
			}
		}
	}
	return nil
}

// checkQuotaHeadroom verifies that the increase from current to target
// resources fits within the remaining headroom of a ResourceQuota.
func checkQuotaHeadroom(quota corev1.ResourceQuota, current, target corev1.ResourceRequirements) error {
	cpu, mem, cpuLim, memLim := positiveQuotaDeltas(current, target)
	return checkQuotaHeadroomAmounts(quota, cpu, mem, cpuLim, memLim)
}

func checkQuotaHeadroomAmounts(quota corev1.ResourceQuota, cpuDelta, memDelta, cpuLimDelta, memLimDelta int64) error {
	if cpuDelta > 0 {
		if hardCPU, usedCPU, ok := quotaHardUsed(quota, corev1.ResourceRequestsCPU, corev1.ResourceCPU); ok {
			headroom := hardCPU.MilliValue() - usedCPU.MilliValue()
			if cpuDelta > headroom {
				return fmt.Errorf("CPU increase of %dm would exceed ResourceQuota %s (headroom: %dm)",
					cpuDelta, quota.Name, headroom)
			}
		}
	}

	if memDelta > 0 {
		if hardMem, usedMem, ok := quotaHardUsed(quota, corev1.ResourceRequestsMemory, corev1.ResourceMemory); ok {
			headroom := hardMem.Value() - usedMem.Value()
			if memDelta > headroom {
				return fmt.Errorf("memory increase of %s would exceed ResourceQuota %s (headroom: %s)",
					resource.NewQuantity(memDelta, resource.BinarySI).String(),
					quota.Name,
					resource.NewQuantity(headroom, resource.BinarySI).String())
			}
		}
	}

	if cpuLimDelta > 0 {
		hardCPU, hasHard := quota.Status.Hard[corev1.ResourceLimitsCPU]
		usedCPU, hasUsed := quota.Status.Used[corev1.ResourceLimitsCPU]
		if hasHard && hasUsed {
			headroom := hardCPU.MilliValue() - usedCPU.MilliValue()
			if cpuLimDelta > headroom {
				return fmt.Errorf("CPU limit increase of %dm would exceed ResourceQuota %s (headroom: %dm)",
					cpuLimDelta, quota.Name, headroom)
			}
		}
	}
	if memLimDelta > 0 {
		hardMem, hasHard := quota.Status.Hard[corev1.ResourceLimitsMemory]
		usedMem, hasUsed := quota.Status.Used[corev1.ResourceLimitsMemory]
		if hasHard && hasUsed {
			headroom := hardMem.Value() - usedMem.Value()
			if memLimDelta > headroom {
				return fmt.Errorf("memory limit increase of %s would exceed ResourceQuota %s (headroom: %s)",
					resource.NewQuantity(memLimDelta, resource.BinarySI).String(),
					quota.Name,
					resource.NewQuantity(headroom, resource.BinarySI).String())
			}
		}
	}
	return nil
}

// quotaIncreaseForPod is the positive change in the pod's quota charge.
// A nil pod uses the single container's request and limit increase.
// Decreases stay zero so a reservation does not free quota the
// apiserver still counts.
func quotaIncreaseForPod(pod *corev1.Pod, container string, inPlace bool, current, target corev1.ResourceRequirements) (cpuMilli, memBytes, cpuLimMilli, memLimBytes int64) {
	cpuMilli, memBytes, cpuLimMilli, memLimBytes, _ = podQuotaCharge(pod, container, inPlace, current, target)
	return cpuMilli, memBytes, cpuLimMilli, memLimBytes
}

// podQuotaCharge returns the positive quota delta and the pod shape
// scopes are matched against. scopePod is nil when there is no pod.
// The returned pod is a copy, so a later overwrite of the live pod
// does not change which quotas a refund touches.
func podQuotaCharge(pod *corev1.Pod, container string, inPlace bool, current, target corev1.ResourceRequirements) (cpuMilli, memBytes, cpuLimMilli, memLimBytes int64, scopePod *corev1.Pod) {
	if pod == nil || container == "" {
		cpuMilli, memBytes, cpuLimMilli, memLimBytes = positiveQuotaDeltas(current, target)
		return cpuMilli, memBytes, cpuLimMilli, memLimBytes, nil
	}
	planned := resize.PlannedPod(pod, container, target, inPlace)
	liveCPU, liveMem := resize.PodRequestTotals(pod)
	planCPU, planMem := resize.PodRequestTotals(planned)
	liveLimCPU, liveLimMem := resize.PodLimitTotals(pod)
	planLimCPU, planLimMem := resize.PodLimitTotals(planned)
	if d := planCPU - liveCPU; d > 0 {
		cpuMilli = d
	}
	if d := planMem - liveMem; d > 0 {
		memBytes = d
	}
	if d := planLimCPU - liveLimCPU; d > 0 {
		cpuLimMilli = d
	}
	if d := planLimMem - liveLimMem; d > 0 {
		memLimBytes = d
	}
	return cpuMilli, memBytes, cpuLimMilli, memLimBytes, planned
}

// quotaAppliesToPod reports whether a ResourceQuota charges this pod.
// An empty scope list matches every pod. Terminating, NotTerminating,
// BestEffort, NotBestEffort, PriorityClass, and
// CrossNamespacePodAffinity are matched. VolumeAttributesClass does
// not apply to pods. A scope this operator does not know still matches.
func quotaAppliesToPod(quota corev1.ResourceQuota, pod *corev1.Pod) bool {
	if pod == nil {
		return true
	}
	for _, scope := range quota.Spec.Scopes {
		if !podMatchesQuotaScope(scope, pod) {
			return false
		}
	}
	if quota.Spec.ScopeSelector != nil {
		for _, expr := range quota.Spec.ScopeSelector.MatchExpressions {
			if !podMatchesScopeExpression(expr, pod) {
				return false
			}
		}
	}
	return true
}

func podMatchesQuotaScope(scope corev1.ResourceQuotaScope, pod *corev1.Pod) bool {
	switch scope {
	case corev1.ResourceQuotaScopeTerminating:
		return pod.Spec.ActiveDeadlineSeconds != nil
	case corev1.ResourceQuotaScopeNotTerminating:
		return pod.Spec.ActiveDeadlineSeconds == nil
	case corev1.ResourceQuotaScopeBestEffort:
		return podIsBestEffort(pod)
	case corev1.ResourceQuotaScopeNotBestEffort:
		return !podIsBestEffort(pod)
	case corev1.ResourceQuotaScopePriorityClass:
		return pod.Spec.PriorityClassName != ""
	case corev1.ResourceQuotaScopeCrossNamespacePodAffinity:
		return podHasCrossNamespaceAffinity(pod)
	case corev1.ResourceQuotaScopeVolumeAttributesClass:
		return false
	default:
		return true
	}
}

func podMatchesScopeExpression(expr corev1.ScopedResourceSelectorRequirement, pod *corev1.Pod) bool {
	switch expr.ScopeName {
	case corev1.ResourceQuotaScopeTerminating:
		return matchBoolScope(expr, pod.Spec.ActiveDeadlineSeconds != nil)
	case corev1.ResourceQuotaScopeNotTerminating:
		return matchBoolScope(expr, pod.Spec.ActiveDeadlineSeconds == nil)
	case corev1.ResourceQuotaScopeBestEffort:
		return matchBoolScope(expr, podIsBestEffort(pod))
	case corev1.ResourceQuotaScopeNotBestEffort:
		return matchBoolScope(expr, !podIsBestEffort(pod))
	case corev1.ResourceQuotaScopePriorityClass:
		return matchStringScope(expr, pod.Spec.PriorityClassName)
	case corev1.ResourceQuotaScopeCrossNamespacePodAffinity:
		return matchBoolScope(expr, podHasCrossNamespaceAffinity(pod))
	case corev1.ResourceQuotaScopeVolumeAttributesClass:
		return false
	default:
		return true
	}
}

func matchBoolScope(expr corev1.ScopedResourceSelectorRequirement, ok bool) bool {
	switch expr.Operator {
	case corev1.ScopeSelectorOpExists:
		return ok
	case corev1.ScopeSelectorOpDoesNotExist:
		return !ok
	case corev1.ScopeSelectorOpIn:
		for _, v := range expr.Values {
			if (v == "true" && ok) || (v == "false" && !ok) {
				return true
			}
		}
		return false
	case corev1.ScopeSelectorOpNotIn:
		value := "false"
		if ok {
			value = "true"
		}
		for _, v := range expr.Values {
			if v == value {
				return false
			}
		}
		return true
	default:
		return true
	}
}

func podHasCrossNamespaceAffinity(pod *corev1.Pod) bool {
	if pod == nil || pod.Spec.Affinity == nil {
		return false
	}
	return podAffinityCrossNamespace(pod.Spec.Affinity.PodAffinity) ||
		podAntiAffinityCrossNamespace(pod.Spec.Affinity.PodAntiAffinity)
}

func podAffinityCrossNamespace(affinity *corev1.PodAffinity) bool {
	if affinity == nil {
		return false
	}
	for i := range affinity.RequiredDuringSchedulingIgnoredDuringExecution {
		if affinityTermCrossNamespace(affinity.RequiredDuringSchedulingIgnoredDuringExecution[i]) {
			return true
		}
	}
	for i := range affinity.PreferredDuringSchedulingIgnoredDuringExecution {
		if affinityTermCrossNamespace(affinity.PreferredDuringSchedulingIgnoredDuringExecution[i].PodAffinityTerm) {
			return true
		}
	}
	return false
}

func podAntiAffinityCrossNamespace(affinity *corev1.PodAntiAffinity) bool {
	if affinity == nil {
		return false
	}
	for i := range affinity.RequiredDuringSchedulingIgnoredDuringExecution {
		if affinityTermCrossNamespace(affinity.RequiredDuringSchedulingIgnoredDuringExecution[i]) {
			return true
		}
	}
	for i := range affinity.PreferredDuringSchedulingIgnoredDuringExecution {
		if affinityTermCrossNamespace(affinity.PreferredDuringSchedulingIgnoredDuringExecution[i].PodAffinityTerm) {
			return true
		}
	}
	return false
}

func affinityTermCrossNamespace(term corev1.PodAffinityTerm) bool {
	return len(term.Namespaces) > 0 || term.NamespaceSelector != nil
}

func matchStringScope(expr corev1.ScopedResourceSelectorRequirement, value string) bool {
	switch expr.Operator {
	case corev1.ScopeSelectorOpIn:
		for _, v := range expr.Values {
			if v == value {
				return true
			}
		}
		return false
	case corev1.ScopeSelectorOpNotIn:
		for _, v := range expr.Values {
			if v == value {
				return false
			}
		}
		return true
	case corev1.ScopeSelectorOpExists:
		return value != ""
	case corev1.ScopeSelectorOpDoesNotExist:
		return value == ""
	default:
		return true
	}
}

func podIsBestEffort(pod *corev1.Pod) bool {
	switch pod.Status.QOSClass {
	case corev1.PodQOSBestEffort:
		return true
	case corev1.PodQOSBurstable, corev1.PodQOSGuaranteed:
		return false
	}
	if pod.Spec.Resources != nil && containerHasCPUOrMemory(*pod.Spec.Resources) {
		return false
	}
	check := func(c corev1.Container) bool {
		return containerHasCPUOrMemory(c.Resources)
	}
	for _, c := range pod.Spec.InitContainers {
		if check(c) {
			return false
		}
	}
	for _, c := range pod.Spec.Containers {
		if check(c) {
			return false
		}
	}
	return true
}

func containerHasCPUOrMemory(res corev1.ResourceRequirements) bool {
	if q, ok := res.Requests[corev1.ResourceCPU]; ok && !q.IsZero() {
		return true
	}
	if q, ok := res.Requests[corev1.ResourceMemory]; ok && !q.IsZero() {
		return true
	}
	if q, ok := res.Limits[corev1.ResourceCPU]; ok && !q.IsZero() {
		return true
	}
	if q, ok := res.Limits[corev1.ResourceMemory]; ok && !q.IsZero() {
		return true
	}
	return false
}

// quotaHardUsed resolves a ResourceQuota hard/used pair, preferring the
// requests.* name and falling back to the cpu/memory alias.
func quotaHardUsed(quota corev1.ResourceQuota, preferred, alias corev1.ResourceName) (hard, used resource.Quantity, ok bool) {
	hard, hasHard := quota.Status.Hard[preferred]
	if !hasHard {
		hard, hasHard = quota.Status.Hard[alias]
	}
	used, hasUsed := quota.Status.Used[preferred]
	if !hasUsed {
		used, hasUsed = quota.Status.Used[alias]
	}
	return hard, used, hasHard && hasUsed
}

// positiveQuotaDeltas is the CPU and memory increase checkQuotaHeadroom
// compares against quota headroom. Decreases are zero: they do not
// consume headroom, and reserving them would free quota the apiserver
// has not released yet.
func positiveQuotaDeltas(current, target corev1.ResourceRequirements) (cpuMilli, memBytes, cpuLimMilli, memLimBytes int64) {
	if d := target.Requests.Cpu().MilliValue() - current.Requests.Cpu().MilliValue(); d > 0 {
		cpuMilli = d
	}
	if d := target.Requests.Memory().Value() - current.Requests.Memory().Value(); d > 0 {
		memBytes = d
	}
	if target.Limits != nil {
		if d := target.Limits.Cpu().MilliValue() - current.Limits.Cpu().MilliValue(); d > 0 {
			cpuLimMilli = d
		}
		if d := target.Limits.Memory().Value() - current.Limits.Memory().Value(); d > 0 {
			memLimBytes = d
		}
	}
	return cpuMilli, memBytes, cpuLimMilli, memLimBytes
}

// applyQuotaUsedDelta adds delta to each quota's Used entry. CPU deltas
// are millicores. Memory deltas are bytes. The key matches quotaHardUsed:
// requests.* when that Used entry exists, otherwise the cpu/memory alias.
// Limit quotas use limits.cpu and limits.memory only.
func applyQuotaUsedDelta(quotas []corev1.ResourceQuota, cpuMilli, memBytes, cpuLimMilli, memLimBytes int64) {
	for i := range quotas {
		used := quotas[i].Status.Used
		addQuotaUsed(used, corev1.ResourceRequestsCPU, corev1.ResourceCPU, cpuMilli, true)
		addQuotaUsed(used, corev1.ResourceRequestsMemory, corev1.ResourceMemory, memBytes, false)
		addQuotaUsed(used, corev1.ResourceLimitsCPU, "", cpuLimMilli, true)
		addQuotaUsed(used, corev1.ResourceLimitsMemory, "", memLimBytes, false)
	}
}

func addQuotaUsed(used corev1.ResourceList, preferred, alias corev1.ResourceName, delta int64, milli bool) {
	if len(used) == 0 || delta == 0 {
		return
	}
	key := preferred
	qty, ok := used[preferred]
	if !ok && alias != "" {
		qty, ok = used[alias]
		key = alias
	}
	if !ok {
		return
	}
	if milli {
		next := qty.MilliValue() + delta
		if next < 0 {
			next = 0
		}
		used[key] = *resource.NewMilliQuantity(next, resource.DecimalSI)
		return
	}
	next := qty.Value() + delta
	if next < 0 {
		next = 0
	}
	used[key] = *resource.NewQuantity(next, resource.BinarySI)
}

// tryReserveQuota checks LimitRange and ResourceQuota headroom and, when
// the increase fits, adds it to the in-memory quota snapshot. That
// snapshot is shared by every pod resized in the cycle. Reserving before
// UpdateResize keeps a later container from being sent after an earlier
// apply in this cycle already consumed the headroom. Call refundQuota
// with the same resources when that resize does not stay applied.
func tryReserveQuota(checks *resizePreChecks, current, target corev1.ResourceRequirements) error {
	return tryReserveQuotaForPod(checks, nil, "", false, current, target)
}

// tryReserveQuotaForPod reserves the change in the pod's quota charge.
// A nil pod reserves the single-container increase.
func tryReserveQuotaForPod(checks *resizePreChecks, pod *corev1.Pod, container string, inPlace bool, current, target corev1.ResourceRequirements) error {
	if checks == nil {
		return nil
	}
	checks.quotaMu.Lock()
	defer checks.quotaMu.Unlock()
	if err := checkQuotaForPod(checks.limitRanges, checks.quotas, pod, container, inPlace, current, target); err != nil {
		return err
	}
	cpu, mem, cpuLim, memLim, scopePod := podQuotaCharge(pod, container, inPlace, current, target)
	applyQuotaUsedDeltaForPod(checks.quotas, scopePod, cpu, mem, cpuLim, memLim)
	return nil
}

// refundQuotaCharged removes a reservation recorded before the pod
// object was overwritten. scopePod is the planned pod from that
// reservation, and the four amounts are the charge that was added.
func refundQuotaCharged(checks *resizePreChecks, scopePod *corev1.Pod, cpuMilli, memBytes, cpuLimMilli, memLimBytes int64) {
	if checks == nil {
		return
	}
	checks.quotaMu.Lock()
	defer checks.quotaMu.Unlock()
	applyQuotaUsedDeltaForPod(checks.quotas, scopePod, -cpuMilli, -memBytes, -cpuLimMilli, -memLimBytes)
}

// refundQuota removes a reservation made by tryReserveQuota.
func refundQuota(checks *resizePreChecks, current, target corev1.ResourceRequirements) {
	refundQuotaForPod(checks, nil, "", false, current, target)
}

// refundQuotaForPod removes a reservation made by tryReserveQuotaForPod.
func refundQuotaForPod(checks *resizePreChecks, pod *corev1.Pod, container string, inPlace bool, current, target corev1.ResourceRequirements) {
	if checks == nil {
		return
	}
	checks.quotaMu.Lock()
	defer checks.quotaMu.Unlock()
	cpu, mem, cpuLim, memLim := quotaIncreaseForPod(pod, container, inPlace, current, target)
	applyQuotaUsedDeltaForPod(checks.quotas, pod, -cpu, -mem, -cpuLim, -memLim)
}

func applyQuotaUsedDeltaForPod(quotas []corev1.ResourceQuota, pod *corev1.Pod, cpuMilli, memBytes, cpuLimMilli, memLimBytes int64) {
	for i := range quotas {
		if pod != nil && !quotaAppliesToPod(quotas[i], pod) {
			continue
		}
		applyQuotaUsedDelta(quotas[i:i+1], cpuMilli, memBytes, cpuLimMilli, memLimBytes)
	}
}

// resourcesIncreaseRequests reports whether target raises CPU or memory
// requests relative to current.
func resourcesIncreaseRequests(current, target corev1.ResourceRequirements) bool {
	if target.Requests.Cpu().MilliValue() > current.Requests.Cpu().MilliValue() {
		return true
	}
	return target.Requests.Memory().Value() > current.Requests.Memory().Value()
}

func resourcesIncreaseLimits(current, target corev1.ResourceRequirements) bool {
	if target.Limits.Cpu().MilliValue() > current.Limits.Cpu().MilliValue() {
		return true
	}
	return target.Limits.Memory().Value() > current.Limits.Memory().Value()
}

// markLatestCycleReverted marks history entries from the most recent resize
// cycle as reverted. It walks the history in reverse and marks all matching
// entries whose timestamp equals the first (newest) match. Entries from
// earlier resize cycles (different timestamps) are left untouched, preventing
// consecutiveReverts from being inflated by a single revert event.
func latestHistoryIsReverted(history []attunev1alpha1.ResizeHistoryEntry, workload, container string) bool {
	if workload == "" || container == "" {
		return false
	}
	for i := len(history) - 1; i >= 0; i-- {
		h := history[i]
		if h.Workload != workload || h.Container != container {
			continue
		}
		if h.Resource == "template" || h.Method == "TemplatePersistence" {
			continue
		}
		return h.Result == attunev1alpha1.ResizeResultReverted
	}
	return false
}

func markLatestCycleReverted(history []attunev1alpha1.ResizeHistoryEntry, workload, container, reason string) {
	for i := len(history) - 1; i >= 0; i-- {
		h := history[i]
		if h.Workload != workload || h.Container != container {
			continue
		}
		if h.Resource == "template" || h.Method == "TemplatePersistence" {
			continue
		}
		if h.Result == attunev1alpha1.ResizeResultReverted {
			return
		}
		break
	}
	var matched bool
	var matchTS time.Time
	for i := len(history) - 1; i >= 0; i-- {
		h := &history[i]
		if h.Workload == workload && h.Container == container &&
			(h.Result == attunev1alpha1.ResizeResultSuccess || h.Result == attunev1alpha1.ResizeResultFailed) {
			if !matched {
				matchTS = h.Timestamp.Time
				matched = true
			}
			if h.Timestamp.Time.Equal(matchTS) {
				h.Result = attunev1alpha1.ResizeResultReverted
				h.Reason = reason
			} else {
				break // older cycle
			}
		} else if matched {
			break
		}
	}
}

// markLatestCycleFailed marks the newest Success cycle for this container
// as Failed. A later successful revert can still flip that cycle to
// Reverted. A newest Failed or Reverted row is left as-is so an older
// Success cycle is not rewritten.
func markLatestCycleFailed(history []attunev1alpha1.ResizeHistoryEntry, workload, container, reason string) {
	for i := len(history) - 1; i >= 0; i-- {
		h := history[i]
		if h.Workload != workload || h.Container != container {
			continue
		}
		if h.Resource == "template" || h.Method == "TemplatePersistence" {
			continue
		}
		if h.Result == attunev1alpha1.ResizeResultFailed || h.Result == attunev1alpha1.ResizeResultReverted {
			return
		}
		break
	}
	var matched bool
	var matchTS time.Time
	for i := len(history) - 1; i >= 0; i-- {
		h := &history[i]
		if h.Workload == workload && h.Container == container && h.Result == attunev1alpha1.ResizeResultSuccess {
			if !matched {
				matchTS = h.Timestamp.Time
				matched = true
			}
			if h.Timestamp.Time.Equal(matchTS) {
				h.Result = attunev1alpha1.ResizeResultFailed
				h.Reason = reason
			} else {
				break
			}
		} else if matched {
			break
		}
	}
}

// consecutiveReverts returns the number of consecutive reverted entries at the
// end of the resize history (policy-wide, for tests and degraded-rate helpers).
func consecutiveReverts(history []attunev1alpha1.ResizeHistoryEntry) int {
	return consecutiveRevertsForWorkload(history, "")
}

// consecutiveRevertsForWorkload counts trailing revert cycles for one
// workload, skipping other apps. Empty workload uses the whole history.
// CPU and memory rows from one resize share a timestamp and count once.
// A zero timestamp stays one row, matching history fixtures that omit it.
func consecutiveRevertsForWorkload(history []attunev1alpha1.ResizeHistoryEntry, workload string) int {
	count := 0
	var cycleWorkload, cycleContainer string
	var cycleTS time.Time
	haveCycle := false
	for i := len(history) - 1; i >= 0; i-- {
		h := history[i]
		if workload != "" && h.Workload != workload {
			continue
		}
		if h.Result != attunev1alpha1.ResizeResultReverted {
			break
		}
		if haveCycle && !h.Timestamp.IsZero() &&
			h.Workload == cycleWorkload && h.Container == cycleContainer &&
			h.Timestamp.Time.Equal(cycleTS) {
			continue
		}
		count++
		cycleWorkload = h.Workload
		cycleContainer = h.Container
		cycleTS = h.Timestamp.Time
		haveCycle = true
	}
	return count
}

// maxConsecutiveReverts is the highest per-workload trailing revert streak.
func maxConsecutiveReverts(history []attunev1alpha1.ResizeHistoryEntry) int {
	if len(history) == 0 {
		return 0
	}
	seen := map[string]struct{}{}
	max := 0
	for i := range history {
		w := history[i].Workload
		if _, ok := seen[w]; ok {
			continue
		}
		seen[w] = struct{}{}
		if n := consecutiveRevertsForWorkload(history, w); n > max {
			max = n
		}
	}
	return max
}

// statusEqualIgnoringHeartbeat is true when two statuses match except
// LastReconcileTime, condition LastTransitionTime, and per-container
// LastUpdated. Used to skip a no-op status write on a converged reconcile.
func statusEqualIgnoringHeartbeat(a, b attunev1alpha1.AttunePolicyStatus) bool {
	ac := a.DeepCopy()
	bc := b.DeepCopy()
	ac.LastReconcileTime = nil
	bc.LastReconcileTime = nil
	for i := range ac.Conditions {
		ac.Conditions[i].LastTransitionTime = metav1.Time{}
	}
	for i := range bc.Conditions {
		bc.Conditions[i].LastTransitionTime = metav1.Time{}
	}
	stripRecommendationClocks(ac.Recommendations)
	stripRecommendationClocks(bc.Recommendations)
	return apiequality.Semantic.DeepEqual(ac, bc)
}

func stripRecommendationClocks(recs []attunev1alpha1.WorkloadRecommendation) {
	for i := range recs {
		for j := range recs[i].Containers {
			recs[i].Containers[j].LastUpdated = metav1.Time{}
		}
	}
}

// updateStatusWithRetry performs a status update with up to 4 attempts
// (3 retries + 1 final) on conflict. On each conflict it re-fetches the
// policy, keeps this reconcile's status, and appends fetched history rows
// that were not in that snapshot. Workloads.Resized is the distinct
// successful in-place workloads in cycleResizeHistory plus delta rows
// from this reconcile. Identity ignores timestamp, result, and reason, so
// a revert already in the snapshot is not appended again. An earlier hour
// stays in history and does not raise the count. Not the length of
// retained history, and not a stale lifetime count.
// Resizing is recomputed after the merge so a retry cannot persist
// Resized >= 1 with Idle or CooldownActive chosen while the count was 0.
// Degraded is recomputed from the merged tail. The pre-write condition
// still describes the snapshot window.
// A status that only differs by LastReconcileTime is left unwritten.
func (r *AttunePolicyReconciler) updateStatusWithRetry(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	key types.NamespacedName,
	cycleResizeHistory []attunev1alpha1.ResizeHistoryEntry,
	cooldownActive bool,
	cycleStart time.Time,
) error {
	var stored attunev1alpha1.AttunePolicy
	if err := r.Get(ctx, key, &stored); err != nil {
		return err
	}
	if statusEqualIgnoringHeartbeat(stored.Status, policy.Status) {
		return nil
	}

	const maxRetries = 3
	logger := log.FromContext(ctx)
	// Diff every retry against this reconcile's snapshot. Diffing against
	// the already merged status drops the previous delta from Resized.
	original := policy.Status.DeepCopy()

	for attempt := range maxRetries {
		err := r.writeStatusKeepingSpec(ctx, policy)
		if err == nil {
			return nil
		}
		if !apierrors.IsConflict(err) {
			return err
		}

		logger.Info("Status update conflict, retrying", "attempt", attempt+1, "maxRetries", maxRetries)
		if fetchErr := r.takeStoredMetaAfterConflict(ctx, key, policy); fetchErr != nil {
			return fetchErr
		}
		fetchedHistory := append([]attunev1alpha1.ResizeHistoryEntry{}, policy.Status.ResizeHistory...)
		restored := original.DeepCopy()
		policy.Status = *restored
		delta := resizeHistoryDelta(original.ResizeHistory, fetchedHistory)
		base := append([]attunev1alpha1.ResizeHistoryEntry{}, original.ResizeHistory...)
		policy.Status.ResizeHistory = appendHistory(base, delta, maxHistoryEntries)
		policy.Status.Workloads.Resized = successfulInPlaceWorkloadCount(cycleResizeHistory, cycleDeltaForCount(delta, cycleStart))
		pending := policy.Status.Workloads.WithRecommendations - policy.Status.Workloads.Resized
		if pending < 0 {
			pending = 0
		}
		policy.Status.Workloads.Pending = pending
		// Recompute after Resized changes. The condition chosen before
		// the first write still describes the pre-merge count.
		r.setResizingCondition(policy, cooldownActive)
		// The merged tail can add or drop reverts. Degraded was chosen
		// from the pre-merge window.
		r.setDegradedCondition(policy)
	}
	return r.writeStatusKeepingSpec(ctx, policy)
}

// newSafetyMonitor creates a safety.Monitor with optional throttle checking
// if the metrics collector supports it, and optional SLO guardrail checking
// if the policy has SLO guardrails configured.
func (r *AttunePolicyReconciler) newSafetyMonitor(logger logr.Logger, collector rsmetrics.MetricsCollector, guardrails ...[]attunev1alpha1.SLOGuardrail) *safety.Monitor {
	return r.newSafetyMonitorIn(context.Background(), logger, nil, collector, guardrails...)
}

func (r *AttunePolicyReconciler) newSafetyMonitorIn(ctx context.Context, logger logr.Logger, policy *attunev1alpha1.AttunePolicy, collector rsmetrics.MetricsCollector, guardrails ...[]attunev1alpha1.SLOGuardrail) *safety.Monitor {
	monitor := safety.NewMonitor(r.Clientset, logger)
	monitor.AllowInPlaceMemoryDecrease = r.AllowInPlaceMemoryLimitDecrease
	if tc, ok := collector.(safety.ThrottleChecker); ok {
		// RateLimitedCollector always satisfies ThrottleChecker, but the
		// inner collector may not support throttle queries (e.g. Datadog,
		// CloudWatch). Check before registering to avoid false safety
		// clearance from the silent 0.0 return.
		register := true
		if rl, ok := collector.(*rsmetrics.RateLimitedCollector); ok && !rl.SupportsThrottle() {
			register = false
			logger.V(1).Info("Throttle safety check disabled: metrics backend does not support CPU throttle queries")
		}
		if register {
			monitor.WithThrottleChecker(tc, safety.DefaultThrottleThreshold)
		}
	}
	if len(guardrails) == 0 || len(guardrails[0]) == 0 {
		return monitor
	}
	mode := r.sloAuthMode(ctx, collector)
	if mode == safety.SLOAuthSkip || !rsmetrics.CollectorSupportsSLO(collector) {
		if !rsmetrics.CollectorSupportsSLO(collector) {
			logger.V(1).Info("SLO guardrails are not evaluated for this metrics source")
		}
		return monitor
	}
	if sq, ok := collector.(safety.SLOQuerier); ok {
		monitor.WithSLOChecker(sq, guardrails[0])
		if mode == safety.SLOAuthEnforceNamespace && policy != nil {
			monitor.SetSLOAuth(mode, policy.Namespace)
		}
	}
	return monitor
}

// appendUnique appends value to the slice if it is not already present.
func appendUnique(slice []string, value string) []string {
	if slices.Contains(slice, value) {
		return slice
	}
	return append(slice, value)
}

// autoRevertEnabled returns true when the policy's AutoRevert setting is nil
// (defaulting to true) or explicitly set to true.
func autoRevertEnabled(s *attunev1alpha1.UpdateStrategy) bool {
	return s == nil || s.AutoRevert == nil || *s.AutoRevert
}

// floorObservationMinute raises a positive sub-minute period to 1m.
// Callers pass only durations they already know are positive. Zero stays
// unset so a later canary period or the 5m default can still apply.
func floorObservationMinute(d time.Duration) time.Duration {
	if d > 0 && d < time.Minute {
		return time.Minute
	}
	return d
}

// getObservationPeriod returns the safety observation period using the
// precedence: safetyObservationPeriod > canary.observationPeriod > default (5m).
// A zero duration is unset. A positive sub-minute duration is raised to 1m.
func getObservationPeriod(policy *attunev1alpha1.AttunePolicy) time.Duration {
	if policy == nil || policy.Spec.UpdateStrategy == nil {
		return defaultObservationPeriod
	}
	if policy.Spec.UpdateStrategy.SafetyObservationPeriod != nil && policy.Spec.UpdateStrategy.SafetyObservationPeriod.Duration > 0 {
		return floorObservationMinute(policy.Spec.UpdateStrategy.SafetyObservationPeriod.Duration)
	}
	if policy.Spec.UpdateStrategy.Canary != nil && policy.Spec.UpdateStrategy.Canary.ObservationPeriod.Duration > 0 {
		return floorObservationMinute(policy.Spec.UpdateStrategy.Canary.ObservationPeriod.Duration)
	}
	return defaultObservationPeriod
}

// scaleControlledLimits scales CPU and memory limits proportionally when the
// policy's ControlledValues is RequestsAndLimits. This avoids duplicating the
// ControlledValues resolution logic across prometheus.go and vpa.go.
func scaleControlledLimits(policy *attunev1alpha1.AttunePolicy, rec *attunev1alpha1.ContainerRecommendation, currentCPUReq, currentCPULim, currentMemReq, currentMemLim resource.Quantity) {
	if rec == nil {
		return
	}
	cpuCfg := attunev1alpha1.ResourceConfig{}
	memCfg := attunev1alpha1.ResourceConfig{}
	if policy != nil {
		cpuCfg, memCfg = attunev1alpha1.EffectiveContainerResources(policy, rec.Name)
	}
	cpuControlled := attunev1alpha1.ControlledRequestsOnly
	if cpuCfg.ControlledValues != nil {
		cpuControlled = *cpuCfg.ControlledValues
	}
	memControlled := attunev1alpha1.ControlledRequestsOnly
	if memCfg.ControlledValues != nil {
		memControlled = *memCfg.ControlledValues
	}
	if cpuControlled == attunev1alpha1.ControlledRequestsAndLimits {
		rec.Recommended.CPULimit = scaleLimits(corev1.ResourceCPU, currentCPUReq, currentCPULim, rec.Recommended.CPURequest, limitMultiplierRatio(cpuCfg.LimitMultiplier))
	}
	if memControlled == attunev1alpha1.ControlledRequestsAndLimits {
		rec.Recommended.MemoryLimit = scaleLimits(corev1.ResourceMemory, currentMemReq, currentMemLim, rec.Recommended.MemoryRequest, limitMultiplierRatio(memCfg.LimitMultiplier))
	}
}

// newContainerRecommendation initializes a ContainerRecommendation with current
// resources copied into both Current and Recommended. The Recommended values
// serve as defaults that are overwritten by the CPU/memory engine outputs.
// This is shared between the Prometheus and VPA recommendation paths.
func newContainerRecommendation(container corev1.Container, dataPoints int32, confidence float64, now time.Time) attunev1alpha1.ContainerRecommendation {
	currentCPUReq := container.Resources.Requests.Cpu().DeepCopy()
	currentCPULim := container.Resources.Limits.Cpu().DeepCopy()
	currentMemReq := container.Resources.Requests.Memory().DeepCopy()
	currentMemLim := container.Resources.Limits.Memory().DeepCopy()

	return attunev1alpha1.ContainerRecommendation{
		Name:       container.Name,
		DataPoints: dataPoints,
		Confidence: confidence,
		LastUpdated: metav1.Time{
			Time: now,
		},
		Current: attunev1alpha1.ResourceValues{
			CPURequest:    currentCPUReq,
			CPULimit:      currentCPULim,
			MemoryRequest: currentMemReq,
			MemoryLimit:   currentMemLim,
		},
		Recommended: attunev1alpha1.ResourceValues{
			CPURequest:    currentCPUReq.DeepCopy(),
			CPULimit:      currentCPULim.DeepCopy(),
			MemoryRequest: currentMemReq.DeepCopy(),
			MemoryLimit:   currentMemLim.DeepCopy(),
		},
	}
}

// setRecommendationGauges updates Prometheus gauges for the recommendation.
func setRecommendationGauges(namespace, workloadName, containerName string, rec *attunev1alpha1.ContainerRecommendation) {
	operatormetrics.RecommendationCPU.WithLabelValues(namespace, workloadName, containerName).Set(float64(rec.Recommended.CPURequest.MilliValue()) / 1000.0)
	operatormetrics.RecommendationMemory.WithLabelValues(namespace, workloadName, containerName).Set(float64(rec.Recommended.MemoryRequest.Value()))
	operatormetrics.Confidence.WithLabelValues(namespace, workloadName, containerName).Set(rec.Confidence)
}

// decreaseHold is the request allowDecrease must not go below. The
// workload template is stale after an in-place resize, so a higher live
// request on any pod wins.
func decreaseHold(template resource.Quantity, pods []corev1.Pod, container string, res corev1.ResourceName) resource.Quantity {
	hold := template
	for i := range pods {
		c := findContainerByName(&pods[i], container)
		if c == nil || c.Resources.Requests == nil {
			continue
		}
		q, ok := c.Resources.Requests[res]
		if !ok {
			continue
		}
		if q.Cmp(hold) > 0 {
			hold = q
		}
	}
	return hold
}

// enforceAllowDecrease clamps a recommendation to the current value when
// decreases are not allowed. It emits a DecreaseSuppressed event and
// updates the explanation. Returns the (possibly clamped) recommendation.
func (r *AttunePolicyReconciler) enforceAllowDecrease(
	allowDecrease bool,
	rec resource.Quantity,
	current resource.Quantity,
	explain *recommendation.RecommendationExplanation,
	policy *attunev1alpha1.AttunePolicy,
	containerName string,
	resourceType string,
) resource.Quantity {
	if allowDecrease || rec.Cmp(current) >= 0 {
		return rec
	}
	unclamped := rec.String()
	if r.Recorder != nil {
		r.Recorder.Eventf(policy, nil, corev1.EventTypeNormal, "DecreaseSuppressed", "recommend",
			"%s decrease blocked by allowDecrease=false for container %s (current: %s)",
			resourceType, containerName, current.String())
	}
	clamped := current.DeepCopy()
	explain.Final = clamped.DeepCopy()
	explain.FinalAdjustment = fmt.Sprintf("%s decrease from %s to %s blocked by allowDecrease=false",
		resourceType, current.String(), unclamped)
	return clamped
}

// suppressOOMDecrease puts a lowered OOM publish back when memory
// decreases are blocked. The baseline is the workload template, or the
// highest in-hold pod memory request when that is higher. The explanation
// keeps the oomBump note and records the same allowDecrease skip a normal
// recommendation uses. A request that is not lower is left alone, so a
// later limit multiplier can still raise a Guaranteed pod above maxAllowed.
func (r *AttunePolicyReconciler) suppressOOMDecrease(
	policy *attunev1alpha1.AttunePolicy,
	containerName string,
	rec *attunev1alpha1.ContainerRecommendation,
	explanation *attunev1alpha1.ContainerRecommendationExplanation,
	pods []corev1.Pod,
	now time.Time,
) {
	if r == nil || rec == nil {
		return
	}
	_, memOK := containerDecreaseAllowed(policy, containerName)
	baseline := rec.Current.MemoryRequest
	if live, ok := maxInHoldLiveMemory(pods, containerName, now); ok && live.Cmp(baseline) > 0 {
		baseline = live
	}
	if memOK || rec.Recommended.MemoryRequest.Cmp(baseline) >= 0 {
		return
	}
	prior := ""
	if explanation != nil && explanation.Memory != nil {
		prior = explanation.Memory.FinalAdjustment
	}
	var memExplain recommendation.RecommendationExplanation
	clamped := r.enforceAllowDecrease(false, rec.Recommended.MemoryRequest, baseline, &memExplain, policy, containerName, "memory")
	rec.Recommended.MemoryRequest = clamped
	note := appendNote(prior, memExplain.FinalAdjustment)
	if explanation == nil {
		return
	}
	// Keep the estimator fields. Replacing the whole object would drop
	// the percentile and bounds that were already recorded.
	if explanation.Memory == nil {
		explanation.Memory = toAPIRecommendationExplanation(memExplain)
	}
	explanation.Memory.FinalAdjustment = note
	explanation.Memory.Final = memExplain.Final
}
