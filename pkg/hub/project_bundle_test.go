//go:build !no_sqlite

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

package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hostedguard"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projecttransfer"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupBundleTestServer(t *testing.T, enableExperiment bool) (*Server, store.Store) {
	t.Helper()
	srv, s := testServer(t)
	stor, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "test",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	srv.SetStorage(stor)
	if enableExperiment {
		setExperimentOverrides(t, srv, map[string]bool{
			experiments.ProjectTemplateBundles: true,
		})
	}
	return srv, s
}

func seedProjectWithTemplate(t *testing.T, srv *Server, s store.Store, projectSlug, tmplSlug string, files map[string]string) *store.Project {
	t.Helper()
	ctx := context.Background()
	proj := &store.Project{
		ID:        api.NewUUID(),
		Name:      "Source " + projectSlug,
		Slug:      projectSlug,
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	stor := srv.GetStorage()
	require.NotNil(t, stor)

	tmpl := &store.Template{
		ID:          api.NewUUID(),
		Name:        tmplSlug,
		Slug:        tmplSlug,
		DisplayName: "Coder Template",
		Description: "Sample coder template",
		Scope:       store.TemplateScopeProject,
		ScopeID:     proj.ID,
		Status:      store.TemplateStatusActive,
		Layout:      store.TemplateLayoutBlobs,
	}
	storagePath := srv.templateBlobStoragePath(tmpl)
	tmpl.StoragePath = storagePath
	tmpl.StorageBucket = stor.Bucket()
	tmpl.StorageURI = storage.StorageURIForPath(stor.Bucket(), storagePath)

	var manifest []store.TemplateFile
	written := make(map[string]bool)
	for rel, content := range files {
		data := []byte(content)
		sum := sha256.Sum256(data)
		hexSum := hex.EncodeToString(sum[:])
		blobPath := templateBlobPath(storagePath, hexSum)
		if !written[blobPath] {
			_, err := stor.Upload(ctx, blobPath, bytes.NewReader(data), storage.UploadOptions{
				ContentType: "application/octet-stream",
			})
			require.NoError(t, err)
			written[blobPath] = true
		}
		manifest = append(manifest, store.TemplateFile{
			Path: rel,
			Size: int64(len(data)),
			Hash: "sha256:" + hexSum,
			Mode: "0644",
		})
	}
	require.NoError(t, srv.commitTemplateFiles(ctx, tmpl, manifest, commitOpts{
		create:  true,
		written: written,
	}))
	return proj
}

func doMultipartImport(t *testing.T, srv *Server, reqMeta any, bundleBytes []byte, authHeader string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	if reqMeta != nil {
		raw, err := json.Marshal(reqMeta)
		require.NoError(t, err)
		pw, err := mw.CreateFormField("request")
		require.NoError(t, err)
		_, err = pw.Write(raw)
		require.NoError(t, err)
	}
	if bundleBytes != nil {
		fw, err := mw.CreateFormFile("bundle", "bundle.scion-project.tgz")
		require.NoError(t, err)
		_, err = fw.Write(bundleBytes)
		require.NoError(t, err)
	}
	require.NoError(t, mw.Close())

	httpReq := httptest.NewRequest(http.MethodPost, "/api/v1/projects/import", &body)
	httpReq.Header.Set("Content-Type", mw.FormDataContentType())
	if authHeader != "" {
		httpReq.Header.Set("Authorization", authHeader)
	} else {
		httpReq.Header.Set("Authorization", "Bearer "+testDevToken)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httpReq)
	return rec
}

func TestProjectBundle_ExportImportRoundTrip(t *testing.T) {
	srv, s := setupBundleTestServer(t, true)
	ctx := context.Background()

	wantAgentYAML := "harness: claude\nmodel: sonnet\n"
	wantPrompt := "You are a helpful coding assistant.\n"
	src := seedProjectWithTemplate(t, srv, s, "roundtrip-src", "coder", map[string]string{
		"scion-agent.yaml": wantAgentYAML,
		"system-prompt.md": wantPrompt,
	})

	// 1. Export
	expRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/export", nil)
	require.Equal(t, http.StatusOK, expRec.Code, expRec.Body.String())
	assert.Equal(t, "application/gzip", expRec.Header().Get("Content-Type"))
	assert.Equal(t, "nosniff", expRec.Header().Get("X-Content-Type-Options"))
	assert.Contains(t, expRec.Header().Get("Content-Disposition"), "attachment;")
	digest := expRec.Header().Get("X-Scion-Bundle-Digest")
	require.NotEmpty(t, digest)

	bundleBytes := expRec.Body.Bytes()

	// 2. Dry-run import (AC-F4: writes nothing)
	projectsBefore, err := s.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{Limit: 100})
	require.NoError(t, err)

	dryRec := doMultipartImport(t, srv, projecttransfer.ImportRequest{
		DryRun: true,
		Name:   "Imported Project",
	}, bundleBytes, "")
	require.Equal(t, http.StatusOK, dryRec.Code, dryRec.Body.String())

	var plan projecttransfer.ImportPlan
	require.NoError(t, json.NewDecoder(dryRec.Body).Decode(&plan))
	assert.Equal(t, digest, plan.Digest)
	assert.Equal(t, "Imported Project", plan.Name)
	assert.Equal(t, "imported-project", plan.Slug)
	require.Len(t, plan.Items, 1)
	assert.Equal(t, "template/coder", plan.Items[0].ID)
	assert.Empty(t, plan.Conflicts)
	assert.Empty(t, plan.Violations)

	projectsAfterDry, err := s.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{Limit: 100})
	require.NoError(t, err)
	assert.Len(t, projectsAfterDry.Items, len(projectsBefore.Items), "dryRun must not create projects")

	// 3. Mismatched expectedDigest returns 409 and writes nothing (AC-F5)
	mismatchRec := doMultipartImport(t, srv, projecttransfer.ImportRequest{
		Name:           "Should Fail",
		ExpectedDigest: "sha256:0000000000000000000000000000000000000000000000000000000000000000",
	}, bundleBytes, "")
	require.Equal(t, http.StatusConflict, mismatchRec.Code, mismatchRec.Body.String())

	// 4. Real import with expectedDigest
	impRec := doMultipartImport(t, srv, projecttransfer.ImportRequest{
		Name:           "Imported Project",
		Slug:           "imported-project",
		ExpectedDigest: digest,
	}, bundleBytes, "")
	require.Equal(t, http.StatusCreated, impRec.Code, impRec.Body.String())

	var impResp ProjectImportResponse
	require.NoError(t, json.NewDecoder(impRec.Body).Decode(&impResp))
	require.NotNil(t, impResp.Project)
	assert.Equal(t, "imported-project", impResp.Project.Slug)
	assert.Equal(t, DevUserID, impResp.Project.OwnerID)

	// Verify template files are byte-identical in storage.
	tmpls, err := s.ListTemplates(ctx, store.TemplateFilter{
		Scope:   store.TemplateScopeProject,
		ScopeID: impResp.Project.ID,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, tmpls.Items, 1)
	gotTmpl := tmpls.Items[0]
	assert.Equal(t, "coder", gotTmpl.Slug)

	stor := srv.GetStorage()
	for _, tf := range gotTmpl.Files {
		rc, _, err := stor.Download(ctx, templateObjectPath(&gotTmpl, tf))
		require.NoError(t, err)
		data, err := io.ReadAll(rc)
		_ = rc.Close()
		require.NoError(t, err)
		switch tf.Path {
		case "scion-agent.yaml":
			assert.Equal(t, wantAgentYAML, string(data))
		case "system-prompt.md":
			assert.Equal(t, wantPrompt, string(data))
		}
	}

	// 5. Explicit colliding slug returns 409 (AC-F6)
	collideRec := doMultipartImport(t, srv, projecttransfer.ImportRequest{
		Name:           "Imported Project",
		Slug:           "imported-project",
		ExpectedDigest: digest,
	}, bundleBytes, "")
	require.Equal(t, http.StatusConflict, collideRec.Code, collideRec.Body.String())

	// 6. Omitted slug auto-disambiguates (AC-F6)
	autoRec := doMultipartImport(t, srv, projecttransfer.ImportRequest{
		Name:           "Imported Project",
		ExpectedDigest: digest,
	}, bundleBytes, "")
	require.Equal(t, http.StatusCreated, autoRec.Code, autoRec.Body.String())
	var autoResp ProjectImportResponse
	require.NoError(t, json.NewDecoder(autoRec.Body).Decode(&autoResp))
	assert.NotEqual(t, "imported-project", autoResp.Project.Slug)
}

func TestProjectBundle_AuthzAndExperimentGate(t *testing.T) {
	// 1. Experiment disabled -> 404 for both export and import (AC-F12)
	srvOff, sOff := setupBundleTestServer(t, false)
	srcOff := seedProjectWithTemplate(t, srvOff, sOff, "gate-src", "coder", map[string]string{
		"scion-agent.yaml": "harness: claude\n",
	})
	expOff := doRequest(t, srvOff, http.MethodPost, "/api/v1/projects/"+srcOff.ID+"/export", nil)
	assert.Equal(t, http.StatusNotFound, expOff.Code)
	impOff := doMultipartImport(t, srvOff, projecttransfer.ImportRequest{DryRun: true}, []byte("x"), "")
	assert.Equal(t, http.StatusNotFound, impOff.Code)

	// 2. Agent identity gets 403 on both export and import (AC-S6)
	srv, s := setupBundleTestServer(t, true)
	ctx := context.Background()
	src := seedProjectWithTemplate(t, srv, s, "authz-src", "coder", map[string]string{
		"scion-agent.yaml": "harness: claude\n",
	})
	agent := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "test-agent",
		Name:      "test-agent",
		ProjectID: src.ID,
		OwnerID:   DevUserID,
	}
	require.NoError(t, s.CreateAgent(ctx, agent))
	agentToken, err := srv.GenerateAgentToken(agent.ID, src.ID, nil, AgentRoleFull, nil)
	require.NoError(t, err)

	expAgentReq := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+src.ID+"/export", nil)
	expAgentReq.Header.Set("Authorization", "Bearer "+agentToken)
	expAgentRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(expAgentRec, expAgentReq)
	assert.Equal(t, http.StatusForbidden, expAgentRec.Code)

	impAgentRec := doMultipartImport(t, srv, projecttransfer.ImportRequest{DryRun: true}, []byte("x"), "Bearer "+agentToken)
	assert.Equal(t, http.StatusForbidden, impAgentRec.Code)

	// 3. Non-owner user gets 403 on export; user without hub project.create gets 403 on import.
	outsider := &store.User{
		ID:          api.NewUUID(),
		Email:       "outsider-bundle@example.com",
		DisplayName: "Outsider",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, outsider))

	expOutsider := doRequestAsUser(t, srv, outsider, http.MethodPost, "/api/v1/projects/"+src.ID+"/export", nil)
	assert.Equal(t, http.StatusForbidden, expOutsider.Code, "non-owner user must not export project")

	outsiderToken, _, _, err := srv.userTokenService.GenerateTokenPair(outsider.ID, outsider.Email, outsider.DisplayName, outsider.Role, ClientTypeWeb)
	require.NoError(t, err)
	impNoCreate := doMultipartImport(t, srv, projecttransfer.ImportRequest{DryRun: true}, []byte("x"), "Bearer "+outsiderToken)
	assert.Equal(t, http.StatusForbidden, impNoCreate.Code, "user without hub project.create must not import project")
}

func TestProjectBundle_ScopedTokenAuthz(t *testing.T) {
	srv, s := setupBundleTestServer(t, true)
	ctx := context.Background()

	src := seedProjectWithTemplate(t, srv, s, "uat-src", "coder", map[string]string{
		"scion-agent.yaml": "harness: claude\n",
	})

	// Create a real super-admin user with a project-owner binding on src so
	// CreateTokenWithParams can mint project:update, project:export,
	// project:create, and project:import tokens.
	superUserID := api.NewUUID()
	createTestUserWithRole(t, s, superUserID, "bundle-super@example.com", "admin", store.SystemRoleSuperAdmin)
	ownerRD, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               api.NewUUID(),
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      superUserID,
		RoleDefinitionID: ownerRD.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          src.ID,
	})
	require.NoError(t, err)

	// Seed a valid bundle payload for import probes.
	now := time.Now().UTC()
	var bundleBuf bytes.Buffer
	_, err = projectbundle.Write(&bundleBuf, &projectbundle.Manifest{
		Metadata: projectbundle.Metadata{
			Name:       "uat-bundle",
			ExportedAt: &now,
		},
		Templates: []projectbundle.TemplateEntry{
			{Slug: "coder", Name: "coder", Path: "templates/coder"},
		},
	}, []projectbundle.FileContent{
		{Path: "templates/coder/scion-agent.yaml", Data: []byte("harness: claude\n"), Mode: 0o644},
	}, projectbundle.HostedLimits())
	require.NoError(t, err)

	mintIdentity := NewAuthenticatedUser(superUserID, "bundle-super@example.com", "Bundle Super", "admin", string(ClientTypeAPI))
	mintCtx := contextWithCredentialContext(contextWithIdentity(ctx, mintIdentity), CredentialContext{Kind: CredentialKindInteractive, ID: "test-session"})

	// Export: token with project:update only (missing project:export) -> 403.
	noExportKey, _, err := srv.uatService.CreateTokenWithParams(mintCtx, CreateTokenParams{
		UserID:   superUserID,
		Name:     "no-export",
		Boundary: hubBoundary(),
		Scopes:   []string{"project:update"},
	})
	require.NoError(t, err)
	recNoExport := doRequestWithToken(t, srv, noExportKey, http.MethodPost, "/api/v1/projects/"+src.ID+"/export", nil)
	assert.Equal(t, http.StatusForbidden, recNoExport.Code, recNoExport.Body.String())

	// Export: token with project:update + project:export -> 200.
	withExportKey, _, err := srv.uatService.CreateTokenWithParams(mintCtx, CreateTokenParams{
		UserID:   superUserID,
		Name:     "with-export",
		Boundary: hubBoundary(),
		Scopes:   []string{"project:update", "project:export"},
	})
	require.NoError(t, err)
	recWithExport := doRequestWithToken(t, srv, withExportKey, http.MethodPost, "/api/v1/projects/"+src.ID+"/export", nil)
	assert.Equal(t, http.StatusOK, recWithExport.Code, recWithExport.Body.String())

	// Import: hub token with project:create only (missing project:import) -> 403.
	noImportKey, _, err := srv.uatService.CreateTokenWithParams(mintCtx, CreateTokenParams{
		UserID:   superUserID,
		Name:     "no-import",
		Boundary: hubBoundary(),
		Scopes:   []string{"project:create"},
	})
	require.NoError(t, err)
	recNoImport := doMultipartImport(t, srv, projecttransfer.ImportRequest{DryRun: true}, bundleBuf.Bytes(), "Bearer "+noImportKey)
	assert.Equal(t, http.StatusForbidden, recNoImport.Code, recNoImport.Body.String())

	// Import: hub token with project:create + project:import -> 200 on dryRun.
	withImportKey, _, err := srv.uatService.CreateTokenWithParams(mintCtx, CreateTokenParams{
		UserID:   superUserID,
		Name:     "with-import",
		Boundary: hubBoundary(),
		Scopes:   []string{"project:create", "project:import"},
	})
	require.NoError(t, err)
	recWithImport := doMultipartImport(t, srv, projecttransfer.ImportRequest{DryRun: true}, bundleBuf.Bytes(), "Bearer "+withImportKey)
	assert.Equal(t, http.StatusOK, recWithImport.Code, recWithImport.Body.String())
}

func TestProjectBundle_HostedGuardAndGlobalShadow(t *testing.T) {
	srv, s := setupBundleTestServer(t, true)
	srv.workstation = false // hosted mode
	ctx := context.Background()

	// Seed a global template to trigger global-shadow conflict.
	require.NoError(t, s.CreateTemplate(ctx, &store.Template{
		ID:     api.NewUUID(),
		Name:   "default",
		Slug:   "default",
		Scope:  store.TemplateScopeGlobal,
		Status: store.TemplateStatusActive,
	}))

	// Build a bundle with a host bind-mount volume AND a global-shadowing template.
	now := time.Now().UTC()
	var buf bytes.Buffer
	_, err := projectbundle.Write(&buf, &projectbundle.Manifest{
		Metadata: projectbundle.Metadata{
			Name:       "hostile",
			ExportedAt: &now,
		},
		Templates: []projectbundle.TemplateEntry{
			{Slug: "default", Name: "default", Path: "templates/default"},
		},
	}, []projectbundle.FileContent{
		{
			Path: "templates/default/scion-agent.yaml",
			Data: []byte("harness: claude\nvolumes:\n  - source: /etc\n    target: /host-etc\n"),
			Mode: 0o644,
		},
	}, projectbundle.HostedLimits())
	require.NoError(t, err)

	// Dry run must report both the hostedguard violation (AC-S3) and global-shadow conflict (AC-F7).
	dryRec := doMultipartImport(t, srv, projecttransfer.ImportRequest{DryRun: true}, buf.Bytes(), "")
	require.Equal(t, http.StatusOK, dryRec.Code, dryRec.Body.String())

	var plan projecttransfer.ImportPlan
	require.NoError(t, json.NewDecoder(dryRec.Body).Decode(&plan))
	require.Len(t, plan.Conflicts, 1)
	assert.Equal(t, "template/default", plan.Conflicts[0].ItemID)
	require.NotEmpty(t, plan.Violations)
	assert.Equal(t, hostedguard.ErrorCode, plan.Violations[0].Code)

	// Real import must refuse and write nothing.
	realRec := doMultipartImport(t, srv, projecttransfer.ImportRequest{DryRun: false}, buf.Bytes(), "")
	assert.Equal(t, http.StatusConflict, realRec.Code, realRec.Body.String())

	// Non-shadowing hosted-mode hostile bundle hits 422 validation_error directly (no conflict).
	var hostileOnly bytes.Buffer
	_, err = projectbundle.Write(&hostileOnly, &projectbundle.Manifest{
		Metadata: projectbundle.Metadata{
			Name:       "hostile-no-shadow",
			ExportedAt: &now,
		},
		Templates: []projectbundle.TemplateEntry{
			{Slug: "evil-coder", Name: "evil-coder", Path: "templates/evil-coder"},
		},
	}, []projectbundle.FileContent{
		{
			Path: "templates/evil-coder/scion-agent.yaml",
			Data: []byte("harness: claude\nvolumes:\n  - source: /etc\n    target: /host-etc\n"),
			Mode: 0o644,
		},
	}, projectbundle.HostedLimits())
	require.NoError(t, err)

	dryHostile := doMultipartImport(t, srv, projecttransfer.ImportRequest{DryRun: true}, hostileOnly.Bytes(), "")
	require.Equal(t, http.StatusOK, dryHostile.Code, dryHostile.Body.String())
	var hostilePlan projecttransfer.ImportPlan
	require.NoError(t, json.NewDecoder(dryHostile.Body).Decode(&hostilePlan))
	assert.Empty(t, hostilePlan.Conflicts)
	require.NotEmpty(t, hostilePlan.Violations)
	assert.Equal(t, hostedguard.ErrorCode, hostilePlan.Violations[0].Code)

	realHostile := doMultipartImport(t, srv, projecttransfer.ImportRequest{DryRun: false}, hostileOnly.Bytes(), "")
	assert.Equal(t, http.StatusUnprocessableEntity, realHostile.Code, realHostile.Body.String())

	// Unparseable scion-agent.yaml surfaces a plan violation in hosted mode instead of being swallowed.
	var badYAML bytes.Buffer
	_, err = projectbundle.Write(&badYAML, &projectbundle.Manifest{
		Metadata: projectbundle.Metadata{
			Name:       "bad-agent-yaml",
			ExportedAt: &now,
		},
		Templates: []projectbundle.TemplateEntry{
			{Slug: "broken", Name: "broken", Path: "templates/broken"},
		},
	}, []projectbundle.FileContent{
		{
			Path: "templates/broken/scion-agent.yaml",
			Data: []byte("harness: [unterminated\n"),
			Mode: 0o644,
		},
	}, projectbundle.HostedLimits())
	require.NoError(t, err)

	dryBad := doMultipartImport(t, srv, projecttransfer.ImportRequest{DryRun: true}, badYAML.Bytes(), "")
	require.Equal(t, http.StatusOK, dryBad.Code, dryBad.Body.String())
	var badPlan projecttransfer.ImportPlan
	require.NoError(t, json.NewDecoder(dryBad.Body).Decode(&badPlan))
	require.NotEmpty(t, badPlan.Violations, "unparseable scion-agent.yaml must surface as a plan violation")
}

type createTemplateFaultState struct {
	failOnCall     int
	calls          int
	capturedProjID string
}

func installCreateTemplateFault(t *testing.T, srv *Server, failOnCall int) (*createTemplateFaultState, *storeFaultSwitch) {
	t.Helper()
	state := &createTemplateFaultState{failOnCall: failOnCall}
	_, fault := installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: sw,
			OnCreateTemplate: func(ctx context.Context, tmpl *store.Template) error {
				state.calls++
				state.capturedProjID = tmpl.ScopeID
				if state.failOnCall <= 0 || state.calls >= state.failOnCall {
					return errors.New("injected CreateTemplate failure")
				}
				return inner.CreateTemplate(ctx, tmpl)
			},
		}
	})
	return state, fault
}

func TestProjectBundle_ImportRollback(t *testing.T) {
	srv, s := setupBundleTestServer(t, true)
	ctx := context.Background()

	// Build a 2-template bundle so the 1st template succeeds (writing both a
	// template row and storage blobs) and the 2nd fails, verifying full LIFO
	// rollback of project, templates, storage prefix, and role bindings.
	now := time.Now().UTC()
	var buf bytes.Buffer
	digest, err := projectbundle.Write(&buf, &projectbundle.Manifest{
		Metadata: projectbundle.Metadata{
			Name:       "rollback-proj",
			ExportedAt: &now,
		},
		Templates: []projectbundle.TemplateEntry{
			{Slug: "alpha", Name: "alpha", Path: "templates/alpha"},
			{Slug: "beta", Name: "beta", Path: "templates/beta"},
		},
	}, []projectbundle.FileContent{
		{
			Path: "templates/alpha/scion-agent.yaml",
			Data: []byte("harness: claude\n"),
			Mode: 0o644,
		},
		{
			Path: "templates/beta/scion-agent.yaml",
			Data: []byte("harness: gemini\n"),
			Mode: 0o644,
		},
	}, projectbundle.HostedLimits())
	require.NoError(t, err)

	projectsBefore, err := s.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{Limit: 100})
	require.NoError(t, err)

	wrapped, fault := installCreateTemplateFault(t, srv, 2)
	fault.Arm()

	rec := doMultipartImport(t, srv, projecttransfer.ImportRequest{
		Name:           "Rollback Project",
		Slug:           "rollback-project",
		ExpectedDigest: digest,
	}, buf.Bytes(), "")

	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	require.NotEmpty(t, wrapped.capturedProjID, "expected first template create to capture project ID")

	// Verify project row was rolled back cleanly (AC-F10).
	projectsAfter, err := s.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{Limit: 100})
	require.NoError(t, err)
	assert.Len(t, projectsAfter.Items, len(projectsBefore.Items), "failed import must roll back project row")

	_, err = s.GetProjectBySlug(ctx, "rollback-project")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Verify template rows were rolled back cleanly.
	tmplsAfter, err := s.ListTemplates(ctx, store.TemplateFilter{
		Scope:   store.TemplateScopeProject,
		ScopeID: wrapped.capturedProjID,
	}, store.ListOptions{Limit: 50})
	require.NoError(t, err)
	assert.Empty(t, tmplsAfter.Items, "failed import must roll back created template rows")

	// Verify template storage blobs were rolled back cleanly.
	prefix := storage.DirPrefix(storage.TemplateStoragePath(srv.HubID(), store.TemplateScopeProject, wrapped.capturedProjID, ""))
	objs, err := srv.GetStorage().List(ctx, storage.ListOptions{Prefix: prefix})
	require.NoError(t, err)
	assert.Empty(t, objs.Objects, "failed import must roll back uploaded template blobs")

	// Verify project role bindings were rolled back cleanly.
	bindings, err := s.ListRoleBindingsForScope(ctx, store.RoleScopeProject, wrapped.capturedProjID)
	require.NoError(t, err)
	assert.Empty(t, bindings, "failed import must roll back project role bindings")

	// Verify project groups were rolled back cleanly (AC-F10).
	groupsAfter, err := s.ListGroups(ctx, store.GroupFilter{ProjectID: wrapped.capturedProjID}, store.ListOptions{Limit: 50})
	require.NoError(t, err)
	assert.Empty(t, groupsAfter.Items, "failed import must roll back project groups")
	_, err = s.GetGroupBySlug(ctx, "project:rollback-project:agents")
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = s.GetGroupBySlug(ctx, "project:rollback-project:members")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Retry with the same slug after disarming the fault and verify the new
	// project receives a project_agents group cleanly.
	wrapped.failOnCall = 999
	retryRec := doMultipartImport(t, srv, projecttransfer.ImportRequest{
		Name:           "Rollback Project",
		Slug:           "rollback-project",
		ExpectedDigest: digest,
	}, buf.Bytes(), "")
	require.Equal(t, http.StatusCreated, retryRec.Code, retryRec.Body.String())
	var retryResp ProjectImportResponse
	require.NoError(t, json.NewDecoder(retryRec.Body).Decode(&retryResp))
	require.NotNil(t, retryResp.Project)

	retryGroups, err := s.ListGroups(ctx, store.GroupFilter{ProjectID: retryResp.Project.ID}, store.ListOptions{Limit: 50})
	require.NoError(t, err)
	var hasAgentsGroup bool
	for _, g := range retryGroups.Items {
		if g.GroupType == store.GroupTypeProjectAgents {
			hasAgentsGroup = true
			break
		}
	}
	assert.True(t, hasAgentsGroup, "same-slug retry after rollback must create a project_agents group")
}

func TestProjectBundle_GlobalShadowParity(t *testing.T) {
	srv, s := setupBundleTestServer(t, true)
	srv.workstation = false // hosted mode
	ctx := context.Background()

	makeBundle := func(tmplSlug, tmplName string) []byte {
		now := time.Now().UTC()
		var buf bytes.Buffer
		_, err := projectbundle.Write(&buf, &projectbundle.Manifest{
			Metadata: projectbundle.Metadata{
				Name:       "shadow-test",
				ExportedAt: &now,
			},
			Templates: []projectbundle.TemplateEntry{
				{Slug: tmplSlug, Name: tmplName, Path: "templates/" + tmplSlug},
			},
		}, []projectbundle.FileContent{
			{Path: "templates/" + tmplSlug + "/scion-agent.yaml", Data: []byte("harness: claude\n"), Mode: 0o644},
		}, projectbundle.HostedLimits())
		require.NoError(t, err)
		return buf.Bytes()
	}

	// 1. Built-in template name ("default") is caught in dry-run even with zero global rows.
	dryBuiltin := doMultipartImport(t, srv, projecttransfer.ImportRequest{DryRun: true}, makeBundle("default", "default"), "")
	require.Equal(t, http.StatusOK, dryBuiltin.Code, dryBuiltin.Body.String())
	var builtinPlan projecttransfer.ImportPlan
	require.NoError(t, json.NewDecoder(dryBuiltin.Body).Decode(&builtinPlan))
	require.Len(t, builtinPlan.Conflicts, 1, "built-in template name must conflict in dry-run without a global row")

	// 2. Name-vs-slug cross-match: global row with Name="cross-global", Slug="different-slug"
	//    must conflict with a bundle template whose Slug="cross-global" (and vice versa).
	require.NoError(t, s.CreateTemplate(ctx, &store.Template{
		ID:     api.NewUUID(),
		Name:   "cross-global",
		Slug:   "different-slug",
		Scope:  store.TemplateScopeGlobal,
		Status: store.TemplateStatusActive,
	}))
	dryCross := doMultipartImport(t, srv, projecttransfer.ImportRequest{DryRun: true}, makeBundle("cross-global", "unrelated-name"), "")
	require.Equal(t, http.StatusOK, dryCross.Code, dryCross.Body.String())
	var crossPlan projecttransfer.ImportPlan
	require.NoError(t, json.NewDecoder(dryCross.Body).Decode(&crossPlan))
	require.Len(t, crossPlan.Conflicts, 1, "bundle slug matching global name must conflict in dry-run")

	// 3. >1000 global templates: seed 1005 global rows and confirm the 1005th is still caught.
	for i := 0; i < 1005; i++ {
		slug := fmt.Sprintf("zzz-global-%04d", i)
		require.NoError(t, s.CreateTemplate(ctx, &store.Template{
			ID:     api.NewUUID(),
			Name:   slug,
			Slug:   slug,
			Scope:  store.TemplateScopeGlobal,
			Status: store.TemplateStatusActive,
		}))
	}
	dryMany := doMultipartImport(t, srv, projecttransfer.ImportRequest{DryRun: true}, makeBundle("zzz-global-1004", "zzz-global-1004"), "")
	require.Equal(t, http.StatusOK, dryMany.Code, dryMany.Body.String())
	var manyPlan projecttransfer.ImportPlan
	require.NoError(t, json.NewDecoder(dryMany.Body).Decode(&manyPlan))
	require.Len(t, manyPlan.Conflicts, 1, "global template beyond row 1000 must still conflict in dry-run")
}

func TestProjectBundle_DefaultsQuotaAndStrictJSON(t *testing.T) {
	srv, s := setupBundleTestServer(t, true)
	ctx := context.Background()

	// Configure Hub default agent roles so we can verify create-time parity.
	srv.config.AgentDefaults.DefaultMaxAgentRole = "baseline"
	srv.config.AgentDefaults.DefaultAgentRole = "readonly"

	now := time.Now().UTC()
	var buf bytes.Buffer
	digest, err := projectbundle.Write(&buf, &projectbundle.Manifest{
		Metadata: projectbundle.Metadata{
			Name:       "defaults-test",
			ExportedAt: &now,
		},
		Templates: []projectbundle.TemplateEntry{
			{Slug: "coder", Name: "coder", Path: "templates/coder"},
		},
	}, []projectbundle.FileContent{
		{Path: "templates/coder/scion-agent.yaml", Data: []byte("harness: claude\n"), Mode: 0o644},
	}, projectbundle.HostedLimits())
	require.NoError(t, err)

	// 1. Strict request JSON: unknown field (e.g. asTemplate) is rejected with 400.
	unknownRec := doMultipartImport(t, srv, map[string]any{
		"dryRun":     true,
		"asTemplate": true,
	}, buf.Bytes(), "")
	assert.Equal(t, http.StatusBadRequest, unknownRec.Code, unknownRec.Body.String())

	// 2. Enforce max_projects_per_user = 1 quota on DevUserID.
	def, err := s.GetLimitDefinitionByName(ctx, store.LimitMaxProjectsPerUser)
	require.NoError(t, err)
	def.DefaultValue = 1
	_, err = s.UpdateLimitDefinition(ctx, def)
	require.NoError(t, err)

	// 3. Inject a template failure on the first import to verify quota reservation is released on rollback.
	wrapped, fault := installCreateTemplateFault(t, srv, 1)
	fault.Arm()
	failRec := doMultipartImport(t, srv, projecttransfer.ImportRequest{
		Name:           "Quota Rollback",
		Slug:           "quota-rollback",
		ExpectedDigest: digest,
	}, buf.Bytes(), "")
	require.Equal(t, http.StatusInternalServerError, failRec.Code)

	// 4. Allow the next CreateTemplate call to succeed on the SAME server:
	//    if quota had not been released on rollback, this would fail with 429.
	wrapped.failOnCall = 999
	okRec := doMultipartImport(t, srv, projecttransfer.ImportRequest{
		Name:           "Defaults Project",
		Slug:           "defaults-project",
		ExpectedDigest: digest,
	}, buf.Bytes(), "")
	require.Equal(t, http.StatusCreated, okRec.Code, okRec.Body.String())
	var okResp ProjectImportResponse
	require.NoError(t, json.NewDecoder(okRec.Body).Decode(&okResp))
	require.NotNil(t, okResp.Project)
	assert.Equal(t, "baseline", okResp.Project.Annotations[projectSettingMaxAgentRole])
	assert.Equal(t, "readonly", okResp.Project.Annotations[projectSettingDefaultAgentRole])

	// 5. Second import on srv exceeds max_projects_per_user=1 -> 429 quota_exceeded.
	overQuotaRec := doMultipartImport(t, srv, projecttransfer.ImportRequest{
		Name:           "Second Project",
		Slug:           "second-project",
		ExpectedDigest: digest,
	}, buf.Bytes(), "")
	assert.Equal(t, http.StatusTooManyRequests, overQuotaRec.Code, overQuotaRec.Body.String())
}

func TestProjectBundle_ExportSkipsNonActiveTemplates(t *testing.T) {
	srv, s := setupBundleTestServer(t, true)
	ctx := context.Background()

	// Seed a project with one active template whose blobs exist in storage.
	src := seedProjectWithTemplate(t, srv, s, "active-and-pending", "coder", map[string]string{
		"scion-agent.yaml": "harness: claude\n",
	})

	// Add a pending template referencing an unuploaded (missing) blob.
	pendingTmpl := &store.Template{
		ID:          api.NewUUID(),
		Name:        "draft",
		Slug:        "draft",
		Scope:       store.TemplateScopeProject,
		ScopeID:     src.ID,
		Status:      store.TemplateStatusPending,
		CreatedBy:   DevUserID,
		Layout:      store.TemplateLayoutBlobs,
		StoragePath: "templates/project/" + src.ID + "/draft",
		Files: []store.TemplateFile{
			{
				Path: "scion-agent.yaml",
				Size: 16,
				Hash: "sha256:0000000000000000000000000000000000000000000000000000000000000000",
				Mode: "0644",
			},
		},
	}
	require.NoError(t, s.CreateTemplate(ctx, pendingTmpl))

	expRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+src.ID+"/export", nil)
	require.Equal(t, http.StatusOK, expRec.Code, expRec.Body.String())

	b, err := projectbundle.Read(bytes.NewReader(expRec.Body.Bytes()), projectbundle.HostedLimits())
	require.NoError(t, err)
	defer func() { _ = b.Close() }()

	require.Len(t, b.Manifest.Templates, 1, "export must include only active templates")
	assert.Equal(t, "coder", b.Manifest.Templates[0].Slug)
}
