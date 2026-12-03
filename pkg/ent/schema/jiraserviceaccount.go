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

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// JiraServiceAccount holds the schema definition for the hub-level pool of
// Atlassian service accounts (ptone/scion#10054, §3.3).
//
// Secret values (client_secret, mcp_api_key, mcp_read_api_key) are stored out
// of band as hub-scoped SecretTypeInternal rows under "jira.asa.<id>.*", never
// on this table.
type JiraServiceAccount struct {
	ent.Schema
}

// Fields of the JiraServiceAccount.
func (JiraServiceAccount) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.String("name").
			NotEmpty().
			Unique(),
		field.String("client_id").
			NotEmpty(),
		field.String("account_id").
			NotEmpty().
			Unique(),
		field.String("display_name").
			Default(""),
		field.JSON("granted_scopes", []string{}).
			Optional(),
		field.Bool("mcp_key_present").
			Default(false),
		field.Bool("mcp_read_key_present").
			Default(false),
		field.Time("mcp_key_set_at").
			Optional().
			Nillable(),
		field.Time("mcp_read_key_set_at").
			Optional().
			Nillable(),
		field.JSON("status", store.JiraServiceAccountStatus{}).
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

// Edges of the JiraServiceAccount.
func (JiraServiceAccount) Edges() []ent.Edge {
	return []ent.Edge{
		// ON DELETE CASCADE for downgrade safety (ptone/scion#10054, §3.3):
		// an A2-only binary deleting an ASA removes referencing links/bindings
		// cleanly instead of hitting an unhandled FK error. In A3+, in-use
		// 409 protection is enforced in DeleteJiraServiceAccount under the
		// FOR UPDATE ASA row lock.
		edge.To("project_links", JiraProjectLink.Type).
			Annotations(entsql.OnDelete(entsql.Cascade)),
	}
}

// Annotations of the JiraServiceAccount.
func (JiraServiceAccount) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "jira_service_accounts"},
	}
}
