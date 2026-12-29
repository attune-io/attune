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
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
	"github.com/attune-io/attune/internal/cluster"
	rsmetrics "github.com/attune-io/attune/internal/metrics"
	"github.com/attune-io/attune/internal/operatormetrics"
	"github.com/attune-io/attune/internal/resize"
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
	err := r.finishConfirmStoreFailure(ctx, policy, key, history)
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

func TestTwoReplicaDeferredRevertRefundsEachPodOnce(t *testing.T) {
	t.Parallel()
	const workload = "two-replica-app"
	at := time.Date(2026, 12, 28, 11, 0, 0, 0, time.UTC)
	podA := reviewGrowPod(t, "800m", "800m")
	podA.UID = "uid-a"
	reviewDeferred(podA)
	podB := podA.DeepCopy()
	podB.Name = "api-server-abc-2"
	podB.UID = "uid-b"
	policy := reviewPolicy("two-replica-refund")
	rate := preemptionQty(t, "1")
	policy.Spec.UpdateStrategy.MaxCPUIncreasePerMinute = &rate
	entryA := reviewEntry(t, podA, "400m", "800m")
	entryA.Workload = workload
	entryA.ResizedAt = at
	entryB := reviewEntry(t, podB, "400m", "800m")
	entryB.Workload = workload
	entryB.ResizedAt = at
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entryA, entryB}))
	r, _ := reviewConfirmReconciler(t, policy, podA, podB.DeepCopy())
	r.SetNowFunc(func() time.Time { return at })
	bucket := r.sharedIncreaseRateBucket(policy)
	require.NotNil(t, bucket)
	require.True(t, bucket.tryDraw(800, 0, at))
	assert.Equal(t, int64(200), bucket.cpu)
	before := promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name))

	_, confirmed := r.reconcileResizeConfirm(context.Background(), policy, []client.Object{preemptionDeploy()})
	assert.False(t, confirmed)
	key := types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}
	var stored attunev1alpha1.AttunePolicy
	require.NoError(t, r.Get(context.Background(), key, &stored))
	assert.Equal(t, 1, revertedPairCount(stored.Status.ResizeHistory, workload), "sibling pods share one history row")
	assert.Equal(t, before+2, promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name)))
	assert.Equal(t, int64(1000), bucket.cpu, "each pod's draw is refunded once")

	_, _ = r.reconcileResizeConfirm(context.Background(), &stored, []client.Object{preemptionDeploy()})
	assert.Equal(t, before+2, promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name)))
	assert.Equal(t, int64(1000), bucket.cpu)
}

func TestReconcile_ConfirmStoreFailureStampsCooldownOnNextCycle(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC)
	hold := newResizePod("api-server", "100m", "64Mi", "1000m", "1Gi")
	hold.Name = "api-server-hold"
	okPod := hold.DeepCopy()
	okPod.Name = "api-server-ok"
	never := corev1.PreemptNever
	okPod.Spec.PreemptionPolicy = &never
	policy := newTestPolicy("confirm-reconcile-stamp", "default")
	policy.Spec.UpdateStrategy.Type = attunev1alpha1.UpdateTypeAuto
	policy.Spec.UpdateStrategy.AutoRevert = boolPtr(false)
	policy.Spec.CPU.MaxChangePercent = int32Ptr(100)
	policy.Spec.UpdateStrategy.Cooldown = &metav1.Duration{Duration: time.Hour}
	deploy := newTestDeployment("api-server", "default", map[string]string{"app": "api-server"})
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	var deny atomic.Bool
	deny.Store(true)
	scheme := testScheme()
	base := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ns, policy, deploy, hold, okPod).
		WithStatusSubresource(&attunev1alpha1.AttunePolicy{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, isPolicy := obj.(*attunev1alpha1.AttunePolicy); isPolicy && deny.Load() {
					raw, err := patch.Data(obj)
					if err == nil && bytes.Contains(raw, []byte(annotationResizeConfirmPending)) {
						return errors.New("confirm annotation denied")
					}
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	r := NewAttunePolicyReconciler()
	r.Client = base
	r.Scheme = scheme
	r.MetricsFactory = mockMetricsFactory(&mockCollector{
		queryRangeFunc: func(context.Context, string, time.Time, time.Time, time.Duration) ([]rsmetrics.Sample, error) {
			return generateSamples(200, 0.5), nil
		},
	})
	r.RequeueJitter = 0
	r.Clientset = kubefake.NewSimpleClientset(hold.DeepCopy(), okPod.DeepCopy())
	r.Capabilities = &cluster.Capabilities{Major: 1, Minor: 38, SchedulerResizePreemption: true}
	r.SetNowFunc(func() time.Time { return now })
	key := types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}
	req := ctrl.Request{NamespacedName: key}

	_, err := r.Reconcile(context.Background(), req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "storing resize confirm")
	var stored attunev1alpha1.AttunePolicy
	require.NoError(t, r.Get(context.Background(), key, &stored))
	cpu, _ := successPairCount(stored.Status.ResizeHistory, "api-server")
	assert.Equal(t, 1, cpu, "the in-place success must be stored")
	assert.Equal(t, int32(0), stored.Status.Workloads.Resized, "a confirm failure must not publish the half-built Resized count")
	assert.Equal(t, now.UTC().Format(time.RFC3339), stored.Annotations[lastResizeAnnotationKey("api-server")])
	assert.Contains(t, stored.Status.ResizeConfirmState, hold.Name)
	okLive, getErr := r.Clientset.CoreV1().Pods(okPod.Namespace).Get(context.Background(), okPod.Name, metav1.GetOptions{})
	require.NoError(t, getErr)
	okCPU := okLive.Spec.Containers[0].Resources.Requests.Cpu().MilliValue()
	assert.Greater(t, okCPU, int64(100), "the preempt-never pod must have been resized once")

	// Put the landed CPU back under the recommendation. AtTarget would hide
	// a cooldown check that ignores the stamp.
	okLive.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = preemptionQty(t, "100m")
	_, getErr = r.Clientset.CoreV1().Pods(okPod.Namespace).Update(context.Background(), okLive, metav1.UpdateOptions{})
	require.NoError(t, getErr)
	deny.Store(false)
	cs := r.Clientset.(*kubefake.Clientset)
	cs.ClearActions()
	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	okAgain, getErr := cs.CoreV1().Pods(okPod.Namespace).Get(context.Background(), okPod.Name, metav1.GetOptions{})
	require.NoError(t, getErr)
	assert.Equal(t, int64(100), okAgain.Spec.Containers[0].Resources.Requests.Cpu().MilliValue())
	for _, action := range cs.Actions() {
		if action.GetVerb() != "update" || action.GetSubresource() != "resize" {
			continue
		}
		upd, isUpdate := action.(clienttesting.UpdateAction)
		if !isUpdate {
			continue
		}
		obj, isPod := upd.GetObject().(*corev1.Pod)
		if isPod {
			assert.NotEqual(t, okPod.Name, obj.Name, "cooldown must block another apply of the landed resize")
		}
	}
}

func TestReconcile_WakeListFailureKeepsBlockerCounts(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 28, 18, 0, 0, 0, time.UTC)
	const workload = "keep-blockers"
	hold := newResizePod(workload, "100m", "64Mi", "1000m", "1Gi")
	hold.Name = workload + "-hold"
	okPod := hold.DeepCopy()
	okPod.Name = workload + "-ok"
	never := corev1.PreemptNever
	okPod.Spec.PreemptionPolicy = &never
	policy := newTestPolicy("confirm-keep-blockers", "default")
	policy.Spec.TargetRef.Name = stringPtr(workload)
	policy.Spec.UpdateStrategy.Type = attunev1alpha1.UpdateTypeAuto
	policy.Spec.UpdateStrategy.AutoRevert = boolPtr(false)
	policy.Spec.CPU.MaxChangePercent = int32Ptr(100)
	policy.Spec.UpdateStrategy.Cooldown = &metav1.Duration{Duration: time.Hour}
	policy.Status.Workloads.Pending = 7
	policy.Status.Workloads.Deferred = 5
	policy.Status.Workloads.Infeasible = 3
	deploy := newTestDeployment(workload, "default", map[string]string{"app": workload})
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	scheme := testScheme()
	base := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ns, policy, deploy, hold, okPod).
		WithStatusSubresource(&attunev1alpha1.AttunePolicy{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, isPolicy := obj.(*attunev1alpha1.AttunePolicy); isPolicy {
					raw, err := patch.Data(obj)
					if err == nil && bytes.Contains(raw, []byte(annotationResizeConfirmPending)) {
						return errors.New("confirm annotation denied")
					}
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	r := NewAttunePolicyReconciler()
	r.Client = base
	r.Scheme = scheme
	r.MetricsFactory = mockMetricsFactory(&mockCollector{
		queryRangeFunc: func(context.Context, string, time.Time, time.Time, time.Duration) ([]rsmetrics.Sample, error) {
			return generateSamples(200, 0.5), nil
		},
	})
	r.RequeueJitter = 0
	r.Clientset = kubefake.NewSimpleClientset(hold.DeepCopy(), okPod.DeepCopy())
	r.Capabilities = &cluster.Capabilities{Major: 1, Minor: 38, SchedulerResizePreemption: true}
	r.SetNowFunc(func() time.Time { return now })
	key := types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "storing resize confirm")
	var stored attunev1alpha1.AttunePolicy
	require.NoError(t, base.Get(context.Background(), key, &stored))
	cpu, _ := successPairCount(stored.Status.ResizeHistory, workload)
	assert.Equal(t, 1, cpu, "the landed resize must be stored before the wake-list failure")
	assert.Equal(t, int32(7), stored.Status.Workloads.Pending)
	assert.Equal(t, int32(5), stored.Status.Workloads.Deferred)
	assert.Equal(t, int32(3), stored.Status.Workloads.Infeasible)
	assert.Equal(t, int32(0), stored.Status.Workloads.Resized)
}

func TestPersistConfirmOutcomeReadsLiveResourceVersion(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 28, 16, 0, 0, 0, time.UTC)
	policy := newTestPolicy("confirm-live-read", "default")
	scheme := testScheme()
	base := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(policy).
		WithStatusSubresource(&attunev1alpha1.AttunePolicy{}).
		Build()
	r := NewAttunePolicyReconciler()
	r.Client = stalePolicyGetClient{Client: base}
	r.APIReader = base
	r.Scheme = scheme
	r.SetNowFunc(func() time.Time { return now })
	ctx := withResizeCycle(context.Background())
	noteConfirmStoreErr(ctx, errors.New("wake list"))
	policy.Status.Workloads.Resized = 5
	policy.Status.ResizeConfirmState = "[]"
	history := []attunev1alpha1.ResizeHistoryEntry{{
		Timestamp: metav1.NewTime(now),
		Workload:  "api-server",
		Container: "main",
		Resource:  "cpu",
		From:      "100m",
		To:        "200m",
		Method:    resize.MethodInPlace,
		Result:    attunev1alpha1.ResizeResultSuccess,
	}}
	key := types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}
	err := r.finishConfirmStoreFailure(ctx, policy, key, history)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "storing resize confirm")
	var stored attunev1alpha1.AttunePolicy
	require.NoError(t, base.Get(context.Background(), key, &stored))
	cpu, _ := successPairCount(stored.Status.ResizeHistory, "api-server")
	assert.Equal(t, 1, cpu, "live read must store the success row despite a stale cache resourceVersion")
	assert.Equal(t, int32(0), stored.Status.Workloads.Resized)
	assert.Equal(t, now.UTC().Format(time.RFC3339), stored.Annotations[lastResizeAnnotationKey("api-server")])
}

type stalePolicyGetClient struct {
	client.Client
}

func (c stalePolicyGetClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := c.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if policy, ok := obj.(*attunev1alpha1.AttunePolicy); ok {
		policy.ResourceVersion = "1"
		policy.Status.ResizeHistory = nil
		policy.Status.ResizeConfirmState = ""
	}
	return nil
}

func TestReconcile_FailedConfirmStatusFlushesRevertAndRefundsOnce(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const workload = "flush-revert-app"
	pod := reviewGrowPod(t, "800m", "800m")
	reviewDeferred(pod)
	pod.UID = "flush-pod"
	policy := newTestPolicy("confirm-status-flush", "default")
	policy.Spec.UpdateStrategy.Type = attunev1alpha1.UpdateTypeRecommend
	policy.Spec.UpdateStrategy.AutoRevert = boolPtr(false)
	rate := preemptionQty(t, "1")
	policy.Spec.UpdateStrategy.MaxCPUIncreasePerMinute = &rate
	entry := reviewEntry(t, pod, "400m", "800m")
	entry.Workload = workload
	entry.ResizedAt = now.Add(-time.Second)
	require.NoError(t, writeEntriesForTest(policy, []resizeConfirmEntry{entry}))
	deploy := newTestDeployment("api-server", "default", map[string]string{"app": "api-server"})
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	var blocked atomic.Bool
	scheme := testScheme()
	base := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ns, policy, deploy, pod).
		WithStatusSubresource(&attunev1alpha1.AttunePolicy{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if subResourceName == "status" {
					if pol, ok := obj.(*attunev1alpha1.AttunePolicy); ok && len(pol.Status.ResizeHistory) > 0 && blocked.CompareAndSwap(false, true) {
						return errors.New("confirm status denied")
					}
				}
				return c.Status().Update(ctx, obj, opts...)
			},
		}).Build()
	r := NewAttunePolicyReconciler()
	r.Client = base
	r.Scheme = scheme
	r.MetricsFactory = mockMetricsFactory(&mockCollector{
		queryRangeFunc: func(context.Context, string, time.Time, time.Time, time.Duration) ([]rsmetrics.Sample, error) {
			return generateSamples(60, 0.1), nil
		},
	})
	r.RequeueJitter = 0
	r.Clientset = kubefake.NewSimpleClientset(pod.DeepCopy())
	r.Capabilities = &cluster.Capabilities{Major: 1, Minor: 38, SchedulerResizePreemption: true}
	r.SetNowFunc(func() time.Time { return now })
	bucket := r.sharedIncreaseRateBucket(policy)
	require.NotNil(t, bucket)
	require.True(t, bucket.tryDraw(400, 0, now))
	assert.Equal(t, int64(600), bucket.cpu)
	before := promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name))
	key := types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "storing resize confirm")
	var stored attunev1alpha1.AttunePolicy
	require.NoError(t, base.Get(context.Background(), key, &stored))
	assert.Equal(t, 1, revertedPairCount(stored.Status.ResizeHistory, workload), "in-memory revert rows must be flushed")
	assert.Equal(t, int64(1000), bucket.cpu)
	assert.Equal(t, before+1, promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name)))

	_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	assert.Equal(t, int64(1000), bucket.cpu, "the same pod is not refunded twice")
	assert.Equal(t, before+1, promtestutil.ToFloat64(operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name)))
	require.NoError(t, base.Get(context.Background(), key, &stored))
	assert.Equal(t, 1, revertedPairCount(stored.Status.ResizeHistory, workload))
}
