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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestShrinkEnvelope(t *testing.T) {
	t.Parallel()
	cpu := func(s string) resource.Quantity { return resource.MustParse(s) }
	mem := func(s string) resource.Quantity { return resource.MustParse(s) }
	env := func(cpuReq, memReq, cpuLim, memLim string) *corev1.ResourceRequirements {
		out := &corev1.ResourceRequirements{Requests: corev1.ResourceList{}}
		if cpuReq != "" {
			out.Requests[corev1.ResourceCPU] = cpu(cpuReq)
		}
		if memReq != "" {
			out.Requests[corev1.ResourceMemory] = mem(memReq)
		}
		if cpuLim != "" || memLim != "" {
			out.Limits = corev1.ResourceList{}
			if cpuLim != "" {
				out.Limits[corev1.ResourceCPU] = cpu(cpuLim)
			}
			if memLim != "" {
				out.Limits[corev1.ResourceMemory] = mem(memLim)
			}
		}
		return out
	}
	pod := func(rr *corev1.ResourceRequirements, containerCPU string, qos corev1.PodQOSClass) *corev1.Pod {
		p := &corev1.Pod{
			Spec: corev1.PodSpec{
				Resources: rr,
				Containers: []corev1.Container{{
					Name: "app",
					Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceCPU:    cpu(containerCPU),
						corev1.ResourceMemory: mem("64Mi"),
					}},
				}},
			},
			Status: corev1.PodStatus{QOSClass: qos},
		}
		return p
	}

	t.Run("nil envelope", func(t *testing.T) {
		t.Parallel()
		assert.Nil(t, ShrinkEnvelope(&corev1.Pod{}, env("200m", "64Mi", "", ""), false, false))
	})

	t.Run("slack above baseline shrinks to baseline", func(t *testing.T) {
		t.Parallel()
		got := ShrinkEnvelope(pod(env("800m", "512Mi", "1", "1Gi"), "100m", corev1.PodQOSBurstable), env("200m", "128Mi", "", ""), true, true)
		require.NotNil(t, got)
		assert.True(t, got.Requests.Cpu().Equal(cpu("200m")))
		assert.True(t, got.Limits.Cpu().Equal(cpu("1")))
	})

	t.Run("slack above sum but under baseline does not shrink", func(t *testing.T) {
		t.Parallel()
		got := ShrinkEnvelope(pod(env("300m", "128Mi", "1", "1Gi"), "100m", corev1.PodQOSBurstable), env("400m", "256Mi", "", ""), true, true)
		assert.Nil(t, got)
	})

	t.Run("sum above baseline does not shrink under the sum", func(t *testing.T) {
		t.Parallel()
		p := pod(env("800m", "512Mi", "1", "1Gi"), "300m", corev1.PodQOSBurstable)
		got := ShrinkEnvelope(p, env("200m", "64Mi", "", ""), true, true)
		require.NotNil(t, got)
		assert.True(t, got.Requests.Cpu().Equal(cpu("300m")))
	})

	t.Run("burstable requests only does not change limits", func(t *testing.T) {
		t.Parallel()
		got := ShrinkEnvelope(pod(env("800m", "512Mi", "1", "1Gi"), "100m", corev1.PodQOSBurstable), env("200m", "128Mi", "500m", "256Mi"), true, true)
		require.NotNil(t, got)
		assert.True(t, got.Requests.Cpu().Equal(cpu("200m")))
		assert.True(t, got.Limits.Cpu().Equal(cpu("1")))
		assert.True(t, got.Limits.Memory().Equal(mem("1Gi")))
	})

	t.Run("guaranteed lowers request and limit together", func(t *testing.T) {
		t.Parallel()
		p := pod(env("800m", "512Mi", "800m", "512Mi"), "100m", corev1.PodQOSGuaranteed)
		p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
			corev1.ResourceCPU:    cpu("100m"),
			corev1.ResourceMemory: mem("64Mi"),
		}
		got := ShrinkEnvelope(p, env("200m", "128Mi", "200m", "128Mi"), false, false)
		require.NotNil(t, got)
		assert.True(t, got.Requests.Cpu().Equal(cpu("200m")))
		assert.True(t, got.Limits.Cpu().Equal(cpu("200m")))
		assert.True(t, got.Requests.Memory().Equal(mem("128Mi")))
		assert.True(t, got.Limits.Memory().Equal(mem("128Mi")))
		assert.Equal(t, requirementsQOS(*p.Spec.Resources), requirementsQOS(*got))
	})

	t.Run("missing baseline does not shrink", func(t *testing.T) {
		t.Parallel()
		assert.Nil(t, ShrinkEnvelope(pod(env("800m", "512Mi", "1", "1Gi"), "100m", corev1.PodQOSBurstable), nil, true, true))
	})

	t.Run("hugepages are copied", func(t *testing.T) {
		t.Parallel()
		rr := env("800m", "512Mi", "1", "1Gi")
		rr.Requests[corev1.ResourceHugePagesPrefix+"2Mi"] = mem("2Mi")
		got := ShrinkEnvelope(pod(rr, "100m", corev1.PodQOSBurstable), env("200m", "128Mi", "", ""), true, true)
		require.NotNil(t, got)
		assert.True(t, got.Requests[corev1.ResourceHugePagesPrefix+"2Mi"].Equal(mem("2Mi")))
	})

	t.Run("does not shrink under a container limit", func(t *testing.T) {
		t.Parallel()
		p := pod(env("800m", "512Mi", "800m", "512Mi"), "100m", corev1.PodQOSGuaranteed)
		p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
			corev1.ResourceCPU:    cpu("400m"),
			corev1.ResourceMemory: mem("64Mi"),
		}
		got := ShrinkEnvelope(p, env("200m", "128Mi", "200m", "128Mi"), false, false)
		require.NotNil(t, got)
		assert.True(t, got.Requests.Cpu().Equal(cpu("400m")), "cpu limit 400m is the floor, got %s", got.Requests.Cpu().String())
	})

	t.Run("guaranteed does not rise to the baseline limit", func(t *testing.T) {
		t.Parallel()
		p := pod(env("800m", "512Mi", "800m", "512Mi"), "250m", corev1.PodQOSGuaranteed)
		p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
			corev1.ResourceCPU:    cpu("100m"),
			corev1.ResourceMemory: mem("64Mi"),
		}
		got := ShrinkEnvelope(p, env("200m", "128Mi", "500m", "256Mi"), false, false)
		require.NotNil(t, got)
		assert.True(t, got.Requests.Cpu().Equal(cpu("250m")), "got %s", got.Requests.Cpu().String())
		assert.True(t, got.Limits.Cpu().Equal(cpu("250m")), "got %s", got.Limits.Cpu().String())
	})

	t.Run("requests only skips a floor above the current limit", func(t *testing.T) {
		t.Parallel()
		got := ShrinkEnvelope(pod(env("800m", "512Mi", "150m", "1Gi"), "100m", corev1.PodQOSBurstable), env("200m", "128Mi", "", ""), true, true)
		require.NotNil(t, got)
		assert.True(t, got.Requests.Cpu().Equal(cpu("800m")), "got %s", got.Requests.Cpu().String())
		assert.True(t, got.Limits.Cpu().Equal(cpu("150m")), "got %s", got.Limits.Cpu().String())
		assert.True(t, got.Requests.Memory().Equal(mem("128Mi")))
	})

	t.Run("burstable requests and limits lowers the limit", func(t *testing.T) {
		t.Parallel()
		got := ShrinkEnvelope(pod(env("800m", "512Mi", "1", "1Gi"), "100m", corev1.PodQOSBurstable), env("200m", "512Mi", "300m", "1Gi"), false, false)
		require.NotNil(t, got)
		assert.True(t, got.Requests.Cpu().Equal(cpu("200m")), "got %s", got.Requests.Cpu().String())
		assert.True(t, got.Limits.Cpu().Equal(cpu("300m")), "got %s", got.Limits.Cpu().String())
		assert.True(t, got.Requests.Memory().Equal(mem("512Mi")))
		assert.True(t, got.Limits.Memory().Equal(mem("1Gi")))
	})

	t.Run("guaranteed does not invent a missing limit", func(t *testing.T) {
		t.Parallel()
		p := pod(env("800m", "512Mi", "", "512Mi"), "100m", corev1.PodQOSGuaranteed)
		p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
			corev1.ResourceMemory: mem("64Mi"),
		}
		got := ShrinkEnvelope(p, env("200m", "128Mi", "", "128Mi"), false, false)
		require.NotNil(t, got)
		_, hasCPULim := got.Limits[corev1.ResourceCPU]
		assert.False(t, hasCPULim)
		assert.True(t, got.Requests.Cpu().Equal(cpu("800m")))
		assert.True(t, got.Requests.Memory().Equal(mem("128Mi")))
		assert.True(t, got.Limits.Memory().Equal(mem("128Mi")))
	})

	t.Run("nil when the result would change qos", func(t *testing.T) {
		t.Parallel()
		got := ShrinkEnvelope(pod(env("200m", "512Mi", "200m", "1Gi"), "100m", corev1.PodQOSBurstable), env("200m", "128Mi", "200m", "128Mi"), false, false)
		assert.Nil(t, got)
	})
}
