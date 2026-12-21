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
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"go.opentelemetry.io/otel/trace/noop"
)

const userSafeErrorSentinel = "internal-broker-host-7f3.corp.local:/var/lib/scion/secret-dir/file.bin"

// TestUserSafeErrors_HydrateTemplatePreflight_RedactsAndLogsWarn proves that
// template hydration failures in createAgent's env-gather preflight
// (handlers.go) never leak internal error details in the HTTP response body
// or dispatch attempt record, preserve the HTTP status and error code, and
// log the underlying detail server-side at WARN.
func TestUserSafeErrors_HydrateTemplatePreflight_RedactsAndLogsWarn(t *testing.T) {
	t.Run("non-connectivity failure returns 500 template_error without internal detail", func(t *testing.T) {
		srv, projectDir := newTemplateHydrationFailureServer(t, fmt.Errorf("storage fetch failed at %s", userSafeErrorSentinel))
		var logBuf bytes.Buffer
		srv.agentLifecycleLog = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		w := postTemplateHydrationFailure(t, srv, projectDir)

		var resp ErrorResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("failed to decode response: %v: %s", err, w.Body.String())
		}
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want %d: %s", w.Code, http.StatusInternalServerError, w.Body.String())
		}
		if resp.Error.Code != ErrCodeTemplateError {
			t.Fatalf("code = %q, want %q: %s", resp.Error.Code, ErrCodeTemplateError, w.Body.String())
		}
		if strings.Contains(w.Body.String(), userSafeErrorSentinel) {
			t.Errorf("response body leaked internal sentinel: %s", w.Body.String())
		}
		if resp.Error.Message == "" {
			t.Errorf("response message must stay non-empty and actionable")
		}

		logged := logBuf.String()
		if !strings.Contains(logged, "level=WARN") {
			t.Errorf("expected WARN log record, got: %s", logged)
		}
		if !strings.Contains(logged, userSafeErrorSentinel) {
			t.Errorf("expected WARN log to carry underlying error detail %q, got: %s", userSafeErrorSentinel, logged)
		}
	})

	t.Run("connectivity failure returns 503 hub_unreachable without raw URL or host detail", func(t *testing.T) {
		const fakeSignedURL = "https://storage.example.internal/bucket/tpl.tar?X-Goog-Signature=fake-sig-9999"
		const internalHost = "10.42.99.7:443"
		srv, projectDir := newTemplateHydrationFailureServer(t,
			fmt.Errorf("Get %q: dial tcp %s: connection refused", fakeSignedURL, internalHost))
		var logBuf bytes.Buffer
		srv.agentLifecycleLog = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		w := postTemplateHydrationFailure(t, srv, projectDir)

		var resp ErrorResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("failed to decode response: %v: %s", err, w.Body.String())
		}
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want %d: %s", w.Code, http.StatusServiceUnavailable, w.Body.String())
		}
		if resp.Error.Code != ErrCodeHubUnreachable {
			t.Fatalf("code = %q, want %q: %s", resp.Error.Code, ErrCodeHubUnreachable, w.Body.String())
		}
		body := w.Body.String()
		for _, leaked := range []string{internalHost, "fake-sig-9999", "storage.example.internal"} {
			if strings.Contains(body, leaked) {
				t.Errorf("503 response body leaked %q: %s", leaked, body)
			}
		}

		logged := logBuf.String()
		if !strings.Contains(logged, "level=WARN") {
			t.Errorf("expected WARN log record, got: %s", logged)
		}
		if !strings.Contains(logged, internalHost) {
			t.Errorf("expected WARN log to carry connectivity detail %q, got: %s", internalHost, logged)
		}
		if strings.Contains(logged, "fake-sig-9999") {
			t.Errorf("WARN log must not contain signed URL signature: %s", logged)
		}
	})
}

// TestUserSafeErrors_PolicyPreflightHydration_RedactsAndLogsWarn proves that
// createAgent's early harness-config policy hydration failure (handlers.go)
// keeps raw error text out of both the HTTP response body and the stored
// dispatch attempt error, while logging the detail at WARN.
func TestUserSafeErrors_PolicyPreflightHydration_RedactsAndLogsWarn(t *testing.T) {
	srv, _, _ := dispatchTestEnv(t, false)
	var logBuf bytes.Buffer
	srv.agentLifecycleLog = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	attachHubHC(t, srv, "", fmt.Errorf("hub read failed at %s", userSafeErrorSentinel))

	code, body := dispatchStampedAgent(t, srv, "hub-only")
	if code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d: %s", code, http.StatusInternalServerError, body)
	}
	var resp ErrorResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("failed to decode response: %v: %s", err, body)
	}
	if resp.Error.Code != ErrCodeTemplateError {
		t.Fatalf("code = %q, want %q: %s", resp.Error.Code, ErrCodeTemplateError, body)
	}
	if strings.Contains(body, userSafeErrorSentinel) {
		t.Errorf("response body leaked internal sentinel: %s", body)
	}

	logged := logBuf.String()
	if !strings.Contains(logged, "level=WARN") {
		t.Errorf("expected WARN log record, got: %s", logged)
	}
	if !strings.Contains(logged, userSafeErrorSentinel) {
		t.Errorf("expected WARN log to carry underlying error detail %q, got: %s", userSafeErrorSentinel, logged)
	}
}

// TestUserSafeErrors_StartContextSites_RedactsAndLogsWarn proves that each
// remaining start_context.go error site (corrupt provenance, template
// hydration, harness-config hydration, start template identity hydration,
// and app snapshot hydration) keeps raw internal error text out of
// startContextError.Message and the HTTP response body, preserves the status
// and error code, and records the detail in a WARN log.
func TestUserSafeErrors_StartContextSites_RedactsAndLogsWarn(t *testing.T) {
	t.Run("corrupt image provenance hides raw parse error and logs WARN", func(t *testing.T) {
		srv, projectDir, agentName := classificationFixture(t, "{not-valid-json-sentinel")
		var logBuf bytes.Buffer
		srv.agentLifecycleLog = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		_, err := srv.buildStartContext(context.Background(), startContextInputs{
			Name:        agentName,
			ProjectPath: projectDir,
			Operation:   opHTTPStart,
		})
		if err == nil {
			t.Fatal("expected buildStartContext to fail on corrupt provenance")
		}
		var sce *startContextError
		if !errors.As(err, &sce) {
			t.Fatalf("expected *startContextError, got %T: %v", err, err)
		}

		w := httptest.NewRecorder()
		status := srv.writeStartContextError(w, sce, "start agent", "agent_id", agentName)
		if status != http.StatusConflict || w.Code != http.StatusConflict {
			t.Fatalf("status = (%d, %d), want %d: %s", status, w.Code, http.StatusConflict, w.Body.String())
		}
		var resp ErrorResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v: %s", err, w.Body.String())
		}
		if resp.Error.Code != ErrCodeValidationError {
			t.Fatalf("code = %q, want %q", resp.Error.Code, ErrCodeValidationError)
		}
		body := w.Body.String()
		if strings.Contains(body, "invalid character") || strings.Contains(body, projectDir) {
			t.Errorf("409 response body leaked raw parse error or host path: %s", body)
		}
		if !strings.Contains(body, "re-provision the agent") {
			t.Errorf("409 response body should remain actionable: %s", body)
		}

		logged := logBuf.String()
		if !strings.Contains(logged, "level=WARN") {
			t.Errorf("expected WARN log record, got: %s", logged)
		}
		if !strings.Contains(logged, "invalid character") {
			t.Errorf("expected WARN log to carry underlying parse detail, got: %s", logged)
		}
	})

	t.Run("buildStartContext template hydration hides raw error and logs WARN", func(t *testing.T) {
		srv, projectDir := newTemplateHydrationFailureServer(t, fmt.Errorf("cache corrupt at %s", userSafeErrorSentinel))
		var logBuf bytes.Buffer
		srv.agentLifecycleLog = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", nil)
		req.Header.Set("X-Scion-Hub-Connection", "hub-1")
		_, err := srv.buildStartContext(context.Background(), startContextInputs{
			AgentID:     "agent-tpl-1",
			Name:        "agent-tpl-1",
			ProjectPath: projectDir,
			HTTPRequest: req,
			Config: &CreateAgentConfig{
				Template:   "my-tpl",
				TemplateID: "tpl-id-1",
			},
			Operation: opCreate,
		})
		if err == nil {
			t.Fatal("expected buildStartContext to fail on template hydration error")
		}
		var sce *startContextError
		if !errors.As(err, &sce) {
			t.Fatalf("expected *startContextError, got %T: %v", err, err)
		}
		if strings.Contains(sce.Message, userSafeErrorSentinel) {
			t.Errorf("startContextError.Message leaked internal sentinel: %q", sce.Message)
		}

		w := httptest.NewRecorder()
		srv.writeStartContextError(w, sce, "create agent", "agent_id", "agent-tpl-1")
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want %d: %s", w.Code, http.StatusInternalServerError, w.Body.String())
		}
		var resp ErrorResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v: %s", err, w.Body.String())
		}
		if resp.Error.Code != ErrCodeTemplateError {
			t.Fatalf("code = %q, want %q", resp.Error.Code, ErrCodeTemplateError)
		}
		if strings.Contains(w.Body.String(), userSafeErrorSentinel) {
			t.Errorf("response body leaked internal sentinel: %s", w.Body.String())
		}
		logged := logBuf.String()
		if !strings.Contains(logged, "level=WARN") || !strings.Contains(logged, userSafeErrorSentinel) {
			t.Errorf("expected WARN log with underlying detail %q, got: %s", userSafeErrorSentinel, logged)
		}
	})

	t.Run("buildStartContext harness-config hydration hides raw error and logs WARN", func(t *testing.T) {
		srv, _, _ := dispatchTestEnv(t, true)
		var logBuf bytes.Buffer
		srv.agentLifecycleLog = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		attachHubHC(t, srv, "", fmt.Errorf("hc backend failure at %s", userSafeErrorSentinel))

		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", nil)
		req.Header.Set("X-Scion-Hub-Connection", "test-hub")
		_, err := srv.buildStartContext(context.Background(), startContextInputs{
			AgentID:     "agent-hc-1",
			Name:        "agent-hc-1",
			HTTPRequest: req,
			Config: &CreateAgentConfig{
				HarnessConfig:   "hub-only",
				HarnessConfigID: "hc-id-1",
			},
			Operation: opCreate,
		})
		if err == nil {
			t.Fatal("expected buildStartContext to fail on harness-config hydration error")
		}
		var sce *startContextError
		if !errors.As(err, &sce) {
			t.Fatalf("expected *startContextError, got %T: %v", err, err)
		}
		if strings.Contains(sce.Message, userSafeErrorSentinel) {
			t.Errorf("startContextError.Message leaked internal sentinel: %q", sce.Message)
		}

		w := httptest.NewRecorder()
		srv.writeStartContextError(w, sce, "create agent", "agent_id", "agent-hc-1")
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want %d: %s", w.Code, http.StatusInternalServerError, w.Body.String())
		}
		var resp ErrorResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v: %s", err, w.Body.String())
		}
		if resp.Error.Code != ErrCodeTemplateError {
			t.Fatalf("code = %q, want %q", resp.Error.Code, ErrCodeTemplateError)
		}
		if strings.Contains(w.Body.String(), userSafeErrorSentinel) {
			t.Errorf("response body leaked internal sentinel: %s", w.Body.String())
		}
		logged := logBuf.String()
		if !strings.Contains(logged, "level=WARN") || !strings.Contains(logged, userSafeErrorSentinel) {
			t.Errorf("expected WARN log with underlying detail %q, got: %s", userSafeErrorSentinel, logged)
		}
	})

	t.Run("applyStartTemplateIdentity hides raw error and logs WARN", func(t *testing.T) {
		srv, projectDir := newTemplateHydrationFailureServer(t, fmt.Errorf("start hydrate failure at %s", userSafeErrorSentinel))
		var logBuf bytes.Buffer
		srv.agentLifecycleLog = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		srv.hubMu.RLock()
		hubConn := srv.hubConnections["hub-1"]
		srv.hubMu.RUnlock()

		opts := api.StartOptions{
			Name:        "missing-agent",
			ProjectPath: projectDir,
		}
		err := srv.applyStartTemplateIdentity(context.Background(), startContextInputs{
			AgentID:    "missing-agent",
			Name:       "missing-agent",
			TemplateID: "tpl-id-start",
		}, &opts, hubConn, "my-tpl")
		if err == nil {
			t.Fatal("expected applyStartTemplateIdentity to fail on hydration error")
		}
		var sce *startContextError
		if !errors.As(err, &sce) {
			t.Fatalf("expected *startContextError, got %T: %v", err, err)
		}
		if strings.Contains(sce.Message, userSafeErrorSentinel) {
			t.Errorf("startContextError.Message leaked internal sentinel: %q", sce.Message)
		}

		w := httptest.NewRecorder()
		srv.writeStartContextError(w, sce, "start agent", "agent_id", "missing-agent")
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want %d: %s", w.Code, http.StatusInternalServerError, w.Body.String())
		}
		var resp ErrorResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v: %s", err, w.Body.String())
		}
		if resp.Error.Code != ErrCodeTemplateError {
			t.Fatalf("code = %q, want %q", resp.Error.Code, ErrCodeTemplateError)
		}
		if strings.Contains(w.Body.String(), userSafeErrorSentinel) {
			t.Errorf("response body leaked internal sentinel: %s", w.Body.String())
		}
		logged := logBuf.String()
		if !strings.Contains(logged, "level=WARN") || !strings.Contains(logged, userSafeErrorSentinel) {
			t.Errorf("expected WARN log with underlying detail %q, got: %s", userSafeErrorSentinel, logged)
		}
	})

	t.Run("buildStartContext app snapshot hydration hides raw error and logs WARN", func(t *testing.T) {
		srv := newTestServer(t)
		// Point appcache at a path under a regular file so ensureAppCache fails
		// with a host filesystem error containing the broker path.
		blocker := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatalf("write blocker: %v", err)
		}
		srv.config.AppCacheDir = filepath.Join(blocker, "cache")
		var logBuf bytes.Buffer
		srv.agentLifecycleLog = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		_, err := srv.buildStartContext(context.Background(), startContextInputs{
			AgentID: "agent-app-1",
			Name:    "agent-app-1",
			AppSnapshot: &api.AppSnapshotMount{
				Name:      "test-app",
				MountName: "test-app",
				Digest:    "sha256:0123456789abcdef",
			},
			Operation: opCreate,
		})
		if err == nil {
			t.Fatal("expected buildStartContext to fail when app cache dir cannot be created")
		}
		var sce *startContextError
		if !errors.As(err, &sce) {
			t.Fatalf("expected *startContextError, got %T: %v", err, err)
		}
		if strings.Contains(sce.Message, blocker) {
			t.Errorf("startContextError.Message leaked broker path %q: %q", blocker, sce.Message)
		}
		if sce.OriginalErr == nil {
			t.Fatalf("expected OriginalErr to be populated for server-side logging")
		}

		w := httptest.NewRecorder()
		srv.writeStartContextError(w, sce, "create agent", "agent_id", "agent-app-1")
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want %d: %s", w.Code, http.StatusInternalServerError, w.Body.String())
		}
		var resp ErrorResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v: %s", err, w.Body.String())
		}
		if resp.Error.Code != ErrCodeRuntimeError {
			t.Fatalf("code = %q, want %q", resp.Error.Code, ErrCodeRuntimeError)
		}
		if strings.Contains(w.Body.String(), blocker) {
			t.Errorf("response body leaked broker path %q: %s", blocker, w.Body.String())
		}
		logged := logBuf.String()
		if !strings.Contains(logged, "level=WARN") || !strings.Contains(logged, "not a directory") {
			t.Errorf("expected WARN log with underlying failure detail, got: %s", logged)
		}
	})
}

// TestUserSafeErrors_RegistrationAndRuntimeSelection_RedactsAndLogsWarn covers
// the sibling RuntimeError sites in sync_start.go and runtime_selection_profile.go.
func TestUserSafeErrors_RegistrationAndRuntimeSelection_RedactsAndLogsWarn(t *testing.T) {
	rawErr := fmt.Errorf("backend failure on %s", userSafeErrorSentinel)
	_, testSpan := noop.NewTracerProvider().Tracer("test").Start(context.Background(), "test-op")
	defer testSpan.End()

	cases := []struct {
		name        string
		invoke      func(srv *Server, w *httptest.ResponseRecorder)
		wantStatus  int
		wantCode    string
		wantMessage string
	}{
		{
			name: "writeCreateRegistrationError default branch",
			invoke: func(srv *Server, w *httptest.ResponseRecorder) {
				srv.writeCreateRegistrationError(w, testSpan, CreateAgentRequest{
					ID: "agent-reg-1", ProjectID: "proj-1", Name: "agent-reg-1", Slug: "agent-reg-1",
				}, rawErr)
			},
			wantStatus:  http.StatusInternalServerError,
			wantCode:    ErrCodeRuntimeError,
			wantMessage: "Failed to create agent",
		},
		{
			name: "writeStartRegistrationError default branch",
			invoke: func(srv *Server, w *httptest.ResponseRecorder) {
				srv.writeStartRegistrationError(w, testSpan, "agent-reg-2", "proj-1", "run-1", rawErr)
			},
			wantStatus:  http.StatusInternalServerError,
			wantCode:    ErrCodeRuntimeError,
			wantMessage: "Failed to start agent",
		},
		{
			name: "writeImageProvenanceError default branch",
			invoke: func(srv *Server, w *httptest.ResponseRecorder) {
				srv.writeImageProvenanceError(w, rawErr, "start agent", "agent-prov-1")
			},
			wantStatus:  http.StatusInternalServerError,
			wantCode:    ErrCodeRuntimeError,
			wantMessage: "Failed to start agent",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer(t)
			var logBuf bytes.Buffer
			srv.agentLifecycleLog = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

			w := httptest.NewRecorder()
			tc.invoke(srv, w)

			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d: %s", w.Code, tc.wantStatus, w.Body.String())
			}
			var resp ErrorResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v: %s", err, w.Body.String())
			}
			if resp.Error.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q", resp.Error.Code, tc.wantCode)
			}
			if resp.Error.Message != tc.wantMessage {
				t.Errorf("message = %q, want %q", resp.Error.Message, tc.wantMessage)
			}
			if strings.Contains(w.Body.String(), userSafeErrorSentinel) {
				t.Errorf("response body leaked internal sentinel: %s", w.Body.String())
			}
			logged := logBuf.String()
			if !strings.Contains(logged, "level=WARN") {
				t.Errorf("expected WARN log record, got: %s", logged)
			}
			if !strings.Contains(logged, userSafeErrorSentinel) {
				t.Errorf("expected WARN log to carry underlying detail %q, got: %s", userSafeErrorSentinel, logged)
			}
		})
	}
}

// TestUserSafeErrors_ImageHandlers_RedactsAndLogsWarn covers all five
// RuntimeError sites in image_handlers.go (handleImageStatus short/long,
// handleImagePull, handleImageDeleteLocal exists/remove): each must return
// HTTP 500 runtime_error with a generic runtimeOpError message (no raw runtime
// error or broker paths) and log the sanitized cause at WARN.
func TestUserSafeErrors_ImageHandlers_RedactsAndLogsWarn(t *testing.T) {
	const rawSecret = "img-registry-secret-9999"
	rawErr := fmt.Errorf("daemon error on %s fetching https://user:%s@registry.internal/v2/repo", userSafeErrorSentinel, rawSecret)

	cases := []struct {
		name        string
		method      string
		target      string
		body        string
		rt          *runtime.MockRuntime
		wantMessage string
	}{
		{
			name:   "handleImageStatus short image check error",
			method: http.MethodGet,
			target: "/api/v1/images/status?short=my-short:v1",
			rt: &runtime.MockRuntime{
				ImageExistsFunc: func(context.Context, string) (bool, error) { return false, rawErr },
			},
			wantMessage: "Failed to check image",
		},
		{
			name:   "handleImageStatus long image check error",
			method: http.MethodGet,
			target: "/api/v1/images/status?short=ok-short:v1&long=my-long:v1",
			rt: &runtime.MockRuntime{
				ImageExistsFunc: func(_ context.Context, image string) (bool, error) {
					if image == "my-long:v1" {
						return false, rawErr
					}
					return false, nil
				},
			},
			wantMessage: "Failed to check image",
		},
		{
			name:   "handleImagePull error",
			method: http.MethodPost,
			target: "/api/v1/images/pull",
			body:   `{"image":"registry.internal/org/agent:v1"}`,
			rt: &runtime.MockRuntime{
				PullImageFunc: func(context.Context, string) error { return rawErr },
			},
			wantMessage: "Failed to pull image",
		},
		{
			name:   "handleImageDeleteLocal image check error",
			method: http.MethodDelete,
			target: "/api/v1/images/local",
			body:   `{"image":"registry.internal/org/agent:v1"}`,
			rt: &runtime.MockRuntime{
				ImageExistsFunc: func(context.Context, string) (bool, error) { return false, rawErr },
			},
			wantMessage: "Failed to check image",
		},
		{
			name:   "handleImageDeleteLocal remove image error",
			method: http.MethodDelete,
			target: "/api/v1/images/local",
			body:   `{"image":"registry.internal/org/agent:v1"}`,
			rt: &runtime.MockRuntime{
				ImageExistsFunc: func(context.Context, string) (bool, error) { return true, nil },
				RemoveImageFunc: func(context.Context, string) error { return rawErr },
			},
			wantMessage: "Failed to remove image",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newImageTestServer(t, tc.rt)
			var logBuf bytes.Buffer
			srv.agentLifecycleLog = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

			var reqBody *strings.Reader
			if tc.body != "" {
				reqBody = strings.NewReader(tc.body)
			} else {
				reqBody = strings.NewReader("")
			}
			req := httptest.NewRequest(tc.method, tc.target, reqBody)
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)

			if w.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want %d: %s", w.Code, http.StatusInternalServerError, w.Body.String())
			}
			var resp ErrorResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v: %s", err, w.Body.String())
			}
			if resp.Error.Code != ErrCodeRuntimeError {
				t.Fatalf("code = %q, want %q", resp.Error.Code, ErrCodeRuntimeError)
			}
			if resp.Error.Message != tc.wantMessage {
				t.Errorf("message = %q, want %q", resp.Error.Message, tc.wantMessage)
			}
			body := w.Body.String()
			for _, leaked := range []string{userSafeErrorSentinel, rawSecret, "daemon error"} {
				if strings.Contains(body, leaked) {
					t.Errorf("response body leaked %q: %s", leaked, body)
				}
			}

			logged := logBuf.String()
			if !strings.Contains(logged, "level=WARN") {
				t.Errorf("expected WARN log record, got: %s", logged)
			}
			if !strings.Contains(logged, userSafeErrorSentinel) {
				t.Errorf("expected WARN log to carry sanitized cause %q, got: %s", userSafeErrorSentinel, logged)
			}
			if strings.Contains(logged, rawSecret) {
				t.Errorf("WARN log must redact credential %q: %s", rawSecret, logged)
			}
		})
	}
}

// TestUserSafeErrors_ReprovisionRefused_PathFree409AndLogsWarn proves that
// ErrReprovisionRefused 409 responses omit broker host paths (containing no
// path separators so the Hub's message filter can relay them cleanly) while
// logging the full path and sanitized cause server-side at WARN.
func TestUserSafeErrors_ReprovisionRefused_PathFree409AndLogsWarn(t *testing.T) {
	const brokerPath = "/var/lib/scion/broker-host/agents/reprov-1/workspace"
	const rawSecret = "reprov-secret-token-7777"

	cases := []struct {
		name           string
		err            error
		wantInMessage  string
		wantInWarnLog  []string
		forbidInLog    string
		forbidInClient []string
	}{
		{
			name: "missing git clone carries path only in WARN log",
			err: &agent.ReprovisionRefusedError{
				Path:   brokerPath,
				Reason: `agent "reprov-1" has no existing git clone; reincarnate does not create or recreate the workspace`,
			},
			wantInMessage:  "has no existing git clone",
			wantInWarnLog:  []string{brokerPath, "has no existing git clone"},
			forbidInClient: []string{brokerPath, "/"},
		},
		{
			name: "symlinked home carries path only in WARN log",
			err: &agent.ReprovisionRefusedError{
				Path:   "/var/lib/scion/broker-host/agents/reprov-1/home",
				Reason: "agent home is a symbolic link; it cannot be reset",
			},
			wantInMessage:  "agent home is a symbolic link",
			wantInWarnLog:  []string{"/var/lib/scion/broker-host/agents/reprov-1/home", "agent home is a symbolic link"},
			forbidInClient: []string{"/var/lib/scion", "/"},
		},
		{
			name: "wrapped resolution error sanitizes cause in WARN log",
			err: &agent.ReprovisionRefusedError{
				Path:   brokerPath,
				Reason: `agent "reprov-1" workspace path could not be resolved`,
				Err:    fmt.Errorf("stat %s: permission denied Authorization: Bearer %s", brokerPath, rawSecret),
			},
			wantInMessage:  "workspace path could not be resolved",
			wantInWarnLog:  []string{"workspace path could not be resolved", "permission denied"},
			forbidInLog:    rawSecret,
			forbidInClient: []string{brokerPath, rawSecret, "/"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, mgr := newTestServerWithProvisionCapture()
			mgr.reprovisionErr = tc.err
			var logBuf bytes.Buffer
			srv.agentLifecycleLog = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

			body := `{
				"name": "reprov-1",
				"id": "agent-uuid-reprov-safe",
				"slug": "reprov-1",
				"provisionOnly": true,
				"reprovision": true,
				"config": {"template": "claude"}
			}`
			req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)

			if w.Code != http.StatusConflict {
				t.Fatalf("status = %d, want %d: %s", w.Code, http.StatusConflict, w.Body.String())
			}
			var resp ErrorResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v: %s", err, w.Body.String())
			}
			if resp.Error.Code != ErrCodeConflict {
				t.Fatalf("code = %q, want %q", resp.Error.Code, ErrCodeConflict)
			}
			if !strings.Contains(resp.Error.Message, "reprovision refused") || !strings.Contains(resp.Error.Message, tc.wantInMessage) {
				t.Errorf("message = %q, want %q", resp.Error.Message, tc.wantInMessage)
			}
			if strings.ContainsAny(resp.Error.Message, `/\`) {
				t.Errorf("409 message must be path-free (no path separators for Hub relay filter): %q", resp.Error.Message)
			}
			for _, leaked := range tc.forbidInClient {
				if strings.Contains(resp.Error.Message, leaked) {
					t.Errorf("409 message leaked %q: %q", leaked, resp.Error.Message)
				}
			}

			logged := logBuf.String()
			if !strings.Contains(logged, "level=WARN") {
				t.Errorf("expected WARN log record, got: %s", logged)
			}
			for _, want := range tc.wantInWarnLog {
				if !strings.Contains(logged, want) {
					t.Errorf("expected WARN log to carry %q, got: %s", want, logged)
				}
			}
			if tc.forbidInLog != "" && strings.Contains(logged, tc.forbidInLog) {
				t.Errorf("WARN log must redact %q: %s", tc.forbidInLog, logged)
			}
		})
	}
}

// TestUserSafeErrors_WriteImageProvenanceError_AlignedWithStartContext covers
// *agent.ImageProvenanceError and *agent.AgentStateDirError in
// runtime_selection_profile.go: fixed user-safe 409 conflict messages matching
// start_context.go, logged at WARN (not ERROR) through sanitizeFailureCause.
func TestUserSafeErrors_WriteImageProvenanceError_AlignedWithStartContext(t *testing.T) {
	const hostPath = "/var/lib/scion/broker-host/agents/prov-1/image-provenance.json"
	const rawSecret = "prov-bearer-secret-8888"
	rawCause := fmt.Errorf("invalid character at %s Authorization: Bearer %s", userSafeErrorSentinel, rawSecret)

	cases := []struct {
		name        string
		op          string
		err         error
		wantMessage string
	}{
		{
			name:        "ImageProvenanceError returns fixed 409 and sanitized WARN",
			op:          "start agent",
			err:         &agent.ImageProvenanceError{Path: hostPath, Err: rawCause},
			wantMessage: "Failed to start agent: the agent's image provenance record is unusable; re-provision the agent (scion reincarnate, or delete and re-create it)",
		},
		{
			name:        "AgentStateDirError returns fixed 409 and sanitized WARN",
			op:          "restart agent",
			err:         &agent.AgentStateDirError{Path: hostPath, Err: rawCause},
			wantMessage: "Failed to restart agent: the agent's broker-side state directory is unavailable; re-provision the agent (scion reincarnate, or delete and re-create it)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer(t)
			var logBuf bytes.Buffer
			srv.agentLifecycleLog = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

			w := httptest.NewRecorder()
			srv.writeImageProvenanceError(w, tc.err, tc.op, "prov-1")

			if w.Code != http.StatusConflict {
				t.Fatalf("status = %d, want %d: %s", w.Code, http.StatusConflict, w.Body.String())
			}
			var resp ErrorResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v: %s", err, w.Body.String())
			}
			if resp.Error.Code != ErrCodeConflict {
				t.Fatalf("code = %q, want %q", resp.Error.Code, ErrCodeConflict)
			}
			if resp.Error.Message != tc.wantMessage {
				t.Errorf("message = %q, want %q", resp.Error.Message, tc.wantMessage)
			}
			body := w.Body.String()
			for _, leaked := range []string{hostPath, userSafeErrorSentinel, rawSecret, "invalid character"} {
				if strings.Contains(body, leaked) {
					t.Errorf("409 body leaked %q: %s", leaked, body)
				}
			}

			logged := logBuf.String()
			if !strings.Contains(logged, "level=WARN") {
				t.Errorf("expected WARN log record, got: %s", logged)
			}
			if strings.Contains(logged, "level=ERROR") {
				t.Errorf("expected WARN rather than ERROR log level, got: %s", logged)
			}
			if !strings.Contains(logged, hostPath) || !strings.Contains(logged, userSafeErrorSentinel) {
				t.Errorf("expected WARN log to carry path and sanitized cause, got: %s", logged)
			}
			if strings.Contains(logged, rawSecret) {
				t.Errorf("WARN log must redact credential %q: %s", rawSecret, logged)
			}
		})
	}
}

// TestUserSafeErrors_RegistrationErrors_SanitizesWarnLog proves that
// writeCreateRegistrationError and writeStartRegistrationError pass err.Error()
// through sanitizeFailureCause when emitting WARN logs.
func TestUserSafeErrors_RegistrationErrors_SanitizesWarnLog(t *testing.T) {
	const rawSecret = "reg-secret-token-6666"
	rawErr := fmt.Errorf("registry failure at %s https://user:%s@hub.internal/api", userSafeErrorSentinel, rawSecret)
	_, testSpan := noop.NewTracerProvider().Tracer("test").Start(context.Background(), "test-op")
	defer testSpan.End()

	cases := []struct {
		name   string
		invoke func(srv *Server, w *httptest.ResponseRecorder)
	}{
		{
			name: "writeCreateRegistrationError sanitizes WARN log",
			invoke: func(srv *Server, w *httptest.ResponseRecorder) {
				srv.writeCreateRegistrationError(w, testSpan, CreateAgentRequest{
					ID: "agent-reg-s1", ProjectID: "proj-1", Name: "agent-reg-s1", Slug: "agent-reg-s1",
				}, rawErr)
			},
		},
		{
			name: "writeStartRegistrationError sanitizes WARN log",
			invoke: func(srv *Server, w *httptest.ResponseRecorder) {
				srv.writeStartRegistrationError(w, testSpan, "agent-reg-s2", "proj-1", "run-1", rawErr)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer(t)
			var logBuf bytes.Buffer
			srv.agentLifecycleLog = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

			w := httptest.NewRecorder()
			tc.invoke(srv, w)

			if w.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want %d: %s", w.Code, http.StatusInternalServerError, w.Body.String())
			}
			logged := logBuf.String()
			if !strings.Contains(logged, "level=WARN") {
				t.Errorf("expected WARN log record, got: %s", logged)
			}
			if !strings.Contains(logged, userSafeErrorSentinel) || !strings.Contains(logged, redactedMarker) {
				t.Errorf("expected WARN log to carry sanitized cause and redaction marker, got: %s", logged)
			}
			if strings.Contains(logged, rawSecret) {
				t.Errorf("WARN log must redact credential %q: %s", rawSecret, logged)
			}
		})
	}
}
