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

	t.Run("forced idle transitions active-work states only and preserves sticky/error/idle states", func(t *testing.T) {
		cases := []struct {
			activity      state.Activity
			wantForceIdle bool
			wantActivity  string
		}{
			{state.ActivityWorking, true, string(state.ActivityIdle)},
			{state.ActivityThinking, true, string(state.ActivityIdle)},
			{state.ActivityExecuting, true, string(state.ActivityIdle)},
			{state.ActivityStalled, true, string(state.ActivityIdle)},
			{state.ActivityIdle, false, string(state.ActivityIdle)},
			{state.ActivityWaitingForInput, false, string(state.ActivityWaitingForInput)},
			{state.ActivityBlocked, false, string(state.ActivityBlocked)},
			{state.ActivityCompleted, false, string(state.ActivityCompleted)},
			{state.ActivityLimitsExceeded, false, string(state.ActivityLimitsExceeded)},
			{state.ActivityQuotaExhausted, false, string(state.ActivityQuotaExhausted)},
			{state.ActivityHarnessError, false, string(state.ActivityHarnessError)},
			{state.ActivityDegenerateOutput, false, string(state.ActivityDegenerateOutput)},
			{state.ActivityCrashed, false, string(state.ActivityCrashed)},
			{state.ActivityOffline, false, string(state.ActivityOffline)},
		}

		for _, tc := range cases {
			t.Run(string(tc.activity), func(t *testing.T) {
				ag := runningAgent()
				ag.Activity = string(tc.activity)
				st := &fakeStatusStore{agent: ag}
				var gotCancel bool
				published := false

				req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-1/interrupt", strings.NewReader("{}"))
				rec := httptest.NewRecorder()
				Handle(rec, req, ag, Deps{
					Store:          st,
					ResolveHarness: func(context.Context, *store.Agent) string { return "claude" },
					DispatchInterrupt: func(_ context.Context, _ *store.Agent, cancel bool) error {
						gotCancel = cancel
						return nil
					},
					PublishStatus: func(context.Context, string, *store.Agent) {
						published = true
					},
				})

				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
				}
				if gotCancel != tc.wantForceIdle {
					t.Errorf("cancelStatusRelay = %v, want %v", gotCancel, tc.wantForceIdle)
				}
				if st.updateCalled != tc.wantForceIdle {
					t.Errorf("UpdateAgentStatus called = %v, want %v", st.updateCalled, tc.wantForceIdle)
				}
				if published != tc.wantForceIdle {
					t.Errorf("PublishStatus called = %v, want %v", published, tc.wantForceIdle)
				}
				var resp Response
				if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
					t.Fatalf("decode response: %v", err)
				}
				if resp.ActivityUpdated != tc.wantForceIdle || resp.Activity != tc.wantActivity {
					t.Errorf("response = %+v, want activity=%q activityUpdated=%v", resp, tc.wantActivity, tc.wantForceIdle)
				}
			})
		}
	})

	t.Run("skips forced idle if agent transitioned to sticky state during broker dispatch", func(t *testing.T) {
		ag := runningAgent()
		storedCopy := *ag
		st := &fakeStatusStore{agent: &storedCopy}
		published := false

		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-1/interrupt", strings.NewReader("{}"))
		rec := httptest.NewRecorder()
		Handle(rec, req, ag, Deps{
			Store:          st,
			ResolveHarness: func(context.Context, *store.Agent) string { return "claude" },
			DispatchInterrupt: func(_ context.Context, _ *store.Agent, _ bool) error {
				storedCopy.Activity = string(state.ActivityCompleted)
				return nil
			},
			PublishStatus: func(context.Context, string, *store.Agent) {
				published = true
			},
		})

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if st.updateCalled {
			t.Errorf("UpdateAgentStatus should not be called when agent became completed mid-dispatch")
		}
		if published {
			t.Errorf("PublishStatus should not be called when forced idle was skipped")
		}
		var resp Response
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if resp.ActivityUpdated || resp.Activity != string(state.ActivityCompleted) {
			t.Errorf("response = %+v, want activity=completed activityUpdated=false", resp)
		}
	})

	t.Run("pre-dispatch target state guards reject with zero broker dispatches", func(t *testing.T) {
		leaseFuture := time.Now().UTC().Add(time.Minute)
		cases := []struct {
			name       string
			mutate     func(*store.Agent)
			deps       func(*Deps)
			wantStatus int
			wantAudit  string
		}{
			{
				name: "shell agent returns 422",
				deps: func(d *Deps) {
					d.IsShellAgent = func(*store.Agent) bool { return true }
				},
				wantStatus: http.StatusUnprocessableEntity,
				wantAudit:  "unsupported",
			},
			{
				name: "reincarnation in flight returns 409",
				deps: func(d *Deps) {
					d.IsReincarnationInFlight = func(*store.Agent) bool { return true }
				},
				wantStatus: http.StatusConflict,
				wantAudit:  "conflict",
			},
			{
				name: "deletion holds row returns 409",
				mutate: func(a *store.Agent) {
					a.DeletionState = "deleting"
					a.DeletionLeaseAt = &leaseFuture
				},
				wantStatus: http.StatusConflict,
				wantAudit:  "conflict",
			},
			{
				name: "agent held returns 409",
				deps: func(d *Deps) {
					d.IsAgentHeld = func(context.Context, string) (bool, error) { return true, nil }
				},
				wantStatus: http.StatusConflict,
				wantAudit:  "conflict",
			},
			{
				name: "agent hold lookup error fails closed with 409",
				deps: func(d *Deps) {
					d.IsAgentHeld = func(context.Context, string) (bool, error) { return false, errors.New("db error") }
				},
				wantStatus: http.StatusConflict,
				wantAudit:  "conflict",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ag := runningAgent()
				if tc.mutate != nil {
					tc.mutate(ag)
				}
				dispatched := false
				var gotAudit []AuditEvent
				deps := Deps{
					Store:          &fakeStatusStore{agent: ag},
					ResolveHarness: func(context.Context, *store.Agent) string { return "claude" },
					DispatchInterrupt: func(context.Context, *store.Agent, bool) error {
						dispatched = true
						return nil
					},
					RecordAudit: func(_ context.Context, evt AuditEvent) {
						gotAudit = append(gotAudit, evt)
					},
				}
				if tc.deps != nil {
					tc.deps(&deps)
				}
				rec := httptest.NewRecorder()
				Handle(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}")), ag, deps)
				if rec.Code != tc.wantStatus {
					t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.wantStatus, rec.Body.String())
				}
				if dispatched {
					t.Errorf("DispatchInterrupt must not be called when pre-dispatch guard rejects")
				}
				if len(gotAudit) != 1 || gotAudit[0].Outcome != tc.wantAudit || gotAudit[0].AgentID != ag.ID || gotAudit[0].ProjectID != ag.ProjectID {
					t.Errorf("unexpected audit events: %+v", gotAudit)
				}
			})
		}
	})

	t.Run("records audit callback on success and dispatch failure", func(t *testing.T) {
		ag := runningAgent()
		st := &fakeStatusStore{agent: ag}
		var events []AuditEvent

		rec := httptest.NewRecorder()
		Handle(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}")), ag, Deps{
			Store:             st,
			ResolveHarness:    func(context.Context, *store.Agent) string { return "claude" },
			DispatchInterrupt: func(context.Context, *store.Agent, bool) error { return nil },
			RecordAudit: func(_ context.Context, evt AuditEvent) {
				events = append(events, evt)
			},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if len(events) != 1 || events[0] != (AuditEvent{
			ProjectID:       "proj-1",
			AgentID:         "agent-1",
			Outcome:         "interrupted",
			ForceIdle:       true,
			ActivityUpdated: true,
		}) {
			t.Fatalf("unexpected success audit event: %+v", events)
		}

		events = nil
		ag2 := runningAgent()
		rec = httptest.NewRecorder()
		Handle(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"forceIdle":false}`)), ag2, Deps{
			Store:             &fakeStatusStore{agent: ag2},
			ResolveHarness:    func(context.Context, *store.Agent) string { return "claude" },
			DispatchInterrupt: func(context.Context, *store.Agent, bool) error { return errors.New("boom") },
			RecordAudit: func(_ context.Context, evt AuditEvent) {
				events = append(events, evt)
			},
		})
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502", rec.Code)
		}
		if len(events) != 1 || events[0] != (AuditEvent{
			ProjectID:       "proj-1",
			AgentID:         "agent-1",
			Outcome:         "delivery_failed",
			ForceIdle:       false,
			ActivityUpdated: false,
		}) {
			t.Fatalf("unexpected failure audit event: %+v", events)
		}
	})
}
