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

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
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

// TestObjectProvider_NewValueRefusedAtEvalLayer pins M10 / O3: the eval-time
// NewValue refusal layer in objectTypeProvider must reject declared-object
// construction on its own, even when the compile-time
// rejectDeclaredObjectConstruction pass is bypassed.
func TestObjectProvider_NewValueRefusedAtEvalLayer(t *testing.T) {
	prov, adap, _, err := newObjectTypeRegistry([]ObjectTypeDecl{
		{
			Name: "policy_a2a.Sample",
			Fields: map[string]Type{
				"str": String(),
			},
		},
	})
	require.NoError(t, err)

	// 1. Direct provider NewValue call refuses declared object types.
	directVal := prov.NewValue("policy_a2a.Sample", map[string]ref.Val{
		"str": types.String("forged"),
	})
	require.True(t, types.IsError(directVal), "NewValue must return an error ref.Val for declared object types, got %T (%v)", directVal, directVal)
	assert.Contains(t, directVal.Value().(error).Error(), "cannot be constructed")

	// 2. End-to-end CEL eval bypassing celengine's compile-time
	// rejectDeclaredObjectConstruction pass still fails at eval via NewValue.
	rawEnv, err := cel.NewEnv(
		cel.CustomTypeProvider(prov),
		cel.CustomTypeAdapter(adap),
		cel.Variable("obj", cel.ObjectType("policy_a2a.Sample")),
	)
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		expr string
	}{
		{name: "dynamic field literal", expr: `policy_a2a.Sample{str: obj.str}.str == "hello"`},
		{name: "constant literal", expr: `policy_a2a.Sample{str: "forged"}.str == "forged"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ast, iss := rawEnv.Compile(tc.expr)
			require.NoError(t, iss.Err(), "raw cel.Env (without compile-time guard) should compile %s", tc.expr)
			prg, err := rawEnv.Program(ast)
			require.NoError(t, err)

			obj := &internalTestObj{
				typeName: "policy_a2a.Sample",
				fields:   map[string]any{"str": "hello"},
			}
			out, _, evalErr := prg.Eval(map[string]any{"obj": obj})
			require.Error(t, evalErr, "eval-time NewValue must refuse declared object construction for %s (got %v)", tc.expr, out)
			assert.Contains(t, evalErr.Error(), "cannot be constructed")
		})
	}
}

// TestObjectVal_EvalLayerRejectsUndeclaredFields pins M12 / O3: the eval-time
// declared-field check on celObjectVal.Get and IsSet rejects undeclared fields
// on its own, even when the underlying ObjectValue carries them.
func TestObjectVal_EvalLayerRejectsUndeclaredFields(t *testing.T) {
	_, adap, _, err := newObjectTypeRegistry([]ObjectTypeDecl{
		{
			Name: "policy_out.Event",
			Fields: map[string]Type{
				"type": String(),
			},
		},
	})
	require.NoError(t, err)

	obj := &internalTestObj{
		typeName: "policy_out.Event",
		fields: map[string]any{
			"type":    "trigger.fired",
			"subject": "secret-undeclared",
		},
	}
	celVal, ok := adap.NativeToValue(obj).(*celObjectVal)
	require.True(t, ok)

	// Declared present field succeeds.
	assert.Equal(t, types.True, celVal.IsSet(types.String("type")))
	assert.Equal(t, types.String("trigger.fired"), celVal.Get(types.String("type")))

	// Undeclared field present on the backing ObjectValue must be refused by
	// both IsSet and Get at the eval layer.
	assert.Equal(t, types.False, celVal.IsSet(types.String("subject")))
	got := celVal.Get(types.String("subject"))
	require.True(t, types.IsError(got), "Get on undeclared field must return an error, got %v", got)
	assert.Contains(t, got.Value().(error).Error(), "no such field")
}

// TestObject_NilVsEmptyMapAndSliceAbsence pins RN2 at the celengine eval
// boundary: nil maps and nil slices are treated as absent, while empty non-nil
// maps and slices are present (has() == true, size() == 0).
func TestObject_NilVsEmptyMapAndSliceAbsence(t *testing.T) {
	_, adap, _, err := newObjectTypeRegistry([]ObjectTypeDecl{
		{
			Name: "policy_a2a.Containers",
			Fields: map[string]Type{
				"nil_map":     Map(String(), String()),
				"empty_map":   Map(String(), String()),
				"nil_slice":   List(String()),
				"empty_slice": List(String()),
			},
		},
	})
	require.NoError(t, err)

	obj := &internalTestObj{
		typeName: "policy_a2a.Containers",
		fields: map[string]any{
			"nil_map":     map[string]string(nil),
			"empty_map":   map[string]string{},
			"nil_slice":   []string(nil),
			"empty_slice": []string{},
		},
	}
	celVal, ok := adap.NativeToValue(obj).(*celObjectVal)
	require.True(t, ok)

	// Nil map and nil slice are absent.
	assert.Equal(t, types.False, celVal.IsSet(types.String("nil_map")))
	assert.True(t, types.IsError(celVal.Get(types.String("nil_map"))))
	assert.Equal(t, types.False, celVal.IsSet(types.String("nil_slice")))
	assert.True(t, types.IsError(celVal.Get(types.String("nil_slice"))))

	// Empty non-nil map and slice are present.
	assert.Equal(t, types.True, celVal.IsSet(types.String("empty_map")))
	assert.False(t, types.IsError(celVal.Get(types.String("empty_map"))))
	assert.Equal(t, types.True, celVal.IsSet(types.String("empty_slice")))
	assert.False(t, types.IsError(celVal.Get(types.String("empty_slice"))))

	// visibleFields omits nil map/slice and retains empty non-nil map/slice.
	vis := celVal.Value().(map[string]any)
	assert.NotContains(t, vis, "nil_map")
	assert.NotContains(t, vis, "nil_slice")
	assert.Contains(t, vis, "empty_map")
	assert.Contains(t, vis, "empty_slice")
}

// TestObject_UndeclaredTypeFailsClosedInternal pins O2 (security): in an env
// with Types, an ObjectValue whose type name is NOT declared in that env must
// fail closed across Get, IsSet, Equal, Value, and ConvertToNative.
func TestObject_UndeclaredTypeFailsClosedInternal(t *testing.T) {
	_, adap, _, err := newObjectTypeRegistry([]ObjectTypeDecl{
		{
			Name:   "policy_out.Sample",
			Fields: map[string]Type{"str": String()},
		},
	})
	require.NoError(t, err)

	wrongScopeA := &internalTestObj{
		typeName: "policy_a2a.Sample",
		fields:   map[string]any{"str": "secret", "subject": "deploy:prod"},
	}
	wrongScopeB := &internalTestObj{
		typeName: "policy_a2a.Sample",
		fields:   map[string]any{"str": "secret", "subject": "deploy:prod"},
	}

	valA, ok := adap.NativeToValue(wrongScopeA).(*celObjectVal)
	require.True(t, ok)
	valB, ok := adap.NativeToValue(wrongScopeB).(*celObjectVal)
	require.True(t, ok)

	assert.Equal(t, types.False, valA.IsSet(types.String("str")))
	assert.Equal(t, types.False, valA.IsSet(types.String("subject")))
	assert.True(t, types.IsError(valA.Get(types.String("str"))))
	assert.True(t, types.IsError(valA.Get(types.String("subject"))))
	assert.Equal(t, types.False, valA.Equal(valB))
	assert.Empty(t, valA.Value())
	native, err := valA.ConvertToNative(reflect.TypeOf(map[string]any(nil)))
	require.NoError(t, err)
	assert.Empty(t, native)
}

// TestObjectProvider_CacheIdentityIncludesVersion pins O5: computeCacheIdentity
// actually hashes envVersion so bumping Environment.Version produces a distinct
// cache key (dropping envVersion from the hash kills this test).
func TestObjectProvider_CacheIdentityIncludesVersion(t *testing.T) {
	var fnHash [32]byte
	kind := Kind{Name: "filter", Result: Bool()}
	expr := `obj.str == "a"`

	idV1 := computeCacheIdentity("policy_out", 1, fnHash, kind, expr, 4096)
	idV1Again := computeCacheIdentity("policy_out", 1, fnHash, kind, expr, 4096)
	idV2 := computeCacheIdentity("policy_out", 2, fnHash, kind, expr, 4096)
	idOtherName := computeCacheIdentity("policy_in", 1, fnHash, kind, expr, 4096)

	assert.Equal(t, idV1, idV1Again, "identical (name, version) must produce identical cache identity")
	assert.NotEqual(t, idV1, idV2, "bumping Environment.Version must change the cache identity")
	assert.NotEqual(t, idV1, idOtherName, "different Environment.Name must change the cache identity")
}
