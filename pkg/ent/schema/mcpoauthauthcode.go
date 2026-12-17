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

// MCPOAuthAuthCode holds a single-use, short-lived OAuth 2.1 authorization
// code bound to a PKCE code challenge, client, redirect URI, resource, and grant.
type MCPOAuthAuthCode struct {
	ent.Schema
}

// Fields of the MCPOAuthAuthCode.
func (MCPOAuthAuthCode) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.String("code_hash").
			Sensitive().
			Unique().
			NotEmpty(),
		field.UUID("grant_id", uuid.UUID{}),
		field.UUID("user_id", uuid.UUID{}),
		field.String("client_id").
			NotEmpty(),
		field.String("redirect_uri").
			NotEmpty(),
		field.String("code_challenge").
			NotEmpty(),
		field.String("resource").
			NotEmpty(),
		field.String("scopes").
			NotEmpty(),
		field.Time("consumed_at").
			Optional().
			Nillable(),
		field.Time("expires_at"),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
	}
}

// Indexes of the MCPOAuthAuthCode.
func (MCPOAuthAuthCode) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("grant_id"),
		index.Fields("user_id"),
		index.Fields("expires_at"),
	}
}

// Annotations of the MCPOAuthAuthCode.
func (MCPOAuthAuthCode) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{
			Table: "mcp_oauth_auth_codes",
		},
	}
}
