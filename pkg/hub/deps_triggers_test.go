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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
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
	assert.Equal(t, baseDeps{}, nilDeps.Callers())
	assert.Nil(t, nilDeps.RegisteredTriggerSourcePresetKinds(), "nil *Server RegisteredTriggerSourcePresetKinds() must return nil")
	assert.True(t, nilDeps.LookupTriggerPresetCatalog("github") == nil, "nil *Server LookupTriggerPresetCatalog() must return untyped nil")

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

	// Unset fields on a non-nil *Server must also return untyped nil (no typed nil).
	uninitSrv := &Server{}
	uninitDeps := triggerDeps{s: uninitSrv}
	assert.True(t, uninitDeps.Store() == nil, "unset Server.store must return untyped nil")
	assert.True(t, uninitDeps.Authz() == nil, "unset Server.authzService must return untyped nil")
	assert.Equal(t, baseDeps{}, uninitDeps.Callers())

	// Store() reads Server.store without snapshotting; verify distinct stores
	// without reassigning srv.store (check-hub-store-reassign).
	st1 := &hubstorefakes.HookStore{}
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
	var (
		gotStore      store.Store
		gotAuthz      triggerAuthz
		gotNilAuthz   triggerAuthz
		gotCallers    hubdeps.Callers
		gotSvc        triggerService
		gotBool       bool
		gotCatalogOut source.Presets
		gotNilKinds   []string
		gotCompiled   any
		gotCErr       *TriggerPresetCompileErrorView
		gotFound      bool
		gotResolveErr error
	)
	allocs := testing.AllocsPerRun(100, func() {
		gotStore = deps.Store()
		gotStore = nilDeps.Store()
		gotAuthz = deps.Authz()
		gotNilAuthz = nilDeps.Authz()
		gotNilAuthz = uninitDeps.Authz()
		gotCallers = deps.Callers()
		gotCallers = nilDeps.Callers()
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
		gotSvc = srv.triggerSvc()
	})
	srv.authzService = nil
	assert.Equal(t, float64(0), allocs, "triggerDeps zero-alloc forwarders and triggerSvc() must be zero-alloc")
	_ = gotStore
	_ = gotAuthz
	_ = gotNilAuthz
	_ = gotCallers
	_ = gotSvc
	_ = gotBool
	_ = gotCatalogOut
	_ = gotNilKinds
	_ = gotCompiled
	_ = gotCErr
	_ = gotFound
	_ = gotResolveErr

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
			tc.svc.handleListTriggerPresets(w, r)
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		})
		t.Run("compile_"+tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/api/v1/trigger-presets/compile", strings.NewReader(`{"preset":"github.pr_opened"}`))
			tc.svc.handleCompileTriggerPreset(w, r)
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
}
