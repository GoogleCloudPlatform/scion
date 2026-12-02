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

package trigger_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// TestBindTriggerSubjectClaim_OnlyCalledInOnCommitTx enforces the
// "bound => committed" invariant required by ReapExpiredTriggerFires's
// bound-claim reconciliation:
//  1. store.TriggerStore.BindTriggerSubjectClaim is called in non-test code
//     only from (*StoreSubjectClaims).Bind in pkg/hub/trigger/subject_claims.go.
//  2. SubjectClaims.Bind (3-arg .Bind(ctx, claim, agentID)) is called in
//     non-test code only from the onCommitTx callback in
//     pkg/hub/action_dispatch_agent.go, which executes in the same DB
//     transaction as agent creation.
func TestBindTriggerSubjectClaim_OnlyCalledInOnCommitTx(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	requireNoErr(t, err)

	var (
		storeBindSites   []string
		wrapperBindSites []string
	)

	for _, root := range []string{"pkg", "cmd"} {
		scanRoot := filepath.Join(repoRoot, root)
		err := filepath.WalkDir(scanRoot, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				if d.Name() == "testdata" || d.Name() == ".git" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}

			rel, rErr := filepath.Rel(repoRoot, path)
			if rErr != nil {
				return rErr
			}
			rel = filepath.ToSlash(rel)

			fset := token.NewFileSet()
			file, pErr := parser.ParseFile(fset, path, nil, 0)
			if pErr != nil {
				return pErr
			}

			var stack []ast.Node
			ast.Inspect(file, func(n ast.Node) bool {
				if n == nil {
					if len(stack) > 0 {
						stack = stack[:len(stack)-1]
					}
					return false
				}
				stack = append(stack, n)

				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pos := fset.Position(call.Pos())
				loc := rel + ":" + itoa(pos.Line)

				switch sel.Sel.Name {
				case "BindTriggerSubjectClaim":
					storeBindSites = append(storeBindSites, loc)
					if rel != "pkg/hub/trigger/subject_claims.go" || !insideMethod(stack, "StoreSubjectClaims", "Bind") {
						t.Errorf("unexpected BindTriggerSubjectClaim call at %s (must only be called inside (*StoreSubjectClaims).Bind in pkg/hub/trigger/subject_claims.go)", loc)
					}
				case "Bind":
					if len(call.Args) == 3 && strings.HasPrefix(rel, "pkg/hub/") {
						wrapperBindSites = append(wrapperBindSites, loc)
						if rel != "pkg/hub/action_dispatch_agent.go" || !insideOnCommitTxAssign(stack) {
							t.Errorf("unexpected SubjectClaims.Bind call at %s (must only be called inside onCommitTx in pkg/hub/action_dispatch_agent.go)", loc)
						}
					}
				}
				return true
			})
			return nil
		})
		requireNoErr(t, err)
	}

	if len(storeBindSites) != 1 {
		t.Fatalf("expected exactly 1 BindTriggerSubjectClaim call site, found %d: %v", len(storeBindSites), storeBindSites)
	}
	if len(wrapperBindSites) != 1 {
		t.Fatalf("expected exactly 1 SubjectClaims.Bind call site in pkg/hub/, found %d: %v", len(wrapperBindSites), wrapperBindSites)
	}
}

func insideMethod(stack []ast.Node, recvType, methodName string) bool {
	for i := len(stack) - 1; i >= 0; i-- {
		fn, ok := stack[i].(*ast.FuncDecl)
		if !ok || fn.Name == nil || fn.Name.Name != methodName || fn.Recv == nil || len(fn.Recv.List) == 0 {
			continue
		}
		expr := fn.Recv.List[0].Type
		if star, ok := expr.(*ast.StarExpr); ok {
			expr = star.X
		}
		if ident, ok := expr.(*ast.Ident); ok && ident.Name == recvType {
			return true
		}
	}
	return false
}

func insideOnCommitTxAssign(stack []ast.Node) bool {
	for i := len(stack) - 1; i >= 0; i-- {
		assign, ok := stack[i].(*ast.AssignStmt)
		if !ok || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
			continue
		}
		lhs, ok := assign.Lhs[0].(*ast.Ident)
		if !ok || lhs.Name != "onCommitTx" {
			continue
		}
		if _, ok := assign.Rhs[0].(*ast.FuncLit); ok {
			return true
		}
	}
	return false
}

func requireNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
