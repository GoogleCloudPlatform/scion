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

// MCPOAuthAuthRequest persists a short-lived pending OAuth 2.1 authorization
// request across the Web login redirect and consent submission.
type MCPOAuthAuthRequest struct {
	ent.Schema
}

// Fields of the MCPOAuthAuthRequest.
func (MCPOAuthAuthRequest) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.String("client_id").
			NotEmpty(),
		field.String("client_name").
			Default(""),
		field.String("client_kind").
			NotEmpty(),
		field.String("redirect_uri").
			NotEmpty(),
		field.String("code_challenge").
			NotEmpty(),
		field.String("resource").
			NotEmpty(),
		field.String("scopes").
			NotEmpty(),
		field.String("state").
			Default(""),
		field.Time("consumed_at").
			Optional().
			Nillable(),
		field.Time("expires_at"),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
	}
}

// Indexes of the MCPOAuthAuthRequest.
func (MCPOAuthAuthRequest) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("expires_at"),
	}
}

// Annotations of the MCPOAuthAuthRequest.
func (MCPOAuthAuthRequest) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{
			Table: "mcp_oauth_auth_requests",
		},
	}
}
