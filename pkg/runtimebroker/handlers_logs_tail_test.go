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
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

func setupGetLogsTailTestServer(t *testing.T, fallbackLogs string) (*Server, string, *bool) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())

	base := t.TempDir()
	dotScion := filepath.Join(base, "project", config.DotScion)
	agentHome := config.GetAgentHomePath(dotScion, "tail-agent")
	if err := os.MkdirAll(agentHome, 0o755); err != nil {
		t.Fatal(err)
	}

	getLogsCalled := false
	rt := &runtime.MockRuntime{
		NameFunc: func() string { return "mock" },
		GetLogsFunc: func(_ context.Context, _ string) (string, error) {
			getLogsCalled = true
			return fallbackLogs, nil
		},
	}

	mgr := &mockManager{
		agents: []api.AgentInfo{
			{
				ID:          "container-tail-1",
				ContainerID: "container-tail-1",
				Name:        "tail-agent",
				Slug:        "tail-agent",
				ProjectPath: dotScion,
				Phase:       "running",
			},
		},
	}

	cfg := testServerConfig()
	cfg.BrokerID = "test-broker-id"
	cfg.BrokerName = "test-host"
	cfg.ForceRuntime = "mock"
	srv := New(cfg, mgr, rt, config.RuntimeBuildRecord{})
	return srv, agentHome, &getLogsCalled
}

func TestGetLogs_TailAgentLogFile(t *testing.T) {
	fiveLines := "line1\nline2\nline3\nline4\nline5\n"

	cases := []struct {
		name    string
		content string
		query   string
		want    string
	}{
		{
			name:    "absent tail returns all lines",
			content: fiveLines,
			query:   "",
			want:    fiveLines,
		},
		{
			name:    "empty tail returns all lines",
			content: fiveLines,
			query:   "?tail=",
			want:    fiveLines,
		},
		{
			name:    "tail=0 returns all lines",
			content: fiveLines,
			query:   "?tail=0",
			want:    fiveLines,
		},
		{
			name:    "tail=2 returns last two lines",
			content: fiveLines,
			query:   "?tail=2",
			want:    "line4\nline5\n",
		},
		{
			name:    "tail=1 returns last line",
			content: fiveLines,
			query:   "?tail=1",
			want:    "line5\n",
		},
		{
			name:    "tail equal to line count returns all lines",
			content: fiveLines,
			query:   "?tail=5",
			want:    fiveLines,
		},
		{
			name:    "tail larger than line count returns all lines",
			content: fiveLines,
			query:   "?tail=50",
			want:    fiveLines,
		},
		{
			name:    "tail at api.MaxAgentLogTail is accepted",
			content: fiveLines,
			query:   fmt.Sprintf("?tail=%d", api.MaxAgentLogTail),
			want:    fiveLines,
		},
		{
			name:    "tail without trailing newline preserves absence of trailing newline",
			content: "line1\nline2\nline3",
			query:   "?tail=2",
			want:    "line2\nline3",
		},
		{
			name:    "tail preserves CRLF line endings",
			content: "a\r\nb\r\nc\r\n",
			query:   "?tail=2",
			want:    "b\r\nc\r\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, agentHome, fallbackCalled := setupGetLogsTailTestServer(t, "fallback-should-not-be-used\n")
			if err := os.WriteFile(filepath.Join(agentHome, "agent.log"), []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}

			req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/tail-agent/logs"+tc.query, nil)
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d; body = %s", w.Code, http.StatusOK, w.Body.String())
			}
			if w.Body.String() != tc.want {
				t.Fatalf("body = %q, want %q", w.Body.String(), tc.want)
			}
			if *fallbackCalled {
				t.Fatal("runtime.GetLogs should not be called when agent.log is readable")
			}
		})
	}
}

func TestGetLogs_TailRuntimeFallback(t *testing.T) {
	fiveLines := "rt1\nrt2\nrt3\nrt4\nrt5\n"

	cases := []struct {
		name         string
		fallbackLogs string
		query        string
		want         string
	}{
		{
			name:         "absent tail returns all runtime logs",
			fallbackLogs: fiveLines,
			query:        "",
			want:         fiveLines,
		},
		{
			name:         "tail=0 returns all runtime logs",
			fallbackLogs: fiveLines,
			query:        "?tail=0",
			want:         fiveLines,
		},
		{
			name:         "tail=2 returns last two runtime log lines",
			fallbackLogs: fiveLines,
			query:        "?tail=2",
			want:         "rt4\nrt5\n",
		},
		{
			name:         "tail=1 returns last runtime log line",
			fallbackLogs: fiveLines,
			query:        "?tail=1",
			want:         "rt5\n",
		},
		{
			name:         "tail larger than runtime log line count returns all lines",
			fallbackLogs: fiveLines,
			query:        "?tail=100",
			want:         fiveLines,
		},
		{
			name:         "tail without trailing newline on runtime logs",
			fallbackLogs: "rt1\nrt2\nrt3",
			query:        "?tail=2",
			want:         "rt2\nrt3",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, fallbackCalled := setupGetLogsTailTestServer(t, tc.fallbackLogs)

			req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/tail-agent/logs"+tc.query, nil)
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d; body = %s", w.Code, http.StatusOK, w.Body.String())
			}
			if w.Body.String() != tc.want {
				t.Fatalf("body = %q, want %q", w.Body.String(), tc.want)
			}
			if !*fallbackCalled {
				t.Fatal("expected runtime.GetLogs fallback when agent.log is absent")
			}
		})
	}
}

func TestGetLogs_TailValidation(t *testing.T) {
	cases := []struct {
		name  string
		query string
	}{
		{name: "negative one", query: "?tail=-1"},
		{name: "large negative", query: "?tail=-500"},
		{name: "non-numeric", query: "?tail=abc"},
		{name: "float", query: "?tail=1.5"},
		{name: "trailing text", query: "?tail=10lines"},
		{name: "whitespace", query: "?tail=%2010%20"},
		{name: "integer overflow", query: "?tail=999999999999999999999"},
		{name: "exceeds max tail", query: fmt.Sprintf("?tail=%d", api.MaxAgentLogTail+1)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, fallbackCalled := setupGetLogsTailTestServer(t, "rt1\nrt2\n")

			req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/tail-agent/logs"+tc.query, nil)
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)

			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d; body = %s", w.Code, http.StatusBadRequest, w.Body.String())
			}
			if *fallbackCalled {
				t.Fatal("runtime.GetLogs should not be called when tail is invalid")
			}
			var errResp ErrorResponse
			if err := json.Unmarshal(w.Body.Bytes(), &errResp); err != nil {
				t.Fatalf("response is not valid ErrorResponse JSON: %v (body=%s)", err, w.Body.String())
			}
			if errResp.Error.Code != ErrCodeInvalidRequest {
				t.Errorf("error code = %q, want %q", errResp.Error.Code, ErrCodeInvalidRequest)
			}
			if !strings.Contains(strings.ToLower(errResp.Error.Message), "tail") {
				t.Errorf("error message %q should mention tail", errResp.Error.Message)
			}
		})
	}
}

func TestTailLines(t *testing.T) {
	cases := []struct {
		name string
		in   string
		n    int
		want string
	}{
		{name: "empty input", in: "", n: 5, want: ""},
		{name: "zero n returns unchanged", in: "a\nb\n", n: 0, want: "a\nb\n"},
		{name: "negative n returns unchanged", in: "a\nb\n", n: -1, want: "a\nb\n"},
		{name: "single newline", in: "\n", n: 1, want: "\n"},
		{name: "single line no newline", in: "only", n: 1, want: "only"},
		{name: "single line with newline", in: "only\n", n: 1, want: "only\n"},
		{name: "empty lines counted", in: "a\n\nb\n", n: 2, want: "\nb\n"},
		{name: "empty lines n=1", in: "a\n\nb\n", n: 1, want: "b\n"},
		{name: "n larger than count", in: "a\nb\n", n: 10, want: "a\nb\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tailLines(tc.in, tc.n); got != tc.want {
				t.Fatalf("tailLines(string %q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
			}
			if got := string(tailLines([]byte(tc.in), tc.n)); got != tc.want {
				t.Fatalf("tailLines([]byte %q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
			}
		})
	}
}

type tailLogsMockRuntime struct {
	*runtime.MockRuntime
	getLogsTailFunc func(ctx context.Context, id string, tail int) (string, error)
}

func (m *tailLogsMockRuntime) GetLogsTail(ctx context.Context, id string, tail int) (string, error) {
	return m.getLogsTailFunc(ctx, id, tail)
}

type nonBrokerReadableTailLogsMockRuntime struct {
	*tailLogsMockRuntime
}

func (m *nonBrokerReadableTailLogsMockRuntime) HomeReadableByBroker() bool { return false }

func TestGetLogs_TailLogsRuntimeCapability(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	base := t.TempDir()
	dotScion := filepath.Join(base, "project", config.DotScion)
	agentHome := config.GetAgentHomePath(dotScion, "tail-cap-agent")
	if err := os.MkdirAll(agentHome, 0o755); err != nil {
		t.Fatal(err)
	}

	var plainCalls, tailCalls, gotTail int
	rt := &tailLogsMockRuntime{
		MockRuntime: &runtime.MockRuntime{
			NameFunc: func() string { return "substrate" },
			GetLogsFunc: func(_ context.Context, _ string) (string, error) {
				plainCalls++
				return "l1\nl2\nl3\n", nil
			},
		},
		getLogsTailFunc: func(_ context.Context, _ string, tail int) (string, error) {
			tailCalls++
			gotTail = tail
			return "l2\nl3\n", nil
		},
	}

	mgr := &mockManager{
		agents: []api.AgentInfo{
			{
				ID:          "scion-proj/tail-cap-agent",
				ContainerID: "scion-proj/tail-cap-agent",
				Name:        "tail-cap-agent",
				Slug:        "tail-cap-agent",
				ProjectPath: dotScion,
				Phase:       "running",
			},
		},
	}

	cfg := testServerConfig()
	cfg.BrokerID = "test-broker-id"
	cfg.BrokerName = "test-host"
	cfg.ForceRuntime = "substrate"
	srv := New(cfg, mgr, rt, config.RuntimeBuildRecord{})

	// With ?tail=2, GetLogsTail is used.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/tail-cap-agent/logs?tail=2", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("tail=2 status = %d, want 200; body = %s", w.Code, w.Body.String())
	}
	if w.Body.String() != "l2\nl3\n" {
		t.Errorf("tail=2 body = %q, want %q", w.Body.String(), "l2\nl3\n")
	}
	if tailCalls != 1 || gotTail != 2 || plainCalls != 0 {
		t.Errorf("tail=2 calls: tailCalls=%d gotTail=%d plainCalls=%d, want 1/2/0", tailCalls, gotTail, plainCalls)
	}

	// Without tail (or tail=0), GetLogs is used.
	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/agents/tail-cap-agent/logs", nil)
	w2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("no-tail status = %d, want 200; body = %s", w2.Code, w2.Body.String())
	}
	if w2.Body.String() != "l1\nl2\nl3\n" {
		t.Errorf("no-tail body = %q, want %q", w2.Body.String(), "l1\nl2\nl3\n")
	}
	if plainCalls != 1 || tailCalls != 1 {
		t.Errorf("no-tail calls: plainCalls=%d tailCalls=%d, want 1/1", plainCalls, tailCalls)
	}
}

func TestGetLogs_SkipsBrokerLocalAgentLogWhenHomeNotBrokerReadable(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	base := t.TempDir()
	dotScion := filepath.Join(base, "project", config.DotScion)
	agentHome := config.GetAgentHomePath(dotScion, "substrate-agent")
	if err := os.MkdirAll(agentHome, 0o755); err != nil {
		t.Fatal(err)
	}
	// Seed a stale agent.log on broker disk (e.g. from a prior local runtime
	// or template home) that must NOT shadow the live Substrate actor's logs.
	if err := os.WriteFile(filepath.Join(agentHome, "agent.log"), []byte("stale-broker-disk-log\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var tailCalls int
	rt := &nonBrokerReadableTailLogsMockRuntime{
		tailLogsMockRuntime: &tailLogsMockRuntime{
			MockRuntime: &runtime.MockRuntime{
				NameFunc: func() string { return "substrate" },
				GetLogsFunc: func(_ context.Context, _ string) (string, error) {
					return "live-actor-line-1\nlive-actor-line-2\n", nil
				},
			},
			getLogsTailFunc: func(_ context.Context, _ string, tail int) (string, error) {
				tailCalls++
				return "live-actor-line-2\n", nil
			},
		},
	}

	mgr := &mockManager{
		agents: []api.AgentInfo{
			{
				ID:          "scion-proj/substrate-agent",
				ContainerID: "scion-proj/substrate-agent",
				Name:        "substrate-agent",
				Slug:        "substrate-agent",
				ProjectPath: dotScion,
				Phase:       "running",
			},
		},
	}

	cfg := testServerConfig()
	cfg.BrokerID = "test-broker-id"
	cfg.BrokerName = "test-host"
	cfg.ForceRuntime = "substrate"
	srv := New(cfg, mgr, rt, config.RuntimeBuildRecord{})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/substrate-agent/logs?tail=1", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", w.Code, w.Body.String())
	}
	if got := w.Body.String(); got != "live-actor-line-2\n" {
		t.Errorf("body = %q, want %q (broker-local agent.log shadowed runtime)", got, "live-actor-line-2\n")
	}
	if tailCalls != 1 {
		t.Errorf("tailCalls = %d, want 1", tailCalls)
	}
}
