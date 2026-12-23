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

// VoiceDevicePermission stores per-browser-profile announcement permission and
// local mute state for Voice Mode proactive updates (ptone/scion#12549), bound
// to (owner_user_id, installation_id) and never copied across accounts or devices.
type VoiceDevicePermission struct {
	ent.Schema
}

// Fields of the VoiceDevicePermission.
func (VoiceDevicePermission) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("owner_user_id", uuid.UUID{}).
			Immutable(),
		field.String("installation_id").
			Immutable().
			MaxLen(128),
		field.String("device_label").
			Optional().
			Default("").
			MaxLen(64),
		field.Bool("allow_announcements").
			Default(false),
		field.Bool("muted").
			Default(false),
		field.Int64("revision").
			Default(1),
		field.Time("last_seen_at").
			Default(time.Now),
		field.Time("updated_at").
			Default(time.Now),
	}
}

// Indexes of the VoiceDevicePermission.
func (VoiceDevicePermission) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("owner_user_id", "installation_id").
			Unique(),
		index.Fields("owner_user_id", "updated_at"),
	}
}

// Annotations of the VoiceDevicePermission.
func (VoiceDevicePermission) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "voice_device_permissions"},
	}
}
