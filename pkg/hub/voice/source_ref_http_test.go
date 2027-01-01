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

package voice

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/sourceref"
)

type stubSourceRefDeps struct {
	enabled bool
	admit   AdmitResult
	resolve func(ctx context.Context, snap AuthSnapshot, liveMessageID string) (*sourceref.View, bool)
}

func (d stubSourceRefDeps) ExperimentEnabled() bool { return d.enabled }
func (d stubSourceRefDeps) AdmitUserRequest(_ *http.Request) AdmitResult {
	return d.admit
}
func (d stubSourceRefDeps) ResolveAuthorizedSourceRefForLiveMessage(ctx context.Context, snap AuthSnapshot, liveMessageID string) (*sourceref.View, bool) {
	if d.resolve == nil {
		return nil, false
	}
	return d.resolve(ctx, snap, liveMessageID)
}

func TestSourceRefHTTPHandler(t *testing.T) {
	liveID := uuid.NewString()
	srcConvID := uuid.NewString()
	srcMsgID := uuid.NewString()
	projID := uuid.NewString()
	topicID := uuid.NewString()
	wantView := &sourceref.View{
		ConversationID:   srcConvID,
		MessageID:        srcMsgID,
		ConversationKind: sourceref.KindThread,
		ConversationKey:  topicID,
		ProjectID:        projID,
		ProjectSlug:      "scion",
		ConversationName: "triage",
		SenderName:       "Alice",
		CreatedAt:        time.Date(2026, 12, 31, 18, 0, 0, 0, time.UTC),
		Permalink:        sourceref.ThreadPermalink(projID, topicID, srcMsgID),
		Excerpt:          "Original question in thread",
	}

	okAdmit := AdmitResult{
		Status:   http.StatusOK,
		Snapshot: AuthSnapshot{UserID: uuid.NewString()},
	}

	t.Run("experiment disabled returns 404 no-store", func(t *testing.T) {
		h := NewSourceRefHTTPHandler(stubSourceRefDeps{enabled: false, admit: okAdmit})
		req := httptest.NewRequest(http.MethodGet, "/api/v1/voice/source-ref/"+liveID, nil)
		rec := httptest.NewRecorder()
		h.HandleGetSourceRef(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", rec.Code)
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
		}
	})

	t.Run("cross-site rejected with 403 no-store", func(t *testing.T) {
		h := NewSourceRefHTTPHandler(stubSourceRefDeps{enabled: true, admit: okAdmit})
		req := httptest.NewRequest(http.MethodGet, "/api/v1/voice/source-ref/"+liveID, nil)
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		rec := httptest.NewRecorder()
		h.HandleGetSourceRef(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
		}
	})

	t.Run("invalid UUID returns 404 source_unavailable", func(t *testing.T) {
		h := NewSourceRefHTTPHandler(stubSourceRefDeps{enabled: true, admit: okAdmit})
		req := httptest.NewRequest(http.MethodGet, "/api/v1/voice/source-ref/not-a-uuid", nil)
		rec := httptest.NewRecorder()
		h.HandleGetSourceRef(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", rec.Code)
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
		}
	})

	t.Run("revoked or unavailable returns 404 source_unavailable", func(t *testing.T) {
		h := NewSourceRefHTTPHandler(stubSourceRefDeps{
			enabled: true,
			admit:   okAdmit,
			resolve: func(context.Context, AuthSnapshot, string) (*sourceref.View, bool) {
				return nil, false
			},
		})
		req := httptest.NewRequest(http.MethodGet, "/api/v1/voice/source-ref/"+liveID, nil)
		rec := httptest.NewRecorder()
		h.HandleGetSourceRef(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", rec.Code)
		}
	})

	t.Run("authorized returns 200 with canonical view and excerpt", func(t *testing.T) {
		h := NewSourceRefHTTPHandler(stubSourceRefDeps{
			enabled: true,
			admit:   okAdmit,
			resolve: func(_ context.Context, _ AuthSnapshot, gotID string) (*sourceref.View, bool) {
				if gotID != liveID {
					t.Errorf("gotID = %q, want %q", gotID, liveID)
				}
				return wantView, true
			},
		})
		req := httptest.NewRequest(http.MethodGet, "/api/v1/voice/source-ref/"+liveID, nil)
		rec := httptest.NewRecorder()
		h.HandleGetSourceRef(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
		}
		var got sourceref.View
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if got.Permalink != wantView.Permalink || got.Excerpt != wantView.Excerpt || got.MessageID != wantView.MessageID {
			t.Fatalf("got %+v, want %+v", got, wantView)
		}
	})
}
