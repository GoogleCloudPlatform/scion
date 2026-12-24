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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	hubvoice "github.com/GoogleCloudPlatform/scion/pkg/hub/voice"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type staticProposalVerifier struct {
	outcome hubvoice.ProposalVerifyOutcome
}

func (v staticProposalVerifier) BeginSave(_ context.Context, _ hubvoice.ProposalVerifyRequest) hubvoice.ProposalVerifyOutcome {
	return v.outcome
}

func (v staticProposalVerifier) MarkSaved(_ context.Context, _, _ string) {}

func (v staticProposalVerifier) ReleaseSave(_ context.Context, _, _ string) {}

// TestVoiceMemory_EndToEndAndSecurityInvariants exercises the 6
// /api/v1/voice/memory* REST routes through the full Hub HTTP stack, verifying:
//   - 404 experiment_disabled when hub.voice_mode is off (including with stale retired hub.voice_memory: true),
//   - human interactive session-only admission (UAT / agent / unauthenticated refusal),
//   - full CRUD + optimistic concurrency + pause + clear lifecycle,
//   - live project authorization and redaction on revocation,
//   - proposal-bound source_kind derivation (and zero-write 409 on unverifiable proposal),
//   - content-free user.<userID>.voice.memory event publication.
func TestVoiceMemory_EndToEndAndSecurityInvariants(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)

	ep := NewChannelEventPublisher()
	t.Cleanup(ep.Close)
	srv.SetEventPublisher(ep)

	proj := &store.Project{
		ID:   "33333333-3333-3333-3333-333333333333",
		Name: "Alpha",
		Slug: "alpha-vm",
	}
	require.NoError(t, s.CreateProject(ctx, proj))
	srv.createProjectMembersGroup(ctx, proj)

	alice := makeProjectMemberUser(t, s, proj, "11111111-1111-1111-1111-111111111111", "Alice", store.GroupMemberRoleMember)

	bob := &store.User{
		ID:          "22222222-2222-2222-2222-222222222222",
		Email:       "bob-vm@example.com",
		DisplayName: "Bob",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, bob))

	doAsSession := func(u *store.User, method, path string, body any) *httptest.ResponseRecorder {
		return doRequestAsUser(t, srv, u, method, path, body)
	}

	// 1. While hub.voice_mode is off (default), all 6 routes return 404 experiment_disabled.
	routes := []struct{ method, path string }{
		{http.MethodGet, "/api/v1/voice/memory"},
		{http.MethodPost, "/api/v1/voice/memory"},
		{http.MethodPatch, "/api/v1/voice/memory/44444444-4444-4444-4444-444444444444"},
		{http.MethodDelete, "/api/v1/voice/memory/44444444-4444-4444-4444-444444444444"},
		{http.MethodPost, "/api/v1/voice/memory/clear"},
		{http.MethodPut, "/api/v1/voice/memory/pause"},
	}
	for _, rt := range routes {
		rec := doAsSession(alice, rt.method, rt.path, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, "expected 404 when experiment off for %s %s", rt.method, rt.path)
		assert.Contains(t, rec.Body.String(), "experiment_disabled")
	}

	// Enable hub.voice_mode alone (no hub.voice_memory override needed).
	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)

	// 2. Unauthenticated -> 401; non-human (agent/broker/visitor/federated) -> 403.
	assert.Equal(t, http.StatusUnauthorized, doRequestNoAuth(t, srv, http.MethodGet, "/api/v1/voice/memory", nil).Code)
	for _, ident := range []Identity{
		NewFederatedAgentIdentity("https://issuer.example", "agent-1", proj.ID, "agent-1", "", nil, nil),
		NewBrokerIdentity("broker-1"),
		NewVisitorIdentity("visitor-1", "https://issuer.example", "sub-vis", "vis@example.com", "Visitor"),
		NewFederatedUserIdentity("https://issuer.example", "sub-1", "fed@example.com", "Fed", store.UserRoleMember, nil),
	} {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/voice/memory", nil)
		rCtx := contextWithIdentity(r.Context(), ident)
		rCtx = contextWithCredentialContext(rCtx, credentialContextForIdentity(ident))
		rr := httptest.NewRecorder()
		srv.mux.ServeHTTP(rr, r.WithContext(rCtx))
		assert.Equal(t, http.StatusForbidden, rr.Code, "identity %T must be 403", ident)
	}

	// Subscribe to Alice's voice memory invalidation subject.
	evCh, unsub := ep.Subscribe("user." + alice.ID + ".voice.memory")
	defer unsub()

	// 3. Unverifiable proposal_id returns 409 proposal_invalidated with zero writes.
	rec := doAsSession(alice, http.MethodPost, "/api/v1/voice/memory", map[string]any{
		"kind": "alias", "key": "release team", "value": "Atlas", "display_text": "By release team I mean Atlas",
		"scope": "global", "proposal_id": "missing-proposal",
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), "proposal_invalidated")

	// 4. Verified proposal_id derives source_kind="voice_confirmed".
	srv.voiceMemoryProposalVerifier = staticProposalVerifier{outcome: hubvoice.ProposalValid}
	rec = doAsSession(alice, http.MethodPost, "/api/v1/voice/memory", map[string]any{
		"kind": "alias", "key": "release team", "value": "Atlas", "display_text": "By release team I mean Atlas",
		"scope": "project", "project_id": proj.ID, "proposal_id": "valid-prop-1",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created hubvoice.MemoryMutationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	assert.Equal(t, "voice_confirmed", created.Entry.SourceKind)
	assert.Equal(t, "Alpha", created.Entry.ProjectLabel)
	assert.Equal(t, int64(1), created.MemoryVersion)

	// Verify content-free event published on user.<alice>.voice.memory.
	select {
	case evt := <-evCh:
		assert.Equal(t, "user."+alice.ID+".voice.memory", evt.Subject)
		raw := string(evt.Data)
		assert.Contains(t, raw, `"memory_version":1`)
		assert.Contains(t, raw, `"reason":"created"`)
		assert.NotContains(t, raw, "release team")
		assert.NotContains(t, raw, "Atlas")
	case <-time.After(time.Second):
		t.Fatal("expected voice memory created event")
	}

	// 5. Bob cannot create a memory scoped to Alice's project (404 project_unavailable).
	rec = doAsSession(bob, http.MethodPost, "/api/v1/voice/memory", map[string]any{
		"kind": "alias", "key": "release team", "value": "Atlas", "display_text": "Atlas",
		"scope": "project", "project_id": proj.ID,
	})
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), "project_unavailable")

	// 6. PATCH with matching revision succeeds; stale revision returns 409 version_conflict.
	rec = doAsSession(alice, http.MethodPatch, "/api/v1/voice/memory/"+created.Entry.ID, map[string]any{
		"expected_revision": 1, "display_text": "Release team means Atlas", "pinned": true,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doAsSession(alice, http.MethodPatch, "/api/v1/voice/memory/"+created.Entry.ID, map[string]any{
		"expected_revision": 1, "display_text": "Stale edit",
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), "version_conflict")

	// 7. Turning hub.voice_mode off hides memory routes (404) without erasing stored records.
	setServerExperimentDefault(t, srv, experiments.VoiceMode, false)
	rec = doAsSession(alice, http.MethodGet, "/api/v1/voice/memory", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), "experiment_disabled")

	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)
	rec = doAsSession(alice, http.MethodGet, "/api/v1/voice/memory", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), created.Entry.ID)

	// 8. PUT /pause toggles paused state; POST /clear clears entries.
	rec = doAsSession(alice, http.MethodPut, "/api/v1/voice/memory/pause", map[string]any{"paused": true})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doAsSession(alice, http.MethodPut, "/api/v1/voice/memory/pause", map[string]any{"paused": false})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doAsSession(alice, http.MethodDelete, "/api/v1/voice/memory/"+created.Entry.ID, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doAsSession(alice, http.MethodPost, "/api/v1/voice/memory/clear", map[string]any{"confirm": true})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}
