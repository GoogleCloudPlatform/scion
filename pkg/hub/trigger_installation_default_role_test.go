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
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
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

	// Enable hub.triggers, hub.github_triggers, hub.exec_schedules, and hub.conduit.
	var active []experiments.Experiment
	for _, e := range sf.srv.experimentRegistry().All() {
		if e.Name == experiments.Triggers ||
			e.Name == experiments.GitHubTriggers ||
			e.Name == experiments.ExecSchedules ||
			e.Name == "hub.conduit" {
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

	// Grant the fixture creator project-scoped trigger permissions (including
	// trigger.update for PATCH/pause/resume) via a custom role so UAT scope
	// ceilings remain enforced on UAT callers.
	triggerRole := &store.RoleDefinition{
		ID:        uuid.NewString(),
		Name:      "fixture-trigger-author-" + tag,
		ScopeType: store.RoleScopeProject,
		Permissions: []string{
			"trigger.create",
			"trigger.read",
			"trigger.update",
			"trigger.delete",
			"webhook_endpoint.read",
		},
	}
	_, err = sf.store.CreateRoleDefinition(ctx, triggerRole)
	require.NoError(t, err)
	_, err = sf.store.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      sf.creator.ID,
		RoleDefinitionID: triggerRole.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          sf.proj.ID,
		CreatedBy:        store.SystemReconcileCreatedBy,
	})
	require.NoError(t, err)

	// Create a replay-protected scion_v1 webhook endpoint in the fixture project.
	ep := &store.WebhookEndpoint{
		ID:                  uuid.NewString(),
		ProjectID:           sf.proj.ID,
		Name:                "ep-" + tag,
		OwnerPrincipalKind:  store.DelegationPrincipalUser,
		OwnerPrincipalID:    sf.creator.ID,
		OwnerCredentialKind: store.InitiatorCredentialKindSession,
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
	permIDs := permissions.NormalizeLegacyUATScopes(scopes)
	// Include v1-only permission IDs for trigger/webhook scopes that aren't in
	// the legacy UAT scope normalizer.
	for _, sc := range scopes {
		switch sc {
		case "trigger:create":
			permIDs = append(permIDs, "trigger.create")
		case "trigger:update":
			permIDs = append(permIDs, "trigger.update")
		case "trigger:read":
			permIDs = append(permIDs, "trigger.read")
		case "webhook_endpoint:read":
			permIDs = append(permIDs, "webhook_endpoint.read")
		}
	}
	ident := NewScopedUserIdentityWithCeiling(
		f.creatorIdentity(),
		f.proj.ID,
		scopes,
		uuid.NewString(),
		permissions.FrozenPermissionCeiling{
			Version:       permissions.CeilingVersionV1,
			PermissionIDs: sortedUniqueIDs(permIDs),
		},
	)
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

func (f *instDefaultRoleFixture) setProjectAnnotation(t *testing.T, key, value string) {
	t.Helper()
	ctx := context.Background()
	proj, err := f.store.GetProject(ctx, f.proj.ID)
	require.NoError(t, err)
	if proj.Annotations == nil {
		proj.Annotations = map[string]string{}
	}
	if value == "" {
		delete(proj.Annotations, key)
	} else {
		proj.Annotations[key] = value
	}
	require.NoError(t, f.store.UpdateProject(ctx, proj))
	f.proj = proj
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

	// 10. Author UAT hop ceiling (baseline-only bounded ceiling: in roleFitsCeiling,
	// baseline's extra scopes over readonly are in selfOperationSet/ceilingOptionalRoleScopes,
	// so the bounded-ceiling step boundary is full -> baseline) caps omitted installation
	// default (configured to full) down to baseline, and refuses explicit agentRole: full.
	f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, string(AgentRoleFull))
	readonlyTriggerScopes := append([]string{"trigger:create", "webhook_endpoint:read"}, minimalSelectors(t)...)
	readonlyPerms := append(
		agentScopeCoverage(ScopesForRole(AgentRoleReadOnly)),
		"agent.create",
		"trigger.create",
		"webhook_endpoint.read",
	)
	uatIdent := NewScopedUserIdentityWithCeiling(
		f.creatorIdentity(),
		f.proj.ID,
		readonlyTriggerScopes,
		uuid.NewString(),
		permissions.FrozenPermissionCeiling{
			Version:       permissions.CeilingVersionV1,
			PermissionIDs: sortedUniqueIDs(readonlyPerms),
		},
	)
	uatCtx := contextWithIdentity(context.Background(), uatIdent)
	uatCtx = contextWithCredentialContext(uatCtx, credentialContextForIdentity(uatIdent))
	rec, resp = createTrigger(t, uatCtx, "inst-uat-capped", TriggerActionSpec{
		Type:        store.TriggerActionDispatchAgent,
		Template:    "developer",
		Task:        "triage",
		GithubToken: DispatchAgentGitHubTokenInstallation,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, string(AgentRoleBaseline), resp.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, resp.Action.AgentRoleSource)

	rec, _ = createTrigger(t, uatCtx, "inst-uat-explicit-refused", TriggerActionSpec{
		Type:        store.TriggerActionDispatchAgent,
		Template:    "developer",
		Task:        "triage",
		GithubToken: DispatchAgentGitHubTokenInstallation,
		AgentRole:   string(AgentRoleFull),
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, "")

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

	// 13. O5: Agent-principal authoring on the installation ladder exercises minRole(defaultInst, parentRole).
	ctx := context.Background()
	fullParent := &store.Agent{
		ID:            uuid.NewString(),
		Slug:          "ladder-full-parent",
		Name:          "ladder-full-parent",
		ProjectID:     f.proj.ID,
		Phase:         string(state.PhaseRunning),
		CreatedBy:     f.creator.ID,
		OwnerID:       f.creator.ID,
		Ancestry:      []string{f.creator.ID},
		AppliedConfig: &store.AgentAppliedConfig{AgentRole: string(AgentRoleFull)},
	}
	require.NoError(t, f.store.CreateAgent(ctx, fullParent))
	require.NoError(t, f.store.CreateDelegationEdge(ctx, &store.DelegationEdge{
		ID:            uuid.NewString(),
		DelegatorType: store.DelegationPrincipalUser,
		DelegatorID:   f.creator.ID,
		DelegateType:  store.DelegationPrincipalAgent,
		DelegateID:    fullParent.ID,
		ScopeType:     store.RoleScopeProject,
		ScopeID:       f.proj.ID,
		Role:          string(AgentRoleFull),
		Active:        true,
		AuthorityProvenance: store.AuthorityProvenance{
			ProvenanceVersion:    store.ProvenanceVersionV1,
			SourcePrincipalKind:  store.DelegationPrincipalUser,
			SourcePrincipalID:    f.creator.ID,
			SourceCredentialKind: store.SourceCredentialSession,
		},
		EffectCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}))
	agentEP := &store.WebhookEndpoint{
		ID:                  uuid.NewString(),
		ProjectID:           f.proj.ID,
		Name:                "ep-agent-ladder",
		OwnerPrincipalKind:  store.DelegationPrincipalAgent,
		OwnerPrincipalID:    fullParent.ID,
		OwnerCredentialKind: store.InitiatorCredentialKindAgent,
		BoundAgentID:        fullParent.ID,
		AuthMode:            store.WebhookAuthModeHMAC,
		SignatureMode:       store.WebhookSignatureModeScionV1,
		ReplayWindowSeconds: 300,
		Status:              store.WebhookEndpointStatusActive,
		CreatedBy:           fullParent.ID,
		CreatedAt:           time.Now().UTC(),
	}
	require.NoError(t, f.store.CreateWebhookEndpoint(ctx, agentEP))
	f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, "")
	f.setProjectAnnotation(t, projectSettingMaxAgentRole, "")
	rec = f.doTrigger(t, f.agentAuthCtx(fullParent, AgentRoleFull), http.MethodPost, basePath, CreateTriggerRequest{
		Name:   "agent-parent-inst-default",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: agentEP.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{
			Type:        store.TriggerActionDispatchAgent,
			Template:    "developer",
			Task:        "triage",
			GithubToken: DispatchAgentGitHubTokenInstallation,
		},
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var agentResp TriggerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &agentResp))
	assert.Equal(t, string(AgentRoleBaseline), agentResp.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, agentResp.Action.AgentRoleSource)

	// O5 (parentRole < defaultInst): readonly parent caps omitted installation default down to readonly.
	roParent := &store.Agent{
		ID:            uuid.NewString(),
		Slug:          "ladder-ro-parent",
		Name:          "ladder-ro-parent",
		ProjectID:     f.proj.ID,
		Phase:         string(state.PhaseRunning),
		CreatedBy:     f.creator.ID,
		OwnerID:       f.creator.ID,
		Ancestry:      []string{f.creator.ID},
		AppliedConfig: &store.AgentAppliedConfig{AgentRole: string(AgentRoleReadOnly)},
	}
	require.NoError(t, f.store.CreateAgent(ctx, roParent))
	proj, err := f.store.GetProject(ctx, f.proj.ID)
	require.NoError(t, err)
	roRole, roExplicit, _, _, err := f.srv.resolveHeadlessPreCapRoleForToken(
		ctx, proj,
		FireAuthority{PrincipalKind: store.DelegationPrincipalAgent, PrincipalID: roParent.ID},
		"", false, DispatchAgentGitHubTokenInstallation, "",
	)
	require.NoError(t, err)
	assert.False(t, roExplicit)
	assert.Equal(t, AgentRoleReadOnly, roRole, "parent agent role must cap omitted installation default")

	// 14. O4 (H5): Agent principal explicitly requesting agentRole above project max is refused (403).
	f.setProjectAnnotation(t, projectSettingMaxAgentRole, string(AgentRoleBaseline))
	rec = f.doTrigger(t, f.agentAuthCtx(fullParent, AgentRoleFull), http.MethodPost, basePath, CreateTriggerRequest{
		Name:   "agent-explicit-above-max",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: agentEP.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{
			Type:        store.TriggerActionDispatchAgent,
			Template:    "developer",
			Task:        "triage",
			GithubToken: DispatchAgentGitHubTokenUserPreferred,
			AgentRole:   string(AgentRoleFull),
		},
	})
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "project maximum")
	f.setProjectAnnotation(t, projectSettingMaxAgentRole, "")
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

	// 5. O1 (§4.6 hub guard): raw GET->PATCH changing githubToken from user_preferred (full, ladder)
	// back to installation while echoing agentRole: full re-resolves as omitted -> baseline (installation_default).
	f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, "")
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
	var afterEchoSwitch TriggerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &afterEchoSwitch))
	assert.Equal(t, string(AgentRoleBaseline), afterEchoSwitch.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, afterEchoSwitch.Action.AgentRoleSource)

	// 6. One-way coupling (§4.6): explicitly setting agentRole: full on installation records explicit,
	// and a subsequent githubToken switch to user_preferred while keeping agentRole: full preserves full (explicit).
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

	rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+created.ID, UpdateTriggerRequest{
		Action: &TriggerActionSpec{
			Type:        store.TriggerActionDispatchAgent,
			Template:    "developer",
			Task:        "updated task",
			GithubToken: DispatchAgentGitHubTokenUserPreferred,
			AgentRole:   string(AgentRoleFull),
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var afterExplicitSwitch TriggerResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &afterExplicitSwitch))
	assert.Equal(t, string(AgentRoleFull), afterExplicitSwitch.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceExplicit, afterExplicitSwitch.Action.AgentRoleSource)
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
	freshCfg, _, err := f.srv.buildPatchedAppliedConfig(ctx, dispatched, proj, func(string) string { return "" }, nil, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, string(AgentRoleBaseline), freshCfg.AgentRole)
	assert.Equal(t, DispatchAgentGitHubTokenInstallation, freshCfg.GitHubTokenPreference)

	// 4. Legacy pre-migration compat at fire (§4.1) + O3 OTel observable counter:
	// empty agentRole with githubToken: installation resolves via the installation ladder (baseline),
	// NOT general ladder (full), and increments both the atomic counter and the OTel metric once.
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	require.NoError(t, f.srv.RegisterTriggerInstallationRoleFallbackMetrics(mp))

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

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	var metricVal int64
	var metricFound bool
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == triggerInstallationRoleFallbackMetric {
				sum, ok := m.Data.(metricdata.Sum[int64])
				require.True(t, ok)
				require.Len(t, sum.DataPoints, 1)
				metricVal = sum.DataPoints[0].Value
				metricFound = true
			}
		}
	}
	assert.True(t, metricFound, "OTel observable counter %s must be exported", triggerInstallationRoleFallbackMetric)
	assert.Equal(t, beforeFallbackCount+1, metricVal)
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
		AuthorityProvenance: store.AuthorityProvenance{
			ProvenanceVersion:    store.ProvenanceVersionV1,
			SourcePrincipalKind:  store.DelegationPrincipalUser,
			SourcePrincipalID:    f.creator.ID,
			SourceCredentialKind: store.SourceCredentialSession,
		},
		EffectCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}))

	// Bind a replay-protected endpoint to instAgent so webhookEndpointAccessDecision(ActionRead)
	// passes for instAgent, proving steps 2 & 3 reach the per-action gates (not earlier 403s).
	boundEP := &store.WebhookEndpoint{
		ID:                  uuid.NewString(),
		ProjectID:           f.proj.ID,
		Name:                "ep-escalation-bound",
		OwnerPrincipalKind:  store.DelegationPrincipalAgent,
		OwnerPrincipalID:    instAgent.ID,
		OwnerCredentialKind: store.InitiatorCredentialKindAgent,
		BoundAgentID:        instAgent.ID,
		AuthMode:            store.WebhookAuthModeHMAC,
		SignatureMode:       store.WebhookSignatureModeScionV1,
		ReplayWindowSeconds: 300,
		Status:              store.WebhookEndpointStatusActive,
		CreatedBy:           instAgent.ID,
		CreatedAt:           time.Now().UTC(),
	}
	require.NoError(t, f.store.CreateWebhookEndpoint(ctx, boundEP))

	// Even with a custom role granting trigger.create (modeling rules.author_direct),
	// baseline installation agent cannot create agents or author dispatch_agent/exec triggers.
	customRole := &store.RoleDefinition{
		ID:          uuid.NewString(),
		Name:        "custom-direct-author",
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"trigger.create", "trigger.read", "webhook_endpoint.read"},
	}
	_, err := f.store.CreateRoleDefinition(ctx, customRole)
	require.NoError(t, err)
	_, err = f.store.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		PrincipalType:    store.RoleBindingPrincipalAgent,
		PrincipalID:      instAgent.ID,
		RoleDefinitionID: customRole.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.proj.ID,
		CreatedBy:        f.creator.ID,
	})
	require.NoError(t, err)

	agCtx := f.agentAuthCtx(instAgent, AgentRoleBaseline)
	agIdent := GetIdentityFromContext(agCtx)
	require.NotNil(t, agIdent)
	basePath := "/api/v1/projects/" + f.proj.ID + "/triggers"

	// 0. Positive control (R2): the SAME baseline agent + bound endpoint + custom role
	// succeeds in authoring a message-action trigger targeting itself (201 Created),
	// proving trigger.create, webhookEndpointAccessDecision, and standing gates all pass.
	recPos := f.doTrigger(t, agCtx, http.MethodPost, basePath, CreateTriggerRequest{
		Name:   "agent-message-positive-control",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: boundEP.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{
			Type:    store.TriggerActionMessage,
			AgentID: instAgent.ID,
			Message: "event received",
		},
	})
	require.Equal(t, http.StatusCreated, recPos.Code, "positive control message trigger must succeed: %s", recPos.Body.String())

	// 1. Cannot create agents (ScopeAgentCreate is full-only).
	denial := f.srv.authorizeAgentCreateDecision(agCtx, agIdent, f.proj.ID)
	require.NotNil(t, denial, "baseline agent must not be allowed to create agents")
	assert.Equal(t, http.StatusForbidden, denial.Status())

	// 2. Cannot directly author dispatch_agent trigger (reaches authorizeAgentCreateDecision -> H1).
	rec := f.doTrigger(t, agCtx, http.MethodPost, basePath, CreateTriggerRequest{
		Name:   "agent-dispatch-attempt",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: boundEP.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{
			Type:        store.TriggerActionDispatchAgent,
			Template:    "developer",
			Task:        "escalate",
			GithubToken: DispatchAgentGitHubTokenInstallation,
		},
	})
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	var createDenyErr struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &createDenyErr))
	assert.Equal(t, ErrCodeForbidden, createDenyErr.Error.Code)
	assert.Contains(t, createDenyErr.Error.Message, "Missing required scope: "+string(ScopeAgentCreate))

	// 3. Cannot directly author exec trigger (reaches ScopeAgentLifecycle gate -> H2).
	rec = f.doTrigger(t, agCtx, http.MethodPost, basePath, CreateTriggerRequest{
		Name:   "agent-exec-attempt",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: boundEP.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{
			Type:    store.TriggerActionExec,
			AgentID: instAgent.ID,
			Command: []string{"echo", "hi"},
		},
	})
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	var execDenyErr struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &execDenyErr))
	assert.Equal(t, ErrCodeForbidden, execDenyErr.Error.Code)
	assert.Equal(t, "Missing required scope: "+string(ScopeAgentLifecycle), execDenyErr.Error.Message)

	// 4. Real PAT-delivery check (R2 / H3; complements TestGitHubTokenDelivery_CreateStartRestartAndAsNeeded):
	// deliverGitHubToken strips user GITHUB_TOKEN PAT from env, resolved secrets, and as-needed keys
	// for an installation-preference baseline agent while preserving unrelated env/keys.
	disp, ok := f.srv.GetDispatcher().(*HTTPAgentDispatcher)
	require.True(t, ok)
	resolvedEnv := map[string]string{
		"GITHUB_TOKEN": "ghp_secret_user_pat",
		"GH_TOKEN":     "ghp_secret_gh_pat",
		"SAFE_VAR":     "keep",
	}
	classifications := map[string]api.EnvKind{
		"GITHUB_TOKEN": api.EnvKindSecretInjected,
		"GH_TOKEN":     api.EnvKindSecretInjected,
		"SAFE_VAR":     api.EnvKindPlain,
	}
	resolvedSecrets := []ResolvedSecret{
		{Name: "GITHUB_TOKEN", Type: "environment", Target: "GITHUB_TOKEN", Value: "ghp_secret_user_pat", Source: "user"},
		{Name: "APP_KEY", Type: "environment", Target: "APP_KEY", Value: "keep-secret", Source: "project"},
	}
	filteredSecrets, filteredAsNeeded, _ := disp.deliverGitHubToken(
		ctx, instAgent, resolvedEnv, &classifications, resolvedSecrets,
		[]string{"GITHUB_TOKEN", "OTHER_KEY"}, "create",
	)
	testutil.AssertEnvMapNotContainsKey(t, resolvedEnv, "GITHUB_TOKEN", "user PAT env must be stripped for installation agent")
	testutil.AssertEnvMapNotContainsKey(t, resolvedEnv, "GH_TOKEN", "GH_TOKEN PAT env must be stripped for installation agent")
	assert.Equal(t, "keep", resolvedEnv["SAFE_VAR"])
	assert.Equal(t, []string{"OTHER_KEY"}, filteredAsNeeded)
	require.Len(t, filteredSecrets, 1)
	assert.Equal(t, "APP_KEY", filteredSecrets[0].Name)
}

type triggerBackfillFaultState struct {
	conflictID      string
	corruptActionID string
}

func TestInstallationAgentDefaultRole_StartupBackfill(t *testing.T) {
	faultState := &triggerBackfillFaultState{}
	srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnListTriggers: func(ctx context.Context, filter store.TriggerFilter, opts store.ListOptions) (*store.ListResult[store.Trigger], error) {
				res, err := inner.ListTriggers(ctx, filter, opts)
				if err != nil || res == nil || faultState.corruptActionID == "" {
					return res, err
				}
				for i := range res.Items {
					if res.Items[i].ID == faultState.corruptActionID && len(res.Items[i].Actions) > 0 {
						res.Items[i].Actions[0].Payload = "{corrupt"
					}
				}
				return res, nil
			},
			OnWithTx: func(txCtx context.Context, fn func(tx store.Store) error) error {
				return inner.WithTx(txCtx, func(tx store.Store) error {
					wrappedTx := &hubstorefakes.HookStore{
						Store: tx,
						Fault: f,
						OnUpdateTrigger: func(
							ctx context.Context,
							tr *store.Trigger,
							fields store.TriggerFieldMask,
							expectedRevision int64,
							attribution *store.InitiatorAttribution,
						) error {
							if tr != nil && tr.ID == faultState.conflictID {
								return store.ErrRevisionConflict
							}
							if tr != nil && tr.ID == faultState.corruptActionID && len(tr.Actions) > 0 && tr.Actions[0].Payload == "{corrupt" {
								// entadapter validates action JSON on UpdateTrigger; sanitize only the
								// synthetic corrupt action[0] while persisting the updated action[1].
								cloned := *tr
								cloned.Actions = append([]store.TriggerAction(nil), tr.Actions...)
								cloned.Actions[0].Payload = "{}"
								if err := tx.UpdateTrigger(ctx, &cloned, fields, expectedRevision, attribution); err != nil {
									return err
								}
								tr.Revision = cloned.Revision
								tr.Actions = cloned.Actions
								return nil
							}
							return tx.UpdateTrigger(ctx, tr, fields, expectedRevision, attribution)
						},
					}
					return fn(wrappedTx)
				})
			},
		}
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

	// 7. Recorded bounded AuthorityCeiling on a project with default-installation-agent-role=full
	// caps full down to baseline (in roleFitsCeiling, baseline's extra scopes over readonly
	// are in selfOperationSet/ceilingOptionalRoleScopes, so the step boundary is full -> baseline).
	projFullDefault := &store.Project{
		ID:   uuid.NewString(),
		Name: "bf-proj-full",
		Slug: "bf-full-" + uuid.NewString()[:8],
		Annotations: map[string]string{
			projectSettingDefaultInstallationAgentRole: string(AgentRoleFull),
		},
	}
	require.NoError(t, s.CreateProject(ctx, projFullDefault))
	readonlyCeiling := store.EffectCeiling{
		Kind:          store.EffectCeilingBounded,
		Version:       permissions.CeilingVersionV1,
		PermissionIDs: sortedUniqueIDs(agentScopeCoverage(ScopesForRole(AgentRoleReadOnly))),
	}
	trBoundedCeiling := &store.Trigger{
		ID:                   uuid.NewString(),
		ProjectID:            projFullDefault.ID,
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
	faultState.conflictID = trConflict.ID
	fault.Arm()

	// 9. N3: Multi-action trigger with 1 corrupt payload + 1 valid empty-role installation action
	// updates the valid action AND preserves the invalid_payload skip reason in res.Skipped.
	trMultiMixedSkip := &store.Trigger{
		ID:         uuid.NewString(),
		ProjectID:  proj.ID,
		Name:       "multi-mixed-skip",
		SourceKind: store.TriggerSourceKindGitHub,
		MatchTypes: []string{"github.pull_request.opened"},
		Actions: []store.TriggerAction{
			{Type: store.TriggerActionDispatchAgent, Payload: "{}"},
			{Type: store.TriggerActionDispatchAgent, Payload: mustMarshal(DispatchAgentEventPayload{Template: "dev", Task: "ok", GithubToken: DispatchAgentGitHubTokenInstallation})},
		},
		SubjectMode:          store.TriggerSubjectModeNew,
		Status:               store.TriggerStatusActive,
		CreatedBy:            user.ID,
		CreatedAt:            time.Now().UTC(),
		InitiatorAttribution: userAttr(8),
		AuthorityCeiling:     store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, s.CreateTrigger(ctx, trMultiMixedSkip))
	faultState.corruptActionID = trMultiMixedSkip.ID

	// 10. Legacy webhook trigger with empty githubToken -> stamped to user_preferred (RQ1), role stays empty.
	trWebhookEmptyToken := &store.Trigger{
		ID:                   uuid.NewString(),
		ProjectID:            proj.ID,
		Name:                 "webhook-empty-token",
		SourceKind:           store.TriggerSourceKindWebhook,
		SourceID:             uuid.NewString(),
		MatchTypes:           []string{"webhook.received"},
		Actions:              []store.TriggerAction{{Type: store.TriggerActionDispatchAgent, Payload: mustMarshal(DispatchAgentEventPayload{Template: "dev", Task: "t"})}},
		SubjectMode:          store.TriggerSubjectModeNew,
		Status:               store.TriggerStatusActive,
		CreatedBy:            user.ID,
		CreatedAt:            time.Now().UTC(),
		InitiatorAttribution: userAttr(9),
		AuthorityCeiling:     store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, s.CreateTrigger(ctx, trWebhookEmptyToken))

	res, err := srv.BackfillInstallationTriggerAgentRoles(ctx)
	require.NoError(t, err)
	assert.Equal(t, 10, res.Examined)
	assert.Len(t, res.Updated, 8)
	require.Len(t, res.Skipped, 2)
	skipMap := make(map[string]string, len(res.Skipped))
	for _, sk := range res.Skipped {
		skipMap[sk.TriggerID] = sk.Reason
	}
	assert.Equal(t, "revision_conflict", skipMap[trConflict.ID])
	assert.Equal(t, "invalid_payload", skipMap[trMultiMixedSkip.ID])

	// Verify trGHEmptyToken: backfilled to baseline + normalized githubToken=installation, attribution/ceiling/revision unchanged.
	got1, err := s.GetTrigger(ctx, trGHEmptyToken.ID)
	require.NoError(t, err)
	var p1 DispatchAgentEventPayload
	require.NoError(t, json.Unmarshal([]byte(got1.Actions[0].Payload), &p1))
	assert.Equal(t, string(AgentRoleBaseline), p1.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, p1.AgentRoleSource)
	assert.Equal(t, DispatchAgentGitHubTokenInstallation, p1.GithubToken, "backfill must stamp normalized githubToken on legacy github empty-token row")
	assert.Equal(t, 7, got1.AuthorizationRevision)
	assert.Equal(t, user.ID, got1.InitiatorPrincipalID)
	assert.Equal(t, store.EffectCeilingPrincipal, got1.AuthorityCeiling.Kind)

	// Verify trMulti: action[1] backfilled to baseline (installation_default),
	// action[2] legacy explicit full stamped to agentRoleSource: explicit (R1).
	got2, err := s.GetTrigger(ctx, trMulti.ID)
	require.NoError(t, err)
	var p2a, p2b DispatchAgentEventPayload
	require.NoError(t, json.Unmarshal([]byte(got2.Actions[1].Payload), &p2a))
	require.NoError(t, json.Unmarshal([]byte(got2.Actions[2].Payload), &p2b))
	assert.Equal(t, string(AgentRoleBaseline), p2a.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, p2a.AgentRoleSource)
	assert.Equal(t, string(AgentRoleFull), p2b.AgentRole)
	assert.Equal(t, AgentRoleSourceExplicit, p2b.AgentRoleSource)
	assert.Equal(t, 3, got2.AuthorizationRevision)

	// Verify trLegacyScalar: backfilled + normalized githubToken=installation.
	got3, err := s.GetTrigger(ctx, trLegacyScalar.ID)
	require.NoError(t, err)
	var p3 DispatchAgentEventPayload
	require.NoError(t, json.Unmarshal([]byte(got3.ActionPayload), &p3))
	assert.Equal(t, string(AgentRoleBaseline), p3.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, p3.AgentRoleSource)
	assert.Equal(t, DispatchAgentGitHubTokenInstallation, p3.GithubToken)
	assert.Equal(t, 2, got3.AuthorizationRevision)

	// Verify trWebhookEmptyToken: normalized githubToken=user_preferred, agentRole remains empty, revision unchanged.
	got10, err := s.GetTrigger(ctx, trWebhookEmptyToken.ID)
	require.NoError(t, err)
	var p10 DispatchAgentEventPayload
	require.NoError(t, json.Unmarshal([]byte(got10.Actions[0].Payload), &p10))
	assert.Equal(t, DispatchAgentGitHubTokenUserPreferred, p10.GithubToken)
	assert.Empty(t, p10.AgentRole)
	assert.Equal(t, 9, got10.AuthorizationRevision)

	// Verify trUserPref untouched; trNoAuth keeps empty agentRole + stamped explicit source (R1).
	got4, err := s.GetTrigger(ctx, trUserPref.ID)
	require.NoError(t, err)
	var p4 DispatchAgentEventPayload
	require.NoError(t, json.Unmarshal([]byte(got4.Actions[0].Payload), &p4))
	assert.Empty(t, p4.AgentRole)
	assert.Empty(t, p4.AgentRoleSource)

	got5, err := s.GetTrigger(ctx, trNoAuth.ID)
	require.NoError(t, err)
	var p5 DispatchAgentEventPayload
	require.NoError(t, json.Unmarshal([]byte(got5.Actions[0].Payload), &p5))
	assert.True(t, p5.NoAuth)
	assert.Empty(t, p5.AgentRole)
	assert.Equal(t, AgentRoleSourceExplicit, p5.AgentRoleSource)
	assert.Equal(t, 1, got5.AuthorizationRevision)

	// Verify trMultiMixedSkip: valid sibling action[1] was updated despite action[0] skip (N3).
	got9, err := s.GetTrigger(ctx, trMultiMixedSkip.ID)
	require.NoError(t, err)
	var p9 DispatchAgentEventPayload
	require.NoError(t, json.Unmarshal([]byte(got9.Actions[1].Payload), &p9))
	assert.Equal(t, string(AgentRoleBaseline), p9.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, p9.AgentRoleSource)
	assert.Equal(t, 8, got9.AuthorizationRevision)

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
	assert.Equal(t, string(AgentRoleBaseline), p7.AgentRole)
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
	require.Len(t, audits, 8)
	for _, rec := range audits {
		assert.Equal(t, "system", rec.ActorPrincipalKind)
		assert.Equal(t, "system", rec.ActorPrincipalID)
		assert.Equal(t, "trigger", rec.TargetType)
		assert.NotContains(t, rec.AfterSummary, "ghp_")
		assert.NotContains(t, rec.AfterSummary, "ghs_")
	}

	// Idempotency: clear conflict target and re-run; only trConflict updates, then a third run updates 0.
	faultState.conflictID = ""
	res2, err := srv.BackfillInstallationTriggerAgentRoles(ctx)
	require.NoError(t, err)
	assert.Len(t, res2.Updated, 1)
	assert.Equal(t, trConflict.ID, res2.Updated[0])

	res3, err := srv.BackfillInstallationTriggerAgentRoles(ctx)
	require.NoError(t, err)
	assert.Empty(t, res3.Updated, "backfill must be idempotent on rerun")
}

func TestInstallationAgentDefaultRole_FireTimeCappingForDefaultedRoles(t *testing.T) {
	f := newInstDefaultRoleFixture(t, "fire-cap-o2")
	ctx := context.Background()
	basePath := "/api/v1/projects/" + f.proj.ID + "/triggers"

	// 1. Author a defaulted installation trigger -> stored baseline (installation_default).
	recDef := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, CreateTriggerRequest{
		Name:   "o2-defaulted-rule",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: f.endpoint.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{
			Type:        store.TriggerActionDispatchAgent,
			AgentName:   "o2-def-agent",
			Template:    "developer",
			Task:        "run",
			GithubToken: DispatchAgentGitHubTokenInstallation,
		},
	})
	require.Equal(t, http.StatusCreated, recDef.Code, recDef.Body.String())
	var defResp TriggerResponse
	require.NoError(t, json.Unmarshal(recDef.Body.Bytes(), &defResp))
	require.Equal(t, string(AgentRoleBaseline), defResp.Action.AgentRole)
	require.Equal(t, AgentRoleSourceInstallationDefault, defResp.Action.AgentRoleSource)

	// 2. Author an explicit full installation trigger -> stored full (explicit).
	recExp := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, CreateTriggerRequest{
		Name:   "o2-explicit-rule",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: f.endpoint.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{
			Type:        store.TriggerActionDispatchAgent,
			AgentName:   "o2-exp-agent",
			Template:    "developer",
			Task:        "run",
			GithubToken: DispatchAgentGitHubTokenInstallation,
			AgentRole:   string(AgentRoleFull),
		},
	})
	require.Equal(t, http.StatusCreated, recExp.Code, recExp.Body.String())
	var expResp TriggerResponse
	require.NoError(t, json.Unmarshal(recExp.Body.Bytes(), &expResp))
	require.Equal(t, string(AgentRoleFull), expResp.Action.AgentRole)
	require.Equal(t, AgentRoleSourceExplicit, expResp.Action.AgentRoleSource)

	// 3. Create a pre-existing legacy installation trigger and backfill it -> installation_default.
	legacyRaw, err := json.Marshal(DispatchAgentEventPayload{
		AgentName:   "o2-bf-agent",
		Template:    "developer",
		Task:        "run",
		GithubToken: DispatchAgentGitHubTokenInstallation,
	})
	require.NoError(t, err)
	trBackfilled := &store.Trigger{
		ID:          uuid.NewString(),
		ProjectID:   f.proj.ID,
		Name:        "o2-backfilled-rule",
		SourceKind:  store.TriggerSourceKindWebhook,
		SourceID:    f.endpoint.ID,
		MatchTypes:  []string{"webhook.received"},
		Actions:     []store.TriggerAction{{Type: store.TriggerActionDispatchAgent, Payload: string(legacyRaw)}},
		SubjectMode: store.TriggerSubjectModeNew,
		Status:      store.TriggerStatusActive,
		CreatedBy:   f.creator.ID,
		CreatedAt:   time.Now().UTC(),
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    f.creator.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, f.store.CreateTrigger(ctx, trBackfilled))
	bfRes, err := f.srv.BackfillInstallationTriggerAgentRoles(ctx)
	require.NoError(t, err)
	assert.Contains(t, bfRes.Updated, trBackfilled.ID)

	// Lower project scion.io/max-agent-role to readonly AFTER authoring/backfill.
	f.setProjectAnnotation(t, projectSettingMaxAgentRole, string(AgentRoleReadOnly))

	action := &dispatchAgentAction{srv: f.srv}
	fireOne := func(t *testing.T, trID string) (*dispatchAgentAuthorized, *FireRefusal, hubfire.FireOutcome) {
		t.Helper()
		tr, gErr := f.store.GetTrigger(ctx, trID)
		require.NoError(t, gErr)
		fireID := uuid.NewString()
		req := hubfire.FireRequest{
			ProjectID:  f.proj.ID,
			ActionType: store.TriggerActionDispatchAgent,
			Payload:    tr.Actions[0].Payload,
			Authority: hubfire.RecordedAuthority{
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   tr.ID,
				FireID:         fireID,
				Attribution:    tr.InitiatorAttribution,
				Ceiling:        tr.AuthorityCeiling,
			},
			Event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  f.proj.ID,
				SourceKind: store.TriggerSourceKindWebhook,
				SourceID:   f.endpoint.ID,
				Type:       "webhook.received",
				Subject:    "s-" + fireID,
				ReceivedAt: time.Now().UTC(),
				Attributes: map[string]string{"signature_mode": store.WebhookSignatureModeScionV1, "delivery": fireID},
				Trigger:    &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name, SubjectMode: store.TriggerSubjectModeNew},
			},
			FireAt: time.Now().UTC(),
		}
		fireAuth := FireAuthority{
			Recorded:      req.Authority,
			PrincipalKind: store.DelegationPrincipalUser,
			PrincipalID:   f.creator.ID,
			Ceiling:       tr.AuthorityCeiling,
			Revision:      tr.AuthorizationRevision,
		}
		authz, refusal, aErr := action.Authorize(ctx, req, fireAuth, f.creatorIdentity())
		require.NoError(t, aErr)
		if refusal != nil {
			return nil, refusal, hubfire.FireOutcome{}
		}
		da, ok := authz.(*dispatchAgentAuthorized)
		require.True(t, ok)
		out, fErr := action.Fire(ctx, req, authz)
		require.NoError(t, fErr)
		return da, nil, out
	}

	// A. Defaulted rule fires capped at readonly (NEVER refused), records provenance in audit,
	// and NEVER rewrites the stored trigger's agentRole.
	_, refusal, outDef := fireOne(t, defResp.ID)
	require.Nil(t, refusal, "defaulted rule above lowered cap must be capped, not refused")
	require.Equal(t, hubfire.FireStatusFired, outDef.Status)
	agDef, err := f.store.GetAgent(ctx, outDef.TargetAgentID)
	require.NoError(t, err)
	assert.Equal(t, string(AgentRoleReadOnly), agDef.AppliedConfig.AgentRole)

	audits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: mutationTypeAgentDelegation,
		TargetID:     agDef.ID,
	})
	require.NoError(t, err)
	require.NotEmpty(t, audits)
	var sum map[string]any
	require.NoError(t, json.Unmarshal([]byte(audits[0].AfterSummary), &sum))
	assert.Equal(t, string(AgentRoleReadOnly), sum["agent_role_effective"])
	assert.Equal(t, true, sum["agent_role_capped"])
	assert.Equal(t, "project_max", sum["agent_role_cap_source"])

	// Stored trigger payload must NOT have been rewritten by fire.
	trDefAfter, err := f.store.GetTrigger(ctx, defResp.ID)
	require.NoError(t, err)
	var pDefAfter DispatchAgentEventPayload
	require.NoError(t, json.Unmarshal([]byte(trDefAfter.Actions[0].Payload), &pDefAfter))
	assert.Equal(t, string(AgentRoleBaseline), pDefAfter.AgentRole, "fire must never rewrite stored agentRole")
	assert.Equal(t, AgentRoleSourceInstallationDefault, pDefAfter.AgentRoleSource)

	// B. Explicit rule above lowered cap is REFUSED.
	_, refusalExp, _ := fireOne(t, expResp.ID)
	require.NotNil(t, refusalExp, "explicit role above lowered cap must be refused")

	// C. Backfilled rule behaves as defaulted -> fires capped at readonly.
	_, refusalBF, outBF := fireOne(t, trBackfilled.ID)
	require.Nil(t, refusalBF, "backfilled installation rule must follow capped defaulted path")
	require.Equal(t, hubfire.FireStatusFired, outBF.Status)
	agBF, err := f.store.GetAgent(ctx, outBF.TargetAgentID)
	require.NoError(t, err)
	assert.Equal(t, string(AgentRoleReadOnly), agBF.AppliedConfig.AgentRole)

	// D. Cap raised later to full -> effective stays baseline (never exceeds stored).
	f.setProjectAnnotation(t, projectSettingMaxAgentRole, string(AgentRoleFull))
	_, refusalRaised, outRaised := fireOne(t, defResp.ID)
	require.Nil(t, refusalRaised)
	require.Equal(t, hubfire.FireStatusFired, outRaised.Status)
	agRaised, err := f.store.GetAgent(ctx, outRaised.TargetAgentID)
	require.NoError(t, err)
	assert.Equal(t, string(AgentRoleBaseline), agRaised.AppliedConfig.AgentRole,
		"raising cap later must never widen effective role above stored baseline")

	// E. hub_max cap source (O-b / H17): clear project max-agent-role annotation and lower
	// hub default_max_agent_role to readonly -> defaulted installation rule fires capped with cap_source=hub_max.
	f.setProjectAnnotation(t, projectSettingMaxAgentRole, "")
	f.setHubRoleDefaults("", string(AgentRoleReadOnly))
	_, refusalHubMax, outHubMax := fireOne(t, defResp.ID)
	require.Nil(t, refusalHubMax)
	require.Equal(t, hubfire.FireStatusFired, outHubMax.Status)
	agHubMax, err := f.store.GetAgent(ctx, outHubMax.TargetAgentID)
	require.NoError(t, err)
	assert.Equal(t, string(AgentRoleReadOnly), agHubMax.AppliedConfig.AgentRole)
	hubMaxAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: mutationTypeAgentDelegation,
		TargetID:     agHubMax.ID,
	})
	require.NoError(t, err)
	require.NotEmpty(t, hubMaxAudits)
	var hubMaxSum map[string]any
	require.NoError(t, json.Unmarshal([]byte(hubMaxAudits[0].AfterSummary), &hubMaxSum))
	assert.Equal(t, string(AgentRoleReadOnly), hubMaxSum["agent_role_effective"])
	assert.Equal(t, true, hubMaxSum["agent_role_capped"])
	assert.Equal(t, "hub_max", hubMaxSum["agent_role_cap_source"])

	// F. ladder rule hub_max widening (O-b / H16): user_preferred rule stored with full/ladder
	// is capped by hub default_max_agent_role=baseline when project annotation is unset.
	f.setHubRoleDefaults("", "")
	recLadder := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, CreateTriggerRequest{
		Name:   "o2-ladder-user-pref",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: f.endpoint.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{
			Type:        store.TriggerActionDispatchAgent,
			AgentName:   "o2-ladder-agent",
			Template:    "developer",
			Task:        "run",
			GithubToken: DispatchAgentGitHubTokenUserPreferred,
		},
	})
	require.Equal(t, http.StatusCreated, recLadder.Code, recLadder.Body.String())
	var ladderResp TriggerResponse
	require.NoError(t, json.Unmarshal(recLadder.Body.Bytes(), &ladderResp))
	require.Equal(t, string(AgentRoleFull), ladderResp.Action.AgentRole)
	require.Equal(t, AgentRoleSourceLadder, ladderResp.Action.AgentRoleSource)

	f.setHubRoleDefaults("", string(AgentRoleBaseline))
	_, refusalLadder, outLadder := fireOne(t, ladderResp.ID)
	require.Nil(t, refusalLadder, "defaulted ladder rule must be capped by hub_max, not refused")
	require.Equal(t, hubfire.FireStatusFired, outLadder.Status)
	agLadder, err := f.store.GetAgent(ctx, outLadder.TargetAgentID)
	require.NoError(t, err)
	assert.Equal(t, string(AgentRoleBaseline), agLadder.AppliedConfig.AgentRole)
	ladderAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: mutationTypeAgentDelegation,
		TargetID:     agLadder.ID,
	})
	require.NoError(t, err)
	require.NotEmpty(t, ladderAudits)
	var ladderSum map[string]any
	require.NoError(t, json.Unmarshal([]byte(ladderAudits[0].AfterSummary), &ladderSum))
	assert.Equal(t, string(AgentRoleBaseline), ladderSum["agent_role_effective"])
	assert.Equal(t, true, ladderSum["agent_role_capped"])
	assert.Equal(t, "hub_max", ladderSum["agent_role_cap_source"])
	f.setHubRoleDefaults("", "")

	// G. parent_agent cap source + agent-principal defaulted fire path (O-b / H17).
	parentAgent := &store.Agent{
		ID:              uuid.NewString(),
		Slug:            "o2-parent-agent",
		Name:            "o2-parent-agent",
		ProjectID:       f.proj.ID,
		RuntimeBrokerID: f.broker.ID,
		Phase:           string(state.PhaseRunning),
		CreatedBy:       f.creator.ID,
		OwnerID:         f.creator.ID,
		Ancestry:        []string{f.creator.ID},
		AppliedConfig: &store.AgentAppliedConfig{
			AgentRole: string(AgentRoleReadOnly),
		},
	}
	require.NoError(t, f.store.CreateAgent(ctx, parentAgent))
	require.NoError(t, f.store.CreateDelegationEdge(ctx, &store.DelegationEdge{
		ID:            uuid.NewString(),
		DelegatorType: store.DelegationPrincipalUser,
		DelegatorID:   f.creator.ID,
		DelegateType:  store.DelegationPrincipalAgent,
		DelegateID:    parentAgent.ID,
		ScopeType:     store.RoleScopeProject,
		ScopeID:       f.proj.ID,
		Role:          string(AgentRoleReadOnly),
		Active:        true,
		AuthorityProvenance: store.AuthorityProvenance{
			ProvenanceVersion:    store.ProvenanceVersionV1,
			SourcePrincipalKind:  store.DelegationPrincipalUser,
			SourcePrincipalID:    f.creator.ID,
			SourceCredentialKind: store.SourceCredentialSession,
		},
		EffectCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}))
	agentDefPayload, err := json.Marshal(DispatchAgentEventPayload{
		AgentName:       "o2-child-of-agent",
		Template:        "developer",
		Task:            "run",
		GithubToken:     DispatchAgentGitHubTokenInstallation,
		AgentRole:       string(AgentRoleBaseline),
		AgentRoleSource: AgentRoleSourceInstallationDefault,
	})
	require.NoError(t, err)
	trAgentDef := &store.Trigger{
		ID:          uuid.NewString(),
		ProjectID:   f.proj.ID,
		Name:        "o2-agent-defaulted-rule",
		SourceKind:  store.TriggerSourceKindWebhook,
		SourceID:    f.endpoint.ID,
		MatchTypes:  []string{"webhook.received"},
		Actions:     []store.TriggerAction{{Type: store.TriggerActionDispatchAgent, Payload: string(agentDefPayload)}},
		SubjectMode: store.TriggerSubjectModeNew,
		Status:      store.TriggerStatusActive,
		CreatedBy:   parentAgent.ID,
		CreatedAt:   time.Now().UTC(),
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
			InitiatorPrincipalID:    parentAgent.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, f.store.CreateTrigger(ctx, trAgentDef))
	agentFireID := uuid.NewString()
	agentReq := hubfire.FireRequest{
		ProjectID:  f.proj.ID,
		ActionType: store.TriggerActionDispatchAgent,
		Payload:    trAgentDef.Actions[0].Payload,
		Authority: hubfire.RecordedAuthority{
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   trAgentDef.ID,
			FireID:         agentFireID,
			Attribution:    trAgentDef.InitiatorAttribution,
			Ceiling:        trAgentDef.AuthorityCeiling,
		},
		Event: &hubfire.FireEvent{
			ID:         uuid.NewString(),
			ProjectID:  f.proj.ID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   f.endpoint.ID,
			Type:       "webhook.received",
			Subject:    "s-" + agentFireID,
			ReceivedAt: time.Now().UTC(),
			Attributes: map[string]string{"signature_mode": store.WebhookSignatureModeScionV1, "delivery": agentFireID},
			Trigger:    &hubfire.FireTriggerRef{ID: trAgentDef.ID, Name: trAgentDef.Name, SubjectMode: store.TriggerSubjectModeNew},
		},
		FireAt: time.Now().UTC(),
	}
	agentFireAuth := FireAuthority{
		Recorded:      agentReq.Authority,
		PrincipalKind: store.DelegationPrincipalAgent,
		PrincipalID:   parentAgent.ID,
		Ceiling:       trAgentDef.AuthorityCeiling,
		Revision:      trAgentDef.AuthorizationRevision,
		agent:         parentAgent,
	}
	parentIdent := &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: parentAgent.ID},
		ProjectID: f.proj.ID,
		Scopes:    ScopesForRole(AgentRoleFull),
	}}
	agAuthz, agRefusal, err := action.Authorize(ctx, agentReq, agentFireAuth, parentIdent)
	require.NoError(t, err)
	require.Nil(t, agRefusal, "agent-principal defaulted rule above parent role must be capped, not refused")
	agOut, err := action.Fire(ctx, agentReq, agAuthz)
	require.NoError(t, err)
	require.Equal(t, hubfire.FireStatusFired, agOut.Status)
	agChild, err := f.store.GetAgent(ctx, agOut.TargetAgentID)
	require.NoError(t, err)
	assert.Equal(t, string(AgentRoleReadOnly), agChild.AppliedConfig.AgentRole)
	parentCapAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: mutationTypeAgentDelegation,
		TargetID:     agChild.ID,
	})
	require.NoError(t, err)
	require.NotEmpty(t, parentCapAudits)
	var parentCapSum map[string]any
	require.NoError(t, json.Unmarshal([]byte(parentCapAudits[0].AfterSummary), &parentCapSum))
	assert.Equal(t, string(AgentRoleReadOnly), parentCapSum["agent_role_effective"])
	assert.Equal(t, true, parentCapSum["agent_role_capped"])
	assert.Equal(t, "parent_agent", parentCapSum["agent_role_cap_source"])

	// H. delegation_ceiling cap source (O-b / H17): recorded bounded AuthorityCeiling caps
	// stored defaulted full down to baseline (in roleFitsCeiling, baseline's extra scopes over
	// readonly are in selfOperationSet/ceilingOptionalRoleScopes, so the boundary is full -> baseline).
	readonlyCeiling := store.EffectCeiling{
		Kind:          store.EffectCeilingBounded,
		Version:       permissions.CeilingVersionV1,
		PermissionIDs: sortedUniqueIDs(agentScopeCoverage(ScopesForRole(AgentRoleReadOnly))),
	}
	ceilPayload, err := json.Marshal(DispatchAgentEventPayload{
		AgentName:       "o2-ceil-agent",
		Template:        "developer",
		Task:            "run",
		GithubToken:     DispatchAgentGitHubTokenInstallation,
		AgentRole:       string(AgentRoleFull),
		AgentRoleSource: AgentRoleSourceInstallationDefault,
	})
	require.NoError(t, err)
	trCeilDef := &store.Trigger{
		ID:          uuid.NewString(),
		ProjectID:   f.proj.ID,
		Name:        "o2-ceil-defaulted-rule",
		SourceKind:  store.TriggerSourceKindWebhook,
		SourceID:    f.endpoint.ID,
		MatchTypes:  []string{"webhook.received"},
		Actions:     []store.TriggerAction{{Type: store.TriggerActionDispatchAgent, Payload: string(ceilPayload)}},
		SubjectMode: store.TriggerSubjectModeNew,
		Status:      store.TriggerStatusActive,
		CreatedBy:   f.creator.ID,
		CreatedAt:   time.Now().UTC(),
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    f.creator.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: readonlyCeiling,
	}
	require.NoError(t, f.store.CreateTrigger(ctx, trCeilDef))
	_, refusalCeil, outCeil := fireOne(t, trCeilDef.ID)
	require.Nil(t, refusalCeil, "defaulted rule above bounded delegation ceiling must be capped, not refused")
	require.Equal(t, hubfire.FireStatusFired, outCeil.Status)
	agCeil, err := f.store.GetAgent(ctx, outCeil.TargetAgentID)
	require.NoError(t, err)
	assert.Equal(t, string(AgentRoleBaseline), agCeil.AppliedConfig.AgentRole)
	ceilAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: mutationTypeAgentDelegation,
		TargetID:     agCeil.ID,
	})
	require.NoError(t, err)
	require.NotEmpty(t, ceilAudits)
	var ceilSum map[string]any
	require.NoError(t, json.Unmarshal([]byte(ceilAudits[0].AfterSummary), &ceilSum))
	assert.Equal(t, string(AgentRoleBaseline), ceilSum["agent_role_effective"])
	assert.Equal(t, true, ceilSum["agent_role_capped"])
	assert.Equal(t, "delegation_ceiling", ceilSum["agent_role_cap_source"])
}

// TestInstallationAgentDefaultRole_BackfilledEmptyTokenNoWideningOnEchoOrResume
// adopts the review-2 RQ1 probe and covers the full HTTP matrix (resume,
// match-only PATCH, echo PATCH with "" or "installation", and real switch to
// "user_preferred") to defeat raw-token comparison widening (H15, H19).
func TestInstallationAgentDefaultRole_BackfilledEmptyTokenNoWideningOnEchoOrResume(t *testing.T) {
	f := newInstDefaultRoleFixture(t, "rq1-echo-resume")
	ctx := context.Background()

	// Associate a GitHub App installation with f.proj using inlined store calls
	// (no cross-shard test helper dependencies).
	const instID int64 = 983701
	require.NoError(t, f.store.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: instID,
		AccountLogin:   "octo",
		AccountType:    "Organization",
		AppID:          1,
		Repositories:   []string{"octo/repo"},
		Status:         store.GitHubInstallationStatusActive,
	}))
	sysAdmin := &store.User{
		ID:          uuid.NewString(),
		Email:       "rq1-admin@test.com",
		DisplayName: "RQ1 Admin",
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
		Remote:         "github.com/octo/repo",
		BoundBy:        sysAdmin.ID,
		BoundAt:        time.Now().UTC(),
	})
	require.NoError(t, err)
	instCopy := instID
	proj, err := f.store.GetProject(ctx, f.proj.ID)
	require.NoError(t, err)
	proj.GitRemote = "https://github.com/octo/repo.git"
	proj.GitHubInstallationID = &instCopy
	if proj.Annotations == nil {
		proj.Annotations = map[string]string{}
	}
	proj.Annotations[githubInstallationBindingAnnotation] = string(bindRaw)
	require.NoError(t, f.store.UpdateProject(ctx, proj))
	f.srv.invalidateGitHubAssociation(f.proj.ID)

	// Part A (adopted reviewer probe, directly kills H15 even without backfill stamping githubToken):
	// A github-source row whose stored payload has empty githubToken + baseline/installation_default
	// must NOT widen when the installation default is later raised to full and Validate echoes it.
	f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, string(AgentRoleFull))
	storedEmptyToken := DispatchAgentEventPayload{
		Template:        "developer",
		Task:            "triage",
		GithubToken:     "",
		AgentRole:       string(AgentRoleBaseline),
		AgentRoleSource: AgentRoleSourceInstallationDefault,
	}
	echoRaw, err := json.Marshal(DispatchAgentEventPayload{
		Template:    "developer",
		Task:        "triage",
		GithubToken: "",
		AgentRole:   string(AgentRoleBaseline),
	})
	require.NoError(t, err)
	ceil := store.EffectCeiling{Kind: store.EffectCeilingPrincipal}
	prov := store.AuthorityProvenance{
		ProvenanceVersion:    store.ProvenanceVersionV1,
		SourcePrincipalKind:  store.DelegationPrincipalUser,
		SourcePrincipalID:    f.creator.ID,
		SourceCredentialKind: store.SourceCredentialSession,
	}
	actx := withDispatchAgentAuthoringOpts(f.creatorAuthCtx(), dispatchAgentAuthoringOpts{
		sourceKind:  store.TriggerSourceKindGitHub,
		ceiling:     &ceil,
		provenance:  &prov,
		prevPayload: &storedEmptyToken,
	})
	validatedOut, err := (&dispatchAgentAction{srv: f.srv}).Validate(actx, f.creatorIdentity(), f.proj.ID, string(echoRaw))
	require.NoError(t, err)
	var validatedRes DispatchAgentEventPayload
	require.NoError(t, json.Unmarshal([]byte(validatedOut), &validatedRes))
	assert.Equal(t, DispatchAgentGitHubTokenInstallation, validatedRes.GithubToken)
	assert.Equal(t, string(AgentRoleBaseline), validatedRes.AgentRole,
		"unchanged-token echo on legacy empty-token row must keep stored baseline role")
	assert.Equal(t, AgentRoleSourceInstallationDefault, validatedRes.AgentRoleSource)

	// Reset project default back to baseline for Part B backfill.
	f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, "")

	// Part B (full HTTP scenario): legacy github-source rule with empty githubToken and empty role,
	// backfilled to baseline/installation_default + githubToken=installation, then default raised to full.
	legacyRaw, err := json.Marshal(DispatchAgentEventPayload{
		Template: "developer",
		Task:     "triage",
	})
	require.NoError(t, err)
	tr := &store.Trigger{
		ID:          uuid.NewString(),
		ProjectID:   f.proj.ID,
		Name:        "rq1-legacy-gh-rule",
		SourceKind:  store.TriggerSourceKindGitHub,
		MatchTypes:  []string{"github.pull_request.opened"},
		Actions:     []store.TriggerAction{{Type: store.TriggerActionDispatchAgent, Payload: string(legacyRaw)}},
		SubjectMode: store.TriggerSubjectModeNew,
		Status:      store.TriggerStatusActive,
		CreatedBy:   f.creator.ID,
		CreatedAt:   time.Now().UTC(),
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    f.creator.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, f.store.CreateTrigger(ctx, tr))

	bfRes, err := f.srv.BackfillInstallationTriggerAgentRoles(ctx)
	require.NoError(t, err)
	require.Contains(t, bfRes.Updated, tr.ID)
	afterBF, err := f.store.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	var pBF DispatchAgentEventPayload
	require.NoError(t, json.Unmarshal([]byte(afterBF.Actions[0].Payload), &pBF))
	require.Equal(t, DispatchAgentGitHubTokenInstallation, pBF.GithubToken)
	require.Equal(t, string(AgentRoleBaseline), pBF.AgentRole)
	require.Equal(t, AgentRoleSourceInstallationDefault, pBF.AgentRoleSource)

	// Admin now raises project installation default to full.
	f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, string(AgentRoleFull))

	trigURL := "/api/v1/projects/" + f.proj.ID + "/triggers/" + tr.ID
	assertStoredBaseline := func(t *testing.T, label string) {
		t.Helper()
		got, gErr := f.store.GetTrigger(ctx, tr.ID)
		require.NoError(t, gErr)
		var p DispatchAgentEventPayload
		require.NoError(t, json.Unmarshal([]byte(got.Actions[0].Payload), &p))
		assert.Equal(t, DispatchAgentGitHubTokenInstallation, p.GithubToken, label)
		assert.Equal(t, string(AgentRoleBaseline), p.AgentRole, label)
		assert.Equal(t, AgentRoleSourceInstallationDefault, p.AgentRoleSource, label)
	}

	// (a) Pause + POST .../resume -> leaves baseline/installation_default.
	recPause := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, trigURL+"/pause", nil)
	require.Equal(t, http.StatusOK, recPause.Code, recPause.Body.String())
	recResume := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, trigURL+"/resume", nil)
	require.Equal(t, http.StatusOK, recResume.Code, recResume.Body.String())
	assertStoredBaseline(t, "after resume")

	// (b) Match-only PATCH -> leaves baseline/installation_default.
	matchTypesB := []string{"github.pull_request.opened", "github.pull_request.reopened"}
	recMatch := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, trigURL, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Types: &matchTypesB},
	})
	require.Equal(t, http.StatusOK, recMatch.Code, recMatch.Body.String())
	assertStoredBaseline(t, "after match-only PATCH")

	// (c1) Echo PATCH with githubToken: "" + agentRole: baseline -> leaves baseline/installation_default.
	recEchoEmpty := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, trigURL, UpdateTriggerRequest{
		Action: &TriggerActionSpec{
			Type:        store.TriggerActionDispatchAgent,
			Template:    "developer",
			Task:        "triage-updated",
			GithubToken: "",
			AgentRole:   string(AgentRoleBaseline),
		},
	})
	require.Equal(t, http.StatusOK, recEchoEmpty.Code, recEchoEmpty.Body.String())
	assertStoredBaseline(t, "after echo PATCH with empty githubToken")

	// (c2) Echo PATCH with githubToken: "installation" + agentRole: baseline -> leaves baseline/installation_default.
	recEchoInst := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, trigURL, UpdateTriggerRequest{
		Action: &TriggerActionSpec{
			Type:        store.TriggerActionDispatchAgent,
			Template:    "developer",
			Task:        "triage-updated-2",
			GithubToken: DispatchAgentGitHubTokenInstallation,
			AgentRole:   string(AgentRoleBaseline),
		},
	})
	require.Equal(t, http.StatusOK, recEchoInst.Code, recEchoInst.Body.String())
	assertStoredBaseline(t, "after echo PATCH with installation githubToken")

	// Condition B negative check: resume, match-only PATCH, and both echo PATCHes must emit
	// ZERO trigger_agent_role_change audits.
	noRoleChangeAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: mutationTypeTriggerAgentRoleChange,
		TargetID:     tr.ID,
	})
	require.NoError(t, err)
	assert.Empty(t, noRoleChangeAudits, "resume, match-only PATCH, and echo PATCHes must never emit a role-change audit")

	// (d) Real switch to githubToken: "user_preferred" + echoed agentRole: baseline -> re-resolves to full/ladder
	// and emits a content-free trigger_agent_role_change audit with cause=token_change (Condition B).
	recSwitch := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, trigURL, UpdateTriggerRequest{
		Action: &TriggerActionSpec{
			Type:        store.TriggerActionDispatchAgent,
			Template:    "developer",
			Task:        "triage-updated-2",
			GithubToken: DispatchAgentGitHubTokenUserPreferred,
			AgentRole:   string(AgentRoleBaseline),
		},
	})
	require.Equal(t, http.StatusOK, recSwitch.Code, recSwitch.Body.String())
	var switchResp TriggerResponse
	require.NoError(t, json.Unmarshal(recSwitch.Body.Bytes(), &switchResp))
	assert.Equal(t, DispatchAgentGitHubTokenUserPreferred, switchResp.Action.GithubToken)
	assert.Equal(t, string(AgentRoleFull), switchResp.Action.AgentRole,
		"real switch to user_preferred must re-resolve defaulted baseline to full")
	assert.Equal(t, AgentRoleSourceLadder, switchResp.Action.AgentRoleSource)

	// Flush async audit writer? Wait: s.emitMutationAudit writes synchronously when auditWriter is nil
	// (default in testServer), or flush via CloseAuditWriter at test end; check stored audits directly.
	require.NoError(t, f.srv.CloseAuditWriter(ctx))
	roleChangeAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: mutationTypeTriggerAgentRoleChange,
		TargetID:     tr.ID,
	})
	require.NoError(t, err)
	require.Len(t, roleChangeAudits, 1, "real token switch that changes stored role must emit 1 role-change audit")
	var rcSum map[string]any
	require.NoError(t, json.Unmarshal([]byte(roleChangeAudits[0].AfterSummary), &rcSum))
	assert.Equal(t, string(AgentRoleBaseline), rcSum["agent_role_before"])
	assert.Equal(t, string(AgentRoleFull), rcSum["agent_role_after"])
	assert.Equal(t, AgentRoleSourceInstallationDefault, rcSum["agent_role_source_before"])
	assert.Equal(t, AgentRoleSourceLadder, rcSum["agent_role_source_after"])
	assert.Equal(t, "token_change", rcSum["cause"])
}

// TestInstallationAgentDefaultRole_AuthoringPreservesDefaultedRoleUnderLoweredCap
// verifies O-a (triggers-arch ruling): after an admin lowers scion.io/max-agent-role
// below a stored defaulted role, GET shows effectiveAgentRole capped beside the
// unchanged stored agentRole, resume and unrelated edits succeed (200) without
// rewriting stored role/source or emitting a role-change audit, while an explicit
// role above the cap is still refused (403). Also verifies Condition A (GET/LIST
// return normalized effective githubToken).
func TestInstallationAgentDefaultRole_AuthoringPreservesDefaultedRoleUnderLoweredCap(t *testing.T) {
	f := newInstDefaultRoleFixture(t, "oa-lowered-cap")
	ctx := context.Background()
	basePath := "/api/v1/projects/" + f.proj.ID + "/triggers"

	// 1. Author a defaulted installation rule (baseline/installation_default).
	recDef := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, CreateTriggerRequest{
		Name:   "oa-defaulted",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: f.endpoint.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{
			Type:        store.TriggerActionDispatchAgent,
			Template:    "developer",
			Task:        "run",
			GithubToken: DispatchAgentGitHubTokenInstallation,
		},
	})
	require.Equal(t, http.StatusCreated, recDef.Code, recDef.Body.String())
	var defResp TriggerResponse
	require.NoError(t, json.Unmarshal(recDef.Body.Bytes(), &defResp))
	require.Equal(t, string(AgentRoleBaseline), defResp.Action.AgentRole)
	require.Equal(t, AgentRoleSourceInstallationDefault, defResp.Action.AgentRoleSource)
	require.Equal(t, string(AgentRoleBaseline), defResp.Action.EffectiveAgentRole)

	// 2. Author an explicit full rule (full/explicit).
	recExp := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, CreateTriggerRequest{
		Name:   "oa-explicit",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: f.endpoint.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{
			Type:        store.TriggerActionDispatchAgent,
			Template:    "developer",
			Task:        "run",
			GithubToken: DispatchAgentGitHubTokenInstallation,
			AgentRole:   string(AgentRoleFull),
		},
	})
	require.Equal(t, http.StatusCreated, recExp.Code, recExp.Body.String())
	var expResp TriggerResponse
	require.NoError(t, json.Unmarshal(recExp.Body.Bytes(), &expResp))
	require.Equal(t, string(AgentRoleFull), expResp.Action.AgentRole)
	require.Equal(t, AgentRoleSourceExplicit, expResp.Action.AgentRoleSource)

	// Condition A: legacy un-backfilled empty-token trigger returns normalized effective githubToken on GET & LIST.
	legacyRaw, err := json.Marshal(DispatchAgentEventPayload{
		Template:        "developer",
		Task:            "legacy",
		AgentRole:       string(AgentRoleBaseline),
		AgentRoleSource: AgentRoleSourceInstallationDefault,
	})
	require.NoError(t, err)
	trLegacy := &store.Trigger{
		ID:          uuid.NewString(),
		ProjectID:   f.proj.ID,
		Name:        "oa-legacy-empty-token",
		SourceKind:  store.TriggerSourceKindWebhook,
		SourceID:    f.endpoint.ID,
		MatchTypes:  []string{"webhook.received"},
		Actions:     []store.TriggerAction{{Type: store.TriggerActionDispatchAgent, Payload: string(legacyRaw)}},
		SubjectMode: store.TriggerSubjectModeNew,
		Status:      store.TriggerStatusActive,
		CreatedBy:   f.creator.ID,
		CreatedAt:   time.Now().UTC(),
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    f.creator.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, f.store.CreateTrigger(ctx, trLegacy))
	recLegacyGet := f.doTrigger(t, f.creatorAuthCtx(), http.MethodGet, basePath+"/"+trLegacy.ID, nil)
	require.Equal(t, http.StatusOK, recLegacyGet.Code, recLegacyGet.Body.String())
	var legacyGetResp TriggerResponse
	require.NoError(t, json.Unmarshal(recLegacyGet.Body.Bytes(), &legacyGetResp))
	assert.Equal(t, DispatchAgentGitHubTokenUserPreferred, legacyGetResp.Action.GithubToken,
		"Condition A: GET must return effective normalized githubToken")

	// 3. Lower project scion.io/max-agent-role to readonly.
	f.setProjectAnnotation(t, projectSettingMaxAgentRole, string(AgentRoleReadOnly))

	defURL := basePath + "/" + defResp.ID
	expURL := basePath + "/" + expResp.ID

	// (a) GET defaulted rule shows stored baseline beside effectiveAgentRole=readonly.
	recGet := f.doTrigger(t, f.creatorAuthCtx(), http.MethodGet, defURL, nil)
	require.Equal(t, http.StatusOK, recGet.Code, recGet.Body.String())
	var getResp TriggerResponse
	require.NoError(t, json.Unmarshal(recGet.Body.Bytes(), &getResp))
	assert.Equal(t, string(AgentRoleBaseline), getResp.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, getResp.Action.AgentRoleSource)
	assert.Equal(t, string(AgentRoleReadOnly), getResp.Action.EffectiveAgentRole)

	// (b) Pause + resume defaulted rule -> 200, stored unchanged, effective shown capped.
	recPause := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, defURL+"/pause", nil)
	require.Equal(t, http.StatusOK, recPause.Code, recPause.Body.String())
	recResume := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, defURL+"/resume", nil)
	require.Equal(t, http.StatusOK, recResume.Code, recResume.Body.String())
	var resumeResp TriggerResponse
	require.NoError(t, json.Unmarshal(recResume.Body.Bytes(), &resumeResp))
	assert.Equal(t, string(AgentRoleBaseline), resumeResp.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, resumeResp.Action.AgentRoleSource)
	assert.Equal(t, string(AgentRoleReadOnly), resumeResp.Action.EffectiveAgentRole)

	// (c1) Non-dispatch unrelated edit (description) -> 200, revision unchanged, stored unchanged, effective capped.
	revBeforeDesc := resumeResp.AuthorizationRevision
	newDesc := "updated description under lowered cap"
	recDesc := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, defURL, UpdateTriggerRequest{
		Description: &newDesc,
	})
	require.Equal(t, http.StatusOK, recDesc.Code, recDesc.Body.String())
	var descResp TriggerResponse
	require.NoError(t, json.Unmarshal(recDesc.Body.Bytes(), &descResp))
	assert.Equal(t, revBeforeDesc, descResp.AuthorizationRevision, "non-dispatch edit must not bump revision")
	assert.Equal(t, string(AgentRoleBaseline), descResp.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, descResp.Action.AgentRoleSource)
	assert.Equal(t, string(AgentRoleReadOnly), descResp.Action.EffectiveAgentRole)

	// (c2) Dispatch-affecting unrelated edit (match) -> 200, stored unchanged, effective capped.
	matchTypesC2 := []string{"webhook.received", "webhook.other"}
	recMatch := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, defURL, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Types: &matchTypesC2},
	})
	require.Equal(t, http.StatusOK, recMatch.Code, recMatch.Body.String())
	var matchResp TriggerResponse
	require.NoError(t, json.Unmarshal(recMatch.Body.Bytes(), &matchResp))
	assert.Equal(t, string(AgentRoleBaseline), matchResp.Action.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, matchResp.Action.AgentRoleSource)
	assert.Equal(t, string(AgentRoleReadOnly), matchResp.Action.EffectiveAgentRole)

	// Verify stored payload in DB was never rewritten to readonly.
	trAfter, err := f.store.GetTrigger(ctx, defResp.ID)
	require.NoError(t, err)
	var pAfter DispatchAgentEventPayload
	require.NoError(t, json.Unmarshal([]byte(trAfter.Actions[0].Payload), &pAfter))
	assert.Equal(t, string(AgentRoleBaseline), pAfter.AgentRole)
	assert.Equal(t, AgentRoleSourceInstallationDefault, pAfter.AgentRoleSource)

	// (d) Explicit role above lowered cap is still REFUSED (403) on resume and on match PATCH.
	recExpPause := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, expURL+"/pause", nil)
	require.Equal(t, http.StatusOK, recExpPause.Code, recExpPause.Body.String())
	recExpResume := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, expURL+"/resume", nil)
	require.Equal(t, http.StatusForbidden, recExpResume.Code, recExpResume.Body.String())
	assert.Contains(t, recExpResume.Body.String(), "project maximum")

	matchTypesExp := []string{"webhook.received", "webhook.other"}
	recExpMatch := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, expURL, UpdateTriggerRequest{
		Match: &TriggerMatchPatchSpec{Types: &matchTypesExp},
	})
	require.Equal(t, http.StatusForbidden, recExpMatch.Code, recExpMatch.Body.String())
	assert.Contains(t, recExpMatch.Body.String(), "project maximum")

	// Also verify LIST returns normalized effective githubToken and capped effectiveAgentRole (N-2 / Condition A).
	recList := f.doTrigger(t, f.creatorAuthCtx(), http.MethodGet, basePath, nil)
	require.Equal(t, http.StatusOK, recList.Code, recList.Body.String())
	var listResp struct {
		Triggers []TriggerResponse `json:"triggers"`
	}
	require.NoError(t, json.Unmarshal(recList.Body.Bytes(), &listResp))
	foundDef, foundLegacy := false, false
	for _, item := range listResp.Triggers {
		switch item.ID {
		case defResp.ID:
			foundDef = true
			assert.Equal(t, string(AgentRoleBaseline), item.Action.AgentRole)
			assert.Equal(t, string(AgentRoleReadOnly), item.Action.EffectiveAgentRole)
		case trLegacy.ID:
			foundLegacy = true
			assert.Equal(t, DispatchAgentGitHubTokenUserPreferred, item.Action.GithubToken)
		}
	}
	assert.True(t, foundDef && foundLegacy, "LIST must include both defaulted and legacy triggers")
}

// TestInstallationAgentDefaultRole_PathRegistryInvariant is a property test
// over ONE single registry of trigger lifecycle and re-authorization paths
// (ptone/scion#9837 §8, Review-3 RQ-B/RQ-C/RQ-D/O-1).
//
// Invariant asserted uniformly for every entry in the registry:
//   - If allowedCause == "": stored (agentRole, agentRoleSource) MUST be
//     unchanged and 0 trigger_agent_role_change audits emitted.
//   - If allowedCause != "" (PATCH causes: token_change, explicit_set, clear):
//     stored (agentRole, agentRoleSource) MUST match expected values and
//     EXACTLY 1 trigger_agent_role_change audit MUST be emitted with that cause.
func TestInstallationAgentDefaultRole_PathRegistryInvariant(t *testing.T) {
	f := newInstDefaultRoleFixture(t, "path-registry")
	ctx := context.Background()
	basePath := "/api/v1/projects/" + f.proj.ID + "/triggers"

	// Associate GitHub App installation on f.proj (inlined, zero cross-shard helpers).
	const instID int64 = 983702
	require.NoError(t, f.store.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
		InstallationID: instID,
		AccountLogin:   "octo",
		AccountType:    "Organization",
		AppID:          1,
		Repositories:   []string{"octo/repo"},
		Status:         store.GitHubInstallationStatusActive,
	}))
	sysAdmin := &store.User{
		ID:          uuid.NewString(),
		Email:       "reg-admin@test.com",
		DisplayName: "Reg Admin",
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
		Remote:         "github.com/octo/repo",
		BoundBy:        sysAdmin.ID,
		BoundAt:        time.Now().UTC(),
	})
	require.NoError(t, err)
	instCopy := instID
	proj, err := f.store.GetProject(ctx, f.proj.ID)
	require.NoError(t, err)
	proj.GitRemote = "https://github.com/octo/repo.git"
	proj.GitHubInstallationID = &instCopy
	if proj.Annotations == nil {
		proj.Annotations = map[string]string{}
	}
	proj.Annotations[githubInstallationBindingAnnotation] = string(bindRaw)
	require.NoError(t, f.store.UpdateProject(ctx, proj))
	f.srv.invalidateGitHubAssociation(f.proj.ID)

	// Seed a synthetic github event for render preview.
	evID := uuid.NewString()
	require.NoError(t, f.store.CreateTriggerEvent(ctx, &store.TriggerEvent{
		ID:         evID,
		ProjectID:  f.proj.ID,
		SourceKind: store.TriggerSourceKindGitHub,
		SourceID:   "983702",
		DedupKey:   evID,
		Type:       "github.pull_request.opened",
		Subject:    "pr-1",
		Payload:    `{"number":1}`,
		Attributes: map[string]string{"signature_mode": store.WebhookSignatureModeScionV1},
		ReceivedAt: time.Now().UTC(),
	}))

	// Create 1: github installation-defaulted trigger (baseline / installation_default).
	recCreate := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, CreateTriggerRequest{
		Name:   "reg-gh-defaulted",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindGitHub},
		Match:  &TriggerMatchSpec{Types: []string{"github.pull_request.opened"}},
		Action: TriggerActionSpec{
			Type:     store.TriggerActionDispatchAgent,
			Template: "developer",
			Task:     "triage",
		},
	})
	require.Equal(t, http.StatusCreated, recCreate.Code, recCreate.Body.String())
	var ghRule TriggerResponse
	require.NoError(t, json.Unmarshal(recCreate.Body.Bytes(), &ghRule))
	require.Equal(t, string(AgentRoleBaseline), ghRule.Action.AgentRole)
	require.Equal(t, AgentRoleSourceInstallationDefault, ghRule.Action.AgentRoleSource)

	// Raise project installation default to full AFTER create so any unintended
	// re-resolution would visibly widen baseline -> full.
	f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, string(AgentRoleFull))

	// Create 2: pre-PR empty-role user_preferred rule (RQ-C).
	emptyRoleRaw, err := json.Marshal(DispatchAgentEventPayload{
		Template:    "developer",
		Task:        "legacy-ladder",
		GithubToken: DispatchAgentGitHubTokenUserPreferred,
	})
	require.NoError(t, err)
	trEmptyUserPref := &store.Trigger{
		ID:          uuid.NewString(),
		ProjectID:   f.proj.ID,
		Name:        "reg-pre-pr-empty-role-user-pref",
		SourceKind:  store.TriggerSourceKindWebhook,
		SourceID:    f.endpoint.ID,
		MatchTypes:  []string{"webhook.received"},
		Actions:     []store.TriggerAction{{Type: store.TriggerActionDispatchAgent, Payload: string(emptyRoleRaw)}},
		SubjectMode: store.TriggerSubjectModeNew,
		Status:      store.TriggerStatusActive,
		CreatedBy:   f.creator.ID,
		CreatedAt:   time.Now().UTC(),
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    f.creator.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, f.store.CreateTrigger(ctx, trEmptyUserPref))

	// Create 3: legacy noAuth: true row with stored agentRole == "" (ptone/scion#10412 L1).
	legacyNoAuthRaw, err := json.Marshal(DispatchAgentEventPayload{
		Template:    "developer",
		Task:        "legacy-noauth",
		GithubToken: DispatchAgentGitHubTokenUserPreferred,
		NoAuth:      true,
	})
	require.NoError(t, err)
	trLegacyNoAuth := &store.Trigger{
		ID:          uuid.NewString(),
		ProjectID:   f.proj.ID,
		Name:        "reg-legacy-noauth-empty-role",
		SourceKind:  store.TriggerSourceKindWebhook,
		SourceID:    f.endpoint.ID,
		MatchTypes:  []string{"webhook.received"},
		Actions:     []store.TriggerAction{{Type: store.TriggerActionDispatchAgent, Payload: string(legacyNoAuthRaw)}},
		SubjectMode: store.TriggerSubjectModeNew,
		Status:      store.TriggerStatusActive,
		CreatedBy:   f.creator.ID,
		CreatedAt:   time.Now().UTC(),
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    f.creator.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, f.store.CreateTrigger(ctx, trLegacyNoAuth))

	readStored := func(t *testing.T, trID string) (string, string) {
		t.Helper()
		tr, gErr := f.store.GetTrigger(ctx, trID)
		require.NoError(t, gErr)
		var p DispatchAgentEventPayload
		require.NoError(t, json.Unmarshal([]byte(tr.Actions[0].Payload), &p))
		return p.AgentRole, p.AgentRoleSource
	}

	countAudits := func(t *testing.T, trID string) []*store.MutationAuditRecord {
		t.Helper()
		recs, _, lErr := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: mutationTypeTriggerAgentRoleChange,
			TargetID:     trID,
			Limit:        50,
		})
		require.NoError(t, lErr)
		return recs
	}

	countAuthoringAudits := func(t *testing.T, trID string) []*store.MutationAuditRecord {
		t.Helper()
		var out []*store.MutationAuditRecord
		for _, kind := range []string{
			triggerhandlers.TriggerMutationTypeCreate,
			triggerhandlers.TriggerMutationTypeUpdate,
			triggerhandlers.TriggerMutationTypeResume,
			triggerhandlers.TriggerMutationTypeNormalise,
		} {
			recs, _, lErr := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
				MutationType: kind,
				TargetType:   "trigger",
				TargetID:     trID,
				Limit:        50,
			})
			require.NoError(t, lErr)
			out = append(out, recs...)
		}
		return out
	}

	type rolePathCase struct {
		name              string
		triggerID         string
		allowedCause      dispatchRoleChangeCause
		expectedRole      string
		expectedSource    string
		expectedAuditKind string
		run               func(t *testing.T)
	}

	ghURL := basePath + "/" + ghRule.ID
	emptyURL := basePath + "/" + trEmptyUserPref.ID
	legacyNoAuthURL := basePath + "/" + trLegacyNoAuth.ID

	registry := []rolePathCase{
		{
			name:              "patch_description_unrelated",
			triggerID:         ghRule.ID,
			expectedRole:      string(AgentRoleBaseline),
			expectedSource:    AgentRoleSourceInstallationDefault,
			expectedAuditKind: triggerhandlers.TriggerMutationTypeUpdate,
			run: func(t *testing.T) {
				d := "unrelated description edit"
				rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, ghURL, UpdateTriggerRequest{Description: &d})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			},
		},
		{
			name:              "patch_match_only_on_defaulted",
			triggerID:         ghRule.ID,
			expectedRole:      string(AgentRoleBaseline),
			expectedSource:    AgentRoleSourceInstallationDefault,
			expectedAuditKind: triggerhandlers.TriggerMutationTypeUpdate,
			run: func(t *testing.T) {
				mt := []string{"github.pull_request.opened", "github.pull_request.synchronize"}
				rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, ghURL, UpdateTriggerRequest{Match: &TriggerMatchPatchSpec{Types: &mt}})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			},
		},
		{
			name:           "pause_on_defaulted",
			triggerID:      ghRule.ID,
			expectedRole:   string(AgentRoleBaseline),
			expectedSource: AgentRoleSourceInstallationDefault,
			run: func(t *testing.T) {
				rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, ghURL+"/pause", nil)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			},
		},
		{
			name:              "resume_on_defaulted",
			triggerID:         ghRule.ID,
			expectedRole:      string(AgentRoleBaseline),
			expectedSource:    AgentRoleSourceInstallationDefault,
			expectedAuditKind: triggerhandlers.TriggerMutationTypeResume,
			run: func(t *testing.T) {
				rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, ghURL+"/resume", nil)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			},
		},
		{
			name:              "patch_echo_installation_role",
			triggerID:         ghRule.ID,
			expectedRole:      string(AgentRoleBaseline),
			expectedSource:    AgentRoleSourceInstallationDefault,
			expectedAuditKind: triggerhandlers.TriggerMutationTypeUpdate,
			run: func(t *testing.T) {
				rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, ghURL, UpdateTriggerRequest{
					Action: &TriggerActionSpec{
						Type:        store.TriggerActionDispatchAgent,
						Template:    "developer",
						Task:        "triage-echo",
						GithubToken: DispatchAgentGitHubTokenInstallation,
						AgentRole:   string(AgentRoleBaseline),
					},
				})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			},
		},
		{
			name:              "patch_default_token_empty_with_echoed_role_RQ_B",
			triggerID:         ghRule.ID,
			expectedRole:      string(AgentRoleBaseline),
			expectedSource:    AgentRoleSourceInstallationDefault,
			expectedAuditKind: triggerhandlers.TriggerMutationTypeUpdate,
			run: func(t *testing.T) {
				// Covers CLI --github-token "", web "Default" option, and raw PATCH with githubToken: "" + echoed role.
				rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, ghURL, UpdateTriggerRequest{
					Action: &TriggerActionSpec{
						Type:        store.TriggerActionDispatchAgent,
						Template:    "developer",
						Task:        "triage-default-selection",
						GithubToken: "",
						AgentRole:   string(AgentRoleBaseline),
					},
				})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			},
		},
		{
			name:           "render_preview_on_defaulted_and_RQ_D_cap_read_only",
			triggerID:      ghRule.ID,
			expectedRole:   string(AgentRoleBaseline),
			expectedSource: AgentRoleSourceInstallationDefault,
			run: func(t *testing.T) {
				f.setProjectAnnotation(t, projectSettingMaxAgentRole, string(AgentRoleReadOnly))
				defer f.setProjectAnnotation(t, projectSettingMaxAgentRole, "")
				rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, ghURL+"/render?eventId="+evID, nil)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				var rResp TriggerRenderResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rResp))
				assert.Equal(t, string(AgentRoleReadOnly), rResp.EffectiveAgentRole, "render must cap defaulted effectiveAgentRole")
				assert.Equal(t, string(AgentRoleBaseline), rResp.StoredAgentRole, "render must report storedAgentRole separately")
			},
		},
		{
			name:           "fire_on_defaulted_read_only",
			triggerID:      ghRule.ID,
			expectedRole:   string(AgentRoleBaseline),
			expectedSource: AgentRoleSourceInstallationDefault,
			run: func(t *testing.T) {
				tr, gErr := f.store.GetTrigger(ctx, ghRule.ID)
				require.NoError(t, gErr)
				fireID := uuid.NewString()
				req := hubfire.FireRequest{
					ProjectID:  f.proj.ID,
					ActionType: store.TriggerActionDispatchAgent,
					Payload:    tr.Actions[0].Payload,
					Authority: hubfire.RecordedAuthority{
						DefinitionKind: hubfire.DefinitionKindTrigger,
						DefinitionID:   tr.ID,
						FireID:         fireID,
						Attribution:    tr.InitiatorAttribution,
						Ceiling:        tr.AuthorityCeiling,
					},
					Event: &hubfire.FireEvent{
						ID:         uuid.NewString(),
						ProjectID:  f.proj.ID,
						SourceKind: store.TriggerSourceKindGitHub,
						Type:       "github.pull_request.opened",
						Subject:    "s-" + fireID,
						ReceivedAt: time.Now().UTC(),
						Attributes: map[string]string{"signature_mode": store.WebhookSignatureModeScionV1, "delivery": fireID},
						Trigger:    &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name, SubjectMode: store.TriggerSubjectModeNew},
					},
					FireAt: time.Now().UTC(),
				}
				fireAuth := FireAuthority{
					Recorded:      req.Authority,
					PrincipalKind: store.DelegationPrincipalUser,
					PrincipalID:   f.creator.ID,
					Revision:      tr.AuthorizationRevision,
				}
				act := &dispatchAgentAction{srv: f.srv}
				authz, refusal, aErr := act.Authorize(ctx, req, fireAuth, f.creatorIdentity())
				require.NoError(t, aErr)
				require.Nil(t, refusal)
				out, fErr := act.Fire(ctx, req, authz)
				require.NoError(t, fErr)
				require.Equal(t, hubfire.FireStatusFired, out.Status)
			},
		},
		{
			name:              "resume_on_pre_pr_empty_role_user_preferred_RQ_C",
			triggerID:         trEmptyUserPref.ID,
			expectedRole:      "",
			expectedSource:    "",
			expectedAuditKind: triggerhandlers.TriggerMutationTypeResume,
			run: func(t *testing.T) {
				recP := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, emptyURL+"/pause", nil)
				require.Equal(t, http.StatusOK, recP.Code, recP.Body.String())
				recR := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, emptyURL+"/resume", nil)
				require.Equal(t, http.StatusOK, recR.Code, recR.Body.String())
			},
		},
		{
			name:              "patch_match_only_on_pre_pr_empty_role_user_preferred_RQ_C",
			triggerID:         trEmptyUserPref.ID,
			expectedRole:      "",
			expectedSource:    "",
			expectedAuditKind: triggerhandlers.TriggerMutationTypeUpdate,
			run: func(t *testing.T) {
				mt := []string{"webhook.received", "webhook.other"}
				rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, emptyURL, UpdateTriggerRequest{Match: &TriggerMatchPatchSpec{Types: &mt}})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			},
		},
		{
			name:              "patch_real_token_switch_to_user_preferred",
			triggerID:         ghRule.ID,
			allowedCause:      dispatchRoleCauseTokenChange,
			expectedRole:      string(AgentRoleFull),
			expectedSource:    AgentRoleSourceLadder,
			expectedAuditKind: triggerhandlers.TriggerMutationTypeUpdate,
			run: func(t *testing.T) {
				rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, ghURL, UpdateTriggerRequest{
					Action: &TriggerActionSpec{
						Type:        store.TriggerActionDispatchAgent,
						Template:    "developer",
						Task:        "triage-switched",
						GithubToken: DispatchAgentGitHubTokenUserPreferred,
						AgentRole:   string(AgentRoleBaseline),
					},
				})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			},
		},
		{
			name:              "patch_explicit_set_role",
			triggerID:         ghRule.ID,
			allowedCause:      dispatchRoleCauseExplicitSet,
			expectedRole:      string(AgentRoleReadOnly),
			expectedSource:    AgentRoleSourceExplicit,
			expectedAuditKind: triggerhandlers.TriggerMutationTypeUpdate,
			run: func(t *testing.T) {
				rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, ghURL, UpdateTriggerRequest{
					Action: &TriggerActionSpec{
						Type:        store.TriggerActionDispatchAgent,
						Template:    "developer",
						Task:        "triage-explicit",
						GithubToken: DispatchAgentGitHubTokenUserPreferred,
						AgentRole:   string(AgentRoleReadOnly),
					},
				})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			},
		},
		{
			name:              "patch_explicit_clear_role",
			triggerID:         ghRule.ID,
			allowedCause:      dispatchRoleCauseClear,
			expectedRole:      string(AgentRoleFull),
			expectedSource:    AgentRoleSourceLadder,
			expectedAuditKind: triggerhandlers.TriggerMutationTypeUpdate,
			run: func(t *testing.T) {
				rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, ghURL, UpdateTriggerRequest{
					Action: &TriggerActionSpec{
						Type:        store.TriggerActionDispatchAgent,
						Template:    "developer",
						Task:        "triage-cleared",
						GithubToken: DispatchAgentGitHubTokenUserPreferred,
						AgentRole:   "",
					},
				})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			},
		},
		{
			name:              "patch_noauth_false_to_false_on_legacy_empty_role_L1",
			triggerID:         trEmptyUserPref.ID,
			expectedRole:      "",
			expectedSource:    "",
			expectedAuditKind: triggerhandlers.TriggerMutationTypeUpdate,
			run: func(t *testing.T) {
				rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, emptyURL, UpdateTriggerRequest{
					Action: &TriggerActionSpec{
						Type:        store.TriggerActionDispatchAgent,
						Template:    "developer",
						Task:        "legacy-ladder-edited",
						GithubToken: DispatchAgentGitHubTokenUserPreferred,
						NoAuth:      false,
						AgentRole:   "",
					},
				})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			},
		},
		{
			name:              "patch_noauth_true_to_true_on_legacy_empty_role_L1",
			triggerID:         trLegacyNoAuth.ID,
			expectedRole:      "",
			expectedSource:    "",
			expectedAuditKind: triggerhandlers.TriggerMutationTypeUpdate,
			run: func(t *testing.T) {
				rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, legacyNoAuthURL, UpdateTriggerRequest{
					Action: &TriggerActionSpec{
						Type:        store.TriggerActionDispatchAgent,
						Template:    "developer",
						Task:        "legacy-noauth-still-true",
						GithubToken: DispatchAgentGitHubTokenUserPreferred,
						NoAuth:      true,
						AgentRole:   "",
					},
				})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			},
		},
		{
			name:              "patch_noauth_true_to_false_on_legacy_empty_role_L1",
			triggerID:         trLegacyNoAuth.ID,
			allowedCause:      dispatchRoleCauseNoAuthDropped,
			expectedRole:      string(AgentRoleFull),
			expectedSource:    AgentRoleSourceLadder,
			expectedAuditKind: triggerhandlers.TriggerMutationTypeUpdate,
			run: func(t *testing.T) {
				rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, legacyNoAuthURL, UpdateTriggerRequest{
					Action: &TriggerActionSpec{
						Type:        store.TriggerActionDispatchAgent,
						Template:    "developer",
						Task:        "legacy-noauth-dropped",
						GithubToken: DispatchAgentGitHubTokenUserPreferred,
						NoAuth:      false,
						AgentRole:   "",
					},
				})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			},
		},
	}

	for _, tc := range registry {
		t.Run(tc.name, func(t *testing.T) {
			beforeRole, beforeSource := readStored(t, tc.triggerID)
			beforeAudits := len(countAudits(t, tc.triggerID))
			beforeAuthoringAudits := countAuthoringAudits(t, tc.triggerID)
			beforeAuthoringIDs := make(map[string]bool, len(beforeAuthoringAudits))
			for _, a := range beforeAuthoringAudits {
				beforeAuthoringIDs[a.ID] = true
			}

			tc.run(t)

			afterRole, afterSource := readStored(t, tc.triggerID)
			audits := countAudits(t, tc.triggerID)
			delta := len(audits) - beforeAudits

			var addedAuthoring []*store.MutationAuditRecord
			for _, a := range countAuthoringAudits(t, tc.triggerID) {
				if !beforeAuthoringIDs[a.ID] {
					addedAuthoring = append(addedAuthoring, a)
				}
			}
			if tc.expectedAuditKind == "" {
				assert.Empty(t, addedAuthoring, "non-authoring path %s must emit 0 authoring audits", tc.name)
			} else {
				require.Len(t, addedAuthoring, 1, "authoring path %s must emit exactly 1 %s audit", tc.name, tc.expectedAuditKind)
				assert.Equal(t, tc.expectedAuditKind, addedAuthoring[0].MutationType, "authoring path %s audit kind", tc.name)
			}

			assert.Equal(t, tc.expectedRole, afterRole, "stored agentRole after %s", tc.name)
			assert.Equal(t, tc.expectedSource, afterSource, "stored agentRoleSource after %s", tc.name)

			if tc.allowedCause == "" {
				assert.Equal(t, beforeRole, afterRole, "disallowed path %s must not change role", tc.name)
				assert.Equal(t, beforeSource, afterSource, "disallowed path %s must not change source", tc.name)
				assert.Equal(t, 0, delta, "disallowed path %s must emit 0 trigger_agent_role_change audits", tc.name)
			} else {
				newAudits := audits[beforeAudits:]
				require.Len(t, newAudits, 1, "allowed path %s must emit exactly 1 trigger_agent_role_change audit", tc.name)
				var sum map[string]any
				require.NoError(t, json.Unmarshal([]byte(newAudits[0].AfterSummary), &sum))
				assert.Equal(t, string(tc.allowedCause), sum["cause"])
				assert.Equal(t, beforeRole, sum["agent_role_before"])
				assert.Equal(t, afterRole, sum["agent_role_after"])
				assert.Equal(t, beforeSource, sum["agent_role_source_before"])
				assert.Equal(t, afterSource, sum["agent_role_source_after"])
			}
		})
	}

	// Reset project default-installation-agent-role annotation raised earlier in the
	// registry (for RQ-B echo test) so subsequent O4-4/O4-2 cases observe the default baseline.
	f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, "")

	// Additional registry paths for RQ4-3 (action pairing), RQ4-4 (legacy noAuth),
	// O4-2 (combined token switch + clear cause), and O4-4 (explicit/empty token
	// switch, create, backfill rerun).
	readAllPayloads := func(t *testing.T, triggerID string) []DispatchAgentEventPayload {
		t.Helper()
		tr, gErr := f.store.GetTrigger(ctx, triggerID)
		require.NoError(t, gErr)
		out := make([]DispatchAgentEventPayload, 0, len(tr.Actions))
		for _, a := range tr.Actions {
			if a.Type != store.TriggerActionDispatchAgent {
				continue
			}
			var p DispatchAgentEventPayload
			require.NoError(t, json.Unmarshal([]byte(a.Payload), &p))
			out = append(out, p)
		}
		return out
	}

	specFromPayload := func(p DispatchAgentEventPayload) TriggerActionSpec {
		return TriggerActionSpec{
			Type:            store.TriggerActionDispatchAgent,
			Template:        p.Template,
			Task:            p.Task,
			GithubToken:     p.GithubToken,
			AgentRole:       p.AgentRole,
			AgentRoleSource: p.AgentRoleSource,
			NoAuth:          p.NoAuth,
		}
	}

	// RQ4-3a (fallback): Reorder [A(full, ladder), B(readonly, explicit)] -> [B, A]
	// where A carries defaulted source "ladder" is refused 400 invalid_rule
	// {category: agent_role_pairing} with nothing stored and 0 audits.
	t.Run("rq4_3_reorder_with_defaulted_action_refused_400", func(t *testing.T) {
		rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, map[string]any{
			"name":   "reg-rq43-reorder",
			"source": map[string]any{"kind": store.TriggerSourceKindWebhook, "id": f.endpoint.ID},
			"match":  map[string]any{"types": []string{"webhook.received"}},
			"actions": []map[string]any{
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "a-defaulted", "githubToken": DispatchAgentGitHubTokenUserPreferred},
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "b-explicit", "githubToken": DispatchAgentGitHubTokenUserPreferred, "agentRole": string(AgentRoleReadOnly)},
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
		before := readAllPayloads(t, tr.ID)
		require.Len(t, before, 2)
		require.Equal(t, string(AgentRoleFull), before[0].AgentRole)
		require.Equal(t, AgentRoleSourceLadder, before[0].AgentRoleSource)
		require.Equal(t, string(AgentRoleReadOnly), before[1].AgentRole)
		require.Equal(t, AgentRoleSourceExplicit, before[1].AgentRoleSource)

		beforeAudits := len(countAudits(t, tr.ID))
		swapped := []TriggerActionSpec{specFromPayload(before[1]), specFromPayload(before[0])}
		rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+tr.ID, UpdateTriggerRequest{Actions: &swapped})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		var apiErr struct {
			Error struct {
				Code    string         `json:"code"`
				Message string         `json:"message"`
				Details map[string]any `json:"details"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &apiErr))
		assert.Equal(t, ErrCodeInvalidRule, apiErr.Error.Code)
		assert.Equal(t, "agent_role_pairing", apiErr.Error.Details["category"])
		assert.Equal(t, "set agentRole explicitly on each dispatch_agent action, or reorder in a separate PATCH", apiErr.Error.Message)
		assert.Equal(t, before, readAllPayloads(t, tr.ID), "refused reorder must store nothing")
		assert.Equal(t, 0, len(countAudits(t, tr.ID))-beforeAudits)
	})

	// RQ4-3b (fallback): Index shift [message, dispatch(empty)] -> [dispatch(empty)]
	// is refused 400 (never takes create branch for non-empty prev list), leaving
	// the empty role untouched with 0 audits.
	t.Run("rq4_3_index_shift_empty_role_refused_400", func(t *testing.T) {
		msgRaw, err := json.Marshal(map[string]any{"agentName": "someone", "message": "hi"})
		require.NoError(t, err)
		emptyRaw, err := json.Marshal(DispatchAgentEventPayload{
			Template:    "developer",
			Task:        "legacy-empty",
			GithubToken: DispatchAgentGitHubTokenUserPreferred,
		})
		require.NoError(t, err)
		trRow := &store.Trigger{
			ID:         uuid.NewString(),
			ProjectID:  f.proj.ID,
			Name:       "reg-rq43-shift",
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   f.endpoint.ID,
			MatchTypes: []string{"webhook.received"},
			Actions: []store.TriggerAction{
				{Type: store.TriggerActionMessage, Payload: string(msgRaw)},
				{Type: store.TriggerActionDispatchAgent, Payload: string(emptyRaw)},
			},
			SubjectMode: store.TriggerSubjectModeNew,
			Status:      store.TriggerStatusActive,
			CreatedBy:   f.creator.ID,
			CreatedAt:   time.Now().UTC(),
			InitiatorAttribution: store.InitiatorAttribution{
				InitiatorPrincipalKind:  store.DelegationPrincipalUser,
				InitiatorPrincipalID:    f.creator.ID,
				InitiatorCredentialKind: store.InitiatorCredentialKindSession,
				AttributionVersion:      1,
				AuthorizationRevision:   1,
			},
			AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
		}
		require.NoError(t, f.store.CreateTrigger(ctx, trRow))

		only := []TriggerActionSpec{{
			Type:        store.TriggerActionDispatchAgent,
			Template:    "developer",
			Task:        "legacy-empty",
			GithubToken: DispatchAgentGitHubTokenUserPreferred,
		}}
		rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+trRow.ID, UpdateTriggerRequest{Actions: &only})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "agent_role_pairing")

		after := readAllPayloads(t, trRow.ID)
		require.Len(t, after, 1)
		assert.Equal(t, "", after[0].AgentRole)
		assert.Equal(t, "", after[0].AgentRoleSource)
		assert.Empty(t, countAudits(t, trRow.ID))
	})

	// RQ4-3c: Reorder with a changed defaulted role and no explicit roles is refused
	// with 400 invalid_rule {category: agent_role_pairing}.
	t.Run("rq4_3_reorder_with_changed_defaulted_role_refused_400", func(t *testing.T) {
		rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, map[string]any{
			"name":   "reg-rq43-refuse",
			"source": map[string]any{"kind": store.TriggerSourceKindWebhook, "id": f.endpoint.ID},
			"match":  map[string]any{"types": []string{"webhook.received"}},
			"actions": []map[string]any{
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "a-ladder", "githubToken": DispatchAgentGitHubTokenUserPreferred},
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "b-inst", "githubToken": DispatchAgentGitHubTokenInstallation},
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
		before := readAllPayloads(t, tr.ID)
		require.Len(t, before, 2)

		// Reorder [A, B] -> [B, A] while clearing agentRole on B (no explicit role).
		badReorder := []TriggerActionSpec{
			{Type: store.TriggerActionDispatchAgent, Template: "developer", Task: "b-inst", GithubToken: DispatchAgentGitHubTokenInstallation, AgentRole: ""},
			specFromPayload(before[0]),
		}
		rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+tr.ID, UpdateTriggerRequest{Actions: &badReorder})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		var apiErr struct {
			Error struct {
				Code    string         `json:"code"`
				Message string         `json:"message"`
				Details map[string]any `json:"details"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &apiErr))
		assert.Equal(t, ErrCodeInvalidRule, apiErr.Error.Code)
		assert.Equal(t, "agent_role_pairing", apiErr.Error.Details["category"])
		assert.Equal(t, "set agentRole explicitly on each dispatch_agent action, or reorder in a separate PATCH", apiErr.Error.Message)
		assert.Empty(t, countAudits(t, tr.ID))
		assert.Equal(t, before, readAllPayloads(t, tr.ID), "refused reorder must store nothing")
	})

	// RQ4-3d (fallback): Shifting duplicate defaulted actions past a leading message
	// is refused 400 (nothing stored, 0 audits); shifting with explicit roles succeeds
	// with paired:false explicit_set audits.
	t.Run("rq4_3_duplicate_identical_actions_shift_fallback", func(t *testing.T) {
		msgRaw, err := json.Marshal(map[string]any{"agentName": "someone", "message": "hi"})
		require.NoError(t, err)
		dupRaw, err := json.Marshal(DispatchAgentEventPayload{
			Template:        "developer",
			Task:            "dup",
			GithubToken:     DispatchAgentGitHubTokenUserPreferred,
			AgentRole:       string(AgentRoleFull),
			AgentRoleSource: AgentRoleSourceLadder,
		})
		require.NoError(t, err)
		trRow := &store.Trigger{
			ID:         uuid.NewString(),
			ProjectID:  f.proj.ID,
			Name:       "reg-rq43-dups",
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   f.endpoint.ID,
			MatchTypes: []string{"webhook.received"},
			Actions: []store.TriggerAction{
				{Type: store.TriggerActionMessage, Payload: string(msgRaw)},
				{Type: store.TriggerActionDispatchAgent, Payload: string(dupRaw)},
				{Type: store.TriggerActionDispatchAgent, Payload: string(dupRaw)},
			},
			SubjectMode: store.TriggerSubjectModeNew,
			Status:      store.TriggerStatusActive,
			CreatedBy:   f.creator.ID,
			CreatedAt:   time.Now().UTC(),
			InitiatorAttribution: store.InitiatorAttribution{
				InitiatorPrincipalKind:  store.DelegationPrincipalUser,
				InitiatorPrincipalID:    f.creator.ID,
				InitiatorCredentialKind: store.InitiatorCredentialKindSession,
				AttributionVersion:      1,
				AuthorizationRevision:   1,
			},
			AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
		}
		require.NoError(t, f.store.CreateTrigger(ctx, trRow))
		before := readAllPayloads(t, trRow.ID)
		require.Len(t, before, 2)

		// Echoing defaulted "ladder" sources across an index shift -> 400, 0 audits.
		shifted := []TriggerActionSpec{specFromPayload(before[0]), specFromPayload(before[1])}
		rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+trRow.ID, UpdateTriggerRequest{Actions: &shifted})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "agent_role_pairing")
		assert.Equal(t, before, readAllPayloads(t, trRow.ID))
		assert.Empty(t, countAudits(t, trRow.ID))

		// Setting explicit roles on both actions -> 200, 2 paired:false explicit_set audits.
		explicitShifted := []TriggerActionSpec{
			{Type: store.TriggerActionDispatchAgent, Template: "developer", Task: "dup", GithubToken: DispatchAgentGitHubTokenUserPreferred, AgentRole: string(AgentRoleFull)},
			{Type: store.TriggerActionDispatchAgent, Template: "developer", Task: "dup", GithubToken: DispatchAgentGitHubTokenUserPreferred, AgentRole: string(AgentRoleFull)},
		}
		rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+trRow.ID, UpdateTriggerRequest{Actions: &explicitShifted})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		after := readAllPayloads(t, trRow.ID)
		require.Len(t, after, 2)
		assert.Equal(t, AgentRoleSourceExplicit, after[0].AgentRoleSource)
		assert.Equal(t, AgentRoleSourceExplicit, after[1].AgentRoleSource)
		require.Len(t, countAudits(t, trRow.ID), 2)
	})

	// RQ4-4: Legacy noAuth row with source "" (and noAuth with source "explicit")
	// survive match-only PATCH and resume unchanged with 0 audits.
	t.Run("rq4_4_legacy_noauth_empty_and_explicit_source_unchanged", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			role   string
			source string
		}{
			{name: "legacy_empty_source", role: "", source: ""},
			{name: "explicit_source", role: string(AgentRoleNone), source: AgentRoleSourceExplicit},
		} {
			t.Run(tc.name, func(t *testing.T) {
				raw, err := json.Marshal(DispatchAgentEventPayload{
					Template:        "developer",
					Task:            "na",
					GithubToken:     DispatchAgentGitHubTokenUserPreferred,
					NoAuth:          true,
					AgentRole:       tc.role,
					AgentRoleSource: tc.source,
				})
				require.NoError(t, err)
				trRow := &store.Trigger{
					ID:          uuid.NewString(),
					ProjectID:   f.proj.ID,
					Name:        "reg-rq44-" + tc.name,
					SourceKind:  store.TriggerSourceKindWebhook,
					SourceID:    f.endpoint.ID,
					MatchTypes:  []string{"webhook.received"},
					Actions:     []store.TriggerAction{{Type: store.TriggerActionDispatchAgent, Payload: string(raw)}},
					SubjectMode: store.TriggerSubjectModeNew,
					Status:      store.TriggerStatusActive,
					CreatedBy:   f.creator.ID,
					CreatedAt:   time.Now().UTC(),
					InitiatorAttribution: store.InitiatorAttribution{
						InitiatorPrincipalKind:  store.DelegationPrincipalUser,
						InitiatorPrincipalID:    f.creator.ID,
						InitiatorCredentialKind: store.InitiatorCredentialKindSession,
						AttributionVersion:      1,
						AuthorizationRevision:   1,
					},
					AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
				}
				require.NoError(t, f.store.CreateTrigger(ctx, trRow))

				mt := []string{"webhook.received", "webhook.other"}
				rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+trRow.ID, UpdateTriggerRequest{Match: &TriggerMatchPatchSpec{Types: &mt}})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				recP := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath+"/"+trRow.ID+"/pause", nil)
				require.Equal(t, http.StatusOK, recP.Code, recP.Body.String())
				recR := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath+"/"+trRow.ID+"/resume", nil)
				require.Equal(t, http.StatusOK, recR.Code, recR.Body.String())

				afterRole, afterSource := readStored(t, trRow.ID)
				assert.Equal(t, tc.role, afterRole)
				assert.Equal(t, tc.source, afterSource)
				assert.Empty(t, countAudits(t, trRow.ID))
			})
		}
	})

	// O4-4a: Token switch on an explicit role keeps the explicit role unchanged with 0 audits.
	t.Run("o4_4_token_switch_on_explicit_role_unchanged", func(t *testing.T) {
		rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, CreateTriggerRequest{
			Name:   "reg-o44-explicit-switch",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindGitHub},
			Match:  &TriggerMatchSpec{Types: []string{"github.pull_request.opened"}},
			Action: TriggerActionSpec{
				Type:        store.TriggerActionDispatchAgent,
				Template:    "developer",
				Task:        "triage",
				GithubToken: DispatchAgentGitHubTokenInstallation,
				AgentRole:   string(AgentRoleReadOnly),
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))

		rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+tr.ID, UpdateTriggerRequest{
			Action: &TriggerActionSpec{
				Type:        store.TriggerActionDispatchAgent,
				Template:    "developer",
				Task:        "triage",
				GithubToken: DispatchAgentGitHubTokenUserPreferred,
				AgentRole:   string(AgentRoleReadOnly),
			},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		afterRole, afterSource := readStored(t, tr.ID)
		assert.Equal(t, string(AgentRoleReadOnly), afterRole)
		assert.Equal(t, AgentRoleSourceExplicit, afterSource)
		assert.Empty(t, countAudits(t, tr.ID))
	})

	// O4-4b: Token switch on a pre-PR empty-role row resolves concretely with cause token_change (1 audit).
	t.Run("o4_4_token_switch_on_empty_role_resolves_with_audit", func(t *testing.T) {
		raw, err := json.Marshal(DispatchAgentEventPayload{
			Template:    "developer",
			Task:        "empty-switch",
			GithubToken: DispatchAgentGitHubTokenUserPreferred,
		})
		require.NoError(t, err)
		trRow := &store.Trigger{
			ID:          uuid.NewString(),
			ProjectID:   f.proj.ID,
			Name:        "reg-o44-empty-switch",
			SourceKind:  store.TriggerSourceKindGitHub,
			MatchTypes:  []string{"github.pull_request.opened"},
			Actions:     []store.TriggerAction{{Type: store.TriggerActionDispatchAgent, Payload: string(raw)}},
			SubjectMode: store.TriggerSubjectModeNew,
			Status:      store.TriggerStatusActive,
			CreatedBy:   f.creator.ID,
			CreatedAt:   time.Now().UTC(),
			InitiatorAttribution: store.InitiatorAttribution{
				InitiatorPrincipalKind:  store.DelegationPrincipalUser,
				InitiatorPrincipalID:    f.creator.ID,
				InitiatorCredentialKind: store.InitiatorCredentialKindSession,
				AttributionVersion:      1,
				AuthorizationRevision:   1,
			},
			AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
		}
		require.NoError(t, f.store.CreateTrigger(ctx, trRow))

		rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+trRow.ID, UpdateTriggerRequest{
			Action: &TriggerActionSpec{
				Type:        store.TriggerActionDispatchAgent,
				Template:    "developer",
				Task:        "empty-switch",
				GithubToken: DispatchAgentGitHubTokenInstallation,
				AgentRole:   "",
			},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		afterRole, afterSource := readStored(t, trRow.ID)
		assert.Equal(t, string(AgentRoleBaseline), afterRole)
		assert.Equal(t, AgentRoleSourceInstallationDefault, afterSource)
		audits := countAudits(t, trRow.ID)
		require.Len(t, audits, 1)
		var sum map[string]any
		require.NoError(t, json.Unmarshal([]byte(audits[0].AfterSummary), &sum))
		assert.Equal(t, string(dispatchRoleCauseTokenChange), sum["cause"])
		assert.Equal(t, "", sum["agent_role_before"])
		assert.Equal(t, string(AgentRoleBaseline), sum["agent_role_after"])
	})

	// O4-4c: Create (POST) is an allowed initial-resolution cause (0 change audits).
	t.Run("o4_4_create_stores_initial_role_zero_change_audits", func(t *testing.T) {
		rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, CreateTriggerRequest{
			Name:   "reg-o44-create",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindGitHub},
			Match:  &TriggerMatchSpec{Types: []string{"github.pull_request.opened"}},
			Action: TriggerActionSpec{
				Type:     store.TriggerActionDispatchAgent,
				Template: "developer",
				Task:     "triage",
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
		role, source := readStored(t, tr.ID)
		assert.Equal(t, string(AgentRoleBaseline), role)
		assert.Equal(t, AgentRoleSourceInstallationDefault, source)
		assert.Empty(t, countAudits(t, tr.ID))
	})

	// O4-4d: Backfill rerun is idempotent (0 updated, 0 role-change audits).
	t.Run("o4_4_backfill_rerun_idempotent_zero_audits", func(t *testing.T) {
		_, err := f.srv.BackfillInstallationTriggerAgentRoles(ctx)
		require.NoError(t, err)
		beforeAudits := len(countAudits(t, ghRule.ID))
		res, err := f.srv.BackfillInstallationTriggerAgentRoles(ctx)
		require.NoError(t, err)
		assert.Empty(t, res.Updated, "second backfill run must be idempotent")
		assert.Equal(t, beforeAudits, len(countAudits(t, ghRule.ID)))
	})

	// O4-2: Combined token switch + explicit clear in one PATCH records cause=clear
	// from nextDispatchRole (one source of truth, not re-derived token_change).
	t.Run("o4_2_combined_token_switch_and_clear_records_clear_cause", func(t *testing.T) {
		rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, CreateTriggerRequest{
			Name:   "reg-o42-switch-clear",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindGitHub},
			Match:  &TriggerMatchSpec{Types: []string{"github.pull_request.opened"}},
			Action: TriggerActionSpec{
				Type:        store.TriggerActionDispatchAgent,
				Template:    "developer",
				Task:        "triage",
				GithubToken: DispatchAgentGitHubTokenInstallation,
				AgentRole:   string(AgentRoleReadOnly),
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))

		rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+tr.ID, UpdateTriggerRequest{
			Action: &TriggerActionSpec{
				Type:        store.TriggerActionDispatchAgent,
				Template:    "developer",
				Task:        "triage",
				GithubToken: DispatchAgentGitHubTokenUserPreferred,
				AgentRole:   "",
			},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		afterRole, afterSource := readStored(t, tr.ID)
		assert.Equal(t, string(AgentRoleFull), afterRole)
		assert.Equal(t, AgentRoleSourceLadder, afterSource)
		audits := countAudits(t, tr.ID)
		require.Len(t, audits, 1)
		var sum map[string]any
		require.NoError(t, json.Unmarshal([]byte(audits[0].AfterSummary), &sum))
		assert.Equal(t, string(dispatchRoleCauseClear), sum["cause"])
	})

	// RQ5-1 P3: In-place explicit role swap at unchanged positions/content ->
	// index pairing, 2 explicit_set audits.
	t.Run("rq5_1_p3_in_place_explicit_swap", func(t *testing.T) {
		rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, map[string]any{
			"name":   "reg-rq51-p3",
			"source": map[string]any{"kind": store.TriggerSourceKindWebhook, "id": f.endpoint.ID},
			"match":  map[string]any{"types": []string{"webhook.received"}},
			"actions": []map[string]any{
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "x", "githubToken": DispatchAgentGitHubTokenUserPreferred, "agentRole": string(AgentRoleFull)},
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "y", "githubToken": DispatchAgentGitHubTokenUserPreferred, "agentRole": string(AgentRoleReadOnly)},
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
		before := readAllPayloads(t, tr.ID)
		n0 := len(countAudits(t, tr.ID))

		x, y := specFromPayload(before[0]), specFromPayload(before[1])
		x.AgentRole, y.AgentRole = string(AgentRoleReadOnly), string(AgentRoleFull)
		specs := []TriggerActionSpec{x, y}
		rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+tr.ID, UpdateTriggerRequest{Actions: &specs})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		after := readAllPayloads(t, tr.ID)
		assert.Equal(t, string(AgentRoleReadOnly), after[0].AgentRole)
		assert.Equal(t, AgentRoleSourceExplicit, after[0].AgentRoleSource)
		assert.Equal(t, string(AgentRoleFull), after[1].AgentRole)
		assert.Equal(t, AgentRoleSourceExplicit, after[1].AgentRoleSource)
		newAudits := countAudits(t, tr.ID)[n0:]
		require.Len(t, newAudits, 2)
		for _, a := range newAudits {
			var sum map[string]any
			require.NoError(t, json.Unmarshal([]byte(a.AfterSummary), &sum))
			assert.Equal(t, string(dispatchRoleCauseExplicitSet), sum["cause"])
		}
	})

	// RQ5-1 P3b: Same in-place explicit swap with agentRoleSource omitted by API client -> 2 audits.
	t.Run("rq5_1_p3b_in_place_explicit_swap_no_source", func(t *testing.T) {
		rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, map[string]any{
			"name":   "reg-rq51-p3b",
			"source": map[string]any{"kind": store.TriggerSourceKindWebhook, "id": f.endpoint.ID},
			"match":  map[string]any{"types": []string{"webhook.received"}},
			"actions": []map[string]any{
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "x", "githubToken": DispatchAgentGitHubTokenUserPreferred, "agentRole": string(AgentRoleFull)},
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "y", "githubToken": DispatchAgentGitHubTokenUserPreferred, "agentRole": string(AgentRoleReadOnly)},
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
		before := readAllPayloads(t, tr.ID)
		n0 := len(countAudits(t, tr.ID))

		x, y := specFromPayload(before[0]), specFromPayload(before[1])
		x.AgentRole, y.AgentRole = string(AgentRoleReadOnly), string(AgentRoleFull)
		x.AgentRoleSource, y.AgentRoleSource = "", ""
		specs := []TriggerActionSpec{x, y}
		rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+tr.ID, UpdateTriggerRequest{Actions: &specs})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		after := readAllPayloads(t, tr.ID)
		assert.Equal(t, string(AgentRoleReadOnly), after[0].AgentRole)
		assert.Equal(t, string(AgentRoleFull), after[1].AgentRole)
		newAudits := countAudits(t, tr.ID)[n0:]
		require.Len(t, newAudits, 2)
	})

	// RQ5-1 P4: In-place token swap between ladder and installation_default actions ->
	// both re-resolve with 2 token_change audits.
	t.Run("rq5_1_p4_in_place_token_swap", func(t *testing.T) {
		f.setHubRoleDefaults(string(AgentRoleReadOnly), "")
		defer f.setHubRoleDefaults("", "")
		rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, map[string]any{
			"name":   "reg-rq51-p4",
			"source": map[string]any{"kind": store.TriggerSourceKindWebhook, "id": f.endpoint.ID},
			"match":  map[string]any{"types": []string{"webhook.received"}},
			"actions": []map[string]any{
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "x", "githubToken": DispatchAgentGitHubTokenUserPreferred},
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "y", "githubToken": DispatchAgentGitHubTokenInstallation},
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
		before := readAllPayloads(t, tr.ID)
		n0 := len(countAudits(t, tr.ID))

		x, y := specFromPayload(before[0]), specFromPayload(before[1])
		x.GithubToken, y.GithubToken = y.GithubToken, x.GithubToken
		specs := []TriggerActionSpec{x, y}
		rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+tr.ID, UpdateTriggerRequest{Actions: &specs})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		after := readAllPayloads(t, tr.ID)
		assert.Equal(t, string(AgentRoleReadOnly), after[0].AgentRole)
		assert.Equal(t, AgentRoleSourceInstallationDefault, after[0].AgentRoleSource)
		assert.Equal(t, string(AgentRoleFull), after[1].AgentRole)
		assert.Equal(t, AgentRoleSourceLadder, after[1].AgentRoleSource)
		newAudits := countAudits(t, tr.ID)[n0:]
		require.Len(t, newAudits, 2)
		for _, a := range newAudits {
			var sum map[string]any
			require.NoError(t, json.Unmarshal([]byte(a.AfterSummary), &sum))
			assert.Equal(t, string(dispatchRoleCauseTokenChange), sum["cause"])
		}
	})

	// RQ5-1 P9: In-place task text edit on action 0 + explicit role change on action 1 ->
	// order unchanged, action 0 keeps its defaulted role/source, action 1 gets 1 explicit_set audit.
	t.Run("rq5_1_p9_task_edit_plus_role_change", func(t *testing.T) {
		rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, map[string]any{
			"name":   "reg-rq51-p9",
			"source": map[string]any{"kind": store.TriggerSourceKindWebhook, "id": f.endpoint.ID},
			"match":  map[string]any{"types": []string{"webhook.received"}},
			"actions": []map[string]any{
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "x", "githubToken": DispatchAgentGitHubTokenUserPreferred},
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "y", "githubToken": DispatchAgentGitHubTokenUserPreferred, "agentRole": string(AgentRoleReadOnly)},
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
		before := readAllPayloads(t, tr.ID)
		n0 := len(countAudits(t, tr.ID))

		x, y := specFromPayload(before[0]), specFromPayload(before[1])
		x.Task = "x-edited"
		y.AgentRole = string(AgentRoleBaseline)
		specs := []TriggerActionSpec{x, y}
		rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+tr.ID, UpdateTriggerRequest{Actions: &specs})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		after := readAllPayloads(t, tr.ID)
		assert.Equal(t, before[0].AgentRole, after[0].AgentRole)
		assert.Equal(t, before[0].AgentRoleSource, after[0].AgentRoleSource)
		assert.Equal(t, string(AgentRoleBaseline), after[1].AgentRole)
		assert.Equal(t, AgentRoleSourceExplicit, after[1].AgentRoleSource)
		newAudits := countAudits(t, tr.ID)[n0:]
		require.Len(t, newAudits, 1)
		var sum map[string]any
		require.NoError(t, json.Unmarshal([]byte(newAudits[0].AfterSummary), &sum))
		assert.Equal(t, string(dispatchRoleCauseExplicitSet), sum["cause"])
	})

	// RQ5-1 P10: Client-supplied agentRoleSource is ignored (hub-derived only);
	// swapping (role, source) at unchanged positions must store explicit on Y and write 2 audits.
	t.Run("rq5_1_p10_source_transplant_ignored", func(t *testing.T) {
		rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, map[string]any{
			"name":   "reg-rq51-p10",
			"source": map[string]any{"kind": store.TriggerSourceKindWebhook, "id": f.endpoint.ID},
			"match":  map[string]any{"types": []string{"webhook.received"}},
			"actions": []map[string]any{
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "x", "githubToken": DispatchAgentGitHubTokenUserPreferred},
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "y", "githubToken": DispatchAgentGitHubTokenUserPreferred, "agentRole": string(AgentRoleReadOnly)},
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
		before := readAllPayloads(t, tr.ID)
		n0 := len(countAudits(t, tr.ID))

		x, y := specFromPayload(before[0]), specFromPayload(before[1])
		x.AgentRole, x.AgentRoleSource, y.AgentRole, y.AgentRoleSource = y.AgentRole, y.AgentRoleSource, x.AgentRole, x.AgentRoleSource
		specs := []TriggerActionSpec{x, y}
		rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+tr.ID, UpdateTriggerRequest{Actions: &specs})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		after := readAllPayloads(t, tr.ID)
		assert.Equal(t, string(AgentRoleReadOnly), after[0].AgentRole)
		assert.Equal(t, AgentRoleSourceExplicit, after[0].AgentRoleSource)
		assert.Equal(t, string(AgentRoleFull), after[1].AgentRole)
		assert.Equal(t, AgentRoleSourceExplicit, after[1].AgentRoleSource, "client-supplied ladder source must not transplant onto Y")
		newAudits := countAudits(t, tr.ID)[n0:]
		require.Len(t, newAudits, 2)
		for _, a := range newAudits {
			var sum map[string]any
			require.NoError(t, json.Unmarshal([]byte(a.AfterSummary), &sum))
			assert.Equal(t, string(dispatchRoleCauseExplicitSet), sum["cause"])
		}
	})

	// O5-3 (M4): Positional-unsafe explicit reorder enforces caller authoring authority —
	// reordering an explicit full action after project max-agent-role is lowered to readonly must 403.
	t.Run("o5_3_explicit_reorder_enforces_authority_M4", func(t *testing.T) {
		rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, map[string]any{
			"name":   "reg-o53-m4",
			"source": map[string]any{"kind": store.TriggerSourceKindWebhook, "id": f.endpoint.ID},
			"match":  map[string]any{"types": []string{"webhook.received"}},
			"actions": []map[string]any{
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "a-exp-full", "githubToken": DispatchAgentGitHubTokenUserPreferred, "agentRole": string(AgentRoleFull)},
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "b-exp-ro", "githubToken": DispatchAgentGitHubTokenUserPreferred, "agentRole": string(AgentRoleReadOnly)},
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
		before := readAllPayloads(t, tr.ID)

		f.setProjectAnnotation(t, projectSettingMaxAgentRole, string(AgentRoleReadOnly))
		defer f.setProjectAnnotation(t, projectSettingMaxAgentRole, "")

		swapped := []TriggerActionSpec{specFromPayload(before[1]), specFromPayload(before[0])}
		rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+tr.ID, UpdateTriggerRequest{Actions: &swapped})
		require.Equal(t, http.StatusForbidden, rec.Code, "explicit reorder must refuse explicit full above lowered project max: %s", rec.Body.String())
	})

	// O5-3 (M3): prevSourceKind threading — github -> webhook source-kind PATCH on
	// a stored ""-token defaulted row detects the effective token switch (installation -> user_preferred)
	// and records 1 token_change audit.
	t.Run("o5_3_prev_source_kind_github_to_webhook_empty_token_M3", func(t *testing.T) {
		raw, err := json.Marshal(DispatchAgentEventPayload{
			Template:        "developer",
			Task:            "src-switch",
			GithubToken:     "",
			AgentRole:       string(AgentRoleBaseline),
			AgentRoleSource: AgentRoleSourceInstallationDefault,
		})
		require.NoError(t, err)
		trRow := &store.Trigger{
			ID:          uuid.NewString(),
			ProjectID:   f.proj.ID,
			Name:        "reg-o53-m3",
			SourceKind:  store.TriggerSourceKindGitHub,
			MatchTypes:  []string{"github.pull_request.opened"},
			Actions:     []store.TriggerAction{{Type: store.TriggerActionDispatchAgent, Payload: string(raw)}},
			SubjectMode: store.TriggerSubjectModeNew,
			Status:      store.TriggerStatusActive,
			CreatedBy:   f.creator.ID,
			CreatedAt:   time.Now().UTC(),
			InitiatorAttribution: store.InitiatorAttribution{
				InitiatorPrincipalKind:  store.DelegationPrincipalUser,
				InitiatorPrincipalID:    f.creator.ID,
				InitiatorCredentialKind: store.InitiatorCredentialKindSession,
				AttributionVersion:      1,
				AuthorizationRevision:   1,
			},
			AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
		}
		require.NoError(t, f.store.CreateTrigger(ctx, trRow))

		rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+trRow.ID, UpdateTriggerRequest{
			Source: &TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: f.endpoint.ID},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		afterRole, afterSource := readStored(t, trRow.ID)
		assert.Equal(t, string(AgentRoleFull), afterRole)
		assert.Equal(t, AgentRoleSourceLadder, afterSource)
		audits := countAudits(t, trRow.ID)
		require.Len(t, audits, 1)
		var sum map[string]any
		require.NoError(t, json.Unmarshal([]byte(audits[0].AfterSummary), &sum))
		assert.Equal(t, string(dispatchRoleCauseTokenChange), sum["cause"])
		assert.Equal(t, string(AgentRoleBaseline), sum["agent_role_before"])
		assert.Equal(t, string(AgentRoleFull), sum["agent_role_after"])
	})

	// O5-1 (fallback): Reorder with all explicit roles (plus explicit change on B) ->
	// every dispatch_agent action is stored as explicit_set and audited with
	// paired:false, empty before-fields, and new after-fields.
	t.Run("o5_1_reorder_explicit_roles_audits_unpaired", func(t *testing.T) {
		rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, map[string]any{
			"name":   "reg-o51-reorder-explicit",
			"source": map[string]any{"kind": store.TriggerSourceKindWebhook, "id": f.endpoint.ID},
			"match":  map[string]any{"types": []string{"webhook.received"}},
			"actions": []map[string]any{
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "a-exp", "githubToken": DispatchAgentGitHubTokenUserPreferred, "agentRole": string(AgentRoleFull)},
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "b-exp", "githubToken": DispatchAgentGitHubTokenUserPreferred, "agentRole": string(AgentRoleReadOnly)},
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
		before := readAllPayloads(t, tr.ID)
		n0 := len(countAudits(t, tr.ID))

		b := specFromPayload(before[1])
		b.AgentRole = string(AgentRoleBaseline)
		specs := []TriggerActionSpec{b, specFromPayload(before[0])}
		rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+tr.ID, UpdateTriggerRequest{Actions: &specs})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		after := readAllPayloads(t, tr.ID)
		assert.Equal(t, string(AgentRoleBaseline), after[0].AgentRole)
		assert.Equal(t, AgentRoleSourceExplicit, after[0].AgentRoleSource)
		assert.Equal(t, string(AgentRoleFull), after[1].AgentRole)
		assert.Equal(t, AgentRoleSourceExplicit, after[1].AgentRoleSource)

		newAudits := countAudits(t, tr.ID)[n0:]
		require.Len(t, newAudits, 2, "accepted explicit reorder must emit 1 paired:false audit per dispatch_agent action")
		for idx, a := range newAudits {
			var sum map[string]any
			require.NoError(t, json.Unmarshal([]byte(a.AfterSummary), &sum))
			assert.Equal(t, false, sum["paired"])
			assert.Equal(t, "", sum["agent_role_before"])
			assert.Equal(t, "", sum["agent_role_source_before"])
			assert.Equal(t, after[idx].AgentRole, sum["agent_role_after"])
			assert.Equal(t, AgentRoleSourceExplicit, sum["agent_role_source_after"])
			assert.Equal(t, string(dispatchRoleCauseExplicitSet), sum["cause"])
		}
	})

	// RQ6-1 Q1: Delete C + explicit role change on A colliding with B's (role, source) ->
	// accepted with paired:false explicit_set audits (never 0 audits for A).
	t.Run("rq6_1_q1_delete_plus_role_change_colliding_with_sibling", func(t *testing.T) {
		rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, map[string]any{
			"name":   "reg-rq61-q1",
			"source": map[string]any{"kind": store.TriggerSourceKindWebhook, "id": f.endpoint.ID},
			"match":  map[string]any{"types": []string{"webhook.received"}},
			"actions": []map[string]any{
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "a", "githubToken": DispatchAgentGitHubTokenUserPreferred, "agentRole": string(AgentRoleFull)},
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "b", "githubToken": DispatchAgentGitHubTokenUserPreferred, "agentRole": string(AgentRoleReadOnly)},
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "c", "githubToken": DispatchAgentGitHubTokenUserPreferred, "agentRole": string(AgentRoleBaseline)},
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
		before := readAllPayloads(t, tr.ID)
		n0 := len(countAudits(t, tr.ID))

		a, b := specFromPayload(before[0]), specFromPayload(before[1])
		a.AgentRole = string(AgentRoleReadOnly)
		specs := []TriggerActionSpec{a, b}
		rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+tr.ID, UpdateTriggerRequest{Actions: &specs})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		after := readAllPayloads(t, tr.ID)
		assert.Equal(t, string(AgentRoleReadOnly), after[0].AgentRole)
		assert.Equal(t, AgentRoleSourceExplicit, after[0].AgentRoleSource)
		newAudits := countAudits(t, tr.ID)[n0:]
		require.Len(t, newAudits, 2)
		var sum0 map[string]any
		require.NoError(t, json.Unmarshal([]byte(newAudits[0].AfterSummary), &sum0))
		assert.Equal(t, float64(0), sum0["action_index"])
		assert.Equal(t, false, sum0["paired"])
		assert.Equal(t, string(dispatchRoleCauseExplicitSet), sum0["cause"])
	})

	// RQ6-1 Q1i: Insert N + explicit role change on A colliding with B ->
	// accepted with paired:false explicit_set audits (index 0 audited).
	t.Run("rq6_1_q1i_insert_plus_role_change_colliding_with_sibling", func(t *testing.T) {
		rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, map[string]any{
			"name":   "reg-rq61-q1i",
			"source": map[string]any{"kind": store.TriggerSourceKindWebhook, "id": f.endpoint.ID},
			"match":  map[string]any{"types": []string{"webhook.received"}},
			"actions": []map[string]any{
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "a", "githubToken": DispatchAgentGitHubTokenUserPreferred, "agentRole": string(AgentRoleFull)},
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "b", "githubToken": DispatchAgentGitHubTokenUserPreferred, "agentRole": string(AgentRoleReadOnly)},
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
		before := readAllPayloads(t, tr.ID)
		n0 := len(countAudits(t, tr.ID))

		a, b := specFromPayload(before[0]), specFromPayload(before[1])
		a.AgentRole = string(AgentRoleReadOnly)
		n := TriggerActionSpec{Type: store.TriggerActionDispatchAgent, Template: "developer", Task: "new", GithubToken: DispatchAgentGitHubTokenUserPreferred, AgentRole: string(AgentRoleBaseline)}
		specs := []TriggerActionSpec{a, b, n}
		rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+tr.ID, UpdateTriggerRequest{Actions: &specs})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		after := readAllPayloads(t, tr.ID)
		assert.Equal(t, string(AgentRoleReadOnly), after[0].AgentRole)
		newAudits := countAudits(t, tr.ID)[n0:]
		require.Len(t, newAudits, 3)
		var sum0 map[string]any
		require.NoError(t, json.Unmarshal([]byte(newAudits[0].AfterSummary), &sum0))
		assert.Equal(t, float64(0), sum0["action_index"])
		assert.Equal(t, false, sum0["paired"])
		assert.Equal(t, string(dispatchRoleCauseExplicitSet), sum0["cause"])
	})

	// RQ6-1 Q3: In-place edit colliding with sibling's content key AND role ->
	// audited (never 0 audits for slot 0).
	t.Run("rq6_1_q3_in_place_edit_collides_with_sibling_key", func(t *testing.T) {
		rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, map[string]any{
			"name":   "reg-rq61-q3",
			"source": map[string]any{"kind": store.TriggerSourceKindWebhook, "id": f.endpoint.ID},
			"match":  map[string]any{"types": []string{"webhook.received"}},
			"actions": []map[string]any{
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "a", "githubToken": DispatchAgentGitHubTokenUserPreferred, "agentRole": string(AgentRoleFull)},
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "b", "githubToken": DispatchAgentGitHubTokenUserPreferred, "agentRole": string(AgentRoleReadOnly)},
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
		before := readAllPayloads(t, tr.ID)
		n0 := len(countAudits(t, tr.ID))

		a, b := specFromPayload(before[0]), specFromPayload(before[1])
		a.Task = "b"
		a.AgentRole = string(AgentRoleReadOnly)
		specs := []TriggerActionSpec{a, b}
		rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+tr.ID, UpdateTriggerRequest{Actions: &specs})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		after := readAllPayloads(t, tr.ID)
		assert.Equal(t, string(AgentRoleReadOnly), after[0].AgentRole)
		newAudits := countAudits(t, tr.ID)[n0:]
		require.NotEmpty(t, newAudits, "slot 0 full->readonly must be audited")
		var sum0 map[string]any
		require.NoError(t, json.Unmarshal([]byte(newAudits[0].AfterSummary), &sum0))
		assert.Equal(t, float64(0), sum0["action_index"])
		assert.Equal(t, string(dispatchRoleCauseExplicitSet), sum0["cause"])
	})

	// RQ6-1 Case 208: Client sends agentRoleSource:"ladder" on an explicit installation
	// action while shifting indices via a message insert -> 400 invalid_rule
	// {category: agent_role_pairing}, nothing stored, 0 audits.
	t.Run("rq6_1_case208_client_ladder_source_plus_message_insert_refused_400", func(t *testing.T) {
		msgTarget := &store.Agent{
			ID:        uuid.NewString(),
			Slug:      "reg-case208-target",
			Name:      "reg-case208-target",
			ProjectID: f.proj.ID,
			Phase:     string(state.PhaseRunning),
			CreatedBy: f.creator.ID,
			OwnerID:   f.creator.ID,
			Ancestry:  []string{f.creator.ID},
		}
		require.NoError(t, f.store.CreateAgent(ctx, msgTarget))
		rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, map[string]any{
			"name":   "reg-rq61-case208",
			"source": map[string]any{"kind": store.TriggerSourceKindWebhook, "id": f.endpoint.ID},
			"match":  map[string]any{"types": []string{"webhook.received"}},
			"actions": []map[string]any{
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "t1", "githubToken": DispatchAgentGitHubTokenInstallation},
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "t6", "githubToken": DispatchAgentGitHubTokenInstallation, "agentRole": string(AgentRoleFull)},
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "t3", "githubToken": DispatchAgentGitHubTokenUserPreferred},
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
		before := readAllPayloads(t, tr.ID)
		n0 := len(countAudits(t, tr.ID))

		y := specFromPayload(before[1])
		y.AgentRoleSource = AgentRoleSourceLadder // client-supplied spoofed source
		specs := []TriggerActionSpec{
			specFromPayload(before[0]),
			y,
			{Type: store.TriggerActionMessage, AgentID: msgTarget.ID, Message: "hi"},
			specFromPayload(before[2]),
		}
		rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+tr.ID, UpdateTriggerRequest{Actions: &specs})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "agent_role_pairing")
		assert.Equal(t, before, readAllPayloads(t, tr.ID), "refused PATCH must store nothing")
		assert.Equal(t, 0, len(countAudits(t, tr.ID))-n0)
	})

	// RQ6-2 Q5: Reorder + token switch (user_preferred -> installation) on a defaulted
	// action -> refused 400 agent_role_pairing (nothing stored, 0 audits; never leaves
	// a ladder role on an installation token).
	t.Run("rq6_2_q5_reorder_plus_token_switch_on_defaulted_refused_400", func(t *testing.T) {
		f.setHubRoleDefaults(string(AgentRoleReadOnly), "")
		defer f.setHubRoleDefaults("", "")
		rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, map[string]any{
			"name":   "reg-rq62-q5",
			"source": map[string]any{"kind": store.TriggerSourceKindWebhook, "id": f.endpoint.ID},
			"match":  map[string]any{"types": []string{"webhook.received"}},
			"actions": []map[string]any{
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "a", "githubToken": DispatchAgentGitHubTokenUserPreferred},
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "b", "githubToken": DispatchAgentGitHubTokenUserPreferred, "agentRole": string(AgentRoleReadOnly)},
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
		before := readAllPayloads(t, tr.ID)
		n0 := len(countAudits(t, tr.ID))

		a, b := specFromPayload(before[0]), specFromPayload(before[1])
		a.GithubToken = DispatchAgentGitHubTokenInstallation
		specs := []TriggerActionSpec{b, a}
		rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+tr.ID, UpdateTriggerRequest{Actions: &specs})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "agent_role_pairing")
		assert.Equal(t, before, readAllPayloads(t, tr.ID), "refused reorder+token-switch must store nothing")
		assert.Equal(t, 0, len(countAudits(t, tr.ID))-n0)
	})

	// Q4 (inherent without stable ids #10209): Swap with both contents edited is
	// indistinguishable from two in-place edits; every changed slot is audited
	// (never 0 audits with a changed stored role).
	t.Run("rq6_q4_swap_with_both_contents_edited_audited", func(t *testing.T) {
		rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, map[string]any{
			"name":   "reg-rq6-q4",
			"source": map[string]any{"kind": store.TriggerSourceKindWebhook, "id": f.endpoint.ID},
			"match":  map[string]any{"types": []string{"webhook.received"}},
			"actions": []map[string]any{
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "a", "githubToken": DispatchAgentGitHubTokenUserPreferred},
				{"type": store.TriggerActionDispatchAgent, "template": "developer", "task": "b", "githubToken": DispatchAgentGitHubTokenUserPreferred, "agentRole": string(AgentRoleReadOnly)},
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var tr TriggerResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tr))
		before := readAllPayloads(t, tr.ID)
		n0 := len(countAudits(t, tr.ID))

		a, b := specFromPayload(before[0]), specFromPayload(before[1])
		a.Task, b.Task = "a2", "b2"
		specs := []TriggerActionSpec{b, a}
		rec = f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+tr.ID, UpdateTriggerRequest{Actions: &specs})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		after := readAllPayloads(t, tr.ID)
		require.Len(t, after, 2)
		assert.Equal(t, string(AgentRoleReadOnly), after[0].AgentRole)
		assert.Equal(t, AgentRoleSourceExplicit, after[0].AgentRoleSource)
		assert.Equal(t, string(AgentRoleFull), after[1].AgentRole)
		assert.Equal(t, AgentRoleSourceExplicit, after[1].AgentRoleSource)

		newAudits := countAudits(t, tr.ID)[n0:]
		require.Len(t, newAudits, 2, "every changed slot must be audited")
		var sum0, sum1 map[string]any
		require.NoError(t, json.Unmarshal([]byte(newAudits[0].AfterSummary), &sum0))
		require.NoError(t, json.Unmarshal([]byte(newAudits[1].AfterSummary), &sum1))
		assert.Equal(t, float64(0), sum0["action_index"])
		assert.Equal(t, true, sum0["paired"])
		assert.Equal(t, string(AgentRoleFull), sum0["agent_role_before"])
		assert.Equal(t, AgentRoleSourceLadder, sum0["agent_role_source_before"])
		assert.Equal(t, string(AgentRoleReadOnly), sum0["agent_role_after"])
		assert.Equal(t, AgentRoleSourceExplicit, sum0["agent_role_source_after"])
		assert.Equal(t, string(dispatchRoleCauseExplicitSet), sum0["cause"])

		assert.Equal(t, float64(1), sum1["action_index"])
		assert.Equal(t, true, sum1["paired"])
		assert.Equal(t, string(AgentRoleReadOnly), sum1["agent_role_before"])
		assert.Equal(t, AgentRoleSourceExplicit, sum1["agent_role_source_before"])
		assert.Equal(t, string(AgentRoleFull), sum1["agent_role_after"])
		assert.Equal(t, AgentRoleSourceExplicit, sum1["agent_role_source_after"])
		assert.Equal(t, string(dispatchRoleCauseExplicitSet), sum1["cause"])
	})
}

// TestInstallationAgentDefaultRole_PairDispatchActionsNegativeControl proves
// structurally that authorizeTriggerActionSpecs (handlers_triggers.go) calls
// pairDispatchActions once without raw prevActions[i] indexing, and that
// emitTriggerAgentRoleChangeAudits (action_dispatch_agent.go) does NOT call
// pairDispatchActions (or index oldActions) and consumes authorize's
// []dispatchRoleChangeRecord result directly (RQ5-1, O5-2).
func TestInstallationAgentDefaultRole_PairDispatchActionsNegativeControl(t *testing.T) {
	findFunc := func(t *testing.T, filePath, funcName string) *ast.FuncDecl {
		t.Helper()
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, filePath, nil, 0)
		require.NoError(t, err)
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == funcName {
				return fn
			}
		}
		t.Fatalf("function %s not found in %s", funcName, filePath)
		return nil
	}

	authFn := findFunc(t, "triggerhandlers/handlers_triggers.go", "AuthorizeTriggerActionSpecs")
	authCalledPair := false
	ast.Inspect(authFn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			if id, ok := node.Fun.(*ast.Ident); ok && id.Name == "pairDispatchActions" {
				authCalledPair = true
			}
			if sel, ok := node.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "PairDispatchActions" {
				authCalledPair = true
			}
		case *ast.IndexExpr:
			if id, ok := node.X.(*ast.Ident); ok && id.Name == "prevActions" {
				t.Errorf("authorizeTriggerActionSpecs directly indexes prevActions (raw array-index pairing forbidden by RQ4-3)")
			}
		}
		return true
	})
	assert.True(t, authCalledPair, "authorizeTriggerActionSpecs must call pairDispatchActions")

	emitFn := findFunc(t, "action_dispatch_agent.go", "emitTriggerAgentRoleChangeAudits")
	emitCalledPair := false
	ast.Inspect(emitFn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			if id, ok := node.Fun.(*ast.Ident); ok && id.Name == "pairDispatchActions" {
				emitCalledPair = true
			}
		case *ast.IndexExpr:
			if id, ok := node.X.(*ast.Ident); ok && id.Name == "oldActions" {
				t.Errorf("emitTriggerAgentRoleChangeAudits directly indexes oldActions (forbidden by RQ5-1)")
			}
		}
		return true
	})
	assert.False(t, emitCalledPair, "emitTriggerAgentRoleChangeAudits must NOT re-run pairDispatchActions (O5-2)")

	hasRecordsParam := false
	for _, field := range emitFn.Type.Params.List {
		if arr, ok := field.Type.(*ast.ArrayType); ok {
			if id, ok := arr.Elt.(*ast.Ident); ok && id.Name == "dispatchRoleChangeRecord" {
				hasRecordsParam = true
			}
		}
	}
	assert.True(t, hasRecordsParam, "emitTriggerAgentRoleChangeAudits must consume []dispatchRoleChangeRecord from authorize (O5-2)")
}

// TestInstallationAgentDefaultRole_PropertyPairing is the deterministic seeded
// property test (ported from review-6's adversarial fuzzer) verifying the
// ptone/scion#9837 §8 fallback invariant across random multi-action PATCH
// sequences (permutes, swaps, inserts, deletes, content edits, token switches,
// explicit role sets with spoofed sources, and clears):
//   - Refused (400/403) => stored actions byte-identical and 0 audits.
//   - Accepted (200) => every changed dispatch_agent (role, source) has
//     exact 1 audit with a justified cause (paired:true on index-paired slots,
//     paired:false with empty before-fields and hub-derived explicit source on
//     positional-unsafe explicit PATCHes), and nothing else changed unaudited.
func TestInstallationAgentDefaultRole_PropertyPairing(t *testing.T) {
	type propAudit struct {
		ActionIndex  int    `json:"action_index"`
		Paired       bool   `json:"paired"`
		RoleBefore   string `json:"agent_role_before"`
		RoleAfter    string `json:"agent_role_after"`
		SourceBefore string `json:"agent_role_source_before"`
		SourceAfter  string `json:"agent_role_source_after"`
		Cause        string `json:"cause"`
	}

	f := newInstDefaultRoleFixture(t, "prop-pairing")
	ctx := context.Background()
	// Installation default readonly so installation_default != ladder role (full).
	f.setHubRoleDefaults(string(AgentRoleReadOnly), "")
	defer f.setHubRoleDefaults("", "")

	msgTarget := &store.Agent{
		ID:        uuid.NewString(),
		Slug:      "prop-msg-target",
		Name:      "prop-msg-target",
		ProjectID: f.proj.ID,
		Phase:     string(state.PhaseRunning),
		CreatedBy: f.creator.ID,
		OwnerID:   f.creator.ID,
		Ancestry:  []string{f.creator.ID},
	}
	require.NoError(t, f.store.CreateAgent(ctx, msgTarget))

	basePath := "/api/v1/projects/" + f.proj.ID + "/triggers"
	decodePayload := func(a store.TriggerAction) DispatchAgentEventPayload {
		var p DispatchAgentEventPayload
		if a.Type == store.TriggerActionDispatchAgent {
			_ = json.Unmarshal([]byte(a.Payload), &p)
		}
		return p
	}
	specOf := func(p DispatchAgentEventPayload) TriggerActionSpec {
		return TriggerActionSpec{
			Type:            store.TriggerActionDispatchAgent,
			Template:        p.Template,
			Task:            p.Task,
			GithubToken:     p.GithubToken,
			AgentRole:       p.AgentRole,
			AgentRoleSource: p.AgentRoleSource,
			NoAuth:          p.NoAuth,
		}
	}
	readAudits := func(t *testing.T, trID string) []propAudit {
		t.Helper()
		recs, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: mutationTypeTriggerAgentRoleChange,
			TargetID:     trID,
			Limit:        1000,
		})
		require.NoError(t, err)
		out := make([]propAudit, 0, len(recs))
		for _, r := range recs {
			var a propAudit
			require.NoError(t, json.Unmarshal([]byte(r.AfterSummary), &a), r.AfterSummary)
			out = append(out, a)
		}
		return out
	}

	roles := []string{"", string(AgentRoleReadOnly), string(AgentRoleBaseline), string(AgentRoleFull)}
	toks := []string{DispatchAgentGitHubTokenUserPreferred, DispatchAgentGitHubTokenInstallation, ""}
	srcs := []string{"", AgentRoleSourceExplicit, AgentRoleSourceLadder, AgentRoleSourceInstallationDefault}
	tasks := []string{"t1", "t2", "t3", "t4", "t5", "t6"}
	keyOf := func(s TriggerActionSpec) string {
		return s.Template + "\x00" + s.Task + "\x00" + s.AgentName + "\x00" + s.Branch
	}

	type propItem struct {
		id   int // ground-truth identity assigned at create/insert; -1 = newly inserted in this PATCH
		spec TriggerActionSpec
	}

	for _, seed := range []int64{9837006, 1, 20261130} {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			newDispatch := func() TriggerActionSpec {
				s := TriggerActionSpec{
					Type:        store.TriggerActionDispatchAgent,
					Template:    "developer",
					Task:        tasks[rng.Intn(len(tasks))],
					GithubToken: toks[rng.Intn(len(toks))],
					AgentRole:   roles[rng.Intn(len(roles))],
				}
				if rng.Intn(3) == 0 {
					s.AgentRoleSource = srcs[rng.Intn(len(srcs))]
				}
				return s
			}
			newMsg := func() TriggerActionSpec {
				return TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: msgTarget.ID, Message: "hi"}
			}
			isD := func(s TriggerActionSpec) bool { return s.Type == store.TriggerActionDispatchAgent }

			const ncases = 50
			const nsteps = 3
			var ok200, refused, noAuthDropped int
			nextID := 0

			for c := 0; c < ncases; c++ {
				n := 2 + rng.Intn(3)
				initSpecs := make([]TriggerActionSpec, 0, n)
				for i := 0; i < n; i++ {
					if rng.Intn(4) == 0 {
						initSpecs = append(initSpecs, newMsg())
					} else {
						initSpecs = append(initSpecs, newDispatch())
					}
				}
				if !isD(initSpecs[0]) && !isD(initSpecs[len(initSpecs)-1]) {
					initSpecs[0] = newDispatch()
				}
				for i := range initSpecs {
					initSpecs[i].AgentRoleSource = ""
				}
				rec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPost, basePath, map[string]any{
					"name":    fmt.Sprintf("prop-%d-%d", seed, c),
					"source":  map[string]any{"kind": store.TriggerSourceKindWebhook, "id": f.endpoint.ID},
					"match":   map[string]any{"types": []string{"webhook.received"}},
					"actions": initSpecs,
				})
				require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
				var created TriggerResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
				trID := created.ID

				tr, err := f.store.GetTrigger(ctx, trID)
				require.NoError(t, err)
				// Seed a legacy noAuth: true row with stored agentRole == "" on every
				// 5th case so PropertyPairing exercises noauth_dropped (ptone/scion#10412 L1).
				if c%5 == 0 {
					for i, a := range tr.Actions {
						if a.Type == store.TriggerActionDispatchAgent {
							p := decodePayload(a)
							p.NoAuth = true
							p.AgentRole = ""
							p.AgentRoleSource = ""
							raw, mErr := json.Marshal(p)
							require.NoError(t, mErr)
							tr.Actions[i].Payload = string(raw)
							require.NoError(t, f.store.UpdateTrigger(ctx, tr, store.TriggerFieldMask{Actions: true}, tr.Revision, nil))
							break
						}
					}
				}
				stored := tr.Actions
				items := make([]propItem, len(stored))
				for i, a := range stored {
					nextID++
					if a.Type == store.TriggerActionDispatchAgent {
						items[i] = propItem{id: nextID, spec: specOf(decodePayload(a))}
					} else {
						items[i] = propItem{id: nextID, spec: newMsg()}
					}
				}

				for step := 0; step < nsteps; step++ {
					sub := append([]propItem(nil), items...)
					nops := 1 + rng.Intn(3)
					for o := 0; o < nops; o++ {
						dIdx := func() int {
							var ds []int
							for i, it := range sub {
								if isD(it.spec) {
									ds = append(ds, i)
								}
							}
							if len(ds) == 0 {
								return -1
							}
							return ds[rng.Intn(len(ds))]
						}
						switch rng.Intn(10) {
						case 0:
							rng.Shuffle(len(sub), func(i, j int) { sub[i], sub[j] = sub[j], sub[i] })
						case 1:
							if len(sub) >= 2 {
								i, j := rng.Intn(len(sub)), rng.Intn(len(sub))
								sub[i], sub[j] = sub[j], sub[i]
							}
						case 2:
							if len(sub) < 4 {
								pos := rng.Intn(len(sub) + 1)
								var sp TriggerActionSpec
								if rng.Intn(4) == 0 {
									sp = newMsg()
								} else {
									sp = newDispatch()
								}
								sub = append(sub[:pos], append([]propItem{{id: -1, spec: sp}}, sub[pos:]...)...)
							}
						case 3:
							if len(sub) > 2 {
								pos := rng.Intn(len(sub))
								sub = append(sub[:pos], sub[pos+1:]...)
							}
						case 4:
							if i := dIdx(); i >= 0 {
								sub[i].spec.Task = tasks[rng.Intn(len(tasks))]
							}
						case 5:
							if i := dIdx(); i >= 0 {
								sub[i].spec.GithubToken = toks[rng.Intn(len(toks))]
							}
						case 6, 7:
							if i := dIdx(); i >= 0 {
								sub[i].spec.AgentRole = roles[1+rng.Intn(3)]
								if rng.Intn(2) == 0 {
									sub[i].spec.AgentRoleSource = srcs[rng.Intn(len(srcs))]
								}
							}
						case 8:
							if i := dIdx(); i >= 0 {
								sub[i].spec.AgentRole = ""
								if rng.Intn(2) == 0 {
									sub[i].spec.AgentRoleSource = ""
								}
							}
						case 9:
							if i := dIdx(); i >= 0 {
								if sub[i].spec.NoAuth {
									sub[i].spec.NoAuth = false
								} else {
									sub[i].spec.NoAuth = true
									sub[i].spec.AgentRole = ""
									sub[i].spec.AgentRoleSource = ""
								}
							}
						}
					}

					specs := make([]TriggerActionSpec, len(sub))
					for i := range sub {
						specs[i] = sub[i].spec
					}

					pairings, pairErr := pairDispatchActions(
						dispatchInputsFromTriggerActions(stored),
						dispatchInputsFromTriggerActionSpecs(specs),
					)
					a0 := len(readAudits(t, trID))
					pRec := f.doTrigger(t, f.creatorAuthCtx(), http.MethodPatch, basePath+"/"+trID, UpdateTriggerRequest{Actions: &specs})
					trAfter, gErr := f.store.GetTrigger(ctx, trID)
					require.NoError(t, gErr)
					after := trAfter.Actions
					audits := readAudits(t, trID)[a0:]

					if pRec.Code != http.StatusOK {
						require.Contains(t, []int{http.StatusBadRequest, http.StatusForbidden}, pRec.Code, "seed=%d case=%d step=%d body=%s", seed, c, step, pRec.Body.String())
						refused++
						require.Equal(t, stored, after, "seed=%d case=%d step=%d refused PATCH must not modify stored actions", seed, c, step)
						require.Empty(t, audits, "seed=%d case=%d step=%d refused PATCH must emit 0 audits", seed, c, step)
						continue
					}

					require.Nil(t, pairErr, "seed=%d case=%d step=%d accepted PATCH cannot have pairErr", seed, c, step)
					ok200++
					auditsAt := map[int][]propAudit{}
					for _, a := range audits {
						auditsAt[a.ActionIndex] = append(auditsAt[a.ActionIndex], a)
					}

					// Ground-truth identity maps (independent of pairDispatchActions).
					prevByID := map[int]DispatchAgentEventPayload{}
					origSpecByID := map[int]TriggerActionSpec{}
					prevKeyCount := map[string]int{}
					for i, it := range items {
						if isD(it.spec) {
							prevByID[it.id] = decodePayload(stored[i])
							origSpecByID[it.id] = it.spec
							prevKeyCount[keyOf(it.spec)]++
						}
					}
					subKeyCount := map[string]int{}
					for _, it := range sub {
						if isD(it.spec) {
							subKeyCount[keyOf(it.spec)]++
						}
					}

					for i, it := range sub {
						sp := it.spec
						if !isD(sp) {
							require.Empty(t, auditsAt[i], "seed=%d case=%d step=%d non-dispatch index %d must have 0 audits", seed, c, step, i)
							continue
						}
						nowP := decodePayload(after[i])
						p := pairings[i]
						as := auditsAt[i]

						// 1. Mode exhaustiveness and explicit_set storage/audit contract.
						switch p.Mode {
						case dispatchPairCreate:
							require.Empty(t, as, "seed=%d case=%d step=%d create index %d emits 0 role-change audits", seed, c, step, i)
						case dispatchPairExplicitSet:
							expectedRole := sp.AgentRole
							if sp.NoAuth {
								expectedRole = string(AgentRoleNone)
							}
							require.Equal(t, expectedRole, nowP.AgentRole, "seed=%d case=%d step=%d explicit_set index %d stored role must match submitted role", seed, c, step, i)
							require.Equal(t, AgentRoleSourceExplicit, nowP.AgentRoleSource, "seed=%d case=%d step=%d index %d must store hub-derived explicit source", seed, c, step, i)
							require.True(t, sp.AgentRoleSource == "" || sp.AgentRoleSource == AgentRoleSourceExplicit, "seed=%d case=%d step=%d index %d positional-unsafe must reject defaulted client source %q", seed, c, step, i, sp.AgentRoleSource)
							require.Len(t, as, 1, "seed=%d case=%d step=%d positional-unsafe explicit index %d must emit 1 audit", seed, c, step, i)
							assert.False(t, as[0].Paired)
							assert.Equal(t, "", as[0].RoleBefore)
							assert.Equal(t, "", as[0].SourceBefore)
							assert.Equal(t, nowP.AgentRole, as[0].RoleAfter)
							assert.Equal(t, AgentRoleSourceExplicit, as[0].SourceAfter)
							assert.Equal(t, string(dispatchRoleCauseExplicitSet), as[0].Cause)
						case dispatchPairByIndex:
							require.NotNil(t, p.Prev)
						default:
							t.Fatalf("seed=%d case=%d step=%d unexpected pairing mode %d at index %d", seed, c, step, p.Mode, i)
						}

						// 2. Ground-truth identity oracle (independent of pairDispatchActions):
						// compare each pre-existing action against ITS OWN prior stored value.
						if it.id < 0 {
							require.LessOrEqual(t, len(as), 1, "seed=%d case=%d step=%d newly inserted index %d cannot emit >1 audit", seed, c, step, i)
							continue
						}
						prevP := prevByID[it.id]
						origSpec := origSpecByID[it.id]
						identifiable := keyOf(origSpec) == keyOf(sp) && prevKeyCount[keyOf(sp)] == 1 && subKeyCount[keyOf(sp)] == 1
						changed := prevP.AgentRole != nowP.AgentRole || prevP.AgentRoleSource != nowP.AgentRoleSource

						if !changed {
							// Documented by-design fallback class: positional-unsafe explicit_set
							// emits a single paired:false explicit_set re-assertion audit even
							// when the stored value did not change. Any paired audit or >1 audit
							// on an unchanged identifiable action is a failure.
							if len(as) == 1 && !as[0].Paired && as[0].Cause == string(dispatchRoleCauseExplicitSet) && nowP.AgentRoleSource == AgentRoleSourceExplicit {
								continue
							}
							if identifiable {
								require.Empty(t, as, "seed=%d case=%d step=%d unchanged identifiable id=%d index=%d must emit 0 paired audits (got %+v)", seed, c, step, it.id, i, as)
							}
							continue
						}

						// Action's own stored (role, source) changed: an identifiable action MUST
						// have exact 1 audit with a justified cause and matching before/after.
						if !identifiable {
							// Inherent duplicate-key or moved+edited action: still must never
							// lose audits at slot level when paired.
							continue
						}
						require.Len(t, as, 1, "seed=%d case=%d step=%d identifiable id=%d index=%d changed (%q,%q)->(%q,%q) must emit exact 1 audit", seed, c, step, it.id, i, prevP.AgentRole, prevP.AgentRoleSource, nowP.AgentRole, nowP.AgentRoleSource)
						a := as[0]
						assert.Equal(t, nowP.AgentRole, a.RoleAfter)
						assert.Equal(t, nowP.AgentRoleSource, a.SourceAfter)

						if a.Paired {
							// Paired audit MUST match this action's OWN true prior value (catches
							// broken reorder detection / Mutant A).
							require.Equal(t, prevP.AgentRole, a.RoleBefore, "seed=%d case=%d step=%d mis-paired before role for identifiable id=%d index=%d", seed, c, step, it.id, i)
							require.Equal(t, prevP.AgentRoleSource, a.SourceBefore, "seed=%d case=%d step=%d mis-paired before source for identifiable id=%d index=%d", seed, c, step, it.id, i)
							effPrev := resolveEffectiveDispatchGitHubToken(prevP.GithubToken, store.TriggerSourceKindWebhook)
							effNow := resolveEffectiveDispatchGitHubToken(sp.GithubToken, store.TriggerSourceKindWebhook)
							switch a.Cause {
							case string(dispatchRoleCauseExplicitSet):
								assert.True(t, (sp.AgentRole != "" && sp.AgentRole != prevP.AgentRole) || (sp.NoAuth && !prevP.NoAuth), "seed=%d case=%d step=%d unjustified paired explicit_set for id=%d", seed, c, step, it.id)
							case string(dispatchRoleCauseClear):
								assert.True(t, sp.AgentRole == "" && prevP.AgentRole != "", "seed=%d case=%d step=%d unjustified clear for id=%d", seed, c, step, it.id)
							case string(dispatchRoleCauseTokenChange):
								assert.True(t, effPrev != effNow && sp.AgentRole == prevP.AgentRole, "seed=%d case=%d step=%d unjustified token_change for id=%d", seed, c, step, it.id)
							case string(dispatchRoleCauseNoAuthDropped):
								noAuthDropped++
								assert.True(t, prevP.NoAuth && !sp.NoAuth && prevP.AgentRole == "" && sp.AgentRole == "", "seed=%d case=%d step=%d unjustified noauth_dropped for id=%d", seed, c, step, it.id)
							default:
								t.Fatalf("seed=%d case=%d step=%d unexpected paired audit cause %q", seed, c, step, a.Cause)
							}
						} else {
							assert.Equal(t, "", a.RoleBefore)
							assert.Equal(t, "", a.SourceBefore)
							assert.Equal(t, string(dispatchRoleCauseExplicitSet), a.Cause)
							assert.Equal(t, AgentRoleSourceExplicit, nowP.AgentRoleSource)
							assert.True(t, sp.AgentRole != "" || sp.NoAuth, "unpaired explicit_set requires non-empty role or noAuth")
							assert.True(t, sp.AgentRoleSource == "" || sp.AgentRoleSource == AgentRoleSourceExplicit, "unpaired explicit_set must not accept defaulted client source %q", sp.AgentRoleSource)
						}
					}

					// Advance ground-truth model state.
					stored = after
					items = make([]propItem, len(sub))
					for i := range sub {
						id := sub[i].id
						if id < 0 {
							nextID++
							id = nextID
						}
						if isD(sub[i].spec) {
							items[i] = propItem{id: id, spec: specOf(decodePayload(after[i]))}
						} else {
							items[i] = propItem{id: id, spec: newMsg()}
						}
					}
				}
				require.NoError(t, f.store.DeleteTrigger(ctx, trID, 0))
			}
			require.Greater(t, ok200, 0, "control: property test exercised accepted PATCHes")
			require.Greater(t, refused, 0, "control: property test exercised refused PATCHes")
			require.Greater(t, noAuthDropped, 0, "control: property test exercised noauth_dropped")
		})
	}
}

// TestInstallationAgentDefaultRole_FireParentUsesInstClassification verifies
// ptone/scion#10412 L3: at fire time, effectiveToken == installation when the
// payload's githubToken is installation OR the parentUsesInst override injects
// it. The installation ladder applies (default baseline; explicit role honoured
// within ceilings and parent bound), the stored row is untouched (0 role-change
// audits), and fire provenance records role_ladder and token_source beside the role.
func TestInstallationAgentDefaultRole_FireParentUsesInstClassification(t *testing.T) {
	f := newInstDefaultRoleFixture(t, "fire-parent-inst-l3")
	ctx := context.Background()
	action := &dispatchAgentAction{srv: f.srv}

	createParentAgent := func(t *testing.T, slug string, role AgentRole, ghTokenPref string) (*store.Agent, AgentIdentity) {
		t.Helper()
		ag := &store.Agent{
			ID:              uuid.NewString(),
			Slug:            slug,
			Name:            slug,
			ProjectID:       f.proj.ID,
			RuntimeBrokerID: f.broker.ID,
			Phase:           string(state.PhaseRunning),
			CreatedBy:       f.creator.ID,
			OwnerID:         f.creator.ID,
			Ancestry:        []string{f.creator.ID},
			AppliedConfig: &store.AgentAppliedConfig{
				AgentRole:             string(role),
				GitHubTokenPreference: ghTokenPref,
			},
		}
		require.NoError(t, f.store.CreateAgent(ctx, ag))
		require.NoError(t, f.store.CreateDelegationEdge(ctx, &store.DelegationEdge{
			ID:            uuid.NewString(),
			DelegatorType: store.DelegationPrincipalUser,
			DelegatorID:   f.creator.ID,
			DelegateType:  store.DelegationPrincipalAgent,
			DelegateID:    ag.ID,
			ScopeType:     store.RoleScopeProject,
			ScopeID:       f.proj.ID,
			Role:          string(role),
			Active:        true,
			AuthorityProvenance: store.AuthorityProvenance{
				ProvenanceVersion:    store.ProvenanceVersionV1,
				SourcePrincipalKind:  store.DelegationPrincipalUser,
				SourcePrincipalID:    f.creator.ID,
				SourceCredentialKind: store.SourceCredentialSession,
			},
			EffectCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
		}))
		ident := &agentIdentityWrapper{&AgentTokenClaims{
			Claims:    jwt.Claims{Subject: ag.ID},
			ProjectID: f.proj.ID,
			Scopes:    ScopesForRole(AgentRoleFull),
		}}
		return ag, ident
	}

	fireTrigger := func(
		t *testing.T,
		name string,
		payload DispatchAgentEventPayload,
		principalKind string,
		principalID string,
		parentAgent *store.Agent,
		ident Identity,
		ceiling store.EffectCeiling,
	) (trID string, refusal *FireRefusal, out hubfire.FireOutcome) {
		t.Helper()
		raw, err := json.Marshal(payload)
		require.NoError(t, err)
		credKind := store.InitiatorCredentialKindSession
		if principalKind == store.DelegationPrincipalAgent {
			credKind = store.InitiatorCredentialKindAgent
		}
		tr := &store.Trigger{
			ID:          uuid.NewString(),
			ProjectID:   f.proj.ID,
			Name:        name,
			SourceKind:  store.TriggerSourceKindWebhook,
			SourceID:    f.endpoint.ID,
			MatchTypes:  []string{"webhook.received"},
			Actions:     []store.TriggerAction{{Type: store.TriggerActionDispatchAgent, Payload: string(raw)}},
			SubjectMode: store.TriggerSubjectModeNew,
			Status:      store.TriggerStatusActive,
			CreatedBy:   principalID,
			CreatedAt:   time.Now().UTC(),
			InitiatorAttribution: store.InitiatorAttribution{
				InitiatorPrincipalKind:  principalKind,
				InitiatorPrincipalID:    principalID,
				InitiatorCredentialKind: credKind,
				AttributionVersion:      1,
				AuthorizationRevision:   1,
			},
			AuthorityCeiling: ceiling,
		}
		require.NoError(t, f.store.CreateTrigger(ctx, tr))
		fireID := uuid.NewString()
		req := hubfire.FireRequest{
			ProjectID:  f.proj.ID,
			ActionType: store.TriggerActionDispatchAgent,
			Payload:    tr.Actions[0].Payload,
			Authority: hubfire.RecordedAuthority{
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   tr.ID,
				FireID:         fireID,
				Attribution:    tr.InitiatorAttribution,
				Ceiling:        tr.AuthorityCeiling,
			},
			Event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  f.proj.ID,
				SourceKind: store.TriggerSourceKindWebhook,
				SourceID:   f.endpoint.ID,
				Type:       "webhook.received",
				Subject:    "s-" + fireID,
				ReceivedAt: time.Now().UTC(),
				Attributes: map[string]string{"signature_mode": store.WebhookSignatureModeScionV1, "delivery": fireID},
				Trigger:    &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name, SubjectMode: store.TriggerSubjectModeNew},
			},
			FireAt: time.Now().UTC(),
		}
		fireAuth := FireAuthority{
			Recorded:      req.Authority,
			PrincipalKind: principalKind,
			PrincipalID:   principalID,
			Ceiling:       tr.AuthorityCeiling,
			Revision:      tr.AuthorizationRevision,
			agent:         parentAgent,
		}
		authz, ref, aErr := action.Authorize(ctx, req, fireAuth, ident)
		require.NoError(t, aErr)
		if ref != nil {
			return tr.ID, ref, hubfire.FireOutcome{}
		}
		fireOut, fErr := action.Fire(ctx, req, authz)
		require.NoError(t, fErr)
		return tr.ID, nil, fireOut
	}

	readDelegationSummary := func(t *testing.T, agentID string) map[string]any {
		t.Helper()
		audits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: mutationTypeAgentDelegation,
			TargetID:     agentID,
		})
		require.NoError(t, err)
		require.NotEmpty(t, audits, "expected agent_delegation audit for %s", agentID)
		var sum map[string]any
		require.NoError(t, json.Unmarshal([]byte(audits[0].AfterSummary), &sum))
		return sum
	}

	countRoleChangeAudits := func(t *testing.T, trID string) int {
		t.Helper()
		recs, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: mutationTypeTriggerAgentRoleChange,
			TargetID:     trID,
			Limit:        20,
		})
		require.NoError(t, err)
		return len(recs)
	}

	principalCeiling := store.EffectCeiling{Kind: store.EffectCeilingPrincipal}

	// 1. Injected installation token + stored agentRole == "" => baseline (installation ladder),
	//    stored row untouched (0 role-change audits), provenance records installation + parent_injection.
	t.Run("injected_empty_stored_role_resolves_to_baseline", func(t *testing.T) {
		parentInst, parentIdent := createParentAgent(t, "l3-parent-inst-full", AgentRoleFull, DispatchAgentGitHubTokenInstallation)
		beforeFallback := f.srv.TriggerInstallationRoleFallbackCount()

		trID, refusal, out := fireTrigger(
			t,
			"l3-injected-empty-role",
			DispatchAgentEventPayload{
				AgentName:   "l3-child-injected-empty",
				Template:    "developer",
				Task:        "run",
				GithubToken: DispatchAgentGitHubTokenUserPreferred,
				// Stored AgentRole == "" and AgentRoleSource == "" (legacy row).
			},
			store.DelegationPrincipalAgent,
			parentInst.ID,
			parentInst,
			parentIdent,
			principalCeiling,
		)
		require.Nil(t, refusal)
		require.Equal(t, hubfire.FireStatusFired, out.Status)

		child, err := f.store.GetAgent(ctx, out.TargetAgentID)
		require.NoError(t, err)
		assert.Equal(t, string(AgentRoleBaseline), child.AppliedConfig.AgentRole,
			"injected installation token with empty stored role must resolve via installation ladder to baseline")
		assert.Equal(t, DispatchAgentGitHubTokenInstallation, child.AppliedConfig.GitHubTokenPreference)

		// Provenance fields asserted.
		sum := readDelegationSummary(t, child.ID)
		assert.Equal(t, string(AgentRoleBaseline), sum["agent_role"])
		assert.Equal(t, AgentRoleSourceInstallationDefault, sum["agent_role_source"])
		assert.Equal(t, DispatchAgentGitHubTokenInstallation, sum["github_token_preference"])
		assert.Equal(t, "installation", sum["role_ladder"])
		assert.Equal(t, "parent_injection", sum["token_source"])

		// Stored row untouched and 0 trigger_agent_role_change audits.
		trAfter, err := f.store.GetTrigger(ctx, trID)
		require.NoError(t, err)
		var pAfter DispatchAgentEventPayload
		require.NoError(t, json.Unmarshal([]byte(trAfter.Actions[0].Payload), &pAfter))
		assert.Equal(t, "", pAfter.AgentRole, "fire must never rewrite stored agentRole")
		assert.Equal(t, "", pAfter.AgentRoleSource, "fire must never rewrite stored agentRoleSource")
		assert.Equal(t, 0, countRoleChangeAudits(t, trID))
		assert.Equal(t, beforeFallback+1, f.srv.TriggerInstallationRoleFallbackCount())
	})

	// 2. Injected installation token + explicit agentRole: full => full (honoured within ceilings
	//    and parent bound), and refused when above parent bound.
	t.Run("injected_explicit_full_honoured_within_parent_bound", func(t *testing.T) {
		parentInstFull, parentFullIdent := createParentAgent(t, "l3-parent-inst-exp-full", AgentRoleFull, DispatchAgentGitHubTokenInstallation)

		trID, refusal, out := fireTrigger(
			t,
			"l3-injected-explicit-full",
			DispatchAgentEventPayload{
				AgentName:       "l3-child-injected-exp-full",
				Template:        "developer",
				Task:            "run",
				GithubToken:     DispatchAgentGitHubTokenUserPreferred,
				AgentRole:       string(AgentRoleFull),
				AgentRoleSource: AgentRoleSourceExplicit,
			},
			store.DelegationPrincipalAgent,
			parentInstFull.ID,
			parentInstFull,
			parentFullIdent,
			principalCeiling,
		)
		require.Nil(t, refusal)
		require.Equal(t, hubfire.FireStatusFired, out.Status)

		child, err := f.store.GetAgent(ctx, out.TargetAgentID)
		require.NoError(t, err)
		assert.Equal(t, string(AgentRoleFull), child.AppliedConfig.AgentRole)
		assert.Equal(t, DispatchAgentGitHubTokenInstallation, child.AppliedConfig.GitHubTokenPreference)

		sum := readDelegationSummary(t, child.ID)
		assert.Equal(t, string(AgentRoleFull), sum["agent_role"])
		assert.Equal(t, AgentRoleSourceExplicit, sum["agent_role_source"])
		assert.Equal(t, "installation", sum["role_ladder"])
		assert.Equal(t, "parent_injection", sum["token_source"])
		assert.Equal(t, 0, countRoleChangeAudits(t, trID))

		// When parent's stored role is below explicit full (baseline), the parent bound refuses it.
		parentInstBase, parentBaseIdent := createParentAgent(t, "l3-parent-inst-base", AgentRoleBaseline, DispatchAgentGitHubTokenInstallation)
		_, refusalBound, _ := fireTrigger(
			t,
			"l3-injected-explicit-full-above-parent",
			DispatchAgentEventPayload{
				AgentName:       "l3-child-above-parent",
				Template:        "developer",
				Task:            "run",
				GithubToken:     DispatchAgentGitHubTokenUserPreferred,
				AgentRole:       string(AgentRoleFull),
				AgentRoleSource: AgentRoleSourceExplicit,
			},
			store.DelegationPrincipalAgent,
			parentInstBase.ID,
			parentInstBase,
			parentBaseIdent,
			principalCeiling,
		)
		require.NotNil(t, refusalBound, "explicit full must be bounded by parent agent role")
	})

	// 3. Injected installation token + elevated installation default + bounded recorded ceiling
	//    => capped at recorded ceiling (min of installation default, recorded ceiling, parent bound).
	t.Run("injected_empty_role_capped_by_recorded_ceiling", func(t *testing.T) {
		f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, string(AgentRoleFull))
		defer f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, "")

		parentInst, parentIdent := createParentAgent(t, "l3-parent-inst-ceil", AgentRoleFull, DispatchAgentGitHubTokenInstallation)
		readonlyCeiling := store.EffectCeiling{
			Kind:          store.EffectCeilingBounded,
			Version:       permissions.CeilingVersionV1,
			PermissionIDs: sortedUniqueIDs(agentScopeCoverage(ScopesForRole(AgentRoleReadOnly))),
		}
		_, refusal, out := fireTrigger(
			t,
			"l3-injected-ceil-cap",
			DispatchAgentEventPayload{
				AgentName:   "l3-child-ceil-cap",
				Template:    "developer",
				Task:        "run",
				GithubToken: DispatchAgentGitHubTokenUserPreferred,
			},
			store.DelegationPrincipalAgent,
			parentInst.ID,
			parentInst,
			parentIdent,
			readonlyCeiling,
		)
		require.Nil(t, refusal)
		require.Equal(t, hubfire.FireStatusFired, out.Status)

		child, err := f.store.GetAgent(ctx, out.TargetAgentID)
		require.NoError(t, err)
		assert.Equal(t, string(AgentRoleBaseline), child.AppliedConfig.AgentRole,
			"recorded ceiling must cap injected installation default")
		sum := readDelegationSummary(t, child.ID)
		assert.Equal(t, "installation", sum["role_ladder"])
		assert.Equal(t, "parent_injection", sum["token_source"])
	})

	// 4. No injection => general ladder unchanged, provenance records general + payload.
	t.Run("no_injection_uses_general_ladder_unchanged", func(t *testing.T) {
		parentNonInst, parentNonInstIdent := createParentAgent(t, "l3-parent-noninst-full", AgentRoleFull, DispatchAgentGitHubTokenUserPreferred)

		trID, refusal, out := fireTrigger(
			t,
			"l3-no-injection-general",
			DispatchAgentEventPayload{
				AgentName:   "l3-child-no-injection",
				Template:    "developer",
				Task:        "run",
				GithubToken: DispatchAgentGitHubTokenUserPreferred,
			},
			store.DelegationPrincipalAgent,
			parentNonInst.ID,
			parentNonInst,
			parentNonInstIdent,
			principalCeiling,
		)
		require.Nil(t, refusal)
		require.Equal(t, hubfire.FireStatusFired, out.Status)

		child, err := f.store.GetAgent(ctx, out.TargetAgentID)
		require.NoError(t, err)
		assert.Equal(t, string(AgentRoleFull), child.AppliedConfig.AgentRole,
			"non-installation parent without injection must keep general ladder (full)")
		assert.Equal(t, DispatchAgentGitHubTokenUserPreferred, child.AppliedConfig.GitHubTokenPreference)

		sum := readDelegationSummary(t, child.ID)
		assert.Equal(t, string(AgentRoleFull), sum["agent_role"])
		assert.Equal(t, AgentRoleSourceLadder, sum["agent_role_source"])
		assert.Equal(t, "general", sum["role_ladder"])
		assert.Equal(t, "payload", sum["token_source"])
		assert.Equal(t, 0, countRoleChangeAudits(t, trID))
	})

	// 5. Payload installation token (no injection) => installation ladder + token_source=payload.
	t.Run("payload_installation_token_records_payload_source", func(t *testing.T) {
		trID, refusal, out := fireTrigger(
			t,
			"l3-payload-inst",
			DispatchAgentEventPayload{
				AgentName:   "l3-child-payload-inst",
				Template:    "developer",
				Task:        "run",
				GithubToken: DispatchAgentGitHubTokenInstallation,
			},
			store.DelegationPrincipalUser,
			f.creator.ID,
			nil,
			f.creatorIdentity(),
			principalCeiling,
		)
		require.Nil(t, refusal)
		require.Equal(t, hubfire.FireStatusFired, out.Status)

		child, err := f.store.GetAgent(ctx, out.TargetAgentID)
		require.NoError(t, err)
		assert.Equal(t, string(AgentRoleBaseline), child.AppliedConfig.AgentRole)

		sum := readDelegationSummary(t, child.ID)
		assert.Equal(t, string(AgentRoleBaseline), sum["agent_role"])
		assert.Equal(t, "installation", sum["role_ladder"])
		assert.Equal(t, "payload", sum["token_source"])
		assert.Equal(t, 0, countRoleChangeAudits(t, trID))
	})
}

// TestInstallationAgentDefaultRole_FireRoleLadderOracle is the invariant oracle
// table test for ptone/scion#10412 R1 (ruling A): over
// role_source ∈ {"", ladder, explicit, installation_default}
// × token_path ∈ {payload_installation, parent_injection, none_user_preferred}
// × stored_role ∈ {"", readonly, baseline, full}, it asserts:
//   - For defaulted sources under installation effective token, effective role
//     <= min(stored, installation default) — never raises above stored.
//   - For explicit sources (including legacy empty-source + non-empty role),
//     effective role == stored (<= stored) within ceilings and parent bound.
//   - Effective role <= recorded ceiling AND <= parent bound in every cell.
//   - No injection => general ladder unchanged.
//   - Provenance (role_ladder, token_source, agent_role_source, agent_role) is
//     consistent, stored trigger row is untouched, and 0 role-change audits emit.
func TestInstallationAgentDefaultRole_FireRoleLadderOracle(t *testing.T) {
	f := newInstDefaultRoleFixture(t, "fire-role-ladder-oracle")
	ctx := context.Background()
	action := &dispatchAgentAction{srv: f.srv}

	createParentAgent := func(t *testing.T, slug string, role AgentRole, ghTokenPref string) (*store.Agent, AgentIdentity) {
		t.Helper()
		ag := &store.Agent{
			ID:              uuid.NewString(),
			Slug:            slug,
			Name:            slug,
			ProjectID:       f.proj.ID,
			RuntimeBrokerID: f.broker.ID,
			Phase:           string(state.PhaseRunning),
			CreatedBy:       f.creator.ID,
			OwnerID:         f.creator.ID,
			Ancestry:        []string{f.creator.ID},
			AppliedConfig: &store.AgentAppliedConfig{
				AgentRole:             string(role),
				GitHubTokenPreference: ghTokenPref,
			},
		}
		require.NoError(t, f.store.CreateAgent(ctx, ag))
		require.NoError(t, f.store.CreateDelegationEdge(ctx, &store.DelegationEdge{
			ID:            uuid.NewString(),
			DelegatorType: store.DelegationPrincipalUser,
			DelegatorID:   f.creator.ID,
			DelegateType:  store.DelegationPrincipalAgent,
			DelegateID:    ag.ID,
			ScopeType:     store.RoleScopeProject,
			ScopeID:       f.proj.ID,
			Role:          string(role),
			Active:        true,
			AuthorityProvenance: store.AuthorityProvenance{
				ProvenanceVersion:    store.ProvenanceVersionV1,
				SourcePrincipalKind:  store.DelegationPrincipalUser,
				SourcePrincipalID:    f.creator.ID,
				SourceCredentialKind: store.SourceCredentialSession,
			},
			EffectCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
		}))
		ident := &agentIdentityWrapper{&AgentTokenClaims{
			Claims:    jwt.Claims{Subject: ag.ID},
			ProjectID: f.proj.ID,
			Scopes:    ScopesForRole(AgentRoleFull),
		}}
		return ag, ident
	}

	firePayload := func(
		t *testing.T,
		name string,
		payload DispatchAgentEventPayload,
		principalKind string,
		principalID string,
		parentAgent *store.Agent,
		ident Identity,
		ceiling store.EffectCeiling,
	) (trID string, refusal *FireRefusal, out hubfire.FireOutcome) {
		t.Helper()
		raw, err := json.Marshal(payload)
		require.NoError(t, err)
		credKind := store.InitiatorCredentialKindSession
		if principalKind == store.DelegationPrincipalAgent {
			credKind = store.InitiatorCredentialKindAgent
		}
		tr := &store.Trigger{
			ID:          uuid.NewString(),
			ProjectID:   f.proj.ID,
			Name:        name,
			SourceKind:  store.TriggerSourceKindWebhook,
			SourceID:    f.endpoint.ID,
			MatchTypes:  []string{"webhook.received"},
			Actions:     []store.TriggerAction{{Type: store.TriggerActionDispatchAgent, Payload: string(raw)}},
			SubjectMode: store.TriggerSubjectModeNew,
			Status:      store.TriggerStatusActive,
			CreatedBy:   principalID,
			CreatedAt:   time.Now().UTC(),
			InitiatorAttribution: store.InitiatorAttribution{
				InitiatorPrincipalKind:  principalKind,
				InitiatorPrincipalID:    principalID,
				InitiatorCredentialKind: credKind,
				AttributionVersion:      1,
				AuthorizationRevision:   1,
			},
			AuthorityCeiling: ceiling,
		}
		require.NoError(t, f.store.CreateTrigger(ctx, tr))
		fireID := uuid.NewString()
		req := hubfire.FireRequest{
			ProjectID:  f.proj.ID,
			ActionType: store.TriggerActionDispatchAgent,
			Payload:    tr.Actions[0].Payload,
			Authority: hubfire.RecordedAuthority{
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   tr.ID,
				FireID:         fireID,
				Attribution:    tr.InitiatorAttribution,
				Ceiling:        tr.AuthorityCeiling,
			},
			Event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  f.proj.ID,
				SourceKind: store.TriggerSourceKindWebhook,
				SourceID:   f.endpoint.ID,
				Type:       "webhook.received",
				Subject:    "s-" + fireID,
				ReceivedAt: time.Now().UTC(),
				Attributes: map[string]string{"signature_mode": store.WebhookSignatureModeScionV1, "delivery": fireID},
				Trigger:    &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name, SubjectMode: store.TriggerSubjectModeNew},
			},
			FireAt: time.Now().UTC(),
		}
		fireAuth := FireAuthority{
			Recorded:      req.Authority,
			PrincipalKind: principalKind,
			PrincipalID:   principalID,
			Ceiling:       tr.AuthorityCeiling,
			Revision:      tr.AuthorizationRevision,
			agent:         parentAgent,
		}
		authz, ref, aErr := action.Authorize(ctx, req, fireAuth, ident)
		require.NoError(t, aErr)
		if ref != nil {
			return tr.ID, ref, hubfire.FireOutcome{}
		}
		fireOut, fErr := action.Fire(ctx, req, authz)
		require.NoError(t, fErr)
		return tr.ID, nil, fireOut
	}

	readDelegationSummary := func(t *testing.T, agentID string) map[string]any {
		t.Helper()
		audits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: mutationTypeAgentDelegation,
			TargetID:     agentID,
		})
		require.NoError(t, err)
		require.NotEmpty(t, audits, "expected agent_delegation audit for %s", agentID)
		var sum map[string]any
		require.NoError(t, json.Unmarshal([]byte(audits[0].AfterSummary), &sum))
		return sum
	}

	countRoleChangeAudits := func(t *testing.T, trID string) int {
		t.Helper()
		recs, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: mutationTypeTriggerAgentRoleChange,
			TargetID:     trID,
			Limit:        20,
		})
		require.NoError(t, err)
		return len(recs)
	}

	principalCeiling := store.EffectCeiling{Kind: store.EffectCeilingPrincipal}
	parentInstFull, parentInstIdent := createParentAgent(t, "oracle-parent-inst-full", AgentRoleFull, DispatchAgentGitHubTokenInstallation)
	parentUserPrefFull, parentUserPrefIdent := createParentAgent(t, "oracle-parent-userpref-full", AgentRoleFull, DispatchAgentGitHubTokenUserPreferred)

	// 1. Real authoring path via nextDispatchRole as the installation-pref parent agent:
	//    authoring a webhook trigger with omitted githubToken stores {full, ladder};
	//    firing under parentUsesInst MUST resolve to baseline with installation provenance.
	t.Run("real_authoring_path_inst_parent_ladder_full_fires_baseline", func(t *testing.T) {
		sub := DispatchAgentEventPayload{
			AgentName: "oracle-authored-ladder-child",
			Template:  "developer",
			Task:      "run",
		}
		role, src, changed, cause, nErr := f.srv.nextDispatchRole(
			ctx, nil, &sub, dispatchPairCreate, "", store.TriggerSourceKindWebhook,
			parentInstIdent, f.proj.ID, nil, nil,
		)
		require.NoError(t, nErr)
		require.True(t, changed)
		require.Equal(t, dispatchRoleCauseCreate, cause)
		require.Equal(t, string(AgentRoleFull), role, "real authoring on webhook source stores general-ladder full")
		require.Equal(t, AgentRoleSourceLadder, src, "real authoring on webhook source stores source ladder")
		sub.GithubToken = DispatchAgentGitHubTokenUserPreferred

		trID, refusal, out := firePayload(
			t, "oracle-real-authored-ladder", sub,
			store.DelegationPrincipalAgent, parentInstFull.ID, parentInstFull, parentInstIdent, principalCeiling,
		)
		require.Nil(t, refusal)
		require.Equal(t, hubfire.FireStatusFired, out.Status)

		child, err := f.store.GetAgent(ctx, out.TargetAgentID)
		require.NoError(t, err)
		defer func() {
			child.Phase = string(state.PhaseStopped)
			_ = f.store.UpdateAgent(ctx, child)
			_ = f.store.UpdateAgentStatus(ctx, child.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)})
		}()
		assert.Equal(t, string(AgentRoleBaseline), child.AppliedConfig.AgentRole,
			"injected fire of ladder-defaulted full row must resolve to installation default baseline")
		assert.Equal(t, DispatchAgentGitHubTokenInstallation, child.AppliedConfig.GitHubTokenPreference)

		sum := readDelegationSummary(t, child.ID)
		assert.Equal(t, string(AgentRoleBaseline), sum["agent_role"])
		assert.Equal(t, AgentRoleSourceLadder, sum["agent_role_source"])
		assert.Equal(t, "installation", sum["role_ladder"])
		assert.Equal(t, "parent_injection", sum["token_source"])
		assert.Equal(t, string(AgentRoleBaseline), sum["agent_role_effective"])
		assert.Equal(t, true, sum["agent_role_capped"])

		// Stored row untouched, 0 role-change audits.
		trAfter, err := f.store.GetTrigger(ctx, trID)
		require.NoError(t, err)
		var pAfter DispatchAgentEventPayload
		require.NoError(t, json.Unmarshal([]byte(trAfter.Actions[0].Payload), &pAfter))
		assert.Equal(t, string(AgentRoleFull), pAfter.AgentRole)
		assert.Equal(t, AgentRoleSourceLadder, pAfter.AgentRoleSource)
		assert.Equal(t, 0, countRoleChangeAudits(t, trID))
	})

	// 2. Inverse control: stored {read_only, ladder} under installation token NEVER raises to baseline.
	t.Run("inverse_control_stored_readonly_ladder_never_raises", func(t *testing.T) {
		trID, refusal, out := firePayload(
			t,
			"oracle-inverse-readonly-ladder",
			DispatchAgentEventPayload{
				AgentName:       "oracle-child-readonly-stay",
				Template:        "developer",
				Task:            "run",
				GithubToken:     DispatchAgentGitHubTokenUserPreferred,
				AgentRole:       string(AgentRoleReadOnly),
				AgentRoleSource: AgentRoleSourceLadder,
			},
			store.DelegationPrincipalAgent,
			parentInstFull.ID,
			parentInstFull,
			parentInstIdent,
			principalCeiling,
		)
		require.Nil(t, refusal)
		require.Equal(t, hubfire.FireStatusFired, out.Status)

		child, err := f.store.GetAgent(ctx, out.TargetAgentID)
		require.NoError(t, err)
		defer func() {
			child.Phase = string(state.PhaseStopped)
			_ = f.store.UpdateAgent(ctx, child)
			_ = f.store.UpdateAgentStatus(ctx, child.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)})
		}()
		assert.Equal(t, string(AgentRoleReadOnly), child.AppliedConfig.AgentRole,
			"installation ladder must never raise stored {read_only, ladder} to baseline")
		sum := readDelegationSummary(t, child.ID)
		assert.Equal(t, string(AgentRoleReadOnly), sum["agent_role"])
		assert.Equal(t, AgentRoleSourceLadder, sum["agent_role_source"])
		assert.Equal(t, "installation", sum["role_ladder"])
		assert.Equal(t, "parent_injection", sum["token_source"])
		assert.Equal(t, 0, countRoleChangeAudits(t, trID))
	})

	// 3. Full oracle table: role_source × token_path × stored_role (4 × 3 × 4 = 48 cells).
	type tokenPathSpec struct {
		name            string
		payloadToken    string
		principalKind   string
		principalID     string
		parentAgent     *store.Agent
		ident           Identity
		parentBound     AgentRole
		wantLadder      string
		wantTokenSource string
		wantDefault     AgentRole
	}
	tokenPaths := []tokenPathSpec{
		{
			name:            "payload_installation",
			payloadToken:    DispatchAgentGitHubTokenInstallation,
			principalKind:   store.DelegationPrincipalUser,
			principalID:     f.creator.ID,
			ident:           f.creatorIdentity(),
			parentBound:     AgentRoleFull,
			wantLadder:      "installation",
			wantTokenSource: "payload",
			wantDefault:     AgentRoleBaseline,
		},
		{
			name:            "parent_injection",
			payloadToken:    DispatchAgentGitHubTokenUserPreferred,
			principalKind:   store.DelegationPrincipalAgent,
			principalID:     parentInstFull.ID,
			parentAgent:     parentInstFull,
			ident:           parentInstIdent,
			parentBound:     AgentRoleFull,
			wantLadder:      "installation",
			wantTokenSource: "parent_injection",
			wantDefault:     AgentRoleBaseline,
		},
		{
			name:            "none_user_preferred",
			payloadToken:    DispatchAgentGitHubTokenUserPreferred,
			principalKind:   store.DelegationPrincipalAgent,
			principalID:     parentUserPrefFull.ID,
			parentAgent:     parentUserPrefFull,
			ident:           parentUserPrefIdent,
			parentBound:     AgentRoleFull,
			wantLadder:      "general",
			wantTokenSource: "payload",
			wantDefault:     AgentRoleFull,
		},
	}

	roleSources := []string{"", AgentRoleSourceLadder, AgentRoleSourceExplicit, AgentRoleSourceInstallationDefault}
	storedRoles := []AgentRole{"", AgentRoleReadOnly, AgentRoleBaseline, AgentRoleFull}

	cellIdx := 0
	for _, src := range roleSources {
		srcLabel := src
		if srcLabel == "" {
			srcLabel = "empty"
		}
		for _, tp := range tokenPaths {
			for _, stored := range storedRoles {
				storedLabel := string(stored)
				if storedLabel == "" {
					storedLabel = "empty"
				}
				cellIdx++
				idx := cellIdx
				t.Run(fmt.Sprintf("src=%s/tok=%s/stored=%s", srcLabel, tp.name, storedLabel), func(t *testing.T) {
					trID, refusal, out := firePayload(
						t,
						fmt.Sprintf("oracle-cell-%d", idx),
						DispatchAgentEventPayload{
							AgentName:       fmt.Sprintf("oracle-c-%d", idx),
							Template:        "developer",
							Task:            "run",
							GithubToken:     tp.payloadToken,
							AgentRole:       string(stored),
							AgentRoleSource: src,
						},
						tp.principalKind,
						tp.principalID,
						tp.parentAgent,
						tp.ident,
						principalCeiling,
					)
					require.Nil(t, refusal)
					require.Equal(t, hubfire.FireStatusFired, out.Status)

					child, err := f.store.GetAgent(ctx, out.TargetAgentID)
					require.NoError(t, err)
					defer func() {
						child.Phase = string(state.PhaseStopped)
						_ = f.store.UpdateAgent(ctx, child)
						_ = f.store.UpdateAgentStatus(ctx, child.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)})
					}()
					actualRole := AgentRole(child.AppliedConfig.AgentRole)

					isExplicit := src == AgentRoleSourceExplicit || (src == "" && stored != "")
					var wantRole AgentRole
					switch {
					case stored == "":
						wantRole = tp.wantDefault
					case isExplicit:
						wantRole = stored
					case src == AgentRoleSourceLadder && tp.wantLadder == "installation":
						wantRole = minRole(stored, tp.wantDefault)
					default:
						wantRole = stored
					}
					wantRole = minRole(wantRole, tp.parentBound)

					assert.Equal(t, string(wantRole), string(actualRole),
						"cell (src=%q, tok=%s, stored=%q) effective role mismatch", src, tp.name, stored)

					// Invariant bounds:
					if isExplicit {
						if stored != "" {
							assert.LessOrEqual(t, CompareRoles(actualRole, stored), 0, "explicit role must be <= stored")
						}
					} else {
						if stored != "" {
							assert.LessOrEqual(t, CompareRoles(actualRole, stored), 0, "defaulted role must never raise above stored")
						}
						if src == AgentRoleSourceLadder || src == "" {
							assert.LessOrEqual(t, CompareRoles(actualRole, tp.wantDefault), 0,
								"defaulted role (src=%q) must be <= applicable ladder default %q", src, tp.wantDefault)
						}
					}
					assert.LessOrEqual(t, CompareRoles(actualRole, tp.parentBound), 0, "role must be <= parent bound")

					// Provenance consistency:
					wantSource := src
					if wantSource == "" {
						switch {
						case stored != "":
							wantSource = AgentRoleSourceExplicit
						case tp.wantLadder == "installation":
							wantSource = AgentRoleSourceInstallationDefault
						default:
							wantSource = AgentRoleSourceLadder
						}
					}
					sum := readDelegationSummary(t, child.ID)
					assert.Equal(t, string(actualRole), sum["agent_role"])
					assert.Equal(t, tp.wantLadder, sum["role_ladder"])
					assert.Equal(t, tp.wantTokenSource, sum["token_source"])
					assert.Equal(t, wantSource, sum["agent_role_source"])

					// Stored row untouched and 0 role-change audits.
					trAfter, err := f.store.GetTrigger(ctx, trID)
					require.NoError(t, err)
					var pAfter DispatchAgentEventPayload
					require.NoError(t, json.Unmarshal([]byte(trAfter.Actions[0].Payload), &pAfter))
					assert.Equal(t, string(stored), pAfter.AgentRole)
					assert.Equal(t, src, pAfter.AgentRoleSource)
					assert.Equal(t, 0, countRoleChangeAudits(t, trID))
				})
			}
		}
	}

	// 4. Ceiling and parent-bound enforcement on reclassified ladder rows.
	t.Run("bounded_ceiling_and_parent_bound_cap_reclassified_ladder", func(t *testing.T) {
		parentInstRO, parentInstROIdent := createParentAgent(t, "oracle-parent-inst-ro", AgentRoleReadOnly, DispatchAgentGitHubTokenInstallation)
		_, refusal, out := firePayload(
			t,
			"oracle-parent-ro-cap",
			DispatchAgentEventPayload{
				AgentName:       "oracle-child-parent-ro",
				Template:        "developer",
				Task:            "run",
				GithubToken:     DispatchAgentGitHubTokenUserPreferred,
				AgentRole:       string(AgentRoleFull),
				AgentRoleSource: AgentRoleSourceLadder,
			},
			store.DelegationPrincipalAgent,
			parentInstRO.ID,
			parentInstRO,
			parentInstROIdent,
			principalCeiling,
		)
		require.Nil(t, refusal)
		require.Equal(t, hubfire.FireStatusFired, out.Status)
		child, err := f.store.GetAgent(ctx, out.TargetAgentID)
		require.NoError(t, err)
		assert.Equal(t, string(AgentRoleReadOnly), child.AppliedConfig.AgentRole,
			"parent bound readonly must cap below installation default baseline")

		// Bounded recorded ceiling caps elevated installation default on ladder-sourced row.
		f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, string(AgentRoleFull))
		defer f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, "")
		readonlyCeiling := store.EffectCeiling{
			Kind:          store.EffectCeilingBounded,
			Version:       permissions.CeilingVersionV1,
			PermissionIDs: sortedUniqueIDs(agentScopeCoverage(ScopesForRole(AgentRoleReadOnly))),
		}
		_, refusalC, outC := firePayload(
			t,
			"oracle-recorded-ceiling-cap",
			DispatchAgentEventPayload{
				AgentName:       "oracle-child-ceil-cap",
				Template:        "developer",
				Task:            "run",
				GithubToken:     DispatchAgentGitHubTokenUserPreferred,
				AgentRole:       string(AgentRoleFull),
				AgentRoleSource: AgentRoleSourceLadder,
			},
			store.DelegationPrincipalAgent,
			parentInstFull.ID,
			parentInstFull,
			parentInstIdent,
			readonlyCeiling,
		)
		require.Nil(t, refusalC)
		require.Equal(t, hubfire.FireStatusFired, outC.Status)
		childC, err := f.store.GetAgent(ctx, outC.TargetAgentID)
		require.NoError(t, err)
		defer func() {
			childC.Phase = string(state.PhaseStopped)
			_ = f.store.UpdateAgent(ctx, childC)
			_ = f.store.UpdateAgentStatus(ctx, childC.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)})
		}()
		assert.Equal(t, string(AgentRoleBaseline), childC.AppliedConfig.AgentRole,
			"recorded ceiling must cap ladder-sourced row under parent injection")
	})

	// 5. Legacy empty-source cells explicitly pinned (ptone/scion#10412 §9):
	//    - empty source + EMPTY role => reclassified (lowered to installation default baseline)
	//    - empty source + NON-EMPTY role => legacy-explicit, NEVER lowered
	t.Run("legacy_empty_source_cells_pinned", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			payloadToken    string
			principalKind   string
			principalID     string
			parentAgent     *store.Agent
			ident           Identity
			wantTokenSource string
		}{
			{
				name:            "parent_injection",
				payloadToken:    DispatchAgentGitHubTokenUserPreferred,
				principalKind:   store.DelegationPrincipalAgent,
				principalID:     parentInstFull.ID,
				parentAgent:     parentInstFull,
				ident:           parentInstIdent,
				wantTokenSource: "parent_injection",
			},
			{
				name:            "payload_installation",
				payloadToken:    DispatchAgentGitHubTokenInstallation,
				principalKind:   store.DelegationPrincipalUser,
				principalID:     f.creator.ID,
				ident:           f.creatorIdentity(),
				wantTokenSource: "payload",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				nameSlug := strings.ReplaceAll(tc.name, "_", "-")
				// Empty source + EMPTY role => reclassified (lowered to baseline).
				_, refEmpty, outEmpty := firePayload(
					t,
					"oracle-legacy-empty-"+tc.name,
					DispatchAgentEventPayload{
						AgentName:       "oracle-leg-e-" + nameSlug,
						Template:        "developer",
						Task:            "run",
						GithubToken:     tc.payloadToken,
						AgentRole:       "",
						AgentRoleSource: "",
					},
					tc.principalKind, tc.principalID, tc.parentAgent, tc.ident, principalCeiling,
				)
				require.Nil(t, refEmpty)
				require.Equal(t, hubfire.FireStatusFired, outEmpty.Status)
				agEmpty, err := f.store.GetAgent(ctx, outEmpty.TargetAgentID)
				require.NoError(t, err)
				defer func() {
					agEmpty.Phase = string(state.PhaseStopped)
					_ = f.store.UpdateAgent(ctx, agEmpty)
					_ = f.store.UpdateAgentStatus(ctx, agEmpty.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)})
				}()
				assert.Equal(t, string(AgentRoleBaseline), agEmpty.AppliedConfig.AgentRole,
					"legacy empty source + empty role must be reclassified to baseline")
				sumEmpty := readDelegationSummary(t, agEmpty.ID)
				assert.Equal(t, "installation", sumEmpty["role_ladder"])
				assert.Equal(t, tc.wantTokenSource, sumEmpty["token_source"])
				assert.Equal(t, AgentRoleSourceInstallationDefault, sumEmpty["agent_role_source"])

				// Empty source + NON-EMPTY role => legacy-explicit, NEVER lowered.
				_, refExp, outExp := firePayload(
					t,
					"oracle-legacy-nonempty-"+tc.name,
					DispatchAgentEventPayload{
						AgentName:       "oracle-leg-n-" + nameSlug,
						Template:        "developer",
						Task:            "run",
						GithubToken:     tc.payloadToken,
						AgentRole:       string(AgentRoleFull),
						AgentRoleSource: "",
					},
					tc.principalKind, tc.principalID, tc.parentAgent, tc.ident, principalCeiling,
				)
				require.Nil(t, refExp)
				require.Equal(t, hubfire.FireStatusFired, outExp.Status)
				agExp, err := f.store.GetAgent(ctx, outExp.TargetAgentID)
				require.NoError(t, err)
				defer func() {
					agExp.Phase = string(state.PhaseStopped)
					_ = f.store.UpdateAgent(ctx, agExp)
					_ = f.store.UpdateAgentStatus(ctx, agExp.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)})
				}()
				assert.Equal(t, string(AgentRoleFull), agExp.AppliedConfig.AgentRole,
					"legacy empty source + non-empty role must be treated as explicit and never lowered")
				sumExp := readDelegationSummary(t, agExp.ID)
				assert.Equal(t, "installation", sumExp["role_ladder"])
				assert.Equal(t, tc.wantTokenSource, sumExp["token_source"])
				assert.Equal(t, AgentRoleSourceExplicit, sumExp["agent_role_source"])
			})
		}
	})

	// 6. Every DefinitionKind in scope (ptone/scion#10412 §9): schedule and
	//    scheduled_event fires with an installation-preference parent lower
	//    defaulted roles to installation default (baseline), leave explicit
	//    noAuth unchanged, and leave non-injection on the general ladder.
	t.Run("schedule_and_scheduled_event_definition_kinds", func(t *testing.T) {
		fireScheduled := func(
			t *testing.T,
			defKind string,
			agentName string,
			noAuth bool,
			parent *store.Agent,
			ident Identity,
		) *store.Agent {
			t.Helper()
			raw, err := json.Marshal(DispatchAgentEventPayload{
				AgentName: agentName,
				Template:  "developer",
				Task:      "scheduled-run",
				NoAuth:    noAuth,
			})
			require.NoError(t, err)
			fireID := uuid.NewString()
			defID := uuid.NewString()
			attr := store.InitiatorAttribution{
				InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
				InitiatorPrincipalID:    parent.ID,
				InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
				AttributionVersion:      1,
				AuthorizationRevision:   1,
			}
			req := hubfire.FireRequest{
				ProjectID:  f.proj.ID,
				ActionType: store.TriggerActionDispatchAgent,
				Payload:    string(raw),
				Authority: hubfire.RecordedAuthority{
					DefinitionKind: defKind,
					DefinitionID:   defID,
					FireID:         fireID,
					Attribution:    attr,
					Ceiling:        principalCeiling,
				},
				FireAt: time.Now().UTC(),
			}
			fireAuth := FireAuthority{
				Recorded:      req.Authority,
				PrincipalKind: store.DelegationPrincipalAgent,
				PrincipalID:   parent.ID,
				Ceiling:       principalCeiling,
				Revision:      1,
				agent:         parent,
			}
			authz, refusal, aErr := action.Authorize(ctx, req, fireAuth, ident)
			require.NoError(t, aErr)
			require.Nil(t, refusal)
			out, fErr := action.Fire(ctx, req, authz)
			require.NoError(t, fErr)
			require.Equal(t, hubfire.FireStatusFired, out.Status)
			ag, gErr := f.store.GetAgent(ctx, out.ResultRef)
			require.NoError(t, gErr)
			t.Cleanup(func() {
				ag.Phase = string(state.PhaseStopped)
				_ = f.store.UpdateAgent(ctx, ag)
				_ = f.store.UpdateAgentStatus(ctx, ag.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)})
			})
			return ag
		}

		for _, defKind := range []string{hubfire.DefinitionKindSchedule, hubfire.DefinitionKindScheduledEvent} {
			t.Run(defKind, func(t *testing.T) {
				kindSlug := strings.ReplaceAll(defKind, "_", "-")
				// Defaulted + injected installation token => baseline.
				agDef := fireScheduled(t, defKind, "sched-inj-def-"+kindSlug, false, parentInstFull, parentInstIdent)
				assert.Equal(t, string(AgentRoleBaseline), agDef.AppliedConfig.AgentRole,
					"%s defaulted child of installation parent must resolve to baseline", defKind)
				assert.Equal(t, DispatchAgentGitHubTokenInstallation, agDef.AppliedConfig.GitHubTokenPreference)
				sumDef := readDelegationSummary(t, agDef.ID)
				assert.Equal(t, string(AgentRoleBaseline), sumDef["agent_role"])
				assert.Equal(t, "installation", sumDef["role_ladder"])
				assert.Equal(t, "parent_injection", sumDef["token_source"])

				// Explicit (noAuth: true) + injected installation token => none (unchanged).
				agExp := fireScheduled(t, defKind, "sched-inj-noauth-"+kindSlug, true, parentInstFull, parentInstIdent)
				assert.Equal(t, string(AgentRoleNone), agExp.AppliedConfig.AgentRole,
					"%s explicit noAuth child must stay none", defKind)
				sumExp := readDelegationSummary(t, agExp.ID)
				assert.Equal(t, string(AgentRoleNone), sumExp["agent_role"])
				assert.Equal(t, "installation", sumExp["role_ladder"])
				assert.Equal(t, "parent_injection", sumExp["token_source"])

				// No injection => general ladder unchanged (full).
				agGen := fireScheduled(t, defKind, "sched-gen-def-"+kindSlug, false, parentUserPrefFull, parentUserPrefIdent)
				assert.Equal(t, string(AgentRoleFull), agGen.AppliedConfig.AgentRole,
					"%s child of non-installation parent must keep general ladder (full)", defKind)
				sumGen := readDelegationSummary(t, agGen.ID)
				assert.Equal(t, string(AgentRoleFull), sumGen["agent_role"])
				assert.Equal(t, "general", sumGen["role_ladder"])
				assert.Equal(t, "payload", sumGen["token_source"])
			})
		}
	})

	// 7. path=interactive_create oracle extension (ptone/scion#10515 L-2):
	//    interactive sub-agent creation by an installation-preference parent
	//    applies the same installation ladder to defaulted roles, honours
	//    explicit roles within ceilings and parent bound, never raises above
	//    parent-derived default, and records installation provenance.
	t.Run("path=interactive_create", func(t *testing.T) {
		createInteractive := func(t *testing.T, parent *store.Agent, parentRole AgentRole, reqRole AgentRole, name string) (int, *store.Agent) {
			t.Helper()
			// Grant ScopeAgentCreate so even readonly/baseline parents reach
			// interactive role resolution and exercise the parent-bound min.
			tok, err := f.srv.GenerateAgentToken(parent.ID, f.proj.ID, parent.Ancestry, parentRole, []AgentTokenScope{ScopeAgentCreate})
			require.NoError(t, err)
			bodyBytes, err := json.Marshal(CreateAgentRequest{
				Name:      name,
				Template:  "developer",
				Task:      "interactive-oracle",
				AgentRole: string(reqRole),
			})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/agents", f.proj.ID), bytes.NewReader(bodyBytes))
			req.Header.Set("Authorization", "Bearer "+tok)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			f.srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusCreated {
				return rec.Code, nil
			}
			child, gErr := f.store.GetAgentBySlug(ctx, f.proj.ID, name)
			require.NoError(t, gErr)
			t.Cleanup(func() {
				child.Phase = string(state.PhaseStopped)
				_ = f.store.UpdateAgent(ctx, child)
				_ = f.store.UpdateAgentStatus(ctx, child.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)})
			})
			return rec.Code, child
		}

		parentInstRO, _ := createParentAgent(t, "oracle-int-parent-inst-ro", AgentRoleReadOnly, DispatchAgentGitHubTokenInstallation)
		parentInstBase, _ := createParentAgent(t, "oracle-int-parent-inst-base", AgentRoleBaseline, DispatchAgentGitHubTokenInstallation)

		type interactiveParentSpec struct {
			name        string
			parent      *store.Agent
			parentRole  AgentRole
			isInst      bool
			wantDefault AgentRole
		}
		parents := []interactiveParentSpec{
			{name: "inst_parent_full", parent: parentInstFull, parentRole: AgentRoleFull, isInst: true, wantDefault: AgentRoleBaseline},
			{name: "inst_parent_ro", parent: parentInstRO, parentRole: AgentRoleReadOnly, isInst: true, wantDefault: AgentRoleReadOnly},
			{name: "non_inst_parent_full", parent: parentUserPrefFull, parentRole: AgentRoleFull, isInst: false, wantDefault: AgentRoleFull},
		}
		requestedRoles := []AgentRole{"", AgentRoleReadOnly, AgentRoleBaseline, AgentRoleFull}

		idx := 0
		for _, p := range parents {
			for _, reqRole := range requestedRoles {
				reqLabel := string(reqRole)
				if reqLabel == "" {
					reqLabel = "empty"
				}
				idx++
				cellIdx := idx
				t.Run(fmt.Sprintf("parent=%s/req=%s", p.name, reqLabel), func(t *testing.T) {
					code, child := createInteractive(t, p.parent, p.parentRole, reqRole, fmt.Sprintf("oracle-int-%d", cellIdx))
					if reqRole != "" && CompareRoles(reqRole, p.parentRole) > 0 {
						assert.Equal(t, http.StatusForbidden, code, "explicit role above parent bound must be refused")
						return
					}
					require.Equal(t, http.StatusCreated, code)
					require.NotNil(t, child)
					require.NotNil(t, child.AppliedConfig)
					actualRole := AgentRole(child.AppliedConfig.AgentRole)

					var wantRole AgentRole
					if reqRole == "" {
						wantRole = minRole(p.wantDefault, p.parentRole)
					} else {
						wantRole = minRole(reqRole, p.parentRole)
					}
					assert.Equal(t, string(wantRole), string(actualRole),
						"interactive cell (parent=%s, req=%q) effective role mismatch", p.name, reqRole)
					assert.LessOrEqual(t, CompareRoles(actualRole, p.parentRole), 0, "must never exceed parent bound")
					if reqRole == "" {
						assert.LessOrEqual(t, CompareRoles(actualRole, minRole(p.wantDefault, p.parentRole)), 0,
							"defaulted role must be <= min(applicable ladder default, parent-derived)")
					} else {
						assert.LessOrEqual(t, CompareRoles(actualRole, reqRole), 0, "explicit role must be <= requested")
					}

					if p.isInst {
						assert.Equal(t, DispatchAgentGitHubTokenInstallation, child.AppliedConfig.GitHubTokenPreference)
						sum := readDelegationSummary(t, child.ID)
						assert.Equal(t, string(actualRole), sum["agent_role"])
						assert.Equal(t, "installation", sum["role_ladder"])
						assert.Equal(t, "parent_preference", sum["token_source"])
						if reqRole == "" {
							assert.Equal(t, AgentRoleSourceInstallationDefault, sum["agent_role_source"])
						} else {
							assert.Equal(t, AgentRoleSourceExplicit, sum["agent_role_source"])
						}
					} else {
						assert.Empty(t, child.AppliedConfig.GitHubTokenPreference)
					}
				})
			}
		}

		// Elevated installation default (full) under a baseline parent must NEVER raise above parentRole.
		t.Run("elevated_install_default_never_raises_above_parent_role", func(t *testing.T) {
			f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, string(AgentRoleFull))
			defer f.setProjectAnnotation(t, projectSettingDefaultInstallationAgentRole, "")
			code, child := createInteractive(t, parentInstBase, AgentRoleBaseline, "", "oracle-int-no-raise")
			require.Equal(t, http.StatusCreated, code)
			assert.Equal(t, string(AgentRoleBaseline), child.AppliedConfig.AgentRole,
				"defaulted interactive child must never raise above parent-derived default")
		})

		// Project max ceiling caps defaulted role and refuses explicit over-request
		// for installation-preference parents, while keeping non-installation
		// agent parents unchanged (silently capped at project max).
		t.Run("project_max_ceiling_enforced_on_interactive_installation_child", func(t *testing.T) {
			f.setProjectAnnotation(t, projectSettingMaxAgentRole, string(AgentRoleReadOnly))
			defer f.setProjectAnnotation(t, projectSettingMaxAgentRole, "")

			codeDef, childDef := createInteractive(t, parentInstFull, AgentRoleFull, "", "oracle-int-pmax-def")
			require.Equal(t, http.StatusCreated, codeDef)
			assert.Equal(t, string(AgentRoleReadOnly), childDef.AppliedConfig.AgentRole,
				"project max readonly must cap defaulted installation child")

			codeExp, _ := createInteractive(t, parentInstFull, AgentRoleFull, AgentRoleFull, "oracle-int-pmax-exp")
			assert.Equal(t, http.StatusForbidden, codeExp,
				"explicit full above project max readonly must be refused for installation parent")

			// Non-installation agent parent at full under project max readonly:
			// explicit full stays 201 silently capped to readonly, defaulted => readonly.
			codeNonInstExp, childNonInstExp := createInteractive(t, parentUserPrefFull, AgentRoleFull, AgentRoleFull, "oracle-int-pmax-noninst-exp")
			require.Equal(t, http.StatusCreated, codeNonInstExp,
				"non-installation agent parent explicit role above project max must remain silently capped (201)")
			assert.Equal(t, string(AgentRoleReadOnly), childNonInstExp.AppliedConfig.AgentRole)
			assert.Empty(t, childNonInstExp.AppliedConfig.GitHubTokenPreference)

			codeNonInstDef, childNonInstDef := createInteractive(t, parentUserPrefFull, AgentRoleFull, "", "oracle-int-pmax-noninst-def")
			require.Equal(t, http.StatusCreated, codeNonInstDef)
			assert.Equal(t, string(AgentRoleReadOnly), childNonInstDef.AppliedConfig.AgentRole)
			assert.Empty(t, childNonInstDef.AppliedConfig.GitHubTokenPreference)
		})
	})
}

// TestInstallationAgentDefaultRole_InteractiveSubAgentParity verifies
// ptone/scion#10515 L-2: interactive sub-agent creation by an installation-pref
// parent defaults to baseline (installation ladder), honours explicit full
// within ceilings/parent bound, records installation provenance, and leaves
// non-installation parents unchanged.
func TestInstallationAgentDefaultRole_InteractiveSubAgentParity(t *testing.T) {
	f := newInstDefaultRoleFixture(t, "interactive-subagent-parity")
	ctx := context.Background()

	createParent := func(t *testing.T, slug string, role AgentRole, ghPref string) (*store.Agent, string) {
		t.Helper()
		ag := &store.Agent{
			ID:              uuid.NewString(),
			Slug:            slug,
			Name:            slug,
			ProjectID:       f.proj.ID,
			RuntimeBrokerID: f.broker.ID,
			Phase:           string(state.PhaseRunning),
			CreatedBy:       f.creator.ID,
			OwnerID:         f.creator.ID,
			Ancestry:        []string{f.creator.ID},
			AppliedConfig: &store.AgentAppliedConfig{
				AgentRole:             string(role),
				GitHubTokenPreference: ghPref,
			},
		}
		require.NoError(t, f.store.CreateAgent(ctx, ag))
		require.NoError(t, f.store.CreateDelegationEdge(ctx, &store.DelegationEdge{
			ID:            uuid.NewString(),
			DelegatorType: store.DelegationPrincipalUser,
			DelegatorID:   f.creator.ID,
			DelegateType:  store.DelegationPrincipalAgent,
			DelegateID:    ag.ID,
			ScopeType:     store.RoleScopeProject,
			ScopeID:       f.proj.ID,
			Role:          string(role),
			Active:        true,
			AuthorityProvenance: store.AuthorityProvenance{
				ProvenanceVersion:    store.ProvenanceVersionV1,
				SourcePrincipalKind:  store.DelegationPrincipalUser,
				SourcePrincipalID:    f.creator.ID,
				SourceCredentialKind: store.SourceCredentialSession,
			},
			EffectCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
		}))
		tok, err := f.srv.GenerateAgentToken(ag.ID, f.proj.ID, ag.Ancestry, role, []AgentTokenScope{ScopeAgentCreate})
		require.NoError(t, err)
		return ag, tok
	}

	postCreate := func(t *testing.T, token string, reqBody CreateAgentRequest) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(reqBody)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/agents", f.proj.ID), bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	readAudit := func(t *testing.T, agentID string) map[string]any {
		t.Helper()
		audits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: mutationTypeAgentDelegation,
			TargetID:     agentID,
		})
		require.NoError(t, err)
		require.NotEmpty(t, audits)
		var sum map[string]any
		require.NoError(t, json.Unmarshal([]byte(audits[0].AfterSummary), &sum))
		return sum
	}

	_, instFullTok := createParent(t, "l2-inst-full", AgentRoleFull, DispatchAgentGitHubTokenInstallation)
	_, instROTok := createParent(t, "l2-inst-ro", AgentRoleReadOnly, DispatchAgentGitHubTokenInstallation)
	_, nonInstFullTok := createParent(t, "l2-noninst-full", AgentRoleFull, "")

	t.Run("installation_parent_full_omitted_role_defaults_to_baseline", func(t *testing.T) {
		rec := postCreate(t, instFullTok, CreateAgentRequest{
			Name:     "l2-child-default",
			Template: "developer",
			Task:     "run",
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		child, err := f.store.GetAgentBySlug(ctx, f.proj.ID, "l2-child-default")
		require.NoError(t, err)
		assert.Equal(t, string(AgentRoleBaseline), child.AppliedConfig.AgentRole)
		assert.Equal(t, DispatchAgentGitHubTokenInstallation, child.AppliedConfig.GitHubTokenPreference)

		sum := readAudit(t, child.ID)
		assert.Equal(t, string(AgentRoleBaseline), sum["agent_role"])
		assert.Equal(t, "installation", sum["role_ladder"])
		assert.Equal(t, "parent_preference", sum["token_source"])
		assert.Equal(t, AgentRoleSourceInstallationDefault, sum["agent_role_source"])
		assert.Equal(t, DispatchAgentGitHubTokenInstallation, sum["github_token_preference"])
	})

	t.Run("installation_parent_full_explicit_full_honoured", func(t *testing.T) {
		rec := postCreate(t, instFullTok, CreateAgentRequest{
			Name:      "l2-child-explicit-full",
			Template:  "developer",
			Task:      "run",
			AgentRole: string(AgentRoleFull),
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		child, err := f.store.GetAgentBySlug(ctx, f.proj.ID, "l2-child-explicit-full")
		require.NoError(t, err)
		assert.Equal(t, string(AgentRoleFull), child.AppliedConfig.AgentRole)
		assert.Equal(t, DispatchAgentGitHubTokenInstallation, child.AppliedConfig.GitHubTokenPreference)

		sum := readAudit(t, child.ID)
		assert.Equal(t, string(AgentRoleFull), sum["agent_role"])
		assert.Equal(t, "installation", sum["role_ladder"])
		assert.Equal(t, "parent_preference", sum["token_source"])
		assert.Equal(t, AgentRoleSourceExplicit, sum["agent_role_source"])
	})

	t.Run("installation_parent_readonly_omitted_role_never_raises", func(t *testing.T) {
		rec := postCreate(t, instROTok, CreateAgentRequest{
			Name:     "l2-child-ro-default",
			Template: "developer",
			Task:     "run",
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		child, err := f.store.GetAgentBySlug(ctx, f.proj.ID, "l2-child-ro-default")
		require.NoError(t, err)
		assert.Equal(t, string(AgentRoleReadOnly), child.AppliedConfig.AgentRole)
		assert.Equal(t, DispatchAgentGitHubTokenInstallation, child.AppliedConfig.GitHubTokenPreference)
	})

	t.Run("non_installation_parent_full_omitted_role_unchanged", func(t *testing.T) {
		rec := postCreate(t, nonInstFullTok, CreateAgentRequest{
			Name:     "l2-child-noninst",
			Template: "developer",
			Task:     "run",
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		child, err := f.store.GetAgentBySlug(ctx, f.proj.ID, "l2-child-noninst")
		require.NoError(t, err)
		assert.Equal(t, string(AgentRoleFull), child.AppliedConfig.AgentRole)
		assert.Empty(t, child.AppliedConfig.GitHubTokenPreference)
	})

	t.Run("installation_parent_with_secrets_preserves_secret_keys_and_role_ladder", func(t *testing.T) {
		prevReg := f.srv.experimentRegistry()
		var active []experiments.Experiment
		for _, e := range prevReg.All() {
			if e.Name == experiments.AgentSecrets {
				e.Default = true
			}
			active = append(active, e)
		}
		reg, err := experiments.NewRegistry(active, prevReg.Retired())
		require.NoError(t, err)
		prevSecBackend := f.srv.secretBackend
		f.srv.mu.Lock()
		f.srv.experiments = reg
		f.srv.secretBackend = secret.NewLocalBackend(f.store, "test-hub-id", "test-secret")
		f.srv.mu.Unlock()
		defer func() {
			f.srv.mu.Lock()
			f.srv.experiments = prevReg
			f.srv.secretBackend = prevSecBackend
			f.srv.mu.Unlock()
		}()

		rec := postCreate(t, instFullTok, CreateAgentRequest{
			Name:     "l2-child-with-secrets",
			Template: "developer",
			Task:     "run",
			Secrets: []AgentSecretInput{
				{Key: "API_TOKEN", Value: "test-secret-value"},
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		child, err := f.store.GetAgentBySlug(ctx, f.proj.ID, "l2-child-with-secrets")
		require.NoError(t, err)
		assert.Equal(t, string(AgentRoleBaseline), child.AppliedConfig.AgentRole)

		sum := readAudit(t, child.ID)
		assert.Equal(t, []any{"API_TOKEN"}, sum["secret_keys"],
			"audit summary must preserve secret_keys alongside installation provenance")
		assert.Equal(t, "installation", sum["role_ladder"])
		assert.Equal(t, "parent_preference", sum["token_source"])
		assert.Equal(t, AgentRoleSourceInstallationDefault, sum["agent_role_source"])
		assert.Equal(t, DispatchAgentGitHubTokenInstallation, sum["github_token_preference"])
	})

	t.Run("hub_default_max_agent_role_caps_defaulted_and_refuses_explicit", func(t *testing.T) {
		f.setHubRoleDefaults("", string(AgentRoleBaseline))
		defer f.setHubRoleDefaults("", "")

		// Project max is unset; hub DefaultMaxAgentRole=baseline caps defaulted
		// child to baseline and refuses explicit full with 403.
		recDef := postCreate(t, instFullTok, CreateAgentRequest{
			Name:     "l2-child-hubmax-def",
			Template: "developer",
			Task:     "run",
		})
		require.Equal(t, http.StatusCreated, recDef.Code, recDef.Body.String())
		childDef, err := f.store.GetAgentBySlug(ctx, f.proj.ID, "l2-child-hubmax-def")
		require.NoError(t, err)
		assert.Equal(t, string(AgentRoleBaseline), childDef.AppliedConfig.AgentRole)

		recExp := postCreate(t, instFullTok, CreateAgentRequest{
			Name:      "l2-child-hubmax-exp",
			Template:  "developer",
			Task:      "run",
			AgentRole: string(AgentRoleFull),
		})
		assert.Equal(t, http.StatusForbidden, recExp.Code,
			"explicit full above hub DefaultMaxAgentRole=baseline must be refused with 403")
	})
}

// TestInstallationAgentDefaultRole_CarryInjectionDecisionToCreate verifies
// ptone/scion#10515 L-1: dispatchAgentAction.Authorize carries the parent
// injection decision into fireTriggerDispatchAgent and createAgentHeadless so
// create uses the carried decision rather than re-reading the store, and fails
// closed with a content-free error when the carried decision is inconsistent
// with create's inputs or attached parent record.
func TestInstallationAgentDefaultRole_CarryInjectionDecisionToCreate(t *testing.T) {
	f := newInstDefaultRoleFixture(t, "carry-injection-decision")
	ctx := context.Background()
	action := &dispatchAgentAction{srv: f.srv}
	principalCeiling := store.EffectCeiling{Kind: store.EffectCeilingPrincipal}

	createParent := func(t *testing.T, slug string, ghPref string) (*store.Agent, AgentIdentity) {
		t.Helper()
		ag := &store.Agent{
			ID:              uuid.NewString(),
			Slug:            slug,
			Name:            slug,
			ProjectID:       f.proj.ID,
			RuntimeBrokerID: f.broker.ID,
			Phase:           string(state.PhaseRunning),
			CreatedBy:       f.creator.ID,
			OwnerID:         f.creator.ID,
			Ancestry:        []string{f.creator.ID},
			AppliedConfig: &store.AgentAppliedConfig{
				AgentRole:             string(AgentRoleFull),
				GitHubTokenPreference: ghPref,
			},
		}
		require.NoError(t, f.store.CreateAgent(ctx, ag))
		require.NoError(t, f.store.CreateDelegationEdge(ctx, &store.DelegationEdge{
			ID:            uuid.NewString(),
			DelegatorType: store.DelegationPrincipalUser,
			DelegatorID:   f.creator.ID,
			DelegateType:  store.DelegationPrincipalAgent,
			DelegateID:    ag.ID,
			ScopeType:     store.RoleScopeProject,
			ScopeID:       f.proj.ID,
			Role:          string(AgentRoleFull),
			Active:        true,
			AuthorityProvenance: store.AuthorityProvenance{
				ProvenanceVersion:    store.ProvenanceVersionV1,
				SourcePrincipalKind:  store.DelegationPrincipalUser,
				SourcePrincipalID:    f.creator.ID,
				SourceCredentialKind: store.SourceCredentialSession,
			},
			EffectCeiling: principalCeiling,
		}))
		ident := &agentIdentityWrapper{&AgentTokenClaims{
			Claims:    jwt.Claims{Subject: ag.ID},
			ProjectID: f.proj.ID,
			Scopes:    ScopesForRole(AgentRoleFull),
		}}
		return ag, ident
	}

	buildTriggerFireReq := func(t *testing.T, name string, payload DispatchAgentEventPayload, parent *store.Agent) (hubfire.FireRequest, FireAuthority) {
		t.Helper()
		raw, err := json.Marshal(payload)
		require.NoError(t, err)
		tr := &store.Trigger{
			ID:          uuid.NewString(),
			ProjectID:   f.proj.ID,
			Name:        name,
			SourceKind:  store.TriggerSourceKindWebhook,
			SourceID:    f.endpoint.ID,
			MatchTypes:  []string{"webhook.received"},
			Actions:     []store.TriggerAction{{Type: store.TriggerActionDispatchAgent, Payload: string(raw)}},
			SubjectMode: store.TriggerSubjectModeNew,
			Status:      store.TriggerStatusActive,
			CreatedBy:   parent.ID,
			CreatedAt:   time.Now().UTC(),
			InitiatorAttribution: store.InitiatorAttribution{
				InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
				InitiatorPrincipalID:    parent.ID,
				InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
				AttributionVersion:      1,
				AuthorizationRevision:   1,
			},
			AuthorityCeiling: principalCeiling,
		}
		require.NoError(t, f.store.CreateTrigger(ctx, tr))
		fireID := uuid.NewString()
		req := hubfire.FireRequest{
			ProjectID:  f.proj.ID,
			ActionType: store.TriggerActionDispatchAgent,
			Payload:    tr.Actions[0].Payload,
			Authority: hubfire.RecordedAuthority{
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   tr.ID,
				FireID:         fireID,
				Attribution:    tr.InitiatorAttribution,
				Ceiling:        tr.AuthorityCeiling,
			},
			Event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  f.proj.ID,
				SourceKind: store.TriggerSourceKindWebhook,
				SourceID:   f.endpoint.ID,
				Type:       "webhook.received",
				Subject:    "s-" + fireID,
				ReceivedAt: time.Now().UTC(),
				Attributes: map[string]string{"signature_mode": store.WebhookSignatureModeScionV1, "delivery": fireID},
				Trigger:    &hubfire.FireTriggerRef{ID: tr.ID, Name: tr.Name, SubjectMode: store.TriggerSubjectModeNew},
			},
			FireAt: time.Now().UTC(),
		}
		fireAuth := FireAuthority{
			Recorded:      req.Authority,
			PrincipalKind: store.DelegationPrincipalAgent,
			PrincipalID:   parent.ID,
			Ceiling:       tr.AuthorityCeiling,
			Revision:      tr.AuthorizationRevision,
			agent:         parent,
		}
		return req, fireAuth
	}

	t.Run("agreement_uses_carried_decision_without_rereading_store", func(t *testing.T) {
		parent, ident := createParent(t, "l1-parent-general-flip", DispatchAgentGitHubTokenUserPreferred)
		req, fireAuth := buildTriggerFireReq(t, "l1-trig-flip", DispatchAgentEventPayload{
			AgentName:       "l1-child-no-reread",
			Template:        "developer",
			Task:            "run",
			GithubToken:     DispatchAgentGitHubTokenUserPreferred,
			AgentRole:       string(AgentRoleFull),
			AgentRoleSource: AgentRoleSourceLadder,
		}, parent)

		authz, refusal, err := action.Authorize(ctx, req, fireAuth, ident)
		require.NoError(t, err)
		require.Nil(t, refusal)
		da, ok := authz.(*dispatchAgentAuthorized)
		require.True(t, ok)
		assert.True(t, da.resolvedRole.parentInstDecided)
		assert.False(t, da.resolvedRole.parentUsesInst)
		assert.Equal(t, roleLadderGeneral, da.resolvedRole.roleLadder)
		assert.Equal(t, tokenSourcePayload, da.resolvedRole.tokenSource)

		// Clear da.auth.agent (forcing any re-read to hit the store) and flip
		// the parent's stored preference to installation AFTER Authorize and
		// BEFORE Fire. Because Fire and createAgentHeadless use Authorize's
		// carried decision instead of re-reading the store, the child must NOT
		// receive the installation token alongside the general-ladder full role.
		da.auth.agent = nil
		parent.AppliedConfig.GitHubTokenPreference = DispatchAgentGitHubTokenInstallation
		require.NoError(t, f.store.UpdateAgent(ctx, parent))

		out, fErr := action.Fire(ctx, req, authz)
		require.NoError(t, fErr)
		require.Equal(t, hubfire.FireStatusFired, out.Status)
		child, gErr := f.store.GetAgent(ctx, out.TargetAgentID)
		require.NoError(t, gErr)
		assert.Equal(t, string(AgentRoleFull), child.AppliedConfig.AgentRole)
		assert.Equal(t, DispatchAgentGitHubTokenUserPreferred, child.AppliedConfig.GitHubTokenPreference,
			"createAgentHeadless must use Authorize's carried decision, not re-read the store")
	})

	t.Run("agreement_installation_parent_end_to_end_unchanged", func(t *testing.T) {
		parent, ident := createParent(t, "l1-parent-inst-agree", DispatchAgentGitHubTokenInstallation)
		req, fireAuth := buildTriggerFireReq(t, "l1-trig-agree", DispatchAgentEventPayload{
			AgentName:       "l1-child-inst-agree",
			Template:        "developer",
			Task:            "run",
			GithubToken:     DispatchAgentGitHubTokenUserPreferred,
			AgentRole:       string(AgentRoleFull),
			AgentRoleSource: AgentRoleSourceLadder,
		}, parent)

		authz, refusal, err := action.Authorize(ctx, req, fireAuth, ident)
		require.NoError(t, err)
		require.Nil(t, refusal)
		da, ok := authz.(*dispatchAgentAuthorized)
		require.True(t, ok)
		assert.True(t, da.resolvedRole.parentInstDecided)
		assert.True(t, da.resolvedRole.parentUsesInst)
		assert.Equal(t, roleLadderInstallation, da.resolvedRole.roleLadder)
		assert.Equal(t, tokenSourceParentInjection, da.resolvedRole.tokenSource)

		out, fErr := action.Fire(ctx, req, authz)
		require.NoError(t, fErr)
		require.Equal(t, hubfire.FireStatusFired, out.Status)
		child, gErr := f.store.GetAgent(ctx, out.TargetAgentID)
		require.NoError(t, gErr)
		assert.Equal(t, string(AgentRoleBaseline), child.AppliedConfig.AgentRole)
		assert.Equal(t, DispatchAgentGitHubTokenInstallation, child.AppliedConfig.GitHubTokenPreference)
	})

	t.Run("inconsistent_carried_decision_fails_closed_content_free", func(t *testing.T) {
		parentInst, parentInstIdent := createParent(t, "l1-parent-disagree-inst", DispatchAgentGitHubTokenInstallation)
		parentGen, parentGenIdent := createParent(t, "l1-parent-disagree-gen", DispatchAgentGitHubTokenUserPreferred)

		baseHC := func(parent *store.Agent, ident AgentIdentity, name string, hcToken string, rr headlessResolvedRole, attachAgent bool) HeadlessCreate {
			fa := FireAuthority{
				PrincipalKind: store.DelegationPrincipalAgent,
				PrincipalID:   parent.ID,
				Revision:      1,
				Recorded: hubfire.RecordedAuthority{
					DefinitionKind: hubfire.DefinitionKindTrigger,
					DefinitionID:   uuid.NewString(),
					FireID:         uuid.NewString(),
				},
			}
			if attachAgent {
				fa.agent = parent
			}
			return HeadlessCreate{
				ProjectID:   f.proj.ID,
				Authority:   fa,
				Identity:    ident,
				CreatorName: parent.Name,
				EdgeCeiling: principalCeiling,
				EdgeProvenance: store.AuthorityProvenance{
					ProvenanceVersion:           store.ProvenanceVersionV1,
					SourcePrincipalKind:         store.DelegationPrincipalAgent,
					SourcePrincipalID:           parent.ID,
					SourceCredentialKind:        store.SourceCredentialScheduler,
					SourceEventID:               uuid.NewString(),
					SourceAuthorizationRevision: 1,
				},
				resolvedRole: &rr,
				Name:         name,
				Template:     "developer",
				Task:         "run",
				GitHubToken:  hcToken,
				Detached:     true,
			}
		}

		cases := []struct {
			name        string
			parent      *store.Agent
			ident       AgentIdentity
			hcToken     string
			rr          headlessResolvedRole
			attachAgent bool
		}{
			{
				name:        "hc_installation_token_with_general_ladder",
				parent:      parentGen,
				ident:       parentGenIdent,
				hcToken:     DispatchAgentGitHubTokenInstallation,
				rr:          headlessResolvedRole{preCapRole: AgentRoleFull, roleLadder: roleLadderGeneral, tokenSource: tokenSourcePayload, parentUsesInst: false, parentInstDecided: true},
				attachAgent: false,
			},
			{
				name:        "installation_ladder_without_installation_token",
				parent:      parentGen,
				ident:       parentGenIdent,
				hcToken:     DispatchAgentGitHubTokenUserPreferred,
				rr:          headlessResolvedRole{preCapRole: AgentRoleBaseline, roleLadder: roleLadderInstallation, tokenSource: tokenSourcePayload, parentUsesInst: false, parentInstDecided: true},
				attachAgent: false,
			},
			{
				name:        "parent_injection_without_parent_uses_inst",
				parent:      parentGen,
				ident:       parentGenIdent,
				hcToken:     DispatchAgentGitHubTokenInstallation,
				rr:          headlessResolvedRole{preCapRole: AgentRoleBaseline, roleLadder: roleLadderInstallation, tokenSource: tokenSourceParentInjection, parentUsesInst: false, parentInstDecided: true},
				attachAgent: false,
			},
			{
				name:        "attached_parent_installation_inconsistent_with_carried_false",
				parent:      parentInst,
				ident:       parentInstIdent,
				hcToken:     DispatchAgentGitHubTokenUserPreferred,
				rr:          headlessResolvedRole{preCapRole: AgentRoleFull, roleLadder: roleLadderGeneral, tokenSource: tokenSourcePayload, parentUsesInst: false, parentInstDecided: true},
				attachAgent: true,
			},
			{
				name:        "store_fallback_observes_installation_with_general_ladder",
				parent:      parentInst,
				ident:       parentInstIdent,
				hcToken:     DispatchAgentGitHubTokenUserPreferred,
				rr:          headlessResolvedRole{preCapRole: AgentRoleFull, roleLadder: roleLadderGeneral, tokenSource: tokenSourcePayload, parentInstDecided: false},
				attachAgent: false,
			},
			{
				name:        "attached_parent_general_inconsistent_with_carried_true",
				parent:      parentGen,
				ident:       parentGenIdent,
				hcToken:     DispatchAgentGitHubTokenUserPreferred,
				rr:          headlessResolvedRole{preCapRole: AgentRoleBaseline, roleLadder: roleLadderInstallation, tokenSource: tokenSourceParentInjection, parentUsesInst: true, parentInstDecided: true},
				attachAgent: true,
			},
		}

		for i, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				beforeAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
					TargetType:   "agent",
					MutationType: mutationTypeAgentDelegation,
				})
				require.NoError(t, err)

				childSlug := fmt.Sprintf("l1-disagree-%d", i)
				ag, cErr := f.srv.createAgentHeadless(ctx, baseHC(tc.parent, tc.ident, childSlug, tc.hcToken, tc.rr, tc.attachAgent))
				require.Error(t, cErr)
				assert.ErrorIs(t, cErr, errHeadlessTokenDecisionMismatch)
				assert.Nil(t, ag)
				// Content-free check: error must not leak parent ID or token preference values.
				assert.NotContains(t, cErr.Error(), tc.parent.ID)
				assert.NotContains(t, cErr.Error(), DispatchAgentGitHubTokenInstallation)

				_, gErr := f.store.GetAgentBySlug(ctx, f.proj.ID, childSlug)
				assert.ErrorIs(t, gErr, store.ErrNotFound, "no child agent may be persisted on decision mismatch")

				afterAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
					TargetType:   "agent",
					MutationType: mutationTypeAgentDelegation,
				})
				require.NoError(t, err)
				assert.Len(t, afterAudits, len(beforeAudits), "no delegation audit may be written on decision mismatch")
			})
		}
	})
}
