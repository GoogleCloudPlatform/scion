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

package convertadopt

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type fakeStore struct {
	store.Store
	mu      sync.Mutex
	brokers map[string]*store.RuntimeBroker
	agents  map[string]*store.Agent
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		brokers: map[string]*store.RuntimeBroker{},
		agents:  map[string]*store.Agent{},
	}
}

func (f *fakeStore) GetRuntimeBroker(_ context.Context, id string) (*store.RuntimeBroker, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.brokers[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *b
	return &cp, nil
}

func (f *fakeStore) GetAgent(_ context.Context, id string) (*store.Agent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.agents[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *a
	return &cp, nil
}

func (f *fakeStore) SetAgentPinnedRuntimeTarget(_ context.Context, agentID string, expected, next store.PinnedPlacement) (*store.Agent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.agents[agentID]
	if !ok {
		return nil, store.ErrNotFound
	}
	if next.RuntimeBrokerID == "" || next.RuntimeTargetID == "" || next.RuntimeTargetType == "" {
		return nil, store.ErrInvalidPinnedPlacement
	}
	if a.RuntimeBrokerID != expected.RuntimeBrokerID {
		return nil, store.ErrPinnedPlacementChanged
	}
	if expected.RuntimeTargetID == "" {
		if a.PinnedRuntimeBrokerID != "" || a.PinnedRuntimeTargetID != "" {
			return nil, store.ErrPinnedPlacementChanged
		}
	} else {
		if a.PinnedRuntimeBrokerID != expected.RuntimeBrokerID ||
			a.PinnedRuntimeTargetID != expected.RuntimeTargetID ||
			a.PinnedRuntimeTargetType != expected.RuntimeTargetType {
			return nil, store.ErrPinnedPlacementChanged
		}
	}
	a.RuntimeBrokerID = next.RuntimeBrokerID
	a.PinnedRuntimeBrokerID = next.RuntimeBrokerID
	a.PinnedRuntimeTargetID = next.RuntimeTargetID
	a.PinnedRuntimeTargetType = next.RuntimeTargetType
	a.StateVersion++
	cp := *a
	return &cp, nil
}

func (f *fakeStore) RestoreUnpinnedAgentPlacement(_ context.Context, agentID string, expected store.PinnedPlacement, legacyBrokerID string) (*store.Agent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.agents[agentID]
	if !ok {
		return nil, store.ErrNotFound
	}
	if expected.RuntimeBrokerID == "" || expected.RuntimeTargetID == "" || expected.RuntimeTargetType == "" || legacyBrokerID == "" {
		return nil, store.ErrInvalidPinnedPlacement
	}
	if a.RuntimeBrokerID != expected.RuntimeBrokerID ||
		a.PinnedRuntimeBrokerID != expected.RuntimeBrokerID ||
		a.PinnedRuntimeTargetID != expected.RuntimeTargetID ||
		a.PinnedRuntimeTargetType != expected.RuntimeTargetType {
		return nil, store.ErrPinnedPlacementChanged
	}
	a.RuntimeBrokerID = legacyBrokerID
	a.PinnedRuntimeBrokerID = ""
	a.PinnedRuntimeTargetID = ""
	a.PinnedRuntimeTargetType = ""
	a.StateVersion++
	cp := *a
	return &cp, nil
}

type fakeDeps struct {
	st                   store.Store
	actorID              string
	sessionStatus        int // 0 => allow; 401/403 => deny
	testAdminRefuses     bool
	allowUpdateBrokerIDs map[string]bool
}

func (d *fakeDeps) Store() store.Store { return d.st }

func (d *fakeDeps) RequireSessionCredential(w http.ResponseWriter, _ *http.Request) (string, bool) {
	switch d.sessionStatus {
	case http.StatusUnauthorized:
		apierr.Unauthorized(w)
		return "", false
	case http.StatusForbidden:
		apierr.Forbidden(w)
		return "", false
	}
	return d.actorID, true
}

func (d *fakeDeps) TestAdminPolicyRefuses(_ context.Context, _ string) bool {
	return d.testAdminRefuses
}

func (d *fakeDeps) AuthorizeBrokerUpdate(w http.ResponseWriter, _ *http.Request, broker *store.RuntimeBroker) bool {
	if d.allowUpdateBrokerIDs[broker.ID] {
		return true
	}
	apierr.Forbidden(w)
	return false
}

func seedBrokers(st *fakeStore) {
	st.brokers["legacy-1"] = &store.RuntimeBroker{
		ID:        "legacy-1",
		Name:      "broker-legacy",
		CreatedBy: "owner-1",
	}
	st.brokers["flat-1"] = &store.RuntimeBroker{
		ID:        "flat-1",
		Name:      "broker-flat",
		CreatedBy: "owner-1",
		RuntimeTarget: &api.RuntimeTargetDescriptor{
			ID:   "target-docker-1",
			Type: "docker",
		},
	}
}

func postJSON(t *testing.T, handler func(http.ResponseWriter, *http.Request), body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/runtime-brokers/legacy-1/conversion-adoption/apply", bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

func TestHandlers_Authz(t *testing.T) {
	baseReq := Request{
		FlatBrokerID:          "flat-1",
		FlatRuntimeTargetID:   "target-docker-1",
		FlatRuntimeTargetType: "docker",
		AgentIDs:              []string{"agent-1"},
	}

	t.Run("unauthenticated rejected with 401", func(t *testing.T) {
		st := newFakeStore()
		seedBrokers(st)
		st.agents["agent-1"] = &store.Agent{ID: "agent-1", Phase: string(state.PhaseSuspended), RuntimeBrokerID: "legacy-1"}
		h := NewHandlers(&fakeDeps{st: st, sessionStatus: http.StatusUnauthorized})
		rec := postJSON(t, func(w http.ResponseWriter, r *http.Request) { h.HandleApply(w, r, "legacy-1") }, baseReq)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})

	t.Run("non-session credential (agent/broker/UAT) rejected with 403", func(t *testing.T) {
		st := newFakeStore()
		seedBrokers(st)
		st.agents["agent-1"] = &store.Agent{ID: "agent-1", Phase: string(state.PhaseSuspended), RuntimeBrokerID: "legacy-1"}
		h := NewHandlers(&fakeDeps{st: st, sessionStatus: http.StatusForbidden})
		rec := postJSON(t, func(w http.ResponseWriter, r *http.Request) { h.HandleApply(w, r, "legacy-1") }, baseReq)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("missing broker.update on legacy broker rejected with 403", func(t *testing.T) {
		st := newFakeStore()
		seedBrokers(st)
		st.agents["agent-1"] = &store.Agent{ID: "agent-1", Phase: string(state.PhaseSuspended), RuntimeBrokerID: "legacy-1"}
		h := NewHandlers(&fakeDeps{st: st, actorID: "owner-1", allowUpdateBrokerIDs: map[string]bool{"flat-1": true}})
		rec := postJSON(t, func(w http.ResponseWriter, r *http.Request) { h.HandleApply(w, r, "legacy-1") }, baseReq)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("missing broker.update on flat broker rejected with 403", func(t *testing.T) {
		st := newFakeStore()
		seedBrokers(st)
		st.agents["agent-1"] = &store.Agent{ID: "agent-1", Phase: string(state.PhaseSuspended), RuntimeBrokerID: "legacy-1"}
		h := NewHandlers(&fakeDeps{st: st, actorID: "owner-1", allowUpdateBrokerIDs: map[string]bool{"legacy-1": true}})
		rec := postJSON(t, func(w http.ResponseWriter, r *http.Request) { h.HandleApply(w, r, "legacy-1") }, baseReq)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("test-admin policy refuses broker owned by another user", func(t *testing.T) {
		st := newFakeStore()
		seedBrokers(st)
		st.agents["agent-1"] = &store.Agent{ID: "agent-1", Phase: string(state.PhaseSuspended), RuntimeBrokerID: "legacy-1"}
		h := NewHandlers(&fakeDeps{
			st:                   st,
			actorID:              "other-admin",
			testAdminRefuses:     true,
			allowUpdateBrokerIDs: map[string]bool{"legacy-1": true, "flat-1": true},
		})
		rec := postJSON(t, func(w http.ResponseWriter, r *http.Request) { h.HandleApply(w, r, "legacy-1") }, baseReq)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("wrong HTTP method rejected with 405", func(t *testing.T) {
		st := newFakeStore()
		h := NewHandlers(&fakeDeps{st: st, actorID: "owner-1", allowUpdateBrokerIDs: map[string]bool{"legacy-1": true, "flat-1": true}})
		req := httptest.NewRequest(http.MethodGet, "/api/v1/runtime-brokers/legacy-1/conversion-adoption/apply", nil)
		rec := httptest.NewRecorder()
		h.HandleApply(rec, req, "legacy-1")
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	})
}

func TestHandlers_Validation(t *testing.T) {
	newOK := func(st *fakeStore) *Handlers {
		return NewHandlers(&fakeDeps{
			st:                   st,
			actorID:              "owner-1",
			allowUpdateBrokerIDs: map[string]bool{"legacy-1": true, "flat-1": true, "other-flat": true},
		})
	}

	t.Run("non-suspended agent rejected with 409", func(t *testing.T) {
		st := newFakeStore()
		seedBrokers(st)
		st.agents["agent-1"] = &store.Agent{ID: "agent-1", Phase: string(state.PhaseRunning), RuntimeBrokerID: "legacy-1"}
		h := newOK(st)
		rec := postJSON(t, func(w http.ResponseWriter, r *http.Request) { h.HandleApply(w, r, "legacy-1") }, Request{
			FlatBrokerID: "flat-1", FlatRuntimeTargetID: "target-docker-1", FlatRuntimeTargetType: "docker", AgentIDs: []string{"agent-1"},
		})
		assert.Equal(t, http.StatusConflict, rec.Code)
	})

	t.Run("active start claim rejected with 409", func(t *testing.T) {
		st := newFakeStore()
		seedBrokers(st)
		st.agents["agent-1"] = &store.Agent{ID: "agent-1", Phase: string(state.PhaseSuspended), RuntimeBrokerID: "legacy-1", StartClaimID: "claim-1"}
		h := newOK(st)
		rec := postJSON(t, func(w http.ResponseWriter, r *http.Request) { h.HandleApply(w, r, "legacy-1") }, Request{
			FlatBrokerID: "flat-1", FlatRuntimeTargetID: "target-docker-1", FlatRuntimeTargetType: "docker", AgentIDs: []string{"agent-1"},
		})
		assert.Equal(t, http.StatusConflict, rec.Code)
	})

	t.Run("active deletion state rejected with 409", func(t *testing.T) {
		st := newFakeStore()
		seedBrokers(st)
		st.agents["agent-1"] = &store.Agent{ID: "agent-1", Phase: string(state.PhaseSuspended), RuntimeBrokerID: "legacy-1", DeletionState: "deleting"}
		h := newOK(st)
		rec := postJSON(t, func(w http.ResponseWriter, r *http.Request) { h.HandleApply(w, r, "legacy-1") }, Request{
			FlatBrokerID: "flat-1", FlatRuntimeTargetID: "target-docker-1", FlatRuntimeTargetType: "docker", AgentIDs: []string{"agent-1"},
		})
		assert.Equal(t, http.StatusConflict, rec.Code)
	})

	t.Run("wrong legacy broker rejected with 409", func(t *testing.T) {
		st := newFakeStore()
		seedBrokers(st)
		st.agents["agent-1"] = &store.Agent{ID: "agent-1", Phase: string(state.PhaseSuspended), RuntimeBrokerID: "other-legacy"}
		h := newOK(st)
		rec := postJSON(t, func(w http.ResponseWriter, r *http.Request) { h.HandleApply(w, r, "legacy-1") }, Request{
			FlatBrokerID: "flat-1", FlatRuntimeTargetID: "target-docker-1", FlatRuntimeTargetType: "docker", AgentIDs: []string{"agent-1"},
		})
		assert.Equal(t, http.StatusConflict, rec.Code)
	})

	t.Run("mismatched flat target rejected with 409", func(t *testing.T) {
		st := newFakeStore()
		seedBrokers(st)
		st.agents["agent-1"] = &store.Agent{ID: "agent-1", Phase: string(state.PhaseSuspended), RuntimeBrokerID: "legacy-1"}
		h := newOK(st)
		rec := postJSON(t, func(w http.ResponseWriter, r *http.Request) { h.HandleApply(w, r, "legacy-1") }, Request{
			FlatBrokerID: "flat-1", FlatRuntimeTargetID: "wrong-target", FlatRuntimeTargetType: "docker", AgentIDs: []string{"agent-1"},
		})
		assert.Equal(t, http.StatusConflict, rec.Code)
	})
}

func TestHandlers_ApplyAndRollbackIdempotent(t *testing.T) {
	st := newFakeStore()
	seedBrokers(st)
	st.agents["a-1"] = &store.Agent{ID: "a-1", Phase: string(state.PhaseSuspended), RuntimeBrokerID: "legacy-1"}
	st.agents["a-2"] = &store.Agent{ID: "a-2", Phase: string(state.PhaseSuspended), RuntimeBrokerID: "legacy-1"}
	h := NewHandlers(&fakeDeps{
		st:                   st,
		actorID:              "owner-1",
		allowUpdateBrokerIDs: map[string]bool{"legacy-1": true, "flat-1": true},
	})
	req := Request{
		FlatBrokerID:          "flat-1",
		FlatRuntimeTargetID:   "target-docker-1",
		FlatRuntimeTargetType: "docker",
		AgentIDs:              []string{"a-1", "a-2"},
	}

	// First apply repins both agents.
	rec := postJSON(t, func(w http.ResponseWriter, r *http.Request) { h.HandleApply(w, r, "legacy-1") }, req)
	require.Equal(t, http.StatusOK, rec.Code)
	var applyResp ApplyResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &applyResp))
	assert.Equal(t, []string{"a-1", "a-2"}, applyResp.Adopted)
	assert.Empty(t, applyResp.AlreadyPinned)

	ag1 := st.agents["a-1"]
	assert.Equal(t, "flat-1", ag1.RuntimeBrokerID)
	assert.Equal(t, "flat-1", ag1.PinnedRuntimeBrokerID)
	assert.Equal(t, "target-docker-1", ag1.PinnedRuntimeTargetID)
	assert.Equal(t, "docker", ag1.PinnedRuntimeTargetType)

	// Retry apply is idempotent.
	rec = postJSON(t, func(w http.ResponseWriter, r *http.Request) { h.HandleApply(w, r, "legacy-1") }, req)
	require.Equal(t, http.StatusOK, rec.Code)
	applyResp = ApplyResponse{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &applyResp))
	assert.Empty(t, applyResp.Adopted)
	assert.Equal(t, []string{"a-1", "a-2"}, applyResp.AlreadyPinned)

	// First rollback reverts both agents to unpinned legacy-1.
	rec = postJSON(t, func(w http.ResponseWriter, r *http.Request) { h.HandleRollback(w, r, "legacy-1") }, req)
	require.Equal(t, http.StatusOK, rec.Code)
	var rbResp RollbackResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rbResp))
	assert.Equal(t, []string{"a-1", "a-2"}, rbResp.Reverted)
	assert.Empty(t, rbResp.AlreadyUnpinned)

	ag1 = st.agents["a-1"]
	assert.Equal(t, "legacy-1", ag1.RuntimeBrokerID)
	assert.Empty(t, ag1.PinnedRuntimeBrokerID)
	assert.Empty(t, ag1.PinnedRuntimeTargetID)
	assert.Empty(t, ag1.PinnedRuntimeTargetType)

	// Retry rollback is idempotent.
	rec = postJSON(t, func(w http.ResponseWriter, r *http.Request) { h.HandleRollback(w, r, "legacy-1") }, req)
	require.Equal(t, http.StatusOK, rec.Code)
	rbResp = RollbackResponse{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rbResp))
	assert.Empty(t, rbResp.Reverted)
	assert.Equal(t, []string{"a-1", "a-2"}, rbResp.AlreadyUnpinned)
}
