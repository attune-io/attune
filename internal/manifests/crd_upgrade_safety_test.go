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

package manifests

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

func TestCheckCRDUpgradeDirs(t *testing.T) {
	t.Parallel()

	old := testWidgetCRD(nil)
	cases := []struct {
		name    string
		newCRD  *apiextensionsv1.CustomResourceDefinition
		want    []string
		omitNew bool
	}{
		{
			name:   "identical",
			newCRD: testWidgetCRD(nil),
		},
		{
			name: "optional field added",
			newCRD: testWidgetCRD(func(crd *apiextensionsv1.CustomResourceDefinition) {
				spec := specProps(crd)
				spec.Properties["color"] = apiextensionsv1.JSONSchemaProps{Type: "string"}
				setSpecProps(crd, spec)
			}),
		},
		{
			name: "field removed",
			newCRD: testWidgetCRD(func(crd *apiextensionsv1.CustomResourceDefinition) {
				spec := specProps(crd)
				delete(spec.Properties, "size")
				setSpecProps(crd, spec)
			}),
			want: []string{"widgets.example.com v1alpha1.spec.size: field removed"},
		},
		{
			name: "type changed",
			newCRD: testWidgetCRD(func(crd *apiextensionsv1.CustomResourceDefinition) {
				spec := specProps(crd)
				size := spec.Properties["size"]
				size.Type = "integer"
				spec.Properties["size"] = size
				setSpecProps(crd, spec)
			}),
			want: []string{"widgets.example.com v1alpha1.spec.size: type changed from string to integer"},
		},
		{
			name: "newly required",
			newCRD: testWidgetCRD(func(crd *apiextensionsv1.CustomResourceDefinition) {
				spec := specProps(crd)
				spec.Required = []string{"size"}
				setSpecProps(crd, spec)
			}),
			want: []string{"widgets.example.com v1alpha1.spec.size: newly required"},
		},
		{
			name: "scope changed",
			newCRD: testWidgetCRD(func(crd *apiextensionsv1.CustomResourceDefinition) {
				crd.Spec.Scope = apiextensionsv1.ClusterScoped
			}),
			want: []string{"widgets.example.com: scope changed from Namespaced to Cluster"},
		},
		{
			name: "version removed",
			newCRD: testWidgetCRD(func(crd *apiextensionsv1.CustomResourceDefinition) {
				crd.Spec.Versions[0].Name = "v1"
			}),
			want: []string{"widgets.example.com v1alpha1: version removed"},
		},
		{
			name:    "crd removed",
			omitNew: true,
			want:    []string{"widgets.example.com: CRD removed"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			oldDir := t.TempDir()
			newDir := t.TempDir()
			writeCRD(t, oldDir, old)
			if !tc.omitNew {
				writeCRD(t, newDir, tc.newCRD)
			}
			err := CheckCRDUpgradeDirs(oldDir, newDir)
			if len(tc.want) == 0 {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, want := range tc.want {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}

func TestCheckCRDUpgradeDirsNestedSchema(t *testing.T) {
	t.Parallel()

	old := testWidgetCRD(func(crd *apiextensionsv1.CustomResourceDefinition) {
		spec := specProps(crd)
		spec.Properties["tags"] = apiextensionsv1.JSONSchemaProps{
			Type: "array",
			Items: &apiextensionsv1.JSONSchemaPropsOrArray{
				Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object",
					Properties: map[string]apiextensionsv1.JSONSchemaProps{
						"name": {Type: "string"},
					},
				},
			},
		}
		spec.Properties["labels"] = apiextensionsv1.JSONSchemaProps{
			Type: "object",
			AdditionalProperties: &apiextensionsv1.JSONSchemaPropsOrBool{
				Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object",
					Properties: map[string]apiextensionsv1.JSONSchemaProps{
						"value": {Type: "string"},
					},
				},
			},
		}
		setSpecProps(crd, spec)
	})
	changed := testWidgetCRD(func(crd *apiextensionsv1.CustomResourceDefinition) {
		spec := specProps(crd)
		spec.Properties["tags"] = apiextensionsv1.JSONSchemaProps{
			Type: "array",
			Items: &apiextensionsv1.JSONSchemaPropsOrArray{
				Schema: &apiextensionsv1.JSONSchemaProps{Type: "object"},
			},
		}
		spec.Properties["labels"] = apiextensionsv1.JSONSchemaProps{Type: "object"}
		setSpecProps(crd, spec)
	})

	oldDir := t.TempDir()
	newDir := t.TempDir()
	writeCRD(t, oldDir, old)
	writeCRD(t, newDir, changed)
	err := CheckCRDUpgradeDirs(oldDir, newDir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "widgets.example.com v1alpha1.spec.tags[].name: field removed")
	assert.Contains(t, err.Error(), "widgets.example.com v1alpha1.spec.labels.additionalProperties: schema removed")
}

func TestCurrentCRDsAreUpgradeSafeAgainstThemselves(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(repoRoot(t), "config", "crd", "bases")
	require.NoError(t, CheckCRDUpgradeDirs(dir, dir))
}

func testWidgetCRD(mutate func(*apiextensionsv1.CustomResourceDefinition)) *apiextensionsv1.CustomResourceDefinition {
	crd := &apiextensionsv1.CustomResourceDefinition{}
	crd.Name = "widgets.example.com"
	crd.Spec.Group = "example.com"
	crd.Spec.Scope = apiextensionsv1.NamespaceScoped
	crd.Spec.Names.Kind = "Widget"
	crd.Spec.Names.Plural = "widgets"
	crd.Spec.Versions = []apiextensionsv1.CustomResourceDefinitionVersion{{
		Name:    "v1alpha1",
		Served:  true,
		Storage: true,
		Schema: &apiextensionsv1.CustomResourceValidation{
			OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
				Type: "object",
				Properties: map[string]apiextensionsv1.JSONSchemaProps{
					"spec": {
						Type: "object",
						Properties: map[string]apiextensionsv1.JSONSchemaProps{
							"size": {Type: "string"},
						},
					},
				},
			},
		},
	}}
	if mutate != nil {
		mutate(crd)
	}
	return crd
}

func specProps(crd *apiextensionsv1.CustomResourceDefinition) apiextensionsv1.JSONSchemaProps {
	return crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
}

func setSpecProps(crd *apiextensionsv1.CustomResourceDefinition, spec apiextensionsv1.JSONSchemaProps) {
	props := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties
	props["spec"] = spec
	crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties = props
}

func writeCRD(t *testing.T, dir string, crd *apiextensionsv1.CustomResourceDefinition) {
	t.Helper()
	body, err := yaml.Marshal(crd)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, crd.Name+".yaml"), body, 0o644))
}
