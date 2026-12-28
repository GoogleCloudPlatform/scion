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

// QuotaAgentOrigin stores the immutable Hub-only billing origin record for an
// agent-spawned child agent. Written atomically at trusted child creation only;
// never projected onto store.Agent JSON or credential claims, and never
// overwritten by generic agent updates, status updates, owner transfers, or
// backfills. Deleting the parent agent leaves the child's origin intact (no FK
// cascade). An explicit NULL inherited_user_id for a principal-less parent is
// distinct from an absent row (user-created root agent).
type QuotaAgentOrigin struct {
	ent.Schema
}

// Fields of the QuotaAgentOrigin.
func (QuotaAgentOrigin) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			StorageKey("child_agent_id").
			Default(uuid.New).
			Immutable(),
		field.UUID("parent_agent_id", uuid.UUID{}).
			Immutable(),
		field.String("parent_run_id").
			NotEmpty().
			Immutable(),
		field.UUID("inherited_user_id", uuid.UUID{}).
			Optional().
			Nillable().
			Immutable(),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
	}
}

// Indexes of the QuotaAgentOrigin.
func (QuotaAgentOrigin) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("parent_agent_id").
			StorageKey("quota_agent_origins_parent_agent_id"),
	}
}

// Annotations of the QuotaAgentOrigin.
func (QuotaAgentOrigin) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "quota_agent_origins"},
	}
}
