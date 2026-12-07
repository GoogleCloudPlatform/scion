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
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const hubModuleImportPath = "github.com/GoogleCloudPlatform/scion/pkg/hub"

// TestZZAliasVars_NoProductionMutation enforces that no non-test file anywhere
// in the module assigns to, takes the address of, or otherwise mutates a
// package-level var declared in any pkg/hub/zz_alias_*.go file.
//
// hack/pkgmove re-exports moved functions (and some values) in
// pkg/hub/zz_alias_*.go as package-level vars. Because those vars live in
// pkg/hub, an internal/ package boundary does not prevent importers of pkg/hub
// (cmd/, hack/, extras/, or other packages) or in-package hub code from
// reassigning them process-wide. This module-wide AST guard closes that gap.
func TestZZAliasVars_NoProductionMutation(t *testing.T) {
	root := findAliasGuardRepoRoot(t)

	aliasVars, aliasFiles, err := collectZZAliasVars(root)
	if err != nil {
		t.Fatalf("collecting pkg/hub/zz_alias_*.go vars: %v", err)
	}
	if aliasFiles == 0 || len(aliasVars) == 0 {
		t.Fatalf("expected at least one pkg/hub/zz_alias_*.go file with package-level vars, found %d files and %d vars", aliasFiles, len(aliasVars))
	}

	violations, filesScanned, err := scanTreeForZZAliasVarMutations(root, aliasVars)
	if err != nil {
		t.Fatalf("scanning repository from %s: %v", root, err)
	}
	if filesScanned == 0 {
		t.Fatal("guard scanned 0 production .go files")
	}
	if len(violations) > 0 {
		sort.Strings(violations)
		t.Fatalf("zz_alias var mutation guard violations:\n%s", strings.Join(violations, "\n"))
	}

	t.Run("self_test", func(t *testing.T) {
		const syntheticAliasFile = `package hub

import "example.com/target"

var (
	ScopesForRole      = target.ScopesForRole
	agentRoleAndScopes = target.AgentRoleAndScopes
)
`
		cases := []struct {
			name    string
			files   map[string]string
			wantErr bool
		}{
			{
				name: "clean_reads_and_calls_pass",
				files: map[string]string{
					"pkg/hub/zz_alias_agentrole.go": syntheticAliasFile,
					"pkg/hub/consumer.go": `package hub
func f() {
	_ = ScopesForRole("baseline")
	fn := agentRoleAndScopes
	_ = fn
}
`,
					"cmd/scion/consumer.go": `package main
import "github.com/GoogleCloudPlatform/scion/pkg/hub"
func f() {
	_ = hub.ScopesForRole("baseline")
	fn := hub.ScopesForRole
	_ = fn
}
`,
					"pkg/other/unrelated.go": `package other
type S struct { ScopesForRole int }
func f(s *S) {
	s.ScopesForRole = 1
	_ = &s.ScopesForRole
}
`,
				},
				wantErr: false,
			},
			{
				name: "local_shadowing_in_hub_does_not_false_positive",
				files: map[string]string{
					"pkg/hub/zz_alias_agentrole.go": syntheticAliasFile,
					"pkg/hub/shadow.go": `package hub
func f(agentRoleAndScopes int) {
	agentRoleAndScopes = 2
	_ = &agentRoleAndScopes
	ScopesForRole := 1
	ScopesForRole = 3
	_ = &ScopesForRole
}
`,
				},
				wantErr: false,
			},
			{
				name: "shadowed_hub_import_qualifier_does_not_false_positive",
				files: map[string]string{
					"pkg/hub/zz_alias_agentrole.go": syntheticAliasFile,
					"cmd/scion/shadow_pkg.go": `package main
import "github.com/GoogleCloudPlatform/scion/pkg/hub"
type localHub struct { ScopesForRole int }
func f(hub *localHub) {
	hub.ScopesForRole = 1
	_ = &hub.ScopesForRole
}
func g() {
	hub := &localHub{}
	hub.ScopesForRole = 2
	_ = &hub.ScopesForRole
}
func keepImport() { _ = hub.ScopesForRole }
`,
				},
				wantErr: false,
			},
			{
				name: "init_func_assign_in_hub_and_importer",
				files: map[string]string{
					"pkg/hub/zz_alias_agentrole.go": syntheticAliasFile,
					"pkg/hub/evil_init.go": `package hub
func init() {
	ScopesForRole = nil
}
`,
					"cmd/scion/evil_init.go": `package main
import "github.com/GoogleCloudPlatform/scion/pkg/hub"
func init() {
	hub.ScopesForRole = nil
}
`,
				},
				wantErr: true,
			},
			{
				name: "qualified_assign_in_cmd",
				files: map[string]string{
					"pkg/hub/zz_alias_agentrole.go": syntheticAliasFile,
					"cmd/scion/evil.go": `package main
import "github.com/GoogleCloudPlatform/scion/pkg/hub"
func evil() {
	hub.ScopesForRole = nil
}
`,
				},
				wantErr: true,
			},
			{
				name: "qualified_assign_aliased_import_in_extras",
				files: map[string]string{
					"pkg/hub/zz_alias_agentrole.go": syntheticAliasFile,
					"extras/tool/evil.go": `package main
import h "github.com/GoogleCloudPlatform/scion/pkg/hub"
func evil() {
	h.ScopesForRole = nil
}
`,
				},
				wantErr: true,
			},
			{
				name: "qualified_assign_in_hack",
				files: map[string]string{
					"pkg/hub/zz_alias_agentrole.go": syntheticAliasFile,
					"hack/tool/evil.go": `package main
import "github.com/GoogleCloudPlatform/scion/pkg/hub"
func evil() {
	var x int
	x, hub.ScopesForRole = 1, nil
	_ = x
}
`,
				},
				wantErr: true,
			},
			{
				name: "qualified_assign_in_hub_subpackage",
				files: map[string]string{
					"pkg/hub/zz_alias_agentrole.go": syntheticAliasFile,
					"pkg/hub/subpkg/evil.go": `package subpkg
import "github.com/GoogleCloudPlatform/scion/pkg/hub"
func evil() {
	hub.ScopesForRole = nil
}
`,
				},
				wantErr: true,
			},
			{
				name: "dot_import_assign",
				files: map[string]string{
					"pkg/hub/zz_alias_agentrole.go": syntheticAliasFile,
					"cmd/scion/evil.go": `package main
import . "github.com/GoogleCloudPlatform/scion/pkg/hub"
func evil() {
	ScopesForRole = nil
}
`,
				},
				wantErr: true,
			},
			{
				name: "bare_assign_exported_in_hub",
				files: map[string]string{
					"pkg/hub/zz_alias_agentrole.go": syntheticAliasFile,
					"pkg/hub/evil.go": `package hub
func evil() {
	ScopesForRole = nil
}
`,
				},
				wantErr: true,
			},
			{
				name: "bare_assign_unexported_in_hub",
				files: map[string]string{
					"pkg/hub/zz_alias_agentrole.go": syntheticAliasFile,
					"pkg/hub/evil.go": `package hub
func evil() {
	agentRoleAndScopes = nil
}
`,
				},
				wantErr: true,
			},
			{
				name: "address_of_qualified_hub_var",
				files: map[string]string{
					"pkg/hub/zz_alias_agentrole.go": syntheticAliasFile,
					"cmd/scion/evil.go": `package main
import "github.com/GoogleCloudPlatform/scion/pkg/hub"
func evil() {
	p := &hub.ScopesForRole
	_ = p
}
`,
				},
				wantErr: true,
			},
			{
				name: "address_of_qualified_hub_var_in_pkg_var_init",
				files: map[string]string{
					"pkg/hub/zz_alias_agentrole.go": syntheticAliasFile,
					"cmd/scion/evil.go": `package main
import "github.com/GoogleCloudPlatform/scion/pkg/hub"
var sneaky = &hub.ScopesForRole
`,
				},
				wantErr: true,
			},
			{
				name: "address_of_bare_var_in_hub",
				files: map[string]string{
					"pkg/hub/zz_alias_agentrole.go": syntheticAliasFile,
					"pkg/hub/evil.go": `package hub
func evil() {
	p := &ScopesForRole
	_ = p
}
`,
				},
				wantErr: true,
			},
			{
				name: "address_of_bare_unexported_var_in_hub",
				files: map[string]string{
					"pkg/hub/zz_alias_agentrole.go": syntheticAliasFile,
					"pkg/hub/evil.go": `package hub
var sneaky = &agentRoleAndScopes
`,
				},
				wantErr: true,
			},
			{
				name: "parenthesized_assign_and_address_of",
				files: map[string]string{
					"pkg/hub/zz_alias_agentrole.go": syntheticAliasFile,
					"cmd/scion/evil.go": `package main
import "github.com/GoogleCloudPlatform/scion/pkg/hub"
func evil() {
	_ = &(hub.ScopesForRole)
}
`,
				},
				wantErr: true,
			},
			{
				name: "range_assign_to_qualified_var",
				files: map[string]string{
					"pkg/hub/zz_alias_agentrole.go": syntheticAliasFile,
					"cmd/scion/evil.go": `package main
import "github.com/GoogleCloudPlatform/scion/pkg/hub"
func evil(xs []any) {
	for _, hub.ScopesForRole = range xs {
	}
}
`,
				},
				wantErr: true,
			},
			{
				name: "inc_dec_on_bare_var",
				files: map[string]string{
					"pkg/hub/zz_alias_agentrole.go": syntheticAliasFile,
					"pkg/hub/evil.go": `package hub
func evil() {
	ScopesForRole++
}
`,
				},
				wantErr: true,
			},
			{
				name: "index_assign_on_qualified_var",
				files: map[string]string{
					"pkg/hub/zz_alias_agentrole.go": syntheticAliasFile,
					"cmd/scion/evil.go": `package main
import "github.com/GoogleCloudPlatform/scion/pkg/hub"
func evil() {
	hub.ScopesForRole[0] = nil
}
`,
				},
				wantErr: true,
			},
			{
				name: "test_files_are_excluded",
				files: map[string]string{
					"pkg/hub/zz_alias_agentrole.go": syntheticAliasFile,
					"pkg/hub/some_test.go": `package hub
func testHelper() {
	ScopesForRole = nil
	_ = &ScopesForRole
}
`,
					"cmd/scion/some_test.go": `package main
import "github.com/GoogleCloudPlatform/scion/pkg/hub"
func testHelper() {
	hub.ScopesForRole = nil
	_ = &hub.ScopesForRole
}
`,
				},
				wantErr: false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tmp := t.TempDir()
				for rel, content := range tc.files {
					full := filepath.Join(tmp, filepath.FromSlash(rel))
					if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
						t.Fatalf("mkdir %s: %v", full, err)
					}
					if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
						t.Fatalf("write %s: %v", full, err)
					}
				}
				vars, nFiles, err := collectZZAliasVars(tmp)
				if err != nil {
					t.Fatalf("collect synthetic alias vars: %v", err)
				}
				if nFiles == 0 || len(vars) == 0 {
					t.Fatalf("synthetic tree collected %d alias files and %d vars", nFiles, len(vars))
				}
				got, scanned, err := scanTreeForZZAliasVarMutations(tmp, vars)
				if err != nil {
					t.Fatalf("scan synthetic tree: %v", err)
				}
				if scanned == 0 {
					t.Fatalf("synthetic tree scanned 0 files")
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

// collectZZAliasVars parses every non-test pkg/hub/zz_alias_*.go file under
// root and returns a map of package-level var name -> repo-relative declaring
// file path, along with the number of alias files parsed.
func collectZZAliasVars(root string) (map[string]string, int, error) {
	// scan-coverage:exempt reads only pkg/hub/zz_alias_*.go to discover generated alias var names; the module-wide walk is in scanTreeForZZAliasVarMutations.
	pattern := filepath.Join(root, "pkg", "hub", "zz_alias_*.go")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil, 0, fmt.Errorf("glob %s: %w", pattern, err)
	}
	sort.Strings(matches)

	vars := make(map[string]string)
	aliasFiles := 0
	for _, path := range matches {
		if strings.HasSuffix(filepath.Base(path), "_test.go") {
			continue
		}
		aliasFiles++
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return nil, 0, relErr
		}
		relSlash := filepath.ToSlash(rel)

		fset := token.NewFileSet()
		file, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			return nil, 0, fmt.Errorf("parse %s: %w", relSlash, parseErr)
		}
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for _, ident := range vs.Names {
					if ident == nil || ident.Name == "_" {
						continue
					}
					vars[ident.Name] = relSlash
				}
			}
		}
	}
	return vars, aliasFiles, nil
}

func scanTreeForZZAliasVarMutations(root string, aliasVars map[string]string) ([]string, int, error) {
	var violations []string
	filesScanned := 0

	// pkgmove:scan-covers ./...
	// Recursive walk from the repository root skipping only top-level non-Go
	// trees (.git, .scion, docs-site, web/node_modules, web/dist, web/public)
	// and Go/JS fixture/dependency dirs (testdata, vendor, node_modules), so
	// every Go package — including cmd/, pkg/, hack/, extras/, and all pkg/hub
	// subpackages — is scanned.
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			relDir, relErr := filepath.Rel(root, path)
			if relErr != nil {
				return relErr
			}
			switch filepath.ToSlash(relDir) {
			case ".git", ".scion", "docs-site", "node_modules", "web/node_modules", "web/dist", "web/public":
				return filepath.SkipDir
			}
			switch d.Name() {
			case "testdata", "vendor", "node_modules":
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
		fileViolations, parseErr := scanFileForZZAliasVarMutations(path, filepath.ToSlash(rel), aliasVars)
		if parseErr != nil {
			return parseErr
		}
		violations = append(violations, fileViolations...)
		return nil
	})
	return violations, filesScanned, err
}

func scanFileForZZAliasVarMutations(filename, displayPath string, aliasVars map[string]string) ([]string, error) {
	inHubDir := filepath.ToSlash(filepath.Dir(displayPath)) == "pkg/hub"

	// Fast pre-parse: files outside pkg/hub only need a full AST parse when
	// they actually import pkg/hub.
	if !inHubDir {
		impFset := token.NewFileSet()
		impFile, err := parser.ParseFile(impFset, filename, nil, parser.ImportsOnly)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", displayPath, err)
		}
		importsHub := false
		for _, imp := range impFile.Imports {
			importPath, unqErr := strconv.Unquote(imp.Path.Value)
			if unqErr != nil || importPath != hubModuleImportPath {
				continue
			}
			if imp.Name == nil || imp.Name.Name != "_" {
				importsHub = true
				break
			}
		}
		if !importsHub {
			return nil, nil
		}
	}

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, nil, 0)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", displayPath, err)
	}

	inHubPkg := inHubDir && file.Name != nil && file.Name.Name == "hub"
	hubQualifiers := make(map[string]bool)
	dotImportsHub := false

	for _, imp := range file.Imports {
		importPath, unqErr := strconv.Unquote(imp.Path.Value)
		if unqErr != nil || importPath != hubModuleImportPath {
			continue
		}
		if imp.Name == nil {
			hubQualifiers["hub"] = true
		} else if imp.Name.Name == "." {
			dotImportsHub = true
		} else if imp.Name.Name != "_" {
			hubQualifiers[imp.Name.Name] = true
		}
	}

	if !inHubPkg && len(hubQualifiers) == 0 && !dotImportsHub {
		return nil, nil
	}

	w := &aliasVarMutationWalker{
		fset:          fset,
		displayPath:   displayPath,
		aliasVars:     aliasVars,
		inHubPkg:      inHubPkg,
		hubQualifiers: hubQualifiers,
		dotImportsHub: dotImportsHub,
	}

	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			w.walkFunc(d.Recv, d.Type, d.Body)
		case *ast.GenDecl:
			// Package-level var/const initializers can still take &X or &hub.X
			// or contain func literals with assignments.
			for _, spec := range d.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok {
					for _, val := range vs.Values {
						w.walkExpr(val)
					}
				}
			}
		}
	}
	return w.violations, nil
}

type aliasVarMutationWalker struct {
	fset          *token.FileSet
	displayPath   string
	aliasVars     map[string]string
	inHubPkg      bool
	hubQualifiers map[string]bool
	dotImportsHub bool
	scopes        []map[string]bool
	violations    []string
}

func (w *aliasVarMutationWalker) pushScope() {
	w.scopes = append(w.scopes, make(map[string]bool))
}

func (w *aliasVarMutationWalker) popScope() {
	w.scopes = w.scopes[:len(w.scopes)-1]
}

func (w *aliasVarMutationWalker) bind(ident *ast.Ident) {
	if ident == nil || ident.Name == "_" || len(w.scopes) == 0 {
		return
	}
	w.scopes[len(w.scopes)-1][ident.Name] = true
}

func (w *aliasVarMutationWalker) bindFieldList(fl *ast.FieldList) {
	if fl == nil {
		return
	}
	for _, field := range fl.List {
		for _, name := range field.Names {
			w.bind(name)
		}
	}
}

func (w *aliasVarMutationWalker) isShadowed(name string) bool {
	for i := len(w.scopes) - 1; i >= 0; i-- {
		if w.scopes[i][name] {
			return true
		}
	}
	return false
}

func (w *aliasVarMutationWalker) checkTarget(expr ast.Expr, op string) {
	if expr == nil {
		return
	}
	name, matched := matchAliasVarTarget(
		expr,
		w.aliasVars,
		w.inHubPkg,
		w.hubQualifiers,
		w.dotImportsHub,
		w.isShadowed,
	)
	if !matched {
		return
	}
	pos := w.fset.Position(expr.Pos())
	declFile := w.aliasVars[name]
	w.violations = append(w.violations, fmt.Sprintf(
		"%s:%d: forbidden %s on zz_alias package-level var %s (declared in %s)",
		w.displayPath, pos.Line, op, name, declFile,
	))
}

func (w *aliasVarMutationWalker) walkFunc(recv *ast.FieldList, ft *ast.FuncType, body *ast.BlockStmt) {
	if body == nil {
		return
	}
	w.pushScope()
	defer w.popScope()
	w.bindFieldList(recv)
	if ft != nil {
		w.bindFieldList(ft.Params)
		w.bindFieldList(ft.Results)
	}
	for _, stmt := range body.List {
		w.walkStmt(stmt)
	}
}

func (w *aliasVarMutationWalker) walkBlock(b *ast.BlockStmt) {
	if b == nil {
		return
	}
	w.pushScope()
	defer w.popScope()
	for _, stmt := range b.List {
		w.walkStmt(stmt)
	}
}

func (w *aliasVarMutationWalker) walkStmt(stmt ast.Stmt) {
	if stmt == nil {
		return
	}
	switch s := stmt.(type) {
	case *ast.BlockStmt:
		w.walkBlock(s)
	case *ast.DeclStmt:
		if gd, ok := s.Decl.(*ast.GenDecl); ok {
			for _, spec := range gd.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok {
					for _, val := range vs.Values {
						w.walkExpr(val)
					}
					for _, name := range vs.Names {
						w.bind(name)
					}
				}
			}
		}
	case *ast.AssignStmt:
		for _, rhs := range s.Rhs {
			w.walkExpr(rhs)
		}
		if s.Tok == token.DEFINE {
			for _, lhs := range s.Lhs {
				if id, ok := lhs.(*ast.Ident); ok {
					w.bind(id)
				}
			}
		} else {
			for _, lhs := range s.Lhs {
				w.checkTarget(lhs, fmt.Sprintf("assignment (%s)", s.Tok))
				w.walkExpr(lhs)
			}
		}
	case *ast.IncDecStmt:
		w.checkTarget(s.X, fmt.Sprintf("mutation (%s)", s.Tok))
		w.walkExpr(s.X)
	case *ast.ExprStmt:
		w.walkExpr(s.X)
	case *ast.GoStmt:
		w.walkExpr(s.Call)
	case *ast.DeferStmt:
		w.walkExpr(s.Call)
	case *ast.ReturnStmt:
		for _, r := range s.Results {
			w.walkExpr(r)
		}
	case *ast.SendStmt:
		w.walkExpr(s.Chan)
		w.walkExpr(s.Value)
	case *ast.LabeledStmt:
		w.walkStmt(s.Stmt)
	case *ast.IfStmt:
		w.pushScope()
		defer w.popScope()
		w.walkStmt(s.Init)
		w.walkExpr(s.Cond)
		w.walkBlock(s.Body)
		w.walkStmt(s.Else)
	case *ast.ForStmt:
		w.pushScope()
		defer w.popScope()
		w.walkStmt(s.Init)
		w.walkExpr(s.Cond)
		w.walkStmt(s.Post)
		w.walkBlock(s.Body)
	case *ast.RangeStmt:
		w.pushScope()
		defer w.popScope()
		w.walkExpr(s.X)
		if s.Tok == token.DEFINE {
			if id, ok := s.Key.(*ast.Ident); ok {
				w.bind(id)
			}
			if id, ok := s.Value.(*ast.Ident); ok {
				w.bind(id)
			}
		} else if s.Tok == token.ASSIGN {
			w.checkTarget(s.Key, "range assignment")
			w.checkTarget(s.Value, "range assignment")
			w.walkExpr(s.Key)
			w.walkExpr(s.Value)
		}
		w.walkBlock(s.Body)
	case *ast.SwitchStmt:
		w.pushScope()
		defer w.popScope()
		w.walkStmt(s.Init)
		w.walkExpr(s.Tag)
		w.walkBlock(s.Body)
	case *ast.TypeSwitchStmt:
		w.pushScope()
		defer w.popScope()
		w.walkStmt(s.Init)
		w.walkStmt(s.Assign)
		w.walkBlock(s.Body)
	case *ast.SelectStmt:
		w.walkBlock(s.Body)
	case *ast.CaseClause:
		w.pushScope()
		defer w.popScope()
		for _, expr := range s.List {
			w.walkExpr(expr)
		}
		for _, bodyStmt := range s.Body {
			w.walkStmt(bodyStmt)
		}
	case *ast.CommClause:
		w.pushScope()
		defer w.popScope()
		w.walkStmt(s.Comm)
		for _, bodyStmt := range s.Body {
			w.walkStmt(bodyStmt)
		}
	}
}

func (w *aliasVarMutationWalker) walkExpr(expr ast.Expr) {
	if expr == nil {
		return
	}
	ast.Inspect(expr, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		switch node := n.(type) {
		case *ast.FuncLit:
			w.walkFunc(nil, node.Type, node.Body)
			return false
		case *ast.UnaryExpr:
			if node.Op == token.AND {
				w.checkTarget(node.X, "address-of (&)")
			}
		}
		return true
	})
}

func matchAliasVarTarget(
	expr ast.Expr,
	aliasVars map[string]string,
	inHubPkg bool,
	hubQualifiers map[string]bool,
	dotImportsHub bool,
	isShadowed func(string) bool,
) (string, bool) {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return matchAliasVarTarget(e.X, aliasVars, inHubPkg, hubQualifiers, dotImportsHub, isShadowed)
	case *ast.StarExpr:
		return matchAliasVarTarget(e.X, aliasVars, inHubPkg, hubQualifiers, dotImportsHub, isShadowed)
	case *ast.IndexExpr:
		return matchAliasVarTarget(e.X, aliasVars, inHubPkg, hubQualifiers, dotImportsHub, isShadowed)
	case *ast.IndexListExpr:
		return matchAliasVarTarget(e.X, aliasVars, inHubPkg, hubQualifiers, dotImportsHub, isShadowed)
	case *ast.Ident:
		if _, ok := aliasVars[e.Name]; !ok {
			return "", false
		}
		if isShadowed(e.Name) {
			return "", false
		}
		if inHubPkg {
			return e.Name, true
		}
		if dotImportsHub && ast.IsExported(e.Name) {
			return e.Name, true
		}
		return "", false
	case *ast.SelectorExpr:
		if pkgIdent, ok := e.X.(*ast.Ident); ok && e.Sel != nil {
			if hubQualifiers[pkgIdent.Name] && !isShadowed(pkgIdent.Name) && ast.IsExported(e.Sel.Name) {
				if _, guarded := aliasVars[e.Sel.Name]; guarded {
					return e.Sel.Name, true
				}
			}
		}
		return matchAliasVarTarget(e.X, aliasVars, inHubPkg, hubQualifiers, dotImportsHub, isShadowed)
	default:
		return "", false
	}
}

func findAliasGuardRepoRoot(t *testing.T) string {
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
