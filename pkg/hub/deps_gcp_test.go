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

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubGCPIAMAdminForDepsTest struct{}

func (*stubGCPIAMAdminForDepsTest) CreateServiceAccount(context.Context, string, string, string, string) (string, string, error) {
	return "", "", nil
}

func (*stubGCPIAMAdminForDepsTest) DeleteServiceAccount(context.Context, string) error {
	return nil
}

func (*stubGCPIAMAdminForDepsTest) SetIAMPolicy(context.Context, string, string, string) error {
	return nil
}

func (*stubGCPIAMAdminForDepsTest) AddRoleMembers(context.Context, string, string, []string) error {
	return nil
}

func (*stubGCPIAMAdminForDepsTest) RoleMembers(context.Context, string, string) ([]string, error) {
	return nil, nil
}

func TestGCPDeps_LiveAdapterAndZeroAllocs(t *testing.T) {
	srv := &Server{}
	deps := gcpDeps{s: srv}

	// Nil *Server and unset fields must return untyped nil interfaces (never typed nil)
	// and zero-value config.
	nilDeps := gcpDeps{s: nil}
	assert.True(t, nilDeps.Store() == nil, "nil *Server Store() must be untyped nil")
	assert.True(t, nilDeps.IAMAdmin() == nil, "nil *Server IAMAdmin() must be untyped nil")
	assert.Equal(t, GCPConfig{}, nilDeps.Config())

	assert.True(t, deps.Store() == nil, "unset Server.store must return untyped nil")
	assert.True(t, deps.IAMAdmin() == nil, "unset Server.gcpIAMAdmin must return untyped nil")
	assert.Equal(t, GCPConfig{}, deps.Config())

	// Store() reads Server.store without snapshotting; verify distinct stores
	// without reassigning srv.store (check-hub-store-reassign).
	st1 := &hubstorefakes.HookStore{}
	st2 := &hubstorefakes.HookStore{}
	assert.Same(t, st1, gcpDeps{s: &Server{store: st1}}.Store())
	assert.Same(t, st2, gcpDeps{s: &Server{store: st2}}.Store())

	// Live read-after-set: mutating *Server fields after constructing deps is
	// observed immediately without snapshotting.
	admin1 := &stubGCPIAMAdminForDepsTest{}
	admin2 := &stubGCPIAMAdminForDepsTest{}
	srv.SetGCPServiceAccountAdmin(admin1)
	assert.Same(t, admin1, deps.IAMAdmin())
	srv.SetGCPServiceAccountAdmin(admin2)
	assert.Same(t, admin2, deps.IAMAdmin())
	srv.SetGCPServiceAccountAdmin(nil)
	assert.True(t, deps.IAMAdmin() == nil, "clearing gcpIAMAdmin must return untyped nil")
	srv.SetGCPServiceAccountAdmin(admin1)

	srv.config.GCPProjectID = "proj-one"
	srv.config.GCPMintCapGlobal = 42
	srv.config.GCPMintCapPerProject = 7
	assert.Equal(t, GCPConfig{
		GCPProjectID:         "proj-one",
		GCPMintCapGlobal:     42,
		GCPMintCapPerProject: 7,
	}, deps.Config())

	srv.config.GCPProjectID = "proj-two"
	srv.config.GCPMintCapGlobal = 100
	srv.config.GCPMintCapPerProject = 15
	assert.Equal(t, GCPConfig{
		GCPProjectID:         "proj-two",
		GCPMintCapGlobal:     100,
		GCPMintCapPerProject: 15,
	}, deps.Config())

	// F4: zero allocations on gcpDeps getters and (*Server).gcpSvc().
	var (
		gotStore store.Store
		gotAdmin GCPServiceAccountAdmin
		gotCfg   GCPConfig
		gotSvc   gcpService
	)
	allocs := testing.AllocsPerRun(100, func() {
		gotStore = deps.Store()
		gotAdmin = deps.IAMAdmin()
		gotCfg = deps.Config()
		gotSvc = srv.gcpSvc()
	})
	assert.Equal(t, float64(0), allocs, "gcpDeps forwarders and gcpSvc() must be zero-alloc")
	_ = gotStore
	_ = gotAdmin
	_ = gotCfg
	_ = gotSvc
}

func TestGCPService_NilFailClosed(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/gcp-quota", nil)

	// Positive control: a properly configured server with a store returns 200 OK
	// with minting_configured=false when IAMAdmin is unset.
	ctrlSrv := &Server{
		store: &hubstorefakes.HookStore{},
		config: ServerConfig{
			GCPProjectID:         "ctrl-proj",
			GCPMintCapGlobal:     25,
			GCPMintCapPerProject: 5,
		},
	}
	wCtrl := httptest.NewRecorder()
	ctrlSrv.handleAdminGCPQuota(wCtrl, req)
	require.Equal(t, http.StatusOK, wCtrl.Code, "positive control must return 200 OK")

	var ctrlResp GCPQuotaResponse
	require.NoError(t, json.Unmarshal(wCtrl.Body.Bytes(), &ctrlResp))
	assert.False(t, ctrlResp.MintingConfigured)
	assert.Equal(t, "ctrl-proj", ctrlResp.GCPProjectID)
	assert.Equal(t, 25, ctrlResp.GlobalCap)
	assert.Equal(t, 5, ctrlResp.PerProjectCap)

	// Method-not-allowed check still holds for non-GET on initialized server.
	wMethod := httptest.NewRecorder()
	ctrlSrv.handleAdminGCPQuota(wMethod, httptest.NewRequest(http.MethodPost, "/api/v1/admin/gcp-quota", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, wMethod.Code)

	// Nil receiver, nil deps, nil *Server, and uninitialized *Server (nil store)
	// must all fail closed with 503 Service Unavailable.
	nilDepsSvc := newGCPService(nil)
	var nilSrv *Server
	uninitSrv := &Server{}

	for _, tc := range []struct {
		name string
		call func(w http.ResponseWriter, r *http.Request)
	}{
		{
			name: "nil_receiver",
			call: func(w http.ResponseWriter, r *http.Request) {
				(*gcpService)(nil).handleAdminGCPQuota(w, r)
			},
		},
		{
			name: "nil_deps",
			call: func(w http.ResponseWriter, r *http.Request) {
				nilDepsSvc.handleAdminGCPQuota(w, r)
			},
		},
		{
			name: "nil_server_forwarder",
			call: func(w http.ResponseWriter, r *http.Request) {
				nilSrv.handleAdminGCPQuota(w, r)
			},
		},
		{
			name: "uninitialized_server_nil_store",
			call: func(w http.ResponseWriter, r *http.Request) {
				uninitSrv.handleAdminGCPQuota(w, r)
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
