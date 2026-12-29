//go:build e2e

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

package e2e_go

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
	"github.com/attune-io/attune/internal/cluster"
	"github.com/attune-io/attune/internal/resize"
)

func TestE2E_PodLevelEnvelope_DiscoverGated(t *testing.T) {
	t.Parallel()
	caps, err := cluster.Discover(ctx, clientset.Discovery(), clientset.CoreV1().Nodes())
	require.NoError(t, err)
	if !caps.InPlacePodLevelResources && !caps.PodLevelResourcesField {
		t.Skipf("skip: no pod-level resources (InPlacePodLevelResources=%v PodLevelResourcesField=%v GitVersion=%s)",
			caps.InPlacePodLevelResources, caps.PodLevelResourcesField, caps.GitVersion)
	}

	ns := uniqueNS("envelope")
	createNamespace(t, ns)
	createDeploymentWithEnvelope(t, "env-app", ns, "100m", "256Mi", "100m", "256Mi")
	waitForDeploymentReady(t, "env-app", ns, deployReadyTimeout)
	waitForCadvisorMetrics(t, ns)

	deployName := "env-app"
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "env-policy", Namespace: ns},
		Spec: attunev1alpha1.AttunePolicySpec{
			TargetRef: attunev1alpha1.TargetRef{Kind: "Deployment", Name: &deployName},
			MetricsSource: attunev1alpha1.MetricsSource{
				Prometheus:        &attunev1alpha1.PrometheusConfig{Address: promAddr},
				MinimumDataPoints: int32Ptr(1),
				HistoryWindow:     &metav1.Duration{Duration: time.Hour},
				QueryStep:         &metav1.Duration{Duration: 30 * time.Second},
				RateWindow:        &metav1.Duration{Duration: 5 * time.Minute},
			},
			CPU: attunev1alpha1.ResourceConfig{
				Percentile:       95,
				Overhead:         "20",
				MinAllowed:       quantityPtr("200m"),
				MaxAllowed:       quantityPtr("400m"),
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:       99,
				Overhead:         "30",
				AllowDecrease:    boolPtr(false),
				MinAllowed:       quantityPtr("256Mi"),
				MaxAllowed:       quantityPtr("256Mi"),
				MaxChangePercent: int32Ptr(100),
			},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type:       attunev1alpha1.UpdateTypeAuto,
				Cooldown:   &metav1.Duration{Duration: time.Minute},
				AutoRevert: boolPtr(true),
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, policy))

	startCPU := resource.MustParse("100m")
	if !livePodHasEnvelope(t, "env-app", ns) {
		t.Skipf("skip: OpenAPI reports PodSpec.resources but live pods have no envelope (InPlacePodLevelResources=%v PodLevelResourcesField=%v GitVersion=%s)",
			caps.InPlacePodLevelResources, caps.PodLevelResourcesField, caps.GitVersion)
	}
	if caps.InPlacePodLevelResources {
		waitForEnvelopeCPUIncrease(t, "env-policy", ns, "env-app", startCPU, 4*time.Minute)
		return
	}

	waitForEnvelopeSkip(t, "env-policy", ns, "env-app", startCPU, 4*time.Minute)
}

func TestE2E_PodLevelEnvelope_ShrinksSlack(t *testing.T) {
	t.Parallel()
	caps, err := cluster.Discover(ctx, clientset.Discovery(), clientset.CoreV1().Nodes())
	require.NoError(t, err)
	if !caps.InPlacePodLevelResources && !caps.PodLevelResourcesField {
		t.Skipf("skip: no pod-level resources (InPlacePodLevelResources=%v PodLevelResourcesField=%v GitVersion=%s)",
			caps.InPlacePodLevelResources, caps.PodLevelResourcesField, caps.GitVersion)
	}

	const (
		appName    = "env-slack"
		policyName = "env-slack-policy"
		cpuReq     = "100m"
		memReq     = "128Mi"
		podCPU     = "200m"
		podMem     = "256Mi"
	)
	ns := uniqueNS("envslack")
	createNamespace(t, ns)
	createDeploymentWithEnvelope(t, appName, ns, cpuReq, memReq, podCPU, podMem)
	waitForDeploymentReady(t, appName, ns, deployReadyTimeout)
	waitForCadvisorMetrics(t, ns)

	if !livePodHasEnvelope(t, appName, ns) {
		t.Skipf("skip: OpenAPI reports PodSpec.resources but live pods have no envelope (InPlacePodLevelResources=%v PodLevelResourcesField=%v GitVersion=%s)",
			caps.InPlacePodLevelResources, caps.PodLevelResourcesField, caps.GitVersion)
	}
	if !caps.InPlacePodLevelResources {
		t.Skipf("skip: envelope shrink needs in-place pod-level resize (PodLevelResourcesField=%v GitVersion=%s)",
			caps.PodLevelResourcesField, caps.GitVersion)
	}

	pod := runningAppPod(t, appName, ns)
	startCPU := resource.MustParse(cpuReq)
	startMem := resource.MustParse(memReq)
	cpu, mem, ok := appRequests(pod)
	require.True(t, ok, "pod %s has no app container", pod.Name)
	require.Equal(t, 0, cpu.Cmp(startCPU), "container cpu %s", cpu.String())
	require.Equal(t, 0, mem.Cmp(startMem), "container memory %s", mem.String())
	require.NotNil(t, pod.Spec.Resources)
	require.Positive(t, pod.Spec.Resources.Requests.Cpu().Cmp(startCPU),
		"envelope cpu %s is not above the container", pod.Spec.Resources.Requests.Cpu())
	require.Positive(t, pod.Spec.Resources.Requests.Memory().Cmp(startMem),
		"envelope memory %s is not above the container", pod.Spec.Resources.Requests.Memory())

	// Last-written matches the live envelope so a larger request is not
	// treated as someone else's raise (that path lifts the baseline and
	// does not shrink). The floor is the container request.
	marked := &corev1.Pod{}
	resize.StampEnvelopeBaseline(marked, &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    startCPU.DeepCopy(),
			corev1.ResourceMemory: startMem.DeepCopy(),
		},
	})
	resize.StampEnvelopeLastWritten(marked, pod.Spec.Resources)
	raw, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"annotations": marked.Annotations},
	})
	require.NoError(t, err)
	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		_, patchErr := clientset.CoreV1().Pods(ns).Patch(ctx, pod.Name, types.MergePatchType, raw, metav1.PatchOptions{})
		return patchErr
	}))

	live, err := clientset.CoreV1().Pods(ns).Get(ctx, pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	baseline, err := resize.ParseEnvelopeBaseline(live.Annotations)
	require.NoError(t, err)
	require.NotNil(t, baseline)
	// Unset ControlledValues is RequestsOnly, which shrinkOneEnvelope passes.
	want := resize.ShrinkEnvelope(live, baseline, true, true)
	require.NotNil(t, want, "pod %s envelope has no shrinkable slack", live.Name)
	require.NotNil(t, want.Requests)

	deployName := appName
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: policyName, Namespace: ns},
		Spec: attunev1alpha1.AttunePolicySpec{
			TargetRef: attunev1alpha1.TargetRef{Kind: "Deployment", Name: &deployName},
			MetricsSource: attunev1alpha1.MetricsSource{
				Prometheus:        &attunev1alpha1.PrometheusConfig{Address: promAddr},
				MinimumDataPoints: int32Ptr(1),
				HistoryWindow:     &metav1.Duration{Duration: time.Hour},
				QueryStep:         &metav1.Duration{Duration: 30 * time.Second},
				RateWindow:        &metav1.Duration{Duration: 5 * time.Minute},
			},
			CPU: attunev1alpha1.ResourceConfig{
				Percentile:       95,
				Overhead:         "20",
				MinAllowed:       quantityPtr(cpuReq),
				MaxAllowed:       quantityPtr(cpuReq),
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:       99,
				Overhead:         "30",
				AllowDecrease:    boolPtr(false),
				MinAllowed:       quantityPtr(memReq),
				MaxAllowed:       quantityPtr(memReq),
				MaxChangePercent: int32Ptr(100),
			},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type:       attunev1alpha1.UpdateTypeAuto,
				Cooldown:   &metav1.Duration{Duration: time.Minute},
				AutoRevert: boolPtr(true),
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, policy))

	// shrinkOneEnvelope does not write while ResizeApplyOutstanding is set.
	// The reconcile caps that follow-up at one minute.
	waitForEnvelopeShrink(t, policyName, ns, appName, live.Name, startCPU, startMem, want, time.Minute+2*time.Minute)
}

func runningAppPod(t *testing.T, app, namespace string) *corev1.Pod {
	t.Helper()
	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app=" + app,
	})
	require.NoError(t, err)
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil {
			continue
		}
		return pod.DeepCopy()
	}
	t.Fatalf("no running pod app=%s namespace=%s (n=%d)", app, namespace, len(pods.Items))
	return nil
}

func appRequests(pod *corev1.Pod) (cpu, mem resource.Quantity, ok bool) {
	if pod == nil {
		return resource.Quantity{}, resource.Quantity{}, false
	}
	for i := range pod.Spec.Containers {
		c := &pod.Spec.Containers[i]
		if c.Name != "app" {
			continue
		}
		return c.Resources.Requests.Cpu().DeepCopy(), c.Resources.Requests.Memory().DeepCopy(), true
	}
	return resource.Quantity{}, resource.Quantity{}, false
}

func livePodHasEnvelope(t *testing.T, app, namespace string) bool {
	t.Helper()
	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app=" + app,
	})
	if err != nil || len(pods.Items) == 0 {
		t.Logf("livePodHasEnvelope: list err=%v n=%d", err, len(pods.Items))
		return false
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil {
			continue
		}
		if pod.Spec.Resources != nil && !pod.Spec.Resources.Requests.Cpu().IsZero() {
			t.Logf("live envelope on %s cpu=%s", pod.Name, pod.Spec.Resources.Requests.Cpu().String())
			return true
		}
		t.Logf("pod %s phase=%s spec.resources=<nil>", pod.Name, pod.Status.Phase)
	}
	return false
}

func createDeploymentWithEnvelope(t *testing.T, name, namespace, cpuReq, memReq, podCPU, podMem string) *appsv1.Deployment {
	t.Helper()
	cpu := resource.MustParse(cpuReq)
	mem := resource.MustParse(memReq)
	envCPU := resource.MustParse(podCPU)
	envMem := resource.MustParse(podMem)
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{"app": name},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": name},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": name},
				},
				Spec: corev1.PodSpec{
					Resources: &corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    envCPU,
							corev1.ResourceMemory: envMem,
						},
					},
					Containers: []corev1.Container{
						{
							Name:  "app",
							Image: "registry.k8s.io/pause:3.9",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    cpu,
									corev1.ResourceMemory: mem,
								},
							},
						},
					},
				},
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, deploy))
	return deploy
}

func waitForEnvelopeCPUIncrease(t *testing.T, policyName, namespace, app string, startCPU resource.Quantity, timeout time.Duration) {
	t.Helper()
	lastTouch := time.Now()
	lastDiag := time.Time{}
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		if time.Since(lastTouch) > 45*time.Second {
			touchPolicySpec(t, policyName, namespace)
			lastTouch = time.Now()
		}
		pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
			LabelSelector: "app=" + app,
		})
		if err != nil {
			return false, nil
		}
		for i := range pods.Items {
			pod := &pods.Items[i]
			if pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil {
				continue
			}
			if pod.Spec.Resources == nil {
				continue
			}
			envCPU := pod.Spec.Resources.Requests.Cpu()
			if envCPU == nil || envCPU.Cmp(startCPU) <= 0 {
				continue
			}
			for _, c := range pod.Spec.Containers {
				if c.Name != "app" {
					continue
				}
				cpu := c.Resources.Requests.Cpu()
				if cpu != nil && cpu.Cmp(startCPU) > 0 {
					t.Logf("pod %s container cpu=%s envelope cpu=%s (from %s)",
						pod.Name, cpu.String(), envCPU.String(), startCPU.String())
					return true, nil
				}
			}
		}
		if time.Since(lastDiag) > 30*time.Second {
			lastDiag = time.Now()
			logPolicyExplanationState(t, policyName, namespace)
			for i := range pods.Items {
				p := &pods.Items[i]
				env := "<nil>"
				if p.Spec.Resources != nil {
					env = p.Spec.Resources.Requests.Cpu().String()
				}
				for _, c := range p.Spec.Containers {
					if c.Name != "app" {
						continue
					}
					t.Logf("  pod %s phase=%s cpu=%s envelope=%s",
						p.Name, p.Status.Phase, c.Resources.Requests.Cpu().String(), env)
				}
			}
		}
		return false, nil
	}), "expected container increase and raised spec.resources in the same resize")
}

func waitForEnvelopeSkip(t *testing.T, policyName, namespace, app string, startCPU resource.Quantity, timeout time.Duration) {
	t.Helper()
	lastTouch := time.Now()
	lastDiag := time.Time{}
	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		if time.Since(lastTouch) > 45*time.Second {
			touchPolicySpec(t, policyName, namespace)
			lastTouch = time.Now()
		}
		var policy attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: policyName, Namespace: namespace}, &policy); err != nil {
			return false, nil
		}
		for _, h := range policy.Status.ResizeHistory {
			if h.Reason == resize.ReasonEnvelopeConstraint {
				return true, nil
			}
		}
		if time.Since(lastDiag) > 30*time.Second {
			lastDiag = time.Now()
			logPolicyExplanationState(t, policyName, namespace)
			for _, h := range policy.Status.ResizeHistory {
				t.Logf("  history workload=%s container=%s reason=%s result=%s",
					h.Workload, h.Container, h.Reason, h.Result)
			}
		}
		return false, nil
	})
	if err != nil {
		logPolicyExplanationState(t, policyName, namespace)
		var policy attunev1alpha1.AttunePolicy
		if getErr := k8sClient.Get(ctx, types.NamespacedName{Name: policyName, Namespace: namespace}, &policy); getErr == nil {
			for _, h := range policy.Status.ResizeHistory {
				t.Logf("  history workload=%s container=%s reason=%s result=%s",
					h.Workload, h.Container, h.Reason, h.Result)
			}
		}
	}
	require.NoError(t, err, "expected history reason envelope_constraint")

	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app=" + app,
	})
	require.NoError(t, err)
	require.NotEmpty(t, pods.Items)
	for _, c := range pods.Items[0].Spec.Containers {
		if c.Name != "app" {
			continue
		}
		cpu := c.Resources.Requests.Cpu()
		require.NotNil(t, cpu)
		assert.False(t, cpu.Cmp(startCPU) > 0,
			"in-place off must skip an increase past the envelope, got %s", cpu.String())
	}
}

func waitForEnvelopeShrink(t *testing.T, policyName, namespace, app, podName string, startCPU, startMem resource.Quantity, want *corev1.ResourceRequirements, timeout time.Duration) {
	t.Helper()
	require.NotNil(t, want)
	require.NotNil(t, want.Requests)
	wantCPU := want.Requests.Cpu().DeepCopy()
	wantMem := want.Requests.Memory().DeepCopy()
	lastTouch := time.Now()
	lastDiag := time.Time{}
	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		if time.Since(lastTouch) > 45*time.Second {
			touchPolicySpec(t, policyName, namespace)
			lastTouch = time.Now()
		}
		pods, listErr := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
			LabelSelector: "app=" + app,
		})
		if listErr != nil {
			return false, nil
		}
		var pod *corev1.Pod
		for i := range pods.Items {
			if pods.Items[i].Name == podName {
				pod = &pods.Items[i]
				break
			}
		}
		if pod != nil {
			cpu, mem, ok := appRequests(pod)
			if !ok || cpu.Cmp(startCPU) != 0 || mem.Cmp(startMem) != 0 {
				gotCPU, gotMem := "<missing>", "<missing>"
				if ok {
					gotCPU, gotMem = cpu.String(), mem.String()
				}
				return false, fmt.Errorf("pod %s phase=%s app container requests are cpu=%s mem=%s, start cpu=%s mem=%s",
					pod.Name, pod.Status.Phase, gotCPU, gotMem, startCPU.String(), startMem.String())
			}
			if pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp == nil && pod.Spec.Resources != nil {
				envCPU := pod.Spec.Resources.Requests.Cpu()
				envMem := pod.Spec.Resources.Requests.Memory()
				if envCPU.Cmp(wantCPU) == 0 && envMem.Cmp(wantMem) == 0 {
					t.Logf("pod %s container cpu=%s mem=%s envelope cpu=%s mem=%s",
						pod.Name, cpu.String(), mem.String(), envCPU.String(), envMem.String())
					return true, nil
				}
			}
		}
		if time.Since(lastDiag) > 30*time.Second {
			lastDiag = time.Now()
			t.Logf("expected envelope cpu=%s mem=%s", wantCPU.String(), wantMem.String())
			logPolicyExplanationState(t, policyName, namespace)
			logEnvelopePods(t, pods)
		}
		return false, nil
	})
	if err != nil {
		t.Logf("expected envelope cpu=%s mem=%s", wantCPU.String(), wantMem.String())
		logPolicyExplanationState(t, policyName, namespace)
		if pods, listErr := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
			LabelSelector: "app=" + app,
		}); listErr != nil {
			t.Logf("list pods: %v", listErr)
		} else {
			logEnvelopePods(t, pods)
		}
	}
	require.NoError(t, err, "envelope requests did not shrink to cpu=%s mem=%s", wantCPU.String(), wantMem.String())
}

func logEnvelopePods(t *testing.T, pods *corev1.PodList) {
	t.Helper()
	if pods == nil {
		t.Logf("logEnvelopePods: nil list")
		return
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		envCPU, envMem := "<nil>", "<nil>"
		if pod.Spec.Resources != nil {
			envCPU = pod.Spec.Resources.Requests.Cpu().String()
			envMem = pod.Spec.Resources.Requests.Memory().String()
		}
		for _, c := range pod.Spec.Containers {
			if c.Name != "app" {
				continue
			}
			t.Logf("  pod %s phase=%s container cpu=%s mem=%s envelope cpu=%s mem=%s",
				pod.Name, pod.Status.Phase,
				c.Resources.Requests.Cpu().String(), c.Resources.Requests.Memory().String(),
				envCPU, envMem)
		}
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
			t.Logf("  %s=%q", key, pod.Annotations[key])
		}
	}
}
