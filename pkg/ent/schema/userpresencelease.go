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

// UserPresenceLease holds an ephemeral coarse presence lease for one
// (user_id, client_id) browser profile or device (ptone/scion#12774).
type UserPresenceLease struct {
	ent.Schema
}

// Fields of the UserPresenceLease.
func (UserPresenceLease) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("user_id", uuid.UUID{}).
			Immutable(),
		field.String("client_id").
			MaxLen(64).
			NotEmpty().
			Immutable(),
		field.Enum("state").
			Values("active", "away"),
		field.Int64("session_generation").
			Default(0),
		field.Time("updated_at").
			Default(time.Now),
		field.Time("expires_at"),
	}
}

// Indexes of the UserPresenceLease.
func (UserPresenceLease) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("user_id", "client_id").
			Unique(),
		index.Fields("expires_at").
			StorageKey("idx_user_presence_leases_expires_at"),
		index.Fields("user_id", "updated_at"),
	}
}

// Annotations of the UserPresenceLease.
func (UserPresenceLease) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "user_presence_leases"},
	}
}
