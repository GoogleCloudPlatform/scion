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
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	packfmt "github.com/GoogleCloudPlatform/scion/pkg/artifactpacks"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	hubpacks "github.com/GoogleCloudPlatform/scion/pkg/hub/artifactpacks"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/resources"
)

func enableArtifactBuildPacksForTest(t testing.TB, srv *Server) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		if e.Name == experiments.ArtifactBuildPacks {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
	require.True(t, srv.experimentEnabled(experiments.ArtifactBuildPacks))
}

func createTestProjectAgent(t *testing.T, st store.Store, projectID string) string {
	t.Helper()
	ctx := context.Background()
	agentID := uuid.NewString()
	require.NoError(t, st.CreateAgent(ctx, &store.Agent{
		ID:        agentID,
		Slug:      "ag-" + agentID[:8],
		Name:      "Agent " + agentID[:8],
		ProjectID: projectID,
		Phase:     "running",
	}))
	memberRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		PrincipalType:    "agent",
		PrincipalID:      agentID,
		RoleDefinitionID: memberRole.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
	})
	require.NoError(t, err)
	return agentID
}

func bindHubAdminRole(t *testing.T, st store.Store, userID string) {
	t.Helper()
	ctx := context.Background()
	hubAdminRole, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleHubAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		PrincipalType:    "user",
		PrincipalID:      userID,
		RoleDefinitionID: hubAdminRole.ID,
		ScopeType:        store.RoleScopeSystem,
	})
	require.NoError(t, err)
}

func withProjectAgent(agentID, projectID string) func(context.Context) context.Context {
	return func(ctx context.Context) context.Context {
		claims := &AgentTokenClaims{
			ProjectID: projectID,
			Scopes:    []AgentTokenScope{ScopeProjectRead},
		}
		claims.Subject = agentID
		ag := &agentIdentityWrapper{claims}
		ctx = contextWithIdentity(ctx, ag)
		ctx = contextWithCredentialContext(ctx, CredentialContext{Kind: CredentialKindAgentJWT, ID: agentID})
		return ctx
	}
}

func buildTestReviewPackArchive(t *testing.T, id, version, title, marker string) ([]byte, *packfmt.ParsedPack) {
	t.Helper()
	helperBytes, err := fs.ReadFile(resources.PlatformSkillsFS(), "scion-artifacts/html-review/scion-review-helper.js")
	require.NoError(t, err)
	reportCSS, err := fs.ReadFile(resources.PlatformSkillsFS(), "scion-artifacts/html-review/kits/report.css")
	require.NoError(t, err)
	reviewCSS, err := fs.ReadFile(resources.PlatformSkillsFS(), "scion-artifacts/html-review/scion-review.css")
	require.NoError(t, err)

	manifestJSON, err := json.Marshal(packfmt.Manifest{
		SchemaVersion: 1,
		ID:            id,
		Version:       version,
		Title:         title,
		Kind:          packfmt.KindReview,
		Entry:         "index.html",
	})
	require.NoError(t, err)

	files := map[string][]byte{
		packfmt.ManifestFilename: manifestJSON,
		"source/index.html": []byte(`<!doctype html><html><head><link rel="stylesheet" href="./scion-review.css"><link rel="stylesheet" href="./kits/report.css"></head><body>
			<section data-review-id="pricing-annual"><h1>` + marker + `</h1></section>
			<a href="./details.html">Details</a>
			<script src="./scion-review-helper.js"></script>
		</body></html>`),
		"source/details.html": []byte(`<!doctype html><html><head><link rel="stylesheet" href="./scion-review.css"><link rel="stylesheet" href="./kits/report.css"></head><body>
			<section data-review-id="renewal-terms"><p>Terms (` + marker + `)</p></section>
			<a href="./index.html">Back</a>
			<script src="./scion-review-helper.js"></script>
		</body></html>`),
		"source/scion-review.css":       reviewCSS,
		"source/kits/report.css":        reportCSS,
		"source/scion-review-helper.js": helperBytes,
		"source/scion-review.json": []byte(`{
			"schemaVersion": 1,
			"targets": [
				{"tag": "pricing-annual", "file": "index.html", "label": "Annual plan card"},
				{"tag": "forecast-panel", "file": "index.html", "label": "Forecast panel", "dynamic": true},
				{"tag": "renewal-terms", "file": "details.html", "label": "Renewal terms"}
			]
		}`),
	}

	parsed, err := packfmt.ValidatePackFiles(files)
	require.NoError(t, err)
	archive, err := packfmt.ExportArchive(parsed)
	require.NoError(t, err)
	return archive, parsed
}

func doRawPackRequest(srv *Server, method, path string, body []byte, headers map[string]string, ctxFn func(context.Context) context.Context) *httptest.ResponseRecorder {
	var rdr *bytes.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	if ctxFn != nil {
		req = req.WithContext(ctxFn(req.Context()))
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	return rec
}

func withInteractiveSession(u *store.User) func(context.Context) context.Context {
	return func(ctx context.Context) context.Context {
		ident := NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, string(ClientTypeWeb))
		ctx = contextWithIdentity(ctx, ident)
		ctx = contextWithCredentialContext(ctx, CredentialContext{Kind: CredentialKindInteractive, ID: "sess-" + u.ID})
		return ctx
	}
}

func TestArtifactBuildPacks_AuthzAndDualScopeRoundTrip(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	// Create Hub admin (built-in hub-admin role), project owner, project member,
	// custom-config-only user (NOT Hub admin), and two projects (Alpha, Beta).
	hubAdminUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "hubadmin@example.com",
		DisplayName: "Hub Admin",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, hubAdminUser))
	hubAdminRole, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleHubAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		PrincipalType:    "user",
		PrincipalID:      hubAdminUser.ID,
		RoleDefinitionID: hubAdminRole.ID,
		ScopeType:        store.RoleScopeSystem,
	})
	require.NoError(t, err)

	projOwner := &store.User{
		ID:          uuid.NewString(),
		Email:       "owner@example.com",
		DisplayName: "Project Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, projOwner))

	projMember := &store.User{
		ID:          uuid.NewString(),
		Email:       "member@example.com",
		DisplayName: "Project Member",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, projMember))

	projAlpha := &store.Project{ID: uuid.NewString(), Name: "Alpha", Slug: "alpha-" + uuid.NewString()[:8], OwnerID: projOwner.ID}
	projBeta := &store.Project{ID: uuid.NewString(), Name: "Beta", Slug: "beta-" + uuid.NewString()[:8], OwnerID: projMember.ID}
	require.NoError(t, st.CreateProject(ctx, projAlpha))
	require.NoError(t, st.CreateProject(ctx, projBeta))

	ownerRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	memberRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID: uuid.NewString(), PrincipalType: "user", PrincipalID: projOwner.ID,
		RoleDefinitionID: ownerRole.ID, ScopeType: store.RoleScopeProject, ScopeID: projAlpha.ID,
	})
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID: uuid.NewString(), PrincipalType: "user", PrincipalID: projMember.ID,
		RoleDefinitionID: memberRole.ID, ScopeType: store.RoleScopeProject, ScopeID: projAlpha.ID,
	})
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID: uuid.NewString(), PrincipalType: "user", PrincipalID: projMember.ID,
		RoleDefinitionID: ownerRole.ID, ScopeType: store.RoleScopeProject, ScopeID: projBeta.ID,
	})
	require.NoError(t, err)

	// 1. Experiment disabled -> 404 on every route.
	require.Equal(t, http.StatusNotFound, doRawPackRequest(srv, http.MethodGet, "/api/v1/admin/artifact-build-packs", nil, nil, withInteractiveSession(hubAdminUser)).Code)
	require.Equal(t, http.StatusNotFound, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projAlpha.ID+"/admin/artifact-build-packs", nil, nil, withInteractiveSession(projOwner)).Code)
	require.Equal(t, http.StatusNotFound, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projAlpha.ID+"/artifact-build-packs", nil, nil, withInteractiveSession(projMember)).Code)

	enableArtifactBuildPacksForTest(t, srv)

	hubArchive, hubPack := buildTestReviewPackArchive(t, "review-report", "1.0.0", "Hub Review Report", "HUB-SOURCE")
	projArchive, projPack := buildTestReviewPackArchive(t, "review-report", "1.0.0", "Alpha Review Report", "ALPHA-SOURCE")
	require.NotEqual(t, hubPack.Digest, projPack.Digest)

	// 2. Hub admin succeeds on shared Hub catalog (validate + install).
	recVal := doRawPackRequest(srv, http.MethodPost, "/api/v1/admin/artifact-build-packs/validate", hubArchive, nil, withInteractiveSession(hubAdminUser))
	require.Equal(t, http.StatusOK, recVal.Code, recVal.Body.String())

	// Missing acknowledgment -> 422.
	recNoAck := doRawPackRequest(srv, http.MethodPost, "/api/v1/admin/artifact-build-packs/install", hubArchive, map[string]string{
		hubpacks.HeaderPackDigest: hubPack.Digest,
	}, withInteractiveSession(hubAdminUser))
	require.Equal(t, http.StatusUnprocessableEntity, recNoAck.Code)

	// Digest mismatch -> 422.
	recBadDig := doRawPackRequest(srv, http.MethodPost, "/api/v1/admin/artifact-build-packs/install", hubArchive, map[string]string{
		hubpacks.HeaderPackDigest:      projPack.Digest,
		hubpacks.HeaderPackAcknowledge: "install",
	}, withInteractiveSession(hubAdminUser))
	require.Equal(t, http.StatusUnprocessableEntity, recBadDig.Code)

	// Valid Hub install -> 201 Created.
	recInstHub := doRawPackRequest(srv, http.MethodPost, "/api/v1/admin/artifact-build-packs/install", hubArchive, map[string]string{
		hubpacks.HeaderPackDigest:      hubPack.Digest,
		hubpacks.HeaderPackAcknowledge: "install",
	}, withInteractiveSession(hubAdminUser))
	require.Equal(t, http.StatusCreated, recInstHub.Code, recInstHub.Body.String())

	// Idempotent re-install -> 200 OK.
	recInstHubDup := doRawPackRequest(srv, http.MethodPost, "/api/v1/admin/artifact-build-packs/install", hubArchive, map[string]string{
		hubpacks.HeaderPackDigest:      hubPack.Digest,
		hubpacks.HeaderPackAcknowledge: "install",
	}, withInteractiveSession(hubAdminUser))
	require.Equal(t, http.StatusOK, recInstHubDup.Code)

	// Conflicting bytes at same ID/version -> 409 version_conflict.
	recConflict := doRawPackRequest(srv, http.MethodPost, "/api/v1/admin/artifact-build-packs/install", projArchive, map[string]string{
		hubpacks.HeaderPackDigest:      projPack.Digest,
		hubpacks.HeaderPackAcknowledge: "install",
	}, withInteractiveSession(hubAdminUser))
	require.Equal(t, http.StatusConflict, recConflict.Code)

	// 3. CRITICAL P1 CHECK: Built-in Hub admin (nonmember of Alpha) is DENIED (403)
	// on Alpha's project-private admin AND consumer routes!
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projAlpha.ID+"/admin/artifact-build-packs", nil, nil, withInteractiveSession(hubAdminUser)).Code)
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodPost, "/api/v1/projects/"+projAlpha.ID+"/admin/artifact-build-packs/validate", projArchive, nil, withInteractiveSession(hubAdminUser)).Code)
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projAlpha.ID+"/artifact-build-packs", nil, nil, withInteractiveSession(hubAdminUser)).Code)

	// View-as-member Hub admin is DENIED on Hub admin routes.
	recVAM := doRawPackRequest(srv, http.MethodGet, "/api/v1/admin/artifact-build-packs", nil, nil, func(ctx context.Context) context.Context {
		ident := NewAuthenticatedUser(hubAdminUser.ID, hubAdminUser.Email, hubAdminUser.DisplayName, hubAdminUser.Role, string(ClientTypeWeb)).WithViewAsMember()
		ctx = contextWithIdentity(ctx, ident)
		ctx = contextWithViewAsMember(ctx, hubAdminUser.ID)
		ctx = contextWithCredentialContext(ctx, CredentialContext{Kind: CredentialKindInteractive, ID: "sess-vam"})
		return ctx
	})
	require.Equal(t, http.StatusForbidden, recVAM.Code)

	// 4. Project owner installs distinct review-report@1.0.0 in Alpha private catalog.
	recInstProj := doRawPackRequest(srv, http.MethodPost, "/api/v1/projects/"+projAlpha.ID+"/admin/artifact-build-packs/install", projArchive, map[string]string{
		hubpacks.HeaderPackDigest:      projPack.Digest,
		hubpacks.HeaderPackAcknowledge: "install",
	}, withInteractiveSession(projOwner))
	require.Equal(t, http.StatusCreated, recInstProj.Code, recInstProj.Body.String())

	// Read-only project member is DENIED on project admin routes, ALLOWED on consumer routes.
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projAlpha.ID+"/admin/artifact-build-packs", nil, nil, withInteractiveSession(projMember)).Code)

	recListAlpha := doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projAlpha.ID+"/artifact-build-packs", nil, nil, withInteractiveSession(projMember))
	require.Equal(t, http.StatusOK, recListAlpha.Code, recListAlpha.Body.String())
	var alphaList hubpacks.ConsumerListResponse
	require.NoError(t, json.Unmarshal(recListAlpha.Body.Bytes(), &alphaList))
	require.Len(t, alphaList.Packs, 2)
	require.Equal(t, "hub", alphaList.Packs[0].Scope)
	require.Equal(t, hubPack.Digest, alphaList.Packs[0].Digest)
	require.Equal(t, "project", alphaList.Packs[1].Scope)
	require.Equal(t, projAlpha.ID, alphaList.Packs[1].ProjectID)
	require.Equal(t, projPack.Digest, alphaList.Packs[1].Digest)

	// Beta sees ONLY Hub pack; scope=project returns 404.
	recListBeta := doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projBeta.ID+"/artifact-build-packs", nil, nil, withInteractiveSession(projMember))
	require.Equal(t, http.StatusOK, recListBeta.Code)
	var betaList hubpacks.ConsumerListResponse
	require.NoError(t, json.Unmarshal(recListBeta.Body.Bytes(), &betaList))
	require.Len(t, betaList.Packs, 1)
	require.Equal(t, "hub", betaList.Packs[0].Scope)
	require.Equal(t, http.StatusNotFound, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projBeta.ID+"/artifact-build-packs/project/review-report/1.0.0/source", nil, nil, withInteractiveSession(projMember)).Code)

	// Explicit scope download returns exact matching bytes.
	recSrcHub := doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projAlpha.ID+"/artifact-build-packs/hub/review-report/1.0.0/source", nil, nil, withInteractiveSession(projMember))
	require.Equal(t, http.StatusOK, recSrcHub.Code)
	require.Equal(t, hubPack.Digest, recSrcHub.Header().Get(hubpacks.HeaderPackDigest))

	recSrcProj := doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projAlpha.ID+"/artifact-build-packs/project/review-report/1.0.0/source", nil, nil, withInteractiveSession(projMember))
	require.Equal(t, http.StatusOK, recSrcProj.Code)
	require.Equal(t, projPack.Digest, recSrcProj.Header().Get(hubpacks.HeaderPackDigest))

	// 5. Project-bound agent: denied on management, allowed on own project consumer, denied on Beta.
	agentAlphaID := createTestProjectAgent(t, st, projAlpha.ID)
	agentCtx := withProjectAgent(agentAlphaID, projAlpha.ID)
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodGet, "/api/v1/admin/artifact-build-packs", nil, nil, agentCtx).Code)
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projAlpha.ID+"/admin/artifact-build-packs", nil, nil, agentCtx).Code)
	require.Equal(t, http.StatusOK, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projAlpha.ID+"/artifact-build-packs", nil, nil, agentCtx).Code)
	require.Equal(t, http.StatusOK, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projAlpha.ID+"/artifact-build-packs/project/review-report/1.0.0/source", nil, nil, agentCtx).Code)
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projBeta.ID+"/artifact-build-packs", nil, nil, agentCtx).Code)

	// 6. Retire Alpha's private pack -> stale If-Match returns 412, matching returns 200.
	// Consumer download returns 404, admin export still succeeds, Hub pack untouched!
	recStale := doRawPackRequest(srv, http.MethodPost, "/api/v1/projects/"+projAlpha.ID+"/admin/artifact-build-packs/review-report/1.0.0/retire", nil, map[string]string{
		"If-Match": `"` + hubPack.Digest + `"`,
	}, withInteractiveSession(projOwner))
	require.Equal(t, http.StatusPreconditionFailed, recStale.Code)

	recRetire := doRawPackRequest(srv, http.MethodPost, "/api/v1/projects/"+projAlpha.ID+"/admin/artifact-build-packs/review-report/1.0.0/retire", nil, map[string]string{
		"If-Match": `"` + projPack.Digest + `"`,
	}, withInteractiveSession(projOwner))
	require.Equal(t, http.StatusOK, recRetire.Code)

	require.Equal(t, http.StatusNotFound, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projAlpha.ID+"/artifact-build-packs/project/review-report/1.0.0/source", nil, nil, withInteractiveSession(projMember)).Code)
	require.Equal(t, http.StatusOK, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projAlpha.ID+"/admin/artifact-build-packs/review-report/1.0.0/export", nil, nil, withInteractiveSession(projOwner)).Code)
	require.Equal(t, http.StatusOK, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projAlpha.ID+"/artifact-build-packs/hub/review-report/1.0.0/source", nil, nil, withInteractiveSession(projMember)).Code)
}

func TestArtifactBuildPacks_TwoHubReviewReportRoundTrip(t *testing.T) {
	hubA, stA := testServer(t)
	hubB, stB := testServer(t)
	ctx := context.Background()

	enableArtifactBuildPacksForTest(t, hubA)
	enableArtifactBuildPacksForTest(t, hubB)

	adminA := &store.User{ID: uuid.NewString(), Email: "admin-a@example.com", DisplayName: "Admin A", Role: store.UserRoleMember, Status: "active"}
	adminB := &store.User{ID: uuid.NewString(), Email: "admin-b@example.com", DisplayName: "Admin B", Role: store.UserRoleMember, Status: "active"}
	require.NoError(t, stA.CreateUser(ctx, adminA))
	require.NoError(t, stB.CreateUser(ctx, adminB))
	bindHubAdminRole(t, stA, adminA.ID)
	bindHubAdminRole(t, stB, adminB.ID)

	projA := &store.Project{ID: uuid.NewString(), Name: "RoundTripA", Slug: "rta-" + uuid.NewString()[:8], OwnerID: adminA.ID}
	projB := &store.Project{ID: uuid.NewString(), Name: "RoundTripB", Slug: "rtb-" + uuid.NewString()[:8], OwnerID: adminB.ID}
	require.NoError(t, stA.CreateProject(ctx, projA))
	require.NoError(t, stB.CreateProject(ctx, projB))

	archiveA, parsedA := buildTestReviewPackArchive(t, "review-report", "1.0.0", "Neutral Review Report", "ROUND-TRIP-V1")

	// Install on Hub A.
	recInstA := doRawPackRequest(hubA, http.MethodPost, "/api/v1/admin/artifact-build-packs/install", archiveA, map[string]string{
		hubpacks.HeaderPackDigest:      parsedA.Digest,
		hubpacks.HeaderPackAcknowledge: "install",
	}, withInteractiveSession(adminA))
	require.Equal(t, http.StatusCreated, recInstA.Code, recInstA.Body.String())

	// Agent fetches from Hub A and materializes into workspace.
	agentAID := createTestProjectAgent(t, stA, projA.ID)
	agentACtx := withProjectAgent(agentAID, projA.ID)
	recFetchA := doRawPackRequest(hubA, http.MethodGet, "/api/v1/projects/"+projA.ID+"/artifact-build-packs/hub/review-report/1.0.0/source", nil, nil, agentACtx)
	require.Equal(t, http.StatusOK, recFetchA.Code)
	fetchedPackA, err := packfmt.ReadArchive(recFetchA.Body.Bytes())
	require.NoError(t, err)
	require.Equal(t, parsedA.Digest, fetchedPackA.Digest)

	workDirA := filepath.Join(t.TempDir(), "report-a")
	require.NoError(t, packfmt.MaterializeSource(fetchedPackA, workDirA))

	// Retire on Hub A, then export from Hub A.
	recRetireA := doRawPackRequest(hubA, http.MethodPost, "/api/v1/admin/artifact-build-packs/review-report/1.0.0/retire", nil, map[string]string{
		"If-Match": `"` + parsedA.Digest + `"`,
	}, withInteractiveSession(adminA))
	require.Equal(t, http.StatusOK, recRetireA.Code)

	recExportA := doRawPackRequest(hubA, http.MethodGet, "/api/v1/admin/artifact-build-packs/review-report/1.0.0/export", nil, nil, withInteractiveSession(adminA))
	require.Equal(t, http.StatusOK, recExportA.Code)
	exportedBytes := recExportA.Body.Bytes()

	// Reimport onto second clean disposable Hub B!
	recValB := doRawPackRequest(hubB, http.MethodPost, "/api/v1/admin/artifact-build-packs/validate", exportedBytes, nil, withInteractiveSession(adminB))
	require.Equal(t, http.StatusOK, recValB.Code, recValB.Body.String())
	var valB hubpacks.ValidateResponse
	require.NoError(t, json.Unmarshal(recValB.Body.Bytes(), &valB))
	require.True(t, valB.Valid)
	require.Equal(t, parsedA.Digest, valB.Digest)

	recInstB := doRawPackRequest(hubB, http.MethodPost, "/api/v1/admin/artifact-build-packs/install", exportedBytes, map[string]string{
		hubpacks.HeaderPackDigest:      valB.Digest,
		hubpacks.HeaderPackAcknowledge: "install",
	}, withInteractiveSession(adminB))
	require.Equal(t, http.StatusCreated, recInstB.Code, recInstB.Body.String())

	// Fetch from Hub B and materialize -> compare every file byte-for-byte against Hub A!
	agentBID := createTestProjectAgent(t, stB, projB.ID)
	agentBCtx := withProjectAgent(agentBID, projB.ID)
	recFetchB := doRawPackRequest(hubB, http.MethodGet, "/api/v1/projects/"+projB.ID+"/artifact-build-packs/hub/review-report/1.0.0/source", nil, nil, agentBCtx)
	require.Equal(t, http.StatusOK, recFetchB.Code)
	fetchedPackB, err := packfmt.ReadArchive(recFetchB.Body.Bytes())
	require.NoError(t, err)
	require.Equal(t, parsedA.Digest, fetchedPackB.Digest)

	workDirB := filepath.Join(t.TempDir(), "report-b")
	require.NoError(t, packfmt.MaterializeSource(fetchedPackB, workDirB))

	for _, rel := range []string{"index.html", "details.html", "scion-review.json", "scion-review.css", "kits/report.css", "scion-review-helper.js"} {
		aBytes, err := os.ReadFile(filepath.Join(workDirA, filepath.FromSlash(rel)))
		require.NoError(t, err)
		bBytes, err := os.ReadFile(filepath.Join(workDirB, filepath.FromSlash(rel)))
		require.NoError(t, err)
		require.Equal(t, aBytes, bBytes, "materialized file %s must match byte-for-byte across Hubs", rel)
	}
}

func TestArtifactBuildPacks_ProjectDeletionAndFixturePurgeCascade(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	enableArtifactBuildPacksForTest(t, srv)

	admin := &store.User{
		ID:          uuid.NewString(),
		Email:       "del-admin@example.com",
		DisplayName: "Del Admin",
		Role:        store.UserRoleAdmin,
		Status:      "active",
	}
	require.NoError(t, st.CreateUser(ctx, admin))

	projNormal := &store.Project{ID: uuid.NewString(), Name: "NormalDel", Slug: "ndel-" + uuid.NewString()[:8], OwnerID: admin.ID}
	require.NoError(t, st.CreateProject(ctx, projNormal))

	fixtureRootID := uuid.NewString()
	projFixture := &store.Project{
		ID:      uuid.NewString(),
		Name:    "FixtureDel",
		Slug:    "fdel-" + uuid.NewString()[:8],
		OwnerID: fixtureRootID,
		Fixture: store.FixtureProvenance{RootID: fixtureRootID, IssuerID: admin.ID},
	}
	require.NoError(t, st.CreateProject(ctx, projFixture))

	ownerRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID: uuid.NewString(), PrincipalType: "user", PrincipalID: admin.ID,
		RoleDefinitionID: ownerRole.ID, ScopeType: store.RoleScopeProject, ScopeID: projNormal.ID,
	})
	require.NoError(t, err)

	packStore, ok := st.(store.ArtifactBuildPackStore)
	require.True(t, ok, "test store must implement store.ArtifactBuildPackStore")

	hubArchive, hubParsed := buildTestReviewPackArchive(t, "review-report", "1.0.0", "Hub Shared", "HUB-SHARED")
	p1Archive, p1Parsed := buildTestReviewPackArchive(t, "review-report", "1.0.0", "Normal Private", "P1-PRIV")
	p2Archive, p2Parsed := buildTestReviewPackArchive(t, "review-report", "1.0.0", "Fixture Private", "P2-PRIV")

	// Install same pack ID+version in Hub, projNormal, and projFixture.
	_, _, err = packStore.InstallArtifactBuildPack(ctx, &store.ArtifactBuildPackVersion{
		ScopeKey: store.ArtifactBuildPackScopeHub, PackID: "review-report", Version: "1.0.0",
		Title: hubParsed.Manifest.Title, Kind: string(hubParsed.Manifest.Kind), Entry: hubParsed.Manifest.Entry,
		Digest: hubParsed.Digest, CanonicalDescriptor: string(hubParsed.CanonicalManifest), ArchiveBytes: hubArchive,
	})
	require.NoError(t, err)

	p1Scope, err := store.ArtifactBuildPackScopeKey(projNormal.ID)
	require.NoError(t, err)
	_, _, err = packStore.InstallArtifactBuildPack(ctx, &store.ArtifactBuildPackVersion{
		ScopeKey: p1Scope, ProjectID: projNormal.ID, PackID: "review-report", Version: "1.0.0",
		Title: p1Parsed.Manifest.Title, Kind: string(p1Parsed.Manifest.Kind), Entry: p1Parsed.Manifest.Entry,
		Digest: p1Parsed.Digest, CanonicalDescriptor: string(p1Parsed.CanonicalManifest), ArchiveBytes: p1Archive,
	})
	require.NoError(t, err)

	p2Scope, err := store.ArtifactBuildPackScopeKey(projFixture.ID)
	require.NoError(t, err)
	_, _, err = packStore.InstallArtifactBuildPack(ctx, &store.ArtifactBuildPackVersion{
		ScopeKey: p2Scope, ProjectID: projFixture.ID, PackID: "review-report", Version: "1.0.0",
		Title: p2Parsed.Manifest.Title, Kind: string(p2Parsed.Manifest.Kind), Entry: p2Parsed.Manifest.Entry,
		Digest: p2Parsed.Digest, CanonicalDescriptor: string(p2Parsed.CanonicalManifest), ArchiveBytes: p2Archive,
	})
	require.NoError(t, err)

	delSvc := NewProjectDeletionService(st, srv.authzService, slog.Default())

	// 1. Delete projNormal via ProjectDeletionService.Delete.
	delCtx := withInteractiveSession(admin)(ctx)
	delActor := NewAuthenticatedUser(admin.ID, admin.Email, admin.DisplayName, admin.Role, string(ClientTypeWeb))
	res, dec := delSvc.Delete(delCtx, ProjectDeleteRequest{
		ProjectID: projNormal.ID,
		Actor:     delActor,
		Force:     true,
	})
	require.Nil(t, dec, "unexpected deletion denial: %+v", dec)
	require.NotNil(t, res)

	_, err = packStore.GetArtifactBuildPackMeta(ctx, p1Scope, "review-report", "1.0.0")
	require.ErrorIs(t, err, store.ErrNotFound, "ProjectDeletionService.Delete must cascade project-private packs")

	// 2. Purge projFixture via purgeFixtureProject.
	outcome, err := delSvc.purgeFixtureProject(ctx, projFixture.ID, fixturePurgeBasis{
		RootID:   fixtureRootID,
		IssuerID: admin.ID,
		Basis:    "test_identity_purge",
		RunID:    uuid.NewString(),
		Trigger:  "test_identity_purge",
	})
	require.NoError(t, err)
	require.True(t, outcome.Deleted, "expected fixture project to be purged")

	_, err = packStore.GetArtifactBuildPackMeta(ctx, p2Scope, "review-report", "1.0.0")
	require.ErrorIs(t, err, store.ErrNotFound, "purgeFixtureProject must cascade project-private packs")

	// 3. Same-ID Hub-wide pack MUST survive both deletions!
	hubRow, err := packStore.GetArtifactBuildPackDownload(ctx, store.ArtifactBuildPackScopeHub, "review-report", "1.0.0", true)
	require.NoError(t, err)
	require.Equal(t, hubParsed.Digest, hubRow.Digest)
	require.Equal(t, hubArchive, hubRow.ArchiveBytes)
}

func TestArtifactBuildPacks_NegativeAuthzAndCredentialBindings(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	enableArtifactBuildPacksForTest(t, srv)

	// Hub admin + project owner + project Alpha.
	hubAdmin := &store.User{ID: uuid.NewString(), Email: "ha-neg@example.com", DisplayName: "HA", Role: store.UserRoleMember, Status: "active"}
	projOwner := &store.User{ID: uuid.NewString(), Email: "po-neg@example.com", DisplayName: "PO", Role: store.UserRoleMember, Status: "active"}
	customUser := &store.User{ID: uuid.NewString(), Email: "custom-cfg@example.com", DisplayName: "Custom Cfg", Role: store.UserRoleMember, Status: "active"}
	roleNoPermAdmin := &store.User{ID: uuid.NewString(), Email: "role-noperm@example.com", DisplayName: "Role No Perm", Role: store.UserRoleAdmin, Status: "active"}
	testAdmin := &store.User{
		ID:          uuid.NewString(),
		Email:       "ta-neg@" + store.TestSuperAdminEmailDomain,
		DisplayName: "Test Hub Admin",
		Role:        store.TestAdminRole(store.UserKindTestHubAdmin),
		Kind:        store.UserKindTestHubAdmin,
		Status:      "active",
	}
	for _, u := range []*store.User{hubAdmin, projOwner, customUser, roleNoPermAdmin} {
		require.NoError(t, st.CreateUser(ctx, u))
	}
	bindHubAdminRole(t, st, hubAdmin.ID)

	hubAdminRole, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleHubAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	taExpires := time.Now().UTC().Add(time.Hour)
	taIssuer, taIssuance, taPurpose := hubAdmin.ID, uuid.NewString(), "build-pack negative authz test"
	testAdmin.Email = "ta-neg@" + store.TestHubAdminEmailDomain
	testAdmin.ExpiresAt = &taExpires
	testAdmin.IssuedBy = &taIssuer
	testAdmin.IssuanceID = &taIssuance
	testAdmin.Purpose = &taPurpose
	_, err = st.CreateTestAdminUser(ctx, testAdmin, hubAdminRole.ID)
	require.NoError(t, err)

	// Custom system role holding hub.config.read and hub.config.update WITHOUT
	// built-in hub-admin / super-admin role binding.
	customRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          uuid.NewString(),
		Name:        "custom-config-only-" + uuid.NewString()[:8],
		ScopeType:   store.RoleScopeSystem,
		Permissions: []string{"hub.config.read", "hub.config.update"},
	})
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               uuid.NewString(),
		PrincipalType:    "user",
		PrincipalID:      customUser.ID,
		RoleDefinitionID: customRole.ID,
		ScopeType:        store.RoleScopeSystem,
	})
	require.NoError(t, err)

	proj := &store.Project{ID: uuid.NewString(), Name: "NegAlpha", Slug: "neg-" + uuid.NewString()[:8], OwnerID: projOwner.ID}
	require.NoError(t, st.CreateProject(ctx, proj))
	ownerRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	for _, uid := range []string{projOwner.ID, testAdmin.ID} {
		_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
			ID: uuid.NewString(), PrincipalType: "user", PrincipalID: uid,
			RoleDefinitionID: ownerRole.ID, ScopeType: store.RoleScopeProject, ScopeID: proj.ID,
		})
		require.NoError(t, err)
	}

	archive, parsed := buildTestReviewPackArchive(t, "review-report", "1.0.0", "Neg Test Pack", "NEG")
	require.Equal(t, http.StatusCreated, doRawPackRequest(srv, http.MethodPost, "/api/v1/admin/artifact-build-packs/install", archive, map[string]string{
		hubpacks.HeaderPackDigest:      parsed.Digest,
		hubpacks.HeaderPackAcknowledge: "install",
	}, withInteractiveSession(hubAdmin)).Code)
	require.Equal(t, http.StatusCreated, doRawPackRequest(srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/admin/artifact-build-packs/install", archive, map[string]string{
		hubpacks.HeaderPackDigest:      parsed.Digest,
		hubpacks.HeaderPackAcknowledge: "install",
	}, withInteractiveSession(projOwner)).Code)

	// 1. Permission-without-role: custom role holding hub.config.{read,update}
	// without built-in Hub admin / super-admin role -> 403 on Hub admin routes.
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodGet, "/api/v1/admin/artifact-build-packs", nil, nil, withInteractiveSession(customUser)).Code)
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodPost, "/api/v1/admin/artifact-build-packs/validate", archive, nil, withInteractiveSession(customUser)).Code)
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodGet, "/api/v1/admin/artifact-build-packs/review-report/1.0.0/export", nil, nil, withInteractiveSession(customUser)).Code)

	// 1b. Role-without-permission: unscoped platform admin role without RBAC
	// hub.config.{read,update} permission binding -> 403 on Hub admin routes.
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodGet, "/api/v1/admin/artifact-build-packs", nil, nil, withInteractiveSession(roleNoPermAdmin)).Code)
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodPost, "/api/v1/admin/artifact-build-packs/validate", archive, nil, withInteractiveSession(roleNoPermAdmin)).Code)
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodGet, "/api/v1/admin/artifact-build-packs/review-report/1.0.0/export", nil, nil, withInteractiveSession(roleNoPermAdmin)).Code)

	// 2. Test-identity denied on both Hub admin and project admin routes.
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodGet, "/api/v1/admin/artifact-build-packs", nil, nil, withInteractiveSession(testAdmin)).Code)
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+proj.ID+"/admin/artifact-build-packs", nil, nil, withInteractiveSession(testAdmin)).Code)

	// 3. UAT / scoped bearer (including MCP OAuth-style bearer) denied on H, P (list/export/mutate), and consumer routes,
	// returning structured SessionOnly error details (details.reason + details.credential).
	withUAT := func(u *store.User) func(context.Context) context.Context {
		return func(ctx context.Context) context.Context {
			ident := NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, string(ClientTypeWeb))
			ctx = contextWithIdentity(ctx, ident)
			ctx = contextWithCredentialContext(ctx, CredentialContext{Kind: CredentialKindUAT, ID: "uat-" + u.ID})
			return ctx
		}
	}
	assertSessionOnlyUATDenied := func(method, path string, body []byte, u *store.User) {
		t.Helper()
		rec := doRawPackRequest(srv, method, path, body, nil, withUAT(u))
		require.Equal(t, http.StatusForbidden, rec.Code, "%s %s: %s", method, path, rec.Body.String())
		reason, credential := sessionOnlyDetailsOf(rec)
		require.Equal(t, string(authzop.ReasonCatalogAdministration), reason, "%s %s: %s", method, path, rec.Body.String())
		require.Equal(t, sessionRequiredCredential, credential, "%s %s: %s", method, path, rec.Body.String())
	}
	assertSessionOnlyUATDenied(http.MethodGet, "/api/v1/admin/artifact-build-packs", nil, hubAdmin)
	assertSessionOnlyUATDenied(http.MethodGet, "/api/v1/admin/artifact-build-packs/review-report/1.0.0/export", nil, hubAdmin)
	assertSessionOnlyUATDenied(http.MethodPost, "/api/v1/admin/artifact-build-packs/validate", archive, hubAdmin)
	assertSessionOnlyUATDenied(http.MethodPost, "/api/v1/admin/artifact-build-packs/install", archive, hubAdmin)
	assertSessionOnlyUATDenied(http.MethodPost, "/api/v1/admin/artifact-build-packs/review-report/1.0.0/retire", nil, hubAdmin)
	assertSessionOnlyUATDenied(http.MethodGet, "/api/v1/projects/"+proj.ID+"/admin/artifact-build-packs", nil, projOwner)
	assertSessionOnlyUATDenied(http.MethodGet, "/api/v1/projects/"+proj.ID+"/admin/artifact-build-packs/review-report/1.0.0/export", nil, projOwner)
	assertSessionOnlyUATDenied(http.MethodPost, "/api/v1/projects/"+proj.ID+"/admin/artifact-build-packs/validate", archive, projOwner)
	assertSessionOnlyUATDenied(http.MethodPost, "/api/v1/projects/"+proj.ID+"/admin/artifact-build-packs/install", archive, projOwner)
	assertSessionOnlyUATDenied(http.MethodPost, "/api/v1/projects/"+proj.ID+"/admin/artifact-build-packs/review-report/1.0.0/retire", nil, projOwner)
	assertSessionOnlyUATDenied(http.MethodGet, "/api/v1/projects/"+proj.ID+"/artifact-build-packs", nil, projOwner)
	assertSessionOnlyUATDenied(http.MethodGet, "/api/v1/projects/"+proj.ID+"/artifact-build-packs/project/review-report/1.0.0/source", nil, projOwner)

	// 4. Broker identity denied on H, P, and consumer routes.
	withBroker := func(ctx context.Context) context.Context {
		broker := NewBrokerIdentity(uuid.NewString())
		ctx = contextWithIdentity(ctx, broker)
		ctx = contextWithBrokerIdentity(ctx, broker)
		ctx = contextWithCredentialContext(ctx, CredentialContext{Kind: CredentialKindBroker, ID: broker.ID()})
		return ctx
	}
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodGet, "/api/v1/admin/artifact-build-packs", nil, nil, withBroker).Code)
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+proj.ID+"/admin/artifact-build-packs", nil, nil, withBroker).Code)
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+proj.ID+"/artifact-build-packs", nil, nil, withBroker).Code)

	// 5. Agent lacking project:read scope denied on consumer routes.
	agentID := createTestProjectAgent(t, st, proj.ID)
	noScopeAgentCtx := func(ctx context.Context) context.Context {
		claims := &AgentTokenClaims{ProjectID: proj.ID, Scopes: []AgentTokenScope{}}
		claims.Subject = agentID
		ctx = contextWithIdentity(ctx, &agentIdentityWrapper{claims})
		ctx = contextWithCredentialContext(ctx, CredentialContext{Kind: CredentialKindAgentJWT, ID: agentID})
		return ctx
	}
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+proj.ID+"/artifact-build-packs", nil, nil, noScopeAgentCtx).Code)
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+proj.ID+"/artifact-build-packs/hub/review-report/1.0.0/source", nil, nil, noScopeAgentCtx).Code)

	// 6. Delegated agent without project.read ceiling (or on management route) -> 403.
	revokedDelegatedCtx := func(ctx context.Context) context.Context {
		delegated := NewDelegatedAgentIdentity(
			&store.AgentDelegatedCredential{
				ID:                        "deleg-cred-1",
				ExchangeAgentCredentialID: "agent-cred-1",
				CeilingPermissionIDs:      []string{"agent.read"}, // lacks project.read
			},
			&store.AgentDelegationGrant{
				ID:             "deleg-grant-1",
				AgentID:        agentID,
				AgentProjectID: proj.ID,
				IssuerUserID:   projOwner.ID,
				BoundaryKind:   string(BoundaryKindProject),
			},
		)
		ctx = contextWithIdentity(ctx, delegated)
		ctx = contextWithCredentialContext(ctx, CredentialContext{Kind: CredentialKindDelegatedAgent, ID: "deleg-cred-1"})
		return ctx
	}
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+proj.ID+"/admin/artifact-build-packs", nil, nil, revokedDelegatedCtx).Code)
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+proj.ID+"/artifact-build-packs", nil, nil, revokedDelegatedCtx).Code)
}

// TestDelegatedArtifactBuildPacks_OneRecordEachAndNoReason verifies that both
// admitted artifact build-pack consumer routes emit exactly one allow
// DecisionAuditRecord per check even when DecisionAuditSampleRate == 0,
// attribute the decision to the grant and actor agent, and omit internal
// delegation reasons/codes from both allowed and denied responses.
func TestDelegatedArtifactBuildPacks_OneRecordEachAndNoReason(t *testing.T) {
	f := newADTFixture(t, "adt-buildpacks")
	enableArtifactBuildPacksForTest(t, f.srv)

	// Install one Hub-wide pack directly via the store so both list and source
	// endpoints return 200 for the delegated project-bound agent.
	archive, parsed := buildTestReviewPackArchive(t, "deleg-pack", "1.0.0", "Delegated Pack", "deleg-marker")
	packStore, ok := f.store.(store.ArtifactBuildPackStore)
	require.True(t, ok)
	_, _, err := packStore.InstallArtifactBuildPack(context.Background(), &store.ArtifactBuildPackVersion{
		ID:                  uuid.NewString(),
		ScopeKey:            store.ArtifactBuildPackScopeHub,
		PackID:              parsed.Manifest.ID,
		Version:             parsed.Manifest.Version,
		Title:               parsed.Manifest.Title,
		Kind:                string(parsed.Manifest.Kind),
		Entry:               parsed.Manifest.Entry,
		Digest:              parsed.Digest,
		CanonicalDescriptor: string(parsed.CanonicalManifest),
		ArchiveBytes:        archive,
		InstalledBy:         f.alice.ID,
	})
	require.NoError(t, err)

	decisions := f.captureDecisions(t)
	f.srv.authzService.DecisionAuditSampleRate = 0
	t.Cleanup(func() { f.srv.authzService.DecisionAuditSampleRate = 1.0 })

	grant := f.adtIssueGrant(t, map[string]string{"kind": "hub"}, "project:read")
	cred := f.delegated(t, grant.ID)

	doDelegatedGet := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+cred.Token)
		rec := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 1. Allowed list call -> 200, exactly 1 delegated allow record, no reason leak.
	decisions.reset()
	listPath := "/api/v1/projects/" + f.proj.ID + "/artifact-build-packs"
	rec := doDelegatedGet(listPath)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var allows []*store.DecisionAuditRecord
	for _, r := range decisions.delegated() {
		if r.Result == "allow" {
			allows = append(allows, r)
		}
	}
	require.Len(t, allows, 1, "one record for delegated artifact build-pack list")
	assert.Equal(t, "agent_delegation:"+grant.ID, allows[0].MatchedGrant)
	assert.Equal(t, f.agentA.ID, allows[0].PrincipalID)
	assert.NotContains(t, rec.Body.String(), "agent delegation")

	// 2. Allowed source download call -> 200, exactly 1 delegated allow record, no reason leak.
	decisions.reset()
	sourcePath := "/api/v1/projects/" + f.proj.ID + "/artifact-build-packs/hub/deleg-pack/1.0.0/source"
	rec = doDelegatedGet(sourcePath)
	require.Equal(t, http.StatusOK, rec.Code)
	allows = nil
	for _, r := range decisions.delegated() {
		if r.Result == "allow" {
			allows = append(allows, r)
		}
	}
	require.Len(t, allows, 1, "one record for delegated artifact build-pack source")
	assert.Equal(t, "agent_delegation:"+grant.ID, allows[0].MatchedGrant)
	assert.Equal(t, f.agentA.ID, allows[0].PrincipalID)
	assert.NotContains(t, rec.Body.String(), "agent delegation")

	// 3. Denied after revoking the underlying agent credential -> 403 on both, no reason/code leak.
	require.NoError(t, f.store.RevokeAgentCredential(context.Background(), mustExchangeAgentCredential(t, f, cred.Token), "test", "test"))
	for _, path := range []string{listPath, sourcePath} {
		rec = doDelegatedGet(path)
		require.Equal(t, http.StatusForbidden, rec.Code, "%s: %s", path, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), "agent delegation")
		assert.NotContains(t, rec.Body.String(), agentDelegationCodeAgentCredentialInvalid)
	}
}

func TestArtifactBuildPacks_ConsumerPaginationAndMembershipExpiry(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	enableArtifactBuildPacksForTest(t, srv)

	hubAdmin := &store.User{ID: uuid.NewString(), Email: "ha-pag@example.com", DisplayName: "HA", Role: store.UserRoleMember, Status: "active"}
	member := &store.User{ID: uuid.NewString(), Email: "mem-pag@example.com", DisplayName: "Mem", Role: store.UserRoleMember, Status: "active"}
	require.NoError(t, st.CreateUser(ctx, hubAdmin))
	require.NoError(t, st.CreateUser(ctx, member))
	bindHubAdminRole(t, st, hubAdmin.ID)

	projA := &store.Project{ID: uuid.NewString(), Name: "PagA", Slug: "paga-" + uuid.NewString()[:8], OwnerID: hubAdmin.ID}
	projB := &store.Project{ID: uuid.NewString(), Name: "PagB", Slug: "pagb-" + uuid.NewString()[:8], OwnerID: hubAdmin.ID}
	require.NoError(t, st.CreateProject(ctx, projA))
	require.NoError(t, st.CreateProject(ctx, projB))

	ownerRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	memberRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)

	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID: uuid.NewString(), PrincipalType: "user", PrincipalID: hubAdmin.ID,
		RoleDefinitionID: ownerRole.ID, ScopeType: store.RoleScopeProject, ScopeID: projA.ID,
	})
	require.NoError(t, err)
	future := time.Now().UTC().Add(time.Hour)
	memBindingA, err := st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID: uuid.NewString(), PrincipalType: "user", PrincipalID: member.ID,
		RoleDefinitionID: memberRole.ID, ScopeType: store.RoleScopeProject, ScopeID: projA.ID,
		ExpiresAt: &future,
	})
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID: uuid.NewString(), PrincipalType: "user", PrincipalID: member.ID,
		RoleDefinitionID: memberRole.ID, ScopeType: store.RoleScopeProject, ScopeID: projB.ID,
	})
	require.NoError(t, err)

	// Install Hub v1.0.0, Hub v2.0.0, and Project A v1.0.0.
	for _, spec := range []struct {
		url     string
		version string
		marker  string
	}{
		{"/api/v1/admin/artifact-build-packs/install", "1.0.0", "HUB-V1"},
		{"/api/v1/admin/artifact-build-packs/install", "2.0.0", "HUB-V2"},
		{"/api/v1/projects/" + projA.ID + "/admin/artifact-build-packs/install", "1.0.0", "PROJA-V1"},
	} {
		arch, parsed := buildTestReviewPackArchive(t, "review-report", spec.version, "Pag "+spec.marker, spec.marker)
		require.Equal(t, http.StatusCreated, doRawPackRequest(srv, http.MethodPost, spec.url, arch, map[string]string{
			hubpacks.HeaderPackDigest:      parsed.Digest,
			hubpacks.HeaderPackAcknowledge: "install",
		}, withInteractiveSession(hubAdmin)).Code)
	}

	// Page 1 (limit=1): Hub v2.0.0 (numeric version descending, Hub first).
	recP1 := doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projA.ID+"/artifact-build-packs?limit=1", nil, nil, withInteractiveSession(member))
	require.Equal(t, http.StatusOK, recP1.Code)
	var p1 hubpacks.ConsumerListResponse
	require.NoError(t, json.Unmarshal(recP1.Body.Bytes(), &p1))
	require.Len(t, p1.Packs, 1)
	require.Equal(t, "hub", p1.Packs[0].Scope)
	require.Equal(t, "2.0.0", p1.Packs[0].Version)
	require.NotEmpty(t, p1.NextCursor)

	// Replaying projA cursor on projB or with changed filter -> 400.
	require.Equal(t, http.StatusBadRequest, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projB.ID+"/artifact-build-packs?limit=1&cursor="+p1.NextCursor, nil, nil, withInteractiveSession(member)).Code)
	require.Equal(t, http.StatusBadRequest, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projA.ID+"/artifact-build-packs?limit=1&scope=hub&cursor="+p1.NextCursor, nil, nil, withInteractiveSession(member)).Code)

	// Page 2 (limit=1): Hub v1.0.0.
	recP2 := doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projA.ID+"/artifact-build-packs?limit=1&cursor="+p1.NextCursor, nil, nil, withInteractiveSession(member))
	require.Equal(t, http.StatusOK, recP2.Code)
	var p2 hubpacks.ConsumerListResponse
	require.NoError(t, json.Unmarshal(recP2.Body.Bytes(), &p2))
	require.Len(t, p2.Packs, 1)
	require.Equal(t, "hub", p2.Packs[0].Scope)
	require.Equal(t, "1.0.0", p2.Packs[0].Version)
	require.NotEmpty(t, p2.NextCursor)

	// Revoke member's project A binding before page 3 and before download -> 403!
	require.NoError(t, st.DeleteRoleBinding(ctx, memBindingA.ID))
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projA.ID+"/artifact-build-packs?limit=1&cursor="+p2.NextCursor, nil, nil, withInteractiveSession(member)).Code)
	require.Equal(t, http.StatusForbidden, doRawPackRequest(srv, http.MethodGet, "/api/v1/projects/"+projA.ID+"/artifact-build-packs/project/review-report/1.0.0/source", nil, nil, withInteractiveSession(member)).Code)
}
