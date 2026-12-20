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

// AgentSessionMetrics holds the schema definition for the AgentSessionMetrics
// entity, storing pre-aggregated session-level telemetry reported by sciontool
// on session-end.
type AgentSessionMetrics struct {
	ent.Schema
}

// Fields of the AgentSessionMetrics.
func (AgentSessionMetrics) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.String("agent_id").
			NotEmpty(),
		// The physical column is named grove_id and must not change
		// without a data migration.
		field.String("project_id").
			StorageKey("grove_id").
			NotEmpty(),
		field.String("session_id").
			NotEmpty(),
		field.Time("started_at"),
		field.Time("ended_at").
			Optional().
			Nillable(),
		field.String("status").
			Optional(),
		field.Int("turn_count").
			Optional().
			Default(0),
		field.String("model").
			Optional(),
		field.Int64("tokens_input").
			Optional().
			Default(0),
		field.Int64("tokens_output").
			Optional().
			Default(0),
		field.Int64("tokens_cached").
			Optional().
			Default(0),
		field.Int64("tokens_reasoning").
			Optional().
			Default(0),
		// tool_calls stored as JSON
		field.JSON("tool_calls", map[string]any{}).
			Optional(),
		// languages stored as JSON
		field.JSON("languages", []string{}).
			Optional(),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		// converted_at records when this row was converted into the Track 1
		// usage_events ledger (or explicitly marked skipped because the
		// producer already emitted Track 1 usage events). Strictly additive
		// nullable column; indexed for the IS NULL catch-up scan.
		field.Time("converted_at").
			Optional().
			Nillable(),
	}
}

// Indexes of the AgentSessionMetrics.
func (AgentSessionMetrics) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("agent_id"),
		// The physical index is named agentsessionmetrics_grove_id and
		// must not change without a data migration; the explicit
		// StorageKey pins it (ent derives the same name from the
		// column's storage key either way).
		index.Fields("project_id").
			StorageKey("agentsessionmetrics_grove_id"),
		index.Fields("started_at"),
		// Supports bounded retention sweeps of converted session metrics.
		index.Fields("started_at").
			StorageKey("agentsessionmetrics_converted_started_at").
			Annotations(entsql.IndexWhere("converted_at IS NOT NULL")),
		// Supports bounded catch-up scans of unconverted rows (WHERE converted_at IS NULL).
		index.Fields("converted_at", "id"),
		// One row per agent, session and segment start: a repeated report
		// of the same segment (a retry, or a resend after the sender died
		// before confirming it) carries the same started_at and is not
		// stored again. A session resumed after a restart with the same ID
		// is a new segment with its own started_at and its own counts, so
		// it gets its own row. Rows written before this index existed are
		// deduplicated before migration
		// (CompositeStore.deduplicateAgentSessionMetrics).
		index.Fields("agent_id", "session_id", "started_at").
			Unique().
			StorageKey("agentsessionmetrics_agent_id_session_id_started_at"),
	}
}

// Annotations of the AgentSessionMetrics.
func (AgentSessionMetrics) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "agent_session_metrics"},
	}
}
