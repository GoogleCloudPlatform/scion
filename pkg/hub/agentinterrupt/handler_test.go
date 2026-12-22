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

package agentinterrupt

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type fakeStatusStore struct {
	updateCalled bool
	gotUpdate    store.AgentStatusUpdate
	updateErr    error
	agent        *store.Agent
}

func (f *fakeStatusStore) UpdateAgentStatus(_ context.Context, _ string, u store.AgentStatusUpdate) error {
	f.updateCalled = true
	f.gotUpdate = u
	if f.updateErr != nil {
		return f.updateErr
	}
	if f.agent != nil {
		f.agent.Activity = u.Activity
		f.agent.ToolName = u.ToolName
	}
	return nil
}

func (f *fakeStatusStore) GetAgent(_ context.Context, _ string) (*store.Agent, error) {
	return f.agent, nil
}

func TestIsHarnessInterruptible(t *testing.T) {
	for _, h := range []string{"claude", "gemini-cli", "codex", "antigravity", "pi", "muse-code", "generic"} {
		if !IsHarnessInterruptible(h) {
			t.Errorf("IsHarnessInterruptible(%q) = false, want true", h)
		}
	}
	if IsHarnessInterruptible("shell") {
		t.Errorf("IsHarnessInterruptible(\"shell\") = true, want false")
	}
}

func TestHandle(t *testing.T) {
	runningAgent := func() *store.Agent {
		return &store.Agent{
			ID:        "agent-1",
			Slug:      "worker",
			ProjectID: "proj-1",
			Phase:     string(state.PhaseRunning),
			Activity:  string(state.ActivityWorking),
			RunID:     "run-42",
		}
	}

	t.Run("default forceIdle=true dispatches with cancelStatusRelay and updates status + SSE", func(t *testing.T) {
		ag := runningAgent()
		st := &fakeStatusStore{
			agent: ag,
		}
		var dispatchedCancel bool
		var publishedPrior string
		var publishedAgent *store.Agent

		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-1/interrupt", strings.NewReader("{}"))
		rec := httptest.NewRecorder()
		Handle(rec, req, ag, Deps{
			Store:          st,
			ResolveHarness: func(context.Context, *store.Agent) string { return "claude" },
			DispatchInterrupt: func(_ context.Context, _ *store.Agent, cancel bool) error {
				dispatchedCancel = cancel
				return nil
			},
			PublishStatus: func(_ context.Context, prior string, updated *store.Agent) {
				publishedPrior = prior
				publishedAgent = updated
			},
		})

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		if !dispatchedCancel {
			t.Errorf("expected cancelStatusRelay=true by default")
		}
		if !st.updateCalled {
			t.Fatalf("expected UpdateAgentStatus to be called")
		}
		if st.gotUpdate.Activity != string(state.ActivityIdle) ||
			st.gotUpdate.IfPhase != string(state.PhaseRunning) ||
			st.gotUpdate.IfRunID != "run-42" ||
			!st.gotUpdate.GuardReincarnation ||
			st.gotUpdate.ToolName != "" {
			t.Errorf("unexpected status update: %+v", st.gotUpdate)
		}
		if publishedPrior != string(state.ActivityWorking) || publishedAgent == nil || publishedAgent.Activity != string(state.ActivityIdle) {
			t.Errorf("unexpected SSE publish: prior=%q agent=%+v", publishedPrior, publishedAgent)
		}

		var resp Response
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if resp.Status != "interrupted" || resp.AgentID != "agent-1" || resp.Activity != "idle" || !resp.ActivityUpdated {
			t.Errorf("unexpected response: %+v", resp)
		}
	})

	t.Run("forceIdle=false skips status update and cancelStatusRelay", func(t *testing.T) {
		ag := runningAgent()
		st := &fakeStatusStore{agent: ag}
		dispatchedCancel := true

		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-1/interrupt", strings.NewReader(`{"forceIdle":false}`))
		rec := httptest.NewRecorder()
		Handle(rec, req, ag, Deps{
			Store:          st,
			ResolveHarness: func(context.Context, *store.Agent) string { return "claude" },
			DispatchInterrupt: func(_ context.Context, _ *store.Agent, cancel bool) error {
				dispatchedCancel = cancel
				return nil
			},
		})

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if dispatchedCancel {
			t.Errorf("expected cancelStatusRelay=false")
		}
		if st.updateCalled {
			t.Errorf("UpdateAgentStatus should not be called when forceIdle=false")
		}
		var resp Response
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if resp.ActivityUpdated || resp.Activity != "working" {
			t.Errorf("unexpected response: %+v", resp)
		}
	})

	t.Run("guard-dropped UpdateAgentStatus still returns 200 with activityUpdated=false", func(t *testing.T) {
		ag := runningAgent()
		st := &fakeStatusStore{updateErr: store.ErrPhaseMismatch, agent: ag}

		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-1/interrupt", nil)
		rec := httptest.NewRecorder()
		Handle(rec, req, ag, Deps{
			Store:             st,
			ResolveHarness:    func(context.Context, *store.Agent) string { return "claude" },
			DispatchInterrupt: func(context.Context, *store.Agent, bool) error { return nil },
		})

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var resp Response
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if resp.ActivityUpdated {
			t.Errorf("expected activityUpdated=false on ErrPhaseMismatch")
		}
	})

	t.Run("rejects unknown field and oversized body with 400", func(t *testing.T) {
		ag := runningAgent()
		for _, body := range []string{`{"keys":"C-c"}`, `{}{}`, strings.Repeat(" ", MaxRequestBodyBytes+1)} {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-1/interrupt", strings.NewReader(body))
			rec := httptest.NewRecorder()
			Handle(rec, req, ag, Deps{
				ResolveHarness: func(context.Context, *store.Agent) string { return "claude" },
			})
			if rec.Code != http.StatusBadRequest {
				t.Errorf("body len=%d: status = %d, want 400", len(body), rec.Code)
			}
		}
	})

	t.Run("rejects managed runtime and shell harness with 422", func(t *testing.T) {
		ag := runningAgent()
		rec := httptest.NewRecorder()
		Handle(rec, httptest.NewRequest(http.MethodPost, "/", nil), ag, Deps{
			IsManagedRuntime: func(string) bool { return true },
			ResolveHarness:   func(context.Context, *store.Agent) string { return "claude" },
		})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("managed runtime: status = %d, want 422", rec.Code)
		}

		rec = httptest.NewRecorder()
		Handle(rec, httptest.NewRequest(http.MethodPost, "/", nil), ag, Deps{
			ResolveHarness: func(context.Context, *store.Agent) string { return "shell" },
		})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("shell harness: status = %d, want 422", rec.Code)
		}
	})

	t.Run("rejects non-running, initializing, or soft-deleted agent with 409", func(t *testing.T) {
		cases := []*store.Agent{
			{ID: "a1", Phase: string(state.PhaseStopped), Activity: string(state.ActivityIdle)},
			{ID: "a2", Phase: string(state.PhaseRunning), Activity: string(state.ActivityInitializing)},
			{ID: "a3", Phase: string(state.PhaseRunning), Activity: string(state.ActivityWorking), DeletedAt: time.Now()},
		}
		for _, ag := range cases {
			rec := httptest.NewRecorder()
			Handle(rec, httptest.NewRequest(http.MethodPost, "/", nil), ag, Deps{
				ResolveHarness: func(context.Context, *store.Agent) string { return "claude" },
			})
			if rec.Code != http.StatusConflict {
				t.Errorf("agent %s: status = %d, want 409", ag.ID, rec.Code)
			}
		}
	})

	t.Run("maps dispatch errors to 422/503/504/502", func(t *testing.T) {
		cases := []struct {
			err        error
			wantStatus int
		}{
			{ErrUnsupported, http.StatusUnprocessableEntity},
			{ErrBrokerUnavailable, http.StatusServiceUnavailable},
			{context.DeadlineExceeded, http.StatusGatewayTimeout},
			{errors.New("boom"), http.StatusBadGateway},
		}
		for _, tc := range cases {
			ag := runningAgent()
			rec := httptest.NewRecorder()
			Handle(rec, httptest.NewRequest(http.MethodPost, "/", nil), ag, Deps{
				ResolveHarness:    func(context.Context, *store.Agent) string { return "claude" },
				DispatchInterrupt: func(context.Context, *store.Agent, bool) error { return tc.err },
			})
			if rec.Code != tc.wantStatus {
				t.Errorf("err=%v: status = %d, want %d", tc.err, rec.Code, tc.wantStatus)
			}
		}
	})
}
