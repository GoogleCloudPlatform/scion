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

	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
)

// MCPAuthAttempt stores sanitized lifecycle state for a human-initiated native
// MCP client OAuth login or health-check attempt (ptone/scion#10066).
//
// Security invariant: this table NEVER stores OAuth authorization URLs, OAuth
// state/code/PKCE verifier/tokens, or raw PTY output.
type MCPAuthAttempt struct {
	ent.Schema
}

// Fields of the MCPAuthAttempt.
func (MCPAuthAttempt) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("project_id", uuid.UUID{}).
			Immutable(),
		field.UUID("agent_id", uuid.UUID{}).
			Immutable(),
		field.UUID("owner_user_id", uuid.UUID{}).
			Immutable(),
		field.String("server_name").
			NotEmpty().
			MaxLen(mcpauth.MaxServerNameLen).
			Immutable(),
		field.Enum("mode").
			Values(string(mcpauth.ModeLogin), string(mcpauth.ModeCheck)).
			Default(string(mcpauth.ModeLogin)).
			Immutable(),
		field.String("broker_id").
			NotEmpty().
			MaxLen(128).
			Immutable(),
		field.String("container_id").
			NotEmpty().
			MaxLen(256).
			Immutable(),
		field.Int("agent_generation").
			Immutable(),
		field.String("config_sha256").
			NotEmpty().
			MaxLen(64).
			Immutable(),
		field.UUID("request_id", uuid.UUID{}).
			Immutable(),
		field.UUID("process_nonce", uuid.UUID{}).
			Immutable(),
		field.Enum("state").
			Values(mcpauth.AllStates()...).
			Default(string(mcpauth.StateStarting)),
		field.Int64("version").
			Default(1),
		field.Int64("broker_event_seq").
			Default(0),
		field.Int("callback_port").
			Default(0),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now),
		field.Time("expires_at").
			Immutable(),
		field.Time("terminal_at").
			Optional().
			Nillable(),
		field.Time("verified_at").
			Optional().
			Nillable(),
		field.Enum("error_code").
			Values(mcpauth.AllErrorCodes()...).
			Optional().
			Nillable(),
	}
}

// Indexes of the MCPAuthAttempt.
func (MCPAuthAttempt) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("owner_user_id", "request_id").Unique(),
		index.Fields("agent_id", "server_name", "created_at"),
		index.Fields("state", "expires_at"),
	}
}

// Annotations of the MCPAuthAttempt.
func (MCPAuthAttempt) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "mcp_auth_attempts"},
	}
}
