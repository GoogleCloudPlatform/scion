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

// RuleProposal holds the consumer-neutral schema definition for pending and
// resolved agent rule proposals across rule consumers such as triggers and
// message policies (ptone/scion#10464).
//
// Rows carry project_id and target_id as plain UUID columns with no database-
// level foreign keys or cascades so proposals never couple to or mutate active
// rule rows; CompositeStore.DeleteProject deletes project proposals explicitly
// inside the project-deletion transaction.
type RuleProposal struct {
	ent.Schema
}

// Fields of the RuleProposal.
func (RuleProposal) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("project_id", uuid.UUID{}).
			Immutable(),
		field.String("consumer").
			NotEmpty().
			MaxLen(32).
			Immutable().
			Comment("Consumer identifier (e.g. trigger, message_policy)."),
		field.UUID("target_id", uuid.UUID{}).
			Optional().
			Nillable().
			Immutable().
			Comment("Plain UUID of the target rule (no FK/cascade); NULL iff verb is create."),
		field.Int64("base_revision").
			Optional().
			Nillable().
			Immutable().
			Comment("Target rule revision at proposal time; NULL iff verb is create."),
		field.Enum("verb").
			Values("create", "update", "delete", "enable", "mode_change").
			Immutable().
			Comment("Requested mutation verb."),
		field.Text("content").
			NotEmpty().
			Immutable().
			Comment("Exact submitted JSON object stored as verbatim UTF-8 text for deterministic digest verification."),
		field.String("content_digest").
			NotEmpty().
			MaxLen(71).
			Immutable().
			Comment("SHA-256 content digest over exact UTF-8 content bytes (sha256:<64 lowercase hex>)."),
		field.String("proposer_principal_kind").
			NotEmpty().
			MaxLen(32).
			Immutable().
			Comment("Proposer principal kind (e.g. agent)."),
		field.String("proposer_principal_id").
			NotEmpty().
			MaxLen(128).
			Immutable().
			Comment("Proposer principal identifier (e.g. proposing agent UUID)."),
		field.Enum("status").
			Values("pending", "approved", "rejected", "withdrawn", "stale", "expired").
			Default("pending").
			Comment("Proposal lifecycle status."),
		field.String("approver_principal_kind").
			Optional().
			Nillable().
			MaxLen(32).
			Comment("Approver/reviewer principal kind (e.g. user)."),
		field.String("approver_principal_id").
			Optional().
			Nillable().
			MaxLen(128).
			Comment("Approver/reviewer principal identifier."),
		field.String("decision_ref").
			Optional().
			Nillable().
			MaxLen(256).
			Comment("Opaque reference to the associated decision card (plain string, no FK)."),
		field.Time("decided_at").
			Optional().
			Nillable().
			Comment("UTC timestamp when the proposal transitioned out of pending."),
		field.Time("created_at").
			Default(nowUTC).
			Immutable(),
		field.Time("updated_at").
			Default(nowUTC).
			UpdateDefault(nowUTC),
		field.Time("expires_at").
			Immutable().
			Comment("UTC expiry timestamp after which a pending proposal can no longer be approved."),
	}
}

// Edges of the RuleProposal.
func (RuleProposal) Edges() []ent.Edge {
	return nil
}

// Indexes of the RuleProposal.
func (RuleProposal) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("project_id", "consumer", "status", "created_at"),
		index.Fields("project_id", "proposer_principal_id", "status"),
		index.Fields("status", "expires_at"),
		index.Fields("project_id", "consumer", "target_id", "status"),
		index.Fields("decision_ref"),
	}
}

// Annotations of the RuleProposal.
func (RuleProposal) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "rule_proposals"},
	}
}
