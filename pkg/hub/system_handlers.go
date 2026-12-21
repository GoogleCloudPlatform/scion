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
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
)

// --- 2.1: System Check (Doctor) ---

type DiagnosticResult struct {
	Name    string `json:"name"`
	Status  string `json:"status"` // "pass", "warn", "fail"
	Message string `json:"message"`
}

type systemCheckResponse struct {
	Results      []DiagnosticResult `json:"results"`
	Ready        bool               `json:"ready"`
	GitVersion   string             `json:"gitVersion,omitempty"`
	GitVersionOK bool               `json:"gitVersionOK"`
}

// resolveGitDiagnostic resolves the host git binary once via
// util.GetGitVersionContext and returns the "git" diagnostic alongside the
// parsed version and minimum-version status so both checks always observe the
// same binary without stale caching.
func resolveGitDiagnostic(ctx context.Context) (diag DiagnosticResult, gitVersion string, gitVersionOK bool) {
	version, gitPath, err := util.GetGitVersionContext(ctx)
	if err != nil {
		if gitPath == "" {
			return DiagnosticResult{Name: "git", Status: "fail", Message: "git not found in PATH"}, "", false
		}
		return DiagnosticResult{Name: "git", Status: "warn", Message: "git found but version check failed"}, "", false
	}
	return DiagnosticResult{Name: "git", Status: "pass", Message: "git version " + version},
		version,
		util.CheckGitVersionString(version) == nil
}

func GatherDiagnostics(ctx context.Context, cfg *config.VersionedSettings) []DiagnosticResult {
	results, _, _ := gatherDiagnosticsWithGit(ctx, cfg)
	return results
}

func gatherDiagnosticsWithGit(ctx context.Context, cfg *config.VersionedSettings) ([]DiagnosticResult, string, bool) {
	var results []DiagnosticResult

	// Check git
	gitDiag, gitVersion, gitVersionOK := resolveGitDiagnostic(ctx)
	results = append(results, gitDiag)

	// Check runtime detection and daemon reachability
	availableRuntimes := config.DetectAllLocalRuntimes()
	if len(availableRuntimes) == 0 {
		if _, err := config.DetectLocalRuntime(); err != nil {
			results = append(results, DiagnosticResult{Name: "runtime", Status: "fail", Message: err.Error()})
		} else {
			results = append(results, DiagnosticResult{Name: "runtime", Status: "fail", Message: config.ErrNoLocalRuntime.Error()})
		}
	} else {
		var reachable string
		for _, rt := range availableRuntimes {
			if err := config.CheckRuntimeDaemon(ctx, rt); err == nil {
				reachable = rt
				break
			}
		}
		if reachable != "" {
			results = append(results, DiagnosticResult{Name: "runtime", Status: "pass", Message: fmt.Sprintf("detected runtime: %s", reachable)})
		} else {
			first := availableRuntimes[0]
			results = append(results, DiagnosticResult{
				Name:    "runtime",
				Status:  "fail",
				Message: fmt.Sprintf("%s daemon is not running or not accessible — start the %s daemon and click Re-check", first, first),
			})
		}
	}

	// Check global dir exists
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		results = append(results, DiagnosticResult{Name: "config", Status: "fail", Message: "cannot determine global config directory"})
	} else {
		dir, openErr := scionfs.Open(globalDir, scionfs.Options{Policy: scionfs.PolicyPrivateState})
		switch {
		case errors.Is(openErr, fs.ErrNotExist):
			results = append(results, DiagnosticResult{Name: "config", Status: "warn", Message: "settings.yaml not found — run init"})
		case openErr != nil:
			results = append(results, DiagnosticResult{Name: "config", Status: "fail", Message: fmt.Sprintf("global config directory refused: %v", openErr)})
		default:
			info, statErr := dir.Lstat("settings.yaml")
			_ = dir.Close()
			switch {
			case errors.Is(statErr, fs.ErrNotExist):
				results = append(results, DiagnosticResult{Name: "config", Status: "warn", Message: "settings.yaml not found — run init"})
			case statErr != nil:
				results = append(results, DiagnosticResult{Name: "config", Status: "fail", Message: fmt.Sprintf("cannot inspect settings.yaml: %v", statErr)})
			case !info.Mode().IsRegular():
				results = append(results, DiagnosticResult{Name: "config", Status: "fail", Message: "settings.yaml is not a regular file"})
			default:
				results = append(results, DiagnosticResult{Name: "config", Status: "pass", Message: "settings.yaml found"})
			}
		}
	}

	return results, gitVersion, gitVersionOK
}

func (s *Server) handleSystemCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	if err := assertLoopback(r); err != nil {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, err.Error(), nil)
		return
	}

	results, gitVersion, gitVersionOK := gatherDiagnosticsWithGit(r.Context(), nil)

	ready := true
	for _, res := range results {
		if res.Status == "fail" {
			ready = false
			break
		}
	}

	writeJSON(w, http.StatusOK, systemCheckResponse{
		Results:      results,
		Ready:        ready,
		GitVersion:   gitVersion,
		GitVersionOK: gitVersionOK,
	})
}

// --- 2.2: Runtime GET/PUT ---

type systemRuntimeResponse struct {
	Detected          string   `json:"detected"`
	Configured        string   `json:"configured"`
	Available         bool     `json:"available"`
	AvailableRuntimes []string `json:"availableRuntimes,omitempty"`
}

type putRuntimeRequest struct {
	Runtime string `json:"runtime"`
}

var validRuntimes = map[string]bool{
	"docker":    true,
	"podman":    true,
	"container": true,
}

func (s *Server) handleSystemRuntime(w http.ResponseWriter, r *http.Request) {
	if err := assertLoopback(r); err != nil {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, err.Error(), nil)
		return
	}

	switch r.Method {
	case http.MethodGet:
		s.handleGetRuntime(w, r)
	case http.MethodPut:
		s.handlePutRuntime(w, r)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPut)
	}
}

func (s *Server) handleGetRuntime(w http.ResponseWriter, r *http.Request) {
	detected, detectErr := config.DetectLocalRuntime()
	available := detectErr == nil
	allRuntimes := config.DetectAllLocalRuntimes()

	var configured string
	if ops := s.GetOperationalSettings(); ops != nil {
		// The DB profiles section is authoritative (see handlePutRuntime).
		configured = ops.Snapshot().Profiles[activeProfileName()].Runtime
	} else if globalDir, err := config.GetGlobalDir(); err == nil {
		if vs, loadErr := config.LoadSingleFileVersioned(globalDir); loadErr == nil && vs != nil {
			activeProfile := vs.ActiveProfile
			if activeProfile == "" {
				activeProfile = "default"
			}
			if vs.Profiles != nil {
				if profile, ok := vs.Profiles[activeProfile]; ok {
					configured = profile.Runtime
				}
			}
		}
	}

	writeJSON(w, http.StatusOK, systemRuntimeResponse{
		Detected:          detected,
		Configured:        configured,
		Available:         available,
		AvailableRuntimes: allRuntimes,
	})
}

func (s *Server) handlePutRuntime(w http.ResponseWriter, r *http.Request) {
	var req putRuntimeRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if !validRuntimes[req.Runtime] {
		ValidationError(w, fmt.Sprintf("invalid runtime %q: must be docker, podman, or container", req.Runtime), nil)
		return
	}

	// Profiles are a Layer-1 section. With OperationalSettings the DB row
	// (merged over disk through the settings overlay) is authoritative, so a
	// settings.yaml write would have no effect; write the section instead.
	if ops := s.GetOperationalSettings(); ops != nil {
		if err := s.putRuntimeProfileToDB(r.Context(), ops, activeProfileName(), req.Runtime, updatedByFromRequest(r)); err != nil {
			if errors.Is(err, store.ErrRevisionConflict) {
				writeError(w, http.StatusConflict, ErrCodeConflict, "runtime setting changed concurrently; retry", nil)
				return
			}
			if errors.Is(err, ErrSectionValidation) {
				ValidationError(w, fmt.Sprintf("runtime setting rejected: %v", err), nil)
				return
			}
			slog.Error("PUT system/runtime: failed to update profiles section", "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to save runtime setting", nil)
			return
		}
		s.applyRuntimeChange()
		writeJSON(w, http.StatusOK, systemRuntimeResponse{
			Detected:   req.Runtime,
			Configured: req.Runtime,
			Available:  true,
		})
		return
	}

	globalDir, err := config.GetGlobalDir()
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "cannot determine config directory", nil)
		return
	}

	// Resolve the effective active profile before taking the settings-file
	// lock (LoadEffectiveSettings reads the files without it). The
	// single-file load doesn't merge embedded defaults, so ActiveProfile may
	// be empty there; update the same profile the server reads at startup
	// (e.g. "local" from defaults).
	effectiveActive := activeProfileName()

	// Load, modify and save under the settings-file lock so a concurrent
	// writer (server-config PUT, broker token) is not reverted.
	err = config.LoadModifySaveVersionedSettings(globalDir, func(vs *config.VersionedSettings) error {
		activeProfile := vs.ActiveProfile
		if activeProfile == "" {
			activeProfile = effectiveActive
		}
		if vs.Profiles == nil {
			vs.Profiles = make(map[string]config.V1ProfileConfig)
		}
		profile := vs.Profiles[activeProfile]
		profile.Runtime = req.Runtime
		vs.Profiles[activeProfile] = profile
		return nil
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to save runtime setting", nil)
		return
	}

	s.applyRuntimeChange()

	writeJSON(w, http.StatusOK, systemRuntimeResponse{
		Detected:   req.Runtime,
		Configured: req.Runtime,
		Available:  true,
	})
}

// systemRuntimeProjectPath is the project path the system runtime handlers
// pass to runtime.GetRuntime: the "global" alias, which
// config.ResolveProjectPath maps to the global settings directory. The
// co-located broker resolves its default runtime the same way at startup
// and on a reload (cmd serverRuntimeProjectPath), so the hub never resolves
// a runtime from a project found from the server's working directory
// (ptone/scion#5362).
const systemRuntimeProjectPath = "global"

// applyRuntimeChange updates the image checker and co-located broker runtime
// so they use the newly selected runtime instead of the previously
// configured one.
func (s *Server) applyRuntimeChange() {
	rt := runtime.GetRuntime(systemRuntimeProjectPath, "")
	s.SetLocalImageChecker(rt)

	s.mu.RLock()
	reloadFn := s.runtimeReloadFunc
	s.mu.RUnlock()
	if reloadFn != nil {
		reloadFn()
	}
}

// activeProfileName returns the profile the server resolves at startup:
// the effective settings' configured active profile, or "default". It reads
// ConfiguredActiveProfile, not ActiveProfile, so the settings overlay's
// single-stored-profile fallback never redirects the system-runtime GET or
// PUT onto the only stored profile. The settings are the global ones, like
// the server's startup loads: never a project found from the working
// directory (ptone/scion#5362).
func activeProfileName() string {
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return "default"
	}
	if effective, _, err := config.LoadEffectiveSettings(globalDir); err == nil && effective != nil {
		if active := effective.ConfiguredActiveProfile(); active != "" {
			return active
		}
	}
	return "default"
}

// putRuntimeProfileToDB sets the runtime of the profile named by active in
// the DB-owned profiles section. It merges: the base is the current row, or
// with no row the effective profiles (bootstrap material), so other
// profiles and the active profile's other fields are kept. A managed row's
// image_registry values are kept; a seeded row's or the bootstrap's are
// file copies and are not carried into the managed row, and a change that
// leaves that filtered base as it is writes nothing (ptone/scion#3916).
// The write is CAS on the base revision.
func (s *Server) putRuntimeProfileToDB(ctx context.Context, ops *OperationalSettings, active, rt, updatedBy string) error {
	var baseRev int64 // 0 = create-only when there is no row yet
	var current *store.HubSetting
	row, err := ops.store.GetHubSetting(ctx, "profiles")
	switch {
	case err == nil:
		current, baseRev = row, row.Revision
	case errors.Is(err, store.ErrNotFound):
	default:
		return fmt.Errorf("reading current profiles row: %w", err)
	}
	base, err := profilesFilteredBase(ops, current)
	if err != nil {
		return fmt.Errorf("decoding current profiles row: %w", err)
	}
	profiles := map[string]config.V1ProfileConfig{}
	if err := json.Unmarshal(base, &profiles); err != nil {
		return fmt.Errorf("decoding current profiles row: %w", err)
	}
	if profiles == nil {
		profiles = map[string]config.V1ProfileConfig{}
	}

	profile := profiles[active]
	profile.Runtime = rt
	profiles[active] = profile

	doc, err := json.Marshal(profiles)
	if err != nil {
		return fmt.Errorf("encoding profiles section: %w", err)
	}
	if sameAsFilteredBase(doc, base) {
		return nil
	}
	_, err = ops.Update(ctx, "profiles", doc, updatedBy, baseRev, "managed")
	return err
}

// updatedByFromRequest returns the caller's email for settings audit
// fields, or "" when the request carries no identity.
func updatedByFromRequest(r *http.Request) string {
	if user := GetUserIdentityFromContext(r.Context()); user != nil {
		return user.Email()
	}
	return ""
}

// --- 2.2b: Registry PUT ---

type putRegistryRequest struct {
	ImageRegistry string `json:"image_registry"`
}

type putRegistryResponse struct {
	ImageRegistry string `json:"image_registry"`
}

func (s *Server) handleSystemRegistry(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		MethodNotAllowed(w, http.MethodPut)
		return
	}

	if err := assertLoopback(r); err != nil {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, err.Error(), nil)
		return
	}

	var req putRegistryRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if req.ImageRegistry == "" {
		ValidationError(w, "image_registry must not be empty", nil)
		return
	}

	// image_registry is a Layer-1 key (endpoints section). With
	// OperationalSettings the DB row is authoritative and a settings.yaml
	// write would have no effect, so write the section instead.
	if ops := s.GetOperationalSettings(); ops != nil {
		// Merged on the current endpoints row: only image_registry
		// changes, and the row revision read is the CAS base.
		value, err := json.Marshal(req.ImageRegistry)
		if err != nil {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to save image registry setting", nil)
			return
		}
		sent := map[string]json.RawMessage{"image_registry": value}
		reqDoc, err := json.Marshal(sent)
		if err != nil {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to save image registry setting", nil)
			return
		}
		// The image_registry rule applies (ptone/scion#3916): a value
		// equal to the one GET shows for an unsaved key is not stored, and
		// a save that leaves the filtered base as it is writes nothing, so
		// a seeded row keeps its origin and revision.
		var filteredBase json.RawMessage
		doc, baseRev, err := mergeSectionOnCurrentWith(r.Context(), ops, "endpoints", reqDoc,
			&fieldPresence{raw: sent}, endpointsMergeOptions(ops, &filteredBase))
		if err != nil {
			slog.Error("PUT system/registry: failed to build endpoints document", "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to save image registry setting", nil)
			return
		}
		if sameAsFilteredBase(doc, filteredBase) {
			writeJSON(w, http.StatusOK, putRegistryResponse(req))
			return
		}
		if _, err := ops.Update(r.Context(), "endpoints", doc, updatedByFromRequest(r), baseRev, "managed"); err != nil {
			if errors.Is(err, store.ErrRevisionConflict) {
				writeError(w, http.StatusConflict, ErrCodeConflict, "image registry setting changed concurrently; retry", nil)
				return
			}
			if errors.Is(err, ErrSectionValidation) {
				ValidationError(w, fmt.Sprintf("image registry setting rejected: %v", err), nil)
				return
			}
			slog.Error("PUT system/registry: failed to update endpoints section", "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to save image registry setting", nil)
			return
		}
		writeJSON(w, http.StatusOK, putRegistryResponse(req))
		return
	}

	globalDir, err := config.GetGlobalDir()
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "cannot determine config directory", nil)
		return
	}

	// Load, modify and save under the settings-file lock.
	if err := config.LoadModifySaveVersionedSettings(globalDir, func(vs *config.VersionedSettings) error {
		vs.ImageRegistry = req.ImageRegistry
		return nil
	}); err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to save image registry setting", nil)
		return
	}

	writeJSON(w, http.StatusOK, putRegistryResponse(req))
}

// --- 2.3: Onboarding Status ---

type OnboardingStatus struct {
	Initialized         bool   `json:"initialized"`
	IdentitySet         bool   `json:"identitySet"`
	RuntimeOK           bool   `json:"runtimeOK"`
	HarnessesSeeded     bool   `json:"harnessesSeeded"`
	HasWorkspace        bool   `json:"hasWorkspace"`
	Complete            bool   `json:"complete"`
	EmbeddedBrokerID    string `json:"embeddedBrokerID,omitempty"`
	ImageRegistry       string `json:"imageRegistry,omitempty"`
	BuildAvailable      bool   `json:"buildAvailable"`
	GCPProjectID        string `json:"gcpProjectId,omitempty"`
	GitVersion          string `json:"gitVersion,omitempty"`
	GitVersionOK        bool   `json:"gitVersionOK"`
	GCloudADCAvailable  bool   `json:"gcloudADCAvailable"`
	AutoInjectGcloudADC bool   `json:"autoInjectGcloudADC"`
	Workstation         bool   `json:"workstation"`

	// ImageRegistrySource is the layer ImageRegistry comes from
	// (config.ImageRegistrySource: node_env, hub_db, file or default).
	ImageRegistrySource string `json:"imageRegistrySource,omitempty"`
	// ImageRegistrySaveable is the value the setup wizard may pre-fill and
	// save: the saved hub value, else the settings-file value, never a node
	// env (ptone/scion#3916).
	ImageRegistrySaveable string `json:"imageRegistrySaveable,omitempty"`
	// ImageRegistrySuggestion is the channel-aware default image registry
	// suggested when no registry is configured (empty for channels without
	// published public images, such as nightly). Always serialized so the
	// frontend can distinguish an explicit empty suggestion from an older hub.
	ImageRegistrySuggestion string `json:"imageRegistrySuggestion"`
	// ImageTag is the effective hub-scope image tag applied to bundled
	// scion-* images (for example a release version like v0.4.0-preview.3),
	// or empty when images keep their default :latest tag.
	ImageTag string `json:"imageTag,omitempty"`
}

// harnessesSeeded reports whether at least one active global harness config
// exists: the rows the setup wizard's harness step lists, the same query as
// its request (GET /api/v1/harness-configs?scope=global&status=active). A
// directory under globalDir/harness-configs with no row does not count when
// bootstrap could have created one.
//
// Where no row can be created for the directory, the directory counts (a
// subdirectory holding config.yaml), so the onboarding status is never held
// incomplete on a hub that cannot seed: without a store, without a storage
// backend (bootstrap skips) and after a bootstrap, workstation or hosted,
// that could not load the built-in seed ledger. A store error also falls
// back to the directory rather than reading as not seeded.
func (s *Server) harnessesSeeded(ctx context.Context, globalDir string) bool {
	hcDir := filepath.Join(globalDir, "harness-configs")
	if s.store == nil {
		return countHarnessConfigDirs(hcDir) > 0
	}
	result, err := s.store.ListHarnessConfigs(ctx, store.HarnessConfigFilter{
		Scope:  store.HarnessConfigScopeGlobal,
		Status: store.HarnessConfigStatusActive,
	}, store.ListOptions{Limit: 1, SkipTotalCount: true})
	if err != nil {
		// The UI polls this status: WARN once per failure streak.
		logf := s.resourceLog.Debug
		if !s.harnessListWarned.Swap(true) {
			logf = s.resourceLog.Warn
		}
		logf("onboarding status: listing harness configs failed; counting the harness-configs directory",
			"dir", hcDir, "error", err)
		return countHarnessConfigDirs(hcDir) > 0
	}
	s.harnessListWarned.Store(false)
	if result != nil && len(result.Items) > 0 {
		return true
	}
	if s.GetStorage() == nil || s.harnessSeedLedgerFailed.Load() {
		return countHarnessConfigDirs(hcDir) > 0
	}
	return false
}

// hasUserWorkspace reports whether at least one user project exists in the
// store, excluding the Hub's built-in global project (isGlobalHubProject).
// Because project slugs are unique, at most one row can hold the global slug,
// so a Limit of 2 always sees a non-global project when one exists.
func (s *Server) hasUserWorkspace(ctx context.Context) bool {
	if s.store == nil {
		return false
	}
	page, err := s.store.ListProjectSummaries(ctx, store.ProjectFilter{}, store.ListOptions{
		Limit:          2,
		SkipTotalCount: true,
	})
	if err != nil || page == nil {
		return false
	}
	for i := range page.Items {
		if !isGlobalHubProject(page.Items[i].Slug) {
			return true
		}
	}
	return false
}

func (s *Server) computeOnboardingStatus(ctx context.Context) OnboardingStatus {
	var status OnboardingStatus

	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return status
	}

	// Initialized: settings.yaml exists
	settingsPath := config.GetSettingsPath(globalDir)
	status.Initialized = settingsPath != ""

	// IdentitySet: dev auth has a non-default username
	if status.Initialized {
		if vs, loadErr := config.LoadSingleFileVersioned(globalDir); loadErr == nil && vs != nil {
			if vs.Server != nil && vs.Server.Auth != nil {
				auth := vs.Server.Auth
				status.IdentitySet = auth.DisplayName != "" || auth.Email != "" || auth.Username != ""
			}
		}
	}

	// RuntimeOK: a runtime is detected and reachable
	_, detectErr := config.DetectLocalRuntime()
	status.RuntimeOK = detectErr == nil

	status.HarnessesSeeded = s.harnessesSeeded(ctx, globalDir)

	// HasWorkspace: at least one non-global project in the store
	status.HasWorkspace = s.hasUserWorkspace(ctx)

	// Complete: core workstation setup is ready and either web identity is
	// configured or a user project already exists (e.g. CLI-initialized).
	status.Complete = status.Initialized && status.RuntimeOK && status.HarnessesSeeded && (status.IdentitySet || status.HasWorkspace)

	status.EmbeddedBrokerID = s.GetEmbeddedBrokerID()

	// ImageRegistry: the hub-scope value and its layer, plus the value the
	// wizard may save (never a node env).
	resolved := s.hubScopeImageRegistry()
	// Shown, never saved from here: redacted (config.RedactImageRegistry).
	status.ImageRegistry = config.RedactImageRegistry(resolved.Value)
	status.ImageRegistrySource = string(resolved.Source)
	if ops := s.GetOperationalSettings(); ops != nil {
		status.ImageRegistrySaveable = shownImageRegistry(ops)
	} else {
		status.ImageRegistrySaveable = fileImageRegistryWithoutOps()
	}
	status.ImageRegistrySuggestion = config.DefaultImageRegistryForVersion(version.Version)
	status.ImageTag = s.hubScopeImageTag()

	// BuildAvailable: true only if the build script can be resolved
	status.BuildAvailable = resolveBuildScript() != ""

	if s.config.GCPProjectID != "" {
		status.GCPProjectID = s.config.GCPProjectID
	}

	// GitVersion: report installed git version and whether it meets the worktree requirement
	if gitVersion, _, err := util.GetGitVersionContext(ctx); err == nil {
		status.GitVersion = gitVersion
		status.GitVersionOK = util.CheckGitVersionString(gitVersion) == nil
	} else {
		status.GitVersion = "not found"
		status.GitVersionOK = false
	}

	// GCloudADCAvailable: check if host has gcloud ADC file
	if home, hErr := os.UserHomeDir(); hErr == nil {
		adcPath := filepath.Join(home, ".config", "gcloud", "application_default_credentials.json")
		if _, err := os.Stat(adcPath); err == nil {
			status.GCloudADCAvailable = true
		}
	}

	// AutoInjectGcloudADC: read current setting value
	if vs, loadErr := config.LoadSingleFileVersioned(globalDir); loadErr == nil && vs != nil {
		status.AutoInjectGcloudADC = vs.AutoInjectGcloudADC
	}

	// Workstation: whether the server is running in workstation mode
	status.Workstation = s.workstation

	return status
}

func (s *Server) handleSystemStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	if err := assertLoopback(r); err != nil {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, err.Error(), nil)
		return
	}

	status := s.computeOnboardingStatus(r.Context())
	writeJSON(w, http.StatusOK, status)
}

// --- 2.4: System Init ---

type systemInitRequest struct {
	Harnesses []string `json:"harnesses"`
}

type systemInitResponse struct {
	OK          bool `json:"ok"`
	Initialized bool `json:"initialized"`
}

func (s *Server) handleSystemInit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	if err := assertLoopback(r); err != nil {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, err.Error(), nil)
		return
	}

	var req systemInitRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	var selected []string
	for _, name := range req.Harnesses {
		if name = strings.TrimSpace(name); name != "" {
			selected = append(selected, name)
		}
	}

	if len(selected) == 0 {
		ValidationError(w, "at least one harness must be specified", nil)
		return
	}

	allNames := harness.AllHarnessNames()
	allowed := make(map[string]bool, len(allNames))
	for _, n := range allNames {
		allowed[n] = true
	}

	for _, name := range selected {
		if !allowed[name] {
			ValidationError(w, fmt.Sprintf("unknown harness %q", name), nil)
			return
		}
	}

	// Partition requested harnesses into catalog-based and embed-only.
	// Embed-only harnesses (e.g. Gemini) are handled by the SeedHarnessConfig
	// loop in InitMachine and must not appear in SelectedHarnessConfigs, which
	// only searches the bundled catalog.
	embedOnlyNames := make(map[string]bool)
	var embedOnlyInstances []api.Harness
	for _, h := range harness.EmbedOnlyHarnesses() {
		embedOnlyNames[h.Name()] = true
		for _, name := range selected {
			if h.Name() == name {
				embedOnlyInstances = append(embedOnlyInstances, h)
				break
			}
		}
	}

	catalogNames := []string{}
	for _, name := range selected {
		if !embedOnlyNames[name] {
			catalogNames = append(catalogNames, name)
		}
	}

	opts := config.InitMachineOpts{
		SelectedHarnessConfigs: catalogNames,
	}
	if err := config.InitMachine(embedOnlyInstances, opts); err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			fmt.Sprintf("initialization failed: %s", err.Error()), nil)
		return
	}

	// Clean up harness configs that were NOT selected: remove from disk and
	// from the Hub DB so a previous init's choices don't linger.
	s.cleanupUnselectedHarnessConfigs(r.Context(), selected)

	writeJSON(w, http.StatusOK, systemInitResponse{OK: true, Initialized: true})
}

// cleanupUnselectedHarnessConfigs removes harness configs that are not in
// the selected list from both disk and the Hub database.
func (s *Server) cleanupUnselectedHarnessConfigs(ctx context.Context, selected []string) {
	selectedSet := make(map[string]bool, len(selected))
	for _, name := range selected {
		selectedSet[name] = true
	}

	// Remove unselected harness-config directories from disk without following
	// symlinks inside ~/.scion/harness-configs.
	globalDir, err := config.GetGlobalDir()
	if err == nil {
		hcDir, openErr := scionfs.OpenBelow(globalDir, "harness-configs", scionfs.Options{
			Policy: scionfs.PolicyPrivateState,
		})
		if openErr != nil {
			if !errors.Is(openErr, fs.ErrNotExist) {
				slog.Warn("cleanupUnselectedHarnessConfigs: refusing harness-configs dir", "error", openErr)
			}
		} else {
			defer func() { _ = hcDir.Close() }()
			entries, readErr := hcDir.ReadDir(".")
			if readErr == nil {
				for _, e := range entries {
					if !e.IsDir() || scionfs.IsSymlinkOrReparse(e.Type()) {
						continue
					}
					if !selectedSet[e.Name()] {
						if err := hcDir.RemoveAll(e.Name()); err != nil {
							slog.Warn("cleanupUnselectedHarnessConfigs: failed to remove dir", "name", e.Name(), "error", err)
						}
					}
				}
			}
		}
	}

	// Remove unselected global harness-config records from the Hub DB.
	if s.store != nil {
		configs, err := s.store.ListHarnessConfigs(ctx, store.HarnessConfigFilter{
			Scope: store.HarnessConfigScopeGlobal,
		}, store.ListOptions{Limit: 200})
		if err != nil {
			slog.Warn("cleanupUnselectedHarnessConfigs: failed to list configs", "error", err)
			return
		}
		deletedAny := false
		for _, hc := range configs.Items {
			if !selectedSet[hc.Name] {
				if err := s.store.DeleteHarnessConfig(ctx, hc.ID); err != nil {
					slog.Warn("cleanupUnselectedHarnessConfigs: failed to delete config", "name", hc.Name, "id", hc.ID, "error", err)
				} else {
					deletedAny = true
				}
			}
		}
		if deletedAny {
			refreshPackageHarnessIcons(s, ctx)
		}
	}
}

// --- 4.1: Image Pull ---

type imagePullRequest struct {
	Harnesses []string `json:"harnesses"`
}

type imagePullResponse struct {
	JobID string `json:"jobId"`
}

// systemImagePuller is the signature of runtime.PullImages.
type systemImagePuller func(ctx context.Context, rt runtime.Runtime, harnesses []string, registry, tag string, onEvent func(runtime.PullResult)) error

func (s *Server) handleSystemImagesPull(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	if err := assertLoopback(r); err != nil {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, err.Error(), nil)
		return
	}

	if !s.imagePullActive.CompareAndSwap(false, true) {
		writeError(w, http.StatusConflict, ErrCodeConflict, "a pull is already in progress", nil)
		return
	}

	var req imagePullRequest
	if err := readJSON(r, &req); err != nil {
		s.imagePullActive.Store(false)
		BadRequest(w, "invalid request body")
		return
	}

	if len(req.Harnesses) == 0 {
		s.imagePullActive.Store(false)
		ValidationError(w, "at least one harness must be specified", nil)
		return
	}

	registry := s.resolveImageRegistry()
	// The harness images take the hub-scope image_tag (ptone/scion#6625);
	// "" when none applies (imageTagStateOf).
	imageTag := s.hubScopeImageTag()
	if registry == "" {
		s.imagePullActive.Store(false)
		writeError(w, http.StatusUnprocessableEntity, ErrCodeUnprocessable, "image_registry is not configured — run 'scion config set --global image_registry <registry>' or reinstall via Homebrew", nil)
		return
	}

	jobID := api.NewUUID()

	rt := runtime.GetRuntime(systemRuntimeProjectPath, "")

	requestedHarnesses := req.Harnesses
	pull := s.systemImagePull
	if pull == nil {
		pull = runtime.PullImages
	}

	go func() {
		defer s.imagePullActive.Store(false)
		if err := pull(s.ctx, rt, requestedHarnesses, registry, imageTag, func(pr runtime.PullResult) {
			s.events.PublishRaw("system.images."+jobID, pr)
		}); err != nil {
			s.events.PublishRaw("system.images."+jobID, map[string]string{
				"status": "error",
				"error":  err.Error(),
			})
		}
		s.syncImageStatusAfterPull(s.ctx, requestedHarnesses)
	}()

	writeJSON(w, http.StatusOK, imagePullResponse{JobID: jobID})
}

// syncImageStatusAfterPull updates the image_status of harness-configs
// matching the pulled harnesses so the DB reflects newly-pulled images.
func (s *Server) syncImageStatusAfterPull(ctx context.Context, harnesses []string) {
	for _, h := range harnesses {
		configs, err := s.store.ListHarnessConfigs(ctx, store.HarnessConfigFilter{
			Harness: h,
			Status:  store.HarnessConfigStatusActive,
		}, store.ListOptions{Limit: 100})
		if err != nil {
			slog.Error("syncImageStatusAfterPull: list failed", "harness", h, "error", err)
			continue
		}
		for i := range configs.Items {
			hc := &configs.Items[i]
			image := effectiveHarnessConfigImage(hc)
			if image == "" {
				continue
			}
			s.checkAndUpdateImageStatus(ctx, hc.ID, image)
		}
	}
}

// --- 4.2: Image Build ---

type imageBuildRequest struct {
	Harnesses []string `json:"harnesses"`
}

type imageBuildLogEvent struct {
	Type string `json:"type"` // "log"
	Line string `json:"line"`
}

// imageBuildLogMaxLine caps how many bytes of a single build-log line are
// published. Longer lines are truncated, not fatal: the rest of the line is
// read and discarded so the build keeps running.
const imageBuildLogMaxLine = 1 << 20

// imageBuildLogTruncatedFmt is appended (with imageBuildLogMaxLine) to a
// build-log line that was cut at imageBuildLogMaxLine bytes.
const imageBuildLogTruncatedFmt = " ... [line truncated at %d bytes]"

// imageBuildLogReadBuf is the bufio.Reader size streamBuildLog reads with;
// lines longer than this arrive from ReadLine in several fragments.
const imageBuildLogReadBuf = 4096

// streamBuildLog reads r line by line and calls emit for each line, without
// the "\n" or "\r\n" terminator (a lone trailing "\r" on a final line with
// no "\n" is kept). A line longer than imageBuildLogMaxLine is cut at that
// length and marked as truncated. streamBuildLog reads r until EOF so that a
// child process writing to r never blocks on a full pipe. On any other read
// error it emits the pending partial line, makes a best-effort attempt to
// discard what is left (a reader that keeps failing ends this at once; for a
// pipe the realistic case is os.ErrClosed) and returns the error.
func streamBuildLog(r io.Reader, emit func(string)) error {
	br := bufio.NewReaderSize(r, imageBuildLogReadBuf)
	var line []byte
	truncated := false
	flush := func() {
		text := string(line)
		if truncated {
			text += fmt.Sprintf(imageBuildLogTruncatedFmt, imageBuildLogMaxLine)
		}
		emit(text)
		line = line[:0]
		truncated = false
	}
	for {
		frag, isPrefix, err := br.ReadLine()
		if err != nil {
			if len(line) > 0 || truncated {
				flush()
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			_, _ = io.Copy(io.Discard, br)
			return err
		}
		if room := imageBuildLogMaxLine - len(line); len(frag) > room {
			frag = frag[:room]
			truncated = true
		}
		line = append(line, frag...)
		if !isPrefix {
			flush()
		}
	}
}

// imageBuildSubject returns the event subject for an image build's output.
// Build output is delivered on the requesting user's own subject
// (user.<userID>.images.<jobID>) rather than a shared system.* subject, so
// only the session that started the build can subscribe to it: SSE
// authorization admits user.<id>.* subjects only for that same user.
func imageBuildSubject(userID, jobID string) string {
	return "user." + userID + ".images." + jobID
}

func resolveBuildScript() string {
	var path string
	if root := os.Getenv("SCION_ROOT"); root != "" {
		path = filepath.Join(root, "image-build", "scripts", "build-images.sh")
	} else if exe, err := os.Executable(); err == nil {
		path = filepath.Join(filepath.Dir(exe), "..", "image-build", "scripts", "build-images.sh")
	}
	if path == "" {
		return ""
	}
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	return path
}

// bundledHarnessBuildImagesFromFS maps each bundled harness directory in hfs
// that ships a Dockerfile to the image configured in its config.yaml.
func bundledHarnessBuildImagesFromFS(hfs fs.FS) map[string]string {
	entries, err := fs.ReadDir(hfs, ".")
	if err != nil {
		return nil
	}
	images := make(map[string]string, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if _, err := fs.Stat(hfs, name+"/Dockerfile"); err != nil {
			continue
		}
		data, err := fs.ReadFile(hfs, name+"/config.yaml")
		if err != nil {
			continue
		}
		cfg, err := config.ParseHarnessConfigYAML(data)
		if err != nil {
			continue
		}
		if img := strings.TrimSpace(cfg.Image); img != "" {
			images[name] = img
		}
	}
	return images
}

var bundledHarnessBuildImages = sync.OnceValue(func() map[string]string {
	return bundledHarnessBuildImagesFromFS(harness.HarnessesFS())
})

func (s *Server) handleSystemImagesBuild(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	if err := assertLoopback(r); err != nil {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, err.Error(), nil)
		return
	}

	// Build output is scoped to the requesting user's subject, so a build
	// needs a user identity to address it to.
	requester := GetUserIdentityFromContext(r.Context())
	if requester == nil || requester.ID() == "" {
		writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized, "a user session is required to start an image build", nil)
		return
	}

	if !s.imageBuildActive.CompareAndSwap(false, true) {
		writeError(w, http.StatusConflict, ErrCodeConflict, "a build is already in progress", nil)
		return
	}
	buildStarted := false
	defer func() {
		if !buildStarted {
			s.imageBuildActive.Store(false)
		}
	}()

	_, detectErr := config.DetectLocalRuntime()
	if detectErr != nil {
		writeError(w, http.StatusServiceUnavailable, ErrCodeInternalError, "no container runtime available", nil)
		return
	}

	var req imageBuildRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if len(req.Harnesses) == 0 {
		ValidationError(w, "at least one harness must be specified", nil)
		return
	}

	allowed := bundledHarnessBuildImages()
	for _, h := range req.Harnesses {
		if _, ok := allowed[h]; !ok {
			ValidationError(w, fmt.Sprintf("unknown harness %q", h), nil)
			return
		}
	}

	buildScript := resolveBuildScript()
	if buildScript == "" {
		writeError(w, http.StatusUnprocessableEntity, ErrCodeUnprocessable, "local builds require a source checkout; use image pull instead", map[string]interface{}{"buildUnavailable": true})
		return
	}

	buildStarted = true
	jobID := api.NewUUID()
	subject := imageBuildSubject(requester.ID(), jobID)
	requestedHarnesses := req.Harnesses

	go func() {
		defer s.imageBuildActive.Store(false)
		s.runImageBuild(s.ctx, subject, buildScript, requestedHarnesses)
	}()

	writeJSON(w, http.StatusOK, imagePullResponse{JobID: jobID})
}

// runImageBuild runs the build script and publishes its output, line by line,
// followed by per-image completion events, on subject. It blocks until the
// script exits.
func (s *Server) runImageBuild(ctx context.Context, subject, buildScript string, harnesses []string) {
	cmd := exec.CommandContext(ctx, buildScript, "--target", "harnesses")
	cmd.Dir = filepath.Dir(buildScript)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		slog.Error("build: stdout pipe failed", "error", err)
		s.events.PublishRaw(subject, imageBuildLogEvent{Type: "log", Line: "error: " + err.Error()})
		return
	}
	cmd.Stderr = cmd.Stdout

	if err := cmd.Start(); err != nil {
		slog.Error("build: start failed", "error", err)
		s.events.PublishRaw(subject, imageBuildLogEvent{Type: "log", Line: "error: " + err.Error()})
		return
	}

	if err := streamBuildLog(stdout, func(line string) {
		s.events.PublishRaw(subject, imageBuildLogEvent{Type: "log", Line: line})
	}); err != nil {
		slog.Error("build: reading build log failed", "error", err)
		s.events.PublishRaw(subject, imageBuildLogEvent{Type: "log", Line: "error reading build log: " + err.Error()})
	}

	if err := cmd.Wait(); err != nil {
		s.events.PublishRaw(subject, imageBuildLogEvent{Type: "log", Line: "build failed: " + err.Error()})
	} else {
		s.publishImageBuildCompletion(subject, harnesses, bundledHarnessBuildImages())
	}
}

func (s *Server) publishImageBuildCompletion(subject string, harnesses []string, images map[string]string) {
	for _, h := range harnesses {
		image := images[h]
		if image == "" {
			image = "scion-" + h + ":latest"
		}
		s.events.PublishRaw(subject, map[string]string{
			"image":  image,
			"status": "done",
		})
	}
	s.events.PublishRaw(subject, imageBuildLogEvent{Type: "log", Line: "build complete"})
}

// --- 5.2: Filesystem Endpoints ---

type fsListEntry struct {
	Name  string `json:"name"`
	IsDir bool   `json:"isDir"`
	IsGit bool   `json:"isGit,omitempty"`
}

type fsListResponse struct {
	Path    string        `json:"path"`
	Entries []fsListEntry `json:"entries"`
}

func (s *Server) handleFSList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	if err := assertLoopback(r); err != nil {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, err.Error(), nil)
		return
	}

	dirPath := r.URL.Query().Get("path")
	if dirPath == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "cannot determine home directory", nil)
			return
		}
		dirPath = home
	}

	resolved, err := filepath.EvalSymlinks(dirPath)
	if err != nil {
		resolved = filepath.Clean(dirPath)
	} else {
		resolved = filepath.Clean(resolved)
	}
	if !filepath.IsAbs(resolved) {
		if resolved, err = filepath.Abs(resolved); err != nil {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "cannot resolve absolute path", nil)
			return
		}
	}

	home, err := os.UserHomeDir()
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "cannot determine home directory", nil)
		return
	}
	sep := string(filepath.Separator)
	if !pathEqual(resolved, home) && !pathHasPrefix(resolved, home+sep) {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, "path must be within the home directory", nil)
		return
	}

	rawEntries, err := os.ReadDir(resolved)
	if err != nil {
		if os.IsNotExist(err) {
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "directory not found", nil)
			return
		}
		writeError(w, http.StatusForbidden, ErrCodeForbidden, "cannot read directory", nil)
		return
	}

	var entries []fsListEntry
	for _, e := range rawEntries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		entry := fsListEntry{
			Name:  name,
			IsDir: e.IsDir(),
		}
		if e.IsDir() {
			gitPath := filepath.Join(resolved, name, ".git")
			if _, err := os.Stat(gitPath); err == nil {
				entry.IsGit = true
			}
		}
		entries = append(entries, entry)
	}

	writeJSON(w, http.StatusOK, fsListResponse{
		Path:    resolved,
		Entries: entries,
	})
}

type fsMkdirRequest struct {
	Parent string `json:"parent"`
	Name   string `json:"name"`
}

type fsMkdirResponse struct {
	Path string `json:"path"`
}

func (s *Server) handleFSMkdir(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	if err := assertLoopback(r); err != nil {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, err.Error(), nil)
		return
	}

	var req fsMkdirRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if req.Parent == "" || req.Name == "" {
		ValidationError(w, "parent and name are required", nil)
		return
	}

	if strings.ContainsAny(req.Name, "/\\") || req.Name == "." || req.Name == ".." {
		ValidationError(w, "name must not contain path separators or be . or ..", nil)
		return
	}

	resolved, err := filepath.EvalSymlinks(req.Parent)
	if err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeValidationError, "parent directory does not exist", nil)
		return
	}
	resolved = filepath.Clean(resolved)
	if !filepath.IsAbs(resolved) {
		if resolved, err = filepath.Abs(resolved); err != nil {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "cannot resolve absolute path", nil)
			return
		}
	}

	home, err := os.UserHomeDir()
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "cannot determine home directory", nil)
		return
	}
	sep := string(filepath.Separator)
	if !pathEqual(resolved, home) && !pathHasPrefix(resolved, home+sep) {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, "parent must be within the home directory", nil)
		return
	}

	managedRoot, _ := managedProjectRoot()
	if managedRoot != "" {
		cleanManaged := filepath.Clean(managedRoot)
		if pathHasPrefix(resolved, cleanManaged+string(filepath.Separator)) || pathEqual(resolved, cleanManaged) {
			ValidationError(w, "cannot create directories inside the Scion managed directory", nil)
			return
		}
	}

	newPath := filepath.Join(resolved, req.Name)
	if err := os.Mkdir(newPath, 0755); err != nil {
		if os.IsExist(err) {
			writeError(w, http.StatusConflict, ErrCodeConflict, "directory already exists", nil)
			return
		}
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to create directory", nil)
		return
	}

	writeJSON(w, http.StatusOK, fsMkdirResponse{Path: newPath})
}

type fsValidatePathRequest struct {
	Path string `json:"path"`
}

type fsValidatePathResponse struct {
	PathClass
	Error string `json:"error,omitempty"`
}

// handleFSValidatePath classifies a candidate path for linked-project creation.
// Intentionally no home-directory fence: linked projects may reference directories
// anywhere on disk (e.g. external drives, /opt projects). Safety is enforced by
// ClassifyPath's managed-path overlap check and the assertLoopback guard.
func (s *Server) handleFSValidatePath(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	if err := assertLoopback(r); err != nil {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, err.Error(), nil)
		return
	}

	var req fsValidatePathRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "invalid request body")
		return
	}

	if req.Path == "" {
		ValidationError(w, "path is required", nil)
		return
	}

	managedRoot, _ := managedProjectRoot()

	pc, err := ClassifyPath(r.Context(), s.store, req.Path, managedRoot)
	if err != nil {
		slog.Warn("fs/validate-path: classify error", "path", req.Path, "error", err)
	}

	resp := fsValidatePathResponse{PathClass: pc}

	if pc.IsManaged {
		resp.Error = "This path is inside the Scion managed directory and cannot be linked"
	}

	writeJSON(w, http.StatusOK, resp)
}

// --- Apple DNS ---

type appleDNSResponse struct {
	Configured bool   `json:"configured"`
	Hostname   string `json:"hostname"`
	IP         string `json:"ip"`
	Error      string `json:"error,omitempty"`
}

func (s *Server) handleAppleDNS(w http.ResponseWriter, r *http.Request) {
	if err := assertLoopback(r); err != nil {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, err.Error(), nil)
		return
	}

	switch r.Method {
	case http.MethodGet:
		s.handleAppleDNSStatus(w, r)
	case http.MethodPost:
		s.handleAppleDNSSetup(w, r)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

func (s *Server) handleAppleDNSStatus(w http.ResponseWriter, r *http.Request) {
	exists, err := runtime.AppleDNSRuleExists(r.Context(), runtime.AppleDNSHostname)
	resp := appleDNSResponse{
		Configured: err == nil && exists,
		Hostname:   runtime.AppleDNSHostname,
		IP:         runtime.AppleDNSIP,
	}
	if err != nil {
		resp.Error = err.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAppleDNSSetup(w http.ResponseWriter, r *http.Request) {
	_, err := runtime.EnsureAppleDNS(r.Context(), runtime.AppleDNSHostname, runtime.AppleDNSIP)
	resp := appleDNSResponse{
		Configured: err == nil,
		Hostname:   runtime.AppleDNSHostname,
		IP:         runtime.AppleDNSIP,
	}
	if err != nil {
		resp.Error = err.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

// --- Workstation Settings ---

// workstationSettingsRequest is the payload for PATCH /api/v1/system/workstation-settings.
type workstationSettingsRequest struct {
	AutoInjectGcloudADC *bool `json:"auto_inject_gcloud_adc,omitempty"`
}

// handleWorkstationSettings handles PATCH /api/v1/system/workstation-settings.
func (s *Server) handleWorkstationSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPatch {
		MethodNotAllowed(w, http.MethodPatch)
		return
	}

	var req workstationSettingsRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Invalid request body", nil)
		return
	}

	if req.AutoInjectGcloudADC == nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "No settings provided", nil)
		return
	}

	globalDir, err := config.GetGlobalDir()
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to resolve settings directory", nil)
		return
	}

	// Edit settings.yaml in place under the settings lock (LockSettingsDir)
	// (not s.mu: the server-config PUT holds the file lock across DB writes
	// that take s.mu, so taking them in the other order could deadlock).
	// false removes the key, matching the server-config PUT's omitempty
	// handling.
	edit := config.SettingsPathEdit{Path: []string{"auto_inject_gcloud_adc"}, Value: true}
	if !*req.AutoInjectGcloudADC {
		edit = config.SettingsPathEdit{Path: []string{"auto_inject_gcloud_adc"}, Delete: true}
	}
	err = func() error {
		lock, err := config.LockSettingsDir(globalDir)
		if err != nil {
			return err
		}
		defer lock.Unlock()
		staged, err := config.PrepareSettingsPathEdits(globalDir, []config.SettingsPathEdit{edit})
		if err != nil {
			return err
		}
		return staged.Commit(lock)
	}()
	if err != nil {
		slog.Error("Failed to write workstation settings", "error", err)
		if errors.Is(err, config.ErrSettingsPathEditUnsupported) {
			writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError,
				"settings.yaml cannot be edited in place (it uses YAML anchors/aliases or is JSON); edit the file by hand", nil)
			return
		}
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to write settings file", nil)
		return
	}

	slog.Info("Workstation settings updated",
		"auto_inject_gcloud_adc", *req.AutoInjectGcloudADC,
	)

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"auto_inject_gcloud_adc": *req.AutoInjectGcloudADC,
	})
}
