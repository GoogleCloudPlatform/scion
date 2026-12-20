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
	"github.com/google/uuid"
)

// UsageGroupMemberRollupDaily holds daily per-member pooled-group usage rollups
// for budgeted groups so monthly member usage breakdowns and mid-month seeding
// do not depend on retaining raw usage_events for a full calendar month.
//
// Key: (day_utc, group_id, project_scope_id, billing_user_id, origin) where
// project_scope_id is "" for system-wide pools and "<project_id>" for
// project-scoped pools, and origin is "ingest" (written additively by the
// usage_events insert tx) or "seed:<episodeID>" (written idempotently by the
// pooled-group seeder).
type UsageGroupMemberRollupDaily struct {
	ent.Schema
}

// Fields of the UsageGroupMemberRollupDaily.
func (UsageGroupMemberRollupDaily) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.Time("day_utc").
			Immutable(),
		field.String("group_id").
			NotEmpty().
			Immutable(),
		field.String("project_scope_id").
			Default("").
			Immutable(),
		field.String("billing_user_id").
			NotEmpty().
			Immutable(),
		field.String("origin").
			NotEmpty().
			Immutable(),
		field.Int64("tokens_summable").
			Default(0),
		field.Int64("calls").
			Default(0),
		field.Int64("events").
			Default(0),
		field.Int64("cost_usd_nanos").
			Default(0),
		field.Int64("cost_unpriced_events").
			Default(0),
		field.Int64("cost_unpriced_tokens").
			Default(0),
		field.Int64("cost_metered_events").
			Default(0),
	}
}

// Indexes of the UsageGroupMemberRollupDaily.
func (UsageGroupMemberRollupDaily) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("day_utc", "group_id", "project_scope_id", "billing_user_id", "origin").
			Unique().
			StorageKey("usage_group_member_rollups_daily_key"),
		index.Fields("group_id", "project_scope_id", "day_utc"),
		index.Fields("group_id", "origin"),
		index.Fields("day_utc"),
	}
}

// Annotations of the UsageGroupMemberRollupDaily.
func (UsageGroupMemberRollupDaily) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "usage_group_member_rollups_daily"},
	}
}
