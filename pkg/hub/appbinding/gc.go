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

package appbinding

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/appsnapshot"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// DefaultSnapshotGCGrace is the default grace period before an unrooted
	// application snapshot, manifest, blob, or M2 shared tree may be deleted
	// (design §4.7). Covers in-flight installs/upgrades and active signed URLs.
	DefaultSnapshotGCGrace = 24 * time.Hour

	// MinSnapshotGCGrace is the shortest grace period accepted by ClampGCGrace.
	MinSnapshotGCGrace = time.Hour

	// SnapshotGCInterval is how often the Hub runs the snapshot garbage collector.
	SnapshotGCInterval = time.Hour

	snapshotGCAgentPageSize = 500
)

// GCStore is the narrow store slice required by CollectGarbage.
type GCStore interface {
	store.AppSnapshotStore
	store.ProjectAppBindingStore
	ListAgents(ctx context.Context, filter store.AgentFilter, opts store.ListOptions) (*store.ListResult[store.Agent], error)
}

// SnapshotGCReport counts what one mark-and-sweep collection pass did.
type SnapshotGCReport struct {
	ScannedSnapshots   int `json:"scannedSnapshots"`
	RootedSnapshots    int `json:"rootedSnapshots"`
	KeptYoung          int `json:"keptYoung"`
	DeletedSnapshots   int `json:"deletedSnapshots"`
	DeletedManifests   int `json:"deletedManifests"`
	DeletedBlobs       int `json:"deletedBlobs"`
	DeletedSharedTrees int `json:"deletedSharedTrees"`
	Errors             int `json:"errors"`
}

// ClampGCGrace raises a grace period below MinSnapshotGCGrace to the minimum.
func ClampGCGrace(grace time.Duration) time.Duration {
	if grace <= 0 {
		return DefaultSnapshotGCGrace
	}
	if grace < MinSnapshotGCGrace {
		return MinSnapshotGCGrace
	}
	return grace
}

// CollectGarbage performs one mark-and-sweep pass over Hub application
// snapshots, manifests, blobs, and M2 shared-root trees (design §4.7):
//
//  1. Mark roots: every binding's digest and history[*].digest, plus
//     AppliedConfig.AppDigest of every non-deleted agent.
//  2. Sweep unrooted app_snapshots rows older than grace: delete the DB row,
//     its manifest object in Hub storage, and (when sharedRoot != "") its M2
//     shared-root tree.
//  3. Sweep unreferenced blobs: load manifests for all remaining snapshots to
//     collect live blob hashes; if any kept manifest fails to load, abort the
//     blob sweep safely. Delete blobs not in the live set whose age >= grace.
func CollectGarbage(
	ctx context.Context,
	st GCStore,
	stor storage.Storage,
	hubID string,
	sharedRoot string,
	subPathRoot string,
	grace time.Duration,
	now time.Time,
) (SnapshotGCReport, error) {
	var report SnapshotGCReport
	if st == nil || stor == nil {
		return report, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if grace <= 0 {
		grace = DefaultSnapshotGCGrace
	}

	// ── Step 1: Collect root digests ────────────────────────────────────
	roots := make(map[string]bool)

	bindings, err := st.ListProjectAppBindings(ctx)
	if err != nil {
		return report, fmt.Errorf("app snapshot gc: list bindings: %w", err)
	}
	for _, b := range bindings {
		if b.Digest != "" {
			roots[b.Digest] = true
		}
		for _, h := range b.History {
			if h.Digest != "" {
				roots[h.Digest] = true
			}
		}
	}

	cursor := ""
	for {
		res, err := st.ListAgents(ctx, store.AgentFilter{IncludeDeleted: false}, store.ListOptions{
			Limit:  snapshotGCAgentPageSize,
			Cursor: cursor,
		})
		if err != nil {
			return report, fmt.Errorf("app snapshot gc: list agents: %w", err)
		}
		if res == nil {
			break
		}
		for _, a := range res.Items {
			if a.AppliedConfig != nil && a.AppliedConfig.AppDigest != "" {
				roots[a.AppliedConfig.AppDigest] = true
			}
		}
		if res.NextCursor == "" || len(res.Items) == 0 {
			break
		}
		cursor = res.NextCursor
	}

	// ── Step 2: Sweep unrooted snapshots older than grace ───────────────
	snapshots, err := st.ListAppSnapshots(ctx)
	if err != nil {
		return report, fmt.Errorf("app snapshot gc: list snapshots: %w", err)
	}

	keptDigests := make([]string, 0, len(snapshots))
	for _, snap := range snapshots {
		report.ScannedSnapshots++
		if roots[snap.Digest] {
			report.RootedSnapshots++
			keptDigests = append(keptDigests, snap.Digest)
			continue
		}
		if !snap.CreatedAt.IsZero() && now.Sub(snap.CreatedAt) < grace {
			report.KeptYoung++
			keptDigests = append(keptDigests, snap.Digest)
			continue
		}

		if err := st.DeleteAppSnapshot(ctx, snap.Digest); err != nil && !errors.Is(err, store.ErrNotFound) {
			report.Errors++
			// Keep in live set so we do not delete its blobs while row remains.
			keptDigests = append(keptDigests, snap.Digest)
			continue
		}
		report.DeletedSnapshots++

		manifestPath := appsnapshot.ManifestStoragePath(hubID, snap.Digest)
		if err := stor.Delete(ctx, manifestPath); err == nil {
			report.DeletedManifests++
		} else if !errors.Is(err, storage.ErrNotFound) {
			report.Errors++
		}

		if sharedRoot != "" {
			removed, remErr := RemoveFromSharedRoot(sharedRoot, subPathRoot, snap.Digest)
			if remErr != nil {
				report.Errors++
			} else if removed {
				report.DeletedSharedTrees++
			}
		}
	}

	// ── Step 3: Sweep unreferenced blobs older than grace ───────────────
	liveBlobs := make(map[string]bool)
	for _, digest := range keptDigests {
		manifest, err := appsnapshot.LoadManifest(ctx, stor, hubID, digest)
		if err != nil {
			// Fail safe: if any kept snapshot's manifest cannot be loaded, do
			// not delete any blobs in this pass.
			report.Errors++
			return report, nil
		}
		for _, e := range manifest.Entries {
			liveBlobs[e.SHA256] = true
		}
	}

	blobPrefix := appsnapshot.BlobStoragePrefix(hubID)
	startOffset := ""
	for {
		res, err := stor.List(ctx, storage.ListOptions{
			Prefix:      blobPrefix,
			MaxResults:  1000,
			StartOffset: startOffset,
		})
		if err != nil {
			report.Errors++
			return report, fmt.Errorf("app snapshot gc: list blobs: %w", err)
		}
		if res == nil {
			break
		}
		for _, obj := range res.Objects {
			shaHex := strings.TrimPrefix(obj.Name, blobPrefix)
			if !appsnapshot.IsValidSHA256Hex(shaHex) {
				continue
			}
			if liveBlobs[shaHex] {
				continue
			}
			ageAt := obj.Created
			if obj.Updated.After(ageAt) {
				ageAt = obj.Updated
			}
			if !ageAt.IsZero() && now.Sub(ageAt) < grace {
				continue
			}
			if err := stor.Delete(ctx, obj.Name); err == nil {
				report.DeletedBlobs++
			} else if !errors.Is(err, storage.ErrNotFound) {
				report.Errors++
			}
		}
		if res.NextOffset == "" || len(res.Objects) == 0 {
			break
		}
		startOffset = res.NextOffset
	}

	return report, nil
}
