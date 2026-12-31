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

package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/shareddirs"
)

// BrokerAgentHomeInput holds the broker-supplied inputs needed to resolve an
// agent's live $HOME directory on the broker host for a specific runtime.
type BrokerAgentHomeInput struct {
	RuntimeName string
	AgentSlug   string
	// AgentID is the hub agent UUID, required by runtimes whose NFS home leaf
	// is keyed by agent ID (Kubernetes NFS home, Cloud Run).
	AgentID     string
	ProjectPath string
	ProjectID   string
	BrokerMode  bool
}

// ResolveBrokerAgentHome resolves the broker-readable live $HOME directory for
// an agent on in.RuntimeName, considering home storage only (independent of
// workspace storage).
//
// Returns (homeDir, true, nil) when the agent's live home is readable on the
// broker host at homeDir. Returns ("", false, nil) when the agent's home is
// not broker-readable (for example Kubernetes with local home storage, or an
// unmounted/unconfigured NFS share) so callers fall through to runtime
// container logs without reading the broker-local launch copy.
func ResolveBrokerAgentHome(ctx context.Context, in BrokerAgentHomeInput) (string, bool, error) {
	switch {
	case isKubernetesRuntime(in.RuntimeName):
		return resolveK8sBrokerAgentHome(ctx, in)
	case isCloudRunMoveBundleRuntime(in.RuntimeName):
		return resolveCloudRunBrokerAgentHome(ctx, in)
	case in.RuntimeName == "substrate" || in.RuntimeName == "cloudrun-sandbox":
		return "", false, nil
	default:
		if in.ProjectPath == "" || in.AgentSlug == "" {
			return "", false, nil
		}
		return config.GetAgentHomePath(in.ProjectPath, in.AgentSlug), true, nil
	}
}

func resolveK8sBrokerAgentHome(ctx context.Context, in BrokerAgentHomeInput) (string, bool, error) {
	if in.ProjectPath == "" || in.AgentSlug == "" {
		return "", false, nil
	}
	agentDir, err := resolveK8sBrokerAgentDir(ctx, MoveBundleRuntimeInput(in))
	if err != nil {
		return "", false, err
	}
	rec, err := readHomeStorageRecord(agentDir)
	if err != nil {
		return "", false, err
	}
	if rec == nil || rec.Backend != config.HomeStorageBackendNFS {
		return "", false, nil
	}
	if !shareddirs.ValidProjectID(in.ProjectID) || !validHomeAgentID(in.AgentID, in.AgentSlug) {
		return "", false, nil
	}
	_, homeDir, _, err := resolveK8sNFSHomeDir(ctx, rec, in.ProjectID, in.AgentSlug, in.AgentID)
	if err != nil {
		return "", false, err
	}
	return homeDir, true, nil
}

func resolveCloudRunBrokerAgentHome(ctx context.Context, in BrokerAgentHomeInput) (string, bool, error) {
	if in.AgentSlug == "" || !shareddirs.ValidProjectID(in.ProjectID) || !validHomeAgentID(in.AgentID, in.AgentSlug) {
		return "", false, nil
	}
	var (
		settings *config.VersionedSettings
		err      error
	)
	if in.ProjectPath != "" {
		projectDir, dirErr := config.GetResolvedProjectDir(in.ProjectPath)
		if dirErr != nil {
			return "", false, fmt.Errorf("resolve project dir for Cloud Run NFS home: %w", dirErr)
		}
		settings, _, err = config.LoadEffectiveSettingsFor(ctx, projectDir)
	} else {
		settings, _, err = config.LoadGlobalSettingsWithOverlayFor(ctx)
	}
	if err != nil {
		return "", false, fmt.Errorf("load settings for Cloud Run NFS home: %w", err)
	}
	if settings == nil || settings.Server == nil {
		return "", false, nil
	}
	ws := settings.Server.EffectiveWorkspaceStorage()
	if ws == nil || ws.Backend != config.WorkspaceStorageBackendNFS || ws.NFS == nil || ws.NFS.MountRoot == "" {
		return "", false, nil
	}
	layout, err := config.NFSLayout(ws.NFS)
	if err != nil {
		return "", false, err
	}
	if layout.Share.ID == "" || !filepath.IsAbs(layout.HostBase) {
		return "", false, nil
	}
	info, err := os.Stat(layout.HostBase)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("stat Cloud Run NFS export %s: %w", layout.HostBase, err)
	}
	if !info.IsDir() {
		return "", false, nil
	}
	resolvedHostBase, err := filepath.EvalSymlinks(layout.HostBase)
	if err != nil {
		return "", false, fmt.Errorf("resolve Cloud Run NFS export %s: %w", layout.HostBase, err)
	}
	_, homeRel, err := runtime.NFSHomeSubPaths(layout.SubPathRoot, in.ProjectID, in.AgentSlug, in.AgentID)
	if err != nil {
		return "", false, err
	}
	return filepath.Join(resolvedHostBase, homeRel), true, nil
}
