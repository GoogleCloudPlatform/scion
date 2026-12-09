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
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// AgentReadinessStreak tracks per-recipient consecutive not_ready delivery
// attempts across hub replicas and restarts (ptone/scion#11422; table
// agent_readiness_streaks). Keyed by agent_id with no FK, mirroring
// agent_delivery_holds and agent_recovery.
type AgentReadinessStreak struct {
	ent.Schema
}

// Fields of the AgentReadinessStreak.
func (AgentReadinessStreak) Fields() []ent.Field {
	return []ent.Field{
		// id is stored as agent_id (PRIMARY KEY).
		field.String("id").
			StorageKey("agent_id").
			NotEmpty().
			Immutable(),
		field.String("run_id").
			Optional().
			Default("").
			MaxLen(128),
		field.Int("consecutive").
			Default(0),
		field.Time("first_failure_at"),
		field.Time("last_failure_at"),
		field.String("last_reason").
			Optional().
			Default("").
			MaxLen(48),
		field.String("last_detail").
			Optional().
			Default("").
			MaxLen(512),
	}
}

// Indexes of the AgentReadinessStreak.
func (AgentReadinessStreak) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("last_failure_at"),
	}
}

// Annotations of the AgentReadinessStreak.
func (AgentReadinessStreak) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "agent_readiness_streaks"},
	}
}
