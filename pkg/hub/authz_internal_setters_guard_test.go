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
	declFile string              // sole repo-relative file permitted to declare the symbol
	allowed  []authzSetterCaller // exact non-test call/reference sites permitted
}

// authzInternalSetters maps each security-sensitive AuthzRequest/AuthzService
// setter, census dev-local entry point, or audit-suppressing context setter/key
// to its sole declaring file and exact permitted non-test callers across the
// entire module (including callers via pkg/hub type aliases and nested modules
// such as extras/*).
//
// Because pkg/hub will alias AuthzService and AuthzRequest after A3-p4, an
// internal/ package boundary alone does not hide exported methods from
// importers of pkg/hub; this module-wide AST guard closes that gap.
var authzInternalSetters = map[string]authzSetterPolicy{
	"WithUserSecretChain": {
		declFile: "pkg/hub/internal/authz/authz.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/material_runtime.go", fn: "(*Server).authorizeRuntimeUserItem"},
			{file: "pkg/hub/deps_authrefresh.go", fn: "buildAuthRefreshDeps"},
		},
	},
	"setDevLocalAuthorityForCensus": {
		declFile: "pkg/hub/internal/authz/authz_dev_local.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/internal/authz/authz_delivery_census.go", fn: "(*AuthzService).LaunchDeliveryCensus"},
		},
	},
	"LaunchDeliveryCensus": {
		declFile: "pkg/hub/internal/authz/authz_delivery_census.go",
		allowed: []authzSetterCaller{
			{file: "hack/delivery-census/main.go", fn: "run"},
		},
	},
	"NewHubDeliveryIdentity": {
		declFile: "pkg/hub/internal/authz/authz_delivery_credential.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/internal/authz/authz_delivery_credential.go", fn: "(*AuthzService).NewLaunchDeliveryIdentity"},
		},
	},
	"NewLaunchDeliveryIdentity": {
		declFile: "pkg/hub/internal/authz/authz_delivery_credential.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/material_delivery.go", fn: "(*deliverySelector).mint"},
			{file: "pkg/hub/internal/authz/authz_delivery_census.go", fn: "(*AuthzService).launchDeliveryCensusRow"},
		},
	},
	"WithDryRunPreview": {
		declFile: "pkg/hub/internal/authz/authz_decision_audit.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/zz_alias_authz.go", fn: "withDryRunPreview"},
			{file: "pkg/hub/triggerhandlers/handlers_trigger_simulate.go", fn: "(DryRunSourceAuthorizer).AuthorizeEventSource"},
			{file: "pkg/hub/triggerhandlers/handlers_trigger_simulate.go", fn: "(DryRunSourceEnricher).Enrich"},
			{file: "pkg/hub/triggerhandlers/handlers_trigger_simulate.go", fn: "(DryRunRecordedAuthorityChecker).CheckRecordedAuthority"},
		},
	},
	"withDryRunPreview": {
		declFile: "pkg/hub/zz_alias_authz.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/firecore_action.go", fn: "(*Server).previewFireAction"},
		},
	},
	"dryRunPreviewContextKey": {
		declFile: "pkg/hub/internal/authz/authz_decision_audit.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/internal/authz/authz_decision_audit.go", fn: "WithDryRunPreview"},
			{file: "pkg/hub/internal/authz/authz_decision_audit.go", fn: "IsDryRunPreview"},
		},
	},
	"ContextWithDelegatedState": {
		declFile: "pkg/hub/internal/authz/authz_delegated_identity.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/auth.go", fn: "UnifiedAuthMiddleware"},
			{file: "pkg/hub/zz_alias_authz.go", fn: ""},
		},
	},
	"delegatedRequestStateKey": {
		declFile: "pkg/hub/internal/authz/authz_delegated_identity.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/internal/authz/authz_delegated_identity.go", fn: "ContextWithDelegatedState"},
			{file: "pkg/hub/internal/authz/authz_delegated_identity.go", fn: "DelegatedStateFromContext"},
		},
	},
	"ContextWithDelegatedAdmission": {
		declFile: "pkg/hub/internal/authz/authz_delegated_identity.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/agent_delegation_routes.go", fn: "(*Server).admitDelegatedRequest"},
			{file: "pkg/hub/zz_alias_authz.go", fn: ""},
		},
	},
	"delegatedRouteAdmissionKey": {
		declFile: "pkg/hub/internal/authz/authz_delegated_identity.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/internal/authz/authz_delegated_identity.go", fn: "ContextWithDelegatedAdmission"},
			{file: "pkg/hub/internal/authz/authz_delegated_identity.go", fn: "DelegatedAdmissionFromContext"},
		},
	},
	"ContextWithDelegatedTarget": {
		declFile: "pkg/hub/internal/authz/authz_delegated_identity.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/agent_delegation_routes.go", fn: "(*Server).admitDelegatedRequest"},
			{file: "pkg/hub/zz_alias_authz.go", fn: ""},
		},
	},
	"delegatedRouteTargetKey": {
		declFile: "pkg/hub/internal/authz/authz_delegated_identity.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/internal/authz/authz_delegated_identity.go", fn: "ContextWithDelegatedTarget"},
			{file: "pkg/hub/internal/authz/authz_delegated_identity.go", fn: "DelegatedTargetFromContext"},
		},
	},
	"NewListFilterCollector": {
		declFile: "pkg/hub/internal/authz/authz_delegated_list_state.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/agent_delegation_routes.go", fn: "(*Server).admitDelegatedRequest"},
			{file: "pkg/hub/zz_alias_authz.go", fn: ""},
		},
	},
	"ContextWithListFilterCollector": {
		declFile: "pkg/hub/internal/authz/authz_delegated_list_state.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/agent_delegation_routes.go", fn: "(*Server).admitDelegatedRequest"},
			{file: "pkg/hub/zz_alias_authz.go", fn: ""},
		},
	},
	"SetDelegatedListAdmission": {
		declFile: "pkg/hub/internal/authz/authz_delegated_list_state.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/agent_delegation_list.go", fn: "(*Server).delegatedListScope"},
		},
	},
	"listFilterCollectorKey": {
		declFile: "pkg/hub/internal/authz/authz_delegated_list_state.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/internal/authz/authz_delegated_list_state.go", fn: "ContextWithListFilterCollector"},
			{file: "pkg/hub/internal/authz/authz_delegated_list_state.go", fn: "ListFilterCollectorFromContext"},
		},
	},
	"NewDelegatedAgentIdentity": {
		declFile: "pkg/hub/internal/authz/authz_delegated_identity.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/agent_delegation.go", fn: "(*Server).authenticateDelegatedAgentCredential"},
			{file: "pkg/hub/zz_alias_authz.go", fn: ""},
		},
	},
	"NewDelegatedRequestState": {
		declFile: "pkg/hub/internal/authz/authz_delegated_identity.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/agent_delegation.go", fn: "(*Server).authenticateDelegatedAgentCredential"},
			{file: "pkg/hub/zz_alias_authz.go", fn: ""},
		},
	},
	"WithReissueOverlay": {
		declFile: "pkg/hub/internal/authz/authz_agent_scope_reissue_overlay.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/agent_scope_reissue_bulk.go", fn: "(*Server).runScopeReissueBulk"},
			{file: "pkg/hub/zz_alias_authz.go", fn: ""},
		},
	},
	"NewReissueOverlay": {
		declFile: "pkg/hub/internal/authz/authz_agent_scope_reissue_overlay.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/zz_alias_authz.go", fn: "newReissueOverlay"},
		},
	},
	"newReissueOverlay": {
		declFile: "pkg/hub/zz_alias_authz.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/agent_scope_reissue_bulk.go", fn: "(*Server).runScopeReissueBulk"},
		},
	},
	"reissueOverlayKey": {
		declFile: "pkg/hub/internal/authz/authz_agent_scope_reissue_overlay.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/internal/authz/authz_agent_scope_reissue_overlay.go", fn: "WithReissueOverlay"},
			{file: "pkg/hub/internal/authz/authz_agent_scope_reissue_overlay.go", fn: "ReissueOverlayFrom"},
		},
	},
	"NewOfflineGateFacts": {
		declFile: "pkg/hub/internal/authz/authz_offline_delegation.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/test_identity_offline_delegation.go", fn: "(*workloadIssuerAuthenticator).offlineGrantorGate"},
			{file: "pkg/hub/zz_alias_authz.go", fn: ""},
		},
	},
	"NewAuthorizeService": {
		declFile: "pkg/hub/internal/authorize/authorize.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/zz_alias_authorize.go", fn: "newAuthorizeService"},
		},
	},
	"newAuthorizeService": {
		declFile: "pkg/hub/zz_alias_authorize.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/deps_authorize.go", fn: "(*Server).authorizeSvc"},
		},
	},
	"NewRealDeciderForTest": {
		declFile: "pkg/hub/internal/authz/decider.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/internal/authz/authztest/authztest.go", fn: "RealDecider"},
		},
	},
	"NewWorkloadDelegationState": {
		declFile: "pkg/hub/internal/authz/authz_offline_delegation.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/test_identity_workload_issuer.go", fn: "(*workloadIssuerAuthenticator).authenticate"},
			{file: "pkg/hub/zz_alias_authz.go", fn: ""},
		},
	},
	"ContextWithWorkloadDelegationState": {
		declFile: "pkg/hub/internal/authz/authz_offline_delegation.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/auth.go", fn: "serveWorkloadDelegation"},
			{file: "pkg/hub/zz_alias_authz.go", fn: ""},
		},
	},
	"workloadDelegationStateKey": {
		declFile: "pkg/hub/internal/authz/authz_offline_delegation.go",
		allowed: []authzSetterCaller{
			{file: "pkg/hub/internal/authz/authz_offline_delegation.go", fn: "ContextWithWorkloadDelegationState"},
			{file: "pkg/hub/internal/authz/authz_offline_delegation.go", fn: "WorkloadDelegationFromContext"},
		},
	},
}

// authzDelegatedLiteralAllowed pins every non-empty composite literal of the
// moved delegated-request types to its constructor (audit L4). The types'
// fields are unexported, so only code in the declaring package can write such
// a literal; this keeps "any pkg/hub file" from forging populated delegated
// state, and after A3-p4 leaves only the constructors. An empty literal
// carries no data and is not pinned.
var authzDelegatedLiteralAllowed = map[string]authzSetterCaller{
	"DelegatedRequestState":   {file: "pkg/hub/internal/authz/authz_delegated_identity.go", fn: "NewDelegatedRequestState"},
	"DelegatedAgentIdentity":  {file: "pkg/hub/internal/authz/authz_delegated_identity.go", fn: "NewDelegatedAgentIdentity"},
	"ListFilterCollector":     {file: "pkg/hub/internal/authz/authz_delegated_list_state.go", fn: "NewListFilterCollector"},
	"OfflineGateFacts":        {file: "pkg/hub/internal/authz/authz_offline_delegation.go", fn: "NewOfflineGateFacts"},
	"WorkloadDelegationState": {file: "pkg/hub/internal/authz/authz_offline_delegation.go", fn: "NewWorkloadDelegationState"},
}

// TestAuthzInternalSetters_PinnedToCallers enforces that security-sensitive
// authz setters (WithUserSecretChain, setDevLocalAuthorityForCensus,
// LaunchDeliveryCensus, withDryRunPreview, and dryRunPreviewContextKey) are
// referenced in production code exclusively inside their allow-listed callers,
// and that no exported or general dev-local authority setter exists anywhere in
// the repository.
//
// Residual risk (audit L-1): this guard pins setter/key names only. While
// AuthzRequest and AuthzService still live in package hub (before A3-p4),
// direct writes to their unexported fields (AuthzRequest.userSecretChain,
// AuthzService.devLocalAuthority, clamp cache.adminTier) from inside package
// hub are not intercepted by this guard; once A3-p4 moves authz into
// pkg/hub/internal/authz, the Go compiler closes direct field access for every
// caller outside authz. Server.devLocalAuthority remains unexported in package
// hub and is written only in Server.New (production) and authz_wiring_test.go.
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

	for typeName, caller := range authzDelegatedLiteralAllowed {
		if observed["literal:"+typeName+"@"+caller.file+":"+caller.fn] == 0 {
			violations = append(violations, fmt.Sprintf(
				"expected a %s composite literal in %s (%s), found 0 (update guard if the constructor moved or was renamed)",
				typeName, caller.file, caller.fn,
			))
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
					"pkg/hub/internal/authz/authz.go": `package authz
func (r AuthzRequest) WithUserSecretChain(c *PrecomputedUserSecretChain) AuthzRequest { return r }
`,
					"pkg/hub/internal/authz/decider.go": `package authz
func NewRealDeciderForTest(s, l, c any) any { return nil }
`,
					"pkg/hub/internal/authz/authztest/authztest.go": `package authztest
func RealDecider(st, l any) any { return authz.NewRealDeciderForTest(st, l, nil) }
`,
					"pkg/hub/internal/authz/authz_dev_local.go": `package authz
func (a *AuthzService) setDevLocalAuthorityForCensus(enabled bool) {}
`,
					"pkg/hub/internal/authz/authz_decision_audit.go": `package authz
type dryRunPreviewContextKey struct{}
func WithDryRunPreview(ctx any) any { return withValue(ctx, dryRunPreviewContextKey{}, true) }
func IsDryRunPreview(ctx any) bool { _ = dryRunPreviewContextKey{}; return false }
`,
					"pkg/hub/zz_alias_authz.go": `package hub
func withDryRunPreview(ctx any) any { return authz.WithDryRunPreview(ctx) }
func newReissueOverlay() any { return authz.NewReissueOverlay() }
`,
					"pkg/hub/material_runtime.go": `package hub
func (s *Server) authorizeRuntimeUserItem() { _ = r.WithUserSecretChain(nil) }
`,
					"pkg/hub/internal/authz/authz_delivery_census.go": `package authz
func (a *AuthzService) LaunchDeliveryCensus() { a.setDevLocalAuthorityForCensus(true) }
func (a *AuthzService) launchDeliveryCensusRow() { _, _ = a.NewLaunchDeliveryIdentity(nil, "", true) }
`,
					"pkg/hub/internal/authz/authz_delivery_credential.go": `package authz
func (a *AuthzService) NewHubDeliveryIdentity(ctx any, id string) (any, error) { return nil, nil }
func (a *AuthzService) NewLaunchDeliveryIdentity(ctx any, id string, fb bool) (any, error) { return a.NewHubDeliveryIdentity(ctx, id) }
`,
					"pkg/hub/material_delivery.go": `package hub
func (s *deliverySelector) mint() { _, _ = s.authz.NewLaunchDeliveryIdentity(nil, "", false) }
`,
					"hack/delivery-census/main.go": `package main
func run() { _, _ = hub.NewAuthzService(nil, nil).LaunchDeliveryCensus(nil, true) }
`,
					"pkg/hub/firecore_action.go": `package hub
func (s *Server) previewFireAction() { _ = withDryRunPreview(nil) }
`,
					"pkg/hub/triggerhandlers/handlers_trigger_simulate.go": `package triggerhandlers
func (a DryRunSourceAuthorizer) AuthorizeEventSource() { _ = authz.WithDryRunPreview(nil) }
func (e DryRunSourceEnricher) Enrich() { _ = authz.WithDryRunPreview(nil) }
func (c DryRunRecordedAuthorityChecker) CheckRecordedAuthority() { _ = authz.WithDryRunPreview(nil) }
`,
					"pkg/hub/internal/authz/authz_delegated_identity.go": `package authz
type delegatedRequestStateKey struct{}
type delegatedRouteAdmissionKey struct{}
type delegatedRouteTargetKey struct{}
func NewDelegatedAgentIdentity(c, g any) any { return nil }
func NewDelegatedRequestState(a any) any { return nil }
func ContextWithDelegatedState(ctx, st any) any { _ = delegatedRequestStateKey{}; return ctx }
func DelegatedStateFromContext(ctx any) any { _ = delegatedRequestStateKey{}; return nil }
func ContextWithDelegatedAdmission(ctx, e any) any { _ = delegatedRouteAdmissionKey{}; return ctx }
func DelegatedAdmissionFromContext(ctx any) any { _ = delegatedRouteAdmissionKey{}; return nil }
func ContextWithDelegatedTarget(ctx, t any) any { _ = delegatedRouteTargetKey{}; return ctx }
func DelegatedTargetFromContext(ctx any) any { _ = delegatedRouteTargetKey{}; return nil }
`,
					"pkg/hub/internal/authz/authz_delegated_list_state.go": `package authz
type listFilterCollectorKey struct{}
func NewListFilterCollector(p string) any { return nil }
func ContextWithListFilterCollector(ctx, c any) any { _ = listFilterCollectorKey{}; return ctx }
func ListFilterCollectorFromContext(ctx any) any { _ = listFilterCollectorKey{}; return nil }
func (c *ListFilterCollector) SetDelegatedListAdmission(rt string, sc any) error { return nil }
`,
					"pkg/hub/agent_delegation_list.go": `package hub
func (s *Server) delegatedListScope() { _ = c.SetDelegatedListAdmission("", nil) }
`,
					"pkg/hub/auth.go": `package hub
func UnifiedAuthMiddleware() { _ = ContextWithDelegatedState(nil, nil) }
func serveWorkloadDelegation() { _ = ContextWithWorkloadDelegationState(nil, nil) }
`,
					"pkg/hub/internal/authz/authz_offline_delegation.go": `package authz
type workloadDelegationStateKey struct{}
func NewOfflineGateFacts() any { return nil }
func NewWorkloadDelegationState() any { return nil }
func ContextWithWorkloadDelegationState(ctx, st any) any { _ = workloadDelegationStateKey{}; return ctx }
func WorkloadDelegationFromContext(ctx any) any { _ = workloadDelegationStateKey{}; return nil }
`,
					"pkg/hub/test_identity_offline_delegation.go": `package hub
func (a *workloadIssuerAuthenticator) offlineGrantorGate() { _ = NewOfflineGateFacts() }
`,
					"pkg/hub/test_identity_workload_issuer.go": `package hub
func (a *workloadIssuerAuthenticator) authenticate() { _ = NewWorkloadDelegationState() }
`,
					"pkg/hub/agent_delegation_routes.go": `package hub
func (s *Server) admitDelegatedRequest() {
	_ = ContextWithDelegatedAdmission(nil, nil)
	_ = ContextWithDelegatedTarget(nil, nil)
	_ = ContextWithListFilterCollector(nil, NewListFilterCollector(""))
}
`,
					"pkg/hub/agent_delegation.go": `package hub
func (s *Server) authenticateDelegatedAgentCredential() { _ = NewDelegatedRequestState(NewDelegatedAgentIdentity(nil, nil)) }
`,
					"pkg/hub/internal/authz/authz_agent_scope_reissue_overlay.go": `package authz
type reissueOverlayKey struct{}
func NewReissueOverlay() any { return nil }
func WithReissueOverlay(ctx, o any) any { _ = reissueOverlayKey{}; return ctx }
func ReissueOverlayFrom(ctx any) any { _ = reissueOverlayKey{}; return nil }
`,
					"pkg/hub/agent_scope_reissue_bulk.go": `package hub
func (s *Server) runScopeReissueBulk() { _ = WithReissueOverlay(nil, newReissueOverlay()) }
`,
					"pkg/hub/internal/authorize/authorize.go": `package authorize
func NewAuthorizeService(deps any) any { return nil }
`,
					"pkg/hub/zz_alias_authorize.go": `package hub
func newAuthorizeService(deps any) any { return authorize.NewAuthorizeService(deps) }
`,
					"pkg/hub/deps_authorize.go": `package hub
func (s *Server) authorizeSvc() any { return newAuthorizeService(nil) }
`,
				},
				wantErr: false,
			},
			{
				name: "unauthorized_set_delegated_list_admission",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged(c *ListFilterCollector) { _ = c.SetDelegatedListAdmission("agent", DelegatedListScope{}) }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_new_reissue_overlay",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged() { _ = authz.NewReissueOverlay() }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_new_hub_delivery_identity",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged(a *AuthzService) { _, _ = a.NewHubDeliveryIdentity(nil, "a1") }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_new_launch_delivery_identity",
				files: map[string]string{
					"cmd/scion/other.go": `package main
func forged(a *hub.AuthzService) { _, _ = a.NewLaunchDeliveryIdentity(nil, "a1", true) }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_with_reissue_overlay",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged() { _ = WithReissueOverlay(nil, nil) }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_reissue_overlay_key",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged() { _ = reissueOverlayKey{} }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_context_with_delegated_target",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged() { _ = ContextWithDelegatedTarget(nil, nil) }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_delegated_route_target_key",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged() { _ = delegatedRouteTargetKey{} }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_context_with_list_filter_collector",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged() { _ = ContextWithListFilterCollector(nil, nil) }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_list_filter_collector_key",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged() { _ = listFilterCollectorKey{} }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_new_list_filter_collector",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged() { _ = NewListFilterCollector("agent.read") }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_list_filter_collector_literal",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged() any { return &ListFilterCollector{itemPermission: "agent.read"} }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_context_with_workload_delegation_state",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged() { _ = ContextWithWorkloadDelegationState(nil, nil) }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_workload_delegation_state_key",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged() { _ = workloadDelegationStateKey{} }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_new_workload_delegation_state",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged() { _ = NewWorkloadDelegationState() }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_new_authorize_service",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged() { _ = authorize.NewAuthorizeService(nil) }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_new_authorize_service_alias",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged() { _ = newAuthorizeService(nil) }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_new_real_decider_for_test",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged() { _ = authz.NewRealDeciderForTest(nil, nil, nil) }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_new_offline_gate_facts",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged() { _ = NewOfflineGateFacts() }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_workload_delegation_state_literal",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged() any { return &WorkloadDelegationState{offlineGatePassed: true} }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_offline_gate_facts_literal",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged() any { return &OfflineGateFacts{adminScope: true} }
`,
				},
				wantErr: true,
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
				name: "unauthorized_hub_caller_launch_delivery_census",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func (s *Server) handler() { _, _ = s.GetAuthzService().LaunchDeliveryCensus(nil, true) }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_cmd_caller_launch_delivery_census",
				files: map[string]string{
					"cmd/scion/forged.go": `package main
func run() { _, _ = srv.GetAuthzService().LaunchDeliveryCensus(nil, true) }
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
				name: "unauthorized_direct_dry_run_preview_context_key",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
import "context"
func (s *Server) handler(ctx context.Context) context.Context {
	return context.WithValue(ctx, dryRunPreviewContextKey{}, true)
}
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_nested_web_dir_in_cmd",
				files: map[string]string{
					"cmd/scion/web/forged.go": `package web
func forged() { _ = r.WithUserSecretChain(nil) }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_nested_web_dir_in_hub",
				files: map[string]string{
					"pkg/hub/web/forged.go": `package web
func forged() { _ = r.WithUserSecretChain(nil) }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_top_level_web_go_file",
				files: map[string]string{
					"web/forged.go": `package web
func forged() { _ = r.WithUserSecretChain(nil) }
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
			{
				name: "unauthorized_delegated_state_setter",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func (s *Server) handler() { _ = ContextWithDelegatedState(nil, nil) }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_delegated_admission_setter",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func (s *Server) handler() { _ = ContextWithDelegatedAdmission(nil, nil) }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_delegated_state_context_key",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func (s *Server) handler() { _ = delegatedRequestStateKey{} }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_delegated_admission_context_key",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func (s *Server) handler() { _ = delegatedRouteAdmissionKey{} }
`,
				},
				wantErr: true,
			},
			{
				name: "unauthorized_new_delegated_agent_identity",
				files: map[string]string{
					"cmd/scion/forged.go": `package main
func run() { _ = hub.NewDelegatedAgentIdentity(nil, nil) }
`,
				},
				wantErr: true,
			},
			{
				name: "delegated_state_literal_outside_constructor",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged() { _ = &DelegatedRequestState{identity: x} }
`,
				},
				wantErr: true,
			},
			{
				name: "delegated_identity_literal_outside_constructor",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged() { _ = &DelegatedAgentIdentity{agentID: "x"} }
`,
				},
				wantErr: true,
			},
			{
				name: "delegated_identity_literal_in_other_authz_function",
				files: map[string]string{
					"pkg/hub/authz_delegated_identity.go": `package hub
func helper() { _ = DelegatedAgentIdentity{agentID: "x"} }
`,
				},
				wantErr: true,
			},
			{
				name: "delegated_state_empty_literal_is_not_pinned",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func zero() { _ = &DelegatedRequestState{} }
`,
				},
				wantErr: false,
			},
			{
				name: "unauthorized_new_delegated_request_state",
				files: map[string]string{
					"pkg/hub/other_handler.go": `package hub
func forged() { _ = NewDelegatedRequestState(nil) }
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
	// Recursive walk from the repository root skipping only top-level non-Go
	// trees (.git, .scion, docs-site, web/node_modules, web/dist, web/public)
	// and Go/JS fixture/dependency dirs (testdata, vendor, node_modules), so
	// every Go package — including top-level web/, nested web/ dirs, pkg/hub
	// subpackages, cmd/, pkg/, hack/, and extras/ modules — is scanned.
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
		declIdents := make(map[*ast.Ident]bool)

		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name != nil {
				declIdents[d.Name] = true
				enclosing = formatAuthzGuardFuncDecl(d)

				// No exported dev-local setter may exist anywhere, and the old
				// general AuthzService mutator must not return.
				name := d.Name.Name
				if strings.HasPrefix(name, "SetDevLocalAuthority") || strings.HasPrefix(name, "WithDevLocalAuthority") {
					pos := fset.Position(d.Name.Pos())
					violations = append(violations, fmt.Sprintf(
						"%s:%d: forbidden exported dev-local setter %s declared",
						displayPath, pos.Line, enclosing,
					))
				}
				if name == "setDevLocalAuthorityEnabled" {
					pos := fset.Position(d.Name.Pos())
					violations = append(violations, fmt.Sprintf(
						"%s:%d: forbidden production dev-local setter %s declared (use D2 construction-time DevLocalAuthority provider)",
						displayPath, pos.Line, enclosing,
					))
				}

				// Guarded setter may only be declared in its canonical declFile.
				if policy, guarded := authzInternalSetters[name]; guarded && displayPath != policy.declFile {
					pos := fset.Position(d.Name.Pos())
					violations = append(violations, fmt.Sprintf(
						"%s:%d: guarded setter %s declared outside %s",
						displayPath, pos.Line, name, policy.declFile,
					))
				}
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || ts.Name == nil {
					continue
				}
				declIdents[ts.Name] = true
				if policy, guarded := authzInternalSetters[ts.Name.Name]; guarded && displayPath != policy.declFile {
					pos := fset.Position(ts.Name.Pos())
					violations = append(violations, fmt.Sprintf(
						"%s:%d: guarded type %s declared outside %s",
						displayPath, pos.Line, ts.Name.Name, policy.declFile,
					))
				}
			}
		}

		// Track SelectorExpr.Sel identifiers so we don't double-report them
		// when ast.Inspect also visits sel.Sel as an *ast.Ident.
		seenSelIdents := make(map[*ast.Ident]bool)

		ast.Inspect(decl, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.CompositeLit:
				typeName := authzLiteralTypeName(node.Type)
				if allowed, pinned := authzDelegatedLiteralAllowed[typeName]; pinned && len(node.Elts) > 0 {
					if displayPath == allowed.file && enclosing == allowed.fn {
						observed["literal:"+typeName+"@"+allowed.file+":"+allowed.fn]++
					} else {
						where := "package-level declaration"
						if enclosing != "" {
							where = enclosing
						}
						violations = append(violations, fmt.Sprintf(
							"%s:%d: composite literal of %s in %s (only %s may build it)",
							displayPath, fset.Position(node.Pos()).Line, typeName, where, allowed.fn,
						))
					}
				}
			case *ast.SelectorExpr:
				if node.Sel == nil {
					return true
				}
				seenSelIdents[node.Sel] = true
				checkAuthzSetterRef(fset, displayPath, enclosing, node.Sel, &violations, observed)
			case *ast.Ident:
				if declIdents[node] || seenSelIdents[node] {
					return true
				}
				checkAuthzSetterRef(fset, displayPath, enclosing, node, &violations, observed)
			}
			return true
		})
	}
	return violations, observed, nil
}

// authzLiteralTypeName returns the type name of a composite literal type (T,
// pkg.T, *T).
func authzLiteralTypeName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return x.Sel.Name
	case *ast.StarExpr:
		return authzLiteralTypeName(x.X)
	}
	return ""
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
