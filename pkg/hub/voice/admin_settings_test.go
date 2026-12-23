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
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/openai"
	"github.com/gorilla/websocket"
)

type fakeAdminDeps struct {
	stored               opsettings.VoiceSettings
	rev                  int64
	hasOps               bool
	hasRef               bool
	systemSecret         string
	systemSecrets        map[string]string
	replyRendererSecrets map[string]string
	setSecretErr         error
	delSecretErr         error
	setSecretCalls       int
	delSecretCalls       int
	auditErr             error
	auditCalls           []struct {
		mutation string
		before   string
		after    string
	}
	updateErr              error
	expEnabled             bool
	replyRendererExpEnable bool
	configChanged          int
	lastEvictWSCode        int
	lastEvictCode          string
	rejectTestAdm          bool
	csrfStatus             int
	csrfCode               string
	csrfMsg                string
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

func (f *fakeAdminDeps) HasVoiceSystemSecret(_ context.Context, provider string) bool {
	if f.systemSecrets != nil {
		return f.systemSecrets[provider] != ""
	}
	if provider == opsettings.VoiceProviderGemini {
		return f.systemSecret != ""
	}
	return false
}

func (f *fakeAdminDeps) SetVoiceSystemSecret(_ context.Context, provider, value string) error {
	f.setSecretCalls++
	if f.setSecretErr != nil {
		return f.setSecretErr
	}
	if f.systemSecrets != nil {
		f.systemSecrets[provider] = value
		return nil
	}
	if provider == opsettings.VoiceProviderGemini {
		f.systemSecret = value
	}
	return nil
}

func (f *fakeAdminDeps) DeleteVoiceSystemSecret(_ context.Context, provider string) error {
	f.delSecretCalls++
	if f.delSecretErr != nil {
		return f.delSecretErr
	}
	if f.systemSecrets != nil {
		delete(f.systemSecrets, provider)
		return nil
	}
	if provider == opsettings.VoiceProviderGemini {
		f.systemSecret = ""
	}
	return nil
}

func (f *fakeAdminDeps) HasReplyRendererSystemSecret(_ context.Context, provider string) bool {
	if f.replyRendererSecrets != nil {
		return f.replyRendererSecrets[provider] != ""
	}
	return false
}

func (f *fakeAdminDeps) SetReplyRendererSystemSecret(_ context.Context, provider, value string) error {
	f.setSecretCalls++
	if f.setSecretErr != nil {
		return f.setSecretErr
	}
	if f.replyRendererSecrets == nil {
		f.replyRendererSecrets = make(map[string]string)
	}
	f.replyRendererSecrets[provider] = value
	return nil
}

func (f *fakeAdminDeps) DeleteReplyRendererSystemSecret(_ context.Context, provider string) error {
	f.delSecretCalls++
	if f.delSecretErr != nil {
		return f.delSecretErr
	}
	if f.replyRendererSecrets != nil {
		delete(f.replyRendererSecrets, provider)
	}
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

func (f *fakeAdminDeps) ReplyRendererExperimentEnabled() bool {
	return f.expEnabled && f.replyRendererExpEnable
}

func (f *fakeAdminDeps) OnConfigChanged(wsCode int, errCode, _ string) {
	f.configChanged++
	f.lastEvictWSCode = wsCode
	f.lastEvictCode = errCode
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
	if !strings.Contains(deps.auditCalls[0].after, `gemini_voice="Aoede"`) {
		t.Fatalf("audit summary missing gemini_voice: %s", deps.auditCalls[0].after)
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

func TestResolveEffectiveVoiceSnapshot_OpenAIAndIsolation(t *testing.T) {
	t.Setenv("SCION_HUB_VOICE_PROVIDER", "")
	t.Setenv("SCION_HUB_VOICE_GEMINI_MODEL", "")
	t.Setenv("SCION_HUB_VOICE_GEMINI_ENDPOINT", "")
	t.Setenv(gemini.DefaultCredentialEnvVar, "")
	t.Setenv("SCION_HUB_VOICE_OPENAI_MODEL", "")
	t.Setenv("SCION_HUB_VOICE_OPENAI_ENDPOINT", "")
	t.Setenv(openai.DefaultCredentialEnvVar, "")

	// 1. Defaults fail closed for both providers; OpenAI uses canonical defaults.
	snap := ResolveEffectiveVoiceSnapshot(context.Background(), opsettings.DefaultVoiceSettings(), nil, nil)
	if snap.EffectiveProvider != ProviderModeUnconfigured || snap.ProviderSource != "default" {
		t.Fatalf("unset provider = (%q, %q), want unconfigured/default", snap.EffectiveProvider, snap.ProviderSource)
	}
	if snap.EffectiveOpenAIModel != openai.DefaultModel || snap.OpenAIModelSource != "default" {
		t.Fatalf("unset openai model = (%q, %q)", snap.EffectiveOpenAIModel, snap.OpenAIModelSource)
	}
	if snap.EffectiveOpenAIEndpoint != openai.DefaultEndpointURL || snap.OpenAIEndpointSource != "default" {
		t.Fatalf("unset openai endpoint = (%q, %q)", snap.EffectiveOpenAIEndpoint, snap.OpenAIEndpointSource)
	}
	if snap.EffectiveOpenAIVoice != "" || snap.OpenAIVoiceSource != "default" {
		t.Fatalf("unset openai voice = (%q, %q)", snap.EffectiveOpenAIVoice, snap.OpenAIVoiceSource)
	}
	if snap.OpenAICredentialConfigured || snap.OpenAICredentialStatus != "missing" || snap.OpenAICredentialSource != "unconfigured" {
		t.Fatalf("unset openai cred = %+v", snap)
	}

	// 2. Unknown SCION_HUB_VOICE_PROVIDER fails closed to unconfigured.
	t.Setenv("SCION_HUB_VOICE_PROVIDER", "unknown-vendor")
	snap = ResolveEffectiveVoiceSnapshot(context.Background(), opsettings.DefaultVoiceSettings(), nil, nil)
	if snap.EffectiveProvider != ProviderModeUnconfigured || snap.ProviderSource != "default" {
		t.Fatalf("unknown env provider = (%q, %q), want unconfigured/default", snap.EffectiveProvider, snap.ProviderSource)
	}

	// 3. Strict isolation: Gemini env/ref/system secret NEVER satisfies OpenAI.
	t.Setenv("SCION_HUB_VOICE_PROVIDER", "openai")
	t.Setenv(gemini.DefaultCredentialEnvVar, "gemini-env-only")
	dbGeminiRef := opsettings.VoiceSettings{GeminiCredentialRef: "HUB_GEMINI_KEY"}
	snap = ResolveEffectiveVoiceSnapshot(
		context.Background(),
		dbGeminiRef,
		func(_ context.Context, p string) bool { return p == opsettings.VoiceProviderGemini },
		func(_ context.Context, name string) bool { return name == "HUB_GEMINI_KEY" },
	)
	if snap.EffectiveProvider != ProviderModeOpenAI || snap.ProviderSource != "environment" {
		t.Fatalf("openai env provider = (%q, %q)", snap.EffectiveProvider, snap.ProviderSource)
	}
	if snap.OpenAICredentialConfigured || snap.OpenAICredentialStatus != "missing" || snap.OpenAICredentialSource != "unconfigured" {
		t.Fatalf("Gemini credentials must NEVER satisfy OpenAI: %+v", snap)
	}
	if !snap.CredentialConfigured || snap.GeminiCredentialSource != "system_secret" {
		t.Fatalf("Gemini credential status should remain configured: %+v", snap)
	}

	// 4. Strict isolation reverse: OpenAI env/system secret NEVER satisfies Gemini.
	t.Setenv(gemini.DefaultCredentialEnvVar, "")
	t.Setenv("SCION_HUB_VOICE_OPENAI_MODEL", "gpt-realtime-env")
	t.Setenv("SCION_HUB_VOICE_OPENAI_ENDPOINT", "wss://api.openai.com/v1/realtime?custom=1")
	t.Setenv(openai.DefaultCredentialEnvVar, "sk-proj-env-only")
	snap = ResolveEffectiveVoiceSnapshot(
		context.Background(),
		opsettings.DefaultVoiceSettings(),
		func(_ context.Context, p string) bool { return p == opsettings.VoiceProviderOpenAI },
		nil,
	)
	if !snap.OpenAISystemSecretConfigured || !snap.OpenAICredentialConfigured || snap.OpenAICredentialSource != "system_secret" || snap.OpenAICredentialStatus != "configured" {
		t.Fatalf("OpenAI system secret should override env: %+v", snap)
	}
	if snap.EffectiveOpenAIModel != "gpt-realtime-env" || snap.OpenAIModelSource != "environment" {
		t.Fatalf("OpenAI env model = (%q, %q)", snap.EffectiveOpenAIModel, snap.OpenAIModelSource)
	}
	if snap.EffectiveOpenAIEndpoint != "wss://api.openai.com/v1/realtime?custom=1" || snap.OpenAIEndpointSource != "environment" {
		t.Fatalf("OpenAI env endpoint = (%q, %q)", snap.EffectiveOpenAIEndpoint, snap.OpenAIEndpointSource)
	}
	if snap.CredentialConfigured || snap.GeminiCredentialSource != "unconfigured" {
		t.Fatalf("OpenAI credentials must NEVER satisfy Gemini: %+v", snap)
	}

	// 5. DB overrides env for provider, openai_model, openai_voice, and CredentialConfigRevision uses OpenAI source.
	dbOpenAI := opsettings.VoiceSettings{
		Provider:          opsettings.VoiceProviderOpenAI,
		OpenAIModel:       "gpt-realtime-db",
		OpenAIVoice:       "coral",
		CredentialVersion: 2,
	}
	snap = ResolveEffectiveVoiceSnapshot(context.Background(), dbOpenAI, nil, nil)
	if snap.EffectiveProvider != ProviderModeOpenAI || snap.ProviderSource != "database" {
		t.Fatalf("db provider = (%q, %q)", snap.EffectiveProvider, snap.ProviderSource)
	}
	if snap.EffectiveOpenAIModel != "gpt-realtime-db" || snap.OpenAIModelSource != "database" {
		t.Fatalf("db openai model = (%q, %q)", snap.EffectiveOpenAIModel, snap.OpenAIModelSource)
	}
	if snap.EffectiveOpenAIVoice != "coral" || snap.OpenAIVoiceSource != "database" {
		t.Fatalf("db openai voice = (%q, %q)", snap.EffectiveOpenAIVoice, snap.OpenAIVoiceSource)
	}
	if snap.OpenAICredentialSource != "environment" || !snap.OpenAICredentialConfigured {
		t.Fatalf("openai env cred fallback = %+v", snap)
	}
	if got := CredentialConfigRevision(snap, 5); got != "rev-5:environment:cv-2" {
		t.Fatalf("CredentialConfigRevision(openai) = %q, want rev-5:environment:cv-2", got)
	}
}

func TestAdminSettingsHandler_OpenAILifecycleIsolationAndEviction(t *testing.T) {
	t.Setenv(gemini.DefaultCredentialEnvVar, "")
	t.Setenv(openai.DefaultCredentialEnvVar, "")

	deps := &fakeAdminDeps{
		hasOps: true,
		rev:    1,
		systemSecrets: map[string]string{
			opsettings.VoiceProviderGemini: "AIzaSyExistingGeminiKey_0001",
		},
		stored: opsettings.VoiceSettings{
			Provider:          opsettings.VoiceProviderGemini,
			GeminiModel:       "gemini-4-live",
			CredentialVersion: 1,
		},
	}
	h := NewAdminSettingsHandler(deps)

	// Reject mutating both Gemini and OpenAI keys in the same PUT.
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"gemini_api_key":"AIza1","openai_api_key":"sk-proj-1","confirm_secret_change":true,"expected_revision":1}`))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("dual key mutation status = %d, want 400", rr.Code)
	}

	// Reject set + clear openai_api_key in same PUT.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"openai_api_key":"sk-proj-1","clear_openai_api_key":true,"expected_revision":1}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("set+clear openai status = %d, want 400", rr.Code)
	}

	// Reject invalid OpenAI secret with control chars without echoing it.
	const badOA = "sk-proj-bad\r\nX-Injected:1"
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"openai_api_key":"sk-proj-bad\r\nX-Injected:1","expected_revision":1}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("invalid openai secret status = %d, want 400", rr.Code)
	}
	if strings.Contains(rr.Body.String(), "sk-proj-bad") || strings.Contains(rr.Body.String(), badOA) {
		t.Fatalf("error response leaked submitted OpenAI secret: %s", rr.Body.String())
	}

	// 1. Switch provider to openai + set openai_api_key (first-time set needs no confirmation) -> evicts sessions, keeps Gemini key isolated.
	const oaKey1 = "sk-proj-offline-openai-secret-0001"
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"provider":"openai","openai_model":"gpt-realtime-2.1","openai_voice":"coral","openai_api_key":"`+oaKey1+`","expected_revision":1}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("set openai status = %d, want 200 (body: %s)", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), oaKey1) || strings.Contains(rr.Body.String(), "AIzaSyExistingGeminiKey") {
		t.Fatalf("response leaked raw secret: %s", rr.Body.String())
	}
	var resp AdminVoiceResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.EffectiveProvider != "openai" || resp.EffectiveOpenAIModel != "gpt-realtime-2.1" || resp.EffectiveOpenAIVoice != "coral" {
		t.Fatalf("unexpected openai fields: %+v", resp)
	}
	if !resp.OpenAISystemSecretConfigured || !resp.OpenAICredentialConfigured || resp.OpenAICredentialSource != "system_secret" || resp.OpenAICredentialStatus != "configured" {
		t.Fatalf("unexpected openai credential metadata: %+v", resp)
	}
	if !resp.SystemSecretConfigured || deps.systemSecrets[opsettings.VoiceProviderGemini] != "AIzaSyExistingGeminiKey_0001" {
		t.Fatalf("Gemini key must remain intact and isolated")
	}
	if deps.systemSecrets[opsettings.VoiceProviderOpenAI] != oaKey1 {
		t.Fatalf("OpenAI secret not stored under openai provider key")
	}
	if deps.configChanged != 1 {
		t.Fatalf("provider+key switch must trigger OnConfigChanged once, got %d", deps.configChanged)
	}
	if deps.lastEvictWSCode != websocket.CloseGoingAway || deps.lastEvictCode != string(voiceproto.ErrCodeConfigChanged) {
		t.Fatalf("OnConfigChanged args = (%d, %q), want (%d, %q)", deps.lastEvictWSCode, deps.lastEvictCode, websocket.CloseGoingAway, string(voiceproto.ErrCodeConfigChanged))
	}
	if len(deps.auditCalls) != 1 || strings.Contains(deps.auditCalls[0].after, oaKey1) || !strings.Contains(deps.auditCalls[0].after, `openai_credential_source="system_secret"`) {
		t.Fatalf("unexpected audit call: %+v", deps.auditCalls)
	}

	// 2. Voice-only openai_voice update (and null clear) does NOT trigger eviction.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"openai_voice":"sage","expected_revision":2}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || deps.stored.OpenAIVoice != "sage" || deps.configChanged != 1 {
		t.Fatalf("voice-only update should not evict: status=%d voice=%q configChanged=%d", rr.Code, deps.stored.OpenAIVoice, deps.configChanged)
	}
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"openai_voice":null,"expected_revision":3}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || deps.stored.OpenAIVoice != "" || deps.configChanged != 1 {
		t.Fatalf("voice-only clear should not evict: status=%d voice=%q configChanged=%d", rr.Code, deps.stored.OpenAIVoice, deps.configChanged)
	}

	// 3. Replace openai_api_key without confirmation is rejected (400 confirmation_required).
	const oaKey2 = "sk-proj-offline-openai-secret-0002"
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"openai_api_key":"`+oaKey2+`","expected_revision":4}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "confirmation_required") {
		t.Fatalf("replace without confirm: status=%d body=%s", rr.Code, rr.Body.String())
	}

	// 4. Secret backend error on OpenAI key rolls back DB and leaks nothing.
	deps.setSecretErr = errors.New("vault exploded with " + oaKey2)
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"openai_api_key":"`+oaKey2+`","confirm_secret_change":true,"expected_revision":4}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusInternalServerError || strings.Contains(rr.Body.String(), oaKey2) || strings.Contains(rr.Body.String(), "exploded") {
		t.Fatalf("secret error handling failed: status=%d body=%s", rr.Code, rr.Body.String())
	}
	if deps.systemSecrets[opsettings.VoiceProviderOpenAI] != oaKey1 || deps.stored.CredentialVersion != 2 {
		t.Fatalf("rollback failed: key=%q cv=%d", deps.systemSecrets[opsettings.VoiceProviderOpenAI], deps.stored.CredentialVersion)
	}
	deps.setSecretErr = nil

	// 5. Confirmed replace succeeds and triggers OnConfigChanged.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"openai_api_key":"`+oaKey2+`","confirm_secret_change":true,"expected_revision":6}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || deps.systemSecrets[opsettings.VoiceProviderOpenAI] != oaKey2 || deps.configChanged != 2 {
		t.Fatalf("confirmed replace failed: status=%d key=%q configChanged=%d", rr.Code, deps.systemSecrets[opsettings.VoiceProviderOpenAI], deps.configChanged)
	}

	// 6. Confirmed clear removes ONLY OpenAI secret, leaving Gemini secret untouched.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"clear_openai_api_key":true,"confirm_secret_change":true,"expected_revision":7}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || deps.systemSecrets[opsettings.VoiceProviderOpenAI] != "" || deps.systemSecrets[opsettings.VoiceProviderGemini] != "AIzaSyExistingGeminiKey_0001" {
		t.Fatalf("confirmed clear failed: status=%d secrets=%+v", rr.Code, deps.systemSecrets)
	}
	if deps.configChanged != 3 {
		t.Fatalf("clear must trigger OnConfigChanged, got %d", deps.configChanged)
	}

	// 7. DELETE resets provider/openai_model/openai_voice while preserving system secrets.
	deps.lastEvictWSCode = 0
	deps.lastEvictCode = ""
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/admin/voice", bytes.NewBufferString(`{"expected_revision":8}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("DELETE status = %d, want 200", rr.Code)
	}
	if deps.lastEvictWSCode != websocket.CloseGoingAway || deps.lastEvictCode != string(voiceproto.ErrCodeConfigChanged) {
		t.Fatalf("DELETE OnConfigChanged args = (%d, %q), want (%d, %q)", deps.lastEvictWSCode, deps.lastEvictCode, websocket.CloseGoingAway, string(voiceproto.ErrCodeConfigChanged))
	}
	if deps.stored.Provider != "" || deps.stored.OpenAIModel != "" || deps.stored.OpenAIVoice != "" {
		t.Fatalf("DELETE did not reset OpenAI fields: %+v", deps.stored)
	}
	if deps.systemSecrets[opsettings.VoiceProviderGemini] != "AIzaSyExistingGeminiKey_0001" {
		t.Fatalf("DELETE must preserve existing system secrets")
	}
}
