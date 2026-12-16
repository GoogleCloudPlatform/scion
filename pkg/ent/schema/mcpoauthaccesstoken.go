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

// MCPOAuthAccessToken holds an opaque, audience-bound OAuth 2.1 access token
// (scion_oat_*) hashed with SHA-256.
type MCPOAuthAccessToken struct {
	ent.Schema
}

// Fields of the MCPOAuthAccessToken.
func (MCPOAuthAccessToken) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("grant_id", uuid.UUID{}),
		field.UUID("user_id", uuid.UUID{}),
		field.String("client_id").
			NotEmpty(),
		field.String("key_hash").
			Sensitive().
			Unique().
			NotEmpty(),
		field.String("prefix").
			NotEmpty(),
		field.String("resource").
			NotEmpty(),
		field.String("boundary_kind").
			NotEmpty().
			Default("project"),
		field.UUID("project_id", uuid.UUID{}).
			Optional().
			Nillable(),
		field.String("scopes").
			NotEmpty(),
		field.Int32("ceiling_version").
			Default(0),
		field.String("ceiling_permission_ids").
			Optional().
			Nillable(),
		field.Bool("revoked").
			Default(false),
		field.Time("expires_at"),
		field.Time("last_used_at").
			Optional().
			Nillable(),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
	}
}

// Indexes of the MCPOAuthAccessToken.
func (MCPOAuthAccessToken) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("grant_id"),
		index.Fields("user_id"),
		index.Fields("project_id"),
		index.Fields("expires_at"),
	}
}

// Annotations of the MCPOAuthAccessToken.
func (MCPOAuthAccessToken) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{
			Table: "mcp_oauth_access_tokens",
			Checks: map[string]string{
				"mcp_oauth_access_tokens_boundary_kind_check": "((boundary_kind = 'project' AND project_id IS NOT NULL) OR (boundary_kind = 'hub' AND project_id IS NULL))",
			},
		},
	}
}
