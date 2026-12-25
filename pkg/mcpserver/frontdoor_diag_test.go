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

package mcpserver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func collectFrontDoorOTelCounts(t *testing.T, reader *sdkmetric.ManualReader) map[FrontDoorRefusalKey]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("ManualReader.Collect: %v", err)
	}
	out := make(map[FrontDoorRefusalKey]int64)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != MetricFrontDoorRefusals {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("metric %s has unexpected data type %T", m.Name, m.Data)
			}
			for _, dp := range sum.DataPoints {
				var key FrontDoorRefusalKey
				for _, kv := range dp.Attributes.ToSlice() {
					switch kv.Key {
					case AttrFrontDoorStage:
						key.Stage = FrontDoorStage(kv.Value.AsString())
					case AttrFrontDoorHTTPStatus:
						key.HTTPStatus = int(kv.Value.AsInt64())
					case AttrFrontDoorReason:
						key.Reason = FrontDoorRefusalReason(kv.Value.AsString())
					case AttrFrontDoorMethodCategory:
						key.MethodCategory = FrontDoorMethodCategory(kv.Value.AsString())
					case AttrFrontDoorCause:
						key.Cause = FrontDoorRefusalCause(kv.Value.AsString())
					default:
						t.Errorf("unexpected OTel attribute key %q=%v on %s", kv.Key, kv.Value.String(), MetricFrontDoorRefusals)
					}
				}
				out[key] += dp.Value
			}
		}
	}
	return out
}

func parseJSONLogLines(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("unmarshal log line %q: %v", line, err)
		}
		lines = append(lines, obj)
	}
	return lines
}

func TestFrontDoorDiagnostics_AllRefusalPathsCountOnceAndPreserveResponses(t *testing.T) {
	agentJWT := makeFakeJWT(t, map[string]any{
		"iss":        "scion-hub",
		"aud":        []string{"scion-hub-api"},
		"sub":        "agent-1",
		"project_id": "proj-1",
		"scopes":     []string{"agent:status:update"},
	})

	type testCase struct {
		name          string
		method        string
		headers       map[string]string
		shuttingDown  bool
		expEnabled    bool
		expErr        error
		meHandler     http.HandlerFunc
		wantStatus    int
		wantErrCode   string
		wantErrMsg    string
		wantWWWAuth   string
		wantStage     FrontDoorStage
		wantReason    FrontDoorRefusalReason
		wantMethodCat FrontDoorMethodCategory
		wantCause     FrontDoorRefusalCause
	}

	cases := []testCase{
		{
			name:          "shutdown",
			method:        http.MethodPost,
			shuttingDown:  true,
			expEnabled:    true,
			wantStatus:    http.StatusServiceUnavailable,
			wantErrCode:   "service_unavailable",
			wantErrMsg:    "MCP server is shutting down",
			wantStage:     FrontDoorStageShutdown,
			wantReason:    FrontDoorReasonShuttingDown,
			wantMethodCat: FrontDoorMethodPost,
		},
		{
			name:          "disallowed origin",
			method:        http.MethodPost,
			headers:       map[string]string{"Origin": "https://evil.example.com"},
			expEnabled:    true,
			wantStatus:    http.StatusForbidden,
			wantErrCode:   "origin_not_allowed",
			wantErrMsg:    "Origin header is not in allowed_origins",
			wantStage:     FrontDoorStageOrigin,
			wantReason:    FrontDoorReasonOriginNotAllowed,
			wantMethodCat: FrontDoorMethodPost,
		},
		{
			name:          "missing credential",
			method:        http.MethodPost,
			expEnabled:    true,
			wantStatus:    http.StatusUnauthorized,
			wantErrCode:   "unauthorized",
			wantErrMsg:    "missing credential: provide Authorization: Bearer or X-Scion-Federation-Token",
			wantWWWAuth:   wwwAuthenticateHeader,
			wantStage:     FrontDoorStageCredential,
			wantReason:    FrontDoorReasonMissingCredential,
			wantMethodCat: FrontDoorMethodPost,
		},
		{
			name:   "ambiguous credentials",
			method: http.MethodGet,
			headers: map[string]string{
				"Authorization":       "Bearer scion_pat_abc",
				HeaderFederationToken: "fed-jwt",
			},
			expEnabled:    true,
			wantStatus:    http.StatusUnauthorized,
			wantErrCode:   "unauthorized",
			wantErrMsg:    "ambiguous credentials: provide only one of Authorization: Bearer or X-Scion-Federation-Token",
			wantWWWAuth:   wwwAuthenticateHeader,
			wantStage:     FrontDoorStageCredential,
			wantReason:    FrontDoorReasonAmbiguousCredentials,
			wantMethodCat: FrontDoorMethodGet,
		},
		{
			name:          "invalid auth scheme",
			method:        http.MethodDelete,
			headers:       map[string]string{"Authorization": "Basic dXNlcjpwYXNz"},
			expEnabled:    true,
			wantStatus:    http.StatusUnauthorized,
			wantErrCode:   "unauthorized",
			wantErrMsg:    "Authorization header must use Bearer scheme",
			wantWWWAuth:   wwwAuthenticateHeader,
			wantStage:     FrontDoorStageCredential,
			wantReason:    FrontDoorReasonInvalidAuthScheme,
			wantMethodCat: FrontDoorMethodDelete,
		},
		{
			name:          "dev token",
			method:        http.MethodOptions,
			headers:       map[string]string{"Authorization": "Bearer " + apiclient.DevTokenPrefix + "secret"},
			expEnabled:    true,
			wantStatus:    http.StatusUnauthorized,
			wantErrCode:   "unsupported_credential",
			wantErrMsg:    "dev token credentials are not accepted on the MCP endpoint",
			wantWWWAuth:   wwwAuthenticateHeader,
			wantStage:     FrontDoorStageCredential,
			wantReason:    FrontDoorReasonUnsupportedDevToken,
			wantMethodCat: FrontDoorMethodOptions,
		},
		{
			name:          "delegated agent token",
			method:        http.MethodPut,
			headers:       map[string]string{"Authorization": "Bearer scion_adt_secret"},
			expEnabled:    true,
			wantStatus:    http.StatusUnauthorized,
			wantErrCode:   "unsupported_credential",
			wantErrMsg:    "agent delegated credentials are not accepted on the MCP endpoint",
			wantWWWAuth:   wwwAuthenticateHeader,
			wantStage:     FrontDoorStageCredential,
			wantReason:    FrontDoorReasonUnsupportedDelegatedAgentTok,
			wantMethodCat: FrontDoorMethodOther,
		},
		{
			name:          "agent jwt",
			method:        http.MethodPost,
			headers:       map[string]string{"Authorization": "Bearer " + agentJWT},
			expEnabled:    true,
			wantStatus:    http.StatusUnauthorized,
			wantErrCode:   "unsupported_credential",
			wantErrMsg:    "agent JWT credentials are not accepted on the MCP endpoint",
			wantWWWAuth:   wwwAuthenticateHeader,
			wantStage:     FrontDoorStageCredential,
			wantReason:    FrontDoorReasonUnsupportedAgentJWT,
			wantMethodCat: FrontDoorMethodPost,
		},
		{
			name:          "experiment disabled",
			method:        http.MethodPost,
			headers:       map[string]string{"Authorization": "Bearer scion_pat_valid"},
			expEnabled:    false,
			wantStatus:    http.StatusNotFound,
			wantErrCode:   "not_found",
			wantErrMsg:    "MCP server experiment is not enabled",
			wantStage:     FrontDoorStageExperiment,
			wantReason:    FrontDoorReasonExperimentDisabled,
			wantMethodCat: FrontDoorMethodPost,
		},
		{
			name:          "experiment hub 401",
			method:        http.MethodPost,
			headers:       map[string]string{"Authorization": "Bearer scion_pat_expired"},
			expErr:        &apiclient.APIError{StatusCode: http.StatusUnauthorized, Message: "token expired"},
			wantStatus:    http.StatusUnauthorized,
			wantErrCode:   "unauthorized",
			wantErrMsg:    "token expired",
			wantWWWAuth:   wwwAuthenticateHeader,
			wantStage:     FrontDoorStageExperiment,
			wantReason:    FrontDoorReasonHubUnauthorized,
			wantMethodCat: FrontDoorMethodPost,
			wantCause:     FrontDoorCauseUpstream401,
		},
		{
			name:          "experiment hub 403",
			method:        http.MethodPost,
			headers:       map[string]string{"Authorization": "Bearer scion_pat_denied"},
			expErr:        &apiclient.APIError{StatusCode: http.StatusForbidden, Message: "access denied"},
			wantStatus:    http.StatusForbidden,
			wantErrCode:   "forbidden",
			wantErrMsg:    "access denied",
			wantStage:     FrontDoorStageExperiment,
			wantReason:    FrontDoorReasonHubForbidden,
			wantMethodCat: FrontDoorMethodPost,
			wantCause:     FrontDoorCauseUpstream403,
		},
		{
			name:          "experiment upstream proxy non-json 401",
			method:        http.MethodPost,
			headers:       map[string]string{"Authorization": "Bearer scion_pat_valid"},
			expErr:        &apiclient.APIError{StatusCode: http.StatusUnauthorized, NonJSONBody: true, Message: "<html>IAP denied</html>"},
			wantStatus:    http.StatusServiceUnavailable,
			wantErrCode:   "upstream_auth_failed",
			wantErrMsg:    "upstream Hub proxy rejected bridge transport credentials",
			wantStage:     FrontDoorStageExperiment,
			wantReason:    FrontDoorReasonUpstreamAuthFailed,
			wantMethodCat: FrontDoorMethodPost,
			wantCause:     FrontDoorCauseUpstream401,
		},
		{
			name:          "experiment check backend failure",
			method:        http.MethodPost,
			headers:       map[string]string{"Authorization": "Bearer scion_pat_valid"},
			expErr:        &url.Error{Op: "Get", URL: "http://10.0.0.1:8080/api/v1/experiments", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}},
			wantStatus:    http.StatusServiceUnavailable,
			wantErrCode:   "experiment_check_failed",
			wantErrMsg:    "unable to check MCP experiment status",
			wantStage:     FrontDoorStageExperiment,
			wantReason:    FrontDoorReasonExperimentCheckFailed,
			wantMethodCat: FrontDoorMethodPost,
			wantCause:     FrontDoorCauseConnectionRefused,
		},
		{
			name:       "principal hub 401",
			method:     http.MethodPost,
			headers:    map[string]string{"Authorization": "Bearer scion_pat_bad"},
			expEnabled: true,
			meHandler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{"code": "unauthorized", "message": "invalid token"},
				})
			},
			wantStatus:    http.StatusUnauthorized,
			wantErrCode:   "unauthorized",
			wantErrMsg:    "invalid token",
			wantWWWAuth:   wwwAuthenticateHeader,
			wantStage:     FrontDoorStagePrincipal,
			wantReason:    FrontDoorReasonHubUnauthorized,
			wantMethodCat: FrontDoorMethodPost,
			wantCause:     FrontDoorCauseUpstream401,
		},
		{
			name:       "principal hub 403",
			method:     http.MethodPost,
			headers:    map[string]string{"Authorization": "Bearer scion_pat_forbidden"},
			expEnabled: true,
			meHandler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{"code": "forbidden", "message": "account suspended"},
				})
			},
			wantStatus:    http.StatusForbidden,
			wantErrCode:   "forbidden",
			wantErrMsg:    "account suspended",
			wantStage:     FrontDoorStagePrincipal,
			wantReason:    FrontDoorReasonHubForbidden,
			wantMethodCat: FrontDoorMethodPost,
			wantCause:     FrontDoorCauseUpstream403,
		},
		{
			name:       "principal upstream proxy non-json 403",
			method:     http.MethodPost,
			headers:    map[string]string{"Authorization": "Bearer scion_pat_valid"},
			expEnabled: true,
			meHandler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte("<html>Cloud Run IAM denied</html>"))
			},
			wantStatus:    http.StatusServiceUnavailable,
			wantErrCode:   "upstream_auth_failed",
			wantErrMsg:    "upstream Hub proxy rejected bridge transport credentials",
			wantStage:     FrontDoorStagePrincipal,
			wantReason:    FrontDoorReasonUpstreamAuthFailed,
			wantMethodCat: FrontDoorMethodPost,
			wantCause:     FrontDoorCauseUpstream403,
		},
		{
			name:       "principal backend unavailable 500",
			method:     http.MethodPost,
			headers:    map[string]string{"Authorization": "Bearer scion_pat_valid"},
			expEnabled: true,
			meHandler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{"code": "internal_error", "message": "db down"},
				})
			},
			wantStatus:    http.StatusServiceUnavailable,
			wantErrCode:   "backend_unavailable",
			wantErrMsg:    "unable to verify credential with Hub",
			wantStage:     FrontDoorStagePrincipal,
			wantReason:    FrontDoorReasonBackendUnavailable,
			wantMethodCat: FrontDoorMethodPost,
			wantCause:     FrontDoorCauseUpstream5xx,
		},
		{
			name:       "oauth resource mismatch",
			method:     http.MethodPost,
			headers:    map[string]string{"Authorization": "Bearer " + oauthAccessTokenPrefix + "secret"},
			expEnabled: true,
			meHandler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":             "user-123",
					"email":          "alice@example.com",
					"role":           "member",
					"status":         "active",
					"credentialKind": "oauth",
					"oauthResource":  "https://other-mcp.example.com/mcp",
				})
			},
			wantStatus:    http.StatusUnauthorized,
			wantErrCode:   "invalid_token",
			wantErrMsg:    "OAuth access token resource does not match this MCP server",
			wantWWWAuth:   `Bearer realm="scion-mcp", error="invalid_token"`,
			wantStage:     FrontDoorStageOAuthResource,
			wantReason:    FrontDoorReasonOAuthResourceMismatch,
			wantMethodCat: FrontDoorMethodPost,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

			var logBuf lockedBuffer
			logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

			fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/auth/me" && tc.meHandler != nil {
					tc.meHandler(w, r)
					return
				}
				w.WriteHeader(http.StatusNotFound)
			})

			backend := NewBackend(BackendOptions{
				HubBaseURL: "http://in-process",
				Transport:  &InProcessTransport{Handler: fakeHub},
				ExperimentChecker: func(_ context.Context, _ Credential, name string) (bool, error) {
					if name != experiments.MCPServer {
						return false, nil
					}
					if tc.expErr != nil {
						return false, tc.expErr
					}
					return tc.expEnabled, nil
				},
				DisableTransportAuth: true,
			})

			srv, err := New(Options{
				PublicURL:      "https://mcp.example.com/mcp",
				AllowedOrigins: []string{"https://allowed.example.com"},
				Backend:        backend,
				Logger:         logger,
				MeterProvider:  mp,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if tc.shuttingDown {
				srv.BeginShutdown()
			}

			req := httptest.NewRequest(tc.method, "/mcp", strings.NewReader(`{}`))
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			// Verify response status, headers, and JSON body are unchanged.
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", ct)
			}
			if got := rec.Header().Get("WWW-Authenticate"); got != tc.wantWWWAuth {
				t.Errorf("WWW-Authenticate = %q, want %q", got, tc.wantWWWAuth)
			}
			var body map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode JSON body: %v (raw=%s)", err, rec.Body.String())
			}
			if body["error"] != tc.wantErrCode {
				t.Errorf("body.error = %q, want %q", body["error"], tc.wantErrCode)
			}
			if body["message"] != tc.wantErrMsg {
				t.Errorf("body.message = %q, want %q", body["message"], tc.wantErrMsg)
			}

			wantKey := FrontDoorRefusalKey{
				Stage:          tc.wantStage,
				HTTPStatus:     tc.wantStatus,
				Reason:         tc.wantReason,
				MethodCategory: tc.wantMethodCat,
				Cause:          tc.wantCause,
			}

			// Verify in-process counter incremented exactly once with expected key.
			snap := srv.FrontDoorRefusalSnapshot()
			if len(snap) != 1 || snap[wantKey] != 1 {
				t.Errorf("in-process snapshot = %+v, want {%+v: 1}", snap, wantKey)
			}
			if got := srv.FrontDoorRefusalTotal(); got != 1 {
				t.Errorf("FrontDoorRefusalTotal = %d, want 1", got)
			}

			// Verify OTel counter incremented exactly once with expected attributes.
			otelCounts := collectFrontDoorOTelCounts(t, reader)
			if len(otelCounts) != 1 || otelCounts[wantKey] != 1 {
				t.Errorf("OTel counts = %+v, want {%+v: 1}", otelCounts, wantKey)
			}

			// Verify sanitized log line emitted once with expected closed-enum fields.
			lines := parseJSONLogLines(t, logBuf.String())
			if len(lines) != 1 {
				t.Fatalf("log line count = %d, want 1; raw:\n%s", len(lines), logBuf.String())
			}
			line := lines[0]
			if line["msg"] != "mcp front-door refusal" {
				t.Errorf("log msg = %v, want %q", line["msg"], "mcp front-door refusal")
			}
			if line[AttrFrontDoorStage] != string(tc.wantStage) {
				t.Errorf("log stage = %v, want %q", line[AttrFrontDoorStage], tc.wantStage)
			}
			if int(line[AttrFrontDoorHTTPStatus].(float64)) != tc.wantStatus {
				t.Errorf("log http_status = %v, want %d", line[AttrFrontDoorHTTPStatus], tc.wantStatus)
			}
			if line[AttrFrontDoorReason] != string(tc.wantReason) {
				t.Errorf("log reason = %v, want %q", line[AttrFrontDoorReason], tc.wantReason)
			}
			if line[AttrFrontDoorMethodCategory] != string(tc.wantMethodCat) {
				t.Errorf("log method_category = %v, want %q", line[AttrFrontDoorMethodCategory], tc.wantMethodCat)
			}
			if tc.wantCause == FrontDoorCauseNone {
				if _, present := line[AttrFrontDoorCause]; present {
					t.Errorf("log unexpectedly included cause=%v for non-Hub refusal", line[AttrFrontDoorCause])
				}
			} else if line[AttrFrontDoorCause] != string(tc.wantCause) {
				t.Errorf("log cause = %v, want %q", line[AttrFrontDoorCause], tc.wantCause)
			}
		})
	}
}

func TestFrontDoorDiagnostics_IntegrationComparison_EmbeddedAndStandalone(t *testing.T) {
	modes := []string{"embedded", "standalone"}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			const (
				validToken   = "scion_pat_valid_user"
				expiredToken = "scion_pat_expired_user"
			)

			var toolDenialMode atomic.Bool
			fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/experiments":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"experiments": map[string]bool{
							experiments.MCPServer: true,
						},
					})
				case "/api/v1/auth/me":
					if r.Header.Get("Authorization") != "Bearer "+validToken {
						w.WriteHeader(http.StatusUnauthorized)
						_ = json.NewEncoder(w).Encode(map[string]any{
							"error": map[string]any{"code": "unauthorized", "message": "token expired"},
						})
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id":          "user-1",
						"email":       "alice@example.com",
						"displayName": "Alice",
						"role":        "member",
						"status":      "active",
					})
				default:
					if strings.HasSuffix(r.URL.Path, "/message") {
						if toolDenialMode.Load() {
							w.WriteHeader(http.StatusForbidden)
							_ = json.NewEncoder(w).Encode(map[string]any{
								"error": map[string]any{"code": "forbidden", "message": "message policy denied"},
							})
							return
						}
						_ = json.NewEncoder(w).Encode(map[string]any{
							"message_id":      "msg-1",
							"conversation_id": "conv-1",
							"status":          "delivered",
							"agent":           "echo-1",
							"cursor":          "cur-1",
						})
						return
					}
					w.WriteHeader(http.StatusNotFound)
				}
			})

			var backendOpts BackendOptions
			if mode == "embedded" {
				backendOpts = BackendOptions{
					HubBaseURL: "http://in-process",
					Transport:  &InProcessTransport{Handler: fakeHub},
					ExperimentChecker: func(_ context.Context, _ Credential, name string) (bool, error) {
						return name == experiments.MCPServer, nil
					},
					DisableTransportAuth: true,
				}
			} else {
				hubTS := httptest.NewServer(fakeHub)
				t.Cleanup(hubTS.Close)
				backendOpts = BackendOptions{
					HubBaseURL:           hubTS.URL,
					DisableTransportAuth: true,
				}
			}

			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

			var logBuf lockedBuffer
			logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

			srv, err := New(Options{
				Backend:       NewBackend(backendOpts),
				Logger:        logger,
				MeterProvider: mp,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			mcpTS := httptest.NewServer(srv.Handler())
			t.Cleanup(mcpTS.Close)

			postRaw := func(headers map[string]string, body string) *http.Response {
				req, err := http.NewRequest(http.MethodPost, mcpTS.URL+"/mcp", strings.NewReader(body))
				if err != nil {
					t.Fatalf("NewRequest: %v", err)
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json, text/event-stream")
				for k, v := range headers {
					req.Header.Set(k, v)
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatalf("Do: %v", err)
				}
				return resp
			}

			initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test-client","version":"0.1"}}}`

			// 1. Missing credential refusal -> increments counter once.
			r1 := postRaw(nil, initBody)
			_ = r1.Body.Close()
			if r1.StatusCode != http.StatusUnauthorized {
				t.Fatalf("missing cred: status = %d, want 401", r1.StatusCode)
			}

			// 2. Failed principal resolution -> increments counter once.
			r2 := postRaw(map[string]string{"Authorization": "Bearer " + expiredToken}, initBody)
			_ = r2.Body.Close()
			if r2.StatusCode != http.StatusUnauthorized {
				t.Fatalf("expired cred: status = %d, want 401", r2.StatusCode)
			}

			// 3. Authorized call via MCP client -> does NOT increment front-door refusal counter.
			ctx := context.Background()
			cl := mcp.NewClient(&mcp.Implementation{Name: "diag-test-client", Version: "1.0"}, nil)
			hc := &http.Client{
				Transport: &staticHeaderTransport{
					base:    http.DefaultTransport,
					headers: map[string]string{"Authorization": "Bearer " + validToken},
				},
			}
			session, err := cl.Connect(ctx, &mcp.StreamableClientTransport{
				Endpoint:   mcpTS.URL + "/mcp",
				HTTPClient: hc,
			}, nil)
			if err != nil {
				t.Fatalf("Connect: %v", err)
			}
			t.Cleanup(func() { _ = session.Close() })

			okRes, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name: "send_message",
				Arguments: map[string]any{
					"project": "11111111-1111-1111-1111-111111111111",
					"agent":   "echo-1",
					"text":    "hello",
				},
			})
			if err != nil {
				t.Fatalf("authorized CallTool: %v", err)
			}
			if okRes.IsError {
				t.Fatalf("expected authorized CallTool IsError=false, got content=%+v", okRes.Content)
			}

			// 4. Dispatched tool error returning HTTP 200 with isError=true ->
			// MUST NOT increment front-door refusal counter.
			toolDenialMode.Store(true)
			deniedReqBody := `{"jsonrpc":"2.0","id":42,"method":"tools/call","params":{"name":"send_message","arguments":{"project":"11111111-1111-1111-1111-111111111111","agent":"echo-1","text":"blocked"}}}`
			r4 := postRaw(map[string]string{"Authorization": "Bearer " + validToken}, deniedReqBody)
			r4Body, _ := io.ReadAll(r4.Body)
			_ = r4.Body.Close()
			if r4.StatusCode != http.StatusOK {
				t.Fatalf("dispatched tool error: HTTP status = %d, want 200 (body=%s)", r4.StatusCode, string(r4Body))
			}
			if !strings.Contains(string(r4Body), `"isError":true`) {
				t.Fatalf("dispatched tool error: expected isError:true in body, got %s", string(r4Body))
			}

			// Assert ONLY the first two (front-door) refusals incremented the counter.
			wantMissing := FrontDoorRefusalKey{
				Stage:          FrontDoorStageCredential,
				HTTPStatus:     http.StatusUnauthorized,
				Reason:         FrontDoorReasonMissingCredential,
				MethodCategory: FrontDoorMethodPost,
			}
			wantPrincipal := FrontDoorRefusalKey{
				Stage:          FrontDoorStagePrincipal,
				HTTPStatus:     http.StatusUnauthorized,
				Reason:         FrontDoorReasonHubUnauthorized,
				MethodCategory: FrontDoorMethodPost,
				Cause:          FrontDoorCauseUpstream401,
			}

			snap := srv.FrontDoorRefusalSnapshot()
			if srv.FrontDoorRefusalTotal() != 2 || snap[wantMissing] != 1 || snap[wantPrincipal] != 1 {
				t.Fatalf("in-process snapshot = %+v (total=%d), want exactly missing=1 and principal=1", snap, srv.FrontDoorRefusalTotal())
			}

			otelCounts := collectFrontDoorOTelCounts(t, reader)
			if len(otelCounts) != 2 || otelCounts[wantMissing] != 1 || otelCounts[wantPrincipal] != 1 {
				t.Fatalf("OTel counts = %+v, want exactly missing=1 and principal=1", otelCounts)
			}
		})
	}
}

func TestFrontDoorDiagnostics_RedactionNoRequestDerivedOrRawErrorLeak(t *testing.T) {
	canaries := []string{
		"CANARY_ORIGIN_HOST_111",
		"CANARY_BEARER_SECRET_222",
		"CANARY_FED_SECRET_333",
		"CANARY_BASIC_SECRET_444",
		"CANARY_USER_AGENT_555",
		"CANARY_CUSTOM_HEADER_666",
		"CANARY_BODY_PAYLOAD_777",
		"CANARY_QUERY_PARAM_888",
		"CANARYMETHOD",
		"CANARY_RAW_UPSTREAM_ERR_999",
		"CANARY_HTML_PROXY_ERR_000",
		"canary-user@example.invalid",
		"user-canary-id-123",
	}

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

	var logBuf lockedBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	var mode atomic.Int32
	fakeHub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 1:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "unauthorized", "message": "CANARY_RAW_UPSTREAM_ERR_999 for canary-user@example.invalid"},
			})
		case 2:
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("<html>CANARY_HTML_PROXY_ERR_000</html>"))
		case 3:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "internal_error", "message": "CANARY_RAW_UPSTREAM_ERR_999"},
			})
		case 4:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             "user-canary-id-123",
				"email":          "canary-user@example.invalid",
				"role":           "member",
				"status":         "active",
				"credentialKind": "oauth",
				"oauthResource":  "https://CANARY_ORIGIN_HOST_111/mcp",
			})
		}
	})

	backend := NewBackend(BackendOptions{
		HubBaseURL: "http://in-process",
		Transport:  &InProcessTransport{Handler: fakeHub},
		ExperimentChecker: func(_ context.Context, _ Credential, name string) (bool, error) {
			return name == experiments.MCPServer, nil
		},
		DisableTransportAuth: true,
	})

	srv, err := New(Options{
		PublicURL:         "https://mcp.example.com/mcp",
		AllowedOrigins:    []string{"https://allowed.example.com"},
		Backend:           backend,
		Logger:            logger,
		MeterProvider:     mp,
		FrontDoorLogBurst: 100, // ensure every refusal emits a log line for inspection
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	send := func(method string, headers map[string]string) {
		req := httptest.NewRequest(method, "/mcp?canary=CANARY_QUERY_PARAM_888", strings.NewReader(`{"secret":"CANARY_BODY_PAYLOAD_777"}`))
		req.Header.Set("User-Agent", "CANARY_USER_AGENT_555")
		req.Header.Set("X-Canary", "CANARY_CUSTOM_HEADER_666")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
	}

	// Trigger origin, credential (invalid scheme, ambiguous, unsupported), Hub 401, Hub non-JSON 403, Hub 500, and OAuth resource mismatch.
	send("CANARYMETHOD", map[string]string{"Origin": "https://CANARY_ORIGIN_HOST_111"})
	send(http.MethodPost, map[string]string{"Authorization": "Basic CANARY_BASIC_SECRET_444"})
	send(http.MethodPost, map[string]string{
		"Authorization":       "Bearer CANARY_BEARER_SECRET_222",
		HeaderFederationToken: "CANARY_FED_SECRET_333",
	})
	send(http.MethodPost, map[string]string{"Authorization": "Bearer " + apiclient.DevTokenPrefix + "CANARY_BEARER_SECRET_222"})
	mode.Store(1)
	send(http.MethodPost, map[string]string{"Authorization": "Bearer CANARY_BEARER_SECRET_222"})
	mode.Store(2)
	send(http.MethodPost, map[string]string{"Authorization": "Bearer CANARY_BEARER_SECRET_222"})
	mode.Store(3)
	send(http.MethodPost, map[string]string{"Authorization": "Bearer CANARY_BEARER_SECRET_222"})
	mode.Store(4)
	send(http.MethodPost, map[string]string{"Authorization": "Bearer " + oauthAccessTokenPrefix + "CANARY_BEARER_SECRET_222"})

	logText := logBuf.String()
	for _, canary := range canaries {
		if strings.Contains(logText, canary) {
			t.Errorf("log output leaked canary %q:\n%s", canary, logText)
		}
	}

	// Verify every emitted log line contains ONLY the allowed closed-enum fields.
	allowedLogKeys := map[string]bool{
		"time":                      true,
		"level":                     true,
		"msg":                       true,
		AttrFrontDoorStage:          true,
		AttrFrontDoorHTTPStatus:     true,
		AttrFrontDoorReason:         true,
		AttrFrontDoorMethodCategory: true,
		AttrFrontDoorCause:          true,
		"suppressed":                true,
	}
	lines := parseJSONLogLines(t, logText)
	if len(lines) != 8 {
		t.Fatalf("expected 8 log lines, got %d:\n%s", len(lines), logText)
	}
	for i, line := range lines {
		for k := range line {
			if !allowedLogKeys[k] {
				t.Errorf("log line %d contains disallowed key %q: %+v", i, k, line)
			}
		}
	}

	// Verify OTel attributes contain zero canary values.
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
				for _, dp := range sum.DataPoints {
					for _, kv := range dp.Attributes.ToSlice() {
						val := kv.Value.String()
						for _, canary := range canaries {
							if strings.Contains(val, canary) || strings.Contains(string(kv.Key), canary) {
								t.Errorf("OTel attribute %q=%q leaked canary %q", kv.Key, val, canary)
							}
						}
					}
				}
			}
		}
	}
}

func TestFrontDoorDiagnostics_RateLimitingSuppressesLogsWhileCountersRemainExact(t *testing.T) {
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

	var logBuf lockedBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	backend := NewBackend(BackendOptions{
		HubBaseURL: "http://in-process",
		Transport:  &InProcessTransport{Handler: http.NotFoundHandler()},
		ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
			return true, nil
		},
		DisableTransportAuth: true,
	})

	srv, err := New(Options{
		AllowedOrigins:       []string{"https://allowed.example.com"},
		Backend:              backend,
		Logger:               logger,
		MeterProvider:        mp,
		Now:                  getNow,
		FrontDoorLogBurst:    2,
		FrontDoorLogInterval: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Fire 10 identical missing-credential refusals at t=0.
	for range 10 {
		req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	}

	// Fire 1 disallowed-origin refusal at t=0 (different key must not be starved).
	reqOrigin := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	reqOrigin.Header.Set("Origin", "https://evil.example.com")
	recOrigin := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recOrigin, reqOrigin)
	if recOrigin.Code != http.StatusForbidden {
		t.Fatalf("origin status = %d, want 403", recOrigin.Code)
	}

	// At t=0: 2 logs for missing_credential + 1 log for origin_not_allowed = 3 logs,
	// while exact counters are 10 and 1.
	lines := parseJSONLogLines(t, logBuf.String())
	if len(lines) != 3 {
		t.Fatalf("at t=0: log line count = %d, want 3:\n%s", len(lines), logBuf.String())
	}

	missingKey := FrontDoorRefusalKey{
		Stage:          FrontDoorStageCredential,
		HTTPStatus:     http.StatusUnauthorized,
		Reason:         FrontDoorReasonMissingCredential,
		MethodCategory: FrontDoorMethodPost,
	}
	originKey := FrontDoorRefusalKey{
		Stage:          FrontDoorStageOrigin,
		HTTPStatus:     http.StatusForbidden,
		Reason:         FrontDoorReasonOriginNotAllowed,
		MethodCategory: FrontDoorMethodPost,
	}

	snap := srv.FrontDoorRefusalSnapshot()
	if snap[missingKey] != 10 || snap[originKey] != 1 {
		t.Fatalf("at t=0: snapshot = %+v, want missing=10 origin=1", snap)
	}
	otelCounts := collectFrontDoorOTelCounts(t, reader)
	if otelCounts[missingKey] != 10 || otelCounts[originKey] != 1 {
		t.Fatalf("at t=0: OTel counts = %+v, want missing=10 origin=1", otelCounts)
	}

	// Advance clock by 10s (1 token refilled) and fire 1 more missing-credential refusal.
	advance(10 * time.Second)
	reqAfter := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	recAfter := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recAfter, reqAfter)

	lines = parseJSONLogLines(t, logBuf.String())
	if len(lines) != 4 {
		t.Fatalf("at t=10s: log line count = %d, want 4:\n%s", len(lines), logBuf.String())
	}
	lastLine := lines[3]
	if gotSuppressed, ok := lastLine["suppressed"].(float64); !ok || int64(gotSuppressed) != 8 {
		t.Errorf("resumed log line suppressed = %v, want 8 (line=%+v)", lastLine["suppressed"], lastLine)
	}

	snap = srv.FrontDoorRefusalSnapshot()
	if snap[missingKey] != 11 || srv.FrontDoorRefusalTotal() != 12 {
		t.Fatalf("at t=10s: snapshot = %+v (total=%d), want missing=11 total=12", snap, srv.FrontDoorRefusalTotal())
	}
	otelCounts = collectFrontDoorOTelCounts(t, reader)
	if otelCounts[missingKey] != 11 || otelCounts[originKey] != 1 {
		t.Fatalf("at t=10s: OTel counts = %+v, want missing=11 origin=1", otelCounts)
	}
}

func TestFrontDoorDiagnostics_HubErrorCauseClassificationAndRedaction(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		wantCause FrontDoorRefusalCause
	}{
		{
			name:      "upstream 401",
			err:       &apiclient.APIError{StatusCode: http.StatusUnauthorized, NonJSONBody: true, Message: "CANARY_SECRET_401"},
			wantCause: FrontDoorCauseUpstream401,
		},
		{
			name:      "upstream 403",
			err:       &apiclient.APIError{StatusCode: http.StatusForbidden, NonJSONBody: true, Message: "CANARY_SECRET_403"},
			wantCause: FrontDoorCauseUpstream403,
		},
		{
			name:      "upstream 429",
			err:       &apiclient.APIError{StatusCode: http.StatusTooManyRequests, Message: "CANARY_RATE_LIMIT"},
			wantCause: FrontDoorCauseUpstream429,
		},
		{
			name:      "upstream 4xx",
			err:       &apiclient.APIError{StatusCode: http.StatusBadRequest, Message: "CANARY_BAD_REQ"},
			wantCause: FrontDoorCauseUpstream4xx,
		},
		{
			name:      "upstream 5xx",
			err:       &apiclient.APIError{StatusCode: http.StatusBadGateway, Message: "CANARY_BAD_GW"},
			wantCause: FrontDoorCauseUpstream5xx,
		},
		{
			name:      "upstream other status",
			err:       &apiclient.APIError{StatusCode: http.StatusMultipleChoices, Message: "CANARY_300"},
			wantCause: FrontDoorCauseUpstreamOther,
		},
		{
			name:      "context deadline exceeded",
			err:       &url.Error{Op: "Get", URL: "https://CANARY_INTERNAL_HOST/api/v1/experiments", Err: context.DeadlineExceeded},
			wantCause: FrontDoorCauseTimeout,
		},
		{
			name:      "context canceled",
			err:       &url.Error{Op: "Get", URL: "https://CANARY_INTERNAL_HOST/api/v1/experiments", Err: context.Canceled},
			wantCause: FrontDoorCauseCanceled,
		},
		{
			name:      "tls unknown authority",
			err:       &url.Error{Op: "Get", URL: "https://CANARY_TLS_HOST/api/v1/experiments", Err: x509.UnknownAuthorityError{}},
			wantCause: FrontDoorCauseTLSError,
		},
		{
			name:      "tls record header error",
			err:       &url.Error{Op: "Get", URL: "https://CANARY_TLS_HOST/api/v1/experiments", Err: tls.RecordHeaderError{Msg: "CANARY_TLS_RAW"}},
			wantCause: FrontDoorCauseTLSError,
		},
		{
			name:      "dns error",
			err:       &url.Error{Op: "Get", URL: "https://CANARY_DNS_HOST/api/v1/experiments", Err: &net.DNSError{Name: "CANARY_DNS_HOST", Err: "no such host"}},
			wantCause: FrontDoorCauseDNSError,
		},
		{
			name:      "connection refused",
			err:       &url.Error{Op: "Get", URL: "http://10.99.99.99:8080/api/v1/experiments", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}},
			wantCause: FrontDoorCauseConnectionRefused,
		},
		{
			name:      "generic url transport error",
			err:       &url.Error{Op: "Get", URL: "https://CANARY_TRANSPORT_HOST/api/v1/experiments", Err: errors.New("CANARY_EOF_DETAILS")},
			wantCause: FrontDoorCauseTransportError,
		},
		{
			name:      "unclassified error",
			err:       errors.New("CANARY_UNCLASSIFIED_INTERNAL_DETAIL"),
			wantCause: FrontDoorCauseUnknown,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyHubFrontDoorError(tc.err); got != tc.wantCause {
				t.Fatalf("classifyHubFrontDoorError = %q, want %q", got, tc.wantCause)
			}

			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

			var logBuf lockedBuffer
			logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

			backend := NewBackend(BackendOptions{
				HubBaseURL: "http://in-process",
				Transport:  &InProcessTransport{Handler: http.NotFoundHandler()},
				ExperimentChecker: func(_ context.Context, _ Credential, _ string) (bool, error) {
					return false, tc.err
				},
				DisableTransportAuth: true,
			})
			srv, err := New(Options{
				Backend:       backend,
				Logger:        logger,
				MeterProvider: mp,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			req.Header.Set("Authorization", "Bearer scion_pat_CANARY_CALLER_TOKEN")
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503", rec.Code)
			}

			logText := logBuf.String()
			if strings.Contains(logText, "CANARY_") || strings.Contains(logText, "10.99.99.99") {
				t.Fatalf("log leaked raw error or request detail:\n%s", logText)
			}
			lines := parseJSONLogLines(t, logText)
			if len(lines) != 1 {
				t.Fatalf("expected 1 log line, got %d:\n%s", len(lines), logText)
			}
			if lines[0][AttrFrontDoorCause] != string(tc.wantCause) {
				t.Errorf("log cause = %v, want %q", lines[0][AttrFrontDoorCause], tc.wantCause)
			}

			otelCounts := collectFrontDoorOTelCounts(t, reader)
			if len(otelCounts) != 1 {
				t.Fatalf("expected 1 OTel datapoint, got %+v", otelCounts)
			}
			for k, v := range otelCounts {
				if k.Cause != tc.wantCause || v != 1 {
					t.Errorf("OTel key=%+v count=%d, want cause=%q count=1", k, v, tc.wantCause)
				}
			}
		})
	}
}

func TestFrontDoorDiagnostics_DefensiveSanitization(t *testing.T) {
	key := sanitizeFrontDoorKey(
		FrontDoorStage("attacker-stage"),
		http.StatusTeapot,
		FrontDoorRefusalReason("attacker-reason"),
		"ARBITRARY_METHOD",
		FrontDoorRefusalCause("attacker-cause"),
	)
	if key.Stage != frontDoorStageUnknown {
		t.Errorf("Stage = %q, want %q", key.Stage, frontDoorStageUnknown)
	}
	if key.HTTPStatus != 0 {
		t.Errorf("HTTPStatus = %d, want 0", key.HTTPStatus)
	}
	if key.Reason != frontDoorReasonUnknown {
		t.Errorf("Reason = %q, want %q", key.Reason, frontDoorReasonUnknown)
	}
	if key.MethodCategory != FrontDoorMethodOther {
		t.Errorf("MethodCategory = %q, want %q", key.MethodCategory, FrontDoorMethodOther)
	}
	if key.Cause != FrontDoorCauseUnknown {
		t.Errorf("Cause = %q, want %q", key.Cause, FrontDoorCauseUnknown)
	}

	// Ensure attribute.KeyValue construction works cleanly with sanitized keys.
	_ = attribute.String(AttrFrontDoorStage, string(key.Stage))
}
