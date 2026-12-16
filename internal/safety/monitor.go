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

// Package safety monitors resized pods for safety violations and handles
// automatic reverts when problems are detected.
package safety

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"sync"
	"text/template"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
	rsmetrics "github.com/attune-io/attune/internal/metrics"
	"github.com/attune-io/attune/internal/resize"
	"github.com/attune-io/attune/internal/throttle"
)

// ThrottleChecker is an alias for throttle.Checker for backward compatibility.
type ThrottleChecker = throttle.Checker

// DefaultThrottleThreshold is the fraction of CPU periods that are throttled
// above which the safety monitor triggers a revert (50%).
const DefaultThrottleThreshold = 0.5

// DefaultSLOEvaluationWindow is the default duration after resize during which
// SLO guardrail queries are evaluated.
const DefaultSLOEvaluationWindow = 5 * time.Minute

// SLOQuerier executes an instant PromQL query and returns a scalar value.
// MetricsCollector satisfies this interface.
type SLOQuerier interface {
	Query(ctx context.Context, query string, ts time.Time) (float64, error)
}

// SLOAuthMode controls how a tenant-authored guardrail is queried.
type SLOAuthMode int

const (
	// SLOAuthInherit sends the interpolated query as written.
	SLOAuthInherit SLOAuthMode = iota
	// SLOAuthEnforceNamespace adds namespace="<policy namespace>" before the query is sent.
	SLOAuthEnforceNamespace
	// SLOAuthSkip does not register the querier. The controller uses this
	// when a tenant guardrail would otherwise run with operator credentials
	// and namespace enforcement is off.
	SLOAuthSkip
)

// sloTemplateData holds the variables available for interpolation in SLO queries.
type sloTemplateData struct {
	Namespace    string
	WorkloadName string
	PodName      string
}

// ResizeRecord tracks a resize operation for safety monitoring.
type ResizeRecord struct {
	PodName           string
	Namespace         string
	Container         string
	OriginalResources corev1.ResourceRequirements
	NewResources      corev1.ResourceRequirements
	ResizedAt         time.Time
	ObservationEnd    time.Time
	// RestartCount holds the container restart count recorded at the time of
	// the resize so that CheckPod can detect increases.
	RestartCount int32
	// WorkloadName is the name of the owning workload (Deployment, StatefulSet, etc.).
	// Used for SLO guardrail query template interpolation.
	WorkloadName string
}

// SafetyVerdict is the result of checking a resized pod for problems.
type SafetyVerdict struct {
	Safe    bool
	Reason  string // "oomkill", "throttle", "restart", "notready", "slo:<name>", ""
	Message string
	// ThrottleDeferred is true when the throttle check was skipped because the
	// resize happened less than 5 minutes ago (the Prometheus rate window still
	// contains pre-resize data). The caller should keep observing the pod so the
	// throttle check runs on a subsequent reconciliation.
	ThrottleDeferred bool
	// SLODeferred is true only on a safe verdict, when an SLO querier and
	// guardrails are configured and at least one evaluation window has not
	// elapsed. The caller keeps the pod tracked so that window is queried
	// later. A breach, a NotReady pod, a query error, and a missing querier
	// leave this false.
	SLODeferred bool
}

// Monitor watches resized pods for safety violations.
type Monitor struct {
	client            kubernetes.Interface
	logger            logr.Logger
	throttleChecker   ThrottleChecker
	throttleThreshold float64
	// throttleRatioCache optional prefetched ratios from a batch PromQL query.
	// Keys are "pod/container". When set, CheckPod uses the cache instead of
	// calling GetThrottleRatio for cache hits.
	throttleRatioCache map[string]float64
	sloQuerier         SLOQuerier
	sloGuardrails      []attunev1alpha1.SLOGuardrail
	sloTemplates       map[string]*template.Template // cached parsed templates keyed by query string
	// sloQueryMemo caches Query results for one observation pass, keyed by
	// the interpolated PromQL string. A workload-level query then runs once
	// for every pod that interpolates to the same string.
	sloQueryMemo map[string]sloMemoEntry
	sloAuth      SLOAuthMode
	sloNamespace string
	sloSkipMu    sync.Mutex
	sloSkipped   []string
	sloEmpty     []string
	sloSampled   []string
	// AllowInPlaceMemoryDecrease is true on Kubernetes 1.34 and newer,
	// where a live memory limit decrease is allowed. False keeps the
	// 1.33 clamp so a revert that would lower a NotRequired memory
	// limit still succeeds.
	AllowInPlaceMemoryDecrease bool
}

type sloMemoEntry struct {
	value float64
	err   error
}

// NewMonitor creates a Monitor backed by the given Kubernetes client.
func NewMonitor(client kubernetes.Interface, logger logr.Logger) *Monitor {
	return &Monitor{
		client:            client,
		logger:            logger,
		throttleThreshold: DefaultThrottleThreshold,
	}
}

// WithThrottleChecker adds CPU throttle checking via Prometheus queries.
func (m *Monitor) WithThrottleChecker(checker ThrottleChecker, threshold float64) *Monitor {
	m.throttleChecker = checker
	if threshold > 0 {
		m.throttleThreshold = threshold
	}
	return m
}

// WithThrottleRatioCache installs prefetched throttle ratios (from a batch
// PromQL query). CheckPod uses cache hits instead of per-pod queries.
func (m *Monitor) WithThrottleRatioCache(ratios map[throttle.Key]float64) *Monitor {
	if len(ratios) == 0 {
		return m
	}
	m.throttleRatioCache = make(map[string]float64, len(ratios))
	for k, v := range ratios {
		m.throttleRatioCache[k.Pod+"/"+k.Container] = v
	}
	return m
}

// WithSLOChecker adds application-level SLO guardrail checking. The querier
// is used to execute instant PromQL queries for each guardrail. Templates are
// parsed once and cached for the lifetime of the Monitor.
func (m *Monitor) WithSLOChecker(querier SLOQuerier, guardrails []attunev1alpha1.SLOGuardrail) *Monitor {
	m.sloQuerier = querier
	m.sloGuardrails = guardrails
	m.sloTemplates = make(map[string]*template.Template, len(guardrails))
	for _, g := range guardrails {
		tmpl, err := template.New(g.Name).Parse(g.Query)
		if err != nil {
			m.logger.Error(err, "Failed to parse SLO query template, will retry per-invocation",
				"guardrail", g.Name)
			continue
		}
		m.sloTemplates[g.Query] = tmpl
	}
	return m
}

// SetSLOAuth selects namespace enforcement for later guardrail queries.
// Inherit leaves the query unchanged. Skip is handled by not registering
// a querier; setting it here still refuses to send an unscoped query.
func (m *Monitor) SetSLOAuth(mode SLOAuthMode, namespace string) {
	if m == nil {
		return
	}
	m.sloAuth = mode
	m.sloNamespace = namespace
}

// HasSLOChecker reports whether guardrail queries will run.
func (m *Monitor) HasSLOChecker() bool {
	return m != nil && m.sloQuerier != nil && len(m.sloGuardrails) > 0
}

// SLOSkipNames returns guardrails that were not sent.
func (m *Monitor) SLOSkipNames() []string {
	if m == nil {
		return nil
	}
	m.sloSkipMu.Lock()
	defer m.sloSkipMu.Unlock()
	out := make([]string, len(m.sloSkipped))
	copy(out, m.sloSkipped)
	return out
}

// SLOEmptyNames returns scoped guardrails whose query returned no samples.
func (m *Monitor) SLOEmptyNames() []string {
	if m == nil {
		return nil
	}
	m.sloSkipMu.Lock()
	defer m.sloSkipMu.Unlock()
	out := make([]string, len(m.sloEmpty))
	copy(out, m.sloEmpty)
	return out
}

func (m *Monitor) noteSLOSkip(name string) {
	m.sloSkipMu.Lock()
	m.sloSkipped = append(m.sloSkipped, name)
	m.sloSkipMu.Unlock()
}

// SLOSampledNames returns guardrails that returned a finite sample this pass.
func (m *Monitor) SLOSampledNames() []string {
	if m == nil {
		return nil
	}
	m.sloSkipMu.Lock()
	defer m.sloSkipMu.Unlock()
	out := make([]string, len(m.sloSampled))
	copy(out, m.sloSampled)
	return out
}

func (m *Monitor) noteSLOEmpty(name string) {
	m.sloSkipMu.Lock()
	m.appendSLONameLocked(&m.sloEmpty, name)
	m.sloSkipMu.Unlock()
}

func (m *Monitor) noteSLOSampled(name string) {
	m.sloSkipMu.Lock()
	m.appendSLONameLocked(&m.sloSampled, name)
	m.sloSkipMu.Unlock()
}

func (m *Monitor) appendSLONameLocked(dst *[]string, name string) {
	for _, existing := range *dst {
		if existing == name {
			return
		}
	}
	*dst = append(*dst, name)
}

// WithSLOQueryMemo enables per-pass memoization of interpolated SLO queries.
// Call once at the start of an observation pass and drop the Monitor after.
func (m *Monitor) WithSLOQueryMemo() *Monitor {
	m.sloQueryMemo = make(map[string]sloMemoEntry)
	return m
}

// CheckCriticalStatuses checks a pod's container statuses for critical safety
// events (OOMKill and excessive restarts) that warrant an immediate revert.
// Returns a non-nil SafetyVerdict if a critical issue is found.
// This is used both by CheckPod (full observation) and for early detection
// during the observation period.
func CheckCriticalStatuses(pod *corev1.Pod, record ResizeRecord) *SafetyVerdict {
	for _, cs := range slices.Concat(pod.Status.ContainerStatuses, pod.Status.InitContainerStatuses) {
		if cs.Name != record.Container {
			continue
		}

		if postResizeOOMKilled(cs, record) {
			return &SafetyVerdict{
				Safe:    false,
				Reason:  "oomkill",
				Message: fmt.Sprintf("container %s in pod %s/%s was OOMKilled after resize", record.Container, record.Namespace, record.PodName),
			}
		}

		// Check for excessive restarts since the resize.
		if cs.RestartCount >= record.RestartCount+2 {
			return &SafetyVerdict{
				Safe:    false,
				Reason:  "restart",
				Message: fmt.Sprintf("container %s in pod %s/%s restarted %d times since resize (was %d)", record.Container, record.Namespace, record.PodName, cs.RestartCount, record.RestartCount),
			}
		}
	}
	return nil
}

// oomFinishedSkew is how far a kubelet FinishedAt may sit behind ResizedAt
// and still count as post-resize. resized-at is RFC3339 seconds from the
// start of executeResizes; kubelet timestamps are second precision.
const oomFinishedSkew = 2 * time.Second

// postResizeOOMKilled reports whether container status records an OOMKill
// that should be attributed to this resize. LastTermination and current
// State are both checked. A missing FinishedAt counts when the restart
// count increased, or when that missing time is on the current termination.
// An undated previous termination does not borrow a current OOM whose
// FinishedAt is already before the resize.
func postResizeOOMKilled(cs corev1.ContainerStatus, record ResizeRecord) bool {
	return oomTermAfterResize(cs.State.Terminated, cs, record, true) ||
		oomTermAfterResize(cs.LastTerminationState.Terminated, cs, record, false)
}

func oomTermAfterResize(term *corev1.ContainerStateTerminated, cs corev1.ContainerStatus, record ResizeRecord, currentTerm bool) bool {
	if term == nil || term.Reason != "OOMKilled" {
		return false
	}
	finished := term.FinishedAt.Time
	if !finished.IsZero() {
		return !finished.Before(record.ResizedAt.Add(-oomFinishedSkew))
	}
	if cs.RestartCount > record.RestartCount {
		return true
	}
	return currentTerm
}

// CheckPod evaluates the current state of a pod that was previously resized
// and returns a SafetyVerdict. It checks, in order:
//  1. Pod existence (deleted pods are considered safe).
//  2. OOMKill events that occurred after the resize.
//  3. Restart count increases of 2 or more since the resize.
//  4. CPU throttle ratio (after a 5m grace period).
//  5. SLO guardrail queries (if configured, after evaluationWindow).
//  6. Pod Ready condition.
func (m *Monitor) CheckPod(ctx context.Context, record ResizeRecord, now time.Time) (SafetyVerdict, error) {
	pod, err := m.client.CoreV1().Pods(record.Namespace).Get(ctx, record.PodName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return SafetyVerdict{Safe: true}, nil
		}
		return SafetyVerdict{}, fmt.Errorf("getting pod %s/%s: %w", record.Namespace, record.PodName, err)
	}
	return m.CheckPodObject(ctx, pod, record, now)
}

// CheckPodObject is CheckPod against an already-fetched pod. Observation
// uses the listed object so a multi-container pod is not re-Gotten per
// container. Callers that need a live object still use CheckPod.
func (m *Monitor) CheckPodObject(ctx context.Context, pod *corev1.Pod, record ResizeRecord, now time.Time) (SafetyVerdict, error) {
	if pod == nil {
		return SafetyVerdict{Safe: true}, nil
	}

	// Critical checks: OOMKill and excessive restarts.
	if v := CheckCriticalStatuses(pod, record); v != nil {
		return *v, nil
	}
	return m.CheckNonCritical(ctx, pod, record, now)
}

// CheckNonCritical evaluates throttle, SLO guardrails, and Ready.
// OOMKill and restart counts stay in CheckCriticalStatuses, so a critical
// verdict has not run these checks yet.
func (m *Monitor) CheckNonCritical(ctx context.Context, pod *corev1.Pod, record ResizeRecord, now time.Time) (SafetyVerdict, error) {
	if pod == nil {
		return SafetyVerdict{Safe: true}, nil
	}

	// Check for CPU throttling via Prometheus (if checker is configured).
	// Skip when the resize happened less than 5 minutes ago because the
	// Prometheus rate(…[5m]) window still contains 100% pre-resize data.
	// A false-positive throttle revert on a just-upscaled container would
	// create an infinite resize→revert loop for the pods most in need of
	// more CPU.
	var throttleDeferred bool
	throttleGrace := 5 * time.Minute
	if m.throttleChecker != nil || len(m.throttleRatioCache) > 0 {
		if now.Sub(record.ResizedAt) >= throttleGrace {
			var ratio float64
			var err error
			cacheKey := record.PodName + "/" + record.Container
			if m.throttleRatioCache != nil {
				if v, ok := m.throttleRatioCache[cacheKey]; ok {
					ratio = v
				} else if m.throttleChecker != nil {
					ratio, err = m.throttleChecker.GetThrottleRatio(ctx, record.Namespace, record.PodName, record.Container, now)
				}
			} else if m.throttleChecker != nil {
				ratio, err = m.throttleChecker.GetThrottleRatio(ctx, record.Namespace, record.PodName, record.Container, now)
			}
			if err != nil {
				m.logger.Error(err, "Safety throttle check failed, skipping throttle detection",
					"pod", record.PodName, "namespace", record.Namespace, "container", record.Container)
			} else if math.IsNaN(ratio) || math.IsInf(ratio, 0) {
				m.logger.Info("Safety throttle check returned non-finite value, skipping",
					"pod", record.PodName, "namespace", record.Namespace, "container", record.Container, "ratio", ratio)
			} else if ratio > m.throttleThreshold {
				return SafetyVerdict{
					Safe:    false,
					Reason:  "throttle",
					Message: fmt.Sprintf("container %s in pod %s/%s has %.0f%% CPU throttle ratio (threshold %.0f%%)", record.Container, record.Namespace, record.PodName, ratio*100, m.throttleThreshold*100),
				}, nil
			}
		} else {
			// Grace period not yet elapsed; signal the caller to keep observing
			// so the throttle check runs on a future reconciliation.
			throttleDeferred = true
		}
	}

	// Check application-level SLO guardrails via Prometheus.
	// An unsafe verdict returns immediately. A still-open window is
	// remembered and the Ready check still runs. NotReady does not
	// carry the deferral.
	var sloDeferred bool
	if m.sloQuerier != nil && len(m.sloGuardrails) > 0 {
		if v := m.checkSLOGuardrails(ctx, record, now); v != nil {
			if !v.Safe {
				return *v, nil
			}
			sloDeferred = v.SLODeferred
		}
	}

	// NotReady reverts only when this resize can explain the flip.
	// A zero LastTransitionTime is unknown, so it still reverts.
	// A time before ResizedAt is a probe that was already red.
	for _, condition := range pod.Status.Conditions {
		if condition.Type != corev1.PodReady {
			continue
		}
		flipped := condition.LastTransitionTime.IsZero() ||
			!condition.LastTransitionTime.Time.Before(record.ResizedAt)
		if condition.Status != corev1.ConditionTrue && flipped {
			return SafetyVerdict{
				Safe:    false,
				Reason:  "notready",
				Message: fmt.Sprintf("pod %s/%s is not ready", record.Namespace, record.PodName),
			}, nil
		}
		if condition.Status != corev1.ConditionTrue && !flipped {
			m.logger.V(1).Info("Pod Ready was already not True before resize, not reverting",
				"pod", record.PodName, "namespace", record.Namespace,
				"lastTransitionTime", condition.LastTransitionTime.Time,
				"resizedAt", record.ResizedAt)
		}
		break
	}

	return SafetyVerdict{Safe: true, ThrottleDeferred: throttleDeferred, SLODeferred: sloDeferred}, nil
}

// checkSLOGuardrails evaluates configured SLO guardrail queries.
// A breach returns an unsafe verdict and does not set SLODeferred, even
// when another window is still open. A window that has not elapsed is
// not queried. If any such window remains and nothing breached, the
// result is safe with SLODeferred set. Query errors, NaN, and Inf fail
// open and do not by themselves defer. An exact window boundary is
// evaluated. Returns nil when every window elapsed without a breach.
func (m *Monitor) checkSLOGuardrails(ctx context.Context, record ResizeRecord, now time.Time) *SafetyVerdict {
	deferred := false
	for _, g := range m.sloGuardrails {
		evalWindow := DefaultSLOEvaluationWindow
		if g.EvaluationWindow != nil && g.EvaluationWindow.Duration > 0 {
			evalWindow = g.EvaluationWindow.Duration
		}

		query, err := interpolateSLOQuery(g.Query, record, m.sloTemplates[g.Query])
		if err != nil {
			m.logger.Error(err, "SLO guardrail query interpolation failed, skipping",
				"guardrail", g.Name, "pod", record.PodName, "namespace", record.Namespace)
			continue
		}
		if m.sloAuth == SLOAuthEnforceNamespace || m.sloAuth == SLOAuthSkip {
			scoped, scopeErr := EnforcePromQLNamespace(query, m.sloNamespace)
			if scopeErr != nil || m.sloAuth == SLOAuthSkip {
				if scopeErr != nil {
					m.logger.Info("SLO guardrail query is not scoped to the policy namespace, skipping",
						"guardrail", g.Name, "pod", record.PodName, "namespace", record.Namespace, "error", scopeErr.Error())
				} else {
					m.logger.Info("SLO guardrail skipped because it would use operator credentials",
						"guardrail", g.Name, "pod", record.PodName, "namespace", record.Namespace)
				}
				m.noteSLOSkip(g.Name)
				continue
			}
			query = scoped
		}
		if now.Sub(record.ResizedAt) < evalWindow {
			deferred = true
			continue
		}

		value, err := m.querySLO(ctx, query, now)
		if err != nil {
			if m.sloAuth == SLOAuthEnforceNamespace && errors.Is(err, rsmetrics.ErrEmptyInstantQuery) {
				m.noteSLOEmpty(g.Name)
				m.logger.Info("SLO guardrail query returned no samples after namespace scoping, skipping",
					"guardrail", g.Name, "pod", record.PodName, "namespace", record.Namespace)
				continue
			}
			m.logger.Error(err, "SLO guardrail query failed, skipping",
				"guardrail", g.Name, "pod", record.PodName, "namespace", record.Namespace)
			continue
		}
		if math.IsNaN(value) || math.IsInf(value, 0) {
			m.logger.Info("SLO guardrail query returned non-finite value, skipping",
				"guardrail", g.Name, "value", value, "pod", record.PodName, "namespace", record.Namespace)
			continue
		}
		m.noteSLOSampled(g.Name)

		threshold, err := strconv.ParseFloat(g.Threshold, 64)
		if err != nil || math.IsNaN(threshold) || math.IsInf(threshold, 0) {
			m.logger.Error(err, "SLO guardrail threshold parse failed, skipping",
				"guardrail", g.Name, "threshold", g.Threshold)
			continue
		}

		comparison := g.Comparison
		if comparison == "" {
			comparison = "above"
		}

		breached := false
		switch comparison {
		case "above":
			breached = value > threshold
		case "below":
			breached = value < threshold
		}

		if breached {
			m.logger.V(1).Info("SLO guardrail breached",
				"guardrail", g.Name, "pod", record.PodName, "namespace", record.Namespace,
				"value", value, "comparison", comparison, "threshold", threshold)
			return &SafetyVerdict{
				Safe:   false,
				Reason: "slo:" + g.Name,
				Message: fmt.Sprintf("SLO guardrail %q breached for pod %s/%s (%s threshold)",
					g.Name, record.Namespace, record.PodName, comparison),
			}
		}
	}
	if deferred {
		return &SafetyVerdict{Safe: true, SLODeferred: true}
	}
	return nil
}

func (m *Monitor) querySLO(ctx context.Context, query string, now time.Time) (float64, error) {
	if m.sloQueryMemo != nil {
		if e, ok := m.sloQueryMemo[query]; ok {
			return e.value, e.err
		}
	}
	value, err := m.sloQuerier.Query(ctx, query, now)
	if m.sloQueryMemo != nil {
		m.sloQueryMemo[query] = sloMemoEntry{value: value, err: err}
	}
	return value, err
}

// interpolateSLOQuery renders Go template variables in a PromQL query string.
// Supported variables: {{ .Namespace }}, {{ .WorkloadName }}, {{ .PodName }}.
// If a pre-parsed template is provided (from the cache), it is used directly;
// otherwise the template is parsed on the fly.
func interpolateSLOQuery(queryTemplate string, record ResizeRecord, cached *template.Template) (string, error) {
	tmpl := cached
	if tmpl == nil {
		var err error
		tmpl, err = template.New("slo").Parse(queryTemplate)
		if err != nil {
			return "", fmt.Errorf("parsing SLO query template: %w", err)
		}
	}
	data := sloTemplateData{
		Namespace:    rsmetrics.EscapePromQL(record.Namespace),
		WorkloadName: rsmetrics.EscapePromQL(record.WorkloadName),
		PodName:      rsmetrics.EscapePromQL(record.PodName),
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("executing SLO query template: %w", err)
	}
	return buf.String(), nil
}

// RevertPod resizes the pod back to its original resources using the /resize
// subresource. This is the undo path for a resize that caused problems.
func (m *Monitor) RevertPod(ctx context.Context, record ResizeRecord) error {
	// Retry loop handles 409 Conflict errors that occur when the kubelet
	// updates pod status between our Get and UpdateResize, bumping
	// resourceVersion. This mirrors the retry logic in ResizePod.
	// A non-conflict write error after the original resources are stored
	// is success when a follow-up Get shows them. Otherwise the caller
	// records a revert failure while the pod is already back.
	var confirm *corev1.ResourceRequirements
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		pod, err := m.client.CoreV1().Pods(record.Namespace).Get(ctx, record.PodName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			m.logger.Info("pod deleted during observation, skipping revert",
				"pod", record.PodName, "namespace", record.Namespace)
			return nil
		}
		if err != nil {
			return fmt.Errorf("getting pod for revert %s/%s: %w", record.Namespace, record.PodName, err)
		}

		updated := pod.DeepCopy()
		// On Kubernetes 1.33, memory limits cannot decrease in-place when
		// the resize policy is NotRequired. AllowInPlaceMemoryDecrease
		// is false there, so the revert keeps the higher limit and can
		// succeed. On 1.34 and newer the same flag is true and the
		// original lower limit is restored.
		revertTarget, revertMeta := resize.ResolveAppliedTarget(resize.ResolveInput{
			Target:                     record.OriginalResources,
			Pod:                        pod,
			Container:                  record.Container,
			AllowInPlaceMemoryDecrease: m.AllowInPlaceMemoryDecrease,
		})
		if live, ok := containerResources(pod, record.Container); ok {
			revertTarget = resize.RaiseInheritedLimitToRequest(live, record.OriginalResources, revertTarget)
		}
		if revertMeta.GuaranteedRequestRaised {
			m.logger.Info("Memory request raised to match clamped limit for Guaranteed QoS revert",
				"pod", record.PodName, "namespace", record.Namespace,
				"container", record.Container, "request", revertTarget.Requests.Memory().String())
		}
		before, applied, found := mergeContainerResources(updated, record.Container, revertTarget)
		if !found {
			m.logger.Info("container not found in pod, skipping revert",
				"pod", record.PodName, "namespace", record.Namespace,
				"container", record.Container)
			return nil
		}

		logFields := []any{
			"pod", record.PodName,
			"namespace", record.Namespace,
			"container", record.Container,
			"toCPU", record.OriginalResources.Requests.Cpu().String(),
			"toMemory", record.OriginalResources.Requests.Memory().String(),
		}
		if len(record.NewResources.Requests) > 0 {
			logFields = append(logFields,
				"fromCPU", record.NewResources.Requests.Cpu().String(),
				"fromMemory", record.NewResources.Requests.Memory().String(),
			)
		}
		m.logger.Info("reverting pod resize", logFields...)

		envelopeChanged := false
		restored, envReason, parseErr := resize.RestoredPodEnvelope(updated)
		switch envReason {
		case resize.EnvelopeRestoreRestored:
			m.logger.Info("restored pod-level envelope",
				"pod", record.PodName,
				"namespace", record.Namespace,
				"container", record.Container,
				"liveCPURequest", envelopeRequestString(updated.Spec.Resources, corev1.ResourceCPU),
				"liveMemoryRequest", envelopeRequestString(updated.Spec.Resources, corev1.ResourceMemory),
				"snapshotCPURequest", envelopeRequestString(restored, corev1.ResourceCPU),
				"snapshotMemoryRequest", envelopeRequestString(restored, corev1.ResourceMemory),
			)
			updated.Spec.Resources = restored
			envelopeChanged = true
		case resize.EnvelopeRestoreMissing:
			m.logger.Info("pod-level envelope snapshot missing; leaving spec.resources",
				"pod", record.PodName, "namespace", record.Namespace, "container", record.Container)
		case resize.EnvelopeRestoreMalformed:
			m.logger.Info("pod-level envelope annotations malformed; leaving spec.resources",
				"pod", record.PodName, "namespace", record.Namespace, "container", record.Container,
				"error", parseErr)
		case resize.EnvelopeRestoreExceeds:
			m.logger.Info("pod-level envelope still exceeded after container revert; leaving spec.resources",
				"pod", record.PodName, "namespace", record.Namespace, "container", record.Container)
		}

		_, err = m.client.CoreV1().Pods(record.Namespace).UpdateResize(ctx, record.PodName, updated, metav1.UpdateOptions{})
		if apierrors.IsInvalid(err) && envelopeChanged {
			m.logger.Info("pod-level envelope restore rejected; retrying container revert only",
				"pod", record.PodName, "namespace", record.Namespace, "container", record.Container)
			fresh, getErr := m.client.CoreV1().Pods(record.Namespace).Get(ctx, record.PodName, metav1.GetOptions{})
			if getErr != nil {
				return fmt.Errorf("getting pod for container-only revert %s/%s: %w", record.Namespace, record.PodName, getErr)
			}
			only := fresh.DeepCopy()
			var ok bool
			before, applied, ok = mergeContainerResources(only, record.Container, revertTarget)
			if !ok {
				m.logger.Info("container not found in pod, skipping revert",
					"pod", record.PodName, "namespace", record.Namespace,
					"container", record.Container)
				return nil
			}
			_, err = m.client.CoreV1().Pods(record.Namespace).UpdateResize(ctx, record.PodName, only, metav1.UpdateOptions{})
		}
		if err != nil && !apierrors.IsConflict(err) && found && !resize.ResourceRequirementsEqual(before, applied) {
			confirm = applied.DeepCopy()
		} else {
			confirm = nil
		}
		if err != nil {
			return fmt.Errorf("reverting resize for pod %s/%s: %w", record.Namespace, record.PodName, err)
		}

		return nil
	})
	if err != nil && confirm != nil {
		// UpdateResize can return after the apiserver stored the revert
		// and the caller context is already canceled. The confirm read
		// uses its own timeout, same as resize confirmation.
		fresh, getErr := confirmPodGet(ctx, m.client.CoreV1().Pods(record.Namespace), record.PodName)
		if getErr == nil && resize.ContainerResourcesMatch(fresh, record.Container, *confirm) {
			m.logger.Info("revert write error after the apiserver committed the original resources; treating as success",
				"pod", record.PodName, "namespace", record.Namespace, "container", record.Container, "writeError", err.Error())
			return nil
		}
	}
	return err
}

func mergeContainerResources(pod *corev1.Pod, name string, target corev1.ResourceRequirements) (before, applied corev1.ResourceRequirements, found bool) {
	if pod == nil {
		return corev1.ResourceRequirements{}, corev1.ResourceRequirements{}, false
	}
	for i, c := range pod.Spec.InitContainers {
		if c.Name == name {
			before = c.Resources
			applied = resize.MergeResources(c.Resources, target)
			pod.Spec.InitContainers[i].Resources = applied
			return before, applied, true
		}
	}
	for i, c := range pod.Spec.Containers {
		if c.Name == name {
			before = c.Resources
			applied = resize.MergeResources(c.Resources, target)
			pod.Spec.Containers[i].Resources = applied
			return before, applied, true
		}
	}
	return corev1.ResourceRequirements{}, corev1.ResourceRequirements{}, false
}

func envelopeRequestString(env *corev1.ResourceRequirements, res corev1.ResourceName) string {
	if env == nil || env.Requests == nil {
		return ""
	}
	q, ok := env.Requests[res]
	if !ok {
		return ""
	}
	return q.String()
}

func containerResources(pod *corev1.Pod, name string) (corev1.ResourceRequirements, bool) {
	if pod == nil {
		return corev1.ResourceRequirements{}, false
	}
	for _, c := range pod.Spec.InitContainers {
		if c.Name == name {
			return c.Resources, true
		}
	}
	for _, c := range pod.Spec.Containers {
		if c.Name == name {
			return c.Resources, true
		}
	}
	return corev1.ResourceRequirements{}, false
}

// podGetter is the pod read used to confirm a revert.
type podGetter interface {
	Get(ctx context.Context, name string, opts metav1.GetOptions) (*corev1.Pod, error)
}

// confirmPodGet reads a pod after a resize write. The parent context may
// already be canceled, so the Get uses a detached timeout. Tests replace
// this to prove RevertPod uses the detached read.
var confirmPodGet = func(ctx context.Context, pods podGetter, name string) (*corev1.Pod, error) {
	confirmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	return pods.Get(confirmCtx, name, metav1.GetOptions{})
}
