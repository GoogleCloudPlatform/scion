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

package messages

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestValidateType(t *testing.T) {
	tests := []struct {
		typ     string
		wantErr bool
	}{
		{TypeInstruction, false},
		{TypeInputNeeded, false},
		{TypeStateChange, false},
		{TypeAssistantReply, false},
		{TypeGroupSet, false},
		{TypeMention, false},
		{TypeSystem, false},
		{TypeChat, false},
		{TypeReply, false},
		{TypeDecisionPrompt, false},
		{TypeDecisionResponse, false},
		{"choice-prompt", true},
		{"choice-response", true},
		{"unknown", true},
		{"", true},
	}
	for _, tt := range tests {
		t.Run(tt.typ, func(t *testing.T) {
			err := ValidateType(tt.typ)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateType(%q) error = %v, wantErr %v", tt.typ, err, tt.wantErr)
			}
		})
	}
}

func TestStructuredMessage_Validate(t *testing.T) {
	validMsg := func() *StructuredMessage {
		return &StructuredMessage{
			Version:   Version,
			Timestamp: "2026-03-07T14:30:00Z",
			Sender:    "user:alice",
			Recipient: "agent:backend-dev",
			Msg:       "implement auth",
			Type:      TypeInstruction,
		}
	}

	t.Run("valid message", func(t *testing.T) {
		if err := validMsg().Validate(); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("wrong version", func(t *testing.T) {
		m := validMsg()
		m.Version = 99
		if err := m.Validate(); err == nil {
			t.Error("expected error for wrong version")
		}
	})

	t.Run("empty msg", func(t *testing.T) {
		m := validMsg()
		m.Msg = ""
		if err := m.Validate(); err == nil {
			t.Error("expected error for empty msg")
		}
	})

	t.Run("msg exceeds character limit", func(t *testing.T) {
		m := validMsg()
		m.Msg = strings.Repeat("x", MaxMessageLength+1)
		err := m.Validate()
		if err == nil {
			t.Error("expected error for msg exceeding character limit")
		} else if !strings.Contains(err.Error(), "character limit") {
			t.Errorf("error should mention character limit, got: %v", err)
		}
	})

	t.Run("msg at character limit", func(t *testing.T) {
		m := validMsg()
		m.Msg = strings.Repeat("x", MaxMessageLength)
		if err := m.Validate(); err != nil {
			t.Errorf("unexpected error for msg at character limit: %v", err)
		}
	})

	t.Run("msg too large", func(t *testing.T) {
		m := validMsg()
		m.Msg = strings.Repeat("x", MaxMsgSize+1)
		if err := m.Validate(); err == nil {
			t.Error("expected error for oversized msg")
		}
	})

	t.Run("invalid type", func(t *testing.T) {
		m := validMsg()
		m.Type = "bogus"
		if err := m.Validate(); err == nil {
			t.Error("expected error for invalid type")
		}
	})

	t.Run("empty sender", func(t *testing.T) {
		m := validMsg()
		m.Sender = ""
		if err := m.Validate(); err == nil {
			t.Error("expected error for empty sender")
		}
	})

	t.Run("empty recipient", func(t *testing.T) {
		m := validMsg()
		m.Recipient = ""
		if err := m.Validate(); err == nil {
			t.Error("expected error for empty recipient")
		}
	})

	t.Run("too many attachments", func(t *testing.T) {
		m := validMsg()
		m.Attachments = make([]string, MaxAttachments+1)
		if err := m.Validate(); err == nil {
			t.Error("expected error for too many attachments")
		}
	})

	t.Run("valid with attachments", func(t *testing.T) {
		m := validMsg()
		m.Attachments = []string{"file1.go", "file2.go"}
		if err := m.Validate(); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})
}

func TestStructuredMessage_ValidateChannel(t *testing.T) {
	validMsg := func() *StructuredMessage {
		return &StructuredMessage{
			Version:   Version,
			Timestamp: "2026-03-07T14:30:00Z",
			Sender:    "user:alice",
			Recipient: "agent:backend-dev",
			Msg:       "implement auth",
			Type:      TypeInstruction,
		}
	}

	t.Run("valid with channel", func(t *testing.T) {
		m := validMsg()
		m.Channel = "telegram"
		if err := m.Validate(); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("channel with special characters", func(t *testing.T) {
		m := validMsg()
		m.Channel = "my_channel!"
		if err := m.Validate(); err == nil {
			t.Error("expected error for channel with special characters")
		}
	})

	t.Run("channel with underscores", func(t *testing.T) {
		m := validMsg()
		m.Channel = "my_channel"
		if err := m.Validate(); err == nil {
			t.Error("expected error for channel with underscores")
		}
	})

	t.Run("channel too long", func(t *testing.T) {
		m := validMsg()
		m.Channel = strings.Repeat("a", MaxChannelLength+1)
		if err := m.Validate(); err == nil {
			t.Error("expected error for channel exceeding max length")
		}
	})

	t.Run("channel at max length", func(t *testing.T) {
		m := validMsg()
		m.Channel = strings.Repeat("a", MaxChannelLength)
		if err := m.Validate(); err != nil {
			t.Errorf("unexpected error for channel at max length: %v", err)
		}
	})

	t.Run("empty channel and thread_id backward compat", func(t *testing.T) {
		m := validMsg()
		if err := m.Validate(); err != nil {
			t.Errorf("unexpected error for empty channel and thread_id: %v", err)
		}
	})

	t.Run("valid channel with hyphens", func(t *testing.T) {
		m := validMsg()
		m.Channel = "my-chat-channel"
		if err := m.Validate(); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("channel with spaces", func(t *testing.T) {
		m := validMsg()
		m.Channel = "my channel"
		if err := m.Validate(); err == nil {
			t.Error("expected error for channel with spaces")
		}
	})
}

func TestNewGroupSet(t *testing.T) {
	recipients := "group[user:alice,agent:coder,agent:reviewer]"
	m := NewGroupSet("user:alice", "agent:coder", "hello team", recipients)
	if m.Version != Version {
		t.Errorf("version = %d, want %d", m.Version, Version)
	}
	if m.Type != TypeGroupSet {
		t.Errorf("type = %q, want %q", m.Type, TypeGroupSet)
	}
	if m.Sender != "user:alice" {
		t.Errorf("sender = %q, want %q", m.Sender, "user:alice")
	}
	if m.Recipient != "agent:coder" {
		t.Errorf("recipient = %q, want %q", m.Recipient, "agent:coder")
	}
	if m.Msg != "hello team" {
		t.Errorf("msg = %q, want %q", m.Msg, "hello team")
	}
	if m.Timestamp == "" {
		t.Error("timestamp should be set")
	}
	if m.Recipients != recipients {
		t.Errorf("recipients = %q, want %q", m.Recipients, recipients)
	}

	// Verify the message validates successfully
	if err := m.Validate(); err != nil {
		t.Errorf("unexpected validation error: %v", err)
	}
}

func TestNewInstruction(t *testing.T) {
	m := NewInstruction("user:alice", "agent:dev", "do something")
	if m.Version != Version {
		t.Errorf("version = %d, want %d", m.Version, Version)
	}
	if m.Type != TypeInstruction {
		t.Errorf("type = %q, want %q", m.Type, TypeInstruction)
	}
	if m.Sender != "user:alice" {
		t.Errorf("sender = %q, want %q", m.Sender, "user:alice")
	}
	if m.Recipient != "agent:dev" {
		t.Errorf("recipient = %q, want %q", m.Recipient, "agent:dev")
	}
	if m.Msg != "do something" {
		t.Errorf("msg = %q, want %q", m.Msg, "do something")
	}
	if m.Timestamp == "" {
		t.Error("timestamp should be set")
	}
}

func TestNewNotification(t *testing.T) {
	m := NewNotification("agent:worker", "agent:lead", "worker has completed", TypeStateChange)
	if m.Version != Version {
		t.Errorf("version = %d, want %d", m.Version, Version)
	}
	if m.Type != TypeStateChange {
		t.Errorf("type = %q, want %q", m.Type, TypeStateChange)
	}
	if m.Sender != "agent:worker" {
		t.Errorf("sender = %q, want %q", m.Sender, "agent:worker")
	}
	if m.Recipient != "agent:lead" {
		t.Errorf("recipient = %q, want %q", m.Recipient, "agent:lead")
	}
	if m.Msg != "worker has completed" {
		t.Errorf("msg = %q, want %q", m.Msg, "worker has completed")
	}
	if m.Timestamp == "" {
		t.Error("timestamp should be set")
	}

	// Test with input-needed type
	m2 := NewNotification("agent:helper", "agent:lead", "needs input", TypeInputNeeded)
	if m2.Type != TypeInputNeeded {
		t.Errorf("type = %q, want %q", m2.Type, TypeInputNeeded)
	}
}

func TestLogAttrs(t *testing.T) {
	m := &StructuredMessage{
		Version:     Version,
		Sender:      "user:alice",
		SenderID:    "user-uuid-123",
		Recipient:   "agent:dev",
		RecipientID: "agent-uuid-456",
		Msg:         "hello",
		Type:        TypeInstruction,
		Urgent:      true,
		Broadcasted: false,
		Plain:       true,
	}

	attrs := m.LogAttrs()

	// Should contain 9 key-value pairs (18 elements) when IDs are set
	if len(attrs) != 18 {
		t.Fatalf("LogAttrs() returned %d elements, want 18", len(attrs))
	}

	// Verify key-value pairs
	expected := map[string]any{
		"sender":          "user:alice",
		"sender_id":       "user-uuid-123",
		"recipient":       "agent:dev",
		"recipient_id":    "agent-uuid-456",
		"msg_type":        TypeInstruction,
		"message_content": "hello",
		"urgent":          true,
		"broadcasted":     false,
		"plain":           true,
	}
	for i := 0; i < len(attrs); i += 2 {
		key, ok := attrs[i].(string)
		if !ok {
			t.Errorf("attrs[%d] is not a string key", i)
			continue
		}
		want, exists := expected[key]
		if !exists {
			t.Errorf("unexpected key %q in LogAttrs", key)
			continue
		}
		if attrs[i+1] != want {
			t.Errorf("LogAttrs()[%q] = %v, want %v", key, attrs[i+1], want)
		}
	}
}

// TestLogAttrs_NoRawAttribute pins that the retired raw flag is no longer
// part of message log output now that raw delivery has been removed.
func TestLogAttrs_NoRawAttribute(t *testing.T) {
	m := &StructuredMessage{
		Version:   Version,
		Sender:    "user:alice",
		Recipient: "agent:dev",
		Msg:       "hello",
		Type:      TypeInstruction,
	}
	attrs := m.LogAttrs()
	for i := 0; i < len(attrs); i += 2 {
		if key, ok := attrs[i].(string); ok && key == "raw" {
			t.Fatalf("LogAttrs() must not include a raw attribute")
		}
	}
}

func TestLogAttrsWithoutIDs(t *testing.T) {
	m := &StructuredMessage{
		Version:   Version,
		Sender:    "user:alice",
		Recipient: "agent:dev",
		Msg:       "hello",
		Type:      TypeInstruction,
	}

	attrs := m.LogAttrs()

	// Without IDs, should contain 7 key-value pairs (14 elements)
	if len(attrs) != 14 {
		t.Fatalf("LogAttrs() returned %d elements, want 14", len(attrs))
	}

	// Verify sender_id and recipient_id are not present
	for i := 0; i < len(attrs); i += 2 {
		key := attrs[i].(string)
		if key == "sender_id" || key == "recipient_id" {
			t.Errorf("LogAttrs() should not include %q when empty", key)
		}
	}
}

func TestLogAttrsWithRecipients(t *testing.T) {
	m := &StructuredMessage{
		Version:    Version,
		Sender:     "user:alice",
		Recipient:  "agent:coder",
		Recipients: "set[user:alice,agent:coder,agent:reviewer]",
		Msg:        "hello",
		Type:       TypeGroupSet,
	}

	attrs := m.LogAttrs()

	found := false
	for i := 0; i < len(attrs)-1; i += 2 {
		if attrs[i] == "recipients" {
			found = true
			if attrs[i+1] != "set[user:alice,agent:coder,agent:reviewer]" {
				t.Errorf("recipients = %v, want %q", attrs[i+1], "set[user:alice,agent:coder,agent:reviewer]")
			}
		}
	}
	if !found {
		t.Error("LogAttrs() should include recipients when set")
	}
}

// TestLogAttrsWithConversationID is a regression test for ptone/scion#1635:
// the dedicated message audit log omitted conversation_id even though the
// field is resolved and stamped onto the message before dispatch.
func TestLogAttrsWithConversationID(t *testing.T) {
	m := &StructuredMessage{
		Version:        Version,
		Sender:         "user:alice",
		Recipient:      "agent:dev",
		Msg:            "hello",
		Type:           TypeInstruction,
		ConversationID: "conv-uuid-789",
	}

	attrs := m.LogAttrs()

	found := false
	for i := 0; i < len(attrs)-1; i += 2 {
		if attrs[i] == "conversation_id" {
			found = true
			if attrs[i+1] != "conv-uuid-789" {
				t.Errorf("conversation_id = %v, want %q", attrs[i+1], "conv-uuid-789")
			}
		}
	}
	if !found {
		t.Error("LogAttrs() should include conversation_id when set")
	}
}

// TestLogAttrsWithoutConversationID ensures the field stays absent (rather
// than emitted empty) when no conversation has been resolved, matching the
// omitempty convention used by the other optional attrs.
func TestLogAttrsWithoutConversationID(t *testing.T) {
	m := &StructuredMessage{
		Version:   Version,
		Sender:    "user:alice",
		Recipient: "agent:dev",
		Msg:       "hello",
		Type:      TypeInstruction,
	}

	attrs := m.LogAttrs()

	for i := 0; i < len(attrs); i += 2 {
		if attrs[i] == "conversation_id" {
			t.Error("LogAttrs() should not include conversation_id when empty")
		}
	}
}

func TestStructuredMessage_ValidateMention(t *testing.T) {
	m := &StructuredMessage{
		Version:   Version,
		Timestamp: "2026-07-19T10:00:00Z",
		Sender:    "agent:relay",
		Recipient: "agent:worker",
		Msg:       "you were mentioned in a message",
		Type:      TypeMention,
		Metadata: map[string]string{
			"mention_source":   "agent:agent-a",
			"mention_position": "body",
		},
	}
	if err := m.Validate(); err != nil {
		t.Errorf("unexpected error for valid mention message: %v", err)
	}
}

func TestNewMention(t *testing.T) {
	m := NewMention("agent:relay", "agent:worker", "you were mentioned", "group[sender,agent:a,agent:b]")
	if m.Version != Version {
		t.Errorf("version = %d, want %d", m.Version, Version)
	}
	if m.Type != TypeMention {
		t.Errorf("type = %q, want %q", m.Type, TypeMention)
	}
	if m.Sender != "agent:relay" {
		t.Errorf("sender = %q, want %q", m.Sender, "agent:relay")
	}
	if m.Recipient != "agent:worker" {
		t.Errorf("recipient = %q, want %q", m.Recipient, "agent:worker")
	}
	if m.Msg != "you were mentioned" {
		t.Errorf("msg = %q, want %q", m.Msg, "you were mentioned")
	}
	if m.Timestamp == "" {
		t.Error("timestamp should be set")
	}
	if m.Metadata == nil {
		t.Fatal("metadata should not be nil")
	}
	if got := m.Metadata["mention_source"]; got != "group[sender,agent:a,agent:b]" {
		t.Errorf("metadata[mention_source] = %q, want %q", got, "group[sender,agent:a,agent:b]")
	}
	if got := m.Metadata["mention_position"]; got != "body" {
		t.Errorf("metadata[mention_position] = %q, want %q", got, "body")
	}
}

func TestNewSystemMessage(t *testing.T) {
	m := NewSystemMessage("system", "agent:dev", "Port 8080 has been auto-exposed", SystemCategoryPortForward)
	if m.Version != Version {
		t.Errorf("version = %d, want %d", m.Version, Version)
	}
	if m.Type != TypeSystem {
		t.Errorf("type = %q, want %q", m.Type, TypeSystem)
	}
	if m.Sender != "system" {
		t.Errorf("sender = %q, want %q", m.Sender, "system")
	}
	if m.Recipient != "agent:dev" {
		t.Errorf("recipient = %q, want %q", m.Recipient, "agent:dev")
	}
	if m.Msg != "Port 8080 has been auto-exposed" {
		t.Errorf("msg = %q, want %q", m.Msg, "Port 8080 has been auto-exposed")
	}
	if m.Timestamp == "" {
		t.Error("timestamp should be set")
	}
	if m.Metadata == nil {
		t.Fatal("metadata should not be nil")
	}
	if got := m.Metadata["system_category"]; got != SystemCategoryPortForward {
		t.Errorf("metadata[system_category] = %q, want %q", got, SystemCategoryPortForward)
	}
}

func TestNewSystemMessage_Categories(t *testing.T) {
	tests := []struct {
		category string
		want     string
	}{
		{SystemCategoryScheduler, "scheduler"},
		{SystemCategoryPortForward, "port-forward"},
		{SystemCategoryDeliveryFailed, "delivery-failed"},
		{SystemCategoryDeliveryDeferred, "delivery-deferred"},
		{SystemCategoryDeliveryUnconfirmed, "delivery-unconfirmed"},
		{SystemCategoryArtifactReview, "artifact-review"},
		{SystemCategoryArtifactOwnershipTransferred, "artifact-ownership-transferred"},
		{SystemCategoryTrigger, "trigger"},
	}
	for _, tt := range tests {
		t.Run(tt.category, func(t *testing.T) {
			m := NewSystemMessage("system", "agent:test", "test msg", tt.category)
			if got := m.Metadata["system_category"]; got != tt.want {
				t.Errorf("system_category = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestStructuredMessage_ValidateSystem(t *testing.T) {
	m := &StructuredMessage{
		Version:   Version,
		Timestamp: "2026-08-03T10:00:00Z",
		Sender:    "system",
		Recipient: "agent:worker",
		Msg:       "Scheduled event fired",
		Type:      TypeSystem,
		Metadata: map[string]string{
			"system_category": SystemCategoryScheduler,
		},
	}
	if err := m.Validate(); err != nil {
		t.Errorf("unexpected error for valid system message: %v", err)
	}
}

func TestLogAttrs_SkipsAttachmentsMetadata(t *testing.T) {
	m := &StructuredMessage{
		Version:   Version,
		Timestamp: "2026-09-19T00:00:00Z",
		Sender:    "agent:dev",
		Recipient: "user:alice",
		Msg:       "here is a file",
		Type:      TypeAssistantReply,
		Metadata: map[string]string{
			"attachments":     `[{"id":"a1","name":"shot.png"}]`,
			"channel":         "web",
			"system_category": "test",
		},
	}

	attrs := m.LogAttrs()

	// Collect all keys from the attrs slice (key-value pairs).
	keys := map[string]bool{}
	for i := 0; i < len(attrs)-1; i += 2 {
		if k, ok := attrs[i].(string); ok {
			keys[k] = true
		}
	}

	// The "attachments" internal transport key must NOT appear in log output.
	if keys["meta_attachments"] {
		t.Error("LogAttrs should skip the internal attachments metadata key")
	}

	// Other metadata keys should be present.
	if !keys["meta_channel"] {
		t.Error("LogAttrs should include non-internal metadata keys like channel")
	}
	if !keys["meta_system_category"] {
		t.Error("LogAttrs should include non-internal metadata keys like system_category")
	}
}

func TestLogAttrs_NilMetadata(t *testing.T) {
	m := &StructuredMessage{
		Version:   Version,
		Timestamp: "2026-09-19T00:00:00Z",
		Sender:    "agent:dev",
		Recipient: "user:alice",
		Msg:       "no metadata",
		Type:      TypeInstruction,
	}

	// Should not panic with nil Metadata.
	attrs := m.LogAttrs()
	if len(attrs) == 0 {
		t.Error("expected non-empty LogAttrs")
	}
}

func TestSenderPrefix(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"user:alice", "user"},
		{"agent:code-reviewer", "agent"},
		{"system:notifications", "system"},
		{"all", "all"},
		{"", ""},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			if got := SenderPrefix(tt.input); got != tt.want {
				t.Errorf("SenderPrefix(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestMentionedUserIDs_JSONIgnored(t *testing.T) {
	orig := &StructuredMessage{
		Version:          Version,
		Timestamp:        "2026-09-19T00:00:00Z",
		Sender:           "agent:dev",
		Recipient:        "thread:t1",
		Msg:              "hello",
		Type:             TypeInstruction,
		MentionedUserIDs: []string{"user-1"},
	}
	raw, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(raw), "user-1") {
		t.Fatalf("MentionedUserIDs leaked into JSON: %s", raw)
	}
	var decoded StructuredMessage
	if err := json.Unmarshal([]byte(`{"version":1,"sender":"agent:dev","recipient":"thread:t1","msg":"hello","type":"instruction","MentionedUserIDs":["u1"],"mentionedUserIds":["u2"],"mentioned_user_ids":["u3"]}`), &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if len(decoded.MentionedUserIDs) != 0 {
		t.Fatalf("decoded MentionedUserIDs = %v; want empty", decoded.MentionedUserIDs)
	}
}

func TestLogAttrs_TruncatesLargeMessageContent(t *testing.T) {
	const maxBound = 1024
	const suffix = "...[truncated]"

	attrsMap := func(attrs []any) map[string]any {
		kv := make(map[string]any, len(attrs)/2)
		for i := 0; i+1 < len(attrs); i += 2 {
			if k, ok := attrs[i].(string); ok {
				kv[k] = attrs[i+1]
			}
		}
		return kv
	}

	t.Run("at bound is kept verbatim", func(t *testing.T) {
		body := strings.Repeat("a", maxBound)
		m := &StructuredMessage{
			Version:   Version,
			Sender:    "user:alice",
			Recipient: "agent:dev",
			Msg:       body,
			Type:      TypeInstruction,
		}
		kv := attrsMap(m.LogAttrs())
		if got, _ := kv["message_content"].(string); got != body {
			t.Fatalf("message_content len = %d, want exact %d", len(got), len(body))
		}
		if _, hasTrunc := kv["message_content_truncated"]; hasTrunc {
			t.Errorf("message_content_truncated should be omitted when within bound")
		}
		if _, hasLen := kv["message_content_len"]; hasLen {
			t.Errorf("message_content_len should be omitted when within bound")
		}
	})

	t.Run("large 1 MiB body is bounded and drops tail", func(t *testing.T) {
		const sentinel = "TAIL_SENTINEL_MUST_NOT_APPEAR"
		body := strings.Repeat("a", 1024*1024-len(sentinel)) + sentinel
		m := &StructuredMessage{
			Version:     Version,
			Sender:      "user:alice",
			Recipient:   "all",
			Msg:         body,
			Type:        TypeInstruction,
			Broadcasted: true,
		}
		kv := attrsMap(m.LogAttrs())
		got, ok := kv["message_content"].(string)
		if !ok {
			t.Fatalf("message_content missing or non-string: %T", kv["message_content"])
		}
		if len(got) > maxBound+len(suffix) {
			t.Fatalf("message_content len = %d exceeds bound %d", len(got), maxBound+len(suffix))
		}
		if strings.Contains(got, sentinel) {
			t.Errorf("message_content must not contain tail sentinel")
		}
		if !strings.HasSuffix(got, suffix) {
			t.Errorf("message_content = %q, want suffix %q", got[max(0, len(got)-32):], suffix)
		}
		if kv["message_content_truncated"] != true {
			t.Errorf("message_content_truncated = %v, want true", kv["message_content_truncated"])
		}
		if kv["message_content_len"] != len(body) {
			t.Errorf("message_content_len = %v, want %d", kv["message_content_len"], len(body))
		}
	})

	t.Run("multi-byte UTF-8 rune boundary preserved", func(t *testing.T) {
		// 3-byte UTF-8 runes crossing the 1024-byte boundary (1024 % 3 == 1).
		body := strings.Repeat("世", maxBound)
		m := &StructuredMessage{
			Version:   Version,
			Sender:    "user:alice",
			Recipient: "agent:dev",
			Msg:       body,
			Type:      TypeInstruction,
		}
		kv := attrsMap(m.LogAttrs())
		got, _ := kv["message_content"].(string)
		if !utf8.ValidString(got) {
			t.Fatalf("truncated message_content is not valid UTF-8")
		}
		if len(got) > maxBound+len(suffix) {
			t.Fatalf("message_content len = %d exceeds bound %d", len(got), maxBound+len(suffix))
		}
		if kv["message_content_truncated"] != true {
			t.Errorf("message_content_truncated = %v, want true", kv["message_content_truncated"])
		}
		if kv["message_content_len"] != len(body) {
			t.Errorf("message_content_len = %v, want %d", kv["message_content_len"], len(body))
		}
	})
}

func TestTruncateLogContent(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		maxBytes int
		want     string
	}{
		{
			name:     "shorter than maxBytes returned unchanged",
			input:    "hello",
			maxBytes: 10,
			want:     "hello",
		},
		{
			name:     "equal to maxBytes returned unchanged",
			input:    "hello",
			maxBytes: 5,
			want:     "hello",
		},
		{
			name:     "empty string with zero maxBytes returned unchanged",
			input:    "",
			maxBytes: 0,
			want:     "",
		},
		{
			name:     "non-empty string with zero maxBytes returns suffix",
			input:    "hello",
			maxBytes: 0,
			want:     logContentTruncatedSuffix,
		},
		{
			name:     "negative maxBytes returns suffix",
			input:    "hello",
			maxBytes: -5,
			want:     logContentTruncatedSuffix,
		},
		{
			name:     "ascii truncated at maxBytes",
			input:    "hello world",
			maxBytes: 5,
			want:     "hello" + logContentTruncatedSuffix,
		},
		{
			name:     "utf8 cut backs up to rune boundary",
			input:    "世世世", // 9 bytes (3 bytes per rune)
			maxBytes: 4,     // mid-rune; should back up to 3
			want:     "世" + logContentTruncatedSuffix,
		},
		{
			name:     "utf8 cut smaller than first rune",
			input:    "世a", // first rune is 3 bytes
			maxBytes: 2,
			want:     logContentTruncatedSuffix,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := truncateLogContent(tc.input, tc.maxBytes)
			if got != tc.want {
				t.Errorf("truncateLogContent(%q, %d) = %q, want %q", tc.input, tc.maxBytes, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Errorf("truncateLogContent(%q, %d) produced invalid UTF-8: %q", tc.input, tc.maxBytes, got)
			}
		})
	}
}

func TestLogAttrs_BoundsAttributesAndMetadata(t *testing.T) {
	const (
		sentinel  = "TAIL_SENTINEL_NEVER_LOGGED"
		suffix    = "...[truncated]"
		keySuffix = "_trunc"
	)

	attrsToPairs := func(attrs []any) ([]string, map[string]any) {
		keys := make([]string, 0, len(attrs)/2)
		kv := make(map[string]any, len(attrs)/2)
		for i := 0; i+1 < len(attrs); i += 2 {
			if k, ok := attrs[i].(string); ok {
				keys = append(keys, k)
				kv[k] = attrs[i+1]
			}
		}
		return keys, kv
	}

	t.Run("short values and metadata kept verbatim", func(t *testing.T) {
		m := &StructuredMessage{
			Version:        Version,
			Sender:         "user:alice",
			SenderID:       "user-1",
			Recipient:      "agent:dev",
			RecipientID:    "agent-1",
			Recipients:     "group[agent:dev,agent:qa]",
			Channel:        "web",
			ConversationID: "conv-1",
			Msg:            "short body",
			Type:           TypeInstruction,
			Metadata: map[string]string{
				"source": "cli",
				"tag":    "v1",
			},
		}
		_, kv := attrsToPairs(m.LogAttrs())
		if kv["sender"] != "user:alice" || kv["sender_id"] != "user-1" ||
			kv["recipient"] != "agent:dev" || kv["recipient_id"] != "agent-1" ||
			kv["recipients"] != "group[agent:dev,agent:qa]" ||
			kv["channel"] != "web" || kv["conversation_id"] != "conv-1" ||
			kv["msg_type"] != TypeInstruction ||
			kv["meta_source"] != "cli" || kv["meta_tag"] != "v1" {
			t.Fatalf("short attributes should be verbatim, got %v", kv)
		}
		if _, hasTrunc := kv["meta_truncated"]; hasTrunc {
			t.Errorf("meta_truncated should be omitted when within total bound")
		}
		if _, hasOmitted := kv["meta_omitted_count"]; hasOmitted {
			t.Errorf("meta_omitted_count should be omitted when within total bound")
		}
	})

	t.Run("exact per-attribute and total bounds kept verbatim", func(t *testing.T) {
		exactVal := strings.Repeat("a", MaxLogAttrValueBytes)
		exactKey := strings.Repeat("k", MaxLogAttrKeyBytes)
		m := &StructuredMessage{
			Version:   Version,
			Sender:    exactVal,
			Recipient: exactVal,
			Type:      TypeInstruction,
			Msg:       "ok",
			Metadata: map[string]string{
				exactKey: exactVal,
			},
		}
		_, kv := attrsToPairs(m.LogAttrs())
		if kv["sender"] != exactVal {
			t.Errorf("sender at exact bound should be verbatim, got len %d", len(kv["sender"].(string)))
		}
		if kv["meta_"+exactKey] != exactVal {
			t.Errorf("meta key/value at exact bound should be verbatim")
		}
		if _, hasTrunc := kv["meta_truncated"]; hasTrunc {
			t.Errorf("meta_truncated should be omitted when within total bound")
		}
	})

	cases := []struct {
		name                 string
		msg                  *StructuredMessage
		wantTruncatedKey     string
		wantTruncatedMetaKey bool
		wantMetaTruncated    bool
		wantMinOmitted       int
		checkTotalMetaCap    bool
	}{
		{
			name: "oversized non-content string fields are bounded",
			msg: &StructuredMessage{
				Version:        Version,
				Sender:         strings.Repeat("s", 1024) + sentinel,
				SenderID:       strings.Repeat("i", 1024) + sentinel,
				Recipient:      strings.Repeat("r", 1024) + sentinel,
				RecipientID:    strings.Repeat("d", 1024) + sentinel,
				Recipients:     strings.Repeat("g", 1024) + sentinel,
				Channel:        strings.Repeat("c", 1024) + sentinel,
				ConversationID: strings.Repeat("v", 1024) + sentinel,
				Type:           strings.Repeat("t", 1024) + sentinel,
				Msg:            "ok",
			},
		},
		{
			name: "oversized metadata value is bounded and drops tail",
			msg: &StructuredMessage{
				Version:   Version,
				Sender:    "user:alice",
				Recipient: "agent:dev",
				Type:      TypeInstruction,
				Msg:       "ok",
				Metadata: map[string]string{
					"payload": strings.Repeat("x", 4096) + sentinel,
				},
			},
			wantTruncatedKey: "meta_payload",
		},
		{
			name: "oversized metadata key is bounded and drops tail",
			msg: &StructuredMessage{
				Version:   Version,
				Sender:    "user:alice",
				Recipient: "agent:dev",
				Type:      TypeInstruction,
				Msg:       "ok",
				Metadata: map[string]string{
					strings.Repeat("k", 512) + sentinel: "val",
				},
			},
			wantTruncatedMetaKey: true,
		},
		{
			name: "multi-byte UTF-8 metadata key and value stay valid UTF-8",
			msg: &StructuredMessage{
				Version:   Version,
				Sender:    strings.Repeat("世", 200),
				Recipient: "agent:dev",
				Type:      TypeInstruction,
				Msg:       "ok",
				Metadata: map[string]string{
					strings.Repeat("鍵", 100): strings.Repeat("値", 200),
				},
			},
		},
		{
			name: "many metadata entries hit total cap and emit truncation marker",
			msg: func() *StructuredMessage {
				meta := make(map[string]string, 40)
				for i := 0; i < 40; i++ {
					meta[fmt.Sprintf("key_%02d", i)] = strings.Repeat("v", 200)
				}
				return &StructuredMessage{
					Version:   Version,
					Sender:    "user:alice",
					Recipient: "agent:dev",
					Type:      TypeInstruction,
					Msg:       "ok",
					Metadata:  meta,
				}
			}(),
			wantMetaTruncated: true,
			wantMinOmitted:    1,
			checkTotalMetaCap: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			keys, kv := attrsToPairs(tc.msg.LogAttrs())
			metaBytes := 0
			for _, k := range keys {
				if !utf8.ValidString(k) {
					t.Errorf("key %q is not valid UTF-8", k)
				}
				if strings.Contains(k, sentinel) {
					t.Errorf("key %q leaked sentinel", k)
				}
				v := kv[k]
				s, isStr := v.(string)
				if isStr {
					if !utf8.ValidString(s) {
						t.Errorf("value for %q is not valid UTF-8", k)
					}
					if strings.Contains(s, sentinel) {
						t.Errorf("value for %q leaked sentinel", k)
					}
					if k != "message_content" && len(s) > MaxLogAttrValueBytes+len(suffix) {
						t.Errorf("value for %q has len %d, exceeds bound %d", k, len(s), MaxLogAttrValueBytes+len(suffix))
					}
				}
				if strings.HasPrefix(k, "meta_") && k != "meta_truncated" && k != "meta_omitted_count" {
					if len(k) > len("meta_")+MaxLogAttrKeyBytes+len(keySuffix) {
						t.Errorf("meta key %q has len %d, exceeds bound %d", k, len(k), len("meta_")+MaxLogAttrKeyBytes+len(keySuffix))
					}
					if strings.ContainsAny(k, ".[]") {
						t.Errorf("meta key %q contains characters unsafe for structured log backends", k)
					}
					if tc.wantTruncatedMetaKey && !strings.HasSuffix(k, keySuffix) {
						t.Errorf("truncated meta key %q does not end with %q", k, keySuffix)
					}
					if isStr {
						metaBytes += len(k) + len(s)
					}
				}
			}
			if tc.wantTruncatedKey != "" {
				got, ok := kv[tc.wantTruncatedKey].(string)
				if !ok {
					t.Fatalf("expected key %q in LogAttrs", tc.wantTruncatedKey)
				}
				if !strings.HasSuffix(got, suffix) {
					t.Errorf("%q = %q, want suffix %q", tc.wantTruncatedKey, got, suffix)
				}
			}
			if tc.wantMetaTruncated {
				if kv["meta_truncated"] != true {
					t.Errorf("meta_truncated = %v, want true", kv["meta_truncated"])
				}
				omitted, ok := kv["meta_omitted_count"].(int)
				if !ok || omitted < tc.wantMinOmitted {
					t.Errorf("meta_omitted_count = %v, want >= %d", kv["meta_omitted_count"], tc.wantMinOmitted)
				}
			}
			if tc.checkTotalMetaCap && metaBytes > MaxLogMetaTotalBytes {
				t.Errorf("total meta bytes = %d, exceeds MaxLogMetaTotalBytes (%d)", metaBytes, MaxLogMetaTotalBytes)
			}
		})
	}
}
