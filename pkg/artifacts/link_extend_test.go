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

package artifacts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func extendPath(id, linkID string) string {
	return "/api/v1/artifacts/" + id + "/links/" + linkID + "/extend"
}

func TestLinkExtend_CapClampAndAuthz(t *testing.T) {
	f, id := newLinkFixture(t)
	f.svc.SetLinkTokenCipher(newTestLinkCipher(t))

	baseNow := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	now := baseNow
	f.svc.nowFn = func() time.Time { return now }

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.svc.SetLogger(func() *slog.Logger { return logger })

	// Configure LinkMaxTTL > 30 days (60 days) to prove HardMaxLinkExtendTTL (720h) still holds.
	f.svc.SetLimits(func(context.Context) Limits {
		return Limits{LinkDefaultTTL: 24 * time.Hour, LinkMaxTTL: 60 * 24 * time.Hour}
	})

	token, created := f.mustMintLink(userU, id, `{"ttlHours":24}`)

	// GET /links reports maxExtendTtlHours capped at 720 even when maxTtlHours is 1440.
	listResp := decodeInto[LinkListResponse](t, f.do(&userU, http.MethodGet, linksPath(id), nil, nil))
	if listResp.MaxTTLHours != 1440 || listResp.MaxExtendTTLHours != 720 {
		t.Fatalf("list lifetimes = (max=%d, maxExtend=%d), want (1440, 720)", listResp.MaxTTLHours, listResp.MaxExtendTTLHours)
	}

	// ttlHours > 720 rejected with 400 ttl_too_long.
	if rec := f.do(&userU, http.MethodPost, extendPath(id, created.Link.ID), []byte(`{"ttlHours":721}`), map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "ttl_too_long") {
		t.Fatalf("extend 721h: %d %s, want 400 ttl_too_long", rec.Code, rec.Body.String())
	}

	// ttlHours <= 0 rejected with 400 bad_request.
	if rec := f.do(&userU, http.MethodPost, extendPath(id, created.Link.ID), []byte(`{"ttlHours":0}`), map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("extend 0h: %d %s, want 400", rec.Code, rec.Body.String())
	}

	// Valid extension to 168h (7d).
	extRec := f.do(&userU, http.MethodPost, extendPath(id, created.Link.ID), []byte(`{"ttlHours":168}`), map[string]string{"Content-Type": "application/json"})
	if extRec.Code != http.StatusOK {
		t.Fatalf("extend 168h: %d %s", extRec.Code, extRec.Body.String())
	}
	if strings.Contains(extRec.Body.String(), token) {
		t.Fatal("extend response must never include token")
	}
	extResp := decodeInto[ExtendLinkResponse](t, extRec)
	if !extResp.Link.ExpiresAt.Equal(baseNow.Add(168 * time.Hour)) {
		t.Fatalf("extended expiresAt = %v, want %v", extResp.Link.ExpiresAt, baseNow.Add(168*time.Hour))
	}
	if !extResp.PreviousExpiresAt.Equal(created.Link.ExpiresAt) || extResp.ClampedToArtifactExpiry {
		t.Fatalf("extend resp = %+v", extResp)
	}

	// Attempting to shorten (e.g. 48h when current expiry is 168h from now) -> 400 cannot_shorten_link.
	if rec := f.do(&userU, http.MethodPost, extendPath(id, created.Link.ID), []byte(`{"ttlHours":48}`), map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "cannot_shorten_link") {
		t.Fatalf("shorten: %d %s, want 400 cannot_shorten_link", rec.Code, rec.Body.String())
	}

	// Stricter operator LinkMaxTTL (e.g. 72h) overrides 720h.
	f.svc.SetLimits(func(context.Context) Limits {
		return Limits{LinkDefaultTTL: 24 * time.Hour, LinkMaxTTL: 72 * time.Hour}
	})
	if rec := f.do(&userU, http.MethodPost, extendPath(id, created.Link.ID), []byte(`{"ttlHours":100}`), map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "ttl_too_long") {
		t.Fatalf("extend above operator limit: %d %s, want 400 ttl_too_long", rec.Code, rec.Body.String())
	}
	f.svc.SetLimits(func(context.Context) Limits {
		return Limits{LinkDefaultTTL: 24 * time.Hour, LinkMaxTTL: 30 * 24 * time.Hour}
	})

	// Clamp to artifact.expires_at (set artifact expiry to baseNow + 200h).
	artExp := baseNow.Add(200 * time.Hour)
	f.exec(t, `UPDATE artifact SET expires_at = ? WHERE id = ?`, artExp.Format(sqliteTimeLayout), id)
	clampRec := f.do(&userU, http.MethodPost, extendPath(id, created.Link.ID), []byte(`{"ttlHours":720}`), map[string]string{"Content-Type": "application/json"})
	if clampRec.Code != http.StatusOK {
		t.Fatalf("clamped extend: %d %s", clampRec.Code, clampRec.Body.String())
	}
	clampResp := decodeInto[ExtendLinkResponse](t, clampRec)
	if !clampResp.ClampedToArtifactExpiry || !clampResp.Link.ExpiresAt.Equal(artExp) {
		t.Fatalf("clamped extend resp = %+v, want clamped=true exp=%v", clampResp, artExp)
	}

	// Extending again when already at artifact expiry -> 409 link_at_artifact_expiry.
	if rec := f.do(&userU, http.MethodPost, extendPath(id, created.Link.ID), []byte(`{"ttlHours":720}`), map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "link_at_artifact_expiry") {
		t.Fatalf("at-artifact-expiry extend: %d %s, want 409 link_at_artifact_expiry", rec.Code, rec.Body.String())
	}

	// Non-creator manager refused with 403 + WARN log.
	otherUser := principal{PrincipalKindUser, "other-mgr", ""}
	_, _ = f.putGrant(userU, id, SubjectPrincipal, PrincipalRef(otherUser.kind, otherUser.ref), GrantAdmin)
	if rec := f.do(&otherUser, http.MethodPost, extendPath(id, created.Link.ID), []byte(`{"ttlHours":24}`), map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusForbidden {
		t.Fatalf("non-creator extend: %d %s, want 403", rec.Code, rec.Body.String())
	}
	if !strings.Contains(logBuf.String(), logReasonNotLinkCreator) || !strings.Contains(logBuf.String(), "/links/{linkId}/extend") {
		t.Fatalf("decision log missing expected fields:\n%s", logBuf.String())
	}

	// Agent -> 403, outsider -> 404, non-POST -> 405.
	if rec := f.do(&agentA, http.MethodPost, extendPath(id, created.Link.ID), []byte(`{"ttlHours":24}`), map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusForbidden {
		t.Fatalf("agent extend: %d", rec.Code)
	}
	outsider := principal{PrincipalKindUser, "outsider", ""}
	if rec := f.do(&outsider, http.MethodPost, extendPath(id, created.Link.ID), []byte(`{"ttlHours":24}`), map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusNotFound {
		t.Fatalf("outsider extend: %d", rec.Code)
	}
	if rec := f.do(&userU, http.MethodGet, extendPath(id, created.Link.ID), nil, nil); rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("GET extend: %d Allow=%q", rec.Code, rec.Header().Get("Allow"))
	}

	// Pre-change hash-only link (encrypted_token IS NULL) can still be extended by its creator.
	f.svc.SetLinkTokenCipher(nil)
	_, legacy := f.mustMintLink(userU, id, `{"ttlHours":24}`)
	if rec := f.do(&userU, http.MethodPost, extendPath(id, legacy.Link.ID), []byte(`{"ttlHours":48}`), map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusOK {
		t.Fatalf("legacy extend: %d %s", rec.Code, rec.Body.String())
	}

	// Verify link_extended audit events were recorded without token.
	var evCount int
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM artifact_event WHERE artifact_id = ? AND action = ?`, id, EventLinkExtended).Scan(&evCount)
	if evCount != 3 {
		t.Fatalf("link_extended event count = %d, want 3", evCount)
	}

	// Advancing the service clock to artExp makes the artifact unreadable (404).
	now = artExp
	if rec := f.do(&userU, http.MethodPost, extendPath(id, created.Link.ID), []byte(`{"ttlHours":24}`), map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusNotFound {
		t.Fatalf("extend after artifact expiry: %d %s, want 404", rec.Code, rec.Body.String())
	}
}

func TestLinkExtend_ExpiryDeletesCiphertextAndReservedExcluded(t *testing.T) {
	f, id := newLinkFixture(t)
	f.svc.SetLinkTokenCipher(newTestLinkCipher(t))

	_, expLink := f.mustMintLink(userU, id, `{"ttlHours":24}`)
	f.exec(t, `UPDATE artifact_grant SET expires_at = ? WHERE id = ?`, linkPast(), expLink.Link.ID)
	if rec := f.do(&userU, http.MethodPost, extendPath(id, expLink.Link.ID), []byte(`{"ttlHours":48}`), map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusNotFound {
		t.Fatalf("expired extend: %d %s, want 404", rec.Code, rec.Body.String())
	}
	var remaining int
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM artifact_grant WHERE id = ?`, expLink.Link.ID).Scan(&remaining)
	if remaining != 0 {
		t.Fatalf("expired link row still present after extend (count=%d)", remaining)
	}

	// Null expires_at -> 404.
	_, nullExp := f.mustMintLink(userU, id, `{"ttlHours":24}`)
	f.exec(t, `UPDATE artifact_grant SET expires_at = NULL WHERE id = ?`, nullExp.Link.ID)
	if rec := f.do(&userU, http.MethodPost, extendPath(id, nullExp.Link.ID), []byte(`{"ttlHours":48}`), map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusNotFound {
		t.Fatalf("null-expiry extend: %d, want 404", rec.Code)
	}

	// Reserved creator -> 404.
	_, resLink := f.mustMintLink(userU, id, `{"ttlHours":24}`)
	f.exec(t, `UPDATE artifact_grant SET created_by_ref = ? WHERE id = ?`, BoundedReviewCreator, resLink.Link.ID)
	if rec := f.do(&userU, http.MethodPost, extendPath(id, resLink.Link.ID), []byte(`{"ttlHours":48}`), map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusNotFound {
		t.Fatalf("reserved-creator extend: %d, want 404", rec.Code)
	}
}

func TestLinkExtend_RateLimited(t *testing.T) {
	f, id := newLinkFixture(t)
	fixed := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	f.svc.nowFn = func() time.Time { return fixed }
	f.svc.principalLimiter = newPrincipalLimiter(func() time.Time { return fixed })

	_, created := f.mustMintLink(userU, id, `{"ttlHours":1}`)
	for i := range 10 {
		body, _ := json.Marshal(ExtendLinkRequest{TTLHours: 2 + i})
		rec := f.do(&userU, http.MethodPost, extendPath(id, created.Link.ID), body, map[string]string{"Content-Type": "application/json"})
		if rec.Code != http.StatusOK {
			t.Fatalf("extend %d: %d %s, want 200", i, rec.Code, rec.Body.String())
		}
	}
	rec := f.do(&userU, http.MethodPost, extendPath(id, created.Link.ID), []byte(`{"ttlHours":24}`), map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("11th extend: %d Retry-After=%q, want 429", rec.Code, rec.Header().Get("Retry-After"))
	}
}

func TestReapExpiredLinks_BoundedDeletionAndDecisionLog(t *testing.T) {
	f, id := newLinkFixture(t)
	f.svc.SetLinkTokenCipher(newTestLinkCipher(t))

	_, l1 := f.mustMintLink(userU, id, `{"ttlHours":24}`)
	_, l2 := f.mustMintLink(userU, id, `{"ttlHours":24}`)
	_, l3 := f.mustMintLink(userU, id, `{"ttlHours":24}`)
	_, live := f.mustMintLink(userU, id, `{"ttlHours":24}`)

	// Expire l1, l2, l3 (leave live unexpired).
	for _, lid := range []string{l1.Link.ID, l2.Link.ID, l3.Link.ID} {
		f.exec(t, `UPDATE artifact_grant SET expires_at = ? WHERE id = ?`, linkPast(), lid)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	n1, err := ReapExpiredLinks(context.Background(), f.store, time.Now(), 2, logger)
	if err != nil || n1 != 2 {
		t.Fatalf("first ReapExpiredLinks = (%d, %v), want (2, nil)", n1, err)
	}
	n2, err := ReapExpiredLinks(context.Background(), f.store, time.Now(), 10, logger)
	if err != nil || n2 != 1 {
		t.Fatalf("second ReapExpiredLinks = (%d, %v), want (1, nil)", n2, err)
	}
	if !strings.Contains(logBuf.String(), logActionLinkReapPass) {
		t.Fatalf("expected %s in reap decision log:\n%s", logActionLinkReapPass, logBuf.String())
	}

	// Only the unexpired link remains.
	var remaining int
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM artifact_grant WHERE artifact_id = ? AND subject_kind = 'link'`, id).Scan(&remaining)
	if remaining != 1 {
		t.Fatalf("remaining link rows = %d, want 1", remaining)
	}
	var liveCount int
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM artifact_grant WHERE id = ?`, live.Link.ID).Scan(&liveCount)
	if liveCount != 1 {
		t.Fatalf("live link missing after reap")
	}
}

func TestLinkExtend_ConcurrentSQLite(t *testing.T) {
	f, id := newLinkFixture(t)
	f.svc.SetLinkTokenCipher(newTestLinkCipher(t))
	f.svc.principalLimiter = newPrincipalLimiter(func() time.Time { return time.Now() })

	_, created := f.mustMintLink(userU, id, `{"ttlHours":1}`)
	const n = 6
	var wg sync.WaitGroup
	errs := make(chan error, n*2)
	for i := range n {
		wg.Add(2)
		go func(step int) {
			defer wg.Done()
			body, _ := json.Marshal(ExtendLinkRequest{TTLHours: 24 + step*24})
			rec := f.do(&userU, http.MethodPost, extendPath(id, created.Link.ID), body, map[string]string{"Content-Type": "application/json"})
			if rec.Code != http.StatusOK && rec.Code != http.StatusBadRequest {
				errs <- errors.New(rec.Body.String())
			}
		}(i)
		go func() {
			defer wg.Done()
			rec := f.do(&userU, http.MethodPost, revealPath(id, created.Link.ID), nil, nil)
			if rec.Code != http.StatusOK {
				errs <- errors.New(rec.Body.String())
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent extend/reveal failed: %v", err)
	}
}
