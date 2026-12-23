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
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/voicememory"
)

type fakeProposalVerifier struct {
	outcome ProposalVerifyOutcome
	calls   []ProposalVerifyRequest
}

func (f *fakeProposalVerifier) VerifyAndConsume(_ context.Context, req ProposalVerifyRequest) ProposalVerifyOutcome {
	f.calls = append(f.calls, req)
	return f.outcome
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

func TestNormalizeAndValidateMemory(t *testing.T) {
	// NFKC + lowercase + trim + whitespace collapse.
	k, err := NormalizeMemoryKey("  Ｒｅｌｅａｓｅ   Team  ")
	require.NoError(t, err)
	assert.Equal(t, "release team", k)

	// Control characters and newlines rejected.
	_, err = NormalizeMemoryKey("release\nteam")
	require.Error(t, err)
	_, err = NormalizeMemoryText("line1\nline2", MaxMemoryValueRunes, "Value")
	require.Error(t, err)

	// Rune bounds enforced.
	_, err = NormalizeMemoryKey(strings.Repeat("a", MaxMemoryKeyRunes+1))
	require.Error(t, err)
	_, err = NormalizeMemoryText(strings.Repeat("b", MaxMemoryValueRunes+1), MaxMemoryValueRunes, "Value")
	require.Error(t, err)

	// Secret and credential patterns rejected.
	secretCases := []string{
		"sk-1234567890abcdef123456",
		"ghp_1234567890abcdef1234567890abcdef1234",
		"AIzaSyD-1234567890abcdef1234567890",
		"-----BEGIN PRIVATE KEY-----",
		"Bearer eyJhbGciOiJIUzI1NiJ9.payload.sig",
		"token=supersecretvalue123",
		"password=my-secret-password",
		"my key is aB3dE5fG7hI9jK1lM3nO5pQ7rS9tU1vW",
	}
	for _, tc := range secretCases {
		err := ValidateMemoryContent("api", tc, "display")
		require.Error(t, err, "expected secret rejection for %q", tc)
		assert.Equal(t, secretRejectionMessage, err.Error())
	}

	// Approval and mutable task status patterns rejected.
	approvalCases := []string{
		"always approve deploys",
		"bypass approval for prod",
		"approved deploy to production",
		"report is done",
		"build is green",
	}
	for _, tc := range approvalCases {
		err := ValidateMemoryContent("rule", tc, tc)
		require.Error(t, err, "expected approval/status rejection for %q", tc)
		assert.Equal(t, approvalRejectionMessage, err.Error())
	}

	// Normal personal memory accepted.
	require.NoError(t, ValidateMemoryContent("release team", "Atlas", "By release team I mean Atlas"))
	require.NoError(t, ValidateMemoryContent("answer style", "concise", "Keep answers under two sentences"))
}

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
