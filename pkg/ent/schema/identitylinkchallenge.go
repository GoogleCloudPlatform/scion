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

// IdentityLinkChallenge holds short-lived, single-use server-side state for
// interactive Google identity linking and self-service duplicate-user merge
// verification (ptone/scion#12661).
type IdentityLinkChallenge struct {
	ent.Schema
}

// Annotations of the IdentityLinkChallenge.
func (IdentityLinkChallenge) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "identity_link_challenges"},
	}
}

// Fields of the IdentityLinkChallenge.
func (IdentityLinkChallenge) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.String("state_hash").
			NotEmpty().
			Unique().
			Immutable().
			Comment("SHA-256 hex of opaque random OAuth state token"),
		field.String("csrf_cookie_hash").
			NotEmpty().
			Immutable().
			Comment("SHA-256 hex of HttpOnly SameSite=Lax binding cookie"),
		field.UUID("user_id", uuid.UUID{}).
			Immutable().
			Comment("Initiating Hub user ID"),
		field.UUID("initiating_identity_id", uuid.UUID{}).
			Optional().
			Nillable().
			Immutable().
			Comment("login_identity_id that initiated the challenge, if any"),
		field.Int64("session_generation").
			Immutable().
			Comment("User session_generation captured at challenge initiation"),
		field.Enum("purpose").
			Values("link", "merge_verify").
			Immutable().
			Comment("Whether this challenge links an identity or verifies a self-service merge source"),
		field.String("provider").
			NotEmpty().
			Immutable().
			Comment("OAuth provider name (e.g. google)"),
		field.String("nonce").
			Optional().
			Default("").
			Comment("OIDC nonce sent to provider; cleared on consumption"),
		field.String("pkce_verifier").
			Optional().
			Default("").
			Comment("PKCE code_verifier; cleared on consumption"),
		field.String("redirect_after").
			Optional().
			Default("").
			Comment("Validated local redirect path after completion"),
		field.Time("expires_at").
			Immutable().
			Comment("Expiry timestamp of the OAuth challenge"),
		field.Time("consumed_at").
			Optional().
			Nillable().
			Comment("Timestamp set atomically when the OAuth callback consumes the challenge"),
		field.UUID("verified_source_user_id", uuid.UUID{}).
			Optional().
			Nillable().
			Comment("For merge_verify: source user ID proven by the OAuth callback"),
		field.String("verified_source_sub").
			Optional().
			Default("").
			Comment("For merge_verify: source provider subject proven by the OAuth callback"),
		field.Time("ticket_expires_at").
			Optional().
			Nillable().
			Comment("For merge_verify: expiry timestamp of the verified merge ticket"),
		field.Time("committed_at").
			Optional().
			Nillable().
			Comment("For merge_verify: timestamp set atomically when the merge commits"),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
	}
}

// Indexes of the IdentityLinkChallenge.
func (IdentityLinkChallenge) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("user_id"),
		index.Fields("expires_at"),
	}
}
