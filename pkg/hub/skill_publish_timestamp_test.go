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
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// doSkillTimestampMultipart builds and sends a multipart skill version upload
// request authenticated as user. Local to this test file so it stays
// independent of other sharded test files.
func doSkillTimestampMultipart(
	t *testing.T,
	srv *Server,
	user *store.User,
	path string,
	version string,
	files map[string][]byte,
) *httptest.ResponseRecorder {
	t.Helper()

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	require.NoError(t, writer.WriteField("version", version))
	for name, content := range files {
		part, err := writer.CreateFormFile("file", name)
		require.NoError(t, err)
		_, err = part.Write(content)
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())

	token, _, _, err := srv.userTokenService.GenerateTokenPair(
		user.ID, user.Email, user.DisplayName, user.Role, ClientTypeWeb,
	)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, path, &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// setupSkillTimestampTest creates a server with local storage, a skill created
// by alice (UpdatedBy == alice.ID), and a second authorized project owner
// (editor) so tests can verify UpdatedBy changes to the publishing actor.
func setupSkillTimestampTest(t *testing.T) (srv *Server, s store.Store, alice, editor *store.User, skill *store.Skill) {
	t.Helper()
	srv, s, alice, _, project := setupSkillAuthzTest(t)
	ctx := context.Background()

	stor, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "test-bucket",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	srv.SetStorage(stor)

	editor = createNamedTestUser(t, s, "skill-editor", store.UserRoleMember)
	ensureHubMembership(ctx, s, editor.ID)
	createTestUserWithProjectRole(t, s, editor.ID, editor.Email, project.ID, store.ProjectRoleOwner)

	// Create the skill through the HTTP handler so CreatedBy/UpdatedBy are set
	// identically to production.
	rec := doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/skills", CreateSkillRequest{
		Name:    "ts-skill-" + api.NewUUID()[:8],
		Scope:   store.SkillScopeProject,
		ScopeID: project.ID,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created CreateSkillResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))
	require.NotNil(t, created.Skill)
	require.Equal(t, alice.ID, created.Skill.UpdatedBy)

	return srv, s, alice, editor, created.Skill
}

// TestSkillPublish_MultipartUpdatesParentTimestamp verifies that publishing a
// new skill version via multipart upload advances the parent skill's Updated
// timestamp and records the publishing actor in UpdatedBy.
func TestSkillPublish_MultipartUpdatesParentTimestamp(t *testing.T) {
	srv, s, alice, editor, skill := setupSkillTimestampTest(t)
	ctx := context.Background()

	before, err := s.GetSkill(ctx, skill.ID)
	require.NoError(t, err)
	require.Equal(t, alice.ID, before.UpdatedBy)

	time.Sleep(5 * time.Millisecond)

	rec := doSkillTimestampMultipart(t, srv, editor,
		"/api/v1/skills/"+skill.ID+"/versions",
		"1.0.0",
		map[string][]byte{"SKILL.md": []byte("---\nname: ts\n---\n# v1")},
	)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	after, err := s.GetSkill(ctx, skill.ID)
	require.NoError(t, err)
	assert.True(t, after.Updated.After(before.Updated),
		"expected parent skill Updated (%v) to advance past %v", after.Updated, before.Updated)
	assert.Equal(t, editor.ID, after.UpdatedBy,
		"expected parent skill UpdatedBy to be the publishing actor")
}

// TestSkillPublish_FinalizeUpdatesParentTimestamp verifies that the two-phase
// publish flow leaves parent Updated/UpdatedBy untouched on draft creation and
// updates both when handleSkillFinalize transitions the version to published.
func TestSkillPublish_FinalizeUpdatesParentTimestamp(t *testing.T) {
	srv, s, alice, editor, skill := setupSkillTimestampTest(t)
	ctx := context.Background()

	before, err := s.GetSkill(ctx, skill.ID)
	require.NoError(t, err)
	require.Equal(t, alice.ID, before.UpdatedBy)

	skillContent := []byte("---\nname: ts\n---\n# v1 finalize")
	uploadReqs := []FileUploadRequest{{Path: "SKILL.md", Size: int64(len(skillContent))}}
	manifest := []store.TemplateFile{{Path: "SKILL.md", Size: int64(len(skillContent)), Hash: sha256Hex(skillContent)}}

	time.Sleep(5 * time.Millisecond)

	// Phase 1: create draft version. Must not bump parent Updated/UpdatedBy.
	rec := doRequestAsUser(t, srv, editor, http.MethodPost, "/api/v1/skills/"+skill.ID+"/versions",
		PublishVersionRequest{Version: "1.0.0", Files: uploadReqs})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var pub PublishVersionResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&pub))
	require.Len(t, pub.UploadURLs, 1)

	afterDraft, err := s.GetSkill(ctx, skill.ID)
	require.NoError(t, err)
	assert.True(t, afterDraft.Updated.Equal(before.Updated),
		"draft creation must not advance parent Updated: got %v, want %v", afterDraft.Updated, before.Updated)
	assert.Equal(t, alice.ID, afterDraft.UpdatedBy,
		"draft creation must not change parent UpdatedBy")

	// Phase 2: upload file via hub proxy URL.
	putRec := doRawRequestAsUser(t, srv, editor, pub.UploadURLs[0].Method, pub.UploadURLs[0].URL, skillContent)
	require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())

	time.Sleep(5 * time.Millisecond)

	// Phase 3: finalize version.
	finRec := doRequestAsUser(t, srv, editor, http.MethodPost, "/api/v1/skills/"+skill.ID+"/finalize",
		FinalizeSkillVersionRequest{Version: "1.0.0", Manifest: &SkillManifest{Files: manifest}})
	require.Equal(t, http.StatusOK, finRec.Code, finRec.Body.String())

	afterFinalize, err := s.GetSkill(ctx, skill.ID)
	require.NoError(t, err)
	assert.True(t, afterFinalize.Updated.After(before.Updated),
		"expected parent skill Updated (%v) to advance past %v", afterFinalize.Updated, before.Updated)
	assert.Equal(t, editor.ID, afterFinalize.UpdatedBy,
		"expected parent skill UpdatedBy to be the finalizing actor")
}

// skillTimestampFailingUploadStorage wraps a Storage and fails every Upload call.
type skillTimestampFailingUploadStorage struct {
	storage.Storage
	err error
}

func (f *skillTimestampFailingUploadStorage) Upload(_ context.Context, _ string, _ io.Reader, _ storage.UploadOptions) (*storage.Object, error) {
	return nil, f.err
}

// newFailingUpdateSkillHookStore returns a HookStore that fails UpdateSkill
// both directly and inside WithTx callbacks while fault is active.
func newFailingUpdateSkillHookStore(inner store.Store, fault *storeFaultSwitch, err error) *hubstorefakes.HookStore {
	failUpdate := func(_ context.Context, _ *store.Skill) error {
		return err
	}
	return &hubstorefakes.HookStore{
		Store:         inner,
		Fault:         fault,
		OnUpdateSkill: failUpdate,
		OnWithTx: func(ctx context.Context, fn func(tx store.Store) error) error {
			return inner.WithTx(ctx, func(tx store.Store) error {
				return fn(&hubstorefakes.HookStore{
					Store:         tx,
					Fault:         fault,
					OnUpdateSkill: failUpdate,
				})
			})
		},
	}
}

// TestSkillPublish_FailedPublishDoesNotUpdateParentTimestamp verifies that
// failed publish attempts on both paths leave parent Updated and UpdatedBy
// unchanged, and that a failure updating the parent rolls back the version
// status transition atomically.
func TestSkillPublish_FailedPublishDoesNotUpdateParentTimestamp(t *testing.T) {
	t.Run("multipart_validation_failure", func(t *testing.T) {
		srv, s, alice, editor, skill := setupSkillTimestampTest(t)
		ctx := context.Background()

		before, err := s.GetSkill(ctx, skill.ID)
		require.NoError(t, err)
		time.Sleep(5 * time.Millisecond)

		// Missing required SKILL.md -> 400.
		rec := doSkillTimestampMultipart(t, srv, editor,
			"/api/v1/skills/"+skill.ID+"/versions",
			"1.0.0",
			map[string][]byte{"README.md": []byte("no skill md")},
		)
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

		after, err := s.GetSkill(ctx, skill.ID)
		require.NoError(t, err)
		assert.True(t, after.Updated.Equal(before.Updated))
		assert.Equal(t, alice.ID, after.UpdatedBy)
	})

	t.Run("multipart_storage_failure", func(t *testing.T) {
		srv, s, alice, editor, skill := setupSkillTimestampTest(t)
		ctx := context.Background()
		srv.SetStorage(&skillTimestampFailingUploadStorage{Storage: srv.GetStorage(), err: errors.New("storage down")})

		before, err := s.GetSkill(ctx, skill.ID)
		require.NoError(t, err)
		time.Sleep(5 * time.Millisecond)

		rec := doSkillTimestampMultipart(t, srv, editor,
			"/api/v1/skills/"+skill.ID+"/versions",
			"1.0.0",
			map[string][]byte{"SKILL.md": []byte("# fail")},
		)
		require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())

		after, err := s.GetSkill(ctx, skill.ID)
		require.NoError(t, err)
		assert.True(t, after.Updated.Equal(before.Updated))
		assert.Equal(t, alice.ID, after.UpdatedBy)
	})

	t.Run("finalize_missing_file", func(t *testing.T) {
		srv, s, alice, editor, skill := setupSkillTimestampTest(t)
		ctx := context.Background()

		rec := doRequestAsUser(t, srv, editor, http.MethodPost, "/api/v1/skills/"+skill.ID+"/versions",
			PublishVersionRequest{Version: "1.0.0"})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		before, err := s.GetSkill(ctx, skill.ID)
		require.NoError(t, err)
		time.Sleep(5 * time.Millisecond)

		// Finalize without uploading SKILL.md -> 400.
		finRec := doRequestAsUser(t, srv, editor, http.MethodPost, "/api/v1/skills/"+skill.ID+"/finalize",
			FinalizeSkillVersionRequest{
				Version: "1.0.0",
				Manifest: &SkillManifest{
					Files: []store.TemplateFile{{Path: "SKILL.md", Size: 5, Hash: sha256Hex([]byte("hello"))}},
				},
			})
		require.Equal(t, http.StatusBadRequest, finRec.Code, finRec.Body.String())

		after, err := s.GetSkill(ctx, skill.ID)
		require.NoError(t, err)
		assert.True(t, after.Updated.Equal(before.Updated))
		assert.Equal(t, alice.ID, after.UpdatedBy)
	})

	t.Run("finalize_parent_update_error_rolls_back_version", func(t *testing.T) {
		srv, s := testServer(t)
		_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return newFailingUpdateSkillHookStore(inner, f, errors.New("parent update failed"))
		})
		ctx := context.Background()

		stor, err := storage.NewLocal(storage.Config{
			Provider:  storage.ProviderLocal,
			Bucket:    "test-bucket",
			LocalPath: t.TempDir(),
		})
		require.NoError(t, err)
		srv.SetStorage(stor)

		alice := createNamedTestUser(t, s, "tx-alice", store.UserRoleMember)
		ensureHubMembership(ctx, s, alice.ID)
		project := &store.Project{
			ID: tid("tx-skill-project"), Name: "TX Skill Project", Slug: "tx-skill-project",
			OwnerID: alice.ID, CreatedBy: alice.ID, Created: time.Now(), Updated: time.Now(),
		}
		require.NoError(t, s.CreateProject(ctx, project))
		srv.seedProjectCreatorMembership(ctx, project)

		editor := createNamedTestUser(t, s, "tx-editor", store.UserRoleMember)
		ensureHubMembership(ctx, s, editor.ID)
		createTestUserWithProjectRole(t, s, editor.ID, editor.Email, project.ID, store.ProjectRoleOwner)

		createRec := doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/skills", CreateSkillRequest{
			Name: "tx-skill-" + api.NewUUID()[:8], Scope: store.SkillScopeProject, ScopeID: project.ID,
		})
		require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
		var created CreateSkillResponse
		require.NoError(t, json.NewDecoder(createRec.Body).Decode(&created))
		skill := created.Skill

		content := []byte("# tx test")
		pubRec := doRequestAsUser(t, srv, editor, http.MethodPost, "/api/v1/skills/"+skill.ID+"/versions",
			PublishVersionRequest{
				Version: "1.0.0",
				Files:   []FileUploadRequest{{Path: "SKILL.md", Size: int64(len(content))}},
			})
		require.Equal(t, http.StatusCreated, pubRec.Code, pubRec.Body.String())
		var pub PublishVersionResponse
		require.NoError(t, json.NewDecoder(pubRec.Body).Decode(&pub))
		putRec := doRawRequestAsUser(t, srv, editor, pub.UploadURLs[0].Method, pub.UploadURLs[0].URL, content)
		require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())

		before, err := s.GetSkill(ctx, skill.ID)
		require.NoError(t, err)
		time.Sleep(5 * time.Millisecond)

		fault.Arm()
		finRec := doRequestAsUser(t, srv, editor, http.MethodPost, "/api/v1/skills/"+skill.ID+"/finalize",
			FinalizeSkillVersionRequest{
				Version: "1.0.0",
				Manifest: &SkillManifest{
					Files: []store.TemplateFile{{Path: "SKILL.md", Size: int64(len(content)), Hash: sha256Hex(content)}},
				},
			})
		require.Equal(t, http.StatusInternalServerError, finRec.Code, finRec.Body.String())

		// Both the version status transition and parent skill update must have rolled back.
		sv, err := s.GetSkillVersionByNumber(ctx, skill.ID, "1.0.0")
		require.NoError(t, err)
		assert.Equal(t, store.SkillVersionStatusDraft, sv.Status,
			"version must remain draft when parent update fails inside WithTx")

		after, err := s.GetSkill(ctx, skill.ID)
		require.NoError(t, err)
		assert.True(t, after.Updated.Equal(before.Updated))
		assert.Equal(t, alice.ID, after.UpdatedBy)
	})

	t.Run("multipart_parent_update_error_rolls_back_and_deletes_draft", func(t *testing.T) {
		srv, s := testServer(t)
		_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return newFailingUpdateSkillHookStore(inner, f, errors.New("parent update failed"))
		})
		ctx := context.Background()

		stor, err := storage.NewLocal(storage.Config{
			Provider:  storage.ProviderLocal,
			Bucket:    "test-bucket",
			LocalPath: t.TempDir(),
		})
		require.NoError(t, err)
		srv.SetStorage(stor)

		alice := createNamedTestUser(t, s, "mp-tx-alice", store.UserRoleMember)
		ensureHubMembership(ctx, s, alice.ID)
		project := &store.Project{
			ID: tid("mp-tx-skill-project"), Name: "MP TX Skill Project", Slug: "mp-tx-skill-project",
			OwnerID: alice.ID, CreatedBy: alice.ID, Created: time.Now(), Updated: time.Now(),
		}
		require.NoError(t, s.CreateProject(ctx, project))
		srv.seedProjectCreatorMembership(ctx, project)

		editor := createNamedTestUser(t, s, "mp-tx-editor", store.UserRoleMember)
		ensureHubMembership(ctx, s, editor.ID)
		createTestUserWithProjectRole(t, s, editor.ID, editor.Email, project.ID, store.ProjectRoleOwner)

		createRec := doRequestAsUser(t, srv, alice, http.MethodPost, "/api/v1/skills", CreateSkillRequest{
			Name: "mp-tx-skill-" + api.NewUUID()[:8], Scope: store.SkillScopeProject, ScopeID: project.ID,
		})
		require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
		var created CreateSkillResponse
		require.NoError(t, json.NewDecoder(createRec.Body).Decode(&created))
		skill := created.Skill

		before, err := s.GetSkill(ctx, skill.ID)
		require.NoError(t, err)
		time.Sleep(5 * time.Millisecond)

		fault.Arm()
		rec := doSkillTimestampMultipart(t, srv, editor,
			"/api/v1/skills/"+skill.ID+"/versions",
			"1.0.0",
			map[string][]byte{"SKILL.md": []byte("# mp tx fail")},
		)
		require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())

		// Transaction rolled back the version to draft, and cleanup deleted the draft.
		_, err = s.GetSkillVersionByNumber(ctx, skill.ID, "1.0.0")
		assert.ErrorIs(t, err, store.ErrNotFound,
			"draft version must be rolled back and deleted when parent update fails")

		after, err := s.GetSkill(ctx, skill.ID)
		require.NoError(t, err)
		assert.True(t, after.Updated.Equal(before.Updated))
		assert.Equal(t, alice.ID, after.UpdatedBy)
	})
}

// TestSkillDeprecate_LeavesParentTimestampUnchanged documents and locks in the
// decision that deprecating a skill version does not modify the parent skill's
// Updated timestamp or UpdatedBy actor.
func TestSkillDeprecate_LeavesParentTimestampUnchanged(t *testing.T) {
	srv, s, alice, editor, skill := setupSkillTimestampTest(t)
	ctx := context.Background()

	// Publish v1.0.0 as alice.
	rec := doSkillTimestampMultipart(t, srv, alice,
		"/api/v1/skills/"+skill.ID+"/versions",
		"1.0.0",
		map[string][]byte{"SKILL.md": []byte("# v1")},
	)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var pub PublishVersionResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&pub))

	afterPublish, err := s.GetSkill(ctx, skill.ID)
	require.NoError(t, err)
	time.Sleep(5 * time.Millisecond)

	// Deprecate v1.0.0 as editor.
	depRec := doRequestAsUser(t, srv, editor, http.MethodPost,
		"/api/v1/skills/"+skill.ID+"/versions/"+pub.Version.ID+"/deprecate",
		DeprecateVersionRequest{Message: "superseded"})
	require.Equal(t, http.StatusOK, depRec.Code, depRec.Body.String())

	afterDeprecate, err := s.GetSkill(ctx, skill.ID)
	require.NoError(t, err)
	assert.True(t, afterDeprecate.Updated.Equal(afterPublish.Updated),
		"deprecating a version must not change parent Updated: got %v, want %v",
		afterDeprecate.Updated, afterPublish.Updated)
	assert.Equal(t, afterPublish.UpdatedBy, afterDeprecate.UpdatedBy,
		"deprecating a version must not change parent UpdatedBy")
}
