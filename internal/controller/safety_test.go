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
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
	"github.com/attune-io/attune/internal/operatormetrics"
	"github.com/attune-io/attune/internal/safety"
)

// ---------- findContainerStatusByName ----------

func TestFindContainerStatusByName(t *testing.T) {
	pod := &corev1.Pod{
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "main", Ready: true, RestartCount: 0},
				{Name: "sidecar", Ready: true, RestartCount: 1},
			},
			InitContainerStatuses: []corev1.ContainerStatus{
				{Name: "init-db", Ready: false, RestartCount: 0},
			},
		},
	}

	tests := []struct {
		name      string
		container string
		wantName  string
		wantNil   bool
	}{
		{
			name:      "finds regular container",
			container: "main",
			wantName:  "main",
		},
		{
			name:      "finds second regular container",
			container: "sidecar",
			wantName:  "sidecar",
		},
		{
			name:      "finds init container",
			container: "init-db",
			wantName:  "init-db",
		},
		{
			name:      "returns nil for missing container",
			container: "nonexistent",
			wantNil:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := findContainerStatusByName(pod, tt.container)
			if tt.wantNil {
				assert.Nil(t, got)
			} else {
				require.NotNil(t, got)
				assert.Equal(t, tt.wantName, got.Name)
			}
		})
	}
}

func TestFindContainerStatusByName_EmptyPod(t *testing.T) {
	pod := &corev1.Pod{}
	got := findContainerStatusByName(pod, "any")
	assert.Nil(t, got)
}

// ---------- runImmediateSafetyCheck ----------

func TestRunImmediateSafetyCheck_AutoRevertDisabled(t *testing.T) {
	r := NewAttunePolicyReconciler()
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				// AutoRevert defaults to nil, but set explicitly to false.
				AutoRevert: boolPtr(false),
			},
		},
	}

	reason, err := r.runImmediateSafetyCheck(
		context.Background(),
		policy,
		safety.ResizeRecord{},
	)
	assert.NoError(t, err)
	assert.Empty(t, reason)
}

func TestRunImmediateSafetyCheck_CheckPodError(t *testing.T) {
	// Create a fake clientset that returns an error for pod Get.
	cs := kubefake.NewSimpleClientset()
	cs.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, assert.AnError
	})

	r := NewAttunePolicyReconciler()
	r.Clientset = cs

	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				AutoRevert: boolPtr(true),
			},
		},
	}

	ctx := log.IntoContext(context.Background(), logr.Discard())

	record := safety.ResizeRecord{
		PodName:   "test-pod",
		Namespace: "default",
		Container: "main",
		ResizedAt: time.Now(),
		OriginalResources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("100m"),
				corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
		},
	}

	reason, err := r.runImmediateSafetyCheck(ctx, policy, record)
	assert.Error(t, err, "should propagate Get error")
	assert.Empty(t, reason, "no revert reason when the check itself fails")
}

func TestRunImmediateSafetyCheck_UnsafePod(t *testing.T) {
	// Create a pod that has restarted 5 times (safety violation).
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name:         "main",
					RestartCount: 5, // increased by 5 since resize (record has 0)
				},
			},
		},
	}

	cs := kubefake.NewSimpleClientset(pod)
	r := NewAttunePolicyReconciler()
	r.Clientset = cs

	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				AutoRevert: boolPtr(true),
			},
		},
	}

	ctx := log.IntoContext(context.Background(), logr.Discard())

	record := safety.ResizeRecord{
		PodName:      "test-pod",
		Namespace:    "default",
		Container:    "main",
		ResizedAt:    time.Now().Add(-10 * time.Minute),
		RestartCount: 0, // original restart count before resize
		OriginalResources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("100m"),
				corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
		},
	}

	reason, err := r.runImmediateSafetyCheck(ctx, policy, record)
	assert.NoError(t, err)
	assert.NotEmpty(t, reason, "should return a revert reason for unsafe pod")
	assert.Contains(t, reason, "restart", "reason should mention restart increase")
}

func TestRunImmediateSafetyCheck_SafePod(t *testing.T) {
	// Create a healthy pod that passes all safety checks.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "healthy-pod",
			Namespace: "default",
		},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{
				{
					Type:   corev1.PodReady,
					Status: corev1.ConditionTrue,
				},
			},
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name:         "main",
					Ready:        true,
					RestartCount: 0,
				},
			},
		},
	}

	cs := kubefake.NewSimpleClientset(pod)
	r := NewAttunePolicyReconciler()
	r.Clientset = cs

	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				AutoRevert: boolPtr(true),
			},
		},
	}

	ctx := log.IntoContext(context.Background(), logr.Discard())

	record := safety.ResizeRecord{
		PodName:      "healthy-pod",
		Namespace:    "default",
		Container:    "main",
		ResizedAt:    time.Now().Add(-10 * time.Minute),
		RestartCount: 0,
		OriginalResources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("100m"),
				corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
		},
	}

	reason, err := r.runImmediateSafetyCheck(ctx, policy, record)
	assert.NoError(t, err)
	assert.Empty(t, reason, "healthy pod should not trigger revert")
}

func TestRunImmediateSafetyCheck_NotReadyDoesNotRevert(t *testing.T) {
	// Ready=False with no OOM and no extra restarts is transient during
	// adjustment. Immediate check must not revert; full CheckPod would.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "notready-pod",
			Namespace: "default",
		},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{
				{
					Type:   corev1.PodReady,
					Status: corev1.ConditionFalse,
				},
			},
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name:         "main",
					Ready:        false,
					RestartCount: 0,
				},
			},
		},
	}

	cs := kubefake.NewSimpleClientset(pod)
	r := NewAttunePolicyReconciler()
	r.Clientset = cs

	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				AutoRevert: boolPtr(true),
			},
		},
	}

	ctx := log.IntoContext(context.Background(), logr.Discard())

	record := safety.ResizeRecord{
		PodName:      "notready-pod",
		Namespace:    "default",
		Container:    "main",
		ResizedAt:    time.Now(),
		RestartCount: 0,
		OriginalResources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("100m"),
				corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
		},
	}

	reason, err := r.runImmediateSafetyCheck(ctx, policy, record)
	assert.NoError(t, err)
	assert.Empty(t, reason, "transient not-ready must not trigger immediate revert")
	assert.NotEqual(t, "notready", reason, "immediate check must not use full CheckPod")
}

func TestRevertAndRestoreAfterSafety_RecordsRevertWhenRestoreFails(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, attunev1alpha1.AddToScheme(scheme))

	deploy := persistAtRec64MiDeployment()
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(deploy).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, cw client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				return fmt.Errorf("admission webhook denied template restore")
			},
		}).Build()
	r := NewAttunePolicyReconciler()
	r.Client = cl
	r.Scheme = scheme

	policy := newTestPolicy("p", "default")
	policy.Spec.UpdateStrategy.Type = attunev1alpha1.UpdateTypeAuto
	policy.Spec.UpdateStrategy.TemplatePersistence = &attunev1alpha1.TemplatePersistence{
		Enabled: boolPtr(true),
		When:    attunev1alpha1.TemplatePersistenceAfterSuccessfulResize,
	}
	policy.Status.ResizeHistory = []attunev1alpha1.ResizeHistoryEntry{{
		Timestamp: metav1.NewTime(time.Now()),
		Workload:  "api",
		Container: "app",
		Resource:  "memory",
		Result:    attunev1alpha1.ResizeResultSuccess,
	}}

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "api-abc", Namespace: "default"}}
	reverted := false
	before := promtestutil.ToFloat64(operatormetrics.RevertsTotal.WithLabelValues("default", "api", "oomkill"))

	err := r.revertAndRestoreAfterSafety(
		log.IntoContext(context.Background(), logr.Discard()),
		func(safety.ResizeRecord) error {
			reverted = true
			return nil
		},
		policy, []client.Object{deploy}, original256MiRecord(), pod,
		"api", "oomkill", "OOMKilled",
		"Failed to revert pod during safety observation",
		"Safety observation reverted resize on pod %s/%s: %s",
	)
	require.Error(t, err, "restore patch failure must still return an error")
	assert.True(t, reverted, "live revert must run before restore")
	assert.Equal(t, attunev1alpha1.ResizeResultReverted, policy.Status.ResizeHistory[0].Result,
		"history must mark Reverted even when template restore fails")
	assert.Equal(t, before+1, promtestutil.ToFloat64(operatormetrics.RevertsTotal.WithLabelValues("default", "api", "oomkill")),
		"RevertsTotal must increment after a successful live revert")
}

func TestRevertAndRestoreAfterSafety_RevertFailureMarksHistoryFailed(t *testing.T) {
	r := NewAttunePolicyReconciler()
	policy := newTestPolicy("p", "default")
	policy.Status.ResizeHistory = []attunev1alpha1.ResizeHistoryEntry{{
		Timestamp: metav1.NewTime(time.Now()),
		Workload:  "api",
		Container: "app",
		Resource:  "memory",
		Result:    attunev1alpha1.ResizeResultSuccess,
	}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "api-abc", Namespace: "default"}}
	beforeReverts := promtestutil.ToFloat64(operatormetrics.RevertsTotal.WithLabelValues("default", "api", "oomkill"))
	beforeFailures := promtestutil.ToFloat64(operatormetrics.RevertFailuresTotal.WithLabelValues("default", "api", "oomkill"))

	err := r.revertAndRestoreAfterSafety(
		log.IntoContext(context.Background(), logr.Discard()),
		func(safety.ResizeRecord) error {
			return fmt.Errorf("resize subresource rejected")
		},
		policy, nil, original256MiRecord(), pod,
		"api", "oomkill", "OOMKilled",
		"Failed to revert pod during safety observation",
		"Safety observation reverted resize on pod %s/%s: %s",
	)
	require.Error(t, err)
	assert.Equal(t, attunev1alpha1.ResizeResultFailed, policy.Status.ResizeHistory[0].Result)
	assert.Equal(t, "oomkill", policy.Status.ResizeHistory[0].Reason)
	assert.Equal(t, beforeReverts, promtestutil.ToFloat64(operatormetrics.RevertsTotal.WithLabelValues("default", "api", "oomkill")))
	assert.Equal(t, beforeFailures+1, promtestutil.ToFloat64(operatormetrics.RevertFailuresTotal.WithLabelValues("default", "api", "oomkill")))
}

func TestRevertAndRestoreAfterSafety_StampsLastResizeTime(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, attunev1alpha1.AddToScheme(scheme))

	policy := newTestPolicy("p", "default")
	policy.Spec.UpdateStrategy.Type = attunev1alpha1.UpdateTypeAuto
	deploy := persistAtRec64MiDeployment()
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy, deploy).Build()
	r := NewAttunePolicyReconciler()
	r.Client = cl
	r.Scheme = scheme
	stamp := time.Date(2026, 9, 16, 8, 45, 49, 0, time.UTC)
	r.SetNowFunc(func() time.Time { return stamp })

	var livePolicy attunev1alpha1.AttunePolicy
	require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(policy), &livePolicy))

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "api-abc", Namespace: "default"}}
	err := r.revertAndRestoreAfterSafety(
		log.IntoContext(context.Background(), logr.Discard()),
		func(safety.ResizeRecord) error { return nil },
		&livePolicy, []client.Object{deploy}, original256MiRecord(), pod,
		"api", "oomkill", "OOMKilled",
		"Failed to revert pod during safety observation",
		"Safety observation reverted resize on pod %s/%s: %s",
	)
	require.NoError(t, err)

	var updated attunev1alpha1.AttunePolicy
	require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(policy), &updated))
	want := stamp.UTC().Format(time.RFC3339)
	assert.Equal(t, want, updated.Annotations[lastResizeAnnotation],
		"policy-wide last-resize-time should be stamped on revert")
	assert.Equal(t, want, updated.Annotations[lastResizeAnnotationKey("api")],
		"per-workload last-resize-time should be stamped on revert")
	assert.True(t, r.isWorkloadCooldownActive(&updated, "api"),
		"same-cycle apply must see the revert as inside cooldown")
}

// TestRevertAndRestoreAfterSafety_KeepsInMemoryRevertedHistory covers the
// #777 CI failure: markResizeTime used to Patch the live policy. The
// apiserver reply includes stored Status (still Success). That replaced
// the in-memory Reverted flip, so status persist wrote Success and
// slo-guardrails never saw Reverted=slo:always-breach.
func TestRevertAndRestoreAfterSafety_KeepsInMemoryRevertedHistory(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, attunev1alpha1.AddToScheme(scheme))

	policy := newTestPolicy("p", "default")
	policy.Spec.UpdateStrategy.Type = attunev1alpha1.UpdateTypeAuto
	policy.Status.ResizeHistory = []attunev1alpha1.ResizeHistoryEntry{{
		Timestamp: metav1.NewTime(time.Date(2026, 9, 16, 14, 41, 45, 0, time.UTC)),
		Workload:  "api",
		Container: "app",
		Resource:  "cpu",
		Result:    attunev1alpha1.ResizeResultSuccess,
	}}
	deploy := persistAtRec64MiDeployment()
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy, deploy).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, cw client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				var stored attunev1alpha1.AttunePolicy
				if err := cw.Get(ctx, client.ObjectKeyFromObject(obj), &stored); err != nil {
					return err
				}
				storedStatus := stored.Status.DeepCopy()
				if err := cw.Patch(ctx, obj, patch, opts...); err != nil {
					return err
				}
				p, ok := obj.(*attunev1alpha1.AttunePolicy)
				if !ok {
					return nil
				}
				p.Status = *storedStatus
				return nil
			},
		}).Build()
	r := NewAttunePolicyReconciler()
	r.Client = cl
	r.Scheme = scheme
	r.SetNowFunc(func() time.Time {
		return time.Date(2026, 9, 16, 14, 44, 40, 0, time.UTC)
	})

	var livePolicy attunev1alpha1.AttunePolicy
	require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(policy), &livePolicy))

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "api-abc", Namespace: "default"}}
	err := r.revertAndRestoreAfterSafety(
		log.IntoContext(context.Background(), logr.Discard()),
		func(safety.ResizeRecord) error { return nil },
		&livePolicy, []client.Object{deploy}, original256MiRecord(), pod,
		"api", "slo:always-breach", "SLO breached",
		"Failed to revert pod during safety observation",
		"Safety observation reverted resize on pod %s/%s: %s",
	)
	require.NoError(t, err)
	require.NotEmpty(t, livePolicy.Status.ResizeHistory)
	assert.Equal(t, attunev1alpha1.ResizeResultReverted, livePolicy.Status.ResizeHistory[0].Result,
		"in-memory history must stay Reverted after last-resize-time Patch")
	assert.Equal(t, "slo:always-breach", livePolicy.Status.ResizeHistory[0].Reason)
	assert.True(t, r.isWorkloadCooldownActive(&livePolicy, "api"))
}

func TestRetryTemplateRestoreIfAlreadyReverted_UsesCallerPod(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, attunev1alpha1.AddToScheme(scheme))

	deploy := persistAtRec64MiDeployment()
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(deploy).Build()
	r := NewAttunePolicyReconciler()
	r.Client = cl
	r.Scheme = scheme
	cs := kubefake.NewSimpleClientset()
	cs.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("live Get must not run inside retry")
	})
	r.Clientset = cs

	policy := newTestPolicy("p", "default")
	policy.Spec.UpdateStrategy.TemplatePersistence = &attunev1alpha1.TemplatePersistence{
		Enabled: boolPtr(true),
		When:    attunev1alpha1.TemplatePersistenceAfterSuccessfulResize,
	}
	policy.Status.ResizeHistory = []attunev1alpha1.ResizeHistoryEntry{{
		Workload:  "api",
		Container: "app",
		Result:    attunev1alpha1.ResizeResultReverted,
	}}
	record := original256MiRecord()
	live := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "api-abc", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:      "app",
				Resources: record.OriginalResources,
			}},
		},
	}

	err := r.retryTemplateRestoreIfAlreadyReverted(context.Background(), policy, []client.Object{deploy}, live, record)
	require.NoError(t, err)

	var got appsv1.Deployment
	require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(deploy), &got))
	assert.True(t, got.Spec.Template.Spec.Containers[0].Resources.Requests.Memory().Equal(resource.MustParse("256Mi")),
		"restore must use the caller-supplied live pod, not a Clientset Get")
}

func TestRetryTemplateRestoreIfAlreadyReverted_SafeWithoutRevertDoesNotRestore(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, attunev1alpha1.AddToScheme(scheme))

	deploy := persistAtRec64MiDeployment()
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(deploy).Build()
	r := NewAttunePolicyReconciler()
	r.Client = cl
	r.Scheme = scheme

	policy := newTestPolicy("p", "default")
	policy.Spec.UpdateStrategy.TemplatePersistence = &attunev1alpha1.TemplatePersistence{
		Enabled: boolPtr(true),
		When:    attunev1alpha1.TemplatePersistenceAfterSuccessfulResize,
	}
	policy.Status.ResizeHistory = []attunev1alpha1.ResizeHistoryEntry{{
		Workload:  "api",
		Container: "app",
		Result:    attunev1alpha1.ResizeResultSuccess,
	}}
	record := original256MiRecord()
	live := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "api-abc", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:      "app",
				Resources: record.OriginalResources,
			}},
		},
	}

	err := r.retryTemplateRestoreIfAlreadyReverted(context.Background(), policy, []client.Object{deploy}, live, record)
	require.NoError(t, err)

	var got appsv1.Deployment
	require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(deploy), &got))
	assert.True(t, got.Spec.Template.Spec.Containers[0].Resources.Requests.Memory().Equal(resource.MustParse("64Mi")),
		"Safe match without a Reverted row must not restore the original snapshot")
}

func TestInheritedLimitRevertMatchesAndRestoresTemplateOnce(t *testing.T) {
	t.Parallel()
	resizedAt := time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "inherit-limit-pod",
			Namespace: "default",
			Labels:    map[string]string{labelTracked: "true", "app": "api-server"},
			Annotations: map[string]string{
				annotationResizedAt:                     resizedAt,
				annotationResizedWorkload:               "api-server",
				annotationResizedContainers:             "main",
				annotationOriginalCPUPrefix + "main":    "500m",
				annotationOriginalMemoryPrefix + "main": "256Mi",
				annotationPolicy:                        "test-policy",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "main",
				Image: "nginx",
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("100m"),
						corev1.ResourceMemory: resource.MustParse("128Mi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("100m"),
						corev1.ResourceMemory: resource.MustParse("128Mi"),
					},
				},
			}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: corev1.ConditionFalse,
			}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "main", RestartCount: 0}},
		},
	}
	deploy := newTestDeployment("api-server", "default", map[string]string{"app": "api-server"})
	tpl := &deploy.Spec.Template.Spec.Containers[0].Resources
	tpl.Requests[corev1.ResourceCPU] = resource.MustParse("100m")
	tpl.Requests[corev1.ResourceMemory] = resource.MustParse("128Mi")
	tpl.Limits[corev1.ResourceCPU] = resource.MustParse("100m")
	tpl.Limits[corev1.ResourceMemory] = resource.MustParse("128Mi")

	var failDeployPatch atomic.Bool
	failDeployPatch.Store(true)
	scheme := testScheme()
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(deploy, pod).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, cw client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, ok := obj.(*appsv1.Deployment); ok && failDeployPatch.Load() {
					return fmt.Errorf("simulated template patch failure")
				}
				return cw.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	clientset := kubefake.NewSimpleClientset(pod.DeepCopy())
	r := NewAttunePolicyReconciler()
	r.Client = fakeClient
	r.Scheme = scheme
	r.Clientset = clientset

	policy := newTestPolicy("test-policy", "default")
	policy.Spec.UpdateStrategy.Type = attunev1alpha1.UpdateTypeAuto
	policy.Spec.UpdateStrategy.AutoRevert = boolPtr(true)
	policy.Spec.UpdateStrategy.TemplatePersistence = &attunev1alpha1.TemplatePersistence{
		Enabled: boolPtr(true),
		When:    attunev1alpha1.TemplatePersistenceAfterSuccessfulResize,
	}
	policy.Status.ResizeHistory = []attunev1alpha1.ResizeHistoryEntry{{
		Workload:  "api-server",
		Container: "main",
		Resource:  "cpu",
		Result:    attunev1alpha1.ResizeResultSuccess,
	}}
	workloads := []client.Object{deploy}

	pending := r.checkPendingSafetyObservations(context.Background(), policy, nil, workloads)
	assert.True(t, pending, "failed template restore keeps the observation")
	assert.Equal(t, 1, preemptionResizeUpdates(clientset))
	var sawRaised bool
	for _, a := range clientset.Actions() {
		if a.GetVerb() != "update" || a.GetSubresource() != "resize" {
			continue
		}
		updated := a.(k8stesting.UpdateAction).GetObject().(*corev1.Pod)
		got := updated.Spec.Containers[0].Resources
		assert.True(t, got.Requests.Cpu().Equal(resource.MustParse("500m")), got.Requests.Cpu().String())
		assert.True(t, got.Requests.Memory().Equal(resource.MustParse("256Mi")), got.Requests.Memory().String())
		assert.True(t, got.Limits.Cpu().Equal(resource.MustParse("500m")), got.Limits.Cpu().String())
		assert.True(t, got.Limits.Memory().Equal(resource.MustParse("256Mi")), got.Limits.Memory().String())
		sawRaised = true
	}
	assert.True(t, sawRaised, "the revert must raise the inherited limit to the restored request")
	assert.Equal(t, attunev1alpha1.ResizeResultReverted, policy.Status.ResizeHistory[0].Result)

	var listed corev1.Pod
	require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(pod), &listed))
	live, err := clientset.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	listed.Spec.Containers[0].Resources = live.Spec.Containers[0].Resources
	require.NoError(t, fakeClient.Update(context.Background(), &listed))
	records, err := buildResizeRecords(&listed, time.Minute)
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.True(t, r.liveContainerMatchesOriginal(&listed, records[0]), "raised inherited limit must match appliedRevertTarget")
	assert.True(t, resourcesEqual(listed.Spec.Containers[0].Resources, appliedRevertTarget(&listed, records[0], r.AllowInPlaceMemoryLimitDecrease)))

	failDeployPatch.Store(false)
	_ = r.checkPendingSafetyObservations(context.Background(), policy, nil, workloads)
	assert.Equal(t, 1, preemptionResizeUpdates(clientset), "a matched inherited-limit revert must not run again")

	var gotDeploy appsv1.Deployment
	require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(deploy), &gotDeploy))
	gotRes := gotDeploy.Spec.Template.Spec.Containers[0].Resources
	assert.True(t, gotRes.Requests.Cpu().Equal(resource.MustParse("500m")), gotRes.Requests.Cpu().String())
	assert.True(t, gotRes.Requests.Memory().Equal(resource.MustParse("256Mi")), gotRes.Requests.Memory().String())
	_, hasCPULimit := gotRes.Limits[corev1.ResourceCPU]
	_, hasMemLimit := gotRes.Limits[corev1.ResourceMemory]
	assert.False(t, hasCPULimit, "template restore writes the original requests-only snapshot")
	assert.False(t, hasMemLimit)
}

func TestCheckPending_KeepTrackingRetriesTemplateRestore(t *testing.T) {
	deploy := persistAtRec64MiDeployment()
	resizedAt := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "api-abc",
			Namespace: "default",
			Labels:    map[string]string{labelTracked: "true", "app": "api"},
			Annotations: map[string]string{
				annotationResizedAt:                    resizedAt,
				annotationResizedContainers:            "app",
				annotationResizedWorkload:              "api",
				annotationPolicy:                       "p",
				annotationOriginalCPUPrefix + "app":    "200m",
				annotationOriginalMemoryPrefix + "app": "256Mi",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: "app",
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("200m"),
						corev1.ResourceMemory: resource.MustParse("256Mi"),
					},
				},
			}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: corev1.ConditionTrue,
			}},
		},
	}
	scheme := testScheme()
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(deploy, pod).Build()
	r := NewAttunePolicyReconciler()
	r.Client = cl
	r.Scheme = scheme
	r.Clientset = kubefake.NewSimpleClientset(pod.DeepCopy())

	policy := newTestPolicy("p", "default")
	policy.Spec.UpdateStrategy.TemplatePersistence = &attunev1alpha1.TemplatePersistence{
		Enabled: boolPtr(true),
		When:    attunev1alpha1.TemplatePersistenceAfterSuccessfulResize,
	}
	policy.Status.ResizeHistory = []attunev1alpha1.ResizeHistoryEntry{{
		Workload:  "api",
		Container: "app",
		Result:    attunev1alpha1.ResizeResultReverted,
	}}

	pending := r.checkPendingSafetyObservations(contextWithSafetyKeepTracking(context.Background()), policy, nil, []client.Object{deploy})
	assert.True(t, pending, "rejected metrics keep the observation open")

	var got appsv1.Deployment
	require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(deploy), &got))
	assert.True(t, got.Spec.Template.Spec.Containers[0].Resources.Requests.Memory().Equal(resource.MustParse("256Mi")),
		"keep-tracking still retries the template restore")

	var live corev1.Pod
	require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(pod), &live))
	assert.Equal(t, "true", live.Labels[labelTracked])
	assert.Equal(t, resizedAt, live.Annotations[annotationResizedAt])
}

func TestAcquireReleaseEvictionLock_DeletesWhenIdle(t *testing.T) {
	r := NewAttunePolicyReconciler()
	key := "default/api"
	mu := r.acquireEvictionLock(key)
	_, ok := r.evictionLocks.Load(key)
	assert.True(t, ok, "held lock must be in the map")
	assert.False(t, mu.mu.TryLock(), "acquired lock must be held")
	r.releaseEvictionLock(key, mu)
	_, ok = r.evictionLocks.Load(key)
	assert.False(t, ok, "idle eviction lock must be removed")
}

func TestAcquireEvictionLock_SerializesSameKey(t *testing.T) {
	r := NewAttunePolicyReconciler()
	key := "default/api"
	mu := r.acquireEvictionLock(key)
	entering := make(chan struct{})
	done := make(chan struct{})
	go func() {
		close(entering)
		mu2 := r.acquireEvictionLock(key)
		r.releaseEvictionLock(key, mu2)
		close(done)
	}()
	<-entering
	select {
	case <-done:
		t.Fatal("second acquire must wait while the first holder is active")
	case <-time.After(50 * time.Millisecond):
	}
	r.releaseEvictionLock(key, mu)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("second acquire must proceed after release")
	}
	_, ok := r.evictionLocks.Load(key)
	assert.False(t, ok, "map must be empty after both holders release")
}

func TestEvictionLock_ReleaseGapDoesNotAdmitSecondAcquire(t *testing.T) {
	r := NewAttunePolicyReconciler()
	key := "default/api"
	entered := make(chan struct{})
	finishGap := make(chan struct{})
	var once sync.Once
	r.evictionLockGap = func() {
		once.Do(func() {
			close(entered)
			<-finishGap
		})
	}
	mu := r.acquireEvictionLock(key)
	go r.releaseEvictionLock(key, mu)
	<-entered

	got := make(chan struct{})
	go func() {
		mu2 := r.acquireEvictionLock(key)
		r.releaseEvictionLock(key, mu2)
		close(got)
	}()
	select {
	case <-got:
		t.Fatal("second acquire ran while the first release still held the lock")
	case <-time.After(50 * time.Millisecond):
	}
	close(finishGap)
	select {
	case <-got:
	case <-time.After(time.Second):
		t.Fatal("second acquire did not proceed after release")
	}
	_, ok := r.evictionLocks.Load(key)
	assert.False(t, ok, "map must be empty after both holders release")
}

func revertCanaryTestPolicy() *attunev1alpha1.AttunePolicy {
	policy := canaryAutoPromotePolicy(10 * time.Minute)
	policy.Name = "p"
	start := metav1.NewTime(time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC))
	policy.Status.Canary = &attunev1alpha1.CanaryStatus{
		Phase:     attunev1alpha1.CanaryPhaseInProgress,
		StartTime: &start,
		Workloads: []attunev1alpha1.CanaryWorkloadStatus{
			{Workload: "api", Phase: attunev1alpha1.CanaryPhaseInProgress, StartTime: &start, Pods: []string{"api-abc"}},
			{Workload: "web", Phase: attunev1alpha1.CanaryPhaseInProgress, StartTime: &start, Pods: []string{"web-1"}},
		},
	}
	policy.Status.ResizeHistory = []attunev1alpha1.ResizeHistoryEntry{{
		Timestamp: start,
		Workload:  "api",
		Container: "app",
		Resource:  "memory",
		Method:    "InPlace",
		Result:    attunev1alpha1.ResizeResultSuccess,
	}}
	return policy
}

func TestRevertAndRestoreAfterSafety_ResetsRevertedAppCanaryWatch(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, attunev1alpha1.AddToScheme(scheme))

	policy := revertCanaryTestPolicy()
	deploy := persistAtRec64MiDeployment()
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy, deploy).Build()
	r := NewAttunePolicyReconciler()
	r.Client = cl
	r.Scheme = scheme

	var livePolicy attunev1alpha1.AttunePolicy
	require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(policy), &livePolicy))
	livePolicy.Status = *revertCanaryTestPolicy().Status.DeepCopy()

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "api-abc", Namespace: "default"}}
	err := r.revertAndRestoreAfterSafety(
		log.IntoContext(context.Background(), logr.Discard()),
		func(safety.ResizeRecord) error { return nil },
		&livePolicy, []client.Object{deploy}, original256MiRecord(), pod,
		"api", "oomkill", "OOMKilled",
		"Failed to revert pod during safety observation",
		"Safety observation reverted resize on pod %s/%s: %s",
	)
	require.NoError(t, err)
	require.Equal(t, attunev1alpha1.ResizeResultReverted, livePolicy.Status.ResizeHistory[0].Result)

	api := livePolicy.Status.Canary.WorkloadStatus("api")
	assert.Nil(t, api.StartTime, "a safety revert must clear the reverted app's canary clock")
	assert.Empty(t, api.Pods, "a safety revert must clear the reverted app's canary pods")
	assert.Equal(t, attunev1alpha1.CanaryPhaseInProgress, api.Phase)

	web := livePolicy.Status.Canary.WorkloadStatus("web")
	assert.NotNil(t, web.StartTime, "another app's canary clock must stay")
	assert.Equal(t, []string{"web-1"}, web.Pods)

	require.NotNil(t, livePolicy.Status.Canary.StartTime)
	assert.Equal(t, web.StartTime.Time, livePolicy.Status.Canary.StartTime.Time,
		"the policy-wide clock must follow the apps still watching")
	assert.Equal(t, []string{"web-1"}, livePolicy.Status.Canary.Pods)
}

func TestResetCanaryWatchAfterRevert_KeepsPromotedRow(t *testing.T) {
	policy := revertCanaryTestPolicy()
	api := policy.Status.Canary.WorkloadStatus("api")
	api.Phase = attunev1alpha1.CanaryPhaseFullRollout
	start := *api.StartTime

	resetCanaryWatchAfterRevert(policy, "api")

	api = policy.Status.Canary.WorkloadStatus("api")
	require.NotNil(t, api.StartTime, "a promoted app's row must stay as it is")
	assert.Equal(t, start.Time, api.StartTime.Time)
	assert.Equal(t, []string{"api-abc"}, api.Pods)
}

func TestRevertAndRestoreAfterSafety_FailedRevertKeepsCanaryWatch(t *testing.T) {
	r := NewAttunePolicyReconciler()
	policy := revertCanaryTestPolicy()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "api-abc", Namespace: "default"}}

	err := r.revertAndRestoreAfterSafety(
		log.IntoContext(context.Background(), logr.Discard()),
		func(safety.ResizeRecord) error { return fmt.Errorf("resize subresource rejected") },
		policy, nil, original256MiRecord(), pod,
		"api", "oomkill", "OOMKilled",
		"Failed to revert pod during safety observation",
		"Safety observation reverted resize on pod %s/%s: %s",
	)
	require.Error(t, err)
	api := policy.Status.Canary.WorkloadStatus("api")
	assert.NotNil(t, api.StartTime, "a failed revert must not clear the canary clock")
	assert.Equal(t, []string{"api-abc"}, api.Pods)
}
