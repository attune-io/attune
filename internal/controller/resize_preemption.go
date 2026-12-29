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
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
	"github.com/attune-io/attune/internal/operatormetrics"
	"github.com/attune-io/attune/internal/resize"
	pkgdefaults "github.com/attune-io/attune/pkg/defaults"
)

const (
	annotationResizeConfirmPending    = "attune.io/resize-confirm-pending"
	annotationPreemptionHoldCPUPrefix = "attune.io/resize-preemption-hold-cpu-"
	annotationPreemptionHoldMemPrefix = "attune.io/resize-preemption-hold-memory-"
	reasonResizePreemptionRefused     = "resize_preemption_refused"
	// resizeConfirmSlowLooks is the submitting Get plus two follow-ups.
	// After that, a stuck API waits out the observation period.
	resizeConfirmSlowLooks = 3
)

// errPreemptionNoWrite stops a conflict retry without UpdateResize once
// the pod is no longer Deferred or the request is back at the original.
var errPreemptionNoWrite = errors.New("resize preemption confirm: do not write")

// errConfirmDrop stops a conflict retry and drops the entry. The pod UID
// changed between the confirm Get and the Get that would UpdateResize.
var errConfirmDrop = errors.New("resize confirm: pod uid changed")

type preemptionCtxKey struct{}

// resizeConfirmEntry is one in-flight grow. Quantities live in policy
// status and in confirmMemory. The annotation is only a wake-up list:
// pod status does not enqueue the policy, and a policy editor can patch
// metadata.
type resizeConfirmEntry struct {
	Namespace       string                       `json:"namespace"`
	Name            string                       `json:"name"`
	UID             types.UID                    `json:"uid,omitempty"`
	Container       string                       `json:"container"`
	Workload        string                       `json:"workload"`
	Original        corev1.ResourceRequirements  `json:"original"`
	Target          corev1.ResourceRequirements  `json:"target"`
	PreRaise        *corev1.ResourceRequirements `json:"preRaise,omitempty"`
	AppliedEnvelope *corev1.ResourceRequirements `json:"appliedEnvelope,omitempty"`
	RestartCount    int32                        `json:"restartCount,omitempty"`
	OOMStamp        string                       `json:"oomStamp,omitempty"`
	ResizedAt       time.Time                    `json:"resizedAt"`
	Looks           int                          `json:"looks"`
	Refused         bool                         `json:"refused,omitempty"`
}

// resizeConfirmWake is the annotation JSON. Unknown fields, including
// quantities and workload identity, are ignored.
type resizeConfirmWake struct {
	Namespace string    `json:"namespace"`
	Name      string    `json:"name"`
	UID       types.UID `json:"uid,omitempty"`
	Container string    `json:"container"`
}

type resizeConfirmBatch struct {
	mu      sync.Mutex
	entries []resizeConfirmEntry
}

func (b *resizeConfirmBatch) add(e resizeConfirmEntry) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.entries = append(b.entries, e)
}

func (b *resizeConfirmBatch) list() []resizeConfirmEntry {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]resizeConfirmEntry, len(b.entries))
	copy(out, b.entries)
	return out
}

func (r *AttunePolicyReconciler) contextWithPreemption(ctx context.Context, policy *attunev1alpha1.AttunePolicy) context.Context {
	on := r.schedulerResizePreemptionOn() && !pkgdefaults.AllowResizePreemption(policyUpdate(policy))
	return context.WithValue(ctx, preemptionCtxKey{}, on)
}

func preemptionRefusalFrom(ctx context.Context) bool {
	on, _ := ctx.Value(preemptionCtxKey{}).(bool)
	return on
}

func (r *AttunePolicyReconciler) schedulerResizePreemptionOn() bool {
	return r.Capabilities != nil && r.Capabilities.SchedulerResizePreemption
}

func policyUpdate(policy *attunev1alpha1.AttunePolicy) *attunev1alpha1.UpdateStrategy {
	if policy == nil {
		return nil
	}
	return policy.Spec.UpdateStrategy
}

func podPreemptNever(pod *corev1.Pod) bool {
	return pod != nil && pod.Spec.PreemptionPolicy != nil && *pod.Spec.PreemptionPolicy == corev1.PreemptNever
}

func nodeDisablesResizePreemption(node *corev1.Node) bool {
	return node != nil && node.Spec.PodPreemptionPolicy != nil && len(node.Spec.PodPreemptionPolicy.DisableResizePreemption) > 0
}

// resizePreemptionRefusalApplies is the opt-in gate. An unknown node fails
// closed: we cannot prove preemption is disabled there.
func (r *AttunePolicyReconciler) resizePreemptionRefusalApplies(ctx context.Context, policy *attunev1alpha1.AttunePolicy, pod *corev1.Pod) bool {
	if !r.schedulerResizePreemptionOn() || pkgdefaults.AllowResizePreemption(policyUpdate(policy)) {
		return false
	}
	if podPreemptNever(pod) {
		return false
	}
	if pod == nil || pod.Spec.NodeName == "" {
		return true
	}
	node := r.getNodeForResize(ctx, pod.Spec.NodeName)
	if node == nil || nodeDisablesResizePreemption(node) {
		return node == nil
	}
	return true
}

func preemptionUpperBound(ctx context.Context, pod *corev1.Pod, node *corev1.Node) bool {
	if !preemptionRefusalFrom(ctx) || podPreemptNever(pod) || nodeDisablesResizePreemption(node) {
		return false
	}
	return true
}

func resizeConfirmBlocks(policy *attunev1alpha1.AttunePolicy, pod *corev1.Pod, batch *resizeConfirmBatch) bool {
	return confirmBlocks(context.Background(), nil, policy, pod, batch)
}

func (r *AttunePolicyReconciler) resizeConfirmBlocks(ctx context.Context, policy *attunev1alpha1.AttunePolicy, pod *corev1.Pod, batch *resizeConfirmBatch) bool {
	return confirmBlocks(ctx, r, policy, pod, batch)
}

func confirmBlocks(ctx context.Context, r *AttunePolicyReconciler, policy *attunev1alpha1.AttunePolicy, pod *corev1.Pod, batch *resizeConfirmBatch) bool {
	if pod == nil {
		return false
	}
	if batch != nil {
		for _, e := range batch.list() {
			if e.Namespace == pod.Namespace && e.Name == pod.Name {
				return true
			}
		}
	}
	entries, ok := loadConfirmEntries(ctx, r, policy)
	if !ok {
		// The same rule as shrink: an unreadable record must not start
		// UpdateResize. The Deferred entry may still be on the API.
		return true
	}
	for _, e := range entries {
		if e.Namespace == pod.Namespace && e.Name == pod.Name {
			return true
		}
	}
	return false
}

type resizeCycleKey struct{}

// resizeCycleState is per Reconcile. It records pods that already got a
// container UpdateResize, and a confirm-annotation patch that did not land.
type resizeCycleState struct {
	mu         sync.Mutex
	confirmErr error
	submitted  map[string]*corev1.Pod
}

func withResizeCycle(ctx context.Context) context.Context {
	return context.WithValue(ctx, resizeCycleKey{}, &resizeCycleState{})
}

func resizeCycleFrom(ctx context.Context) *resizeCycleState {
	st, _ := ctx.Value(resizeCycleKey{}).(*resizeCycleState)
	return st
}

func noteResizeSubmitted(ctx context.Context, pod *corev1.Pod) {
	st := resizeCycleFrom(ctx)
	if st == nil || pod == nil || pod.Name == "" {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.submitted == nil {
		st.submitted = map[string]*corev1.Pod{}
	}
	st.submitted[pod.Namespace+"/"+pod.Name] = pod.DeepCopy()
}

func resizeCycleSubmittedPod(ctx context.Context, pod *corev1.Pod) *corev1.Pod {
	st := resizeCycleFrom(ctx)
	if st == nil || pod == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.submitted[pod.Namespace+"/"+pod.Name]
}

// podAfterResize copies pod and overlays the container and envelope
// UpdateResize just wrote. Callers pass that copy to noteResizeSubmitted
// so a later shrink wait does not read the pre-resize object.
func podAfterResize(pod *corev1.Pod, results []resize.ResizeResult) *corev1.Pod {
	if pod == nil {
		return nil
	}
	out := pod.DeepCopy()
	for i := range results {
		res := &results[i]
		if res.Container != "" {
			if c := findContainerByName(out, res.Container); c != nil {
				if copied := res.AppliedContainer.DeepCopy(); copied != nil {
					c.Resources = *copied
				}
			}
		}
		if res.AppliedPodResources != nil {
			out.Spec.Resources = res.AppliedPodResources.DeepCopy()
		}
	}
	return out
}

func noteConfirmStoreErr(ctx context.Context, err error) {
	st := resizeCycleFrom(ctx)
	if st == nil || err == nil {
		return
	}
	st.mu.Lock()
	st.confirmErr = err
	st.mu.Unlock()
}

func resizeCycleErr(ctx context.Context) error {
	st := resizeCycleFrom(ctx)
	if st == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.confirmErr
}

func resizeCycleSubmitted(ctx context.Context) bool {
	st := resizeCycleFrom(ctx)
	if st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return len(st.submitted) > 0
}

// finishConfirmStoreFailure returns the confirm-store error. History and
// ResizeConfirmState are merged onto the stored status. The in-memory
// policy still has a partial Workloads block, so it is not written.
// Successful in-place rows from this cycle are stamped before the return.
func (r *AttunePolicyReconciler) finishConfirmStoreFailure(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	key types.NamespacedName,
	history []attunev1alpha1.ResizeHistoryEntry,
) error {
	err := resizeCycleErr(ctx)
	if err == nil {
		return nil
	}
	if r != nil && policy != nil {
		if statusErr := r.persistConfirmOutcome(ctx, policy, key, history); statusErr != nil {
			return fmt.Errorf("updating status: %w", statusErr)
		}
		// The flush may be the write that first makes a Reverted row durable.
		// Count and refund that pod once, now that a live Get can see it.
		r.observeDurableConfirm(ctx, policy, key)
		if stampErr := r.stampSuccessfulResizeTime(ctx, policy, history); stampErr != nil {
			return fmt.Errorf("marking resize time: %w", stampErr)
		}
	}
	return fmt.Errorf("storing resize confirm: %w", err)
}

// observeDurableConfirm refunds and counts rows the flush just stored.
// A live Get that fails leaves the pending list for the next reconcile.
func (r *AttunePolicyReconciler) observeDurableConfirm(ctx context.Context, policy *attunev1alpha1.AttunePolicy, key types.NamespacedName) {
	if r == nil || policy == nil {
		return
	}
	reader := r.liveReader()
	if reader == nil {
		return
	}
	var live attunev1alpha1.AttunePolicy
	if err := reader.Get(ctx, key, &live); err != nil {
		return
	}
	r.observePendingConfirm(policy, &live)
	r.observePendingRevert(policy, &live)
	if live.Status.ResizeConfirmState == policy.Status.ResizeConfirmState {
		r.rememberConfirm(policy, decodeConfirmState(live.Status.ResizeConfirmState))
	}
}

// persistConfirmOutcome writes only resize history and ResizeConfirmState
// onto the object already stored. Workloads counters and conditions stay
// as they were.
func (r *AttunePolicyReconciler) persistConfirmOutcome(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	key types.NamespacedName,
	history []attunev1alpha1.ResizeHistoryEntry,
) error {
	if r == nil || r.Client == nil || policy == nil {
		return fmt.Errorf("writing resize confirm status: no client")
	}
	wantState := policy.Status.ResizeConfirmState
	add := append([]attunev1alpha1.ResizeHistoryEntry{}, history...)
	// The informer cache can still show the resourceVersion from before
	// writeConfirmStatus. A merge onto that object 409s until the watch
	// catches up, and the success rows never land.
	reader := r.liveReader()
	if reader == nil {
		return fmt.Errorf("writing resize confirm status on %s/%s: no client", policy.Namespace, policy.Name)
	}
	var last error
	for range 3 {
		var stored attunev1alpha1.AttunePolicy
		if err := reader.Get(ctx, key, &stored); err != nil {
			return err
		}
		writeState := wantState
		if !r.refundArmedForConfirmDrop(policy, stored.Status.ResizeConfirmState, writeState) {
			// Dropping the pod without a pending or counted refund loses
			// the per-minute tokens. Leave the stored confirm set in place.
			writeState = stored.Status.ResizeConfirmState
		}
		merged := appendHistory(stored.Status.ResizeHistory, historyRowsNotPresent(stored.Status.ResizeHistory, add), maxHistoryEntries)
		if stored.Status.ResizeConfirmState == writeState && len(historyRowsNotPresent(stored.Status.ResizeHistory, add)) == 0 {
			policy.ResourceVersion = stored.ResourceVersion
			return nil
		}
		stored.Status.ResizeHistory = merged
		stored.Status.ResizeConfirmState = writeState
		if err := r.writeStatusKeepingSpec(ctx, &stored); err != nil {
			last = err
			if apierrors.IsConflict(err) {
				continue
			}
			return err
		}
		policy.ResourceVersion = stored.ResourceVersion
		return nil
	}
	if last == nil {
		last = fmt.Errorf("resize confirm status was not stored on %s/%s", policy.Namespace, policy.Name)
	}
	return last
}

// stampSuccessfulResizeTime sets attune.io/last-resize-time for workloads
// with a successful in-place row in this cycle. Cooldown reads that stamp,
// not status.resizeHistory.
func (r *AttunePolicyReconciler) stampSuccessfulResizeTime(ctx context.Context, policy *attunev1alpha1.AttunePolicy, history []attunev1alpha1.ResizeHistoryEntry) error {
	if r == nil || policy == nil || len(history) == 0 {
		return nil
	}
	seen := map[string]struct{}{}
	var names []string
	for _, h := range history {
		if !isSuccessfulInPlaceHistory(h) || h.Workload == "" {
			continue
		}
		if _, ok := seen[h.Workload]; ok {
			continue
		}
		seen[h.Workload] = struct{}{}
		names = append(names, h.Workload)
	}
	if len(names) == 0 {
		return nil
	}
	return r.markResizeTime(ctx, policy, names...)
}

// observeSubmittedResize runs the one Get after UpdateResize. Success is
// not recorded here. A Deferred increase is reverted before tracking is written.
func (r *AttunePolicyReconciler) observeSubmittedResize(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	pod *corev1.Pod,
	containerRec attunev1alpha1.ContainerRecommendation,
	workloadName string,
	now metav1.Time,
	results []resize.ResizeResult,
	restartCount int32,
	oomStamp string,
	batch *resizeConfirmBatch,
) ([]attunev1alpha1.ResizeHistoryEntry, resizeOutcome) {
	entry := resizeConfirmFromResults(pod, containerRec.Name, workloadName, now, results, restartCount, oomStamp)
	logger := log.FromContext(ctx)
	fresh, err := r.fetchLivePodForResize(ctx, pod)
	if err != nil || fresh == nil {
		logger.Info("resize confirm Get failed; keeping the pending entry", "pod", pod.Name, "error", err)
		entry.Looks = 1
		batch.add(entry)
		return nil, resizeOutcomeConfirmPending
	}
	if resize.IsResizeDeferred(fresh) && requestAboveOriginal(fresh, entry) {
		restored, wrote, revErr := r.revertUnconfirmedGrow(ctx, entry, true)
		if revErr != nil {
			logger.Error(revErr, "Failed to revert deferred grow", "pod", pod.Name, "container", entry.Container)
		}
		if wrote && !restored {
			// The follow-up Get still shows the grow, or the pre-raise
			// envelope is missing. Counting or refunding now, before a
			// live Reverted row exists, lets the next pass do it again.
			entry.Refused = true
			r.writePreemptionHold(ctx, entry)
			entry.Looks = 1
			batch.add(entry)
			return nil, resizeOutcomeConfirmPending
		}
		if wrote && restored {
			entry.Refused = true
			hist := r.recordPreemptionRefused(ctx, policy, entry, now.Time)
			return hist, resizeOutcomeNone
		}
	}
	entry.Looks = 1
	batch.add(entry)
	return nil, resizeOutcomeConfirmPending
}

func resizeConfirmFromResults(
	pod *corev1.Pod,
	container, workload string,
	now metav1.Time,
	results []resize.ResizeResult,
	restartCount int32,
	oomStamp string,
) resizeConfirmEntry {
	entry := resizeConfirmEntry{
		Namespace:    pod.Namespace,
		Name:         pod.Name,
		UID:          pod.UID,
		Container:    container,
		Workload:     workload,
		RestartCount: restartCount,
		OOMStamp:     oomStamp,
		ResizedAt:    now.Time,
	}
	if pod.Spec.Resources != nil {
		entry.PreRaise = pod.Spec.Resources.DeepCopy()
	}
	if len(results) > 0 {
		entry.Original = *results[0].PreResizeContainer.DeepCopy()
		entry.Target = *results[0].AppliedContainer.DeepCopy()
		if results[0].PreRaisePodResources != nil {
			entry.PreRaise = results[0].PreRaisePodResources.DeepCopy()
		}
		if results[0].AppliedPodResources != nil {
			entry.AppliedEnvelope = results[0].AppliedPodResources.DeepCopy()
		}
	}
	if len(entry.Original.Requests) == 0 && pod != nil {
		if c := findContainerByName(pod, container); c != nil {
			entry.Original = *c.Resources.DeepCopy()
		}
	}
	return entry
}

// reconcileResizeConfirm reads pending grows before the cooldown gate.
// It returns history to append and whether a not-Deferred success was recorded.
func (r *AttunePolicyReconciler) reconcileResizeConfirm(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	workloads []client.Object,
) ([]attunev1alpha1.ResizeHistoryEntry, bool) {
	logger := log.FromContext(ctx)
	// One live read covers history, confirm state, and the memory release
	// check. Nothing writes the policy between those uses.
	live, liveErr := r.readLiveConfirmPolicy(ctx, policy)
	if liveErr != nil && !apierrors.IsNotFound(liveErr) {
		logger.Info("resize confirm status is not readable; leaving it unchanged")
		return nil, false
	}
	if live != nil {
		r.observePendingConfirm(policy, live)
		r.observePendingRevert(policy, live)
		r.releaseConfirmMemoryFromLive(policy, live)
	}
	var liveHist []attunev1alpha1.ResizeHistoryEntry
	if live != nil {
		liveHist = live.Status.ResizeHistory
	}
	entries, ok := confirmEntriesFromLiveRead(r, policy, live, liveErr)
	if !ok {
		logger.Info("resize confirm status is not readable; leaving it unchanged")
		return nil, false
	}
	if len(entries) == 0 || r.Clientset == nil {
		return nil, false
	}
	var keep []resizeConfirmEntry
	var history []attunev1alpha1.ResizeHistoryEntry
	var countAfter []resizeConfirmEntry
	var revertAfter []resizeConfirmEntry
	confirmed := false
	for _, entry := range entries {
		entry.Looks++
		if !confirmEntryInPolicyNamespace(policy, entry) {
			continue
		}
		fresh, err := r.Clientset.CoreV1().Pods(entry.Namespace).Get(ctx, entry.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			logger.Error(err, "resize confirm Get failed", "pod", entry.Name, "namespace", entry.Namespace)
			keep = append(keep, entry)
			continue
		}
		if !r.confirmEntryMatchesPod(entry, fresh, workloads) {
			continue
		}
		if !r.resizePreemptionRefusalApplies(ctx, policy, fresh) {
			// Opt-in, PreemptNever, and a node that disables resize
			// preemption do not revert. Success is only an exact target
			// after Deferred clears. A settled mismatch stays until the
			// pre-raise baseline is visible on a clientset Get.
			deferred := resize.IsResizeDeferred(fresh)
			if !deferred && requestMatchesTarget(fresh, entry) {
				if r.recordConfirmSuccess(ctx, policy, fresh, entry, &history, liveHist, &countAfter) {
					confirmed = true
					continue
				}
				keep = append(keep, entry)
				continue
			}
			if deferred || resize.ResizeApplyOutstanding(fresh) {
				keep = append(keep, entry)
				continue
			}
			if !r.baselineReadyToDrop(ctx, fresh, entry) {
				keep = append(keep, entry)
				continue
			}
			continue
		}
		if !requestAboveOriginal(fresh, entry) {
			dropped, _, finErr := r.finishPreemptionEnvelope(ctx, entry)
			if errors.Is(finErr, errConfirmDrop) {
				continue
			}
			// The container is back at the original. Queue the Reverted row
			// even when this pass is the UpdateResize that fixes the
			// envelope. A request below the original does not match.
			if dropped && containerAtOriginal(fresh, entry) {
				r.queueRevertHistory(policy, entry, &history, &revertAfter)
			}
			if dropped {
				continue
			}
			keep = append(keep, entry)
			continue
		}
		deferred := resize.IsResizeDeferred(fresh)
		if !deferred && requestMatchesTarget(fresh, entry) {
			if r.recordConfirmSuccess(ctx, policy, fresh, entry, &history, liveHist, &countAfter) {
				confirmed = true
				continue
			}
			keep = append(keep, entry)
			continue
		}
		// InProgress is not a safe time to write or to drop the guard.
		// A settled request that is not the applied target is not reverted.
		// It stays until the pre-raise baseline is visible, then it is dropped.
		if !deferred && resize.ResizeApplyOutstanding(fresh) {
			keep = append(keep, entry)
			continue
		}
		if !deferred {
			if !r.baselineReadyToDrop(ctx, fresh, entry) {
				keep = append(keep, entry)
			}
			continue
		}
		restored, wrote, revErr := r.revertUnconfirmedGrow(ctx, entry, true)
		if errors.Is(revErr, errConfirmDrop) {
			continue
		}
		if revErr != nil {
			logger.Error(revErr, "Failed to revert unconfirmed grow", "pod", entry.Name)
			keep = append(keep, entry)
			continue
		}
		if wrote {
			r.writePreemptionHold(ctx, entry)
		}
		if restored {
			r.queueRevertHistory(policy, entry, &history, &revertAfter)
			continue
		}
		keep = append(keep, entry)
	}
	if len(history) > 0 {
		policy.Status.ResizeHistory = appendHistory(policy.Status.ResizeHistory, historyRowsNotPresent(policy.Status.ResizeHistory, history), maxHistoryEntries)
	}
	if err := r.writeResizeConfirmEntries(ctx, policy, keep, countAfter, revertAfter); err != nil {
		logger.Error(err, "Failed to update resize confirm annotation")
		noteConfirmStoreErr(ctx, err)
	}
	return history, confirmed
}

func confirmEntryInPolicyNamespace(policy *attunev1alpha1.AttunePolicy, entry resizeConfirmEntry) bool {
	return policy != nil && entry.Namespace == policy.Namespace && entry.Name != "" && entry.Container != ""
}

func (r *AttunePolicyReconciler) confirmEntryMatchesPod(entry resizeConfirmEntry, pod *corev1.Pod, workloads []client.Object) bool {
	if pod == nil || pod.Namespace != entry.Namespace || pod.Name != entry.Name {
		return false
	}
	if pod.UID != entry.UID {
		return false
	}
	return r.podSelectedByWorkloads(pod, workloads)
}

func (r *AttunePolicyReconciler) podSelectedByWorkloads(pod *corev1.Pod, workloads []client.Object) bool {
	if pod == nil {
		return false
	}
	for _, w := range workloads {
		if w == nil {
			continue
		}
		if ns := w.GetNamespace(); ns != "" && ns != pod.Namespace {
			continue
		}
		sel, err := r.podSelector(w)
		if err != nil || sel == nil || sel.Empty() {
			continue
		}
		if sel.Matches(labels.Set(pod.Labels)) {
			return true
		}
	}
	return false
}

func (r *AttunePolicyReconciler) recordConfirmSuccess(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	fresh *corev1.Pod,
	entry resizeConfirmEntry,
	history *[]attunev1alpha1.ResizeHistoryEntry,
	liveHist []attunev1alpha1.ResizeHistoryEntry,
	countAfter *[]resizeConfirmEntry,
) bool {
	if !confirmTrackingPresent(fresh, entry.Container, entry.ResizedAt) {
		if err := r.writeConfirmTracking(ctx, policy, entry); err != nil {
			log.FromContext(ctx).Error(err, "resize confirm success tracking failed", "pod", entry.Name)
			return false
		}
	}
	prev, prevWL := resizeStamp(policy, entry.Workload)
	if err := r.markResizeTime(ctx, policy, entry.Workload); err != nil {
		log.FromContext(ctx).Error(err, "Failed to stamp last-resize-time after resize confirm", "workload", entry.Workload)
		restoreResizeStamp(policy, entry.Workload, prev, prevWL)
		return false
	}
	// History is stored with the confirm deletion. The counter waits until a
	// live Get shows that row, so a failed status write cannot count twice.
	if !historyHasConfirmSuccess(policy.Status.ResizeHistory, entry) {
		rows := preemptionSuccessHistory(metav1.NewTime(entry.ResizedAt), entry)
		*history = append(*history, rows...)
	}
	if !historyHasConfirmSuccess(liveHist, entry) {
		*countAfter = append(*countAfter, entry)
	}
	// Canary phase is status. It has to ride the same write as the history.
	r.startCanaryWatch(policy, entry.Name, entry.Workload)
	return true
}

// observePendingConfirm increments Success only for rows a live Get shows.
// Rows that are not visible yet stay pending so a retry does not count them
// twice and a missed read can count them once the history is durable.
func (r *AttunePolicyReconciler) observePendingConfirm(policy, live *attunev1alpha1.AttunePolicy) {
	if r == nil || policy == nil || live == nil {
		return
	}
	mem, ok := confirmMemoryRecord(r, policy)
	if !ok || len(mem.pending) == 0 {
		return
	}
	var left []resizeConfirmEntry
	for _, entry := range mem.pending {
		if !historyHasConfirmSuccess(live.Status.ResizeHistory, entry) {
			left = append(left, entry)
			continue
		}
		for _, res := range []string{"cpu", "memory"} {
			operatormetrics.ResizeTotal.WithLabelValues(entry.Namespace, entry.Workload, res, "success").Inc()
		}
		if r.Recorder != nil {
			r.Recorder.Eventf(policy, nil, corev1.EventTypeNormal, "Resized", "resize",
				"Resized %s/%s after the kubelet accepted the deferred check", entry.Workload, entry.Container)
		}
	}
	mem.pending = left
	r.confirmMemory.Store(policy.Namespace+"/"+policy.Name, mem)
}

// queueRevertHistory adds the Reverted pair to the status write that removes
// the confirm entry. The refused counter and the rate refund wait until a
// live Get shows that row.
func (r *AttunePolicyReconciler) queueRevertHistory(
	policy *attunev1alpha1.AttunePolicy,
	entry resizeConfirmEntry,
	history *[]attunev1alpha1.ResizeHistoryEntry,
	revertAfter *[]resizeConfirmEntry,
) {
	if history == nil || revertAfter == nil {
		return
	}
	if !historyHasConfirmRevert(policy.Status.ResizeHistory, entry) && !historyHasConfirmRevert(*history, entry) {
		rows := preemptionRevertedHistory(metav1.NewTime(entry.ResizedAt), entry)
		*history = append(*history, rows...)
	}
	// History rows have no pod name. A sibling with the same from/to still
	// needs its own refund. Skip a pod that was already counted.
	if pendingConfirmHas(*revertAfter, entry) || r.revertAlreadyCounted(policy, entry) {
		return
	}
	*revertAfter = append(*revertAfter, entry)
}

// observePendingRevert counts a refused revert once the live history shows it.
func (r *AttunePolicyReconciler) observePendingRevert(policy, live *attunev1alpha1.AttunePolicy) {
	if r == nil || policy == nil || live == nil {
		return
	}
	mem, ok := confirmMemoryRecord(r, policy)
	if !ok || len(mem.pendingRevert) == 0 {
		return
	}
	var left []resizeConfirmEntry
	for _, entry := range mem.pendingRevert {
		if !historyHasConfirmRevert(live.Status.ResizeHistory, entry) {
			left = append(left, entry)
			continue
		}
		if pendingConfirmHas(mem.countedRevert, entry) {
			continue
		}
		operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name).Inc()
		for _, res := range []string{"cpu", "memory"} {
			operatormetrics.ResizeTotal.WithLabelValues(entry.Namespace, entry.Workload, res, "reverted").Inc()
		}
		if r.Recorder != nil {
			r.Recorder.Eventf(policy, nil, corev1.EventTypeWarning, "ResizePreemptionRefused", "resize",
				"Reverted the increase on %s/%s because a Deferred resize can evict lower-priority pods. Set updateStrategy.allowResizePreemption: true to leave it in place.",
				entry.Name, entry.Container)
		}
		r.refundPreemptionRate(policy, entry)
		mem.countedRevert = append(mem.countedRevert, entry)
	}
	mem.pendingRevert = left
	r.confirmMemory.Store(policy.Namespace+"/"+policy.Name, mem)
}

func (r *AttunePolicyReconciler) revertAlreadyCounted(policy *attunev1alpha1.AttunePolicy, entry resizeConfirmEntry) bool {
	mem, ok := confirmMemoryRecord(r, policy)
	if !ok {
		return false
	}
	return pendingConfirmHas(mem.countedRevert, entry)
}

// armConfirmPending remembers the keep list and the pods whose counters
// wait for a durable history row. notePendingRevert no-ops without this.
func (r *AttunePolicyReconciler) armConfirmPending(policy *attunev1alpha1.AttunePolicy, entries, countAfter, revertAfter []resizeConfirmEntry) {
	r.rememberConfirm(policy, entries)
	r.notePendingConfirm(policy, countAfter)
	r.notePendingRevert(policy, revertAfter)
}

func (r *AttunePolicyReconciler) revertRefundArmed(policy *attunev1alpha1.AttunePolicy, entry resizeConfirmEntry) bool {
	mem, ok := confirmMemoryRecord(r, policy)
	if !ok {
		return false
	}
	return pendingConfirmHas(mem.pendingRevert, entry) || pendingConfirmHas(mem.countedRevert, entry)
}

// refundArmedForConfirmDrop reports whether every pod wantState removes is
// already queued for a one-time refund or has been refunded.
func (r *AttunePolicyReconciler) refundArmedForConfirmDrop(policy *attunev1alpha1.AttunePolicy, storedState, wantState string) bool {
	if storedState == wantState {
		return true
	}
	want := decodeConfirmState(wantState)
	for _, old := range decodeConfirmState(storedState) {
		if confirmListHasPod(want, old) {
			continue
		}
		if !r.revertRefundArmed(policy, old) {
			return false
		}
	}
	return true
}

func decodeConfirmState(state string) []resizeConfirmEntry {
	if state == "" {
		return nil
	}
	var entries []resizeConfirmEntry
	if err := json.Unmarshal([]byte(state), &entries); err != nil {
		return nil
	}
	return entries
}

func confirmListHasPod(entries []resizeConfirmEntry, entry resizeConfirmEntry) bool {
	for _, got := range entries {
		if got.Namespace == entry.Namespace && got.Name == entry.Name && got.UID == entry.UID && got.Container == entry.Container {
			return true
		}
	}
	return false
}

func confirmTrackingPresent(pod *corev1.Pod, container string, resizedAt time.Time) bool {
	if pod == nil || pod.Annotations == nil || resizedAt.IsZero() {
		return false
	}
	if pod.Annotations[annotationResizedAt] != resizedAt.UTC().Format(time.RFC3339) {
		return false
	}
	return pod.Annotations[annotationOriginalCPUPrefix+container] != "" ||
		pod.Annotations[annotationOriginalMemoryPrefix+container] != ""
}

// baselineReadyToDrop reports whether a settled mismatch can leave the
// confirm set. An existing marker is enough when at least one of CPU or
// memory parses. It is not rewritten, and it does not have to equal
// PreRaise. A missing marker is stamped from PreRaise. That drop waits
// until a clientset Get shows the CPU and memory quantities PreRaise had.
// A patch error, an unparsable marker, or a nil pre-raise with no marker
// keeps the entry. Hugepages are not compared.
func (r *AttunePolicyReconciler) baselineReadyToDrop(ctx context.Context, pod *corev1.Pod, entry resizeConfirmEntry) bool {
	if r == nil || r.Clientset == nil || pod == nil || pod.Name == "" {
		return false
	}
	fresh, err := r.Clientset.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
	if err != nil || fresh == nil {
		return false
	}
	// An existing marker that parses at least one of CPU or memory is enough.
	// Do not rewrite it, and do not require the other resource.
	if baselineResourcesReady(fresh, nil) {
		return true
	}
	if fresh.Annotations[resize.AnnotationEnvelopeBaseline] != "" || entry.PreRaise == nil {
		return false
	}
	// Stamp a copy. A failed patch must not leave the pre-raise baseline
	// on the object Get returned.
	stamped := fresh.DeepCopy()
	resize.StampEnvelopeBaseline(stamped, entry.PreRaise)
	if err := r.patchEnvelopeAnnotations(ctx, stamped); err != nil {
		log.FromContext(ctx).Error(err, "Failed to stamp pre-raise baseline before dropping resize confirm", "pod", pod.Name)
		return false
	}
	seen, err := r.Clientset.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
	if err != nil || seen == nil {
		return false
	}
	return baselineResourcesReady(seen, entry.PreRaise)
}

// baselineResourcesReady reports whether a baseline marker can release a
// confirm entry. It is ready when at least one of CPU or memory is present
// and every present CPU or memory quantity parses. pre, when set, also
// requires the marker to show each CPU or memory quantity pre has. Keys pre
// does not have, including hugepages, are ignored.
func baselineResourcesReady(pod *corev1.Pod, pre *corev1.ResourceRequirements) bool {
	if pod == nil || pod.Annotations[resize.AnnotationEnvelopeBaseline] == "" {
		return false
	}
	got, err := resize.ParseEnvelopeBaseline(pod.Annotations)
	if err != nil || got == nil || !hasCPUOrMemory(got) {
		return false
	}
	if pre == nil {
		return true
	}
	return qtyEqualIfSet(got.Requests, pre.Requests, corev1.ResourceCPU) &&
		qtyEqualIfSet(got.Requests, pre.Requests, corev1.ResourceMemory) &&
		qtyEqualIfSet(got.Limits, pre.Limits, corev1.ResourceCPU) &&
		qtyEqualIfSet(got.Limits, pre.Limits, corev1.ResourceMemory)
}

func hasCPUOrMemory(req *corev1.ResourceRequirements) bool {
	if req == nil {
		return false
	}
	for _, res := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		if _, ok := req.Requests[res]; ok {
			return true
		}
		if _, ok := req.Limits[res]; ok {
			return true
		}
	}
	return false
}

func qtyEqualIfSet(got, want corev1.ResourceList, res corev1.ResourceName) bool {
	wq, wok := want[res]
	if !wok {
		return true
	}
	gq, gok := got[res]
	if !gok {
		return false
	}
	return gq.Equal(wq)
}

func (r *AttunePolicyReconciler) writeConfirmTracking(ctx context.Context, policy *attunev1alpha1.AttunePolicy, entry resizeConfirmEntry) error {
	synth := syntheticConfirmPod(entry)
	rec := attunev1alpha1.ContainerRecommendation{Name: entry.Container}
	ctx = withAppliedEnvelope(ctx, entry.AppliedEnvelope)
	_, err := r.writeResizeTracking(ctx, synth, rec, policy.Name, entry.Workload, metav1.NewTime(entry.ResizedAt), entry.RestartCount, entry.OOMStamp)
	return err
}

func resizeStamp(policy *attunev1alpha1.AttunePolicy, workload string) (string, string) {
	if policy == nil || policy.Annotations == nil {
		return "", ""
	}
	return policy.Annotations[lastResizeAnnotation], policy.Annotations[lastResizeAnnotationKey(workload)]
}

func restoreResizeStamp(policy *attunev1alpha1.AttunePolicy, workload, prev, prevWL string) {
	if policy.Annotations == nil {
		policy.Annotations = map[string]string{}
	}
	restoreAnn(policy.Annotations, lastResizeAnnotation, prev)
	if workload != "" {
		restoreAnn(policy.Annotations, lastResizeAnnotationKey(workload), prevWL)
	}
}

func restoreAnn(anns map[string]string, key, prev string) {
	if prev == "" {
		delete(anns, key)
		return
	}
	anns[key] = prev
}

func syntheticConfirmPod(entry resizeConfirmEntry) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      entry.Name,
			Namespace: entry.Namespace,
			UID:       entry.UID,
		},
		Spec: corev1.PodSpec{
			Resources: entry.PreRaise.DeepCopy(),
			Containers: []corev1.Container{{
				Name:      entry.Container,
				Resources: *entry.Original.DeepCopy(),
			}},
		},
	}
	return pod
}

func (r *AttunePolicyReconciler) revertUnconfirmedGrow(ctx context.Context, entry resizeConfirmEntry, requireDeferred bool) (restored, wrote bool, err error) {
	var intended *corev1.ResourceRequirements
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh, getErr := r.Clientset.CoreV1().Pods(entry.Namespace).Get(ctx, entry.Name, metav1.GetOptions{})
		if getErr != nil {
			return getErr
		}
		if fresh.UID != entry.UID {
			return errConfirmDrop
		}
		if !requestAboveOriginal(fresh, entry) {
			return errPreemptionNoWrite
		}
		if requireDeferred && !resize.IsResizeDeferred(fresh) {
			return errPreemptionNoWrite
		}
		if !requireDeferred && !resize.IsResizeDeferred(fresh) && requestMatchesTarget(fresh, entry) {
			return errPreemptionNoWrite
		}
		updated := fresh.DeepCopy()
		if c := findContainerByName(updated, entry.Container); c != nil {
			c.Resources = *entry.Original.DeepCopy()
		}
		intended = envelopeForPreemptionRevert(entry)
		if intended != nil {
			updated.Spec.Resources = intended
		}
		_, updateErr := r.Clientset.CoreV1().Pods(entry.Namespace).UpdateResize(ctx, entry.Name, updated, metav1.UpdateOptions{})
		return updateErr
	})
	if errors.Is(err, errConfirmDrop) {
		return false, false, errConfirmDrop
	}
	if errors.Is(err, errPreemptionNoWrite) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	fresh, getErr := r.Clientset.CoreV1().Pods(entry.Namespace).Get(ctx, entry.Name, metav1.GetOptions{})
	if getErr != nil {
		return false, true, getErr
	}
	restored = !requestAboveOriginal(fresh, entry) && (intended == nil || envelopeEqual(fresh.Spec.Resources, intended))
	return restored, true, nil
}

// finishPreemptionEnvelope writes the saved envelope once the container
// request is already back. It drops the confirm only after that write is
// visible. It does not record Success.
func (r *AttunePolicyReconciler) finishPreemptionEnvelope(ctx context.Context, entry resizeConfirmEntry) (dropped bool, updated bool, err error) {
	var intended *corev1.ResourceRequirements
	var wrote bool
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh, getErr := r.Clientset.CoreV1().Pods(entry.Namespace).Get(ctx, entry.Name, metav1.GetOptions{})
		if getErr != nil {
			return getErr
		}
		if fresh.UID != entry.UID {
			return errConfirmDrop
		}
		if requestAboveOriginal(fresh, entry) {
			return errPreemptionNoWrite
		}
		intended = envelopeForPreemptionRevert(entry)
		if intended == nil || envelopeEqual(fresh.Spec.Resources, intended) {
			return nil
		}
		pod := fresh.DeepCopy()
		pod.Spec.Resources = intended
		_, updateErr := r.Clientset.CoreV1().Pods(entry.Namespace).UpdateResize(ctx, entry.Name, pod, metav1.UpdateOptions{})
		if updateErr != nil {
			return updateErr
		}
		wrote = true
		return nil
	})
	if errors.Is(err, errConfirmDrop) {
		return false, false, errConfirmDrop
	}
	if errors.Is(err, errPreemptionNoWrite) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	fresh, getErr := r.Clientset.CoreV1().Pods(entry.Namespace).Get(ctx, entry.Name, metav1.GetOptions{})
	if getErr != nil {
		return false, wrote, getErr
	}
	if fresh.UID != entry.UID {
		return false, wrote, errConfirmDrop
	}
	return !requestAboveOriginal(fresh, entry) && (intended == nil || envelopeEqual(fresh.Spec.Resources, intended)), wrote, nil
}

func containerAtOriginal(pod *corev1.Pod, entry resizeConfirmEntry) bool {
	c := findContainerByName(pod, entry.Container)
	if c == nil {
		return false
	}
	return quantityMatch(c.Resources.Requests, entry.Original.Requests, corev1.ResourceCPU) &&
		quantityMatch(c.Resources.Requests, entry.Original.Requests, corev1.ResourceMemory)
}

// envelopeForPreemptionRevert returns a copy of the saved pre-raise
// envelope. It does not read pod annotations. A namespace editor can set
// those quantity keys at or below PreRaise while they still cover the
// live container requests.
func envelopeForPreemptionRevert(entry resizeConfirmEntry) *corev1.ResourceRequirements {
	if entry.PreRaise == nil {
		return nil
	}
	return entry.PreRaise.DeepCopy()
}

func (r *AttunePolicyReconciler) recordPreemptionRefused(
	ctx context.Context,
	policy *attunev1alpha1.AttunePolicy,
	entry resizeConfirmEntry,
	now time.Time,
) []attunev1alpha1.ResizeHistoryEntry {
	logger := log.FromContext(ctx)
	logger.Info("reverted deferred grow that can preempt other pods",
		"pod", entry.Name, "namespace", entry.Namespace, "container", entry.Container)
	operatormetrics.ResizePreemptionRefusedTotal.WithLabelValues(policy.Namespace, policy.Name).Inc()
	if r.Recorder != nil {
		r.Recorder.Eventf(policy, nil, corev1.EventTypeWarning, "ResizePreemptionRefused", "resize",
			"Reverted the increase on %s/%s because a Deferred resize can evict lower-priority pods. Set updateStrategy.allowResizePreemption: true to leave it in place.",
			entry.Name, entry.Container)
	}
	r.writePreemptionHold(ctx, entry)
	for _, res := range []string{"cpu", "memory"} {
		operatormetrics.ResizeTotal.WithLabelValues(entry.Namespace, entry.Workload, res, "reverted").Inc()
	}
	return preemptionRevertedHistory(metav1.NewTime(now), entry)
}

func (r *AttunePolicyReconciler) writePreemptionHold(ctx context.Context, entry resizeConfirmEntry) {
	anns := map[string]any{}
	if q, ok := grownRequest(entry, corev1.ResourceCPU); ok {
		anns[preemptionHoldKey(annotationPreemptionHoldCPUPrefix, entry.Container)] = q.String()
	}
	if q, ok := grownRequest(entry, corev1.ResourceMemory); ok {
		anns[preemptionHoldKey(annotationPreemptionHoldMemPrefix, entry.Container)] = q.String()
	}
	if len(anns) == 0 {
		return
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: entry.Name, Namespace: entry.Namespace}}
	if err := r.patchMergeAnnotations(ctx, pod, anns); err != nil {
		log.FromContext(ctx).Error(err, "Failed to write resize preemption hold", "pod", entry.Name)
	}
}

func grownRequest(entry resizeConfirmEntry, res corev1.ResourceName) (resource.Quantity, bool) {
	tq, tok := entry.Target.Requests[res]
	if !tok {
		return resource.Quantity{}, false
	}
	oq, ook := entry.Original.Requests[res]
	if !ook {
		return tq, tq.Sign() > 0
	}
	if tq.Cmp(oq) <= 0 {
		return resource.Quantity{}, false
	}
	return tq, true
}

func preemptionHoldKey(prefix, container string) string {
	return prefix + container
}

func (r *AttunePolicyReconciler) clearPreemptionHold(ctx context.Context, pod *corev1.Pod, container string) {
	if pod == nil {
		return
	}
	cpuKey := preemptionHoldKey(annotationPreemptionHoldCPUPrefix, container)
	memKey := preemptionHoldKey(annotationPreemptionHoldMemPrefix, container)
	err := r.patchMergeAnnotations(ctx, pod, map[string]any{
		cpuKey: nil,
		memKey: nil,
	})
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to clear resize preemption hold", "pod", pod.Name)
		return
	}
	if pod.Annotations != nil {
		delete(pod.Annotations, cpuKey)
		delete(pod.Annotations, memKey)
	}
}

func (r *AttunePolicyReconciler) refundPreemptionRate(policy *attunev1alpha1.AttunePolicy, entry resizeConfirmEntry) {
	bucket := r.sharedIncreaseRateBucket(policy)
	if bucket == nil {
		return
	}
	cpu := requestGrowth(entry.Original.Requests, entry.Target.Requests, corev1.ResourceCPU)
	mem := requestGrowth(entry.Original.Requests, entry.Target.Requests, corev1.ResourceMemory)
	if cpu == 0 && mem == 0 {
		return
	}
	bucket.refund(cpu, mem)
}

func requestGrowth(from, to corev1.ResourceList, res corev1.ResourceName) int64 {
	tq, tok := to[res]
	if !tok {
		return 0
	}
	var delta int64
	fq, fok := from[res]
	if res == corev1.ResourceMemory {
		base := int64(0)
		if fok {
			base = fq.Value()
		}
		delta = tq.Value() - base
	} else {
		base := int64(0)
		if fok {
			base = fq.MilliValue()
		}
		delta = tq.MilliValue() - base
	}
	if delta < 0 {
		return 0
	}
	return delta
}

func (r *AttunePolicyReconciler) storeResizeConfirmBatch(ctx context.Context, policy *attunev1alpha1.AttunePolicy, batch *resizeConfirmBatch) error {
	added := batch.list()
	if len(added) == 0 {
		return nil
	}
	existing, ok := loadConfirmEntries(ctx, r, policy)
	if !ok {
		return fmt.Errorf("reading resize confirm on %s/%s", policy.Namespace, policy.Name)
	}
	merged := mergeResizeConfirm(existing, added)
	return r.writeResizeConfirmEntries(ctx, policy, merged, nil, nil)
}

func mergeResizeConfirm(existing, added []resizeConfirmEntry) []resizeConfirmEntry {
	out := append([]resizeConfirmEntry{}, existing...)
	for _, e := range added {
		replaced := false
		for i := range out {
			if out[i].Namespace == e.Namespace && out[i].Name == e.Name && out[i].Container == e.Container {
				out[i] = e
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, e)
		}
	}
	return out
}

func (r *AttunePolicyReconciler) writeResizeConfirmEntries(ctx context.Context, policy *attunev1alpha1.AttunePolicy, entries, countAfter, revertAfter []resizeConfirmEntry) error {
	if policy == nil {
		return fmt.Errorf("writing resize confirm: no policy")
	}
	if policy.Annotations == nil {
		policy.Annotations = map[string]string{}
	}
	var state string
	if len(entries) > 0 {
		encoded, err := json.Marshal(entries)
		if err != nil {
			return err
		}
		state = string(encoded)
	}
	prevState := policy.Status.ResizeConfirmState
	policy.Status.ResizeConfirmState = state
	if r.Client == nil {
		return fmt.Errorf("writing resize confirm on %s/%s: no client", policy.Namespace, policy.Name)
	}
	// Status is the durable record. Do not patch the wake list until a
	// live Get shows this JSON. A crash after the annotation and before
	// status would otherwise drop the Deferred grow.
	if err := r.writeConfirmStatus(ctx, policy); err != nil {
		// The API still has prevState. Keep those entries in memory so a
		// retry can see the pod, and arm the refund for the flush.
		r.rememberConfirm(policy, decodeConfirmState(prevState))
		r.notePendingConfirm(policy, countAfter)
		r.notePendingRevert(policy, revertAfter)
		return fmt.Errorf("writing resize confirm status on %s/%s: %w", policy.Namespace, policy.Name, err)
	}
	reader := r.liveReader()
	var got attunev1alpha1.AttunePolicy
	if err := reader.Get(ctx, client.ObjectKeyFromObject(policy), &got); err != nil {
		// The update was accepted. Keep that record, and count Success
		// only after a later live Get shows the history row.
		r.armConfirmPending(policy, entries, countAfter, revertAfter)
		return fmt.Errorf("reading resize confirm status on %s/%s: %w", policy.Namespace, policy.Name, err)
	}
	if !confirmStatusStored(policy, &got) {
		r.armConfirmPending(policy, entries, countAfter, revertAfter)
		return fmt.Errorf("resize confirm status was not stored on %s/%s", policy.Namespace, policy.Name)
	}
	// Keep memory until a later live read in reconcile shows this status.
	// The wake-list patch can still fail after this point.
	r.armConfirmPending(policy, entries, countAfter, revertAfter)
	r.observePendingConfirm(policy, &got)
	r.observePendingRevert(policy, &got)

	wakes := confirmWakes(entries)
	var raw any
	if len(wakes) == 0 {
		delete(policy.Annotations, annotationResizeConfirmPending)
		raw = nil
	} else {
		encoded, err := json.Marshal(wakes)
		if err != nil {
			return err
		}
		policy.Annotations[annotationResizeConfirmPending] = string(encoded)
		raw = string(encoded)
	}
	payload, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]any{annotationResizeConfirmPending: raw},
		},
	})
	if err != nil {
		return err
	}
	toPatch := policy.DeepCopy()
	var last error
	for range 3 {
		if err := r.Patch(ctx, toPatch, client.RawPatch(types.MergePatchType, payload)); err != nil {
			last = err
			continue
		}
		var stored attunev1alpha1.AttunePolicy
		if err := reader.Get(ctx, client.ObjectKeyFromObject(policy), &stored); err != nil {
			last = err
			continue
		}
		if confirmAnnotationStored(policy, &stored) {
			policy.ResourceVersion = stored.ResourceVersion
			return nil
		}
		last = fmt.Errorf("resize confirm annotation was not stored on %s/%s", policy.Namespace, policy.Name)
	}
	if last == nil {
		last = fmt.Errorf("resize confirm annotation was not stored on %s/%s", policy.Namespace, policy.Name)
	}
	return last
}

// writeConfirmStatus merges history and ResizeConfirmState onto the live
// object. Reconcile has already replaced Workloads, and Pending, Deferred,
// and Infeasible are still zero. A failed wake-list patch returns before
// those counts are filled, so this write must leave the stored values.
func (r *AttunePolicyReconciler) writeConfirmStatus(ctx context.Context, policy *attunev1alpha1.AttunePolicy) error {
	if r == nil || r.Client == nil || policy == nil {
		return fmt.Errorf("writing resize confirm status: no client")
	}
	state := policy.Status.ResizeConfirmState
	hist := append([]attunev1alpha1.ResizeHistoryEntry(nil), policy.Status.ResizeHistory...)
	reader := r.liveReader()
	if reader == nil {
		return fmt.Errorf("writing resize confirm status on %s/%s: no client", policy.Namespace, policy.Name)
	}
	var last error
	for range 3 {
		var stored attunev1alpha1.AttunePolicy
		if err := reader.Get(ctx, client.ObjectKeyFromObject(policy), &stored); err != nil {
			return err
		}
		missing := historyRowsNotPresent(stored.Status.ResizeHistory, hist)
		if stored.Status.ResizeConfirmState == state && len(missing) == 0 {
			policy.ResourceVersion = stored.ResourceVersion
			return nil
		}
		stored.Status.ResizeHistory = appendHistory(stored.Status.ResizeHistory, missing, maxHistoryEntries)
		stored.Status.ResizeConfirmState = state
		if err := r.writeStatusKeepingSpec(ctx, &stored); err != nil {
			last = err
			if apierrors.IsConflict(err) {
				continue
			}
			return err
		}
		// The reconcile object is still filling Workloads. Copying the
		// stored status back would replace that block.
		policy.ResourceVersion = stored.ResourceVersion
		return nil
	}
	if last == nil {
		last = fmt.Errorf("resize confirm status was not stored on %s/%s", policy.Namespace, policy.Name)
	}
	return last
}

func confirmAnnotationStored(want, got *attunev1alpha1.AttunePolicy) bool {
	return confirmAnn(want, annotationResizeConfirmPending) == confirmAnn(got, annotationResizeConfirmPending)
}

func confirmStatusStored(want, got *attunev1alpha1.AttunePolicy) bool {
	if want == nil || got == nil {
		return false
	}
	return want.Status.ResizeConfirmState == got.Status.ResizeConfirmState
}

func confirmAnn(obj *attunev1alpha1.AttunePolicy, key string) string {
	if obj == nil || obj.Annotations == nil {
		return ""
	}
	return obj.Annotations[key]
}

func decodeResizeConfirm(policy *attunev1alpha1.AttunePolicy) ([]resizeConfirmEntry, bool) {
	return loadConfirmEntries(context.Background(), nil, policy)
}

func loadConfirmEntries(ctx context.Context, r *AttunePolicyReconciler, policy *attunev1alpha1.AttunePolicy) ([]resizeConfirmEntry, bool) {
	// Memory, when set, is the record not yet confirmed by a later live
	// read. A failed live Get must not fall back to the informer cache:
	// that copy can still hold a confirm state the API has already cleared.
	if mem, ok := confirmMemoryRecord(r, policy); ok {
		return cloneConfirmEntries(mem.entries), true
	}
	live, err := livePolicyStatus(ctx, r, policy)
	if err != nil {
		// A missing policy is not a stale cache. Any other live-read
		// failure must not copy the informer object back.
		if apierrors.IsNotFound(err) {
			return cloneConfirmEntries(decodeConfirmStatus(policy)), true
		}
		return nil, false
	}
	if live != nil {
		return cloneConfirmEntries(decodeConfirmStatus(live)), true
	}
	return cloneConfirmEntries(decodeConfirmStatus(policy)), true
}

func livePolicyStatus(ctx context.Context, r *AttunePolicyReconciler, policy *attunev1alpha1.AttunePolicy) (*attunev1alpha1.AttunePolicy, error) {
	if r == nil || policy == nil {
		return nil, nil
	}
	reader := r.liveReader()
	if reader == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var live attunev1alpha1.AttunePolicy
	if err := reader.Get(ctx, client.ObjectKeyFromObject(policy), &live); err != nil {
		return nil, err
	}
	return &live, nil
}

func decodeConfirmStatus(policy *attunev1alpha1.AttunePolicy) []resizeConfirmEntry {
	if policy == nil || policy.Status.ResizeConfirmState == "" {
		return nil
	}
	var entries []resizeConfirmEntry
	if err := json.Unmarshal([]byte(policy.Status.ResizeConfirmState), &entries); err != nil {
		return nil
	}
	return entries
}

func confirmWakes(entries []resizeConfirmEntry) []resizeConfirmWake {
	out := make([]resizeConfirmWake, 0, len(entries))
	for _, e := range entries {
		out = append(out, resizeConfirmWake{
			Namespace: e.Namespace,
			Name:      e.Name,
			UID:       e.UID,
			Container: e.Container,
		})
	}
	return out
}

func cloneConfirmEntries(in []resizeConfirmEntry) []resizeConfirmEntry {
	if len(in) == 0 {
		return nil
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return append([]resizeConfirmEntry(nil), in...)
	}
	var out []resizeConfirmEntry
	if err := json.Unmarshal(raw, &out); err != nil {
		return append([]resizeConfirmEntry(nil), in...)
	}
	return out
}

type confirmMemValue struct {
	state         string
	entries       []resizeConfirmEntry
	pending       []resizeConfirmEntry
	pendingRevert []resizeConfirmEntry
	// countedRevert is pods whose refused refund already ran. History rows
	// do not name the pod, so this is what stops a second refund.
	countedRevert []resizeConfirmEntry
}

func confirmMemoryRecord(r *AttunePolicyReconciler, policy *attunev1alpha1.AttunePolicy) (confirmMemValue, bool) {
	if r == nil || policy == nil {
		return confirmMemValue{}, false
	}
	v, ok := r.confirmMemory.Load(policy.Namespace + "/" + policy.Name)
	if !ok {
		return confirmMemValue{}, false
	}
	rec, ok := v.(confirmMemValue)
	return rec, ok
}

func (r *AttunePolicyReconciler) rememberConfirm(policy *attunev1alpha1.AttunePolicy, entries []resizeConfirmEntry) {
	if r == nil || policy == nil {
		return
	}
	var pending []resizeConfirmEntry
	var pendingRevert []resizeConfirmEntry
	var countedRevert []resizeConfirmEntry
	if prev, ok := confirmMemoryRecord(r, policy); ok {
		pending = cloneConfirmEntries(prev.pending)
		pendingRevert = cloneConfirmEntries(prev.pendingRevert)
		countedRevert = cloneConfirmEntries(prev.countedRevert)
	}
	r.confirmMemory.Store(policy.Namespace+"/"+policy.Name, confirmMemValue{
		state:         policy.Status.ResizeConfirmState,
		entries:       cloneConfirmEntries(entries),
		pending:       pending,
		pendingRevert: pendingRevert,
		countedRevert: countedRevert,
	})
}

func (r *AttunePolicyReconciler) notePendingConfirm(policy *attunev1alpha1.AttunePolicy, add []resizeConfirmEntry) {
	if r == nil || policy == nil || len(add) == 0 {
		return
	}
	prev, ok := confirmMemoryRecord(r, policy)
	if !ok {
		return
	}
	pending := cloneConfirmEntries(prev.pending)
	for _, entry := range add {
		if !pendingConfirmHas(pending, entry) {
			pending = append(pending, entry)
		}
	}
	prev.pending = pending
	r.confirmMemory.Store(policy.Namespace+"/"+policy.Name, prev)
}

func (r *AttunePolicyReconciler) notePendingRevert(policy *attunev1alpha1.AttunePolicy, add []resizeConfirmEntry) {
	if r == nil || policy == nil || len(add) == 0 {
		return
	}
	prev, ok := confirmMemoryRecord(r, policy)
	if !ok {
		return
	}
	pending := cloneConfirmEntries(prev.pendingRevert)
	for _, entry := range add {
		if !pendingConfirmHas(pending, entry) {
			pending = append(pending, entry)
		}
	}
	prev.pendingRevert = pending
	r.confirmMemory.Store(policy.Namespace+"/"+policy.Name, prev)
}

func pendingConfirmHas(pending []resizeConfirmEntry, entry resizeConfirmEntry) bool {
	for _, got := range pending {
		if got.Namespace != entry.Namespace || got.Name != entry.Name || got.UID != entry.UID || got.Container != entry.Container {
			continue
		}
		if confirmInstantsEqual(got.ResizedAt, entry.ResizedAt) {
			return true
		}
	}
	return false
}

func (r *AttunePolicyReconciler) releaseConfirmMemoryFromLive(policy, live *attunev1alpha1.AttunePolicy) {
	mem, ok := confirmMemoryRecord(r, policy)
	if !ok || live == nil {
		return
	}
	if live.Status.ResizeConfirmState == mem.state && len(mem.pending) == 0 && len(mem.pendingRevert) == 0 {
		r.clearConfirmMemory(policy)
	}
}

func (r *AttunePolicyReconciler) readLiveConfirmPolicy(ctx context.Context, policy *attunev1alpha1.AttunePolicy) (*attunev1alpha1.AttunePolicy, error) {
	if r == nil || policy == nil {
		return nil, nil
	}
	reader := r.liveReader()
	if reader == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var live attunev1alpha1.AttunePolicy
	if err := reader.Get(ctx, client.ObjectKeyFromObject(policy), &live); err != nil {
		return nil, err
	}
	return &live, nil
}

func confirmEntriesFromLiveRead(r *AttunePolicyReconciler, policy, live *attunev1alpha1.AttunePolicy, liveErr error) ([]resizeConfirmEntry, bool) {
	if mem, ok := confirmMemoryRecord(r, policy); ok {
		return cloneConfirmEntries(mem.entries), true
	}
	if liveErr != nil {
		if apierrors.IsNotFound(liveErr) {
			return cloneConfirmEntries(decodeConfirmStatus(policy)), true
		}
		return nil, false
	}
	if live != nil {
		return cloneConfirmEntries(decodeConfirmStatus(live)), true
	}
	return cloneConfirmEntries(decodeConfirmStatus(policy)), true
}

func (r *AttunePolicyReconciler) releaseConfirmMemoryIfLive(ctx context.Context, policy *attunev1alpha1.AttunePolicy) {
	mem, ok := confirmMemoryRecord(r, policy)
	if !ok || policy == nil {
		return
	}
	reader := r.liveReader()
	if reader == nil {
		return
	}
	var live attunev1alpha1.AttunePolicy
	if err := reader.Get(ctx, client.ObjectKeyFromObject(policy), &live); err != nil {
		return
	}
	if live.Status.ResizeConfirmState == mem.state && len(mem.pending) == 0 && len(mem.pendingRevert) == 0 {
		r.clearConfirmMemory(policy)
	}
}

func (r *AttunePolicyReconciler) clearConfirmMemory(policy *attunev1alpha1.AttunePolicy) {
	if r == nil || policy == nil {
		return
	}
	r.confirmMemory.Delete(policy.Namespace + "/" + policy.Name)
}

func resizeConfirmFast(ctx context.Context, r *AttunePolicyReconciler, policy *attunev1alpha1.AttunePolicy) (fast, slow bool) {
	entries, ok := loadConfirmEntries(ctx, r, policy)
	if !ok {
		return false, true
	}
	if len(entries) == 0 {
		return false, false
	}
	for _, e := range entries {
		if e.Looks < resizeConfirmSlowLooks {
			return true, false
		}
	}
	return false, true
}

// applyResizeConfirmRequeue shortens the wait while a confirm entry is open.
// The 2 second wake is used even when autoRevert is false. After three looks
// the wait is the observation period, not the cooldown.
func applyResizeConfirmRequeue(requeueAfter time.Duration, policy *attunev1alpha1.AttunePolicy) time.Duration {
	return applyResizeConfirmRequeueFrom(context.Background(), nil, requeueAfter, policy)
}

func (r *AttunePolicyReconciler) applyResizeConfirmRequeue(ctx context.Context, requeueAfter time.Duration, policy *attunev1alpha1.AttunePolicy) time.Duration {
	r.releaseConfirmMemoryIfLive(ctx, policy)
	return applyResizeConfirmRequeueFrom(ctx, r, requeueAfter, policy)
}

func applyResizeConfirmRequeueFrom(ctx context.Context, r *AttunePolicyReconciler, requeueAfter time.Duration, policy *attunev1alpha1.AttunePolicy) time.Duration {
	fast, slow := resizeConfirmFast(ctx, r, policy)
	if fast && resize.ResizeConfirmTimeout < requeueAfter {
		return resize.ResizeConfirmTimeout
	}
	if slow {
		obs := getObservationPeriod(policy)
		if obs < requeueAfter {
			return obs
		}
	}
	return requeueAfter
}

func requestAboveOriginal(pod *corev1.Pod, entry resizeConfirmEntry) bool {
	c := findContainerByName(pod, entry.Container)
	if c == nil {
		return false
	}
	return quantityAbove(c.Resources.Requests, entry.Original.Requests, corev1.ResourceCPU) ||
		quantityAbove(c.Resources.Requests, entry.Original.Requests, corev1.ResourceMemory)
}

func quantityAbove(live, original corev1.ResourceList, res corev1.ResourceName) bool {
	lq, lok := live[res]
	if !lok {
		return false
	}
	oq, ook := original[res]
	if !ook {
		return lq.Sign() > 0
	}
	return lq.Cmp(oq) > 0
}

func requestMatchesTarget(pod *corev1.Pod, entry resizeConfirmEntry) bool {
	c := findContainerByName(pod, entry.Container)
	if c == nil {
		return false
	}
	return quantityMatch(c.Resources.Requests, entry.Target.Requests, corev1.ResourceCPU) &&
		quantityMatch(c.Resources.Requests, entry.Target.Requests, corev1.ResourceMemory)
}

func quantityMatch(live, want corev1.ResourceList, res corev1.ResourceName) bool {
	lq, lok := live[res]
	wq, wok := want[res]
	if !lok && !wok {
		return true
	}
	if !lok || !wok {
		return false
	}
	return lq.Equal(wq)
}

func envelopeEqual(live, saved *corev1.ResourceRequirements) bool {
	if live == nil && saved == nil {
		return true
	}
	if live == nil || saved == nil {
		return false
	}
	return resourceListEqualLocal(live.Requests, saved.Requests) && resourceListEqualLocal(live.Limits, saved.Limits)
}

func resourceListEqualLocal(a, b corev1.ResourceList) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || !av.Equal(bv) {
			return false
		}
	}
	return true
}

func preemptionRevertedHistory(now metav1.Time, entry resizeConfirmEntry) []attunev1alpha1.ResizeHistoryEntry {
	return []attunev1alpha1.ResizeHistoryEntry{
		preemptionHistoryRow(now, entry, "cpu", entry.Target.Requests, entry.Original.Requests, attunev1alpha1.ResizeResultReverted, reasonResizePreemptionRefused),
		preemptionHistoryRow(now, entry, "memory", entry.Target.Requests, entry.Original.Requests, attunev1alpha1.ResizeResultReverted, reasonResizePreemptionRefused),
	}
}

func preemptionSuccessHistory(now metav1.Time, entry resizeConfirmEntry) []attunev1alpha1.ResizeHistoryEntry {
	return []attunev1alpha1.ResizeHistoryEntry{
		preemptionHistoryRow(now, entry, "cpu", entry.Original.Requests, entry.Target.Requests, attunev1alpha1.ResizeResultSuccess, ""),
		preemptionHistoryRow(now, entry, "memory", entry.Original.Requests, entry.Target.Requests, attunev1alpha1.ResizeResultSuccess, ""),
	}
}

func preemptionHistoryRow(now metav1.Time, entry resizeConfirmEntry, res string, from, to corev1.ResourceList, result attunev1alpha1.ResizeResult, reason string) attunev1alpha1.ResizeHistoryEntry {
	name := corev1.ResourceCPU
	if res == "memory" {
		name = corev1.ResourceMemory
	}
	return attunev1alpha1.ResizeHistoryEntry{
		Timestamp: now,
		Workload:  entry.Workload,
		Container: entry.Container,
		Resource:  res,
		From:      quantityString(from, name),
		To:        quantityString(to, name),
		Method:    resize.MethodInPlace,
		Result:    result,
		Reason:    reason,
	}
}

func historyHasConfirmRevert(hist []attunev1alpha1.ResizeHistoryEntry, entry resizeConfirmEntry) bool {
	wantFrom := quantityString(entry.Target.Requests, corev1.ResourceCPU)
	wantTo := quantityString(entry.Original.Requests, corev1.ResourceCPU)
	for _, h := range hist {
		if h.Result != attunev1alpha1.ResizeResultReverted || h.Resource != "cpu" || h.Reason != reasonResizePreemptionRefused {
			continue
		}
		if h.Workload != entry.Workload || h.Container != entry.Container || h.From != wantFrom || h.To != wantTo {
			continue
		}
		if confirmInstantsEqual(h.Timestamp.Time, entry.ResizedAt) {
			return true
		}
	}
	return false
}

func historyHasConfirmSuccess(hist []attunev1alpha1.ResizeHistoryEntry, entry resizeConfirmEntry) bool {
	for _, h := range hist {
		if h.Result != attunev1alpha1.ResizeResultSuccess || h.Resource != "cpu" {
			continue
		}
		if h.Workload == entry.Workload && h.Container == entry.Container && confirmInstantsEqual(h.Timestamp.Time, entry.ResizedAt) {
			return true
		}
	}
	return false
}

// confirmInstantsEqual matches a resize stamp after a status round trip.
// metav1.Time is stored as RFC3339, which drops sub-second precision.
func confirmInstantsEqual(a, b time.Time) bool {
	return a.UTC().Truncate(time.Second).Equal(b.UTC().Truncate(time.Second))
}

func historyRowPresent(existing []attunev1alpha1.ResizeHistoryEntry, row attunev1alpha1.ResizeHistoryEntry) bool {
	for _, h := range existing {
		if h.Workload == row.Workload && h.Container == row.Container && h.Resource == row.Resource &&
			h.Result == row.Result && h.From == row.From && h.To == row.To && h.Reason == row.Reason &&
			confirmInstantsEqual(h.Timestamp.Time, row.Timestamp.Time) {
			return true
		}
	}
	return false
}

func historyRowsNotPresent(existing, add []attunev1alpha1.ResizeHistoryEntry) []attunev1alpha1.ResizeHistoryEntry {
	var out []attunev1alpha1.ResizeHistoryEntry
	for _, row := range add {
		if !historyRowPresent(existing, row) {
			out = append(out, row)
		}
	}
	return out
}

func quantityString(list corev1.ResourceList, name corev1.ResourceName) string {
	q, ok := list[name]
	if !ok {
		return ""
	}
	return q.String()
}

func resizeHistoryReverted(entries []attunev1alpha1.ResizeHistoryEntry) bool {
	for _, e := range entries {
		if e.Result == attunev1alpha1.ResizeResultReverted {
			return true
		}
	}
	return false
}

func (r *AttunePolicyReconciler) preemptionDeferredSuffix(policy *attunev1alpha1.AttunePolicy, summary resizeBlockerSummary) string {
	if summary.DeferredCount == 0 || !r.schedulerResizePreemptionOn() || !pkgdefaults.AllowResizePreemption(policyUpdate(policy)) {
		return ""
	}
	msg := " The scheduler may evict lower-priority pods on that node to free capacity."
	if len(summary.DeferredPriorities) > 0 {
		msg += fmt.Sprintf(" priority=%d, victims must be lower.", summary.DeferredPriorities[0])
	}
	if summary.SchedulerEvaluated {
		msg += " SchedulerEvaluationCompleted with reason DeferredPodResize means the scheduler finished an evaluation, not that the resize was applied."
	}
	return msg
}

// preemptionHoldSkip reports whether a previous refusal still blocks this
// increase. A target strictly below the hold uses the normal fit check.
// When the allocated upper bound says the target fits, the hold is cleared.
func (r *AttunePolicyReconciler) preemptionHoldSkip(
	ctx context.Context,
	pod *corev1.Pod,
	container string,
	target corev1.ResourceRequirements,
	node *corev1.Node,
	checks *resizePreChecks,
) (bool, string) {
	holdCPU, hasCPU := parseHoldQuantity(pod, preemptionHoldKey(annotationPreemptionHoldCPUPrefix, container))
	holdMem, hasMem := parseHoldQuantity(pod, preemptionHoldKey(annotationPreemptionHoldMemPrefix, container))
	if !hasCPU && !hasMem {
		return false, ""
	}
	c := findContainerByName(pod, container)
	if c == nil {
		return false, ""
	}
	cpuBlocks := hasCPU && requestAtOrAboveHold(c.Resources.Requests, target.Requests, holdCPU, corev1.ResourceCPU)
	memBlocks := hasMem && requestAtOrAboveHold(c.Resources.Requests, target.Requests, holdMem, corev1.ResourceMemory)
	if !cpuBlocks && !memBlocks {
		return false, ""
	}
	if node == nil || len(node.Status.Allocatable) == 0 {
		return true, "resize preemption hold: node status unavailable"
	}
	planned := resize.PlannedPod(pod, container, target, r.inPlacePodLevelResources())
	totalCPU, totalMem := resize.PodRequestTotals(planned)
	nCPU, nMem, nErr := r.neighborRequestUpperBound(ctx, pod, checks)
	if nErr != nil {
		return true, "node neighbor list unavailable; skipping request increase"
	}
	if totalCPU+nCPU > node.Status.Allocatable.Cpu().MilliValue() || totalMem+nMem > node.Status.Allocatable.Memory().Value() {
		return true, "resize preemption hold: node free request budget still cannot fit this increase"
	}
	r.clearPreemptionHold(ctx, pod, container)
	return false, ""
}

func parseHoldQuantity(pod *corev1.Pod, key string) (resource.Quantity, bool) {
	if pod == nil || pod.Annotations == nil {
		return resource.Quantity{}, false
	}
	raw := pod.Annotations[key]
	if raw == "" {
		return resource.Quantity{}, false
	}
	q, err := resource.ParseQuantity(raw)
	if err != nil {
		return resource.Quantity{}, false
	}
	return q, true
}

func requestAtOrAboveHold(live, target corev1.ResourceList, hold resource.Quantity, res corev1.ResourceName) bool {
	tq, tok := target[res]
	if !tok {
		return false
	}
	lq, lok := live[res]
	if lok && tq.Cmp(lq) <= 0 {
		return false
	}
	if !lok && tq.Sign() <= 0 {
		return false
	}
	return tq.Cmp(hold) >= 0
}
