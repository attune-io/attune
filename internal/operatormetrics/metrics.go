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

// Package operatormetrics exposes Prometheus metrics from the
// attune operator itself.
package operatormetrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	ResizeTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_resize_total",
			Help: "Total number of resize operations performed",
		},
		[]string{"namespace", "workload", "resource", "result"},
	)

	RevertsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_reverts_total",
			Help: "Total number of resize reverts triggered",
		},
		[]string{"namespace", "workload", "reason"},
	)

	ThrottleDeferredTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_throttle_deferred_total",
			Help: "Total number of throttle safety checks deferred due to grace period",
		},
		[]string{"namespace", "workload"},
	)

	RecommendationCPU = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "attune_recommendation_cpu_cores",
			Help: "Recommended CPU cores per workload/container",
		},
		[]string{"namespace", "workload", "container"},
	)

	RecommendationMemory = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "attune_recommendation_memory_bytes",
			Help: "Recommended memory bytes per workload/container",
		},
		[]string{"namespace", "workload", "container"},
	)

	SavingsCPU = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "attune_savings_cpu_cores_total",
			Help: "Current CPU request gap in cores for one policy (live request minus recommended). Zero when pods already match. Sum by namespace for the namespace total.",
		},
		[]string{"namespace", "policy"},
	)

	SavingsMemory = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "attune_savings_memory_bytes_total",
			Help: "Current memory request gap in bytes for one policy (live request minus recommended). Zero when pods already match. Sum by namespace for the namespace total.",
		},
		[]string{"namespace", "policy"},
	)

	SavingsEstimatedMonthly = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "attune_savings_estimated_monthly_dollars",
			Help: "Estimated monthly USD cost of the current request gap for one policy. Zero when pods already match. Sum by namespace for the namespace total.",
		},
		[]string{"namespace", "policy"},
	)

	Confidence = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "attune_confidence",
			Help: "Recommendation confidence score (0-1) per workload/container",
		},
		[]string{"namespace", "workload", "container"},
	)

	ResizeDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "attune_resize_duration_seconds",
			Help:    "Duration of individual pod resize operations",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"namespace", "workload"},
	)

	ReconcileErrorsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_reconcile_errors_total",
			Help: "Total number of reconciliation errors by type",
		},
		[]string{"error_type"},
	)

	ReconcileDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "attune_reconcile_duration_seconds",
			Help:    "Duration of reconciliation loops",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"controller", "namespace", "policy"},
	)

	PrometheusQueryDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "attune_prometheus_query_duration_seconds",
			Help:    "Duration of metrics backend queries (Prometheus, Datadog, or CloudWatch)",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"query_type"},
	)

	PrometheusQueryErrors = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_prometheus_query_errors_total",
			Help: "Total number of metrics backend query errors (Prometheus, Datadog, or CloudWatch)",
		},
		[]string{"namespace", "query_type"},
	)

	WebhookValidationTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_webhook_validation_total",
			Help: "Total number of webhook admission decisions",
		},
		[]string{"operation", "result"},
	)

	WebhookDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "attune_webhook_duration_seconds",
			Help:    "Duration of webhook validation and defaulting operations",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"operation"},
	)

	ScheduleSkippedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_schedule_skipped_total",
			Help: "Total resize cycles skipped due to schedule window constraints",
		},
		[]string{"namespace", "policy"},
	)

	BudgetExhaustedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_budget_exhausted_total",
			Help: "Total resizes blocked by a per-cycle or per-minute budget, including one increase larger than a cap",
		},
		[]string{"namespace", "policy"},
	)

	EvictionTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_eviction_total",
			Help: "Total eviction attempts and skip results (InPlaceOrRecreate fallback)",
		},
		[]string{"namespace", "workload", "result"},
	)

	InfeasibleSkippedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_infeasible_skipped_total",
			Help: "Total Infeasible pods skipped with InPlaceOnly resize method",
		},
		[]string{"namespace", "workload"},
	)

	ResizePreemptionRefusedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_resize_preemption_refused_total",
			Help: "Deferred request increases reverted because scheduler resize preemption was not allowed",
		},
		[]string{"namespace", "policy"},
	)

	// EnvelopeShrunkTotal counts shrink UpdateResize calls that lowered a
	// pod-level CPU or memory request back toward the baseline floor.
	EnvelopeShrunkTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_envelope_shrunk_total",
			Help: "Pod-level envelope requests lowered to the baseline floor",
		},
		[]string{"namespace", "policy", "resource"},
	)

	// PodsDeferred is the current count of pods with kubelet Deferred resize
	// (PodResizePending reason Deferred) for a policy.
	PodsDeferred = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "attune_pods_deferred",
			Help: "Pods currently Deferred by kubelet for in-place resize (awaiting node capacity)",
		},
		[]string{"namespace", "policy"},
	)

	// PodsInfeasible is the current count of pods with Infeasible in-place resize.
	PodsInfeasible = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "attune_pods_infeasible",
			Help: "Pods currently marked Infeasible for in-place resize on their node",
		},
		[]string{"namespace", "policy"},
	)

	// DeferredAgeSeconds observes how long pods have been Deferred (when
	// LastTransitionTime is available on the condition).
	DeferredAgeSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "attune_deferred_age_seconds",
			Help:    "Age of Deferred resize conditions when observed during reconcile",
			Buckets: []float64{30, 60, 120, 300, 600, 1800, 3600, 7200},
		},
		[]string{"namespace", "policy"},
	)

	BurstFactor = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "attune_burst_factor",
			Help: "Burst detection multiplier applied to recommendations (1.0 = no burst)",
		},
		[]string{"namespace", "workload", "container", "resource"},
	)

	StartupBoostTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_startup_boost_total",
			Help: "Total startup boost lifecycle events (applied, expired, failed)",
		},
		[]string{"namespace", "workload", "action"},
	)

	StaleRecommendationsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_stale_recommendations_total",
			Help: "Total times recommendations were marked stale due to Prometheus data gaps",
		},
		[]string{"namespace", "policy"},
	)

	RequestClampedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_request_clamped_total",
			Help: "Total times a recommended request was capped at the container's limit value",
		},
		[]string{"namespace", "policy", "container", "resource"},
	)

	NanInfSamplesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_nan_inf_samples_total",
			Help: "Total times all samples for a container metric were unusable (NaN, Inf, or a Datadog null or missing point)",
		},
		[]string{"namespace", "policy", "container", "metric_type"},
	)

	RevertFailuresTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_revert_failures_total",
			Help: "Total number of failed resize revert attempts",
		},
		[]string{"namespace", "workload", "reason"},
	)

	TemplatePatchTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_template_patch_total",
			Help: "Total number of workload pod template resource patches",
		},
		[]string{"namespace", "workload", "result"},
	)

	// GitOpsPRTotal counts GitOps pull request automation outcomes.
	// result: created, updated, dry_run, failed
	GitOpsPRTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_gitops_pr_total",
			Help: "GitOps pull request automation outcomes (created, updated, dry_run, failed)",
		},
		[]string{"namespace", "policy", "result"},
	)

	// WeeklyReportSendTotal counts one chat endpoint attempt.
	// result: success, failed, rejected, or secret_error.
	WeeklyReportSendTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_weekly_report_send_total",
			Help: "Weekly report attempts for one chat endpoint (success, failed, rejected, secret_error)",
		},
		[]string{"endpoint", "result"},
	)

	// WeeklyReportTotal counts one scheduler tick.
	// result: sent, skipped_no_policies, no_endpoints, failed, or stamp_failed.
	WeeklyReportTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_weekly_report_total",
			Help: "Weekly report ticks (sent, skipped_no_policies, no_endpoints, failed, stamp_failed)",
		},
		[]string{"result"},
	)

	// WeeklyReportLastSuccess is the unix time of the last stamped send.
	// It stays at zero until a report with at least one policy is posted.
	// A week with no policies does not clear it.
	WeeklyReportLastSuccess = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "attune_weekly_report_last_success_timestamp_seconds",
			Help: "Unix time of the last weekly report that posted and stamped",
		},
	)

	// WeeklyReportLastSkip is the unix time of the last no-policy week.
	// The stale alert uses the newer of this and WeeklyReportLastSuccess.
	WeeklyReportLastSkip = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "attune_weekly_report_last_skip_timestamp_seconds",
			Help: "Unix time of the last weekly report week that had no policies. 0 means this process has not skipped",
		},
	)

	// FleetReportExportTotal counts fleet summary ConfigMap export attempts.
	// result: success or failed.
	FleetReportExportTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_fleet_report_export_total",
			Help: "Fleet cluster report ConfigMap export outcomes (success, failed)",
		},
		[]string{"result"},
	)

	// MemoryLimitDecreaseTotal counts memory limit decrease outcomes.
	// result: applied (limit decreased on successful resize),
	// clamped_platform (kept higher limit for K8s NotRequired policy),
	// clamped_usage (raised target to stay above recent usage + margin),
	// skipped_unsafe (limit decrease abandoned after usage floor equals current).
	MemoryLimitDecreaseTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_memory_limit_decrease_total",
			Help: "Memory limit decrease outcomes (applied, clamped_platform, clamped_usage, skipped_unsafe)",
		},
		[]string{"namespace", "policy", "result"},
	)

	// CapacitySkipTotal counts resize skips due to node capacity, pressure,
	// or unavailable node status (fail-closed increases).
	// reason: allocatable, pressure, or unavailable.
	CapacitySkipTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_capacity_skip_total",
			Help: "Resize skips due to node allocatable, pressure, or unavailable node status",
		},
		[]string{"namespace", "policy", "reason"},
	)

	// ReclaimedRequestCPU is freeable CPU request cores if recommended decreases apply.
	// Same quantity as savings CPU reduction; named for bin-packing / CA capacity planning.
	ReclaimedRequestCPU = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "attune_reclaimed_request_cpu_cores",
			Help: "Estimated freeable CPU request cores from recommended decreases (bin-packing signal)",
		},
		[]string{"namespace", "policy"},
	)

	// ReclaimedRequestMemory is freeable memory request bytes if recommended decreases apply.
	ReclaimedRequestMemory = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "attune_reclaimed_request_memory_bytes",
			Help: "Estimated freeable memory request bytes from recommended decreases (bin-packing signal)",
		},
		[]string{"namespace", "policy"},
	)

	// OOMBumpTotal counts memory request steps after OOMKilled when memory.oomBump is set.
	// result: applied, clamped, capped, or skipped.
	// applied and clamped increment only after the resize annotation is stored.
	OOMBumpTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "attune_oom_bump_total",
			Help: "Memory request steps after an OOMKill when memory.oomBump is set (applied, clamped, capped, skipped)",
		},
		[]string{"namespace", "policy", "result"},
	)
)

// WebhookTimer tracks webhook operation duration and result.
type WebhookTimer struct {
	operation string
	start     time.Time
}

// NewWebhookTimer starts timing a webhook operation.
func NewWebhookTimer(operation string) *WebhookTimer {
	return &WebhookTimer{operation: operation, start: time.Now()}
}

// Observe records the duration.
func (t *WebhookTimer) Observe() {
	WebhookDuration.WithLabelValues(t.operation).Observe(time.Since(t.start).Seconds())
}

// RecordResult increments the validation counter with the appropriate result.
func (t *WebhookTimer) RecordResult(err error) {
	result := "allowed"
	if err != nil {
		result = "rejected"
	}
	WebhookValidationTotal.WithLabelValues(t.operation, result).Inc()
}

func init() {
	metrics.Registry.MustRegister(
		ResizeTotal,
		RevertsTotal,
		ThrottleDeferredTotal,
		RecommendationCPU,
		RecommendationMemory,
		SavingsCPU,
		SavingsMemory,
		SavingsEstimatedMonthly,
		Confidence,
		ResizeDuration,
		ReconcileErrorsTotal,
		ReconcileDuration,
		PrometheusQueryDuration,
		PrometheusQueryErrors,
		WebhookValidationTotal,
		WebhookDuration,
		ScheduleSkippedTotal,
		BudgetExhaustedTotal,
		EvictionTotal,
		InfeasibleSkippedTotal,
		ResizePreemptionRefusedTotal,
		EnvelopeShrunkTotal,
		PodsDeferred,
		PodsInfeasible,
		DeferredAgeSeconds,
		BurstFactor,
		StartupBoostTotal,
		StaleRecommendationsTotal,
		RequestClampedTotal,
		NanInfSamplesTotal,
		RevertFailuresTotal,
		TemplatePatchTotal,
		MemoryLimitDecreaseTotal,
		GitOpsPRTotal,
		FleetReportExportTotal,
		WeeklyReportSendTotal,
		WeeklyReportTotal,
		WeeklyReportLastSuccess,
		WeeklyReportLastSkip,
		CapacitySkipTotal,
		ReclaimedRequestCPU,
		ReclaimedRequestMemory,
		OOMBumpTotal,
	)
}
