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

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/log"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
	"github.com/attune-io/attune/internal/operatormetrics"
	"github.com/attune-io/attune/internal/resize"
)

type appliedEnvelopeCtxKey struct{}

func withAppliedEnvelope(ctx context.Context, env *corev1.ResourceRequirements) context.Context {
	if env == nil {
		return ctx
	}
	return context.WithValue(ctx, appliedEnvelopeCtxKey{}, env.DeepCopy())
}

func appliedEnvelopeFrom(ctx context.Context) *corev1.ResourceRequirements {
	env, _ := ctx.Value(appliedEnvelopeCtxKey{}).(*corev1.ResourceRequirements)
	return env
}

// shrinkPodEnvelopes returns true when a later reconcile should run within
// a minute because a shrink is waiting on an in-flight resize.
func (r *AttunePolicyReconciler) shrinkPodEnvelopes(ctx context.Context, policy *attunev1alpha1.AttunePolicy, podsByWorkload map[string][]corev1.Pod) bool {
	if r == nil || policy == nil || !r.inPlacePodLevelResources() || r.Clientset == nil {
		return false
	}
	wait := false
	seen := map[string]struct{}{}
	for _, pods := range podsByWorkload {
		for i := range pods {
			pod := &pods[i]
			key := pod.Namespace + "/" + pod.Name
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			if r.shrinkOneEnvelope(ctx, policy, pod) {
				wait = true
			}
		}
	}
	return wait
}

func (r *AttunePolicyReconciler) shrinkOneEnvelope(ctx context.Context, policy *attunev1alpha1.AttunePolicy, listed *corev1.Pod) bool {
	logger := log.FromContext(ctx)
	if listed == nil || listed.Name == "" {
		return false
	}
	if r.resizeConfirmBlocksPod(ctx, policy, listed) {
		return false
	}
	if submitted := resizeCycleSubmittedPod(ctx, listed); submitted != nil {
		requestsOnlyCPU := resourceControlledRequestsOnly(policy, corev1.ResourceCPU)
		requestsOnlyMem := resourceControlledRequestsOnly(policy, corev1.ResourceMemory)
		// The listed pod is still the pre-resize object. Slack appears only
		// on the spec this reconcile wrote, so the one-minute wait is decided
		// from that copy. The shrink itself waits for a later reconcile.
		if resize.ShrinkEnvelope(submitted, baselineOrLive(submitted), requestsOnlyCPU, requestsOnlyMem) != nil {
			return true
		}
		return false
	}
	fresh, err := r.Clientset.CoreV1().Pods(listed.Namespace).Get(ctx, listed.Name, metav1.GetOptions{})
	if err != nil || fresh == nil || fresh.Spec.Resources == nil {
		return false
	}
	requestsOnlyCPU := resourceControlledRequestsOnly(policy, corev1.ResourceCPU)
	requestsOnlyMem := resourceControlledRequestsOnly(policy, corev1.ResourceMemory)
	// Infeasible is not a second /resize. Outstanding waits a minute; do not
	// backfill a baseline from an envelope the kubelet has not finished.
	if resize.IsResizeInfeasible(fresh) {
		return false
	}
	if resize.ResizeApplyOutstanding(fresh) {
		if resize.ShrinkEnvelope(fresh, baselineOrLive(fresh), requestsOnlyCPU, requestsOnlyMem) != nil {
			return true
		}
		return false
	}
	if fresh.Annotations[resize.AnnotationEnvelopeBaseline] == "" {
		r.backfillEnvelopeAnnotations(ctx, fresh)
		return false
	}
	baseline, err := resize.ParseEnvelopeBaseline(fresh.Annotations)
	if err != nil {
		logger.Info("skipping envelope shrink: baseline annotation does not parse",
			"pod", fresh.Name, "namespace", fresh.Namespace, "error", err.Error())
		return false
	}
	if r.noteForeignEnvelope(ctx, fresh, baseline) {
		return false
	}
	last, lastErr := resize.ParseEnvelopeLastWritten(fresh.Annotations)
	if lastErr != nil {
		logger.Info("skipping envelope shrink: last-written annotation does not parse",
			"pod", fresh.Name, "namespace", fresh.Namespace, "error", lastErr.Error())
		return false
	}
	if last == nil {
		resize.StampEnvelopeLastWritten(fresh, fresh.Spec.Resources)
		if err := r.patchEnvelopeAnnotations(ctx, fresh); err != nil {
			logger.Error(err, "Failed to record envelope last-written", "pod", fresh.Name)
			return false
		}
	}
	var shrunk *corev1.ResourceRequirements
	var beforeReq *corev1.ResourceRequirements
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		live, getErr := r.Clientset.CoreV1().Pods(fresh.Namespace).Get(ctx, fresh.Name, metav1.GetOptions{})
		if getErr != nil {
			return getErr
		}
		base, parseErr := resize.ParseEnvelopeBaseline(live.Annotations)
		if parseErr != nil || base == nil {
			shrunk = nil
			return nil
		}
		next := resize.ShrinkEnvelope(live, base, requestsOnlyCPU, requestsOnlyMem)
		if next == nil {
			shrunk = nil
			return nil
		}
		updated := live.DeepCopy()
		updated.Spec.Resources = next
		_, updateErr := r.Clientset.CoreV1().Pods(live.Namespace).UpdateResize(ctx, live.Name, updated, metav1.UpdateOptions{})
		if updateErr != nil {
			if apierrors.IsInvalid(updateErr) {
				logger.Info("envelope shrink rejected", "pod", live.Name, "namespace", live.Namespace, "reason", "below-sum", "error", updateErr.Error())
				shrunk = nil
				return nil
			}
			return updateErr
		}
		if live.Spec.Resources != nil {
			beforeReq = live.Spec.Resources.DeepCopy()
		}
		shrunk = next
		fresh = updated
		return nil
	})
	if err != nil {
		logger.Error(err, "Failed to shrink pod envelope", "pod", listed.Name, "namespace", listed.Namespace)
		return false
	}
	if shrunk == nil {
		return false
	}
	clearEnvelopeLastWritten(fresh)
	resize.StampEnvelopeLastWritten(fresh, shrunk)
	if err := r.patchEnvelopeAnnotations(ctx, fresh); err != nil {
		logger.Error(err, "Failed to record shrunk envelope", "pod", fresh.Name)
	}
	r.recordEnvelopeShrunk(ctx, policy, listed, beforeReq, shrunk)
	return false
}

func baselineOrLive(pod *corev1.Pod) *corev1.ResourceRequirements {
	if pod == nil {
		return nil
	}
	base, err := resize.ParseEnvelopeBaseline(pod.Annotations)
	if err != nil || base == nil {
		return pod.Spec.Resources
	}
	return base
}

func (r *AttunePolicyReconciler) backfillEnvelopeAnnotations(ctx context.Context, pod *corev1.Pod) {
	if pod == nil || pod.Spec.Resources == nil {
		return
	}
	resize.StampEnvelopeBaseline(pod, pod.Spec.Resources)
	resize.StampEnvelopeLastWritten(pod, pod.Spec.Resources)
	if err := r.patchEnvelopeAnnotations(ctx, pod); err != nil {
		log.FromContext(ctx).Error(err, "Failed to backfill envelope baseline", "pod", pod.Name, "namespace", pod.Namespace)
	}
}

// noteForeignEnvelope raises the baseline when some other writer increased
// the envelope above both last-written and the baseline. It does not shrink.
func (r *AttunePolicyReconciler) noteForeignEnvelope(ctx context.Context, pod *corev1.Pod, baseline *corev1.ResourceRequirements) bool {
	last, err := resize.ParseEnvelopeLastWritten(pod.Annotations)
	if err != nil || last == nil || baseline == nil || pod.Spec.Resources == nil {
		return false
	}
	live := pod.Spec.Resources
	if !liveRequestAboveBaselineAndLast(live, last, baseline) {
		return false
	}
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	for _, key := range envelopeBaselineKeys {
		delete(pod.Annotations, key)
	}
	clearEnvelopeLastWritten(pod)
	resize.StampEnvelopeBaseline(pod, live)
	resize.StampEnvelopeLastWritten(pod, live)
	if err := r.patchEnvelopeAnnotations(ctx, pod); err != nil {
		log.FromContext(ctx).Error(err, "Failed to raise envelope baseline", "pod", pod.Name)
	}
	return true
}

func liveRequestAboveBaselineAndLast(live, last, baseline *corev1.ResourceRequirements) bool {
	if live == nil || last == nil || baseline == nil {
		return false
	}
	for _, res := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		lq, lok := live.Requests[res]
		aq, aok := last.Requests[res]
		bq, bok := baseline.Requests[res]
		if lok && aok && bok && lq.Cmp(aq) > 0 && lq.Cmp(bq) > 0 {
			return true
		}
	}
	return false
}

var envelopeBaselineKeys = []string{
	resize.AnnotationEnvelopeBaseline,
	resize.AnnotationEnvelopeBaselineCPURequest,
	resize.AnnotationEnvelopeBaselineMemoryRequest,
	resize.AnnotationEnvelopeBaselineCPULimit,
	resize.AnnotationEnvelopeBaselineMemoryLimit,
}

func clearEnvelopeLastWritten(pod *corev1.Pod) {
	if pod == nil || pod.Annotations == nil {
		return
	}
	delete(pod.Annotations, resize.AnnotationEnvelopeLastCPURequest)
	delete(pod.Annotations, resize.AnnotationEnvelopeLastMemoryRequest)
	delete(pod.Annotations, resize.AnnotationEnvelopeLastCPULimit)
	delete(pod.Annotations, resize.AnnotationEnvelopeLastMemoryLimit)
}

func (r *AttunePolicyReconciler) patchEnvelopeAnnotations(ctx context.Context, pod *corev1.Pod) error {
	if pod == nil {
		return errors.New("pod is nil")
	}
	anns := map[string]any{}
	for _, key := range []string{
		resize.AnnotationEnvelopeBaseline,
		resize.AnnotationEnvelopeBaselineCPURequest,
		resize.AnnotationEnvelopeBaselineMemoryRequest,
		resize.AnnotationEnvelopeBaselineCPULimit,
		resize.AnnotationEnvelopeBaselineMemoryLimit,
		resize.AnnotationEnvelopeLastCPURequest,
		resize.AnnotationEnvelopeLastMemoryRequest,
		resize.AnnotationEnvelopeLastCPULimit,
		resize.AnnotationEnvelopeLastMemoryLimit,
	} {
		if pod.Annotations[key] == "" {
			// Drop a limit key the new envelope no longer has.
			anns[key] = nil
			continue
		}
		anns[key] = pod.Annotations[key]
	}
	if len(anns) == 0 {
		return nil
	}
	return r.patchMergeAnnotations(ctx, pod, anns)
}

func (r *AttunePolicyReconciler) recordEnvelopeShrunk(ctx context.Context, policy *attunev1alpha1.AttunePolicy, pod *corev1.Pod, before, shrunk *corev1.ResourceRequirements) {
	if pod == nil || policy == nil || shrunk == nil || shrunk.Requests == nil {
		return
	}
	logger := log.FromContext(ctx)
	logger.Info("shrunk pod envelope", "pod", pod.Name, "namespace", pod.Namespace,
		"cpu", shrunk.Requests.Cpu().String(), "memory", shrunk.Requests.Memory().String())
	for _, item := range []struct {
		name string
		res  corev1.ResourceName
	}{
		{"cpu", corev1.ResourceCPU},
		{"memory", corev1.ResourceMemory},
	} {
		var prev corev1.ResourceList
		if before != nil {
			prev = before.Requests
		}
		old, _ := prev[item.res]
		next, ok := shrunk.Requests[item.res]
		if ok && next.Cmp(old) < 0 {
			operatormetrics.EnvelopeShrunkTotal.WithLabelValues(policy.Namespace, policy.Name, item.name).Inc()
		}
	}
	if r.Recorder != nil {
		r.Recorder.Eventf(policy, nil, corev1.EventTypeNormal, "EnvelopeShrunk", "resize",
			"Lowered pod-level requests on %s/%s to the baseline floor", pod.Namespace, pod.Name)
	}
}

func resizeConfirmBlocksPod(policy *attunev1alpha1.AttunePolicy, pod *corev1.Pod) bool {
	return confirmBlocksPod(context.Background(), nil, policy, pod)
}

func (r *AttunePolicyReconciler) resizeConfirmBlocksPod(ctx context.Context, policy *attunev1alpha1.AttunePolicy, pod *corev1.Pod) bool {
	return confirmBlocksPod(ctx, r, policy, pod)
}

func confirmBlocksPod(ctx context.Context, r *AttunePolicyReconciler, policy *attunev1alpha1.AttunePolicy, pod *corev1.Pod) bool {
	entries, ok := loadConfirmEntries(ctx, r, policy)
	if !ok || pod == nil {
		return !ok
	}
	for _, e := range entries {
		if e.Namespace == pod.Namespace && e.Name == pod.Name {
			return true
		}
	}
	return false
}

func (r *AttunePolicyReconciler) stampBoostEnvelope(ctx context.Context, pre *corev1.Pod, results []resize.ResizeResult) {
	if r == nil || r.Client == nil || pre == nil || len(results) == 0 {
		return
	}
	// Stamp from the pod already in hand. A clientset Get here would sit
	// between ResizePod and the refetch, and a failed refetch must stay
	// the signal that the write landed but the follow-up read did not.
	fresh := pre.DeepCopy()
	before := map[string]string{}
	for k, v := range fresh.Annotations {
		before[k] = v
	}
	basis := pre.DeepCopy()
	if results[0].PreRaisePodResources != nil {
		basis.Spec.Resources = results[0].PreRaisePodResources.DeepCopy()
	}
	stampResizeEnvelopeAnnotations(fresh, basis, before, results[0].AppliedPodResources)
	if err := r.patchEnvelopeAnnotations(ctx, fresh); err != nil {
		log.FromContext(ctx).Error(err, "Failed to stamp boost envelope", "pod", pre.Name)
	}
}

func stampResizeEnvelopeAnnotations(fresh, pre *corev1.Pod, before map[string]string, applied *corev1.ResourceRequirements) {
	if fresh == nil {
		return
	}
	if fresh.Annotations == nil {
		fresh.Annotations = map[string]string{}
	}
	if before[resize.AnnotationEnvelopeBaseline] == "" && pre != nil && pre.Spec.Resources != nil {
		resize.StampEnvelopeBaseline(fresh, pre.Spec.Resources)
	}
	if applied == nil {
		applied = fresh.Spec.Resources
	}
	resize.StampEnvelopeLastWritten(fresh, applied)
}
