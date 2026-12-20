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

// AvatarPack holds the schema definition for installed portable avatar family
// packs and template-bundled single portraits.
//
// UNIQUE(pack_id, content_version) enforces atomic installation and version
// immutability: installing a newer content_version preserves existing pinned
// versions so agents and templates referencing older versions keep rendering,
// duplicate imports with an identical content_hash succeed idempotently, and
// conflicting content for an existing (pack_id, content_version) is rejected.
type AvatarPack struct {
	ent.Schema
}

// Fields of the AvatarPack.
func (AvatarPack) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.String("pack_id").
			NotEmpty(),
		field.String("content_version").
			NotEmpty(),
		field.Int("format_version").
			Default(1),
		field.String("kind").
			Default("family"),
		field.String("display_name").
			NotEmpty(),
		field.String("author").
			Optional(),
		field.String("license").
			Optional(),
		field.String("description").
			Optional(),
		field.String("content_hash").
			NotEmpty(),
		field.Text("manifest_json").
			NotEmpty(),
		field.String("created_by").
			Optional(),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now),
	}
}

// Indexes of the AvatarPack.
func (AvatarPack) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("pack_id", "content_version").
			Unique(),
		index.Fields("pack_id"),
		index.Fields("kind"),
	}
}

// Edges of the AvatarPack.
func (AvatarPack) Edges() []ent.Edge {
	return nil
}
