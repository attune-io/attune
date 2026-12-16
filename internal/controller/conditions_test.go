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
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
	"github.com/attune-io/attune/internal/lifecycle"
	"github.com/attune-io/attune/internal/safety"
	pkgdefaults "github.com/attune-io/attune/pkg/defaults"
)

// ---------- Resizing condition ----------

func TestSetResizingCondition_InProgress(t *testing.T) {
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{Type: attunev1alpha1.UpdateTypeAuto},
		},
		Status: attunev1alpha1.AttunePolicyStatus{
			Workloads: attunev1alpha1.WorkloadStatus{Resized: 2},
		},
	}
	r := NewAttunePolicyReconciler()
	r.setResizingCondition(policy, false)

	cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionResizing)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, attunev1alpha1.ReasonInProgress, cond.Reason)
}

func TestSetResizingCondition_CooldownActive(t *testing.T) {
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{Type: attunev1alpha1.UpdateTypeAuto},
		},
	}
	r := NewAttunePolicyReconciler()
	r.setResizingCondition(policy, true)

	cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionResizing)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, attunev1alpha1.ReasonCooldownActive, cond.Reason)
}

func TestSetResizingCondition_Idle(t *testing.T) {
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{Type: attunev1alpha1.UpdateTypeAuto},
		},
	}
	r := NewAttunePolicyReconciler()
	r.setResizingCondition(policy, false)

	cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionResizing)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, attunev1alpha1.ReasonIdle, cond.Reason)
}

func TestSetResizingCondition_ObserveMode_NoCondition(t *testing.T) {
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{Type: attunev1alpha1.UpdateTypeObserve},
		},
	}
	r := NewAttunePolicyReconciler()
	r.setResizingCondition(policy, false)

	cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionResizing)
	assert.Nil(t, cond)
}

// ---------- Degraded condition ----------

func TestSetDegradedCondition_HighRevertRate(t *testing.T) {
	policy := &attunev1alpha1.AttunePolicy{
		Status: attunev1alpha1.AttunePolicyStatus{
			ResizeHistory: []attunev1alpha1.ResizeHistoryEntry{
				{Result: attunev1alpha1.ResizeResultReverted},
				{Result: attunev1alpha1.ResizeResultReverted},
				{Result: attunev1alpha1.ResizeResultSuccess},
				{Result: attunev1alpha1.ResizeResultReverted},
				{Result: attunev1alpha1.ResizeResultReverted},
			},
		},
	}
	r := NewAttunePolicyReconciler()
	r.setDegradedCondition(policy)

	cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionDegraded)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, attunev1alpha1.ReasonHighRevertRate, cond.Reason)
}

func TestSetDegradedCondition_LowRevertRate(t *testing.T) {
	policy := &attunev1alpha1.AttunePolicy{
		Status: attunev1alpha1.AttunePolicyStatus{
			ResizeHistory: []attunev1alpha1.ResizeHistoryEntry{
				{Result: attunev1alpha1.ResizeResultSuccess},
				{Result: attunev1alpha1.ResizeResultSuccess},
				{Result: attunev1alpha1.ResizeResultReverted},
				{Result: attunev1alpha1.ResizeResultSuccess},
				{Result: attunev1alpha1.ResizeResultSuccess},
			},
		},
	}
	r := NewAttunePolicyReconciler()
	r.setDegradedCondition(policy)

	cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionDegraded)
	assert.Nil(t, cond)
}

func TestSetDegradedCondition_LowRevertRate_ClearsExistingDegraded(t *testing.T) {
	policy := &attunev1alpha1.AttunePolicy{
		Status: attunev1alpha1.AttunePolicyStatus{
			Conditions: []metav1.Condition{
				{
					Type:    attunev1alpha1.ConditionDegraded,
					Status:  metav1.ConditionTrue,
					Reason:  attunev1alpha1.ReasonHighRevertRate,
					Message: "previously degraded",
				},
			},
			ResizeHistory: []attunev1alpha1.ResizeHistoryEntry{
				{Result: attunev1alpha1.ResizeResultSuccess},
				{Result: attunev1alpha1.ResizeResultSuccess},
				{Result: attunev1alpha1.ResizeResultReverted},
				{Result: attunev1alpha1.ResizeResultSuccess},
				{Result: attunev1alpha1.ResizeResultSuccess},
			},
		},
	}
	r := NewAttunePolicyReconciler()
	r.setDegradedCondition(policy)

	cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionDegraded)
	assert.Nil(t, cond, "low revert rate should clear pre-existing Degraded condition")
}

func TestSetDegradedCondition_EmptyHistory(t *testing.T) {
	policy := &attunev1alpha1.AttunePolicy{}
	r := NewAttunePolicyReconciler()
	r.setDegradedCondition(policy)

	cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionDegraded)
	assert.Nil(t, cond)
}

// ---------- ResizeBlocked condition ----------

func TestSummarizeResizeBlockers(t *testing.T) {
	now := time.Unix(1_700_000_100, 0).UTC()
	deferredAt := metav1.NewTime(time.Unix(1_700_000_000, 0).UTC())
	pods := map[string][]corev1.Pod{
		"app": {
			{
				ObjectMeta: metav1.ObjectMeta{Name: "app-1", Namespace: "ns"},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{{
						Type: "PodResizePending", Status: corev1.ConditionTrue, Reason: "Deferred",
						LastTransitionTime: deferredAt,
					}},
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Name: "app-2", Namespace: "ns"},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{{
						Type: "PodResizePending", Status: corev1.ConditionTrue, Reason: "Infeasible",
					}},
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Name: "app-3", Namespace: "ns"},
				Status:     corev1.PodStatus{Phase: corev1.PodRunning},
			},
		},
	}
	s := summarizeResizeBlockers(pods, now)
	assert.Equal(t, 1, s.DeferredCount)
	assert.Equal(t, 1, s.InfeasibleCount)
	assert.Equal(t, []string{"app-1"}, s.DeferredNames)
	assert.Equal(t, []string{"app-2"}, s.InfeasibleNames)
	require.Len(t, s.DeferredAges, 1)
	assert.InDelta(t, 100.0, s.DeferredAges[0].Seconds(), 0.001)

	// Status contract: controller copies counts onto Workloads (deferred/infeasible UX).
	policy := &attunev1alpha1.AttunePolicy{}
	policy.Status.Workloads.Deferred = safeInt32(s.DeferredCount)
	policy.Status.Workloads.Infeasible = safeInt32(s.InfeasibleCount)
	assert.Equal(t, int32(1), policy.Status.Workloads.Deferred)
	assert.Equal(t, int32(1), policy.Status.Workloads.Infeasible)
}

func TestSetResizeBlockedCondition(t *testing.T) {
	r := NewAttunePolicyReconciler()

	t.Run("clears when empty", func(t *testing.T) {
		policy := &attunev1alpha1.AttunePolicy{
			ObjectMeta: metav1.ObjectMeta{Generation: 1},
			Status: attunev1alpha1.AttunePolicyStatus{
				Conditions: []metav1.Condition{{
					Type: attunev1alpha1.ConditionResizeBlocked, Status: metav1.ConditionTrue,
				}},
			},
		}
		r.setResizeBlockedCondition(policy, resizeBlockerSummary{})
		assert.Nil(t, meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionResizeBlocked))
	})

	t.Run("deferred only", func(t *testing.T) {
		policy := &attunev1alpha1.AttunePolicy{ObjectMeta: metav1.ObjectMeta{Generation: 2}}
		r.setResizeBlockedCondition(policy, resizeBlockerSummary{
			DeferredCount: 2, DeferredNames: []string{"p1", "p2"},
		})
		cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionResizeBlocked)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
		assert.Equal(t, attunev1alpha1.ReasonPodsDeferred, cond.Reason)
		assert.Equal(t, "2 pod(s) have Deferred in-place resize; operator retries each reconcile once the condition clears (e.g. p1, p2)", cond.Message)
	})

	t.Run("infeasible only", func(t *testing.T) {
		policy := &attunev1alpha1.AttunePolicy{ObjectMeta: metav1.ObjectMeta{Generation: 3}}
		r.setResizeBlockedCondition(policy, resizeBlockerSummary{
			InfeasibleCount: 1, InfeasibleNames: []string{"bad-pod"},
		})
		cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionResizeBlocked)
		require.NotNil(t, cond)
		assert.Equal(t, attunev1alpha1.ReasonPodsInfeasible, cond.Reason)
		assert.Equal(t, "1 pod(s) have Infeasible in-place resize on their node; set resizeMethod: InPlaceOrRecreate for eviction fallback or free capacity (e.g. bad-pod)", cond.Message)
	})

	t.Run("both", func(t *testing.T) {
		policy := &attunev1alpha1.AttunePolicy{ObjectMeta: metav1.ObjectMeta{Generation: 4}}
		r.setResizeBlockedCondition(policy, resizeBlockerSummary{
			DeferredCount: 1, DeferredNames: []string{"d1"},
			InfeasibleCount: 1, InfeasibleNames: []string{"i1"},
		})
		cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionResizeBlocked)
		require.NotNil(t, cond)
		assert.Equal(t, attunev1alpha1.ReasonPodsDeferredAndInfeasible, cond.Reason)
		assert.Equal(t, "1 deferred pod(s) (retry when kubelet clears Pending; e.g. d1); 1 infeasible pod(s) (use InPlaceOrRecreate to evict, or free node capacity; e.g. i1)", cond.Message)
	})
}

func TestSetSafetyObservationCondition(t *testing.T) {
	r := NewAttunePolicyReconciler()

	t.Run("clears when idle", func(t *testing.T) {
		policy := &attunev1alpha1.AttunePolicy{
			ObjectMeta: metav1.ObjectMeta{Generation: 1},
			Status: attunev1alpha1.AttunePolicyStatus{
				Conditions: []metav1.Condition{{
					Type: attunev1alpha1.ConditionSafetyObservation, Status: metav1.ConditionTrue,
				}},
			},
		}
		r.setSafetyObservationCondition(policy, lifecycle.Summary{})
		assert.Nil(t, meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionSafetyObservation))
	})

	t.Run("observing", func(t *testing.T) {
		policy := &attunev1alpha1.AttunePolicy{ObjectMeta: metav1.ObjectMeta{Generation: 2}}
		r.setSafetyObservationCondition(policy, lifecycle.Summary{Observing: 2})
		cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionSafetyObservation)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
		assert.Equal(t, attunev1alpha1.ReasonSafetyObserving, cond.Reason)
		assert.Contains(t, cond.Message, "observing=2")
	})

	t.Run("incomplete wins over observing", func(t *testing.T) {
		policy := &attunev1alpha1.AttunePolicy{ObjectMeta: metav1.ObjectMeta{Generation: 3}}
		r.setSafetyObservationCondition(policy, lifecycle.Summary{Observing: 1, Incomplete: 1})
		cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionSafetyObservation)
		require.NotNil(t, cond)
		assert.Equal(t, attunev1alpha1.ReasonSafetyIncomplete, cond.Reason)
	})

	t.Run("restore pending", func(t *testing.T) {
		policy := &attunev1alpha1.AttunePolicy{ObjectMeta: metav1.ObjectMeta{Generation: 4}}
		r.setSafetyObservationCondition(policy, lifecycle.Summary{Evaluating: 1, RestorePending: 1})
		cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionSafetyObservation)
		require.NotNil(t, cond)
		assert.Equal(t, attunev1alpha1.ReasonSafetyRestorePending, cond.Reason)
		assert.Contains(t, cond.Message, "restorePending=1")
	})
}

// ---------- Consecutive reverts ----------

func TestConsecutiveRevertsForWorkload_IgnoresOtherApps(t *testing.T) {
	ts := time.Unix(1_700_000_000, 0)
	history := []attunev1alpha1.ResizeHistoryEntry{
		flippedSuccessRevert("app-a", "InPlace", ts, "oomkill"),
		flippedSuccessRevert("app-a", "InPlace", ts.Add(time.Minute), "oomkill"),
		{Workload: "app-b", Method: "InPlace", Result: attunev1alpha1.ResizeResultSuccess, Timestamp: metav1.NewTime(ts)},
	}
	assert.Equal(t, 2, consecutiveRevertsForWorkload(history, "app-a"))
	assert.Equal(t, 0, consecutiveRevertsForWorkload(history, "app-b"))
	assert.Equal(t, 2, maxConsecutiveReverts(history))
}

func TestConsecutiveReverts(t *testing.T) {
	tests := []struct {
		name    string
		history []attunev1alpha1.ResizeHistoryEntry
		want    int
	}{
		{"empty", nil, 0},
		{"no reverts", []attunev1alpha1.ResizeHistoryEntry{{Result: attunev1alpha1.ResizeResultSuccess}}, 0},
		{"one revert", []attunev1alpha1.ResizeHistoryEntry{{Result: attunev1alpha1.ResizeResultReverted}}, 1},
		{"three consecutive", []attunev1alpha1.ResizeHistoryEntry{
			{Result: attunev1alpha1.ResizeResultSuccess}, {Result: attunev1alpha1.ResizeResultReverted}, {Result: attunev1alpha1.ResizeResultReverted}, {Result: attunev1alpha1.ResizeResultReverted},
		}, 3},
		{"broken by success", []attunev1alpha1.ResizeHistoryEntry{
			{Result: attunev1alpha1.ResizeResultReverted}, {Result: attunev1alpha1.ResizeResultSuccess}, {Result: attunev1alpha1.ResizeResultReverted},
		}, 1},
		{"flipped Success matches production", []attunev1alpha1.ResizeHistoryEntry{
			flippedSuccessRevert("app", "InPlace", time.Unix(1_700_000_000, 0), "oomkill"),
		}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, consecutiveReverts(tt.history))
		})
	}
}

func TestMarkLatestCycleReverted(t *testing.T) {
	now := time.Now()
	earlier := now.Add(-1 * time.Hour)

	tests := []struct {
		name       string
		history    []attunev1alpha1.ResizeHistoryEntry
		workload   string
		container  string
		wantResult []attunev1alpha1.ResizeResult
	}{
		{
			name: "marks both entries from same cycle",
			history: []attunev1alpha1.ResizeHistoryEntry{
				{Workload: "w", Container: "c", Resource: "cpu", Result: attunev1alpha1.ResizeResultSuccess, Timestamp: metav1.NewTime(now)},
				{Workload: "w", Container: "c", Resource: "memory", Result: attunev1alpha1.ResizeResultSuccess, Timestamp: metav1.NewTime(now)},
			},
			workload:   "w",
			container:  "c",
			wantResult: []attunev1alpha1.ResizeResult{attunev1alpha1.ResizeResultReverted, attunev1alpha1.ResizeResultReverted},
		},
		{
			name: "only marks latest cycle, not older",
			history: []attunev1alpha1.ResizeHistoryEntry{
				{Workload: "w", Container: "c", Resource: "cpu", Result: attunev1alpha1.ResizeResultSuccess, Timestamp: metav1.NewTime(earlier)},
				{Workload: "w", Container: "c", Resource: "memory", Result: attunev1alpha1.ResizeResultSuccess, Timestamp: metav1.NewTime(earlier)},
				{Workload: "w", Container: "c", Resource: "cpu", Result: attunev1alpha1.ResizeResultSuccess, Timestamp: metav1.NewTime(now)},
				{Workload: "w", Container: "c", Resource: "memory", Result: attunev1alpha1.ResizeResultSuccess, Timestamp: metav1.NewTime(now)},
			},
			workload:   "w",
			container:  "c",
			wantResult: []attunev1alpha1.ResizeResult{attunev1alpha1.ResizeResultSuccess, attunev1alpha1.ResizeResultSuccess, attunev1alpha1.ResizeResultReverted, attunev1alpha1.ResizeResultReverted},
		},
		{
			name: "does not affect other workloads",
			history: []attunev1alpha1.ResizeHistoryEntry{
				{Workload: "other", Container: "c", Resource: "cpu", Result: attunev1alpha1.ResizeResultSuccess, Timestamp: metav1.NewTime(now)},
				{Workload: "w", Container: "c", Resource: "cpu", Result: attunev1alpha1.ResizeResultSuccess, Timestamp: metav1.NewTime(now)},
			},
			workload:   "w",
			container:  "c",
			wantResult: []attunev1alpha1.ResizeResult{attunev1alpha1.ResizeResultSuccess, attunev1alpha1.ResizeResultReverted},
		},
		{
			name:       "empty history is a no-op",
			history:    nil,
			workload:   "w",
			container:  "c",
			wantResult: nil,
		},
		{
			name: "failed revert retry flips latest failed cycle",
			history: []attunev1alpha1.ResizeHistoryEntry{
				{Workload: "w", Container: "c", Resource: "cpu", Result: attunev1alpha1.ResizeResultSuccess, Timestamp: metav1.NewTime(earlier)},
				{Workload: "w", Container: "c", Resource: "cpu", Result: attunev1alpha1.ResizeResultFailed, Timestamp: metav1.NewTime(now)},
			},
			workload:   "w",
			container:  "c",
			wantResult: []attunev1alpha1.ResizeResult{attunev1alpha1.ResizeResultSuccess, attunev1alpha1.ResizeResultReverted},
		},
		{
			name: "already reverted does not flip older success",
			history: []attunev1alpha1.ResizeHistoryEntry{
				{Workload: "w", Container: "c", Resource: "cpu", Result: attunev1alpha1.ResizeResultSuccess, Timestamp: metav1.NewTime(earlier)},
				{Workload: "w", Container: "c", Resource: "cpu", Result: attunev1alpha1.ResizeResultReverted, Timestamp: metav1.NewTime(now)},
			},
			workload:   "w",
			container:  "c",
			wantResult: []attunev1alpha1.ResizeResult{attunev1alpha1.ResizeResultSuccess, attunev1alpha1.ResizeResultReverted},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			markLatestCycleReverted(tt.history, tt.workload, tt.container, "test-reason")
			for i, want := range tt.wantResult {
				assert.Equal(t, want, tt.history[i].Result, "entry %d", i)
			}
		})
	}
}

func TestMarkLatestCycleFailed_NewestTerminalDoesNotRewriteOlderSuccess(t *testing.T) {
	now := time.Now()
	earlier := now.Add(-time.Hour)
	history := []attunev1alpha1.ResizeHistoryEntry{
		{Workload: "w", Container: "c", Resource: "cpu", Result: attunev1alpha1.ResizeResultSuccess, Timestamp: metav1.NewTime(earlier)},
		{Workload: "w", Container: "c", Resource: "cpu", Result: attunev1alpha1.ResizeResultReverted, Timestamp: metav1.NewTime(now)},
	}
	markLatestCycleFailed(history, "w", "c", "revert failed")
	assert.Equal(t, attunev1alpha1.ResizeResultSuccess, history[0].Result)
	assert.Equal(t, attunev1alpha1.ResizeResultReverted, history[1].Result)

	failedNewest := []attunev1alpha1.ResizeHistoryEntry{
		{Workload: "w", Container: "c", Resource: "cpu", Result: attunev1alpha1.ResizeResultSuccess, Timestamp: metav1.NewTime(earlier)},
		{Workload: "w", Container: "c", Resource: "cpu", Result: attunev1alpha1.ResizeResultFailed, Timestamp: metav1.NewTime(now)},
	}
	markLatestCycleFailed(failedNewest, "w", "c", "revert failed")
	assert.Equal(t, attunev1alpha1.ResizeResultSuccess, failedNewest[0].Result)
	assert.Equal(t, attunev1alpha1.ResizeResultFailed, failedNewest[1].Result)

	successNewest := []attunev1alpha1.ResizeHistoryEntry{
		{Workload: "w", Container: "c", Resource: "cpu", Result: attunev1alpha1.ResizeResultSuccess, Timestamp: metav1.NewTime(earlier)},
		{Workload: "w", Container: "c", Resource: "cpu", Result: attunev1alpha1.ResizeResultSuccess, Timestamp: metav1.NewTime(now)},
		{Workload: "w", Container: "c", Resource: "memory", Result: attunev1alpha1.ResizeResultSuccess, Timestamp: metav1.NewTime(now)},
	}
	markLatestCycleFailed(successNewest, "w", "c", "revert failed")
	assert.Equal(t, attunev1alpha1.ResizeResultSuccess, successNewest[0].Result)
	assert.Equal(t, attunev1alpha1.ResizeResultFailed, successNewest[1].Result)
	assert.Equal(t, attunev1alpha1.ResizeResultFailed, successNewest[2].Result)
}

// ---------- Exponential backoff ----------

func TestGetEffectiveCooldown_NoReverts(t *testing.T) {
	r := NewAttunePolicyReconciler()
	cooldown := 1 * time.Hour
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Cooldown: &metav1.Duration{Duration: cooldown},
			},
		},
	}
	assert.Equal(t, cooldown, r.getEffectiveCooldown(policy, ""))
}

func TestConsecutiveReverts_SameCycleCPUAndMemoryCountsOnce(t *testing.T) {
	now := time.Date(2026, 9, 16, 8, 40, 48, 0, time.UTC)
	earlier := now.Add(-time.Hour)
	history := []attunev1alpha1.ResizeHistoryEntry{
		{Workload: "api", Container: "app", Resource: "cpu", Result: attunev1alpha1.ResizeResultReverted, Timestamp: metav1.NewTime(earlier)},
		{Workload: "api", Container: "app", Resource: "memory", Result: attunev1alpha1.ResizeResultReverted, Timestamp: metav1.NewTime(earlier)},
		{Workload: "api", Container: "app", Resource: "cpu", Result: attunev1alpha1.ResizeResultReverted, Timestamp: metav1.NewTime(now)},
		{Workload: "api", Container: "app", Resource: "memory", Result: attunev1alpha1.ResizeResultReverted, Timestamp: metav1.NewTime(now)},
	}
	assert.Equal(t, 2, consecutiveRevertsForWorkload(history, "api"), "two cycles, four rows")

	oneCycle := history[2:]
	assert.Equal(t, 1, consecutiveRevertsForWorkload(oneCycle, "api"), "cpu and memory from one resize")

	r := NewAttunePolicyReconciler()
	cooldown := time.Hour
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Cooldown: &metav1.Duration{Duration: cooldown},
			},
		},
		Status: attunev1alpha1.AttunePolicyStatus{ResizeHistory: oneCycle},
	}
	assert.Equal(t, 2*cooldown, r.getEffectiveCooldown(policy, "api"))
}

func TestGetEffectiveCooldown_TwoReverts(t *testing.T) {
	r := NewAttunePolicyReconciler()
	cooldown := 1 * time.Hour
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Cooldown: &metav1.Duration{Duration: cooldown},
			},
		},
		Status: attunev1alpha1.AttunePolicyStatus{
			ResizeHistory: []attunev1alpha1.ResizeHistoryEntry{
				{Result: attunev1alpha1.ResizeResultReverted}, {Result: attunev1alpha1.ResizeResultReverted},
			},
		},
	}
	// 2 reverts -> 2^2 = 4x base cooldown
	assert.Equal(t, 4*cooldown, r.getEffectiveCooldown(policy, ""))
}

func TestGetEffectiveCooldown_CappedAt16x(t *testing.T) {
	r := NewAttunePolicyReconciler()
	cooldown := 1 * time.Hour
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Cooldown: &metav1.Duration{Duration: cooldown},
			},
		},
		Status: attunev1alpha1.AttunePolicyStatus{
			ResizeHistory: []attunev1alpha1.ResizeHistoryEntry{
				{Result: attunev1alpha1.ResizeResultReverted},
				{Result: attunev1alpha1.ResizeResultReverted},
				{Result: attunev1alpha1.ResizeResultReverted},
				{Result: attunev1alpha1.ResizeResultReverted},
				{Result: attunev1alpha1.ResizeResultReverted},
				{Result: attunev1alpha1.ResizeResultReverted},
			},
		},
	}
	// 6 reverts but capped at 4 -> 2^4 = 16x
	assert.Equal(t, 16*cooldown, r.getEffectiveCooldown(policy, ""))
}

// ---------- LimitRange compatibility ----------

var zeroCurrent = corev1.ResourceRequirements{
	Requests: corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("0"),
		corev1.ResourceMemory: resource.MustParse("0"),
	},
}

func TestCheckQuotaCompatibility_NoLimitRange(t *testing.T) {
	scheme := testScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := NewAttunePolicyReconciler()
	r.Client = c

	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("256Mi"),
		},
	}
	err := r.checkQuotaCompatibility(context.Background(), "default", nil, "", zeroCurrent, target)
	assert.NoError(t, err)
}

func TestCheckQuotaCompatibility_BelowMinimum(t *testing.T) {
	lr := &corev1.LimitRange{
		ObjectMeta: metav1.ObjectMeta{Name: "limits", Namespace: "default"},
		Spec: corev1.LimitRangeSpec{
			Limits: []corev1.LimitRangeItem{
				{
					Type: corev1.LimitTypeContainer,
					Min: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("100m"),
					},
				},
			},
		},
	}
	scheme := testScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lr).Build()
	r := NewAttunePolicyReconciler()
	r.Client = c

	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("50m"),
			corev1.ResourceMemory: resource.MustParse("256Mi"),
		},
	}
	err := r.checkQuotaCompatibility(context.Background(), "default", nil, "", zeroCurrent, target)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "below LimitRange minimum")
}

func TestCheckQuotaCompatibility_AboveMaximum(t *testing.T) {
	lr := &corev1.LimitRange{
		ObjectMeta: metav1.ObjectMeta{Name: "limits", Namespace: "default"},
		Spec: corev1.LimitRangeSpec{
			Limits: []corev1.LimitRangeItem{
				{
					Type: corev1.LimitTypeContainer,
					Max: corev1.ResourceList{
						corev1.ResourceMemory: resource.MustParse("1Gi"),
					},
				},
			},
		},
	}
	scheme := testScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lr).Build()
	r := NewAttunePolicyReconciler()
	r.Client = c

	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("2Gi"),
		},
	}
	err := r.checkQuotaCompatibility(context.Background(), "default", nil, "", zeroCurrent, target)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds LimitRange maximum")
}

func TestCheckQuotaCompatibility_MemoryBelowMinimum(t *testing.T) {
	lr := &corev1.LimitRange{
		ObjectMeta: metav1.ObjectMeta{Name: "limits", Namespace: "default"},
		Spec: corev1.LimitRangeSpec{
			Limits: []corev1.LimitRangeItem{
				{
					Type: corev1.LimitTypeContainer,
					Min: corev1.ResourceList{
						corev1.ResourceMemory: resource.MustParse("128Mi"),
					},
				},
			},
		},
	}
	scheme := testScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lr).Build()
	r := NewAttunePolicyReconciler()
	r.Client = c

	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
	}
	err := r.checkQuotaCompatibility(context.Background(), "default", nil, "", zeroCurrent, target)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "memory request")
	assert.Contains(t, err.Error(), "below LimitRange minimum")
}

func TestCheckQuotaCompatibility_CPUAboveMaximum(t *testing.T) {
	lr := &corev1.LimitRange{
		ObjectMeta: metav1.ObjectMeta{Name: "limits", Namespace: "default"},
		Spec: corev1.LimitRangeSpec{
			Limits: []corev1.LimitRangeItem{
				{
					Type: corev1.LimitTypeContainer,
					Max: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("2"),
					},
				},
			},
		},
	}
	scheme := testScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lr).Build()
	r := NewAttunePolicyReconciler()
	r.Client = c

	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("4"),
			corev1.ResourceMemory: resource.MustParse("256Mi"),
		},
	}
	err := r.checkQuotaCompatibility(context.Background(), "default", nil, "", zeroCurrent, target)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "CPU request")
	assert.Contains(t, err.Error(), "exceeds LimitRange maximum")
}

// ---------- ResourceQuota ----------

func TestCheckQuotaCompatibility_QuotaExceeded(t *testing.T) {
	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "compute", Namespace: "default"},
		Status: corev1.ResourceQuotaStatus{
			Hard: corev1.ResourceList{
				corev1.ResourceRequestsCPU: resource.MustParse("4"),
			},
			Used: corev1.ResourceList{
				corev1.ResourceRequestsCPU: resource.MustParse("3800m"),
			},
		},
	}
	scheme := testScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(quota).Build()
	r := NewAttunePolicyReconciler()
	r.Client = c

	current := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("256Mi"),
		},
	}
	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("256Mi"),
		},
	}
	// Increase is 400m, but headroom is only 200m (4000m - 3800m).
	err := r.checkQuotaCompatibility(context.Background(), "default", nil, "", current, target)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "exceed ResourceQuota")
}

func TestCheckQuotaCompatibility_QuotaWithHeadroom(t *testing.T) {
	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "compute", Namespace: "default"},
		Status: corev1.ResourceQuotaStatus{
			Hard: corev1.ResourceList{
				corev1.ResourceRequestsCPU: resource.MustParse("4"),
			},
			Used: corev1.ResourceList{
				corev1.ResourceRequestsCPU: resource.MustParse("2"),
			},
		},
	}
	scheme := testScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(quota).Build()
	r := NewAttunePolicyReconciler()
	r.Client = c

	current := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("256Mi"),
		},
	}
	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("256Mi"),
		},
	}
	// Increase is 400m, headroom is 2000m. Should pass.
	err := r.checkQuotaCompatibility(context.Background(), "default", nil, "", current, target)
	assert.NoError(t, err)
}

func TestCheckQuotaCompatibility_DecreaseAlwaysPasses(t *testing.T) {
	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "compute", Namespace: "default"},
		Status: corev1.ResourceQuotaStatus{
			Hard: corev1.ResourceList{
				corev1.ResourceRequestsCPU: resource.MustParse("1"),
			},
			Used: corev1.ResourceList{
				corev1.ResourceRequestsCPU: resource.MustParse("1"),
			},
		},
	}
	scheme := testScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(quota).Build()
	r := NewAttunePolicyReconciler()
	r.Client = c

	current := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("256Mi"),
		},
	}
	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("200m"),
			corev1.ResourceMemory: resource.MustParse("256Mi"),
		},
	}
	// Decrease never exceeds quota.
	err := r.checkQuotaCompatibility(context.Background(), "default", nil, "", current, target)
	assert.NoError(t, err)
}

func TestCheckQuotaCompatibility_MemoryQuotaExceeded(t *testing.T) {
	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "mem-quota", Namespace: "default"},
		Status: corev1.ResourceQuotaStatus{
			Hard: corev1.ResourceList{
				corev1.ResourceRequestsMemory: resource.MustParse("2Gi"),
			},
			Used: corev1.ResourceList{
				corev1.ResourceRequestsMemory: resource.MustParse("1900Mi"),
			},
		},
	}
	scheme := testScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(quota).Build()
	r := NewAttunePolicyReconciler()
	r.Client = c

	current := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("256Mi"),
		},
	}
	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
	}
	// Increase is 256Mi, but headroom is only ~148Mi (2Gi - 1900Mi).
	err := r.checkQuotaCompatibility(context.Background(), "default", nil, "", current, target)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "exceed ResourceQuota")
}

func TestCheckQuotaHeadroom_ResourceNameAliases(t *testing.T) {
	cpu100, err := resource.ParseQuantity("100m")
	require.NoError(t, err)
	cpu150, err := resource.ParseQuantity("150m")
	require.NoError(t, err)
	cpu200, err := resource.ParseQuantity("200m")
	require.NoError(t, err)
	cpu500, err := resource.ParseQuantity("500m")
	require.NoError(t, err)
	mem128, err := resource.ParseQuantity("128Mi")
	require.NoError(t, err)
	mem190, err := resource.ParseQuantity("190Mi")
	require.NoError(t, err)
	mem200, err := resource.ParseQuantity("200Mi")
	require.NoError(t, err)
	mem256, err := resource.ParseQuantity("256Mi")
	require.NoError(t, err)
	mem512, err := resource.ParseQuantity("512Mi")
	require.NoError(t, err)
	lim400, err := resource.ParseQuantity("400m")
	require.NoError(t, err)
	lim450, err := resource.ParseQuantity("450m")
	require.NoError(t, err)
	lim500, err := resource.ParseQuantity("500m")
	require.NoError(t, err)
	lim800, err := resource.ParseQuantity("800m")
	require.NoError(t, err)

	req := func(cpu, mem resource.Quantity) corev1.ResourceRequirements {
		return corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    cpu,
				corev1.ResourceMemory: mem,
			},
		}
	}
	reqLim := func(cpu, mem, limCPU, limMem resource.Quantity) corev1.ResourceRequirements {
		return corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    cpu,
				corev1.ResourceMemory: mem,
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    limCPU,
				corev1.ResourceMemory: limMem,
			},
		}
	}

	tests := []struct {
		name    string
		hard    corev1.ResourceList
		used    corev1.ResourceList
		current corev1.ResourceRequirements
		target  corev1.ResourceRequirements
		wantErr string
	}{
		{
			name:    "cpu alias blocks increase when headroom is insufficient",
			hard:    corev1.ResourceList{corev1.ResourceCPU: cpu200},
			used:    corev1.ResourceList{corev1.ResourceCPU: cpu150},
			current: req(cpu100, mem256),
			target:  req(cpu500, mem256),
			wantErr: "exceed ResourceQuota",
		},
		{
			name:    "requests.cpu still blocks increase when headroom is insufficient",
			hard:    corev1.ResourceList{corev1.ResourceRequestsCPU: cpu200},
			used:    corev1.ResourceList{corev1.ResourceRequestsCPU: cpu150},
			current: req(cpu100, mem256),
			target:  req(cpu500, mem256),
			wantErr: "exceed ResourceQuota",
		},
		{
			name:    "memory alias blocks increase when headroom is insufficient",
			hard:    corev1.ResourceList{corev1.ResourceMemory: mem200},
			used:    corev1.ResourceList{corev1.ResourceMemory: mem190},
			current: req(cpu100, mem128),
			target:  req(cpu100, mem512),
			wantErr: "exceed ResourceQuota",
		},
		{
			name:    "cpu alias allows increase when headroom is sufficient",
			hard:    corev1.ResourceList{corev1.ResourceCPU: cpu500},
			used:    corev1.ResourceList{corev1.ResourceCPU: cpu100},
			current: req(cpu100, mem256),
			target:  req(cpu200, mem256),
		},
		{
			name:    "limits.cpu blocks limit increase when headroom is insufficient",
			hard:    corev1.ResourceList{corev1.ResourceLimitsCPU: lim500},
			used:    corev1.ResourceList{corev1.ResourceLimitsCPU: lim450},
			current: reqLim(cpu100, mem256, lim400, mem512),
			target:  reqLim(cpu100, mem256, lim800, mem512),
			wantErr: "exceed ResourceQuota",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			quota := corev1.ResourceQuota{
				ObjectMeta: metav1.ObjectMeta{Name: "compute"},
				Status: corev1.ResourceQuotaStatus{
					Hard: tt.hard,
					Used: tt.used,
				},
			}
			got := checkQuotaHeadroom(quota, tt.current, tt.target)
			if tt.wantErr == "" {
				assert.NoError(t, got)
				return
			}
			require.Error(t, got)
			assert.Contains(t, got.Error(), tt.wantErr)
		})
	}
}

func TestCheckQuotaCompatibility_LimitsAboveMaximum(t *testing.T) {
	lr := &corev1.LimitRange{
		ObjectMeta: metav1.ObjectMeta{Name: "limits", Namespace: "default"},
		Spec: corev1.LimitRangeSpec{
			Limits: []corev1.LimitRangeItem{
				{
					Type: corev1.LimitTypeContainer,
					Max: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("2"),
						corev1.ResourceMemory: resource.MustParse("2Gi"),
					},
				},
			},
		},
	}
	scheme := testScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lr).Build()
	r := NewAttunePolicyReconciler()
	r.Client = c

	// Requests are within bounds, but limits exceed the LimitRange max.
	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("1"),
			corev1.ResourceMemory: resource.MustParse("1Gi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("3"),
			corev1.ResourceMemory: resource.MustParse("3Gi"),
		},
	}
	err := r.checkQuotaCompatibility(context.Background(), "default", nil, "", zeroCurrent, target)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "limit")
	assert.Contains(t, err.Error(), "exceeds LimitRange maximum")
}

func TestCheckQuotaCompatibility_MemoryLimitAboveMaximum(t *testing.T) {
	lr := &corev1.LimitRange{
		ObjectMeta: metav1.ObjectMeta{Name: "limits", Namespace: "default"},
		Spec: corev1.LimitRangeSpec{
			Limits: []corev1.LimitRangeItem{
				{
					Type: corev1.LimitTypeContainer,
					Max: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("2Gi"),
					},
				},
			},
		},
	}
	scheme := testScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lr).Build()
	r := NewAttunePolicyReconciler()
	r.Client = c

	// CPU limit is within bounds, but memory limit exceeds the LimitRange max.
	target := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("1"),
			corev1.ResourceMemory: resource.MustParse("1Gi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("2"),
			corev1.ResourceMemory: resource.MustParse("4Gi"),
		},
	}
	err := r.checkQuotaCompatibility(context.Background(), "default", nil, "", zeroCurrent, target)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "memory limit")
	assert.Contains(t, err.Error(), "exceeds LimitRange maximum")
}

// ---------- EstimatedMonthlySavings ----------

func TestComputeSavings_EstimatedMonthlySavings(t *testing.T) {
	scheme := testScheme()
	r := NewAttunePolicyReconciler()
	r.Client = fake.NewClientBuilder().WithScheme(scheme).Build()
	recommendations := []attunev1alpha1.WorkloadRecommendation{
		{
			Workload: "test",
			Kind:     "Deployment",
			Containers: []attunev1alpha1.ContainerRecommendation{
				{
					Name: "main",
					Current: attunev1alpha1.ResourceValues{
						CPURequest:    resource.MustParse("1000m"),
						MemoryRequest: resource.MustParse("1Gi"),
					},
					Recommended: attunev1alpha1.ResourceValues{
						CPURequest:    resource.MustParse("500m"),
						MemoryRequest: resource.MustParse("512Mi"),
					},
				},
			},
		},
	}

	savings, _ := r.computeSavings(recommendations, nil, nil, nil)
	assert.NotEmpty(t, savings.EstimatedMonthlySavings)
	// 0.5 cores * $0.031/hr * 730 hrs + 0.5 GiB * $0.004/hr * 730 hrs
	// = $11.315 + $1.46 = $12.78
	assert.Equal(t, "$12.78", savings.EstimatedMonthlySavings)
}

// ---------- Custom CostPricing ----------

func TestComputeSavings_CustomCostPricing(t *testing.T) {
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CostPricing: &attunev1alpha1.CostPricing{
				CPUPerCoreHour:   "0.10",
				MemoryPerGiBHour: "0.01",
			},
		},
	}
	scheme := testScheme()
	r := NewAttunePolicyReconciler()
	r.Client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(defaults).Build()
	recommendations := []attunev1alpha1.WorkloadRecommendation{
		{
			Workload: "test",
			Kind:     "Deployment",
			Containers: []attunev1alpha1.ContainerRecommendation{
				{
					Name: "main",
					Current: attunev1alpha1.ResourceValues{
						CPURequest:    resource.MustParse("1000m"),
						MemoryRequest: resource.MustParse("1Gi"),
					},
					Recommended: attunev1alpha1.ResourceValues{
						CPURequest:    resource.MustParse("500m"),
						MemoryRequest: resource.MustParse("512Mi"),
					},
				},
			},
		},
	}

	savings, _ := r.computeSavings(recommendations, defaults, nil, nil)
	// 0.5 cores * $0.10/hr * 730 hrs + 0.5 GiB * $0.01/hr * 730 hrs
	// = $36.50 + $3.65 = $40.15
	assert.Equal(t, "$40.15", savings.EstimatedMonthlySavings)
}

// ---------- setFailedCondition conflict retry ----------

func TestSetFailedCondition_SuccessOnFirstAttempt(t *testing.T) {
	scheme := testScheme()
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-policy", Namespace: "default"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(policy).
		WithStatusSubresource(&attunev1alpha1.AttunePolicy{}).
		Build()
	r := NewAttunePolicyReconciler()
	r.Client = c
	r.Scheme = scheme

	r.setFailedCondition(context.Background(), policy, attunev1alpha1.ReasonInvalidConfig, "bad config")

	cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionReady)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, attunev1alpha1.ReasonInvalidConfig, cond.Reason)
	assert.Equal(t, "bad config", cond.Message)
}

func TestSetFailedCondition_ConflictRetrySucceeds(t *testing.T) {
	scheme := testScheme()
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-policy", Namespace: "default"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(policy).
		WithStatusSubresource(&attunev1alpha1.AttunePolicy{}).
		Build()

	var updateCalls atomic.Int32
	wrappedClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(policy).
		WithStatusSubresource(&attunev1alpha1.AttunePolicy{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				call := updateCalls.Add(1)
				if call == 1 {
					return apierrors.NewConflict(schema.GroupResource{Group: "attune.io", Resource: "attunepolicies"}, "test-policy", fmt.Errorf("conflict"))
				}
				return cl.Status().Update(ctx, obj, opts...)
			},
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()

	r := NewAttunePolicyReconciler()
	r.Client = wrappedClient
	r.Scheme = scheme
	r.setFailedCondition(context.Background(), policy, attunev1alpha1.ReasonInvalidConfig, "retry test")

	assert.Equal(t, int32(2), updateCalls.Load(), "expected 2 update calls (1 conflict + 1 success)")

	cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionReady)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, attunev1alpha1.ReasonInvalidConfig, cond.Reason)
}

func TestSetFailedCondition_ExhaustedRetries(t *testing.T) {
	scheme := testScheme()
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-policy", Namespace: "default"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(policy).
		WithStatusSubresource(&attunev1alpha1.AttunePolicy{}).
		Build()

	var updateCalls atomic.Int32
	wrappedClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(policy).
		WithStatusSubresource(&attunev1alpha1.AttunePolicy{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(_ context.Context, _ client.Client, _ string, _ client.Object, _ ...client.SubResourceUpdateOption) error {
				updateCalls.Add(1)
				return apierrors.NewConflict(schema.GroupResource{Group: "attune.io", Resource: "attunepolicies"}, "test-policy", fmt.Errorf("conflict"))
			},
			Get: func(ctx context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()

	r := NewAttunePolicyReconciler()
	r.Client = wrappedClient
	r.Scheme = scheme
	r.setFailedCondition(context.Background(), policy, attunev1alpha1.ReasonInvalidConfig, "exhausted test")

	// 3 attempts in the for loop, all return conflict
	assert.Equal(t, int32(3), updateCalls.Load(), "expected 3 update attempts before exhaustion")
}

func TestSetFailedCondition_NonConflictError(t *testing.T) {
	scheme := testScheme()
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-policy", Namespace: "default"},
	}

	var updateCalls atomic.Int32
	wrappedClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(policy).
		WithStatusSubresource(&attunev1alpha1.AttunePolicy{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(_ context.Context, _ client.Client, _ string, _ client.Object, _ ...client.SubResourceUpdateOption) error {
				updateCalls.Add(1)
				return fmt.Errorf("connection refused")
			},
		}).
		Build()

	r := NewAttunePolicyReconciler()
	r.Client = wrappedClient
	r.Scheme = scheme
	r.setFailedCondition(context.Background(), policy, attunev1alpha1.ReasonInvalidConfig, "non-conflict test")

	// Non-conflict error should not retry
	assert.Equal(t, int32(1), updateCalls.Load(), "expected exactly 1 update call for non-conflict error")
}

func TestSetFailedCondition_RefetchFailure(t *testing.T) {
	scheme := testScheme()
	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-policy", Namespace: "default"},
	}

	var updateCalls atomic.Int32
	wrappedClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(policy).
		WithStatusSubresource(&attunev1alpha1.AttunePolicy{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(_ context.Context, _ client.Client, _ string, _ client.Object, _ ...client.SubResourceUpdateOption) error {
				updateCalls.Add(1)
				return apierrors.NewConflict(schema.GroupResource{Group: "attune.io", Resource: "attunepolicies"}, "test-policy", fmt.Errorf("conflict"))
			},
			Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
				return fmt.Errorf("API server unreachable")
			},
		}).
		Build()

	r := NewAttunePolicyReconciler()
	r.Client = wrappedClient
	r.Scheme = scheme
	r.setFailedCondition(context.Background(), policy, attunev1alpha1.ReasonInvalidConfig, "refetch failure test")

	// Conflict on first update, then re-fetch fails -> returns immediately
	assert.Equal(t, int32(1), updateCalls.Load(), "expected 1 update call when re-fetch fails")
}

// ---------- setCooldownStatus ----------

func TestSetCooldownStatus_NoReverts(t *testing.T) {
	r := NewAttunePolicyReconciler()
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Cooldown: &metav1.Duration{Duration: 10 * time.Minute},
			},
		},
	}
	r.setCooldownStatus(policy)
	require.NotNil(t, policy.Status.Cooldown)
	assert.Equal(t, 10*time.Minute, policy.Status.Cooldown.EffectiveCooldown.Duration)
	assert.Equal(t, int32(1), policy.Status.Cooldown.BackoffMultiplier)
	assert.Equal(t, int32(0), policy.Status.Cooldown.ConsecutiveReverts)
}

func TestSetCooldownStatus_WithReverts(t *testing.T) {
	r := NewAttunePolicyReconciler()
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Cooldown: &metav1.Duration{Duration: 10 * time.Minute},
			},
		},
		Status: attunev1alpha1.AttunePolicyStatus{
			ResizeHistory: []attunev1alpha1.ResizeHistoryEntry{
				{Result: attunev1alpha1.ResizeResultReverted},
				{Result: attunev1alpha1.ResizeResultReverted},
				{Result: attunev1alpha1.ResizeResultReverted},
			},
		},
	}
	r.setCooldownStatus(policy)
	require.NotNil(t, policy.Status.Cooldown)
	// 3 reverts = 2^3 = 8x multiplier
	assert.Equal(t, int32(8), policy.Status.Cooldown.BackoffMultiplier)
	assert.Equal(t, 80*time.Minute, policy.Status.Cooldown.EffectiveCooldown.Duration)
	assert.Equal(t, int32(3), policy.Status.Cooldown.ConsecutiveReverts)
}

func TestSetCooldownStatus_CappedAt16x(t *testing.T) {
	r := NewAttunePolicyReconciler()
	entries := make([]attunev1alpha1.ResizeHistoryEntry, 10)
	for i := range entries {
		entries[i].Result = attunev1alpha1.ResizeResultReverted
	}
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Cooldown: &metav1.Duration{Duration: time.Hour},
			},
		},
		Status: attunev1alpha1.AttunePolicyStatus{
			ResizeHistory: entries,
		},
	}
	r.setCooldownStatus(policy)
	require.NotNil(t, policy.Status.Cooldown)
	// Capped at 2^4 = 16x
	assert.Equal(t, int32(16), policy.Status.Cooldown.BackoffMultiplier)
	assert.Equal(t, 16*time.Hour, policy.Status.Cooldown.EffectiveCooldown.Duration)
}

// ---------- setScheduleBlockedCondition ----------

func TestSetScheduleBlockedCondition_NoSchedule(t *testing.T) {
	r := NewAttunePolicyReconciler()
	policy := &attunev1alpha1.AttunePolicy{}
	r.setScheduleBlockedCondition(policy, true)
	cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionScheduleBlocked)
	assert.Nil(t, cond, "should not set condition when no schedule")
}

func TestSetScheduleBlockedCondition_DaysOfWeekWithoutWindows(t *testing.T) {
	r := NewAttunePolicyReconciler()
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Schedule: &attunev1alpha1.ResizeSchedule{
					DaysOfWeek: []string{"Monday"},
				},
			},
		},
	}
	r.setScheduleBlockedCondition(policy, false)
	cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionScheduleBlocked)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, attunev1alpha1.ReasonOutsideWindow, cond.Reason)

	r.setScheduleBlockedCondition(policy, true)
	cond = meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionScheduleBlocked)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, attunev1alpha1.ReasonInsideWindow, cond.Reason)
}

func TestSetScheduleBlockedCondition_OutsideWindow(t *testing.T) {
	r := NewAttunePolicyReconciler()
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Schedule: &attunev1alpha1.ResizeSchedule{
					Windows: []attunev1alpha1.TimeWindow{{Start: "02:00", End: "06:00"}},
				},
			},
		},
	}
	r.setScheduleBlockedCondition(policy, false)
	cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionScheduleBlocked)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, attunev1alpha1.ReasonOutsideWindow, cond.Reason)
	assert.Contains(t, cond.Message, "outside the configured schedule window")
	assert.NotContains(t, cond.Message, "Resizes deferred")
}

func TestSetScheduleBlockedCondition_EqualWindowExplainsWhy(t *testing.T) {
	r := NewAttunePolicyReconciler()
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Schedule: &attunev1alpha1.ResizeSchedule{
					Windows: []attunev1alpha1.TimeWindow{{Start: "02:00", End: "02:00"}},
				},
			},
		},
	}
	r.setScheduleBlockedCondition(policy, false)
	cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionScheduleBlocked)
	require.NotNil(t, cond)
	assert.Equal(t, attunev1alpha1.ReasonOutsideWindow, cond.Reason)
	assert.Contains(t, cond.Message, "never opens")
}

func TestSetScheduleBlockedCondition_InsideWindow(t *testing.T) {
	r := NewAttunePolicyReconciler()
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Schedule: &attunev1alpha1.ResizeSchedule{
					Windows: []attunev1alpha1.TimeWindow{{Start: "02:00", End: "06:00"}},
				},
			},
		},
	}
	r.setScheduleBlockedCondition(policy, true)
	cond := meta.FindStatusCondition(policy.Status.Conditions, attunev1alpha1.ConditionScheduleBlocked)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, attunev1alpha1.ReasonInsideWindow, cond.Reason)
}

// ---------- getRateWindow ----------

func TestGetRateWindow_DefaultsFallbackToQueryStep(t *testing.T) {
	r := NewAttunePolicyReconciler()
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			MetricsSource: attunev1alpha1.MetricsSource{
				QueryStep: &metav1.Duration{Duration: 15 * time.Minute},
			},
		},
	}
	got := r.getRateWindow(policy)
	assert.Equal(t, 15*time.Minute, got)
}

func TestGetRateWindow_ExplicitValue(t *testing.T) {
	r := NewAttunePolicyReconciler()
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			MetricsSource: attunev1alpha1.MetricsSource{
				RateWindow: &metav1.Duration{Duration: 2 * time.Minute},
			},
		},
	}
	got := r.getRateWindow(policy)
	assert.Equal(t, 2*time.Minute, got)
}

func TestGetRateWindow_ClampedMin(t *testing.T) {
	r := NewAttunePolicyReconciler()
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			MetricsSource: attunev1alpha1.MetricsSource{
				RateWindow: &metav1.Duration{Duration: 5 * time.Second},
			},
		},
	}
	got := r.getRateWindow(policy)
	assert.Equal(t, 30*time.Second, got, "should clamp to 30s minimum")
}

func TestGetRateWindow_QueryStepFallbackKeeps30sFloor(t *testing.T) {
	r := NewAttunePolicyReconciler()
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			MetricsSource: attunev1alpha1.MetricsSource{
				QueryStep: &metav1.Duration{Duration: 10 * time.Second},
			},
		},
	}
	got := r.getRateWindow(policy)
	assert.Equal(t, 30*time.Second, got, "unset rateWindow must not inherit a 10s queryStep")
}

func TestGetRateWindow_InheritedHistoryClamps(t *testing.T) {
	r := NewAttunePolicyReconciler()
	recorder := events.NewFakeRecorder(10)
	r.Recorder = recorder

	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default", UID: "uid-rate"},
		Spec: attunev1alpha1.AttunePolicySpec{
			MetricsSource: attunev1alpha1.MetricsSource{
				RateWindow: &metav1.Duration{Duration: 2 * time.Hour},
			},
		},
	}
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			MetricsSource: &attunev1alpha1.MetricsSource{
				HistoryWindow: &metav1.Duration{Duration: time.Hour},
			},
		},
	}
	inherited := pkgdefaults.MergeDefaults(policy, defaults)
	assert.Contains(t, inherited, "historyWindow")

	got := r.getRateWindow(policy)
	assert.Equal(t, time.Hour, got)
	select {
	case event := <-recorder.Events:
		assert.Contains(t, event, "ConfigClamped")
		assert.Contains(t, event, "rateWindow 2h0m0s clamped to historyWindow 1h0m0s")
	default:
		t.Fatal("expected ConfigClamped for inherited history")
	}
	r.getRateWindow(policy)
	select {
	case event := <-recorder.Events:
		t.Fatalf("duplicate clamp event: %s", event)
	default:
	}

	t.Run("long inherited history stays", func(t *testing.T) {
		rec := events.NewFakeRecorder(10)
		rr := NewAttunePolicyReconciler()
		rr.Recorder = rec
		longPolicy := &attunev1alpha1.AttunePolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default", UID: "uid-long"},
			Spec: attunev1alpha1.AttunePolicySpec{
				MetricsSource: attunev1alpha1.MetricsSource{
					RateWindow: &metav1.Duration{Duration: 200 * time.Hour},
				},
			},
		}
		longDefaults := &attunev1alpha1.AttuneDefaults{
			Spec: attunev1alpha1.AttuneDefaultsSpec{
				MetricsSource: &attunev1alpha1.MetricsSource{
					HistoryWindow: &metav1.Duration{Duration: 336 * time.Hour},
				},
			},
		}
		pkgdefaults.MergeDefaults(longPolicy, longDefaults)
		assert.Equal(t, 200*time.Hour, rr.getRateWindow(longPolicy))
		select {
		case event := <-rec.Events:
			t.Fatalf("unexpected clamp event: %s", event)
		default:
		}
	})

	t.Run("policy history wins", func(t *testing.T) {
		rec := events.NewFakeRecorder(10)
		rr := NewAttunePolicyReconciler()
		rr.Recorder = rec
		own := &attunev1alpha1.AttunePolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default", UID: "uid-own"},
			Spec: attunev1alpha1.AttunePolicySpec{
				MetricsSource: attunev1alpha1.MetricsSource{
					HistoryWindow: &metav1.Duration{Duration: 4 * time.Hour},
					RateWindow:    &metav1.Duration{Duration: 2 * time.Hour},
				},
			},
		}
		short := &attunev1alpha1.AttuneDefaults{
			Spec: attunev1alpha1.AttuneDefaultsSpec{
				MetricsSource: &attunev1alpha1.MetricsSource{
					HistoryWindow: &metav1.Duration{Duration: time.Hour},
				},
			},
		}
		pkgdefaults.MergeDefaults(own, short)
		assert.Equal(t, 2*time.Hour, rr.getRateWindow(own))
		select {
		case event := <-rec.Events:
			t.Fatalf("unexpected clamp event: %s", event)
		default:
		}
	})
}

// ---------- emitEventOnce suppression ----------

func TestEmitEventOnce_Suppressed(t *testing.T) {
	r := NewAttunePolicyReconciler()

	var emitted bool
	r.Recorder = &fakeEventRecorder{emitFunc: func() { emitted = true }}

	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-policy",
			Namespace: "default",
			UID:       "uid-123",
			Annotations: map[string]string{
				annotationSuppressWarnings: "HPAConflict,ConfigClamped",
			},
		},
	}

	// Emit with a reason that IS suppressed.
	r.emitEventOnce(policy, corev1.EventTypeWarning, "HPAConflict", "config", "HPA conflict on %s", "web")
	assert.False(t, emitted, "suppressed reason should not emit an event")

	// Emit with a reason that is NOT suppressed.
	r.emitEventOnce(policy, corev1.EventTypeWarning, "ResizeFailed", "resize", "resize failed")
	assert.True(t, emitted, "non-suppressed reason should emit an event")
}

// fakeEventRecorder captures whether Eventf was called.
type fakeEventRecorder struct {
	emitFunc func()
}

func (f *fakeEventRecorder) Eventf(regarding, related runtime.Object, eventtype, reason, action, note string, args ...interface{}) {
	if f.emitFunc != nil {
		f.emitFunc()
	}
}

// ---------- updateStatusWithRetry ----------

func TestUpdateStatusWithRetry_FetchError(t *testing.T) {
	scheme := testScheme()

	policy := &attunev1alpha1.AttunePolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-policy",
			Namespace:       "default",
			ResourceVersion: "1",
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(policy).
		WithStatusSubresource(policy).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(_ context.Context, _ client.Client, _ string, _ client.Object, _ ...client.SubResourceUpdateOption) error {
				return apierrors.NewConflict(schema.GroupResource{}, "test-policy", fmt.Errorf("conflict"))
			},
			Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
				return fmt.Errorf("network error")
			},
		}).
		Build()

	r := NewAttunePolicyReconciler()
	r.Client = fakeClient
	r.Scheme = scheme

	err := r.updateStatusWithRetry(context.Background(), policy, types.NamespacedName{Name: "test-policy", Namespace: "default"}, nil, false, time.Time{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "network error")
}

// ---------- newSafetyMonitor ----------

func TestNewSafetyMonitor_NoThrottleChecker(t *testing.T) {
	r := NewAttunePolicyReconciler()
	r.Clientset = kubefake.NewSimpleClientset()

	// mockCollector does not implement ThrottleChecker.
	collector := &mockCollector{}
	monitor := r.newSafetyMonitor(logr.Discard(), collector)
	assert.NotNil(t, monitor)
}

func TestNewSafetyMonitor_WithThrottleChecker(t *testing.T) {
	r := NewAttunePolicyReconciler()
	r.Clientset = kubefake.NewSimpleClientset()

	collector := &mockThrottleCollector{throttleRatio: 0.5}
	monitor := r.newSafetyMonitor(logr.Discard(), collector)
	assert.NotNil(t, monitor)
}

func TestNewSafetyMonitor_WithSLOGuardrails(t *testing.T) {
	r := NewAttunePolicyReconciler()
	r.Clientset = kubefake.NewSimpleClientset()

	// mockCollector implements Query() which satisfies SLOQuerier.
	collector := &mockCollector{}
	guardrails := []attunev1alpha1.SLOGuardrail{
		{
			Name:       "p99-latency",
			Query:      `histogram_quantile(0.99, rate(http_request_duration_seconds_bucket[5m]))`,
			Threshold:  "0.5",
			Comparison: "below",
		},
	}
	monitor := r.newSafetyMonitor(logr.Discard(), collector, guardrails)
	assert.NotNil(t, monitor)
}

func TestNewSafetyMonitor_EmptyGuardrails(t *testing.T) {
	r := NewAttunePolicyReconciler()
	r.Clientset = kubefake.NewSimpleClientset()

	// Pass guardrails variadic but with an empty slice: should not enter SLO path.
	collector := &mockCollector{}
	monitor := r.newSafetyMonitor(logr.Discard(), collector, []attunev1alpha1.SLOGuardrail{})
	assert.NotNil(t, monitor)
}

// ---------- checkQuotaCompatibility List failure paths ----------

func TestCheckQuotaCompatibility_ListError(t *testing.T) {
	cpu100, err := resource.ParseQuantity("100m")
	require.NoError(t, err)
	cpu500, err := resource.ParseQuantity("500m")
	require.NoError(t, err)
	mem256, err := resource.ParseQuantity("256Mi")
	require.NoError(t, err)

	increase := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    cpu500,
			corev1.ResourceMemory: mem256,
		},
	}
	decrease := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    cpu100,
			corev1.ResourceMemory: mem256,
		},
	}
	currentHigh := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    cpu500,
			corev1.ResourceMemory: mem256,
		},
	}

	tests := []struct {
		name      string
		failOn    func(client.ObjectList) bool
		current   corev1.ResourceRequirements
		target    corev1.ResourceRequirements
		wantErr   bool
		errSubstr string
	}{
		{
			name: "ResourceQuota list error blocks request increase",
			failOn: func(list client.ObjectList) bool {
				_, ok := list.(*corev1.ResourceQuotaList)
				return ok
			},
			current:   zeroCurrent,
			target:    increase,
			wantErr:   true,
			errSubstr: "ResourceQuota list unavailable; skipping request or limit increase; check RBAC list/watch on resourcequotas and limitranges",
		},
		{
			name: "ResourceQuota list error allows decrease",
			failOn: func(list client.ObjectList) bool {
				_, ok := list.(*corev1.ResourceQuotaList)
				return ok
			},
			current: currentHigh,
			target:  decrease,
		},
		{
			name: "LimitRange list error blocks request increase",
			failOn: func(list client.ObjectList) bool {
				_, ok := list.(*corev1.LimitRangeList)
				return ok
			},
			current:   zeroCurrent,
			target:    increase,
			wantErr:   true,
			errSubstr: "LimitRange list unavailable; skipping request or limit increase; check RBAC list/watch on resourcequotas and limitranges",
		},
		{
			name: "LimitRange list error blocks limit increase",
			failOn: func(list client.ObjectList) bool {
				_, ok := list.(*corev1.LimitRangeList)
				return ok
			},
			current: currentHigh,
			target: corev1.ResourceRequirements{
				Requests: currentHigh.Requests,
				Limits: corev1.ResourceList{
					corev1.ResourceCPU: cpu500,
				},
			},
			wantErr:   true,
			errSubstr: "LimitRange list unavailable; skipping request or limit increase; check RBAC list/watch on resourcequotas and limitranges",
		},
		{
			name: "LimitRange list error allows decrease",
			failOn: func(list client.ObjectList) bool {
				_, ok := list.(*corev1.LimitRangeList)
				return ok
			},
			current: currentHigh,
			target:  decrease,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := testScheme()
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if tt.failOn(list) {
							return fmt.Errorf("simulated list failure")
						}
						return cl.List(ctx, list, opts...)
					},
				}).
				Build()

			r := NewAttunePolicyReconciler()
			r.Client = c

			got := r.checkQuotaCompatibility(context.Background(), "default", nil, "", tt.current, tt.target)
			if !tt.wantErr {
				assert.NoError(t, got)
				return
			}
			require.Error(t, got)
			assert.Contains(t, got.Error(), tt.errSubstr)
		})
	}
}

// ---------- SetNowFunc nil path ----------

func TestSetNowFunc_NilClearsToRealTime(t *testing.T) {
	r := NewAttunePolicyReconciler()

	// Set a fake clock.
	fixed := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	r.SetNowFunc(func() time.Time { return fixed })
	assert.Equal(t, fixed, r.now(), "expected fake clock to be used")

	// Clear back to nil; should revert to real time.
	r.SetNowFunc(nil)

	got := r.now()
	assert.WithinDuration(t, time.Now(), got, 2*time.Second, "expected real time after clearing clock")
}

// ---------- Strengthened newSafetyMonitor tests ----------

func TestNewSafetyMonitor_NoThrottleChecker_DoesNotRevertOnThrottle(t *testing.T) {
	r := NewAttunePolicyReconciler()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "app", Ready: true, RestartCount: 0, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			},
		},
	}
	r.Clientset = kubefake.NewSimpleClientset(pod)

	// mockCollector does NOT implement ThrottleChecker.
	collector := &mockCollector{}
	monitor := r.newSafetyMonitor(logr.Discard(), collector)
	require.NotNil(t, monitor)

	record := safety.ResizeRecord{
		PodName:      "test-pod",
		Namespace:    "default",
		Container:    "app",
		ResizedAt:    time.Now().Add(-10 * time.Minute),
		RestartCount: 0,
	}
	verdict, err := monitor.CheckPod(context.Background(), record, time.Now())
	assert.NoError(t, err)
	assert.True(t, verdict.Safe, "expected safe verdict when no throttle checker is configured")
	assert.Empty(t, verdict.Reason)
}

func TestNewSafetyMonitor_WithThrottleChecker_DetectsThrottle(t *testing.T) {
	r := NewAttunePolicyReconciler()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "app", Ready: true, RestartCount: 0, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			},
		},
	}
	r.Clientset = kubefake.NewSimpleClientset(pod)

	// High throttle ratio should trigger a revert.
	collector := &mockThrottleCollector{throttleRatio: 0.9}
	monitor := r.newSafetyMonitor(logr.Discard(), collector)
	require.NotNil(t, monitor)

	record := safety.ResizeRecord{
		PodName:      "test-pod",
		Namespace:    "default",
		Container:    "app",
		ResizedAt:    time.Now().Add(-10 * time.Minute),
		RestartCount: 0,
	}
	verdict, err := monitor.CheckPod(context.Background(), record, time.Now())
	assert.NoError(t, err)
	assert.False(t, verdict.Safe, "expected unsafe verdict with high throttle ratio")
	assert.Equal(t, "throttle", verdict.Reason)
}

func TestNewSafetyMonitor_WithSLOGuardrails_DetectsBreachedSLO(t *testing.T) {
	r := NewAttunePolicyReconciler()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "app", Ready: true, RestartCount: 0, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			},
		},
	}
	r.Clientset = kubefake.NewSimpleClientset(pod)

	// SLO query returns 1.2 which is above the threshold of 0.5 -> breached.
	collector := &mockCollector{
		queryFunc: func(_ context.Context, _ string, _ time.Time) (float64, error) {
			return 1.2, nil
		},
	}
	guardrails := []attunev1alpha1.SLOGuardrail{
		{
			Name:       "p99-latency",
			Query:      `histogram_quantile(0.99, rate(http_request_duration_seconds_bucket[5m]))`,
			Threshold:  "0.5",
			Comparison: "above",
		},
	}
	monitor := r.newSafetyMonitor(logr.Discard(), collector, guardrails)
	require.NotNil(t, monitor)

	record := safety.ResizeRecord{
		PodName:      "test-pod",
		Namespace:    "default",
		Container:    "app",
		ResizedAt:    time.Now().Add(-10 * time.Minute),
		RestartCount: 0,
	}
	verdict, err := monitor.CheckPod(context.Background(), record, time.Now())
	assert.NoError(t, err)
	assert.False(t, verdict.Safe, "expected unsafe verdict when SLO guardrail is breached")
	assert.Equal(t, "slo:p99-latency", verdict.Reason)
}

func TestNewSafetyMonitor_EmptyGuardrails_NoSLOCheck(t *testing.T) {
	r := NewAttunePolicyReconciler()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "app", Ready: true, RestartCount: 0, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			},
		},
	}
	r.Clientset = kubefake.NewSimpleClientset(pod)

	// queryFunc should NOT be called because guardrails is empty.
	queryCalled := false
	collector := &mockCollector{
		queryFunc: func(_ context.Context, _ string, _ time.Time) (float64, error) {
			queryCalled = true
			return 999, nil
		},
	}
	monitor := r.newSafetyMonitor(logr.Discard(), collector, []attunev1alpha1.SLOGuardrail{})
	require.NotNil(t, monitor)

	record := safety.ResizeRecord{
		PodName:      "test-pod",
		Namespace:    "default",
		Container:    "app",
		ResizedAt:    time.Now().Add(-10 * time.Minute),
		RestartCount: 0,
	}
	verdict, err := monitor.CheckPod(context.Background(), record, time.Now())
	assert.NoError(t, err)
	assert.True(t, verdict.Safe, "expected safe verdict with empty guardrails")
	assert.False(t, queryCalled, "SLO query should not be called when guardrails is empty")
}
