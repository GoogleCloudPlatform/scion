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

// PricingAlias stores one Hub-managed operator model alias (alias -> model_key).
type PricingAlias struct {
	ent.Schema
}

// Fields of the PricingAlias.
func (PricingAlias) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.String("alias").
			NotEmpty().
			Unique(),
		field.String("model_key").
			NotEmpty(),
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

// Indexes of the PricingAlias.
func (PricingAlias) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("model_key").
			StorageKey("pricing_aliases_model_key"),
		index.Fields("updated_at").
			StorageKey("pricing_aliases_updated_at"),
	}
}

// Annotations of the PricingAlias.
func (PricingAlias) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "pricing_aliases"},
	}
}
