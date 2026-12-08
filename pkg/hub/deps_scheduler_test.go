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
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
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

	// Unset fields on a non-nil *Server must also return untyped nil / fail closed.
	uninitSrv := &Server{}
	uninitDeps := schedulerDeps{s: uninitSrv}
	assert.True(t, uninitDeps.Store() == nil, "unset Server.store must return untyped nil")
	assert.Equal(t, baseDeps{}, uninitDeps.Callers())
	uninitRev := uninitDeps.NewExecRevealer(ctx)
	require.NotNil(t, uninitRev, "nil-store Server NewExecRevealer must return non-nil fail-closed revealer")
	assert.False(t, uninitRev.Reveals("agent-1"))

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

	// F4: zero allocations on schedulerDeps zero-alloc forwarders and (*Server).schedSvc().
	var (
		gotStore   store.Store
		gotCallers hubdeps.Callers
		gotSvc     schedulerService
		gotNilRev  schedulerExecRevealer
	)
	allocs := testing.AllocsPerRun(100, func() {
		gotStore = deps.Store()
		gotCallers = deps.Callers()
		gotSvc = srv.schedSvc()
		gotNilRev = nilDeps.NewExecRevealer(ctx)
	})
	assert.Equal(t, float64(0), allocs, "schedulerDeps forwarders and schedSvc() must be zero-alloc")
	_ = gotStore
	_ = gotCallers
	_ = gotSvc
	_ = gotNilRev

	// F4 exemption: NewExecRevealer allocates a per-request revealer identically
	// to direct Server.newExecRevealer(ctx) — assert allocation count is unchanged.
	var (
		directRev *execRevealer
		depsRev   schedulerExecRevealer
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

	// isAgentCaller must fail closed on zero-value / nil-deps service and
	// distinguish agent vs user callers via Callers().
	assert.False(t, zeroSvc.isAgentCaller(ctx))
	assert.False(t, nilDepsSvc.isAgentCaller(ctx))
	assert.False(t, uninitSrv.schedSvc().isAgentCaller(contextWithIdentity(ctx, &DevUser{id: "dev-1"})))
	agentCtx := contextWithIdentity(ctx, &storedAgentIdentity{agent: &store.Agent{ID: "agent-1"}})
	assert.True(t, uninitSrv.schedSvc().isAgentCaller(agentCtx))

	for _, tc := range []struct {
		name string
		call func(w http.ResponseWriter, r *http.Request)
	}{
		{
			name: "getScheduledEventOutput_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				zeroSvc.getScheduledEventOutput(w, r, "proj-1", "evt-1")
			},
		},
		{
			name: "getScheduledEventOutput_nil_deps",
			call: func(w http.ResponseWriter, r *http.Request) {
				nilDepsSvc.getScheduledEventOutput(w, r, "proj-1", "evt-1")
			},
		},
		{
			name: "getScheduledEventOutput_nil_server_forwarder",
			call: func(w http.ResponseWriter, r *http.Request) {
				nilSrv.getScheduledEventOutput(w, r, "proj-1", "evt-1")
			},
		},
		{
			name: "getScheduledEventOutput_uninitialized_server_nil_store",
			call: func(w http.ResponseWriter, r *http.Request) {
				uninitSrv.getScheduledEventOutput(w, r, "proj-1", "evt-1")
			},
		},
		{
			name: "loadScheduledEventForProject_zero_value",
			call: func(w http.ResponseWriter, r *http.Request) {
				evt, ok := zeroSvc.loadScheduledEventForProject(w, r, "proj-1", "evt-1")
				assert.Nil(t, evt)
				assert.False(t, ok)
			},
		},
		{
			name: "loadScheduledEventForProject_nil_deps",
			call: func(w http.ResponseWriter, r *http.Request) {
				evt, ok := nilDepsSvc.loadScheduledEventForProject(w, r, "proj-1", "evt-1")
				assert.Nil(t, evt)
				assert.False(t, ok)
			},
		},
		{
			name: "loadScheduledEventForProject_nil_server_forwarder",
			call: func(w http.ResponseWriter, r *http.Request) {
				evt, ok := nilSrv.loadScheduledEventForProject(w, r, "proj-1", "evt-1")
				assert.Nil(t, evt)
				assert.False(t, ok)
			},
		},
		{
			name: "loadScheduledEventForProject_uninitialized_server_nil_store",
			call: func(w http.ResponseWriter, r *http.Request) {
				evt, ok := uninitSrv.loadScheduledEventForProject(w, r, "proj-1", "evt-1")
				assert.Nil(t, evt)
				assert.False(t, ok)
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
}
