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

// ChatTriggerProjectSource records the project-level singleton switch deciding
// whether a project's group conversations and/or its members' direct
// conversations with project agents are enabled as chat trigger sources
// (ptone/scion#12066 Phase 3 Rev 4).
type ChatTriggerProjectSource struct {
	ent.Schema
}

// Fields of the ChatTriggerProjectSource.
func (ChatTriggerProjectSource) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("project_id", uuid.UUID{}).
			Immutable(),
		field.Bool("group_enabled").
			Default(false),
		field.Bool("direct_enabled").
			Default(false),
		field.String("updated_by").
			NotEmpty(),
		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now),
	}
}

// Indexes of the ChatTriggerProjectSource.
func (ChatTriggerProjectSource) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("project_id").
			Unique(),
	}
}

// Annotations of the ChatTriggerProjectSource.
func (ChatTriggerProjectSource) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "chat_trigger_project_sources"},
	}
}
