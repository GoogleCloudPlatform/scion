// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package config

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// substrateSchemaObject loads the embedded settings-v1 schema the same way
// validateAgainstSchema does and returns the raw schema object for
// $defs.runtimeConfig.properties.substrate.
func substrateSchemaObject(t *testing.T) map[string]interface{} {
	t.Helper()

	schemaData, err := schemasFS.ReadFile(settingsSchemaFiles["1"])
	require.NoError(t, err)

	var schemaDoc map[string]interface{}
	require.NoError(t, json.Unmarshal(schemaData, &schemaDoc))

	defs, ok := schemaDoc["$defs"].(map[string]interface{})
	require.True(t, ok, "schema has no $defs")

	runtimeConfig, ok := defs["runtimeConfig"].(map[string]interface{})
	require.True(t, ok, "schema has no $defs.runtimeConfig")

	runtimeProps, ok := runtimeConfig["properties"].(map[string]interface{})
	require.True(t, ok, "$defs.runtimeConfig has no properties")

	substrateObj, ok := runtimeProps["substrate"].(map[string]interface{})
	require.True(t, ok, "$defs.runtimeConfig.properties has no substrate")
	return substrateObj
}

// assertStructMatchesSchema recursively checks that every field of structType
// has matching json/yaml/koanf tags and corresponds 1:1 with schemaObj's
// "properties" map, recursing into nested struct, pointer-to-struct, and
// slice-of-struct fields (such as egress_rules -> replace_headers -> actor_jwt).
func assertStructMatchesSchema(t *testing.T, path string, structType reflect.Type, schemaObj map[string]interface{}) {
	t.Helper()

	props, ok := schemaObj["properties"].(map[string]interface{})
	require.True(t, ok, "%s schema object has no properties", path)

	structFields := make(map[string]reflect.StructField, structType.NumField())
	for i := 0; i < structType.NumField(); i++ {
		field := structType.Field(i)
		jsonTag := field.Tag.Get("json")
		jsonName := strings.Split(jsonTag, ",")[0]
		if jsonTag == "" || jsonTag == "-" || jsonName == "" || jsonName == "-" {
			t.Errorf("%s.%s has no usable json tag (got %q); every field must "+
				"name itself explicitly, since none of this struct's fields are deliberately "+
				"excluded from JSON", structType.Name(), field.Name, jsonTag)
			continue
		}
		structFields[jsonName] = field

		if yamlName := strings.Split(field.Tag.Get("yaml"), ",")[0]; yamlName != jsonName {
			t.Errorf("%s.%s yaml tag name %q does not match json name %q",
				structType.Name(), field.Name, yamlName, jsonName)
		}
		if koanfName := strings.Split(field.Tag.Get("koanf"), ",")[0]; koanfName != jsonName {
			t.Errorf("%s.%s koanf tag name %q does not match json name %q",
				structType.Name(), field.Name, koanfName, jsonName)
		}
	}

	for name, field := range structFields {
		propRaw, exists := props[name]
		if !exists {
			t.Errorf("%s field with json tag %q has no matching property in schema %s", structType.Name(), name, path)
			continue
		}
		propSchema, ok := propRaw.(map[string]interface{})
		if !ok {
			continue
		}
		ft := field.Type
		if ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		switch ft.Kind() {
		case reflect.Struct:
			assertStructMatchesSchema(t, path+"."+name, ft, propSchema)
		case reflect.Slice:
			elem := ft.Elem()
			if elem.Kind() == reflect.Pointer {
				elem = elem.Elem()
			}
			if elem.Kind() == reflect.Struct {
				itemsSchema, ok := propSchema["items"].(map[string]interface{})
				require.True(t, ok, "schema %s.%s has no object items schema", path, name)
				assertStructMatchesSchema(t, path+"."+name+"[]", elem, itemsSchema)
			}
		}
	}
	for name := range props {
		if _, exists := structFields[name]; !exists {
			t.Errorf("schema %s has property %q with no matching %s field", path, name, structType.Name())
		}
	}
}

// TestSubstrateSchemaStructTie asserts that the substrate object in the
// embedded settings-v1 schema and V1SubstrateConfig (including nested egress
// rule/header/JWT structs) name exactly the same set of fields in both
// directions, with matching json/yaml/koanf tags.
func TestSubstrateSchemaStructTie(t *testing.T) {
	assertStructMatchesSchema(t, "substrate", reflect.TypeOf(V1SubstrateConfig{}), substrateSchemaObject(t))
}
