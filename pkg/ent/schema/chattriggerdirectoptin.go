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

// ChatTriggerDirectOptIn records a project-wide opt-in allowing native direct
// (user <-> agent) conversations for agents in the project to emit chat trigger
// events when hub.chat_triggers_direct is enabled (ptone/scion#12066).
type ChatTriggerDirectOptIn struct {
	ent.Schema
}

// Fields of the ChatTriggerDirectOptIn.
func (ChatTriggerDirectOptIn) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("project_id", uuid.UUID{}).
			Immutable(),
		field.String("enabled_by").
			NotEmpty().
			Immutable(),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
	}
}

// Indexes of the ChatTriggerDirectOptIn.
func (ChatTriggerDirectOptIn) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("project_id").
			Unique(),
	}
}

// Annotations of the ChatTriggerDirectOptIn.
func (ChatTriggerDirectOptIn) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "chat_trigger_direct_opt_ins"},
	}
}
