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
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type backfillTestFixture struct {
	srv      *Server
	st       store.Store
	wcs      WebChatStore
	as       *LocalDiskAttachmentStore
	artStore artifacts.Store
	admin    *store.User
	member   *store.User
	outsider *store.User
	project  *store.Project
	conv     *store.Conversation
}

func newBackfillTestFixture(t *testing.T) *backfillTestFixture {
	t.Helper()
	ctx := context.Background()

	srv, st := testServer(t)
	seedRoleDefinitions(ctx, st)

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)

	as, err := NewLocalDiskAttachmentStore(t.TempDir())
	require.NoError(t, err)
	srv.SetAttachmentStore(as)

	artDB, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "artifacts.db")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { _ = artDB.Close() })
	artStore := artifacts.NewStore(artDB, "sqlite")
	require.NoError(t, artStore.Init(ctx))
	srv.SetArtifactStore(artStore)

	blobs, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "hub",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	srv.SetStorage(blobs)

	// Enable hub.attachment_artifacts experiment.
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		if e.Name == experiments.AttachmentArtifacts {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg

	admin := &store.User{
		ID:          api.NewUUID(),
		Email:       "admin@example.com",
		DisplayName: "Admin User",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, admin))
	superAdminRD, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: superAdminRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      admin.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        store.AdminAPICreatedBy,
	})
	require.NoError(t, err)

	member := &store.User{
		ID:          api.NewUUID(),
		Email:       "member@example.com",
		DisplayName: "Member User",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, member))

	outsider := &store.User{
		ID:          api.NewUUID(),
		Email:       "outsider@example.com",
		DisplayName: "Outsider User",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, outsider))

	project := &store.Project{
		ID:   api.NewUUID(),
		Name: "backfill-proj",
		Slug: "backfill-proj",
	}
	require.NoError(t, st.CreateProject(ctx, project))

	memberRD, err := st.GetRoleDefinitionByName(ctx, "project-member", store.RoleScopeProject)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: memberRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      member.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          project.ID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)

	projID := project.ID
	conv := &store.Conversation{
		ID:          api.NewUUID(),
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:project:" + project.ID + ":general",
		ProjectID:   &projID,
	}
	require.NoError(t, st.CreateConversation(ctx, conv))

	return &backfillTestFixture{
		srv:      srv,
		st:       st,
		wcs:      wcs,
		as:       as,
		artStore: artStore,
		admin:    admin,
		member:   member,
		outsider: outsider,
		project:  project,
		conv:     conv,
	}
}

func (f *backfillTestFixture) userToken(t *testing.T, u *store.User) string {
	t.Helper()
	tok, _, _, err := f.srv.userTokenService.GenerateTokenPair(u.ID, u.Email, u.DisplayName, u.Role, ClientTypeWeb)
	require.NoError(t, err)
	return tok
}

func (f *backfillTestFixture) createMessage(t *testing.T, body string) *store.Message {
	t.Helper()
	msg := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		ConversationID: f.conv.ID,
		Sender:         "user:" + f.member.ID,
		SenderID:       f.member.ID,
		Recipient:      "thread:" + f.conv.ID,
		RecipientID:    f.conv.ID,
		Msg:            body,
		Type:           "instruction",
	}
	require.NoError(t, f.st.CreateMessage(context.Background(), msg))
	return msg
}

func (f *backfillTestFixture) saveLegacyAttachment(t *testing.T, filename, mimeType, content string, createdAt time.Time) AttachmentMeta {
	t.Helper()
	meta, err := f.as.Save(context.Background(), f.project.ID, filename, strings.NewReader(content), int64(len(content)), mimeType)
	require.NoError(t, err)
	meta.UploadedBy = f.member.ID
	if !createdAt.IsZero() {
		meta.CreatedAt = createdAt.UTC()
	}
	require.NoError(t, f.wcs.CreateAttachment(context.Background(), meta))
	return meta
}

func (f *backfillTestFixture) postBackfill(t *testing.T, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(b)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/attachments/backfill", reader)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func (f *backfillTestFixture) downloadAttachment(t *testing.T, token, id string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/chat/attachments/"+id, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestAttachmentsBackfill_DryRunRealRunIdempotentAndResolution(t *testing.T) {
	ctx := context.Background()
	f := newBackfillTestFixture(t)
	adminTok := f.userToken(t, f.admin)
	memberTok := f.userToken(t, f.member)
	outsiderTok := f.userToken(t, f.outsider)

	now := time.Now().UTC()

	// 1. Single-linked attachment.
	msg1 := f.createMessage(t, "single linked")
	att1 := f.saveLegacyAttachment(t, "report.txt", "text/plain", "hello single", now.Add(-2*time.Hour))
	require.NoError(t, f.wcs.LinkAttachmentToMessage(ctx, msg1.ID, att1.ID))

	// 2. Multi-linked attachment (2 live messages).
	msg2 := f.createMessage(t, "multi link A")
	msg3 := f.createMessage(t, "multi link B")
	att2 := f.saveLegacyAttachment(t, "shared.txt", "text/plain", "hello multi", now.Add(-2*time.Hour))
	require.NoError(t, f.wcs.LinkAttachmentToMessage(ctx, msg2.ID, att2.ID))
	require.NoError(t, f.wcs.LinkAttachmentToMessage(ctx, msg3.ID, att2.ID))

	// 3. Unlinked upload older than 24h.
	_ = f.saveLegacyAttachment(t, "stale.txt", "text/plain", "stale bytes", now.Add(-30*time.Hour))

	// 4. Unlinked upload younger than 24h.
	_ = f.saveLegacyAttachment(t, "recent.txt", "text/plain", "recent bytes", now.Add(-1*time.Hour))

	// 5. Missing file on disk (metadata + link exist, file deleted from disk).
	msgMissing := f.createMessage(t, "missing file")
	attMissing := f.saveLegacyAttachment(t, "gone.txt", "text/plain", "gone", now.Add(-2*time.Hour))
	require.NoError(t, f.wcs.LinkAttachmentToMessage(ctx, msgMissing.ID, attMissing.ID))
	require.NoError(t, f.as.Delete(ctx, f.project.ID, attMissing.ID))

	// 6. Linked to a soft-deleted message.
	msgDeleted := f.createMessage(t, "deleted msg")
	attDeleted := f.saveLegacyAttachment(t, "del.txt", "text/plain", "deleted", now.Add(-2*time.Hour))
	require.NoError(t, f.wcs.LinkAttachmentToMessage(ctx, msgDeleted.ID, attDeleted.ID))
	require.NoError(t, f.wcs.SetMessageDeleted(ctx, msgDeleted.ID, now))

	// Before backfill: legacy ID resolves for member and 404s for outsider.
	preRec := f.downloadAttachment(t, memberTok, att1.ID)
	require.Equal(t, http.StatusOK, preRec.Code)
	assert.Equal(t, "hello single", preRec.Body.String())
	assert.Equal(t, http.StatusNotFound, f.downloadAttachment(t, outsiderTok, att1.ID).Code)

	// Dry run: makes no changes and reports exact counts.
	dryRec := f.postBackfill(t, adminTok, AttachmentsBackfillRequest{DryRun: true, BatchSize: 2})
	require.Equal(t, http.StatusOK, dryRec.Code, dryRec.Body.String())
	var dryRes AttachmentsBackfillResult
	require.NoError(t, json.Unmarshal(dryRec.Body.Bytes(), &dryRes))

	assert.True(t, dryRes.DryRun)
	assert.Equal(t, 6, dryRes.AttachmentsScanned)
	assert.Equal(t, 2, dryRes.AttachmentsBackfilled)
	assert.Equal(t, 3, dryRes.MessagesLinked)
	assert.Equal(t, 3, dryRes.ArtifactsCreated)
	assert.Equal(t, int64(len("hello single")+len("hello multi")), dryRes.Bytes)
	assert.Equal(t, 0, dryRes.AlreadyBackfilled)
	assert.Equal(t, 1, dryRes.SkippedUnlinkedStale)
	assert.Equal(t, 1, dryRes.SkippedUnlinkedRecent)
	assert.Equal(t, 1, dryRes.SkippedMissing)
	assert.Equal(t, 1, dryRes.SkippedDeletedMessages)
	assert.Equal(t, 4, dryRes.Skipped)
	assert.Equal(t, 0, dryRes.Failed)

	// Confirm dry-run wrote zero artifacts.
	_, err := f.artStore.GetAttachment(ctx, att1.ID)
	assert.ErrorIs(t, err, artifacts.ErrNotFound)

	// Real run: counts must match dry-run.
	realRec := f.postBackfill(t, adminTok, AttachmentsBackfillRequest{DryRun: false, BatchSize: 2})
	require.Equal(t, http.StatusOK, realRec.Code, realRec.Body.String())
	var realRes AttachmentsBackfillResult
	require.NoError(t, json.Unmarshal(realRec.Body.Bytes(), &realRes))

	assert.False(t, realRes.DryRun)
	assert.Equal(t, dryRes.AttachmentsScanned, realRes.AttachmentsScanned)
	assert.Equal(t, dryRes.AttachmentsBackfilled, realRes.AttachmentsBackfilled)
	assert.Equal(t, dryRes.MessagesLinked, realRes.MessagesLinked)
	assert.Equal(t, dryRes.ArtifactsCreated, realRes.ArtifactsCreated)
	assert.Equal(t, dryRes.Bytes, realRes.Bytes)
	assert.Equal(t, dryRes.Skipped, realRes.Skipped)
	assert.Equal(t, 0, realRes.Failed)

	// Legacy files on disk are NOT deleted by backfill.
	r, _, err := f.as.Get(ctx, f.project.ID, att1.ID)
	require.NoError(t, err)
	_ = r.Close()

	// Remove att1 from legacy disk to prove downloads now serve through the artifact service.
	require.NoError(t, f.as.Delete(ctx, f.project.ID, att1.ID))

	// Legacy ID still resolves through artifact service with the same read rule.
	postRec := f.downloadAttachment(t, memberTok, att1.ID)
	require.Equal(t, http.StatusOK, postRec.Code)
	assert.Equal(t, "hello single", postRec.Body.String())
	assert.Equal(t, http.StatusNotFound, f.downloadAttachment(t, outsiderTok, att1.ID).Code)

	// Multi-linked legacy ID also resolves.
	postRec2 := f.downloadAttachment(t, memberTok, att2.ID)
	require.Equal(t, http.StatusOK, postRec2.Code)
	assert.Equal(t, "hello multi", postRec2.Body.String())

	// History merge deduplicates legacy refs against backfilled artifacts.
	memberCtx := contextWithIdentity(ctx, NewAuthenticatedUser(f.member.ID, f.member.Email, f.member.DisplayName, f.member.Role, string(ClientTypeWeb)))
	byMsg := map[string][]AttachmentRef{
		msg1.ID: {{ID: att1.ID, Name: att1.Filename, MimeType: att1.MimeType, Size: att1.Size}},
		msg2.ID: {{ID: att2.ID, Name: att2.Filename, MimeType: att2.MimeType, Size: att2.Size}},
		msg3.ID: {{ID: att2.ID, Name: att2.Filename, MimeType: att2.MimeType, Size: att2.Size}},
	}
	merged := f.srv.mergeArtifactAttachments(memberCtx, []string{msg1.ID, msg2.ID, msg3.ID}, byMsg)
	assert.Len(t, merged[msg1.ID], 1, "msg1 must not duplicate backfilled attachment")
	assert.Len(t, merged[msg2.ID], 1, "msg2 must not duplicate backfilled attachment")
	assert.Len(t, merged[msg3.ID], 1, "msg3 must not duplicate backfilled attachment")

	// Message API merge (noteMessageAttachments + appendLegacyMessageAttachments) also deduplicates.
	items := []store.Message{*msg1, *msg2, *msg3}
	f.srv.noteMessageAttachments(memberCtx, items)
	f.srv.appendLegacyMessageAttachments(memberCtx, items)
	assert.Len(t, items[0].Attachments, 1)
	assert.Len(t, items[1].Attachments, 1)
	assert.Len(t, items[2].Attachments, 1)

	// Second real run is a complete no-op.
	secondRec := f.postBackfill(t, adminTok, AttachmentsBackfillRequest{DryRun: false})
	require.Equal(t, http.StatusOK, secondRec.Code, secondRec.Body.String())
	var secondRes AttachmentsBackfillResult
	require.NoError(t, json.Unmarshal(secondRec.Body.Bytes(), &secondRes))

	assert.Equal(t, 0, secondRes.AttachmentsBackfilled)
	assert.Equal(t, 0, secondRes.ArtifactsCreated)
	assert.Equal(t, 0, secondRes.MessagesLinked)
	assert.Equal(t, int64(0), secondRes.Bytes)
	assert.Equal(t, 3, secondRes.AlreadyBackfilled)
	assert.Equal(t, 0, secondRes.Failed)
}

type failingGetAttachmentStore struct {
	AttachmentStore
	failID string
	err    error
}

func (s *failingGetAttachmentStore) Get(ctx context.Context, projectID, id string) (io.ReadCloser, AttachmentMeta, error) {
	if id == s.failID {
		return nil, AttachmentMeta{}, s.err
	}
	return s.AttachmentStore.Get(ctx, projectID, id)
}

func TestAttachmentsBackfill_InterruptedRunResumesWithoutDuplicates(t *testing.T) {
	ctx := context.Background()
	f := newBackfillTestFixture(t)
	now := time.Now().UTC()

	m1 := f.createMessage(t, "m1")
	m2 := f.createMessage(t, "m2")
	m3 := f.createMessage(t, "m3")
	a1 := f.saveLegacyAttachment(t, "a1.txt", "text/plain", "one", now)
	a2 := f.saveLegacyAttachment(t, "a2.txt", "text/plain", "two", now)
	a3 := f.saveLegacyAttachment(t, "a3.txt", "text/plain", "three", now)
	require.NoError(t, f.wcs.LinkAttachmentToMessage(ctx, m1.ID, a1.ID))
	require.NoError(t, f.wcs.LinkAttachmentToMessage(ctx, m2.ID, a2.ID))
	require.NoError(t, f.wcs.LinkAttachmentToMessage(ctx, m3.ID, a3.ID))

	// Simulate an interrupted run: fail on a2 during pass 1 so a1 (and possibly a3)
	// complete while a2 is left undone.
	f.srv.SetAttachmentStore(&failingGetAttachmentStore{
		AttachmentStore: f.as,
		failID:          a2.ID,
		err:             errors.New("transient disk read error"),
	})
	partial, err := f.srv.backfillLegacyAttachments(ctx, AttachmentsBackfillRequest{BatchSize: 1})
	require.NoError(t, err)
	assert.Equal(t, 2, partial.AttachmentsBackfilled)
	assert.Equal(t, 1, partial.Failed)
	require.Len(t, partial.Errors, 1)
	assert.Equal(t, a2.ID, partial.Errors[0].AttachmentID)

	// Restore healthy store and resume: must create only a2 and skip the 2 already done.
	f.srv.SetAttachmentStore(f.as)
	resumed, err := f.srv.backfillLegacyAttachments(ctx, AttachmentsBackfillRequest{BatchSize: 1})
	require.NoError(t, err)
	assert.Equal(t, 1, resumed.AttachmentsBackfilled)
	assert.Equal(t, 1, resumed.ArtifactsCreated)
	assert.Equal(t, 2, resumed.AlreadyBackfilled)
	assert.Equal(t, 0, resumed.Failed)

	// Verify all three messages have exactly one artifact attachment each.
	found, err := f.srv.attachmentService().MessageAttachments(ctx, []string{m1.ID, m2.ID, m3.ID})
	require.NoError(t, err)
	assert.Len(t, found[m1.ID], 1)
	assert.Len(t, found[m2.ID], 1)
	assert.Len(t, found[m3.ID], 1)
}

func TestAttachmentsBackfill_PerItemFailureDoesNotAbortOrLoseData(t *testing.T) {
	ctx := context.Background()
	f := newBackfillTestFixture(t)
	now := time.Now().UTC()

	mBad := f.createMessage(t, "bad")
	mGood := f.createMessage(t, "good")
	aBad := f.saveLegacyAttachment(t, "bad.txt", "text/plain", "bad content", now)
	aGood := f.saveLegacyAttachment(t, "good.txt", "text/plain", "good content", now)
	require.NoError(t, f.wcs.LinkAttachmentToMessage(ctx, mBad.ID, aBad.ID))
	require.NoError(t, f.wcs.LinkAttachmentToMessage(ctx, mGood.ID, aGood.ID))

	f.srv.SetAttachmentStore(&failingGetAttachmentStore{
		AttachmentStore: f.as,
		failID:          aBad.ID,
		err:             errors.New("simulated I/O error"),
	})

	res, err := f.srv.backfillLegacyAttachments(ctx, AttachmentsBackfillRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Failed)
	assert.Equal(t, 1, res.AttachmentsBackfilled)
	assert.Equal(t, 1, res.ArtifactsCreated)
	require.Len(t, res.Errors, 1)
	assert.Equal(t, aBad.ID, res.Errors[0].AttachmentID)

	// Legacy file and metadata for the failed item are untouched.
	reader, _, err := f.as.Get(ctx, f.project.ID, aBad.ID)
	require.NoError(t, err)
	raw, err := io.ReadAll(reader)
	_ = reader.Close()
	require.NoError(t, err)
	assert.Equal(t, "bad content", string(raw))
	meta, err := f.wcs.GetAttachment(ctx, aBad.ID)
	require.NoError(t, err)
	assert.Equal(t, aBad.ID, meta.ID)
}

func TestAttachmentsBackfill_AdminOnlyEnforcement(t *testing.T) {
	f := newBackfillTestFixture(t)
	adminTok := f.userToken(t, f.admin)
	memberTok := f.userToken(t, f.member)

	// Unauthenticated -> 401.
	unauth := f.postBackfill(t, "", AttachmentsBackfillRequest{DryRun: true})
	assert.Equal(t, http.StatusUnauthorized, unauth.Code)

	// Non-admin member -> 403.
	memberRec := f.postBackfill(t, memberTok, AttachmentsBackfillRequest{DryRun: true})
	assert.Equal(t, http.StatusForbidden, memberRec.Code)

	// Agent identity -> rejected (401/403).
	agentTok, _, err := f.srv.agentTokenService.SignAgentToken(AgentTokenGrant{
		AgentID:   uuid.NewString(),
		ProjectID: f.project.ID,
		Scopes:    []AgentTokenScope{ScopeAgentStatusUpdate},
	}, "")
	require.NoError(t, err)
	agentRec := f.postBackfill(t, agentTok, AttachmentsBackfillRequest{DryRun: true})
	assert.True(t, agentRec.Code == http.StatusUnauthorized || agentRec.Code == http.StatusForbidden,
		"agent token must be rejected, got %d", agentRec.Code)

	// Wrong HTTP method -> 405.
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/attachments/backfill", nil)
	getReq.Header.Set("Authorization", "Bearer "+adminTok)
	getRec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(getRec, getReq)
	assert.Equal(t, http.StatusMethodNotAllowed, getRec.Code)

	// Super-admin -> 200.
	adminRec := f.postBackfill(t, adminTok, AttachmentsBackfillRequest{DryRun: true})
	assert.Equal(t, http.StatusOK, adminRec.Code, adminRec.Body.String())
}

func TestAttachmentsBackfill_MultiLinkedResumeAfterFirstMessageDeleted(t *testing.T) {
	ctx := context.Background()
	f := newBackfillTestFixture(t)
	adminTok := f.userToken(t, f.admin)
	memberTok := f.userToken(t, f.member)
	outsiderTok := f.userToken(t, f.outsider)
	now := time.Now().UTC()

	m1 := f.createMessage(t, "multi-first")
	m2 := f.createMessage(t, "multi-second")
	if m1.ID > m2.ID {
		m1, m2 = m2, m1
	}

	att := f.saveLegacyAttachment(t, "shared.txt", "text/plain", "shared payload", now.Add(-time.Hour))
	require.NoError(t, f.wcs.LinkAttachmentToMessage(ctx, m1.ID, att.ID))
	require.NoError(t, f.wcs.LinkAttachmentToMessage(ctx, m2.ID, att.ID))

	// Simulate Pass 1 having backfilled m1 (holding legacy_attachment_id = att.ID)
	// before stopping prior to m2.
	svc := f.srv.attachmentService()
	blob, err := svc.UploadBackfillAttachmentBlob(ctx, att.MimeType, strings.NewReader("shared payload"))
	require.NoError(t, err)
	created, _, err := svc.BackfillMessageAttachment(ctx, artifacts.BackfillAttachmentParams{
		LegacyID:          att.ID,
		SetLegacyIDColumn: true,
		MessageID:         m1.ID,
		MessageProjectID:  f.project.ID,
		OwnerKind:         artifacts.PrincipalKindUser,
		OwnerRef:          f.member.ID,
		Name:              att.Filename,
		MediaType:         att.MimeType,
		Size:              blob.Size,
		Digest:            blob.Digest,
		CreatedAt:         att.CreatedAt,
	})
	require.NoError(t, err)
	require.True(t, created)

	// Before resume, m1 is soft-deleted and its artifact scope is retired.
	require.NoError(t, f.wcs.SetMessageDeleted(ctx, m1.ID, now))
	_, err = svc.RetireScope(ctx, artifacts.ScopeKindMessage, m1.ID)
	require.NoError(t, err)

	// Pass 2 resumes: m2 is promoted to targets[0] and must still be backfilled
	// rather than silently skipped as AlreadyBackfilled.
	rec := f.postBackfill(t, adminTok, AttachmentsBackfillRequest{DryRun: false})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var res AttachmentsBackfillResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))

	assert.Equal(t, 1, res.AttachmentsBackfilled)
	assert.Equal(t, 1, res.ArtifactsCreated)
	assert.Equal(t, 1, res.MessagesLinked)
	assert.Equal(t, 0, res.AlreadyBackfilled)
	assert.Equal(t, 0, res.Failed)

	// m2's backfilled artifact is readable by member and hidden from outsider.
	art2ID := artifacts.BackfillAttachmentArtifactID(att.ID, m2.ID)
	dlRec := f.downloadAttachment(t, memberTok, art2ID)
	require.Equal(t, http.StatusOK, dlRec.Code)
	assert.Equal(t, "shared payload", dlRec.Body.String())
	assert.Equal(t, http.StatusNotFound, f.downloadAttachment(t, outsiderTok, art2ID).Code)

	// Subsequent run is a complete no-op.
	secondRec := f.postBackfill(t, adminTok, AttachmentsBackfillRequest{DryRun: false})
	require.Equal(t, http.StatusOK, secondRec.Code, secondRec.Body.String())
	var secondRes AttachmentsBackfillResult
	require.NoError(t, json.Unmarshal(secondRec.Body.Bytes(), &secondRes))
	assert.Equal(t, 0, secondRes.AttachmentsBackfilled)
	assert.Equal(t, 0, secondRes.ArtifactsCreated)
	assert.Equal(t, 1, secondRes.AlreadyBackfilled)
	assert.Equal(t, 0, secondRes.Failed)
}

type blockingGetAttachmentStore struct {
	AttachmentStore
	entered chan struct{}
	release chan struct{}
}

func (s *blockingGetAttachmentStore) Get(ctx context.Context, projectID, id string) (io.ReadCloser, AttachmentMeta, error) {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	<-s.release
	return s.AttachmentStore.Get(ctx, projectID, id)
}

func TestAttachmentsBackfill_PreconditionAndConcurrencyGuards(t *testing.T) {
	ctx := context.Background()

	t.Run("experiment_disabled_409", func(t *testing.T) {
		f := newBackfillTestFixture(t)
		adminTok := f.userToken(t, f.admin)
		storeAttachmentArtifactsOverride(t, f.srv, false)
		require.False(t, f.srv.experimentEnabled(experiments.AttachmentArtifacts))

		rec := f.postBackfill(t, adminTok, AttachmentsBackfillRequest{DryRun: true})
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "attachment_artifacts_not_ready")
	})

	t.Run("storage_unconfigured_409", func(t *testing.T) {
		f := newBackfillTestFixture(t)
		adminTok := f.userToken(t, f.admin)
		f.srv.SetStorage(nil)

		rec := f.postBackfill(t, adminTok, AttachmentsBackfillRequest{DryRun: true})
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "attachment_artifacts_not_ready")
	})

	t.Run("concurrent_backfill_409", func(t *testing.T) {
		f := newBackfillTestFixture(t)
		adminTok := f.userToken(t, f.admin)

		msg := f.createMessage(t, "slow")
		att := f.saveLegacyAttachment(t, "slow.txt", "text/plain", "slow bytes", time.Now().UTC())
		require.NoError(t, f.wcs.LinkAttachmentToMessage(ctx, msg.ID, att.ID))

		blocker := &blockingGetAttachmentStore{
			AttachmentStore: f.as,
			entered:         make(chan struct{}, 1),
			release:         make(chan struct{}),
		}
		f.srv.SetAttachmentStore(blocker)

		firstDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			firstDone <- f.postBackfill(t, adminTok, AttachmentsBackfillRequest{DryRun: true})
		}()

		<-blocker.entered

		// Second concurrent request must be rejected with 409 backfill_in_progress.
		secondRec := f.postBackfill(t, adminTok, AttachmentsBackfillRequest{DryRun: true})
		require.Equal(t, http.StatusConflict, secondRec.Code, secondRec.Body.String())
		assert.Contains(t, secondRec.Body.String(), "backfill_in_progress")

		close(blocker.release)
		firstRec := <-firstDone
		require.Equal(t, http.StatusOK, firstRec.Code, firstRec.Body.String())

		// After the first request finishes, a subsequent request succeeds.
		f.srv.SetAttachmentStore(f.as)
		thirdRec := f.postBackfill(t, adminTok, AttachmentsBackfillRequest{DryRun: true})
		require.Equal(t, http.StatusOK, thirdRec.Code, thirdRec.Body.String())
	})
}

func TestAttachmentsBackfill_OwnerKindUserAndAgent(t *testing.T) {
	ctx := context.Background()
	f := newBackfillTestFixture(t)
	adminTok := f.userToken(t, f.admin)
	now := time.Now().UTC()

	// User-uploaded attachment.
	mUser := f.createMessage(t, "from user")
	attUser := f.saveLegacyAttachment(t, "user.txt", "text/plain", "user bytes", now)
	require.NoError(t, f.wcs.LinkAttachmentToMessage(ctx, mUser.ID, attUser.ID))

	// Agent-uploaded attachment (UploadedBy holds the agent's senderID, matching attachments_agent.go).
	agentID := api.NewUUID()
	mAgent := &store.Message{
		ID:             api.NewUUID(),
		ProjectID:      f.project.ID,
		ConversationID: f.conv.ID,
		Sender:         "agent:" + agentID,
		SenderID:       agentID,
		Recipient:      "thread:" + f.conv.ID,
		RecipientID:    f.conv.ID,
		Msg:            "from agent",
		Type:           "response",
	}
	require.NoError(t, f.st.CreateMessage(ctx, mAgent))
	attAgent, err := f.as.Save(ctx, f.project.ID, "agent.txt", strings.NewReader("agent bytes"), int64(len("agent bytes")), "text/plain")
	require.NoError(t, err)
	attAgent.UploadedBy = agentID
	attAgent.CreatedAt = now
	require.NoError(t, f.wcs.CreateAttachment(ctx, attAgent))
	require.NoError(t, f.wcs.LinkAttachmentToMessage(ctx, mAgent.ID, attAgent.ID))

	rec := f.postBackfill(t, adminTok, AttachmentsBackfillRequest{DryRun: false})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	gotUser, err := f.artStore.GetAttachment(ctx, attUser.ID)
	require.NoError(t, err)
	assert.Equal(t, artifacts.PrincipalKindUser, gotUser.OwnerKind)
	assert.Equal(t, f.member.ID, gotUser.OwnerRef)

	gotAgent, err := f.artStore.GetAttachment(ctx, attAgent.ID)
	require.NoError(t, err)
	assert.Equal(t, artifacts.PrincipalKindAgent, gotAgent.OwnerKind)
	assert.Equal(t, agentID, gotAgent.OwnerRef)
}

func TestAttachmentsBackfill_DotfileAndTraversalFilenameParity(t *testing.T) {
	ctx := context.Background()
	f := newBackfillTestFixture(t)
	adminTok := f.userToken(t, f.admin)
	memberTok := f.userToken(t, f.member)
	now := time.Now().UTC()

	mDot := f.createMessage(t, "dotfile")
	dotMeta, err := f.as.Save(ctx, f.project.ID, "dot-payload.txt", strings.NewReader("dot bytes"), int64(len("dot bytes")), "text/plain")
	require.NoError(t, err)
	dotMeta.Filename = ".gitignore"
	dotMeta.UploadedBy = f.member.ID
	dotMeta.CreatedAt = now
	require.NoError(t, f.wcs.CreateAttachment(ctx, dotMeta))
	require.NoError(t, f.wcs.LinkAttachmentToMessage(ctx, mDot.ID, dotMeta.ID))

	mTrav := f.createMessage(t, "traversal")
	travMeta, err := f.as.Save(ctx, f.project.ID, "trav-payload.txt", strings.NewReader("trav bytes"), int64(len("trav bytes")), "text/plain")
	require.NoError(t, err)
	travMeta.Filename = "../etc/passwd"
	travMeta.UploadedBy = f.member.ID
	travMeta.CreatedAt = now
	require.NoError(t, f.wcs.CreateAttachment(ctx, travMeta))
	require.NoError(t, f.wcs.LinkAttachmentToMessage(ctx, mTrav.ID, travMeta.ID))

	// Dry run counts must match real run counts.
	dryRec := f.postBackfill(t, adminTok, AttachmentsBackfillRequest{DryRun: true})
	require.Equal(t, http.StatusOK, dryRec.Code, dryRec.Body.String())
	var dryRes AttachmentsBackfillResult
	require.NoError(t, json.Unmarshal(dryRec.Body.Bytes(), &dryRes))
	assert.Equal(t, 2, dryRes.AttachmentsBackfilled)
	assert.Equal(t, 2, dryRes.ArtifactsCreated)
	assert.Equal(t, 0, dryRes.Failed)

	realRec := f.postBackfill(t, adminTok, AttachmentsBackfillRequest{DryRun: false})
	require.Equal(t, http.StatusOK, realRec.Code, realRec.Body.String())
	var realRes AttachmentsBackfillResult
	require.NoError(t, json.Unmarshal(realRec.Body.Bytes(), &realRes))
	assert.Equal(t, dryRes.AttachmentsBackfilled, realRes.AttachmentsBackfilled)
	assert.Equal(t, dryRes.ArtifactsCreated, realRes.ArtifactsCreated)
	assert.Equal(t, 0, realRes.Failed)

	gotDot, err := f.artStore.GetAttachment(ctx, dotMeta.ID)
	require.NoError(t, err)
	assert.Equal(t, "gitignore", gotDot.Title)
	dlDot := f.downloadAttachment(t, memberTok, dotMeta.ID)
	require.Equal(t, http.StatusOK, dlDot.Code)
	assert.Equal(t, "dot bytes", dlDot.Body.String())

	gotTrav, err := f.artStore.GetAttachment(ctx, travMeta.ID)
	require.NoError(t, err)
	assert.Equal(t, "passwd", gotTrav.Title)
	dlTrav := f.downloadAttachment(t, memberTok, travMeta.ID)
	require.Equal(t, http.StatusOK, dlTrav.Code)
	assert.Equal(t, "trav bytes", dlTrav.Body.String())
}

type failingBackfillUploadStorage struct {
	storage.Storage
	err error
}

func (s *failingBackfillUploadStorage) Upload(_ context.Context, _ string, _ io.Reader, _ storage.UploadOptions) (*storage.Object, error) {
	return nil, s.err
}

type failingBackfillArtifactStore struct {
	artifacts.Store
	err error
}

func (s *failingBackfillArtifactStore) BackfillMessageAttachment(_ context.Context, _ *artifacts.Artifact, _ *artifacts.Version, _ artifacts.File) (bool, error) {
	return false, s.err
}

func TestAttachmentsBackfill_PerItemErrorsSanitized(t *testing.T) {
	ctx := context.Background()

	t.Run("blob_upload_error_sanitized", func(t *testing.T) {
		f := newBackfillTestFixture(t)
		adminTok := f.userToken(t, f.admin)

		msg := f.createMessage(t, "upload fail")
		att := f.saveLegacyAttachment(t, "fail-upload.txt", "text/plain", "payload", time.Now().UTC())
		require.NoError(t, f.wcs.LinkAttachmentToMessage(ctx, msg.ID, att.ID))

		f.srv.SetStorage(&failingBackfillUploadStorage{
			Storage: f.srv.storage,
			err:     errors.New("gs://internal-secret-bucket/blobs/abc: permission denied"),
		})

		rec := f.postBackfill(t, adminTok, AttachmentsBackfillRequest{DryRun: false})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var res AttachmentsBackfillResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
		require.Equal(t, 1, res.Failed)
		require.Len(t, res.Errors, 1)
		assert.Equal(t, "failed to upload attachment bytes", res.Errors[0].Error)
		assert.NotContains(t, rec.Body.String(), "internal-secret-bucket")
		assert.NotContains(t, rec.Body.String(), "permission denied")
	})

	t.Run("artifact_create_error_sanitized", func(t *testing.T) {
		f := newBackfillTestFixture(t)
		adminTok := f.userToken(t, f.admin)

		msg := f.createMessage(t, "db fail")
		att := f.saveLegacyAttachment(t, "fail-db.txt", "text/plain", "payload", time.Now().UTC())
		require.NoError(t, f.wcs.LinkAttachmentToMessage(ctx, msg.ID, att.ID))

		f.srv.SetArtifactStore(&failingBackfillArtifactStore{
			Store: f.artStore,
			err:   errors.New("pq: duplicate key value violates unique constraint secret_internal_idx"),
		})

		rec := f.postBackfill(t, adminTok, AttachmentsBackfillRequest{DryRun: false})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var res AttachmentsBackfillResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
		require.Equal(t, 1, res.Failed)
		require.Len(t, res.Errors, 1)
		assert.Equal(t, "failed to create artifact record", res.Errors[0].Error)
		assert.NotContains(t, rec.Body.String(), "secret_internal_idx")
		assert.NotContains(t, rec.Body.String(), "pq:")
	})
}
