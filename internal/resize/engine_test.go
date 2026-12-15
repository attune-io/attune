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

package resize

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// newTestPod creates a running pod with a single container that has known
// CPU and memory requests/limits.
func newTestPod(name, namespace, container string, cpuReq, memReq, cpuLim, memLim string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: container,
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse(cpuReq),
							corev1.ResourceMemory: resource.MustParse(memReq),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse(cpuLim),
							corev1.ResourceMemory: resource.MustParse(memLim),
						},
					},
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
		},
	}
}

// resizeReactor intercepts UpdateResize calls on the fake client and returns
// the submitted pod object so the caller can inspect it.
func resizeReactor(action k8stesting.Action) (bool, runtime.Object, error) {
	if action.GetSubresource() != "resize" {
		return false, nil, nil
	}
	return true, action.(k8stesting.UpdateAction).GetObject(), nil
}

func TestResizeTargetLanded_CancelledParent(t *testing.T) {
	pod := newTestPod("web-0", "default", "app", "250m", "512Mi", "500m", "1Gi")
	want := pod.Spec.Containers[0].Resources.DeepCopy()
	fakeClient := fake.NewSimpleClientset(pod)
	resizer := NewPodResizer(fakeClient, testr.New(t))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	assert.True(t, resizer.resizeTargetLanded(ctx, "default", "web-0", "app", *want),
		"a canceled parent still sees a committed target")

	miss := want.DeepCopy()
	miss.Requests[corev1.ResourceCPU] = resource.MustParse("10m")
	assert.False(t, resizer.resizeTargetLanded(ctx, "default", "web-0", "app", *miss))
}

func TestResizePod_CallsUpdateResize(t *testing.T) {
	pod := newTestPod("web-0", "default", "app", "100m", "128Mi", "200m", "256Mi")
	fakeClient := fake.NewSimpleClientset(pod)
	fakeClient.PrependReactor("update", "pods", resizeReactor)

	resizer := NewPodResizer(fakeClient, testr.New(t))

	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("250m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("1Gi"),
		},
	}

	_, err := resizer.ResizePod(context.Background(), pod, "app", target)
	require.NoError(t, err)

	// Verify that an update with subresource "resize" was issued.
	var found bool
	for _, action := range fakeClient.Actions() {
		if action.GetVerb() == "update" && action.GetSubresource() == "resize" {
			found = true
			updatedPod := action.(k8stesting.UpdateAction).GetObject().(*corev1.Pod)
			assert.Equal(t, "web-0", updatedPod.Name)
			assert.Equal(t, "default", updatedPod.Namespace)

			gotCPUReq := updatedPod.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU]
			assert.True(t, gotCPUReq.Equal(resource.MustParse("250m")),
				"expected cpu request 250m, got %s", gotCPUReq.String())

			gotMemReq := updatedPod.Spec.Containers[0].Resources.Requests[corev1.ResourceMemory]
			assert.True(t, gotMemReq.Equal(resource.MustParse("512Mi")),
				"expected memory request 512Mi, got %s", gotMemReq.String())

			gotCPULim := updatedPod.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU]
			assert.True(t, gotCPULim.Equal(resource.MustParse("500m")),
				"expected cpu limit 500m, got %s", gotCPULim.String())

			gotMemLim := updatedPod.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory]
			assert.True(t, gotMemLim.Equal(resource.MustParse("1Gi")),
				"expected memory limit 1Gi, got %s", gotMemLim.String())
			break
		}
	}
	assert.True(t, found, "UpdateResize action was not recorded on the fake client")
}

func TestResizePod_ReturnsCorrectFromTo(t *testing.T) {
	pod := newTestPod("api-1", "prod", "server", "100m", "128Mi", "200m", "256Mi")
	fakeClient := fake.NewSimpleClientset(pod)
	fakeClient.PrependReactor("update", "pods", resizeReactor)

	resizer := NewPodResizer(fakeClient, testr.New(t))

	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("300m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("600m"),
			corev1.ResourceMemory: resource.MustParse("1Gi"),
		},
	}

	results, err := resizer.ResizePod(context.Background(), pod, "server", target)
	require.NoError(t, err)
	require.Len(t, results, 2)

	// First result is CPU.
	cpuResult := results[0]
	assert.Equal(t, "cpu", cpuResult.Resource)
	assert.True(t, cpuResult.From.Equal(resource.MustParse("100m")),
		"cpu from: expected 100m, got %s", cpuResult.From.String())
	assert.True(t, cpuResult.To.Equal(resource.MustParse("300m")),
		"cpu to: expected 300m, got %s", cpuResult.To.String())
	assert.Equal(t, "InPlace", cpuResult.Method)
	assert.True(t, cpuResult.Success)
	assert.NoError(t, cpuResult.Error)

	// Second result is memory.
	memResult := results[1]
	assert.Equal(t, "memory", memResult.Resource)
	assert.True(t, memResult.From.Equal(resource.MustParse("128Mi")),
		"memory from: expected 128Mi, got %s", memResult.From.String())
	assert.True(t, memResult.To.Equal(resource.MustParse("512Mi")),
		"memory to: expected 512Mi, got %s", memResult.To.String())
	assert.Equal(t, "InPlace", memResult.Method)
	assert.True(t, memResult.Success)
	assert.NoError(t, memResult.Error)
}

func TestResizePod_ToUsesMergedRequestWhenInboundExceedsLeftoverLimit(t *testing.T) {
	pod := newTestPod("web-0", "default", "app", "100m", "128Mi", "200m", "256Mi")
	fakeClient := fake.NewSimpleClientset(pod)
	fakeClient.PrependReactor("update", "pods", resizeReactor)

	resizer := NewPodResizer(fakeClient, testr.New(t))
	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
	}

	results, err := resizer.ResizePod(context.Background(), pod, "app", target)
	require.NoError(t, err)
	require.Len(t, results, 2)
	assert.True(t, results[0].To.Equal(resource.MustParse("200m")),
		"cpu To must be leftover live limit 200m, not inbound 500m; got %s", results[0].To.String())
	assert.True(t, results[1].To.Equal(resource.MustParse("128Mi")),
		"memory To must stay the inbound request %s", results[1].To.String())
}

func TestIsEligibleForResize(t *testing.T) {
	now := metav1.NewTime(time.Now())

	tests := []struct {
		name string
		pod  *corev1.Pod
		want bool
	}{
		{
			name: "running pod is eligible",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			},
			want: true,
		},
		{
			name: "pod with DeletionTimestamp is ineligible",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now},
				Status:     corev1.PodStatus{Phase: corev1.PodRunning},
			},
			want: false,
		},
		{
			name: "non-running pod is ineligible",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{Phase: corev1.PodPending},
			},
			want: false,
		},
		{
			name: "succeeded pod is ineligible",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
			},
			want: false,
		},
		{
			name: "pod with active resize in progress is ineligible",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{Type: "PodResizeInProgress", Status: corev1.ConditionTrue},
					},
				},
			},
			want: false,
		},
		{
			name: "false PodResizeInProgress does not block eligibility",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{Type: "PodResizeInProgress", Status: corev1.ConditionFalse},
					},
				},
			},
			want: true,
		},
		{
			name: "stale InProgress older than one hour is eligible",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{
							Type:               "PodResizeInProgress",
							Status:             corev1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(time.Now().Add(-2 * time.Hour)),
						},
					},
				},
			},
			want: true,
		},
		{
			name: "pod with deferred resize is ineligible",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{Type: "PodResizePending", Status: corev1.ConditionTrue, Reason: "Deferred"},
					},
				},
			},
			want: false,
		},
		{
			name: "pod with infeasible resize is still eligible",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{Type: "PodResizePending", Status: corev1.ConditionTrue, Reason: "Infeasible"},
					},
				},
			},
			want: true,
		},
		{
			name: "K8s 1.32 deprecated Status.Resize InProgress is ineligible",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase:  corev1.PodRunning,
					Resize: corev1.PodResizeStatusInProgress,
				},
			},
			want: false,
		},
		{
			name: "K8s 1.32 deprecated Status.Resize Deferred is ineligible",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase:  corev1.PodRunning,
					Resize: corev1.PodResizeStatusDeferred,
				},
			},
			want: false,
		},
		{
			name: "K8s 1.32 deprecated Status.Resize Infeasible is still eligible",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase:  corev1.PodRunning,
					Resize: corev1.PodResizeStatusInfeasible,
				},
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := IsEligibleForResize(tt.pod)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestPreservesQoS(t *testing.T) {
	guaranteedPod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app"}},
		},
		Status: corev1.PodStatus{QOSClass: corev1.PodQOSGuaranteed},
	}
	burstablePod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app"}},
		},
		Status: corev1.PodStatus{QOSClass: corev1.PodQOSBurstable},
	}

	tests := []struct {
		name      string
		pod       *corev1.Pod
		container string
		target    corev1.ResourceRequirements
		want      bool
	}{
		{
			name:      "guaranteed pod with requests equal to limits preserves QoS",
			pod:       guaranteedPod,
			container: "app",
			target: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("200m"),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("200m"),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
			},
			want: true,
		},
		{
			name:      "guaranteed pod with requests less than limits breaks QoS",
			pod:       guaranteedPod,
			container: "app",
			target: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("200m"),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
			},
			want: false,
		},
		{
			name:      "guaranteed pod with missing memory request breaks QoS",
			pod:       guaranteedPod,
			container: "app",
			target: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("200m"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("200m"),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
			},
			want: false,
		},
		{
			name:      "burstable pod always preserves QoS",
			pod:       burstablePod,
			container: "app",
			target: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("50m"),
					corev1.ResourceMemory: resource.MustParse("64Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("500m"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
				},
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := PreservesQoS(tt.pod, tt.container, tt.target, QoSPlan{})
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResizePod_ContainerNotFound(t *testing.T) {
	pod := newTestPod("web-0", "default", "app", "100m", "128Mi", "200m", "256Mi")
	fakeClient := fake.NewSimpleClientset(pod)

	resizer := NewPodResizer(fakeClient, testr.New(t))

	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("250m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
	}

	results, err := resizer.ResizePod(context.Background(), pod, "nonexistent", target)
	assert.Error(t, err)
	assert.Nil(t, results)
	assert.Contains(t, err.Error(), "not found")
}

func TestResizePod_ContainerMissingAfterRetryGet(t *testing.T) {
	pod := newTestPod("web-0", "default", "app", "100m", "128Mi", "200m", "256Mi")
	stored := newTestPod("web-0", "default", "sidecar", "100m", "128Mi", "200m", "256Mi")
	fakeClient := fake.NewSimpleClientset(stored)

	resizer := NewPodResizer(fakeClient, testr.New(t))
	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("250m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
	}

	results, err := resizer.ResizePod(context.Background(), pod, "app", target)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `container "app" not found`)
	require.Len(t, results, 2)
	assert.False(t, results[0].Success)
	assert.False(t, results[1].Success)
}

func TestResizePod_UpdateResizeAPIError(t *testing.T) {
	pod := newTestPod("web-0", "default", "app", "100m", "128Mi", "200m", "256Mi")
	fakeClient := fake.NewSimpleClientset(pod)
	fakeClient.PrependReactor("update", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "resize" {
			return false, nil, nil
		}
		return true, nil, fmt.Errorf("node has insufficient resources")
	})

	resizer := NewPodResizer(fakeClient, testr.New(t))

	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("250m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
	}

	results, err := resizer.ResizePod(context.Background(), pod, "app", target)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "calling UpdateResize for pod default/web-0")
	assert.Contains(t, err.Error(), "node has insufficient resources")

	require.Len(t, results, 2)
	assert.Equal(t, "cpu", results[0].Resource)
	assert.Equal(t, "memory", results[1].Resource)
	assert.False(t, results[0].Success)
	assert.False(t, results[1].Success)
	assert.Error(t, results[0].Error)
	assert.Error(t, results[1].Error)
	assert.Equal(t, "web-0", results[0].PodName)
	assert.Equal(t, "app", results[0].Container)
	assert.Equal(t, "InPlace", results[0].Method)
}

func TestResizePod_TimeoutAfterCommitIsSuccess(t *testing.T) {
	pod := newTestPod("web-0", "default", "app", "100m", "128Mi", "200m", "256Mi")
	fakeClient := fake.NewSimpleClientset(pod)
	fakeClient.PrependReactor("update", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "resize" {
			return false, nil, nil
		}
		obj := action.(k8stesting.UpdateAction).GetObject()
		if err := fakeClient.Tracker().Update(corev1.SchemeGroupVersion.WithResource("pods"), obj, action.GetNamespace()); err != nil {
			return true, nil, err
		}
		return true, nil, fmt.Errorf("net/http: timeout awaiting response headers")
	})

	resizer := NewPodResizer(fakeClient, testr.New(t))
	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("250m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("1Gi"),
		},
	}

	results, err := resizer.ResizePod(context.Background(), pod, "app", target)
	require.NoError(t, err)
	require.Len(t, results, 2)
	assert.True(t, results[0].Success, "committed cpu resize must not be reported as failure")
	assert.True(t, results[1].Success, "committed memory resize must not be reported as failure")
	assert.True(t, results[0].From.Equal(resource.MustParse("100m")), "from cpu %s", results[0].From.String())
	assert.True(t, results[0].To.Equal(resource.MustParse("250m")), "to cpu %s", results[0].To.String())
	assert.True(t, results[1].From.Equal(resource.MustParse("128Mi")), "from memory %s", results[1].From.String())
	assert.True(t, results[1].To.Equal(resource.MustParse("512Mi")), "to memory %s", results[1].To.String())
}

func TestResizePod_TimeoutWhenAlreadyAtTargetStaysError(t *testing.T) {
	pod := newTestPod("web-0", "default", "app", "250m", "512Mi", "500m", "1Gi")
	fakeClient := fake.NewSimpleClientset(pod)
	fakeClient.PrependReactor("update", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "resize" {
			return false, nil, nil
		}
		return true, nil, fmt.Errorf("net/http: timeout awaiting response headers")
	})

	resizer := NewPodResizer(fakeClient, testr.New(t))
	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("250m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("1Gi"),
		},
	}

	results, err := resizer.ResizePod(context.Background(), pod, "app", target)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "timeout awaiting response headers")
	require.Len(t, results, 2)
	assert.False(t, results[0].Success)
	assert.False(t, results[1].Success)
}

func TestResizePod_ConflictThenSuccess(t *testing.T) {
	pod := newTestPod("web-0", "default", "app", "100m", "128Mi", "200m", "256Mi")
	fakeClient := fake.NewSimpleClientset(pod)
	var updates atomic.Int32
	fakeClient.PrependReactor("update", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "resize" {
			return false, nil, nil
		}
		if updates.Add(1) == 1 {
			return true, nil, apierrors.NewConflict(
				schema.GroupResource{Resource: "pods"}, "web-0", fmt.Errorf("resourceVersion changed"))
		}
		return false, nil, nil
	})

	resizer := NewPodResizer(fakeClient, testr.New(t))
	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("250m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
	}

	results, err := resizer.ResizePod(context.Background(), pod, "app", target)
	require.NoError(t, err)
	assert.Equal(t, int32(2), updates.Load(), "first UpdateResize 409 must retry")
	require.NotEmpty(t, results)
	assert.True(t, results[0].Success)
	assert.Equal(t, "app", results[0].Container)
	assert.Equal(t, "InPlace", results[0].Method)
}

func TestResizePod_GetNotFound(t *testing.T) {
	pod := newTestPod("web-0", "default", "app", "100m", "128Mi", "200m", "256Mi")
	fakeClient := fake.NewSimpleClientset()
	resizer := NewPodResizer(fakeClient, testr.New(t))
	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("250m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
	}

	results, err := resizer.ResizePod(context.Background(), pod, "app", target)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "re-fetching pod default/web-0")
	require.Len(t, results, 2)
	assert.False(t, results[0].Success)
}

// ---------- findContainer ----------

func TestFindContainer_RegularContainer(t *testing.T) {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app"}},
		},
	}
	idx, isInit := findContainer(pod, "app")
	assert.Equal(t, 0, idx)
	assert.False(t, isInit)
}

func TestFindContainer_InitContainer(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "istio-proxy", RestartPolicy: &always}},
			Containers:     []corev1.Container{{Name: "app"}},
		},
	}
	idx, isInit := findContainer(pod, "istio-proxy")
	assert.Equal(t, 0, idx)
	assert.True(t, isInit)
}

func TestFindContainer_NotFound(t *testing.T) {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app"}},
		},
	}
	idx, _ := findContainer(pod, "missing")
	assert.Equal(t, -1, idx)
}

// ---------- WouldRestartContainer ----------

func TestWouldRestartContainer_RestartPolicy(t *testing.T) {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "app",
					ResizePolicy: []corev1.ContainerResizePolicy{
						{ResourceName: corev1.ResourceMemory, RestartPolicy: corev1.RestartContainer},
					},
				},
			},
		},
	}
	assert.True(t, WouldRestartContainer(pod, "app"))
}

func TestWouldRestartContainer_NotRequired(t *testing.T) {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "app",
					ResizePolicy: []corev1.ContainerResizePolicy{
						{ResourceName: corev1.ResourceCPU, RestartPolicy: corev1.NotRequired},
					},
				},
			},
		},
	}
	assert.False(t, WouldRestartContainer(pod, "app"))
}

func TestWouldRestartContainer_NoPolicy(t *testing.T) {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "app"},
			},
		},
	}
	assert.False(t, WouldRestartContainer(pod, "app"))
}

func TestWouldRestartContainer_ContainerNotFound(t *testing.T) {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "other"},
			},
		},
	}
	assert.False(t, WouldRestartContainer(pod, "app"))
}

// ---------- RestartContainerResources ----------

func TestRestartContainerResources_MemoryOnly(t *testing.T) {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "app",
					ResizePolicy: []corev1.ContainerResizePolicy{
						{ResourceName: corev1.ResourceCPU, RestartPolicy: corev1.NotRequired},
						{ResourceName: corev1.ResourceMemory, RestartPolicy: corev1.RestartContainer},
					},
				},
			},
		},
	}
	assert.Equal(t, []string{"memory"}, RestartContainerResources(pod, "app"))
}

func TestRestartContainerResources_Both(t *testing.T) {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "app",
					ResizePolicy: []corev1.ContainerResizePolicy{
						{ResourceName: corev1.ResourceCPU, RestartPolicy: corev1.RestartContainer},
						{ResourceName: corev1.ResourceMemory, RestartPolicy: corev1.RestartContainer},
					},
				},
			},
		},
	}
	result := RestartContainerResources(pod, "app")
	assert.Len(t, result, 2)
	assert.Contains(t, result, "cpu")
	assert.Contains(t, result, "memory")
}

func TestRestartContainerResources_None(t *testing.T) {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "app",
					ResizePolicy: []corev1.ContainerResizePolicy{
						{ResourceName: corev1.ResourceCPU, RestartPolicy: corev1.NotRequired},
						{ResourceName: corev1.ResourceMemory, RestartPolicy: corev1.NotRequired},
					},
				},
			},
		},
	}
	assert.Nil(t, RestartContainerResources(pod, "app"))
}

func TestMergeResources(t *testing.T) {
	tests := []struct {
		name          string
		current       corev1.ResourceRequirements
		target        corev1.ResourceRequirements
		wantLimitsNil bool
		wantCPULimit  string
		wantMemLimit  string
	}{
		{
			name: "target has limits, use target limits",
			current: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi")},
			},
			target: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("2Gi")},
			},
			wantCPULimit: "500m",
			wantMemLimit: "2Gi",
		},
		{
			name: "target has no limits, current has limits, preserve current",
			current: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi")},
			},
			target: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")},
			},
			wantCPULimit: "1",
			wantMemLimit: "1Gi",
		},
		{
			name: "neither has limits",
			current: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")},
			},
			target: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")},
			},
			wantLimitsNil: true,
		},
		{
			name: "memory limit decrease allowed when target explicitly sets limit",
			current: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
			},
			target: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
			},
			wantMemLimit: "512Mi", // target explicitly set limit, no clamp
		},
		{
			name: "memory limit decrease clamped when target does not set limit",
			current: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
			},
			target: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
				// No limits in target: limit carried forward from current, clamped.
			},
			wantMemLimit: "1Gi", // clamped: carried-forward limit not decreased
		},
		{
			name: "memory limit increase allowed",
			current: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
			},
			target: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2Gi")},
			},
			wantMemLimit: "2Gi",
		},
		{
			name: "current has no limits, target adds limits",
			current: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")},
				// No limits on current pod.
			},
			target: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			},
			wantCPULimit: "1",
		},
		{
			name: "mixed controlledValues: target has only CPU limit, memory limit preserved from current",
			current: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("500m"),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("512Mi"),
				},
			},
			target: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("250m"),
					corev1.ResourceMemory: resource.MustParse("200Mi"),
				},
				// Only CPU limit set (CPU: RequestsAndLimits, Memory: RequestsOnly)
				Limits: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("500m"),
				},
			},
			wantCPULimit: "500m",
			wantMemLimit: "512Mi", // preserved from current, not dropped
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			merged := MergeResources(tt.current, tt.target)
			assert.Equal(t, tt.target.Requests.Cpu().MilliValue(), merged.Requests.Cpu().MilliValue())
			if tt.wantLimitsNil {
				assert.Nil(t, merged.Limits)
				return
			}
			require.NotNil(t, merged.Limits)
			if tt.wantCPULimit != "" {
				want := resource.MustParse(tt.wantCPULimit)
				assert.Equal(t, want.MilliValue(), merged.Limits.Cpu().MilliValue(), "CPU limit")
			}
			if tt.wantMemLimit != "" {
				want := resource.MustParse(tt.wantMemLimit)
				assert.Equal(t, want.Value(), merged.Limits.Memory().Value(), "memory limit")
			}
		})
	}
}

func TestMergeResources_ClampsRequestToLeftoverLiveLimit(t *testing.T) {
	current := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")},
	}
	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")},
	}

	merged := MergeResources(current, target)
	require.NotNil(t, merged.Requests)
	require.NotNil(t, merged.Limits)
	assert.True(t, merged.Requests.Cpu().Equal(resource.MustParse("200m")),
		"merged CPU request %s must clamp to leftover live limit 200m", merged.Requests.Cpu().String())
	assert.True(t, merged.Limits.Cpu().Equal(resource.MustParse("200m")),
		"leftover CPU limit must stay 200m, got %s", merged.Limits.Cpu().String())
}

func TestRaiseInheritedLimitToRequest_RestoresRequestAboveLiveLimit(t *testing.T) {
	live := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
	}
	original := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("256Mi"),
		},
	}
	raised := RaiseInheritedLimitToRequest(live, original, original)
	merged := MergeResources(live, raised)
	assert.True(t, merged.Requests.Cpu().Equal(resource.MustParse("500m")))
	assert.True(t, merged.Requests.Memory().Equal(resource.MustParse("256Mi")))
	assert.True(t, merged.Limits.Cpu().Equal(resource.MustParse("500m")))
	assert.True(t, merged.Limits.Memory().Equal(resource.MustParse("256Mi")))
}

func TestMergeResources_PreservesExtendedRequests(t *testing.T) {
	gpu := corev1.ResourceName("nvidia.com/gpu")
	huge := corev1.ResourceName("hugepages-2Mi")
	eph := corev1.ResourceEphemeralStorage
	current := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("256Mi"),
			gpu:                   resource.MustParse("1"),
			huge:                  resource.MustParse("4Mi"),
			eph:                   resource.MustParse("1Gi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("1"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
			gpu:                   resource.MustParse("1"),
		},
	}
	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("250m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
	}

	merged := MergeResources(current, target)
	require.NotNil(t, merged.Requests)
	cpuReq := merged.Requests[corev1.ResourceCPU]
	memReq := merged.Requests[corev1.ResourceMemory]
	assert.True(t, cpuReq.Equal(resource.MustParse("250m")),
		"CPU request should overlay to 250m, got %s", cpuReq.String())
	assert.True(t, memReq.Equal(resource.MustParse("128Mi")),
		"memory request should overlay to 128Mi, got %s", memReq.String())
	require.Contains(t, merged.Requests, gpu, "nvidia.com/gpu request must survive merge")
	gpuReq := merged.Requests[gpu]
	assert.True(t, gpuReq.Equal(resource.MustParse("1")),
		"gpu request should stay 1, got %s", gpuReq.String())
	require.Contains(t, merged.Requests, huge, "hugepages-2Mi request must survive merge")
	hugeReq := merged.Requests[huge]
	assert.True(t, hugeReq.Equal(resource.MustParse("4Mi")),
		"hugepages-2Mi request should stay 4Mi, got %s", hugeReq.String())
	require.Contains(t, merged.Requests, eph, "ephemeral-storage request must survive merge")
	ephReq := merged.Requests[eph]
	assert.True(t, ephReq.Equal(resource.MustParse("1Gi")),
		"ephemeral-storage request should stay 1Gi, got %s", ephReq.String())
	require.Contains(t, merged.Limits, gpu, "gpu limit must survive merge")
	gpuLim := merged.Limits[gpu]
	assert.True(t, gpuLim.Equal(resource.MustParse("1")),
		"gpu limit should stay 1, got %s", gpuLim.String())
}

func TestIsResizeInfeasible(t *testing.T) {
	tests := []struct {
		name string
		pod  *corev1.Pod
		want bool
	}{
		{
			name: "no conditions",
			pod:  &corev1.Pod{},
			want: false,
		},
		{
			name: "infeasible condition present",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{Type: "PodResizePending", Status: corev1.ConditionTrue, Reason: "Infeasible"},
					},
				},
			},
			want: true,
		},
		{
			name: "resize pending but not infeasible",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{Type: "PodResizePending", Status: corev1.ConditionTrue, Reason: "Deferred"},
					},
				},
			},
			want: false,
		},
		{
			name: "K8s 1.32 deprecated Status.Resize Infeasible",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Resize: corev1.PodResizeStatusInfeasible,
				},
			},
			want: true,
		},
		{
			name: "K8s 1.32 deprecated Status.Resize InProgress is not infeasible",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Resize: corev1.PodResizeStatusInProgress,
				},
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsResizeInfeasible(tt.pod))
		})
	}
}

func TestIsResizeDeferred(t *testing.T) {
	tests := []struct {
		name string
		pod  *corev1.Pod
		want bool
	}{
		{
			name: "no conditions",
			pod:  &corev1.Pod{},
			want: false,
		},
		{
			name: "deferred condition present",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{Type: "PodResizePending", Status: corev1.ConditionTrue, Reason: "Deferred"},
					},
				},
			},
			want: true,
		},
		{
			name: "infeasible is not deferred",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{Type: "PodResizePending", Status: corev1.ConditionTrue, Reason: "Infeasible"},
					},
				},
			},
			want: false,
		},
		{
			name: "K8s 1.32 deprecated Status.Resize Deferred",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Resize: corev1.PodResizeStatusDeferred,
				},
			},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsResizeDeferred(tt.pod))
		})
	}
}

func TestResizeApplyOutstanding(t *testing.T) {
	stale := metav1.NewTime(time.Now().Add(-2 * time.Hour))
	tests := []struct {
		name string
		pod  *corev1.Pod
		want bool
	}{
		{name: "nil", pod: nil, want: false},
		{name: "no status", pod: &corev1.Pod{}, want: false},
		{
			name: "deferred",
			pod: &corev1.Pod{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
				Type: corev1.PodResizePending, Status: corev1.ConditionTrue, Reason: "Deferred",
			}}}},
			want: true,
		},
		{
			name: "pending without a reason",
			pod: &corev1.Pod{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
				Type: corev1.PodResizePending, Status: corev1.ConditionTrue,
			}}}},
			want: true,
		},
		{
			name: "infeasible is not outstanding",
			pod: &corev1.Pod{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
				Type: corev1.PodResizePending, Status: corev1.ConditionTrue, Reason: "Infeasible",
			}}}},
			want: false,
		},
		{
			name: "in progress",
			pod: &corev1.Pod{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
				Type: corev1.PodResizeInProgress, Status: corev1.ConditionTrue,
			}}}},
			want: true,
		},
		{
			name: "false in progress",
			pod: &corev1.Pod{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
				Type: corev1.PodResizeInProgress, Status: corev1.ConditionFalse,
			}}}},
			want: false,
		},
		{
			name: "stale in progress",
			pod: &corev1.Pod{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
				Type: corev1.PodResizeInProgress, Status: corev1.ConditionTrue, LastTransitionTime: stale,
			}}}},
			want: false,
		},
		{
			name: "legacy deferred",
			pod:  &corev1.Pod{Status: corev1.PodStatus{Resize: corev1.PodResizeStatusDeferred}},
			want: true,
		},
		{
			name: "legacy in progress",
			pod:  &corev1.Pod{Status: corev1.PodStatus{Resize: corev1.PodResizeStatusInProgress}},
			want: true,
		},
		{
			name: "legacy infeasible",
			pod:  &corev1.Pod{Status: corev1.PodStatus{Resize: corev1.PodResizeStatusInfeasible}},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ResizeApplyOutstanding(tt.pod))
			if tt.name == "stale in progress" {
				assert.True(t, InProgressStale(tt.pod))
			} else {
				assert.False(t, InProgressStale(tt.pod))
			}
		})
	}
}

func TestResizeDeferredSince(t *testing.T) {
	ts := metav1.NewTime(time.Unix(1_700_000_000, 0).UTC())
	pod := &corev1.Pod{
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{
				{
					Type:               "PodResizePending",
					Status:             corev1.ConditionTrue,
					Reason:             "Deferred",
					LastTransitionTime: ts,
				},
			},
		},
	}
	assert.True(t, ts.Time.Equal(ResizeDeferredSince(pod)))
	assert.True(t, ResizeDeferredSince(&corev1.Pod{}).IsZero())
}

func TestResizePod_SkipsReplacementUID(t *testing.T) {
	original := newTestPod("web-0", "default", "app", "100m", "128Mi", "200m", "256Mi")
	original.UID = "uid-old"
	replacement := original.DeepCopy()
	replacement.UID = "uid-new"
	fakeClient := fake.NewSimpleClientset(replacement)
	fakeClient.PrependReactor("update", "pods", resizeReactor)
	resizer := NewPodResizer(fakeClient, testr.New(t))
	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("250m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
	}

	_, err := resizer.ResizePod(context.Background(), original, "app", target)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "live uid uid-new")
	assert.Contains(t, err.Error(), "expected uid-old")
	for _, action := range fakeClient.Actions() {
		assert.NotEqual(t, "resize", action.GetSubresource(),
			"a replacement pod must not be resized")
	}
}

func TestEvictPod_SetsUIDPrecondition(t *testing.T) {
	pod := newTestPod("worker-0", "default", "app", "100m", "128Mi", "200m", "256Mi")
	pod.UID = "uid-live"
	fakeClient := fake.NewSimpleClientset(pod)
	resizer := NewPodResizer(fakeClient, testr.New(t))
	require.NoError(t, resizer.EvictPod(context.Background(), pod))

	var eviction *policyv1.Eviction
	for _, action := range fakeClient.Actions() {
		if action.GetVerb() == "create" && action.GetSubresource() == "eviction" {
			eviction = action.(k8stesting.CreateAction).GetObject().(*policyv1.Eviction)
		}
	}
	require.NotNil(t, eviction)
	require.NotNil(t, eviction.DeleteOptions)
	require.NotNil(t, eviction.DeleteOptions.Preconditions)
	require.NotNil(t, eviction.DeleteOptions.Preconditions.UID)
	assert.Equal(t, pod.UID, *eviction.DeleteOptions.Preconditions.UID)
}

func TestEvictPod_CallsEvictionAPI(t *testing.T) {
	pod := newTestPod("worker-0", "default", "app", "100m", "128Mi", "200m", "256Mi")
	fakeClient := fake.NewSimpleClientset(pod)

	resizer := NewPodResizer(fakeClient, testr.New(t))
	err := resizer.EvictPod(context.Background(), pod)
	require.NoError(t, err)

	var found bool
	for _, action := range fakeClient.Actions() {
		if action.GetVerb() == "create" && action.GetResource().Resource == "pods" &&
			action.GetSubresource() == "eviction" {
			found = true
			break
		}
	}
	assert.True(t, found, "Eviction action was not recorded on the fake client")
}

func TestResizePod_InitContainer(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "job-0", Namespace: "batch"},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{
				{
					Name:          "init-sidecar",
					RestartPolicy: &always,
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("100m"),
							corev1.ResourceMemory: resource.MustParse("64Mi"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("128Mi"),
						},
					},
				},
			},
			Containers: []corev1.Container{
				{
					Name: "main",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("500m"),
							corev1.ResourceMemory: resource.MustParse("256Mi"),
						},
					},
				},
			},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}

	fakeClient := fake.NewSimpleClientset(pod)
	fakeClient.PrependReactor("update", "pods", resizeReactor)

	resizer := NewPodResizer(fakeClient, testr.New(t))
	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("250m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
	}

	results, err := resizer.ResizePod(context.Background(), pod, "init-sidecar", target)
	require.NoError(t, err)
	assert.NotEmpty(t, results)

	// Verify the UpdateResize action targeted InitContainers, not Containers.
	for _, action := range fakeClient.Actions() {
		if action.GetVerb() == "update" && action.GetSubresource() == "resize" {
			updatedPod := action.(k8stesting.UpdateAction).GetObject().(*corev1.Pod)
			gotCPU := updatedPod.Spec.InitContainers[0].Resources.Requests[corev1.ResourceCPU]
			assert.True(t, gotCPU.Equal(resource.MustParse("250m")),
				"expected init container cpu request 250m, got %s", gotCPU.String())
			// Ensure regular container was NOT modified.
			mainCPU := updatedPod.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU]
			assert.True(t, mainCPU.Equal(resource.MustParse("500m")),
				"main container should not be modified, got %s", mainCPU.String())
			break
		}
	}
}

func TestEvictPod_ReturnsErrorOnFailure(t *testing.T) {
	pod := newTestPod("worker-1", "default", "app", "100m", "128Mi", "200m", "256Mi")
	fakeClient := fake.NewSimpleClientset(pod)
	fakeClient.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() == "eviction" {
			return true, nil, fmt.Errorf("eviction denied by PDB")
		}
		return false, nil, nil
	})

	resizer := NewPodResizer(fakeClient, testr.New(t))
	err := resizer.EvictPod(context.Background(), pod)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "eviction denied by PDB")
}

func TestClampMemoryLimitForPolicy(t *testing.T) {
	tests := []struct {
		name           string
		resizePolicy   []corev1.ContainerResizePolicy
		currentMemLim  string
		targetMemLim   string
		expectedMemLim string
	}{
		{
			name: "NotRequired prevents memory limit decrease", resizePolicy: []corev1.ContainerResizePolicy{
				{ResourceName: corev1.ResourceMemory, RestartPolicy: corev1.NotRequired},
			},
			currentMemLim:  "1Gi",
			targetMemLim:   "64Mi",
			expectedMemLim: "1Gi",
		},
		{
			name:           "no resize policy defaults to NotRequired, prevents decrease",
			resizePolicy:   nil,
			currentMemLim:  "1Gi",
			targetMemLim:   "64Mi",
			expectedMemLim: "1Gi",
		},
		{
			name: "RestartContainer allows memory limit decrease",
			resizePolicy: []corev1.ContainerResizePolicy{
				{ResourceName: corev1.ResourceMemory, RestartPolicy: corev1.RestartContainer},
			},
			currentMemLim:  "1Gi",
			targetMemLim:   "64Mi",
			expectedMemLim: "64Mi",
		},
		{
			name: "memory limit increase is always allowed",
			resizePolicy: []corev1.ContainerResizePolicy{
				{ResourceName: corev1.ResourceMemory, RestartPolicy: corev1.NotRequired},
			},
			currentMemLim:  "64Mi",
			targetMemLim:   "1Gi",
			expectedMemLim: "1Gi",
		},
		{
			name: "no target memory limit is a no-op",
			resizePolicy: []corev1.ContainerResizePolicy{
				{ResourceName: corev1.ResourceMemory, RestartPolicy: corev1.NotRequired},
			},
			currentMemLim:  "1Gi",
			targetMemLim:   "",
			expectedMemLim: "",
		},
		{
			name: "container has no current memory limit",
			resizePolicy: []corev1.ContainerResizePolicy{
				{ResourceName: corev1.ResourceMemory, RestartPolicy: corev1.NotRequired},
			},
			currentMemLim:  "",
			targetMemLim:   "512Mi",
			expectedMemLim: "512Mi",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resources := corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
			}
			if tt.currentMemLim != "" {
				resources.Limits = corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse(tt.currentMemLim),
				}
			}
			pod := &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:         "app",
							ResizePolicy: tt.resizePolicy,
							Resources:    resources,
						},
					},
				},
			}

			target := corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("64Mi"),
				},
			}
			if tt.targetMemLim != "" {
				target.Limits = corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse(tt.targetMemLim),
				}
			}

			result := ClampMemoryLimitForPolicy(pod, "app", target, false)

			if tt.expectedMemLim == "" {
				assert.Empty(t, result.Limits)
			} else {
				expected := resource.MustParse(tt.expectedMemLim)
				actual := result.Limits[corev1.ResourceMemory]
				assert.True(t, expected.Equal(actual),
					"expected memory limit %s, got %s", expected.String(), actual.String())
			}
		})
	}
}

func TestClampMemoryLimitForPolicy_CPUOnlyLimitsAreUnchanged(t *testing.T) {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: "app",
				ResizePolicy: []corev1.ContainerResizePolicy{
					{ResourceName: corev1.ResourceMemory, RestartPolicy: corev1.NotRequired},
				},
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
				},
			}},
		},
	}
	target := corev1.ResourceRequirements{
		Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")},
	}

	result := ClampMemoryLimitForPolicy(pod, "app", target, false)

	assert.Equal(t, target.Limits, result.Limits)
	_, hasMem := result.Limits[corev1.ResourceMemory]
	assert.False(t, hasMem, "a CPU-only target must not gain a memory limit")
}

func TestClampMemoryLimitForPolicy_AllowInPlaceDecrease(t *testing.T) {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: "app",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
				},
				ResizePolicy: []corev1.ContainerResizePolicy{
					{ResourceName: corev1.ResourceMemory, RestartPolicy: corev1.NotRequired},
				},
			}},
		},
	}
	target := corev1.ResourceRequirements{
		Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
	}
	// Before 1.34: clamp preserves current limit.
	clamped := ClampMemoryLimitForPolicy(pod, "app", target, false)
	assert.True(t, resource.MustParse("1Gi").Equal(clamped.Limits[corev1.ResourceMemory]))
	// 1.34+: allow live decrease.
	unclamped := ClampMemoryLimitForPolicy(pod, "app", target, true)
	assert.True(t, resource.MustParse("512Mi").Equal(unclamped.Limits[corev1.ResourceMemory]))
}

func TestAllowsInPlaceMemoryLimitDecrease(t *testing.T) {
	assert.False(t, AllowsInPlaceMemoryLimitDecrease("v1.33.0"))
	assert.True(t, AllowsInPlaceMemoryLimitDecrease("v1.34.0"))
	assert.True(t, AllowsInPlaceMemoryLimitDecrease("v1.34.7"))
	assert.True(t, AllowsInPlaceMemoryLimitDecrease("v1.35.0"))
	assert.True(t, AllowsInPlaceMemoryLimitDecrease("v1.35.4-k3s1"))
	assert.True(t, AllowsInPlaceMemoryLimitDecrease("v1.36.0+abc"))
	assert.False(t, AllowsInPlaceMemoryLimitDecrease(""))
	assert.False(t, AllowsInPlaceMemoryLimitDecrease("bogus"))
}

func TestClampMemoryLimitForPolicy_InitContainer(t *testing.T) {
	// Sidecar containers (init containers with restartPolicy: Always) also
	// support in-place resize. Verify the clamp logic finds the container
	// when it is an init container, not a regular container.
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{
				{
					Name: "sidecar",
					ResizePolicy: []corev1.ContainerResizePolicy{
						{ResourceName: corev1.ResourceMemory, RestartPolicy: corev1.NotRequired},
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("256Mi"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("512Mi"),
						},
					},
				},
			},
			Containers: []corev1.Container{
				{Name: "main", Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
				}},
			},
		},
	}
	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
		Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
	}

	result := ClampMemoryLimitForPolicy(pod, "sidecar", target, false)

	// NotRequired policy on init container: memory limit decrease from 512Mi
	// to 256Mi should be clamped back to 512Mi.
	expected := resource.MustParse("512Mi")
	actual := result.Limits[corev1.ResourceMemory]
	assert.True(t, expected.Equal(actual),
		"expected memory limit %s, got %s", expected.String(), actual.String())
}

func TestClampMemoryLimitForPolicy_ContainerNotFound(t *testing.T) {
	// When the container name doesn't match any container in the pod,
	// the loop exhausts without finding a match and returns the target
	// unmodified (line 318 fallthrough).
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "app",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("256Mi"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("1Gi"),
						},
					},
				},
			},
		},
	}

	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
	}

	result := ClampMemoryLimitForPolicy(pod, "nonexistent", target, false)

	// Target should be returned unmodified when the container is not found.
	expectedMem := resource.MustParse("128Mi")
	actualMem := result.Limits[corev1.ResourceMemory]
	assert.True(t, expectedMem.Equal(actualMem),
		"expected target memory limit %s unchanged, got %s", expectedMem.String(), actualMem.String())
}

func TestResizePod_InPlaceRaisesEnvelopeInSameUpdate(t *testing.T) {
	pod := newTestPod("web-0", "default", "app", "100m", "128Mi", "500m", "1Gi")
	pod.Spec.Resources = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
	}
	fakeClient := fake.NewSimpleClientset(pod)
	fakeClient.PrependReactor("update", "pods", resizeReactor)
	resizer := NewPodResizer(fakeClient, testr.New(t))
	resizer.InPlacePodLevelResources = true

	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("250m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
	}
	_, err := resizer.ResizePod(context.Background(), pod, "app", target)
	require.NoError(t, err)

	var updated *corev1.Pod
	for _, action := range fakeClient.Actions() {
		if action.GetVerb() == "update" && action.GetSubresource() == "resize" {
			updated = action.(k8stesting.UpdateAction).GetObject().(*corev1.Pod)
			break
		}
	}
	require.NotNil(t, updated, "expected one UpdateResize")
	require.NotNil(t, updated.Spec.Resources)
	assert.True(t, updated.Spec.Resources.Requests.Cpu().Equal(resource.MustParse("250m")),
		"envelope cpu request should rise to 250m, got %s", updated.Spec.Resources.Requests.Cpu().String())
	gotCPU := updated.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU]
	assert.True(t, gotCPU.Equal(resource.MustParse("250m")),
		"container cpu should be applied in the same payload, got %s", gotCPU.String())
}

func TestResizePod_NilEnvelopeNotWritten(t *testing.T) {
	pod := newTestPod("web-0", "default", "app", "100m", "128Mi", "200m", "256Mi")
	fakeClient := fake.NewSimpleClientset(pod)
	fakeClient.PrependReactor("update", "pods", resizeReactor)
	resizer := NewPodResizer(fakeClient, testr.New(t))
	resizer.InPlacePodLevelResources = true

	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("150m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
	}
	_, err := resizer.ResizePod(context.Background(), pod, "app", target)
	require.NoError(t, err)

	for _, action := range fakeClient.Actions() {
		if action.GetVerb() == "update" && action.GetSubresource() == "resize" {
			updated := action.(k8stesting.UpdateAction).GetObject().(*corev1.Pod)
			assert.Nil(t, updated.Spec.Resources, "must not invent spec.resources")
			return
		}
	}
	t.Fatal("UpdateResize was not recorded")
}

func TestResizePod_InPlaceOffLeavesEnvelopeUnchanged(t *testing.T) {
	pod := newTestPod("web-0", "default", "app", "100m", "128Mi", "200m", "256Mi")
	pod.Spec.Resources = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
	}
	fakeClient := fake.NewSimpleClientset(pod)
	fakeClient.PrependReactor("update", "pods", resizeReactor)
	resizer := NewPodResizer(fakeClient, testr.New(t))

	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("150m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
	}
	_, err := resizer.ResizePod(context.Background(), pod, "app", target)
	require.NoError(t, err)

	for _, action := range fakeClient.Actions() {
		if action.GetVerb() == "update" && action.GetSubresource() == "resize" {
			updated := action.(k8stesting.UpdateAction).GetObject().(*corev1.Pod)
			require.NotNil(t, updated.Spec.Resources)
			assert.True(t, updated.Spec.Resources.Requests.Cpu().Equal(resource.MustParse("100m")),
				"in-place off must not raise the envelope, got %s", updated.Spec.Resources.Requests.Cpu().String())
			return
		}
	}
	t.Fatal("UpdateResize was not recorded")
}
