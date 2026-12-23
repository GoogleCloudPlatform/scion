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

package voice

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authctx"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/voicememory"
)

type fakeProposalVerifier struct {
	mu      sync.Mutex
	outcome ProposalVerifyOutcome
	calls   []ProposalVerifyRequest
	saving  map[string]bool
	saved   map[string]bool
}

func (f *fakeProposalVerifier) BeginSave(_ context.Context, req ProposalVerifyRequest) ProposalVerifyOutcome {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	if (f.saved != nil && f.saved[req.ProposalID]) || (f.saving != nil && f.saving[req.ProposalID]) {
		return ProposalInvalidated
	}
	if f.outcome == ProposalValid {
		if f.saving == nil {
			f.saving = make(map[string]bool)
		}
		f.saving[req.ProposalID] = true
	}
	return f.outcome
}

func (f *fakeProposalVerifier) MarkSaved(_ context.Context, _, proposalID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.saving != nil {
		delete(f.saving, proposalID)
	}
	if f.saved == nil {
		f.saved = make(map[string]bool)
	}
	f.saved[proposalID] = true
}

func (f *fakeProposalVerifier) ReleaseSave(_ context.Context, _, proposalID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.saving != nil {
		delete(f.saving, proposalID)
	}
}

type fakeMemoryHandlerDeps struct {
	store      MemoryStore
	expEnabled bool
	admit      AdmitResult
	originOK   bool
	projects   map[string]string // allowed projectID -> label
	agents     map[string]string // allowed agentID -> label
	verifier   ProposalVerifier
	published  []publishedMemEvent
	audits     []MemoryAuditEvent
	now        time.Time
}

type publishedMemEvent struct {
	userID  string
	version int64
	reason  string
}

func (d *fakeMemoryHandlerDeps) Store() MemoryStore                           { return d.store }
func (d *fakeMemoryHandlerDeps) MemoryExperimentEnabled() bool                { return d.expEnabled }
func (d *fakeMemoryHandlerDeps) AdmitUserRequest(_ *http.Request) AdmitResult { return d.admit }
func (d *fakeMemoryHandlerDeps) CheckOrigin(_ *http.Request) bool             { return d.originOK }
func (d *fakeMemoryHandlerDeps) RejectTestAdminWrite(_ http.ResponseWriter, _ *http.Request) bool {
	return false
}
func (d *fakeMemoryHandlerDeps) AuditActor(_ *http.Request, ownerUserID string) voicememory.AuditActor {
	return voicememory.AuditActor{PrincipalKind: "user", PrincipalID: ownerUserID, ExecutorKind: "http", ExecutorID: "voice-memory"}
}
func (d *fakeMemoryHandlerDeps) CheckProjectRead(_ context.Context, _ *http.Request, projectID string) (bool, string) {
	lbl, ok := d.projects[projectID]
	return ok, lbl
}
func (d *fakeMemoryHandlerDeps) CheckAgentRead(_ context.Context, _ *http.Request, agentID string) (bool, string) {
	lbl, ok := d.agents[agentID]
	return ok, lbl
}
func (d *fakeMemoryHandlerDeps) ProposalVerifier() ProposalVerifier { return d.verifier }
func (d *fakeMemoryHandlerDeps) PublishMemoryChanged(_ context.Context, ownerUserID string, memoryVersion int64, reason string) {
	d.published = append(d.published, publishedMemEvent{userID: ownerUserID, version: memoryVersion, reason: reason})
}
func (d *fakeMemoryHandlerDeps) EmitAuditEvent(_ *http.Request, evt MemoryAuditEvent) {
	d.audits = append(d.audits, evt)
}
func (d *fakeMemoryHandlerDeps) Now() time.Time { return d.now }

func TestMemoryHandler_ProposalBoundSaveSeamAndScopeRules(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	u, err := client.User.Create().SetEmail("vm-http@example.com").SetDisplayName("HTTP User").Save(ctx)
	require.NoError(t, err)
	proj, err := client.Project.Create().SetName("Alpha").SetSlug("alpha").Save(ctx)
	require.NoError(t, err)
	agentID := uuid.New()

	deps := &fakeMemoryHandlerDeps{
		store:      entadapter.NewVoiceMemoryStore(client),
		expEnabled: true,
		admit:      AdmitResult{Status: http.StatusOK, Snapshot: AuthSnapshot{UserID: u.ID.String()}},
		originOK:   true,
		projects:   map[string]string{proj.ID.String(): "Alpha"},
		agents:     map[string]string{agentID.String(): "Atlas"},
		now:        time.Date(2026, 12, 22, 19, 0, 0, 0, time.UTC),
	}
	h := NewMemoryHandler(deps)

	doJSON := func(method, path string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			require.NoError(t, json.NewEncoder(&buf).Encode(body))
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		switch {
		case method == http.MethodGet && path == "/api/v1/voice/memory":
			h.HandleList(rec, req)
		case method == http.MethodPost && path == "/api/v1/voice/memory":
			h.HandleCreate(rec, req)
		default:
			t.Fatalf("unexpected %s %s", method, path)
		}
		return rec
	}

	// 1. Client-supplied source_kind is rejected with 422 and zero writes.
	rec := doJSON(http.MethodPost, "/api/v1/voice/memory", map[string]any{
		"kind": "alias", "key": "release team", "value": "Atlas", "display_text": "Atlas",
		"scope": "global", "source_kind": "voice_confirmed",
	})
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)

	// 2. Non-empty proposal_id with nil verifier (e.g., cross-Hub Hub A -> Hub B)
	// returns 409 proposal_invalidated with ZERO DB writes and NEVER falls back to web_manual.
	rec = doJSON(http.MethodPost, "/api/v1/voice/memory", map[string]any{
		"kind": "alias", "key": "release team", "value": "Atlas", "display_text": "Atlas",
		"scope": "global", "proposal_id": "prop-from-hub-a",
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), "proposal_invalidated")

	listed, err := deps.store.ListVoiceMemory(ctx, u.ID.String(), deps.now)
	require.NoError(t, err)
	assert.Empty(t, listed.Entries, "unverifiable proposal_id must write zero rows")

	// 3. Verifier returning ProposalInvalidated (canceled/superseded/expired) -> 409 with zero writes.
	deps.verifier = &fakeProposalVerifier{outcome: ProposalInvalidated}
	rec = doJSON(http.MethodPost, "/api/v1/voice/memory", map[string]any{
		"kind": "alias", "key": "release team", "value": "Atlas", "display_text": "Atlas",
		"scope": "global", "proposal_id": "prop-canceled",
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), "proposal_invalidated")

	// 4. Verifier returning ProposalValid -> 201 with Hub-derived source_kind="voice_confirmed".
	deps.verifier = &fakeProposalVerifier{outcome: ProposalValid}
	v0 := int64(0)
	rec = doJSON(http.MethodPost, "/api/v1/voice/memory", map[string]any{
		"kind": "alias", "key": "release team", "value": "Atlas", "display_text": "By release team I mean Atlas",
		"scope": "global", "proposal_id": "prop-valid-1", "proposal_memory_version": v0,
		// Global scope drops any project-bound ref_kind/ref_id.
		"ref_kind": "agent", "ref_id": agentID.String(),
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var createdResp MemoryMutationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &createdResp))
	assert.Equal(t, "voice_confirmed", createdResp.Entry.SourceKind)
	assert.Equal(t, "none", createdResp.Entry.RefKind)
	assert.Empty(t, createdResp.Entry.RefID)

	// 5. Stale proposal_memory_version (0 when DB is now at 1) -> 409 proposal_invalidated.
	rec = doJSON(http.MethodPost, "/api/v1/voice/memory", map[string]any{
		"kind": "fact", "key": "day", "value": "Thursday", "display_text": "Thursday reviews",
		"scope": "global", "proposal_id": "prop-stale-ver", "proposal_memory_version": v0,
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), "proposal_invalidated")

	// 6. Empty proposal_id -> 201 with Hub-derived source_kind="web_manual", project-scoped + agent ref.
	rec = doJSON(http.MethodPost, "/api/v1/voice/memory", map[string]any{
		"kind": "alias", "key": "release team", "value": "Atlas", "display_text": "Alpha release team",
		"scope": "project", "project_id": proj.ID.String(),
		"ref_kind": "agent", "ref_id": agentID.String(),
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var projResp MemoryMutationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &projResp))
	assert.Equal(t, "web_manual", projResp.Entry.SourceKind)
	assert.Equal(t, "Alpha", projResp.Entry.ProjectLabel)
	assert.Equal(t, "Atlas", projResp.Entry.RefLabel)
	assert.Equal(t, VoiceMemoryAccessActive, projResp.Entry.AccessStatus)

	// 7. Revoke project & agent access -> GET projects access_status="inaccessible" with redacted labels.
	delete(deps.projects, proj.ID.String())
	delete(deps.agents, agentID.String())
	rec = doJSON(http.MethodGet, "/api/v1/voice/memory", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var listResp MemoryListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listResp))
	require.Len(t, listResp.Entries, 2)
	var foundProj *MemoryEntryDTO
	for i := range listResp.Entries {
		if listResp.Entries[i].ID == projResp.Entry.ID {
			foundProj = &listResp.Entries[i]
		}
	}
	require.NotNil(t, foundProj)
	assert.Equal(t, VoiceMemoryAccessInaccessible, foundProj.AccessStatus)
	assert.Equal(t, unavailableProjectLabel, foundProj.ProjectLabel)
	assert.Equal(t, unavailableTargetLabel, foundProj.RefLabel)

	// 8. Experiment disabled returns 404 experiment_disabled.
	deps.expEnabled = false
	rec = doJSON(http.MethodGet, "/api/v1/voice/memory", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), "experiment_disabled")
}

func TestMemoryHandler_D1_VerifyThenConsumeAtLimitRetry(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	u, err := client.User.Create().SetEmail("vm-d1@example.com").SetDisplayName("D1 User").Save(ctx)
	require.NoError(t, err)

	now := time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC)
	st := entadapter.NewVoiceMemoryStore(client)
	actor := voicememory.AuditActor{PrincipalKind: "user", PrincipalID: u.ID.String(), ExecutorKind: "http", ExecutorID: "test"}
	var firstEntry voicememory.Entry
	for i := 0; i < voicememory.MaxSavedEntries; i++ {
		res, createErr := st.CreateVoiceMemoryEntry(ctx, voicememory.CreateInput{
			OwnerUserID:     u.ID.String(),
			Kind:            voicememory.KindFact,
			NormalizedKey:   "fact-" + string(rune('a'+i)),
			NormalizedValue: "val",
			DisplayText:     "Fact",
			RefKind:         voicememory.RefKindNone,
			SourceKind:      voicememory.SourceKindWebManual,
			Actor:           actor,
		}, now)
		require.NoError(t, createErr)
		if i == 0 {
			firstEntry = res.Entry
		}
	}

	verifier := &fakeProposalVerifier{outcome: ProposalValid}
	deps := &fakeMemoryHandlerDeps{
		store:      st,
		expEnabled: true,
		admit:      AdmitResult{Status: http.StatusOK, Snapshot: AuthSnapshot{UserID: u.ID.String()}},
		originOK:   true,
		verifier:   verifier,
		now:        now,
	}
	h := NewMemoryHandler(deps)

	postCreate := func(payload map[string]any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		require.NoError(t, json.NewEncoder(&buf).Encode(payload))
		req := httptest.NewRequest(http.MethodPost, "/api/v1/voice/memory", &buf)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.HandleCreate(rec, req)
		return rec
	}

	// First attempt at 20-entry limit fails with 409 memory_limit_reached and
	// MUST NOT consume the proposal_id.
	rec := postCreate(map[string]any{
		"kind": "alias", "key": "release team", "value": "Atlas", "display_text": "Atlas",
		"scope": "global", "proposal_id": "prop-at-limit",
	})
	require.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), "memory_limit_reached")
	assert.False(t, verifier.saved["prop-at-limit"], "409 memory_limit_reached must not mark proposal saved")

	// Retry with replace_entry_id + replace_revision and the SAME proposal_id succeeds (201 voice_confirmed).
	rec = postCreate(map[string]any{
		"kind": "alias", "key": "release team", "value": "Atlas", "display_text": "Atlas",
		"scope": "global", "proposal_id": "prop-at-limit",
		"replace_entry_id": firstEntry.ID, "replace_revision": firstEntry.Revision,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created MemoryMutationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	assert.Equal(t, "voice_confirmed", created.Entry.SourceKind)
	assert.True(t, verifier.saved["prop-at-limit"], "201 Created must mark proposal saved")

	// Reusing the already-saved proposal_id now fails with 409 proposal_invalidated.
	rec = postCreate(map[string]any{
		"kind": "fact", "key": "another", "value": "v", "display_text": "d",
		"scope": "global", "proposal_id": "prop-at-limit",
	})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), "proposal_invalidated")
}

func TestMemoryHandler_D2_WriteOriginAndContentType(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	u, err := client.User.Create().SetEmail("vm-d2@example.com").SetDisplayName("D2 User").Save(ctx)
	require.NoError(t, err)

	deps := &fakeMemoryHandlerDeps{
		store:      entadapter.NewVoiceMemoryStore(client),
		expEnabled: true,
		admit:      AdmitResult{Status: http.StatusOK, Snapshot: AuthSnapshot{UserID: u.ID.String()}},
		originOK:   false,
		now:        time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC),
	}
	h := NewMemoryHandler(deps)

	body := `{"kind":"fact","key":"k","value":"v","display_text":"d","scope":"global"}`

	// 1. Missing Content-Type on POST -> 415 unsupported_media_type.
	deps.originOK = true
	req := httptest.NewRequest(http.MethodPost, "/api/v1/voice/memory", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.HandleCreate(rec, req)
	assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code)

	// 2. Non-JSON Content-Type -> 415.
	req = httptest.NewRequest(http.MethodPost, "/api/v1/voice/memory", strings.NewReader(body))
	req.Header.Set("Content-Type", "text/plain")
	rec = httptest.NewRecorder()
	h.HandleCreate(rec, req)
	assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code)

	// 3. Sec-Fetch-Site present without Origin invokes CheckOrigin -> 403 when rejected.
	deps.originOK = false
	req = httptest.NewRequest(http.MethodPost, "/api/v1/voice/memory", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec = httptest.NewRecorder()
	h.HandleCreate(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "origin_not_allowed")

	// 4. Cookie-bridged request without Origin invokes CheckOrigin -> 403 when rejected.
	req = httptest.NewRequest(http.MethodPost, "/api/v1/voice/memory", strings.NewReader(body))
	req = req.WithContext(authctx.WithCookieBridged(req.Context()))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.HandleCreate(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "origin_not_allowed")
}

func TestMemoryHandler_D3_PatchRevocationAndGlobalScopeInvariant(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	u, err := client.User.Create().SetEmail("vm-d3@example.com").SetDisplayName("D3 User").Save(ctx)
	require.NoError(t, err)
	proj, err := client.Project.Create().SetName("Alpha").SetSlug("alpha-d3").Save(ctx)
	require.NoError(t, err)
	agentID := uuid.New()

	now := time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC)
	deps := &fakeMemoryHandlerDeps{
		store:      entadapter.NewVoiceMemoryStore(client),
		expEnabled: true,
		admit:      AdmitResult{Status: http.StatusOK, Snapshot: AuthSnapshot{UserID: u.ID.String()}},
		originOK:   true,
		projects:   map[string]string{proj.ID.String(): "Alpha"},
		agents:     map[string]string{agentID.String(): "Atlas"},
		now:        now,
	}
	h := NewMemoryHandler(deps)

	doPatch := func(entryID string, payload map[string]any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		require.NoError(t, json.NewEncoder(&buf).Encode(payload))
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/voice/memory/"+entryID, &buf)
		req.SetPathValue("id", entryID)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.HandleUpdate(rec, req)
		return rec
	}

	// Create a project-scoped entry and a global entry.
	var projEntry, globalEntry MemoryMutationResponse
	{
		var buf bytes.Buffer
		require.NoError(t, json.NewEncoder(&buf).Encode(map[string]any{
			"kind": "alias", "key": "release team", "value": "Atlas", "display_text": "Alpha release team",
			"scope": "project", "project_id": proj.ID.String(),
			"ref_kind": "agent", "ref_id": agentID.String(),
		}))
		req := httptest.NewRequest(http.MethodPost, "/api/v1/voice/memory", &buf)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.HandleCreate(rec, req)
		require.Equal(t, http.StatusCreated, rec.Code)
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &projEntry))
	}
	{
		var buf bytes.Buffer
		require.NoError(t, json.NewEncoder(&buf).Encode(map[string]any{
			"kind": "preference", "key": "style", "value": "concise", "display_text": "Keep concise",
			"scope": "global",
		}))
		req := httptest.NewRequest(http.MethodPost, "/api/v1/voice/memory", &buf)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.HandleCreate(rec, req)
		require.Equal(t, http.StatusCreated, rec.Code)
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &globalEntry))
	}

	// 1. PATCH on already-global entry with scope omitted cannot attach project-bound ref_kind/ref_id.
	rec := doPatch(globalEntry.Entry.ID, map[string]any{
		"expected_revision": globalEntry.Entry.Revision,
		"ref_kind":          "agent",
		"ref_id":            agentID.String(),
	})
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.Contains(t, rec.Body.String(), "invalid_memory_entry")

	// 2. Revoke project access -> PATCH without clearing scope returns 404 not_found.
	delete(deps.projects, proj.ID.String())
	rec = doPatch(projEntry.Entry.ID, map[string]any{
		"expected_revision": projEntry.Entry.Revision,
		"display_text":      "Updated display",
	})
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), "This memory is no longer available.")

	// 3. Explicit scope: "global" clears the inaccessible project_id and ref_kind/ref_id and succeeds.
	rec = doPatch(projEntry.Entry.ID, map[string]any{
		"expected_revision": projEntry.Entry.Revision,
		"scope":             "global",
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var cleared MemoryMutationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &cleared))
	assert.Equal(t, "global", cleared.Entry.Scope)
	assert.Empty(t, cleared.Entry.ProjectID)
	assert.Equal(t, "none", cleared.Entry.RefKind)
	assert.Empty(t, cleared.Entry.RefID)
}

func TestMemoryHandler_ConcurrentDoublePostAndExpectedMemoryVersion(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	u, err := client.User.Create().SetEmail("vm-conc@example.com").SetDisplayName("Concurrent User").Save(ctx)
	require.NoError(t, err)

	now := time.Date(2026, 12, 23, 3, 0, 0, 0, time.UTC)
	st := entadapter.NewVoiceMemoryStore(client)
	verifier := &fakeProposalVerifier{outcome: ProposalValid}
	deps := &fakeMemoryHandlerDeps{
		store:      st,
		expEnabled: true,
		admit:      AdmitResult{Status: http.StatusOK, Snapshot: AuthSnapshot{UserID: u.ID.String()}},
		originOK:   true,
		verifier:   verifier,
		now:        now,
	}
	h := NewMemoryHandler(deps)

	// 1. Concurrent double-POST with the same proposal_id: exactly one succeeds
	// (201 voice_confirmed) and the second gets 409 proposal_invalidated.
	start := make(chan struct{})
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var buf bytes.Buffer
			_ = json.NewEncoder(&buf).Encode(map[string]any{
				"kind": "fact", "key": "conc-" + string(rune('a'+idx)), "value": "v", "display_text": "d",
				"scope": "global", "proposal_id": "prop-double-post",
			})
			req := httptest.NewRequest(http.MethodPost, "/api/v1/voice/memory", &buf)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			<-start
			h.HandleCreate(rec, req)
			codes[idx] = rec.Code
		}(i)
	}
	close(start)
	wg.Wait()

	createdCount, conflictCount := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusCreated:
			createdCount++
		case http.StatusConflict:
			conflictCount++
		}
	}
	assert.Equal(t, 1, createdCount, "exactly one concurrent POST may commit, got codes=%v", codes)
	assert.Equal(t, 1, conflictCount, "second concurrent POST must return 409, got codes=%v", codes)

	listed, err := st.ListVoiceMemory(ctx, u.ID.String(), now)
	require.NoError(t, err)
	assert.Len(t, listed.Entries, 1)

	// 2. Concurrent memory_version bump during DB transaction: ExpectedMemoryVersion
	// mismatch inside CreateVoiceMemoryEntry rolls back with ErrProposalInvalidated (zero writes).
	staleVer := int64(0) // DB is now at memory_version == 1
	_, err = st.CreateVoiceMemoryEntry(ctx, voicememory.CreateInput{
		OwnerUserID:           u.ID.String(),
		Kind:                  voicememory.KindFact,
		NormalizedKey:         "stale-ver-fact",
		NormalizedValue:       "v",
		DisplayText:           "Stale version",
		RefKind:               voicememory.RefKindNone,
		SourceKind:            voicememory.SourceKindVoiceConfirmed,
		ExpectedMemoryVersion: &staleVer,
		Actor:                 voicememory.AuditActor{PrincipalKind: "user", PrincipalID: u.ID.String(), ExecutorKind: "http", ExecutorID: "test"},
	}, now)
	require.ErrorIs(t, err, voicememory.ErrProposalInvalidated)

	listedAfter, err := st.ListVoiceMemory(ctx, u.ID.String(), now)
	require.NoError(t, err)
	assert.Len(t, listedAfter.Entries, 1, "mismatched ExpectedMemoryVersion must write zero rows")
	assert.Equal(t, int64(1), listedAfter.State.MemoryVersion, "rolled-back tx must not bump memory_version")
}
