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

// VoiceSendIntent records a pre-dispatch Voice Mode send-intent reference for
// failover reconciliation against messages.delegate_request_key
// (ptone/scion#12550). Zero audio, prompts, or message bodies are stored.
type VoiceSendIntent struct {
	ent.Schema
}

// Fields of the VoiceSendIntent.
func (VoiceSendIntent) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("owner_user_id", uuid.UUID{}).
			Immutable(),
		field.UUID("continuation_id", uuid.UUID{}).
			Immutable(),
		field.String("request_id").
			Immutable().
			MaxLen(128),
		field.String("utterance_id").
			Immutable().
			Optional().
			Default("").
			MaxLen(128),
		field.Enum("stage").
			Values("committed", "dispatching", "accepted", "failed", "unconfirmed", "denied").
			Default("committed"),
		field.Int64("owner_generation").
			Default(1),
		field.Int64("revision").
			Default(1),
		field.UUID("target_agent_id", uuid.UUID{}).
			Optional().
			Nillable(),
		field.String("target_agent_slug").
			Optional().
			Default("").
			MaxLen(128),
		field.UUID("target_project_id", uuid.UUID{}).
			Optional().
			Nillable(),
		field.String("target_project_slug").
			Optional().
			Default("").
			MaxLen(128),
		field.UUID("message_id", uuid.UUID{}).
			Optional().
			Nillable(),
		field.String("outcome_reason").
			Optional().
			Default("").
			MaxLen(256),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("updated_at").
			Default(time.Now),
		field.Time("reconcile_deadline_at"),
		field.Time("settled_at").
			Optional().
			Nillable(),
	}
}

// Indexes of the VoiceSendIntent.
func (VoiceSendIntent) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("owner_user_id", "request_id").Unique(),
		index.Fields("owner_user_id", "stage", "updated_at"),
		index.Fields("continuation_id", "created_at"),
		index.Fields("owner_user_id", "created_at"),
		index.Fields("reconcile_deadline_at"),
	}
}

// Annotations of the VoiceSendIntent.
func (VoiceSendIntent) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "voice_send_intents"},
	}
}
