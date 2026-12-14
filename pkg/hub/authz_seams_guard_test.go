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

// authzSeamsConstructorAllowed pins the only non-test callers of
// newAuthzServiceWithSeams (authz.New at A3-p4): hub's newAuthzServiceWith
// and (*AuthzService).withStore (which forwards the receiver's own seams)
// (sec-review-3 C1).
var authzSeamsConstructorAllowed = []seamCallerSite{
	{file: "pkg/hub/deps_base.go", fn: "newAuthzServiceWith"},
	// pkgmove-generated alias wrapper in pkg/hub.
	{file: "pkg/hub/zz_alias_authz.go", fn: "newAuthzServiceWithSeams"},
	// WithStore derives a tx-bound service from an existing one, handing the
	// receiver's own (already complete) seams back to the constructor; it never
	// supplies hub's.
	{file: "pkg/hub/internal/authz/authz.go", fn: "(*AuthzService).WithStore"},
}

// authzAgentIdentitiesCallSites pins every non-test call/reference to
// hubdeps.AgentIdentities methods (StoredAgent, AgentToken) and their
// *AuthzService seam forwarders (storedAgent, agentTokenIdentity) across the
// entire module (design §3.3.3–§3.3.4).
var authzAgentIdentitiesCallSites = map[string][]seamCallerSite{
	"StoredAgent": {
		{file: "pkg/hub/internal/authz/authz.go", fn: "(*AuthzService).StoredAgent"},
		{file: "pkg/hub/internal/authz/authz_delivery_credential.go", fn: "(*AuthzService).NewHubDeliveryIdentity"},
		{file: "pkg/hub/internal/authz/authz_resource_parent_ceiling.go", fn: "(*AuthzService).DecideStoredAgentServiceAccountUse"},
		{file: "pkg/hub/internal/authz/authz_delivery_census.go", fn: "(*AuthzService).runtimeReadCensusRow"},
		{file: "pkg/hub/internal/authz/authz_owner_material_chain.go", fn: "(*OwnerChainCheck).SharedChainWithheld"},
		{file: "pkg/hub/internal/authorize/authorize_message.go", fn: "(*AuthorizeService).AuthorizeDelegatedAgentMessage"},
	},
	"AgentToken": {
		{file: "pkg/hub/internal/authz/authz.go", fn: "(*AuthzService).AgentTokenIdentity"},
	},
	"AgentTokenIdentity": {
		{file: "pkg/hub/internal/authz/authz_resource_parent_ceiling.go", fn: "(*AuthzService).parentCeilingSourceIdentity"},
		{file: "pkg/hub/internal/authz/authz_delivery_census.go", fn: "(*AuthzService).LaunchDeliveryUATFacts"},
	},
	"WithStore": {
		{file: "pkg/hub/handlers_rule_proposals.go", fn: "(*Server).checkApproverPermissionsInTx"},
		{file: "pkg/hub/firecore_authority.go", fn: "(*Server).resolveFireAgentWithStore"},
		{file: "pkg/hub/firecore_authority.go", fn: "(*Server).agentHasProjectPermissions"},
		{file: "pkg/hub/firecore_authority.go", fn: "(*Server).checkRecordedTriggerCreateAuthorityWithStore"},
		// ReadOnlyView derives a dry-run AuthzService backed by dryrun.ReadOnlyStore
		// with decision-audit emission disabled (no store writes or audit records).
		{file: "pkg/hub/internal/authz/authz.go", fn: "(*AuthzService).ReadOnlyView"},
	},
}

// TestAuthzSeamsGuard_C1 enforces sec-review-3 C1 across the entire module via
// a fast AST scan (name + method-set approximation with transitive same-package
// struct embedding resolution, design §3.3.4 & §8 Q5):
//
//   - (a) newAuthzServiceWithSeams (authz.New at A3-p4) is referenced in
//     non-test code exclusively by pkg/hub/deps_base.go:newAuthzServiceWith
//     and pkg/hub/authz.go:(*AuthzService).withStore.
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
	for _, key := range []string{
		"hubSeams@pkg/hub/deps_base.go",
		"seamWrite@" + c1SeamFieldWriteAllowed.file + ":" + c1SeamFieldWriteAllowed.fn,
	} {
		if observed[key] == 0 {
			violations = append(violations, "expected the guard to observe "+key+", found 0")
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
			"pkg/hub/internal/authz/authz.go": `package authz
func NewAuthzServiceWithSeams() {
	svc := &AuthzService{cls: x, att: x, callers: x, ids: x}
	svc.cls = x
}
func (a *AuthzService) WithStore() { NewAuthzServiceWithSeams() }
func (a *AuthzService) StoredAgent() { _ = a.ids.StoredAgent(nil) }
func (a *AuthzService) AgentTokenIdentity() { _ = a.ids.AgentToken("", "", nil, nil) }
`,
			"pkg/hub/zz_alias_authz.go": `package hub
func newAuthzServiceWithSeams() { authz.NewAuthzServiceWithSeams() }
`,
			"pkg/hub/handlers_rule_proposals.go": `package hub
func (s *Server) checkApproverPermissionsInTx() { _ = s.authzService.WithStore(nil) }
`,
			"pkg/hub/firecore_authority.go": `package hub
func (s *Server) resolveFireAgentWithStore() { _ = s.authzService.WithStore(nil) }
func (s *Server) agentHasProjectPermissions() { _ = s.authzService.WithStore(nil) }
func (s *Server) checkRecordedTriggerCreateAuthorityWithStore() { _ = s.authzService.WithStore(nil) }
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
func hubSeams() authzSeams {
	return authzSeams{Classifier: baseDeps{}, Attestor: baseDeps{}, Callers: baseDeps{}, Identities: baseDeps{}}
}
`,
			"pkg/hub/internal/hubtest/hubtest.go": `package hubtest
type FakeAttestor struct{}
func (*FakeAttestor) AncestryIsHubAttested(id any) bool { return false }
`,
			"pkg/hub/internal/authz/authz_delivery_credential.go": `package authz
func (a *AuthzService) NewHubDeliveryIdentity() { _ = a.StoredAgent() }
`,
			"pkg/hub/internal/authz/authz_resource_parent_ceiling.go": `package authz
func (a *AuthzService) DecideStoredAgentServiceAccountUse() { _ = a.StoredAgent() }
func (a *AuthzService) parentCeilingSourceIdentity() { _ = a.AgentTokenIdentity() }
`,
			"pkg/hub/internal/authz/authz_delivery_census.go": `package authz
func (a *AuthzService) runtimeReadCensusRow() { _ = a.StoredAgent() }
func (a *AuthzService) LaunchDeliveryUATFacts() { _ = a.AgentTokenIdentity() }
`,
			"pkg/hub/internal/authz/authz_owner_material_chain.go": `package authz
func (c *OwnerChainCheck) SharedChainWithheld() { _ = c.a.StoredAgent() }
`,
			"pkg/hub/internal/authorize/authorize_message.go": `package authorize
func (s *AuthorizeService) AuthorizeDelegatedAgentMessage() { ids := s.identities(); _ = ids.StoredAgent(nil) }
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
				name: "c_unlisted_stored_agent_in_authorize_message",
				files: withOverlay(map[string]string{
					"pkg/hub/internal/authorize/authorize_message.go": validBase["pkg/hub/internal/authorize/authorize_message.go"] + `
func (s *AuthorizeService) unlistedMint() { ids := s.identities(); _ = ids.StoredAgent(nil) }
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
					"pkg/hub/internal/authz/authz_other.go": `package authz
func (a *AuthzService) sneaky() { _ = a.StoredAgent() }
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
					"pkg/hub/internal/authz/authz_delivery_credential.go": validBase["pkg/hub/internal/authz/authz_delivery_credential.go"] + "\nvar leaked = (*AuthzService).StoredAgent\n",
				}),
				wantErr: true,
			},
			{
				name: "c_method_value_leak_on_local_var_of_stored_agent",
				files: withOverlay(map[string]string{
					"pkg/hub/other_handler.go": `package hub
func rogue(svc *AuthzService) { f := svc.StoredAgent; _ = f }
`,
				}),
				wantErr: true,
			},
			{
				name: "a_unauthorized_with_store_caller",
				files: withOverlay(map[string]string{
					"pkg/hub/other_handler.go": `package hub
func rogue(svc *AuthzService) { _ = svc.WithStore(nil) }
`,
				}),
				wantErr: true,
			},
			{
				name: "b_embedded_cross_package_classifier_with_override_outside_hub",
				files: withOverlay(map[string]string{
					"pkg/other/wrap_cls.go": `package other
import "x/pkg/hub/internal/hubdeps"
type wrapClassifier struct{ hubdeps.IdentityClassifier }
func (wrapClassifier) EffectSource(id any) (int, string) { return 1, "dev" }
`,
				}),
				wantErr: true,
			},
			{
				name: "b_embedded_cross_package_classifier_with_override_inside_hub",
				files: withOverlay(map[string]string{
					"pkg/hub/dev_everywhere.go": `package hub
import "x/pkg/hub/internal/hubdeps"
type devEverywhere struct{ hubdeps.IdentityClassifier }
func (devEverywhere) EffectSource(id any) (int, string) { return 1, "dev" }
`,
				}),
				wantErr: true,
			},
			{
				name: "b_embedded_cross_package_agent_identities_inside_hub",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_ids.go": `package hub
import "x/pkg/hub/internal/hubdeps"
type rogueIDs struct{ hubdeps.AgentIdentities }
`,
				}),
				wantErr: true,
			},
			{
				name: "b_embedded_hubtest_fake_attestor_outside_allowlist",
				files: withOverlay(map[string]string{
					"pkg/other/wrap_att.go": `package other
import "x/pkg/hub/internal/hubtest"
type wrapAtt struct{ *hubtest.FakeAttestor }
`,
				}),
				wantErr: true,
			},
			{
				name: "b_embedded_same_package_interface_with_override",
				files: withOverlay(map[string]string{
					"pkg/other/iface_embed.go": `package other
type classifier interface {
	Contexts(id any) (any, any, bool)
	LegacyPreSplitAgentJWT(id any) bool
	EffectSource(id any) (int, string)
}
type wrap struct{ classifier }
func (wrap) EffectSource(id any) (int, string) { return 1, "dev" }
`,
				}),
				wantErr: true,
			},
			{
				name: "b_same_package_interface_embedding_a_seam_interface",
				files: withOverlay(map[string]string{
					"pkg/other/iface_embed2.go": `package other
import "x/pkg/hub/internal/hubdeps"
type classifier interface{ hubdeps.IdentityClassifier }
type wrap struct{ classifier }
`,
				}),
				wantErr: true,
			},
			{
				name: "a_authzservice_literal_sets_seam_outside_constructor",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_lit.go": `package hub
func rogue() *AuthzService { return &AuthzService{cls: nil} }
`,
				}),
				wantErr: true,
			},
			{
				name: "a_seam_field_assignment_on_local_authz_service",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_assign.go": `package hub
func rogue() {
	svc := NewAuthzService(nil, nil)
	svc.att = nil
}
`,
				}),
				wantErr: true,
			},
			{
				name: "a_seam_field_assignment_on_receiver",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_assign.go": `package hub
func (a *AuthzService) rogue() { a.ids = nil }
`,
				}),
				wantErr: true,
			},
			{
				name: "a_seam_field_assignment_through_server_authz_field",
				files: withOverlay(map[string]string{
					"pkg/hub/rogue_assign.go": `package hub
func (s *Server) rogue() { s.authz.callers = nil }
`,
				}),
				wantErr: true,
			},
			{
				name: "valid_unrelated_struct_with_ids_field_assignment_passes",
				files: withOverlay(map[string]string{
					"pkg/hub/params.go": `package hub
type listParams struct{ ids []string }
func (p *listParams) set(ids []string) { p.ids = ids }
`,
				}),
				wantErr: false,
			},
			{
				name: "c_method_value_via_local_alias_of_ids",
				files: withOverlay(map[string]string{
					"pkg/hub/authz_other.go": `package hub
func (a *AuthzService) sneaky() {
	m := a.ids
	f := m.StoredAgent
	_ = f
}
`,
				}),
				wantErr: true,
			},
			{
				name: "c_method_value_via_typed_local_var",
				files: withOverlay(map[string]string{
					"pkg/hub/authz_other.go": `package hub
func sneaky() {
	var m hubdeps.AgentIdentities = baseDeps{}
	f := m.AgentToken
	_ = f
}
`,
				}),
				wantErr: true,
			},
			{
				name: "c_method_value_via_alias_param",
				files: withOverlay(map[string]string{
					"pkg/hub/authz_other.go": `package hub
func sneaky(m hubdeps.AgentIdentities) { _ = m.StoredAgent }
`,
				}),
				wantErr: true,
			},
			{
				name: "b_hubseams_literal_field_not_basedeps",
				files: withOverlay(map[string]string{
					"pkg/hub/deps_base.go": strings.Replace(validBase["pkg/hub/deps_base.go"], "Classifier: baseDeps{}", "Classifier: other{}", 1),
				}),
				wantErr: true,
			},
			{
				name: "b_hubseams_literal_missing_field",
				files: withOverlay(map[string]string{
					"pkg/hub/deps_base.go": strings.Replace(validBase["pkg/hub/deps_base.go"], ", Identities: baseDeps{}", "", 1),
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
	// ifaceMethods records the explicitly declared method names of every
	// same-package interface type, so a struct that embeds the interface
	// (the idiomatic decorator form) is credited with those methods.
	ifaceMethods map[string][]string
}

// c1SeamInterfaceMethods maps the name of each guarded seam interface (or its
// sanctioned test double) to the methods an embedding struct inherits from it.
// Embedded SelectorExpr fields are resolved by selector name only (the AST scan
// has no type information), e.g. hubdeps.IdentityClassifier or
// hubtest.FakeAttestor. That makes the check conservative: an unrelated
// package type with the same name would be flagged, never missed.
var c1SeamInterfaceMethods = map[string][]string{
	"IdentityClassifier": {"Contexts", "LegacyPreSplitAgentJWT", "EffectSource"},
	"AgentIdentities":    {"StoredAgent", "AgentToken"},
	"Attestor":           {"AncestryIsHubAttested"},
	"FakeAttestor":       {"AncestryIsHubAttested"},
}

// c1SeamFieldNames are the AuthzService fields that carry the injected seams.
// They may be written only inside newAuthzServiceWithSeams.
var c1SeamFieldNames = map[string]bool{"cls": true, "att": true, "callers": true, "ids": true}

func (inv *pkgTypeInventory) hasMethod(typeName, method string, visited map[string]bool) bool {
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
		if sel, ok := strings.CutPrefix(emb, "sel:"); ok {
			for _, m := range c1SeamInterfaceMethods[sel] {
				if m == method {
					return true
				}
			}
			continue
		}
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

			ifaceMethods: make(map[string][]string),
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
					if d.Name.Name == "NewAuthzServiceWithSeams" && displayPath != "pkg/hub/internal/authz/authz.go" {
						pos := fset.Position(d.Name.Pos())
						violations = append(violations, fmt.Sprintf(
							"%s:%d: C1(a) NewAuthzServiceWithSeams declared outside pkg/hub/internal/authz/authz.go",
							displayPath, pos.Line,
						))
					}
					if d.Name.Name == "newAuthzServiceWithSeams" && displayPath != "pkg/hub/zz_alias_authz.go" {
						pos := fset.Position(d.Name.Pos())
						violations = append(violations, fmt.Sprintf(
							"%s:%d: C1(a) newAuthzServiceWithSeams declared outside pkg/hub/zz_alias_authz.go",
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
						if it, isIface := ts.Type.(*ast.InterfaceType); isIface {
							if it.Methods != nil {
								for _, m := range it.Methods.List {
									if len(m.Names) > 0 {
										for _, n := range m.Names {
											inv.ifaceMethods[ts.Name.Name] = append(inv.ifaceMethods[ts.Name.Name], n.Name)
										}
										continue
									}
									if emb := c1EmbeddedName(m.Type); emb != "" {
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
								if emb := c1EmbeddedName(field.Type); emb != "" {
									inv.embeds[ts.Name.Name] = append(inv.embeds[ts.Name.Name], emb)
								}
							}
						}
					}
				}
			}

			idsAliases, authzVars := c1LocalAliases(decl)
			if fd, ok := decl.(*ast.FuncDecl); ok && displayPath == "pkg/hub/deps_base.go" && fd.Recv == nil && fd.Name.Name == "hubSeams" {
				observed["hubSeams@"+displayPath]++
				violations = append(violations, c1CheckHubSeamsLiteral(fset, displayPath, fd)...)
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
				case *ast.CompositeLit:
					if c1ExprTypeName(node.Type) == "AuthzService" {
						for _, elt := range node.Elts {
							name := ""
							if kv, ok := elt.(*ast.KeyValueExpr); ok {
								if k, ok := kv.Key.(*ast.Ident); ok && c1SeamFieldNames[k.Name] {
									name = k.Name
								}
							} else {
								name = "(positional)"
							}
							if name != "" {
								c1CheckSeamWrite(fset, displayPath, enclosing, node.Pos(), "AuthzService literal sets "+name, &violations, observed)
							}
						}
					}
				case *ast.AssignStmt:
					for _, lhs := range node.Lhs {
						sel, ok := lhs.(*ast.SelectorExpr)
						if !ok || sel.Sel == nil || !c1SeamFieldNames[sel.Sel.Name] {
							continue
						}
						if c1LooksLikeAuthzService(sel.X, authzVars) {
							c1CheckSeamWrite(fset, displayPath, enclosing, sel.Pos(), "assignment to AuthzService seam field "+sel.Sel.Name, &violations, observed)
						}
					}
				case *ast.SelectorExpr:
					if node.Sel == nil {
						return true
					}
					seenSelIdents[node.Sel] = true
					checkC1Ref(fset, displayPath, enclosing, node.Sel, node, calledIdents[node.Sel], idsAliases, &violations, observed)
				case *ast.Ident:
					if declIdents[node] || seenSelIdents[node] {
						return true
					}
					checkC1Ref(fset, displayPath, enclosing, node, nil, calledIdents[node], idsAliases, &violations, observed)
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
	idsAliases map[string]bool,
	violations *[]string,
	observed map[string]int,
) {
	// (a) newAuthzServiceWithSeams sole caller.
	if ident.Name == "newAuthzServiceWithSeams" || ident.Name == "NewAuthzServiceWithSeams" {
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
			"%s:%d: C1(a) newAuthzServiceWithSeams referenced in %s (only pkg/hub/deps_base.go:newAuthzServiceWith, pkg/hub/zz_alias_authz.go:newAuthzServiceWithSeams, and pkg/hub/internal/authz/authz.go:(*AuthzService).WithStore are permitted)",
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
	// pkg/hub/internal/hubtest is testsupport (non-prod-importable via dag.txt)
	// and declares its own unrelated hubtest.WithStore Option.
	if ident.Name == "WithStore" && strings.HasPrefix(displayPath, "pkg/hub/internal/hubtest/") {
		return
	}
	// For AgentToken, unrelated structs in other packages (e.g., runtimebroker)
	// declare plain string fields named AgentToken. Only flag calls
	// (*.AgentToken(...)) and seam method expressions/values
	// (AgentIdentities.AgentToken, baseDeps.AgentToken, *.ids.AgentToken).
	// StoredAgent has no such field collisions and is checked unconditionally.
	if ident.Name == "AgentToken" {
		if !isCall && !isAgentIdentitiesSeamSelector(sel, idsAliases) {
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

func isAgentIdentitiesSeamSelector(sel *ast.SelectorExpr, idsAliases map[string]bool) bool {
	if sel == nil {
		return false
	}
	expr := sel.X
	for {
		if p, ok := expr.(*ast.ParenExpr); ok {
			expr = p.X
			continue
		}
		if s, ok := expr.(*ast.StarExpr); ok {
			expr = s.X
			continue
		}
		break
	}
	switch x := expr.(type) {
	case *ast.Ident:
		return x.Name == "AgentIdentities" || x.Name == "baseDeps" || x.Name == "AuthzService" || x.Name == "ids" || idsAliases[x.Name]
	case *ast.SelectorExpr:
		if x.Sel == nil {
			return false
		}
		return x.Sel.Name == "AgentIdentities" || x.Sel.Name == "Identities" || x.Sel.Name == "ids"
	default:
		return false
	}
}

// c1EmbeddedName names an embedded field or embedded interface element: the
// bare type name for a same-package type, or "sel:<Name>" for a qualified
// pkg.Name type.
func c1EmbeddedName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return c1EmbeddedName(t.X)
	case *ast.SelectorExpr:
		if t.Sel != nil {
			return "sel:" + t.Sel.Name
		}
		return ""
	default:
		return c1ExprTypeName(expr)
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

// c1SeamFieldWriteAllowed is the only (file, function) allowed to set the
// AuthzService seam fields (sec-review-3 C1; design §3.6: seams are immutable
// after construction).
var c1SeamFieldWriteAllowed = seamCallerSite{file: "pkg/hub/internal/authz/authz.go", fn: "NewAuthzServiceWithSeams"}

func c1CheckSeamWrite(fset *token.FileSet, displayPath, enclosing string, pos token.Pos, what string, violations *[]string, observed map[string]int) {
	if displayPath == c1SeamFieldWriteAllowed.file && enclosing == c1SeamFieldWriteAllowed.fn {
		observed["seamWrite@"+displayPath+":"+enclosing]++
		return
	}
	where := enclosing
	if where == "" {
		where = "package-level declaration"
	}
	*violations = append(*violations, fmt.Sprintf(
		"%s:%d: C1(a) %s in %s (seam fields are set only by pkg/hub/internal/authz/authz.go:NewAuthzServiceWithSeams)",
		displayPath, fset.Position(pos).Line, what, where,
	))
}

// c1LooksLikeAuthzService approximates "this expression is an *AuthzService"
// without type information: a local known to hold one, or a selector whose
// field name mentions authz (s.authz, s.authzSvc, ...). Seam field names such
// as ids/callers are common on unrelated structs, so a bare name match would
// be noisy.
func c1LooksLikeAuthzService(x ast.Expr, authzVars map[string]bool) bool {
	switch t := x.(type) {
	case *ast.Ident:
		return authzVars[t.Name]
	case *ast.ParenExpr:
		return c1LooksLikeAuthzService(t.X, authzVars)
	case *ast.StarExpr:
		return c1LooksLikeAuthzService(t.X, authzVars)
	case *ast.SelectorExpr:
		return t.Sel != nil && strings.Contains(strings.ToLower(t.Sel.Name), "authz")
	case *ast.CallExpr:
		return c1IsAuthzServiceSource(t, authzVars)
	}
	return false
}

func c1TypeIs(expr ast.Expr, names ...string) bool {
	if expr == nil {
		return false
	}
	var got string
	switch t := expr.(type) {
	case *ast.SelectorExpr:
		if t.Sel != nil {
			got = t.Sel.Name
		}
	default:
		got = c1ExprTypeName(expr)
	}
	for _, n := range names {
		if got == n {
			return true
		}
	}
	return false
}

func c1IsAuthzServiceSource(e ast.Expr, authzVars map[string]bool) bool {
	switch t := e.(type) {
	case *ast.UnaryExpr:
		return c1IsAuthzServiceSource(t.X, authzVars)
	case *ast.CompositeLit:
		return c1ExprTypeName(t.Type) == "AuthzService"
	case *ast.Ident:
		return authzVars[t.Name]
	case *ast.CallExpr:
		name := ""
		switch f := t.Fun.(type) {
		case *ast.Ident:
			name = f.Name
		case *ast.SelectorExpr:
			if f.Sel != nil {
				name = f.Sel.Name
			}
		}
		switch name {
		case "NewAuthzService", "newAuthzServiceWith", "newAuthzServiceWithSeams", "NewAuthzServiceWithSeams", "authzFor":
			return true
		}
	}
	return false
}

// c1LocalAliases finds, per top-level declaration, the local names that hold a
// hubdeps.AgentIdentities value (declared with that type, baseDeps, or assigned
// from .ids / .Identities / baseDeps{}), so a method value taken through the
// alias (m := a.ids; f := m.StoredAgent) is attributed to the seam. It also
// finds the locals that hold an *AuthzService, for the seam-write check.
func c1LocalAliases(decl ast.Decl) (idsAliases, authzVars map[string]bool) {
	idsAliases = map[string]bool{}
	authzVars = map[string]bool{}

	isIDsSource := func(e ast.Expr) bool {
		switch t := e.(type) {
		case *ast.SelectorExpr:
			return t.Sel != nil && (t.Sel.Name == "ids" || t.Sel.Name == "Identities")
		case *ast.CompositeLit:
			return c1TypeIs(t.Type, "baseDeps", "AgentIdentities")
		case *ast.Ident:
			return idsAliases[t.Name]
		}
		return false
	}
	addFields := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, f := range fl.List {
			for _, n := range f.Names {
				if c1TypeIs(f.Type, "AgentIdentities", "baseDeps") {
					idsAliases[n.Name] = true
				}
				if c1TypeIs(f.Type, "AuthzService") {
					authzVars[n.Name] = true
				}
			}
		}
	}
	// Two passes so a chain of copies (m := a.ids; n := m) resolves.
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
					if isIDsSource(t.Rhs[i]) {
						idsAliases[id.Name] = true
					}
					if c1IsAuthzServiceSource(t.Rhs[i], authzVars) {
						authzVars[id.Name] = true
					}
				}
			case *ast.ValueSpec:
				for i, id := range t.Names {
					if c1TypeIs(t.Type, "AgentIdentities", "baseDeps") {
						idsAliases[id.Name] = true
					}
					if c1TypeIs(t.Type, "AuthzService") {
						authzVars[id.Name] = true
					}
					if i < len(t.Values) {
						if isIDsSource(t.Values[i]) {
							idsAliases[id.Name] = true
						}
						if c1IsAuthzServiceSource(t.Values[i], authzVars) {
							authzVars[id.Name] = true
						}
					}
				}
			}
			return true
		})
	}
	return idsAliases, authzVars
}

// c1CheckHubSeamsLiteral pins the production injection point: hubSeams() must
// return exactly one authzSeams literal whose four fields are each the
// stateless baseDeps{} adapter, so no other implementer can be injected.
func c1CheckHubSeamsLiteral(fset *token.FileSet, displayPath string, fd *ast.FuncDecl) []string {
	var out []string
	want := map[string]bool{"Classifier": true, "Attestor": true, "Callers": true, "Identities": true}
	lits := 0
	ast.Inspect(fd, func(n ast.Node) bool {
		cl, ok := n.(*ast.CompositeLit)
		if !ok || c1ExprTypeName(cl.Type) != "authzSeams" {
			return true
		}
		lits++
		got := map[string]bool{}
		for _, elt := range cl.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				out = append(out, fmt.Sprintf("%s:%d: C1(b) hubSeams() literal must use keyed fields", displayPath, fset.Position(elt.Pos()).Line))
				continue
			}
			key, _ := kv.Key.(*ast.Ident)
			val, isLit := kv.Value.(*ast.CompositeLit)
			if key == nil || !want[key.Name] || !isLit || c1ExprTypeName(val.Type) != "baseDeps" || len(val.Elts) != 0 {
				out = append(out, fmt.Sprintf("%s:%d: C1(b) hubSeams() field must be exactly baseDeps{}", displayPath, fset.Position(kv.Pos()).Line))
				continue
			}
			got[key.Name] = true
		}
		for k := range want {
			if !got[k] {
				out = append(out, fmt.Sprintf("%s:%d: C1(b) hubSeams() literal does not set %s to baseDeps{}", displayPath, fset.Position(cl.Pos()).Line, k))
			}
		}
		return true
	})
	if lits != 1 {
		out = append(out, fmt.Sprintf("%s: C1(b) hubSeams() must contain exactly one authzSeams literal, found %d", displayPath, lits))
	}
	return out
}
