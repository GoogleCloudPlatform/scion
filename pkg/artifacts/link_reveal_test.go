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
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// testLinkCipher is a self-contained AES-256-GCM LinkTokenCipher with AAD bound
// to (artifactID, linkID) for pkg/artifacts tests (keeps pkg/artifacts decoupled
// from pkg/hub/internal/linkcipher).
type testLinkCipher struct {
	key        []byte
	sealErr    error
	openErr    error
	openReturn string
}

func newTestLinkCipher(t *testing.T) *testLinkCipher {
	t.Helper()
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return &testLinkCipher{key: k}
}

func (c *testLinkCipher) Seal(artifactID, linkID, plaintextToken string) (string, error) {
	if c.sealErr != nil {
		return "", c.sealErr
	}
	block, err := aes.NewCipher(c.key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	aad := []byte("test-aad:" + artifactID + ":" + linkID)
	ct := gcm.Seal(nonce, nonce, []byte(plaintextToken), aad)
	return "alt:v1:k1:dek:" + base64.RawURLEncoding.EncodeToString(ct), nil
}

func (c *testLinkCipher) Open(artifactID, linkID, envelope string) (string, error) {
	if c.openErr != nil {
		return "", c.openErr
	}
	if c.openReturn != "" {
		return c.openReturn, nil
	}
	parts := strings.Split(envelope, ":")
	if len(parts) != 5 || parts[0] != "alt" || parts[1] != "v1" {
		return "", ErrInvalidLinkEnvelope
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[4])
	if err != nil {
		return "", ErrInvalidLinkEnvelope
	}
	block, err := aes.NewCipher(c.key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize()+gcm.Overhead() {
		return "", ErrInvalidLinkEnvelope
	}
	aad := []byte("test-aad:" + artifactID + ":" + linkID)
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], aad)
	if err != nil {
		return "", ErrInvalidLinkEnvelope
	}
	return string(plain), nil
}

func revealPath(id, linkID string) string {
	return "/api/v1/artifacts/" + id + "/links/" + linkID + "/reveal"
}

func TestLinkReveal_RoundTripAndAntiCacheHeaders(t *testing.T) {
	f, id := newLinkFixture(t)
	c := newTestLinkCipher(t)
	f.svc.SetLinkTokenCipher(c)

	rec, created := f.mintLink(userU, id, `{"ttlHours":24}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	// Anti-caching headers on create (SEC-5).
	if got := rec.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("create Cache-Control = %q, want private, no-store", got)
	}
	if got := rec.Header().Get("Pragma"); got != "no-cache" {
		t.Fatalf("create Pragma = %q, want no-cache", got)
	}
	if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("create Referrer-Policy = %q, want no-referrer", got)
	}
	if !created.Link.Retrievable || !created.Link.CanReveal || !created.Link.CanExtend {
		t.Fatalf("create LinkInfo flags = %+v, want all true", created.Link)
	}

	token, _ := strings.CutPrefix(created.URL, RouteShared)
	var storedEnc string
	if err := f.db.QueryRow(`SELECT encrypted_token FROM artifact_grant WHERE id = ?`, created.Link.ID).Scan(&storedEnc); err != nil {
		t.Fatalf("select encrypted_token: %v", err)
	}
	if !strings.HasPrefix(storedEnc, "alt:v1:") || strings.Contains(storedEnc, token) {
		t.Fatalf("encrypted_token = %q, want alt:v1: without plaintext", storedEnc)
	}

	// GET /links returns metadata flags only — never token or ciphertext.
	listRec := f.do(&userU, http.MethodGet, linksPath(id), nil, nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", listRec.Code, listRec.Body.String())
	}
	if strings.Contains(listRec.Body.String(), token) || strings.Contains(listRec.Body.String(), storedEnc) {
		t.Fatal("GET /links leaked token or ciphertext")
	}
	listResp := decodeInto[LinkListResponse](t, listRec)
	if len(listResp.Links) != 1 || !listResp.Links[0].Retrievable || !listResp.Links[0].CanReveal || !listResp.Links[0].CanExtend {
		t.Fatalf("list Links = %+v, want 1 retrievable/canReveal/canExtend link", listResp.Links)
	}

	// POST /reveal returns the exact original URL and anti-caching headers.
	revRec := f.do(&userU, http.MethodPost, revealPath(id, created.Link.ID), nil, nil)
	if revRec.Code != http.StatusOK {
		t.Fatalf("reveal: %d %s", revRec.Code, revRec.Body.String())
	}
	if got := revRec.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("reveal Cache-Control = %q", got)
	}
	if got := revRec.Header().Get("Pragma"); got != "no-cache" {
		t.Fatalf("reveal Pragma = %q", got)
	}
	if got := revRec.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("reveal Referrer-Policy = %q", got)
	}
	revResp := decodeInto[RevealLinkResponse](t, revRec)
	if revResp.URL != created.URL {
		t.Fatalf("reveal URL = %q, want %q", revResp.URL, created.URL)
	}

	// Verify link_revealed event was recorded with linkId and without token.
	var evDetail string
	if err := f.db.QueryRow(`SELECT detail FROM artifact_event WHERE artifact_id = ? AND action = ?`, id, EventLinkRevealed).Scan(&evDetail); err != nil {
		t.Fatalf("select link_revealed event: %v", err)
	}
	if !strings.Contains(evDetail, created.Link.ID) || strings.Contains(evDetail, token) || strings.Contains(evDetail, storedEnc) {
		t.Fatalf("unexpected link_revealed detail: %s", evDetail)
	}

	// Shared read with revealed URL works.
	shRec := f.shared(revResp.URL, "203.0.113.10:1234")
	if shRec.Code != http.StatusSeeOther {
		t.Fatalf("shared read with revealed URL: %d %s", shRec.Code, shRec.Body.String())
	}
}

func TestLinkReveal_TokenNeverInLogsEventsOrErrors(t *testing.T) {
	f, id := newLinkFixture(t)
	c := newTestLinkCipher(t)
	f.svc.SetLinkTokenCipher(c)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.svc.SetLogger(func() *slog.Logger { return logger })

	token, created := f.mustMintLink(userU, id, `{"ttlHours":24}`)
	hash := LinkTokenHash(token)
	var storedEnc string
	if err := f.db.QueryRow(`SELECT encrypted_token FROM artifact_grant WHERE id = ?`, created.Link.ID).Scan(&storedEnc); err != nil {
		t.Fatalf("select encrypted_token: %v", err)
	}

	// Successful reveal.
	if rec := f.do(&userU, http.MethodPost, revealPath(id, created.Link.ID), nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("reveal: %d %s", rec.Code, rec.Body.String())
	}

	// Decrypt error path.
	c.openErr = errors.New("decrypt failed")
	errRec := f.do(&userU, http.MethodPost, revealPath(id, created.Link.ID), nil, nil)
	if errRec.Code != http.StatusInternalServerError {
		t.Fatalf("reveal on decrypt error: %d %s", errRec.Code, errRec.Body.String())
	}
	c.openErr = nil

	// Check logs, error body, and all events for token/hash/ciphertext leaks.
	logs := logBuf.String()
	for _, secretStr := range []string{token, hash, storedEnc} {
		if strings.Contains(logs, secretStr) {
			t.Fatalf("decision log leaked %q:\n%s", secretStr, logs)
		}
		if strings.Contains(errRec.Body.String(), secretStr) {
			t.Fatalf("error body leaked %q: %s", secretStr, errRec.Body.String())
		}
	}
	// Route template must not contain raw link ID.
	if strings.Contains(logs, created.Link.ID) {
		t.Fatalf("decision log leaked raw link ID %s:\n%s", created.Link.ID, logs)
	}
	if !strings.Contains(logs, "/links/{linkId}/reveal") {
		t.Fatalf("decision log missing templated reveal route:\n%s", logs)
	}
}

func TestLinkReveal_AuthzCreatorOnlyAgentAndNonReader(t *testing.T) {
	f, id := newLinkFixture(t)
	f.svc.SetLinkTokenCipher(newTestLinkCipher(t))

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.svc.SetLogger(func() *slog.Logger { return logger })

	// Give otherUser an admin grant on the artifact.
	otherUser := principal{PrincipalKindUser, "other-manager", ""}
	if rec, _ := f.putGrant(userU, id, SubjectPrincipal, PrincipalRef(otherUser.kind, otherUser.ref), GrantAdmin); rec.Code != http.StatusCreated {
		t.Fatalf("put admin grant: %d %s", rec.Code, rec.Body.String())
	}

	_, created := f.mustMintLink(userU, id, `{"ttlHours":24}`)

	// Non-creator manager sees retrievable=true, canReveal=false, canExtend=false in GET /links.
	listRec := f.do(&otherUser, http.MethodGet, linksPath(id), nil, nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("other manager list: %d %s", listRec.Code, listRec.Body.String())
	}
	listResp := decodeInto[LinkListResponse](t, listRec)
	if len(listResp.Links) != 1 || !listResp.Links[0].Retrievable || listResp.Links[0].CanReveal || listResp.Links[0].CanExtend {
		t.Fatalf("non-creator LinkInfo = %+v, want retrievable=true, canReveal=false, canExtend=false", listResp.Links)
	}

	// Non-creator manager is refused with 403 and WARN decision log.
	revRec := f.do(&otherUser, http.MethodPost, revealPath(id, created.Link.ID), nil, nil)
	if revRec.Code != http.StatusForbidden {
		t.Fatalf("non-creator reveal: %d %s, want 403", revRec.Code, revRec.Body.String())
	}
	if !strings.Contains(logBuf.String(), logReasonNotLinkCreator) {
		t.Fatalf("expected %s in decision log:\n%s", logReasonNotLinkCreator, logBuf.String())
	}
	var revealEvents int
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM artifact_event WHERE artifact_id = ? AND action = ?`, id, EventLinkRevealed).Scan(&revealEvents)
	if revealEvents != 0 {
		t.Fatalf("link_revealed events = %d, want 0 after refusal", revealEvents)
	}

	// Agent (even if it can read) gets 403 with agentAdminForbiddenMessage.
	agentRec := f.do(&agentA, http.MethodPost, revealPath(id, created.Link.ID), nil, nil)
	if agentRec.Code != http.StatusForbidden || !strings.Contains(agentRec.Body.String(), "agents cannot share") {
		t.Fatalf("agent reveal: %d %s, want 403 agent forbidden", agentRec.Code, agentRec.Body.String())
	}

	// Non-reader gets uniform 404.
	outsider := principal{PrincipalKindUser, "outsider", ""}
	if rec := f.do(&outsider, http.MethodPost, revealPath(id, created.Link.ID), nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("outsider reveal: %d %s, want 404", rec.Code, rec.Body.String())
	}

	// Non-canonical linkId gets 404.
	if rec := f.do(&userU, http.MethodPost, revealPath(id, "not-a-uuid"), nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("bad linkId reveal: %d %s, want 404", rec.Code, rec.Body.String())
	}

	// Non-POST gets 405 Allow: POST.
	if rec := f.do(&userU, http.MethodGet, revealPath(id, created.Link.ID), nil, nil); rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("GET reveal: %d Allow=%q, want 405 POST", rec.Code, rec.Header().Get("Allow"))
	}
}

func TestLinkReveal_PreChangeNullNoCipherAndSealError(t *testing.T) {
	f, id := newLinkFixture(t)

	// Without LinkTokenCipher: CreateLink creates hash-only link (encrypted_token IS NULL).
	token, created := f.mustMintLink(userU, id, `{"ttlHours":24}`)
	if created.Link.Retrievable || created.Link.CanReveal || !created.Link.CanExtend {
		t.Fatalf("no-cipher create LinkInfo = %+v", created.Link)
	}
	var nullCount int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM artifact_grant WHERE id = ? AND encrypted_token IS NULL`, created.Link.ID).Scan(&nullCount); err != nil || nullCount != 1 {
		t.Fatalf("expected encrypted_token IS NULL, count=%d err=%v", nullCount, err)
	}

	// Non-creator still gets 403 (NOT 409) when cipher is nil (SEC-V2-1).
	otherUser := principal{PrincipalKindUser, "other-mgr", ""}
	_, _ = f.putGrant(userU, id, SubjectPrincipal, PrincipalRef(otherUser.kind, otherUser.ref), GrantAdmin)
	if rec := f.do(&otherUser, http.MethodPost, revealPath(id, created.Link.ID), nil, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("non-creator reveal without cipher: %d %s, want 403", rec.Code, rec.Body.String())
	}

	// Creator gets 409 link_not_retrievable.
	revRec := f.do(&userU, http.MethodPost, revealPath(id, created.Link.ID), nil, nil)
	if revRec.Code != http.StatusConflict || !strings.Contains(revRec.Body.String(), "link_not_retrievable") {
		t.Fatalf("pre-change reveal: %d %s, want 409 link_not_retrievable", revRec.Code, revRec.Body.String())
	}
	// Pre-change link still works for shared read.
	if shRec := f.shared(RouteShared+token, "203.0.113.11:1234"); shRec.Code != http.StatusSeeOther {
		t.Fatalf("shared read of pre-change link: %d", shRec.Code)
	}

	// With cipher configured, a Seal error fails closed with 500 and inserts no row.
	c := newTestLinkCipher(t)
	c.sealErr = errors.New("kms down")
	f.svc.SetLinkTokenCipher(c)
	failRec, _ := f.mintLink(userU, id, `{"ttlHours":24}`)
	if failRec.Code != http.StatusInternalServerError {
		t.Fatalf("create on Seal error: %d %s, want 500", failRec.Code, failRec.Body.String())
	}
	var totalLinks int
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM artifact_grant WHERE artifact_id = ? AND subject_kind = 'link'`, id).Scan(&totalLinks)
	if totalLinks != 1 {
		t.Fatalf("total links after failed Seal = %d, want 1", totalLinks)
	}
}

func TestLinkReveal_ExpiryRevokeAndReservedRows(t *testing.T) {
	f, id := newLinkFixture(t)
	f.svc.SetLinkTokenCipher(newTestLinkCipher(t))

	// Expired link: reveal returns 404 AND deletes the row/ciphertext.
	_, expLink := f.mustMintLink(userU, id, `{"ttlHours":24}`)
	f.exec(t, `UPDATE artifact_grant SET expires_at = ? WHERE id = ?`, linkPast(), expLink.Link.ID)
	if rec := f.do(&userU, http.MethodPost, revealPath(id, expLink.Link.ID), nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expired reveal: %d %s, want 404", rec.Code, rec.Body.String())
	}
	var remaining int
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM artifact_grant WHERE id = ?`, expLink.Link.ID).Scan(&remaining)
	if remaining != 0 {
		t.Fatalf("expired link row still present after reveal (count=%d)", remaining)
	}

	// Null expires_at malformed row -> 404 (SEC-V2-1).
	_, nullExpLink := f.mustMintLink(userU, id, `{"ttlHours":24}`)
	f.exec(t, `UPDATE artifact_grant SET expires_at = NULL WHERE id = ?`, nullExpLink.Link.ID)
	if rec := f.do(&userU, http.MethodPost, revealPath(id, nullExpLink.Link.ID), nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("null-expiry reveal: %d %s, want 404", rec.Code, rec.Body.String())
	}

	// Revoked link -> row deleted, reveal returns 404.
	_, revLink := f.mustMintLink(userU, id, `{"ttlHours":24}`)
	if rec := f.do(&userU, http.MethodDelete, linksPath(id)+"/"+revLink.Link.ID, nil, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.do(&userU, http.MethodPost, revealPath(id, revLink.Link.ID), nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("revoked reveal: %d %s, want 404", rec.Code, rec.Body.String())
	}

	// Reserved creator & non-read permission rows excluded from list and reveal (SEC-4).
	_, resLink := f.mustMintLink(userU, id, `{"ttlHours":24}`)
	f.exec(t, `UPDATE artifact_grant SET created_by_ref = ? WHERE id = ?`, SponsorReviewCreator, resLink.Link.ID)
	if rec := f.do(&userU, http.MethodPost, revealPath(id, resLink.Link.ID), nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("reserved-creator reveal: %d %s, want 404", rec.Code, rec.Body.String())
	}
	_, writeLink := f.mustMintLink(userU, id, `{"ttlHours":24}`)
	f.exec(t, `UPDATE artifact_grant SET permission = ? WHERE id = ?`, GrantWrite, writeLink.Link.ID)
	if rec := f.do(&userU, http.MethodPost, revealPath(id, writeLink.Link.ID), nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("non-read link reveal: %d %s, want 404", rec.Code, rec.Body.String())
	}
	listResp := decodeInto[LinkListResponse](t, f.do(&userU, http.MethodGet, linksPath(id), nil, nil))
	if len(listResp.Links) != 0 {
		t.Fatalf("expected 0 listed links (reserved/non-read/null-exp excluded), got %+v", listResp.Links)
	}
}

func TestLinkReveal_TamperedAADAndHashMismatch(t *testing.T) {
	f, id := newLinkFixture(t)
	c := newTestLinkCipher(t)
	f.svc.SetLinkTokenCipher(c)

	_, l1 := f.mustMintLink(userU, id, `{"ttlHours":24}`)
	_, l2 := f.mustMintLink(userU, id, `{"ttlHours":24}`)

	// Swap encrypted_token from l2 into l1 -> AAD mismatch -> 500, no event.
	var enc2 string
	_ = f.db.QueryRow(`SELECT encrypted_token FROM artifact_grant WHERE id = ?`, l2.Link.ID).Scan(&enc2)
	f.exec(t, `UPDATE artifact_grant SET encrypted_token = ? WHERE id = ?`, enc2, l1.Link.ID)
	if rec := f.do(&userU, http.MethodPost, revealPath(id, l1.Link.ID), nil, nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("AAD-swapped reveal: %d %s, want 500", rec.Code, rec.Body.String())
	}

	// Hash mismatch on decrypted token -> 500, no event.
	c.openReturn = "wrong-token-value-does-not-match-subject-ref"
	if rec := f.do(&userU, http.MethodPost, revealPath(id, l2.Link.ID), nil, nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("hash-mismatch reveal: %d %s, want 500", rec.Code, rec.Body.String())
	}
	var events int
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM artifact_event WHERE artifact_id = ? AND action = ?`, id, EventLinkRevealed).Scan(&events)
	if events != 0 {
		t.Fatalf("link_revealed events = %d, want 0 after failed decrypt/hash check", events)
	}
}

func TestLinkReveal_RateLimited(t *testing.T) {
	f, id := newLinkFixture(t)
	f.svc.SetLinkTokenCipher(newTestLinkCipher(t))
	fixed := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	f.svc.principalLimiter = newPrincipalLimiter(func() time.Time { return fixed })

	_, created := f.mustMintLink(userU, id, `{"ttlHours":24}`)
	for i := range 10 {
		rec := f.do(&userU, http.MethodPost, revealPath(id, created.Link.ID), nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("reveal %d: %d %s, want 200", i, rec.Code, rec.Body.String())
		}
	}
	rec := f.do(&userU, http.MethodPost, revealPath(id, created.Link.ID), nil, nil)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("11th reveal: %d Retry-After=%q, want 429 with Retry-After", rec.Code, rec.Header().Get("Retry-After"))
	}
}

func TestLinkReveal_ConcurrentSQLite(t *testing.T) {
	f, id := newLinkFixture(t)
	f.svc.SetLinkTokenCipher(newTestLinkCipher(t))
	f.svc.principalLimiter = newPrincipalLimiter(func() time.Time { return time.Now() })

	token, created := f.mustMintLink(userU, id, `{"ttlHours":24}`)
	const n = 8
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := f.do(&userU, http.MethodPost, revealPath(id, created.Link.ID), nil, nil)
			if rec.Code != http.StatusOK {
				errs <- errors.New(rec.Body.String())
				return
			}
			var resp RevealLinkResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				errs <- err
				return
			}
			if resp.URL != RouteShared+token {
				errs <- errors.New("revealed URL mismatch")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent reveal failed: %v", err)
	}
}

var _ = httptest.NewRecorder
var _ = context.Background
