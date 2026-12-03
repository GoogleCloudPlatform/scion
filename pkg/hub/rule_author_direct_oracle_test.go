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
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/egress"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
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
	authzHook := &hubstorefakes.HookStore{Store: srv.authzService.store, Fault: &storeFaultSwitch{}}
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
	srv.authzService.store = authzHook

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
		c, _, err := f.srv.authzService.sourceEffectCeiling(ctx, ident)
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
						_ = f.store.UpdateTriggerStatus(ctx, tr.ID, store.TriggerStatusPaused, store.TriggerStatusReasonNone)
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

			ceiling, _, err := f.srv.authzService.sourceEffectCeiling(ctx, agIdent)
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
	noCreateCeiling, _, err := f.srv.authzService.sourceEffectCeiling(context.Background(), agNoCreatePatchIdent)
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
	require.NoError(t, f.store.UpdateTrigger(context.Background(), s1ForUpdateOnly, store.TriggerFieldMask{SourceID: true}, 1, true, nil))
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
	ceiling, _, err := f.srv.authzService.sourceEffectCeiling(ctx, agHolderIdent)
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
	ceiling, _, err := f.srv.authzService.sourceEffectCeiling(ctx, agIdent)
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
		ceiling, _, err := f.srv.authzService.sourceEffectCeiling(ctx, agIdent)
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
		ceiling, _, err := f.srv.authzService.sourceEffectCeiling(ctx, agIdent)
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
