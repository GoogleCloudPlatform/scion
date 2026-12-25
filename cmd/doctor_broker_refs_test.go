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

package cmd

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDoctorHubChecks_ReportsOrphanedBrokerReferences(t *testing.T) {
	var writeRequests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeRequests.Add(1)
			t.Errorf("doctor must be read-only; got %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/healthz":
			_, _ = io.WriteString(w, `{"status":"healthy"}`)
		case "/api/v1/auth/me":
			_, _ = io.WriteString(w, `{"id":"u1","email":"admin@example.com"}`)
		case "/api/v1/admin/health/summary":
			_, _ = io.WriteString(w, summaryJSON(t, healthySummary()))
		case "/api/v1/runtime-brokers":
			_, _ = io.WriteString(w, `{"brokers":[{"id":"b-live","name":"live-broker","status":"online"},{"id":"b-offline","name":"offline-broker","status":"offline"}]}`)
		case "/api/v1/agents":
			_, _ = io.WriteString(w, `{"agents":[`+
				`{"id":"a-ok","name":"valid-agent","slug":"valid-agent","projectSlug":"proj-ok","runtimeBrokerId":"b-live","phase":"running"},`+
				`{"id":"a-off","name":"offline-broker-agent","slug":"offline-broker-agent","projectSlug":"proj-ok","runtimeBrokerId":"b-offline","phase":"stopped"},`+
				`{"id":"a-none","name":"unassigned-agent","slug":"unassigned-agent","projectSlug":"proj-ok","phase":"created"},`+
				`{"id":"a-orphan","name":"stale-agent","slug":"stale-agent","projectSlug":"proj-a","runtimeBrokerId":"b-gone-1","phase":"running"}`+
				`]}`)
		case "/api/v1/projects":
			_, _ = io.WriteString(w, `{"projects":[`+
				`{"id":"p-ok","name":"Valid Project","slug":"proj-ok","defaultRuntimeBrokerId":"b-live"},`+
				`{"id":"p-none","name":"No Default","slug":"proj-none"},`+
				`{"id":"p-orphan","name":"Stale Project","slug":"proj-stale","defaultRuntimeBrokerId":"b-gone-2"}`+
				`]}`)
		case "/api/v1/admin/server-config":
			_, _ = io.WriteString(w, `{}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	var buf bytes.Buffer
	r := &doctorReport{stdout: &buf}
	r.platformHealthSection(r.hubChecks(srv.URL, newDoctorTestClient(t, srv.URL), ""))

	assert.Zero(t, writeRequests.Load(), "doctor broker-references check must not perform writes")
	assert.Nil(t, doctorCmd.Flags().Lookup("fix"), "doctor must not expose a --fix flag")

	var found bool
	for _, c := range r.HubChecks {
		if c.Name == "broker-references" {
			found = true
			assert.Equal(t, "warn", c.Status)
			assert.Contains(t, c.Message, "proj-a/stale-agent")
			assert.Contains(t, c.Message, "b-gone-1")
			assert.Contains(t, c.Message, "scion delete --force --project proj-a stale-agent")
			assert.Contains(t, c.Message, "proj-stale")
			assert.Contains(t, c.Message, "b-gone-2")
			assert.Contains(t, c.Message, "scion runtime-broker provide --broker <broker> --project proj-stale --make-default")
			assert.NotContains(t, c.Message, "valid-agent")
			assert.NotContains(t, c.Message, "offline-broker-agent")
			assert.NotContains(t, c.Message, "unassigned-agent")
			assert.NotContains(t, c.Message, "proj-ok")
			assert.NotContains(t, c.Message, "proj-none")
			assert.NotEmpty(t, c.Remediation)
			break
		}
	}
	require.True(t, found, "expected broker-references check in HubChecks")
}

func TestDoctorBrokerReferences_ValidReferencesPass(t *testing.T) {
	var writeRequests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeRequests.Add(1)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/runtime-brokers":
			_, _ = io.WriteString(w, `{"brokers":[{"id":"b-1","name":"broker-1","status":"online"},{"id":"b-2","name":"broker-2","status":"offline"}]}`)
		case "/api/v1/agents":
			_, _ = io.WriteString(w, `{"agents":[{"id":"a-1","name":"agent-1","runtimeBrokerId":"b-1"},{"id":"a-2","name":"agent-2","runtimeBrokerId":"b-2"},{"id":"a-3","name":"agent-3"}]}`)
		case "/api/v1/projects":
			_, _ = io.WriteString(w, `{"projects":[{"id":"p-1","slug":"proj-1","defaultRuntimeBrokerId":"b-1"},{"id":"p-2","slug":"proj-2"}]}`)
		case "/api/v1/admin/server-config":
			_, _ = io.WriteString(w, `{}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	res := checkDoctorBrokerReferences(srv.URL, true, newDoctorTestClient(t, srv.URL))
	assert.Zero(t, writeRequests.Load())
	assert.Equal(t, "broker-references", res.Name)
	assert.Equal(t, "pass", res.Status)
	assert.Contains(t, res.Message, "No orphaned broker references")
	assert.Contains(t, res.Message, "3 agent(s), 2 project(s) checked against 2 registered broker(s)")
	assert.Empty(t, res.Remediation)
}

func TestDoctorBrokerReferences_PaginatesAllResources(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodGet, r.Method)
		w.Header().Set("Content-Type", "application/json")
		cursor := r.URL.Query().Get("cursor")
		switch r.URL.Path {
		case "/api/v1/runtime-brokers":
			if cursor == "" {
				_, _ = io.WriteString(w, `{"brokers":[{"id":"b-1","name":"broker-1"}],"nextCursor":"c2"}`)
			} else {
				_, _ = io.WriteString(w, `{"brokers":[{"id":"b-2","name":"broker-2"}]}`)
			}
		case "/api/v1/agents":
			if cursor == "" {
				_, _ = io.WriteString(w, `{"agents":[{"id":"a-1","name":"on-page-2-broker","runtimeBrokerId":"b-2"}],"nextCursor":"ac2"}`)
			} else {
				_, _ = io.WriteString(w, `{"agents":[{"id":"a-2","name":"orphan-page-2","runtimeBrokerId":"b-missing-agent"}]}`)
			}
		case "/api/v1/projects":
			if cursor == "" {
				_, _ = io.WriteString(w, `{"projects":[{"id":"p-1","slug":"proj-ok","defaultRuntimeBrokerId":"b-2"}],"nextCursor":"pc2"}`)
			} else {
				_, _ = io.WriteString(w, `{"projects":[{"id":"p-2","slug":"proj-orphan-p2","defaultRuntimeBrokerId":"b-missing-proj"}]}`)
			}
		case "/api/v1/admin/server-config":
			_, _ = io.WriteString(w, `{}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	res := checkDoctorBrokerReferences(srv.URL, true, newDoctorTestClient(t, srv.URL))
	assert.Equal(t, "warn", res.Status)
	assert.Contains(t, res.Message, "2 orphaned broker reference(s) (1 agent(s), 1 project(s))")
	assert.Contains(t, res.Message, "orphan-page-2")
	assert.Contains(t, res.Message, "b-missing-agent")
	assert.Contains(t, res.Message, "proj-orphan-p2")
	assert.Contains(t, res.Message, "b-missing-proj")
	assert.NotContains(t, res.Message, "on-page-2-broker", "broker on page 2 must be recognized as registered")
	assert.NotContains(t, res.Message, "proj-ok", "broker on page 2 must be recognized as registered")
}

func TestDoctorBrokerReferences_TruncatedBrokerListAvoidsFalsePositives(t *testing.T) {
	var pageNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodGet, r.Method)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/runtime-brokers" {
			n := pageNum.Add(1)
			_, _ = fmt.Fprintf(w, `{"brokers":[{"id":"b-%d","name":"broker-%d"}],"nextCursor":"next-%d"}`, n, n, n)
			return
		}
		t.Errorf("agents/projects should not be queried when broker list is truncated: %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	res := checkDoctorBrokerReferences(srv.URL, true, newDoctorTestClient(t, srv.URL))
	assert.Equal(t, "warn", res.Status)
	assert.Contains(t, res.Message, "Skipped orphan check: runtime broker list exceeded")
}

func TestDoctorBrokerReferences_SkipPreconditions(t *testing.T) {
	res := checkDoctorBrokerReferences("", true, nil)
	assert.Equal(t, "skip", res.Status)
	assert.Equal(t, "No Hub endpoint configured", res.Message)

	res = checkDoctorBrokerReferences("http://localhost:8080", false, nil)
	assert.Equal(t, "skip", res.Status)
	assert.Equal(t, "Skipped (Hub unreachable)", res.Message)

	res = checkDoctorBrokerReferences("http://localhost:8080", true, nil)
	assert.Equal(t, "skip", res.Status)
	assert.Equal(t, "Skipped (Hub client not available)", res.Message)
}

func TestDoctorBrokerReferences_ForbiddenSkipsGracefully(t *testing.T) {
	tests := []struct {
		name      string
		forbidURL string
		wantMsg   string
	}{
		{name: "brokers forbidden", forbidURL: "/api/v1/runtime-brokers", wantMsg: "insufficient permissions to list runtime brokers"},
		{name: "agents forbidden", forbidURL: "/api/v1/agents", wantMsg: "insufficient permissions to list agents"},
		{name: "projects forbidden", forbidURL: "/api/v1/projects", wantMsg: "insufficient permissions to list projects"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == tc.forbidURL {
					w.WriteHeader(http.StatusForbidden)
					_, _ = io.WriteString(w, `{"error":{"code":"forbidden","message":"forbidden"}}`)
					return
				}
				switch r.URL.Path {
				case "/api/v1/runtime-brokers":
					_, _ = io.WriteString(w, `{"brokers":[]}`)
				case "/api/v1/agents":
					_, _ = io.WriteString(w, `{"agents":[]}`)
				case "/api/v1/projects":
					_, _ = io.WriteString(w, `{"projects":[]}`)
				}
			}))
			t.Cleanup(srv.Close)

			res := checkDoctorBrokerReferences(srv.URL, true, newDoctorTestClient(t, srv.URL))
			assert.Equal(t, "skip", res.Status)
			assert.Contains(t, res.Message, tc.wantMsg)
		})
	}
}

func TestDoctorBrokerReferences_HubDefaultRuntimeBroker(t *testing.T) {
	t.Run("flags_dangling_hub_default_runtime_broker", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodGet, r.Method)
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/runtime-brokers":
				_, _ = io.WriteString(w, `{"brokers":[{"id":"b-live","name":"Live Broker","slug":"live-broker","status":"online"}]}`)
			case "/api/v1/agents":
				_, _ = io.WriteString(w, `{"agents":[]}`)
			case "/api/v1/projects":
				_, _ = io.WriteString(w, `{"projects":[]}`)
			case "/api/v1/admin/server-config":
				_, _ = io.WriteString(w, `{"default_runtime_broker":"b-deleted-99"}`)
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)

		res := checkDoctorBrokerReferences(srv.URL, true, newDoctorTestClient(t, srv.URL))
		assert.Equal(t, "warn", res.Status)
		assert.Contains(t, res.Message, "1 orphaned broker reference(s) (0 agent(s), 0 project(s), 1 hub setting)")
		assert.Contains(t, res.Message, "agent_defaults.default_runtime_broker=b-deleted-99")
		assert.Contains(t, res.Message, "scion hub settings unset default_runtime_broker")
		assert.Contains(t, res.Remediation, "scion hub settings unset default_runtime_broker")
	})

	for _, tc := range []struct {
		name   string
		config string
	}{
		{name: "valid_by_id", config: `{"default_runtime_broker":"b-live"}`},
		{name: "valid_by_name_case_insensitive", config: `{"default_runtime_broker":"LIVE BROKER"}`},
		{name: "valid_by_slug_case_insensitive", config: `{"default_runtime_broker":"LIVE-BROKER"}`},
		{name: "empty", config: `{"default_runtime_broker":""}`},
	} {
		t.Run("passes_when_"+tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, http.MethodGet, r.Method)
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/runtime-brokers":
					_, _ = io.WriteString(w, `{"brokers":[{"id":"b-live","name":"Live Broker","slug":"live-broker","status":"online"}]}`)
				case "/api/v1/agents":
					_, _ = io.WriteString(w, `{"agents":[]}`)
				case "/api/v1/projects":
					_, _ = io.WriteString(w, `{"projects":[]}`)
				case "/api/v1/admin/server-config":
					_, _ = io.WriteString(w, tc.config)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)

			res := checkDoctorBrokerReferences(srv.URL, true, newDoctorTestClient(t, srv.URL))
			assert.Equal(t, "pass", res.Status)
			assert.Contains(t, res.Message, "No orphaned broker references")
		})
	}

	t.Run("server_config_forbidden_does_not_block_check", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodGet, r.Method)
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/runtime-brokers":
				_, _ = io.WriteString(w, `{"brokers":[{"id":"b-live","name":"Live Broker","slug":"live-broker","status":"online"}]}`)
			case "/api/v1/agents":
				_, _ = io.WriteString(w, `{"agents":[]}`)
			case "/api/v1/projects":
				_, _ = io.WriteString(w, `{"projects":[]}`)
			case "/api/v1/admin/server-config":
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"error":{"code":"forbidden","message":"forbidden"}}`)
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)

		res := checkDoctorBrokerReferences(srv.URL, true, newDoctorTestClient(t, srv.URL))
		assert.Equal(t, "pass", res.Status)
	})
}
