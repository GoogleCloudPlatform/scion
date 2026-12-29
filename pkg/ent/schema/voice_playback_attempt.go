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

// VoicePlaybackAttempt records per-item automatic speech presentation attempts
// fenced by lease generation so interrupted unacknowledged playback can offer
// explicit "Play again" without surprise auto-replay (ptone/scion#12550,
// generalized for ptone/scion#12549 proactive updates/digests).
type VoicePlaybackAttempt struct {
	ent.Schema
}

// Fields of the VoicePlaybackAttempt.
func (VoicePlaybackAttempt) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("owner_user_id", uuid.UUID{}).
			Immutable(),
		field.Enum("item_kind").
			Values("reply", "proactive_update", "proactive_digest", "proactive_catchup_recap").
			Default("reply").
			Immutable(),
		field.UUID("item_id", uuid.UUID{}).
			Immutable(),
		field.UUID("reply_id", uuid.UUID{}).
			Optional().
			Nillable().
			Immutable(),
		field.UUID("message_id", uuid.UUID{}).
			Optional().
			Nillable().
			Immutable(),
		field.Int64("lease_generation").
			Immutable(),
		field.String("device_id").
			Immutable().
			MaxLen(128),
		field.Enum("state").
			Values("started", "completed", "interrupted", "abandoned").
			Default("started"),
		field.Time("started_at").
			Default(time.Now).
			Immutable(),
		field.Time("ended_at").
			Optional().
			Nillable(),
	}
}

// Indexes of the VoicePlaybackAttempt.
func (VoicePlaybackAttempt) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("owner_user_id", "item_kind", "item_id", "lease_generation"),
		index.Fields("owner_user_id", "reply_id", "lease_generation"),
		index.Fields("owner_user_id", "message_id", "started_at"),
		index.Fields("started_at"),
	}
}

// Annotations of the VoicePlaybackAttempt.
func (VoicePlaybackAttempt) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "voice_playback_attempts"},
	}
}
