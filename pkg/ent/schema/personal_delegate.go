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

// PersonalDelegate holds the schema definition for a user-owned personal
// containerless delegate principal (ptone/scion#12181). Each user owns at most
// one stable personal delegate (enforced by the unique index on owner_user_id).
type PersonalDelegate struct {
	ent.Schema
}

// Fields of the PersonalDelegate.
func (PersonalDelegate) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("owner_user_id", uuid.UUID{}).
			Immutable(),
		field.Enum("kind").
			Values("live_agent").
			Default("live_agent"),
		field.String("display_name").
			Optional().
			Default("Live Agent"),
		field.JSON("config", map[string]string{}).
			Optional(),
		field.Int64("reply_state_revision").
			Default(0),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now),
	}
}

// Indexes of the PersonalDelegate.
func (PersonalDelegate) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("owner_user_id").
			Unique(),
	}
}

// Annotations of the PersonalDelegate.
func (PersonalDelegate) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "personal_delegates"},
	}
}
