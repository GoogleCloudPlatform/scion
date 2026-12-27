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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type stubCatalogFetcher struct {
	mu     sync.Mutex
	voices []PresetVoice
	err    error
	calls  int
}

func (f *stubCatalogFetcher) FetchVoices(_ context.Context, _ ProviderMode, _ string) ([]PresetVoice, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return cloneVoices(f.voices), nil
}

type fakeCatalogHandlerDeps struct {
	catalog       *VoiceCatalog
	snap          EffectiveVoiceSnapshot
	sectionRev    int64
	credMeta      CredentialMeta
	userPresets   map[string]map[string]string
	callerID      string
	expEnabled    bool
	originOK      bool
	admit         AdmitResult
	rejectTestAdm bool
	auditErr      error
	auditCalls    int
}

func (d *fakeCatalogHandlerDeps) Catalog() *VoiceCatalog { return d.catalog }
func (d *fakeCatalogHandlerDeps) ReadEffectiveSnapshot(_ context.Context) (EffectiveVoiceSnapshot, int64, bool) {
	return d.snap, d.sectionRev, true
}
func (d *fakeCatalogHandlerDeps) ResolveCredentialMeta(_ context.Context, _ EffectiveVoiceSnapshot, _ int64) CredentialMeta {
	return d.credMeta
}
func (d *fakeCatalogHandlerDeps) ReadUserVoicePreset(_ context.Context, userID, provider string) string {
	if d.userPresets == nil {
		return ""
	}
	return d.userPresets[userID][provider]
}
func (d *fakeCatalogHandlerDeps) CallerID(_ *http.Request) string { return d.callerID }
func (d *fakeCatalogHandlerDeps) ExperimentEnabled() bool         { return d.expEnabled }
func (d *fakeCatalogHandlerDeps) CheckOrigin(_ *http.Request) bool {
	return d.originOK
}
func (d *fakeCatalogHandlerDeps) AdmitUserRequest(_ *http.Request) AdmitResult {
	return d.admit
}
func (d *fakeCatalogHandlerDeps) RejectTestAdminWrite(w http.ResponseWriter, _ *http.Request) bool {
	if d.rejectTestAdm {
		writeJSONError(w, http.StatusForbidden, "test_admin_policy", "test admin denied")
		return true
	}
	return false
}
func (d *fakeCatalogHandlerDeps) AuditCatalogRefresh(_ context.Context, _, _ string) error {
	d.auditCalls++
	return d.auditErr
}

func newTestCatalogHandler(t *testing.T, fetcher *stubCatalogFetcher, now *time.Time) (*CatalogHandler, *fakeCatalogHandlerDeps) {
	t.Helper()
	cat := NewVoiceCatalog(VoiceCatalogConfig{
		Fetchers: map[ProviderMode]CatalogFetcher{
			ProviderModeGemini: fetcher,
		},
		Clock: func() time.Time { return *now },
	})
	deps := &fakeCatalogHandlerDeps{
		catalog: cat,
		snap: EffectiveVoiceSnapshot{
			EffectiveProvider:      ProviderModeGemini,
			EffectiveGeminiModel:   "gemini-4-live",
			EffectiveGeminiVoice:   "Aoede",
			GeminiVoiceSource:      "database",
			GeminiCredentialSource: "hub_secret",
			CredentialConfigured:   true,
		},
		sectionRev: 1,
		credMeta: CredentialMeta{
			Source:     "hub_secret",
			Configured: true,
			Revision: CredentialRevision{
				SectionRevision:  1,
				CredentialSource: "hub_secret",
				SecretID:         "sec-1",
				SecretVersion:    1,
			},
		},
		userPresets: map[string]map[string]string{
			"user-1": {"gemini": "Puck"},
		},
		callerID:   "admin-1",
		expEnabled: true,
		originOK:   true,
		admit: AdmitResult{
			Status:   http.StatusOK,
			Snapshot: AuthSnapshot{UserID: "user-1"},
		},
	}
	return NewCatalogHandler(deps), deps
}

func TestCatalogHandler_AdminListAndSearch(t *testing.T) {
	now := time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)
	fetcher := &stubCatalogFetcher{
		voices: []PresetVoice{
			{ID: "Aoede", DisplayName: "Aoede", Description: "Breezy", Locale: "en-US", Gender: "FEMALE"},
			{ID: "Puck", DisplayName: "Puck", Description: "Upbeat", Locale: "en-US", Gender: "MALE"},
		},
	}
	h, deps := newTestCatalogHandler(t, fetcher, &now)

	// 1. Ready response + in-memory search keeps hub_voice_compatible true even when filtered out.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/voice/voices?q=Puck", nil)
	rec := httptest.NewRecorder()
	h.HandleAdminList(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var resp AdminVoiceCatalogResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Status != CatalogStatusReady || resp.TotalCount != 2 || len(resp.Voices) != 1 || resp.Voices[0].ID != "Puck" {
		t.Fatalf("unexpected search response: %+v", resp)
	}
	if resp.HubDefaultVoice != "Aoede" || !resp.HubVoiceCompatible {
		t.Fatalf("hub_voice_compatible must be evaluated against unfiltered cache: %+v", resp)
	}

	// 2. Rejects unknown query params, overlong q, invalid provider/model.
	for _, urlStr := range []string{
		"/api/v1/admin/voice/voices?url=https://evil.example",
		"/api/v1/admin/voice/voices?q=" + strings.Repeat("a", MaxVoiceSearchQueryRunes+1),
		"/api/v1/admin/voice/voices?provider=unsupported-vendor",
		"/api/v1/admin/voice/voices?model=bad/model",
	} {
		r := httptest.NewRequest(http.MethodGet, urlStr, nil)
		rr := httptest.NewRecorder()
		h.HandleAdminList(rr, r)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("GET %s status = %d, want 400: %s", urlStr, rr.Code, rr.Body.String())
		}
	}

	// 3. Missing credentials returns missing_credentials without calling upstream.
	callsBefore := fetcher.calls
	deps.credMeta = CredentialMeta{Source: "unconfigured", Configured: false}
	r := httptest.NewRequest(http.MethodGet, "/api/v1/admin/voice/voices", nil)
	rr := httptest.NewRecorder()
	h.HandleAdminList(rr, r)
	if rr.Code != http.StatusOK {
		t.Fatalf("missing creds status = %d, want 200", rr.Code)
	}
	var missResp AdminVoiceCatalogResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &missResp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if missResp.Status != CatalogStatusMissingCredentials || missResp.ErrorCode != CatalogErrMissingCredentials {
		t.Fatalf("expected missing_credentials, got %+v", missResp)
	}
	if fetcher.calls != callsBefore {
		t.Fatalf("upstream must not be called when credentials are missing")
	}
}

func TestCatalogHandler_AdminRefreshGuardsCooldownAndStaleFallback(t *testing.T) {
	now := time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)
	fetcher := &stubCatalogFetcher{
		voices: []PresetVoice{{ID: "Aoede", DisplayName: "Aoede"}},
	}
	h, deps := newTestCatalogHandler(t, fetcher, &now)

	// Origin forbidden -> 403.
	deps.originOK = false
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/voice/voices/refresh", nil)
	rec := httptest.NewRecorder()
	h.HandleAdminRefresh(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("origin forbidden status = %d, want 403", rec.Code)
	}
	deps.originOK = true

	// Test admin rejected -> 403.
	deps.rejectTestAdm = true
	req = httptest.NewRequest(http.MethodPost, "/api/v1/admin/voice/voices/refresh", nil)
	rec = httptest.NewRecorder()
	h.HandleAdminRefresh(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("test admin status = %d, want 403", rec.Code)
	}
	deps.rejectTestAdm = false

	// Wrong Content-Type for non-empty body -> 415.
	req = httptest.NewRequest(http.MethodPost, "/api/v1/admin/voice/voices/refresh", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "text/plain")
	rec = httptest.NewRecorder()
	h.HandleAdminRefresh(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("wrong content-type status = %d, want 415", rec.Code)
	}

	// Missing or non-JSON Content-Type on empty/whitespace body -> 415 without calling upstream or audit.
	for _, tc := range []struct {
		name        string
		body        string
		contentType string
	}{
		{name: "empty_missing_ct", body: "", contentType: ""},
		{name: "empty_text_plain", body: "", contentType: "text/plain"},
		{name: "whitespace_missing_ct", body: "   \n\t ", contentType: ""},
	} {
		var bodyReader io.Reader
		if tc.body != "" {
			bodyReader = strings.NewReader(tc.body)
		}
		req = httptest.NewRequest(http.MethodPost, "/api/v1/admin/voice/voices/refresh", bodyReader)
		if tc.contentType != "" {
			req.Header.Set("Content-Type", tc.contentType)
		}
		rec = httptest.NewRecorder()
		h.HandleAdminRefresh(rec, req)
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("%s: status = %d, want 415: %s", tc.name, rec.Code, rec.Body.String())
		}
		if fetcher.calls != 0 || deps.auditCalls != 0 {
			t.Fatalf("%s: rejected request must not call audit (%d) or fetcher (%d)", tc.name, deps.auditCalls, fetcher.calls)
		}
	}

	// Unknown JSON field -> 400.
	req = httptest.NewRequest(http.MethodPost, "/api/v1/admin/voice/voices/refresh", bytes.NewBufferString(`{"url":"https://evil"}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.HandleAdminRefresh(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field status = %d, want 400", rec.Code)
	}

	// Oversized body (> 4 KiB) -> 400.
	req = httptest.NewRequest(http.MethodPost, "/api/v1/admin/voice/voices/refresh", bytes.NewBufferString(`{"model":"`+strings.Repeat("a", maxCatalogRefreshBodyBytes+10)+`"}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.HandleAdminRefresh(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized body status = %d, want 400", rec.Code)
	}

	// Fail-closed audit -> 500 without calling upstream.
	deps.auditErr = errors.New("audit down")
	req = httptest.NewRequest(http.MethodPost, "/api/v1/admin/voice/voices/refresh", nil)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.HandleAdminRefresh(rec, req)
	if rec.Code != http.StatusInternalServerError || fetcher.calls != 0 {
		t.Fatalf("failed audit must return 500 and skip fetch: status=%d calls=%d", rec.Code, fetcher.calls)
	}
	deps.auditErr = nil

	// Successful refresh populates cache.
	req = httptest.NewRequest(http.MethodPost, "/api/v1/admin/voice/voices/refresh", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.HandleAdminRefresh(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh status = %d, want 200: %s", rec.Code, rec.Body.String())
	}

	// Immediate second refresh hits 30s cooldown -> 429 with Retry-After.
	req = httptest.NewRequest(http.MethodPost, "/api/v1/admin/voice/voices/refresh", nil)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	rec = httptest.NewRecorder()
	h.HandleAdminRefresh(rec, req)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("expected 429 with Retry-After, got status=%d retry=%q", rec.Code, rec.Header().Get("Retry-After"))
	}

	// Advance past cooldown and fail upstream -> 200 stale_cached with retained voices.
	now = now.Add(35 * time.Second)
	fetcher.err = errors.New("upstream 503")
	req = httptest.NewRequest(http.MethodPost, "/api/v1/admin/voice/voices/refresh", nil)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.HandleAdminRefresh(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("stale fallback status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var staleResp AdminVoiceCatalogResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &staleResp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if staleResp.Status != CatalogStatusStaleCached || !staleResp.Stale || staleResp.ErrorCode != CatalogErrProviderFetchFailed || len(staleResp.Voices) != 1 {
		t.Fatalf("unexpected stale fallback response: %+v", staleResp)
	}
}

func TestCatalogHandler_UserListSanitizedAndGated(t *testing.T) {
	now := time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)
	fetcher := &stubCatalogFetcher{
		voices: []PresetVoice{
			{ID: "Aoede", DisplayName: "Aoede"},
			{ID: "Puck", DisplayName: "Puck"},
		},
	}
	h, deps := newTestCatalogHandler(t, fetcher, &now)

	// 1. Experiment off -> 404.
	deps.expEnabled = false
	req := httptest.NewRequest(http.MethodGet, "/api/v1/voice/voices", nil)
	rec := httptest.NewRecorder()
	h.HandleUserList(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("experiment off status = %d, want 404", rec.Code)
	}
	deps.expEnabled = true

	// 2. Rejects unknown/override query params with 400.
	for _, urlStr := range []string{
		"/api/v1/voice/voices?refresh=true",
		"/api/v1/voice/voices?url=https://evil.example",
		"/api/v1/voice/voices?endpoint=https://evil.example",
		"/api/v1/voice/voices?pageToken=abc",
		"/api/v1/voice/voices?provider=gemini",
		"/api/v1/voice/voices?model=gemini-4-live",
	} {
		r := httptest.NewRequest(http.MethodGet, urlStr, nil)
		rr := httptest.NewRecorder()
		h.HandleUserList(rr, r)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("GET %s status = %d, want 400", urlStr, rr.Code)
		}
	}

	// 3. Ready response has user voice precedence, applies_at=next_session, and zero admin metadata.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/voice/voices", nil)
	rec = httptest.NewRecorder()
	h.HandleUserList(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	bodyStr := rec.Body.String()
	for _, forbidden := range []string{
		"gemini_credential_source",
		"effective_gemini_credential_ref",
		"effective_gemini_endpoint",
		"provider_source",
		"revision",
		"missing_credentials",
	} {
		if strings.Contains(bodyStr, forbidden) {
			t.Fatalf("user voice catalog leaked admin-only field %q: %s", forbidden, bodyStr)
		}
	}
	var uresp UserVoiceCatalogResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &uresp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if uresp.Status != CatalogStatusReady || uresp.EffectiveVoice != "Puck" || uresp.EffectiveSource != EffectiveVoiceSourceUser || uresp.AppliesAt != UserVoiceAppliesAtNextSession {
		t.Fatalf("unexpected user response: %+v", uresp)
	}

	// 4. Incompatible saved personal voice is preserved and falls back to Hub default with explanation.
	deps.userPresets["user-1"]["gemini"] = "OldVoice"
	req = httptest.NewRequest(http.MethodGet, "/api/v1/voice/voices", nil)
	rec = httptest.NewRecorder()
	h.HandleUserList(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &uresp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if uresp.UserVoice != "OldVoice" || uresp.UserVoiceCompatible || uresp.EffectiveVoice != "Aoede" || uresp.EffectiveSource != EffectiveVoiceSourceHub || uresp.UnavailableReason == "" {
		t.Fatalf("expected preserved incompatible voice with Hub fallback, got %+v", uresp)
	}

	// 5. Missing credentials maps to sanitized status "unavailable" (never "missing_credentials").
	deps.credMeta = CredentialMeta{Source: "unconfigured", Configured: false}
	req = httptest.NewRequest(http.MethodGet, "/api/v1/voice/voices", nil)
	rec = httptest.NewRecorder()
	h.HandleUserList(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "missing_credentials") {
		t.Fatalf("user response must not expose missing_credentials: %s", rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &uresp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if uresp.Status != CatalogStatusUnavailable {
		t.Fatalf("status = %q, want %q", uresp.Status, CatalogStatusUnavailable)
	}
}

func TestCatalogHandler_OpenAIStaticCatalogAndUserPresets(t *testing.T) {
	now := time.Date(2026, 12, 21, 2, 0, 0, 0, time.UTC)
	geminiFetcher := &stubCatalogFetcher{
		voices: []PresetVoice{{ID: "Aoede", DisplayName: "Aoede"}},
	}
	h, deps := newTestCatalogHandler(t, geminiFetcher, &now)
	deps.snap.EffectiveOpenAIModel = "gpt-realtime-2.1"
	deps.snap.EffectiveOpenAIVoice = "coral"
	deps.userPresets["user-1"]["openai"] = "sage"

	// 1. Admin can list static OpenAI voices via ?provider=openai with zero upstream Gemini calls.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/voice/voices?provider=openai", nil)
	rec := httptest.NewRecorder()
	h.HandleAdminList(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin openai list status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if geminiFetcher.calls != 0 {
		t.Fatalf("static OpenAI catalog must make 0 upstream calls, got %d", geminiFetcher.calls)
	}
	var aresp AdminVoiceCatalogResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &aresp); err != nil {
		t.Fatalf("decode admin response: %v", err)
	}
	if aresp.Provider != "openai" || aresp.Model != "gpt-realtime-2.1" || aresp.Status != CatalogStatusReady {
		t.Fatalf("unexpected admin openai metadata: %+v", aresp)
	}
	if aresp.HubDefaultVoice != "coral" || !aresp.HubVoiceCompatible {
		t.Fatalf("expected hub_default_voice=coral compatible, got %+v", aresp)
	}
	wantIDs := map[string]bool{
		"alloy": false, "ash": false, "ballad": false, "coral": false, "echo": false,
		"sage": false, "shimmer": false, "verse": false, "marin": false, "cedar": false,
	}
	for _, v := range aresp.Voices {
		if _, ok := wantIDs[v.ID]; ok {
			wantIDs[v.ID] = true
		}
	}
	for id, seen := range wantIDs {
		if !seen {
			t.Errorf("missing expected OpenAI curated voice %q in catalog", id)
		}
	}
	if aresp.TotalCount != len(wantIDs) {
		t.Fatalf("TotalCount = %d, want %d", aresp.TotalCount, len(wantIDs))
	}

	// 2. When active provider is OpenAI, GET /api/v1/voice/voices resolves user openai preset with zero admin leaks.
	deps.snap.EffectiveProvider = ProviderModeOpenAI
	req = httptest.NewRequest(http.MethodGet, "/api/v1/voice/voices?q=sage", nil)
	rec = httptest.NewRecorder()
	h.HandleUserList(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("user openai list status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var uresp UserVoiceCatalogResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &uresp); err != nil {
		t.Fatalf("decode user response: %v", err)
	}
	if uresp.Provider != "openai" || uresp.Model != "gpt-realtime-2.1" || uresp.Status != CatalogStatusReady {
		t.Fatalf("unexpected user openai metadata: %+v", uresp)
	}
	if uresp.UserVoice != "sage" || uresp.HubDefaultVoice != "coral" || uresp.EffectiveVoice != "sage" || uresp.EffectiveSource != EffectiveVoiceSourceUser {
		t.Fatalf("unexpected user openai voice resolution: %+v", uresp)
	}
	if len(uresp.Voices) != 1 || uresp.Voices[0].ID != "sage" || uresp.TotalCount != len(wantIDs) {
		t.Fatalf("unexpected filtered voices: len=%d total=%d", len(uresp.Voices), uresp.TotalCount)
	}
}

func TestCatalogHandler_UserListConfirmHubRequired(t *testing.T) {
	now := time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)
	fetcher := &stubCatalogFetcher{voices: []PresetVoice{{ID: "Aoede", DisplayName: "Aoede"}}}

	cases := []struct {
		name    string
		require bool
		caller  string
		want    string
	}{
		{"policy true, member caller", true, "member-1", `"confirm_hub_required":true`},
		{"policy true, admin caller", true, "admin-1", `"confirm_hub_required":true`},
		{"policy false is explicit, member caller", false, "member-1", `"confirm_hub_required":false`},
		{"policy unset defaults to explicit false, admin caller", false, "admin-1", `"confirm_hub_required":false`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, deps := newTestCatalogHandler(t, fetcher, &now)
			deps.snap.Stored.RequireConfirmation = tc.require
			deps.callerID = tc.caller

			req := httptest.NewRequest(http.MethodGet, "/api/v1/voice/voices", nil)
			rec := httptest.NewRecorder()
			h.HandleUserList(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if !strings.Contains(body, tc.want) {
				t.Fatalf("body missing %s: %s", tc.want, body)
			}
			for _, forbidden := range []string{
				"voice_confirm_before_sending",
				"confirm_before_sending",
				"require_confirmation",
				"preferences",
			} {
				if strings.Contains(body, forbidden) {
					t.Fatalf("body must not contain %q: %s", forbidden, body)
				}
			}
		})
	}
}
