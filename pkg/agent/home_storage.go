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
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/shareddirs"
)

// Agent home storage.
//
// A Kubernetes agent's home is either local (in the pod, filled from the
// broker's copy at every start) or on NFS: a per-agent directory on the
// export of the dispatch's shared_dir_storage, kept across starts. Which
// one an agent gets is decided once, at its first start, and recorded in
// homeStorageRecordFile next to the shared-dir storage record. Every later
// start (restart, resume, reincarnation) uses the record, so a settings
// change never moves an existing home.

// homeStorageNFSAvailable reports whether this build can start agents with
// an NFS home. While it is false, a start that resolves to an NFS home
// fails with a clear error instead of starting with a different home.
var homeStorageNFSAvailable = true

// homeStorageRecordFile is the per-agent file, in the agent directory next
// to scion-agent.json and the shared-dir storage record, that records the
// home storage an agent was first started with. Like that record it is
// outside the agent home, so the agent's container never mounts it.
const homeStorageRecordFile = "home-storage.json"

// homeStoragePending is the record ProvisionAgent writes for a newly
// created agent. It marks an agent whose home storage is chosen at its
// first start. An agent with no record at all was created before home
// storage was recorded and keeps a local home.
const homeStoragePending = "pending"

// homeStorageRecord is the content of homeStorageRecordFile. For an NFS
// home it holds the share, claim, subpath root and leaf mode the home was
// created with.
type homeStorageRecord struct {
	Backend     string `json:"backend"`
	Leaf        string `json:"leaf,omitempty"`
	ShareID     string `json:"share_id,omitempty"`
	PVClaimName string `json:"pv_claim_name,omitempty"`
	SubPathRoot string `json:"subpath_root,omitempty"`
}

// homeStoragePlan is the home storage one start uses. Backend is "local" or
// "nfs"; the other fields are set for "nfs" only. MountRoot comes from the
// current settings and is used by the broker leaf mode only.
type homeStoragePlan struct {
	Backend     string
	Leaf        string
	ShareID     string
	PVClaimName string
	SubPathRoot string
	MountRoot   string
	AgentID     string
	Settings    *config.V1HomeStorageConfig
}

func localHomeStoragePlan() *homeStoragePlan {
	return &homeStoragePlan{Backend: config.HomeStorageBackendLocal}
}

// homeStorageUnavailable builds the error a start returns when an agent
// that needs an NFS home cannot get one.
func homeStorageUnavailable(format string, args ...any) error {
	return fmt.Errorf("home_storage_unavailable: "+format, args...)
}

// readHomeStorageRecord returns the agent's home storage record, or nil
// when there is none. A record that exists but cannot be read or parsed,
// or that names no or an unknown backend, is an error, so a damaged record
// never falls back to the current settings.
func readHomeStorageRecord(agentDir string) (*homeStorageRecord, error) {
	if agentDir == "" {
		return nil, nil
	}
	path := filepath.Join(agentDir, homeStorageRecordFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the agent's home storage record: %w", err)
	}
	var rec homeStorageRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("parsing the agent's home storage record %s: %w", path, err)
	}
	switch rec.Backend {
	case homeStoragePending, config.HomeStorageBackendLocal:
	case config.HomeStorageBackendNFS:
		if rec.ShareID == "" || rec.PVClaimName == "" || !validSubPathRoot(rec.SubPathRoot) ||
			(rec.Leaf != config.HomeStorageLeafPod && rec.Leaf != config.HomeStorageLeafBroker) {
			return nil, fmt.Errorf("the agent's home storage record %s is incomplete", path)
		}
	default:
		return nil, fmt.Errorf("the agent's home storage record %s names an unknown backend %q", path, rec.Backend)
	}
	return &rec, nil
}

// writeHomeStorageRecord records rec for the agent whose directory is
// agentDir, with the same writer as the shared-dir storage record.
func writeHomeStorageRecord(agentDir string, rec homeStorageRecord) error {
	if agentDir == "" {
		return fmt.Errorf("no agent directory to record the home storage in")
	}
	return writeAgentRecordFile(agentDir, homeStorageRecordFile, rec)
}

// markHomeStoragePending writes the pending record for a newly created
// agent directory. An existing record is never replaced.
func markHomeStoragePending(agentDir string) error {
	if _, err := os.Lstat(filepath.Join(agentDir, homeStorageRecordFile)); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return writeHomeStorageRecord(agentDir, homeStorageRecord{Backend: homeStoragePending})
}

// validHomeAgentID reports whether id can name an agent's home directory:
// a hub agent ID in canonical UUID form that differs from the slug. The
// agent name is never used as a home ID.
func validHomeAgentID(id, slug string) bool {
	if len(id) != 36 || id != strings.ToLower(id) || id == slug {
		return false
	}
	_, err := uuid.Parse(id)
	return err == nil
}

// homeStorageInput holds what resolveHomeStorage needs for one start.
type homeStorageInput struct {
	AgentDir    string
	AgentName   string
	Slug        string
	RuntimeName string
	Profile     string
	// AgentID and ProjectID are the hub agent and project IDs from the
	// dispatch (SCION_AGENT_ID, SCION_PROJECT_ID), or "" for a start the
	// hub did not dispatch.
	AgentID   string
	ProjectID string
	// ExperimentOn reports whether the hub sent experiments.K8sNFSHome as
	// enabled with this dispatch.
	ExperimentOn bool
	// HubOverride is the live Hub home_storage override from HubAgentDefaults,
	// or nil when the Hub sent none.
	HubOverride *api.HubHomeStorageOverride
	// LoadSettings returns the global settings with the hub overlay, as the
	// request's view (config.LoadGlobalSettingsWithOverlayFor). It is called
	// only for Kubernetes starts that need the settings.
	LoadSettings func() (*config.VersionedSettings, error)
}

// resolveHomeStorage returns the home storage for one start and, on a
// first start, records it.
//
//   - A start on any runtime other than Kubernetes always gets a local home.
//     It reads no settings and no record and touches no NFS path.
//   - An agent with a record uses it. A recorded NFS home needs the
//     experiment on and its share still configured; otherwise the start
//     fails, and never falls back to a new local home.
//   - An agent with no record was created before home storage was recorded
//     and keeps a local home; the record is written as local.
//   - A pending record (a newly created agent) resolves from the current
//     settings through config.VersionedSettings.ResolveHomeStorage (the
//     global block). An nfs result needs the experiment on, the hub agent
//     ID, and shared_dir_storage nfs with a claim; the share comes from
//     there. With the experiment off the agent gets, and records, a local
//     home.
func resolveHomeStorage(in homeStorageInput) (*homeStoragePlan, error) {
	if !isKubernetesRuntime(in.RuntimeName) {
		return localHomeStoragePlan(), nil
	}
	rec, err := readHomeStorageRecord(in.AgentDir)
	if err != nil {
		return nil, err
	}
	switch {
	case rec == nil:
		if err := writeHomeStorageRecord(in.AgentDir, homeStorageRecord{Backend: config.HomeStorageBackendLocal}); err != nil {
			slog.Warn("Start: could not record the agent's home storage", "agent", in.AgentName, "error", err)
		}
		return localHomeStoragePlan(), nil
	case rec.Backend == config.HomeStorageBackendLocal:
		return localHomeStoragePlan(), nil
	case rec.Backend == config.HomeStorageBackendNFS:
		return recordedNFSHomeStorage(in, rec)
	}

	// Pending: the agent's first start.
	gs, err := in.LoadSettings()
	if errors.Is(err, errHomeStorageNotConfigured) {
		if in.HubOverride != nil && in.HubOverride.Homes == config.HomeStorageBackendNFS {
			return nil, homeStorageUnavailable("global settings could not be loaded for Hub home_storage override")
		}
		// The settings cannot be read but do not mention home storage: the
		// agent gets, and records, a local home, so the choice is made once.
		slog.Warn("Start: global settings could not be loaded; home storage is not mentioned in them, so the agent gets a local home",
			"agent", in.AgentName)
		if err := writeHomeStorageRecord(in.AgentDir, homeStorageRecord{Backend: config.HomeStorageBackendLocal}); err != nil {
			return nil, fmt.Errorf("recording the agent's home storage: %w", err)
		}
		return localHomeStoragePlan(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("loading global settings for home storage: %w", err)
	}
	resolved := gs.ResolveHomeStorage()
	if in.HubOverride != nil {
		if in.HubOverride.Homes != "" {
			resolved.Backend = in.HubOverride.Homes
			resolved.BackendSource = "hub.home_storage.homes"
		}
		if in.HubOverride.Leaf != "" {
			resolved.Leaf = in.HubOverride.Leaf
			resolved.LeafSource = "hub.home_storage.homes_options.leaf"
		}
	}
	// Values are checked where they are used: an unknown value (a typo or
	// the wrong case) fails the start and is never recorded.
	if err := checkResolvedHomeStorage(resolved); err != nil {
		return nil, err
	}
	if resolved.Backend != config.HomeStorageBackendNFS || !in.ExperimentOn {
		if resolved.Backend == config.HomeStorageBackendNFS {
			slog.Warn("Start: home storage nfs is configured but the experiment is off; the agent gets a local home",
				"agent", in.AgentName, "source", resolved.BackendSource, "experiment", experiments.K8sNFSHome)
		}
		if err := writeHomeStorageRecord(in.AgentDir, homeStorageRecord{Backend: config.HomeStorageBackendLocal}); err != nil {
			return nil, fmt.Errorf("recording the agent's home storage: %w", err)
		}
		return localHomeStoragePlan(), nil
	}
	plan, err := newNFSHomeStoragePlan(in, gs, resolved.Leaf)
	if err != nil {
		return nil, err
	}
	if err := writeHomeStorageRecord(in.AgentDir, homeStorageRecord{
		Backend:     config.HomeStorageBackendNFS,
		Leaf:        plan.Leaf,
		ShareID:     plan.ShareID,
		PVClaimName: plan.PVClaimName,
		SubPathRoot: plan.SubPathRoot,
	}); err != nil {
		return nil, fmt.Errorf("recording the agent's home storage: %w", err)
	}
	return plan, nil
}

// checkNFSHomeStart returns an error unless this start may use an NFS home:
// the build supports it, the experiment is on, and the hub agent and project
// IDs are valid.
func checkNFSHomeStart(in homeStorageInput) error {
	if !in.ExperimentOn {
		return homeStorageUnavailable("agent %q has an NFS home but the %s experiment is off", in.AgentName, experiments.K8sNFSHome)
	}
	if !homeStorageNFSAvailable {
		return homeStorageUnavailable("home storage nfs is not available in this version of the broker")
	}
	if !validHomeAgentID(in.AgentID, in.Slug) {
		return homeStorageUnavailable("no agent ID")
	}
	if !shareddirs.ValidProjectID(in.ProjectID) {
		return homeStorageUnavailable("no valid hub project ID")
	}
	if !validHomeSlug(in.Slug) {
		return homeStorageUnavailable("agent name %q is not an agent slug", in.Slug)
	}
	return nil
}

// checkResolvedHomeStorage fails on a resolved backend, or (for nfs) leaf
// mode, that is not a known value, naming the settings key it came from.
func checkResolvedHomeStorage(r config.ResolvedHomeStorage) error {
	source := func(src, fallback string) string {
		if src == "" {
			return fallback
		}
		return src
	}
	switch r.Backend {
	case config.HomeStorageBackendLocal, config.HomeStorageBackendNFS:
	default:
		return fmt.Errorf("%s must be \"local\" or \"nfs\" (got %q)", source(r.BackendSource, "home storage backend"), r.Backend)
	}
	if r.Backend == config.HomeStorageBackendNFS && r.Leaf != config.HomeStorageLeafPod && r.Leaf != config.HomeStorageLeafBroker {
		return fmt.Errorf("%s must be \"pod\" or \"broker\" (got %q)", source(r.LeafSource, "home storage leaf"), r.Leaf)
	}
	return nil
}

// validHomeSlug reports whether slug is an agent slug: non-empty and
// already in the form api.ValidateAgentName produces.
func validHomeSlug(slug string) bool {
	s, err := api.ValidateAgentName(slug)
	return err == nil && s == slug && slug != ""
}

// validSubPathRoot reports whether root is a non-empty subpath root that
// passes the settings rule (config.ValidateSubPathRoot).
func validSubPathRoot(root string) bool {
	return root != "" && config.ValidateSubPathRoot(root) == nil
}

func homeStorageGlobal(gs *config.VersionedSettings) *config.V1HomeStorageConfig {
	if gs == nil || gs.Server == nil {
		return nil
	}
	return gs.Server.EffectiveHomeStorage()
}

// mergeHubHomeStorageSettings overlays operational timing and skeleton options
// from a Hub override onto base (returning a copy so base is never mutated).
// Negative numeric fields are rejected.
func mergeHubHomeStorageSettings(base *config.V1HomeStorageConfig, ov *api.HubHomeStorageOverride) (*config.V1HomeStorageConfig, error) {
	if ov == nil {
		return base, nil
	}
	if ov.StopGraceSeconds < 0 {
		return nil, fmt.Errorf("hub.home_storage.homes_options.stop_grace_seconds must not be negative (got %d)", ov.StopGraceSeconds)
	}
	if ov.TerminationWaitSeconds < 0 {
		return nil, fmt.Errorf("hub.home_storage.homes_options.termination_wait_seconds must not be negative (got %d)", ov.TerminationWaitSeconds)
	}
	if ov.SkeletonMaxBytes < 0 {
		return nil, fmt.Errorf("hub.home_storage.homes_options.skeleton_max_bytes must not be negative (got %d)", ov.SkeletonMaxBytes)
	}
	if ov.StopGraceSeconds == 0 && ov.TerminationWaitSeconds == 0 && ov.SkeletonMaxBytes == 0 {
		return base, nil
	}
	var out config.V1HomeStorageConfig
	if base != nil {
		out = *base
	}
	if ov.StopGraceSeconds > 0 {
		out.StopGraceSeconds = ov.StopGraceSeconds
	}
	if ov.TerminationWaitSeconds > 0 {
		out.TerminationWaitSeconds = ov.TerminationWaitSeconds
	}
	if ov.SkeletonMaxBytes > 0 {
		out.SkeletonMaxBytes = ov.SkeletonMaxBytes
	}
	return &out, nil
}

// homeShareLayout returns the Layout agent homes on nfs resolve on: the
// shared-dir Layout of the project storage Layout built from the global
// settings (config.ResolveProjectStorage and config.ProjectStorageLayout,
// the struct the broker and hub build their Layouts from; homes: nfs uses
// that one share, design one-share homes, ptone/scion#5825). It must be an nfs
// Layout.
func homeShareLayout(gs *config.VersionedSettings, profile string) (projectfs.Layout, error) {
	var srv *config.V1ServerConfig
	if gs != nil {
		srv = gs.Server
	}
	ps, _, err := config.ResolveProjectStorage(srv)
	if err != nil {
		return projectfs.Layout{}, fmt.Errorf("home storage nfs needs usable project storage settings for profile %q: %v", profile, err)
	}
	layout, err := config.ProjectStorageLayout(ps, config.DefaultVolumeMountBase)
	if err != nil {
		return projectfs.Layout{}, fmt.Errorf("home storage nfs needs usable project storage settings for profile %q: %v", profile, err)
	}
	hl := layout.SharedDirLayout()
	if hl.Backend != projectfs.BackendNFS {
		return projectfs.Layout{}, fmt.Errorf("home storage nfs needs the project storage nfs share (server.project_storage backend nfs) for profile %q", profile)
	}
	return hl, nil
}

// newNFSHomeStoragePlan builds the plan for an agent's first start with an
// NFS home, on the project storage share (homeShareLayout): the share and
// claim the agent's shared dirs use.
func newNFSHomeStoragePlan(in homeStorageInput, gs *config.VersionedSettings, leaf string) (*homeStoragePlan, error) {
	hs, err := mergeHubHomeStorageSettings(homeStorageGlobal(gs), in.HubOverride)
	if err != nil {
		return nil, err
	}
	if err := gs.Server.ValidateEffectiveHomeStorage(); err != nil {
		return nil, err
	}
	if err := checkNFSHomeStart(in); err != nil {
		return nil, err
	}
	hl, err := homeShareLayout(gs, in.Profile)
	if err != nil {
		return nil, homeStorageUnavailable("%v", err)
	}
	if hl.Share.PVName == "" {
		return nil, homeStorageUnavailable("home storage nfs needs a claim (shares[0].pv_name) on the project storage share for profile %q: "+
			"without it Kubernetes pods mount the share inline, which NFS homes do not support yet", in.Profile)
	}
	return &homeStoragePlan{
		Backend:     config.HomeStorageBackendNFS,
		Leaf:        leaf,
		ShareID:     hl.Share.ID,
		PVClaimName: hl.Share.PVName,
		SubPathRoot: hl.SubPathRoot,
		MountRoot:   filepath.Dir(hl.HostBase),
		AgentID:     in.AgentID,
		Settings:    hs,
	}, nil
}

// recordedNFSHomeStorage builds the plan for a later start of an agent
// whose record names an NFS home. The recorded share must still be the
// project storage share (homeShareLayout), with the recorded claim.
func recordedNFSHomeStorage(in homeStorageInput, rec *homeStorageRecord) (*homeStoragePlan, error) {
	gs, err := in.LoadSettings()
	if err != nil {
		return nil, fmt.Errorf("loading global settings for home storage: %w", err)
	}
	hs, err := mergeHubHomeStorageSettings(homeStorageGlobal(gs), in.HubOverride)
	if err != nil {
		return nil, err
	}
	if err := gs.Server.ValidateEffectiveHomeStorage(); err != nil {
		return nil, err
	}
	if err := checkNFSHomeStart(in); err != nil {
		return nil, err
	}
	hl, err := homeShareLayout(gs, in.Profile)
	if err != nil {
		return nil, homeStorageUnavailable("recorded home share %s not configured: %v", rec.ShareID, err)
	}
	if hl.Share.ID != rec.ShareID || hl.Share.PVName != rec.PVClaimName {
		return nil, homeStorageUnavailable("recorded home share %s not configured", rec.ShareID)
	}
	return &homeStoragePlan{
		Backend:     config.HomeStorageBackendNFS,
		Leaf:        rec.Leaf,
		ShareID:     rec.ShareID,
		PVClaimName: rec.PVClaimName,
		SubPathRoot: rec.SubPathRoot,
		MountRoot:   filepath.Dir(hl.HostBase),
		AgentID:     in.AgentID,
		Settings:    hs,
	}, nil
}

// errHomeStorageNotConfigured is returned by loadHomeStorageSettings when
// the global settings cannot be loaded and do not mention home storage.
var errHomeStorageNotConfigured = errors.New("global settings could not be loaded and do not mention home storage")

// loadHomeStorageSettings is homeStorageInput.LoadSettings for agent
// starts: the global settings with the hub overlay, never a project's
// settings, as the view of the request ctx (a flat Runtime Broker
// instance's policy replaces the profile tier). A file that does not load
// fails the start only when it mentions home storage (the raw-bytes check
// the shared-dir storage start uses); otherwise it returns
// errHomeStorageNotConfigured, so a broken settings file that never
// configured this feature does not stop agents.
func loadHomeStorageSettings(ctx context.Context) (*config.VersionedSettings, error) {
	gs, _, err := config.LoadGlobalSettingsWithOverlayFor(ctx)
	if err != nil {
		if config.GlobalSettingsMentions("home_storage") {
			return nil, err
		}
		return nil, errHomeStorageNotConfigured
	}
	return checkHomeStorageLoaded(gs)
}

// checkHomeStorageLoaded fails when a global settings file without
// schema_version "1" mentions home storage but gs does not carry it. A
// legacy-format file is converted with its server block kept
// (ptone/scion#3919), so this fires only when no block loads although the
// raw file mentions the key (for example a misplaced or commented-out
// block). It applies to every source of global settings a start uses,
// including the snapshot shared with the shared-dir backend.
func checkHomeStorageLoaded(gs *config.VersionedSettings) (*config.VersionedSettings, error) {
	if gs != nil && (gs.Server == nil || gs.Server.EffectiveHomeStorage() == nil) &&
		config.GlobalSettingsIsLegacyFormat() && config.GlobalSettingsMentions("home_storage") {
		return nil, fmt.Errorf("global settings mention home_storage but it was not loaded (missing schema_version: \"1\"?)")
	}
	return gs, nil
}
