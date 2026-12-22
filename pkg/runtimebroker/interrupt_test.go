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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
)

type interruptRecordingManager struct {
	*mockManager
	called          bool
	gotAgentID      string
	gotProjectID    string
	gotCancelStatus bool
	interruptErr    error
}

func (m *interruptRecordingManager) Interrupt(_ context.Context, agentID, projectID string, cancelStatusRelay bool) error {
	m.called = true
	m.gotAgentID = agentID
	m.gotProjectID = projectID
	m.gotCancelStatus = cancelStatusRelay
	return m.interruptErr
}

func TestBrokerInterruptAgent(t *testing.T) {
	t.Run("delivers interrupt with cancel_status_relay", func(t *testing.T) {
		mgr := &interruptRecordingManager{mockManager: &mockManager{}}
		srv := newTestServerWithManager(t, mgr)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/worker/interrupt?projectId=proj-1",
			strings.NewReader(`{"project_id":"proj-1","cancel_status_relay":true}`))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		if !mgr.called || mgr.gotAgentID != "worker" || mgr.gotProjectID != "proj-1" || !mgr.gotCancelStatus {
			t.Fatalf("unexpected interrupt call: called=%v id=%q proj=%q cancel=%v",
				mgr.called, mgr.gotAgentID, mgr.gotProjectID, mgr.gotCancelStatus)
		}
	})

	t.Run("returns 422 on ErrInterruptUnsupported", func(t *testing.T) {
		mgr := &interruptRecordingManager{
			mockManager:  &mockManager{},
			interruptErr: agent.ErrInterruptUnsupported,
		}
		srv := newTestServerWithManager(t, mgr)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/shell-box/interrupt?projectId=proj-1",
			bytes.NewReader([]byte(`{}`)))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422; body = %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("rejects unknown JSON field with 400", func(t *testing.T) {
		mgr := &interruptRecordingManager{mockManager: &mockManager{}}
		srv := newTestServerWithManager(t, mgr)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/worker/interrupt?projectId=proj-1",
			strings.NewReader(`{"keys":"C-c"}`))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
		}
		if mgr.called {
			t.Fatal("mgr.Interrupt should not be called on invalid request")
		}
	})
}
