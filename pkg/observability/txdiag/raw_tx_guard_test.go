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

package txdiag_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestNoRawSQLBeginTxOutsideTxdiag enforces ptone/scion#6389: every raw SQL
// transaction begin and connection checkout on the hub database under
// pkg/hub, pkg/artifacts, and pkg/store/entadapter must go through
// txdiag.BeginTx or txdiag.Conn so lock waits receive per-operation
// histograms and WARN lines.
//
// Heuristic limits: this AST-only check allows any receiver named client (or
// *.client) for BeginTx, allows conn.BeginTx anywhere inside a function that
// calls txdiag.Conn, does not inspect deprecated zero-arg .Begin() calls, and
// flags any single-argument .Conn(x) selector outside txdiag.
func TestNoRawSQLBeginTxOutsideTxdiag(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", "..", ".."))

	roots := []string{
		"pkg/hub",
		"pkg/artifacts",
		"pkg/store/entadapter",
	}

	fset := token.NewFileSet()
	var violations []string

	for _, relRoot := range roots {
		absRoot := filepath.Join(repoRoot, relRoot)
		if _, err := os.Stat(absRoot); err != nil {
			t.Fatalf("scan root %s missing: %v", relRoot, err)
		}
		err := filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Errorf("parse %s: %v", path, err)
				return nil
			}
			relPath, _ := filepath.Rel(repoRoot, path)
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				hasTxdiagConn := bodyCallsTxdiagConn(fn.Body)
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					switch sel.Sel.Name {
					case "BeginTx":
						if isAllowedBeginTx(sel.X, hasTxdiagConn) {
							return true
						}
						pos := fset.Position(call.Pos())
						violations = append(violations, pos.String()+": raw BeginTx outside txdiag.BeginTx (in "+relPath+"); use txdiag.BeginTx(ctx, db, opts)")
					case "Conn":
						if len(call.Args) != 1 || isIdent(sel.X, "txdiag") {
							return true
						}
						pos := fset.Position(call.Pos())
						violations = append(violations, pos.String()+": raw Conn outside txdiag.Conn (in "+relPath+"); use txdiag.Conn(ctx, db)")
					}
					return true
				})
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", relRoot, err)
		}
	}

	if len(violations) > 0 {
		t.Fatalf("found %d uninstrumented raw SQL BeginTx/Conn call(s):\n%s",
			len(violations), strings.Join(violations, "\n"))
	}
}

func bodyCallsTxdiagConn(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if ok && sel.Sel.Name == "Conn" && isIdent(sel.X, "txdiag") {
			found = true
			return false
		}
		return true
	})
	return found
}

// isAllowedBeginTx reports whether <recv>.BeginTx(...) is already instrumented:
//   - txdiag.BeginTx(...)
//   - <entClient>.BeginTx(...) where receiver is named client (e.g. client or c.client),
//     which routes through txdiag.EntDriver
//   - conn.BeginTx(...) on a *sql.Conn acquired via txdiag.Conn in the same function
func isAllowedBeginTx(recv ast.Expr, hasTxdiagConn bool) bool {
	if isIdent(recv, "txdiag") {
		return true
	}
	if isIdent(recv, "client") {
		return true
	}
	if sel, ok := recv.(*ast.SelectorExpr); ok && sel.Sel.Name == "client" {
		return true
	}
	if hasTxdiagConn && isIdent(recv, "conn") {
		return true
	}
	return false
}

func isIdent(expr ast.Expr, name string) bool {
	id, ok := expr.(*ast.Ident)
	return ok && id.Name == name
}
