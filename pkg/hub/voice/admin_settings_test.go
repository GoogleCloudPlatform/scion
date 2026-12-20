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
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
)

type fakeAdminDeps struct {
	stored         opsettings.VoiceSettings
	rev            int64
	hasOps         bool
	validateRefErr error
	hasRef         bool
	auditErr       error
	auditCalls     []struct {
		mutation string
		before   opsettings.VoiceSettings
		after    opsettings.VoiceSettings
	}
	updateErr     error
	expEnabled    bool
	configChanged int
	rejectTestAdm bool
}

func (f *fakeAdminDeps) ReadStoredSettings() (opsettings.VoiceSettings, int64, bool) {
	return f.stored, f.rev, f.hasOps
}

func (f *fakeAdminDeps) UpdateStoredSettings(_ context.Context, settings opsettings.VoiceSettings, expectedRev int64) (int64, error) {
	if f.updateErr != nil {
		return 0, f.updateErr
	}
	if expectedRev != f.rev {
		return 0, errors.New("revision conflict")
	}
	f.stored = settings
	f.rev++
	return f.rev, nil
}

func (f *fakeAdminDeps) ValidateHubCredentialRef(_ context.Context, _ string) error {
	return f.validateRefErr
}

func (f *fakeAdminDeps) HasHubCredentialRef(_ context.Context, _ string) bool {
	return f.hasRef
}

func (f *fakeAdminDeps) AuditVoiceSettingsChange(_ context.Context, mutation string, before, after opsettings.VoiceSettings) error {
	if f.auditErr != nil {
		return f.auditErr
	}
	f.auditCalls = append(f.auditCalls, struct {
		mutation string
		before   opsettings.VoiceSettings
		after    opsettings.VoiceSettings
	}{mutation: mutation, before: before, after: after})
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

func TestResolveEffectiveVoiceSnapshot_Precedence(t *testing.T) {
	t.Setenv("SCION_HUB_VOICE_PROVIDER", "")
	t.Setenv("SCION_HUB_VOICE_GEMINI_MODEL", "")
	t.Setenv("SCION_HUB_VOICE_GEMINI_ENDPOINT", "")
	t.Setenv(gemini.DefaultCredentialEnvVar, "")

	// 1. All unset -> fail-closed unconfigured, canonical defaults for model/endpoint.
	snap := ResolveEffectiveVoiceSnapshot(context.Background(), opsettings.DefaultVoiceSettings(), nil)
	if snap.EffectiveProvider != ProviderModeUnconfigured || snap.ProviderSource != "default" {
		t.Fatalf("unset provider = (%q, %q), want (\"\", \"default\")", snap.EffectiveProvider, snap.ProviderSource)
	}
	if snap.EffectiveGeminiModel != gemini.DefaultModel || snap.GeminiModelSource != "default" {
		t.Fatalf("unset model = (%q, %q)", snap.EffectiveGeminiModel, snap.GeminiModelSource)
	}
	if snap.EffectiveGeminiEndpoint != gemini.DefaultEndpointURL || snap.GeminiEndpointSource != "default" {
		t.Fatalf("unset endpoint = (%q, %q)", snap.EffectiveGeminiEndpoint, snap.GeminiEndpointSource)
	}
	if snap.CredentialConfigured || snap.GeminiCredentialSource != "unconfigured" {
		t.Fatalf("unset credential = (%v, %q)", snap.CredentialConfigured, snap.GeminiCredentialSource)
	}

	// 2. Env vars set -> preserved on upgrade with source="environment".
	t.Setenv("SCION_HUB_VOICE_PROVIDER", "simulator")
	t.Setenv("SCION_HUB_VOICE_GEMINI_MODEL", "gemini-env-model")
	t.Setenv("SCION_HUB_VOICE_GEMINI_ENDPOINT", "wss://generativelanguage.googleapis.com/ws/custom")
	t.Setenv(gemini.DefaultCredentialEnvVar, "env-secret-value")

	snap = ResolveEffectiveVoiceSnapshot(context.Background(), opsettings.DefaultVoiceSettings(), nil)
	if snap.EffectiveProvider != ProviderModeSimulator || snap.ProviderSource != "environment" {
		t.Fatalf("env provider = (%q, %q), want (simulator, environment)", snap.EffectiveProvider, snap.ProviderSource)
	}
	if snap.EffectiveGeminiModel != "gemini-env-model" || snap.GeminiModelSource != "environment" {
		t.Fatalf("env model = (%q, %q)", snap.EffectiveGeminiModel, snap.GeminiModelSource)
	}
	if snap.EffectiveGeminiEndpoint != "wss://generativelanguage.googleapis.com/ws/custom" || snap.GeminiEndpointSource != "environment" {
		t.Fatalf("env endpoint = (%q, %q)", snap.EffectiveGeminiEndpoint, snap.GeminiEndpointSource)
	}
	if !snap.CredentialConfigured || snap.GeminiCredentialSource != "environment" || snap.EffectiveCredentialRef != gemini.DefaultCredentialEnvVar {
		t.Fatalf("env credential = (%v, %q, %q)", snap.CredentialConfigured, snap.GeminiCredentialSource, snap.EffectiveCredentialRef)
	}

	// 3. DB settings override env vars; endpoint stays operator-controlled.
	db := opsettings.VoiceSettings{
		Provider:            "gemini",
		GeminiModel:         "gemini-db-model",
		GeminiCredentialRef: "HUB_VOICE_KEY",
	}
	snap = ResolveEffectiveVoiceSnapshot(context.Background(), db, func(_ context.Context, name string) bool {
		return name == "HUB_VOICE_KEY"
	})
	if snap.EffectiveProvider != ProviderModeGemini || snap.ProviderSource != "database" {
		t.Fatalf("db provider = (%q, %q)", snap.EffectiveProvider, snap.ProviderSource)
	}
	if snap.EffectiveGeminiModel != "gemini-db-model" || snap.GeminiModelSource != "database" {
		t.Fatalf("db model = (%q, %q)", snap.EffectiveGeminiModel, snap.GeminiModelSource)
	}
	if !snap.CredentialConfigured || snap.GeminiCredentialSource != "hub_secret" || snap.EffectiveCredentialRef != "HUB_VOICE_KEY" {
		t.Fatalf("db credential = (%v, %q, %q)", snap.CredentialConfigured, snap.GeminiCredentialSource, snap.EffectiveCredentialRef)
	}
}

func TestAdminSettingsHandler_ValidationAuditAndTeardown(t *testing.T) {
	deps := &fakeAdminDeps{hasOps: true, hasRef: true, rev: 1}
	h := NewAdminSettingsHandler(deps)

	// Reject simulator provider on admin API writes.
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"provider":"simulator","expected_revision":1}`))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("PUT simulator status = %d, want 400 (body: %s)", rr.Code, rr.Body.String())
	}

	// Reject hyphen-free raw Google API key as gemini_credential_ref without echoing it.
	const rawCanary = "AIzaSyD1234567890abcdefghijklmnopqrstuv"
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"provider":"gemini","gemini_credential_ref":"`+rawCanary+`","expected_revision":1}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("PUT raw AIza credential ref status = %d, want 400", rr.Code)
	}
	if strings.Contains(rr.Body.String(), rawCanary) {
		t.Fatalf("error response must not echo raw API key canary")
	}

	// Reject test-admin write via RejectTestAdminWrite hook.
	deps.rejectTestAdm = true
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"provider":"gemini","expected_revision":1}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("PUT test-admin status = %d, want 403", rr.Code)
	}
	deps.rejectTestAdm = false

	// Reject raw API key / unknown fields.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"provider":"gemini","api_key":"AIza-secret","expected_revision":1}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("PUT raw api_key status = %d, want 400", rr.Code)
	}

	// Reject arbitrary endpoint_url field.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"provider":"gemini","endpoint_url":"wss://evil.example/ws","expected_revision":1}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("PUT endpoint_url status = %d, want 400", rr.Code)
	}

	// Fail closed when audit persistence fails (DB must remain unchanged).
	deps.auditErr = errors.New("audit store unavailable")
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"provider":"gemini","gemini_credential_ref":"VOICE_KEY","expected_revision":1}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("PUT with audit failure status = %d, want 500", rr.Code)
	}
	if deps.stored.Provider != "" || deps.configChanged != 0 {
		t.Fatalf("audit failure must not mutate settings or trigger teardown: stored=%+v changed=%d", deps.stored, deps.configChanged)
	}

	// Valid PUT succeeds, writes audit, and triggers live teardown.
	deps.auditErr = nil
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"provider":"gemini","gemini_model":"gemini-4-live","gemini_credential_ref":"VOICE_KEY","expected_revision":1}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("valid PUT status = %d, want 200 (body: %s)", rr.Code, rr.Body.String())
	}
	var resp AdminVoiceResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Provider != "gemini" || resp.GeminiCredentialRef != "VOICE_KEY" || resp.Revision != 2 {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if len(deps.auditCalls) != 1 || deps.auditCalls[0].mutation != AdminVoiceAuditMutation {
		t.Fatalf("expected 1 audit call, got %+v", deps.auditCalls)
	}
	if deps.configChanged != 1 {
		t.Fatalf("expected OnConfigChanged once, got %d", deps.configChanged)
	}

	// Stale revision returns 409.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", bytes.NewBufferString(`{"provider":"","expected_revision":1}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("stale revision status = %d, want 409", rr.Code)
	}

	// DELETE resets settings, writes audit, and triggers teardown.
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/admin/voice", bytes.NewBufferString(`{"expected_revision":2}`))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("DELETE status = %d, want 200 (body: %s)", rr.Code, rr.Body.String())
	}
	if deps.stored != opsettings.DefaultVoiceSettings() {
		t.Fatalf("expected reset settings, got %+v", deps.stored)
	}
	if len(deps.auditCalls) != 2 || deps.configChanged != 2 {
		t.Fatalf("expected 2 audit calls & 2 configChanged, got %d / %d", len(deps.auditCalls), deps.configChanged)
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
