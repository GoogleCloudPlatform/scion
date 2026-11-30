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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type instDefaultRoleFixture struct {
	*schedFire
	endpoint *store.WebhookEndpoint
	client   *mockRuntimeBrokerClient
}

func newInstDefaultRoleFixture(t *testing.T, tag string) *instDefaultRoleFixture {
	t.Helper()
	sf := newSchedFire(t, tag)
	ctx := context.Background()

	// Enable hub.triggers and hub.github_triggers.
	var active []experiments.Experiment
	for _, e := range sf.srv.experimentRegistry().All() {
		if e.Name == experiments.Triggers || e.Name == experiments.GitHubTriggers {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, sf.srv.experimentRegistry().Retired())
	require.NoError(t, err)
	sf.srv.mu.Lock()
	sf.srv.experiments = reg
	sf.srv.mu.Unlock()

	// Install mock broker dispatcher with HomeFiles + installation-only support.
	broker, err := sf.store.GetRuntimeBroker(ctx, sf.broker.ID)
	require.NoError(t, err)
	broker.Capabilities = &store.BrokerCapabilities{HomeFiles: true, GitHubTokenInstallationOnly: true}
	require.NoError(t, sf.store.UpdateRuntimeBroker(ctx, broker))

	client := &mockRuntimeBrokerClient{}
	disp := NewHTTPAgentDispatcherWithClient(sf.store, client, false, slog.Default())
	sf.srv.SetDispatcher(disp)

	// Create a replay-protected scion_v1 webhook endpoint in the fixture project.
	ep := &store.WebhookEndpoint{
		ID:                  uuid.NewString(),
		ProjectID:           sf.proj.ID,
		Name:                "ep-" + tag,
		AuthMode:            store.WebhookAuthModeHMAC,
		SignatureMode:       store.WebhookSignatureModeScionV1,
		ReplayWindowSeconds: 300,
		Status:              store.WebhookEndpointStatusActive,
		CreatedBy:           sf.creator.ID,
		CreatedAt:           time.Now().UTC(),
	}
	require.NoError(t, sf.store.CreateWebhookEndpoint(ctx, ep))

	return &instDefaultRoleFixture{
		schedFire: sf,
		endpoint:  ep,
		client:    client,
	}
}

func (f *instDefaultRoleFixture) creatorIdentity() UserIdentity {
	return NewAuthenticatedUser(f.creator.ID, f.creator.Email, f.creator.DisplayName, f.creator.Role, "web")
}

func (f *instDefaultRoleFixture) creatorAuthCtx() context.Context {
	ident := f.creatorIdentity()
	ctx := contextWithIdentity(context.Background(), ident)
	return contextWithCredentialContext(ctx, credentialContextForIdentity(ident))
}

func (f *instDefaultRoleFixture) uatAuthCtx(t *testing.T, scopes []string) context.Context {
	t.Helper()
	ident := legacyScopedIdentity(f.creatorIdentity(), f.proj.ID, scopes)
	ctx := contextWithIdentity(context.Background(), ident)
	return contextWithCredentialContext(ctx, credentialContextForIdentity(ident))
}

func (f *instDefaultRoleFixture) agentAuthCtx(ag *store.Agent, role AgentRole) context.Context {
	ident := &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: ag.ID},
		ProjectID: ag.ProjectID,
		Scopes:    ScopesForRole(role),
	}}
	ctx := contextWithIdentity(context.Background(), ident)
	return contextWithCredentialContext(ctx, CredentialContext{Kind: CredentialKindAgentJWT})
}

func (f *instDefaultRoleFixture) doTrigger(t *testing.T, authCtx context.Context, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if authCtx != nil {
		req = req.WithContext(authCtx)
	}
	rec := httptest.NewRecorder()
	f.srv.mux.ServeHTTP(rec, req)
	return rec
}

func (f *instDefaultRoleFixture) setHubRoleDefaults(defaultInst, defaultMax string) {
	f.srv.mu.Lock()
	f.srv.config.AgentDefaults.DefaultInstallationAgentRole = defaultInst
	f.srv.config.AgentDefaults.DefaultMaxAgentRole = defaultMax
	f.srv.mu.Unlock()
}

func TestInstallationAgentDefaultRole_LadderMatrix(t *testing.T) {
	f := newInstDefaultRoleFixture(t, "ladder-matrix")
	basePath := "/api/v1/projects/" + f.proj.ID + "/triggers"

	createTrigger := func(t *testing.T, authCtx context.Context, name string, action TriggerActionSpec) (*httptest.ResponseRecorder, TriggerResponse) {
		t.Helper()
		rec := f.doTrigger(t, authCtx, http.MethodPost, basePath, CreateTriggerRequest{
			Name:   name,
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: f.endpoint.ID},
			Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action: action,
		})
		var resp TriggerResponse
		if rec.Code == http.StatusCreated {
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		}
		return rec, resp
	}

	// 1. Omitted agentRole + githubToken: installation -> baseline (installation_default).
	rec, resp := createTrigger(t, f.creatorAuthCtx(), "inst-default", TriggerActionSpec{
		Type:        store.TriggerActionDispatchAgent,
		Template:    "developer",
		Task:        "triage",
		GithubToken: DispatchAgentGitHubTokenInstallation,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, string(AgentRoleBaseline), resp.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, resp.Action.AgentRoleSource)

	// 2. Client-supplied agentRoleSource spoof on omitted role is ignored.
	rec, resp = createTrigger(t, f.creatorAuthCtx(), "inst-spoof-source", TriggerActionSpec{
		Type:            store.TriggerActionDispatchAgent,
		Template:        "developer",
		Task:            "triage",
		GithubToken:     DispatchAgentGitHubTokenInstallation,
		AgentRoleSource: AgentRoleSourceExplicit,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, string(AgentRoleBaseline), resp.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, resp.Action.AgentRoleSource)

	// 3. Omitted agentRole + githubToken: user_preferred -> unchanged general ladder (full, ladder).
	rec, resp = createTrigger(t, f.creatorAuthCtx(), "user-pref-default", TriggerActionSpec{
		Type:        store.TriggerActionDispatchAgent,
		Template:    "developer",
		Task:        "triage",
		GithubToken: DispatchAgentGitHubTokenUserPreferred,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, string(AgentRoleFull), resp.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceLadder, resp.Action.AgentRoleSource)

	// 4. Hub default_installation_agent_role = readonly -> readonly (installation_default).
	f.setHubRoleDefaults(string(AgentRoleReadOnly), "")
	rec, resp = createTrigger(t, f.creatorAuthCtx(), "inst-hub-default", TriggerActionSpec{
		Type:        store.TriggerActionDispatchAgent,
		Template:    "developer",
		Task:        "triage",
		GithubToken: DispatchAgentGitHubTokenInstallation,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, string(AgentRoleReadOnly), resp.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, resp.Action.AgentRoleSource)

	// 5. Project annotation overrides hub default (project=baseline, hub=readonly -> baseline).
	f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, string(AgentRoleBaseline))
	rec, resp = createTrigger(t, f.creatorAuthCtx(), "inst-proj-overrides-hub", TriggerActionSpec{
		Type:        store.TriggerActionDispatchAgent,
		Template:    "developer",
		Task:        "triage",
		GithubToken: DispatchAgentGitHubTokenInstallation,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, string(AgentRoleBaseline), resp.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, resp.Action.AgentRoleSource)

	// 6. Ceiling monotonicity: project default-installation-agent-role=full capped by max-agent-role=baseline.
	f.setHubRoleDefaults("", "")
	f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, string(AgentRoleFull))
	f.setProjectAnnotation(t, projectSettingMaxAgentRole, string(AgentRoleBaseline))
	rec, resp = createTrigger(t, f.creatorAuthCtx(), "inst-capped-by-proj-max", TriggerActionSpec{
		Type:        store.TriggerActionDispatchAgent,
		Template:    "developer",
		Task:        "triage",
		GithubToken: DispatchAgentGitHubTokenInstallation,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, string(AgentRoleBaseline), resp.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, resp.Action.AgentRoleSource)

	// 7. Explicit agentRole: full above project max (baseline) is refused (403).
	rec, _ = createTrigger(t, f.creatorAuthCtx(), "inst-explicit-above-max", TriggerActionSpec{
		Type:        store.TriggerActionDispatchAgent,
		Template:    "developer",
		Task:        "triage",
		GithubToken: DispatchAgentGitHubTokenInstallation,
		AgentRole:   string(AgentRoleFull),
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// 8. Hub default_max_agent_role caps installation default even when project max is unset.
	f.setProjectAnnotation(t, projectSettingMaxAgentRole, "")
	f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, string(AgentRoleFull))
	f.setHubRoleDefaults("", string(AgentRoleReadOnly))
	rec, resp = createTrigger(t, f.creatorAuthCtx(), "inst-capped-by-hub-max", TriggerActionSpec{
		Type:        store.TriggerActionDispatchAgent,
		Template:    "developer",
		Task:        "triage",
		GithubToken: DispatchAgentGitHubTokenInstallation,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, string(AgentRoleReadOnly), resp.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, resp.Action.AgentRoleSource)

	// 9. Explicit agentRole: full within ceiling is honoured and visible.
	f.setHubRoleDefaults("", "")
	f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, "")
	rec, resp = createTrigger(t, f.creatorAuthCtx(), "inst-explicit-full", TriggerActionSpec{
		Type:        store.TriggerActionDispatchAgent,
		Template:    "developer",
		Task:        "triage",
		GithubToken: DispatchAgentGitHubTokenInstallation,
		AgentRole:   string(AgentRoleFull),
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, string(AgentRoleFull), resp.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceExplicit, resp.Action.AgentRoleSource)

	// 10. Author UAT hop ceiling (readonly only) caps omitted installation default down to readonly,
	// and refuses explicit agentRole: baseline above ceiling.
	readonlyTriggerScopes := append([]string{"trigger:create", "webhook_endpoint:read"}, minimalSelectors(t)...)
	uatCtx := f.uatAuthCtx(t, readonlyTriggerScopes)
	rec, resp = createTrigger(t, uatCtx, "inst-uat-capped", TriggerActionSpec{
		Type:        store.TriggerActionDispatchAgent,
		Template:    "developer",
		Task:        "triage",
		GithubToken: DispatchAgentGitHubTokenInstallation,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, string(AgentRoleReadOnly), resp.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, resp.Action.AgentRoleSource)

	rec, _ = createTrigger(t, uatCtx, "inst-uat-explicit-refused", TriggerActionSpec{
		Type:        store.TriggerActionDispatchAgent,
		Template:    "developer",
		Task:        "triage",
		GithubToken: DispatchAgentGitHubTokenInstallation,
		AgentRole:   string(AgentRoleBaseline),
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// 11. noAuth -> none (explicit).
	rec, resp = createTrigger(t, f.creatorAuthCtx(), "inst-noauth", TriggerActionSpec{
		Type:        store.TriggerActionDispatchAgent,
		Template:    "developer",
		Task:        "triage",
		GithubToken: DispatchAgentGitHubTokenInstallation,
		NoAuth:      true,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, string(AgentRoleNone), resp.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceExplicit, resp.Action.AgentRoleSource)

	// 12. Schedules still refuse githubToken, agentRole, and agentRoleSource.
	assert.Equal(t, "githubToken", unsupportedScheduledDispatchField(DispatchAgentEventPayload{GithubToken: DispatchAgentGitHubTokenInstallation}))
	assert.Equal(t, "agentRole", unsupportedScheduledDispatchField(DispatchAgentEventPayload{AgentRole: string(AgentRoleBaseline)}))
	assert.Equal(t, "agentRoleSource", unsupportedScheduledDispatchField(DispatchAgentEventPayload{AgentRoleSource: AgentRoleSourceInstallationDefault}))
}

func TestInstallationAgentDefaultRole_PatchSemantics(t *testing.T) {
	f := newInstDefaultRoleFixture(t, "patch-semantics")
	basePath := "/api/v1/projects/" + f.proj.ID + "/triggers"

	// Create installation trigger with omitted agentRole -> baseline (installation_default).
	rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, CreateTriggerRequest{
		Name:   "patch-rule",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: f.endpoint.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{
			Type:        store.TriggerActionDispatchAgent,
			Template:    "developer",
			Task:        "initial",
			GithubToken: DispatchAgentGitHubTokenInstallation,
		},
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	require.Equal(t, string(AgentRoleBaseline), created.Action.AgentRole)
	require.Equal(t, AgentRoleSourceInstallationDefault, created.Action.AgentRoleSource)
	rev1 := created.AuthorizationRevision

	// Raise project default to full after authoring.
	f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, string(AgentRoleFull))

	// 1. Metadata-only PATCH (description) keeps baseline + installation_default.
	desc := "updated description"
	rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+created.ID, UpdateTriggerRequest{
		Description: &desc,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var afterDesc TriggerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &afterDesc))
	assert.Equal(t, string(AgentRoleBaseline), afterDesc.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, afterDesc.Action.AgentRoleSource)

	// 2. PATCH task while echoing agentRole: baseline does NOT re-resolve to full and keeps installation_default.
	rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+created.ID, UpdateTriggerRequest{
		Action: &TriggerActionSpec{
			Type:        store.TriggerActionDispatchAgent,
			Template:    "developer",
			Task:        "updated task",
			GithubToken: DispatchAgentGitHubTokenInstallation,
			AgentRole:   string(AgentRoleBaseline),
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var afterTask TriggerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &afterTask))
	assert.Equal(t, string(AgentRoleBaseline), afterTask.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, afterTask.Action.AgentRoleSource)
	assert.Greater(t, afterTask.AuthorizationRevision, rev1)

	// 3. PATCH clearing agentRole re-resolves from current installation ladder (now readonly) with revision bump.
	f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, string(AgentRoleReadOnly))
	revBeforeClear := afterTask.AuthorizationRevision
	rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+created.ID, UpdateTriggerRequest{
		Action: &TriggerActionSpec{
			Type:        store.TriggerActionDispatchAgent,
			Template:    "developer",
			Task:        "updated task",
			GithubToken: DispatchAgentGitHubTokenInstallation,
			AgentRole:   "",
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var afterClear TriggerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &afterClear))
	assert.Equal(t, string(AgentRoleReadOnly), afterClear.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, afterClear.Action.AgentRoleSource)
	assert.Greater(t, afterClear.AuthorizationRevision, revBeforeClear)

	// 4. PATCH changing githubToken -> user_preferred with omitted agentRole re-resolves via general ladder (full, ladder).
	revBeforeTokenSwitch := afterClear.AuthorizationRevision
	rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+created.ID, UpdateTriggerRequest{
		Action: &TriggerActionSpec{
			Type:        store.TriggerActionDispatchAgent,
			Template:    "developer",
			Task:        "updated task",
			GithubToken: DispatchAgentGitHubTokenUserPreferred,
			AgentRole:   "",
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var afterSwitch TriggerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &afterSwitch))
	assert.Equal(t, string(AgentRoleFull), afterSwitch.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceLadder, afterSwitch.Action.AgentRoleSource)
	assert.Greater(t, afterSwitch.AuthorizationRevision, revBeforeTokenSwitch)

	// 5. One-way coupling (§4.6): changing githubToken back to installation while passing explicit agentRole: full keeps full (explicit).
	rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+created.ID, UpdateTriggerRequest{
		Action: &TriggerActionSpec{
			Type:        store.TriggerActionDispatchAgent,
			Template:    "developer",
			Task:        "updated task",
			GithubToken: DispatchAgentGitHubTokenInstallation,
			AgentRole:   string(AgentRoleFull),
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var afterExplicit TriggerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &afterExplicit))
	assert.Equal(t, string(AgentRoleFull), afterExplicit.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceExplicit, afterExplicit.Action.AgentRoleSource)
}

func TestInstallationAgentDefaultRole_StoredRoleAuthorityAuditReincarnationAndLegacyCompat(t *testing.T) {
	f := newInstDefaultRoleFixture(t, "fire-authority")
	ctx := context.Background()
	basePath := "/api/v1/projects/" + f.proj.ID + "/triggers"

	// Create installation trigger with omitted agentRole -> stored baseline (installation_default).
	rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, CreateTriggerRequest{
		Name:   "fire-rule",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: f.endpoint.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{
			Type:        store.TriggerActionDispatchAgent,
			AgentName:   "inst-dispatched",
			Template:    "developer",
			Task:        "run task",
			GithubToken: DispatchAgentGitHubTokenInstallation,
		},
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	require.Equal(t, string(AgentRoleBaseline), created.Action.AgentRole)

	// Change project default to full AFTER authoring — must NOT affect the stored trigger.
	f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, string(AgentRoleFull))

	tr, err := f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	require.Len(t, tr.Actions, 1)

	action := &dispatchAgentAction{srv: f.srv}
	fireID := uuid.NewString()
	fireReq := hubfire.FireRequest{
		ProjectID:  f.proj.ID,
		ActionType: store.TriggerActionDispatchAgent,
		Payload:    tr.Actions[0].Payload,
		Authority: hubfire.RecordedAuthority{
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   tr.ID,
			FireID:         fireID,
			Revision:       tr.AuthorizationRevision,
			Attribution:    tr.InitiatorAttribution,
			Ceiling:        tr.AuthorityCeiling,
		},
		Event: &hubfire.FireEvent{
			ID:         uuid.NewString(),
			ProjectID:  f.proj.ID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   f.endpoint.ID,
			Type:       "webhook.received",
			Subject:    "s1",
			ReceivedAt: time.Now().UTC(),
			Attributes: map[string]string{"signature_mode": store.WebhookSignatureModeScionV1, "delivery": "d1"},
			Trigger: &hubfire.FireTriggerRef{
				ID:          tr.ID,
				Name:        tr.Name,
				SubjectMode: store.TriggerSubjectModeNew,
			},
		},
		FireAt: time.Now().UTC(),
	}
	fireAuth := FireAuthority{
		Recorded:      fireReq.Authority,
		PrincipalKind: store.DelegationPrincipalUser,
		PrincipalID:   f.creator.ID,
		Revision:      tr.AuthorizationRevision,
	}
	authorized, refusal, err := action.Authorize(ctx, fireReq, fireAuth, f.creatorIdentity())
	require.NoError(t, err)
	require.Nil(t, refusal)

	outcome, err := action.Fire(ctx, fireReq, authorized)
	require.NoError(t, err)
	require.Equal(t, hubfire.FireStatusFired, outcome.Status)
	require.NotEmpty(t, outcome.TargetAgentID)

	// 1. Dispatched agent received stored baseline role, NOT live project default (full).
	dispatched, err := f.store.GetAgent(ctx, outcome.TargetAgentID)
	require.NoError(t, err)
	require.NotNil(t, dispatched.AppliedConfig)
	assert.Equal(t, string(AgentRoleBaseline), dispatched.AppliedConfig.AgentRole)
	assert.Equal(t, DispatchAgentGitHubTokenInstallation, dispatched.AppliedConfig.GitHubTokenPreference)

	// 2. Audit carries agent_role, agent_role_source, github_token_preference, and no tokens.
	audits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: mutationTypeAgentDelegation,
		TargetID:     dispatched.ID,
	})
	require.NoError(t, err)
	require.NotEmpty(t, audits)
	var summary map[string]any
	require.NoError(t, json.Unmarshal([]byte(audits[0].AfterSummary), &summary))
	assert.Equal(t, DispatchAgentGitHubTokenInstallation, summary["github_token_preference"])
	assert.Equal(t, string(AgentRoleBaseline), summary["agent_role"])
	assert.Equal(t, AgentRoleSourceInstallationDefault, summary["agent_role_source"])
	assert.NotContains(t, audits[0].AfterSummary, "ghp_")
	assert.NotContains(t, audits[0].AfterSummary, "ghs_")

	// 3. Reincarnation preserves baseline even while project default is full.
	proj, err := f.store.GetProject(ctx, f.proj.ID)
	require.NoError(t, err)
	freshCfg, _, err := f.srv.buildPatchedAppliedConfig(ctx, dispatched, proj, nil, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, string(AgentRoleBaseline), freshCfg.AgentRole)
	assert.Equal(t, DispatchAgentGitHubTokenInstallation, freshCfg.GitHubTokenPreference)

	// 4. Legacy pre-migration compat at fire (§4.1): empty agentRole with githubToken: installation
	// resolves via the installation ladder (baseline when project default unset), NOT general ladder (full).
	f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, "")
	f.setProjectAnnotation(t, projectSettingDefaultAgentRole, string(AgentRoleFull))
	legacyPayload, err := json.Marshal(DispatchAgentEventPayload{
		AgentName:   "legacy-inst-agent",
		Template:    "developer",
		Task:        "legacy task",
		GithubToken: DispatchAgentGitHubTokenInstallation,
		AgentRole:   "",
	})
	require.NoError(t, err)
	legacyReq := fireReq
	legacyReq.Payload = string(legacyPayload)
	legacyReq.Authority.FireID = uuid.NewString()
	beforeFallbackCount := f.srv.TriggerInstallationRoleFallbackCount()
	legacyAuthz, legacyRefusal, err := action.Authorize(ctx, legacyReq, fireAuth, f.creatorIdentity())
	require.NoError(t, err)
	require.Nil(t, legacyRefusal)
	daLegacy, ok := legacyAuthz.(*dispatchAgentAuthorized)
	require.True(t, ok)
	assert.Equal(t, AgentRoleBaseline, daLegacy.resolvedRole.preCapRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, daLegacy.roleSource)
	assert.Equal(t, beforeFallbackCount+1, f.srv.TriggerInstallationRoleFallbackCount(),
		"fire-time fallback counter must increment once per empty-role installation fallback")
}

func TestInstallationAgentDefaultRole_EscalationClosedSet(t *testing.T) {
	f := newInstDefaultRoleFixture(t, "escalation-closed")
	ctx := context.Background()

	// Create a baseline installation agent in the project.
	instAgent := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "baseline-inst-agent",
		Name:      "baseline-inst-agent",
		ProjectID: f.proj.ID,
		Phase:     string(state.PhaseRunning),
		CreatedBy: f.creator.ID,
		OwnerID:   f.creator.ID,
		Ancestry:  []string{f.creator.ID},
		AppliedConfig: &store.AgentAppliedConfig{
			AgentRole:             string(AgentRoleBaseline),
			GitHubTokenPreference: DispatchAgentGitHubTokenInstallation,
		},
	}
	require.NoError(t, f.store.CreateAgent(ctx, instAgent))
	require.NoError(t, f.store.CreateDelegationEdge(ctx, &store.DelegationEdge{
		ID:            uuid.NewString(),
		DelegatorType: store.DelegationPrincipalUser,
		DelegatorID:   f.creator.ID,
		DelegateType:  store.DelegationPrincipalAgent,
		DelegateID:    instAgent.ID,
		ScopeType:     store.RoleScopeProject,
		ScopeID:       f.proj.ID,
		Role:          string(AgentRoleBaseline),
		Active:        true,
	}))

	// Even with a custom role granting trigger.create (modeling rules.author_direct),
	// baseline installation agent cannot create agents or author dispatch_agent/exec triggers.
	customRole := &store.RoleDefinition{
		ID:          uuid.NewString(),
		Name:        "custom-direct-author",
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"trigger.create", "trigger.read", "webhook_endpoint.read"},
	}
	require.NoError(t, f.store.CreateRoleDefinition(ctx, customRole))
	require.NoError(t, f.store.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		PrincipalType:    store.DelegationPrincipalAgent,
		PrincipalID:      instAgent.ID,
		RoleDefinitionID: customRole.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.proj.ID,
		CreatedBy:        f.creator.ID,
	}))

	agCtx := f.agentAuthCtx(instAgent, AgentRoleBaseline)
	agIdent := GetIdentityFromContext(agCtx)
	require.NotNil(t, agIdent)

	// 1. Cannot create agents (ScopeAgentCreate is full-only).
	denial := f.srv.authorizeAgentCreateDecision(agCtx, agIdent, f.proj.ID)
	require.NotNil(t, denial, "baseline agent must not be allowed to create agents")
	assert.Equal(t, http.StatusForbidden, denial.status)

	// 2. Cannot directly author dispatch_agent trigger (even with trigger.create custom role).
	basePath := "/api/v1/projects/" + f.proj.ID + "/triggers"
	rec := f.doTrigger(t, agCtx, http.MethodPost, basePath, CreateTriggerRequest{
		Name:   "agent-dispatch-attempt",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: f.endpoint.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{
			Type:        store.TriggerActionDispatchAgent,
			Template:    "developer",
			Task:        "escalate",
			GithubToken: DispatchAgentGitHubTokenInstallation,
		},
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// 3. Cannot directly author exec trigger (lacks agent.attach).
	rec = f.doTrigger(t, agCtx, http.MethodPost, basePath, CreateTriggerRequest{
		Name:   "agent-exec-attempt",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: f.endpoint.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{
			Type:    store.TriggerActionExec,
			AgentID: instAgent.ID,
			Command: []string{"echo", "hi"},
		},
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// 4. Installation token preference is sticky: agent cannot obtain user PAT.
	usesInst, err := f.srv.agentHasInstallationGitHubTokenPreference(ctx, instAgent.ID)
	require.NoError(t, err)
	assert.True(t, usesInst, "installation agent must remain bound to installation token preference")
}

type triggerBackfillConflictStore struct {
	store.Store
	fault      *storeFaultSwitch
	conflictID string
}

func (w *triggerBackfillConflictStore) UpdateTrigger(
	ctx context.Context,
	tr *store.Trigger,
	fields store.TriggerFieldMask,
	prevRevision int,
	prevRevisionKnown bool,
	attribution *store.InitiatorAttribution,
) error {
	if w.fault.Active() && tr != nil && tr.ID == w.conflictID {
		return store.ErrRevisionConflict
	}
	return w.Store.UpdateTrigger(ctx, tr, fields, prevRevision, prevRevisionKnown, attribution)
}

func TestInstallationAgentDefaultRole_StartupBackfill(t *testing.T) {
	srv, s, faultStore, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *triggerBackfillConflictStore {
		return &triggerBackfillConflictStore{Store: inner, fault: f}
	})
	ctx := context.Background()

	proj := &store.Project{ID: uuid.NewString(), Name: "bf-proj", Slug: "bf-" + uuid.NewString()[:8]}
	require.NoError(t, s.CreateProject(ctx, proj))
	user := &store.User{
		ID:          uuid.NewString(),
		Email:       "bf-user@example.com",
		DisplayName: "BF User",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Created:     time.Now().UTC(),
	}
	require.NoError(t, s.CreateUser(ctx, user))

	// Parent agent with readonly role for agent-principal cap test.
	parentAgent := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "bf-parent-ro",
		Name:      "bf-parent-ro",
		ProjectID: proj.ID,
		Phase:     string(state.PhaseRunning),
		CreatedBy: user.ID,
		OwnerID:   user.ID,
		Ancestry:  []string{user.ID},
		AppliedConfig: &store.AgentAppliedConfig{
			AgentRole: string(AgentRoleReadOnly),
		},
	}
	require.NoError(t, s.CreateAgent(ctx, parentAgent))

	mustMarshal := func(p DispatchAgentEventPayload) string {
		b, err := json.Marshal(p)
		require.NoError(t, err)
		return string(b)
	}

	userAttr := func(rev int) store.InitiatorAttribution {
		return store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    user.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   rev,
		}
	}

	// 1. GitHub source with empty githubToken (treated as installation) + empty agentRole -> baseline.
	trGHEmptyToken := &store.Trigger{
		ID:                   uuid.NewString(),
		ProjectID:            proj.ID,
		Name:                 "gh-empty-token",
		SourceKind:           store.TriggerSourceKindGitHub,
		MatchTypes:           []string{"github.pull_request.opened"},
		Actions:              []store.TriggerAction{{Type: store.TriggerActionDispatchAgent, Payload: mustMarshal(DispatchAgentEventPayload{Template: "dev", Task: "t"})}},
		SubjectMode:          store.TriggerSubjectModeNew,
		Status:               store.TriggerStatusActive,
		CreatedBy:            user.ID,
		CreatedAt:            time.Now().UTC(),
		InitiatorAttribution: userAttr(7),
		AuthorityCeiling:     store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, s.CreateTrigger(ctx, trGHEmptyToken))

	// 2. Multi-action array: action[0]=message (untouched), action[1]=installation dispatch_agent (backfilled), action[2]=explicit full (untouched).
	trMulti := &store.Trigger{
		ID:         uuid.NewString(),
		ProjectID:  proj.ID,
		Name:       "multi-action",
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   uuid.NewString(),
		MatchTypes: []string{"webhook.received"},
		Actions: []store.TriggerAction{
			{Type: store.TriggerActionMessage, Payload: `{"message":"hi"}`},
			{Type: store.TriggerActionDispatchAgent, Payload: mustMarshal(DispatchAgentEventPayload{Template: "dev", Task: "t1", GithubToken: DispatchAgentGitHubTokenInstallation})},
			{Type: store.TriggerActionDispatchAgent, Payload: mustMarshal(DispatchAgentEventPayload{Template: "dev", Task: "t2", GithubToken: DispatchAgentGitHubTokenInstallation, AgentRole: string(AgentRoleFull)})},
		},
		SubjectMode:          store.TriggerSubjectModeNew,
		Status:               store.TriggerStatusActive,
		CreatedBy:            user.ID,
		CreatedAt:            time.Now().UTC(),
		InitiatorAttribution: userAttr(3),
		AuthorityCeiling:     store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, s.CreateTrigger(ctx, trMulti))

	// 3. Legacy ActionType/ActionPayload (empty Actions slice) -> backfilled.
	trLegacyScalar := &store.Trigger{
		ID:                   uuid.NewString(),
		ProjectID:            proj.ID,
		Name:                 "legacy-scalar",
		SourceKind:           store.TriggerSourceKindGitHub,
		MatchTypes:           []string{"github.issues.opened"},
		ActionType:           store.TriggerActionDispatchAgent,
		ActionPayload:        mustMarshal(DispatchAgentEventPayload{Template: "dev", Task: "legacy"}),
		SubjectMode:          store.TriggerSubjectModeNew,
		Status:               store.TriggerStatusActive,
		CreatedBy:            user.ID,
		CreatedAt:            time.Now().UTC(),
		InitiatorAttribution: userAttr(2),
		AuthorityCeiling:     store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, s.CreateTrigger(ctx, trLegacyScalar))

	// 4. user_preferred trigger -> NOT touched.
	trUserPref := &store.Trigger{
		ID:                   uuid.NewString(),
		ProjectID:            proj.ID,
		Name:                 "user-pref-untouched",
		SourceKind:           store.TriggerSourceKindGitHub,
		MatchTypes:           []string{"github.pull_request.opened"},
		Actions:              []store.TriggerAction{{Type: store.TriggerActionDispatchAgent, Payload: mustMarshal(DispatchAgentEventPayload{Template: "dev", Task: "t", GithubToken: DispatchAgentGitHubTokenUserPreferred})}},
		SubjectMode:          store.TriggerSubjectModeNew,
		Status:               store.TriggerStatusActive,
		CreatedBy:            user.ID,
		CreatedAt:            time.Now().UTC(),
		InitiatorAttribution: userAttr(1),
		AuthorityCeiling:     store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, s.CreateTrigger(ctx, trUserPref))

	// 5. noAuth trigger -> NOT touched.
	trNoAuth := &store.Trigger{
		ID:                   uuid.NewString(),
		ProjectID:            proj.ID,
		Name:                 "noauth-untouched",
		SourceKind:           store.TriggerSourceKindGitHub,
		MatchTypes:           []string{"github.pull_request.opened"},
		Actions:              []store.TriggerAction{{Type: store.TriggerActionDispatchAgent, Payload: mustMarshal(DispatchAgentEventPayload{Template: "dev", Task: "t", GithubToken: DispatchAgentGitHubTokenInstallation, NoAuth: true})}},
		SubjectMode:          store.TriggerSubjectModeNew,
		Status:               store.TriggerStatusActive,
		CreatedBy:            user.ID,
		CreatedAt:            time.Now().UTC(),
		InitiatorAttribution: userAttr(1),
		AuthorityCeiling:     store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, s.CreateTrigger(ctx, trNoAuth))

	// 6. Agent principal with readonly parent role -> capped to readonly.
	trAgentParent := &store.Trigger{
		ID:          uuid.NewString(),
		ProjectID:   proj.ID,
		Name:        "agent-parent-capped",
		SourceKind:  store.TriggerSourceKindGitHub,
		MatchTypes:  []string{"github.pull_request.opened"},
		Actions:     []store.TriggerAction{{Type: store.TriggerActionDispatchAgent, Payload: mustMarshal(DispatchAgentEventPayload{Template: "dev", Task: "t", GithubToken: DispatchAgentGitHubTokenInstallation})}},
		SubjectMode: store.TriggerSubjectModeNew,
		Status:      store.TriggerStatusActive,
		CreatedBy:   parentAgent.ID,
		CreatedAt:   time.Now().UTC(),
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
			InitiatorPrincipalID:    parentAgent.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
			AttributionVersion:      1,
			AuthorizationRevision:   5,
		},
		AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, s.CreateTrigger(ctx, trAgentParent))

	// 7. Recorded bounded AuthorityCeiling allowing only readonly -> capped to readonly.
	readonlyCeiling := store.EffectCeiling{
		Kind:          store.EffectCeilingBounded,
		Version:       permissions.CeilingVersionV1,
		PermissionIDs: []string{"agent.read", "agent.list", "project.read", "message.read", "secret.read", "template.read", "workspace.read"},
	}
	trBoundedCeiling := &store.Trigger{
		ID:                   uuid.NewString(),
		ProjectID:            proj.ID,
		Name:                 "bounded-ceiling-capped",
		SourceKind:           store.TriggerSourceKindGitHub,
		MatchTypes:           []string{"github.pull_request.opened"},
		Actions:              []store.TriggerAction{{Type: store.TriggerActionDispatchAgent, Payload: mustMarshal(DispatchAgentEventPayload{Template: "dev", Task: "t", GithubToken: DispatchAgentGitHubTokenInstallation})}},
		SubjectMode:          store.TriggerSubjectModeNew,
		Status:               store.TriggerStatusActive,
		CreatedBy:            user.ID,
		CreatedAt:            time.Now().UTC(),
		InitiatorAttribution: userAttr(6),
		AuthorityCeiling:     readonlyCeiling,
	}
	require.NoError(t, s.CreateTrigger(ctx, trBoundedCeiling))

	// 8. Concurrent revision conflict on one trigger -> skipped without failing the pass.
	trConflict := &store.Trigger{
		ID:                   uuid.NewString(),
		ProjectID:            proj.ID,
		Name:                 "concurrent-conflict",
		SourceKind:           store.TriggerSourceKindGitHub,
		MatchTypes:           []string{"github.pull_request.opened"},
		Actions:              []store.TriggerAction{{Type: store.TriggerActionDispatchAgent, Payload: mustMarshal(DispatchAgentEventPayload{Template: "dev", Task: "t", GithubToken: DispatchAgentGitHubTokenInstallation})}},
		SubjectMode:          store.TriggerSubjectModeNew,
		Status:               store.TriggerStatusActive,
		CreatedBy:            user.ID,
		CreatedAt:            time.Now().UTC(),
		InitiatorAttribution: userAttr(9),
		AuthorityCeiling:     store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, s.CreateTrigger(ctx, trConflict))
	faultStore.conflictID = trConflict.ID
	fault.Arm()

	res, err := srv.BackfillInstallationTriggerAgentRoles(ctx)
	require.NoError(t, err)
	assert.Equal(t, 8, res.Examined)
	assert.Len(t, res.Updated, 5)
	require.Len(t, res.Skipped, 1)
	assert.Equal(t, trConflict.ID, res.Skipped[0].TriggerID)
	assert.Equal(t, "revision_conflict", res.Skipped[0].Reason)

	// Verify trGHEmptyToken: backfilled to baseline, attribution/ceiling/revision unchanged.
	got1, err := s.GetTrigger(ctx, trGHEmptyToken.ID)
	require.NoError(t, err)
	var p1 DispatchAgentEventPayload
	require.NoError(t, json.Unmarshal([]byte(got1.Actions[0].Payload), &p1))
	assert.Equal(t, string(AgentRoleBaseline), p1.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, p1.AgentRoleSource)
	assert.Equal(t, 7, got1.AuthorizationRevision)
	assert.Equal(t, user.ID, got1.InitiatorPrincipalID)
	assert.Equal(t, store.EffectCeilingPrincipal, got1.AuthorityCeiling.Kind)

	// Verify trMulti: action[1] backfilled, action[2] explicit full untouched.
	got2, err := s.GetTrigger(ctx, trMulti.ID)
	require.NoError(t, err)
	var p2a, p2b DispatchAgentEventPayload
	require.NoError(t, json.Unmarshal([]byte(got2.Actions[1].Payload), &p2a))
	require.NoError(t, json.Unmarshal([]byte(got2.Actions[2].Payload), &p2b))
	assert.Equal(t, string(AgentRoleBaseline), p2a.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, p2a.AgentRoleSource)
	assert.Equal(t, string(AgentRoleFull), p2b.AgentRole)
	assert.Empty(t, p2b.AgentRoleSource)

	// Verify trLegacyScalar: backfilled.
	got3, err := s.GetTrigger(ctx, trLegacyScalar.ID)
	require.NoError(t, err)
	var p3 DispatchAgentEventPayload
	require.NoError(t, json.Unmarshal([]byte(got3.ActionPayload), &p3))
	assert.Equal(t, string(AgentRoleBaseline), p3.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, p3.AgentRoleSource)
	assert.Equal(t, 2, got3.AuthorizationRevision)

	// Verify trUserPref and trNoAuth untouched.
	got4, err := s.GetTrigger(ctx, trUserPref.ID)
	require.NoError(t, err)
	var p4 DispatchAgentEventPayload
	require.NoError(t, json.Unmarshal([]byte(got4.Actions[0].Payload), &p4))
	assert.Empty(t, p4.AgentRole)

	got5, err := s.GetTrigger(ctx, trNoAuth.ID)
	require.NoError(t, err)
	var p5 DispatchAgentEventPayload
	require.NoError(t, json.Unmarshal([]byte(got5.Actions[0].Payload), &p5))
	assert.Empty(t, p5.AgentRole)

	// Verify agent parent role cap and bounded AuthorityCeiling cap -> readonly.
	got6, err := s.GetTrigger(ctx, trAgentParent.ID)
	require.NoError(t, err)
	var p6 DispatchAgentEventPayload
	require.NoError(t, json.Unmarshal([]byte(got6.Actions[0].Payload), &p6))
	assert.Equal(t, string(AgentRoleReadOnly), p6.AgentRole)
	assert.Equal(t, 5, got6.AuthorizationRevision)

	got7, err := s.GetTrigger(ctx, trBoundedCeiling.ID)
	require.NoError(t, err)
	var p7 DispatchAgentEventPayload
	require.NoError(t, json.Unmarshal([]byte(got7.Actions[0].Payload), &p7))
	assert.Equal(t, string(AgentRoleReadOnly), p7.AgentRole)
	assert.Equal(t, 6, got7.AuthorizationRevision)
	assert.Equal(t, store.EffectCeilingBounded, got7.AuthorityCeiling.Kind)

	// Verify system-actor audit record emitted per updated trigger with no tokens.
	// Flush async audit writer before reading.
	require.NoError(t, srv.CloseAuditWriter(ctx))
	audits, _, err := s.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: mutationTypeTriggerInstallationRoleBackfill,
		Limit:        20,
	})
	require.NoError(t, err)
	require.Len(t, audits, 5)
	for _, rec := range audits {
		assert.Equal(t, "system", rec.ActorPrincipalKind)
		assert.Equal(t, "system", rec.ActorPrincipalID)
		assert.Equal(t, "trigger", rec.TargetType)
		assert.NotContains(t, rec.AfterSummary, "ghp_")
		assert.NotContains(t, rec.AfterSummary, "ghs_")
	}

	// Idempotency: clear conflict target and re-run; only trConflict updates, then a third run updates 0.
	faultStore.conflictID = ""
	res2, err := srv.BackfillInstallationTriggerAgentRoles(ctx)
	require.NoError(t, err)
	assert.Len(t, res2.Updated, 1)
	assert.Equal(t, trConflict.ID, res2.Updated[0])

	res3, err := srv.BackfillInstallationTriggerAgentRoles(ctx)
	require.NoError(t, err)
	assert.Empty(t, res3.Updated, "backfill must be idempotent on rerun")
}
