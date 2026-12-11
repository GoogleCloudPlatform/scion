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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestAgentIdentityForTargetRead(id, projectID string) AgentIdentity {
	return &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: id},
		ProjectID: projectID,
		Scopes:    []AgentTokenScope{ScopeProjectRead},
	}}
}

func TestAgentIsMessageTarget_Predicate(t *testing.T) {
	agentA := newTestAgentIdentityForTargetRead("agent-a-id", "proj-1")
	userCaller := NewAuthenticatedUser("agent-a-id", "a@example.com", "Agent A", store.UserRoleMember, "api")

	t.Run("nil_inputs_fail_closed", func(t *testing.T) {
		tr := &store.Trigger{
			ProjectID:     "proj-1",
			ActionType:    store.TriggerActionMessage,
			ActionPayload: `{"agentId":"agent-a-id","message":"hi"}`,
		}
		assert.False(t, agentIsMessageTarget(nil, tr))
		assert.False(t, agentIsMessageTarget(agentA, nil))
		assert.False(t, agentIsMessageTarget(nil, nil))
	})

	t.Run("non_agent_identity_denied", func(t *testing.T) {
		tr := &store.Trigger{
			ProjectID:     "proj-1",
			ActionType:    store.TriggerActionMessage,
			ActionPayload: `{"agentId":"agent-a-id","message":"hi"}`,
		}
		assert.False(t, agentIsMessageTarget(userCaller, tr))
	})

	t.Run("empty_caller_id_or_project_denied", func(t *testing.T) {
		tr := &store.Trigger{
			ProjectID:     "proj-1",
			ActionType:    store.TriggerActionMessage,
			ActionPayload: `{"agentId":"","message":"hi"}`,
		}
		assert.False(t, agentIsMessageTarget(newTestAgentIdentityForTargetRead("", "proj-1"), tr))
		assert.False(t, agentIsMessageTarget(newTestAgentIdentityForTargetRead("agent-a-id", ""), tr))
	})

	t.Run("cross_project_denied_first", func(t *testing.T) {
		tr := &store.Trigger{
			ProjectID:     "proj-other",
			ActionType:    store.TriggerActionMessage,
			ActionPayload: `{"agentId":"agent-a-id","message":"hi"}`,
		}
		assert.False(t, agentIsMessageTarget(agentA, tr))
	})

	t.Run("matching_message_action_scalar_and_array", func(t *testing.T) {
		scalar := &store.Trigger{
			ProjectID:     "proj-1",
			ActionType:    store.TriggerActionMessage,
			ActionPayload: `{"agentId":"agent-a-id","agentName":"agent-a","message":"hi"}`,
		}
		assert.True(t, agentIsMessageTarget(agentA, scalar))

		multi := &store.Trigger{
			ProjectID: "proj-1",
			Actions: []store.TriggerAction{
				{Type: store.TriggerActionMessage, Payload: `{"agentId":"agent-b-id","message":"other"}`},
				{Type: store.TriggerActionMessage, Payload: `{"agentId":"agent-a-id","message":"target"}`},
			},
		}
		assert.True(t, agentIsMessageTarget(agentA, multi))
	})

	t.Run("agent_name_only_does_not_qualify", func(t *testing.T) {
		diffID := &store.Trigger{
			ProjectID:     "proj-1",
			ActionType:    store.TriggerActionMessage,
			ActionPayload: `{"agentId":"agent-b-id","agentName":"agent-a-id","message":"hi"}`,
		}
		assert.False(t, agentIsMessageTarget(agentA, diffID))

		emptyID := &store.Trigger{
			ProjectID:     "proj-1",
			ActionType:    store.TriggerActionMessage,
			ActionPayload: `{"agentName":"agent-a-id","message":"hi"}`,
		}
		assert.False(t, agentIsMessageTarget(agentA, emptyID))
	})

	t.Run("non_message_actions_never_qualify", func(t *testing.T) {
		execTr := &store.Trigger{
			ProjectID:     "proj-1",
			ActionType:    store.TriggerActionExec,
			ActionPayload: `{"agentId":"agent-a-id","command":["echo","hi"]}`,
		}
		assert.False(t, agentIsMessageTarget(agentA, execTr))

		dispatchTr := &store.Trigger{
			ProjectID:     "proj-1",
			ActionType:    store.TriggerActionDispatchAgent,
			ActionPayload: `{"agentId":"agent-a-id","agentName":"agent-a-id","template":"dev"}`,
		}
		assert.False(t, agentIsMessageTarget(agentA, dispatchTr))
	})

	t.Run("decode_error_fails_closed", func(t *testing.T) {
		corruptFlag := &store.Trigger{
			ProjectID:      "proj-1",
			ActionsCorrupt: true,
			ActionType:     store.TriggerActionMessage,
			ActionPayload:  `{"agentId":"agent-a-id","message":"hi"}`,
		}
		assert.False(t, agentIsMessageTarget(agentA, corruptFlag))

		badJSON := &store.Trigger{
			ProjectID:     "proj-1",
			ActionType:    store.TriggerActionMessage,
			ActionPayload: `{not-json`,
		}
		assert.False(t, agentIsMessageTarget(agentA, badJSON))

		emptyActions := &store.Trigger{
			ProjectID: "proj-1",
		}
		assert.False(t, agentIsMessageTarget(agentA, emptyActions))
	})
}

func TestTriggerTargetReadDecision_SeamAndExperimentGate(t *testing.T) {
	// Default registry must ship TriggersTargetAgentRead default off.
	defExp, ok := experiments.Default().Lookup(experiments.TriggersTargetAgentRead)
	require.True(t, ok, "TriggersTargetAgentRead must be registered")
	assert.False(t, defExp.Default, "TriggersTargetAgentRead must default off")

	newServerWithFlag := func(enabled bool) *Server {
		var active []experiments.Experiment
		for _, e := range experiments.Default().All() {
			if e.Name == experiments.TriggersTargetAgentRead {
				e.Default = enabled
			}
			active = append(active, e)
		}
		reg, err := experiments.NewRegistry(active, nil)
		require.NoError(t, err)
		return &Server{experiments: reg}
	}

	agentA := newTestAgentIdentityForTargetRead("agent-a-id", "proj-1")
	ctxA := contextWithIdentity(context.Background(), agentA)

	approverHeld := &store.Trigger{
		ID:            "tr-1",
		ProjectID:     "proj-1",
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"agentId":"agent-a-id","message":"hello"}`,
		InitiatorAttribution: store.InitiatorAttribution{
			AttributionVersion:      1,
			InitiatorPrincipalKind:  "user",
			InitiatorPrincipalID:    "user-approver",
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
		},
	}

	t.Run("experiment_on_admits_target_read_only", func(t *testing.T) {
		srv := newServerWithFlag(true)
		d := srv.triggerTargetReadDecision(ctxA, "proj-1", approverHeld)
		assert.True(t, d.allowed)
		assert.Equal(t, "message target read", d.reason)

		// Standard triggerAccessDecision must remain pure hold check for ActionRead,
		// ActionUpdate, row.edit, and ActionDelete.
		for _, tc := range []struct {
			name   string
			action Action
			row    *triggerRow
		}{
			{"ActionRead", ActionRead, triggerRowOf(approverHeld)},
			{"ActionUpdate", ActionUpdate, triggerRowOf(approverHeld)},
			{"ActionUpdate_edit", ActionUpdate, triggerEditRowOf(approverHeld)},
			{"ActionDelete", ActionDelete, triggerRowOf(approverHeld)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := srv.triggerAccessDecision(ctxA, "proj-1", tc.action, tc.row)
				assert.False(t, got.allowed)
			})
		}
	})

	t.Run("experiment_off_denies_target_read", func(t *testing.T) {
		srv := newServerWithFlag(false)
		d := srv.triggerTargetReadDecision(ctxA, "proj-1", approverHeld)
		assert.False(t, d.allowed)
		assert.True(t, d.notHeldByAgent)
	})

	t.Run("cross_project_request_denied_even_with_experiment_on", func(t *testing.T) {
		srv := newServerWithFlag(true)
		otherProjTr := *approverHeld
		otherProjTr.ProjectID = "proj-2"
		d := srv.triggerTargetReadDecision(ctxA, "proj-2", &otherProjTr)
		assert.False(t, d.allowed)
		assert.True(t, d.notHeldByAgent)
	})

	t.Run("hold_check_runs_first_even_when_experiment_off", func(t *testing.T) {
		srv := newServerWithFlag(false)
		agentHeld := &store.Trigger{
			ID:            "tr-held",
			ProjectID:     "proj-1",
			ActionType:    store.TriggerActionMessage,
			ActionPayload: `{"agentId":"agent-b-id","message":"hello"}`,
			InitiatorAttribution: store.InitiatorAttribution{
				AttributionVersion:      1,
				InitiatorPrincipalKind:  "agent",
				InitiatorPrincipalID:    "agent-a-id",
				InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
			},
		}
		d := srv.triggerTargetReadDecision(ctxA, "proj-1", agentHeld)
		assert.True(t, d.allowed)
		assert.Empty(t, d.reason, "hold check should admit before target carve-in")
	})

	t.Run("nil_server_deps_fails_closed_without_writing", func(t *testing.T) {
		nilDeps := triggerDeps{s: nil}
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-1/triggers/tr-1", nil)
		assert.False(t, nilDeps.AuthorizeTriggerTargetRead(w, r, "proj-1", approverHeld))
		assert.Empty(t, w.Body.Bytes())
	})
}
