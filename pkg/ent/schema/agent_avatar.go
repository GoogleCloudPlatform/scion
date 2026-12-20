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
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"
)

// AgentAvatar holds the schema definition for the AgentAvatar entity.
// Each row stores a stable (family, version, body, palette) assignment keyed by
// immutable agent_id and project_id. An agent may hold multiple rows across
// families so switching Hub avatar families preserves prior mappings for
// switching back, and turning avatars off retains all stored assignments.
//
// agent_id and project_id are plain UUID fields (matching AgentIdentityKey and
// AgentHold) so hard-deleting an agent or project cascade-deletes avatar rows
// explicitly in composite.go without DB-level FK blocks.
//
// UNIQUE(project_id, family, body, palette, slot_rank) enforces atomic
// project-wide reservation at slot_rank=0 for the first full unique cycle,
// spreads exhaustion reuse evenly across slot_rank>=1 under concurrency, and
// permits deliberately fixed/explicit portraits to repeat without colliding.
type AgentAvatar struct {
	ent.Schema
}

// Fields of the AgentAvatar.
func (AgentAvatar) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("agent_id", uuid.UUID{}),
		field.UUID("project_id", uuid.UUID{}),
		field.String("family").
			NotEmpty(),
		field.String("version").
			NotEmpty(),
		field.String("body").
			NotEmpty(),
		field.String("palette").
			NotEmpty(),
		field.String("source").
			Default("auto"),
		field.Int("slot_rank").
			Default(0),
		// inline_manifest stores a validated canonical single-portrait manifest
		// JSON scoped strictly to this agent row when created from a template's
		// bundled portrait, avoiding any write to the Hub-global avatar_packs
		// catalog.
		field.Text("inline_manifest").
			Optional(),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now),
	}
}

// Indexes of the AgentAvatar.
func (AgentAvatar) Indexes() []ent.Index {
	return []ent.Index{
		// At most one stored assignment per (agent_id, family).
		index.Fields("agent_id", "family").
			Unique(),
		// Atomic project-wide combo reservation per cycle rank.
		index.Fields("project_id", "family", "body", "palette", "slot_rank").
			Unique(),
		// Fast batched lookups by agent_id or project_id + family.
		index.Fields("agent_id"),
		index.Fields("project_id", "family"),
	}
}

// Edges of the AgentAvatar.
func (AgentAvatar) Edges() []ent.Edge {
	return nil
}
