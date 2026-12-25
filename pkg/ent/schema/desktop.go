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
