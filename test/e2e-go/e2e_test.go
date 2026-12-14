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

// Package e2e_go provides Go-based E2E tests for attune.
// Tests run against a real k3d/Kind cluster with the operator and
// Prometheus deployed. Build tag: e2e.
package e2e_go

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crlog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
	"github.com/attune-io/attune/internal/resize"
)

const (
	defaultStressNGImage = "ghcr.io/alexei-led/stress-ng:0.20.01"
	cpuBurnImage         = "docker.io/library/busybox:1.37"
	// Parallel Go E2E shares one k3d node. 60s is too short when
	// many pause pods schedule at once (AutoMode flake: not Ready
	// in 1m). Poll still returns as soon as ReadyReplicas match.
	deployReadyTimeout = 2 * time.Minute
)

var (
	k8sClient     client.Client
	clientset     *kubernetes.Clientset
	restConfig    *rest.Config
	ctx           context.Context
	cancel        context.CancelFunc
	promAddr      = "http://prometheus-server.monitoring:80"
	stressNGImage string
)

// e2eSuiteDeadline bounds every client call in this package. It must
// outlive go test -timeout (30m in PR CI, 45m on nightly K8s 1.32).
// A shorter deadline cancels every later test at once.
const e2eSuiteDeadline = 50 * time.Minute

func TestMain(m *testing.M) {
	crlog.SetLogger(zap.New(zap.WriteTo(io.Discard)))
	ctx, cancel = context.WithTimeout(context.Background(), e2eSuiteDeadline)

	stressNGImage = os.Getenv("STRESS_NG_IMAGE")
	if stressNGImage == "" {
		stressNGImage = defaultStressNGImage
	}

	kubeconfig := os.Getenv("KUBECONFIG")
	if kubeconfig == "" {
		home, _ := os.UserHomeDir()
		kubeconfig = home + "/.kube/config"
	}

	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		panic("failed to build kubeconfig: " + err.Error())
	}
	restConfig = cfg

	err = attunev1alpha1.AddToScheme(scheme.Scheme)
	if err != nil {
		panic("failed to add scheme: " + err.Error())
	}

	// QPS and Burst stay zero. client-go then uses DefaultQPS (5) and
	// DefaultBurst (10), one limiter per REST client. Raising them does
	// not fix a poll whose deadline instant has already passed: reserveN
	// refuses a non-positive waitLimit even when a token is available.
	// An empty bucket is the other trigger. A higher QPS only shortens
	// that gap. Hold reads use holdReadContext so they are not bound by
	// the poll deadline.
	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		panic("failed to create client: " + err.Error())
	}

	clientset, err = kubernetes.NewForConfig(cfg)
	if err != nil {
		panic("failed to create clientset: " + err.Error())
	}

	code := m.Run()
	cancel()
	os.Exit(code)
}

// ---------- Helpers ----------

func int32Ptr(i int32) *int32 { return &i }
func boolPtr(b bool) *bool    { return &b }

func quantityPtr(s string) *resource.Quantity {
	q := resource.MustParse(s)
	return &q
}

func uniqueNS(base string) string {
	return fmt.Sprintf("e2e-go-%s-%d", base, time.Now().UnixNano()%100000)
}

func createNamespace(t *testing.T, name string) {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	require.NoError(t, k8sClient.Create(ctx, ns))
	t.Cleanup(func() {
		_ = k8sClient.Delete(context.Background(), ns)
	})
}

func createDeployment(t *testing.T, name, namespace string, cpuReq, memReq string, replicas int32) *appsv1.Deployment {
	t.Helper()
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{"app": name},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(replicas),
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": name},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": name},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "app",
							Image: "registry.k8s.io/pause:3.9",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse(cpuReq),
									corev1.ResourceMemory: resource.MustParse(memReq),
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

func createPolicy(t *testing.T, name, namespace, deployName string, mode attunev1alpha1.UpdateType) *attunev1alpha1.AttunePolicy {
	t.Helper()
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: attunev1alpha1.AttunePolicySpec{
			TargetRef: attunev1alpha1.TargetRef{
				Kind: "Deployment",
				Name: &deployName,
			},
			MetricsSource: attunev1alpha1.MetricsSource{
				Prometheus: &attunev1alpha1.PrometheusConfig{
					Address: promAddr,
				},
				MinimumDataPoints: int32Ptr(1),
				HistoryWindow:     &metav1.Duration{Duration: time.Hour},
				QueryStep:         &metav1.Duration{Duration: 30 * time.Second},
				RateWindow:        &metav1.Duration{Duration: 5 * time.Minute},
			},
			CPU: attunev1alpha1.ResourceConfig{
				Percentile:       95,
				Overhead:         "20",
				MinAllowed:       quantityPtr("50m"),
				MaxAllowed:       quantityPtr("4000m"),
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:       99,
				Overhead:         "30",
				AllowDecrease:    boolPtr(true),
				MinAllowed:       quantityPtr("64Mi"),
				MaxAllowed:       quantityPtr("8Gi"),
				MaxChangePercent: int32Ptr(100),
			},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type:       mode,
				Cooldown:   &metav1.Duration{Duration: time.Minute},
				AutoRevert: boolPtr(true),
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, policy))
	return policy
}

func waitForDeploymentReady(t *testing.T, name, namespace string, timeout time.Duration) {
	t.Helper()
	start := time.Now()
	lastDiag := time.Time{}
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		deploy, getErr := clientset.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
		if getErr != nil {
			return false, nil
		}
		if deploy.Spec.Replicas != nil && deploy.Status.ReadyReplicas == *deploy.Spec.Replicas {
			return true, nil
		}
		if elapsed := time.Since(start); elapsed > 30*time.Second && time.Since(lastDiag) > 30*time.Second {
			lastDiag = time.Now()
			logDeploymentReadyState(t, name, namespace, elapsed)
		}
		return false, nil
	})
	if err != nil {
		logDeploymentReadyState(t, name, namespace, time.Since(start))
	}
	require.NoError(t, err, "deployment %s/%s did not become ready within %s", namespace, name, timeout)
}

func logDeploymentReadyState(t *testing.T, name, namespace string, elapsed time.Duration) {
	t.Helper()
	deploy, err := clientset.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Logf("waitForDeploymentReady(%s/%s): get deploy after %s: %v", namespace, name, elapsed.Round(time.Second), err)
		return
	}
	want := int32(0)
	if deploy.Spec.Replicas != nil {
		want = *deploy.Spec.Replicas
	}
	t.Logf("waitForDeploymentReady(%s/%s): ready=%d/%d available=%d after %s",
		namespace, name, deploy.Status.ReadyReplicas, want, deploy.Status.AvailableReplicas, elapsed.Round(time.Second))

	sel := metav1.FormatLabelSelector(deploy.Spec.Selector)
	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: sel})
	if err != nil {
		t.Logf("waitForDeploymentReady(%s/%s): list pods: %v", namespace, name, err)
		return
	}
	if len(pods.Items) == 0 {
		t.Logf("waitForDeploymentReady(%s/%s): no matching pods (selector=%s)", namespace, name, sel)
	}
	for _, pod := range pods.Items {
		t.Logf("waitForDeploymentReady(%s/%s): pod=%s phase=%s restarts=%d",
			namespace, name, pod.Name, pod.Status.Phase, podRestartCount(pod))
		for _, cond := range pod.Status.Conditions {
			if cond.Status != corev1.ConditionTrue {
				t.Logf("  condition %s=%s reason=%s msg=%s", cond.Type, cond.Status, cond.Reason, cond.Message)
			}
		}
		for _, cs := range pod.Status.ContainerStatuses {
			switch {
			case cs.State.Waiting != nil:
				t.Logf("  container %s: Waiting reason=%s msg=%s", cs.Name, cs.State.Waiting.Reason, cs.State.Waiting.Message)
			case cs.State.Terminated != nil:
				t.Logf("  container %s: Terminated reason=%s exit=%d", cs.Name, cs.State.Terminated.Reason, cs.State.Terminated.ExitCode)
			case cs.State.Running != nil:
				t.Logf("  container %s: Running", cs.Name)
			}
		}
		evs, evErr := clientset.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{
			FieldSelector: fmt.Sprintf("involvedObject.name=%s,involvedObject.kind=Pod", pod.Name),
		})
		if evErr != nil {
			t.Logf("  list pod events: %v", evErr)
			continue
		}
		for i, ev := range evs.Items {
			if i >= 5 {
				break
			}
			t.Logf("  event %s/%s: %s", ev.Reason, ev.Type, ev.Message)
		}
	}
}

func podRestartCount(pod corev1.Pod) int32 {
	var total int32
	for _, cs := range pod.Status.ContainerStatuses {
		total += cs.RestartCount
	}
	return total
}

// waitForCadvisorMetrics polls in-cluster Prometheus until cAdvisor has at
// least one CPU series for ns. Creating the policy before that lands the
// first reconcile in InsufficientData and burns the 3m explanation wait
// under parallel Go E2E load. Same query as the Chainsaw warmup scripts.
// Missing metrics after 2m logs a warning and returns (do not fail here).
func waitForCadvisorMetrics(t *testing.T, ns string) {
	t.Helper()
	pods, err := clientset.CoreV1().Pods("monitoring").List(ctx, metav1.ListOptions{
		LabelSelector: "app.kubernetes.io/name=prometheus,app.kubernetes.io/component=server",
	})
	if err != nil || len(pods.Items) == 0 {
		t.Logf("waitForCadvisorMetrics(%s): no prometheus-server pod (%v); proceeding", ns, err)
		return
	}
	pod := pods.Items[0]
	container := "prometheus-server"
	if len(pod.Spec.Containers) > 0 {
		container = pod.Spec.Containers[0].Name
	}
	query := url.QueryEscape(fmt.Sprintf(`container_cpu_usage_seconds_total{namespace="%s",container!=""}`, ns))
	cmd := []string{"wget", "-qO-", "http://localhost:9090/api/v1/query?query=" + query}
	err = wait.PollUntilContextTimeout(ctx, 5*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		out, execErr := execPodCommand(ctx, pod.Namespace, pod.Name, container, cmd)
		if execErr != nil {
			t.Logf("waitForCadvisorMetrics(%s): exec: %v", ns, execErr)
			return false, nil
		}
		return strings.Contains(out, `"result":[{`), nil
	})
	if err != nil {
		t.Logf("WARNING: no cAdvisor metrics for %s after 2m, proceeding", ns)
		return
	}
	t.Logf("cAdvisor metrics available for namespace %s", ns)
}

func execPodCommand(ctx context.Context, namespace, pod, container string, command []string) (string, error) {
	req := clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Namespace(namespace).
		Name(pod).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: container,
			Command:   command,
			Stdout:    true,
			Stderr:    true,
		}, scheme.ParameterCodec)
	exec, err := remotecommand.NewSPDYExecutor(restConfig, "POST", req.URL())
	if err != nil {
		return "", err
	}
	var stdout, stderr bytes.Buffer
	if err := exec.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdout: &stdout,
		Stderr: &stderr,
	}); err != nil {
		return "", fmt.Errorf("%w: %s", err, stderr.String())
	}
	return stdout.String(), nil
}

func logPolicyExplanationState(t *testing.T, name, namespace string) {
	t.Helper()
	var p attunev1alpha1.AttunePolicy
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, &p); err != nil {
		t.Logf("logPolicyExplanationState(%s/%s): get: %v", namespace, name, err)
		return
	}
	reason := readyReason(p)
	t.Logf("logPolicyExplanationState(%s/%s): discovered=%d withRecs=%d recs=%d resized=%d ready=%s",
		namespace, name, p.Status.Workloads.Discovered, p.Status.Workloads.WithRecommendations,
		len(p.Status.Recommendations), p.Status.Workloads.Resized, reason)
	for _, c := range p.Status.Conditions {
		t.Logf("  condition %s=%s reason=%s msg=%s", c.Type, c.Status, c.Reason, c.Message)
	}
	for _, rec := range p.Status.Recommendations {
		for _, c := range rec.Containers {
			cpuAdj, memAdj := "", ""
			if c.Explanation != nil && c.Explanation.CPU != nil {
				cpuAdj = c.Explanation.CPU.FinalAdjustment
			}
			if c.Explanation != nil && c.Explanation.Memory != nil {
				memAdj = c.Explanation.Memory.FinalAdjustment
			}
			t.Logf("  container %s cpuRec=%s memRec=%s cpuAdj=%q memAdj=%q",
				c.Name, c.Recommended.CPURequest.String(), c.Recommended.MemoryRequest.String(), cpuAdj, memAdj)
		}
	}
}

func logOOMKillRevertState(t *testing.T, policyName, namespace, app string) {
	t.Helper()
	var p attunev1alpha1.AttunePolicy
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: policyName, Namespace: namespace}, &p); err != nil {
		t.Logf("logOOMKillRevertState(%s/%s): get policy: %v", namespace, policyName, err)
	} else {
		t.Logf("logOOMKillRevertState(%s/%s): last-resize-time=%q",
			namespace, policyName, p.Annotations["attune.io/last-resize-time"])
		for k, v := range p.Annotations {
			if strings.HasPrefix(k, "attune.io/last-resize-time.") {
				t.Logf("  annotation %s=%s", k, v)
			}
		}
		for i, h := range p.Status.ResizeHistory {
			t.Logf("  history[%d] workload=%s container=%s resource=%s result=%s reason=%s",
				i, h.Workload, h.Container, h.Resource, h.Result, h.Reason)
		}
	}
	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + app})
	if err != nil {
		t.Logf("logOOMKillRevertState(%s): list pods: %v", namespace, err)
		return
	}
	for _, pod := range pods.Items {
		t.Logf("  pod %s phase=%s resized-at=%s",
			pod.Name, pod.Status.Phase, pod.Annotations["attune.io/resized-at"])
		for _, c := range pod.Spec.Containers {
			if c.Name != "app" {
				continue
			}
			t.Logf("    requests cpu=%s mem=%s",
				c.Resources.Requests.Cpu(), c.Resources.Requests.Memory())
		}
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.Name != "app" {
				continue
			}
			t.Logf("    restarts=%d", cs.RestartCount)
			if term := cs.LastTerminationState.Terminated; term != nil {
				t.Logf("    lastTermination reason=%s finishedAt=%s",
					term.Reason, term.FinishedAt.UTC().Format(time.RFC3339))
			}
			if term := cs.State.Terminated; term != nil {
				t.Logf("    state.terminated reason=%s finishedAt=%s",
					term.Reason, term.FinishedAt.UTC().Format(time.RFC3339))
			}
		}
	}
}

func waitForPolicyDiscovered(t *testing.T, name, namespace string, timeout time.Duration) {
	t.Helper()
	start := time.Now()
	lastDiag := time.Time{}
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 3*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		var policy attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, &policy); err != nil {
			return false, nil
		}
		if policy.Status.Workloads.Discovered > 0 {
			return true, nil
		}
		if elapsed := time.Since(start); elapsed > 30*time.Second && time.Since(lastDiag) > 30*time.Second {
			lastDiag = time.Now()
			t.Logf("waitForPolicyDiscovered(%s/%s): discovered=%d after %s",
				namespace, name, policy.Status.Workloads.Discovered, elapsed.Round(time.Second))
			for _, c := range policy.Status.Conditions {
				t.Logf("  condition %s: status=%s reason=%s", c.Type, c.Status, c.Reason)
			}
		}
		return false, nil
	}), "policy %s/%s workloads.discovered still 0 after %s", namespace, name, timeout)
}

// waitForResize returns when Workloads.Resized > 0. That counter is
// per-workload: one successful container is enough. Tests that need
// every container to land must poll live requests
// (waitForNamedContainersCPUDecrease).
func waitForResize(t *testing.T, policyName, namespace string, timeout time.Duration) {
	t.Helper()
	start := time.Now()
	lastDiag := time.Time{}
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		var policy attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: policyName, Namespace: namespace}, &policy); err != nil {
			return false, nil
		}
		if policy.Status.Workloads.Resized > 0 {
			return true, nil
		}
		if elapsed := time.Since(start); elapsed > 30*time.Second && time.Since(lastDiag) > 30*time.Second {
			lastDiag = time.Now()
			w := policy.Status.Workloads
			t.Logf("waitForResize(%s/%s): discovered=%d recommendations=%d pending=%d resized=%d after %s",
				namespace, policyName, w.Discovered, w.WithRecommendations, w.Pending, w.Resized, elapsed.Round(time.Second))
			for _, c := range policy.Status.Conditions {
				t.Logf("  condition %s: status=%s reason=%s", c.Type, c.Status, c.Reason)
			}
			for _, rec := range policy.Status.Recommendations {
				for _, cr := range rec.Containers {
					t.Logf("  recommendation %s/%s: currentCPU=%s recCPU=%s currentMem=%s recMem=%s",
						rec.Workload, cr.Name,
						cr.Current.CPURequest.String(), cr.Recommended.CPURequest.String(),
						cr.Current.MemoryRequest.String(), cr.Recommended.MemoryRequest.String())
				}
			}
			for _, we := range policy.Status.WorkloadErrors {
				t.Logf("  workloadError %s: %s", we.Workload, we.Error)
			}
		}
		return false, nil
	}), "policy %s/%s workloads.resized still 0 after %s", namespace, policyName, timeout)
}

// countPodsWithCPURequest counts pods matching app whose container "app"
// still has the given CPU request (exact Quantity compare).
func countPodsWithCPURequest(t *testing.T, namespace, app string, wantCPU resource.Quantity) int {
	t.Helper()
	var pods corev1.PodList
	require.NoError(t, k8sClient.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabels{"app": app}))
	n := 0
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.DeletionTimestamp != nil {
			continue
		}
		for _, c := range p.Spec.Containers {
			if c.Name != "app" {
				continue
			}
			if cpu, ok := c.Resources.Requests[corev1.ResourceCPU]; ok && cpu.Equal(wantCPU) {
				n++
			}
		}
	}
	return n
}

// policyHasEvent reports whether a Normal/Warning event with the given reason
// exists for the named AttunePolicy in the namespace.
func policyHasEvent(t *testing.T, namespace, policyName, reason string) bool {
	t.Helper()
	evs, err := clientset.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{
		FieldSelector: fmt.Sprintf("involvedObject.name=%s,involvedObject.kind=AttunePolicy,reason=%s", policyName, reason),
	})
	if err != nil {
		t.Logf("list events: %v", err)
		return false
	}
	return len(evs.Items) > 0
}

func forcePolicyReconcile(t *testing.T, name, namespace string, timeout time.Duration) {
	t.Helper()

	key := types.NamespacedName{Name: name, Namespace: namespace}
	var before attunev1alpha1.AttunePolicy
	require.NoError(t, k8sClient.Get(ctx, key, &before))

	lastReconcile := time.Time{}
	if before.Status.LastReconcileTime != nil {
		lastReconcile = before.Status.LastReconcileTime.Time
	}

	// Toggle a spec field to force a generation change. The
	// specOrDeletePredicate filters annotation-only metadata updates,
	// so an annotation change alone won't trigger reconciliation.
	specResourceVersion := ""
	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var policy attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, key, &policy); err != nil {
			return err
		}
		cd := time.Minute
		if policy.Spec.UpdateStrategy.Cooldown != nil {
			cd = policy.Spec.UpdateStrategy.Cooldown.Duration
		}
		if cd.Truncate(time.Second)%2 == 0 {
			cd += time.Second
		} else {
			cd -= time.Second
		}
		policy.Spec.UpdateStrategy.Cooldown = &metav1.Duration{Duration: cd}
		if err := k8sClient.Update(ctx, &policy); err != nil {
			return err
		}
		specResourceVersion = policy.ResourceVersion
		return nil
	}))

	require.NoError(t, wait.PollUntilContextTimeout(ctx, 2*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		var latest attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, key, &latest); err != nil {
			return false, nil
		}
		if latest.ResourceVersion == specResourceVersion || latest.Status.LastReconcileTime == nil {
			return false, nil
		}
		if lastReconcile.IsZero() {
			return true, nil
		}
		return !latest.Status.LastReconcileTime.Time.Before(lastReconcile), nil
	}))
}

// touchPolicySpec bumps a watched spec field so the operator requeues, without
// waiting for LastReconcileTime. Safe to call from poll loops.
func touchPolicySpec(t *testing.T, name, namespace string) {
	t.Helper()
	key := types.NamespacedName{Name: name, Namespace: namespace}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var policy attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, key, &policy); err != nil {
			return err
		}
		if policy.Spec.UpdateStrategy == nil {
			policy.Spec.UpdateStrategy = &attunev1alpha1.UpdateStrategy{}
		}
		cd := time.Minute
		if policy.Spec.UpdateStrategy.Cooldown != nil {
			cd = policy.Spec.UpdateStrategy.Cooldown.Duration
		}
		if cd.Truncate(time.Second)%2 == 0 {
			cd += time.Second
		} else {
			cd -= time.Second
		}
		policy.Spec.UpdateStrategy.Cooldown = &metav1.Duration{Duration: cd}
		return k8sClient.Update(ctx, &policy)
	})
	if err != nil {
		t.Logf("touchPolicySpec(%s/%s): %v", namespace, name, err)
	}
}

// waitForLiveCPUDecrease waits until a Running pod's app container CPU request
// is strictly below origCPU. Re-touches the policy and logs status under
// parallel Prometheus load (nightly MemoryAllowDecrease / GuaranteedQoS flakes).
func waitForLiveCPUDecrease(t *testing.T, policyName, namespace, app string, origCPU resource.Quantity, timeout time.Duration, msg string) {
	t.Helper()
	waitForNamedContainersCPUDecrease(t, policyName, namespace, app, []string{"app"}, origCPU, timeout, msg)
}

// waitForNamedContainersCPUDecrease waits until a Running, non-deleting pod
// has every named container's CPU request strictly below origCPU.
//
// Reads pods via Clientset (not the informer cache) so a just-written
// /resize spec is visible. Re-touches the policy under parallel
// Prometheus load, same as waitForLiveCPUDecrease.
func waitForNamedContainersCPUDecrease(t *testing.T, policyName, namespace, app string, names []string, origCPU resource.Quantity, timeout time.Duration, msg string) {
	t.Helper()
	want := make(map[string]struct{}, len(names))
	for _, n := range names {
		want[n] = struct{}{}
	}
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
			seen := 0
			for _, c := range pod.Spec.Containers {
				if _, ok := want[c.Name]; !ok {
					continue
				}
				cpu := c.Resources.Requests.Cpu()
				if cpu == nil || cpu.Cmp(origCPU) >= 0 {
					continue
				}
				seen++
			}
			if seen == len(want) && len(want) > 0 {
				for _, c := range pod.Spec.Containers {
					if _, ok := want[c.Name]; !ok {
						continue
					}
					cpu := c.Resources.Requests.Cpu()
					t.Logf("Pod %s container %s CPU decreased: cpu=%dm (from %dm) mem=%s",
						pod.Name, c.Name, cpu.MilliValue(), origCPU.MilliValue(), c.Resources.Requests.Memory().String())
				}
				return true, nil
			}
		}
		if time.Since(lastDiag) > 30*time.Second {
			lastDiag = time.Now()
			var p attunev1alpha1.AttunePolicy
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: policyName, Namespace: namespace}, &p); err == nil {
				t.Logf("%s: discovered=%d recs=%d resized=%d pending=%d",
					policyName, p.Status.Workloads.Discovered, p.Status.Workloads.WithRecommendations,
					p.Status.Workloads.Resized, p.Status.Workloads.Pending)
				for _, c := range p.Status.Conditions {
					t.Logf("  condition %s: status=%s reason=%s", c.Type, c.Status, c.Reason)
				}
				for _, h := range p.Status.ResizeHistory {
					t.Logf("  history: workload=%s container=%s resource=%s result=%s",
						h.Workload, h.Container, h.Resource, h.Result)
				}
			}
			for i := range pods.Items {
				pod := &pods.Items[i]
				for _, c := range pod.Spec.Containers {
					if _, ok := want[c.Name]; !ok {
						continue
					}
					cpu := c.Resources.Requests.Cpu()
					if cpu == nil {
						t.Logf("  pod %s phase=%s container=%s cpu=<nil>", pod.Name, pod.Status.Phase, c.Name)
						continue
					}
					t.Logf("  pod %s phase=%s container=%s cpu=%s (%dm) cmpOrig=%d",
						pod.Name, pod.Status.Phase, c.Name, cpu.String(), cpu.MilliValue(), cpu.Cmp(origCPU))
				}
			}
		}
		return false, nil
	}), msg)
}

// ---------- Tests ----------

func TestE2E_PolicyDiscovery(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("discovery")
	createNamespace(t, ns)
	createDeployment(t, "test-app", ns, "250m", "256Mi", 1)
	waitForDeploymentReady(t, "test-app", ns, deployReadyTimeout)

	createPolicy(t, "test-policy", ns, "test-app", attunev1alpha1.UpdateTypeRecommend)
	waitForPolicyDiscovered(t, "test-policy", ns, 90*time.Second)

	var policy attunev1alpha1.AttunePolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "test-policy", Namespace: ns}, &policy))
	assert.Equal(t, int32(1), policy.Status.Workloads.Discovered)
}

func TestE2E_AutoMode_ResizesRunningPod(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("auto")
	createNamespace(t, ns)
	createDeployment(t, "auto-app", ns, "500m", "256Mi", 1)
	waitForDeploymentReady(t, "auto-app", ns, deployReadyTimeout)

	// Idle pause: pin MaxAllowed below start so a cost-multiplying increase
	// cannot satisfy waitForResize / "something changed".
	deployName := "auto-app"
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "auto-policy", Namespace: ns},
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
				MinAllowed:       quantityPtr("50m"),
				MaxAllowed:       quantityPtr("250m"),
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:       99,
				Overhead:         "30",
				AllowDecrease:    boolPtr(true),
				MinAllowed:       quantityPtr("64Mi"),
				MaxAllowed:       quantityPtr("8Gi"),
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

	origCPU := resource.MustParse("500m")
	waitForLiveCPUDecrease(t, "auto-policy", ns, "auto-app", origCPU, 4*time.Minute,
		"Auto mode should decrease idle pause CPU below start")

	var podList corev1.PodList
	require.NoError(t, k8sClient.List(ctx, &podList,
		client.InNamespace(ns),
		client.MatchingLabels{"app": "auto-app"},
	))
	require.NotEmpty(t, podList.Items)
	assert.Equal(t, corev1.PodRunning, podList.Items[0].Status.Phase)
}

func TestE2E_OneShotMode_ResizesOnePod(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("oneshot")
	createNamespace(t, ns)
	createDeployment(t, "oneshot-app", ns, "500m", "256Mi", 2)
	waitForDeploymentReady(t, "oneshot-app", ns, deployReadyTimeout)

	// Pin MaxAllowed below start so a load spike cannot count as a resize.
	deployName := "oneshot-app"
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "oneshot-policy", Namespace: ns},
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
				MinAllowed:       quantityPtr("50m"),
				MaxAllowed:       quantityPtr("250m"),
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
				Type:       attunev1alpha1.UpdateTypeOneShot,
				Cooldown:   &metav1.Duration{Duration: time.Minute},
				AutoRevert: boolPtr(true),
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, policy))

	// waitForResize returns on Workloads.Resized after any one resource.
	// Memory-only Success under parallel PromQL made a one-shot CPU count
	// see 0 decreases. Pin memory min=max and poll live replica CPUs.
	lastTouch := time.Now()
	lastDiag := time.Time{}
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 5*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
		if time.Since(lastTouch) > 45*time.Second {
			touchPolicySpec(t, "oneshot-policy", ns)
			lastTouch = time.Now()
		}
		pods, err := clientset.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{
			LabelSelector: "app=oneshot-app",
		})
		if err != nil {
			return false, nil
		}
		decreased := 0
		stillAtStart := 0
		for i := range pods.Items {
			pod := &pods.Items[i]
			if pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil {
				continue
			}
			for _, c := range pod.Spec.Containers {
				if c.Name != "app" {
					continue
				}
				cpu := c.Resources.Requests.Cpu()
				if cpu != nil && cpu.MilliValue() < 500 {
					decreased++
				} else if cpu != nil && cpu.MilliValue() >= 500 {
					stillAtStart++
				}
			}
		}
		if decreased == 1 && stillAtStart == 1 {
			return true, nil
		}
		if time.Since(lastDiag) > 30*time.Second {
			lastDiag = time.Now()
			var p attunev1alpha1.AttunePolicy
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: "oneshot-policy", Namespace: ns}, &p); err == nil {
				t.Logf("oneshot: decreased=%d stillAtStart=%d discovered=%d recs=%d resized=%d",
					decreased, stillAtStart, p.Status.Workloads.Discovered,
					p.Status.Workloads.WithRecommendations, p.Status.Workloads.Resized)
			}
			for i := range pods.Items {
				pod := &pods.Items[i]
				for _, c := range pod.Spec.Containers {
					if c.Name != "app" {
						continue
					}
					t.Logf("  pod %s phase=%s cpu=%s mem=%s",
						pod.Name, pod.Status.Phase,
						c.Resources.Requests.Cpu().String(),
						c.Resources.Requests.Memory().String())
				}
			}
		}
		return false, nil
	}), "OneShot should decrease exactly one replica CPU below start")

	var updated attunev1alpha1.AttunePolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "oneshot-policy", Namespace: ns}, &updated))
	assert.Equal(t, int32(1), updated.Status.Workloads.Resized,
		"OneShot mode should resize exactly 1 workload")
}

func TestE2E_AutoMode_RecordsResizeHistory(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("history")
	createNamespace(t, ns)

	// History bookkeeping only (not a safety-revert test). Live restore after
	// OOM/SLO is covered by TestE2E_OOMKill_TriggersRevert and slo-guardrails.
	createDeployment(t, "history-app", ns, "500m", "256Mi", 1)
	waitForDeploymentReady(t, "history-app", ns, deployReadyTimeout)

	deployName := "history-app"
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "history-policy", Namespace: ns},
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
				MinAllowed:       quantityPtr("50m"),
				MaxAllowed:       quantityPtr("250m"),
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:       99,
				Overhead:         "30",
				AllowDecrease:    boolPtr(true),
				MinAllowed:       quantityPtr("64Mi"),
				MaxAllowed:       quantityPtr("8Gi"),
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

	waitForLiveCPUDecrease(t, "history-policy", ns, "history-app", resource.MustParse("500m"), 4*time.Minute,
		"history test needs a successful resize first")

	var updatedPolicy attunev1alpha1.AttunePolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{
		Name: "history-policy", Namespace: ns,
	}, &updatedPolicy))
	assert.NotEmpty(t, updatedPolicy.Status.ResizeHistory,
		"resize history should have at least one entry after a live resize")
}

func TestE2E_MultiContainer_ExcludesSidecar(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("multi")
	createNamespace(t, ns)

	// Create deployment with 2 containers.
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "multi-app",
			Namespace: ns,
			Labels:    map[string]string{"app": "multi-app"},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": "multi-app"},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": "multi-app"},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "app",
							Image: "registry.k8s.io/pause:3.9",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("250m"),
									corev1.ResourceMemory: resource.MustParse("256Mi"),
								},
							},
						},
						{
							Name:  "istio-proxy",
							Image: "registry.k8s.io/pause:3.9",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("100m"),
									corev1.ResourceMemory: resource.MustParse("128Mi"),
								},
							},
						},
					},
				},
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, deploy))
	waitForDeploymentReady(t, "multi-app", ns, deployReadyTimeout)

	// Create policy with excludedContainers set directly to avoid update conflicts
	// with the reconciler which starts processing immediately after creation.
	deployName := "multi-app"
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "multi-policy", Namespace: ns},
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
				MinAllowed:       quantityPtr("50m"),
				MaxAllowed:       quantityPtr("100m"),
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:       99,
				Overhead:         "30",
				AllowDecrease:    boolPtr(true),
				MinAllowed:       quantityPtr("64Mi"),
				MaxAllowed:       quantityPtr("8Gi"),
				MaxChangePercent: int32Ptr(100),
			},
			ExcludedContainers: []string{"istio-proxy"},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type:       attunev1alpha1.UpdateTypeAuto,
				Cooldown:   &metav1.Duration{Duration: time.Minute},
				AutoRevert: boolPtr(true),
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, policy))

	// App starts at 250m; MaxAllowed 100m forces a decrease on the app only.
	waitForLiveCPUDecrease(t, "multi-policy", ns, "multi-app", resource.MustParse("250m"), 4*time.Minute,
		"app container CPU should decrease while sidecar is excluded")

	var podList corev1.PodList
	require.NoError(t, k8sClient.List(ctx, &podList,
		client.InNamespace(ns),
		client.MatchingLabels{"app": "multi-app"},
	))
	require.NotEmpty(t, podList.Items)

	pod := podList.Items[0]
	for _, c := range pod.Spec.Containers {
		if c.Name == "istio-proxy" {
			expectedCPU := resource.MustParse("100m")
			expectedMem := resource.MustParse("128Mi")
			assert.Equal(t, expectedCPU.MilliValue(),
				c.Resources.Requests.Cpu().MilliValue(),
				"istio-proxy CPU should be unchanged")
			assert.Equal(t, expectedMem.Value(),
				c.Resources.Requests.Memory().Value(),
				"istio-proxy memory should be unchanged")
		}
		if c.Name == "app" {
			origCPU := resource.MustParse("250m")
			assert.Less(t, c.Resources.Requests.Cpu().MilliValue(), origCPU.MilliValue(),
				"app container CPU should decrease from start, got %s", c.Resources.Requests.Cpu().String())
		}
	}
}

func TestE2E_RealisticLoad_Overprovisioned(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("load")
	createNamespace(t, ns)

	// Deploy a workload that generates CPU load via a busybox shell loop.
	// stress-ng --cpu exits with code 2 on certain k3s builds (v1.33, v1.35)
	// due to containerd/seccomp differences, so we use a simple busy loop
	// instead. The loop burns CPU, which shows up in cAdvisor/Prometheus
	// metrics. The recommendation gets capped by MaxAllowed (80m).
	// Low requests (100m/32Mi) reduce scheduling pressure on the shared CI
	// k3d node where parallel E2E tests compete for ~4 CPUs. The request
	// must stay above MaxAllowed (80m) so the workload is "overprovisioned"
	// and the savings estimate is non-zero. Burstable QoS (no limits) lets
	// the container burst beyond its request.
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "load-app",
			Namespace: ns,
			Labels:    map[string]string{"app": "load-app"},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": "load-app"},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": "load-app"},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:    "app",
							Image:   cpuBurnImage,
							Command: []string{"sh", "-c", "while true; do :; done"},
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("100m"),
									corev1.ResourceMemory: resource.MustParse("32Mi"),
								},
							},
						},
					},
				},
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, deploy))
	waitForDeploymentReady(t, "load-app", ns, 180*time.Second)

	loadPolicy := createPolicy(t, "load-policy", ns, "load-app", attunev1alpha1.UpdateTypeRecommend)
	maxCPU, err := resource.ParseQuantity("80m")
	require.NoError(t, err)
	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var latestPolicy attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: loadPolicy.Name, Namespace: ns}, &latestPolicy); err != nil {
			return err
		}
		latestPolicy.Spec.CPU.MaxAllowed = &maxCPU
		return k8sClient.Update(ctx, &latestPolicy)
	}))

	// Wait for the operator to produce a recommendation based on actual usage.
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		var latestPolicy attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "load-policy", Namespace: ns}, &latestPolicy); err != nil {
			return false, nil
		}
		if latestPolicy.Status.Workloads.WithRecommendations == 0 ||
			len(latestPolicy.Status.Recommendations) == 0 ||
			len(latestPolicy.Status.Recommendations[0].Containers) == 0 {
			t.Logf("load-policy: still waiting for first recommendation (withRecommendations=%d recs=%d)",
				latestPolicy.Status.Workloads.WithRecommendations, len(latestPolicy.Status.Recommendations))
			return false, nil
		}
		container := latestPolicy.Status.Recommendations[0].Containers[0]
		// Wait for a complete explanation, which proves the recommendation
		// is based on real Prometheus metrics (not a premature empty result).
		if container.Explanation == nil || container.Explanation.CPU == nil {
			t.Log("load-policy: recommendation exists but CPU explanation not yet populated")
			return false, nil
		}
		recCPU := container.Recommended.CPURequest.MilliValue()
		bound := container.Explanation.CPU.BoundsApplied
		// Busybox burn eventually drives the estimate above MaxAllowed (80m),
		// so BoundsApplied becomes "max". Accepting any recCPU <= 80 is wrong:
		// early low samples clamp to MinAllowed (50m, BoundsApplied "min") and
		// race under parallel E2E load (nightly v1.34 flake).
		t.Logf("Current CPU recommendation: %dm bounds=%q (waiting for max bound)", recCPU, bound)
		return bound == "max" && recCPU <= 80, nil
	}))

	var latestPolicy attunev1alpha1.AttunePolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "load-policy", Namespace: ns}, &latestPolicy))

	require.NotEmpty(t, latestPolicy.Status.Recommendations)
	rec := latestPolicy.Status.Recommendations[0]
	require.NotEmpty(t, rec.Containers)

	// CPU recommendation should be within MaxAllowed and reflect actual usage.
	recCPU := rec.Containers[0].Recommended.CPURequest
	assert.LessOrEqual(t, recCPU.MilliValue(), int64(80),
		"recommended CPU should respect the 80m MaxAllowed, got %s", recCPU.String())

	cpuExplain := rec.Containers[0].Explanation
	require.NotNil(t, cpuExplain)
	require.NotNil(t, cpuExplain.CPU)
	assert.Equal(t, "max", cpuExplain.CPU.BoundsApplied,
		"load test should observe the CPU max bound being applied")

	// Savings estimate should be computed for this workload.
	assert.NotEmpty(t, latestPolicy.Status.Savings.EstimatedMonthlySavings,
		"savings estimate should be computed for overprovisioned workload")
}

func TestE2E_BudgetCaps_DefersResize(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("budget")
	createNamespace(t, ns)
	// Smoke: overprovisioned pause, memory rec decreases. Budget field is
	// present but only gates increases. Pin CPU min=max so a spurious CPU
	// increase rec (pause under concurrent load can spike to 1) cannot
	// exhaust MaxTotalCPUIncrease and defer the whole container (budget
	// is checked per container, not per resource). Multi-pod increase
	// gating is covered by TestE2E_BudgetCaps_LimitsPerCycleIncrease.
	createDeployment(t, "budget-app", ns, "500m", "256Mi", 1)
	waitForDeploymentReady(t, "budget-app", ns, deployReadyTimeout)

	tightBudget := resource.MustParse("150m")
	cpuPin := resource.MustParse("500m")
	deployName := "budget-app"
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "budget-policy", Namespace: ns},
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
				MinAllowed:       &cpuPin,
				MaxAllowed:       &cpuPin,
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:       99,
				Overhead:         "30",
				AllowDecrease:    boolPtr(true),
				MinAllowed:       quantityPtr("64Mi"),
				MaxAllowed:       quantityPtr("8Gi"),
				MaxChangePercent: int32Ptr(100),
			},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type:                attunev1alpha1.UpdateTypeAuto,
				Cooldown:            &metav1.Duration{Duration: time.Minute},
				AutoRevert:          boolPtr(true),
				MaxTotalCPUIncrease: &tightBudget,
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, policy))

	waitForPolicyDiscovered(t, "budget-policy", ns, 2*time.Minute)
	waitForResize(t, "budget-policy", ns, 3*time.Minute)

	var p attunev1alpha1.AttunePolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "budget-policy", Namespace: ns}, &p))
	assert.Equal(t, int32(1), p.Status.Workloads.Discovered)
	require.GreaterOrEqual(t, p.Status.Workloads.WithRecommendations, int32(1))
	require.GreaterOrEqual(t, p.Status.Workloads.Resized, int32(1))
	require.NotNil(t, p.Spec.UpdateStrategy)
	require.NotNil(t, p.Spec.UpdateStrategy.MaxTotalCPUIncrease)
	assert.True(t, p.Spec.UpdateStrategy.MaxTotalCPUIncrease.Equal(tightBudget))
}

// TestE2E_BudgetCaps_LimitsPerCycleIncrease proves maxTotalCpuIncrease blocks
// a live CPU *increase* that exceeds the per-cycle budget (Prometheus +
// /resize path). Multi-pod peer deferral math stays in unit tests; this
// E2E asserts the gate fires in-cluster via IncreaseExceedsBudget and no resize.
//
// CPU-burn at 50m with maxAllowed 300m typically wants >> 20m increase.
// Budget of 20m cannot cover that increase → resize deferred.
func TestE2E_BudgetCaps_LimitsPerCycleIncrease(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("budinc")
	createNamespace(t, ns)

	const app = "budinc-app"
	origCPU := resource.MustParse("50m")
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: app, Namespace: ns,
			Labels: map[string]string{"app": app},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": app}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": app}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:    "app",
						Image:   cpuBurnImage,
						Command: []string{"sh", "-c", "while true; do :; done"},
						ResizePolicy: []corev1.ContainerResizePolicy{
							{ResourceName: corev1.ResourceCPU, RestartPolicy: corev1.NotRequired},
							{ResourceName: corev1.ResourceMemory, RestartPolicy: corev1.NotRequired},
						},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    origCPU,
								corev1.ResourceMemory: resource.MustParse("32Mi"),
							},
						},
					}},
				},
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, deploy))
	waitForDeploymentReady(t, app, ns, 180*time.Second)

	// Tiny CPU budget relative to burn-driven increase (50m → up to 300m).
	// Pin memory min=max=request so a free memory resize cannot set
	// workloads.resized while CPU is budget-blocked (nightly v1.35 flake).
	cpuBudget := resource.MustParse("20m")
	maxCPU := resource.MustParse("300m")
	memPin := resource.MustParse("32Mi")
	deployName := app
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "budinc-policy", Namespace: ns},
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
				MinAllowed:       quantityPtr("50m"),
				MaxAllowed:       &maxCPU,
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:       99,
				Overhead:         "30",
				AllowDecrease:    boolPtr(false),
				MinAllowed:       &memPin,
				MaxAllowed:       &memPin,
				MaxChangePercent: int32Ptr(100),
			},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type:                attunev1alpha1.UpdateTypeAuto,
				Cooldown:            &metav1.Duration{Duration: time.Minute},
				AutoRevert:          boolPtr(false),
				MaxTotalCPUIncrease: &cpuBudget,
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, policy))

	waitForPolicyDiscovered(t, "budinc-policy", ns, 2*time.Minute)

	// Wait until the budget gate fires. A large increase rec alone is not
	// enough: cooldown, change filter, or query gaps can also leave the pod
	// at 50m without proving maxTotalCpuIncrease ran.
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		if policyHasEvent(t, ns, "budinc-policy", "IncreaseExceedsBudget") {
			return true, nil
		}
		var p attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "budinc-policy", Namespace: ns}, &p); err != nil {
			return false, nil
		}
		for _, rec := range p.Status.Recommendations {
			for _, c := range rec.Containers {
				if c.Name != "app" {
					continue
				}
				inc := c.Recommended.CPURequest.MilliValue() - c.Current.CPURequest.MilliValue()
				t.Logf("rec current=%s rec=%s increase=%dm",
					c.Current.CPURequest.String(), c.Recommended.CPURequest.String(), inc)
			}
		}
		return false, nil
	}), "timed out waiting for IncreaseExceedsBudget (CPU increase over maxTotalCpuIncrease)")

	stillAtOrig := countPodsWithCPURequest(t, ns, app, origCPU)
	var p attunev1alpha1.AttunePolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "budinc-policy", Namespace: ns}, &p))
	t.Logf("resized=%d stillAtOrig=%d IncreaseExceedsBudget=true",
		p.Status.Workloads.Resized, stillAtOrig)

	require.Equal(t, 1, stillAtOrig,
		"pod CPU must remain at original 50m when increase exceeds maxTotalCpuIncrease")
	// Live request must not exceed original + budget (20m).
	var pods corev1.PodList
	require.NoError(t, k8sClient.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{"app": app}))
	require.NotEmpty(t, pods.Items)
	liveCPU := pods.Items[0].Spec.Containers[0].Resources.Requests.Cpu()
	require.NotNil(t, liveCPU)
	assert.LessOrEqual(t, liveCPU.MilliValue(), origCPU.MilliValue()+cpuBudget.MilliValue(),
		"live CPU must not exceed original+budget, got %s", liveCPU.String())
	// Memory is pinned min=max so no free memory path can bump resized.
	assert.Equal(t, int32(0), p.Status.Workloads.Resized,
		"increase larger than maxTotalCpuIncrease must not set workloads.resized")
}

// TestE2E_BudgetCaps_LimitsPerMinuteIncrease proves maxCpuIncreasePerMinute
// blocks a live CPU increase that exceeds the wall-clock rate.
func TestE2E_BudgetCaps_LimitsPerMinuteIncrease(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("budrate")
	createNamespace(t, ns)

	const app = "budrate-app"
	origCPU := resource.MustParse("50m")
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: app, Namespace: ns,
			Labels: map[string]string{"app": app},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": app}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": app}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:    "app",
						Image:   cpuBurnImage,
						Command: []string{"sh", "-c", "while true; do :; done"},
						ResizePolicy: []corev1.ContainerResizePolicy{
							{ResourceName: corev1.ResourceCPU, RestartPolicy: corev1.NotRequired},
							{ResourceName: corev1.ResourceMemory, RestartPolicy: corev1.NotRequired},
						},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    origCPU,
								corev1.ResourceMemory: resource.MustParse("32Mi"),
							},
						},
					}},
				},
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, deploy))
	waitForDeploymentReady(t, app, ns, 180*time.Second)

	cpuRate := resource.MustParse("20m")
	maxCPU := resource.MustParse("300m")
	memPin := resource.MustParse("32Mi")
	deployName := app
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "budrate-policy", Namespace: ns},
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
				MinAllowed:       quantityPtr("50m"),
				MaxAllowed:       &maxCPU,
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:       99,
				Overhead:         "30",
				AllowDecrease:    boolPtr(false),
				MinAllowed:       &memPin,
				MaxAllowed:       &memPin,
				MaxChangePercent: int32Ptr(100),
			},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type:                    attunev1alpha1.UpdateTypeAuto,
				Cooldown:                &metav1.Duration{Duration: time.Minute},
				AutoRevert:              boolPtr(false),
				MaxCPUIncreasePerMinute: &cpuRate,
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, policy))

	waitForPolicyDiscovered(t, "budrate-policy", ns, 2*time.Minute)

	require.NoError(t, wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		if policyHasEvent(t, ns, "budrate-policy", "IncreaseExceedsBudget") {
			return true, nil
		}
		return false, nil
	}), "timed out waiting for IncreaseExceedsBudget (CPU increase over maxCpuIncreasePerMinute)")

	stillAtOrig := countPodsWithCPURequest(t, ns, app, origCPU)
	require.Equal(t, 1, stillAtOrig,
		"pod CPU must remain at original 50m when increase exceeds maxCpuIncreasePerMinute")
	var p attunev1alpha1.AttunePolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "budrate-policy", Namespace: ns}, &p))
	assert.Equal(t, int32(0), p.Status.Workloads.Resized,
		"increase larger than maxCpuIncreasePerMinute must not set workloads.resized")
}

// TestE2E_GuaranteedQoS_CPUResizeWithMemoryHeld verifies that when memory
// cannot decrease (Guaranteed + allowDecrease=false / minAllowed=current),
// an overprovisioned CPU request still resizes live via /resize. This is
// the product path that nightly #492 hit when CPU PromQL was empty and only
// the memory path ran (then got clamped).
func TestE2E_GuaranteedQoS_CPUResizeWithMemoryHeld(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("gqcpu")
	createNamespace(t, ns)

	const app = "gqcpu-app"
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: app, Namespace: ns,
			Labels: map[string]string{"app": app},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": app}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": app}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "app",
						Image: "registry.k8s.io/pause:3.9",
						ResizePolicy: []corev1.ContainerResizePolicy{
							{ResourceName: corev1.ResourceCPU, RestartPolicy: corev1.NotRequired},
							{ResourceName: corev1.ResourceMemory, RestartPolicy: corev1.NotRequired},
						},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("500m"),
								corev1.ResourceMemory: resource.MustParse("256Mi"),
							},
							Limits: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("500m"),
								corev1.ResourceMemory: resource.MustParse("256Mi"),
							},
						},
					}},
				},
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, deploy))
	waitForDeploymentReady(t, app, ns, deployReadyTimeout)

	controlled := attunev1alpha1.ControlledRequestsAndLimits
	deployName := app
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "gqcpu-policy", Namespace: ns},
		Spec: attunev1alpha1.AttunePolicySpec{
			TargetRef: attunev1alpha1.TargetRef{Kind: "Deployment", Name: &deployName},
			MetricsSource: attunev1alpha1.MetricsSource{
				Prometheus:        &attunev1alpha1.PrometheusConfig{Address: promAddr},
				MinimumDataPoints: int32Ptr(1),
				HistoryWindow:     &metav1.Duration{Duration: time.Hour},
				QueryStep:         &metav1.Duration{Duration: 15 * time.Second},
				// 1m rate window fills faster under parallel E2E Prometheus load
				// than 5m (nightly v1.32 GuaranteedQoS timeout).
				RateWindow: &metav1.Duration{Duration: time.Minute},
			},
			CPU: attunev1alpha1.ResourceConfig{
				Percentile:       95,
				Overhead:         "20",
				ControlledValues: &controlled,
				MinAllowed:       quantityPtr("50m"),
				// Keep max below start so only decreases apply under load spikes.
				MaxAllowed:       quantityPtr("250m"),
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:       99,
				Overhead:         "30",
				AllowDecrease:    boolPtr(false),
				ControlledValues: &controlled,
				// Pin min=max so a memory *increase* cannot break Guaranteed
				// 256Mi while we only assert CPU decrease (nightly saw 512Mi).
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

	origCPU := resource.MustParse("500m")
	waitForLiveCPUDecrease(t, "gqcpu-policy", ns, app, origCPU, 6*time.Minute,
		"timed out waiting for Guaranteed pod CPU decrease with memory held")

	var pods corev1.PodList
	require.NoError(t, k8sClient.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{"app": app}))
	require.NotEmpty(t, pods.Items)
	c := pods.Items[0].Spec.Containers[0]
	assert.True(t, c.Resources.Requests.Cpu().Cmp(origCPU) < 0)
	assert.True(t, c.Resources.Requests.Memory().Equal(resource.MustParse("256Mi")),
		"memory must stay at Guaranteed 256Mi, got %s", c.Resources.Requests.Memory().String())
}

func TestE2E_ScheduleWindow_SkipsOutsideWindow(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("sched")
	createNamespace(t, ns)
	createDeployment(t, "sched-app", ns, "250m", "256Mi", 1)
	waitForDeploymentReady(t, "sched-app", ns, deployReadyTimeout)

	// Build a daysOfWeek list that excludes today.
	allDays := []string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}
	today := time.Now().UTC().Weekday().String()
	var excludedDays []string
	for _, d := range allDays {
		if d != today {
			excludedDays = append(excludedDays, d)
		}
	}

	deployName := "sched-app"
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "sched-policy", Namespace: ns},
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
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:       99,
				Overhead:         "30",
				MaxChangePercent: int32Ptr(100),
			},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type:     attunev1alpha1.UpdateTypeAuto,
				Cooldown: &metav1.Duration{Duration: time.Minute},
				Schedule: &attunev1alpha1.ResizeSchedule{
					DaysOfWeek: excludedDays,
					Windows:    []attunev1alpha1.TimeWindow{{Start: "00:00", End: "23:59"}},
				},
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, policy))

	waitForPolicyDiscovered(t, "sched-policy", ns, 2*time.Minute)

	// Wait for a recommendation to be computed, proving the operator has data
	// and the only thing blocking resize is the schedule.
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 5*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
		var pol attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "sched-policy", Namespace: ns}, &pol); err != nil {
			return false, nil
		}
		return pol.Status.Workloads.WithRecommendations > 0, nil
	}))

	// Force a reconcile after recommendation is available.
	forcePolicyReconcile(t, "sched-policy", ns, 2*time.Minute)

	// Today is excluded from the schedule, so no resizes should occur.
	var p attunev1alpha1.AttunePolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "sched-policy", Namespace: ns}, &p))
	assert.Equal(t, int32(0), p.Status.Workloads.Resized,
		"no resizes should occur when today is excluded from schedule")
}

func TestE2E_BearerToken_Authenticates(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("bearer")
	createNamespace(t, ns)

	// Create a Secret with a dummy bearer token.
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "prom-token", Namespace: ns},
		Data:       map[string][]byte{"token": []byte("dummy-bearer-token")},
	}
	require.NoError(t, k8sClient.Create(ctx, secret))

	createDeployment(t, "bearer-app", ns, "250m", "256Mi", 1)
	waitForDeploymentReady(t, "bearer-app", ns, deployReadyTimeout)

	deployName := "bearer-app"
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "bearer-policy", Namespace: ns},
		Spec: attunev1alpha1.AttunePolicySpec{
			TargetRef: attunev1alpha1.TargetRef{Kind: "Deployment", Name: &deployName},
			MetricsSource: attunev1alpha1.MetricsSource{
				Prometheus: &attunev1alpha1.PrometheusConfig{
					Address: promAddr,
					BearerTokenSecret: &attunev1alpha1.SecretKeyRef{
						Name: "prom-token",
						Key:  "token",
					},
				},
				MinimumDataPoints: int32Ptr(1),
				HistoryWindow:     &metav1.Duration{Duration: time.Hour},
				QueryStep:         &metav1.Duration{Duration: 30 * time.Second},
				RateWindow:        &metav1.Duration{Duration: 5 * time.Minute},
			},
			CPU:    attunev1alpha1.ResourceConfig{Percentile: 95, Overhead: "20"},
			Memory: attunev1alpha1.ResourceConfig{Percentile: 99, Overhead: "30"},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type:     attunev1alpha1.UpdateTypeRecommend,
				Cooldown: &metav1.Duration{Duration: time.Minute},
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, policy))

	// Prometheus doesn't require auth, but the operator should successfully
	// read the Secret, inject the bearer token, and query without error.
	// Discovered alone only proves targetRef listing; withRecommendations
	// proves the authenticated collector path returned samples.
	waitForPolicyDiscovered(t, "bearer-policy", ns, 2*time.Minute)
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 5*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
		var p attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "bearer-policy", Namespace: ns}, &p); err != nil {
			return false, nil
		}
		return p.Status.Workloads.WithRecommendations >= 1, nil
	}), "policy with bearer token should produce recommendations")

	var p attunev1alpha1.AttunePolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "bearer-policy", Namespace: ns}, &p))
	assert.Equal(t, int32(1), p.Status.Workloads.Discovered,
		"policy with bearer token should discover workloads")
	assert.GreaterOrEqual(t, p.Status.Workloads.WithRecommendations, int32(1),
		"bearer token path must complete Prometheus queries")
}

func TestE2E_BearerToken_MissingSecretLooksUpPolicyNamespace(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("bearermiss")
	createNamespace(t, ns)

	deployName := "bearermiss-app"
	createDeployment(t, deployName, ns, "250m", "256Mi", 1)
	waitForDeploymentReady(t, deployName, ns, deployReadyTimeout)

	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "bearermiss-policy", Namespace: ns},
		Spec: attunev1alpha1.AttunePolicySpec{
			TargetRef: attunev1alpha1.TargetRef{Kind: "Deployment", Name: &deployName},
			MetricsSource: attunev1alpha1.MetricsSource{
				Prometheus: &attunev1alpha1.PrometheusConfig{
					Address: promAddr,
					BearerTokenSecret: &attunev1alpha1.SecretKeyRef{
						Name: "prom-token",
						Key:  "token",
					},
				},
				MinimumDataPoints: int32Ptr(1),
				HistoryWindow:     &metav1.Duration{Duration: time.Hour},
				QueryStep:         &metav1.Duration{Duration: 30 * time.Second},
				RateWindow:        &metav1.Duration{Duration: 5 * time.Minute},
			},
			CPU:    attunev1alpha1.ResourceConfig{Percentile: 95, Overhead: "20"},
			Memory: attunev1alpha1.ResourceConfig{Percentile: 99, Overhead: "30"},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type:     attunev1alpha1.UpdateTypeRecommend,
				Cooldown: &metav1.Duration{Duration: time.Minute},
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, policy))

	var last attunev1alpha1.AttunePolicy
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 3*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "bearermiss-policy", Namespace: ns}, &last); err != nil {
			return false, nil
		}
		return attunev1alpha1.IsMetricsUnavailable(readyReason(last)), nil
	}), "missing bearer Secret must surface MetricsUnavailable")

	assert.Equal(t, attunev1alpha1.ReasonMetricsUnavailable, readyReason(last))
	msg := ""
	for _, c := range last.Status.Conditions {
		if c.Type == attunev1alpha1.ConditionReady {
			msg = c.Message
			break
		}
	}
	assert.Contains(t, msg, ns+"/prom-token",
		"lookup must be the policy namespace, not the operator namespace")
}

func TestE2E_EvictionFallback_ResizesWithInPlaceOrRecreate(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("evict")
	createNamespace(t, ns)
	// Two replicas so last-replica eviction guard does not block. Keep
	// requests small so both schedule on the shared k3d node.
	const startCPU = "200m"
	createDeployment(t, "evict-app", ns, startCPU, "128Mi", 2)
	waitForDeploymentReady(t, "evict-app", ns, 90*time.Second)

	deployName := "evict-app"
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "evict-policy", Namespace: ns},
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
				MinAllowed:       quantityPtr("50m"),
				MaxAllowed:       quantityPtr("100m"),
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:       99,
				Overhead:         "30",
				AllowDecrease:    boolPtr(true),
				MinAllowed:       quantityPtr("64Mi"),
				MaxAllowed:       quantityPtr("8Gi"),
				MaxChangePercent: int32Ptr(100),
			},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type:         attunev1alpha1.UpdateTypeAuto,
				Cooldown:     &metav1.Duration{Duration: time.Minute},
				AutoRevert:   boolPtr(true),
				ResizeMethod: attunev1alpha1.ResizeMethodInPlaceOrRecreate,
			},
		},
	}
	var startPods corev1.PodList
	require.NoError(t, k8sClient.List(ctx, &startPods, client.InNamespace(ns), client.MatchingLabels{"app": "evict-app"}))
	require.GreaterOrEqual(t, len(startPods.Items), 2, "need two pods before eviction")
	origUIDs := map[types.UID]string{}
	for i := range startPods.Items {
		origUIDs[startPods.Items[i].UID] = startPods.Items[i].Name
		require.NoError(t, tryPatchPodResizePending(t, startPods.Items[i].Name, ns, "Infeasible"))
	}

	// Kubelet clears injected Infeasible within seconds (same class as
	// MemoryPressure inject). 100ms ticker + live Get in resizeContainer.
	stopInject := make(chan struct{})
	defer close(stopInject)
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopInject:
				return
			case <-ticker.C:
				var live corev1.PodList
				if err := k8sClient.List(ctx, &live, client.InNamespace(ns), client.MatchingLabels{"app": "evict-app"}); err != nil {
					continue
				}
				for i := range live.Items {
					if _, ok := origUIDs[live.Items[i].UID]; !ok {
						continue
					}
					_ = tryPatchPodResizePending(t, live.Items[i].Name, ns, "Infeasible")
				}
			}
		}
	}()

	// Do not create the policy until at least one original pod still shows
	// Infeasible on a live Get. Otherwise the first apply is a guaranteed
	// in-place and cooldown burns the rest of the wait.
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, 20*time.Second, true, func(ctx context.Context) (bool, error) {
		for _, name := range origUIDs {
			pod, err := clientset.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				continue
			}
			if resizePendingReason(pod) == "Infeasible" {
				return true, nil
			}
		}
		return false, nil
	}), "live Infeasible must be visible before creating the policy")

	require.NoError(t, k8sClient.Create(ctx, policy))

	var lastRestore time.Time
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 1*time.Second, 4*time.Minute, true, func(ctx context.Context) (bool, error) {
		var live corev1.PodList
		if err := k8sClient.List(ctx, &live, client.InNamespace(ns), client.MatchingLabels{"app": "evict-app"}); err != nil {
			return false, nil
		}

		var p attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "evict-policy", Namespace: ns}, &p); err != nil {
			return false, nil
		}
		historyEvicted := false
		for _, h := range p.Status.ResizeHistory {
			if h.Method == "Eviction" && h.Result == attunev1alpha1.ResizeResultEvicted {
				historyEvicted = true
				break
			}
		}

		replaced := 0
		stillOrig := 0
		infeasible := 0
		for i := range live.Items {
			if _, ok := origUIDs[live.Items[i].UID]; ok {
				stillOrig++
				if resizePendingReason(&live.Items[i]) == "Infeasible" {
					infeasible++
				}
			} else {
				replaced++
			}
		}
		t.Logf("eviction wait: historyEvicted=%v stillOrig=%d replaced=%d infeasible=%d recs=%d resized=%d",
			historyEvicted, stillOrig, replaced, infeasible, p.Status.Workloads.WithRecommendations, p.Status.Workloads.Resized)

		// In-place won a kubelet-clear window. Restore start CPU so the
		// next cycle still has a decrease to apply under Infeasible.
		if !historyEvicted && replaced == 0 && p.Status.Workloads.Resized > 0 &&
			(lastRestore.IsZero() || time.Since(lastRestore) > 45*time.Second) {
			lastRestore = time.Now()
			t.Logf("in-place won the Infeasible race; restoring %s to retry eviction", startCPU)
			for _, name := range origUIDs {
				restorePodCPURequest(t, name, ns, startCPU)
			}
		}

		if historyEvicted || replaced >= 1 {
			return true, nil
		}
		return false, nil
	}), "InPlaceOrRecreate must evict an Infeasible pod (history Evicted or original UID replaced)")

	require.NoError(t, wait.PollUntilContextTimeout(ctx, 3*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		var deploy appsv1.Deployment
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "evict-app", Namespace: ns}, &deploy); err != nil {
			return false, nil
		}
		t.Logf("post-eviction ReadyReplicas=%d", deploy.Status.ReadyReplicas)
		return deploy.Status.ReadyReplicas >= 1, nil
	}), "Deployment must keep at least one ready replica after eviction")
}

func resizePendingReason(pod *corev1.Pod) string {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodResizePending && c.Status == corev1.ConditionTrue {
			return c.Reason
		}
	}
	return ""
}

func restorePodCPURequest(t *testing.T, podName, namespace, cpu string) {
	t.Helper()
	qty, err := resource.ParseQuantity(cpu)
	if err != nil {
		t.Logf("restore %s/%s: parse %s: %v", namespace, podName, cpu, err)
		return
	}
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		pod, getErr := clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
		if getErr != nil {
			return getErr
		}
		for i := range pod.Spec.Containers {
			if pod.Spec.Containers[i].Name != "app" {
				continue
			}
			if pod.Spec.Containers[i].Resources.Requests == nil {
				pod.Spec.Containers[i].Resources.Requests = corev1.ResourceList{}
			}
			pod.Spec.Containers[i].Resources.Requests[corev1.ResourceCPU] = qty
		}
		_, updErr := clientset.CoreV1().Pods(namespace).UpdateResize(ctx, pod.Name, pod, metav1.UpdateOptions{})
		return updErr
	})
	if err != nil {
		t.Logf("restore %s/%s CPU %s: %v", namespace, podName, cpu, err)
	}
}

func TestE2E_RecommendMode_KeepsRecommendationsWithoutLivePods(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("nopods")
	createNamespace(t, ns)

	// Create a deployment so Prometheus collects metrics.
	createDeployment(t, "nopods-app", ns, "250m", "256Mi", 1)
	waitForDeploymentReady(t, "nopods-app", ns, deployReadyTimeout)

	createPolicy(t, "nopods-policy", ns, "nopods-app", attunev1alpha1.UpdateTypeRecommend)
	waitForPolicyDiscovered(t, "nopods-policy", ns, 2*time.Minute)

	// Wait until recommendations appear.
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 5*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
		var p attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "nopods-policy", Namespace: ns}, &p); err != nil {
			return false, nil
		}
		return p.Status.Workloads.WithRecommendations > 0 && len(p.Status.Recommendations) > 0, nil
	}))

	var beforeScale attunev1alpha1.AttunePolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "nopods-policy", Namespace: ns}, &beforeScale))
	require.NotEmpty(t, beforeScale.Status.Recommendations)

	// Scale the deployment to 0 so no live pods remain.
	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var deploy appsv1.Deployment
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "nopods-app", Namespace: ns}, &deploy); err != nil {
			return err
		}
		deploy.Spec.Replicas = int32Ptr(0)
		return k8sClient.Update(ctx, &deploy)
	}))

	// Wait for pods to terminate.
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 3*time.Second, 60*time.Second, true, func(ctx context.Context) (bool, error) {
		var podList corev1.PodList
		if err := k8sClient.List(ctx, &podList, client.InNamespace(ns), client.MatchingLabels{"app": "nopods-app"}); err != nil {
			return false, nil
		}
		return len(podList.Items) == 0, nil
	}))

	forcePolicyReconcile(t, "nopods-policy", ns, 45*time.Second)

	var final attunev1alpha1.AttunePolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "nopods-policy", Namespace: ns}, &final))
	assert.Equal(t, int32(1), final.Status.Workloads.Discovered,
		"deployment with 0 replicas should still be discovered")
	assert.Greater(t, final.Status.Workloads.WithRecommendations, int32(0),
		"historical recommendations should remain available even without live pods")
	require.NotEmpty(t, final.Status.Recommendations,
		"recommendations should still be surfaced after the workload scales to zero")
	assert.Equal(t, beforeScale.Status.Workloads.WithRecommendations, final.Status.Workloads.WithRecommendations,
		"reconcile without live pods should keep the same number of surfaced recommendations")
	require.Len(t, final.Status.Recommendations, len(beforeScale.Status.Recommendations),
		"reconcile without live pods should keep surfaced recommendations for the discovered workload")

	// Zero out LastUpdated to avoid flaky timestamp comparisons.
	for i := range beforeScale.Status.Recommendations {
		for j := range beforeScale.Status.Recommendations[i].Containers {
			beforeScale.Status.Recommendations[i].Containers[j].LastUpdated = metav1.Time{}
		}
	}
	for i := range final.Status.Recommendations {
		for j := range final.Status.Recommendations[i].Containers {
			final.Status.Recommendations[i].Containers[j].LastUpdated = metav1.Time{}
		}
	}

	// The history window keeps advancing after scale-to-zero, so the exact
	// recommendation values may legitimately change on the next reconcile. The
	// contract here is that the same workload and container remain surfaced with
	// current template resources and explanation details.
	beforeRec := beforeScale.Status.Recommendations[0]
	finalRec := final.Status.Recommendations[0]
	assert.Equal(t, beforeRec.Workload, finalRec.Workload,
		"recommendation should still belong to the scaled-to-zero workload")
	assert.Equal(t, beforeRec.Kind, finalRec.Kind,
		"recommendation should preserve workload kind")
	require.Len(t, finalRec.Containers, len(beforeRec.Containers),
		"recommendation should still include the discovered containers")
	assert.Equal(t, beforeRec.Containers[0].Name, finalRec.Containers[0].Name,
		"recommendation should still target the same container")
	assert.Equal(t, beforeRec.Containers[0].Current, finalRec.Containers[0].Current,
		"scale-to-zero should not change the workload template resources")
	assert.Greater(t, finalRec.Containers[0].DataPoints, int32(0),
		"historical Prometheus samples should continue to back the retained recommendation")
	assert.NotNil(t, finalRec.Containers[0].Explanation,
		"retained recommendation should keep estimator details for explain output")
	assert.Equal(t, int32(0), final.Status.Workloads.Resized,
		"recommend mode should not resize anything")
}

func TestE2E_BearerToken_SecretRotation(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("rotate")
	createNamespace(t, ns)

	// Create a Secret with initial bearer token.
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "rotate-token", Namespace: ns},
		Data:       map[string][]byte{"token": []byte("initial-token")},
	}
	require.NoError(t, k8sClient.Create(ctx, secret))

	createDeployment(t, "rotate-app", ns, "250m", "256Mi", 1)
	waitForDeploymentReady(t, "rotate-app", ns, deployReadyTimeout)

	deployName := "rotate-app"
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "rotate-policy", Namespace: ns},
		Spec: attunev1alpha1.AttunePolicySpec{
			TargetRef: attunev1alpha1.TargetRef{Kind: "Deployment", Name: &deployName},
			MetricsSource: attunev1alpha1.MetricsSource{
				Prometheus: &attunev1alpha1.PrometheusConfig{
					Address: promAddr,
					BearerTokenSecret: &attunev1alpha1.SecretKeyRef{
						Name: "rotate-token",
						Key:  "token",
					},
				},
				MinimumDataPoints: int32Ptr(1),
				HistoryWindow:     &metav1.Duration{Duration: time.Hour},
				QueryStep:         &metav1.Duration{Duration: 30 * time.Second},
				RateWindow:        &metav1.Duration{Duration: 5 * time.Minute},
			},
			CPU:    attunev1alpha1.ResourceConfig{Percentile: 95, Overhead: "20"},
			Memory: attunev1alpha1.ResourceConfig{Percentile: 99, Overhead: "30"},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type:     attunev1alpha1.UpdateTypeRecommend,
				Cooldown: &metav1.Duration{Duration: time.Minute},
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, policy))

	// Wait for initial discovery with the first token.
	waitForPolicyDiscovered(t, "rotate-policy", ns, 2*time.Minute)

	var p1 attunev1alpha1.AttunePolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "rotate-policy", Namespace: ns}, &p1))
	assert.Equal(t, int32(1), p1.Status.Workloads.Discovered,
		"policy should discover workloads with initial token")

	// Rotate the bearer token.
	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var s corev1.Secret
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "rotate-token", Namespace: ns}, &s); err != nil {
			return err
		}
		s.Data["token"] = []byte("rotated-token")
		return k8sClient.Update(ctx, &s)
	}))

	// Prometheus doesn't enforce auth, so both tokens work. The key assertion
	// is that the reconcile succeeds (no MetricsUnavailable condition)
	// and workloads are still discovered after a fresh reconcile.
	forcePolicyReconcile(t, "rotate-policy", ns, 45*time.Second)

	var p2 attunev1alpha1.AttunePolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "rotate-policy", Namespace: ns}, &p2))
	assert.Equal(t, int32(1), p2.Status.Workloads.Discovered,
		"policy should continue discovering workloads after token rotation")

	// Verify no MetricsUnavailable condition set.
	for _, c := range p2.Status.Conditions {
		if c.Type == "Ready" {
			assert.False(t, attunev1alpha1.IsMetricsUnavailable(c.Reason),
				"reconcile should succeed after token rotation, not show MetricsUnavailable")
		}
	}
}

func TestE2E_OOMKill_TriggersRevert(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("oom")
	createNamespace(t, ns)

	// Phase 1: Deploy with sleep so the operator can resize first.
	// Guaranteed QoS + NotRequired memory: before Kubernetes 1.34 an in-place
	// memory limit decrease is clamped, then the request is raised back for
	// Guaranteed, so a memory-only resize is a no-op. Nightly #492 failed when
	// CPU PromQL was empty (rate[30s]) so only the memory path ran. Fix: rateWindow 5m +
	// hold memory at 64Mi (allowDecrease=false, minAllowed=64Mi) so the first
	// resize is a CPU change.
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "oom-app",
			Namespace: ns,
			Labels:    map[string]string{"app": "oom-app"},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "oom-app"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "oom-app"}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:    "app",
						Image:   stressNGImage,
						Command: []string{"/stress-ng", "--sleep", "1", "--timeout", "3600"},
						ResizePolicy: []corev1.ContainerResizePolicy{
							{ResourceName: corev1.ResourceCPU, RestartPolicy: corev1.NotRequired},
							// NotRequired so the memory resize is applied in-place
							// without killing the container. RestartContainer causes
							// resize-induced restarts that (a) kill the exec'd stressor
							// before it can OOM and (b) overwrite LastTerminationState
							// so the OOMKill evidence is lost by subsequent restarts.
							{ResourceName: corev1.ResourceMemory, RestartPolicy: corev1.NotRequired},
						},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("500m"),
								corev1.ResourceMemory: resource.MustParse("64Mi"),
							},
							Limits: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("500m"),
								corev1.ResourceMemory: resource.MustParse("64Mi"),
							},
						},
					}},
				},
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, deploy))
	waitForDeploymentReady(t, "oom-app", ns, 120*time.Second)

	controlledValues := attunev1alpha1.ControlledRequestsAndLimits
	deployName := "oom-app"
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "oom-policy", Namespace: ns},
		Spec: attunev1alpha1.AttunePolicySpec{
			TargetRef: attunev1alpha1.TargetRef{Kind: "Deployment", Name: &deployName},
			MetricsSource: attunev1alpha1.MetricsSource{
				Prometheus:        &attunev1alpha1.PrometheusConfig{Address: promAddr},
				MinimumDataPoints: int32Ptr(1),
				HistoryWindow:     &metav1.Duration{Duration: time.Hour},
				QueryStep:         &metav1.Duration{Duration: 15 * time.Second},
				// Short window so sleep-only stress-ng yields a low CPU rec
				// under parallel load (nightly #509: rec stayed 500m==current).
				RateWindow: &metav1.Duration{Duration: time.Minute},
			},
			CPU: attunev1alpha1.ResourceConfig{
				Percentile:       95,
				Overhead:         "20",
				ControlledValues: &controlledValues,
				MinAllowed:       quantityPtr("50m"),
				// Cap below the 500m Guaranteed start so the first resize is
				// always a decrease even if metrics are noisy or equal-current.
				MaxAllowed:       quantityPtr("250m"),
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile: 99,
				Overhead:   "0",
				// Hold memory at 64Mi for the OOM phase. allowDecrease is false
				// and minAllowed equals maxAllowed, so memory cannot move.
				AllowDecrease:    boolPtr(false),
				ControlledValues: &controlledValues,
				MinAllowed:       quantityPtr("64Mi"),
				MaxAllowed:       quantityPtr("64Mi"),
				MaxChangePercent: int32Ptr(100),
			},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type:       attunev1alpha1.UpdateTypeAuto,
				Cooldown:   &metav1.Duration{Duration: time.Minute},
				AutoRevert: boolPtr(true),
				// Short observation period so the safety monitor checks
				// quickly after OOMKill instead of waiting the 5m default.
				Canary: &attunev1alpha1.CanaryConfig{
					Percentage:        1, // minimum required by CRD; ignored in Auto mode
					ObservationPeriod: metav1.Duration{Duration: time.Minute},
				},
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, policy))

	// First resize must be a CPU decrease (memory pinned at 64Mi).
	waitForLiveCPUDecrease(t, "oom-policy", ns, "oom-app", resource.MustParse("500m"), 4*time.Minute,
		"policy oom-policy: timed out waiting for CPU decrease before OOM phase")

	waitForDeploymentReady(t, "oom-app", ns, 120*time.Second)

	// Phase 2: Exec into the running pod to trigger OOM. Using exec keeps the
	// same pod (no deployment rollout), so the safety monitor can correlate the
	// OOMKill with its resize record.
	var podList corev1.PodList
	require.NoError(t, k8sClient.List(ctx, &podList, client.InNamespace(ns), client.MatchingLabels{"app": "oom-app"}))
	require.Len(t, podList.Items, 1, "expected exactly one oom-app pod")
	podName := podList.Items[0].Name
	t.Logf("Exec'ing OOM stressor into pod %s", podName)

	go func() {
		req := clientset.CoreV1().RESTClient().Post().
			Resource("pods").
			Namespace(ns).
			Name(podName).
			SubResource("exec").
			VersionedParams(&corev1.PodExecOptions{
				Container: "app",
				Command:   []string{"/stress-ng", "--vm", "1", "--vm-bytes", "1G", "--timeout", "120"},
				Stdout:    true,
				Stderr:    true,
			}, scheme.ParameterCodec)
		exec, err := remotecommand.NewSPDYExecutor(restConfig, "POST", req.URL())
		if err != nil {
			t.Logf("exec setup error (expected if container dies): %v", err)
			return
		}
		// StreamWithContext will fail when the container is OOMKilled; that's expected.
		_ = exec.StreamWithContext(ctx, remotecommand.StreamOptions{
			Stdout: io.Discard,
			Stderr: io.Discard,
		})
	}()

	// Phase 3: Wait for OOMKilled to appear in pod status.
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 5*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
		var pods corev1.PodList
		if err := k8sClient.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{"app": "oom-app"}); err != nil {
			return false, nil
		}
		for _, pod := range pods.Items {
			for _, cs := range pod.Status.ContainerStatuses {
				if cs.LastTerminationState.Terminated != nil && cs.LastTerminationState.Terminated.Reason == "OOMKilled" {
					t.Logf("OOMKill detected on pod %s (last termination)", pod.Name)
					return true, nil
				}
				if cs.State.Terminated != nil && cs.State.Terminated.Reason == "OOMKilled" {
					t.Logf("OOMKill detected on pod %s (current state)", pod.Name)
					return true, nil
				}
			}
		}
		return false, nil
	}), "timed out waiting for OOMKill")

	// Phase 4: Wait for an OOMKill Reverted history row (not any revert).
	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		var p attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "oom-policy", Namespace: ns}, &p); err != nil {
			return false, nil
		}
		for _, h := range p.Status.ResizeHistory {
			if h.Result == attunev1alpha1.ResizeResultReverted &&
				(h.Reason == "oomkill" || strings.Contains(strings.ToLower(h.Reason), "oom")) {
				t.Logf("OOM revert detected: workload=%s container=%s reason=%s",
					h.Workload, h.Container, h.Reason)
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		logOOMKillRevertState(t, "oom-policy", ns, "oom-app")
	}
	require.NoError(t, err, "timed out waiting for OOMKill Reverted history")

	// Pause so Auto cannot immediately re-decrease (cooldown is 1m, but pause
	// is the hard stop). Then require live requests back at pre-resize values.
	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var p attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "oom-policy", Namespace: ns}, &p); err != nil {
			return err
		}
		p.Spec.Paused = boolPtr(true)
		return k8sClient.Update(ctx, &p)
	}))

	origCPU := resource.MustParse("500m")
	origMem := resource.MustParse("64Mi")
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 3*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		var pods corev1.PodList
		if err := k8sClient.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{"app": "oom-app"}); err != nil {
			return false, nil
		}
		for _, pod := range pods.Items {
			if pod.Status.Phase != corev1.PodRunning {
				continue
			}
			for _, c := range pod.Spec.Containers {
				if c.Name != "app" {
					continue
				}
				cpu := c.Resources.Requests.Cpu()
				mem := c.Resources.Requests.Memory()
				if cpu != nil && mem != nil &&
					cpu.Cmp(origCPU) == 0 && mem.Cmp(origMem) == 0 {
					t.Logf("live resources restored on %s: cpu=%s mem=%s",
						pod.Name, cpu.String(), mem.String())
					return true, nil
				}
				t.Logf("waiting for restore on %s: cpu=%s mem=%s (want %s/%s)",
					pod.Name, cpu, mem, origCPU.String(), origMem.String())
			}
		}
		return false, nil
	}), "timed out waiting for OOMKill revert to restore live pod resources")

	var finalPolicy attunev1alpha1.AttunePolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "oom-policy", Namespace: ns}, &finalPolicy))
	hasOOMRevert := false
	for i, h := range finalPolicy.Status.ResizeHistory {
		t.Logf("  [%d] workload=%s container=%s resource=%s result=%s reason=%s",
			i, h.Workload, h.Container, h.Resource, h.Result, h.Reason)
		if h.Result == attunev1alpha1.ResizeResultReverted &&
			(h.Reason == "oomkill" || strings.Contains(strings.ToLower(h.Reason), "oom")) {
			hasOOMRevert = true
		}
	}
	assert.True(t, hasOOMRevert, "resize history should contain an OOMKill Reverted entry")
}

func TestE2E_MultiReplica_ProgressiveResize(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("multi-rep")
	createNamespace(t, ns)
	createDeployment(t, "multi-rep-app", ns, "250m", "256Mi", 3)
	waitForDeploymentReady(t, "multi-rep-app", ns, 120*time.Second)

	deployName := "multi-rep-app"
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "multi-rep-policy", Namespace: ns},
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
				MinAllowed:       quantityPtr("50m"),
				MaxAllowed:       quantityPtr("100m"),
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:       99,
				Overhead:         "30",
				AllowDecrease:    boolPtr(true),
				MinAllowed:       quantityPtr("64Mi"),
				MaxAllowed:       quantityPtr("8Gi"),
				MaxChangePercent: int32Ptr(100),
			},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type:                 attunev1alpha1.UpdateTypeAuto,
				Cooldown:             &metav1.Duration{Duration: time.Minute},
				MaxConcurrentResizes: 1,
				AutoRevert:           boolPtr(true),
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, policy))

	origCPU := resource.MustParse("250m")
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		var pods corev1.PodList
		if err := k8sClient.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{"app": "multi-rep-app"}); err != nil {
			return false, nil
		}
		decreased := 0
		for _, pod := range pods.Items {
			if pod.Status.Phase != corev1.PodRunning {
				continue
			}
			for _, c := range pod.Spec.Containers {
				if c.Name != "app" {
					continue
				}
				cpu := c.Resources.Requests.Cpu()
				if cpu != nil && cpu.Cmp(origCPU) < 0 {
					decreased++
				}
			}
		}
		t.Logf("progressive resize: %d/3 pods decreased from 250m", decreased)
		return decreased == 3, nil
	}), "all 3 replicas should eventually decrease; in-flight maxConcurrentResizes is unit-tested")

	var deploy appsv1.Deployment
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "multi-rep-app", Namespace: ns}, &deploy))
	assert.Equal(t, int32(3), deploy.Status.ReadyReplicas,
		"all replicas must stay ready after progressive resize")
}

func TestE2E_GuaranteedQoS_RequestsAndLimits(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("qos")
	createNamespace(t, ns)

	// Guaranteed QoS: requests = limits. Use moderate initial resources to
	// avoid starving the k3d node (2000m was too large, causing timeouts).
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "qos-app", Namespace: ns, Labels: map[string]string{"app": "qos-app"}},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "qos-app"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "qos-app"}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "app",
						Image: "registry.k8s.io/pause:3.9",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("250m"),
								corev1.ResourceMemory: resource.MustParse("256Mi"),
							},
							Limits: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("250m"),
								corev1.ResourceMemory: resource.MustParse("256Mi"),
							},
						},
					}},
				},
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, deploy))
	waitForDeploymentReady(t, "qos-app", ns, deployReadyTimeout)

	controlledBoth := attunev1alpha1.ControlledRequestsAndLimits
	deployName := "qos-app"
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "qos-policy", Namespace: ns},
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
				ControlledValues: &controlledBoth,
				MinAllowed:       quantityPtr("50m"),
				MaxAllowed:       quantityPtr("100m"),
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:       99,
				Overhead:         "30",
				AllowDecrease:    boolPtr(true),
				ControlledValues: &controlledBoth,
				MinAllowed:       quantityPtr("64Mi"),
				MaxAllowed:       quantityPtr("8Gi"),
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

	// Guaranteed QoS with memory resize forces a container restart, so allow
	// extra time for the resize + restart + readiness cycle.
	origCPU := resource.MustParse("250m")
	waitForLiveCPUDecrease(t, "qos-policy", ns, "qos-app", origCPU, 6*time.Minute,
		"Guaranteed QoS idle pause should decrease CPU below start")
	waitForDeploymentReady(t, "qos-app", ns, 120*time.Second)

	var podList corev1.PodList
	require.NoError(t, k8sClient.List(ctx, &podList, client.InNamespace(ns), client.MatchingLabels{"app": "qos-app"}))
	require.NotEmpty(t, podList.Items)
	c := podList.Items[0].Spec.Containers[0]

	// Requests and limits should still match (Guaranteed QoS preserved).
	assert.Equal(t, c.Resources.Requests.Cpu().MilliValue(), c.Resources.Limits.Cpu().MilliValue(),
		"CPU requests and limits should match after resize (Guaranteed QoS)")
	assert.Equal(t, c.Resources.Requests.Memory().Value(), c.Resources.Limits.Memory().Value(),
		"memory requests and limits should match after resize (Guaranteed QoS)")
	assert.Less(t, c.Resources.Requests.Cpu().MilliValue(), origCPU.MilliValue(),
		"CPU should decrease from start, got %s", c.Resources.Requests.Cpu().String())
}

func TestE2E_LabelSelector_MultipleWorkloads(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("selector")
	createNamespace(t, ns)

	// Two matching deployments.
	for _, name := range []string{"api-svc", "worker-svc"} {
		deploy := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{"app": name, "team": "platform"}},
			Spec: appsv1.DeploymentSpec{
				Replicas: int32Ptr(1),
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name, "team": "platform"}},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{
						Name: "app", Image: "registry.k8s.io/pause:3.9",
						Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("250m"), corev1.ResourceMemory: resource.MustParse("256Mi"),
						}},
					}}},
				},
			},
		}
		require.NoError(t, k8sClient.Create(ctx, deploy))
	}
	// One non-matching deployment.
	createDeployment(t, "unrelated-svc", ns, "100m", "128Mi", 1)
	waitForDeploymentReady(t, "api-svc", ns, deployReadyTimeout)
	waitForDeploymentReady(t, "worker-svc", ns, deployReadyTimeout)
	waitForDeploymentReady(t, "unrelated-svc", ns, deployReadyTimeout)

	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "selector-policy", Namespace: ns},
		Spec: attunev1alpha1.AttunePolicySpec{
			TargetRef: attunev1alpha1.TargetRef{
				Kind:     "Deployment",
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "platform"}},
			},
			MetricsSource: attunev1alpha1.MetricsSource{
				Prometheus:        &attunev1alpha1.PrometheusConfig{Address: promAddr},
				MinimumDataPoints: int32Ptr(1),
				HistoryWindow:     &metav1.Duration{Duration: time.Hour},
				QueryStep:         &metav1.Duration{Duration: 30 * time.Second},
				RateWindow:        &metav1.Duration{Duration: 5 * time.Minute},
			},
			CPU:    attunev1alpha1.ResourceConfig{Percentile: 95, Overhead: "20"},
			Memory: attunev1alpha1.ResourceConfig{Percentile: 99, Overhead: "30"},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type: attunev1alpha1.UpdateTypeRecommend, Cooldown: &metav1.Duration{Duration: time.Minute},
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, policy))

	waitForPolicyDiscovered(t, "selector-policy", ns, 2*time.Minute)

	var p attunev1alpha1.AttunePolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "selector-policy", Namespace: ns}, &p))
	assert.Equal(t, int32(2), p.Status.Workloads.Discovered,
		"selector should discover exactly the 2 matching deployments")
}

func TestE2E_PolicyDeletion_CleansUpAnnotations(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("cleanup")
	createNamespace(t, ns)
	createDeployment(t, "cleanup-app", ns, "250m", "256Mi", 1)
	waitForDeploymentReady(t, "cleanup-app", ns, deployReadyTimeout)

	policy := createPolicy(t, "cleanup-policy", ns, "cleanup-app", attunev1alpha1.UpdateTypeAuto)

	// Wait for resize so tracking annotations are set on the pod.
	waitForResize(t, "cleanup-policy", ns, 3*time.Minute)

	// Verify annotations exist before deletion.
	var podsBefore corev1.PodList
	require.NoError(t, k8sClient.List(ctx, &podsBefore, client.InNamespace(ns), client.MatchingLabels{"app": "cleanup-app"}))
	require.NotEmpty(t, podsBefore.Items)
	assert.Contains(t, podsBefore.Items[0].Labels, "attune.io/tracked",
		"pod should have tracking label before policy deletion")

	// Delete the policy.
	require.NoError(t, k8sClient.Delete(ctx, policy))

	// Wait for the finalizer to complete (policy fully gone).
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 3*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		var p attunev1alpha1.AttunePolicy
		err := k8sClient.Get(ctx, types.NamespacedName{Name: "cleanup-policy", Namespace: ns}, &p)
		return err != nil, nil // gone when Get fails
	}), "timed out waiting for policy deletion")

	// Verify tracking annotations and labels are cleaned up from the pod.
	var podsAfter corev1.PodList
	require.NoError(t, k8sClient.List(ctx, &podsAfter, client.InNamespace(ns), client.MatchingLabels{"app": "cleanup-app"}))
	require.NotEmpty(t, podsAfter.Items)
	pod := podsAfter.Items[0]
	assert.NotContains(t, pod.Labels, "attune.io/tracked",
		"tracking label should be removed after policy deletion")
	assert.NotContains(t, pod.Annotations, "attune.io/policy",
		"policy annotation should be removed after policy deletion")
}

func TestE2E_ScaleUp_NewReplicasGetResized(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("scaleup")
	createNamespace(t, ns)
	createDeployment(t, "scaleup-app", ns, "500m", "256Mi", 1)
	waitForDeploymentReady(t, "scaleup-app", ns, deployReadyTimeout)

	// Pin MaxAllowed below start so a load spike to 1 cannot count as resized.
	deployName := "scaleup-app"
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "scaleup-policy", Namespace: ns},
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
				MinAllowed:       quantityPtr("50m"),
				MaxAllowed:       quantityPtr("250m"),
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:       99,
				Overhead:         "30",
				AllowDecrease:    boolPtr(true),
				MinAllowed:       quantityPtr("64Mi"),
				MaxAllowed:       quantityPtr("8Gi"),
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
	waitForResize(t, "scaleup-policy", ns, 5*time.Minute)

	// Scale up to 2 replicas.
	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var deploy appsv1.Deployment
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "scaleup-app", Namespace: ns}, &deploy); err != nil {
			return err
		}
		deploy.Spec.Replicas = int32Ptr(2)
		return k8sClient.Update(ctx, &deploy)
	}))
	waitForDeploymentReady(t, "scaleup-app", ns, 120*time.Second)

	// Force a reconcile so the operator sees the new pod.
	forcePolicyReconcile(t, "scaleup-policy", ns, 2*time.Minute)

	// Wait for both replicas to decrease below start. Re-bump the policy
	// periodically: under parallel E2E load the new replica can miss a
	// single reconcile window (cooldown / InsufficientData).
	origCPU := resource.MustParse("500m")
	lastForce := time.Now()
	lastDiag := time.Time{}
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 5*time.Second, 4*time.Minute, true, func(ctx context.Context) (bool, error) {
		if time.Since(lastForce) > 45*time.Second {
			touchPolicySpec(t, "scaleup-policy", ns)
			lastForce = time.Now()
		}
		pods, err := clientset.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{
			LabelSelector: "app=scaleup-app",
		})
		if err != nil {
			return false, nil
		}
		resizedCount := 0
		running := 0
		for i := range pods.Items {
			pod := &pods.Items[i]
			if pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil {
				continue
			}
			running++
			for _, c := range pod.Spec.Containers {
				if c.Name != "app" {
					continue
				}
				cpu := c.Resources.Requests.Cpu()
				if cpu != nil && cpu.Cmp(origCPU) < 0 {
					resizedCount++
				}
			}
		}
		if time.Since(lastDiag) > 30*time.Second {
			lastDiag = time.Now()
			for _, pod := range pods.Items {
				for _, c := range pod.Spec.Containers {
					if c.Name == "app" {
						t.Logf("scaleup pod %s phase=%s cpu=%s", pod.Name, pod.Status.Phase, c.Resources.Requests.Cpu().String())
					}
				}
			}
			t.Logf("scaleup progress: running=%d resized=%d", running, resizedCount)
		}
		return running >= 2 && resizedCount >= 2, nil
	}), "both replicas should eventually decrease below start")
}

func TestE2E_ConcurrentPolicies_SameNamespace(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("concurrent")
	createNamespace(t, ns)
	createDeployment(t, "api-app", ns, "250m", "256Mi", 1)
	createDeployment(t, "worker-app", ns, "250m", "256Mi", 1)
	waitForDeploymentReady(t, "api-app", ns, deployReadyTimeout)
	waitForDeploymentReady(t, "worker-app", ns, deployReadyTimeout)

	createPolicy(t, "api-policy", ns, "api-app", attunev1alpha1.UpdateTypeRecommend)
	createPolicy(t, "worker-policy", ns, "worker-app", attunev1alpha1.UpdateTypeRecommend)

	// Wait for recommendations (not just discovery) so we can assert workload names.
	waitForRecommendations := func(policyName string) {
		t.Helper()
		require.NoError(t, wait.PollUntilContextTimeout(ctx, 5*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
			var p attunev1alpha1.AttunePolicy
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: policyName, Namespace: ns}, &p); err != nil {
				return false, nil
			}
			return len(p.Status.Recommendations) > 0, nil
		}), "timed out waiting for recommendations on %s", policyName)
	}
	waitForRecommendations("api-policy")
	waitForRecommendations("worker-policy")

	// Verify each policy sees only its own workload.
	var apiPolicy attunev1alpha1.AttunePolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "api-policy", Namespace: ns}, &apiPolicy))
	assert.Equal(t, int32(1), apiPolicy.Status.Workloads.Discovered)
	require.NotEmpty(t, apiPolicy.Status.Recommendations, "api-policy should have recommendations")
	assert.Equal(t, "api-app", apiPolicy.Status.Recommendations[0].Workload)

	var workerPolicy attunev1alpha1.AttunePolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "worker-policy", Namespace: ns}, &workerPolicy))
	assert.Equal(t, int32(1), workerPolicy.Status.Workloads.Discovered)
	require.NotEmpty(t, workerPolicy.Status.Recommendations, "worker-policy should have recommendations")
	assert.Equal(t, "worker-app", workerPolicy.Status.Recommendations[0].Workload)
}

func TestE2E_MemoryAllowDecreaseFalse(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("nodecrease")
	createNamespace(t, ns)

	// Overprovisioned so pause metrics produce a CPU decrease once rate() has
	// data (rateWindow 5m). Memory allowDecrease defaults false: when CPU
	// PromQL is empty, both resources stay put and waitForResize hangs (#492).
	createDeployment(t, "nodecrease-app", ns, "500m", "256Mi", 1)
	waitForDeploymentReady(t, "nodecrease-app", ns, deployReadyTimeout)

	deployName := "nodecrease-app"
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "nodecrease-policy", Namespace: ns},
		Spec: attunev1alpha1.AttunePolicySpec{
			TargetRef: attunev1alpha1.TargetRef{Kind: "Deployment", Name: &deployName},
			MetricsSource: attunev1alpha1.MetricsSource{
				Prometheus:        &attunev1alpha1.PrometheusConfig{Address: promAddr},
				MinimumDataPoints: int32Ptr(1),
				HistoryWindow:     &metav1.Duration{Duration: time.Hour},
				QueryStep:         &metav1.Duration{Duration: 15 * time.Second},
				// Short rate window so rate() has samples sooner under parallel
				// E2E load (nightly MemoryAllowDecrease 4m timeouts on 1.32/1.35).
				RateWindow: &metav1.Duration{Duration: time.Minute},
			},
			CPU: attunev1alpha1.ResourceConfig{
				Percentile: 95,
				Overhead:   "20",
				MinAllowed: quantityPtr("50m"),
				// Cap below the 500m start request so a concurrent-load metric
				// spike cannot resize *up* to 1 CPU (1000m). CI saw resized=1
				// with live cpu=1 while this wait still demanded a decrease.
				MaxAllowed:       quantityPtr("250m"),
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile: 99,
				Overhead:   "30",
				// AllowDecrease intentionally NOT set (nil), so the default false applies.
				MinAllowed:       quantityPtr("64Mi"),
				MaxAllowed:       quantityPtr("8Gi"),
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

	// Wait for a live CPU decrease. Status Resized alone is not enough: a
	// memory-only no-op path can race, and rec-only readiness does not mean
	// UpdateResize applied yet (#492).
	origCPU := resource.MustParse("500m")
	origMem := resource.MustParse("256Mi")
	waitForLiveCPUDecrease(t, "nodecrease-policy", ns, "nodecrease-app", origCPU, 6*time.Minute,
		"timed out waiting for live CPU decrease with memory allowDecrease default false")

	var podList corev1.PodList
	require.NoError(t, k8sClient.List(ctx, &podList, client.InNamespace(ns), client.MatchingLabels{"app": "nodecrease-app"}))
	require.NotEmpty(t, podList.Items)
	c := podList.Items[0].Spec.Containers[0]

	assert.GreaterOrEqual(t, c.Resources.Requests.Memory().Value(), origMem.Value(),
		"memory should not decrease when allowDecrease is nil (default false), got %s", c.Resources.Requests.Memory().String())
	assert.True(t, c.Resources.Requests.Cpu().Cmp(origCPU) < 0,
		"CPU should decrease while memory is held, got cpu=%s", c.Resources.Requests.Cpu().String())
}

func TestE2E_MultiContainer_SequentialResize(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("multiresz")
	createNamespace(t, ns)

	// Two containers, both eligible for resize (no excludedContainers).
	// Both start with 250m CPU (kept under 300m to reduce scheduling pressure).
	// The operator should resize both sequentially, each UpdateResize call
	// bumping resourceVersion. The *pod = *freshPod propagation (PR #412)
	// ensures the second resize uses the fresh resourceVersion from the first.
	// Without it, the second UpdateResize would fail with a conflict on a
	// real API server (kubefake doesn't validate resourceVersion).
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "multi-resize-app",
			Namespace: ns,
			Labels:    map[string]string{"app": "multi-resize-app"},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "multi-resize-app"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "multi-resize-app"}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "web",
							Image: "registry.k8s.io/pause:3.9",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("250m"),
									corev1.ResourceMemory: resource.MustParse("256Mi"),
								},
							},
						},
						{
							Name:  "worker",
							Image: "registry.k8s.io/pause:3.9",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("250m"),
									corev1.ResourceMemory: resource.MustParse("256Mi"),
								},
							},
						},
					},
				},
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, deploy))
	waitForDeploymentReady(t, "multi-resize-app", ns, deployReadyTimeout)

	deployName := "multi-resize-app"
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "multi-resize-policy", Namespace: ns},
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
				MinAllowed:       quantityPtr("50m"),
				MaxAllowed:       quantityPtr("100m"),
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:       99,
				Overhead:         "30",
				AllowDecrease:    boolPtr(true),
				MinAllowed:       quantityPtr("64Mi"),
				MaxAllowed:       quantityPtr("8Gi"),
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

	// Workloads.Resized is per-workload, so waitForResize can return after
	// the first container. Poll the live pod spec until both decrease
	// (MaxAllowed 100m < 250m start).
	origCPU := resource.MustParse("250m")
	waitForNamedContainersCPUDecrease(t, "multi-resize-policy", ns, "multi-resize-app",
		[]string{"web", "worker"}, origCPU, 6*time.Minute,
		"both web and worker CPU should decrease; sequential UpdateResize requires fresh resourceVersion")

	pods, err := clientset.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{
		LabelSelector: "app=multi-resize-app",
	})
	require.NoError(t, err)
	require.NotEmpty(t, pods.Items)
	var pod *corev1.Pod
	for i := range pods.Items {
		if pods.Items[i].DeletionTimestamp == nil {
			pod = &pods.Items[i]
			break
		}
	}
	require.NotNil(t, pod, "expected a non-deleting pod")

	// Verify resize history records both containers.
	var p attunev1alpha1.AttunePolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "multi-resize-policy", Namespace: ns}, &p))
	historyContainers := make(map[string]bool)
	for _, h := range p.Status.ResizeHistory {
		historyContainers[h.Container] = true
		t.Logf("history: workload=%s container=%s resource=%s result=%s",
			h.Workload, h.Container, h.Resource, h.Result)
	}
	assert.True(t, historyContainers["web"],
		"resize history should include web container")
	assert.True(t, historyContainers["worker"],
		"resize history should include worker container")

	// Verify pod annotations indicate resize tracking.
	assert.Contains(t, pod.Labels, "attune.io/tracked",
		"resized pod should have tracking label")
}

// TestE2E_MemoryLimitDecrease_VersionAware proves version-aware memory limit
// handling on a real API server:
//
//   - Policy: controlledValues=RequestsAndLimits, allowDecrease=true, oversized
//     initial Guaranteed memory limit (512Mi) on a near-idle pause pod.
//   - Kubernetes 1.34+: live memory limit decreases are allowed; Attune skips
//     the platform clamp so the limit drops with the recommendation.
//   - Kubernetes 1.33 and earlier: API rejects in-place limit decreases for
//     NotRequired; Attune clamps the limit, so the pod memory limit stays
//     at the initial value.
//
// Usage-floor flooring (limit raised above recent usage) stays unit-tested:
// pause pods report near-zero cgroup usage and cannot exercise that path.
func TestE2E_MemoryLimitDecrease_VersionAware(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("memlim")
	createNamespace(t, ns)

	sv, err := clientset.Discovery().ServerVersion()
	require.NoError(t, err)
	gitVersion := sv.GitVersion
	allowDecrease := resize.AllowsInPlaceMemoryLimitDecrease(gitVersion)
	t.Logf("cluster GitVersion=%s AllowsInPlaceMemoryLimitDecrease=%v", gitVersion, allowDecrease)

	// Guaranteed QoS: requests == limits. Oversize memory so the recommendation
	// (pause ≈ minAllowed 64Mi) is a clear decrease. CPU at 500m avoids the
	// pause-container change-filter dead zone so a resize is recorded even when
	// memory is platform-clamped before 1.34.
	const (
		appName    = "memlim-app"
		policyName = "memlim-policy"
		initCPU    = "500m"
		initMem    = "512Mi"
	)
	initMemQ := resource.MustParse(initMem)

	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      appName,
			Namespace: ns,
			Labels:    map[string]string{"app": appName},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": appName}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": appName}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "app",
						Image: "registry.k8s.io/pause:3.9",
						ResizePolicy: []corev1.ContainerResizePolicy{
							{ResourceName: corev1.ResourceCPU, RestartPolicy: corev1.NotRequired},
							{ResourceName: corev1.ResourceMemory, RestartPolicy: corev1.NotRequired},
						},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse(initCPU),
								corev1.ResourceMemory: initMemQ.DeepCopy(),
							},
							Limits: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse(initCPU),
								corev1.ResourceMemory: initMemQ.DeepCopy(),
							},
						},
					}},
				},
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, deploy))
	waitForDeploymentReady(t, appName, ns, 90*time.Second)

	controlled := attunev1alpha1.ControlledRequestsAndLimits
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
				AllowDecrease:    boolPtr(true),
				ControlledValues: &controlled,
				MinAllowed:       quantityPtr("50m"),
				MaxAllowed:       quantityPtr("4000m"),
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:       99,
				Overhead:         "30",
				AllowDecrease:    boolPtr(true),
				ControlledValues: &controlled,
				MinAllowed:       quantityPtr("64Mi"),
				// Pause confidence can recommend ~1Gi. Cap MaxAllowed below the
				// 512Mi start so a 1.33 clamp stays on the initial limit.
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

	// Recommendation should target a lower memory limit than the oversized start.
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 5*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
		var p attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: policyName, Namespace: ns}, &p); err != nil {
			return false, nil
		}
		for _, rec := range p.Status.Recommendations {
			for _, cr := range rec.Containers {
				if cr.Name != "app" {
					continue
				}
				recLim := cr.Recommended.MemoryLimit
				if recLim.IsZero() {
					// Some status paths only populate request; treat request as proxy.
					recLim = cr.Recommended.MemoryRequest
				}
				if !recLim.IsZero() && recLim.Cmp(initMemQ) < 0 {
					t.Logf("recommendation memory limit/request %s < initial %s", recLim.String(), initMem)
					return true, nil
				}
			}
		}
		return false, nil
	}), "expected a memory recommendation below %s", initMem)

	waitForResize(t, policyName, ns, 4*time.Minute)

	// Poll applied pod resources: CPU may move first; on 1.34+ memory limit
	// should drop; before 1.34 the platform clamp keeps the limit.
	var finalMemLim resource.Quantity
	var lastPodName string
	var lastMemReq resource.Quantity
	pollErr := wait.PollUntilContextTimeout(ctx, 3*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		var pods corev1.PodList
		if err := k8sClient.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{"app": appName}); err != nil {
			return false, nil
		}
		if len(pods.Items) == 0 {
			return false, nil
		}
		// Prefer a Running pod after any restart.
		var c *corev1.Container
		var podName string
		for i := range pods.Items {
			if pods.Items[i].DeletionTimestamp != nil {
				continue
			}
			for j := range pods.Items[i].Spec.Containers {
				if pods.Items[i].Spec.Containers[j].Name == "app" {
					c = &pods.Items[i].Spec.Containers[j]
					podName = pods.Items[i].Name
					break
				}
			}
			if c != nil {
				break
			}
		}
		if c == nil {
			return false, nil
		}
		lastPodName = podName
		if req := c.Resources.Requests.Memory(); req != nil && !req.IsZero() {
			lastMemReq = *req
		}
		lim := c.Resources.Limits.Memory()
		if lim == nil || lim.IsZero() {
			return false, nil
		}
		finalMemLim = *lim
		cpuReq := c.Resources.Requests.Cpu()
		cpuChanged := cpuReq != nil && cpuReq.Cmp(resource.MustParse(initCPU)) != 0
		memDecreased := lim.Cmp(initMemQ) < 0
		memUnchanged := lim.Cmp(initMemQ) == 0

		if allowDecrease {
			// 1.34+: need a real limit decrease.
			if memDecreased {
				return true, nil
			}
			// Keep waiting while resize is still converging.
			return false, nil
		}
		// Before 1.34: clamp keeps limit; accept once a resize applied (CPU change
		// or reconcile recorded) and limit is still at the initial value.
		if memUnchanged && cpuChanged {
			return true, nil
		}
		if memUnchanged {
			// Resize may only have touched memory request/limit clamp with
			// no CPU delta yet; check policy resized count.
			var p attunev1alpha1.AttunePolicy
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: policyName, Namespace: ns}, &p); err == nil {
				if p.Status.Workloads.Resized > 0 {
					return true, nil
				}
			}
		}
		return false, nil
	})
	if pollErr != nil {
		t.Logf("version-aware poll timeout: pod=%s request=%s limit=%s",
			lastPodName, lastMemReq.String(), finalMemLim.String())
	}
	require.NoError(t, pollErr, "timed out waiting for version-aware memory limit outcome (allowInPlace=%v, last request=%s last limit=%s)",
		allowDecrease, lastMemReq.String(), finalMemLim.String())

	t.Logf("final memory limit=%s initial=%s allowInPlaceDecrease=%v", finalMemLim.String(), initMem, allowDecrease)

	if allowDecrease {
		assert.True(t, finalMemLim.Cmp(initMemQ) < 0,
			"Kubernetes %s should allow in-place memory limit decrease: got limit %s, want < %s",
			gitVersion, finalMemLim.String(), initMem)
		// Still above policy minAllowed when the chain floors at 64Mi.
		minAllowed := resource.MustParse("64Mi")
		assert.GreaterOrEqual(t, finalMemLim.Value(), minAllowed.Value(),
			"decreased limit %s should not go below minAllowed 64Mi", finalMemLim.String())
	} else {
		assert.Equal(t, initMemQ.Value(), finalMemLim.Value(),
			"Kubernetes %s should clamp memory limit decreases: got limit %s, want still %s",
			gitVersion, finalMemLim.String(), initMem)
	}
}

// tryPatchPodResizePending sets PodResizePending with the given reason
// (Deferred or Infeasible). Kubelet may overwrite status; callers re-apply
// in a loop. Returns NotFound when the pod is already gone (evicted).
func tryPatchPodResizePending(t *testing.T, podName, namespace, reason string) error {
	t.Helper()
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		pod, err := clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
		if err != nil {
			return err
		}
		now := metav1.Now()
		cond := corev1.PodCondition{
			Type:               corev1.PodResizePending,
			Status:             corev1.ConditionTrue,
			Reason:             reason,
			Message:            "e2e injected for ResizeBlocked UX",
			LastTransitionTime: now,
		}
		found := false
		for i := range pod.Status.Conditions {
			if pod.Status.Conditions[i].Type == corev1.PodResizePending {
				pod.Status.Conditions[i] = cond
				found = true
				break
			}
		}
		if !found {
			pod.Status.Conditions = append(pod.Status.Conditions, cond)
		}
		_, err = clientset.CoreV1().Pods(namespace).UpdateStatus(ctx, pod, metav1.UpdateOptions{})
		return err
	})
}

// patchPodResizePending sets PodResizePending. A missing pod is logged, not fatal.
func patchPodResizePending(t *testing.T, podName, namespace, reason string) {
	t.Helper()
	err := tryPatchPodResizePending(t, podName, namespace, reason)
	if apierrors.IsNotFound(err) {
		t.Logf("pod %s already gone while injecting %s", podName, reason)
		return
	}
	require.NoError(t, err)
}

// TestE2E_ResizeBlocked_DeferredAndInfeasibleStatus injects kubelet-style
// PodResizePending conditions and asserts Attune surfaces
// status.workloads.deferred/infeasible and ResizeBlocked.
//
// Real Deferred/Infeasible require node capacity races that are flake-prone on
// shared k3d. Status injection validates the operator UX path (#436).
func TestE2E_ResizeBlocked_DeferredAndInfeasibleStatus(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("blocked")
	createNamespace(t, ns)

	const (
		appName    = "blocked-app"
		policyName = "blocked-policy"
	)
	// Two replicas: one Deferred, one Infeasible.
	createDeployment(t, appName, ns, "250m", "256Mi", 2)
	waitForDeploymentReady(t, appName, ns, 90*time.Second)

	createPolicy(t, policyName, ns, appName, attunev1alpha1.UpdateTypeRecommend)
	waitForPolicyDiscovered(t, policyName, ns, 90*time.Second)

	var pods corev1.PodList
	require.NoError(t, k8sClient.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{"app": appName}))
	require.GreaterOrEqual(t, len(pods.Items), 2, "need two pods")
	// Prefer Running pods.
	var names []string
	for i := range pods.Items {
		if pods.Items[i].DeletionTimestamp != nil || pods.Items[i].Status.Phase != corev1.PodRunning {
			continue
		}
		names = append(names, pods.Items[i].Name)
		if len(names) == 2 {
			break
		}
	}
	require.Len(t, names, 2, "need two Running pods")
	deferredPod, infeasiblePod := names[0], names[1]

	// Re-inject conditions while waiting: kubelet may clear synthetic status.
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 3*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
		patchPodResizePending(t, deferredPod, ns, "Deferred")
		patchPodResizePending(t, infeasiblePod, ns, "Infeasible")
		forcePolicyReconcile(t, policyName, ns, 45*time.Second)

		var p attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: policyName, Namespace: ns}, &p); err != nil {
			return false, nil
		}
		t.Logf("workloads deferred=%d infeasible=%d", p.Status.Workloads.Deferred, p.Status.Workloads.Infeasible)
		if p.Status.Workloads.Deferred < 1 || p.Status.Workloads.Infeasible < 1 {
			return false, nil
		}
		var blocked *metav1.Condition
		for i := range p.Status.Conditions {
			if p.Status.Conditions[i].Type == attunev1alpha1.ConditionResizeBlocked {
				blocked = &p.Status.Conditions[i]
				break
			}
		}
		if blocked == nil || blocked.Status != metav1.ConditionTrue {
			t.Logf("ResizeBlocked not True yet")
			return false, nil
		}
		// Prefer both reasons when both counts are set.
		// Both counts are set: controller must use the combined reason.
		if blocked.Reason != attunev1alpha1.ReasonPodsDeferredAndInfeasible {
			t.Logf("waiting for reason=%s (got %s)",
				attunev1alpha1.ReasonPodsDeferredAndInfeasible, blocked.Reason)
			return false, nil
		}
		t.Logf("OK: ResizeBlocked reason=%s message=%s", blocked.Reason, blocked.Message)
		return true, nil
	}), "expected Deferred+Infeasible counts and ResizeBlocked condition")
}

// setNodeMemoryPressure sets or clears NodeMemoryPressure on the named node.
// Caller must restore in Cleanup. Not parallel-safe across tests that need
// memory *increases* on the same node.
func setNodeMemoryPressure(t *testing.T, nodeName string, pressure bool) {
	t.Helper()
	require.NoError(t, applyNodeMemoryPressure(nodeName, pressure))
}

// applyNodeMemoryPressure patches only the MemoryPressure condition via
// strategic merge so concurrent kubelet status writes are less likely to
// wipe the injection entirely. k3s/kubelet still rewrites conditions on
// its own schedule; callers must re-apply frequently while the test needs
// pressure held.
func applyNodeMemoryPressure(nodeName string, pressure bool) error {
	status := string(corev1.ConditionFalse)
	if pressure {
		status = string(corev1.ConditionTrue)
	}
	now := metav1.Now().UTC().Format(time.RFC3339)
	// Strategic merge merges Node conditions by type=type.
	patch := fmt.Sprintf(`{"status":{"conditions":[{"type":"MemoryPressure","status":%q,"reason":"E2ETest","message":"e2e MemoryPressure injection","lastHeartbeatTime":%q,"lastTransitionTime":%q}]}}`,
		status, now, now)
	_, err := clientset.CoreV1().Nodes().Patch(
		ctx, nodeName, types.StrategicMergePatchType, []byte(patch), metav1.PatchOptions{}, "status")
	if err == nil {
		return nil
	}
	// Fallback: full status update (older servers / patch edge cases).
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		node, getErr := clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		if getErr != nil {
			return getErr
		}
		want := corev1.ConditionFalse
		if pressure {
			want = corev1.ConditionTrue
		}
		found := false
		for i := range node.Status.Conditions {
			if node.Status.Conditions[i].Type == corev1.NodeMemoryPressure {
				node.Status.Conditions[i].Status = want
				node.Status.Conditions[i].LastHeartbeatTime = metav1.Now()
				node.Status.Conditions[i].LastTransitionTime = metav1.Now()
				node.Status.Conditions[i].Reason = "E2ETest"
				node.Status.Conditions[i].Message = "e2e MemoryPressure injection"
				found = true
				break
			}
		}
		if !found && pressure {
			node.Status.Conditions = append(node.Status.Conditions, corev1.NodeCondition{
				Type:               corev1.NodeMemoryPressure,
				Status:             corev1.ConditionTrue,
				LastHeartbeatTime:  metav1.Now(),
				LastTransitionTime: metav1.Now(),
				Reason:             "E2ETest",
				Message:            "e2e MemoryPressure injection",
			})
		}
		_, updateErr := clientset.CoreV1().Nodes().UpdateStatus(ctx, node, metav1.UpdateOptions{})
		return updateErr
	})
}

// nodeHasMemoryPressure reports whether the live API shows MemoryPressure=True.
func nodeHasMemoryPressure(nodeName string) bool {
	node, err := clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return false
	}
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeMemoryPressure && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// pressureSampleLog records live MemoryPressure observations while the E2E
// hold loop runs. k3s/kubelet can clear synthetic conditions between injects;
// a single "True now" sample after a resize is not proof the gate saw True.
type pressureSampleLog struct {
	mu      sync.Mutex
	samples []pressureSample
}

type pressureSample struct {
	at       time.Time
	pressure bool
}

func (l *pressureSampleLog) record(pressure bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.samples = append(l.samples, pressureSample{at: time.Now(), pressure: pressure})
	// Keep ~30s at 100ms inject (~300 samples) with headroom.
	const maxSamples = 400
	if len(l.samples) > maxSamples {
		l.samples = l.samples[len(l.samples)-maxSamples:]
	}
}

// solidlyTrue reports whether every sample in the last window was True and
// there are enough samples to trust the window (not a single lucky Get).
func (l *pressureSampleLog) solidlyTrue(window time.Duration, minSamples int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if minSamples < 1 {
		minSamples = 1
	}
	cutoff := time.Now().Add(-window)
	n, anyFalse := 0, false
	for i := len(l.samples) - 1; i >= 0; i-- {
		s := l.samples[i]
		if s.at.Before(cutoff) {
			break
		}
		n++
		if !s.pressure {
			anyFalse = true
		}
	}
	return n >= minSamples && !anyFalse
}

// recentHadFalse reports whether any sample in the window was False (inject
// lost / kubelet cleared). Used to classify a memory increase as race vs bug.
func (l *pressureSampleLog) recentHadFalse(window time.Duration) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := time.Now().Add(-window)
	for i := len(l.samples) - 1; i >= 0; i-- {
		s := l.samples[i]
		if s.at.Before(cutoff) {
			break
		}
		if !s.pressure {
			return true
		}
	}
	return false
}

// resetPressureWorkloadPods deletes running pods so the Deployment recreates
// them from the template (templatePersistence defaults off). Used after a
// kubelet-clear race allowed one memory increase.
func resetPressureWorkloadPods(t *testing.T, appName, ns string) {
	t.Helper()
	var pods corev1.PodList
	require.NoError(t, k8sClient.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{"app": appName}))
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.DeletionTimestamp != nil {
			continue
		}
		t.Logf("race recovery: deleting pod %s/%s (mem may have risen while kubelet cleared MemoryPressure)", p.Namespace, p.Name)
		_ = k8sClient.Delete(ctx, p)
	}
	waitForDeploymentReady(t, appName, ns, 90*time.Second)
}

// TestE2E_NodeMemoryPressure_SkipsMemoryIncrease patches MemoryPressure on the
// pod's node and asserts Attune does not raise an undersized memory request.
//
// Not t.Parallel: node status is cluster-scoped and would race other tests.
//
// Synthetic MemoryPressure is race-prone: kubelet rewrites node conditions from
// real free memory and can clear True between inject ticks. A memory bump while
// a later Get shows livePressure=true is not proof the operator applied under
// pressure (issue #481 / prior #476). We only hard-fail when samples show
// pressure was solidly True across a window around the increase; otherwise
// reset the pod and continue until ResizeSkipped(MemoryPressure).
func TestE2E_NodeMemoryPressure_SkipsMemoryIncrease(t *testing.T) {
	ns := uniqueNS("pressure")
	createNamespace(t, ns)

	const (
		appName    = "pressure-app"
		policyName = "pressure-policy"
		initMem    = "32Mi"
		initCPU    = "500m"
	)

	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: appName, Namespace: ns,
			Labels: map[string]string{"app": appName},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": appName}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": appName}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "app",
						Image: "registry.k8s.io/pause:3.9",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse(initCPU),
								corev1.ResourceMemory: resource.MustParse(initMem),
							},
						},
					}},
				},
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, deploy))
	waitForDeploymentReady(t, appName, ns, 90*time.Second)

	var pods corev1.PodList
	require.NoError(t, k8sClient.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{"app": appName}))
	require.NotEmpty(t, pods.Items)
	nodeName := pods.Items[0].Spec.NodeName
	require.NotEmpty(t, nodeName, "pod must be scheduled")
	t.Logf("injecting MemoryPressure on node %s", nodeName)

	// Hold MemoryPressure for the entire test: k3s/kubelet rewrites node
	// status and can clear injected conditions within a second. Re-apply
	// faster than the kubelet node-status period; sample live pressure so we
	// can distinguish injection races from real gate failures (#481).
	setNodeMemoryPressure(t, nodeName, true)
	t.Cleanup(func() {
		setNodeMemoryPressure(t, nodeName, false)
	})
	var samples pressureSampleLog
	stopPressure := make(chan struct{})
	donePressure := make(chan struct{})
	go func() {
		defer close(donePressure)
		// Immediate second inject, then high-frequency hold + sample.
		_ = applyNodeMemoryPressure(nodeName, true)
		samples.record(nodeHasMemoryPressure(nodeName))
		tck := time.NewTicker(100 * time.Millisecond)
		defer tck.Stop()
		for {
			select {
			case <-stopPressure:
				return
			case <-tck.C:
				_ = applyNodeMemoryPressure(nodeName, true)
				samples.record(nodeHasMemoryPressure(nodeName))
			}
		}
	}()
	t.Cleanup(func() {
		close(stopPressure)
		<-donePressure
	})

	// Do not create the policy until the live API shows pressure. Otherwise
	// the first reconcile can race a cleared condition and raise memory.
	require.Eventually(t, func() bool {
		_ = applyNodeMemoryPressure(nodeName, true)
		ok := nodeHasMemoryPressure(nodeName)
		samples.record(ok)
		return ok
	}, 10*time.Second, 50*time.Millisecond, "MemoryPressure never stuck on node %s", nodeName)

	// minAllowed 256Mi >> 32Mi forces a memory *increase*. CPU starts high so
	// under pressure the whole container resize is skipped (mem increase gate).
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
				AllowDecrease:    boolPtr(false),
				MinAllowed:       quantityPtr("500m"),
				MaxAllowed:       quantityPtr("4000m"),
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:       99,
				Overhead:         "30",
				AllowDecrease:    boolPtr(false),
				MinAllowed:       quantityPtr("256Mi"),
				MaxAllowed:       quantityPtr("8Gi"),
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
	waitForPolicyDiscovered(t, policyName, ns, 90*time.Second)
	_ = applyNodeMemoryPressure(nodeName, true)
	samples.record(nodeHasMemoryPressure(nodeName))

	initQ := resource.MustParse(initMem)
	// Wait for rec increase + ResizeSkipped. Memory bumps during a False
	// inject window are recovered by recreating pods from the template.
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 1*time.Second, 4*time.Minute, true, func(ctx context.Context) (bool, error) {
		_ = applyNodeMemoryPressure(nodeName, true)
		samples.record(nodeHasMemoryPressure(nodeName))

		var live corev1.PodList
		if err := k8sClient.List(ctx, &live, client.InNamespace(ns), client.MatchingLabels{"app": appName}); err != nil {
			return false, nil
		}
		for i := range live.Items {
			if live.Items[i].DeletionTimestamp != nil {
				continue
			}
			for _, c := range live.Items[i].Spec.Containers {
				if c.Name != "app" {
					continue
				}
				mem := c.Resources.Requests.Memory()
				if mem == nil || mem.Cmp(initQ) <= 0 {
					continue
				}
				// Prove pressure was solidly held, not a single post-hoc True.
				// 1s window @ 100ms inject ≈ 10 samples; require ≥5 True, no False.
				if samples.solidlyTrue(1*time.Second, 5) {
					return false, fmt.Errorf(
						"memory increased to %s while MemoryPressure was solidly True for ≥1s (want stay at %s; livePressure=%v)",
						mem.String(), initMem, nodeHasMemoryPressure(nodeName))
				}
				// Injection race (kubelet cleared between operator Get and our
				// sample, or any False in the recent window): reset and continue.
				t.Logf("injection race: memory rose to %s but pressure was not solidly True "+
					"(recentHadFalse=%v livePressure=%v); recreating pods at %s",
					mem.String(), samples.recentHadFalse(2*time.Second),
					nodeHasMemoryPressure(nodeName), initMem)
				resetPressureWorkloadPods(t, appName, ns)
				_ = applyNodeMemoryPressure(nodeName, true)
				samples.record(nodeHasMemoryPressure(nodeName))
				return false, nil
			}
		}

		var p attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: policyName, Namespace: ns}, &p); err != nil {
			return false, nil
		}
		recIncrease := false
		for _, rec := range p.Status.Recommendations {
			for _, cr := range rec.Containers {
				if cr.Name == "app" && !cr.Recommended.MemoryRequest.IsZero() &&
					cr.Recommended.MemoryRequest.Cmp(initQ) > 0 {
					recIncrease = true
				}
			}
		}
		if !recIncrease {
			return false, nil
		}

		evs, err := clientset.CoreV1().Events(ns).List(ctx, metav1.ListOptions{
			FieldSelector: "involvedObject.kind=AttunePolicy,involvedObject.name=" + policyName,
		})
		if err != nil {
			return false, nil
		}
		for _, ev := range evs.Items {
			if ev.Reason == "ResizeSkipped" && strings.Contains(ev.Message, "MemoryPressure") {
				t.Logf("OK: ResizeSkipped event: %s", ev.Message)
				return true, nil
			}
		}
		// Nudge reconcile without long nested waits.
		forcePolicyReconcile(t, policyName, ns, 30*time.Second)
		return false, nil
	}), "expected memory rec increase + ResizeSkipped(MemoryPressure) with memory held at %s", initMem)

	require.NoError(t, k8sClient.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{"app": appName}))
	require.NotEmpty(t, pods.Items)
	var c *corev1.Container
	for i := range pods.Items {
		if pods.Items[i].DeletionTimestamp != nil {
			continue
		}
		for j := range pods.Items[i].Spec.Containers {
			if pods.Items[i].Spec.Containers[j].Name == "app" {
				c = &pods.Items[i].Spec.Containers[j]
				break
			}
		}
		if c != nil {
			break
		}
	}
	require.NotNil(t, c)
	gotMem := c.Resources.Requests.Memory()
	require.NotNil(t, gotMem)
	assert.Equal(t, initQ.Value(), gotMem.Value(),
		"MemoryPressure should block memory request increase: got %s want %s",
		gotMem.String(), initMem)
}

// TestE2E_RuntimeProfileJava_BlocksMemoryDecrease verifies java runtimeProfile
// applies in-memory defaults (allowDecrease=false) so oversized memory is not
// decreased even when the field is unset on the CR.
func TestE2E_RuntimeProfileJava_BlocksMemoryDecrease(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("javamem")
	createNamespace(t, ns)

	const (
		appName    = "java-app"
		policyName = "java-policy"
		initMem    = "512Mi"
	)
	createDeployment(t, appName, ns, "500m", initMem, 1)
	waitForDeploymentReady(t, appName, ns, 90*time.Second)

	deployName := appName
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: policyName, Namespace: ns},
		Spec: attunev1alpha1.AttunePolicySpec{
			RuntimeProfile: "java",
			TargetRef:      attunev1alpha1.TargetRef{Kind: "Deployment", Name: &deployName},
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
				AllowDecrease:    boolPtr(true),
				MinAllowed:       quantityPtr("50m"),
				MaxAllowed:       quantityPtr("4000m"),
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				// AllowDecrease and Overhead intentionally unset: java profile
				// defaults allowDecrease=false and overhead=40 in-memory.
				Percentile:       99,
				MinAllowed:       quantityPtr("64Mi"),
				MaxAllowed:       quantityPtr("8Gi"),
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
	// java-unique default is overhead=40 (platform default memory overhead is 30).
	// That is the live signal the profile applied, not mere allowDecrease=false
	// (which is already the platform default when the field is nil).
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 5*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
		var p attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: policyName, Namespace: ns}, &p); err != nil {
			return false, nil
		}
		for _, rec := range p.Status.Recommendations {
			for _, cr := range rec.Containers {
				if cr.Name != "app" || cr.Explanation == nil || cr.Explanation.Memory == nil {
					continue
				}
				if cr.Explanation.Memory.Overhead == 40 {
					t.Logf("OK: java profile effective memory overhead=40 in explanation")
					return true, nil
				}
				t.Logf("memory explanation overhead=%.0f (want 40)", cr.Explanation.Memory.Overhead)
			}
		}
		return false, nil
	}), "expected recommendation explanation memory overhead=40 from java runtimeProfile")

	waitForResize(t, policyName, ns, 4*time.Minute)

	// CR must still show unset allowDecrease/overhead (defaults are not written back).
	var stored attunev1alpha1.AttunePolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: policyName, Namespace: ns}, &stored))
	assert.Nil(t, stored.Spec.Memory.AllowDecrease,
		"java profile must not persist allowDecrease onto the CR")
	assert.Equal(t, "", stored.Spec.Memory.Overhead,
		"java profile must not persist overhead onto the CR")

	var podList corev1.PodList
	require.NoError(t, k8sClient.List(ctx, &podList, client.InNamespace(ns), client.MatchingLabels{"app": appName}))
	require.NotEmpty(t, podList.Items)
	c := podList.Items[0].Spec.Containers[0]
	origMem := resource.MustParse(initMem)
	assert.GreaterOrEqual(t, c.Resources.Requests.Memory().Value(), origMem.Value(),
		"memory should not decrease under java defaults, got %s",
		c.Resources.Requests.Memory().String())
}

func TestE2E_Paused_StopsAfterResize(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("paused")
	createNamespace(t, ns)
	createDeployment(t, "paused-app", ns, "500m", "256Mi", 1)
	waitForDeploymentReady(t, "paused-app", ns, deployReadyTimeout)

	deployName := "paused-app"
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "paused-policy", Namespace: ns},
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
				MinAllowed:       quantityPtr("50m"),
				MaxAllowed:       quantityPtr("250m"),
				MaxChangePercent: int32Ptr(50),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:       99,
				Overhead:         "30",
				AllowDecrease:    boolPtr(true),
				MinAllowed:       quantityPtr("64Mi"),
				MaxAllowed:       quantityPtr("8Gi"),
				MaxChangePercent: int32Ptr(100),
			},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type:       attunev1alpha1.UpdateTypeAuto,
				Cooldown:   &metav1.Duration{Duration: time.Minute},
				AutoRevert: boolPtr(false),
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, policy))
	waitForLiveCPUDecrease(t, "paused-policy", ns, "paused-app", resource.MustParse("500m"), 4*time.Minute,
		"need a resize before pause")

	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var p attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "paused-policy", Namespace: ns}, &p); err != nil {
			return err
		}
		p.Spec.Paused = boolPtr(true)
		return k8sClient.Update(ctx, &p)
	}))

	require.NoError(t, wait.PollUntilContextTimeout(ctx, 3*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		var p attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "paused-policy", Namespace: ns}, &p); err != nil {
			return false, nil
		}
		for _, c := range p.Status.Conditions {
			if c.Type == attunev1alpha1.ConditionReady && c.Reason == attunev1alpha1.ReasonPaused {
				return true, nil
			}
		}
		return false, nil
	}), "Ready reason should become Paused")

	snap := snapshotLiveApp(t, ns, "paused-app")
	minAllowed := resource.MustParse("50m")
	if snap.cpu.MilliValue() <= 100 || snap.cpu.Cmp(minAllowed) <= 0 {
		logStayTrueFailure(t, ns, "paused-policy", "paused-app", &snap)
		t.Fatalf("live CPU %s is not above 100m and minAllowed %s", snap.cpu.String(), minAllowed.String())
	}
	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var p attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "paused-policy", Namespace: ns}, &p); err != nil {
			return err
		}
		if p.Spec.Paused == nil || !*p.Spec.Paused {
			return fmt.Errorf("paused-policy is not paused")
		}
		p.Spec.CPU.MaxAllowed = quantityPtr("100m")
		return k8sClient.Update(ctx, &p)
	}))

	holdCtx, holdCancel := context.WithTimeout(ctx, 70*time.Second)
	defer holdCancel()
	err := stayTrue(holdCtx, 2*time.Second, func(c context.Context) (bool, error) {
		return pausedHold(c, ns, "paused-policy", "paused-app", snap)
	})
	if err != nil {
		logStayTrueFailure(t, ns, "paused-policy", "paused-app", &snap)
	}
	require.NoError(t, err, "paused policy must keep Ready=Paused and the live CPU and memory snapshot")
}

type appRequestSnap struct {
	cpu resource.Quantity
	mem resource.Quantity
}

func snapshotLiveApp(t *testing.T, namespace, app string) appRequestSnap {
	t.Helper()
	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + app})
	require.NoError(t, err)
	var found *corev1.Pod
	n := 0
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.DeletionTimestamp != nil || p.Status.Phase != corev1.PodRunning {
			continue
		}
		if containerNamedRequest(p, "app", corev1.ResourceCPU) == nil {
			continue
		}
		n++
		found = p
	}
	if n != 1 {
		logStayTrueFailure(t, namespace, "", app, nil)
		t.Fatalf("want exactly one live app container in %s, found %d", namespace, n)
	}
	cpu := containerNamedRequest(found, "app", corev1.ResourceCPU)
	mem := containerNamedRequest(found, "app", corev1.ResourceMemory)
	require.NotNil(t, cpu)
	require.NotNil(t, mem)
	return appRequestSnap{cpu: cpu.DeepCopy(), mem: mem.DeepCopy()}
}

func containerNamedRequest(pod *corev1.Pod, name string, res corev1.ResourceName) *resource.Quantity {
	if pod == nil {
		return nil
	}
	for i := range pod.Spec.Containers {
		c := &pod.Spec.Containers[i]
		if c.Name != name {
			continue
		}
		q, ok := c.Resources.Requests[res]
		if !ok {
			return nil
		}
		return &q
	}
	return nil
}

func pausedHold(_ context.Context, namespace, policyName, app string, snap appRequestSnap) (bool, error) {
	readCtx, cancel := holdReadContext(ctx)
	defer cancel()
	pods, err := clientset.CoreV1().Pods(namespace).List(readCtx, metav1.ListOptions{LabelSelector: "app=" + app})
	if err != nil {
		return false, err
	}
	matched := 0
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.DeletionTimestamp != nil || p.Status.Phase != corev1.PodRunning {
			continue
		}
		cpu := containerNamedRequest(p, "app", corev1.ResourceCPU)
		mem := containerNamedRequest(p, "app", corev1.ResourceMemory)
		if cpu == nil && mem == nil {
			continue
		}
		matched++
		if cpu == nil {
			return false, fmt.Errorf("pod %s has no app CPU request", p.Name)
		}
		if mem == nil {
			return false, fmt.Errorf("pod %s has no app memory request", p.Name)
		}
		if cpu.Cmp(snap.cpu) != 0 {
			return false, fmt.Errorf("pod %s cpu %s != snapshot %s", p.Name, cpu.String(), snap.cpu.String())
		}
		if mem.Cmp(snap.mem) != 0 {
			return false, fmt.Errorf("pod %s memory %s != snapshot %s", p.Name, mem.String(), snap.mem.String())
		}
	}
	if matched == 0 {
		return false, errors.New("no live app container")
	}
	var policy attunev1alpha1.AttunePolicy
	if err := k8sClient.Get(readCtx, types.NamespacedName{Name: policyName, Namespace: namespace}, &policy); err != nil {
		return false, err
	}
	for _, cond := range policy.Status.Conditions {
		if cond.Type != attunev1alpha1.ConditionReady {
			continue
		}
		if cond.Status == metav1.ConditionFalse && cond.Reason == attunev1alpha1.ReasonPaused {
			return true, nil
		}
		return false, fmt.Errorf("Ready status=%s reason=%s", cond.Status, cond.Reason)
	}
	return false, errors.New("Ready condition missing")
}

func logStayTrueFailure(t *testing.T, namespace, policyName, app string, snap *appRequestSnap) {
	t.Helper()
	if snap != nil {
		t.Logf("snapshot cpu=%s (%dm) memory=%s (%d)", snap.cpu.String(), snap.cpu.MilliValue(), snap.mem.String(), snap.mem.Value())
	}
	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + app})
	if err != nil {
		t.Logf("list pods: %v", err)
	} else {
		for i := range pods.Items {
			p := &pods.Items[i]
			deleted := p.DeletionTimestamp != nil
			cpu := containerNamedRequest(p, "app", corev1.ResourceCPU)
			mem := containerNamedRequest(p, "app", corev1.ResourceMemory)
			cpuS, memS := "<nil>", "<nil>"
			if cpu != nil {
				cpuS = cpu.String()
			}
			if mem != nil {
				memS = mem.String()
			}
			t.Logf("pod=%s phase=%s deleting=%t cpu=%s memory=%s", p.Name, p.Status.Phase, deleted, cpuS, memS)
			logRecentEvents(t, namespace, p.Name, "Pod")
		}
	}
	var policies []attunev1alpha1.AttunePolicy
	if policyName != "" {
		var policy attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: policyName, Namespace: namespace}, &policy); err != nil {
			t.Logf("get policy %s: %v", policyName, err)
		} else {
			policies = []attunev1alpha1.AttunePolicy{policy}
		}
	} else {
		var list attunev1alpha1.AttunePolicyList
		if err := k8sClient.List(ctx, &list, client.InNamespace(namespace)); err != nil {
			t.Logf("list policies: %v", err)
		} else {
			policies = list.Items
		}
	}
	for i := range policies {
		p := &policies[i]
		w := p.Status.Workloads
		t.Logf("policy=%s discovered=%d withRecommendations=%d resized=%d pending=%d",
			p.Name, w.Discovered, w.WithRecommendations, w.Resized, w.Pending)
		for _, cond := range p.Status.Conditions {
			t.Logf("  condition %s=%s reason=%s msg=%s", cond.Type, cond.Status, cond.Reason, cond.Message)
		}
		hist := p.Status.ResizeHistory
		if len(hist) > 5 {
			hist = hist[len(hist)-5:]
		}
		for _, row := range hist {
			t.Logf("  history workload=%s container=%s resource=%s result=%s from=%s to=%s",
				row.Workload, row.Container, row.Resource, row.Result, row.From, row.To)
		}
		logRecentEvents(t, namespace, p.Name, "AttunePolicy")
	}
}

func logRecentEvents(t *testing.T, namespace, name, kind string) {
	t.Helper()
	evs, err := clientset.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{
		FieldSelector: fmt.Sprintf("involvedObject.name=%s,involvedObject.kind=%s", name, kind),
	})
	if err != nil {
		t.Logf("list %s events for %s: %v", kind, name, err)
		return
	}
	items := evs.Items
	sort.SliceStable(items, func(i, j int) bool {
		return items[i].LastTimestamp.After(items[j].LastTimestamp.Time)
	})
	if len(items) > 8 {
		items = items[:8]
	}
	for _, ev := range items {
		t.Logf("  event %s %s %s", ev.Type, ev.Reason, ev.Message)
	}
}

func TestE2E_StatefulSet_AutoDecreasesCPU(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("sts")
	createNamespace(t, ns)

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "sts-app", Namespace: ns},
		Spec: corev1.ServiceSpec{
			ClusterIP: "None",
			Selector:  map[string]string{"app": "sts-app"},
			Ports:     []corev1.ServicePort{{Name: "http", Port: 80}},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, svc))

	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "sts-app", Namespace: ns, Labels: map[string]string{"app": "sts-app"}},
		Spec: appsv1.StatefulSetSpec{
			ServiceName: "sts-app",
			Replicas:    int32Ptr(1),
			Selector:    &metav1.LabelSelector{MatchLabels: map[string]string{"app": "sts-app"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "sts-app"}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "app",
						Image: "registry.k8s.io/pause:3.9",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("500m"),
								corev1.ResourceMemory: resource.MustParse("256Mi"),
							},
						},
					}},
				},
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, sts))
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 2*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		var pods corev1.PodList
		if err := k8sClient.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{"app": "sts-app"}); err != nil {
			return false, nil
		}
		for _, p := range pods.Items {
			if p.Status.Phase == corev1.PodRunning {
				return true, nil
			}
		}
		return false, nil
	}), "StatefulSet pod did not become Running")

	name := "sts-app"
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "sts-policy", Namespace: ns},
		Spec: attunev1alpha1.AttunePolicySpec{
			TargetRef: attunev1alpha1.TargetRef{Kind: "StatefulSet", Name: &name},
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
				MinAllowed:       quantityPtr("50m"),
				MaxAllowed:       quantityPtr("250m"),
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:       99,
				Overhead:         "30",
				AllowDecrease:    boolPtr(true),
				MinAllowed:       quantityPtr("64Mi"),
				MaxAllowed:       quantityPtr("8Gi"),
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
	waitForLiveCPUDecrease(t, "sts-policy", ns, "sts-app", resource.MustParse("500m"), 4*time.Minute,
		"StatefulSet Auto should decrease idle pause CPU")
}

func TestE2E_ExcludeKnownSidecars_OmitsIstioProxy(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("knownsc")
	createNamespace(t, ns)

	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "knownsc-app", Namespace: ns, Labels: map[string]string{"app": "knownsc-app"}},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "knownsc-app"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "knownsc-app"}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "app",
							Image: "registry.k8s.io/pause:3.9",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("250m"),
									corev1.ResourceMemory: resource.MustParse("256Mi"),
								},
							},
						},
						{
							Name:  "istio-proxy",
							Image: "registry.k8s.io/pause:3.9",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("100m"),
									corev1.ResourceMemory: resource.MustParse("128Mi"),
								},
							},
						},
					},
				},
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, deploy))
	waitForDeploymentReady(t, "knownsc-app", ns, deployReadyTimeout)

	name := "knownsc-app"
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "knownsc-policy", Namespace: ns},
		Spec: attunev1alpha1.AttunePolicySpec{
			TargetRef: attunev1alpha1.TargetRef{Kind: "Deployment", Name: &name},
			MetricsSource: attunev1alpha1.MetricsSource{
				Prometheus:        &attunev1alpha1.PrometheusConfig{Address: promAddr},
				MinimumDataPoints: int32Ptr(1),
				HistoryWindow:     &metav1.Duration{Duration: time.Hour},
				QueryStep:         &metav1.Duration{Duration: 30 * time.Second},
				RateWindow:        &metav1.Duration{Duration: 5 * time.Minute},
			},
			CPU:    attunev1alpha1.ResourceConfig{Percentile: 95, Overhead: "20"},
			Memory: attunev1alpha1.ResourceConfig{Percentile: 99, Overhead: "30"},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type:     attunev1alpha1.UpdateTypeRecommend,
				Cooldown: &metav1.Duration{Duration: time.Minute},
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, policy))

	require.NoError(t, wait.PollUntilContextTimeout(ctx, 5*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
		var p attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "knownsc-policy", Namespace: ns}, &p); err != nil {
			return false, nil
		}
		if p.Status.Workloads.WithRecommendations < 1 {
			return false, nil
		}
		for _, rec := range p.Status.Recommendations {
			for _, c := range rec.Containers {
				if c.Name == "istio-proxy" {
					t.Errorf("default excludeKnownSidecars left istio-proxy in recommendations")
					return true, nil
				}
			}
		}
		return true, nil
	}), "expected recommendations without istio-proxy via default excludeKnownSidecars")
}

func TestE2E_MemoryFromCPURatio_DerivesMemory(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("memratio")
	createNamespace(t, ns)
	createDeployment(t, "memratio-app", ns, "500m", "1Gi", 1)
	waitForDeploymentReady(t, "memratio-app", ns, deployReadyTimeout)

	ratio := "2.0"
	name := "memratio-app"
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "memratio-policy", Namespace: ns},
		Spec: attunev1alpha1.AttunePolicySpec{
			TargetRef: attunev1alpha1.TargetRef{Kind: "Deployment", Name: &name},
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
				MinAllowed:       quantityPtr("50m"),
				MaxAllowed:       quantityPtr("100m"),
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:         99,
				Overhead:           "30",
				AllowDecrease:      boolPtr(true),
				MinAllowed:         quantityPtr("64Mi"),
				MaxAllowed:         quantityPtr("8Gi"),
				MaxChangePercent:   int32Ptr(100),
				MemoryFromCPURatio: &ratio,
			},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type:     attunev1alpha1.UpdateTypeRecommend,
				Cooldown: &metav1.Duration{Duration: time.Minute},
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, policy))

	var note string
	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
		var p attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "memratio-policy", Namespace: ns}, &p); err != nil {
			return false, nil
		}
		for _, rec := range p.Status.Recommendations {
			for _, c := range rec.Containers {
				if c.Name != "app" || c.Explanation == nil || c.Explanation.Memory == nil {
					continue
				}
				note = c.Explanation.Memory.FinalAdjustment
				t.Logf("memory finalAdjustment=%q rec=%s", note, c.Recommended.MemoryRequest.String())
				if strings.Contains(note, "memoryFromCpuRatio=2.0") {
					return true, nil
				}
			}
		}
		return false, nil
	})
	if err != nil {
		logPolicyExplanationState(t, "memratio-policy", ns)
	}
	require.NoError(t, err, "memory recommendation must be derived from CPU via memoryFromCpuRatio")
	assert.Contains(t, note, "memoryFromCpuRatio=2.0")
}

func TestE2E_PodAggregationAndBurstSensitivity_InExplanation(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("aggburst")
	createNamespace(t, ns)
	// Recommend-only: 250m is inside the pause resize dead zone, but this
	// test never waits for a resize. Stay at 250m for the shared-node CPU
	// budget. Failures here are missing CPU explanation text, not a
	// filtered resize.
	createDeployment(t, "aggburst-app", ns, "250m", "256Mi", 1)
	waitForDeploymentReady(t, "aggburst-app", ns, deployReadyTimeout)
	waitForCadvisorMetrics(t, ns)

	burstOff := "0.5"
	name := "aggburst-app"
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "aggburst-policy", Namespace: ns},
		Spec: attunev1alpha1.AttunePolicySpec{
			TargetRef: attunev1alpha1.TargetRef{Kind: "Deployment", Name: &name},
			MetricsSource: attunev1alpha1.MetricsSource{
				Prometheus:        &attunev1alpha1.PrometheusConfig{Address: promAddr},
				MinimumDataPoints: int32Ptr(1),
				HistoryWindow:     &metav1.Duration{Duration: time.Hour},
				QueryStep:         &metav1.Duration{Duration: 30 * time.Second},
				RateWindow:        &metav1.Duration{Duration: 5 * time.Minute},
				PodAggregation:    "Avg",
			},
			CPU: attunev1alpha1.ResourceConfig{
				Percentile:       95,
				Overhead:         "20",
				BurstSensitivity: &burstOff,
				MinAllowed:       quantityPtr("50m"),
				MaxAllowed:       quantityPtr("4000m"),
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:       99,
				Overhead:         "30",
				AllowDecrease:    boolPtr(true),
				MinAllowed:       quantityPtr("64Mi"),
				MaxAllowed:       quantityPtr("8Gi"),
				MaxChangePercent: int32Ptr(100),
			},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type:     attunev1alpha1.UpdateTypeRecommend,
				Cooldown: &metav1.Duration{Duration: time.Minute},
			},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, policy))

	var note string
	lastTouch := time.Now()
	lastDiag := time.Time{}
	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
		if time.Since(lastTouch) > 45*time.Second {
			touchPolicySpec(t, "aggburst-policy", ns)
			lastTouch = time.Now()
		}
		var p attunev1alpha1.AttunePolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "aggburst-policy", Namespace: ns}, &p); err != nil {
			return false, nil
		}
		if time.Since(lastDiag) > 30*time.Second {
			lastDiag = time.Now()
			logPolicyExplanationState(t, "aggburst-policy", ns)
		}
		for _, rec := range p.Status.Recommendations {
			for _, c := range rec.Containers {
				if c.Name != "app" || c.Explanation == nil || c.Explanation.CPU == nil {
					continue
				}
				note = c.Explanation.CPU.FinalAdjustment
				t.Logf("cpu finalAdjustment=%q", note)
				if strings.Contains(note, "podAggregation=Avg") && strings.Contains(note, "burstSensitivity=0.5") {
					return true, nil
				}
			}
		}
		return false, nil
	})
	if err != nil {
		logPolicyExplanationState(t, "aggburst-policy", ns)
	}
	require.NoError(t, err, "explanation must record Avg aggregation and burstSensitivity=0.5")
	assert.Contains(t, note, "podAggregation=Avg")
	assert.Contains(t, note, "burstSensitivity=0.5")
	assert.NotContains(t, note, "podAggregation=Max")
	assert.NotContains(t, note, "burstSensitivity=0.1")
}

func TestE2E_DatadogSource_DoesNotUseClusterPrometheus(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("ddsrc")
	createNamespace(t, ns)
	createDeployment(t, "ddsrc-app", ns, "250m", "256Mi", 1)
	waitForDeploymentReady(t, "ddsrc-app", ns, deployReadyTimeout)

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "dd-api", Namespace: ns},
		Data:       map[string][]byte{"api-key": []byte("e2e-fake-datadog-key")},
	}
	require.NoError(t, k8sClient.Create(ctx, secret))

	name := "ddsrc-app"
	require.NoError(t, k8sClient.Create(ctx, exclusiveProviderPolicy(ns, "ddsrc-policy", name, attunev1alpha1.MetricsSource{
		Datadog: &attunev1alpha1.DatadogConfig{
			Site: "datadoghq.com",
			APIKeySecretRef: &attunev1alpha1.SecretKeyRef{
				Name: "dd-api",
				Key:  "api-key",
			},
		},
		MinimumDataPoints: int32Ptr(1),
		HistoryWindow:     &metav1.Duration{Duration: time.Hour},
		QueryStep:         &metav1.Duration{Duration: 30 * time.Second},
		RateWindow:        &metav1.Duration{Duration: 5 * time.Minute},
	})))
	assertExclusiveProviderDoesNotUseClusterPrometheus(t, "ddsrc-policy", ns)
}

func TestE2E_CloudWatchSource_DoesNotUseClusterPrometheus(t *testing.T) {
	t.Parallel()
	ns := uniqueNS("cwsrc")
	createNamespace(t, ns)
	createDeployment(t, "cwsrc-app", ns, "250m", "256Mi", 1)
	waitForDeploymentReady(t, "cwsrc-app", ns, deployReadyTimeout)

	name := "cwsrc-app"
	require.NoError(t, k8sClient.Create(ctx, exclusiveProviderPolicy(ns, "cwsrc-policy", name, attunev1alpha1.MetricsSource{
		CloudWatch: &attunev1alpha1.CloudWatchConfig{
			Region:      "us-east-1",
			ClusterName: "e2e-cluster",
		},
		MinimumDataPoints: int32Ptr(1),
		HistoryWindow:     &metav1.Duration{Duration: time.Hour},
		QueryStep:         &metav1.Duration{Duration: 30 * time.Second},
		RateWindow:        &metav1.Duration{Duration: 5 * time.Minute},
	})))
	assertExclusiveProviderDoesNotUseClusterPrometheus(t, "cwsrc-policy", ns)
}

func exclusiveProviderPolicy(ns, policyName, deployName string, source attunev1alpha1.MetricsSource) *attunev1alpha1.AttunePolicy {
	return &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: policyName, Namespace: ns},
		Spec: attunev1alpha1.AttunePolicySpec{
			TargetRef:     attunev1alpha1.TargetRef{Kind: "Deployment", Name: &deployName},
			MetricsSource: source,
			CPU: attunev1alpha1.ResourceConfig{
				Percentile:       95,
				Overhead:         "20",
				MinAllowed:       quantityPtr("50m"),
				MaxAllowed:       quantityPtr("4000m"),
				MaxChangePercent: int32Ptr(100),
			},
			Memory: attunev1alpha1.ResourceConfig{
				Percentile:       99,
				Overhead:         "30",
				AllowDecrease:    boolPtr(true),
				MinAllowed:       quantityPtr("64Mi"),
				MaxAllowed:       quantityPtr("8Gi"),
				MaxChangePercent: int32Ptr(100),
			},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type:     attunev1alpha1.UpdateTypeRecommend,
				Cooldown: &metav1.Duration{Duration: time.Minute},
			},
		},
	}
}

// assertExclusiveProviderDoesNotUseClusterPrometheus waits until Ready is
// MetricsUnavailable with zero recs. MergeDefaults only inherits a
// cluster Prometheus address when the policy set no provider, so a Datadog
// or CloudWatch policy that still produces recs has fallen back to the
// in-cluster Prometheus used by every other E2E.
func assertExclusiveProviderDoesNotUseClusterPrometheus(t *testing.T, policyName, ns string) {
	t.Helper()
	var last attunev1alpha1.AttunePolicy
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 3*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: policyName, Namespace: ns}, &last); err != nil {
			return false, nil
		}
		reason := ""
		for _, c := range last.Status.Conditions {
			if c.Type == attunev1alpha1.ConditionReady {
				reason = c.Reason
				break
			}
		}
		t.Logf("%s: discovered=%d withRecs=%d recs=%d resized=%d ready=%s",
			policyName, last.Status.Workloads.Discovered, last.Status.Workloads.WithRecommendations,
			len(last.Status.Recommendations), last.Status.Workloads.Resized, reason)
		if last.Status.Workloads.WithRecommendations > 0 || len(last.Status.Recommendations) > 0 {
			return false, fmt.Errorf("cluster Prometheus fallback: withRecs=%d recs=%d ready=%s",
				last.Status.Workloads.WithRecommendations, len(last.Status.Recommendations), reason)
		}
		if reason == attunev1alpha1.ReasonMonitoring {
			return false, fmt.Errorf("exclusive provider reached Monitoring; cluster Prometheus was used")
		}
		return attunev1alpha1.IsMetricsUnavailable(reason), nil
	}), "exclusive Datadog/CloudWatch policy must surface MetricsUnavailable instead of using cluster Prometheus")

	assert.Equal(t, attunev1alpha1.ReasonMetricsUnavailable, readyReason(last),
		"Ready reason must stay MetricsUnavailable")
	assert.Equal(t, int32(0), last.Status.Workloads.WithRecommendations,
		"cluster Prometheus fallback would produce recommendations")
	assert.Empty(t, last.Status.Recommendations,
		"cluster Prometheus fallback would populate status.recommendations")
	assert.Equal(t, int32(0), last.Status.Workloads.Resized)
}

func readyReason(p attunev1alpha1.AttunePolicy) string {
	for _, c := range p.Status.Conditions {
		if c.Type == attunev1alpha1.ConditionReady {
			return c.Reason
		}
	}
	return ""
}
