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
	"errors"
	"fmt"
	"hash/fnv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
	"github.com/attune-io/attune/internal/argorollout"
	"github.com/attune-io/attune/internal/cluster"
	"github.com/attune-io/attune/internal/conflict"
	"github.com/attune-io/attune/internal/gitops"
	"github.com/attune-io/attune/internal/lifecycle"
	rsmetrics "github.com/attune-io/attune/internal/metrics"
	"github.com/attune-io/attune/internal/operatormetrics"
	"github.com/attune-io/attune/internal/resize"
	"github.com/attune-io/attune/internal/safety"
	"github.com/attune-io/attune/internal/transform"
	pkgdefaults "github.com/attune-io/attune/pkg/defaults"
)

const (
	// lastResizeAnnotation is the policy-wide last-resize timestamp
	// (upgrade fallback and "most recent any workload" display).
	lastResizeAnnotation = "attune.io/last-resize-time"
	// lastResizeAnnotationPrefix is the per-workload last-resize key:
	// attune.io/last-resize-time.<workload>.
	lastResizeAnnotationPrefix = lastResizeAnnotation + "."

	// Annotation keys for tracking in-flight resizes on pods.
	// Per-container keys use a ".containerName" suffix.
	annotationResizedAt         = "attune.io/resized-at"
	annotationResizedContainers = "attune.io/resized-containers"
	annotationResizedWorkload   = "attune.io/resized-workload"
	// annotationResizeApplyPending is set once when the observation period
	// elapsed before the kubelet finished applying the resize.
	annotationResizeApplyPending = "attune.io/resize-apply-pending"

	// Label for filtering resized pods in safety observation queries.
	labelTracked = "attune.io/tracked"

	// Per-container annotation prefixes (suffixed with ".containerName").
	annotationOriginalCPUPrefix          = "attune.io/original-cpu-request."
	annotationOriginalMemoryPrefix       = "attune.io/original-memory-request."
	annotationOriginalCPULimitPrefix     = "attune.io/original-cpu-limit."
	annotationOriginalMemoryLimitPrefix  = "attune.io/original-memory-limit."
	annotationOriginalRestartCountPrefix = "attune.io/original-restart-count."

	// HPA auto-tune annotations. Pod-total Resource metrics use the bare keys.
	// ContainerResource metrics use the per-container keys, which are not
	// prefixes of the bare keys (and the bare keys are not prefixes of them).
	annotationHPAAutoTune                     = "attune.io/auto-tune"
	annotationHPAOriginalCPU                  = "attune.io/original-target-cpu"
	annotationHPAOriginalCPURequest           = "attune.io/original-cpu-request"
	annotationHPAOriginalCPURequestContainers = "attune.io/original-cpu-request-containers"
	annotationHPACPUTargetPrefix              = "attune.io/hpa-cpu-target."
	annotationHPACPUBasePrefix                = "attune.io/hpa-cpu-base."

	// Memory HPA baselines. Pod Resource metrics use the two bare keys.
	// Every ContainerResource baseline shares one JSON object so a
	// 63-character container name still fits in the annotation name.
	// These are not the pod rollback prefix annotationOriginalMemoryPrefix.
	annotationHPAOriginalMemory                  = "attune.io/original-target-memory"
	annotationHPAOriginalMemoryRequest           = "attune.io/original-memory-request"
	annotationHPAOriginalMemoryRequestContainers = "attune.io/original-memory-request-containers"
	annotationHPAOriginalContainerMemory         = "attune.io/original-container-memory"

	// Startup boost annotation.
	annotationStartupBoostAt = "attune.io/startup-boost-at"
	// Containers this stamp actually boosted, or found already at the
	// boost target. Expiry reduces only these. A missing key is a stamp
	// from before the list existed and still expires every container.
	annotationStartupBoostContainers = "attune.io/startup-boost-containers"

	// annotationPolicy records which AttunePolicy manages a pod, enabling
	// targeted cleanup when the policy is deleted.
	annotationPolicy = "attune.io/policy"

	// finalizerName is the finalizer added to AttunePolicy resources to
	// ensure pod annotations are cleaned up before the policy is deleted.
	finalizerName = "attune.io/cleanup"

	// defaultHistoryWindow is the default history window if not specified.
	// Canonical source: attunev1alpha1.DefaultHistoryWindow ("168h").
	defaultHistoryWindow = 7 * 24 * time.Hour

	// defaultCooldown is the default cooldown between reconciliation cycles.
	// Canonical source: attunev1alpha1.DefaultCooldown ("1h").
	defaultCooldown = 1 * time.Hour

	// defaultMinimumDataPoints is the minimum number of data points required.
	defaultMinimumDataPoints = attunev1alpha1.DefaultMinimumDataPoints

	// defaultObservationPeriod is the default safety observation window after resize.
	defaultObservationPeriod = 5 * time.Minute

	// defaultMaxWorkloadWorkers is the default parallel workload worker count.
	// Override with MaxWorkloadWorkers on the reconciler / --max-workload-workers.
	defaultMaxWorkloadWorkers = 10

	// defaultMaxStatusRecommendations is used when neither CR nor flag sets a cap.
	defaultMaxStatusRecommendations = attunev1alpha1.DefaultMaxStatusRecommendations

	// conflictCheckFailedMessage is written to status, conditions, and
	// Events. The raw List error stays in operator logs only.
	conflictCheckFailedMessage = "Failed to list AttunePolicies for conflict detection; recommendations not computed"

	// rolloutCRDMissingRequeue is how long to wait before checking again
	// whether the Rollout CRD was installed.
	rolloutCRDMissingRequeue = 2 * time.Minute
)

// errRolloutCRDMissing is the sentinel for a missing Rollout CRD.
// The text is the Ready condition message. Do not wrap it.
var errRolloutCRDMissing = errors.New(argorollout.Group + "/" + argorollout.Version + " " + argorollout.Kind + " CRD is not installed")

// GVKMapper is the subset of meta.RESTMapper used to detect a missing Rollout CRD.
type GVKMapper interface {
	RESTMapping(gk schema.GroupKind, versions ...string) (*meta.RESTMapping, error)
}

//+kubebuilder:rbac:groups=attune.io,resources=attunepolicies,verbs=get;list;watch;patch
//+kubebuilder:rbac:groups=attune.io,resources=attunepolicies/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=attune.io,resources=attunepolicies/finalizers,verbs=update
//+kubebuilder:rbac:groups=attune.io,resources=attunedefaults,verbs=get;list;watch
//+kubebuilder:rbac:groups=attune.io,resources=attunenamespacedefaults,verbs=get;list;watch
//+kubebuilder:rbac:groups=apps,resources=deployments;statefulsets;daemonsets;replicasets,verbs=get;list;watch
//+kubebuilder:rbac:groups=argoproj.io,resources=rollouts,verbs=get;list;patch;update
//+kubebuilder:rbac:groups=apps,resources=controllerrevisions,verbs=get;list;watch
//+kubebuilder:rbac:groups=apps,resources=deployments;statefulsets,verbs=patch;update
//+kubebuilder:rbac:groups=batch,resources=cronjobs;jobs,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups="",resources=pods/resize,verbs=update;patch
//+kubebuilder:rbac:groups="",resources=pods/eviction,verbs=create
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=get;list;watch;create;patch
//+kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=autoscaling.k8s.io,resources=verticalpodautoscalers,verbs=get;list;watch
//+kubebuilder:rbac:groups=monitoring.coreos.com,resources=prometheuses,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get
//+kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create
//+kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=resourcequotas;limitranges,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
//+kubebuilder:rbac:groups=config.openshift.io,resources=apiservers,verbs=get

// AttunePolicyReconciler reconciles an AttunePolicy object.
type AttunePolicyReconciler struct {
	client.Client
	// APIReader bypasses the informer cache (direct API server reads). Use for
	// Gets that feed MergeFrom/Update of stripped workload/HPA objects.
	APIReader client.Reader
	Scheme    *runtime.Scheme
	// RESTMapper resolves GVKs before a Rollout Get. Nil skips that check.
	RESTMapper GVKMapper
	// PodCacheFilter is the shared informer transform filter (may be nil).
	PodCacheFilter          *transform.PodCacheFilter
	MetricsFactory          MetricsCollectorFactory
	Clientset               kubernetes.Interface // for resize subresource calls
	Recorder                events.EventRecorder
	MinCooldown             time.Duration // minimum cooldown floor (default: 1m)
	CollectorTTL            time.Duration // how long unused collectors stay cached (default: 10m)
	MaxConcurrentReconciles int           // max parallel reconcile goroutines (default: 1)
	PrometheusTimeout       time.Duration // max time for Prometheus queries per reconcile (default: 5m)
	// MaxWorkloadWorkers caps parallel workload processing within one reconcile
	// (default: 10). Bounded further by the Prometheus rate limiter.
	MaxWorkloadWorkers int
	// RequeueJitter is the maximum extra delay added only to full cooldown
	// RequeueAfter values (default: 0 = no jitter). Skipped while Ready is
	// InsufficientData or MetricsUnavailable (PrometheusUnavailable alias
	// still counts). Deterministic per policy UID
	// so tests stay stable when set to 0.
	RequeueJitter time.Duration
	// MaxProfileSamples caps samples before BuildProfile (default: 10000).
	// Zero uses metrics.DefaultMaxProfileSamples; negative disables.
	MaxProfileSamples int
	// MaxPrometheusSeries caps series per range query (0 = collector default).
	MaxPrometheusSeries int
	// MaxStatusRecommendations operator-level default for status cap (0 = use
	// CRD/built-in default of 100).
	MaxStatusRecommendations int
	// IncludeExplanationsInStatus operator-level default when CR field is nil.
	// When both nil, defaults to true.
	IncludeExplanationsInStatus *bool
	// MaxPodsInMetricsQuery caps pods named in metrics pod=~ regexes when the
	// workload has more pods (representative sample). Zero uses default 100;
	// negative disables sampling (always use workload name regex).
	MaxPodsInMetricsQuery int
	// MaxHistoryWindow clamps policy historyWindow at reconcile (0 = no extra
	// clamp beyond CRD [1h, 720h]). Used for tier-aware operator defaults.
	MaxHistoryWindow time.Duration
	// MinQueryStep clamps policy queryStep upward (0 = no extra clamp).
	MinQueryStep time.Duration
	// BlockerRefreshInterval is the minimum time between Deferred/Infeasible
	// blocker recomputes when not resizing (0 = recompute every reconcile).
	BlockerRefreshInterval time.Duration
	// AllowInPlaceMemoryLimitDecrease is true when the cluster is Kubernetes
	// 1.34+ (live memory limit decreases permitted). Wired at manager startup.
	// Prefer Capabilities when set; this bool stays for existing tests.
	AllowInPlaceMemoryLimitDecrease bool
	// Capabilities is the process-start cluster feature set. Optional; tests
	// may leave it nil and set AllowInPlaceMemoryLimitDecrease only.
	Capabilities *cluster.Capabilities
	// PrometheusUseServiceAccountToken sends operator bearer auth only for
	// an address taken from cluster AttuneDefaults, and only when resolved
	// headers do not already include Authorization.
	PrometheusUseServiceAccountToken bool
	// OperatorNamespace is where PrometheusBearerTokenSecretName is read.
	// Empty uses POD_NAMESPACE. There is no attune-system fallback.
	OperatorNamespace string
	// PrometheusBearerTokenSecretName is an operator-namespace Secret for
	// cluster-wide Prometheus auth. Empty disables this source.
	PrometheusBearerTokenSecretName string
	// PrometheusBearerTokenSecretKey is the key in that Secret (default token).
	PrometheusBearerTokenSecretKey string
	// PrometheusQueryServiceAccount, when set, is TokenRequested instead of
	// the manager projected token (dedicated query identity).
	PrometheusQueryServiceAccount string
	// DatadogAPIKeySecretName is an operator-namespace Secret used only when
	// the Datadog block is chosen by cluster AttuneDefaults.
	DatadogAPIKeySecretName string
	// DatadogAPIKeySecretKey is the API key field in that Secret (default api-key).
	DatadogAPIKeySecretKey string
	// SigV4AllowedRoleARNs is the glob allowlist for a namespace-authored
	// sigv4.roleArn or cloudwatch.roleArn. Empty rejects those fields.
	// Cluster AttuneDefaults is not filtered.
	SigV4AllowedRoleARNs []string
	// SigV4AllowedWorkspaceHosts is the glob allowlist for a namespace-authored
	// sigv4 block that omits roleArn and therefore signs with the operator identity.
	SigV4AllowedWorkspaceHosts []string
	// SLOGuardrailEnforceNamespace rewrites tenant guardrails that would use
	// operator Prometheus credentials so every selector includes the policy namespace.
	// False skips those guardrails instead. NewAttunePolicyReconciler sets true.
	SLOGuardrailEnforceNamespace bool
	queryTokenMu                 sync.Mutex
	queryToken                   string
	queryTokenExpiry             time.Time
	// readServiceAccountTokenFn overrides the projected token file in tests.
	readServiceAccountTokenFn func() (string, error)
	nowFunc                   atomic.Pointer[func() time.Time]
	collectors                sync.Map // map[string]*collectorEntry cache
	// gaugeKeys tracks which Prometheus gauge label combinations each policy
	// set on its last reconcile. On the next reconcile, only these specific
	// keys are deleted (not the entire namespace), preventing cross-policy
	// gauge interference. This map is in-memory only; after operator restart
	// it starts empty, so gauges from workloads that disappeared during the
	// restart persist until the owning policy's next reconcile refreshes them.
	gaugeKeys sync.Map // map[string][]gaugeKey
	// lastBlockerRefresh tracks last blocker recompute per policy for refresh
	// throttling (in-memory; resets on restart).
	lastBlockerRefresh sync.Map // map[types.NamespacedName]time.Time

	// eventDedup suppresses repeated K8s events for the same condition.
	// Events with the same key are suppressed for 1 hour, then re-emitted
	// so persistent conditions are periodically surfaced without flooding.
	// Always initialized by NewAttunePolicyReconciler.
	eventDedup *eventDedup

	// oomBumps holds this reconcile's planned OOM bump stamps until resize
	// stores them. Nil in tests that build the reconciler as a struct literal.
	oomBumps *oomBumpPending

	// confirmMemory keeps resize confirm entries until a live Get shows
	// status.resizeConfirmState. The wake annotation is not that record.
	// A failed annotation patch must not drop the only copy of a Deferred grow.
	confirmMemory sync.Map

	// quietClamp counts a held-floor clamp once per distinct floor and cap
	// in this process. Nil until the first clamp. A restart counts that
	// pair once more. eventDedup is the wrong tool: its 1h TTL would
	// recount every hour. Rewriting the stored floor would change the hold.
	quietClampOnce sync.Once
	quietClamp     *quietClampSet

	// evictionLocks serializes last-replica List+Evict per workload so two
	// concurrent resize goroutines cannot both observe running==2 and evict.
	// Key is namespace+"/"+workloadName. The entry stays until the last
	// holder has unlocked, then it is removed.
	evictionLocks sync.Map // map[string]*evictionLockEntry

	// evictionLockGap, when set, runs on the last release while that
	// workload's mutex is still held. Tests use it to widen the window
	// where a second acquire must still block. Production leaves it nil.
	evictionLockGap func()

	// increaseRates holds per-policy wall-clock token buckets for
	// maxCpuIncreasePerMinute / maxMemoryIncreasePerMinute.
	increaseRates sync.Map // map[string]*increaseRateBucket

	// nodeNeighborFlight single-flights the live node pod List used for
	// neighbor request budget. Per-cycle results live in resizePreChecks.
	nodeNeighborFlight singleflight.Group

	// gitopsPRClient, when set, is used instead of constructing a GitHub/GitLab
	// client. Tests inject a fake to count CreateOrUpdate without forge HTTP.
	gitopsPRClient gitops.PullRequestClient

	// discoveredPromMu guards the cached Prometheus auto-discovery result.
	discoveredPromMu   sync.Mutex
	discoveredPromAddr string
	discoveredPromTime time.Time
}

// NewAttunePolicyReconciler creates a reconciler with all internal state
// initialized. Callers should set exported fields (Client, Scheme, Recorder,
// etc.) before calling SetupWithManager or using the reconciler directly.
func NewAttunePolicyReconciler() *AttunePolicyReconciler {
	return &AttunePolicyReconciler{
		eventDedup:                   newEventDedup(time.Hour),
		oomBumps:                     newOOMBumpPending(),
		SLOGuardrailEnforceNamespace: true,
	}
}

// gaugeKey identifies a specific gauge label combination set by a policy.
type gaugeKey struct {
	Namespace string
	Workload  string
	Container string
}

// workloadProcessingResult holds the aggregated results from processing all
// target workloads in a single reconciliation cycle.
type workloadProcessingResult struct {
	recommendations   []attunev1alpha1.WorkloadRecommendation
	workloadsWithRecs int32
	maxDataPoints     int
	totalQueryErrors  int
	queryErrorTypes   map[string]struct{}
	workloadErrors    []attunev1alpha1.WorkloadError
	gaugeKeys         []gaugeKey
	hpaList           autoscalingv2.HorizontalPodAutoscalerList
	seriesCapped      bool
	listPoliciesErr   error
	hpaListErr        error
	vpaListErr        error
}

func (r workloadProcessingResult) applyListsOK() bool {
	return r.hpaListErr == nil && r.vpaListErr == nil
}

// deleteGaugeKeys removes recommendation gauge values for the given keys.
func deleteGaugeKeys(keys []gaugeKey) {
	for _, gk := range keys {
		operatormetrics.RecommendationCPU.DeleteLabelValues(gk.Namespace, gk.Workload, gk.Container)
		operatormetrics.RecommendationMemory.DeleteLabelValues(gk.Namespace, gk.Workload, gk.Container)
		operatormetrics.Confidence.DeleteLabelValues(gk.Namespace, gk.Workload, gk.Container)
		operatormetrics.BurstFactor.DeleteLabelValues(gk.Namespace, gk.Workload, gk.Container, "cpu")
		operatormetrics.BurstFactor.DeleteLabelValues(gk.Namespace, gk.Workload, gk.Container, "memory")
	}
}

// SetNowFunc sets an injectable clock for testing. Safe for concurrent use.
func (r *AttunePolicyReconciler) SetNowFunc(fn func() time.Time) {
	if fn == nil {
		r.nowFunc.Store(nil)
	} else {
		r.nowFunc.Store(&fn)
	}
	if r.eventDedup != nil {
		r.eventDedup.setNow(fn)
	}
}

// now returns the current time, using the injected clock if set, otherwise time.Now.
func (r *AttunePolicyReconciler) now() time.Time {
	if p := r.nowFunc.Load(); p != nil {
		return (*p)()
	}
	return time.Now()
}

// rolloutCRDMissing reports whether the Rollout CRD is absent.
// A nil mapper skips the check so unit tests keep today's behavior.
// NoMatch means the CRD is not installed. Any other mapper error is returned.
func (r *AttunePolicyReconciler) rolloutCRDMissing() (bool, error) {
	if r == nil || r.RESTMapper == nil {
		return false, nil
	}
	_, err := r.RESTMapper.RESTMapping(schema.GroupKind{Group: argorollout.Group, Kind: argorollout.Kind}, argorollout.Version)
	if err == nil {
		return false, nil
	}
	if meta.IsNoMatchError(err) {
		return true, nil
	}
	return false, err
}

// failIfRolloutCRDMissing sets Ready=False and asks the caller to stop
// when kind is Rollout and the CRD is not installed. The result is success
// with a short requeue. Other mapper errors use the discovery-failed path.
func (r *AttunePolicyReconciler) failIfRolloutCRDMissing(ctx context.Context, policy *attunev1alpha1.AttunePolicy) (bool, ctrl.Result) {
	if policy == nil || policy.Spec.TargetRef.Kind != argorollout.Kind {
		return false, ctrl.Result{}
	}
	missing, err := r.rolloutCRDMissing()
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to resolve Rollout CRD")
		operatormetrics.ReconcileErrorsTotal.WithLabelValues("discover_workloads").Inc()
		r.setFailedCondition(ctx, policy, attunev1alpha1.ReasonWorkloadDiscoveryFailed,
			fmt.Sprintf("Failed to discover workloads: %v", err))
		return true, ctrl.Result{RequeueAfter: time.Minute}
	}
	if !missing {
		return false, ctrl.Result{}
	}
	log.FromContext(ctx).Info("Rollout CRD is not installed")
	r.setFailedCondition(ctx, policy, attunev1alpha1.ReasonWorkloadCRDMissing, errRolloutCRDMissing.Error())
	return true, ctrl.Result{RequeueAfter: rolloutCRDMissingRequeue}
}

func (r *AttunePolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	startTime := r.now()
	ctx = withResizeCycle(ctx)
	logger := log.FromContext(ctx)

	// Step 1: Fetch the AttunePolicy CR.
	var policy attunev1alpha1.AttunePolicy
	if err := r.Get(ctx, req.NamespacedName, &policy); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("AttunePolicy resource not found, likely deleted")
			r.forgetPolicyRuntimeState(req.Namespace, req.Name)
			return ctrl.Result{}, nil
		}
		operatormetrics.ReconcileErrorsTotal.WithLabelValues("fetch").Inc()
		return ctrl.Result{}, fmt.Errorf("fetching AttunePolicy: %w", err)
	}
	if r.oomBumps != nil {
		r.oomBumps.ResetUID(string(policy.UID))
	}
	if normalizeResizeHistoryMethods(policy.Status.ResizeHistory) {
		logger.V(1).Info("Normalized legacy resize history methods", "entries", len(policy.Status.ResizeHistory))
	}

	// Handle deletion: clean up pod annotations before allowing garbage collection.
	if !policy.DeletionTimestamp.IsZero() {
		return r.handleDeletion(ctx, &policy)
	}

	// Ensure finalizer is present so we get a chance to clean up on deletion.
	if !controllerutil.ContainsFinalizer(&policy, finalizerName) {
		patch := client.MergeFrom(policy.DeepCopy())
		controllerutil.AddFinalizer(&policy, finalizerName)
		if err := r.Patch(ctx, &policy, patch); err != nil {
			return ctrl.Result{}, fmt.Errorf("adding finalizer: %w", err)
		}
	}

	// Merge defaults into the policy. Namespace-scoped defaults take precedence,
	// and defaults lookup failures fail closed rather than silently falling back
	// to another scope.
	defaults, namespaceSetAddress, namespaceSetDatadog, nsSpec, err := r.fetchDefaultsForAuth(ctx, policy.Namespace)
	if err != nil {
		logger.Error(err, "Failed to fetch defaults")
		operatormetrics.ReconcileErrorsTotal.WithLabelValues("fetch_defaults").Inc()
		r.setFailedCondition(ctx, &policy, attunev1alpha1.ReasonInvalidConfig,
			fmt.Sprintf("Failed to fetch defaults: %v", err))
		return ctrl.Result{RequeueAfter: 1 * time.Minute}, nil
	}
	if err := refuseTenantMetrics(policy.Namespace, &policy, nsSpec, r.sigv4Allowlist()); err != nil {
		logger.Error(err, "Rejected tenant metrics configuration")
		// Merge so pause, boost, and safety see the same effective spec
		// as a healthy reconcile. Do not build the rejected collector.
		r.mergeDefaults(&policy, defaults)
		r.applyBuiltInDefaults(&policy)
		if policy.Spec.Paused != nil && *policy.Spec.Paused {
			logger.Info("Policy is paused, skipping reconciliation")
			r.setFailedCondition(ctx, &policy, attunev1alpha1.ReasonPaused, "Reconciliation paused by spec.paused=true")
			return ctrl.Result{}, nil
		}
		beforeStatus := policy.Status.DeepCopy()
		r.unwindRejectedTenantMetrics(ctx, &policy)
		r.finishRejectedTenantStatus(ctx, &policy, beforeStatus, err.Error())
		return ctrl.Result{RequeueAfter: 1 * time.Minute}, nil
	}
	ctx = context.WithValue(ctx, sloPlanKey{}, sloPlan{tenantGuardrails: tenantWroteGuardrails(&policy, nsSpec)})
	promAuth := prometheusAuthFromUnmerged(&policy)
	promAuth.namespaceSetAddress = namespaceSetAddress
	ddAuth := datadogAuthFromUnmerged(&policy)
	ddAuth.namespaceSetDatadog = namespaceSetDatadog
	r.mergeDefaults(&policy, defaults)
	r.applyBuiltInDefaults(&policy)
	if err := limitMultiplierRequestsOnlyConflict(&policy); err != nil {
		logger.Error(err, "Invalid limitMultiplier")
		r.setFailedCondition(ctx, &policy, attunev1alpha1.ReasonInvalidConfig, err.Error())
		return ctrl.Result{RequeueAfter: 1 * time.Minute}, nil
	}
	r.warnConfigClamping(&policy)

	// Early return if paused.
	if policy.Spec.Paused != nil && *policy.Spec.Paused {
		logger.Info("Policy is paused, skipping reconciliation")
		r.setFailedCondition(ctx, &policy, attunev1alpha1.ReasonPaused, "Reconciliation paused by spec.paused=true")
		return ctrl.Result{}, nil
	}

	// A missing Rollout CRD is visible even when the metrics backend is down.
	// Deployment policies never enter this branch. A nil mapper skips the check.
	if stop, result := r.failIfRolloutCRDMissing(ctx, &policy); stop {
		return result, nil
	}

	// Namespace freeze is an incident kill-switch: still recommend, do not apply.
	applyFrozen, freezeErr := r.namespaceApplyFrozen(ctx, policy.Namespace)
	if freezeErr != nil {
		logger.Error(freezeErr, "Failed to read namespace for attune.io/freeze; skipping apply")
	} else if applyFrozen {
		logger.Info("Namespace is frozen, skipping apply", "annotation", conflict.AnnotationFreeze)
	}

	// Step 2: Resolve metrics source, create collector, and select query builder.
	collector, queryBuilder, err := r.resolveMetricsCollector(ctx, &policy, defaults, promAuth, ddAuth)
	if err != nil {
		logger.Error(err, "Failed to resolve metrics source")
		operatormetrics.ReconcileErrorsTotal.WithLabelValues("metrics_source").Inc()
		r.setFailedCondition(ctx, &policy, attunev1alpha1.ReasonMetricsUnavailable,
			fmt.Sprintf("Cannot resolve metrics source: %v", err))
		return ctrl.Result{RequeueAfter: 1 * time.Minute}, nil
	}
	if r.sloAuthMode(ctx, collector) == safety.SLOAuthSkip &&
		rsmetrics.CollectorSupportsSLO(collector) &&
		rsmetrics.CollectorUsesOperatorAuth(collector) {
		r.noteSkippedTenantGuardrail(&policy)
	}

	// Step 3: Discover target workloads (before safety check to avoid duplicate API calls).
	workloads, err := r.discoverWorkloads(ctx, &policy)
	if err != nil {
		if errors.Is(err, errRolloutCRDMissing) {
			logger.Info("Rollout CRD is not installed")
			r.setFailedCondition(ctx, &policy, attunev1alpha1.ReasonWorkloadCRDMissing, errRolloutCRDMissing.Error())
			return ctrl.Result{RequeueAfter: rolloutCRDMissingRequeue}, nil
		}
		logger.Error(err, "Failed to discover workloads")
		operatormetrics.ReconcileErrorsTotal.WithLabelValues("discover_workloads").Inc()
		r.setFailedCondition(ctx, &policy, attunev1alpha1.ReasonWorkloadDiscoveryFailed,
			fmt.Sprintf("Failed to discover workloads: %v", err))
		return ctrl.Result{RequeueAfter: 1 * time.Minute}, nil
	}

	// Bound PromQL (safety observation and recommendations) so a hung
	// Prometheus cannot stall the whole reconcile.
	promTimeout := r.PrometheusTimeout
	if promTimeout <= 0 {
		promTimeout = 5 * time.Minute
	}
	workloadCtx, workloadCancel := context.WithTimeout(ctx, promTimeout)
	defer workloadCancel()

	// Check pending safety observations from previous resizes before computing
	// new recommendations. Uses already-discovered workloads for provenance.
	// Freeze skips new apply, not pending safety revert.
	var safetyObservationsPending bool
	if autoRevertEnabled(policy.Spec.UpdateStrategy) {
		safetyObservationsPending = r.checkPendingSafetyObservations(workloadCtx, &policy, collector, workloads)
	} else {
		r.setSafetyObservationCondition(&policy, lifecycle.Summary{})
	}

	logger.Info("Discovered workloads", "count", len(workloads))

	if len(workloads) == 0 {
		earlyNow := metav1.NewTime(r.now())
		policy.Status.LastReconcileTime = &earlyNow
		policy.Status.Workloads = attunev1alpha1.WorkloadStatus{}
		r.setFailedCondition(ctx, &policy, attunev1alpha1.ReasonNoWorkloadsFound, "No matching workloads found; check that targetRef name or selector matches an existing workload in this namespace")
		return ctrl.Result{RequeueAfter: r.parseCooldown(&policy)}, nil
	}

	// One NS-wide pod list shared by metrics sampling, VPA/Prometheus
	// missing-arm hold, and later resize/status. Do not gate on
	// maxPodsInMetricsQuery()>0: unlimited sampling (flag < 0) returns 0
	// from that helper, which used to skip the list and hold template
	// resources instead of live leftovers.
	podsByWorkload, podsUnlisted := r.listPodsForWorkloads(ctx, workloads)
	// Best-effort refresh of dynamic pod cache filter from active policies.
	r.refreshPodCacheFilter(ctx)
	wpResult := r.processWorkloads(workloadCtx, &policy, workloads, collector, queryBuilder, podsByWorkload)
	if wpResult.listPoliciesErr != nil {
		nowMeta := metav1.NewTime(r.now())
		policy.Status.LastReconcileTime = &nowMeta
		policy.Status.WorkloadErrors = []attunev1alpha1.WorkloadError{{
			Workload: "*",
			Error:    conflictCheckFailedMessage,
		}}
		r.setFailedCondition(ctx, &policy, attunev1alpha1.ReasonConflictCheckFailed, conflictCheckFailedMessage)
		r.emitEventOnce(&policy, corev1.EventTypeWarning, attunev1alpha1.ReasonConflictCheckFailed, "recommend",
			conflictCheckFailedMessage)
		return ctrl.Result{RequeueAfter: 1 * time.Minute}, nil
	}
	promTimedOut := workloadCtx.Err() == context.DeadlineExceeded
	if promTimedOut {
		logger.Info("Metrics query timeout exceeded, using partial results",
			"timeout", promTimeout,
			"workloadsWithRecommendations", wpResult.workloadsWithRecs,
			"workloadsTotal", len(workloads))
	}
	recommendations := wpResult.recommendations
	workloadsWithRecs := wpResult.workloadsWithRecs
	globalMaxDataPoints := wpResult.maxDataPoints
	totalQueryErrors := wpResult.totalQueryErrors
	queryErrorTypes := wpResult.queryErrorTypes
	workloadErrors := wpResult.workloadErrors
	hpaList := wpResult.hpaList

	// Emit event when recommendations first become available.
	previousWithRecs := policy.Status.Workloads.WithRecommendations
	if previousWithRecs == 0 && workloadsWithRecs > 0 && r.Recorder != nil {
		r.Recorder.Eventf(&policy, nil, corev1.EventTypeNormal, "RecommendationsReady", "recommend",
			"First recommendations available: %d of %d workloads have sizing data",
			workloadsWithRecs, len(workloads))
	}

	// Step 8: Update status fields.
	nowMeta := metav1.NewTime(r.now())
	policy.Status.LastReconcileTime = &nowMeta
	minimumDP := r.getMinimumDataPoints(&policy)
	policy.Status.Workloads = attunev1alpha1.WorkloadStatus{
		Discovered:          safeInt32(len(workloads)),
		WithRecommendations: workloadsWithRecs,
		DataPointsCollected: safeInt32(globalMaxDataPoints),
		DataPointsRequired:  safeInt32(int(minimumDP)),
	}
	// Surface per-workload errors so users can diagnose without operator logs.
	policy.Status.WorkloadErrors = workloadErrors
	noteWorkloadRefReadErrors(&policy, workloadErrors)
	var unlistedErrs []attunev1alpha1.WorkloadError
	for _, name := range unlistedWorkloadNames(podsUnlisted) {
		msg := podsUnlisted[name]
		if msg == "" {
			msg = errCouldNotListPods
		}
		unlistedErrs = append(unlistedErrs, attunev1alpha1.WorkloadError{
			Workload: name,
			Error:    msg,
		})
	}
	policy.Status.WorkloadErrors = capWorkloadErrors(policy.Status.WorkloadErrors, unlistedErrs, attunev1alpha1.MaxWorkloadErrors)
	// Observe mode: collect data and track progress but don't surface
	// recommendations. This gives a zero-footprint data-collection phase.
	if policy.Spec.UpdateStrategy.Type == attunev1alpha1.UpdateTypeObserve {
		logger.V(1).Info("Observe mode: recommendations computed but not surfaced in status",
			"workloadsWithRecs", len(recommendations))
		// Reset savings gauges in Observe mode so they don't show stale values.
		updateSavingsGauges(policy.Namespace, policy.Name, savingsAccumulator{}, nil)
		updateReclaimedCapacityGauges(policy.Namespace, policy.Name, savingsAccumulator{})
	} else {
		policy.Status.Recommendations = r.applyStatusBudget(recommendations, &policy)
		var acc savingsAccumulator
		// Savings use the full recommendation set, not the status-truncated copy.
		policy.Status.Savings, acc = r.computeSavings(recommendations, defaults, podsByWorkload, podsUnlisted)
		updateSavingsGauges(policy.Namespace, policy.Name, acc, defaults)
		updateReclaimedCapacityGauges(policy.Namespace, policy.Name, acc)
	}

	// Export recommendations to ConfigMaps for GitOps workflows if configured.
	if policy.Spec.UpdateStrategy.Export.ConfigMapEnabled() && len(recommendations) > 0 {
		r.exportRecommendationConfigMaps(ctx, &policy, recommendations)
	}

	// Opt-in GitOps PR automation (Phase B). Only when pullRequest is configured.
	if policy.Spec.UpdateStrategy.Type != attunev1alpha1.UpdateTypeObserve &&
		policy.Spec.UpdateStrategy.Export != nil &&
		policy.Spec.UpdateStrategy.Export.PullRequest != nil {
		r.reconcileGitOpsPullRequest(ctx, &policy, workloads, recommendations)
	}

	// The schedule gates live changes. Compute it before OnRecommendation
	// persistence so a template write cannot roll the workload outside
	// the window. AfterSuccessfulResize catch-up stays below: that patch
	// follows a resize that already succeeded inside the window.
	withinWindow := isWithinResizeWindow(policy.Spec.UpdateStrategy.Schedule, r.now())

	// Template persistence (OnRecommendation): write accepted recs into templates.
	// Observe mode is gated inside applyTemplatePersistence; Canary InProgress too.
	// Re-check freeze immediately before persist (PromQL may have taken minutes).
	if templatePersistenceEnabled(policy.Spec.UpdateStrategy) &&
		templatePersistenceWhen(policy.Spec.UpdateStrategy) == attunev1alpha1.TemplatePersistenceOnRecommendation &&
		policy.Spec.UpdateStrategy.Type != attunev1alpha1.UpdateTypeObserve &&
		len(recommendations) > 0 &&
		withinWindow &&
		r.applyNotFrozen(ctx, policy.Namespace, &applyFrozen, &freezeErr) &&
		wpResult.applyListsOK() {
		tplHistory := r.applyTemplatePersistence(ctx, &policy, workloads, recommendations,
			attunev1alpha1.TemplatePersistenceOnRecommendation, nil)
		if len(tplHistory) > 0 {
			policy.Status.ResizeHistory = appendHistory(policy.Status.ResizeHistory, tplHistory, maxHistoryEntries)
		}
	}

	// Step 9: Execute resizes if mode allows. Cooldown is per workload;
	// a hot app must not lock the rest of the policy.
	mode := policy.Spec.UpdateStrategy.Type
	recWorkloads := make([]string, 0, len(recommendations))
	for _, rec := range recommendations {
		recWorkloads = append(recWorkloads, rec.Workload)
	}
	// Confirm runs before the cooldown gate. executeResizes does not run
	// while every workload is cooling, and a Deferred condition does not
	// enqueue the policy. The pending annotation is the only record.
	var confirmSucceeded bool
	var confirmHist []attunev1alpha1.ResizeHistoryEntry
	if r.Clientset != nil {
		hist, ok := r.reconcileResizeConfirm(ctx, &policy, workloads)
		confirmSucceeded = ok
		confirmHist = hist
		if len(hist) > 0 {
			// The confirm status write already included these rows. Do not append them again.
			policy.Status.ResizeHistory = appendHistory(policy.Status.ResizeHistory, historyRowsNotPresent(policy.Status.ResizeHistory, hist), maxHistoryEntries)
		}
	}
	allCooling := r.allWorkloadsCooling(&policy, recWorkloads)
	var newResizedCount int

	// List pods when needed for resize/boost, or for Deferred/Infeasible UX in
	// Recommend and resize modes (subject to blocker refresh throttle).
	// Observe mode skips lists (no resize UX).
	needPods := isResizeMode(mode) && ((!allCooling && withinWindow) ||
		(policy.Spec.CPU.StartupBoost != nil && r.Clientset != nil && len(recommendations) > 0))
	refreshBlockers := r.shouldRefreshBlockers(&policy, needPods)
	// Always list when resizing; for status-only paths, skip List while throttle holds.
	listPods := needPods || (refreshBlockers && (isResizeMode(mode) || mode == attunev1alpha1.UpdateTypeRecommend))
	if listPods && podsByWorkload == nil {
		// Reuse early list from metrics sampling when present.
		podsByWorkload, _ = r.listPodsForWorkloads(ctx, workloads)
	}
	if podsByWorkload == nil {
		podsByWorkload = map[string][]corev1.Pod{}
	}

	// Pre-fetch namespace-scoped LimitRanges and ResourceQuotas once so both
	// executeResizes and applyStartupBoosts can reuse them without duplicate
	// API calls.
	var preChecks *resizePreChecks
	if needPods {
		preChecks = r.buildResizePreChecks(ctx, &policy)
		if preChecks != nil && wpResult.applyListsOK() {
			preChecks.hpas = wpResult.hpaList.Items
			preChecks.hpasKnown = true
		}
	}

	var cycleResizeHistory []attunev1alpha1.ResizeHistoryEntry
	// Annotation-only OOM stamps are not resizes. Record them even when
	// cooldown, the schedule, or a freeze skips executeResizes.
	if policy.Spec.Memory.OOMBump != nil && (isResizeMode(mode) ||
		mode == attunev1alpha1.UpdateTypeRecommend ||
		mode == attunev1alpha1.UpdateTypeObserve) {
		for _, w := range workloads {
			r.persistPendingAnnotationOnlyOOMBumps(ctx, &policy, w)
		}
	}
	// Re-check freeze immediately before apply. processWorkloads can run
	// until prometheusTimeout; a freeze set during that window must still
	// skip resize. Do not abort mid-PromQL.
	// A confirm wake-list failure is already recorded. Do not start
	// another resize in this cycle.
	if err := r.finishConfirmStoreFailure(ctx, &policy, req.NamespacedName, confirmHist); err != nil {
		return ctrl.Result{}, err
	}
	if isResizeMode(mode) && !allCooling && withinWindow &&
		r.applyNotFrozen(ctx, policy.Namespace, &applyFrozen, &freezeErr) &&
		wpResult.applyListsOK() {
		resizedCount, history := r.executeResizes(ctx, &policy, workloads, recommendations, podsByWorkload, collector, preChecks)
		newResizedCount = resizedCount
		cycleResizeHistory = history
		// Always record history entries (including immediate reverts) so
		// the escalation mechanisms (consecutiveReverts, Degraded condition,
		// exponential backoff) work for all revert reasons.
		if len(history) > 0 {
			policy.Status.ResizeHistory = appendHistory(policy.Status.ResizeHistory, history, maxHistoryEntries)
		}
		if resizedCount > 0 {
			policy.Status.Workloads.Resized = safeInt32(resizedCount)
			r.retuneHPAAfterResize(ctx, &policy, mode, history, recommendations, hpaList.Items, podsByWorkload)
		}
	}
	if err := r.finishConfirmStoreFailure(ctx, &policy, req.NamespacedName, cycleResizeHistory); err != nil {
		return ctrl.Result{}, err
	}
	var shrinkWaiting bool
	if isResizeMode(mode) && r.inPlacePodLevelResources() && r.Clientset != nil &&
		r.applyNotFrozen(ctx, policy.Namespace, &applyFrozen, &freezeErr) {
		shrinkPods := podsByWorkload
		if !listPods {
			shrinkPods, _ = r.listPodsForWorkloads(ctx, workloads)
		}
		shrinkWaiting = r.shrinkPodEnvelopes(ctx, &policy, shrinkPods)
	}
	// Template persistence after successful in-place resizes (this cycle and
	// lagging retry for prior successes). Runs outside cooldown so a failed
	// template patch can still be retried while resize is cooling down.
	if templatePersistenceEnabled(policy.Spec.UpdateStrategy) &&
		templatePersistenceWhen(policy.Spec.UpdateStrategy) == attunev1alpha1.TemplatePersistenceAfterSuccessfulResize &&
		len(recommendations) > 0 &&
		r.applyNotFrozen(ctx, policy.Namespace, &applyFrozen, &freezeErr) &&
		wpResult.applyListsOK() {
		resizedWLs := laggingAfterResizeWorkloads(cycleResizeHistory, policy.Status.ResizeHistory)
		if len(resizedWLs) > 0 {
			// Status history already includes this-cycle executeResizes after
			// append. Using only cycleResizeHistory misses a prior-cycle
			// safety revert when freeze blocked persist, then lifted.
			filtered := omitRevertedOrFailedContainers(recommendations, policy.Status.ResizeHistory)
			if omitted := omittedPersistContainerNames(recommendations, filtered); len(omitted) > 0 {
				logger.V(1).Info("Omitting reverted or failed containers from template persist",
					"containers", omitted)
			}
			tplHistory := r.applyTemplatePersistence(ctx, &policy, workloads, filtered,
				attunev1alpha1.TemplatePersistenceAfterSuccessfulResize, resizedWLs)
			if len(tplHistory) > 0 {
				policy.Status.ResizeHistory = appendHistory(policy.Status.ResizeHistory, tplHistory, maxHistoryEntries)
			}
		}
	}
	// Apply startup CPU boosts for newly created pods if configured.
	// Only in resize modes (Auto, OneShot, Canary); Observe and Recommend
	// modes must not modify pod resources.
	if isResizeMode(mode) && policy.Spec.CPU.StartupBoost != nil && r.Clientset != nil && len(recommendations) > 0 &&
		r.applyNotFrozen(ctx, policy.Namespace, &applyFrozen, &freezeErr) &&
		wpResult.applyListsOK() {
		resizer := resize.NewPodResizer(r.Clientset, logger)
		resizer.AllowInPlaceMemoryLimitDecrease = r.AllowInPlaceMemoryLimitDecrease
		resizer.InPlacePodLevelResources = r.inPlacePodLevelResources()
		r.applyStartupBoosts(ctx, &policy, podsByWorkload, recommendations, resizer, preChecks)
	}

	if isResizeMode(mode) && !withinWindow {
		logger.Info("Outside resize window, skipping resize")
		operatormetrics.ScheduleSkippedTotal.WithLabelValues(policy.Namespace, policy.Name).Inc()
		if r.Recorder != nil {
			skipMsg := "Resize deferred: outside configured schedule window"
			if scheduleWindowsNeverOpen(policy.Spec.UpdateStrategy.Schedule) {
				skipMsg = "Resize deferred: schedule window start and end are the same, so the window never opens"
			}
			r.Recorder.Eventf(&policy, nil, corev1.EventTypeNormal, "ScheduleSkipped", "resize",
				skipMsg)
		}
	}

	// Set ScheduleBlocked condition when a schedule is configured.
	r.setScheduleBlockedCondition(&policy, withinWindow)

	// Workloads.Resized is this cycle only (newResizedCount). Retained
	// resizeHistory is a 50-entry cap, not a time window, so counting every
	// successful in-place row keeps Resizing=InProgress after the apply.
	// Conflict retry appends fetched rows whose normalized identity is not
	// already in this snapshot. Identity ignores timestamp. The count drops
	// delta rows strictly before the start of the second that contains this
	// reconcile's start minus one second (cycleDeltaForCount). Those rows
	// stay in history.
	if isResizeMode(mode) && allCooling && newResizedCount == 0 {
		logger.Info("Cooldown active for all matched workloads, skipping resize")
		r.emitEventOnce(&policy, corev1.EventTypeNormal, "CooldownActive", "resize",
			"Resize deferred: cooldown period active on all matched workloads")
	}

	// Expose effective cooldown status with backoff details.
	r.setCooldownStatus(&policy)
	if policy.Status.Cooldown != nil && policy.Status.Cooldown.BackoffMultiplier > 1 {
		logger.V(1).Info("Cooldown backoff active",
			"multiplier", policy.Status.Cooldown.BackoffMultiplier,
			"effectiveCooldown", policy.Status.Cooldown.EffectiveCooldown.Duration,
			"consecutiveReverts", policy.Status.Cooldown.ConsecutiveReverts)
	}

	// Pending = workloads with recommendations that have not been resized yet.
	pending := workloadsWithRecs - policy.Status.Workloads.Resized
	if pending < 0 {
		pending = 0
	}
	policy.Status.Workloads.Pending = pending

	// Deferred / Infeasible operator UX.
	// - Observe (no list): clear blocker fields.
	// - listPods+refresh: recompute from current pods.
	// - throttle hold (Recommend/resize without refresh): leave status as-is.
	if listPods && refreshBlockers {
		blockers := summarizeResizeBlockers(podsByWorkload, r.now())
		policy.Status.Workloads.Deferred = safeInt32(blockers.DeferredCount)
		policy.Status.Workloads.Infeasible = safeInt32(blockers.InfeasibleCount)
		operatormetrics.PodsDeferred.WithLabelValues(policy.Namespace, policy.Name).Set(float64(blockers.DeferredCount))
		operatormetrics.PodsInfeasible.WithLabelValues(policy.Namespace, policy.Name).Set(float64(blockers.InfeasibleCount))
		r.markBlockersRefreshed(&policy)
		for _, age := range blockers.DeferredAges {
			operatormetrics.DeferredAgeSeconds.WithLabelValues(policy.Namespace, policy.Name).Observe(age.Seconds())
		}
		r.setResizeBlockedCondition(&policy, blockers)
		if blockers.DeferredCount > 0 && r.schedulerResizePreemptionOn() && pkgdefaults.AllowResizePreemption(policy.Spec.UpdateStrategy) {
			logger.Info("deferred resize left in place; scheduler may preempt lower-priority pods",
				"deferred", blockers.DeferredCount)
		}
	} else if !listPods && !isResizeMode(mode) && mode != attunev1alpha1.UpdateTypeRecommend {
		// Observe / OneShot-observe-like: blockers not applicable.
		policy.Status.Workloads.Deferred = 0
		policy.Status.Workloads.Infeasible = 0
		operatormetrics.PodsDeferred.WithLabelValues(policy.Namespace, policy.Name).Set(0)
		operatormetrics.PodsInfeasible.WithLabelValues(policy.Namespace, policy.Name).Set(0)
		meta.RemoveStatusCondition(&policy.Status.Conditions, attunev1alpha1.ConditionResizeBlocked)
	}

	if applyFrozen {
		r.markNamespaceFrozen(&policy, freezeErr)
	} else if wpResult.hpaListErr != nil {
		r.markHPAListUnavailable(&policy)
	} else if wpResult.vpaListErr != nil {
		r.markVPAListUnavailable(&policy)
	} else {
		r.clearNamespaceFrozen(&policy)
		r.clearHPAListUnavailable(&policy)
		r.clearVPAListUnavailable(&policy)
	}

	// Set Ready condition (surface series cap as degraded data quality note).
	r.setReadyCondition(&policy, len(workloads), workloadsWithRecs, totalQueryErrors, queryErrorTypes, globalMaxDataPoints, promTimedOut, promTimeout)
	if wpResult.seriesCapped {
		// Prefer not to clobber a Failed Ready; only annotate when Ready is true.
		if cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionReady); cond != nil && cond.Status == metav1.ConditionTrue {
			meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
				Type:               attunev1alpha1.ConditionReady,
				Status:             metav1.ConditionTrue,
				Reason:             attunev1alpha1.ReasonSeriesCapped,
				Message:            "Prometheus range query hit series cap; recommendations used partial series (raise --max-prometheus-series, keep podAggregation Max, or use recording rules)",
				ObservedGeneration: policy.Generation,
				LastTransitionTime: metav1.NewTime(r.now()),
			})
		}
	}

	// Set Resizing condition.
	r.setResizingCondition(&policy, allCooling && newResizedCount == 0)

	// Set Degraded condition based on recent revert rate.
	r.setDegradedCondition(&policy)

	// Use a retry loop for the status update to handle resource version conflicts
	// caused by concurrent metadata updates (e.g., cooldown annotations).
	// cooldownActive is the pre-write value. The retry recomputes Resizing
	// and Degraded after it merges fetched history. Resized may move off
	// zero, and the merged tail may change the revert window.
	if statusErr := r.updateStatusWithRetry(ctx, &policy, req.NamespacedName, cycleResizeHistory, allCooling && newResizedCount == 0, startTime); statusErr != nil {
		operatormetrics.ReconcileErrorsTotal.WithLabelValues("status_update").Inc()
		return ctrl.Result{}, fmt.Errorf("updating status: %w", statusErr)
	}

	// Mark resize time AFTER status is written (avoids resourceVersion conflict
	// between metadata and status subresource updates). Only set when a new
	// resize actually happened this cycle (not when Resized was derived from
	// history), to avoid resetting the cooldown timer spuriously.
	if newResizedCount > 0 {
		resizedNames := make([]string, 0, len(cycleResizeHistory))
		seenWL := map[string]struct{}{}
		for _, h := range cycleResizeHistory {
			if !isSuccessfulInPlaceHistory(h) || h.Workload == "" {
				continue
			}
			if _, ok := seenWL[h.Workload]; ok {
				continue
			}
			seenWL[h.Workload] = struct{}{}
			resizedNames = append(resizedNames, h.Workload)
		}
		if err := r.markResizeTime(ctx, &policy, resizedNames...); err != nil {
			return ctrl.Result{}, fmt.Errorf("marking resize time: %w", err)
		}
	}

	// Step 10: Requeue after cooldown, or sooner if safety observations are pending
	// or data collection is still in progress. When every matched app is still
	// cooling, wait only until the first per-app stamp expires. A mid-cooldown
	// watch event must not restart a full cooldown from now.
	cooldown := r.parseCooldown(&policy)
	requeueAfter := cooldown
	if allCooling {
		if rem := r.minCooldownRemaining(&policy, recWorkloads); rem > 0 && rem < requeueAfter {
			requeueAfter = rem
		}
	}
	// newResizedCount, not Workloads.Resized. A conflict retry can raise
	// Resized from the other reconcile's new rows; this loser did not
	// resize and must keep the cooldown delay.
	if autoRevertEnabled(policy.Spec.UpdateStrategy) && (newResizedCount > 0 || safetyObservationsPending || confirmSucceeded) {
		obs := getObservationPeriod(&policy)
		if obs < requeueAfter {
			requeueAfter = obs
		}
	}
	// A pending confirm wakes in 2 seconds even when autoRevert is false.
	// After three looks, the wait is the observation period so a stuck API
	// does not spin and a policy with autoRevert false does not fall
	// through to the cooldown.
	requeueAfter = r.applyResizeConfirmRequeue(ctx, requeueAfter, &policy)
	// During data collection, use a shorter interval so new policies bootstrap
	// faster. The cooldown is designed to space out resizes, not data collection.
	// InsufficientData and MetricsUnavailable both retry at
	// min(cooldown, queryStep) without jitter so a CPU query blip under
	// memoryFromCpuRatio does not wait a 1h or 2h cooldown.
	readyCond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionReady)
	bootstrap := readyCond != nil && (readyCond.Reason == attunev1alpha1.ReasonInsufficientData ||
		attunev1alpha1.IsMetricsUnavailable(readyCond.Reason))
	if bootstrap {
		dataInterval := r.getQueryStep(&policy)
		if dataInterval < requeueAfter {
			requeueAfter = dataInterval
		}
	}
	// Only jitter full cooldown requeues so bootstrap / observation short
	// intervals stay tight for data collection and e2e. When cooldown is
	// already shorter than queryStep (for example cooldown 1m vs 5m step),
	// bootstrap still uses cooldown. Jittering that wait delayed first
	// recommendations by up to RequeueJitter (nightly #520).
	if requeueAfter == cooldown && !bootstrap {
		requeueAfter = r.addRequeueJitter(requeueAfter, &policy)
	}
	// A non-positive wait is not a schedule. This does not raise a real
	// 10s query step or a remaining cooldown that is already under 1m.
	if requeueAfter <= 0 {
		requeueAfter = defaultCooldown
	}
	// A shrink blocked on ResizeApplyOutstanding is not a pod watch.
	// One minute is the soonest follow-up. A shorter confirm wait stays.
	if shrinkWaiting && requeueAfter > time.Minute {
		requeueAfter = time.Minute
	}
	logger.Info("Reconciliation complete, requeueing", "requeueAfter", requeueAfter)
	operatormetrics.ReconcileDuration.WithLabelValues("attunepolicy", policy.Namespace, policy.Name).Observe(time.Since(startTime).Seconds())
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

// addRequeueJitter spreads full cooldown RequeueAfter values so many
// AttunePolicies do not unlock on the same second. Callers skip this during
// InsufficientData / MetricsUnavailable bootstrap.
func (r *AttunePolicyReconciler) addRequeueJitter(base time.Duration, policy *attunev1alpha1.AttunePolicy) time.Duration {
	if r.RequeueJitter <= 0 || base <= 0 {
		return base
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(policy.UID))
	// Map hash into [0, RequeueJitter). Use int64 modulus via nanoseconds to avoid
	// gosec G115 (uint64 -> Duration) and stay within RequeueJitter.
	mod := r.RequeueJitter.Nanoseconds()
	if mod <= 0 {
		return base
	}
	jNs := int64(h.Sum64() % uint64(mod)) //nolint:gosec // mod is positive RequeueJitter nanoseconds
	return base + time.Duration(jNs)
}

// maxWorkloadWorkers returns the configured worker limit.
func (r *AttunePolicyReconciler) maxWorkloadWorkers() int {
	if r.MaxWorkloadWorkers > 0 {
		return r.MaxWorkloadWorkers
	}
	return defaultMaxWorkloadWorkers
}

// applyStatusBudget truncates and optionally strips explanations for status.
func (r *AttunePolicyReconciler) applyStatusBudget(
	recs []attunev1alpha1.WorkloadRecommendation,
	policy *attunev1alpha1.AttunePolicy,
) []attunev1alpha1.WorkloadRecommendation {
	if len(recs) == 0 {
		return recs
	}
	maxRecs := int(defaultMaxStatusRecommendations)
	if r.MaxStatusRecommendations > 0 {
		maxRecs = r.MaxStatusRecommendations
	}
	includeExpl := attunev1alpha1.DefaultIncludeExplanationsInStatus
	if r.IncludeExplanationsInStatus != nil {
		includeExpl = *r.IncludeExplanationsInStatus
	}
	if policy.Spec.UpdateStrategy != nil {
		if policy.Spec.UpdateStrategy.MaxStatusRecommendations != nil {
			maxRecs = int(*policy.Spec.UpdateStrategy.MaxStatusRecommendations)
		}
		if policy.Spec.UpdateStrategy.IncludeExplanationsInStatus != nil {
			includeExpl = *policy.Spec.UpdateStrategy.IncludeExplanationsInStatus
		}
	}

	// Deep-copy selected recommendations so status and resize sets never share
	// container/explanation backing arrays.
	selectIdx := make([]int, len(recs))
	for i := range recs {
		selectIdx[i] = i
	}
	if maxRecs > 0 && len(recs) > maxRecs {
		type scored struct {
			idx   int
			score int64
		}
		scores := make([]scored, len(recs))
		for i, rec := range recs {
			var s int64
			for _, c := range rec.Containers {
				s += absInt64(c.Recommended.CPURequest.MilliValue() - c.Current.CPURequest.MilliValue())
				s += absInt64(c.Recommended.MemoryRequest.Value()-c.Current.MemoryRequest.Value()) / (1024 * 1024) // Mi units
			}
			scores[i] = scored{idx: i, score: s}
		}
		for i := 0; i < maxRecs; i++ {
			best := i
			for j := i + 1; j < len(scores); j++ {
				if scores[j].score > scores[best].score {
					best = j
				}
			}
			scores[i], scores[best] = scores[best], scores[i]
		}
		selectIdx = make([]int, maxRecs)
		for i := 0; i < maxRecs; i++ {
			selectIdx[i] = scores[i].idx
		}
	}

	out := make([]attunev1alpha1.WorkloadRecommendation, len(selectIdx))
	for i, idx := range selectIdx {
		out[i] = *recs[idx].DeepCopy()
		if !includeExpl {
			for j := range out[i].Containers {
				exp := out[i].Containers[j].Explanation
				if explanationDerivedFromCPURatio(exp) {
					// Keep the ratio origin so a later CPU gap can reuse
					// this rec as Stale after explanations are stripped.
					out[i].Containers[j].Explanation = &attunev1alpha1.ContainerRecommendationExplanation{
						Memory: &attunev1alpha1.ResourceRecommendationExplanation{
							FinalAdjustment: exp.Memory.FinalAdjustment,
						},
					}
					continue
				}
				out[i].Containers[j].Explanation = nil
			}
		}
	}
	return out
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// namespaceApplyFrozen reports whether apply (resize, eviction, startup
// boost, template persist, CREATE initial sizing) must be skipped for
// this namespace. Get errors fail closed (frozen=true) so a missing
// RBAC grant or API outage cannot resume apply during an incident.
func (r *AttunePolicyReconciler) namespaceApplyFrozen(ctx context.Context, namespace string) (bool, error) {
	return conflict.NamespaceApplyFrozen(ctx, r.Client, namespace)
}

// refreshApplyFrozen re-reads attune.io/freeze immediately before an
// apply path. A freeze set during PromQL or processWorkloads must still
// skip apply. Once frozen in this reconcile, stay frozen.
func (r *AttunePolicyReconciler) refreshApplyFrozen(ctx context.Context, namespace string, applyFrozen *bool, freezeErr *error) {
	if applyFrozen == nil || freezeErr == nil || *applyFrozen {
		return
	}
	frozen, err := r.namespaceApplyFrozen(ctx, namespace)
	if err != nil {
		*applyFrozen = true
		*freezeErr = err
		log.FromContext(ctx).Error(err, "Failed to read namespace for attune.io/freeze; skipping apply")
		return
	}
	if frozen {
		*applyFrozen = true
		*freezeErr = nil
		log.FromContext(ctx).Info("Namespace is frozen, skipping apply", "annotation", conflict.AnnotationFreeze)
	}
}

// applyNotFrozen re-checks freeze and reports whether apply may proceed.
func (r *AttunePolicyReconciler) applyNotFrozen(ctx context.Context, namespace string, applyFrozen *bool, freezeErr *error) bool {
	r.refreshApplyFrozen(ctx, namespace, applyFrozen, freezeErr)
	return applyFrozen != nil && !*applyFrozen
}

// markNamespaceFrozen records ResizeBlocked=NamespaceFrozen and emits a
// single Warning. Recommendations remain in status; only apply is skipped.
func (r *AttunePolicyReconciler) markNamespaceFrozen(policy *attunev1alpha1.AttunePolicy, freezeErr error) {
	msg := "namespace has attune.io/freeze=true; new apply skipped (pending safety revert still runs)"
	if freezeErr != nil {
		msg = "cannot read namespace for attune.io/freeze; new apply skipped (check namespaces get/list/watch RBAC)"
	}
	r.emitEventOnce(policy, corev1.EventTypeWarning, attunev1alpha1.ReasonNamespaceFrozen, "resize", "%s", msg)
	meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
		Type:               attunev1alpha1.ConditionResizeBlocked,
		Status:             metav1.ConditionTrue,
		Reason:             attunev1alpha1.ReasonNamespaceFrozen,
		Message:            msg,
		ObservedGeneration: policy.Generation,
	})
}

// clearNamespaceFrozen drops ResizeBlocked only when it was set for a
// namespace freeze. Deferred and Infeasible blockers stay.
func (r *AttunePolicyReconciler) clearNamespaceFrozen(policy *attunev1alpha1.AttunePolicy) {
	cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionResizeBlocked)
	if cond != nil && cond.Reason == attunev1alpha1.ReasonNamespaceFrozen {
		meta.RemoveStatusCondition(&policy.Status.Conditions, attunev1alpha1.ConditionResizeBlocked)
	}
}

// markHPAListUnavailable records ResizeBlocked=HPAListUnavailable and emits a
// single Warning. Recommendations remain in status; only apply is skipped.
func (r *AttunePolicyReconciler) markHPAListUnavailable(policy *attunev1alpha1.AttunePolicy) {
	msg := "cannot list HorizontalPodAutoscalers; new apply skipped (check horizontalpodautoscalers list/watch RBAC)"
	r.emitEventOnce(policy, corev1.EventTypeWarning, attunev1alpha1.ReasonHPAListUnavailable, "resize", "%s", msg)
	meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
		Type:               attunev1alpha1.ConditionResizeBlocked,
		Status:             metav1.ConditionTrue,
		Reason:             attunev1alpha1.ReasonHPAListUnavailable,
		Message:            msg,
		ObservedGeneration: policy.Generation,
	})
}

// clearHPAListUnavailable drops ResizeBlocked only when it was set for an
// HPA list failure. Deferred, Infeasible, and NamespaceFrozen stay.
func (r *AttunePolicyReconciler) clearHPAListUnavailable(policy *attunev1alpha1.AttunePolicy) {
	cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionResizeBlocked)
	if cond != nil && cond.Reason == attunev1alpha1.ReasonHPAListUnavailable {
		meta.RemoveStatusCondition(&policy.Status.Conditions, attunev1alpha1.ConditionResizeBlocked)
	}
}

func (r *AttunePolicyReconciler) markVPAListUnavailable(policy *attunev1alpha1.AttunePolicy) {
	msg := "cannot list VerticalPodAutoscalers; new apply skipped (check verticalpodautoscalers list/watch RBAC)"
	r.emitEventOnce(policy, corev1.EventTypeWarning, attunev1alpha1.ReasonVPAListUnavailable, "resize", "%s", msg)
	meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
		Type:               attunev1alpha1.ConditionResizeBlocked,
		Status:             metav1.ConditionTrue,
		Reason:             attunev1alpha1.ReasonVPAListUnavailable,
		Message:            msg,
		ObservedGeneration: policy.Generation,
	})
}

func (r *AttunePolicyReconciler) clearVPAListUnavailable(policy *attunev1alpha1.AttunePolicy) {
	cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionResizeBlocked)
	if cond != nil && cond.Reason == attunev1alpha1.ReasonVPAListUnavailable {
		meta.RemoveStatusCondition(&policy.Status.Conditions, attunev1alpha1.ConditionResizeBlocked)
	}
}

// processWorkloads processes discovered workloads in parallel, checking for
// conflicts and opt-outs, computing recommendations, and returning the
// aggregated results. Workloads are processed by a bounded worker pool
// (maxWorkloadWorkers goroutines). The Prometheus rate limiter provides
// backpressure so workers that exceed the QPS budget block automatically.
func (r *AttunePolicyReconciler) processWorkloads(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	workloads []client.Object,
	collector rsmetrics.MetricsCollector,
	qb rsmetrics.QueryBuilder,
	podsByWorkload map[string][]corev1.Pod,
) workloadProcessingResult {
	logger := log.FromContext(ctx)
	result := workloadProcessingResult{
		queryErrorTypes: make(map[string]struct{}),
	}

	conflictDetector := conflict.NewDetector(logger)

	// List HPAs, VPAs, and policies once for all workloads. The HPA list is
	// also returned in the result so Reconcile can reuse it for HPA auto-tune
	// without a redundant API call.
	if err := r.List(ctx, &result.hpaList, client.InNamespace(policy.Namespace)); err != nil {
		logger.Error(err, "Failed to list HPAs for conflict detection")
		operatormetrics.ReconcileErrorsTotal.WithLabelValues("list_hpas").Inc()
		result.hpaListErr = err
	}
	vpaList, vpaErr := conflictDetector.ListVPAs(ctx, r.Client, policy.Namespace)
	if vpaErr != nil {
		logger.Error(vpaErr, "Failed to list VPAs for conflict detection")
		operatormetrics.ReconcileErrorsTotal.WithLabelValues("list_vpas").Inc()
		result.vpaListErr = vpaErr
	}
	policyList, err := conflictDetector.ListPolicies(ctx, r.Client, policy.Namespace)
	if err != nil {
		logger.Error(err, "Failed to list AttunePolicies for conflict detection")
		operatormetrics.ReconcileErrorsTotal.WithLabelValues("list_policies").Inc()
		result.listPoliciesErr = err
		return result
	}

	// Clear gauge values that THIS policy previously set.
	policyKey := policy.Namespace + "/" + policy.Name
	if prev, ok := r.gaugeKeys.Load(policyKey); ok {
		if keys, ok := prev.([]gaugeKey); ok {
			deleteGaugeKeys(keys)
		}
	}

	cpuEngine, memEngine := buildRecommendationEngines(policy)
	excludeSet := pkgdefaults.EffectiveExcludedContainers(policy)

	// When VPA is the metrics source, read VPA recommendations once before
	// the workload loop so all workloads share the same VPA data.
	isVPASource := policy.Spec.MetricsSource.VPA != nil
	var vpaRecs []rsmetrics.VPAContainerRecommendation
	if isVPASource {
		vpaCfg := policy.Spec.MetricsSource.VPA
		vpaNS := vpaCfg.Namespace
		if vpaNS == "" {
			vpaNS = policy.Namespace
		}
		var vpaErr error
		vpaRecs, vpaErr = rsmetrics.ReadVPARecommendations(ctx, r.Client, vpaCfg.Name, vpaNS)
		if vpaErr != nil {
			logger.Error(vpaErr, "Failed to read VPA recommendations", "vpa", vpaCfg.Name, "namespace", vpaNS)
			result.totalQueryErrors++
			result.queryErrorTypes["VPA"] = struct{}{}
			if len(result.workloadErrors) < attunev1alpha1.MaxWorkloadErrors {
				result.workloadErrors = append(result.workloadErrors, attunev1alpha1.WorkloadError{
					Workload: "*",
					Error:    fmt.Sprintf("VPA read error: %v", vpaErr),
				})
			}
			vpaRecs = nil
		} else if len(vpaRecs) == 0 {
			logger.Info("VPA has no recommendations yet", "vpa", vpaCfg.Name, "namespace", vpaNS)
		}
	}

	// Process workloads in parallel. The errgroup context propagates
	// cancellation to all workers if the parent context is cancelled.
	var mu sync.Mutex
	g, gCtx := errgroup.WithContext(ctx)
	g.SetLimit(r.maxWorkloadWorkers())

	for _, workload := range workloads {
		g.Go(func() error {
			workloadName := workload.GetName()
			// Typed fake clients clear TypeMeta. Use the same helper as
			// template persistence so rec.Kind is Deployment/STS/DS and
			// HPA ScaleTargetRef matching works in tests and in cache misses.
			workloadKind := workloadKindName(workload)

			workloadMeta := metav1.ObjectMeta{Annotations: workload.GetAnnotations()}
			if conflictDetector.CheckAnnotationOptOut(workloadMeta) {
				logger.Info("Workload opted out via annotation", "workload", workloadName)
				r.emitEventOnce(policy, corev1.EventTypeNormal, "WorkloadOptOut", "recommend",
					"Workload %s opted out via attune.io/skip annotation", workloadName)
				return nil
			}

			if hpaConflict := conflictDetector.CheckHPAConflict(result.hpaList.Items, workloadName, workloadKind); hpaConflict != nil {
				logger.Info("HPA conflict detected", "workload", workloadName, "hpa", hpaConflict.Name, "message", hpaConflict.Message)
				r.emitEventOnce(policy, corev1.EventTypeWarning, "HPAConflict", "recommend",
					"HPA %s targets workload %s: %s", hpaConflict.Name, workloadName, hpaConflict.Message)
			}

			if vpaConflict := conflictDetector.CheckVPAConflictInMemory(vpaList, workloadName, workloadKind); vpaConflict != nil {
				logger.Info("VPA conflict detected", "workload", workloadName, "vpa", vpaConflict.Name, "message", vpaConflict.Message)
				r.emitEventOnce(policy, corev1.EventTypeWarning, "VPAConflict", "recommend",
					"VPA %s targets workload %s: %s", vpaConflict.Name, workloadName, vpaConflict.Message)
			}

			if policyConflict := conflictDetector.CheckPolicyConflictInMemory(policyList, workloadName, workloadKind, workload.GetLabels(), policy.Name, policy.Spec.Weight); policyConflict != nil {
				logger.Info("Higher-weight policy exists, skipping workload", "workload", workloadName, "policy", policyConflict.Name, "message", policyConflict.Message)
				r.emitEventOnce(policy, corev1.EventTypeWarning, "PolicyConflict", "recommend",
					"Workload %s yielded to higher-weight policy %s: %s", workloadName, policyConflict.Name, policyConflict.Message)
				return nil
			}

			var rec *attunev1alpha1.WorkloadRecommendation
			var qErrors int
			var failedMetricTypes []string
			var dataPoints int
			var err error

			var seriesCapped bool
			if isVPASource {
				var pods []corev1.Pod
				if podsByWorkload != nil {
					pods = podsByWorkload[workloadName]
				}
				rec, dataPoints, err = r.computeVPARecommendationsForWorkload(gCtx, policy, workload, vpaRecs, cpuEngine, memEngine, excludeSet, pods)
			} else {
				var pods []corev1.Pod
				if podsByWorkload != nil {
					pods = podsByWorkload[workloadName]
				}
				rec, qErrors, failedMetricTypes, dataPoints, seriesCapped, err = r.computeRecommendations(gCtx, policy, workload, collector, qb, cpuEngine, memEngine, excludeSet, pods)
			}
			// Log and record metrics outside the lock (both are goroutine-safe).
			if err != nil {
				logger.Error(err, "Failed to compute recommendations", "workload", workloadName)
				operatormetrics.ReconcileErrorsTotal.WithLabelValues("compute_recommendations").Inc()
			}

			// Single critical section for result aggregation.
			mu.Lock()
			result.totalQueryErrors += qErrors
			for _, metricType := range failedMetricTypes {
				result.queryErrorTypes[metricType] = struct{}{}
			}
			if dataPoints > result.maxDataPoints {
				result.maxDataPoints = dataPoints
			}
			if err != nil && len(result.workloadErrors) < attunev1alpha1.MaxWorkloadErrors {
				result.workloadErrors = append(result.workloadErrors, attunev1alpha1.WorkloadError{
					Workload: workloadName,
					Error:    err.Error(),
				})
			}
			if err == nil && rec != nil {
				rec.Workload = workloadName
				rec.Kind = workloadKind
				result.recommendations = append(result.recommendations, *rec)
				if !rec.Stale {
					result.workloadsWithRecs++
				}
			}
			if seriesCapped {
				result.seriesCapped = true
			}
			mu.Unlock()

			return nil
		})
	}

	// Workers never return errors (they log and continue), but Wait()
	// propagates context cancellation.
	_ = g.Wait()

	// Build gauge keys from recommendations.
	for _, rec := range result.recommendations {
		for _, c := range rec.Containers {
			result.gaugeKeys = append(result.gaugeKeys, gaugeKey{
				Namespace: policy.Namespace,
				Workload:  rec.Workload,
				Container: c.Name,
			})
		}
	}
	r.gaugeKeys.Store(policyKey, result.gaugeKeys)

	return result
}

// setReadyCondition sets the Ready status condition based on whether
// recommendations were generated and whether Prometheus queries failed.
func (r *AttunePolicyReconciler) setReadyCondition(
	policy *attunev1alpha1.AttunePolicy,
	workloadCount int,
	workloadsWithRecs int32,
	totalQueryErrors int,
	queryErrorTypes map[string]struct{},
	maxDataPoints int,
	promTimedOut bool,
	effectiveTimeout time.Duration,
) {
	blockedDataTypes := "CPU and/or memory"
	_, cpuFailed := queryErrorTypes["CPU"]
	_, memoryFailed := queryErrorTypes["memory"]
	switch {
	case cpuFailed && memoryFailed:
		blockedDataTypes = "CPU and memory"
	case cpuFailed:
		blockedDataTypes = "CPU"
	case memoryFailed:
		blockedDataTypes = "memory"
	}

	if workloadsWithRecs > 0 {
		message := fmt.Sprintf("Watching %d workloads, %d with recommendations", workloadCount, workloadsWithRecs)
		if totalQueryErrors > 0 {
			message = fmt.Sprintf("%s; Metrics query errors (%d) prevented %s data collection for part of the recommendation set, check operator logs",
				message, totalQueryErrors, blockedDataTypes)
		}
		if promTimedOut {
			message += "; Metrics query timeout exceeded, some workloads may have incomplete data"
		}
		meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
			Type:               attunev1alpha1.ConditionReady,
			Status:             metav1.ConditionTrue,
			Reason:             attunev1alpha1.ReasonMonitoring,
			Message:            message,
			ObservedGeneration: policy.Generation,
		})
		return
	}

	minimumDP := r.getMinimumDataPoints(policy)
	reason := attunev1alpha1.ReasonInsufficientData
	remaining := int(minimumDP) - maxDataPoints
	if remaining < 0 {
		remaining = 0
	}
	eta := time.Duration(remaining) * r.getQueryStep(policy)
	message := fmt.Sprintf("Collecting data: %d/%d data points (%d%%), ~%s remaining",
		maxDataPoints, minimumDP,
		progressPercent(maxDataPoints, int(minimumDP)),
		eta.Truncate(time.Minute))
	if promTimedOut {
		reason = attunev1alpha1.ReasonMetricsUnavailable
		message = fmt.Sprintf("Metrics query timeout exceeded after %s; some workloads may not have been queried", effectiveTimeout)
	} else if totalQueryErrors > 0 {
		reason = attunev1alpha1.ReasonMetricsUnavailable
		message = fmt.Sprintf("Metrics query errors (%d) prevented %s data collection; check operator logs", totalQueryErrors, blockedDataTypes)
	}
	meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
		Type:               attunev1alpha1.ConditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: policy.Generation,
	})
}

// handleDeletion cleans up pod annotations and Prometheus gauges when a
// AttunePolicy is being deleted. Only pods tagged with annotationPolicy
// matching this policy's name are cleaned. After cleanup, the finalizer is
// removed so Kubernetes can garbage-collect the resource.
func (r *AttunePolicyReconciler) handleDeletion(ctx context.Context, policy *attunev1alpha1.AttunePolicy) (ctrl.Result, error) { //nolint:unparam // ctrl.Result always zero, signature matches controller-runtime convention
	logger := log.FromContext(ctx)

	if !controllerutil.ContainsFinalizer(policy, finalizerName) {
		return ctrl.Result{}, nil
	}

	// List tracked pods in the policy's namespace.
	var podList corev1.PodList
	if err := r.List(ctx, &podList,
		client.InNamespace(policy.Namespace),
		client.MatchingLabels{labelTracked: "true"},
	); err != nil {
		return ctrl.Result{}, fmt.Errorf("listing tracked pods for cleanup: %w", err)
	}

	var cleanupErrs []error
	for i := range podList.Items {
		pod := &podList.Items[i]
		if pod.Annotations[annotationPolicy] != policy.Name {
			continue
		}
		original := pod.DeepCopy()
		removeTrackingAnnotations(pod)
		delete(pod.Annotations, annotationStartupBoostAt)
		delete(pod.Annotations, annotationStartupBoostContainers)
		if err := r.Patch(ctx, pod, client.MergeFrom(original)); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			logger.Error(err, "Failed to clean pod annotations", "pod", pod.Name)
			cleanupErrs = append(cleanupErrs, fmt.Errorf("cleaning pod %s: %w", pod.Name, err))
			continue
		}
		logger.Info("Cleaned tracking annotations from pod", "pod", pod.Name)
	}
	if len(cleanupErrs) > 0 {
		return ctrl.Result{}, errors.Join(cleanupErrs...)
	}

	r.forgetPolicyRuntimeState(policy.Namespace, policy.Name)

	// Each policy has its own savings series. Deleting one must not clear
	// the others in the namespace.
	operatormetrics.SavingsCPU.DeleteLabelValues(policy.Namespace, policy.Name)
	operatormetrics.SavingsMemory.DeleteLabelValues(policy.Namespace, policy.Name)
	operatormetrics.SavingsEstimatedMonthly.DeleteLabelValues(policy.Namespace, policy.Name)
	operatormetrics.ReclaimedRequestCPU.DeleteLabelValues(policy.Namespace, policy.Name)
	operatormetrics.ReclaimedRequestMemory.DeleteLabelValues(policy.Namespace, policy.Name)

	// Remove the finalizer to allow garbage collection.
	patch := client.MergeFrom(policy.DeepCopy())
	controllerutil.RemoveFinalizer(policy, finalizerName)
	if err := r.Patch(ctx, policy, patch); err != nil {
		return ctrl.Result{}, fmt.Errorf("removing finalizer: %w", err)
	}

	logger.Info("Completed deletion cleanup for policy", "policy", policy.Name)
	return ctrl.Result{}, nil
}

// forgetPolicyRuntimeState drops in-memory per-policy maps so a recreate
// does not inherit the previous object's gauges, rate tokens, or blocker
// throttle clock.
func (r *AttunePolicyReconciler) forgetPolicyRuntimeState(namespace, name string) {
	policyKey := namespace + "/" + name
	if prev, ok := r.gaugeKeys.LoadAndDelete(policyKey); ok {
		if keys, ok := prev.([]gaugeKey); ok {
			deleteGaugeKeys(keys)
		}
	}
	r.increaseRates.Delete(policyKey)
	r.confirmMemory.Delete(policyKey)
	r.lastBlockerRefresh.Delete(types.NamespacedName{Namespace: namespace, Name: name})
	if r.oomBumps != nil {
		r.oomBumps.ForgetPolicy(namespace, name)
	}
}

func progressPercent(collected, required int) int {
	if required <= 0 {
		return 0
	}
	pct := collected * 100 / required
	if pct > 99 {
		pct = 99
	}
	return pct
}

// ensureAnnotations returns a non-nil annotations map.
func ensureAnnotations(m map[string]string) map[string]string {
	if m == nil {
		return make(map[string]string)
	}
	return m
}

// specOrDeletePredicate filters out reconcile triggers caused by the
// controller's own status updates and annotation patches. Without this,
// every status update (updateStatusWithRetry) and metadata patch
// (markResizeTime, addFinalizer) produces an Update event that re-enqueues
// the policy, causing 2-3x reconcile amplification per cycle. Only spec
// changes (generation bump) and deletion (DeletionTimestamp set) trigger
// new reconciles. Timer-based requeues bypass predicates entirely.
type specOrDeletePredicate struct {
	predicate.Funcs
}

func (specOrDeletePredicate) Update(e event.UpdateEvent) bool {
	if e.ObjectOld == nil || e.ObjectNew == nil {
		return false
	}
	// Generation change means the spec was modified by a user/webhook.
	if e.ObjectNew.GetGeneration() != e.ObjectOld.GetGeneration() {
		return true
	}
	// DeletionTimestamp was just set: the object is being deleted and the
	// finalizer handler needs to run before Kubernetes can remove it.
	if !e.ObjectNew.GetDeletionTimestamp().IsZero() && e.ObjectOld.GetDeletionTimestamp().IsZero() {
		return true
	}
	return false
}

// SetupWithManager sets up the controller with the Manager.
func (r *AttunePolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	maxConcurrent := r.MaxConcurrentReconciles
	if maxConcurrent <= 0 {
		maxConcurrent = 1
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&attunev1alpha1.AttunePolicy{}, builder.WithPredicates(specOrDeletePredicate{})).
		WithOptions(crcontroller.Options{MaxConcurrentReconciles: maxConcurrent}).
		Complete(r)
}
