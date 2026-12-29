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
	"fmt"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	abp "github.com/GoogleCloudPlatform/scion/pkg/ent/artifactbuildpackversion"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/project"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// artifactBuildPackMetaColumns is the explicit non-blob column projection used
// by every metadata, collision, retirement, and list query so archive_bytes
// (up to 8 MiB) is never hydrated outside explicit download/export queries.
var artifactBuildPackMetaColumns = []string{
	abp.FieldID,
	abp.FieldScopeKey,
	abp.FieldProjectID,
	abp.FieldPackID,
	abp.FieldVersion,
	abp.FieldTitle,
	abp.FieldKind,
	abp.FieldEntry,
	abp.FieldDigest,
	abp.FieldCanonicalDescriptor,
	abp.FieldInstalledBy,
	abp.FieldInstalledAt,
	abp.FieldRetiredAt,
}

// ArtifactBuildPackStore implements store.ArtifactBuildPackStore using Ent ORM.
type ArtifactBuildPackStore struct {
	client *ent.Client
}

// NewArtifactBuildPackStore creates a new Ent-backed ArtifactBuildPackStore.
func NewArtifactBuildPackStore(client *ent.Client) *ArtifactBuildPackStore {
	return &ArtifactBuildPackStore{client: client}
}

var _ store.ArtifactBuildPackStore = (*ArtifactBuildPackStore)(nil)

func validateScopeConsistency(scopeKey string, projectID *uuid.UUID) (string, string, error) {
	if scopeKey == store.ArtifactBuildPackScopeHub {
		if projectID != nil {
			return "", "", fmt.Errorf("%w: hub scope_key cannot have non-nil project_id", store.ErrInvalidInput)
		}
		return "hub", "", nil
	}
	if !strings.HasPrefix(scopeKey, store.ArtifactBuildPackScopeProjectPrefix) {
		return "", "", fmt.Errorf("%w: invalid scope_key %q", store.ErrInvalidInput, scopeKey)
	}
	rawID := strings.TrimPrefix(scopeKey, store.ArtifactBuildPackScopeProjectPrefix)
	uid, err := uuid.Parse(rawID)
	if err != nil {
		return "", "", fmt.Errorf("%w: invalid project UUID in scope_key %q", store.ErrInvalidInput, scopeKey)
	}
	if projectID == nil || *projectID != uid {
		return "", "", fmt.Errorf("%w: project_id must match scope_key %q", store.ErrInvalidInput, scopeKey)
	}
	return "project", uid.String(), nil
}

func entArtifactBuildPackToStore(row *ent.ArtifactBuildPackVersion, includeBytes bool) (*store.ArtifactBuildPackVersion, error) {
	scope, projID, err := validateScopeConsistency(row.ScopeKey, row.ProjectID)
	if err != nil {
		return nil, err
	}
	out := &store.ArtifactBuildPackVersion{
		ID:                  row.ID.String(),
		ScopeKey:            row.ScopeKey,
		Scope:               scope,
		ProjectID:           projID,
		PackID:              row.PackID,
		Version:             row.Version,
		Title:               row.Title,
		Kind:                row.Kind,
		Entry:               row.Entry,
		Digest:              row.Digest,
		CanonicalDescriptor: row.CanonicalDescriptor,
		InstalledBy:         row.InstalledBy,
		InstalledAt:         row.InstalledAt.UTC(),
	}
	if row.RetiredAt != nil {
		t := row.RetiredAt.UTC()
		out.RetiredAt = &t
	}
	if includeBytes && len(row.ArchiveBytes) > 0 {
		out.ArchiveBytes = append([]byte(nil), row.ArchiveBytes...)
	}
	return out, nil
}

// ListArtifactBuildPacks lists non-blob metadata for a single scope.
func (s *ArtifactBuildPackStore) ListArtifactBuildPacks(ctx context.Context, scopeKey string, includeRetired bool) ([]*store.ArtifactBuildPackVersion, error) {
	q := s.client.ArtifactBuildPackVersion.Query().
		Where(abp.ScopeKeyEQ(scopeKey))
	if !includeRetired {
		q = q.Where(abp.RetiredAtIsNil())
	}
	rows, err := q.
		Select(artifactBuildPackMetaColumns...).
		Order(
			abp.ByPackID(sql.OrderAsc()),
			abp.ByInstalledAt(sql.OrderDesc()),
			abp.ByID(sql.OrderAsc()),
		).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.ArtifactBuildPackVersion, 0, len(rows))
	for _, row := range rows {
		item, err := entArtifactBuildPackToStore(row, false)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}

// ListActiveArtifactBuildPacksForProject lists active non-blob metadata across
// both Hub-wide and the given project's private catalog.
func (s *ArtifactBuildPackStore) ListActiveArtifactBuildPacksForProject(ctx context.Context, projectID string) ([]*store.ArtifactBuildPackVersion, error) {
	projectScopeKey, err := store.ArtifactBuildPackScopeKey(projectID)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", store.ErrInvalidInput, err)
	}
	rows, err := s.client.ArtifactBuildPackVersion.Query().
		Where(
			abp.ScopeKeyIn(store.ArtifactBuildPackScopeHub, projectScopeKey),
			abp.RetiredAtIsNil(),
		).
		Select(artifactBuildPackMetaColumns...).
		Order(
			abp.ByScopeKey(sql.OrderAsc()),
			abp.ByPackID(sql.OrderAsc()),
			abp.ByID(sql.OrderAsc()),
		).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.ArtifactBuildPackVersion, 0, len(rows))
	for _, row := range rows {
		item, err := entArtifactBuildPackToStore(row, false)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}

// GetArtifactBuildPackMeta returns non-blob metadata for (scopeKey, packID, version).
func (s *ArtifactBuildPackStore) GetArtifactBuildPackMeta(ctx context.Context, scopeKey, packID, version string) (*store.ArtifactBuildPackVersion, error) {
	return getArtifactBuildPackMetaWithClient(ctx, s.client, scopeKey, packID, version)
}

func getArtifactBuildPackMetaWithClient(ctx context.Context, client *ent.Client, scopeKey, packID, version string) (*store.ArtifactBuildPackVersion, error) {
	row, err := client.ArtifactBuildPackVersion.Query().
		Where(
			abp.ScopeKeyEQ(scopeKey),
			abp.PackIDEQ(packID),
			abp.VersionEQ(version),
		).
		Select(artifactBuildPackMetaColumns...).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entArtifactBuildPackToStore(row, false)
}

// GetArtifactBuildPackDownload loads metadata and archive_bytes in a single
// query. When activeOnly is true, retired rows return store.ErrNotFound.
func (s *ArtifactBuildPackStore) GetArtifactBuildPackDownload(ctx context.Context, scopeKey, packID, version string, activeOnly bool) (*store.ArtifactBuildPackVersion, error) {
	q := s.client.ArtifactBuildPackVersion.Query().
		Where(
			abp.ScopeKeyEQ(scopeKey),
			abp.PackIDEQ(packID),
			abp.VersionEQ(version),
		)
	if activeOnly {
		q = q.Where(abp.RetiredAtIsNil())
	}
	row, err := q.Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entArtifactBuildPackToStore(row, true)
}

func lockLiveProjectRow(ctx context.Context, client *ent.Client, projectUID uuid.UUID) error {
	q := client.Project.Query().Where(project.IDEQ(projectUID))
	if client.Driver().Dialect() == dialect.Postgres {
		q = q.ForUpdate()
	}
	exists, err := q.Exist(ctx)
	if err != nil {
		return mapError(err)
	}
	if !exists {
		return store.ErrNotFound
	}
	return nil
}

// InstallArtifactBuildPack atomically inserts a build-pack version, locking
// the live project row first for project-private installs. On unique conflict,
// it rereads the winning row (non-blob) and applies the digest/retirement rules.
func (s *ArtifactBuildPackStore) InstallArtifactBuildPack(ctx context.Context, pack *store.ArtifactBuildPackVersion) (bool, *store.ArtifactBuildPackVersion, error) {
	if pack == nil {
		return false, nil, fmt.Errorf("%w: pack is nil", store.ErrInvalidInput)
	}
	if len(pack.ArchiveBytes) == 0 || len(pack.ArchiveBytes) > store.MaxArtifactBuildPackArchiveBytes {
		return false, nil, fmt.Errorf("%w: archive_bytes must be 1..%d bytes", store.ErrInvalidInput, store.MaxArtifactBuildPackArchiveBytes)
	}

	var projUID *uuid.UUID
	if pack.ProjectID != "" {
		uid, err := uuid.Parse(pack.ProjectID)
		if err != nil {
			return false, nil, fmt.Errorf("%w: invalid project_id: %v", store.ErrInvalidInput, err)
		}
		projUID = &uid
	}
	if _, _, err := validateScopeConsistency(pack.ScopeKey, projUID); err != nil {
		return false, nil, err
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return false, nil, mapError(err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	if projUID != nil {
		if err := lockLiveProjectRow(ctx, tx.Client(), *projUID); err != nil {
			return false, nil, err
		}
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	builder := tx.ArtifactBuildPackVersion.Create().
		SetScopeKey(pack.ScopeKey).
		SetNillableProjectID(projUID).
		SetPackID(pack.PackID).
		SetVersion(pack.Version).
		SetTitle(pack.Title).
		SetKind(pack.Kind).
		SetEntry(pack.Entry).
		SetDigest(pack.Digest).
		SetCanonicalDescriptor(pack.CanonicalDescriptor).
		SetArchiveBytes(pack.ArchiveBytes).
		SetInstalledBy(pack.InstalledBy).
		SetInstalledAt(now)
	if pack.ID != "" {
		uid, err := parseUUID(pack.ID)
		if err != nil {
			return false, nil, err
		}
		builder.SetID(uid)
	}

	row, err := builder.Save(ctx)
	if err != nil {
		if isUniqueViolation(err) {
			// Roll back failed insert transaction (required on Postgres after a
			// constraint error) and reread the winning row outside the failed tx.
			_ = tx.Rollback()
			committed = true
			winner, rerr := getArtifactBuildPackMetaWithClient(ctx, s.client, pack.ScopeKey, pack.PackID, pack.Version)
			if rerr != nil {
				return false, nil, rerr
			}
			if winner.RetiredAt != nil {
				return false, winner, store.ErrArtifactBuildPackVersionRetired
			}
			if winner.Digest == pack.Digest {
				return false, winner, nil
			}
			return false, winner, store.ErrArtifactBuildPackVersionConflict
		}
		return false, nil, mapError(err)
	}

	if err := tx.Commit(); err != nil {
		return false, nil, mapError(err)
	}
	committed = true

	res, err := entArtifactBuildPackToStore(row, false)
	if err != nil {
		return false, nil, err
	}
	return true, res, nil
}

// RetireArtifactBuildPack idempotently sets retired_at using a conditional
// update on (scope_key, pack_id, version, digest=expectedDigest, retired_at IS NULL).
// For project-private packs, it locks the live project row first.
func (s *ArtifactBuildPackStore) RetireArtifactBuildPack(ctx context.Context, scopeKey, packID, version, expectedDigest string) (*store.ArtifactBuildPackVersion, error) {
	var projUID *uuid.UUID
	if strings.HasPrefix(scopeKey, store.ArtifactBuildPackScopeProjectPrefix) {
		uid, err := uuid.Parse(strings.TrimPrefix(scopeKey, store.ArtifactBuildPackScopeProjectPrefix))
		if err != nil {
			return nil, fmt.Errorf("%w: invalid scope_key %q", store.ErrInvalidInput, scopeKey)
		}
		projUID = &uid
	} else if scopeKey != store.ArtifactBuildPackScopeHub {
		return nil, fmt.Errorf("%w: invalid scope_key %q", store.ErrInvalidInput, scopeKey)
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	if projUID != nil {
		if err := lockLiveProjectRow(ctx, tx.Client(), *projUID); err != nil {
			return nil, err
		}
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	n, err := tx.ArtifactBuildPackVersion.Update().
		Where(
			abp.ScopeKeyEQ(scopeKey),
			abp.PackIDEQ(packID),
			abp.VersionEQ(version),
			abp.DigestEQ(expectedDigest),
			abp.RetiredAtIsNil(),
		).
		SetRetiredAt(now).
		Save(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	meta, err := getArtifactBuildPackMetaWithClient(ctx, tx.Client(), scopeKey, packID, version)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		if meta.Digest != expectedDigest {
			return nil, store.ErrArtifactBuildPackPreconditionFailed
		}
		// Already retired with matching digest -> idempotent success.
	}

	if err := tx.Commit(); err != nil {
		return nil, mapError(err)
	}
	committed = true
	return meta, nil
}
