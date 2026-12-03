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
	"fmt"
	"log/slog"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

// Profile catalog missing-profile warnings for co-located hubs
// (ptone/scion#5015).
//
// When a co-located DB-backed hub has a non-empty stored profiles set, that
// set replaces the settings-file profiles (retaining referenced built-in
// defaults per ptone/scion#5113). An agent whose saved profile is missing from
// the effective set, a project whose activeProfile is missing, or a
// profile-less dispatch when active_profile is missing (and there is not a
// single stored profile fallback) is refused at dispatch.
//
// Both hub startup (EnableProfileReferences) and stored-profiles saves
// (handleUpdateAdminSettingsDB) run the shared config.CheckProfileCatalog
// check and log structured warnings listing missing active_profile, project
// activeProfiles, and saved profiles with per-profile agent counts.

// colocatedProjectActiveProfiles extracts project activeProfile annotations
// for projects provided by the co-located broker.
func colocatedProjectActiveProfiles(in agent.ProfileRefInputs) map[string]string {
	provided := make(map[string]bool, len(in.Providers))
	for _, pv := range in.Providers {
		provided[pv.ProjectID] = true
	}
	projectActive := make(map[string]string)
	for _, p := range in.Projects {
		if provided[p.ID] && p.ActiveProfile != "" {
			projectActive[p.ID] = p.ActiveProfile
		}
	}
	return projectActive
}

// evaluateMissingStoredProfiles runs config.CheckProfileCatalog for a
// non-empty stored profiles set and returns the missing-profile findings
// (active_profile, project_active_profile, agent_saved_profile). When
// afterProfiles is empty, stored profiles are unmanaged (file profiles remain
// in effect per ptone/scion#5007) and no findings are returned.
func evaluateMissingStoredProfiles(
	globalDir string,
	afterRuntimes map[string]config.V1RuntimeConfig,
	afterProfiles map[string]config.V1ProfileConfig,
	hasBefore bool,
	beforeRuntimes map[string]config.V1RuntimeConfig,
	beforeProfiles map[string]config.V1ProfileConfig,
	projectActive map[string]string,
	refs config.ProfileReferences,
) ([]config.ProfileCatalogFinding, error) {
	if len(afterProfiles) == 0 {
		return nil, nil
	}
	after, err := config.ProfileCatalogView(globalDir, afterRuntimes, afterProfiles, &refs)
	if err != nil {
		return nil, fmt.Errorf("build effective settings view: %w", err)
	}
	var before *config.VersionedSettings
	if hasBefore {
		before, err = config.ProfileCatalogView(globalDir, beforeRuntimes, beforeProfiles, &refs)
		if err != nil {
			return nil, fmt.Errorf("build previous effective settings view: %w", err)
		}
	}
	origins, err := config.ProfileOrigins(globalDir)
	if err != nil {
		return nil, fmt.Errorf("load profile origins: %w", err)
	}
	all := config.CheckProfileCatalog(after, before, origins, projectActive, refs.Agents)
	var missing []config.ProfileCatalogFinding
	for _, f := range all {
		switch f.Kind {
		case config.ProfileFindingActiveProfile,
			config.ProfileFindingProjectActiveProfile,
			config.ProfileFindingAgentSavedProfile:
			missing = append(missing, f)
		}
	}
	return missing, nil
}

// logMissingStoredProfileWarnings logs one structured slog.Warn per missing
// profile finding and returns human-readable warning strings suitable for
// save responses.
func logMissingStoredProfileWarnings(trigger string, findings []config.ProfileCatalogFinding) []string {
	if len(findings) == 0 {
		return nil
	}
	msgs := make([]string, 0, len(findings))
	for _, f := range findings {
		switch f.Kind {
		case config.ProfileFindingAgentSavedProfile:
			msg := fmt.Sprintf("Saved profile %q is missing from the hub's stored profiles (%d agent(s) reference it; previous source: %s)",
				f.Profile, f.Agents, f.Source)
			slog.Warn("Co-located hub stored profiles omit a saved profile still referenced by agents",
				"trigger", trigger,
				"kind", string(f.Kind),
				"profile", f.Profile,
				"agents", f.Agents,
				"source", string(f.Source),
				"pre_existing", f.PreExisting,
			)
			msgs = append(msgs, msg)
		case config.ProfileFindingActiveProfile:
			label := fmt.Sprintf("%q", f.Profile)
			if f.Profile == "" {
				label = "(unset)"
			}
			msg := fmt.Sprintf("Configured active_profile %s is missing from the hub's stored profiles (%d agent(s) without a saved profile; previous source: %s)",
				label, f.Agents, f.Source)
			slog.Warn("Co-located hub stored profiles omit configured active_profile",
				"trigger", trigger,
				"kind", string(f.Kind),
				"active_profile", f.Profile,
				"agents", f.Agents,
				"source", string(f.Source),
				"pre_existing", f.PreExisting,
			)
			msgs = append(msgs, msg)
		case config.ProfileFindingProjectActiveProfile:
			msg := fmt.Sprintf("Project %s activeProfile %q is missing from the hub's stored profiles (previous source: %s)",
				f.Project, f.Profile, f.Source)
			slog.Warn("Co-located hub stored profiles omit a project activeProfile",
				"trigger", trigger,
				"kind", string(f.Kind),
				"project", f.Project,
				"profile", f.Profile,
				"source", string(f.Source),
				"pre_existing", f.PreExisting,
			)
			msgs = append(msgs, msg)
		}
	}
	return msgs
}

// warnMissingStoredProfilesAtStartup runs the shared profile-catalog check at
// co-located hub startup after profile references have been counted.
func (s *Server) warnMissingStoredProfilesAtStartup(
	globalDir string,
	overlay *config.SettingsOverlay,
	in agent.ProfileRefInputs,
	refs config.ProfileReferences,
) {
	if overlay == nil || globalDir == "" {
		return
	}
	storedProfiles := overlay.Profiles()
	if len(storedProfiles) == 0 {
		return
	}
	findings, err := evaluateMissingStoredProfiles(
		globalDir,
		overlay.Runtimes(),
		storedProfiles,
		false,
		nil,
		nil,
		colocatedProjectActiveProfiles(in),
		refs,
	)
	if err != nil {
		slog.Warn("Could not check stored profiles against agent references at startup", "error", err)
		return
	}
	logMissingStoredProfileWarnings("startup", findings)
}

// warnMissingStoredProfilesOnSave runs the shared profile-catalog check after
// stored profiles are saved on a co-located hub, logging structured warnings
// and returning human-readable messages for the save response.
func (s *Server) warnMissingStoredProfilesOnSave(
	ctx context.Context,
	afterRuntimes map[string]config.V1RuntimeConfig,
	afterProfiles map[string]config.V1ProfileConfig,
	beforeRuntimes map[string]config.V1RuntimeConfig,
	beforeProfiles map[string]config.V1ProfileConfig,
) []string {
	if len(afterProfiles) == 0 {
		return nil
	}
	overlay, brokerID, globalDir := s.profileRefs.target()
	if overlay == nil || brokerID == "" || globalDir == "" {
		return nil
	}
	runCtx, cancel := context.WithTimeout(ctx, profileReferenceRunTimeout)
	refs, in, err := s.countProfileReferencesWithInputs(runCtx, brokerID, globalDir)
	cancel()
	if err != nil {
		slog.Warn("Could not count agent profile references after saving stored profiles", "error", err)
		return nil
	}
	findings, err := evaluateMissingStoredProfiles(
		globalDir,
		afterRuntimes,
		afterProfiles,
		true,
		beforeRuntimes,
		beforeProfiles,
		colocatedProjectActiveProfiles(in),
		refs,
	)
	if err != nil {
		slog.Warn("Could not check stored profiles against agent references after save", "error", err)
		return nil
	}
	return logMissingStoredProfileWarnings("save", findings)
}
