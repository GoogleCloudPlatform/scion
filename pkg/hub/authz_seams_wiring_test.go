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
	"context"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
)

// TestAuthzSeamsWiring_C3 verifies sec-review-3 C3:
//   - NewAuthzService configures all four hub capability seams (non-nil).
//   - A bare &AuthzService{} reports SeamsConfigured() == false and fails
//     closed on *DevUser and *agentIdentityWrapper requests (as well as
//     attestation, caller lookup, and agent-identity minting).
func TestAuthzSeamsWiring_C3(t *testing.T) {
	svc := NewAuthzService(nil, nil)
	assert.True(t, svc.SeamsConfigured(), "NewAuthzService must configure all seams")

	bare := &AuthzService{}
	assert.False(t, bare.SeamsConfigured(), "bare &AuthzService{} must not report seams configured")

	ctx := context.Background()
	devUser := NewDevUser(DevUserConfig{Username: "dev", DisplayName: "Dev", Email: "dev@localhost"})
	agentJWT := &agentIdentityWrapper{AgentTokenClaims: &AgentTokenClaims{
		Claims:    jwt.Claims{Subject: tid("c3-agent"), ID: "jti-c3"},
		ProjectID: tid("c3-project"),
		Scopes:    []AgentTokenScope{ScopeAgentStatusUpdate},
		Ancestry:  []string{tid("c3-user")},
	}}
	res := Resource{Type: "project", ID: tid("c3-project")}

	// Bare &AuthzService{} must deny *DevUser via both CheckAccess and Decide.
	devCheck := bare.CheckAccess(ctx, devUser, res, ActionRead)
	assert.False(t, devCheck.Allowed, "bare &AuthzService{} must deny *DevUser via CheckAccess")

	devDecide := bare.Decide(ctx, AuthzRequest{
		Principal:  PrincipalContext{Kind: PrincipalKindDev, ID: devUser.ID(), Identity: devUser},
		Credential: CredentialContext{Kind: CredentialKindDev},
		Resource:   res,
		Action:     ActionRead,
	})
	assert.False(t, devDecide.Allowed, "bare &AuthzService{} must deny *DevUser via Decide")

	// Bare &AuthzService{} must deny *agentIdentityWrapper via both CheckAccess and Decide.
	agentCheck := bare.CheckAccess(ctx, agentJWT, res, ActionRead)
	assert.False(t, agentCheck.Allowed, "bare &AuthzService{} must deny *agentIdentityWrapper via CheckAccess")

	agentDecide := bare.Decide(ctx, AuthzRequest{
		Principal:  PrincipalContext{Kind: PrincipalKindAgent, ID: agentJWT.ID(), Identity: agentJWT},
		Credential: CredentialContext{Kind: CredentialKindAgentJWT, ID: agentJWT.TokenID()},
		Resource:   res,
		Action:     ActionRead,
	})
	assert.False(t, agentDecide.Allowed, "bare &AuthzService{} must deny *agentIdentityWrapper via Decide")

	// Nil seams fail closed on every helper.
	assert.False(t, bare.attested(devUser))
	assert.False(t, bare.attested(agentJWT))
	assert.Nil(t, bare.callerIdentity(contextWithIdentity(ctx, devUser)))
	assert.Nil(t, bare.storedAgent(&store.Agent{ID: tid("c3-stored"), ProjectID: tid("c3-project")}))
	assert.Nil(t, bare.agentTokenIdentity(tid("c3-agent"), tid("c3-project"), []string{tid("c3-user")}, nil))
}
