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
	"errors"
	"net/http"
	"os"
	"path/filepath"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/brokerlayout"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/google/uuid"
)

// admitDockerCheck runs before registering or superseding a launch. Only
// the operator can designate a check profile. The project may select it.
func (s *Server) admitDockerCheck(r *http.Request, req *CreateAgentRequest, projectPath string) (string, *startContextError) {
	requested := req.Config != nil && req.Config.DockerCheck
	if s.isFlat() && !requested {
		return "", nil // Flat instances have no profiles.
	}
	vs, _, err := config.LoadGlobalSettingsWithOverlay()
	if err != nil || vs == nil {
		if !requested && config.DockerCheckProfilesAbsent() {
			return "", nil
		}
		return "", &startContextError{Status: http.StatusBadRequest, Message: "operator profile settings unavailable"}
	}
	ctx := r.Context()
	if requested {
		if refusal := s.validateDockerCheck(req.createInputs(), vs); refusal != nil {
			return "", refusal
		}
		conn := s.resolveHubConnection(r)
		if !s.dispatchFromColocatedHub(ctx, r, conn) || conn.LocalStorage == nil || conn.HubClient == nil {
			return "", &startContextError{Status: http.StatusBadRequest, Message: "Docker checks require the embedded Hub with local storage"}
		}
		// The colocated Hub can store loose files or content-addressed
		// blobs. Check its metadata before resolving either representation,
		// then verify the actual files before registering the attempt.
		path, err := s.hydrateHarnessConfig(hubclient.WithHarnessConfigAgentID(ctx, req.ID), req.Config, conn)
		if err != nil || path == "" {
			return "", &startContextError{Status: http.StatusBadRequest, Message: "Docker check requires a local pinned harness-config"}
		}
		return path, verifyDockerCheckHarness(path, req.Config.HarnessConfigHash)
	}
	profile := createRequestProfile(*req)
	if profile == "" && config.HasDockerCheckProfile(vs.Profiles) {
		// Resolve the same root as create, without touching shared storage
		// for explicit profiles or for brokers with no dedicated profile.
		if req.ProjectPath == "" && req.ProjectSlug != "" {
			path, shared, refusal := s.sharedHubProjectPath(ctx, req.ProjectID)
			if refusal != nil {
				return "", refusal
			}
			if shared {
				projectPath = path
			}
		}
		// Use the same guarded project entry as runtime resolution.
		// A missing project has no entry to verify or record to retire.
		unavailable := &startContextError{Status: http.StatusBadRequest, Message: "cannot determine the active check profile"}
		if projectPath != "" {
			_, global := splitHubGlobalSlug(req.ProjectPath, req.ProjectSlug)
			if msg := globalDirProjectConflict(projectPath, req.ProjectID, global); msg != "" {
				return "", &startContextError{Status: http.StatusConflict, Message: msg}
			}
			unlock, err := s.locks().Lock(ctx, projectPath)
			if err != nil {
				return "", unavailable
			}
			defer unlock()
			if _, err := os.Stat(projectPath); !os.IsNotExist(err) {
				if err := checkWorkspaceConfigRecord(projectPath, req.ProjectID); err != nil {
					return "", s.workspaceConfigStartContextError(err, req.Name)
				}
			}
		}
		dir, err := config.GetResolvedProjectDir(projectPath)
		var marker *config.RetiredMarkerError
		if errors.As(err, &marker) {
			// Read the settings that the normal layout repair would select.
			// Leave all migration and the experiment gate to buildStartContext.
			global, err := config.GetGlobalDir()
			if err != nil {
				return "", unavailable
			}
			rep, err := brokerlayout.ScanScope(global, layoutProjectSlug(req.ProjectSlug, projectPath))
			if err != nil {
				return "", unavailable
			}
			name, ok := rep.RepairableMarkerDir(marker.Path, req.ProjectID)
			if !ok {
				return "", brokerLayoutRefusal(nil, false)
			}
			dir = filepath.Join(global, config.ProjectConfigsDir, name, config.DotScion)
		} else if err != nil {
			return "", unavailable
		}
		settings, _, err := s.loadRuntimeSettings(dir)
		if err != nil || settings == nil {
			return "", unavailable
		}
		profile = settings.ActiveProfile
	}
	if vs.Profiles[profile].DockerCheck != nil {
		return "", &startContextError{Status: http.StatusBadRequest, Message: "Docker checks require an explicit restricted launch"}
	}
	return "", nil
}

func verifyDockerCheckHarness(path, pin string) *startContextError {
	if _, _, err := config.LoadDockerCheckHarness(path, pin); err != nil {
		return &startContextError{Status: http.StatusBadRequest, Message: "Docker check harness-config did not match its operator pin"}
	}
	return nil
}

// A fallback manager cannot discard an operator reservation. When project
// settings are unavailable, the implicit selection could be any check profile.
func checkProfileOnFallback(profile string) bool {
	operator, _, err := config.LoadGlobalSettingsWithOverlay()
	if err != nil || operator == nil {
		return !config.DockerCheckProfilesAbsent()
	}
	if profile == "" {
		return config.HasDockerCheckProfile(operator.Profiles)
	}
	return operator.Profiles[profile].DockerCheck != nil
}

// Repeat admission against the resolved runtime and current operator pins.
func (s *Server) dockerCheckStart(in startContextInputs, res runtimeResolution) (*api.DockerCheckStart, *startContextError) {
	c := in.Config
	requested := c != nil && c.DockerCheck
	if !requested && !res.checkProfile {
		return nil, nil
	}
	if !requested || !res.checkProfile || c.Profile == "" || c.Profile != res.Profile || res.How != resolutionProfile ||
		res.RuntimeType != "docker" || res.Runtime != s.currentRuntime() {
		return nil, &startContextError{Status: http.StatusBadRequest, Message: "Docker check and dedicated primary profile must be selected together"}
	}
	vs, _, err := config.LoadGlobalSettingsWithOverlay()
	if err != nil || vs == nil || vs.Profiles[c.Profile].Runtime != res.DispatchEntry {
		return nil, &startContextError{Status: http.StatusBadRequest, Message: "Docker check operator profile unavailable"}
	}
	if refusal := s.validateDockerCheck(in, vs); refusal != nil {
		return nil, refusal
	}
	return &api.DockerCheckStart{AgentID: in.AgentID, BrokerID: s.config.BrokerID, HarnessConfigHash: c.HarnessConfigHash}, nil
}

func (s *Server) validateDockerCheck(in startContextInputs, vs *config.VersionedSettings) *startContextError {
	c := in.Config
	refuse := func(message string) *startContextError {
		return &startContextError{Status: http.StatusBadRequest, Message: message}
	}
	if (c.Template != "" && c.Template != "default") || c.TemplateID != "" || c.TemplateHash != "" ||
		in.TemplateName != "" || in.TemplateHash != "" || in.Prehydrated.TemplatePath != "" {
		return refuse("Docker checks cannot use templates")
	}
	if c.Profile == "" {
		return refuse("Docker checks require a dedicated profile")
	}
	if !c.HubAgentDefaults.ExperimentEnabled(experiments.DockerCheck) {
		return &startContextError{Status: http.StatusPreconditionFailed, Code: "experiment_disabled", Message: "restricted Docker checks are disabled"}
	}
	s.mu.RLock()
	enforcing := s.durationBackstop != nil
	s.mu.RUnlock()
	if !enforcing {
		return refuse("Docker check deadline enforcement is unavailable")
	}
	// Startup recovers deadlines from the primary runtime before auxiliary
	// discovery. A check cannot depend on a forced or late-bound runtime.
	docker, ok := s.currentRuntime().(*runtime.DockerRuntime)
	if !ok || docker == nil || docker.Host != "" || s.config.ForceRuntime != "" || !s.config.WorkstationMode || s.config.StorageLayout.Backend.Shared() || s.isFlat() || in.Operation != opCreate {
		return refuse("Docker checks require workstation mode, local storage and the broker's primary local Docker runtime")
	}
	for _, id := range []string{s.config.BrokerID, in.AgentID, in.RunID, in.ProjectID} {
		if len(id) != 36 || uuid.Validate(id) != nil {
			return refuse("Docker check identity incomplete")
		}
	}
	if c.AgentRole != "readonly" {
		return refuse("Docker check requires the resolved readonly role")
	}
	if c.HarnessConfig == "" || c.HarnessConfig == config.ShellHarnessConfigName || c.HarnessConfigID == "" ||
		!transfer.IsContentHash(c.HarnessConfigHash) || !transfer.IsContentHash(c.Image) {
		return refuse("Docker check image and harness-config must be pinned")
	}
	p := vs.Profiles[c.Profile]
	rt, kind, err := vs.ResolveRuntime(c.Profile)
	if err != nil || kind != "docker" || rt.Host != "" || rt.Context != "" || len(rt.Env) > 0 ||
		p.DockerCheck == nil || p.DockerCheck.ImageID != c.Image ||
		p.DockerCheck.HarnessConfigHash != c.HarnessConfigHash || p.DefaultHarnessConfig != c.HarnessConfig ||
		len(p.Volumes)+len(p.Secrets)+len(p.HarnessOverrides) != 0 || p.Resources != nil {
		return refuse("Docker check does not match the operator profile")
	}
	if in.Attach || in.NoAuth || in.SharedWorkspace || in.WorkspaceStoragePath != "" || in.AppSnapshot != nil ||
		len(in.HomeFiles)+len(in.ResolvedSecrets)+len(in.SharedDirs) != 0 || in.GitSSH != nil ||
		c.HomeDir != "" || c.Workspace != "" || c.RepoRoot != "" || c.Task != "" || c.Branch != "" || c.SharedWorkspace ||
		c.SharedWorkspaceClone != nil || c.GitClone != nil || c.Kubernetes != nil || c.ProjectPreStartHookScript != "" ||
		len(c.Env)+len(c.Volumes)+len(c.Labels)+len(c.Annotations)+len(c.CommandArgs)+len(c.SharedDirs) != 0 ||
		effectiveGCPMetadataMode(false, c, in.ResolvedEnv) != store.GCPMetadataModeBlock {
		return refuse("Docker checks cannot request alternate access, a workspace or runtime overrides")
	}
	if cfg := in.InlineConfig; cfg == nil || !cfg.IsDockerCheckConfig() || cfg.Image != c.Image {
		return refuse("Docker check config must contain only the pinned image and max_duration from one second to one hour")
	}
	return nil
}
