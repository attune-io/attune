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

package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// UpdateType defines the operating mode of an AttunePolicy.
type UpdateType string

const (
	UpdateTypeObserve   UpdateType = "Observe"
	UpdateTypeRecommend UpdateType = "Recommend"
	UpdateTypeOneShot   UpdateType = "OneShot"
	UpdateTypeCanary    UpdateType = "Canary"
	UpdateTypeAuto      UpdateType = "Auto"
)

// ResizeMethodType defines the resize fallback strategy.
type ResizeMethodType string

const (
	ResizeMethodInPlaceOnly       ResizeMethodType = "InPlaceOnly"
	ResizeMethodInPlaceOrRecreate ResizeMethodType = "InPlaceOrRecreate"
)

// CanaryPhase defines the canary rollout state.
type CanaryPhase string

const (
	CanaryPhaseInProgress  CanaryPhase = "CanaryInProgress"
	CanaryPhaseFullRollout CanaryPhase = "FullRollout"
)

// ResizeResult defines the outcome of a resize operation.
type ResizeResult string

const (
	ResizeResultSuccess         ResizeResult = "Success"
	ResizeResultFailed          ResizeResult = "Failed"
	ResizeResultReverted        ResizeResult = "Reverted"
	ResizeResultEvicted         ResizeResult = "Evicted"
	ResizeResultTemplatePatched ResizeResult = "TemplatePatched"
)

// TemplatePersistenceWhen controls when workload pod templates are updated.
type TemplatePersistenceWhen string

const (
	// TemplatePersistenceAfterSuccessfulResize patches the template after
	// a successful in-place resize or a successful Eviction (InPlaceOrRecreate)
	// so replacement pods start from the recommended requests.
	TemplatePersistenceAfterSuccessfulResize TemplatePersistenceWhen = "AfterSuccessfulResize"
	// TemplatePersistenceOnRecommendation patches the template when a
	// recommendation is accepted (change filter / bounds passed), without
	// requiring a resize.
	TemplatePersistenceOnRecommendation TemplatePersistenceWhen = "OnRecommendation"
)

// SupportedTargetKindsCSV is the canonical runtime list of workload kinds
// accepted by AttunePolicy targetRef.kind. Keep it in sync with the
// kubebuilder enum on TargetRef.Kind.
const SupportedTargetKindsCSV = "Deployment, StatefulSet, DaemonSet, CronJob, Job, ReplicaSet, Rollout"

// IsSupportedTargetKind reports whether kind is a supported targetRef.kind
// value at runtime.
func IsSupportedTargetKind(kind string) bool {
	switch kind {
	case "Deployment", "StatefulSet", "DaemonSet", "CronJob", "Job", "ReplicaSet", "Rollout":
		return true
	default:
		return false
	}
}

// AttunePolicySpec defines the desired state of AttunePolicy.
type AttunePolicySpec struct {
	// TargetRef identifies the workload(s) to be attuned.
	TargetRef TargetRef `json:"targetRef"`

	// MetricsSource configures where and how to collect metrics.
	// Omit to inherit the provider from AttuneDefaults or
	// AttuneNamespaceDefaults. Admission accepts an empty source;
	// reconcile MergeDefaults fills the provider before queries.
	// +optional
	MetricsSource MetricsSource `json:"metricsSource,omitempty"`

	// CPU configures CPU resource recommendations.
	// +kubebuilder:validation:XValidation:rule="!has(self.minAllowed) || !has(self.maxAllowed) || quantity(string(self.minAllowed)).compareTo(quantity(string(self.maxAllowed))) <= 0",message="minAllowed must be less than or equal to maxAllowed"
	CPU ResourceConfig `json:"cpu"`

	// Memory configures memory resource recommendations.
	// +kubebuilder:validation:XValidation:rule="!has(self.minAllowed) || !has(self.maxAllowed) || quantity(string(self.minAllowed)).compareTo(quantity(string(self.maxAllowed))) <= 0",message="minAllowed must be less than or equal to maxAllowed"
	Memory ResourceConfig `json:"memory"`

	// ContainerPolicies sets honored CPU and memory fields per container.
	// Omitted or empty keeps one shared engine from spec.cpu and spec.memory.
	// There is no implicit "*". This list is not on AttuneDefaults or
	// AttuneNamespaceDefaults. A literal containerName beats "*" per field.
	// "*" beats the merged policy block per field. Percentile 0, overhead "",
	// and nil pointers are unset. Overhead "0" is set. excludedContainers
	// and excludeKnownSidecars win first. The default excludeKnownSidecars
	// true keeps istio-proxy excluded. Only app containers and init
	// containers with restartPolicy Always are managed.
	// v1 honors percentile, overhead, minAllowed, maxAllowed,
	// burstSensitivity, maxChangePercent, maxIncreasePercent,
	// maxDecreasePercent, allowDecrease, and controlledValues.
	// startupBoost, memoryFromCpuRatio, decreaseUsageMarginPercent,
	// limitMultiplier, oomBump, and surge stay policy-wide. The webhook
	// rejects them on a container entry. A container maxAllowed caps
	// policy startup boost.
	// +optional
	// +kubebuilder:validation:MaxItems=100
	ContainerPolicies []ContainerResourcePolicy `json:"containerPolicies,omitempty"`

	// Paused stops the operator from reconciling this policy. Metrics
	// collection, recommendations, and resizes are all halted. Existing
	// resizes are not reverted. Use this during maintenance windows or
	// when debugging unexpected behavior. The operator sets Ready=False
	// with reason=Paused while this field is true.
	// +optional
	Paused *bool `json:"paused,omitempty"`

	// UpdateStrategy configures how and when to apply resource changes.
	// +optional
	UpdateStrategy *UpdateStrategy `json:"updateStrategy,omitempty"`

	// ExcludedContainers is a list of container names to skip when computing
	// recommendations and performing resizes. Use this for custom sidecars
	// or agents. When ExcludeKnownSidecars is true (the default), this list
	// is unioned with the built-in known-sidecar names (istio-proxy, etc.).
	// +optional
	// +kubebuilder:validation:MaxItems=100
	ExcludedContainers []string `json:"excludedContainers,omitempty"`

	// ExcludeKnownSidecars, when true (the default), automatically skips
	// well-known mesh and sidecar container names (for example istio-proxy,
	// linkerd-proxy) in addition to ExcludedContainers. Set to false to
	// restore pre-feature behavior where only ExcludedContainers is used.
	// +optional
	ExcludeKnownSidecars *bool `json:"excludeKnownSidecars,omitempty"`

	// Weight determines the priority of this policy when multiple policies
	// match the same workload. Higher values take precedence.
	// +kubebuilder:default=100
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	Weight int32 `json:"weight,omitempty"`

	// RuntimeProfile applies language/runtime-oriented defaults for memory
	// resize safety. Unset or "generic" leaves policy fields unchanged.
	// Profiles document recommended resizePolicy and decrease settings;
	// they do not auto-patch pod specs. Supported values: generic, java,
	// python, golang, nodejs.
	// +optional
	// +kubebuilder:validation:Enum=generic;java;python;golang;nodejs
	RuntimeProfile string `json:"runtimeProfile,omitempty"`
}

// TargetRef identifies the target workload(s).
type TargetRef struct {
	// Kind is the kind of the target resource.
	// +kubebuilder:validation:Enum=Deployment;StatefulSet;DaemonSet;CronJob;Job;ReplicaSet;Rollout
	Kind string `json:"kind"`

	// Name is the name of a specific target resource.
	// +optional
	Name *string `json:"name,omitempty"`

	// Selector selects target resources by labels.
	// +optional
	Selector *metav1.LabelSelector `json:"selector,omitempty"`
}

// VPAConfig configures consumption of existing VPA recommendations.
type VPAConfig struct {
	// Name is the name of the VerticalPodAutoscaler object.
	Name string `json:"name"`
	// Namespace is the namespace of the VPA. Empty uses the policy namespace.
	// AttunePolicy and AttuneNamespaceDefaults may only name their own
	// namespace. Cluster AttuneDefaults may name another namespace, and
	// policies that inherit only that value still read it.
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// MetricsSource configures the source of metrics data.
// At most one of prometheus, datadog, cloudwatch, or vpa may be set.
type MetricsSource struct {
	// Prometheus configures a Prometheus metrics source.
	// +optional
	Prometheus *PrometheusConfig `json:"prometheus,omitempty"`

	// Datadog configures a Datadog metrics source.
	// +optional
	Datadog *DatadogConfig `json:"datadog,omitempty"`

	// CloudWatch configures an Amazon CloudWatch Container Insights metrics source.
	// +optional
	CloudWatch *CloudWatchConfig `json:"cloudwatch,omitempty"`

	// VPA configures consumption of existing VerticalPodAutoscaler recommendations.
	// +optional
	VPA *VPAConfig `json:"vpa,omitempty"`

	// HistoryWindow is the time window for historical metrics data.
	// Defaults to 7d (168h) if not specified.
	// +optional
	HistoryWindow *metav1.Duration `json:"historyWindow,omitempty"`

	// MinimumDataPoints is the minimum number of data points required
	// before generating recommendations. Minimum 1, default 48 samples.
	// With the default queryStep of 5m, 48 samples is about 4 hours of data.
	// Defaults to 48 if not set (applied by the controller so that
	// AttuneDefaults cluster configuration can override it).
	// +kubebuilder:validation:Minimum=1
	// +optional
	MinimumDataPoints *int32 `json:"minimumDataPoints,omitempty"`

	// QueryStep is the step interval for Prometheus range queries and ETA
	// calculations. Should match your Prometheus scrape interval for
	// accurate time estimates. Minimum 10s, maximum 1h. Default 5m.
	// +optional
	QueryStep *metav1.Duration `json:"queryStep,omitempty"`

	// RateWindow is the window used in the PromQL rate() function for CPU
	// queries. Defaults to queryStep if not set. Must be >= 30s and <= historyWindow.
	// Advanced users may set this independently to control CPU rate smoothing
	// (e.g. a short rateWindow for responsive tracking with a longer queryStep).
	// +optional
	RateWindow *metav1.Duration `json:"rateWindow,omitempty"`

	// PodAggregation controls how multi-pod series are reduced in Prometheus
	// range queries for this policy.
	//   Max (default): max by (container) — size for the busiest pod; O(containers) series.
	//   Avg: avg by (container) across pods.
	//   None: no aggregation (one series per pod; expensive for high replica counts).
	// Datadog and CloudWatch already group by container; this field applies to Prometheus.
	// +kubebuilder:validation:Enum=Max;Avg;None
	// +optional
	PodAggregation string `json:"podAggregation,omitempty"`

	// CPURecordingMetric is an optional pre-aggregated Prometheus metric name
	// used instead of rate(container_cpu_usage_seconds_total). Labels must include
	// namespace, pod, and container. When set, the operator does not wrap the
	// metric in rate(). Pair with MemoryRecordingMetric for a recording-rules-only path.
	// +optional
	CPURecordingMetric string `json:"cpuRecordingMetric,omitempty"`

	// MemoryRecordingMetric is an optional pre-aggregated Prometheus metric name
	// used instead of container_memory_working_set_bytes. Same label requirements
	// as CPURecordingMetric.
	// +optional
	MemoryRecordingMetric string `json:"memoryRecordingMetric,omitempty"`
}

// SigV4Config signs Prometheus queries for Amazon Managed Prometheus.
// The service name is aps. Omitted sigv4 means do not sign.
type SigV4Config struct {
	// Region is the AWS region of the AMP workspace, for example us-east-1.
	// Required when sigv4 is set. There is no default.
	// +kubebuilder:validation:MinLength=1
	Region string `json:"region"`

	// RoleARN is an optional IAM role to assume. Empty uses the operator
	// identity. On AttunePolicy and AttuneNamespaceDefaults a set role must
	// match --sigv4-allowed-role-arns, and an empty role requires the
	// workspace host in --sigv4-allowed-workspace-hosts. Cluster
	// AttuneDefaults is not filtered by those lists. A namespaced assume
	// sends ExternalId attune:<namespace>.
	// +optional
	RoleARN string `json:"roleArn,omitempty"`
}

// PrometheusConfig configures a Prometheus-compatible metrics source
// (Thanos, VictoriaMetrics, Grafana Mimir, and other servers that
// implement the Prometheus HTTP API).
// Google Managed Prometheus uses bearerTokenSecret.
// Amazon Managed Prometheus uses sigv4 (service aps). A workspace URL
// alone is not enough for AMP. Omitted sigv4 means do not sign.
type PrometheusConfig struct {
	// Address is the URL of the Prometheus-compatible query endpoint.
	Address string `json:"address"`

	// Headers are custom HTTP headers added to every query request.
	// Use for non-secret tenant or routing headers (e.g. "X-Scope-OrgID"
	// for Mimir). Do not put credentials here; use BearerTokenSecret for
	// authentication tokens.
	// +optional
	Headers map[string]string `json:"headers,omitempty"`

	// QueryParameters are appended to every query request URL.
	// Use for backend-specific settings such as Thanos deduplication
	// (e.g. {"dedup": "true", "partial_response": "true"}). Reserved
	// query keys controlled by the operator (`query`, `start`, `end`, `step`,
	// `time`, `timeout`) are rejected.
	// +optional
	QueryParameters map[string]string `json:"queryParameters,omitempty"`

	// BearerTokenSecret references a Secret with a bearer token
	// (Google Managed Prometheus, Mimir, and other bearer front ends).
	// Do not set this for Amazon Managed Prometheus; use sigv4.
	// Webhook rejects both together.
	// +optional
	BearerTokenSecret *SecretKeyRef `json:"bearerTokenSecret,omitempty"`

	// SigV4 signs queries for Amazon Managed Prometheus (service aps).
	// Do not combine with BearerTokenSecret, an Authorization header,
	// or X-Amz-* headers. Omitted means do not sign.
	// +optional
	SigV4 *SigV4Config `json:"sigv4,omitempty"`

	// TLS configures TLS settings for the connection.
	// +optional
	TLS *TLSConfig `json:"tls,omitempty"`
}

// SecretKeyRef references a key within a Kubernetes Secret.
type SecretKeyRef struct {
	// Name of the Secret.
	Name string `json:"name"`
	// Key within the Secret.
	Key string `json:"key"`
}

// TLSConfig defines TLS settings for Prometheus connections.
type TLSConfig struct {
	// InsecureSkipVerify disables TLS certificate verification.
	// Use only for self-signed certificates in development.
	// +optional
	InsecureSkipVerify bool `json:"insecureSkipVerify,omitempty"`
}

// DatadogConfig configures a Datadog metrics source.
// +kubebuilder:validation:Optional
type DatadogConfig struct {
	// Site is the Datadog site (e.g. "datadoghq.com", "datadoghq.eu", "us5.datadoghq.com").
	// Defaults to "datadoghq.com".
	// +kubebuilder:default="datadoghq.com"
	// +optional
	Site string `json:"site,omitempty"`

	// APIKeySecretRef references a Secret containing the Datadog API key.
	// The Secret must contain an "api-key" key and optionally an "app-key" key.
	// On AttunePolicy and AttuneNamespaceDefaults the Secret is in that namespace.
	// On cluster AttuneDefaults the name is still copied onto each policy.
	// When --datadog-api-key-secret is set, a cluster-chosen Datadog block
	// reads the operator-namespace Secret instead of this name.
	// +kubebuilder:validation:Required
	APIKeySecretRef *SecretKeyRef `json:"apiKeySecretRef"`
}

// CloudWatchConfig configures an Amazon CloudWatch Container Insights metrics source.
// +kubebuilder:validation:Optional
type CloudWatchConfig struct {
	// Region is the AWS region (e.g. "us-east-1"). Required.
	Region string `json:"region"`

	// ClusterName is the EKS cluster name for Container Insights metrics.
	// Required for metric filtering.
	ClusterName string `json:"clusterName"`

	// RoleARN is an optional IAM role ARN to assume for cross-account access.
	// Empty uses the operator identity. On AttunePolicy and
	// AttuneNamespaceDefaults a set role must match --sigv4-allowed-role-arns.
	// Cluster AttuneDefaults is not filtered. A namespaced assume sends
	// ExternalId attune:<namespace>.
	// +optional
	RoleARN string `json:"roleArn,omitempty"`

	// CPUUnit selects the scale of Container Insights container_cpu_usage_total
	// before Attune converts it to cores. Millicores divides by 1000, Cores
	// leaves the sample unchanged, and Nanocores divides by 1e9 (the pre-field
	// behavior, and the Datadog scale). Empty means Millicores, including
	// objects stored before this field existed. Memory samples are not scaled.
	// Unknown values are rejected.
	// +optional
	// +kubebuilder:validation:Enum=Millicores;Cores;Nanocores
	CPUUnit string `json:"cpuUnit,omitempty"`
}

// ResourceConfig defines resource recommendation parameters.
// The minAllowed <= maxAllowed quantity rule is on the policy and defaults
// fields, not on this type. containerPolicies repeats this struct up to
// 100 times, and that copy of the rule exceeds the API server CEL budget.
type ResourceConfig struct {
	// Percentile is the usage percentile to target for recommendations.
	// Supported values: 50, 90, 95, 99. Omit or set to 0 to use the default
	// (95 for CPU, 99 for memory).
	// +kubebuilder:validation:Enum=0;50;90;95;99
	// +optional
	Percentile int32 `json:"percentile,omitempty"`

	// Overhead is the percentage of additional resources added on top of the
	// percentile recommendation. Expressed as a string (e.g. "20" means 20%
	// extra headroom above the target percentile). Must be >= 0, max 900.
	// Defaults to "20" for CPU and "30" for memory.
	// +optional
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?)?$`
	Overhead string `json:"overhead,omitempty"`

	// MinAllowed is the minimum allowed resource value.
	// +optional
	MinAllowed *resource.Quantity `json:"minAllowed,omitempty"`

	// MaxAllowed is the maximum allowed resource value.
	// +optional
	MaxAllowed *resource.Quantity `json:"maxAllowed,omitempty"`

	// ControlledValues specifies which resource values to manage.
	// "RequestsOnly" (default) adjusts only requests. The live limit is
	// copied through on resize and is not scaled.
	// "RequestsAndLimits" scales the limit with the request. An omitted
	// limitMultiplier keeps the live request-to-limit ratio. An explicit
	// limitMultiplier replaces that ratio. For Guaranteed QoS, use
	// "RequestsAndLimits" so a request can stay equal to its limit.
	// +kubebuilder:validation:Enum=RequestsOnly;RequestsAndLimits
	// +optional
	ControlledValues *string `json:"controlledValues,omitempty"`

	// LimitMultiplier sets the new limit to the new request times this
	// multiple when controlledValues is RequestsAndLimits. Omitted keeps
	// the live request-to-limit ratio. Explicit "1" forces the new limit
	// equal to the new request. A container with no current limit keeps
	// an omitted limit; this field does not invent one. RequestsOnly plus
	// a multiplier is rejected. Maximum 100. maxAllowed caps the request,
	// not the limit produced here.
	// +optional
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?)?$`
	LimitMultiplier *string `json:"limitMultiplier,omitempty"`

	// BurstSensitivity controls how much burst detection inflates the
	// recommendation. Expressed as a decimal string multiplied by
	// log2(burstMagnitude). Default "0.1" gives ~20% boost for magnitude 4,
	// ~30% for 8, ~40% for 16. Set "0" to disable burst boost entirely
	// (e.g. for batch jobs). Must be >= 0, max 1.0.
	// +optional
	BurstSensitivity *string `json:"burstSensitivity,omitempty"`

	// AllowDecrease controls whether the resource value can be decreased.
	// For CPU: nil defaults to true (decreases allowed when the backend supports
	// throttle queries, because throttle is detected by the safety monitor).
	// CloudWatch does not support throttle queries.
	// For memory: nil defaults to false (decreases blocked to prevent OOMKill).
	// +optional
	AllowDecrease *bool `json:"allowDecrease,omitempty"`

	// MemoryFromCPURatio derives memory from the CPU recommendation as GiB
	// per core, instead of the memory signal from the active source
	// (Prometheus usage or VPA memory target). Useful for JVM, Go, and .NET
	// workloads where heap scales linearly with CPU allocation and source
	// memory metrics are unreliable (JVM reserves heap upfront, Go GC
	// targets a fixed percentage of available memory).
	// Example: "2.0" means 1 core = 2 GiB memory
	// (e.g., 500m CPU -> 1Gi memory). The derived value still passes through
	// minAllowed, maxAllowed, and maxChangePercent bounds.
	// Only valid on the memory ResourceConfig; ignored on CPU.
	// +optional
	MemoryFromCPURatio *string `json:"memoryFromCpuRatio,omitempty"`

	// StartupBoost temporarily increases CPU requests for cold starts
	// (JVM/.NET class loading, JIT, cache warming). Applied by the CREATE
	// webhook and in-place while pod age (CreationTimestamp) is within
	// Duration. Expiry uses attune.io/startup-boost-at plus Duration.
	// Ready is not checked. CPU only.
	// +optional
	StartupBoost *StartupBoost `json:"startupBoost,omitempty"`

	// MaxChangePercent is the maximum allowed change percentage per
	// reconcile cycle for this resource (both directions). Limits how
	// aggressively the recommendation can deviate from the current value
	// in a single step, forcing gradual convergence. Overridden by
	// MaxIncreasePercent/MaxDecreasePercent if those are set.
	// Defaults to 50 for CPU, 30 for memory.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	MaxChangePercent *int32 `json:"maxChangePercent,omitempty"`

	// MaxIncreasePercent is the maximum allowed increase percentage per
	// reconcile cycle. Takes precedence over MaxChangePercent for upward
	// changes. Defaults to MaxChangePercent if not set.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	MaxIncreasePercent *int32 `json:"maxIncreasePercent,omitempty"`

	// MaxDecreasePercent is the maximum allowed decrease percentage per
	// reconcile cycle. Takes precedence over MaxChangePercent for downward
	// changes. Memory decreases are riskier (OOM), so a lower cap is
	// recommended. Defaults to MaxChangePercent if not set.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	MaxDecreasePercent *int32 `json:"maxDecreasePercent,omitempty"`

	// DecreaseUsageMarginPercent is the minimum headroom above recent memory
	// usage required when decreasing memory limits (client-side pre-check).
	// The target limit must be at least usage * (1 + margin/100). Defaults to
	// 10. Only applied on the memory ResourceConfig when a limit decrease is
	// attempted; ignored for CPU. Set 0 to require limit strictly above usage.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +optional
	DecreaseUsageMarginPercent *int32 `json:"decreaseUsageMarginPercent,omitempty"`

	// OOMBump raises the memory request after an OOMKill, measured from the
	// original request. Absent means the feature is off. An empty object
	// turns it on and fills ratio, minBump, maxBumps, and hold. Only valid
	// on memory; a CPU value is rejected.
	// +optional
	OOMBump *OOMBump `json:"oomBump,omitempty"`

	// Surge shortens the history window while recent usage is hot.
	// Absent means off. An empty object turns it on and fills
	// triggerRatio, percentile, and window. Valid on CPU and memory.
	// +optional
	Surge *Surge `json:"surge,omitempty"`
}

// StartupBoost configures temporary CPU inflation for cold-start optimization.
// Apply, expiry, and the CREATE webhook ignore updateStrategy.schedule.
// Freeze still stops them. Steady-state resizes stay inside the window.
// +kubebuilder:validation:XValidation:rule="duration(self.duration) >= duration('10s') && duration(self.duration) <= duration('1h')",message="startupBoost.duration must be between 10s and 1h"
type StartupBoost struct {
	// Multiplier scales the recommended CPU request during startup.
	// For example, "3.0" means 3x the steady-state recommendation.
	// Must be > 1.0 and <= 10.0.
	// +kubebuilder:validation:Required
	Multiplier string `json:"multiplier"`

	// Duration is how long the boost stays active. Apply uses pod age
	// (CreationTimestamp). Expiry uses attune.io/startup-boost-at plus
	// this duration. Ready is not checked. Must be >= 10s and <= 1h.
	// +kubebuilder:validation:Required
	Duration metav1.Duration `json:"duration"`

	// ExcludeFromHistory, when true, drops CPU samples from the
	// percentile while a pod is inside startupBoost.duration plus the
	// rate window. The window starts at attune.io/startup-boost-at when
	// that stamp is set and not before CreationTimestamp, otherwise at
	// CreationTimestamp. The cutoff is that start plus duration plus
	// rateWindow. A sample at the cutoff stays. Sample timestamps are
	// the end of rate(). Nil and false keep today's percentile. Memory
	// samples are unchanged. Deleted pods stay in history until
	// historyWindow because there is no creation time or stamp to cut
	// on. Samples older than CreationTimestamp stay. A series with no
	// pod label is left unfiltered.
	// +optional
	ExcludeFromHistory *bool `json:"excludeFromHistory,omitempty"`
}

// OOMBump raises memory after an OOMKill. The step is
// max(ceil(origin * ratio^count), origin + minBump * count), then maxAllowed.
// After hold expires, the next new OOM steps once from the live request.
// maxBumps is the only cap when maxAllowed is omitted.
type OOMBump struct {
	// Ratio multiplies the original memory request at each successful step.
	// "1.2" means 20 percent per step. Nil is filled with "1.2" when the
	// block is set. Must be finite and from 1 through 10.
	// +optional
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?)?$`
	Ratio *string `json:"ratio,omitempty"`

	// MinBump is added to the original request once per successful step.
	// The step uses whichever of the ratio and this floor is larger.
	// Nil is filled with 100Mi when the block is set. Must be positive.
	// +optional
	MinBump *resource.Quantity `json:"minBump,omitempty"`

	// MaxBumps is how many successful steps are allowed from the original
	// request. Nil is filled with 3 when the block is set. 1 through 10.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10
	MaxBumps *int32 `json:"maxBumps,omitempty"`

	// Hold is how long the applied floor stays above a lower percentile.
	// Nil is filled with 24h when the block is set. 1m through 168h.
	// Expiry does not clear origin or the step count.
	// +optional
	Hold *metav1.Duration `json:"hold,omitempty"`
}

// Surge shortens the history window while recent usage is hot.
// An empty object turns the feature on. triggerRatio, percentile, and
// window are filled when omitted. Valid on CPU and memory.
// +kubebuilder:validation:XValidation:rule="!has(self.window) || duration(self.window) >= duration('5m')",message="surge.window must be at least 5m"
type Surge struct {
	// TriggerRatio is short/long. The short window is used when the
	// ratio is at least this value. Empty is filled with "1.5" when
	// the block is set. Must be finite and greater than 1, at most 100.
	// +optional
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?)?$`
	TriggerRatio string `json:"triggerRatio,omitempty"`

	// Percentile is the overall percentile of the short window.
	// 50, 90, 95, or 99. Nil is filled with 99 when the block is set.
	// This does not change the long-window percentile.
	// +optional
	// +kubebuilder:validation:Enum=50;90;95;99
	Percentile *int32 `json:"percentile,omitempty"`

	// Window is how far back the short percentile looks.
	// Nil is filled with 30m when the block is set. At least 5m, and
	// not longer than metricsSource.historyWindow (168h when that is unset).
	// +optional
	Window *metav1.Duration `json:"window,omitempty"`
}

// ResourceBounds defines the minimum and maximum resource values.
// Used only in explanation/status types for observability.
type ResourceBounds struct {
	// Min is the minimum allowed resource value.
	// +kubebuilder:validation:Required
	Min resource.Quantity `json:"min"`

	// Max is the maximum allowed resource value.
	// Omitted when maxAllowed is unset. A present zero is a real cap.
	// +optional
	Max *resource.Quantity `json:"max,omitempty"`
}

// HPATargetBounds is an optional percent band for auto-tuned HPA
// utilization targets. Nil, or a block with neither side set, leaves
// the limit cap unchanged. 50 and 90 are a recommended opt-in, not a
// default. The band does not turn auto-tune on.
type HPATargetBounds struct {
	// CPU applies only to CPU utilization targets.
	// +optional
	CPU *HPATargetBound `json:"cpu,omitempty"`

	// Memory applies only to memory utilization targets.
	// +optional
	Memory *HPATargetBound `json:"memory,omitempty"`
}

// HPATargetBound is one resource's utilization percent band.
// A nil min or max leaves that side open. There is no inner default.
type HPATargetBound struct {
	// Min is the lowest published percent. It cannot raise a target
	// above the limit cap.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10000
	Min *int32 `json:"min,omitempty"`

	// Max is the highest published percent. The limit cap can still
	// publish a lower number.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10000
	Max *int32 `json:"max,omitempty"`
}

// UpdateStrategy configures how resource changes are applied.
type UpdateStrategy struct {
	// Mode determines the update behavior, graduated from safe to automated:
	//   Recommend: collects metrics and writes recommendations to status, no pod changes.
	//   OneShot: at most one needing pod per cycle. Skips already-at-target and blocked replicas (QoS, pressure, quota, Infeasible+InPlaceOnly).
	//   Canary: resizes a percentage of pods first, then the rest after observation.
	//   Auto: resizes all eligible pods each cycle.
	//   Observe: collects metrics and tracks data points but does not surface recommendations or savings.
	// Start with Recommend in production and promote after reviewing status.
	// Defaults to Recommend if not set (applied by the controller, not the webhook,
	// so that AttuneDefaults cluster configuration can override it).
	// +kubebuilder:validation:Enum=Observe;Recommend;OneShot;Canary;Auto
	// +optional
	Type UpdateType `json:"type,omitempty"`

	// Canary configures canary rollout behavior when Type is Canary.
	// +optional
	Canary *CanaryConfig `json:"canary,omitempty"`

	// Cooldown is the minimum time between successive resize operations.
	// Defaults to 1h if not specified.
	// +optional
	Cooldown *metav1.Duration `json:"cooldown,omitempty"`

	// InitialSizing enables a mutating admission webhook that sets resource
	// requests/limits on new pods at creation time, based on existing
	// recommendations. Matching uses targetRef.name or targetRef.selector.
	// Owner Get includes Deployment, StatefulSet, DaemonSet, ReplicaSet, Job,
	// and CronJob. A Deployment-owned ReplicaSet is resolved to the
	// Deployment and is not a ReplicaSet target. Job pods walk the owning
	// Job to the CronJob. Fail-closes on Get or parse errors. Recommend is
	// allowed for Job and CronJob CREATE; Observe still skips. Requires the
	// namespace label attune.io/initial-sizing=enabled. Defaults to false.
	// +optional
	InitialSizing *bool `json:"initialSizing,omitempty"`

	// AutoRevert automatically reverts changes if degradation is detected.
	// Defaults to true if not set (applied by the controller so that
	// AttuneDefaults cluster configuration can override it).
	// +optional
	AutoRevert *bool `json:"autoRevert,omitempty"`

	// AllowResizePreemption, when true, lets Attune leave a request
	// increase in place if the kubelet marks it Deferred. On a cluster
	// where scheduler resize preemption is on, that Deferred grow can
	// evict lower-priority pods on the same node. Nil and false refuse
	// that outcome. Pods with preemptionPolicy PreemptNever, and nodes
	// with a non-empty spec.podPreemptionPolicy.disableResizePreemption,
	// are not preempted by the scheduler and are not refused here.
	// +optional
	AllowResizePreemption *bool `json:"allowResizePreemption,omitempty"`

	// ResizeMethod controls what happens when an in-place resize fails.
	//   InPlaceOnly (default): skip the pod and retry next cycle.
	//   InPlaceOrRecreate: fall back to pod eviction if in-place resize
	//   fails or is marked Infeasible by kubelet. The owning controller
	//   recreates the pod with updated resources. Evictions respect
	//   PodDisruptionBudgets and never evict the last replica.
	// Defaults to InPlaceOnly if not set (applied by the controller so that
	// AttuneDefaults cluster configuration can override it).
	// +kubebuilder:validation:Enum=InPlaceOnly;InPlaceOrRecreate
	// +optional
	ResizeMethod ResizeMethodType `json:"resizeMethod,omitempty"`

	// Schedule restricts when steady-state resize operations can occur.
	// Recommendations are always computed. Steady-state resize execution
	// is gated. Startup boost apply and expiry ignore the window, and so
	// does the CREATE webhook. The log "Outside resize window, skipping
	// resize" is that steady-state skip and can print in the same cycle
	// as a boost. Freeze still stops boosts. If omitted, resizes can
	// occur at any time.
	// +optional
	Schedule *ResizeSchedule `json:"schedule,omitempty"`

	// MaxConcurrentResizes is the maximum number of pods to resize
	// concurrently within a single reconcile cycle. Default: 1 (serial).
	// Applied by the controller after AttuneDefaults merge so cluster
	// and namespace defaults can override the built-in value. Zero is
	// treated as unset; explicit values must be 1-50.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=50
	// +optional
	MaxConcurrentResizes int32 `json:"maxConcurrentResizes,omitempty"`

	// MaxStatusRecommendations caps how many workload recommendations are
	// written to status.recommendations. Resizes still use the full in-memory
	// set. When the cap is hit, entries with the largest absolute CPU+memory
	// request change are kept. Default: 100 (operator may override via flag).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=500
	// +optional
	MaxStatusRecommendations *int32 `json:"maxStatusRecommendations,omitempty"`

	// IncludeExplanationsInStatus controls whether recommendation explanation
	// chains are written to status. Set to false on large policies to shrink
	// CR size. Default: true.
	// +optional
	IncludeExplanationsInStatus *bool `json:"includeExplanationsInStatus,omitempty"`

	// MaxTotalCPUIncrease is the maximum aggregate CPU increase allowed
	// across all pods in a single reconcile cycle (e.g. "2000m", "4").
	// Once exhausted, remaining pods are deferred to the next cycle.
	// Decreases do not consume budget. Default: unlimited.
	//
	// Prefer MaxCPUIncreasePerMinute. This per-cycle field is kept for
	// compatibility; its real-world rate depends on reconcileInterval.
	// +optional
	MaxTotalCPUIncrease *resource.Quantity `json:"maxTotalCpuIncrease,omitempty"`

	// MaxTotalMemoryIncrease is the maximum aggregate memory increase
	// allowed across all pods in a single reconcile cycle (e.g. "4Gi").
	// Once exhausted, remaining pods are deferred to the next cycle.
	// Decreases do not consume budget. Default: unlimited.
	//
	// Prefer MaxMemoryIncreasePerMinute. This per-cycle field is kept for
	// compatibility; its real-world rate depends on reconcileInterval.
	// +optional
	MaxTotalMemoryIncrease *resource.Quantity `json:"maxTotalMemoryIncrease,omitempty"`

	// MaxCPUIncreasePerMinute is the maximum aggregate CPU increase
	// allowed per wall-clock minute (e.g. "2000m"). Refilled by elapsed
	// time, so the cap does not change if reconcileInterval changes.
	// When set, it applies in addition to maxTotalCpuIncrease.
	// Decreases do not consume budget. Default: unlimited.
	// +optional
	MaxCPUIncreasePerMinute *resource.Quantity `json:"maxCpuIncreasePerMinute,omitempty"`

	// MaxMemoryIncreasePerMinute is the maximum aggregate memory increase
	// allowed per wall-clock minute (e.g. "4Gi"). Refilled by elapsed
	// time. When set, it applies in addition to maxTotalMemoryIncrease.
	// Decreases do not consume budget. Default: unlimited.
	// +optional
	MaxMemoryIncreasePerMinute *resource.Quantity `json:"maxMemoryIncreasePerMinute,omitempty"`

	// SafetyObservationPeriod is how long to observe a pod after resize before
	// concluding the resize is safe. Applies to all modes (Auto, OneShot, Canary).
	// Takes precedence over canary.observationPeriod when set. Must be >= 1m.
	// Defaults to 5m if neither this nor canary.observationPeriod is set.
	// +optional
	SafetyObservationPeriod *metav1.Duration `json:"safetyObservationPeriod,omitempty"`

	// Export configures how recommendations are exported for external
	// consumption (e.g. GitOps workflows with ArgoCD or Flux).
	// +optional
	Export *ExportConfig `json:"export,omitempty"`

	// SLOGuardrails defines application-level SLO metrics to check after
	// a resize. If any metric breaches its threshold during the safety
	// observation period, the resize is automatically reverted.
	// Requires a Prometheus-compatible metrics source.
	// +optional
	// +kubebuilder:validation:MaxItems=10
	SLOGuardrails []SLOGuardrail `json:"sloGuardrails,omitempty"`

	// TemplatePersistence optionally writes recommended resources into the
	// workload pod template (Deployment/StatefulSet) so new pods start
	// correctly sized. Default off. Do not enable under unmanaged GitOps
	// sync without adopting recommendations in Git; prefer export or
	// initialSizing in that case.
	// +optional
	TemplatePersistence *TemplatePersistence `json:"templatePersistence,omitempty"`

	// HPATargetBounds optionally clamps auto-tuned HPA utilization
	// percents after the limit cap. Unset means no user band. It does
	// not turn auto-tune on. The HPA still needs attune.io/auto-tune=true.
	// +optional
	HPATargetBounds *HPATargetBounds `json:"hpaTargetBounds,omitempty"`
}

// TemplatePersistence configures opt-in writes of recommendations into the
// owning workload's pod template.
type TemplatePersistence struct {
	// Enabled turns on template persistence. When false or unset, templates
	// are never mutated.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// When selects the trigger. Defaults to AfterSuccessfulResize when
	// Enabled is true and When is empty. AfterSuccessfulResize also
	// patches after Eviction+Evicted (InPlaceOrRecreate).
	// +kubebuilder:validation:Enum=AfterSuccessfulResize;OnRecommendation
	// +optional
	When TemplatePersistenceWhen `json:"when,omitempty"`
}

// SLOGuardrail defines an application-level metric that is checked after
// a resize to detect degradation. If the metric breaches the threshold,
// the safety monitor triggers an automatic revert.
type SLOGuardrail struct {
	// Name identifies this guardrail for logging and status reporting.
	Name string `json:"name"`

	// Query is a PromQL query that returns a scalar value.
	// Template variables: {{ .Namespace }}, {{ .WorkloadName }}, {{ .PodName }}
	Query string `json:"query"`

	// Threshold is the value that triggers a revert.
	Threshold string `json:"threshold"`

	// Comparison is "above" or "below". "above" reverts when value > threshold.
	// +kubebuilder:validation:Enum=above;below
	// +kubebuilder:default="above"
	Comparison string `json:"comparison,omitempty"`

	// EvaluationWindow is how long after resize to check. Defaults to 5m.
	// +optional
	EvaluationWindow *metav1.Duration `json:"evaluationWindow,omitempty"`
}

// ExportConfig controls recommendation export to external systems.
//
// When ConfigMap is true, the operator creates one ConfigMap per workload
// named "<policy>-<workload>-recommendations" in the policy's namespace,
// labeled with attune.io/policy and attune.io/workload.
//
// Data keys use the format "<container>.<resource>" (e.g. "app.cpu-request",
// "app.memory-limit"), plus "workload", "kind", "last-updated", and
// "<container>.confidence".
//
// Updates use merge-patch to avoid conflicts with GitOps tools (ArgoCD, Flux)
// that may annotate the same ConfigMap.
//
// Cleanup:
//   - Owner reference: ConfigMaps are garbage-collected when the AttunePolicy is deleted.
//   - Orphan cleanup: when a workload leaves the policy's selector scope, the operator
//     deletes its recommendation ConfigMap on the next reconcile.
//
// PullRequest is optional Phase B automation that opens/updates a GitHub or
// GitLab PR when recommendations drift from workload templates.
type ExportConfig struct {
	// ConfigMap enables exporting recommendations to ConfigMaps.
	// Omitted inherits AttuneDefaults. Explicit false turns ConfigMaps off.
	// +optional
	ConfigMap *bool `json:"configMap,omitempty"`

	// PullRequest enables opt-in GitOps PR automation (default off).
	// Requires a token Secret and repository identity. Never logs the token.
	// +optional
	PullRequest *GitOpsPullRequestConfig `json:"pullRequest,omitempty"`
}

// ConfigMapEnabled reports whether recommendation ConfigMaps are on.
// A nil receiver or an omitted ConfigMap is off.
func (e *ExportConfig) ConfigMapEnabled() bool {
	return e != nil && e.ConfigMap != nil && *e.ConfigMap
}

// GitOpsPullRequestConfig configures opt-in PR creation for recommendation drift.
// Feature is off unless Enabled is true.
type GitOpsPullRequestConfig struct {
	// Enabled turns on PR automation. Default false.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// Provider is "github" or "gitlab". Default "github".
	// +kubebuilder:validation:Enum=github;gitlab
	// +optional
	Provider string `json:"provider,omitempty"`

	// TokenSecretRef references a Secret key holding a PAT / project token.
	// GitHub: repo contents + pull requests. GitLab: api scope on the project.
	// Required when Enabled is true.
	// +optional
	TokenSecretRef *SecretKeyRef `json:"tokenSecretRef,omitempty"`

	// Repository is "owner/name" (GitHub) or "group/project" (GitLab path).
	// Required when Enabled is true.
	// +optional
	Repository string `json:"repository,omitempty"`

	// BaseBranch is the PR target branch. Defaults to "main".
	// +optional
	BaseBranch string `json:"baseBranch,omitempty"`

	// APIURL overrides the API base URL (Enterprise GitHub or self-hosted GitLab).
	// Defaults: https://api.github.com or https://gitlab.com/api/v4.
	// +optional
	APIURL string `json:"apiUrl,omitempty"`

	// AllowPrivateEndpoints permits RFC1918/ULA API hosts (self-hosted
	// GitLab/Gitea/Bitbucket). Loopback, link-local (including cloud
	// metadata), and unspecified addresses stay blocked. Default false.
	// +optional
	AllowPrivateEndpoints bool `json:"allowPrivateEndpoints,omitempty"`

	// Cooldown is the minimum time between PR create/update attempts for this
	// policy. Defaults to 24h.
	// +optional
	Cooldown *metav1.Duration `json:"cooldown,omitempty"`

	// MinChangePercent is the minimum absolute percent change (per container
	// resource vs template) required to open or update a PR. Defaults to 10.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	MinChangePercent *int32 `json:"minChangePercent,omitempty"`

	// Labels are applied to the pull request when supported by the provider.
	// +optional
	// +kubebuilder:validation:MaxItems=20
	Labels []string `json:"labels,omitempty"`

	// DryRun logs the intended PR and updates status without calling the
	// remote API. Useful for CI and first enablement.
	// +optional
	DryRun *bool `json:"dryRun,omitempty"`
}

// CanaryConfig defines canary rollout parameters.
type CanaryConfig struct {
	// Percentage is the percentage of pods to resize first.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	Percentage int32 `json:"percentage"`

	// ObservationPeriod is how long to observe canary pods before proceeding.
	ObservationPeriod metav1.Duration `json:"observationPeriod"`

	// AutoPromote controls whether the operator automatically promotes the
	// resize to all pods after the observation period passes without safety
	// violations. When false (default), the user must manually switch the
	// mode to Auto to resize the remaining pods.
	// +optional
	AutoPromote bool `json:"autoPromote,omitempty"`
}

// ResizeSchedule restricts when resize operations can be applied.
type ResizeSchedule struct {
	// Windows defines time-of-day ranges when resizes are allowed.
	// If multiple windows are specified, resizes are allowed during any of them.
	// +optional
	Windows []TimeWindow `json:"windows,omitempty"`

	// DaysOfWeek restricts resizes to specific days. Values: Monday through Sunday.
	// If omitted, all days are allowed.
	// An overnight window (End before Start) uses the weekday when the window
	// opened for the post-midnight tail. Monday 22:00-06:00 includes Tuesday
	// 03:00 and excludes Tuesday 23:00.
	// +optional
	// +kubebuilder:validation:items:Enum=Monday;Tuesday;Wednesday;Thursday;Friday;Saturday;Sunday
	DaysOfWeek []string `json:"daysOfWeek,omitempty"`

	// Timezone for interpreting window start/end times. Must be a valid
	// IANA timezone name (e.g. "America/New_York"). Default: "UTC".
	// +kubebuilder:default=UTC
	// +optional
	Timezone string `json:"timezone,omitempty"`
}

// TimeWindow defines a daily time range.
type TimeWindow struct {
	// Start time in HH:MM format (24-hour).
	// +kubebuilder:validation:Pattern=`^([01]\d|2[0-3]):[0-5]\d$`
	Start string `json:"start"`

	// End time in HH:MM format (24-hour). The end minute is exclusive.
	// If end < start, the window wraps past midnight (for example
	// start=22:00, end=06:00). If end equals start, the window never
	// opens and admission rejects it. Times are local wall-clock minutes
	// in Timezone, including DST spring-forward gaps and fall-back
	// repeated hours.
	// +kubebuilder:validation:Pattern=`^([01]\d|2[0-3]):[0-5]\d$`
	End string `json:"end"`
}

// CooldownStatus exposes the effective cooldown with exponential backoff details.
type CooldownStatus struct {
	// EffectiveCooldown is the current cooldown duration including backoff.
	// +optional
	EffectiveCooldown *metav1.Duration `json:"effectiveCooldown,omitempty"`

	// BackoffMultiplier is the current backoff multiplier (1, 2, 4, 8, or 16).
	// +optional
	BackoffMultiplier int32 `json:"backoffMultiplier,omitempty"`

	// ConsecutiveReverts is the number of consecutive reverts driving the backoff.
	// +optional
	ConsecutiveReverts int32 `json:"consecutiveReverts,omitempty"`
}

// AttunePolicyStatus defines the observed state of AttunePolicy.
type AttunePolicyStatus struct {
	// Conditions represent the latest available observations of the policy's state.
	// +listType=map
	// +listMapKey=type
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// Workloads summarizes workload discovery and resize counts.
	// +optional
	Workloads WorkloadStatus `json:"workloads,omitempty"`

	// Cooldown exposes the effective cooldown including exponential backoff.
	// +optional
	Cooldown *CooldownStatus `json:"cooldown,omitempty"`

	// Recommendations contains per-workload resource recommendations.
	// +kubebuilder:validation:MaxItems=500
	// +optional
	Recommendations []WorkloadRecommendation `json:"recommendations,omitempty"`

	// Savings summarizes estimated resource savings.
	// +optional
	Savings SavingsStatus `json:"savings,omitempty"`

	// ResizeHistory records past resize operations.
	// +kubebuilder:validation:MaxItems=50
	// +optional
	ResizeHistory []ResizeHistoryEntry `json:"resizeHistory,omitempty"`

	// WorkloadErrors records per-workload errors from the most recent
	// reconcile cycle. Capped at 10. A pod list failure or a missing
	// selector is included when it fits. Savings still uses one
	// recommendation diff for that workload when the row is dropped.
	// +kubebuilder:validation:MaxItems=10
	// +optional
	WorkloadErrors []WorkloadError `json:"workloadErrors,omitempty"`

	// Canary tracks the canary rollout phase when autoPromote is enabled.
	// +optional
	Canary *CanaryStatus `json:"canary,omitempty"`

	// LastReconcileTime is the timestamp of the most recent status write.
	// A reconcile that finds Ready already in the intended state does not
	// stamp this field again.
	// +optional
	LastReconcileTime *metav1.Time `json:"lastReconcileTime,omitempty"`

	// GitOpsPR records the last notification PR. Status survives a GitOps
	// apply that replaces metadata.annotations on the policy.
	// +optional
	GitOpsPR *GitOpsPRStatus `json:"gitopsPR,omitempty"`

	// ResizeConfirmState is controller-owned JSON for in-flight resize
	// confirms. The annotation attune.io/resize-confirm-pending is only a
	// wake-up list. Quantities in that annotation are ignored.
	// +optional
	ResizeConfirmState string `json:"resizeConfirmState,omitempty"`
}

// GitOpsPRStatus is the last export.pullRequest notification.
type GitOpsPRStatus struct {
	// DriftFingerprint is a stable hash of the last notified drift table.
	// +optional
	DriftFingerprint string `json:"driftFingerprint,omitempty"`

	// LastAttempt is when Attune last tried to open or update a PR.
	// +optional
	LastAttempt *metav1.Time `json:"lastAttempt,omitempty"`

	// URL is the last successfully opened or updated pull request.
	// +optional
	URL string `json:"url,omitempty"`
}

// WorkloadError records an error encountered while processing a specific workload.
type WorkloadError struct {
	// Workload is the name of the affected workload.
	Workload string `json:"workload"`

	// Error is a human-readable description of the error.
	Error string `json:"error"`
}

// CanaryStatus tracks the canary rollout progression.
type CanaryStatus struct {
	// Phase indicates the current canary state.
	// CanaryInProgress: canary pods resized, observing for safety violations.
	// FullRollout: observation passed with no violations, all pods are being resized.
	// +optional
	Phase CanaryPhase `json:"phase,omitempty"`

	// StartTime is when the canary subset was first resized.
	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`

	// ObservedGeneration is the policy generation when this canary cycle
	// started. If the policy spec changes (generation increments), the
	// canary observation resets so the new configuration is re-validated.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Pods lists the names of pods selected for the canary subset.
	// Populated when Mode is Canary and pods have been resized.
	// +kubebuilder:validation:MaxItems=100
	// +optional
	Pods []string `json:"pods,omitempty"`

	// Workloads tracks per-app canary phase. Policy Phase stays
	// CanaryInProgress until every listed app has reached FullRollout.
	// +optional
	// +kubebuilder:validation:MaxItems=100
	Workloads []CanaryWorkloadStatus `json:"workloads,omitempty"`
}

// CanaryWorkloadStatus is one matched app during a canary rollout.
type CanaryWorkloadStatus struct {
	// Workload is the Deployment or StatefulSet name.
	Workload string `json:"workload"`

	// Phase is CanaryInProgress or FullRollout for this app.
	// +optional
	Phase CanaryPhase `json:"phase,omitempty"`

	// StartTime is when this app's canary subset was first resized.
	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`

	// Pods lists this app's canary pod names.
	// +optional
	// +kubebuilder:validation:MaxItems=100
	Pods []string `json:"pods,omitempty"`
}

// WorkloadStatus summarizes workload counts.
type WorkloadStatus struct {
	// Discovered is the number of workloads matching the target selector.
	Discovered int32 `json:"discovered"`

	// WithRecommendations is the number of workloads with active recommendations.
	WithRecommendations int32 `json:"withRecommendations"`

	// Resized is the number of workloads that have been resized.
	Resized int32 `json:"resized"`

	// Pending is the number of workloads awaiting resize.
	Pending int32 `json:"pending"`

	// Deferred is the number of pods whose in-place resize is Deferred by the
	// kubelet (node cannot accept the change yet). Retried automatically when
	// the condition clears on a later reconcile.
	// +optional
	Deferred int32 `json:"deferred,omitempty"`

	// Infeasible is the number of pods whose in-place resize is Infeasible on
	// the current node. With resizeMethod InPlaceOnly these pods are skipped;
	// with InPlaceOrRecreate the operator may fall back to eviction.
	// +optional
	Infeasible int32 `json:"infeasible,omitempty"`

	// DataPointsCollected is the maximum number of data points collected across
	// all containers in the discovered workloads.
	// +optional
	DataPointsCollected int32 `json:"dataPointsCollected,omitempty"`

	// DataPointsRequired is the minimum number of data points needed before
	// generating recommendations (from metricsSource.minimumDataPoints).
	// +optional
	DataPointsRequired int32 `json:"dataPointsRequired,omitempty"`
}

// WorkloadRecommendation contains recommendations for a single workload.
type WorkloadRecommendation struct {
	// Workload is the name of the workload.
	Workload string `json:"workload"`

	// Kind is the kind of the workload (e.g. Deployment, StatefulSet).
	Kind string `json:"kind"`

	// Containers contains per-container recommendations.
	Containers []ContainerRecommendation `json:"containers"`

	// LastDataTime is the timestamp when Prometheus last returned non-empty
	// data for this workload. Used for staleness detection.
	// +optional
	LastDataTime *metav1.Time `json:"lastDataTime,omitempty"`

	// Stale indicates the recommendation is based on cached data because
	// Prometheus did not return fresh data during the most recent query.
	// Resizes, startup boost, initial sizing webhook, template persistence,
	// ConfigMap rewrite, and GitOps drift are not executed with stale
	// recommendations.
	// +optional
	Stale bool `json:"stale,omitempty"`
}

// ContainerRecommendation contains recommendations for a single container.
type ContainerRecommendation struct {
	// Name is the container name.
	Name string `json:"name"`

	// Current contains the current resource values.
	Current ResourceValues `json:"current"`

	// Recommended contains the recommended resource values.
	Recommended ResourceValues `json:"recommended"`

	// Explanation contains the reasoning chain behind the recommendation.
	// +optional
	Explanation *ContainerRecommendationExplanation `json:"explanation,omitempty"`

	// Confidence is the confidence score of the recommendation (0-1).
	Confidence float64 `json:"confidence"`

	// DataPoints is the number of data points used to generate the recommendation.
	DataPoints int32 `json:"dataPoints"`

	// LastUpdated is the timestamp of the last recommendation update.
	LastUpdated metav1.Time `json:"lastUpdated"`
}

// ContainerRecommendationExplanation stores per-resource recommendation reasoning.
type ContainerRecommendationExplanation struct {
	// CPU contains the CPU recommendation reasoning.
	// +optional
	CPU *ResourceRecommendationExplanation `json:"cpu,omitempty"`

	// Memory contains the memory recommendation reasoning.
	// +optional
	Memory *ResourceRecommendationExplanation `json:"memory,omitempty"`
}

// ResourceRecommendationExplanation captures the estimator chain output for one resource.
type ResourceRecommendationExplanation struct {
	// RawPercentile is the selected percentile before any adjustments.
	RawPercentile resource.Quantity `json:"rawPercentile"`

	// Overhead is the configured overhead percentage applied to the raw percentile.
	Overhead float64 `json:"overhead"`

	// AfterOverhead is the value after applying the overhead.
	AfterOverhead resource.Quantity `json:"afterOverhead"`

	// BurstFactor is the multiplier applied when burst is detected (max > 3x p95).
	// 1.0 when no burst. Uses logarithmic scaling to avoid excessive inflation.
	// +optional
	BurstFactor float64 `json:"burstFactor,omitempty"`

	// AfterBurst is the value after applying the burst factor.
	// +optional
	AfterBurst resource.Quantity `json:"afterBurst,omitempty"`

	// Confidence is the profile confidence score used for adjustment.
	Confidence float64 `json:"confidence"`

	// ConfidenceFactor is the multiplier derived from the confidence score.
	ConfidenceFactor float64 `json:"confidenceFactor"`

	// AfterConfidence is the value after applying the confidence adjustment.
	AfterConfidence resource.Quantity `json:"afterConfidence"`

	// Bounds are the configured minimum and maximum limits.
	Bounds ResourceBounds `json:"bounds"`

	// BoundsApplied indicates whether the value was clamped to min, max, or neither.
	// +optional
	BoundsApplied string `json:"boundsApplied,omitempty"`

	// AfterBounds is the value after bounds clamping.
	AfterBounds resource.Quantity `json:"afterBounds"`

	// MinChangePercent is the minimum change threshold required to alter the current value.
	MinChangePercent float64 `json:"minChangePercent"`

	// MaxChangePercent is the maximum allowed change threshold.
	MaxChangePercent float64 `json:"maxChangePercent"`

	// ChangeFilterApplied indicates whether the result was filtered or capped.
	// +optional
	ChangeFilterApplied string `json:"changeFilterApplied,omitempty"`

	// AfterChangeFilter is the value after change filtering.
	AfterChangeFilter resource.Quantity `json:"afterChangeFilter"`

	// Final is the final resource recommendation after any post-processing.
	Final resource.Quantity `json:"final"`

	// FinalAdjustment describes any controller-level adjustment after the estimator chain.
	// +optional
	FinalAdjustment string `json:"finalAdjustment,omitempty"`
}

// ResourceValues represents CPU and memory resource values.
type ResourceValues struct {
	// CPURequest is the CPU request value.
	CPURequest resource.Quantity `json:"cpuRequest"`

	// CPULimit is the CPU limit value.
	CPULimit resource.Quantity `json:"cpuLimit"`

	// MemoryRequest is the memory request value.
	MemoryRequest resource.Quantity `json:"memoryRequest"`

	// MemoryLimit is the memory limit value.
	MemoryLimit resource.Quantity `json:"memoryLimit"`
}

// MaxResizeHistoryEntries is the cap on status.resizeHistory.
// It matches the kubebuilder MaxItems marker on that field.
const MaxResizeHistoryEntries = 50

// MaxWorkloadErrors is the cap on status.workloadErrors.
// It matches the kubebuilder MaxItems marker on that field.
const MaxWorkloadErrors = 10

// ResizeHistoryEntry records a single resize operation.
type ResizeHistoryEntry struct {
	// Timestamp is when the resize operation occurred.
	Timestamp metav1.Time `json:"timestamp"`

	// Workload is the name of the resized workload.
	Workload string `json:"workload"`

	// Container is the name of the resized container.
	Container string `json:"container"`

	// Resource is the resource type that was resized, or "template" when the
	// history entry records a workload template persistence patch.
	// +kubebuilder:validation:Enum=cpu;memory;cpu+memory;template
	Resource string `json:"resource"`

	// From is the previous resource value.
	From string `json:"from"`

	// To is the new resource value.
	To string `json:"to"`

	// Method is the resize method used.
	// +kubebuilder:validation:Enum=InPlace;Eviction;TemplatePersistence
	Method string `json:"method"`

	// Result is the outcome of the resize operation.
	// +kubebuilder:validation:Enum=Success;Failed;Reverted;Evicted;TemplatePatched
	Result ResizeResult `json:"result"`

	// Reason explains why the resize was reverted or failed.
	// Only populated when Result is Reverted or Failed.
	// This is a free-form string, not a CRD enum. Values include:
	// oomkill, restart, notready, throttle, annotation-conflict,
	// immediate-safety-check, slo:<name>, infeasible (kubelet
	// Infeasible with InPlaceOnly), eviction_last_replica,
	// eviction_denied, eviction_list_failed, eviction_no_selector.
	// +optional
	Reason string `json:"reason,omitempty"`
}

// SavingsStatus summarizes estimated resource savings.
type SavingsStatus struct {
	// CPURequestReduction is the total CPU request reduction (e.g. "200m").
	CPURequestReduction string `json:"cpuRequestReduction,omitempty"`

	// CPURequestTotal is the total current CPU requests across all workloads (e.g. "2000m").
	// +optional
	CPURequestTotal string `json:"cpuRequestTotal,omitempty"`

	// MemoryRequestReduction is the total memory request reduction (e.g. "256Mi").
	MemoryRequestReduction string `json:"memoryRequestReduction,omitempty"`

	// MemoryRequestTotal is the total current memory requests across all workloads (e.g. "2Gi").
	// +optional
	MemoryRequestTotal string `json:"memoryRequestTotal,omitempty"`

	// EstimatedMonthlySavings is the estimated monthly cost savings based on
	// configured or default pricing (e.g. "$12.50").
	EstimatedMonthlySavings string `json:"estimatedMonthlySavings,omitempty"`

	// CPURequestIncrease is the total CPU request increase for under-provisioned
	// workloads (e.g. "500m"). Empty when all recommendations are decreases.
	// +optional
	CPURequestIncrease string `json:"cpuRequestIncrease,omitempty"`

	// MemoryRequestIncrease is the total memory request increase for under-provisioned
	// workloads (e.g. "512Mi"). Empty when all recommendations are decreases.
	// +optional
	MemoryRequestIncrease string `json:"memoryRequestIncrease,omitempty"`

	// EstimatedMonthlyCostIncrease is the estimated monthly cost increase for
	// under-provisioned workloads based on configured or default pricing (e.g. "$5.00").
	// +optional
	EstimatedMonthlyCostIncrease string `json:"estimatedMonthlyCostIncrease,omitempty"`

	// ReclaimedCPURequest is estimated freeable CPU request capacity if recommended
	// decreases were applied (same quantity as cpuRequestReduction). Preferred field
	// name for bin-packing and cluster-autoscaler capacity planning.
	// +optional
	ReclaimedCPURequest string `json:"reclaimedCpuRequest,omitempty"`

	// ReclaimedMemoryRequest is estimated freeable memory request capacity if
	// recommended decreases were applied (same quantity as memoryRequestReduction).
	// +optional
	ReclaimedMemoryRequest string `json:"reclaimedMemoryRequest,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=ap,categories={attune}
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.updateStrategy.type`
// +kubebuilder:printcolumn:name="Workloads",type=integer,JSONPath=`.status.workloads.discovered`
// +kubebuilder:printcolumn:name="Recs",type=integer,JSONPath=`.status.workloads.withRecommendations`
// +kubebuilder:printcolumn:name="Resized",type=integer,JSONPath=`.status.workloads.resized`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:printcolumn:name="CPU Saved",type=string,JSONPath=`.status.savings.cpuRequestReduction`,priority=1
// +kubebuilder:printcolumn:name="Mem Saved",type=string,JSONPath=`.status.savings.memoryRequestReduction`,priority=1

// AttunePolicy is the Schema for the attunepolicies API.
type AttunePolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AttunePolicySpec   `json:"spec,omitempty"`
	Status AttunePolicyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// AttunePolicyList contains a list of AttunePolicy.
type AttunePolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AttunePolicy `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AttunePolicy{}, &AttunePolicyList{})
}
