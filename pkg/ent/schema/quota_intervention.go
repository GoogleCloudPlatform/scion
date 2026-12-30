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

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// QuotaIntervention persists race-safe running-work quota interventions
// (suspend_and_pause and stop_and_pause) keyed uniquely by
// (agent_id, run_id, generation) with CAS revision and multi-replica leasing.
type QuotaIntervention struct {
	ent.Schema
}

// Fields of the QuotaIntervention.
func (QuotaIntervention) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.String("agent_id").
			NotEmpty().
			Immutable(),
		field.String("run_id").
			NotEmpty().
			Immutable(),
		field.Int("generation").
			Default(0).
			Immutable(),
		field.Int64("revision").
			Default(1),
		field.String("action").
			NotEmpty(),
		field.String("status").
			Default(store.QuotaInterventionStatusPending),
		field.Time("due_at"),
		field.String("lease_owner").
			Default(""),
		field.Time("lease_until").
			Optional().
			Nillable(),
		field.Int("attempt_count").
			Default(0),
		field.JSON("rule_refs", []store.QuotaInterventionRuleRef{}).
			Default([]store.QuotaInterventionRuleRef{}),
		field.String("noticed_action").
			Default(""),
		field.Time("notice_sent_at").
			Optional().
			Nillable(),
		field.String("reason").
			Default(""),
		field.String("last_error").
			Default(""),
		field.Time("terminal_at").
			Optional().
			Nillable(),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now),
	}
}

// Indexes of the QuotaIntervention.
func (QuotaIntervention) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("agent_id", "run_id", "generation").
			Unique().
			StorageKey("quota_interventions_run_key"),
		index.Fields("status", "due_at", "lease_until").
			StorageKey("quota_interventions_due_idx"),
		index.Fields("agent_id", "updated_at").
			StorageKey("quota_interventions_agent_idx"),
		index.Fields("terminal_at").
			StorageKey("quota_interventions_terminal_idx"),
	}
}

// Annotations of the QuotaIntervention.
func (QuotaIntervention) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "quota_interventions"},
	}
}
