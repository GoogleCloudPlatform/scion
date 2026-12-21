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

package entadapter

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	entharnessconfig "github.com/GoogleCloudPlatform/scion/pkg/ent/harnessconfig"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/predicate"
	enttemplate "github.com/GoogleCloudPlatform/scion/pkg/ent/template"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// TemplateStore implements store.TemplateStore and store.HarnessConfigStore
// using Ent ORM.
//
// Both entities use (scope, scope_id) polymorphic addressing rather than FK
// edges so that global/unscoped rows port cleanly. The structured config and
// file-manifest columns are stored as raw JSON strings, matching the legacy
// SQLite layout. Subscription templates, although a sibling notification-domain
// table, are intentionally NOT handled here — they are owned by NotificationStore.
type TemplateStore struct {
	client *ent.Client
}

// NewTemplateStore creates a new Ent-backed TemplateStore.
func NewTemplateStore(client *ent.Client) *TemplateStore {
	return &TemplateStore{client: client}
}

// marshalJSONString serializes a value to a JSON string for storage in a TEXT
// column. A nil value yields an empty string. This mirrors the SQLite adapter's
// marshalJSON helper so both backends round-trip identically.
func marshalJSONString(v interface{}) string {
	if v == nil {
		return ""
	}
	data, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(data)
}

// marshalAgentConfig serializes a template's derived agent-config snapshot.
// A nil snapshot is stored as an empty string (no snapshot), not "null".
func marshalAgentConfig(cfg *api.ScionConfig) string {
	if cfg == nil {
		return ""
	}
	return marshalJSONString(cfg)
}

// unmarshalJSONString deserializes a JSON string into v. An empty string is a
// no-op, leaving v at its zero value.
func unmarshalJSONString[T any](data string, v *T) {
	if data == "" {
		return
	}
	_ = json.Unmarshal([]byte(data), v)
}

// =============================================================================
// Template operations
// =============================================================================

// entTemplateRowToStore converts an Ent Template entity to a store.Template model.
func entTemplateRowToStore(e *ent.Template) *store.Template {
	t := &store.Template{
		ID:                   e.ID.String(),
		Name:                 e.Name,
		Slug:                 e.Slug,
		DisplayName:          e.DisplayName,
		Description:          e.Description,
		Harness:              e.Harness,
		DefaultHarnessConfig: e.DefaultHarnessConfig,
		ContentHash:          e.ContentHash,
		Scope:                e.Scope,
		ScopeID:              e.ScopeID,
		ProjectID:            e.ProjectID,
		StorageURI:           e.StorageURI,
		StorageBucket:        e.StorageBucket,
		StoragePath:          e.StoragePath,
		Layout:               e.Layout,
		BaseTemplate:         e.BaseTemplate,
		SourceURL:            e.SourceURL,
		SourceCommit:         e.SourceCommit,
		Status:               string(e.Status),
		OwnerID:              e.OwnerID,
		CreatedBy:            e.CreatedBy,
		UpdatedBy:            e.UpdatedBy,
		Created:              e.Created,
		Updated:              e.Updated,
	}
	if e.ManagedBy != nil {
		t.ManagedBy = *e.ManagedBy
	}
	if e.AppSlug != nil {
		t.AppSlug = *e.AppSlug
	}
	unmarshalJSONString(e.AgentConfig, &t.AgentConfig)
	unmarshalJSONString(e.Files, &t.Files)
	return t
}

// errResourceNameNotComponent is returned by the template and harness-config
// metadata writes for a Name that is not exactly one path component
// (api.IsSingleNameComponent): such a name could later be joined into a
// directory path. It wraps store.ErrInvalidInput and never contains the
// name.
var errResourceNameNotComponent = fmt.Errorf("%w: name must be a single path component", store.ErrInvalidInput)

// checkResourceName is the store backstop for template and harness-config
// names, applied by every write that sets Name.
func checkResourceName(name string) error {
	if !api.IsSingleNameComponent(name) {
		return errResourceNameNotComponent
	}
	return nil
}

// CreateTemplate creates a new template record.
func (s *TemplateStore) CreateTemplate(ctx context.Context, template *store.Template) error {
	if err := checkResourceName(template.Name); err != nil {
		return err
	}
	uid, err := parseUUID(template.ID)
	if err != nil {
		return err
	}

	now := time.Now()
	template.Created = now
	template.Updated = now

	if template.Status == "" {
		template.Status = store.TemplateStatusActive
	}

	create := s.client.Template.Create().
		SetID(uid).
		SetName(template.Name).
		SetSlug(template.Slug).
		SetDisplayName(template.DisplayName).
		SetDescription(template.Description).
		SetHarness(template.Harness).
		SetDefaultHarnessConfig(template.DefaultHarnessConfig).
		SetAgentConfig(marshalAgentConfig(template.AgentConfig)).
		SetContentHash(template.ContentHash).
		SetScope(template.Scope).
		SetScopeID(template.ScopeID).
		SetProjectID(template.ProjectID).
		SetStorageURI(template.StorageURI).
		SetStorageBucket(template.StorageBucket).
		SetStoragePath(template.StoragePath).
		SetLayout(template.Layout).
		SetFiles(marshalJSONString(template.Files)).
		SetBaseTemplate(template.BaseTemplate).
		SetSourceURL(template.SourceURL).
		SetSourceCommit(template.SourceCommit).
		SetStatus(enttemplate.Status(template.Status)).
		SetOwnerID(template.OwnerID).
		SetCreatedBy(template.CreatedBy).
		SetUpdatedBy(template.UpdatedBy).
		SetCreated(template.Created).
		SetUpdated(template.Updated)
	if template.ManagedBy != "" {
		create.SetManagedBy(template.ManagedBy)
	}
	if template.AppSlug != "" {
		create.SetAppSlug(template.AppSlug)
	}

	if _, err := create.Save(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// GetTemplate retrieves a template by ID.
func (s *TemplateStore) GetTemplate(ctx context.Context, id string) (*store.Template, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}
	e, err := s.client.Template.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entTemplateRowToStore(e), nil
}

// GetTemplateBySlug retrieves a template by its slug and scope. For the project
// scope it also matches the legacy project_id column for backwards compatibility.
func (s *TemplateStore) GetTemplateBySlug(ctx context.Context, slug, scope, scopeID string) (*store.Template, error) {
	query := s.client.Template.Query().
		Where(
			enttemplate.SlugEQ(slug),
			enttemplate.ScopeEQ(scope),
		)

	switch {
	case scope == store.TemplateScopeProject && scopeID != "":
		query.Where(enttemplate.Or(
			enttemplate.ScopeIDEQ(scopeID),
			enttemplate.ProjectIDEQ(scopeID),
		))
	case scope == store.TemplateScopeUser && scopeID != "":
		query.Where(enttemplate.ScopeIDEQ(scopeID))
	}

	e, err := query.First(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entTemplateRowToStore(e), nil
}

// UpdateTemplate updates an existing template's metadata. It leaves the
// content columns (files, content_hash, harness, default_harness_config,
// agent_config, source_url, source_commit, status) and the storage columns (layout,
// storage_path, storage_bucket, storage_uri) alone; see
// store.TemplateStore.UpdateTemplate.
func (s *TemplateStore) UpdateTemplate(ctx context.Context, template *store.Template) error {
	if err := checkResourceName(template.Name); err != nil {
		return err
	}
	uid, err := parseUUID(template.ID)
	if err != nil {
		return err
	}

	template.Updated = time.Now()

	_, err = s.client.Template.UpdateOneID(uid).
		SetName(template.Name).
		SetSlug(template.Slug).
		SetDisplayName(template.DisplayName).
		SetDescription(template.Description).
		SetScope(template.Scope).
		SetScopeID(template.ScopeID).
		SetProjectID(template.ProjectID).
		SetBaseTemplate(template.BaseTemplate).
		SetOwnerID(template.OwnerID).
		SetUpdatedBy(template.UpdatedBy).
		SetUpdated(template.Updated).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}
	return nil
}

// UpdateTemplateContent writes the content columns of template (see the
// column list below) only if the stored row still matches expected. It is
// one conditional UPDATE (UPDATE ... WHERE id = ? AND content_hash = ? AND
// layout = ?), so two concurrent commits that read the same row cannot both
// succeed.
func (s *TemplateStore) UpdateTemplateContent(ctx context.Context, template *store.Template, expected store.TemplateContentPrecondition) error {
	uid, err := parseUUID(template.ID)
	if err != nil {
		return err
	}

	updated := time.Now()

	hashMatches := enttemplate.ContentHashEQ(expected.ContentHash)
	if expected.ContentHash == "" {
		hashMatches = enttemplate.Or(enttemplate.ContentHashEQ(""), enttemplate.ContentHashIsNil())
	}
	// The layout joins the predicate: a row can move from the legacy layout
	// to blobs with the same content hash (ptone/scion#4221).
	layoutMatches := enttemplate.LayoutEQ(expected.Layout)
	if expected.Layout == "" {
		layoutMatches = enttemplate.Or(enttemplate.LayoutEQ(""), enttemplate.LayoutIsNil())
	}

	// Only the columns a commit owns are written: the files, what is
	// derived from them, where they are stored, the lifecycle status and the
	// import provenance. Metadata (name, slug, display name, description,
	// image, base template, owner, scope) belongs to UpdateTemplate, so a
	// commit computed from an older read cannot revert a concurrent metadata
	// edit, just as a metadata edit cannot revert a commit.
	n, err := s.client.Template.Update().
		Where(enttemplate.IDEQ(uid), hashMatches, layoutMatches).
		SetHarness(template.Harness).
		SetDefaultHarnessConfig(template.DefaultHarnessConfig).
		SetAgentConfig(marshalAgentConfig(template.AgentConfig)).
		SetContentHash(template.ContentHash).
		SetStorageURI(template.StorageURI).
		SetStorageBucket(template.StorageBucket).
		SetStoragePath(template.StoragePath).
		SetLayout(template.Layout).
		SetFiles(marshalJSONString(template.Files)).
		SetSourceURL(template.SourceURL).
		SetSourceCommit(template.SourceCommit).
		SetStatus(enttemplate.Status(template.Status)).
		SetUpdatedBy(template.UpdatedBy).
		SetUpdated(updated).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if n == 0 {
		exists, err := s.client.Template.Query().Where(enttemplate.IDEQ(uid)).Exist(ctx)
		if err != nil {
			return mapError(err)
		}
		if !exists {
			return store.ErrNotFound
		}
		return store.ErrTemplateConflict
	}
	template.Updated = updated
	return nil
}

// SetTemplateAgentConfig writes only the agent_config column of template id,
// in one conditional UPDATE (WHERE id = ? AND content_hash = ? AND layout = ?
// AND agent_config is empty AND updated = <the value it read>), and keeps
// updated at the value it read (the column has an update default). It
// reports whether a row was written; a row that no longer matches, or no
// longer exists, writes nothing and returns (false, nil).
//
// The updated precondition means a metadata edit that commits between the
// read and the UPDATE wins: nothing is written and the edit's updated time
// is kept, instead of being rolled back to the value read
// (ptone/scion#4674). As in DeactivateDelegationEdgeGuarded, updated is
// compared as the exact stored value (see rawStoredText): on SQLite the raw
// text, read first and bound as a string, so a row whose stored text is not
// canonical still matches; on Postgres the timestamptz value read, which
// compares as an instant. Any ent write between that read and the UPDATE
// bumps updated, so the UPDATE matches no row.
func (s *TemplateStore) SetTemplateAgentConfig(ctx context.Context, id string, cfg *api.ScionConfig, expected store.TemplateContentPrecondition) (bool, error) {
	if cfg == nil {
		return false, nil
	}
	uid, err := parseUUID(id)
	if err != nil {
		return false, err
	}
	pg := s.client.Driver().Dialect() == dialect.Postgres
	var rawUpdated string
	if !pg {
		var found bool
		rawUpdated, found, err = rawStoredText(ctx, s.client.Driver(), enttemplate.Table, enttemplate.FieldID, enttemplate.FieldUpdated, uid)
		if err != nil {
			return false, err
		}
		if !found {
			return false, nil
		}
	}
	current, err := s.client.Template.Get(ctx, uid)
	if err != nil {
		if ent.IsNotFound(err) {
			return false, nil
		}
		return false, mapError(err)
	}

	hashMatches := enttemplate.ContentHashEQ(expected.ContentHash)
	if expected.ContentHash == "" {
		hashMatches = enttemplate.Or(enttemplate.ContentHashEQ(""), enttemplate.ContentHashIsNil())
	}
	layoutMatches := enttemplate.LayoutEQ(expected.Layout)
	if expected.Layout == "" {
		layoutMatches = enttemplate.Or(enttemplate.LayoutEQ(""), enttemplate.LayoutIsNil())
	}
	noSnapshot := enttemplate.Or(enttemplate.AgentConfigEQ(""), enttemplate.AgentConfigIsNil())
	unchanged := enttemplate.UpdatedEQ(current.Updated)
	if !pg {
		unchanged = predicate.Template(storedTextEQ(enttemplate.FieldUpdated, rawUpdated))
	}

	n, err := s.client.Template.Update().
		Where(enttemplate.IDEQ(uid), hashMatches, layoutMatches, noSnapshot, unchanged).
		SetAgentConfig(marshalAgentConfig(cfg)).
		SetUpdated(current.Updated).
		Save(ctx)
	if err != nil {
		return false, mapError(err)
	}
	return n > 0, nil
}

// DeleteTemplate removes a template by ID.
func (s *TemplateStore) DeleteTemplate(ctx context.Context, id string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	if err := s.client.Template.DeleteOneID(uid).Exec(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// DeleteTemplatesByScope removes all templates for a given scope, returning the
// number of deleted records.
func (s *TemplateStore) DeleteTemplatesByScope(ctx context.Context, scope, scopeID string) (int, error) {
	n, err := s.client.Template.Delete().
		Where(
			enttemplate.ScopeEQ(scope),
			enttemplate.ScopeIDEQ(scopeID),
		).
		Exec(ctx)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// ListTemplates returns templates matching the filter criteria.
func (s *TemplateStore) ListTemplates(ctx context.Context, filter store.TemplateFilter, opts store.ListOptions) (*store.ListResult[store.Template], error) {
	query := s.client.Template.Query()

	if filter.Name != "" {
		query.Where(enttemplate.Or(
			enttemplate.NameEQ(filter.Name),
			enttemplate.SlugEQ(filter.Name),
		))
	}
	if filter.Scope != "" {
		query.Where(enttemplate.ScopeEQ(filter.Scope))
	}
	switch {
	case filter.ScopeID != "":
		query.Where(enttemplate.Or(
			enttemplate.ScopeIDEQ(filter.ScopeID),
			enttemplate.ProjectIDEQ(filter.ScopeID),
		))
	case filter.ProjectID != "" && filter.Scope == "":
		// Project-without-scope: return global + project + user-scoped templates.
		scopePredicates := []predicate.Template{
			enttemplate.ScopeEQ(store.TemplateScopeGlobal),
			enttemplate.And(
				enttemplate.ScopeEQ(store.TemplateScopeProject),
				enttemplate.Or(
					enttemplate.ScopeIDEQ(filter.ProjectID),
					enttemplate.ProjectIDEQ(filter.ProjectID),
				),
			),
		}
		// Include user-scoped templates when UserID is provided.
		if filter.UserID != "" {
			scopePredicates = append(scopePredicates,
				enttemplate.And(
					enttemplate.ScopeEQ(store.TemplateScopeUser),
					enttemplate.ScopeIDEQ(filter.UserID),
				),
			)
		}
		query.Where(enttemplate.Or(scopePredicates...))
	case filter.ProjectID != "":
		query.Where(enttemplate.Or(
			enttemplate.ScopeIDEQ(filter.ProjectID),
			enttemplate.ProjectIDEQ(filter.ProjectID),
		))
	}
	if filter.ProjectIDs != nil {
		if len(filter.ProjectIDs) == 0 {
			// A non-nil empty set matches nothing (store.TemplateFilter).
			// No template ID is ever the nil UUID.
			query.Where(enttemplate.IDEQ(uuid.Nil))
		} else {
			query.Where(enttemplate.And(
				enttemplate.ScopeEQ(store.TemplateScopeProject),
				enttemplate.Or(
					enttemplate.ScopeIDIn(filter.ProjectIDs...),
					enttemplate.ProjectIDIn(filter.ProjectIDs...),
				),
			))
		}
	}
	if filter.Harness != "" {
		query.Where(enttemplate.HarnessEQ(filter.Harness))
	}
	if filter.OwnerID != "" {
		query.Where(enttemplate.OwnerIDEQ(filter.OwnerID))
	}
	if filter.Status != "" {
		query.Where(enttemplate.StatusEQ(enttemplate.Status(filter.Status)))
	}
	if filter.Search != "" {
		query.Where(enttemplate.Or(
			enttemplate.NameContainsFold(filter.Search),
			enttemplate.DescriptionContainsFold(filter.Search),
		))
	}
	if filter.StoragePath != "" {
		query.Where(enttemplate.StoragePathEQ(filter.StoragePath))
	}
	if filter.StoragePathPrefix != "" {
		query.Where(enttemplate.StoragePathHasPrefix(filter.StoragePathPrefix))
	}
	if pred := templateAccessScopePredicate(filter.AccessScope); pred != nil {
		query.Where(pred)
	}

	totalCount := 0
	if !opts.SkipTotalCount {
		var err error
		totalCount, err = query.Clone().Count(ctx)
		if err != nil {
			return nil, err
		}
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	if opts.Cursor != "" {
		cursorCreated, cursorID, err := decodeListCursor(opts.Cursor, opts.CursorBinding)
		if err != nil {
			return nil, fmt.Errorf("invalid cursor: %w", err)
		}
		query.Where(templateBeforeCursor(cursorCreated, cursorID))
	}

	rows, err := query.
		Order(enttemplate.ByCreated(entsql.OrderDesc()), enttemplate.ByID(entsql.OrderDesc())).
		Limit(limit + 1).
		All(ctx)
	if err != nil {
		return nil, err
	}

	items := make([]store.Template, 0, len(rows))
	for _, e := range rows {
		items = append(items, *entTemplateRowToStore(e))
	}

	result := &store.ListResult[store.Template]{TotalCount: totalCount}
	if len(items) > limit {
		result.Items = items[:limit]
		last := result.Items[len(result.Items)-1]
		result.NextCursor = encodeListCursor(last.Created, last.ID, opts.CursorBinding)
	} else {
		result.Items = items
	}
	return result, nil
}

// =============================================================================
// HarnessConfig operations
// =============================================================================

// entHarnessConfigToStore converts an Ent HarnessConfig entity to a
// store.HarnessConfig model.
func entHarnessConfigToStore(e *ent.HarnessConfig) *store.HarnessConfig {
	hc := &store.HarnessConfig{
		ID:                   e.ID.String(),
		Name:                 e.Name,
		Slug:                 e.Slug,
		DisplayName:          e.DisplayName,
		Description:          e.Description,
		Harness:              e.Harness,
		ContentHash:          e.ContentHash,
		Scope:                e.Scope,
		ScopeID:              e.ScopeID,
		StorageURI:           e.StorageURI,
		StorageBucket:        e.StorageBucket,
		StoragePath:          e.StoragePath,
		Layout:               e.Layout,
		SourceURL:            e.SourceURL,
		SourceCommit:         e.SourceCommit,
		Status:               string(e.Status),
		ImageStatus:          string(e.ImageStatus),
		ImageStatusCheckedAt: e.ImageStatusCheckedAt,
		BuiltImage:           e.BuiltImage,
		OwnerID:              e.OwnerID,
		CreatedBy:            e.CreatedBy,
		UpdatedBy:            e.UpdatedBy,
		Created:              e.Created,
		Updated:              e.Updated,
	}
	unmarshalJSONString(e.Config, &hc.Config)
	unmarshalJSONString(e.Files, &hc.Files)
	if e.ManagedBy != nil {
		hc.ManagedBy = *e.ManagedBy
	}
	if e.AppSlug != nil {
		hc.AppSlug = *e.AppSlug
	}
	if e.BadgeLogoPath != nil {
		hc.BadgeLogoPath = *e.BadgeLogoPath
	}
	if e.BadgeLogoDataURI != nil {
		hc.BadgeLogoDataURI = *e.BadgeLogoDataURI
	}
	return hc
}

// CreateHarnessConfig creates a new harness config record.
func (s *TemplateStore) CreateHarnessConfig(ctx context.Context, hc *store.HarnessConfig) error {
	if err := checkResourceName(hc.Name); err != nil {
		return err
	}
	uid, err := parseUUID(hc.ID)
	if err != nil {
		return err
	}

	now := time.Now()
	hc.Created = now
	hc.Updated = now

	if hc.Status == "" {
		hc.Status = store.HarnessConfigStatusActive
	}
	if hc.ImageStatus == "" {
		hc.ImageStatus = store.HarnessConfigImageStatusUnknown
	}

	create := s.client.HarnessConfig.Create().
		SetID(uid).
		SetName(hc.Name).
		SetSlug(hc.Slug).
		SetDisplayName(hc.DisplayName).
		SetDescription(hc.Description).
		SetHarness(hc.Harness).
		SetConfig(marshalJSONString(hc.Config)).
		SetContentHash(hc.ContentHash).
		SetScope(hc.Scope).
		SetScopeID(hc.ScopeID).
		SetStorageURI(hc.StorageURI).
		SetStorageBucket(hc.StorageBucket).
		SetStoragePath(hc.StoragePath).
		SetLayout(hc.Layout).
		SetFiles(marshalJSONString(hc.Files)).
		SetSourceURL(hc.SourceURL).
		SetSourceCommit(hc.SourceCommit).
		SetStatus(entharnessconfig.Status(hc.Status)).
		SetImageStatus(entharnessconfig.ImageStatus(hc.ImageStatus)).
		SetBuiltImage(hc.BuiltImage).
		SetOwnerID(hc.OwnerID).
		SetCreatedBy(hc.CreatedBy).
		SetUpdatedBy(hc.UpdatedBy).
		SetCreated(hc.Created).
		SetUpdated(hc.Updated)
	if hc.ManagedBy != "" {
		create.SetManagedBy(hc.ManagedBy)
	}
	if hc.AppSlug != "" {
		create.SetAppSlug(hc.AppSlug)
	}
	if hc.BadgeLogoPath != "" {
		create.SetBadgeLogoPath(hc.BadgeLogoPath)
	}
	if hc.BadgeLogoDataURI != "" {
		create.SetBadgeLogoDataURI(hc.BadgeLogoDataURI)
	}

	if _, err := create.Save(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// GetHarnessConfig retrieves a harness config by ID.
func (s *TemplateStore) GetHarnessConfig(ctx context.Context, id string) (*store.HarnessConfig, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}
	e, err := s.client.HarnessConfig.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entHarnessConfigToStore(e), nil
}

// GetHarnessConfigBySlug retrieves a harness config by its slug and scope.
func (s *TemplateStore) GetHarnessConfigBySlug(ctx context.Context, slug, scope, scopeID string) (*store.HarnessConfig, error) {
	query := s.client.HarnessConfig.Query().
		Where(
			entharnessconfig.SlugEQ(slug),
			entharnessconfig.ScopeEQ(scope),
		)
	if scopeID != "" {
		query.Where(entharnessconfig.ScopeIDEQ(scopeID))
	}

	e, err := query.First(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entHarnessConfigToStore(e), nil
}

// UpdateHarnessConfig updates an existing harness config's metadata. It
// leaves the content columns (files, content_hash, harness, config, status,
// source_url, source_commit) and the storage columns (layout, storage_path,
// storage_bucket, storage_uri) alone, and never writes built_image,
// image_status or image_status_checked_at; see
// store.HarnessConfigStore.UpdateHarnessConfig.
func (s *TemplateStore) UpdateHarnessConfig(ctx context.Context, hc *store.HarnessConfig) error {
	if err := checkResourceName(hc.Name); err != nil {
		return err
	}
	uid, err := parseUUID(hc.ID)
	if err != nil {
		return err
	}

	hc.Updated = time.Now()

	_, err = s.client.HarnessConfig.UpdateOneID(uid).
		SetName(hc.Name).
		SetSlug(hc.Slug).
		SetDisplayName(hc.DisplayName).
		SetDescription(hc.Description).
		SetScope(hc.Scope).
		SetScopeID(hc.ScopeID).
		SetOwnerID(hc.OwnerID).
		SetUpdatedBy(hc.UpdatedBy).
		SetUpdated(hc.Updated).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}
	return nil
}

// UpdateHarnessConfigContent writes the content columns of hc only if the
// stored row still has the expected content hash, layout and storage path.
// It is one conditional UPDATE (UPDATE ... WHERE id = ? AND content_hash = ?
// AND layout = ? AND storage_path = ?), so two concurrent commits that read
// the same row cannot both succeed, and a commit that read the row before it
// moved (a layout migration or a storage migration) cannot write the old
// location back (ptone/scion#4219).
func (s *TemplateStore) UpdateHarnessConfigContent(ctx context.Context, hc *store.HarnessConfig, expected store.HarnessConfigContentPrecondition) error {
	uid, err := parseUUID(hc.ID)
	if err != nil {
		return err
	}

	updated := time.Now()

	hashMatches := entharnessconfig.ContentHashEQ(expected.ContentHash)
	if expected.ContentHash == "" {
		hashMatches = entharnessconfig.Or(entharnessconfig.ContentHashEQ(""), entharnessconfig.ContentHashIsNil())
	}
	layoutMatches := entharnessconfig.LayoutEQ(expected.Layout)
	if expected.Layout == "" {
		layoutMatches = entharnessconfig.Or(entharnessconfig.LayoutEQ(""), entharnessconfig.LayoutIsNil())
	}
	pathMatches := entharnessconfig.StoragePathEQ(expected.StoragePath)
	if expected.StoragePath == "" {
		pathMatches = entharnessconfig.Or(entharnessconfig.StoragePathEQ(""), entharnessconfig.StoragePathIsNil())
	}

	// Only the columns a commit owns are written: the files, what is
	// derived from them, where they are stored, the lifecycle status and the
	// import provenance. Metadata (name, slug, display name, description,
	// scope, owner, image status) belongs to UpdateHarnessConfig and
	// built_image to UpdateHarnessConfigBuiltImage, so a commit computed
	// from an older read cannot revert either.
	update := s.client.HarnessConfig.Update().
		Where(entharnessconfig.IDEQ(uid), hashMatches, layoutMatches, pathMatches).
		SetHarness(hc.Harness).
		SetConfig(marshalJSONString(hc.Config)).
		SetContentHash(hc.ContentHash).
		SetStorageURI(hc.StorageURI).
		SetStorageBucket(hc.StorageBucket).
		SetStoragePath(hc.StoragePath).
		SetLayout(hc.Layout).
		SetFiles(marshalJSONString(hc.Files)).
		SetSourceURL(hc.SourceURL).
		SetSourceCommit(hc.SourceCommit).
		SetStatus(entharnessconfig.Status(hc.Status)).
		SetUpdatedBy(hc.UpdatedBy).
		SetUpdated(updated)
	if hc.BadgeLogoPath != "" {
		update.SetBadgeLogoPath(hc.BadgeLogoPath)
	} else {
		update.ClearBadgeLogoPath()
	}
	if hc.BadgeLogoDataURI != "" {
		update.SetBadgeLogoDataURI(hc.BadgeLogoDataURI)
	} else {
		update.ClearBadgeLogoDataURI()
	}
	n, err := update.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if n == 0 {
		exists, err := s.client.HarnessConfig.Query().Where(entharnessconfig.IDEQ(uid)).Exist(ctx)
		if err != nil {
			return mapError(err)
		}
		if !exists {
			return store.ErrNotFound
		}
		return store.ErrHarnessConfigConflict
	}
	hc.Updated = updated
	return nil
}

// UpdateHarnessConfigBuiltImage writes only the built_image column of
// harness-config id and keeps updated at its stored value.
func (s *TemplateStore) UpdateHarnessConfigBuiltImage(ctx context.Context, id, image string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	existing, err := s.client.HarnessConfig.Get(ctx, uid)
	if err != nil {
		return mapError(err)
	}
	_, err = s.client.HarnessConfig.UpdateOneID(uid).
		SetBuiltImage(image).
		SetUpdated(existing.Updated).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}
	return nil
}

// UpdateHarnessConfigImageStatus updates only the image_status and
// image_status_checked_at columns for a harness config.
func (s *TemplateStore) UpdateHarnessConfigImageStatus(ctx context.Context, id, status string, checkedAt time.Time) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	existing, err := s.client.HarnessConfig.Get(ctx, uid)
	if err != nil {
		return mapError(err)
	}
	_, err = s.client.HarnessConfig.UpdateOneID(uid).
		SetImageStatus(entharnessconfig.ImageStatus(status)).
		SetImageStatusCheckedAt(checkedAt).
		SetUpdated(existing.Updated).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}
	return nil
}

// DeleteHarnessConfig removes a harness config by ID.
func (s *TemplateStore) DeleteHarnessConfig(ctx context.Context, id string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return err
	}
	if err := s.client.HarnessConfig.DeleteOneID(uid).Exec(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// DeleteHarnessConfigsByScope removes all harness configs for a given scope,
// returning the number of deleted records.
func (s *TemplateStore) DeleteHarnessConfigsByScope(ctx context.Context, scope, scopeID string) (int, error) {
	n, err := s.client.HarnessConfig.Delete().
		Where(
			entharnessconfig.ScopeEQ(scope),
			entharnessconfig.ScopeIDEQ(scopeID),
		).
		Exec(ctx)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// ListHarnessConfigs returns harness configs matching the filter criteria.
func (s *TemplateStore) ListHarnessConfigs(ctx context.Context, filter store.HarnessConfigFilter, opts store.ListOptions) (*store.ListResult[store.HarnessConfig], error) {
	query := s.client.HarnessConfig.Query()

	if filter.Name != "" {
		query.Where(entharnessconfig.Or(
			entharnessconfig.NameEQ(filter.Name),
			entharnessconfig.SlugEQ(filter.Name),
		))
	}
	if filter.Scope != "" {
		query.Where(entharnessconfig.ScopeEQ(filter.Scope))
	}
	switch {
	case filter.ScopeID != "":
		query.Where(entharnessconfig.ScopeIDEQ(filter.ScopeID))
	case filter.ProjectID != "" && filter.Scope == store.HarnessConfigScopeProject:
		query.Where(entharnessconfig.ScopeIDEQ(filter.ProjectID))
	case filter.ProjectID != "" && filter.Scope == "":
		// Project-without-scope: return global plus this project's configs.
		query.Where(entharnessconfig.Or(
			entharnessconfig.ScopeEQ(store.HarnessConfigScopeGlobal),
			entharnessconfig.And(
				entharnessconfig.ScopeEQ(store.HarnessConfigScopeProject),
				entharnessconfig.ScopeIDEQ(filter.ProjectID),
			),
		))
	}
	if filter.Harness != "" {
		query.Where(entharnessconfig.HarnessEQ(filter.Harness))
	}
	if filter.OwnerID != "" {
		query.Where(entharnessconfig.OwnerIDEQ(filter.OwnerID))
	}
	if filter.Status != "" {
		query.Where(entharnessconfig.StatusEQ(entharnessconfig.Status(filter.Status)))
	}
	if filter.ImageStatus != "" {
		query.Where(entharnessconfig.ImageStatusEQ(entharnessconfig.ImageStatus(filter.ImageStatus)))
	}
	if filter.Search != "" {
		query.Where(entharnessconfig.Or(
			entharnessconfig.NameContainsFold(filter.Search),
			entharnessconfig.DescriptionContainsFold(filter.Search),
		))
	}
	if filter.StoragePath != "" {
		query.Where(entharnessconfig.StoragePathEQ(filter.StoragePath))
	}
	if filter.StoragePathPrefix != "" {
		query.Where(entharnessconfig.StoragePathHasPrefix(filter.StoragePathPrefix))
	}
	if pred := harnessConfigAccessScopePredicate(filter.AccessScope); pred != nil {
		query.Where(pred)
	}

	totalCount := 0
	if !opts.SkipTotalCount {
		var err error
		totalCount, err = query.Clone().Count(ctx)
		if err != nil {
			return nil, err
		}
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	if opts.Cursor != "" {
		cursorCreated, cursorID, err := decodeListCursor(opts.Cursor, opts.CursorBinding)
		if err != nil {
			return nil, fmt.Errorf("invalid cursor: %w", err)
		}
		query.Where(harnessConfigBeforeCursor(cursorCreated, cursorID))
	}

	rows, err := query.
		Order(entharnessconfig.ByCreated(entsql.OrderDesc()), entharnessconfig.ByID(entsql.OrderDesc())).
		Limit(limit + 1).
		All(ctx)
	if err != nil {
		return nil, err
	}

	items := make([]store.HarnessConfig, 0, len(rows))
	for _, e := range rows {
		items = append(items, *entHarnessConfigToStore(e))
	}

	result := &store.ListResult[store.HarnessConfig]{TotalCount: totalCount}
	if len(items) > limit {
		result.Items = items[:limit]
		last := result.Items[len(result.Items)-1]
		result.NextCursor = encodeListCursor(last.Created, last.ID, opts.CursorBinding)
	} else {
		result.Items = items
	}
	return result, nil
}

func templateBeforeCursor(cursorCreated time.Time, cursorID uuid.UUID) predicate.Template {
	return keysetBeforeCursor(enttemplate.FieldCreated, enttemplate.FieldID, cursorCreated, cursorID)
}

func harnessConfigBeforeCursor(cursorCreated time.Time, cursorID uuid.UUID) predicate.HarnessConfig {
	return keysetBeforeCursor(entharnessconfig.FieldCreated, entharnessconfig.FieldID, cursorCreated, cursorID)
}

// templateAccessScopePredicate translates a store.CatalogAccessScope into an
// Ent predicate matching only the templates visible to the caller, applied
// before COUNT and LIMIT (ptone/scion#1965). A nil scope returns nil
// (unrestricted). A non-nil empty scope returns an impossible predicate
// (fail-closed).
func templateAccessScopePredicate(scope *store.CatalogAccessScope) predicate.Template {
	if scope == nil {
		return nil
	}
	if scope.AllExceptProjects {
		if len(scope.ExcludedProjectIDs) == 0 {
			return nil
		}
		return enttemplate.Or(
			enttemplate.ScopeNEQ(store.TemplateScopeProject),
			enttemplate.ScopeIDIsNil(),
			enttemplate.ScopeIDNotIn(scope.ExcludedProjectIDs...),
		)
	}

	var terms []predicate.Template
	if scope.IncludeHubScope {
		terms = append(terms, enttemplate.ScopeEQ(store.TemplateScopeGlobal))
	}
	if scope.CallerID != "" {
		terms = append(terms, enttemplate.And(
			enttemplate.ScopeEQ(store.TemplateScopeUser),
			enttemplate.OwnerIDEQ(scope.CallerID),
		))
	}
	if len(scope.ProjectIDs) > 0 {
		terms = append(terms, enttemplate.And(
			enttemplate.ScopeEQ(store.TemplateScopeProject),
			enttemplate.ScopeIDIn(scope.ProjectIDs...),
		))
	}

	if len(terms) == 0 {
		return enttemplate.IDEQ(uuid.Nil)
	}
	return enttemplate.Or(terms...)
}

// harnessConfigAccessScopePredicate translates a store.CatalogAccessScope into
// an Ent predicate matching only the harness configs visible to the caller,
// applied before COUNT and LIMIT (ptone/scion#1965).
func harnessConfigAccessScopePredicate(scope *store.CatalogAccessScope) predicate.HarnessConfig {
	if scope == nil {
		return nil
	}
	if scope.AllExceptProjects {
		if len(scope.ExcludedProjectIDs) == 0 {
			return nil
		}
		return entharnessconfig.Or(
			entharnessconfig.ScopeNEQ(store.HarnessConfigScopeProject),
			entharnessconfig.ScopeIDIsNil(),
			entharnessconfig.ScopeIDNotIn(scope.ExcludedProjectIDs...),
		)
	}

	var terms []predicate.HarnessConfig
	if scope.IncludeHubScope {
		terms = append(terms, entharnessconfig.ScopeEQ(store.HarnessConfigScopeGlobal))
	}
	if scope.CallerID != "" {
		terms = append(terms, entharnessconfig.And(
			entharnessconfig.ScopeEQ(store.HarnessConfigScopeUser),
			entharnessconfig.OwnerIDEQ(scope.CallerID),
		))
	}
	if len(scope.ProjectIDs) > 0 {
		terms = append(terms, entharnessconfig.And(
			entharnessconfig.ScopeEQ(store.HarnessConfigScopeProject),
			entharnessconfig.ScopeIDIn(scope.ProjectIDs...),
		))
	}

	if len(terms) == 0 {
		return entharnessconfig.IDEQ(uuid.Nil)
	}
	return entharnessconfig.Or(terms...)
}

func keysetBeforeCursor(createdField, idField string, cursorCreated time.Time, cursorID uuid.UUID) func(*entsql.Selector) {
	return func(s *entsql.Selector) {
		created := s.C(createdField)
		s.Where(entsql.P(func(b *entsql.Builder) {
			b.WriteString("((").WriteString(created).WriteString(" < ").Arg(cursorCreated).
				WriteString(" AND ").WriteString(s.C(idField)).WriteString(" != ").Arg(cursorID).WriteString(")").
				WriteString(" OR (").WriteString(created).WriteString(" = ").Arg(cursorCreated).
				WriteString(" AND ").WriteString(s.C(idField)).WriteString(" < ").Arg(cursorID).WriteString("))")
		}))
	}
}
