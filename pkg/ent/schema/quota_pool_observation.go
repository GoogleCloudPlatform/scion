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

// QuotaPoolObservation tracks per-pool, per-window observation episodes for
// weighted team quotas keyed by (group_id, project_scope_id, window_kind).
// project_scope_id is "" for system-scoped pools so the composite unique key
// is uniform across SQLite and PostgreSQL. Preserves weighted history across
// cap edits and delete/recreate without touching quota_usage_daily.
type QuotaPoolObservation struct {
	ent.Schema
}

// Fields of the QuotaPoolObservation.
func (QuotaPoolObservation) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.String("group_id").
			NotEmpty().
			Immutable(),
		field.String("project_scope_id").
			Default("").
			Immutable(),
		field.String("window_kind").
			NotEmpty().
			Immutable(),
		field.Time("started_at").
			Default(time.Now),
		field.Time("ended_at").
			Optional().
			Nillable(),
		field.Bool("had_gap").
			Default(false),
		field.Time("updated_at").
			Default(time.Now),
	}
}

// Indexes of the QuotaPoolObservation.
func (QuotaPoolObservation) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("group_id", "project_scope_id", "window_kind").
			Unique().
			StorageKey("quota_pool_observations_key"),
	}
}

// Annotations of the QuotaPoolObservation.
func (QuotaPoolObservation) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "quota_pool_observations"},
	}
}
