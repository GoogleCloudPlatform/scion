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

// ChatTriggerBinding records an opt-in binding of a group/topic conversation
// as a `chat` trigger source for its project (ptone/scion#10048, R4-1 §3.4).
type ChatTriggerBinding struct {
	ent.Schema
}

// Fields of the ChatTriggerBinding.
func (ChatTriggerBinding) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("project_id", uuid.UUID{}).
			Immutable(),
		field.UUID("conversation_id", uuid.UUID{}).
			Immutable(),
		field.String("bound_by").
			NotEmpty().
			Immutable(),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
	}
}

// Indexes of the ChatTriggerBinding.
func (ChatTriggerBinding) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("project_id", "conversation_id").
			Unique(),
		index.Fields("conversation_id"),
	}
}

// Annotations of the ChatTriggerBinding.
func (ChatTriggerBinding) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "chat_trigger_bindings"},
	}
}
