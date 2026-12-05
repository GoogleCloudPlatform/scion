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
	"path/filepath"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/appcache"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

func (s *Server) ensureAppCache() (*appcache.Cache, error) {
	s.appCacheMu.Lock()
	defer s.appCacheMu.Unlock()
	if s.appCache != nil {
		return s.appCache, nil
	}
	baseDir := s.config.AppCacheDir
	if baseDir == "" {
		globalDir, err := config.GetGlobalDir()
		if err != nil {
			return nil, fmt.Errorf("resolve global dir for app cache: %w", err)
		}
		baseDir = filepath.Join(globalDir, "cache", "apps")
	}
	cache, err := appcache.New(baseDir, s.config.AppCacheMaxSize)
	if err != nil {
		return nil, err
	}
	s.appCache = cache
	return cache, nil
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
