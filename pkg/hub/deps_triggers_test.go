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
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/agentrole"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/GoogleCloudPlatform/scion/pkg/triggertemplate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testTriggerPresetCatalog struct {
	presets []source.Preset
}

func (c testTriggerPresetCatalog) List() []source.Preset {
	return c.presets
}

func (c testTriggerPresetCatalog) Compile(source.Preset, map[string]any) (source.CompiledMatch, source.SuggestedAction, error) {
	return source.CompiledMatch{}, source.SuggestedAction{}, nil
}

func TestTriggerDeps_LiveAdapterAndZeroAllocs(t *testing.T) {
	ctx := context.Background()

	// Nil *Server must return untyped nil for Store(), Authz(),
	// LookupTriggerPresetCatalog(), nil for RegisteredTriggerSourcePresetKinds(),
	// baseDeps{} for Callers(), and fail closed on RefuseVisitor,
	// SourceKindPolicyEnabled, and CompileTriggerPreset.
	nilDeps := triggerDeps{s: nil}
	assert.True(t, nilDeps.Store() == nil, "nil *Server Store() must be untyped nil")
	assert.True(t, nilDeps.Authz() == nil, "nil *Server Authz() must be untyped nil")
	assert.True(t, nilDeps.Storage() == nil, "nil *Server Storage() must be untyped nil")
	assert.False(t, nilDeps.ExperimentEnabled(experiments.Triggers), "nil *Server ExperimentEnabled must fail closed")
	assert.Equal(t, listOptionsFromQuery(url.Values{"limit": {"10"}}), nilDeps.ListOptionsFromQuery(url.Values{"limit": {"10"}}))
	assert.Equal(t, baseDeps{}, nilDeps.Callers())
	assert.Nil(t, nilDeps.RegisteredTriggerSourcePresetKinds(), "nil *Server RegisteredTriggerSourcePresetKinds() must return nil")
	assert.True(t, nilDeps.LookupTriggerPresetCatalog("github") == nil, "nil *Server LookupTriggerPresetCatalog() must return untyped nil")

	wNilAuthz := httptest.NewRecorder()
	reqNilAuthz := httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-1/trigger-events", nil)
	assert.False(t, nilDeps.AuthorizeTriggerAccess(wNilAuthz, reqNilAuthz, "proj-1", ActionList), "nil *Server AuthorizeTriggerAccess must fail closed")
	assert.False(t, nilDeps.TriggerAccessDecision(ctx, "proj-1", ActionRead, &store.Trigger{ID: "tr-1"}), "nil *Server TriggerAccessDecision must fail closed")
	assert.False(t, nilDeps.AuthorizeTriggerEventAccess(wNilAuthz, reqNilAuthz, "proj-1", ActionList), "nil *Server AuthorizeTriggerEventAccess must fail closed")
	assert.False(t, nilDeps.AuthorizeTriggerEventRow(wNilAuthz, reqNilAuthz, "proj-1", ActionRead, &store.TriggerEvent{ID: "ev-1", ProjectID: "proj-1"}), "nil *Server AuthorizeTriggerEventRow must fail closed")
	assert.False(t, nilDeps.TriggerEventAccessDecision(ctx, "proj-1", ActionRead, &store.TriggerEvent{ID: "ev-1", ProjectID: "proj-1"}), "nil *Server TriggerEventAccessDecision must fail closed")
	assert.False(t, nilDeps.WebhookEndpointAccessDecision(ctx, "proj-1", ActionRead, &store.WebhookEndpoint{ID: "ep-1", ProjectID: "proj-1"}), "nil *Server WebhookEndpointAccessDecision must fail closed")
	assert.Empty(t, wNilAuthz.Body.Bytes(), "nil *Server authz forwarders must not write to ResponseWriter")

	nilRev := nilDeps.NewTriggerRevealer(ctx)
	require.NotNil(t, nilRev, "nil *Server NewTriggerRevealer must return non-nil fail-closed revealer")
	assert.False(t, nilRev.Reveals("agent-1"))
	assert.Equal(t, string(agentrole.AgentRoleNone), nilRev.EffectiveDispatchAgentRole(store.Trigger{}, TriggerActionSpec{NoAuth: true, AgentRole: "full"}))
	assert.Equal(t, "baseline", nilRev.EffectiveDispatchAgentRole(store.Trigger{}, TriggerActionSpec{AgentRole: "baseline"}))
	assert.Equal(t, "custom", nilRev.ResolveEffectiveDispatchGitHubToken("custom", store.TriggerSourceKindGitHub))
	assert.Equal(t, firepayload.DispatchAgentGitHubTokenUserPreferred, nilRev.ResolveEffectiveDispatchGitHubToken("", store.TriggerSourceKindGitHub))
	assert.Equal(t, firepayload.DispatchAgentGitHubTokenUserPreferred, nilRev.ResolveEffectiveDispatchGitHubToken("", store.TriggerSourceKindWebhook))
	for _, tc := range []struct {
		name      string
		eventType string
		raw       string
	}{
		{name: "exec_type", eventType: firepayload.ScheduledEventTypeExec, raw: `{"agentId":"a1","command":["sh","-c","secret"]}`},
		{name: "sneaky_exec", eventType: "message", raw: `{"agentId":"a1","command":["echo","hi"]}`},
		{name: "plain_message", eventType: "message", raw: `{"agentId":"a1","message":"hello"}`},
	} {
		assert.Equal(t, noOpExecRevealer{}.PayloadFor(tc.eventType, tc.raw), nilRev.PayloadFor(tc.eventType, tc.raw),
			"noOpTriggerRevealer.PayloadFor must match noOpExecRevealer byte-for-byte (%s)", tc.name)
	}

	alwaysEnabledPolicy := trigger.SourceKindPolicy{
		Enabled: func(context.Context) bool { return true },
	}
	assert.False(t, nilDeps.SourceKindPolicyEnabled(ctx, alwaysEnabledPolicy),
		"nil *Server SourceKindPolicyEnabled must fail closed")

	wNilVisitor := httptest.NewRecorder()
	assert.True(t, nilDeps.RefuseVisitor(wNilVisitor, &DevUser{id: DevUserID}),
		"nil *Server RefuseVisitor must fail closed")
	assert.Equal(t, http.StatusForbidden, wNilVisitor.Code)

	compiledNil, cErrNil, foundNil, resolveErrNil := nilDeps.CompileTriggerPreset(ctx, "github", "proj-1", "github.pr_opened", nil)
	assert.Nil(t, compiledNil)
	assert.Nil(t, cErrNil)
	assert.False(t, foundNil)
	assert.NoError(t, resolveErrNil)

	// P2c methods on nil *Server must fail closed without panicking.
	assert.Nil(t, nilDeps.TriggerRules(), "nil *Server TriggerRules() must return nil")
	assert.Nil(t, nilDeps.RuleEngine(), "nil *Server RuleEngine() must return nil")
	assert.False(t, nilDeps.RuleProposalsEnabled(), "nil *Server RuleProposalsEnabled() must fail closed")
	assert.False(t, nilDeps.AgentHoldsDirectRuleAuthoring(ctx, "proj-1", "trigger.create"), "nil *Server AgentHoldsDirectRuleAuthoring must fail closed")
	assert.Equal(t, store.InitiatorAttribution{}, nilDeps.ReattributeInitiator(ctx, store.InitiatorAttribution{AuthorizationRevision: 3}), "nil *Server ReattributeInitiator must fail closed")
	wNilFlip := httptest.NewRecorder()
	reqNilFlip := httptest.NewRequest(http.MethodPost, "/api/v1/projects/proj-1/triggers", nil)
	assert.Equal(t, AgentAuthoringFlipHandled, nilDeps.AgentAuthoringFlip(wNilFlip, reqNilFlip, AgentAuthoringFlipRequest{ProjectID: "proj-1", Verb: store.RuleProposalVerbCreate}),
		"nil *Server AgentAuthoringFlip must fail closed")
	assert.Equal(t, http.StatusServiceUnavailable, wNilFlip.Code)
	assert.Equal(t, AgentAuthoringFlipHandled, nilDeps.AgentAuthoringFlip(nil, nil, AgentAuthoringFlipRequest{ProjectID: "proj-1"}),
		"nil *Server + nil ResponseWriter/Request AgentAuthoringFlip must fail closed without panicking")

	// Unset fields on a non-nil *Server must also return untyped nil (no typed nil).
	uninitSrv := &Server{}
	uninitDeps := triggerDeps{s: uninitSrv}
	assert.True(t, uninitDeps.Store() == nil, "unset Server.store must return untyped nil")
	assert.True(t, uninitDeps.Authz() == nil, "unset Server.authzService must return untyped nil")
	assert.True(t, uninitDeps.Storage() == nil, "unset Server.storage must return untyped nil")
	assert.Nil(t, uninitDeps.TriggerRules(), "unset Server.triggerRules must return nil")
	assert.Nil(t, uninitDeps.RuleEngine(), "unset Server.rules must return nil")
	assert.Equal(t, AgentAuthoringFlipHandled, uninitDeps.AgentAuthoringFlip(nil, nil, AgentAuthoringFlipRequest{ProjectID: "proj-1"}),
		"nil *http.Request AgentAuthoringFlip must fail closed")
	assert.Equal(t, baseDeps{}, uninitDeps.Callers())
	uninitRev := uninitDeps.NewTriggerRevealer(ctx)
	require.NotNil(t, uninitRev, "nil-store Server NewTriggerRevealer must return non-nil fail-closed revealer")
	assert.False(t, uninitRev.Reveals("agent-1"))

	// Store() reads Server.store without snapshotting; verify distinct stores
	// without reassigning srv.store (check-hub-store-reassign).
	targetAgent := &store.Agent{ID: "agent-1", ProjectID: "proj-1", Name: "worker"}
	st1 := &hubstorefakes.HookStore{
		OnGetAgent: func(_ context.Context, id string) (*store.Agent, error) {
			if id == targetAgent.ID {
				return targetAgent, nil
			}
			return nil, store.ErrNotFound
		},
		OnGetUser: func(_ context.Context, id string) (*store.User, error) {
			if id == DevUserID {
				return &store.User{
					ID:     DevUserID,
					Email:  "dev@localhost",
					Role:   store.UserRoleAdmin,
					Status: store.UserStatusActive,
				}, nil
			}
			return nil, store.ErrNotFound
		},
		OnGetProject: func(_ context.Context, id string) (*store.Project, error) {
			if id == "proj-1" {
				return &store.Project{ID: "proj-1", Name: "proj-1"}, nil
			}
			return nil, store.ErrNotFound
		},
		OnGetEffectiveGroups: func(_ context.Context, _ string) ([]string, error) {
			return nil, nil
		},
		OnListRoleBindingsForPrincipals: func(_ context.Context, _ []store.PrincipalRef, _, _ []string) ([]*store.RoleBinding, error) {
			return []*store.RoleBinding{
				{
					ID:               "rb-dev-trig",
					RoleDefinitionID: "rd-dev-trig",
					PrincipalType:    store.RoleBindingPrincipalUser,
					PrincipalID:      DevUserID,
					ScopeType:        store.RoleScopeSystem,
				},
			}, nil
		},
		OnGetRoleDefinitionsByIDs: func(_ context.Context, _ []string) (map[string]*store.RoleDefinition, error) {
			return map[string]*store.RoleDefinition{
				"rd-dev-trig": {
					ID:          "rd-dev-trig",
					Name:        store.SystemRoleHubAdmin,
					ScopeType:   store.RoleScopeSystem,
					Permissions: []string{"trigger.read", "webhook_endpoint.read", "agent.attach"},
					System:      true,
				},
			}, nil
		},
		OnListAccessConstraints: func(_ context.Context, _, _ int) ([]*store.AccessConstraint, error) {
			return nil, nil
		},
	}
	st2 := &hubstorefakes.HookStore{}
	assert.Same(t, st1, triggerDeps{s: &Server{store: st1}}.Store())
	assert.Same(t, st2, triggerDeps{s: &Server{store: st2}}.Store())

	// Live read-after-set: mutate Server.authzService after constructing
	// triggerDeps and verify Authz() observes the live field without typed nil.
	srv := &Server{store: st1}
	deps := triggerDeps{s: srv}
	assert.True(t, deps.Authz() == nil, "unset srv.authzService must return untyped nil")
	authzSvc := NewAuthzService(st1, nil)
	srv.authzService = authzSvc
	assert.Same(t, authzSvc, deps.Authz(), "live srv.authzService set after construction must be observed by Authz()")
	srv.authzService = nil
	assert.True(t, deps.Authz() == nil, "clearing srv.authzService must immediately return untyped nil")

	// Live read-after-set for Storage(): mutate Server.storage after constructing triggerDeps.
	assert.True(t, deps.Storage() == nil, "unset srv.storage must return untyped nil")
	localStor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	require.NoError(t, err)
	srv.mu.Lock()
	srv.storage = localStor
	srv.mu.Unlock()
	assert.Same(t, localStor, deps.Storage(), "live srv.storage set after construction must be observed by Storage()")
	srv.mu.Lock()
	srv.storage = nil
	srv.mu.Unlock()
	assert.True(t, deps.Storage() == nil, "clearing srv.storage must immediately return untyped nil")

	// Live read-after-set for ExperimentEnabled(): swap experiment registry after construction.
	regOff, err := experiments.NewRegistry([]experiments.Experiment{
		{
			Name:        experiments.Triggers,
			Title:       "Triggers",
			Description: "Test triggers experiment",
			Issue:       "ptone/scion#11470",
			Owner:       "@test",
			ReviewBy:    "2027-01-01",
			Stage:       experiments.StageAlpha,
			Layers:      []experiments.Layer{experiments.LayerServer},
			Default:     false,
		},
	}, nil)
	require.NoError(t, err)
	regOn, err := experiments.NewRegistry([]experiments.Experiment{
		{
			Name:        experiments.Triggers,
			Title:       "Triggers",
			Description: "Test triggers experiment",
			Issue:       "ptone/scion#11470",
			Owner:       "@test",
			ReviewBy:    "2027-01-01",
			Stage:       experiments.StageAlpha,
			Layers:      []experiments.Layer{experiments.LayerServer},
			Default:     true,
		},
	}, nil)
	require.NoError(t, err)
	srv.setExperimentRegistry(regOff)
	assert.False(t, deps.ExperimentEnabled(experiments.Triggers), "ExperimentEnabled must reflect disabled registry")
	srv.setExperimentRegistry(regOn)
	assert.True(t, deps.ExperimentEnabled(experiments.Triggers), "ExperimentEnabled must observe live registry change")
	srv.setExperimentRegistry(nil)

	// Live read-after-set for TriggerRules(), RuleEngine(), RuleProposalsEnabled(),
	// AgentHoldsDirectRuleAuthoring(), ReattributeInitiator(), and AgentAuthoringFlip().
	assert.Nil(t, deps.RuleEngine())
	assert.Nil(t, deps.TriggerRules())
	liveRuleEng := ruleengine.NewEngine()
	liveTrRules := &triggerrule.Rules{}
	srv.rules = liveRuleEng
	srv.triggerRules = liveTrRules
	assert.Same(t, liveRuleEng, deps.RuleEngine(), "live srv.rules set after construction must be observed by RuleEngine()")
	assert.Same(t, liveTrRules, deps.TriggerRules(), "live srv.triggerRules set after construction must be observed by TriggerRules()")
	srv.rules = nil
	srv.triggerRules = nil
	assert.Nil(t, deps.RuleEngine(), "clearing srv.rules must immediately return nil")
	assert.Nil(t, deps.TriggerRules(), "clearing srv.triggerRules must immediately return nil")

	rpRegOff, err := experiments.NewRegistry([]experiments.Experiment{
		{
			Name:        experiments.RuleProposals,
			Title:       "Rule Proposals",
			Description: "Test rule proposals experiment",
			Issue:       "ptone/scion#11473",
			Owner:       "@test",
			ReviewBy:    "2027-01-01",
			Stage:       experiments.StageAlpha,
			Layers:      []experiments.Layer{experiments.LayerServer},
			Default:     false,
		},
	}, nil)
	require.NoError(t, err)
	rpRegOn, err := experiments.NewRegistry([]experiments.Experiment{
		{
			Name:        experiments.RuleProposals,
			Title:       "Rule Proposals",
			Description: "Test rule proposals experiment",
			Issue:       "ptone/scion#11473",
			Owner:       "@test",
			ReviewBy:    "2027-01-01",
			Stage:       experiments.StageAlpha,
			Layers:      []experiments.Layer{experiments.LayerServer},
			Default:     true,
		},
	}, nil)
	require.NoError(t, err)
	srv.setExperimentRegistry(rpRegOff)
	assert.False(t, deps.RuleProposalsEnabled(), "RuleProposalsEnabled must reflect disabled registry")
	assert.False(t, deps.AgentHoldsDirectRuleAuthoring(ctx, "proj-1", "trigger.create"), "AgentHoldsDirectRuleAuthoring must return false when flag off")
	wFlipContinue := httptest.NewRecorder()
	reqFlipContinue := httptest.NewRequest(http.MethodPost, "/api/v1/projects/proj-1/triggers", nil)
	assert.Equal(t, AgentAuthoringFlipContinue, deps.AgentAuthoringFlip(wFlipContinue, reqFlipContinue, AgentAuthoringFlipRequest{
		ProjectID: "proj-1",
		Verb:      store.RuleProposalVerbCreate,
	}), "AgentAuthoringFlip must continue when rule_proposals is off")
	srv.setExperimentRegistry(rpRegOn)
	assert.True(t, deps.RuleProposalsEnabled(), "RuleProposalsEnabled must observe live registry change")
	agentIdent := &storedAgentIdentity{agent: targetAgent}
	agentReq := httptest.NewRequest(http.MethodPost, "/api/v1/projects/proj-1/triggers", nil).WithContext(contextWithIdentity(ctx, agentIdent))
	wFlipHandled := httptest.NewRecorder()
	assert.Equal(t, AgentAuthoringFlipHandled, deps.AgentAuthoringFlip(wFlipHandled, agentReq, AgentAuthoringFlipRequest{
		ProjectID:         "proj-1",
		Verb:              store.RuleProposalVerbCreate,
		RefuseIfNotDirect: true,
		RefuseMessage:     "must propose",
	}), "AgentAuthoringFlip must return Handled when agent caller is refused under live rule_proposals")
	assert.Equal(t, http.StatusBadRequest, wFlipHandled.Code)
	srv.setExperimentRegistry(nil)

	prevAttr := store.InitiatorAttribution{AuthorizationRevision: 2, InitiatorPrincipalID: "old-user"}
	devCtxForReattrib := contextWithIdentity(ctx, &DevUser{id: DevUserID})
	gotReattrib := deps.ReattributeInitiator(devCtxForReattrib, prevAttr)
	assert.Equal(t, 3, gotReattrib.AuthorizationRevision)
	assert.Equal(t, DevUserID, gotReattrib.InitiatorPrincipalID)

	// Live read-after-set for authz/access forwarders and NewTriggerRevealer.
	devCtx := contextWithIdentity(ctx, &DevUser{id: DevUserID})
	assert.False(t, deps.TriggerAccessDecision(devCtx, "proj-1", ActionRead, &store.Trigger{ID: "tr-1"}),
		"nil authzService must fail closed for user TriggerAccessDecision")
	assert.False(t, deps.TriggerEventAccessDecision(devCtx, "proj-1", ActionRead, &store.TriggerEvent{ID: "ev-1", ProjectID: "proj-1"}),
		"nil authzService must fail closed for user TriggerEventAccessDecision")
	assert.False(t, deps.WebhookEndpointAccessDecision(devCtx, "proj-1", ActionRead, &store.WebhookEndpoint{ID: "ep-1", ProjectID: "proj-1"}),
		"nil authzService must fail closed for user WebhookEndpointAccessDecision")
	srv.authzService = authzSvc
	assert.True(t, deps.TriggerAccessDecision(devCtx, "proj-1", ActionRead, &store.Trigger{ID: "tr-1"}),
		"live authzService set after construction must be observed by TriggerAccessDecision")
	assert.True(t, deps.TriggerEventAccessDecision(devCtx, "proj-1", ActionRead, &store.TriggerEvent{ID: "ev-1", ProjectID: "proj-1"}),
		"live authzService set after construction must be observed by TriggerEventAccessDecision")
	assert.True(t, deps.WebhookEndpointAccessDecision(devCtx, "proj-1", ActionRead, &store.WebhookEndpoint{ID: "ep-1", ProjectID: "proj-1"}),
		"live authzService set after construction must be observed by WebhookEndpointAccessDecision")
	rev := deps.NewTriggerRevealer(devCtx)
	require.NotNil(t, rev)
	_, isExecRev := rev.(*execRevealer)
	assert.True(t, isExecRev, "live Server with store must return *execRevealer from NewTriggerRevealer")
	assert.True(t, rev.Reveals(targetAgent.ID), "live authzService set after construction must be observed by NewTriggerRevealer")
	srv.authzService = nil
	assert.False(t, deps.NewTriggerRevealer(devCtx).Reveals(targetAgent.ID), "clearing authzService must immediately fail closed for NewTriggerRevealer")

	// RefuseVisitor allows non-visitors without writing and refuses *VisitorIdentity.
	wDev := httptest.NewRecorder()
	devIdent := &DevUser{id: DevUserID}
	assert.False(t, deps.RefuseVisitor(wDev, devIdent))
	assert.Empty(t, wDev.Body.Bytes())

	wVis := httptest.NewRecorder()
	visIdent := &VisitorIdentity{issuerURL: "https://issuer.example", subject: "sub-1"}
	assert.True(t, deps.RefuseVisitor(wVis, visIdent))
	assert.Equal(t, http.StatusForbidden, wVis.Code)
	assert.Contains(t, wVis.Body.String(), visitorRouteRefusalMessage)

	// Live read-after-set for SourceKindPolicyEnabled, RegisteredTriggerSourcePresetKinds,
	// LookupTriggerPresetCatalog, and CompileTriggerPreset.
	assert.True(t, deps.SourceKindPolicyEnabled(ctx, alwaysEnabledPolicy))
	disabledPolicy := trigger.SourceKindPolicy{
		Enabled: func(context.Context) bool { return false },
	}
	assert.False(t, deps.SourceKindPolicyEnabled(ctx, disabledPolicy))

	const testKind = "test_deps_live_kind"
	assert.True(t, deps.LookupTriggerPresetCatalog(testKind) == nil)
	assert.NotContains(t, deps.RegisteredTriggerSourcePresetKinds(), testKind)

	wantCatalog := testTriggerPresetCatalog{
		presets: []source.Preset{{ID: testKind + ".sample", Title: "Sample"}},
	}
	var gotResolveSrv *Server
	var resolveMode string
	RegisterTestTriggerSourceHub(t, testKind, TriggerSourceHubRegistration{
		Presets: &TriggerSourcePresetProvider{
			Catalog: wantCatalog,
			ResolveFields: func(_ context.Context, s *Server, _ string, _ string, fields map[string]any) (map[string]any, *TriggerPresetCompileError, error) {
				gotResolveSrv = s
				switch resolveMode {
				case "resolve_err":
					return nil, nil, errors.New("boom")
				case "compile_err":
					return nil, &TriggerPresetCompileError{
						Message: "bad field",
						Fields:  []TriggerPresetFieldError{{Field: "f1", Code: "invalid", Message: "nope"}},
					}, nil
				default:
					return map[string]any{"resolved": true, "orig": fields["orig"]}, nil, nil
				}
			},
			Compile: func(presetID string, fields map[string]any) (any, *TriggerPresetCompileError) {
				if presetID == testKind+".bad" {
					return nil, &TriggerPresetCompileError{
						Message: "compile failed",
						Fields:  []TriggerPresetFieldError{{Field: "preset", Code: "bad", Message: "bad preset"}},
					}
				}
				return map[string]any{"preset": presetID, "fields": fields}, nil
			},
		},
	})

	assert.Contains(t, deps.RegisteredTriggerSourcePresetKinds(), testKind)
	gotCatalog := deps.LookupTriggerPresetCatalog(testKind)
	require.NotNil(t, gotCatalog)
	assert.Equal(t, wantCatalog.presets, gotCatalog.List())

	compiled, cErr, found, resolveErr := deps.CompileTriggerPreset(ctx, testKind, "proj-1", testKind+".sample", map[string]any{"orig": "v"})
	assert.Same(t, srv, gotResolveSrv, "CompileTriggerPreset must pass live *Server to ResolveFields")
	assert.True(t, found)
	assert.NoError(t, resolveErr)
	assert.Nil(t, cErr)
	assert.Equal(t, map[string]any{
		"preset": testKind + ".sample",
		"fields": map[string]any{"resolved": true, "orig": "v"},
	}, compiled)

	resolveMode = "compile_err"
	compiled, cErr, found, resolveErr = deps.CompileTriggerPreset(ctx, testKind, "proj-1", testKind+".sample", nil)
	assert.True(t, found)
	assert.NoError(t, resolveErr)
	assert.Nil(t, compiled)
	require.NotNil(t, cErr)
	assert.Equal(t, "bad field", cErr.Message)
	assert.Equal(t, []TriggerPresetFieldErrorView{{Field: "f1", Code: "invalid", Message: "nope"}}, cErr.Fields)

	resolveMode = "resolve_err"
	compiled, cErr, found, resolveErr = deps.CompileTriggerPreset(ctx, testKind, "proj-1", testKind+".sample", nil)
	assert.True(t, found)
	assert.Error(t, resolveErr)
	assert.Nil(t, compiled)
	assert.Nil(t, cErr)

	resolveMode = ""
	compiled, cErr, found, resolveErr = deps.CompileTriggerPreset(ctx, testKind, "", testKind+".bad", nil)
	assert.True(t, found)
	assert.NoError(t, resolveErr)
	assert.Nil(t, compiled)
	require.NotNil(t, cErr)
	assert.Equal(t, "compile failed", cErr.Message)
	assert.Equal(t, []TriggerPresetFieldErrorView{{Field: "preset", Code: "bad", Message: "bad preset"}}, cErr.Fields)

	// F4: zero allocations on triggerDeps zero-alloc forwarders and (*Server).triggerSvc().
	srv.authzService = authzSvc
	wDiscard := httptest.NewRecorder()
	reqNoIdent := httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-1/trigger-events", nil)
	sampleTrigger := &store.Trigger{ID: "tr-1", ProjectID: "proj-1"}
	sampleEvent := &store.TriggerEvent{ID: "ev-1", ProjectID: "proj-1"}
	sampleEndpoint := &store.WebhookEndpoint{ID: "ep-1", ProjectID: "proj-1"}
	var (
		gotStore      store.Store
		gotAuthz      triggerAuthz
		gotNilAuthz   triggerAuthz
		gotStorage    storage.Storage
		gotCallers    hubdeps.Callers
		gotListOpts   store.ListOptions
		gotSvc        triggerService
		gotBool       bool
		gotNilRev     TriggerRevealer
		gotCatalogOut source.Presets
		gotNilKinds   []string
		gotCompiled   any
		gotCErr       *TriggerPresetCompileErrorView
		gotFound      bool
		gotResolveErr error
		gotTrRules    *triggerrule.Rules
		gotRuleEng    *ruleengine.Engine
		gotReattr     store.InitiatorAttribution
		gotFlipOut    AgentAuthoringFlipOutcome
	)
	validQuery := url.Values{"limit": {"10"}}
	samplePrevAttr := store.InitiatorAttribution{AuthorizationRevision: 1}
	sampleFlipReq := AgentAuthoringFlipRequest{ProjectID: "proj-1", Verb: store.RuleProposalVerbCreate}
	allocs := testing.AllocsPerRun(100, func() {
		gotStore = deps.Store()
		gotStore = nilDeps.Store()
		gotAuthz = deps.Authz()
		gotNilAuthz = nilDeps.Authz()
		gotNilAuthz = uninitDeps.Authz()
		gotStorage = deps.Storage()
		gotStorage = nilDeps.Storage()
		gotStorage = uninitDeps.Storage()
		gotCallers = deps.Callers()
		gotCallers = nilDeps.Callers()
		gotListOpts = deps.ListOptionsFromQuery(validQuery)
		gotListOpts = nilDeps.ListOptionsFromQuery(validQuery)
		gotBool = nilDeps.ExperimentEnabled(experiments.Triggers)
		gotBool = deps.RefuseVisitor(wDiscard, nil)
		gotBool = deps.RefuseVisitor(wDiscard, devIdent)
		gotBool = nilDeps.RefuseVisitor(nil, devIdent)
		gotBool = nilDeps.SourceKindPolicyEnabled(ctx, alwaysEnabledPolicy)
		gotBool = deps.SourceKindPolicyEnabled(ctx, alwaysEnabledPolicy)
		gotNilKinds = nilDeps.RegisteredTriggerSourcePresetKinds()
		gotCatalogOut = deps.LookupTriggerPresetCatalog("nonexistent_kind")
		gotCatalogOut = deps.LookupTriggerPresetCatalog(testKind)
		gotCatalogOut = nilDeps.LookupTriggerPresetCatalog(testKind)
		gotCompiled, gotCErr, gotFound, gotResolveErr = nilDeps.CompileTriggerPreset(ctx, testKind, "", testKind+".sample", nil)
		gotCompiled, gotCErr, gotFound, gotResolveErr = deps.CompileTriggerPreset(ctx, "nonexistent_kind", "", "nonexistent_kind.sample", nil)
		gotBool = nilDeps.AuthorizeTriggerAccess(wDiscard, reqNoIdent, "proj-1", ActionList)
		gotBool = nilDeps.TriggerAccessDecision(ctx, "proj-1", ActionRead, sampleTrigger)
		gotBool = deps.TriggerAccessDecision(ctx, "proj-1", ActionRead, sampleTrigger)
		gotBool = nilDeps.AuthorizeTriggerEventAccess(wDiscard, reqNoIdent, "proj-1", ActionList)
		gotBool = nilDeps.AuthorizeTriggerEventRow(wDiscard, reqNoIdent, "proj-1", ActionRead, sampleEvent)
		gotBool = nilDeps.TriggerEventAccessDecision(ctx, "proj-1", ActionRead, sampleEvent)
		gotBool = deps.TriggerEventAccessDecision(ctx, "proj-1", ActionRead, sampleEvent)
		gotBool = nilDeps.WebhookEndpointAccessDecision(ctx, "proj-1", ActionRead, sampleEndpoint)
		gotBool = deps.WebhookEndpointAccessDecision(ctx, "proj-1", ActionRead, sampleEndpoint)
		gotNilRev = nilDeps.NewTriggerRevealer(ctx)
		gotNilRev = uninitDeps.NewTriggerRevealer(ctx)
		gotTrRules = deps.TriggerRules()
		gotTrRules = nilDeps.TriggerRules()
		gotRuleEng = deps.RuleEngine()
		gotRuleEng = nilDeps.RuleEngine()
		gotBool = nilDeps.RuleProposalsEnabled()
		gotBool = nilDeps.AgentHoldsDirectRuleAuthoring(ctx, "proj-1", "trigger.create")
		gotReattr = nilDeps.ReattributeInitiator(ctx, samplePrevAttr)
		gotFlipOut = nilDeps.AgentAuthoringFlip(nil, nil, sampleFlipReq)
		gotSvc = srv.triggerSvc()
	})
	srv.authzService = nil
	assert.Equal(t, float64(0), allocs, "triggerDeps zero-alloc forwarders and triggerSvc() must be zero-alloc")
	_ = gotTrRules
	_ = gotRuleEng
	_ = gotReattr
	_ = gotFlipOut
	_ = gotStore
	_ = gotAuthz
	_ = gotNilAuthz
	_ = gotStorage
	_ = gotCallers
	_ = gotListOpts
	_ = gotSvc
	_ = gotBool
	_ = gotNilRev
	_ = gotCatalogOut
	_ = gotNilKinds
	_ = gotCompiled
	_ = gotCErr
	_ = gotFound
	_ = gotResolveErr

	// F4 exemption: NewTriggerRevealer allocates a per-request revealer identically
	// to Server.newExecRevealer — assert forwarder adds 0 allocs.
	var directRev *execRevealer
	var depsRev TriggerRevealer
	directRevAllocs := testing.AllocsPerRun(100, func() {
		directRev = srv.newExecRevealer(ctx)
	})
	depsRevAllocs := testing.AllocsPerRun(100, func() {
		depsRev = deps.NewTriggerRevealer(ctx)
	})
	assert.Equal(t, directRevAllocs, depsRevAllocs,
		"triggerDeps.NewTriggerRevealer must not allocate more than Server.newExecRevealer")
	_ = directRev
	_ = depsRev

	// ExperimentEnabled adds 0 allocs beyond Server.experimentEnabled.
	var directExp, depsExp bool
	directExpAllocs := testing.AllocsPerRun(100, func() {
		directExp = srv.experimentEnabled(experiments.Triggers)
	})
	depsExpAllocs := testing.AllocsPerRun(100, func() {
		depsExp = deps.ExperimentEnabled(experiments.Triggers)
	})
	assert.Equal(t, directExpAllocs, depsExpAllocs,
		"triggerDeps.ExperimentEnabled must not allocate more than Server.experimentEnabled")
	_ = directExp
	_ = depsExp

	// RegisteredTriggerSourcePresetKinds allocates the returned slice identically
	// to direct registeredTriggerSourcePresetKinds() — assert forwarder adds 0 allocs.
	var directKinds, depsKinds []string
	directKindsAllocs := testing.AllocsPerRun(100, func() {
		directKinds = registeredTriggerSourcePresetKinds()
	})
	depsKindsAllocs := testing.AllocsPerRun(100, func() {
		depsKinds = deps.RegisteredTriggerSourcePresetKinds()
	})
	assert.Equal(t, directKindsAllocs, depsKindsAllocs,
		"triggerDeps.RegisteredTriggerSourcePresetKinds must not allocate more than registeredTriggerSourcePresetKinds")
	_ = directKinds
	_ = depsKinds

	// P2e: Logger() and ScheduledInitiator() live adapter, nil fail-closed, and F4 zero-alloc.
	assert.Same(t, slog.Default(), nilDeps.Logger(), "nil *Server Logger() must fall back to slog.Default()")
	assert.Same(t, slog.Default(), uninitDeps.Logger(), "unset Server.agentLifecycleLog Logger() must fall back to slog.Default()")
	customLog := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv.agentLifecycleLog = customLog
	assert.Same(t, customLog, deps.Logger(), "live srv.agentLifecycleLog set after construction must be observed by Logger()")
	srv.agentLifecycleLog = nil
	assert.Same(t, slog.Default(), deps.Logger(), "clearing srv.agentLifecycleLog must immediately fall back to slog.Default()")

	attributed := store.InitiatorAttribution{
		AttributionVersion:      1,
		InitiatorPrincipalKind:  store.DelegationPrincipalUser,
		InitiatorPrincipalID:    "user-42",
		InitiatorCredentialKind: store.InitiatorCredentialKindSession,
		InitiatorCredentialID:   "sess-1",
	}
	nilInit := nilDeps.ScheduledInitiator(attributed)
	assert.True(t, nilInit.LegacyUnknown, "nil *Server ScheduledInitiator must fail closed to LegacyUnknown")
	assert.Equal(t, store.InitiatorCredentialKindLegacyUnknown, nilInit.CredentialKind)
	assert.Empty(t, nilInit.PrincipalID)

	gotInit := deps.ScheduledInitiator(attributed)
	assert.False(t, gotInit.LegacyUnknown)
	assert.Equal(t, store.DelegationPrincipalUser, gotInit.PrincipalKind)
	assert.Equal(t, "user-42", gotInit.PrincipalID)
	assert.Equal(t, store.InitiatorCredentialKindSession, gotInit.CredentialKind)

	legacyInit := deps.ScheduledInitiator(store.InitiatorAttribution{})
	assert.True(t, legacyInit.LegacyUnknown)
	assert.Equal(t, store.InitiatorCredentialKindLegacyUnknown, legacyInit.CredentialKind)

	var (
		gotLogger    *slog.Logger
		gotInitiator firepayload.ScheduledInitiator
		nilSrv       *Server
	)
	srv.agentLifecycleLog = customLog
	p2eAllocs := testing.AllocsPerRun(100, func() {
		gotLogger = deps.Logger()
		gotLogger = nilDeps.Logger()
		gotLogger = uninitDeps.Logger()
		gotInitiator = deps.ScheduledInitiator(attributed)
		gotInitiator = nilDeps.ScheduledInitiator(attributed)
		nilSrv.pauseTriggersAuthoredByAgent(ctx, nil)
		nilSrv.pauseTriggersAuthoredByUser(ctx, "")
		nilSrv.pauseTriggersTargetingAgent(ctx, nil)
		srv.pauseTriggersAuthoredByAgent(ctx, nil)
		srv.pauseTriggersAuthoredByUser(ctx, "")
		srv.pauseTriggersTargetingAgent(ctx, nil)
	})
	srv.agentLifecycleLog = nil
	assert.Equal(t, float64(0), p2eAllocs, "P2e triggerDeps getters and early-return pause forwarders must be zero-alloc")
	_ = gotLogger
	_ = gotInitiator

	// P2e forwarder F4 check: (*Server).pauseTriggerWithReason adds 0 allocs over triggerService.pauseTriggerWithReason.
	noopTriggerStore := &hubstorefakes.HookStore{
		OnUpdateTrigger: func(context.Context, *store.Trigger, store.TriggerFieldMask, int64, *store.InitiatorAttribution) error {
			return nil
		},
	}
	pauseSample := store.Trigger{ID: "tr-pause-alloc", ProjectID: "proj-1", Status: store.TriggerStatusActive, Revision: 1}
	svc := srv.triggerSvc()
	directPauseAllocs := testing.AllocsPerRun(100, func() {
		_ = svc.PauseTriggerWithReason(ctx, noopTriggerStore, pauseSample, store.TriggerStatusReasonSourceDeleted)
	})
	fwdPauseAllocs := testing.AllocsPerRun(100, func() {
		_ = srv.pauseTriggerWithReason(ctx, noopTriggerStore, pauseSample, store.TriggerStatusReasonSourceDeleted)
	})
	assert.Equal(t, directPauseAllocs, fwdPauseAllocs,
		"(*Server).pauseTriggerWithReason forwarder must not allocate more than triggerService.pauseTriggerWithReason")

	// P2c live forwarders add 0 allocs beyond the underlying *Server methods.
	var directRP, depsRP bool
	directRPAllocs := testing.AllocsPerRun(100, func() {
		directRP = srv.ruleProposalsEnabled()
	})
	depsRPAllocs := testing.AllocsPerRun(100, func() {
		depsRP = deps.RuleProposalsEnabled()
	})
	assert.Equal(t, directRPAllocs, depsRPAllocs,
		"triggerDeps.RuleProposalsEnabled must not allocate more than Server.ruleProposalsEnabled")
	_ = directRP
	_ = depsRP

	var directDirectAuth, depsDirectAuth bool
	directAuthAllocs := testing.AllocsPerRun(100, func() {
		directDirectAuth = srv.agentHoldsDirectRuleAuthoring(ctx, "proj-1", "trigger.create")
	})
	depsAuthAllocs := testing.AllocsPerRun(100, func() {
		depsDirectAuth = deps.AgentHoldsDirectRuleAuthoring(ctx, "proj-1", "trigger.create")
	})
	assert.Equal(t, directAuthAllocs, depsAuthAllocs,
		"triggerDeps.AgentHoldsDirectRuleAuthoring must not allocate more than Server.agentHoldsDirectRuleAuthoring")
	_ = directDirectAuth
	_ = depsDirectAuth

	var directFlipOut agentAuthoringFlipOutcome
	var depsFlipOut AgentAuthoringFlipOutcome
	directFlipAllocs := testing.AllocsPerRun(100, func() {
		directFlipOut = srv.agentAuthoringFlip(wDiscard, reqNoIdent, "proj-1", agentAuthoringFlipRequest{Verb: store.RuleProposalVerbCreate})
	})
	depsFlipAllocs := testing.AllocsPerRun(100, func() {
		depsFlipOut = deps.AgentAuthoringFlip(wDiscard, reqNoIdent, sampleFlipReq)
	})
	assert.Equal(t, directFlipAllocs, depsFlipAllocs,
		"triggerDeps.AgentAuthoringFlip must not allocate more than Server.agentAuthoringFlip")
	_ = directFlipOut
	_ = depsFlipOut

	var directReattr, depsReattr store.InitiatorAttribution
	directReattrAllocs := testing.AllocsPerRun(100, func() {
		directReattr = reattributeInitiator(devCtx, samplePrevAttr)
	})
	depsReattrAllocs := testing.AllocsPerRun(100, func() {
		depsReattr = deps.ReattributeInitiator(devCtx, samplePrevAttr)
	})
	assert.Equal(t, directReattrAllocs, depsReattrAllocs,
		"triggerDeps.ReattributeInitiator must not allocate more than reattributeInitiator")
	_ = directReattr
	_ = depsReattr

	var directCompileErr, fwdCompileErr error
	directCompileAllocs := testing.AllocsPerRun(100, func() {
		directCompileErr = srv.triggerSvc().CompileTriggerMatchRule(ctx, ruleengine.DialectCEL, "true")
	})
	fwdCompileAllocs := testing.AllocsPerRun(100, func() {
		fwdCompileErr = srv.compileTriggerMatchRule(ctx, ruleengine.DialectCEL, "true")
	})
	assert.Equal(t, directCompileAllocs, fwdCompileAllocs,
		"Server.compileTriggerMatchRule forwarder must not allocate")
	_, _ = directCompileErr, fwdCompileErr
}

type noopSimulateAuditSink struct{}

func (noopSimulateAuditSink) RecordSimulate(context.Context, trigger.SimulateAuditRecord) {}

func TestTriggerDeps_P2b_LiveAdapterAndZeroAllocs(t *testing.T) {
	ctx := context.Background()
	devCtx := contextWithIdentity(ctx, &DevUser{id: DevUserID})
	proj := &store.Project{ID: "proj-1", Name: "proj-1", GitRemote: "https://github.com/acme/repo.git"}
	sampleTrigger := &store.Trigger{ID: "tr-1", ProjectID: "proj-1"}
	sampleEvent := &store.TriggerEvent{ID: "ev-1", ProjectID: "proj-1", SourceKind: store.TriggerSourceKindWebhook}
	sampleFireEvent := &hubfire.FireEvent{ID: "ev-1", SourceKind: store.TriggerSourceKindWebhook}
	sampleFireReq := hubfire.FireRequest{
		ProjectID:  "proj-1",
		ActionType: store.TriggerActionMessage,
		Event:      sampleFireEvent,
	}

	// Nil *Server must fail closed without panicking and return untyped nil for interface getters.
	nilDeps := triggerDeps{s: nil}
	wNil := httptest.NewRecorder()
	reqNil := httptest.NewRequest(http.MethodPost, "/api/v1/projects/proj-1/triggers/simulate", nil)

	assert.False(t, nilDeps.AuthorizeTriggerRow(wNil, reqNil, "proj-1", ActionRead, sampleTrigger))
	assert.False(t, nilDeps.Authorize(wNil, reqNil, projectResource(proj), ActionRead))
	assert.Empty(t, wNil.Body.Bytes(), "nil *Server authz forwarders must not write to ResponseWriter")

	assert.Nil(t, nilDeps.BuildDispatchTemplateVars(sampleFireReq, "proj-1", "src", "hmac"))
	assert.Equal(t, triggertemplate.FrameContext{}, nilDeps.BuildDispatchFrameContext("webhook", "src", "hmac", "ev-1", true))
	assert.Nil(t, nilDeps.BuildGitHubCommentTemplateVars(sampleFireEvent, proj))
	assert.Equal(t, firepayload.DispatchAgentGitHubTokenUserPreferred, nilDeps.ResolveEffectiveDispatchGitHubToken("", store.TriggerSourceKindGitHub))
	assert.Equal(t, "custom", nilDeps.ResolveEffectiveDispatchGitHubToken("custom", store.TriggerSourceKindGitHub))
	effRole, storedRole, roleSrc := nilDeps.ResolveEffectiveDispatchRole(proj, DispatchAgentEventPayload{NoAuth: true, AgentRole: "full"}, "")
	assert.Equal(t, string(agentrole.AgentRoleNone), effRole)
	assert.Equal(t, string(agentrole.AgentRoleNone), storedRole)
	assert.Equal(t, firepayload.AgentRoleSourceExplicit, roleSrc)
	effRole, storedRole, roleSrc = nilDeps.ResolveEffectiveDispatchRole(proj, DispatchAgentEventPayload{AgentRole: "baseline"}, "")
	assert.Empty(t, effRole)
	assert.Equal(t, "baseline", storedRole)
	assert.Empty(t, roleSrc)
	assert.False(t, nilDeps.HasProjectGitHubMintInstallation(proj))

	assert.Nil(t, nilDeps.TriggerRules())
	nilDeps.SetTriggerSimulateAuditSink(noopSimulateAuditSink{})
	assert.NotNil(t, nilDeps.TriggerSimulateAudit())
	nilDeps.SetTriggerSimulateRateWindow(time.Second)
	assert.False(t, nilDeps.AllowTriggerSimulate("proj-1", "user-1"), "nil *Server AllowTriggerSimulate must fail closed")
	evNilSynth, simErrNilSynth, supNilSynth, infraErrNilSynth := nilDeps.SynthesizeTriggerSourceEvent(ctx, nil, "proj-1", "jira", "", source.Sample{})
	assert.Nil(t, evNilSynth)
	assert.Nil(t, simErrNilSynth)
	assert.False(t, supNilSynth, "nil *Server SynthesizeTriggerSourceEvent must fail closed")
	assert.NoError(t, infraErrNilSynth)
	assert.True(t, nilDeps.TriggerPreFireRefuser() == nil, "nil *Server TriggerPreFireRefuser must be untyped nil")
	okSrc, errSrc := nilDeps.AuthorizeEventSource(ctx, sampleEvent)
	assert.False(t, okSrc)
	assert.Error(t, errSrc)
	assert.False(t, nilDeps.NeedsTriggerEventEnrichment(sampleFireEvent))
	_, _, errEnrich := nilDeps.EnrichTriggerEvent(ctx, sampleFireEvent)
	assert.Error(t, errEnrich)
	_, errRecAuth := nilDeps.CheckTriggerRecordedAuthority(ctx, sampleTrigger)
	assert.Error(t, errRecAuth)
	prevNil := nilDeps.PreviewFireAction(ctx, sampleFireReq)
	assert.Equal(t, "failed", prevNil.Validate)
	cntNil, errCntNil := nilDeps.CountLiveAgentsMatching(ctx, store.AgentFilter{ProjectID: "proj-1"})
	assert.Zero(t, cntNil)
	assert.Error(t, errCntNil)

	assert.False(t, nilDeps.Now().IsZero())
	ak, aid := nilDeps.AuditActorPrincipal(devCtx)
	assert.Empty(t, ak)
	assert.Empty(t, aid)
	recNil := &store.MutationAuditRecord{}
	nilDeps.ApplyAuditActor(devCtx, recNil)
	assert.Empty(t, recNil.ActorPrincipalID)
	assert.True(t, nilDeps.Events() == nil, "nil *Server Events() must be untyped nil")
	assert.Equal(t, firepayload.GitHubTriggersProjectReadiness{}, nilDeps.GitHubTriggersProjectReadiness(ctx))
	assert.Empty(t, nilDeps.GitHubOwnerRepo(proj.GitRemote))
	assert.False(t, nilDeps.IsGitHubTriggerCandidate(1, proj, "acme/repo"))
	selNil, bypNil, stNil, okRoutingNil := nilDeps.ApplyGitHubPrimaryRouting([]store.Project{*proj}, nil, "acme/repo")
	assert.Nil(t, selNil)
	assert.Nil(t, bypNil)
	assert.Empty(t, stNil)
	assert.False(t, okRoutingNil)

	// Unset & typed-nil fields on a non-nil *Server must return untyped nil.
	srv := &Server{}
	deps := triggerDeps{s: srv}
	assert.True(t, deps.Events() == nil, "unset Server.events must return untyped nil")
	var typedNilEvents *ChannelEventPublisher
	srv.events = typedNilEvents
	assert.True(t, deps.Events() == nil, "typed-nil *ChannelEventPublisher must return untyped nil from Events()")
	var typedNilPG *PostgresEventPublisher
	srv.events = typedNilPG
	assert.True(t, deps.Events() == nil, "typed-nil *PostgresEventPublisher must return untyped nil from Events()")
	srv.events = noopEventPublisher{}
	assert.True(t, deps.Events() != nil, "live Server.events set after construction must be observed by Events()")
	srv.events = nil
	assert.True(t, deps.Events() == nil, "clearing Server.events must immediately return untyped nil")

	// Live read-after-set for simulate audit sink and rate window.
	customSink := noopSimulateAuditSink{}
	srv.SetTriggerSimulateAuditSink(customSink)
	assert.Equal(t, customSink, deps.TriggerSimulateAudit())
	srv.SetTriggerSimulateAuditSink(nil)
	assert.NotNil(t, deps.TriggerSimulateAudit())
	assert.NotEqual(t, customSink, deps.TriggerSimulateAudit())

	srv.SetTriggerSimulateRateWindow(time.Hour)
	assert.True(t, deps.AllowTriggerSimulate("proj-1", "user-1"), "first simulate call within window must be allowed")
	assert.False(t, deps.AllowTriggerSimulate("proj-1", "user-1"), "second simulate call within window must be rate-limited")
	assert.True(t, deps.AllowTriggerSimulate("proj-1", "user-2"), "different principal in same project must be allowed")
	srv.SetTriggerSimulateRateWindow(-1)
	assert.True(t, deps.AllowTriggerSimulate("proj-1", "user-1"), "negative window disables rate cap live")
	srv.SetTriggerSimulateRateWindow(0)

	// Live read-after-set for TriggerRules.
	assert.Nil(t, deps.TriggerRules())
	rules := &triggerrule.Rules{}
	srv.triggerRules = rules
	assert.Same(t, rules, deps.TriggerRules(), "live Server.triggerRules must be observed by TriggerRules()")
	srv.triggerRules = nil

	// F4: zero allocations on P2b zero-alloc forwarders and getters.
	srv.events = noopEventPublisher{}
	srv.SetTriggerSimulateAuditSink(customSink)
	srv.SetTriggerSimulateRateWindow(-1)
	var (
		gotBool    bool
		gotStr     string
		gotStr2    string
		gotStr3    string
		gotRules   *triggerrule.Rules
		gotSink    trigger.SimulateAuditSink
		gotPreFire trigger.PreFireRefuser
		gotEvents  TriggerEventPublisher
		gotTime    time.Time
		gotErr     error
		gotPrev    FireActionPreview
	)
	allocs := testing.AllocsPerRun(100, func() {
		gotBool = nilDeps.AuthorizeTriggerRow(wNil, reqNil, "proj-1", ActionRead, sampleTrigger)
		gotBool = nilDeps.Authorize(wNil, reqNil, projectResource(proj), ActionRead)
		gotStr = deps.ResolveEffectiveDispatchGitHubToken("custom", store.TriggerSourceKindGitHub)
		gotStr = nilDeps.ResolveEffectiveDispatchGitHubToken("", store.TriggerSourceKindGitHub)
		gotStr, gotStr2, gotStr3 = deps.ResolveEffectiveDispatchRole(proj, DispatchAgentEventPayload{NoAuth: true}, "")
		gotStr, gotStr2, gotStr3 = nilDeps.ResolveEffectiveDispatchRole(proj, DispatchAgentEventPayload{NoAuth: true}, "")
		gotBool = deps.HasProjectGitHubMintInstallation(proj)
		gotBool = nilDeps.HasProjectGitHubMintInstallation(proj)
		gotRules = deps.TriggerRules()
		gotRules = nilDeps.TriggerRules()
		gotSink = deps.TriggerSimulateAudit()
		gotBool = deps.AllowTriggerSimulate("proj-1", "user-1")
		gotBool = nilDeps.AllowTriggerSimulate("proj-1", "user-1")
		gotPreFire = deps.TriggerPreFireRefuser()
		gotPreFire = nilDeps.TriggerPreFireRefuser()
		gotBool = deps.NeedsTriggerEventEnrichment(sampleFireEvent)
		gotBool = nilDeps.NeedsTriggerEventEnrichment(sampleFireEvent)
		gotBool, gotErr = nilDeps.AuthorizeEventSource(ctx, sampleEvent)
		_, _, gotErr = nilDeps.EnrichTriggerEvent(ctx, sampleFireEvent)
		gotStr, gotErr = nilDeps.CheckTriggerRecordedAuthority(ctx, sampleTrigger)
		gotPrev = nilDeps.PreviewFireAction(ctx, sampleFireReq)
		_, gotErr = nilDeps.CountLiveAgentsMatching(ctx, store.AgentFilter{ProjectID: "proj-1"})
		gotTime = deps.Now()
		gotStr, gotStr2 = nilDeps.AuditActorPrincipal(devCtx)
		gotStr, gotStr2 = deps.AuditActorPrincipal(ctx)
		nilDeps.ApplyAuditActor(devCtx, recNil)
		gotEvents = deps.Events()
		gotEvents = nilDeps.Events()
		gotStr = nilDeps.GitHubOwnerRepo(proj.GitRemote)
		gotBool = deps.IsGitHubTriggerCandidate(1, proj, "acme/repo")
		gotBool = nilDeps.IsGitHubTriggerCandidate(1, proj, "acme/repo")
		_, _, _, gotBool = nilDeps.ApplyGitHubPrimaryRouting(nil, nil, "acme/repo")
	})
	assert.Equal(t, float64(0), allocs, "P2b zero-alloc triggerDeps forwarders must be zero-alloc")
	_ = gotBool
	_ = gotStr
	_ = gotStr2
	_ = gotStr3
	_ = gotRules
	_ = gotSink
	_ = gotPreFire
	_ = gotEvents
	_ = gotTime
	_ = gotErr
	_ = gotPrev
}

func TestTriggerService_NilFailClosed(t *testing.T) {
	ctx := context.Background()
	devCtx := contextWithIdentity(ctx, &DevUser{id: DevUserID})

	var zeroSvc triggerService
	nilDepsSvc := newTriggerService(nil)
	var nilSrv *Server
	uninitSrv := &Server{}

	// Zero-value and nil-deps service must fail closed with 503 on both handlers.
	for _, tc := range []struct {
		name string
		svc  triggerService
	}{
		{name: "zero_value", svc: zeroSvc},
		{name: "nil_deps", svc: nilDepsSvc},
	} {
		t.Run("list_"+tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/api/v1/trigger-presets", nil)
			tc.svc.HandleListTriggerPresets(w, r)
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		})
		t.Run("compile_"+tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/api/v1/trigger-presets/compile", strings.NewReader(`{"preset":"github.pr_opened"}`))
			tc.svc.HandleCompileTriggerPreset(w, r)
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		})
	}

	// Nil *Server must fail closed without panicking on both handlers.
	t.Run("list_nil_server", func(t *testing.T) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/api/v1/trigger-presets", nil)
		nilSrv.handleListTriggerPresets(w, r)
		assert.Equal(t, http.StatusOK, w.Code)
		var got []source.Preset
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		assert.Empty(t, got, "nil *Server must expose no presets")
	})

	t.Run("compile_nil_server_no_project", func(t *testing.T) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/trigger-presets/compile", strings.NewReader(`{"preset":"github.pr_opened"}`))
		nilSrv.handleCompileTriggerPreset(w, r)
		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Contains(t, w.Body.String(), "unknown_preset")
	})

	t.Run("compile_nil_server_with_project", func(t *testing.T) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/trigger-presets/compile", strings.NewReader(`{"preset":"github.pr_opened","project_id":"proj-1"}`)).WithContext(devCtx)
		nilSrv.handleCompileTriggerPreset(w, r)
		assert.Equal(t, http.StatusForbidden, w.Code)
	})

	t.Run("compile_uninit_server_nil_store_with_project", func(t *testing.T) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/trigger-presets/compile", strings.NewReader(`{"preset":"github.pr_opened","project_id":"proj-1"}`)).WithContext(devCtx)
		uninitSrv.handleCompileTriggerPreset(w, r)
		assert.Equal(t, http.StatusInternalServerError, w.Code)
	})

	t.Run("compile_nil_authz_with_project_fails_closed_404", func(t *testing.T) {
		st := &hubstorefakes.HookStore{
			OnGetProject: func(_ context.Context, id string) (*store.Project, error) {
				if id == "proj-1" {
					return &store.Project{ID: "proj-1", Name: "proj-1"}, nil
				}
				return nil, store.ErrNotFound
			},
		}
		srvNoAuthz := &Server{store: st}
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/trigger-presets/compile", strings.NewReader(`{"preset":"github.pr_opened","project_id":"proj-1"}`)).WithContext(devCtx)
		srvNoAuthz.handleCompileTriggerPreset(w, r)
		assert.Equal(t, http.StatusNotFound, w.Code, "nil authzService must fail closed with 404 without panicking")
	})

	// P2a handlers: zero-value and nil-deps triggerService must fail closed with 503.
	for _, tc := range []struct {
		name string
		svc  triggerService
	}{
		{name: "zero_value", svc: zeroSvc},
		{name: "nil_deps", svc: nilDepsSvc},
	} {
		t.Run("events_"+tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-1/trigger-events", nil).WithContext(devCtx)
			tc.svc.HandleTriggerEvents(w, r, "proj-1", "")
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		})
		t.Run("fires_"+tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-1/trigger-fires", nil).WithContext(devCtx)
			tc.svc.HandleTriggerFires(w, r, "proj-1", "")
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		})
		t.Run("list_events_"+tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-1/trigger-events", nil).WithContext(devCtx)
			tc.svc.ListTriggerEvents(w, r, "proj-1")
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		})
		t.Run("get_event_"+tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-1/trigger-events/ev-1", nil).WithContext(devCtx)
			tc.svc.GetTriggerEvent(w, r, "proj-1", "ev-1")
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		})
		t.Run("list_fires_"+tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-1/trigger-fires", nil).WithContext(devCtx)
			tc.svc.ListTriggerFires(w, r, "proj-1")
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		})
		t.Run("stream_overflow_"+tc.name, func(t *testing.T) {
			const (
				projUUID = "00000000-0000-0000-0000-000000000001"
				evUUID   = "00000000-0000-0000-0000-000000000002"
			)
			overflowPath, err := trigger.OverflowPayloadObjectPath(projUUID, evUUID)
			require.NoError(t, err)
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+projUUID+"/trigger-events/"+evUUID+"?payload=1", nil).WithContext(devCtx)
			tc.svc.StreamTriggerEventPayload(w, r, projUUID, &store.TriggerEvent{
				ID:         evUUID,
				ProjectID:  projUUID,
				PayloadRef: overflowPath,
			})
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		})
		t.Run("fire_responses_"+tc.name, func(t *testing.T) {
			resps := tc.svc.BuildTriggerFireResponses(devCtx, []store.TriggerFire{
				{ID: "f-1", ProjectID: "proj-1", EventID: "ev-1", ActionType: store.TriggerActionMessage},
			})
			require.Len(t, resps, 1)
			assert.Nil(t, resps[0].Facts, "nil deps must not hydrate chat facts")
		})
	}

	// Nil *Server fails closed on P2a forwarders without panicking.
	t.Run("events_nil_server", func(t *testing.T) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-1/trigger-events", nil).WithContext(devCtx)
		nilSrv.handleTriggerEvents(w, r, "proj-1", "")
		assert.Equal(t, http.StatusNotFound, w.Code, "nil *Server must fail closed with 404 route not found")
	})

	t.Run("fires_nil_server", func(t *testing.T) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-1/trigger-fires", nil).WithContext(devCtx)
		nilSrv.handleTriggerFires(w, r, "proj-1", "")
		assert.Equal(t, http.StatusNotFound, w.Code, "nil *Server must fail closed with 404 route not found")
	})

	t.Run("fire_responses_nil_server", func(t *testing.T) {
		resps := nilSrv.triggerSvc().BuildTriggerFireResponses(devCtx, []store.TriggerFire{
			{ID: "f-1", ProjectID: "proj-1", EventID: "ev-1", ActionType: store.TriggerActionExec},
		})
		require.Len(t, resps, 1)
		assert.Nil(t, resps[0].ExecSummary)
		assert.Nil(t, resps[0].Facts)
	})

	t.Run("uninit_server_nil_store_list_events_and_fires", func(t *testing.T) {
		wEv := httptest.NewRecorder()
		rEv := httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-1/trigger-events", nil).WithContext(devCtx)
		uninitSrv.triggerSvc().ListTriggerEvents(wEv, rEv, "proj-1")
		assert.Equal(t, http.StatusInternalServerError, wEv.Code)

		wGet := httptest.NewRecorder()
		uninitSrv.triggerSvc().GetTriggerEvent(wGet, rEv, "proj-1", "ev-1")
		assert.Equal(t, http.StatusInternalServerError, wGet.Code)

		wFire := httptest.NewRecorder()
		rFire := httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-1/trigger-fires", nil).WithContext(devCtx)
		uninitSrv.triggerSvc().ListTriggerFires(wFire, rFire, "proj-1")
		assert.Equal(t, http.StatusInternalServerError, wFire.Code)
	})

	t.Run("build_trigger_response_nil_revealer_fails_closed", func(t *testing.T) {
		resp := buildTriggerResponse(nil, store.Trigger{
			ID:         "tr-1",
			ProjectID:  "proj-1",
			SourceKind: store.TriggerSourceKindGitHub,
			Actions: []store.TriggerAction{
				{
					Type:    store.TriggerActionExec,
					Payload: `{"agentId":"a1","command":["sh","-c","secret"]}`,
				},
				{
					Type:    store.TriggerActionDispatchAgent,
					Payload: `{"template":"worker","noAuth":true,"agentRole":"full"}`,
				},
				{
					Type:    store.TriggerActionDispatchAgent,
					Payload: `{"template":"worker","agentRole":"baseline"}`,
				},
			},
		})
		require.Len(t, resp.Actions, 3)
		assert.True(t, resp.Actions[0].CommandRedacted, "nil revealer must redact exec argv")
		assert.Empty(t, resp.Actions[0].Command)
		assert.Equal(t, 3, resp.Actions[0].Argc)
		assert.NotEmpty(t, resp.Actions[0].CommandSHA256)
		assert.Equal(t, string(agentrole.AgentRoleNone), resp.Actions[1].EffectiveAgentRole)
		assert.Equal(t, firepayload.DispatchAgentGitHubTokenUserPreferred, resp.Actions[1].GithubToken)
		assert.Equal(t, "baseline", resp.Actions[2].EffectiveAgentRole)
		assert.Equal(t, firepayload.DispatchAgentGitHubTokenUserPreferred, resp.Actions[2].GithubToken)
	})

	// P2e: creator-pause cascades fail closed without panicking on zero-value,
	// nil-deps, nil *Server, and uninitialized *Server.
	sampleAgent := &store.Agent{ID: "agent-del-1", ProjectID: "proj-1"}
	sampleTrigger := store.Trigger{
		ID:        "tr-del-1",
		ProjectID: "proj-1",
		InitiatorAttribution: store.InitiatorAttribution{
			AttributionVersion:      1,
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    "user-del-1",
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
		},
	}
	for _, tc := range []struct {
		name string
		svc  triggerService
	}{
		{name: "zero_value", svc: zeroSvc},
		{name: "nil_deps", svc: nilDepsSvc},
		{name: "nil_server", svc: nilSrv.triggerSvc()},
		{name: "uninit_server", svc: uninitSrv.triggerSvc()},
	} {
		t.Run("creator_pause_"+tc.name, func(t *testing.T) {
			assert.NotNil(t, tc.svc.Logger(), "logger() must always return a non-nil logger")
			assert.NotPanics(t, func() {
				tc.svc.PauseTriggersAuthoredByAgent(ctx, sampleAgent)
				tc.svc.PauseTriggersAuthoredByUser(ctx, "user-del-1")
				tc.svc.PauseTriggersTargetingAgent(ctx, sampleAgent)
				tc.svc.PauseTriggersWithAuthority(ctx, "proj-1", store.ScheduleAuthorityPrincipal{Kind: store.DelegationPrincipalUser, ID: "user-del-1"}, nil)
			})
			if tc.name != "uninit_server" {
				assert.Equal(t, store.ScheduleAuthorityPrincipal{}, tc.svc.TriggerAuthorityPrincipal(sampleTrigger),
					"nil deps / nil *Server triggerAuthorityPrincipal must return zero principal")
			}
		})
	}

	// P2c trigger_rules methods: zero-value and nil-deps triggerService must fail closed.
	for _, tc := range []struct {
		name string
		svc  triggerService
	}{
		{name: "zero_value", svc: zeroSvc},
		{name: "nil_deps", svc: nilDepsSvc},
	} {
		t.Run("rules_"+tc.name, func(t *testing.T) {
			caps, err := tc.svc.TriggerDialectCapabilities(devCtx, "proj-1")
			assert.Nil(t, caps)
			assert.ErrorIs(t, err, triggerhandlers.ErrTriggerRuleEngineNotInitialized)

			usable, err := tc.svc.HasUsableProjectSystemOneInstance(devCtx, "proj-1")
			assert.False(t, usable)
			assert.NoError(t, err)

			assert.ErrorIs(t, tc.svc.CompileTriggerMatchRule(devCtx, ruleengine.DialectCEL, "true"), triggerhandlers.ErrTriggerRuleEngineNotInitialized)
			assert.ErrorIs(t, tc.svc.CompileTriggerSubjectRuleForSource(devCtx, "", ruleengine.DialectCEL, `"s"`), triggerhandlers.ErrTriggerRuleEngineNotInitialized)
			assert.Nil(t, tc.svc.LintStoredTriggerRules(devCtx, store.Trigger{ID: "tr-1"}))

			wAuthz := httptest.NewRecorder()
			assert.False(t, tc.svc.AuthorizeTriggerSystemOneReattribution(wAuthz, devCtx, "proj-1", nil))
			assert.Equal(t, http.StatusServiceUnavailable, wAuthz.Code)

			tr := &store.Trigger{
				ID:                   "tr-1",
				InitiatorAttribution: store.InitiatorAttribution{AuthorizationRevision: 1, InitiatorPrincipalID: "orig"},
			}
			wReattr := httptest.NewRecorder()
			attr, ok := tc.svc.ReattributeTriggerRevision(wReattr, devCtx, "proj-1", tr, nil, store.EffectCeiling{Kind: store.EffectCeilingPrincipal})
			assert.False(t, ok)
			assert.Equal(t, store.InitiatorAttribution{}, attr)
			assert.Equal(t, http.StatusServiceUnavailable, wReattr.Code)
			assert.Equal(t, "orig", tr.InitiatorPrincipalID, "nil-deps reattributeTriggerRevision must not mutate trigger")

			assert.NotNil(t, tc.svc.AuthorizeNewOrChangedTriggerMatchElement(devCtx, "proj-1", 1, store.TriggerMatchRule{Dialect: triggerDialectSystemOne}, true))

			wMatch := httptest.NewRecorder()
			_, _, okMatch := tc.svc.WriteAndValidateTriggerMatch(wMatch, devCtx, "proj-1", nil, TriggerMatchValidationOpts{DefaultType: defaultWebhookMatchType})
			assert.False(t, okMatch)
			assert.Equal(t, http.StatusServiceUnavailable, wMatch.Code)

			wSubj := httptest.NewRecorder()
			_, _, _, _, okSubj := tc.svc.WriteAndValidateTriggerSubject(wSubj, devCtx, "", nil, false)
			assert.False(t, okSubj)
			assert.Equal(t, http.StatusServiceUnavailable, wSubj.Code)
		})
	}

	// Nil *Server forwarders for P2c fail closed without panicking.
	t.Run("rules_nil_server_forwarders", func(t *testing.T) {
		assert.ErrorIs(t, nilSrv.compileTriggerMatchRule(devCtx, ruleengine.DialectCEL, "true"), triggerhandlers.ErrTriggerRuleEngineNotInitialized)

		wMatch := httptest.NewRecorder()
		_, _, okMatch := nilSrv.writeAndValidateTriggerMatch(wMatch, devCtx, "proj-1", nil, TriggerMatchValidationOpts{DefaultType: defaultWebhookMatchType})
		assert.False(t, okMatch)
		assert.Equal(t, http.StatusInternalServerError, wMatch.Code)

		wSubj := httptest.NewRecorder()
		_, _, _, _, okSubj := nilSrv.writeAndValidateTriggerSubject(wSubj, devCtx, "", nil, false)
		assert.False(t, okSubj)
		assert.Equal(t, http.StatusInternalServerError, wSubj.Code)
	})

	// P2b handlers: zero-value and nil-deps triggerService must fail closed with 503.
	proj := &store.Project{ID: "proj-1", Name: "proj-1"}
	for _, tc := range []struct {
		name string
		svc  triggerService
	}{
		{name: "zero_value", svc: zeroSvc},
		{name: "nil_deps", svc: nilDepsSvc},
	} {
		t.Run("render_"+tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/api/v1/projects/proj-1/triggers/tr-1/render?eventId=ev-1", nil).WithContext(devCtx)
			tc.svc.RenderTrigger(w, r, "proj-1", "tr-1")
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		})
		t.Run("simulate_"+tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/api/v1/projects/proj-1/triggers/simulate", strings.NewReader(`{"eventId":"ev-1"}`)).WithContext(devCtx)
			tc.svc.SimulateTriggers(w, r, "proj-1")
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		})
		t.Run("load_simulate_candidates_"+tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/api/v1/projects/proj-1/triggers/simulate", nil).WithContext(devCtx)
			cands, ok := tc.svc.LoadSimulateCandidates(w, r, "proj-1", &store.TriggerEvent{ID: "ev-1", ProjectID: "proj-1"}, nil)
			assert.Nil(t, cands)
			assert.False(t, ok)
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		})
		t.Run("github_settings_"+tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-1/trigger-sources/github", nil).WithContext(devCtx)
			tc.svc.HandleProjectGitHubTriggerSettings(w, r, "proj-1")
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		})
		t.Run("github_settings_get_"+tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-1/trigger-sources/github", nil).WithContext(devCtx)
			tc.svc.HandleGetProjectGitHubTriggerSettings(w, r, proj)
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		})
		t.Run("github_settings_put_"+tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPut, "/api/v1/projects/proj-1/trigger-sources/github", strings.NewReader(`{}`)).WithContext(devCtx)
			tc.svc.HandlePutProjectGitHubTriggerSettings(w, r, proj)
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		})
		t.Run("github_settings_persist_"+tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPut, "/api/v1/projects/proj-1/trigger-sources/github", nil).WithContext(devCtx)
			tc.svc.PersistProjectGitHubTriggerSettings(w, r, proj, ProjectGitHubTriggerSettingsUpdateRequest{})
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		})
		t.Run("github_settings_build_resp_"+tc.name, func(t *testing.T) {
			_, err := tc.svc.BuildProjectGitHubTriggerSettingsResponse(devCtx, proj)
			assert.Error(t, err)
		})
		t.Run("github_settings_routing_view_"+tc.name, func(t *testing.T) {
			view, warnings, err := tc.svc.ProjectGitHubTriggerRoutingView(devCtx, proj)
			assert.NoError(t, err)
			assert.Empty(t, view.OtherProjects)
			assert.Nil(t, warnings)
		})
	}

	// Nil *Server fails closed on P2b forwarders without panicking.
	t.Run("github_settings_nil_server", func(t *testing.T) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-1/trigger-sources/github", nil).WithContext(devCtx)
		nilSrv.handleProjectGitHubTriggerSettings(w, r, "proj-1")
		assert.Equal(t, http.StatusForbidden, w.Code)
	})
	t.Run("dry_run_adapters_nil_deps_fail_closed", func(t *testing.T) {
		ok, err := (dryRunSourceAuthorizer{}).AuthorizeEventSource(ctx, &store.TriggerEvent{ID: "ev-1"})
		assert.False(t, ok)
		assert.Error(t, err)

		assert.False(t, (dryRunSourceEnricher{}).NeedsEnrichment(&hubfire.FireEvent{ID: "ev-1"}))
		_, _, err = (dryRunSourceEnricher{}).Enrich(ctx, &hubfire.FireEvent{ID: "ev-1"})
		assert.Error(t, err)

		_, err = (dryRunRecordedAuthorityChecker{}).CheckRecordedAuthority(ctx, &store.Trigger{ID: "tr-1"})
		assert.Error(t, err)

		trace := (dryRunActionPreviewer{}).PreviewAction(ctx, &store.Trigger{ID: "tr-1", ProjectID: "proj-1"}, 0, store.TriggerAction{Type: store.TriggerActionMessage}, &hubfire.FireEvent{ID: "ev-1"})
		assert.Equal(t, "failed", trace.Validate)

		assert.Nil(t, (dryRunLimitsPreviewer{}).PreviewLimits(ctx, &store.Trigger{ID: "tr-1"}, nil))
	})
}

func TestTriggerDeps_P2d_LiveAdapterAndZeroAllocs(t *testing.T) {
	ctx := context.Background()
	devCtx := contextWithIdentity(ctx, &DevUser{id: DevUserID})
	proj := &store.Project{ID: "proj-1", Name: "proj-1"}
	sampleTrigger := &store.Trigger{ID: "tr-1", ProjectID: "proj-1", Name: "t1", Revision: 1}
	sampleSpec := &TriggerActionSpec{Type: store.TriggerActionMessage, Message: "hi"}
	sampleCeiling := store.EffectCeiling{Kind: store.EffectCeilingPrincipal}
	sampleProv := store.AuthorityProvenance{}

	// Pin local constants against hub constants so they never drift.
	assert.Equal(t, int(dispatchPairByIndex), triggerDispatchPairByIndex)
	assert.Equal(t, MessageOfflineStart, triggerMessageOfflineStart)
	assert.Equal(t, scheduledWakePermission, triggerReuseWakePermission)
	assert.Equal(t, scheduledMessagePermission, triggerReuseMessagePermission)
	assert.Equal(t, mutationTypeTriggerPause, triggerMutationTypePause)
	assert.Equal(t, mutationTypeTriggerDelete, triggerMutationTypeDelete)

	// Nil *Server must fail closed on every P2d Deps method without panicking.
	nilDeps := triggerDeps{s: nil}
	wNil := httptest.NewRecorder()
	reqNil := httptest.NewRequest(http.MethodPost, "/api/v1/projects/proj-1/triggers", strings.NewReader(`{}`)).WithContext(devCtx)

	assert.False(t, nilDeps.AuthorizeTriggerEditRow(wNil, reqNil, "proj-1", ActionUpdate, sampleTrigger))
	assert.False(t, nilDeps.IsRuleProposalAgentCaller(devCtx))
	assert.False(t, nilDeps.CheckAgentAuthoringFloor(wNil, reqNil))
	assert.False(t, nilDeps.AuthorizeDeferredAuthoringCredential(wNil, reqNil))
	rawNil, okRawNil := nilDeps.ReadRawTriggerRequestJSON(wNil, reqNil, &CreateTriggerRequest{})
	assert.Nil(t, rawNil)
	assert.False(t, okRawNil)

	ceilNil, provNil, okCeilNil := nilDeps.TriggerRevisionAuthorityCeiling(wNil, reqNil, "proj-1", ActionCreate)
	assert.Equal(t, store.EffectCeiling{}, ceilNil)
	assert.Equal(t, store.AuthorityProvenance{}, provNil)
	assert.False(t, okCeilNil)

	epNil, okEPNil := nilDeps.ResolveTriggerWebhookSource(wNil, reqNil, "proj-1", "ep-1")
	assert.Nil(t, epNil)
	assert.False(t, okEPNil)

	notifyNil, okNotifyNil := nilDeps.AuthorizeTriggerNotifyAuthoring(wNil, reqNil, "proj-1", store.TriggerSourceKindWebhook, &TriggerNotifySpec{})
	assert.Nil(t, notifyNil)
	assert.False(t, okNotifyNil)

	prevLiveNil, okExecTargetNil := nilDeps.AuthorizeStoredExecTargetForUpdate(wNil, reqNil, "proj-1", "agent-1")
	assert.False(t, prevLiveNil)
	assert.False(t, okExecTargetNil)

	pairingsNil, okPairNil := nilDeps.PairDispatchActions(wNil, nil, []TriggerActionSpec{*sampleSpec})
	assert.Nil(t, pairingsNil)
	assert.False(t, okPairNil)

	pMsg, cMsg, causeMsg, okMsg := nilDeps.AuthorizeTriggerMessageAuthoring(wNil, reqNil, "proj-1", "", store.TriggerSourceKindWebhook, nil, sampleSpec, sampleCeiling, sampleProv, nil, triggerDispatchPairByIndex)
	assert.Empty(t, pMsg)
	assert.False(t, cMsg)
	assert.Empty(t, causeMsg)
	assert.False(t, okMsg)

	pDA, cDA, causeDA, okDA := nilDeps.AuthorizeTriggerDispatchAgentAuthoring(wNil, reqNil, "proj-1", "", store.TriggerSourceKindWebhook, nil, sampleSpec, sampleCeiling, sampleProv, nil, triggerDispatchPairByIndex)
	assert.Empty(t, pDA)
	assert.False(t, cDA)
	assert.Empty(t, causeDA)
	assert.False(t, okDA)

	pExec, tidExec, okExec := nilDeps.AuthorizeTriggerExecAuthoring(wNil, reqNil, "proj-1", store.TriggerSourceKindWebhook, nil, "", sampleSpec, sampleCeiling, sampleProv)
	assert.Empty(t, pExec)
	assert.Empty(t, tidExec)
	assert.False(t, okExec)

	pGH, okGH := nilDeps.AuthorizeTriggerGitHubCommentAuthoring(wNil, reqNil, "proj-1", store.TriggerSourceKindGitHub, nil, sampleSpec)
	assert.Empty(t, pGH)
	assert.False(t, okGH)

	assert.NotPanics(t, func() {
		nilDeps.EmitTriggerAgentRoleChangeAudits(devCtx, "proj-1", "tr-1", nil, []TriggerDispatchRoleChangeRecord{{Changed: true}})
		nilDeps.InvalidateTriggerRuleCache("proj-1", "tr-1", 1)
	})

	assert.False(t, nilDeps.ValidateTriggerSourceCreate(wNil, reqNil, store.TriggerSourceKindGitHub, ""))
	srcCreateNil, okSrcCreateNil := nilDeps.AuthorizeTriggerSourceCreate(wNil, reqNil, store.TriggerSourceKindGitHub, proj, "")
	assert.Empty(t, srcCreateNil)
	assert.False(t, okSrcCreateNil)
	srcUpdNil, okSrcUpdNil := nilDeps.ValidateAndAuthorizeTriggerSourceUpdate(wNil, reqNil, store.TriggerSourceKindGitHub, "proj-1", store.TriggerSourceKindWebhook, "", false)
	assert.Empty(t, srcUpdNil)
	assert.False(t, okSrcUpdNil)
	assert.False(t, nilDeps.ReauthorizeStoredTriggerSource(wNil, reqNil, store.TriggerSourceKindGitHub, "proj-1", sampleTrigger))
	assert.False(t, nilDeps.ValidateTriggerSourceChangeWithoutActions(wNil, reqNil, store.TriggerSourceKindGitHub, store.TriggerSourceKindWebhook, sampleTrigger, nil))
	assert.False(t, nilDeps.AuthorizeTriggerSourceResume(wNil, reqNil, store.TriggerSourceKindGitHub, "proj-1", sampleTrigger))
	assert.Empty(t, nilDeps.TriggerSourceLimitMessage(store.TriggerSourceKindGitHub))
	assert.Equal(t, store.InitiatorAttribution{}, nilDeps.NewInitiatorAttribution(devCtx))
	assert.Nil(t, nilDeps.NewTriggerAudit(devCtx, triggerMutationTypePause, "tr-1"))
	assert.Error(t, nilDeps.StampTrigger(devCtx, nil, sampleTrigger))
	assert.False(t, nilDeps.WriteFixtureRootError(wNil, errFixtureRootUnresolved))
	assert.Error(t, nilDeps.CheckTriggerExecCapsInTx(devCtx, nil, "proj-1", nil, ""))
	assert.Empty(t, wNil.Body.Bytes(), "nil *Server P2d Deps methods must not write to ResponseWriter")

	// Zero-value and nil-deps triggerService must fail closed with 503 on all P2d handlers/cores.
	zeroSvc := triggerService{}
	nilDepsSvc := newTriggerService(nil)
	for _, tc := range []struct {
		name string
		svc  triggerService
	}{
		{name: "zero_value", svc: zeroSvc},
		{name: "nil_deps", svc: nilDepsSvc},
	} {
		t.Run("p2d_handlers_"+tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-1/triggers", nil).WithContext(devCtx)
			tc.svc.HandleTriggers(w, r, "proj-1", "")
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)

			w = httptest.NewRecorder()
			tc.svc.CreateTrigger(w, r, "proj-1")
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)

			w = httptest.NewRecorder()
			tr, ok := tc.svc.CreateTriggerCore(w, r, "proj-1", &CreateTriggerRequest{}, nil, nil)
			assert.Nil(t, tr)
			assert.False(t, ok)
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)

			w = httptest.NewRecorder()
			tc.svc.ListTriggers(w, r, "proj-1")
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)

			w = httptest.NewRecorder()
			tc.svc.GetTrigger(w, r, "proj-1", "tr-1")
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)

			w = httptest.NewRecorder()
			tc.svc.UpdateTrigger(w, r, "proj-1", "tr-1")
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)

			w = httptest.NewRecorder()
			tr, ok = tc.svc.UpdateTriggerCore(w, r, "proj-1", sampleTrigger, &UpdateTriggerRequest{}, 1, nil)
			assert.Nil(t, tr)
			assert.False(t, ok)
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)

			w = httptest.NewRecorder()
			tc.svc.PauseTrigger(w, r, "proj-1", "tr-1")
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)

			w = httptest.NewRecorder()
			tr, ok = tc.svc.PauseTriggerCore(w, r, "proj-1", sampleTrigger, 1, nil)
			assert.Nil(t, tr)
			assert.False(t, ok)
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)

			w = httptest.NewRecorder()
			tc.svc.ResumeTrigger(w, r, "proj-1", "tr-1")
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)

			w = httptest.NewRecorder()
			tr, ok = tc.svc.ResumeTriggerCore(w, r, "proj-1", sampleTrigger, 1, nil)
			assert.Nil(t, tr)
			assert.False(t, ok)
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)

			w = httptest.NewRecorder()
			tc.svc.DeleteTrigger(w, r, "proj-1", "tr-1")
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)

			w = httptest.NewRecorder()
			assert.False(t, tc.svc.DeleteTriggerCore(w, r, "proj-1", sampleTrigger, 1, nil))
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)

			w = httptest.NewRecorder()
			tc.svc.GetTriggerHistory(w, r, "proj-1", "tr-1")
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)

			w = httptest.NewRecorder()
			acts, recs, ok := tc.svc.AuthorizeTriggerActionSpecs(w, r, "proj-1", "", store.TriggerSourceKindWebhook, nil, nil, "", []TriggerActionSpec{*sampleSpec}, sampleCeiling, sampleProv)
			assert.Nil(t, acts)
			assert.Nil(t, recs)
			assert.False(t, ok)
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)

			w = httptest.NewRecorder()
			acts, recs, ok = tc.svc.AuthorizeStoredTriggerActions(w, r, "proj-1", "", store.TriggerSourceKindWebhook, nil, nil, "", []store.TriggerAction{{Type: store.TriggerActionMessage}}, sampleCeiling, sampleProv)
			assert.Nil(t, acts)
			assert.Nil(t, recs)
			assert.False(t, ok)
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)

			w = httptest.NewRecorder()
			p, rec, ok := tc.svc.AuthorizeStoredTriggerAction(w, r, "proj-1", "", store.TriggerSourceKindWebhook, nil, nil, "", store.TriggerActionMessage, `{}`, sampleCeiling, sampleProv)
			assert.Empty(t, p)
			assert.Nil(t, rec)
			assert.False(t, ok)
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)

			w = httptest.NewRecorder()
			tc.svc.WriteTriggerRevisionConflict(w, devCtx, "proj-1", "tr-1", "conflict")
			assert.Equal(t, http.StatusConflict, w.Code)
			assert.NotContains(t, w.Body.String(), "currentRevision")
		})
	}

	// Nil *Server forwarders for P2d fail closed without panicking.
	var nilSrv *Server
	t.Run("p2d_nil_server_forwarders", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-1/triggers", nil).WithContext(devCtx)
		w := httptest.NewRecorder()
		nilSrv.handleTriggers(w, r, "proj-1", "")
		assert.Equal(t, http.StatusNotFound, w.Code)

		w = httptest.NewRecorder()
		tr, ok := nilSrv.createTriggerCore(w, r, "proj-1", &CreateTriggerRequest{}, nil, nil)
		assert.Nil(t, tr)
		assert.False(t, ok)
		assert.Equal(t, http.StatusServiceUnavailable, w.Code)

		w = httptest.NewRecorder()
		tr, ok = nilSrv.updateTriggerCore(w, r, "proj-1", sampleTrigger, &UpdateTriggerRequest{}, 1, nil)
		assert.Nil(t, tr)
		assert.False(t, ok)
		assert.Equal(t, http.StatusServiceUnavailable, w.Code)

		w = httptest.NewRecorder()
		tr, ok = nilSrv.pauseTriggerCore(w, r, "proj-1", sampleTrigger, 1, nil)
		assert.Nil(t, tr)
		assert.False(t, ok)
		assert.Equal(t, http.StatusServiceUnavailable, w.Code)

		w = httptest.NewRecorder()
		tr, ok = nilSrv.resumeTriggerCore(w, r, "proj-1", sampleTrigger, 1, nil)
		assert.Nil(t, tr)
		assert.False(t, ok)
		assert.Equal(t, http.StatusServiceUnavailable, w.Code)

		w = httptest.NewRecorder()
		assert.False(t, nilSrv.deleteTriggerCore(w, r, "proj-1", sampleTrigger, 1, nil))
		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	})

	// F4: P2d *Server forwarders and zero-alloc triggerDeps methods must add 0 allocations.
	srv := &Server{}
	deps := triggerDeps{s: srv}
	wDiscard := httptest.NewRecorder()
	reqNoIdent := httptest.NewRequest(http.MethodPost, "/api/v1/projects/proj-1/triggers", nil)

	// PairDispatchActions must return an action-index-keyed map (empty for non-dispatch actions,
	// sparse when action 0 is plain message and action 1 is dispatch_agent).
	sparsePairings, okSparse := deps.PairDispatchActions(wDiscard, nil, []TriggerActionSpec{
		{Type: store.TriggerActionMessage, Message: "plain"},
		{Type: store.TriggerActionDispatchAgent, Template: "dev", Task: "go"},
	})
	require.True(t, okSparse)
	assert.Len(t, sparsePairings, 1)
	_, hasIdx0 := sparsePairings[0]
	assert.False(t, hasIdx0)
	p1, hasIdx1 := sparsePairings[1]
	assert.True(t, hasIdx1)
	assert.Equal(t, int(dispatchPairCreate), p1.Mode)

	otherErr := errors.New("other")
	assert.Equal(t, float64(0), testing.AllocsPerRun(100, func() {
		_ = deps.IsRuleProposalAgentCaller(ctx)
		_ = deps.CheckAgentAuthoringFloor(wDiscard, reqNoIdent)
		_ = deps.TriggerSourceLimitMessage(store.TriggerSourceKindWebhook)
		_ = deps.WriteFixtureRootError(wDiscard, otherErr)
		deps.EmitTriggerAgentRoleChangeAudits(ctx, "proj-1", "tr-1", nil, nil)
		deps.InvalidateTriggerRuleCache("proj-1", "tr-1", 1)
	}), "zero-alloc P2d triggerDeps methods must allocate 0 bytes")

	// Forwarder allocation parity: *Server forwarder adds 0 allocations over triggerService.
	// Skip exact allocation parity under -race: these uninitialized-Server calls write
	// 500 responses via apierr.InternalError (log/slog + encoding/json), whose internal
	// sync.Pools randomly drop items under the race detector, making per-run allocation
	// counts non-deterministic.
	if !raceEnabled {
		directHandleAllocs := testing.AllocsPerRun(100, func() {
			srv.triggerSvc().HandleTriggers(wDiscard, reqNoIdent, "proj-1", "")
		})
		fwdHandleAllocs := testing.AllocsPerRun(100, func() {
			srv.handleTriggers(wDiscard, reqNoIdent, "proj-1", "")
		})
		assert.Equal(t, directHandleAllocs, fwdHandleAllocs, "Server.handleTriggers forwarder must add 0 allocations")

		directCreateAllocs := testing.AllocsPerRun(100, func() {
			_, _ = srv.triggerSvc().CreateTriggerCore(wDiscard, reqNoIdent, "proj-1", &CreateTriggerRequest{}, nil, nil)
		})
		fwdCreateAllocs := testing.AllocsPerRun(100, func() {
			_, _ = srv.createTriggerCore(wDiscard, reqNoIdent, "proj-1", &CreateTriggerRequest{}, nil, nil)
		})
		assert.Equal(t, directCreateAllocs, fwdCreateAllocs, "Server.createTriggerCore forwarder must add 0 allocations")

		directUpdateAllocs := testing.AllocsPerRun(100, func() {
			_, _ = srv.triggerSvc().UpdateTriggerCore(wDiscard, reqNoIdent, "proj-1", sampleTrigger, &UpdateTriggerRequest{}, 1, nil)
		})
		fwdUpdateAllocs := testing.AllocsPerRun(100, func() {
			_, _ = srv.updateTriggerCore(wDiscard, reqNoIdent, "proj-1", sampleTrigger, &UpdateTriggerRequest{}, 1, nil)
		})
		assert.Equal(t, directUpdateAllocs, fwdUpdateAllocs, "Server.updateTriggerCore forwarder must add 0 allocations")

		directPauseAllocs := testing.AllocsPerRun(100, func() {
			_, _ = srv.triggerSvc().PauseTriggerCore(wDiscard, reqNoIdent, "proj-1", sampleTrigger, 1, nil)
		})
		fwdPauseAllocs := testing.AllocsPerRun(100, func() {
			_, _ = srv.pauseTriggerCore(wDiscard, reqNoIdent, "proj-1", sampleTrigger, 1, nil)
		})
		assert.Equal(t, directPauseAllocs, fwdPauseAllocs, "Server.pauseTriggerCore forwarder must add 0 allocations")

		directResumeAllocs := testing.AllocsPerRun(100, func() {
			_, _ = srv.triggerSvc().ResumeTriggerCore(wDiscard, reqNoIdent, "proj-1", sampleTrigger, 1, nil)
		})
		fwdResumeAllocs := testing.AllocsPerRun(100, func() {
			_, _ = srv.resumeTriggerCore(wDiscard, reqNoIdent, "proj-1", sampleTrigger, 1, nil)
		})
		assert.Equal(t, directResumeAllocs, fwdResumeAllocs, "Server.resumeTriggerCore forwarder must add 0 allocations")

		directDeleteAllocs := testing.AllocsPerRun(100, func() {
			_ = srv.triggerSvc().DeleteTriggerCore(wDiscard, reqNoIdent, "proj-1", sampleTrigger, 1, nil)
		})
		fwdDeleteAllocs := testing.AllocsPerRun(100, func() {
			_ = srv.deleteTriggerCore(wDiscard, reqNoIdent, "proj-1", sampleTrigger, 1, nil)
		})
		assert.Equal(t, directDeleteAllocs, fwdDeleteAllocs, "Server.deleteTriggerCore forwarder must add 0 allocations")
	}
}
