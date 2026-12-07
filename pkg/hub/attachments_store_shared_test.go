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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
)

// failCreatePublishedStore wraps an artifacts.Store and returns a configured
// error from CreatePublished so upload-route tests can exercise the
// CreateAttachment error-mapping branches directly.
type failCreatePublishedStore struct {
	artifacts.Store
	err error
}

func (s failCreatePublishedStore) CreatePublished(
	context.Context, *artifacts.Artifact, *artifacts.Version, []artifacts.File, []artifacts.Grant, ...*artifacts.PublishExpiry,
) error {
	return s.err
}

type uploadRouteResponse struct {
	Attachments []attachmentUploadResult  `json:"attachments"`
	Failures    []attachmentUploadFailure `json:"failures"`
}

func decodeUploadRouteResponse(t *testing.T, rec *httptest.ResponseRecorder) uploadRouteResponse {
	t.Helper()
	var resp uploadRouteResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp), "body: %s", rec.Body.String())
	return resp
}

// TestAttachmentUploadStoreBehavior_ChatAndBrokerRoutes characterizes the
// artifact-backed attachment storage behavior across the user chat upload
// route, the agent chat upload route, and the broker inbound upload route:
// success, ErrAttachmentTooLarge, ErrAttachmentName, and store error.
func TestAttachmentUploadStoreBehavior_ChatAndBrokerRoutes(t *testing.T) {
	type routeCase struct {
		name           string
		upload         func(t *testing.T, f *sendFixture, filename, content string) *httptest.ResponseRecorder
		wantOwnerKind  string
		wantOwnerRef   func(f *sendFixture) string
		wantTooLargeFn func(f *sendFixture) string
	}

	routes := []routeCase{
		{
			name: "user_chat_upload",
			upload: func(t *testing.T, f *sendFixture, filename, content string) *httptest.ResponseRecorder {
				t.Helper()
				token, _, _, err := f.srv.userTokenService.GenerateTokenPair(
					f.ua.ID, f.ua.Email, f.ua.DisplayName, f.ua.Role, ClientTypeWeb)
				require.NoError(t, err)
				req := attachmentUploadRequest(t, f.projA.ID, filename, content)
				req.Header.Set("Authorization", "Bearer "+token)
				rec := httptest.NewRecorder()
				f.srv.Handler().ServeHTTP(rec, req)
				return rec
			},
			wantOwnerKind: artifacts.PrincipalKindUser,
			wantOwnerRef:  func(f *sendFixture) string { return f.ua.ID },
			wantTooLargeFn: func(f *sendFixture) string {
				return fmt.Sprintf("file exceeds the maximum size of %d bytes", f.srv.attachmentMaxBytes(context.Background(), true))
			},
		},
		{
			name: "agent_chat_upload",
			upload: func(t *testing.T, f *sendFixture, filename, content string) *httptest.ResponseRecorder {
				t.Helper()
				return f.agentUpload(t, f.aa, filename, content)
			},
			wantOwnerKind: artifacts.PrincipalKindAgent,
			wantOwnerRef:  func(f *sendFixture) string { return f.aa.ID },
			wantTooLargeFn: func(f *sendFixture) string {
				return fmt.Sprintf("file exceeds the maximum size of %d bytes", f.srv.attachmentMaxBytes(context.Background(), true))
			},
		},
		{
			name: "broker_inbound_upload",
			upload: func(t *testing.T, f *sendFixture, filename, content string) *httptest.ResponseRecorder {
				t.Helper()
				return brokerUpload(t, f.srv, "user:"+f.ua.Email, f.projA.ID, []string{f.target.Slug},
					brokerAttFile{name: filename, content: content})
			},
			wantOwnerKind: artifacts.PrincipalKindUser,
			wantOwnerRef:  func(f *sendFixture) string { return f.ua.ID },
			wantTooLargeFn: func(*sendFixture) string {
				return "file exceeds the maximum size"
			},
		},
	}

	for _, rc := range routes {
		t.Run(rc.name, func(t *testing.T) {
			t.Run("success", func(t *testing.T) {
				f := newSendFixture(t)
				const content = "hello attachment bytes"
				rec := rc.upload(t, f, "notes.txt", content)

				require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
				resp := decodeUploadRouteResponse(t, rec)
				require.Empty(t, resp.Failures)
				require.Len(t, resp.Attachments, 1)
				got := resp.Attachments[0]
				require.NotEmpty(t, got.ID)
				assert.Equal(t, "notes.txt", got.Name)
				assert.Equal(t, "text/plain", got.MimeType)
				assert.Equal(t, int64(len(content)), got.Size)
				assert.Equal(t, "/api/v1/chat/attachments/"+got.ID, got.URL)

				stored, err := f.art.GetAttachment(context.Background(), got.ID)
				require.NoError(t, err)
				assert.Equal(t, artifacts.ScopeKindUpload, stored.ScopeKind)
				assert.Equal(t, rc.wantOwnerKind, stored.OwnerKind)
				assert.Equal(t, rc.wantOwnerRef(f), stored.OwnerRef)
			})

			t.Run("too_large", func(t *testing.T) {
				f := newSendFixture(t)
				f.srv.SetArtifactStore(failCreatePublishedStore{Store: f.art, err: artifacts.ErrAttachmentTooLarge})
				t.Cleanup(func() { f.srv.SetArtifactStore(f.art) })

				rec := rc.upload(t, f, "notes.txt", "hello")
				require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				resp := decodeUploadRouteResponse(t, rec)
				assert.Empty(t, resp.Attachments)
				require.Equal(t, []attachmentUploadFailure{
					{Name: "notes.txt", Error: rc.wantTooLargeFn(f)},
				}, resp.Failures)
			})

			t.Run("bad_name", func(t *testing.T) {
				f := newSendFixture(t)
				f.srv.SetArtifactStore(failCreatePublishedStore{Store: f.art, err: artifacts.ErrAttachmentName})
				t.Cleanup(func() { f.srv.SetArtifactStore(f.art) })

				rec := rc.upload(t, f, "notes.txt", "hello")
				require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				resp := decodeUploadRouteResponse(t, rec)
				assert.Empty(t, resp.Attachments)
				require.Equal(t, []attachmentUploadFailure{
					{Name: "notes.txt", Error: "invalid filename"},
				}, resp.Failures)
			})

			t.Run("store_error", func(t *testing.T) {
				f := newSendFixture(t)
				f.srv.SetArtifactStore(failCreatePublishedStore{Store: f.art, err: errors.New("db write failed")})
				t.Cleanup(func() { f.srv.SetArtifactStore(f.art) })

				rec := rc.upload(t, f, "notes.txt", "hello")
				require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
				resp := decodeUploadRouteResponse(t, rec)
				assert.Empty(t, resp.Attachments)
				require.Equal(t, []attachmentUploadFailure{
					{Name: "notes.txt", Error: "upload failed"},
				}, resp.Failures)
				assert.NotContains(t, rec.Body.String(), "db write failed")
			})
		})
	}
}
