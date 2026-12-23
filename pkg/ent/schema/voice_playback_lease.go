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

// VoicePlaybackLease enforces single-device automatic speech ownership per
// human user via a monotonically generation-fenced DB-clock lease
// (ptone/scion#12550). Strictly one row per user.
type VoicePlaybackLease struct {
	ent.Schema
}

// Fields of the VoicePlaybackLease.
func (VoicePlaybackLease) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			StorageKey("owner_user_id").
			Immutable(),
		field.String("device_id").
			MaxLen(128),
		field.UUID("continuation_id", uuid.UUID{}).
			Optional().
			Nillable(),
		field.String("hub_instance_id").
			MaxLen(128),
		field.Int64("generation").
			Default(1),
		field.Time("acquired_at"),
		field.Time("renewed_at"),
		field.Time("expires_at"),
		field.Int64("expires_at_ms"),
	}
}

// Indexes of the VoicePlaybackLease.
func (VoicePlaybackLease) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("expires_at_ms"),
	}
}

// Annotations of the VoicePlaybackLease.
func (VoicePlaybackLease) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "voice_playback_leases"},
	}
}
