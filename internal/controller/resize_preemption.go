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
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
	"github.com/attune-io/attune/internal/operatormetrics"
	"github.com/attune-io/attune/internal/resize"
	pkgdefaults "github.com/attune-io/attune/pkg/defaults"
)

const (
	annotationResizeConfirmPending    = "attune.io/resize-confirm-pending"
	annotationPreemptionHoldCPUPrefix = "attune.io/resize-preemption-hold-cpu-"
	annotationPreemptionHoldMemPrefix = "attune.io/resize-preemption-hold-memory-"
	reasonResizePreemptionRefused     = "resize_preemption_refused"
	// resizeConfirmSlowLooks is the submitting Get plus two follow-ups.
	// After that, a stuck API waits out the observation period.
	resizeConfirmSlowLooks = 3
)

// errPreemptionNoWrite stops a conflict retry without UpdateResize once
// the pod is no longer Deferred or the request is back at the original.
var errPreemptionNoWrite = errors.New("resize preemption confirm: do not write")

type preemptionCtxKey struct{}

// resizeConfirmEntry is one in-flight grow. The annotation is the only
// wake-up: pod status does not enqueue the policy.
type resizeConfirmEntry struct {
	Namespace       string                       `json:"namespace"`
	Name            string                       `json:"name"`
	UID             types.UID                    `json:"uid,omitempty"`
	Container       string                       `json:"container"`
	Workload        string                       `json:"workload"`
	Original        corev1.ResourceRequirements  `json:"original"`
	Target          corev1.ResourceRequirements  `json:"target"`
	PreRaise        *corev1.ResourceRequirements `json:"preRaise,omitempty"`
	AppliedEnvelope *corev1.ResourceRequirements `json:"appliedEnvelope,omitempty"`
	RestartCount    int32                        `json:"restartCount,omitempty"`
	OOMStamp        string                       `json:"oomStamp,omitempty"`
	ResizedAt       time.Time                    `json:"resizedAt"`
	Looks           int                          `json:"looks"`
	Refused         bool                         `json:"refused,omitempty"`
}

type resizeConfirmBatch struct {
	mu      sync.Mutex
	entries []resizeConfirmEntry
}

func (b *resizeConfirmBatch) add(e resizeConfirmEntry) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.entries = append(b.entries, e)
}

func (b *resizeConfirmBatch) list() []resizeConfirmEntry {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]resizeConfirmEntry, len(b.entries))
	copy(out, b.entries)
	return out
}

func (r *AttunePolicyReconciler) contextWithPreemption(ctx context.Context, policy *attunev1alpha1.AttunePolicy) context.Context {
	on := r.schedulerResizePreemptionOn() && !pkgdefaults.AllowResizePreemption(policyUpdate(policy))
	return context.WithValue(ctx, preemptionCtxKey{}, on)
}

func preemptionRefusalFrom(ctx context.Context) bool {
	on, _ := ctx.Value(preemptionCtxKey{}).(bool)
	return on
}

func (r *AttunePolicyReconciler) schedulerResizePreemptionOn() bool {
	return r.Capabilities != nil && r.Capabilities.SchedulerResizePreemption
}

func policyUpdate(policy *attunev1alpha1.AttunePolicy) *attunev1alpha1.UpdateStrategy {
	if policy == nil {
		return nil
	}
	return policy.Spec.UpdateStrategy
}

func podPreemptNever(pod *corev1.Pod) bool {
	return pod != nil && pod.Spec.PreemptionPolicy != nil && *pod.Spec.PreemptionPolicy == corev1.PreemptNever
}

func nodeDisablesResizePreemption(node *corev1.Node) bool {
	return node != nil && node.Spec.PodPreemptionPolicy != nil && len(node.Spec.PodPreemptionPolicy.DisableResizePreemption) > 0
}

// resizePreemptionRefusalApplies is the opt-in gate. An unknown node fails
// closed: we cannot prove preemption is disabled there.
func (r *AttunePolicyReconciler) resizePreemptionRefusalApplies(ctx context.Context, policy *attunev1alpha1.AttunePolicy, pod *corev1.Pod) bool {
	if !r.schedulerResizePreemptionOn() || pkgdefaults.AllowResizePreemption(policyUpdate(policy)) {
		return false
	}
	if podPreemptNever(pod) {
		return false
	}
	if pod == nil || pod.Spec.NodeName == "" {
		return true
	}
	node := r.getNodeForResize(ctx, pod.Spec.NodeName)
	if node == nil || nodeDisablesResizePreemption(node) {
		return node == nil
	}
	return true
}

func preemptionUpperBound(ctx context.Context, pod *corev1.Pod, node *corev1.Node) bool {
	if !preemptionRefusalFrom(ctx) || podPreemptNever(pod) || nodeDisablesResizePreemption(node) {
		return false
	}
	return true
}

func resizeConfirmBlocks(policy *attunev1alpha1.AttunePolicy, pod *corev1.Pod, batch *resizeConfirmBatch) bool {
	if pod == nil {
		return false
	}
	if batch != nil {
		for _, e := range batch.list() {
			if e.Namespace == pod.Namespace && e.Name == pod.Name {
				return true
			}
		}
	}
	entries, ok := decodeResizeConfirm(policy)
	if !ok {
		return false
	}
	for _, e := range entries {
		if e.Namespace == pod.Namespace && e.Name == pod.Name {
			return true
		}
	}
	return false
}

type resizeCycleKey struct{}

// resizeCycleState is per Reconcile. It records pods that already got a
// container UpdateResize, and a confirm-annotation patch that did not land.
type resizeCycleState struct {
	mu         sync.Mutex
	confirmErr error
	submitted  map[string]struct{}
}

func withResizeCycle(ctx context.Context) context.Context {
	return context.WithValue(ctx, resizeCycleKey{}, &resizeCycleState{})
}

func resizeCycleFrom(ctx context.Context) *resizeCycleState {
	st, _ := ctx.Value(resizeCycleKey{}).(*resizeCycleState)
	return st
}

func noteResizeSubmitted(ctx context.Context, pod *corev1.Pod) {
	st := resizeCycleFrom(ctx)
	if st == nil || pod == nil || pod.Name == "" {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.submitted == nil {
		st.submitted = map[string]struct{}{}
	}
	st.submitted[pod.Namespace+"/"+pod.Name] = struct{}{}
}

func resizeCycleSubmitted(ctx context.Context, pod *corev1.Pod) bool {
	st := resizeCycleFrom(ctx)
	if st == nil || pod == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	_, ok := st.submitted[pod.Namespace+"/"+pod.Name]
	return ok
}

func noteConfirmStoreErr(ctx context.Context, err error) {
	st := resizeCycleFrom(ctx)
	if st == nil || err == nil {
		return
	}
	st.mu.Lock()
	st.confirmErr = err
	st.mu.Unlock()
}

func resizeCycleErr(ctx context.Context) error {
	st := resizeCycleFrom(ctx)
	if st == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.confirmErr
}

// observeSubmittedResize runs the one Get after UpdateResize. Success is
// not recorded here. A Deferred increase is reverted before tracking is written.
func (r *AttunePolicyReconciler) observeSubmittedResize(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	pod *corev1.Pod,
	containerRec attunev1alpha1.ContainerRecommendation,
	workloadName string,
	now metav1.Time,
	results []resize.ResizeResult,
	restartCount int32,
	oomStamp string,
	batch *resizeConfirmBatch,
) ([]attunev1alpha1.ResizeHistoryEntry, resizeOutcome) {
	entry := resizeConfirmFromResults(pod, containerRec.Name, workloadName, now, results, restartCount, oomStamp)
	logger := log.FromContext(ctx)
	fresh, err := r.fetchLivePodForResize(ctx, pod)
	if err != nil || fresh == nil {
		logger.Info("resize confirm Get failed; keeping the pending entry", "pod", pod.Name, "error", err)
		entry.Looks = 1
		batch.add(entry)
		return nil, resizeOutcomeConfirmPending
	}
	if resize.IsResizeDeferred(fresh) && requestAboveOriginal(fresh, entry) {
		restored, wrote, revErr := r.revertUnconfirmedGrow(ctx, entry, true)
		if revErr != nil {
			logger.Error(revErr, "Failed to revert deferred grow", "pod", pod.Name, "container", entry.Container)
		}
		if wrote {
			entry.Refused = true
			hist := r.recordPreemptionRefused(ctx, policy, entry, now.Time)
			if restored {
				return hist, resizeOutcomeNone
			}
			entry.Looks = 1
			batch.add(entry)
			return hist, resizeOutcomeConfirmPending
		}
	}
	entry.Looks = 1
	batch.add(entry)
	return nil, resizeOutcomeConfirmPending
}

func resizeConfirmFromResults(
	pod *corev1.Pod,
	container, workload string,
	now metav1.Time,
	results []resize.ResizeResult,
	restartCount int32,
	oomStamp string,
) resizeConfirmEntry {
	entry := resizeConfirmEntry{
		Namespace:    pod.Namespace,
		Name:         pod.Name,
		UID:          pod.UID,
		Container:    container,
		Workload:     workload,
		RestartCount: restartCount,
		OOMStamp:     oomStamp,
		ResizedAt:    now.Time,
	}
	if pod.Spec.Resources != nil {
		entry.PreRaise = pod.Spec.Resources.DeepCopy()
	}
	if len(results) > 0 {
		entry.Original = *results[0].PreResizeContainer.DeepCopy()
		entry.Target = *results[0].AppliedContainer.DeepCopy()
		if results[0].PreRaisePodResources != nil {
			entry.PreRaise = results[0].PreRaisePodResources.DeepCopy()
		}
		if results[0].AppliedPodResources != nil {
			entry.AppliedEnvelope = results[0].AppliedPodResources.DeepCopy()
		}
	}
	if len(entry.Original.Requests) == 0 && pod != nil {
		if c := findContainerByName(pod, container); c != nil {
			entry.Original = *c.Resources.DeepCopy()
		}
	}
	return entry
}

// reconcileResizeConfirm reads pending grows before the cooldown gate.
// It returns history to append and whether a not-Deferred success was recorded.
func (r *AttunePolicyReconciler) reconcileResizeConfirm(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	workloads []client.Object,
) ([]attunev1alpha1.ResizeHistoryEntry, bool) {
	logger := log.FromContext(ctx)
	entries, ok := decodeResizeConfirm(policy)
	if !ok {
		logger.Info("resize confirm annotation is unreadable; waiting out the observation period")
		return nil, false
	}
	if len(entries) == 0 || r.Clientset == nil {
		return nil, false
	}
	var keep []resizeConfirmEntry
	var history []attunev1alpha1.ResizeHistoryEntry
	confirmed := false
	now := r.now()
	for _, entry := range entries {
		entry.Looks++
		if !confirmEntryInPolicyNamespace(policy, entry) {
			continue
		}
		fresh, err := r.Clientset.CoreV1().Pods(entry.Namespace).Get(ctx, entry.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			logger.Error(err, "resize confirm Get failed", "pod", entry.Name, "namespace", entry.Namespace)
			keep = append(keep, entry)
			continue
		}
		if !r.confirmEntryMatchesPod(entry, fresh, workloads) {
			continue
		}
		if !r.resizePreemptionRefusalApplies(ctx, policy, fresh) {
			if !resize.IsResizeDeferred(fresh) && requestMatchesTarget(fresh, entry) {
				if r.recordConfirmSuccess(ctx, policy, fresh, entry, &history) {
					confirmed = true
					continue
				}
				keep = append(keep, entry)
			}
			continue
		}
		if !requestAboveOriginal(fresh, entry) {
			if r.finishPreemptionEnvelope(ctx, entry) {
				continue
			}
			keep = append(keep, entry)
			continue
		}
		deferred := resize.IsResizeDeferred(fresh)
		if !deferred && requestMatchesTarget(fresh, entry) {
			if r.recordConfirmSuccess(ctx, policy, fresh, entry, &history) {
				confirmed = true
				continue
			}
			keep = append(keep, entry)
			continue
		}
		// InProgress is not a safe time to write. A Deferred clear during
		// the retry also skips the write; the next reconcile decides.
		if !deferred && resize.ResizeApplyOutstanding(fresh) {
			keep = append(keep, entry)
			continue
		}
		restored, wrote, revErr := r.revertUnconfirmedGrow(ctx, entry, deferred)
		if revErr != nil {
			logger.Error(revErr, "Failed to revert unconfirmed grow", "pod", entry.Name)
			keep = append(keep, entry)
			continue
		}
		if wrote && !entry.Refused {
			entry.Refused = true
			history = append(history, r.recordPreemptionRefused(ctx, policy, entry, now)...)
			r.refundPreemptionRate(policy, entry)
		}
		if restored {
			continue
		}
		keep = append(keep, entry)
	}
	if err := r.writeResizeConfirmEntries(ctx, policy, keep); err != nil {
		logger.Error(err, "Failed to update resize confirm annotation")
		noteConfirmStoreErr(ctx, err)
	}
	return history, confirmed
}

func confirmEntryInPolicyNamespace(policy *attunev1alpha1.AttunePolicy, entry resizeConfirmEntry) bool {
	return policy != nil && entry.Namespace == policy.Namespace && entry.Name != "" && entry.Container != ""
}

func (r *AttunePolicyReconciler) confirmEntryMatchesPod(entry resizeConfirmEntry, pod *corev1.Pod, workloads []client.Object) bool {
	if pod == nil || pod.Namespace != entry.Namespace || pod.Name != entry.Name {
		return false
	}
	if pod.UID != entry.UID {
		return false
	}
	return r.podSelectedByWorkloads(pod, workloads)
}

func (r *AttunePolicyReconciler) podSelectedByWorkloads(pod *corev1.Pod, workloads []client.Object) bool {
	if pod == nil {
		return false
	}
	for _, w := range workloads {
		if w == nil {
			continue
		}
		if ns := w.GetNamespace(); ns != "" && ns != pod.Namespace {
			continue
		}
		sel, err := r.podSelector(w)
		if err != nil || sel == nil || sel.Empty() {
			continue
		}
		if sel.Matches(labels.Set(pod.Labels)) {
			return true
		}
	}
	return false
}

func (r *AttunePolicyReconciler) recordConfirmSuccess(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	fresh *corev1.Pod,
	entry resizeConfirmEntry,
	history *[]attunev1alpha1.ResizeHistoryEntry,
) bool {
	if err := r.confirmResizeSuccess(ctx, policy, fresh, entry); err != nil {
		log.FromContext(ctx).Error(err, "resize confirm success tracking failed", "pod", entry.Name)
		return false
	}
	*history = append(*history, preemptionSuccessHistory(metav1.NewTime(entry.ResizedAt), entry)...)
	prev, prevWL := resizeStamp(policy, entry.Workload)
	if err := r.markResizeTime(ctx, policy, entry.Workload); err != nil {
		log.FromContext(ctx).Error(err, "Failed to stamp last-resize-time after resize confirm", "workload", entry.Workload)
		restoreResizeStamp(policy, entry.Workload, prev, prevWL)
		return false
	}
	r.startCanaryWatch(policy, entry.Name, entry.Workload)
	return true
}

func resizeStamp(policy *attunev1alpha1.AttunePolicy, workload string) (string, string) {
	if policy == nil || policy.Annotations == nil {
		return "", ""
	}
	return policy.Annotations[lastResizeAnnotation], policy.Annotations[lastResizeAnnotationKey(workload)]
}

func restoreResizeStamp(policy *attunev1alpha1.AttunePolicy, workload, prev, prevWL string) {
	if policy.Annotations == nil {
		policy.Annotations = map[string]string{}
	}
	restoreAnn(policy.Annotations, lastResizeAnnotation, prev)
	if workload != "" {
		restoreAnn(policy.Annotations, lastResizeAnnotationKey(workload), prevWL)
	}
}

func restoreAnn(anns map[string]string, key, prev string) {
	if prev == "" {
		delete(anns, key)
		return
	}
	anns[key] = prev
}

func (r *AttunePolicyReconciler) confirmResizeSuccess(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	live *corev1.Pod,
	entry resizeConfirmEntry,
) error {
	synth := syntheticConfirmPod(entry)
	rec := attunev1alpha1.ContainerRecommendation{Name: entry.Container}
	ctx = withAppliedEnvelope(ctx, entry.AppliedEnvelope)
	_, err := r.writeResizeTracking(ctx, synth, rec, policy.Name, entry.Workload, metav1.NewTime(entry.ResizedAt), entry.RestartCount, entry.OOMStamp)
	if err != nil {
		return err
	}
	for _, res := range []string{"cpu", "memory"} {
		operatormetrics.ResizeTotal.WithLabelValues(live.Namespace, entry.Workload, res, "success").Inc()
	}
	if r.Recorder != nil {
		r.Recorder.Eventf(policy, nil, corev1.EventTypeNormal, "Resized", "resize",
			"Resized %s/%s after the kubelet accepted the deferred check", entry.Workload, entry.Container)
	}
	return nil
}

func syntheticConfirmPod(entry resizeConfirmEntry) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      entry.Name,
			Namespace: entry.Namespace,
			UID:       entry.UID,
		},
		Spec: corev1.PodSpec{
			Resources: entry.PreRaise.DeepCopy(),
			Containers: []corev1.Container{{
				Name:      entry.Container,
				Resources: *entry.Original.DeepCopy(),
			}},
		},
	}
	return pod
}

func (r *AttunePolicyReconciler) revertUnconfirmedGrow(ctx context.Context, entry resizeConfirmEntry, requireDeferred bool) (restored, wrote bool, err error) {
	var intended *corev1.ResourceRequirements
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh, getErr := r.Clientset.CoreV1().Pods(entry.Namespace).Get(ctx, entry.Name, metav1.GetOptions{})
		if getErr != nil {
			return getErr
		}
		if !requestAboveOriginal(fresh, entry) {
			return errPreemptionNoWrite
		}
		if requireDeferred && !resize.IsResizeDeferred(fresh) {
			return errPreemptionNoWrite
		}
		if !requireDeferred && !resize.IsResizeDeferred(fresh) && requestMatchesTarget(fresh, entry) {
			return errPreemptionNoWrite
		}
		updated := fresh.DeepCopy()
		if c := findContainerByName(updated, entry.Container); c != nil {
			c.Resources = *entry.Original.DeepCopy()
		}
		intended = envelopeForPreemptionRevert(updated, entry)
		updated.Spec.Resources = intended
		_, updateErr := r.Clientset.CoreV1().Pods(entry.Namespace).UpdateResize(ctx, entry.Name, updated, metav1.UpdateOptions{})
		return updateErr
	})
	if errors.Is(err, errPreemptionNoWrite) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	wrote = true
	fresh, getErr := r.Clientset.CoreV1().Pods(entry.Namespace).Get(ctx, entry.Name, metav1.GetOptions{})
	if getErr != nil {
		return false, true, getErr
	}
	restored = !requestAboveOriginal(fresh, entry) && envelopeEqual(fresh.Spec.Resources, intended)
	return restored, true, nil
}

// finishPreemptionEnvelope writes the saved envelope once the container
// request is already back. It drops the confirm only after that write is
// visible. It does not record Success.
func (r *AttunePolicyReconciler) finishPreemptionEnvelope(ctx context.Context, entry resizeConfirmEntry) bool {
	var intended *corev1.ResourceRequirements
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh, getErr := r.Clientset.CoreV1().Pods(entry.Namespace).Get(ctx, entry.Name, metav1.GetOptions{})
		if getErr != nil {
			return getErr
		}
		if requestAboveOriginal(fresh, entry) {
			return errPreemptionNoWrite
		}
		intended = envelopeForPreemptionRevert(fresh, entry)
		if envelopeEqual(fresh.Spec.Resources, intended) {
			return nil
		}
		updated := fresh.DeepCopy()
		updated.Spec.Resources = intended
		_, updateErr := r.Clientset.CoreV1().Pods(entry.Namespace).UpdateResize(ctx, entry.Name, updated, metav1.UpdateOptions{})
		return updateErr
	})
	if errors.Is(err, errPreemptionNoWrite) || err != nil {
		return false
	}
	fresh, getErr := r.Clientset.CoreV1().Pods(entry.Namespace).Get(ctx, entry.Name, metav1.GetOptions{})
	if getErr != nil {
		return false
	}
	return !requestAboveOriginal(fresh, entry) && envelopeEqual(fresh.Spec.Resources, intended)
}

func envelopeForPreemptionRevert(pod *corev1.Pod, entry resizeConfirmEntry) *corev1.ResourceRequirements {
	if entry.PreRaise == nil {
		return nil
	}
	base := entry.PreRaise.DeepCopy()
	if pod == nil || pod.Annotations[resize.AnnotationOriginalPodResources] == "" {
		return base
	}
	snap := snapshotWithinPreRaise(pod.Annotations, base)
	if snap == nil {
		return base
	}
	return snap
}

// snapshotWithinPreRaise overlays snapshot quantities that are at or below
// the saved pre-raise envelope. A missing key keeps the pre-raise value.
// A quantity above pre-raise, or a parse error, discards the snapshot.
func snapshotWithinPreRaise(ann map[string]string, preRaise *corev1.ResourceRequirements) *corev1.ResourceRequirements {
	if preRaise == nil {
		return nil
	}
	out := preRaise.DeepCopy()
	type item struct {
		key     string
		request bool
		res     corev1.ResourceName
	}
	items := []item{
		{resize.AnnotationOriginalPodCPURequest, true, corev1.ResourceCPU},
		{resize.AnnotationOriginalPodMemoryRequest, true, corev1.ResourceMemory},
		{resize.AnnotationOriginalPodCPULimit, false, corev1.ResourceCPU},
		{resize.AnnotationOriginalPodMemoryLimit, false, corev1.ResourceMemory},
	}
	for _, it := range items {
		raw := ann[it.key]
		if raw == "" {
			continue
		}
		q, err := resource.ParseQuantity(raw)
		if err != nil {
			return nil
		}
		list := out.Requests
		if !it.request {
			list = out.Limits
		}
		have, ok := list[it.res]
		if !ok || q.Cmp(have) > 0 {
			return nil
		}
		if it.request {
			out.Requests[it.res] = q
		} else {
			out.Limits[it.res] = q
		}
	}
	return out
}

func (r *AttunePolicyReconciler) recordPreemptionRefused(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	entry resizeConfirmEntry,
	now time.Time,
) []attunev1alpha1.ResizeHistoryEntry {
	logger := log.FromContext(ctx)
	logger.Info("reverted deferred grow that can preempt other pods",
		"pod", entry.Name, "namespace", entry.Namespace, "container", entry.Container)
	operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name).Inc()
	if r.Recorder != nil {
		r.Recorder.Eventf(policy, nil, corev1.EventTypeWarning, "ResizePreemptionRefused", "resize",
			"Reverted the increase on %s/%s because a Deferred resize can evict lower-priority pods. Set updateStrategy.allowResizePreemption: true to leave it in place.",
			entry.Name, entry.Container)
	}
	r.writePreemptionHold(ctx, entry)
	for _, res := range []string{"cpu", "memory"} {
		operatormetrics.ResizeTotal.WithLabelValues(entry.Namespace, entry.Workload, res, "reverted").Inc()
	}
	return preemptionRevertedHistory(metav1.NewTime(now), entry)
}

func (r *AttunePolicyReconciler) writePreemptionHold(ctx context.Context, entry resizeConfirmEntry) {
	anns := map[string]any{}
	if q, ok := grownRequest(entry, corev1.ResourceCPU); ok {
		anns[preemptionHoldKey(annotationPreemptionHoldCPUPrefix, entry.Container)] = q.String()
	}
	if q, ok := grownRequest(entry, corev1.ResourceMemory); ok {
		anns[preemptionHoldKey(annotationPreemptionHoldMemPrefix, entry.Container)] = q.String()
	}
	if len(anns) == 0 {
		return
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: entry.Name, Namespace: entry.Namespace}}
	if err := r.patchMergeAnnotations(ctx, pod, anns); err != nil {
		log.FromContext(ctx).Error(err, "Failed to write resize preemption hold", "pod", entry.Name)
	}
}

func grownRequest(entry resizeConfirmEntry, res corev1.ResourceName) (resource.Quantity, bool) {
	tq, tok := entry.Target.Requests[res]
	if !tok {
		return resource.Quantity{}, false
	}
	oq, ook := entry.Original.Requests[res]
	if !ook {
		return tq, tq.Sign() > 0
	}
	if tq.Cmp(oq) <= 0 {
		return resource.Quantity{}, false
	}
	return tq, true
}

func preemptionHoldKey(prefix, container string) string {
	return prefix + container
}

func (r *AttunePolicyReconciler) clearPreemptionHold(ctx context.Context, pod *corev1.Pod, container string) {
	if pod == nil {
		return
	}
	cpuKey := preemptionHoldKey(annotationPreemptionHoldCPUPrefix, container)
	memKey := preemptionHoldKey(annotationPreemptionHoldMemPrefix, container)
	err := r.patchMergeAnnotations(ctx, pod, map[string]any{
		cpuKey: nil,
		memKey: nil,
	})
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to clear resize preemption hold", "pod", pod.Name)
		return
	}
	if pod.Annotations != nil {
		delete(pod.Annotations, cpuKey)
		delete(pod.Annotations, memKey)
	}
}

func (r *AttunePolicyReconciler) refundPreemptionRate(policy *attunev1alpha1.AttunePolicy, entry resizeConfirmEntry) {
	bucket := r.sharedIncreaseRateBucket(policy)
	if bucket == nil {
		return
	}
	cpu := requestGrowth(entry.Original.Requests, entry.Target.Requests, corev1.ResourceCPU)
	mem := requestGrowth(entry.Original.Requests, entry.Target.Requests, corev1.ResourceMemory)
	if cpu == 0 && mem == 0 {
		return
	}
	bucket.refund(cpu, mem)
}

func requestGrowth(from, to corev1.ResourceList, res corev1.ResourceName) int64 {
	tq, tok := to[res]
	if !tok {
		return 0
	}
	var delta int64
	fq, fok := from[res]
	if res == corev1.ResourceMemory {
		base := int64(0)
		if fok {
			base = fq.Value()
		}
		delta = tq.Value() - base
	} else {
		base := int64(0)
		if fok {
			base = fq.MilliValue()
		}
		delta = tq.MilliValue() - base
	}
	if delta < 0 {
		return 0
	}
	return delta
}

func (r *AttunePolicyReconciler) storeResizeConfirmBatch(ctx context.Context, policy *attunev1alpha1.AttunePolicy, batch *resizeConfirmBatch) error {
	added := batch.list()
	if len(added) == 0 {
		return nil
	}
	existing, ok := decodeResizeConfirm(policy)
	if !ok {
		existing = nil
	}
	merged := mergeResizeConfirm(existing, added)
	return r.writeResizeConfirmEntries(ctx, policy, merged)
}

func mergeResizeConfirm(existing, added []resizeConfirmEntry) []resizeConfirmEntry {
	out := append([]resizeConfirmEntry{}, existing...)
	for _, e := range added {
		replaced := false
		for i := range out {
			if out[i].Namespace == e.Namespace && out[i].Name == e.Name && out[i].Container == e.Container {
				out[i] = e
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, e)
		}
	}
	return out
}

func (r *AttunePolicyReconciler) writeResizeConfirmEntries(ctx context.Context, policy *attunev1alpha1.AttunePolicy, entries []resizeConfirmEntry) error {
	if policy.Annotations == nil {
		policy.Annotations = map[string]string{}
	}
	var raw any
	if len(entries) == 0 {
		delete(policy.Annotations, annotationResizeConfirmPending)
		raw = nil
	} else {
		encoded, err := json.Marshal(entries)
		if err != nil {
			return err
		}
		policy.Annotations[annotationResizeConfirmPending] = string(encoded)
		raw = string(encoded)
	}
	if r.Client == nil {
		return fmt.Errorf("writing resize confirm on %s/%s: no client", policy.Namespace, policy.Name)
	}
	payload, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]any{annotationResizeConfirmPending: raw},
		},
	})
	if err != nil {
		return err
	}
	toPatch := policy.DeepCopy()
	var last error
	for range 3 {
		if err := r.Patch(ctx, toPatch, client.RawPatch(types.MergePatchType, payload)); err != nil {
			last = err
			continue
		}
		var got attunev1alpha1.AttunePolicy
		if err := r.Get(ctx, client.ObjectKeyFromObject(policy), &got); err != nil {
			last = err
			continue
		}
		if confirmAnnotationStored(policy, &got) {
			return nil
		}
		last = fmt.Errorf("resize confirm annotation was not stored on %s/%s", policy.Namespace, policy.Name)
	}
	if last == nil {
		last = fmt.Errorf("resize confirm annotation was not stored on %s/%s", policy.Namespace, policy.Name)
	}
	return last
}

func confirmAnnotationStored(want, got *attunev1alpha1.AttunePolicy) bool {
	return confirmAnn(want, annotationResizeConfirmPending) == confirmAnn(got, annotationResizeConfirmPending)
}

func confirmAnn(obj *attunev1alpha1.AttunePolicy, key string) string {
	if obj == nil || obj.Annotations == nil {
		return ""
	}
	return obj.Annotations[key]
}

func decodeResizeConfirm(policy *attunev1alpha1.AttunePolicy) ([]resizeConfirmEntry, bool) {
	if policy == nil || policy.Annotations == nil {
		return nil, true
	}
	raw := policy.Annotations[annotationResizeConfirmPending]
	if raw == "" {
		return nil, true
	}
	var entries []resizeConfirmEntry
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, false
	}
	return entries, true
}

func resizeConfirmFast(policy *attunev1alpha1.AttunePolicy) (fast, slow bool) {
	entries, ok := decodeResizeConfirm(policy)
	if !ok {
		return false, true
	}
	if len(entries) == 0 {
		return false, false
	}
	for _, e := range entries {
		if e.Looks < resizeConfirmSlowLooks {
			return true, false
		}
	}
	return false, true
}

// applyResizeConfirmRequeue shortens the wait while a confirm entry is open.
// The 2 second wake is used even when autoRevert is false. After three looks
// the wait is the observation period, not the cooldown.
func applyResizeConfirmRequeue(requeueAfter time.Duration, policy *attunev1alpha1.AttunePolicy) time.Duration {
	fast, slow := resizeConfirmFast(policy)
	if fast && resize.ResizeConfirmTimeout < requeueAfter {
		return resize.ResizeConfirmTimeout
	}
	if slow {
		obs := getObservationPeriod(policy)
		if obs < requeueAfter {
			return obs
		}
	}
	return requeueAfter
}

func requestAboveOriginal(pod *corev1.Pod, entry resizeConfirmEntry) bool {
	c := findContainerByName(pod, entry.Container)
	if c == nil {
		return false
	}
	return quantityAbove(c.Resources.Requests, entry.Original.Requests, corev1.ResourceCPU) ||
		quantityAbove(c.Resources.Requests, entry.Original.Requests, corev1.ResourceMemory)
}

func quantityAbove(live, original corev1.ResourceList, res corev1.ResourceName) bool {
	lq, lok := live[res]
	if !lok {
		return false
	}
	oq, ook := original[res]
	if !ook {
		return lq.Sign() > 0
	}
	return lq.Cmp(oq) > 0
}

func requestMatchesTarget(pod *corev1.Pod, entry resizeConfirmEntry) bool {
	c := findContainerByName(pod, entry.Container)
	if c == nil {
		return false
	}
	return quantityMatch(c.Resources.Requests, entry.Target.Requests, corev1.ResourceCPU) &&
		quantityMatch(c.Resources.Requests, entry.Target.Requests, corev1.ResourceMemory)
}

func quantityMatch(live, want corev1.ResourceList, res corev1.ResourceName) bool {
	lq, lok := live[res]
	wq, wok := want[res]
	if !lok && !wok {
		return true
	}
	if !lok || !wok {
		return false
	}
	return lq.Equal(wq)
}

func envelopeEqual(live, saved *corev1.ResourceRequirements) bool {
	if live == nil && saved == nil {
		return true
	}
	if live == nil || saved == nil {
		return false
	}
	return resourceListEqualLocal(live.Requests, saved.Requests) && resourceListEqualLocal(live.Limits, saved.Limits)
}

func resourceListEqualLocal(a, b corev1.ResourceList) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || !av.Equal(bv) {
			return false
		}
	}
	return true
}

func preemptionRevertedHistory(now metav1.Time, entry resizeConfirmEntry) []attunev1alpha1.ResizeHistoryEntry {
	return []attunev1alpha1.ResizeHistoryEntry{
		preemptionHistoryRow(now, entry, "cpu", entry.Original.Requests, entry.Target.Requests, attunev1alpha1.ResizeResultReverted, reasonResizePreemptionRefused),
		preemptionHistoryRow(now, entry, "memory", entry.Original.Requests, entry.Target.Requests, attunev1alpha1.ResizeResultReverted, reasonResizePreemptionRefused),
	}
}

func preemptionSuccessHistory(now metav1.Time, entry resizeConfirmEntry) []attunev1alpha1.ResizeHistoryEntry {
	return []attunev1alpha1.ResizeHistoryEntry{
		preemptionHistoryRow(now, entry, "cpu", entry.Original.Requests, entry.Target.Requests, attunev1alpha1.ResizeResultSuccess, ""),
		preemptionHistoryRow(now, entry, "memory", entry.Original.Requests, entry.Target.Requests, attunev1alpha1.ResizeResultSuccess, ""),
	}
}

func preemptionHistoryRow(now metav1.Time, entry resizeConfirmEntry, res string, from, to corev1.ResourceList, result attunev1alpha1.ResizeResult, reason string) attunev1alpha1.ResizeHistoryEntry {
	name := corev1.ResourceCPU
	if res == "memory" {
		name = corev1.ResourceMemory
	}
	return attunev1alpha1.ResizeHistoryEntry{
		Timestamp: now,
		Workload:  entry.Workload,
		Container: entry.Container,
		Resource:  res,
		From:      quantityString(from, name),
		To:        quantityString(to, name),
		Method:    resize.MethodInPlace,
		Result:    result,
		Reason:    reason,
	}
}

func quantityString(list corev1.ResourceList, name corev1.ResourceName) string {
	q, ok := list[name]
	if !ok {
		return ""
	}
	return q.String()
}

func resizeHistoryReverted(entries []attunev1alpha1.ResizeHistoryEntry) bool {
	for _, e := range entries {
		if e.Result == attunev1alpha1.ResizeResultReverted {
			return true
		}
	}
	return false
}

func (r *AttunePolicyReconciler) preemptionDeferredSuffix(policy *attunev1alpha1.AttunePolicy, summary resizeBlockerSummary) string {
	if summary.DeferredCount == 0 || !r.schedulerResizePreemptionOn() || !pkgdefaults.AllowResizePreemption(policyUpdate(policy)) {
		return ""
	}
	msg := " The scheduler may evict lower-priority pods on that node to free capacity."
	if len(summary.DeferredPriorities) > 0 {
		msg += fmt.Sprintf(" priority=%d, victims must be lower.", summary.DeferredPriorities[0])
	}
	if summary.SchedulerEvaluated {
		msg += " SchedulerEvaluationCompleted with reason DeferredPodResize means the scheduler finished an evaluation, not that the resize was applied."
	}
	return msg
}

// preemptionHoldSkip reports whether a previous refusal still blocks this
// increase. A target strictly below the hold uses the normal fit check.
// When the allocated upper bound says the target fits, the hold is cleared.
func (r *AttunePolicyReconciler) preemptionHoldSkip(
	ctx context.Context,
	pod *corev1.Pod,
	container string,
	target corev1.ResourceRequirements,
	node *corev1.Node,
	checks *resizePreChecks,
) (bool, string) {
	holdCPU, hasCPU := parseHoldQuantity(pod, preemptionHoldKey(annotationPreemptionHoldCPUPrefix, container))
	holdMem, hasMem := parseHoldQuantity(pod, preemptionHoldKey(annotationPreemptionHoldMemPrefix, container))
	if !hasCPU && !hasMem {
		return false, ""
	}
	c := findContainerByName(pod, container)
	if c == nil {
		return false, ""
	}
	cpuBlocks := hasCPU && requestAtOrAboveHold(c.Resources.Requests, target.Requests, holdCPU, corev1.ResourceCPU)
	memBlocks := hasMem && requestAtOrAboveHold(c.Resources.Requests, target.Requests, holdMem, corev1.ResourceMemory)
	if !cpuBlocks && !memBlocks {
		return false, ""
	}
	if node == nil || len(node.Status.Allocatable) == 0 {
		return true, "resize preemption hold: node status unavailable"
	}
	planned := resize.PlannedPod(pod, container, target, r.inPlacePodLevelResources())
	totalCPU, totalMem := resize.PodRequestTotals(planned)
	nCPU, nMem, nErr := r.neighborRequestUpperBound(ctx, pod, checks)
	if nErr != nil {
		return true, "node neighbor list unavailable; skipping request increase"
	}
	if totalCPU+nCPU > node.Status.Allocatable.Cpu().MilliValue() || totalMem+nMem > node.Status.Allocatable.Memory().Value() {
		return true, "resize preemption hold: node free request budget still cannot fit this increase"
	}
	r.clearPreemptionHold(ctx, pod, container)
	return false, ""
}

func parseHoldQuantity(pod *corev1.Pod, key string) (resource.Quantity, bool) {
	if pod == nil || pod.Annotations == nil {
		return resource.Quantity{}, false
	}
	raw := pod.Annotations[key]
	if raw == "" {
		return resource.Quantity{}, false
	}
	q, err := resource.ParseQuantity(raw)
	if err != nil {
		return resource.Quantity{}, false
	}
	return q, true
}

func requestAtOrAboveHold(live, target corev1.ResourceList, hold resource.Quantity, res corev1.ResourceName) bool {
	tq, tok := target[res]
	if !tok {
		return false
	}
	lq, lok := live[res]
	if lok && tq.Cmp(lq) <= 0 {
		return false
	}
	if !lok && tq.Sign() <= 0 {
		return false
	}
	return tq.Cmp(hold) >= 0
}
