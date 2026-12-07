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

package hub

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// inspectWriteErrorFromErrLiterals walks parsed non-test Go files and flags any
// call to writeErrorFromErr or *.WriteErrorFromErr whose third argument
// (requestID) is a non-empty string literal. Resource names belong in
// writeStoreErr(w, err, resource), not writeErrorFromErr(w, err, requestID)
// (ptone/scion#11249, ptone/scion#11267).
func inspectWriteErrorFromErrLiterals(fset *token.FileSet, files map[string]*ast.File) []string {
	var violations []string
	for name, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 3 {
				return true
			}
			isTarget := false
			switch fn := call.Fun.(type) {
			case *ast.Ident:
				isTarget = fn.Name == "writeErrorFromErr"
			case *ast.SelectorExpr:
				isTarget = fn.Sel.Name == "WriteErrorFromErr"
			}
			if !isTarget {
				return true
			}
			lit, ok := call.Args[2].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			val, err := strconv.Unquote(lit.Value)
			if err != nil || val == "" {
				return true
			}
			pos := fset.Position(call.Pos())
			violations = append(violations, fmt.Sprintf(
				"%s:%d: writeErrorFromErr called with non-empty string literal %s as requestID; use writeStoreErr(w, err, %s) or pass a real request ID / empty string",
				name, pos.Line, lit.Value, lit.Value,
			))
			return true
		})
	}
	return violations
}

// TestWriteErrorFromErr_NoLiteralRequestID enforces that non-test pkg/hub code
// does not pass a literal resource name or label as the requestID argument to
// writeErrorFromErr / apierr.WriteErrorFromErr (ptone/scion#11267).
func TestWriteErrorFromErr_NoLiteralRequestID(t *testing.T) {
	fset := token.NewFileSet()
	// pkgmove:scan-covers guardScanSubdirs
	// scanned through readGuardScanDirs; guards writeErrorFromErr / apierr.WriteErrorFromErr call sites across pkg/hub and subpackages.
	entries, err := readGuardScanDirs(".")
	require.NoError(t, err)
	files := make(map[string]*ast.File)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", filepath.FromSlash(name)), nil, 0)
		require.NoError(t, err, "parse %s", name)
		files[name] = f
	}
	require.NotEmpty(t, files)

	violations := inspectWriteErrorFromErrLiterals(fset, files)
	for _, v := range violations {
		t.Error(v)
	}
}

func TestWriteErrorFromErr_NoLiteralRequestID_Fixture(t *testing.T) {
	src := `package hub

func bad(w any, err error, reqID string) {
	writeErrorFromErr(w, err, "Agent")
	apierr.WriteErrorFromErr(w, err, "Message policy")
	writeErrorFromErr(w, err, "")
	writeErrorFromErr(w, err, reqID)
}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "fixture.go", src, 0)
	require.NoError(t, err)

	violations := inspectWriteErrorFromErrLiterals(fset, map[string]*ast.File{"fixture.go": f})
	require.Len(t, violations, 2)
	require.Contains(t, violations[0], `"Agent"`)
	require.Contains(t, violations[1], `"Message policy"`)
}
