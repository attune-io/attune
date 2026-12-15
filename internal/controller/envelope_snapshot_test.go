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
	kubefake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/attune-io/attune/internal/cluster"
	"github.com/attune-io/attune/internal/resize"
)

func TestResizeTrackingMergePatch_NullsClearedEnvelopeKeys(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
		resize.AnnotationOriginalPodResources:  "true",
		resize.AnnotationOriginalPodCPURequest: "500m",
	}}}
	raw, err := resizeTrackingMergePatch(map[string]string{
		resize.AnnotationOriginalPodCPULimit: "2",
	}, nil, pod, []string{resize.AnnotationOriginalPodCPULimit})
	require.NoError(t, err)
	body := string(raw)
	assert.Contains(t, body, `"attune.io/original-pod-cpu-limit":null`)
	assert.Contains(t, body, `"attune.io/original-pod-resources":"true"`)
}

func TestPatchOriginalPodEnvelope_OpenWindowIsNotOwned(t *testing.T) {
	cpu := resource.MustParse("500m")
	raised := resource.MustParse("900m")
	live := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "app",
			Namespace: "default",
			Annotations: map[string]string{
				annotationResizedAt:                    "2026-01-01T00:00:00Z",
				resize.AnnotationOriginalPodResources:  "true",
				resize.AnnotationOriginalPodCPURequest: "500m",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app"}},
			Resources: &corev1.ResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceCPU: cpu,
			}},
		},
	}
	pre := live.DeepCopy()
	pre.Spec.Resources.Requests[corev1.ResourceCPU] = raised

	patched := 0
	c := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(live).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			patched++
			return nil
		},
	}).Build()
	r := NewAttunePolicyReconciler()
	r.Client = c
	r.Clientset = kubefake.NewSimpleClientset(live)
	r.Capabilities = &cluster.Capabilities{InPlacePodLevelResources: true}

	owns := r.patchOriginalPodEnvelope(context.Background(), pre)
	assert.False(t, owns, "an open window already has the snapshot; this persist must not claim it")
	assert.Equal(t, 0, patched)

	closed := live.DeepCopy()
	delete(closed.Annotations, annotationResizedAt)
	delete(closed.Annotations, resize.AnnotationOriginalPodResources)
	delete(closed.Annotations, resize.AnnotationOriginalPodCPURequest)
	r.Clientset = kubefake.NewSimpleClientset(closed)
	owns = r.patchOriginalPodEnvelope(context.Background(), pre)
	assert.True(t, owns, "a failed first persist owns the snapshot it just wrote")
	assert.Equal(t, 1, patched)
}
