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
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProgram_LintDynOnDeclaredObject(t *testing.T) {
	env := celengine.Environment{
		Name:    "dyn_lint_test",
		Version: 1,
		Types: []celengine.ObjectTypeDecl{
			{
				Name: "test.Inner",
				Fields: map[string]celengine.Type{
					"kind": celengine.String(),
				},
			},
			{
				Name: "test.Outer",
				Fields: map[string]celengine.Type{
					"type":       celengine.String(),
					"inner":      celengine.Object("test.Inner"),
					"attributes": celengine.Map(celengine.String(), celengine.String()),
				},
			},
		},
		Variables: []celengine.Variable{
			{Name: "event", Type: celengine.Object("test.Outer")},
			{Name: "trigger", Type: celengine.Map(celengine.String(), celengine.Dyn())},
		},
		Macros: celengine.MacrosStandard,
	}
	eng, err := celengine.New(env, celengine.DefaultLimits(), celengine.DefaultCacheConfig())
	require.NoError(t, err)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	t.Run("advisory_on_declared_root_object", func(t *testing.T) {
		prog, err := eng.Compile(`dyn(event).type == "ok"`, boolKind)
		require.NoError(t, err, "dyn() on declared object must compile (advisory lint, never a hard error)")
		warns := prog.LintDynOnDeclaredObject()
		require.Len(t, warns, 1)
		assert.Equal(t, celengine.LintCodeDynOnDeclaredObject, warns[0].Code)
		assert.Equal(t, "test.Outer", warns[0].Type)
		assert.Equal(t, 1, warns[0].Line)
		assert.Equal(t, 4, warns[0].Column)
		assert.Contains(t, warns[0].Message, "static field checking is lost")
	})

	t.Run("advisory_on_nested_declared_object_multiline", func(t *testing.T) {
		expr := "event.type == \"ok\" &&\n  dyn(event.inner).kind == \"text\""
		prog, err := eng.Compile(expr, boolKind)
		require.NoError(t, err)
		warns := prog.LintDynOnDeclaredObject()
		require.Len(t, warns, 1)
		assert.Equal(t, celengine.LintCodeDynOnDeclaredObject, warns[0].Code)
		assert.Equal(t, "test.Inner", warns[0].Type)
		assert.Equal(t, 2, warns[0].Line)
		assert.Greater(t, warns[0].Column, 1)
	})

	t.Run("no_warning_on_non_object_dyn", func(t *testing.T) {
		for _, expr := range []string{
			`dyn(event.attributes)["k"] == "v"`,
			`dyn(trigger)["id"] == "t1"`,
			`dyn(event.type) == "ok"`,
			`dyn(1) == 1`,
			`event.type == "ok" && event.inner.kind == "text"`,
		} {
			prog, err := eng.Compile(expr, boolKind)
			require.NoError(t, err, "expr=%q", expr)
			assert.Empty(t, prog.LintDynOnDeclaredObject(), "expected no dyn_on_declared_object warning for %q", expr)
		}
	})
}
