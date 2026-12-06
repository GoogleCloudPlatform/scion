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

package authzkernel

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// resourceInternalTargetSetters maps each Resource internal-target setter to
// the sole top-level store-backed constructor permitted to reference it in
// non-test production code anywhere in the repository (including callers via
// the pkg/hub.Resource type alias and nested modules such as extras/*).
var resourceInternalTargetSetters = map[string]string{
	"WithLaunchedTarget":  "AgentStatusReadResource",
	"WithLabelEditTarget": "AgentLabelsUpdateResource",
	"WithDeliveryItem":    "materialDeliveryResource",
}

// TestResourceInternalTargetSetters_PinnedToConstructors enforces the security
// invariant (a1-p2 security audit L1) that Resource's internal-target setters
// are referenced in production code exclusively inside their store-backed
// constructors. Because pkg/hub aliases Resource = authzkernel.Resource, the
// internal/ package boundary alone does not prevent importers of pkg/hub from
// calling these exported setters; this module-wide AST guard closes that gap.
func TestResourceInternalTargetSetters_PinnedToConstructors(t *testing.T) {
	root := findRepoRoot(t)

	var violations []string
	allowedCounts := make(map[string]int, len(resourceInternalTargetSetters))
	filesScanned := 0

	// pkgmove:scan-covers ./...
	// Recursive walk from the repository root skipping only non-Go and testdata
	// directories (.git, .scion, docs-site, node_modules, testdata, vendor, web),
	// so every pkg/hub subpackage, cmd/, pkg/, and extras/ module is scanned.
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".scion", "docs-site", "node_modules", "testdata", "vendor", "web":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		filesScanned++
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		fileViolations, fileAllowed, parseErr := scanFileForInternalTargetSetters(path, filepath.ToSlash(rel), nil)
		if parseErr != nil {
			return parseErr
		}
		violations = append(violations, fileViolations...)
		for setter, n := range fileAllowed {
			allowedCounts[setter] += n
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking repository from %s: %v", root, err)
	}
	if filesScanned == 0 {
		t.Fatal("guard scanned 0 production .go files")
	}

	// Ensure every guarded setter was actually observed in its constructor so a
	// broken walk or constructor rename fails loudly instead of passing vacuously.
	for setter, wantFunc := range resourceInternalTargetSetters {
		if allowedCounts[setter] == 0 {
			violations = append(violations, fmt.Sprintf(
				"expected at least one production call to %s inside %s, found 0 (update guard if constructor was renamed)",
				setter, wantFunc,
			))
		}
	}

	if len(violations) > 0 {
		sort.Strings(violations)
		t.Fatalf("Resource internal-target setter guard violations:\n%s", strings.Join(violations, "\n"))
	}

	t.Run("self_test", func(t *testing.T) {
		cases := []struct {
			name    string
			src     string
			wantErr bool
		}{
			{
				name: "allowed_top_level_constructor",
				src: `package p
func AgentStatusReadResource() { _ = r.WithLaunchedTarget(nil) }
func AgentLabelsUpdateResource() { _ = r.WithLabelEditTarget(nil) }
func materialDeliveryResource() { _ = r.WithDeliveryItem(nil) }
`,
				wantErr: false,
			},
			{
				name: "forbidden_function_call",
				src: `package p
func forgedHandler() { _ = r.WithLabelEditTarget(nil) }
`,
				wantErr: true,
			},
			{
				name: "forbidden_method_value_in_var",
				src: `package p
var sneaky = Resource.WithLaunchedTarget
`,
				wantErr: true,
			},
			{
				name: "forbidden_method_with_constructor_name",
				src: `package p
type s struct{}
func (*s) materialDeliveryResource() { _ = r.WithDeliveryItem(nil) }
`,
				wantErr: true,
			},
			{
				name: "wrong_constructor_for_setter",
				src: `package p
func AgentStatusReadResource() { _ = r.WithDeliveryItem(nil) }
`,
				wantErr: true,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, _, err := scanFileForInternalTargetSetters("synthetic.go", "synthetic.go", tc.src)
				if err != nil {
					t.Fatalf("parse synthetic source: %v", err)
				}
				if tc.wantErr && len(got) == 0 {
					t.Fatalf("expected violation for %s, got none", tc.name)
				}
				if !tc.wantErr && len(got) > 0 {
					t.Fatalf("expected no violations for %s, got: %v", tc.name, got)
				}
			})
		}
	})
}

func scanFileForInternalTargetSetters(filename, displayPath string, src any) ([]string, map[string]int, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("parse %s: %w", displayPath, err)
	}

	var violations []string
	allowed := make(map[string]int)

	for _, decl := range file.Decls {
		enclosingFunc := ""
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name != nil {
			enclosingFunc = fn.Name.Name
		}

		ast.Inspect(decl, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || sel.Sel == nil {
				return true
			}
			wantFunc, guarded := resourceInternalTargetSetters[sel.Sel.Name]
			if !guarded {
				return true
			}
			if enclosingFunc == wantFunc {
				allowed[sel.Sel.Name]++
				return true
			}
			pos := fset.Position(sel.Sel.Pos())
			where := "package-level declaration"
			if enclosingFunc != "" {
				where = "func " + enclosingFunc
			} else if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name != nil {
				where = "method " + fn.Name.Name
			}
			violations = append(violations, fmt.Sprintf(
				"%s:%d: %s referenced in %s (allowed only in top-level func %s)",
				displayPath, pos.Line, sel.Sel.Name, where, wantFunc,
			))
			return true
		})
	}
	return violations, allowed, nil
}

func findRepoRoot(t *testing.T) string {
	t.Helper()
	// scan-coverage:exempt finds the repository root by walking up to go.mod; reads no pkg/hub sources.
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate repository root (go.mod)")
		}
		dir = parent
	}
}
