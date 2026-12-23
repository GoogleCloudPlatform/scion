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
	"github.com/google/uuid"
)

// VoiceProactivePreference stores account-level opt-in, project/agent/category
// scoping, quiet hours, and optimistic-concurrency revisioning for Voice Mode
// proactive updates (ptone/scion#12549). One row per authenticated human user.
type VoiceProactivePreference struct {
	ent.Schema
}

// Fields of the VoiceProactivePreference.
func (VoiceProactivePreference) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			StorageKey("owner_user_id").
			Immutable(),
		field.Bool("enabled").
			Default(false),
		field.Enum("delivery_mode").
			Values("cards_only", "spoken_when_eligible").
			Default("cards_only"),
		field.JSON("allowed_project_ids", []string{}).
			Optional(),
		field.Enum("project_scope").
			Values("none", "selected", "all").
			Default("none"),
		field.JSON("allowed_agent_ids", []string{}).
			Optional(),
		field.Enum("agent_scope").
			Values("all_in_projects", "selected").
			Default("all_in_projects"),
		field.JSON("muted_agent_ids", []string{}).
			Optional(),
		field.JSON("allowed_categories", []string{}).
			Optional(),
		field.Bool("quiet_hours_enabled").
			Default(false),
		field.Int("quiet_start_minute").
			Optional().
			Nillable(),
		field.Int("quiet_end_minute").
			Optional().
			Nillable(),
		field.String("quiet_timezone").
			Optional().
			Default("").
			MaxLen(64),
		field.Int64("revision").
			Default(1),
		field.Time("updated_at").
			Default(time.Now),
	}
}

// Annotations of the VoiceProactivePreference.
func (VoiceProactivePreference) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "voice_proactive_preferences"},
	}
}
