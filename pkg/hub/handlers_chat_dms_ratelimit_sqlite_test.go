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
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type countingListDMsWebChatStore struct {
	WebChatStore
	listDMsCalls atomic.Int64
}

func (s *countingListDMsWebChatStore) ListDMs(ctx context.Context, userID string) ([]WebChatDM, error) {
	s.listDMsCalls.Add(1)
	return s.WebChatStore.ListDMs(ctx, userID)
}

func TestHandleChatDMs_RateLimitPreventsStoreStorm(t *testing.T) {
	srv, s, wcs, _, _ := setupSendTest(t)
	countingWCS := &countingListDMsWebChatStore{WebChatStore: wcs}
	srv.SetWebChatStore(countingWCS)

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	srv.chatDMsLimiter = newChatDMsLimiterWithParams(60, 3, 2, func() time.Time { return now })

	// Burst of 3 succeeds and queries the store 3 times.
	for i := 0; i < 3; i++ {
		rec := doRequest(t, srv, http.MethodGet, "/api/v1/chat/dms", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d: status = %d, want 200 (%s)", i+1, rec.Code, rec.Body.String())
		}
	}
	if got := countingWCS.listDMsCalls.Load(); got != 3 {
		t.Fatalf("ListDMs calls after burst = %d, want 3", got)
	}

	// Next 5 requests from the same user are rejected with 429 before touching the store.
	for i := 0; i < 5; i++ {
		rec := doRequest(t, srv, http.MethodGet, "/api/v1/chat/dms", nil)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("storm request %d: status = %d, want 429 (%s)", i+1, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Retry-After") == "" {
			t.Fatalf("storm request %d: missing Retry-After header", i+1)
		}
		var errBody struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil {
			t.Fatalf("decode error body: %v", err)
		}
		if errBody.Error.Code != ErrCodeRateLimited {
			t.Fatalf("error code = %q, want %q", errBody.Error.Code, ErrCodeRateLimited)
		}
	}
	if got := countingWCS.listDMsCalls.Load(); got != 3 {
		t.Fatalf("ListDMs calls after rejected storm = %d, want 3 (no store hits)", got)
	}

	// A different user is unaffected by DevUserID's rate limit.
	otherUser := &store.User{
		ID:          "11111111-1111-4111-8111-111111111111",
		Email:       "other@example.com",
		DisplayName: "Other",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	if err := s.CreateUser(context.Background(), otherUser); err != nil {
		t.Fatalf("create other user: %v", err)
	}
	recOther := doRequestAsUser(t, srv, otherUser, http.MethodGet, "/api/v1/chat/dms", nil)
	if recOther.Code != http.StatusOK {
		t.Fatalf("other user status = %d, want 200 (%s)", recOther.Code, recOther.Body.String())
	}

	// Advancing the clock refills tokens and DevUserID can query again.
	now = now.Add(time.Second)
	recRefilled := doRequest(t, srv, http.MethodGet, "/api/v1/chat/dms", nil)
	if recRefilled.Code != http.StatusOK {
		t.Fatalf("refilled status = %d, want 200 (%s)", recRefilled.Code, recRefilled.Body.String())
	}
}

func TestHandleChatDMs_ConcurrencyCapRejectsBeforeStore(t *testing.T) {
	srv, _, wcs, _, _ := setupSendTest(t)
	countingWCS := &countingListDMsWebChatStore{WebChatStore: wcs}
	srv.SetWebChatStore(countingWCS)

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	srv.chatDMsLimiter = newChatDMsLimiterWithParams(60, 20, 1, func() time.Time { return now })

	// Simulate 1 request already in flight for DevUserID.
	release, dec := srv.chatDMsLimiter.Acquire(DevUserID)
	if !dec.Allowed {
		t.Fatalf("initial Acquire failed: %+v", dec)
	}
	defer release()

	// Concurrent request is immediately rejected with 429 before touching SQLite.
	rec := doRequest(t, srv, http.MethodGet, "/api/v1/chat/dms", nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("concurrent status = %d, want 429 (%s)", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("missing Retry-After header on concurrency rejection")
	}
	if got := countingWCS.listDMsCalls.Load(); got != 0 {
		t.Fatalf("ListDMs calls while capped = %d, want 0", got)
	}

	// Releasing the in-flight slot allows the next request through.
	release()
	recOK := doRequest(t, srv, http.MethodGet, "/api/v1/chat/dms", nil)
	if recOK.Code != http.StatusOK {
		t.Fatalf("after release status = %d, want 200 (%s)", recOK.Code, recOK.Body.String())
	}
	if got := countingWCS.listDMsCalls.Load(); got != 1 {
		t.Fatalf("ListDMs calls after release = %d, want 1", got)
	}
}
