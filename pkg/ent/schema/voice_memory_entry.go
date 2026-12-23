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
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"
)

// VoiceMemoryEntry stores a single user-confirmed personal memory entry for
// Voice Mode (ptone/scion#12551). Entries are strictly single-owner, bounded
// per owner, and cascade-deleted when their owner user or referenced project
// is deleted.
type VoiceMemoryEntry struct {
	ent.Schema
}

// Fields of the VoiceMemoryEntry.
func (VoiceMemoryEntry) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("owner_user_id", uuid.UUID{}).
			Immutable(),
		field.UUID("project_id", uuid.UUID{}).
			Optional().
			Nillable(),
		// scope_key is "" when project_id is NULL and project_id.String() when
		// project_id is set. This gives identical UNIQUE semantics on SQLite
		// and PostgreSQL without partial-index predicate drift while retaining
		// the ON DELETE CASCADE foreign key on project_id.
		field.String("scope_key").
			Default("").
			MaxLen(64),
		field.Enum("kind").
			Values("alias", "preference", "fact"),
		field.String("normalized_key").
			NotEmpty().
			MaxLen(80),
		field.String("display_text").
			NotEmpty().
			MaxLen(160),
		field.String("normalized_value").
			NotEmpty().
			MaxLen(160),
		field.Enum("ref_kind").
			Values("none", "project", "agent").
			Default("none"),
		// ref_id intentionally carries no foreign key to agents.id so agent
		// deletions never contend on memory rows; every load and use verifies
		// live authorization and fails closed on missing or revoked targets.
		field.UUID("ref_id", uuid.UUID{}).
			Optional().
			Nillable(),
		field.Enum("source_kind").
			Values("voice_confirmed", "web_manual"),
		field.Bool("pinned").
			Default(false),
		field.Time("expires_at").
			Optional().
			Nillable(),
		field.Int64("revision").
			Default(1),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now),
	}
}

// Edges of the VoiceMemoryEntry.
func (VoiceMemoryEntry) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("owner", User.Type).
			Ref("voice_memory_entries").
			Field("owner_user_id").
			Unique().
			Required().
			Immutable(),
		edge.From("project", Project.Type).
			Ref("voice_memory_entries").
			Field("project_id").
			Unique(),
	}
}

// Indexes of the VoiceMemoryEntry.
func (VoiceMemoryEntry) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("owner_user_id", "scope_key", "kind", "normalized_key").
			Unique(),
		index.Fields("owner_user_id", "pinned", "updated_at"),
		index.Fields("owner_user_id", "project_id", "updated_at"),
		index.Fields("owner_user_id", "expires_at"),
	}
}

// Annotations of the VoiceMemoryEntry.
func (VoiceMemoryEntry) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "voice_memory_entries"},
	}
}
