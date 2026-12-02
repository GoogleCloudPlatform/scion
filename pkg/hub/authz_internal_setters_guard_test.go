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
	"strings"
	"testing"
)

// authzSetterCaller identifies a single exact (repo-relative file, enclosing
// function/method) pair permitted to call a guarded authz internal setter in
// non-test production code. Exact keys only — never prefixes or wildcards.
type authzSetterCaller struct {
	file string // slash-separated repo-relative path
	fn   string // "funcName" or "(Recv).methodName" / "(*Recv).methodName"
}

type authzSetterPolicy struct {
	declFile string              // sole repo-relative file permitted to declare the setter
	allowed  []authzSetterCaller // exact non-test call sites permitted to reference it
}

// authzInternalSetters maps each security-sensitive AuthzRequest/AuthzService
// setter or audit-suppressing context setter to its sole declaring file and
// exact permitted non-test callers across the entire module (including callers
// via pkg/hub type aliases and nested modules such as extras/*).
//
// Because pkg/hub will alias AuthzService and AuthzRequest after A3-p4, an
// internal/ package boundary alone does not hide exported methods from
// importers of pkg/hub; this module-wide AST guard closes that gap.
var authzInternalSetters = map[string]authzSetterPolicy{
	"WithUserSecretChain": {
		declFile: "pkg/hub/authz.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/material_runtime.go", fn: "(*Server).authorizeRuntimeUserItem"},
		},
	},
	"setDevLocalAuthorityForCensus": {
		declFile: "pkg/hub/authz_dev_local.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/authz_delivery_census.go", fn: "(*AuthzService).LaunchDeliveryCensus"},
		},
	},
	"withDryRunPreview": {
		declFile: "pkg/hub/authz_decision_audit.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/firecore_action.go", fn: "(*Server).previewFireAction"},
			{file: "pkg/hub/handlers_trigger_simulate.go", fn: "(dryRunSourceAuthorizer).AuthorizeEventSource"},
			{file: "pkg/hub/handlers_trigger_simulate.go", fn: "(dryRunSourceEnricher).Enrich"},
			{file: "pkg/hub/handlers_trigger_simulate.go", fn: "(dryRunRecordedAuthorityChecker).CheckRecordedAuthority"},
		},
	},
}

// TestAuthzInternalSetters_PinnedToCallers enforces that security-sensitive
// authz setters (WithUserSecretChain, setDevLocalAuthorityForCensus, and
// withDryRunPreview) are referenced in production code exclusively inside
// their allow-listed callers, and that no exported dev-local authority setter
// exists anywhere in the repository.
func TestAuthzInternalSetters_PinnedToCallers(t *testing.T) {
	root := findAuthzGuardRepoRoot(t)

	violations, observed, filesScanned, err := scanTreeForAuthzInternalSetters(root)
	if err != nil {
		t.Fatalf("scanning repository from %s: %v", root, err)
	}
	if filesScanned == 0 {
		t.Fatal("guard scanned 0 production .go files")
	}

	// Ensure every allow-listed caller was actually observed so a broken walk
	// or renamed function fails loudly instead of passing vacuously.
	for setter, policy := range authzInternalSetters {
		for _, caller := range policy.allowed {
			key := setter + "@" + caller.file + ":" + caller.fn
			if observed[key] == 0 {
				violations = append(violations, fmt.Sprintf(
					"expected at least one production reference to %s in %s (%s), found 0 (update guard if caller moved or was renamed)",
					setter, caller.file, caller.fn,
				))
			}
		}
	}

	if len(violations) > 0 {
		sort.Strings(violations)
		t.Fatalf("authz internal setter guard violations:\n%s", strings.Join(violations, "\n"))
	}

	t.Run("self_test", func(t *testing.T) {
		cases := []struct {
			name    string
			files   map[string]string
			wantErr bool
		}{
			{
				name: "allowed_callers_pass",
				files: map[string]string{
					"pkg/hub/authz.go": `package hub
func (r AuthzRequest) WithUserSecretChain(c *PrecomputedUserSecretChain) AuthzRequest { return r }
`,
					"pkg/hub/authz_dev_local.go": `package hub
func (a *AuthzService) setDevLocalAuthorityForCensus(enabled bool) {}
`,
					"pkg/hub/authz_decision_audit.go": `package hub
func withDryRunPreview(ctx any) any { return ctx }
`,
					"pkg/hub/material_runtime.go": `package hub
func (s *Server) authorizeRuntimeUserItem() { _ = r.WithUserSecretChain(nil) }
`,
					"pkg/hub/authz_delivery_census.go": `package hub
func (a *AuthzService) LaunchDeliveryCensus() { a.setDevLocalAuthorityForCensus(true) }
`,
					"pkg/hub/firecore_action.go": `package hub
func (s *Server) previewFireAction() { _ = withDryRunPreview(nil) }
`,
					"pkg/hub/handlers_trigger_simulate.go": `package hub
func (a dryRunSourceAuthorizer) AuthorizeEventSource() { _ = withDryRunPreview(nil) }
func (e dryRunSourceEnricher) Enrich() { _ = withDryRunPreview(nil) }
func (c dryRunRecordedAuthorityChecker) CheckRecordedAuthority() { _ = withDryRunPreview(nil) }
`,
				},
				wantErr: false,
			},
			{
				name: "unauthorized_hub_subpackage_with_user_secret_chain",
				files: map[string]string{
					"pkg/hub/subpkg/forged.go": `package subpkg
func forged() { _ = r.WithUserSecretChain(nil) }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_hub_subpackage_dry_run_preview",
				files: map[string]string{
					"pkg/hub/subpkg/forged.go": `package subpkg
func forged() { _ = hub.withDryRunPreview(nil) }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_cmd_caller",
				files: map[string]string{
					"cmd/scion/forged.go": `package main
func run() { _ = req.WithUserSecretChain(nil) }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_second_hub_file_same_method_name",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func (s *Server) authorizeRuntimeUserItem() { _ = r.WithUserSecretChain(nil) }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_second_hub_file_census_override",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func (a *AuthzService) helper() { a.setDevLocalAuthorityForCensus(true) }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_second_hub_file_dry_run_preview",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func (s *Server) handler() { _ = withDryRunPreview(nil) }
`,
				},
				wantErr: true,
			},
			{
				name: "forbidden_method_value_in_var",
				files: map[string]string{
					"pkg/hub/material_runtime.go": `package hub
var sneaky = AuthzRequest.WithUserSecretChain
`,
				},
				wantErr: true,
			},
			{
				name: "forbidden_func_value_in_var",
				files: map[string]string{
					"pkg/hub/firecore_action.go": `package hub
var sneaky = withDryRunPreview
`,
				},
				wantErr: true,
			},
			{
				name: "wrong_enclosing_func_in_allowed_file",
				files: map[string]string{
					"pkg/hub/material_runtime.go": `package hub
func (s *Server) otherMethod() { _ = r.WithUserSecretChain(nil) }
`,
				},
				wantErr: true,
			},
			{
				name: "forbidden_exported_dev_local_setter",
				files: map[string]string{
					"pkg/hub/authz_dev_local.go": `package hub
func (a *AuthzService) SetDevLocalAuthorityEnabled(enabled bool) {}
`,
				},
				wantErr: true,
			},
			{
				name: "forbidden_unexported_general_dev_local_setter_on_authz",
				files: map[string]string{
					"pkg/hub/authz_dev_local.go": `package hub
func (a *AuthzService) setDevLocalAuthorityEnabled(enabled bool) {}
`,
				},
				wantErr: true,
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
				got, _, scanned, err := scanTreeForAuthzInternalSetters(tmp)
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

func scanTreeForAuthzInternalSetters(root string) ([]string, map[string]int, int, error) {
	var violations []string
	observed := make(map[string]int)
	filesScanned := 0

	// pkgmove:scan-covers ./...
	// Recursive walk from the repository root skipping only non-Go and testdata
	// directories (.git, .scion, docs-site, node_modules, testdata, vendor, web),
	// so every pkg/hub subpackage, cmd/, pkg/, hack/, and extras/ module is scanned.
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
		fileViolations, fileObserved, parseErr := scanFileForAuthzInternalSetters(path, filepath.ToSlash(rel))
		if parseErr != nil {
			return parseErr
		}
		violations = append(violations, fileViolations...)
		for k, n := range fileObserved {
			observed[k] += n
		}
		return nil
	})
	return violations, observed, filesScanned, err
}

func scanFileForAuthzInternalSetters(filename, displayPath string) ([]string, map[string]int, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, nil, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("parse %s: %w", displayPath, err)
	}

	var violations []string
	observed := make(map[string]int)

	for _, decl := range file.Decls {
		enclosing := ""
		var declNameIdent *ast.Ident
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name != nil {
			declNameIdent = fn.Name
			enclosing = formatAuthzGuardFuncDecl(fn)

			// No exported dev-local setter may exist anywhere, and the old
			// general AuthzService mutator must not return.
			name := fn.Name.Name
			if strings.HasPrefix(name, "SetDevLocalAuthority") || strings.HasPrefix(name, "WithDevLocalAuthority") {
				pos := fset.Position(fn.Name.Pos())
				violations = append(violations, fmt.Sprintf(
					"%s:%d: forbidden exported dev-local setter %s declared",
					displayPath, pos.Line, enclosing,
				))
			}
			if name == "setDevLocalAuthorityEnabled" {
				pos := fset.Position(fn.Name.Pos())
				violations = append(violations, fmt.Sprintf(
					"%s:%d: forbidden production dev-local setter %s declared (use D2 construction-time DevLocalAuthority provider)",
					displayPath, pos.Line, enclosing,
				))
			}

			// Guarded setter may only be declared in its canonical declFile.
			if policy, guarded := authzInternalSetters[name]; guarded && displayPath != policy.declFile {
				pos := fset.Position(fn.Name.Pos())
				violations = append(violations, fmt.Sprintf(
					"%s:%d: guarded setter %s declared outside %s",
					displayPath, pos.Line, name, policy.declFile,
				))
			}
		}

		// Track SelectorExpr.Sel identifiers so we don't double-report them
		// when ast.Inspect also visits sel.Sel as an *ast.Ident.
		seenSelIdents := make(map[*ast.Ident]bool)

		ast.Inspect(decl, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.SelectorExpr:
				if node.Sel == nil {
					return true
				}
				seenSelIdents[node.Sel] = true
				checkAuthzSetterRef(fset, displayPath, enclosing, node.Sel, &violations, observed)
			case *ast.Ident:
				if node == declNameIdent || seenSelIdents[node] {
					return true
				}
				checkAuthzSetterRef(fset, displayPath, enclosing, node, &violations, observed)
			}
			return true
		})
	}
	return violations, observed, nil
}

func checkAuthzSetterRef(
	fset *token.FileSet,
	displayPath, enclosing string,
	ident *ast.Ident,
	violations *[]string,
	observed map[string]int,
) {
	policy, guarded := authzInternalSetters[ident.Name]
	if !guarded {
		return
	}
	for _, caller := range policy.allowed {
		if displayPath == caller.file && enclosing == caller.fn {
			key := ident.Name + "@" + caller.file + ":" + caller.fn
			observed[key]++
			return
		}
	}
	pos := fset.Position(ident.Pos())
	where := "package-level declaration"
	if enclosing != "" {
		where = enclosing
	}
	*violations = append(*violations, fmt.Sprintf(
		"%s:%d: %s referenced in %s (not in authzInternalSetters allow-list)",
		displayPath, pos.Line, ident.Name, where,
	))
}

func formatAuthzGuardFuncDecl(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	recv := formatAuthzGuardRecvType(fn.Recv.List[0].Type)
	return "(" + recv + ")." + fn.Name.Name
}

func formatAuthzGuardRecvType(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return "*" + formatAuthzGuardRecvType(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr:
		return formatAuthzGuardRecvType(t.X)
	case *ast.IndexListExpr:
		return formatAuthzGuardRecvType(t.X)
	default:
		return "?"
	}
}

func findAuthzGuardRepoRoot(t *testing.T) string {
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
