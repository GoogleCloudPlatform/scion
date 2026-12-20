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

// PendingSecretHeldRef holds the schema definition for the PendingSecretHeldRef
// entity, mapping the `pending_secret_held_refs` table. Each row tracks an
// externally held pending secret reference (such as a GCP Secret Manager
// handle) so unreferenced values left behind by crashes or transient delete
// failures can be released without project-level Secret Manager listing.
//
// It never stores secret plaintext or local encrypted envelopes. value_ref is
// Sensitive so it is never logged or serialized. There is intentionally no
// foreign key to pending_secrets: rows are recorded before HoldPending and
// deleted only after DropPending succeeds.
type PendingSecretHeldRef struct {
	ent.Schema
}

// Fields of the PendingSecretHeldRef.
func (PendingSecretHeldRef) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.String("pending_id").
			NotEmpty().
			Immutable(),
		field.String("value_ref").
			NotEmpty().
			Sensitive().
			Immutable().
			Unique(),
		field.Time("created_at").
			Immutable(),
	}
}

// Indexes of the PendingSecretHeldRef.
func (PendingSecretHeldRef) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("value_ref").Unique(),
		index.Fields("created_at"),
	}
}

// Annotations of the PendingSecretHeldRef.
func (PendingSecretHeldRef) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "pending_secret_held_refs"},
	}
}
