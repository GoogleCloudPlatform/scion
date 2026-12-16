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

package gcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

type allowAllDecideAuthz struct {
	GcpAuthz
}

func (allowAllDecideAuthz) Decide(context.Context, authz.AuthzRequest) authz.Decision {
	return authz.Decision{Allowed: true}
}

func captureSlogWarnJSON(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prevSlog := slog.Default()
	prevLogWriter := log.Writer()
	prevLogFlags := log.Flags()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetOutput(prevLogWriter)
		log.SetFlags(prevLogFlags)
	})
	return &buf
}

func findWarnLogByReason(t *testing.T, buf *bytes.Buffer, wantReason string) map[string]any {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		if entry["level"] == "WARN" && entry["reason"] == wantReason {
			return entry
		}
	}
	t.Fatalf("expected WARN log with reason=%q, got output:\n%s", wantReason, buf.String())
	return nil
}

func TestHandleAgentGCPToken_EarlyRefusalsLogWarnWithoutSecrets(t *testing.T) {
	const secretBearerToken = "super-secret-agent-jwt-value-do-not-log"

	type refusalCase struct {
		name          string
		setup         func(t *testing.T) (deps *fakeDeps, svc *Service, req *http.Request, wantAgent, wantSA string)
		wantStatus    int
		omitLogStatus bool
		wantReason    string
	}

	makeReq := func(t *testing.T, deps *fakeDeps, as principal.Identity) *http.Request {
		t.Helper()
		var req *http.Request
		if deps != nil && deps.env != nil {
			req = deps.env.Request(http.MethodPost, "/api/v1/agent/gcp-token",
				map[string]any{"scopes": []string{"https://www.googleapis.com/auth/cloud-platform"}}, as)
		} else {
			req = httptest.NewRequest(http.MethodPost, "/api/v1/agent/gcp-token",
				strings.NewReader(`{"scopes":["https://www.googleapis.com/auth/cloud-platform"]}`))
		}
		req.Header.Set("Authorization", "Bearer "+secretBearerToken)
		return req
	}

	cases := []refusalCase{
		{
			name: "nil service",
			setup: func(t *testing.T) (*fakeDeps, *Service, *http.Request, string, string) {
				return nil, nil, makeReq(t, nil, nil), "", ""
			},
			wantStatus: http.StatusServiceUnavailable,
			wantReason: "service_unavailable",
		},
		{
			name: "missing agent claims",
			setup: func(t *testing.T) (*fakeDeps, *Service, *http.Request, string, string) {
				deps := newUnitDeps()
				deps.agentClaimsFn = func(context.Context) (AgentClaimsView, bool) {
					return AgentClaimsView{}, false
				}
				svc := New(deps)
				return deps, &svc, makeReq(t, deps, nil), "", ""
			},
			wantStatus: http.StatusForbidden,
			wantReason: "agent_auth_required",
		},
		{
			name: "store unavailable",
			setup: func(t *testing.T) (*fakeDeps, *Service, *http.Request, string, string) {
				deps := newUnitDeps()
				deps.agentClaimsFn = func(context.Context) (AgentClaimsView, bool) {
					return AgentClaimsView{Subject: "agent-no-store"}, true
				}
				svc := New(deps)
				return deps, &svc, makeReq(t, deps, nil), "agent-no-store", ""
			},
			wantStatus: http.StatusServiceUnavailable,
			wantReason: "store_unavailable",
		},
		{
			name: "agent not found",
			setup: func(t *testing.T) (*fakeDeps, *Service, *http.Request, string, string) {
				deps := newTestDeps(t)
				deps.agentClaimsFn = func(context.Context) (AgentClaimsView, bool) {
					return AgentClaimsView{Subject: "agent-missing"}, true
				}
				svc := New(deps)
				return deps, &svc, makeReq(t, deps, nil), "agent-missing", ""
			},
			wantStatus: http.StatusForbidden,
			wantReason: "agent_not_found",
		},
		{
			name: "agent standing forbidden",
			setup: func(t *testing.T) (*fakeDeps, *Service, *http.Request, string, string) {
				deps := newTestDeps(t)
				seed := seedT4bMintAgent(t, deps, "standing-forbid")
				deps.agentStandingFn = func(context.Context, string) error {
					return errors.New("agent held")
				}
				svc := New(deps)
				return deps, &svc, makeReq(t, deps, seed.Agent), seed.AgentID, ""
			},
			wantStatus:    http.StatusForbidden,
			omitLogStatus: true,
			wantReason:    "agent_standing_forbidden",
		},
		{
			name: "cloud run native mint refused",
			setup: func(t *testing.T) (*fakeDeps, *Service, *http.Request, string, string) {
				deps := newTestDeps(t)
				seed := seedT4bMintAgent(t, deps, "cr-native")
				deps.refuseCloudRunNativeMintFn = func(_ context.Context, w http.ResponseWriter, _ *store.Agent) bool {
					apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, "cloud run native mint refused", nil)
					return true
				}
				svc := New(deps)
				return deps, &svc, makeReq(t, deps, seed.Agent), seed.AgentID, ""
			},
			wantStatus:    http.StatusForbidden,
			omitLogStatus: true,
			wantReason:    "cloud_run_native_mint",
		},
		{
			name: "no GCP identity assigned",
			setup: func(t *testing.T) (*fakeDeps, *Service, *http.Request, string, string) {
				deps := newTestDeps(t)
				seed := seedT4bMintAgent(t, deps, "no-identity")
				agentRec, err := deps.Store().GetAgent(context.Background(), seed.AgentID)
				require.NoError(t, err)
				agentRec.AppliedConfig.GCPIdentity = nil
				require.NoError(t, deps.Store().UpdateAgent(context.Background(), agentRec))
				svc := New(deps)
				return deps, &svc, makeReq(t, deps, seed.Agent), seed.AgentID, ""
			},
			wantStatus: http.StatusForbidden,
			wantReason: "no_gcp_identity_assigned",
		},
		{
			name: "missing required GCP token scope",
			setup: func(t *testing.T) (*fakeDeps, *Service, *http.Request, string, string) {
				deps := newTestDeps(t)
				seed := seedT4bMintAgent(t, deps, "missing-scope")
				wrongScopeAgent := &fakeAgentIdentity{
					id:        seed.AgentID,
					projectID: seed.ProjectID,
					scopes:    []principal.AgentTokenScope{principal.GCPTokenScopeForSA("other-sa-id")},
					ancestry:  []string{seed.UserID},
				}
				svc := New(deps)
				return deps, &svc, makeReq(t, deps, wrongScopeAgent), seed.AgentID, seed.SA.ID
			},
			wantStatus: http.StatusForbidden,
			wantReason: "missing_required_scope",
		},
		{
			name: "mint facts inadmissible",
			setup: func(t *testing.T) (*fakeDeps, *Service, *http.Request, string, string) {
				deps := newTestDeps(t)
				seed := seedT4bMintAgent(t, deps, "inadmissible")
				require.NoError(t, deps.Store().DeleteGCPServiceAccount(context.Background(), seed.SA.ID))
				svc := New(deps)
				return deps, &svc, makeReq(t, deps, seed.Agent), seed.AgentID, seed.SA.ID
			},
			wantStatus: http.StatusForbidden,
			wantReason: "mint_facts_inadmissible",
		},
		{
			name: "mint not authorized",
			setup: func(t *testing.T) (*fakeDeps, *Service, *http.Request, string, string) {
				deps := newTestDeps(t)
				seed := seedT4bMintAgent(t, deps, "not-authz")
				deps.authz = nil
				svc := New(deps)
				return deps, &svc, makeReq(t, deps, seed.Agent), seed.AgentID, seed.SA.ID
			},
			wantStatus: http.StatusForbidden,
			wantReason: "mint_not_authorized",
		},
		{
			name: "token generator unconfigured",
			setup: func(t *testing.T) (*fakeDeps, *Service, *http.Request, string, string) {
				deps := newTestDeps(t)
				seed := seedT4bMintAgent(t, deps, "no-tokengen")
				deps.authz = allowAllDecideAuthz{deps.authz}
				deps.tokenGenerator = nil
				svc := New(deps)
				return deps, &svc, makeReq(t, deps, seed.Agent), seed.AgentID, seed.SA.ID
			},
			wantStatus: http.StatusServiceUnavailable,
			wantReason: "token_generator_unconfigured",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logBuf := captureSlogWarnJSON(t)
			deps, svc, req, wantAgent, wantSA := tc.setup(t)
			var rec *httptest.ResponseRecorder
			if deps != nil && deps.env != nil {
				rec = hubtest.Serve(t, newGCPMintHandler(svc), req)
			} else {
				rec = httptest.NewRecorder()
				svc.HandleAgentGCPToken(rec, req)
			}

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}

			entry := findWarnLogByReason(t, logBuf, tc.wantReason)
			if tc.omitLogStatus {
				if gotStatus, hasStatus := entry["status"]; hasStatus {
					t.Errorf("log status = %v, want omitted when helper writes response status", gotStatus)
				}
			} else if gotStatus, ok := entry["status"].(float64); !ok || int(gotStatus) != tc.wantStatus {
				t.Errorf("log status = %v, want %d", entry["status"], tc.wantStatus)
			}
			if wantAgent != "" && entry["agent_id"] != wantAgent {
				t.Errorf("log agent_id = %v, want %q", entry["agent_id"], wantAgent)
			}
			if wantSA != "" && entry["sa_id"] != wantSA {
				t.Errorf("log sa_id = %v, want %q", entry["sa_id"], wantSA)
			}
			if strings.Contains(logBuf.String(), secretBearerToken) {
				t.Fatalf("WARN log leaked Authorization bearer token: %s", logBuf.String())
			}
		})
	}
}
