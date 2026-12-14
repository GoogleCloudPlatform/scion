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

package runtimebroker

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
)

func TestBuildStartContext_BrokerCapabilitiesStrippedAndGated(t *testing.T) {
	tests := []struct {
		name               string
		in                 startContextInputs
		wantGitTokenRemote bool
	}{
		{
			name: "modern hub advertises git_token_remote and spoofed caller values stripped",
			in: startContextInputs{
				Name:            "agent-modern-hub",
				HubEndpoint:     "https://hub.example",
				AgentToken:      "fake.hub.token",
				HubCapabilities: []string{api.HubCapEnvClassifications, api.HubCapGitTokenRemote},
				ResolvedEnv: map[string]string{
					api.EnvBrokerCapabilities: "spoofed-cap",
					api.EnvBrokerVersion:      "spoofed-version",
				},
				Config: &CreateAgentConfig{
					Env: []string{
						api.EnvBrokerCapabilities + "=spoofed-from-config",
						api.EnvBrokerVersion + "=0.0.0-spoof",
					},
				},
			},
			wantGitTokenRemote: true,
		},
		{
			name: "older hub omits HubCapabilities and TokenRemote -> omits git-token-remote",
			in: startContextInputs{
				Name:        "agent-old-hub",
				HubEndpoint: "https://hub.example",
				AgentToken:  "fake.hub.token",
				ResolvedEnv: map[string]string{
					api.EnvBrokerCapabilities: api.BrokerImageCapGitTokenRemote,
				},
			},
			wantGitTokenRemote: false,
		},
		{
			name: "intermediate hub sends GitClone.TokenRemote without HubCapabilities -> advertises git-token-remote",
			in: startContextInputs{
				Name:        "agent-intermediate-hub",
				HubEndpoint: "https://hub.example",
				AgentToken:  "fake.hub.token",
				Config: &CreateAgentConfig{
					GitClone: &api.GitCloneConfig{
						URL:         "https://github.com/org/repo.git",
						TokenRemote: "https://github.com/org/repo.git",
					},
				},
			},
			wantGitTokenRemote: true,
		},
		{
			name: "intermediate hub sends SharedWorkspaceClone.TokenRemote without HubCapabilities -> advertises git-token-remote",
			in: startContextInputs{
				Name:        "agent-intermediate-shared-hub",
				HubEndpoint: "https://hub.example",
				AgentToken:  "fake.hub.token",
				Config: &CreateAgentConfig{
					SharedWorkspace: true,
					SharedWorkspaceClone: &api.GitCloneConfig{
						URL:         "https://github.com/org/repo.git",
						TokenRemote: "https://github.com/org/repo.git",
					},
				},
			},
			wantGitTokenRemote: true,
		},
		{
			name: "local non-hub start advertises git-token-remote",
			in: startContextInputs{
				Name: "agent-local",
				Config: &CreateAgentConfig{
					Env: []string{
						api.EnvBrokerCapabilities + "=spoofed",
						api.EnvBrokerVersion + "=spoofed",
					},
				},
			},
			wantGitTokenRemote: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearSCIONEnv(t)
			cfg := DefaultServerConfig()
			cfg.StateDir = t.TempDir()
			srv := newTestServerForStartContext(t, cfg)

			in := tc.in
			in.HTTPRequest = httptest.NewRequest(http.MethodPost, "/api/v1/agents", nil)
			in.Operation = opCreate

			sc, err := srv.buildStartContext(context.Background(), in)
			if err != nil {
				t.Fatalf("buildStartContext: %v", err)
			}

			gotCaps := sc.Opts.Env[api.EnvBrokerCapabilities]
			if strings.Contains(gotCaps, "spoofed") {
				t.Errorf("caller-supplied %s leaked into container env: %q", api.EnvBrokerCapabilities, gotCaps)
			}
			if !api.HasEnvCapability(gotCaps, api.BrokerImageCapNetnsSetup) {
				t.Errorf("%s = %q, want %q present", api.EnvBrokerCapabilities, gotCaps, api.BrokerImageCapNetnsSetup)
			}
			gotHasGit := api.HasEnvCapability(gotCaps, api.BrokerImageCapGitTokenRemote)
			if gotHasGit != tc.wantGitTokenRemote {
				t.Errorf("%s = %q (has %s = %v), want %v", api.EnvBrokerCapabilities, gotCaps, api.BrokerImageCapGitTokenRemote, gotHasGit, tc.wantGitTokenRemote)
			}

			gotVer := sc.Opts.Env[api.EnvBrokerVersion]
			if strings.Contains(gotVer, "spoof") {
				t.Errorf("caller-supplied %s leaked into container env: %q", api.EnvBrokerVersion, gotVer)
			}
			if wantVer := version.Short(); wantVer != "" && gotVer != wantVer {
				t.Errorf("%s = %q, want %q", api.EnvBrokerVersion, gotVer, wantVer)
			}
		})
	}
}

func TestDroppedNonHubAuthToken_WarnsAndSurfacesInAgentResponse(t *testing.T) {
	const hubToken = "fake.hub.issued.token"
	const configToken = "fake.user.config.token"

	for _, tc := range []struct {
		name string
		path string
		body map[string]any
	}{
		{
			name: "start",
			path: "/api/v1/agents/test-agent-2/start",
			body: map[string]any{
				"resolvedEnv": map[string]string{
					"SCION_AUTH_TOKEN": hubToken,
				},
				"envClassifications": map[string]api.EnvKind{
					"SCION_AUTH_TOKEN": api.EnvKindSecretBootstrap,
				},
				"hubCapabilities": api.CurrentHubCapabilities(),
			},
		},
		{
			name: "restart",
			path: "/api/v1/agents/test-agent-1/restart",
			body: map[string]any{
				"resolvedEnv": map[string]string{
					"SCION_AUTH_TOKEN": hubToken,
				},
				"envClassifications": map[string]api.EnvKind{
					"SCION_AUTH_TOKEN": api.EnvKindSecretBootstrap,
				},
				"hubCapabilities": api.CurrentHubCapabilities(),
			},
		},
	} {
		t.Run(tc.name+"_clean_no_warning", func(t *testing.T) {
			srv := newTestServer(t)
			data, err := json.Marshal(tc.body)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(data))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)
			if w.Code != http.StatusAccepted {
				t.Fatalf("status = %d, want 202: %s", w.Code, w.Body.String())
			}
			var resp CreateAgentResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if resp.Agent != nil && slices.Contains(resp.Agent.Warnings, ignoredNonHubAuthTokenWarning) {
				t.Errorf("unexpected warning on clean hub-issued token: %v", resp.Agent.Warnings)
			}
		})
	}

	t.Run("create_config_env_token_warns_and_never_leaks", func(t *testing.T) {
		var logBuf bytes.Buffer
		srv := newTestServer(t)
		srv.agentLifecycleLog = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		body := CreateAgentRequest{
			ID:              "agent-warn-id",
			Name:            "agent-warn",
			Slug:            "agent-warn",
			AgentToken:      hubToken,
			HubCapabilities: api.CurrentHubCapabilities(),
			Config: &CreateAgentConfig{
				Env: []string{"SCION_AUTH_TOKEN=" + configToken},
			},
		}
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201: %s", w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), configToken) || strings.Contains(w.Body.String(), hubToken) {
			t.Error("response body leaked a token value")
		}
		if strings.Contains(logBuf.String(), configToken) || strings.Contains(logBuf.String(), hubToken) {
			t.Error("broker log leaked a token value")
		}
		if !strings.Contains(logBuf.String(), "level=WARN") {
			t.Errorf("expected WARN log entry for dropped SCION_AUTH_TOKEN, got:\n%s", logBuf.String())
		}
		var resp CreateAgentResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if resp.Agent == nil || !slices.Contains(resp.Agent.Warnings, ignoredNonHubAuthTokenWarning) {
			t.Errorf("Agent.Warnings = %v, want %q", resp.Agent, ignoredNonHubAuthTokenWarning)
		}
	})
}

func TestBuildStartContext_BrokerEnvSpoofResistanceAllOperations(t *testing.T) {
	ops := []struct {
		name string
		op   startOperation
	}{
		{name: "create", op: opCreate},
		{name: "start", op: opHTTPStart},
		{name: "restart", op: opHTTPRestart},
	}

	versionCases := []struct {
		name       string
		setVersion string
		setCommit  string
	}{
		{name: "explicit_version", setVersion: "v0.14.0-broker", setCommit: ""},
		{name: "empty_version_and_commit", setVersion: "", setCommit: ""},
	}

	for _, vc := range versionCases {
		for _, oc := range ops {
			t.Run(vc.name+"/"+oc.name, func(t *testing.T) {
				clearSCIONEnv(t)
				origVer, origCommit := version.Version, version.Commit
				version.Version = vc.setVersion
				version.Commit = vc.setCommit
				t.Cleanup(func() {
					version.Version = origVer
					version.Commit = origCommit
				})

				cfg := DefaultServerConfig()
				cfg.StateDir = t.TempDir()
				srv := newTestServerForStartContext(t, cfg)

				in := startContextInputs{
					Name:        "agent-spoof-" + oc.name,
					ProjectPath: t.TempDir(),
					Operation:   oc.op,
					HubEndpoint: "https://hub.example",
					AgentToken:  "fake.hub.token",
					// Deliberately omit HubCapabilities so git-token-remote must
					// NOT be advertised even when caller tries to spoof it.
					ResolvedEnv: map[string]string{
						api.EnvBrokerCapabilities: api.BrokerImageCapGitTokenRemote + ",spoof-resolved",
						api.EnvBrokerVersion:      "v9.9.9-spoof-resolved",
					},
					Config: &CreateAgentConfig{
						Env: []string{
							api.EnvBrokerCapabilities + "=" + api.BrokerImageCapGitTokenRemote + ",spoof-config",
							api.EnvBrokerVersion + "=v9.9.9-spoof-config",
						},
					},
					HTTPRequest: httptest.NewRequest(http.MethodPost, "/api/v1/agents", nil),
				}

				sc, err := srv.buildStartContext(context.Background(), in)
				if err != nil {
					t.Fatalf("buildStartContext: %v", err)
				}

				gotCaps := sc.Opts.Env[api.EnvBrokerCapabilities]
				if strings.Contains(gotCaps, "spoof") {
					t.Errorf("caller-supplied %s leaked into container env: %q", api.EnvBrokerCapabilities, gotCaps)
				}
				if api.HasEnvCapability(gotCaps, api.BrokerImageCapGitTokenRemote) {
					t.Errorf("caller-spoofed %s bypassed hub-capability gate: %q", api.BrokerImageCapGitTokenRemote, gotCaps)
				}
				if !api.HasEnvCapability(gotCaps, api.BrokerImageCapNetnsSetup) {
					t.Errorf("%s = %q, want %q present", api.EnvBrokerCapabilities, gotCaps, api.BrokerImageCapNetnsSetup)
				}

				gotVer := sc.Opts.Env[api.EnvBrokerVersion]
				if strings.Contains(gotVer, "spoof") {
					t.Errorf("caller-supplied %s leaked into container env: %q", api.EnvBrokerVersion, gotVer)
				}
				wantVer := version.Short()
				if wantVer == "" {
					if _, present := sc.Opts.Env[api.EnvBrokerVersion]; present {
						t.Errorf("expected %s to be absent when version.Short() is empty, got %q", api.EnvBrokerVersion, gotVer)
					}
				} else if gotVer != wantVer {
					t.Errorf("%s = %q, want %q", api.EnvBrokerVersion, gotVer, wantVer)
				}
			})
		}
	}
}
