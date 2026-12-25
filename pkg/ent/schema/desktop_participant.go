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
)

// DesktopParticipant holds the schema definition for a participant's role and
// grant source on a Desktop (ptone/scion#12795).
type DesktopParticipant struct {
	ent.Schema
}

// Fields of the DesktopParticipant.
func (DesktopParticipant) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").
			NotEmpty().
			Immutable(),
		field.String("desktop_id").
			NotEmpty(),
		field.String("principal_id").
			NotEmpty(),
		field.String("principal_kind").
			NotEmpty(),
		field.String("role").
			NotEmpty(),
		field.String("grant_source").
			Optional().
			Default("direct"),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now),
	}
}

// Indexes of the DesktopParticipant.
func (DesktopParticipant) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("desktop_id", "principal_id").
			Unique(),
		index.Fields("desktop_id"),
	}
}

// Annotations of the DesktopParticipant.
func (DesktopParticipant) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "desktop_participants"},
	}
}
