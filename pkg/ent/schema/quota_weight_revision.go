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

// QuotaWeightRevision stores one immutable Hub-wide weighted quota schedule
// revision. Weight values are stored as positive integer thousandths of one
// quota unit (e.g. 1000 = 1.000, 50 = 0.050).
type QuotaWeightRevision struct {
	ent.Schema
}

// Fields of the QuotaWeightRevision.
func (QuotaWeightRevision) Fields() []ent.Field {
	return []ent.Field{
		field.Int64("id").
			StorageKey("revision").
			Immutable(),
		field.Time("effective_from").
			Default(time.Now).
			Immutable(),
		field.Int64("input_weight_millis").
			Immutable(),
		field.Int64("output_weight_millis").
			Immutable(),
		field.Int64("cache_read_weight_millis").
			Immutable(),
		field.Int64("cache_write_weight_millis").
			Immutable(),
		field.String("created_by").
			Default("").
			Immutable(),
	}
}

// Annotations of the QuotaWeightRevision.
func (QuotaWeightRevision) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "quota_weight_revisions"},
	}
}
