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
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hostedguard"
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
}

type failCreateTemplateStore struct {
	store.Store
	fault *storeFaultSwitch
}

func (f *failCreateTemplateStore) CreateTemplate(ctx context.Context, tmpl *store.Template) error {
	if f.fault.Active() {
		return errors.New("injected CreateTemplate failure")
	}
	return f.Store.CreateTemplate(ctx, tmpl)
}

func TestProjectBundle_ImportRollback(t *testing.T) {
	srv, s := setupBundleTestServer(t, true)
	ctx := context.Background()

	// Build a valid bundle.
	now := time.Now().UTC()
	var buf bytes.Buffer
	digest, err := projectbundle.Write(&buf, &projectbundle.Manifest{
		Metadata: projectbundle.Metadata{
			Name:       "rollback-proj",
			ExportedAt: &now,
		},
		Templates: []projectbundle.TemplateEntry{
			{Slug: "coder", Name: "coder", Path: "templates/coder"},
		},
	}, []projectbundle.FileContent{
		{
			Path: "templates/coder/scion-agent.yaml",
			Data: []byte("harness: claude\n"),
			Mode: 0o644,
		},
	}, projectbundle.HostedLimits())
	require.NoError(t, err)

	projectsBefore, err := s.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{Limit: 100})
	require.NoError(t, err)

	_, fault := installStoreFault(t, srv, func(inner store.Store, sw *storeFaultSwitch) *failCreateTemplateStore {
		return &failCreateTemplateStore{Store: inner, fault: sw}
	})
	fault.Arm()

	rec := doMultipartImport(t, srv, projecttransfer.ImportRequest{
		Name:           "Rollback Project",
		Slug:           "rollback-project",
		ExpectedDigest: digest,
	}, buf.Bytes(), "")

	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())

	// Verify project row was rolled back cleanly (AC-F10).
	projectsAfter, err := s.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{Limit: 100})
	require.NoError(t, err)
	assert.Len(t, projectsAfter.Items, len(projectsBefore.Items), "failed import must roll back project row")

	_, err = s.GetProjectBySlug(ctx, "rollback-project")
	assert.ErrorIs(t, err, store.ErrNotFound)
}
