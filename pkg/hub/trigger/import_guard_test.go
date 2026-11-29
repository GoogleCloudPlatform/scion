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
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	scionModulePath      = "github.com/GoogleCloudPlatform/scion"
	hubPkgPath           = scionModulePath + "/pkg/hub"
	triggerPkgPath       = scionModulePath + "/pkg/hub/trigger"
	triggerGitHubPkgPath = triggerPkgPath + "/github"
	githubAppPkgPath     = hubPkgPath + "/githubapp"
)

// TestNoHubImportGuard enforces stage1-design §11 D-S1-1(c) and
// app-shaped-source-seams.md §1: pkg/hub/trigger must never import pkg/hub,
// pkg/hub/trigger/github, or pkg/hub/githubapp directly or transitively
// (sharing types only via provider-free leaf packages such as
// pkg/hub/trigger/source, pkg/hub/hubfire, and pkg/hub/internal/principal).
func TestNoHubImportGuard(t *testing.T) {
	root := findModuleRoot(t)
	pkgDir := filepath.Join(root, "pkg", "hub", "trigger")

	entries, err := os.ReadDir(pkgDir)
	require.NoError(t, err)

	fset := token.NewFileSet()
	var prodFiles int
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		prodFiles++
		fullPath := filepath.Join(pkgDir, name)
		src, rerr := os.ReadFile(fullPath)
		require.NoError(t, rerr)
		file, perr := parser.ParseFile(fset, fullPath, src, parser.ImportsOnly)
		require.NoError(t, perr)

		for _, impSpec := range file.Imports {
			imp, uerr := strconv.Unquote(impSpec.Path.Value)
			require.NoError(t, uerr)
			if imp == hubPkgPath ||
				imp == triggerGitHubPkgPath || strings.HasPrefix(imp, triggerGitHubPkgPath+"/") ||
				imp == githubAppPkgPath || strings.HasPrefix(imp, githubAppPkgPath+"/") {
				t.Errorf("%s directly imports forbidden package %q", name, imp)
			}
		}
	}
	require.Positive(t, prodFiles, "expected production .go files in pkg/hub/trigger")

	for _, f := range []string{hubPkgPath, triggerGitHubPkgPath, githubAppPkgPath} {
		chain, err := findTransitiveImport(root, triggerPkgPath, f)
		require.NoError(t, err)
		if chain != nil {
			t.Errorf("%s must not transitively import %s, found chain: %s",
				triggerPkgPath, f, strings.Join(chain, " -> "))
		}
	}
}

// TestDispatcherNoGitHubIdentifiersOrLiterals enforces M4.3 §3.4:
// pkg/hub/trigger/dispatcher.go must contain no GitHub identifiers or string
// literals outside import paths and comments. Provider-specific behaviour
// belongs in SourceKindPolicy and action registration.
func TestDispatcherNoGitHubIdentifiersOrLiterals(t *testing.T) {
	root := findModuleRoot(t)
	dispPath := filepath.Join(root, "pkg", "hub", "trigger", "dispatcher.go")
	src, err := os.ReadFile(dispPath)
	require.NoError(t, err)

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, dispPath, src, 0)
	require.NoError(t, err)

	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.ImportSpec:
			return false
		case *ast.Ident:
			if strings.Contains(strings.ToLower(node.Name), "github") {
				pos := fset.Position(node.Pos())
				t.Errorf("%s:%d: dispatcher.go must not contain GitHub identifier %q", pos.Filename, pos.Line, node.Name)
			}
		case *ast.BasicLit:
			if node.Kind == token.STRING && strings.Contains(strings.ToLower(node.Value), "github") {
				pos := fset.Position(node.Pos())
				t.Errorf("%s:%d: dispatcher.go must not contain GitHub string literal %s", pos.Filename, pos.Line, node.Value)
			}
		}
		return true
	})
}

func findModuleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, serr := os.Stat(filepath.Join(dir, "go.mod")); serr == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, dir, parent, "go.mod not found above working directory")
		dir = parent
	}
}

func findTransitiveImport(root, from, target string) ([]string, error) {
	prev := map[string]string{from: ""}
	queue := []string{from}
	for len(queue) > 0 {
		pkg := queue[0]
		queue = queue[1:]
		imps, err := readInModuleImports(root, pkg)
		if err != nil {
			return nil, err
		}
		for _, imp := range imps {
			if _, seen := prev[imp]; seen {
				continue
			}
			prev[imp] = pkg
			if imp == target {
				var chain []string
				for p := imp; p != ""; p = prev[p] {
					chain = append([]string{p}, chain...)
				}
				return chain, nil
			}
			queue = append(queue, imp)
		}
	}
	return nil, nil
}

func readInModuleImports(root, pkg string) ([]string, error) {
	dir := root
	if pkg != scionModulePath {
		dir = filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(pkg, scionModulePath+"/")))
	}
	names, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	var out []string
	fset := token.NewFileSet()
	for _, n := range names {
		if strings.HasSuffix(n, "_test.go") {
			continue
		}
		src, rerr := os.ReadFile(n)
		if rerr != nil {
			return nil, rerr
		}
		f, perr := parser.ParseFile(fset, n, src, parser.ImportsOnly)
		if perr != nil {
			return nil, perr
		}
		for _, impSpec := range f.Imports {
			imp, uerr := strconv.Unquote(impSpec.Path.Value)
			if uerr != nil {
				return nil, uerr
			}
			if imp == scionModulePath || strings.HasPrefix(imp, scionModulePath+"/") {
				out = append(out, imp)
			}
		}
	}
	return out, nil
}
