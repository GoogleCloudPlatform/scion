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

//go:build !no_sqlite

package gcp

import (
	"context"
	"go/ast"
	"go/parser"
	gotoken "go/token"
	"os"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz/authztest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEvaluateResourceParentCeiling_UnmappedOrMismatchedDenies: a resource of
// another type, or a mapping without an evaluator, denies with
// ceiling_error and never reaches an evaluator.
func TestEvaluateResourceParentCeiling_UnmappedOrMismatchedDenies(t *testing.T) {
	deps := newTestDeps(t)
	authzSvc, ok := deps.Authz().(*authztest.RealAuthzService)
	require.True(t, ok)

	m, ok := authz.ResourceParentCeilingFor("gcp_service_account.use")
	require.True(t, ok)

	d := authzSvc.EvaluateResourceParentCeiling(context.Background(), m, hubtestutil.TID("agent"), authzkernel.Resource{Type: "secret", ID: hubtestutil.TID("sa")})
	assert.False(t, d.Allowed)
	assert.Equal(t, authz.DenyCauseCeilingError, d.DenyCause)
	assert.Equal(t, authz.ParentProofKindParentPermission, d.Proof.Kind, "the deny proof names its kind, as EvaluateServiceAccountParentCeiling's do")

	unknown := authz.ResourceParentCeiling{DecisionPermission: "made.up", ParentPermission: "made.parent", ResourceType: "secret"}
	d = authzSvc.EvaluateResourceParentCeiling(context.Background(), unknown, hubtestutil.TID("agent"), authzkernel.Resource{Type: "secret", ID: hubtestutil.TID("x")})
	assert.False(t, d.Allowed)
	assert.Equal(t, authz.DenyCauseCeilingError, d.DenyCause)
	assert.Equal(t, authz.ParentProofKindParentPermission, d.Proof.Kind)
}

// TestApplyResourceParentCeiling_NonAgentIdentityDenies: an agent-kind
// principal whose identity is not an AgentIdentity reaches step 10 with no
// agent, which denies with ceiling_error instead of leaving the allow
// unchecked; so does a typed nil agent.
func TestApplyResourceParentCeiling_NonAgentIdentityDenies(t *testing.T) {
	deps := newTestDeps(t)
	authzSvc, ok := deps.Authz().(*authztest.RealAuthzService)
	require.True(t, ok)

	m, ok := authz.ResourceParentCeilingFor("gcp_service_account.use")
	require.True(t, ok)
	resource := authzkernel.Resource{Type: "gcp_service_account", ID: hubtestutil.TID("non-agent-sa")}

	var typedNil *fakeAgentIdentity
	for name, agent := range map[string]principal.AgentIdentity{"nil": nil, "typed nil": typedNil} {
		t.Run(name, func(t *testing.T) {
			d := authzSvc.ApplyResourceParentCeiling(context.Background(), m, agent, resource, authz.Decision{Allowed: true})
			assert.False(t, d.Allowed)
			assert.Equal(t, authz.DeniedByDelegationCeiling, d.DeniedBy)
			assert.Equal(t, authz.DenyCauseCeilingError, d.DenyCause)
			require.NotNil(t, d.ParentProof())
			assert.Equal(t, authz.ParentProofKindParentPermission, d.ParentProof().Kind)
		})
	}
}

// TestParentSourceActAsPrincipal covers the actAs caller built from a
// recorded source: a user with its email; an agent with its own assign-mode
// email or none; a deleted agent, an unknown kind or an empty ID is an error.
func TestParentSourceActAsPrincipal(t *testing.T) {
	deps := newTestDeps(t)
	svc := New(deps)
	seed := seedT4bMintAgent(t, deps, "source-principal")
	ctx := context.Background()

	p, err := svc.ParentSourceActAsPrincipal(ctx, authz.ProvenancePrincipal{Kind: store.DelegationPrincipalUser, ID: seed.UserID})
	require.NoError(t, err)
	assert.Equal(t, store.Principal{Kind: store.PrincipalUser, ID: seed.UserID, Email: "source-principal@test.com"}, p)

	p, err = svc.ParentSourceActAsPrincipal(ctx, authz.ProvenancePrincipal{Kind: store.DelegationPrincipalAgent, ID: seed.AgentID})
	require.NoError(t, err)
	assert.Equal(t, store.PrincipalAgent, p.Kind)
	assert.Equal(t, seed.SA.Email, p.ServiceAccountEmail, "an assign-mode agent acts as its own account")

	a, err := deps.Store().GetAgent(ctx, seed.AgentID)
	require.NoError(t, err)
	a.AppliedConfig.GCPIdentity.MetadataMode = store.GCPMetadataModePassthrough
	require.NoError(t, deps.Store().UpdateAgent(ctx, a))
	p, err = svc.ParentSourceActAsPrincipal(ctx, authz.ProvenancePrincipal{Kind: store.DelegationPrincipalAgent, ID: seed.AgentID})
	require.NoError(t, err)
	assert.Empty(t, p.ServiceAccountEmail, "a passthrough agent has no account of its own")

	now := time.Now().UTC().Truncate(time.Microsecond)
	n, err := deps.Store().FinalizeAgentDeletion(ctx, seed.AgentID, store.DeletionPredicate{}, store.DeletionFinalizeSoft, store.DeletionFields{
		DeletedAt: &now,
	}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	_, err = svc.ParentSourceActAsPrincipal(ctx, authz.ProvenancePrincipal{Kind: store.DelegationPrincipalAgent, ID: seed.AgentID})
	assert.Error(t, err)

	_, err = svc.ParentSourceActAsPrincipal(ctx, authz.ProvenancePrincipal{Kind: "group", ID: seed.UserID})
	assert.Error(t, err)
	_, err = svc.ParentSourceActAsPrincipal(ctx, authz.ProvenancePrincipal{Kind: store.DelegationPrincipalUser})
	assert.Error(t, err)
	_, err = svc.ParentSourceActAsPrincipal(ctx, authz.ProvenancePrincipal{Kind: store.DelegationPrincipalUser, ID: hubtestutil.TID("nobody")})
	assert.Error(t, err)
}

// TestAgentGCPToken_EndpointsCallMintAuthority pins that both mint handlers
// call AuthorizeAgentGCPMint, so neither can drift from the other.
func TestAgentGCPToken_EndpointsCallMintAuthority(t *testing.T) {
	src, err := os.ReadFile("handlers_gcp_identity.go")
	require.NoError(t, err)
	fset := gotoken.NewFileSet()
	file, err := parser.ParseFile(fset, "handlers_gcp_identity.go", src, 0)
	require.NoError(t, err)
	bodies := map[string]string{}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		bodies[fn.Name.Name] = string(src[fset.Position(fn.Body.Pos()).Offset:fset.Position(fn.Body.End()).Offset])
	}
	for _, name := range []string{"HandleAgentGCPToken", "HandleAgentGCPIdentityToken"} {
		body, ok := bodies[name]
		require.True(t, ok, "%s exists", name)
		assert.Contains(t, body, "svc.AuthorizeAgentGCPMint(", "%s calls the mint authority", name)
	}
}
