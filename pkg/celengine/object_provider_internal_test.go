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

package celengine

import (
	"maps"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type internalTestObj struct {
	typeName string
	fields   map[string]any
}

func (o *internalTestObj) ObjectTypeName() string { return o.typeName }
func (o *internalTestObj) ObjectField(name string) (any, bool) {
	v, ok := o.fields[name]
	return v, ok
}
func (o *internalTestObj) ObjectFields() map[string]any {
	out := make(map[string]any, len(o.fields))
	maps.Copy(out, o.fields)
	return out
}

// TestObject_UndeclaredFieldsOmittedFromValueAndConvertToNative pins O6:
// Value() and ConvertToNative(map[string]any) expose only DECLARED, present,
// non-nil fields (recursively for nested declared objects).
func TestObject_UndeclaredFieldsOmittedFromValueAndConvertToNative(t *testing.T) {
	_, adap, _, err := newObjectTypeRegistry([]ObjectTypeDecl{
		{
			Name:   "policy_out.Nested",
			Fields: map[string]Type{"id": String()},
		},
		{
			Name: "policy_out.Sample",
			Fields: map[string]Type{
				"str":    String(),
				"nested": Object("policy_out.Nested"),
			},
		},
	})
	require.NoError(t, err)

	obj := &internalTestObj{
		typeName: "policy_out.Sample",
		fields: map[string]any{
			"str":    "visible",
			"secret": "undeclared-must-not-appear",
			"nilVal": nil,
			"nested": &internalTestObj{
				typeName: "policy_out.Nested",
				fields: map[string]any{
					"id":           "n-1",
					"nestedSecret": "undeclared-nested-must-not-appear",
				},
			},
		},
	}

	val := adap.NativeToValue(obj)
	want := map[string]any{
		"str": "visible",
		"nested": map[string]any{
			"id": "n-1",
		},
	}
	assert.Equal(t, want, val.Value())

	native, err := val.ConvertToNative(reflect.TypeOf(map[string]any(nil)))
	require.NoError(t, err)
	assert.Equal(t, want, native)
}
