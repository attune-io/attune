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
	"testing"
	"time"

	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
	"github.com/attune-io/attune/internal/cluster"
	"github.com/attune-io/attune/internal/operatormetrics"
	"github.com/attune-io/attune/internal/resize"
)

func preemptionQty(t *testing.T, raw string) resource.Quantity {
	t.Helper()
	q, err := resource.ParseQuantity(raw)
	require.NoError(t, err)
	return q
}

func TestResizeConfirmDefersTracking(t *testing.T) {
	t.Parallel()

	t.Run("submit leaves confirm pending and no resized-at", func(t *testing.T) {
		t.Parallel()
		r, policy, pod, cs := preemptionSubmitFixture(t)
		count, history := r.executeResizes(context.Background(), policy, []client.Object{preemptionDeploy()}, preemptionRecs(), podMap("api-server", pod), nil, nil)
		assert.Equal(t, 0, count)
		assert.Empty(t, history)
		stored := preemptionPod(t, r, pod.Name)
		assert.Empty(t, stored.Annotations[annotationResizedAt])
		assert.Empty(t, stored.Annotations[resize.AnnotationEnvelopeBaseline])
		entries, ok := decodeResizeConfirm(policy)
		require.True(t, ok)
		require.Len(t, entries, 1)
		assert.Equal(t, 1, entries[0].Looks)
		require.NotNil(t, entries[0].PreRaise)
		assert.True(t, entries[0].PreRaise.Requests.Cpu().Equal(preemptionQty(t, "200m")))
		live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.True(t, live.Spec.Containers[0].Resources.Requests.Cpu().Equal(preemptionQty(t, "800m")))
	})

	t.Run("success follow-up records the pre-resize request", func(t *testing.T) {
		t.Parallel()
		r, policy, pod, cs := preemptionSubmitFixture(t)
		_, _ = r.executeResizes(context.Background(), policy, []client.Object{preemptionDeploy()}, preemptionRecs(), podMap("api-server", pod), nil, nil)
		cs.ClearActions()
		hist, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
		require.True(t, confirmed)
		require.NotEmpty(t, hist)
		for _, h := range hist {
			assert.Equal(t, attunev1alpha1.ResizeResultSuccess, h.Result)
		}
		stored := preemptionPod(t, r, pod.Name)
		assert.NotEmpty(t, stored.Annotations[annotationResizedAt])
		assert.NotEmpty(t, policy.Annotations[lastResizeAnnotation])
		assert.Equal(t, "400m", stored.Annotations[annotationOriginalCPUPrefix+"main"])
		assert.Equal(t, "200m", stored.Annotations[resize.AnnotationEnvelopeBaselineCPURequest])
		assert.Equal(t, "800m", stored.Annotations[resize.AnnotationEnvelopeLastCPURequest])
		assert.Equal(t, 0, preemptionResizeUpdates(cs))
		_, ok := decodeResizeConfirm(policy)
		assert.True(t, ok)
		assert.Empty(t, policy.Annotations[annotationResizeConfirmPending])
	})

	t.Run("deferred follow-up restores the pre-raise envelope", func(t *testing.T) {
		t.Parallel()
		r, policy, pod := preemptionDeferredFixture(t, false, "confirm-deferred")
		require.True(t, r.allWorkloadsCooling(policy, []string{"api-server"}))
		stamped := policy.Annotations[lastResizeAnnotation]
		before := promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name))
		hist, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
		assert.False(t, confirmed)
		require.NotEmpty(t, hist)
		for _, h := range hist {
			if h.Resource != "cpu" {
				continue
			}
			assert.Equal(t, attunev1alpha1.ResizeResultReverted, h.Result)
			assert.Equal(t, reasonResizePreemptionRefused, h.Reason)
			assert.Equal(t, "800m", h.From)
			assert.Equal(t, "400m", h.To)
		}
		live, err := r.Clientset.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.True(t, live.Spec.Containers[0].Resources.Requests.Cpu().Equal(preemptionQty(t, "400m")))
		require.NotNil(t, live.Spec.Resources)
		assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "200m")))
		stored := preemptionPod(t, r, pod.Name)
		assert.Empty(t, stored.Annotations[annotationResizedAt])
		assert.Empty(t, stored.Annotations[resize.AnnotationEnvelopeBaseline])
		assert.Equal(t, "800m", stored.Annotations[preemptionHoldKey(annotationPreemptionHoldCPUPrefix, "main")])
		assert.Empty(t, stored.Annotations[preemptionHoldKey(annotationPreemptionHoldMemPrefix, "main")])
		assert.Equal(t, before+1, promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name)))
		assert.Empty(t, policy.Annotations[annotationResizeConfirmPending])
		assert.Equal(t, stamped, policy.Annotations[lastResizeAnnotation])
	})

	t.Run("already restored drops the entry with no success", func(t *testing.T) {
		t.Parallel()
		r, policy, pod := preemptionDeferredFixture(t, true, "confirm-restored")
		cs := r.Clientset.(*kubefake.Clientset)
		cs.ClearActions()
		stamped := policy.Annotations[lastResizeAnnotation]
		before := promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name))
		hist, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
		assert.False(t, confirmed)
		require.NotEmpty(t, hist)
		for _, h := range hist {
			if h.Resource != "cpu" {
				continue
			}
			assert.Equal(t, attunev1alpha1.ResizeResultReverted, h.Result)
			assert.Equal(t, "800m", h.From)
			assert.Equal(t, "400m", h.To)
		}
		assert.Equal(t, 0, preemptionResizeUpdates(cs))
		assert.Empty(t, policy.Annotations[annotationResizeConfirmPending])
		assert.Equal(t, stamped, policy.Annotations[lastResizeAnnotation])
		assert.Equal(t, before+1, promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name)))
		stored := preemptionPod(t, r, pod.Name)
		assert.Empty(t, stored.Annotations[annotationResizedAt])
		assert.Empty(t, stored.Annotations[resize.AnnotationEnvelopeBaseline])
		var saved attunev1alpha1.AttunePolicy
		require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}, &saved))
		assert.Equal(t, 1, revertedPairCount(saved.Status.ResizeHistory, "api-server"))
		_, _ = r.reconcileResizeConfirm(context.Background(), &saved, []client.Object{preemptionDeploy()})
		assert.Equal(t, before+1, promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name)))
		require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}, &saved))
		assert.Equal(t, 1, revertedPairCount(saved.Status.ResizeHistory, "api-server"))
	})
}

func TestResizeConfirmRevertsWhileCooling(t *testing.T) {
	t.Parallel()
	r, policy, _ := preemptionDeferredFixture(t, false, "confirm-cooling")
	assert.False(t, autoRevertEnabled(policy.Spec.UpdateStrategy))
	require.True(t, r.allWorkloadsCooling(policy, []string{"api-server"}))
	_, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
	assert.False(t, confirmed)
	live, err := r.Clientset.CoreV1().Pods("default").Get(context.Background(), "api-server-abc-1", metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(preemptionQty(t, "200m")))
}

func TestResizeConfirmRequeueIsTwoSeconds(t *testing.T) {
	t.Parallel()
	policy := newTestPolicy("p", "default")
	policy.Spec.UpdateStrategy.AutoRevert = boolPtr(false)
	entry := resizeConfirmEntry{Namespace: "default", Name: "pod", Container: "main", Looks: 1}
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	got := applyResizeConfirmRequeue(time.Hour, policy)
	assert.Equal(t, resize.ResizeConfirmTimeout, got)
	assert.NotEqual(t, time.Hour, got)

	entry.Looks = resizeConfirmSlowLooks
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	slow := applyResizeConfirmRequeue(time.Hour, policy)
	assert.Equal(t, getObservationPeriod(policy), slow)
	assert.NotEqual(t, resize.ResizeConfirmTimeout, slow)
}

func TestPreemptionUpperBoundSkipsIncrease(t *testing.T) {
	t.Parallel()
	const nodeName = "upper-node"
	pod := newResizePod("api-server", "500m", "512Mi", "1000m", "1Gi")
	pod.Spec.NodeName = nodeName
	neighbor := neighborPod("other", nodeName, "100m", "128Mi")
	neighbor.Status.AllocatedResources = corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("2000m"),
		corev1.ResourceMemory: resource.MustParse("128Mi"),
	}
	node := neighborTestNode(nodeName, "1500m", "8Gi")
	scheme := testScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod, node, neighbor).Build()
	cs := kubefake.NewSimpleClientset(pod.DeepCopy(), neighbor.DeepCopy(), node.DeepCopy())
	r := NewAttunePolicyReconciler()
	r.Client = c
	r.Scheme = scheme
	r.Clientset = cs
	r.Capabilities = &cluster.Capabilities{SchedulerResizePreemption: true}
	policy := newTestPolicy("upper", "default")
	falseVal := false
	policy.Spec.UpdateStrategy.AllowResizePreemption = &falseVal
	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("700m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("1000m"),
			corev1.ResourceMemory: resource.MustParse("1Gi"),
		},
	}
	rec := attunev1alpha1.ContainerRecommendation{Name: "main"}
	ctx := r.contextWithPreemption(context.Background(), policy)
	skip, reason := r.shouldSkipResize(ctx, pod, rec, target, nil)
	assert.True(t, skip, reason)
	assert.Contains(t, reason, "neighbors")

	skip, _ = r.shouldSkipResize(context.Background(), pod, rec, target, nil)
	assert.False(t, skip)
}

func TestTrackingCleanupKeepsPreemptionHold(t *testing.T) {
	t.Parallel()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
		preemptionHoldKey(annotationPreemptionHoldCPUPrefix, "main"): "800m",
		preemptionHoldKey(annotationPreemptionHoldMemPrefix, "main"): "1Gi",
		annotationResizedAt: "2026-01-01T00:00:00Z",
	}}}
	raw, err := trackingCleanupMergePatch(pod)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), annotationPreemptionHoldCPUPrefix)
	assert.NotContains(t, string(raw), annotationPreemptionHoldMemPrefix)
	assert.Contains(t, string(raw), annotationResizedAt)
}

func preemptionSubmitFixture(t *testing.T) (*AttunePolicyReconciler, *attunev1alpha1.AttunePolicy, *corev1.Pod, *kubefake.Clientset) {
	t.Helper()
	pod := newResizePod("api-server", "400m", "512Mi", "1000m", "1Gi")
	pod.Spec.Resources = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    preemptionQty(t, "200m"),
			corev1.ResourceMemory: preemptionQty(t, "512Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("1000m"),
			corev1.ResourceMemory: resource.MustParse("1Gi"),
		},
	}
	policy := newTestPolicy("test-policy", "default")
	policy.Spec.UpdateStrategy.Type = attunev1alpha1.UpdateTypeAuto
	policy.Spec.UpdateStrategy.AutoRevert = boolPtr(false)
	deploy := preemptionDeploy()
	scheme := testScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy, deploy, pod).WithStatusSubresource(&attunev1alpha1.AttunePolicy{}).Build()
	cs := kubefake.NewSimpleClientset(pod.DeepCopy())
	r := NewAttunePolicyReconciler()
	r.Client = c
	r.Scheme = scheme
	r.Clientset = cs
	r.Capabilities = &cluster.Capabilities{
		Major:                     1,
		Minor:                     38,
		SchedulerResizePreemption: true,
		InPlacePodLevelResources:  true,
	}
	return r, policy, pod, cs
}

func preemptionDeferredFixture(t *testing.T, alreadyRestored bool, policyName string) (*AttunePolicyReconciler, *attunev1alpha1.AttunePolicy, *corev1.Pod) {
	t.Helper()
	cpu := "800m"
	envCPU := "800m"
	if alreadyRestored {
		cpu = "400m"
		envCPU = "200m"
	}
	pod := newResizePod("api-server", cpu, "512Mi", "1000m", "1Gi")
	pod.Spec.Resources = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    preemptionQty(t, envCPU),
			corev1.ResourceMemory: preemptionQty(t, "512Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    preemptionQty(t, "1000m"),
			corev1.ResourceMemory: preemptionQty(t, "1Gi"),
		},
	}
	pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
		Type:   corev1.PodResizePending,
		Status: corev1.ConditionTrue,
		Reason: corev1.PodReasonDeferred,
	})
	policy := newTestPolicy(policyName, "default")
	policy.Spec.UpdateStrategy.Type = attunev1alpha1.UpdateTypeAuto
	policy.Spec.UpdateStrategy.AutoRevert = boolPtr(false)
	policy.Annotations = map[string]string{
		lastResizeAnnotation: time.Now().UTC().Format(time.RFC3339),
	}
	entry := resizeConfirmEntry{
		Namespace: "default",
		Name:      pod.Name,
		Container: "main",
		Workload:  "api-server",
		Looks:     1,
		Original: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    preemptionQty(t, "400m"),
				corev1.ResourceMemory: preemptionQty(t, "512Mi"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    preemptionQty(t, "1000m"),
				corev1.ResourceMemory: preemptionQty(t, "1Gi"),
			},
		},
		Target: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    preemptionQty(t, "800m"),
				corev1.ResourceMemory: preemptionQty(t, "512Mi"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    preemptionQty(t, "1000m"),
				corev1.ResourceMemory: preemptionQty(t, "1Gi"),
			},
		},
		PreRaise: &corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    preemptionQty(t, "200m"),
				corev1.ResourceMemory: preemptionQty(t, "512Mi"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1000m"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
			},
		},
		ResizedAt: time.Now().Add(-time.Second),
	}
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	scheme := testScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy, pod).WithStatusSubresource(&attunev1alpha1.AttunePolicy{}).Build()
	cs := kubefake.NewSimpleClientset(pod.DeepCopy())
	r := NewAttunePolicyReconciler()
	r.Client = c
	r.Scheme = scheme
	r.Clientset = cs
	r.Capabilities = &cluster.Capabilities{SchedulerResizePreemption: true, InPlacePodLevelResources: true}
	return r, policy, pod
}

func preemptionDeploy() client.Object {
	return newTestDeployment("api-server", "default", map[string]string{"app": "api-server"})
}

func preemptionRecs() []attunev1alpha1.WorkloadRecommendation {
	return []attunev1alpha1.WorkloadRecommendation{
		newResizeRecommendation("api-server", "400m", "512Mi", "1000m", "1Gi", "800m", "512Mi", "1000m", "1Gi"),
	}
}

func preemptionPod(t *testing.T, r *AttunePolicyReconciler, name string) corev1.Pod {
	t.Helper()
	var stored corev1.Pod
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "default"}, &stored))
	return stored
}

func preemptionResizeUpdates(cs *kubefake.Clientset) int {
	n := 0
	for _, action := range cs.Actions() {
		if action.GetVerb() == "update" && action.GetSubresource() == "resize" {
			n++
		}
	}
	return n
}

func writeEntriesForTest(policy *attunev1alpha1.AttunePolicy, entries []resizeConfirmEntry) error {
	if policy.Annotations == nil {
		policy.Annotations = map[string]string{}
	}
	if len(entries) == 0 {
		delete(policy.Annotations, annotationResizeConfirmPending)
		policy.Status.ResizeConfirmState = ""
		return nil
	}
	full, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	policy.Status.ResizeConfirmState = string(full)
	raw, err := json.Marshal(confirmWakes(entries))
	if err != nil {
		return err
	}
	policy.Annotations[annotationResizeConfirmPending] = string(raw)
	return nil
}
