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

// seamCallerSite identifies one exact (repo-relative file, enclosing function)
// pair allowed to call or reference a guarded seam symbol in non-test code.
type seamCallerSite struct {
	file string
	fn   string
}

// authzSeamsConstructorAllowed pins the sole non-test caller of
// newAuthzServiceWithSeams (authz.New at A3-p4) to hub's newAuthzServiceWith
// (sec-review-3 C1).
var authzSeamsConstructorAllowed = []seamCallerSite{
	{file: "pkg/hub/deps_base.go", fn: "newAuthzServiceWith"},
}

// authzAgentIdentitiesCallSites pins every non-test call/reference to
// hubdeps.AgentIdentities methods (StoredAgent, AgentToken) and their
// *AuthzService seam forwarders (storedAgent, agentTokenIdentity) across the
// entire module (design §3.3.3–§3.3.4).
var authzAgentIdentitiesCallSites = map[string][]seamCallerSite{
	"StoredAgent": {
		{file: "pkg/hub/authz.go", fn: "(*AuthzService).storedAgent"},
	},
	"AgentToken": {
		{file: "pkg/hub/authz.go", fn: "(*AuthzService).agentTokenIdentity"},
	},
	"storedAgent": {
		{file: "pkg/hub/authz_delivery_credential.go", fn: "(*AuthzService).newHubDeliveryIdentity"},
		{file: "pkg/hub/authz_resource_parent_ceiling.go", fn: "(*AuthzService).decideStoredAgentServiceAccountUse"},
		{file: "pkg/hub/authz_delivery_census.go", fn: "(*AuthzService).runtimeReadCensusRow"},
		{file: "pkg/hub/authz_owner_material_chain.go", fn: "(*ownerChainCheck).sharedChainWithheld"},
	},
	"agentTokenIdentity": {
		{file: "pkg/hub/authz_resource_parent_ceiling.go", fn: "(*AuthzService).parentCeilingSourceIdentity"},
		{file: "pkg/hub/authz_delivery_census.go", fn: "(*AuthzService).launchDeliveryUATFacts"},
	},
}

// TestAuthzSeamsGuard_C1 enforces sec-review-3 C1 across the entire module via
// a fast AST scan (name + method-set approximation with transitive same-package
// struct embedding resolution, design §3.3.4 & §8 Q5):
//
//   - (a) newAuthzServiceWithSeams (authz.New at A3-p4) is referenced in
//     non-test code exclusively by pkg/hub/deps_base.go:newAuthzServiceWith.
//   - (b) Exactly one non-test type implements each of
//     hubdeps.IdentityClassifier ({Contexts, LegacyPreSplitAgentJWT, EffectSource})
//     and hubdeps.AgentIdentities ({StoredAgent, AgentToken}), declared in
//     pkg/hub (baseDeps). For hubdeps.Attestor ({AncestryIsHubAttested}),
//     exactly one production type implements it in pkg/hub (baseDeps), plus
//     the single testsupport double FakeAttestor in pkg/hub/internal/hubtest
//     (enforced non-prod-importable by dag.txt and hubtest/no_hub_import_test.go).
//   - (c) AgentIdentities methods (StoredAgent, AgentToken) and their authz
//     forwarders (storedAgent, agentTokenIdentity) are referenced in non-test
//     code only from the allow-listed authz functions and hub's deps_base.go.
//   - (d) hack/delivery-census does not import an authz package.
func TestAuthzSeamsGuard_C1(t *testing.T) {
	root := c1FindRepoRoot(t)

	violations, observed, filesScanned, err := scanTreeForAuthzSeamsC1(root)
	if err != nil {
		t.Fatalf("scanning repository from %s: %v", root, err)
	}
	if filesScanned == 0 {
		t.Fatal("C1 guard scanned 0 production .go files")
	}

	// Verify every allow-listed site was actually observed so a renamed
	// function or broken walk fails loudly instead of passing vacuously.
	for _, site := range authzSeamsConstructorAllowed {
		key := "newAuthzServiceWithSeams@" + site.file + ":" + site.fn
		if observed[key] == 0 {
			violations = append(violations, fmt.Sprintf(
				"expected at least one production reference to newAuthzServiceWithSeams in %s (%s), found 0",
				site.file, site.fn,
			))
		}
	}
	for sym, sites := range authzAgentIdentitiesCallSites {
		for _, site := range sites {
			key := sym + "@" + site.file + ":" + site.fn
			if observed[key] == 0 {
				violations = append(violations, fmt.Sprintf(
					"expected at least one production reference to %s in %s (%s), found 0",
					sym, site.file, site.fn,
				))
			}
		}
	}

	if len(violations) > 0 {
		sort.Strings(violations)
		t.Fatalf("C1 authz seams guard violations:\n%s", strings.Join(violations, "\n"))
	}

	t.Run("self_test", func(t *testing.T) {
		validBase := map[string]string{
			"pkg/hub/authz.go": `package hub
func newAuthzServiceWithSeams() {}
func (a *AuthzService) storedAgent() { _ = a.ids.StoredAgent(nil) }
func (a *AuthzService) agentTokenIdentity() { _ = a.ids.AgentToken("", "", nil, nil) }
`,
			"pkg/hub/deps_base.go": `package hub
type baseDeps struct{}
func (baseDeps) AncestryIsHubAttested(id any) bool { return false }
func (baseDeps) Contexts(id any) (any, any, bool) { return nil, nil, false }
func (baseDeps) LegacyPreSplitAgentJWT(id any) bool { return false }
func (baseDeps) EffectSource(id any) (int, string) { return 0, "" }
func (baseDeps) StoredAgent(a any) any { return nil }
func (baseDeps) AgentToken(s, p string, a, sc any) any { return nil }
func newAuthzServiceWith() { newAuthzServiceWithSeams() }
`,
			"pkg/hub/internal/hubtest/hubtest.go": `package hubtest
type FakeAttestor struct{}
func (*FakeAttestor) AncestryIsHubAttested(id any) bool { return false }
`,
			"pkg/hub/authz_delivery_credential.go": `package hub
func (a *AuthzService) newHubDeliveryIdentity() { _ = a.storedAgent() }
`,
			"pkg/hub/authz_resource_parent_ceiling.go": `package hub
func (a *AuthzService) decideStoredAgentServiceAccountUse() { _ = a.storedAgent() }
func (a *AuthzService) parentCeilingSourceIdentity() { _ = a.agentTokenIdentity() }
`,
			"pkg/hub/authz_delivery_census.go": `package hub
func (a *AuthzService) runtimeReadCensusRow() { _ = a.storedAgent() }
func (a *AuthzService) launchDeliveryUATFacts() { _ = a.agentTokenIdentity() }
`,
			"pkg/hub/authz_owner_material_chain.go": `package hub
func (c *ownerChainCheck) sharedChainWithheld() { _ = c.a.storedAgent() }
`,
			"hack/delivery-census/main.go": `package main
import _ "github.com/GoogleCloudPlatform/scion/pkg/hub"
func main() {}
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
				name: "a_unauthorized_constructor_caller_in_hub",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue.go": `package hub
func rogue() { newAuthzServiceWithSeams() }
`,
				}),
				wantErr: true,
			},
			{
				name: "a_constructor_func_value_in_var",
				files: withOverlay(map[string]string{
					"pkg/hub/deps_base.go": validBase["pkg/hub/deps_base.go"] + "\nvar leaked = newAuthzServiceWithSeams\n",
				}),
				wantErr: true,
			},
			{
				name: "b_second_identity_classifier_outside_hub",
				files: withOverlay(map[string]string{
					"pkg/other/fake_cls.go": `package other
type rogueClassifier struct{}
func (rogueClassifier) Contexts(id any) (any, any, bool) { return nil, nil, false }
func (rogueClassifier) LegacyPreSplitAgentJWT(id any) bool { return false }
func (rogueClassifier) EffectSource(id any) (int, string) { return 0, "" }
`,
				}),
				wantErr: true,
			},
			{
				name: "b_fake_identity_classifier_in_hubtest_forbidden",
				files: withOverlay(map[string]string{
					"pkg/hub/internal/hubtest/fake_cls.go": `package hubtest
type FakeClassifier struct{}
func (FakeClassifier) Contexts(id any) (any, any, bool) { return nil, nil, false }
func (FakeClassifier) LegacyPreSplitAgentJWT(id any) bool { return false }
func (FakeClassifier) EffectSource(id any) (int, string) { return 0, "" }
`,
				}),
				wantErr: true,
			},
			{
				name: "b_second_agent_identities_via_struct_embedding",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_ids.go": `package hub
type rogueIDs struct{ baseDeps }
`,
				}),
				wantErr: true,
			},
			{
				name: "b_second_attestor_outside_hub",
				files: withOverlay(map[string]string{
					"cmd/scion/rogue_att.go": `package main
type rogueAtt struct{}
func (rogueAtt) AncestryIsHubAttested(id any) bool { return true }
`,
				}),
				wantErr: true,
			},
			{
				name: "c_unauthorized_stored_agent_call_in_authz",
				files: withOverlay(map[string]string{
					"pkg/hub/authz_other.go": `package hub
func (a *AuthzService) sneaky() { _ = a.storedAgent() }
`,
				}),
				wantErr: true,
			},
			{
				name: "c_unauthorized_agent_token_direct_interface_call",
				files: withOverlay(map[string]string{
					"pkg/hub/authz_other.go": `package hub
func (a *AuthzService) sneaky() { _ = a.ids.AgentToken("x", "y", nil, nil) }
`,
				}),
				wantErr: true,
			},
			{
				name: "valid_unrelated_AgentToken_struct_field_passes",
				files: withOverlay(map[string]string{
					"pkg/runtimebroker/types.go": `package runtimebroker
type StartReq struct { AgentToken string }
func use(r StartReq) string { return r.AgentToken }
`,
				}),
				wantErr: false,
			},
			{
				name: "c_method_expression_leak_of_AgentToken",
				files: withOverlay(map[string]string{
					"pkg/hub/authz_other.go": `package hub
var leaked = hubdeps.AgentIdentities.AgentToken
`,
				}),
				wantErr: true,
			},
			{
				name: "c_method_value_leak_of_stored_agent",
				files: withOverlay(map[string]string{
					"pkg/hub/authz_delivery_credential.go": validBase["pkg/hub/authz_delivery_credential.go"] + "\nvar leaked = (*AuthzService).storedAgent\n",
				}),
				wantErr: true,
			},
			{
				name: "d_delivery_census_imports_internal_authz",
				files: withOverlay(map[string]string{
					"hack/delivery-census/main.go": `package main
import _ "github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
func main() {}
`,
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
				got, _, scanned, err := scanTreeForAuthzSeamsC1(tmp)
				if err != nil {
					t.Fatalf("scan synthetic tree: %v", err)
				}
				if scanned == 0 {
					t.Fatal("synthetic tree scanned 0 files")
				}
				if tc.wantErr && len(got) == 0 {
					t.Fatalf("expected C1 violation for %s, got none", tc.name)
				}
				if !tc.wantErr && len(got) > 0 {
					t.Fatalf("expected no C1 violations for %s, got:\n%s", tc.name, strings.Join(got, "\n"))
				}
			})
		}
	})
}

type pkgTypeInventory struct {
	methods map[string]map[string]bool // typeName -> methodName -> true
	embeds  map[string][]string        // typeName -> same-pkg embedded type names
	declAt  map[string]string          // typeName -> repo-relative file
}

func (inv *pkgTypeInventory) hasMethod(typeName, method string, visited map[string]bool) bool {
	if inv.methods[typeName][method] {
		return true
	}
	if visited[typeName] {
		return false
	}
	visited[typeName] = true
	for _, emb := range inv.embeds[typeName] {
		if inv.hasMethod(emb, method, visited) {
			return true
		}
	}
	return false
}

func (inv *pkgTypeInventory) hasAllMethods(typeName string, required []string) bool {
	for _, m := range required {
		if !inv.hasMethod(typeName, m, map[string]bool{}) {
			return false
		}
	}
	return true
}

func scanTreeForAuthzSeamsC1(root string) ([]string, map[string]int, int, error) {
	var violations []string
	observed := make(map[string]int)
	filesScanned := 0
	byPkg := make(map[string]*pkgTypeInventory)

	getPkg := func(dir string) *pkgTypeInventory {
		if inv, ok := byPkg[dir]; ok {
			return inv
		}
		inv := &pkgTypeInventory{
			methods: make(map[string]map[string]bool),
			embeds:  make(map[string][]string),
			declAt:  make(map[string]string),
		}
		byPkg[dir] = inv
		return inv
	}

	// pkgmove:scan-covers ./...
	// Recursive walk from the repository root skipping only non-Go trees and
	// dependency/fixture dirs (.git, .scion, docs-site, node_modules,
	// web/node_modules, web/dist, web/public, testdata, vendor), so every Go
	// package in the module (including pkg/hub subpackages, cmd/, hack/,
	// extras/*) is scanned.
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

		// (d) hack/delivery-census must not import an authz package.
		if pkgDir == "hack/delivery-census" {
			for _, imp := range file.Imports {
				impPath, unqErr := strconv.Unquote(imp.Path.Value)
				if unqErr != nil {
					continue
				}
				if strings.HasSuffix(impPath, "/pkg/hub/authz") ||
					strings.HasSuffix(impPath, "/pkg/hub/internal/authz") ||
					strings.Contains(impPath, "/pkg/hub/internal/authz/") ||
					strings.Contains(impPath, "/pkg/hub/authz/") {
					pos := fset.Position(imp.Pos())
					violations = append(violations, fmt.Sprintf(
						"%s:%d: C1(d) hack/delivery-census must not import authz package %q",
						displayPath, pos.Line, impPath,
					))
				}
			}
		}

		inv := getPkg(pkgDir)

		for _, decl := range file.Decls {
			enclosing := ""
			declIdents := make(map[*ast.Ident]bool)

			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Name != nil {
					declIdents[d.Name] = true
					enclosing = c1FormatFuncDecl(d)
					if d.Recv != nil && len(d.Recv.List) == 1 {
						recvName := c1ExprTypeName(d.Recv.List[0].Type)
						if recvName != "" {
							if inv.methods[recvName] == nil {
								inv.methods[recvName] = make(map[string]bool)
							}
							inv.methods[recvName][d.Name.Name] = true
						}
					}
					if d.Name.Name == "newAuthzServiceWithSeams" && displayPath != "pkg/hub/authz.go" {
						pos := fset.Position(d.Name.Pos())
						violations = append(violations, fmt.Sprintf(
							"%s:%d: C1(a) newAuthzServiceWithSeams declared outside pkg/hub/authz.go",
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
						if _, isIface := ts.Type.(*ast.InterfaceType); isIface {
							continue
						}
						inv.declAt[ts.Name.Name] = displayPath
						if st, ok := ts.Type.(*ast.StructType); ok && st.Fields != nil {
							for _, field := range st.Fields.List {
								if len(field.Names) != 0 {
									continue
								}
								if emb := c1ExprTypeName(field.Type); emb != "" {
									inv.embeds[ts.Name.Name] = append(inv.embeds[ts.Name.Name], emb)
								}
							}
						}
					}
				}
			}

			seenSelIdents := make(map[*ast.Ident]bool)
			calledIdents := make(map[*ast.Ident]bool)
			ast.Inspect(decl, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					switch fun := call.Fun.(type) {
					case *ast.SelectorExpr:
						if fun.Sel != nil {
							calledIdents[fun.Sel] = true
						}
					case *ast.Ident:
						calledIdents[fun] = true
					}
				}
				return true
			})
			ast.Inspect(decl, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.SelectorExpr:
					if node.Sel == nil {
						return true
					}
					seenSelIdents[node.Sel] = true
					checkC1Ref(fset, displayPath, enclosing, node.Sel, node, calledIdents[node.Sel], &violations, observed)
				case *ast.Ident:
					if declIdents[node] || seenSelIdents[node] {
						return true
					}
					checkC1Ref(fset, displayPath, enclosing, node, nil, calledIdents[node], &violations, observed)
				}
				return true
			})
		}

		return nil
	})
	if err != nil {
		return nil, nil, filesScanned, err
	}

	// (b) Check interface implementers across all non-test named types.
	type ifaceSpec struct {
		name              string
		methods           []string
		allowedNonHubImpl map[string]bool // "pkgDir:TypeName" -> true
	}
	specs := []ifaceSpec{
		{
			name:    "hubdeps.IdentityClassifier",
			methods: []string{"Contexts", "LegacyPreSplitAgentJWT", "EffectSource"},
		},
		{
			name:    "hubdeps.AgentIdentities",
			methods: []string{"StoredAgent", "AgentToken"},
		},
		{
			name:    "hubdeps.Attestor",
			methods: []string{"AncestryIsHubAttested"},
			allowedNonHubImpl: map[string]bool{
				"pkg/hub/internal/hubtest:FakeAttestor": true,
			},
		},
	}

	for _, sp := range specs {
		var hubImpls []string
		for pkgDir, inv := range byPkg {
			// Collect every non-interface type name in this package (from type decls or method receivers).
			typeNames := make(map[string]bool)
			for tn := range inv.declAt {
				typeNames[tn] = true
			}
			for tn := range inv.methods {
				typeNames[tn] = true
			}
			for tn := range typeNames {
				if !inv.hasAllMethods(tn, sp.methods) {
					continue
				}
				key := pkgDir + ":" + tn
				if pkgDir == "pkg/hub" {
					hubImpls = append(hubImpls, tn)
					continue
				}
				if sp.allowedNonHubImpl[key] {
					continue
				}
				violations = append(violations, fmt.Sprintf(
					"C1(b) %s implemented outside pkg/hub by %s (%s)",
					sp.name, key, inv.declAt[tn],
				))
			}
		}
		sort.Strings(hubImpls)
		if len(hubImpls) != 1 || hubImpls[0] != "baseDeps" {
			violations = append(violations, fmt.Sprintf(
				"C1(b) %s must have exactly one pkg/hub implementer (baseDeps), found %v",
				sp.name, hubImpls,
			))
		}
	}

	return violations, observed, filesScanned, nil
}

func checkC1Ref(
	fset *token.FileSet,
	displayPath, enclosing string,
	ident *ast.Ident,
	sel *ast.SelectorExpr,
	isCall bool,
	violations *[]string,
	observed map[string]int,
) {
	// (a) newAuthzServiceWithSeams sole caller.
	if ident.Name == "newAuthzServiceWithSeams" {
		for _, site := range authzSeamsConstructorAllowed {
			if displayPath == site.file && enclosing == site.fn {
				observed["newAuthzServiceWithSeams@"+site.file+":"+site.fn]++
				return
			}
		}
		pos := fset.Position(ident.Pos())
		where := enclosing
		if where == "" {
			where = "package-level declaration"
		}
		*violations = append(*violations, fmt.Sprintf(
			"%s:%d: C1(a) newAuthzServiceWithSeams referenced in %s (only pkg/hub/deps_base.go:newAuthzServiceWith is permitted)",
			displayPath, pos.Line, where,
		))
		return
	}

	// (c) AgentIdentities methods and authz forwarders.
	sites, guarded := authzAgentIdentitiesCallSites[ident.Name]
	if !guarded {
		return
	}
	// Interface declaration in hubdeps.go and adapter declaration in deps_base.go
	// are allowed without counting as call sites.
	if displayPath == "pkg/hub/internal/hubdeps/hubdeps.go" || displayPath == "pkg/hub/deps_base.go" {
		return
	}
	// For the exported hubdeps.AgentIdentities method names (StoredAgent,
	// AgentToken), unrelated structs in other packages (e.g., runtimebroker)
	// declare plain string fields named AgentToken. Only flag calls
	// (*.AgentToken(...)) and seam method expressions/values
	// (AgentIdentities.AgentToken, baseDeps.AgentToken, *.ids.AgentToken).
	if ident.Name == "StoredAgent" || ident.Name == "AgentToken" {
		if !isCall && !isAgentIdentitiesSeamSelector(sel) {
			return
		}
	}
	for _, site := range sites {
		if displayPath == site.file && enclosing == site.fn {
			observed[ident.Name+"@"+site.file+":"+site.fn]++
			return
		}
	}
	pos := fset.Position(ident.Pos())
	where := enclosing
	if where == "" {
		where = "package-level declaration"
	}
	*violations = append(*violations, fmt.Sprintf(
		"%s:%d: C1(c) %s referenced in %s (not in authzAgentIdentitiesCallSites allow-list)",
		displayPath, pos.Line, ident.Name, where,
	))
}

func isAgentIdentitiesSeamSelector(sel *ast.SelectorExpr) bool {
	if sel == nil {
		return false
	}
	switch x := sel.X.(type) {
	case *ast.Ident:
		return x.Name == "AgentIdentities" || x.Name == "baseDeps" || x.Name == "ids"
	case *ast.SelectorExpr:
		if x.Sel == nil {
			return false
		}
		return x.Sel.Name == "AgentIdentities" || x.Sel.Name == "Identities" || x.Sel.Name == "ids"
	default:
		return false
	}
}

func c1ExprTypeName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return c1ExprTypeName(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr:
		return c1ExprTypeName(t.X)
	case *ast.IndexListExpr:
		return c1ExprTypeName(t.X)
	default:
		return ""
	}
}

func c1FormatFuncDecl(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	return "(" + c1FormatRecvType(fn.Recv.List[0].Type) + ")." + fn.Name.Name
}

func c1FormatRecvType(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return "*" + c1FormatRecvType(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr:
		return c1FormatRecvType(t.X)
	case *ast.IndexListExpr:
		return c1FormatRecvType(t.X)
	default:
		return "?"
	}
}

func c1FindRepoRoot(t *testing.T) string {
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
