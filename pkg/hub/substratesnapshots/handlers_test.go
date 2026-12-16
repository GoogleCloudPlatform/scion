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

package substratesnapshots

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
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeDispatcher struct {
	tagInfo   *SnapshotTagInfo
	tagErr    error
	revertErr error
	tagCalls  int
	revCalls  int
}

func (f *fakeDispatcher) DispatchAgentSnapshotTag(_ context.Context, _ *store.Agent, _ SnapshotTagRequest) (*SnapshotTagInfo, error) {
	f.tagCalls++
	return f.tagInfo, f.tagErr
}

func (f *fakeDispatcher) DispatchAgentRevert(_ context.Context, _ *store.Agent) error {
	f.revCalls++
	return f.revertErr
}

type fakeDeps struct {
	expEnabled     bool
	allowPublished bool
	agent          *store.Agent
	getErr         error
	hasDispatcher  bool
	dispatcher     Dispatcher
	priorIntent    store.RunIntent
	intentAt       time.Time
	intentSwaps    int
	revertedIntent bool
	finalizedOp    string
	dispatchErrOp  string
}

func (f *fakeDeps) ExperimentEnabled(string) bool                      { return f.expEnabled }
func (f *fakeDeps) AuthorizePublishedSnapshotTag(context.Context) bool { return f.allowPublished }
func (f *fakeDeps) GetAgent(context.Context, string) (*store.Agent, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	cp := *f.agent
	return &cp, nil
}
func (f *fakeDeps) DeleteStopNoop(*store.Agent) bool                              { return false }
func (f *fakeDeps) ReincarnationInFlight(*store.Agent) bool                       { return false }
func (f *fakeDeps) IsManagedAgentRuntime(string) bool                             { return false }
func (f *fakeDeps) WithLifecycleSuspendForce(ctx context.Context) context.Context { return ctx }
func (f *fakeDeps) NeverSuspendOverride(ctx context.Context, _ *store.Agent) (context.Context, bool, error) {
	return ctx, false, nil
}
func (f *fakeDeps) WriteNeverSuspendError(http.ResponseWriter, string, error) bool { return false }
func (f *fakeDeps) CheckPinnedPlacementBroker(context.Context, http.ResponseWriter, *store.Agent) bool {
	return true
}
func (f *fakeDeps) CheckBrokerAvailability(http.ResponseWriter, *http.Request, *store.Agent) bool {
	return true
}
func (f *fakeDeps) HasDispatcher() bool                             { return f.hasDispatcher }
func (f *fakeDeps) SnapshotDispatcher() Dispatcher                  { return f.dispatcher }
func (f *fakeDeps) RequireRuntimeBrokerAssigned(*store.Agent) error { return nil }
func (f *fakeDeps) DetachStopContext(ctx context.Context, _ http.ResponseWriter) (context.Context, context.CancelFunc) {
	return ctx, func() {}
}
func (f *fakeDeps) BeginLifecycleOp(string) func() { return func() {} }
func (f *fakeDeps) SwapRunIntent(context.Context, *store.Agent, store.RunIntent) (store.RunIntent, time.Time, error) {
	f.intentSwaps++
	return f.priorIntent, f.intentAt, nil
}
func (f *fakeDeps) SyncDispatch(ctx context.Context, fn func(context.Context) error) error {
	return fn(ctx)
}
func (f *fakeDeps) RevertSnapshotRunIntent(context.Context, string, time.Time, store.RunIntent) {
	f.revertedIntent = true
}
func (f *fakeDeps) ReleaseSupersededClaim(context.Context, string, string, time.Time) {}
func (f *fakeDeps) FinalizeSuspendedAfterSnapshotOp(_ context.Context, agent *store.Agent, _, opName, _, _, _ string, _ bool) error {
	f.finalizedOp = opName
	agent.Phase = string(state.PhaseSuspended)
	return nil
}
func (f *fakeDeps) WriteSnapshotDispatchError(w http.ResponseWriter, _ *store.Agent, opName string, _ error) {
	f.dispatchErrOp = opName
	apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict, "dispatch failed", nil)
}
func (f *fakeDeps) RedactAgentForResponse(_ context.Context, agent *store.Agent) store.Agent {
	return *agent
}

func TestHandlers_SnapshotTagAndRevertUnit(t *testing.T) {
	t.Run("experiment off returns 404 experiment_disabled", func(t *testing.T) {
		h := NewHandlers(&fakeDeps{expEnabled: false})
		rec := httptest.NewRecorder()
		h.HandleSnapshotTag(rec, httptest.NewRequest(http.MethodPost, "/api/v1/agents/a1/snapshot-tag", strings.NewReader(`{"name":"warm-v1"}`)), "a1")
		assert.Equal(t, http.StatusNotFound, rec.Code)

		rec = httptest.NewRecorder()
		h.HandleRevert(rec, httptest.NewRequest(http.MethodPost, "/api/v1/agents/a1/revert", nil), "a1")
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("validation and unknown fields rejected", func(t *testing.T) {
		h := NewHandlers(&fakeDeps{expEnabled: true})
		rec := httptest.NewRecorder()
		h.HandleSnapshotTag(rec, httptest.NewRequest(http.MethodPost, "/api/v1/agents/a1/snapshot-tag", strings.NewReader(`{"name":"warm-v1","bogus":true}`)), "a1")
		assert.Equal(t, http.StatusBadRequest, rec.Code)

		rec = httptest.NewRecorder()
		h.HandleSnapshotTag(rec, httptest.NewRequest(http.MethodPost, "/api/v1/agents/a1/snapshot-tag", strings.NewReader(`{"name":"../bad"}`)), "a1")
		assert.Equal(t, http.StatusBadRequest, rec.Code)

		rec = httptest.NewRecorder()
		h.HandleRevert(rec, httptest.NewRequest(http.MethodPost, "/api/v1/agents/a1/revert", strings.NewReader(`{"bogus":1}`)), "a1")
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("published tag denied when AuthorizePublishedSnapshotTag false", func(t *testing.T) {
		h := NewHandlers(&fakeDeps{expEnabled: true, allowPublished: false})
		rec := httptest.NewRecorder()
		h.HandleSnapshotTag(rec, httptest.NewRequest(http.MethodPost, "/api/v1/agents/a1/snapshot-tag", strings.NewReader(`{"name":"warm-v1","published":true}`)), "a1")
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("snapshot-tag dispatch success and failure rollback", func(t *testing.T) {
		disp := &fakeDispatcher{tagInfo: &SnapshotTagInfo{Atespace: "scion-p1", Name: "warm-v1"}}
		deps := &fakeDeps{
			expEnabled:    true,
			agent:         &store.Agent{ID: "a1", Phase: string(state.PhaseRunning), RunID: "run-1"},
			hasDispatcher: true,
			dispatcher:    disp,
			priorIntent:   store.RunIntentRunning,
		}
		h := NewHandlers(deps)
		rec := httptest.NewRecorder()
		h.HandleSnapshotTag(rec, httptest.NewRequest(http.MethodPost, "/api/v1/agents/a1/snapshot-tag", strings.NewReader(`{"name":"warm-v1"}`)), "a1")
		require.Equal(t, http.StatusOK, rec.Code)
		var resp SnapshotTagResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotNil(t, resp.Tag)
		assert.Equal(t, "warm-v1", resp.Tag.Name)
		assert.Equal(t, "snapshot-tag", deps.finalizedOp)
		assert.False(t, deps.revertedIntent)

		disp.tagErr = errors.New("conflict")
		rec = httptest.NewRecorder()
		h.HandleSnapshotTag(rec, httptest.NewRequest(http.MethodPost, "/api/v1/agents/a1/snapshot-tag", strings.NewReader(`{"name":"warm-v1"}`)), "a1")
		assert.Equal(t, http.StatusConflict, rec.Code)
		assert.True(t, deps.revertedIntent)
		assert.Equal(t, "snapshot-tag", deps.dispatchErrOp)
	})

	t.Run("Docker checks refused before the run intent changes", func(t *testing.T) {
		disp := &fakeDispatcher{tagInfo: &SnapshotTagInfo{Name: "warm-v1"}}
		deps := &fakeDeps{
			expEnabled: true,
			agent: &store.Agent{ID: "a1", Phase: string(state.PhaseRunning), RunID: "run-1",
				AppliedConfig: &store.AgentAppliedConfig{DockerCheck: true}},
			hasDispatcher: true,
			dispatcher:    disp,
			priorIntent:   store.RunIntentRunning,
		}
		h := NewHandlers(deps)
		rec := httptest.NewRecorder()
		h.HandleSnapshotTag(rec, httptest.NewRequest(http.MethodPost, "/api/v1/agents/a1/snapshot-tag", strings.NewReader(`{"name":"warm-v1"}`)), "a1")
		assert.Equal(t, http.StatusConflict, rec.Code)
		assert.Contains(t, rec.Body.String(), "Docker checks")

		rec = httptest.NewRecorder()
		h.HandleRevert(rec, httptest.NewRequest(http.MethodPost, "/api/v1/agents/a1/revert", nil), "a1")
		assert.Equal(t, http.StatusConflict, rec.Code)
		assert.Contains(t, rec.Body.String(), "Docker checks")

		assert.Zero(t, deps.intentSwaps)
		assert.Zero(t, disp.tagCalls+disp.revCalls)
		assert.Empty(t, deps.finalizedOp)
	})

	t.Run("revert dispatch success and failure rollback", func(t *testing.T) {
		disp := &fakeDispatcher{}
		deps := &fakeDeps{
			expEnabled:    true,
			agent:         &store.Agent{ID: "a1", Phase: string(state.PhaseError), RunID: "run-1"},
			hasDispatcher: true,
			dispatcher:    disp,
			priorIntent:   store.RunIntentRunning,
		}
		h := NewHandlers(deps)
		rec := httptest.NewRecorder()
		h.HandleRevert(rec, httptest.NewRequest(http.MethodPost, "/api/v1/agents/a1/revert", nil), "a1")
		require.Equal(t, http.StatusOK, rec.Code)
		var resp RevertAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.True(t, resp.Reverted)
		assert.Equal(t, "revert", deps.finalizedOp)

		disp.revertErr = errors.New("boom")
		rec = httptest.NewRecorder()
		h.HandleRevert(rec, httptest.NewRequest(http.MethodPost, "/api/v1/agents/a1/revert", nil), "a1")
		assert.Equal(t, http.StatusConflict, rec.Code)
		assert.True(t, deps.revertedIntent)
		assert.Equal(t, "revert", deps.dispatchErrOp)
	})
}
