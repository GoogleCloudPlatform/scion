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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/router"
	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/egress"
	systemoneruntime "github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type oracleCountingSecretBackend struct {
	secret.SecretBackend
	reads *atomic.Int32
}

func (c *oracleCountingSecretBackend) Get(ctx context.Context, name, scope, scopeID string) (*secret.SecretWithValue, error) {
	c.reads.Add(1)
	return c.SecretBackend.Get(ctx, name, scope, scopeID)
}

type ruleAuthorDirectOracleFixture struct {
	srv         *Server
	store       store.Store
	projectID   string
	owner       *store.User
	member      *store.User
	ownerAuth   UserIdentity
	memberAuth  UserIdentity
	targetAgent *store.Agent
	endpoint    WebhookEndpointCreatedResponse
	msgDisp     *recordingDispatcher

	providerCalls           *atomic.Int32
	secretReads             *atomic.Int32
	agentRoleBindingLookups *atomic.Int32
	authzHook               *hubstorefakes.HookStore
	onProviderReq           func()
}

func setRuleAuthorDirectOracleExperiments(t *testing.T, srv *Server, triggersOn, systemOneOn, ruleProposalsOn bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		switch e.Name {
		case experiments.Triggers:
			e.Default = triggersOn
		case experiments.SystemOne:
			e.Default = systemOneOn
		case experiments.RuleProposals:
			e.Default = ruleProposalsOn
		case experiments.ExecSchedules:
			e.Default = true
		case experiments.IdleSuspend:
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
}

func setupRuleAuthorDirectOracleFixture(t *testing.T) *ruleAuthorDirectOracleFixture {
	t.Helper()
	srv, s := testServer(t)
	srv.SetHubID("test-hub-rad-oracle")
	srv.SetSecretBackend(secret.NewLocalBackendWithCipher(s, srv.hubID, srv.cipher))
	srv.config.HubEndpoint = "https://hub-public.example.com"
	setRuleAuthorDirectOracleExperiments(t, srv, true, true, false)

	f := &ruleAuthorDirectOracleFixture{
		srv:                     srv,
		store:                   s,
		msgDisp:                 &recordingDispatcher{},
		providerCalls:           &atomic.Int32{},
		secretReads:             &atomic.Int32{},
		agentRoleBindingLookups: &atomic.Int32{},
	}
	srv.SetDispatcher(f.msgDisp)

	// Count agent role-binding / group lookups in authzService to pin that
	// rule.author_direct is never read when hub.rule_proposals is off or on
	// CEL-only fire paths (arch-pre-checkpoint constraint (a)/(b)).
	authzHook := &hubstorefakes.HookStore{Store: srv.authzService.Store(), Fault: &storeFaultSwitch{}}
	authzHook.Fault.Arm()
	authzHook.OnGetEffectiveGroupsForAgent = func(ctx context.Context, agentID string) ([]string, error) {
		f.agentRoleBindingLookups.Add(1)
		return s.GetEffectiveGroupsForAgent(ctx, agentID)
	}
	authzHook.OnListRoleBindingsForPrincipals = func(ctx context.Context, principals []store.PrincipalRef, scopeTypes, scopeIDs []string) ([]*store.RoleBinding, error) {
		for _, p := range principals {
			if p.Type == store.RoleBindingPrincipalAgent {
				f.agentRoleBindingLookups.Add(1)
				break
			}
		}
		return s.ListRoleBindingsForPrincipals(ctx, principals, scopeTypes, scopeIDs)
	}
	srv.setTestAuthzStore(authzHook)
	f.authzHook = authzHook

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.providerCalls.Add(1)
		if f.onProviderReq != nil {
			f.onProviderReq()
		}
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

	srv.setSystemOneRuntimeOptions(
		systemoneruntime.WithEgressOptionsForTesting(
			egress.WithLoopbackServerForTesting(tlsSrv.URL, tlsSrv.Client()),
		),
	)
	srv.SetSecretBackend(&oracleCountingSecretBackend{
		SecretBackend: srv.secretBackend,
		reads:         f.secretReads,
	})

	ctx := context.Background()
	now := time.Now().UTC()

	mkUser := func(tag string) (*store.User, UserIdentity) {
		u := &store.User{
			ID:          tid("rad-" + tag),
			Email:       tag + "@rad.example.com",
			DisplayName: "RAD " + tag,
			Role:        store.UserRoleMember,
			Status:      "active",
			Created:     now,
		}
		require.NoError(t, s.CreateUser(ctx, u))
		return u, NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, "session")
	}

	f.owner, f.ownerAuth = mkUser("owner")
	f.member, f.memberAuth = mkUser("member")

	proj := &store.Project{
		ID:      tid("rad-proj-1"),
		Name:    "RAD Oracle Project",
		Slug:    "rad-oracle-project",
		OwnerID: f.owner.ID,
	}
	require.NoError(t, s.CreateProject(ctx, proj))
	f.projectID = proj.ID

	bindUserRole := func(userID, roleName string) {
		rd, err := s.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
		require.NoError(t, err)
		_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      userID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          proj.ID,
			CreatedBy:        f.owner.ID,
			CreatedAt:        now,
		})
		require.NoError(t, err)
	}
	bindUserRole(f.owner.ID, store.ProjectRoleOwner)
	bindUserRole(f.member.ID, store.ProjectRoleMember)

	// Target agent for message delivery actions.
	f.targetAgent = &store.Agent{
		ID:        tid("rad-target-agent"),
		Slug:      "rad-target-agent",
		Name:      "RAD Target Agent",
		ProjectID: f.projectID,
		OwnerID:   f.owner.ID,
		Phase:     string(state.PhaseRunning),
	}
	require.NoError(t, s.CreateAgent(ctx, f.targetAgent))

	// Create two System One instances: one project-allowlisted (D1 pass) and one not allowlisted (D1 fail).
	superAdmin, err := s.GetUser(ctx, hubConfigTokenUser(t, s, "rad-s1-admin", store.SystemRoleSuperAdmin))
	require.NoError(t, err)
	for _, instName := range []string{"hub-judge-allowed", "hub-judge-disallowed"} {
		rec := doRequestAsUser(t, srv, superAdmin, http.MethodPost, "/api/v1/admin/system-one/instances", map[string]any{
			"name":    instName,
			"adapter": "typesafe",
			"model":   "jev-1.14.0",
			"auth":    map[string]any{"kind": "api_key", "apiKey": "sk-offline-rad-oracle-0001"},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		instRow, gErr := s.GetSystemOneInstanceByName(ctx, instName)
		require.NoError(t, gErr)
		instRow.Endpoint = tlsSrv.URL
		require.NoError(t, s.UpdateSystemOneInstance(ctx, instRow))
	}
	_, _, err = s.SetProjectSystemOneInstances(ctx, f.projectID, []string{"hub-judge-allowed"})
	require.NoError(t, err)

	// Create a webhook endpoint for trigger tests.
	epRec := f.doRequest(t, f.ownerAuth, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/webhook-endpoints", f.projectID),
		CreateWebhookEndpointRequest{Name: "rad-ep"})
	require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &f.endpoint))

	return f
}

func (f *ruleAuthorDirectOracleFixture) doRequest(t *testing.T, id Identity, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	ctx := contextWithIdentity(req.Context(), id)
	ctx = contextWithCredentialContext(ctx, credentialContextForIdentity(id))
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	f.srv.mux.ServeHTTP(rec, req)
	return rec
}

func (f *ruleAuthorDirectOracleFixture) createEndpointAs(t *testing.T, id Identity, name string) WebhookEndpointCreatedResponse {
	t.Helper()
	epRec := f.doRequest(t, id, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/webhook-endpoints", f.projectID),
		CreateWebhookEndpointRequest{Name: name})
	require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))
	return ep
}

func (f *ruleAuthorDirectOracleFixture) doTrigger(t *testing.T, id Identity, subPath, method string, body any) *httptest.ResponseRecorder {
	t.Helper()
	p := fmt.Sprintf("/api/v1/projects/%s/triggers", f.projectID)
	if subPath != "" {
		p += "/" + subPath
	}
	return f.doRequest(t, id, method, p, body)
}

func (f *ruleAuthorDirectOracleFixture) newAuthoringAgent(t *testing.T, tag string, perms []string) (*store.Agent, AgentIdentity, string) {
	t.Helper()
	ctx := context.Background()
	ag := &store.Agent{
		ID:        tid("rad-ag-" + tag),
		Slug:      "rad-ag-" + tag,
		Name:      "RAD Agent " + tag,
		ProjectID: f.projectID,
		OwnerID:   f.owner.ID,
		Phase:     string(state.PhaseRunning),
		AppliedConfig: &store.AgentAppliedConfig{
			AgentRole: string(AgentRoleFull),
		},
	}
	require.NoError(t, f.store.CreateAgent(ctx, ag))
	seedRecordedDelegationEdge(t, f.store,
		store.DelegationPrincipalUser, f.owner.ID,
		store.DelegationPrincipalAgent, ag.ID,
		store.RoleScopeProject, f.projectID, string(AgentRoleFull))

	var bindingID string
	if len(perms) > 0 {
		rd := createTestRoleDefinition(t, f.store, "rad-role-"+tag+"-"+uuid.NewString()[:8], store.RoleScopeProject, perms)
		b, err := f.store.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: rd.ID,
			PrincipalType:    store.RoleBindingPrincipalAgent,
			PrincipalID:      ag.ID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          f.projectID,
			CreatedBy:        f.owner.ID,
			CreatedAt:        time.Now().UTC(),
		})
		require.NoError(t, err)
		bindingID = b.ID
	}

	ident := &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: ag.ID},
		ProjectID: f.projectID,
		Scopes:    ScopesForRole(AgentRoleFull),
	}}
	return ag, ident, bindingID
}

func (f *ruleAuthorDirectOracleFixture) insertTrigger(t *testing.T, name string, attr store.InitiatorAttribution, ceiling store.EffectCeiling, matchRules []store.TriggerMatchRule, targetAgentID string) *store.Trigger {
	t.Helper()
	ctx := context.Background()
	msgPayload, err := json.Marshal(map[string]any{
		"agentId": targetAgentID,
		"message": "oracle fire",
	})
	require.NoError(t, err)
	tr := &store.Trigger{
		ID:                   uuid.NewString(),
		ProjectID:            f.projectID,
		Name:                 name,
		Status:               store.TriggerStatusActive,
		SourceKind:           store.TriggerSourceKindWebhook,
		SourceID:             f.endpoint.ID,
		MatchTypes:           []string{"webhook.received"},
		MatchRules:           matchRules,
		Actions:              []store.TriggerAction{{Type: store.TriggerActionMessage, Payload: string(msgPayload)}},
		SubjectMode:          store.TriggerSubjectModeNew,
		InitiatorAttribution: attr,
		AuthorityCeiling:     ceiling,
		CreatedAt:            time.Now().UTC(),
		UpdatedAt:            time.Now().UTC(),
	}
	require.NoError(t, f.store.CreateTrigger(ctx, tr))
	return tr
}

func (f *ruleAuthorDirectOracleFixture) dispatchAndLoadFire(t *testing.T, disp *trigger.Dispatcher, evTag, triggerID string) *store.TriggerFire {
	t.Helper()
	ctx := context.Background()
	ev := &store.TriggerEvent{
		ID:         tid("rad-ev-" + evTag),
		ProjectID:  f.projectID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   f.endpoint.ID,
		Type:       "webhook.received",
		Subject:    "production outage on auth",
		DedupKey:   "rad-dedup-" + evTag,
		ReceivedAt: time.Now().UTC(),
	}
	require.NoError(t, f.store.CreateTriggerEvent(ctx, ev))
	payload, err := json.Marshal(trigger.EventQueuePayload{
		Version: trigger.EventQueuePayloadVersion,
		EventID: ev.ID,
	})
	require.NoError(t, err)
	res := disp.HandleItem(ctx, durablequeue.Item{
		Kind:     trigger.EventQueueKind,
		DedupKey: ev.ID,
		Payload:  payload,
	}, nil)
	require.True(t, res.Done, "event %s HandleItem should finish: err=%v retryAt=%v", evTag, res.Err, res.RetryAt)

	fires, err := f.store.ListTriggerFires(ctx, store.TriggerFireFilter{
		ProjectID: f.projectID,
		TriggerID: triggerID,
	}, store.ListOptions{Limit: 20})
	require.NoError(t, err)
	for i := range fires.Items {
		if fires.Items[i].EventID == ev.ID {
			return &fires.Items[i]
		}
	}
	t.Fatalf("no fire recorded for event %s trigger %s", ev.ID, triggerID)
	return nil
}

const oracleSystemOneAllowedExpr = `{"inputs":["event.subject"],"spec":{"version":1,"binding":{"instance":"hub-judge-allowed"},"questions":[{"id":"q1","type":"binary","instructions":"Is this urgent?"}],"output":{"question":"q1"}}}`
const oracleSystemOneDisallowedExpr = `{"inputs":["event.subject"],"spec":{"version":1,"binding":{"instance":"hub-judge-disallowed"},"questions":[{"id":"q1","type":"binary","instructions":"Is this urgent?"}],"output":{"question":"q1"}}}`

// TestRuleAuthorDirect_Oracle_FireTimeAuthorityMatrix is oracle (i) for
// ptone/scion#10466:
// {user, agent holder, agent with only trigger.create, agent with only
// rule.author_direct, delegated agent credential} x {CEL-only, System One}
// x {flag on, flag off} => allowed or refused, with zero provider/credential
// I/O on every refusal.
func TestRuleAuthorDirect_Oracle_FireTimeAuthorityMatrix(t *testing.T) {
	f := setupRuleAuthorDirectOracleFixture(t)
	ctx := context.Background()

	agHolder, agHolderIdent, _ := f.newAuthoringAgent(t, "holder", []string{"trigger.create", "rule.author_direct"})
	agOnlyCreate, agOnlyCreateIdent, _ := f.newAuthoringAgent(t, "only-create", []string{"trigger.create"})
	agOnlyDirect, agOnlyDirectIdent, _ := f.newAuthoringAgent(t, "only-direct", []string{"rule.author_direct"})

	agentCeiling := func(ident AgentIdentity) store.EffectCeiling {
		c, _, err := f.srv.authzService.SourceEffectCeiling(ctx, ident)
		require.NoError(t, err)
		return c
	}

	type principalCase struct {
		name           string
		attr           store.InitiatorAttribution
		ceiling        store.EffectCeiling
		allowCELFlagOn bool
		allowCELOff    bool
		allowS1FlagOn  bool
		allowS1Off     bool
	}

	principals := []principalCase{
		{
			name: "user",
			attr: store.InitiatorAttribution{
				AttributionVersion:      1,
				AuthorizationRevision:   1,
				InitiatorPrincipalKind:  store.DelegationPrincipalUser,
				InitiatorPrincipalID:    f.owner.ID,
				InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			},
			ceiling:        store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
			allowCELFlagOn: true,
			allowCELOff:    true,
			allowS1FlagOn:  true,
			allowS1Off:     true,
		},
		{
			name: "agent_holder",
			attr: store.InitiatorAttribution{
				AttributionVersion:      1,
				AuthorizationRevision:   1,
				InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
				InitiatorPrincipalID:    agHolder.ID,
				InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
			},
			ceiling:        agentCeiling(agHolderIdent),
			allowCELFlagOn: true,
			allowCELOff:    true,
			allowS1FlagOn:  true,
			allowS1Off:     false,
		},
		{
			name: "agent_only_trigger_create",
			attr: store.InitiatorAttribution{
				AttributionVersion:      1,
				AuthorizationRevision:   1,
				InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
				InitiatorPrincipalID:    agOnlyCreate.ID,
				InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
			},
			ceiling:        agentCeiling(agOnlyCreateIdent),
			allowCELFlagOn: true,
			allowCELOff:    true,
			allowS1FlagOn:  false,
			allowS1Off:     false,
		},
		{
			name: "agent_only_author_direct",
			attr: store.InitiatorAttribution{
				AttributionVersion:      1,
				AuthorizationRevision:   1,
				InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
				InitiatorPrincipalID:    agOnlyDirect.ID,
				InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
			},
			ceiling:        agentCeiling(agOnlyDirectIdent),
			allowCELFlagOn: true,
			allowCELOff:    true,
			allowS1FlagOn:  false,
			allowS1Off:     false,
		},
		{
			name: "delegated_agent_credential",
			attr: store.InitiatorAttribution{
				AttributionVersion:      1,
				AuthorizationRevision:   1,
				InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
				InitiatorPrincipalID:    agHolder.ID, // even when agent holds both perms
				InitiatorCredentialKind: "agent_delegated",
			},
			ceiling:        agentCeiling(agHolderIdent),
			allowCELFlagOn: false,
			allowCELOff:    false,
			allowS1FlagOn:  false,
			allowS1Off:     false,
		},
	}

	disp, err := f.srv.newTriggerDispatcher(nil)
	require.NoError(t, err)

	celRules := []store.TriggerMatchRule{{Dialect: "cel", Expr: `event.type == "webhook.received"`}}
	s1Rules := []store.TriggerMatchRule{
		{Dialect: "cel", Expr: `event.type == "webhook.received"`},
		{Dialect: "system_one", Expr: oracleSystemOneAllowedExpr},
	}

	cellIdx := 0
	for _, flagOn := range []bool{true, false} {
		flagTag := "flag_off"
		if flagOn {
			flagTag = "flag_on"
		}
		for _, isS1 := range []bool{false, true} {
			ruleTag := "cel_only"
			rules := celRules
			if isS1 {
				ruleTag = "system_one"
				rules = s1Rules
			}
			for _, pc := range principals {
				cellIdx++
				caseName := fmt.Sprintf("%s/%s/%s", pc.name, ruleTag, flagTag)
				t.Run(caseName, func(t *testing.T) {
					setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, flagOn)
					tr := f.insertTrigger(t, fmt.Sprintf("oracle-m-%d", cellIdx), pc.attr, pc.ceiling, rules, f.targetAgent.ID)
					t.Cleanup(func() {
						_, _ = f.store.UpdateTriggerStatus(ctx, tr.ID, store.TriggerStatusPaused, store.TriggerStatusReasonNone, 0)
					})

					wantAllow := pc.allowCELOff
					if !isS1 && flagOn {
						wantAllow = pc.allowCELFlagOn
					} else if isS1 && flagOn {
						wantAllow = pc.allowS1FlagOn
					} else if isS1 && !flagOn {
						wantAllow = pc.allowS1Off
					}

					f.providerCalls.Store(0)
					f.secretReads.Store(0)
					f.agentRoleBindingLookups.Store(0)
					fire := f.dispatchAndLoadFire(t, disp, fmt.Sprintf("m-%d", cellIdx), tr.ID)

					if !flagOn || !isS1 {
						assert.Equal(t, int32(0), f.agentRoleBindingLookups.Load(),
							"%s must make ZERO agent role-binding/rule.author_direct lookups (flagOn=%v isS1=%v)", caseName, flagOn, isS1)
					}

					if wantAllow {
						assert.Equal(t, store.TriggerFireStatusFired, fire.Status,
							"expected fired for %s (error=%q)", caseName, fire.Error)
						if isS1 {
							assert.Equal(t, int32(1), f.providerCalls.Load(), "allowed System One fire must call provider")
							assert.GreaterOrEqual(t, f.secretReads.Load(), int32(1), "allowed System One fire must read provider secret")
						} else {
							assert.Equal(t, int32(0), f.providerCalls.Load())
							assert.Equal(t, int32(0), f.secretReads.Load())
						}
					} else {
						assert.Equal(t, store.TriggerFireStatusRefused, fire.Status,
							"expected refused for %s (error=%q)", caseName, fire.Error)
						assert.Equal(t, int32(0), f.providerCalls.Load(),
							"refused fire %s must make ZERO provider calls", caseName)
						assert.Equal(t, int32(0), f.secretReads.Load(),
							"refused fire %s must make ZERO credential/secret reads", caseName)
					}
				})
			}
		}
	}
}

// TestRuleAuthorDirect_Oracle_RevocationBetweenPreEvalAndActionTime is oracle
// (ii) for ptone/scion#10466: revoking either rule.author_direct or
// trigger.create between pre-evaluation (a) and action time (b) refuses the
// fire at action time with a content-free reason and delivers no message.
func TestRuleAuthorDirect_Oracle_RevocationBetweenPreEvalAndActionTime(t *testing.T) {
	for _, revokePerm := range []string{"rule.author_direct", "trigger.create"} {
		t.Run("revoke_"+revokePerm, func(t *testing.T) {
			f := setupRuleAuthorDirectOracleFixture(t)
			ctx := context.Background()
			setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)

			ag, agIdent, _ := f.newAuthoringAgent(t, "rev-"+revokePerm, nil)

			// Grant trigger.create and rule.author_direct via two separate bindings
			// so we can revoke one while keeping the other intact.
			rdCreate := createTestRoleDefinition(t, f.store, "rad-rev-create-"+uuid.NewString()[:8], store.RoleScopeProject, []string{"trigger.create"})
			bCreate, err := f.store.CreateRoleBinding(ctx, &store.RoleBinding{
				RoleDefinitionID: rdCreate.ID,
				PrincipalType:    store.RoleBindingPrincipalAgent,
				PrincipalID:      ag.ID,
				ScopeType:        store.RoleScopeProject,
				ScopeID:          f.projectID,
				CreatedBy:        f.owner.ID,
				CreatedAt:        time.Now().UTC(),
			})
			require.NoError(t, err)

			rdDirect := createTestRoleDefinition(t, f.store, "rad-rev-direct-"+uuid.NewString()[:8], store.RoleScopeProject, []string{"rule.author_direct"})
			bDirect, err := f.store.CreateRoleBinding(ctx, &store.RoleBinding{
				RoleDefinitionID: rdDirect.ID,
				PrincipalType:    store.RoleBindingPrincipalAgent,
				PrincipalID:      ag.ID,
				ScopeType:        store.RoleScopeProject,
				ScopeID:          f.projectID,
				CreatedBy:        f.owner.ID,
				CreatedAt:        time.Now().UTC(),
			})
			require.NoError(t, err)

			ceiling, _, err := f.srv.authzService.SourceEffectCeiling(ctx, agIdent)
			require.NoError(t, err)

			tr := f.insertTrigger(t, "oracle-rev-"+revokePerm, store.InitiatorAttribution{
				AttributionVersion:      1,
				AuthorizationRevision:   1,
				InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
				InitiatorPrincipalID:    ag.ID,
				InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
			}, ceiling, []store.TriggerMatchRule{
				{Dialect: "cel", Expr: `event.type == "webhook.received"`},
				{Dialect: "system_one", Expr: oracleSystemOneAllowedExpr},
			}, f.targetAgent.ID)

			// Revoke the chosen binding during provider evaluation (after pre-eval
			// check (a) passed and before action-time check (b) runs).
			revokeBindingID := bDirect.ID
			if revokePerm == "trigger.create" {
				revokeBindingID = bCreate.ID
			}
			f.onProviderReq = func() {
				require.NoError(t, f.store.DeleteRoleBinding(ctx, revokeBindingID))
			}

			disp, err := f.srv.newTriggerDispatcher(nil)
			require.NoError(t, err)

			f.providerCalls.Store(0)
			fire := f.dispatchAndLoadFire(t, disp, "rev-"+revokePerm, tr.ID)

			assert.Equal(t, int32(1), f.providerCalls.Load(), "pre-eval check (a) must pass before revocation")
			assert.Equal(t, store.TriggerFireStatusRefused, fire.Status,
				"action-time re-check (b) must refuse after %s revocation (got status=%q err=%q)", revokePerm, fire.Status, fire.Error)
			assert.Equal(t, trigger.ErrFireRecordedAuthorityRefused, fire.Error,
				"action-time refusal reason must be content-free")
			assert.NotContains(t, fire.Error, "rule.author_direct")
			assert.NotContains(t, fire.Error, revokeBindingID)
			assert.NotContains(t, fire.Error, "production outage")
		})
	}
}

// TestRuleAuthorDirect_Oracle_AuthoringDirectVsProposalAndKeepDirect is oracle
// (iii) for ptone/scion#10466: authoring-side direct vs proposal behaviour for
// holders and non-holders with hub.rule_proposals ON, preserving keep_direct
// and D1/system_one_authority invariants.
func TestRuleAuthorDirect_Oracle_AuthoringDirectVsProposalAndKeepDirect(t *testing.T) {
	f := setupRuleAuthorDirectOracleFixture(t)
	setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)

	agHolder, agHolderIdent, _ := f.newAuthoringAgent(t, "auth-holder", []string{"trigger.create", "trigger.update", "rule.author_direct"})
	_, agNoCreatePatchIdent, _ := f.newAuthoringAgent(t, "auth-update-only", []string{"trigger.update", "rule.author_direct"})
	agNonHolder, agNonHolderIdent, _ := f.newAuthoringAgent(t, "auth-nonholder", nil)
	_, agDirectOnlyIdent, _ := f.newAuthoringAgent(t, "auth-direct-only", []string{"rule.author_direct"})

	epHolder := f.createEndpointAs(t, agHolderIdent, "ep-holder")
	epNonHolder := f.createEndpointAs(t, agNonHolderIdent, "ep-nonholder")
	epDirectOnly := f.createEndpointAs(t, agDirectOnlyIdent, "ep-direct-only")

	// 1. Holder creates CEL-only non-self trigger -> 201 Created (direct), agent is recorded principal.
	recCEL := f.doTrigger(t, agHolderIdent, "", http.MethodPost, CreateTriggerRequest{
		Name:   "holder-cel-direct",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epHolder.ID},
		Match:  &TriggerMatchSpec{Rules: []TriggerMatchRuleSpec{{Dialect: "cel", Expr: `event.type == "webhook.received"`}}},
		Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, recCEL.Code, "holder CEL create must be direct 201: %s", recCEL.Body.String())
	var createdCEL TriggerResponse
	require.NoError(t, json.Unmarshal(recCEL.Body.Bytes(), &createdCEL))
	storedCEL, err := f.store.GetTrigger(context.Background(), createdCEL.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DelegationPrincipalAgent, storedCEL.InitiatorPrincipalKind)
	assert.Equal(t, agHolder.ID, storedCEL.InitiatorPrincipalID)

	// 2. Holder creates System One trigger (D1 allowlisted) -> 201 Created (direct), agent is recorded principal.
	recS1 := f.doTrigger(t, agHolderIdent, "", http.MethodPost, CreateTriggerRequest{
		Name:   "holder-s1-direct",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epHolder.ID},
		Match: &TriggerMatchSpec{Rules: []TriggerMatchRuleSpec{
			{Dialect: "cel", Expr: `event.type == "webhook.received"`},
			{Dialect: "system_one", Expr: oracleSystemOneAllowedExpr},
		}},
		Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: "urgent"},
	})
	require.Equal(t, http.StatusCreated, recS1.Code, "holder System One create must be direct 201: %s", recS1.Body.String())
	var createdS1 TriggerResponse
	require.NoError(t, json.Unmarshal(recS1.Body.Bytes(), &createdS1))
	storedS1, err := f.store.GetTrigger(context.Background(), createdS1.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DelegationPrincipalAgent, storedS1.InitiatorPrincipalKind)
	assert.Equal(t, agHolder.ID, storedS1.InitiatorPrincipalID)

	// 3. Holder creates System One trigger referencing disallowed instance -> 400 invalid_rule (D1 still applies).
	recD1 := f.doTrigger(t, agHolderIdent, "", http.MethodPost, CreateTriggerRequest{
		Name:   "holder-s1-d1-refused",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epHolder.ID},
		Match: &TriggerMatchSpec{Rules: []TriggerMatchRuleSpec{
			{Dialect: "system_one", Expr: oracleSystemOneDisallowedExpr},
		}},
		Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: "urgent"},
	})
	assert.Equal(t, http.StatusBadRequest, recD1.Code, "D1 must still refuse disallowed instance for holder: %s", recD1.Body.String())

	// 4. Q3 pin: Holder PATCHes its own System One trigger, CHANGING the S1 element
	// (still allowlisted D1) -> 200 OK, re-attributed to agent, D1 re-admitted.
	newDesc := "updated by holder"
	changedS1Expr := `{"inputs":["event.subject"],"spec":{"version":1,"binding":{"instance":"hub-judge-allowed"},"questions":[{"id":"q1","type":"binary","instructions":"Is this critical priority?"}],"output":{"question":"q1"}}}`
	patchRules := []TriggerMatchRuleSpec{
		{Dialect: "cel", Expr: `event.type == "webhook.received"`},
		{Dialect: "system_one", Expr: changedS1Expr},
		{Dialect: "cel", Expr: `event.subject != ""`},
	}
	recPatch := f.doTrigger(t, agHolderIdent, createdS1.ID, http.MethodPatch, UpdateTriggerRequest{
		Description: &newDesc,
		Match:       &TriggerMatchPatchSpec{Rules: &patchRules},
	})
	require.Equal(t, http.StatusOK, recPatch.Code, "holder PATCH changing S1 element must succeed directly: %s", recPatch.Body.String())
	patchedStored, err := f.store.GetTrigger(context.Background(), createdS1.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DelegationPrincipalAgent, patchedStored.InitiatorPrincipalKind)
	assert.Equal(t, agHolder.ID, patchedStored.InitiatorPrincipalID)
	assert.Equal(t, 2, patchedStored.AuthorizationRevision)

	// 4b. Q3 pin: Holder PATCH changing S1 element to a disallowed instance -> 400 (full D1 re-admission).
	disallowedPatchRules := []TriggerMatchRuleSpec{
		{Dialect: "system_one", Expr: oracleSystemOneDisallowedExpr},
	}
	recPatchD1 := f.doTrigger(t, agHolderIdent, createdS1.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Rules: &disallowedPatchRules},
	})
	assert.Equal(t, http.StatusBadRequest, recPatchD1.Code, "holder PATCH to disallowed S1 instance must fail D1: %s", recPatchD1.Body.String())

	// 5. Agent with rule.author_direct + trigger.update (NO trigger.create) re-attributing S1 trigger -> 400 system_one_authority.
	// Insert an S1 trigger held by agNoCreatePatch on its own endpoint so ActionRead + source check succeed.
	epUpdateOnly := f.createEndpointAs(t, agNoCreatePatchIdent, "ep-update-only")
	noCreateCeiling, _, err := f.srv.authzService.SourceEffectCeiling(context.Background(), agNoCreatePatchIdent)
	require.NoError(t, err)
	s1ForUpdateOnly := f.insertTrigger(t, "s1-for-update-only", store.InitiatorAttribution{
		AttributionVersion:      1,
		AuthorizationRevision:   1,
		InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
		InitiatorPrincipalID:    agNoCreatePatchIdent.ID(),
		InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
	}, noCreateCeiling, []store.TriggerMatchRule{
		{Dialect: "system_one", Expr: oracleSystemOneAllowedExpr},
	}, f.targetAgent.ID)
	s1ForUpdateOnly.SourceID = epUpdateOnly.ID
	require.NoError(t, f.store.UpdateTrigger(context.Background(), s1ForUpdateOnly, store.TriggerFieldMask{SourceID: true}, s1ForUpdateOnly.Revision, nil))
	noCreatePatchRules := []TriggerMatchRuleSpec{
		{Dialect: "system_one", Expr: oracleSystemOneAllowedExpr},
		{Dialect: "cel", Expr: `event.subject != ""`},
	}
	recNoCreatePatch := f.doTrigger(t, agNoCreatePatchIdent, s1ForUpdateOnly.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Rules: &noCreatePatchRules},
	})
	assert.Equal(t, http.StatusBadRequest, recNoCreatePatch.Code,
		"re-attribution of S1 trigger without trigger.create must fail 400 system_one_authority: %s", recNoCreatePatch.Body.String())
	assert.Contains(t, recNoCreatePatch.Body.String(), "system_one_authority")

	// 5b. O5 pin: update-only holder whose PATCH CHANGES the S1 element itself
	// (no trigger.create) must also get 400 system_one_authority, NOT agent_not_allowed.
	changedS1ForUpdateOnly := `{"inputs":["event.subject"],"spec":{"version":1,"binding":{"instance":"hub-judge-allowed"},"questions":[{"id":"q1","type":"binary","instructions":"Changed by update-only holder?"}],"output":{"question":"q1"}}}`
	noCreateS1ChangeRules := []TriggerMatchRuleSpec{
		{Dialect: "system_one", Expr: changedS1ForUpdateOnly},
	}
	recNoCreateS1Change := f.doTrigger(t, agNoCreatePatchIdent, s1ForUpdateOnly.ID, http.MethodPatch, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Rules: &noCreateS1ChangeRules},
	})
	assert.Equal(t, http.StatusBadRequest, recNoCreateS1Change.Code,
		"update-only holder changing S1 element must fail 400 system_one_authority: %s", recNoCreateS1Change.Body.String())
	assert.Contains(t, recNoCreateS1Change.Body.String(), "system_one_authority")
	assert.NotContains(t, recNoCreateS1Change.Body.String(), "agent_not_allowed")

	// 6. Non-holder creates CEL non-self trigger -> 202 Accepted (proposal, part-2 unchanged).
	recNonHolderCEL := f.doTrigger(t, agNonHolderIdent, "", http.MethodPost, CreateTriggerRequest{
		Name:   "nonholder-cel-proposal",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epNonHolder.ID},
		Match:  &TriggerMatchSpec{Rules: []TriggerMatchRuleSpec{{Dialect: "cel", Expr: `event.type == "webhook.received"`}}},
		Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: "hi"},
	})
	assert.Equal(t, http.StatusAccepted, recNonHolderCEL.Code, "non-holder CEL create must remain 202 proposal: %s", recNonHolderCEL.Body.String())

	// 7. Agent with ONLY rule.author_direct (missing trigger.create) -> 202 Accepted (proposal, not direct).
	recDirectOnly := f.doTrigger(t, agDirectOnlyIdent, "", http.MethodPost, CreateTriggerRequest{
		Name:   "direct-only-proposal",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epDirectOnly.ID},
		Match:  &TriggerMatchSpec{Rules: []TriggerMatchRuleSpec{{Dialect: "cel", Expr: `event.type == "webhook.received"`}}},
		Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: "hi"},
	})
	assert.Equal(t, http.StatusAccepted, recDirectOnly.Code, "rule.author_direct without trigger.create must remain 202 proposal: %s", recDirectOnly.Body.String())

	// 8. Non-holder creates CEL message-to-self trigger -> 201 Created (keep_direct unchanged).
	recKeepDirect := f.doTrigger(t, agNonHolderIdent, "", http.MethodPost, CreateTriggerRequest{
		Name:   "nonholder-keep-direct",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epNonHolder.ID},
		Match:  &TriggerMatchSpec{Rules: []TriggerMatchRuleSpec{{Dialect: "cel", Expr: `event.type == "webhook.received"`}}},
		Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: agNonHolder.ID, Message: "self ping"},
	})
	assert.Equal(t, http.StatusCreated, recKeepDirect.Code, "keep_direct self-message must remain 201: %s", recKeepDirect.Body.String())
}

// TestRuleAuthorDirect_Oracle_FlagOffZeroBehaviour is oracle (iv) for
// ptone/scion#10466: with hub.rule_proposals OFF, even an agent holding both
// trigger.create and rule.author_direct sees exact pre-part-3 behaviour.
func TestRuleAuthorDirect_Oracle_FlagOffZeroBehaviour(t *testing.T) {
	f := setupRuleAuthorDirectOracleFixture(t)
	ctx := context.Background()
	setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, false)

	agHolder, agHolderIdent, _ := f.newAuthoringAgent(t, "flagoff-holder", []string{"trigger.create", "trigger.update", "rule.author_direct"})
	epHolder := f.createEndpointAs(t, agHolderIdent, "ep-flagoff-holder")

	// 1. CEL create succeeds directly (today's flag-off behaviour), with ZERO
	// rule.author_direct / agent role-binding lookups.
	f.agentRoleBindingLookups.Store(0)
	recCEL := f.doTrigger(t, agHolderIdent, "", http.MethodPost, CreateTriggerRequest{
		Name:   "flagoff-cel",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epHolder.ID},
		Match:  &TriggerMatchSpec{Rules: []TriggerMatchRuleSpec{{Dialect: "cel", Expr: `event.type == "webhook.received"`}}},
		Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: "hi"},
	})
	require.Equal(t, http.StatusCreated, recCEL.Code, recCEL.Body.String())
	assert.Equal(t, int32(0), f.agentRoleBindingLookups.Load(), "flag-off CEL create must make ZERO agent role-binding lookups")
	var createdCEL TriggerResponse
	require.NoError(t, json.Unmarshal(recCEL.Body.Bytes(), &createdCEL))

	// 2. System One create is refused 400 agent_not_allowed (D2 NOT relaxed while flag off).
	f.agentRoleBindingLookups.Store(0)
	recS1 := f.doTrigger(t, agHolderIdent, "", http.MethodPost, CreateTriggerRequest{
		Name:   "flagoff-s1",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epHolder.ID},
		Match:  &TriggerMatchSpec{Rules: []TriggerMatchRuleSpec{{Dialect: "system_one", Expr: oracleSystemOneAllowedExpr}}},
		Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: "urgent"},
	})
	assert.Equal(t, http.StatusBadRequest, recS1.Code, recS1.Body.String())
	assert.Contains(t, recS1.Body.String(), "agent_not_allowed")
	assert.Equal(t, int32(0), f.agentRoleBindingLookups.Load(), "flag-off System One create must make ZERO agent role-binding lookups")

	// 3. Agent PATCH is refused 403 Forbidden (today's agentTriggerEditAllowed == false).
	f.agentRoleBindingLookups.Store(0)
	newDesc := "flag-off patch"
	recPatch := f.doTrigger(t, agHolderIdent, createdCEL.ID, http.MethodPatch, UpdateTriggerRequest{
		Description: &newDesc,
	})
	assert.Equal(t, http.StatusForbidden, recPatch.Code, recPatch.Body.String())
	assert.Equal(t, int32(0), f.agentRoleBindingLookups.Load(), "flag-off agent PATCH must make ZERO agent role-binding lookups")

	// 4. Fire time on a System One trigger attributed to agent holder is refused with 0 I/O
	// and ZERO rule.author_direct / agent role-binding lookups.
	ceiling, _, err := f.srv.authzService.SourceEffectCeiling(ctx, agHolderIdent)
	require.NoError(t, err)
	trS1 := f.insertTrigger(t, "flagoff-s1-fire", store.InitiatorAttribution{
		AttributionVersion:      1,
		AuthorizationRevision:   1,
		InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
		InitiatorPrincipalID:    agHolder.ID,
		InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
	}, ceiling, []store.TriggerMatchRule{
		{Dialect: "cel", Expr: `event.type == "webhook.received"`},
		{Dialect: "system_one", Expr: oracleSystemOneAllowedExpr},
	}, f.targetAgent.ID)

	disp, err := f.srv.newTriggerDispatcher(nil)
	require.NoError(t, err)

	f.providerCalls.Store(0)
	f.secretReads.Store(0)
	f.agentRoleBindingLookups.Store(0)
	fire := f.dispatchAndLoadFire(t, disp, "flagoff-s1", trS1.ID)
	assert.Equal(t, store.TriggerFireStatusRefused, fire.Status)
	assert.Equal(t, int32(0), f.providerCalls.Load())
	assert.Equal(t, int32(0), f.secretReads.Load())
	assert.Equal(t, int32(0), f.agentRoleBindingLookups.Load(), "flag-off System One fire must make ZERO agent role-binding lookups")
}

// TestRuleAuthorDirect_Oracle_LateRevocationInsideActionFire covers arch GO Q2:
// revocation AFTER the dispatcher-level early check (and after action.Authorize),
// right before the first irreversible effect inside Core.Fire, MUST fail closed
// with TriggerFireStatusRefused / ErrFireRecordedAuthorityRefused and zero side
// effects. Moving the binding check back to the dispatcher only kills this test.
func TestRuleAuthorDirect_Oracle_LateRevocationInsideActionFire(t *testing.T) {
	f := setupRuleAuthorDirectOracleFixture(t)
	ctx := context.Background()
	setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)

	ag, agIdent, bindingID := f.newAuthoringAgent(t, "late-rev", []string{"trigger.create", "rule.author_direct"})
	ceiling, _, err := f.srv.authzService.SourceEffectCeiling(ctx, agIdent)
	require.NoError(t, err)

	attr := store.InitiatorAttribution{
		AttributionVersion:      1,
		AuthorizationRevision:   1,
		InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
		InitiatorPrincipalID:    ag.ID,
		InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
	}

	msgPayload, err := json.Marshal(map[string]any{
		"agentId": f.targetAgent.ID,
		"message": "late revoke test",
	})
	require.NoError(t, err)

	// Invoke serverTriggerCore.Fire directly (bypassing dispatcher's early
	// check) and revoke the binding inside BeforeFire (after Authorize, right
	// before action.Fire -> deliverMessageAction).
	req := hubfire.FireRequest{
		ProjectID: f.projectID,
		Authority: hubfire.RecordedAuthority{
			Attribution:    attr,
			Ceiling:        ceiling,
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   uuid.NewString(),
			FireID:         uuid.NewString(),
		},
		ActionType: store.TriggerActionMessage,
		Payload:    string(msgPayload),
		Event: &hubfire.FireEvent{
			ID:         uuid.NewString(),
			ProjectID:  f.projectID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   f.endpoint.ID,
			Type:       "webhook.received",
			Subject:    "late-revoke-subject",
			ReceivedAt: time.Now().UTC(),
			Trigger: &hubfire.FireTriggerRef{
				ID:                    uuid.NewString(),
				Name:                  "late-revoke-trig",
				HasSystemOne:          true,
				RuleProposalsSnapshot: true,
			},
		},
		FireAt: time.Now().UTC(),
		BeforeFire: func(bfCtx context.Context) (string, error) {
			return "", f.store.DeleteRoleBinding(bfCtx, bindingID)
		},
	}

	out := serverTriggerCore{srv: f.srv}.Fire(ctx, req)
	assert.Equal(t, hubfire.FireStatusRefused, out.Status, "late revocation inside action.Fire must refuse (err=%q)", out.Error)
	assert.Equal(t, trigger.ErrFireRecordedAuthorityRefused, out.Error)
	f.msgDisp.mu.Lock()
	delivered := len(f.msgDisp.calls)
	f.msgDisp.mu.Unlock()
	assert.Equal(t, 0, delivered, "late-revoked message fire must deliver zero messages")
}

// TestRuleAuthorDirect_Oracle_MidFireFlagTransitions covers arch item 3:
//   - on -> off mid-fire (between pre-eval and action time) narrows and fails closed;
//   - off -> on mid-fire (pre-eval snapshot false while live flag is true) cannot
//     widen at action time and fails closed.
func TestRuleAuthorDirect_Oracle_MidFireFlagTransitions(t *testing.T) {
	t.Run("on_to_off_mid_fire_refuses", func(t *testing.T) {
		f := setupRuleAuthorDirectOracleFixture(t)
		ctx := context.Background()
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)

		ag, agIdent, _ := f.newAuthoringAgent(t, "midfire-on-off", []string{"trigger.create", "rule.author_direct"})
		ceiling, _, err := f.srv.authzService.SourceEffectCeiling(ctx, agIdent)
		require.NoError(t, err)

		tr := f.insertTrigger(t, "midfire-on-off-trig", store.InitiatorAttribution{
			AttributionVersion:      1,
			AuthorizationRevision:   1,
			InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
			InitiatorPrincipalID:    ag.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
		}, ceiling, []store.TriggerMatchRule{
			{Dialect: "cel", Expr: `event.type == "webhook.received"`},
			{Dialect: "system_one", Expr: oracleSystemOneAllowedExpr},
		}, f.targetAgent.ID)

		// Flip hub.rule_proposals OFF while provider evaluation is in flight.
		f.onProviderReq = func() {
			setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, false)
		}

		disp, err := f.srv.newTriggerDispatcher(nil)
		require.NoError(t, err)

		f.providerCalls.Store(0)
		fire := f.dispatchAndLoadFire(t, disp, "midfire-on-off", tr.ID)
		assert.Equal(t, int32(1), f.providerCalls.Load(), "pre-eval saw flag ON")
		assert.Equal(t, store.TriggerFireStatusRefused, fire.Status)
		assert.Equal(t, trigger.ErrFireRecordedAuthorityRefused, fire.Error)
		f.msgDisp.mu.Lock()
		delivered := len(f.msgDisp.calls)
		f.msgDisp.mu.Unlock()
		assert.Equal(t, 0, delivered)
	})

	t.Run("off_to_on_snapshot_never_widens", func(t *testing.T) {
		f := setupRuleAuthorDirectOracleFixture(t)
		ctx := context.Background()
		// Live flag is ON, but pre-eval snapshot recorded false.
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)

		ag, agIdent, _ := f.newAuthoringAgent(t, "midfire-off-on", []string{"trigger.create", "rule.author_direct"})
		ceiling, _, err := f.srv.authzService.SourceEffectCeiling(ctx, agIdent)
		require.NoError(t, err)

		msgPayload, err := json.Marshal(map[string]any{
			"agentId": f.targetAgent.ID,
			"message": "off-to-on must refuse",
		})
		require.NoError(t, err)

		req := hubfire.FireRequest{
			ProjectID: f.projectID,
			Authority: hubfire.RecordedAuthority{
				Attribution: store.InitiatorAttribution{
					AttributionVersion:      1,
					AuthorizationRevision:   1,
					InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
					InitiatorPrincipalID:    ag.ID,
					InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
				},
				Ceiling:        ceiling,
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   uuid.NewString(),
				FireID:         uuid.NewString(),
			},
			ActionType: store.TriggerActionMessage,
			Payload:    string(msgPayload),
			Event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  f.projectID,
				SourceKind: store.TriggerSourceKindWebhook,
				SourceID:   f.endpoint.ID,
				Type:       "webhook.received",
				Subject:    "off-to-on",
				ReceivedAt: time.Now().UTC(),
				Trigger: &hubfire.FireTriggerRef{
					ID:                    uuid.NewString(),
					Name:                  "off-to-on-trig",
					HasSystemOne:          true,
					RuleProposalsSnapshot: false, // pre-eval saw OFF
				},
			},
			FireAt: time.Now().UTC(),
		}

		out := serverTriggerCore{srv: f.srv}.Fire(ctx, req)
		assert.Equal(t, hubfire.FireStatusRefused, out.Status, "off->on snapshot must never widen at action time")
		assert.Equal(t, trigger.ErrFireRecordedAuthorityRefused, out.Error)
		f.msgDisp.mu.Lock()
		delivered := len(f.msgDisp.calls)
		f.msgDisp.mu.Unlock()
		assert.Equal(t, 0, delivered)
	})
}

type wakeCountingOracleDispatcher struct {
	*recordingDispatcher
	startCalls atomic.Int32
	onStart    func(ctx context.Context, agent *store.Agent)
	onMessage  func(ctx context.Context, agent *store.Agent) error
}

func (d *wakeCountingOracleDispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, task string, resume bool) error {
	d.startCalls.Add(1)
	if d.onStart != nil {
		d.onStart(ctx, agent)
	}
	return d.recordingDispatcher.DispatchAgentStart(ctx, agent, task, resume)
}

func (d *wakeCountingOracleDispatcher) DispatchAgentMessage(ctx context.Context, agent *store.Agent, message string, interrupt bool, structuredMsg *messages.StructuredMessage) error {
	if d.onMessage != nil {
		if err := d.onMessage(ctx, agent); err != nil {
			return err
		}
	}
	return d.recordingDispatcher.DispatchAgentMessage(ctx, agent, message, interrupt, structuredMsg)
}

// TestRuleAuthorDirect_Oracle_WakeGatedByAuthority pins R2 (arch Q2 addendum):
//   - revoked holder + suspended target with wake:true => 0 resume calls, status refused, 0 sends;
//   - revocation between pre-wake check and pre-send check => 1 resume call, status refused, 0 sends.
func TestRuleAuthorDirect_Oracle_WakeGatedByAuthority(t *testing.T) {
	newSuspendedTarget := func(t *testing.T, f *ruleAuthorDirectOracleFixture, tag string) *store.Agent {
		t.Helper()
		ctx := context.Background()
		broker := &store.RuntimeBroker{
			ID:     tid("rad-broker-" + tag),
			Name:   "rad-broker-" + tag,
			Slug:   "rad-broker-" + tag,
			Status: store.BrokerStatusOnline,
		}
		require.NoError(t, f.store.CreateRuntimeBroker(ctx, broker))
		ag := &store.Agent{
			ID:              tid("rad-susp-" + tag),
			Slug:            "rad-susp-" + tag,
			Name:            "RAD Suspended " + tag,
			ProjectID:       f.projectID,
			OwnerID:         f.owner.ID,
			RuntimeBrokerID: broker.ID,
			Phase:           string(state.PhaseSuspended),
			SuspendReason:   string(state.SuspendReasonIdle),
		}
		require.NoError(t, f.store.CreateAgent(ctx, ag))
		return ag
	}

	t.Run("revoked_before_wake_zero_resume_calls", func(t *testing.T) {
		f := setupRuleAuthorDirectOracleFixture(t)
		ctx := context.Background()
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)

		wakeDisp := &wakeCountingOracleDispatcher{recordingDispatcher: f.msgDisp}
		f.srv.SetDispatcher(wakeDisp)

		target := newSuspendedTarget(t, f, "prewake")
		ag, agIdent, bindingID := f.newAuthoringAgent(t, "wake-pre", []string{"trigger.create", "rule.author_direct"})
		ceiling, _, err := f.srv.authzService.SourceEffectCeiling(ctx, agIdent)
		require.NoError(t, err)

		msgPayload, err := json.Marshal(map[string]any{
			"agentId": target.ID,
			"message": "wake me",
			"wake":    true,
		})
		require.NoError(t, err)

		req := hubfire.FireRequest{
			ProjectID: f.projectID,
			Authority: hubfire.RecordedAuthority{
				Attribution: store.InitiatorAttribution{
					AttributionVersion:      1,
					AuthorizationRevision:   1,
					InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
					InitiatorPrincipalID:    ag.ID,
					InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
				},
				Ceiling:        ceiling,
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   uuid.NewString(),
				FireID:         uuid.NewString(),
			},
			ActionType: store.TriggerActionMessage,
			Payload:    string(msgPayload),
			Event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  f.projectID,
				SourceKind: store.TriggerSourceKindWebhook,
				SourceID:   f.endpoint.ID,
				Type:       "webhook.received",
				Subject:    "wake-pre",
				ReceivedAt: time.Now().UTC(),
				Trigger: &hubfire.FireTriggerRef{
					ID:                    uuid.NewString(),
					Name:                  "wake-pre-trig",
					HasSystemOne:          true,
					RuleProposalsSnapshot: true,
				},
			},
			FireAt: time.Now().UTC(),
			BeforeFire: func(bfCtx context.Context) (string, error) {
				return "", f.store.DeleteRoleBinding(bfCtx, bindingID)
			},
		}

		out := serverTriggerCore{srv: f.srv}.Fire(ctx, req)
		assert.Equal(t, hubfire.FireStatusRefused, out.Status, "pre-wake revocation must refuse (err=%q)", out.Error)
		assert.Equal(t, trigger.ErrFireRecordedAuthorityRefused, out.Error)
		assert.Equal(t, int32(0), wakeDisp.startCalls.Load(), "pre-wake revocation must make ZERO wake/resume calls")
		f.msgDisp.mu.Lock()
		delivered := len(f.msgDisp.calls)
		f.msgDisp.mu.Unlock()
		assert.Equal(t, 0, delivered)
	})

	t.Run("revoked_between_pre_wake_and_pre_send", func(t *testing.T) {
		f := setupRuleAuthorDirectOracleFixture(t)
		ctx := context.Background()
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)

		target := newSuspendedTarget(t, f, "midwake")
		ag, agIdent, bindingID := f.newAuthoringAgent(t, "wake-mid", []string{"trigger.create", "rule.author_direct"})
		ceiling, _, err := f.srv.authzService.SourceEffectCeiling(ctx, agIdent)
		require.NoError(t, err)

		wakeDisp := &wakeCountingOracleDispatcher{
			recordingDispatcher: f.msgDisp,
			onStart: func(sCtx context.Context, woken *store.Agent) {
				// Simulate target becoming ready AND holder losing permission
				// between the pre-wake check and the pre-send check.
				_ = f.store.UpdateAgentStatus(sCtx, woken.ID, store.AgentStatusUpdate{
					Phase:    string(state.PhaseRunning),
					Activity: string(state.ActivityIdle),
				})
				woken.Phase = string(state.PhaseRunning)
				woken.Activity = string(state.ActivityIdle)
				woken.SuspendReason = ""
				if f.srv.events != nil {
					f.srv.events.PublishAgentStatus(sCtx, woken)
				}
				_ = f.store.DeleteRoleBinding(sCtx, bindingID)
			},
		}
		f.srv.SetDispatcher(wakeDisp)

		msgPayload, err := json.Marshal(map[string]any{
			"agentId": target.ID,
			"message": "wake then revoke",
			"wake":    true,
		})
		require.NoError(t, err)

		req := hubfire.FireRequest{
			ProjectID: f.projectID,
			Authority: hubfire.RecordedAuthority{
				Attribution: store.InitiatorAttribution{
					AttributionVersion:      1,
					AuthorizationRevision:   1,
					InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
					InitiatorPrincipalID:    ag.ID,
					InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
				},
				Ceiling:        ceiling,
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   uuid.NewString(),
				FireID:         uuid.NewString(),
			},
			ActionType: store.TriggerActionMessage,
			Payload:    string(msgPayload),
			Event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  f.projectID,
				SourceKind: store.TriggerSourceKindWebhook,
				SourceID:   f.endpoint.ID,
				Type:       "webhook.received",
				Subject:    "wake-mid",
				ReceivedAt: time.Now().UTC(),
				Trigger: &hubfire.FireTriggerRef{
					ID:                    uuid.NewString(),
					Name:                  "wake-mid-trig",
					HasSystemOne:          true,
					RuleProposalsSnapshot: true,
				},
			},
			FireAt: time.Now().UTC(),
		}

		out := serverTriggerCore{srv: f.srv}.Fire(ctx, req)
		assert.Equal(t, int32(1), wakeDisp.startCalls.Load(), "pre-wake check passed, so wake ran")
		assert.Equal(t, hubfire.FireStatusRefused, out.Status, "post-wake/pre-send revocation must refuse (err=%q)", out.Error)
		assert.Equal(t, trigger.ErrFireRecordedAuthorityRefused, out.Error)
		f.msgDisp.mu.Lock()
		delivered := len(f.msgDisp.calls)
		f.msgDisp.mu.Unlock()
		assert.Equal(t, 0, delivered, "post-wake revocation must deliver zero messages")
	})

	t.Run("presend_recheck_runs_before_delivery_marker_after_wake", func(t *testing.T) {
		f := setupRuleAuthorDirectOracleFixture(t)
		ctx := context.Background()
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)

		target := newSuspendedTarget(t, f, "midwake-bd")
		ag, agIdent, bindingID := f.newAuthoringAgent(t, "wake-mid-bd", []string{"trigger.create", "rule.author_direct"})
		ceiling, _, err := f.srv.authzService.SourceEffectCeiling(ctx, agIdent)
		require.NoError(t, err)

		wakeDisp := &wakeCountingOracleDispatcher{
			recordingDispatcher: f.msgDisp,
			onStart: func(sCtx context.Context, woken *store.Agent) {
				// Target wakes cleanly while holder's binding is revoked AFTER
				// the pre-wake check and BEFORE the pre-send check + BeforeDelivery.
				_ = f.store.UpdateAgentStatus(sCtx, woken.ID, store.AgentStatusUpdate{
					Phase:    string(state.PhaseRunning),
					Activity: string(state.ActivityIdle),
				})
				woken.Phase = string(state.PhaseRunning)
				woken.Activity = string(state.ActivityIdle)
				woken.SuspendReason = ""
				if f.srv.events != nil {
					f.srv.events.PublishAgentStatus(sCtx, woken)
				}
				_ = f.store.DeleteRoleBinding(sCtx, bindingID)
			},
		}
		f.srv.SetDispatcher(wakeDisp)
		var bdCalls atomic.Int32

		msgPayload, err := json.Marshal(map[string]any{
			"agentId": target.ID,
			"message": "wake then revoke before marker",
			"wake":    true,
		})
		require.NoError(t, err)

		req := hubfire.FireRequest{
			ProjectID: f.projectID,
			Authority: hubfire.RecordedAuthority{
				Attribution: store.InitiatorAttribution{
					AttributionVersion:      1,
					AuthorizationRevision:   1,
					InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
					InitiatorPrincipalID:    ag.ID,
					InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
				},
				Ceiling:        ceiling,
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   uuid.NewString(),
				FireID:         uuid.NewString(),
			},
			ActionType: store.TriggerActionMessage,
			Payload:    string(msgPayload),
			Event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  f.projectID,
				SourceKind: store.TriggerSourceKindWebhook,
				SourceID:   f.endpoint.ID,
				Type:       "webhook.received",
				Subject:    "wake-mid-bd",
				ReceivedAt: time.Now().UTC(),
				Trigger: &hubfire.FireTriggerRef{
					ID:                    uuid.NewString(),
					Name:                  "wake-mid-bd-trig",
					HasSystemOne:          true,
					RuleProposalsSnapshot: true,
				},
			},
			FireAt: time.Now().UTC(),
			BeforeDelivery: func(context.Context) error {
				bdCalls.Add(1)
				return nil
			},
		}

		out := serverTriggerCore{srv: f.srv}.Fire(ctx, req)
		assert.Equal(t, int32(1), wakeDisp.startCalls.Load(), "pre-wake check passed, so wake ran")
		assert.Equal(t, hubfire.FireStatusRefused, out.Status, "post-wake/pre-send revocation must refuse (err=%q)", out.Error)
		assert.Equal(t, trigger.ErrFireRecordedAuthorityRefused, out.Error)
		assert.Equal(t, int32(0), bdCalls.Load(), "BeforeDelivery marker must NOT be written when pre-send re-check refuses")
		f.msgDisp.mu.Lock()
		delivered := len(f.msgDisp.calls)
		f.msgDisp.mu.Unlock()
		assert.Equal(t, 0, delivered, "post-wake revocation must deliver zero messages")
	})

	t.Run("idle_suspend_auto_wake_revoked_during_wake", func(t *testing.T) {
		f := setupRuleAuthorDirectOracleFixture(t)
		ctx := context.Background()
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)

		broker := &store.RuntimeBroker{
			ID:     tid("rad-broker-autowake"),
			Name:   "rad-broker-autowake",
			Slug:   "rad-broker-autowake",
			Status: store.BrokerStatusOnline,
		}
		require.NoError(t, f.store.CreateRuntimeBroker(ctx, broker))
		target := &store.Agent{
			ID:              tid("rad-run-autowake"),
			Slug:            "rad-run-autowake",
			Name:            "RAD Running AutoWake",
			ProjectID:       f.projectID,
			OwnerID:         f.owner.ID,
			RuntimeBrokerID: broker.ID,
			Phase:           string(state.PhaseRunning),
			Activity:        string(state.ActivityIdle),
		}
		require.NoError(t, f.store.CreateAgent(ctx, target))

		ag, agIdent, bindingID := f.newAuthoringAgent(t, "autowake-mid", []string{"trigger.create", "rule.author_direct"})
		ceiling, _, err := f.srv.authzService.SourceEffectCeiling(ctx, agIdent)
		require.NoError(t, err)

		var msgAttempts atomic.Int32
		wakeDisp := &wakeCountingOracleDispatcher{
			recordingDispatcher: f.msgDisp,
			onMessage: func(mCtx context.Context, agTarget *store.Agent) error {
				if msgAttempts.Add(1) == 1 {
					// Simulate target entering idle-suspend right as the first broker attempt runs.
					_ = f.store.UpdateAgentStatus(mCtx, agTarget.ID, store.AgentStatusUpdate{
						Phase:         string(state.PhaseSuspended),
						SuspendReason: string(state.SuspendReasonIdle),
					})
					return &errAgentIdleSuspending{
						agent:         agTarget,
						claimActive:   true,
						suspendReason: state.SuspendReasonIdle,
					}
				}
				return nil
			},
			onStart: func(sCtx context.Context, woken *store.Agent) {
				// Target wakes and becomes ready, while holder's binding is revoked during the wake.
				_ = f.store.UpdateAgentStatus(sCtx, woken.ID, store.AgentStatusUpdate{
					Phase:         string(state.PhaseRunning),
					Activity:      string(state.ActivityIdle),
					SuspendReason: "",
				})
				woken.Phase = string(state.PhaseRunning)
				woken.Activity = string(state.ActivityIdle)
				woken.SuspendReason = ""
				if f.srv.events != nil {
					f.srv.events.PublishAgentStatus(sCtx, woken)
				}
				_ = f.store.DeleteRoleBinding(sCtx, bindingID)
			},
		}
		f.srv.SetDispatcher(wakeDisp)

		msgPayload, err := json.Marshal(map[string]any{
			"agentId": target.ID,
			"message": "idle-suspend auto-wake then revoke",
			"wake":    false,
		})
		require.NoError(t, err)

		req := hubfire.FireRequest{
			ProjectID: f.projectID,
			Authority: hubfire.RecordedAuthority{
				Attribution: store.InitiatorAttribution{
					AttributionVersion:      1,
					AuthorizationRevision:   1,
					InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
					InitiatorPrincipalID:    ag.ID,
					InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
				},
				Ceiling:        ceiling,
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   uuid.NewString(),
				FireID:         uuid.NewString(),
			},
			ActionType: store.TriggerActionMessage,
			Payload:    string(msgPayload),
			Event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  f.projectID,
				SourceKind: store.TriggerSourceKindWebhook,
				SourceID:   f.endpoint.ID,
				Type:       "webhook.received",
				Subject:    "autowake-mid",
				ReceivedAt: time.Now().UTC(),
				Trigger: &hubfire.FireTriggerRef{
					ID:                    uuid.NewString(),
					Name:                  "autowake-mid-trig",
					HasSystemOne:          true,
					RuleProposalsSnapshot: true,
				},
			},
			FireAt: time.Now().UTC(),
		}

		out := serverTriggerCore{srv: f.srv}.Fire(ctx, req)
		assert.Equal(t, hubfire.FireStatusRefused, out.Status, "revocation during idle-suspend auto-wake must refuse (err=%q)", out.Error)
		assert.Equal(t, trigger.ErrFireRecordedAuthorityRefused, out.Error)
		assert.Equal(t, int32(1), wakeDisp.startCalls.Load(), "auto-wake must resume target exactly once")
		assert.Equal(t, int32(1), msgAttempts.Load(), "must not retry message send after post-wake refusal")
		f.msgDisp.mu.Lock()
		delivered := len(f.msgDisp.calls)
		f.msgDisp.mu.Unlock()
		assert.Equal(t, 0, delivered, "revocation during idle-suspend auto-wake must deliver zero messages")
	})
}

// TestRuleAuthorDirect_Oracle_BindingCheckDispatchAgent pins R3 (kills mutant m1):
// dispatch_agent runs the binding M1/D2 check inside OnCommitTx; revocation
// rolls back with zero created agent rows and zero new delegation edges, while
// an unrevoked holder commits cleanly without SQLite deadlock.
func TestRuleAuthorDirect_Oracle_BindingCheckDispatchAgent(t *testing.T) {
	setupDispatchInfra := func(t *testing.T, f *ruleAuthorDirectOracleFixture, tag string) {
		t.Helper()
		ctx := context.Background()
		broker := &store.RuntimeBroker{
			ID:           tid("rad-da-broker-" + tag),
			Name:         "rad-da-broker-" + tag,
			Slug:         "rad-da-broker-" + tag,
			Status:       store.BrokerStatusOnline,
			Capabilities: &store.BrokerCapabilities{HomeFiles: true},
		}
		require.NoError(t, f.store.CreateRuntimeBroker(ctx, broker))
		require.NoError(t, f.store.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID:  f.projectID,
			BrokerID:   broker.ID,
			BrokerName: broker.Name,
			Status:     store.BrokerStatusOnline,
		}))
		require.NoError(t, f.store.CreateTemplate(ctx, &store.Template{
			ID:      tid("rad-da-tmpl-" + tag),
			Name:    "default",
			Slug:    "default",
			Scope:   store.TemplateScopeProject,
			ScopeID: f.projectID,
			Status:  store.TemplateStatusActive,
		}))
	}

	runCase := func(t *testing.T, revoke bool) {
		f := setupRuleAuthorDirectOracleFixture(t)
		ctx := context.Background()
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)
		setupDispatchInfra(t, f, fmt.Sprintf("%v", revoke))

		ag, agIdent, bindingID := f.newAuthoringAgent(t, fmt.Sprintf("da-%v", revoke), []string{"trigger.create", "rule.author_direct"})
		ceiling, _, err := f.srv.authzService.SourceEffectCeiling(ctx, agIdent)
		require.NoError(t, err)

		beforeAgents, err := f.store.ListAgents(ctx, store.AgentFilter{ProjectID: f.projectID}, store.ListOptions{Limit: 100})
		require.NoError(t, err)

		daPayload, err := json.Marshal(DispatchAgentEventPayload{
			Template:  "default",
			Task:      "handle alert",
			AgentRole: string(AgentRoleReadOnly),
		})
		require.NoError(t, err)

		req := hubfire.FireRequest{
			ProjectID: f.projectID,
			Authority: hubfire.RecordedAuthority{
				Attribution: store.InitiatorAttribution{
					AttributionVersion:      1,
					AuthorizationRevision:   1,
					InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
					InitiatorPrincipalID:    ag.ID,
					InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
				},
				Ceiling:        ceiling,
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   uuid.NewString(),
				FireID:         uuid.NewString(),
			},
			ActionType: store.TriggerActionDispatchAgent,
			Payload:    string(daPayload),
			Event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  f.projectID,
				SourceKind: store.TriggerSourceKindWebhook,
				SourceID:   f.endpoint.ID,
				Type:       "webhook.received",
				Subject:    "da-subject",
				Attributes: map[string]string{"delivery": "del-da-1"},
				ReceivedAt: time.Now().UTC(),
				Trigger: &hubfire.FireTriggerRef{
					ID:                    uuid.NewString(),
					Name:                  "da-trig",
					HasSystemOne:          true,
					RuleProposalsSnapshot: true,
				},
			},
			FireAt: time.Now().UTC(),
		}
		if revoke {
			req.BeforeFire = func(bfCtx context.Context) (string, error) {
				return "", f.store.DeleteRoleBinding(bfCtx, bindingID)
			}
		}

		out := serverTriggerCore{srv: f.srv}.Fire(ctx, req)
		afterAgents, err := f.store.ListAgents(ctx, store.AgentFilter{ProjectID: f.projectID}, store.ListOptions{Limit: 100})
		require.NoError(t, err)

		if revoke {
			assert.Equal(t, hubfire.FireStatusRefused, out.Status, "revoked dispatch_agent must refuse (err=%q)", out.Error)
			assert.Equal(t, trigger.ErrFireRecordedAuthorityRefused, out.Error)
			assert.Equal(t, len(beforeAgents.Items), len(afterAgents.Items), "refusal inside OnCommitTx must roll back with zero new agent rows")
		} else {
			assert.Equal(t, hubfire.FireStatusFired, out.Status, "holder dispatch_agent must commit cleanly through in-tx check (err=%q)", out.Error)
			assert.Equal(t, len(beforeAgents.Items)+1, len(afterAgents.Items), "holder dispatch_agent must commit 1 new agent row")
		}
	}

	t.Run("revoked_rolls_back_zero_effect", func(t *testing.T) { runCase(t, true) })
	t.Run("holder_allowed_commits_agent", func(t *testing.T) { runCase(t, false) })
}

// TestRuleAuthorDirect_Oracle_BindingCheckExec pins R3 (kills mutant m2):
// exec runs the binding M1/D2 check inside the same tx as CreateScheduledExecRun;
// revocation rolls back with zero scheduled_exec_runs rows, while an unrevoked
// holder admits the exec run cleanly without SQLite deadlock.
func TestRuleAuthorDirect_Oracle_BindingCheckExec(t *testing.T) {
	runCase := func(t *testing.T, mode string) {
		f := setupRuleAuthorDirectOracleFixture(t)
		ctx := context.Background()
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)

		ag, agIdent, bindingID := f.newAuthoringAgent(t, fmt.Sprintf("exec-%s", mode), []string{"trigger.create", "rule.author_direct"})
		ag.Runtime = "docker"
		ag.RunID = "run-exec-oracle"
		require.NoError(t, f.store.UpdateAgent(ctx, ag))

		ceiling, _, err := f.srv.authzService.SourceEffectCeiling(ctx, agIdent)
		require.NoError(t, err)

		attr := store.InitiatorAttribution{
			AttributionVersion:      1,
			AuthorizationRevision:   1,
			InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
			InitiatorPrincipalID:    ag.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
		}
		tr := f.insertTrigger(t, fmt.Sprintf("exec-trig-%s", mode), attr, ceiling, []store.TriggerMatchRule{
			{Dialect: "system_one", Expr: oracleSystemOneAllowedExpr},
		}, ag.ID)
		ev := &store.TriggerEvent{
			ID:         uuid.NewString(),
			ProjectID:  f.projectID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   f.endpoint.ID,
			Type:       "webhook.received",
			Subject:    "exec-subj",
			DedupKey:   "exec-dedup-" + uuid.NewString(),
			ReceivedAt: time.Now().UTC(),
		}
		require.NoError(t, f.store.CreateTriggerEvent(ctx, ev))
		now := time.Now().UTC()
		tf := &store.TriggerFire{
			ID:         uuid.NewString(),
			ProjectID:  f.projectID,
			TriggerID:  tr.ID,
			EventID:    ev.ID,
			Subject:    "exec-subj",
			ActionType: store.TriggerActionExec,
			Status:     store.TriggerFireStatusFiring,
			LeaseUntil: now.Add(10 * time.Minute),
			StartedAt:  now,
			CreatedAt:  now,
		}
		claimed, _, err := f.store.ClaimTriggerFire(ctx, tf)
		require.NoError(t, err)
		require.True(t, claimed)

		execPayload, err := json.Marshal(map[string]any{
			"agentId": ag.ID,
			"command": []string{"echo", "hello"},
		})
		require.NoError(t, err)

		req := hubfire.FireRequest{
			ProjectID: f.projectID,
			Authority: hubfire.RecordedAuthority{
				Attribution:    attr,
				Ceiling:        ceiling,
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   tr.ID,
				FireID:         tf.ID,
			},
			ActionType: store.TriggerActionExec,
			Payload:    string(execPayload),
			Event: &hubfire.FireEvent{
				ID:         ev.ID,
				ProjectID:  f.projectID,
				SourceKind: store.TriggerSourceKindWebhook,
				SourceID:   f.endpoint.ID,
				Type:       "webhook.received",
				Subject:    "exec-subj",
				Attributes: map[string]string{"delivery": "del-exec-1"},
				ReceivedAt: now,
				Trigger: &hubfire.FireTriggerRef{
					ID:                    tr.ID,
					Name:                  tr.Name,
					HasSystemOne:          true,
					RuleProposalsSnapshot: true,
				},
			},
			FireAt: now,
		}
		switch mode {
		case "revoked":
			req.BeforeFire = func(bfCtx context.Context) (string, error) {
				return "", f.store.DeleteRoleBinding(bfCtx, bindingID)
			}
		case "root_suspended":
			// L-1b: suspend the agent's root owner user after Authorize and before
			// the in-tx re-check so a non-tx-only standing mutant survives only if
			// full standing is skipped inside WithTx.
			req.BeforeFire = func(bfCtx context.Context) (string, error) {
				u, gErr := f.store.GetUser(bfCtx, f.owner.ID)
				if gErr != nil {
					return "", gErr
				}
				u.Status = "suspended"
				return "", f.store.UpdateUser(bfCtx, u)
			}
		}

		out := serverTriggerCore{srv: f.srv}.Fire(ctx, req)
		runs, lErr := f.store.ListScheduledExecRunsByFire(ctx, []string{tf.ID})
		require.NoError(t, lErr)

		if mode != "allowed" {
			assert.Equal(t, hubfire.FireStatusRefused, out.Status, "exec (%s) must refuse (err=%q)", mode, out.Error)
			assert.Equal(t, trigger.ErrFireRecordedAuthorityRefused, out.Error)
			assert.Empty(t, runs, "refused exec (%s) must roll back with zero scheduled_exec_runs rows", mode)
		} else {
			assert.NotEqual(t, hubfire.FireStatusRefused, out.Status, "holder exec must pass in-tx check (err=%q)", out.Error)
			assert.Len(t, runs, 1, "holder exec must commit 1 scheduled_exec_runs row")
		}
	}

	t.Run("revoked_rolls_back_zero_exec_run", func(t *testing.T) { runCase(t, "revoked") })
	t.Run("root_user_suspended_in_tx_refuses_zero_exec_run", func(t *testing.T) { runCase(t, "root_suspended") })
	t.Run("holder_allowed_admits_exec_run", func(t *testing.T) { runCase(t, "allowed") })
}

type fakeOracleSourceAction struct {
	fireCalls atomic.Int32
}

func (a *fakeOracleSourceAction) Kind() string { return store.TriggerActionGitHubComment }
func (a *fakeOracleSourceAction) Validate(_ context.Context, req source.ActionValidateRequest) (string, error) {
	return req.Payload, nil
}
func (a *fakeOracleSourceAction) Fire(_ context.Context, _ source.ActionFireRequest) (source.ActionFireResult, error) {
	a.fireCalls.Add(1)
	return source.ActionFireResult{Status: "fired", ResultRef: "123"}, nil
}

// TestRuleAuthorDirect_Oracle_BindingCheckGitHubComment pins R3 (kills mutant m3),
// O2 (transient re-check error returns retryable error), and N3 (zero rate
// tokens consumed on authority refusal).
func TestRuleAuthorDirect_Oracle_BindingCheckGitHubComment(t *testing.T) {
	newProviderAction := func(f *ruleAuthorDirectOracleFixture, rateCalls, minterCalls *atomic.Int32, fakeAct *fakeOracleSourceAction) *providerFireAction {
		return &providerFireAction{
			srv:        f.srv,
			action:     fakeAct,
			sourceKind: store.TriggerSourceKindGitHub,
			allowRate: func(string) error {
				rateCalls.Add(1)
				return nil
			},
			resolveTarget: func(context.Context, *store.Project) (source.Target, error) {
				return source.Target{}, nil
			},
			minter: func() source.IdentityMinter {
				minterCalls.Add(1)
				return nil
			},
		}
	}

	t.Run("revoked_zero_posts_zero_minter_zero_rate_tokens", func(t *testing.T) {
		f := setupRuleAuthorDirectOracleFixture(t)
		ctx := context.Background()
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)

		ag, agIdent, bindingID := f.newAuthoringAgent(t, "gh-rev", []string{"trigger.create", "rule.author_direct"})
		ceiling, _, err := f.srv.authzService.SourceEffectCeiling(ctx, agIdent)
		require.NoError(t, err)
		require.NoError(t, f.store.DeleteRoleBinding(ctx, bindingID))

		var rateCalls, minterCalls atomic.Int32
		fakeAct := &fakeOracleSourceAction{}
		pfa := newProviderAction(f, &rateCalls, &minterCalls, fakeAct)

		proj, err := f.store.GetProject(ctx, f.projectID)
		require.NoError(t, err)
		req := hubfire.FireRequest{
			ProjectID: f.projectID,
			Authority: hubfire.RecordedAuthority{
				Attribution: store.InitiatorAttribution{
					AttributionVersion:      1,
					AuthorizationRevision:   1,
					InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
					InitiatorPrincipalID:    ag.ID,
					InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
				},
				Ceiling:        ceiling,
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   uuid.NewString(),
				FireID:         uuid.NewString(),
			},
			ActionType: store.TriggerActionGitHubComment,
			Payload:    `{"body":"hi"}`,
			Event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  f.projectID,
				SourceKind: store.TriggerSourceKindGitHub,
				Type:       "github.issue_comment.created",
				ReceivedAt: time.Now().UTC(),
				Trigger: &hubfire.FireTriggerRef{
					ID:                    uuid.NewString(),
					Name:                  "gh-trig",
					HasSystemOne:          true,
					RuleProposalsSnapshot: true,
				},
			},
		}

		out, fireErr := pfa.Fire(ctx, req, &providerFireAuthorized{project: proj, rawPayload: `{"body":"hi"}`})
		require.NoError(t, fireErr)
		assert.Equal(t, hubfire.FireStatusRefused, out.Status)
		assert.Equal(t, trigger.ErrFireRecordedAuthorityRefused, out.Error)
		assert.Equal(t, int32(0), fakeAct.fireCalls.Load(), "revoked github_comment must make zero provider POSTs")
		assert.Equal(t, int32(0), minterCalls.Load(), "revoked github_comment must make zero minter calls")
		assert.Equal(t, int32(0), rateCalls.Load(), "revoked github_comment must consume zero rate tokens (N3)")
	})

	t.Run("transient_error_returns_retryable_error", func(t *testing.T) {
		f := setupRuleAuthorDirectOracleFixture(t)
		ctx := context.Background()
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)

		ag, agIdent, _ := f.newAuthoringAgent(t, "gh-err", []string{"trigger.create", "rule.author_direct"})
		ceiling, _, err := f.srv.authzService.SourceEffectCeiling(ctx, agIdent)
		require.NoError(t, err)

		transientErr := errors.New("transient store timeout")
		f.authzHook.OnListRoleBindingsForPrincipals = func(_ context.Context, _ []store.PrincipalRef, _, _ []string) ([]*store.RoleBinding, error) {
			return nil, transientErr
		}

		var rateCalls, minterCalls atomic.Int32
		fakeAct := &fakeOracleSourceAction{}
		pfa := newProviderAction(f, &rateCalls, &minterCalls, fakeAct)

		proj, err := f.store.GetProject(ctx, f.projectID)
		require.NoError(t, err)
		req := hubfire.FireRequest{
			ProjectID: f.projectID,
			Authority: hubfire.RecordedAuthority{
				Attribution: store.InitiatorAttribution{
					AttributionVersion:      1,
					AuthorizationRevision:   1,
					InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
					InitiatorPrincipalID:    ag.ID,
					InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
				},
				Ceiling:        ceiling,
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   uuid.NewString(),
				FireID:         uuid.NewString(),
			},
			ActionType: store.TriggerActionGitHubComment,
			Payload:    `{"body":"hi"}`,
			Event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  f.projectID,
				SourceKind: store.TriggerSourceKindGitHub,
				Type:       "github.issue_comment.created",
				ReceivedAt: time.Now().UTC(),
				Trigger: &hubfire.FireTriggerRef{
					ID:                    uuid.NewString(),
					Name:                  "gh-trig-err",
					HasSystemOne:          true,
					RuleProposalsSnapshot: true,
				},
			},
		}

		_, fireErr := pfa.Fire(ctx, req, &providerFireAuthorized{project: proj, rawPayload: `{"body":"hi"}`})
		require.Error(t, fireErr, "O2: transient re-check error must return retryable error, not terminal FireStatusFailed")
		assert.Equal(t, int32(0), fakeAct.fireCalls.Load())
		assert.Equal(t, int32(0), rateCalls.Load())
	})
}

// TestRuleAuthorDirect_Oracle_MissingEventTriggerRefused pins O3-structural:
// for an agent-recorded DefinitionKindTrigger fire, omitting Event or
// Event.Trigger must refuse rather than skipping the M1/D2 fence.
func TestRuleAuthorDirect_Oracle_MissingEventTriggerRefused(t *testing.T) {
	f := setupRuleAuthorDirectOracleFixture(t)
	ctx := context.Background()
	setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)

	ag, agIdent, _ := f.newAuthoringAgent(t, "nil-trig", []string{"trigger.create", "rule.author_direct"})
	ceiling, _, err := f.srv.authzService.SourceEffectCeiling(ctx, agIdent)
	require.NoError(t, err)

	msgPayload, err := json.Marshal(map[string]any{
		"agentId": f.targetAgent.ID,
		"message": "missing trigger ref",
	})
	require.NoError(t, err)

	for _, tc := range []struct {
		name  string
		event *hubfire.FireEvent
	}{
		{name: "nil_event", event: nil},
		{
			name: "nil_event_trigger",
			event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  f.projectID,
				SourceKind: store.TriggerSourceKindWebhook,
				SourceID:   f.endpoint.ID,
				Type:       "webhook.received",
				ReceivedAt: time.Now().UTC(),
				Trigger:    nil,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := hubfire.FireRequest{
				ProjectID: f.projectID,
				Authority: hubfire.RecordedAuthority{
					Attribution: store.InitiatorAttribution{
						AttributionVersion:      1,
						AuthorizationRevision:   1,
						InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
						InitiatorPrincipalID:    ag.ID,
						InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
					},
					Ceiling:        ceiling,
					DefinitionKind: hubfire.DefinitionKindTrigger,
					DefinitionID:   uuid.NewString(),
					FireID:         uuid.NewString(),
				},
				ActionType: store.TriggerActionMessage,
				Payload:    string(msgPayload),
				Event:      tc.event,
				FireAt:     time.Now().UTC(),
			}
			out := serverTriggerCore{srv: f.srv}.Fire(ctx, req)
			assert.Equal(t, hubfire.FireStatusRefused, out.Status, "missing Event/Event.Trigger on agent trigger fire must refuse (err=%q)", out.Error)
			assert.Equal(t, trigger.ErrFireRecordedAuthorityRefused, out.Error)
		})
	}

	t.Run("exec_nil_event_trigger_refuses_zero_exec_run", func(t *testing.T) {
		f := setupRuleAuthorDirectOracleFixture(t)
		ctx := context.Background()
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)

		broker := &store.RuntimeBroker{
			ID:     tid("rad-exec-nil-broker"),
			Name:   "rad-exec-nil-broker",
			Slug:   "rad-exec-nil-broker",
			Status: store.BrokerStatusOnline,
		}
		require.NoError(t, f.store.CreateRuntimeBroker(ctx, broker))
		execTarget := &store.Agent{
			ID:              tid("rad-exec-nil-target"),
			Slug:            "rad-exec-nil-target",
			Name:            "RAD Exec Nil Target",
			ProjectID:       f.projectID,
			OwnerID:         f.owner.ID,
			RuntimeBrokerID: broker.ID,
			Phase:           string(state.PhaseRunning),
		}
		require.NoError(t, f.store.CreateAgent(ctx, execTarget))

		ag, agIdent, _ := f.newAuthoringAgent(t, "exec-nil-trig", []string{"trigger.create", "rule.author_direct"})
		ceiling, _, err := f.srv.authzService.SourceEffectCeiling(ctx, agIdent)
		require.NoError(t, err)

		execPayload, err := json.Marshal(map[string]any{
			"agentId": execTarget.ID,
			"command": []string{"echo", "nil-trig"},
		})
		require.NoError(t, err)

		fireID := uuid.NewString()
		req := hubfire.FireRequest{
			ProjectID: f.projectID,
			Authority: hubfire.RecordedAuthority{
				Attribution: store.InitiatorAttribution{
					AttributionVersion:      1,
					AuthorizationRevision:   1,
					InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
					InitiatorPrincipalID:    ag.ID,
					InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
				},
				Ceiling:        ceiling,
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   uuid.NewString(),
				FireID:         fireID,
			},
			ActionType: store.TriggerActionExec,
			Payload:    string(execPayload),
			Event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  f.projectID,
				SourceKind: store.TriggerSourceKindWebhook,
				SourceID:   f.endpoint.ID,
				Type:       "webhook.received",
				Attributes: map[string]string{"delivery": "del-exec-nil-1"},
				ReceivedAt: time.Now().UTC(),
				Trigger:    nil,
			},
			FireAt: time.Now().UTC(),
		}
		out := serverTriggerCore{srv: f.srv}.Fire(ctx, req)
		assert.Equal(t, hubfire.FireStatusRefused, out.Status, "exec with nil Event.Trigger on agent trigger fire must refuse (err=%q)", out.Error)
		assert.Equal(t, trigger.ErrFireRecordedAuthorityRefused, out.Error)
		runs, lErr := f.store.ListScheduledExecRunsByFire(ctx, []string{fireID})
		require.NoError(t, lErr)
		assert.Empty(t, runs, "refused exec must commit zero scheduled_exec_runs rows")
	})
}

// TestRuleAuthorDirect_Oracle_VerbMatrixDeletePauseResume pins ADDENDUM 2 (L-3
// ruling, §7.7 addendum 3):
//   - holder + trigger.delete => direct delete;
//   - holder + trigger.update => direct pause and resume (resume runs full D1
//     re-admission as the agent and requires trigger.create when re-attributing
//     an S1-bearing trigger, else 400 invalid_rule system_one_authority);
//   - holder lacking the verb permission => PROPOSAL (202, submission needs
//     only read access), not 403;
//   - non-holder => proposal for all four verbs (unchanged); self-message
//     carve-out unchanged.
func TestRuleAuthorDirect_Oracle_VerbMatrixDeletePauseResume(t *testing.T) {
	insertAgentTrigger := func(t *testing.T, f *ruleAuthorDirectOracleFixture, name string, agIdent AgentIdentity, epID string, withS1 bool, paused bool) string {
		t.Helper()
		ctx := context.Background()
		ceiling, _, err := f.srv.authzService.SourceEffectCeiling(ctx, agIdent)
		require.NoError(t, err)
		rules := []store.TriggerMatchRule{
			{Dialect: "cel", Expr: `event.type == "webhook.received"`},
		}
		if withS1 {
			rules = append(rules, store.TriggerMatchRule{Dialect: "system_one", Expr: oracleSystemOneAllowedExpr})
		}
		tr := f.insertTrigger(t, name, store.InitiatorAttribution{
			AttributionVersion:      1,
			AuthorizationRevision:   1,
			InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
			InitiatorPrincipalID:    agIdent.ID(),
			InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
		}, ceiling, rules, f.targetAgent.ID)
		tr.SourceID = epID
		if paused {
			tr.Status = store.TriggerStatusPaused
		}
		require.NoError(t, f.store.UpdateTrigger(ctx, tr, store.TriggerFieldMask{SourceID: true, Status: true}, tr.Revision, nil))
		return tr.ID
	}

	assertPendingProposalCount := func(t *testing.T, f *ruleAuthorDirectOracleFixture, want int) {
		t.Helper()
		res, err := f.store.ListRuleProposals(context.Background(), store.RuleProposalFilter{
			ProjectID: f.projectID,
		}, store.ListOptions{})
		require.NoError(t, err)
		assert.Len(t, res.Items, want)
	}

	t.Run("holder_with_trigger_delete_direct_deletes", func(t *testing.T) {
		f := setupRuleAuthorDirectOracleFixture(t)
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)
		_, agIdent, _ := f.newAuthoringAgent(t, "l3-holder-del", []string{"trigger.read", "trigger.delete", "rule.author_direct"})
		ep := f.createEndpointAs(t, agIdent, "ep-l3-del")
		trID := insertAgentTrigger(t, f, "l3-del", agIdent, ep.ID, false, false)

		rec := f.doRequest(t, agIdent, http.MethodDelete, fmt.Sprintf("/api/v1/projects/%s/triggers/%s", f.projectID, trID), nil)
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		_, err := f.store.GetTrigger(context.Background(), trID)
		assert.ErrorIs(t, err, store.ErrNotFound, "direct delete must remove trigger")
		assertPendingProposalCount(t, f, 0)
	})

	t.Run("holder_with_trigger_update_direct_pause_and_resume_cel", func(t *testing.T) {
		f := setupRuleAuthorDirectOracleFixture(t)
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)
		ag, agIdent, _ := f.newAuthoringAgent(t, "l3-holder-upd", []string{"trigger.read", "trigger.update", "rule.author_direct"})
		ep := f.createEndpointAs(t, agIdent, "ep-l3-upd")
		trID := insertAgentTrigger(t, f, "l3-cel-pr", agIdent, ep.ID, false, false)

		pauseRec := f.doRequest(t, agIdent, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/triggers/%s/pause", f.projectID, trID), nil)
		require.Equal(t, http.StatusOK, pauseRec.Code, pauseRec.Body.String())
		tr, err := f.store.GetTrigger(context.Background(), trID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusPaused, tr.Status)
		beforeRev := tr.AuthorizationRevision

		resumeRec := f.doRequest(t, agIdent, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/triggers/%s/resume", f.projectID, trID), nil)
		require.Equal(t, http.StatusOK, resumeRec.Code, resumeRec.Body.String())
		tr, err = f.store.GetTrigger(context.Background(), trID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusActive, tr.Status)
		assert.Equal(t, store.DelegationPrincipalAgent, tr.InitiatorPrincipalKind)
		assert.Equal(t, ag.ID, tr.InitiatorPrincipalID)
		assert.Equal(t, beforeRev+1, tr.AuthorizationRevision, "resume must re-attribute and bump AuthorizationRevision")
		assertPendingProposalCount(t, f, 0)
	})

	t.Run("holder_resume_s1_without_trigger_create_400_system_one_authority", func(t *testing.T) {
		f := setupRuleAuthorDirectOracleFixture(t)
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)
		_, agIdent, _ := f.newAuthoringAgent(t, "l3-holder-s1-nocreate", []string{"trigger.read", "trigger.update", "rule.author_direct"})
		ep := f.createEndpointAs(t, agIdent, "ep-l3-s1-nocreate")
		trID := insertAgentTrigger(t, f, "l3-s1-nocreate", agIdent, ep.ID, true, false)

		// Holder with trigger.update can pause directly.
		pauseRec := f.doRequest(t, agIdent, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/triggers/%s/pause", f.projectID, trID), nil)
		require.Equal(t, http.StatusOK, pauseRec.Code, pauseRec.Body.String())

		// Resuming an S1-bearing trigger re-attributes it and requires trigger.create => 400 system_one_authority.
		resumeRec := f.doRequest(t, agIdent, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/triggers/%s/resume", f.projectID, trID), nil)
		require.Equal(t, http.StatusBadRequest, resumeRec.Code, resumeRec.Body.String())
		var errResp struct {
			Error struct {
				Code    string `json:"code"`
				Details struct {
					Elements []struct {
						Category string `json:"category"`
					} `json:"elements"`
				} `json:"details"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(resumeRec.Body.Bytes(), &errResp))
		assert.Equal(t, "invalid_rule", errResp.Error.Code)
		require.NotEmpty(t, errResp.Error.Details.Elements)
		assert.Equal(t, triggerCategorySystemOneAuthority, errResp.Error.Details.Elements[0].Category)

		tr, err := f.store.GetTrigger(context.Background(), trID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusPaused, tr.Status, "refused resume must leave trigger paused")
		assertPendingProposalCount(t, f, 0)
	})

	t.Run("holder_resume_s1_with_trigger_create_runs_d1_and_reattributes", func(t *testing.T) {
		f := setupRuleAuthorDirectOracleFixture(t)
		ctx := context.Background()
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)
		ag, agIdent, _ := f.newAuthoringAgent(t, "l3-holder-s1-create", []string{"trigger.read", "trigger.update", "trigger.create", "rule.author_direct"})
		ep := f.createEndpointAs(t, agIdent, "ep-l3-s1-create")
		trID := insertAgentTrigger(t, f, "l3-s1-create", agIdent, ep.ID, true, false)

		pauseRec := f.doRequest(t, agIdent, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/triggers/%s/pause", f.projectID, trID), nil)
		require.Equal(t, http.StatusOK, pauseRec.Code, pauseRec.Body.String())

		// Remove the S1 instance from the project allowlist while paused -> D1 re-admission must refuse resume.
		_, _, err := f.store.SetProjectSystemOneInstances(ctx, f.projectID, nil)
		require.NoError(t, err)
		d1RefusedRec := f.doRequest(t, agIdent, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/triggers/%s/resume", f.projectID, trID), nil)
		require.Equal(t, http.StatusBadRequest, d1RefusedRec.Code, "D1 must refuse resume when S1 instance is not allowlisted: %s", d1RefusedRec.Body.String())
		tr, err := f.store.GetTrigger(ctx, trID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusPaused, tr.Status)

		// Restore allowlist -> resume succeeds with D1 re-admission and re-attributes to the agent.
		beforeRev := tr.AuthorizationRevision
		_, _, err = f.store.SetProjectSystemOneInstances(ctx, f.projectID, []string{"hub-judge-allowed"})
		require.NoError(t, err)
		resumeRec := f.doRequest(t, agIdent, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/triggers/%s/resume", f.projectID, trID), nil)
		require.Equal(t, http.StatusOK, resumeRec.Code, resumeRec.Body.String())
		tr, err = f.store.GetTrigger(ctx, trID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusActive, tr.Status)
		assert.Equal(t, store.DelegationPrincipalAgent, tr.InitiatorPrincipalKind)
		assert.Equal(t, ag.ID, tr.InitiatorPrincipalID)
		assert.Equal(t, beforeRev+1, tr.AuthorizationRevision, "resume must re-attribute and bump AuthorizationRevision")
		assertPendingProposalCount(t, f, 0)
	})

	t.Run("holder_lacking_verb_permission_submits_proposal_not_403", func(t *testing.T) {
		f := setupRuleAuthorDirectOracleFixture(t)
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)
		// Holder with read + rule.author_direct only (no create/update/delete).
		_, agIdent, _ := f.newAuthoringAgent(t, "l3-holder-readonly", []string{"trigger.read", "rule.author_direct"})
		ep := f.createEndpointAs(t, agIdent, "ep-l3-noverb")
		activeID := insertAgentTrigger(t, f, "l3-noverb-active", agIdent, ep.ID, false, false)
		pausedID := insertAgentTrigger(t, f, "l3-noverb-paused", agIdent, ep.ID, false, true)

		createRec := f.doRequest(t, agIdent, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/triggers", f.projectID), CreateTriggerRequest{
			Name:   "l3-prop-create",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: "hi"},
		})
		assert.Equal(t, http.StatusAccepted, createRec.Code, "create without trigger.create must propose, not 403: %s", createRec.Body.String())

		patchRec := f.doRequest(t, agIdent, http.MethodPatch, fmt.Sprintf("/api/v1/projects/%s/triggers/%s", f.projectID, activeID), map[string]any{
			"description": "proposed edit",
		})
		assert.Equal(t, http.StatusAccepted, patchRec.Code, "patch without trigger.update must propose, not 403: %s", patchRec.Body.String())

		pauseRec := f.doRequest(t, agIdent, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/triggers/%s/pause", f.projectID, activeID), nil)
		assert.Equal(t, http.StatusAccepted, pauseRec.Code, "pause without trigger.update must propose, not 403: %s", pauseRec.Body.String())

		resumeRec := f.doRequest(t, agIdent, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/triggers/%s/resume", f.projectID, pausedID), nil)
		assert.Equal(t, http.StatusAccepted, resumeRec.Code, "resume without trigger.update must propose, not 403: %s", resumeRec.Body.String())

		delRec := f.doRequest(t, agIdent, http.MethodDelete, fmt.Sprintf("/api/v1/projects/%s/triggers/%s", f.projectID, activeID), nil)
		assert.Equal(t, http.StatusAccepted, delRec.Code, "delete without trigger.delete must propose, not 403: %s", delRec.Body.String())

		assertPendingProposalCount(t, f, 5)
	})

	t.Run("non_holder_all_verbs_propose_and_self_message_carveout_unchanged", func(t *testing.T) {
		f := setupRuleAuthorDirectOracleFixture(t)
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)
		// Non-holder with all verb permissions (no rule.author_direct).
		ag, agIdent, _ := f.newAuthoringAgent(t, "l3-nonholder", []string{"trigger.read", "trigger.create", "trigger.update", "trigger.delete"})
		ep := f.createEndpointAs(t, agIdent, "ep-l3-nh")
		activeID := insertAgentTrigger(t, f, "l3-nonholder-active", agIdent, ep.ID, false, false)
		pausedID := insertAgentTrigger(t, f, "l3-nonholder-paused", agIdent, ep.ID, false, true)

		createRec := f.doRequest(t, agIdent, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/triggers", f.projectID), CreateTriggerRequest{
			Name:   "l3-nh-create",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: "hi"},
		})
		assert.Equal(t, http.StatusAccepted, createRec.Code, createRec.Body.String())

		patchRec := f.doRequest(t, agIdent, http.MethodPatch, fmt.Sprintf("/api/v1/projects/%s/triggers/%s", f.projectID, activeID), map[string]any{
			"description": "nh edit",
		})
		assert.Equal(t, http.StatusAccepted, patchRec.Code, patchRec.Body.String())

		pauseRec := f.doRequest(t, agIdent, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/triggers/%s/pause", f.projectID, activeID), nil)
		assert.Equal(t, http.StatusAccepted, pauseRec.Code, pauseRec.Body.String())

		resumeRec := f.doRequest(t, agIdent, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/triggers/%s/resume", f.projectID, pausedID), nil)
		assert.Equal(t, http.StatusAccepted, resumeRec.Code, resumeRec.Body.String())

		delRec := f.doRequest(t, agIdent, http.MethodDelete, fmt.Sprintf("/api/v1/projects/%s/triggers/%s", f.projectID, activeID), nil)
		assert.Equal(t, http.StatusAccepted, delRec.Code, delRec.Body.String())

		assertPendingProposalCount(t, f, 5)

		// Self-message carve-out remains direct for non-holders.
		selfRec := f.doRequest(t, agIdent, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/triggers", f.projectID), CreateTriggerRequest{
			Name:   "l3-nh-self-msg",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: ag.ID, Message: "ping self"},
		})
		assert.Equal(t, http.StatusCreated, selfRec.Code, "self-message carve-out must remain direct for non-holder: %s", selfRec.Body.String())
		assertPendingProposalCount(t, f, 5)
	})

	t.Run("scalar_system_one_empty_expr_update_only_holder_vs_non_holder", func(t *testing.T) {
		f := setupRuleAuthorDirectOracleFixture(t)
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)

		// Update-only holder (rule.author_direct + trigger.update, no trigger.create)
		// sending scalar {"dialect": "system_one", "expr": ""} => 400 system_one_authority (kills m5).
		_, agUpdIdent, _ := f.newAuthoringAgent(t, "scalar-upd-only", []string{"trigger.read", "trigger.update", "rule.author_direct"})
		epUpd := f.createEndpointAs(t, agUpdIdent, "ep-scalar-upd")
		trUpdID := insertAgentTrigger(t, f, "scalar-upd-tr", agUpdIdent, epUpd.ID, false, false)

		emptyDialect := "system_one"
		emptyExpr := ""
		recHolder := f.doRequest(t, agUpdIdent, http.MethodPatch, fmt.Sprintf("/api/v1/projects/%s/triggers/%s", f.projectID, trUpdID), UpdateTriggerRequest{
			Match: &TriggerMatchPatchSpec{Dialect: &emptyDialect, Expr: &emptyExpr},
		})
		require.Equal(t, http.StatusBadRequest, recHolder.Code, recHolder.Body.String())
		var holderErr struct {
			Error struct {
				Code    string `json:"code"`
				Details struct {
					Elements []struct {
						Category string `json:"category"`
					} `json:"elements"`
				} `json:"details"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(recHolder.Body.Bytes(), &holderErr))
		assert.Equal(t, "invalid_rule", holderErr.Error.Code)
		require.NotEmpty(t, holderErr.Error.Details.Elements)
		assert.Equal(t, triggerCategorySystemOneAuthority, holderErr.Error.Details.Elements[0].Category)

		// Non-holder (flag OFF, trigger.create only, no rule.author_direct)
		// posting scalar {"dialect": "system_one", "expr": ""} => 400 agent_not_allowed.
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, false)
		_, agNHIdent, _ := f.newAuthoringAgent(t, "scalar-nonholder", []string{"trigger.read", "trigger.create"})
		epNH := f.createEndpointAs(t, agNHIdent, "ep-scalar-nh")

		recNH := f.doRequest(t, agNHIdent, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/triggers", f.projectID), CreateTriggerRequest{
			Name:   "scalar-nh-tr",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epNH.ID},
			Match:  &TriggerMatchSpec{Dialect: emptyDialect, Expr: emptyExpr},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: "hi"},
		})
		require.Equal(t, http.StatusBadRequest, recNH.Code, recNH.Body.String())
		var nhErr struct {
			Error struct {
				Code    string `json:"code"`
				Details struct {
					Elements []struct {
						Category string `json:"category"`
					} `json:"elements"`
				} `json:"details"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(recNH.Body.Bytes(), &nhErr))
		assert.Equal(t, "invalid_rule", nhErr.Error.Code)
		require.NotEmpty(t, nhErr.Error.Details.Elements)
		assert.Equal(t, "agent_not_allowed", nhErr.Error.Details.Elements[0].Category)
	})
}

// TestRuleAuthorDirect_Oracle_AuthorityBeforeDeliveryMarker pins the #10607
// arch rebase-carry invariant: authority re-checks ALWAYS execute strictly
// BEFORE req.BeforeDelivery (StartTriggerFireDelivery) on both message
// (OwnsBeforeDelivery) and non-message (firecore_action.go) paths, and a
// LeaseLost outcome stays distinct from FireStatusRefused.
func TestRuleAuthorDirect_Oracle_AuthorityBeforeDeliveryMarker(t *testing.T) {
	t.Run("message_revoked_before_delivery_marker_never_written", func(t *testing.T) {
		f := setupRuleAuthorDirectOracleFixture(t)
		ctx := context.Background()
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)

		ag, agIdent, bindingID := f.newAuthoringAgent(t, "bd-msg-rev", []string{"trigger.create", "rule.author_direct"})
		ceiling, _, err := f.srv.authzService.SourceEffectCeiling(ctx, agIdent)
		require.NoError(t, err)

		msgPayload, err := json.Marshal(map[string]any{
			"agentId": f.targetAgent.ID,
			"message": "revoked before marker",
		})
		require.NoError(t, err)

		var bdCalls atomic.Int32
		req := hubfire.FireRequest{
			ProjectID: f.projectID,
			Authority: hubfire.RecordedAuthority{
				Attribution: store.InitiatorAttribution{
					AttributionVersion:      1,
					AuthorizationRevision:   1,
					InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
					InitiatorPrincipalID:    ag.ID,
					InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
				},
				Ceiling:        ceiling,
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   uuid.NewString(),
				FireID:         uuid.NewString(),
			},
			ActionType: store.TriggerActionMessage,
			Payload:    string(msgPayload),
			Event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  f.projectID,
				SourceKind: store.TriggerSourceKindWebhook,
				SourceID:   f.endpoint.ID,
				Type:       "webhook.received",
				ReceivedAt: time.Now().UTC(),
				Trigger: &hubfire.FireTriggerRef{
					ID:                    uuid.NewString(),
					Name:                  "bd-msg-trig",
					HasSystemOne:          true,
					RuleProposalsSnapshot: true,
				},
			},
			FireAt: time.Now().UTC(),
			BeforeFire: func(bfCtx context.Context) (string, error) {
				return "", f.store.DeleteRoleBinding(bfCtx, bindingID)
			},
			BeforeDelivery: func(context.Context) error {
				bdCalls.Add(1)
				return nil
			},
		}

		out := serverTriggerCore{srv: f.srv}.Fire(ctx, req)
		assert.Equal(t, hubfire.FireStatusRefused, out.Status, "revoked message must refuse before BeforeDelivery (err=%q)", out.Error)
		assert.Equal(t, trigger.ErrFireRecordedAuthorityRefused, out.Error)
		assert.Equal(t, int32(0), bdCalls.Load(), "BeforeDelivery marker must NOT be written on authority refusal")
	})

	t.Run("message_holder_lease_lost_distinct_from_refused", func(t *testing.T) {
		f := setupRuleAuthorDirectOracleFixture(t)
		ctx := context.Background()
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)

		ag, agIdent, _ := f.newAuthoringAgent(t, "bd-msg-lease", []string{"trigger.create", "rule.author_direct"})
		ceiling, _, err := f.srv.authzService.SourceEffectCeiling(ctx, agIdent)
		require.NoError(t, err)

		msgPayload, err := json.Marshal(map[string]any{
			"agentId": f.targetAgent.ID,
			"message": "lease lost",
		})
		require.NoError(t, err)

		var bdCalls atomic.Int32
		req := hubfire.FireRequest{
			ProjectID: f.projectID,
			Authority: hubfire.RecordedAuthority{
				Attribution: store.InitiatorAttribution{
					AttributionVersion:      1,
					AuthorizationRevision:   1,
					InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
					InitiatorPrincipalID:    ag.ID,
					InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
				},
				Ceiling:        ceiling,
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   uuid.NewString(),
				FireID:         uuid.NewString(),
			},
			ActionType: store.TriggerActionMessage,
			Payload:    string(msgPayload),
			Event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  f.projectID,
				SourceKind: store.TriggerSourceKindWebhook,
				SourceID:   f.endpoint.ID,
				Type:       "webhook.received",
				ReceivedAt: time.Now().UTC(),
				Trigger: &hubfire.FireTriggerRef{
					ID:                    uuid.NewString(),
					Name:                  "bd-msg-lease-trig",
					HasSystemOne:          true,
					RuleProposalsSnapshot: true,
				},
			},
			FireAt: time.Now().UTC(),
			BeforeDelivery: func(context.Context) error {
				bdCalls.Add(1)
				return errors.New("lease lost")
			},
		}

		out := serverTriggerCore{srv: f.srv}.Fire(ctx, req)
		assert.Equal(t, hubfire.FireStatusLeaseLost, out.Status, "BeforeDelivery error must stay FireStatusLeaseLost, not refused")
		assert.Equal(t, int32(1), bdCalls.Load())
	})

	t.Run("exec_non_message_revoked_before_delivery_marker_never_written", func(t *testing.T) {
		f := setupRuleAuthorDirectOracleFixture(t)
		ctx := context.Background()
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)

		broker := &store.RuntimeBroker{
			ID:     tid("rad-bd-exec-broker"),
			Name:   "rad-bd-exec-broker",
			Slug:   "rad-bd-exec-broker",
			Status: store.BrokerStatusOnline,
		}
		require.NoError(t, f.store.CreateRuntimeBroker(ctx, broker))
		execTarget := &store.Agent{
			ID:              tid("rad-bd-exec-target"),
			Slug:            "rad-bd-exec-target",
			Name:            "RAD BD Exec Target",
			ProjectID:       f.projectID,
			OwnerID:         f.owner.ID,
			RuntimeBrokerID: broker.ID,
			Phase:           string(state.PhaseRunning),
		}
		require.NoError(t, f.store.CreateAgent(ctx, execTarget))

		ag, agIdent, bindingID := f.newAuthoringAgent(t, "bd-exec-rev", []string{"trigger.create", "rule.author_direct"})
		ceiling, _, err := f.srv.authzService.SourceEffectCeiling(ctx, agIdent)
		require.NoError(t, err)

		execPayload, err := json.Marshal(map[string]any{
			"agentId": execTarget.ID,
			"command": []string{"echo", "bd-exec"},
		})
		require.NoError(t, err)

		fireID := uuid.NewString()
		var bdCalls atomic.Int32
		req := hubfire.FireRequest{
			ProjectID: f.projectID,
			Authority: hubfire.RecordedAuthority{
				Attribution: store.InitiatorAttribution{
					AttributionVersion:      1,
					AuthorizationRevision:   1,
					InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
					InitiatorPrincipalID:    ag.ID,
					InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
				},
				Ceiling:        ceiling,
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   uuid.NewString(),
				FireID:         fireID,
			},
			ActionType: store.TriggerActionExec,
			Payload:    string(execPayload),
			Event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  f.projectID,
				SourceKind: store.TriggerSourceKindWebhook,
				SourceID:   f.endpoint.ID,
				Type:       "webhook.received",
				Attributes: map[string]string{"delivery": "del-bd-exec-1"},
				ReceivedAt: time.Now().UTC(),
				Trigger: &hubfire.FireTriggerRef{
					ID:                    uuid.NewString(),
					Name:                  "bd-exec-trig",
					HasSystemOne:          true,
					RuleProposalsSnapshot: true,
				},
			},
			FireAt: time.Now().UTC(),
			BeforeFire: func(bfCtx context.Context) (string, error) {
				return "", f.store.DeleteRoleBinding(bfCtx, bindingID)
			},
			BeforeDelivery: func(context.Context) error {
				bdCalls.Add(1)
				return nil
			},
		}

		out := serverTriggerCore{srv: f.srv}.Fire(ctx, req)
		assert.Equal(t, hubfire.FireStatusRefused, out.Status, "revoked exec must refuse before BeforeDelivery (err=%q)", out.Error)
		assert.Equal(t, trigger.ErrFireRecordedAuthorityRefused, out.Error)
		assert.Equal(t, int32(0), bdCalls.Load(), "BeforeDelivery marker must NOT be written for non-message refusal")
		runs, lErr := f.store.ListScheduledExecRunsByFire(ctx, []string{fireID})
		require.NoError(t, lErr)
		assert.Empty(t, runs)
	})

	t.Run("exec_non_message_holder_lease_lost_distinct_from_refused", func(t *testing.T) {
		f := setupRuleAuthorDirectOracleFixture(t)
		ctx := context.Background()
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)

		broker := &store.RuntimeBroker{
			ID:     tid("rad-bd-exec-lease-broker"),
			Name:   "rad-bd-exec-lease-broker",
			Slug:   "rad-bd-exec-lease-broker",
			Status: store.BrokerStatusOnline,
		}
		require.NoError(t, f.store.CreateRuntimeBroker(ctx, broker))
		execTarget := &store.Agent{
			ID:              tid("rad-bd-exec-lease-target"),
			Slug:            "rad-bd-exec-lease-target",
			Name:            "RAD BD Exec Lease Target",
			ProjectID:       f.projectID,
			OwnerID:         f.owner.ID,
			RuntimeBrokerID: broker.ID,
			Phase:           string(state.PhaseRunning),
		}
		require.NoError(t, f.store.CreateAgent(ctx, execTarget))

		ag, agIdent, _ := f.newAuthoringAgent(t, "bd-exec-lease", []string{"trigger.create", "rule.author_direct"})
		ceiling, _, err := f.srv.authzService.SourceEffectCeiling(ctx, agIdent)
		require.NoError(t, err)

		execPayload, err := json.Marshal(map[string]any{
			"agentId": execTarget.ID,
			"command": []string{"echo", "bd-exec-lease"},
		})
		require.NoError(t, err)

		fireID := uuid.NewString()
		var bdCalls atomic.Int32
		req := hubfire.FireRequest{
			ProjectID: f.projectID,
			Authority: hubfire.RecordedAuthority{
				Attribution: store.InitiatorAttribution{
					AttributionVersion:      1,
					AuthorizationRevision:   1,
					InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
					InitiatorPrincipalID:    ag.ID,
					InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
				},
				Ceiling:        ceiling,
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   uuid.NewString(),
				FireID:         fireID,
			},
			ActionType: store.TriggerActionExec,
			Payload:    string(execPayload),
			Event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  f.projectID,
				SourceKind: store.TriggerSourceKindWebhook,
				SourceID:   f.endpoint.ID,
				Type:       "webhook.received",
				Attributes: map[string]string{"delivery": "del-bd-exec-lease-1"},
				ReceivedAt: time.Now().UTC(),
				Trigger: &hubfire.FireTriggerRef{
					ID:                    uuid.NewString(),
					Name:                  "bd-exec-lease-trig",
					HasSystemOne:          true,
					RuleProposalsSnapshot: true,
				},
			},
			FireAt: time.Now().UTC(),
			BeforeDelivery: func(context.Context) error {
				bdCalls.Add(1)
				return errors.New("lease lost")
			},
		}

		out := serverTriggerCore{srv: f.srv}.Fire(ctx, req)
		assert.Equal(t, hubfire.FireStatusLeaseLost, out.Status, "BeforeDelivery error on exec must stay FireStatusLeaseLost")
		assert.Equal(t, int32(1), bdCalls.Load())
		runs, lErr := f.store.ListScheduledExecRunsByFire(ctx, []string{fireID})
		require.NoError(t, lErr)
		assert.Empty(t, runs)
	})
}

// TestRuleAuthorDirect_Oracle_TriggerPersistedRow_M3M6AndBeforeDelivery pins
// sec I-1 / m3 / m6 now that DefinitionKindTrigger fires persist internal
// Option A store.Message rows (ptone/scion#10417):
//  1. BeforeDelivery runs strictly before CreateMessage on the held-row path
//     (CAS failure => FireStatusLeaseLost, zero store.Message rows persisted).
//  2. Inside withSyncAutoWakeHook, a post-auto-wake System One authority
//     refusal runs BEFORE persisting/holding a new row when Conduit is off
//     (m3: zero rows persisted on stillInit refusal) AND marks an already-
//     persisted storeMsg failed when Conduit is on (m6).
func TestRuleAuthorDirect_Oracle_TriggerPersistedRow_M3M6AndBeforeDelivery(t *testing.T) {
	enableExtraExperiments := func(t *testing.T, srv *Server, names ...string) {
		t.Helper()
		want := make(map[string]bool, len(names))
		for _, n := range names {
			want[n] = true
		}
		var active []experiments.Experiment
		for _, e := range srv.experiments.All() {
			if want[e.Name] {
				e.Default = true
			}
			active = append(active, e)
		}
		reg, err := experiments.NewRegistry(active, nil)
		require.NoError(t, err)
		srv.experiments = reg
	}

	t.Run("before_delivery_failure_persists_zero_rows", func(t *testing.T) {
		f := setupRuleAuthorDirectOracleFixture(t)
		ctx := context.Background()
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)
		enableExtraExperiments(t, f.srv, conduitExperiment, experiments.ConduitDeliver)
		f.srv.conduit.Store(&conduitRuntime{router: &router.Router{}})
		t.Cleanup(func() { f.srv.conduit.Store(nil) })
		require.True(t, f.srv.conduitDeliverEnabled())

		ag, agIdent, _ := f.newAuthoringAgent(t, "m3-bd", []string{"trigger.create", "rule.author_direct"})
		ceiling, _, err := f.srv.authzService.SourceEffectCeiling(ctx, agIdent)
		require.NoError(t, err)

		payloadBytes, err := json.Marshal(MessageEventPayload{
			AgentID: f.targetAgent.ID,
			Message: "should not persist on lease lost",
		})
		require.NoError(t, err)
		fireID := uuid.NewString()
		var bdCalls atomic.Int32
		req := hubfire.FireRequest{
			ProjectID: f.projectID,
			Payload:   string(payloadBytes),
			Authority: hubfire.RecordedAuthority{
				Attribution: store.InitiatorAttribution{
					AttributionVersion:      1,
					AuthorizationRevision:   1,
					InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
					InitiatorPrincipalID:    ag.ID,
					InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
				},
				Ceiling:        ceiling,
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   uuid.NewString(),
				FireID:         fireID,
			},
			Event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  f.projectID,
				SourceKind: store.TriggerSourceKindWebhook,
				SourceID:   f.endpoint.ID,
				Type:       "webhook.received",
				Trigger: &hubfire.FireTriggerRef{
					ID:                    uuid.NewString(),
					Name:                  "m3-bd-trig",
					HasSystemOne:          true,
					RuleProposalsSnapshot: true,
				},
			},
			BeforeDelivery: func(context.Context) error {
				bdCalls.Add(1)
				return errors.New("lease lost")
			},
		}
		out, err := f.srv.deliverMessageAction(ctx, req, &messageAuthorized{
			agent:   f.targetAgent,
			payload: MessageEventPayload{AgentID: f.targetAgent.ID, Message: "should not persist on lease lost"},
		})
		require.NoError(t, err)
		assert.Equal(t, hubfire.FireStatusLeaseLost, out.Status)
		assert.Equal(t, int32(1), bdCalls.Load())

		msgs, lErr := f.store.ListMessages(ctx, store.MessageFilter{
			RecipientID: f.targetAgent.ID,
			Channel:     reservedTriggerChannel,
		}, store.ListOptions{Limit: 10})
		require.NoError(t, lErr)
		assert.Empty(t, msgs.Items, "BeforeDelivery failure must persist zero trigger message rows")
	})

	t.Run("m6_post_autowake_refusal_marks_persisted_trigger_row_failed", func(t *testing.T) {
		f := setupRuleAuthorDirectOracleFixture(t)
		ctx := context.Background()
		setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, true)
		enableExtraExperiments(t, f.srv, experiments.IdleSuspend, conduitExperiment, experiments.ConduitDeliver)
		f.srv.conduit.Store(&conduitRuntime{router: &router.Router{}})
		t.Cleanup(func() { f.srv.conduit.Store(nil) })
		require.True(t, f.srv.conduitDeliverEnabled())

		broker := &store.RuntimeBroker{
			ID:     tid("rad-m6-aw-broker"),
			Name:   "rad-m6-aw-broker",
			Slug:   "rad-m6-aw-broker",
			Status: store.BrokerStatusOnline,
		}
		require.NoError(t, f.store.CreateRuntimeBroker(ctx, broker))
		f.targetAgent.RuntimeBrokerID = broker.ID
		require.NoError(t, f.store.UpdateAgent(ctx, f.targetAgent))

		ag, agIdent, _ := f.newAuthoringAgent(t, "m6-aw", []string{"trigger.create", "rule.author_direct"})
		ceiling, _, err := f.srv.authzService.SourceEffectCeiling(ctx, agIdent)
		require.NoError(t, err)

		// First dispatch fails with container-not-running while agent is
		// idle-suspended, entering withSyncAutoWakeHook; during DispatchAgentStart,
		// revoke hub.rule_proposals so the post-auto-wake re-check refuses.
		disp := &syncAutoWakeHookDispatcher{}
		disp.failFirst.Store(true)
		disp.onFirstFail = func() {
			awSuspendFor(t, f.store, f.targetAgent, state.SuspendReasonIdle)
		}
		disp.onStart = func() {
			setRuleAuthorDirectOracleExperiments(t, f.srv, true, true, false)
			enableExtraExperiments(t, f.srv, experiments.IdleSuspend, conduitExperiment, experiments.ConduitDeliver)
			_ = f.store.UpdateAgentStatus(ctx, f.targetAgent.ID, store.AgentStatusUpdate{
				Phase:    string(state.PhaseRunning),
				Activity: string(state.ActivityIdle),
			})
		}
		f.srv.SetDispatcher(disp)

		payloadBytes, err := json.Marshal(MessageEventPayload{
			AgentID: f.targetAgent.ID,
			Message: "m6 post-autowake refused trigger",
		})
		require.NoError(t, err)
		fireID := uuid.NewString()
		req := hubfire.FireRequest{
			ProjectID: f.projectID,
			Payload:   string(payloadBytes),
			Authority: hubfire.RecordedAuthority{
				Attribution: store.InitiatorAttribution{
					AttributionVersion:      1,
					AuthorizationRevision:   1,
					InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
					InitiatorPrincipalID:    ag.ID,
					InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
				},
				Ceiling:        ceiling,
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   uuid.NewString(),
				FireID:         fireID,
			},
			Event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  f.projectID,
				SourceKind: store.TriggerSourceKindWebhook,
				SourceID:   f.endpoint.ID,
				Type:       "webhook.received",
				Trigger: &hubfire.FireTriggerRef{
					ID:                    uuid.NewString(),
					Name:                  "m6-aw-trig",
					HasSystemOne:          true,
					RuleProposalsSnapshot: true,
				},
			},
		}
		out, err := f.srv.deliverMessageAction(ctx, req, &messageAuthorized{
			agent:   f.targetAgent,
			payload: MessageEventPayload{AgentID: f.targetAgent.ID, Message: "m6 post-autowake refused trigger"},
		})
		require.NoError(t, err)
		assert.Equal(t, hubfire.FireStatusRefused, out.Status)
		assert.Equal(t, trigger.ErrFireRecordedAuthorityRefused, out.Error)

		msgs, lErr := f.store.ListMessages(ctx, store.MessageFilter{
			RecipientID: f.targetAgent.ID,
			Channel:     reservedTriggerChannel,
		}, store.ListOptions{Limit: 10})
		require.NoError(t, lErr)
		require.Len(t, msgs.Items, 1)
		assert.Equal(t, store.MessageDispatchFailed, msgs.Items[0].DispatchState, "m6: persisted trigger row must be marked failed on post-autowake authority refusal")
	})
}
