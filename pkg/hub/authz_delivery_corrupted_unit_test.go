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

package hub

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newPureDeliveryAuthz(t *testing.T, st store.Store) *AuthzService {
	t.Helper()
	seams := authzSeams{
		Classifier: withStoreStubClassifier{},
		Attestor:   withStoreStubAttestor{},
		Callers:    withStoreStubCallers{},
		Identities: matAssocStubIdentities{},
	}
	return newAuthzServiceWithSeams(st, slog.Default(), seams, authzWiring{})
}

// TestHubDelivery_CorruptedCredentialsRefused pins the defensive branches in
// hubDeliverySourceHolds, checkDelegationCeiling (step-10 gate), and Decide
// (step 0b) when a *hubDeliveryIdentity has nil evidence, mismatched/empty
// bound agent ID, or empty project ID.
func TestHubDelivery_CorruptedCredentialsRefused(t *testing.T) {
	ctx := context.Background()
	st, err := hubtestutil.OpenMigratedTestStore(t)
	require.NoError(t, err)

	ownerID := api.NewUUID()
	projectID := api.NewUUID()
	validAgentID := api.NewUUID()
	otherAgentID := api.NewUUID()
	secretID := api.NewUUID()
	envVarID := api.NewUUID()
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID: ownerID, Email: "hd-corrupt@test.local", DisplayName: "Owner", Status: store.UserStatusActive,
	}))
	require.NoError(t, st.CreateProject(ctx, &store.Project{
		ID: projectID, Name: "hd-corrupt-proj", Slug: "hd-corrupt-proj", OwnerID: ownerID,
	}))
	ag := &store.Agent{
		ID: validAgentID, Slug: "hd-corrupt-agent", Name: "hd-corrupt-agent",
		ProjectID: projectID, OwnerID: ownerID, Ancestry: []string{ownerID},
	}
	require.NoError(t, st.CreateAgent(ctx, ag))

	authz := newPureDeliveryAuthz(t, st)
	failing := newPureDeliveryAuthz(t, &hubstorefakes.HookStore{
		Store: st,
		OnGetUser: func(context.Context, string) (*store.User, error) {
			return nil, errors.New("injected user error")
		},
		OnGetAgent: func(context.Context, string) (*store.Agent, error) {
			return nil, errors.New("injected agent error")
		},
	})

	baseIdentity := func() *hubDeliveryIdentity {
		return &hubDeliveryIdentity{
			agentID:              validAgentID,
			deliveryProjectID:    projectID,
			deliveryAncestry:     []string{ownerID},
			deliveryOriginUserID: ownerID,
			deliveryBoundAgentID: validAgentID,
			evidence:             &matAssocStubAgentIdentity{agent: ag},
			evidenceAgent:        ag,
		}
	}

	secretRes := Resource{Type: "secret", ID: secretID}
	src := &SharingSource{Kind: "secret", ID: secretID, OwnerID: ownerID, Policy: SharingPolicyOptInRequired, OptedIn: true}

	t.Run("stage4/no_evidence", func(t *testing.T) {
		x := baseIdentity()
		x.evidence = nil
		holds, detail := authz.hubDeliverySourceHolds(ctx, x, src, secretRes, ActionDeliver, "secret.deliver")
		assert.False(t, holds)
		assert.Equal(t, "delivery credential has no stored-agent evidence", detail)
	})
	t.Run("stage4/wrong_bound", func(t *testing.T) {
		x := baseIdentity()
		x.deliveryBoundAgentID = otherAgentID
		holds, detail := authz.hubDeliverySourceHolds(ctx, x, src, secretRes, ActionDeliver, "secret.deliver")
		assert.False(t, holds)
		assert.Equal(t, "delivery credential is bound to a different agent", detail)
	})

	gateCases := []struct {
		name       string
		identity   *hubDeliveryIdentity
		agentIDArg string
		wantReason string
	}{
		{
			name:       "wrong_bound",
			identity:   func() *hubDeliveryIdentity { h := baseIdentity(); h.deliveryBoundAgentID = otherAgentID; return h }(),
			wantReason: "delivery credential is bound to a different agent",
		},
		{
			name:       "empty_bound",
			identity:   func() *hubDeliveryIdentity { h := baseIdentity(); h.deliveryBoundAgentID = ""; return h }(),
			wantReason: "delivery credential is bound to a different agent",
		},
		{
			name:       "identity_agentID_differs_from_bound_and_argument",
			identity:   func() *hubDeliveryIdentity { h := baseIdentity(); h.deliveryBoundAgentID = otherAgentID; return h }(),
			agentIDArg: otherAgentID,
			wantReason: "delivery credential is bound to a different agent",
		},
		{
			name:       "empty_project",
			identity:   func() *hubDeliveryIdentity { h := baseIdentity(); h.deliveryProjectID = ""; return h }(),
			wantReason: "delivery credential has no project",
		},
	}
	for _, tc := range gateCases {
		for _, svc := range []struct {
			name string
			a    *AuthzService
		}{{"fixture_store", authz}, {"failing_store", failing}} {
			t.Run("step10/"+tc.name+"/"+svc.name, func(t *testing.T) {
				agentIDArg := tc.agentIDArg
				if agentIDArg == "" {
					agentIDArg = validAgentID
				}
				req := AuthzRequest{
					Principal:  svc.a.principalContext(tc.identity),
					Credential: svc.a.credentialContext(tc.identity),
					Resource:   secretRes,
					Action:     ActionDeliver,
					Permission: "secret.deliver",
				}
				var cause DenyCause
				allowed, reason, cerr := svc.a.checkDelegationCeiling(ctx, req, "secret.deliver", agentIDArg, nil, &cause)
				require.NoError(t, cerr)
				assert.False(t, allowed)
				assert.Equal(t, tc.wantReason, reason)
				assert.Equal(t, DenyCause(""), cause)
			})
		}
	}

	t.Run("step0b/wrong_bound_agent_denied", func(t *testing.T) {
		h := baseIdentity()
		h.deliveryBoundAgentID = otherAgentID
		for _, tc := range []struct {
			perm string
			res  Resource
		}{
			{"secret.deliver", secretRes},
			{"env_var.deliver", Resource{Type: "env_var", ID: envVarID}},
		} {
			t.Run(tc.perm, func(t *testing.T) {
				req := AuthzRequest{
					Principal:  authz.principalContext(h),
					Credential: CredentialContext{Kind: CredentialKindHubDelivery, Type: string(CredentialKindHubDelivery)},
					Resource:   tc.res,
					Action:     ActionDeliver,
					Permission: tc.perm,
				}
				d := authz.Decide(ctx, req)
				assert.False(t, d.Allowed, "reason %q", d.Reason)
				assert.Equal(t, "delivery credential is bound to a different agent", d.Reason)
			})
		}
	})

	t.Run("nil_evidence/stage2_and_progeny_fact", func(t *testing.T) {
		noEv := baseIdentity()
		noEv.evidence = nil
		pc := PrincipalContext{Kind: PrincipalKindAgent, ID: noEv.ID(), Identity: noEv}
		for perm := range hubDeliveryPermissionIDs {
			assert.False(t, relationshipStageAncestryAttestedWith(authz.att, pc, perm),
				"stage 2 must not attest a hub_delivery principal with no evidence for %q", perm)
		}
		var progeny relationshipCandidate
		var found bool
		for _, c := range authz.relationshipCandidates(pc, secretRes, ActionDeliver, "secret.deliver") {
			if c.rule == RelationshipRuleProgeny {
				progeny, found = c, true
				break
			}
		}
		require.True(t, found)
		var rejectedBy string
		_, ok, _ := authz.runRelationshipStages(ctx, pc, "agent", secretRes, ActionDeliver, "secret.deliver", nil, progeny, nil,
			func(kind, _ string) { rejectedBy = kind })
		assert.False(t, ok)
		assert.Equal(t, RelationshipRejectUntrustedAncestry, rejectedBy)

		require.NotNil(t, progeny.fact)
		s, holds, detail, err := progeny.fact(ctx)
		require.NoError(t, err)
		assert.False(t, holds)
		assert.Nil(t, s)
		assert.Equal(t, "delivery credential has no stored-agent evidence", detail)
	})
}
