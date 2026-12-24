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

// UserMerge is the durable audit record and tombstone mapping for a completed
// duplicate-user merge (ptone/scion#12661). source_user_id is unique and has
// no foreign key so historical references resolve cleanly even if rows are
// archived.
type UserMerge struct {
	ent.Schema
}

// Annotations of the UserMerge.
func (UserMerge) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "user_merges"},
	}
}

// Fields of the UserMerge.
func (UserMerge) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("source_user_id", uuid.UUID{}).
			Unique().
			Immutable().
			Comment("The merged-away user ID"),
		field.UUID("target_user_id", uuid.UUID{}).
			Immutable().
			Comment("The surviving user ID"),
		field.UUID("initiated_by_user_id", uuid.UUID{}).
			Immutable().
			Comment("User ID that initiated the merge"),
		field.UUID("initiated_by_identity_id", uuid.UUID{}).
			Optional().
			Nillable().
			Immutable().
			Comment("login_identity_id that initiated the merge, if any"),
		field.Enum("mode").
			Values("admin", "self_service").
			Immutable().
			Comment("Whether the merge was initiated by an admin or self-service"),
		field.Enum("status").
			Values("completed", "rolled_back").
			Default("completed").
			Comment("Lifecycle status of the merge record"),
		field.String("source_email_snapshot").
			NotEmpty().
			Immutable().
			Comment("Source user's primary email at merge time"),
		field.String("target_email_snapshot").
			NotEmpty().
			Immutable().
			Comment("Target user's primary email at merge time"),
		field.String("preview_hash").
			NotEmpty().
			Immutable().
			Comment("SHA-256 hash of the approved dry-run merge preview"),
		field.Text("manifest_json").
			NotEmpty().
			Comment("JSON summary of moved/deduplicated/dropped entity IDs and conflict resolutions"),
		field.Time("merged_at").
			Default(time.Now).
			Immutable(),
		field.Time("rolled_back_at").
			Optional().
			Nillable(),
		field.UUID("rolled_back_by_user_id", uuid.UUID{}).
			Optional().
			Nillable(),
	}
}

// Indexes of the UserMerge.
func (UserMerge) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("target_user_id"),
		index.Fields("merged_at"),
	}
}
