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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// bootstrapImportHashesSection is the hub_settings section that records the
// content hash workstation bootstrap last imported for each global resource
// (ptone/scion#3131). On subsequent runs, bootstrap compares the existing hub
// row's content hash against this marker so warnBootstrapOverwrite fires only
// when the hub copy was edited since the last import (or when no marker exists
// yet), not on routine local-only changes.
//
// Like builtin_resources_seeded and migration_* marker rows, the section has
// no opsettings definition, so it is never surfaced as an operational setting.
const bootstrapImportHashesSection = "workstation_bootstrap_import_hashes"

const bootstrapImportHashesSchemaVersion = 1
const bootstrapImportHashesUpdatedBy = "bootstrap"
const bootstrapImportHashesMaxAttempts = 5

type bootstrapImportHashesDoc struct {
	SchemaVersion  int               `json:"schema_version"`
	HarnessConfigs map[string]string `json:"harness_configs,omitempty"`
	Templates      map[string]string `json:"templates,omitempty"`
}

// bootstrapImportHashes is an in-memory view of the workstation last-import
// hash markers. Updates are tracked so save can merge them onto the latest
// stored row via CAS.
type bootstrapImportHashes struct {
	rev     int64
	hashes  map[storage.ResourceKind]map[string]string
	updated map[storage.ResourceKind]map[string]string
	dirty   bool
	// failClosed is set when the stored marker row could not be loaded.
	// Get always reports no marker (so overwrite warnings stay conservative)
	// and save is a no-op so an unreadable row is never overwritten.
	failClosed bool
}

func newBootstrapImportHashes() *bootstrapImportHashes {
	return &bootstrapImportHashes{
		hashes:  map[storage.ResourceKind]map[string]string{},
		updated: map[storage.ResourceKind]map[string]string{},
	}
}

func newFailClosedBootstrapImportHashes() *bootstrapImportHashes {
	h := newBootstrapImportHashes()
	h.failClosed = true
	return h
}

func hashMapSet(m map[storage.ResourceKind]map[string]string, kind storage.ResourceKind, slug, hash string) {
	if m[kind] == nil {
		m[kind] = map[string]string{}
	}
	m[kind][slug] = hash
}

// Get returns the last-imported content hash recorded for (kind, slug), if any.
func (h *bootstrapImportHashes) Get(kind storage.ResourceKind, slug string) (string, bool) {
	if h == nil || h.failClosed {
		return "", false
	}
	v, ok := h.hashes[kind][slug]
	return v, ok
}

// Set records hash as the last-imported content hash for (kind, slug).
// It marks the map dirty only when the stored value changes.
func (h *bootstrapImportHashes) Set(kind storage.ResourceKind, slug, hash string) {
	if h == nil || h.failClosed || hash == "" {
		return
	}
	if cur, ok := h.hashes[kind][slug]; ok && cur == hash {
		return
	}
	hashMapSet(h.hashes, kind, slug, hash)
	hashMapSet(h.updated, kind, slug, hash)
	h.dirty = true
}

func decodeBootstrapImportHashes(row *store.HubSetting) (*bootstrapImportHashes, error) {
	h := newBootstrapImportHashes()
	if row == nil {
		return h, nil
	}
	h.rev = row.Revision
	var doc bootstrapImportHashesDoc
	if len(row.Value) > 0 {
		if err := json.Unmarshal(row.Value, &doc); err != nil {
			return nil, fmt.Errorf("decode %s: %w", bootstrapImportHashesSection, err)
		}
	}
	for slug, hash := range doc.HarnessConfigs {
		if hash != "" {
			hashMapSet(h.hashes, storage.ResourceKindHarnessConfig, slug, hash)
		}
	}
	for slug, hash := range doc.Templates {
		if hash != "" {
			hashMapSet(h.hashes, storage.ResourceKindTemplate, slug, hash)
		}
	}
	return h, nil
}

func (h *bootstrapImportHashes) encode() (json.RawMessage, error) {
	doc := bootstrapImportHashesDoc{
		SchemaVersion: bootstrapImportHashesSchemaVersion,
	}
	if len(h.hashes[storage.ResourceKindHarnessConfig]) > 0 {
		doc.HarnessConfigs = maps.Clone(h.hashes[storage.ResourceKindHarnessConfig])
	}
	if len(h.hashes[storage.ResourceKindTemplate]) > 0 {
		doc.Templates = maps.Clone(h.hashes[storage.ResourceKindTemplate])
	}
	return json.Marshal(doc)
}

func (s *Server) loadBootstrapImportHashes(ctx context.Context) (*bootstrapImportHashes, error) {
	row, err := s.store.GetHubSetting(ctx, bootstrapImportHashesSection)
	if errors.Is(err, store.ErrNotFound) {
		return newBootstrapImportHashes(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", bootstrapImportHashesSection, err)
	}
	return decodeBootstrapImportHashes(row)
}

func (s *Server) saveBootstrapImportHashes(ctx context.Context, h *bootstrapImportHashes) error {
	if h == nil || !h.dirty || h.failClosed {
		return nil
	}
	rev := h.rev
	current := h
	for attempt := 0; attempt < bootstrapImportHashesMaxAttempts; attempt++ {
		if attempt > 0 {
			fresh, err := s.loadBootstrapImportHashes(ctx)
			if err != nil {
				return err
			}
			for kind, entries := range h.updated {
				for slug, hash := range entries {
					hashMapSet(fresh.hashes, kind, slug, hash)
				}
			}
			current = fresh
			rev = fresh.rev
		}

		value, err := current.encode()
		if err != nil {
			return fmt.Errorf("encode %s: %w", bootstrapImportHashesSection, err)
		}
		row, err := s.store.UpsertHubSetting(ctx, bootstrapImportHashesSection, value,
			bootstrapImportHashesUpdatedBy, rev, "seeded")
		if errors.Is(err, store.ErrRevisionConflict) {
			continue
		}
		if err != nil {
			return fmt.Errorf("save %s: %w", bootstrapImportHashesSection, err)
		}
		if current != h {
			h.hashes = current.hashes
		}
		h.rev = row.Revision
		h.updated = map[storage.ResourceKind]map[string]string{}
		h.dirty = false
		return nil
	}
	return fmt.Errorf("save %s: too many revision conflicts", bootstrapImportHashesSection)
}

// shouldWarnBootstrapOverwrite reports whether replacing a hub resource whose
// pre-sync content hash was oldHash warrants an overwrite warning.
//
// When a last-import hash marker is present and equals oldHash, the hub copy
// is still identical to what workstation bootstrap last imported, so the sync
// reflects a local-only change and does not lose a hub-side edit. When no
// marker exists yet (for example, on an existing install upgraded to a binary
// that tracks import hashes, or when the marker row could not be loaded) or
// when oldHash differs from the last-imported hash, we warn conservatively.
func shouldWarnBootstrapOverwrite(oldHash, lastImportedHash string, hasMarker bool) bool {
	return !hasMarker || lastImportedHash == "" || oldHash != lastImportedHash
}
