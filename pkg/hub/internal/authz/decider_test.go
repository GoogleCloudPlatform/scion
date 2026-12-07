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

package authz

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewRealDeciderForTest_SucceedsInTestBinary(t *testing.T) {
	svc := NewRealDeciderForTest(nil, nil, nil)
	require.NotNil(t, svc)
	assert.False(t, svc.SeamsConfigured())
}

func TestNewRealDeciderForTest_PanicsOutsideTestBinary(t *testing.T) {
	require.PanicsWithValue(t, "authz.NewRealDeciderForTest may only be called from tests", func() {
		newRealDeciderForTest(false, nil, nil, nil)
	})

	svc := newRealDeciderForTest(true, nil, nil, nil)
	require.NotNil(t, svc)
	assert.False(t, svc.SeamsConfigured())
}

// TestNewRealDeciderForTest_GuardsWithTestingTesting verifies that
// NewRealDeciderForTest passes testing.Testing() to newRealDeciderForTest so
// the runtime panic guard cannot be silently bypassed with a constant true.
func TestNewRealDeciderForTest_GuardsWithTestingTesting(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "decider.go", nil, 0)
	require.NoError(t, err)

	var foundFunc bool
	var foundGuardCall bool
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name.Name != "NewRealDeciderForTest" {
			continue
		}
		foundFunc = true
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			ident, ok := call.Fun.(*ast.Ident)
			if !ok || ident.Name != "newRealDeciderForTest" || len(call.Args) == 0 {
				return true
			}
			argCall, ok := call.Args[0].(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := argCall.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkgIdent, ok := sel.X.(*ast.Ident)
			if ok && pkgIdent.Name == "testing" && sel.Sel.Name == "Testing" {
				foundGuardCall = true
			}
			return true
		})
	}
	require.True(t, foundFunc, "NewRealDeciderForTest declaration not found in decider.go")
	assert.True(t, foundGuardCall, "NewRealDeciderForTest must pass testing.Testing() as first argument to newRealDeciderForTest")
}
