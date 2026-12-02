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
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

func TestReactionKind_MapLegacyTypeAndValidate(t *testing.T) {
	if err := ValidateMessageKind(MessageKind("reaction")); err != nil {
		t.Fatalf("ValidateMessageKind(\"reaction\") returned error: %v", err)
	}

	for _, oldType := range []string{messages.TypeReaction, messages.TypeReactionNotice} {
		kind, intent, ev := MapLegacyType(oldType, "", false)
		if kind != MessageKind("reaction") {
			t.Errorf("MapLegacyType(%q): got kind %q, want %q", oldType, kind, "reaction")
		}
		if intent != nil {
			t.Errorf("MapLegacyType(%q): got non-nil intent %q, want nil", oldType, *intent)
		}
		if ev != nil {
			t.Errorf("MapLegacyType(%q): got non-nil event %+v, want nil", oldType, ev)
		}
	}

	legacy := &messages.StructuredMessage{
		Version:   messages.Version,
		Timestamp: "2026-12-02T12:00:00Z",
		Sender:    "user:alice@example.com",
		SenderID:  "user-uuid-alice",
		Recipient: "conversation:conv-1",
		Type:      messages.TypeReaction,
		Msg:       "Alice reacted 👍 (+1)",
	}
	env, _, err := EnvelopeFromStructured(legacy, PersistedIdentity{MessageID: "msg-rx-1"})
	if err != nil {
		t.Fatalf("EnvelopeFromStructured(TypeReaction) error: %v", err)
	}
	if env.Kind != MessageKind("reaction") {
		t.Errorf("EnvelopeFromStructured(TypeReaction).Kind = %q, want %q", env.Kind, "reaction")
	}
	if env.Intent != nil {
		t.Errorf("EnvelopeFromStructured(TypeReaction).Intent = %v, want nil", *env.Intent)
	}
	if env.Event != nil {
		t.Errorf("EnvelopeFromStructured(TypeReaction).Event = %+v, want nil", env.Event)
	}
	if err := env.Validate(); err != nil {
		t.Errorf("EnvelopeFromStructured(TypeReaction).Validate() = %v, want nil", err)
	}

	// Mutual exclusivity: KindReaction must reject non-nil Intent or Event.
	intent := IntentInform
	badIntent := &Message{
		ID:     "msg-rx-bad-intent",
		From:   PrincipalRef("user:alice"),
		Kind:   KindReaction,
		Intent: &intent,
	}
	if err := badIntent.Validate(); err == nil {
		t.Error("expected KindReaction with non-nil Intent to fail Validate()")
	}
	badEvent := &Message{
		ID:    "msg-rx-bad-event",
		From:  PrincipalRef("user:alice"),
		Kind:  KindReaction,
		Event: &EventBody{Type: EventAgentStateChanged},
	}
	if err := badEvent.Validate(); err == nil {
		t.Error("expected KindReaction with non-nil Event to fail Validate()")
	}
}
