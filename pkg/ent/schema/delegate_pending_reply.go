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

// DelegatePendingReply records an agent reply persisted for containerless
// durable delivery to a user's personal delegate (ptone/scion#12181). Reply
// identity is persisted here before notifying any live session; pending queue
// depth is bounded per delegate and cleared on owner suspension or deletion.
type DelegatePendingReply struct {
	ent.Schema
}

// Fields of the DelegatePendingReply.
func (DelegatePendingReply) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("delegate_id", uuid.UUID{}).
			Immutable(),
		field.UUID("owner_user_id", uuid.UUID{}).
			Immutable(),
		field.UUID("conversation_id", uuid.UUID{}).
			Immutable(),
		field.UUID("message_id", uuid.UUID{}).
			Unique().
			Immutable(),
		field.UUID("sender_agent_id", uuid.UUID{}).
			Immutable(),
		field.String("sender_agent_slug").
			Optional().
			Default(""),
		field.UUID("project_id", uuid.UUID{}).
			Optional().
			Nillable(),
		field.Enum("state").
			Values("pending", "presented", "acknowledged", "revoked").
			Default("pending"),
		field.String("ack_reason").
			Optional().
			Nillable(),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("presented_at").
			Optional().
			Nillable(),
		field.Time("acknowledged_at").
			Optional().
			Nillable(),
		field.Time("recapped_at").
			Optional().
			Nillable(),
		field.String("recap_outcome").
			Optional().
			Nillable(),
		field.Time("first_completed_at").
			Optional().
			Nillable(),
		field.Time("voice_history_cleared_at").
			Optional().
			Nillable(),
		field.Int64("created_revision").
			Default(0),
		field.Int64("updated_revision").
			Default(0),
	}
}

// Indexes of the DelegatePendingReply.
func (DelegatePendingReply) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("delegate_id", "state", "created_at"),
		index.Fields("delegate_id", "voice_history_cleared_at", "created_at"),
		index.Fields("owner_user_id", "state"),
		index.Fields("conversation_id"),
	}
}

// Annotations of the DelegatePendingReply.
func (DelegatePendingReply) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "delegate_pending_replies"},
	}
}
