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

package hub

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lifecycleResumeDispatcher extends createAgentDispatcher to record the
// resume flag passed to DispatchAgentStart, so tests of the /start lifecycle
// action can assert whether a harness resume was requested.
type lifecycleResumeDispatcher struct {
	createAgentDispatcher
	lastStartResume bool
}

func (d *lifecycleResumeDispatcher) DispatchAgentStart(_ context.Context, agent *store.Agent, _ string, resume bool) error {
	d.startCalled = true
	d.lastStartResume = resume
	// Mimic a real broker's start acknowledgment: handleAgentLifecycle reuses
	// the broker-reported phase off the agent pointer it passed in.
	agent.Phase = string(state.PhaseRunning)
	return nil
}

// TestAgentLifecycle_Start_ErrorPhase_ForceResume verifies that POSTing
// {"forceResume": true} to /start for an error-phase agent asks the broker
// to resume the harness session (best-effort resume), closing the gap noted
// in #1868: the lifecycle start handler previously had no way to request a
// resume for an agent that landed in phase=error.
func TestAgentLifecycle_Start_ErrorPhase_ForceResume(t *testing.T) {
	srv, s := testServer(t)
	disp := &lifecycleResumeDispatcher{}
	srv.SetDispatcher(disp)

	agent := setupBrokerAgentInPhase(t, s, "force", state.PhaseError)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/start",
		map[string]bool{"forceResume": true})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	assert.True(t, disp.startCalled, "DispatchAgentStart should be called")
	assert.True(t, disp.lastStartResume,
		"forceResume on an error-phase agent should request a harness resume")

	got, err := s.GetAgent(context.Background(), agent.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseRunning), got.Phase)
}

// TestAgentLifecycle_Start_ErrorPhase_NoForceResume_StartsFresh verifies that
// a plain start (no body, or forceResume omitted) on an error-phase agent
// keeps starting fresh — best-effort resume is opt-in only.
func TestAgentLifecycle_Start_ErrorPhase_NoForceResume_StartsFresh(t *testing.T) {
	srv, s := testServer(t)
	disp := &lifecycleResumeDispatcher{}
	srv.SetDispatcher(disp)

	agent := setupBrokerAgentInPhase(t, s, "plain", state.PhaseError)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/start", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	assert.True(t, disp.startCalled, "DispatchAgentStart should be called")
	assert.False(t, disp.lastStartResume,
		"a plain start on an error-phase agent must not resume the harness session")
}

// TestAgentLifecycle_Start_StoppedPhase_ForceResumeIgnored verifies that
// forceResume only ever applies to phase=error. A stopped agent restarts
// fresh via the plain start action regardless of forceResume, matching the
// create-agent resume path's resumeInPlaceDecision semantics.
func TestAgentLifecycle_Start_StoppedPhase_ForceResumeIgnored(t *testing.T) {
	srv, s := testServer(t)
	disp := &lifecycleResumeDispatcher{}
	srv.SetDispatcher(disp)

	agent := setupBrokerAgentInPhase(t, s, "stopped", state.PhaseStopped)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/start",
		map[string]bool{"forceResume": true})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	assert.True(t, disp.startCalled, "DispatchAgentStart should be called")
	assert.False(t, disp.lastStartResume,
		"forceResume must not apply outside phase=error")
}

// TestAgentLifecycle_Start_ErrorPhase_MalformedBody_Returns400 verifies that
// a malformed JSON body on /start is rejected with 400 Bad Request instead
// of being silently ignored. Previously the unmarshal error was discarded,
// so a malformed forceResume request would fall through to a fresh start
// and silently destroy the agent's interrupted harness session.
func TestAgentLifecycle_Start_ErrorPhase_MalformedBody_Returns400(t *testing.T) {
	srv, s := testServer(t)
	disp := &lifecycleResumeDispatcher{}
	srv.SetDispatcher(disp)

	agent := setupBrokerAgentInPhase(t, s, "malformed", state.PhaseError)

	rec := doRequestRaw(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/start",
		[]byte(`{"forceResume": `), "application/json")
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	assert.False(t, disp.startCalled,
		"a malformed request body must not reach the dispatcher")

	got, err := s.GetAgent(context.Background(), agent.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseError), got.Phase,
		"a rejected malformed body must not change the agent's phase")
}

// TestAgentLifecycle_Start_SuspendedPhase_AlwaysResumes verifies the
// pre-existing suspended-agent resume behavior is unaffected by the new
// forceResume handling.
func TestAgentLifecycle_Start_SuspendedPhase_AlwaysResumes(t *testing.T) {
	srv, s := testServer(t)
	disp := &lifecycleResumeDispatcher{}
	srv.SetDispatcher(disp)

	agent := setupBrokerAgentInPhase(t, s, "suspended", state.PhaseSuspended)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/start", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	assert.True(t, disp.startCalled, "DispatchAgentStart should be called")
	assert.True(t, disp.lastStartResume, "a suspended agent should always resume on start")
}

// TestAgentLifecycle_Start_ChunkedRequestBody verifies ptone/scion#5730:
// optional JSON bodies sent with chunked transfer encoding (ContentLength == -1)
// are decoded on /start, while an empty chunked body is treated as no options
// and malformed chunked JSON is rejected with 400.
func TestAgentLifecycle_Start_ChunkedRequestBody(t *testing.T) {
	doChunkedStart := func(t *testing.T, srv *Server, agentID string, body []byte) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentID+"/start", bytes.NewReader(body))
		req.ContentLength = -1
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	t.Run("chunked forceResume is honoured", func(t *testing.T) {
		srv, s := testServer(t)
		disp := &lifecycleResumeDispatcher{}
		srv.SetDispatcher(disp)
		agent := setupBrokerAgentInPhase(t, s, "chunked-resume", state.PhaseError)

		rec := doChunkedStart(t, srv, agent.ID, []byte(`{"forceResume":true}`))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.True(t, disp.startCalled)
		assert.True(t, disp.lastStartResume, "chunked forceResume body must be read")
	})

	t.Run("empty chunked body is treated as no options", func(t *testing.T) {
		srv, s := testServer(t)
		disp := &lifecycleResumeDispatcher{}
		srv.SetDispatcher(disp)
		agent := setupBrokerAgentInPhase(t, s, "chunked-empty", state.PhaseError)

		rec := doChunkedStart(t, srv, agent.ID, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.True(t, disp.startCalled)
		assert.False(t, disp.lastStartResume, "empty chunked body must start fresh")
	})

	t.Run("malformed chunked body returns 400", func(t *testing.T) {
		srv, s := testServer(t)
		disp := &lifecycleResumeDispatcher{}
		srv.SetDispatcher(disp)
		agent := setupBrokerAgentInPhase(t, s, "chunked-bad", state.PhaseError)

		rec := doChunkedStart(t, srv, agent.ID, []byte(`{"forceResume":`))
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.False(t, disp.startCalled)
	})
}
