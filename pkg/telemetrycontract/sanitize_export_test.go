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

package telemetrycontract

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestSanitizeUUID(t *testing.T) {
	validUUID := "550e8400-e29b-41d4-a716-446655440000"
	cases := []struct {
		name    string
		in      string
		wantVal string
		wantRed bool
	}{
		{"empty not redacted", "", "", false},
		{"canonical uuid", validUUID, validUUID, false},
		{"uppercase uuid normalized", strings.ToUpper(validUUID), validUUID, false},
		{"unhyphenated 32-char hex rejected", "550e8400e29b41d4a716446655440000", "", true},
		{"urn wrapper rejected", "urn:uuid:" + validUUID, "", true},
		{"email rejected", "alice@example.com", "", true},
		{"human name rejected", "AliceSmith", "", true},
		{"alphanumeric secret rejected", "AlphaSecretToken987654321", "", true},
		{"canary slug rejected", "CanarySecretSlug42", "", true},
		{"display name rejected", "alice_display_name", "", true},
		{"path rejected", "/etc/passwd", "", true},
		{"nul byte rejected", validUUID + "\x00", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotVal, gotRed := SanitizeUUID(tc.in)
			if gotVal != tc.wantVal || gotRed != tc.wantRed {
				t.Errorf("SanitizeUUID(%q) = (%q, %v), want (%q, %v)", tc.in, gotVal, gotRed, tc.wantVal, tc.wantRed)
			}
		})
	}
}

func TestFieldSpecificTypedIDs(t *testing.T) {
	validUUID := "550e8400-e29b-41d4-a716-446655440000"
	validULID := "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	validRID := "rid1_0123456789abcdef0123456789abcdef"
	validCall := "call_AbCdEf123456"
	validToolU := "toolu_01XyZ987654321"

	// Principal IDs accept UUID or ULID only (must reject rid1_, call_, toolu_, names, slugs).
	for _, ok := range []string{validUUID, validULID} {
		if v, red := SanitizePrincipalID(ok); v != ok || red {
			t.Errorf("SanitizePrincipalID(%q) = (%q, %v), want (%q, false)", ok, v, red, ok)
		}
	}
	for _, bad := range []string{validRID, validCall, validToolU, "CanarySecretSlug42", "alice_display_name", "AliceSmith", "alice@example.com", "agent 123", "projects/secret/agents/1", "user:alice", "call_abc\x00def12345"} {
		if v, red := SanitizePrincipalID(bad); v != "" || !red {
			t.Errorf("SanitizePrincipalID(%q) = (%q, %v), want ('', true)", bad, v, red)
		}
	}

	// Run IDs accept UUID, ULID, or rid1_ only.
	for _, ok := range []string{validUUID, validULID, validRID} {
		if v, red := SanitizeRunID(ok); v != ok || red {
			t.Errorf("SanitizeRunID(%q) = (%q, %v), want (%q, false)", ok, v, red, ok)
		}
	}
	for _, bad := range []string{validCall, validToolU, "CanarySecretSlug42", "rid1_" + strings.Repeat("a", 65)} {
		if v, red := SanitizeRunID(bad); v != "" || !red {
			t.Errorf("SanitizeRunID(%q) = (%q, %v), want ('', true)", bad, v, red)
		}
	}

	// Delivery IDs accept UUID, ULID, rid1_; unknown non-empty formats are HMAC-pseudonymized.
	for _, ok := range []string{validUUID, validULID, validRID} {
		if v, red := SanitizeDeliveryID("hub-salt", ok); v != ok || red {
			t.Errorf("SanitizeDeliveryID(%q) = (%q, %v), want (%q, false)", ok, v, red, ok)
		}
	}
	delPseudo, delRed := SanitizeDeliveryID("hub-salt", "CanarySecretSlug42")
	if !delRed || !strings.HasPrefix(delPseudo, "hmac_") || strings.Contains(delPseudo, "Canary") {
		t.Errorf("SanitizeDeliveryID(unknown) = (%q, %v), want (hmac_..., true)", delPseudo, delRed)
	}
	// Empty salt fails closed (no public constant fallback key).
	if v, red := SanitizeDeliveryID("", "CanarySecretSlug42"); v != "" || !red {
		t.Errorf("SanitizeDeliveryID(empty salt) = (%q, %v), want ('', true)", v, red)
	}
	if v := PseudonymizeOpaqueID("", "secret"); v != "" {
		t.Errorf("PseudonymizeOpaqueID(empty salt) = %q, want ''", v)
	}

	// Tool call IDs accept UUID, ULID, call_, toolu_; other non-empty values get per-hub HMAC.
	for _, ok := range []string{validUUID, validULID, validCall, validToolU} {
		if v, red := SanitizeToolCallID("hub-salt", ok); v != ok || red {
			t.Errorf("SanitizeToolCallID(%q) = (%q, %v), want (%q, false)", ok, v, red, ok)
		}
	}
	pseudo, red := SanitizeToolCallID("hub-salt", "CanarySecretSlug42")
	if !red || !strings.HasPrefix(pseudo, "hmac_") || strings.Contains(pseudo, "Canary") {
		t.Errorf("SanitizeToolCallID(non-standard) = (%q, %v), want (hmac_..., true)", pseudo, red)
	}
}

func TestSanitizeChannel_ProductionChannels(t *testing.T) {
	wantKnown := []string{
		"web", "discord", "telegram", "slack", "teams", "gchat", "googlechat",
		messages.SystemCategoryScheduler,
		messages.SystemCategoryArtifactReview,
		messages.SystemCategoryArtifactOwnershipTransferred,
		"trigger", "webhook", "github", "voice", "live", "cli", "api", "email", "internal", "agent",
	}
	for _, ch := range wantKnown {
		got := SanitizeChannel(ch)
		if got == nil || *got != ch {
			t.Errorf("SanitizeChannel(%q) = %v, want %q", ch, got, ch)
		}
	}
	if got := SanitizeChannel("CanarySecretSlug42"); got == nil || *got != "other" {
		t.Errorf("SanitizeChannel(unknown) = %v, want other", got)
	}
	if got := SanitizeChannel(""); got != nil {
		t.Errorf("SanitizeChannel('') = %v, want nil", got)
	}
}

func TestDedupeKeysRejectEmptyIDs(t *testing.T) {
	if _, err := (MessageExportRecordV1{HubID: "h1"}).MarshalNDJSONLine(); err == nil {
		t.Fatal("MessageExportRecordV1 with empty message_id must fail MarshalNDJSONLine")
	}
	if _, err := (DeliveryExportRecordV1{HubID: "h1"}).MarshalNDJSONLine(); err == nil {
		t.Fatal("DeliveryExportRecordV1 with empty event_id must fail MarshalNDJSONLine")
	}
}

func TestParsePrincipalKind(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"user:alice@example.com", "user"},
		{"USER:Bob@Corp.io", "user"},
		{"agent:worker-1", "agent"},
		{"system", "system"},
		{"system:scheduler", "system"},
		{"broker:b-123", "broker"},
		{"thread:550e8400-e29b-41d4-a716-446655440000", "thread"},
		{"group:eng", "group"},
		{"delegate:abc", "delegate"},
		{"participant:xyz", "participant"},
		{"AliceSmith", "unknown"},
		{"secret:AlphaSecretToken987654321", "unknown"},
		{"", "unknown"},
	}
	for _, tc := range cases {
		if got := ParsePrincipalKind(tc.in); got != tc.want {
			t.Errorf("ParsePrincipalKind(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestIsBookkeepingMessage(t *testing.T) {
	if !IsBookkeepingMessage("event", "user") {
		t.Error("msg_type=event should be bookkeeping")
	}
	if !IsBookkeepingMessage("instruction", "participant") {
		t.Error("recipient_kind=participant should be bookkeeping")
	}
	if IsBookkeepingMessage("system", "agent") {
		t.Error("visible system notice (msg_type=system, recipient_kind=agent) must NOT be bookkeeping")
	}
	if IsBookkeepingMessage("instruction", "agent") {
		t.Error("instruction to agent must NOT be bookkeeping")
	}
}

func TestSanitizeHarnessConfig(t *testing.T) {
	cfg, hash := SanitizeHarnessConfig("hub-salt-1", "claude")
	if cfg == nil || *cfg != "claude" || hash != nil {
		t.Fatalf("built-in claude: got (%v, %v), want (claude, nil)", cfg, hash)
	}
	cfg, hash = SanitizeHarnessConfig("hub-salt-1", "my-secret-custom-harness-slug")
	if cfg == nil || *cfg != "custom" || hash == nil || !strings.HasPrefix(*hash, "hmac_") || len(*hash) != 21 {
		t.Fatalf("custom slug: got (%v, %v), want (custom, hmac_<16hex>)", cfg, hash)
	}
	if strings.Contains(*hash, "secret") {
		t.Fatalf("hash leaked raw slug: %q", *hash)
	}
	cfg, hash = SanitizeHarnessConfig("hub-salt-1", "")
	if cfg != nil || hash != nil {
		t.Fatalf("empty: got (%v, %v), want (nil, nil)", cfg, hash)
	}
}

func TestMessageExportRecordV1_PrivacyCanary(t *testing.T) {
	sentinels := []string{
		"canary-alice@secret-corp.example",
		"AliceSmith",
		"AlphaSecretToken987654321",
		"/home/alice/private/secret-key.pem",
		"https://internal.secret.example/token=xyz987",
		"SUPER_SECRET_PROMPT_BODY_DO_NOT_LEAK",
	}

	var logBuf syncBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	var redacted bool
	sanitizeID := func(raw string) *string {
		v, r := SanitizePrincipalID(raw)
		if r {
			redacted = true
			logger.Warn("sanitized non-opaque id", "field_redacted", true)
			return nil
		}
		if v == "" {
			return nil
		}
		return &v
	}
	sanitizeUUIDPtr := func(raw string) *string {
		v, r := SanitizeUUID(raw)
		if r {
			redacted = true
			return nil
		}
		if v == "" {
			return nil
		}
		return &v
	}

	senderKind := ParsePrincipalKind("user:" + sentinels[0])
	recipientKind := ParsePrincipalKind("agent:" + sentinels[1])
	msgType := SanitizeMessageType(sentinels[2])

	rec := MessageExportRecordV1{
		SchemaVersion:        MessageExportSchemaVersionV1,
		ProducerBuild:        "deadbeef",
		HubID:                "f457dad9e8e4",
		MessageID:            "550e8400-e29b-41d4-a716-446655440000",
		ProjectID:            "660e8400-e29b-41d4-a716-446655440000",
		ConversationID:       sanitizeUUIDPtr(sentinels[3]),
		EventTS:              "2027-01-02T12:00:00Z",
		SenderKind:           senderKind,
		SenderID:             sanitizeID(sentinels[0]),
		RecipientKind:        recipientKind,
		RecipientID:          sanitizeID(sentinels[1]),
		AgentID:              sanitizeID(sentinels[2]),
		IDRedacted:           redacted,
		MsgType:              msgType,
		Channel:              SanitizeChannel(sentinels[4]),
		IsBookkeeping:        IsBookkeepingMessage(msgType, recipientKind),
		FanoutPrimaryID:      sanitizeUUIDPtr(sentinels[4]),
		ReplyToMessageID:     sanitizeUUIDPtr(sentinels[5]),
		SourceConversationID: sanitizeUUIDPtr(sentinels[0]),
		SourceMessageID:      sanitizeUUIDPtr(sentinels[2]),
		SenderProjectID:      sanitizeUUIDPtr(sentinels[3]),
		RecipientProjectID:   sanitizeUUIDPtr(sentinels[1]),
		IsDelegated:          true,
		MsgBytes:             int64(len(sentinels[5])),
	}

	line, err := rec.MarshalNDJSONLine()
	if err != nil {
		t.Fatalf("MarshalNDJSONLine() error = %v", err)
	}
	if !rec.IDRedacted {
		t.Fatal("expected IDRedacted = true for canary inputs")
	}

	ndjsonStr := string(line)
	logStr := logBuf.String()
	for _, s := range sentinels {
		if strings.Contains(ndjsonStr, s) {
			t.Errorf("privacy canary FAILED: NDJSON leaked sentinel %q in %s", s, ndjsonStr)
		}
		if strings.Contains(logStr, s) {
			t.Errorf("privacy canary FAILED: log output leaked sentinel %q in %s", s, logStr)
		}
	}

	// Verify JSON structure has explicit nulls and exact schema_version=1.
	var decoded map[string]any
	if err := json.Unmarshal(line, &decoded); err != nil {
		t.Fatalf("json.Unmarshal error = %v", err)
	}
	if decoded["schema_version"] != float64(1) {
		t.Errorf("schema_version = %v, want 1", decoded["schema_version"])
	}
	if decoded["msg_type"] != "other" {
		t.Errorf("msg_type = %v, want other", decoded["msg_type"])
	}
	if decoded["channel"] != "other" {
		t.Errorf("channel = %v, want other", decoded["channel"])
	}
	for _, nullField := range []string{"sender_id", "recipient_id", "agent_id", "conversation_id", "reply_to_message_id"} {
		val, exists := decoded[nullField]
		if !exists || val != nil {
			t.Errorf("field %q = (%v, exists=%v), want explicit JSON null", nullField, val, exists)
		}
	}
}

func TestDeliveryExportRecordV1_PrivacyCanary(t *testing.T) {
	sentinels := []string{
		"canary-bob@secret-corp.example",
		"AliceSmith",
		"AlphaSecretToken987654321",
		"/var/lib/scion/secrets/pane.log",
		"https://private.internal/deliver?key=secret123",
		"RAW_TMUX_PANE_PROMPT_CONTENT",
	}

	var logBuf syncBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	hCfg, hHash := SanitizeHarnessConfig("hub-salt-canary", sentinels[2])
	deliveryID, delRed := SanitizeDeliveryID("hub-salt-canary", sentinels[1])
	if delRed {
		logger.Warn("sanitized non-opaque delivery_id", "redacted", true)
	}
	var runIDPtr *string
	if v, r := SanitizeRunID(sentinels[0]); !r && v != "" {
		runIDPtr = &v
	}
	var brokerIDPtr *string
	if v, r := SanitizeUUID(sentinels[3]); !r && v != "" {
		brokerIDPtr = &v
	}

	rec := DeliveryExportRecordV1{
		SchemaVersion:     DeliveryExportSchemaVersionV1,
		ProducerBuild:     "deadbeef",
		HubID:             "f457dad9e8e4",
		EventID:           "550e8400-e29b-41d4-a716-446655440001",
		DeliveryID:        deliveryID,
		EventTS:           "2027-01-02T12:00:00Z",
		Source:            SanitizeDeliverySource(sentinels[4]),
		ProjectID:         "660e8400-e29b-41d4-a716-446655440001",
		AgentID:           "770e8400-e29b-41d4-a716-446655440001",
		RunID:             runIDPtr,
		BrokerID:          brokerIDPtr,
		HarnessConfig:     hCfg,
		HarnessConfigHash: hHash,
		Op:                SanitizeDeliveryOp(sentinels[1]),
		Stage:             SanitizeDeliveryStage(sentinels[2]),
		Outcome:           SanitizeDeliveryOutcome(sentinels[3]),
		BindVerified:      false,
		Reason:            SanitizeDeliveryReason(sentinels[4]),
		ReadyReason:       SanitizeReadyReason(sentinels[5]),
		Verify:            SanitizeDeliveryVerify(sentinels[2]),
		MessageCount:      0,
		MessageLinks:      nil, // Normalize must turn nil into []
	}

	line, err := rec.MarshalNDJSONLine()
	if err != nil {
		t.Fatalf("MarshalNDJSONLine() error = %v", err)
	}

	ndjsonStr := string(line)
	logStr := logBuf.String()
	for _, s := range sentinels {
		if strings.Contains(ndjsonStr, s) {
			t.Errorf("privacy canary FAILED: DeliveryExportRecordV1 NDJSON leaked sentinel %q in %s", s, ndjsonStr)
		}
		if strings.Contains(logStr, s) {
			t.Errorf("privacy canary FAILED: log output leaked sentinel %q in %s", s, logStr)
		}
	}

	var decoded map[string]any
	if err := json.Unmarshal(line, &decoded); err != nil {
		t.Fatalf("json.Unmarshal error = %v", err)
	}
	if decoded["schema_version"] != float64(1) {
		t.Errorf("schema_version = %v, want 1", decoded["schema_version"])
	}
	if decoded["harness_config"] != "custom" {
		t.Errorf("harness_config = %v, want custom", decoded["harness_config"])
	}
	if rawLinks, exists := decoded["message_links"]; exists {
		if links, ok := rawLinks.([]any); !ok || len(links) != 0 {
			t.Errorf("message_links = %#v, want omitted or empty JSON array []", rawLinks)
		}
	}
}
