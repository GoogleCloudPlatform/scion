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

// VoiceContinuation stores a minimal durable Voice Mode continuation
// checkpoint scoped to an authenticated human owner and opaque token
// (ptone/scion#12550). Zero audio, prompts, or message bodies are stored.
type VoiceContinuation struct {
	ent.Schema
}

// Fields of the VoiceContinuation.
func (VoiceContinuation) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("owner_user_id", uuid.UUID{}).
			Immutable(),
		field.String("continuation_token").
			Unique().
			Immutable().
			MaxLen(96),
		field.Int64("transport_epoch").
			Default(1),
		field.String("owner_hub_instance").
			Optional().
			Nillable().
			MaxLen(128),
		field.String("active_device_id").
			Optional().
			Nillable().
			MaxLen(128),
		field.UUID("focused_conversation_id", uuid.UUID{}).
			Optional().
			Nillable(),
		field.UUID("focused_project_id", uuid.UUID{}).
			Optional().
			Nillable(),
		field.Int64("revision").
			Default(1),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("updated_at").
			Default(time.Now),
		field.Time("expires_at"),
	}
}

// Indexes of the VoiceContinuation.
func (VoiceContinuation) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("owner_user_id", "updated_at"),
		index.Fields("expires_at"),
	}
}

// Annotations of the VoiceContinuation.
func (VoiceContinuation) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "voice_continuations"},
	}
}
