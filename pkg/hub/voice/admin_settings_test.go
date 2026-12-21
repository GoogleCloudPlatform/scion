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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
)

type fakeAdminDeps struct {
	stored         opsettings.VoiceSettings
	rev            int64
	hasOps         bool
	hasRef         bool
	systemSecret   string
	setSecretErr   error
	delSecretErr   error
	setSecretCalls int
	delSecretCalls int
	auditErr       error
	auditCalls     []struct {
		mutation string
		before   string
		after    string
	}
	updateErr     error
	expEnabled    bool
	configChanged int
	rejectTestAdm bool
	csrfStatus    int
	csrfCode      string
	csrfMsg       string
}

func (f *fakeAdminDeps) ReadStoredSettings() (opsettings.VoiceSettings, int64, bool) {
	return f.stored, f.rev, f.hasOps
}

func (f *fakeAdminDeps) UpdateStoredSettings(_ context.Context, settings opsettings.VoiceSettings, expectedRev int64) (int64, error) {
	if f.updateErr != nil {
		return 0, f.updateErr
	}
	if expectedRev != f.rev {
		return 0, store.ErrRevisionConflict
	}
	f.stored = settings
	f.rev++
	return f.rev, nil
}

func (f *fakeAdminDeps) HasVoiceSystemSecret(_ context.Context, _ string) bool {
	return f.systemSecret != ""
}

func (f *fakeAdminDeps) SetVoiceSystemSecret(_ context.Context, _, value string) error {
	f.setSecretCalls++
	if f.setSecretErr != nil {
		return f.setSecretErr
	}
	f.systemSecret = value
	return nil
}

func (f *fakeAdminDeps) DeleteVoiceSystemSecret(_ context.Context, _ string) error {
	f.delSecretCalls++
	if f.delSecretErr != nil {
		return f.delSecretErr
	}
	f.systemSecret = ""
	return nil
}

func (f *fakeAdminDeps) HasHubCredentialRef(_ context.Context, _ string) bool {
	return f.hasRef
}

func (f *fakeAdminDeps) AuditVoiceSettingsChange(_ context.Context, mutation string, beforeSummary, afterSummary string) error {
	if f.auditErr != nil {
		return f.auditErr
	}
	f.auditCalls = append(f.auditCalls, struct {
		mutation string
		before   string
		after    string
	}{mutation: mutation, before: beforeSummary, after: afterSummary})
	return nil
}

func (f *fakeAdminDeps) ExperimentEnabled() bool {
	return f.expEnabled
}

func (f *fakeAdminDeps) OnConfigChanged(_ int, _, _ string) {
	f.configChanged++
}

func (f *fakeAdminDeps) RejectTestAdminWrite(w http.ResponseWriter, _ *http.Request) bool {
	if f.rejectTestAdm {
		writeJSONError(w, http.StatusForbidden, "forbidden", "test_admin_policy")
		return true
	}
	return false
}

func (f *fakeAdminDeps) ValidateWriteOriginAndContentType(_ *http.Request) (int, string, string) {
	return f.csrfStatus, f.csrfCode, f.csrfMsg
}

func TestValidateVoiceProviderSecret(t *testing.T) {
	val, err := ValidateVoiceProviderSecret("  AIzaSyValidKey_1234567890  ")
	if err != nil || val != "AIzaSyValidKey_1234567890" {
		t.Fatalf("valid key = (%q, %v), want trimmed key and nil", val, err)
	}

	maxKey := strings.Repeat("A", MaxVoiceProviderSecretBytes)
	if got, err := ValidateVoiceProviderSecret(maxKey); err != nil || len(got) != MaxVoiceProviderSecretBytes {
		t.Fatalf("max-length key failed: err=%v len=%d", err, len(got))
	}

	badKeys := []string{
		"",
		"   ",
		strings.Repeat("A", MaxVoiceProviderSecretBytes+1),
		"abc\rdef",
		"abc\ndef",
		"abc\x00def",
		"abc def",
		"abc\tdef",
		"abc\x7fdef",
		"abc\u00e9def",
	}
	for _, bad := range badKeys {
		if _, err := ValidateVoiceProviderSecret(bad); err == nil {
			t.Fatalf("expected error for bad key %q", bad)
		} else if bad != "" && strings.Contains(err.Error(), bad) {
			t.Fatalf("error message leaked bad key bytes")
		}
	}
}

func TestResolveEffectiveVoiceSnapshot_Precedence(t *testing.T) {
	t.Setenv("SCION_HUB_VOICE_PROVIDER", "")
	t.Setenv("SCION_HUB_VOICE_GEMINI_MODEL", "")
	t.Setenv("SCION_HUB_VOICE_GEMINI_ENDPOINT", "")
	t.Setenv(gemini.DefaultCredentialEnvVar, "")

	// 1. All unset -> fail-closed unconfigured, canonical defaults for model/endpoint.
	snap := ResolveEffectiveVoiceSnapshot(context.Background(), opsettings.DefaultVoiceSettings(), nil, nil)
	if snap.EffectiveProvider != ProviderModeUnconfigured || snap.ProviderSource != "default" {
		t.Fatalf("unset provider = (%q, %q), want (\"\", \"default\")", snap.EffectiveProvider, snap.ProviderSource)
	}
	if snap.EffectiveGeminiModel != gemini.DefaultModel || snap.GeminiModelSource != "default" {
		t.Fatalf("unset model = (%q, %q)", snap.EffectiveGeminiModel, snap.GeminiModelSource)
	}
	if snap.EffectiveGeminiEndpoint != gemini.DefaultEndpointURL || snap.GeminiEndpointSource != "default" {
		t.Fatalf("unset endpoint = (%q, %q)", snap.EffectiveGeminiEndpoint, snap.GeminiEndpointSource)
	}
	if snap.CredentialConfigured || snap.CredentialStatus != "missing" || snap.GeminiCredentialSource != "unconfigured" {
		t.Fatalf("unset credential = (%v, %q, %q)", snap.CredentialConfigured, snap.CredentialStatus, snap.GeminiCredentialSource)
	}

	// 2. Env vars set -> preserved with source="environment".
	t.Setenv("SCION_HUB_VOICE_PROVIDER", "simulator")
	t.Setenv("SCION_HUB_VOICE_GEMINI_MODEL", "gemini-env-model")
	t.Setenv("SCION_HUB_VOICE_GEMINI_ENDPOINT", "wss://generativelanguage.googleapis.com/ws/custom")
	t.Setenv(gemini.DefaultCredentialEnvVar, "env-secret-value")

	snap = ResolveEffectiveVoiceSnapshot(context.Background(), opsettings.DefaultVoiceSettings(), nil, nil)
	if snap.EffectiveProvider != ProviderModeSimulator || snap.ProviderSource != "environment" {
		t.Fatalf("env provider = (%q, %q), want (simulator, environment)", snap.EffectiveProvider, snap.ProviderSource)
	}
	if !snap.CredentialConfigured || snap.CredentialStatus != "configured" || snap.GeminiCredentialSource != "environment" || snap.EffectiveCredentialRef != gemini.DefaultCredentialEnvVar {
		t.Fatalf("env credential = (%v, %q, %q, %q)", snap.CredentialConfigured, snap.CredentialStatus, snap.GeminiCredentialSource, snap.EffectiveCredentialRef)
	}

	// 3. Legacy Hub secret ref overrides env var when present.
	db := opsettings.VoiceSettings{
		Provider:            "gemini",
		GeminiModel:         "gemini-db-model",
		GeminiCredentialRef: "HUB_VOICE_KEY",
	}
	snap = ResolveEffectiveVoiceSnapshot(context.Background(), db, nil, func(_ context.Context, name string) bool {
		return name == "HUB_VOICE_KEY"
	})
	if !snap.CredentialConfigured || snap.CredentialStatus != "configured" || snap.GeminiCredentialSource != "hub_secret" || snap.EffectiveCredentialRef != "HUB_VOICE_KEY" {
		t.Fatalf("legacy ref credential = (%v, %q, %q, %q)", snap.CredentialConfigured, snap.CredentialStatus, snap.GeminiCredentialSource, snap.EffectiveCredentialRef)
	}

	// 4. Dedicated system-owned secret overrides both legacy ref and env var.
	snap = ResolveEffectiveVoiceSnapshot(context.Background(), db,
		func(_ context.Context, provider string) bool { return provider == "gemini" },
		func(_ context.Context, name string) bool { return name == "HUB_VOICE_KEY" },
	)
	if !snap.SystemSecretConfigured || !snap.CredentialConfigured || snap.CredentialStatus != "configured" ||
		snap.GeminiCredentialSource != "system_secret" || snap.EffectiveCredentialRef != "" {
		t.Fatalf("system secret credential = %+v", snap)
	}
	if got := CredentialConfigRevision(snap, 4); got != "rev-4:system_secret:cv-0" {
		t.Fatalf("CredentialConfigRevision = %q, want rev-4:system_secret:cv-0", got)
	}
}

func TestAdminSettingsHandler_WriteOnlyLifecycleAndAtomicity(t *testing.T) {
	t.Setenv(gemini.DefaultCredentialEnvVar, "")

	deps := &fakeAdminDeps{
		hasOps: true,
		hasRef: true,
		rev:    1,
		stored: opsettings.VoiceSettings{
			GeminiCredentialRef: "LEGACY_VOICE_KEY",
		},
	}
	h := NewAdminSettingsHandler(deps)

	// Reject CSRF / non-JSON gate failures.
	deps.csrfStatus = http.StatusUnsupportedMediaType
	deps.csrfCode = "unsupported_media_type"
	deps.csrfMsg = "Content-Type must be application/json"
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"provider":"gemini","expected_revision":1}`))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("non-JSON status = %d, want 415", rr.Code)
	}
	deps.csrfStatus = 0

	// Reject legacy gemini_credential_ref in PUT (unknown field).
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"provider":"gemini","gemini_credential_ref":"NEW_REF","expected_revision":1}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("PUT gemini_credential_ref status = %d, want 400", rr.Code)
	}

	// Reject simulator, api_key, endpoint_url, and test-admin.
	for _, body := range []string{
		`{"provider":"simulator","expected_revision":1}`,
		`{"provider":"gemini","api_key":"AIza-raw","expected_revision":1}`,
		`{"provider":"gemini","endpoint_url":"wss://evil.example/ws","expected_revision":1}`,
	} {
		req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(body))
		rr = httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("PUT %s status = %d, want 400", body, rr.Code)
		}
	}

	deps.rejectTestAdm = true
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"provider":"gemini","expected_revision":1}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("PUT test-admin status = %d, want 403", rr.Code)
	}
	deps.rejectTestAdm = false

	// Reject mutually exclusive set + clear.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"gemini_api_key":"secret-1","clear_gemini_api_key":true,"expected_revision":1}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("set+clear status = %d, want 400", rr.Code)
	}

	// Reject invalid secret with control chars without echoing the secret.
	const badSecretCanary = "AIzaBadKey\r\nX-Injected:1"
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"provider":"gemini","gemini_api_key":"AIzaBadKey\r\nX-Injected:1","expected_revision":1}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("invalid secret status = %d, want 400", rr.Code)
	}
	if strings.Contains(rr.Body.String(), "AIzaBadKey") || strings.Contains(rr.Body.String(), badSecretCanary) {
		t.Fatalf("error response leaked submitted secret: %s", rr.Body.String())
	}

	// 1. First-time set succeeds without confirm_secret_change, preserves legacy ref read-only.
	const key1 = "AIzaSyFirstValidSecretKey_0001"
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"provider":"gemini","gemini_api_key":"`+key1+`","expected_revision":1}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("first-time set status = %d, want 200 (body: %s)", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), key1) {
		t.Fatalf("response must never echo secret value")
	}
	var resp AdminVoiceResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if !resp.SystemSecretConfigured || resp.CredentialStatus != "configured" || resp.GeminiCredentialSource != "system_secret" || resp.EffectiveCredentialRef != "" {
		t.Fatalf("unexpected set response: %+v", resp)
	}
	if resp.GeminiCredentialRef != "LEGACY_VOICE_KEY" {
		t.Fatalf("legacy ref must be preserved read-only, got %q", resp.GeminiCredentialRef)
	}
	if resp.Revision != 2 || resp.CredentialConfigRevision != "rev-2:system_secret:cv-1" {
		t.Fatalf("unexpected revisions: rev=%d cfgRev=%q", resp.Revision, resp.CredentialConfigRevision)
	}
	if deps.systemSecret != key1 || deps.configChanged != 1 {
		t.Fatalf("systemSecret=%q configChanged=%d", deps.systemSecret, deps.configChanged)
	}
	if len(deps.auditCalls) != 1 || strings.Contains(deps.auditCalls[0].after, key1) || !strings.Contains(deps.auditCalls[0].after, `action="set"`) {
		t.Fatalf("unexpected audit record: %+v", deps.auditCalls)
	}

	// 2. Unrelated save with blank/omitted secret keeps existing key without confirmation.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"gemini_model":"gemini-4-live","gemini_api_key":"   ","expected_revision":2}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("unrelated save status = %d, want 200 (body: %s)", rr.Code, rr.Body.String())
	}
	if deps.systemSecret != key1 || deps.setSecretCalls != 1 || deps.stored.CredentialVersion != 1 {
		t.Fatalf("unrelated save must keep key and credential_version: key=%q calls=%d cv=%d", deps.systemSecret, deps.setSecretCalls, deps.stored.CredentialVersion)
	}

	// 3. Replace without confirm_secret_change is rejected (400 confirmation_required).
	const key2 = "AIzaSySecondValidSecretKey_0002"
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"gemini_api_key":"`+key2+`","expected_revision":3}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "confirmation_required") {
		t.Fatalf("replace without confirmation: status=%d body=%s", rr.Code, rr.Body.String())
	}
	if deps.systemSecret != key1 {
		t.Fatalf("rejected replace must not touch existing key")
	}

	// 4. Replace with audit failure leaves DB and existing key intact.
	deps.auditErr = errors.New("audit down")
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"gemini_api_key":"`+key2+`","confirm_secret_change":true,"expected_revision":3}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusInternalServerError || deps.systemSecret != key1 || deps.rev != 3 {
		t.Fatalf("audit failure must leave state untouched: status=%d key=%q rev=%d", rr.Code, deps.systemSecret, deps.rev)
	}
	deps.auditErr = nil

	// 5. Replace with DB CAS conflict never touches secret backend and writes compensating audit.
	deps.updateErr = store.ErrRevisionConflict
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"gemini_api_key":"`+key2+`","confirm_secret_change":true,"expected_revision":3}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict || deps.setSecretCalls != 1 || deps.systemSecret != key1 {
		t.Fatalf("DB CAS failure must not call secret backend: status=%d calls=%d key=%q", rr.Code, deps.setSecretCalls, deps.systemSecret)
	}
	if deps.auditCalls[len(deps.auditCalls)-1].mutation != AdminVoiceAuditNotAppliedMutation {
		t.Fatalf("expected compensating not_applied audit, got %+v", deps.auditCalls[len(deps.auditCalls)-1])
	}
	deps.updateErr = nil

	// 6. Replace with secret backend error rolls back DB, keeps prior key usable, and returns value-free error.
	deps.setSecretErr = errors.New("backend exploded with " + key2)
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"gemini_api_key":"`+key2+`","confirm_secret_change":true,"expected_revision":3}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("secret backend failure status = %d, want 500", rr.Code)
	}
	if strings.Contains(rr.Body.String(), key2) || strings.Contains(rr.Body.String(), "exploded") {
		t.Fatalf("error response leaked backend error or secret: %s", rr.Body.String())
	}
	if deps.systemSecret != key1 || deps.stored.CredentialVersion != 1 {
		t.Fatalf("backend error must keep prior key and roll back credential_version: key=%q cv=%d", deps.systemSecret, deps.stored.CredentialVersion)
	}
	if deps.auditCalls[len(deps.auditCalls)-1].mutation != AdminVoiceAuditNotAppliedMutation {
		t.Fatalf("expected compensating not_applied audit after backend failure")
	}
	deps.setSecretErr = nil

	// 7. Confirmed replace succeeds, updates key, bumps credential_version and credential_config_revision.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"gemini_api_key":"`+key2+`","confirm_secret_change":true,"expected_revision":5}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || deps.systemSecret != key2 || deps.stored.CredentialVersion != 2 {
		t.Fatalf("confirmed replace failed: status=%d key=%q cv=%d body=%s", rr.Code, deps.systemSecret, deps.stored.CredentialVersion, rr.Body.String())
	}

	// 8. Clear without confirm_secret_change is rejected.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"clear_gemini_api_key":true,"expected_revision":6}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "confirmation_required") {
		t.Fatalf("clear without confirm: status=%d body=%s", rr.Code, rr.Body.String())
	}

	// 9. Confirmed clear removes system key and falls back to legacy ref (preserved untouched!).
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"clear_gemini_api_key":true,"confirm_secret_change":true,"expected_revision":6}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || deps.systemSecret != "" || deps.stored.CredentialVersion != 3 {
		t.Fatalf("confirmed clear failed: status=%d key=%q cv=%d body=%s", rr.Code, deps.systemSecret, deps.stored.CredentialVersion, rr.Body.String())
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal clear response: %v", err)
	}
	if resp.SystemSecretConfigured || resp.GeminiCredentialSource != "hub_secret" || resp.EffectiveCredentialRef != "LEGACY_VOICE_KEY" {
		t.Fatalf("clear should fall back to legacy ref: %+v", resp)
	}

	// 10. Re-set key, then DELETE resets provider/model/legacy ref while keeping system key intact.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"gemini_api_key":"`+key2+`","expected_revision":7}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("re-set failed: %d", rr.Code)
	}

	req = httptest.NewRequest(http.MethodDelete, "/api/v1/admin/voice", bytes.NewBufferString(`{"expected_revision":8}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("DELETE status = %d, want 200 (body: %s)", rr.Code, rr.Body.String())
	}
	if deps.stored.Provider != "" || deps.stored.GeminiModel != "" || deps.stored.GeminiCredentialRef != "" {
		t.Fatalf("DELETE should reset provider/model/legacy ref, got %+v", deps.stored)
	}
	if deps.systemSecret != key2 || deps.stored.CredentialVersion != 4 {
		t.Fatalf("DELETE must leave system key and credential_version intact: key=%q cv=%d", deps.systemSecret, deps.stored.CredentialVersion)
	}
}

func TestAdminSettingsHandler_VoiceOnlyChangeSkipsEviction(t *testing.T) {
	deps := &fakeAdminDeps{
		stored: opsettings.VoiceSettings{
			Provider:            "gemini",
			GeminiModel:         "gemini-4-live",
			GeminiCredentialRef: "VOICE_KEY",
		},
		rev:    3,
		hasOps: true,
		hasRef: true,
	}
	h := NewAdminSettingsHandler(deps)

	// Voice-only change writes audit and updates response without firing OnConfigChanged.
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"gemini_voice":"Aoede","expected_revision":3}`))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("voice-only PUT status = %d, want 200: %s", rr.Code, rr.Body.String())
	}
	var resp AdminVoiceResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.GeminiVoice != "Aoede" || resp.EffectiveGeminiVoice != "Aoede" || resp.GeminiVoiceSource != "database" {
		t.Fatalf("unexpected voice response fields: %+v", resp)
	}
	if len(deps.auditCalls) != 1 {
		t.Fatalf("expected 1 audit call, got %d", len(deps.auditCalls))
	}
	if !strings.Contains(VoiceSettingsAuditSummary(deps.auditCalls[0].after), `gemini_voice="Aoede"`) {
		t.Fatalf("audit summary missing gemini_voice: %s", VoiceSettingsAuditSummary(deps.auditCalls[0].after))
	}
	if deps.configChanged != 0 {
		t.Fatalf("voice-only change must NOT trigger OnConfigChanged, got %d", deps.configChanged)
	}

	// Clearing gemini_voice with null also skips eviction.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"gemini_voice":null,"expected_revision":4}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("clear gemini_voice status = %d, want 200: %s", rr.Code, rr.Body.String())
	}
	if deps.stored.GeminiVoice != "" || deps.configChanged != 0 {
		t.Fatalf("expected cleared voice without eviction, stored=%+v configChanged=%d", deps.stored, deps.configChanged)
	}

	// Changing model triggers OnConfigChanged.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"gemini_model":"gemini-5-live","expected_revision":5}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("model PUT status = %d, want 200: %s", rr.Code, rr.Body.String())
	}
	if deps.configChanged != 1 {
		t.Fatalf("model change must trigger OnConfigChanged once, got %d", deps.configChanged)
	}
}

func TestSessionRegistry_CloseAndEvictAll(t *testing.T) {
	reg := NewSessionRegistry(DefaultConfig())
	h1 := newConnHandle()
	closedCount := 0
	rec, _, err := reg.AttachOrCreate("user-1", nil, "", h1, func(sid string, _ *authSnapshotBox) (*voiceproto.Session, func(), error) {
		sess := NewDefaultSimSession(sid, voiceproto.SessionConfig{SessionID: sid})
		return sess, func() {
			closedCount++
			sess.Close()
		}, nil
	})
	if err != nil {
		t.Fatalf("AttachOrCreate: %v", err)
	}
	if rec == nil {
		t.Fatal("expected session record")
	}

	evicted := reg.CloseAndEvictAll(WSCloseExperimentOff, string(voiceproto.ErrCodeExperimentDisabled), "disabled")
	if evicted != 1 {
		t.Fatalf("evicted = %d, want 1", evicted)
	}
	if closedCount != 1 {
		t.Fatalf("onClose called %d times, want 1", closedCount)
	}
	select {
	case <-h1.closeCh:
		sig := h1.closeReason()
		if sig.wsCode != WSCloseExperimentOff || !strings.Contains(sig.errMsg, "disabled") {
			t.Fatalf("unexpected close signal: %+v", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("expected closeCh to be closed")
	}
}
