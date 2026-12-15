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
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	io_prometheus_client "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
	"github.com/attune-io/attune/internal/operatormetrics"
)

func TestDefaultsValidator_LimitMultiplier(t *testing.T) {
	only := attunev1alpha1.ControlledRequestsOnly
	both := attunev1alpha1.ControlledRequestsAndLimits
	two := "2"
	v := &AttuneDefaultsValidator{}

	withoutMode := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CPU: &attunev1alpha1.ResourceConfig{LimitMultiplier: &two},
		},
	}
	_, err := v.ValidateCreate(context.Background(), withoutMode)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cpu.limitMultiplier")
	assert.Contains(t, err.Error(), "RequestsAndLimits")

	withBoth := withoutMode.DeepCopy()
	withBoth.Spec.CPU.ControlledValues = &both
	_, err = v.ValidateCreate(context.Background(), withBoth)
	require.NoError(t, err)

	withOnly := withoutMode.DeepCopy()
	withOnly.Spec.CPU.ControlledValues = &only
	_, err = v.ValidateCreate(context.Background(), withOnly)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cpu.limitMultiplier")
	assert.Contains(t, err.Error(), "RequestsOnly")
}

func TestDefaultsValidator_NoPricing(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
	}
	_, err := v.ValidateCreate(context.Background(), defaults)
	require.NoError(t, err)
}

func TestDefaultsValidator_SigV4RegionRequired(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			MetricsSource: &attunev1alpha1.MetricsSource{
				Prometheus: &attunev1alpha1.PrometheusConfig{
					Address: "https://aps-workspaces.us-east-1.amazonaws.com/workspaces/ws-example",
					SigV4:   &attunev1alpha1.SigV4Config{},
				},
			},
		},
	}
	_, err := v.ValidateCreate(context.Background(), defaults)
	require.Error(t, err)
	assert.EqualError(t, err, "metricsSource.prometheus.sigv4.region is required")
}

func TestDefaultsValidator_ValidPricing(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CostPricing: &attunev1alpha1.CostPricing{
				CPUPerCoreHour:   "0.031",
				MemoryPerGiBHour: "0.004",
			},
		},
	}
	_, err := v.ValidateCreate(context.Background(), defaults)
	require.NoError(t, err)
}

func TestDefaultsValidator_BearerTokenSecretDeprecatedWarning(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-defaults"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			MetricsSource: &attunev1alpha1.MetricsSource{
				Prometheus: &attunev1alpha1.PrometheusConfig{
					Address: "https://thanos-querier.openshift-monitoring.svc:9091",
					BearerTokenSecret: &attunev1alpha1.SecretKeyRef{
						Name: "attune-thanos-token",
						Key:  "token",
					},
				},
			},
		},
	}
	warnings, err := v.ValidateCreate(context.Background(), defaults)
	require.NoError(t, err)
	require.Contains(t, warnings, DeprecatedClusterBearerTokenSecretWarning)
}

func TestNamespaceDefaultsValidator_BearerTokenSecretNoDeprecatedWarning(t *testing.T) {
	v := &AttuneNamespaceDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneNamespaceDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "team-defaults", Namespace: "production"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			MetricsSource: &attunev1alpha1.MetricsSource{
				Prometheus: &attunev1alpha1.PrometheusConfig{
					Address: "http://prometheus-server.monitoring:80",
					BearerTokenSecret: &attunev1alpha1.SecretKeyRef{
						Name: "prom-token",
						Key:  "token",
					},
				},
			},
		},
	}
	warnings, err := v.ValidateCreate(context.Background(), defaults)
	require.NoError(t, err)
	assert.NotContains(t, warnings, DeprecatedClusterBearerTokenSecretWarning)
}

func TestDefaultsValidator_DatadogAPIKeyDeprecatedWarning(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-defaults"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			MetricsSource: &attunev1alpha1.MetricsSource{
				Datadog: &attunev1alpha1.DatadogConfig{
					Site:            "datadoghq.com",
					APIKeySecretRef: &attunev1alpha1.SecretKeyRef{Name: "dd-keys", Key: "api-key"},
				},
			},
		},
	}
	warnings, err := v.ValidateCreate(context.Background(), defaults)
	require.NoError(t, err)
	require.Contains(t, warnings, DeprecatedClusterDatadogAPIKeyWarning)
}

func TestDefaultsValidator_DatadogWithoutAPIKeyRef(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-defaults"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			MetricsSource: &attunev1alpha1.MetricsSource{
				Datadog: &attunev1alpha1.DatadogConfig{Site: "datadoghq.com"},
			},
		},
	}
	_, err := v.ValidateCreate(context.Background(), defaults)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "apiKeySecretRef.name is required")
}

func TestNamespaceDefaultsValidator_DatadogRequiresAPIKeyRef(t *testing.T) {
	v := &AttuneNamespaceDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneNamespaceDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "team", Namespace: "prod"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			MetricsSource: &attunev1alpha1.MetricsSource{
				Datadog: &attunev1alpha1.DatadogConfig{Site: "datadoghq.com"},
			},
		},
	}
	_, err := v.ValidateCreate(context.Background(), defaults)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "apiKeySecretRef.name is required")
}

func TestDefaultsValidator_GitOpsTokenDeprecatedWarning(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	enabled := true
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-defaults"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Export: &attunev1alpha1.ExportConfig{
					PullRequest: &attunev1alpha1.GitOpsPullRequestConfig{
						Enabled:    &enabled,
						Repository: "org/repo",
						TokenSecretRef: &attunev1alpha1.SecretKeyRef{
							Name: "git-token",
							Key:  "token",
						},
					},
				},
			},
		},
	}
	warnings, err := v.ValidateCreate(context.Background(), defaults)
	require.NoError(t, err)
	require.Contains(t, warnings, DeprecatedClusterGitOpsTokenWarning)
}

func TestDefaultsValidator_MemoryStartupBoostWarning(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			Memory: &attunev1alpha1.ResourceConfig{
				StartupBoost: &attunev1alpha1.StartupBoost{
					Multiplier: "2.0",
					Duration:   metav1.Duration{Duration: 60000000000}, // 1m
				},
			},
		},
	}
	warnings, err := v.ValidateCreate(context.Background(), defaults)
	require.NoError(t, err)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "memory.startupBoost has no effect")
}

func TestDefaultsValidator_QueryStepTooSmall(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			MetricsSource: &attunev1alpha1.MetricsSource{
				QueryStep: &metav1.Duration{Duration: 5000000000}, // 5s
			},
		},
	}
	_, err := v.ValidateCreate(context.Background(), defaults)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "queryStep must be at least 10s")
}

func TestDefaultsValidator_QueryStepTooLarge(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			MetricsSource: &attunev1alpha1.MetricsSource{
				QueryStep: &metav1.Duration{Duration: 7200000000000}, // 2h
			},
		},
	}
	_, err := v.ValidateCreate(context.Background(), defaults)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "queryStep must be at most 1h")
}

func TestDefaultsValidator_QueryStepValid(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			MetricsSource: &attunev1alpha1.MetricsSource{
				QueryStep: &metav1.Duration{Duration: 60000000000}, // 1m
			},
		},
	}
	_, err := v.ValidateCreate(context.Background(), defaults)
	require.NoError(t, err)
}

func TestDefaultsValidator_InvalidCPUPrice(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CostPricing: &attunev1alpha1.CostPricing{
				CPUPerCoreHour: "banana",
			},
		},
	}
	_, err := v.ValidateCreate(context.Background(), defaults)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "cpuPerCoreHour")
}

func TestDefaultsValidator_NegativeMemoryPrice(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CostPricing: &attunev1alpha1.CostPricing{
				MemoryPerGiBHour: "-0.5",
			},
		},
	}
	_, err := v.ValidateCreate(context.Background(), defaults)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "memoryPerGiBHour")
	assert.Contains(t, err.Error(), "positive")
}

func TestDefaultsValidator_Update(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	old := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
	}
	updated := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CostPricing: &attunev1alpha1.CostPricing{
				CPUPerCoreHour: "invalid",
			},
		},
	}
	_, err := v.ValidateUpdate(context.Background(), old, updated)
	assert.Error(t, err)
}

func TestDefaultsValidateUpdate_StoredZeroDuration(t *testing.T) {
	zero := metav1.Duration{Duration: 0}
	minute := metav1.Duration{Duration: time.Minute}
	hour := metav1.Duration{Duration: time.Hour}
	cooldownSpec := func(d metav1.Duration) attunev1alpha1.AttuneDefaultsSpec {
		return attunev1alpha1.AttuneDefaultsSpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{Cooldown: &d},
		}
	}
	safetySpec := func(d metav1.Duration) attunev1alpha1.AttuneDefaultsSpec {
		return attunev1alpha1.AttuneDefaultsSpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{SafetyObservationPeriod: &d},
		}
	}
	sloSpec := func() attunev1alpha1.AttuneDefaultsSpec {
		return attunev1alpha1.AttuneDefaultsSpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				SLOGuardrails: []attunev1alpha1.SLOGuardrail{{
					Name:             "latency",
					Query:            "vector(1)",
					Threshold:        "1",
					EvaluationWindow: &metav1.Duration{Duration: 0},
				}},
			},
		}
	}
	historySpec := func() attunev1alpha1.AttuneDefaultsSpec {
		return attunev1alpha1.AttuneDefaultsSpec{
			MetricsSource: &attunev1alpha1.MetricsSource{
				HistoryWindow: &metav1.Duration{Duration: 0},
			},
		}
	}
	withCost := func(spec attunev1alpha1.AttuneDefaultsSpec) attunev1alpha1.AttuneDefaultsSpec {
		spec.CostPricing = &attunev1alpha1.CostPricing{CPUPerCoreHour: "0.1"}
		return spec
	}

	cases := []struct {
		name           string
		old            attunev1alpha1.AttuneDefaultsSpec
		neu            attunev1alpha1.AttuneDefaultsSpec
		create         bool
		clearFinalizer bool
		want           string
	}{
		{name: "unrelated field keeps cooldown 0s", old: cooldownSpec(zero), neu: withCost(cooldownSpec(zero))},
		{name: "finalizer clear keeps cooldown 0s", old: cooldownSpec(zero), neu: cooldownSpec(zero), clearFinalizer: true},
		{name: "unrelated field keeps safety 0s", old: safetySpec(zero), neu: withCost(safetySpec(zero))},
		{name: "unrelated field keeps slo window 0s", old: sloSpec(), neu: withCost(sloSpec())},
		{name: "cooldown 1h to 0s", old: cooldownSpec(hour), neu: cooldownSpec(zero), want: "cooldown must be at least 1m"},
		{name: "create cooldown 0s", neu: cooldownSpec(zero), create: true, want: "cooldown must be at least 1m"},
		{name: "cooldown 0s to 1m", old: cooldownSpec(zero), neu: cooldownSpec(minute)},
		{name: "unchanged historyWindow 0s", old: historySpec(), neu: historySpec(), want: "historyWindow must be at least 1h"},
	}

	for _, kind := range []string{"AttuneDefaults", "AttuneNamespaceDefaults"} {
		for _, tc := range cases {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				err := admitDefaultsSpec(kind, tc.old, tc.neu, tc.create, tc.clearFinalizer)
				if tc.want == "" {
					assert.NoError(t, err)
					return
				}
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.want)
			})
		}
	}
}

func admitDefaultsSpec(kind string, oldSpec, newSpec attunev1alpha1.AttuneDefaultsSpec, create, clearFinalizer bool) error {
	ctx := context.Background()
	switch kind {
	case "AttuneDefaults":
		v := &AttuneDefaultsValidator{}
		obj := &attunev1alpha1.AttuneDefaults{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster", Finalizers: []string{"attune.io/cleanup"}},
			Spec:       newSpec,
		}
		if create {
			_, err := v.ValidateCreate(ctx, obj)
			return err
		}
		old := obj.DeepCopy()
		old.Spec = oldSpec
		if clearFinalizer {
			obj.Finalizers = nil
		}
		_, err := v.ValidateUpdate(ctx, old, obj)
		return err
	case "AttuneNamespaceDefaults":
		v := &AttuneNamespaceDefaultsValidator{}
		obj := &attunev1alpha1.AttuneNamespaceDefaults{
			ObjectMeta: metav1.ObjectMeta{Name: "ns-defaults", Namespace: "default", Finalizers: []string{"attune.io/cleanup"}},
			Spec:       newSpec,
		}
		if create {
			_, err := v.ValidateCreate(ctx, obj)
			return err
		}
		old := obj.DeepCopy()
		old.Spec = oldSpec
		if clearFinalizer {
			obj.Finalizers = nil
		}
		_, err := v.ValidateUpdate(ctx, old, obj)
		return err
	default:
		return fmt.Errorf("unknown defaults kind %s", kind)
	}
}

func TestDefaultsValidator_Delete(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	_, err := v.ValidateDelete(context.Background(), &attunev1alpha1.AttuneDefaults{})
	require.NoError(t, err)
}

func TestDefaultsValidator_InvalidScheduleTimezone(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Schedule: &attunev1alpha1.ResizeSchedule{
					Timezone: "Invalid/Zone",
				},
			},
		},
	}
	_, err := v.ValidateCreate(context.Background(), defaults)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "timezone")
}

func TestDefaultsValidator_InvalidScheduleDayOfWeek(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Schedule: &attunev1alpha1.ResizeSchedule{
					DaysOfWeek: []string{"Notaday"},
				},
			},
		},
	}
	_, err := v.ValidateCreate(context.Background(), defaults)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "daysOfWeek")
}

func TestDefaultsValidator_ValidSchedule(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Schedule: &attunev1alpha1.ResizeSchedule{
					Windows:    []attunev1alpha1.TimeWindow{{Start: "02:00", End: "06:00"}},
					DaysOfWeek: []string{"Monday", "Friday"},
					Timezone:   "UTC",
				},
			},
		},
	}
	_, err := v.ValidateCreate(context.Background(), defaults)
	assert.NoError(t, err)
}

func TestDefaultsValidator_GitOpsPullRequestRequiresRepository(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	en := true
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Export: &attunev1alpha1.ExportConfig{
					PullRequest: &attunev1alpha1.GitOpsPullRequestConfig{
						Enabled: &en,
						TokenSecretRef: &attunev1alpha1.SecretKeyRef{
							Name: "tok", Key: "token",
						},
					},
				},
			},
		},
	}
	_, err := v.ValidateCreate(context.Background(), defaults)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "repository")
}

func TestDefaultsValidator_GitOpsPullRequestAPIURLRejected(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	en := true
	token := &attunev1alpha1.SecretKeyRef{Name: "tok", Key: "token"}

	httpURL := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Export: &attunev1alpha1.ExportConfig{
					PullRequest: &attunev1alpha1.GitOpsPullRequestConfig{
						Enabled:        &en,
						Repository:     "org/repo",
						TokenSecretRef: token,
						APIURL:         "http://ghe.example.com/api/v3",
					},
				},
			},
		},
	}
	_, err := v.ValidateCreate(context.Background(), httpURL)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "apiUrl")
	assert.Contains(t, err.Error(), "https")

	userinfo := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Export: &attunev1alpha1.ExportConfig{
					PullRequest: &attunev1alpha1.GitOpsPullRequestConfig{
						Enabled:        &en,
						Repository:     "org/repo",
						TokenSecretRef: token,
						APIURL:         "https://user:token@ghe.example.com",
					},
				},
			},
		},
	}
	_, err = v.ValidateCreate(context.Background(), userinfo)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "apiUrl")
	assert.Contains(t, err.Error(), "userinfo")
}

func TestDefaultsValidator_RecordsMetrics(t *testing.T) {
	operatormetrics.WebhookValidationTotal.Reset()
	operatormetrics.WebhookDuration.Reset()

	v := &AttuneDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
	}

	_, err := v.ValidateCreate(context.Background(), defaults)
	require.NoError(t, err)

	// Verify validation counter was incremented.
	counter, err := operatormetrics.WebhookValidationTotal.GetMetricWithLabelValues("defaults_validate_create", "allowed")
	require.NoError(t, err)
	var metric io_prometheus_client.Metric
	require.NoError(t, counter.Write(&metric))
	assert.Equal(t, 1.0, metric.GetCounter().GetValue())

	// Verify duration histogram was recorded.
	observer, err := operatormetrics.WebhookDuration.GetMetricWithLabelValues("defaults_validate_create")
	require.NoError(t, err)
	h := observer.(prometheus.Histogram)
	var hMetric io_prometheus_client.Metric
	require.NoError(t, h.Write(&hMetric))
	assert.Equal(t, uint64(1), hMetric.GetHistogram().GetSampleCount())
}

func TestDefaultsValidator_PrometheusQueryParametersReservedRejected(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			MetricsSource: &attunev1alpha1.MetricsSource{
				Prometheus: &attunev1alpha1.PrometheusConfig{
					Address:         "http://prometheus-server.monitoring:80",
					QueryParameters: map[string]string{"step": "30s"},
				},
			},
		},
	}
	_, err := v.ValidateCreate(context.Background(), defaults)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "metricsSource.prometheus.queryParameters")
	assert.Contains(t, err.Error(), "reserved")
}

func TestDefaultsValidator_PrometheusAddressSSRF(t *testing.T) {
	tests := []struct {
		name      string
		address   string
		expectErr bool
	}{
		{"valid cluster address", "http://prometheus-server.monitoring:80", false},
		{"valid private IP", "http://10.0.0.1:9090", false},
		{"loopback IPv4", "http://127.0.0.1:9090", true},
		{"loopback IPv6", "http://[::1]:9090", true},
		{"link-local AWS metadata", "http://169.254.169.254/latest/meta-data/", true},
		{"GCP metadata hostname", "http://metadata.google.internal", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := &AttuneDefaultsValidator{}
			defaults := &attunev1alpha1.AttuneDefaults{
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
				Spec: attunev1alpha1.AttuneDefaultsSpec{
					MetricsSource: &attunev1alpha1.MetricsSource{
						Prometheus: &attunev1alpha1.PrometheusConfig{
							Address: tt.address,
						},
					},
				},
			}
			_, err := v.ValidateCreate(context.Background(), defaults)
			if tt.expectErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "metricsSource.prometheus.address")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestDefaultsValidator_RecordsRejectedMetric(t *testing.T) {
	operatormetrics.WebhookValidationTotal.Reset()

	v := &AttuneDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CostPricing: &attunev1alpha1.CostPricing{
				CPUPerCoreHour: "invalid",
			},
		},
	}

	_, err := v.ValidateCreate(context.Background(), defaults)
	require.Error(t, err)

	counter, err := operatormetrics.WebhookValidationTotal.GetMetricWithLabelValues("defaults_validate_create", "rejected")
	require.NoError(t, err)
	var metric io_prometheus_client.Metric
	require.NoError(t, counter.Write(&metric))
	assert.Equal(t, 1.0, metric.GetCounter().GetValue())
}

func TestNamespaceDefaultsValidator_Update(t *testing.T) {
	v := &AttuneNamespaceDefaultsValidator{}
	old := &attunev1alpha1.AttuneNamespaceDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "production"},
	}
	updated := &attunev1alpha1.AttuneNamespaceDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "production"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CostPricing: &attunev1alpha1.CostPricing{
				CPUPerCoreHour: "invalid",
			},
		},
	}
	_, err := v.ValidateUpdate(context.Background(), old, updated)
	assert.Error(t, err)
}

func TestNamespaceDefaultsValidator_Delete(t *testing.T) {
	v := &AttuneNamespaceDefaultsValidator{}
	_, err := v.ValidateDelete(context.Background(), &attunev1alpha1.AttuneNamespaceDefaults{})
	require.NoError(t, err)
}

func TestNamespaceDefaultsValidator_RecordsMetrics(t *testing.T) {
	operatormetrics.WebhookValidationTotal.Reset()
	operatormetrics.WebhookDuration.Reset()

	v := &AttuneNamespaceDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneNamespaceDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "production"},
	}

	_, err := v.ValidateCreate(context.Background(), defaults)
	require.NoError(t, err)

	counter, err := operatormetrics.WebhookValidationTotal.GetMetricWithLabelValues("namespace_defaults_validate_create", "allowed")
	require.NoError(t, err)
	var metric io_prometheus_client.Metric
	require.NoError(t, counter.Write(&metric))
	assert.Equal(t, 1.0, metric.GetCounter().GetValue())

	observer, err := operatormetrics.WebhookDuration.GetMetricWithLabelValues("namespace_defaults_validate_create")
	require.NoError(t, err)
	h := observer.(prometheus.Histogram)
	var hMetric io_prometheus_client.Metric
	require.NoError(t, h.Write(&hMetric))
	assert.Equal(t, uint64(1), hMetric.GetHistogram().GetSampleCount())
}

func TestNamespaceDefaultsValidator_InvalidScheduleTimezone(t *testing.T) {
	v := &AttuneNamespaceDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneNamespaceDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "production"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Schedule: &attunev1alpha1.ResizeSchedule{
					Timezone: "Invalid/Zone",
				},
			},
		},
	}
	_, err := v.ValidateCreate(context.Background(), defaults)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "timezone")
}

func TestNamespaceDefaultsValidator_PrometheusQueryParametersReservedRejected(t *testing.T) {
	v := &AttuneNamespaceDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneNamespaceDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "production"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			MetricsSource: &attunev1alpha1.MetricsSource{
				Prometheus: &attunev1alpha1.PrometheusConfig{
					Address:         "http://prometheus-server.monitoring:80",
					QueryParameters: map[string]string{"timeout": "5s"},
				},
			},
		},
	}
	_, err := v.ValidateCreate(context.Background(), defaults)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "metricsSource.prometheus.queryParameters")
	assert.Contains(t, err.Error(), "reserved")
}

func TestNamespaceDefaultsValidator_PrometheusAddressSSRF(t *testing.T) {
	v := &AttuneNamespaceDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneNamespaceDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "production"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			MetricsSource: &attunev1alpha1.MetricsSource{
				Prometheus: &attunev1alpha1.PrometheusConfig{
					Address: "http://127.0.0.1:9090",
				},
			},
		},
	}
	_, err := v.ValidateCreate(context.Background(), defaults)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "metricsSource.prometheus.address")
}

func TestNamespaceDefaultsValidator_RecordsRejectedMetric(t *testing.T) {
	operatormetrics.WebhookValidationTotal.Reset()

	v := &AttuneNamespaceDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneNamespaceDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "production"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			CostPricing: &attunev1alpha1.CostPricing{
				CPUPerCoreHour: "invalid",
			},
		},
	}

	_, err := v.ValidateCreate(context.Background(), defaults)
	require.Error(t, err)

	counter, err := operatormetrics.WebhookValidationTotal.GetMetricWithLabelValues("namespace_defaults_validate_create", "rejected")
	require.NoError(t, err)
	var metric io_prometheus_client.Metric
	require.NoError(t, counter.Write(&metric))
	assert.Equal(t, 1.0, metric.GetCounter().GetValue())
}

func TestDefaultsValidate_OverheadInvalid(t *testing.T) {
	tests := []struct {
		name    string
		cpu     string
		memory  string
		wantErr string
	}{
		{"NaN CPU", "NaN", "30", "must be a finite number"},
		{"negative CPU", "-5", "30", "must be non-negative"},
		{"CPU exceeds max", "1000", "30", "cpu.overhead must be <= 900"},
		{"NaN memory", "20", "NaN", "must be a finite number"},
		{"negative memory", "20", "-1.5", "must be non-negative"},
		{"memory exceeds max", "20", "1000", "memory.overhead must be <= 900"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := &AttuneDefaultsValidator{}
			defaults := &attunev1alpha1.AttuneDefaults{
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
				Spec: attunev1alpha1.AttuneDefaultsSpec{
					CPU: &attunev1alpha1.ResourceConfig{
						Percentile: 95,
						Overhead:   tc.cpu,
					},
					Memory: &attunev1alpha1.ResourceConfig{
						Percentile: 99,
						Overhead:   tc.memory,
					},
				},
			}

			_, err := v.ValidateCreate(context.Background(), defaults)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestDefaultsValidate_UnsupportedPercentile(t *testing.T) {
	tests := []struct {
		name       string
		resource   string
		percentile int32
		wantErr    string
	}{
		{"CPU percentile 75", "cpu", 75, "cpu.percentile 75"},
		{"memory percentile 80", "memory", 80, "memory.percentile 80"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := &AttuneDefaultsValidator{}
			defaults := &attunev1alpha1.AttuneDefaults{
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
				Spec:       attunev1alpha1.AttuneDefaultsSpec{},
			}
			rc := &attunev1alpha1.ResourceConfig{Percentile: tc.percentile}
			if tc.resource == "cpu" {
				defaults.Spec.CPU = rc
			} else {
				defaults.Spec.Memory = rc
			}

			_, err := v.ValidateCreate(context.Background(), defaults)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestDefaultsValidate_BoundsMinExceedsMax(t *testing.T) {
	tests := []struct {
		name     string
		resource string
		min      string
		max      string
		wantErr  string
	}{
		{"CPU min > max", "cpu", "2", "1", "cpu.minAllowed"},
		{"memory min > max", "memory", "2Gi", "1Gi", "memory.minAllowed"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := &AttuneDefaultsValidator{}
			defaults := &attunev1alpha1.AttuneDefaults{
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
				Spec:       attunev1alpha1.AttuneDefaultsSpec{},
			}
			minQ := resource.MustParse(tc.min)
			maxQ := resource.MustParse(tc.max)
			rc := &attunev1alpha1.ResourceConfig{
				MinAllowed: &minQ,
				MaxAllowed: &maxQ,
			}
			if tc.resource == "cpu" {
				defaults.Spec.CPU = rc
			} else {
				defaults.Spec.Memory = rc
			}

			_, err := v.ValidateCreate(context.Background(), defaults)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Contains(t, err.Error(), "must be <=")
		})
	}
}

func TestDefaultsValidate_MaxAllowedCaps(t *testing.T) {
	tests := []struct {
		name    string
		cpuMax  string
		memMax  string
		wantErr string
	}{
		{name: "CPU 257 rejected", cpuMax: "257", wantErr: "cpu.maxAllowed"},
		{name: "memory 17Ti rejected", memMax: "17Ti", wantErr: "memory.maxAllowed"},
		{name: "CPU 256 accepted", cpuMax: "256"},
		{name: "CPU 256000m accepted", cpuMax: "256000m"},
		{name: "CPU 256001m rejected", cpuMax: "256001m", wantErr: "cpu.maxAllowed"},
		{name: "memory 16Ti accepted", memMax: "16Ti"},
		{name: "CPU 256 and memory 16Ti accepted", cpuMax: "256", memMax: "16Ti"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := &AttuneDefaultsValidator{}
			defaults := &attunev1alpha1.AttuneDefaults{
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
				Spec:       attunev1alpha1.AttuneDefaultsSpec{},
			}
			if tc.cpuMax != "" {
				q := resource.MustParse(tc.cpuMax)
				defaults.Spec.CPU = &attunev1alpha1.ResourceConfig{MaxAllowed: &q}
			}
			if tc.memMax != "" {
				q := resource.MustParse(tc.memMax)
				defaults.Spec.Memory = &attunev1alpha1.ResourceConfig{MaxAllowed: &q}
			}

			_, err := v.ValidateCreate(context.Background(), defaults)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Contains(t, err.Error(), "exceeds the maximum allowed value")
		})
	}
}

func TestDefaultsValidate_BurstSensitivityInvalid(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantErr string
	}{
		{"negative", "-0.1", "non-negative"},
		{"exceeds max", "1.5", "<= 1.0"},
		{"not a number", "abc", "not a valid number"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := &AttuneDefaultsValidator{}
			defaults := &attunev1alpha1.AttuneDefaults{
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
				Spec: attunev1alpha1.AttuneDefaultsSpec{
					CPU: &attunev1alpha1.ResourceConfig{
						BurstSensitivity: &tc.value,
					},
				},
			}

			_, err := v.ValidateCreate(context.Background(), defaults)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestDefaultsValidate_StartupBoostInvalid(t *testing.T) {
	tests := []struct {
		name       string
		multiplier string
		duration   time.Duration
		wantErr    string
	}{
		{"multiplier exactly 1", "1.0", 30 * time.Second, "must be > 1.0"},
		{"multiplier below 1", "0.5", 30 * time.Second, "must be > 1.0"},
		{"multiplier exceeds max", "11.0", 30 * time.Second, "must be <= 10.0"},
		{"duration too short", "2.0", 5 * time.Second, "at least 10s"},
		{"duration too long", "2.0", 2 * time.Hour, "at most 1h"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := &AttuneDefaultsValidator{}
			defaults := &attunev1alpha1.AttuneDefaults{
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
				Spec: attunev1alpha1.AttuneDefaultsSpec{
					CPU: &attunev1alpha1.ResourceConfig{
						StartupBoost: &attunev1alpha1.StartupBoost{
							Multiplier: tc.multiplier,
							Duration:   metav1.Duration{Duration: tc.duration},
						},
					},
				},
			}

			_, err := v.ValidateCreate(context.Background(), defaults)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestDefaultsValidate_CooldownInvalid(t *testing.T) {
	tests := []struct {
		name     string
		cooldown time.Duration
		wantErr  string
	}{
		{"sub-minute cooldown", 30 * time.Second, "cooldown must be at least 1m"},
		{"negative cooldown", -5 * time.Minute, "cooldown must be non-negative"},
		{"zero cooldown", 0, "must be at least 1m, or omit the field"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := &AttuneDefaultsValidator{}
			defaults := &attunev1alpha1.AttuneDefaults{
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
				Spec: attunev1alpha1.AttuneDefaultsSpec{
					UpdateStrategy: &attunev1alpha1.UpdateStrategy{
						Cooldown: &metav1.Duration{Duration: tc.cooldown},
					},
				},
			}

			_, err := v.ValidateCreate(context.Background(), defaults)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestDefaultsValidate_BudgetCapInvalid(t *testing.T) {
	tests := []struct {
		name    string
		spec    attunev1alpha1.AttuneDefaultsSpec
		wantErr string
	}{
		{
			name: "negative maxTotalCpuIncrease",
			spec: attunev1alpha1.AttuneDefaultsSpec{
				UpdateStrategy: &attunev1alpha1.UpdateStrategy{
					MaxTotalCPUIncrease: resourcePtr("-500m"),
				},
			},
			wantErr: "maxTotalCpuIncrease must be non-negative",
		},
		{
			name: "negative maxTotalMemoryIncrease",
			spec: attunev1alpha1.AttuneDefaultsSpec{
				UpdateStrategy: &attunev1alpha1.UpdateStrategy{
					MaxTotalMemoryIncrease: resourcePtr("-1Gi"),
				},
			},
			wantErr: "maxTotalMemoryIncrease must be non-negative",
		},
		{
			name: "negative maxCpuIncreasePerMinute",
			spec: attunev1alpha1.AttuneDefaultsSpec{
				UpdateStrategy: &attunev1alpha1.UpdateStrategy{
					MaxCPUIncreasePerMinute: resourcePtr("-500m"),
				},
			},
			wantErr: "maxCpuIncreasePerMinute must be non-negative",
		},
		{
			name: "negative maxMemoryIncreasePerMinute",
			spec: attunev1alpha1.AttuneDefaultsSpec{
				UpdateStrategy: &attunev1alpha1.UpdateStrategy{
					MaxMemoryIncreasePerMinute: resourcePtr("-1Gi"),
				},
			},
			wantErr: "maxMemoryIncreasePerMinute must be non-negative",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := &AttuneDefaultsValidator{}
			defaults := &attunev1alpha1.AttuneDefaults{
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
				Spec:       tc.spec,
			}

			_, err := v.ValidateCreate(context.Background(), defaults)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func resourcePtr(s string) *resource.Quantity {
	q := resource.MustParse(s)
	return &q
}

func TestDefaultsValidate_SafetyObservationPeriodInvalid(t *testing.T) {
	tests := []struct {
		name    string
		period  time.Duration
		wantErr string
	}{
		{"negative", -time.Minute, "safetyObservationPeriod must be non-negative"},
		{"below minimum", 30 * time.Second, "safetyObservationPeriod must be at least 1m"},
		{"zero", 0, "must be at least 1m, or omit the field"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := &AttuneDefaultsValidator{}
			defaults := &attunev1alpha1.AttuneDefaults{
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
				Spec: attunev1alpha1.AttuneDefaultsSpec{
					UpdateStrategy: &attunev1alpha1.UpdateStrategy{
						SafetyObservationPeriod: &metav1.Duration{Duration: tc.period},
					},
				},
			}

			_, err := v.ValidateCreate(context.Background(), defaults)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestDefaultsValidate_CanaryObservationPeriodInvalid(t *testing.T) {
	tests := []struct {
		name    string
		period  time.Duration
		wantErr string
	}{
		{"negative", -time.Minute, "canary.observationPeriod must be non-negative"},
		{"below minimum", 30 * time.Second, "canary.observationPeriod must be at least 1m"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := &AttuneDefaultsValidator{}
			defaults := &attunev1alpha1.AttuneDefaults{
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
				Spec: attunev1alpha1.AttuneDefaultsSpec{
					UpdateStrategy: &attunev1alpha1.UpdateStrategy{
						Canary: &attunev1alpha1.CanaryConfig{
							Percentage:        10,
							ObservationPeriod: metav1.Duration{Duration: tc.period},
						},
					},
				},
			}

			_, err := v.ValidateCreate(context.Background(), defaults)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestDefaultsValidate_CanaryObservationPeriodZeroAccepted(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	defaults := &attunev1alpha1.AttuneDefaults{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: attunev1alpha1.AttuneDefaultsSpec{
			UpdateStrategy: &attunev1alpha1.UpdateStrategy{
				Canary: &attunev1alpha1.CanaryConfig{
					Percentage:        10,
					ObservationPeriod: metav1.Duration{Duration: 0},
				},
			},
		},
	}

	_, err := v.ValidateCreate(context.Background(), defaults)
	assert.NoError(t, err)
}

func TestDefaultsValidate_SLOGuardrailsInvalid(t *testing.T) {
	tests := []struct {
		name       string
		guardrails []attunev1alpha1.SLOGuardrail
		wantErr    string
	}{
		{
			name: "empty name",
			guardrails: []attunev1alpha1.SLOGuardrail{
				{Name: "", Query: "up", Threshold: "1"},
			},
			wantErr: "name is required",
		},
		{
			name: "duplicate name",
			guardrails: []attunev1alpha1.SLOGuardrail{
				{Name: "slo1", Query: "up", Threshold: "1"},
				{Name: "slo1", Query: "down", Threshold: "0"},
			},
			wantErr: "is duplicated",
		},
		{
			name: "empty query",
			guardrails: []attunev1alpha1.SLOGuardrail{
				{Name: "slo1", Query: "", Threshold: "1"},
			},
			wantErr: "query is required",
		},
		{
			name: "empty threshold",
			guardrails: []attunev1alpha1.SLOGuardrail{
				{Name: "slo1", Query: "up", Threshold: ""},
			},
			wantErr: "threshold is required",
		},
		{
			name: "non-numeric threshold",
			guardrails: []attunev1alpha1.SLOGuardrail{
				{Name: "slo1", Query: "up", Threshold: "abc"},
			},
			wantErr: "not a valid number",
		},
		{
			name: "NaN threshold",
			guardrails: []attunev1alpha1.SLOGuardrail{
				{Name: "slo1", Query: "up", Threshold: "NaN"},
			},
			wantErr: "must be a finite number",
		},
		{
			name: "Inf threshold",
			guardrails: []attunev1alpha1.SLOGuardrail{
				{Name: "slo1", Query: "up", Threshold: "Inf"},
			},
			wantErr: "must be a finite number",
		},
		{
			name: "invalid comparison",
			guardrails: []attunev1alpha1.SLOGuardrail{
				{Name: "slo1", Query: "up", Threshold: "1", Comparison: "equals"},
			},
			wantErr: "must be \"above\" or \"below\"",
		},
		{
			name: "negative evaluationWindow",
			guardrails: []attunev1alpha1.SLOGuardrail{
				{Name: "slo1", Query: "up", Threshold: "1", EvaluationWindow: &metav1.Duration{Duration: -time.Minute}},
			},
			wantErr: "evaluationWindow must be non-negative",
		},
		{
			name: "evaluationWindow below minimum",
			guardrails: []attunev1alpha1.SLOGuardrail{
				{Name: "slo1", Query: "up", Threshold: "1", EvaluationWindow: &metav1.Duration{Duration: 30 * time.Second}},
			},
			wantErr: "evaluationWindow must be at least 1m",
		},
		{
			name: "zero evaluationWindow",
			guardrails: []attunev1alpha1.SLOGuardrail{
				{Name: "slo1", Query: "up", Threshold: "1", EvaluationWindow: &metav1.Duration{Duration: 0}},
			},
			wantErr: "must be at least 1m, or omit the field",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := &AttuneDefaultsValidator{}
			defaults := &attunev1alpha1.AttuneDefaults{
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
				Spec: attunev1alpha1.AttuneDefaultsSpec{
					UpdateStrategy: &attunev1alpha1.UpdateStrategy{
						SLOGuardrails: tc.guardrails,
					},
				},
			}

			_, err := v.ValidateCreate(context.Background(), defaults)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestDefaultsValidate_HistoryWindowInvalid(t *testing.T) {
	tests := []struct {
		name    string
		window  time.Duration
		wantErr string
	}{
		{"below minimum", 30 * time.Minute, "historyWindow must be at least 1h"},
		{"above maximum", 1000 * time.Hour, "historyWindow must be at most 720h"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := &AttuneDefaultsValidator{}
			defaults := &attunev1alpha1.AttuneDefaults{
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
				Spec: attunev1alpha1.AttuneDefaultsSpec{
					MetricsSource: &attunev1alpha1.MetricsSource{
						HistoryWindow: &metav1.Duration{Duration: tc.window},
					},
				},
			}

			_, err := v.ValidateCreate(context.Background(), defaults)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestDefaultsValidator_RejectsMultipleMetricsProviders(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	tests := []struct {
		name string
		ms   *attunev1alpha1.MetricsSource
	}{
		{
			name: "prometheus and datadog",
			ms: &attunev1alpha1.MetricsSource{
				Prometheus: &attunev1alpha1.PrometheusConfig{Address: "http://prom:9090"},
				Datadog:    &attunev1alpha1.DatadogConfig{Site: "datadoghq.com"},
			},
		},
		{
			name: "datadog and cloudwatch",
			ms: &attunev1alpha1.MetricsSource{
				Datadog:    &attunev1alpha1.DatadogConfig{Site: "datadoghq.com"},
				CloudWatch: &attunev1alpha1.CloudWatchConfig{Region: "us-east-1", ClusterName: "prod"},
			},
		},
		{
			name: "cloudwatch and vpa",
			ms: &attunev1alpha1.MetricsSource{
				CloudWatch: &attunev1alpha1.CloudWatchConfig{Region: "us-east-1", ClusterName: "prod"},
				VPA:        &attunev1alpha1.VPAConfig{Name: "workload-vpa"},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			defaults := &attunev1alpha1.AttuneDefaults{
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
				Spec:       attunev1alpha1.AttuneDefaultsSpec{MetricsSource: tc.ms},
			}
			_, err := v.ValidateCreate(context.Background(), defaults)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "at most one of prometheus, datadog, cloudwatch, or vpa")
		})
	}
}

func TestDefaultsValidator_ProviderFieldConstraints(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	tests := []struct {
		name    string
		ms      *attunev1alpha1.MetricsSource
		wantErr string
	}{
		{
			name: "datadog missing api key name",
			ms: &attunev1alpha1.MetricsSource{
				Datadog: &attunev1alpha1.DatadogConfig{
					Site:            "datadoghq.com",
					APIKeySecretRef: &attunev1alpha1.SecretKeyRef{Key: "api-key"},
				},
			},
			wantErr: "metricsSource.datadog.apiKeySecretRef.name is required",
		},
		{
			name: "datadog missing api key key",
			ms: &attunev1alpha1.MetricsSource{
				Datadog: &attunev1alpha1.DatadogConfig{
					Site:            "datadoghq.com",
					APIKeySecretRef: &attunev1alpha1.SecretKeyRef{Name: "dd-key"},
				},
			},
			wantErr: "metricsSource.datadog.apiKeySecretRef.key is required",
		},
		{
			name: "datadog unrecognized site",
			ms: &attunev1alpha1.MetricsSource{
				Datadog: &attunev1alpha1.DatadogConfig{
					Site:            "not-a-datadog-site.example",
					APIKeySecretRef: &attunev1alpha1.SecretKeyRef{Name: "dd-key", Key: "api-key"},
				},
			},
			wantErr: "metricsSource.datadog.site:",
		},
		{
			name: "cloudwatch missing region",
			ms: &attunev1alpha1.MetricsSource{
				CloudWatch: &attunev1alpha1.CloudWatchConfig{ClusterName: "prod"},
			},
			wantErr: "metricsSource.cloudwatch.region is required",
		},
		{
			name: "cloudwatch missing cluster name",
			ms: &attunev1alpha1.MetricsSource{
				CloudWatch: &attunev1alpha1.CloudWatchConfig{Region: "us-east-1"},
			},
			wantErr: "metricsSource.cloudwatch.clusterName is required",
		},
		{
			name: "cloudwatch SEARCH injection cluster name",
			ms: &attunev1alpha1.MetricsSource{
				CloudWatch: &attunev1alpha1.CloudWatchConfig{
					Region:      "us-east-1",
					ClusterName: `x" Namespace="kube-system" MetricName="container_memory_working_set`,
				},
			},
			wantErr: "metricsSource.cloudwatch.clusterName",
		},
		{
			name: "cloudwatch hostile role arn",
			ms: &attunev1alpha1.MetricsSource{
				CloudWatch: &attunev1alpha1.CloudWatchConfig{
					Region:      "us-east-1",
					ClusterName: "prod",
					RoleARN:     `arn:aws:iam::123456789012:role/x" extra`,
				},
			},
			wantErr: "metricsSource.cloudwatch.roleArn",
		},
		{
			name: "cloudwatch cpuUnit CoresPerHour",
			ms: &attunev1alpha1.MetricsSource{
				CloudWatch: &attunev1alpha1.CloudWatchConfig{
					Region:      "us-east-1",
					ClusterName: "prod",
					CPUUnit:     "CoresPerHour",
				},
			},
			wantErr: "metricsSource.cloudwatch.cpuUnit",
		},
		{
			name: "cloudwatch cpuUnit millicores",
			ms: &attunev1alpha1.MetricsSource{
				CloudWatch: &attunev1alpha1.CloudWatchConfig{
					Region:      "us-east-1",
					ClusterName: "prod",
					CPUUnit:     "millicores",
				},
			},
			wantErr: "metricsSource.cloudwatch.cpuUnit",
		},
		{
			name:    "vpa missing name",
			ms:      &attunev1alpha1.MetricsSource{VPA: &attunev1alpha1.VPAConfig{}},
			wantErr: "metricsSource.vpa.name is required",
		},
		{
			name: "prometheus bearer token slash",
			ms: &attunev1alpha1.MetricsSource{
				Prometheus: &attunev1alpha1.PrometheusConfig{
					Address:           "http://prom:9090",
					BearerTokenSecret: &attunev1alpha1.SecretKeyRef{Name: "other-ns/token", Key: "token"},
				},
			},
			wantErr: "bearerTokenSecret.name must not contain '/'",
		},
		{
			name: "invalid cpu recording metric",
			ms: &attunev1alpha1.MetricsSource{
				CPURecordingMetric: "has space",
			},
			wantErr: "metricsSource.cpuRecordingMetric: invalid metric name",
		},
		{
			name:    "invalid pod aggregation",
			ms:      &attunev1alpha1.MetricsSource{PodAggregation: "Median"},
			wantErr: "metricsSource.podAggregation: must be Max, Avg, or None",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			defaults := &attunev1alpha1.AttuneDefaults{
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
				Spec:       attunev1alpha1.AttuneDefaultsSpec{MetricsSource: tc.ms},
			}
			_, err := v.ValidateCreate(context.Background(), defaults)
			require.Error(t, err, "invalid provider fields on AttuneDefaults must be rejected")
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestDefaultsValidator_ValidSingleProviders(t *testing.T) {
	v := &AttuneDefaultsValidator{}
	tests := []struct {
		name string
		ms   *attunev1alpha1.MetricsSource
	}{
		{
			name: "datadog",
			ms: &attunev1alpha1.MetricsSource{
				Datadog: &attunev1alpha1.DatadogConfig{
					Site:            "datadoghq.eu",
					APIKeySecretRef: &attunev1alpha1.SecretKeyRef{Name: "dd-key", Key: "api-key"},
				},
			},
		},
		{
			name: "cloudwatch",
			ms: &attunev1alpha1.MetricsSource{
				CloudWatch: &attunev1alpha1.CloudWatchConfig{Region: "eu-west-1", ClusterName: "prod"},
			},
		},
		{
			name: "cloudwatch cpuUnit Millicores",
			ms: &attunev1alpha1.MetricsSource{
				CloudWatch: &attunev1alpha1.CloudWatchConfig{Region: "eu-west-1", ClusterName: "prod", CPUUnit: "Millicores"},
			},
		},
		{
			name: "cloudwatch cpuUnit Cores",
			ms: &attunev1alpha1.MetricsSource{
				CloudWatch: &attunev1alpha1.CloudWatchConfig{Region: "eu-west-1", ClusterName: "prod", CPUUnit: "Cores"},
			},
		},
		{
			name: "cloudwatch cpuUnit Nanocores",
			ms: &attunev1alpha1.MetricsSource{
				CloudWatch: &attunev1alpha1.CloudWatchConfig{Region: "eu-west-1", ClusterName: "prod", CPUUnit: "Nanocores"},
			},
		},
		{
			name: "vpa",
			ms:   &attunev1alpha1.MetricsSource{VPA: &attunev1alpha1.VPAConfig{Name: "workload-vpa"}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			defaults := &attunev1alpha1.AttuneDefaults{
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
				Spec:       attunev1alpha1.AttuneDefaultsSpec{MetricsSource: tc.ms},
			}
			_, err := v.ValidateCreate(context.Background(), defaults)
			require.NoError(t, err)
		})
	}
}

// defaultsStoredZeroCase is one admission request for both defaults kinds.
// A nil old spec is a create.
type defaultsStoredZeroCase struct {
	name    string
	old     *attunev1alpha1.AttuneDefaultsSpec
	oldMeta metav1.ObjectMeta
	spec    attunev1alpha1.AttuneDefaultsSpec
	meta    metav1.ObjectMeta
	wantErr string
}

func validateDefaultsKind(t *testing.T, kind string, tc defaultsStoredZeroCase) error {
	t.Helper()
	ctx := context.Background()
	switch kind {
	case "AttuneDefaults":
		v := &AttuneDefaultsValidator{}
		obj := &attunev1alpha1.AttuneDefaults{ObjectMeta: tc.meta, Spec: tc.spec}
		if tc.old == nil {
			_, err := v.ValidateCreate(ctx, obj)
			return err
		}
		_, err := v.ValidateUpdate(ctx, &attunev1alpha1.AttuneDefaults{ObjectMeta: tc.oldMeta, Spec: *tc.old}, obj)
		return err
	case "AttuneNamespaceDefaults":
		v := &AttuneNamespaceDefaultsValidator{}
		obj := &attunev1alpha1.AttuneNamespaceDefaults{ObjectMeta: tc.meta, Spec: tc.spec}
		if tc.old == nil {
			_, err := v.ValidateCreate(ctx, obj)
			return err
		}
		_, err := v.ValidateUpdate(ctx, &attunev1alpha1.AttuneNamespaceDefaults{ObjectMeta: tc.oldMeta, Spec: *tc.old}, obj)
		return err
	}
	t.Fatalf("unknown kind %q", kind)
	return nil
}

// TestDefaultsValidators_StoredZeroDuration pins #953: an update that keeps
// a stored 0s (accepted by v0.1.32) passes, the same rule as AttunePolicy.
// Create and positive-to-0s stay rejected; historyWindow is not grandfathered.
func TestDefaultsValidators_StoredZeroDuration(t *testing.T) {
	d := func(v time.Duration) *metav1.Duration { return &metav1.Duration{Duration: v} }
	slo := func(name string, window time.Duration) attunev1alpha1.SLOGuardrail {
		return attunev1alpha1.SLOGuardrail{Name: name, Query: "vector(0)", Threshold: "1", EvaluationWindow: d(window)}
	}
	spec := func(percentile int32, us *attunev1alpha1.UpdateStrategy) attunev1alpha1.AttuneDefaultsSpec {
		return attunev1alpha1.AttuneDefaultsSpec{
			CPU:            &attunev1alpha1.ResourceConfig{Percentile: percentile},
			UpdateStrategy: us,
		}
	}
	ptr := func(s attunev1alpha1.AttuneDefaultsSpec) *attunev1alpha1.AttuneDefaultsSpec { return &s }
	deleting := metav1.Now()
	const floorErr = "must be at least 1m, or omit the field"

	tests := []defaultsStoredZeroCase{
		// accept
		{
			name: "(a) unchanged cooldown 0s with unrelated change",
			old:  ptr(spec(95, &attunev1alpha1.UpdateStrategy{Cooldown: d(0)})),
			spec: spec(90, &attunev1alpha1.UpdateStrategy{Cooldown: d(0)}),
		},
		{
			name: "(b) unchanged safetyObservationPeriod 0s with unrelated change",
			old:  ptr(spec(95, &attunev1alpha1.UpdateStrategy{SafetyObservationPeriod: d(0)})),
			spec: spec(90, &attunev1alpha1.UpdateStrategy{SafetyObservationPeriod: d(0)}),
		},
		{
			name: "(c) unchanged SLO evaluationWindow 0s with unrelated change",
			old:  ptr(spec(95, &attunev1alpha1.UpdateStrategy{SLOGuardrails: []attunev1alpha1.SLOGuardrail{slo("latency", 0)}})),
			spec: spec(90, &attunev1alpha1.UpdateStrategy{SLOGuardrails: []attunev1alpha1.SLOGuardrail{slo("latency", 0)}}),
		},
		{
			name: "(c2) unchanged SLO 0s at index 1",
			old:  ptr(spec(95, &attunev1alpha1.UpdateStrategy{SLOGuardrails: []attunev1alpha1.SLOGuardrail{slo("a", 5*time.Minute), slo("b", 0)}})),
			spec: spec(90, &attunev1alpha1.UpdateStrategy{SLOGuardrails: []attunev1alpha1.SLOGuardrail{slo("a", 5*time.Minute), slo("b", 0)}}),
		},
		{
			name: "(d) stored cooldown 0s raised to 1m",
			old:  ptr(spec(95, &attunev1alpha1.UpdateStrategy{Cooldown: d(0)})),
			spec: spec(95, &attunev1alpha1.UpdateStrategy{Cooldown: d(time.Minute)}),
		},
		{
			name: "(e) stored cooldown 0s removed",
			old:  ptr(spec(95, &attunev1alpha1.UpdateStrategy{Cooldown: d(0)})),
			spec: spec(95, &attunev1alpha1.UpdateStrategy{}),
		},
		{
			name:    "(f) finalizer removed on a deleting object with stored cooldown 0s",
			old:     ptr(spec(95, &attunev1alpha1.UpdateStrategy{Cooldown: d(0)})),
			oldMeta: metav1.ObjectMeta{Name: "default", Finalizers: []string{"example.com/hold"}, DeletionTimestamp: &deleting},
			spec:    spec(95, &attunev1alpha1.UpdateStrategy{Cooldown: d(0)}),
			meta:    metav1.ObjectMeta{Name: "default", DeletionTimestamp: &deleting},
		},
		// reject
		{
			name:    "(g) create cooldown 0s",
			spec:    spec(95, &attunev1alpha1.UpdateStrategy{Cooldown: d(0)}),
			wantErr: "updateStrategy.cooldown " + floorErr,
		},
		{
			name:    "(h) create safetyObservationPeriod 0s",
			spec:    spec(95, &attunev1alpha1.UpdateStrategy{SafetyObservationPeriod: d(0)}),
			wantErr: "updateStrategy.safetyObservationPeriod " + floorErr,
		},
		{
			name:    "(i) create SLO evaluationWindow 0s",
			spec:    spec(95, &attunev1alpha1.UpdateStrategy{SLOGuardrails: []attunev1alpha1.SLOGuardrail{slo("latency", 0)}}),
			wantErr: "updateStrategy.sloGuardrails[0].evaluationWindow " + floorErr,
		},
		{
			name:    "(j) cooldown 1h to 0s",
			old:     ptr(spec(95, &attunev1alpha1.UpdateStrategy{Cooldown: d(time.Hour)})),
			spec:    spec(95, &attunev1alpha1.UpdateStrategy{Cooldown: d(0)}),
			wantErr: "updateStrategy.cooldown " + floorErr,
		},
		{
			name:    "(k) safetyObservationPeriod 5m to 0s",
			old:     ptr(spec(95, &attunev1alpha1.UpdateStrategy{SafetyObservationPeriod: d(5 * time.Minute)})),
			spec:    spec(95, &attunev1alpha1.UpdateStrategy{SafetyObservationPeriod: d(0)}),
			wantErr: "updateStrategy.safetyObservationPeriod " + floorErr,
		},
		{
			name:    "(l) SLO evaluationWindow 5m to 0s",
			old:     ptr(spec(95, &attunev1alpha1.UpdateStrategy{SLOGuardrails: []attunev1alpha1.SLOGuardrail{slo("latency", 5*time.Minute)}})),
			spec:    spec(95, &attunev1alpha1.UpdateStrategy{SLOGuardrails: []attunev1alpha1.SLOGuardrail{slo("latency", 0)}}),
			wantErr: "updateStrategy.sloGuardrails[0].evaluationWindow " + floorErr,
		},
		{
			name:    "(m) omitted cooldown to 0s",
			old:     ptr(spec(95, &attunev1alpha1.UpdateStrategy{})),
			spec:    spec(95, &attunev1alpha1.UpdateStrategy{Cooldown: d(0)}),
			wantErr: "updateStrategy.cooldown " + floorErr,
		},
		{
			name:    "(n) nil updateStrategy to cooldown 0s",
			old:     ptr(spec(95, nil)),
			spec:    spec(95, &attunev1alpha1.UpdateStrategy{Cooldown: d(0)}),
			wantErr: "updateStrategy.cooldown " + floorErr,
		},
		{
			name:    "(o) SLO entry inserted ahead of a stored 0s",
			old:     ptr(spec(95, &attunev1alpha1.UpdateStrategy{SLOGuardrails: []attunev1alpha1.SLOGuardrail{slo("a", 5*time.Minute), slo("b", 0)}})),
			spec:    spec(95, &attunev1alpha1.UpdateStrategy{SLOGuardrails: []attunev1alpha1.SLOGuardrail{slo("new", 5*time.Minute), slo("a", 5*time.Minute), slo("b", 0)}}),
			wantErr: "updateStrategy.sloGuardrails[2].evaluationWindow " + floorErr,
		},
		{
			name:    "(o2) SLO list reordered moves a stored 0s to another index",
			old:     ptr(spec(95, &attunev1alpha1.UpdateStrategy{SLOGuardrails: []attunev1alpha1.SLOGuardrail{slo("a", 0), slo("b", 5*time.Minute)}})),
			spec:    spec(95, &attunev1alpha1.UpdateStrategy{SLOGuardrails: []attunev1alpha1.SLOGuardrail{slo("b", 5*time.Minute), slo("a", 0)}}),
			wantErr: "updateStrategy.sloGuardrails[1].evaluationWindow " + floorErr,
		},
		{
			name:    "(p) stored cooldown 0s to 30s",
			old:     ptr(spec(95, &attunev1alpha1.UpdateStrategy{Cooldown: d(0)})),
			spec:    spec(95, &attunev1alpha1.UpdateStrategy{Cooldown: d(30 * time.Second)}),
			wantErr: "updateStrategy.cooldown must be at least 1m",
		},
		{
			name: "(q) unchanged historyWindow 0s is not grandfathered",
			old: &attunev1alpha1.AttuneDefaultsSpec{
				CPU:           &attunev1alpha1.ResourceConfig{Percentile: 95},
				MetricsSource: &attunev1alpha1.MetricsSource{HistoryWindow: d(0)},
			},
			spec: attunev1alpha1.AttuneDefaultsSpec{
				CPU:           &attunev1alpha1.ResourceConfig{Percentile: 90},
				MetricsSource: &attunev1alpha1.MetricsSource{HistoryWindow: d(0)},
			},
			wantErr: "metricsSource.historyWindow must be at least 1h",
		},
		{
			name:    "(r) stored cooldown 0s does not admit a new safetyObservationPeriod 0s",
			old:     ptr(spec(95, &attunev1alpha1.UpdateStrategy{Cooldown: d(0), SafetyObservationPeriod: d(time.Hour)})),
			spec:    spec(95, &attunev1alpha1.UpdateStrategy{Cooldown: d(0), SafetyObservationPeriod: d(0)}),
			wantErr: "updateStrategy.safetyObservationPeriod " + floorErr,
		},
	}

	for _, kind := range []string{"AttuneDefaults", "AttuneNamespaceDefaults"} {
		for _, tc := range tests {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				err := validateDefaultsKind(t, kind, tc)
				if tc.wantErr == "" {
					assert.NoError(t, err)
					return
				}
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
			})
		}
	}
}
