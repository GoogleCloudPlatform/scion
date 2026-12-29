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

// Project holds the schema definition for the Project entity, mapping the legacy
// SQLite `projects` table (groves).
//
// JSON-bearing operational columns (shared_dirs, github_permissions,
// github_app_status, git_identity) are kept as raw JSON strings to stay
// dialect-neutral and to avoid importing the store/api model types into the
// schema package, matching the RuntimeBroker convention. The port layer
// (entadapter) marshals/unmarshals them. Computed fields on store.Project
// (AgentCount, ActiveBrokerCount, ProjectType, OwnerName) are not persisted.
type Project struct {
	ent.Schema
}

// Mixin of the Project. FixtureProvenanceMixin holds the creation-time
// test-identity provenance stamp (fixture_root_id, fixture_issuer_id).
func (Project) Mixin() []ent.Mixin {
	return []ent.Mixin{
		FixtureProvenanceMixin{},
	}
}

// Fields of the Project.
func (Project) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.String("name").
			NotEmpty(),
		field.String("slug").
			Unique().
			NotEmpty(),
		field.String("git_remote").
			Optional().
			Nillable(),
		field.String("default_runtime_broker_id").
			Optional().
			Nillable(),
		field.JSON("labels", map[string]string{}).
			Optional(),
		field.JSON("annotations", map[string]string{}).
			Optional(),
		field.String("shared_dirs").
			Optional(),
		field.Time("created").
			Default(time.Now).
			Immutable(),
		field.Time("updated").
			Default(time.Now).
			UpdateDefault(time.Now),
		// created_by is Immutable (written once at create); owner_id stays
		// mutable (ownership transfer).
		field.String("created_by").
			Optional().
			Immutable(),
		field.String("owner_id").
			Optional(),
		field.Int64("github_installation_id").
			Optional().
			Nillable(),
		field.String("github_permissions").
			Optional(),
		field.String("github_app_status").
			Optional(),
		field.String("github_extra_repos").
			Optional(),
		field.String("git_identity").
			Optional(),

		// Cross-project inbound messaging policy.
		// Controls which external agents may deliver messages to this project's agents.
		// Values: "none" (default), "members", "any".
		field.Enum("cross_project_inbound").
			Values("none", "members", "any").
			Default("none"),
		// Revision counter for optimistic concurrency on policy mutations.
		field.Int64("cross_project_inbound_revision").
			Default(1),

		// Revision counter for optimistic concurrency on project settings mutations.
		field.Int64("settings_revision").
			Default(1),

		// Per-project System One hub instance allowlist (ptone/scion#8045, D1).
		// Empty/unset by default on every hub (hosted and workstation); explicit
		// opt-in by project owner/admin or hub admin.
		field.JSON("system_one_allowed_instances", []string{}).
			Optional(),
	}
}

// Edges of the Project.
func (Project) Edges() []ent.Edge {
	return []ent.Edge{
		edge.To("agents", Agent.Type),
		edge.To("git_ssh_key", ProjectGitSSHKey.Type).
			Unique().
			Annotations(entsql.OnDelete(entsql.Cascade)),
		edge.To("app_binding", ProjectAppBinding.Type).
			Unique().
			Annotations(entsql.OnDelete(entsql.Cascade)),
		edge.To("jira_link", JiraProjectLink.Type).
			Unique().
			Annotations(entsql.OnDelete(entsql.Cascade)),
		edge.To("voice_memory_entries", VoiceMemoryEntry.Type).
			Annotations(entsql.OnDelete(entsql.Cascade)),
		edge.To("artifact_build_pack_versions", ArtifactBuildPackVersion.Type).
			Annotations(entsql.OnDelete(entsql.Cascade)),
	}
}

// Annotations of the Project.
func (Project) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "projects", Checks: fixtureStampCheck("projects")},
	}
}
