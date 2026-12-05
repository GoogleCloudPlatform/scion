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
)

// AppSnapshot records metadata for an immutable, content-addressed Scion
// Application snapshot stored in Hub blob storage (ptone/scion#11027, design §4.3).
// Primary key is the canonical snapshot digest ("sha256:<hex>").
type AppSnapshot struct {
	ent.Schema
}

// Fields of the AppSnapshot.
func (AppSnapshot) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").
			StorageKey("digest").
			NotEmpty().
			Immutable(),
		field.String("name").
			NotEmpty(),
		field.String("version").
			Optional().
			Default(""),
		field.String("mount_name").
			NotEmpty(),
		field.Int64("total_bytes").
			Default(0),
		field.Int("file_count").
			Default(0),
		field.Bool("has_binaries").
			Default(false),
		field.String("source_url").
			Optional().
			Default(""),
		field.String("source_commit").
			Optional().
			Default(""),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
	}
}

// Indexes of the AppSnapshot.
func (AppSnapshot) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("created_at"),
		index.Fields("name"),
	}
}

// Annotations of the AppSnapshot.
func (AppSnapshot) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "app_snapshots"},
	}
}
