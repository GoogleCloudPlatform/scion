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
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker"
)

func TestK8sOCIImageVolumes_Dispatch(t *testing.T) {
	const name = experiments.K8sOCIImageVolumes
	exp, ok := experiments.Default().Lookup(name)
	require.True(t, ok)
	require.False(t, exp.Default)
	require.Equal(t, []experiments.Layer{experiments.LayerServer}, exp.Layers)
	require.False(t, testAdminExperimentAllowed(name))
	for _, tc := range []struct {
		overrides string
		want      bool
	}{
		{"", false},
		{`{"overrides":{"` + name + `":true}}`, true},
		{`{"overrides":{"` + name + `":false}}`, false},
	} {
		d := dispatchExperimentsServer(t, tc.overrides).CreateAuthenticatedDispatcher()
		req, err := d.buildCreateRequest(t.Context(), hubDefaultsDispatchAgent(), "test")
		require.NoError(t, err)
		require.NotNil(t, req.Config)
		defaults := req.Config.HubAgentDefaults
		assert.Equal(t, tc.want, defaults != nil && slices.Contains(defaults.Experiments, name), tc.overrides)
		start := startHubAgentDefaults(d.hubAgentDefaults(), d.autoExposePortsDefault(), d.dispatchExperiments(), nil)
		assert.Equal(t, tc.want, start != nil && slices.Contains(start.Experiments, name), tc.overrides)
	}
}

func TestK8sOCIImageVolumes_Relay(t *testing.T) {
	for _, tc := range []struct {
		status     int
		code, flag string
		relay      bool
	}{
		{http.StatusPreconditionFailed, ErrCodeExperimentDisabled, experiments.K8sOCIImageVolumes, true},
		{http.StatusPreconditionFailed, ErrCodeExperimentDisabled, "unknown", false},
		{http.StatusBadRequest, api.LaunchCodeUnsupportedVolumeType, "", true},
	} {
		body, err := json.Marshal(map[string]any{"error": map[string]any{
			"code": tc.code, "message": "private broker message",
			"details": map[string]string{"experiment": tc.flag, "path": "private directory"},
		}})
		require.NoError(t, err)
		w := httptest.NewRecorder()
		got := relayBrokerRefusal(w, &brokerStatusError{StatusCode: tc.status, Body: string(body)})
		require.Equal(t, tc.relay, got, tc.code)
		assert.NotContains(t, w.Body.String(), "private")
		if got {
			assert.Equal(t, tc.status, w.Code)
			assert.Contains(t, w.Body.String(), tc.code)
			if tc.flag != "" {
				assert.Contains(t, w.Body.String(), tc.flag)
			}
		}
	}
}

func TestK8sOCIImageVolumes_Diagnostics(t *testing.T) {
	for _, tc := range []struct{ code, reason, want string }{
		{api.LaunchCodeContainerConfig, api.ImageVolumeRejected, "admission"},
		{api.LaunchCodeVolumeMountFailed, api.ImageVolumePullFailed, "imagePullSecrets"},
		{api.LaunchCodeVolumeMountFailed, api.ImageVolumeMountFailed, "node runtime"},
		{api.LaunchCodeVolumeMountFailed, api.ImageVolumeRejected, ""},
		{api.LaunchCodeContainerConfig, "unknown", ""},
	} {
		body, err := json.Marshal(map[string]any{"error": map[string]any{
			"code": tc.code, "message": "private response",
			"details": map[string]string{api.BrokerErrDetailReason: tc.reason, "source": "private registry"},
		}})
		require.NoError(t, err)
		w := httptest.NewRecorder()
		relayed := relayBrokerRefusal(w, &brokerStatusError{StatusCode: http.StatusUnprocessableEntity, Body: string(body)})
		require.Equal(t, tc.want != "", relayed, tc.reason)
		assert.NotContains(t, w.Body.String(), "private")
		if relayed {
			assert.Equal(t, http.StatusUnprocessableEntity, w.Code)
			assert.Contains(t, w.Body.String(), tc.reason)
			assert.Contains(t, w.Body.String(), tc.want)
		}
	}
}

// The NFS home experiment is registered as a server-layer experiment, on
// by default.
func TestK8sNFSHomeExperiment_Registered(t *testing.T) {
	exp, ok := experiments.Default().Lookup(experiments.K8sNFSHome)
	if !ok {
		t.Fatalf("%s is not registered", experiments.K8sNFSHome)
	}
	if !exp.Default {
		t.Error("the experiment must be on by default")
	}
	if !exp.HasLayer(experiments.LayerServer) || exp.HasLayer(experiments.LayerWeb) {
		t.Errorf("layers = %v, want server only", exp.Layers)
	}
	if !slices.Contains(dispatchExperimentNames, experiments.K8sNFSHome) {
		t.Error("the experiment must be sent with dispatches")
	}
}

// hub.agent_plugins is a server-layer experiment, on by default, sent with
// dispatches so the broker can gate plugin staging and restore.
func TestAgentPluginsExperiment_Dispatched(t *testing.T) {
	exp, ok := experiments.Default().Lookup(experiments.AgentPlugins)
	if !ok {
		t.Fatalf("%s is not registered", experiments.AgentPlugins)
	}
	if !exp.Default || !exp.HasLayer(experiments.LayerServer) || exp.HasLayer(experiments.LayerWeb) {
		t.Errorf("experiment = %+v, want default on, server layer only", exp)
	}

	on := dispatchExperimentsServer(t, `{"overrides":{"hub.agent_plugins":true}}`)
	if got := on.dispatchExperiments(); !slices.Contains(got, experiments.AgentPlugins) {
		t.Errorf("on: dispatch experiments = %v, want %s", got, experiments.AgentPlugins)
	}
	off := dispatchExperimentsServer(t, `{"overrides":{"hub.agent_plugins":false}}`)
	if got := off.dispatchExperiments(); slices.Contains(got, experiments.AgentPlugins) {
		t.Errorf("off: dispatch experiments = %v include %s", got, experiments.AgentPlugins)
	}
}

// hub.cloudrun_native_identity is a server-layer experiment, off by default,
// and the hub puts it in HubAgentDefaults.Experiments only while it is on.
func TestCloudRunNativeIdentityExperiment_Dispatched(t *testing.T) {
	exp, ok := experiments.Default().Lookup(experiments.CloudRunNativeIdentity)
	if !ok {
		t.Fatalf("%s is not registered", experiments.CloudRunNativeIdentity)
	}
	if exp.Default || !exp.HasLayer(experiments.LayerServer) || exp.HasLayer(experiments.LayerWeb) {
		t.Errorf("experiment = %+v, want default off, server layer only", exp)
	}

	on := dispatchExperimentsServer(t, `{"overrides":{"hub.cloudrun_native_identity":true}}`)
	if got := on.dispatchExperiments(); !slices.Contains(got, experiments.CloudRunNativeIdentity) {
		t.Errorf("on: dispatch experiments = %v, want %s", got, experiments.CloudRunNativeIdentity)
	}
	d := on.CreateAuthenticatedDispatcher()
	start := startHubAgentDefaults(d.hubAgentDefaults(), d.autoExposePortsDefault(), d.dispatchExperiments(), nil)
	if start == nil || !slices.Contains(start.Experiments, experiments.CloudRunNativeIdentity) {
		t.Errorf("on: start dispatch defaults = %+v, want %s", start, experiments.CloudRunNativeIdentity)
	}

	off := dispatchExperimentsServer(t, `{"overrides":{"hub.k8s_nfs_home":true,"web.decisions":false}}`)
	if got := off.dispatchExperiments(); slices.Contains(got, experiments.CloudRunNativeIdentity) {
		t.Errorf("off: dispatch experiments = %v include %s", got, experiments.CloudRunNativeIdentity)
	}
	d = off.CreateAuthenticatedDispatcher()
	start = startHubAgentDefaults(d.hubAgentDefaults(), d.autoExposePortsDefault(), d.dispatchExperiments(), nil)
	if start != nil && slices.Contains(start.Experiments, experiments.CloudRunNativeIdentity) {
		t.Errorf("off: start dispatch defaults = %+v include %s", start, experiments.CloudRunNativeIdentity)
	}
}

// web.decisions is in HubAgentDefaults.Experiments only while it is on,
// so the broker can apply the scion-messaging skill gates
// (ptone/scion#7830, ptone/scion#8223).
func TestDecisionsExperiment_OnWire(t *testing.T) {
	on := dispatchExperimentsServer(t, `{"overrides":{"web.decisions":true}}`)
	if got := on.dispatchExperiments(); !slices.Contains(got, experiments.Decisions) {
		t.Errorf("on: dispatch experiments = %v, want %s", got, experiments.Decisions)
	}
	d := on.CreateAuthenticatedDispatcher()
	req, err := d.buildCreateRequest(context.Background(), hubDefaultsDispatchAgent(), "test")
	if err != nil {
		t.Fatalf("buildCreateRequest: %v", err)
	}
	if req.Config == nil || req.Config.HubAgentDefaults == nil || !slices.Contains(req.Config.HubAgentDefaults.Experiments, experiments.Decisions) {
		t.Errorf("on: create dispatch does not carry %s: %+v", experiments.Decisions, req.Config)
	}
	off := dispatchExperimentsServer(t, `{"overrides":{"hub.k8s_nfs_home":true,"web.decisions":false}}`)
	if got := off.dispatchExperiments(); slices.Contains(got, experiments.Decisions) {
		t.Errorf("off: dispatch experiments = %v include %s", got, experiments.Decisions)
	}
}

func dispatchExperimentsServer(t *testing.T, raw string) *Server {
	t.Helper()
	fakeStore := newFakeHubSettingStore()
	if raw != "" {
		fakeStore.seed("experiments", json.RawMessage(raw))
	}
	ops := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	if _, err := ops.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	srv := &Server{store: createTestStore(t), maintenance: NewMaintenanceState(false, "")}
	srv.SetOperationalSettings(ops)
	return srv
}

// Create, start and restart dispatches carry the experiment only while it is
// enabled, and an admin toggle applies to the next dispatch.
func TestDispatch_Experiments_OnWire(t *testing.T) {
	srv := dispatchExperimentsServer(t, `{"overrides":{"hub.k8s_nfs_home":true,"hub.agent_plugins":false,"broker.layout_repair":false,"web.decisions":false,"hub.code_span_mentions":false,"hub.agent_secrets":false,"hub.system_one":false}}`)
	d := srv.CreateAuthenticatedDispatcher()
	if d.dispatchExperimentsProvider == nil {
		t.Fatal("CreateAuthenticatedDispatcher did not install the dispatch experiments provider")
	}
	req, err := d.buildCreateRequest(context.Background(), hubDefaultsDispatchAgent(), "test")
	if err != nil {
		t.Fatalf("buildCreateRequest: %v", err)
	}
	if req.Config == nil || req.Config.HubAgentDefaults == nil ||
		!slices.Equal(req.Config.HubAgentDefaults.Experiments, []string{experiments.K8sNFSHome}) {
		t.Fatalf("create dispatch: want experiments [%s], got %+v", experiments.K8sNFSHome, req.Config)
	}
	start := startHubAgentDefaults(d.hubAgentDefaults(), d.autoExposePortsDefault(), d.dispatchExperiments(), nil)
	if start == nil || !slices.Equal(start.Experiments, []string{experiments.K8sNFSHome}) {
		t.Fatalf("start dispatch: want experiments [%s], got %+v", experiments.K8sNFSHome, start)
	}

	// The broker decodes the same names.
	blob, err := json.Marshal(req.Config)
	if err != nil {
		t.Fatal(err)
	}
	var got runtimebroker.CreateAgentConfig
	if err := json.Unmarshal(blob, &got); err != nil {
		t.Fatal(err)
	}
	if !got.HubAgentDefaults.ExperimentEnabled(experiments.K8sNFSHome) {
		t.Errorf("broker side does not see the experiment in %s", blob)
	}

	// A fresh hub with no overrides dispatches exactly the default-on
	// dispatch experiments (ptone/scion#9486).
	fresh := dispatchExperimentsServer(t, "")
	d = fresh.CreateAuthenticatedDispatcher()
	wantFresh := []string{experiments.K8sNFSHome, experiments.AgentPlugins, experiments.BrokerLayoutRepair, experiments.Decisions, experiments.CodeSpanMentions, experiments.AgentSecrets, experiments.SystemOne}
	if got := d.dispatchExperiments(); !slices.Equal(got, wantFresh) {
		t.Errorf("fresh hub defaults: want %v, got %v", wantFresh, got)
	}

	off := dispatchExperimentsServer(t, `{"overrides":{"hub.k8s_nfs_home":false,"hub.agent_plugins":false,"broker.layout_repair":false,"web.decisions":false,"hub.code_span_mentions":false,"hub.agent_secrets":false,"hub.system_one":false}}`)
	d = off.CreateAuthenticatedDispatcher()
	if got := d.dispatchExperiments(); got != nil {
		t.Errorf("all off: want no experiments, got %v", got)
	}
	if got := startHubAgentDefaults(d.hubAgentDefaults(), nil, d.dispatchExperiments(), nil); got != nil {
		t.Errorf("off: start dispatch must omit the defaults, got %+v", got)
	}
}

// Start and restart dispatches carry the enabled experiment, and an admin
// toggle applies to the next dispatch.
func TestDispatch_Experiments_OnStartAndRestart(t *testing.T) {
	ctx := context.Background()
	d, client, ag := autoExposeDispatchFixture(t)
	enabled := []string{experiments.K8sNFSHome}
	d.SetDispatchExperimentsProvider(func() []string { return enabled })

	require.NoError(t, d.DispatchAgentStart(ctx, ag, "", false))
	require.NotNil(t, client.lastStartExtras.HubAgentDefaults)
	assert.Equal(t, []string{experiments.K8sNFSHome}, client.lastStartExtras.HubAgentDefaults.Experiments)

	require.NoError(t, d.DispatchAgentRestart(ctx, ag))
	require.NotNil(t, client.lastRestartExtras.HubAgentDefaults)
	assert.Equal(t, []string{experiments.K8sNFSHome}, client.lastRestartExtras.HubAgentDefaults.Experiments)

	enabled = nil
	require.NoError(t, d.DispatchAgentStart(ctx, ag, "", false))
	assert.Nil(t, client.lastStartExtras.HubAgentDefaults, "nothing is sent once the experiment is off")
	require.NoError(t, d.DispatchAgentRestart(ctx, ag))
	assert.Nil(t, client.lastRestartExtras.HubAgentDefaults)
}

// server.home_storage and server.shared_dir_storage are settings-file
// (Layer-0) keys: a DB-mode PUT that sets them is rejected with 422, naming
// the key, and nothing is stored.
func TestPutServerConfigDB_StorageBlocksAreLayer0(t *testing.T) {
	for body, key := range map[string]string{
		`{"server": {"home_storage": {"backend": "nfs"}}}`:       "server.home_storage",
		`{"server": {"shared_dir_storage": {"backend": "nfs"}}}`: "server.shared_dir_storage",
	} {
		t.Run(key, func(t *testing.T) {
			srv, _, ops := newTestDBServer(t)
			rr := httptest.NewRecorder()
			srv.handlePutServerConfigDB(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", body), ops)
			assert.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
			assert.Contains(t, rr.Body.String(), key)
			assert.Contains(t, rr.Body.String(), "layer0_rejected")
		})
	}
}
