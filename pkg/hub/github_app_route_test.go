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
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// signWebhookPayload creates a webhook signature for testing.
func signWebhookPayload(payload []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	return fmt.Sprintf("sha256=%x", mac.Sum(nil))
}

func TestHandleGitHubWebhook_Ping(t *testing.T) {
	srv, _ := webhookTestServer(t)

	payload := []byte(`{"zen":"Practicality beats purity."}`)
	sig := signWebhookPayload(payload, "test-webhook-secret")

	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(payload))
	req.Header.Set("X-GitHub-Event", "ping")
	req.Header.Set("X-GitHub-Delivery", "test-delivery-1")
	req.Header.Set("X-Hub-Signature-256", sig)

	rec := httptest.NewRecorder()
	srv.handleGitHubWebhook(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]string
	_ = json.NewDecoder(rec.Body).Decode(&resp)
	if resp["status"] != "pong" {
		t.Errorf("expected pong, got %s", resp["status"])
	}
}

func TestHandleGitHubWebhook_NoSecretConfigured_UnsignedRejected(t *testing.T) {
	// The capture must run before testServer: testServer's New() call binds
	// the Server's subsystem loggers (logging.Subsystem) to whatever
	// slog.Default() is at that moment, and that binding does not follow a
	// later slog.SetDefault swap. Capturing afterward could leave the
	// "secret lookup failed" check below unable to observe a log line
	// written through a subsystem logger, making the absence check vacuous.
	//
	// A "not configured" secret lookup (store.ErrNotFound) must not be treated
	// as a backend error: only the once-per-process "not configured" WARN
	// should fire, not the per-request "secret lookup failed" WARN.
	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	srv, s := testServer(t)
	ctx := context.Background()

	// Positive control: New() unconditionally logs an Info line during
	// construction, so the capture must have observed something. This
	// guards against a misrouted capture making the absence check below
	// pass vacuously.
	requireLogCaptureLive(t, &logBuf, serverConstructionLogLine)

	payload := mustJSON(t, map[string]interface{}{
		"action": "created",
		"installation": map[string]interface{}{
			"id":     987654321,
			"app_id": 42,
			"account": map[string]interface{}{
				"login": "example-org",
				"type":  "Organization",
			},
			"repository_selection": "all",
		},
		"repositories": []map[string]interface{}{
			{"id": 1, "full_name": "example-org/example-repo", "name": "example-repo"},
		},
	})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(payload))
	req.Header.Set("X-GitHub-Event", "installation")
	req.Header.Set("X-GitHub-Delivery", "test-delivery-no-secret-1")
	req.Header.Set("Content-Type", "application/json")
	// Deliberately no Authorization header and no X-Hub-Signature-256 header.

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d: %s", rec.Code, rec.Body.String())
	}

	if _, err := s.GetGitHubInstallation(ctx, 987654321); err == nil {
		t.Fatal("expected no installation row to be created when no webhook secret is configured")
	}

	if strings.Contains(logBuf.String(), "secret lookup failed") {
		t.Errorf("expected no \"secret lookup failed\" WARN for a not-configured secret, got log: %s", logBuf.String())
	}
}

func TestHandleGitHubWebhook_NoSecretConfigured_BogusSignatureRejected(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	payload := mustJSON(t, map[string]interface{}{
		"action": "created",
		"installation": map[string]interface{}{
			"id":     987654322,
			"app_id": 42,
			"account": map[string]interface{}{
				"login": "example-org",
				"type":  "Organization",
			},
			"repository_selection": "all",
		},
		"repositories": []map[string]interface{}{
			{"id": 1, "full_name": "example-org/example-repo", "name": "example-repo"},
		},
	})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(payload))
	req.Header.Set("X-GitHub-Event", "installation")
	req.Header.Set("X-GitHub-Delivery", "test-delivery-no-secret-2")
	req.Header.Set("X-Hub-Signature-256", "sha256=deadbeef")

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d: %s", rec.Code, rec.Body.String())
	}

	if _, err := s.GetGitHubInstallation(ctx, 987654322); err == nil {
		t.Fatal("expected no installation row to be created when no webhook secret is configured")
	}
}

func TestHandleGitHubWebhook_NoSecretConfigured_PingRejected(t *testing.T) {
	srv, _ := testServer(t)

	payload := []byte(`{"zen":"Practicality beats purity."}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(payload))
	req.Header.Set("X-GitHub-Event", "ping")
	req.Header.Set("X-GitHub-Delivery", "test-delivery-no-secret-3")
	// No signature header at all — even ping must not be let through.

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestHandleGitHubWebhook_SecretConfigured_ValidSignatureStillProcessed guards
// against regressing the existing behavior: when a secret IS configured and
// the signature is valid, the request must still be processed normally.
func TestHandleGitHubWebhook_SecretConfigured_ValidSignatureStillProcessed(t *testing.T) {
	srv, _ := webhookTestServer(t)

	payload := []byte(`{"zen":"Practicality beats purity."}`)
	sig := signWebhookPayload(payload, "test-webhook-secret")

	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(payload))
	req.Header.Set("X-GitHub-Event", "ping")
	req.Header.Set("X-GitHub-Delivery", "test-delivery-valid-sig")
	req.Header.Set("X-Hub-Signature-256", sig)

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]string
	_ = json.NewDecoder(rec.Body).Decode(&resp)
	if resp["status"] != "pong" {
		t.Errorf("expected pong, got %s", resp["status"])
	}
}

// TestHandleGitHubWebhook_SecretConfigured_WrongSignatureRejected guards
// against regressing the existing behavior: when a secret IS configured, a
// wrong signature must still be rejected with 401.
func TestHandleGitHubWebhook_SecretConfigured_WrongSignatureRejected(t *testing.T) {
	srv, _ := webhookTestServer(t)

	payload := []byte(`{"action":"created"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(payload))
	req.Header.Set("X-GitHub-Event", "installation")
	req.Header.Set("X-Hub-Signature-256", "sha256=badsignature")

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestHandleGitHubWebhook_InvalidSignature(t *testing.T) {
	srv, _ := webhookTestServer(t)

	payload := []byte(`{"action":"created"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(payload))
	req.Header.Set("X-GitHub-Event", "installation")
	req.Header.Set("X-Hub-Signature-256", "sha256=badsignature")

	rec := httptest.NewRecorder()
	srv.handleGitHubWebhook(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestHandleGitHubWebhook_SignatureFailureReasons_Uniform401AndNoCanaries(t *testing.T) {
	const (
		secretCanary  = "CANARY_GH_APP_SECRET_9879"
		wrongSecret   = "CANARY_GH_APP_WRONG_SECRET_9879"
		payloadCanary = "CANARY_GH_APP_PAYLOAD_9879"
		malformedSig  = "CANARY_GH_APP_MALFORMED_SIG_9879"
	)

	srv, _ := webhookTestServer(t)
	srv.mu.Lock()
	srv.config.GitHubAppConfig.WebhookSecret = secretCanary
	srv.mu.Unlock()

	var auditBuf bytes.Buffer
	now := time.Date(2026, 11, 29, 7, 30, 0, 0, time.UTC)
	srv.githubWebhookIngress.mu.Lock()
	srv.githubWebhookIngress.auditLogger = slog.New(slog.NewJSONHandler(&auditBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	srv.githubWebhookIngress.nowFn = func() time.Time { return now }
	srv.githubWebhookIngress.mu.Unlock()

	payload := []byte(`{"action":"created","private":"` + payloadCanary + `"}`)
	wrongSig := signWebhookPayload(payload, wrongSecret)
	realSig := signWebhookPayload(payload, secretCanary)
	wrongHex := strings.TrimPrefix(wrongSig, "sha256=")
	realHex := strings.TrimPrefix(realSig, "sha256=")

	send := func(sig string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(payload))
		req.Header.Set("X-GitHub-Event", "installation")
		if sig != "" {
			req.Header.Set("X-Hub-Signature-256", sig)
		}
		rec := httptest.NewRecorder()
		srv.handleGitHubWebhook(rec, req)
		return rec
	}

	// 1. Precheck (malformed signature).
	recPrecheck := send(malformedSig)
	if recPrecheck.Code != http.StatusUnauthorized {
		t.Fatalf("precheck: expected 401, got %d: %s", recPrecheck.Code, recPrecheck.Body.String())
	}

	// Advance past the 1-minute failure audit window so mismatch emits its own line.
	now = now.Add(2 * time.Minute)

	// 2. Mismatch (valid sha256=<64 hex> format, wrong secret).
	recMismatch := send(wrongSig)
	if recMismatch.Code != http.StatusUnauthorized {
		t.Fatalf("mismatch: expected 401, got %d: %s", recMismatch.Code, recMismatch.Body.String())
	}

	// Constraint 1: uniform 401 response across reasons.
	if !bytes.Equal(recPrecheck.Body.Bytes(), recMismatch.Body.Bytes()) {
		t.Fatalf("401 bodies differ between precheck and mismatch:\nprecheck: %s\nmismatch: %s",
			recPrecheck.Body.String(), recMismatch.Body.String())
	}
	if fmt.Sprintf("%v", recPrecheck.Header()) != fmt.Sprintf("%v", recMismatch.Header()) {
		t.Fatalf("401 headers differ between precheck and mismatch: %v vs %v",
			recPrecheck.Header(), recMismatch.Header())
	}

	// Audit lines carry closed reasons.
	lines := strings.Split(strings.TrimSpace(auditBuf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 audit lines, got %d:\n%s", len(lines), auditBuf.String())
	}
	wantReasons := []string{trigger.SignatureFailureReasonPrecheck, trigger.SignatureFailureReasonMismatch}
	for i, want := range wantReasons {
		var entry map[string]any
		if err := json.Unmarshal([]byte(lines[i]), &entry); err != nil {
			t.Fatalf("unmarshal audit line %d: %v", i, err)
		}
		if entry["event_type"] != trigger.AuditEventSignatureFailed {
			t.Errorf("line %d event_type = %v, want %s", i, entry["event_type"], trigger.AuditEventSignatureFailed)
		}
		if entry["source_kind"] != store.TriggerSourceKindGitHub {
			t.Errorf("line %d source_kind = %v, want %s", i, entry["source_kind"], store.TriggerSourceKindGitHub)
		}
		if entry["reason"] != want {
			t.Errorf("line %d reason = %v, want %s", i, entry["reason"], want)
		}
	}

	// Constraint 2: no secret, payload, signature, or digest canaries in audit or HTTP output.
	canaries := []string{secretCanary, wrongSecret, payloadCanary, malformedSig, wrongSig, wrongHex, realSig, realHex}
	for _, out := range []string{auditBuf.String(), recPrecheck.Body.String(), recMismatch.Body.String()} {
		for _, c := range canaries {
			if strings.Contains(out, c) {
				t.Errorf("output leaked canary %q: %s", c, out)
			}
		}
	}
}

func TestHandleGitHubWebhook_IgnoredEvent(t *testing.T) {
	srv, _ := webhookTestServer(t)

	payload := []byte(`{"action":"completed"}`)
	sig := signWebhookPayload(payload, "test-webhook-secret")

	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(payload))
	req.Header.Set("X-GitHub-Event", "check_run")
	req.Header.Set("X-Hub-Signature-256", sig)

	rec := httptest.NewRecorder()
	srv.handleGitHubWebhook(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rec.Code)
	}

	var resp map[string]string
	_ = json.NewDecoder(rec.Body).Decode(&resp)
	if resp["status"] != "ignored" {
		t.Errorf("expected ignored status, got %s", resp["status"])
	}
}

func TestHandleGitHubWebhook_MethodNotAllowed(t *testing.T) {
	srv, _ := webhookTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/webhooks/github", nil)
	rec := httptest.NewRecorder()
	srv.handleGitHubWebhook(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("expected 405, got %d", rec.Code)
	}
}
