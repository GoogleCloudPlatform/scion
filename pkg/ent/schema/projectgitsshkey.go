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

// ProjectGitSSHKey stores public metadata and optional pinned known_hosts
// entries for a project's dedicated Git SSH key (ptone/scion#1421, design §3.9.1).
// The private key itself lives only in the secret backend under project scope
// with key SCION_GIT_SSH_KEY and type "internal". At most one row per project
// (enforced by a unique index on project_id), deleted with the project via
// ON DELETE CASCADE.
type ProjectGitSSHKey struct {
	ent.Schema
}

// Fields of the ProjectGitSSHKey.
func (ProjectGitSSHKey) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("project_id", uuid.UUID{}).
			Immutable(),
		field.Text("public_key").
			NotEmpty(),
		field.String("fingerprint").
			NotEmpty(),
		field.String("key_type").
			NotEmpty(),
		field.Int("version").
			Default(1),
		field.Int("key_version").
			Default(1),
		field.String("created_by").
			Default(""),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("rotated_at").
			Optional().
			Nillable(),
		field.Text("known_hosts").
			Default(""),
		field.String("known_hosts_source").
			Default(""),
	}
}

// Edges of the ProjectGitSSHKey.
func (ProjectGitSSHKey) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("project", Project.Type).
			Ref("git_ssh_key").
			Field("project_id").
			Unique().
			Required().
			Immutable(),
	}
}

// Indexes of the ProjectGitSSHKey.
func (ProjectGitSSHKey) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("project_id").
			Unique(),
	}
}

// Annotations of the ProjectGitSSHKey.
func (ProjectGitSSHKey) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "project_git_ssh_keys"},
	}
}
