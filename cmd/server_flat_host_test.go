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

package cmd

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/brokercredentials"
	"github.com/GoogleCloudPlatform/scion/pkg/brokerhost"
	"github.com/GoogleCloudPlatform/scion/pkg/brokeridentity"
	"github.com/GoogleCloudPlatform/scion/pkg/brokerownership"
	"github.com/GoogleCloudPlatform/scion/pkg/brokerregistration"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
)

func TestFlatHostMode_SimulatedRemoteTakesRemotePath(t *testing.T) {
	origHub, origSim := enableHub, simulateRemoteBroker
	t.Cleanup(func() { enableHub, simulateRemoteBroker = origHub, origSim })
	s := newTestStore(t)
	cfg := &config.GlobalConfig{RuntimeBroker: config.RuntimeBrokerConfig{Enabled: true}}

	enableHub, simulateRemoteBroker = true, false
	assert.Equal(t, brokerhost.ModeColocated, flatHostMode(cfg, s))
	enableHub, simulateRemoteBroker = true, true
	assert.Equal(t, brokerhost.ModeRemote, flatHostMode(cfg, s), "--simulate-remote-broker takes the remote path even with a Hub in the process")
	enableHub, simulateRemoteBroker = false, false
	assert.Equal(t, brokerhost.ModeRemote, flatHostMode(cfg, s))
}

// selfReadHub answers GET /api/v1/runtime-brokers/{id} with the row it is
// told to return and records the requests.
type selfReadHub struct {
	*httptest.Server
	mu       sync.Mutex
	target   *api.RuntimeTargetDescriptor
	requests int
}

func newSelfReadHub(t *testing.T, target *api.RuntimeTargetDescriptor) *selfReadHub {
	t.Helper()
	h := &selfReadHub{target: target}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := strings.CutPrefix(r.URL.Path, "/api/v1/runtime-brokers/")
		if !ok || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		h.mu.Lock()
		h.requests++
		row := map[string]any{"id": id, "name": "example-remote"}
		if h.target != nil {
			row["runtimeTarget"] = h.target
		}
		h.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(row)
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *selfReadHub) setTarget(target *api.RuntimeTargetDescriptor) {
	h.mu.Lock()
	h.target = target
	h.mu.Unlock()
}

func fakeScopeProber(daemonID string) brokerhost.ScopeProber {
	return func(context.Context, config.V1RuntimeBrokerInstanceConfig, runtime.Runtime) (brokeridentity.ExecutionScope, error) {
		return brokeridentity.ExecutionScope{Type: "docker", Docker: &brokeridentity.DockerScope{DaemonID: daemonID}}, nil
	}
}

// newRemoteTestHost builds a remote-mode host for one instance with the
// production remote activator.
func newRemoteTestHost(t *testing.T, globalDir string, inst config.V1RuntimeBrokerInstanceConfig) (*brokerhost.Host, *[]string) {
	t.Helper()
	var built []string
	h, err := brokerhost.New(brokerhost.Config{
		GlobalDir:  globalDir,
		Instances:  []config.V1RuntimeBrokerInstanceConfig{inst},
		Mode:       brokerhost.ModeRemote,
		NewRuntime: newFlatInstanceRuntime,
		ProbeScope: fakeScopeProber("daemon-1"),
		Activator:  &remoteFlatActivator{globalDir: globalDir},
		BuildServer: func(ic brokerhost.InstanceContext) (*runtimebroker.Server, error) {
			built = append(built, ic.Instance.Key)
			cfg := runtimebroker.DefaultServerConfig()
			cfg.BrokerID = ic.Identity.RuntimeBrokerID
			cfg.StateDir = filepath.Join(globalDir, "state", ic.Identity.RuntimeBrokerID)
			cfg.FlatInstance = &runtimebroker.FlatInstanceConfig{Identity: ic.Identity, Instance: ic.Instance,
				RemoteCredentials: ic.Activation.RemoteCredentials}
			return runtimebroker.New(cfg, ic.Manager, ic.Runtime, config.RuntimeBuildRecord{}), nil
		},
	})
	require.NoError(t, err)
	return h, &built
}

// TestFlatRemoteActivation_BindingCheckedOnEveryStart: a remote (or
// simulated-remote) instance activates only with its instance-scoped
// credentials after the self-read binding check, on every start; saved
// credentials never skip it, and legacy credentials are never used.
func TestFlatRemoteActivation_BindingCheckedOnEveryStart(t *testing.T) {
	ctx := context.Background()
	globalDir := t.TempDir()
	inst := config.V1RuntimeBrokerInstanceConfig{Key: "remote-docker", Name: "example-remote",
		RuntimeTarget: &config.V1RuntimeTargetConfig{Type: "docker"}}
	id, err := brokeridentity.LoadOrCreate(brokeridentity.InstanceDir(globalDir, inst.Key), inst.Key, "docker",
		brokeridentity.ExecutionScope{Type: "docker", Docker: &brokeridentity.DockerScope{DaemonID: "daemon-1"}}, nil)
	require.NoError(t, err)
	hub := newSelfReadHub(t, &id.RuntimeTarget)
	secret := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

	// Legacy credentials for this Runtime Broker ID are present in both
	// legacy locations; with no instance credentials the instance is not
	// registered.
	legacy := &brokercredentials.BrokerCredentials{Name: "hub", BrokerID: id.RuntimeBrokerID, SecretKey: secret, HubEndpoint: hub.URL}
	require.NoError(t, brokercredentials.NewMultiStore(filepath.Join(globalDir, "hub-credentials")).Save(legacy))
	legacyJSON, err := json.Marshal(legacy)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, brokercredentials.DefaultFileName), legacyJSON, brokercredentials.FileMode))
	h, built := newRemoteTestHost(t, globalDir, inst)
	require.NoError(t, h.Prepare(ctx))
	st := h.Status()[0]
	assert.Equal(t, brokerhost.StateRefused, st.State)
	assert.Contains(t, st.Error, api.ErrCodeFlatRuntimeBrokerNotRegistered)
	assert.Empty(t, *built)
	assert.Zero(t, hub.requests, "no Hub request without instance credentials")

	// Instance credentials saved by the registration: the binding is read
	// and checked at each start.
	require.NoError(t, brokercredentials.NewMultiStore(brokerregistration.InstanceCredentialsDir(globalDir, inst.Key)).Save(
		&brokercredentials.BrokerCredentials{Name: "hub", BrokerID: id.RuntimeBrokerID, SecretKey: secret, HubEndpoint: hub.URL, AuthMode: brokercredentials.AuthModeHMAC}))
	h, built = newRemoteTestHost(t, globalDir, inst)
	require.NoError(t, h.Prepare(ctx))
	require.Equal(t, brokerhost.StateActive, h.Status()[0].State)
	assert.Equal(t, []string{inst.Key}, *built)
	active := h.Active()
	require.Len(t, active, 1)
	require.Len(t, active[0].Context.Activation.RemoteCredentials, 1)
	assert.Equal(t, 1, hub.requests)

	// The next start against a Hub that no longer acknowledges the binding
	// is refused, although the credentials are saved.
	hub.setTarget(nil)
	h, built = newRemoteTestHost(t, globalDir, inst)
	require.NoError(t, h.Prepare(ctx))
	st = h.Status()[0]
	assert.Equal(t, brokerhost.StateRefused, st.State)
	assert.Contains(t, st.Error, api.ErrCodeRuntimeTargetAckMissing)
	assert.Empty(t, *built, "not activated: no Runtime Broker server")
	assert.Equal(t, 2, hub.requests, "every start reads the binding")

	// A different binding is refused the same way.
	hub.setTarget(&api.RuntimeTargetDescriptor{ID: "another-target", Type: "docker"})
	h, _ = newRemoteTestHost(t, globalDir, inst)
	require.NoError(t, h.Prepare(ctx))
	assert.Contains(t, h.Status()[0].Error, api.ErrCodeRuntimeTargetBindingConflict)
}

// registrationHub is a capable fake Hub for 'broker register --instance'.
type registrationHub struct {
	*httptest.Server
	mu     sync.Mutex
	bodies map[string]map[string]any
	auth   map[string]string
}

func newRegistrationHub(t *testing.T) *registrationHub {
	t.Helper()
	h := &registrationHub{bodies: map[string]map[string]any{}, auth: map[string]string{}}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		h.mu.Lock()
		h.bodies[r.URL.Path] = body
		h.auth[r.URL.Path] = r.Header.Get("Authorization")
		h.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/brokers":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"brokerId": body["brokerId"], "joinToken": "scion_join_t",
				"expiresAt": "2026-10-09T05:00:00Z", "runtimeTarget": body["runtimeTarget"]})
		case "/api/v1/brokers/join":
			_ = json.NewEncoder(w).Encode(map[string]any{"brokerId": body["brokerId"],
				"secretKey":   base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")),
				"hubEndpoint": "http://" + r.Host, "runtimeTarget": body["runtimeTarget"]})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(h.Close)
	return h
}

func setupRegisterInstanceTest(t *testing.T, hubURL string) string {
	t.Helper()
	isolateJoinEnv(t)
	_, globalDir := brokerTestHome(t)
	t.Setenv("SCION_HUB_ENDPOINT", hubURL)
	t.Setenv("SCION_DEV_TOKEN", joinTestDevToken)
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(
		"schema_version: \"1\"\nserver:\n  broker:\n    enabled: true\n    instances:\n      - key: remote-docker\n        name: example-remote\n        runtime_target:\n          type: docker\n          display_name: Remote Docker\n"), 0o644))
	origProber, origInstance := flatScopeProber, brokerRegisterInstance
	t.Cleanup(func() { flatScopeProber, brokerRegisterInstance = origProber, origInstance })
	flatScopeProber = fakeScopeProber("daemon-1")
	brokerRegisterCmd.SetContext(context.Background())
	return globalDir
}

func TestBrokerRegisterInstance_RegistersAndSavesInstanceCredentials(t *testing.T) {
	hub := newRegistrationHub(t)
	globalDir := setupRegisterInstanceTest(t, hub.URL)
	brokerRegisterInstance = "remote-docker"

	require.NoError(t, runBrokerRegister(brokerRegisterCmd, nil))

	id, err := brokeridentity.LoadOrCreate(brokeridentity.InstanceDir(globalDir, "remote-docker"), "remote-docker", "docker",
		brokeridentity.ExecutionScope{Type: "docker", Docker: &brokeridentity.DockerScope{DaemonID: "daemon-1"}}, nil)
	require.NoError(t, err)
	list, err := brokerregistration.LoadInstanceCredentials(globalDir, id)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, id.RuntimeBrokerID, list[0].BrokerID)
	_, err = os.Stat(filepath.Join(globalDir, "hub-credentials"))
	assert.True(t, errors.Is(err, os.ErrNotExist), "legacy credentials are not written")

	create := hub.bodies["/api/v1/brokers"]
	assert.Equal(t, id.RuntimeBrokerID, create["brokerId"])
	assert.Equal(t, "example-remote", create["name"])
	assert.Equal(t, map[string]any{"id": id.RuntimeTarget.ID, "type": "docker", "displayName": "Remote Docker"}, create["runtimeTarget"])
	join := hub.bodies["/api/v1/brokers/join"]
	assert.Contains(t, join["capabilities"], "asyncLaunch", "static capabilities are sent at registration")
	assert.NotContains(t, join, "profiles")
	assert.Equal(t, "Bearer "+joinTestDevToken, hub.auth["/api/v1/brokers"], "the registration uses the user credential")
}

func TestBrokerRegisterInstance_UnknownKeyRefused(t *testing.T) {
	hub := newRegistrationHub(t)
	setupRegisterInstanceTest(t, hub.URL)
	brokerRegisterInstance = "not-configured"

	err := runBrokerRegister(brokerRegisterCmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `no Runtime Broker instance with key "not-configured"`)
	assert.Empty(t, hub.bodies, "nothing is sent to the Hub")
}

// colocatedTestHost prepares a co-located host over hubSrv for instances,
// each on its own fake Docker daemon.
func colocatedTestHost(t *testing.T, hubSrv *hub.Server, globalDir string, insts ...config.V1RuntimeBrokerInstanceConfig) *brokerhost.Host {
	t.Helper()
	h, err := brokerhost.New(brokerhost.Config{
		GlobalDir:  globalDir,
		Instances:  insts,
		Mode:       brokerhost.ModeColocated,
		NewRuntime: newFlatInstanceRuntime,
		ProbeScope: func(_ context.Context, inst config.V1RuntimeBrokerInstanceConfig, _ runtime.Runtime) (brokeridentity.ExecutionScope, error) {
			return brokeridentity.ExecutionScope{Type: "docker", Docker: &brokeridentity.DockerScope{DaemonID: "daemon-" + inst.Key}}, nil
		},
		Activator: &colocatedFlatActivator{hubSrv: hubSrv, globalDir: globalDir, endpoint: "http://localhost:9800/"},
		BuildServer: func(ic brokerhost.InstanceContext) (*runtimebroker.Server, error) {
			cfg := runtimebroker.DefaultServerConfig()
			cfg.BrokerID = ic.Identity.RuntimeBrokerID
			cfg.StateDir = filepath.Join(globalDir, "state", ic.Identity.RuntimeBrokerID)
			cfg.FlatInstance = &runtimebroker.FlatInstanceConfig{Identity: ic.Identity, Instance: ic.Instance, HubInProcess: true}
			return runtimebroker.New(cfg, ic.Manager, ic.Runtime, config.RuntimeBuildRecord{}), nil
		},
	})
	require.NoError(t, err)
	require.NoError(t, h.Prepare(context.Background()))
	return h
}

// TestFlatHost_RegisteredEndpointIsPrefixedAndStable: every co-located flat
// instance, a singleton included, registers its instance-qualified
// endpoint, and it stays the same when siblings are added and removed.
func TestFlatHost_RegisteredEndpointIsPrefixedAndStable(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	srv := flatTestHub(t, s)
	globalDir := t.TempDir()
	a := config.V1RuntimeBrokerInstanceConfig{Key: "docker-a", Name: "a", RuntimeTarget: &config.V1RuntimeTargetConfig{Type: "docker"}}
	b := config.V1RuntimeBrokerInstanceConfig{Key: "docker-b", Name: "b", RuntimeTarget: &config.V1RuntimeTargetConfig{Type: "docker"}}

	endpointOf := func(h *brokerhost.Host, key string) string {
		t.Helper()
		for _, st := range h.Status() {
			if st.Key == key {
				require.Equal(t, brokerhost.StateActive, st.State, st.Error)
				row, err := s.GetRuntimeBroker(ctx, st.RuntimeBrokerID)
				require.NoError(t, err)
				return row.Endpoint
			}
		}
		t.Fatalf("no instance %s", key)
		return ""
	}

	h := colocatedTestHost(t, srv, globalDir, a)
	idA := h.Status()[0].RuntimeBrokerID
	want := "http://localhost:9800/instances/" + idA
	assert.Equal(t, want, endpointOf(h, "docker-a"), "a singleton registers its prefixed endpoint")

	h = colocatedTestHost(t, srv, globalDir, a, b)
	assert.Equal(t, want, endpointOf(h, "docker-a"), "unchanged when a sibling is added")
	assert.Equal(t, "http://localhost:9800/instances/"+statusByKeyCmd(h)["docker-b"].RuntimeBrokerID, endpointOf(h, "docker-b"))

	h = colocatedTestHost(t, srv, globalDir, a)
	assert.Equal(t, want, endpointOf(h, "docker-a"), "unchanged when the sibling is removed")
}

func statusByKeyCmd(h *brokerhost.Host) map[string]brokerhost.InstanceStatus {
	out := map[string]brokerhost.InstanceStatus{}
	for _, st := range h.Status() {
		out[st.Key] = st
	}
	return out
}

// TestFlatHost_HubTransportReachesPrefixedInstance proves the whole HTTP
// chain: the Hub's authenticated broker client appends its routes to each
// instance's registered (prefixed) endpoint and signs the full path with
// that instance's secret; the host routes to exactly that instance, which
// verifies the signature once and answers as it does over the control
// channel (same status and broker error code for an existing-agent error;
// the broker's body stays out of the Hub client's error text).
func TestFlatHost_HubTransportReachesPrefixedInstance(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	srv := flatAuthTestHub(t, s)
	globalDir := t.TempDir()
	insts := []config.V1RuntimeBrokerInstanceConfig{
		{Key: "docker-a", Name: "a", RuntimeTarget: &config.V1RuntimeTargetConfig{Type: "docker"}},
		{Key: "docker-b", Name: "b", RuntimeTarget: &config.V1RuntimeTargetConfig{Type: "docker"}},
	}
	h, err := brokerhost.New(brokerhost.Config{
		GlobalDir: globalDir,
		Instances: insts,
		Mode:      brokerhost.ModeColocated,
		NewRuntime: func(context.Context, config.V1RuntimeBrokerInstanceConfig) (runtime.Runtime, error) { // a stand-in daemon, so the answer is deterministic
			return &runtime.MockRuntime{NameFunc: func() string { return "docker" }}, nil
		},
		ProbeScope: func(_ context.Context, inst config.V1RuntimeBrokerInstanceConfig, _ runtime.Runtime) (brokeridentity.ExecutionScope, error) {
			return brokeridentity.ExecutionScope{Type: "docker", Docker: &brokeridentity.DockerScope{DaemonID: "daemon-" + inst.Key}}, nil
		},
		Activator: &colocatedFlatActivator{hubSrv: srv, endpoint: "http://localhost:9800"},
		BuildServer: func(ic brokerhost.InstanceContext) (*runtimebroker.Server, error) {
			cfg := runtimebroker.DefaultServerConfig()
			cfg.BrokerID = ic.Identity.RuntimeBrokerID
			cfg.StateDir = filepath.Join(globalDir, "state", ic.Identity.RuntimeBrokerID)
			cfg.HubEnabled = true
			cfg.HubEndpoint = "http://127.0.0.1:1"
			cfg.InMemoryCredentials = ic.Activation.InMemoryCredentials
			cfg.FlatInstance = &runtimebroker.FlatInstanceConfig{Identity: ic.Identity, Instance: ic.Instance, HubInProcess: true}
			return runtimebroker.New(cfg, ic.Manager, ic.Runtime, config.RuntimeBuildRecord{}), nil
		},
	})
	require.NoError(t, err)
	require.NoError(t, h.Prepare(ctx))
	require.Len(t, h.Active(), 2)
	listener := httptest.NewServer(h.Handler())
	t.Cleanup(listener.Close)
	client := hub.NewAuthenticatedBrokerClient(s, false)

	for _, a := range h.Active() {
		id := a.Context.Identity.RuntimeBrokerID
		row, err := s.GetRuntimeBroker(ctx, id)
		require.NoError(t, err)
		require.True(t, strings.HasSuffix(row.Endpoint, "/instances/"+id), row.Endpoint)
		endpoint := listener.URL + "/instances/" + id

		_, httpErr := client.GetAgentLogs(ctx, id, endpoint, "no-such-agent", "", 0)
		require.Error(t, httpErr)

		// The same request as the control channel delivers it: unprefixed,
		// signed by the Hub for that path, to the instance's own handler.
		secret, err := s.GetBrokerSecret(ctx, id)
		require.NoError(t, err)
		ccReq := httptest.NewRequest(http.MethodGet, "/api/v1/agents/no-such-agent/logs", nil)
		require.NoError(t, (&apiclient.HMACAuth{BrokerID: id, SecretKey: secret.SecretKey}).ApplyAuth(ccReq))
		rec := httptest.NewRecorder()
		a.Server.Handler().ServeHTTP(rec, ccReq)
		assert.Contains(t, httpErr.Error(), strconvItoa(rec.Code), "same status over HTTP and the control channel")
		var ccBody struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ccBody), rec.Body.String())
		require.NotEmpty(t, ccBody.Error.Code, rec.Body.String())
		assert.Contains(t, httpErr.Error(), "("+ccBody.Error.Code+")", "same broker error code over HTTP and the control channel")
		assert.NotContains(t, httpErr.Error(), strings.TrimSpace(rec.Body.String()), "the broker's raw body stays out of the Hub client's error text")
		assert.NotContains(t, httpErr.Error(), "401", "signature over the prefixed path verified")
	}

	// One instance's identity on the other's route: refused, not executed.
	act := h.Active()
	idA, idB := act[0].Context.Identity.RuntimeBrokerID, act[1].Context.Identity.RuntimeBrokerID
	_, err = client.GetAgentLogs(ctx, idA, listener.URL+"/instances/"+idB, "no-such-agent", "", 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "404")
}

func strconvItoa(n int) string { return fmt.Sprintf("%d", n) }

// flatAuthTestHub is a Hub with broker HMAC authentication (the default
// config).
func flatAuthTestHub(t *testing.T, s store.Store) *hub.Server {
	t.Helper()
	ctx := context.Background()
	hubCfg := hub.DefaultServerConfig()
	hubCfg.DisableCloudLogQuery = true
	require.True(t, hubCfg.BrokerAuthConfig.Enabled, "the default Hub config signs broker requests")
	srv, err := hub.New(hubCfg, s)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	ops := hub.NewOperationalSettings(s, koanf.New("."), koanf.New("."))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	return srv
}

// ccTestRig is two co-located flat instances connected to a Hub over their
// control channels.
type ccTestRig struct {
	s      store.Store
	mgr    *hub.ControlChannelManager
	active []brokerhost.ActiveInstance
	build  func(ic brokerhost.InstanceContext) *runtimebroker.Server
	ctx    context.Context
	hubURL string
	ids    [2]string
	// stateDirs maps each instance's Runtime Broker ID to its state root.
	stateDirs map[string]string
}

func newCCTestRig(t *testing.T) *ccTestRig {
	t.Helper()
	isolateAgentFiles(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := newTestStore(t)
	srv := flatAuthTestHub(t, s)
	hubTS := httptest.NewServer(srv.Handler())
	t.Cleanup(hubTS.Close)
	globalDir := t.TempDir()
	stateDirs := map[string]string{}
	build := func(ic brokerhost.InstanceContext) *runtimebroker.Server {
		cfg := runtimebroker.DefaultServerConfig()
		cfg.BrokerID = ic.Identity.RuntimeBrokerID
		cfg.StateDir = filepath.Join(globalDir, "state", ic.Identity.RuntimeBrokerID)
		stateDirs[ic.Identity.RuntimeBrokerID] = cfg.StateDir
		cfg.HubEnabled = true
		cfg.HubEndpoint = hubTS.URL
		cfg.ControlChannelEnabled = true
		cfg.InMemoryCredentials = ic.Activation.InMemoryCredentials
		cfg.FlatInstance = &runtimebroker.FlatInstanceConfig{Identity: ic.Identity, Instance: ic.Instance, HubInProcess: true}
		return runtimebroker.New(cfg, ic.Manager, ic.Runtime, config.RuntimeBuildRecord{})
	}
	h, err := brokerhost.New(brokerhost.Config{
		GlobalDir: globalDir,
		Instances: []config.V1RuntimeBrokerInstanceConfig{
			{Key: "docker-a", Name: "a", RuntimeTarget: &config.V1RuntimeTargetConfig{Type: "docker"}},
			{Key: "docker-b", Name: "b", RuntimeTarget: &config.V1RuntimeTargetConfig{Type: "docker"}},
		},
		Mode: brokerhost.ModeColocated,
		NewRuntime: func(context.Context, config.V1RuntimeBrokerInstanceConfig) (runtime.Runtime, error) {
			return &runtime.MockRuntime{NameFunc: func() string { return "docker" }}, nil
		},
		ProbeScope: func(_ context.Context, inst config.V1RuntimeBrokerInstanceConfig, _ runtime.Runtime) (brokeridentity.ExecutionScope, error) {
			return brokeridentity.ExecutionScope{Type: "docker", Docker: &brokeridentity.DockerScope{DaemonID: "daemon-" + inst.Key}}, nil
		},
		Activator:   &colocatedFlatActivator{hubSrv: srv, endpoint: "http://localhost:9800", hubEndpoint: hubTS.URL},
		BuildServer: func(ic brokerhost.InstanceContext) (*runtimebroker.Server, error) { return build(ic), nil },
	})
	require.NoError(t, err)
	require.NoError(t, h.Prepare(ctx))
	active := h.Active()
	require.Len(t, active, 2)
	for _, a := range active {
		require.NoError(t, a.Server.StartServices(ctx))
	}
	r := &ccTestRig{s: s, mgr: srv.GetControlChannelManager(), active: active, build: build, ctx: ctx, hubURL: hubTS.URL, stateDirs: stateDirs,
		ids: [2]string{active[0].Context.Identity.RuntimeBrokerID, active[1].Context.Identity.RuntimeBrokerID}}
	require.Eventually(t, func() bool { return r.mgr.IsConnected(r.ids[0]) && r.mgr.IsConnected(r.ids[1]) }, 10*time.Second, 50*time.Millisecond)
	return r
}

// infoVia sends a signed GET /api/v1/info for instance id through the Hub
// connection c (whatever session it is), with a short timeout, and returns
// the status. Only a live broker answers.
func (r *ccTestRig) infoVia(t *testing.T, c *hub.BrokerConnection, id string) (int, error) {
	t.Helper()
	secret, err := r.s.GetBrokerSecret(r.ctx, id)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, "http://runtime-broker/api/v1/info", nil)
	require.NoError(t, (&apiclient.HMACAuth{BrokerID: id, SecretKey: secret.SecretKey}).ApplyAuth(req))
	headers := map[string]string{}
	for k := range req.Header {
		headers[k] = req.Header.Get(k)
	}
	tctx, tcancel := context.WithTimeout(r.ctx, 500*time.Millisecond)
	defer tcancel()
	resp, err := c.TunnelRequest(tctx, wsprotocol.NewRequestEnvelope("req-via-"+id+"-"+time.Now().Format(time.RFC3339Nano), http.MethodGet, "/api/v1/info", "", headers, nil))
	if err != nil {
		return 0, err
	}
	return resp.StatusCode, nil
}

// info tunnels a Hub-signed GET /api/v1/info to id over its control channel.
func (r *ccTestRig) info(t *testing.T, id string) (int, string, error) {
	t.Helper()
	secret, err := r.s.GetBrokerSecret(r.ctx, id)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, "http://runtime-broker/api/v1/info", nil)
	require.NoError(t, (&apiclient.HMACAuth{BrokerID: id, SecretKey: secret.SecretKey}).ApplyAuth(req))
	headers := map[string]string{}
	for k := range req.Header {
		headers[k] = req.Header.Get(k)
	}
	tctx, tcancel := context.WithTimeout(r.ctx, 5*time.Second)
	defer tcancel()
	resp, err := r.mgr.TunnelRequest(tctx, id, wsprotocol.NewRequestEnvelope("req-"+id+"-"+time.Now().Format(time.RFC3339Nano), http.MethodGet, "/api/v1/info", "", headers, nil))
	if err != nil {
		return 0, "", err
	}
	return resp.StatusCode, string(resp.Body), nil
}

// TestFlatHost_ControlChannelTwoInstancesDistinct: two co-located flat
// instances in one process each hold their own control channel to the Hub;
// a request tunnelled to one is served by that instance only, and closing
// one instance's channel leaves the other connected and serving.
func TestFlatHost_ControlChannelTwoInstancesDistinct(t *testing.T) {
	r := newCCTestRig(t)
	idA, idB := r.ids[0], r.ids[1]
	for _, pair := range [][2]string{{idA, idB}, {idB, idA}} {
		code, body, err := r.info(t, pair[0])
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, code, body)
		assert.Contains(t, body, pair[0], "served by the addressed instance")
		assert.NotContains(t, body, pair[1])
	}

	// Closing B's services removes only B's channel.
	require.NoError(t, r.active[1].Server.Shutdown(context.Background()))
	require.Eventually(t, func() bool { return !r.mgr.IsConnected(idB) }, 10*time.Second, 50*time.Millisecond)
	assert.True(t, r.mgr.IsConnected(idA))
	code, body, err := r.info(t, idA)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, idA)
	_, _, err = r.info(t, idB)
	assert.Error(t, err, "a request for B is never served by A")
}

// TestFlatHost_ControlChannelStaleSessionFenced: instance A's control
// channel is replaced by a new session for the same identity; when the old
// A session then disconnects, the new A connection stays registered and
// serving, and B stays usable throughout.
func TestFlatHost_ControlChannelStaleSessionFenced(t *testing.T) {
	r := newCCTestRig(t)
	idA, idB := r.ids[0], r.ids[1]
	oldA := r.active[0].Server
	oldSession := r.mgr.GetConnection(idA)
	require.NotNil(t, oldSession)

	// A replacement session for A (same identity and credentials).
	newA := r.build(r.active[0].Context)
	require.NoError(t, newA.StartServices(r.ctx))
	require.Eventually(t, func() bool {
		c := r.mgr.GetConnection(idA)
		return c != nil && c != oldSession
	}, 10*time.Second, 50*time.Millisecond, "the new A session replaces the old one")

	// The old A session disconnects: it must not remove the new connection.
	require.NoError(t, oldA.Shutdown(context.Background()))
	// While both A servers ran they shared one identity, so their sessions
	// may have displaced each other: the session the Hub holds for A when
	// the old server stops may be the OLD server's last one, whose socket is
	// closed but whose teardown the Hub has not processed yet. Waiting for
	// the first old session to fail, or for A to look connected, does not
	// tell them apart. Wait instead until the session the Hub holds for A
	// answers a tunneled request: only a live server can answer, and the
	// old one is stopped, so that session is the new A server's.
	require.Eventually(t, func() bool {
		c := r.mgr.GetConnection(idA)
		if c == nil {
			return false
		}
		code, err := r.infoVia(t, c, idA)
		return err == nil && code == http.StatusOK
	}, 15*time.Second, 50*time.Millisecond, "the Hub holds the new A server's session")
	// From then on no teardown of an old A session drops it: the Hub only
	// removes the session it holds, never a newer one.
	require.Never(t, func() bool { return !r.mgr.IsConnected(idA) }, 300*time.Millisecond, 10*time.Millisecond,
		"the stale session's disconnect leaves the new A connection")
	code, body, err := r.info(t, idA)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, idA)

	// B is usable throughout.
	assert.True(t, r.mgr.IsConnected(idB))
	code, body, err = r.info(t, idB)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, idB)
	t.Cleanup(func() { _ = newA.Shutdown(context.Background()) })
}

// TestFlatHostHealth_NoRefusalText: the broker health shown on the Hub's
// public /healthz carries reason codes, never refusal text.
func TestFlatHostHealth_NoRefusalText(t *testing.T) {
	clearK8sEnv(t)
	dir := t.TempDir()
	missing := filepath.Join(dir, "private", "missing.kubeconfig")
	h, _ := prepareK8sHost(t, t.TempDir(), k8sInstance("k8s-a", missing, "agents"), k8sInstance("k8s-b", missing, "other"))
	data, err := json.Marshal(flatHostHealth(context.Background(), h))
	require.NoError(t, err)
	assert.NotContains(t, string(data), missing, "no kubeconfig path in public health")
	assert.NotContains(t, string(data), `"error"`)
	assert.Contains(t, string(data), `"reason":"runtime_build_failed"`)
	assert.Contains(t, statusOf(h, "k8s-a").Error, "missing.kubeconfig", "in-process callers keep the full text")
}

// colocatedCredentials returns the Runtime Broker ID and in-memory secret of
// the single instance h activated.
func colocatedCredentials(t *testing.T, h *brokerhost.Host) (string, string) {
	t.Helper()
	active := h.Active()
	require.Len(t, active, 1, "the co-located instance is active")
	creds := active[0].Context.Activation.InMemoryCredentials
	require.NotNil(t, creds, "a co-located activation carries in-memory credentials")
	return active[0].Context.Identity.RuntimeBrokerID, creds.SecretKey
}

// hubSelfReadStatus sends the broker self-read GET /api/v1/runtime-brokers/{id}
// to the Hub at hubURL, signed with the base64 secret, and returns the HTTP
// status. The secret is never printed.
func hubSelfReadStatus(t *testing.T, hubURL, id, secretB64 string) int {
	t.Helper()
	key, err := base64.StdEncoding.DecodeString(secretB64)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, hubURL+"/api/v1/runtime-brokers/"+id, nil)
	require.NoError(t, err)
	require.NoError(t, (&apiclient.HMACAuth{BrokerID: id, SecretKey: key}).ApplyAuth(req))
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	return resp.StatusCode
}

// plantSecret replaces id's stored secret with key, as an earlier
// registration (for example an HTTP pre-registration) would have saved
// it, and returns it base64-encoded.
func plantSecret(t *testing.T, s store.Store, id string, key []byte) string {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, s.DeleteBrokerSecret(ctx, id))
	require.NoError(t, s.CreateBrokerSecret(ctx, &store.BrokerSecret{BrokerID: id, SecretKey: key,
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256, CreatedAt: time.Now(), Status: store.BrokerSecretStatusActive}))
	return base64.StdEncoding.EncodeToString(key)
}

// secretWriteFailStore fails every CreateBrokerSecret, inside or outside a
// transaction, while fail is set.
type secretWriteFailStore struct {
	store.Store
	fail *atomic.Bool
}

// DB exposes the wrapped store's database: hub.New installs its indexes
// through it and refuses a store that hides it.
func (f *secretWriteFailStore) DB() *sql.DB {
	if dbp, ok := f.Store.(interface{ DB() *sql.DB }); ok {
		return dbp.DB()
	}
	return nil
}

func (f *secretWriteFailStore) WithTx(ctx context.Context, fn func(tx store.Store) error) error {
	return f.Store.WithTx(ctx, func(tx store.Store) error {
		return fn(&secretWriteFailStore{Store: tx, fail: f.fail})
	})
}

func (f *secretWriteFailStore) CreateBrokerSecret(ctx context.Context, secret *store.BrokerSecret) error {
	if f.fail.Load() {
		return errors.New("injected broker secret write failure")
	}
	return f.Store.CreateBrokerSecret(ctx, secret)
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (w *syncBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *syncBuffer) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

// captureProcessLogs sends the standard logger and the default slog logger
// to one buffer until the test ends.
func captureProcessLogs(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	prevOut, prevFlags, prevSlog := log.Writer(), log.Flags(), slog.Default()
	log.SetOutput(buf)
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
		slog.SetDefault(prevSlog)
	})
	return buf
}

// assertNoSecretIn fails when text contains any of the base64 secrets, or
// their raw bytes. It names only the secret's index, never its value.
func assertNoSecretIn(t *testing.T, text string, secretsB64 ...string) {
	t.Helper()
	for i, sec := range secretsB64 {
		raw, err := base64.StdEncoding.DecodeString(sec)
		require.NoError(t, err)
		assert.False(t, strings.Contains(text, sec), "secret %d (base64) appears in the text", i)
		assert.False(t, strings.Contains(text, string(raw)), "secret %d (raw) appears in the text", i)
	}
}

var colocatedTestInst = config.V1RuntimeBrokerInstanceConfig{Key: "docker-a", Name: "a", RuntimeTarget: &config.V1RuntimeTargetConfig{Type: "docker"}}

// TestColocatedFlatActivation_ReplacesPreSavedSecret: a secret saved before
// a co-located start is refused by the Hub from that start on, and the
// instance's new in-memory secret is accepted.
func TestColocatedFlatActivation_ReplacesPreSavedSecret(t *testing.T) {
	s := newTestStore(t)
	srv := flatAuthTestHub(t, s)
	hubTS := httptest.NewServer(srv.Handler())
	t.Cleanup(hubTS.Close)
	globalDir := t.TempDir()

	// The first start creates the instance's row; then an earlier
	// registration's secret is put in place.
	id, _ := colocatedCredentials(t, colocatedTestHost(t, srv, globalDir, colocatedTestInst))
	saved := plantSecret(t, s, id, []byte("planted-earlier-secret-32-bytes!"))
	require.Equal(t, http.StatusOK, hubSelfReadStatus(t, hubTS.URL, id, saved), "control: the saved secret is accepted before the start")

	sameID, fresh := colocatedCredentials(t, colocatedTestHost(t, srv, globalDir, colocatedTestInst))
	require.Equal(t, id, sameID)
	assert.False(t, fresh == saved, "the start must not reuse the saved secret")
	assert.Equal(t, http.StatusUnauthorized, hubSelfReadStatus(t, hubTS.URL, id, saved), "the saved secret is refused after the co-located start")
	assert.Equal(t, http.StatusOK, hubSelfReadStatus(t, hubTS.URL, id, fresh), "the new in-memory secret is accepted")
}

// TestColocatedFlatActivation_EachStartFreshSecret: two co-located starts
// give two secrets, and the first stops verifying after the second.
func TestColocatedFlatActivation_EachStartFreshSecret(t *testing.T) {
	s := newTestStore(t)
	srv := flatAuthTestHub(t, s)
	hubTS := httptest.NewServer(srv.Handler())
	t.Cleanup(hubTS.Close)
	globalDir := t.TempDir()

	id, first := colocatedCredentials(t, colocatedTestHost(t, srv, globalDir, colocatedTestInst))
	require.Equal(t, http.StatusOK, hubSelfReadStatus(t, hubTS.URL, id, first), "control: the first start's secret is accepted")
	_, second := colocatedCredentials(t, colocatedTestHost(t, srv, globalDir, colocatedTestInst))
	assert.False(t, first == second, "each start must get a fresh secret")
	assert.Equal(t, http.StatusUnauthorized, hubSelfReadStatus(t, hubTS.URL, id, first), "the first secret is refused after the second start")
	assert.Equal(t, http.StatusOK, hubSelfReadStatus(t, hubTS.URL, id, second), "the second secret is accepted")
}

// TestColocatedFlatActivation_ReplaceFailureFailsClosed: when the secret
// cannot be replaced the start is refused, with no credentials and no
// fallback to the stored secret, which stays unchanged and valid.
func TestColocatedFlatActivation_ReplaceFailureFailsClosed(t *testing.T) {
	inner := newTestStore(t)
	fail := &atomic.Bool{}
	s := &secretWriteFailStore{Store: inner, fail: fail}
	srv := flatAuthTestHub(t, s)
	hubTS := httptest.NewServer(srv.Handler())
	t.Cleanup(hubTS.Close)
	globalDir := t.TempDir()

	id, prior := colocatedCredentials(t, colocatedTestHost(t, srv, globalDir, colocatedTestInst))
	fail.Store(true)
	h := colocatedTestHost(t, srv, globalDir, colocatedTestInst)
	fail.Store(false)

	assert.Empty(t, h.Active(), "the instance must not be activated")
	st := h.Status()
	require.Len(t, st, 1)
	assert.Equal(t, brokerhost.StateRefused, st[0].State)
	assert.Equal(t, "credentials_failed", st[0].Reason)
	assertNoSecretIn(t, st[0].Error, prior)

	stored, err := inner.GetBrokerSecret(context.Background(), id)
	require.NoError(t, err)
	assert.True(t, base64.StdEncoding.EncodeToString(stored.SecretKey) == prior, "the stored secret must be unchanged")
	assert.Equal(t, http.StatusOK, hubSelfReadStatus(t, hubTS.URL, id, prior), "the prior secret still verifies")
}

// TestColocatedFlatActivation_SecretNotLogged: no secret (the planted
// earlier one, or a replaced one) appears in the process logs of a
// successful start, the Hub's refusal of the old secret, or a failed start.
func TestColocatedFlatActivation_SecretNotLogged(t *testing.T) {
	logs := captureProcessLogs(t)
	inner := newTestStore(t)
	fail := &atomic.Bool{}
	s := &secretWriteFailStore{Store: inner, fail: fail}
	srv := flatAuthTestHub(t, s)
	hubTS := httptest.NewServer(srv.Handler())
	t.Cleanup(hubTS.Close)
	globalDir := t.TempDir()

	id, first := colocatedCredentials(t, colocatedTestHost(t, srv, globalDir, colocatedTestInst))
	planted := plantSecret(t, inner, id, []byte("planted-fake-secret-for-logs-32!"))
	_, fresh := colocatedCredentials(t, colocatedTestHost(t, srv, globalDir, colocatedTestInst))
	require.Equal(t, http.StatusUnauthorized, hubSelfReadStatus(t, hubTS.URL, id, planted), "control: the Hub refuses the planted secret")
	fail.Store(true)
	failed := colocatedTestHost(t, srv, globalDir, colocatedTestInst)
	fail.Store(false)
	require.Empty(t, failed.Active(), "control: the failing start is refused")

	captured := logs.String()
	require.NotEmpty(t, captured, "control: the logs were captured")
	require.Contains(t, captured, "not activated", "control: the refused start was logged")
	assertNoSecretIn(t, captured, first, planted, fresh)
	assertNoSecretIn(t, failed.Status()[0].Error, first, planted, fresh)
}

// TestColocatedFlatActivation_NoAuthServiceRefused: a Hub without broker
// authentication cannot give the instance a secret, so the co-located start
// is refused rather than activated without credentials.
func TestColocatedFlatActivation_NoAuthServiceRefused(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	srv, err := hub.New(hub.ServerConfig{}, s) // broker authentication off
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	require.Nil(t, srv.GetBrokerAuthService(), "control: no broker authentication service")
	ops := hub.NewOperationalSettings(s, koanf.New("."), koanf.New("."))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)

	h := colocatedTestHost(t, srv, t.TempDir(), colocatedTestInst)
	assert.Empty(t, h.Active(), "the instance must not be activated")
	st := h.Status()
	require.Len(t, st, 1)
	assert.Equal(t, brokerhost.StateRefused, st[0].State)
	assert.Equal(t, "credentials_unavailable", st[0].Reason)
}

func colocatedTestHostWithLocks(t *testing.T, hubSrv *hub.Server, globalDir string, locks *colocatedFlatLocks, now func() time.Time, insts ...config.V1RuntimeBrokerInstanceConfig) *brokerhost.Host {
	t.Helper()
	h, err := brokerhost.New(brokerhost.Config{
		GlobalDir:  globalDir,
		Instances:  insts,
		Mode:       brokerhost.ModeColocated,
		NewRuntime: newFlatInstanceRuntime,
		ProbeScope: func(_ context.Context, inst config.V1RuntimeBrokerInstanceConfig, _ runtime.Runtime) (brokeridentity.ExecutionScope, error) {
			return brokeridentity.ExecutionScope{Type: "docker", Docker: &brokeridentity.DockerScope{DaemonID: "daemon-" + inst.Key}}, nil
		},
		Activator: &colocatedFlatActivator{
			hubSrv:    hubSrv,
			globalDir: globalDir,
			locks:     locks,
			now:       now,
			endpoint:  "http://localhost:9800/",
		},
		BuildServer: func(ic brokerhost.InstanceContext) (*runtimebroker.Server, error) {
			cfg := runtimebroker.DefaultServerConfig()
			cfg.BrokerID = ic.Identity.RuntimeBrokerID
			cfg.StateDir = filepath.Join(globalDir, "state", ic.Identity.RuntimeBrokerID)
			cfg.FlatInstance = &runtimebroker.FlatInstanceConfig{Identity: ic.Identity, Instance: ic.Instance, HubInProcess: true}
			return runtimebroker.New(cfg, ic.Manager, ic.Runtime, config.RuntimeBuildRecord{}), nil
		},
	})
	require.NoError(t, err)
	require.NoError(t, h.Prepare(context.Background()))
	return h
}

// TestColocatedFlatActivation_RefusesSecondLiveProcessOnSharedDB: when one
// co-located server process has an online flat instance with a fresh
// heartbeat in a shared Hub store, a second server process with the same
// instance identity is refused before touching the stored row or rotating
// the first process's HMAC secret; once the heartbeat goes stale (or the
// first process marks the row offline), activation succeeds cleanly
// (ptone/scion#7626).
func TestColocatedFlatActivation_RefusesSecondLiveProcessOnSharedDB(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	srv1 := flatAuthTestHub(t, s)
	srv2 := flatAuthTestHub(t, s)
	require.NotEqual(t, srv1.InstanceID(), srv2.InstanceID())
	hubTS := httptest.NewServer(srv1.Handler())
	t.Cleanup(hubTS.Close)

	dir1 := t.TempDir()
	dir2 := t.TempDir()

	id, firstSecret := colocatedCredentials(t, colocatedTestHost(t, srv1, dir1, colocatedTestInst))
	require.Equal(t, http.StatusOK, hubSelfReadStatus(t, hubTS.URL, id, firstSecret))

	// Copy the persisted instance identity onto the second host so both
	// processes target the exact same flat Runtime Broker ID against s.
	idBytes, err := os.ReadFile(filepath.Join(brokeridentity.InstanceDir(dir1, colocatedTestInst.Key), "identity.json"))
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(brokeridentity.InstanceDir(dir2, colocatedTestInst.Key), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(brokeridentity.InstanceDir(dir2, colocatedTestInst.Key), "identity.json"), idBytes, 0o600))

	// Second process attempts activation while srv1's heartbeat is fresh: refused.
	contending := colocatedTestHost(t, srv2, dir2, colocatedTestInst)
	assert.Empty(t, contending.Active(), "second process must not activate an in-use flat instance")
	st := contending.Status()
	require.Len(t, st, 1)
	assert.Equal(t, brokerhost.StateRefused, st[0].State)
	assert.Equal(t, reasonColocatedInstanceInUse, st[0].Reason)
	assertNoSecretIn(t, st[0].Error, firstSecret)
	assert.Equal(t, http.StatusOK, hubSelfReadStatus(t, hubTS.URL, id, firstSecret), "srv1's live secret must remain valid")

	// Once the stored heartbeat is older than flatColocatedActiveWindow, takeover succeeds.
	beyondWindow := func() time.Time { return time.Now().Add(flatColocatedActiveWindow + time.Second) }
	recovered := colocatedTestHostWithLocks(t, srv2, dir2, nil, beyondWindow, colocatedTestInst)
	gotID, secondSecret := colocatedCredentials(t, recovered)
	assert.Equal(t, id, gotID)
	assert.False(t, firstSecret == secondSecret, "takeover after stale heartbeat rotates the secret")
	assert.Equal(t, http.StatusUnauthorized, hubSelfReadStatus(t, hubTS.URL, id, firstSecret))
	assert.Equal(t, http.StatusOK, hubSelfReadStatus(t, hubTS.URL, id, secondSecret))

	// Graceful offline transition also permits immediate activation without waiting.
	row, err := s.GetRuntimeBroker(ctx, id)
	require.NoError(t, err)
	row.Status = store.BrokerStatusOffline
	require.NoError(t, s.UpdateRuntimeBroker(ctx, row))
	afterStop := colocatedTestHost(t, srv1, dir1, colocatedTestInst)
	_, thirdSecret := colocatedCredentials(t, afterStop)
	assert.Equal(t, http.StatusOK, hubSelfReadStatus(t, hubTS.URL, id, thirdSecret))
}

// TestColocatedFlatActivation_LocalLockRefusesConcurrentAndAllowsCrashRestart:
// a second process on the same globalDir is refused immediately while the
// first process holds the local instance lock, and a crash restart on the
// same globalDir (lock released by OS exit while DB still shows online +
// ConnectedHubID of the dead Hub within the active window) recovers at once
// without a 90s lockout (ptone/scion#7626).
func TestColocatedFlatActivation_LocalLockRefusesConcurrentAndAllowsCrashRestart(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	srv1 := flatAuthTestHub(t, s)
	hubTS := httptest.NewServer(srv1.Handler())
	t.Cleanup(hubTS.Close)
	globalDir := t.TempDir()

	locks1 := &colocatedFlatLocks{}
	t.Cleanup(func() { locks1.Stop(ctx) })
	h1 := colocatedTestHostWithLocks(t, srv1, globalDir, locks1, nil, colocatedTestInst)
	id, firstSecret := colocatedCredentials(t, h1)
	require.NoError(t, s.ClaimRuntimeBrokerConnection(ctx, id, srv1.InstanceID(), "session-1"))
	require.Equal(t, http.StatusOK, hubSelfReadStatus(t, hubTS.URL, id, firstSecret))

	// Concurrent second server process on the same globalDir while locks1 is held: refused.
	srv2 := flatAuthTestHub(t, s)
	locks2 := &colocatedFlatLocks{}
	t.Cleanup(func() { locks2.Stop(ctx) })
	concurrent := colocatedTestHostWithLocks(t, srv2, globalDir, locks2, nil, colocatedTestInst)
	assert.Empty(t, concurrent.Active())
	require.Len(t, concurrent.Status(), 1)
	assert.Equal(t, brokerhost.StateRefused, concurrent.Status()[0].State)
	assert.Equal(t, reasonColocatedInstanceInUse, concurrent.Status()[0].Reason)
	assert.Equal(t, http.StatusOK, hubSelfReadStatus(t, hubTS.URL, id, firstSecret), "live process secret untouched")

	// Simulate SIGKILL of process 1: kernel releases file lock, while DB row
	// still shows Status=online, fresh LastHeartbeat, and ConnectedHubID=srv1.
	locks1.Stop(ctx)
	row, err := s.GetRuntimeBroker(ctx, id)
	require.NoError(t, err)
	require.Equal(t, store.BrokerStatusOnline, row.Status)
	require.NotNil(t, row.ConnectedHubID)
	require.Equal(t, srv1.InstanceID(), *row.ConnectedHubID)

	restarted := colocatedTestHostWithLocks(t, srv2, globalDir, locks2, nil, colocatedTestInst)
	gotID, restartedSecret := colocatedCredentials(t, restarted)
	assert.Equal(t, id, gotID)
	assert.False(t, firstSecret == restartedSecret)
	assert.Equal(t, http.StatusUnauthorized, hubSelfReadStatus(t, hubTS.URL, id, firstSecret))
	assert.Equal(t, http.StatusOK, hubSelfReadStatus(t, hubTS.URL, id, restartedSecret))
}

func hostedRolloutTestHost(
	t *testing.T,
	hubSrv *hub.Server,
	globalDir string,
	locks *colocatedFlatLocks,
	seed string,
	allowTakeover bool,
	scope brokeridentity.ExecutionScope,
	inst config.V1RuntimeBrokerInstanceConfig,
) *brokerhost.Host {
	t.Helper()
	h, err := brokerhost.New(brokerhost.Config{
		GlobalDir:                 globalDir,
		Instances:                 []config.V1RuntimeBrokerInstanceConfig{inst},
		Mode:                      brokerhost.ModeColocated,
		DeterministicIdentitySeed: seed,
		NewRuntime: func(_ context.Context, _ config.V1RuntimeBrokerInstanceConfig) (runtime.Runtime, error) {
			return &runtime.DockerRuntime{}, nil
		},
		ProbeScope: func(_ context.Context, _ config.V1RuntimeBrokerInstanceConfig, _ runtime.Runtime) (brokeridentity.ExecutionScope, error) {
			return scope, nil
		},
		Activator: &colocatedFlatActivator{
			hubSrv:                     hubSrv,
			globalDir:                  globalDir,
			locks:                      locks,
			endpoint:                   "http://127.0.0.1:9800/",
			allowHostedRolloutTakeover: allowTakeover,
		},
		BuildServer: func(ic brokerhost.InstanceContext) (*runtimebroker.Server, error) {
			cfg := runtimebroker.DefaultServerConfig()
			cfg.BrokerID = ic.Identity.RuntimeBrokerID
			cfg.StateDir = filepath.Join(globalDir, "state", ic.Identity.RuntimeBrokerID)
			cfg.FlatInstance = &runtimebroker.FlatInstanceConfig{Identity: ic.Identity, Instance: ic.Instance, HubInProcess: true}
			return runtimebroker.New(cfg, ic.Manager, ic.Runtime, config.RuntimeBuildRecord{}), nil
		},
	})
	require.NoError(t, err)
	require.NoError(t, h.Prepare(context.Background()))
	return h
}

// TestColocatedFlatActivation_HostedRolloutTakeover verifies deterministic flat
// identity across wiped emptyDirs and controlled rollout takeover for hosted
// Kubernetes embedded flat brokers:
// (a) pod-2 rollout takeover within 90s succeeds for a hosted K8s embedded flat row;
// (b) same-host file lock still refuses concurrent processes;
// (c) non-hosted and Docker targets still refuse within 90s;
// (d) legacy (non-flat) and non-embedded rows are never taken over.
func TestColocatedFlatActivation_HostedRolloutTakeover(t *testing.T) {
	ctx := context.Background()
	k8sInst := config.V1RuntimeBrokerInstanceConfig{
		Key:  "kubernetes",
		Name: "Kubernetes",
		RuntimeTarget: &config.V1RuntimeTargetConfig{
			Type:      brokeridentity.TargetTypeKubernetes,
			Namespace: "scion-agents",
		},
	}
	k8sScope := brokeridentity.ExecutionScope{
		Type: brokeridentity.TargetTypeKubernetes,
		Kubernetes: &brokeridentity.KubernetesScope{
			ClusterUID: "cluster-uid-rollout-1",
			Namespace:  "scion-agents",
		},
	}

	t.Run("pod2_rollout_takeover_within_90s_succeeds", func(t *testing.T) {
		s := newTestStore(t)
		pod1 := flatAuthTestHub(t, s)
		pod2 := flatAuthTestHub(t, s)
		require.NotEqual(t, pod1.InstanceID(), pod2.InstanceID())
		hubTS := httptest.NewServer(pod1.Handler())
		t.Cleanup(hubTS.Close)

		// Pod 1 boots on a fresh emptyDir with deterministic seed.
		dir1 := t.TempDir()
		locks1 := &colocatedFlatLocks{}
		t.Cleanup(func() { locks1.Stop(ctx) })
		h1 := hostedRolloutTestHost(t, pod1, dir1, locks1, "hub-id-prod", true, k8sScope, k8sInst)
		id1, secret1 := colocatedCredentials(t, h1)
		require.Equal(t, http.StatusOK, hubSelfReadStatus(t, hubTS.URL, id1, secret1))

		row1, err := s.GetRuntimeBroker(ctx, id1)
		require.NoError(t, err)
		require.NotNil(t, row1.ConnectedHubID)
		assert.Equal(t, pod1.InstanceID(), *row1.ConnectedHubID)

		// Pod 2 boots on a separate emptyDir during RollingUpdate (< 90s).
		dir2 := t.TempDir()
		locks2 := &colocatedFlatLocks{}
		t.Cleanup(func() { locks2.Stop(ctx) })
		h2 := hostedRolloutTestHost(t, pod2, dir2, locks2, "hub-id-prod", true, k8sScope, k8sInst)
		id2, secret2 := colocatedCredentials(t, h2)
		assert.Equal(t, id1, id2, "deterministic seed must yield identical broker ID across wiped emptyDirs")
		assert.Equal(t, secret1, secret2, "hosted rollout takeover must reuse the active embedded broker secret so sibling replicas stay authenticated")
		assert.Equal(t, http.StatusOK, hubSelfReadStatus(t, hubTS.URL, id1, secret1))
		assert.Equal(t, http.StatusOK, hubSelfReadStatus(t, hubTS.URL, id2, secret2))

		row2, err := s.GetRuntimeBroker(ctx, id2)
		require.NoError(t, err)
		require.NotNil(t, row2.ConnectedHubID)
		assert.Equal(t, pod2.InstanceID(), *row2.ConnectedHubID)
	})

	t.Run("same_host_file_lock_still_refuses", func(t *testing.T) {
		s := newTestStore(t)
		pod1 := flatAuthTestHub(t, s)
		pod2 := flatAuthTestHub(t, s)
		sharedDir := t.TempDir()

		locks1 := &colocatedFlatLocks{}
		t.Cleanup(func() { locks1.Stop(ctx) })
		h1 := hostedRolloutTestHost(t, pod1, sharedDir, locks1, "hub-id-prod", true, k8sScope, k8sInst)
		require.Len(t, h1.Active(), 1)

		locks2 := &colocatedFlatLocks{}
		t.Cleanup(func() { locks2.Stop(ctx) })
		h2 := hostedRolloutTestHost(t, pod2, sharedDir, locks2, "hub-id-prod", true, k8sScope, k8sInst)
		assert.Empty(t, h2.Active(), "local advisory file lock must fail closed even when hosted rollout takeover is enabled")
		require.Len(t, h2.Status(), 1)
		assert.Equal(t, brokerhost.StateRefused, h2.Status()[0].State)
		assert.Equal(t, reasonColocatedInstanceInUse, h2.Status()[0].Reason)
	})

	t.Run("non_hosted_and_docker_still_refuse_within_90s", func(t *testing.T) {
		// Non-hosted K8s (allowHostedRolloutTakeover == false) refuses.
		s := newTestStore(t)
		pod1 := flatAuthTestHub(t, s)
		pod2 := flatAuthTestHub(t, s)
		h1 := hostedRolloutTestHost(t, pod1, t.TempDir(), nil, "hub-id-prod", false, k8sScope, k8sInst)
		require.Len(t, h1.Active(), 1)

		h2 := hostedRolloutTestHost(t, pod2, t.TempDir(), nil, "hub-id-prod", false, k8sScope, k8sInst)
		assert.Empty(t, h2.Active())
		require.Len(t, h2.Status(), 1)
		assert.Equal(t, brokerhost.StateRefused, h2.Status()[0].State)
		assert.Equal(t, reasonColocatedInstanceInUse, h2.Status()[0].Reason)

		// Docker target refuses even when allowHostedRolloutTakeover == true.
		dockerScope := brokeridentity.ExecutionScope{
			Type:   brokeridentity.TargetTypeDocker,
			Docker: &brokeridentity.DockerScope{DaemonID: "daemon-1"},
		}
		d1 := hostedRolloutTestHost(t, pod1, t.TempDir(), nil, "hub-id-prod", true, dockerScope, colocatedTestInst)
		require.Len(t, d1.Active(), 1)

		d2 := hostedRolloutTestHost(t, pod2, t.TempDir(), nil, "hub-id-prod", true, dockerScope, colocatedTestInst)
		assert.Empty(t, d2.Active(), "docker target must never use hosted rollout takeover")
		require.Len(t, d2.Status(), 1)
		assert.Equal(t, brokerhost.StateRefused, d2.Status()[0].State)
		assert.Equal(t, reasonColocatedInstanceInUse, d2.Status()[0].Reason)
	})

	t.Run("legacy_and_non_embedded_rows_never_taken_over", func(t *testing.T) {
		// Pre-compute the deterministic broker ID & target ID for k8sInst.
		probe, err := brokeridentity.LoadOrCreateWithOptions(
			brokeridentity.InstanceDir(t.TempDir(), k8sInst.Key),
			k8sInst.Key,
			brokeridentity.TargetTypeKubernetes,
			k8sScope,
			nil,
			brokeridentity.LoadOrCreateOptions{DeterministicSeed: "hub-id-prod"},
		)
		require.NoError(t, err)

		// Case 1: legacy (non-flat) row with the same ID.
		sLegacy := newTestStore(t)
		podLegacy := flatAuthTestHub(t, sLegacy)
		otherHub := "other-hub-instance"
		require.NoError(t, sLegacy.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
			ID:             probe.RuntimeBrokerID,
			Name:           "Legacy Broker",
			Slug:           "legacy-broker",
			Status:         store.BrokerStatusOnline,
			LastHeartbeat:  time.Now(),
			ConnectedHubID: &otherHub,
			RuntimeTarget:  nil, // legacy
		}))
		hLegacy := hostedRolloutTestHost(t, podLegacy, t.TempDir(), nil, "hub-id-prod", true, k8sScope, k8sInst)
		assert.Empty(t, hLegacy.Active())
		require.Len(t, hLegacy.Status(), 1)
		assert.Equal(t, brokerhost.StateRefused, hLegacy.Status()[0].State)
		assert.Equal(t, reasonColocatedInstanceInUse, hLegacy.Status()[0].Reason)

		// Case 2: flat row without embedded broker role (e.g. remote flat broker).
		sRemote := newTestStore(t)
		podRemote := flatAuthTestHub(t, sRemote)
		targetCopy := probe.RuntimeTarget
		require.NoError(t, sRemote.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
			ID:             probe.RuntimeBrokerID,
			Name:           "Remote Flat",
			Slug:           "remote-flat",
			Status:         store.BrokerStatusOnline,
			LastHeartbeat:  time.Now(),
			ConnectedHubID: &otherHub,
			RuntimeTarget:  &targetCopy,
			Labels:         map[string]string{"scion.broker_role": "remote"},
		}))
		hRemote := hostedRolloutTestHost(t, podRemote, t.TempDir(), nil, "hub-id-prod", true, k8sScope, k8sInst)
		assert.Empty(t, hRemote.Active())
		require.Len(t, hRemote.Status(), 1)
		assert.Equal(t, brokerhost.StateRefused, hRemote.Status()[0].State)
		assert.Equal(t, reasonColocatedInstanceInUse, hRemote.Status()[0].Reason)

		// Case 3: flat row with CreatedBy != "" (HTTP pre-registration) is
		// refused when online and replaces any pre-saved secret when offline.
		sPreReg := newTestStore(t)
		podPreReg := flatAuthTestHub(t, sPreReg)
		preRegTS := httptest.NewServer(podPreReg.Handler())
		t.Cleanup(preRegTS.Close)
		preRegTarget := probe.RuntimeTarget
		require.NoError(t, sPreReg.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
			ID:             probe.RuntimeBrokerID,
			Name:           "PreReg Flat",
			Slug:           "prereg-flat",
			Status:         store.BrokerStatusOnline,
			LastHeartbeat:  time.Now(),
			ConnectedHubID: &otherHub,
			CreatedBy:      "user-admin-1",
			RuntimeTarget:  &preRegTarget,
			Labels:         map[string]string{brokerownership.LabelBrokerRole: brokerownership.BrokerRoleEmbedded},
		}))
		preSavedKey := []byte("http-prereg-secret-32-bytes-long")
		require.NoError(t, sPreReg.CreateBrokerSecret(ctx, &store.BrokerSecret{
			BrokerID:  probe.RuntimeBrokerID,
			SecretKey: preSavedKey,
			Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
			CreatedAt: time.Now(),
			Status:    store.BrokerSecretStatusActive,
		}))
		preSaved := base64.StdEncoding.EncodeToString(preSavedKey)
		require.Equal(t, http.StatusOK, hubSelfReadStatus(t, preRegTS.URL, probe.RuntimeBrokerID, preSaved))

		hPreRegOnline := hostedRolloutTestHost(t, podPreReg, t.TempDir(), nil, "hub-id-prod", true, k8sScope, k8sInst)
		assert.Empty(t, hPreRegOnline.Active(), "HTTP-created row (CreatedBy != '') must never qualify for hosted rollout takeover")
		require.Len(t, hPreRegOnline.Status(), 1)
		assert.Equal(t, brokerhost.StateRefused, hPreRegOnline.Status()[0].State)
		assert.Equal(t, reasonColocatedInstanceInUse, hPreRegOnline.Status()[0].Reason)

		// Once offline, activation succeeds but MUST replace (never reuse) the
		// HTTP pre-registration secret.
		preRow, err := sPreReg.GetRuntimeBroker(ctx, probe.RuntimeBrokerID)
		require.NoError(t, err)
		preRow.Status = store.BrokerStatusOffline
		require.NoError(t, sPreReg.UpdateRuntimeBroker(ctx, preRow))
		hPreRegOffline := hostedRolloutTestHost(t, podPreReg, t.TempDir(), nil, "hub-id-prod", true, k8sScope, k8sInst)
		_, rotatedSecret := colocatedCredentials(t, hPreRegOffline)
		assert.NotEqual(t, preSaved, rotatedSecret, "HTTP pre-registration secret must never persist across embedded activation")
		assert.Equal(t, http.StatusUnauthorized, hubSelfReadStatus(t, preRegTS.URL, probe.RuntimeBrokerID, preSaved))
		assert.Equal(t, http.StatusOK, hubSelfReadStatus(t, preRegTS.URL, probe.RuntimeBrokerID, rotatedSecret))
	})
}

func brokerSignedStatus(t *testing.T, handler http.Handler, brokerID, secretB64, path string) int {
	t.Helper()
	key, err := base64.StdEncoding.DecodeString(secretB64)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, path, nil)
	require.NoError(t, (&apiclient.HMACAuth{BrokerID: brokerID, SecretKey: key}).ApplyAuth(req))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	return rr.Code
}

// TestColocatedFlatActivation_MultiReplicaHAAndLiveRotation exercises two
// concurrent hosted Hub replicas sharing one store and event bus, verifying:
// (1) both replicas activate the same deterministic embedded flat broker ID
// with the identical DB-backed HMAC secret;
// (2) both replicas authenticate Broker -> Hub self-reads and Hub -> Broker
// signed dispatch requests cleanly while rejecting unsigned/tampered calls;
// (3) concurrent cold-start EnsureEmbeddedBrokerSecret calls converge on one
// active secret;
// (4) explicit secret rotation (POST /api/v1/brokers/{id}/rotate-secret)
// refreshes both active replicas in place without restart so old credentials
// fail with 401 and new credentials succeed on both replicas;
// (5) no raw/base64 secret leaks into logs or /healthz payloads.
func TestColocatedFlatActivation_MultiReplicaHAAndLiveRotation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	logs := captureProcessLogs(t)

	s := newTestStore(t)
	events := hub.NewChannelEventPublisher()
	t.Cleanup(events.Close)

	pod1 := flatAuthTestHub(t, s)
	pod1.SetEventPublisher(events)
	pod2 := flatAuthTestHub(t, s)
	pod2.SetEventPublisher(events)
	require.NotEqual(t, pod1.InstanceID(), pod2.InstanceID())

	hub1TS := httptest.NewServer(pod1.Handler())
	t.Cleanup(hub1TS.Close)
	hub2TS := httptest.NewServer(pod2.Handler())
	t.Cleanup(hub2TS.Close)

	k8sInst := config.V1RuntimeBrokerInstanceConfig{
		Key:  "kubernetes",
		Name: "Kubernetes",
		RuntimeTarget: &config.V1RuntimeTargetConfig{
			Type:      brokeridentity.TargetTypeKubernetes,
			Namespace: "scion-agents",
		},
	}
	k8sScope := brokeridentity.ExecutionScope{
		Type: brokeridentity.TargetTypeKubernetes,
		Kubernetes: &brokeridentity.KubernetesScope{
			ClusterUID: "cluster-uid-ha-12481",
			Namespace:  "scion-agents",
		},
	}

	buildReplicaHost := func(hubSrv *hub.Server, hubURL string) *brokerhost.Host {
		t.Helper()
		dir := t.TempDir()
		locks := &colocatedFlatLocks{}
		t.Cleanup(func() { locks.Stop(ctx) })
		h, err := brokerhost.New(brokerhost.Config{
			GlobalDir:                 dir,
			Instances:                 []config.V1RuntimeBrokerInstanceConfig{k8sInst},
			Mode:                      brokerhost.ModeColocated,
			DeterministicIdentitySeed: "hub-id-ha-prod",
			NewRuntime: func(_ context.Context, _ config.V1RuntimeBrokerInstanceConfig) (runtime.Runtime, error) {
				return &runtime.MockRuntime{NameFunc: func() string { return "kubernetes" }}, nil
			},
			ProbeScope: func(_ context.Context, _ config.V1RuntimeBrokerInstanceConfig, _ runtime.Runtime) (brokeridentity.ExecutionScope, error) {
				return k8sScope, nil
			},
			Activator: &colocatedFlatActivator{
				hubSrv:                     hubSrv,
				globalDir:                  dir,
				locks:                      locks,
				endpoint:                   "http://127.0.0.1:9800/",
				hubEndpoint:                hubURL,
				allowHostedRolloutTakeover: true,
			},
			BuildServer: func(ic brokerhost.InstanceContext) (*runtimebroker.Server, error) {
				cfg := runtimebroker.DefaultServerConfig()
				cfg.BrokerID = ic.Identity.RuntimeBrokerID
				cfg.StateDir = filepath.Join(dir, "state", ic.Identity.RuntimeBrokerID)
				cfg.HubEnabled = true
				cfg.HubEndpoint = hubURL
				cfg.HeartbeatEnabled = false
				cfg.ControlChannelEnabled = false
				cfg.InMemoryCredentials = ic.Activation.InMemoryCredentials
				cfg.BrokerAuthEnabled = true
				cfg.BrokerAuthStrictMode = true
				cfg.FlatInstance = &runtimebroker.FlatInstanceConfig{
					Identity:     ic.Identity,
					Instance:     ic.Instance,
					HubInProcess: true,
				}
				return runtimebroker.New(cfg, ic.Manager, ic.Runtime, config.RuntimeBuildRecord{}), nil
			},
		})
		require.NoError(t, err)
		require.NoError(t, h.Prepare(ctx))
		return h
	}

	h1 := buildReplicaHost(pod1, hub1TS.URL)
	h2 := buildReplicaHost(pod2, hub2TS.URL)

	id1, secret1 := colocatedCredentials(t, h1)
	id2, secret2 := colocatedCredentials(t, h2)
	require.Equal(t, id1, id2, "both HA replicas must resolve the same deterministic embedded broker ID")
	require.Equal(t, secret1, secret2, "both HA replicas must share the same active DB-backed HMAC secret")

	srv1 := h1.Active()[0].Server
	srv2 := h2.Active()[0].Server
	unsub1 := registerColocatedFlatSecretRefresh(ctx, pod1, srv1, id1)
	t.Cleanup(unsub1)
	unsub2 := registerColocatedFlatSecretRefresh(ctx, pod2, srv2, id2)
	t.Cleanup(unsub2)

	// 1. Broker -> Hub self-reads and heartbeats succeed on BOTH replicas.
	assert.Equal(t, http.StatusOK, hubSelfReadStatus(t, hub1TS.URL, id1, secret1))
	assert.Equal(t, http.StatusOK, hubSelfReadStatus(t, hub2TS.URL, id2, secret2))

	// 2. Hub -> Broker signed dispatch requests succeed on BOTH replicas, and
	//    wrong/unsigned requests are rejected with 401 (strict HMAC intact).
	wrongSecret := base64.StdEncoding.EncodeToString([]byte("wrong-hmac-secret-32-bytes-long!"))
	assert.Equal(t, http.StatusOK, brokerSignedStatus(t, srv1.Handler(), id1, secret1, "/api/v1/agents"))
	assert.Equal(t, http.StatusOK, brokerSignedStatus(t, srv2.Handler(), id2, secret2, "/api/v1/agents"))
	assert.Equal(t, http.StatusUnauthorized, brokerSignedStatus(t, srv1.Handler(), id1, wrongSecret, "/api/v1/agents"))
	assert.Equal(t, http.StatusUnauthorized, brokerSignedStatus(t, srv2.Handler(), id2, wrongSecret, "/api/v1/agents"))
	unsignedRR := httptest.NewRecorder()
	srv1.Handler().ServeHTTP(unsignedRR, httptest.NewRequest(http.MethodGet, "/api/v1/agents", nil))
	assert.Equal(t, http.StatusUnauthorized, unsignedRR.Code, "unsigned dispatch request must be rejected")

	// 3. Concurrent cold-start race on EnsureEmbeddedBrokerSecret converges on one secret.
	raceBrokerID := uuid.New().String()
	require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID: raceBrokerID, Name: raceBrokerID, Slug: raceBrokerID,
		Status: store.BrokerStatusOnline, Created: time.Now(), Updated: time.Now(),
	}))
	var wg sync.WaitGroup
	raceResults := make([]string, 2)
	raceErrs := make([]error, 2)
	startCh := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			authSvc := pod1.GetBrokerAuthService()
			if idx == 1 {
				authSvc = pod2.GetBrokerAuthService()
			}
			raceResults[idx], raceErrs[idx] = authSvc.EnsureEmbeddedBrokerSecret(ctx, raceBrokerID)
		}(i)
	}
	close(startCh)
	wg.Wait()
	require.NoError(t, raceErrs[0])
	require.NoError(t, raceErrs[1])
	assert.Equal(t, raceResults[0], raceResults[1], "concurrent cold-start replicas must converge on the same active secret")

	// 4. Live explicit secret rotation via POST /api/v1/brokers/{id}/rotate-secret
	//    updates the DB and refreshes BOTH active replicas without restart.
	oldKeyBytes, err := base64.StdEncoding.DecodeString(secret1)
	require.NoError(t, err)
	rotReq, err := http.NewRequest(http.MethodPost, hub1TS.URL+"/api/v1/brokers/"+id1+"/rotate-secret", strings.NewReader(`{}`))
	require.NoError(t, err)
	rotReq.Header.Set("Content-Type", "application/json")
	require.NoError(t, (&apiclient.HMACAuth{BrokerID: id1, SecretKey: oldKeyBytes}).ApplyAuth(rotReq))
	rotResp, err := (&http.Client{Timeout: 10 * time.Second}).Do(rotReq)
	require.NoError(t, err)
	defer func() { _ = rotResp.Body.Close() }()
	require.Equal(t, http.StatusOK, rotResp.StatusCode)
	var rotBody hub.RotateSecretResponse
	require.NoError(t, json.NewDecoder(rotResp.Body).Decode(&rotBody))
	require.NotEmpty(t, rotBody.SecretKey)
	require.NotEqual(t, secret1, rotBody.SecretKey)

	// Wait for both active replicas to apply the rotated secret.
	require.Eventually(t, func() bool {
		return brokerSignedStatus(t, srv1.Handler(), id1, rotBody.SecretKey, "/api/v1/agents") == http.StatusOK &&
			brokerSignedStatus(t, srv2.Handler(), id2, rotBody.SecretKey, "/api/v1/agents") == http.StatusOK
	}, 5*time.Second, 20*time.Millisecond, "both replicas must refresh their in-memory broker secret after rotate-secret")

	// Old secret is rejected everywhere; new secret succeeds on both replicas.
	assert.Equal(t, http.StatusUnauthorized, hubSelfReadStatus(t, hub1TS.URL, id1, secret1))
	assert.Equal(t, http.StatusUnauthorized, hubSelfReadStatus(t, hub2TS.URL, id2, secret1))
	assert.Equal(t, http.StatusUnauthorized, brokerSignedStatus(t, srv1.Handler(), id1, secret1, "/api/v1/agents"))
	assert.Equal(t, http.StatusUnauthorized, brokerSignedStatus(t, srv2.Handler(), id2, secret1, "/api/v1/agents"))

	assert.Equal(t, http.StatusOK, hubSelfReadStatus(t, hub1TS.URL, id1, rotBody.SecretKey))
	assert.Equal(t, http.StatusOK, hubSelfReadStatus(t, hub2TS.URL, id2, rotBody.SecretKey))
	assert.Equal(t, http.StatusOK, brokerSignedStatus(t, srv1.Handler(), id1, rotBody.SecretKey, "/api/v1/agents"))
	assert.Equal(t, http.StatusOK, brokerSignedStatus(t, srv2.Handler(), id2, rotBody.SecretKey, "/api/v1/agents"))

	// 5. Neither logs nor /healthz payload expose any secret bytes.
	healthJSON, err := json.Marshal(flatHostHealth(ctx, h1))
	require.NoError(t, err)
	assertNoSecretIn(t, string(healthJSON), secret1, rotBody.SecretKey)
	assertNoSecretIn(t, logs.String(), secret1, rotBody.SecretKey)
}
