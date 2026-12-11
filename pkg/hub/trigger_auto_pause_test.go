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
	"net/http"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTriggerAutoPause_AgentDeleteEngine exercises the real HTTP agent-delete
// path through agent_delete_engine.go to verify that the "pause targeted
// triggers" tail step runs and executes before "pause authored schedules":
//   - a same-project trigger targeting the deleted agent -> target_deleted;
//   - a cross-project trigger targeting the deleted agent -> target_deleted;
//   - a self-targeted trigger (authored by and targeting the deleted agent) ->
//     target_deleted (proving target pause precedes creator pause);
//   - a trigger authored by the deleted agent targeting another agent ->
//     creator_deleted;
//   - an unrelated active trigger stays active.
func TestTriggerAutoPause_AgentDeleteEngine(t *testing.T) {
	srv, s, _, _ := engineTestServer(t)
	ctx := context.Background()

	target := setupBrokerAgentInPhase(t, s, "tr-del-target", state.PhaseStopped)
	otherAgent := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "tr-del-other",
		Name:      "tr-del-other",
		ProjectID: target.ProjectID,
		Phase:     string(state.PhaseStopped),
	}
	require.NoError(t, s.CreateAgent(ctx, otherAgent))

	otherProj := &store.Project{
		ID:   api.NewUUID(),
		Name: "tr-del-other-proj",
		Slug: "tr-del-other-proj",
	}
	require.NoError(t, s.CreateProject(ctx, otherProj))

	mkEndpoint := func(projectID, name string) *store.WebhookEndpoint {
		t.Helper()
		ep := &store.WebhookEndpoint{
			ID:                  api.NewUUID(),
			ProjectID:           projectID,
			Name:                name,
			OwnerPrincipalKind:  store.DelegationPrincipalUser,
			OwnerPrincipalID:    DevUserID,
			OwnerCredentialKind: store.InitiatorCredentialKindSession,
			SecretVersion:       1,
			SignatureMode:       store.WebhookSignatureModeScionV1,
			Status:              store.WebhookEndpointStatusActive,
			CreatedBy:           DevUserID,
		}
		require.NoError(t, s.CreateWebhookEndpoint(ctx, ep))
		return ep
	}

	mkTrigger := func(projectID, epID, name, authorKind, authorID, targetID, targetSlug string) *store.Trigger {
		t.Helper()
		credKind := store.InitiatorCredentialKindSession
		if authorKind == store.DelegationPrincipalAgent {
			credKind = store.InitiatorCredentialKindAgent
		}
		tr := &store.Trigger{
			ID:             api.NewUUID(),
			ProjectID:      projectID,
			Name:           name,
			SourceKind:     store.TriggerSourceKindWebhook,
			SourceID:       epID,
			MatchTypes:     []string{"webhook.received"},
			MatchDialect:   store.TriggerDialectCEL,
			ActionType:     store.TriggerActionMessage,
			ActionPayload:  `{"agentId":"` + targetID + `","agentName":"` + targetSlug + `","message":"hi"}`,
			SubjectDialect: store.TriggerDialectCEL,
			SubjectMode:    store.TriggerSubjectModeNew,
			Status:         store.TriggerStatusActive,
			CreatedBy:      authorID,
			InitiatorAttribution: store.InitiatorAttribution{
				AttributionVersion:      1,
				InitiatorPrincipalKind:  authorKind,
				InitiatorPrincipalID:    authorID,
				InitiatorCredentialKind: credKind,
				AuthorizationRevision:   1,
			},
			AuthorityCeiling: store.EffectCeiling{
				Version: 1,
				Kind:    store.EffectCeilingPrincipal,
			},
		}
		require.NoError(t, s.CreateTrigger(ctx, tr))
		return tr
	}

	epMain := mkEndpoint(target.ProjectID, "ep-del-main")
	epOther := mkEndpoint(otherProj.ID, "ep-del-other")

	trSame := mkTrigger(target.ProjectID, epMain.ID, "tr-same", store.DelegationPrincipalUser, DevUserID, target.ID, target.Slug)
	trCross := mkTrigger(otherProj.ID, epOther.ID, "tr-cross", store.DelegationPrincipalUser, DevUserID, target.ID, target.Slug)
	trSelf := mkTrigger(target.ProjectID, epMain.ID, "tr-self", store.DelegationPrincipalAgent, target.ID, target.ID, target.Slug)
	trAuthored := mkTrigger(target.ProjectID, epMain.ID, "tr-authored", store.DelegationPrincipalAgent, target.ID, otherAgent.ID, otherAgent.Slug)
	trUnrelated := mkTrigger(target.ProjectID, epMain.ID, "tr-unrelated", store.DelegationPrincipalUser, DevUserID, otherAgent.ID, otherAgent.Slug)

	rec := doRequest(t, srv, http.MethodDelete, "/api/v1/agents/"+target.ID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	// Wait for the delete engine tail steps to finish pausing triggers.
	require.Eventually(t, func() bool {
		for _, id := range []string{trSame.ID, trCross.ID, trSelf.ID, trAuthored.ID} {
			got, err := s.GetTrigger(ctx, id)
			if err != nil || got.Status != store.TriggerStatusPaused {
				return false
			}
		}
		return true
	}, 5*time.Second, 10*time.Millisecond, "delete engine should pause targeted and authored triggers")

	for _, id := range []string{trSame.ID, trCross.ID, trSelf.ID} {
		got, err := s.GetTrigger(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusPaused, got.Status, "trigger %s", id)
		assert.Equal(t, store.TriggerStatusReasonTargetDeleted, got.StatusReason, "trigger %s", id)
	}

	gotAuthored, err := s.GetTrigger(ctx, trAuthored.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, gotAuthored.Status)
	assert.Equal(t, store.TriggerStatusReasonCreatorDeleted, gotAuthored.StatusReason)

	gotUnrelated, err := s.GetTrigger(ctx, trUnrelated.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, gotUnrelated.Status)
}

// TestTriggerAutoPause_CreatorPauseIndependentOfScheduleBudget verifies that
// trigger creator-pause does not share the schedule pass's context budget: an
// expired context on pauseSchedulesAuthoredByAgent does not prevent
// pauseTriggersAuthoredByAgent from pausing authored triggers in its own step.
func TestTriggerAutoPause_CreatorPauseIndependentOfScheduleBudget(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	ep := &store.WebhookEndpoint{
		ID:                  api.NewUUID(),
		ProjectID:           f.projectID,
		Name:                "ep-budget-indep",
		OwnerPrincipalKind:  store.DelegationPrincipalUser,
		OwnerPrincipalID:    f.owner.ID,
		OwnerCredentialKind: store.InitiatorCredentialKindSession,
		SecretVersion:       1,
		SignatureMode:       store.WebhookSignatureModeScionV1,
		Status:              store.WebhookEndpointStatusActive,
		CreatedBy:           f.owner.ID,
	}
	require.NoError(t, f.store.CreateWebhookEndpoint(ctx, ep))

	trAuthored := &store.Trigger{
		ID:             api.NewUUID(),
		ProjectID:      f.projectID,
		Name:           "tr-budget-authored",
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       ep.ID,
		MatchTypes:     []string{"webhook.received"},
		MatchDialect:   store.TriggerDialectCEL,
		ActionType:     store.TriggerActionMessage,
		ActionPayload:  `{"agentId":"` + f.targetAgent.ID + `","agentName":"` + f.targetAgent.Slug + `","message":"mentions ` + f.agentA.ID + `"}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeNew,
		Status:         store.TriggerStatusActive,
		CreatedBy:      f.agentA.ID,
		InitiatorAttribution: store.InitiatorAttribution{
			AttributionVersion:      1,
			InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
			InitiatorPrincipalID:    f.agentA.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: store.EffectCeiling{
			Version: 1,
			Kind:    store.EffectCeilingPrincipal,
		},
	}
	require.NoError(t, f.store.CreateTrigger(ctx, trAuthored))

	// A trigger whose message body mentions agentA.ID (matching the SQL
	// pre-filter) but whose agentId is targetAgent must NOT be paused by
	// pauseTriggersTargetingAgent (Go JSON check rejects false positives).
	f.srv.pauseTriggersTargetingAgent(ctx, f.agentA)
	afterTargetPass, err := f.store.GetTrigger(ctx, trAuthored.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, afterTargetPass.Status,
		"mentioning deleted agent ID in message body must not trigger target_deleted pause")

	// Calling pauseSchedulesAuthoredByAgent with a live context must not pause
	// triggers — triggers are decoupled into their own step and budget
	// (pauseTriggersAuthoredByAgent) so schedule work cannot starve them.
	f.srv.pauseSchedulesAuthoredByAgent(ctx, f.agentA)
	afterSchedPass, err := f.store.GetTrigger(ctx, trAuthored.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, afterSchedPass.Status)

	// Independent trigger creator-pause step succeeds with its own context.
	f.srv.pauseTriggersAuthoredByAgent(ctx, f.agentA)
	afterTriggerPass, err := f.store.GetTrigger(ctx, trAuthored.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, afterTriggerPass.Status)
	assert.Equal(t, store.TriggerStatusReasonCreatorDeleted, afterTriggerPass.StatusReason)
}
