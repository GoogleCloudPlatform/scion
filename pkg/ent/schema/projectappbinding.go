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

// ProjectAppBinding binds a project to one Scion Application at a pinned
// commit and snapshot digest (ptone/scion#11027, design §4.7). At most one row
// per project (enforced by a unique index on project_id), deleted with the
// project via ON DELETE CASCADE.
type ProjectAppBinding struct {
	ent.Schema
}

// Fields of the ProjectAppBinding.
func (ProjectAppBinding) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("project_id", uuid.UUID{}).
			Immutable(),
		field.Enum("source_kind").
			Values("scm", "upload", "local").
			Default("scm"),
		field.String("source_url").
			Optional().
			Default(""),
		field.String("ref").
			Optional().
			Default(""),
		field.String("commit").
			Optional().
			Default(""),
		field.String("digest").
			NotEmpty(),
		field.String("name").
			NotEmpty(),
		field.String("version").
			Optional().
			Default(""),
		field.String("mount_name").
			NotEmpty(),
		field.Bool("path_on_path").
			Default(true),
		field.String("defaults_digest").
			Optional().
			Default(""),
		field.Enum("apply_state").
			Values("ok", "applying", "failed").
			Default("ok"),
		field.Text("history").
			Optional().
			Default("[]"),
		field.Int64("revision").
			Default(1),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now),
		field.String("updated_by").
			Optional().
			Default(""),
	}
}

// Edges of the ProjectAppBinding.
func (ProjectAppBinding) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("project", Project.Type).
			Ref("app_binding").
			Field("project_id").
			Unique().
			Required().
			Immutable(),
	}
}

// Indexes of the ProjectAppBinding.
func (ProjectAppBinding) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("project_id").
			Unique(),
		index.Fields("digest"),
	}
}

// Annotations of the ProjectAppBinding.
func (ProjectAppBinding) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "project_app_bindings"},
	}
}
