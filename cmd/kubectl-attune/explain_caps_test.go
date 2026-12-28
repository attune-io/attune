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

package main

import (
	"bytes"
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/attune-io/attune/internal/cluster"
)

func TestPrintExplain_LimitedSwapSentence(t *testing.T) {
	policy := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "attune.io/v1alpha1",
		"kind":       "AttunePolicy",
		"metadata": map[string]interface{}{
			"name":      "my-policy",
			"namespace": "default",
		},
	}}
	scheme := runtime.NewScheme()
	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{
			gvr:                  "AttunePolicyList",
			namespaceDefaultsGVR: "AttuneNamespaceDefaultsList",
			defaultsGVR:          "AttuneDefaultsList",
		}, policy)
	sentence := "swapBehavior LimitedSwap"
	for _, tc := range []struct {
		name    string
		minor   uint
		present bool
	}{
		{name: "1.38", minor: 38, present: true},
		{name: "1.37", minor: 37, present: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := os.Stdout
			r, w, err := os.Pipe()
			require.NoError(t, err)
			os.Stdout = w
			printExplainCaps(context.Background(), dynClient, "default", "my-policy", &cluster.Capabilities{
				Major:      1,
				Minor:      tc.minor,
				GitVersion: "v1." + tc.name + ".0",
			})
			require.NoError(t, w.Close())
			os.Stdout = old
			var buf bytes.Buffer
			_, err = buf.ReadFrom(r)
			require.NoError(t, err)
			if tc.present {
				assert.Contains(t, buf.String(), sentence)
			} else {
				assert.NotContains(t, buf.String(), sentence)
			}
		})
	}
}
