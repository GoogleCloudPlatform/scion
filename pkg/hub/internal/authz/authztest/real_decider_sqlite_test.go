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

package authztest_test

import (
	"context"
	"log/slog"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz/authztest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRealDecider_SingleResourceAllowAndDeny_BatchReadFailsLoudly(t *testing.T) {
	ctx := context.Background()
	st, err := hubtestutil.OpenMigratedTestStore(t)
	require.NoError(t, err)

	readerID := api.NewUUID()
	outsiderID := api.NewUUID()
	hubtestutil.SystemRoleUserWithPermissions(t, st, readerID, []string{"agent.read"})
	hubtestutil.SystemRoleUserWithPermissions(t, st, outsiderID, nil)

	reader := principal.NewAuthenticatedUser(readerID, "reader@example.com", "Reader", "member", "web")
	outsider := principal.NewAuthenticatedUser(outsiderID, "outsider@example.com", "Outsider", "member", "web")
	agentRes := authzkernel.Resource{Type: "agent", ID: "a-1", ParentType: "project", ParentID: "p-1"}

	svc := authztest.RealDecider(st, slog.Default())
	require.NotNil(t, svc)
	assert.False(t, svc.SeamsConfigured())

	// CheckAccess: exercises both allow and deny against the real store.
	allowDec := svc.CheckAccess(ctx, reader, agentRes, authzkernel.ActionRead)
	assert.True(t, allowDec.Allowed, "permitted user should be allowed by CheckAccess: reason=%q", allowDec.Reason)

	denyDec := svc.CheckAccess(ctx, outsider, agentRes, authzkernel.ActionRead)
	assert.False(t, denyDec.Allowed, "unpermitted user should be denied by CheckAccess")

	// CheckAccessWithEvidence: exercises both allow and deny.
	allowEv := svc.CheckAccessWithEvidence(ctx, reader, agentRes, authzkernel.ActionRead, authz.TargetScopeEvidence{})
	assert.True(t, allowEv.Allowed, "permitted user should be allowed by CheckAccessWithEvidence: reason=%q", allowEv.Reason)

	denyEv := svc.CheckAccessWithEvidence(ctx, outsider, agentRes, authzkernel.ActionRead, authz.TargetScopeEvidence{})
	assert.False(t, denyEv.Allowed, "unpermitted user should be denied by CheckAccessWithEvidence")

	// Decide: exercises both allow and deny.
	allowReq := authz.AuthzRequest{
		Principal:  svc.PrincipalContext(reader),
		Credential: svc.CredentialContext(reader),
		Resource:   agentRes,
		Action:     authzkernel.ActionRead,
	}
	assert.True(t, svc.Decide(ctx, allowReq).Allowed, "permitted user should be allowed by Decide")

	denyReq := authz.AuthzRequest{
		Principal:  svc.PrincipalContext(outsider),
		Credential: svc.CredentialContext(outsider),
		Resource:   agentRes,
		Action:     authzkernel.ActionRead,
	}
	assert.False(t, svc.Decide(ctx, denyReq).Allowed, "unpermitted user should be denied by Decide")

	// Embedded *authz.AuthzService methods (e.g. SourceEffectCeiling used by
	// pkg/hub/scheduler) remain accessible.
	_, _, err = svc.SourceEffectCeiling(ctx, reader)
	require.NoError(t, err)

	// Batch reads fail loudly even for the user whom CheckAccess allows.
	allowed, err := svc.AuthorizeReadBatch(ctx, reader, []authzkernel.Resource{agentRes})
	require.Error(t, err, "AuthorizeReadBatch on RealDecider must fail loudly rather than silently denying")
	assert.ErrorIs(t, err, authztest.ErrRealDeciderBatchReadUnsupported)
	assert.Nil(t, allowed)
	assert.ErrorContains(t, err, "authztest.RealDecider")
	assert.ErrorContains(t, err, "C1")

	listAllowed, err := svc.AuthorizeListReadBatch(ctx, reader, []authzkernel.Resource{agentRes})
	require.Error(t, err, "AuthorizeListReadBatch on RealDecider must fail loudly rather than silently denying")
	assert.ErrorIs(t, err, authztest.ErrRealDeciderBatchReadUnsupported)
	assert.Nil(t, listAllowed)
	assert.ErrorContains(t, err, "authztest.RealDecider")
	assert.ErrorContains(t, err, "C1")
}
