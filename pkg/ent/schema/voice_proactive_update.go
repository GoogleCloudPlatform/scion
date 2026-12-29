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

package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"
)

// VoiceProactiveUpdate stores a per-recipient reference to an authorized
// proactive agent update, keyed by source_key (message:<message_id>) for
// duplicate suppression across #12549 and held #12575. Never duplicates full
// message bodies; stores only the bounded 180-rune summary and triage metadata.
type VoiceProactiveUpdate struct {
	ent.Schema
}

// Fields of the VoiceProactiveUpdate.
func (VoiceProactiveUpdate) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("owner_user_id", uuid.UUID{}).
			Immutable(),
		field.String("source_key").
			Immutable().
			MaxLen(160),
		field.UUID("source_message_id", uuid.UUID{}).
			Immutable(),
		field.UUID("source_conversation_id", uuid.UUID{}).
			Immutable(),
		field.UUID("project_id", uuid.UUID{}).
			Immutable(),
		field.UUID("sender_agent_id", uuid.UUID{}).
			Immutable(),
		field.String("sender_agent_slug").
			Immutable().
			MaxLen(128),
		field.String("project_slug").
			Immutable().
			MaxLen(128),
		field.Enum("category").
			Values("blocker", "completion", "decision"),
		field.String("topic").
			Optional().
			Default("").
			MaxLen(128),
		field.Int64("topic_revision").
			Default(1),
		field.Enum("topic_state").
			Values("open", "resolved", "superseded").
			Default("open"),
		field.String("summary").
			MaxLen(720),
		field.UUID("decision_id", uuid.UUID{}).
			Optional().
			Nillable(),
		field.String("idempotency_key").
			Optional().
			Nillable().
			MaxLen(128),
		field.Enum("delivery_status").
			Values(
				"pending",
				"claiming",
				"spoken",
				"interrupted",
				"catch_up",
				"card_only",
				"snoozed",
				"dismissed",
				"resolved",
				"superseded",
				"expired",
			).
			Default("pending"),
		field.Time("seen_at").
			Optional().
			Nillable(),
		field.Time("snooze_until").
			Optional().
			Nillable(),
		field.Bool("snooze_next_session").
			Default(false),
		field.Time("dismissed_at").
			Optional().
			Nillable(),
		field.Time("acted_on_at").
			Optional().
			Nillable(),
		field.Int64("claimed_lease_gen").
			Default(0),
		field.Enum("attempt_state").
			Values("none", "started", "completed", "interrupted", "abandoned").
			Default("none"),
		field.Enum("recap_state").
			Values("none", "claimed", "completed", "interrupted", "abandoned").
			Default("none"),
		field.UUID("recap_claim_id", uuid.UUID{}).
			Optional().
			Nillable(),
		field.UUID("recap_attempt_id", uuid.UUID{}).
			Optional().
			Nillable(),
		field.Int64("recap_lease_gen").
			Default(0),
		field.Time("recap_claimed_at").
			Optional().
			Nillable(),
		field.Time("recap_settled_at").
			Optional().
			Nillable(),
		field.String("recap_outcome").
			Optional().
			Default("").
			MaxLen(32),
		field.Int64("cursor_seq").
			Default(0),
		field.Int64("revision").
			Default(1),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("updated_at").
			Default(time.Now),
		field.Time("expires_at").
			Default(time.Now),
	}
}

// Indexes of the VoiceProactiveUpdate.
func (VoiceProactiveUpdate) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("owner_user_id", "source_key").
			Unique(),
		index.Fields("owner_user_id", "sender_agent_id", "idempotency_key").
			StorageKey("voice_proactive_update_owner_sender_idempotency_unique").
			Unique().
			Annotations(entsql.IndexWhere("idempotency_key IS NOT NULL")),
		index.Fields("owner_user_id", "project_id", "sender_agent_id", "topic", "topic_revision").
			StorageKey("voice_proactive_update_owner_topic_rev_unique").
			Unique().
			Annotations(entsql.IndexWhere("topic <> ''")),
		index.Fields("owner_user_id", "cursor_seq").
			Unique(),
		index.Fields("owner_user_id", "delivery_status", "created_at"),
		index.Fields("owner_user_id", "recap_state", "delivery_status", "created_at").
			StorageKey("voice_proactive_update_owner_recap_state_idx"),
		index.Fields("owner_user_id", "recap_claim_id", "recap_attempt_id", "recap_lease_gen").
			StorageKey("voice_proactive_update_owner_recap_claim_idx"),
		index.Fields("owner_user_id", "decision_id"),
		index.Fields("expires_at"),
	}
}

// Annotations of the VoiceProactiveUpdate.
func (VoiceProactiveUpdate) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "voice_proactive_updates"},
	}
}
