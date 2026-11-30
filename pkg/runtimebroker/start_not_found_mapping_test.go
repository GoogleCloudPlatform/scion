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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

// A start whose Manager.Start fails on a missing harness-config or template
// reports that resource with 404 not_found through notFoundMessage, matching
// create (ptone/scion#1316) and restart (ptone/scion#5433) rather than falling
// through to 500 runtime_error (ptone/scion#5682).
func TestStartAgent_MissingHarnessConfigOrTemplateReturnsNotFound(t *testing.T) {
	for _, tc := range []struct {
		name       string
		reqBody    string
		startErr   error
		wantStatus int
		wantCode   string
		wantMsg    string
	}{
		{
			name:       "missing harness-config",
			reqBody:    `{}`,
			startErr:   fmt.Errorf("provision: %w", &config.HarnessConfigNotFoundError{Name: "claude-custom", Searched: []string{"/home/x/.scion/harness-configs"}}),
			wantStatus: http.StatusNotFound,
			wantCode:   ErrCodeNotFound,
			wantMsg:    `Failed to start agent: harness-config "claude-custom" not found`,
		},
		{
			name:       "missing template",
			reqBody:    `{}`,
			startErr:   fmt.Errorf("provision: %w", &config.TemplateNotFoundError{Name: "web-tpl"}),
			wantStatus: http.StatusNotFound,
			wantCode:   ErrCodeNotFound,
			wantMsg:    `Failed to start agent: template "web-tpl" not found`,
		},
		{
			name:       "bare template sentinel uses request templateName",
			reqBody:    `{"templateName":"from-req"}`,
			startErr:   config.ErrTemplateNotFound,
			wantStatus: http.StatusNotFound,
			wantCode:   ErrCodeNotFound,
			wantMsg:    `Failed to start agent: template "from-req" not found`,
		},
		{
			name:       "other not found error stays 500 runtime_error",
			reqBody:    `{}`,
			startErr:   errors.New("container not found"),
			wantStatus: http.StatusInternalServerError,
			wantCode:   ErrCodeRuntimeError,
			wantMsg:    "Failed to start agent",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer(t)
			srv.manager.(*mockManager).startErr = tc.startErr
			req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/test-agent-1/start", strings.NewReader(tc.reqBody))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)

			if w.Code != tc.wantStatus {
				t.Fatalf("expected %d, got %d: %s", tc.wantStatus, w.Code, w.Body.String())
			}
			var body struct {
				Error struct {
					Code    string         `json:"code"`
					Message string         `json:"message"`
					Details map[string]any `json:"details"`
				} `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode %s: %v", w.Body.String(), err)
			}
			if body.Error.Code != tc.wantCode {
				t.Errorf("code = %q, want %q (body %s)", body.Error.Code, tc.wantCode, w.Body.String())
			}
			if body.Error.Message != tc.wantMsg {
				t.Errorf("message = %q, want %q", body.Error.Message, tc.wantMsg)
			}
			if strings.Contains(w.Body.String(), "/home/x") {
				t.Errorf("the response names a broker path: %s", w.Body.String())
			}
			if got, _ := body.Error.Details["startAttempted"].(bool); !got {
				t.Errorf("expected details.startAttempted=true, got %v", body.Error.Details)
			}
		})
	}
}
