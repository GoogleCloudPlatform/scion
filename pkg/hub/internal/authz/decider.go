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

package authz

import (
	"context"
	"log/slog"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	principal "github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Decider is the read-only authorization decision surface consumed by the
// authorize core (pkg/hub/internal/authorize). It lives in internal/authz
// rather than internal/hubdeps because hubdeps is a leaf imported by authz
// (putting Decider there would create an import cycle).
//
// *AuthzService is the production implementation; authztest.FakeAuthorizer is
// the deny-all-by-default test double.
type Decider interface {
	// CheckAccess evaluates a resource/action access check (used by
	// authorizeWithMessage, authorizeReadAction, authorizeUserToAgent,
	// scheduledTargetReadable, resolveCatalogListScope).
	CheckAccess(ctx context.Context, identity principal.Identity, resource authzkernel.Resource, action authzkernel.Action) Decision
	// CheckAccessWithEvidence evaluates an access check with explicit target
	// scope evidence (used by authorizeWithEvidence).
	CheckAccessWithEvidence(ctx context.Context, identity principal.Identity, resource authzkernel.Resource, action authzkernel.Action, evidence TargetScopeEvidence) Decision
	// Decide evaluates a pre-built AuthzRequest (used by agentCreateDecision,
	// authorizeAgentTargetAction, agentFullHistoryDecide,
	// authorizeDelegatedAgentMessage, hasCatalogWideListAccess).
	Decide(ctx context.Context, request AuthzRequest) Decision
	// AuthorizeReadBatch evaluates read access for a batch of resources (used by
	// hub list-filtering handlers such as groups, conversion plans, and runtime
	// brokers).
	AuthorizeReadBatch(ctx context.Context, identity principal.Identity, resources []authzkernel.Resource) ([]bool, error)
	// UatMessageGate applies user-access-token message gating before normal
	// CheckAccess (used by authorizeUserToAgent).
	UatMessageGate(ctx context.Context, scoped *principal.ScopedUserIdentity, target authzkernel.Resource) *Decision
	// MessageAncestorProjectAccess checks ancestor-project messaging access
	// (used by authorizeUserToAgent).
	MessageAncestorProjectAccess(ctx context.Context, sender principal.Identity, projectID string, target authzkernel.Resource) (admitted bool, fault bool)
	// ProjectMembershipEvidence checks project membership for self-scoped
	// permissions (used by selfScopeCheck.decide).
	ProjectMembershipEvidence(ctx context.Context, principal authzkernel.PrincipalContext, projectID string) (bool, ProjectAccessSource, error)
	// ResolveCatalogReadListScopes resolves SQL-level catalog list scopes and
	// project exclusions (used by resolveCatalogListScope).
	ResolveCatalogReadListScopes(ctx context.Context, identity principal.Identity, resourceType, readPermissionID string) (ListScopeResult, error)
}

var _ Decider = (*AuthzService)(nil)

// NewRealDeciderForTest constructs a real *AuthzService over s with zero
// security wiring and no hub identity seams (native principal-owned and
// authz-owned classification only; hub-owned identity types fail closed).
//
// It panics if called outside a test binary (testing.Testing() == false) as
// defence in depth on top of static containment: its sole permitted non-test
// caller is pkg/hub/internal/authz/authztest.RealDecider, pinned by
// authzInternalSetters in authz_internal_setters_guard_test.go, and authztest
// is a testsupport package (enforced non-prod-importable by dag.txt and
// authztest/no_hub_import_test.go).
func NewRealDeciderForTest(s store.Store, logger *slog.Logger, callers hubdeps.Callers) *AuthzService {
	return newRealDeciderForTest(testing.Testing(), s, logger, callers)
}

func newRealDeciderForTest(inTestBinary bool, s store.Store, logger *slog.Logger, callers hubdeps.Callers) *AuthzService {
	if !inTestBinary {
		panic("authz.NewRealDeciderForTest may only be called from tests")
	}
	svc := &AuthzService{
		store:                   WrapAuthzStoreWithTestFixtureClampWired(s, TestAdminTierHooks{}, nil, callers),
		logger:                  logger,
		DecisionAuditSampleRate: 1.0,
		legacyDeliveryLog:       NewDeliveryLogDedup(legacyDeliveryLogDedupSize, legacyDeliveryLogDedupWindow),
	}
	if err := svc.RegisterProgenyAdapter(SkillProgenyAdapter{}); err != nil {
		if logger != nil {
			logger.Error("failed to register skill progeny adapter", "error", err)
		}
	}
	return svc
}
