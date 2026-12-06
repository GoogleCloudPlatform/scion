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
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
)

// BuildWorkspaceStorageDescriptor builds the workspace storage descriptor a
// broker reports to the hub from its server.workspace_storage settings.
//
// backend is the configured backend name ("" means "local"). nfs is the
// validated NFS configuration with defaults applied, or nil when the backend
// is not nfs or its configuration is invalid; an nfs backend with a nil or
// share-less config is reported with a nil NFS block, which the hub treats
// as "not on a usable export". Agent workspaces are always placed on the
// first share (pkg/runtime nfsBackend.Resolve uses Shares[0]), so only that
// share is described. shareHealthy reports the last health check of a share
// by ID; nil reports the share as unhealthy.
func BuildWorkspaceStorageDescriptor(backend string, nfs *config.V1NFSConfig, shareHealthy func(shareID string) bool) *api.BrokerWorkspaceStorage {
	// Backend names are case-insensitive, as in config.ApplyNFSDefaults.
	backend = strings.ToLower(strings.TrimSpace(backend))
	if backend == "" {
		backend = api.WorkspaceStorageBackendLocal
	}
	desc := &api.BrokerWorkspaceStorage{Backend: backend}
	if backend != api.WorkspaceStorageBackendNFS || nfs == nil || len(nfs.Shares) == 0 {
		return desc
	}
	share := nfs.Shares[0]
	// An unset sub-path root resolves to "projects", as in nfsBackend.
	subPathRoot := nfs.SubPathRoot
	if subPathRoot == "" {
		subPathRoot = "projects"
	}
	desc.NFS = &api.BrokerNFSWorkspaceStorage{
		Server:      share.Server,
		Export:      share.Export,
		SubPathRoot: subPathRoot,
		Healthy:     shareHealthy != nil && shareHealthy(share.ID),
	}
	return desc
}

// workspaceStorageDescriptor returns this broker's current workspace storage
// descriptor, with share health taken from the NFS mount reconciler's last
// check (false before the first check, or when no reconciler runs). When the
// share is healthy, the export identity marker is read through the broker's
// mount (and created when absent) and reported as ExportID; an unhealthy
// share, or a marker that cannot be read in time, reports no ExportID.
func (s *Server) workspaceStorageDescriptor() *api.BrokerWorkspaceStorage {
	desc := BuildWorkspaceStorageDescriptor(s.config.WorkspaceStorageBackend, s.config.NFSConfig, s.nfsShareHealthy)
	if s.storageInvalid() {
		return InvalidStorageDescriptor(desc)
	}
	desc.Homes = StorageHomes(s.config.StorageLayout)
	desc.Volume = StorageVolume(s.config.StorageLayout)
	desc.SharedDirs = projectfs.SharedDirsPlacement(s.config.StorageLayout)
	if desc.NFS != nil && desc.NFS.Healthy {
		if dir, err := exportIDMarkerDir(s.config.NFSConfig); err == nil {
			desc.NFS.ExportID = s.exportIDs.get(dir, exportIDReadTimeout)
		}
	}
	return desc
}

// StorageHomes is the homes value a broker reports for layout: "local" or
// "nfs".
func StorageHomes(layout projectfs.Layout) string {
	if layout.Homes == projectfs.BackendNFS {
		return api.WorkspaceStorageBackendNFS
	}
	return api.WorkspaceStorageBackendLocal
}

// StorageVolume is the volume identity a broker reports for layout on the
// cloudrun-volume and gke-shared-volume backends, or nil.
func StorageVolume(layout projectfs.Layout) *api.BrokerVolumeWorkspaceStorage {
	if layout.Backend != projectfs.BackendCloudRunVolume && layout.Backend != projectfs.BackendGKESharedVolume {
		return nil
	}
	root := layout.SubPathRoot
	if root == "" {
		root = projectfs.DefaultSubPathRoot
	}
	return &api.BrokerVolumeWorkspaceStorage{ClaimName: layout.Share.PVName, SubPathRoot: root}
}

// defaultProfile returns the broker's default (active) profile name, as
// reported on every heartbeat, or nil when it is unknown. When a co-located
// settings overlay is installed, it reads the overlaid active profile from
// effective settings so heartbeats match co-located registration and dispatch
// instead of overwriting DefaultProfile with the startup file value.
func (s *Server) defaultProfile() *string {
	if config.GetGlobalSettingsOverlay() != nil {
		if vs, err := globalEffectiveSettings(); err == nil && vs != nil {
			name := vs.ActiveProfile
			return &name
		}
	}
	return s.config.DefaultProfile
}

// nfsShareHealthy reports whether the NFS mount reconciler's last check of
// shareID succeeded.
func (s *Server) nfsShareHealthy(shareID string) bool {
	if s.nfsMountReconciler == nil {
		return false
	}
	st, ok := s.nfsMountReconciler.ShareStatus(shareID)
	return ok && st.Healthy
}
