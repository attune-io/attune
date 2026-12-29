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
	"sync/atomic"
	"testing"
	"time"

	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
	"github.com/attune-io/attune/internal/cluster"
	"github.com/attune-io/attune/internal/operatormetrics"
)

func TestUnrestoredDeferredRevertDoesNotRefundUntilRecorded(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	const workload = "unrestored-app"
	pod := newResizePod(workload, "400m", "512Mi", "1000m", "1Gi")
	pod.Spec.Resources = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    preemptionQty(t, "200m"),
			corev1.ResourceMemory: preemptionQty(t, "512Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    preemptionQty(t, "1000m"),
			corev1.ResourceMemory: preemptionQty(t, "1Gi"),
		},
	}
	policy := newTestPolicy("unrestored-refund", "default")
	policy.Spec.UpdateStrategy.Type = attunev1alpha1.UpdateTypeAuto
	policy.Spec.UpdateStrategy.AutoRevert = boolPtr(false)
	rate := preemptionQty(t, "1")
	policy.Spec.UpdateStrategy.MaxCPUIncreasePerMinute = &rate
	deploy := newTestDeployment(workload, "default", map[string]string{"app": workload})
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
	r.SetNowFunc(func() time.Time { return now })
	recs := []attunev1alpha1.WorkloadRecommendation{
		newResizeRecommendation(workload, "400m", "512Mi", "1000m", "1Gi", "800m", "512Mi", "1000m", "1Gi"),
	}
	var writes atomic.Int32
	swallow := atomic.Bool{}
	swallow.Store(true)
	cs.PrependReactor("update", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		upd, ok := action.(clienttesting.UpdateAction)
		if !ok || upd.GetSubresource() != "resize" {
			return false, nil, nil
		}
		if writes.Add(1) == 1 || !swallow.Load() {
			return false, nil, nil
		}
		return true, nil, nil
	})
	cs.PrependReactor("get", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if writes.Load() == 0 {
			return false, nil, nil
		}
		get, ok := action.(clienttesting.GetAction)
		if !ok || get.GetSubresource() != "" || get.GetName() != pod.Name {
			return false, nil, nil
		}
		obj, err := cs.Tracker().Get(corev1.SchemeGroupVersion.WithResource("pods"), get.GetNamespace(), get.GetName())
		if err != nil {
			return true, nil, err
		}
		fresh := obj.(*corev1.Pod).DeepCopy()
		fresh.Status.Conditions = append(fresh.Status.Conditions, corev1.PodCondition{
			Type:   corev1.PodResizePending,
			Status: corev1.ConditionTrue,
			Reason: corev1.PodReasonDeferred,
		})
		return true, fresh, nil
	})

	before := promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name))
	cpuRev := promtestutil.ToFloat64(operatormetrics.ResizeTotal.WithLabelValues(pod.Namespace, workload, "cpu", "reverted"))
	memRev := promtestutil.ToFloat64(operatormetrics.ResizeTotal.WithLabelValues(pod.Namespace, workload, "memory", "reverted"))
	count, history := r.executeResizes(context.Background(), policy, []client.Object{deploy}, recs, podMap(workload, pod), nil, nil)
	assert.Equal(t, 0, count)
	assert.Empty(t, history)
	assert.GreaterOrEqual(t, int(writes.Load()), 2, "grow then a revert write that does not land")
	bucket := r.sharedIncreaseRateBucket(policy)
	require.NotNil(t, bucket)
	assert.Equal(t, int64(600), bucket.cpu)
	assert.Equal(t, before, promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name)))
	assert.Equal(t, cpuRev, promtestutil.ToFloat64(operatormetrics.ResizeTotal.WithLabelValues(pod.Namespace, workload, "cpu", "reverted")))
	assert.Equal(t, memRev, promtestutil.ToFloat64(operatormetrics.ResizeTotal.WithLabelValues(pod.Namespace, workload, "memory", "reverted")))
	entries, ok := decodeResizeConfirm(policy)
	require.True(t, ok)
	require.Len(t, entries, 1)

	swallow.Store(false)
	_, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{deploy})
	assert.False(t, confirmed)
	key := types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}
	var stored attunev1alpha1.AttunePolicy
	require.NoError(t, r.Get(context.Background(), key, &stored))
	assert.Equal(t, 1, revertedPairCount(stored.Status.ResizeHistory, workload))
	assert.Equal(t, before+1, promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name)))
	assert.Equal(t, cpuRev+1, promtestutil.ToFloat64(operatormetrics.ResizeTotal.WithLabelValues(pod.Namespace, workload, "cpu", "reverted")))
	assert.Equal(t, memRev+1, promtestutil.ToFloat64(operatormetrics.ResizeTotal.WithLabelValues(pod.Namespace, workload, "memory", "reverted")))
	assert.Equal(t, int64(1000), bucket.cpu)

	_, _ = r.reconcileResizeConfirm(context.Background(), &stored, []client.Object{deploy})
	assert.Equal(t, before+1, promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name)))
	assert.Equal(t, int64(1000), bucket.cpu)
	require.NoError(t, r.Get(context.Background(), key, &stored))
	assert.Equal(t, 1, revertedPairCount(stored.Status.ResizeHistory, workload))
}

func TestConfirmStoreFailureSkipsNewResize(t *testing.T) {
	t.Parallel()
	r, policy, pod, cs := preemptionSubmitFixture(t)
	ctx := withResizeCycle(context.Background())
	noteConfirmStoreErr(ctx, errors.New("wake list"))
	count, history := r.executeResizes(ctx, policy, []client.Object{preemptionDeploy()}, preemptionRecs(), podMap("api-server", pod), nil, nil)
	assert.Equal(t, 0, count)
	assert.Empty(t, history)
	assert.Equal(t, 0, preemptionResizeUpdates(cs))
}

func TestConfirmStoreFailureKeepsAppliedHistoryAndSkipsNextResize(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	api := newResizePod("api-server", "400m", "512Mi", "1000m", "1Gi")
	worker := newResizePod("worker", "400m", "512Mi", "1000m", "1Gi")
	never := corev1.PreemptNever
	worker.Spec.PreemptionPolicy = &never
	policy := reviewPolicy("confirm-store-history")
	deployA := preemptionDeploy()
	deployB := newTestDeployment("worker", "default", map[string]string{"app": "worker"})
	scheme := testScheme()
	base := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(policy, deployA, deployB, api, worker).
		WithStatusSubresource(&attunev1alpha1.AttunePolicy{}).
		Build()
	r := NewAttunePolicyReconciler()
	r.Client = denyConfirmAnnotationClient{Client: base}
	r.Scheme = scheme
	cs := kubefake.NewSimpleClientset(api.DeepCopy(), worker.DeepCopy())
	r.Clientset = cs
	r.Capabilities = &cluster.Capabilities{
		Major:                     1,
		Minor:                     38,
		SchedulerResizePreemption: true,
		InPlacePodLevelResources:  true,
	}
	r.SetNowFunc(func() time.Time { return now })
	var apiWrites atomic.Int32
	cs.PrependReactor("update", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		upd, ok := action.(clienttesting.UpdateAction)
		if !ok || upd.GetSubresource() != "resize" {
			return false, nil, nil
		}
		obj, ok := upd.GetObject().(*corev1.Pod)
		if !ok || obj.Name != api.Name {
			return false, nil, nil
		}
		if apiWrites.Add(1) == 1 {
			return false, nil, nil
		}
		return true, nil, nil
	})
	cs.PrependReactor("get", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if apiWrites.Load() == 0 {
			return false, nil, nil
		}
		get, ok := action.(clienttesting.GetAction)
		if !ok || get.GetSubresource() != "" || get.GetName() != api.Name {
			return false, nil, nil
		}
		obj, err := cs.Tracker().Get(corev1.SchemeGroupVersion.WithResource("pods"), get.GetNamespace(), get.GetName())
		if err != nil {
			return true, nil, err
		}
		fresh := obj.(*corev1.Pod).DeepCopy()
		fresh.Status.Conditions = append(fresh.Status.Conditions, corev1.PodCondition{
			Type:   corev1.PodResizePending,
			Status: corev1.ConditionTrue,
			Reason: corev1.PodReasonDeferred,
		})
		return true, fresh, nil
	})

	ctx := withResizeCycle(context.Background())
	recs := []attunev1alpha1.WorkloadRecommendation{
		newResizeRecommendation("worker", "400m", "512Mi", "1000m", "1Gi", "800m", "512Mi", "1000m", "1Gi"),
		newResizeRecommendation("api-server", "400m", "512Mi", "1000m", "1Gi", "800m", "512Mi", "1000m", "1Gi"),
	}
	workloads := []client.Object{deployA, deployB}
	pods := map[string][]corev1.Pod{"worker": {*worker}, "api-server": {*api}}
	_, history := r.executeResizes(ctx, policy, workloads, recs, pods, nil, nil)
	require.NotEmpty(t, history, "the applied resize must return history")
	require.Error(t, resizeCycleErr(ctx))
	policy.Status.ResizeHistory = appendHistory(policy.Status.ResizeHistory, history, maxHistoryEntries)
	key := types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}
	err := r.finishConfirmStoreFailure(ctx, policy, key, history, false, now)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "storing resize confirm")
	var stored attunev1alpha1.AttunePolicy
	require.NoError(t, r.Get(context.Background(), key, &stored))
	cpu, _ := successPairCount(stored.Status.ResizeHistory, "worker")
	assert.Equal(t, 1, cpu, "applied resize history must be stored before the confirm error returns")

	worker.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = preemptionQty(t, "400m")
	live, getErr := cs.CoreV1().Pods(worker.Namespace).Get(context.Background(), worker.Name, metav1.GetOptions{})
	require.NoError(t, getErr)
	live.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = preemptionQty(t, "400m")
	_, getErr = cs.CoreV1().Pods(worker.Namespace).Update(context.Background(), live, metav1.UpdateOptions{})
	require.NoError(t, getErr)
	cs.ClearActions()
	pods["worker"] = []corev1.Pod{*worker}
	count, again := r.executeResizes(ctx, policy, workloads, recs, pods, nil, nil)
	assert.Equal(t, 0, count)
	assert.Empty(t, again)
	assert.Equal(t, 0, preemptionResizeUpdates(cs), "a failed confirm store must not start another resize")
}
