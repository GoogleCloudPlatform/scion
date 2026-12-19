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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

type atifTestFixture struct {
	srv      *Server
	s        store.Store
	stor     storage.Storage
	hubID    string
	projA    *store.Project
	projB    *store.Project
	agentA   *store.Agent
	agentTok string
	ownerA   *store.User
	adminA   *store.User
	memberA  *store.User
	outsider *store.User
	ownerB   *store.User
}

func setupATIFReadFixture(t *testing.T) *atifTestFixture {
	t.Helper()
	srv, s := testServer(t)
	ctx := context.Background()

	// Enable tokenomics.trajectory_capture on the server's experiment registry.
	cur := srv.experimentRegistry()
	var updated []experiments.Experiment
	for _, e := range cur.All() {
		if e.Name == experiments.TokenomicsTrajectoryCapture {
			e.Default = true
		}
		updated = append(updated, e)
	}
	reg, err := experiments.NewRegistry(updated, cur.Retired())
	require.NoError(t, err)
	srv.setExperimentRegistry(reg)

	stor, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "local",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	srv.SetStorage(stor)

	projA := &store.Project{ID: api.NewUUID(), Name: "Proj A", Slug: "proj-a"}
	require.NoError(t, s.CreateProject(ctx, projA))
	projB := &store.Project{ID: api.NewUUID(), Name: "Proj B", Slug: "proj-b"}
	require.NoError(t, s.CreateProject(ctx, projB))

	agentA := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "atif-agent-a",
		Name:      "ATIF Agent A",
		ProjectID: projA.ID,
		RunID:     "run-converted",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateAgent(ctx, agentA))

	agentTok, cred, err := srv.agentTokenService.SignAgentToken(AgentTokenGrant{
		AgentID:   agentA.ID,
		ProjectID: projA.ID,
		Scopes:    []AgentTokenScope{ScopeAgentStatusUpdate},
	}, agentA.RunID)
	require.NoError(t, err)
	require.NoError(t, s.CreateAgentCredential(ctx, cred))

	mkUser := func(email, roleName, scopeType, scopeID string) *store.User {
		u := &store.User{ID: api.NewUUID(), Email: email, DisplayName: email, Role: store.UserRoleMember, Status: "active"}
		require.NoError(t, s.CreateUser(ctx, u))
		if roleName != "" {
			role, err := s.GetRoleDefinitionByName(ctx, roleName, scopeType)
			require.NoError(t, err)
			_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
				ID:               api.NewUUID(),
				RoleDefinitionID: role.ID,
				PrincipalType:    "user",
				PrincipalID:      u.ID,
				ScopeType:        scopeType,
				ScopeID:          scopeID,
			})
			require.NoError(t, err)
		}
		return u
	}

	return &atifTestFixture{
		srv:      srv,
		s:        s,
		stor:     stor,
		hubID:    srv.usageLedgerHubID(),
		projA:    projA,
		projB:    projB,
		agentA:   agentA,
		agentTok: agentTok,
		ownerA:   mkUser("atif-owner-a@example.com", store.ProjectRoleOwner, store.RoleScopeProject, projA.ID),
		adminA:   mkUser("atif-admin-a@example.com", store.ProjectRoleAdmin, store.RoleScopeProject, projA.ID),
		memberA:  mkUser("atif-member-a@example.com", store.ProjectRoleMember, store.RoleScopeProject, projA.ID),
		outsider: mkUser("atif-outsider@example.com", "", "", ""),
		ownerB:   mkUser("atif-owner-b@example.com", store.ProjectRoleOwner, store.RoleScopeProject, projB.ID),
	}
}

func (f *atifTestFixture) sessionTok(t *testing.T, u *store.User) string {
	t.Helper()
	tok, _, _, err := f.srv.userTokenService.GenerateTokenPair(u.ID, u.Email, u.DisplayName, u.Role, ClientTypeWeb)
	require.NoError(t, err)
	return tok
}

func (f *atifTestFixture) doGet(t *testing.T, reqPath, bearer string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, reqPath, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func (f *atifTestFixture) putJSON(t *testing.T, objectPath string, v any) {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	_, err = f.stor.Upload(context.Background(), objectPath, bytes.NewReader(data), storage.UploadOptions{
		ContentType: "application/json",
	})
	require.NoError(t, err)
}

func (f *atifTestFixture) putBytes(t *testing.T, objectPath string, data []byte) {
	t.Helper()
	_, err := f.stor.Upload(context.Background(), objectPath, bytes.NewReader(data), storage.UploadOptions{
		ContentType: "application/gzip",
	})
	require.NoError(t, err)
}

func (f *atifTestFixture) commitRawSegment(t *testing.T, runID, harness, relPath string, byteStart, byteEnd int64, committedAt time.Time) {
	t.Helper()
	ctx := context.Background()
	rawHash := strings.Repeat("a", 64)
	compHash := strings.Repeat("b", 64)
	objPath := telemetrycontract.TrajectoryRawObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, harness, relPath, 0, byteStart)
	seg, err := f.s.PrepareTrajectorySegment(ctx, &store.TrajectorySegment{
		HubID:              f.hubID,
		OriginHubID:        f.hubID,
		ProjectID:          f.projA.ID,
		AgentID:            f.agentA.ID,
		RunID:              runID,
		Harness:            harness,
		NativeRelativePath: relPath,
		ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
		Generation:         0,
		ByteStart:          byteStart,
		ByteEnd:            byteEnd,
		RawSHA256:          rawHash,
		CompressedSize:     64,
		CompressedSHA256:   compHash,
		ObjectPath:         objPath,
		CreatedAt:          committedAt,
		PrepareExpiresAt:   committedAt.Add(15 * time.Minute),
	})
	require.NoError(t, err)
	_, err = f.s.CommitTrajectorySegment(ctx, seg.ID, telemetrycontract.TrajectoryRawManifestPath(objPath), committedAt, store.TrajectorySegmentCommitExpectation{
		ByteEnd:          byteEnd,
		RawSHA256:        rawHash,
		CompressedSize:   64,
		CompressedSHA256: compHash,
	})
	require.NoError(t, err)
}

func (f *atifTestFixture) listATIFAudits(t *testing.T, targetID string) []*store.MutationAuditRecord {
	t.Helper()
	rows, _, err := f.s.ListMutationAudits(context.Background(), store.MutationAuditFilter{
		MutationType: mutationTypeTrajectoryATIFRead,
		TargetType:   trajectoryATIFReadAuditTargetType,
		TargetID:     targetID,
		Limit:        50,
	})
	require.NoError(t, err)
	return rows
}

func TestTrajectoryATIF_AuthzAndUATMatrix(t *testing.T) {
	f := setupATIFReadFixture(t)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	runID := "run-authz"
	f.commitRawSegment(t, runID, "claude", ".claude/projects/-w/a.jsonl", 0, 200, now)

	atifPath := l1.ATIFObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, l1.SessionKey(".claude/projects/-w/a.jsonl"), "claude-1", 1, "json", "gzip")
	f.putBytes(t, atifPath, []byte("atif-gzip-payload"))
	f.putJSON(t, l1.CompletionMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, "claude-1", 1), l1.SessionIndex{
		SchemaVersion:     l1.SessionIndexSchemaVersion,
		RunID:             runID,
		ParserVersion:     "claude-1",
		InventorySeq:      1,
		ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV18,
		FileFormat:        telemetrycontract.ATIFFileFormatJSON,
		Sessions: []l1.SessionIndexEntry{{
			SessionID:          "sess-1",
			NativeRelativePath: ".claude/projects/-w/a.jsonl",
			ATIFObject:         &atifPath,
			StepCount:          3,
			NormalizeStatus:    telemetrycontract.NormalizeStatusOK,
		}},
	})

	runsPath := telemetrycontract.TrajectoryRunsListAgentPath(f.agentA.ID)
	sessPath := telemetrycontract.TrajectoryRunSessionsListAgentPath(f.agentA.ID, runID)
	dlPath := telemetrycontract.TrajectorySessionATIFDownloadAgentPath(f.agentA.ID, runID, "sess-1")

	// Unauthenticated -> 401.
	for _, p := range []string{runsPath, sessPath, dlPath} {
		assert.Equal(t, http.StatusUnauthorized, f.doGet(t, p, "").Code, p)
	}

	// Agent token -> 403 on all read endpoints.
	for _, p := range []string{runsPath, sessPath, dlPath} {
		assert.Equal(t, http.StatusForbidden, f.doGet(t, p, f.agentTok).Code, p)
	}

	// Project member, outsider, cross-project owner -> 403.
	for _, u := range []*store.User{f.memberA, f.outsider, f.ownerB} {
		tok := f.sessionTok(t, u)
		for _, p := range []string{runsPath, sessPath, dlPath} {
			assert.Equal(t, http.StatusForbidden, f.doGet(t, p, tok).Code, "user=%s path=%s", u.Email, p)
		}
	}
	assert.Empty(t, f.listATIFAudits(t, runID+"/sess-1"))

	// Project owner & admin -> 200; download writes audit rows.
	for _, u := range []*store.User{f.ownerA, f.adminA} {
		tok := f.sessionTok(t, u)
		assert.Equal(t, http.StatusOK, f.doGet(t, runsPath, tok).Code)
		assert.Equal(t, http.StatusOK, f.doGet(t, sessPath, tok).Code)
		dlRec := f.doGet(t, dlPath, tok)
		require.Equal(t, http.StatusOK, dlRec.Code)
		assert.Equal(t, "no-store", dlRec.Header().Get("Cache-Control"))
	}
	assert.Len(t, f.listATIFAudits(t, runID+"/sess-1"), 2)

	// UAT without project_trajectory:read -> 403.
	uatNoScope, _, err := f.srv.uatService.CreateTokenWithParams(rs4MintContext(f.adminA.ID), CreateTokenParams{
		UserID:   f.adminA.ID,
		Name:     "atif-uat-no-scope",
		Boundary: projectBoundary(f.projA.ID),
		Scopes:   []string{"agent:read", "project:read"},
	})
	require.NoError(t, err)
	for _, p := range []string{runsPath, sessPath, dlPath} {
		assert.Equal(t, http.StatusForbidden, f.doGet(t, p, uatNoScope).Code)
	}

	// UAT with project_trajectory:read on projA -> 200 and read-audited.
	uatOK, _, err := f.srv.uatService.CreateTokenWithParams(rs4MintContext(f.adminA.ID), CreateTokenParams{
		UserID:   f.adminA.ID,
		Name:     "atif-uat-ok",
		Boundary: projectBoundary(f.projA.ID),
		Scopes:   []string{"project_trajectory:read"},
	})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, f.doGet(t, runsPath, uatOK).Code)
	assert.Equal(t, http.StatusOK, f.doGet(t, sessPath, uatOK).Code)
	assert.Equal(t, http.StatusOK, f.doGet(t, dlPath, uatOK).Code)
	assert.Len(t, f.listATIFAudits(t, runID+"/sess-1"), 3)

	// UAT for adminA (who DOES have project.trajectory.read on projA) bounded
	// to projB -> 403 on projA's agent (isolates project boundary enforcement).
	roleAdmin, err := f.s.GetRoleDefinitionByName(context.Background(), store.ProjectRoleAdmin, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = f.s.CreateRoleBinding(context.Background(), &store.RoleBinding{
		ID:               api.NewUUID(),
		RoleDefinitionID: roleAdmin.ID,
		PrincipalType:    "user",
		PrincipalID:      f.adminA.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.projB.ID,
	})
	require.NoError(t, err)
	uatWrongProj, _, err := f.srv.uatService.CreateTokenWithParams(rs4MintContext(f.adminA.ID), CreateTokenParams{
		UserID:   f.adminA.ID,
		Name:     "atif-uat-wrong-proj",
		Boundary: projectBoundary(f.projB.ID),
		Scopes:   []string{"project_trajectory:read"},
	})
	require.NoError(t, err)
	for _, p := range []string{runsPath, sessPath, dlPath} {
		assert.Equal(t, http.StatusForbidden, f.doGet(t, p, uatWrongProj).Code)
	}
	assert.Len(t, f.listATIFAudits(t, runID+"/sess-1"), 3)
}

func TestTrajectoryATIF_ExperimentOffReturns404(t *testing.T) {
	f := setupATIFReadFixture(t)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	runID := "run-exp"
	f.commitRawSegment(t, runID, "claude", ".claude/projects/-w/a.jsonl", 0, 100, now)
	atifPath := l1.ATIFObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, l1.SessionKey(".claude/projects/-w/a.jsonl"), "claude-1", 1, "json", "gzip")
	f.putBytes(t, atifPath, []byte("payload"))
	f.putJSON(t, l1.CompletionMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, "claude-1", 1), l1.SessionIndex{
		SchemaVersion: l1.SessionIndexSchemaVersion,
		RunID:         runID,
		ParserVersion: "claude-1",
		InventorySeq:  1,
		Sessions: []l1.SessionIndexEntry{{
			SessionID: "sess-1", NativeRelativePath: ".claude/projects/-w/a.jsonl", ATIFObject: &atifPath, StepCount: 1,
		}},
	})

	tok := f.sessionTok(t, f.ownerA)
	dlRec := f.doGet(t, telemetrycontract.TrajectorySessionATIFDownloadAgentPath(f.agentA.ID, runID, "sess-1"), tok)
	require.Equal(t, http.StatusOK, dlRec.Code)
	var dlResp telemetrycontract.TrajectorySessionATIFDownloadResponse
	require.NoError(t, json.Unmarshal(dlRec.Body.Bytes(), &dlResp))

	// Flip experiment off.
	cur := f.srv.experimentRegistry()
	var disabled []experiments.Experiment
	for _, e := range cur.All() {
		if e.Name == experiments.TokenomicsTrajectoryCapture {
			e.Default = false
		}
		disabled = append(disabled, e)
	}
	reg, err := experiments.NewRegistry(disabled, cur.Retired())
	require.NoError(t, err)
	f.srv.setExperimentRegistry(reg)

	assert.Equal(t, http.StatusNotFound, f.doGet(t, telemetrycontract.TrajectoryRunsListAgentPath(f.agentA.ID), tok).Code)
	assert.Equal(t, http.StatusNotFound, f.doGet(t, telemetrycontract.TrajectoryRunSessionsListAgentPath(f.agentA.ID, runID), tok).Code)
	assert.Equal(t, http.StatusNotFound, f.doGet(t, telemetrycontract.TrajectorySessionATIFDownloadAgentPath(f.agentA.ID, runID, "sess-1"), tok).Code)

	u, err := url.Parse(dlResp.URL)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotFound, f.doGet(t, u.RequestURI(), "").Code)
}

func TestTrajectoryATIF_ReleaseSelectionStatusesAndPagination(t *testing.T) {
	f := setupATIFReadFixture(t)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	tok := f.sessionTok(t, f.ownerA)

	// 1. Converted run with multiple parser versions (claude-2, claude-10),
	// multiple seqs, attempt markers, and a zero-step session.
	runConv := "run-converted"
	f.commitRawSegment(t, runConv, "claude", ".claude/projects/-w/a.jsonl", 0, 300, now.Add(4*time.Minute))
	atifPath := l1.ATIFObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runConv, l1.SessionKey(".claude/projects/-w/a.jsonl"), "claude-10", 2, "json", "gzip")
	f.putBytes(t, atifPath, []byte("latest-bytes"))

	// Older release: claude-2 s5 (must lose to claude-10 s2).
	f.putJSON(t, l1.CompletionMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runConv, "claude-2", 5), l1.SessionIndex{
		SchemaVersion: 1, RunID: runConv, ParserVersion: "claude-2", InventorySeq: 5,
	})
	// Older seq on claude-10: s1 (must lose to s2).
	f.putJSON(t, l1.CompletionMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runConv, "claude-10", 1), l1.SessionIndex{
		SchemaVersion: 1, RunID: runConv, ParserVersion: "claude-10", InventorySeq: 1,
	})
	// Attempt marker at higher seq must be ignored.
	f.putJSON(t, l1.AttemptMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runConv, "claude-10", 3, 1), l1.AttemptMarker{
		SchemaVersion: 1, RunID: runConv, ParserVersion: "claude-10", InventorySeq: 3, Attempt: 1,
	})
	// Winning release: claude-10 s2 with 3 sessions (one zero-step).
	parent := "sess-1"
	f.putJSON(t, l1.CompletionMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runConv, "claude-10", 2), l1.SessionIndex{
		SchemaVersion:     1,
		RunID:             runConv,
		ParserVersion:     "claude-10",
		InventorySeq:      2,
		ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV18,
		FileFormat:        telemetrycontract.ATIFFileFormatJSON,
		ConvertedAt:       now.Add(5 * time.Minute).Format(time.RFC3339),
		Sessions: []l1.SessionIndexEntry{
			{SessionID: "sess-1", NativeRelativePath: ".claude/projects/-w/a.jsonl", ATIFObject: &atifPath, StepCount: 10, NormalizeStatus: "ok"},
			{SessionID: "sess-2", NativeRelativePath: ".claude/projects/-w/b.jsonl", IsSubagent: true, ParentSessionID: &parent, ATIFObject: nil, StepCount: 0, NormalizeStatus: "ok"},
			{SessionID: "sess-3", NativeRelativePath: ".claude/projects/-w/c.jsonl", ATIFObject: &atifPath, StepCount: 4, NormalizeStatus: "ok", ParseErrorCount: 1, FirstError: "bad line"},
		},
	})

	// 2. Failed run (only failed.p* marker).
	runFailed := "run-failed"
	f.commitRawSegment(t, runFailed, "claude", ".claude/projects/-w/f.jsonl", 0, 100, now.Add(3*time.Minute))
	f.putJSON(t, l1.FailedMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runFailed, "claude-1", 1), l1.FailedMarker{
		SchemaVersion: 1, RunID: runFailed, ParserVersion: "claude-1", InventorySeq: 1, Status: "parse_failed", Reason: "corrupt gzip",
	})

	// 3. Pending run (raw exists, harness has converter, no marker).
	runPending := "run-pending"
	f.commitRawSegment(t, runPending, "claude", ".claude/projects/-w/p.jsonl", 0, 100, now.Add(2*time.Minute))

	// 4. No-converter run (raw exists, harness has no registered converter).
	runNoConv := "run-noconv"
	f.commitRawSegment(t, runNoConv, "copilot", ".copilot/session.jsonl", 0, 100, now.Add(1*time.Minute))

	// Verify runs list statuses & pagination.
	runsRec := f.doGet(t, telemetrycontract.TrajectoryRunsListAgentPath(f.agentA.ID)+"?limit=2", tok)
	require.Equal(t, http.StatusOK, runsRec.Code)
	var runsPage1 telemetrycontract.TrajectoryRunsListResponse
	require.NoError(t, json.Unmarshal(runsRec.Body.Bytes(), &runsPage1))
	require.Len(t, runsPage1.Runs, 2)
	require.NotEmpty(t, runsPage1.NextCursor)

	runsRec2 := f.doGet(t, telemetrycontract.TrajectoryRunsListAgentPath(f.agentA.ID)+"?limit=2&cursor="+url.QueryEscape(runsPage1.NextCursor), tok)
	require.Equal(t, http.StatusOK, runsRec2.Code)
	var runsPage2 telemetrycontract.TrajectoryRunsListResponse
	require.NoError(t, json.Unmarshal(runsRec2.Body.Bytes(), &runsPage2))
	require.Len(t, runsPage2.Runs, 2)
	assert.Empty(t, runsPage2.NextCursor)

	byRun := map[string]telemetrycontract.TrajectoryRunSummary{}
	for _, r := range append(runsPage1.Runs, runsPage2.Runs...) {
		byRun[r.RunID] = r
	}
	assert.Equal(t, telemetrycontract.TrajectoryConversionStatusConverted, byRun[runConv].ConversionStatus)
	assert.Equal(t, "claude-10", byRun[runConv].ParserVersion)
	assert.Equal(t, 2, byRun[runConv].InventorySeq)
	assert.Equal(t, telemetrycontract.TrajectoryConversionStatusParseFailed, byRun[runFailed].ConversionStatus)
	assert.Equal(t, telemetrycontract.TrajectoryConversionStatusPending, byRun[runPending].ConversionStatus)
	assert.Equal(t, telemetrycontract.TrajectoryConversionStatusNoConverter, byRun[runNoConv].ConversionStatus)

	// Verify sessions list pagination + winning release fields.
	sRec1 := f.doGet(t, telemetrycontract.TrajectoryRunSessionsListAgentPath(f.agentA.ID, runConv)+"?limit=2", tok)
	require.Equal(t, http.StatusOK, sRec1.Code)
	var sPage1 telemetrycontract.TrajectoryRunSessionsResponse
	require.NoError(t, json.Unmarshal(sRec1.Body.Bytes(), &sPage1))
	assert.Equal(t, telemetrycontract.TrajectoryConversionStatusConverted, sPage1.ConversionStatus)
	assert.Equal(t, "claude-10", sPage1.ParserVersion)
	assert.Equal(t, 2, sPage1.InventorySeq)
	require.Len(t, sPage1.Sessions, 2)
	assert.True(t, sPage1.Sessions[0].HasATIF)
	assert.False(t, sPage1.Sessions[1].HasATIF)
	require.NotEmpty(t, sPage1.NextCursor)

	sRec2 := f.doGet(t, telemetrycontract.TrajectoryRunSessionsListAgentPath(f.agentA.ID, runConv)+"?limit=2&cursor="+url.QueryEscape(sPage1.NextCursor), tok)
	require.Equal(t, http.StatusOK, sRec2.Code)
	var sPage2 telemetrycontract.TrajectoryRunSessionsResponse
	require.NoError(t, json.Unmarshal(sRec2.Body.Bytes(), &sPage2))
	require.Len(t, sPage2.Sessions, 1)
	assert.Equal(t, "sess-3", sPage2.Sessions[0].SessionID)
	assert.Equal(t, 1, sPage2.Sessions[0].ParseErrorCount)
	assert.Equal(t, "bad line", sPage2.Sessions[0].FirstError)

	// Zero-step session download -> 404.
	assert.Equal(t, http.StatusNotFound, f.doGet(t, telemetrycontract.TrajectorySessionATIFDownloadAgentPath(f.agentA.ID, runConv, "sess-2"), tok).Code)

	// Failed run sessions endpoint returns parse_failed + failure_reason.
	fRec := f.doGet(t, telemetrycontract.TrajectoryRunSessionsListAgentPath(f.agentA.ID, runFailed), tok)
	require.Equal(t, http.StatusOK, fRec.Code)
	var fResp telemetrycontract.TrajectoryRunSessionsResponse
	require.NoError(t, json.Unmarshal(fRec.Body.Bytes(), &fResp))
	assert.Equal(t, telemetrycontract.TrajectoryConversionStatusParseFailed, fResp.ConversionStatus)
	assert.Equal(t, "corrupt gzip", fResp.FailureReason)

	// Pending & no_converter & unknown run.
	pRec := f.doGet(t, telemetrycontract.TrajectoryRunSessionsListAgentPath(f.agentA.ID, runPending), tok)
	require.Equal(t, http.StatusOK, pRec.Code)
	var pResp telemetrycontract.TrajectoryRunSessionsResponse
	require.NoError(t, json.Unmarshal(pRec.Body.Bytes(), &pResp))
	assert.Equal(t, telemetrycontract.TrajectoryConversionStatusPending, pResp.ConversionStatus)

	nRec := f.doGet(t, telemetrycontract.TrajectoryRunSessionsListAgentPath(f.agentA.ID, runNoConv), tok)
	require.Equal(t, http.StatusOK, nRec.Code)
	var nResp telemetrycontract.TrajectoryRunSessionsResponse
	require.NoError(t, json.Unmarshal(nRec.Body.Bytes(), &nResp))
	assert.Equal(t, telemetrycontract.TrajectoryConversionStatusNoConverter, nResp.ConversionStatus)

	assert.Equal(t, http.StatusNotFound, f.doGet(t, telemetrycontract.TrajectoryRunSessionsListAgentPath(f.agentA.ID, "run-nonexistent"), tok).Code)
}

func TestTrajectoryATIF_ListingTruncationAndIndexSizeCap(t *testing.T) {
	f := setupATIFReadFixture(t)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	tok := f.sessionTok(t, f.ownerA)

	runID := "run-trunc"
	f.commitRawSegment(t, runID, "claude", ".claude/projects/-w/a.jsonl", 0, 100, now)
	for seq := 1; seq <= 3; seq++ {
		f.putJSON(t, l1.CompletionMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, "claude-1", seq), l1.SessionIndex{
			SchemaVersion: 1, RunID: runID, ParserVersion: "claude-1", InventorySeq: seq,
		})
	}

	// Force marker-prefix listing truncation at 2 markers: never mislabel as stale release!
	origMaxObj := atifListMaxObjects
	atifListMaxObjects = 2
	t.Cleanup(func() { atifListMaxObjects = origMaxObj })

	runsRec := f.doGet(t, telemetrycontract.TrajectoryRunsListAgentPath(f.agentA.ID), tok)
	require.Equal(t, http.StatusOK, runsRec.Code)
	var runsResp telemetrycontract.TrajectoryRunsListResponse
	require.NoError(t, json.Unmarshal(runsRec.Body.Bytes(), &runsResp))
	assert.True(t, runsResp.Truncated)
	require.Len(t, runsResp.Runs, 1)
	assert.Equal(t, telemetrycontract.TrajectoryConversionStatusUnknown, runsResp.Runs[0].ConversionStatus)

	sessRec := f.doGet(t, telemetrycontract.TrajectoryRunSessionsListAgentPath(f.agentA.ID, runID), tok)
	require.Equal(t, http.StatusOK, sessRec.Code)
	var sessResp telemetrycontract.TrajectoryRunSessionsResponse
	require.NoError(t, json.Unmarshal(sessRec.Body.Bytes(), &sessResp))
	assert.Equal(t, telemetrycontract.TrajectoryConversionStatusUnknown, sessResp.ConversionStatus)

	// Restore object cap and test index size cap overflow -> 502 error.
	atifListMaxObjects = origMaxObj
	origMaxIdx := atifMaxSessionIndexBytes
	atifMaxSessionIndexBytes = 10
	t.Cleanup(func() { atifMaxSessionIndexBytes = origMaxIdx })

	overRec := f.doGet(t, telemetrycontract.TrajectoryRunSessionsListAgentPath(f.agentA.ID, runID), tok)
	assert.Equal(t, http.StatusBadGateway, overRec.Code)
}

func TestTrajectoryATIF_TruncationBoundaryNeverMislabelsRun(t *testing.T) {
	// Case A: failed.p1.s1 + failed.p1.s2 in one run, cut between them at 1 marker.
	// Must report "unknown" (never stale failed marker) and truncated=true.
	t.Run("failed_markers_cut_between", func(t *testing.T) {
		f := setupATIFReadFixture(t)
		now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		tok := f.sessionTok(t, f.ownerA)

		runID := "run-boundary-a"
		f.commitRawSegment(t, runID, "claude", ".claude/projects/-w/a.jsonl", 0, 100, now)
		f.putJSON(t, l1.FailedMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, "claude-1", 1), l1.FailedMarker{
			SchemaVersion: 1, RunID: runID, ParserVersion: "claude-1", InventorySeq: 1, Status: "parse_failed", Reason: "old failure",
		})
		f.putJSON(t, l1.FailedMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, "claude-1", 2), l1.FailedMarker{
			SchemaVersion: 1, RunID: runID, ParserVersion: "claude-1", InventorySeq: 2, Status: "parse_failed", Reason: "newer failure",
		})

		origMaxObj := atifListMaxObjects
		atifListMaxObjects = 1
		t.Cleanup(func() { atifListMaxObjects = origMaxObj })

		rec := f.doGet(t, telemetrycontract.TrajectoryRunsListAgentPath(f.agentA.ID), tok)
		require.Equal(t, http.StatusOK, rec.Code)
		var resp telemetrycontract.TrajectoryRunsListResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.True(t, resp.Truncated)
		require.Len(t, resp.Runs, 1)
		assert.Equal(t, telemetrycontract.TrajectoryConversionStatusUnknown, resp.Runs[0].ConversionStatus)
		assert.Empty(t, resp.Runs[0].ParserVersion)
		assert.Zero(t, resp.Runs[0].InventorySeq)
	})

	// Case B: two sessions markers (s1 and s2) in one run, cut between them at 1 marker.
	// Must report "unknown" (never stale s1) and truncated=true.
	t.Run("two_sessions_markers_cut_between", func(t *testing.T) {
		f := setupATIFReadFixture(t)
		now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		tok := f.sessionTok(t, f.ownerA)

		runID := "run-boundary-b"
		f.commitRawSegment(t, runID, "claude", ".claude/projects/-w/b.jsonl", 0, 100, now)
		f.putJSON(t, l1.CompletionMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, "claude-1", 1), l1.SessionIndex{
			SchemaVersion: 1, RunID: runID, ParserVersion: "claude-1", InventorySeq: 1,
		})
		f.putJSON(t, l1.CompletionMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, "claude-1", 2), l1.SessionIndex{
			SchemaVersion: 1, RunID: runID, ParserVersion: "claude-1", InventorySeq: 2,
		})

		origMaxObj := atifListMaxObjects
		atifListMaxObjects = 1
		t.Cleanup(func() { atifListMaxObjects = origMaxObj })

		rec := f.doGet(t, telemetrycontract.TrajectoryRunsListAgentPath(f.agentA.ID), tok)
		require.Equal(t, http.StatusOK, rec.Code)
		var resp telemetrycontract.TrajectoryRunsListResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.True(t, resp.Truncated)
		require.Len(t, resp.Runs, 1)
		assert.Equal(t, telemetrycontract.TrajectoryConversionStatusUnknown, resp.Runs[0].ConversionStatus)
		assert.Empty(t, resp.Runs[0].ParserVersion)
		assert.Zero(t, resp.Runs[0].InventorySeq)
	})
}

// syntheticManyATIFStorage wraps a real storage.Storage and injects N synthetic
// *.atif.json.gz objects under runPrefix whenever List is called with a prefix
// that would match them (i.e. NOT "sessions.p" or "failed.p"), proving that
// marker-prefix listings never enumerate ATIF payload objects even when >10,000
// ATIF objects exist in one run.
type syntheticManyATIFStorage struct {
	storage.Storage
	runPrefix string
	count     int
}

func (s *syntheticManyATIFStorage) List(ctx context.Context, opts storage.ListOptions) (*storage.ListResult, error) {
	if strings.HasPrefix(s.runPrefix, opts.Prefix) || (strings.HasPrefix(opts.Prefix, s.runPrefix) && !strings.HasPrefix(strings.TrimPrefix(opts.Prefix, s.runPrefix), "sessions.p") && !strings.HasPrefix(strings.TrimPrefix(opts.Prefix, s.runPrefix), "failed.p")) {
		objs := make([]storage.Object, 0, s.count)
		for i := 0; i < s.count; i++ {
			objs = append(objs, storage.Object{
				Name: fmt.Sprintf("%s%016x.pclaude-1.s1.atif.json.gz", s.runPrefix, i),
			})
		}
		return &storage.ListResult{Objects: objs, NextOffset: "more"}, nil
	}
	return s.Storage.List(ctx, opts)
}

func TestTrajectoryATIF_Over10kATIFObjectsAndOver1000Runs(t *testing.T) {
	// 1. A run with >10,000 ATIF payload objects alongside one sessions.p1.s3
	// marker must still resolve as converted, list sessions, and issue downloads.
	t.Run("over_10k_atif_objects_in_one_run", func(t *testing.T) {
		f := setupATIFReadFixture(t)
		now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		tok := f.sessionTok(t, f.ownerA)

		runID := "run-10k-atif"
		f.commitRawSegment(t, runID, "claude", ".claude/projects/-w/a.jsonl", 0, 100, now)
		atifPath := l1.ATIFObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, l1.SessionKey(".claude/projects/-w/a.jsonl"), "claude-1", 3, "json", "gzip")
		f.putBytes(t, atifPath, []byte("atif-bytes"))
		f.putJSON(t, l1.CompletionMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, "claude-1", 3), l1.SessionIndex{
			SchemaVersion:     1,
			RunID:             runID,
			ParserVersion:     "claude-1",
			InventorySeq:      3,
			ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV18,
			FileFormat:        telemetrycontract.ATIFFileFormatJSON,
			Sessions: []l1.SessionIndexEntry{{
				SessionID:          "sess-10k",
				NativeRelativePath: ".claude/projects/-w/a.jsonl",
				ATIFObject:         &atifPath,
				StepCount:          5,
				NormalizeStatus:    "ok",
			}},
		})

		f.srv.SetStorage(&syntheticManyATIFStorage{
			Storage:   f.stor,
			runPrefix: l1.ATIFRunPrefix(f.hubID, f.projA.ID, f.agentA.ID, runID),
			count:     10005,
		})

		runsRec := f.doGet(t, telemetrycontract.TrajectoryRunsListAgentPath(f.agentA.ID), tok)
		require.Equal(t, http.StatusOK, runsRec.Code)
		var runsResp telemetrycontract.TrajectoryRunsListResponse
		require.NoError(t, json.Unmarshal(runsRec.Body.Bytes(), &runsResp))
		assert.False(t, runsResp.Truncated)
		require.Len(t, runsResp.Runs, 1)
		assert.Equal(t, telemetrycontract.TrajectoryConversionStatusConverted, runsResp.Runs[0].ConversionStatus)
		assert.Equal(t, 3, runsResp.Runs[0].InventorySeq)

		sessRec := f.doGet(t, telemetrycontract.TrajectoryRunSessionsListAgentPath(f.agentA.ID, runID), tok)
		require.Equal(t, http.StatusOK, sessRec.Code)
		var sessResp telemetrycontract.TrajectoryRunSessionsResponse
		require.NoError(t, json.Unmarshal(sessRec.Body.Bytes(), &sessResp))
		assert.Equal(t, telemetrycontract.TrajectoryConversionStatusConverted, sessResp.ConversionStatus)
		require.Len(t, sessResp.Sessions, 1)

		dlRec := f.doGet(t, telemetrycontract.TrajectorySessionATIFDownloadAgentPath(f.agentA.ID, runID, "sess-10k"), tok)
		require.Equal(t, http.StatusOK, dlRec.Code)
	})

	// 2. More than 1,000 committed runs in DB: every run must be reachable by
	// paging with next_cursor (keyset pagination past 1000).
	t.Run("over_1000_runs_keyset_pagination", func(t *testing.T) {
		f := setupATIFReadFixture(t)
		now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		tok := f.sessionTok(t, f.ownerA)

		const totalRuns = 1005
		for i := 0; i < totalRuns; i++ {
			runID := fmt.Sprintf("run-%04d", i)
			f.commitRawSegment(t, runID, "claude", ".claude/projects/-w/a.jsonl", 0, 10, now)
		}

		seen := make(map[string]bool, totalRuns)
		cursor := ""
		pages := 0
		for {
			pages++
			require.LessOrEqual(t, pages, 15, "keyset pagination must terminate")
			reqPath := telemetrycontract.TrajectoryRunsListAgentPath(f.agentA.ID) + "?limit=200"
			if cursor != "" {
				reqPath += "&cursor=" + url.QueryEscape(cursor)
			}
			rec := f.doGet(t, reqPath, tok)
			require.Equal(t, http.StatusOK, rec.Code)
			var resp telemetrycontract.TrajectoryRunsListResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.False(t, resp.Truncated)
			assert.LessOrEqual(t, len(resp.Runs), maxTrajectoryRunsLimit, "limit=200 must be clamped to maxTrajectoryRunsLimit")
			for _, r := range resp.Runs {
				assert.False(t, seen[r.RunID], "duplicate run %s across pages", r.RunID)
				seen[r.RunID] = true
			}
			if resp.NextCursor == "" {
				break
			}
			cursor = resp.NextCursor
		}
		assert.Equal(t, 11, pages, "1005 runs clamped at 100/page must take 11 pages")
		assert.Len(t, seen, totalRuns)
		assert.True(t, seen["run-0000"])
		assert.True(t, seen["run-1004"])
	})
}

type concurrencyTrackingStorage struct {
	storage.Storage
	inFlight atomic.Int64
	peak     atomic.Int64
}

func (s *concurrencyTrackingStorage) List(ctx context.Context, opts storage.ListOptions) (*storage.ListResult, error) {
	cur := s.inFlight.Add(1)
	defer s.inFlight.Add(-1)
	for {
		prev := s.peak.Load()
		if cur <= prev || s.peak.CompareAndSwap(prev, cur) {
			break
		}
	}
	// Small yield so parallel workers overlap and finish out of index order.
	time.Sleep(time.Millisecond)
	return s.Storage.List(ctx, opts)
}

func TestTrajectoryATIF_RunsListLimitClampAndParallelOrdering(t *testing.T) {
	f := setupATIFReadFixture(t)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	tok := f.sessionTok(t, f.ownerA)

	const totalRuns = 110
	wantStatus := make(map[string]string, totalRuns)
	for i := 0; i < totalRuns; i++ {
		runID := fmt.Sprintf("run-%03d", i)
		switch i % 4 {
		case 0:
			f.commitRawSegment(t, runID, "claude", ".claude/projects/-w/a.jsonl", 0, 10, now)
			f.putJSON(t, l1.CompletionMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, "claude-1", i+1), l1.SessionIndex{
				SchemaVersion: 1, RunID: runID, ParserVersion: "claude-1", InventorySeq: i + 1,
			})
			wantStatus[runID] = telemetrycontract.TrajectoryConversionStatusConverted
		case 1:
			f.commitRawSegment(t, runID, "claude", ".claude/projects/-w/a.jsonl", 0, 10, now)
			f.putJSON(t, l1.FailedMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, "claude-1", 1), l1.FailedMarker{
				SchemaVersion: 1, RunID: runID, ParserVersion: "claude-1", InventorySeq: 1, Status: "parse_failed", Reason: "bad",
			})
			wantStatus[runID] = telemetrycontract.TrajectoryConversionStatusParseFailed
		case 2:
			f.commitRawSegment(t, runID, "claude", ".claude/projects/-w/a.jsonl", 0, 10, now)
			wantStatus[runID] = telemetrycontract.TrajectoryConversionStatusPending
		case 3:
			f.commitRawSegment(t, runID, "copilot", ".copilot/session.jsonl", 0, 10, now)
			wantStatus[runID] = telemetrycontract.TrajectoryConversionStatusNoConverter
		}
	}

	tracker := &concurrencyTrackingStorage{Storage: f.stor}
	f.srv.SetStorage(tracker)

	// Invalid limits still return 400.
	assert.Equal(t, http.StatusBadRequest, f.doGet(t, telemetrycontract.TrajectoryRunsListAgentPath(f.agentA.ID)+"?limit=0", tok).Code)
	assert.Equal(t, http.StatusBadRequest, f.doGet(t, telemetrycontract.TrajectoryRunsListAgentPath(f.agentA.ID)+"?limit=-5", tok).Code)

	// limit=200 clamps to 100 (does not return 400) and preserves run_id ASC order.
	rec1 := f.doGet(t, telemetrycontract.TrajectoryRunsListAgentPath(f.agentA.ID)+"?limit=200", tok)
	require.Equal(t, http.StatusOK, rec1.Code)
	var page1 telemetrycontract.TrajectoryRunsListResponse
	require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &page1))
	require.Len(t, page1.Runs, maxTrajectoryRunsLimit)
	require.NotEmpty(t, page1.NextCursor)

	// Bound concurrency was observed and never exceeded maxTrajectoryRunsMarkerConcurrency.
	assert.Greater(t, tracker.peak.Load(), int64(1), "expected concurrent per-run marker listings")
	assert.LessOrEqual(t, tracker.peak.Load(), int64(maxTrajectoryRunsMarkerConcurrency), "concurrency must be bounded to 8")

	for i, r := range page1.Runs {
		wantID := fmt.Sprintf("run-%03d", i)
		assert.Equal(t, wantID, r.RunID)
		assert.Equal(t, wantStatus[wantID], r.ConversionStatus)
		if i%4 == 0 {
			assert.Equal(t, i+1, r.InventorySeq)
		}
	}

	// Page 2 returns the remaining 10 runs in order.
	rec2 := f.doGet(t, telemetrycontract.TrajectoryRunsListAgentPath(f.agentA.ID)+"?limit=200&cursor="+url.QueryEscape(page1.NextCursor), tok)
	require.Equal(t, http.StatusOK, rec2.Code)
	var page2 telemetrycontract.TrajectoryRunsListResponse
	require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &page2))
	require.Len(t, page2.Runs, totalRuns-maxTrajectoryRunsLimit)
	assert.Empty(t, page2.NextCursor)
	for i, r := range page2.Runs {
		idx := maxTrajectoryRunsLimit + i
		wantID := fmt.Sprintf("run-%03d", idx)
		assert.Equal(t, wantID, r.RunID)
		assert.Equal(t, wantStatus[wantID], r.ConversionStatus)
	}
}

func TestTrajectoryATIF_SessionPaginationPinnedAcrossReleaseChange(t *testing.T) {
	f := setupATIFReadFixture(t)
	tok := f.sessionTok(t, f.ownerA)
	runID := "run-pinned"

	atif1 := l1.ATIFObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, l1.SessionKey(".claude/projects/-w/1.jsonl"), "claude-1", 1, "json", "gzip")
	f.putJSON(t, l1.CompletionMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, "claude-1", 1), l1.SessionIndex{
		SchemaVersion:     1,
		RunID:             runID,
		ParserVersion:     "claude-1",
		InventorySeq:      1,
		ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV18,
		FileFormat:        telemetrycontract.ATIFFileFormatJSON,
		Sessions: []l1.SessionIndexEntry{
			{SessionID: "sess-a", NativeRelativePath: ".claude/projects/-w/1.jsonl", ATIFObject: &atif1, StepCount: 1, NormalizeStatus: "ok"},
			{SessionID: "sess-b", NativeRelativePath: ".claude/projects/-w/2.jsonl", ATIFObject: &atif1, StepCount: 2, NormalizeStatus: "ok"},
		},
	})

	// Page 1 reads from s1.
	basePath := telemetrycontract.TrajectoryRunSessionsListAgentPath(f.agentA.ID, runID)
	rec1 := f.doGet(t, basePath+"?limit=1", tok)
	require.Equal(t, http.StatusOK, rec1.Code)
	var page1 telemetrycontract.TrajectoryRunSessionsResponse
	require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &page1))
	assert.Equal(t, "claude-1", page1.ParserVersion)
	assert.Equal(t, 1, page1.InventorySeq)
	require.Len(t, page1.Sessions, 1)
	assert.Equal(t, "sess-a", page1.Sessions[0].SessionID)
	require.NotEmpty(t, page1.NextCursor)

	// New release s2 lands mid-pagination with different session ordering and count.
	f.putJSON(t, l1.CompletionMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, "claude-1", 2), l1.SessionIndex{
		SchemaVersion:     1,
		RunID:             runID,
		ParserVersion:     "claude-1",
		InventorySeq:      2,
		ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV18,
		FileFormat:        telemetrycontract.ATIFFileFormatJSON,
		Sessions: []l1.SessionIndexEntry{
			{SessionID: "sess-x", NativeRelativePath: ".claude/projects/-w/x.jsonl", ATIFObject: &atif1, StepCount: 9, NormalizeStatus: "ok"},
			{SessionID: "sess-y", NativeRelativePath: ".claude/projects/-w/y.jsonl", ATIFObject: &atif1, StepCount: 9, NormalizeStatus: "ok"},
			{SessionID: "sess-z", NativeRelativePath: ".claude/projects/-w/z.jsonl", ATIFObject: &atif1, StepCount: 9, NormalizeStatus: "ok"},
		},
	})

	// Page 2 using cursor from page 1 must stay pinned to s1 and return sess-b.
	rec2 := f.doGet(t, basePath+"?limit=1&cursor="+url.QueryEscape(page1.NextCursor), tok)
	require.Equal(t, http.StatusOK, rec2.Code)
	var page2 telemetrycontract.TrajectoryRunSessionsResponse
	require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &page2))
	assert.Equal(t, "claude-1", page2.ParserVersion)
	assert.Equal(t, 1, page2.InventorySeq)
	require.Len(t, page2.Sessions, 1)
	assert.Equal(t, "sess-b", page2.Sessions[0].SessionID)
	assert.Empty(t, page2.NextCursor)
}

func TestTrajectoryATIF_LocalHMACDownloadEndToEnd(t *testing.T) {
	f := setupATIFReadFixture(t)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	f.srv.trajectoryClock = func() time.Time { return now }
	tok := f.sessionTok(t, f.ownerA)

	runID := "run-e2e"
	payload := []byte("exact-atif-gzip-content")
	atifPath := l1.ATIFObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, l1.SessionKey(".claude/projects/-w/a.jsonl"), "claude-1", 1, "json", "gzip")
	f.putBytes(t, atifPath, payload)
	f.putJSON(t, l1.CompletionMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, "claude-1", 1), l1.SessionIndex{
		SchemaVersion:     1,
		RunID:             runID,
		ParserVersion:     "claude-1",
		InventorySeq:      1,
		ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV18,
		FileFormat:        telemetrycontract.ATIFFileFormatJSON,
		Sessions: []l1.SessionIndexEntry{{
			SessionID:          "sess-e2e",
			NativeRelativePath: ".claude/projects/-w/a.jsonl",
			ATIFObject:         &atifPath,
			StepCount:          2,
			NormalizeStatus:    "ok",
		}},
	})

	dlRec := f.doGet(t, telemetrycontract.TrajectorySessionATIFDownloadAgentPath(f.agentA.ID, runID, "sess-e2e"), tok)
	require.Equal(t, http.StatusOK, dlRec.Code)
	var dlResp telemetrycontract.TrajectorySessionATIFDownloadResponse
	require.NoError(t, json.Unmarshal(dlRec.Body.Bytes(), &dlResp))
	assert.Equal(t, telemetrycontract.TrajectoryContentEncodingGzip, dlResp.ContentEncoding)
	assert.Equal(t, "application/gzip", dlResp.ContentType)

	// Credential-less GET of signed content URL succeeds.
	u, err := url.Parse(dlResp.URL)
	require.NoError(t, err)
	contentRec := f.doGet(t, u.RequestURI(), "")
	require.Equal(t, http.StatusOK, contentRec.Code)
	assert.Equal(t, payload, contentRec.Body.Bytes())
	assert.Equal(t, "no-store", contentRec.Header().Get("Cache-Control"))
	assert.Equal(t, "nosniff", contentRec.Header().Get("X-Content-Type-Options"))

	// Tampering with obj, unsigned request, or expired signature -> uniform 403.
	unsignedPath := telemetrycontract.TrajectorySessionATIFContentAgentPath(f.agentA.ID, runID, "sess-e2e")
	assert.Equal(t, http.StatusForbidden, f.doGet(t, unsignedPath, tok).Code)

	tamperedQ := u.Query()
	tamperedQ.Set("obj", "other.atif.json.gz")
	uTampered := *u
	uTampered.RawQuery = tamperedQ.Encode()
	assert.Equal(t, http.StatusForbidden, f.doGet(t, uTampered.RequestURI(), "").Code)

	// Advance clock past expiry -> 403.
	f.srv.trajectoryClock = func() time.Time { return now.Add(10 * time.Minute) }
	assert.Equal(t, http.StatusForbidden, f.doGet(t, u.RequestURI(), "").Code)
}

type fakeGCSATIFStorage struct {
	storage.Storage
	signCalls int
}

func (g *fakeGCSATIFStorage) Provider() storage.Provider {
	return storage.ProviderGCS
}

func (g *fakeGCSATIFStorage) GenerateSignedURL(_ context.Context, objectPath string, opts storage.SignedURLOptions) (*storage.SignedURL, error) {
	g.signCalls++
	return &storage.SignedURL{
		URL:     "https://storage.googleapis.com/fake-bucket/" + objectPath + "?X-Goog-Signature=fake",
		Method:  opts.Method,
		Expires: time.Now().UTC().Add(opts.Expires),
	}, nil
}

func TestTrajectoryATIF_ModeViewForcesHubProxyOnGCS(t *testing.T) {
	f := setupATIFReadFixture(t)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	f.srv.trajectoryClock = func() time.Time { return now }
	tok := f.sessionTok(t, f.ownerA)

	runID := "run-view-gcs"
	payload := []byte("gcs-backed-atif-payload")
	atifPath := l1.ATIFObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, l1.SessionKey(".claude/projects/-w/a.jsonl"), "claude-1", 1, "json", "gzip")
	f.putBytes(t, atifPath, payload)
	f.putJSON(t, l1.CompletionMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, "claude-1", 1), l1.SessionIndex{
		SchemaVersion:     1,
		RunID:             runID,
		ParserVersion:     "claude-1",
		InventorySeq:      1,
		ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV18,
		FileFormat:        telemetrycontract.ATIFFileFormatJSON,
		Sessions: []l1.SessionIndexEntry{{
			SessionID:          "sess-view",
			NativeRelativePath: ".claude/projects/-w/a.jsonl",
			ATIFObject:         &atifPath,
			StepCount:          2,
			NormalizeStatus:    "ok",
		}},
	})

	fakeGCS := &fakeGCSATIFStorage{Storage: f.stor}
	f.srv.SetStorage(fakeGCS)

	baseDL := telemetrycontract.TrajectorySessionATIFDownloadAgentPath(f.agentA.ID, runID, "sess-view")

	// Invalid mode -> 400 and no audit row.
	assert.Equal(t, http.StatusBadRequest, f.doGet(t, baseDL+"?mode=invalid", tok).Code)
	assert.Empty(t, f.listATIFAudits(t, runID+"/sess-view"))

	// mode=view on GCS must bypass GenerateSignedURL and return same-origin /content HMAC URL.
	viewRec := f.doGet(t, baseDL+"?mode=view", tok)
	require.Equal(t, http.StatusOK, viewRec.Code)
	assert.Equal(t, "no-store", viewRec.Header().Get("Cache-Control"))
	assert.Zero(t, fakeGCS.signCalls, "mode=view must not call GCS GenerateSignedURL")
	require.Len(t, f.listATIFAudits(t, runID+"/sess-view"), 1, "mode=view must write read-audit row")

	var viewResp telemetrycontract.TrajectorySessionATIFDownloadResponse
	require.NoError(t, json.Unmarshal(viewRec.Body.Bytes(), &viewResp))
	u, err := url.Parse(viewResp.URL)
	require.NoError(t, err)
	assert.Equal(t, telemetrycontract.TrajectorySessionATIFContentAgentPath(f.agentA.ID, runID, "sess-view"), u.Path)

	// Credential-less GET of the Hub-proxied /content URL succeeds.
	contentRec := f.doGet(t, u.RequestURI(), "")
	require.Equal(t, http.StatusOK, contentRec.Code)
	assert.Equal(t, payload, contentRec.Body.Bytes())
	assert.Equal(t, "no-store", contentRec.Header().Get("Cache-Control"))

	// Tampered obj on the Hub-proxied /content URL is rejected with 403.
	tamperedQ := u.Query()
	tamperedQ.Set("obj", "tampered.atif.json.gz")
	uTampered := *u
	uTampered.RawQuery = tamperedQ.Encode()
	assert.Equal(t, http.StatusForbidden, f.doGet(t, uTampered.RequestURI(), "").Code)

	// Default mode (download) still uses GCS GenerateSignedURL.
	dlRec := f.doGet(t, baseDL, tok)
	require.Equal(t, http.StatusOK, dlRec.Code)
	assert.Equal(t, 1, fakeGCS.signCalls)
	var dlResp telemetrycontract.TrajectorySessionATIFDownloadResponse
	require.NoError(t, json.Unmarshal(dlRec.Body.Bytes(), &dlResp))
	assert.True(t, strings.HasPrefix(dlResp.URL, "https://storage.googleapis.com/"))
	assert.Len(t, f.listATIFAudits(t, runID+"/sess-view"), 2)
}

func TestTrajectoryATIF_PathContainmentAndAuditFailureBlocksDownload(t *testing.T) {
	f := setupATIFReadFixture(t)
	tok := f.sessionTok(t, f.ownerA)

	// 1. Escaped atif_object in sessions.json is refused and never signed.
	runEscape := "run-escape"
	escapedPath := f.hubID + "/trajectories/v1/atif/project=" + f.projB.ID + "/agent=other/run=other/abc.atif.json.gz"
	f.putJSON(t, l1.CompletionMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runEscape, "claude-1", 1), l1.SessionIndex{
		SchemaVersion: 1,
		RunID:         runEscape,
		ParserVersion: "claude-1",
		InventorySeq:  1,
		Sessions: []l1.SessionIndexEntry{{
			SessionID:          "sess-bad",
			NativeRelativePath: ".claude/projects/-w/a.jsonl",
			ATIFObject:         &escapedPath,
			StepCount:          1,
		}},
	})
	escRec := f.doGet(t, telemetrycontract.TrajectorySessionATIFDownloadAgentPath(f.agentA.ID, runEscape, "sess-bad"), tok)
	assert.Equal(t, http.StatusBadGateway, escRec.Code)
	assert.Empty(t, f.listATIFAudits(t, runEscape+"/sess-bad"))

	// 2. Audit write failure blocks URL issuance with 500.
	runAudit := "run-audit-fail"
	goodPath := l1.ATIFObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runAudit, l1.SessionKey(".claude/projects/-w/a.jsonl"), "claude-1", 1, "json", "gzip")
	f.putBytes(t, goodPath, []byte("secret-bytes"))
	f.putJSON(t, l1.CompletionMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runAudit, "claude-1", 1), l1.SessionIndex{
		SchemaVersion: 1,
		RunID:         runAudit,
		ParserVersion: "claude-1",
		InventorySeq:  1,
		Sessions: []l1.SessionIndexEntry{{
			SessionID:          "sess-1",
			NativeRelativePath: ".claude/projects/-w/a.jsonl",
			ATIFObject:         &goodPath,
			StepCount:          1,
		}},
	})
	_, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: sw,
			OnCreateMutationAudit: func(ctx context.Context, record *store.MutationAuditRecord) error {
				return errors.New("audit store unavailable")
			},
		}
	})
	fault.Arm()
	failRec := f.doGet(t, telemetrycontract.TrajectorySessionATIFDownloadAgentPath(f.agentA.ID, runAudit, "sess-1"), tok)
	assert.Equal(t, http.StatusInternalServerError, failRec.Code)
	assert.NotContains(t, failRec.Body.String(), "sig=")
}

func TestTrajectoryATIF_UntrustedFileFormatIsNormalized(t *testing.T) {
	f := setupATIFReadFixture(t)
	tok := f.sessionTok(t, f.ownerA)
	runID := "run-ff"
	atifPath := l1.ATIFObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, l1.SessionKey(".claude/projects/-w/a.jsonl"), "claude-1", 1, "json", "gzip")
	f.putBytes(t, atifPath, []byte("x"))
	f.putJSON(t, l1.CompletionMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runID, "claude-1", 1), l1.SessionIndex{
		SchemaVersion:     1,
		RunID:             runID,
		ParserVersion:     "claude-1",
		InventorySeq:      1,
		ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV18,
		FileFormat:        "json/../../victim/pwned",
		Sessions: []l1.SessionIndexEntry{{
			SessionID:          "sess-ff",
			NativeRelativePath: ".claude/projects/-w/a.jsonl",
			ATIFObject:         &atifPath,
			StepCount:          1,
			NormalizeStatus:    "ok",
		}},
	})

	sessRec := f.doGet(t, telemetrycontract.TrajectoryRunSessionsListAgentPath(f.agentA.ID, runID), tok)
	require.Equal(t, http.StatusOK, sessRec.Code)
	var sess telemetrycontract.TrajectoryRunSessionsResponse
	require.NoError(t, json.Unmarshal(sessRec.Body.Bytes(), &sess))
	assert.Equal(t, telemetrycontract.ATIFFileFormatJSON, sess.FileFormat)
	for _, s := range sess.Sessions {
		assert.Equal(t, telemetrycontract.ATIFFileFormatJSON, s.FileFormat)
	}

	dlRec := f.doGet(t, telemetrycontract.TrajectorySessionATIFDownloadAgentPath(f.agentA.ID, runID, "sess-ff"), tok)
	require.Equal(t, http.StatusOK, dlRec.Code)
	var dl telemetrycontract.TrajectorySessionATIFDownloadResponse
	require.NoError(t, json.Unmarshal(dlRec.Body.Bytes(), &dl))
	assert.Equal(t, telemetrycontract.ATIFFileFormatJSON, dl.FileFormat)
}

func TestTrajectoryATIF_V20JSONLSessionsAndDownload(t *testing.T) {
	f := setupATIFReadFixture(t)
	tok := f.sessionTok(t, f.ownerA)

	// 1. Gzipped ATIF-v2.0 jsonl object: sessions list reports ATIF-v2.0 + jsonl;
	// download reports gzip content-type/encoding and jsonl file_format.
	runGz := "run-v20-gz"
	gzPath := l1.ATIFObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runGz, l1.SessionKey(".claude/projects/-w/v2.jsonl"), "claude-2", 1, telemetrycontract.ATIFFileFormatJSONL, telemetrycontract.TrajectoryContentEncodingGzip)
	f.putBytes(t, gzPath, []byte("fake-gzip-jsonl"))
	f.putJSON(t, l1.CompletionMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runGz, "claude-2", 1), l1.SessionIndex{
		SchemaVersion:     1,
		RunID:             runGz,
		ParserVersion:     "claude-2",
		InventorySeq:      1,
		ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV20,
		FileFormat:        telemetrycontract.ATIFFileFormatJSONL,
		Sessions: []l1.SessionIndexEntry{{
			SessionID:          "sess-v2-gz",
			NativeRelativePath: ".claude/projects/-w/v2.jsonl",
			ATIFObject:         &gzPath,
			StepCount:          3,
			NormalizeStatus:    "ok",
		}},
	})

	sessRec := f.doGet(t, telemetrycontract.TrajectoryRunSessionsListAgentPath(f.agentA.ID, runGz), tok)
	require.Equal(t, http.StatusOK, sessRec.Code)
	var sess telemetrycontract.TrajectoryRunSessionsResponse
	require.NoError(t, json.Unmarshal(sessRec.Body.Bytes(), &sess))
	assert.Equal(t, telemetrycontract.ATIFSchemaVersionV20, sess.ATIFSchemaVersion)
	assert.Equal(t, telemetrycontract.ATIFFileFormatJSONL, sess.FileFormat)
	require.Len(t, sess.Sessions, 1)
	assert.Equal(t, telemetrycontract.ATIFSchemaVersionV20, sess.Sessions[0].ATIFSchemaVersion)
	assert.Equal(t, telemetrycontract.ATIFFileFormatJSONL, sess.Sessions[0].FileFormat)

	dlRec := f.doGet(t, telemetrycontract.TrajectorySessionATIFDownloadAgentPath(f.agentA.ID, runGz, "sess-v2-gz"), tok)
	require.Equal(t, http.StatusOK, dlRec.Code)
	var dl telemetrycontract.TrajectorySessionATIFDownloadResponse
	require.NoError(t, json.Unmarshal(dlRec.Body.Bytes(), &dl))
	assert.Equal(t, telemetrycontract.ATIFSchemaVersionV20, dl.ATIFSchemaVersion)
	assert.Equal(t, telemetrycontract.ATIFFileFormatJSONL, dl.FileFormat)
	assert.Equal(t, telemetrycontract.TrajectoryContentEncodingGzip, dl.ContentEncoding)
	assert.Equal(t, trajectoryContentTypeGzip, dl.ContentType)

	// 2. Uncompressed ATIF-v2.0 jsonl object: download & content proxy serve application/x-ndjson + identity.
	runPlain := "run-v20-plain"
	plainPath := l1.ATIFObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runPlain, l1.SessionKey(".claude/projects/-w/v2p.jsonl"), "claude-2", 1, telemetrycontract.ATIFFileFormatJSONL, "identity")
	plainBody := "{\"type\":\"meta\",\"meta\":{\"schema_version\":\"ATIF-v2.0\",\"document_type\":\"trajectories\"}}\n"
	f.putBytes(t, plainPath, []byte(plainBody))
	f.putJSON(t, l1.CompletionMarkerObjectPath(f.hubID, f.projA.ID, f.agentA.ID, runPlain, "claude-2", 1), l1.SessionIndex{
		SchemaVersion:     1,
		RunID:             runPlain,
		ParserVersion:     "claude-2",
		InventorySeq:      1,
		ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV20,
		FileFormat:        telemetrycontract.ATIFFileFormatJSONL,
		Sessions: []l1.SessionIndexEntry{{
			SessionID:          "sess-v2-plain",
			NativeRelativePath: ".claude/projects/-w/v2p.jsonl",
			ATIFObject:         &plainPath,
			StepCount:          1,
			NormalizeStatus:    "ok",
		}},
	})

	dlPlainRec := f.doGet(t, telemetrycontract.TrajectorySessionATIFDownloadAgentPath(f.agentA.ID, runPlain, "sess-v2-plain"), tok)
	require.Equal(t, http.StatusOK, dlPlainRec.Code)
	var dlPlain telemetrycontract.TrajectorySessionATIFDownloadResponse
	require.NoError(t, json.Unmarshal(dlPlainRec.Body.Bytes(), &dlPlain))
	assert.Equal(t, telemetrycontract.ATIFSchemaVersionV20, dlPlain.ATIFSchemaVersion)
	assert.Equal(t, telemetrycontract.ATIFFileFormatJSONL, dlPlain.FileFormat)
	assert.Equal(t, "identity", dlPlain.ContentEncoding)
	assert.Equal(t, trajectoryContentTypeNDJSON, dlPlain.ContentType)

	u, err := url.Parse(dlPlain.URL)
	require.NoError(t, err)
	contentRec := f.doGet(t, u.RequestURI(), "")
	require.Equal(t, http.StatusOK, contentRec.Code)
	assert.Equal(t, trajectoryContentTypeNDJSON, contentRec.Header().Get("Content-Type"))
	assert.Equal(t, plainBody, contentRec.Body.String())

	// 3. Direct unit check of atifContentTypeAndEncoding fallback for unknown uncompressed format.
	ct, ce := atifContentTypeAndEncoding("tar.zst", "sess.pclaude-2.s1.atif.tar.zst")
	assert.Equal(t, trajectoryContentTypeBinary, ct)
	assert.Equal(t, "identity", ce)
}
