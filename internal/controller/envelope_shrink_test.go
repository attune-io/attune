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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
	"github.com/attune-io/attune/internal/resize"
)

func TestCreateEnvelopeBaselineNotLifted(t *testing.T) {
	t.Parallel()
	pod := envelopeSlackPod(t, "800m")
	r, policy, cs := envelopeShrinkReconciler(t, pod)
	assert.Equal(t, "800m", pod.Annotations[resize.AnnotationEnvelopeLastCPURequest])

	assert.False(t, r.shrinkOneEnvelope(context.Background(), policy, pod))
	live, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, live.Spec.Resources.Requests.Cpu().Equal(resource.MustParse("800m")))
	assert.Equal(t, "200m", live.Annotations[resize.AnnotationEnvelopeBaselineCPURequest])

	live.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = resource.MustParse("300m")
	_, err = cs.CoreV1().Pods(pod.Namespace).Update(context.Background(), live, metav1.UpdateOptions{})
	require.NoError(t, err)
	assert.False(t, r.shrinkOneEnvelope(context.Background(), policy, live))
	after, err := cs.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, after.Spec.Resources.Requests.Cpu().Equal(resource.MustParse("300m")),
		"container sum 300m shrinks above the 200m baseline, got %s", after.Spec.Resources.Requests.Cpu().String())
	assert.Equal(t, "200m", after.Annotations[resize.AnnotationEnvelopeBaselineCPURequest])
	assert.True(t, after.Spec.Resources.Limits.Cpu().Equal(resource.MustParse("2")))
}

func TestEnvelopeBaselineSurvivesTrackingCleanup(t *testing.T) {
	t.Parallel()
	pod := envelopeSlackPod(t, "800m")
	pod.Annotations[annotationResizedAt] = "2026-01-01T00:00:00Z"
	pod.Annotations[annotationPolicy] = "p"
	pod.Annotations[annotationResizedContainers] = "main"

	raw, err := trackingCleanupMergePatch(pod)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), resize.AnnotationEnvelopeBaseline)
	assert.NotContains(t, string(raw), resize.AnnotationEnvelopeLastCPURequest)
	assert.Contains(t, string(raw), annotationResizedAt)

	scheme := testScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod.DeepCopy()).Build()
	r := NewAttunePolicyReconciler()
	r.Client = c
	r.Scheme = scheme
	require.NoError(t, r.patchRemoveTrackingAnnotations(context.Background(), pod))

	var stored corev1.Pod
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}, &stored))
	assert.Equal(t, "200m", stored.Annotations[resize.AnnotationEnvelopeBaselineCPURequest])
	assert.Equal(t, "800m", stored.Annotations[resize.AnnotationEnvelopeLastCPURequest])
	assert.Empty(t, stored.Annotations[annotationResizedAt])
	assert.Empty(t, stored.Annotations[annotationPolicy])

	stored.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = resource.MustParse("300m")
	cs := kubefake.NewSimpleClientset(stored.DeepCopy())
	r.Clientset = cs
	policy := newTestPolicy("p", "default")
	assert.False(t, r.shrinkOneEnvelope(context.Background(), policy, &stored))
	after, err := cs.CoreV1().Pods(stored.Namespace).Get(context.Background(), stored.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.True(t, after.Spec.Resources.Requests.Cpu().Equal(resource.MustParse("300m")),
		"cleanup must not raise the baseline, got %s", after.Spec.Resources.Requests.Cpu().String())
	assert.Equal(t, "200m", after.Annotations[resize.AnnotationEnvelopeBaselineCPURequest])
	var patched corev1.Pod
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: stored.Name, Namespace: stored.Namespace}, &patched))
	assert.Equal(t, "200m", patched.Annotations[resize.AnnotationEnvelopeBaselineCPURequest])
	assert.Equal(t, "300m", patched.Annotations[resize.AnnotationEnvelopeLastCPURequest])
}

func envelopeSlackPod(t *testing.T, containerCPU string) *corev1.Pod {
	t.Helper()
	pod := newResizePod("app", containerCPU, "512Mi", "2", "2Gi")
	pod.Status.QOSClass = corev1.PodQOSBurstable
	pod.Spec.Resources = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("800m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("2"),
			corev1.ResourceMemory: resource.MustParse("2Gi"),
		},
	}
	resize.StampEnvelopeBaseline(pod, &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("200m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
	})
	resize.StampEnvelopeLastWritten(pod, pod.Spec.Resources)
	return pod
}

func envelopeShrinkReconciler(t *testing.T, pod *corev1.Pod) (*AttunePolicyReconciler, *attunev1alpha1.AttunePolicy, *kubefake.Clientset) {
	t.Helper()
	scheme := testScheme()
	policy := newTestPolicy("p", "default")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy, pod.DeepCopy()).Build()
	cs := kubefake.NewSimpleClientset(pod.DeepCopy())
	r := NewAttunePolicyReconciler()
	r.Client = c
	r.Scheme = scheme
	r.Clientset = cs
	return r, policy, cs
}
