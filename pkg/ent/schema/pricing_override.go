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

// PricingOverride stores one Hub-managed operator pricing override row.
// Rates are stored as canonical decimal strings per 1,000,000 tokens so Go and
// downstream analytics consume exact values without float64 rounding artefacts.
type PricingOverride struct {
	ent.Schema
}

// Fields of the PricingOverride.
func (PricingOverride) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.String("model_key").
			NotEmpty(),
		field.String("provider").
			NotEmpty(),
		field.String("service_tier").
			NotEmpty().
			Default("default"),
		field.Int64("context_tier_threshold_tokens").
			Default(0),
		field.Time("effective_from"),
		field.Time("effective_to").
			Optional().
			Nillable(),
		field.String("input_per_1m").
			NotEmpty(),
		field.String("output_per_1m").
			NotEmpty(),
		field.String("cache_read_per_1m").
			Optional().
			Nillable(),
		field.String("cache_write_5m_per_1m").
			Optional().
			Nillable(),
		field.String("cache_write_1h_per_1m").
			Optional().
			Nillable(),
		field.String("speed_multiplier").
			Optional().
			Nillable(),
		field.Int("priority").
			Default(100),
		field.String("pricing_source").
			NotEmpty().
			Default("operator_override"),
		field.String("notes").
			Optional().
			Default(""),
		field.String("created_by").
			Optional().
			Default(""),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now),
	}
}

// Indexes of the PricingOverride.
func (PricingOverride) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("model_key", "service_tier", "context_tier_threshold_tokens", "priority").
			StorageKey("pricing_overrides_lookup"),
		index.Fields("updated_at").
			StorageKey("pricing_overrides_updated_at"),
	}
}

// Annotations of the PricingOverride.
func (PricingOverride) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "pricing_overrides"},
	}
}
