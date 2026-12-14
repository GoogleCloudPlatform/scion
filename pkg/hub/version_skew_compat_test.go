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
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// handlerControlChannelTunnel adapts an http.Handler to the controlChannelTunnel
// interface so ControlChannelBrokerClient can exercise a real runtimebroker.Server
// (or a simulated legacy broker handler) in-process over the control-channel
// request/response envelope wire path.
type handlerControlChannelTunnel struct {
	handler http.Handler
}

func (t *handlerControlChannelTunnel) IsConnected(string) bool { return true }

func (t *handlerControlChannelTunnel) TunnelRequest(ctx context.Context, _ string, req *wsprotocol.RequestEnvelope) (*wsprotocol.ResponseEnvelope, error) {
	target := req.Path
	if req.Query != "" {
		target += "?" + req.Query
	}
	httpReq := httptest.NewRequest(req.Method, target, bytes.NewReader(req.Body)).WithContext(ctx)
	for k, v := range req.Headers {
		httpReq.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	t.handler.ServeHTTP(rec, httpReq)
	respHeaders := make(map[string]string, len(rec.Header()))
	for k, vals := range rec.Header() {
		if len(vals) > 0 {
			respHeaders[k] = vals[0]
		}
	}
	return wsprotocol.NewResponseEnvelope(req.RequestID, rec.Code, respHeaders, rec.Body.Bytes()), nil
}

type capturedWireRequest struct {
	Method string
	Path   string
	Body   []byte
	Status int
	Resp   []byte
}

type wireRecorder struct {
	mu   sync.Mutex
	reqs []capturedWireRequest
}

func (r *wireRecorder) record(req capturedWireRequest) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, req)
}

func (r *wireRecorder) last(t *testing.T) capturedWireRequest {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	require.NotEmpty(t, r.reqs, "expected at least one broker request on the wire")
	return r.reqs[len(r.reqs)-1]
}

// wrapWireHandler records every request/response pair and optionally transforms
// the JSON request body before forwarding to next (used to simulate legacy N Hub
// payloads over both HTTP and control-channel transports).
func wrapWireHandler(next http.Handler, mutate func(method, path string, body []byte) []byte) (http.Handler, *wireRecorder) {
	rec := &wireRecorder{}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if mutate != nil {
			body = mutate(r.Method, r.URL.Path, body)
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		rr := httptest.NewRecorder()
		next.ServeHTTP(rr, r)
		for k, vals := range rr.Header() {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(rr.Code)
		_, _ = w.Write(rr.Body.Bytes())
		rec.record(capturedWireRequest{
			Method: r.Method,
			Path:   r.URL.Path,
			Body:   body,
			Status: rr.Code,
			Resp:   rr.Body.Bytes(),
		})
	})
	return h, rec
}

// legacyBrokerRequest models an N (pre-Phase-1) Runtime Broker request body
// that has no HubCapabilities or HubVersion fields; Go's json.Unmarshal must
// silently ignore those unknown JSON fields when an N+1 Hub dispatches to it.
type legacyBrokerRequest struct {
	ID          string            `json:"id,omitempty"`
	Name        string            `json:"name,omitempty"`
	Slug        string            `json:"slug,omitempty"`
	RunID       string            `json:"runId,omitempty"`
	Resume      bool              `json:"resume,omitempty"`
	AgentToken  string            `json:"agentToken,omitempty"`
	ResolvedEnv map[string]string `json:"resolvedEnv,omitempty"`
}

func newSimulatedLegacyBrokerHandler(t *testing.T) http.Handler {
	t.Helper()
	var mu sync.Mutex
	seq := 0
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)

		var req legacyBrokerRequest
		if len(bytes.TrimSpace(body)) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				http.Error(w, "legacy broker failed to decode JSON: "+err.Error(), http.StatusBadRequest)
				return
			}
		}

		mu.Lock()
		seq++
		cid := fmt.Sprintf("legacy-cid-%d", seq)
		mu.Unlock()

		runID := req.RunID
		if runID == "" {
			runID = r.URL.Query().Get("runId")
		}
		name := req.Name
		if name == "" {
			name = "dev"
		}
		status := http.StatusAccepted
		if r.URL.Path == "/api/v1/agents" {
			status = http.StatusCreated
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		resp := runtimebroker.CreateAgentResponse{
			Agent: &runtimebroker.AgentResponse{
				ID:          req.ID,
				Name:        name,
				ContainerID: cid,
				Phase:       string(state.PhaseRunning),
				RunID:       runID,
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	})
}

type skewCompatFixture struct {
	store      store.Store
	dispatcher *HTTPAgentDispatcher
	tokenSvc   *AgentTokenService
	agent      *store.Agent
	mgr        *credentialStartManager
}

type skewCompatOp struct {
	name     string
	phase    string
	running  bool
	resume   bool
	seedRun  bool
	dispatch func(ctx context.Context, d *HTTPAgentDispatcher, a *store.Agent) error
}

var skewCompatOps = []skewCompatOp{
	{
		name:  "create",
		phase: string(state.PhaseCreated),
		dispatch: func(ctx context.Context, d *HTTPAgentDispatcher, a *store.Agent) error {
			_, err := d.DispatchAgentCreate(ctx, a)
			return err
		},
	},
	{
		name:    "start",
		phase:   string(state.PhaseStopped),
		seedRun: true,
		dispatch: func(ctx context.Context, d *HTTPAgentDispatcher, a *store.Agent) error {
			return d.DispatchAgentStart(ctx, a, "", false)
		},
	},
	{
		name:    "resume",
		phase:   string(state.PhaseStopped),
		resume:  true,
		seedRun: true,
		dispatch: func(ctx context.Context, d *HTTPAgentDispatcher, a *store.Agent) error {
			return d.DispatchAgentStart(ctx, a, "", true)
		},
	},
	{
		name:    "restart",
		phase:   string(state.PhaseRunning),
		running: true,
		seedRun: true,
		dispatch: func(ctx context.Context, d *HTTPAgentDispatcher, a *store.Agent) error {
			return d.DispatchAgentRestart(ctx, a)
		},
	},
}

func newSkewCompatFixture(t *testing.T, op skewCompatOp, transport string, brokerHandler http.Handler, mgr *credentialStartManager) *skewCompatFixture {
	t.Helper()
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("HOME", home)
	workDir := t.TempDir()
	t.Chdir(workDir)

	const slug, name = "e2e-skew", "dev"
	projectID := tid("project-e2e-skew")
	scionDir := filepath.Join(workDir, ".scion")
	require.NoError(t, os.MkdirAll(scionDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(scionDir, "settings.yaml"), []byte(`schema_version: "1"
active_profile: local
profiles:
    local:
        runtime: mock
runtimes:
    mock:
        type: mock
`), 0o644))
	require.NoError(t, config.WriteProjectID(scionDir, projectID))

	endpoint := "http://control-channel.invalid"
	var brokerClient RuntimeBrokerClient
	switch transport {
	case "http":
		httpSrv := httptest.NewServer(brokerHandler)
		t.Cleanup(httpSrv.Close)
		endpoint = httpSrv.URL
		brokerClient = NewHTTPRuntimeBrokerClient()
	case "control-channel":
		brokerClient = &ControlChannelBrokerClient{
			manager: &handlerControlChannelTunnel{handler: brokerHandler},
			signer:  &mockBrokerSigner{},
		}
	default:
		t.Fatalf("unknown transport %q", transport)
	}

	s := createTestStore(t)
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projectID, Name: slug, Slug: slug}))
	brokerID := tid("broker-e2e-skew")
	require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID: brokerID, Name: "e2e-skew-broker", Slug: "e2e-skew-broker", Endpoint: endpoint, Status: store.BrokerStatusOnline,
	}))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: projectID, BrokerID: brokerID, BrokerName: "e2e-skew-broker",
		LocalPath: scionDir, Status: store.BrokerStatusOnline,
	}))

	a := &store.Agent{
		ID: tid("agent-e2e-skew"), Name: name, Slug: name, ProjectID: projectID, RuntimeBrokerID: brokerID,
		Phase:         op.phase,
		AppliedConfig: &store.AgentAppliedConfig{HarnessConfig: "claude"},
	}
	require.NoError(t, s.CreateAgent(ctx, a))
	if op.seedRun {
		_, err := s.SetAgentRunID(ctx, a.ID, "run-before", nil)
		require.NoError(t, err)
		a, err = s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
	}
	reconcileBuiltInRoles(ctx, s)
	seedAgentEdge(t, s, tid("user-e2e-skew"), a)
	if op.running && mgr != nil {
		mgr.run(name, "cid-before", projectID, scionDir, "run-before")
	}

	svc, err := NewAgentTokenService(AgentTokenConfig{})
	require.NoError(t, err)
	d := NewHTTPAgentDispatcherWithClient(s, brokerClient, false, slog.Default())
	d.SetTokenGenerator(runTokenGenerator{svc: svc})

	return &skewCompatFixture{
		store:      s,
		dispatcher: d,
		tokenSvc:   svc,
		agent:      a,
		mgr:        mgr,
	}
}

func newModernBrokerServer(t *testing.T) (*runtimebroker.Server, *credentialStartManager) {
	t.Helper()
	mgr := &credentialStartManager{}
	cfg := runtimebroker.DefaultServerConfig()
	cfg.BrokerAuthEnabled = false
	cfg.BrokerID = "e2e-skew-broker"
	cfg.BrokerName = "e2e-skew-broker"
	cfg.HubEndpoint = "https://hub.example"
	cfg.ForceRuntime = "mock"
	brokerSrv := runtimebroker.New(cfg, mgr, &runtime.MockRuntime{NameFunc: func() string { return "mock" }}, config.RuntimeBuildRecord{})
	return brokerSrv, mgr
}

// mutateJSONMap parses body as a JSON object, applies fn, and re-marshals it.
func mutateJSONMap(t *testing.T, body []byte, fn func(m map[string]any)) []byte {
	t.Helper()
	if len(bytes.TrimSpace(body)) == 0 {
		return body
	}
	var m map[string]any
	require.NoError(t, json.Unmarshal(body, &m), "body: %s", body)
	fn(m)
	out, err := json.Marshal(m)
	require.NoError(t, err)
	return out
}

func stripTokenRemoteFromMap(m map[string]any) {
	if cfg, ok := m["config"].(map[string]any); ok {
		if gc, ok := cfg["gitClone"].(map[string]any); ok {
			delete(gc, "tokenRemote")
		}
		if swc, ok := cfg["sharedWorkspaceClone"].(map[string]any); ok {
			delete(swc, "tokenRemote")
		}
	}
	if ws, ok := m["workspace"].(map[string]any); ok {
		if gc, ok := ws["gitClone"].(map[string]any); ok {
			delete(gc, "tokenRemote")
		}
	}
}

// TestVersionSkewMatrix_HubBroker_NPlus1_NPlus1 verifies N+1 Hub <-> N+1 Broker
// across create, start, resume, and restart over both HTTP and control-channel
// transports: hubCapabilities & hubVersion are delivered on the wire,
// SCION_BROKER_CAPABILITIES includes git-token-remote, and no skew warnings are emitted.
func TestVersionSkewMatrix_HubBroker_NPlus1_NPlus1(t *testing.T) {
	for _, transport := range []string{"http", "control-channel"} {
		for _, op := range skewCompatOps {
			t.Run(transport+"/"+op.name, func(t *testing.T) {
				brokerSrv, mgr := newModernBrokerServer(t)
				handler, wire := wrapWireHandler(brokerSrv.Handler(), nil)
				f := newSkewCompatFixture(t, op, transport, handler, mgr)

				require.NoError(t, op.dispatch(context.Background(), f.dispatcher, f.agent))

				req := wire.last(t)
				var sent struct {
					HubVersion      string   `json:"hubVersion"`
					HubCapabilities []string `json:"hubCapabilities"`
				}
				require.NoError(t, json.Unmarshal(req.Body, &sent), "wire body: %s", req.Body)
				assert.Equal(t, api.CurrentHubCapabilities(), sent.HubCapabilities, "hubCapabilities on wire")
				assert.Equal(t, hubBuildToken(), sent.HubVersion, "hubVersion on wire")

				opts := mgr.lastStart(t)
				require.NotEmpty(t, opts.HubIssuedToken, "agent received no hub-issued credential")
				claims, err := f.tokenSvc.ValidateAgentToken(opts.HubIssuedToken)
				require.NoError(t, err)
				assert.Equal(t, f.agent.ID, claims.Subject)
				assert.Equal(t, opts.RunID, claims.RunID)
				assert.Equal(t, op.resume, opts.Resume)
				_, plainTokenInEnv := opts.Env[startCredentialEnvKey]
				assert.False(t, plainTokenInEnv, "SCION_AUTH_TOKEN must never leak into plain agent env")

				brokerCaps := opts.Env[api.EnvBrokerCapabilities]
				assert.True(t, api.HasEnvCapability(brokerCaps, api.BrokerImageCapGitTokenRemote),
					"%s = %q must include %q", api.EnvBrokerCapabilities, brokerCaps, api.BrokerImageCapGitTokenRemote)
				assert.True(t, api.HasEnvCapability(brokerCaps, api.BrokerImageCapNetnsSetup),
					"%s = %q must include %q", api.EnvBrokerCapabilities, brokerCaps, api.BrokerImageCapNetnsSetup)
				if wantVer := version.Short(); wantVer != "" {
					assert.Equal(t, wantVer, opts.Env[api.EnvBrokerVersion])
				}

				var resp runtimebroker.CreateAgentResponse
				require.NoError(t, json.Unmarshal(req.Resp, &resp), "resp body: %s", req.Resp)
				if resp.Agent != nil {
					for _, w := range resp.Agent.Warnings {
						assert.NotContains(t, w, "version skew", "unexpected skew warning: %q", w)
						assert.NotContains(t, w, "SCION_AUTH_TOKEN", "unexpected auth token warning: %q", w)
					}
				}
			})
		}
	}
}

// TestVersionSkewMatrix_HubBroker_NPlus1_N verifies N+1 Hub -> simulated legacy
// N Broker across create, start, resume, and restart over both HTTP and
// control-channel transports: the N+1 Hub sends hubCapabilities and hubVersion,
// and the legacy Broker ignores those unknown JSON fields without error.
func TestVersionSkewMatrix_HubBroker_NPlus1_N(t *testing.T) {
	for _, transport := range []string{"http", "control-channel"} {
		for _, op := range skewCompatOps {
			t.Run(transport+"/"+op.name, func(t *testing.T) {
				legacyHandler := newSimulatedLegacyBrokerHandler(t)
				handler, wire := wrapWireHandler(legacyHandler, nil)
				f := newSkewCompatFixture(t, op, transport, handler, nil)

				require.NoError(t, op.dispatch(context.Background(), f.dispatcher, f.agent))

				req := wire.last(t)
				var sent struct {
					HubVersion      string   `json:"hubVersion"`
					HubCapabilities []string `json:"hubCapabilities"`
				}
				require.NoError(t, json.Unmarshal(req.Body, &sent), "wire body: %s", req.Body)
				assert.Equal(t, api.CurrentHubCapabilities(), sent.HubCapabilities)
				assert.Equal(t, hubBuildToken(), sent.HubVersion)

				got, err := f.store.GetAgent(context.Background(), f.agent.ID)
				require.NoError(t, err)
				assert.NotEmpty(t, got.RunID)
				assert.NotEqual(t, "run-before", got.RunID)
			})
		}
	}
}

// TestVersionSkewMatrix_HubBroker_N_N verifies simulated legacy N Hub <->
// simulated legacy N Broker across create, start, resume, and restart over both
// HTTP and control-channel transports: neither hubCapabilities/hubVersion nor
// envClassifications/tokenRemote are present, and dispatch succeeds cleanly.
func TestVersionSkewMatrix_HubBroker_N_N(t *testing.T) {
	for _, transport := range []string{"http", "control-channel"} {
		for _, op := range skewCompatOps {
			t.Run(transport+"/"+op.name, func(t *testing.T) {
				legacyHandler := newSimulatedLegacyBrokerHandler(t)
				handler, wire := wrapWireHandler(legacyHandler, func(_, _ string, body []byte) []byte {
					return mutateJSONMap(t, body, func(m map[string]any) {
						delete(m, "hubCapabilities")
						delete(m, "hubVersion")
						delete(m, "envClassifications")
						stripTokenRemoteFromMap(m)
					})
				})
				f := newSkewCompatFixture(t, op, transport, handler, nil)

				require.NoError(t, op.dispatch(context.Background(), f.dispatcher, f.agent))

				req := wire.last(t)
				var raw map[string]any
				require.NoError(t, json.Unmarshal(req.Body, &raw))
				assert.NotContains(t, raw, "hubCapabilities")
				assert.NotContains(t, raw, "hubVersion")
				assert.NotContains(t, raw, "envClassifications")

				got, err := f.store.GetAgent(context.Background(), f.agent.ID)
				require.NoError(t, err)
				assert.NotEmpty(t, got.RunID)
				assert.NotEqual(t, "run-before", got.RunID)
			})
		}
	}
}

// TestVersionSkewMatrix_HubBroker_N_NPlus1 verifies simulated legacy N Hub ->
// modern N+1 Broker across create, start, resume, and restart over both HTTP
// and control-channel transports:
//  1. Unclassified SCION_AUTH_TOKEN fails closed with HTTP 412 (hub_version_skew)
//     and never invokes Manager.Start or leaks the token value.
//  2. When the Hub omits git_token_remote and TokenRemote, the Broker omits
//     git-token-remote from SCION_BROKER_CAPABILITIES so sciontool stays
//     non-destructive.
func TestVersionSkewMatrix_HubBroker_N_NPlus1(t *testing.T) {
	for _, transport := range []string{"http", "control-channel"} {
		for _, op := range skewCompatOps {
			t.Run(transport+"/"+op.name+"/unclassified_auth_token_fails_closed_412", func(t *testing.T) {
				brokerSrv, mgr := newModernBrokerServer(t)
				var leakedToken string
				handler, wire := wrapWireHandler(brokerSrv.Handler(), func(_, path string, body []byte) []byte {
					return mutateJSONMap(t, body, func(m map[string]any) {
						delete(m, "hubCapabilities")
						delete(m, "hubVersion")
						delete(m, "envClassifications")
						stripTokenRemoteFromMap(m)
						// On create, a legacy Hub that sent SCION_AUTH_TOKEN only in
						// resolvedEnv without agentToken or envClassifications must
						// also hit the fail-closed 412 hub_version_skew refusal.
						if path == "/api/v1/agents" {
							if tok, ok := m["agentToken"].(string); ok && tok != "" {
								leakedToken = tok
								delete(m, "agentToken")
								envMap, _ := m["resolvedEnv"].(map[string]any)
								if envMap == nil {
									envMap = map[string]any{}
								}
								envMap[startCredentialEnvKey] = tok
								m["resolvedEnv"] = envMap
							}
						} else if envMap, ok := m["resolvedEnv"].(map[string]any); ok {
							if tok, ok := envMap[startCredentialEnvKey].(string); ok {
								leakedToken = tok
							}
						}
					})
				})
				f := newSkewCompatFixture(t, op, transport, handler, mgr)

				err := op.dispatch(context.Background(), f.dispatcher, f.agent)
				require.Error(t, err, "expected 412 hub_version_skew refusal")
				assert.Contains(t, err.Error(), "412")
				if leakedToken != "" {
					assert.NotContains(t, err.Error(), leakedToken, "error text must never leak token value")
				}

				req := wire.last(t)
				assert.Equal(t, http.StatusPreconditionFailed, req.Status, "resp: %s", req.Resp)
				var errResp runtimebroker.ErrorResponse
				require.NoError(t, json.Unmarshal(req.Resp, &errResp), "resp: %s", req.Resp)
				assert.Equal(t, runtimebroker.ErrCodeHubVersionSkew, errResp.Error.Code)
				if leakedToken != "" {
					assert.NotContains(t, string(req.Resp), leakedToken, "broker error response must never leak token value")
				}

				mgr.startMu.Lock()
				startCalls := len(mgr.starts)
				mgr.startMu.Unlock()
				assert.Equal(t, 0, startCalls, "broker must refuse before calling Manager.Start")
			})

			t.Run(transport+"/"+op.name+"/missing_git_token_remote_omits_broker_cap", func(t *testing.T) {
				brokerSrv, mgr := newModernBrokerServer(t)
				handler, wire := wrapWireHandler(brokerSrv.Handler(), func(_, _ string, body []byte) []byte {
					return mutateJSONMap(t, body, func(m map[string]any) {
						// Simulate a pre-Phase-1 (#4338) Hub that classifies
						// SCION_AUTH_TOKEN (or uses agentToken on create) but
						// does not advertise hubCapabilities or send TokenRemote.
						delete(m, "hubCapabilities")
						delete(m, "hubVersion")
						stripTokenRemoteFromMap(m)
					})
				})
				f := newSkewCompatFixture(t, op, transport, handler, mgr)

				require.NoError(t, op.dispatch(context.Background(), f.dispatcher, f.agent))

				req := wire.last(t)
				var raw map[string]any
				require.NoError(t, json.Unmarshal(req.Body, &raw))
				assert.NotContains(t, raw, "hubCapabilities")

				opts := mgr.lastStart(t)
				brokerCaps := opts.Env[api.EnvBrokerCapabilities]
				assert.False(t, api.HasEnvCapability(brokerCaps, api.BrokerImageCapGitTokenRemote),
					"%s = %q must omit %q when Hub lacks git_token_remote and TokenRemote",
					api.EnvBrokerCapabilities, brokerCaps, api.BrokerImageCapGitTokenRemote)
				assert.True(t, api.HasEnvCapability(brokerCaps, api.BrokerImageCapNetnsSetup),
					"%s = %q must still advertise %q",
					api.EnvBrokerCapabilities, brokerCaps, api.BrokerImageCapNetnsSetup)
			})
		}
	}
}

// TestVersionSkewMatrix_AgentToHub_StartupProvenanceAndWarnings verifies
// Agent (N vs. N+1) -> Hub (N vs. N+1) compatibility for initial StatusUpdate
// reportedRuntime and startupWarnings, heartbeat non-clobbering, and run-reset
// clearing on a new run.
func TestVersionSkewMatrix_AgentToHub_StartupProvenanceAndWarnings(t *testing.T) {
	t.Run("N+1_agent_to_N+1_hub_reports_once_heartbeat_preserves_new_run_clears", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()

		project := &store.Project{ID: tid("project-skew-prov"), Name: "SkewProv", Slug: "skew-prov"}
		require.NoError(t, s.CreateProject(ctx, project))
		a := &store.Agent{
			ID:        tid("agent-skew-prov-1"),
			Slug:      "agent-skew-prov-1",
			Name:      "agent-skew-prov-1",
			ProjectID: project.ID,
			Phase:     string(state.PhaseStarting),
		}
		require.NoError(t, s.CreateAgent(ctx, a))
		_, err := s.SetAgentRunID(ctx, a.ID, "run-1", nil)
		require.NoError(t, err)
		a.RunID = "run-1"

		validDigest := "sha256:" + strings.Repeat("a", 64)
		disp := &HTTPAgentDispatcher{store: s, log: slog.Default()}
		disp.recordReportedImageDigest(ctx, a, "run-1", validDigest)

		// Initial N+1 startup status update reports provenance and startup warnings.
		initRec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/status", store.AgentStatusUpdate{
			Phase:    string(state.PhaseRunning),
			Activity: string(state.ActivityInitializing),
			ReportedRuntime: &store.AgentReportedRuntime{
				ImageVersion:     "v0.14.0",
				ImageRevision:    "abc12345",
				SciontoolVersion: "v0.14.0",
				Capabilities:     []string{api.ImageCapNetnsSetup},
			},
			StartupWarnings: []string{
				"Broker did not advertise git-token-remote and SCION_GIT_TOKEN_REMOTE is unset; preserved existing git credential config",
			},
		})
		require.Equal(t, http.StatusOK, initRec.Code, initRec.Body.String())

		// Periodic heartbeat omits reportedRuntime & startupWarnings and must not clobber them.
		hbRec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/status", store.AgentStatusUpdate{
			Heartbeat: true,
		})
		require.Equal(t, http.StatusOK, hbRec.Code, hbRec.Body.String())

		getRec := doRequest(t, srv, http.MethodGet, "/api/v1/agents/"+a.ID, nil)
		require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
		var got store.Agent
		require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &got))
		require.NotNil(t, got.ReportedRuntime)
		assert.Equal(t, "v0.14.0", got.ReportedRuntime.ImageVersion)
		assert.Equal(t, "abc12345", got.ReportedRuntime.ImageRevision)
		assert.Equal(t, "v0.14.0", got.ReportedRuntime.SciontoolVersion)
		assert.Equal(t, []string{api.ImageCapNetnsSetup}, got.ReportedRuntime.Capabilities)
		assert.Equal(t, validDigest, got.ReportedImageDigest)
		assert.Equal(t, []string{
			"Broker did not advertise git-token-remote and SCION_GIT_TOKEN_REMOTE is unset; preserved existing git credential config",
		}, got.StartupWarnings)

		// Starting a new run clears prior run's provenance, digest, and warnings.
		_, err = s.SetAgentRunID(ctx, a.ID, "run-2", nil)
		require.NoError(t, err)
		afterRec := doRequest(t, srv, http.MethodGet, "/api/v1/agents/"+a.ID, nil)
		require.Equal(t, http.StatusOK, afterRec.Code, afterRec.Body.String())
		var after store.Agent
		require.NoError(t, json.Unmarshal(afterRec.Body.Bytes(), &after))
		assert.Nil(t, after.ReportedRuntime, "new run must clear prior run's reportedRuntime")
		assert.Empty(t, after.ReportedImageDigest, "new run must clear prior run's reportedImageDigest")
		assert.Empty(t, after.StartupWarnings, "new run must clear prior run's startupWarnings")
	})

	t.Run("N_agent_to_N+1_hub_omits_provenance_and_warnings_cleanly", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()

		project := &store.Project{ID: tid("project-skew-legacy-agent"), Name: "SkewLegacyAgent", Slug: "skew-legacy-agent"}
		require.NoError(t, s.CreateProject(ctx, project))
		a := &store.Agent{
			ID:        tid("agent-skew-legacy"),
			Slug:      "agent-skew-legacy",
			Name:      "agent-skew-legacy",
			ProjectID: project.ID,
			Phase:     string(state.PhaseStarting),
		}
		require.NoError(t, s.CreateAgent(ctx, a))
		_, err := s.SetAgentRunID(ctx, a.ID, "run-legacy-1", nil)
		require.NoError(t, err)

		// Legacy N agent payload: omits reportedRuntime and startupWarnings entirely.
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/status", map[string]any{
			"phase":    string(state.PhaseRunning),
			"activity": string(state.ActivityInitializing),
			"message":  "Agent started",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		getRec := doRequest(t, srv, http.MethodGet, "/api/v1/agents/"+a.ID, nil)
		require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
		var got store.Agent
		require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &got))
		assert.Nil(t, got.ReportedRuntime)
		assert.Empty(t, got.StartupWarnings)

		var raw map[string]any
		require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &raw))
		assert.NotContains(t, raw, "reportedRuntime")
		assert.NotContains(t, raw, "startupWarnings")
	})

	// Simulated legacy N Hub status endpoint whose struct lacks ReportedRuntime
	// and StartupWarnings, proving N+1 agent payloads degrade gracefully.
	type legacyHubStatusUpdate struct {
		Phase     string `json:"phase,omitempty"`
		Activity  string `json:"activity,omitempty"`
		Message   string `json:"message,omitempty"`
		Heartbeat bool   `json:"heartbeat,omitempty"`
	}
	legacyHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var upd legacyHubStatusUpdate
		if err := json.Unmarshal(body, &upd); err != nil {
			http.Error(w, "legacy hub decode error: "+err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "phase": upd.Phase})
	}))
	defer legacyHub.Close()

	for _, tc := range []struct {
		name    string
		payload store.AgentStatusUpdate
	}{
		{
			name: "N+1_agent_to_N_hub_ignores_unknown_fields_cleanly",
			payload: store.AgentStatusUpdate{
				Phase:    string(state.PhaseRunning),
				Activity: string(state.ActivityInitializing),
				Message:  "Agent started",
				ReportedRuntime: &store.AgentReportedRuntime{
					ImageVersion:     "v0.14.0",
					ImageRevision:    "abc12345",
					SciontoolVersion: "v0.14.0",
					Capabilities:     []string{api.ImageCapNetnsSetup},
				},
				StartupWarnings: []string{"Broker did not advertise git-token-remote"},
			},
		},
		{
			name: "N_agent_to_N_hub_succeeds",
			payload: store.AgentStatusUpdate{
				Phase:    string(state.PhaseRunning),
				Activity: string(state.ActivityInitializing),
				Message:  "Agent started",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.payload)
			require.NoError(t, err)
			resp, err := http.Post(legacyHub.URL+"/api/v1/agents/agent-1/status", "application/json", bytes.NewReader(raw))
			require.NoError(t, err)
			defer resp.Body.Close()
			assert.Equal(t, http.StatusOK, resp.StatusCode)
		})
	}
}
