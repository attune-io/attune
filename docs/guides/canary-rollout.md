# Canary Rollout

Canary mode resizes a small percentage of pods first, watches them for safety
violations, and only proceeds to the full fleet after the observation period
passes without issues.

## Configuring canary rollout

```yaml
spec:
  cpu:
    maxChangePercent: 50       # max CPU change per resize cycle
  memory:
    maxChangePercent: 30       # max memory change per resize cycle
  updateStrategy:
    type: Canary
    canary:
      percentage: 10          # resize 10% of pods first
      observationPeriod: 30m  # example first window; omit or 0s for 5m
      autoPromote: true       # example; default is false
    cooldown: 2h               # example; omit for 1h
    autoRevert: true           # default
```

| Field | Description |
|-------|-------------|
| `canary.percentage` | Percentage of eligible pods to resize in the first wave |
| `canary.observationPeriod` | How long the operator monitors canary pods before proceeding. Omit or `0s` for 5m. |
| `canary.autoPromote` | Automatically promote to full fleet after observation passes without reverts (default: false) |
| `cpu.maxChangePercent` | Maximum CPU change per resize cycle (default 50%) |
| `memory.maxChangePercent` | Maximum memory change per resize cycle (default 30%) |
| `cooldown` | Minimum time between successive resizes of the same workload. Omit for 1h. |
| `autoRevert` | Automatically restore original resources on safety violation (default: true) |

!!! note
    At least one pod is always selected, even if `percentage` would calculate
    to zero. For a 3-replica Deployment with `percentage: 10`, one pod is
    resized.

## Step-by-step process

1. **Recommendations computed**: the estimator chain produces per-container
   targets based on Prometheus data.
2. **Canary selection**: the operator picks `(percentage * eligible) / 100`
   pods, as a whole number, and at least one when any pod is eligible.
   Only running pods without an active resize or pending deletion qualify.
   Pods already listed in `status.canary.pods` stay in that wave, including
   while a resize is still in progress. A new pod is added only when a
   listed pod is gone and the wave is still short.
   Names are sorted, so a reshuffled list does not swap the wave.
3. **In-place resize**: the operator calls `UpdateResize` on each selected pod.
4. **Observation**: `status.canary.startTime` is set only after a successful
   in-place canary resize. During the effective observation period after
   that resize (`safetyObservationPeriod`, otherwise
   `canary.observationPeriod`, otherwise 5m), the safety monitor checks for
   OOMKill, restart spikes, pod NotReady, CPU throttle, and SLO guardrail
   breaches. An `evaluationWindow` longer than that period is evaluated
   after it. Promotion waits for the longer of that observation period and
   the longest guardrail `evaluationWindow`, and only when the metrics
   source can run the guardrail query. A missing window counts as 5m. VPA
   does not extend the wait. Skipped cycles (budget, node pressure,
   already at target) do not start the clock.
5. **Verdict**: if that app's canary pods remain healthy through that wait,
   **that app** is promoted (`status.canary.workloads[].phase=FullRollout`).
   Other apps on the same policy keep watching. Policy `status.canary.phase`
   becomes `FullRollout` only when every listed app has been promoted.
   A revert on one app resets that app's clock only.
6. **Isolation**: while an app is still in canary, CREATE initial sizing,
   startup boost, and HPA retune do not apply to the rest of that app
   (or to other apps). New pods stay at their template size until that
   app is promoted (or the assigned pod name is already in
   `status.canary.workloads[].pods`). ReplicaSet CREATE often has an empty
   `metadata.name`; that empty name is not treated as a slice identity.
   Selector-based policies are included: the CREATE webhook fetches the
   owning Deployment/StatefulSet/DaemonSet and matches `targetRef.selector`.
7. **Cooldown**: the operator waits for that workload's `cooldown` before
   resizing it again. Other apps on the policy are not locked.

## Monitoring canary pods

The operator tracks which pods were selected for the canary subset in
`status.canary.pods` and per app in `status.canary.workloads`. The
`kubectl attune status` CANARY column shows `CanaryInProgress (1/2 apps)`
when some apps are promoted and others are still watching. List the
per-app rows:

```bash
kubectl get attunepolicy my-app -o jsonpath='{.status.canary.workloads}' | jq .
```

Watch resize events:

```bash
kubectl get events --field-selector reason=Resized -w
```

Check which pods have been resized:

```bash
kubectl get pods -l app=my-app -o custom-columns=\
NAME:.metadata.name,\
CPU_REQ:.spec.containers[0].resources.requests.cpu,\
MEM_REQ:.spec.containers[0].resources.requests.memory
```

## Handling auto-revert

When the safety monitor detects a problem, it reverts the pod's resources
and records the event in `.status.resizeHistory` with `result: Reverted`.

```bash
kubectl get attunepolicy my-app -o jsonpath='{.status.resizeHistory}' | jq '.[] | select(.result=="Reverted")'
```

!!! warning
    If you see repeated reverts, review the `reason` field (oomkill, restart, throttle, slo:&lt;name&gt;,
    notready) and consider increasing the overhead or adjusting bounds
    before retrying.

## Promoting from canary to full fleet

### Automatic promotion

When `autoPromote: true`, the operator handles promotion automatically:

1. After the canary pods pass the longer of the observation period and the
   longest guardrail `evaluationWindow`, measured from the successful
   in-place resize, with zero reverts, the operator sets
   `status.canary.phase: FullRollout`. That longer wait applies only when
   the metrics source can run the guardrail query. A missing window counts
   as 5m. VPA does not extend the wait.
2. On the next reconcile, all eligible pods are resized (same as Auto mode).
3. If any revert occurs during observation, promotion is blocked, the
   observation clock is cleared, and a new watch starts after the next
   successful in-place resize after the revert. The operator continues
   resizing only the canary subset until that new watch passes.

Check the canary phase:

```bash
kubectl get attunepolicy my-app -o jsonpath='{.status.canary.phase}'
# CanaryInProgress -> FullRollout
```

**Spec change resets the canary cycle.** If you edit the policy spec
(e.g., change `percentile` or `overhead`) while a canary cycle is in
progress or in `FullRollout`, the operator resets the observation timer.
The new configuration is re-validated from scratch before promotion.

### Manual promotion

When `autoPromote` is false (default), promote to **Auto** mode manually
after canary pods have run successfully through multiple cooldown cycles:

```bash
kubectl patch attunepolicy my-app --type merge \
  -p '{"spec":{"updateStrategy":{"type":"Auto"}}}'
```

Or increase the canary percentage gradually:

```bash
kubectl patch attunepolicy my-app --type merge \
  -p '{"spec":{"updateStrategy":{"canary":{"percentage":50}}}}'
```

## Rollback

To stop all resizing immediately, switch back to Recommend mode:

```bash
kubectl patch attunepolicy my-app --type merge \
  -p '{"spec":{"updateStrategy":{"type":"Recommend"}}}'
```

!!! tip
    Existing pod resources are not reverted when you change modes. Pods keep
    their current allocations; only future resize operations are affected.
