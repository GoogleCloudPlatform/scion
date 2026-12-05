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

// Template holds the schema definition for the Template entity, mapping the
// legacy SQLite `templates` table (final post-V50 state; grove_id renamed to
// project_id).
//
// JSON columns (agent_config, files) are kept as raw strings to stay dialect-neutral.
// Foreign references (project_id, scope_id, owner ids) are modeled as plain
// strings rather than edges so global/unscoped rows with empty values port
// cleanly; edges can be added later when the full entity migrates.
type Template struct {
	ent.Schema
}

// Fields of the Template.
func (Template) Fields() []ent.Field {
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
		// harness may be empty: a directory template that declares no harness type
		// leaves this blank; the raw-SQL store allowed it and BootstrapTemplatesFromDir
		// relies on storing such templates rather than skipping them.
		field.String("harness"),
		field.String("default_harness_config").
			Optional(),
		// The retired image and config columns are dropped after migration by
		// entc.dropTemplateLegacyColumns (ptone/scion#4224).
		// agent_config is a derived, read-only JSON snapshot of the template's
		// own scion-agent.{yaml,yml,json} (api.ScionConfig). Only the hub's
		// template commit path (pkg/hub/template_commit.go) sets it; it is
		// never accepted from an API body. ptone/scion#4217.
		field.String("agent_config").
			Optional(),
		field.String("content_hash").
			Optional(),
		field.String("scope").
			Default("global"),
		field.String("scope_id").
			Optional(),
		field.String("project_id").
			Optional(),
		field.String("storage_uri").
			Optional(),
		field.String("storage_bucket").
			Optional(),
		field.String("storage_path").
			Optional(),
		// layout is the storage layout of the template's files
		// (ptone/scion#4221): "" is the legacy path layout
		// (<storage_path>/<file path>), "blobs" is the content-addressed
		// layout (<storage_path>.blobs/<sha256 hex>). Only CreateTemplate and
		// UpdateTemplateContent write it.
		field.String("layout").
			Optional().
			Default(""),
		field.String("files").
			Optional(),
		field.String("base_template").
			Optional(),
		field.Enum("status").
			Values("pending", "active", "archived").
			Default("active"),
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
		field.Time("created").
			Default(time.Now).
			Immutable(),
		field.Time("updated").
			Default(time.Now).
			UpdateDefault(time.Now),
	}
}

// Indexes of the Template.
func (Template) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("slug", "scope", "scope_id").Unique(),
		index.Fields("scope", "scope_id"),
		index.Fields("harness"),
		index.Fields("status"),
		index.Fields("content_hash"),
	}
}

// Annotations of the Template.
func (Template) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "templates"},
	}
}
