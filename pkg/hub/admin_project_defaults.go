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
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// handleAdminProjectDefaults handles GET/PUT /api/v1/admin/project-defaults.
//
// GET returns the current project defaults (merged with compiled defaults).
// PUT accepts a partial update to the project_defaults opsettings section.
//
// The route guard checks hub.project_defaults.read; writes also require
// hub.project_defaults.update. A user access token needs both selectors, and
// writes only the keys projectDefaultsTokenKeys classifies as configuration.
// The section follows the maintenance pattern: DB-only, no settings.yaml
// representation, with a dedicated admin API endpoint.
func (s *Server) handleAdminProjectDefaults(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.handleGetProjectDefaults(w)
	case http.MethodPut, http.MethodPatch, http.MethodPost:
		// Require write permission for mutating operations.
		// The route guard already verified read access; this elevates to update.
		if s.authzService != nil {
			identity := GetIdentityFromContext(r.Context())
			if user, ok := identity.(UserIdentity); ok {
				decision := s.authzService.Decide(r.Context(), AuthzRequest{
					Principal:  principalContextForIdentity(user),
					Credential: credentialContextForIdentity(user),
					Resource:   Resource{Type: "hub", ID: "hub"},
					Action:     Action("update"),
					Permission: "hub.project_defaults.update",
				})
				if !decision.Allowed {
					Forbidden(w)
					return
				}
			}
		}
		s.handlePutProjectDefaults(w, r)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodPost)
	}
}

// projectDefaultsResponse is the GET/PUT response shape for
// /api/v1/admin/project-defaults. Embedding ProjectDefaultsSettings keeps the
// setting keys at the top level while adding the section revision for
// optimistic concurrency control.
type projectDefaultsResponse struct {
	opsettings.ProjectDefaultsSettings
	Revision int64 `json:"revision"`
}

// projectDefaultsPutRequest extends ProjectDefaultsSettings with an optional
// expected_revision for compare-and-set writes.
type projectDefaultsPutRequest struct {
	opsettings.ProjectDefaultsSettings
	ExpectedRevision *int64 `json:"expected_revision,omitempty"`
}

// handleGetProjectDefaults returns the current project defaults, merging
// the DB row with the compiled default. When no DB row exists, the compiled
// default is returned (default_scratchpad: true) with revision 0.
func (s *Server) handleGetProjectDefaults(w http.ResponseWriter) {
	enabled := s.defaultScratchpadEnabled()
	var rev int64
	if ops := s.GetOperationalSettings(); ops != nil {
		rev = ops.SectionRevision("project_defaults")
	}
	writeJSON(w, http.StatusOK, projectDefaultsResponse{
		ProjectDefaultsSettings: opsettings.ProjectDefaultsSettings{
			DefaultScratchpad: &enabled,
		},
		Revision: rev,
	})
}

// defaultScratchpadEnabled reports the hub's project_defaults
// default_scratchpad: the explicit operational-settings or settings.yaml
// value when present, else a runtime/storage-aware default (false when the
// active runtime is Kubernetes without shared project storage or
// shared_dir_storage_class, true otherwise). While it is on, every project's
// scratchpad shared dir is a Required Mount.
func (s *Server) defaultScratchpadEnabled() bool {
	if ops := s.GetOperationalSettings(); ops != nil {
		if val, explicit := ops.ProjectDefaultScratchpadOverride(); explicit {
			return val
		}
		return defaultScratchpadWhenUnset(s, ops)
	}
	s.mu.RLock()
	explicit := s.config.DefaultScratchpad
	s.mu.RUnlock()
	if explicit != nil {
		// No OperationalSettings: read from settings.yaml via ApplySnapshot.
		return *explicit
	}
	return defaultScratchpadWhenUnset(s, nil)
}

func defaultScratchpadWhenUnset(s *Server, ops *OperationalSettings) bool {
	var (
		projectStorage *config.V1ProjectStorageConfig
		startup        *config.V1ServerConfig
	)
	if s != nil {
		s.mu.RLock()
		projectStorage = s.config.ProjectStorageConfig
		startup = s.config.StartupServerSettings
		s.mu.RUnlock()
	}
	if projectStorageSharesSharedDirs(projectStorage) {
		return true
	}
	if startup != nil && startup.Broker != nil && len(startup.Broker.Instances) > 0 {
		return flatBrokerInstancesSupportDefaultScratchpad(startup.Broker.Instances)
	}
	if ops != nil {
		if decided, enabled := ops.defaultScratchpadRuntimeDecision(projectStorage == nil); decided {
			return enabled
		}
	}
	return true
}

func projectStorageSharesSharedDirs(ps *config.V1ProjectStorageConfig) bool {
	if ps == nil {
		return false
	}
	if ps.LegacySharedDirsNFS != nil {
		return true
	}
	if ps.LegacySharedDirsLocal {
		return false
	}
	return projectfs.Backend(ps.EffectiveBackend()).Shared()
}

func isK8sRuntimeForSharedDirs(rtType string) bool {
	switch strings.ToLower(strings.TrimSpace(rtType)) {
	case "kubernetes", "k8s":
		return true
	default:
		return false
	}
}

func flatBrokerInstancesSupportDefaultScratchpad(instances []config.V1RuntimeBrokerInstanceConfig) bool {
	if len(instances) == 0 {
		return true
	}
	for _, inst := range instances {
		if inst.RuntimeTarget == nil || !isK8sRuntimeForSharedDirs(inst.RuntimeTarget.Type) {
			return true
		}
	}
	for _, inst := range instances {
		if inst.RuntimeTarget != nil && strings.TrimSpace(inst.RuntimeTarget.SharedDirStorageClass) != "" {
			return true
		}
	}
	return false
}

func runtimeConfigSupportsDefaultScratchpad(activeProfile string, profiles map[string]config.V1ProfileConfig, runtimes map[string]config.V1RuntimeConfig) (decided bool, enabled bool) {
	if activeProfile != "" {
		if prof, ok := profiles[activeProfile]; ok {
			rtName := strings.TrimSpace(prof.Runtime)
			rt := runtimes[rtName]
			rtType := strings.TrimSpace(rt.Type)
			if rtType == "" {
				rtType = rtName
			}
			if rtType != "" {
				if isK8sRuntimeForSharedDirs(rtType) {
					hasSC := strings.TrimSpace(prof.SharedDirStorageClass) != "" || strings.TrimSpace(rt.SharedDirStorageClass) != ""
					return true, hasSC
				}
				return true, true
			}
		}
	}
	if len(runtimes) == 0 {
		return false, true
	}
	for name, rt := range runtimes {
		rtType := strings.TrimSpace(rt.Type)
		if rtType == "" {
			rtType = name
		}
		if !isK8sRuntimeForSharedDirs(rtType) {
			return true, true
		}
	}
	for _, rt := range runtimes {
		if strings.TrimSpace(rt.SharedDirStorageClass) != "" {
			return true, true
		}
	}
	for _, prof := range profiles {
		if strings.TrimSpace(prof.SharedDirStorageClass) != "" {
			if _, ok := runtimes[strings.TrimSpace(prof.Runtime)]; ok {
				return true, true
			}
		}
	}
	return true, false
}

// handlePutProjectDefaults accepts a partial update to the project_defaults
// section: a key the body omits keeps its stored value, and an explicit
// null clears it (mergeSectionOnCurrent). It writes the section via
// OperationalSettings.Update() (which handles validation, persistence, and
// cross-replica propagation) or falls back to a 501 when the hub has no
// OperationalSettings.
func (s *Server) handlePutProjectDefaults(w http.ResponseWriter, r *http.Request) {
	rawBody, err := readRawBody(w, r)
	if err != nil {
		BadRequest(w, "Invalid request body: "+err.Error())
		return
	}
	if rejectRepeatedJSONMembers(w, rawBody) {
		return
	}
	var body projectDefaultsPutRequest
	if err := json.Unmarshal(rawBody, &body); err != nil {
		BadRequest(w, "Invalid request body: "+err.Error())
		return
	}
	// A user access token writes configuration keys only.
	if writeTokenRefusedSettingsKeys(w, r.Context(), tokenRefusedProjectDefaultsKeys(rawBody)) {
		return
	}

	doc, err := json.Marshal(body.ProjectDefaultsSettings)
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Failed to marshal settings", nil)
		return
	}

	// Validate the document against the section schema.
	if errs := opsettings.Validate("project_defaults", doc); len(errs) > 0 {
		writeSettingsValidation(w, "", sectionValidationEntries("project_defaults", errs), nil)
		return
	}

	// With OperationalSettings (any DB driver), persist via the DB.
	if ops := s.GetOperationalSettings(); ops != nil {
		caller := GetUserIdentityFromContext(r.Context())
		updatedBy := ""
		if caller != nil {
			updatedBy = caller.Email()
		}

		// Merged on the current row: a key the body omits keeps its stored
		// value and an explicit null clears it; the row revision read is
		// the CAS base, so a concurrent write is a 409 (ptone/scion#3720).
		fp, err := parseFieldPresence(rawBody)
		if err != nil {
			BadRequest(w, "Invalid request body: "+err.Error())
			return
		}
		merged, baseRev, err := mergeSectionOnCurrent(r.Context(), ops, "project_defaults", doc, fp)
		if err != nil {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to update project defaults: "+err.Error(), nil)
			return
		}
		if errs := opsettings.Validate("project_defaults", merged); len(errs) > 0 {
			writeSettingsValidation(w, "", sectionValidationEntries("project_defaults", errs), nil)
			return
		}
		expectedRev := baseRev
		if body.ExpectedRevision != nil {
			expectedRev = *body.ExpectedRevision
			if expectedRev != baseRev {
				writeSettingsRevisionConflict(w, "Project defaults changed concurrently; reload and save again.",
					[]map[string]interface{}{settingsConflictEntry("project_defaults", expectedRev, baseRev)}, nil)
				return
			}
		}
		var rev int64
		if unchangedRev, same := unchangedManagedRow(r.Context(), ops, "project_defaults", merged, expectedRev); !same {
			newRev, err := ops.Update(r.Context(), "project_defaults", merged, updatedBy, expectedRev, "managed")
			if err != nil {
				if errors.Is(err, store.ErrRevisionConflict) {
					writeSettingsRevisionConflict(w, "Project defaults changed concurrently; reload and save again.",
						[]map[string]interface{}{settingsConflictEntry("project_defaults", expectedRev,
							s.getCurrentRevision(ops, "project_defaults"))}, nil)
					return
				}
				writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
					"Failed to update project defaults: "+err.Error(), nil)
				return
			}
			rev = newRev
		} else {
			rev = unchangedRev
		}

		// Read back the applied state.
		enabled := s.defaultScratchpadEnabled()
		writeJSON(w, http.StatusOK, projectDefaultsResponse{
			ProjectDefaultsSettings: opsettings.ProjectDefaultsSettings{
				DefaultScratchpad: &enabled,
			},
			Revision: rev,
		})
		return
	}

	// No OperationalSettings: no persistent storage for this section.
	// Return 501 to signal that writes are not supported.
	writeError(w, http.StatusNotImplemented, "not_implemented",
		"Updating project defaults requires DB-backed operational settings", nil)
}
