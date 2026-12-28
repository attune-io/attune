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

package webhook

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
	rsmetrics "github.com/attune-io/attune/internal/metrics"
	"github.com/attune-io/attune/internal/operatormetrics"
	"github.com/attune-io/attune/internal/validation"
	pkgdefaults "github.com/attune-io/attune/pkg/defaults"
)

// AttunePolicyValidator implements the typed Validator interface for AttunePolicy.
type AttunePolicyValidator struct {
	// SecretAccess, when set, requires the admission user to get each referenced Secret.
	SecretAccess SecretAccessChecker
	// Client loads AttuneDefaults when APIReader is nil. Tests use it.
	// Nil for both keeps the built-in history and does not invent a min.
	Client client.Reader
	// APIReader loads AttuneDefaults from the API server. The manager
	// cache returns "unknown namespace" for a policy outside
	// --watch-namespaces, and that error would deny admission.
	APIReader client.Reader
	// SigV4Allowlist restricts roleArn and operator-identity sigv4 hosts
	// on this policy. An empty list rejects both.
	SigV4Allowlist validation.SigV4Allowlist
}

// defaultsReader prefers the live API reader. The cached client misses
// namespaces outside --watch-namespaces.
func (v *AttunePolicyValidator) defaultsReader() client.Reader {
	if v == nil {
		return nil
	}
	if v.APIReader != nil {
		return v.APIReader
	}
	return v.Client
}

// metricsTenancy is the admission scope for metrics references.
// restrict is false for cluster AttuneDefaults.
type metricsTenancy struct {
	namespace string
	restrict  bool
	allow     validation.SigV4Allowlist
}

const sloNonPrometheusWarning = "sloGuardrails are not evaluated for a Datadog or CloudWatch metrics source; use Prometheus"

const allowResizePreemptionWarning = "allowResizePreemption is true: a Deferred request increase can evict lower-priority pods on the same node"

// allowResizePreemptionAdmissionWarning fires when the effective value is
// true. An explicit true on the policy does not list defaults. A nil field
// merges AttuneDefaults the same way the controller does. An explicit false
// does not warn. The defaults object warns on its own admission.
func allowResizePreemptionAdmissionWarning(ctx context.Context, v *AttunePolicyValidator, policy *attunev1alpha1.AttunePolicy) string {
	if policy == nil {
		return ""
	}
	if pkgdefaults.AllowResizePreemption(policy.Spec.UpdateStrategy) {
		return allowResizePreemptionWarning
	}
	if policy.Spec.UpdateStrategy != nil && policy.Spec.UpdateStrategy.AllowResizePreemption != nil {
		return ""
	}
	if v == nil {
		return ""
	}
	reader := v.defaultsReader()
	if reader == nil {
		return ""
	}
	merged, err := combinedDefaults(ctx, reader, policy.Namespace)
	if err != nil || merged == nil {
		return ""
	}
	if pkgdefaults.AllowResizePreemption(merged.Spec.UpdateStrategy) {
		return allowResizePreemptionWarning
	}
	return ""
}

func nonPrometheusSLOWarning(ms *attunev1alpha1.MetricsSource, guardrails []attunev1alpha1.SLOGuardrail) admission.Warnings {
	if len(guardrails) == 0 || ms == nil {
		return nil
	}
	if ms.Datadog != nil || ms.CloudWatch != nil {
		return admission.Warnings{sloNonPrometheusWarning}
	}
	return nil
}

// ValidateCreate validates a new AttunePolicy.
func (v *AttunePolicyValidator) ValidateCreate(ctx context.Context, policy *attunev1alpha1.AttunePolicy) (admission.Warnings, error) {
	timer := operatormetrics.NewWebhookTimer("validate_create")
	defer timer.Observe()
	w, err := v.validate(ctx, nil, policy)
	if err == nil {
		err = v.checkReferencedSecretAccess(ctx, policy)
	}
	timer.RecordResult(err)
	return w, err
}

// ValidateUpdate validates an updated AttunePolicy.
func (v *AttunePolicyValidator) ValidateUpdate(ctx context.Context, oldPolicy, policy *attunev1alpha1.AttunePolicy) (admission.Warnings, error) {
	timer := operatormetrics.NewWebhookTimer("validate_update")
	defer timer.Observe()
	if oldPolicy != nil && policy != nil && !policy.DeletionTimestamp.IsZero() && equality.Semantic.DeepEqual(oldPolicy.Spec, policy.Spec) {
		timer.RecordResult(nil)
		return nil, nil
	}
	w, err := v.validate(ctx, oldPolicy, policy)
	if err == nil {
		err = v.checkReferencedSecretAccess(ctx, policy)
	}
	timer.RecordResult(err)
	return w, err
}

// ValidateDelete validates an AttunePolicy deletion (always succeeds).
func (v *AttunePolicyValidator) ValidateDelete(ctx context.Context, policy *attunev1alpha1.AttunePolicy) (admission.Warnings, error) {
	return nil, nil
}

func (v *AttunePolicyValidator) effectiveHistory(ctx context.Context, policy *attunev1alpha1.AttunePolicy) (*metav1.Duration, error) {
	if policy != nil && policy.Spec.MetricsSource.HistoryWindow != nil {
		return policy.Spec.MetricsSource.HistoryWindow, nil
	}
	// This lookup reads defaults only to compare a policy surge window with
	// the inherited history. validateDefaultsBounds is a separate read.
	if policy == nil || (!surgeWindowSet(&policy.Spec.CPU) && !surgeWindowSet(&policy.Spec.Memory)) {
		return nil, nil
	}
	reader := v.defaultsReader()
	if reader == nil {
		return nil, nil
	}
	merged, err := combinedDefaults(ctx, reader, policy.Namespace)
	if err != nil {
		return nil, err
	}
	if merged != nil && merged.Spec.MetricsSource != nil {
		return merged.Spec.MetricsSource.HistoryWindow, nil
	}
	return nil, nil
}

func (v *AttunePolicyValidator) validate(ctx context.Context, old, policy *attunev1alpha1.AttunePolicy) (admission.Warnings, error) {
	var warnings admission.Warnings

	// Use a local pointer to avoid mutating the input object.
	us := policy.Spec.UpdateStrategy
	if us == nil {
		us = &attunev1alpha1.UpdateStrategy{}
	}
	if warn := allowResizePreemptionAdmissionWarning(ctx, v, policy); warn != "" {
		warnings = append(warnings, warn)
	}

	// Validate shared ResourceConfig fields (overhead, burstSensitivity,
	// memoryFromCpuRatio, percentile, bounds, startupBoost) for CPU and memory.
	// These checks are shared with AttuneDefaults validation.
	history, err := v.effectiveHistory(ctx, policy)
	if err != nil {
		return warnings, err
	}
	if err := validateResourceConfigFields("cpu", &policy.Spec.CPU, history); err != nil {
		return warnings, err
	}
	if err := validateResourceConfigFields("memory", &policy.Spec.Memory, history); err != nil {
		return warnings, err
	}
	// Built-in defaults fill RequestsOnly after admission. A policy multiplier
	// with no mode would become InvalidConfig at reconcile. Defaults objects
	// may still store the multiplier alone.
	if err := policyMultiplierRequiresMode("cpu", &policy.Spec.CPU); err != nil {
		return warnings, err
	}
	if err := policyMultiplierRequiresMode("memory", &policy.Spec.Memory); err != nil {
		return warnings, err
	}
	if err := validateContainerPolicies(policy, history); err != nil {
		return warnings, err
	}
	if err := v.validateDefaultsBounds(ctx, policy); err != nil {
		return warnings, err
	}

	// Warn if memory startup boost is set (only CPU boost is implemented).
	if policy.Spec.Memory.StartupBoost != nil {
		warnings = append(warnings, "memory.startupBoost has no effect; startup boost only applies to CPU resources")
	}

	// Canary config required when type is Canary
	if us.Type == attunev1alpha1.UpdateTypeCanary && us.Canary == nil {
		return warnings, fmt.Errorf("updateStrategy.canary is required when updateStrategy.type is Canary")
	}

	// GitOps PR automation: when enabled, require repository + token secret.
	if err := validateGitOpsPullRequest(*us); err != nil {
		return warnings, err
	}

	// Canary observationPeriod is a non-pointer, so omitted and 0s are the
	// same value. Both mean the built-in observation period.
	if us.Canary != nil {
		if err := validatePositiveDurationFloor("updateStrategy.canary.observationPeriod",
			us.Canary.ObservationPeriod.Duration); err != nil {
			return warnings, err
		}
		if us.Canary.ObservationPeriod.Duration == 0 {
			warnings = append(warnings, "updateStrategy.canary.observationPeriod is 0; the default observation period will be used")
		}
	}

	// Validate safetyObservationPeriod has a minimum floor.
	if us.SafetyObservationPeriod != nil {
		if err := validateDurationFloorAllowZero("updateStrategy.safetyObservationPeriod",
			us.SafetyObservationPeriod.Duration, sameStoredZero(strategyDuration(old, true), us.SafetyObservationPeriod)); err != nil {
			return warnings, err
		}
	}

	// targetRef must have name or selector, but not both.
	hasName := policy.Spec.TargetRef.Name != nil && *policy.Spec.TargetRef.Name != ""
	hasSelector := policy.Spec.TargetRef.Selector != nil
	if hasSelector {
		sel := policy.Spec.TargetRef.Selector
		selectorEmpty := len(sel.MatchLabels) == 0 && len(sel.MatchExpressions) == 0
		if selectorEmpty {
			return warnings, fmt.Errorf("targetRef.selector must include at least one matchLabels or matchExpressions entry")
		}
	}
	if !hasName && !hasSelector {
		return warnings, fmt.Errorf("targetRef must specify either name or selector")
	}
	if hasName && hasSelector {
		return warnings, fmt.Errorf("targetRef must specify name or selector, not both")
	}

	// Validate targetRef.kind is a supported workload type.
	if !attunev1alpha1.IsSupportedTargetKind(policy.Spec.TargetRef.Kind) {
		return warnings, fmt.Errorf(
			"targetRef.kind %q is not supported; must be one of: %s",
			policy.Spec.TargetRef.Kind, attunev1alpha1.SupportedTargetKindsCSV)
	}

	// Validate cooldown has a minimum floor to prevent resource exhaustion via tight reconciliation loops.
	if us.Cooldown != nil {
		if err := validateDurationFloorAllowZero("updateStrategy.cooldown",
			us.Cooldown.Duration, sameStoredZero(strategyDuration(old, false), us.Cooldown)); err != nil {
			return warnings, err
		}
	}

	// Validate budget caps are non-negative.
	if q := us.MaxTotalCPUIncrease; q != nil && q.MilliValue() < 0 {
		return warnings, fmt.Errorf("updateStrategy.maxTotalCpuIncrease must be non-negative, got %s", q)
	}
	if q := us.MaxTotalMemoryIncrease; q != nil && q.Value() < 0 {
		return warnings, fmt.Errorf("updateStrategy.maxTotalMemoryIncrease must be non-negative, got %s", q)
	}
	if q := us.MaxCPUIncreasePerMinute; q != nil && q.MilliValue() < 0 {
		return warnings, fmt.Errorf("updateStrategy.maxCpuIncreasePerMinute must be non-negative, got %s", q)
	}
	if q := us.MaxMemoryIncreasePerMinute; q != nil && q.Value() < 0 {
		return warnings, fmt.Errorf("updateStrategy.maxMemoryIncreasePerMinute must be non-negative, got %s", q)
	}
	if us.MaxTotalCPUIncrease != nil {
		warnings = append(warnings, "maxTotalCpuIncrease is deprecated; prefer maxCpuIncreasePerMinute so the cap does not depend on reconcileInterval")
	}
	if us.MaxTotalMemoryIncrease != nil {
		warnings = append(warnings, "maxTotalMemoryIncrease is deprecated; prefer maxMemoryIncreasePerMinute so the cap does not depend on reconcileInterval")
	}

	// Validate historyWindow is within reasonable bounds (1h to 720h/30d).
	if policy.Spec.MetricsSource.HistoryWindow != nil {
		hw := policy.Spec.MetricsSource.HistoryWindow.Duration
		if hw < time.Hour {
			return warnings, fmt.Errorf("metricsSource.historyWindow must be at least 1h, got %s", hw)
		}
		if hw > 720*time.Hour {
			return warnings, fmt.Errorf("metricsSource.historyWindow must be at most 720h (30d), got %s", hw)
		}
	}

	// Validate queryStep bounds (10s to 1h).
	if policy.Spec.MetricsSource.QueryStep != nil {
		qs := policy.Spec.MetricsSource.QueryStep.Duration
		if qs < 10*time.Second {
			return warnings, fmt.Errorf("metricsSource.queryStep must be at least 10s, got %s", qs)
		}
		if qs > time.Hour {
			return warnings, fmt.Errorf("metricsSource.queryStep must be at most 1h, got %s", qs)
		}
	}

	// Validate rateWindow bounds (30s to historyWindow).
	if policy.Spec.MetricsSource.RateWindow != nil {
		rw := policy.Spec.MetricsSource.RateWindow.Duration
		if rw < 30*time.Second {
			return warnings, fmt.Errorf("metricsSource.rateWindow must be at least 30s, got %s", rw)
		}
		maxWindow, _ := time.ParseDuration(attunev1alpha1.DefaultHistoryWindow)
		if policy.Spec.MetricsSource.HistoryWindow != nil {
			maxWindow = policy.Spec.MetricsSource.HistoryWindow.Duration
		}
		if rw > maxWindow {
			return warnings, fmt.Errorf("metricsSource.rateWindow (%s) must not exceed historyWindow (%s)", rw, maxWindow)
		}
	}

	if err := exclusiveMetricsProviderError(&policy.Spec.MetricsSource); err != nil {
		return warnings, err
	}
	allow := validation.SigV4Allowlist{}
	if v != nil {
		allow = v.SigV4Allowlist
	}
	if err := validateMetricsSourceProviderFields(&policy.Spec.MetricsSource, metricsTenancy{
		namespace: policy.Namespace,
		restrict:  true,
		allow:     allow,
	}); err != nil {
		return warnings, err
	}
	if us != nil {
		warnings = append(warnings, nonPrometheusSLOWarning(&policy.Spec.MetricsSource, us.SLOGuardrails)...)
	}

	// Validate Prometheus settings if specified.
	if prometheus := policy.Spec.MetricsSource.Prometheus; prometheus != nil {
		if prometheus.Address != "" {
			if err := ValidatePrometheusAddress(prometheus.Address); err != nil {
				return warnings, fmt.Errorf("metricsSource.prometheus.address: %w", err)
			}
		}
		if err := validation.PrometheusQueryParameters(prometheus.QueryParameters); err != nil {
			return warnings, fmt.Errorf("metricsSource.prometheus.queryParameters: %w", err)
		}
	}

	// Validate SLO guardrails.
	var oldGuardrails []attunev1alpha1.SLOGuardrail
	if old != nil && old.Spec.UpdateStrategy != nil {
		oldGuardrails = old.Spec.UpdateStrategy.SLOGuardrails
	}
	if err := validateSLOGuardrails(us.SLOGuardrails, oldGuardrails); err != nil {
		return warnings, err
	}

	// Validate schedule fields.
	if schedule := us.Schedule; schedule != nil {
		if err := validateSchedule(schedule); err != nil {
			return warnings, err
		}
	}

	if err := validateHPATargetBounds(us); err != nil {
		return warnings, err
	}

	// Warn if memory decrease is enabled
	if policy.Spec.Memory.AllowDecrease != nil && *policy.Spec.Memory.AllowDecrease {
		warnings = append(warnings, "memory.allowDecrease is enabled; this carries OOMKill risk")
	}

	// Warn if paused with an active mode.
	if policy.Spec.Paused != nil && *policy.Spec.Paused {
		mode := us.Type
		if mode == attunev1alpha1.UpdateTypeAuto || mode == attunev1alpha1.UpdateTypeOneShot || mode == attunev1alpha1.UpdateTypeCanary {
			warnings = append(warnings, fmt.Sprintf(
				"spec.paused is true but type is %s; no metrics collection or resizes will occur while paused", mode))
		}
	}

	// Warn about settings that have no effect in non-resizing modes.
	warnings = append(warnings, warnIneffectiveSettings(policy)...)

	return warnings, nil
}

// templatePersistenceOnRecommendation reports the Recommend-mode path
// that still honors updateStrategy.schedule.
func templatePersistenceOnRecommendation(policy *attunev1alpha1.AttunePolicy) bool {
	tp := policy.Spec.UpdateStrategy.TemplatePersistence
	return tp != nil && tp.When == attunev1alpha1.TemplatePersistenceOnRecommendation
}

// warnIneffectiveSettings detects configuration combinations that are
// technically valid but have no effect, helping users catch typos and
// misunderstandings before they wonder why nothing is happening.
func warnIneffectiveSettings(policy *attunev1alpha1.AttunePolicy) admission.Warnings {
	var w admission.Warnings
	if policy.Spec.UpdateStrategy == nil {
		return w
	}
	if policy.Spec.TargetRef.Kind == "Rollout" &&
		policy.Spec.UpdateStrategy.InitialSizing != nil &&
		*policy.Spec.UpdateStrategy.InitialSizing {
		w = append(w, "initialSizing does nothing for kind Rollout; CREATE does not resolve a Rollout owner")
	}
	mode := policy.Spec.UpdateStrategy.Type
	isNonResizing := mode == attunev1alpha1.UpdateTypeObserve ||
		mode == attunev1alpha1.UpdateTypeRecommend ||
		mode == ""

	// Settings that only matter when resizes happen.
	if isNonResizing {
		if policy.Spec.UpdateStrategy.InitialSizing != nil && *policy.Spec.UpdateStrategy.InitialSizing {
			kind := policy.Spec.TargetRef.Kind
			if kind != "CronJob" && kind != "Job" {
				w = append(w, fmt.Sprintf("initialSizing has no effect in %s mode; it requires Auto, OneShot, or Canary", mode))
			}
		}
		if policy.Spec.UpdateStrategy.AutoRevert != nil && *policy.Spec.UpdateStrategy.AutoRevert {
			w = append(w, fmt.Sprintf("autoRevert has no effect in %s mode; no resizes occur to revert", mode))
		}
		if len(policy.Spec.UpdateStrategy.SLOGuardrails) > 0 {
			w = append(w, fmt.Sprintf("sloGuardrails have no effect in %s mode; no resizes occur to guard", mode))
		}
		if policy.Spec.UpdateStrategy.Schedule != nil {
			if mode == attunev1alpha1.UpdateTypeRecommend && templatePersistenceOnRecommendation(policy) {
				w = append(w, "schedule does not gate resizes in Recommend mode; it still gates template updates when templatePersistence.when is OnRecommendation")
			} else {
				w = append(w, fmt.Sprintf("schedule has no effect in %s mode; no resizes occur to schedule", mode))
			}
		}
		if policy.Spec.UpdateStrategy.ResizeMethod != "" {
			w = append(w, fmt.Sprintf("resizeMethod has no effect in %s mode; no resizes occur", mode))
		}
		if policy.Spec.UpdateStrategy.MaxTotalCPUIncrease != nil {
			w = append(w, fmt.Sprintf("maxTotalCpuIncrease has no effect in %s mode; no resizes occur", mode))
		}
		if policy.Spec.UpdateStrategy.MaxTotalMemoryIncrease != nil {
			w = append(w, fmt.Sprintf("maxTotalMemoryIncrease has no effect in %s mode; no resizes occur", mode))
		}
		if policy.Spec.UpdateStrategy.MaxCPUIncreasePerMinute != nil {
			w = append(w, fmt.Sprintf("maxCpuIncreasePerMinute has no effect in %s mode; no resizes occur", mode))
		}
		if policy.Spec.UpdateStrategy.MaxMemoryIncreasePerMinute != nil {
			w = append(w, fmt.Sprintf("maxMemoryIncreasePerMinute has no effect in %s mode; no resizes occur", mode))
		}
	}

	// Export in Observe mode produces nothing (no recommendations surfaced).
	if mode == attunev1alpha1.UpdateTypeObserve {
		if policy.Spec.UpdateStrategy.Export.ConfigMapEnabled() {
			w = append(w, "export.configMap has no effect in Observe mode; recommendations are not surfaced")
		}
		if policy.Spec.UpdateStrategy.Export != nil && policy.Spec.UpdateStrategy.Export.PullRequest != nil &&
			policy.Spec.UpdateStrategy.Export.PullRequest.Enabled != nil &&
			*policy.Spec.UpdateStrategy.Export.PullRequest.Enabled {
			w = append(w, "export.pullRequest has no effect in Observe mode; recommendations are not surfaced")
		}
	}

	// Template persistence: AfterSuccessfulResize needs a resizing mode.
	if policy.Spec.UpdateStrategy.TemplatePersistence != nil &&
		policy.Spec.UpdateStrategy.TemplatePersistence.Enabled != nil &&
		*policy.Spec.UpdateStrategy.TemplatePersistence.Enabled {
		when := policy.Spec.UpdateStrategy.TemplatePersistence.When
		if when == "" {
			when = attunev1alpha1.TemplatePersistenceAfterSuccessfulResize
		}
		if when == attunev1alpha1.TemplatePersistenceAfterSuccessfulResize && isNonResizing {
			w = append(w, fmt.Sprintf("templatePersistence.when=AfterSuccessfulResize has no effect in %s mode; use OnRecommendation or a resizing mode", mode))
		}
		if mode == attunev1alpha1.UpdateTypeObserve {
			w = append(w, "templatePersistence has no effect in Observe mode; recommendations are not applied")
		}
	}

	// Canary config outside Canary mode.
	if policy.Spec.UpdateStrategy.Canary != nil && mode != attunev1alpha1.UpdateTypeCanary {
		w = append(w, fmt.Sprintf("canary configuration has no effect in %s mode", mode))
	}

	// SLO guardrails with autoRevert disabled.
	if len(policy.Spec.UpdateStrategy.SLOGuardrails) > 0 && !isNonResizing {
		if policy.Spec.UpdateStrategy.AutoRevert != nil && !*policy.Spec.UpdateStrategy.AutoRevert {
			w = append(w, "sloGuardrails are configured but autoRevert is false; SLO breaches will be detected but not acted on")
		}
	}

	// SLO guardrails with VPA source (no Prometheus query interface).
	if len(policy.Spec.UpdateStrategy.SLOGuardrails) > 0 && policy.Spec.MetricsSource.VPA != nil {
		w = append(w, "sloGuardrails require a Prometheus-compatible metrics source; VPA source does not support PromQL queries")
	}

	// Runtime profile guidance vs live memory decrease.
	switch policy.Spec.RuntimeProfile {
	case "java", "python", "nodejs":
		if policy.Spec.Memory.AllowDecrease != nil && *policy.Spec.Memory.AllowDecrease {
			w = append(w, fmt.Sprintf(
				"runtimeProfile=%s recommends against live memory decreases (many runtimes do not shrink heaps on cgroup limit change); prefer allowDecrease=false and/or memory resizePolicy RestartContainer",
				policy.Spec.RuntimeProfile,
			))
		}
	}

	// maxConcurrentResizes > 1 in OneShot mode.
	if mode == attunev1alpha1.UpdateTypeOneShot && policy.Spec.UpdateStrategy.MaxConcurrentResizes > 1 {
		w = append(w, "maxConcurrentResizes > 1 has no effect in OneShot mode; OneShot applies at most one needing pod per cycle and skips already-at-target or blocked replicas.")
	}

	// memoryFromCpuRatio makes memory percentile/overhead redundant.
	if policy.Spec.Memory.MemoryFromCPURatio != nil && *policy.Spec.Memory.MemoryFromCPURatio != "" {
		if policy.Spec.Memory.Percentile != 0 {
			w = append(w, "memory.percentile has no effect when memoryFromCpuRatio is set; memory is derived from CPU")
		}
		if policy.Spec.Memory.Overhead != "" {
			w = append(w, "memory.overhead has no effect when memoryFromCpuRatio is set; memory is derived from CPU")
		}
	}

	return w
}

// validateGitOpsPullRequest checks required fields and apiUrl when
// updateStrategy.export.pullRequest.enabled is true. Shared by AttunePolicy
// and AttuneDefaults because MergeDefaults copies Export onto policies.
func validateGitOpsPullRequest(us attunev1alpha1.UpdateStrategy) error {
	if us.Export == nil || us.Export.PullRequest == nil ||
		us.Export.PullRequest.Enabled == nil || !*us.Export.PullRequest.Enabled {
		return nil
	}
	pr := us.Export.PullRequest
	if pr.Repository == "" {
		return fmt.Errorf("updateStrategy.export.pullRequest.repository is required when pullRequest.enabled is true")
	}
	if pr.TokenSecretRef == nil || pr.TokenSecretRef.Name == "" || pr.TokenSecretRef.Key == "" {
		return fmt.Errorf("updateStrategy.export.pullRequest.tokenSecretRef.name and key are required when pullRequest.enabled is true")
	}
	if pr.Provider != "" && pr.Provider != "github" && pr.Provider != "gitlab" {
		return fmt.Errorf("updateStrategy.export.pullRequest.provider must be github or gitlab")
	}
	// apiUrl is optional (defaults to github.com / gitlab.com). When set,
	// require https and reject private/metadata/userinfo so a malicious
	// spec cannot aim the operator's bearer token at in-cluster or
	// cloud metadata endpoints. This is stricter than PrometheusAddress.
	if pr.APIURL != "" {
		if err := validation.GitOpsAPIURLAllowingPrivate(pr.APIURL, pr.AllowPrivateEndpoints); err != nil {
			return fmt.Errorf("updateStrategy.export.pullRequest.apiUrl: %w", err)
		}
	}
	return nil
}

func validateOverhead(resource, overhead string) error {
	if overhead == "" {
		return nil
	}
	v, err := strconv.ParseFloat(overhead, 64)
	if err != nil {
		return fmt.Errorf("%s.overhead %q is not a valid number: %w", resource, overhead, err)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fmt.Errorf("%s.overhead must be a finite number, got %s", resource, overhead)
	}
	if v < 0 {
		return fmt.Errorf("%s.overhead must be non-negative, got %s", resource, overhead)
	}
	// Upper bound prevents excessive resource allocation that could exhaust nodes.
	// 900% overhead = 10x multiplier, matching the old overhead max of 10.0.
	if v > 900 {
		return fmt.Errorf("%s.overhead must be <= 900, got %s", resource, overhead)
	}
	return nil
}

// policyMultiplierRequiresMode rejects a set multiplier unless this policy
// block already says RequestsAndLimits. Empty multiplier stays unset.
// RequestsOnly is reported by validateLimitMultiplier.
func policyMultiplierRequiresMode(prefix string, rc *attunev1alpha1.ResourceConfig) error {
	if rc.LimitMultiplier == nil || *rc.LimitMultiplier == "" {
		return nil
	}
	if rc.ControlledValues != nil && *rc.ControlledValues == attunev1alpha1.ControlledRequestsAndLimits {
		return nil
	}
	return fmt.Errorf("%s.limitMultiplier requires %s.controlledValues RequestsAndLimits, or remove the multiplier", prefix, prefix)
}

func validateLimitMultiplier(prefix string, rc *attunev1alpha1.ResourceConfig) error {
	if rc == nil || rc.LimitMultiplier == nil || *rc.LimitMultiplier == "" {
		return nil
	}
	field := prefix + ".limitMultiplier"
	v, err := strconv.ParseFloat(*rc.LimitMultiplier, 64)
	if err != nil {
		return fmt.Errorf("%s %q is not a valid number: %w", field, *rc.LimitMultiplier, err)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fmt.Errorf("%s must be a finite number, got %s", field, *rc.LimitMultiplier)
	}
	if v <= 0 {
		return fmt.Errorf("%s must be positive, got %s", field, *rc.LimitMultiplier)
	}
	// Kubernetes cannot store a request above its limit. A multiple in
	// (0, 1) would make ClampRequestsToLimits lower the request.
	if v < 1 {
		return fmt.Errorf("%s must be >= 1, got %s", field, *rc.LimitMultiplier)
	}
	if v > float64(attunev1alpha1.MaxLimitMultiplier) {
		return fmt.Errorf("%s must be <= %d, got %s", field, attunev1alpha1.MaxLimitMultiplier, *rc.LimitMultiplier)
	}
	cv := ""
	if rc.ControlledValues != nil {
		cv = *rc.ControlledValues
	}
	if cv == attunev1alpha1.ControlledRequestsOnly {
		return fmt.Errorf("%s cannot be set when %s.controlledValues is RequestsOnly", field, prefix)
	}
	return nil
}

func validateHPATargetBounds(us *attunev1alpha1.UpdateStrategy) error {
	if us == nil || us.HPATargetBounds == nil {
		return nil
	}
	if err := validateHPATargetBound("updateStrategy.hpaTargetBounds.cpu", us.HPATargetBounds.CPU); err != nil {
		return err
	}
	return validateHPATargetBound("updateStrategy.hpaTargetBounds.memory", us.HPATargetBounds.Memory)
}

func validateHPATargetBound(field string, bound *attunev1alpha1.HPATargetBound) error {
	if bound == nil {
		return nil
	}
	if err := validateHPATargetPercent(field+".min", bound.Min); err != nil {
		return err
	}
	if err := validateHPATargetPercent(field+".max", bound.Max); err != nil {
		return err
	}
	if bound.Min != nil && bound.Max != nil && *bound.Max < *bound.Min {
		return fmt.Errorf("%s.max (%d) must be >= min (%d)", field, *bound.Max, *bound.Min)
	}
	return nil
}

func validateHPATargetPercent(field string, value *int32) error {
	if value == nil {
		return nil
	}
	if *value < 1 || *value > 10000 {
		return fmt.Errorf("%s must be from 1 to 10000, got %d", field, *value)
	}
	return nil
}

func validateSurge(prefix string, rc *attunev1alpha1.ResourceConfig, history *metav1.Duration) error {
	if rc == nil || rc.Surge == nil {
		return nil
	}
	if err := validateSurgeTriggerRatio(prefix, rc.Surge.TriggerRatio); err != nil {
		return err
	}
	if p := rc.Surge.Percentile; p != nil {
		switch *p {
		case 50, 90, 95, 99:
		default:
			return fmt.Errorf("%s.surge.percentile %d is not supported; must be one of: 50, 90, 95, 99", prefix, *p)
		}
	}
	if rc.Surge.Window == nil {
		return nil
	}
	d := rc.Surge.Window.Duration
	if d < attunev1alpha1.MinSurgeWindow {
		if d == 0 {
			return fmt.Errorf("%s.surge.window must be at least 5m, or omit it", prefix)
		}
		return fmt.Errorf("%s.surge.window must be at least 5m, got %s", prefix, d)
	}
	limit := surgeHistoryLimit(history)
	if d > limit {
		return fmt.Errorf("%s.surge.window (%s) must not exceed historyWindow (%s)", prefix, d, limit)
	}
	return nil
}

func validateSurgeTriggerRatio(prefix, raw string) error {
	if raw == "" {
		return nil
	}
	field := prefix + ".surge.triggerRatio"
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return fmt.Errorf("%s %q is not a valid number: %w", field, raw, err)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fmt.Errorf("%s must be a finite number, got %s", field, raw)
	}
	if v <= 1 {
		return fmt.Errorf("%s must be greater than 1, got %s", field, raw)
	}
	if v > float64(attunev1alpha1.MaxSurgeTriggerRatio) {
		return fmt.Errorf("%s must be <= %d, got %s", field, attunev1alpha1.MaxSurgeTriggerRatio, raw)
	}
	return nil
}

// surgeWindowSet reports whether rc sets surge.window, the only field
// validated against the effective history window.
func surgeWindowSet(rc *attunev1alpha1.ResourceConfig) bool {
	return rc != nil && rc.Surge != nil && rc.Surge.Window != nil
}

func surgeHistoryLimit(history *metav1.Duration) time.Duration {
	maxWindow, _ := time.ParseDuration(attunev1alpha1.DefaultHistoryWindow)
	if history != nil {
		maxWindow = history.Duration
	}
	return maxWindow
}

func validateOOMBump(prefix string, rc *attunev1alpha1.ResourceConfig) error {
	if rc == nil || rc.OOMBump == nil {
		return nil
	}
	if prefix != "memory" {
		return fmt.Errorf("%s.oomBump is only valid on memory", prefix)
	}
	block := rc.OOMBump
	if block.Ratio != nil {
		if err := validateOOMBumpRatio(prefix, *block.Ratio); err != nil {
			return err
		}
	}
	if block.MinBump != nil && block.MinBump.Sign() <= 0 {
		return fmt.Errorf("%s.oomBump.minBump must be positive, got %s", prefix, block.MinBump.String())
	}
	if block.MaxBumps != nil {
		n := *block.MaxBumps
		if n < 1 || n > attunev1alpha1.MaxOOMBumpMaxBumps {
			return fmt.Errorf("%s.oomBump.maxBumps must be between 1 and %d, got %d", prefix, attunev1alpha1.MaxOOMBumpMaxBumps, n)
		}
	}
	if block.Hold != nil {
		d := block.Hold.Duration
		if d < attunev1alpha1.MinOOMBumpHold || d > attunev1alpha1.MaxOOMBumpHold {
			return fmt.Errorf("%s.oomBump.hold must be between 1m and 168h, got %s", prefix, d)
		}
	}
	return nil
}

func validateOOMBumpRatio(prefix, raw string) error {
	field := prefix + ".oomBump.ratio"
	if raw == "" {
		return fmt.Errorf("%s must not be empty", field)
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return fmt.Errorf("%s %q is not a valid number: %w", field, raw, err)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fmt.Errorf("%s must be a finite number, got %s", field, raw)
	}
	if v <= 0 {
		return fmt.Errorf("%s must be positive, got %s", field, raw)
	}
	if v < 1 {
		return fmt.Errorf("%s must be >= 1, got %s", field, raw)
	}
	if v > float64(attunev1alpha1.MaxOOMBumpRatio) {
		return fmt.Errorf("%s must be <= %d, got %s", field, attunev1alpha1.MaxOOMBumpRatio, raw)
	}
	return nil
}

func validateMemoryFromCPURatio(fieldPath string, ratio *string) error {
	if ratio == nil || *ratio == "" {
		return nil
	}
	v, err := strconv.ParseFloat(*ratio, 64)
	if err != nil {
		return fmt.Errorf("%s %q is not a valid number: %w", fieldPath, *ratio, err)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fmt.Errorf("%s must be a finite number, got %s", fieldPath, *ratio)
	}
	if v <= 0 {
		return fmt.Errorf("%s must be positive, got %s", fieldPath, *ratio)
	}
	if v > 1000 { //nolint:mnd // 1000 matches the controller ceiling for GiB-per-core ratios
		return fmt.Errorf("%s must be <= 1000, got %s", fieldPath, *ratio)
	}
	return nil
}

func validateBurstSensitivity(resource string, value *string) error {
	if value == nil {
		return nil
	}
	v, err := strconv.ParseFloat(*value, 64)
	if err != nil {
		return fmt.Errorf("%s.burstSensitivity %q is not a valid number: %w", resource, *value, err)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fmt.Errorf("%s.burstSensitivity must be a finite number, got %s", resource, *value)
	}
	if v < 0 {
		return fmt.Errorf("%s.burstSensitivity must be non-negative, got %s", resource, *value)
	}
	if v > 1.0 {
		return fmt.Errorf("%s.burstSensitivity must be <= 1.0, got %s", resource, *value)
	}
	return nil
}

func validateDurationFloorAllowZero(field string, d time.Duration, allowStoredZero bool) error {
	if d == 0 {
		if allowStoredZero {
			return nil
		}
		return fmt.Errorf("%s must be at least 1m, or omit the field for the default", field)
	}
	return validatePositiveDurationFloor(field, d)
}

func sameStoredZero(old, neu *metav1.Duration) bool {
	return old != nil && neu != nil && old.Duration == 0 && neu.Duration == 0
}

func strategyDuration(policy *attunev1alpha1.AttunePolicy, safety bool) *metav1.Duration {
	if policy == nil || policy.Spec.UpdateStrategy == nil {
		return nil
	}
	if safety {
		return policy.Spec.UpdateStrategy.SafetyObservationPeriod
	}
	return policy.Spec.UpdateStrategy.Cooldown
}

// validatePositiveDurationFloor allows zero. Canary observationPeriod is a
// non-pointer duration, so omitted and 0s are the same value and both mean
// the built-in observation period.
func validatePositiveDurationFloor(field string, d time.Duration) error {
	const minFloor = time.Minute
	if d < 0 {
		return fmt.Errorf("%s must be non-negative, got %s", field, d)
	}
	if d > 0 && d < minFloor {
		return fmt.Errorf("%s must be at least %s, got %s", field, minFloor, d)
	}
	return nil
}

// validWeekdays is the set of accepted day-of-week names (case-insensitive).
var validWeekdays = map[string]bool{
	"monday": true, "tuesday": true, "wednesday": true,
	"thursday": true, "friday": true, "saturday": true, "sunday": true,
}

func validateSchedule(schedule *attunev1alpha1.ResizeSchedule) error {
	// Validate timezone.
	if tz := schedule.Timezone; tz != "" {
		if _, err := time.LoadLocation(tz); err != nil {
			return fmt.Errorf("updateStrategy.schedule.timezone %q is not a valid IANA timezone: %w", tz, err)
		}
	}

	// Validate days of week.
	for _, day := range schedule.DaysOfWeek {
		if !validWeekdays[strings.ToLower(day)] {
			return fmt.Errorf("updateStrategy.schedule.daysOfWeek contains invalid day %q; valid values: Monday, Tuesday, Wednesday, Thursday, Friday, Saturday, Sunday", day)
		}
	}

	// Validate time windows (defense-in-depth; CRD pattern also validates).
	for i, w := range schedule.Windows {
		if err := validateHHMM(fmt.Sprintf("schedule.windows[%d].start", i), w.Start); err != nil {
			return err
		}
		if err := validateHHMM(fmt.Sprintf("schedule.windows[%d].end", i), w.End); err != nil {
			return err
		}
		if w.Start == w.End {
			return fmt.Errorf("updateStrategy.schedule.windows[%d] is empty: start and end are both %q, and the end minute is exclusive", i, w.Start)
		}
	}

	return nil
}

func validateHHMM(field, value string) error {
	if len(value) != 5 || value[2] != ':' {
		return fmt.Errorf("updateStrategy.%s %q must be in HH:MM format", field, value)
	}
	h, err1 := strconv.Atoi(value[:2])
	m, err2 := strconv.Atoi(value[3:])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return fmt.Errorf("updateStrategy.%s %q is not a valid time (00:00-23:59)", field, value)
	}
	return nil
}

// validateSLOGuardrails validates all SLO guardrail entries.
func validateSLOGuardrails(guardrails, previous []attunev1alpha1.SLOGuardrail) error {
	names := make(map[string]bool, len(guardrails))
	for i, g := range guardrails {
		if g.Name == "" {
			return fmt.Errorf("updateStrategy.sloGuardrails[%d].name is required", i)
		}
		if names[g.Name] {
			return fmt.Errorf("updateStrategy.sloGuardrails[%d].name %q is duplicated", i, g.Name)
		}
		names[g.Name] = true

		if g.Query == "" {
			return fmt.Errorf("updateStrategy.sloGuardrails[%d].query is required", i)
		}

		if g.Threshold == "" {
			return fmt.Errorf("updateStrategy.sloGuardrails[%d].threshold is required", i)
		}
		tv, err := strconv.ParseFloat(g.Threshold, 64)
		if err != nil {
			return fmt.Errorf("updateStrategy.sloGuardrails[%d].threshold %q is not a valid number: %w", i, g.Threshold, err)
		}
		if math.IsNaN(tv) || math.IsInf(tv, 0) {
			return fmt.Errorf("updateStrategy.sloGuardrails[%d].threshold must be a finite number, got %s", i, g.Threshold)
		}

		if g.Comparison != "" && g.Comparison != "above" && g.Comparison != "below" {
			return fmt.Errorf("updateStrategy.sloGuardrails[%d].comparison must be \"above\" or \"below\", got %q", i, g.Comparison)
		}

		if g.EvaluationWindow != nil {
			allowZero := i < len(previous) && sameStoredZero(previous[i].EvaluationWindow, g.EvaluationWindow)
			if err := validateDurationFloorAllowZero(
				fmt.Sprintf("updateStrategy.sloGuardrails[%d].evaluationWindow", i),
				g.EvaluationWindow.Duration, allowZero); err != nil {
				return err
			}
		}
	}
	return nil
}

func exclusiveMetricsProviderError(ms *attunev1alpha1.MetricsSource) error {
	if ms == nil {
		return nil
	}
	n := 0
	if ms.Prometheus != nil {
		n++
	}
	if ms.Datadog != nil {
		n++
	}
	if ms.CloudWatch != nil {
		n++
	}
	if ms.VPA != nil {
		n++
	}
	if n > 1 {
		return fmt.Errorf("metricsSource: at most one of prometheus, datadog, cloudwatch, or vpa may be set")
	}
	return nil
}

func validateMetricsSourceProviderFields(ms *attunev1alpha1.MetricsSource, tenancy metricsTenancy) error {
	if ms == nil {
		return nil
	}
	if vpa := ms.VPA; vpa != nil {
		if vpa.Name == "" {
			return fmt.Errorf("metricsSource.vpa.name is required")
		}
		if err := validation.VPANamespace(tenancy.namespace, vpa.Namespace, !tenancy.restrict); err != nil {
			return err
		}
	}
	if prometheus := ms.Prometheus; prometheus != nil {
		if prometheus.BearerTokenSecret != nil && strings.Contains(prometheus.BearerTokenSecret.Name, "/") {
			return fmt.Errorf("metricsSource.prometheus.bearerTokenSecret.name must not contain '/'; secrets are read from the policy's namespace")
		}
		if err := validatePrometheusSigV4(prometheus); err != nil {
			return err
		}
		if tenancy.restrict && prometheus.SigV4 != nil {
			if err := validation.SigV4PolicyAllowed(prometheus.Address, prometheus.SigV4.RoleARN, tenancy.allow); err != nil {
				return err
			}
		}
	}
	if dd := ms.Datadog; dd != nil {
		if err := validation.DatadogSite(dd.Site); err != nil {
			return fmt.Errorf("metricsSource.datadog.site: %w", err)
		}
		if dd.APIKeySecretRef == nil || dd.APIKeySecretRef.Name == "" {
			return fmt.Errorf("metricsSource.datadog.apiKeySecretRef.name is required")
		}
		if dd.APIKeySecretRef.Key == "" {
			return fmt.Errorf("metricsSource.datadog.apiKeySecretRef.key is required")
		}
		if strings.Contains(dd.APIKeySecretRef.Name, "/") {
			return fmt.Errorf("metricsSource.datadog.apiKeySecretRef.name must not contain '/'; secrets are read from the policy's namespace")
		}
	}
	if cw := ms.CloudWatch; cw != nil {
		if cw.Region == "" {
			return fmt.Errorf("metricsSource.cloudwatch.region is required")
		}
		if cw.ClusterName == "" {
			return fmt.Errorf("metricsSource.cloudwatch.clusterName is required")
		}
		if err := validation.CloudWatchClusterName(cw.ClusterName); err != nil {
			return fmt.Errorf("metricsSource.cloudwatch.clusterName: %w", err)
		}
		if err := validation.CloudWatchRoleARN(cw.RoleARN); err != nil {
			return fmt.Errorf("metricsSource.cloudwatch.roleArn: %w", err)
		}
		if tenancy.restrict {
			if err := validation.CloudWatchRoleAllowed(cw.RoleARN, tenancy.allow); err != nil {
				return err
			}
		}
		switch cw.CPUUnit {
		case "", attunev1alpha1.DefaultCloudWatchCPUUnit, "Cores", "Nanocores":
		default:
			return fmt.Errorf("metricsSource.cloudwatch.cpuUnit must be Millicores, Cores, or Nanocores, got %q", cw.CPUUnit)
		}
	}
	if m := ms.CPURecordingMetric; m != "" && !rsmetrics.ValidRecordingMetricName(m) {
		return fmt.Errorf("metricsSource.cpuRecordingMetric: invalid metric name %q", m)
	}
	if m := ms.MemoryRecordingMetric; m != "" && !rsmetrics.ValidRecordingMetricName(m) {
		return fmt.Errorf("metricsSource.memoryRecordingMetric: invalid metric name %q", m)
	}
	switch ms.PodAggregation {
	case "", "Max", "Avg", "None":
	default:
		return fmt.Errorf("metricsSource.podAggregation: must be Max, Avg, or None, got %q", ms.PodAggregation)
	}
	return nil
}

func hopByHopHeader(name string) bool {
	switch strings.ToLower(name) {
	case "host", "connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailer", "transfer-encoding", "upgrade":
		return true
	default:
		return false
	}
}

func validatePrometheusSigV4(prometheus *attunev1alpha1.PrometheusConfig) error {
	if prometheus == nil || prometheus.SigV4 == nil {
		return nil
	}
	if strings.TrimSpace(prometheus.SigV4.Region) == "" {
		return fmt.Errorf("metricsSource.prometheus.sigv4.region is required")
	}
	if prometheus.BearerTokenSecret != nil {
		return fmt.Errorf("metricsSource.prometheus.sigv4 cannot be combined with bearerTokenSecret")
	}
	for name := range prometheus.Headers {
		if strings.EqualFold(name, "Authorization") {
			return fmt.Errorf("metricsSource.prometheus.sigv4 cannot be combined with an Authorization header")
		}
		if strings.HasPrefix(strings.ToLower(name), "x-amz-") || hopByHopHeader(name) {
			return fmt.Errorf("metricsSource.prometheus.sigv4 cannot be combined with header %q", name)
		}
	}
	if err := validation.CloudWatchRoleARN(prometheus.SigV4.RoleARN); err != nil {
		return fmt.Errorf("metricsSource.prometheus.sigv4.roleArn: %w", err)
	}
	return nil
}

// validateDefaultsBounds rejects a defaults min that sits above a max
// already set on the policy or a container. The list runs only when some
// effective side still omits min and already has a max. A nil client does
// not invent a floor.
func (v *AttunePolicyValidator) validateDefaultsBounds(ctx context.Context, policy *attunev1alpha1.AttunePolicy) error {
	if policy == nil || !omittedMinWithKnownMax(policy) {
		return nil
	}
	reader := v.defaultsReader()
	if reader == nil {
		return nil
	}
	nsDefaults, clusterDefaults, err := defaultsLayers(ctx, reader, policy.Namespace)
	if err != nil {
		return err
	}
	merged := pkgdefaults.CombineDefaultsLayers(clusterDefaults, nsDefaults)
	if merged == nil {
		return nil
	}
	copy := policy.DeepCopy()
	pkgdefaults.MergeDefaults(copy, merged)
	if err := defaultsBoundSide("", "cpu", &policy.Spec.CPU, &copy.Spec.CPU, nsDefaults, clusterDefaults, false); err != nil {
		return err
	}
	if err := defaultsBoundSide("", "memory", &policy.Spec.Memory, &copy.Spec.Memory, nsDefaults, clusterDefaults, true); err != nil {
		return err
	}
	return defaultsContainerBounds(policy, copy, nsDefaults, clusterDefaults)
}

func omittedMinWithKnownMax(policy *attunev1alpha1.AttunePolicy) bool {
	if minOmittedMaxSet(&policy.Spec.CPU) || minOmittedMaxSet(&policy.Spec.Memory) {
		return true
	}
	seen := map[string]struct{}{}
	for i := range policy.Spec.ContainerPolicies {
		name := policy.Spec.ContainerPolicies[i].ContainerName
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		cpu, mem := attunev1alpha1.EffectiveContainerResources(policy, name)
		if minOmittedMaxSet(&cpu) || minOmittedMaxSet(&mem) {
			return true
		}
	}
	return false
}

func minOmittedMaxSet(rc *attunev1alpha1.ResourceConfig) bool {
	return rc != nil && rc.MinAllowed == nil && rc.MaxAllowed != nil
}

func defaultsContainerBounds(original, merged *attunev1alpha1.AttunePolicy, nsDefaults, clusterDefaults *attunev1alpha1.AttuneDefaults) error {
	seen := map[string]struct{}{}
	for i := range original.Spec.ContainerPolicies {
		name := original.Spec.ContainerPolicies[i].ContainerName
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		beforeCPU, beforeMem := attunev1alpha1.EffectiveContainerResources(original, name)
		afterCPU, afterMem := attunev1alpha1.EffectiveContainerResources(merged, name)
		if err := defaultsBoundSide(name, "cpu", &beforeCPU, &afterCPU, nsDefaults, clusterDefaults, false); err != nil {
			return err
		}
		if err := defaultsBoundSide(name, "memory", &beforeMem, &afterMem, nsDefaults, clusterDefaults, true); err != nil {
			return err
		}
	}
	return nil
}

func defaultsBoundSide(container, side string, before, after *attunev1alpha1.ResourceConfig, nsDefaults, clusterDefaults *attunev1alpha1.AttuneDefaults, memory bool) error {
	if before == nil || before.MaxAllowed == nil || before.MinAllowed != nil {
		return nil
	}
	if after == nil || after.MinAllowed == nil {
		return nil
	}
	if after.MinAllowed.Cmp(*before.MaxAllowed) <= 0 {
		return nil
	}
	origin, ok := defaultsMinOrigin(nsDefaults, clusterDefaults, memory)
	if !ok {
		return nil
	}
	if container == "" {
		return fmt.Errorf("%s minAllowed (%s) from %s is above maxAllowed (%s) on the policy",
			side, after.MinAllowed.String(), origin, before.MaxAllowed.String())
	}
	return fmt.Errorf("containerPolicies %q %s minAllowed (%s) from %s is above maxAllowed (%s)",
		container, side, after.MinAllowed.String(), origin, before.MaxAllowed.String())
}

func defaultsMinOrigin(nsDefaults, clusterDefaults *attunev1alpha1.AttuneDefaults, memory bool) (string, bool) {
	if layerHasMin(nsDefaults, memory) {
		return fmt.Sprintf("AttuneNamespaceDefaults %s/%s", nsDefaults.Namespace, nsDefaults.Name), true
	}
	if layerHasMin(clusterDefaults, memory) {
		return fmt.Sprintf("AttuneDefaults %q", clusterDefaults.Name), true
	}
	return "", false
}

func layerHasMin(obj *attunev1alpha1.AttuneDefaults, memory bool) bool {
	if obj == nil {
		return false
	}
	rc := obj.Spec.CPU
	if memory {
		rc = obj.Spec.Memory
	}
	return rc != nil && rc.MinAllowed != nil
}

// ValidatePrometheusAddress delegates to the shared validation package.
// Kept as a wrapper for backward compatibility with webhook callers.
func ValidatePrometheusAddress(address string) error {
	return validation.PrometheusAddress(address)
}
