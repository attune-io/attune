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

package defaults

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
)

func ptrInt32(v int32) *int32 { return &v }
func ptrBool(v bool) *bool    { return &v }
func ptrStr(v string) *string { return &v }

func quantityPtr(s string) *resource.Quantity {
	q := resource.MustParse(s)
	return &q
}

func TestApplyBuiltInDefaults_ExcludeFromHistoryStaysNil(t *testing.T) {
	t.Parallel()
	falseVal := false

	bare := &attunev1alpha1.AttunePolicy{}
	ApplyBuiltInDefaults(bare)
	assert.Nil(t, bare.Spec.CPU.StartupBoost)

	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			CPU: attunev1alpha1.ResourceConfig{
				StartupBoost: &attunev1alpha1.StartupBoost{
					Multiplier: "2.0",
					Duration:   metav1.Duration{Duration: time.Minute},
				},
			},
		},
	}
	ApplyBuiltInDefaults(policy)
	require.NotNil(t, policy.Spec.CPU.StartupBoost)
	assert.Nil(t, policy.Spec.CPU.StartupBoost.ExcludeFromHistory)

	policy.Spec.CPU.StartupBoost.ExcludeFromHistory = &falseVal
	ApplyBuiltInDefaults(policy)
	require.NotNil(t, policy.Spec.CPU.StartupBoost.ExcludeFromHistory)
	assert.False(t, *policy.Spec.CPU.StartupBoost.ExcludeFromHistory)
}

func TestMergeDefaults_ExcludeFromHistory(t *testing.T) {
	t.Parallel()
	falseVal := false
	trueVal := true
	defaults := &attunev1alpha1.AttuneDefaults{
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CPU: &attunev1alpha1.ResourceConfig{
				StartupBoost: &attunev1alpha1.StartupBoost{
					Multiplier:         "3.0",
					Duration:           metav1.Duration{Duration: 2 * time.Minute},
					ExcludeFromHistory: &falseVal,
				},
			},
		},
	}
	inheritedPolicy := &attunev1alpha1.AttunePolicy{}
	MergeDefaults(inheritedPolicy, defaults)
	require.NotNil(t, inheritedPolicy.Spec.CPU.StartupBoost)
	require.NotNil(t, inheritedPolicy.Spec.CPU.StartupBoost.ExcludeFromHistory)
	assert.False(t, *inheritedPolicy.Spec.CPU.StartupBoost.ExcludeFromHistory)

	defaults.Spec.CPU.StartupBoost.ExcludeFromHistory = &trueVal
	own := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			CPU: attunev1alpha1.ResourceConfig{
				StartupBoost: &attunev1alpha1.StartupBoost{
					Multiplier: "2.0",
					Duration:   metav1.Duration{Duration: time.Minute},
				},
			},
		},
	}
	MergeDefaults(own, defaults)
	assert.Equal(t, "2.0", own.Spec.CPU.StartupBoost.Multiplier)
	assert.Nil(t, own.Spec.CPU.StartupBoost.ExcludeFromHistory)
}

func TestApplyBuiltInDefaults_FillsAllFields(t *testing.T) {
	policy := &attunev1alpha1.AttunePolicy{}
	ApplyBuiltInDefaults(policy)

	assert.Equal(t, attunev1alpha1.DefaultUpdateType, policy.Spec.UpdateStrategy.Type)
	assert.NotNil(t, policy.Spec.CPU.MaxChangePercent)
	assert.Equal(t, attunev1alpha1.DefaultCPUMaxChangePercent, *policy.Spec.CPU.MaxChangePercent)
	assert.NotNil(t, policy.Spec.Memory.MaxChangePercent)
	assert.Equal(t, attunev1alpha1.DefaultMemoryMaxChangePercent, *policy.Spec.Memory.MaxChangePercent)
	assert.NotNil(t, policy.Spec.Memory.DecreaseUsageMarginPercent)
	assert.Equal(t, attunev1alpha1.DefaultDecreaseUsageMarginPercent, *policy.Spec.Memory.DecreaseUsageMarginPercent)
	assert.NotNil(t, policy.Spec.UpdateStrategy.Cooldown)
	assert.NotNil(t, policy.Spec.UpdateStrategy.AutoRevert)
	assert.True(t, *policy.Spec.UpdateStrategy.AutoRevert)
	assert.Equal(t, attunev1alpha1.DefaultResizeMethod, policy.Spec.UpdateStrategy.ResizeMethod)
	assert.NotNil(t, policy.Spec.MetricsSource.MinimumDataPoints)
	assert.Equal(t, attunev1alpha1.DefaultMinimumDataPoints, *policy.Spec.MetricsSource.MinimumDataPoints)
	assert.NotNil(t, policy.Spec.MetricsSource.HistoryWindow)
	assert.NotNil(t, policy.Spec.MetricsSource.QueryStep)
	assert.Equal(t, attunev1alpha1.DefaultQueryStep, policy.Spec.MetricsSource.QueryStep.Duration)
	assert.Equal(t, attunev1alpha1.DefaultPodAggregation, policy.Spec.MetricsSource.PodAggregation)
	assert.NotNil(t, policy.Spec.CPU.ControlledValues)
	assert.Equal(t, attunev1alpha1.DefaultControlledValues, *policy.Spec.CPU.ControlledValues)
	assert.Nil(t, policy.Spec.CPU.LimitMultiplier)
	assert.Nil(t, policy.Spec.Memory.LimitMultiplier)
	assert.NotNil(t, policy.Spec.Memory.ControlledValues)
	assert.Equal(t, attunev1alpha1.DefaultControlledValues, *policy.Spec.Memory.ControlledValues)
	require.NotNil(t, policy.Spec.ExcludeKnownSidecars)
	assert.True(t, *policy.Spec.ExcludeKnownSidecars)
	assert.Equal(t, attunev1alpha1.DefaultExcludeKnownSidecars, *policy.Spec.ExcludeKnownSidecars)
	assert.Equal(t, attunev1alpha1.DefaultMaxConcurrentResizes, policy.Spec.UpdateStrategy.MaxConcurrentResizes)
}

func TestApplyBuiltInDefaults_DoesNotOverrideExistingValues(t *testing.T) {
	mode := attunev1alpha1.UpdateTypeAuto
	maxCPU := int32(25)
	falseVal := false
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type: mode,
			},
			CPU: attunev1alpha1.ResourceConfig{
				MaxChangePercent: &maxCPU,
			},
			MetricsSource: attunev1alpha1.MetricsSource{
				PodAggregation: "None",
			},
			ExcludeKnownSidecars: &falseVal,
		},
	}
	ApplyBuiltInDefaults(policy)

	assert.Equal(t, mode, policy.Spec.UpdateStrategy.Type)
	assert.Equal(t, int32(25), *policy.Spec.CPU.MaxChangePercent)
	assert.Equal(t, "None", policy.Spec.MetricsSource.PodAggregation)
	require.NotNil(t, policy.Spec.ExcludeKnownSidecars)
	assert.False(t, *policy.Spec.ExcludeKnownSidecars)
}

func TestMergeDefaults_NilDefaultsIsNoOp(t *testing.T) {
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			CPU: attunev1alpha1.ResourceConfig{Percentile: 95},
		},
	}
	inherited := MergeDefaults(policy, nil)
	assert.Empty(t, inherited)
	assert.Equal(t, int32(95), policy.Spec.CPU.Percentile)
}

func TestMergeDefaults_InheritsUnsetFields(t *testing.T) {
	cooldown := &metav1.Duration{Duration: 2 * time.Hour}
	excludeKnown := false
	defaults := &attunev1alpha1.AttuneDefaults{
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CPU: &attunev1alpha1.ResourceConfig{
				Percentile: 90,
				Overhead:   "50",
			},
			Memory: &attunev1alpha1.ResourceConfig{
				Percentile: 95,
			},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Cooldown: cooldown,
			},
			ExcludeKnownSidecars: &excludeKnown,
		},
	}
	policy := &attunev1alpha1.AttunePolicy{}

	inherited := MergeDefaults(policy, defaults)

	assert.Equal(t, int32(90), policy.Spec.CPU.Percentile)
	assert.Equal(t, "50", policy.Spec.CPU.Overhead)
	assert.Equal(t, int32(95), policy.Spec.Memory.Percentile)
	assert.Equal(t, cooldown, policy.Spec.UpdateStrategy.Cooldown)
	require.NotNil(t, policy.Spec.ExcludeKnownSidecars)
	assert.False(t, *policy.Spec.ExcludeKnownSidecars)
	assert.Contains(t, inherited, "cpu.percentile")
	assert.Contains(t, inherited, "cpu.overhead")
	assert.Contains(t, inherited, "memory.percentile")
	assert.Contains(t, inherited, "cooldown")
	assert.Contains(t, inherited, "excludeKnownSidecars")
}

func TestMergeDefaults_ExcludeKnownSidecarsPolicyTakesPrecedence(t *testing.T) {
	defaultsFalse := false
	policyTrue := true
	defaults := &attunev1alpha1.AttuneDefaults{
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			ExcludeKnownSidecars: &defaultsFalse,
		},
	}
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			ExcludeKnownSidecars: &policyTrue,
		},
	}
	inherited := MergeDefaults(policy, defaults)
	assert.NotContains(t, inherited, "excludeKnownSidecars")
	require.NotNil(t, policy.Spec.ExcludeKnownSidecars)
	assert.True(t, *policy.Spec.ExcludeKnownSidecars)
}

func TestMergeDefaults_PolicyFieldsTakePrecedence(t *testing.T) {
	defaults := &attunev1alpha1.AttuneDefaults{
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CPU: &attunev1alpha1.ResourceConfig{
				Percentile: 90,
				Overhead:   "50",
			},
		},
	}
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			CPU: attunev1alpha1.ResourceConfig{
				Percentile: 99,
				Overhead:   "10",
			},
		},
	}

	inherited := MergeDefaults(policy, defaults)

	assert.Equal(t, int32(99), policy.Spec.CPU.Percentile)
	assert.Equal(t, "10", policy.Spec.CPU.Overhead)
	assert.Empty(t, inherited)
}

func TestMergeUpdateStrategy_AllFields(t *testing.T) {
	autoRevert := true
	maxConc := int32(3)
	maxTotalCPU := resource.MustParse("2000m")
	maxTotalMem := resource.MustParse("4Gi")
	tpEnabled := true
	defaults := &attunev1alpha1.UpdateStrategy{
		Type:                    attunev1alpha1.UpdateTypeAuto,
		AutoRevert:              &autoRevert,
		ResizeMethod:            attunev1alpha1.ResizeMethodInPlaceOrRecreate,
		MaxConcurrentResizes:    maxConc,
		Cooldown:                &metav1.Duration{Duration: 30 * time.Minute},
		MaxTotalCPUIncrease:     &maxTotalCPU,
		MaxTotalMemoryIncrease:  &maxTotalMem,
		Schedule:                &attunev1alpha1.ResizeSchedule{Timezone: "UTC"},
		Export:                  &attunev1alpha1.ExportConfig{ConfigMap: ptrBool(true)},
		Canary:                  &attunev1alpha1.CanaryConfig{Percentage: 10, ObservationPeriod: metav1.Duration{Duration: 5 * time.Minute}},
		SafetyObservationPeriod: &metav1.Duration{Duration: 10 * time.Minute},
		SLOGuardrails: []attunev1alpha1.SLOGuardrail{
			{Name: "p99-latency", Query: "histogram_quantile(0.99, rate(http_duration_seconds_bucket[5m]))", Threshold: "0.5"},
		},
		TemplatePersistence: &attunev1alpha1.TemplatePersistence{
			Enabled: &tpEnabled,
			When:    attunev1alpha1.TemplatePersistenceOnRecommendation,
		},
	}
	policy := &attunev1alpha1.UpdateStrategy{}

	inherited := MergeUpdateStrategy(policy, defaults)

	assert.Equal(t, attunev1alpha1.UpdateTypeAuto, policy.Type)
	assert.True(t, *policy.AutoRevert)
	assert.Equal(t, attunev1alpha1.ResizeMethodInPlaceOrRecreate, policy.ResizeMethod)
	assert.Equal(t, int32(3), policy.MaxConcurrentResizes)
	assert.NotNil(t, policy.Cooldown)
	require.NotNil(t, policy.MaxTotalCPUIncrease)
	assert.True(t, policy.MaxTotalCPUIncrease.Equal(resource.MustParse("2000m")))
	require.NotNil(t, policy.MaxTotalMemoryIncrease)
	assert.Equal(t, "4Gi", policy.MaxTotalMemoryIncrease.String())
	require.NotNil(t, policy.Schedule)
	assert.Equal(t, "UTC", policy.Schedule.Timezone)
	require.NotNil(t, policy.Export)
	assert.True(t, policy.Export.ConfigMapEnabled())
	require.NotNil(t, policy.Canary)
	assert.Equal(t, int32(10), policy.Canary.Percentage)
	assert.Equal(t, 5*time.Minute, policy.Canary.ObservationPeriod.Duration)
	require.NotNil(t, policy.SafetyObservationPeriod)
	assert.Equal(t, 10*time.Minute, policy.SafetyObservationPeriod.Duration)
	require.Len(t, policy.SLOGuardrails, 1)
	assert.Equal(t, "p99-latency", policy.SLOGuardrails[0].Name)
	require.NotNil(t, policy.TemplatePersistence)
	assert.True(t, *policy.TemplatePersistence.Enabled)
	assert.Equal(t, attunev1alpha1.TemplatePersistenceOnRecommendation, policy.TemplatePersistence.When)
	expectedInherited := []string{
		"type",
		"autoRevert",
		"resizeMethod",
		"maxConcurrentResizes",
		"cooldown",
		"maxTotalCpuIncrease",
		"maxTotalMemoryIncrease",
		"schedule",
		"export",
		"canary",
		"safetyObservationPeriod",
		"sloGuardrails",
		"templatePersistence",
	}
	assert.ElementsMatch(t, expectedInherited, inherited)
}

// ---------- Direct MergeResourceConfig tests ----------

func TestMergeResourceConfig_AllFields(t *testing.T) {
	defaults := &attunev1alpha1.ResourceConfig{
		Percentile:         90,
		Overhead:           "50",
		MinAllowed:         quantityPtr("50m"),
		MaxAllowed:         quantityPtr("4000m"),
		ControlledValues:   ptrStr("RequestsAndLimits"),
		BurstSensitivity:   ptrStr("0.3"),
		AllowDecrease:      ptrBool(true),
		MemoryFromCPURatio: ptrStr("2.0"),
		LimitMultiplier:    ptrStr("2"),
		StartupBoost:       &attunev1alpha1.StartupBoost{Multiplier: "3.0", Duration: metav1.Duration{Duration: 2 * time.Minute}},
		MaxChangePercent:   ptrInt32(50),
		MaxIncreasePercent: ptrInt32(60),
		MaxDecreasePercent: ptrInt32(30),
	}
	policy := &attunev1alpha1.ResourceConfig{}

	inherited := MergeResourceConfig(policy, defaults, "cpu", true)

	assert.Equal(t, int32(90), policy.Percentile)
	assert.Equal(t, "50", policy.Overhead)
	require.NotNil(t, policy.MinAllowed)
	assert.Equal(t, resource.MustParse("50m"), *policy.MinAllowed)
	assert.Equal(t, resource.MustParse("4000m"), *policy.MaxAllowed)
	require.NotNil(t, policy.ControlledValues)
	assert.Equal(t, "RequestsAndLimits", *policy.ControlledValues)
	require.NotNil(t, policy.BurstSensitivity)
	assert.Equal(t, "0.3", *policy.BurstSensitivity)
	require.NotNil(t, policy.AllowDecrease)
	assert.True(t, *policy.AllowDecrease)
	require.NotNil(t, policy.MemoryFromCPURatio)
	assert.Equal(t, "2.0", *policy.MemoryFromCPURatio)
	require.NotNil(t, policy.LimitMultiplier)
	assert.Equal(t, "2", *policy.LimitMultiplier)
	require.NotNil(t, policy.StartupBoost)
	assert.Equal(t, "3.0", policy.StartupBoost.Multiplier)
	assert.Equal(t, 2*time.Minute, policy.StartupBoost.Duration.Duration)
	require.NotNil(t, policy.MaxChangePercent)
	assert.Equal(t, int32(50), *policy.MaxChangePercent)
	require.NotNil(t, policy.MaxIncreasePercent)
	assert.Equal(t, int32(60), *policy.MaxIncreasePercent)
	require.NotNil(t, policy.MaxDecreasePercent)
	assert.Equal(t, int32(30), *policy.MaxDecreasePercent)
	expectedInherited := []string{
		"cpu.percentile",
		"cpu.overhead",
		"cpu.minAllowed",
		"cpu.maxAllowed",
		"cpu.controlledValues",
		"cpu.burstSensitivity",
		"cpu.allowDecrease",
		"cpu.memoryFromCpuRatio",
		"cpu.limitMultiplier",
		"cpu.startupBoost",
		"cpu.maxChangePercent",
		"cpu.maxIncreasePercent",
		"cpu.maxDecreasePercent",
	}
	assert.ElementsMatch(t, expectedInherited, inherited)
}

func TestMergeResourceConfig_NilDefaultsIsNoOp(t *testing.T) {
	policy := &attunev1alpha1.ResourceConfig{Percentile: 95}
	inherited := MergeResourceConfig(policy, nil, "cpu", true)
	assert.Empty(t, inherited)
	assert.Equal(t, int32(95), policy.Percentile)
}

func TestMergeResourceConfig_PolicyFieldsTakePrecedence(t *testing.T) {
	defaults := &attunev1alpha1.ResourceConfig{
		Percentile:         90,
		Overhead:           "50",
		ControlledValues:   ptrStr("RequestsAndLimits"),
		BurstSensitivity:   ptrStr("0.5"),
		AllowDecrease:      ptrBool(true),
		MemoryFromCPURatio: ptrStr("2.0"),
		LimitMultiplier:    ptrStr("2"),
		StartupBoost:       &attunev1alpha1.StartupBoost{Multiplier: "3.0"},
		MinAllowed:         quantityPtr("50m"),
		MaxChangePercent:   ptrInt32(50),
		MaxIncreasePercent: ptrInt32(60),
		MaxDecreasePercent: ptrInt32(30),
	}
	policy := &attunev1alpha1.ResourceConfig{
		Percentile:         99,
		Overhead:           "10",
		ControlledValues:   ptrStr("RequestsOnly"),
		BurstSensitivity:   ptrStr("0.1"),
		AllowDecrease:      ptrBool(false),
		MemoryFromCPURatio: ptrStr("4.0"),
		LimitMultiplier:    ptrStr("3"),
		StartupBoost:       &attunev1alpha1.StartupBoost{Multiplier: "2.0"},
		MinAllowed:         quantityPtr("100m"),
		MaxChangePercent:   ptrInt32(40),
		MaxIncreasePercent: ptrInt32(70),
		MaxDecreasePercent: ptrInt32(20),
	}

	inherited := MergeResourceConfig(policy, defaults, "memory", true)

	assert.Empty(t, inherited)
	assert.Equal(t, int32(99), policy.Percentile)
	assert.Equal(t, "10", policy.Overhead)
	assert.Equal(t, "RequestsOnly", *policy.ControlledValues)
	assert.Equal(t, "0.1", *policy.BurstSensitivity)
	assert.False(t, *policy.AllowDecrease)
	assert.Equal(t, "4.0", *policy.MemoryFromCPURatio)
	assert.Equal(t, "3", *policy.LimitMultiplier)
	assert.Equal(t, "2.0", policy.StartupBoost.Multiplier)
	assert.Equal(t, resource.MustParse("100m"), *policy.MinAllowed)
	assert.Equal(t, int32(40), *policy.MaxChangePercent)
	assert.Equal(t, int32(70), *policy.MaxIncreasePercent)
	assert.Equal(t, int32(20), *policy.MaxDecreasePercent)
}

func TestMergeResourceConfig_PrefixAppliedCorrectly(t *testing.T) {
	defaults := &attunev1alpha1.ResourceConfig{Percentile: 90}
	policy := &attunev1alpha1.ResourceConfig{}

	cpuInherited := MergeResourceConfig(policy, defaults, "cpu", true)
	assert.Contains(t, cpuInherited, "cpu.percentile")

	policy2 := &attunev1alpha1.ResourceConfig{}
	memInherited := MergeResourceConfig(policy2, defaults, "memory", true)
	assert.Contains(t, memInherited, "memory.percentile")
}

func TestMergeResourceConfig_LimitMultiplier(t *testing.T) {
	t.Parallel()
	defaults := &attunev1alpha1.ResourceConfig{LimitMultiplier: ptrStr("2")}

	omitted := &attunev1alpha1.ResourceConfig{}
	inherited := MergeResourceConfig(omitted, defaults, "cpu", true)
	require.NotNil(t, omitted.LimitMultiplier)
	assert.Equal(t, "2", *omitted.LimitMultiplier)
	assert.Contains(t, inherited, "cpu.limitMultiplier")

	empty := &attunev1alpha1.ResourceConfig{LimitMultiplier: ptrStr("")}
	inherited = MergeResourceConfig(empty, defaults, "memory", true)
	require.NotNil(t, empty.LimitMultiplier)
	assert.Equal(t, "2", *empty.LimitMultiplier)
	assert.Contains(t, inherited, "memory.limitMultiplier")

	three := &attunev1alpha1.ResourceConfig{LimitMultiplier: ptrStr("3")}
	inherited = MergeResourceConfig(three, defaults, "cpu", true)
	assert.Equal(t, "3", *three.LimitMultiplier)
	assert.NotContains(t, inherited, "cpu.limitMultiplier")

	one := &attunev1alpha1.ResourceConfig{LimitMultiplier: ptrStr("1")}
	inherited = MergeResourceConfig(one, defaults, "cpu", true)
	assert.Equal(t, "1", *one.LimitMultiplier)
	assert.NotContains(t, inherited, "cpu.limitMultiplier")

	only := attunev1alpha1.ControlledRequestsOnly
	requestsOnly := &attunev1alpha1.ResourceConfig{ControlledValues: &only}
	inherited = MergeResourceConfig(requestsOnly, defaults, "cpu", true)
	assert.Nil(t, requestsOnly.LimitMultiplier)
	assert.NotContains(t, inherited, "cpu.limitMultiplier")
	assert.Equal(t, attunev1alpha1.ControlledRequestsOnly, *requestsOnly.ControlledValues)

	folded := &attunev1alpha1.ResourceConfig{ControlledValues: &only}
	inherited = MergeResourceConfig(folded, defaults, "cpu", false)
	require.NotNil(t, folded.LimitMultiplier)
	assert.Equal(t, "2", *folded.LimitMultiplier)
	assert.Contains(t, inherited, "cpu.limitMultiplier")
}

func TestApplyBuiltInDefaults_OOMBumpStaysNilUntilSet(t *testing.T) {
	t.Parallel()
	bare := &attunev1alpha1.AttunePolicy{}
	ApplyBuiltInDefaults(bare)
	assert.Nil(t, bare.Spec.Memory.OOMBump)
	assert.Nil(t, bare.Spec.CPU.OOMBump)

	cpuBlock := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			CPU: attunev1alpha1.ResourceConfig{OOMBump: &attunev1alpha1.OOMBump{}},
		},
	}
	ApplyBuiltInDefaults(cpuBlock)
	require.NotNil(t, cpuBlock.Spec.CPU.OOMBump)
	assert.Nil(t, cpuBlock.Spec.CPU.OOMBump.Ratio, "CPU oomBump is rejected by the webhook and is not filled")

	empty := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			Memory: attunev1alpha1.ResourceConfig{OOMBump: &attunev1alpha1.OOMBump{}},
		},
	}
	ApplyBuiltInDefaults(empty)
	block := empty.Spec.Memory.OOMBump
	require.NotNil(t, block)
	require.NotNil(t, block.Ratio)
	assert.Equal(t, attunev1alpha1.DefaultOOMBumpRatio, *block.Ratio)
	require.NotNil(t, block.MinBump)
	assert.Equal(t, 0, block.MinBump.Cmp(attunev1alpha1.DefaultOOMBumpMinBump))
	require.NotNil(t, block.MaxBumps)
	assert.Equal(t, attunev1alpha1.DefaultOOMBumpMaxBumps, *block.MaxBumps)
	require.NotNil(t, block.Hold)
	assert.Equal(t, attunev1alpha1.DefaultOOMBumpHold, block.Hold.Duration)

	ratio := "1.5"
	explicit := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			Memory: attunev1alpha1.ResourceConfig{OOMBump: &attunev1alpha1.OOMBump{Ratio: &ratio}},
		},
	}
	ApplyBuiltInDefaults(explicit)
	assert.Equal(t, "1.5", *explicit.Spec.Memory.OOMBump.Ratio)
}

func TestMergeDefaults_OOMBump(t *testing.T) {
	t.Parallel()
	ratio := "1.5"
	defaults := &attunev1alpha1.AttuneDefaults{
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			Memory: &attunev1alpha1.ResourceConfig{
				OOMBump: &attunev1alpha1.OOMBump{Ratio: &ratio},
			},
		},
	}

	omitted := &attunev1alpha1.AttunePolicy{}
	MergeDefaults(omitted, defaults)
	require.NotNil(t, omitted.Spec.Memory.OOMBump)
	require.NotNil(t, omitted.Spec.Memory.OOMBump.Ratio)
	assert.Equal(t, "1.5", *omitted.Spec.Memory.OOMBump.Ratio)
	assert.NotSame(t, defaults.Spec.Memory.OOMBump, omitted.Spec.Memory.OOMBump)
	ApplyBuiltInDefaults(omitted)
	require.NotNil(t, omitted.Spec.Memory.OOMBump.MinBump)
	assert.Equal(t, attunev1alpha1.DefaultOOMBumpMaxBumps, *omitted.Spec.Memory.OOMBump.MaxBumps)
	// Built-in fills land on the policy copy, not on the defaults object.
	assert.Nil(t, defaults.Spec.Memory.OOMBump.MinBump)
	assert.Nil(t, defaults.Spec.Memory.OOMBump.MaxBumps)
	assert.Nil(t, defaults.Spec.Memory.OOMBump.Hold)

	emptyBlock := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			Memory: attunev1alpha1.ResourceConfig{OOMBump: &attunev1alpha1.OOMBump{}},
		},
	}
	inherited := MergeDefaults(emptyBlock, defaults)
	require.NotNil(t, emptyBlock.Spec.Memory.OOMBump.Ratio)
	assert.Equal(t, "1.5", *emptyBlock.Spec.Memory.OOMBump.Ratio)
	assert.Equal(t, []string{"memory.oomBump.ratio"}, inherited)

	policyRatio := "2"
	wins := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			Memory: attunev1alpha1.ResourceConfig{OOMBump: &attunev1alpha1.OOMBump{Ratio: &policyRatio}},
		},
	}
	inherited = MergeDefaults(wins, defaults)
	assert.Equal(t, "2", *wins.Spec.Memory.OOMBump.Ratio)
	assert.NotContains(t, inherited, "memory.oomBump.ratio")

	neither := &attunev1alpha1.AttunePolicy{}
	MergeDefaults(neither, &attunev1alpha1.AttuneDefaults{})
	ApplyBuiltInDefaults(neither)
	assert.Nil(t, neither.Spec.Memory.OOMBump)
}

func TestMergeDefaults_PartialSurgeAndOOMBumpDoNotAlias(t *testing.T) {
	t.Parallel()
	pct := int32(95)
	window := metav1.Duration{Duration: 30 * time.Minute}
	ratio := "1.5"
	minBump := resource.MustParse("100Mi")
	maxBumps := int32(3)
	hold := metav1.Duration{Duration: time.Hour}
	defaults := &attunev1alpha1.AttuneDefaults{
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CPU: &attunev1alpha1.ResourceConfig{
				Surge: &attunev1alpha1.Surge{Percentile: &pct, Window: &window},
			},
			Memory: &attunev1alpha1.ResourceConfig{
				OOMBump: &attunev1alpha1.OOMBump{
					Ratio: &ratio, MinBump: &minBump, MaxBumps: &maxBumps, Hold: &hold,
				},
			},
		},
	}
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			CPU:    attunev1alpha1.ResourceConfig{Surge: &attunev1alpha1.Surge{}},
			Memory: attunev1alpha1.ResourceConfig{OOMBump: &attunev1alpha1.OOMBump{}},
		},
	}
	MergeDefaults(policy, defaults)
	*policy.Spec.CPU.Surge.Percentile = 50
	policy.Spec.CPU.Surge.Window.Duration = time.Hour
	*policy.Spec.Memory.OOMBump.Ratio = "2"
	bumped := resource.MustParse("1Gi")
	policy.Spec.Memory.OOMBump.MinBump = &bumped
	*policy.Spec.Memory.OOMBump.MaxBumps = 9
	policy.Spec.Memory.OOMBump.Hold.Duration = 2 * time.Hour

	assert.Equal(t, int32(95), *defaults.Spec.CPU.Surge.Percentile)
	assert.Equal(t, 30*time.Minute, defaults.Spec.CPU.Surge.Window.Duration)
	assert.Equal(t, "1.5", *defaults.Spec.Memory.OOMBump.Ratio)
	assert.Equal(t, 0, defaults.Spec.Memory.OOMBump.MinBump.Cmp(resource.MustParse("100Mi")))
	assert.Equal(t, int32(3), *defaults.Spec.Memory.OOMBump.MaxBumps)
	assert.Equal(t, time.Hour, defaults.Spec.Memory.OOMBump.Hold.Duration)
}

// ---------- Direct MergeMetricsSource tests ----------

func TestMergeMetricsSource_AllFields(t *testing.T) {
	defaults := &attunev1alpha1.MetricsSource{
		HistoryWindow:     &metav1.Duration{Duration: 336 * time.Hour},
		MinimumDataPoints: ptrInt32(96),
		QueryStep:         &metav1.Duration{Duration: 10 * time.Minute},
		RateWindow:        &metav1.Duration{Duration: 15 * time.Minute},
	}
	policy := &attunev1alpha1.MetricsSource{}

	inherited := MergeMetricsSource(policy, defaults)

	require.NotNil(t, policy.HistoryWindow)
	assert.Equal(t, 336*time.Hour, policy.HistoryWindow.Duration)
	require.NotNil(t, policy.MinimumDataPoints)
	assert.Equal(t, int32(96), *policy.MinimumDataPoints)
	require.NotNil(t, policy.QueryStep)
	assert.Equal(t, 10*time.Minute, policy.QueryStep.Duration)
	require.NotNil(t, policy.RateWindow)
	assert.Equal(t, 15*time.Minute, policy.RateWindow.Duration)
	assert.Len(t, inherited, 4)
	assert.Contains(t, inherited, "historyWindow")
	assert.Contains(t, inherited, "minimumDataPoints")
	assert.Contains(t, inherited, "queryStep")
	assert.Contains(t, inherited, "rateWindow")
}

func TestMergeMetricsSource_NilDefaultsIsNoOp(t *testing.T) {
	step := &metav1.Duration{Duration: 5 * time.Minute}
	policy := &attunev1alpha1.MetricsSource{QueryStep: step}

	inherited := MergeMetricsSource(policy, nil)

	assert.Empty(t, inherited)
	assert.Equal(t, step, policy.QueryStep)
}

func TestMergeMetricsSource_PolicyFieldsTakePrecedence(t *testing.T) {
	defaults := &attunev1alpha1.MetricsSource{
		HistoryWindow:     &metav1.Duration{Duration: 336 * time.Hour},
		MinimumDataPoints: ptrInt32(96),
		QueryStep:         &metav1.Duration{Duration: 10 * time.Minute},
		RateWindow:        &metav1.Duration{Duration: 15 * time.Minute},
	}
	policy := &attunev1alpha1.MetricsSource{
		HistoryWindow:     &metav1.Duration{Duration: 168 * time.Hour},
		MinimumDataPoints: ptrInt32(48),
		QueryStep:         &metav1.Duration{Duration: 5 * time.Minute},
		RateWindow:        &metav1.Duration{Duration: 10 * time.Minute},
	}

	inherited := MergeMetricsSource(policy, defaults)

	assert.Empty(t, inherited)
	assert.Equal(t, 168*time.Hour, policy.HistoryWindow.Duration)
	assert.Equal(t, int32(48), *policy.MinimumDataPoints)
	assert.Equal(t, 5*time.Minute, policy.QueryStep.Duration)
	assert.Equal(t, 10*time.Minute, policy.RateWindow.Duration)
}

func TestMergeMetricsSource_PartialInheritance(t *testing.T) {
	defaults := &attunev1alpha1.MetricsSource{
		HistoryWindow:     &metav1.Duration{Duration: 336 * time.Hour},
		MinimumDataPoints: ptrInt32(96),
		QueryStep:         &metav1.Duration{Duration: 10 * time.Minute},
		RateWindow:        &metav1.Duration{Duration: 15 * time.Minute},
	}
	policy := &attunev1alpha1.MetricsSource{
		QueryStep: &metav1.Duration{Duration: 5 * time.Minute},
	}

	inherited := MergeMetricsSource(policy, defaults)

	assert.Len(t, inherited, 3)
	assert.Contains(t, inherited, "historyWindow")
	assert.Contains(t, inherited, "minimumDataPoints")
	assert.Contains(t, inherited, "rateWindow")
	assert.NotContains(t, inherited, "queryStep")
	assert.Equal(t, 5*time.Minute, policy.QueryStep.Duration)
}

// ---------- MergeUpdateStrategy edge cases ----------

func TestMergeUpdateStrategy_NilDefaultsIsNoOp(t *testing.T) {
	policy := &attunev1alpha1.UpdateStrategy{Type: attunev1alpha1.UpdateTypeAuto}
	inherited := MergeUpdateStrategy(policy, nil)
	assert.Empty(t, inherited)
	assert.Equal(t, attunev1alpha1.UpdateTypeAuto, policy.Type)
}

func TestMergeUpdateStrategy_PolicyFieldsTakePrecedence(t *testing.T) {
	defaults := &attunev1alpha1.UpdateStrategy{
		Type:                    attunev1alpha1.UpdateTypeAuto,
		Cooldown:                &metav1.Duration{Duration: 30 * time.Minute},
		AutoRevert:              ptrBool(false),
		ResizeMethod:            attunev1alpha1.ResizeMethodInPlaceOrRecreate,
		MaxConcurrentResizes:    5,
		SafetyObservationPeriod: &metav1.Duration{Duration: 10 * time.Minute},
		Schedule:                &attunev1alpha1.ResizeSchedule{Timezone: "UTC"},
		Export:                  &attunev1alpha1.ExportConfig{ConfigMap: ptrBool(true)},
		Canary:                  &attunev1alpha1.CanaryConfig{Percentage: 10},
	}
	policy := &attunev1alpha1.UpdateStrategy{
		Type:                    attunev1alpha1.UpdateTypeRecommend,
		Cooldown:                &metav1.Duration{Duration: time.Hour},
		AutoRevert:              ptrBool(true),
		ResizeMethod:            attunev1alpha1.ResizeMethodInPlaceOnly,
		MaxConcurrentResizes:    3,
		SafetyObservationPeriod: &metav1.Duration{Duration: 5 * time.Minute},
		Schedule:                &attunev1alpha1.ResizeSchedule{Timezone: "America/New_York"},
		Export:                  &attunev1alpha1.ExportConfig{ConfigMap: ptrBool(false)},
		Canary:                  &attunev1alpha1.CanaryConfig{Percentage: 20},
	}

	inherited := MergeUpdateStrategy(policy, defaults)

	assert.Empty(t, inherited)
	assert.Equal(t, attunev1alpha1.UpdateTypeRecommend, policy.Type)
	assert.Equal(t, time.Hour, policy.Cooldown.Duration)
	assert.True(t, *policy.AutoRevert)
	assert.Equal(t, attunev1alpha1.ResizeMethodInPlaceOnly, policy.ResizeMethod)
	assert.Equal(t, int32(3), policy.MaxConcurrentResizes)
	assert.Equal(t, 5*time.Minute, policy.SafetyObservationPeriod.Duration)
	assert.Equal(t, "America/New_York", policy.Schedule.Timezone)
	assert.False(t, policy.Export.ConfigMapEnabled())
	assert.Equal(t, int32(20), policy.Canary.Percentage)
}

func TestMergeUpdateStrategy_ExportSidesMergeIndependently(t *testing.T) {
	pr := &attunev1alpha1.GitOpsPullRequestConfig{Enabled: ptrBool(true), Provider: "github"}
	defaultsPR := &attunev1alpha1.UpdateStrategy{
		Export: &attunev1alpha1.ExportConfig{PullRequest: pr},
	}
	onlyMap := &attunev1alpha1.UpdateStrategy{
		Export: &attunev1alpha1.ExportConfig{ConfigMap: ptrBool(true)},
	}
	notes := MergeUpdateStrategy(onlyMap, defaultsPR)
	assert.Contains(t, notes, "export.pullRequest")
	assert.True(t, onlyMap.Export.ConfigMapEnabled())
	require.NotNil(t, onlyMap.Export.PullRequest)
	assert.Equal(t, "github", onlyMap.Export.PullRequest.Provider)

	defaultsMap := &attunev1alpha1.UpdateStrategy{
		Export: &attunev1alpha1.ExportConfig{ConfigMap: ptrBool(true)},
	}
	onlyPR := &attunev1alpha1.UpdateStrategy{
		Export: &attunev1alpha1.ExportConfig{PullRequest: &attunev1alpha1.GitOpsPullRequestConfig{Provider: "gitlab"}},
	}
	notes = MergeUpdateStrategy(onlyPR, defaultsMap)
	assert.Contains(t, notes, "export.configMap")
	assert.True(t, onlyPR.Export.ConfigMapEnabled())
	assert.Equal(t, "gitlab", onlyPR.Export.PullRequest.Provider)

	off := &attunev1alpha1.UpdateStrategy{
		Export: &attunev1alpha1.ExportConfig{ConfigMap: ptrBool(false)},
	}
	notes = MergeUpdateStrategy(off, defaultsMap)
	assert.NotContains(t, notes, "export.configMap")
	assert.False(t, off.Export.ConfigMapEnabled())

	omitted := &attunev1alpha1.UpdateStrategy{}
	notes = MergeUpdateStrategy(omitted, defaultsMap)
	assert.Contains(t, notes, "export")
	assert.True(t, omitted.Export.ConfigMapEnabled())
}

func TestMergeUpdateStrategy_PartialInheritance(t *testing.T) {
	defaults := &attunev1alpha1.UpdateStrategy{
		Type:                 attunev1alpha1.UpdateTypeAuto,
		Cooldown:             &metav1.Duration{Duration: 30 * time.Minute},
		MaxConcurrentResizes: 5,
		Schedule:             &attunev1alpha1.ResizeSchedule{Timezone: "UTC"},
	}
	policy := &attunev1alpha1.UpdateStrategy{
		Type:     attunev1alpha1.UpdateTypeRecommend,
		Cooldown: &metav1.Duration{Duration: time.Hour},
	}

	inherited := MergeUpdateStrategy(policy, defaults)

	assert.Len(t, inherited, 2)
	assert.Contains(t, inherited, "maxConcurrentResizes")
	assert.Contains(t, inherited, "schedule")
	assert.NotContains(t, inherited, "type")
	assert.NotContains(t, inherited, "cooldown")
	assert.Equal(t, attunev1alpha1.UpdateTypeRecommend, policy.Type)
	assert.Equal(t, time.Hour, policy.Cooldown.Duration)
}

func TestMergeUpdateStrategy_MaxConcurrentResizesUnsetInherits(t *testing.T) {
	defaults := &attunev1alpha1.UpdateStrategy{MaxConcurrentResizes: 5}
	policy := &attunev1alpha1.UpdateStrategy{} // omitted field is 0

	inherited := MergeUpdateStrategy(policy, defaults)

	assert.Contains(t, inherited, "maxConcurrentResizes")
	assert.Equal(t, int32(5), policy.MaxConcurrentResizes)
}

func TestMergeUpdateStrategy_MaxConcurrentResizesExplicitWins(t *testing.T) {
	defaults := &attunev1alpha1.UpdateStrategy{MaxConcurrentResizes: 5}
	policy := &attunev1alpha1.UpdateStrategy{MaxConcurrentResizes: 2}

	inherited := MergeUpdateStrategy(policy, defaults)

	assert.NotContains(t, inherited, "maxConcurrentResizes")
	assert.Equal(t, int32(2), policy.MaxConcurrentResizes)
}

func TestMergeAndApply_MaxConcurrentResizesDefaultsThenBuiltIn(t *testing.T) {
	// Policy omit + AttuneDefaults 5 => 5 (built-in 1 must not overwrite).
	policy := &attunev1alpha1.AttunePolicy{}
	defaults := &attunev1alpha1.AttuneDefaults{
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{MaxConcurrentResizes: 5},
		},
	}
	inherited := MergeDefaults(policy, defaults)
	ApplyBuiltInDefaults(policy)
	assert.Contains(t, inherited, "maxConcurrentResizes")
	assert.Equal(t, int32(5), policy.Spec.UpdateStrategy.MaxConcurrentResizes)

	// Policy omit + no AttuneDefaults => built-in 1.
	bare := &attunev1alpha1.AttunePolicy{}
	ApplyBuiltInDefaults(bare)
	assert.Equal(t, attunev1alpha1.DefaultMaxConcurrentResizes, bare.Spec.UpdateStrategy.MaxConcurrentResizes)

	// Policy explicit 2 + defaults 5 => 2.
	explicit := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{MaxConcurrentResizes: 2},
		},
	}
	inherited = MergeDefaults(explicit, defaults)
	ApplyBuiltInDefaults(explicit)
	assert.NotContains(t, inherited, "maxConcurrentResizes")
	assert.Equal(t, int32(2), explicit.Spec.UpdateStrategy.MaxConcurrentResizes)
}

func TestMergeUpdateStrategy_BothEmptyTypeNoInheritance(t *testing.T) {
	// When both policy.Type and defaults.Type are empty strings,
	// Type should NOT be reported as inherited (it should remain empty
	// for ApplyBuiltInDefaults to fill in later).
	defaults := &attunev1alpha1.UpdateStrategy{
		Type:     "",
		Cooldown: &metav1.Duration{Duration: 30 * time.Minute},
	}
	policy := &attunev1alpha1.UpdateStrategy{
		Type: "",
	}

	inherited := MergeUpdateStrategy(policy, defaults)

	assert.NotContains(t, inherited, "type", "empty default Type should not be inherited")
	assert.Contains(t, inherited, "cooldown")
	assert.Equal(t, attunev1alpha1.UpdateType(""), policy.Type,
		"Type should remain empty when default is also empty")
}

func TestMustParseBuiltInDuration_ValidConstants(t *testing.T) {
	// Guard against typoed default strings silently becoming zero durations.
	// Only string duration constants need parse guards; Duration-typed
	// constants are compile-time values (asserted below).
	cooldown := mustParseBuiltInDuration(attunev1alpha1.DefaultCooldown)
	assert.Equal(t, time.Hour, cooldown)
	history := mustParseBuiltInDuration(attunev1alpha1.DefaultHistoryWindow)
	assert.Equal(t, 168*time.Hour, history)

	// Duration-typed built-ins (not parseable strings).
	assert.Equal(t, 5*time.Minute, attunev1alpha1.DefaultQueryStep)
}

func TestMustParseBuiltInDuration_InvalidPanics(t *testing.T) {
	assert.Panics(t, func() {
		mustParseBuiltInDuration("not-a-duration")
	})
}

func TestCombineDefaultsLayers_NilBoth(t *testing.T) {
	assert.Nil(t, CombineDefaultsLayers(nil, nil))
}

func TestCombineDefaultsLayers_NamespaceOnly(t *testing.T) {
	ns := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "ns"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CPU: &attunev1alpha1.ResourceConfig{Percentile: 99},
		},
	}
	got := CombineDefaultsLayers(nil, ns)
	require.NotNil(t, got)
	assert.Equal(t, int32(99), got.Spec.CPU.Percentile)
}

func TestCombineDefaultsLayers_ClusterOnly(t *testing.T) {
	cl := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "cl"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CPU: &attunev1alpha1.ResourceConfig{Percentile: 90},
		},
	}
	got := CombineDefaultsLayers(cl, nil)
	require.NotNil(t, got)
	assert.Equal(t, int32(90), got.Spec.CPU.Percentile)
}

func TestCombineDefaultsLayers_ThreeTier(t *testing.T) {
	cluster := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CPU: &attunev1alpha1.ResourceConfig{Percentile: 95, Overhead: "20"},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Cooldown: &metav1.Duration{Duration: 10 * time.Minute},
			},
		},
	}
	ns := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "ns"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CPU: &attunev1alpha1.ResourceConfig{Percentile: 90},
		},
	}
	got := CombineDefaultsLayers(cluster, ns)
	require.NotNil(t, got)
	assert.Equal(t, int32(90), got.Spec.CPU.Percentile)
	assert.Equal(t, "20", got.Spec.CPU.Overhead)
	require.NotNil(t, got.Spec.UpdateStrategy.Cooldown)
	assert.Equal(t, 10*time.Minute, got.Spec.UpdateStrategy.Cooldown.Duration)

	// Policy still overrides both via MergeDefaults.
	policy := &attunev1alpha1.AttunePolicy{}
	policy.Spec.CPU.Percentile = 50
	MergeDefaults(policy, got)
	assert.Equal(t, int32(50), policy.Spec.CPU.Percentile)
	assert.Equal(t, "20", policy.Spec.CPU.Overhead)
	assert.Equal(t, 10*time.Minute, policy.Spec.UpdateStrategy.Cooldown.Duration)
}

func TestCombineDefaultsLayers_AllSpecSectionsAndCostPricing(t *testing.T) {
	falseVal := false
	cluster := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			Memory: &attunev1alpha1.ResourceConfig{Percentile: 99, Overhead: "30"},
			MetricsSource: &attunev1alpha1.MetricsSource{
				HistoryWindow: &metav1.Duration{Duration: 48 * time.Hour},
			},
			ExcludeKnownSidecars: &falseVal,
			CostPricing: &attunev1alpha1.CostPricing{
				CPUPerCoreHour:   "0.05",
				MemoryPerGiBHour: "0.004",
			},
		},
	}
	ns := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "ns"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CPU: &attunev1alpha1.ResourceConfig{Percentile: 50},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type: attunev1alpha1.UpdateTypeAuto,
			},
			// CostPricing omitted → inherit cluster.
		},
	}
	got := CombineDefaultsLayers(cluster, ns)
	require.NotNil(t, got)
	assert.Equal(t, int32(50), got.Spec.CPU.Percentile)
	require.NotNil(t, got.Spec.Memory)
	assert.Equal(t, int32(99), got.Spec.Memory.Percentile)
	require.NotNil(t, got.Spec.MetricsSource)
	require.NotNil(t, got.Spec.MetricsSource.HistoryWindow)
	assert.Equal(t, 48*time.Hour, got.Spec.MetricsSource.HistoryWindow.Duration)
	require.NotNil(t, got.Spec.UpdateStrategy)
	assert.Equal(t, attunev1alpha1.UpdateTypeAuto, got.Spec.UpdateStrategy.Type)
	require.NotNil(t, got.Spec.ExcludeKnownSidecars)
	assert.False(t, *got.Spec.ExcludeKnownSidecars)
	require.NotNil(t, got.Spec.CostPricing)
	assert.Equal(t, "0.05", got.Spec.CostPricing.CPUPerCoreHour)
	assert.Equal(t, "0.004", got.Spec.CostPricing.MemoryPerGiBHour)

	// Namespace CPU + cluster memory both survive (field-level merge).
	ns.Spec.CostPricing = &attunev1alpha1.CostPricing{CPUPerCoreHour: "0.01"}
	got = CombineDefaultsLayers(cluster, ns)
	require.NotNil(t, got.Spec.CostPricing)
	assert.Equal(t, "0.01", got.Spec.CostPricing.CPUPerCoreHour)
	assert.Equal(t, "0.004", got.Spec.CostPricing.MemoryPerGiBHour)
}

func TestCombineDefaultsLayers_NamespaceRequestsOnlyKeepsClusterMultiplier(t *testing.T) {
	t.Parallel()
	only := attunev1alpha1.ControlledRequestsOnly
	both := attunev1alpha1.ControlledRequestsAndLimits
	cluster := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CPU: &attunev1alpha1.ResourceConfig{LimitMultiplier: ptrStr("2")},
		},
	}
	ns := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "ns"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CPU: &attunev1alpha1.ResourceConfig{ControlledValues: &only},
		},
	}
	got := CombineDefaultsLayers(cluster, ns)
	require.NotNil(t, got)
	require.NotNil(t, got.Spec.CPU)
	require.NotNil(t, got.Spec.CPU.LimitMultiplier)
	assert.Equal(t, "2", *got.Spec.CPU.LimitMultiplier)
	require.NotNil(t, got.Spec.CPU.ControlledValues)
	assert.Equal(t, only, *got.Spec.CPU.ControlledValues)

	policy := &attunev1alpha1.AttunePolicy{}
	policy.Spec.CPU.ControlledValues = &both
	MergeDefaults(policy, got)
	require.NotNil(t, policy.Spec.CPU.LimitMultiplier)
	assert.Equal(t, "2", *policy.Spec.CPU.LimitMultiplier)

	requestsOnly := &attunev1alpha1.AttunePolicy{}
	requestsOnly.Spec.CPU.ControlledValues = &only
	MergeDefaults(requestsOnly, got)
	assert.Nil(t, requestsOnly.Spec.CPU.LimitMultiplier)
}

func TestCombineDefaultsLayers_UnsetNamespaceCPUKeepsClusterMultiplier(t *testing.T) {
	t.Parallel()
	only := attunev1alpha1.ControlledRequestsOnly
	both := attunev1alpha1.ControlledRequestsAndLimits
	cluster := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CPU: &attunev1alpha1.ResourceConfig{
				ControlledValues: &only,
				LimitMultiplier:  ptrStr("3"),
			},
		},
	}
	ns := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "ns"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			Memory: &attunev1alpha1.ResourceConfig{Percentile: 90},
		},
	}
	got := CombineDefaultsLayers(cluster, ns)
	require.NotNil(t, got)
	require.NotNil(t, got.Spec.CPU)
	require.NotNil(t, got.Spec.CPU.LimitMultiplier)
	assert.Equal(t, "3", *got.Spec.CPU.LimitMultiplier)
	require.NotNil(t, got.Spec.CPU.ControlledValues)
	assert.Equal(t, only, *got.Spec.CPU.ControlledValues)

	policy := &attunev1alpha1.AttunePolicy{}
	policy.Spec.CPU.ControlledValues = &both
	MergeDefaults(policy, got)
	require.NotNil(t, policy.Spec.CPU.LimitMultiplier)
	assert.Equal(t, "3", *policy.Spec.CPU.LimitMultiplier)
}

func TestCombineDefaultsLayers_NamespaceSetsAllSectionsOverCluster(t *testing.T) {
	// Ensures applyDefaultsSpecToPolicy copies every optional Spec section from namespace
	// when both layers exist (not only CPU).
	trueVal := true
	cluster := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CPU: &attunev1alpha1.ResourceConfig{Percentile: 50},
		},
	}
	ns := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "ns"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CPU:    &attunev1alpha1.ResourceConfig{Percentile: 91, Overhead: "10"},
			Memory: &attunev1alpha1.ResourceConfig{Percentile: 92, Overhead: "15"},
			MetricsSource: &attunev1alpha1.MetricsSource{
				QueryStep: &metav1.Duration{Duration: 2 * time.Minute},
			},
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Type: attunev1alpha1.UpdateTypeRecommend,
			},
			ExcludeKnownSidecars: &trueVal,
			CostPricing: &attunev1alpha1.CostPricing{
				MemoryPerGiBHour: "0.009",
			},
		},
	}
	got := CombineDefaultsLayers(cluster, ns)
	require.NotNil(t, got)
	assert.Equal(t, int32(91), got.Spec.CPU.Percentile)
	assert.Equal(t, "10", got.Spec.CPU.Overhead)
	assert.Equal(t, int32(92), got.Spec.Memory.Percentile)
	assert.Equal(t, "15", got.Spec.Memory.Overhead)
	require.NotNil(t, got.Spec.MetricsSource.QueryStep)
	assert.Equal(t, 2*time.Minute, got.Spec.MetricsSource.QueryStep.Duration)
	assert.Equal(t, attunev1alpha1.UpdateTypeRecommend, got.Spec.UpdateStrategy.Type)
	require.NotNil(t, got.Spec.ExcludeKnownSidecars)
	assert.True(t, *got.Spec.ExcludeKnownSidecars)
	assert.Equal(t, "0.009", got.Spec.CostPricing.MemoryPerGiBHour)
}

func TestApplyRuntimeProfileDefaults_Java(t *testing.T) {
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			RuntimeProfile: "java",
		},
	}
	ApplyBuiltInDefaults(policy)
	require.NotNil(t, policy.Spec.Memory.AllowDecrease)
	assert.False(t, *policy.Spec.Memory.AllowDecrease)
	assert.Equal(t, "40", policy.Spec.Memory.Overhead)
}

func TestApplyRuntimeProfileDefaults_ExplicitWins(t *testing.T) {
	allow := true
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			RuntimeProfile: "java",
			Memory: attunev1alpha1.ResourceConfig{
				AllowDecrease: &allow,
				Overhead:      "15",
			},
		},
	}
	ApplyBuiltInDefaults(policy)
	assert.True(t, *policy.Spec.Memory.AllowDecrease)
	assert.Equal(t, "15", policy.Spec.Memory.Overhead)
}

func TestMergeDefaults_RuntimeProfileBeatsInheritedMemory(t *testing.T) {
	allow := true
	defaults := &attunev1alpha1.AttuneDefaults{
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			Memory: &attunev1alpha1.ResourceConfig{
				AllowDecrease: &allow,
				Overhead:      "10",
			},
		},
	}
	tests := []struct {
		profile      string
		wantDecrease *bool
		wantOverhead string
	}{
		{profile: "java", wantDecrease: ptrBool(false), wantOverhead: "40"},
		{profile: "python", wantDecrease: ptrBool(false), wantOverhead: "10"},
		{profile: "nodejs", wantDecrease: ptrBool(false), wantOverhead: "10"},
		{profile: "golang", wantDecrease: ptrBool(true), wantOverhead: "10"},
	}
	for _, tt := range tests {
		t.Run(tt.profile, func(t *testing.T) {
			policy := &attunev1alpha1.AttunePolicy{
				Spec: attunev1alpha1.AttunePolicySpec{RuntimeProfile: tt.profile},
			}
			MergeDefaults(policy, defaults)
			require.NotNil(t, policy.Spec.Memory.AllowDecrease)
			assert.Equal(t, *tt.wantDecrease, *policy.Spec.Memory.AllowDecrease)
			assert.Equal(t, tt.wantOverhead, policy.Spec.Memory.Overhead)
		})
	}

	explicit := true
	policy := &attunev1alpha1.AttunePolicy{
		Spec: attunev1alpha1.AttunePolicySpec{
			RuntimeProfile: "java",
			Memory: attunev1alpha1.ResourceConfig{
				AllowDecrease: &explicit,
				Overhead:      "15",
			},
		},
	}
	MergeDefaults(policy, defaults)
	assert.True(t, *policy.Spec.Memory.AllowDecrease)
	assert.Equal(t, "15", policy.Spec.Memory.Overhead)
}

func TestApplyRuntimeProfileDefaults_AllProfiles(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		profile        string
		wantAllowFalse bool
		wantOverhead   string // empty = leave built-in default path alone for overhead
	}{
		{name: "empty", profile: "", wantAllowFalse: false},
		{name: "generic", profile: "generic", wantAllowFalse: false},
		{name: "java", profile: "java", wantAllowFalse: true, wantOverhead: "40"},
		{name: "python", profile: "python", wantAllowFalse: true},
		{name: "nodejs", profile: "nodejs", wantAllowFalse: true},
		{name: "golang", profile: "golang", wantAllowFalse: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			policy := &attunev1alpha1.AttunePolicy{
				Spec: attunev1alpha1.AttunePolicySpec{
					RuntimeProfile: tt.profile,
				},
			}
			ApplyBuiltInDefaults(policy)
			if tt.wantAllowFalse {
				require.NotNil(t, policy.Spec.Memory.AllowDecrease)
				assert.False(t, *policy.Spec.Memory.AllowDecrease)
			} else {
				// Profiles that do not force allowDecrease leave it nil (or
				// unset by ApplyBuiltInDefaults for memory decrease).
				assert.Nil(t, policy.Spec.Memory.AllowDecrease)
			}
			if tt.wantOverhead != "" {
				assert.Equal(t, tt.wantOverhead, policy.Spec.Memory.Overhead)
			}
		})
	}
}

func TestMergeMetricsSource_PodAggregationAndRecording(t *testing.T) {
	policy := &attunev1alpha1.MetricsSource{}
	defaults := &attunev1alpha1.MetricsSource{
		PodAggregation:        "Avg",
		CPURecordingMetric:    "attune:cpu",
		MemoryRecordingMetric: "attune:mem",
	}
	inherited := MergeMetricsSource(policy, defaults)
	assert.Contains(t, inherited, "podAggregation")
	assert.Equal(t, "Avg", policy.PodAggregation)
	assert.Equal(t, "attune:cpu", policy.CPURecordingMetric)
	assert.Equal(t, "attune:mem", policy.MemoryRecordingMetric)
	// Policy wins when set.
	policy2 := &attunev1alpha1.MetricsSource{PodAggregation: "None"}
	_ = MergeMetricsSource(policy2, defaults)
	assert.Equal(t, "None", policy2.PodAggregation)
}

func TestMergeMetricsSource_ProviderBlocks(t *testing.T) {
	defaults := &attunev1alpha1.MetricsSource{
		Datadog: &attunev1alpha1.DatadogConfig{Site: "datadoghq.eu"},
	}
	policy := &attunev1alpha1.MetricsSource{}
	inherited := MergeMetricsSource(policy, defaults)
	assert.Contains(t, inherited, "datadog")
	require.NotNil(t, policy.Datadog)
	assert.Equal(t, "datadoghq.eu", policy.Datadog.Site)

	policyProm := &attunev1alpha1.MetricsSource{
		Prometheus: &attunev1alpha1.PrometheusConfig{Address: "http://prom:9090"},
	}
	inherited = MergeMetricsSource(policyProm, defaults)
	assert.NotContains(t, inherited, "datadog")
	assert.Nil(t, policyProm.Datadog)
	require.NotNil(t, policyProm.Prometheus)
	assert.Equal(t, "http://prom:9090", policyProm.Prometheus.Address)

	promDefaults := &attunev1alpha1.MetricsSource{
		Prometheus: &attunev1alpha1.PrometheusConfig{Address: "http://defaults:9090"},
		CloudWatch: &attunev1alpha1.CloudWatchConfig{Region: "us-east-1"},
		VPA:        &attunev1alpha1.VPAConfig{},
		Datadog:    &attunev1alpha1.DatadogConfig{Site: "datadoghq.com"},
	}
	empty := &attunev1alpha1.MetricsSource{}
	inherited = MergeMetricsSource(empty, promDefaults)
	assert.Equal(t, []string{"prometheus"}, inherited)
	require.NotNil(t, empty.Prometheus)
	assert.Equal(t, "http://defaults:9090", empty.Prometheus.Address)
	assert.Nil(t, empty.Datadog)
	assert.Nil(t, empty.CloudWatch)
	assert.Nil(t, empty.VPA)

	cwOnly := &attunev1alpha1.MetricsSource{}
	inherited = MergeMetricsSource(cwOnly, &attunev1alpha1.MetricsSource{
		CloudWatch: &attunev1alpha1.CloudWatchConfig{Region: "eu-west-1"},
	})
	assert.Equal(t, []string{"cloudwatch"}, inherited)
	require.NotNil(t, cwOnly.CloudWatch)
	assert.Equal(t, "eu-west-1", cwOnly.CloudWatch.Region)

	vpaOnly := &attunev1alpha1.MetricsSource{}
	inherited = MergeMetricsSource(vpaOnly, &attunev1alpha1.MetricsSource{
		VPA: &attunev1alpha1.VPAConfig{Name: "workload-vpa"},
	})
	assert.Equal(t, []string{"vpa"}, inherited)
	require.NotNil(t, vpaOnly.VPA)
	assert.Equal(t, "workload-vpa", vpaOnly.VPA.Name)
}

func TestMergeUpdateStrategy_StatusBudget(t *testing.T) {
	max := int32(50)
	inc := false
	policy := &attunev1alpha1.UpdateStrategy{}
	defaults := &attunev1alpha1.UpdateStrategy{
		MaxStatusRecommendations:    &max,
		IncludeExplanationsInStatus: &inc,
	}
	inherited := MergeUpdateStrategy(policy, defaults)
	assert.Contains(t, inherited, "maxStatusRecommendations")
	assert.Equal(t, int32(50), *policy.MaxStatusRecommendations)
	assert.False(t, *policy.IncludeExplanationsInStatus)
}

func TestAllowResizePreemptionMerge(t *testing.T) {
	policy := &attunev1alpha1.AttunePolicy{}
	ApplyBuiltInDefaults(policy)
	require.NotNil(t, policy.Spec.UpdateStrategy.AllowResizePreemption)
	assert.False(t, *policy.Spec.UpdateStrategy.AllowResizePreemption)
	assert.False(t, AllowResizePreemption(nil))
	assert.False(t, AllowResizePreemption(&attunev1alpha1.UpdateStrategy{}))

	optIn := true
	merged := &attunev1alpha1.AttunePolicy{}
	defaults := &attunev1alpha1.AttuneDefaults{Spec: attunev1alpha1.AttuneDefaultsSpec{
		UpdateStrategy: &attunev1alpha1.UpdateStrategy{AllowResizePreemption: &optIn},
	}}
	notes := MergeDefaults(merged, defaults)
	assert.Contains(t, notes, "allowResizePreemption")
	ApplyBuiltInDefaults(merged)
	assert.True(t, AllowResizePreemption(merged.Spec.UpdateStrategy))

	explicit := false
	kept := &attunev1alpha1.AttunePolicy{Spec: attunev1alpha1.AttunePolicySpec{
		UpdateStrategy: &attunev1alpha1.UpdateStrategy{AllowResizePreemption: &explicit},
	}}
	MergeDefaults(kept, defaults)
	assert.False(t, AllowResizePreemption(kept.Spec.UpdateStrategy))
}

func TestMustParseBuiltInDuration_Constants(t *testing.T) {
	assert.Equal(t, time.Hour, mustParseBuiltInDuration(attunev1alpha1.DefaultCooldown))
	assert.Equal(t, 168*time.Hour, mustParseBuiltInDuration(attunev1alpha1.DefaultHistoryWindow))
	assert.Panics(t, func() { mustParseBuiltInDuration("not-a-duration") })
}
