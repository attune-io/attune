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

package resize

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	resourcehelper "k8s.io/component-helpers/resource"
)

// ReasonEnvelopeConstraint is the resize history reason when a container
// increase is skipped because of pod-level spec.resources.
const ReasonEnvelopeConstraint = "envelope_constraint"

// Pod-level envelope snapshot. These keys are not prefixes of the
// per-container original-request annotations or the HPA baselines.
const (
	AnnotationOriginalPodResources     = "attune.io/original-pod-resources"
	AnnotationOriginalPodCPURequest    = "attune.io/original-pod-cpu-request"
	AnnotationOriginalPodMemoryRequest = "attune.io/original-pod-memory-request"
	AnnotationOriginalPodCPULimit      = "attune.io/original-pod-cpu-limit"
	AnnotationOriginalPodMemoryLimit   = "attune.io/original-pod-memory-limit"

	// Baseline is the envelope before Attune's first raise. It is not
	// cleared when resize tracking ends.
	AnnotationEnvelopeBaseline              = "attune.io/envelope-baseline"
	AnnotationEnvelopeBaselineCPURequest    = "attune.io/envelope-baseline-cpu-request"
	AnnotationEnvelopeBaselineMemoryRequest = "attune.io/envelope-baseline-memory-request"
	AnnotationEnvelopeBaselineCPULimit      = "attune.io/envelope-baseline-cpu-limit"
	AnnotationEnvelopeBaselineMemoryLimit   = "attune.io/envelope-baseline-memory-limit"

	// Last-written is the envelope Attune last sent, not a floor.
	AnnotationEnvelopeLastCPURequest    = "attune.io/envelope-last-written-cpu-request"
	AnnotationEnvelopeLastMemoryRequest = "attune.io/envelope-last-written-memory-request"
	AnnotationEnvelopeLastCPULimit      = "attune.io/envelope-last-written-cpu-limit"
	AnnotationEnvelopeLastMemoryLimit   = "attune.io/envelope-last-written-memory-limit"
)

const (
	EnvelopeRestoreRestored  = "restored"
	EnvelopeRestoreMissing   = "missing"
	EnvelopeRestoreMalformed = "malformed"
	EnvelopeRestoreExceeds   = "exceeds"
)

// EnvelopeSkipMessage is the ResizeSkipped event detail for an envelope skip.
const EnvelopeSkipMessage = "pod-level resource envelope would be exceeded"

// EnvelopeInput is the live pod, planned container target, and cluster/policy
// flags used to decide raise vs skip.
type EnvelopeInput struct {
	Pod             *corev1.Pod
	Container       string
	Target          corev1.ResourceRequirements
	InPlace         bool
	RequestsOnlyCPU bool
	RequestsOnlyMem bool
}

// EnvelopeDecision is the raise-or-skip result. Raised is a copy of the
// existing envelope (never a newly invented spec.resources).
type EnvelopeDecision struct {
	Skip   bool
	Reason string
	Raised *corev1.ResourceRequirements
}

// EvaluateEnvelope decides whether a planned container resize must be skipped
// or whether an existing pod-level envelope should be raised to cover it.
// A nil pod.Spec.Resources is left untouched.
func EvaluateEnvelope(in EnvelopeInput) EnvelopeDecision {
	if in.Pod == nil || in.Pod.Spec.Resources == nil {
		return EnvelopeDecision{}
	}
	planned := applyPlannedContainer(in.Pod, in.Container, in.Target)
	raised := RaiseToCover(planned)
	if requestsOnlyBurstableWouldLiftLimit(in, raised) {
		return EnvelopeDecision{Skip: true, Reason: ReasonEnvelopeConstraint}
	}
	if !in.InPlace && increaseExceedsCurrentEnvelope(in.Pod, planned, in.Container, in.Target) {
		return EnvelopeDecision{Skip: true, Reason: ReasonEnvelopeConstraint}
	}
	return EnvelopeDecision{Raised: raised}
}

// DecideCreateEnvelope chooses raise vs keep-original after CREATE container
// mutations. Skip means the admission handler must not apply the mutation:
// RequestsOnly plus Burstable would lift a user limit, and the mutated
// containers no longer fit the original envelope.
func DecideCreateEnvelope(pod *corev1.Pod, requestsOnlyCPU, requestsOnlyMem bool) EnvelopeDecision {
	if pod == nil || pod.Spec.Resources == nil {
		return EnvelopeDecision{}
	}
	raised := RaiseToCover(pod)
	probe := pod
	if pod.Status.QOSClass == "" {
		inferred := pod.DeepCopy()
		if envelopeIsGuaranteed(pod.Spec.Resources) {
			inferred.Status.QOSClass = corev1.PodQOSGuaranteed
		} else {
			inferred.Status.QOSClass = corev1.PodQOSBurstable
		}
		probe = inferred
	}
	if requestsOnlyBurstableWouldLiftLimit(EnvelopeInput{
		Pod:             probe,
		RequestsOnlyCPU: requestsOnlyCPU,
		RequestsOnlyMem: requestsOnlyMem,
	}, raised) {
		if containersExceedEnvelope(pod, pod.Spec.Resources) {
			return EnvelopeDecision{Skip: true, Reason: ReasonEnvelopeConstraint}
		}
		return EnvelopeDecision{}
	}
	return EnvelopeDecision{Raised: raised}
}

// EnvelopeCoversContainers reports whether env is at least the container
// request sum and each container limit for CPU and memory. A nil envelope
// does not cover the pod.
func EnvelopeCoversContainers(pod *corev1.Pod, env *corev1.ResourceRequirements) bool {
	if pod == nil || env == nil {
		return false
	}
	return !containersExceedEnvelope(pod, env)
}

func containersExceedEnvelope(pod *corev1.Pod, env *corev1.ResourceRequirements) bool {
	if pod == nil || env == nil {
		return false
	}
	for _, res := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		sumReq := sumContainerRequests(pod, res)
		if envReq, ok := envelopeQuantity(env.Requests, res); ok && sumReq.Cmp(envReq) > 0 {
			return true
		}
		if envLim, ok := envelopeQuantity(env.Limits, res); ok && sumReq.Cmp(envLim) > 0 {
			return true
		}
		if maxCL, ok := maxContainerLimit(pod, res); ok {
			if envLim, has := envelopeQuantity(env.Limits, res); has && maxCL.Cmp(envLim) > 0 {
				return true
			}
		}
	}
	return false
}

// RaiseToCover returns a copy of pod.Spec.Resources whose requests cover the
// sum of container requests and whose existing limits cover the max of the
// current limit, the needed request, and the max single container limit.
// It never shrinks the envelope and never invents a missing envelope or limit.
func RaiseToCover(pod *corev1.Pod) *corev1.ResourceRequirements {
	if pod == nil || pod.Spec.Resources == nil {
		return nil
	}
	raised := pod.Spec.Resources.DeepCopy()
	if raised == nil {
		return nil
	}
	for _, res := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		sumReq := sumContainerRequests(pod, res)
		needed := sumReq
		if cur, ok := envelopeQuantity(pod.Spec.Resources.Requests, res); ok && cur.Cmp(needed) > 0 {
			needed = cur.DeepCopy()
		}
		_, hadReq := envelopeQuantity(pod.Spec.Resources.Requests, res)
		if hadReq || !sumReq.IsZero() {
			if raised.Requests == nil {
				raised.Requests = corev1.ResourceList{}
			}
			raised.Requests[res] = needed
		}
		curLim, hasLim := envelopeQuantity(pod.Spec.Resources.Limits, res)
		if !hasLim {
			continue
		}
		if raised.Limits == nil {
			raised.Limits = corev1.ResourceList{}
		}
		newLim := qtyMax(curLim, needed)
		if maxCL, ok := maxContainerLimit(pod, res); ok {
			newLim = qtyMax(newLim, maxCL)
		}
		if req, ok := envelopeQuantity(raised.Requests, res); ok && req.Cmp(newLim) > 0 {
			newLim = req.DeepCopy()
		}
		raised.Limits[res] = newLim
	}
	return raised
}

// ShrinkEnvelope copies pod.Spec.Resources and lowers CPU and memory
// requests to max(baseline, sumContainerRequests). Limits move only as
// the QoS rules allow. nil means do not write spec.resources.
// The function never invents an envelope, never raises, and never
// returns a quantity below the container sum or below a single
// container limit.
func ShrinkEnvelope(pod *corev1.Pod, baseline *corev1.ResourceRequirements, requestsOnlyCPU, requestsOnlyMem bool) *corev1.ResourceRequirements {
	if pod == nil || pod.Spec.Resources == nil {
		return nil
	}
	current := pod.Spec.Resources
	out := current.DeepCopy()
	if out == nil {
		return nil
	}
	guaranteed := shrinkClassGuaranteed(pod)
	for _, res := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		cur, has := envelopeQuantity(current.Requests, res)
		if !has {
			continue
		}
		sum := sumContainerRequests(pod, res)
		floor := cur.DeepCopy()
		if baseline != nil {
			if bq, ok := envelopeQuantity(baseline.Requests, res); ok {
				floor = bq.DeepCopy()
			}
		}
		desired := qtyMax(floor, sum)
		if desired.Cmp(cur) >= 0 {
			continue
		}
		requestsOnly := requestsOnlyCPU
		if res == corev1.ResourceMemory {
			requestsOnly = requestsOnlyMem
		}
		curLim, hasLim := envelopeQuantity(current.Limits, res)
		if guaranteed {
			if !hasLim {
				continue
			}
			// The floor is the baseline request, not a Burstable limit that
			// was left behind when the envelope became Guaranteed.
			if maxCL, ok := maxContainerLimit(pod, res); ok && maxCL.Cmp(desired) > 0 {
				desired = maxCL.DeepCopy()
			}
			if desired.Cmp(cur) >= 0 {
				continue
			}
			setEnvelopeQty(out, true, res, desired)
			setEnvelopeQty(out, false, res, desired)
			continue
		}
		if hasLim && desired.Cmp(curLim) > 0 {
			continue
		}
		setEnvelopeQty(out, true, res, desired)
		if !hasLim || requestsOnly {
			continue
		}
		newLim := desired.DeepCopy()
		if maxCL, ok := maxContainerLimit(pod, res); ok {
			newLim = qtyMax(newLim, maxCL)
		}
		if baseLim, ok := envelopeQuantity(baselineLimits(baseline), res); ok {
			newLim = qtyMax(newLim, baseLim)
		}
		if newLim.Cmp(curLim) > 0 {
			continue
		}
		setEnvelopeQty(out, false, res, newLim)
	}
	if requirementsQOS(*current) != requirementsQOS(*out) {
		return nil
	}
	if !envelopeStrictlySmaller(current, out) {
		return nil
	}
	return out
}

func shrinkClassGuaranteed(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	switch pod.Status.QOSClass {
	case corev1.PodQOSGuaranteed:
		return true
	case corev1.PodQOSBurstable, corev1.PodQOSBestEffort:
		return false
	default:
		return envelopeIsGuaranteed(pod.Spec.Resources)
	}
}

func baselineLimits(baseline *corev1.ResourceRequirements) corev1.ResourceList {
	if baseline == nil {
		return nil
	}
	return baseline.Limits
}

func setEnvelopeQty(env *corev1.ResourceRequirements, request bool, res corev1.ResourceName, q resource.Quantity) {
	if request {
		if env.Requests == nil {
			env.Requests = corev1.ResourceList{}
		}
		env.Requests[res] = q.DeepCopy()
		return
	}
	if env.Limits == nil {
		env.Limits = corev1.ResourceList{}
	}
	env.Limits[res] = q.DeepCopy()
}

func envelopeStrictlySmaller(current, out *corev1.ResourceRequirements) bool {
	smaller := false
	for _, res := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		for _, request := range []bool{true, false} {
			var curList, outList corev1.ResourceList
			if request {
				curList, outList = current.Requests, out.Requests
			} else {
				curList, outList = current.Limits, out.Limits
			}
			cq, cok := envelopeQuantity(curList, res)
			oq, ook := envelopeQuantity(outList, res)
			if cok && ook {
				if oq.Cmp(cq) > 0 {
					return false
				}
				if oq.Cmp(cq) < 0 {
					smaller = true
				}
			}
		}
	}
	return smaller
}

// StampEnvelopeBaseline records the pre-raise envelope. A later call does
// not lift an existing marker.
func StampEnvelopeBaseline(pod *corev1.Pod, env *corev1.ResourceRequirements) {
	if pod == nil || env == nil {
		return
	}
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	if pod.Annotations[AnnotationEnvelopeBaseline] != "" {
		return
	}
	pod.Annotations[AnnotationEnvelopeBaseline] = "true"
	writeEnvelopeQuantities(pod.Annotations, env, true)
}

// StampEnvelopeLastWritten records the envelope Attune is admitting or
// has just written. It is not a floor.
func StampEnvelopeLastWritten(pod *corev1.Pod, env *corev1.ResourceRequirements) {
	if pod == nil || env == nil {
		return
	}
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	writeEnvelopeQuantities(pod.Annotations, env, false)
}

func writeEnvelopeQuantities(ann map[string]string, env *corev1.ResourceRequirements, baseline bool) {
	if ann == nil || env == nil {
		return
	}
	reqCPU, reqMem := AnnotationEnvelopeLastCPURequest, AnnotationEnvelopeLastMemoryRequest
	limCPU, limMem := AnnotationEnvelopeLastCPULimit, AnnotationEnvelopeLastMemoryLimit
	if baseline {
		reqCPU, reqMem = AnnotationEnvelopeBaselineCPURequest, AnnotationEnvelopeBaselineMemoryRequest
		limCPU, limMem = AnnotationEnvelopeBaselineCPULimit, AnnotationEnvelopeBaselineMemoryLimit
	}
	note := func(key string, list corev1.ResourceList, res corev1.ResourceName) {
		q, ok := envelopeQuantity(list, res)
		if !ok {
			return
		}
		ann[key] = q.String()
	}
	note(reqCPU, env.Requests, corev1.ResourceCPU)
	note(reqMem, env.Requests, corev1.ResourceMemory)
	note(limCPU, env.Limits, corev1.ResourceCPU)
	note(limMem, env.Limits, corev1.ResourceMemory)
}

// ParseEnvelopeBaseline reads the baseline annotation. A parse error is
// reported and the live envelope must be left alone.
func ParseEnvelopeBaseline(ann map[string]string) (*corev1.ResourceRequirements, error) {
	return parseEnvelopeAnnotations(ann, true)
}

// ParseEnvelopeLastWritten reads the last-written annotation.
func ParseEnvelopeLastWritten(ann map[string]string) (*corev1.ResourceRequirements, error) {
	return parseEnvelopeAnnotations(ann, false)
}

func parseEnvelopeAnnotations(ann map[string]string, baseline bool) (*corev1.ResourceRequirements, error) {
	if ann == nil {
		return nil, nil
	}
	if baseline && ann[AnnotationEnvelopeBaseline] == "" {
		return nil, nil
	}
	reqCPU, reqMem := AnnotationEnvelopeLastCPURequest, AnnotationEnvelopeLastMemoryRequest
	limCPU, limMem := AnnotationEnvelopeLastCPULimit, AnnotationEnvelopeLastMemoryLimit
	if baseline {
		reqCPU, reqMem = AnnotationEnvelopeBaselineCPURequest, AnnotationEnvelopeBaselineMemoryRequest
		limCPU, limMem = AnnotationEnvelopeBaselineCPULimit, AnnotationEnvelopeBaselineMemoryLimit
	}
	out := &corev1.ResourceRequirements{}
	var saw bool
	for _, item := range []struct {
		key     string
		request bool
		res     corev1.ResourceName
	}{
		{reqCPU, true, corev1.ResourceCPU},
		{reqMem, true, corev1.ResourceMemory},
		{limCPU, false, corev1.ResourceCPU},
		{limMem, false, corev1.ResourceMemory},
	} {
		raw := ann[item.key]
		if raw == "" {
			continue
		}
		q, err := resource.ParseQuantity(raw)
		if err != nil {
			return nil, fmt.Errorf("parsing %s: %w", item.key, err)
		}
		setEnvelopeQty(out, item.request, item.res, q)
		saw = true
	}
	if !saw {
		return nil, nil
	}
	return out, nil
}

func requestsOnlyBurstableWouldLiftLimit(in EnvelopeInput, raised *corev1.ResourceRequirements) bool {
	if in.Pod.Status.QOSClass != corev1.PodQOSBurstable || raised == nil {
		return false
	}
	env := in.Pod.Spec.Resources
	if env == nil {
		return false
	}
	return wouldLiftLimit(env, raised, corev1.ResourceCPU, in.RequestsOnlyCPU) ||
		wouldLiftLimit(env, raised, corev1.ResourceMemory, in.RequestsOnlyMem)
}

func wouldLiftLimit(current, raised *corev1.ResourceRequirements, res corev1.ResourceName, requestsOnly bool) bool {
	if !requestsOnly {
		return false
	}
	curLim, has := envelopeQuantity(current.Limits, res)
	if !has {
		return false
	}
	newLim, ok := envelopeQuantity(raised.Limits, res)
	if !ok {
		return false
	}
	return newLim.Cmp(curLim) > 0
}

func increaseExceedsCurrentEnvelope(pod, planned *corev1.Pod, container string, target corev1.ResourceRequirements) bool {
	env := pod.Spec.Resources
	if env == nil {
		return false
	}
	for _, res := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		if !resourceIncreases(pod, container, target, res) {
			continue
		}
		plannedReq := containerRequest(planned, container, res)
		sumReq := sumContainerRequests(planned, res)
		if envReq, ok := envelopeQuantity(env.Requests, res); ok {
			if plannedReq.Cmp(envReq) > 0 || sumReq.Cmp(envReq) > 0 {
				return true
			}
		}
		if envLim, ok := envelopeQuantity(env.Limits, res); ok {
			if plannedReq.Cmp(envLim) > 0 || sumReq.Cmp(envLim) > 0 {
				return true
			}
			if plannedLim, hasLim := containerLimit(planned, container, res); hasLim && plannedLim.Cmp(envLim) > 0 {
				return true
			}
		}
	}
	return false
}

func resourceIncreases(pod *corev1.Pod, container string, target corev1.ResourceRequirements, res corev1.ResourceName) bool {
	current := containerResources(pod, container)
	if tReq, ok := envelopeQuantity(target.Requests, res); ok {
		if cReq, cok := envelopeQuantity(current.Requests, res); !cok || tReq.Cmp(cReq) > 0 {
			return true
		}
	}
	if tLim, ok := envelopeQuantity(target.Limits, res); ok {
		if cLim, cok := envelopeQuantity(current.Limits, res); !cok || tLim.Cmp(cLim) > 0 {
			return true
		}
	}
	return false
}

func applyPlannedContainer(pod *corev1.Pod, container string, target corev1.ResourceRequirements) *corev1.Pod {
	planned := pod.DeepCopy()
	idx, isInit := findContainer(planned, container)
	if idx < 0 {
		return planned
	}
	if isInit {
		planned.Spec.InitContainers[idx].Resources = MergeResources(planned.Spec.InitContainers[idx].Resources, target)
	} else {
		planned.Spec.Containers[idx].Resources = MergeResources(planned.Spec.Containers[idx].Resources, target)
	}
	return planned
}

// sumContainerRequests is the container aggregate admission compares with
// spec.resources.requests. AggregateContainerRequests keeps a one-shot init
// as a competing maximum and adds only the native sidecars declared before
// that init. PodRequests is the wrong call here: a set pod-level request
// replaces this sum, and overhead is included.
func sumContainerRequests(pod *corev1.Pod, res corev1.ResourceName) resource.Quantity {
	if pod == nil {
		return zeroQuantity(res)
	}
	reqs := resourcehelper.AggregateContainerRequests(pod, resourcehelper.PodResourcesOptions{})
	q, ok := reqs[res]
	if !ok {
		return zeroQuantity(res)
	}
	return q.DeepCopy()
}

func maxContainerLimit(pod *corev1.Pod, res corev1.ResourceName) (resource.Quantity, bool) {
	var max resource.Quantity
	found := false
	eachContainerResources(pod, func(rr corev1.ResourceRequirements) {
		q, ok := envelopeQuantity(rr.Limits, res)
		if !ok {
			return
		}
		if !found || q.Cmp(max) > 0 {
			max = q.DeepCopy()
			found = true
		}
	})
	return max, found
}

func eachContainerResources(pod *corev1.Pod, fn func(corev1.ResourceRequirements)) {
	if pod == nil {
		return
	}
	for i := range pod.Spec.InitContainers {
		fn(pod.Spec.InitContainers[i].Resources)
	}
	for i := range pod.Spec.Containers {
		fn(pod.Spec.Containers[i].Resources)
	}
}

func containerResources(pod *corev1.Pod, name string) corev1.ResourceRequirements {
	if pod == nil {
		return corev1.ResourceRequirements{}
	}
	idx, isInit := findContainer(pod, name)
	if idx < 0 {
		return corev1.ResourceRequirements{}
	}
	if isInit {
		return pod.Spec.InitContainers[idx].Resources
	}
	return pod.Spec.Containers[idx].Resources
}

func containerRequest(pod *corev1.Pod, name string, res corev1.ResourceName) resource.Quantity {
	q, _ := envelopeQuantity(containerResources(pod, name).Requests, res)
	return q
}

func containerLimit(pod *corev1.Pod, name string, res corev1.ResourceName) (resource.Quantity, bool) {
	return envelopeQuantity(containerResources(pod, name).Limits, res)
}

func envelopeQuantity(list corev1.ResourceList, res corev1.ResourceName) (resource.Quantity, bool) {
	if list == nil {
		return resource.Quantity{}, false
	}
	q, ok := list[res]
	return q, ok
}

func qtyMax(a, b resource.Quantity) resource.Quantity {
	if a.Cmp(b) >= 0 {
		return a.DeepCopy()
	}
	return b.DeepCopy()
}

func zeroQuantity(res corev1.ResourceName) resource.Quantity {
	if res == corev1.ResourceCPU {
		return resource.Quantity{Format: resource.DecimalSI}
	}
	return resource.Quantity{Format: resource.BinarySI}
}

func envelopeIsGuaranteed(env *corev1.ResourceRequirements) bool {
	if env == nil {
		return false
	}
	cpuReq, hasCPUReq := envelopeQuantity(env.Requests, corev1.ResourceCPU)
	cpuLim, hasCPULim := envelopeQuantity(env.Limits, corev1.ResourceCPU)
	memReq, hasMemReq := envelopeQuantity(env.Requests, corev1.ResourceMemory)
	memLim, hasMemLim := envelopeQuantity(env.Limits, corev1.ResourceMemory)
	if !hasCPUReq || !hasCPULim || !hasMemReq || !hasMemLim {
		return false
	}
	return cpuReq.Equal(cpuLim) && memReq.Equal(memLim)
}

// PodEnvelopePatch returns annotation keys to set and keys to JSON-null
// for the pre-raise spec.resources. An empty result means do not touch
// the envelope keys. pre is the pre-resize pod. liveAnn is the annotation
// map from the live Get, before this persist writes resized-at.
func PodEnvelopePatch(pre *corev1.Pod, liveAnn map[string]string, inPlace, observationOpen bool) (map[string]string, []string) {
	if !inPlace || pre == nil || pre.Spec.Resources == nil {
		return nil, nil
	}
	marker := ""
	if liveAnn != nil {
		marker = liveAnn[AnnotationOriginalPodResources]
	}
	if marker != "" && observationOpen {
		return nil, nil
	}
	sets := map[string]string{AnnotationOriginalPodResources: "true"}
	var clears []string
	note := func(key string, list corev1.ResourceList, name corev1.ResourceName) {
		q, ok := envelopeQuantity(list, name)
		if !ok {
			if liveAnn != nil && liveAnn[key] != "" {
				clears = append(clears, key)
			}
			return
		}
		sets[key] = q.String()
	}
	env := pre.Spec.Resources
	note(AnnotationOriginalPodCPURequest, env.Requests, corev1.ResourceCPU)
	note(AnnotationOriginalPodMemoryRequest, env.Requests, corev1.ResourceMemory)
	note(AnnotationOriginalPodCPULimit, env.Limits, corev1.ResourceCPU)
	note(AnnotationOriginalPodMemoryLimit, env.Limits, corev1.ResourceMemory)
	return sets, clears
}

// RestoredPodEnvelope returns the spec.resources to assign on revert, or
// nil when the live envelope must stay. pod container specs are the
// post-revert targets. The function does not mutate pod. err is set only
// when a snapshot quantity does not parse.
func RestoredPodEnvelope(pod *corev1.Pod) (*corev1.ResourceRequirements, string, error) {
	if pod == nil || pod.Annotations[AnnotationOriginalPodResources] == "" {
		return nil, EnvelopeRestoreMissing, nil
	}
	parsed := map[string]resource.Quantity{}
	for _, key := range []string{
		AnnotationOriginalPodCPURequest,
		AnnotationOriginalPodMemoryRequest,
		AnnotationOriginalPodCPULimit,
		AnnotationOriginalPodMemoryLimit,
	} {
		raw := pod.Annotations[key]
		if raw == "" {
			continue
		}
		q, err := resource.ParseQuantity(raw)
		if err != nil {
			return nil, EnvelopeRestoreMalformed, fmt.Errorf("parsing %s: %w", key, err)
		}
		parsed[key] = q
	}

	var candidate *corev1.ResourceRequirements
	if pod.Spec.Resources != nil {
		candidate = pod.Spec.Resources.DeepCopy()
	} else {
		candidate = &corev1.ResourceRequirements{}
	}
	overlay := func(list corev1.ResourceList, key string, res corev1.ResourceName) corev1.ResourceList {
		q, ok := parsed[key]
		if !ok {
			if list != nil {
				delete(list, res)
			}
			return list
		}
		if list == nil {
			list = corev1.ResourceList{}
		}
		list[res] = q
		return list
	}
	candidate.Requests = overlay(candidate.Requests, AnnotationOriginalPodCPURequest, corev1.ResourceCPU)
	candidate.Requests = overlay(candidate.Requests, AnnotationOriginalPodMemoryRequest, corev1.ResourceMemory)
	candidate.Limits = overlay(candidate.Limits, AnnotationOriginalPodCPULimit, corev1.ResourceCPU)
	candidate.Limits = overlay(candidate.Limits, AnnotationOriginalPodMemoryLimit, corev1.ResourceMemory)
	if len(candidate.Requests) == 0 {
		candidate.Requests = nil
	}
	if len(candidate.Limits) == 0 {
		candidate.Limits = nil
	}
	if containersExceedEnvelope(pod, candidate) {
		return nil, EnvelopeRestoreExceeds, nil
	}
	return candidate, EnvelopeRestoreRestored, nil
}
