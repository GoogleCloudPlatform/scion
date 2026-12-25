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
	"github.com/google/uuid"
)

// UserPresenceState holds the materialized coarse presence state for a single
// human user (one row per tracked user), plus reserved hysteresis columns for
// presence-edge triggers (ptone/scion#12774).
type UserPresenceState struct {
	ent.Schema
}

// Fields of the UserPresenceState.
func (UserPresenceState) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			StorageKey("user_id").
			Immutable(),
		field.Enum("state").
			Values("active", "away", "offline").
			Default("offline"),
		field.Time("state_changed_at").
			Default(time.Now),
		field.Bool("debounced_online").
			Default(false),
		field.Time("pending_offline_at").
			Optional().
			Nillable(),
		field.Int64("edge_seq").
			Default(0),
		field.Time("updated_at").
			Default(time.Now),
	}
}

// Annotations of the UserPresenceState.
func (UserPresenceState) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "user_presence_states"},
	}
}
