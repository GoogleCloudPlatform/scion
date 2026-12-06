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

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// JiraProjectLink holds the schema definition for a Scion project's Jira Cloud
// link (ptone/scion#10054, §3.3). At most one row per Scion project: id is set
// to the Scion project's UUID (so jira_project_bindings.project_id can carry
// the project UUID directly as an FK to jira_project_links(id) with ON DELETE
// CASCADE), project_id is a unique FK to projects(id) with ON DELETE CASCADE
// (Ent does not allow binding an edge FK directly to the primary-key "id"
// field), and service_account_id is an FK to jira_service_accounts(id) with
// ON DELETE CASCADE (for downgrade safety; in-use 409 protection is enforced in
// DeleteJiraServiceAccount under the ASA row lock, §3.3).
type JiraProjectLink struct {
	ent.Schema
}

// Fields of the JiraProjectLink.
func (JiraProjectLink) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Immutable(),
		field.UUID("project_id", uuid.UUID{}).
			Unique().
			Immutable(),
		field.UUID("service_account_id", uuid.UUID{}),
		field.Enum("access_level").
			Values(store.JiraAccessLevelRead, store.JiraAccessLevelReadWrite),
		field.Bool("triggers_enabled").
			Default(false),
		// Legacy JSON column kept for additive schema compatibility (no
		// DowngradeFloor bump). Under the per-row binding proof model (§3.3),
		// jira_project_links.status no longer carries link or binding health;
		// all runtime state is derived at read time from jira_project_bindings
		// proof stamps and persisted opsettings cloud_id.
		field.JSON("status", store.JiraProjectLinkStatus{}).
			Optional(),
		field.String("created_by").
			Optional(),
		field.Time("created").
			Default(time.Now).
			Immutable(),
		field.Time("updated").
			Default(time.Now).
			UpdateDefault(time.Now),
	}
}

// Edges of the JiraProjectLink.
func (JiraProjectLink) Edges() []ent.Edge {
	return []ent.Edge{
		// Deleting the Scion project cascades to remove its Jira link and
		// bindings (ON DELETE CASCADE declared on Project.Edges).
		edge.From("project", Project.Type).
			Ref("jira_link").
			Field("project_id").
			Unique().
			Required().
			Immutable(),
		// DB-level FK is ON DELETE CASCADE (declared on JiraServiceAccount.Edges)
		// for downgrade safety; in-use 409 protection is enforced in the app by
		// DeleteJiraServiceAccount under the FOR UPDATE ASA row lock (§3.3).
		edge.From("service_account", JiraServiceAccount.Type).
			Ref("project_links").
			Field("service_account_id").
			Unique().
			Required(),
		// Deleting the link cascades to remove all of its Jira project bindings.
		edge.To("bindings", JiraProjectBinding.Type).
			Annotations(entsql.OnDelete(entsql.Cascade)),
	}
}

// Indexes of the JiraProjectLink.
func (JiraProjectLink) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("service_account_id"),
	}
}

// Annotations of the JiraProjectLink.
func (JiraProjectLink) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "jira_project_links"},
	}
}
