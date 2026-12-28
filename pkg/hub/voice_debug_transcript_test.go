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
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

const dbgBase = "/api/v1/voice/debug-transcripts"

func TestVoiceDebugTranscriptHTTP_OwnerOnlyLifecycle(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)

	mk := func(id, email string, role string) *store.User {
		u := &store.User{ID: id, Email: email, DisplayName: id, Role: role, Status: "active"}
		require.NoError(t, s.CreateUser(ctx, u))
		return u
	}
	alice := mk("11111111-1111-1111-1111-111111111111", "alice-dbg@example.com", store.UserRoleMember)
	bob := mk("22222222-2222-2222-2222-222222222222", "bob-dbg@example.com", store.UserRoleMember)
	admin := mk("33333333-3333-3333-3333-333333333333", "admin-dbg@example.com", store.UserRoleAdmin)

	do := func(u *store.User, method, path string, body any) *httptest.ResponseRecorder {
		return doRequestAsUser(t, srv, u, method, path, body)
	}
	routes := []struct{ method, path string }{
		{http.MethodGet, dbgBase + "/status"},
		{http.MethodPost, dbgBase + "/start"},
		{http.MethodPost, dbgBase + "/stop"},
		{http.MethodGet, dbgBase + "/entries"},
		{http.MethodPost, dbgBase + "/export"},
		{http.MethodDelete, dbgBase + "/sessions/dbg_x"},
		{http.MethodDelete, dbgBase},
	}
	assertAllDisabled := func(label string) {
		for _, rt := range routes {
			rec := do(alice, rt.method, rt.path, map[string]any{})
			assert.Equal(t, http.StatusNotFound, rec.Code, "%s: %s %s", label, rt.method, rt.path)
			assert.Contains(t, rec.Body.String(), "experiment_disabled")
		}
	}

	// Default off, then each half of the dual gate alone.
	assertAllDisabled("default")
	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)
	assertAllDisabled("voice_mode only")
	setServerExperimentDefault(t, srv, experiments.VoiceMode, false)
	setServerExperimentDefault(t, srv, experiments.VoiceDebugTranscript, true)
	assertAllDisabled("debug flag only")
	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)

	// Unauthenticated and non-human callers are refused.
	assert.Equal(t, http.StatusUnauthorized, doRequestNoAuth(t, srv, http.MethodGet, dbgBase+"/status", nil).Code)
	for _, ident := range []Identity{
		NewBrokerIdentity("broker-1"),
		NewVisitorIdentity("visitor-1", "https://issuer.example", "sub-vis", "vis@example.com", "Visitor"),
	} {
		r := httptest.NewRequest(http.MethodGet, dbgBase+"/entries", nil)
		rCtx := contextWithIdentity(r.Context(), ident)
		rCtx = contextWithCredentialContext(rCtx, credentialContextForIdentity(ident))
		rr := httptest.NewRecorder()
		srv.mux.ServeHTTP(rr, r.WithContext(rCtx))
		assert.Equal(t, http.StatusForbidden, rr.Code, "identity %T", ident)
	}

	// No capture before explicit start: sink drops writes.
	st := srv.voiceDebugCaptureStore()
	sink := st.Sink(alice.ID, srv.voiceDebugGateEnabled)
	const sentinel = "synthetic-sentinel-alpha"
	ev := voiceproto.TurnCaptureEvent{
		EntryKind: voiceproto.DebugEntryOrdinaryTurn, TurnGroupKey: "g1", AttemptSeq: 1, PlaybackID: "pb1",
		IntendedSpeech: voiceproto.IntendedSpeechField{TaggedText: voiceproto.NewTaggedTextOK(sentinel), Source: voiceproto.IntendedSourceSynthesisInput},
	}
	rep := sink.(voiceproto.DebugGenerationReporter)
	stamp := func() voiceproto.TurnCaptureEvent { e := ev; e.CaptureGen = rep.CaptureGeneration(); return e }
	assert.False(t, sink.Active())
	sink.RecordTurn(stamp())
	rec := do(alice, http.MethodGet, dbgBase+"/status", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Contains(t, rec.Body.String(), `"active":false`)

	// Explicit start, record, owner reads.
	rec = do(alice, http.MethodPost, dbgBase+"/start", map[string]any{})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var status struct {
		Active       bool    `json:"active"`
		LogSessionID string  `json:"log_session_id"`
		EntryCount   int     `json:"entry_count"`
		StoppedAt    *string `json:"stopped_at"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &status))
	require.True(t, status.Active)
	require.NotEmpty(t, status.LogSessionID)
	firstStatus := status
	assert.True(t, sink.Active())
	sink.RecordTurn(stamp())

	rec = do(alice, http.MethodGet, dbgBase+"/entries", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), sentinel)
	var list struct {
		Entries []struct {
			EntryID string `json:"entry_id"`
		} `json:"entries"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.Len(t, list.Entries, 1)
	entryID := list.Entries[0].EntryID

	// Cross-user and admin refusal: nothing of alice's is visible or reachable.
	for _, other := range []*store.User{bob, admin} {
		rec = do(other, http.MethodGet, dbgBase+"/entries", nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, other.ID)
		assert.NotContains(t, rec.Body.String(), sentinel)
		rec = do(other, http.MethodGet, dbgBase+"/status", nil)
		assert.Contains(t, rec.Body.String(), `"active":false`)
		assert.NotContains(t, rec.Body.String(), status.LogSessionID)
		rec = do(other, http.MethodPost, dbgBase+"/export", map[string]any{"entry_ids": []string{entryID}})
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.NotContains(t, rec.Body.String(), sentinel)
		rec = do(other, http.MethodDelete, dbgBase+"/sessions/"+status.LogSessionID, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)
		rec = do(other, http.MethodPost, dbgBase+"/stop", map[string]any{})
		assert.Equal(t, http.StatusOK, rec.Code)
	}
	assert.True(t, sink.Active(), "another caller's stop must not end alice's capture")

	// Redacted export of the owner's own entry.
	rec = do(alice, http.MethodPost, dbgBase+"/export", map[string]any{"entry_ids": []string{entryID}, "redact_fields": []string{"intended_speech"}})
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, rec.Body.String(), sentinel)

	// Closing the gate revokes the capture for good: re-enabling it must not
	// resume capture, and the owner has to start again.
	setServerExperimentDefault(t, srv, experiments.VoiceDebugTranscript, false)
	assert.False(t, sink.Active())
	sink.RecordTurn(stamp())
	setServerExperimentDefault(t, srv, experiments.VoiceDebugTranscript, true)
	assert.False(t, sink.Active(), "gate recovery must not resume capture")
	_, entries, err := st.Entries(alice.ID, "")
	require.NoError(t, err)
	assert.Len(t, entries, 1)
	rec = do(alice, http.MethodGet, dbgBase+"/status", nil)
	assert.Contains(t, rec.Body.String(), `"active":false`)
	assert.Contains(t, rec.Body.String(), `"stop_reason":"revoked"`)
	rec = do(alice, http.MethodPost, dbgBase+"/start", map[string]any{})
	require.Equal(t, http.StatusOK, rec.Code)
	var restarted struct {
		Active       bool   `json:"active"`
		LogSessionID string `json:"log_session_id"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &restarted))
	assert.True(t, restarted.Active)
	assert.NotEqual(t, status.LogSessionID, restarted.LogSessionID)
	sink.RecordTurn(stamp())
	_, entries, err = st.Entries(alice.ID, "")
	require.NoError(t, err)
	require.Len(t, entries, 1, "only the new capture's entry is current")
	status.LogSessionID = restarted.LogSessionID

	// Stop rejects late writes but keeps entries readable.
	rec = do(alice, http.MethodPost, dbgBase+"/stop", map[string]any{})
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"active":false`)
	assert.False(t, sink.Active())
	sink.RecordTurn(stamp())
	sink.UpdatePlaybackStatus("pb1", voiceproto.PlaybackStatus{PlaybackAckReceived: true})
	_, entries, err = st.Entries(alice.ID, "")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.False(t, entries[0].BrowserPlaybackStatus.PlaybackAckReceived)

	// Deleting the current log B makes it inaccessible and rejects late writes,
	// and an unqualified read never falls back to the retained, revoked log A.
	firstLogID := firstStatus.LogSessionID
	rec = do(alice, http.MethodDelete, dbgBase+"/sessions/"+status.LogSessionID, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, http.StatusNotFound, do(alice, http.MethodDelete, dbgBase+"/sessions/"+status.LogSessionID, nil).Code)
	assert.Equal(t, http.StatusNotFound, do(alice, http.MethodGet, dbgBase+"/entries", nil).Code)
	assert.Equal(t, http.StatusNotFound, do(alice, http.MethodGet, dbgBase+"/entries?log_session_id="+status.LogSessionID, nil).Code)
	rec = do(alice, http.MethodGet, dbgBase+"/status", nil)
	assert.Contains(t, rec.Body.String(), `"active":false`)
	assert.NotContains(t, rec.Body.String(), firstLogID, "status must not fall back to the older log")
	assert.NotContains(t, rec.Body.String(), `"entry_count":1`)
	assert.False(t, sink.Active())
	sink.RecordTurn(stamp())
	_, _, err = st.Entries(alice.ID, status.LogSessionID)
	assert.Error(t, err)

	// A stays readable only by explicit selection, and only by its owner.
	rec = do(alice, http.MethodGet, dbgBase+"/entries?log_session_id="+firstLogID, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), sentinel)
	assert.Equal(t, http.StatusNotFound, do(bob, http.MethodGet, dbgBase+"/entries?log_session_id="+firstLogID, nil).Code)

	// Delete-all removes the rest.
	rec = do(alice, http.MethodDelete, dbgBase, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, http.StatusNotFound, do(alice, http.MethodGet, dbgBase+"/entries?log_session_id="+firstLogID, nil).Code)
	sink.RecordTurn(stamp())
	_, _, err = st.Entries(alice.ID, "")
	assert.Error(t, err)
}
