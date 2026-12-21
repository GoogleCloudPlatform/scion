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

// HarnessConfig holds the schema definition for the HarnessConfig entity,
// mapping the legacy SQLite `harness_configs` table. It is scope/scope_id
// addressed (no project_id FK column); JSON columns (config, files) are kept
// as raw strings for dialect neutrality.
type HarnessConfig struct {
	ent.Schema
}

// Fields of the HarnessConfig.
func (HarnessConfig) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.String("name").
			NotEmpty(),
		field.String("slug").
			NotEmpty(),
		field.String("display_name").
			Optional(),
		field.String("description").
			Optional(),
		field.String("harness").
			NotEmpty(),
		field.String("config").
			Optional(),
		field.String("content_hash").
			Optional(),
		field.String("scope").
			Default("global"),
		field.String("scope_id").
			Optional(),
		field.String("storage_uri").
			Optional(),
		field.String("storage_bucket").
			Optional(),
		field.String("storage_path").
			Optional(),
		// layout is the storage layout of the harness-config's files
		// (ptone/scion#4219): "" is the legacy path layout
		// (<storage_path>/<file path>), "blobs" is the content-addressed
		// layout (<storage_path>.blobs/<sha256 hex>). Only
		// CreateHarnessConfig and UpdateHarnessConfigContent write it.
		field.String("layout").
			Optional().
			Default(""),
		field.String("files").
			Optional(),
		field.Enum("status").
			Values("pending", "active", "archived").
			Default("active"),
		field.Enum("image_status").
			Values("unknown", "valid", "invalid", "error").
			Default("unknown"),
		field.Time("image_status_checked_at").
			Optional().
			Nillable(),
		// built_image is the image the hub's image-build executor last
		// built for this harness-config (ptone/scion#4219). It is
		// operational state, not derived from config.yaml: only the build
		// executor writes it (UpdateHarnessConfigBuiltImage), and the
		// commit path never touches it.
		field.String("built_image").
			Optional().
			Default(""),
		field.String("owner_id").
			Optional(),
		field.String("created_by").
			Optional(),
		field.String("updated_by").
			Optional(),
		field.String("source_url").
			Optional(),
		field.String("source_commit").
			Optional(),
		// managed_by marks rows owned by a bound Scion Application ("app") so
		// user write handlers refuse edits with 409 app_managed (ptone/scion#11027).
		field.String("managed_by").
			Optional().
			Nillable(),
		// app_slug records the original application slug when renamed at install.
		field.String("app_slug").
			Optional().
			Nillable(),
		// badge_logo_path records the canonical package-relative path of a
		// validated package-supplied badge logo on global harness configs.
		field.String("badge_logo_path").
			Optional().
			Nillable(),
		// badge_logo_data_uri holds the normalised data: URI for a global
		// harness config's package-supplied badge logo. Never serialised in
		// harness-config list/detail JSON responses.
		field.Text("badge_logo_data_uri").
			Optional().
			Nillable(),
		field.Time("created").
			Default(time.Now).
			Immutable(),
		field.Time("updated").
			Default(time.Now).
			UpdateDefault(time.Now),
	}
}

// Indexes of the HarnessConfig.
func (HarnessConfig) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("slug", "scope", "scope_id").Unique(),
		index.Fields("scope", "scope_id"),
		index.Fields("harness"),
		index.Fields("status"),
		index.Fields("content_hash"),
	}
}

// Annotations of the HarnessConfig.
func (HarnessConfig) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "harness_configs"},
	}
}
