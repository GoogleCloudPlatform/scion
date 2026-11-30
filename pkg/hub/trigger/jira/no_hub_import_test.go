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

package jira_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const (
	modulePath           = "github.com/GoogleCloudPlatform/scion"
	hubPath              = modulePath + "/pkg/hub"
	hubfirePkgPath       = hubPath + "/hubfire"
	sourcePkgPath        = hubPath + "/trigger/source"
	triggerGitHubPkgPath = hubPath + "/trigger/github"
	githubAppPkgPath     = hubPath + "/githubapp"
	selfPath             = hubPath + "/trigger/jira"
)

// TestNoHubImport verifies that pkg/hub/trigger/jira remains a strict leaf
// package: its production files may import only the Go standard library,
// pkg/hub/trigger/source, and pkg/hub/hubfire, and must never directly or
// transitively import pkg/hub, pkg/hub/trigger/github, or pkg/hub/githubapp.
func TestNoHubImport(t *testing.T) {
	root := moduleRoot(t)
	dir := filepath.Join(root, "pkg", "hub", "trigger", "jira")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	prodFiles := 0
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".go") || strings.HasSuffix(ent.Name(), "_test.go") {
			continue
		}
		prodFiles++
		f, err := parser.ParseFile(fset, filepath.Join(dir, ent.Name()), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range f.Imports {
			imp, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if imp == sourcePkgPath || imp == hubfirePkgPath {
				continue
			}
			if strings.HasPrefix(imp, modulePath+"/") {
				t.Fatalf("%s/%s imports disallowed in-module package %q (only %q and %q are permitted)",
					selfPath, ent.Name(), imp, sourcePkgPath, hubfirePkgPath)
			}
			if strings.Contains(imp, ".") {
				t.Fatalf("%s/%s imports disallowed external package %q (must stay a pure stdlib + source seam leaf)",
					selfPath, ent.Name(), imp)
			}
		}
	}
	if prodFiles == 0 {
		t.Fatalf("expected production .go files in %s", dir)
	}

	for _, forbidden := range []struct {
		path         string
		matchSubtree bool
	}{
		{hubPath, false},
		{triggerGitHubPkgPath, true},
		{githubAppPkgPath, true},
	} {
		chain, err := findTransitiveImport(root, selfPath, forbidden.path, forbidden.matchSubtree)
		if err != nil {
			t.Fatalf("check transitive import %s -> %s: %v", selfPath, forbidden.path, err)
		}
		if chain != nil {
			t.Errorf("%s must not transitively import %s, found chain: %s",
				selfPath, forbidden.path, strings.Join(chain, " -> "))
		}
	}
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above working directory")
		}
		dir = parent
	}
}

func findTransitiveImport(root, from, target string, matchSubtree bool) ([]string, error) {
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
			if imp == target || (matchSubtree && strings.HasPrefix(imp, target+"/")) {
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
	if pkg != modulePath {
		dir = filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(pkg, modulePath+"/")))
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
		f, err := parser.ParseFile(fset, n, nil, parser.ImportsOnly)
		if err != nil {
			return nil, err
		}
		for _, spec := range f.Imports {
			imp, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return nil, err
			}
			if imp == modulePath || strings.HasPrefix(imp, modulePath+"/") {
				out = append(out, imp)
			}
		}
	}
	return out, nil
}
