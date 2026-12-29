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

// Desktop holds the schema definition for a project-scoped Desktop resource
// (ptone/scion#12795). A Desktop is pinned to one flat Runtime Broker
// allocation and outlives individual viewer connections and attached agents.
type Desktop struct {
	ent.Schema
}

// Fields of the Desktop.
func (Desktop) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").
			NotEmpty().
			Immutable(),
		field.String("project_id").
			NotEmpty(),
		field.String("name").
			NotEmpty(),
		field.String("status").
			Default("provisioning"),
		field.String("broker_id").
			Optional().
			Default(""),
		field.String("target_id").
			Optional().
			Default(""),
		field.String("allocation_id").
			Optional().
			Default(""),
		field.Int64("session_generation").
			Default(1),
		field.Int64("control_generation").
			Default(1),
		field.String("active_operator_id").
			Optional().
			Default(""),
		field.String("active_operator_kind").
			Optional().
			Default(""),
		field.String("pending_operator_id").
			Optional().
			Default(""),
		field.String("pending_operator_kind").
			Optional().
			Default(""),
		field.Bool("control_paused").
			Default(true),
		field.Bool("capacity_released").
			Default(false),
		field.String("created_by_id").
			Optional().
			Default(""),
		// incarnation identifies the run of the allocation. It is assigned by
		// the Hub before dispatch and only a lifecycle that replaces the run
		// advances it.
		field.Int64("incarnation").
			Default(1),
		// operation_id is the Hub operation that created this run (the
		// desktop_create_intents row). Empty for rows from before intents.
		field.String("operation_id").
			Optional().
			Default(""),
		// revision is bumped by every guarded lifecycle write so a delayed
		// report for the same (allocation, incarnation) cannot be applied
		// over a later transition.
		field.Int64("revision").
			Default(1),
		// dispatch_state records the write-ahead dispatch fact: "none" (no
		// broker dispatch was ever attempted), "attempted" (recorded before the
		// broker is called; outcome unresolved), "confirmed" (the broker
		// returned the allocation) or "refused" (definitive refusal).
		field.String("dispatch_state").
			Default("none"),
		// quarantined marks a physical resource whose existence or origin is
		// unresolved. Its capacity charge is retained until an authoritative
		// provider confirmation.
		field.Bool("quarantined").
			Default(false),
		field.String("quarantine_reason").
			Optional().
			Default(""),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now),
		field.Time("deleted_at").
			Optional().
			Nillable(),
	}
}

// Indexes of the Desktop.
func (Desktop) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("project_id"),
		index.Fields("project_id", "deleted_at"),
		index.Fields("broker_id"),
	}
}

// Annotations of the Desktop.
func (Desktop) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "desktops"},
	}
}
