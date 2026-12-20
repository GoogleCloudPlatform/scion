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
	"time"

	"entgo.io/ent/dialect/sql"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/avatarpack"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// AvatarPackStore implements store.AvatarPackStore using Ent ORM.
type AvatarPackStore struct {
	client *ent.Client
}

// NewAvatarPackStore creates a new Ent-backed AvatarPackStore.
func NewAvatarPackStore(client *ent.Client) *AvatarPackStore {
	return &AvatarPackStore{client: client}
}

var _ store.AvatarPackStore = (*AvatarPackStore)(nil)

func entAvatarPackToStore(row *ent.AvatarPack) *store.AvatarPack {
	return &store.AvatarPack{
		ID:             row.ID.String(),
		PackID:         row.PackID,
		ContentVersion: row.ContentVersion,
		FormatVersion:  row.FormatVersion,
		Kind:           row.Kind,
		DisplayName:    row.DisplayName,
		Author:         row.Author,
		License:        row.License,
		Description:    row.Description,
		ContentHash:    row.ContentHash,
		ManifestJSON:   row.ManifestJSON,
		CreatedBy:      row.CreatedBy,
		CreatedAt:      row.CreatedAt.UTC(),
		UpdatedAt:      row.UpdatedAt.UTC(),
	}
}

// ListAvatarPacks returns all installed avatar packs ordered deterministically
// by (pack_id ASC, created_at ASC, id ASC).
func (s *AvatarPackStore) ListAvatarPacks(ctx context.Context) ([]*store.AvatarPack, error) {
	rows, err := s.client.AvatarPack.Query().
		Order(
			avatarpack.ByPackID(sql.OrderAsc()),
			avatarpack.ByCreatedAt(sql.OrderAsc()),
			avatarpack.ByID(sql.OrderAsc()),
		).
		All(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]*store.AvatarPack, len(rows))
	for i, row := range rows {
		out[i] = entAvatarPackToStore(row)
	}
	return out, nil
}

// GetAvatarPack returns the installed pack for (packID, contentVersion), or
// store.ErrNotFound if absent.
func (s *AvatarPackStore) GetAvatarPack(ctx context.Context, packID, contentVersion string) (*store.AvatarPack, error) {
	row, err := s.client.AvatarPack.Query().
		Where(
			avatarpack.PackIDEQ(packID),
			avatarpack.ContentVersionEQ(contentVersion),
		).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entAvatarPackToStore(row), nil
}

// CreateAvatarPack atomically inserts a new installed avatar pack row.
// Returns store.ErrAlreadyExists when UNIQUE(pack_id, content_version) is violated.
func (s *AvatarPackStore) CreateAvatarPack(ctx context.Context, pack *store.AvatarPack) error {
	now := time.Now().UTC().Truncate(time.Microsecond)
	kind := pack.Kind
	if kind == "" {
		kind = "family"
	}
	fmtVer := pack.FormatVersion
	if fmtVer == 0 {
		fmtVer = 1
	}
	builder := s.client.AvatarPack.Create().
		SetPackID(pack.PackID).
		SetContentVersion(pack.ContentVersion).
		SetFormatVersion(fmtVer).
		SetKind(kind).
		SetDisplayName(pack.DisplayName).
		SetAuthor(pack.Author).
		SetLicense(pack.License).
		SetDescription(pack.Description).
		SetContentHash(pack.ContentHash).
		SetManifestJSON(pack.ManifestJSON).
		SetCreatedBy(pack.CreatedBy).
		SetCreatedAt(now).
		SetUpdatedAt(now)
	if pack.ID != "" {
		uid, err := parseUUID(pack.ID)
		if err != nil {
			return err
		}
		builder.SetID(uid)
	}
	row, err := builder.Save(ctx)
	if err != nil {
		if isUniqueViolation(err) {
			return store.ErrAlreadyExists
		}
		return mapError(err)
	}
	pack.ID = row.ID.String()
	pack.Kind = row.Kind
	pack.FormatVersion = row.FormatVersion
	pack.CreatedAt = row.CreatedAt.UTC()
	pack.UpdatedAt = row.UpdatedAt.UTC()
	return nil
}

// DeleteAvatarPack removes the installed pack for (packID, contentVersion).
// Returns store.ErrNotFound if no matching row exists.
func (s *AvatarPackStore) DeleteAvatarPack(ctx context.Context, packID, contentVersion string) error {
	n, err := s.client.AvatarPack.Delete().
		Where(
			avatarpack.PackIDEQ(packID),
			avatarpack.ContentVersionEQ(contentVersion),
		).
		Exec(ctx)
	if err != nil {
		return mapError(err)
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}
