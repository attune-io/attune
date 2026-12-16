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
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sync/errgroup"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	k8sresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
	rsmetrics "github.com/attune-io/attune/internal/metrics"
	"github.com/attune-io/attune/internal/operatormetrics"
	"github.com/attune-io/attune/internal/recommendation"
	"github.com/attune-io/attune/internal/validation"
	pkgdefaults "github.com/attune-io/attune/pkg/defaults"
)

const defaultServiceAccountTokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token"

// prometheusSATokenPath is the projected manager token file. Tests may override.
var prometheusSATokenPath = defaultServiceAccountTokenPath

// collectorEntry wraps a MetricsCollector with a last-used timestamp
// for TTL-based eviction.
type collectorEntry struct {
	collector rsmetrics.MetricsCollector
	lastUsed  time.Time
}

// MetricsCollectorFactory creates MetricsCollector instances from a Prometheus address
// and optional collector options (headers, bearer token, TLS).
// This enables dependency injection for testing.
type MetricsCollectorFactory func(address string, opts *rsmetrics.CollectorOptions) (rsmetrics.MetricsCollector, error)

const (
	// maxCollectors bounds the collector cache to prevent memory-based DoS
	// via address rotation in CRD specs.
	maxCollectors = 64
	// collectorTTL is how long an unused collector stays cached before eviction.
	collectorTTL = 10 * time.Minute
)

// Default overhead percentages parsed once from the canonical string constants
// in api/v1alpha1/defaults.go. This avoids hardcoding magic numbers that could
// drift if the constants change.
var (
	defaultCPUOverhead    = mustParseFloat(attunev1alpha1.DefaultCPUOverhead)
	defaultMemoryOverhead = mustParseFloat(attunev1alpha1.DefaultMemoryOverhead)
)

func mustParseFloat(s string) float64 {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		panic("invalid default constant: " + s)
	}
	return v
}

// getOrCreateCollector returns a cached collector for the given Prometheus
// config, creating one if needed. Delegates to getOrCreateCollectorByKey.
func (r *AttunePolicyReconciler) getOrCreateCollector(config *attunev1alpha1.PrometheusConfig, opts *rsmetrics.CollectorOptions) (rsmetrics.MetricsCollector, error) {
	cacheKey := collectorCacheKey(config, opts)
	return r.getOrCreateCollectorByKey(cacheKey, config.Address, func() (rsmetrics.MetricsCollector, error) {
		return r.MetricsFactory(config.Address, opts)
	})
}

// getOrCreateCollectorByKey returns a cached collector for the given key,
// creating one via factory if needed. The cache is bounded at maxCollectors
// entries, stale entries are TTL-evicted, and LoadOrStore prevents duplicate
// collectors from concurrent goroutines.
func (r *AttunePolicyReconciler) getOrCreateCollectorByKey(cacheKey, description string, factory func() (rsmetrics.MetricsCollector, error)) (rsmetrics.MetricsCollector, error) {
	now := r.now()

	if cached, ok := r.collectors.Load(cacheKey); ok {
		entry, _ := cached.(*collectorEntry)
		if entry != nil {
			r.collectors.CompareAndSwap(cacheKey, cached, &collectorEntry{collector: entry.collector, lastUsed: now})
			return entry.collector, nil
		}
	}

	// Evict stale entries before checking capacity.
	ttl := r.CollectorTTL
	if ttl == 0 {
		ttl = collectorTTL
	}
	r.collectors.Range(func(key, value any) bool {
		entry, ok := value.(*collectorEntry)
		if !ok || entry == nil {
			r.collectors.Delete(key)
			return true
		}
		if now.Sub(entry.lastUsed) > ttl {
			r.collectors.Delete(key)
			if closer, ok := entry.collector.(io.Closer); ok {
				_ = closer.Close()
			}
		}
		return true
	})

	var count int
	r.collectors.Range(func(_, _ any) bool {
		count++
		return count < maxCollectors
	})
	if count >= maxCollectors {
		return nil, fmt.Errorf("collector cache full (%d entries); refusing new collector %q; consolidate policies to use fewer distinct addresses, or use an AttuneDefaults resource to share a single address across all policies", maxCollectors, description)
	}

	collector, err := factory()
	if err != nil {
		return nil, err
	}
	entry := &collectorEntry{collector: collector, lastUsed: now}
	actual, loaded := r.collectors.LoadOrStore(cacheKey, entry)
	if loaded {
		// Another goroutine won the race; close our unused collector's transport.
		if closer, ok := collector.(io.Closer); ok {
			_ = closer.Close()
		}
	}
	stored, _ := actual.(*collectorEntry)
	if stored == nil {
		return nil, fmt.Errorf("unexpected nil collector entry for key %q", description)
	}
	return stored.collector, nil
}

// secretForCacheKey returns a stable identifier for a secret value that is safe
// to embed in cache keys. We use FNV-1a (non-cryptographic hash) so that different
// secrets produce different keys (required for secret rotation to create new
// collector entries) without ever using a cryptographic hash (SHA256) on secret
// bytes. This satisfies CodeQL "weak crypto on sensitive data" while preserving
// the exact cache behavior the unit tests expect.
func secretForCacheKey(val string) string {
	if val == "" {
		return ""
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(val))
	return fmt.Sprintf("%x", h.Sum64())
}

func collectorConfigPrefix(address string, headers map[string]string, tlsConfig *attunev1alpha1.TLSConfig) string {
	key := address
	if tlsConfig != nil && tlsConfig.InsecureSkipVerify {
		key += "|insecure"
	}
	// Sort header keys for deterministic cache keys (map iteration is random).
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		// Use non-crypto identifier for header values (may contain tokens) to avoid
		// CodeQL "weak crypto on sensitive data" while keeping cache keys stable.
		key += fmt.Sprintf("|h:%s=%s", k, secretForCacheKey(headers[k]))
	}
	return key
}

// collectorCacheKey builds a cache key that includes address, headers,
// bearer token identity, and TLS settings.
func collectorCacheKey(config *attunev1alpha1.PrometheusConfig, opts *rsmetrics.CollectorOptions) string {
	headers := map[string]string(nil)
	var tlsConfig *attunev1alpha1.TLSConfig
	if opts != nil {
		headers = opts.Headers
		if opts.InsecureSkipVerify {
			tlsConfig = &attunev1alpha1.TLSConfig{InsecureSkipVerify: true}
		}
	}
	key := collectorConfigPrefix(config.Address, headers, tlsConfig)
	if opts != nil && opts.BearerToken != "" {
		// Use non-crypto identifier for BearerToken (a secret) to avoid
		// CodeQL "weak crypto on sensitive data" while keeping cache keys stable.
		key += fmt.Sprintf("|bearer:%s", secretForCacheKey(opts.BearerToken))
	}
	if opts != nil && len(opts.QueryParameters) > 0 {
		sortedKeys := make([]string, 0, len(opts.QueryParameters))
		for k := range opts.QueryParameters {
			sortedKeys = append(sortedKeys, k)
		}
		slices.Sort(sortedKeys)
		for _, k := range sortedKeys {
			key += fmt.Sprintf("|qp:%s=%s", k, opts.QueryParameters[k])
		}
	}
	if opts != nil && opts.SigV4 != nil {
		key += fmt.Sprintf("|sigv4:%s|role:%s", opts.SigV4.Region, opts.SigV4.RoleARN)
		if opts.SigV4.ExternalID != "" {
			key += "|ext:" + opts.SigV4.ExternalID
		}
	}
	return key
}

func (r *AttunePolicyReconciler) computeRecommendations(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	workload client.Object,
	collector rsmetrics.MetricsCollector,
	qb rsmetrics.QueryBuilder,
	cpuEngine, memEngine *recommendation.RecommendationEngine,
	excludeSet map[string]bool,
	pods []corev1.Pod,
) (rec *attunev1alpha1.WorkloadRecommendation, queryErrors int, failedMetricTypes []string, maxDataPoints int, seriesCapped bool, err error) { //nolint:unparam // error return kept for interface contract
	logger := log.FromContext(ctx)
	logInvalidMemoryFromCPURatio(logger, policy)
	containers, err := r.recommendationContainers(ctx, workload)
	if err != nil {
		return nil, 0, nil, 0, false, err
	}
	if len(containers) == 0 {
		return nil, 0, nil, 0, false, nil
	}

	// Fallback: build engines if not pre-built (used in tests).
	// A non-empty containerPolicies list builds per container below.
	if policy == nil || len(policy.Spec.ContainerPolicies) == 0 {
		if cpuEngine == nil || memEngine == nil {
			cpuEngine, memEngine = buildRecommendationEngines(policy)
		}
	}
	if excludeSet == nil {
		excludeSet = pkgdefaults.EffectiveExcludedContainers(policy)
	}

	historyWindow := r.parseHistoryWindow(policy)
	minimumDataPoints := r.getMinimumDataPoints(policy)

	now := r.now()
	start := now.Add(-historyWindow)
	// Representative pod sampling uses the shared pods list from Reconcile
	// (one NS-wide List), not a per-workload List here.
	podRegex := r.getPodRegex(workload)
	if r.maxPodsInMetricsQuery() > 0 && len(pods) > r.maxPodsInMetricsQuery() {
		podRegex = r.metricsPodRegex(workload, pods)
		logger.V(1).Info("Sampled pods for metrics query",
			"workload", workload.GetName(),
			"totalPods", len(pods),
			"sampled", r.maxPodsInMetricsQuery())
	}

	queryStep := r.getQueryStep(policy)
	if queryStep != attunev1alpha1.DefaultQueryStep {
		logger.V(1).Info("Using custom query step", "queryStep", queryStep)
	}
	// Run CPU and memory queries concurrently. They are independent queries
	// against the same metrics backend. The rate limiter provides backpressure,
	// so concurrent queries are safe.
	rateWindow := r.getRateWindow(policy)
	excludeHistory := excludeStartupHistory(policy)
	var cpuSamplesByContainer, memSamplesByContainer map[string][]rsmetrics.Sample
	var cpuErr, memErr, cpuCapped, memCapped bool
	var qg errgroup.Group
	qg.Go(func() error {
		cpuCtx := rsmetrics.WithNanInfLabels(ctx, policy.Namespace, policy.Name, "cpu")
		cpuQB := qb
		if excludeHistory {
			// Per-pod CPU series, collapsed with max by (pod, container),
			// then filter. Memory keeps the original builder. Do not mutate qb.
			cpuCtx = rsmetrics.WithPreservePodSeries(cpuCtx)
			cpuQB = cpuQueryBuilderForStartupHistory(qb)
		}
		cpuSamplesByContainer, cpuErr, cpuCapped = queryMetricsGrouped(cpuCtx, collector, cpuQB, policy.Namespace, podRegex, "cpu", start, now, queryStep, rateWindow)
		return nil
	})
	qg.Go(func() error {
		memCtx := rsmetrics.WithNanInfLabels(ctx, policy.Namespace, policy.Name, "memory")
		memSamplesByContainer, memErr, memCapped = queryMetricsGrouped(memCtx, collector, qb, policy.Namespace, podRegex, "memory", start, now, queryStep, rateWindow)
		return nil
	})
	_ = qg.Wait()
	if cpuErr {
		queryErrors++
		failedMetricTypes = append(failedMetricTypes, "CPU")
	}
	if memErr {
		queryErrors++
		failedMetricTypes = append(failedMetricTypes, "memory")
	}
	seriesCapped = cpuCapped || memCapped

	// Post-filter CPU only. blockedReuse is about the aggregated series:
	// one young pod with no surviving points does not block the workload
	// when an older pod still has enough points.
	var startupDropped, startupSkipped map[string]bool
	blockedReuse := false
	if excludeHistory {
		startupDropped = make(map[string]bool, len(cpuSamplesByContainer))
		startupSkipped = make(map[string]bool, len(cpuSamplesByContainer))
		if cpuSamplesByContainer == nil {
			cpuSamplesByContainer = map[string][]rsmetrics.Sample{}
		}
		boost := policy.Spec.CPU.StartupBoost.Duration.Duration
		agg := resolvePodAggregation(policy)
		for name, samples := range cpuSamplesByContainer {
			filtered := filterStartupCPUSamples(samples, pods, boost, rateWindow, agg)
			cpuSamplesByContainer[name] = filtered.Samples
			startupDropped[name] = filtered.Dropped
			startupSkipped[name] = filtered.Skipped
		}
		// A failed or empty CPU query did not delete startup points, so the
		// prior rec can still be reused. Block only when this filter removed
		// points and every eligible container is still under the minimum.
		if !cpuErr {
			droppedEligible := false
			allBelow := true
			sawEligible := false
			for _, container := range containers {
				if excludeSet[container.Name] {
					continue
				}
				sawEligible = true
				sampleKey := container.Name
				if _, ok := cpuSamplesByContainer[sampleKey]; !ok {
					sampleKey = ""
				}
				if startupDropped[sampleKey] {
					droppedEligible = true
				}
				if len(samplesForContainer(cpuSamplesByContainer, container.Name)) >= int(minimumDataPoints) {
					allBelow = false
				}
			}
			blockedReuse = sawEligible && droppedEligible && allBelow
		}
	}

	var containerRecs []attunev1alpha1.ContainerRecommendation
	eligibleContainers := 0
	// True when a container had data for only one resource and neither live
	// pods nor a prior rec could hold the missing arm (template must not
	// become a fresh apply target).
	partialUnfilled := false

	for _, container := range containers {
		if excludeSet[container.Name] {
			logger.Info("Skipping excluded container",
				"container", container.Name,
				"reason", pkgdefaults.ExclusionReason(policy, container.Name))
			r.planContainerOOMBump(ctx, policy, workload, container.Name, true, 0, false, pods, now)
			continue
		}
		eligibleContainers++

		startupExcluded, startupExcludeSkipped := false, false
		if excludeHistory {
			sampleKey := container.Name
			if _, ok := cpuSamplesByContainer[sampleKey]; !ok {
				sampleKey = ""
			}
			startupExcluded = startupDropped[sampleKey]
			startupExcludeSkipped = startupSkipped[sampleKey]
		}
		cpuForContainer, memForContainer := enginesForContainer(policy, container.Name, cpuEngine, memEngine)
		crec, ok, unfilled, pts := r.recommendContainer(ctx, recommendContainerInput{
			policy:                policy,
			workload:              workload,
			container:             container,
			cpuSamples:            samplesForContainer(cpuSamplesByContainer, container.Name),
			memSamples:            samplesForContainer(memSamplesByContainer, container.Name),
			cpuEngine:             cpuForContainer,
			memEngine:             memForContainer,
			pods:                  pods,
			now:                   now,
			minimumDataPoints:     minimumDataPoints,
			startupExcluded:       startupExcluded,
			startupExcludeSkipped: startupExcludeSkipped,
		})
		if pts > maxDataPoints {
			maxDataPoints = pts
		}
		if unfilled {
			partialUnfilled = true
		}
		if ok {
			containerRecs = append(containerRecs, crec)
		}
	}

	if len(containerRecs) == 0 {
		// Only reuse when an eligible container had no usable data.
		// Exclude-all must still return nil so status drops the rec.
		// Under memoryFromCpuRatio, reuse only a ratio-derived prior rec.
		// Startup exclusion that dropped points and left every eligible
		// container below minimumDataPoints must not republish a prior CPU
		// rec, including a memoryFromCpuRatio rec derived from that CPU.
		// A failed or empty query did not drop points and still reuses.
		if eligibleContainers > 0 && !blockedReuse && staleReuseAllowed(policy, workloadKindName(workload), workload.GetName()) {
			freshness := recommendationFreshnessBound(queryStep)
			if reused := reuseStaleRecommendation(policy, workloadKindName(workload), workload.GetName(), now, freshness); reused != nil {
				logger.Info("Reusing prior recommendation as stale; Prometheus returned no fresh data",
					"workload", workload.GetName(),
					"kind", workloadKindName(workload))
				return reused, queryErrors, failedMetricTypes, maxDataPoints, seriesCapped, nil
			}
		}
		return nil, queryErrors, failedMetricTypes, maxDataPoints, seriesCapped, nil
	}

	last := latestFiniteSampleTime(cpuSamplesByContainer, memSamplesByContainer)
	if last.IsZero() {
		last = now
	}
	lastDataTime := metav1.NewTime(last)
	freshness := recommendationFreshnessBound(queryStep)
	stale := now.Sub(last) > freshness || partialUnfilled
	if stale {
		logger.Info("Recommendation is stale; last Prometheus data is older than freshness bound",
			"workload", workload.GetName(),
			"lastDataTime", lastDataTime,
			"freshnessBound", freshness,
			"partialUnfilled", partialUnfilled)
	}
	return &attunev1alpha1.WorkloadRecommendation{
		Containers:   containerRecs,
		LastDataTime: &lastDataTime,
		Stale:        stale,
	}, queryErrors, failedMetricTypes, maxDataPoints, seriesCapped, nil
}

// recommendContainerInput is the already-fetched query result for one
// container. Dual PromQL and stale reuse stay in computeRecommendations.
type recommendContainerInput struct {
	policy                *attunev1alpha1.AttunePolicy
	workload              client.Object
	container             corev1.Container
	cpuSamples            []rsmetrics.Sample
	memSamples            []rsmetrics.Sample
	cpuEngine             *recommendation.RecommendationEngine
	memEngine             *recommendation.RecommendationEngine
	pods                  []corev1.Pod
	now                   time.Time
	minimumDataPoints     int32
	startupExcluded       bool
	startupExcludeSkipped bool
}

// recommendContainer builds one container rec from grouped samples.
// ok is false when both resources are below minimumDataPoints.
// dataPoints is the larger of the CPU and memory profile counts, except
// when memoryFromCpuRatio is waiting on CPU (CPU count only).
func (r *AttunePolicyReconciler) recommendContainer(
	ctx context.Context,
	in recommendContainerInput,
) (rec attunev1alpha1.ContainerRecommendation, ok bool, partialUnfilled bool, dataPoints int) {
	logger := log.FromContext(ctx)
	policy := in.policy
	workload := in.workload
	container := in.container
	containerName := container.Name
	cpuSamples := in.cpuSamples
	memSamples := in.memSamples
	cpuEngine := in.cpuEngine
	memEngine := in.memEngine
	pods := in.pods
	now := in.now
	minimumDataPoints := in.minimumDataPoints

	maxSamples := r.maxProfileSamples()
	// Keep the raw query series. DownsampleSamples drops points, so surge
	// filters that series before BuildProfile.
	rawCPUSamples := cpuSamples
	rawMemSamples := memSamples
	cpuSamples = rsmetrics.DownsampleSamples(rawCPUSamples, maxSamples)
	memSamples = rsmetrics.DownsampleSamples(rawMemSamples, maxSamples)

	cpuProfile := rsmetrics.BuildProfile(cpuSamples)
	memProfile := rsmetrics.BuildProfile(memSamples)

	if len(cpuSamples) > 0 && cpuProfile.DataPoints == 0 {
		operatormetrics.NanInfSamplesTotal.WithLabelValues(
			policy.Namespace, policy.Name, containerName, "cpu").Inc()
		logger.V(1).Info("All CPU samples are NaN/Inf, data quality issue",
			"container", containerName, "rawSamples", len(cpuSamples))
	}
	if len(memSamples) > 0 && memProfile.DataPoints == 0 {
		operatormetrics.NanInfSamplesTotal.WithLabelValues(
			policy.Namespace, policy.Name, containerName, "memory").Inc()
		logger.V(1).Info("All memory samples are NaN/Inf, data quality issue",
			"container", containerName, "rawSamples", len(memSamples))
	}

	// memoryFromCpuRatio replaces the memory signal. Using gauges while
	// CPU rate() is empty publishes a usage rec, flips Ready to Monitoring,
	// and stretches requeue to cooldown+jitter (#819). Evaluate before the
	// both-insufficient return so memory points cannot inflate progress
	// (e.g. mem=40 cpu=10 min=48 must report 10, not 40). Progress counts
	// CPU only so Ready does not claim 200/48 while still waiting for rate().
	if memoryFromCPURatioSet(policy) && cpuProfile.DataPoints < int(minimumDataPoints) {
		logger.Info("memoryFromCpuRatio waiting for CPU samples",
			"container", containerName,
			"cpuPoints", cpuProfile.DataPoints,
			"minimum", minimumDataPoints)
		if planRec, published := r.oomBumpFallbackRec(ctx, in); published {
			planRec = r.finishOOMBumpFallback(in, planRec)
			planRec.DataPoints = safeInt32(cpuProfile.DataPoints)
			return planRec, true, false, cpuProfile.DataPoints
		}
		return rec, false, false, cpuProfile.DataPoints
	}

	if pts := cpuProfile.DataPoints; pts > dataPoints {
		dataPoints = pts
	}
	if pts := memProfile.DataPoints; pts > dataPoints {
		dataPoints = pts
	}

	if cpuProfile.DataPoints < int(minimumDataPoints) && memProfile.DataPoints < int(minimumDataPoints) {
		logger.Info("Insufficient data points",
			"container", containerName,
			"cpuPoints", cpuProfile.DataPoints,
			"memPoints", memProfile.DataPoints,
			"minimum", minimumDataPoints)
		if planRec, published := r.oomBumpFallbackRec(ctx, in); published {
			planRec = r.finishOOMBumpFallback(in, planRec)
			planRec.DataPoints = safeInt32(dataPoints)
			return planRec, true, false, dataPoints
		}
		return rec, false, false, dataPoints
	}

	if len(cpuSamples) > 0 && cpuProfile.DataPoints == 0 {
		logger.V(1).Info("All CPU samples were NaN/Inf, using current CPU request",
			"container", containerName,
			"sampleCount", len(cpuSamples))
	}
	if len(memSamples) > 0 && memProfile.DataPoints == 0 {
		logger.V(1).Info("All memory samples were NaN/Inf, using current memory request",
			"container", containerName,
			"sampleCount", len(memSamples))
	}

	rec = newContainerRecommendation(container,
		safeInt32(cpuProfile.DataPoints+memProfile.DataPoints),
		(cpuProfile.Confidence+memProfile.Confidence)/2.0, now)

	explanation := &attunev1alpha1.ContainerRecommendationExplanation{}
	cpuAllowDecrease, memAllowDecrease := containerDecreaseAllowed(policy, containerName)

	cpuApplied := false
	if cpuProfile.DataPoints >= int(minimumDataPoints) {
		cpuInput := cpuProfile
		cpuEng := cpuEngine
		cpuSurge := applySurge(policy.Spec.CPU.Surge, cpuProfile, rawCPUSamples, now, r.getQueryStep(policy), cpuEngine.Percentile())
		if cpuSurge.fired {
			cpuInput = cpuSurge.profile
			cpuEng = cpuEngine.ForSurge(cpuSurge.percentile)
		}
		cpuHold := decreaseHold(rec.Current.CPURequest, pods, containerName, corev1.ResourceCPU)
		cpuRec, cpuExplain, _ := cpuEng.RecommendWithExplanation(cpuInput, cpuHold)
		cpuRec = r.enforceAllowDecrease(cpuAllowDecrease, cpuRec, cpuHold, &cpuExplain, policy, containerName, "CPU")
		if cpuSurge.fired {
			cpuExplain.FinalAdjustment = appendNote(cpuExplain.FinalAdjustment, surgeNote)
		}
		rec.Recommended.CPURequest = cpuRec
		explanation.CPU = toAPIRecommendationExplanation(cpuExplain)
		cpuApplied = true
	}

	memApplied := false
	if memoryFromCPURatioSet(policy) && explanation.CPU != nil {
		ratio := parseFloat64Ratio(*policy.Spec.Memory.MemoryFromCPURatio)
		allowDecrease := memAllowDecrease
		memHold := decreaseHold(rec.Current.MemoryRequest, pods, containerName, corev1.ResourceMemory)
		memRec, memExplain, applied := deriveMemoryFromCPU(
			rec.Recommended.CPURequest, ratio, memEngine, minimumDataPoints, memHold, allowDecrease)
		if applied {
			rec.Recommended.MemoryRequest = memRec
			memExplain.FinalAdjustment = appendNote(memExplain.FinalAdjustment,
				derivedFromCPURatioNote(*policy.Spec.Memory.MemoryFromCPURatio))
			explanation.Memory = toAPIRecommendationExplanation(memExplain)
			memApplied = true
		}
	} else if !memoryFromCPURatioSet(policy) && memProfile.DataPoints >= int(minimumDataPoints) {
		memInput := memProfile
		memEng := memEngine
		memSurge := applySurge(policy.Spec.Memory.Surge, memProfile, rawMemSamples, now, r.getQueryStep(policy), memEngine.Percentile())
		if memSurge.fired {
			memInput = memSurge.profile
			memEng = memEngine.ForSurge(memSurge.percentile)
		}
		memHold := decreaseHold(rec.Current.MemoryRequest, pods, containerName, corev1.ResourceMemory)
		memRec, memExplain, _ := memEng.RecommendWithExplanation(memInput, memHold)
		memRec = r.enforceAllowDecrease(memAllowDecrease, memRec, memHold, &memExplain, policy, containerName, "memory")
		if memSurge.fired {
			memExplain.FinalAdjustment = appendNote(memExplain.FinalAdjustment, surgeNote)
		}
		rec.Recommended.MemoryRequest = memRec
		explanation.Memory = toAPIRecommendationExplanation(memExplain)
		memApplied = true
	}

	percentileBytes := int64(0)
	percentileOK := memApplied && rec.Recommended.MemoryRequest.Value() > 0
	if percentileOK {
		percentileBytes = rec.Recommended.MemoryRequest.Value()
	}
	memPlan := r.planContainerOOMBump(ctx, policy, workload, containerName, false, percentileBytes, percentileOK, pods, now)
	if applyOOMBumpToRecommendation(&rec, explanation, memPlan) {
		// OOM publish runs after the estimator decrease gate and can lower
		// the request. Run the gate again before memChanged and limit scaling.
		r.suppressOOMDecrease(policy, containerName, &rec, explanation, pods, now)
		memApplied = true
	}

	if !cpuApplied || !memApplied {
		prior := priorContainerRecommendation(policy, workloadKindName(workload), workload.GetName(), containerName)
		cpuPrior := prior
		// The filter removed the CPU points. Holding the prior target would
		// put that pre-filter CPU back. Keep the live request instead.
		if in.startupExcluded && !cpuApplied {
			cpuPrior = nil
		}
		if !cpuApplied && !holdMissingResourceRequest(&rec, corev1.ResourceCPU, pods, cpuPrior) {
			partialUnfilled = true
		}
		if !memApplied && !holdMissingResourceRequest(&rec, corev1.ResourceMemory, pods, prior) {
			partialUnfilled = true
		}
	}
	recordQuerySettings(policy, containerName, explanation)
	if in.startupExcluded || in.startupExcludeSkipped {
		if explanation.CPU != nil {
			explanation.CPU.FinalAdjustment = appendStartupExcludeNotes(explanation.CPU.FinalAdjustment, in.startupExcluded, in.startupExcludeSkipped)
		}
		if explanation.Memory != nil {
			explanation.Memory.FinalAdjustment = appendStartupExcludeNotes(explanation.Memory.FinalAdjustment, in.startupExcluded, in.startupExcludeSkipped)
		}
	}
	if explanation.CPU != nil || explanation.Memory != nil {
		rec.Explanation = explanation
	}

	cpuChanged := !rec.Recommended.CPURequest.Equal(rec.Current.CPURequest)
	memChanged := !rec.Recommended.MemoryRequest.Equal(rec.Current.MemoryRequest)
	cpuChangeFilter, memChangeFilter := "", ""
	if explanation.CPU != nil {
		cpuChangeFilter = explanation.CPU.ChangeFilterApplied
	}
	if explanation.Memory != nil {
		memChangeFilter = explanation.Memory.ChangeFilterApplied
	}
	logger.V(1).Info("Computed recommendation",
		"container", containerName,
		"cpuCurrent", &rec.Current.CPURequest,
		"cpuRecommended", &rec.Recommended.CPURequest,
		"cpuChanged", cpuChanged,
		"cpuChangeFilter", cpuChangeFilter,
		"memCurrent", &rec.Current.MemoryRequest,
		"memRecommended", &rec.Recommended.MemoryRequest,
		"memChanged", memChanged,
		"memChangeFilter", memChangeFilter,
		"confidence", rec.Confidence)

	if explanation.CPU != nil {
		logger.V(2).Info("CPU recommendation chain",
			"container", containerName,
			"rawPercentile", &explanation.CPU.RawPercentile,
			"afterOverhead", &explanation.CPU.AfterOverhead,
			"burstFactor", explanation.CPU.BurstFactor,
			"afterConfidence", &explanation.CPU.AfterConfidence,
			"boundsApplied", explanation.CPU.BoundsApplied,
			"changeFilter", explanation.CPU.ChangeFilterApplied,
			"final", &explanation.CPU.Final)
	}
	if explanation.Memory != nil {
		logger.V(2).Info("Memory recommendation chain",
			"container", containerName,
			"rawPercentile", &explanation.Memory.RawPercentile,
			"afterOverhead", &explanation.Memory.AfterOverhead,
			"burstFactor", explanation.Memory.BurstFactor,
			"afterConfidence", &explanation.Memory.AfterConfidence,
			"boundsApplied", explanation.Memory.BoundsApplied,
			"changeFilter", explanation.Memory.ChangeFilterApplied,
			"final", &explanation.Memory.Final)
	}

	scaleControlledLimits(policy, &rec, rec.Current.CPURequest, rec.Current.CPULimit, rec.Current.MemoryRequest, rec.Current.MemoryLimit)

	setRecommendationGauges(policy.Namespace, workload.GetName(), containerName, &rec)
	if rec.Explanation != nil {
		if rec.Explanation.CPU != nil {
			operatormetrics.BurstFactor.WithLabelValues(policy.Namespace, workload.GetName(), containerName, "cpu").Set(rec.Explanation.CPU.BurstFactor)
		}
		if rec.Explanation.Memory != nil {
			operatormetrics.BurstFactor.WithLabelValues(policy.Namespace, workload.GetName(), containerName, "memory").Set(rec.Explanation.Memory.BurstFactor)
		}
	}

	return rec, true, partialUnfilled, dataPoints
}

// reuseStaleRecommendation copies a prior status rec so an empty Prometheus
// query does not wipe the last known sizing. LastDataTime stays the last
// non-empty sample. Callers must treat the copy as stale. Reuse is refused
// when Kind does not match (including an empty prior Kind), LastDataTime
// is missing, or the last sample is older than freshness.
func reuseStaleRecommendation(policy *attunev1alpha1.AttunePolicy, kind, workload string, now time.Time, freshness time.Duration) *attunev1alpha1.WorkloadRecommendation {
	if policy == nil || workload == "" {
		return nil
	}
	for i := range policy.Status.Recommendations {
		prior := &policy.Status.Recommendations[i]
		if prior.Workload != workload || len(prior.Containers) == 0 {
			continue
		}
		if kind != "" && prior.Kind != kind {
			continue
		}
		if prior.LastDataTime == nil || now.Sub(prior.LastDataTime.Time) > freshness {
			continue
		}
		rec := prior.DeepCopy()
		rec.Stale = true
		return rec
	}
	return nil
}

// holdMissingResourceRequest copies live (max request across pods) or last
// successful Recommended into Current and Recommended for a resource that
// had no usable series. When both exist, the larger request wins so a
// last rec is not overwritten by pods still at the template. A zero live
// limit is applied too; leaving the template limit would clamp the hold.
// Returns false when no hold value exists.
func holdMissingResourceRequest(
	rec *attunev1alpha1.ContainerRecommendation,
	res corev1.ResourceName,
	pods []corev1.Pod,
	prior *attunev1alpha1.ContainerRecommendation,
) bool {
	if rec == nil {
		return false
	}
	if res != corev1.ResourceCPU && res != corev1.ResourceMemory {
		return false
	}
	liveReq, liveLim, liveOK := liveResourceHold(pods, rec.Name, res)
	priorReq, priorLim, priorOK := priorResourceHold(prior, res)
	if !liveOK && !priorOK {
		return false
	}

	req, lim := liveReq, liveLim
	// Prefer last rec when it is larger than live, or when live is still
	// the template Current (in-place resize not applied yet). A prior
	// that was inflated by a startup-boost hold must not ratchet forever.
	if priorOK {
		templateReq := requestFromResourceValues(rec.Current, res)
		preferPrior := !liveOK || liveReq.Equal(templateReq)
		if liveOK && priorReq.Cmp(liveReq) > 0 && !anyStartupBoostAnnotation(pods) {
			preferPrior = true
		}
		if preferPrior {
			req, lim = priorReq, priorLim
		}
	}

	switch res {
	case corev1.ResourceCPU:
		rec.Current.CPURequest = req.DeepCopy()
		rec.Recommended.CPURequest = req.DeepCopy()
		rec.Current.CPULimit = lim.DeepCopy()
		rec.Recommended.CPULimit = lim.DeepCopy()
	case corev1.ResourceMemory:
		rec.Current.MemoryRequest = req.DeepCopy()
		rec.Recommended.MemoryRequest = req.DeepCopy()
		rec.Current.MemoryLimit = lim.DeepCopy()
		rec.Recommended.MemoryLimit = lim.DeepCopy()
	}
	return true
}

func requestFromResourceValues(v attunev1alpha1.ResourceValues, res corev1.ResourceName) k8sresource.Quantity {
	switch res {
	case corev1.ResourceCPU:
		return v.CPURequest
	case corev1.ResourceMemory:
		return v.MemoryRequest
	default:
		return k8sresource.Quantity{}
	}
}

func liveResourceHold(pods []corev1.Pod, container string, res corev1.ResourceName) (req, lim k8sresource.Quantity, ok bool) {
	for i := range pods {
		if pods[i].Annotations != nil && pods[i].Annotations[annotationStartupBoostAt] != "" {
			continue
		}
		c := findContainerByName(&pods[i], container)
		if c == nil {
			continue
		}
		q, has := c.Resources.Requests[res]
		if !has || q.IsZero() {
			continue
		}
		if !ok || q.Cmp(req) > 0 {
			req = q.DeepCopy()
			if l, hasLim := c.Resources.Limits[res]; hasLim && !l.IsZero() {
				lim = l.DeepCopy()
			} else {
				lim = k8sresource.Quantity{}
			}
			ok = true
		}
	}
	return req, lim, ok
}

func anyStartupBoostAnnotation(pods []corev1.Pod) bool {
	for i := range pods {
		if pods[i].Annotations != nil && pods[i].Annotations[annotationStartupBoostAt] != "" {
			return true
		}
	}
	return false
}

func priorResourceHold(prior *attunev1alpha1.ContainerRecommendation, res corev1.ResourceName) (req, lim k8sresource.Quantity, ok bool) {
	if prior == nil {
		return req, lim, false
	}
	switch res {
	case corev1.ResourceCPU:
		req = prior.Recommended.CPURequest
		lim = prior.Recommended.CPULimit
		if req.IsZero() {
			req = prior.Current.CPURequest
			lim = prior.Current.CPULimit
		}
	case corev1.ResourceMemory:
		req = prior.Recommended.MemoryRequest
		lim = prior.Recommended.MemoryLimit
		if req.IsZero() {
			req = prior.Current.MemoryRequest
			lim = prior.Current.MemoryLimit
		}
	}
	return req, lim, !req.IsZero()
}

func priorContainerRecommendation(policy *attunev1alpha1.AttunePolicy, kind, workload, container string) *attunev1alpha1.ContainerRecommendation {
	if policy == nil || workload == "" || container == "" {
		return nil
	}
	for i := range policy.Status.Recommendations {
		prior := &policy.Status.Recommendations[i]
		if prior.Workload != workload {
			continue
		}
		if kind != "" && prior.Kind != kind {
			continue
		}
		for j := range prior.Containers {
			if prior.Containers[j].Name == container {
				return &prior.Containers[j]
			}
		}
	}
	return nil
}

// latestFiniteSampleTime is the newest timestamp among finite samples.
// NaN/Inf points are ignored so LastDataTime tracks usable Prometheus data.
func latestFiniteSampleTime(groups ...map[string][]rsmetrics.Sample) time.Time {
	var latest time.Time
	for _, group := range groups {
		for _, samples := range group {
			for _, sample := range samples {
				if math.IsNaN(sample.Value) || math.IsInf(sample.Value, 0) {
					continue
				}
				if sample.Timestamp.After(latest) {
					latest = sample.Timestamp
				}
			}
		}
	}
	return latest
}

// maxProfileSamples returns the sample cap for BuildProfile input.
func (r *AttunePolicyReconciler) maxProfileSamples() int {
	if r.MaxProfileSamples < 0 {
		return 0 // unlimited
	}
	if r.MaxProfileSamples > 0 {
		return r.MaxProfileSamples
	}
	return rsmetrics.DefaultMaxProfileSamples
}

// prometheusAuthContext is captured from the unmerged policy so operator
// credentials are not attached to a tenant-chosen Prometheus address.
type prometheusAuthContext struct {
	policySetAddress    bool
	policySetBearer     bool
	namespaceSetAddress bool
	addressDiscovered   bool
}

// datadogAuthContext is captured from the unmerged policy so an operator
// Datadog API key is not sent for a policy or namespace-defaults block.
type datadogAuthContext struct {
	policySetDatadog    bool
	namespaceSetDatadog bool
}

func datadogAuthFromUnmerged(policy *attunev1alpha1.AttunePolicy) datadogAuthContext {
	if policy == nil {
		return datadogAuthContext{}
	}
	return datadogAuthContext{policySetDatadog: policy.Spec.MetricsSource.Datadog != nil}
}

func prometheusAuthFromUnmerged(policy *attunev1alpha1.AttunePolicy) prometheusAuthContext {
	if policy == nil {
		return prometheusAuthContext{}
	}
	p := policy.Spec.MetricsSource.Prometheus
	if p == nil {
		return prometheusAuthContext{}
	}
	return prometheusAuthContext{
		policySetAddress: p.Address != "",
		policySetBearer:  p.BearerTokenSecret != nil,
	}
}

func headersHaveAuthorization(headers map[string]string) bool {
	for k := range headers {
		if strings.EqualFold(k, "Authorization") {
			return true
		}
	}
	return false
}

// buildCollectorOptions constructs CollectorOptions from the given PrometheusConfig,
// including headers, query parameters, TLS settings, and Secret-backed bearer token resolution.
func (r *AttunePolicyReconciler) buildCollectorOptions(ctx context.Context, namespace string, config *attunev1alpha1.PrometheusConfig, auth prometheusAuthContext) (*rsmetrics.CollectorOptions, error) {
	if err := validation.PrometheusQueryParameters(config.QueryParameters); err != nil {
		return nil, err
	}
	// MaxSeries: 0 on flag = collector default; negative = unlimited.
	needOpts := config.Headers != nil || config.QueryParameters != nil || config.BearerTokenSecret != nil ||
		config.SigV4 != nil ||
		(config.TLS != nil && config.TLS.InsecureSkipVerify) || r.MaxPrometheusSeries != 0 ||
		r.prometheusOperatorAuthConfigured()
	if !needOpts {
		return nil, nil
	}

	opts := &rsmetrics.CollectorOptions{
		Headers:         config.Headers,
		QueryParameters: config.QueryParameters,
		MaxSeries:       r.MaxPrometheusSeries,
	}
	if config.TLS != nil {
		opts.InsecureSkipVerify = config.TLS.InsecureSkipVerify
	}
	if config.SigV4 != nil {
		opts.SigV4 = &rsmetrics.SigV4Options{
			Region:  config.SigV4.Region,
			RoleARN: config.SigV4.RoleARN,
		}
		if strings.TrimSpace(config.SigV4.RoleARN) != "" {
			opts.SigV4.ExternalID = rsmetrics.ExternalIDForNamespace(namespace)
		}
		return opts, nil
	}
	token, operatorAuth, err := r.resolvePrometheusBearerToken(ctx, namespace, config, auth)
	if err != nil {
		return nil, err
	}
	opts.BearerToken = token
	opts.OperatorAuth = operatorAuth
	return opts, nil
}

func (r *AttunePolicyReconciler) prometheusOperatorAuthConfigured() bool {
	return r.PrometheusBearerTokenSecretName != "" || r.PrometheusUseServiceAccountToken
}

func (r *AttunePolicyReconciler) allowOperatorPrometheusAuth(auth prometheusAuthContext, config *attunev1alpha1.PrometheusConfig) bool {
	if auth.policySetAddress || auth.namespaceSetAddress || auth.addressDiscovered {
		return false
	}
	if config != nil && headersHaveAuthorization(config.Headers) {
		return false
	}
	return r.prometheusOperatorAuthConfigured()
}

// resolvePrometheusBearerToken prefers a policy-namespace Secret, then an
// operator-namespace Secret, then the manager or query ServiceAccount token.
func (r *AttunePolicyReconciler) resolvePrometheusBearerToken(ctx context.Context, namespace string, config *attunev1alpha1.PrometheusConfig, auth prometheusAuthContext) (string, bool, error) {
	allowOperator := r.allowOperatorPrometheusAuth(auth, config)
	if config.BearerTokenSecret != nil {
		secretName := config.BearerTokenSecret.Name
		secretKey := config.BearerTokenSecret.Key
		token, err := r.readSecretKey(ctx, namespace, secretName, secretKey)
		if err == nil {
			return token, false, nil
		}
		inheritedMiss := !auth.policySetBearer && apierrors.IsNotFound(err)
		if inheritedMiss && allowOperator {
			log.FromContext(ctx).V(1).Info("inherited AttuneDefaults bearerTokenSecret not found in the policy namespace; using operator Prometheus auth",
				"secret", namespace+"/"+secretName)
		} else {
			return "", false, fmt.Errorf("cannot read bearer token secret %s/%s: %w", secretName, secretKey, err)
		}
	}
	if !allowOperator {
		return "", false, nil
	}
	if r.PrometheusBearerTokenSecretName != "" {
		key := r.PrometheusBearerTokenSecretKey
		if key == "" {
			key = "token"
		}
		ns, err := r.requireOperatorNamespace()
		if err != nil {
			return "", false, err
		}
		token, err := r.readSecretKey(ctx, ns, r.PrometheusBearerTokenSecretName, key)
		if err != nil {
			return "", false, fmt.Errorf("cannot read operator bearer token secret %s/%s: %w", r.PrometheusBearerTokenSecretName, key, err)
		}
		if strings.TrimSpace(token) == "" {
			return "", false, fmt.Errorf("operator bearer token secret %s/%s is empty", r.PrometheusBearerTokenSecretName, key)
		}
		return token, true, nil
	}
	if r.PrometheusUseServiceAccountToken {
		token, err := r.readServiceAccountToken(ctx)
		if err != nil {
			return "", false, err
		}
		return token, token != "", nil
	}
	return "", false, nil
}

func (r *AttunePolicyReconciler) requireOperatorNamespace() (string, error) {
	if r.OperatorNamespace != "" {
		return r.OperatorNamespace, nil
	}
	if ns := os.Getenv("POD_NAMESPACE"); ns != "" {
		return ns, nil
	}
	return "", fmt.Errorf("operator namespace unknown: set POD_NAMESPACE")
}

func (r *AttunePolicyReconciler) readServiceAccountToken(ctx context.Context) (string, error) {
	if r.PrometheusQueryServiceAccount != "" {
		return r.requestQueryServiceAccountToken(ctx)
	}
	if r.readServiceAccountTokenFn != nil {
		return r.readServiceAccountTokenFn()
	}
	path := prometheusSATokenPath
	data, err := os.ReadFile(path) //nolint:gosec // G304: path is the projected SA file or a test override of prometheusSATokenPath
	if err != nil {
		return "", fmt.Errorf("reading service account token %s: %w", path, err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("service account token file %s is empty", path)
	}
	return token, nil
}

func (r *AttunePolicyReconciler) requestQueryServiceAccountToken(ctx context.Context) (string, error) {
	if r.Clientset == nil {
		return "", fmt.Errorf("query ServiceAccount token: kubernetes clientset is not configured")
	}
	ns, err := r.requireOperatorNamespace()
	if err != nil {
		return "", err
	}
	const ttl = 3600 * time.Second
	now := r.now()
	r.queryTokenMu.Lock()
	defer r.queryTokenMu.Unlock()
	if r.queryToken != "" && now.Add(5*time.Minute).Before(r.queryTokenExpiry) {
		return r.queryToken, nil
	}
	exp := int64(ttl / time.Second)
	tr, err := r.Clientset.CoreV1().ServiceAccounts(ns).CreateToken(ctx, r.PrometheusQueryServiceAccount, &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: &exp},
	}, metav1.CreateOptions{})
	if err != nil {
		// The five-minute skew refreshes early. An API blip in that window
		// must not drop a token that has not reached ExpirationTimestamp.
		if r.queryToken != "" && now.Before(r.queryTokenExpiry) {
			log.FromContext(ctx).V(1).Info("query ServiceAccount token refresh failed; using the cached token until it expires",
				"serviceAccount", ns+"/"+r.PrometheusQueryServiceAccount, "error", err.Error())
			return r.queryToken, nil
		}
		return "", fmt.Errorf("requesting token for query ServiceAccount %s/%s: %w", ns, r.PrometheusQueryServiceAccount, err)
	}
	token := strings.TrimSpace(tr.Status.Token)
	if token == "" {
		return "", fmt.Errorf("query ServiceAccount %s/%s returned an empty token", ns, r.PrometheusQueryServiceAccount)
	}
	r.queryToken = token
	if !tr.Status.ExpirationTimestamp.IsZero() {
		r.queryTokenExpiry = tr.Status.ExpirationTimestamp.Time
	} else {
		r.queryTokenExpiry = now.Add(ttl)
	}
	return token, nil
}

// resolveMetricsCollector creates the appropriate MetricsCollector and
// QueryBuilder based on which metricsSource field is configured. Falls back
// to Prometheus when no explicit source is set.
func (r *AttunePolicyReconciler) resolveMetricsCollector(ctx context.Context, policy *attunev1alpha1.AttunePolicy, defaults *attunev1alpha1.AttuneDefaults, auth prometheusAuthContext, ddAuth datadogAuthContext) (rsmetrics.MetricsCollector, rsmetrics.QueryBuilder, error) {
	ms := policy.Spec.MetricsSource

	switch {
	case ms.VPA != nil:
		// VPA source: recommendations come from the VPA object, not a metrics backend.
		// Return nil collector/queryBuilder; processWorkloads handles the VPA path.
		return nil, nil, nil
	case ms.Datadog != nil:
		return r.resolveDatadogCollector(ctx, policy, ddAuth)
	case ms.CloudWatch != nil:
		return r.resolveCloudWatchCollector(ctx, policy)
	default:
		// Prometheus (existing path, including auto-discovery and defaults).
		promConfig, discovered, err := r.resolvePrometheusConfig(ctx, policy, defaults)
		if err != nil {
			return nil, nil, err
		}
		auth.addressDiscovered = discovered
		opts, err := r.buildCollectorOptions(ctx, policy.Namespace, promConfig, auth)
		if err != nil {
			return nil, nil, err
		}
		collector, err := r.getOrCreateCollector(promConfig, opts)
		if err != nil {
			return nil, nil, err
		}
		return collector, r.promQLBuilder(policy), nil
	}
}

// resolvePodAggregation maps the policy field to the PromQL reduction used
// by QueryBuilder. Empty and unknown values follow applyPodAggregation (Max).
func resolvePodAggregation(policy *attunev1alpha1.AttunePolicy) rsmetrics.PodAggregationMode {
	switch policy.Spec.MetricsSource.PodAggregation {
	case "Avg":
		return rsmetrics.PodAggregationAvg
	case "None":
		return rsmetrics.PodAggregationNone
	default:
		return rsmetrics.PodAggregationMax
	}
}

func podAggregationNote(policy *attunev1alpha1.AttunePolicy) string {
	return "podAggregation=" + string(resolvePodAggregation(policy))
}

func burstSensitivityNote(raw *string) string {
	bs := recommendation.DefaultBurstSensitivity
	if raw != nil {
		bs = parseFloat64NonNeg(*raw, recommendation.DefaultBurstSensitivity)
	}
	return fmt.Sprintf("burstSensitivity=%g", bs)
}

// recordQuerySettings stamps the PromQL aggregation and the burst
// sensitivity that buildRecommendationEngines passed into the estimator.
func recordQuerySettings(policy *attunev1alpha1.AttunePolicy, containerName string, explanation *attunev1alpha1.ContainerRecommendationExplanation) {
	if explanation == nil {
		return
	}
	cpuCfg, memCfg := attunev1alpha1.EffectiveContainerResources(policy, containerName)
	agg := podAggregationNote(policy)
	if explanation.CPU != nil {
		explanation.CPU.FinalAdjustment = appendNote(explanation.CPU.FinalAdjustment, agg)
		explanation.CPU.FinalAdjustment = appendNote(explanation.CPU.FinalAdjustment, burstSensitivityNote(cpuCfg.BurstSensitivity))
	}
	if explanation.Memory != nil {
		explanation.Memory.FinalAdjustment = appendNote(explanation.Memory.FinalAdjustment, agg)
		explanation.Memory.FinalAdjustment = appendNote(explanation.Memory.FinalAdjustment, burstSensitivityNote(memCfg.BurstSensitivity))
	}
}

// promQLBuilder constructs a PromQLQueryBuilder from policy metricsSource settings.
func (r *AttunePolicyReconciler) promQLBuilder(policy *attunev1alpha1.AttunePolicy) *rsmetrics.PromQLQueryBuilder {
	return &rsmetrics.PromQLQueryBuilder{
		Aggregation:  resolvePodAggregation(policy),
		CPUMetric:    policy.Spec.MetricsSource.CPURecordingMetric,
		MemoryMetric: policy.Spec.MetricsSource.MemoryRecordingMetric,
	}
}

// resolveDatadogCollector creates a DatadogCollector from the policy's
// Datadog config. A cluster-chosen block with --datadog-api-key-secret
// reads that operator-namespace Secret. Policy and AttuneNamespaceDefaults
// blocks keep reading apiKeySecretRef in the policy namespace.
func (r *AttunePolicyReconciler) resolveDatadogCollector(ctx context.Context, policy *attunev1alpha1.AttunePolicy, auth datadogAuthContext) (rsmetrics.MetricsCollector, rsmetrics.QueryBuilder, error) {
	dd := policy.Spec.MetricsSource.Datadog

	site := dd.Site
	if site == "" {
		site = "datadoghq.com"
	}
	if err := validation.DatadogSite(site); err != nil {
		return nil, nil, fmt.Errorf("datadog site: %w", err)
	}

	apiKey, appKey, err := r.resolveDatadogAPIKey(ctx, policy, auth)
	if err != nil {
		return nil, nil, err
	}

	// Cache keyed by site + API key + app key (non-crypto identifiers) so
	// adding or rotating app-key creates a new collector. Full TTL eviction,
	// capacity bound, and race-safe LoadOrStore.
	cacheKey := fmt.Sprintf("datadog:%s|%s|%s", site, secretForCacheKey(apiKey), secretForCacheKey(appKey))
	collector, err := r.getOrCreateCollectorByKey(cacheKey, "datadog:"+site, func() (rsmetrics.MetricsCollector, error) {
		inner, innerErr := rsmetrics.NewDatadogCollector(site, apiKey, appKey, log.FromContext(ctx).WithName("datadog"))
		if innerErr != nil {
			return nil, innerErr
		}
		// Datadog: 300 requests/hour => ~0.08 QPS; burst of 3 for concurrent queries.
		return rsmetrics.NewRateLimitedCollector(inner, 0.08, 3), nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("creating Datadog collector: %w", err)
	}
	return collector, &rsmetrics.DatadogQueryBuilder{}, nil
}

func (r *AttunePolicyReconciler) datadogOperatorSecretConfigured() bool {
	return r.DatadogAPIKeySecretName != ""
}

// resolveDatadogAPIKey reads the API key and optional app-key. Operator
// credentials apply only when cluster AttuneDefaults chose Datadog.
func (r *AttunePolicyReconciler) resolveDatadogAPIKey(ctx context.Context, policy *attunev1alpha1.AttunePolicy, auth datadogAuthContext) (string, string, error) {
	dd := policy.Spec.MetricsSource.Datadog
	if r.datadogOperatorSecretConfigured() && !auth.policySetDatadog && !auth.namespaceSetDatadog {
		ns, err := r.requireOperatorNamespace()
		if err != nil {
			return "", "", fmt.Errorf("cannot read Datadog API key: %w", err)
		}
		key := r.DatadogAPIKeySecretKey
		if key == "" {
			key = "api-key"
		}
		return r.readDatadogSecretKeys(ctx, ns, r.DatadogAPIKeySecretName, key)
	}
	if dd.APIKeySecretRef == nil || dd.APIKeySecretRef.Name == "" || dd.APIKeySecretRef.Key == "" {
		return "", "", fmt.Errorf("cannot read Datadog API key: apiKeySecretRef name and key are required")
	}
	return r.readDatadogSecretKeys(ctx, policy.Namespace, dd.APIKeySecretRef.Name, dd.APIKeySecretRef.Key)
}

func (r *AttunePolicyReconciler) readDatadogSecretKeys(ctx context.Context, namespace, name, apiKeyKey string) (string, string, error) {
	var secret corev1.Secret
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &secret); err != nil {
		return "", "", fmt.Errorf("cannot read Datadog API key: %w", fmt.Errorf("reading secret %s/%s: %w", namespace, name, err))
	}
	apiKeyData, ok := secret.Data[apiKeyKey]
	if !ok {
		return "", "", fmt.Errorf("cannot read Datadog API key: %w", fmt.Errorf("key %q not found in secret %s/%s", apiKeyKey, namespace, name))
	}
	apiKey := strings.TrimSpace(string(apiKeyData))
	if apiKey == "" {
		return "", "", fmt.Errorf("cannot read Datadog API key: %w", fmt.Errorf("key %q in secret %s/%s is empty", apiKeyKey, namespace, name))
	}
	var appKey string
	if appKeyData, ok := secret.Data["app-key"]; ok {
		// A whitespace-only app key is absent, not an error.
		appKey = strings.TrimSpace(string(appKeyData))
	}
	return apiKey, appKey, nil
}

// resolveCloudWatchCollector creates a CloudWatchCollector from the policy's
// CloudWatch config, using the default AWS credential chain.
func (r *AttunePolicyReconciler) resolveCloudWatchCollector(ctx context.Context, policy *attunev1alpha1.AttunePolicy) (rsmetrics.MetricsCollector, rsmetrics.QueryBuilder, error) {
	cw := policy.Spec.MetricsSource.CloudWatch

	// Cache the collector keyed by region + cluster + role, with full
	// TTL eviction, capacity bound, and race-safe LoadOrStore.
	externalID := ""
	if strings.TrimSpace(cw.RoleARN) != "" {
		externalID = rsmetrics.ExternalIDForNamespace(policy.Namespace)
	}
	cacheKey := fmt.Sprintf("cloudwatch:%s|%s|%s", cw.Region, cw.ClusterName, cw.RoleARN)
	if externalID != "" {
		cacheKey += "|ext:" + externalID
	}
	collector, err := r.getOrCreateCollectorByKey(cacheKey, "cloudwatch:"+cw.Region, func() (rsmetrics.MetricsCollector, error) {
		inner, innerErr := rsmetrics.NewCloudWatchCollector(ctx, cw.Region, cw.ClusterName, cw.RoleARN, externalID, log.FromContext(ctx).WithName("cloudwatch"))
		if innerErr != nil {
			return nil, innerErr
		}
		// CloudWatch: 50 TPS quota; use 5 QPS with burst of 10 to stay safe.
		return rsmetrics.NewRateLimitedCollector(inner, 5, 10), nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("creating CloudWatch collector: %w", err)
	}
	return collector, cloudWatchQueryBuilder(cw), nil
}

// cloudWatchQueryBuilder copies cluster name and cpuUnit onto the query
// builder. cpuUnit is not part of the collector cache key.
func cloudWatchQueryBuilder(cw *attunev1alpha1.CloudWatchConfig) *rsmetrics.CloudWatchQueryBuilder {
	if cw == nil {
		return &rsmetrics.CloudWatchQueryBuilder{}
	}
	return &rsmetrics.CloudWatchQueryBuilder{
		ClusterName: cw.ClusterName,
		CPUUnit:     cw.CPUUnit,
	}
}

// resolvePrometheusAddress returns the Prometheus address from the policy spec,
// falling back to the cluster-scoped AttuneDefaults if not set.
func (r *AttunePolicyReconciler) resolvePrometheusConfig(ctx context.Context, policy *attunev1alpha1.AttunePolicy, defaults *attunev1alpha1.AttuneDefaults) (*attunev1alpha1.PrometheusConfig, bool, error) {
	// Check policy-level config first.
	if policy.Spec.MetricsSource.Prometheus != nil &&
		policy.Spec.MetricsSource.Prometheus.Address != "" {
		config := policy.Spec.MetricsSource.Prometheus.DeepCopy()
		if err := validation.PrometheusAddress(config.Address); err != nil {
			return nil, false, fmt.Errorf("SSRF blocked: %w", err)
		}
		return config, false, nil
	}

	// Fall back to AttuneDefaults.
	if defaults != nil &&
		defaults.Spec.MetricsSource != nil &&
		defaults.Spec.MetricsSource.Prometheus != nil &&
		defaults.Spec.MetricsSource.Prometheus.Address != "" {
		config := defaults.Spec.MetricsSource.Prometheus.DeepCopy()
		if err := validation.PrometheusAddress(config.Address); err != nil {
			return nil, false, fmt.Errorf("SSRF blocked: %w", err)
		}
		return config, false, nil
	}

	// Fall back to auto-discovery: look for Prometheus Operator's Prometheus CRD.
	if discovered := r.discoverPrometheus(ctx); discovered != "" {
		if err := validation.PrometheusAddress(discovered); err != nil {
			log.FromContext(ctx).Error(err, "Auto-discovered Prometheus address failed SSRF validation", "address", discovered)
		} else {
			log.FromContext(ctx).Info("Auto-discovered Prometheus address", "address", discovered)
			return &attunev1alpha1.PrometheusConfig{Address: discovered}, true, nil
		}
	}
	return nil, false, fmt.Errorf("no Prometheus address configured in policy or cluster defaults, and auto-discovery found no Prometheus instance")
}

// readSecretKey rejects a blank value so callers do not send it.
func (r *AttunePolicyReconciler) readSecretKey(ctx context.Context, namespace, name, key string) (string, error) {
	var secret corev1.Secret
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &secret); err != nil {
		return "", fmt.Errorf("reading secret %s/%s: %w", namespace, name, err)
	}
	data, ok := secret.Data[key]
	if !ok {
		return "", fmt.Errorf("key %q not found in secret %s/%s", key, namespace, name)
	}
	value := strings.TrimSpace(string(data))
	if value == "" {
		return "", fmt.Errorf("key %q in secret %s/%s is empty", key, namespace, name)
	}
	return value, nil
}

// discoverPrometheus attempts to find a Prometheus instance in the cluster
// by checking for the Prometheus Operator's Prometheus CRD, then falling back
// to well-known service names.
func (r *AttunePolicyReconciler) discoverPrometheus(ctx context.Context) string {
	const promDiscoveryCacheTTL = 5 * time.Minute

	r.discoveredPromMu.Lock()
	if !r.discoveredPromTime.IsZero() && r.now().Sub(r.discoveredPromTime) < promDiscoveryCacheTTL {
		addr := r.discoveredPromAddr
		r.discoveredPromMu.Unlock()
		return addr
	}
	r.discoveredPromMu.Unlock()

	logger := log.FromContext(ctx)

	// Try Prometheus Operator CRD: monitoring.coreos.com/v1 Prometheus
	promList := &unstructured.UnstructuredList{}
	promList.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "monitoring.coreos.com",
		Version: "v1",
		Kind:    "PrometheusList",
	})
	if err := r.List(ctx, promList); err == nil && len(promList.Items) > 0 {
		prom := promList.Items[0]
		ns := prom.GetNamespace()
		name := prom.GetName()
		// Prometheus Operator creates a service named "prometheus-<name>"
		// or the service name matches the Prometheus resource name.
		port := int64(9090)
		if p, found, _ := unstructured.NestedInt64(prom.Object, "spec", "port"); found && p > 0 {
			port = p
		}
		addr := fmt.Sprintf("http://prometheus-%s.%s:%d", name, ns, port)
		r.cacheDiscoveredPrometheus(addr)
		return addr
	}

	// Try well-known service names.
	wellKnown := []struct{ namespace, name string }{
		{"monitoring", "prometheus-server"},
		{"monitoring", "prometheus-kube-prometheus-prometheus"},
		{"prometheus", "prometheus-server"},
		{"kube-prometheus-stack", "prometheus-kube-prometheus-prometheus"},
	}
	for _, svc := range wellKnown {
		var service corev1.Service
		if err := r.Get(ctx, types.NamespacedName{Namespace: svc.namespace, Name: svc.name}, &service); err == nil {
			port := int64(9090)
			if len(service.Spec.Ports) > 0 {
				port = int64(service.Spec.Ports[0].Port)
			}
			addr := fmt.Sprintf("http://%s.%s:%d", svc.name, svc.namespace, port)
			logger.V(1).Info("Found well-known Prometheus service", "address", addr)
			r.cacheDiscoveredPrometheus(addr)
			return addr
		}
	}

	// Cache negative result to avoid repeated API calls when no Prometheus
	// is found (common during initial setup or in staging environments).
	r.cacheDiscoveredPrometheus("")
	return ""
}

func (r *AttunePolicyReconciler) cacheDiscoveredPrometheus(addr string) {
	r.discoveredPromMu.Lock()
	r.discoveredPromAddr = addr
	r.discoveredPromTime = r.now()
	r.discoveredPromMu.Unlock()
}

func samplesForContainer(grouped map[string][]rsmetrics.Sample, container string) []rsmetrics.Sample {
	if samples, ok := grouped[container]; ok {
		return samples
	}
	return grouped[""]
}

const memoryFromCPURatioNote = "memoryFromCpuRatio"

func derivedFromCPURatioNote(ratio string) string {
	return fmt.Sprintf("derived from CPU via %s=%s", memoryFromCPURatioNote, ratio)
}

func explanationDerivedFromCPURatio(exp *attunev1alpha1.ContainerRecommendationExplanation) bool {
	return exp != nil && exp.Memory != nil && strings.Contains(exp.Memory.FinalAdjustment, memoryFromCPURatioNote)
}

func memoryFromCPURatioSet(policy *attunev1alpha1.AttunePolicy) bool {
	if policy == nil {
		return false
	}
	r := policy.Spec.Memory.MemoryFromCPURatio
	return r != nil && parseFloat64Ratio(*r) > 0
}

func logInvalidMemoryFromCPURatio(logger logr.Logger, policy *attunev1alpha1.AttunePolicy) {
	if policy == nil {
		return
	}
	r := policy.Spec.Memory.MemoryFromCPURatio
	if r == nil || *r == "" || parseFloat64Ratio(*r) > 0 {
		return
	}
	logger.Info("memoryFromCpuRatio is invalid; falling back to the memory signal", "value", *r)
}

// staleReuseAllowed is true when an empty query may keep the prior rec.
// Policies without a valid memoryFromCpuRatio reuse as before. With a
// valid ratio, only a prior rec whose memory explanation names
// memoryFromCpuRatio is kept, so a leftover usage rec is not applied.
func staleReuseAllowed(policy *attunev1alpha1.AttunePolicy, kind, workload string) bool {
	if !memoryFromCPURatioSet(policy) {
		return true
	}
	return priorRecommendationDerivedFromCPURatio(policy, kind, workload)
}

func priorRecommendationDerivedFromCPURatio(policy *attunev1alpha1.AttunePolicy, kind, workload string) bool {
	if policy == nil || workload == "" {
		return false
	}
	for i := range policy.Status.Recommendations {
		prior := &policy.Status.Recommendations[i]
		if prior.Workload != workload {
			continue
		}
		if kind != "" && prior.Kind != kind {
			continue
		}
		for j := range prior.Containers {
			if explanationDerivedFromCPURatio(prior.Containers[j].Explanation) {
				return true
			}
		}
	}
	return false
}

// deriveMemoryFromCPU computes a memory recommendation by deriving it from
// the CPU recommendation using a fixed ratio instead of Prometheus memory
// metrics. The derived value passes through the memory engine's bounds and
// change-filter pipeline via a synthetic usage profile.
//
// Returns the recommended quantity, explanation, and whether derivation was
// applied (false when the ratio is non-positive).
func deriveMemoryFromCPU(
	cpuRec k8sresource.Quantity,
	ratio float64,
	memEngine *recommendation.RecommendationEngine,
	minimumDataPoints int32,
	currentMemReq k8sresource.Quantity,
	allowDecrease bool,
) (k8sresource.Quantity, recommendation.RecommendationExplanation, bool) {
	if ratio <= 0 {
		return currentMemReq.DeepCopy(), recommendation.RecommendationExplanation{}, false
	}

	// CPU recommendation is in millicores. Convert to cores, multiply
	// by ratio to get GiB, then convert to bytes for the memory engine.
	cpuCores := float64(cpuRec.MilliValue()) / 1000
	memBytes := int64(cpuCores * ratio * 1024 * 1024 * 1024)

	// Pass through the memory engine's bounds + change filter by
	// running it with a synthetic profile that targets the derived value.
	// Confidence is set very high (1e9) so the engine clamps it to 1.0,
	// giving factor = 1 + M*(1-1.0)^E = 1.0. A ratio-derived value
	// is deterministic and should not receive the statistical uncertainty
	// buffer that Prometheus-sourced recommendations get.
	memRec, memExplain, _ := memEngine.RecommendWithExplanation(
		rsmetrics.UsageProfile{
			OverallPercentiles: rsmetrics.PercentileSet{
				P50: float64(memBytes), P90: float64(memBytes),
				P95: float64(memBytes), P99: float64(memBytes),
				Max: float64(memBytes),
			},
			DataPoints: int(minimumDataPoints),
			Confidence: 1e9,
		}, currentMemReq)

	if !allowDecrease && memRec.Cmp(currentMemReq) < 0 {
		memRec = currentMemReq.DeepCopy()
		memExplain.Final = memRec.DeepCopy()
		memExplain.FinalAdjustment = fmt.Sprintf("Memory decrease blocked by allowDecrease=false (derived from CPU via ratio %.4g)", ratio)
	}

	return memRec, memExplain, true
}

// appendStartupExcludeNotes records that CPU startup samples were removed
// or that a series was left unfiltered. Memory-only explanations still
// get the note when CPU was excluded. Existing podAggregation text stays.
func appendStartupExcludeNotes(existing string, excluded, skipped bool) string {
	if excluded {
		existing = appendNote(existing, "startupExcluded")
	}
	if skipped {
		existing = appendNote(existing, "startupExcluded=skipped")
	}
	return existing
}

// startupHistoryPromQL keeps one PromQL series per pod and container.
// max collapses cAdvisor's per-core cpu label the same way max by (container)
// does. sum is wrong when cpu="total" is also present. Memory queries are
// not wrapped; only the CPU goroutine uses this builder.
type startupHistoryPromQL struct {
	inner *rsmetrics.PromQLQueryBuilder
}

func (b startupHistoryPromQL) BuildQuery(namespace, podRegex, container, metric string, rateWindow time.Duration) string {
	if b.inner == nil {
		return ""
	}
	inner := b.inner.BuildQuery(namespace, podRegex, container, metric, rateWindow)
	if inner == "" || metric != "cpu" {
		return inner
	}
	return fmt.Sprintf("max by (pod, container) (%s)", inner)
}

// cpuQueryBuilderForStartupHistory returns the builder for the CPU query
// when startup samples will be filtered client-side. PromQL keeps pod
// identity and collapses the cAdvisor cpu label with max by (pod, container).
// Nil uses that same PromQL shape. Datadog and CloudWatch builders are
// returned unchanged.
func cpuQueryBuilderForStartupHistory(qb rsmetrics.QueryBuilder) rsmetrics.QueryBuilder {
	switch b := qb.(type) {
	case *rsmetrics.PromQLQueryBuilder:
		copied := rsmetrics.PromQLQueryBuilder{}
		if b != nil {
			copied = *b
		}
		copied.Aggregation = rsmetrics.PodAggregationNone
		return startupHistoryPromQL{inner: &copied}
	case nil:
		return startupHistoryPromQL{inner: &rsmetrics.PromQLQueryBuilder{Aggregation: rsmetrics.PodAggregationNone}}
	default:
		return qb
	}
}

// appendNote appends a note to an existing adjustment string, separated by "; ".
func appendNote(existing, note string) string {
	if existing == "" {
		return note
	}
	return existing + "; " + note
}

// toAPIRecommendationExplanation converts an internal explanation to the API
// type. The explanation parameter is passed by value (already a copy) and is
// not referenced after this call, so quantities are assigned directly without
// redundant DeepCopy.
func toAPIRecommendationExplanation(explanation recommendation.RecommendationExplanation) *attunev1alpha1.ResourceRecommendationExplanation {
	return &attunev1alpha1.ResourceRecommendationExplanation{
		RawPercentile:    explanation.RawPercentile,
		Overhead:         explanation.Overhead,
		AfterOverhead:    explanation.AfterOverhead,
		BurstFactor:      explanation.BurstFactor,
		AfterBurst:       explanation.AfterBurst,
		Confidence:       explanation.Confidence,
		ConfidenceFactor: explanation.ConfidenceFactor,
		AfterConfidence:  explanation.AfterConfidence,
		Bounds: attunev1alpha1.ResourceBounds{
			Min: explanation.MinBound,
			Max: explanation.MaxBound,
		},
		BoundsApplied:       explanation.BoundsApplied,
		AfterBounds:         explanation.AfterBounds,
		MinChangePercent:    explanation.MinChangePercent,
		MaxChangePercent:    explanation.MaxChangePercent,
		ChangeFilterApplied: explanation.ChangeFilterApplied,
		AfterChangeFilter:   explanation.AfterChangeFilter,
		Final:               explanation.Final,
		FinalAdjustment:     explanation.FinalAdjustment,
	}
}

// buildRecommendationEngines creates CPU and memory recommendation engines
// from the policy's configuration, falling back to defaults.
func buildRecommendationEngines(policy *attunev1alpha1.AttunePolicy) (cpuEngine, memEngine *recommendation.RecommendationEngine) {
	return buildEnginesFromResourceConfig(policy.Spec.CPU, policy.Spec.Memory)
}

// buildEnginesFromResourceConfig creates CPU and memory engines from already
// resolved resource configs. Percentile 0 and empty overhead fall back to
// built-in defaults here. Callers must not write those defaults onto a
// container struct before this call. An omitted maxAllowed stays uncapped.
func buildEnginesFromResourceConfig(cpuCfg, memCfg attunev1alpha1.ResourceConfig) (cpuEngine, memEngine *recommendation.RecommendationEngine) {
	cpuPercentile := int(cpuCfg.Percentile)
	if cpuPercentile == 0 {
		cpuPercentile = int(attunev1alpha1.DefaultCPUPercentile)
	}
	memPercentile := int(memCfg.Percentile)
	if memPercentile == 0 {
		memPercentile = int(attunev1alpha1.DefaultMemoryPercentile)
	}

	cpuOverhead := parseOverheadPercent(cpuCfg.Overhead, defaultCPUOverhead)
	memOverhead := parseOverheadPercent(memCfg.Overhead, defaultMemoryOverhead)

	cpuBoundsMin := attunev1alpha1.DefaultCPUBoundsMin.DeepCopy()
	var cpuBoundsMax k8sresource.Quantity
	if cpuCfg.MinAllowed != nil {
		cpuBoundsMin = cpuCfg.MinAllowed.DeepCopy()
	}
	if cpuCfg.MaxAllowed != nil {
		cpuBoundsMax = cpuCfg.MaxAllowed.DeepCopy()
	}

	memBoundsMin := attunev1alpha1.DefaultMemoryBoundsMin.DeepCopy()
	var memBoundsMax k8sresource.Quantity
	if memCfg.MinAllowed != nil {
		memBoundsMin = memCfg.MinAllowed.DeepCopy()
	}
	if memCfg.MaxAllowed != nil {
		memBoundsMax = memCfg.MaxAllowed.DeepCopy()
	}

	// Resolve directional change caps with precedence:
	// maxIncreasePercent/maxDecreasePercent > maxChangePercent > built-in default.
	cpuIncrease, cpuDecrease := resolveChangeCaps(cpuCfg,
		attunev1alpha1.DefaultCPUMaxChangePercent)
	memIncrease, memDecrease := resolveChangeCaps(memCfg,
		attunev1alpha1.DefaultMemoryMaxChangePercent)

	// Parse per-resource burst sensitivity; nil means default (0.1).
	cpuOpts := recommendation.EngineOpts{IsCPU: true, NoMax: cpuCfg.MaxAllowed == nil}
	if cpuCfg.BurstSensitivity != nil {
		bs := parseFloat64NonNeg(*cpuCfg.BurstSensitivity, recommendation.DefaultBurstSensitivity)
		cpuOpts.BurstSensitivity = &bs
	}
	memOpts := recommendation.EngineOpts{NoMax: memCfg.MaxAllowed == nil}
	if memCfg.BurstSensitivity != nil {
		bs := parseFloat64NonNeg(*memCfg.BurstSensitivity, recommendation.DefaultBurstSensitivity)
		memOpts.BurstSensitivity = &bs
	}

	cpuEngine = recommendation.NewEngine(cpuPercentile, cpuOverhead, cpuBoundsMin, cpuBoundsMax, cpuIncrease, cpuDecrease, cpuOpts)
	memEngine = recommendation.NewEngine(memPercentile, memOverhead, memBoundsMin, memBoundsMax, memIncrease, memDecrease, memOpts)
	return cpuEngine, memEngine
}

// resolveChangeCaps resolves directional change caps from the ResourceConfig.
// Precedence: maxIncreasePercent/maxDecreasePercent > maxChangePercent > builtInDefault.
// Defense-in-depth: clamps to [1, 100] even if webhook is bypassed.
func resolveChangeCaps(rc attunev1alpha1.ResourceConfig, builtInDefault int32) (increase, decrease float64) {
	base := builtInDefault
	if rc.MaxChangePercent != nil {
		base = *rc.MaxChangePercent
	}
	inc := base
	if rc.MaxIncreasePercent != nil {
		inc = *rc.MaxIncreasePercent
	}
	dec := base
	if rc.MaxDecreasePercent != nil {
		dec = *rc.MaxDecreasePercent
	}
	return min(max(float64(inc), 1), 100), min(max(float64(dec), 1), 100)
}
