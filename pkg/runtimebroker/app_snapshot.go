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

package runtimebroker

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/appcache"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

func (s *Server) appCacheBaseDir() (string, error) {
	if s.config.AppCacheDir != "" {
		return s.config.AppCacheDir, nil
	}
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return "", fmt.Errorf("resolve global dir for app cache: %w", err)
	}
	return filepath.Join(globalDir, "cache", "apps"), nil
}

func (s *Server) ensureAppCache() (*appcache.Cache, error) {
	s.appCacheMu.Lock()
	defer s.appCacheMu.Unlock()
	if s.appCache != nil {
		return s.appCache, nil
	}
	baseDir, err := s.appCacheBaseDir()
	if err != nil {
		return nil, err
	}
	cache, err := appcache.New(baseDir, s.config.AppCacheMaxSize)
	if err != nil {
		return nil, err
	}
	s.appCache = cache
	return cache, nil
}

// hubClientManifestFetcher adapts hubclient.AppSnapshotService to
// appcache.ManifestPageFetcher.
type hubClientManifestFetcher struct {
	svc hubclient.AppSnapshotService
}

func (f *hubClientManifestFetcher) GetSnapshotManifestPage(ctx context.Context, digest string, page, pageSize int) (*appcache.RemoteManifestPage, error) {
	resp, err := f.svc.GetManifest(ctx, digest, page, pageSize)
	if err != nil {
		return nil, err
	}
	blobs := make([]appcache.RemoteBlobInfo, 0, len(resp.Blobs))
	for _, b := range resp.Blobs {
		blobs = append(blobs, appcache.RemoteBlobInfo{
			SHA256:      b.SHA256,
			StoragePath: b.StoragePath,
			URL:         b.URL,
		})
	}
	return &appcache.RemoteManifestPage{
		Digest:     resp.Digest,
		Manifest:   resp.Manifest,
		Blobs:      blobs,
		Page:       resp.Page,
		PageSize:   resp.PageSize,
		TotalBlobs: resp.TotalBlobs,
		TotalPages: resp.TotalPages,
		HasMore:    resp.HasMore,
	}, nil
}

// hydrateAppSnapshot realizes an immutable Scion Application snapshot in the
// broker-local cache (mode M1) and acquires a lease for agentID (ptone/scion#11027).
func (s *Server) hydrateAppSnapshot(ctx context.Context, appSnap *api.AppSnapshotMount, agentID string, hubConn *HubConnection) (string, error) {
	if appSnap == nil {
		return "", nil
	}
	cache, err := s.ensureAppCache()
	if err != nil {
		return "", err
	}
	var src appcache.BlobSource
	if hubConn != nil && hubConn.LocalStorage != nil {
		hubConn.mu.RLock()
		hubID := hubConn.VerifiedHubID
		hubConn.mu.RUnlock()
		src = &appcache.LocalStorageSource{
			Storage: hubConn.LocalStorage,
			HubID:   hubID,
		}
	} else if hubConn != nil && hubConn.HubClient != nil {
		if provider, ok := hubConn.HubClient.(hubclient.AppSnapshotProvider); ok {
			svc := provider.AppSnapshots()
			src = &appcache.RemoteSource{
				Fetcher:        &hubClientManifestFetcher{svc: svc},
				PageSize:       appcache.DefaultRemotePageSize,
				HubOrigin:      svc.HubOrigin(),
				AuthHTTPClient: svc.AuthenticatedHTTPClient(),
			}
		}
	}
	snapDir, err := cache.EnsureSnapshot(ctx, appSnap.Digest, agentID, src)
	if err != nil {
		return "", fmt.Errorf("hydrate app snapshot %s: %w", appSnap.Digest, err)
	}
	if relErr := cache.ReleaseOtherLeases(agentID, appSnap.Digest); relErr != nil {
		slog.Warn("failed to release prior app snapshot leases", "agent_id", agentID, "digest", appSnap.Digest, "error", relErr)
	}
	return snapDir, nil
}

// releaseAppSnapshotLease drops any snapshot lease held by agentID when the
// agent stops or is deleted.
func (s *Server) releaseAppSnapshotLease(agentID string) {
	if agentID == "" {
		return
	}
	s.appCacheMu.Lock()
	cache := s.appCache
	s.appCacheMu.Unlock()
	if cache == nil {
		return
	}
	if err := cache.ReleaseAgent(agentID); err != nil {
		slog.Warn("failed to release app snapshot lease", "agent_id", agentID, "error", err)
	}
}

// reconcileAppSnapshotLeases reconciles persisted broker app-snapshot leases
// against live runtime containers at broker startup so leases for containers
// that no longer exist are dropped and eligible for LRU eviction (design §4.5).
func (s *Server) reconcileAppSnapshotLeases(ctx context.Context) {
	if s.runtime == nil {
		return
	}
	baseDir, err := s.appCacheBaseDir()
	if err != nil {
		return
	}
	if _, statErr := os.Stat(filepath.Join(baseDir, "leases")); os.IsNotExist(statErr) {
		return
	}
	cache, err := s.ensureAppCache()
	if err != nil {
		slog.Warn("app snapshot lease reconcile: open cache failed", "error", err)
		return
	}
	agents, err := s.runtime.List(ctx, nil)
	if err != nil {
		slog.Warn("app snapshot lease reconcile: list live containers failed", "error", err)
		return
	}
	live := make(map[string]bool, len(agents)*3)
	for _, a := range agents {
		if a.ID != "" {
			live[a.ID] = true
		}
		if a.Slug != "" {
			live[a.Slug] = true
		}
		if a.Name != "" {
			live[a.Name] = true
		}
	}
	dropped, err := cache.ReconcileLeases(live)
	if err != nil {
		slog.Warn("app snapshot lease reconcile failed", "error", err)
		return
	}
	if dropped > 0 {
		slog.Info("reconciled stale app snapshot leases at startup", "dropped", dropped, "live_containers", len(agents))
	}
}
