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

// ArtifactBuildPackVersion holds one immutable installed HTML artifact build
// pack version in either the Hub-wide catalog (scope_key="hub",
// project_id=NULL) or a project-private catalog
// (scope_key="project/<canonical UUID>", project_id=<UUID>).
//
// UNIQUE(scope_key, pack_id, version) enforces atomic installation and version
// immutability identically on SQLite and PostgreSQL without partial-index
// predicate drift, while the nullable project_id foreign key cascades hard
// project deletion without affecting Hub-wide rows.
//
// Every metadata, collision, retirement, and list query MUST explicitly
// .Select(...) non-blob columns so archive_bytes (up to 8 MiB) is hydrated
// only on explicit download/export queries.
type ArtifactBuildPackVersion struct {
	ent.Schema
}

// Fields of the ArtifactBuildPackVersion.
func (ArtifactBuildPackVersion) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.String("scope_key").
			NotEmpty().
			MaxLen(64).
			Immutable(),
		field.UUID("project_id", uuid.UUID{}).
			Optional().
			Nillable().
			Immutable(),
		field.String("pack_id").
			NotEmpty().
			MaxLen(64).
			Immutable(),
		field.String("version").
			NotEmpty().
			MaxLen(32).
			Immutable(),
		field.String("title").
			NotEmpty().
			MaxLen(256).
			Immutable(),
		field.String("kind").
			NotEmpty().
			MaxLen(16).
			Immutable(),
		field.String("entry").
			NotEmpty().
			MaxLen(240).
			Immutable(),
		field.String("digest").
			NotEmpty().
			MaxLen(64).
			Immutable(),
		field.Text("canonical_descriptor").
			NotEmpty().
			Immutable(),
		field.Bytes("archive_bytes").
			NotEmpty().
			MaxLen(8388608).
			Immutable(),
		field.String("installed_by").
			Optional().
			Immutable(),
		field.Time("installed_at").
			Default(time.Now).
			Immutable(),
		field.Time("retired_at").
			Optional().
			Nillable(),
	}
}

// Edges of the ArtifactBuildPackVersion.
func (ArtifactBuildPackVersion) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("project", Project.Type).
			Ref("artifact_build_pack_versions").
			Field("project_id").
			Unique().
			Immutable(),
	}
}

// Indexes of the ArtifactBuildPackVersion.
func (ArtifactBuildPackVersion) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("scope_key", "pack_id", "version").
			Unique(),
		index.Fields("scope_key", "retired_at"),
		index.Fields("project_id"),
	}
}

// Annotations of the ArtifactBuildPackVersion.
func (ArtifactBuildPackVersion) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "artifact_build_pack_versions"},
	}
}
