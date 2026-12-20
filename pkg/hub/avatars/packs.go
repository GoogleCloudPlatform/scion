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

package avatars

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	maxStagedPacks = 64
	stagedPackTTL  = 30 * time.Minute
)

// Sentinel errors returned by pack management operations.
var (
	ErrPackVersionConflict  = errors.New("avatar pack version already installed with different content")
	ErrStagedPackNotFound   = errors.New("staged avatar pack not found or expired")
	ErrBuiltinPackReadOnly  = errors.New("built-in avatar pack cannot be deleted")
	ErrPackStoreUnavailable = errors.New("avatar pack store is not configured")
)

type stagedPack struct {
	ID          string
	Manifest    *api.AvatarPackManifest
	Canonical   []byte
	ContentHash string
	CreatedBy   string
	CreatedAt   time.Time
}

// StageResult is the structured validation and preview report returned by
// StagePack without mutating the active catalog or persistent storage.
type StageResult struct {
	Valid       bool                    `json:"valid"`
	StageID     string                  `json:"stageId,omitempty"`
	ContentHash string                  `json:"contentHash,omitempty"`
	Duplicate   bool                    `json:"duplicate,omitempty"`
	Conflict    bool                    `json:"conflict,omitempty"`
	Manifest    *api.AvatarPackManifest `json:"manifest,omitempty"`
	Errors      []ValidationIssue       `json:"errors,omitempty"`
}

// InstallResult describes the outcome of atomically installing a staged pack.
type InstallResult struct {
	Pack       PackEntry `json:"pack"`
	Idempotent bool      `json:"idempotent"`
}

// ExportResult holds a portable versioned pack manifest bundle ready for export
// and import into another Hub.
type ExportResult struct {
	PackID         string                  `json:"packId"`
	ContentVersion string                  `json:"contentVersion"`
	Filename       string                  `json:"filename"`
	ContentHash    string                  `json:"contentHash"`
	CanonicalJSON  []byte                  `json:"-"`
	Manifest       *api.AvatarPackManifest `json:"manifest"`
}

// StagePack validates raw manifest JSON, checks against the installed catalog
// for exact duplicates or version conflicts, and stages valid payloads in
// memory for preview before explicit installation. Never mutates the active
// catalog or DB.
func (s *Service) StagePack(ctx context.Context, raw []byte, createdBy string) (*StageResult, error) {
	m, canonical, hash, issues := ParseAndValidateManifest(raw, ValidateManifestOptions{})
	if len(issues) > 0 || m == nil {
		return &StageResult{
			Valid:  false,
			Errors: issues,
		}, nil
	}

	cat := s.liveCatalog(ctx)
	duplicate := false
	conflict := false
	if existing, ok := cat.GetPack(m.PackID, m.ContentVersion); ok {
		if existing.ContentHash == hash {
			duplicate = true
		} else {
			conflict = true
		}
	}
	if conflict {
		return &StageResult{
			Valid:       false,
			ContentHash: hash,
			Conflict:    true,
			Manifest:    m,
			Errors: []ValidationIssue{{
				Path:    "content_version",
				Code:    "version_conflict",
				Message: fmt.Sprintf("pack %q version %q is already installed with different content", m.PackID, m.ContentVersion),
			}},
		}, nil
	}

	stageID := uuid.NewString()
	now := time.Now().UTC()

	s.mu.Lock()
	if s.staged == nil {
		s.staged = make(map[string]*stagedPack)
	}
	// Evict expired entries and enforce bounded staging cache size.
	for k, v := range s.staged {
		if now.Sub(v.CreatedAt) > stagedPackTTL {
			delete(s.staged, k)
		}
	}
	for len(s.staged) >= maxStagedPacks {
		var oldestKey string
		var oldestTime time.Time
		for k, v := range s.staged {
			if oldestKey == "" || v.CreatedAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.CreatedAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(s.staged, oldestKey)
	}
	s.staged[stageID] = &stagedPack{
		ID:          stageID,
		Manifest:    m,
		Canonical:   canonical,
		ContentHash: hash,
		CreatedBy:   createdBy,
		CreatedAt:   now,
	}
	s.mu.Unlock()

	return &StageResult{
		Valid:       true,
		StageID:     stageID,
		ContentHash: hash,
		Duplicate:   duplicate,
		Manifest:    m,
	}, nil
}

// InstallStagedPack atomically installs a previously staged pack into
// persistent storage and refreshes the Hub's live catalog. Duplicate imports
// with an identical (pack_id, content_version, content_hash) succeed
// idempotently; conflicting content returns ErrPackVersionConflict without
// mutating the installed catalog.
func (s *Service) InstallStagedPack(ctx context.Context, stageID, installedBy string) (*InstallResult, error) {
	if s == nil || s.packStore == nil {
		return nil, ErrPackStoreUnavailable
	}
	now := time.Now().UTC()

	s.mu.Lock()
	sp, ok := s.staged[stageID]
	if ok && now.Sub(sp.CreatedAt) > stagedPackTTL {
		delete(s.staged, stageID)
		ok = false
	}
	s.mu.Unlock()
	if !ok || sp == nil {
		return nil, ErrStagedPackNotFound
	}

	res, err := s.installValidatedManifest(ctx, sp.Manifest, sp.Canonical, sp.ContentHash, installedBy)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	delete(s.staged, stageID)
	s.mu.Unlock()
	return res, nil
}

func (s *Service) installValidatedManifest(ctx context.Context, m *api.AvatarPackManifest, canonical []byte, hash, installedBy string) (*InstallResult, error) {
	if s == nil || s.packStore == nil {
		return nil, ErrPackStoreUnavailable
	}
	kind := m.Kind
	if kind == "" {
		kind = api.AvatarPackKindFamily
	}
	row := &store.AvatarPack{
		PackID:         m.PackID,
		ContentVersion: m.ContentVersion,
		FormatVersion:  m.FormatVersion,
		Kind:           kind,
		DisplayName:    m.DisplayName,
		Author:         m.Author,
		License:        m.License,
		Description:    m.Description,
		ContentHash:    hash,
		ManifestJSON:   string(canonical),
		CreatedBy:      installedBy,
	}
	err := s.packStore.CreateAvatarPack(ctx, row)
	if err == nil {
		if refErr := s.RefreshCatalog(ctx); refErr != nil {
			return nil, refErr
		}
		entry := PackEntryFromManifest(m, canonical, hash, false)
		return &InstallResult{Pack: entry, Idempotent: false}, nil
	}
	if errors.Is(err, store.ErrAlreadyExists) {
		existing, getErr := s.packStore.GetAvatarPack(ctx, m.PackID, m.ContentVersion)
		if getErr != nil {
			return nil, getErr
		}
		if existing.ContentHash == hash {
			_ = s.RefreshCatalog(ctx)
			entry := PackEntryFromManifest(m, canonical, hash, false)
			return &InstallResult{Pack: entry, Idempotent: true}, nil
		}
		return nil, ErrPackVersionConflict
	}
	return nil, err
}

// ExportPack exports an installed pack (built-in family, imported family, or
// template-bundled portrait) as a portable versioned manifest JSON bundle.
func (s *Service) ExportPack(ctx context.Context, packID, version string) (*ExportResult, error) {
	cat := s.liveCatalog(ctx)
	entry, ok := cat.GetPack(packID, version)
	if !ok {
		return nil, store.ErrNotFound
	}
	canonical := entry.CanonicalJSON
	hash := entry.ContentHash
	if len(canonical) == 0 && entry.Manifest != nil {
		var err error
		canonical, hash, err = CanonicalizeManifest(entry.Manifest)
		if err != nil {
			return nil, err
		}
	}
	return &ExportResult{
		PackID:         entry.PackID,
		ContentVersion: entry.ContentVersion,
		Filename:       fmt.Sprintf("%s-%s.scion-avatar-pack.json", entry.PackID, entry.ContentVersion),
		ContentHash:    hash,
		CanonicalJSON:  canonical,
		Manifest:       entry.Manifest,
	}, nil
}

// DeletePack removes a specific installed custom pack version from persistent
// storage and refreshes the live catalog. Built-in packs cannot be deleted.
func (s *Service) DeletePack(ctx context.Context, packID, version string) error {
	if s == nil || s.packStore == nil {
		return ErrPackStoreUnavailable
	}
	if packID == PocketBotsFamilyID {
		return ErrBuiltinPackReadOnly
	}
	if err := s.packStore.DeleteAvatarPack(ctx, packID, version); err != nil {
		return err
	}
	return s.RefreshCatalog(ctx)
}

// ListInstalledPacks returns all installed packs (built-in and custom) from
// the live catalog.
func (s *Service) ListInstalledPacks(ctx context.Context) []PackEntry {
	return s.liveCatalog(ctx).AllPacks()
}
