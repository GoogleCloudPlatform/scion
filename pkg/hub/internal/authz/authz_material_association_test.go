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

package authz

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMaterialAssociation_FactDefensiveBranches: the association fact's
// defensive branches, each reached by one fault against an admitted
// control. Most cannot be reached through NewHubDeliveryIdentity and
// materialAssociationCandidate, so the fact is called directly.
func TestMaterialAssociation_FactDefensiveBranches(t *testing.T) {
	ctx := context.Background()
	st, err := hubtestutil.OpenMigratedTestStore(t)
	require.NoError(t, err)
	ownerID := api.NewUUID()
	projectID := api.NewUUID()
	agentID := api.NewUUID()
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID: ownerID, Email: "mat-assoc-owner@test.local", DisplayName: "Owner", Status: store.UserStatusActive,
	}))
	require.NoError(t, st.CreateProject(ctx, &store.Project{
		ID: projectID, Name: "mat-assoc-proj", Slug: "mat-assoc-proj", OwnerID: ownerID,
	}))
	agent := &store.Agent{
		ID: agentID, Slug: "mat-assoc-agent", Name: "mat-assoc-agent",
		ProjectID: projectID, OwnerID: ownerID, Ancestry: []string{ownerID},
	}
	require.NoError(t, st.CreateAgent(ctx, agent))

	authz := NewAuthzServiceWithSeams(st, slog.Default(), noOpTestSeams(), AuthzWiring{})
	h := &HubDeliveryIdentity{
		agentID:              agentID,
		deliveryProjectID:    projectID,
		deliveryAncestry:     []string{ownerID},
		deliveryOriginUserID: ownerID,
		deliveryBoundAgentID: agentID,
		evidence:             &HubDeliveryIdentity{agentID: agentID, deliveryProjectID: projectID},
		evidenceAgent:        agent,
	}

	secretID := api.NewUUID()
	require.NoError(t, st.CreateSecret(ctx, &store.Secret{
		ID:             secretID,
		Key:            "MD_FACT_DF",
		Scope:          store.ScopeProject,
		ScopeID:        projectID,
		EncryptedValue: "enc",
		SecretType:     store.SecretTypeEnvironment,
		CreatedBy:      ownerID,
	}))
	res := (authzkernel.Resource{
		Type:       "secret",
		ID:         secretID,
		ParentType: "project",
		ParentID:   projectID,
	}).WithDeliveryItem(&authzkernel.MaterialDeliveryItem{
		Record:        authzkernel.MaterialRecordSecret,
		Key:           "MD_FACT_DF",
		Scope:         store.ScopeProject,
		ScopeID:       projectID,
		TargetAgentID: agentID,
	})
	rule := RelationshipRuleProjectAssociation

	holds, detail := authz.materialAssociationFact(ctx, h, rule, res)
	require.True(t, holds, "control: %s", detail)

	t.Run("nil_evidence", func(t *testing.T) {
		bad := *h
		bad.evidence = nil
		holds, detail := authz.materialAssociationFact(ctx, &bad, rule, res)
		assert.False(t, holds)
		assert.Equal(t, "delivery credential has no stored-agent evidence", detail)
	})
	t.Run("bound_agent_differs", func(t *testing.T) {
		bad := *h
		bad.deliveryBoundAgentID = api.NewUUID()
		holds, detail := authz.materialAssociationFact(ctx, &bad, rule, res)
		assert.False(t, holds)
		assert.Equal(t, "delivery credential is bound to a different agent", detail)
	})
	t.Run("evidence_agent_differs", func(t *testing.T) {
		bad := *h
		other := *agent
		other.ID = api.NewUUID()
		bad.evidence = &HubDeliveryIdentity{agentID: other.ID, deliveryProjectID: projectID}
		holds, detail := authz.materialAssociationFact(ctx, &bad, rule, res)
		assert.False(t, holds)
		assert.Equal(t, "delivery credential is bound to a different agent", detail)
	})
	t.Run("rule_does_not_match_scope", func(t *testing.T) {
		holds, detail := authz.materialAssociationFact(ctx, h, RelationshipRuleHubAssociation, res)
		assert.False(t, holds)
		assert.Equal(t, "delivery item scope does not match the association", detail)
	})
	t.Run("store_unavailable", func(t *testing.T) {
		holds, detail := NewAuthzServiceWithSeams(nil, slog.Default(), noOpTestSeams(), AuthzWiring{}).materialAssociationFact(ctx, h, rule, res)
		assert.False(t, holds)
		assert.Contains(t, detail, "store not available")
	})
	t.Run("project_lookup_error", func(t *testing.T) {
		faultSt := &hubstorefakes.HookStore{
			Store: st,
			OnGetProject: func(context.Context, string) (*store.Project, error) {
				return nil, errors.New("injected project lookup failure")
			},
		}
		a := authz.WithStore(faultSt)
		holds, detail := a.materialAssociationFact(ctx, h, rule, res)
		assert.False(t, holds)
		assert.Contains(t, detail, "project lookup failed")
	})
}
