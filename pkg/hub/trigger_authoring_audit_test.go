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
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func listTriggerAuthoringAuditsFor(t *testing.T, s store.Store, triggerID string) []*store.MutationAuditRecord {
	t.Helper()
	ctx := context.Background()
	kinds := []string{
		triggerhandlers.TriggerMutationTypeCreate,
		triggerhandlers.TriggerMutationTypeUpdate,
		triggerhandlers.TriggerMutationTypeResume,
		triggerhandlers.TriggerMutationTypeNormalise,
	}
	var out []*store.MutationAuditRecord
	for _, kind := range kinds {
		recs, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: kind,
			TargetType:   "trigger",
			TargetID:     triggerID,
			Limit:        100,
		})
		require.NoError(t, err)
		out = append(out, recs...)
	}
	return out
}

func decodeTriggerAuthoringSummary(t *testing.T, rec *store.MutationAuditRecord) triggerhandlers.TriggerAuthoringAuditSummary {
	t.Helper()
	var sum triggerhandlers.TriggerAuthoringAuditSummary
	require.NoError(t, json.Unmarshal([]byte(rec.AfterSummary), &sum))
	return sum
}

func bindGitHubAppForAuditTest(t *testing.T, f *triggersTestFixture, instID int64) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, f.store.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: instID,
		AccountLogin:   "octo-audit",
		AccountType:    "Organization",
		AppID:          1,
		Repositories:   []string{"octo-audit/repo"},
		Status:         store.GitHubInstallationStatusActive,
	}))
	sysAdmin := &store.User{
		ID:          uuid.NewString(),
		Email:       "audit-gh-admin-" + uuid.NewString()[:8] + "@test.com",
		DisplayName: "Audit GH Admin",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
		Created:     time.Now().UTC(),
	}
	require.NoError(t, f.store.CreateUser(ctx, sysAdmin))
	superRole, err := f.store.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = f.store.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: superRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      sysAdmin.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.SystemReconcileCreatedBy,
	})
	require.NoError(t, err)
	bindRaw, err := json.Marshal(githubInstallationBinding{
		InstallationID: instID,
		Remote:         "github.com/octo-audit/repo",
		BoundBy:        sysAdmin.ID,
		BoundAt:        time.Now().UTC(),
	})
	require.NoError(t, err)
	instCopy := instID
	proj, err := f.store.GetProject(ctx, f.projectID)
	require.NoError(t, err)
	proj.GitRemote = "https://github.com/octo-audit/repo.git"
	proj.GitHubInstallationID = &instCopy
	if proj.Annotations == nil {
		proj.Annotations = map[string]string{}
	}
	proj.Annotations[githubInstallationBindingAnnotation] = string(bindRaw)
	require.NoError(t, f.store.UpdateProject(ctx, proj))
	f.srv.invalidateGitHubAssociation(f.projectID)
}

// TestTriggerAuthoringAudit_AllActionTypesAndPathRegistry verifies that every
// trigger authoring path across all action types (message, dispatch_agent,
// exec, github.comment), default webhook trigger creation, pause/delete
// preservation, #9837 role-change separation, PR-reopen system resume, and
// installation-role backfill normalisation emits the exact ruled mutation
// audit records (ptone/scion#9827).
func TestTriggerAuthoringAudit_AllActionTypesAndPathRegistry(t *testing.T) {
	f := setupTriggersTestFixture(t)
	setHubExperiments(t, f.srv, map[string]bool{
		experiments.Triggers:       true,
		experiments.GitHubTriggers: true,
		experiments.ExecSchedules:  true,
		conduitExperiment:          true,
	})
	bindGitHubAppForAuditTest(t, f, 982701)
	ctx := context.Background()

	// Create a scion_v1 replay-protected webhook endpoint WITH a default trigger (Site 2).
	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
		Name:          "audit-all-types-ep",
		SignatureMode: store.WebhookSignatureModeScionV1,
		DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{
			AgentID: f.targetAgent.ID,
			Message: "default-trigger-msg",
		},
	})
	require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
	var epResp WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &epResp))
	require.NotEmpty(t, epResp.TriggerID)

	// Site 2: default trigger creation emitted exactly 1 trigger_create audit.
	defaultAudits := listTriggerAuthoringAuditsFor(t, f.store, epResp.TriggerID)
	require.Len(t, defaultAudits, 1)
	defSum := decodeTriggerAuthoringSummary(t, defaultAudits[0])
	assert.Equal(t, triggerhandlers.TriggerMutationTypeCreate, defSum.Kind)
	assert.Equal(t, int64(0), defSum.RevisionBefore)
	assert.Equal(t, int64(1), defSum.RevisionAfter)
	assert.Equal(t, "principal", defSum.Actor)
	assert.False(t, defSum.Reattributed)
	assert.Equal(t, []string{store.TriggerActionMessage}, defSum.ActionTypes)
	assert.Equal(t, []string{f.targetAgent.ID}, defSum.TargetAgentIDs)

	execArgv := []string{"/usr/bin/env", "echo", "hello-exec"}
	execArgvUpdated := []string{"/usr/bin/env", "printf", "updated-exec", "v2"}

	// Cover create + metadata PATCH + dispatch-affecting PATCH + pause + resume + delete
	// across all 4 action types.
	actionCases := []struct {
		name           string
		source         TriggerSourceSpec
		matchTypes     []string
		action         TriggerActionSpec
		updatedAction  TriggerActionSpec
		wantActionType string
		wantTargetIDs  []string
		wantExecArgv   []string
		wantExecAfter  []string
	}{
		{
			name:           "message",
			source:         TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epResp.ID},
			matchTypes:     []string{"webhook.received"},
			action:         TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: "msg-1"},
			updatedAction:  TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: "msg-2"},
			wantActionType: store.TriggerActionMessage,
			wantTargetIDs:  []string{f.targetAgent.ID},
		},
		{
			name:           "dispatch_agent",
			source:         TriggerSourceSpec{Kind: store.TriggerSourceKindGitHub},
			matchTypes:     []string{"github.pull_request.opened"},
			action:         TriggerActionSpec{Type: store.TriggerActionDispatchAgent, Template: "developer", Task: "triage-1", GithubToken: DispatchAgentGitHubTokenInstallation},
			updatedAction:  TriggerActionSpec{Type: store.TriggerActionDispatchAgent, Template: "developer", Task: "triage-2", GithubToken: DispatchAgentGitHubTokenUserPreferred, AgentRole: string(AgentRoleBaseline)},
			wantActionType: store.TriggerActionDispatchAgent,
		},
		{
			name:           "exec",
			source:         TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epResp.ID},
			matchTypes:     []string{"webhook.received"},
			action:         TriggerActionSpec{Type: store.TriggerActionExec, AgentID: f.targetAgent.ID, Command: execArgv},
			updatedAction:  TriggerActionSpec{Type: store.TriggerActionExec, AgentID: f.targetAgent.ID, Command: execArgvUpdated},
			wantActionType: store.TriggerActionExec,
			wantTargetIDs:  []string{f.targetAgent.ID},
			wantExecArgv:   execArgv,
			wantExecAfter:  execArgvUpdated,
		},
		{
			name:           "github_comment",
			source:         TriggerSourceSpec{Kind: store.TriggerSourceKindGitHub},
			matchTypes:     []string{"github.pull_request.opened"},
			action:         TriggerActionSpec{Type: store.TriggerActionGitHubComment, Body: "comment-1"},
			updatedAction:  TriggerActionSpec{Type: store.TriggerActionGitHubComment, Body: "comment-2"},
			wantActionType: store.TriggerActionGitHubComment,
		},
	}

	for _, tc := range actionCases {
		t.Run(tc.name, func(t *testing.T) {
			// 1. Create -> 1 trigger.create
			createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
				Name:   "audit-type-" + tc.name,
				Source: tc.source,
				Match:  &TriggerMatchSpec{Types: tc.matchTypes},
				Action: tc.action,
			})
			require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
			var created TriggerResponse
			require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))

			createAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
				MutationType: triggerhandlers.TriggerMutationTypeCreate,
				TargetType:   "trigger",
				TargetID:     created.ID,
			})
			require.NoError(t, err)
			require.Len(t, createAudits, 1)
			cSum := decodeTriggerAuthoringSummary(t, createAudits[0])
			assert.Equal(t, created.ID, cSum.TriggerID)
			assert.Equal(t, triggerhandlers.TriggerMutationTypeCreate, cSum.Kind)
			assert.Equal(t, int64(0), cSum.RevisionBefore)
			assert.Equal(t, int64(1), cSum.RevisionAfter)
			assert.Equal(t, "principal", cSum.Actor)
			assert.False(t, cSum.Reattributed)
			assert.Equal(t, []string{tc.wantActionType}, cSum.ActionTypes)
			assert.Equal(t, tc.wantTargetIDs, cSum.TargetAgentIDs)
			if len(tc.wantExecArgv) > 0 {
				require.Len(t, cSum.ExecActions, 1)
				assert.Equal(t, len(tc.wantExecArgv), cSum.ExecActions[0].Argc)
				assert.Equal(t, agentcontrol.ExecArgvDigest(tc.wantExecArgv), cSum.ExecActions[0].CommandSHA256)
			}

			// 2. Metadata-only PATCH -> 1 trigger.update (reattributed=false)
			desc := "updated description for " + tc.name
			metaRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
				Description: &desc,
			})
			require.Equal(t, http.StatusOK, metaRec.Code, metaRec.Body.String())

			// 3. Action PATCH -> 1 more trigger.update (reattributed=true)
			actRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
				Action: &tc.updatedAction,
			})
			require.Equal(t, http.StatusOK, actRec.Code, actRec.Body.String())

			updAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
				MutationType: triggerhandlers.TriggerMutationTypeUpdate,
				TargetType:   "trigger",
				TargetID:     created.ID,
			})
			require.NoError(t, err)
			require.Len(t, updAudits, 2)
			var sawMeta, sawReattrib bool
			for _, rec := range updAudits {
				s := decodeTriggerAuthoringSummary(t, rec)
				assert.Equal(t, s.RevisionBefore+1, s.RevisionAfter)
				assert.Equal(t, "principal", s.Actor)
				if !s.Reattributed {
					sawMeta = true
					assert.Equal(t, []string{triggerhandlers.TriggerAuditFieldDescription}, s.ChangedFields)
				} else {
					sawReattrib = true
					assert.Contains(t, s.ChangedFields, triggerhandlers.TriggerAuditFieldActions)
					if len(tc.wantExecAfter) > 0 {
						require.Len(t, s.ExecActions, 1)
						assert.Equal(t, len(tc.wantExecAfter), s.ExecActions[0].Argc)
						assert.Equal(t, agentcontrol.ExecArgvDigest(tc.wantExecAfter), s.ExecActions[0].CommandSHA256)
					}
				}
			}
			assert.True(t, sawMeta, "expected metadata-only trigger.update")
			assert.True(t, sawReattrib, "expected reattributed trigger.update")

			// For dispatch_agent token switch, #9837's trigger_agent_role_change
			// must remain a separate record emitted alongside trigger.update.
			if tc.name == "dispatch_agent" {
				roleAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
					MutationType: mutationTypeTriggerAgentRoleChange,
					TargetType:   "trigger",
					TargetID:     created.ID,
				})
				require.NoError(t, err)
				require.Len(t, roleAudits, 1, "trigger_agent_role_change must stay a separate record alongside trigger.update")
			}

			// 4. Pause -> keeps trigger_pause, emits 0 authoring audits.
			beforeAuthoring := len(listTriggerAuthoringAuditsFor(t, f.store, created.ID))
			pauseRec := f.doTrigger(t, f.ownerAuth, created.ID+"/pause", http.MethodPost, nil)
			require.Equal(t, http.StatusOK, pauseRec.Code, pauseRec.Body.String())
			assert.Equal(t, beforeAuthoring, len(listTriggerAuthoringAuditsFor(t, f.store, created.ID)), "pause must not emit authoring audit")
			pauseAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
				MutationType: triggerMutationTypePause,
				TargetType:   "trigger",
				TargetID:     created.ID,
			})
			require.NoError(t, err)
			require.Len(t, pauseAudits, 1, "pause must keep trigger_pause record")

			// 5. Resume -> 1 trigger.resume (reattributed=true)
			resumeRec := f.doTrigger(t, f.ownerAuth, created.ID+"/resume", http.MethodPost, nil)
			require.Equal(t, http.StatusOK, resumeRec.Code, resumeRec.Body.String())
			resumeAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
				MutationType: triggerhandlers.TriggerMutationTypeResume,
				TargetType:   "trigger",
				TargetID:     created.ID,
			})
			require.NoError(t, err)
			require.Len(t, resumeAudits, 1)
			rSum := decodeTriggerAuthoringSummary(t, resumeAudits[0])
			assert.Equal(t, triggerhandlers.TriggerMutationTypeResume, rSum.Kind)
			assert.Equal(t, "principal", rSum.Actor)
			assert.True(t, rSum.Reattributed)
			assert.Equal(t, rSum.RevisionBefore+1, rSum.RevisionAfter)
			assert.Contains(t, rSum.ChangedFields, triggerhandlers.TriggerAuditFieldStatus)

			// 6. Delete -> keeps trigger_delete, emits 0 authoring audits.
			beforeDel := len(listTriggerAuthoringAuditsFor(t, f.store, created.ID))
			delRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodDelete, nil)
			require.Equal(t, http.StatusNoContent, delRec.Code, delRec.Body.String())
			assert.Equal(t, beforeDel, len(listTriggerAuthoringAuditsFor(t, f.store, created.ID)), "delete must not emit authoring audit")
			delAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
				MutationType: triggerMutationTypeDelete,
				TargetType:   "trigger",
				TargetID:     created.ID,
			})
			require.NoError(t, err)
			require.Len(t, delAudits, 1, "delete must keep trigger_delete record")
		})
	}

	// Site 6: installation-role backfill writes 1 in-tx trigger.normalise record
	// AND keeps the existing async trigger_installation_role_backfill record.
	legacyTr := &store.Trigger{
		ID:         api.NewUUID(),
		ProjectID:  f.projectID,
		Name:       "audit-legacy-backfill-tr",
		SourceKind: store.TriggerSourceKindGitHub,
		MatchTypes: []string{"github.pull_request.opened"},
		Actions: []store.TriggerAction{{
			Type:    store.TriggerActionDispatchAgent,
			Payload: `{"template":"developer","task":"legacy-task","githubToken":"installation"}`,
		}},
		Status: store.TriggerStatusActive,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind: store.DelegationPrincipalUser,
			InitiatorPrincipalID:   f.owner.ID,
			AuthorizationRevision:  1,
		},
		AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingUnrecorded},
	}
	require.NoError(t, f.store.CreateTrigger(ctx, legacyTr))
	res, err := f.srv.BackfillInstallationTriggerAgentRoles(ctx)
	require.NoError(t, err)
	require.Contains(t, res.Updated, legacyTr.ID)

	normAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: triggerhandlers.TriggerMutationTypeNormalise,
		TargetType:   "trigger",
		TargetID:     legacyTr.ID,
	})
	require.NoError(t, err)
	require.Len(t, normAudits, 1)
	assert.Equal(t, "system", normAudits[0].ActorPrincipalKind)
	assert.Equal(t, "system", normAudits[0].ActorPrincipalID)
	nSum := decodeTriggerAuthoringSummary(t, normAudits[0])
	assert.Equal(t, triggerhandlers.TriggerMutationTypeNormalise, nSum.Kind)
	assert.Equal(t, "system", nSum.Actor)
	assert.False(t, nSum.Reattributed)
	assert.Equal(t, int64(1), nSum.RevisionBefore)
	assert.Equal(t, int64(2), nSum.RevisionAfter)
	assert.Equal(t, []string{triggerhandlers.TriggerAuditFieldActions}, nSum.ChangedFields)

	// Flush async audit writer and verify existing trigger_installation_role_backfill is still emitted.
	require.NoError(t, f.srv.CloseAuditWriter(ctx))
	bfAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: mutationTypeTriggerInstallationRoleBackfill,
		TargetType:   "trigger",
		TargetID:     legacyTr.ID,
	})
	require.NoError(t, err)
	require.Len(t, bfAudits, 1, "existing trigger_installation_role_backfill record must stay alongside trigger.normalise")
}

// TestTriggerAuthoringAudit_NoOpPatchEmitsNoRecord verifies C4: both an empty
// PATCH {} and a same-value metadata PATCH emit 0 trigger.update records and
// leave the trigger revision unchanged.
func TestTriggerAuthoringAudit_NoOpPatchEmitsNoRecord(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
		Name:          "noop-patch-ep",
		SignatureMode: store.WebhookSignatureModeScionV1,
	})
	require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:        "noop-patch-tr",
		Description: "unchanged-desc",
		Source:      TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:       &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action:      TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))

	emptyRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{})
	require.Equal(t, http.StatusOK, emptyRec.Code, emptyRec.Body.String())
	var afterEmpty TriggerResponse
	require.NoError(t, json.Unmarshal(emptyRec.Body.Bytes(), &afterEmpty))
	assert.Equal(t, created.Revision, afterEmpty.Revision)

	sameName := "noop-patch-tr"
	sameDesc := "unchanged-desc"
	sameRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Name:        &sameName,
		Description: &sameDesc,
	})
	require.Equal(t, http.StatusOK, sameRec.Code, sameRec.Body.String())
	var afterSame TriggerResponse
	require.NoError(t, json.Unmarshal(sameRec.Body.Bytes(), &afterSame))
	assert.Equal(t, created.Revision, afterSame.Revision)

	updAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: triggerhandlers.TriggerMutationTypeUpdate,
		TargetType:   "trigger",
		TargetID:     created.ID,
	})
	require.NoError(t, err)
	assert.Empty(t, updAudits, "no-op PATCH must emit zero trigger.update records")
}

// TestTriggerAuthoringAudit_RevisionOnlyReattributionResume verifies C4:
// resuming a paused trigger with no config edits (pure revision re-attribution)
// emits exactly one trigger.resume record with reattributed=true.
func TestTriggerAuthoringAudit_RevisionOnlyReattributionResume(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
		Name:          "reattrib-resume-ep",
		SignatureMode: store.WebhookSignatureModeScionV1,
	})
	require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "reattrib-resume-tr",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))

	pauseRec := f.doTrigger(t, f.ownerAuth, created.ID+"/pause", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, pauseRec.Code, pauseRec.Body.String())
	var paused TriggerResponse
	require.NoError(t, json.Unmarshal(pauseRec.Body.Bytes(), &paused))

	resumeRec := f.doTrigger(t, f.ownerAuth, created.ID+"/resume", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, resumeRec.Code, resumeRec.Body.String())
	var resumed TriggerResponse
	require.NoError(t, json.Unmarshal(resumeRec.Body.Bytes(), &resumed))
	assert.Equal(t, paused.Revision+1, resumed.Revision)

	resumeAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: triggerhandlers.TriggerMutationTypeResume,
		TargetType:   "trigger",
		TargetID:     created.ID,
	})
	require.NoError(t, err)
	require.Len(t, resumeAudits, 1)
	sum := decodeTriggerAuthoringSummary(t, resumeAudits[0])
	assert.Equal(t, triggerhandlers.TriggerMutationTypeResume, sum.Kind)
	assert.Equal(t, created.ID, sum.TriggerID)
	assert.Equal(t, "principal", sum.Actor)
	assert.True(t, sum.Reattributed, "principal resume must record reattributed=true")
	assert.Equal(t, paused.Revision, sum.RevisionBefore)
	assert.Equal(t, resumed.Revision, sum.RevisionAfter)
	assert.Contains(t, sum.ChangedFields, triggerhandlers.TriggerAuditFieldStatus)
}

// TestTriggerAuthoringAudit_ContentFreeAcrossAllSites verifies C1 and the arch
// ruling: feeding sentinel rule text, sentinel exec argv, and a sentinel target
// agent name (plus trigger name, description, message/task bodies) through EVERY
// covered site produces serialized MutationAuditRecords containing NONE of the
// sentinels.
func TestTriggerAuthoringAudit_ContentFreeAcrossAllSites(t *testing.T) {
	f := setupTriggersTestFixture(t)
	setHubExperiments(t, f.srv, map[string]bool{
		experiments.Triggers:       true,
		experiments.GitHubTriggers: true,
		experiments.ExecSchedules:  true,
		conduitExperiment:          true,
	})
	bindGitHubAppForAuditTest(t, f, 982702)
	ctx := context.Background()

	const (
		sentinelRuleText   = "SENTINEL_RULE_TEXT_9827"
		sentinelExecArgv   = "SENTINEL_EXEC_ARGV_9827"
		sentinelTargetName = "sentinel-target-name-9827"
		sentinelTrigName   = "sentinel-trigger-name-9827"
		sentinelDesc       = "SENTINEL_DESCRIPTION_9827"
		sentinelMsgBody    = "SENTINEL_MESSAGE_BODY_9827"
		sentinelTaskBody   = "SENTINEL_TASK_BODY_9827"
	)

	// Rename the target agent to the sentinel target name so every site resolves it.
	targetAg, err := f.store.GetAgent(ctx, f.targetAgent.ID)
	require.NoError(t, err)
	targetAg.Name = sentinelTargetName
	targetAg.Slug = sentinelTargetName
	require.NoError(t, f.store.UpdateAgent(ctx, targetAg))

	sentinels := []string{
		sentinelRuleText,
		sentinelExecArgv,
		sentinelTargetName,
		sentinelTrigName,
		sentinelDesc,
		sentinelMsgBody,
		sentinelTaskBody,
	}

	assertRecordContentFree := func(t *testing.T, site string, rec *store.MutationAuditRecord) {
		t.Helper()
		raw, mErr := json.Marshal(rec)
		require.NoError(t, mErr)
		serialized := string(raw)
		for _, s := range sentinels {
			assert.NotContains(t, serialized, s, "site %s leaked sentinel %q into serialized audit record", site, s)
		}
	}

	// Site 2: default webhook trigger creation targeting sentinelTargetName.
	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
		Name:          "cf-ep",
		SignatureMode: store.WebhookSignatureModeScionV1,
		DefaultTrigger: &WebhookEndpointDefaultTriggerSpec{
			AgentName: sentinelTargetName,
			Message:   sentinelMsgBody,
		},
	})
	require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))
	require.NotEmpty(t, ep.TriggerID)
	defAudits := listTriggerAuthoringAuditsFor(t, f.store, ep.TriggerID)
	require.Len(t, defAudits, 1)
	assertRecordContentFree(t, "createWebhookEndpoint_defaultTrigger", defAudits[0])

	// Site 1: POST /triggers with sentinel rule text, exec argv, and target name.
	argv1 := []string{"/bin/echo", sentinelExecArgv}
	rule1 := `event.subject == "` + sentinelRuleText + `"`
	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:        sentinelTrigName,
		Description: sentinelDesc,
		Source:      TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:       &TriggerMatchSpec{Types: []string{"webhook.received"}, Expr: rule1},
		Actions: &[]TriggerActionSpec{
			{Type: store.TriggerActionExec, AgentName: sentinelTargetName, Command: argv1},
			{Type: store.TriggerActionMessage, AgentName: sentinelTargetName, Message: sentinelMsgBody},
		},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))
	createAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: triggerhandlers.TriggerMutationTypeCreate,
		TargetType:   "trigger",
		TargetID:     created.ID,
	})
	require.NoError(t, err)
	require.Len(t, createAudits, 1)
	assertRecordContentFree(t, "CreateTriggerCore", createAudits[0])
	cSum := decodeTriggerAuthoringSummary(t, createAudits[0])
	require.Len(t, cSum.ExecActions, 1)
	assert.Equal(t, len(argv1), cSum.ExecActions[0].Argc)
	assert.Equal(t, agentcontrol.ExecArgvDigest(argv1), cSum.ExecActions[0].CommandSHA256)

	// Site 3: PATCH /triggers/{id} with updated sentinel rule text, exec argv, and target name.
	argv2 := []string{"/bin/echo", sentinelExecArgv, "v2"}
	rule2 := `event.subject == "` + sentinelRuleText + `-v2"`
	newDesc := sentinelDesc + "-v2"
	patchRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Description: &newDesc,
		Match:       &TriggerMatchPatchSpec{Expr: &rule2},
		Actions: &[]TriggerActionSpec{
			{Type: store.TriggerActionExec, AgentName: sentinelTargetName, Command: argv2},
		},
	})
	require.Equal(t, http.StatusOK, patchRec.Code, patchRec.Body.String())
	updAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: triggerhandlers.TriggerMutationTypeUpdate,
		TargetType:   "trigger",
		TargetID:     created.ID,
	})
	require.NoError(t, err)
	require.Len(t, updAudits, 1)
	assertRecordContentFree(t, "UpdateTriggerCore", updAudits[0])
	uSum := decodeTriggerAuthoringSummary(t, updAudits[0])
	require.Len(t, uSum.ExecActions, 1)
	assert.Equal(t, len(argv2), uSum.ExecActions[0].Argc)
	assert.Equal(t, agentcontrol.ExecArgvDigest(argv2), uSum.ExecActions[0].CommandSHA256)

	// Site 4: POST /triggers/{id}/resume on the sentinel-laden trigger.
	require.Equal(t, http.StatusOK, f.doTrigger(t, f.ownerAuth, created.ID+"/pause", http.MethodPost, nil).Code)
	require.Equal(t, http.StatusOK, f.doTrigger(t, f.ownerAuth, created.ID+"/resume", http.MethodPost, nil).Code)
	resumeAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: triggerhandlers.TriggerMutationTypeResume,
		TargetType:   "trigger",
		TargetID:     created.ID,
	})
	require.NoError(t, err)
	require.Len(t, resumeAudits, 1)
	assertRecordContentFree(t, "ResumeTriggerCore", resumeAudits[0])

	// Site 5: PR-reopen system resume on a sentinel-laden trigger.
	prTr := &store.Trigger{
		ID:          api.NewUUID(),
		ProjectID:   f.projectID,
		Name:        sentinelTrigName + "-pr",
		Description: sentinelDesc,
		SourceKind:  store.TriggerSourceKindGitHub,
		MatchTypes:  []string{"github.check_suite.completed"},
		MatchRules:  []store.TriggerMatchRule{{Dialect: store.TriggerDialectCEL, Expr: rule1}},
		MatchForm:   `{"preset":"pr_ci_complete","fields":{"pr":"octo-audit/repo#42"}}`,
		Actions: []store.TriggerAction{{
			Type:    store.TriggerActionExec,
			Payload: `{"agentId":"` + f.targetAgent.ID + `","agentName":"` + sentinelTargetName + `","command":["/bin/echo","` + sentinelExecArgv + `"]}`,
		}},
		Status:       store.TriggerStatusPaused,
		StatusReason: store.TriggerStatusReasonPRClosed,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind: store.DelegationPrincipalUser,
			InitiatorPrincipalID:   f.owner.ID,
			AuthorizationRevision:  1,
		},
		AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingUnrecorded},
	}
	require.NoError(t, f.store.CreateTrigger(ctx, prTr))
	resumedCount := f.srv.triggerSvc().ResumeCIPresetTriggersForReopenedPR(
		ctx, f.projectID, store.TriggerSourceKindGitHub, "", "pr_ci_complete", "octo-audit/repo#42",
	)
	require.Equal(t, 1, resumedCount)
	prResumeAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: triggerhandlers.TriggerMutationTypeResume,
		TargetType:   "trigger",
		TargetID:     prTr.ID,
	})
	require.NoError(t, err)
	require.Len(t, prResumeAudits, 1)
	assertRecordContentFree(t, "resumePRClosedTrigger", prResumeAudits[0])
	prSum := decodeTriggerAuthoringSummary(t, prResumeAudits[0])
	assert.Equal(t, "system", prSum.Actor)
	assert.False(t, prSum.Reattributed)
	require.Len(t, prSum.ExecActions, 1)
	assert.Equal(t, agentcontrol.ExecArgvDigest(argv1), prSum.ExecActions[0].CommandSHA256)

	// Site 6: BackfillInstallationTriggerAgentRoles on a sentinel-laden trigger
	// (dispatch_agent + exec + sentinel rule text + sentinel target name).
	bfTr := &store.Trigger{
		ID:          api.NewUUID(),
		ProjectID:   f.projectID,
		Name:        sentinelTrigName + "-bf",
		Description: sentinelDesc,
		SourceKind:  store.TriggerSourceKindGitHub,
		MatchTypes:  []string{"github.pull_request.opened"},
		MatchRules:  []store.TriggerMatchRule{{Dialect: store.TriggerDialectCEL, Expr: rule1}},
		Actions: []store.TriggerAction{
			{
				Type:    store.TriggerActionDispatchAgent,
				Payload: `{"template":"developer","task":"` + sentinelTaskBody + `","githubToken":"installation"}`,
			},
			{
				Type:    store.TriggerActionExec,
				Payload: `{"agentId":"` + f.targetAgent.ID + `","agentName":"` + sentinelTargetName + `","command":["/bin/echo","` + sentinelExecArgv + `"]}`,
			},
		},
		Status: store.TriggerStatusActive,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind: store.DelegationPrincipalUser,
			InitiatorPrincipalID:   f.owner.ID,
			AuthorizationRevision:  1,
		},
		AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingUnrecorded},
	}
	require.NoError(t, f.store.CreateTrigger(ctx, bfTr))
	bfRes, err := f.srv.BackfillInstallationTriggerAgentRoles(ctx)
	require.NoError(t, err)
	require.Contains(t, bfRes.Updated, bfTr.ID)

	normAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: triggerhandlers.TriggerMutationTypeNormalise,
		TargetType:   "trigger",
		TargetID:     bfTr.ID,
	})
	require.NoError(t, err)
	require.Len(t, normAudits, 1)
	assertRecordContentFree(t, "BackfillInstallationTriggerAgentRoles", normAudits[0])
	bfSum := decodeTriggerAuthoringSummary(t, normAudits[0])
	assert.Equal(t, "system", bfSum.Actor)
	assert.False(t, bfSum.Reattributed)
	require.Len(t, bfSum.ExecActions, 1)
	assert.Equal(t, agentcontrol.ExecArgvDigest(argv1), bfSum.ExecActions[0].CommandSHA256)
}

// TestTriggerAuthoringAudit_AtomicRollbackOnAuditFailure verifies that a
// CreateMutationAudit failure inside the transaction rolls back the trigger
// create, update, and resume.
func TestTriggerAuthoringAudit_AtomicRollbackOnAuditFailure(t *testing.T) {
	faultErr := errors.New("injected audit store failure")
	srv, baseStore := testServer(t)
	var failAudit atomic.Bool
	_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		wrapTx := func(tx store.Store) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: tx,
				Fault: f,
				OnCreateMutationAudit: func(ctx context.Context, rec *store.MutationAuditRecord) error {
					if failAudit.Load() && (rec.MutationType == triggerhandlers.TriggerMutationTypeCreate ||
						rec.MutationType == triggerhandlers.TriggerMutationTypeUpdate ||
						rec.MutationType == triggerhandlers.TriggerMutationTypeResume) {
						return faultErr
					}
					return tx.CreateMutationAudit(ctx, rec)
				},
			}
		}
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnWithTx: func(ctx context.Context, fn func(tx store.Store) error) error {
				return inner.WithTx(ctx, func(tx store.Store) error {
					return fn(wrapTx(tx))
				})
			},
		}
	})
	fault.Arm()
	f := setupTriggersTestFixtureOnServer(t, srv, srv.store)
	ctx := context.Background()

	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
		Name:          "rollback-ep",
		SignatureMode: store.WebhookSignatureModeScionV1,
	})
	require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

	// 1. Failing CreateMutationAudit rolls back CreateTrigger.
	failAudit.Store(true)
	createFail := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "rollback-create-tr",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusInternalServerError, createFail.Code, createFail.Body.String())
	list, err := baseStore.ListTriggers(ctx, store.TriggerFilter{ProjectID: f.projectID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, list.Items, "failed audit must roll back trigger create")

	// 2. Create succeeds when audit succeeds, then failing audit rolls back PATCH.
	failAudit.Store(false)
	createOK := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "rollback-ok-tr",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, createOK.Code, createOK.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createOK.Body.Bytes(), &created))

	failAudit.Store(true)
	newDesc := "should-rollback"
	patchFail := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Description: &newDesc,
	})
	require.Equal(t, http.StatusInternalServerError, patchFail.Code, patchFail.Body.String())
	afterPatchFail, err := baseStore.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Empty(t, afterPatchFail.Description, "failed audit must roll back trigger PATCH")
	assert.Equal(t, int64(1), afterPatchFail.Revision)

	// 3. Pause succeeds (uses trigger_pause), then failing audit rolls back Resume.
	require.Equal(t, http.StatusOK, f.doTrigger(t, f.ownerAuth, created.ID+"/pause", http.MethodPost, nil).Code)
	resumeFail := f.doTrigger(t, f.ownerAuth, created.ID+"/resume", http.MethodPost, nil)
	require.Equal(t, http.StatusInternalServerError, resumeFail.Code, resumeFail.Body.String())
	afterResumeFail, err := baseStore.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, afterResumeFail.Status, "failed audit must roll back trigger resume")
}
