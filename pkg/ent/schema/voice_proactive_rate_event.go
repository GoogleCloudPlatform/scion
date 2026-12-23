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

// VoiceProactiveRateEvent records user-wide spoken proactive announcement and
// grouped digest offer budget consumption (1/min, 3/10min) fenced to the
// #12550 playback lease generation (ptone/scion#12549).
type VoiceProactiveRateEvent struct {
	ent.Schema
}

// Fields of the VoiceProactiveRateEvent.
func (VoiceProactiveRateEvent) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("owner_user_id", uuid.UUID{}).
			Immutable(),
		field.Enum("kind").
			Values("single_update", "digest_offer"),
		field.UUID("update_id", uuid.UUID{}).
			Optional().
			Nillable(),
		field.Int64("lease_generation").
			Immutable(),
		field.Int64("claimed_at_ms").
			Immutable(),
	}
}

// Indexes of the VoiceProactiveRateEvent.
func (VoiceProactiveRateEvent) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("owner_user_id", "claimed_at_ms"),
	}
}

// Annotations of the VoiceProactiveRateEvent.
func (VoiceProactiveRateEvent) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "voice_proactive_rate_events"},
	}
}
