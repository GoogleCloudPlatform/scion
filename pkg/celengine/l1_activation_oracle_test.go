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
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type oracleObjectVal struct {
	typeName string
	fields   map[string]any
}

func (o *oracleObjectVal) ObjectTypeName() string { return o.typeName }
func (o *oracleObjectVal) ObjectField(name string) (any, bool) {
	v, ok := o.fields[name]
	return v, ok
}
func (o *oracleObjectVal) ObjectFields() map[string]any { return o.fields }

// TestProgramEval_L1_RefusesNonObjectRootActivation is the R4-1 oracle test
// for ptone/scion#10022 L1 / r4-typed-trigger-env-design.v1.md §3.3:
// binding a raw map[string]any (or an ObjectValue of the wrong declared type,
// or a nil ObjectValue) to a root variable declared as an Object type MUST be
// refused by Program.Eval with EvalError{Reason: "invalid_activation"} before
// CEL evaluation runs so dyn(event).recipient can never read raw map keys.
func TestProgramEval_L1_RefusesNonObjectRootActivation(t *testing.T) {
	env := celengine.Environment{
		Name:    "l1_oracle",
		Version: 1,
		Types: []celengine.ObjectTypeDecl{
			{
				Name: "l1_oracle.Event",
				Fields: map[string]celengine.Type{
					"id":   celengine.String(),
					"type": celengine.String(),
				},
			},
		},
		Variables: []celengine.Variable{
			{Name: "event", Type: celengine.Object("l1_oracle.Event")},
		},
		Macros: celengine.MacrosStandard,
	}

	eng, err := celengine.New(env, celengine.DefaultLimits(), celengine.DefaultCacheConfig())
	require.NoError(t, err)

	progDyn, err := eng.Compile(`dyn(event).recipient == "secret"`, celengine.Kind{Name: "filter", Result: celengine.Bool()})
	require.NoError(t, err)

	progHas, err := eng.Compile(`has(event.id)`, celengine.Kind{Name: "filter", Result: celengine.Bool()})
	require.NoError(t, err)

	badActivations := []struct {
		name string
		act  map[string]any
	}{
		{
			name: "raw_map_root",
			act: map[string]any{
				"event": map[string]any{
					"id":        "ev-1",
					"recipient": "secret",
				},
			},
		},
		{
			name: "wrong_object_type_name",
			act: map[string]any{
				"event": &oracleObjectVal{
					typeName: "other.Event",
					fields:   map[string]any{"id": "ev-1"},
				},
			},
		},
		{
			name: "typed_nil_object_value",
			act: map[string]any{
				"event": (*oracleObjectVal)(nil),
			},
		},
		{
			name: "untyped_nil_root",
			act: map[string]any{
				"event": nil,
			},
		},
	}

	for _, tc := range badActivations {
		t.Run(tc.name, func(t *testing.T) {
			for _, p := range []struct {
				label string
				prog  celengine.Program
			}{
				{"dyn_erasure", progDyn},
				{"has_field", progHas},
			} {
				res, _, evalErr := p.prog.Eval(context.Background(), tc.act)
				require.Error(t, evalErr, "%s/%s must refuse invalid root activation", tc.name, p.label)
				assert.Nil(t, res)
				var ee *celengine.EvalError
				require.True(t, errors.As(evalErr, &ee), "expected *celengine.EvalError, got %T: %v", evalErr, evalErr)
				assert.Equal(t, "invalid_activation", ee.Reason)
			}
		})
	}
}

// TestMeasureContainerCost_NestedObject_I1 pins ptone/scion#10022 I1:
// equality over nested declared objects charges container-walk cost proportional
// to object field count and string byte sizes (parity with checkContainerWalkBound).
func TestMeasureContainerCost_NestedObject_I1(t *testing.T) {
	env := celengine.Environment{
		Name:    "i1_cost",
		Version: 1,
		Types: []celengine.ObjectTypeDecl{
			{
				Name: "i1_cost.Inner",
				Fields: map[string]celengine.Type{
					"body": celengine.String(),
				},
			},
			{
				Name: "i1_cost.Message",
				Fields: map[string]celengine.Type{
					"id":    celengine.String(),
					"inner": celengine.Object("i1_cost.Inner"),
				},
			},
		},
		Variables: []celengine.Variable{
			{Name: "a", Type: celengine.Object("i1_cost.Message")},
			{Name: "b", Type: celengine.Object("i1_cost.Message")},
		},
		Macros: celengine.MacrosStandard,
	}

	eng, err := celengine.New(env, celengine.DefaultLimits(), celengine.DefaultCacheConfig())
	require.NoError(t, err)

	prog, err := eng.Compile(`a == b`, celengine.Kind{Name: "filter", Result: celengine.Bool()})
	require.NoError(t, err)

	smallA := &oracleObjectVal{
		typeName: "i1_cost.Message",
		fields: map[string]any{
			"id": "m1",
			"inner": &oracleObjectVal{
				typeName: "i1_cost.Inner",
				fields:   map[string]any{"body": "hi"},
			},
		},
	}
	smallB := &oracleObjectVal{
		typeName: "i1_cost.Message",
		fields: map[string]any{
			"id": "m2",
			"inner": &oracleObjectVal{
				typeName: "i1_cost.Inner",
				fields:   map[string]any{"body": "hi"},
			},
		},
	}
	bigBody := make([]byte, 4096)
	for i := range bigBody {
		bigBody[i] = 'x'
	}
	largeA := &oracleObjectVal{
		typeName: "i1_cost.Message",
		fields: map[string]any{
			"id": "m1",
			"inner": &oracleObjectVal{
				typeName: "i1_cost.Inner",
				fields:   map[string]any{"body": string(bigBody)},
			},
		},
	}
	largeB := &oracleObjectVal{
		typeName: "i1_cost.Message",
		fields: map[string]any{
			"id": "m2",
			"inner": &oracleObjectVal{
				typeName: "i1_cost.Inner",
				fields:   map[string]any{"body": string(bigBody)},
			},
		},
	}

	// Because id differs ("m1" != "m2"), celObjectVal.Equal short-circuits before
	// comparing inner.body; the measured cost delta (>= 800 for 2x 4096-byte body)
	// comes exclusively from measureContainerCost's *celObjectVal arm (kills mutant M2).
	_, statsSmall, err := prog.Eval(context.Background(), map[string]any{"a": smallA, "b": smallB})
	require.NoError(t, err)
	_, statsLarge, err := prog.Eval(context.Background(), map[string]any{"a": largeA, "b": largeB})
	require.NoError(t, err)
	require.Greater(t, statsLarge.Cost, statsSmall.Cost, "I1: larger nested Message object equality must incur higher measured cost")
	assert.GreaterOrEqual(t, statsLarge.Cost-statsSmall.Cost, uint64(800), "I1: measureContainerCost *celObjectVal arm must charge byte-scan cost for nested 4096-byte body across both operands")
}
