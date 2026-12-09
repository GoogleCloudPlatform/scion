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

// TestSchedulerDepsGuard enforces the schedulerService / schedulerServiceDeps
// seam invariants across the entire module via a fast AST scan (modelled on
// gcp_deps_guard_test.go):
//
//   - (a) schedulerServiceDeps (declared in pkg/hub/scheduler_service_deps.go)
//     has schedulerDeps in pkg/hub/deps_scheduler.go as its sole non-test
//     implementation across the module (including transitive struct/interface
//     embedding).
//   - (b) newSchedulerService is declared only in
//     pkg/hub/scheduler_service_deps.go and referenced in non-test code
//     exclusively by (*Server).schedSvc in pkg/hub/deps_scheduler.go. Direct
//     schedulerService{...} composite literals (including elided literals inside
//     slice/array/map/struct containers), type aliases/definitions wrapping
//     schedulerService, struct embeddings of schedulerService, and direct writes
//     to the unexported .d field on schedulerService values are forbidden
//     outside pkg/hub/scheduler_service_deps.go:newSchedulerService.
//   - (c) schedulerDeps.Callers (and schedulerDeps.Classifier if declared) in
//     pkg/hub/deps_scheduler.go must return baseDeps{} and nothing else (design
//     §3.3.1), so schedulerService always uses hub's exact caller/identity
//     classification.
func TestSchedulerDepsGuard(t *testing.T) {
	root := schedGuardFindRepoRoot(t)

	violations, observed, filesScanned, err := scanTreeForSchedulerDepsGuard(root)
	if err != nil {
		t.Fatalf("scanning repository from %s: %v", root, err)
	}
	if filesScanned == 0 {
		t.Fatal("scheduler deps guard scanned 0 production .go files")
	}

	for _, key := range []string{
		"newSchedulerService@pkg/hub/deps_scheduler.go:(*Server).schedSvc",
		"schedulerServiceLit@pkg/hub/scheduler_service_deps.go:newSchedulerService",
		"baseDepsReturn@pkg/hub/deps_scheduler.go:(schedulerDeps).Callers",
	} {
		if observed[key] == 0 {
			violations = append(violations, "expected scheduler deps guard to observe "+key+", found 0")
		}
	}

	if len(violations) > 0 {
		sort.Strings(violations)
		t.Fatalf("scheduler deps guard violations:\n%s", strings.Join(violations, "\n"))
	}

	t.Run("self_test", func(t *testing.T) {
		validBase := map[string]string{
			"pkg/hub/scheduler/scheduler_service_deps.go": `package hub
type schedulerServiceDeps interface {
	Store() any
	Callers() any
	AuthorizeScheduledEventRow() bool
	NewExecRevealer() any
}
type schedulerService struct { d schedulerServiceDeps }
func newSchedulerService(d schedulerServiceDeps) schedulerService { return schedulerService{d: d} }
`,
			"pkg/hub/deps_scheduler.go": `package hub
type schedulerDeps struct { s *Server }
var _ schedulerServiceDeps = schedulerDeps{}
func (d schedulerDeps) Store() any { return nil }
func (d schedulerDeps) Callers() any { return baseDeps{} }
func (d schedulerDeps) AuthorizeScheduledEventRow() bool { return false }
func (d schedulerDeps) NewExecRevealer() any { return nil }
func (s *Server) schedSvc() schedulerService { return newSchedulerService(schedulerDeps{s: s}) }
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
				name: "a_planted_second_implementer_in_hub",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_sched_deps.go": `package hub
type rogueSchedDeps struct{}
func (rogueSchedDeps) Store() any { return nil }
func (rogueSchedDeps) Callers() any { return baseDeps{} }
func (rogueSchedDeps) AuthorizeScheduledEventRow() bool { return true }
func (rogueSchedDeps) NewExecRevealer() any { return nil }
`,
				}),
				wantErr: true,
			},
			{
				name: "a_planted_second_implementer_outside_hub",
				files: withOverlay(map[string]string{
					"pkg/other/rogue_sched_deps.go": `package other
type rogueSchedDeps struct{}
func (rogueSchedDeps) Store() any { return nil }
func (rogueSchedDeps) Callers() any { return nil }
func (rogueSchedDeps) AuthorizeScheduledEventRow() bool { return true }
func (rogueSchedDeps) NewExecRevealer() any { return nil }
`,
				}),
				wantErr: true,
			},
			{
				name: "a_planted_second_implementer_via_embedding",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_embed.go": `package hub
type rogueEmbed struct{ schedulerDeps }
`,
				}),
				wantErr: true,
			},
			{
				name: "a_planted_second_implementer_via_iface_embedding",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_iface_embed.go": `package hub
type rogueIfaceEmbed struct{ schedulerServiceDeps }
`,
				}),
				wantErr: true,
			},
			{
				name: "b_planted_second_constructor_caller_in_hub",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_caller.go": `package hub
func rogue() schedulerService { return newSchedulerService(nil) }
`,
				}),
				wantErr: true,
			},
			{
				name: "b_planted_constructor_func_value_leak",
				files: withOverlay(map[string]string{
					"pkg/hub/deps_scheduler.go": validBase["pkg/hub/deps_scheduler.go"] + "\nvar leaked = newSchedulerService\n",
				}),
				wantErr: true,
			},
			{
				name: "b_planted_direct_struct_literal_outside_constructor",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_lit.go": `package hub
func rogue() schedulerService { return schedulerService{d: nil} }
`,
				}),
				wantErr: true,
			},
			{
				name: "b_planted_field_write_on_zero_value",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_write_zero.go": `package hub
func rogue(d schedulerServiceDeps) schedulerService {
	var svc schedulerService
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
					"pkg/hub/rogue_write_new.go": `package hub
func rogue(d schedulerServiceDeps) *schedulerService {
	svc := new(schedulerService)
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
					"pkg/hub/rogue_write_recv.go": `package hub
func (svc *schedulerService) rogue(d schedulerServiceDeps) {
	svc.d = d
}
`,
				}),
				wantErr: true,
			},
			{
				name: "b_planted_type_alias_to_scheduler_service",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_alias.go": `package hub
type aliasSchedSvc = schedulerService
func rogue() schedulerService { return aliasSchedSvc{} }
`,
				}),
				wantErr: true,
			},
			{
				name: "b_planted_defined_type_wrapping_scheduler_service",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_def.go": `package hub
type defSchedSvc schedulerService
`,
				}),
				wantErr: true,
			},
			{
				name: "b_planted_struct_embedding_scheduler_service",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_embed_svc.go": `package hub
type embedSchedSvc struct{ schedulerService }
`,
				}),
				wantErr: true,
			},
			{
				name: "b_planted_elided_slice_composite_literal",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_slice_lit.go": `package hub
func rogue() schedulerService {
	return []schedulerService{{}}[0]
}
`,
				}),
				wantErr: true,
			},
			{
				name: "b_planted_elided_map_composite_literal",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_map_lit.go": `package hub
func rogue() schedulerService {
	return map[string]schedulerService{"k": {}}["k"]
}
`,
				}),
				wantErr: true,
			},
			{
				name: "c_planted_callers_returns_nil",
				files: withOverlay(map[string]string{
					"pkg/hub/deps_scheduler.go": strings.Replace(validBase["pkg/hub/deps_scheduler.go"], "return baseDeps{}", "return nil", 1),
				}),
				wantErr: true,
			},
			{
				name: "c_planted_callers_returns_custom_struct",
				files: withOverlay(map[string]string{
					"pkg/hub/deps_scheduler.go": strings.Replace(validBase["pkg/hub/deps_scheduler.go"], "return baseDeps{}", "return customCallers{}", 1),
				}),
				wantErr: true,
			},
			{
				name: "c_planted_callers_returns_non_empty_base_deps",
				files: withOverlay(map[string]string{
					"pkg/hub/deps_scheduler.go": strings.Replace(validBase["pkg/hub/deps_scheduler.go"], "return baseDeps{}", "return baseDeps{s: d.s}", 1),
				}),
				wantErr: true,
			},
			{
				name: "c_planted_classifier_returns_non_base_deps",
				files: withOverlay(map[string]string{
					"pkg/hub/deps_scheduler.go": validBase["pkg/hub/deps_scheduler.go"] + "\nfunc (d schedulerDeps) Classifier() any { return nil }\n",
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
				got, _, scanned, err := scanTreeForSchedulerDepsGuard(tmp)
				if err != nil {
					t.Fatalf("scan synthetic tree: %v", err)
				}
				if scanned == 0 {
					t.Fatal("synthetic tree scanned 0 files")
				}
				if tc.wantErr && len(got) == 0 {
					t.Fatalf("expected scheduler deps guard violation for %s, got none", tc.name)
				}
				if !tc.wantErr && len(got) > 0 {
					t.Fatalf("expected no scheduler deps guard violations for %s, got:\n%s", tc.name, strings.Join(got, "\n"))
				}
			})
		}
	})
}

type schedGuardPkgInventory struct {
	pkgDir       string
	methods      map[string]map[string]bool
	embeds       map[string][]string
	declAt       map[string]string
	ifaceMethods map[string][]string
}

func (inv *schedGuardPkgInventory) hasMethod(typeName, method string, visited map[string]bool, crossPkgMethods []string) bool {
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
		if emb == "schedulerServiceDeps" && inv.pkgDir == "pkg/hub" {
			for _, m := range crossPkgMethods {
				if m == method {
					return true
				}
			}
			continue
		}
		if sel, ok := strings.CutPrefix(emb, "sel:"); ok {
			if sel == "schedulerServiceDeps" {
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

func (inv *schedGuardPkgInventory) hasAllMethods(typeName string, required []string) bool {
	for _, m := range required {
		if !inv.hasMethod(typeName, m, map[string]bool{}, required) {
			return false
		}
	}
	return true
}

func schedGuardIsServiceType(expr ast.Expr) bool {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return schedGuardIsServiceType(t.X)
	case *ast.Ident:
		return t.Name == "schedulerService"
	case *ast.SelectorExpr:
		return t.Sel != nil && t.Sel.Name == "schedulerService"
	case *ast.IndexExpr:
		return schedGuardIsServiceType(t.X)
	case *ast.IndexListExpr:
		return schedGuardIsServiceType(t.X)
	default:
		return false
	}
}

func scanTreeForSchedulerDepsGuard(root string) ([]string, map[string]int, int, error) {
	var violations []string
	observed := make(map[string]int)
	filesScanned := 0
	byPkg := make(map[string]*schedGuardPkgInventory)
	var requiredMethods []string

	getPkg := func(dir string) *schedGuardPkgInventory {
		if inv, ok := byPkg[dir]; ok {
			return inv
		}
		inv := &schedGuardPkgInventory{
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

		inv := getPkg(pkgDir)

		for _, decl := range file.Decls {
			enclosing := ""
			declIdents := make(map[*ast.Ident]bool)

			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Name != nil {
					declIdents[d.Name] = true
					enclosing = schedGuardFormatFuncDecl(d)
					if d.Recv != nil && len(d.Recv.List) == 1 {
						recvName := schedGuardExprTypeName(d.Recv.List[0].Type)
						if recvName != "" {
							if inv.methods[recvName] == nil {
								inv.methods[recvName] = make(map[string]bool)
							}
							inv.methods[recvName][d.Name.Name] = true
						}
						if displayPath == "pkg/hub/deps_scheduler.go" && recvName == "schedulerDeps" &&
							(d.Name.Name == "Callers" || d.Name.Name == "Classifier") {
							if schedGuardReturnsOnlyEmptyBaseDeps(d) {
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
					if d.Name.Name == "newSchedulerService" && displayPath != "pkg/hub/scheduler/scheduler_service_deps.go" {
						pos := fset.Position(d.Name.Pos())
						violations = append(violations, fmt.Sprintf(
							"%s:%d: newSchedulerService declared outside pkg/hub/scheduler_service_deps.go",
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
						if schedGuardIsServiceType(ts.Type) && displayPath != "pkg/hub/scheduler/scheduler_service_deps.go" {
							pos := fset.Position(ts.Pos())
							violations = append(violations, fmt.Sprintf(
								"%s:%d: type %s wraps or aliases schedulerService outside pkg/hub/scheduler_service_deps.go",
								displayPath, pos.Line, ts.Name.Name,
							))
						}
						if it, isIface := ts.Type.(*ast.InterfaceType); isIface {
							if it.Methods != nil {
								for _, m := range it.Methods.List {
									if len(m.Names) > 0 {
										for _, n := range m.Names {
											inv.ifaceMethods[ts.Name.Name] = append(inv.ifaceMethods[ts.Name.Name], n.Name)
											if displayPath == "pkg/hub/scheduler/scheduler_service_deps.go" && ts.Name.Name == "schedulerServiceDeps" {
												requiredMethods = append(requiredMethods, n.Name)
											}
										}
										continue
									}
									if emb := schedGuardEmbeddedName(m.Type); emb != "" {
										inv.embeds[ts.Name.Name] = append(inv.embeds[ts.Name.Name], emb)
									}
								}
							}
							continue
						}
						inv.declAt[ts.Name.Name] = displayPath
						if st, ok := ts.Type.(*ast.StructType); ok && st.Fields != nil {
							for _, field := range st.Fields.List {
								if len(field.Names) != 0 {
									continue
								}
								if schedGuardIsServiceType(field.Type) && displayPath != "pkg/hub/scheduler/scheduler_service_deps.go" {
									pos := fset.Position(field.Pos())
									violations = append(violations, fmt.Sprintf(
										"%s:%d: struct %s embeds schedulerService outside pkg/hub/scheduler_service_deps.go",
										displayPath, pos.Line, ts.Name.Name,
									))
								}
								if emb := schedGuardEmbeddedName(field.Type); emb != "" {
									inv.embeds[ts.Name.Name] = append(inv.embeds[ts.Name.Name], emb)
								}
							}
						}
					}
				}
			}

			schedSvcVars := schedGuardLocalServiceVars(decl)
			seenSelIdents := make(map[*ast.Ident]bool)
			ast.Inspect(decl, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.CompositeLit:
					if schedGuardIsServiceType(node.Type) {
						if displayPath == "pkg/hub/scheduler/scheduler_service_deps.go" && enclosing == "newSchedulerService" {
							observed["schedulerServiceLit@"+displayPath+":"+enclosing]++
						} else {
							pos := fset.Position(node.Pos())
							where := enclosing
							if where == "" {
								where = "package-level declaration"
							}
							violations = append(violations, fmt.Sprintf(
								"%s:%d: schedulerService composite literal in %s (only pkg/hub/scheduler_service_deps.go:newSchedulerService may construct schedulerService)",
								displayPath, pos.Line, where,
							))
						}
					} else if schedGuardHasElidedServiceLit(node) {
						pos := fset.Position(node.Pos())
						where := enclosing
						if where == "" {
							where = "package-level declaration"
						}
						violations = append(violations, fmt.Sprintf(
							"%s:%d: elided schedulerService composite literal in %s (only pkg/hub/scheduler_service_deps.go:newSchedulerService may construct schedulerService)",
							displayPath, pos.Line, where,
						))
					}
				case *ast.AssignStmt:
					for _, lhs := range node.Lhs {
						sel, ok := lhs.(*ast.SelectorExpr)
						if !ok || sel.Sel == nil || sel.Sel.Name != "d" {
							continue
						}
						if schedGuardLooksLikeService(sel.X, schedSvcVars) {
							if displayPath == "pkg/hub/scheduler/scheduler_service_deps.go" && enclosing == "newSchedulerService" {
								continue
							}
							pos := fset.Position(sel.Pos())
							where := enclosing
							if where == "" {
								where = "package-level declaration"
							}
							violations = append(violations, fmt.Sprintf(
								"%s:%d: direct write to schedulerService.d in %s (schedulerService deps may be set only by pkg/hub/scheduler_service_deps.go:newSchedulerService)",
								displayPath, pos.Line, where,
							))
						}
					}
				case *ast.SelectorExpr:
					if node.Sel != nil {
						seenSelIdents[node.Sel] = true
						if node.Sel.Name == "newSchedulerService" {
							checkSchedNewRef(fset, displayPath, enclosing, node.Sel, &violations, observed)
						}
					}
				case *ast.Ident:
					if declIdents[node] || seenSelIdents[node] {
						return true
					}
					if node.Name == "newSchedulerService" {
						checkSchedNewRef(fset, displayPath, enclosing, node, &violations, observed)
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
		violations = append(violations, "schedulerServiceDeps interface declaration with >=1 method not found in pkg/hub/scheduler_service_deps.go")
		return violations, observed, filesScanned, nil
	}

	// (a) Check schedulerServiceDeps implementers across all non-test named types.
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
				if tn == "schedulerDeps" && inv.declAt[tn] != "pkg/hub/deps_scheduler.go" {
					violations = append(violations, fmt.Sprintf(
						"schedulerDeps declared in %s instead of pkg/hub/deps_scheduler.go",
						inv.declAt[tn],
					))
				}
				continue
			}
			violations = append(violations, fmt.Sprintf(
				"schedulerServiceDeps implemented outside pkg/hub by %s:%s (%s)",
				pkgDir, tn, inv.declAt[tn],
			))
		}
	}
	sort.Strings(hubImpls)
	if len(hubImpls) != 1 || hubImpls[0] != "schedulerDeps" {
		violations = append(violations, fmt.Sprintf(
			"schedulerServiceDeps must have exactly one pkg/hub implementer (schedulerDeps in pkg/hub/deps_scheduler.go), found %v",
			hubImpls,
		))
	}

	return violations, observed, filesScanned, nil
}

// schedGuardHasElidedServiceLit reports whether cl is a slice, array, map, or
// anonymous-struct composite literal whose element/value/field type is
// schedulerService (or *schedulerService) and contains an elided (untyped)
// nested composite literal element.
func schedGuardHasElidedServiceLit(cl *ast.CompositeLit) bool {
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
		if schedGuardIsServiceType(t.Elt) {
			return containsElided(cl.Elts)
		}
	case *ast.MapType:
		if schedGuardIsServiceType(t.Value) {
			return containsElided(cl.Elts)
		}
	case *ast.StructType:
		if t.Fields == nil {
			return false
		}
		for _, f := range t.Fields.List {
			if schedGuardIsServiceType(f.Type) {
				return containsElided(cl.Elts)
			}
		}
	}
	return false
}

// schedGuardLocalServiceVars collects, per top-level declaration, the local
// names (receivers, parameters, and local variables) known to hold a
// schedulerService or *schedulerService value so direct writes to their .d
// field are caught.
func schedGuardLocalServiceVars(decl ast.Decl) map[string]bool {
	vars := map[string]bool{}
	addFields := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, f := range fl.List {
			if schedGuardIsServiceType(f.Type) {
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
					if schedGuardIsServiceSource(t.Rhs[i], vars) {
						vars[id.Name] = true
					}
				}
			case *ast.ValueSpec:
				for i, id := range t.Names {
					if schedGuardIsServiceType(t.Type) {
						vars[id.Name] = true
					}
					if i < len(t.Values) && schedGuardIsServiceSource(t.Values[i], vars) {
						vars[id.Name] = true
					}
				}
			}
			return true
		})
	}
	return vars
}

func schedGuardIsServiceSource(e ast.Expr, vars map[string]bool) bool {
	switch t := e.(type) {
	case *ast.UnaryExpr:
		return schedGuardIsServiceSource(t.X, vars)
	case *ast.ParenExpr:
		return schedGuardIsServiceSource(t.X, vars)
	case *ast.CompositeLit:
		return schedGuardIsServiceType(t.Type)
	case *ast.Ident:
		return vars[t.Name]
	case *ast.CallExpr:
		switch f := t.Fun.(type) {
		case *ast.Ident:
			if f.Name == "new" && len(t.Args) == 1 && schedGuardIsServiceType(t.Args[0]) {
				return true
			}
			return f.Name == "newSchedulerService" || f.Name == "schedSvc"
		case *ast.SelectorExpr:
			if f.Sel != nil && (f.Sel.Name == "newSchedulerService" || f.Sel.Name == "schedSvc") {
				return true
			}
		}
	}
	return false
}

func schedGuardLooksLikeService(x ast.Expr, vars map[string]bool) bool {
	switch t := x.(type) {
	case *ast.Ident:
		return vars[t.Name]
	case *ast.ParenExpr:
		return schedGuardLooksLikeService(t.X, vars)
	case *ast.StarExpr:
		return schedGuardLooksLikeService(t.X, vars)
	case *ast.CallExpr:
		return schedGuardIsServiceSource(t, vars)
	}
	return false
}

func checkSchedNewRef(
	fset *token.FileSet,
	displayPath, enclosing string,
	ident *ast.Ident,
	violations *[]string,
	observed map[string]int,
) {
	if displayPath == "pkg/hub/deps_scheduler.go" && enclosing == "(*Server).schedSvc" {
		observed["newSchedulerService@"+displayPath+":"+enclosing]++
		return
	}
	pos := fset.Position(ident.Pos())
	where := enclosing
	if where == "" {
		where = "package-level declaration"
	}
	*violations = append(*violations, fmt.Sprintf(
		"%s:%d: newSchedulerService referenced in %s (only pkg/hub/deps_scheduler.go:(*Server).schedSvc is permitted)",
		displayPath, pos.Line, where,
	))
}

// schedGuardReturnsOnlyEmptyBaseDeps reports whether fn has a single-statement
// body `return baseDeps{}` with no fields and no other statements.
func schedGuardReturnsOnlyEmptyBaseDeps(fn *ast.FuncDecl) bool {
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

func schedGuardEmbeddedName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return schedGuardEmbeddedName(t.X)
	case *ast.SelectorExpr:
		if t.Sel != nil {
			return "sel:" + t.Sel.Name
		}
		return ""
	default:
		return schedGuardExprTypeName(expr)
	}
}

func schedGuardExprTypeName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return schedGuardExprTypeName(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.SelectorExpr:
		if t.Sel != nil {
			return t.Sel.Name
		}
		return ""
	case *ast.IndexExpr:
		return schedGuardExprTypeName(t.X)
	case *ast.IndexListExpr:
		return schedGuardExprTypeName(t.X)
	default:
		return ""
	}
}

func schedGuardFormatFuncDecl(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	return "(" + schedGuardFormatRecvType(fn.Recv.List[0].Type) + ")." + fn.Name.Name
}

func schedGuardFormatRecvType(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return "*" + schedGuardFormatRecvType(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr:
		return schedGuardFormatRecvType(t.X)
	case *ast.IndexListExpr:
		return schedGuardFormatRecvType(t.X)
	default:
		return "?"
	}
}

func schedGuardFindRepoRoot(t *testing.T) string {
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
