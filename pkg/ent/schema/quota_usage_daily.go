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

// QuotaUsageDaily stores daily weighted quota consumption keyed by
// (scope_kind, scope_id, project_scope_id, day_utc, weight_revision).
// project_scope_id is non-null "" for non-project-scoped rows so the composite
// unique key is uniform across SQLite and PostgreSQL.
type QuotaUsageDaily struct {
	ent.Schema
}

// Fields of the QuotaUsageDaily.
func (QuotaUsageDaily) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.String("scope_kind").
			NotEmpty().
			Immutable(),
		field.String("scope_id").
			NotEmpty().
			Immutable(),
		field.String("project_scope_id").
			Default("").
			Immutable(),
		field.Time("day_utc").
			Immutable(),
		field.Int64("weight_revision").
			Immutable(),
		// Raw token counts (known non-negative values summed per bucket).
		field.Int64("input_tokens").
			Default(0),
		field.Int64("output_tokens").
			Default(0),
		field.Int64("cache_read_tokens").
			Default(0),
		field.Int64("cache_write_tokens").
			Default(0),
		// Weighted contributions in thousandths of one quota unit.
		field.Int64("input_weighted_millis").
			Default(0),
		field.Int64("output_weighted_millis").
			Default(0),
		field.Int64("cache_read_weighted_millis").
			Default(0),
		field.Int64("cache_write_weighted_millis").
			Default(0),
		// Accounting and coverage fields.
		field.Int64("event_count").
			Default(0),
		field.Int64("input_known_events").
			Default(0),
		field.Int64("output_known_events").
			Default(0),
		field.Int64("cache_read_known_events").
			Default(0),
		field.Int64("cache_write_known_events").
			Default(0),
		field.Int64("excluded_anomalies").
			Default(0),
		field.Int64("unmetered_calls").
			Default(0),
		field.Bool("saturated").
			Default(false),
		field.Time("last_receipt_at").
			Default(time.Now),
	}
}

// Indexes of the QuotaUsageDaily.
func (QuotaUsageDaily) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("scope_kind", "scope_id", "project_scope_id", "day_utc", "weight_revision").
			Unique().
			StorageKey("quota_usage_daily_key"),
		index.Fields("scope_kind", "scope_id", "project_scope_id", "day_utc").
			StorageKey("quota_usage_daily_scope_day"),
		index.Fields("day_utc").
			StorageKey("quota_usage_daily_day_utc"),
	}
}

// Annotations of the QuotaUsageDaily.
func (QuotaUsageDaily) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "quota_usage_daily"},
	}
}
