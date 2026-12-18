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

package messaging

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ---------- RenderDeliveryText ----------

func TestRenderDeliveryText_NilMsg(t *testing.T) {
	result := RenderDeliveryText(RenderDeliveryInput{
		MessageID: "msg-100",
	})
	if result != "" {
		t.Errorf("expected empty string for nil Msg, got %q", result)
	}
}

func TestRenderDeliveryText_PlainBypass(t *testing.T) {
	msg := &messages.StructuredMessage{
		Version:   messages.Version,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Sender:    "user:alice",
		Recipient: "agent:bot",
		Msg:       "raw body text",
		Type:      messages.TypeInstruction,
		Plain:     true,
	}
	result := RenderDeliveryText(RenderDeliveryInput{
		MessageID: "msg-101",
		Msg:       msg,
		CreatedAt: time.Now().UTC(),
	})
	if result != "raw body text" {
		t.Errorf("plain delivery = %q, want %q", result, "raw body text")
	}
}

func TestRenderDeliveryText_UsesRealMessageID(t *testing.T) {
	// RenderDeliveryText passes the real persisted ID via PersistedIdentity
	// into EnvelopeFromStructured, so both the Message and its Addressees carry
	// the genuine identity — no post-hoc override needed. This test verifies:
	//   1. The fabricated "legacy-" ID pattern does NOT leak into the output.
	//   2. The output is valid (non-empty, delimitered envelope).
	//   3. reply_to is omitted (no genuine reply target in this phase).
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	msg := &messages.StructuredMessage{
		Version:   messages.Version,
		Timestamp: now.Format(time.RFC3339),
		Sender:    "user:alice",
		Recipient: "agent:bot",
		Msg:       "Hello agent",
		Type:      messages.TypeInstruction,
	}
	result := RenderDeliveryText(RenderDeliveryInput{
		MessageID: "real-persisted-id-001",
		Msg:       msg,
		CreatedAt: now,
	})

	// Must NOT contain the fabricated legacy ID pattern.
	if strings.Contains(result, "legacy-") {
		t.Error("envelope contains fabricated 'legacy-' identifier, violating the hard constraint")
	}

	// Must produce a valid envelope.
	env := extractDeliveryEnvelope(t, result)
	if env.Msg != "Hello agent" {
		t.Errorf("msg = %q, want %q", env.Msg, "Hello agent")
	}

	// reply_to must be absent (PersistedIdentity.ReplyToID is empty → omit).
	raw := extractRawJSON(t, result)
	if strings.Contains(raw, `"reply_to"`) {
		t.Error("envelope contains reply_to, but no genuine reply target exists")
	}
}

func TestRenderDeliveryText_ReplyToAlwaysOmitted(t *testing.T) {
	// Even if the StructuredMessage has a ThreadID, the render helper
	// must omit reply_to (PersistedIdentity.ReplyToID is empty → omit).
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	msg := &messages.StructuredMessage{
		Version:   messages.Version,
		Timestamp: now.Format(time.RFC3339),
		Sender:    "user:alice",
		Recipient: "agent:bot",
		Msg:       "Replying in thread",
		Type:      messages.TypeInstruction,
	}
	result := RenderDeliveryText(RenderDeliveryInput{
		MessageID: "msg-103",
		Msg:       msg,
		CreatedAt: now,
	})

	raw := extractRawJSON(t, result)
	if strings.Contains(raw, `"reply_to"`) {
		t.Error("envelope contains reply_to, but no genuine reply target exists")
	}
}

func TestRenderDeliveryText_WithConvResult(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	msg := &messages.StructuredMessage{
		Version:   messages.Version,
		Timestamp: now.Format(time.RFC3339),
		Sender:    "user:alice",
		Recipient: "agent:bot",
		Msg:       "Direct message",
		Type:      messages.TypeInstruction,
	}
	conv := &ConversationResult{
		ConversationID: "conv-real-123",
		Kind:           "direct",
		Surface:        "native",
		DisplayName:    "alice ↔ bot",
	}
	result := RenderDeliveryText(RenderDeliveryInput{
		MessageID:  "msg-104",
		ConvResult: conv,
		Msg:        msg,
		CreatedAt:  now,
	})

	env := extractDeliveryEnvelope(t, result)
	if env.Conversation.ID != "conv-real-123" {
		t.Errorf("conversation.id = %q, want %q", env.Conversation.ID, "conv-real-123")
	}
	if env.Conversation.Kind != "direct" {
		t.Errorf("conversation.kind = %q, want %q", env.Conversation.Kind, "direct")
	}
	if env.Conversation.Surface != "native" {
		t.Errorf("conversation.surface = %q, want %q", env.Conversation.Surface, "native")
	}
	if env.Conversation.Name != "alice ↔ bot" {
		t.Errorf("conversation.name = %q, want %q", env.Conversation.Name, "alice ↔ bot")
	}
}

func TestRenderDeliveryText_NilConvResult_OmitsConversation(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	msg := &messages.StructuredMessage{
		Version:   messages.Version,
		Timestamp: now.Format(time.RFC3339),
		Sender:    "user:alice",
		Recipient: "agent:bot",
		Msg:       "Broadcast message",
		Type:      messages.TypeInstruction,
	}
	result := RenderDeliveryText(RenderDeliveryInput{
		MessageID:  "msg-105",
		ConvResult: nil,
		Msg:        msg,
		CreatedAt:  now,
	})

	// The conversation key must be entirely absent from the JSON, not
	// present with empty fields. This is the §4.3 honest-absence rule.
	raw := extractRawJSON(t, result)
	if strings.Contains(raw, `"conversation"`) {
		t.Error("envelope contains \"conversation\" key, want omitted when ConvResult is nil")
	}

	env := extractDeliveryEnvelope(t, result)
	if env.Conversation != nil {
		t.Errorf("Conversation = %+v, want nil (honest absence)", env.Conversation)
	}
}

func TestRenderDeliveryText_UsesPersistedTimestamp(t *testing.T) {
	// The envelope timestamp should come from the persisted row's
	// CreatedAt, not the StructuredMessage's Timestamp.
	msgTime := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	persistTime := time.Date(2026, 9, 1, 14, 30, 0, 0, time.UTC)

	msg := &messages.StructuredMessage{
		Version:   messages.Version,
		Timestamp: msgTime.Format(time.RFC3339),
		Sender:    "user:alice",
		Recipient: "agent:bot",
		Msg:       "Timestamped message",
		Type:      messages.TypeInstruction,
	}
	result := RenderDeliveryText(RenderDeliveryInput{
		MessageID: "msg-106",
		Msg:       msg,
		CreatedAt: persistTime,
	})

	env := extractDeliveryEnvelope(t, result)
	want := "2026-09-01T14:30:00Z"
	if env.Timestamp != want {
		t.Errorf("timestamp = %q, want %q (from persisted CreatedAt)", env.Timestamp, want)
	}
}

// ---------- RenderDeliveryTextWithLookup ----------

// mockConversationGetter implements ConversationGetter for testing.
type mockConversationGetter struct {
	conversations map[string]*store.Conversation
	lookupErr     error
}

func (m *mockConversationGetter) GetConversation(_ context.Context, id string) (*store.Conversation, error) {
	if m.lookupErr != nil {
		return nil, m.lookupErr
	}
	conv, ok := m.conversations[id]
	if !ok {
		return nil, fmt.Errorf("conversation %q not found", id)
	}
	return conv, nil
}

func TestRenderDeliveryTextWithLookup_UsesExistingConvResult(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	msg := &messages.StructuredMessage{
		Version:        messages.Version,
		Timestamp:      now.Format(time.RFC3339),
		Sender:         "user:alice",
		Recipient:      "agent:bot",
		Msg:            "Test",
		Type:           messages.TypeInstruction,
		ConversationID: "conv-should-not-lookup",
	}
	conv := &ConversationResult{
		ConversationID: "conv-from-result",
		Kind:           "group",
		Surface:        "slack",
	}
	cg := &mockConversationGetter{
		conversations: map[string]*store.Conversation{
			"conv-should-not-lookup": {ID: "conv-should-not-lookup", Kind: "direct", Surface: "native"},
		},
	}

	result := RenderDeliveryTextWithLookup(context.Background(), cg, slog.Default(), RenderDeliveryInput{
		MessageID:  "msg-200",
		ConvResult: conv,
		Msg:        msg,
		CreatedAt:  now,
	})

	env := extractDeliveryEnvelope(t, result)
	// Should use the provided ConvResult, not the looked-up one.
	if env.Conversation.ID != "conv-from-result" {
		t.Errorf("conversation.id = %q, want %q (should use existing ConvResult)", env.Conversation.ID, "conv-from-result")
	}
	if env.Conversation.Kind != "group" {
		t.Errorf("conversation.kind = %q, want %q", env.Conversation.Kind, "group")
	}
}

func TestRenderDeliveryTextWithLookup_FallbackLookup(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	msg := &messages.StructuredMessage{
		Version:        messages.Version,
		Timestamp:      now.Format(time.RFC3339),
		Sender:         "user:alice",
		Recipient:      "agent:bot",
		Msg:            "Test",
		Type:           messages.TypeInstruction,
		ConversationID: "conv-lookup-target",
	}
	cg := &mockConversationGetter{
		conversations: map[string]*store.Conversation{
			"conv-lookup-target": {
				ID:          "conv-lookup-target",
				Kind:        "direct",
				Surface:     "discord",
				DisplayName: "looked-up-name",
			},
		},
	}

	result := RenderDeliveryTextWithLookup(context.Background(), cg, slog.Default(), RenderDeliveryInput{
		MessageID:  "msg-201",
		ConvResult: nil, // no ConvResult — should trigger lookup
		Msg:        msg,
		CreatedAt:  now,
	})

	env := extractDeliveryEnvelope(t, result)
	if env.Conversation.ID != "conv-lookup-target" {
		t.Errorf("conversation.id = %q, want %q", env.Conversation.ID, "conv-lookup-target")
	}
	if env.Conversation.Surface != "discord" {
		t.Errorf("conversation.surface = %q, want %q", env.Conversation.Surface, "discord")
	}
}

func TestRenderDeliveryTextWithLookup_LookupFails_OmitsConversation(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	msg := &messages.StructuredMessage{
		Version:        messages.Version,
		Timestamp:      now.Format(time.RFC3339),
		Sender:         "user:alice",
		Recipient:      "agent:bot",
		Msg:            "Test",
		Type:           messages.TypeInstruction,
		ConversationID: "conv-missing",
	}
	cg := &mockConversationGetter{
		lookupErr: fmt.Errorf("database error"),
	}

	result := RenderDeliveryTextWithLookup(context.Background(), cg, slog.Default(), RenderDeliveryInput{
		MessageID:  "msg-202",
		ConvResult: nil,
		Msg:        msg,
		CreatedAt:  now,
	})

	// Should still produce a valid envelope with honest absence.
	raw := extractRawJSON(t, result)
	if strings.Contains(raw, `"conversation"`) {
		t.Error("envelope contains \"conversation\" key, want omitted on lookup failure")
	}
	env := extractDeliveryEnvelope(t, result)
	if env.Conversation != nil {
		t.Errorf("Conversation = %+v, want nil (lookup failure)", env.Conversation)
	}
	// Message should still be rendered.
	if env.Msg != "Test" {
		t.Errorf("msg = %q, want %q", env.Msg, "Test")
	}
}

func TestRenderDeliveryTextWithLookup_EmptyConversationID_NoLookup(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	msg := &messages.StructuredMessage{
		Version:   messages.Version,
		Timestamp: now.Format(time.RFC3339),
		Sender:    "user:alice",
		Recipient: "agent:bot",
		Msg:       "No conversation",
		Type:      messages.TypeInstruction,
		// ConversationID empty — no lookup should be attempted.
	}
	cg := &mockConversationGetter{
		lookupErr: fmt.Errorf("should not be called"),
	}

	result := RenderDeliveryTextWithLookup(context.Background(), cg, slog.Default(), RenderDeliveryInput{
		MessageID:  "msg-203",
		ConvResult: nil,
		Msg:        msg,
		CreatedAt:  now,
	})

	raw := extractRawJSON(t, result)
	if strings.Contains(raw, `"conversation"`) {
		t.Error("envelope contains \"conversation\" key, want omitted when no ConversationID")
	}
	env := extractDeliveryEnvelope(t, result)
	if env.Conversation != nil {
		t.Errorf("Conversation = %+v, want nil", env.Conversation)
	}
	if env.Msg != "No conversation" {
		t.Errorf("msg = %q, want %q", env.Msg, "No conversation")
	}
}

func TestRenderDeliveryTextWithLookup_NilMsg(t *testing.T) {
	cg := &mockConversationGetter{}
	result := RenderDeliveryTextWithLookup(context.Background(), cg, slog.Default(), RenderDeliveryInput{
		MessageID: "msg-204",
		Msg:       nil,
	})
	if result != "" {
		t.Errorf("expected empty for nil Msg, got %q", result)
	}
}

func TestRenderDeliveryText_FirstDeliveryPreamble(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	baseMsg := &messages.StructuredMessage{
		Version:   messages.Version,
		Timestamp: now.Format(time.RFC3339),
		Sender:    "user:alice",
		Recipient: "agent:bot",
		Msg:       "Hello agent",
		Type:      messages.TypeInstruction,
	}

	t.Run("first delivery prepends preamble before intro and envelope", func(t *testing.T) {
		result := RenderDeliveryText(RenderDeliveryInput{
			MessageID:     "msg-first-1",
			Msg:           baseMsg,
			CreatedAt:     now,
			FirstDelivery: true,
		})
		wantPrefix := messages.FirstDeliveryPreamble + "\n\n" + messages.DeliveryIntro + "\n\n" + beginDelimiter + "\n"
		if !strings.HasPrefix(result, wantPrefix) {
			t.Fatalf("first delivery does not start with preamble + intro + delimiter:\ngot:\n%s\nwant prefix:\n%s", result, wantPrefix)
		}
		if !strings.Contains(messages.FirstDeliveryPreamble, "scion-messaging") {
			t.Errorf("FirstDeliveryPreamble must reference scion-messaging skill, got %q", messages.FirstDeliveryPreamble)
		}
		env := extractDeliveryEnvelope(t, result)
		if env.Msg != "Hello agent" {
			t.Errorf("env.Msg = %q, want %q", env.Msg, "Hello agent")
		}
	})

	t.Run("subsequent delivery omits preamble", func(t *testing.T) {
		result := RenderDeliveryText(RenderDeliveryInput{
			MessageID:     "msg-second-1",
			Msg:           baseMsg,
			CreatedAt:     now,
			FirstDelivery: false,
		})
		if strings.Contains(result, messages.FirstDeliveryPreamble) {
			t.Fatalf("subsequent delivery must omit FirstDeliveryPreamble, got:\n%s", result)
		}
		wantPrefix := messages.DeliveryIntro + "\n\n" + beginDelimiter + "\n"
		if !strings.HasPrefix(result, wantPrefix) {
			t.Fatalf("subsequent delivery does not start with DeliveryIntro:\ngot:\n%s\nwant prefix:\n%s", result, wantPrefix)
		}
	})

	t.Run("plain delivery bypasses preamble even when FirstDelivery is true", func(t *testing.T) {
		plainMsg := *baseMsg
		plainMsg.Plain = true
		result := RenderDeliveryText(RenderDeliveryInput{
			MessageID:     "msg-plain-1",
			Msg:           &plainMsg,
			CreatedAt:     now,
			FirstDelivery: true,
		})
		if result != "Hello agent" {
			t.Errorf("plain first delivery = %q, want %q", result, "Hello agent")
		}
	})
}

func TestRenderDeliveryText_IsReplyPromotesReplyContextWithoutReplyTo(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	msg := &messages.StructuredMessage{
		Version:   messages.Version,
		Timestamp: now.Format(time.RFC3339),
		Sender:    "user:alice@example.com",
		Recipient: "agent:reviewer",
		Msg:       "yes, looks good to me",
		Type:      messages.TypeReply,
		Channel:   "telegram",
		Metadata: map[string]string{
			"RE-to":            "agent:reviewer: Please review the PR",
			"telegram_chat_id": "-200",
		},
	}

	result := RenderDeliveryText(RenderDeliveryInput{
		MessageID: "msg-reply-no-parent",
		Msg:       msg,
		CreatedAt: now,
		IsReply:   true,
	})

	env := extractDeliveryEnvelope(t, result)
	if env.Type != "reply" {
		t.Errorf("type = %q, want %q", env.Type, "reply")
	}
	if env.ReplyContext != "agent:reviewer: Please review the PR" {
		t.Errorf("reply_context = %q, want %q", env.ReplyContext, "agent:reviewer: Please review the PR")
	}
	if env.ReplyTo != nil {
		t.Errorf("reply_to = %v, want nil (honest absence without Hub parent ID)", env.ReplyTo)
	}
	if _, ok := env.Metadata["RE-to"]; ok {
		t.Error("metadata still contains RE-to; want promoted to top-level reply_context")
	}
	raw := extractRawJSON(t, result)
	if strings.Contains(raw, `"reply_to"`) {
		t.Errorf("raw JSON unexpectedly contains reply_to:\n%s", raw)
	}
}

func TestRenderDeliveryText_IsMentionKeepsMentionTypeWithReplyContext(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	msg := messages.NewMention("user:alice@example.com", "agent:reviewer", "cc @reviewer", "agent:coder")
	msg.Metadata["RE-to"] = "@bob: check the migration"

	result := RenderDeliveryText(RenderDeliveryInput{
		MessageID: "msg-mention-reply",
		Msg:       msg,
		CreatedAt: now,
		IsMention: true,
		IsReply:   true,
	})

	env := extractDeliveryEnvelope(t, result)
	if env.Type != "mention" {
		t.Errorf("type = %q, want %q", env.Type, "mention")
	}
	if env.ReplyContext != "@bob: check the migration" {
		t.Errorf("reply_context = %q, want %q", env.ReplyContext, "@bob: check the migration")
	}
	if _, ok := env.Metadata["RE-to"]; ok {
		t.Error("metadata still contains RE-to; want promoted to top-level reply_context")
	}
}

// ---------- Helpers (render_delivery_test only) ----------

// extractDeliveryEnvelope parses a DeliveryEnvelope from the render output.
// Reuses the same begin/end delimiter logic as delivery_test.go.
func extractDeliveryEnvelope(t *testing.T, result string) DeliveryEnvelope {
	t.Helper()
	raw := extractRawJSON(t, result)
	var env DeliveryEnvelope
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		t.Fatalf("failed to unmarshal delivery envelope: %v\nJSON: %s", err, raw)
	}
	return env
}

// extractRawJSON pulls the JSON content from between the begin/end delimiters.
func extractRawJSON(t *testing.T, result string) string {
	t.Helper()
	start := strings.Index(result, beginDelimiter)
	if start < 0 {
		t.Fatalf("missing begin delimiter in result:\n%s", result)
	}
	start += len(beginDelimiter) + 1 // skip newline after delimiter
	end := strings.Index(result, endDelimiter)
	if end < 0 {
		t.Fatalf("missing end delimiter in result:\n%s", result)
	}
	return result[start : end-1] // trim trailing newline before end delimiter
}
