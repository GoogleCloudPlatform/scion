//go:build !no_sqlite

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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/egress"
	systemoneruntime "github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

func enableSystemOneExperimentForTriggerTest(t *testing.T, srv *Server, enabled bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		if e.Name == experiments.SystemOne {
			e.Default = enabled
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
}

func TestTriggerAuthoring_SystemOneD1AllowlistAndD2AgentExclusion(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "so-auth-ep"})
	require.Equal(t, http.StatusCreated, epRec.Code)
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

	// Create an enabled System One instance in the hub store.
	now := time.Now().UTC()
	inst := &store.SystemOneInstance{
		ID:        tid("so-inst-1"),
		Name:      "hub-judge",
		Adapter:   "typesafe",
		Model:     "jev-v1",
		Endpoint:  "https://judge.example.com",
		Auth:      store.SystemOneInstanceAuth{Kind: "api_key"},
		Enabled:   true,
		Revision:  1,
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, f.store.CreateSystemOneInstance(ctx, inst))

	soExpr := `{"inputs":["event.subject"],"spec":{"version":1,"binding":{"instance":"hub-judge"},"questions":[{"id":"q1","type":"binary","instructions":"Is this urgent?"}],"output":{"question":"q1"}}}`

	// 1. With hub.system_one OFF: authoring a system_one element is refused (400 invalid_rule, unknown_dialect).
	enableSystemOneExperimentForTriggerTest(t, f.srv, false)
	recOff := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "so-exp-off",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Rules: []TriggerMatchRuleSpec{
				{Dialect: "cel", Expr: `event.type == "webhook.received"`},
				{Dialect: "system_one", Expr: soExpr},
			},
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, recOff.Code, recOff.Body.String())
	ebOff := decodeTriggerRuleError(t, recOff)
	assert.Equal(t, ErrCodeInvalidRule, ebOff.Code)
	assert.Equal(t, ruleengine.ReasonUnknownDialect, ebOff.Details["reason"])

	// Enable hub.system_one experiment.
	enableSystemOneExperimentForTriggerTest(t, f.srv, true)

	// 2. D1: Project instance allowlist is EMPTY by default -> 400 invalid_rule (binding error).
	recNoAllow := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "so-not-allowlisted",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Rules: []TriggerMatchRuleSpec{
				{Dialect: "system_one", Expr: soExpr},
			},
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, recNoAllow.Code, recNoAllow.Body.String())
	ebNoAllow := decodeTriggerRuleError(t, recNoAllow)
	assert.Equal(t, ErrCodeInvalidRule, ebNoAllow.Code)
	assert.Equal(t, "binding", ebNoAllow.Details["category"])

	// Opt the project into "hub-judge" (D1 explicit opt-in).
	_, _, err := f.store.SetProjectSystemOneInstances(ctx, f.projectID, []string{"hub-judge"})
	require.NoError(t, err)

	// 3. D2: Agent caller may NOT author System One elements -> 400 invalid_rule {reason: agent_not_allowed}.
	recAgentSO := f.doTrigger(t, f.agentAAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "so-agent-denied",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Rules: []TriggerMatchRuleSpec{
				{Dialect: "cel", Expr: `event.type == "webhook.received"`},
				{Dialect: "system_one", Expr: soExpr},
			},
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.agentA.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, recAgentSO.Code, recAgentSO.Body.String())
	ebAgent := decodeTriggerRuleError(t, recAgentSO)
	assert.Equal(t, ErrCodeInvalidRule, ebAgent.Code)
	assert.Equal(t, "agent_not_allowed", ebAgent.Details["reason"])

	// 3b. O3: Legacy scalar match.dialect: "system_one" is also refused for agent callers.
	recAgentLegacySO := f.doTrigger(t, f.agentAAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "so-agent-denied-legacy-scalar",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Dialect: "system_one",
			Expr:    soExpr,
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.agentA.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, recAgentLegacySO.Code, recAgentLegacySO.Body.String())
	ebAgentLegacy := decodeTriggerRuleError(t, recAgentLegacySO)
	assert.Equal(t, ErrCodeInvalidRule, ebAgentLegacy.Code)
	assert.Equal(t, "agent_not_allowed", ebAgentLegacy.Details["reason"])

	// 4. User caller with allowlisted instance succeeds (201 Created).
	recOK := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "so-owner-ok",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Rules: []TriggerMatchRuleSpec{
				{Dialect: "cel", Expr: `event.type == "webhook.received"`},
				{Dialect: "system_one", Expr: soExpr},
			},
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, recOK.Code, recOK.Body.String())

	// 4b. R4: Malformed / non-dotted payload_paths (e.g. RFC 6901 "/pull_request/title")
	// are refused at authoring (400 invalid_rule, category: input) so they never silently
	// narrow to "{}".
	badPathExpr := `{"inputs":["event.payload"],"payload_paths":["/pull_request/title"],"spec":{"version":1,"binding":{"instance":"hub-judge"},"questions":[{"id":"q1","type":"binary","instructions":"Is this urgent?"}],"output":{"question":"q1"}}}`
	recBadPath := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "so-bad-payload-path",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Rules: []TriggerMatchRuleSpec{
				{Dialect: "system_one", Expr: badPathExpr},
			},
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusBadRequest, recBadPath.Code, recBadPath.Body.String())
	ebBadPath := decodeTriggerRuleError(t, recBadPath)
	assert.Equal(t, ErrCodeInvalidRule, ebBadPath.Code)
	assert.Equal(t, "input", ebBadPath.Details["category"])

	// 5. Removing the instance from the project allowlist refuses subsequent resume (400 invalid_rule).
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(recOK.Body.Bytes(), &created))
	_, _, err = f.store.SetProjectSystemOneInstances(ctx, f.projectID, nil)
	require.NoError(t, err)
	pauseRec := f.doTrigger(t, f.ownerAuth, created.ID+"/pause", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, pauseRec.Code, pauseRec.Body.String())

	resumeRec := f.doTrigger(t, f.ownerAuth, created.ID+"/resume", http.MethodPost, nil)
	require.Equal(t, http.StatusBadRequest, resumeRec.Code, resumeRec.Body.String())
	ebResume := decodeTriggerRuleError(t, resumeRec)
	assert.Equal(t, ErrCodeInvalidRule, ebResume.Code)
	assert.Equal(t, "binding", ebResume.Details["category"])
}

type m1CountingSecretBackend struct {
	secret.SecretBackend
	reads *atomic.Int32
}

func (c *m1CountingSecretBackend) Get(ctx context.Context, name, scope, scopeID string) (*secret.SecretWithValue, error) {
	c.reads.Add(1)
	return c.SecretBackend.Get(ctx, name, scope, scopeID)
}

// TestTriggerDispatcher_M1RecordedAuthorityPreEgressProductionWiring proves M1
// and DA-1/R3 through the real production serverTriggerCore /
// checkTriggerRecordedAuthority / resolveRecordedAuthority / SystemOneRuntime /
// SecretBackend wiring:
//   - authorized project-member author: secret read + provider call occur;
//   - authorized trigger:create-only UAT (bounded ceiling, no trigger:update):
//     secret read + provider call occur;
//   - authorized project-admin author: secret read + provider call occur;
//   - de-roled author (downgraded to project-viewer): 0 secret reads, 0 provider
//     calls, terminal refused fire with ErrFireRecordedAuthorityRefused;
//   - removed author (project role binding deleted): 0 secret reads, 0 provider
//     calls, terminal refused fire with ErrFireRecordedAuthorityRefused;
//   - deleted author (user deleted from store): 0 secret reads, 0 provider calls,
//     terminal refused fire with ErrFireRecordedAuthorityRefused.
func TestTriggerDispatcher_M1RecordedAuthorityPreEgressProductionWiring(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()
	enableSystemOneExperimentForTriggerTest(t, f.srv, true)

	var providerCalls atomic.Int32
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		providerCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
		  "model": "jev-1.14.0",
		  "answers": {
		    "q1": {"type": "noul", "noul": 0.92}
		  },
		  "usage": {"input_tokens": 12, "output_tokens": 2}
		}`))
	}))
	t.Cleanup(tlsSrv.Close)

	f.srv.setSystemOneRuntimeOptions(
		systemoneruntime.WithEgressOptionsForTesting(
			egress.WithLoopbackServerForTesting(tlsSrv.URL, tlsSrv.Client()),
		),
	)

	var secretReads atomic.Int32
	f.srv.SetSecretBackend(&m1CountingSecretBackend{
		SecretBackend: f.srv.secretBackend,
		reads:         &secretReads,
	})

	// Create a real enabled typesafe instance via the admin API (stores encrypted API key).
	superAdmin, err := f.store.GetUser(ctx, hubConfigTokenUser(t, f.store, "m1-s1-admin", store.SystemRoleSuperAdmin))
	require.NoError(t, err)
	createInstRec := doRequestAsUser(t, f.srv, superAdmin, http.MethodPost, systemOneAdminPath, map[string]any{
		"name":    "hub-judge-m1",
		"adapter": "typesafe",
		"model":   "jev-1.14.0",
		"auth":    map[string]any{"kind": "api_key", "apiKey": "sk-offline-m1-test-key-0001"},
	})
	require.Equal(t, http.StatusCreated, createInstRec.Code, createInstRec.Body.String())

	instRow, err := f.store.GetSystemOneInstanceByName(ctx, "hub-judge-m1")
	require.NoError(t, err)
	instRow.Endpoint = tlsSrv.URL
	require.NoError(t, f.store.UpdateSystemOneInstance(ctx, instRow))

	_, _, err = f.store.SetProjectSystemOneInstances(ctx, f.projectID, []string{"hub-judge-m1"})
	require.NoError(t, err)

	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "m1-ep"})
	require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

	// Create a member-owned target agent so f.member (project-member, which holds
	// trigger.create but NOT trigger.update) can author a message trigger.
	memberAgent := &store.Agent{
		ID:        tid("m1-member-agent"),
		Slug:      "m1-member-agent",
		Name:      "m1-member-agent",
		ProjectID: f.projectID,
		OwnerID:   f.member.ID,
		Phase:     "running",
	}
	require.NoError(t, f.store.CreateAgent(ctx, memberAgent))

	soExpr := `{"inputs":["event.subject"],"spec":{"version":1,"binding":{"instance":"hub-judge-m1"},"questions":[{"id":"q1","type":"binary","instructions":"Is this urgent?"}],"output":{"question":"q1"}}}`

	// Construct the real production dispatcher wired to serverTriggerCore.
	disp, err := f.srv.newTriggerDispatcher(nil)
	require.NoError(t, err)

	dispatchAndLoadFire := func(evTag, triggerID string) *store.TriggerFire {
		t.Helper()
		ev := &store.TriggerEvent{
			ID:         tid("m1-ev-" + evTag),
			ProjectID:  f.projectID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   ep.ID,
			Type:       "webhook.received",
			Subject:    "production outage on auth",
			DedupKey:   "m1-dedup-" + evTag,
			ReceivedAt: time.Now().UTC(),
		}
		require.NoError(t, f.store.CreateTriggerEvent(ctx, ev))
		payload, mErr := json.Marshal(trigger.EventQueuePayload{
			Version: trigger.EventQueuePayloadVersion,
			EventID: ev.ID,
		})
		require.NoError(t, mErr)
		res := disp.HandleItem(ctx, durablequeue.Item{
			Kind:     trigger.EventQueueKind,
			DedupKey: ev.ID,
			Payload:  payload,
		}, nil)
		require.True(t, res.Done, "event %s HandleItem should finish: err=%v retryAt=%v", evTag, res.Err, res.RetryAt)

		fires, lErr := f.store.ListTriggerFires(ctx, store.TriggerFireFilter{
			ProjectID: f.projectID,
			TriggerID: triggerID,
		}, store.ListOptions{Limit: 20})
		require.NoError(t, lErr)
		for i := range fires.Items {
			if fires.Items[i].EventID == ev.ID {
				return &fires.Items[i]
			}
		}
		t.Fatalf("no fire recorded for event %s trigger %s", ev.ID, triggerID)
		return nil
	}

	// 1a. Positive control (DA-1/R3): project-member author (holds trigger.create, NOT trigger.update).
	trMemberRec := f.doTrigger(t, f.memberAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "m1-member-trig",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Rules: []TriggerMatchRuleSpec{
				{Dialect: "cel", Expr: `event.type == "webhook.received"`},
				{Dialect: "system_one", Expr: soExpr},
			},
		},
		Action: TriggerActionSpec{Type: "message", AgentID: memberAgent.ID, Message: "alert"},
	})
	require.Equal(t, http.StatusCreated, trMemberRec.Code, trMemberRec.Body.String())
	var trMember TriggerResponse
	require.NoError(t, json.Unmarshal(trMemberRec.Body.Bytes(), &trMember))

	secretReads.Store(0)
	providerCalls.Store(0)
	fireMember := dispatchAndLoadFire("authorized-member", trMember.ID)
	assert.Equal(t, int32(1), providerCalls.Load(), "project-member author must reach System One provider")
	assert.GreaterOrEqual(t, secretReads.Load(), int32(1), "project-member author must read provider secret")
	assert.NotEqual(t, trigger.ErrFireRecordedAuthorityRefused, fireMember.Error)
	assert.Equal(t, "2/2", fireMember.MatchedThrough)

	pauseMemberRec := f.doTrigger(t, f.ownerAuth, trMember.ID+"/pause", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, pauseMemberRec.Code, pauseMemberRec.Body.String())

	// 1b. Positive control (DA-1/R3): trigger:create-only UAT (bounded ceiling, NO trigger:update).
	_, uatTok, err := f.srv.uatService.CreateTokenWithParams(rs4MintContext(f.owner.ID), CreateTokenParams{
		UserID:   f.owner.ID,
		Name:     "m1-create-only-uat",
		Boundary: TokenBoundary{Kind: BoundaryKindProject, ProjectID: f.projectID},
		Scopes:   []string{"trigger:create", "webhook_endpoint:read", "agent:message"},
	})
	require.NoError(t, err)
	uatCreateOnly := NewScopedUserIdentityWithBoundary(
		f.ownerAuth,
		TokenBoundary{Kind: BoundaryKindProject, ProjectID: f.projectID},
		uatTok.Scopes,
		uatTok.ID,
		uatTok.NormalizedCeiling(),
	)
	trUATRec := f.doTrigger(t, uatCreateOnly, "", http.MethodPost, CreateTriggerRequest{
		Name:   "m1-uat-create-only-trig",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Rules: []TriggerMatchRuleSpec{
				{Dialect: "cel", Expr: `event.type == "webhook.received"`},
				{Dialect: "system_one", Expr: soExpr},
			},
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "alert"},
	})
	require.Equal(t, http.StatusCreated, trUATRec.Code, trUATRec.Body.String())
	var trUAT TriggerResponse
	require.NoError(t, json.Unmarshal(trUATRec.Body.Bytes(), &trUAT))

	secretReads.Store(0)
	providerCalls.Store(0)
	fireUAT := dispatchAndLoadFire("authorized-uat-create-only", trUAT.ID)
	assert.Equal(t, int32(1), providerCalls.Load(), "trigger:create-only UAT author must reach System One provider")
	assert.GreaterOrEqual(t, secretReads.Load(), int32(1), "trigger:create-only UAT author must read provider secret")
	assert.NotEqual(t, trigger.ErrFireRecordedAuthorityRefused, fireUAT.Error)
	assert.Equal(t, "2/2", fireUAT.MatchedThrough)

	pauseUATRec := f.doTrigger(t, f.ownerAuth, trUAT.ID+"/pause", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, pauseUATRec.Code, pauseUATRec.Body.String())

	// 1c. Positive control: project-admin author.
	tr1Rec := f.doTrigger(t, f.adminAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "m1-admin-trig",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Rules: []TriggerMatchRuleSpec{
				{Dialect: "cel", Expr: `event.type == "webhook.received"`},
				{Dialect: "system_one", Expr: soExpr},
			},
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "alert"},
	})
	require.Equal(t, http.StatusCreated, tr1Rec.Code, tr1Rec.Body.String())
	var tr1 TriggerResponse
	require.NoError(t, json.Unmarshal(tr1Rec.Body.Bytes(), &tr1))

	secretReads.Store(0)
	providerCalls.Store(0)
	fireOK := dispatchAndLoadFire("authorized-admin", tr1.ID)
	assert.Equal(t, int32(1), providerCalls.Load(), "project-admin author must reach System One provider")
	assert.GreaterOrEqual(t, secretReads.Load(), int32(1), "project-admin author must read provider secret")
	assert.NotEqual(t, trigger.ErrFireRecordedAuthorityRefused, fireOK.Error)
	assert.Equal(t, "2/2", fireOK.MatchedThrough)

	// 2. De-roled author: downgrade f.admin from project-admin to project-viewer (lacks trigger.create).
	_, err = f.store.DeleteRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, f.admin.ID)
	require.NoError(t, err)
	viewerRD, err := f.store.GetRoleDefinitionByName(ctx, store.ProjectRoleViewer, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = f.store.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: viewerRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      f.admin.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.projectID,
		CreatedBy:        f.owner.ID,
		CreatedAt:        time.Now().UTC(),
	})
	require.NoError(t, err)

	secretReads.Store(0)
	providerCalls.Store(0)
	fireDeroled := dispatchAndLoadFire("deroled", tr1.ID)
	assert.Equal(t, int32(0), providerCalls.Load(), "de-roled author must cause zero provider calls")
	assert.Equal(t, int32(0), secretReads.Load(), "de-roled author must cause zero secret reads")
	assert.Equal(t, store.TriggerFireStatusRefused, fireDeroled.Status)
	assert.Equal(t, trigger.ErrFireRecordedAuthorityRefused, fireDeroled.Error)
	assert.Equal(t, "0/0", fireDeroled.MatchedThrough)

	// 3. Removed author: remove all project role bindings for f.admin.
	_, err = f.store.DeleteRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, f.admin.ID)
	require.NoError(t, err)

	secretReads.Store(0)
	providerCalls.Store(0)
	fireRemoved := dispatchAndLoadFire("removed", tr1.ID)
	assert.Equal(t, int32(0), providerCalls.Load(), "removed author must cause zero provider calls")
	assert.Equal(t, int32(0), secretReads.Load(), "removed author must cause zero secret reads")
	assert.Equal(t, store.TriggerFireStatusRefused, fireRemoved.Status)
	assert.Equal(t, trigger.ErrFireRecordedAuthorityRefused, fireRemoved.Error)
	assert.Equal(t, "0/0", fireRemoved.MatchedThrough)

	// Pause tr1 so only tr2 is evaluated for the deleted-author case.
	pauseRec := f.doTrigger(t, f.ownerAuth, tr1.ID+"/pause", http.MethodPost, nil)
	require.Equal(t, http.StatusOK, pauseRec.Code, pauseRec.Body.String())

	// 4. Deleted author: create a fresh project-admin user, author tr2, then delete the user.
	delUser := &store.User{
		ID:          tid("m1-del-user"),
		Email:       "m1-del-user@triggers.example.com",
		DisplayName: "M1 Deleted Author",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, f.store.CreateUser(ctx, delUser))
	adminRD, err := f.store.GetRoleDefinitionByName(ctx, store.ProjectRoleAdmin, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = f.store.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: adminRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      delUser.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.projectID,
		CreatedBy:        f.owner.ID,
		CreatedAt:        time.Now().UTC(),
	})
	require.NoError(t, err)
	delUserAuth := NewAuthenticatedUser(delUser.ID, delUser.Email, delUser.DisplayName, delUser.Role, "api")

	tr2Rec := f.doTrigger(t, delUserAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "m1-deleted-author-trig",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{
			Rules: []TriggerMatchRuleSpec{
				{Dialect: "system_one", Expr: soExpr},
			},
		},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "alert"},
	})
	require.Equal(t, http.StatusCreated, tr2Rec.Code, tr2Rec.Body.String())
	var tr2 TriggerResponse
	require.NoError(t, json.Unmarshal(tr2Rec.Body.Bytes(), &tr2))

	require.NoError(t, f.store.DeleteUser(ctx, delUser.ID))

	secretReads.Store(0)
	providerCalls.Store(0)
	fireDeleted := dispatchAndLoadFire("deleted", tr2.ID)
	assert.Equal(t, int32(0), providerCalls.Load(), "deleted author must cause zero provider calls")
	assert.Equal(t, int32(0), secretReads.Load(), "deleted author must cause zero secret reads")
	assert.Equal(t, store.TriggerFireStatusRefused, fireDeleted.Status)
	assert.Equal(t, trigger.ErrFireRecordedAuthorityRefused, fireDeleted.Error)
	assert.Equal(t, "0/0", fireDeleted.MatchedThrough)
}

// TestTriggerDialects_AdmittedMatchesSystemOneAuthoring verifies the DIAL
// contract (ptone/scion#9930): GET /triggers/dialects reports
// system_one.admitted == true iff a System One element compiles and succeeds
// authoring under the exact same experiment and D1 allowlist configuration.
func TestTriggerDialects_AdmittedMatchesSystemOneAuthoring(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "dial-parity-ep"})
	require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

	now := time.Now().UTC()
	require.NoError(t, f.store.CreateSystemOneInstance(ctx, &store.SystemOneInstance{
		ID: tid("dial-inst-en"), Name: "dial-enabled", Adapter: "typesafe", Model: "jev-v1",
		Endpoint: "https://judge.example.com", Auth: store.SystemOneInstanceAuth{Kind: "api_key"},
		Enabled: true, Revision: 1, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, f.store.CreateSystemOneInstance(ctx, &store.SystemOneInstance{
		ID: tid("dial-inst-dis"), Name: "dial-disabled", Adapter: "typesafe", Model: "jev-v1",
		Endpoint: "https://judge.example.com", Auth: store.SystemOneInstanceAuth{Kind: "api_key"},
		Enabled: false, Revision: 1, CreatedAt: now, UpdatedAt: now,
	}))

	getSystemOneCap := func() TriggerDialectCapability {
		t.Helper()
		rec := f.doTrigger(t, f.ownerAuth, "dialects", http.MethodGet, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		caps := assertClosedTriggerDialectShape(t, rec.Body.Bytes())
		for _, c := range caps {
			if c.Dialect == systemone.DialectName {
				return c
			}
		}
		t.Fatalf("system_one missing from /triggers/dialects response: %+v", caps)
		return TriggerDialectCapability{}
	}

	tryAuthor := func(name, instName string) *httptest.ResponseRecorder {
		soExpr := `{"inputs":["event.subject"],"spec":{"version":1,"binding":{"instance":"` + instName + `"},"questions":[{"id":"q1","type":"binary","instructions":"Urgent?"}],"output":{"question":"q1"}}}`
		return f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
			Name:   name,
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Match:  &TriggerMatchSpec{Rules: []TriggerMatchRuleSpec{{Dialect: "system_one", Expr: soExpr}}},
			Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
		})
	}

	// 1. Experiment OFF (even with enabled allowlisted instance) -> admitted=false (experiment_off) & authoring 400.
	_, _, err := f.store.SetProjectSystemOneInstances(ctx, f.projectID, []string{"dial-enabled"})
	require.NoError(t, err)
	enableSystemOneExperimentForTriggerTest(t, f.srv, false)
	capOff := getSystemOneCap()
	assert.False(t, capOff.Admitted)
	assert.Equal(t, TriggerDialectReasonExperimentOff, capOff.Reason)
	assert.Equal(t, http.StatusBadRequest, tryAuthor("dial-off", "dial-enabled").Code)

	// 2. Experiment ON + empty allowlist -> admitted=false (no_usable_instance) & authoring 400.
	enableSystemOneExperimentForTriggerTest(t, f.srv, true)
	_, _, err = f.store.SetProjectSystemOneInstances(ctx, f.projectID, nil)
	require.NoError(t, err)
	capEmpty := getSystemOneCap()
	assert.False(t, capEmpty.Admitted)
	assert.Equal(t, TriggerDialectReasonNoUsableInstance, capEmpty.Reason)
	assert.Equal(t, http.StatusBadRequest, tryAuthor("dial-empty", "dial-enabled").Code)

	// 3. Experiment ON + only disabled instance allowlisted -> admitted=false (no_usable_instance) & authoring 400.
	_, _, err = f.store.SetProjectSystemOneInstances(ctx, f.projectID, []string{"dial-disabled"})
	require.NoError(t, err)
	capDis := getSystemOneCap()
	assert.False(t, capDis.Admitted)
	assert.Equal(t, TriggerDialectReasonNoUsableInstance, capDis.Reason)
	assert.Equal(t, http.StatusBadRequest, tryAuthor("dial-dis", "dial-disabled").Code)

	// 4. Experiment ON + enabled instance allowlisted -> admitted=true (no reason) & authoring 201.
	_, _, err = f.store.SetProjectSystemOneInstances(ctx, f.projectID, []string{"dial-enabled"})
	require.NoError(t, err)
	capOK := getSystemOneCap()
	assert.True(t, capOK.Admitted)
	assert.Empty(t, capOK.Reason)
	recOK := tryAuthor("dial-ok", "dial-enabled")
	assert.Equal(t, http.StatusCreated, recOK.Code, recOK.Body.String())
}

// TestTriggerAuthoring_9916AndT2D1D2Composition verifies that T2's real
// system_one authoring (D1 allowlist, D2 agent exclusion) composes cleanly with
// #9916's unchanged-element skip, byte-identical agent prefix, and §11.6
// re-attribution authority rules without double or contradictory errors.
func TestTriggerAuthoring_9916AndT2D1D2Composition(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()
	enableSystemOneExperimentForTriggerTest(t, f.srv, true)

	now := time.Now().UTC()
	require.NoError(t, f.store.CreateSystemOneInstance(ctx, &store.SystemOneInstance{
		ID: tid("comp-inst"), Name: "comp-judge", Adapter: "typesafe", Model: "jev-v1",
		Endpoint: "https://judge.example.com", Auth: store.SystemOneInstanceAuth{Kind: "api_key"},
		Enabled: true, Revision: 1, CreatedAt: now, UpdatedAt: now,
	}))
	_, _, err := f.store.SetProjectSystemOneInstances(ctx, f.projectID, []string{"comp-judge"})
	require.NoError(t, err)

	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{Name: "comp-ep"})
	require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

	const (
		celA    = `event.type == "webhook.received"`
		celB    = `event.subject != ""`
		soExpr1 = `{"inputs":["event.subject"],"spec":{"version":1,"binding":{"instance":"comp-judge"},"questions":[{"id":"q1","type":"binary","instructions":"Urgent?"}],"output":{"question":"q1"}}}`
		soExpr2 = `{"inputs":["event.subject"],"spec":{"version":1,"binding":{"instance":"comp-judge"},"questions":[{"id":"q1","type":"binary","instructions":"Critical?"}],"output":{"question":"q1"}}}`
	)

	// Author a real mixed [celA, soExpr1, celB] trigger as owner.
	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "comp-mixed",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match: &TriggerMatchSpec{Rules: []TriggerMatchRuleSpec{
			{Dialect: "cel", Expr: celA},
			{Dialect: "system_one", Expr: soExpr1},
			{Dialect: "cel", Expr: celB},
		}},
		Action: TriggerActionSpec{Type: "message", AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))

	// 1. Agent D2 + #9916 prefix check composition (no double/contradictory errors):
	stored := []triggerrule.Rule{
		{Dialect: "cel", Expr: celA},
		{Dialect: "system_one", Expr: soExpr1},
		{Dialect: "cel", Expr: celB},
	}
	agentCtx := contextWithIdentity(ctx, f.agentAAuth)

	// 1a. Agent changes CEL before system_one -> single agent_system_one_prefix_changed error.
	recPrefix := httptest.NewRecorder()
	_, _, okPrefix := f.srv.writeAndValidateTriggerMatch(recPrefix, agentCtx, f.projectID, &TriggerMatchSpec{
		Types: []string{"webhook.received"},
		Rules: []TriggerMatchRuleSpec{
			{Dialect: "cel", Expr: "true"},
			{Dialect: "system_one", Expr: soExpr1},
			{Dialect: "cel", Expr: celB},
		},
	}, TriggerMatchValidationOpts{AllowStoredAdmissionSkip: true, StoredRules: stored})
	assert.False(t, okPrefix)
	require.Equal(t, http.StatusBadRequest, recPrefix.Code)
	ebPrefix := decodeTriggerRuleError(t, recPrefix)
	assert.Equal(t, triggerCategoryAgentSystemOnePrefixChanged, ebPrefix.Details["category"])
	assert.Equal(t, triggerReasonAgentNotAllowed, ebPrefix.Details["reason"])
	assert.Len(t, ebPrefix.Details["elements"], 1, "must not emit duplicate errors on prefix mutation")

	// 1b. Agent edits system_one element -> single agent_not_allowed error (not double-reported by prefix guard).
	recEditS1 := httptest.NewRecorder()
	_, _, okEditS1 := f.srv.writeAndValidateTriggerMatch(recEditS1, agentCtx, f.projectID, &TriggerMatchSpec{
		Types: []string{"webhook.received"},
		Rules: []TriggerMatchRuleSpec{
			{Dialect: "cel", Expr: celA},
			{Dialect: "system_one", Expr: soExpr2},
			{Dialect: "cel", Expr: celB},
		},
	}, TriggerMatchValidationOpts{AllowStoredAdmissionSkip: true, StoredRules: stored})
	assert.False(t, okEditS1)
	require.Equal(t, http.StatusBadRequest, recEditS1.Code)
	ebEditS1 := decodeTriggerRuleError(t, recEditS1)
	assert.Equal(t, triggerReasonAgentNotAllowed, ebEditS1.Details["category"])
	assert.Equal(t, triggerReasonAgentNotAllowed, ebEditS1.Details["reason"])
	assert.Len(t, ebEditS1.Details["elements"], 1, "must not emit duplicate errors when agent edits system_one")

	// 1c. Agent re-attribution of a System One trigger is refused at authoring (agent_not_allowed).
	recReattrAgent := httptest.NewRecorder()
	assert.False(t, f.srv.triggerSvc().AuthorizeTriggerSystemOneReattribution(recReattrAgent, agentCtx, f.projectID, stored))
	require.Equal(t, http.StatusBadRequest, recReattrAgent.Code)
	ebReattrAgent := decodeTriggerRuleError(t, recReattrAgent)
	assert.Equal(t, triggerReasonAgentNotAllowed, ebReattrAgent.Details["reason"])

	// 2. Re-attribution to a ceiling lacking trigger.create (trigger:update-only UAT) -> 400 system_one_authority.
	_, uatUpdTok, err := f.srv.uatService.CreateTokenWithParams(rs4MintContext(f.owner.ID), CreateTokenParams{
		UserID:   f.owner.ID,
		Name:     "comp-update-only-uat",
		Boundary: TokenBoundary{Kind: BoundaryKindProject, ProjectID: f.projectID},
		Scopes:   []string{"trigger:update", "trigger:read", "webhook_endpoint:read", "agent:message"},
	})
	require.NoError(t, err)
	uatUpdateOnly := NewScopedUserIdentityWithBoundary(
		f.ownerAuth,
		TokenBoundary{Kind: BoundaryKindProject, ProjectID: f.projectID},
		uatUpdTok.Scopes,
		uatUpdTok.ID,
		uatUpdTok.NormalizedCeiling(),
	)
	newRulesAfterS1 := []TriggerMatchRuleSpec{
		{Dialect: "cel", Expr: celA},
		{Dialect: "system_one", Expr: soExpr1},
		{Dialect: "cel", Expr: "true"},
	}
	patchUATRec := f.doTrigger(t, uatUpdateOnly, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Rules: &newRulesAfterS1},
	})
	require.Equal(t, http.StatusBadRequest, patchUATRec.Code, patchUATRec.Body.String())
	ebUAT := decodeTriggerRuleError(t, patchUATRec)
	assert.Equal(t, ErrCodeInvalidRule, ebUAT.Code)
	assert.Equal(t, triggerCategorySystemOneAuthority, ebUAT.Details["category"])

	// 3. D1 + #9916: removing instance from project allowlist still permits PATCH that keeps
	//    the stored system_one element byte-identical, while editing system_one is refused (binding).
	_, _, err = f.store.SetProjectSystemOneInstances(ctx, f.projectID, nil)
	require.NoError(t, err)
	keepS1Rec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Rules: &newRulesAfterS1},
	})
	assert.Equal(t, http.StatusOK, keepS1Rec.Code, keepS1Rec.Body.String())

	editS1AfterD1 := []TriggerMatchRuleSpec{
		{Dialect: "cel", Expr: celA},
		{Dialect: "system_one", Expr: soExpr2},
	}
	editS1D1Rec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Rules: &editS1AfterD1},
	})
	require.Equal(t, http.StatusBadRequest, editS1D1Rec.Code, editS1D1Rec.Body.String())
	assert.Equal(t, "binding", decodeTriggerRuleError(t, editS1D1Rec).Details["category"])
}
