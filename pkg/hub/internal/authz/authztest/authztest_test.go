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

package authztest_test

import (
	"context"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz/authztest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFakeAuthorizer_DefaultDenyAll(t *testing.T) {
	ctx := context.Background()
	user := principal.NewAuthenticatedUser("u-1", "u1@example.com", "User 1", "member", "web")
	res := authzkernel.Resource{Type: "agent", ID: "a-1"}

	f := authztest.NewFakeAuthorizer()

	d := f.CheckAccess(ctx, user, res, authzkernel.ActionRead)
	assert.False(t, d.Allowed)
	assert.Equal(t, authztest.DefaultDenyReason, d.Reason)

	d = f.CheckAccessWithEvidence(ctx, user, res, authzkernel.ActionRead, authz.TargetScopeEvidence{})
	assert.False(t, d.Allowed)
	assert.Equal(t, authztest.DefaultDenyReason, d.Reason)

	d = f.Decide(ctx, authz.AuthzRequest{Resource: res, Action: authzkernel.ActionRead})
	assert.False(t, d.Allowed)
	assert.Equal(t, authztest.DefaultDenyReason, d.Reason)

	batch, err := f.AuthorizeReadBatch(ctx, user, []authzkernel.Resource{res, {Type: "template", ID: "t-1"}})
	require.NoError(t, err)
	assert.Equal(t, []bool{false, false}, batch)

	gate := f.UatMessageGate(ctx, nil, res)
	require.NotNil(t, gate)
	assert.False(t, gate.Allowed)

	admitted, fault := f.MessageAncestorProjectAccess(ctx, user, "p-1", res)
	assert.False(t, admitted)
	assert.False(t, fault)

	hasMem, src, err := f.ProjectMembershipEvidence(ctx, authzkernel.PrincipalContext{ID: "u-1"}, "p-1")
	require.NoError(t, err)
	assert.False(t, hasMem)
	assert.Empty(t, src)

	scopes, err := f.ResolveCatalogReadListScopes(ctx, user, "template", "template.read")
	require.NoError(t, err)
	assert.True(t, scopes.Scopes.IsNone())
}

func TestFakeAuthorizer_AllowAndExplicitDeny(t *testing.T) {
	ctx := context.Background()
	user := principal.NewAuthenticatedUser("u-1", "u1@example.com", "User 1", "member", "web")
	agentRes := authzkernel.Resource{Type: "agent", ID: "a-1"}
	tmplRes := authzkernel.Resource{Type: "template", ID: "t-1"}

	f := authztest.NewFakeAuthorizer(
		authztest.WithAllow(authztest.MatchResource("agent")),
		authztest.WithDeny(authztest.MatchResourceAction("agent", authzkernel.ActionDelete), "explicit delete deny"),
	)

	// Positive control: read on agent is allowed.
	d := f.CheckAccess(ctx, user, agentRes, authzkernel.ActionRead)
	assert.True(t, d.Allowed)

	// Explicit WithDeny overrides the broader WithAllow.
	d = f.CheckAccess(ctx, user, agentRes, authzkernel.ActionDelete)
	assert.False(t, d.Allowed)
	assert.Equal(t, "explicit delete deny", d.Reason)

	// AuthorizeReadBatch reflects per-resource matching.
	batch, err := f.AuthorizeReadBatch(ctx, user, []authzkernel.Resource{agentRes, tmplRes})
	require.NoError(t, err)
	assert.Equal(t, []bool{true, false}, batch)
}

func TestRealDecider_ConstructsNativeService(t *testing.T) {
	svc := authztest.RealDecider(nil, nil)
	require.NotNil(t, svc)
	// No hub seams are injected (no fake classifier); native principal types
	// still classify, while nil store fails closed.
	assert.False(t, svc.SeamsConfigured())
	user := principal.NewAuthenticatedUser("u-1", "u1@example.com", "User 1", "member", "web")
	d := svc.CheckAccess(context.Background(), user, authzkernel.Resource{Type: "agent", ID: "a-1"}, authzkernel.ActionRead)
	assert.False(t, d.Allowed)
}

func TestRealDecider_AuthorizeReadBatch_FailsLoudly(t *testing.T) {
	ctx := context.Background()
	svc := authztest.RealDecider(nil, nil)
	require.NotNil(t, svc)

	user := principal.NewAuthenticatedUser("u-1", "u1@example.com", "User 1", "member", "web")
	resources := []authzkernel.Resource{{Type: "agent", ID: "a-1"}}

	// Calling AuthorizeReadBatch directly and through authz.Decider must fail
	// loudly instead of silently returning []bool{false} with nil error.
	var dec authz.Decider = svc
	for _, tc := range []struct {
		name string
		id   principal.Identity
		call func(principal.Identity) ([]bool, error)
	}{
		{
			name: "AuthorizeReadBatch/with_user",
			id:   user,
			call: func(id principal.Identity) ([]bool, error) { return svc.AuthorizeReadBatch(ctx, id, resources) },
		},
		{
			name: "AuthorizeReadBatch/nil_identity",
			id:   nil,
			call: func(id principal.Identity) ([]bool, error) { return svc.AuthorizeReadBatch(ctx, id, resources) },
		},
		{
			name: "AuthorizeReadBatch/via_Decider_interface",
			id:   user,
			call: func(id principal.Identity) ([]bool, error) { return dec.AuthorizeReadBatch(ctx, id, resources) },
		},
		{
			name: "AuthorizeListReadBatch/with_user",
			id:   user,
			call: func(id principal.Identity) ([]bool, error) { return svc.AuthorizeListReadBatch(ctx, id, resources) },
		},
		{
			name: "AuthorizeListReadBatch/nil_identity",
			id:   nil,
			call: func(id principal.Identity) ([]bool, error) { return svc.AuthorizeListReadBatch(ctx, id, resources) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			allowed, err := tc.call(tc.id)
			require.Error(t, err, "batch read on RealDecider must fail loudly rather than silently denying")
			assert.ErrorIs(t, err, authztest.ErrRealDeciderBatchReadUnsupported)
			assert.Nil(t, allowed)
			assert.ErrorContains(t, err, "authztest.RealDecider")
			assert.ErrorContains(t, err, "batch read")
			assert.ErrorContains(t, err, "no caller identity")
			assert.ErrorContains(t, err, "C1")
		})
	}
}
