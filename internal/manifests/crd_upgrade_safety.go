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
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// CheckCRDUpgradeDirs compares CRD manifests in oldDir with CRD manifests
// in newDir. A CRD that exists only in newDir is allowed. A CRD that
// disappears, or a change that would make OLM hold an InstallPlan, is
// returned as one error whose lines are sorted.
func CheckCRDUpgradeDirs(oldDir, newDir string) error {
	oldCRDs, err := loadCRDDir(oldDir)
	if err != nil {
		return fmt.Errorf("read old CRDs: %w", err)
	}
	newCRDs, err := loadCRDDir(newDir)
	if err != nil {
		return fmt.Errorf("read new CRDs: %w", err)
	}
	var problems []string
	for name, oldCRD := range oldCRDs {
		newCRD, ok := newCRDs[name]
		if !ok {
			problems = append(problems, name+": CRD removed")
			continue
		}
		problems = append(problems, checkCRDUpgrade(oldCRD, newCRD)...)
	}
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	return fmt.Errorf("CRD upgrade is not safe for OLM:\n%s", strings.Join(problems, "\n"))
}

func loadCRDDir(dir string) (map[string]*apiextensionsv1.CustomResourceDefinition, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := make(map[string]*apiextensionsv1.CustomResourceDefinition)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".yaml") && !strings.HasSuffix(name, ".yml") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // dir is the repo CRD directory the caller named
		if err != nil {
			return nil, err
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(body, &crd); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if crd.Name == "" {
			return nil, fmt.Errorf("%s: CRD has no metadata.name", name)
		}
		if _, dup := out[crd.Name]; dup {
			return nil, fmt.Errorf("%s: duplicate CRD %s", name, crd.Name)
		}
		out[crd.Name] = &crd
	}
	return out, nil
}

func checkCRDUpgrade(oldCRD, newCRD *apiextensionsv1.CustomResourceDefinition) []string {
	var problems []string
	name := oldCRD.Name
	if normalizeScope(oldCRD.Spec.Scope) != normalizeScope(newCRD.Spec.Scope) {
		problems = append(problems, fmt.Sprintf(
			"%s: scope changed from %s to %s",
			name, normalizeScope(oldCRD.Spec.Scope), normalizeScope(newCRD.Spec.Scope),
		))
	}
	newVersions := make(map[string]apiextensionsv1.CustomResourceDefinitionVersion, len(newCRD.Spec.Versions))
	for _, version := range newCRD.Spec.Versions {
		newVersions[version.Name] = version
	}
	for _, oldVersion := range oldCRD.Spec.Versions {
		newVersion, ok := newVersions[oldVersion.Name]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s %s: version removed", name, oldVersion.Name))
			continue
		}
		prefix := name + " " + oldVersion.Name
		problems = append(problems, checkSchema(prefix, schemaOf(oldVersion), schemaOf(newVersion))...)
	}
	return problems
}

func normalizeScope(scope apiextensionsv1.ResourceScope) string {
	if scope == "" {
		return string(apiextensionsv1.NamespaceScoped)
	}
	return string(scope)
}

func schemaOf(version apiextensionsv1.CustomResourceDefinitionVersion) *apiextensionsv1.JSONSchemaProps {
	if version.Schema == nil {
		return nil
	}
	return version.Schema.OpenAPIV3Schema
}

func checkSchema(path string, oldSchema, newSchema *apiextensionsv1.JSONSchemaProps) []string {
	if oldSchema == nil {
		return nil
	}
	if newSchema == nil {
		return []string{path + ": schema removed"}
	}
	var problems []string
	if oldSchema.Type != "" && oldSchema.Type != newSchema.Type {
		problems = append(problems, fmt.Sprintf(
			"%s: type changed from %s to %s", path, oldSchema.Type, newSchema.Type,
		))
	}
	if oldSchema.XIntOrString != newSchema.XIntOrString {
		problems = append(problems, path+": int-or-string changed")
	}
	oldRequired := make(map[string]struct{}, len(oldSchema.Required))
	for _, field := range oldSchema.Required {
		oldRequired[field] = struct{}{}
	}
	for _, field := range newSchema.Required {
		if _, already := oldRequired[field]; !already {
			problems = append(problems, path+"."+field+": newly required")
		}
	}
	for field, oldProp := range oldSchema.Properties {
		child := path + "." + field
		newProp, ok := newSchema.Properties[field]
		if !ok {
			problems = append(problems, child+": field removed")
			continue
		}
		problems = append(problems, checkSchema(child, &oldProp, &newProp)...)
	}
	problems = append(problems, checkItems(path+"[]", oldSchema.Items, newSchema.Items)...)
	problems = append(problems, checkAdditional(path+".additionalProperties", oldSchema.AdditionalProperties, newSchema.AdditionalProperties)...)
	return problems
}

func checkItems(path string, oldItems, newItems *apiextensionsv1.JSONSchemaPropsOrArray) []string {
	oldSchemas := itemSchemas(oldItems)
	if len(oldSchemas) == 0 {
		return nil
	}
	newSchemas := itemSchemas(newItems)
	if len(newSchemas) == 0 {
		return []string{path + ": item schema removed"}
	}
	var problems []string
	limit := len(oldSchemas)
	if len(newSchemas) < limit {
		limit = len(newSchemas)
		problems = append(problems, fmt.Sprintf("%s: item schema count changed from %d to %d", path, len(oldSchemas), len(newSchemas)))
	}
	for i := 0; i < limit; i++ {
		problems = append(problems, checkSchema(path, oldSchemas[i], newSchemas[i])...)
	}
	return problems
}

func itemSchemas(items *apiextensionsv1.JSONSchemaPropsOrArray) []*apiextensionsv1.JSONSchemaProps {
	if items == nil {
		return nil
	}
	if items.Schema != nil {
		return []*apiextensionsv1.JSONSchemaProps{items.Schema}
	}
	out := make([]*apiextensionsv1.JSONSchemaProps, len(items.JSONSchemas))
	for i := range items.JSONSchemas {
		out[i] = &items.JSONSchemas[i]
	}
	return out
}

func checkAdditional(path string, oldProps, newProps *apiextensionsv1.JSONSchemaPropsOrBool) []string {
	oldSchema := additionalSchema(oldProps)
	if oldSchema == nil {
		return nil
	}
	newSchema := additionalSchema(newProps)
	if newSchema == nil {
		return []string{path + ": schema removed"}
	}
	return checkSchema(path, oldSchema, newSchema)
}

func additionalSchema(props *apiextensionsv1.JSONSchemaPropsOrBool) *apiextensionsv1.JSONSchemaProps {
	if props == nil {
		return nil
	}
	return props.Schema
}
