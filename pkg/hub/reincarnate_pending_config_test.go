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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests for ptone/scion#3978 (AE-7): held T3 edits (agentRole, gcp_identity),
// reincarnation folding of pending edits (in-place and cross-broker move),
// gcpIdentity & applyPending on ReincarnateAgentRequest, pendingApplied &
// pendingSkipped on ReincarnationPlan, completion-time per-key clear, and
// ptone/scion#5864 carry-overs #1–#3.

// TestAgentPendingConfig_HeldT3PatchSaveAndDiscard verifies PATCH save of
// agentRole and gcp_identity (assign, block, passthrough) on non-created
// agents, zero runtime authority granted at save time, DELETE /pending-config
// discard, stateVersion CAS, and created-phase rules.
func TestAgentPendingConfig_HeldT3PatchSaveAndDiscard(t *testing.T) {
	t.Run("gcp_identity assign and block held on stopped agent with zero runtime authority", func(t *testing.T) {
		srv, s, _, agent := heldEditsFixture(t, state.PhaseStopped)
		sa := patchTestSA(t, s, agent.ProjectID, true, "someone")

		resp := patchPending(t, srv, agent.ID, map[string]interface{}{
			"gcp_identity": map[string]interface{}{
				"metadata_mode":      "assign",
				"service_account_id": sa.ID,
			},
			"stateVersion": agent.StateVersion,
		})
		assert.Equal(t, []string{"gcp_identity"}, resp.Disposition.HeldForReincarnate)
		require.NotNil(t, resp.PendingConfig)
		require.NotNil(t, resp.PendingConfig.GCPIdentity)
		assert.Equal(t, store.GCPMetadataModeAssign, resp.PendingConfig.GCPIdentity.MetadataMode)
		assert.Equal(t, sa.ID, resp.PendingConfig.GCPIdentity.ServiceAccountID)
		assert.Equal(t, sa.Email, resp.PendingConfig.GCPIdentity.ServiceAccountEmail)

		after := pendingReloadAgent(t, s, agent.ID)
		assert.Nil(t, after.AppliedConfig.GCPIdentity, "zero runtime authority granted on save")
		assert.Empty(t, activeAssignments(t, s, agent.ID), "no SA assignment row created on save")

		// Stale stateVersion is rejected with 409.
		staleRec := doRequest(t, srv, http.MethodPatch, "/api/v1/agents/"+agent.ID, map[string]interface{}{
			"gcp_identity": map[string]interface{}{"metadata_mode": "block"},
			"stateVersion": agent.StateVersion,
		})
		require.Equal(t, http.StatusConflict, staleRec.Code)

		// Save block over assign.
		respBlock := patchPending(t, srv, agent.ID, map[string]interface{}{
			"gcp_identity": map[string]interface{}{"metadata_mode": "block"},
			"stateVersion": after.StateVersion,
		})
		assert.Equal(t, []string{"gcp_identity"}, respBlock.Disposition.HeldForReincarnate)
		require.NotNil(t, respBlock.PendingConfig.GCPIdentity)
		assert.Equal(t, store.GCPMetadataModeBlock, respBlock.PendingConfig.GCPIdentity.MetadataMode)

		// DELETE /pending-config discards held T3 keys.
		delRec := doRequest(t, srv, http.MethodDelete, "/api/v1/agents/"+agent.ID+"/pending-config", nil)
		require.Equal(t, http.StatusOK, delRec.Code, delRec.Body.String())
		var delResp struct {
			Discarded []string `json:"discarded"`
		}
		require.NoError(t, json.Unmarshal(delRec.Body.Bytes(), &delResp))
		assert.Equal(t, []string{"gcp_identity"}, delResp.Discarded)
		assert.Nil(t, pendingReloadAgent(t, s, agent.ID).PendingConfig)
	})

	t.Run("gcp_identity unverified or unreachable SA refused at save", func(t *testing.T) {
		srv, s, _, agent := heldEditsFixture(t, state.PhaseSuspended)
		unverified := patchTestSA(t, s, agent.ProjectID, false, "someone")

		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/agents/"+agent.ID, map[string]interface{}{
			"gcp_identity": map[string]interface{}{
				"metadata_mode":      "assign",
				"service_account_id": unverified.ID,
			},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Nil(t, pendingReloadAgent(t, s, agent.ID).PendingConfig)
	})

	t.Run("agentRole invalid or above project max refused at save", func(t *testing.T) {
		srv, s, _, agent := heldEditsFixture(t, state.PhaseStopped)
		rec := doRequest(t, srv, http.MethodPatch, "/api/v1/agents/"+agent.ID, map[string]interface{}{
			"agentRole": "superadmin",
		})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

		// Cap project max role to readonly, then request full -> 403.
		proj, err := s.GetProject(context.Background(), agent.ProjectID)
		require.NoError(t, err)
		if proj.Annotations == nil {
			proj.Annotations = map[string]string{}
		}
		proj.Annotations[projectSettingMaxAgentRole] = string(AgentRoleReadOnly)
		require.NoError(t, s.UpdateProject(context.Background(), proj))

		rec = doRequest(t, srv, http.MethodPatch, "/api/v1/agents/"+agent.ID, map[string]interface{}{
			"agentRole": "full",
		})
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Nil(t, pendingReloadAgent(t, s, agent.ID).PendingConfig)
	})

	t.Run("gcp_identity immediate in created phase", func(t *testing.T) {
		srv, s, _, created := heldEditsFixture(t, state.PhaseCreated)
		sa := patchTestSA(t, s, created.ProjectID, true, "someone")
		resp := patchPending(t, srv, created.ID, map[string]interface{}{
			"gcp_identity": map[string]interface{}{
				"metadata_mode":      "assign",
				"service_account_id": sa.ID,
			},
		})
		assert.Equal(t, []string{"gcp_identity"}, resp.Disposition.Applied)
		assert.Empty(t, resp.Disposition.HeldForReincarnate)
		assert.Nil(t, pendingReloadAgent(t, s, created.ID).PendingConfig)
		require.NotNil(t, pendingReloadAgent(t, s, created.ID).AppliedConfig.GCPIdentity)
		assert.Equal(t, sa.ID, pendingReloadAgent(t, s, created.ID).AppliedConfig.GCPIdentity.ServiceAccountID)
	})
}

// TestAgentPendingConfig_EnvSaverCanViewEnvCarryOver3 verifies ptone/scion#5864
// item #3: an env edit saved when EnvSaverCanViewEnv is false does NOT apply
// env removals at fold time even if the saver later has agent.attach.
func TestAgentPendingConfig_EnvSaverCanViewEnvCarryOver3(t *testing.T) {
	srv, s, _, agent := heldEditsFixture(t, state.PhaseStopped)
	cur := pendingReloadAgent(t, s, agent.ID)
	cur.AppliedConfig.InlineConfig.Env = map[string]string{"KEEP": "1", "REMOVE_ME": "2"}
	cur.AppliedConfig.Env = map[string]string{"KEEP": "1", "REMOVE_ME": "2"}
	cur.PendingConfig = &store.AgentPendingConfig{
		Config: map[string]json.RawMessage{
			// Only KEEP is present, omitting REMOVE_ME.
			"env": json.RawMessage(`{"KEEP":"1","ADDED":"3"}`),
		},
		KeySavers:          map[string]string{"env": "dev:" + DevUserID},
		EnvSaverCanViewEnv: false, // saver could NOT view env at save time
	}
	require.NoError(t, s.UpdateAgent(context.Background(), cur))

	// Even though dev user can view env now, EnvSaverCanViewEnv == false
	// prevents env removals from being classified/applied.
	plan, err := srv.planPendingFold(context.Background(), cur, brokerStartSupport{})
	require.NoError(t, err)
	assert.False(t, plan.envCanView, "EnvSaverCanViewEnv=false must fail closed even when current saver has attach")
}

// TestReincarnatePending_PrimaryUseCase_GCPIdentityAndCompletionClear covers
// the primary AE-7 workflow: stopped agent -> PATCH gcp_identity (assign SA-2)
// -> dry-run reincarnate (verifies pendingApplied, plan.serviceAccount,
// PendingConfig intact) -> real reincarnate -> completes with new SA,
// PendingConfig cleared, audited with trigger "reincarnate".
func TestReincarnatePending_PrimaryUseCase_GCPIdentityAndCompletionClear(t *testing.T) {
	disp := newReincarnateTestDispatcher()
	srv, s, project, broker := setupReincarnateTestServer(t, disp)
	setHeldEditsExperiment(t, srv, true)
	agent := newReincarnateTestAgent(t, s, project, broker, func(a *store.Agent) {
		a.Phase = string(state.PhaseStopped)
	})
	sa2 := patchTestSA(t, s, project.ID, true, "someone")

	// 1. PATCH gcp_identity on stopped agent -> held.
	patchResp := patchPending(t, srv, agent.ID, map[string]interface{}{
		"gcp_identity": map[string]interface{}{
			"metadata_mode":      "assign",
			"service_account_id": sa2.ID,
		},
	})
	assert.Equal(t, []string{"gcp_identity"}, patchResp.Disposition.HeldForReincarnate)
	require.NotNil(t, pendingReloadAgent(t, s, agent.ID).PendingConfig)

	// 2. Dry-run reincarnate -> reports pendingApplied and serviceAccount, leaves PendingConfig intact.
	dryRec := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{DryRun: true})
	require.Equal(t, http.StatusOK, dryRec.Code, dryRec.Body.String())
	var dryResp ReincarnateAgentResponse
	require.NoError(t, json.Unmarshal(dryRec.Body.Bytes(), &dryResp))
	assert.Equal(t, []string{"gcp_identity"}, dryResp.Plan.PendingApplied)
	assert.Empty(t, dryResp.Plan.PendingSkipped)
	require.NotNil(t, dryResp.Plan.ServiceAccount)
	assert.Equal(t, sa2.Email, dryResp.Plan.ServiceAccount.New)
	require.NotNil(t, pendingReloadAgent(t, s, agent.ID).PendingConfig, "dry-run must not clear PendingConfig")

	// 3. Real reincarnate -> applies SA-2 and clears PendingConfig at completion.
	rec := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	r := waitForReincarnationSettled(t, s, agent.ID)
	require.Equal(t, store.AgentReincarnationStateCompleted, r.State, r.Error)

	final := pendingReloadAgent(t, s, agent.ID)
	require.NotNil(t, final.AppliedConfig.GCPIdentity)
	assert.Equal(t, store.GCPMetadataModeAssign, final.AppliedConfig.GCPIdentity.MetadataMode)
	assert.Equal(t, sa2.ID, final.AppliedConfig.GCPIdentity.ServiceAccountID)
	assert.Nil(t, final.PendingConfig, "PendingConfig cleared at completion")
	rows := activeAssignments(t, s, agent.ID)
	require.Len(t, rows, 1)
	assert.Equal(t, sa2.ID, rows[0].ServiceAccountID)

	applied := pendingAudits(t, s, agent.ID, mutationTypeAgentPendingConfigApplied, 1)
	keys, trigger := pendingAuditSummary(t, applied[0])
	assert.Equal(t, []string{"gcp_identity"}, keys)
	assert.Equal(t, pendingFoldTriggerReincarnate, trigger)

	// 4. Switch assign -> block via explicit req.GCPIdentity.
	recBlock := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{
		GCPIdentity: &GCPIdentityAssignment{MetadataMode: store.GCPMetadataModeBlock},
	})
	require.Equal(t, http.StatusAccepted, recBlock.Code, recBlock.Body.String())
	rBlock := waitForReincarnationSettled(t, s, agent.ID)
	require.Equal(t, store.AgentReincarnationStateCompleted, rBlock.State, rBlock.Error)
	finalBlock := pendingReloadAgent(t, s, agent.ID)
	require.NotNil(t, finalBlock.AppliedConfig.GCPIdentity)
	assert.Equal(t, store.GCPMetadataModeBlock, finalBlock.AppliedConfig.GCPIdentity.MetadataMode)
	assert.Empty(t, activeAssignments(t, s, agent.ID), "switching to block deactivates SA assignment")
}

// TestReincarnatePending_MutualExclusionAndApplyPendingFalse checks 400 when
// both serviceAccount and gcpIdentity are set, and that applyPending: false
// leaves PendingConfig untouched and omits pendingApplied/pendingSkipped.
func TestReincarnatePending_MutualExclusionAndApplyPendingFalse(t *testing.T) {
	disp := newReincarnateTestDispatcher()
	srv, s, project, broker := setupReincarnateTestServer(t, disp)
	setHeldEditsExperiment(t, srv, true)
	agent := newReincarnateTestAgent(t, s, project, broker, func(a *store.Agent) {
		a.Phase = string(state.PhaseStopped)
	})

	// Mutual exclusion -> 400.
	badRec := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{
		ServiceAccount: "sa-1",
		GCPIdentity:    &GCPIdentityAssignment{MetadataMode: store.GCPMetadataModeBlock},
	})
	require.Equal(t, http.StatusBadRequest, badRec.Code, badRec.Body.String())
	assert.Contains(t, badRec.Body.String(), "mutually exclusive")

	// Hold a T2 edit, then reincarnate with applyPending: false.
	patchPending(t, srv, agent.ID, map[string]interface{}{
		"config": map[string]interface{}{"system_prompt": "pending prompt"},
	})
	rec := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{ApplyPending: boolPtr(false)})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	var resp ReincarnateAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Empty(t, resp.Plan.PendingApplied)
	assert.Empty(t, resp.Plan.PendingSkipped)
	r := waitForReincarnationSettled(t, s, agent.ID)
	require.Equal(t, store.AgentReincarnationStateCompleted, r.State)
	after := pendingReloadAgent(t, s, agent.ID)
	require.NotNil(t, after.PendingConfig, "applyPending: false must leave PendingConfig untouched")
	assert.Contains(t, after.PendingConfig.Config, "system_prompt")
}

// TestReincarnatePending_CarryOver1_FoldsWholeOnInPlaceAndMove verifies
// ptone/scion#5864 item #1: held T1/T2 collection keys with removals/clears,
// prompts, and Unlimited count limits fold whole on both in-place reincarnate
// and cross-broker move without brokerStartSupport pruning.
func TestReincarnatePending_CarryOver1_FoldsWholeOnInPlaceAndMove(t *testing.T) {
	t.Run("in-place", func(t *testing.T) {
		disp := newReincarnateTestDispatcher()
		srv, s, project, broker := setupReincarnateTestServer(t, disp)
		setHeldEditsExperiment(t, srv, true)
		agent := newReincarnateTestAgent(t, s, project, broker, func(a *store.Agent) {
			a.Phase = string(state.PhaseRunning)
			a.AppliedConfig.InlineConfig = &api.ScionConfig{
				Model:        "old-model",
				SystemPrompt: "old prompt",
				MaxTurns:     api.IntPtr(10),
				Env:          map[string]string{"KEEP": "1", "DROP": "2"},
			}
			a.AppliedConfig.CreateInputs = &store.AgentCreateInputs{
				InlineConfig: deepCopyScionConfig(a.AppliedConfig.InlineConfig),
			}
		})

		// Save T1/T2 edits while running: prompt and env with removal via PATCH,
		// plus a waiting max_turns=0 (Unlimited) on a broker without
		// UnlimitedCountLimits to prove reincarnation folds it whole without
		// brokerStartSupport pruning (ptone/scion#5864 #1).
		patchPending(t, srv, agent.ID, map[string]interface{}{
			"config": map[string]interface{}{
				"system_prompt": "new prompt",
				"env":           map[string]interface{}{"KEEP": "1", "DROP": nil, "NEW": "3"},
			},
		})
		cur := pendingReloadAgent(t, s, agent.ID)
		cur.PendingConfig.Config["max_turns"] = json.RawMessage(`0`)
		cur.PendingConfig.KeySavers["max_turns"] = "dev:" + DevUserID
		require.NoError(t, s.UpdateAgent(context.Background(), cur))

		rec := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		var resp ReincarnateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, []string{"config.env", "config.max_turns", "config.system_prompt"}, resp.Plan.PendingApplied)

		r := waitForReincarnationSettled(t, s, agent.ID)
		require.Equal(t, store.AgentReincarnationStateCompleted, r.State, r.Error)
		final := pendingReloadAgent(t, s, agent.ID)
		assert.Nil(t, final.PendingConfig)
		require.NotNil(t, final.AppliedConfig.InlineConfig)
		assert.Equal(t, "new prompt", final.AppliedConfig.InlineConfig.SystemPrompt)
		require.NotNil(t, final.AppliedConfig.InlineConfig.MaxTurns)
		assert.Equal(t, 0, *final.AppliedConfig.InlineConfig.MaxTurns)
		assert.Equal(t, "1", final.AppliedConfig.Env["KEEP"])
		assert.Equal(t, "3", final.AppliedConfig.Env["NEW"])
		_, hasDrop := final.AppliedConfig.Env["DROP"]
		assert.False(t, hasDrop, "removed env key must be dropped at reincarnation")
	})

	t.Run("cross-broker move", func(t *testing.T) {
		f := setupMoveFixture(t, true, nil)
		prepareMoveWorkerFixture(t, f)
		setHeldEditsExperiment(t, f.srv, true)

		cur := pendingReloadAgent(t, f.s, f.agent.ID)
		cur.PendingConfig = &store.AgentPendingConfig{
			Config: map[string]json.RawMessage{
				"system_prompt": json.RawMessage(`"moved prompt"`),
			},
			KeySavers: map[string]string{"system_prompt": "dev:" + DevUserID},
		}
		require.NoError(t, f.s.UpdateAgent(context.Background(), cur))

		rec := reincarnateAsDev(t, f.srv, f.agent.ID, ReincarnateAgentRequest{TargetBroker: f.dst.ID})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		var resp ReincarnateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, []string{"config.system_prompt"}, resp.Plan.PendingApplied)

		r := waitForReincarnationSettled(t, f.s, f.agent.ID)
		require.Equal(t, store.AgentReincarnationStateCompleted, r.State, r.Error)
		final := pendingReloadAgent(t, f.s, f.agent.ID)
		assert.Nil(t, final.PendingConfig)
		require.NotNil(t, final.AppliedConfig.InlineConfig)
		assert.Equal(t, "moved prompt", final.AppliedConfig.InlineConfig.SystemPrompt)
	})
}

// TestReincarnatePending_CarryOver2_RealPathRefusedFold verifies
// ptone/scion#5864 item #2: genuine errPendingReauthIndeterminate (store fault
// on saver user lookup, NO disp.startErr mock) returns 503 on both plain
// reincarnate and cross-broker move, claiming nothing and leaving
// PendingConfig untouched.
func TestReincarnatePending_CarryOver2_RealPathRefusedFold(t *testing.T) {
	t.Run("plain reincarnate", func(t *testing.T) {
		disp := newReincarnateTestDispatcher()
		srv, s, project, broker := setupReincarnateTestServer(t, disp)
		setHeldEditsExperiment(t, srv, true)

		faultErr := errors.New("injected saver lookup fault")
		_, fault := installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				OnGetUser: func(ctx context.Context, id string) (*store.User, error) {
					if sw.Active() && id == "u-saver" {
						return nil, faultErr
					}
					return inner.GetUser(ctx, id)
				},
			}
		})

		agent := newReincarnateTestAgent(t, s, project, broker, func(a *store.Agent) {
			a.Phase = string(state.PhaseStopped)
			a.PendingConfig = &store.AgentPendingConfig{
				Config:    map[string]json.RawMessage{"system_prompt": json.RawMessage(`"held"`)},
				KeySavers: map[string]string{"system_prompt": "user:u-saver"},
			}
		})

		fault.Arm()
		rec := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{})
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), pendingReauthUnavailableMessage)

		after := pendingReloadAgent(t, s, agent.ID)
		assert.Equal(t, store.ReincarnationStateNone, after.ReincarnationState, "nothing claimed")
		require.NotNil(t, after.PendingConfig, "PendingConfig untouched")
		assert.Contains(t, after.PendingConfig.Config, "system_prompt")
	})

	t.Run("cross-broker move", func(t *testing.T) {
		f := setupMoveFixture(t, true, nil)
		setHeldEditsExperiment(t, f.srv, true)

		faultErr := errors.New("injected move saver lookup fault")
		_, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				OnGetUser: func(ctx context.Context, id string) (*store.User, error) {
					if sw.Active() && id == "u-saver" {
						return nil, faultErr
					}
					return inner.GetUser(ctx, id)
				},
			}
		})

		cur := pendingReloadAgent(t, f.s, f.agent.ID)
		cur.PendingConfig = &store.AgentPendingConfig{
			Config:    map[string]json.RawMessage{"system_prompt": json.RawMessage(`"held move"`)},
			KeySavers: map[string]string{"system_prompt": "user:u-saver"},
		}
		require.NoError(t, f.s.UpdateAgent(context.Background(), cur))

		fault.Arm()
		rec := reincarnateAsDev(t, f.srv, f.agent.ID, ReincarnateAgentRequest{TargetBroker: f.dst.ID})
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), pendingReauthUnavailableMessage)

		after := pendingReloadAgent(t, f.s, f.agent.ID)
		assert.Equal(t, store.ReincarnationStateNone, after.ReincarnationState, "nothing claimed on move")
		assert.Equal(t, f.src.ID, after.RuntimeBrokerID)
		require.NotNil(t, after.PendingConfig, "PendingConfig untouched on move")
	})
}

// TestReincarnatePending_SelfReincarnateSkipsT3AppliesT1T2 verifies that a
// self-reincarnating agent NEVER applies held agentRole or gcp_identity
// (leaving them pending and listed in pendingSkipped with a warning) while
// still folding held T1/T2 config keys.
func TestReincarnatePending_SelfReincarnateSkipsT3AppliesT1T2(t *testing.T) {
	disp := newReincarnateTestDispatcher()
	srv, s, project, broker := setupReincarnateTestServer(t, disp)
	setHeldEditsExperiment(t, srv, true)
	sa := patchTestSA(t, s, project.ID, true, "someone")
	agent := newReincarnateTestAgent(t, s, project, broker, func(a *store.Agent) {
		a.AppliedConfig.AgentRole = string(AgentRoleBaseline)
		a.PendingConfig = &store.AgentPendingConfig{
			Config: map[string]json.RawMessage{
				"system_prompt": json.RawMessage(`"self prompt"`),
			},
			AgentRole: string(AgentRoleFull),
			GCPIdentity: &store.GCPIdentityConfig{
				MetadataMode:        store.GCPMetadataModeAssign,
				ServiceAccountID:    sa.ID,
				ServiceAccountEmail: sa.Email,
				ProjectID:           sa.ProjectID,
			},
			KeySavers: map[string]string{
				"system_prompt": "dev:" + DevUserID,
				"agentRole":     "dev:" + DevUserID,
				"gcp_identity":  "dev:" + DevUserID,
			},
		}
	})

	self := agentIdentityFor(agent.ID, project.ID)
	rec := httptest.NewRecorder()
	srv.handleReincarnateAgent(rec, reincarnateRequest(t, agent.ID, self, ReincarnateAgentRequest{}), agent.ID)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	var resp ReincarnateAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, []string{"config.system_prompt"}, resp.Plan.PendingApplied)
	assert.Equal(t, []PendingSkippedEdit{
		{Key: "agentRole", Reason: pendingSkipSelfT3Reason},
		{Key: "gcp_identity", Reason: pendingSkipSelfT3Reason},
	}, resp.Plan.PendingSkipped)
	assert.NotEmpty(t, resp.Plan.Warnings)

	r := waitForReincarnationSettled(t, s, agent.ID)
	require.Equal(t, store.AgentReincarnationStateCompleted, r.State, r.Error)
	final := pendingReloadAgent(t, s, agent.ID)
	assert.Equal(t, "self prompt", final.AppliedConfig.InlineConfig.SystemPrompt)
	assert.Equal(t, string(AgentRoleBaseline), final.AppliedConfig.AgentRole, "role unchanged")
	assert.Nil(t, final.AppliedConfig.GCPIdentity, "gcp_identity unchanged")
	require.NotNil(t, final.PendingConfig, "T3 keys stay pending")
	assert.Empty(t, final.PendingConfig.Config, "applied T2 key cleared")
	assert.Equal(t, string(AgentRoleFull), final.PendingConfig.AgentRole)
	require.NotNil(t, final.PendingConfig.GCPIdentity)
	assert.Equal(t, sa.ID, final.PendingConfig.GCPIdentity.ServiceAccountID)
}

// TestReincarnatePending_ConcurrentPatchSaveSurvivesCompletion verifies that
// a PATCH saving a new key or overwriting a pending key while reincarnation is
// in flight is preserved when completion clears only unchanged snapshot keys,
// and that a failed reincarnation leaves PendingConfig untouched.
func TestReincarnatePending_ConcurrentPatchSaveSurvivesCompletion(t *testing.T) {
	t.Run("concurrent save survives completion", func(t *testing.T) {
		disp := newReincarnateTestDispatcher()
		srv, s, project, broker := setupReincarnateTestServer(t, disp)
		setHeldEditsExperiment(t, srv, true)

		agent := newReincarnateTestAgent(t, s, project, broker, func(a *store.Agent) {
			a.Phase = string(state.PhaseRunning)
			a.PendingConfig = &store.AgentPendingConfig{
				Config: map[string]json.RawMessage{
					"system_prompt": json.RawMessage(`"v1"`),
					"model":         json.RawMessage(`"model-v1"`),
				},
				KeySavers: map[string]string{
					"system_prompt": "dev:" + DevUserID,
					"model":         "dev:" + DevUserID,
				},
			}
		})

		// Pause the worker at reprovision so we can save a concurrent PATCH.
		reprovHit := make(chan struct{}, 1)
		release := make(chan struct{})
		disp.reprovisionEcho = func(_ *store.AgentAppliedConfig) {
			select {
			case reprovHit <- struct{}{}:
			default:
			}
			<-release
		}

		rec := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

		select {
		case <-reprovHit:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for reprovision")
		}

		// Concurrent PATCH overwrites system_prompt to "v2" and adds agentRole.
		cur := pendingReloadAgent(t, s, agent.ID)
		cur.PendingConfig.Config["system_prompt"] = json.RawMessage(`"v2"`)
		cur.PendingConfig.AgentRole = string(AgentRoleReadOnly)
		require.NoError(t, s.UpdateAgent(context.Background(), cur))

		close(release)
		r := waitForReincarnationSettled(t, s, agent.ID)
		require.Equal(t, store.AgentReincarnationStateCompleted, r.State, r.Error)

		final := pendingReloadAgent(t, s, agent.ID)
		require.NotNil(t, final.PendingConfig, "concurrent saves must survive completion")
		assert.NotContains(t, final.PendingConfig.Config, "model", "unchanged folded key cleared")
		assert.JSONEq(t, `"v2"`, string(final.PendingConfig.Config["system_prompt"]), "overwritten key preserved")
		assert.Equal(t, string(AgentRoleReadOnly), final.PendingConfig.AgentRole, "new concurrent T3 key preserved")
	})

	t.Run("failure retains PendingConfig untouched", func(t *testing.T) {
		disp := newReincarnateTestDispatcher()
		disp.reprovisionErr = errors.New("broker reprovision failed")
		srv, s, project, broker := setupReincarnateTestServer(t, disp)
		setHeldEditsExperiment(t, srv, true)

		agent := newReincarnateTestAgent(t, s, project, broker, func(a *store.Agent) {
			a.Phase = string(state.PhaseStopped)
			a.PendingConfig = &store.AgentPendingConfig{
				Config:    map[string]json.RawMessage{"system_prompt": json.RawMessage(`"keep me"`)},
				AgentRole: string(AgentRoleReadOnly),
				KeySavers: map[string]string{"system_prompt": "dev:" + DevUserID, "agentRole": "dev:" + DevUserID},
			}
		})

		rec := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		r := waitForReincarnationSettled(t, s, agent.ID)
		require.Equal(t, store.AgentReincarnationStateFailed, r.State)

		final := pendingReloadAgent(t, s, agent.ID)
		require.NotNil(t, final.PendingConfig, "failed reincarnation must retain PendingConfig")
		assert.JSONEq(t, `"keep me"`, string(final.PendingConfig.Config["system_prompt"]))
		assert.Equal(t, string(AgentRoleReadOnly), final.PendingConfig.AgentRole)
	})
}

// TestReincarnatePending_ShellAgentS7AndSameRoleRepair covers the S7 shell-agent
// ActionAttach gate (explicit gcpIdentity/applyPending -> 403 for non-owner
// admin; plain {} governance reincarnate skips pending edits into
// pendingSkipped) and ptone/scion#3948 same-role repair preservation when held
// agentRole == storedRole.
func TestReincarnatePending_ShellAgentS7AndSameRoleRepair(t *testing.T) {
	t.Run("shell agent S7 gate", func(t *testing.T) {
		disp := newReincarnateTestDispatcher()
		srv, s, project, broker := setupReincarnateTestServer(t, disp)
		setHeldEditsExperiment(t, srv, true)

		ownerID := api.NewUUID()
		createTestUserWithProjectRole(t, s, ownerID, "shell-owner@example.com", project.ID, store.ProjectRoleMember)
		owner, err := s.GetUser(context.Background(), ownerID)
		require.NoError(t, err)
		adminID := api.NewUUID()
		createTestUserWithProjectRole(t, s, adminID, "shell-admin@example.com", project.ID, store.ProjectRoleAdmin)
		otherAdmin, err := s.GetUser(context.Background(), adminID)
		require.NoError(t, err)

		shell := newReincarnateTestAgent(t, s, project, broker, func(a *store.Agent) {
			a.OwnerID = owner.ID
			a.HarnessConfig = config.ShellHarnessConfigName
			a.AppliedConfig.HarnessConfig = config.ShellHarnessConfigName
			a.AppliedConfig.CreateInputs = &store.AgentCreateInputs{HarnessConfig: config.ShellHarnessConfigName}
			a.PendingConfig = &store.AgentPendingConfig{
				Config:    map[string]json.RawMessage{"model": json.RawMessage(`"new-model"`)},
				KeySavers: map[string]string{"model": "user:" + owner.ID},
			}
		})

		adminIdent := NewAuthenticatedUser(otherAdmin.ID, otherAdmin.Email, otherAdmin.DisplayName, otherAdmin.Role, "session")

		// Explicit applyPending or gcpIdentity -> 403 for non-owner admin.
		recExplicit := httptest.NewRecorder()
		srv.handleReincarnateAgent(recExplicit, reincarnateRequest(t, shell.ID, adminIdent, ReincarnateAgentRequest{
			ApplyPending: boolPtr(true),
		}), shell.ID)
		require.Equal(t, http.StatusForbidden, recExplicit.Code, recExplicit.Body.String())

		recGCP := httptest.NewRecorder()
		srv.handleReincarnateAgent(recGCP, reincarnateRequest(t, shell.ID, adminIdent, ReincarnateAgentRequest{
			GCPIdentity: &GCPIdentityAssignment{MetadataMode: store.GCPMetadataModeBlock},
		}), shell.ID)
		require.Equal(t, http.StatusForbidden, recGCP.Code, recGCP.Body.String())

		// Plain {} governance dry-run by non-owner admin succeeds and skips pending edits.
		recGov := httptest.NewRecorder()
		srv.handleReincarnateAgent(recGov, reincarnateRequest(t, shell.ID, adminIdent, ReincarnateAgentRequest{
			DryRun: true,
		}), shell.ID)
		require.Equal(t, http.StatusOK, recGov.Code, recGov.Body.String())
		var govResp ReincarnateAgentResponse
		require.NoError(t, json.Unmarshal(recGov.Body.Bytes(), &govResp))
		assert.Empty(t, govResp.Plan.PendingApplied)
		assert.Equal(t, []PendingSkippedEdit{
			{Key: "config.model", Reason: pendingSkipShellAttachReason},
		}, govResp.Plan.PendingSkipped)
	})

	t.Run("held role equal to stored role preserves same-role repair (#3948)", func(t *testing.T) {
		disp := newReincarnateTestDispatcher()
		srv, s, project, broker := setupReincarnateTestServer(t, disp)
		setHeldEditsExperiment(t, srv, true)

		agent := newReincarnateTestAgent(t, s, project, broker, func(a *store.Agent) {
			a.AppliedConfig.AgentRole = string(AgentRoleBaseline)
			a.PendingConfig = &store.AgentPendingConfig{
				AgentRole: string(AgentRoleBaseline),
				KeySavers: map[string]string{"agentRole": "dev:" + DevUserID},
			}
		})

		rec := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{DryRun: true})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp ReincarnateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, []string{"agentRole"}, resp.Plan.PendingApplied)
		require.NotNil(t, resp.Plan.Role)
		assert.Equal(t, string(AgentRoleBaseline), resp.Plan.Role.Old)
		assert.Equal(t, string(AgentRoleBaseline), resp.Plan.Role.New)
	})
}

// TestReincarnatePending_UnauthorizedRequesterSkipsHeldT3 verifies that when a
// non-self requester lacks authority for a held T3 key (e.g. project max role
// or unverified SA), the held T3 key is skipped into pendingSkipped with a
// warning instead of failing the reincarnation, while an explicit request
// field returns 403/400.
func TestReincarnatePending_UnauthorizedRequesterSkipsHeldT3(t *testing.T) {
	disp := newReincarnateTestDispatcher()
	srv, s, project, broker := setupReincarnateTestServer(t, disp)
	setHeldEditsExperiment(t, srv, true)

	// Cap project max role to readonly after holding agentRole=full.
	proj, err := s.GetProject(context.Background(), project.ID)
	require.NoError(t, err)
	if proj.Annotations == nil {
		proj.Annotations = map[string]string{}
	}
	proj.Annotations[projectSettingMaxAgentRole] = string(AgentRoleReadOnly)
	require.NoError(t, s.UpdateProject(context.Background(), proj))

	unverifiedSA := patchTestSA(t, s, project.ID, false, "someone")
	agent := newReincarnateTestAgent(t, s, project, broker, func(a *store.Agent) {
		a.AppliedConfig.AgentRole = string(AgentRoleReadOnly)
		a.PendingConfig = &store.AgentPendingConfig{
			AgentRole: string(AgentRoleFull),
			GCPIdentity: &store.GCPIdentityConfig{
				MetadataMode:        store.GCPMetadataModeAssign,
				ServiceAccountID:    unverifiedSA.ID,
				ServiceAccountEmail: unverifiedSA.Email,
				ProjectID:           unverifiedSA.ProjectID,
			},
			KeySavers: map[string]string{
				"agentRole":    "dev:" + DevUserID,
				"gcp_identity": "dev:" + DevUserID,
			},
		}
	})

	// Explicit req.Role -> 403.
	recExplicit := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{Role: string(AgentRoleFull)})
	require.Equal(t, http.StatusForbidden, recExplicit.Code, recExplicit.Body.String())

	// Plain reincarnate dry-run -> succeeds and skips both unauthorized held T3 keys.
	recDry := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{DryRun: true})
	require.Equal(t, http.StatusOK, recDry.Code, recDry.Body.String())
	var resp ReincarnateAgentResponse
	require.NoError(t, json.Unmarshal(recDry.Body.Bytes(), &resp))
	assert.Empty(t, resp.Plan.PendingApplied)
	require.Len(t, resp.Plan.PendingSkipped, 2)
	assert.Equal(t, "agentRole", resp.Plan.PendingSkipped[0].Key)
	assert.Equal(t, "gcp_identity", resp.Plan.PendingSkipped[1].Key)
	assert.NotEmpty(t, resp.Plan.Warnings)
}
