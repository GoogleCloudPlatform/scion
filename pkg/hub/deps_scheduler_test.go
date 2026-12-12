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
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/scheduler"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSchedulerDeps_LiveAdapterAndZeroAllocs(t *testing.T) {
	ctx := context.Background()

	// Nil *Server must return untyped nil for Store(), baseDeps{} for Callers(),
	// false without writing for AuthorizeScheduledEventRow, and a non-nil
	// fail-closed revealer for NewExecRevealer.
	nilDeps := schedulerDeps{s: nil}
	assert.True(t, nilDeps.Store() == nil, "nil *Server Store() must be untyped nil")
	assert.Equal(t, baseDeps{}, nilDeps.Callers())

	wNilAuth := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/scheduled-events/e1/output", nil)
	assert.False(t, nilDeps.AuthorizeScheduledEventRow(wNilAuth, req, "p1", ActionRead, ScheduledRowView{}),
		"nil *Server AuthorizeScheduledEventRow must fail closed")
	assert.Empty(t, wNilAuth.Body.Bytes(), "nil *Server AuthorizeScheduledEventRow must write nothing")

	nilRev := nilDeps.NewExecRevealer(ctx)
	require.NotNil(t, nilRev, "nil *Server NewExecRevealer must return non-nil fail-closed revealer")
	assert.False(t, nilRev.Reveals("agent-1"))
	gotName, gotKind := nilRev.ResolveCreator("user-1")
	assert.Empty(t, gotName)
	assert.Empty(t, gotKind)
	nilRev.PreloadCreators([]store.Schedule{{ID: "s1", CreatedBy: "user-1"}})

	nilAccess := nilDeps.ScheduledEventAccess(ctx, "p1", ActionList, firepayload.ScheduledRowView{})
	assert.False(t, nilAccess.Allowed, "nil *Server ScheduledEventAccess must fail closed")
	assert.NotEmpty(t, nilAccess.Reason)

	q := url.Values{"limit": {"25"}, "cursor": {"cur-1"}}
	assert.Equal(t, listOptionsFromQuery(q), nilDeps.ListOptionsFromQuery(q))
	assert.Same(t, slog.Default(), nilDeps.Logger(), "nil *Server Logger() must fall back to slog.Default()")
	nilInit := nilDeps.ScheduledInitiator(store.InitiatorAttribution{
		InitiatorPrincipalKind:  "agent",
		InitiatorPrincipalID:    "agent-1",
		InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
		AttributionVersion:      1,
	})
	assert.True(t, nilInit.LegacyUnknown, "nil *Server ScheduledInitiator must fail closed as LegacyUnknown")
	assert.Equal(t, store.InitiatorCredentialKindLegacyUnknown, nilInit.CredentialKind)
	assert.Empty(t, nilInit.PrincipalID)

	// Nil *Server fail-closed checks for P2b methods.
	assert.True(t, nilDeps.Engine() == nil, "nil *Server Engine() must be untyped nil")
	assert.False(t, nilDeps.ExecSchedulesEnabled(), "nil *Server ExecSchedulesEnabled() must fail closed")

	for _, tc := range []struct {
		name string
		call func(w http.ResponseWriter) bool
	}{
		{"AuthorizeScheduleAuthoringCredential", func(w http.ResponseWriter) bool {
			return nilDeps.AuthorizeScheduleAuthoringCredential(w, req)
		}},
		{"AuthorizeScheduledEventAccess", func(w http.ResponseWriter) bool {
			return nilDeps.AuthorizeScheduledEventAccess(w, req, "p1", ActionCreate)
		}},
		{"AuthorizeScheduledDispatchAgentAuthoring", func(w http.ResponseWriter) bool {
			return nilDeps.AuthorizeScheduledDispatchAgentAuthoring(w, req)
		}},
		{"AuthorizeAgentCreate", func(w http.ResponseWriter) bool {
			return nilDeps.AuthorizeAgentCreate(w, req, "p1")
		}},
		{"AuthorizeScheduledMessageAuthoring", func(w http.ResponseWriter) bool {
			return nilDeps.AuthorizeScheduledMessageAuthoring(w, req, "p1", "", "a1", "")
		}},
		{"AuthorizeScheduledExecAuthoring", func(w http.ResponseWriter) bool {
			ag, ok := nilDeps.AuthorizeScheduledExecAuthoring(w, req, "p1", &firepayload.ScheduledExecPayload{})
			assert.Nil(t, ag)
			return ok
		}},
		{"RevisionAuthorityCeiling", func(w http.ResponseWriter) bool {
			c, ok := nilDeps.RevisionAuthorityCeiling(w, req, "p1", ActionCreate)
			assert.Equal(t, store.EffectCeiling{}, c)
			return ok
		}},
		{"ValidateAndRejectScheduledPayload", func(w http.ResponseWriter) bool {
			return nilDeps.ValidateAndRejectScheduledPayload(w, req, "message", `{"message":"hi"}`)
		}},
	} {
		wRec := httptest.NewRecorder()
		assert.False(t, tc.call(wRec), "nil *Server %s must fail closed", tc.name)
		assert.Empty(t, wRec.Body.Bytes(), "nil *Server %s must write nothing", tc.name)
	}

	assert.False(t, nilDeps.TemplateRefAllowed("valid-template"), "nil *Server TemplateRefAllowed must fail closed")
	assert.Equal(t, templateRefRefusal, nilDeps.TemplateRefRefusal())
	assert.Equal(t, store.InitiatorAttribution{}, nilDeps.NewInitiatorAttribution(ctx))
	assert.Nil(t, nilDeps.NewSchedulingAudit(ctx, mutationTypeScheduledEventCancel, "scheduled_event", "e1"))
	nilDeps.AuditScheduledEventExecAuthoring(ctx, "create", "p1", "e1", nil, "a1")
	assert.Equal(t, scheduledExecMaxPerProject, nilDeps.ScheduledExecMaxPerProject())
	assert.ErrorIs(t, nilDeps.CheckScheduledExecQuota(store.ScheduledExecQuotaSnapshot{}, "a1", ""), errNilSchedulerServer)
	assert.True(t, nilDeps.IsScheduledExecQuotaError(errScheduledExecQuota))
	assert.False(t, nilDeps.IsScheduledExecQuotaError(nil))

	// Nil *Server fails closed on P2c recurring authoring/config/audit methods.
	assert.Equal(t, SchedulerConfig{}, nilDeps.Config())
	wNilP2c := httptest.NewRecorder()
	agNil, okNil := nilDeps.AuthorizeScheduledExecAuthoringOpts(wNilP2c, req, "p1", &firepayload.ScheduledExecPayload{}, "", true)
	assert.Nil(t, agNil)
	assert.False(t, okNil)
	prevLiveNil, okStoredNil := nilDeps.AuthorizeStoredExecTargetForUpdate(wNilP2c, req, "p1", "agent-1")
	assert.False(t, prevLiveNil)
	assert.False(t, okStoredNil)
	assert.Empty(t, wNilP2c.Body.Bytes(), "nil *Server P2c Authorize* must write nothing")
	assert.Equal(t, store.InitiatorAttribution{}, nilDeps.ReattributeInitiator(ctx, store.InitiatorAttribution{AuthorizationRevision: 2}))
	nilDeps.AuditScheduleExecMutation(ctx, ScheduledExecAuditUpdate, store.Schedule{ID: "s1"})
	nilDeps.AuditScheduleExecAuthoring(ctx, ScheduledExecAuditCreate, store.Schedule{ID: "s1"}, nil)
	assert.ErrorIs(t, nilDeps.StampSchedule(ctx, &store.Schedule{ID: "s1"}), errFixtureRootUnresolved)
	assert.False(t, nilDeps.WriteFixtureRootError(wNilP2c, store.ErrNotFound))
	assert.Empty(t, wNilP2c.Body.Bytes())

	// Nil *Server fails closed on P2d run-now and creator-stop methods.
	wNilP2d := httptest.NewRecorder()
	fallbackCalled := false
	assert.False(t, nilDeps.AuthorizeScheduledEventAccessOr(wNilP2d, req, "p1", ActionUpdate, func() bool {
		fallbackCalled = true
		return true
	}), "nil *Server AuthorizeScheduledEventAccessOr must fail closed")
	assert.False(t, fallbackCalled, "nil *Server AuthorizeScheduledEventAccessOr must not invoke fallback")
	assert.Empty(t, wNilP2d.Body.Bytes(), "nil *Server AuthorizeScheduledEventAccessOr must write nothing")
	assert.False(t, nilDeps.SessionCredentialAllowed(ctx), "nil *Server SessionCredentialAllowed must fail closed")
	assert.False(t, nilDeps.ScheduleFireDetaches(store.Schedule{ID: "s1", EventType: "message"}, store.ScheduledEvent{ID: "e1", EventType: "message"}),
		"nil *Server ScheduleFireDetaches must fail closed")
	nilRunOutcome := nilDeps.RunScheduleNow(ctx, store.Schedule{ID: "s1"}, store.ScheduledEvent{ID: "e1"}, false)
	assert.Equal(t, RunNowStatusUnavailable, nilRunOutcome.Status, "nil *Server RunScheduleNow must fail closed as unavailable")
	assert.NotEmpty(t, nilRunOutcome.Message)

	// Unset fields on a non-nil *Server must also return untyped nil / fail closed.
	uninitSrv := &Server{}
	uninitDeps := schedulerDeps{s: uninitSrv}
	assert.True(t, uninitDeps.Store() == nil, "unset Server.store must return untyped nil")
	assert.True(t, uninitDeps.Engine() == nil, "unset Server.scheduler must return untyped nil")
	assert.Equal(t, uninitSrv.execSchedulesEnabled(), uninitDeps.ExecSchedulesEnabled(), "unset Server ExecSchedulesEnabled must match Server.execSchedulesEnabled")
	assert.False(t, uninitDeps.ScheduleFireDetaches(store.Schedule{ID: "s1", EventType: "message"}, store.ScheduledEvent{ID: "e1", EventType: "message"}),
		"unset Server must fail closed for ScheduleFireDetaches")
	uninitRunOutcome := uninitDeps.RunScheduleNow(ctx, store.Schedule{ID: "s1"}, store.ScheduledEvent{ID: "e1"}, false)
	assert.Equal(t, RunNowStatusUnavailable, uninitRunOutcome.Status, "nil-store Server RunScheduleNow must fail closed as unavailable")
	assert.Equal(t, baseDeps{}, uninitDeps.Callers())
	assert.Same(t, slog.Default(), uninitDeps.Logger(), "unset Server.agentLifecycleLog must fall back to slog.Default()")
	uninitRev := uninitDeps.NewExecRevealer(ctx)
	require.NotNil(t, uninitRev, "nil-store Server NewExecRevealer must return non-nil fail-closed revealer")
	assert.False(t, uninitRev.Reveals("agent-1"))

	// Verify noOpExecRevealer matches noExecRevealer byte-for-byte on PayloadFor.
	noExecRev := uninitSrv.noExecRevealer(ctx)
	for _, tc := range []struct {
		name      string
		eventType string
		raw       string
	}{
		{name: "message_non_exec", eventType: "message", raw: `{"agentName":"worker","message":"hi"}`},
		{name: "exec_payload", eventType: firepayload.ScheduledEventTypeExec, raw: `{"agentId":"agent-1","command":["sh","-c","echo secret"],"timeoutSeconds":30}`},
		{name: "disguised_exec_in_message", eventType: "message", raw: `{"agentId":"agent-1","command":["echo","secret"]}`},
		{name: "exec_malformed_json", eventType: firepayload.ScheduledEventTypeExec, raw: `not-json`},
		{name: "exec_empty", eventType: firepayload.ScheduledEventTypeExec, raw: ``},
	} {
		assert.Equal(t, noExecRev.PayloadFor(tc.eventType, tc.raw), nilRev.PayloadFor(tc.eventType, tc.raw),
			"noOpExecRevealer.PayloadFor must match noExecRevealer byte-for-byte (%s)", tc.name)
	}

	// Store() reads Server.store without snapshotting; verify distinct stores
	// without reassigning srv.store (check-hub-store-reassign).
	st1 := &hubstorefakes.HookStore{}
	st2 := &hubstorefakes.HookStore{}
	assert.Same(t, st1, schedulerDeps{s: &Server{store: st1}}.Store())
	assert.Same(t, st2, schedulerDeps{s: &Server{store: st2}}.Store())

	// Live read-after-set: mutate Server.authzService after constructing
	// schedulerDeps and verify NewExecRevealer observes the live field.
	targetAgent := &store.Agent{
		ID:        "agent-target-1",
		ProjectID: "proj-1",
		Name:      "worker",
	}
	stWithAgent := &hubstorefakes.HookStore{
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
					ID:               "rb-dev-attach",
					RoleDefinitionID: "rd-dev-attach",
					PrincipalType:    store.RoleBindingPrincipalUser,
					PrincipalID:      DevUserID,
					ScopeType:        store.RoleScopeSystem,
				},
			}, nil
		},
		OnGetRoleDefinitionsByIDs: func(_ context.Context, _ []string) (map[string]*store.RoleDefinition, error) {
			return map[string]*store.RoleDefinition{
				"rd-dev-attach": {
					ID:          "rd-dev-attach",
					Name:        store.SystemRoleHubAdmin,
					ScopeType:   store.RoleScopeSystem,
					Permissions: []string{"agent.attach"},
					System:      true,
				},
			}, nil
		},
		OnListAccessConstraints: func(_ context.Context, _, _ int) ([]*store.AccessConstraint, error) {
			return nil, nil
		},
	}
	srv := &Server{store: stWithAgent}
	deps := schedulerDeps{s: srv}

	devCtx := contextWithIdentity(ctx, &DevUser{id: DevUserID})
	// With authzService nil, execRevealer.reveals fails closed (authorizeAgentTargetAction denies).
	assert.False(t, deps.NewExecRevealer(devCtx).Reveals(targetAgent.ID),
		"unset authzService must fail closed for exec reveal")

	// Set authzService on srv after deps was constructed; NewExecRevealer reads it live.
	srv.authzService = NewAuthzService(stWithAgent, nil)
	assert.True(t, deps.NewExecRevealer(devCtx).Reveals(targetAgent.ID),
		"live authzService set after construction must be observed by NewExecRevealer")

	// Clearing authzService again returns to fail closed immediately.
	srv.authzService = nil
	assert.False(t, deps.NewExecRevealer(devCtx).Reveals(targetAgent.ID),
		"clearing authzService must immediately fail closed")

	// Live read-after-set: AuthorizeScheduledEventRow delegates to the live Server
	// and maps ScheduledRowView (Attribution + Edit) into scheduledEventRow.
	wUnauth := httptest.NewRecorder()
	assert.False(t, deps.AuthorizeScheduledEventRow(wUnauth, req, "proj-1", ActionRead, ScheduledRowView{}))
	assert.Equal(t, http.StatusUnauthorized, wUnauth.Code)

	wDev := httptest.NewRecorder()
	devReq := req.WithContext(devCtx)
	assert.True(t, deps.AuthorizeScheduledEventRow(wDev, devReq, "proj-1", ActionRead, ScheduledRowView{}))

	holderAgentCtx := contextWithIdentity(ctx, &storedAgentIdentity{agent: &store.Agent{ID: "agent-holder", ProjectID: "proj-1"}})
	holderReq := req.WithContext(holderAgentCtx)
	heldAttr := store.InitiatorAttribution{InitiatorPrincipalKind: "agent", InitiatorPrincipalID: "agent-holder", InitiatorCredentialKind: store.InitiatorCredentialKindAgent, AttributionVersion: 1}
	otherAttr := store.InitiatorAttribution{InitiatorPrincipalKind: "agent", InitiatorPrincipalID: "agent-other", InitiatorCredentialKind: store.InitiatorCredentialKindAgent, AttributionVersion: 1}

	wHeld := httptest.NewRecorder()
	assert.True(t, deps.AuthorizeScheduledEventRow(wHeld, holderReq, "proj-1", ActionRead, ScheduledRowView{Attribution: heldAttr}),
		"agent holding row attribution must be allowed read")

	wOther := httptest.NewRecorder()
	assert.False(t, deps.AuthorizeScheduledEventRow(wOther, holderReq, "proj-1", ActionRead, ScheduledRowView{Attribution: otherAttr}),
		"agent not holding row attribution must be denied")
	assert.Equal(t, http.StatusForbidden, wOther.Code)

	wEdit := httptest.NewRecorder()
	assert.False(t, deps.AuthorizeScheduledEventRow(wEdit, holderReq, "proj-1", ActionUpdate, ScheduledRowView{Attribution: heldAttr, Edit: true}),
		"agent holding row attribution must be denied when ScheduledRowView.Edit is true")
	assert.Equal(t, http.StatusForbidden, wEdit.Code)

	// ScheduledEventAccess maps ScheduledRowView -> ScheduledAccessView live.
	assert.True(t, deps.ScheduledEventAccess(holderAgentCtx, "proj-1", ActionList, firepayload.ScheduledRowView{Attribution: heldAttr}).Allowed)
	otherAccess := deps.ScheduledEventAccess(holderAgentCtx, "proj-1", ActionList, firepayload.ScheduledRowView{Attribution: otherAttr})
	assert.False(t, otherAccess.Allowed)
	assert.True(t, otherAccess.NotHeldByAgent)
	editAccess := deps.ScheduledEventAccess(holderAgentCtx, "proj-1", ActionUpdate, firepayload.ScheduledRowView{Attribution: heldAttr, Edit: true})
	assert.False(t, editAccess.Allowed)
	assert.Equal(t, listOptionsFromQuery(q), deps.ListOptionsFromQuery(q))

	// Live read-after-set: Logger() observes Server.agentLifecycleLog live.
	assert.Same(t, slog.Default(), deps.Logger())
	customLog := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv.agentLifecycleLog = customLog
	assert.Same(t, customLog, deps.Logger(), "Logger() must observe live Server.agentLifecycleLog after construction")
	srv.agentLifecycleLog = nil
	assert.Same(t, slog.Default(), deps.Logger(), "clearing agentLifecycleLog must fall back to slog.Default()")

	// ScheduledInitiator forwards verbatim to Server.scheduledInitiator.
	assert.Equal(t, srv.scheduledInitiator(heldAttr), deps.ScheduledInitiator(heldAttr))
	assert.Equal(t, srv.scheduledInitiator(store.InitiatorAttribution{}), deps.ScheduledInitiator(store.InitiatorAttribution{}))

	// Live read-after-set: mutate Server.scheduler after constructing
	// schedulerDeps and verify Engine() observes the live field without typed nil.
	assert.True(t, deps.Engine() == nil, "unset srv.scheduler must return untyped nil")
	engInst := &Scheduler{}
	srv.scheduler = engInst
	assert.Same(t, engInst, deps.Engine(), "live srv.scheduler set after construction must be observed by Engine()")
	srv.scheduler = nil
	assert.True(t, deps.Engine() == nil, "clearing srv.scheduler must immediately return untyped nil")

	// Live delegation for template ref, attribution, audit, and exec quota helpers.
	assert.True(t, deps.TemplateRefAllowed("valid-template"))
	assert.False(t, deps.TemplateRefAllowed("../bad"))
	assert.Equal(t, newInitiatorAttribution(devCtx), deps.NewInitiatorAttribution(devCtx))
	auditRec := deps.NewSchedulingAudit(devCtx, mutationTypeScheduledEventCancel, "scheduled_event", "evt-1")
	require.NotNil(t, auditRec)
	assert.Equal(t, mutationTypeScheduledEventCancel, auditRec.MutationType)
	assert.Equal(t, "scheduled_event", auditRec.TargetType)
	assert.Equal(t, "evt-1", auditRec.TargetID)
	assert.NoError(t, deps.CheckScheduledExecQuota(store.ScheduledExecQuotaSnapshot{}, "a1", ""))

	// Live delegation for P2d session credential and access-or fallback.
	assert.False(t, deps.SessionCredentialAllowed(ctx), "context without credential kind must be rejected")
	assert.Equal(t, sessionCredentialAllowed(devCtx), deps.SessionCredentialAllowed(devCtx))
	wAccessOr := httptest.NewRecorder()
	fbCalled := false
	assert.True(t, deps.AuthorizeScheduledEventAccessOr(wAccessOr, req.WithContext(devCtx), "proj-1", ActionDelete, func() bool {
		fbCalled = true
		return true
	}), "AuthorizeScheduledEventAccessOr must allow via fallback when policy denies")
	assert.True(t, fbCalled, "AuthorizeScheduledEventAccessOr must invoke fallback on policy denial")

	// Live read-after-set: Config() observes mutations to Server.config at call time.
	assert.Equal(t, SchedulerConfig{}, deps.Config())
	srv.config.ScheduleMinInterval = 5 * time.Minute
	srv.config.ScheduleMaxActivePerProject = 42
	assert.Equal(t, SchedulerConfig{
		ScheduleMinInterval:         5 * time.Minute,
		ScheduleMaxActivePerProject: 42,
	}, deps.Config())
	srv.config.ScheduleMinInterval = 0
	srv.config.ScheduleMaxActivePerProject = 0
	assert.Equal(t, SchedulerConfig{}, deps.Config())

	// F4: zero allocations on schedulerDeps zero-alloc forwarders and (*Server).schedSvc().
	srv.scheduler = engInst
	wDiscard := httptest.NewRecorder()
	var (
		gotStore      store.Store
		gotCallers    hubdeps.Callers
		gotEngine     SchedulerEngine
		gotNilEngine  SchedulerEngine
		gotCfg        SchedulerConfig
		gotNilExecOn  bool
		gotSvc        schedulerService
		gotNilRev     firepayload.Revealer
		gotAccess     firepayload.ScheduledAccessView
		gotOpts       store.ListOptions
		gotLogger     *slog.Logger
		gotInit       firepayload.ScheduledInitiator
		gotTplOK      bool
		gotTplMsg     string
		gotAttr       store.InitiatorAttribution
		gotReattr     store.InitiatorAttribution
		gotAudit      *store.MutationAuditRecord
		gotMaxExec    int
		gotQuotaErr   error
		gotIsQuotaErr bool
		gotBool       bool
		gotPrevLive   bool
		gotAgent      *store.Agent
		gotCeiling    store.EffectCeiling
		gotStampErr   error
		gotRunOutcome RunNowOutcome
	)
	sampleSchedAlloc := store.Schedule{ID: "s1", EventType: "message"}
	sampleEvtAlloc := store.ScheduledEvent{ID: "e1", EventType: "message"}
	srv.agentLifecycleLog = customLog
	allocs := testing.AllocsPerRun(100, func() {
		gotStore = deps.Store()
		gotCallers = deps.Callers()
		gotEngine = deps.Engine()
		gotNilEngine = nilDeps.Engine()
		gotCfg = deps.Config()
		gotNilExecOn = nilDeps.ExecSchedulesEnabled()
		gotSvc = srv.schedSvc()
		gotNilRev = nilDeps.NewExecRevealer(ctx)
		gotAccess = nilDeps.ScheduledEventAccess(ctx, "proj-1", ActionList, firepayload.ScheduledRowView{})
		gotOpts = deps.ListOptionsFromQuery(q)
		gotLogger = deps.Logger()
		gotLogger = nilDeps.Logger()
		gotInit = deps.ScheduledInitiator(heldAttr)
		gotInit = nilDeps.ScheduledInitiator(heldAttr)
		gotTplOK = deps.TemplateRefAllowed("valid-template")
		gotTplMsg = deps.TemplateRefRefusal()
		gotAttr = nilDeps.NewInitiatorAttribution(ctx)
		gotReattr = nilDeps.ReattributeInitiator(ctx, gotAttr)
		gotAudit = nilDeps.NewSchedulingAudit(ctx, mutationTypeScheduledEventCancel, "scheduled_event", "e1")
		nilDeps.AuditScheduledEventExecAuthoring(ctx, "create", "proj-1", "e1", nil, "")
		nilDeps.AuditScheduleExecMutation(ctx, ScheduledExecAuditUpdate, store.Schedule{ID: "s1"})
		nilDeps.AuditScheduleExecAuthoring(ctx, ScheduledExecAuditCreate, store.Schedule{ID: "s1"}, nil)
		gotMaxExec = deps.ScheduledExecMaxPerProject()
		gotQuotaErr = deps.CheckScheduledExecQuota(store.ScheduledExecQuotaSnapshot{}, "a1", "")
		gotQuotaErr = nilDeps.CheckScheduledExecQuota(store.ScheduledExecQuotaSnapshot{}, "a1", "")
		gotIsQuotaErr = deps.IsScheduledExecQuotaError(errScheduledExecQuota)
		gotBool = nilDeps.AuthorizeScheduleAuthoringCredential(wDiscard, req)
		gotBool = nilDeps.AuthorizeScheduledEventAccess(wDiscard, req, "proj-1", ActionCreate)
		gotBool = nilDeps.AuthorizeScheduledEventAccessOr(wDiscard, req, "proj-1", ActionUpdate, nil)
		gotBool = nilDeps.AuthorizeScheduledDispatchAgentAuthoring(wDiscard, req)
		gotBool = nilDeps.AuthorizeAgentCreate(wDiscard, req, "proj-1")
		gotBool = nilDeps.AuthorizeScheduledMessageAuthoring(wDiscard, req, "proj-1", "", "a1", "")
		gotAgent, gotBool = nilDeps.AuthorizeScheduledExecAuthoring(wDiscard, req, "proj-1", nil)
		gotAgent, gotBool = nilDeps.AuthorizeScheduledExecAuthoringOpts(wDiscard, req, "proj-1", nil, "", true)
		gotPrevLive, gotBool = nilDeps.AuthorizeStoredExecTargetForUpdate(wDiscard, req, "proj-1", "a1")
		gotCeiling, gotBool = nilDeps.RevisionAuthorityCeiling(wDiscard, req, "proj-1", ActionCreate)
		gotBool = nilDeps.ValidateAndRejectScheduledPayload(wDiscard, req, "message", `{"message":"hi"}`)
		gotStampErr = nilDeps.StampSchedule(ctx, &sampleSchedAlloc)
		gotBool = nilDeps.WriteFixtureRootError(wDiscard, store.ErrNotFound)
		gotBool = deps.SessionCredentialAllowed(ctx)
		gotBool = nilDeps.SessionCredentialAllowed(ctx)
		gotBool = deps.ScheduleFireDetaches(sampleSchedAlloc, sampleEvtAlloc)
		gotBool = nilDeps.ScheduleFireDetaches(sampleSchedAlloc, sampleEvtAlloc)
		gotRunOutcome = nilDeps.RunScheduleNow(ctx, sampleSchedAlloc, sampleEvtAlloc, false)
	})
	srv.scheduler = nil
	assert.Equal(t, float64(0), allocs, "schedulerDeps forwarders and schedSvc() must be zero-alloc")
	_ = gotStore
	_ = gotCallers
	_ = gotEngine
	_ = gotNilEngine
	_ = gotCfg
	_ = gotNilExecOn
	_ = gotSvc
	_ = gotNilRev
	_ = gotAccess
	_ = gotOpts
	_ = gotLogger
	_ = gotInit
	_ = gotTplOK
	_ = gotTplMsg
	_ = gotAttr
	_ = gotReattr
	_ = gotAudit
	_ = gotMaxExec
	_ = gotQuotaErr
	_ = gotIsQuotaErr
	_ = gotBool
	_ = gotPrevLive
	_ = gotAgent
	_ = gotCeiling
	_ = gotStampErr
	_ = gotRunOutcome

	// F4 exemption: NewExecRevealer allocates a per-request revealer identically
	// to direct Server.newExecRevealer(ctx) — assert allocation count is unchanged.
	var (
		directRev *execRevealer
		depsRev   firepayload.Revealer
	)
	directAllocs := testing.AllocsPerRun(100, func() {
		directRev = srv.newExecRevealer(ctx)
	})
	depsAllocs := testing.AllocsPerRun(100, func() {
		depsRev = deps.NewExecRevealer(ctx)
	})
	assert.Equal(t, directAllocs, depsAllocs,
		"schedulerDeps.NewExecRevealer must not allocate more than Server.newExecRevealer")
	_ = directRev
	_ = depsRev

	// ExecSchedulesEnabled forwards directly to Server.execSchedulesEnabled (which
	// snapshots experiments); assert the forwarder itself adds zero allocations.
	var directExecOn, depsExecOn bool
	directExecAllocs := testing.AllocsPerRun(100, func() {
		directExecOn = srv.execSchedulesEnabled()
	})
	depsExecAllocs := testing.AllocsPerRun(100, func() {
		depsExecOn = deps.ExecSchedulesEnabled()
	})
	assert.Equal(t, directExecAllocs, depsExecAllocs,
		"schedulerDeps.ExecSchedulesEnabled must not allocate more than Server.execSchedulesEnabled")
	_ = directExecOn
	_ = depsExecOn
}

func TestSchedulerService_NilFailClosed(t *testing.T) {
	ctx := context.Background()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/proj-1/scheduled-events/evt-1/output", nil)

	// Zero-value service, nil deps, nil *Server, and uninitialized *Server (nil store)
	// must all fail closed with 503 Service Unavailable on both getScheduledEventOutput
	// and loadScheduledEventForProject.
	var zeroSvc schedulerService
	nilDepsSvc := newSchedulerService(nil)
	var nilSrv *Server
	uninitSrv := &Server{}

	// isAgentCaller and agentListFilter must fail closed on zero-value / nil-deps
	// service and distinguish agent vs user callers via Callers().
	assert.False(t, zeroSvc.IsAgentCaller(ctx))
	assert.False(t, nilDepsSvc.IsAgentCaller(ctx))
	devCtx := contextWithIdentity(ctx, &DevUser{id: "dev-1"})
	assert.False(t, uninitSrv.schedSvc().IsAgentCaller(devCtx))
	agentCtx := contextWithIdentity(ctx, &storedAgentIdentity{agent: &store.Agent{ID: "agent-1"}})
	assert.True(t, uninitSrv.schedSvc().IsAgentCaller(agentCtx))

	_, ok := zeroSvc.AgentListFilter(ctx)
	assert.False(t, ok)
	_, ok = nilDepsSvc.AgentListFilter(ctx)
	assert.False(t, ok)
	gotAgentID, ok := uninitSrv.schedSvc().AgentListFilter(devCtx)
	assert.True(t, ok)
	assert.Empty(t, gotAgentID)
	gotAgentID, ok = uninitSrv.schedSvc().AgentListFilter(agentCtx)
	assert.True(t, ok)
	assert.Equal(t, "agent-1", gotAgentID)
	emptyAgentCtx := contextWithIdentity(ctx, &storedAgentIdentity{agent: &store.Agent{ID: ""}})
	_, ok = uninitSrv.schedSvc().AgentListFilter(emptyAgentCtx)
	assert.False(t, ok)

	// visibleScheduledRows fails closed on zero-value / nil-deps service.
	vis, visCount := visibleScheduledRows(agentCtx, zeroSvc, "proj-1", []store.Schedule{{ID: "s1"}}, 1, scheduler.ScheduleRowView)
	assert.Empty(t, vis)
	assert.Zero(t, visCount)

	// Nil firepayload.Revealer in response builders must fail closed (redact exec) without panicking.
	execRaw := `{"agentId":"agent-1","command":["sh","-c","secret"],"timeoutSeconds":30}`
	wantRedacted := uninitSrv.noExecRevealer(ctx).PayloadFor(firepayload.ScheduledEventTypeExec, execRaw)
	scResp := buildScheduleResponse(nil, store.Schedule{ID: "s1", EventType: firepayload.ScheduledEventTypeExec, Payload: execRaw, CreatedBy: "u1"})
	assert.Equal(t, wantRedacted, scResp.Payload)
	assert.Empty(t, scResp.CreatedByName)
	assert.Empty(t, scResp.CreatedByType)
	evtResp := buildScheduledEventResponse(nil, store.ScheduledEvent{ID: "e1", EventType: firepayload.ScheduledEventTypeExec, Payload: execRaw}, nil)
	assert.Equal(t, wantRedacted, evtResp.Payload)
	assert.Len(t, scheduleResponses(nil, []store.Schedule{{ID: "s1", EventType: firepayload.ScheduledEventTypeExec, Payload: execRaw}}), 1)

	// Type-support and exec-cancel audit helpers fail closed on zero-value / nil-deps service.
	assert.False(t, zeroSvc.ScheduledEventTypeSupported(scheduledEventTypeExec))
	assert.False(t, nilDepsSvc.ScheduledEventTypeSupported(scheduledEventTypeExec))
	assert.True(t, zeroSvc.ScheduledEventTypeSupported("message"))
	assert.True(t, zeroSvc.ScheduledEventTypeSupported("dispatch_agent"))
	assert.Equal(t, "message, dispatch_agent", zeroSvc.SupportedScheduledEventTypes())
	zeroSvc.AuditScheduledExecCancel(ctx, store.ScheduledEvent{ID: "e1", ProjectID: "proj-1", EventType: scheduledEventTypeExec, Payload: "not-json"})

	// checkAgentReadScope denies an agent caller missing project:read and allows one with it.
	wNoScope := httptest.NewRecorder()
	noScopeReq := req.WithContext(agentCtx)
	assert.False(t, uninitSrv.schedSvc().CheckAgentReadScope(wNoScope, noScopeReq))
	assert.Equal(t, http.StatusForbidden, wNoScope.Code)

	for _, tc := range []struct {
		name string
		call func(w http.ResponseWriter, r *http.Request)
	}{
		{
			name: "handleScheduledEvents_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				zeroSvc.HandleScheduledEvents(w, r, "proj-1", "")
			},
		},
		{
			name: "handleScheduledEvents_nil_deps",
			call: func(w http.ResponseWriter, r *http.Request) {
				nilDepsSvc.HandleScheduledEvents(w, r, "proj-1", "")
			},
		},
		{
			name: "createScheduledEvent_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				zeroSvc.CreateScheduledEvent(w, r, "proj-1")
			},
		},
		{
			name: "createScheduledEvent_nil_store",
			call: func(w http.ResponseWriter, r *http.Request) {
				uninitSrv.schedSvc().CreateScheduledEvent(w, r, "proj-1")
			},
		},
		{
			name: "writeCreatedScheduledEvent_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				zeroSvc.WriteCreatedScheduledEvent(w, r, store.ScheduledEvent{ID: "evt-1"})
			},
		},
		{
			name: "writeCreatedScheduledEvent_nil_store",
			call: func(w http.ResponseWriter, r *http.Request) {
				uninitSrv.schedSvc().WriteCreatedScheduledEvent(w, r, store.ScheduledEvent{ID: "evt-1"})
			},
		},
		{
			name: "cancelScheduledEvent_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				zeroSvc.CancelScheduledEvent(w, r, "proj-1", "evt-1")
			},
		},
		{
			name: "cancelScheduledEvent_nil_store",
			call: func(w http.ResponseWriter, r *http.Request) {
				uninitSrv.schedSvc().CancelScheduledEvent(w, r, "proj-1", "evt-1")
			},
		},
		{
			name: "createScheduledExecEvent_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				zeroSvc.CreateScheduledExecEvent(w, r, "proj-1", &CreateScheduledEventRequest{})
			},
		},
		{
			name: "createScheduledExecEvent_nil_store",
			call: func(w http.ResponseWriter, r *http.Request) {
				uninitSrv.schedSvc().CreateScheduledExecEvent(w, r, "proj-1", &CreateScheduledEventRequest{})
			},
		},
		{
			name: "getScheduledEventOutput_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				zeroSvc.GetScheduledEventOutput(w, r, "proj-1", "evt-1")
			},
		},
		{
			name: "getScheduledEventOutput_nil_deps",
			call: func(w http.ResponseWriter, r *http.Request) {
				nilDepsSvc.GetScheduledEventOutput(w, r, "proj-1", "evt-1")
			},
		},
		{
			name: "getScheduledEventOutput_nil_server",
			call: func(w http.ResponseWriter, r *http.Request) {
				nilSrv.schedSvc().GetScheduledEventOutput(w, r, "proj-1", "evt-1")
			},
		},
		{
			name: "getScheduledEventOutput_uninitialized_server_nil_store",
			call: func(w http.ResponseWriter, r *http.Request) {
				uninitSrv.schedSvc().GetScheduledEventOutput(w, r, "proj-1", "evt-1")
			},
		},
		{
			name: "loadScheduledEventForProject_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				evt, ok := zeroSvc.LoadScheduledEventForProject(w, r, "proj-1", "evt-1")
				assert.Nil(t, evt)
				assert.False(t, ok)
			},
		},
		{
			name: "loadScheduledEventForProject_nil_deps",
			call: func(w http.ResponseWriter, r *http.Request) {
				evt, ok := nilDepsSvc.LoadScheduledEventForProject(w, r, "proj-1", "evt-1")
				assert.Nil(t, evt)
				assert.False(t, ok)
			},
		},
		{
			name: "loadScheduledEventForProject_nil_server",
			call: func(w http.ResponseWriter, r *http.Request) {
				evt, ok := nilSrv.schedSvc().LoadScheduledEventForProject(w, r, "proj-1", "evt-1")
				assert.Nil(t, evt)
				assert.False(t, ok)
			},
		},
		{
			name: "loadScheduledEventForProject_uninitialized_server_nil_store",
			call: func(w http.ResponseWriter, r *http.Request) {
				evt, ok := uninitSrv.schedSvc().LoadScheduledEventForProject(w, r, "proj-1", "evt-1")
				assert.Nil(t, evt)
				assert.False(t, ok)
			},
		},
		{
			name: "handleSchedules_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				zeroSvc.HandleSchedules(w, r, "proj-1", "")
			},
		},
		{
			name: "handleSchedules_nil_deps",
			call: func(w http.ResponseWriter, r *http.Request) {
				nilDepsSvc.HandleSchedules(w, r, "proj-1", "")
			},
		},
		{
			name: "loadScheduleForProject_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				sc, ok := zeroSvc.LoadScheduleForProject(w, r, "proj-1", "sched-1")
				assert.Nil(t, sc)
				assert.False(t, ok)
			},
		},
		{
			name: "loadScheduleForProject_nil_server",
			call: func(w http.ResponseWriter, r *http.Request) {
				sc, ok := nilSrv.schedSvc().LoadScheduleForProject(w, r, "proj-1", "sched-1")
				assert.Nil(t, sc)
				assert.False(t, ok)
			},
		},
		{
			name: "listScheduledEvents_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				zeroSvc.ListScheduledEvents(w, r, "proj-1")
			},
		},
		{
			name: "listScheduledEvents_nil_store",
			call: func(w http.ResponseWriter, r *http.Request) {
				uninitSrv.schedSvc().ListScheduledEvents(w, r, "proj-1")
			},
		},
		{
			name: "getScheduledEvent_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				zeroSvc.GetScheduledEvent(w, r, "proj-1", "evt-1")
			},
		},
		{
			name: "listSchedules_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				zeroSvc.ListSchedules(w, r, "proj-1")
			},
		},
		{
			name: "listSchedulesByTargetAgent_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				zeroSvc.ListSchedulesByTargetAgent(w, r, "proj-1", "", store.ScheduleFilter{}, "agent-1")
			},
		},
		{
			name: "getSchedule_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				zeroSvc.GetSchedule(w, r, "proj-1", "sched-1")
			},
		},
		{
			name: "getScheduleHistory_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				zeroSvc.GetScheduleHistory(w, r, "proj-1", "sched-1")
			},
		},
		{
			name: "createSchedule_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				zeroSvc.CreateSchedule(w, r, "proj-1")
			},
		},
		{
			name: "createSchedule_nil_store",
			call: func(w http.ResponseWriter, r *http.Request) {
				uninitSrv.schedSvc().CreateSchedule(w, r, "proj-1")
			},
		},
		{
			name: "createExecSchedule_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				zeroSvc.CreateExecSchedule(w, r, "proj-1", &CreateScheduleRequest{})
			},
		},
		{
			name: "prepareExecScheduleUpdate_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				p, enc, ok := zeroSvc.PrepareExecScheduleUpdate(w, r, "proj-1", &store.Schedule{}, "", "", &UpdateScheduleRequest{}, false)
				assert.Nil(t, p)
				assert.Empty(t, enc)
				assert.False(t, ok)
			},
		},
		{
			name: "updateSchedule_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				zeroSvc.UpdateSchedule(w, r, "proj-1", "sched-1")
			},
		},
		{
			name: "deleteSchedule_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				zeroSvc.DeleteSchedule(w, r, "proj-1", "sched-1", nil)
			},
		},
		{
			name: "pauseSchedule_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				zeroSvc.PauseSchedule(w, r, "proj-1", "sched-1", nil)
			},
		},
		{
			name: "resumeSchedule_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				zeroSvc.ResumeSchedule(w, r, "proj-1", "sched-1")
			},
		},
		{
			name: "runScheduleNow_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				zeroSvc.RunScheduleNow(w, r, "proj-1", "sched-1")
			},
		},
		{
			name: "runScheduleNow_nil_store",
			call: func(w http.ResponseWriter, r *http.Request) {
				uninitSrv.schedSvc().RunScheduleNow(w, r, "proj-1", "sched-1")
			},
		},
		{
			name: "checkScheduleFrequency_zero_value",
			call: func(w http.ResponseWriter, _ *http.Request) {
				assert.False(t, zeroSvc.CheckScheduleFrequency(w, "* * * * *"))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			tc.call(w, req)
			assert.Equal(t, http.StatusServiceUnavailable, w.Code, "expected fail-closed 503")
			var errResp ErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
			assert.Equal(t, ErrCodeUnavailable, errResp.Error.Code)
		})
	}

	// P2e lifecycle cascades must fail closed without panicking on zero-value
	// service, nil deps, nil *Server, and uninitialized *Server (nil store/logger).
	sampleSched := store.Schedule{
		ID:        "sched-1",
		ProjectID: "proj-1",
		EventType: firepayload.ScheduledEventTypeExec,
		Payload:   `{"agentId":"agent-1","command":["echo","hi"]}`,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
			InitiatorPrincipalID:    "agent-1",
			InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
			AttributionVersion:      1,
		},
	}
	sampleAgent := &store.Agent{ID: "agent-1", ProjectID: "proj-1", Slug: "worker"}
	discardLog := slog.New(slog.NewTextHandler(io.Discard, nil))

	for _, svc := range []schedulerService{zeroSvc, nilDepsSvc, nilSrv.schedSvc(), uninitSrv.schedSvc()} {
		gone, err := svc.ScheduleAuthorityGone(ctx, sampleSched)
		assert.False(t, gone)
		assert.ErrorIs(t, err, scheduler.ErrSchedulerStoreUnavailable)

		gone, err = svc.ScheduleTargetGone(ctx, sampleSched)
		assert.False(t, gone)
		assert.ErrorIs(t, err, scheduler.ErrSchedulerStoreUnavailable)

		assert.ErrorIs(t, svc.PauseScheduleWithReason(ctx, sampleSched, store.ScheduleStatusReasonCreatorDeleted), scheduler.ErrSchedulerStoreUnavailable)
		assert.False(t, svc.PauseScheduleIfAuthorityGone(ctx, sampleSched, discardLog))
		assert.False(t, svc.PauseScheduleIfAuthorityGone(ctx, sampleSched, nil))
		assert.False(t, svc.PauseScheduleIfTargetGone(ctx, sampleSched, discardLog))
		assert.False(t, svc.PauseScheduleIfTargetGone(ctx, sampleSched, nil))
		svc.PauseSchedulesAuthoredByAgent(ctx, sampleAgent)
		svc.PauseSchedulesTargetingAgent(ctx, sampleAgent)
		svc.PauseSchedulesAuthoredByUser(ctx, "user-1")
		svc.PauseSchedulesWithAuthority(ctx, "proj-1", store.ScheduleAuthorityPrincipal{Kind: store.DelegationPrincipalAgent, ID: "agent-1"}, nil)
		svc.PauseZonePrefixedSchedules(ctx)
	}
	assert.Zero(t, zeroSvc.ScheduleAuthorityPrincipal(sampleSched))
	assert.Zero(t, nilSrv.schedSvc().ScheduleAuthorityPrincipal(sampleSched))

	// Nil *Server forwarders must also fail closed without panicking.
	assert.False(t, nilSrv.pauseScheduleIfAuthorityGone(ctx, sampleSched, discardLog))
	assert.False(t, nilSrv.pauseScheduleIfTargetGone(ctx, sampleSched, discardLog))
	nilSrv.pauseSchedulesAuthoredByAgent(ctx, sampleAgent)
	nilSrv.pauseSchedulesTargetingAgent(ctx, sampleAgent)
	nilSrv.pauseSchedulesAuthoredByUser(ctx, "user-1")
	nilSrv.pauseZonePrefixedSchedules(ctx)

	// scheduleCreatorMayStop must fail closed on zero-value, nil-deps, nil-server,
	// and uninitialized-server (nil store) services.
	for _, svc := range []schedulerService{zeroSvc, nilDepsSvc, nilSrv.schedSvc(), uninitSrv.schedSvc()} {
		rev, ok := svc.ScheduleCreatorMayStop(req.WithContext(devCtx), "proj-1", "sched-1")
		assert.Zero(t, rev)
		assert.False(t, ok)
	}
}
