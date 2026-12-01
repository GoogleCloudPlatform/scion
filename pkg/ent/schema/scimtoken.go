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

// SCIMToken holds the schema definition for the SCIMToken entity,
// storing bearer tokens issued for SCIM 2.0 identity provisioning.
//
// Only the SHA-256 hex digest of the bearer token is stored in key_hash
// (marked Sensitive). created_by and revoked_by are plain actor strings
// with no foreign-key edge to users so deleting an administrator never
// breaks token audit history.
type SCIMToken struct {
	ent.Schema
}

// Fields of the SCIMToken.
func (SCIMToken) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.String("name").
			NotEmpty(),
		field.String("prefix").
			NotEmpty(),
		field.String("key_hash").
			Sensitive().
			Unique().
			NotEmpty(),
		field.String("created_by").
			Optional(),
		field.Time("created").
			Default(time.Now).
			Immutable(),
		field.Time("expires_at").
			Optional().
			Nillable(),
		field.Time("last_used").
			Optional().
			Nillable(),
		field.Bool("revoked").
			Default(false),
		field.Time("revoked_at").
			Optional().
			Nillable(),
		field.String("revoked_by").
			Optional(),
	}
}

// Indexes of the SCIMToken.
func (SCIMToken) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("revoked", "expires_at"),
	}
}

// Annotations of the SCIMToken.
func (SCIMToken) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "scim_tokens"},
	}
}
