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
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"github.com/google/uuid"
)

// VoiceMemoryState stores per-owner monotonic memory_version and pause state
// for Voice Mode personal memory (ptone/scion#12551). One row per user, created
// lazily on first memory mutation or pause toggle, and cascade-deleted with
// the user. Locking this row serializes concurrent mutations for the owner.
type VoiceMemoryState struct {
	ent.Schema
}

// Fields of the VoiceMemoryState.
func (VoiceMemoryState) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("owner_user_id", uuid.UUID{}).
			Unique().
			Immutable(),
		field.Int64("memory_version").
			Default(1),
		field.Bool("paused").
			Default(false),
		field.Time("paused_at").
			Optional().
			Nillable(),
		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now),
	}
}

// Edges of the VoiceMemoryState.
func (VoiceMemoryState) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("owner", User.Type).
			Ref("voice_memory_state").
			Field("owner_user_id").
			Unique().
			Required().
			Immutable(),
	}
}

// Annotations of the VoiceMemoryState.
func (VoiceMemoryState) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "voice_memory_states"},
	}
}
