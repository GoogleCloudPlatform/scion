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
)

// DesktopGuestBinding is the durable authority record of one managed desktop
// guest's Conduit credential (ptone/scion#13141). It binds a one-use bootstrap
// credential, the workload token redeemed from it and the admitted connection
// to exactly one launch: project, desktop, allocation, incarnation, operation
// and broker. It confers no media right by itself; the Hub derives eligibility
// from this row together with the desktop row's provider confirmation.
//
// Only hashes of the credentials are stored.
type DesktopGuestBinding struct {
	ent.Schema
}

// Fields of the DesktopGuestBinding.
func (DesktopGuestBinding) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").NotEmpty().Immutable(),
		field.String("project_id").NotEmpty().Immutable(),
		field.String("desktop_id").NotEmpty().Immutable(),
		field.String("allocation_id").NotEmpty().Immutable(),
		field.Int64("incarnation").Immutable(),
		field.String("operation_id").NotEmpty().Immutable(),
		field.String("broker_id").NotEmpty().Immutable(),
		field.String("scope").NotEmpty().Immutable(),
		// state is pending (bootstrap issued), redeemed (bootstrap consumed,
		// workload token minted) or revoked (terminal).
		field.String("state").Default("pending"),
		// bootstrap_hash is cleared when the bootstrap is redeemed.
		field.String("bootstrap_hash").Optional().Default(""),
		field.Time("bootstrap_expires_at"),
		field.String("token_hash").Optional().Default(""),
		field.Time("token_expires_at").Optional().Nillable(),
		// session_id and connection_epoch identify the admitted connection.
		field.String("session_id").Optional().Default(""),
		field.Int64("connection_epoch").Default(0),
		field.Time("redeemed_at").Optional().Nillable(),
		field.Time("revoked_at").Optional().Nillable(),
		field.String("revoke_reason").Optional().Default(""),
		field.Int64("revision").Default(1),
		field.Time("created_at").Default(time.Now).Immutable(),
		field.Time("updated_at").Default(time.Now).UpdateDefault(time.Now),
	}
}

// Indexes of the DesktopGuestBinding.
func (DesktopGuestBinding) Indexes() []ent.Index {
	return []ent.Index{
		// One binding per launch: a launch is never re-bound.
		index.Fields("allocation_id", "incarnation").Unique(),
		index.Fields("desktop_id"),
	}
}

// Annotations of the DesktopGuestBinding.
func (DesktopGuestBinding) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "desktop_guest_bindings"},
	}
}
