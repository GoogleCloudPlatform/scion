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
	"strings"
	"testing"

	"cel.dev/cel-go/common/types/ref"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type whiteboxObjectVal struct {
	typeName string
	fields   map[string]any
}

func (o *whiteboxObjectVal) ObjectTypeName() string { return o.typeName }
func (o *whiteboxObjectVal) ObjectField(name string) (any, bool) {
	v, ok := o.fields[name]
	return v, ok
}
func (o *whiteboxObjectVal) ObjectFields() map[string]any { return o.fields }

// TestMeasureContainerCost_DirectNestedObject_I1 pins R4-1 I1 (rev10048 R3):
// measureContainerCost's *celObjectVal arm must account for nested object fields
// and string byte sizes, and computeEqNeCost must charge it (kills mutant M2).
func TestMeasureContainerCost_DirectNestedObject_I1(t *testing.T) {
	env := Environment{
		Name:    "i1_direct",
		Version: 1,
		Types: []ObjectTypeDecl{
			{
				Name:   "i1_direct.Inner",
				Fields: map[string]Type{"body": String()},
			},
			{
				Name: "i1_direct.Message",
				Fields: map[string]Type{
					"id":    String(),
					"inner": Object("i1_direct.Inner"),
				},
			},
		},
		Variables: []Variable{
			{Name: "a", Type: Object("i1_direct.Message")},
		},
	}
	eng, err := New(env, DefaultLimits(), DefaultCacheConfig())
	require.NoError(t, err)
	adapter := eng.celEnv.CELTypeAdapter()

	smallObj := adapter.NativeToValue(&whiteboxObjectVal{
		typeName: "i1_direct.Message",
		fields: map[string]any{
			"id": "m1",
			"inner": &whiteboxObjectVal{
				typeName: "i1_direct.Inner",
				fields:   map[string]any{"body": "hi"},
			},
		},
	})
	largeObj := adapter.NativeToValue(&whiteboxObjectVal{
		typeName: "i1_direct.Message",
		fields: map[string]any{
			"id": "m1",
			"inner": &whiteboxObjectVal{
				typeName: "i1_direct.Inner",
				fields:   map[string]any{"body": strings.Repeat("x", 4096)},
			},
		},
	})

	remSmall := int64(DefaultMaxCollectionElements)
	costSmall := measureContainerCost(smallObj, &remSmall, 0)
	remLarge := int64(DefaultMaxCollectionElements)
	costLarge := measureContainerCost(largeObj, &remLarge, 0)

	require.Greater(t, costSmall, uint64(0), "small *celObjectVal must have positive measured cost")
	assert.GreaterOrEqual(t, costLarge-costSmall, uint64(400), "large nested *celObjectVal must charge byte-scan cost for 4096-byte body")

	eqCost := computeEqNeCost(DefaultMaxCollectionElements, []ref.Val{largeObj, largeObj})
	require.NotNil(t, eqCost)
	assert.GreaterOrEqual(t, *eqCost, uint64(800), "computeEqNeCost over two large *celObjectVal operands must charge both")
}
