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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
	"github.com/attune-io/attune/internal/cluster"
	"github.com/attune-io/attune/internal/conflict"
	"github.com/attune-io/attune/internal/operatormetrics"
	"github.com/attune-io/attune/internal/resize"
)

func reviewPolicy(name string) *attunev1alpha1.AttunePolicy {
	policy := newTestPolicy(name, "default")
	policy.Finalizers = []string{finalizerName}
	policy.Spec.UpdateStrategy.Type = attunev1alpha1.UpdateTypeAuto
	policy.Spec.UpdateStrategy.AutoRevert = boolPtr(false)
	policy.Spec.UpdateStrategy.Cooldown = &metav1.Duration{Duration: time.Hour}
	return policy
}

func reviewResources(t *testing.T, cpu, mem, cpuLim, memLim string) corev1.ResourceRequirements {
	t.Helper()
	out := corev1.ResourceRequirements{Requests: corev1.ResourceList{}}
	if cpu != "" {
		out.Requests[corev1.ResourceCPU] = preemptionQty(t, cpu)
	}
	if mem != "" {
		out.Requests[corev1.ResourceMemory] = preemptionQty(t, mem)
	}
	if cpuLim != "" || memLim != "" {
		out.Limits = corev1.ResourceList{}
		if cpuLim != "" {
			out.Limits[corev1.ResourceCPU] = preemptionQty(t, cpuLim)
		}
		if memLim != "" {
			out.Limits[corev1.ResourceMemory] = preemptionQty(t, memLim)
		}
	}
	return out
}

func reviewGrowPod(t *testing.T, containerCPU, envelopeCPU string) *corev1.Pod {
	t.Helper()
	pod := newResizePod("api-server", containerCPU, "512Mi", "1000m", "1Gi")
	pod.Spec.Resources = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    preemptionQty(t, envelopeCPU),
			corev1.ResourceMemory: preemptionQty(t, "512Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    preemptionQty(t, "1000m"),
			corev1.ResourceMemory: preemptionQty(t, "1Gi"),
		},
	}
	return pod
}

func reviewDeferred(pod *corev1.Pod) {
	pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
		Type:   corev1.PodResizePending,
		Status: corev1.ConditionTrue,
		Reason: corev1.PodReasonDeferred,
	})
}

func reviewEntry(t *testing.T, pod *corev1.Pod, original, target string) resizeConfirmEntry {
	t.Helper()
	return resizeConfirmEntry{
		Namespace: pod.Namespace,
		Name:      pod.Name,
		UID:       pod.UID,
		Container: "main",
		Workload:  "api-server",
		Original:  reviewResources(t, original, "512Mi", "1000m", "1Gi"),
		Target:    reviewResources(t, target, "512Mi", "1000m", "1Gi"),
		PreRaise: &corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    preemptionQty(t, "200m"),
				corev1.ResourceMemory: preemptionQty(t, "512Mi"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    preemptionQty(t, "1000m"),
				corev1.ResourceMemory: preemptionQty(t, "1Gi"),
			},
		},
		ResizedAt: time.Now().Add(-time.Second),
	}
}

func reviewConfirmReconciler(t *testing.T, policy *attunev1alpha1.AttunePolicy, pod *corev1.Pod, extra ...runtime.Object) (*AttunePolicyReconciler, *kubefake.Clientset) {
	t.Helper()
	objs := []client.Object{policy, preemptionDeploy(), pod}
	csObjs := make([]runtime.Object, 0, 1+len(extra))
	csObjs = append(csObjs, pod.DeepCopy())
	for _, o := range extra {
		csObjs = append(csObjs, o)
		if co, ok := o.(client.Object); ok {
			objs = append(objs, co)
		}
	}
	r, _ := newReconcilerForReconcile(&mockCollector{}, objs...)
	cs := kubefake.NewSimpleClientset(csObjs...)
	r.Clientset = cs
	r.Capabilities = &cluster.Capabilities{
		Major:                     1,
		Minor:                     38,
		SchedulerResizePreemption: true,
		InPlacePodLevelResources:  true,
	}
	return r, cs
}

func TestResizeConfirmDropsForgedEntries(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		edit func(t *testing.T, policy *attunev1alpha1.AttunePolicy, pod *corev1.Pod, entry *resizeConfirmEntry)
	}{
		{name: "other-namespace", edit: func(_ *testing.T, _ *attunev1alpha1.AttunePolicy, _ *corev1.Pod, entry *resizeConfirmEntry) {
			entry.Namespace = "other"
		}},
		{name: "uid-mismatch", edit: func(_ *testing.T, _ *attunev1alpha1.AttunePolicy, pod *corev1.Pod, entry *resizeConfirmEntry) {
			pod.UID = "live"
			entry.UID = "old"
		}},
		{name: "not-selected", edit: func(_ *testing.T, _ *attunev1alpha1.AttunePolicy, pod *corev1.Pod, _ *resizeConfirmEntry) {
			pod.Labels = map[string]string{"app": "other"}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pod := reviewGrowPod(t, "800m", "800m")
			reviewDeferred(pod)
			policy := reviewPolicy("confirm-forge-" + tc.name)
			entry := reviewEntry(t, pod, "400m", "800m")
			tc.edit(t, policy, pod, &entry)
			require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
			r, cs := reviewConfirmReconciler(t, policy, pod)
			hist, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
			assert.False(t, confirmed)
			assert.Empty(t, hist)
			assert.Equal(t, 0, preemptionResizeUpdates(cs))
			assert.Empty(t, policy.Annotations[annotationResizeConfirmPending])
			live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
			if err == nil {
				assert.True(t, live.Spec.Containers[0].Resources.Requests.Cpu().Equal(preemptionQty(t, "800m")))
			}
		})
	}

	t.Run("not found", func(t *testing.T) {
		t.Parallel()
		pod := reviewGrowPod(t, "800m", "800m")
		policy := reviewPolicy("confirm-forge-missing")
		entry := reviewEntry(t, pod, "400m", "800m")
		require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
		r, _ := reviewConfirmReconciler(t, policy, pod)
		r.Clientset = kubefake.NewSimpleClientset()
		hist, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
		assert.False(t, confirmed)
		assert.Empty(t, hist)
		assert.Empty(t, policy.Annotations[annotationResizeConfirmPending])
	})
}

func TestResizeConfirmSnapshotCannotRaiseEnvelope(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		ann  map[string]string
	}{
		{name: "quantity above pre-raise", ann: map[string]string{
			resize.AnnotationOriginalPodResources:  "true",
			resize.AnnotationOriginalPodCPURequest: "9",
		}},
		{name: "marker without quantities", ann: map[string]string{
			resize.AnnotationOriginalPodResources: "true",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pod := reviewGrowPod(t, "800m", "800m")
			reviewDeferred(pod)
			pod.Annotations = tc.ann
			policy := reviewPolicy("confirm-snap")
			entry := reviewEntry(t, pod, "400m", "800m")
			require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
			r, cs := reviewConfirmReconciler(t, policy, pod)
			hist, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
			assert.False(t, confirmed)
			require.NotEmpty(t, hist)
			live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.True(t, live.Spec.Containers[0].Resources.Requests.Cpu().Equal(preemptionQty(t, "400m")))
			require.NotNil(t, live.Spec.Resources)
			assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "200m")), "got %s", live.Spec.Resources.Requests.Cpu().String())
		})
	}
}

func TestResizeConfirmNilPreRaiseKeepsEnvelope(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "800m", "800m")
	reviewDeferred(pod)
	policy := reviewPolicy("confirm-nil-preraise")
	entry := reviewEntry(t, pod, "400m", "800m")
	entry.PreRaise = nil
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	r, cs := reviewConfirmReconciler(t, policy, pod)
	_, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
	assert.False(t, confirmed)
	live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, live.Spec.Containers[0].Resources.Requests.Cpu().Equal(preemptionQty(t, "400m")))
	require.NotNil(t, live.Spec.Resources)
	assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "800m")), "got %s", live.Spec.Resources.Requests.Cpu().String())
}

func TestResizeConfirmSnapshotCoveringRequestRestoresPreRaise(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "500m", "500m")
	reviewDeferred(pod)
	pod.Annotations = map[string]string{
		resize.AnnotationOriginalPodResources:  "true",
		resize.AnnotationOriginalPodCPURequest: "500m",
	}
	policy := reviewPolicy("confirm-snap-cover")
	entry := reviewEntry(t, pod, "400m", "800m")
	entry.PreRaise.Requests[corev1.ResourceCPU] = preemptionQty(t, "800m")
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	r, cs := reviewConfirmReconciler(t, policy, pod)
	_, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
	assert.False(t, confirmed)
	live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, live.Spec.Resources)
	assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "800m")), "got %s", live.Spec.Resources.Requests.Cpu().String())
}

func TestResizeConfirmEnvelopeOnlyRestore(t *testing.T) {
	t.Parallel()
	for _, deferred := range []bool{true, false} {
		t.Run(fmt.Sprintf("deferred=%t", deferred), func(t *testing.T) {
			t.Parallel()
			pod := reviewGrowPod(t, "400m", "800m")
			if deferred {
				reviewDeferred(pod)
			}
			policy := reviewPolicy("confirm-env-only")
			entry := reviewEntry(t, pod, "400m", "800m")
			require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
			r, cs := reviewConfirmReconciler(t, policy, pod)
			hist, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
			assert.False(t, confirmed)
			require.NotEmpty(t, hist)
			assert.Equal(t, 1, revertedPairCount(hist, "api-server"))
			assert.Equal(t, "800m", revertFrom(hist, "api-server"))
			assert.Equal(t, "400m", revertTo(hist, "api-server"))
			assert.Equal(t, 1, preemptionResizeUpdates(cs))
			live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.True(t, live.Spec.Containers[0].Resources.Requests.Cpu().Equal(preemptionQty(t, "400m")))
			assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "200m")))
			stored := preemptionPod(t, r, pod.Name)
			assert.Empty(t, stored.Annotations[annotationResizedAt])
			assert.Empty(t, policy.Annotations[annotationResizeConfirmPending])
			assert.Empty(t, stored.Annotations[preemptionHoldKey(annotationPreemptionHoldCPUPrefix, "main")])
		})
	}
}

func TestResizeConfirmDropsSettledPartialGrow(t *testing.T) {
	t.Parallel()
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprintf("allow=%t", allow), func(t *testing.T) {
			t.Parallel()
			pod := reviewGrowPod(t, "700m", "800m")
			policy := reviewPolicy("confirm-partial")
			if allow {
				policy.Name = "confirm-partial-allow"
				policy.Spec.UpdateStrategy.AllowResizePreemption = boolPtr(true)
			}
			entry := reviewEntry(t, pod, "400m", "800m")
			entry.PreRaise.Requests[corev1.ResourceHugePagesPrefix+"2Mi"] = preemptionQty(t, "2Mi")
			require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
			r, cs := reviewConfirmReconciler(t, policy, pod)
			r.Client = mirrorBaselinePatchClient{Client: r.Client, cs: cs}
			hist, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
			assert.False(t, confirmed)
			assert.Empty(t, hist)
			assert.Equal(t, 0, preemptionResizeUpdates(cs))
			live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.True(t, live.Spec.Containers[0].Resources.Requests.Cpu().Equal(preemptionQty(t, "700m")))
			assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "800m")))
			stored := preemptionPod(t, r, pod.Name)
			assert.Empty(t, stored.Annotations[preemptionHoldKey(annotationPreemptionHoldCPUPrefix, "main")])
			assert.Equal(t, "200m", stored.Annotations[resize.AnnotationEnvelopeBaselineCPURequest])
			kept, ok := loadConfirmEntries(context.Background(), r, policy)
			require.True(t, ok)
			assert.Empty(t, kept)
			if allow {
				return
			}
			live.Annotations = stored.Annotations
			_, err = cs.CoreV1().Pods(pod.Namespace).Update(context.Background(), live, metav1.UpdateOptions{})
			require.NoError(t, err)
			cs.ClearActions()
			assert.False(t, r.shrinkOneEnvelope(context.Background(), policy, live))
			assert.Equal(t, 1, preemptionResizeUpdates(cs))
			after, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.True(t, after.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "700m")))
		})
	}
}

func TestResizeConfirmDropsOlderParsedBaseline(t *testing.T) {
	t.Parallel()
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprintf("allow=%t", allow), func(t *testing.T) {
			t.Parallel()
			pod := reviewGrowPod(t, "700m", "800m")
			older := &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    preemptionQty(t, "200m"),
					corev1.ResourceMemory: preemptionQty(t, "512Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    preemptionQty(t, "1000m"),
					corev1.ResourceMemory: preemptionQty(t, "1Gi"),
				},
			}
			resize.StampEnvelopeBaseline(pod, older)
			policy := reviewPolicy("confirm-older-base")
			if allow {
				policy.Name = "confirm-older-base-allow"
				policy.Spec.UpdateStrategy.AllowResizePreemption = boolPtr(true)
			}
			entry := reviewEntry(t, pod, "400m", "800m")
			entry.PreRaise.Requests[corev1.ResourceCPU] = preemptionQty(t, "800m")
			require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
			r, cs := reviewConfirmReconciler(t, policy, pod)
			hist, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
			assert.False(t, confirmed)
			assert.Empty(t, hist)
			assert.Equal(t, 0, preemptionResizeUpdates(cs))
			stored := preemptionPod(t, r, pod.Name)
			assert.Empty(t, stored.Annotations[preemptionHoldKey(annotationPreemptionHoldCPUPrefix, "main")])
			assert.Equal(t, "200m", stored.Annotations[resize.AnnotationEnvelopeBaselineCPURequest])
			assert.NotEqual(t, "800m", stored.Annotations[resize.AnnotationEnvelopeBaselineCPURequest])
			var saved attunev1alpha1.AttunePolicy
			require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}, &saved))
			assert.Empty(t, decodeConfirmStatus(&saved))
		})
	}
}

func TestResizeConfirmStampUnseenKeepsEntry(t *testing.T) {
	t.Parallel()
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprintf("allow=%t", allow), func(t *testing.T) {
			t.Parallel()
			pod := reviewGrowPod(t, "700m", "800m")
			policy := reviewPolicy("confirm-stamp-unseen")
			if allow {
				policy.Name = "confirm-stamp-unseen-allow"
				policy.Spec.UpdateStrategy.AllowResizePreemption = boolPtr(true)
			}
			entry := reviewEntry(t, pod, "400m", "800m")
			require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
			r, cs := reviewConfirmReconciler(t, policy, pod)
			r.Client = ignorePodPatchClient{Client: r.Client}
			hist, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
			assert.False(t, confirmed)
			assert.Empty(t, hist)
			assert.Equal(t, 0, preemptionResizeUpdates(cs))
			stored := preemptionPod(t, r, pod.Name)
			assert.Empty(t, stored.Annotations[preemptionHoldKey(annotationPreemptionHoldCPUPrefix, "main")])
			assert.Empty(t, stored.Annotations[resize.AnnotationEnvelopeBaseline])
			assert.NotEqual(t, "800m", stored.Annotations[resize.AnnotationEnvelopeBaselineCPURequest])
			live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Empty(t, live.Annotations[resize.AnnotationEnvelopeBaseline])
			var saved attunev1alpha1.AttunePolicy
			require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}, &saved))
			kept := decodeConfirmStatus(&saved)
			require.Len(t, kept, 1)
		})
	}
}

func TestResizeConfirmKeepsSettledMismatchUntilBaseline(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		allow       bool
		nilPreRaise bool
	}{
		{name: "refusal-patch-denied", allow: false},
		{name: "opt-in-patch-denied", allow: true},
		{name: "nil-pre-raise", nilPreRaise: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pod := reviewGrowPod(t, "700m", "800m")
			policy := reviewPolicy("confirm-keep-" + tc.name)
			if tc.allow {
				policy.Spec.UpdateStrategy.AllowResizePreemption = boolPtr(true)
			}
			entry := reviewEntry(t, pod, "400m", "800m")
			if tc.nilPreRaise {
				entry.PreRaise = nil
			}
			require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
			r, cs := reviewConfirmReconciler(t, policy, pod)
			if !tc.nilPreRaise {
				r.Client = denyPodPatchClient{Client: r.Client}
			}
			hist, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
			assert.False(t, confirmed)
			assert.Empty(t, hist)
			assert.Equal(t, 0, preemptionResizeUpdates(cs))
			stored := preemptionPod(t, r, pod.Name)
			assert.Empty(t, stored.Annotations[preemptionHoldKey(annotationPreemptionHoldCPUPrefix, "main")])
			assert.Empty(t, stored.Annotations[resize.AnnotationEnvelopeBaseline])
			assert.NotEqual(t, "800m", stored.Annotations[resize.AnnotationEnvelopeBaselineCPURequest])
			live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.NotEqual(t, "800m", live.Annotations[resize.AnnotationEnvelopeBaselineCPURequest])
			assert.True(t, live.Spec.Containers[0].Resources.Requests.Cpu().Equal(preemptionQty(t, "700m")))
			assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "800m")))
			var storedPolicy attunev1alpha1.AttunePolicy
			require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}, &storedPolicy))
			kept := decodeConfirmStatus(&storedPolicy)
			require.Len(t, kept, 1)
			assert.Equal(t, 1, kept[0].Looks)
			r.clearConfirmMemory(policy)
			blank := storedPolicy.DeepCopy()
			blank.Status.ResizeConfirmState = ""
			blank.Annotations = nil
			again, ok := loadConfirmEntries(context.Background(), r, blank)
			require.True(t, ok)
			require.Len(t, again, 1)
		})
	}
}

func TestResizeConfirmStatusFailureCountsSuccessOnce(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "800m", "800m")
	policy := reviewPolicy("confirm-status-once")
	entry := reviewEntry(t, pod, "400m", "800m")
	entry.Workload = "confirm-status-once"
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	r, _ := reviewConfirmReconciler(t, policy, pod)
	r.Client = &denyFirstStatusClient{Client: r.Client}
	cpuBefore, memBefore := confirmSuccessMetrics(pod.Namespace, entry.Workload)
	_, _ = r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
	key := types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}
	var stored attunev1alpha1.AttunePolicy
	require.NoError(t, r.Get(context.Background(), key, &stored))
	cpu, mem := successPairCount(stored.Status.ResizeHistory, entry.Workload)
	assert.Equal(t, 0, cpu)
	assert.Equal(t, 0, mem)
	assert.Contains(t, stored.Status.ResizeConfirmState, entry.Name)
	cpuNow, memNow := confirmSuccessMetrics(pod.Namespace, entry.Workload)
	assert.Equal(t, cpuBefore, cpuNow)
	assert.Equal(t, memBefore, memNow)

	_, confirmed := r.reconcileResizeConfirm(context.Background(), &stored, []client.Object{preemptionDeploy()})
	assert.True(t, confirmed)
	require.NoError(t, r.Get(context.Background(), key, &stored))
	cpu, mem = successPairCount(stored.Status.ResizeHistory, entry.Workload)
	assert.Equal(t, 1, cpu)
	assert.Equal(t, 1, mem)
	assert.Equal(t, "400m", successFrom(stored.Status.ResizeHistory, entry.Workload, "cpu"))
	assert.Equal(t, "800m", successTo(stored.Status.ResizeHistory, entry.Workload, "cpu"))
	assert.Empty(t, stored.Status.ResizeConfirmState)
	cpuNow, memNow = confirmSuccessMetrics(pod.Namespace, entry.Workload)
	assert.Equal(t, cpuBefore+1, cpuNow)
	assert.Equal(t, memBefore+1, memNow)

	_, _ = r.reconcileResizeConfirm(context.Background(), &stored, []client.Object{preemptionDeploy()})
	require.NoError(t, r.Get(context.Background(), key, &stored))
	cpu, mem = successPairCount(stored.Status.ResizeHistory, entry.Workload)
	assert.Equal(t, 1, cpu)
	assert.Equal(t, 1, mem)
	cpuNow, memNow = confirmSuccessMetrics(pod.Namespace, entry.Workload)
	assert.Equal(t, cpuBefore+1, cpuNow)
	assert.Equal(t, memBefore+1, memNow)
}

func TestResizeConfirmStatusFailureCountsRevertOnce(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "800m", "800m")
	reviewDeferred(pod)
	policy := reviewPolicy("confirm-revert-once")
	rate := preemptionQty(t, "1")
	policy.Spec.UpdateStrategy.MaxCPUIncreasePerMinute = &rate
	entry := reviewEntry(t, pod, "400m", "800m")
	entry.Workload = "confirm-revert-once"
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	r, cs := reviewConfirmReconciler(t, policy, pod)
	r.Client = &denyFirstStatusClient{Client: r.Client}
	bucket := r.sharedIncreaseRateBucket(policy)
	require.NotNil(t, bucket)
	require.True(t, bucket.tryDraw(400, 0, r.now()))
	assert.Equal(t, int64(600), bucket.cpu)
	before := promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name))
	_, _ = r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
	assert.Equal(t, 1, preemptionResizeUpdates(cs))
	key := types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}
	var stored attunev1alpha1.AttunePolicy
	require.NoError(t, r.Get(context.Background(), key, &stored))
	assert.Equal(t, 0, revertedPairCount(stored.Status.ResizeHistory, entry.Workload))
	assert.Contains(t, stored.Status.ResizeConfirmState, entry.Name)
	assert.Equal(t, before, promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name)))
	assert.Equal(t, int64(600), bucket.cpu)

	_, confirmed := r.reconcileResizeConfirm(context.Background(), &stored, []client.Object{preemptionDeploy()})
	assert.False(t, confirmed)
	require.NoError(t, r.Get(context.Background(), key, &stored))
	assert.Equal(t, 1, revertedPairCount(stored.Status.ResizeHistory, entry.Workload))
	assert.Equal(t, "800m", revertFrom(stored.Status.ResizeHistory, entry.Workload))
	assert.Equal(t, "400m", revertTo(stored.Status.ResizeHistory, entry.Workload))
	assert.Empty(t, stored.Status.ResizeConfirmState)
	assert.Equal(t, before+1, promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name)))
	assert.Equal(t, int64(1000), bucket.cpu)

	_, _ = r.reconcileResizeConfirm(context.Background(), &stored, []client.Object{preemptionDeploy()})
	require.NoError(t, r.Get(context.Background(), key, &stored))
	assert.Equal(t, 1, revertedPairCount(stored.Status.ResizeHistory, entry.Workload))
	assert.Equal(t, before+1, promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name)))
	assert.Equal(t, int64(1000), bucket.cpu)
}

func revertFrom(hist []attunev1alpha1.ResizeHistoryEntry, workload string) string {
	for _, h := range hist {
		if h.Workload == workload && h.Resource == "cpu" && h.Result == attunev1alpha1.ResizeResultReverted {
			return h.From
		}
	}
	return ""
}

func revertTo(hist []attunev1alpha1.ResizeHistoryEntry, workload string) string {
	for _, h := range hist {
		if h.Workload == workload && h.Resource == "cpu" && h.Result == attunev1alpha1.ResizeResultReverted {
			return h.To
		}
	}
	return ""
}

func TestLiveGetFailureDoesNotRestoreStaleConfirm(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "800m", "800m")
	reviewDeferred(pod)
	policy := reviewPolicy("confirm-stale-cache")
	require.NoError(t, writeEntriesForTest(policy, nil))
	r, cs := reviewConfirmReconciler(t, policy, pod)
	stale := policy.DeepCopy()
	entry := reviewEntry(t, pod, "400m", "800m")
	require.NoError(t, writeEntriesForTest(stale, []resizeConfirmEntry{entry}))
	r.clearConfirmMemory(policy)
	r.APIReader = failGetReader{}
	_, _ = r.reconcileResizeConfirm(context.Background(), stale, []client.Object{preemptionDeploy()})
	var saved attunev1alpha1.AttunePolicy
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}, &saved))
	assert.Empty(t, saved.Status.ResizeConfirmState)
	assert.Empty(t, saved.Annotations[annotationResizeConfirmPending])
	assert.Equal(t, 0, preemptionResizeUpdates(cs))
}

func TestResizeConfirmAnnotationFailureKeepsSuccessHistory(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "800m", "800m")
	policy := reviewPolicy("confirm-ann-history")
	entry := reviewEntry(t, pod, "400m", "800m")
	entry.Workload = "confirm-ann-history"
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	r, _ := reviewConfirmReconciler(t, policy, pod)
	r.Client = denyConfirmAnnotationClient{Client: r.Client}
	cpuBefore, memBefore := confirmSuccessMetrics(pod.Namespace, entry.Workload)
	_, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
	assert.True(t, confirmed)
	key := types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}
	var stored attunev1alpha1.AttunePolicy
	require.NoError(t, r.Get(context.Background(), key, &stored))
	cpu, mem := successPairCount(stored.Status.ResizeHistory, entry.Workload)
	assert.Equal(t, 1, cpu)
	assert.Equal(t, 1, mem)
	assert.Equal(t, "400m", successFrom(stored.Status.ResizeHistory, entry.Workload, "cpu"))
	assert.Equal(t, "800m", successTo(stored.Status.ResizeHistory, entry.Workload, "cpu"))
	assert.Empty(t, stored.Status.ResizeConfirmState)
	cpuNow, memNow := confirmSuccessMetrics(pod.Namespace, entry.Workload)
	assert.Equal(t, cpuBefore+1, cpuNow)
	assert.Equal(t, memBefore+1, memNow)

	_, _ = r.reconcileResizeConfirm(context.Background(), &stored, []client.Object{preemptionDeploy()})
	require.NoError(t, r.Get(context.Background(), key, &stored))
	cpu, mem = successPairCount(stored.Status.ResizeHistory, entry.Workload)
	assert.Equal(t, 1, cpu)
	assert.Equal(t, 1, mem)
	cpuNow, memNow = confirmSuccessMetrics(pod.Namespace, entry.Workload)
	assert.Equal(t, cpuBefore+1, cpuNow)
	assert.Equal(t, memBefore+1, memNow)
}

type countPolicyGets struct {
	client.Reader
	n int
}

func (c *countPolicyGets) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*attunev1alpha1.AttunePolicy); ok {
		c.n++
	}
	return c.Reader.Get(ctx, key, obj, opts...)
}

func TestReconcileResizeConfirmReadsPolicyOnce(t *testing.T) {
	t.Parallel()
	for _, memory := range []bool{false, true} {
		t.Run(fmt.Sprintf("memory=%t", memory), func(t *testing.T) {
			t.Parallel()
			pod := reviewGrowPod(t, "800m", "800m")
			reviewDeferred(pod)
			policy := reviewPolicy("confirm-one-get")
			entry := reviewEntry(t, pod, "400m", "800m")
			require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
			r, _ := reviewConfirmReconciler(t, policy, pod)
			if memory {
				r.rememberConfirm(policy, []resizeConfirmEntry{entry})
			}
			counter := &countPolicyGets{Reader: r.Client}
			r.APIReader = counter
			r.Clientset = nil
			hist, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
			assert.False(t, confirmed)
			assert.Empty(t, hist)
			assert.Equal(t, 1, counter.n)
		})
	}
}

func TestConfirmMemoryStaysWhenLiveReadFails(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "800m", "800m")
	policy := reviewPolicy("confirm-memory-live")
	entry := reviewEntry(t, pod, "400m", "800m")
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	r, cs := reviewConfirmReconciler(t, policy, pod)
	r.Client = denyConfirmAnnotationClient{Client: r.Client}
	require.Error(t, r.writeResizeConfirmEntries(context.Background(), policy, []resizeConfirmEntry{entry}, nil, nil))
	_, ok := confirmMemoryRecord(r, policy)
	require.True(t, ok, "memory stays after the wake-list patch fails")

	r.APIReader = failGetReader{}
	stale := policy.DeepCopy()
	stale.Status = attunev1alpha1.AttunePolicyStatus{}
	stale.Annotations = nil
	got, ok := loadConfirmEntries(context.Background(), r, stale)
	require.True(t, ok)
	require.Len(t, got, 1)
	assert.Equal(t, "main", got[0].Container)
	assert.False(t, r.shrinkOneEnvelope(context.Background(), stale, pod))
	assert.Empty(t, preemptionPod(t, r, pod.Name).Annotations[resize.AnnotationEnvelopeBaseline])
	assert.Equal(t, resize.ResizeConfirmTimeout, r.applyResizeConfirmRequeue(context.Background(), time.Hour, stale))
	_, ok = confirmMemoryRecord(r, policy)
	assert.True(t, ok)
	assert.Equal(t, 0, preemptionResizeUpdates(cs))

	r.APIReader = nil
	r.releaseConfirmMemoryIfLive(context.Background(), policy)
	_, ok = confirmMemoryRecord(r, policy)
	assert.False(t, ok)
}

func revertedPairCount(hist []attunev1alpha1.ResizeHistoryEntry, workload string) int {
	n := 0
	for _, h := range hist {
		if h.Workload == workload && h.Resource == "cpu" && h.Result == attunev1alpha1.ResizeResultReverted {
			n++
		}
	}
	return n
}

func successPairCount(hist []attunev1alpha1.ResizeHistoryEntry, workload string) (cpu, mem int) {
	for _, h := range hist {
		if h.Workload != workload || h.Result != attunev1alpha1.ResizeResultSuccess {
			continue
		}
		switch h.Resource {
		case "cpu":
			cpu++
		case "memory":
			mem++
		}
	}
	return cpu, mem
}

func successFrom(hist []attunev1alpha1.ResizeHistoryEntry, workload, resource string) string {
	for _, h := range hist {
		if h.Workload == workload && h.Resource == resource && h.Result == attunev1alpha1.ResizeResultSuccess {
			return h.From
		}
	}
	return ""
}

func successTo(hist []attunev1alpha1.ResizeHistoryEntry, workload, resource string) string {
	for _, h := range hist {
		if h.Workload == workload && h.Resource == resource && h.Result == attunev1alpha1.ResizeResultSuccess {
			return h.To
		}
	}
	return ""
}

func confirmSuccessMetrics(namespace, workload string) (cpu, mem float64) {
	cpu = promtestutil.ToFloat64(operatormetrics.ResizeTotal.WithLabelValues(namespace, workload, "cpu", "success"))
	mem = promtestutil.ToFloat64(operatormetrics.ResizeTotal.WithLabelValues(namespace, workload, "memory", "success"))
	return cpu, mem
}

type mirrorBaselinePatchClient struct {
	client.Client
	cs *kubefake.Clientset
}

func (c mirrorBaselinePatchClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if err := c.Client.Patch(ctx, obj, patch, opts...); err != nil {
		return err
	}
	pod, ok := obj.(*corev1.Pod)
	if !ok || c.cs == nil || pod.Annotations[resize.AnnotationEnvelopeBaseline] == "" {
		return nil
	}
	live, err := c.cs.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if live.Annotations == nil {
		live.Annotations = map[string]string{}
	}
	for _, key := range []string{
		resize.AnnotationEnvelopeBaseline,
		resize.AnnotationEnvelopeBaselineCPURequest,
		resize.AnnotationEnvelopeBaselineMemoryRequest,
		resize.AnnotationEnvelopeBaselineCPULimit,
		resize.AnnotationEnvelopeBaselineMemoryLimit,
	} {
		if pod.Annotations[key] != "" {
			live.Annotations[key] = pod.Annotations[key]
		}
	}
	_, _ = c.cs.CoreV1().Pods(pod.Namespace).Update(ctx, live, metav1.UpdateOptions{})
	return nil
}

type ignorePodPatchClient struct {
	client.Client
}

func (c ignorePodPatchClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if _, ok := obj.(*corev1.Pod); ok {
		return nil
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

type denyPodPatchClient struct {
	client.Client
}

func (c denyPodPatchClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if _, ok := obj.(*corev1.Pod); ok {
		return errors.New("pod patch denied")
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

type denyConfirmAnnotationClient struct {
	client.Client
}

func (c denyConfirmAnnotationClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if _, ok := obj.(*attunev1alpha1.AttunePolicy); ok {
		raw, err := patch.Data(obj)
		if err == nil && bytes.Contains(raw, []byte(annotationResizeConfirmPending)) {
			return errors.New("confirm annotation denied")
		}
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

type denyFirstStatusClient struct {
	client.Client
	updates atomic.Int32
}

func (c *denyFirstStatusClient) Status() client.SubResourceWriter {
	return denyFirstStatusWriter{SubResourceWriter: c.Client.Status(), updates: &c.updates}
}

type denyFirstStatusWriter struct {
	client.SubResourceWriter
	updates *atomic.Int32
}

func (w denyFirstStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if _, ok := obj.(*attunev1alpha1.AttunePolicy); ok && w.updates.Add(1) == 1 {
		return errors.New("status clear denied")
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

type failGetReader struct{}

func (failGetReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return errors.New("live reader down")
}

func (failGetReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("live reader down")
}

func TestBaselineResourcesReady(t *testing.T) {
	t.Parallel()
	cpuOnly := &corev1.ResourceRequirements{Requests: corev1.ResourceList{
		corev1.ResourceCPU: preemptionQty(t, "200m"),
	}}
	memOnly := &corev1.ResourceRequirements{Requests: corev1.ResourceList{
		corev1.ResourceMemory: preemptionQty(t, "512Mi"),
	}}
	both := &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    preemptionQty(t, "200m"),
			corev1.ResourceMemory: preemptionQty(t, "512Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    preemptionQty(t, "1"),
			corev1.ResourceMemory: preemptionQty(t, "1Gi"),
		},
	}
	withPages := cpuOnly.DeepCopy()
	withPages.Requests[corev1.ResourceHugePagesPrefix+"2Mi"] = preemptionQty(t, "2Mi")
	cases := []struct {
		name string
		ann  map[string]string
		pre  *corev1.ResourceRequirements
		want bool
	}{
		{name: "both resources", ann: baselineAnn(t, both), want: true},
		{name: "cpu only", ann: baselineAnn(t, cpuOnly), want: true},
		{name: "memory only", ann: baselineAnn(t, memOnly), want: true},
		{name: "hugepages beside cpu", ann: baselineAnn(t, cpuOnly), pre: withPages, want: true},
		{name: "unparsable quantity", ann: map[string]string{
			resize.AnnotationEnvelopeBaseline:           "true",
			resize.AnnotationEnvelopeBaselineCPURequest: "nope",
		}, want: false},
		{name: "missing marker", ann: map[string]string{}, want: false},
		{name: "stamp shows the cpu pre had", ann: baselineAnn(t, cpuOnly), pre: cpuOnly, want: true},
		{name: "stamp omits the memory pre had", ann: baselineAnn(t, cpuOnly), pre: both, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: tc.ann}}
			assert.Equal(t, tc.want, baselineResourcesReady(pod, tc.pre))
		})
	}
}

func baselineAnn(t *testing.T, env *corev1.ResourceRequirements) map[string]string {
	t.Helper()
	pod := &corev1.Pod{}
	resize.StampEnvelopeBaseline(pod, env)
	return pod.Annotations
}

func TestUnreadableConfirmSkipsResize(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "400m", "200m")
	policy := reviewPolicy("confirm-unreadable-resize")
	entry := reviewEntry(t, pod, "400m", "800m")
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	r, cs := reviewConfirmReconciler(t, policy, pod)
	r.APIReader = failGetReader{}
	assert.True(t, r.resizeConfirmBlocks(context.Background(), policy, pod, nil))
	assert.True(t, r.resizeConfirmBlocksPod(context.Background(), policy, pod))
	hist, outcome := r.resizeContainer(context.Background(), resizeParams{
		Policy:       policy,
		Pod:          pod,
		WorkloadName: "api-server",
		ContainerRec: attunev1alpha1.ContainerRecommendation{Name: "main"},
		Target:       reviewResources(t, "800m", "512Mi", "1000m", "1Gi"),
	})
	assert.Empty(t, hist)
	assert.Equal(t, resizeOutcomeNone, outcome)
	assert.Equal(t, 0, preemptionResizeUpdates(cs))
	var saved attunev1alpha1.AttunePolicy
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}, &saved))
	assert.Contains(t, saved.Status.ResizeConfirmState, entry.Name)
}

func TestRevertRowWhenEnvelopeWriteIsLater(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "800m", "800m")
	reviewDeferred(pod)
	policy := reviewPolicy("confirm-envelope-later")
	rate := preemptionQty(t, "1")
	policy.Spec.UpdateStrategy.MaxCPUIncreasePerMinute = &rate
	entry := reviewEntry(t, pod, "400m", "800m")
	entry.Workload = "confirm-envelope-later"
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	r, cs := reviewConfirmReconciler(t, policy, pod)
	var writes atomic.Int32
	cs.PrependReactor("update", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		upd, ok := action.(clienttesting.UpdateAction)
		if !ok || upd.GetSubresource() != "resize" {
			return false, nil, nil
		}
		obj, ok := upd.GetObject().(*corev1.Pod)
		if !ok || obj.Spec.Resources == nil || obj.Spec.Resources.Requests == nil {
			return false, nil, nil
		}
		if writes.Add(1) == 1 {
			obj.Spec.Resources.Requests[corev1.ResourceCPU] = preemptionQty(t, "800m")
			obj.Spec.Resources.Requests[corev1.ResourceMemory] = preemptionQty(t, "512Mi")
		}
		return false, nil, nil
	})
	bucket := r.sharedIncreaseRateBucket(policy)
	require.NotNil(t, bucket)
	require.True(t, bucket.tryDraw(400, 0, r.now()))
	before := promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name))
	hist, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
	assert.False(t, confirmed)
	assert.Empty(t, hist)
	assert.Equal(t, before, promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name)))
	assert.Equal(t, int64(600), bucket.cpu)
	key := types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}
	var stored attunev1alpha1.AttunePolicy
	require.NoError(t, r.Get(context.Background(), key, &stored))
	require.NotEmpty(t, stored.Status.ResizeConfirmState)

	_, confirmed = r.reconcileResizeConfirm(context.Background(), &stored, []client.Object{preemptionDeploy()})
	assert.False(t, confirmed)
	require.NoError(t, r.Get(context.Background(), key, &stored))
	assert.Empty(t, stored.Status.ResizeConfirmState)
	assert.Equal(t, 1, revertedPairCount(stored.Status.ResizeHistory, entry.Workload))
	assert.Equal(t, "800m", revertFrom(stored.Status.ResizeHistory, entry.Workload))
	assert.Equal(t, "400m", revertTo(stored.Status.ResizeHistory, entry.Workload))
	assert.Equal(t, before+1, promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name)))
	assert.Equal(t, int64(1000), bucket.cpu)

	_, _ = r.reconcileResizeConfirm(context.Background(), &stored, []client.Object{preemptionDeploy()})
	require.NoError(t, r.Get(context.Background(), key, &stored))
	assert.Equal(t, 1, revertedPairCount(stored.Status.ResizeHistory, entry.Workload))
	assert.Equal(t, before+1, promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name)))
	assert.Equal(t, int64(1000), bucket.cpu)
}

func TestResizeConfirmDeferredDecreaseStays(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "400m", "200m")
	reviewDeferred(pod)
	policy := reviewPolicy("confirm-decrease")
	entry := reviewEntry(t, pod, "500m", "800m")
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	r, cs := reviewConfirmReconciler(t, policy, pod)
	hist, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
	assert.False(t, confirmed)
	assert.Empty(t, hist)
	assert.Equal(t, 0, preemptionResizeUpdates(cs))
	live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, live.Spec.Containers[0].Resources.Requests.Cpu().Equal(preemptionQty(t, "400m")))
	assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "200m")))
	stored := preemptionPod(t, r, pod.Name)
	assert.Empty(t, stored.Annotations[preemptionHoldKey(annotationPreemptionHoldCPUPrefix, "main")])
}

func TestResizeConfirmOptInDoesNotRevert(t *testing.T) {
	t.Parallel()
	never := corev1.PreemptNever
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "n1"},
		Spec: corev1.NodeSpec{PodPreemptionPolicy: &corev1.NodePodPreemptionPolicy{
			DisableResizePreemption: []string{"operator"},
		}},
	}
	cases := []struct {
		name   string
		revert bool
		edit   func(policy *attunev1alpha1.AttunePolicy, pod *corev1.Pod)
		extra  []runtime.Object
	}{
		{name: "allow resize preemption", edit: func(policy *attunev1alpha1.AttunePolicy, _ *corev1.Pod) {
			policy.Spec.UpdateStrategy.AllowResizePreemption = boolPtr(true)
		}},
		{name: "preempt never", edit: func(_ *attunev1alpha1.AttunePolicy, pod *corev1.Pod) {
			pod.Spec.PreemptionPolicy = &never
		}},
		{name: "node disables resize preemption", edit: func(_ *attunev1alpha1.AttunePolicy, pod *corev1.Pod) {
			pod.Spec.NodeName = "n1"
		}, extra: []runtime.Object{node}},
		{name: "missing node still reverts", revert: true, edit: func(_ *attunev1alpha1.AttunePolicy, pod *corev1.Pod) {
			pod.Spec.NodeName = "missing"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pod := reviewGrowPod(t, "800m", "800m")
			reviewDeferred(pod)
			policy := reviewPolicy("confirm-opt")
			tc.edit(policy, pod)
			entry := reviewEntry(t, pod, "400m", "800m")
			require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
			r, cs := reviewConfirmReconciler(t, policy, pod, tc.extra...)
			hist, _ := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
			live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
			require.NoError(t, err)
			stored := preemptionPod(t, r, pod.Name)
			if tc.revert {
				assert.NotEmpty(t, hist)
				assert.True(t, live.Spec.Containers[0].Resources.Requests.Cpu().Equal(preemptionQty(t, "400m")))
				assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "200m")))
				return
			}
			assert.Empty(t, hist)
			assert.Equal(t, 0, preemptionResizeUpdates(cs))
			assert.True(t, live.Spec.Containers[0].Resources.Requests.Cpu().Equal(preemptionQty(t, "800m")))
			assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "800m")))
			assert.Empty(t, stored.Annotations[preemptionHoldKey(annotationPreemptionHoldCPUPrefix, "main")])
			assert.NotEmpty(t, policy.Annotations[annotationResizeConfirmPending])
		})
	}
}

func TestReconcile_ConfirmConflictDoesNotWriteTwice(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "800m", "800m")
	reviewDeferred(pod)
	policy := reviewPolicy("confirm-conflict")
	now := time.Now().UTC().Format(time.RFC3339)
	policy.Annotations = map[string]string{
		lastResizeAnnotation:                  now,
		lastResizeAnnotationKey("api-server"): now,
	}
	entry := reviewEntry(t, pod, "400m", "800m")
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	r, cs := reviewConfirmReconciler(t, policy, pod)
	var updates atomic.Int32
	cs.PrependReactor("get", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		get, ok := action.(clienttesting.GetAction)
		if !ok || get.GetSubresource() != "" || get.GetName() != pod.Name {
			return false, nil, nil
		}
		out := pod.DeepCopy()
		if updates.Load() > 0 {
			kept := out.Status.Conditions[:0]
			for _, cond := range out.Status.Conditions {
				if cond.Type == corev1.PodResizePending && cond.Reason == corev1.PodReasonDeferred {
					continue
				}
				kept = append(kept, cond)
			}
			out.Status.Conditions = kept
		}
		return true, out, nil
	})
	cs.PrependReactor("update", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "resize" {
			return false, nil, nil
		}
		updates.Add(1)
		return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, pod.Name, errors.New("conflict"))
	})

	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}})
	require.NoError(t, err)
	assert.Equal(t, int32(1), updates.Load())
	assert.Equal(t, resize.ResizeConfirmTimeout, result.RequeueAfter)
	var got attunev1alpha1.AttunePolicy
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}, &got))
	assert.NotEmpty(t, got.Annotations[annotationResizeConfirmPending])
}

func TestReconcile_ConfirmRestoresDespiteCooldown(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "800m", "800m")
	reviewDeferred(pod)
	policy := reviewPolicy("confirm-restore-reconcile")
	now := time.Now().UTC().Format(time.RFC3339)
	policy.Annotations = map[string]string{
		lastResizeAnnotation:                  now,
		lastResizeAnnotationKey("api-server"): now,
	}
	entry := reviewEntry(t, pod, "400m", "800m")
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	r, cs := reviewConfirmReconciler(t, policy, pod)

	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}})
	require.NoError(t, err)
	assert.Equal(t, 1, preemptionResizeUpdates(cs))
	live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, live.Spec.Containers[0].Resources.Requests.Cpu().Equal(preemptionQty(t, "400m")))
	assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "200m")))
	var got attunev1alpha1.AttunePolicy
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}, &got))
	assert.Empty(t, got.Annotations[annotationResizeConfirmPending])
	// A visible restore drops the entry, so the 2s confirm timer is not held.
	// InsufficientData keeps the query step, which is shorter than cooldown.
	assert.Equal(t, attunev1alpha1.DefaultQueryStep, result.RequeueAfter)
	assert.NotEqual(t, time.Hour, result.RequeueAfter)
}

func TestReconcile_ConfirmTimeoutNotRaisedByShrinkWait(t *testing.T) {
	t.Parallel()
	pending := reviewGrowPod(t, "800m", "800m")
	pending.Name = "api-server-abc-1"
	pending.Status.Conditions = append(pending.Status.Conditions, corev1.PodCondition{
		Type:   corev1.PodResizeInProgress,
		Status: corev1.ConditionTrue,
	})
	waiting := reviewGrowPod(t, "100m", "800m")
	waiting.Name = "api-server-abc-2"
	waiting.Status.Conditions = append(waiting.Status.Conditions, corev1.PodCondition{
		Type:   corev1.PodResizeInProgress,
		Status: corev1.ConditionTrue,
	})
	resize.StampEnvelopeBaseline(waiting, &corev1.ResourceRequirements{Requests: corev1.ResourceList{
		corev1.ResourceCPU:    preemptionQty(t, "200m"),
		corev1.ResourceMemory: preemptionQty(t, "128Mi"),
	}})
	resize.StampEnvelopeLastWritten(waiting, waiting.Spec.Resources)
	policy := reviewPolicy("confirm-shrink-wait")
	entry := reviewEntry(t, pending, "400m", "900m")
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	r, cs := reviewConfirmReconciler(t, policy, pending, waiting)
	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}})
	require.NoError(t, err)
	assert.Equal(t, resize.ResizeConfirmTimeout, result.RequeueAfter)
	assert.Equal(t, 0, preemptionResizeUpdates(cs))
}

func TestReconcile_ShrinkWaitRequeuesOneMinute(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "100m", "800m")
	pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
		Type:   corev1.PodResizeInProgress,
		Status: corev1.ConditionTrue,
	})
	resize.StampEnvelopeBaseline(pod, &corev1.ResourceRequirements{Requests: corev1.ResourceList{
		corev1.ResourceCPU:    preemptionQty(t, "200m"),
		corev1.ResourceMemory: preemptionQty(t, "128Mi"),
	}})
	resize.StampEnvelopeLastWritten(pod, pod.Spec.Resources)
	policy := reviewPolicy("shrink-wait-minute")
	r, cs := reviewConfirmReconciler(t, policy, pod)
	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}})
	require.NoError(t, err)
	assert.Equal(t, time.Minute, result.RequeueAfter)
	assert.Equal(t, 0, preemptionResizeUpdates(cs))
	live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "800m")))
}

func TestReconcile_FreezeSkipsEnvelopeShrink(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "100m", "800m")
	policy := reviewPolicy("shrink-frozen")
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:        "default",
		Annotations: map[string]string{conflict.AnnotationFreeze: "true"},
	}}
	r, cs := reviewConfirmReconciler(t, policy, pod, ns)
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}})
	require.NoError(t, err)
	assert.Equal(t, 0, preemptionResizeUpdates(cs))
	stored := preemptionPod(t, r, pod.Name)
	assert.Empty(t, stored.Annotations[resize.AnnotationEnvelopeBaseline])
	live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "800m")))
}

func TestReconcile_ConfirmPatchFailureSkipsBackfill(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "100m", "800m")
	policy := reviewPolicy("confirm-patch-fail")
	entry := reviewEntry(t, pod, "400m", "800m")
	entry.Name = "ghost"
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	scheme := testScheme()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(policy, preemptionDeploy(), pod, ns).
		WithStatusSubresource(&attunev1alpha1.AttunePolicy{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
				if _, ok := obj.(*attunev1alpha1.AttunePolicy); ok {
					return errors.New("policy patch denied")
				}
				return nil
			},
		}).Build()
	r := newReconcilerForReconcileWithClient(&mockCollector{}, c, scheme)
	r.Clientset = kubefake.NewSimpleClientset(pod.DeepCopy())
	r.Capabilities = &cluster.Capabilities{Major: 1, Minor: 38, SchedulerResizePreemption: true, InPlacePodLevelResources: true}
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "storing resize confirm")
	stored := preemptionPod(t, r, pod.Name)
	assert.Empty(t, stored.Annotations[resize.AnnotationEnvelopeBaseline])
}

func TestResizeConfirmBlocksEveryContainer(t *testing.T) {
	t.Parallel()
	pod := newResizePod("api-server", "400m", "512Mi", "1000m", "1Gi")
	policy := reviewPolicy("confirm-block")
	entry := reviewEntry(t, pod, "400m", "800m")
	entry.Container = "main"
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	assert.True(t, resizeConfirmBlocks(policy, pod, nil))

	broken := policy.DeepCopy()
	broken.Annotations[annotationResizeConfirmPending] = "{"
	broken.Status.ResizeConfirmState = ""
	assert.False(t, resizeConfirmBlocks(broken, pod, nil))
	assert.False(t, resizeConfirmBlocksPod(broken, pod))
	withStatus := policy.DeepCopy()
	withStatus.Annotations[annotationResizeConfirmPending] = "{"
	assert.True(t, resizeConfirmBlocks(withStatus, pod, nil))
	assert.True(t, resizeConfirmBlocksPod(withStatus, pod))

	batch := &resizeConfirmBatch{}
	batch.add(resizeConfirmEntry{Namespace: pod.Namespace, Name: pod.Name, Container: "sidecar"})
	assert.True(t, resizeConfirmBlocks(reviewPolicy("confirm-block-batch"), pod, batch))
}

func TestPreemptionHoldUsesContainerAllocated(t *testing.T) {
	t.Parallel()
	self := newResizePod("api-server", "400m", "64Mi", "1000m", "1Gi")
	self.UID = "self"
	self.Spec.NodeName = "n1"
	self.Annotations = map[string]string{
		preemptionHoldKey(annotationPreemptionHoldCPUPrefix, "main"): "800m",
	}
	neighbor := newResizePod("api-server", "100m", "64Mi", "1000m", "1Gi")
	neighbor.Name = "other"
	neighbor.UID = "other"
	neighbor.Spec.NodeName = "n1"
	neighbor.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "main",
		AllocatedResources: corev1.ResourceList{
			corev1.ResourceCPU:    preemptionQty(t, "900m"),
			corev1.ResourceMemory: preemptionQty(t, "64Mi"),
		},
	}}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "n1"},
		Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{
			corev1.ResourceCPU:    preemptionQty(t, "1"),
			corev1.ResourceMemory: preemptionQty(t, "8Gi"),
		}},
	}
	policy := reviewPolicy("hold-allocated")
	r, cs := reviewConfirmReconciler(t, policy, self, neighbor, node)
	cs.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, &corev1.PodList{Items: []corev1.Pod{*self, *neighbor}}, nil
	})
	target := reviewResources(t, "800m", "64Mi", "1000m", "1Gi")
	skip, reason := r.preemptionHoldSkip(context.Background(), self, "main", target, node, nil)
	assert.True(t, skip, reason)
	assert.Equal(t, "800m", self.Annotations[preemptionHoldKey(annotationPreemptionHoldCPUPrefix, "main")])
}

func TestPreemptionHoldIsPerContainer(t *testing.T) {
	t.Parallel()
	pod := newResizePod("api-server", "400m", "512Mi", "1000m", "1Gi")
	pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{
		Name: "sidecar",
		Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
			corev1.ResourceCPU:    preemptionQty(t, "100m"),
			corev1.ResourceMemory: preemptionQty(t, "64Mi"),
		}},
	})
	policy := reviewPolicy("hold-container")
	r, _ := reviewConfirmReconciler(t, policy, pod)
	entry := reviewEntry(t, pod, "400m", "800m")
	r.writePreemptionHold(context.Background(), entry)
	stored := preemptionPod(t, r, pod.Name)
	assert.Equal(t, "800m", stored.Annotations[preemptionHoldKey(annotationPreemptionHoldCPUPrefix, "main")])
	assert.Empty(t, stored.Annotations[preemptionHoldKey(annotationPreemptionHoldMemPrefix, "main")])
	pod.Annotations = stored.Annotations

	below := reviewResources(t, "500m", "512Mi", "1000m", "1Gi")
	skip, _ := r.preemptionHoldSkip(context.Background(), pod, "main", below, nil, nil)
	assert.False(t, skip)

	tight := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "tight"}, Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{
		corev1.ResourceCPU:    preemptionQty(t, "50m"),
		corev1.ResourceMemory: preemptionQty(t, "64Mi"),
	}}}
	sidecarTarget := reviewResources(t, "800m", "64Mi", "", "")
	skip, _ = r.preemptionHoldSkip(context.Background(), pod, "sidecar", sidecarTarget, tight, nil)
	assert.False(t, skip)
	assert.Equal(t, "800m", pod.Annotations[preemptionHoldKey(annotationPreemptionHoldCPUPrefix, "main")])

	pod.Annotations[preemptionHoldKey(annotationPreemptionHoldCPUPrefix, "main")] = "not-a-quantity"
	skip, _ = r.preemptionHoldSkip(context.Background(), pod, "main", reviewResources(t, "800m", "512Mi", "1000m", "1Gi"), tight, nil)
	assert.False(t, skip)

	pod.Annotations[preemptionHoldKey(annotationPreemptionHoldCPUPrefix, "main")] = "800m"
	roomy := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "roomy"}, Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{
		corev1.ResourceCPU:    preemptionQty(t, "8"),
		corev1.ResourceMemory: preemptionQty(t, "16Gi"),
	}}}
	skip, _ = r.preemptionHoldSkip(context.Background(), pod, "main", reviewResources(t, "800m", "512Mi", "1000m", "1Gi"), roomy, nil)
	assert.False(t, skip)
	assert.Empty(t, pod.Annotations[preemptionHoldKey(annotationPreemptionHoldCPUPrefix, "main")])
}

func TestRefundPreemptionRateOnFollowUp(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "800m", "800m")
	reviewDeferred(pod)
	policy := reviewPolicy("confirm-rate-refund")
	rate := preemptionQty(t, "1")
	policy.Spec.UpdateStrategy.MaxCPUIncreasePerMinute = &rate
	entry := reviewEntry(t, pod, "400m", "800m")
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	r, _ := reviewConfirmReconciler(t, policy, pod)
	bucket := r.sharedIncreaseRateBucket(policy)
	require.NotNil(t, bucket)
	require.True(t, bucket.tryDraw(400, 0, r.now()))
	assert.Equal(t, int64(600), bucket.cpu)
	_, _ = r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
	assert.Equal(t, int64(1000), bucket.cpu)
}

func TestMarkResizeTimeFailureKeepsConfirm(t *testing.T) {
	t.Parallel()
	r, policy, pod, _ := preemptionSubmitFixture(t)
	_, _ = r.executeResizes(context.Background(), policy, []client.Object{preemptionDeploy()}, preemptionRecs(), podMap("api-server", pod), nil, nil)
	var storedPolicy attunev1alpha1.AttunePolicy
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}, &storedPolicy))
	var storedPod corev1.Pod
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}, &storedPod))
	scheme := testScheme()
	r.Client = fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(&storedPolicy, &storedPod, preemptionDeploy()).
		WithStatusSubresource(&attunev1alpha1.AttunePolicy{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, ok := obj.(*attunev1alpha1.AttunePolicy); ok {
					return errors.New("policy patch denied")
				}
				return cl.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	policy.Annotations = storedPolicy.Annotations
	_, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
	assert.False(t, confirmed)
	assert.NotEmpty(t, policy.Annotations[annotationResizeConfirmPending])
	assert.Empty(t, policy.Annotations[lastResizeAnnotation])
}

func TestShrinkRefreshRules(t *testing.T) {
	t.Parallel()

	t.Run("missing marker backfills and does not shrink", func(t *testing.T) {
		t.Parallel()
		pod := reviewGrowPod(t, "100m", "800m")
		r, policy, cs := envelopeShrinkReconciler(t, pod)
		assert.False(t, r.shrinkOneEnvelope(context.Background(), policy, pod))
		assert.Equal(t, 0, preemptionResizeUpdates(cs))
		stored := preemptionPod(t, r, pod.Name)
		assert.Equal(t, "800m", stored.Annotations[resize.AnnotationEnvelopeBaselineCPURequest])
		live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "800m")))
	})

	t.Run("foreign raise lifts the baseline", func(t *testing.T) {
		t.Parallel()
		pod := envelopeSlackPod(t, "100m")
		pod.Annotations[resize.AnnotationEnvelopeLastCPURequest] = "400m"
		r, policy, cs := envelopeShrinkReconciler(t, pod)
		assert.False(t, r.shrinkOneEnvelope(context.Background(), policy, pod))
		assert.Equal(t, 0, preemptionResizeUpdates(cs))
		stored := preemptionPod(t, r, pod.Name)
		assert.Equal(t, "800m", stored.Annotations[resize.AnnotationEnvelopeBaselineCPURequest])
		live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "800m")))
	})

	t.Run("missing last-written still shrinks", func(t *testing.T) {
		t.Parallel()
		pod := envelopeSlackPod(t, "100m")
		delete(pod.Annotations, resize.AnnotationEnvelopeLastCPURequest)
		delete(pod.Annotations, resize.AnnotationEnvelopeLastMemoryRequest)
		delete(pod.Annotations, resize.AnnotationEnvelopeLastCPULimit)
		delete(pod.Annotations, resize.AnnotationEnvelopeLastMemoryLimit)
		r, policy, cs := envelopeShrinkReconciler(t, pod)
		assert.False(t, r.shrinkOneEnvelope(context.Background(), policy, pod))
		live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "200m")), "got %s", live.Spec.Resources.Requests.Cpu().String())
		stored := preemptionPod(t, r, pod.Name)
		assert.Equal(t, "200m", stored.Annotations[resize.AnnotationEnvelopeBaselineCPURequest])
	})

	t.Run("pending confirm does not backfill", func(t *testing.T) {
		t.Parallel()
		pod := reviewGrowPod(t, "100m", "800m")
		policy := reviewPolicy("shrink-confirm")
		entry := reviewEntry(t, pod, "400m", "800m")
		require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
		r, _, cs := envelopeShrinkReconciler(t, pod)
		assert.False(t, r.shrinkOneEnvelope(context.Background(), policy, pod))
		assert.Equal(t, 0, preemptionResizeUpdates(cs))
		stored := preemptionPod(t, r, pod.Name)
		assert.Empty(t, stored.Annotations[resize.AnnotationEnvelopeBaseline])
	})

	t.Run("unreadable wake with status does not backfill", func(t *testing.T) {
		t.Parallel()
		pod := reviewGrowPod(t, "100m", "800m")
		policy := reviewPolicy("shrink-bad-confirm")
		entry := reviewEntry(t, pod, "400m", "800m")
		raw, err := json.Marshal([]resizeConfirmEntry{entry})
		require.NoError(t, err)
		policy.Status.ResizeConfirmState = string(raw)
		policy.Annotations = map[string]string{annotationResizeConfirmPending: "{"}
		r, _, cs := envelopeShrinkReconciler(t, pod)
		assert.False(t, r.shrinkOneEnvelope(context.Background(), policy, pod))
		assert.Equal(t, 0, preemptionResizeUpdates(cs))
		stored := preemptionPod(t, r, pod.Name)
		assert.Empty(t, stored.Annotations[resize.AnnotationEnvelopeBaseline])
	})

	t.Run("parse error leaves the bad key", func(t *testing.T) {
		t.Parallel()
		pod := reviewGrowPod(t, "100m", "800m")
		pod.Annotations = map[string]string{
			resize.AnnotationEnvelopeBaseline:           "true",
			resize.AnnotationEnvelopeBaselineCPURequest: "nope",
		}
		r, policy, cs := envelopeShrinkReconciler(t, pod)
		assert.False(t, r.shrinkOneEnvelope(context.Background(), policy, pod))
		assert.Equal(t, 0, preemptionResizeUpdates(cs))
		live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, "nope", live.Annotations[resize.AnnotationEnvelopeBaselineCPURequest])
		assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "800m")))
	})
}

func TestShrinkWaitsForInProgressAndInfeasible(t *testing.T) {
	t.Parallel()
	t.Run("in progress", func(t *testing.T) {
		t.Parallel()
		pod := envelopeSlackPod(t, "100m")
		pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
			Type:   corev1.PodResizeInProgress,
			Status: corev1.ConditionTrue,
		})
		r, policy, cs := envelopeShrinkReconciler(t, pod)
		assert.True(t, r.shrinkOneEnvelope(context.Background(), policy, pod))
		assert.Equal(t, 0, preemptionResizeUpdates(cs))
		live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "800m")))
	})
	t.Run("infeasible", func(t *testing.T) {
		t.Parallel()
		pod := envelopeSlackPod(t, "100m")
		pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
			Type:   corev1.PodResizePending,
			Status: corev1.ConditionTrue,
			Reason: corev1.PodReasonInfeasible,
		})
		r, policy, cs := envelopeShrinkReconciler(t, pod)
		assert.False(t, r.shrinkOneEnvelope(context.Background(), policy, pod))
		assert.Equal(t, 0, preemptionResizeUpdates(cs))
		live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "800m")))
	})
}

func TestShrinkSkipsSameReconcileSubmit(t *testing.T) {
	t.Parallel()
	pod := envelopeSlackPod(t, "100m")
	r, policy, cs := envelopeShrinkReconciler(t, pod)
	ctx := withResizeCycle(context.Background())
	noteResizeSubmitted(ctx, pod)
	assert.True(t, r.shrinkOneEnvelope(ctx, policy, pod))
	assert.Equal(t, 0, preemptionResizeUpdates(cs))
	live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "800m")))
}

func TestStampBoostEnvelopeKeepsBaseline(t *testing.T) {
	t.Parallel()
	t.Run("existing baseline stays", func(t *testing.T) {
		t.Parallel()
		pod := envelopeSlackPod(t, "100m")
		r, policy, cs := envelopeShrinkReconciler(t, pod)
		pre := &corev1.ResourceRequirements{Requests: corev1.ResourceList{
			corev1.ResourceCPU:    preemptionQty(t, "200m"),
			corev1.ResourceMemory: preemptionQty(t, "128Mi"),
		}}
		r.stampBoostEnvelope(context.Background(), pod, []resize.ResizeResult{{
			PreRaisePodResources: pre,
			AppliedPodResources:  pod.Spec.Resources.DeepCopy(),
		}})
		stored := preemptionPod(t, r, pod.Name)
		assert.Equal(t, "200m", stored.Annotations[resize.AnnotationEnvelopeBaselineCPURequest])
		assert.Equal(t, "800m", stored.Annotations[resize.AnnotationEnvelopeLastCPURequest])

		live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.False(t, r.shrinkOneEnvelope(context.Background(), policy, live))
		after, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.True(t, after.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "200m")), "got %s", after.Spec.Resources.Requests.Cpu().String())
		assert.Equal(t, "200m", preemptionPod(t, r, pod.Name).Annotations[resize.AnnotationEnvelopeBaselineCPURequest])
	})

	t.Run("missing marker uses the pre-raise envelope", func(t *testing.T) {
		t.Parallel()
		pod := reviewGrowPod(t, "800m", "800m")
		r, _, _ := envelopeShrinkReconciler(t, pod)
		pre := &corev1.ResourceRequirements{Requests: corev1.ResourceList{
			corev1.ResourceCPU:    preemptionQty(t, "200m"),
			corev1.ResourceMemory: preemptionQty(t, "512Mi"),
		}}
		r.stampBoostEnvelope(context.Background(), pod, []resize.ResizeResult{{
			PreRaisePodResources: pre,
			AppliedPodResources:  pod.Spec.Resources.DeepCopy(),
		}})
		stored := preemptionPod(t, r, pod.Name)
		assert.Equal(t, "200m", stored.Annotations[resize.AnnotationEnvelopeBaselineCPURequest])
		assert.Equal(t, "800m", stored.Annotations[resize.AnnotationEnvelopeLastCPURequest])
	})
}

func TestEnvelopeShrunkCounterAndEvent(t *testing.T) {
	t.Parallel()
	pod := envelopeSlackPod(t, "100m")
	r, policy, _ := envelopeShrinkReconciler(t, pod)
	policy.Name = "shrink-counter"
	rec := events.NewFakeRecorder(4)
	r.Recorder = rec
	before := promtestutil.ToFloat64(operatormetrics.EnvelopeShrunkTotal.WithLabelValues(policy.Namespace, policy.Name, "cpu"))
	assert.False(t, r.shrinkOneEnvelope(context.Background(), policy, pod))
	after := promtestutil.ToFloat64(operatormetrics.EnvelopeShrunkTotal.WithLabelValues(policy.Namespace, policy.Name, "cpu"))
	assert.Equal(t, before+1, after)
	select {
	case ev := <-rec.Events:
		assert.Contains(t, ev, "EnvelopeShrunk")
	default:
		t.Fatal("expected EnvelopeShrunk")
	}
}

func TestShrinkWaitUsesPostResizeSpec(t *testing.T) {
	t.Parallel()
	listed := reviewGrowPod(t, "800m", "800m")
	snapshot := listed.DeepCopy()
	snapshot.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = preemptionQty(t, "100m")
	resize.StampEnvelopeBaseline(snapshot, &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    preemptionQty(t, "200m"),
			corev1.ResourceMemory: preemptionQty(t, "512Mi"),
		},
		Limits: listed.Spec.Resources.Limits.DeepCopy(),
	})
	r, policy, cs := envelopeShrinkReconciler(t, listed)
	ctx := withResizeCycle(context.Background())
	noteResizeSubmitted(ctx, snapshot)
	assert.True(t, r.shrinkOneEnvelope(ctx, policy, listed))
	assert.Equal(t, 0, preemptionResizeUpdates(cs))
	live, err := cs.CoreV1().Pods(listed.Namespace).Get(context.Background(), listed.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "800m")))
}

func TestResizeConfirmOptInRecordsPreRaiseBaseline(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "800m", "800m")
	reviewDeferred(pod)
	policy := reviewPolicy("confirm-opt-accept")
	policy.Spec.UpdateStrategy.AllowResizePreemption = boolPtr(true)
	entry := reviewEntry(t, pod, "400m", "800m")
	entry.Workload = "confirm-opt-accept"
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	r, cs := reviewConfirmReconciler(t, policy, pod)
	hist, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
	assert.False(t, confirmed)
	assert.Empty(t, hist)
	assert.Equal(t, 0, preemptionResizeUpdates(cs))
	assert.NotEmpty(t, policy.Annotations[annotationResizeConfirmPending])

	live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	kept := live.Status.Conditions[:0]
	for _, cond := range live.Status.Conditions {
		if cond.Type == corev1.PodResizePending && cond.Reason == corev1.PodReasonDeferred {
			continue
		}
		kept = append(kept, cond)
	}
	live.Status.Conditions = kept
	_, err = cs.CoreV1().Pods(pod.Namespace).UpdateStatus(context.Background(), live, metav1.UpdateOptions{})
	require.NoError(t, err)

	hist, confirmed = r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
	assert.True(t, confirmed)
	require.NotEmpty(t, hist)
	for _, h := range hist {
		if h.Resource != "cpu" {
			continue
		}
		assert.Equal(t, attunev1alpha1.ResizeResultSuccess, h.Result)
		assert.Equal(t, "400m", h.From)
		assert.Equal(t, "800m", h.To)
	}
	assert.Equal(t, 0, preemptionResizeUpdates(cs))
	stored := preemptionPod(t, r, pod.Name)
	assert.Equal(t, "200m", stored.Annotations[resize.AnnotationEnvelopeBaselineCPURequest])
}

func TestConfirmSuccessMetricOnceAfterStampRetry(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "800m", "800m")
	policy := reviewPolicy("confirm-stamp-once")
	entry := reviewEntry(t, pod, "400m", "800m")
	entry.Workload = "confirm-stamp-once"
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	r, cs := reviewConfirmReconciler(t, policy, pod)
	stamp := &denyFirstStampClient{Client: r.Client}
	r.Client = stamp
	labels := []string{pod.Namespace, entry.Workload, "cpu", "success"}
	memLabels := []string{pod.Namespace, entry.Workload, "memory", "success"}
	cpuBefore := promtestutil.ToFloat64(operatormetrics.ResizeTotal.WithLabelValues(labels...))
	memBefore := promtestutil.ToFloat64(operatormetrics.ResizeTotal.WithLabelValues(memLabels...))
	hist, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
	assert.False(t, confirmed)
	assert.Empty(t, hist)
	assert.Equal(t, cpuBefore, promtestutil.ToFloat64(operatormetrics.ResizeTotal.WithLabelValues(labels...)))
	assert.Empty(t, policy.Annotations[lastResizeAnnotation])
	assert.NotEmpty(t, policy.Annotations[annotationResizeConfirmPending])

	tracked := preemptionPod(t, r, pod.Name)
	require.NotEmpty(t, tracked.Annotations[annotationResizedAt])
	live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	live.Annotations = tracked.Annotations
	_, err = cs.CoreV1().Pods(pod.Namespace).Update(context.Background(), live, metav1.UpdateOptions{})
	require.NoError(t, err)
	stamp.podPatches.Store(0)

	hist, confirmed = r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
	assert.True(t, confirmed)
	require.Len(t, hist, 2)
	assert.Equal(t, stamp.podPatches.Load(), int32(0))
	assert.Equal(t, cpuBefore+1, promtestutil.ToFloat64(operatormetrics.ResizeTotal.WithLabelValues(labels...)))
	assert.Equal(t, memBefore+1, promtestutil.ToFloat64(operatormetrics.ResizeTotal.WithLabelValues(memLabels...)))
}

type denyFirstStampClient struct {
	client.Client
	stamps     atomic.Int32
	podPatches atomic.Int32
}

func (c *denyFirstStampClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if _, ok := obj.(*corev1.Pod); ok {
		c.podPatches.Add(1)
	}
	if _, ok := obj.(*attunev1alpha1.AttunePolicy); ok {
		raw, err := patch.Data(obj)
		if err == nil && bytes.Contains(raw, []byte(lastResizeAnnotation)) && c.stamps.Add(1) == 1 {
			return errors.New("stamp denied")
		}
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

type annotationCacheClient struct {
	client.Client
	live client.Client
}

func (c annotationCacheClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	return c.live.Patch(ctx, obj, patch, opts...)
}

func (c annotationCacheClient) Status() client.SubResourceWriter {
	return c.live.Status()
}

func TestWriteResizeConfirmReadsLivePolicy(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "800m", "800m")
	reviewDeferred(pod)
	policy := reviewPolicy("confirm-live-reader")
	entry := reviewEntry(t, pod, "400m", "800m")
	scheme := testScheme()
	stale := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy.DeepCopy(), preemptionDeploy(), pod).Build()
	live := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy.DeepCopy(), preemptionDeploy(), pod).WithStatusSubresource(&attunev1alpha1.AttunePolicy{}).Build()
	r := NewAttunePolicyReconciler()
	r.Client = annotationCacheClient{Client: stale, live: live}
	r.APIReader = live
	r.Scheme = scheme
	r.Clientset = kubefake.NewSimpleClientset(pod.DeepCopy())
	r.Capabilities = &cluster.Capabilities{Major: 1, Minor: 38, SchedulerResizePreemption: true, InPlacePodLevelResources: true}
	require.NoError(t, r.writeResizeConfirmEntries(context.Background(), policy, []resizeConfirmEntry{entry}, nil, nil))
	var cached attunev1alpha1.AttunePolicy
	key := types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}
	require.NoError(t, stale.Get(context.Background(), key, &cached))
	assert.Empty(t, cached.Annotations[annotationResizeConfirmPending])
	var got attunev1alpha1.AttunePolicy
	require.NoError(t, live.Get(context.Background(), key, &got))
	assert.NotEmpty(t, got.Annotations[annotationResizeConfirmPending])
	assert.NotContains(t, got.Annotations[annotationResizeConfirmPending], "preRaise")
	assert.NotContains(t, got.Annotations[annotationResizeConfirmPending], "original")
	assert.Contains(t, got.Status.ResizeConfirmState, "200m")
	assert.Contains(t, got.Status.ResizeConfirmState, "400m")

	r.clearConfirmMemory(policy)
	reloaded := got.DeepCopy()
	savedStatus := reloaded.Status.ResizeConfirmState
	delete(reloaded.Annotations, annotationResizeConfirmPending)
	assert.False(t, r.shrinkOneEnvelope(context.Background(), reloaded, pod))
	assert.Empty(t, preemptionPod(t, r, pod.Name).Annotations[resize.AnnotationEnvelopeBaseline])
	_, confirmed := r.reconcileResizeConfirm(context.Background(), reloaded, []client.Object{preemptionDeploy()})
	assert.False(t, confirmed)
	livePod, err := r.Clientset.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, livePod.Spec.Containers[0].Resources.Requests.Cpu().Equal(preemptionQty(t, "400m")))
	assert.True(t, livePod.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "200m")))

	reset, err := r.Clientset.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	reset.Spec = pod.Spec
	_, err = r.Clientset.CoreV1().Pods(pod.Namespace).Update(context.Background(), reset, metav1.UpdateOptions{})
	require.NoError(t, err)
	reset.Status = pod.Status
	_, err = r.Clientset.CoreV1().Pods(pod.Namespace).UpdateStatus(context.Background(), reset, metav1.UpdateOptions{})
	require.NoError(t, err)
	forged := entry
	forged.PreRaise = &corev1.ResourceRequirements{Requests: corev1.ResourceList{
		corev1.ResourceCPU:    preemptionQty(t, "50"),
		corev1.ResourceMemory: preemptionQty(t, "512Mi"),
	}}
	raw, err := json.Marshal([]resizeConfirmEntry{forged})
	require.NoError(t, err)
	var current attunev1alpha1.AttunePolicy
	require.NoError(t, live.Get(context.Background(), key, &current))
	current.Status.ResizeConfirmState = savedStatus
	require.NoError(t, live.Status().Update(context.Background(), &current))
	if current.Annotations == nil {
		current.Annotations = map[string]string{}
	}
	current.Annotations[annotationResizeConfirmPending] = string(raw)
	r.clearConfirmMemory(&current)
	_, confirmed = r.reconcileResizeConfirm(context.Background(), &current, []client.Object{preemptionDeploy()})
	assert.False(t, confirmed)
	livePod, err = r.Clientset.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, livePod.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "200m")), "got %s", livePod.Spec.Resources.Requests.Cpu().String())
}

func TestConfirmMemoryRevertsAfterPatchFailure(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "800m", "800m")
	reviewDeferred(pod)
	policy := reviewPolicy("confirm-memory")
	entry := reviewEntry(t, pod, "400m", "800m")
	scheme := testScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(policy.DeepCopy(), preemptionDeploy(), pod).
		WithStatusSubresource(&attunev1alpha1.AttunePolicy{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, ok := obj.(*attunev1alpha1.AttunePolicy); ok {
					return errors.New("policy patch denied")
				}
				return cl.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	r := NewAttunePolicyReconciler()
	r.Client = c
	r.Scheme = scheme
	r.Clientset = kubefake.NewSimpleClientset(pod.DeepCopy())
	r.Capabilities = &cluster.Capabilities{Major: 1, Minor: 38, SchedulerResizePreemption: true, InPlacePodLevelResources: true}
	require.Error(t, r.writeResizeConfirmEntries(context.Background(), policy, []resizeConfirmEntry{entry}, nil, nil))

	var reloaded attunev1alpha1.AttunePolicy
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}, &reloaded))
	assert.Empty(t, reloaded.Annotations[annotationResizeConfirmPending])
	assert.Contains(t, reloaded.Status.ResizeConfirmState, "200m")
	assert.Contains(t, reloaded.Status.ResizeConfirmState, "400m")
	r.clearConfirmMemory(&reloaded)
	assert.False(t, r.shrinkOneEnvelope(context.Background(), &reloaded, pod))
	assert.Empty(t, preemptionPod(t, r, pod.Name).Annotations[resize.AnnotationEnvelopeBaseline])

	hist, confirmed := r.reconcileResizeConfirm(context.Background(), &reloaded, []client.Object{preemptionDeploy()})
	assert.False(t, confirmed)
	require.NotEmpty(t, hist)
	live, err := r.Clientset.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, live.Spec.Containers[0].Resources.Requests.Cpu().Equal(preemptionQty(t, "400m")))
	assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "200m")))
}

func TestLoadConfirmPrefersMemory(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "800m", "800m")
	policy := reviewPolicy("confirm-memory-wins")
	stale := reviewEntry(t, pod, "400m", "800m")
	stale.Looks = 1
	extra := stale
	extra.Container = "sidecar"
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{stale, extra}))
	newer := stale
	newer.Looks = 5
	newer.Refused = true
	r := NewAttunePolicyReconciler()
	r.rememberConfirm(policy, []resizeConfirmEntry{newer})
	policy.Annotations[annotationResizeConfirmPending] = "{"
	got, ok := loadConfirmEntries(context.Background(), r, policy)
	require.True(t, ok)
	require.Len(t, got, 1)
	assert.Equal(t, 5, got[0].Looks)
	assert.True(t, got[0].Refused)
	assert.Equal(t, "main", got[0].Container)
	r.clearConfirmMemory(policy)
	policy.Annotations = nil
	got, ok = loadConfirmEntries(context.Background(), r, policy)
	require.True(t, ok)
	require.Len(t, got, 2)
	assert.Equal(t, 1, got[0].Looks)
	assert.False(t, got[0].Refused)
}

func TestConfirmTrackingRewritesOlderWindow(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "800m", "800m")
	pod.Annotations = map[string]string{
		annotationResizedAt:                  "2020-01-01T00:00:00Z",
		annotationOriginalCPUPrefix + "main": "100m",
	}
	policy := reviewPolicy("confirm-older-window")
	entry := reviewEntry(t, pod, "400m", "800m")
	entry.Workload = "confirm-older-window"
	entry.ResizedAt = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	r, _ := reviewConfirmReconciler(t, policy, pod)
	hist, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
	assert.True(t, confirmed)
	require.NotEmpty(t, hist)
	stored := preemptionPod(t, r, pod.Name)
	assert.Equal(t, entry.ResizedAt.Format(time.RFC3339), stored.Annotations[annotationResizedAt])
	assert.Equal(t, "400m", stored.Annotations[annotationOriginalCPUPrefix+"main"])
	assert.Equal(t, "200m", stored.Annotations[resize.AnnotationEnvelopeBaselineCPURequest])
}

func TestResizeConfirmIgnoresAnnotationQuantities(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "800m", "800m")
	reviewDeferred(pod)
	policy := reviewPolicy("confirm-forged-qty")
	forged := reviewEntry(t, pod, "1m", "800m")
	forged.Workload = "forged-workload"
	forged.PreRaise = &corev1.ResourceRequirements{Requests: corev1.ResourceList{
		corev1.ResourceCPU:    preemptionQty(t, "50"),
		corev1.ResourceMemory: preemptionQty(t, "512Mi"),
	}}
	raw, err := json.Marshal([]resizeConfirmEntry{forged})
	require.NoError(t, err)
	policy.Annotations = map[string]string{annotationResizeConfirmPending: string(raw)}
	r, cs := reviewConfirmReconciler(t, policy, pod)
	before := promtestutil.ToFloat64(operatormetrics.ResizeTotal.WithLabelValues(pod.Namespace, forged.Workload, "cpu", "success"))
	hist, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
	assert.False(t, confirmed)
	assert.Empty(t, hist)
	assert.Equal(t, 0, preemptionResizeUpdates(cs))
	live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, live.Spec.Containers[0].Resources.Requests.Cpu().Equal(preemptionQty(t, "800m")))
	assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "800m")))
	assert.Equal(t, before, promtestutil.ToFloat64(operatormetrics.ResizeTotal.WithLabelValues(pod.Namespace, forged.Workload, "cpu", "success")))
	assert.Empty(t, preemptionPod(t, r, pod.Name).Annotations[annotationResizedAt])
}

func TestResizeConfirmWriteRechecksUID(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "800m", "800m")
	pod.UID = "live"
	reviewDeferred(pod)
	policy := reviewPolicy("confirm-uid-write")
	entry := reviewEntry(t, pod, "400m", "800m")
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	r, cs := reviewConfirmReconciler(t, policy, pod)
	var gets atomic.Int32
	cs.PrependReactor("get", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		get, ok := action.(clienttesting.GetAction)
		if !ok || get.GetSubresource() != "" || get.GetName() != pod.Name {
			return false, nil, nil
		}
		out := pod.DeepCopy()
		if gets.Add(1) > 1 {
			out.UID = "replaced"
		}
		return true, out, nil
	})
	hist, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
	assert.False(t, confirmed)
	assert.Empty(t, hist)
	assert.Equal(t, 0, preemptionResizeUpdates(cs))
	assert.Empty(t, policy.Annotations[annotationResizeConfirmPending])
	live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, live.Spec.Containers[0].Resources.Requests.Cpu().Equal(preemptionQty(t, "800m")))
}

func TestResizeConfirmSnapshotUnderSumKeepsPreRaise(t *testing.T) {
	t.Parallel()
	pod := reviewGrowPod(t, "800m", "800m")
	reviewDeferred(pod)
	pod.Annotations = map[string]string{
		resize.AnnotationOriginalPodResources:     "true",
		resize.AnnotationOriginalPodCPURequest:    "200m",
		resize.AnnotationOriginalPodMemoryRequest: "512Mi",
		resize.AnnotationOriginalPodCPULimit:      "1000m",
		resize.AnnotationOriginalPodMemoryLimit:   "1Gi",
	}
	policy := reviewPolicy("confirm-snap-under")
	entry := reviewEntry(t, pod, "400m", "800m")
	entry.PreRaise = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    preemptionQty(t, "800m"),
			corev1.ResourceMemory: preemptionQty(t, "512Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    preemptionQty(t, "1000m"),
			corev1.ResourceMemory: preemptionQty(t, "1Gi"),
		},
	}
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	r, cs := reviewConfirmReconciler(t, policy, pod)
	_, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
	assert.False(t, confirmed)
	live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, live.Spec.Containers[0].Resources.Requests.Cpu().Equal(preemptionQty(t, "400m")))
	require.NotNil(t, live.Spec.Resources)
	assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "800m")), "got %s", live.Spec.Resources.Requests.Cpu().String())
}
