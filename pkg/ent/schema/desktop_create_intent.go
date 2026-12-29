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

// DesktopCreateIntent is the durable pre-dispatch record of one deliberate
// managed Desktop create (ptone/scion#13139). It is written before any
// capacity charge or broker dispatch and is never deleted: after a desktop is
// deleted it remains as terminal deduplication evidence so a delayed retry
// cannot resurrect the allocation.
type DesktopCreateIntent struct {
	ent.Schema
}

// Fields of the DesktopCreateIntent.
func (DesktopCreateIntent) Fields() []ent.Field {
	return []ent.Field{
		// id is the Hub operation ID.
		field.String("id").
			NotEmpty().
			Immutable(),
		field.String("project_id").
			NotEmpty().
			Immutable(),
		field.String("caller_kind").
			NotEmpty().
			Immutable(),
		field.String("caller_id").
			NotEmpty().
			Immutable(),
		field.String("request_id").
			NotEmpty().
			Immutable(),
		field.String("params_hash").
			NotEmpty().
			Immutable(),
		field.String("params_json").
			Immutable(),
		field.String("desktop_id").
			NotEmpty().
			Immutable(),
		field.String("allocation_id").
			NotEmpty().
			Immutable(),
		field.Int64("incarnation").
			Default(1).
			Immutable(),
		field.String("broker_id").
			NotEmpty().
			Immutable(),
		field.String("target_id").
			Optional().
			Default("").
			Immutable(),
		// desired_state is "running" until a cancellation or deletion commits
		// "deleted"; deletion is never reversed.
		field.String("desired_state").
			Default("running"),
		// capacity_intent is the normalized capacity request (JSON) that the
		// Hub charges, keyed by allocation_id.
		field.String("capacity_intent").
			Optional().
			Default("").
			Immutable(),
		// failure_code/failure_status record a definitive refusal so a replay
		// of the same request returns the same answer without side effects.
		field.String("failure_code").
			Optional().
			Default(""),
		field.Int("failure_status").
			Optional().
			Default(0),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now),
	}
}

// Indexes of the DesktopCreateIntent.
func (DesktopCreateIntent) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("project_id", "caller_kind", "caller_id", "request_id").Unique(),
		index.Fields("desktop_id").Unique(),
		index.Fields("allocation_id").Unique(),
	}
}

// Annotations of the DesktopCreateIntent.
func (DesktopCreateIntent) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "desktop_create_intents"},
	}
}
