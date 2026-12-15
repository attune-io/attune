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

package validation

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPrometheusAddress_Valid(t *testing.T) {
	valid := []string{
		"http://prometheus-server.monitoring:80",
		"https://prometheus.monitoring:9090",
		"http://10.96.0.1:9090",
	}
	for _, addr := range valid {
		assert.NoError(t, PrometheusAddress(addr), "expected valid: %s", addr)
	}
}

func TestPrometheusAddress_BlockedMetadata(t *testing.T) {
	blocked := []string{
		"http://169.254.169.254/latest/meta-data",
		"http://metadata.google.internal/computeMetadata",
		"http://METADATA.GOOGLE.INTERNAL/foo",
		"http://instance-data.ec2.internal",
		"http://metadata.internal",
		"http://[fd00:ec2::254]/latest/meta-data/",
	}
	for _, addr := range blocked {
		err := PrometheusAddress(addr)
		assert.Error(t, err, "expected blocked: %s", addr)
	}
}

func TestPrometheusAddress_BlockedLoopback(t *testing.T) {
	assert.Error(t, PrometheusAddress("http://127.0.0.1:9090"))
	assert.Error(t, PrometheusAddress("http://[::1]:9090"))
	assert.Error(t, PrometheusAddress("http://[::ffff:127.0.0.1]:9090"))
	for _, addr := range []string{
		"http://127.1:9090",
		"http://127.0.1:9090",
		"http://2130706433:9090",
		"http://0x7f.0.0.1:9090",
		"http://0177.0.0.1:9090",
		"http://127.0.0.1.:9090",
	} {
		assert.Error(t, PrometheusAddress(addr), addr)
	}
}

func TestPrometheusAddress_BlockedMetadataTrailingDot(t *testing.T) {
	for _, addr := range []string{
		"http://metadata.google.internal.:9090",
		"http://metadata.goog/computeMetadata/v1/",
		"http://169.254.169.254.:9090",
		"http://100.100.100.200/latest/meta-data/",
	} {
		assert.Error(t, PrometheusAddress(addr), addr)
	}
}

func TestPrometheusAddress_AllowsClusterAndLocalhost(t *testing.T) {
	assert.NoError(t, PrometheusAddress("http://10.96.0.1:9090"))
	assert.NoError(t, PrometheusAddress("http://174063617:9090"))
	assert.NoError(t, PrometheusAddress("http://localhost:9090"))
	assert.NoError(t, PrometheusAddress("http://prometheus.monitoring.svc:9090"))
}

func TestPrometheusAddress_InetAtonOverflowIsNotAnAddress(t *testing.T) {
	// 6425673729 is 2^32 + 127.0.0.1. Masking to 32 bits yields loopback.
	assert.NoError(t, PrometheusAddress("http://6425673729:9090"))
	assert.NoError(t, PrometheusAddress("http://0x100000001:9090"))
}

func TestPrometheusAddress_BlockedLinkLocal(t *testing.T) {
	assert.Error(t, PrometheusAddress("http://[fe80::1]:9090"))
}

func TestPrometheusAddress_BlockedUnspecified(t *testing.T) {
	assert.Error(t, PrometheusAddress("http://0.0.0.0:9090"))
	assert.Error(t, PrometheusAddress("http://[::]:9090"))
}

func TestPrometheusAddress_BadScheme(t *testing.T) {
	assert.Error(t, PrometheusAddress("ftp://prometheus:9090"))
}

func TestPrometheusAddress_NoHost(t *testing.T) {
	assert.Error(t, PrometheusAddress("http://"))
}

func TestPrometheusAddress_RejectsUserinfo(t *testing.T) {
	err := PrometheusAddress("http://user:pass@prometheus.monitoring:9090")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "must not include userinfo")

	err = PrometheusAddress("https://user@prometheus.monitoring:9090")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "must not include userinfo")
}

func TestPrometheusAddress_InvalidURLOmitsUserinfo(t *testing.T) {
	err := PrometheusAddress("http://user:s3cret@bad host")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid URL")
	assert.NotContains(t, err.Error(), "s3cret")
	assert.NotContains(t, err.Error(), "user:")
}

func TestPrometheusQueryParameters_AllowsBackendSpecificKeys(t *testing.T) {
	err := PrometheusQueryParameters(map[string]string{
		"dedup":            "true",
		"partial_response": "true",
		"tenant":           "acme",
	})
	assert.NoError(t, err)
}

func TestPrometheusQueryParameters_RejectsReservedKeys(t *testing.T) {
	tests := []string{"query", "time", "start", "end", "step", "timeout", "QUERY"}
	for _, key := range tests {
		err := PrometheusQueryParameters(map[string]string{key: "override"})
		assert.Error(t, err, "expected reserved key to be rejected: %s", key)
		assert.Contains(t, err.Error(), "reserved")
	}
}
