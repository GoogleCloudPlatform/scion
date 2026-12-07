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

const gcpPkgImportPath = "github.com/GoogleCloudPlatform/scion/pkg/hub/gcp"

// TestGCPDepsGuard enforces the gcp.Service / gcp.Deps seam invariants
// across the entire module via a fast AST scan (modelled on
// authz_seams_guard_test.go):
//
//   - (a) gcp.Deps (declared in pkg/hub/gcp/gcp_service_deps.go) has gcpDeps
//     in pkg/hub/deps_gcp.go as its sole non-test implementation across the
//     module (including transitive struct/interface embedding).
//   - (b) gcp.New is declared only in pkg/hub/gcp/gcp_service_deps.go and
//     referenced in non-test code exclusively by pkg/hub/zz_alias_gcp.go:newGCPService
//     (and pkg/hub/deps_gcp.go:(*Server).gcpSvc if called directly); newGCPService
//     is declared only in pkg/hub/zz_alias_gcp.go and referenced in non-test code
//     exclusively by (*Server).gcpSvc in pkg/hub/deps_gcp.go. Direct
//     gcp.Service{...} / gcpService{...} composite literals (including qualified
//     selectors and elided literals inside slice/array/map/struct containers),
//     type aliases/definitions wrapping gcp.Service (other than the generated
//     pkg/hub/zz_alias_gcp.go alias), struct embeddings of gcp.Service, and
//     direct writes to the unexported .d field on gcp.Service values are
//     forbidden outside pkg/hub/gcp/gcp_service_deps.go:New.
//   - (c) gcpDeps.Callers (and gcpDeps.Classifier if declared) in
//     pkg/hub/deps_gcp.go must return baseDeps{} and nothing else (design §3.3.1),
//     so gcp.Service always uses hub's exact caller/identity classification.
func TestGCPDepsGuard(t *testing.T) {
	root := gcpGuardFindRepoRoot(t)

	violations, observed, filesScanned, err := scanTreeForGCPDepsGuard(root)
	if err != nil {
		t.Fatalf("scanning repository from %s: %v", root, err)
	}
	if filesScanned == 0 {
		t.Fatal("gcp deps guard scanned 0 production .go files")
	}

	for _, key := range []string{
		"newGCPService@pkg/hub/deps_gcp.go:(*Server).gcpSvc",
		"gcp.New@pkg/hub/zz_alias_gcp.go:newGCPService",
		"gcpServiceLit@pkg/hub/gcp/gcp_service_deps.go:New",
		"baseDepsReturn@pkg/hub/deps_gcp.go:(gcpDeps).Callers",
		"baseDepsReturn@pkg/hub/deps_gcp.go:(gcpDeps).Classifier",
	} {
		if observed[key] == 0 {
			violations = append(violations, "expected gcp deps guard to observe "+key+", found 0")
		}
	}

	if len(violations) > 0 {
		sort.Strings(violations)
		t.Fatalf("gcp deps guard violations:\n%s", strings.Join(violations, "\n"))
	}

	t.Run("self_test", func(t *testing.T) {
		validBase := map[string]string{
			"pkg/hub/gcp/gcp_service_deps.go": `package gcp
type Deps interface {
	Store() any
	Callers() any
	IAMAdmin() any
	Config() int
}
type Service struct { d Deps }
func New(d Deps) Service { return Service{d: d} }
`,
			"pkg/hub/zz_alias_gcp.go": `package hub
import "github.com/GoogleCloudPlatform/scion/pkg/hub/gcp"
type (
	gcpService     = gcp.Service
	gcpServiceDeps = gcp.Deps
)
func newGCPService(p0 gcp.Deps) gcp.Service {
	return gcp.New(p0)
}
`,
			"pkg/hub/deps_gcp.go": `package hub
type gcpDeps struct { s *Server }
var _ gcpServiceDeps = gcpDeps{}
func (d gcpDeps) Store() any { return nil }
func (d gcpDeps) Callers() any { return baseDeps{} }
func (d gcpDeps) IAMAdmin() any { return nil }
func (d gcpDeps) Config() int { return 0 }
func (s *Server) gcpSvc() gcpService { return newGCPService(gcpDeps{s: s}) }
`,
		}

		withOverlay := func(extra map[string]string) map[string]string {
			out := make(map[string]string, len(validBase)+len(extra))
			for k, v := range validBase {
				out[k] = v
			}
			for k, v := range extra {
				out[k] = v
			}
			return out
		}

		cases := []struct {
			name    string
			files   map[string]string
			wantErr bool
		}{
			{
				name:    "valid_tree_passes",
				files:   validBase,
				wantErr: false,
			},
			{
				name: "valid_unrelated_struct_with_d_field_assignment_passes",
				files: withOverlay(map[string]string{
					"pkg/hub/other_d.go": `package hub
type otherStruct struct { d int }
func setOther() {
	var o otherStruct
	o.d = 1
}
`,
				}),
				wantErr: false,
			},
			{
				name: "valid_unrelated_service_in_other_pkg_passes",
				files: withOverlay(map[string]string{
					"pkg/artifacts/service.go": `package artifacts
type Service struct { d int }
func New() Service { return Service{d: 1} }
`,
				}),
				wantErr: false,
			},
			{
				name: "valid_unrelated_deps_embed_outside_gcp_passes",
				files: withOverlay(map[string]string{
					"pkg/other/unrelated_deps.go": `package other
type Deps interface { Ping() }
type wrapper struct{ Deps }
`,
				}),
				wantErr: false,
			},
			{
				name: "a_planted_second_implementer_in_hub",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_gcp_deps.go": `package hub
type rogueGCPDeps struct{}
func (rogueGCPDeps) Store() any { return nil }
func (rogueGCPDeps) Callers() any { return baseDeps{} }
func (rogueGCPDeps) IAMAdmin() any { return nil }
func (rogueGCPDeps) Config() int { return 0 }
`,
				}),
				wantErr: true,
			},
			{
				name: "a_planted_second_implementer_outside_hub",
				files: withOverlay(map[string]string{
					"pkg/other/rogue_gcp_deps.go": `package other
type rogueGCPDeps struct{}
func (rogueGCPDeps) Store() any { return nil }
func (rogueGCPDeps) Callers() any { return nil }
func (rogueGCPDeps) IAMAdmin() any { return nil }
func (rogueGCPDeps) Config() int { return 0 }
`,
				}),
				wantErr: true,
			},
			{
				name: "a_planted_second_implementer_via_embedding",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_embed.go": `package hub
type rogueEmbed struct{ gcpDeps }
`,
				}),
				wantErr: true,
			},
			{
				name: "a_planted_second_implementer_via_iface_embedding",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_iface_embed.go": `package hub
type rogueIfaceEmbed struct{ gcpServiceDeps }
`,
				}),
				wantErr: true,
			},
			{
				name: "a_planted_second_implementer_via_qualified_deps_embedding",
				files: withOverlay(map[string]string{
					"pkg/other/rogue_deps_embed.go": `package other
import "github.com/GoogleCloudPlatform/scion/pkg/hub/gcp"
type rogueDepsEmbed struct{ gcp.Deps }
`,
				}),
				wantErr: true,
			},
			{
				name: "b_planted_second_constructor_caller_in_hub",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_caller.go": `package hub
func rogue() gcpService { return newGCPService(nil) }
`,
				}),
				wantErr: true,
			},
			{
				name: "b_planted_direct_gcp_new_caller_outside_hub",
				files: withOverlay(map[string]string{
					"pkg/other/rogue_gcp_new.go": `package other
import "github.com/GoogleCloudPlatform/scion/pkg/hub/gcp"
func rogue() gcp.Service { return gcp.New(nil) }
`,
				}),
				wantErr: true,
			},
			{
				name: "b_planted_dot_import_gcp_new_outside_hub",
				files: withOverlay(map[string]string{
					"pkg/other/rogue_dot_import.go": `package other
import . "github.com/GoogleCloudPlatform/scion/pkg/hub/gcp"
func rogue() Service { return New(nil) }
`,
				}),
				wantErr: true,
			},
			{
				name: "b_planted_constructor_func_value_leak",
				files: withOverlay(map[string]string{
					"pkg/hub/deps_gcp.go": validBase["pkg/hub/deps_gcp.go"] + "\nvar leaked = newGCPService\n",
				}),
				wantErr: true,
			},
			{
				name: "b_planted_direct_struct_literal_outside_constructor",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_lit.go": `package hub
func rogue() gcpService { return gcpService{d: nil} }
`,
				}),
				wantErr: true,
			},
			{
				name: "b_planted_qualified_struct_literal_outside_constructor",
				files: withOverlay(map[string]string{
					"pkg/other/rogue_qual_lit.go": `package other
import "github.com/GoogleCloudPlatform/scion/pkg/hub/gcp"
func rogue() any { return gcp.Service{} }
`,
				}),
				wantErr: true,
			},
			{
				name: "b_planted_field_write_on_zero_value",
				files: withOverlay(map[string]string{
					"pkg/hub/gcp/rogue_write_zero.go": `package gcp
func rogue(d Deps) Service {
	var svc Service
	svc.d = d
	return svc
}
`,
				}),
				wantErr: true,
			},
			{
				name: "b_planted_field_write_on_new",
				files: withOverlay(map[string]string{
					"pkg/hub/gcp/rogue_write_new.go": `package gcp
func rogue(d Deps) *Service {
	svc := new(Service)
	svc.d = d
	return svc
}
`,
				}),
				wantErr: true,
			},
			{
				name: "b_planted_field_write_on_receiver",
				files: withOverlay(map[string]string{
					"pkg/hub/gcp/rogue_write_recv.go": `package gcp
func (svc *Service) rogue(d Deps) {
	svc.d = d
}
`,
				}),
				wantErr: true,
			},
			{
				name: "b_planted_type_alias_to_gcp_service",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_alias.go": `package hub
type aliasSvc = gcpService
func rogue(other *Server) gcpService { return aliasSvc{} }
`,
				}),
				wantErr: true,
			},
			{
				name: "b_planted_defined_type_wrapping_gcp_service",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_def.go": `package hub
type defSvc gcpService
`,
				}),
				wantErr: true,
			},
			{
				name: "b_planted_elided_slice_composite_literal",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_slice_lit.go": `package hub
func rogue() gcpService {
	return []gcpService{{}}[0]
}
`,
				}),
				wantErr: true,
			},
			{
				name: "b_planted_elided_map_composite_literal",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_map_lit.go": `package hub
func rogue() gcpService {
	return map[string]gcpService{"k": {}}["k"]
}
`,
				}),
				wantErr: true,
			},
			{
				name: "c_planted_callers_returns_nil",
				files: withOverlay(map[string]string{
					"pkg/hub/deps_gcp.go": strings.Replace(validBase["pkg/hub/deps_gcp.go"], "return baseDeps{}", "return nil", 1),
				}),
				wantErr: true,
			},
			{
				name: "c_planted_callers_returns_custom_struct",
				files: withOverlay(map[string]string{
					"pkg/hub/deps_gcp.go": strings.Replace(validBase["pkg/hub/deps_gcp.go"], "return baseDeps{}", "return customCallers{}", 1),
				}),
				wantErr: true,
			},
			{
				name: "c_planted_callers_returns_non_empty_base_deps",
				files: withOverlay(map[string]string{
					"pkg/hub/deps_gcp.go": strings.Replace(validBase["pkg/hub/deps_gcp.go"], "return baseDeps{}", "return baseDeps{s: d.s}", 1),
				}),
				wantErr: true,
			},
			{
				name: "c_planted_classifier_returns_non_base_deps",
				files: withOverlay(map[string]string{
					"pkg/hub/deps_gcp.go": validBase["pkg/hub/deps_gcp.go"] + "\nfunc (d gcpDeps) Classifier() any { return nil }\n",
				}),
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
				got, _, scanned, err := scanTreeForGCPDepsGuard(tmp)
				if err != nil {
					t.Fatalf("scan synthetic tree: %v", err)
				}
				if scanned == 0 {
					t.Fatal("synthetic tree scanned 0 files")
				}
				if tc.wantErr && len(got) == 0 {
					t.Fatalf("expected gcp deps guard violation for %s, got none", tc.name)
				}
				if !tc.wantErr && len(got) > 0 {
					t.Fatalf("expected no gcp deps guard violations for %s, got:\n%s", tc.name, strings.Join(got, "\n"))
				}
			})
		}
	})
}

type gcpGuardPkgInventory struct {
	pkgDir       string
	dotImported  bool
	methods      map[string]map[string]bool
	embeds       map[string][]string
	declAt       map[string]string
	ifaceMethods map[string][]string
}

func (inv *gcpGuardPkgInventory) hasMethod(typeName, method string, visited map[string]bool, crossPkgMethods []string) bool {
	if inv.methods[typeName][method] {
		return true
	}
	for _, m := range inv.ifaceMethods[typeName] {
		if m == method {
			return true
		}
	}
	if visited[typeName] {
		return false
	}
	visited[typeName] = true
	for _, emb := range inv.embeds[typeName] {
		if (emb == "gcpServiceDeps" && inv.pkgDir == "pkg/hub") ||
			(emb == "Deps" && (inv.pkgDir == "pkg/hub/gcp" || inv.dotImported)) {
			for _, m := range crossPkgMethods {
				if m == method {
					return true
				}
			}
			continue
		}
		if sel, ok := strings.CutPrefix(emb, "sel:"); ok {
			if sel == "Deps" || sel == "gcpServiceDeps" {
				for _, m := range crossPkgMethods {
					if m == method {
						return true
					}
				}
			}
			continue
		}
		if inv.hasMethod(emb, method, visited, crossPkgMethods) {
			return true
		}
	}
	return false
}

func (inv *gcpGuardPkgInventory) hasAllMethods(typeName string, required []string) bool {
	for _, m := range required {
		if !inv.hasMethod(typeName, m, map[string]bool{}, required) {
			return false
		}
	}
	return true
}

func gcpGuardImportAliases(file *ast.File) (map[string]bool, token.Pos) {
	aliases := map[string]bool{}
	var dotImportPos token.Pos
	for _, imp := range file.Imports {
		if imp.Path == nil {
			continue
		}
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil || p != gcpPkgImportPath {
			continue
		}
		if imp.Name != nil {
			if imp.Name.Name == "." {
				dotImportPos = imp.Pos()
			} else if imp.Name.Name != "_" {
				aliases[imp.Name.Name] = true
			}
		} else {
			aliases["gcp"] = true
		}
	}
	return aliases, dotImportPos
}

func gcpGuardIsGCPServiceType(expr ast.Expr, pkgDir string, gcpAliases map[string]bool, dotImported bool) bool {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return gcpGuardIsGCPServiceType(t.X, pkgDir, gcpAliases, dotImported)
	case *ast.Ident:
		if t.Name == "gcpService" {
			return true
		}
		return (pkgDir == "pkg/hub/gcp" || dotImported) && t.Name == "Service"
	case *ast.SelectorExpr:
		if t.Sel == nil {
			return false
		}
		if t.Sel.Name == "gcpService" {
			return true
		}
		if t.Sel.Name == "Service" {
			if x, ok := t.X.(*ast.Ident); ok && gcpAliases[x.Name] {
				return true
			}
		}
		return false
	case *ast.IndexExpr:
		return gcpGuardIsGCPServiceType(t.X, pkgDir, gcpAliases, dotImported)
	case *ast.IndexListExpr:
		return gcpGuardIsGCPServiceType(t.X, pkgDir, gcpAliases, dotImported)
	default:
		return false
	}
}

func scanTreeForGCPDepsGuard(root string) ([]string, map[string]int, int, error) {
	var violations []string
	observed := make(map[string]int)
	filesScanned := 0
	byPkg := make(map[string]*gcpGuardPkgInventory)
	var requiredMethods []string

	getPkg := func(dir string) *gcpGuardPkgInventory {
		if inv, ok := byPkg[dir]; ok {
			return inv
		}
		inv := &gcpGuardPkgInventory{
			pkgDir:       dir,
			methods:      make(map[string]map[string]bool),
			embeds:       make(map[string][]string),
			declAt:       make(map[string]string),
			ifaceMethods: make(map[string][]string),
		}
		byPkg[dir] = inv
		return inv
	}

	// pkgmove:scan-covers ./...
	// Recursive walk from the repository root skipping only non-Go trees and
	// dependency/fixture dirs (.git, .scion, docs-site, node_modules,
	// web/node_modules, web/dist, web/public, testdata, vendor), so every Go
	// package in the module is scanned.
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
		displayPath := filepath.ToSlash(rel)
		pkgDir := filepath.ToSlash(filepath.Dir(rel))

		fset := token.NewFileSet()
		file, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			return fmt.Errorf("parse %s: %w", displayPath, parseErr)
		}

		gcpAliases, dotImportPos := gcpGuardImportAliases(file)
		dotImported := dotImportPos.IsValid()
		inv := getPkg(pkgDir)
		if dotImported {
			inv.dotImported = true
			pos := fset.Position(dotImportPos)
			violations = append(violations, fmt.Sprintf(
				"%s:%d: dot import of %s is forbidden",
				displayPath, pos.Line, gcpPkgImportPath,
			))
		}

		for _, decl := range file.Decls {
			enclosing := ""
			declIdents := make(map[*ast.Ident]bool)

			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Name != nil {
					declIdents[d.Name] = true
					enclosing = gcpGuardFormatFuncDecl(d)
					if d.Recv != nil && len(d.Recv.List) == 1 {
						recvName := gcpGuardExprTypeName(d.Recv.List[0].Type)
						if recvName != "" {
							if inv.methods[recvName] == nil {
								inv.methods[recvName] = make(map[string]bool)
							}
							inv.methods[recvName][d.Name.Name] = true
						}
						if displayPath == "pkg/hub/deps_gcp.go" && recvName == "gcpDeps" &&
							(d.Name.Name == "Callers" || d.Name.Name == "Classifier") {
							if gcpGuardReturnsOnlyEmptyBaseDeps(d) {
								observed["baseDepsReturn@"+displayPath+":"+enclosing]++
							} else {
								pos := fset.Position(d.Pos())
								violations = append(violations, fmt.Sprintf(
									"%s:%d: %s must return baseDeps{} and nothing else (design §3.3.1)",
									displayPath, pos.Line, enclosing,
								))
							}
						}
					}
					if d.Name.Name == "newGCPService" && displayPath != "pkg/hub/zz_alias_gcp.go" {
						pos := fset.Position(d.Name.Pos())
						violations = append(violations, fmt.Sprintf(
							"%s:%d: newGCPService declared outside pkg/hub/zz_alias_gcp.go",
							displayPath, pos.Line,
						))
					}
					if pkgDir == "pkg/hub/gcp" && d.Recv == nil && d.Name.Name == "New" && displayPath != "pkg/hub/gcp/gcp_service_deps.go" {
						pos := fset.Position(d.Name.Pos())
						violations = append(violations, fmt.Sprintf(
							"%s:%d: gcp.New declared outside pkg/hub/gcp/gcp_service_deps.go",
							displayPath, pos.Line,
						))
					}
				}
			case *ast.GenDecl:
				if d.Tok == token.TYPE {
					for _, spec := range d.Specs {
						ts, ok := spec.(*ast.TypeSpec)
						if !ok || ts.Name == nil {
							continue
						}
						declIdents[ts.Name] = true
						isGeneratedServiceAlias := displayPath == "pkg/hub/zz_alias_gcp.go" && ts.Name.Name == "gcpService" && ts.Assign.IsValid()
						if gcpGuardIsGCPServiceType(ts.Type, pkgDir, gcpAliases, dotImported) &&
							displayPath != "pkg/hub/gcp/gcp_service_deps.go" &&
							!isGeneratedServiceAlias {
							pos := fset.Position(ts.Pos())
							violations = append(violations, fmt.Sprintf(
								"%s:%d: type %s wraps or aliases gcp.Service outside pkg/hub/gcp/gcp_service_deps.go",
								displayPath, pos.Line, ts.Name.Name,
							))
						}
						if it, isIface := ts.Type.(*ast.InterfaceType); isIface {
							if it.Methods != nil {
								for _, m := range it.Methods.List {
									if len(m.Names) > 0 {
										for _, n := range m.Names {
											inv.ifaceMethods[ts.Name.Name] = append(inv.ifaceMethods[ts.Name.Name], n.Name)
											if displayPath == "pkg/hub/gcp/gcp_service_deps.go" && ts.Name.Name == "Deps" {
												requiredMethods = append(requiredMethods, n.Name)
											}
										}
										continue
									}
									if emb := gcpGuardEmbeddedName(m.Type); emb != "" {
										inv.embeds[ts.Name.Name] = append(inv.embeds[ts.Name.Name], emb)
									}
								}
							}
							continue
						}
						// Do not treat generated alias `type gcpServiceDeps = gcp.Deps`
						// as a concrete struct implementer.
						if displayPath == "pkg/hub/zz_alias_gcp.go" && ts.Assign.IsValid() {
							continue
						}
						inv.declAt[ts.Name.Name] = displayPath
						if st, ok := ts.Type.(*ast.StructType); ok && st.Fields != nil {
							for _, field := range st.Fields.List {
								if len(field.Names) != 0 {
									continue
								}
								if gcpGuardIsGCPServiceType(field.Type, pkgDir, gcpAliases, dotImported) && displayPath != "pkg/hub/gcp/gcp_service_deps.go" {
									pos := fset.Position(field.Pos())
									violations = append(violations, fmt.Sprintf(
										"%s:%d: struct %s embeds gcp.Service outside pkg/hub/gcp/gcp_service_deps.go",
										displayPath, pos.Line, ts.Name.Name,
									))
								}
								if emb := gcpGuardEmbeddedName(field.Type); emb != "" {
									inv.embeds[ts.Name.Name] = append(inv.embeds[ts.Name.Name], emb)
								}
							}
						}
					}
				}
			}

			gcpSvcVars := gcpGuardLocalServiceVars(decl, pkgDir, gcpAliases, dotImported)
			seenSelIdents := make(map[*ast.Ident]bool)
			ast.Inspect(decl, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.CompositeLit:
					if gcpGuardIsGCPServiceType(node.Type, pkgDir, gcpAliases, dotImported) {
						if displayPath == "pkg/hub/gcp/gcp_service_deps.go" && enclosing == "New" {
							observed["gcpServiceLit@"+displayPath+":"+enclosing]++
						} else {
							pos := fset.Position(node.Pos())
							where := enclosing
							if where == "" {
								where = "package-level declaration"
							}
							violations = append(violations, fmt.Sprintf(
								"%s:%d: gcp.Service composite literal in %s (only pkg/hub/gcp/gcp_service_deps.go:New may construct gcp.Service)",
								displayPath, pos.Line, where,
							))
						}
					} else if gcpGuardHasElidedGCPServiceLit(node, pkgDir, gcpAliases, dotImported) {
						pos := fset.Position(node.Pos())
						where := enclosing
						if where == "" {
							where = "package-level declaration"
						}
						violations = append(violations, fmt.Sprintf(
							"%s:%d: elided gcp.Service composite literal in %s (only pkg/hub/gcp/gcp_service_deps.go:New may construct gcp.Service)",
							displayPath, pos.Line, where,
						))
					}
				case *ast.AssignStmt:
					for _, lhs := range node.Lhs {
						sel, ok := lhs.(*ast.SelectorExpr)
						if !ok || sel.Sel == nil || sel.Sel.Name != "d" {
							continue
						}
						if gcpGuardLooksLikeGCPService(sel.X, gcpSvcVars, pkgDir, gcpAliases, dotImported) {
							if displayPath == "pkg/hub/gcp/gcp_service_deps.go" && enclosing == "New" {
								continue
							}
							pos := fset.Position(sel.Pos())
							where := enclosing
							if where == "" {
								where = "package-level declaration"
							}
							violations = append(violations, fmt.Sprintf(
								"%s:%d: direct write to gcp.Service.d in %s (gcp.Service deps may be set only by pkg/hub/gcp/gcp_service_deps.go:New)",
								displayPath, pos.Line, where,
							))
						}
					}
				case *ast.SelectorExpr:
					if node.Sel != nil {
						seenSelIdents[node.Sel] = true
						if node.Sel.Name == "newGCPService" {
							checkGCPNewAliasRef(fset, displayPath, enclosing, node.Sel, &violations, observed)
						} else if node.Sel.Name == "New" {
							if x, ok := node.X.(*ast.Ident); ok && gcpAliases[x.Name] {
								checkGCPNewRef(fset, displayPath, enclosing, node.Sel, &violations, observed)
							}
						}
					}
				case *ast.Ident:
					if declIdents[node] || seenSelIdents[node] {
						return true
					}
					if node.Name == "newGCPService" {
						checkGCPNewAliasRef(fset, displayPath, enclosing, node, &violations, observed)
					} else if (pkgDir == "pkg/hub/gcp" || dotImported) && node.Name == "New" {
						checkGCPNewRef(fset, displayPath, enclosing, node, &violations, observed)
					}
				}
				return true
			})
		}

		return nil
	})
	if err != nil {
		return nil, nil, filesScanned, err
	}

	if len(requiredMethods) == 0 {
		violations = append(violations, "Deps interface declaration with >=1 method not found in pkg/hub/gcp/gcp_service_deps.go")
		return violations, observed, filesScanned, nil
	}

	// (a) Check gcp.Deps implementers across all non-test named types.
	var hubImpls []string
	for pkgDir, inv := range byPkg {
		typeNames := make(map[string]bool)
		for tn := range inv.declAt {
			typeNames[tn] = true
		}
		for tn := range inv.methods {
			typeNames[tn] = true
		}
		for tn := range typeNames {
			if !inv.hasAllMethods(tn, requiredMethods) {
				continue
			}
			if pkgDir == "pkg/hub" {
				hubImpls = append(hubImpls, tn)
				if tn == "gcpDeps" && inv.declAt[tn] != "pkg/hub/deps_gcp.go" {
					violations = append(violations, fmt.Sprintf(
						"gcpDeps declared in %s instead of pkg/hub/deps_gcp.go",
						inv.declAt[tn],
					))
				}
				continue
			}
			violations = append(violations, fmt.Sprintf(
				"gcp.Deps implemented outside pkg/hub by %s:%s (%s)",
				pkgDir, tn, inv.declAt[tn],
			))
		}
	}
	sort.Strings(hubImpls)
	if len(hubImpls) != 1 || hubImpls[0] != "gcpDeps" {
		violations = append(violations, fmt.Sprintf(
			"gcp.Deps must have exactly one pkg/hub implementer (gcpDeps in pkg/hub/deps_gcp.go), found %v",
			hubImpls,
		))
	}

	return violations, observed, filesScanned, nil
}

// gcpGuardHasElidedGCPServiceLit reports whether cl is a slice, array, map, or
// anonymous-struct composite literal whose element/value/field type is
// gcp.Service (or *gcp.Service / gcpService) and contains an elided (untyped)
// nested composite literal element.
func gcpGuardHasElidedGCPServiceLit(cl *ast.CompositeLit, pkgDir string, gcpAliases map[string]bool, dotImported bool) bool {
	if cl == nil || cl.Type == nil {
		return false
	}
	containsElided := func(elts []ast.Expr) bool {
		for _, elt := range elts {
			val := elt
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				val = kv.Value
			}
			if u, ok := val.(*ast.UnaryExpr); ok && u.Op == token.AND {
				val = u.X
			}
			if inner, ok := val.(*ast.CompositeLit); ok && inner.Type == nil {
				return true
			}
		}
		return false
	}
	switch t := cl.Type.(type) {
	case *ast.ArrayType:
		if gcpGuardIsGCPServiceType(t.Elt, pkgDir, gcpAliases, dotImported) {
			return containsElided(cl.Elts)
		}
	case *ast.MapType:
		if gcpGuardIsGCPServiceType(t.Value, pkgDir, gcpAliases, dotImported) {
			return containsElided(cl.Elts)
		}
	case *ast.StructType:
		if t.Fields == nil {
			return false
		}
		for _, f := range t.Fields.List {
			if gcpGuardIsGCPServiceType(f.Type, pkgDir, gcpAliases, dotImported) {
				return containsElided(cl.Elts)
			}
		}
	}
	return false
}

// gcpGuardLocalServiceVars collects, per top-level declaration, the local names
// (receivers, parameters, and local variables) known to hold a gcp.Service or
// *gcp.Service value so direct writes to their .d field are caught.
func gcpGuardLocalServiceVars(decl ast.Decl, pkgDir string, gcpAliases map[string]bool, dotImported bool) map[string]bool {
	vars := map[string]bool{}
	addFields := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, f := range fl.List {
			if gcpGuardIsGCPServiceType(f.Type, pkgDir, gcpAliases, dotImported) {
				for _, n := range f.Names {
					vars[n.Name] = true
				}
			}
		}
	}
	for pass := 0; pass < 2; pass++ {
		ast.Inspect(decl, func(n ast.Node) bool {
			switch t := n.(type) {
			case *ast.FuncDecl:
				addFields(t.Recv)
				addFields(t.Type.Params)
			case *ast.FuncLit:
				addFields(t.Type.Params)
			case *ast.AssignStmt:
				if len(t.Lhs) != len(t.Rhs) {
					return true
				}
				for i, lhs := range t.Lhs {
					id, ok := lhs.(*ast.Ident)
					if !ok {
						continue
					}
					if gcpGuardIsGCPServiceSource(t.Rhs[i], vars, pkgDir, gcpAliases, dotImported) {
						vars[id.Name] = true
					}
				}
			case *ast.ValueSpec:
				for i, id := range t.Names {
					if gcpGuardIsGCPServiceType(t.Type, pkgDir, gcpAliases, dotImported) {
						vars[id.Name] = true
					}
					if i < len(t.Values) && gcpGuardIsGCPServiceSource(t.Values[i], vars, pkgDir, gcpAliases, dotImported) {
						vars[id.Name] = true
					}
				}
			}
			return true
		})
	}
	return vars
}

func gcpGuardIsGCPServiceSource(e ast.Expr, vars map[string]bool, pkgDir string, gcpAliases map[string]bool, dotImported bool) bool {
	switch t := e.(type) {
	case *ast.UnaryExpr:
		return gcpGuardIsGCPServiceSource(t.X, vars, pkgDir, gcpAliases, dotImported)
	case *ast.ParenExpr:
		return gcpGuardIsGCPServiceSource(t.X, vars, pkgDir, gcpAliases, dotImported)
	case *ast.CompositeLit:
		return gcpGuardIsGCPServiceType(t.Type, pkgDir, gcpAliases, dotImported)
	case *ast.Ident:
		return vars[t.Name]
	case *ast.CallExpr:
		switch f := t.Fun.(type) {
		case *ast.Ident:
			if f.Name == "new" && len(t.Args) == 1 && gcpGuardIsGCPServiceType(t.Args[0], pkgDir, gcpAliases, dotImported) {
				return true
			}
			return f.Name == "newGCPService" || f.Name == "gcpSvc" || ((pkgDir == "pkg/hub/gcp" || dotImported) && f.Name == "New")
		case *ast.SelectorExpr:
			if f.Sel != nil {
				if f.Sel.Name == "newGCPService" || f.Sel.Name == "gcpSvc" {
					return true
				}
				if f.Sel.Name == "New" {
					if x, ok := f.X.(*ast.Ident); ok && gcpAliases[x.Name] {
						return true
					}
				}
			}
		}
	}
	return false
}

func gcpGuardLooksLikeGCPService(x ast.Expr, vars map[string]bool, pkgDir string, gcpAliases map[string]bool, dotImported bool) bool {
	switch t := x.(type) {
	case *ast.Ident:
		return vars[t.Name]
	case *ast.ParenExpr:
		return gcpGuardLooksLikeGCPService(t.X, vars, pkgDir, gcpAliases, dotImported)
	case *ast.StarExpr:
		return gcpGuardLooksLikeGCPService(t.X, vars, pkgDir, gcpAliases, dotImported)
	case *ast.CallExpr:
		return gcpGuardIsGCPServiceSource(t, vars, pkgDir, gcpAliases, dotImported)
	}
	return false
}

func checkGCPNewAliasRef(
	fset *token.FileSet,
	displayPath, enclosing string,
	ident *ast.Ident,
	violations *[]string,
	observed map[string]int,
) {
	if displayPath == "pkg/hub/deps_gcp.go" && enclosing == "(*Server).gcpSvc" {
		observed["newGCPService@"+displayPath+":"+enclosing]++
		return
	}
	pos := fset.Position(ident.Pos())
	where := enclosing
	if where == "" {
		where = "package-level declaration"
	}
	*violations = append(*violations, fmt.Sprintf(
		"%s:%d: newGCPService referenced in %s (only pkg/hub/deps_gcp.go:(*Server).gcpSvc is permitted)",
		displayPath, pos.Line, where,
	))
}

func checkGCPNewRef(
	fset *token.FileSet,
	displayPath, enclosing string,
	ident *ast.Ident,
	violations *[]string,
	observed map[string]int,
) {
	if (displayPath == "pkg/hub/zz_alias_gcp.go" && enclosing == "newGCPService") ||
		(displayPath == "pkg/hub/deps_gcp.go" && enclosing == "(*Server).gcpSvc") {
		observed["gcp.New@"+displayPath+":"+enclosing]++
		return
	}
	pos := fset.Position(ident.Pos())
	where := enclosing
	if where == "" {
		where = "package-level declaration"
	}
	*violations = append(*violations, fmt.Sprintf(
		"%s:%d: gcp.New referenced in %s (only pkg/hub/zz_alias_gcp.go:newGCPService or pkg/hub/deps_gcp.go:(*Server).gcpSvc is permitted)",
		displayPath, pos.Line, where,
	))
}

// gcpGuardReturnsOnlyEmptyBaseDeps reports whether fn has a single-statement
// body `return baseDeps{}` with no fields and no other statements.
func gcpGuardReturnsOnlyEmptyBaseDeps(fn *ast.FuncDecl) bool {
	if fn == nil || fn.Body == nil || len(fn.Body.List) != 1 {
		return false
	}
	ret, ok := fn.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return false
	}
	lit, ok := ret.Results[0].(*ast.CompositeLit)
	if !ok || len(lit.Elts) != 0 {
		return false
	}
	id, ok := lit.Type.(*ast.Ident)
	return ok && id.Name == "baseDeps"
}

func gcpGuardEmbeddedName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return gcpGuardEmbeddedName(t.X)
	case *ast.SelectorExpr:
		if t.Sel != nil {
			return "sel:" + t.Sel.Name
		}
		return ""
	default:
		return gcpGuardExprTypeName(expr)
	}
}

func gcpGuardExprTypeName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return gcpGuardExprTypeName(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.SelectorExpr:
		if t.Sel != nil {
			return t.Sel.Name
		}
		return ""
	case *ast.IndexExpr:
		return gcpGuardExprTypeName(t.X)
	case *ast.IndexListExpr:
		return gcpGuardExprTypeName(t.X)
	default:
		return ""
	}
}

func gcpGuardFormatFuncDecl(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	return "(" + gcpGuardFormatRecvType(fn.Recv.List[0].Type) + ")." + fn.Name.Name
}

func gcpGuardFormatRecvType(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return "*" + gcpGuardFormatRecvType(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr:
		return gcpGuardFormatRecvType(t.X)
	case *ast.IndexListExpr:
		return gcpGuardFormatRecvType(t.X)
	default:
		return "?"
	}
}

func gcpGuardFindRepoRoot(t *testing.T) string {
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
