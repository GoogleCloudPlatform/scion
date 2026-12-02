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

// JiraProjectBinding holds one verified (Scion project, Jira project) binding
// under a JiraProjectLink (ptone/scion#10054, §3.3). Deleting the parent link
// (or the Scion project) removes all bindings via ON DELETE CASCADE.
type JiraProjectBinding struct {
	ent.Schema
}

// Fields of the JiraProjectBinding.
func (JiraProjectBinding) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("project_id", uuid.UUID{}).
			Immutable(),
		field.String("cloud_id").
			NotEmpty(),
		field.String("jira_project_id").
			NotEmpty(),
		field.String("jira_project_key").
			NotEmpty(),
		field.Time("verified_at"),
		field.UUID("verified_service_account_id", uuid.UUID{}).
			Optional().
			Nillable(),
		field.String("last_error_code").
			Optional().
			Nillable(),
		field.Time("checked_at").
			Optional().
			Nillable(),
		field.String("created_by").
			Optional(),
		field.Time("created").
			Default(time.Now).
			Immutable(),
	}
}

// Edges of the JiraProjectBinding.
func (JiraProjectBinding) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("link", JiraProjectLink.Type).
			Ref("bindings").
			Field("project_id").
			Unique().
			Required().
			Immutable(),
	}
}

// Indexes of the JiraProjectBinding.
func (JiraProjectBinding) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("project_id", "jira_project_id").
			Unique(),
		index.Fields("cloud_id", "jira_project_id"),
	}
}

// Annotations of the JiraProjectBinding.
func (JiraProjectBinding) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "jira_project_bindings"},
	}
}
