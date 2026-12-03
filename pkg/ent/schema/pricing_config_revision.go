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
)

// PricingConfigRevision holds a single-row monotonic revision counter bumped on
// every pricing_overrides or pricing_aliases mutation so Hub replicas detect
// configuration changes (including deletes) without relying on MAX(updated_at).
type PricingConfigRevision struct {
	ent.Schema
}

// Fields of the PricingConfigRevision.
func (PricingConfigRevision) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").
			Immutable(),
		field.Int64("revision").
			Default(0),
		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now),
	}
}

// Annotations of the PricingConfigRevision.
func (PricingConfigRevision) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "pricing_config_revisions"},
	}
}
