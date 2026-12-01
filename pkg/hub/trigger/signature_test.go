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

package trigger

import (
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestVerifyScionV1SignatureWithWindow(t *testing.T) {
	secret := "test-secret-123"
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	body := []byte(`{"ok":true}`)

	// 60s window accepts +/-59s and rejects +/-61s.
	sigWithin := SignScionV1(secret, now.Unix()-59, "d1", "ev", "sub", body)
	if !VerifyScionV1SignatureWithWindow(secret, now, 60*time.Second, sigWithin, "d1", "ev", "sub", body) {
		t.Fatalf("expected 59s-old signature to pass 60s window")
	}
	sigOutside := SignScionV1(secret, now.Unix()-61, "d1", "ev", "sub", body)
	if VerifyScionV1SignatureWithWindow(secret, now, 60*time.Second, sigOutside, "d1", "ev", "sub", body) {
		t.Fatalf("expected 61s-old signature to fail 60s window")
	}

	// 900s window accepts 899s and rejects 901s; >900s is clamped to 900s.
	sig899 := SignScionV1(secret, now.Unix()-899, "d1", "ev", "sub", body)
	if !VerifyScionV1SignatureWithWindow(secret, now, 900*time.Second, sig899, "d1", "ev", "sub", body) {
		t.Fatalf("expected 899s-old signature to pass 900s window")
	}
	sig901 := SignScionV1(secret, now.Unix()-901, "d1", "ev", "sub", body)
	if VerifyScionV1SignatureWithWindow(secret, now, 3600*time.Second, sig901, "d1", "ev", "sub", body) {
		t.Fatalf("expected window > 900s to clamp to 900s and reject 901s-old signature")
	}

	// <30s is clamped to 30s.
	sig25 := SignScionV1(secret, now.Unix()-25, "d1", "ev", "sub", body)
	if !VerifyScionV1SignatureWithWindow(secret, now, 5*time.Second, sig25, "d1", "ev", "sub", body) {
		t.Fatalf("expected window < 30s to clamp to 30s and accept 25s-old signature")
	}
}

func TestSourceReplayProtected(t *testing.T) {
	RegisterTestSourceKind(t, store.TriggerSourceKindGitHub, SourceKindPolicy{
		ReplayProtected: true,
	})
	cases := []struct {
		name       string
		sourceKind string
		ep         *store.WebhookEndpoint
		want       bool
	}{
		{
			name:       "webhook_hub_token_with_scion_v1",
			sourceKind: store.TriggerSourceKindWebhook,
			ep:         &store.WebhookEndpoint{AuthMode: store.WebhookAuthModeHubToken, SignatureMode: store.WebhookSignatureModeScionV1},
			want:       true,
		},
		{
			name:       "webhook_hub_token_with_body_only",
			sourceKind: store.TriggerSourceKindWebhook,
			ep:         &store.WebhookEndpoint{AuthMode: store.WebhookAuthModeHubToken, SignatureMode: store.WebhookSignatureModeBodyOnly},
			want:       true,
		},
		{
			name:       "webhook_scion_v1",
			sourceKind: store.TriggerSourceKindWebhook,
			ep:         &store.WebhookEndpoint{SignatureMode: store.WebhookSignatureModeScionV1},
			want:       true,
		},
		{
			name:       "webhook_stripe_v1",
			sourceKind: store.TriggerSourceKindWebhook,
			ep:         &store.WebhookEndpoint{SignatureMode: "stripe_v1"},
			want:       true,
		},
		{
			name:       "webhook_body_only",
			sourceKind: store.TriggerSourceKindWebhook,
			ep:         &store.WebhookEndpoint{SignatureMode: store.WebhookSignatureModeBodyOnly},
			want:       false,
		},
		{
			name:       "webhook_github_v1",
			sourceKind: store.TriggerSourceKindWebhook,
			ep:         &store.WebhookEndpoint{SignatureMode: "github_v1"},
			want:       false,
		},
		{
			name:       "webhook_empty_mode",
			sourceKind: store.TriggerSourceKindWebhook,
			ep:         &store.WebhookEndpoint{},
			want:       false,
		},
		{
			name:       "webhook_nil_endpoint",
			sourceKind: store.TriggerSourceKindWebhook,
			ep:         nil,
			want:       false,
		},
		{
			name:       "github_app_source",
			sourceKind: store.TriggerSourceKindGitHub,
			ep:         nil,
			want:       true,
		},
		{
			name:       "unknown_source_kind",
			sourceKind: "custom",
			ep:         &store.WebhookEndpoint{SignatureMode: store.WebhookSignatureModeScionV1},
			want:       false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SourceReplayProtected(tc.sourceKind, tc.ep); got != tc.want {
				t.Errorf("SourceReplayProtected(%q, %+v) = %v, want %v", tc.sourceKind, tc.ep, got, tc.want)
			}
		})
	}
}

func TestFireReplaySafe(t *testing.T) {
	RegisterTestSourceKind(t, store.TriggerSourceKindGitHub, SourceKindPolicy{
		ReplayProtected: true,
	})
	cases := []struct {
		name       string
		sourceKind string
		ep         *store.WebhookEndpoint
		attrs      map[string]string
		want       string
	}{
		{
			name:       "hmac_scion_v1_with_delivery_ok",
			sourceKind: store.TriggerSourceKindWebhook,
			ep:         &store.WebhookEndpoint{AuthMode: store.WebhookAuthModeHMAC, SignatureMode: store.WebhookSignatureModeScionV1},
			attrs:      map[string]string{"delivery": "deliv-1"},
			want:       "",
		},
		{
			name:       "hmac_scion_v1_missing_delivery_refused",
			sourceKind: store.TriggerSourceKindWebhook,
			ep:         &store.WebhookEndpoint{AuthMode: store.WebhookAuthModeHMAC, SignatureMode: store.WebhookSignatureModeScionV1},
			attrs:      map[string]string{},
			want:       FireReplayReasonMissingDeliveryID,
		},
		{
			name:       "hmac_ingested_missing_delivery_then_ep_flipped_to_hub_token_still_refused",
			sourceKind: store.TriggerSourceKindWebhook,
			ep:         &store.WebhookEndpoint{AuthMode: store.WebhookAuthModeHubToken, SignatureMode: store.WebhookSignatureModeScionV1},
			attrs:      map[string]string{"signature_mode": store.WebhookSignatureModeScionV1},
			want:       FireReplayReasonMissingDeliveryID,
		},
		{
			name:       "hub_token_ingested_without_delivery_then_ep_flipped_to_hmac_ok",
			sourceKind: store.TriggerSourceKindWebhook,
			ep:         &store.WebhookEndpoint{AuthMode: store.WebhookAuthModeHMAC, SignatureMode: store.WebhookSignatureModeScionV1},
			attrs:      map[string]string{"signature_mode": store.WebhookAuthModeHubToken},
			want:       "",
		},
		{
			name:       "hub_token_without_delivery_ok",
			sourceKind: store.TriggerSourceKindWebhook,
			ep:         &store.WebhookEndpoint{AuthMode: store.WebhookAuthModeHubToken, SignatureMode: store.WebhookSignatureModeBodyOnly},
			attrs:      nil,
			want:       "",
		},
		{
			name:       "hmac_body_only_not_replay_protected",
			sourceKind: store.TriggerSourceKindWebhook,
			ep:         &store.WebhookEndpoint{AuthMode: store.WebhookAuthModeHMAC, SignatureMode: store.WebhookSignatureModeBodyOnly},
			attrs:      map[string]string{"delivery": "deliv-2"},
			want:       FireReplayReasonSourceNotProtected,
		},
		{
			name:       "hmac_github_v1_not_replay_protected",
			sourceKind: store.TriggerSourceKindWebhook,
			ep:         &store.WebhookEndpoint{AuthMode: store.WebhookAuthModeHMAC, SignatureMode: store.WebhookSignatureModeGitHubV1},
			attrs:      map[string]string{"signature_mode": store.WebhookSignatureModeGitHubV1, "delivery": "gh-deliv-1"},
			want:       FireReplayReasonSourceNotProtected,
		},
		{
			name:       "github_v1_ingested_then_ep_flipped_to_scion_v1_still_refused",
			sourceKind: store.TriggerSourceKindWebhook,
			ep:         &store.WebhookEndpoint{AuthMode: store.WebhookAuthModeHMAC, SignatureMode: store.WebhookSignatureModeScionV1},
			attrs:      map[string]string{"signature_mode": store.WebhookSignatureModeGitHubV1, "delivery": "gh-deliv-2"},
			want:       FireReplayReasonSourceNotProtected,
		},
		{
			name:       "hmac_stripe_v1_with_delivery_ok",
			sourceKind: store.TriggerSourceKindWebhook,
			ep:         &store.WebhookEndpoint{AuthMode: store.WebhookAuthModeHMAC, SignatureMode: store.WebhookSignatureModeStripeV1},
			attrs:      map[string]string{"signature_mode": store.WebhookSignatureModeStripeV1, "delivery": "evt_123"},
			want:       "",
		},
		{
			name:       "hmac_stripe_v1_missing_delivery_refused",
			sourceKind: store.TriggerSourceKindWebhook,
			ep:         &store.WebhookEndpoint{AuthMode: store.WebhookAuthModeHMAC, SignatureMode: store.WebhookSignatureModeStripeV1},
			attrs:      map[string]string{"signature_mode": store.WebhookSignatureModeStripeV1},
			want:       FireReplayReasonMissingDeliveryID,
		},
		{
			name:       "github_source_ok",
			sourceKind: store.TriggerSourceKindGitHub,
			ep:         nil,
			attrs:      nil,
			want:       "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := FireReplaySafe(tc.sourceKind, tc.ep, tc.attrs); got != tc.want {
				t.Errorf("FireReplaySafe() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWebhookEventVerificationMode(t *testing.T) {
	epHMAC := &store.WebhookEndpoint{AuthMode: store.WebhookAuthModeHMAC, SignatureMode: store.WebhookSignatureModeScionV1}
	epHT := &store.WebhookEndpoint{AuthMode: store.WebhookAuthModeHubToken, SignatureMode: store.WebhookSignatureModeScionV1}

	if got := WebhookEventVerificationMode(map[string]string{"signature_mode": "scion_v1"}, epHT); got != "scion_v1" {
		t.Fatalf("recorded attr should win over flipped hub_token endpoint: got %q", got)
	}
	if got := WebhookEventVerificationMode(map[string]string{"signature_mode": "hub_token"}, epHMAC); got != "hub_token" {
		t.Fatalf("recorded attr should win over flipped hmac endpoint: got %q", got)
	}
	if got := WebhookEventVerificationMode(nil, epHT); got != "hub_token" {
		t.Fatalf("fallback to hub_token endpoint: got %q", got)
	}
	if got := WebhookEventVerificationMode(map[string]string{}, epHMAC); got != "scion_v1" {
		t.Fatalf("fallback to hmac endpoint signature_mode: got %q", got)
	}
	if got := WebhookEventVerificationMode(map[string]string{"signature_mode": "spoofed_mode"}, epHMAC); got != "scion_v1" {
		t.Fatalf("unrecognized/spoofed attr must fall back to endpoint: got %q", got)
	}
	if got := WebhookEventVerificationMode(nil, nil); got != "" {
		t.Fatalf("nil attrs and nil endpoint: got %q", got)
	}
}

func TestVerifyScionV1Signature_WebUICurlExampleVector(t *testing.T) {
	// Matches the exact canonical string and openssl HMAC vector tested in
	// web/src/components/triggers/webhook-endpoint-list.test.ts (R2), including
	// a body ending in a trailing newline.
	const (
		secret   = "test-secret-key"
		ts       = int64(1700000000)
		delivery = "deliv-42"
		event    = ""
		subject  = "service/api"
		body     = "{\"status\":\"ok\"}\n"
		wantHex  = "bab6dadd269fac38afc019afc0b0f443a054772d5b0ba57837135717351de9de"
	)
	now := time.Unix(ts+5, 0)
	sigHeader := "t=1700000000,v1=" + wantHex
	if !VerifyScionV1Signature(secret, now, sigHeader, delivery, event, subject, []byte(body)) {
		t.Fatalf("VerifyScionV1Signature rejected the Web UI curl example vector (want %s)", SignScionV1(secret, ts, delivery, event, subject, []byte(body)))
	}
}
