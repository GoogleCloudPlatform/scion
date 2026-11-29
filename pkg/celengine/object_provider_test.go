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

package celengine_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
)

type testObjectVal struct {
	typeName string
	fields   map[string]any
}

func (o *testObjectVal) ObjectTypeName() string { return o.typeName }
func (o *testObjectVal) ObjectField(name string) (any, bool) {
	v, ok := o.fields[name]
	return v, ok
}
func (o *testObjectVal) ObjectFields() map[string]any {
	out := make(map[string]any, len(o.fields))
	maps.Copy(out, o.fields)
	return out
}

func newTestObjectEngine(t *testing.T) *celengine.Engine {
	t.Helper()
	env := celengine.Environment{
		Name:    "test_typed_objects",
		Version: 1,
		Types: []celengine.ObjectTypeDecl{
			{
				Name: "policy_a2a.Nested",
				Fields: map[string]celengine.Type{
					"id": celengine.String(),
				},
			},
			{
				Name: "policy_a2a.Sample",
				Fields: map[string]celengine.Type{
					"str":    celengine.String(),
					"num":    celengine.Int(),
					"flag":   celengine.Bool(),
					"tags":   celengine.List(celengine.String()),
					"labels": celengine.Map(celengine.String(), celengine.String()),
					"nested": celengine.Object("policy_a2a.Nested"),
				},
			},
		},
		Variables: []celengine.Variable{
			{Name: "obj", Type: celengine.Object("policy_a2a.Sample")},
			{Name: "other", Type: celengine.Object("policy_a2a.Sample")},
			{Name: "bag", Type: celengine.Map(celengine.String(), celengine.Dyn())},
		},
		Extensions: []celengine.Extension{celengine.ExtensionStrings},
		Macros:     celengine.MacrosStandard,
	}
	eng, err := celengine.New(env, celengine.DefaultLimits(), celengine.DefaultCacheConfig())
	require.NoError(t, err)
	return eng
}

func TestObjectProvider_CompileAndEval(t *testing.T) {
	eng := newTestObjectEngine(t)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	nested := &testObjectVal{
		typeName: "policy_a2a.Nested",
		fields:   map[string]any{"id": "n-1"},
	}
	sample := &testObjectVal{
		typeName: "policy_a2a.Sample",
		fields: map[string]any{
			"str":    "hello",
			"num":    int64(42),
			"flag":   true,
			"tags":   []string{"a", "b"},
			"labels": map[string]string{"role": "dev"},
			"nested": nested,
		},
	}
	sameSample := &testObjectVal{
		typeName: "policy_a2a.Sample",
		fields: map[string]any{
			"str":    "hello",
			"num":    int64(42),
			"flag":   true,
			"tags":   []string{"a", "b"},
			"labels": map[string]string{"role": "dev"},
			"nested": &testObjectVal{typeName: "policy_a2a.Nested", fields: map[string]any{"id": "n-1"}},
		},
	}

	expr := `obj.str == "hello" && obj.num == 42 && obj.flag && "a" in obj.tags && obj.labels["role"] == "dev" && obj.nested.id == "n-1" && obj == other && bag.actor.nested.id == "n-1"`
	prog, err := eng.Compile(expr, boolKind)
	require.NoError(t, err)

	res, _, err := prog.Eval(context.Background(), map[string]any{
		"obj":   sample,
		"other": sameSample,
		"bag":   map[string]any{"actor": sample},
	})
	require.NoError(t, err)
	b, err := res.Bool()
	require.NoError(t, err)
	assert.True(t, b)
}

// TestObject_AbsentIsError_NeverZero pins R3 design §3.3 (G3 / constraint 5):
// reading a declared-but-absent field on a declared object is ALWAYS a
// missing_input error, NEVER a zero value ("", 0, false, [], empty object).
func TestObject_AbsentIsError_NeverZero(t *testing.T) {
	eng := newTestObjectEngine(t)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	emptyObj := &testObjectVal{
		typeName: "policy_a2a.Sample",
		fields:   map[string]any{},
	}

	cases := []struct {
		name string
		expr string
	}{
		{name: "absent string vs empty string", expr: `obj.str == ""`},
		{name: "absent int vs zero", expr: `obj.num == 0`},
		{name: "absent bool vs false", expr: `obj.flag == false`},
		{name: "absent list size", expr: `size(obj.tags) == 0`},
		{name: "absent map key", expr: `obj.labels["role"] == ""`},
		{name: "absent nested object field", expr: `obj.nested.id == ""`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prog, err := eng.Compile(tc.expr, boolKind)
			require.NoError(t, err)

			res, _, err := prog.Eval(context.Background(), map[string]any{"obj": emptyObj})
			require.Error(t, err, "reading absent field must fail, never return a zero value")
			assert.Nil(t, res)

			var evalErr *celengine.EvalError
			require.ErrorAs(t, err, &evalErr)
			assert.Equal(t, celengine.ReasonMissingInput, evalErr.Reason)
		})
	}
}

func TestObject_HasFalseWhenAbsent(t *testing.T) {
	eng := newTestObjectEngine(t)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	partial := &testObjectVal{
		typeName: "policy_a2a.Sample",
		fields:   map[string]any{"str": "present"},
	}
	withEmptyNested := &testObjectVal{
		typeName: "policy_a2a.Sample",
		fields: map[string]any{
			"str":    "present",
			"nested": &testObjectVal{typeName: "policy_a2a.Nested", fields: map[string]any{}},
		},
	}

	cases := []struct {
		name string
		obj  *testObjectVal
		expr string
		want bool
	}{
		{name: "present field", obj: partial, expr: `has(obj.str)`, want: true},
		{name: "absent int", obj: partial, expr: `has(obj.num)`, want: false},
		{name: "absent bool", obj: partial, expr: `has(obj.flag)`, want: false},
		{name: "absent nested", obj: partial, expr: `has(obj.nested)`, want: false},
		{name: "guarded absent nested child", obj: partial, expr: `has(obj.nested) && has(obj.nested.id)`, want: false},
		{name: "present nested with absent child", obj: withEmptyNested, expr: `has(obj.nested) && !has(obj.nested.id)`, want: true},
		{name: "guarded absent read", obj: partial, expr: `has(obj.nested) && obj.nested.id == "x"`, want: false},
		{name: "guarded present read", obj: partial, expr: `has(obj.str) && obj.str == "present"`, want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prog, err := eng.Compile(tc.expr, boolKind)
			require.NoError(t, err)

			res, _, err := prog.Eval(context.Background(), map[string]any{"obj": tc.obj})
			require.NoError(t, err)
			b, err := res.Bool()
			require.NoError(t, err)
			assert.Equal(t, tc.want, b)
		})
	}
}

func TestObjectProvider_UndeclaredFieldIsCompileError(t *testing.T) {
	eng := newTestObjectEngine(t)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	_, err := eng.Compile(`obj.nonexistent == "x"`, boolKind)
	require.Error(t, err)

	var ce *celengine.CompileError
	require.True(t, errors.As(err, &ce))
	assert.Equal(t, celengine.CategoryType, ce.Category)
	assert.GreaterOrEqual(t, ce.Line, 1)
	assert.GreaterOrEqual(t, ce.Column, 1)
	assert.Contains(t, ce.Message, "undefined field 'nonexistent'")
	assert.Equal(t, "obj.nonexistent", ce.Path)

	// Nested undeclared field records full dotted path.
	_, err = eng.Compile(`obj.nested.secret == "x"`, boolKind)
	require.Error(t, err)
	require.True(t, errors.As(err, &ce))
	assert.Equal(t, celengine.CategoryType, ce.Category)
	assert.Contains(t, ce.Message, "undefined field 'secret'")
	assert.Equal(t, "obj.nested.secret", ce.Path)
}

func TestCompile_NoObjectConstruction(t *testing.T) {
	eng := newTestObjectEngine(t)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	cases := []struct {
		name string
		expr string
	}{
		{name: "constant literal", expr: `policy_a2a.Nested{id: "a"}.id == "a"`},
		{name: "dynamic field literal", expr: `policy_a2a.Nested{id: obj.str}.id == "a"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := eng.Compile(tc.expr, boolKind)
			require.Error(t, err)
			var ce *celengine.CompileError
			require.True(t, errors.As(err, &ce))
			assert.Equal(t, celengine.CategoryType, ce.Category)
			assert.Contains(t, ce.Message, "cannot be constructed")
		})
	}
}

func TestObjectProvider_Validation(t *testing.T) {
	cases := []struct {
		name string
		env  celengine.Environment
	}{
		{
			name: "empty type name",
			env: celengine.Environment{
				Name:  "bad",
				Types: []celengine.ObjectTypeDecl{{Name: "", Fields: map[string]celengine.Type{"a": celengine.String()}}},
			},
		},
		{
			name: "duplicate type name",
			env: celengine.Environment{
				Name: "bad",
				Types: []celengine.ObjectTypeDecl{
					{Name: "policy_a2a.A", Fields: map[string]celengine.Type{"a": celengine.String()}},
					{Name: "policy_a2a.A", Fields: map[string]celengine.Type{"b": celengine.String()}},
				},
			},
		},
		{
			name: "empty field name",
			env: celengine.Environment{
				Name:  "bad",
				Types: []celengine.ObjectTypeDecl{{Name: "policy_a2a.A", Fields: map[string]celengine.Type{"": celengine.String()}}},
			},
		},
		{
			name: "field references undeclared object type",
			env: celengine.Environment{
				Name: "bad",
				Types: []celengine.ObjectTypeDecl{
					{Name: "policy_a2a.A", Fields: map[string]celengine.Type{"sub": celengine.Object("policy_a2a.Missing")}},
				},
			},
		},
		{
			name: "variable references undeclared object type",
			env: celengine.Environment{
				Name:      "bad",
				Variables: []celengine.Variable{{Name: "x", Type: celengine.Object("policy_a2a.Missing")}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := celengine.New(tc.env, celengine.DefaultLimits(), celengine.DefaultCacheConfig())
			require.Error(t, err)
		})
	}
}

func TestLegacyEnvsUnchanged(t *testing.T) {
	env := celengine.Environment{
		Name:    "legacy_map_env",
		Version: 1,
		Variables: []celengine.Variable{
			{Name: "message", Type: celengine.Map(celengine.String(), celengine.Dyn())},
		},
		Macros: celengine.MacrosStandard,
	}
	eng, err := celengine.New(env, celengine.DefaultLimits(), celengine.DefaultCacheConfig())
	require.NoError(t, err)
	assert.Empty(t, eng.Environment().Types)

	prog, err := eng.Compile(`"body" in message && message["body"] == "hi"`, celengine.Kind{Name: "filter", Result: celengine.Bool()})
	require.NoError(t, err)

	res, _, err := prog.Eval(context.Background(), map[string]any{
		"message": map[string]any{"body": "hi"},
	})
	require.NoError(t, err)
	b, err := res.Bool()
	require.NoError(t, err)
	assert.True(t, b)
}

// TestObject_NilRawFieldIsAbsent pins R1 defence-in-depth at the celengine
// boundary: even if an ObjectValue implementation returns (nil, true) or a
// typed-nil pointer for a declared field, IsSet returns false and Get returns
// ReasonMissingInput — never null.
func TestObject_NilRawFieldIsAbsent(t *testing.T) {
	eng := newTestObjectEngine(t)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	objWithNils := &testObjectVal{
		typeName: "policy_a2a.Sample",
		fields: map[string]any{
			"str":    nil,
			"nested": (*testObjectVal)(nil),
		},
	}
	act := map[string]any{"obj": objWithNils}

	for _, expr := range []string{`has(obj.str)`, `has(obj.nested)`} {
		prog, err := eng.Compile(expr, boolKind)
		require.NoError(t, err, expr)
		res, _, err := prog.Eval(context.Background(), act)
		require.NoError(t, err, expr)
		b, err := res.Bool()
		require.NoError(t, err)
		assert.False(t, b, "nil raw field must report has()==false for %s", expr)
	}

	for _, expr := range []string{
		`obj.str == ""`,
		`string(obj.str) == "null"`,
		`obj.nested.id == ""`,
		`has(obj.nested.id)`,
	} {
		prog, err := eng.Compile(expr, boolKind)
		require.NoError(t, err, expr)
		res, _, err := prog.Eval(context.Background(), act)
		require.Error(t, err, "nil raw field must fail with missing_input for %s", expr)
		assert.Nil(t, res)
		var evalErr *celengine.EvalError
		require.ErrorAs(t, err, &evalErr)
		assert.Equal(t, celengine.ReasonMissingInput, evalErr.Reason, expr)
	}
}

// TestObject_BoundsWalkChargedOnEqualityAndIn pins O1 (defeats M7): equality
// and `in` over declared objects charge the full nested container walk against
// the cost tracker and hit ReasonCostLimit on large nested maps.
func TestObject_BoundsWalkChargedOnEqualityAndIn(t *testing.T) {
	eng := newTestObjectEngine(t)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	makeLabels := func(n int, valPad string) map[string]string {
		m := make(map[string]string, n)
		for i := range n {
			m[fmt.Sprintf("key_%05d", i)] = fmt.Sprintf("val_%05d_%s", i, valPad)
		}
		return m
	}

	// 1. Medium map: object equality/`in` must cost at least as much as bare map equality.
	medLabelsA := makeLabels(200, "pad")
	medLabelsB := makeLabels(200, "pad")
	medA := &testObjectVal{typeName: "policy_a2a.Sample", fields: map[string]any{"str": "x", "labels": medLabelsA}}
	medB := &testObjectVal{typeName: "policy_a2a.Sample", fields: map[string]any{"str": "x", "labels": medLabelsB}}

	mapEqProg, err := eng.Compile(`obj.labels == other.labels`, boolKind)
	require.NoError(t, err)
	_, mapStats, err := mapEqProg.Eval(context.Background(), map[string]any{"obj": medA, "other": medB})
	require.NoError(t, err)

	objEqProg, err := eng.Compile(`obj == other`, boolKind)
	require.NoError(t, err)
	_, objEqStats, err := objEqProg.Eval(context.Background(), map[string]any{"obj": medA, "other": medB})
	require.NoError(t, err)
	assert.GreaterOrEqual(t, objEqStats.Cost, mapStats.Cost, "object equality must charge at least as much as bare map equality")

	objInProg, err := eng.Compile(`obj in [other]`, boolKind)
	require.NoError(t, err)
	_, objInStats, err := objInProg.Eval(context.Background(), map[string]any{"obj": medA, "other": medB})
	require.NoError(t, err)
	assert.GreaterOrEqual(t, objInStats.Cost, mapStats.Cost, "object `in` must charge at least as much as bare map equality")

	// 2. Large map: object equality and `in` must hit ReasonCostLimit under DefaultLimits.
	valPad := string(make([]byte, 128))
	bigLabelsA := makeLabels(10_000, valPad)
	bigLabelsB := makeLabels(10_000, valPad)
	bigA := &testObjectVal{typeName: "policy_a2a.Sample", fields: map[string]any{"str": "x", "labels": bigLabelsA}}
	bigB := &testObjectVal{typeName: "policy_a2a.Sample", fields: map[string]any{"str": "x", "labels": bigLabelsB}}

	for _, tc := range []struct {
		name string
		prog celengine.Program
	}{
		{name: "equality", prog: objEqProg},
		{name: "in_list", prog: objInProg},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, _, err := tc.prog.Eval(context.Background(), map[string]any{"obj": bigA, "other": bigB})
			require.Error(t, err)
			assert.Nil(t, res)
			var evalErr *celengine.EvalError
			require.ErrorAs(t, err, &evalErr)
			assert.Equal(t, celengine.ReasonCostLimit, evalErr.Reason)
		})
	}
}

// TestObject_NestedInListAndMapActivations pins O2 (defeats M11): declared
// objects nested inside []any and map[string]any activations adapt through
// objectTypeAdapter so list equality, map equality, and field access work.
func TestObject_NestedInListAndMapActivations(t *testing.T) {
	env := celengine.Environment{
		Name:    "test_nested_containers",
		Version: 1,
		Types: []celengine.ObjectTypeDecl{
			{
				Name: "policy_a2a.Sample",
				Fields: map[string]celengine.Type{
					"str": celengine.String(),
					"num": celengine.Int(),
				},
			},
		},
		Variables: []celengine.Variable{
			{Name: "sender", Type: celengine.Object("policy_a2a.Sample")},
			{Name: "recipient", Type: celengine.Object("policy_a2a.Sample")},
			{Name: "ends", Type: celengine.List(celengine.Object("policy_a2a.Sample"))},
			{Name: "bag", Type: celengine.Map(celengine.String(), celengine.Dyn())},
		},
		Macros: celengine.MacrosStandard,
	}
	eng, err := celengine.New(env, celengine.DefaultLimits(), celengine.DefaultCacheConfig())
	require.NoError(t, err)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	sender := &testObjectVal{typeName: "policy_a2a.Sample", fields: map[string]any{"str": "alice"}}
	recipient := &testObjectVal{typeName: "policy_a2a.Sample", fields: map[string]any{"str": "bob"}}
	act := map[string]any{
		"sender":    sender,
		"recipient": recipient,
		"ends":      []any{sender, recipient},
		"bag":       map[string]any{"s": sender, "r": recipient},
	}

	cases := []struct {
		expr string
		want bool
	}{
		{expr: `ends == [recipient, sender]`, want: false},
		{expr: `ends == [sender, recipient]`, want: true},
		{expr: `ends[0].str == "alice" && ends[1].str == "bob"`, want: true},
		{expr: `bag["s"] == sender && bag["s"] != recipient`, want: true},
		{expr: `bag["s"].str == "alice" && !has(bag["s"].num)`, want: true},
	}
	for _, tc := range cases {
		prog, err := eng.Compile(tc.expr, boolKind)
		require.NoError(t, err, tc.expr)
		res, _, err := prog.Eval(context.Background(), act)
		require.NoError(t, err, tc.expr)
		b, err := res.Bool()
		require.NoError(t, err)
		assert.Equal(t, tc.want, b, tc.expr)
	}

	// Absent field on an object inside map[string]any still yields missing_input.
	prog, err := eng.Compile(`bag["s"].num == 0`, boolKind)
	require.NoError(t, err)
	_, _, err = prog.Eval(context.Background(), act)
	var evalErr *celengine.EvalError
	require.ErrorAs(t, err, &evalErr)
	assert.Equal(t, celengine.ReasonMissingInput, evalErr.Reason)
}

// TestObject_UndeclaredFieldsIgnoredByEqualAndBounds pins O6: undeclared fields
// carried by an ObjectValue must not affect equality or the bounds walk.
func TestObject_UndeclaredFieldsIgnoredByEqualAndBounds(t *testing.T) {
	eng := newTestObjectEngine(t)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	hugeUndeclared := make(map[string]string, 20_000)
	for i := range 20_000 {
		hugeUndeclared[fmt.Sprintf("u_%05d", i)] = "hidden"
	}

	clean := &testObjectVal{
		typeName: "policy_a2a.Sample",
		fields:   map[string]any{"str": "same"},
	}
	withUndeclared := &testObjectVal{
		typeName: "policy_a2a.Sample",
		fields: map[string]any{
			"str":             "same",
			"secret":          "invisible-value",
			"huge_undeclared": hugeUndeclared,
		},
	}

	prog, err := eng.Compile(`obj == other`, boolKind)
	require.NoError(t, err)
	res, _, err := prog.Eval(context.Background(), map[string]any{
		"obj":   clean,
		"other": withUndeclared,
	})
	require.NoError(t, err, "undeclared fields must not trigger cost_limit or affect equality")
	b, err := res.Bool()
	require.NoError(t, err)
	assert.True(t, b, "objects with identical declared fields must compare equal despite undeclared fields")
}

// TestCompileError_PathOnlyForFieldAndIdentIssues pins N1: CompileError.Path
// is populated only for undefined-field and undeclared-reference issues, not
// for unrelated type/overload errors located on an identifier.
func TestCompileError_PathOnlyForFieldAndIdentIssues(t *testing.T) {
	eng := newTestObjectEngine(t)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	_, err := eng.Compile(`"%s".format([obj]) == ""`, boolKind)
	require.Error(t, err)
	var ce *celengine.CompileError
	require.ErrorAs(t, err, &ce)
	assert.Empty(t, ce.Path, "non-field/non-ident error must not populate CompileError.Path")
}

// TestObjectProvider_CacheKeyInvariance pins R3 design §3.2 & §6:
// environment identity for the compile cache stays (Name, Version); CacheScope
// is untouched. Compiling under the same (Name, Version) hits the cache and
// bumping Version produces a distinct engine identity.
func TestObjectProvider_CacheKeyInvariance(t *testing.T) {
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}
	engV1 := newTestObjectEngine(t)

	scope := celengine.CacheScope{Consumer: "test", ProjectID: "proj-1", ID: "rule-1", Revision: 1}
	_, err := engV1.Cached(context.Background(), scope, `obj.str == "a"`, boolKind)
	require.NoError(t, err)
	statsAfterFirst := engV1.CacheStats()
	assert.Equal(t, uint64(1), statsAfterFirst.Misses)
	assert.Equal(t, uint64(0), statsAfterFirst.Hits)

	_, err = engV1.Cached(context.Background(), scope, `obj.str == "a"`, boolKind)
	require.NoError(t, err)
	statsAfterSecond := engV1.CacheStats()
	assert.Equal(t, uint64(1), statsAfterSecond.Hits)

	// Bumping Version on an otherwise identical environment changes Environment().Version.
	envV2 := engV1.Environment()
	envV2.Version = 2
	engV2, err := celengine.New(envV2, celengine.DefaultLimits(), celengine.DefaultCacheConfig())
	require.NoError(t, err)
	assert.Equal(t, 1, engV1.Environment().Version)
	assert.Equal(t, 2, engV2.Environment().Version)
}
