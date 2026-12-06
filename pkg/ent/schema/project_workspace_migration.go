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

// ProjectWorkspaceMigration tracks an in-place workspace mode migration for a
// project (ptone/scion#10857). A partial unique index on project_id across
// claim-holding states enforces at most one active migration claim per project.
type ProjectWorkspaceMigration struct {
	ent.Schema
}

// Fields of the ProjectWorkspaceMigration.
func (ProjectWorkspaceMigration) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("project_id", uuid.UUID{}).
			Immutable(),
		field.String("from_mode").
			NotEmpty().
			Immutable(),
		field.String("to_mode").
			NotEmpty().
			Immutable(),
		field.String("git_remote").
			NotEmpty(),
		field.String("default_branch").
			Default("main"),
		field.String("preserve_as").
			Default("orig-workspace"),
		field.String("state").
			NotEmpty(),
		field.String("step").
			Optional().
			Default(""),
		field.String("error_code").
			Optional().
			Default(""),
		field.String("error_detail").
			Optional().
			Default(""),
		field.String("lease_owner").
			Optional().
			Default(""),
		field.Time("lease_expires_at").
			Optional().
			Nillable(),
		field.String("reincarnate_scope").
			Optional().
			Default("none"),
		// JSON list of {agentId, reincarnationId, outcome}; stored as a raw
		// JSON string to stay dialect-neutral (matching Project.shared_dirs).
		field.String("reincarnations").
			Optional().
			Default(""),
		field.String("initiator_id").
			Optional().
			Default(""),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now),
		field.Time("completed_at").
			Optional().
			Nillable(),
	}
}

// Indexes of the ProjectWorkspaceMigration.
func (ProjectWorkspaceMigration) Indexes() []ent.Index {
	return []ent.Index{
		// Partial unique index: at most one claim-holding migration per project.
		// Note: "reincarnating" runs after the claim is released, so it is
		// intentionally excluded from the claim predicate.
		index.Fields("project_id").
			Unique().
			Annotations(
				entsql.IndexWhere("state IN ('claimed', 'moving', 'committing', 'rolling_back', 'needs_attention')"),
			),
		index.Fields("project_id", "created_at"),
		index.Fields("lease_expires_at").
			Annotations(
				entsql.IndexWhere("state IN ('claimed', 'moving', 'committing', 'rolling_back')"),
			),
	}
}

// Annotations of the ProjectWorkspaceMigration.
func (ProjectWorkspaceMigration) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "project_workspace_migration"},
	}
}
