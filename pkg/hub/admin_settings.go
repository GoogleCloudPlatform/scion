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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	hubbranding "github.com/GoogleCloudPlatform/scion/pkg/hub/branding"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	yamlv3 "gopkg.in/yaml.v3"
)

// ServerConfigResponse is the API representation of the server settings file.
// It mirrors the on-disk settings.yaml structure, omitting sensitive fields.
type ServerConfigResponse struct {
	// Read-only server build info (not persisted in settings.yaml).
	ScionVersion   string `json:"scion_version,omitempty"`
	ScionCommit    string `json:"scion_commit,omitempty"`
	ScionBuildTime string `json:"scion_build_time,omitempty"`

	// SettingsTier indicates the settings backend: "db" or "file".
	SettingsTier string `json:"settings_tier,omitempty"`

	SchemaVersion        string                               `json:"schema_version"`
	ActiveProfile        string                               `json:"active_profile,omitempty"`
	DefaultTemplate      string                               `json:"default_template,omitempty"`
	DefaultHarnessConfig string                               `json:"default_harness_config,omitempty"`
	DefaultHarnessAuth   string                               `json:"default_harness_auth,omitempty"`
	ImageRegistry        string                               `json:"image_registry,omitempty"`
	WorkspacePath        string                               `json:"workspace_path,omitempty"`
	Server               *config.V1ServerConfig               `json:"server,omitempty"`
	Telemetry            *opsettings.TelemetrySettings        `json:"telemetry,omitempty"`
	Runtimes             map[string]config.V1RuntimeConfig    `json:"runtimes,omitempty"`
	HarnessConfigs       map[string]config.HarnessConfigEntry `json:"harness_configs,omitempty"`
	Profiles             map[string]config.V1ProfileConfig    `json:"profiles,omitempty"`

	// Default agent limits
	DefaultMaxTurns      int               `json:"default_max_turns,omitempty"`
	DefaultMaxModelCalls int               `json:"default_max_model_calls,omitempty"`
	DefaultMaxDuration   string            `json:"default_max_duration,omitempty"`
	DefaultResources     *api.ResourceSpec `json:"default_resources,omitempty"`

	// Default agent model settings
	DefaultModel         string `json:"default_model,omitempty"`
	DefaultThinkingLevel *int   `json:"default_thinking_level,omitempty"`

	// Default agent authorization
	DefaultMaxAgentRole          string `json:"default_max_agent_role,omitempty"`
	DefaultAgentRole             string `json:"default_agent_role,omitempty"`
	DefaultInstallationAgentRole string `json:"default_installation_agent_role,omitempty"`

	// Default runtime broker (hub-level)
	DefaultRuntimeBroker string `json:"default_runtime_broker,omitempty"`

	// DefaultTimezone is the hub-level IANA timezone fallback.
	DefaultTimezone string `json:"default_timezone,omitempty"`

	// DefaultGCPIdentityMode is the hub-wide fallback GCP metadata mode
	// ("block", "passthrough", or "assign"), applied when neither the agent
	// create request nor the project's default GCP identity setting names one.
	DefaultGCPIdentityMode string `json:"default_gcp_identity_mode,omitempty"`
	// DefaultGCPIdentityServiceAccountID is the service account used when
	// DefaultGCPIdentityMode is "assign".
	DefaultGCPIdentityServiceAccountID string `json:"default_gcp_identity_service_account_id,omitempty"`

	// AutoInjectGcloudADC controls whether gcloud ADC is injected into agent containers.
	AutoInjectGcloudADC bool `json:"auto_inject_gcloud_adc,omitempty"`

	// AutoExposePorts controls whether ports are automatically exposed in agent containers.
	AutoExposePorts *config.AutoExposePortsSettings `json:"auto_expose_ports,omitempty"`

	// Quotas controls hub-level quota enforcement toggles.
	Quotas *config.QuotaSettings `json:"quotas,omitempty"`

	// AgentSecrets controls hub-level policy for secrets written by agents.
	AgentSecrets *config.AgentSecretsSettings `json:"agent_secrets,omitempty"`

	// BrokerPolicy controls hub-level policy for Runtime Brokers.
	BrokerPolicy *config.BrokerPolicySettings `json:"broker_policy,omitempty"`

	// Federation holds the federation authentication config for the admin API.
	Federation *config.V1FederationConfig `json:"federation,omitempty"`

	// RetainedBuiltinProfiles and RetainedBuiltinRuntimes list, read-only,
	// the built-in default profiles and runtimes the co-located broker's
	// settings overlay retains beside the stored ones because they are still
	// referenced (ptone/scion#5113). They are never part of Profiles or
	// Runtimes, which stay the stored sets, and there is no request field
	// for them, so a settings save cannot store a built-in by accident. Set
	// only in the DB-tier response.
	RetainedBuiltinProfiles []config.RetainedProfile `json:"retained_builtin_profiles,omitempty"`
	RetainedBuiltinRuntimes []config.RetainedRuntime `json:"retained_builtin_runtimes,omitempty"`

	// EnvOverrides lists koanf keys overridden by SCION_SERVER_* env vars
	// on this node. Present in both file-mode and DB-mode responses so the
	// admin UI can show env-pinned fields regardless of settings tier.
	EnvOverrides []string `json:"env_overrides,omitempty"`

	// EnvValues maps each key in EnvOverrides to the value the environment
	// gives it on this node (masked like the rest of the body; withheld when
	// it cannot be shown safely) and whether the hub runs with that value.
	// Additive: EnvOverrides is unchanged.
	EnvValues map[string]EnvKeyValue `json:"env_values,omitempty"`

	// RunningValues maps the server keys that start-up sets after the
	// settings load (a workstation default or a command-line flag) to the
	// value this node runs with, where it differs from the value shown
	// (ptone/scion#3722). Read-only; a secret key never has an entry. See
	// startupRunningValues.
	RunningValues map[string]RunningKeyValue `json:"running_values,omitempty"`

	// StorageOverrideErrors lists, read-only, the removed per-runtime or
	// per-profile storage overrides the settings file (as read at startup)
	// or the stored settings still carry, one message per source with the
	// keys and the migration (ptone/scion#6371). Agents of those profiles
	// are refused at start. There is no request field for it.
	StorageOverrideErrors []string `json:"storage_override_errors,omitempty"`

	// DefaultUserRoleWarning is populated, read-only, when
	// server.auth.default_user_role names a custom role that cannot currently
	// be applied and is falling back to "member" (ptone/scion#8288).
	DefaultUserRoleWarning *DefaultUserRoleWarning `json:"default_user_role_warning,omitempty"`

	// TelemetryEnforcedWarning is populated, read-only, when the stored DB
	// telemetry row has enforced=true but failed validation, so telemetry
	// enforcement is inactive until the row is corrected.
	TelemetryEnforcedWarning string `json:"telemetry_enforced_warning,omitempty"`

	// EligibleDefaultRoles lists, read-only, custom system-scope role
	// definitions eligible for server.auth.default_user_role when the
	// hub.custom_default_user_role experiment is enabled (ptone/scion#8288).
	EligibleDefaultRoles []EligibleDefaultRole `json:"eligible_default_roles,omitempty"`

	// IneligibleDefaultRoles lists, read-only, custom system-scope role
	// definitions that cannot be selected for server.auth.default_user_role
	// (along with their blocking permissions and reason) when the
	// hub.custom_default_user_role experiment is enabled (ptone/scion#10375).
	IneligibleDefaultRoles []IneligibleDefaultRole `json:"ineligible_default_roles,omitempty"`
}

// ServerConfigUpdateRequest is the payload for updating settings.
type ServerConfigUpdateRequest struct {
	SchemaVersion        *string                              `json:"schema_version,omitempty"`
	ActiveProfile        *string                              `json:"active_profile,omitempty"`
	DefaultTemplate      *string                              `json:"default_template,omitempty"`
	DefaultHarnessConfig *string                              `json:"default_harness_config,omitempty"`
	DefaultHarnessAuth   *string                              `json:"default_harness_auth,omitempty"`
	ImageRegistry        *string                              `json:"image_registry,omitempty"`
	WorkspacePath        *string                              `json:"workspace_path,omitempty"`
	Server               *config.V1ServerConfig               `json:"server,omitempty"`
	Telemetry            *opsettings.TelemetrySettings        `json:"telemetry,omitempty"`
	Runtimes             map[string]config.V1RuntimeConfig    `json:"runtimes,omitempty"`
	HarnessConfigs       map[string]config.HarnessConfigEntry `json:"harness_configs,omitempty"`
	Profiles             map[string]config.V1ProfileConfig    `json:"profiles,omitempty"`

	// Default agent limits
	DefaultMaxTurns      *int              `json:"default_max_turns,omitempty"`
	DefaultMaxModelCalls *int              `json:"default_max_model_calls,omitempty"`
	DefaultMaxDuration   *string           `json:"default_max_duration,omitempty"`
	DefaultResources     *api.ResourceSpec `json:"default_resources,omitempty"`

	// Default agent model settings
	DefaultModel         *string `json:"default_model,omitempty"`
	DefaultThinkingLevel *int    `json:"default_thinking_level,omitempty"`

	// Default agent authorization
	DefaultMaxAgentRole          *string `json:"default_max_agent_role,omitempty"`
	DefaultAgentRole             *string `json:"default_agent_role,omitempty"`
	DefaultInstallationAgentRole *string `json:"default_installation_agent_role,omitempty"`

	// Default runtime broker (hub-level)
	DefaultRuntimeBroker *string `json:"default_runtime_broker,omitempty"`

	// DefaultTimezone is the hub-level IANA timezone fallback.
	DefaultTimezone *string `json:"default_timezone,omitempty"`

	// DefaultGCPIdentityMode is the hub-wide fallback GCP metadata mode
	// ("block", "passthrough", or "assign").
	DefaultGCPIdentityMode *string `json:"default_gcp_identity_mode,omitempty"`
	// DefaultGCPIdentityServiceAccountID is the service account used when
	// DefaultGCPIdentityMode is "assign".
	DefaultGCPIdentityServiceAccountID *string `json:"default_gcp_identity_service_account_id,omitempty"`

	// AutoInjectGcloudADC controls whether gcloud ADC is injected into agent containers.
	AutoInjectGcloudADC *bool `json:"auto_inject_gcloud_adc,omitempty"`

	// AutoExposePorts controls whether ports are automatically exposed in agent containers.
	AutoExposePorts *config.AutoExposePortsSettings `json:"auto_expose_ports,omitempty"`

	// Quotas controls hub-level quota enforcement toggles.
	Quotas *config.QuotaSettings `json:"quotas,omitempty"`

	// AgentSecrets controls hub-level policy for secrets written by agents.
	AgentSecrets *config.AgentSecretsSettings `json:"agent_secrets,omitempty"`

	// BrokerPolicy controls hub-level policy for Runtime Brokers.
	BrokerPolicy *config.BrokerPolicySettings `json:"broker_policy,omitempty"`

	// Federation holds the federation authentication config update.
	Federation *config.V1FederationConfig `json:"federation,omitempty"`
}

// handleAdminServerConfig handles GET/PUT /api/v1/admin/server-config.
// GET: Returns the current global settings.yaml contents (sensitive fields masked).
// PUT: Updates global settings.yaml and optionally reloads applicable runtime settings.
func (s *Server) handleAdminServerConfig(w http.ResponseWriter, r *http.Request) {
	// Whenever OperationalSettings is wired (every DB driver, SQLite
	// included, since #1432) delegate to the DB-backed handlers: Layer-1
	// reads/writes go through the DB (design §3.8) and Layer-0 keys are
	// rejected with 422 exactly as on postgres. Writing settings.yaml on a
	// DB-backed SQLite hub let the next ops.Update re-apply the stale DB rows
	// and silently revert the write (ptone/scion#1091). Only a hub with no
	// OperationalSettings service keeps the file read/write path.
	if ops := s.GetOperationalSettings(); ops != nil {
		switch r.Method {
		case http.MethodGet:
			s.handleGetServerConfigDB(w, r, ops)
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
						Permission: "hub.config.update",
					})
					if !decision.Allowed {
						Forbidden(w)
						return
					}
				}
			}
			s.handlePutServerConfigDB(w, r, ops)
		default:
			MethodNotAllowed(w, http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodPost)
		}
		return
	}

	switch r.Method {
	case http.MethodGet:
		s.handleGetServerConfig(w)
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
					Permission: "hub.config.update",
				})
				if !decision.Allowed {
					Forbidden(w)
					return
				}
			}
		}
		s.handlePutServerConfig(w, r)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodPost)
	}
}

// handleAdminServerConfigSectionReset handles
// DELETE /api/v1/admin/server-config/sections/{name}
// Resets a managed section back to bootstrap material by deleting the DB row.
// Available whenever OperationalSettings is wired (any DB driver); admin-gated.
// Design §3.2.4.
func (s *Server) handleAdminServerConfigSectionReset(w http.ResponseWriter, r *http.Request) {
	user := GetUserIdentityFromContext(r.Context())

	if r.Method != http.MethodDelete {
		MethodNotAllowed(w, http.MethodDelete)
		return
	}

	ops := s.GetOperationalSettings()
	if ops == nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"Section reset requires DB-backed operational settings", nil)
		return
	}

	sectionName := strings.TrimPrefix(r.URL.Path, "/api/v1/admin/server-config/sections/")
	if sectionName == "" {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"Section name is required", nil)
		return
	}
	if s.rejectTestAdminSettingsWrite(w, r, []string{sectionName}, nil) {
		return
	}

	// A user access token resets only a section with no refused key.
	if !serverConfigSectionTokenResettable(sectionName) &&
		writeTokenRefusedSettingsKeys(w, r.Context(), []string{sectionName}) {
		return
	}

	// The "experiments" section has its own compare-and-set reset with a
	// per-name audit log (DELETE /api/v1/admin/experiments), gated on
	// hub.experiments.update. This generic route has no compare-and-set and
	// is gated on hub.config.update, so it must not be a second way to clear
	// every experiment override (ptone/scion#2217). Rejected before any
	// store call.
	if sectionName == "experiments" {
		writeError(w, http.StatusBadRequest, "validation_failed",
			"use DELETE /api/v1/admin/experiments", nil)
		return
	}
	// The "chat_retention" section is written only through PUT
	// /api/v1/admin/chat-retention, which is gated on hub.chat_retention,
	// compare-and-sets the revision and writes the mutation audit record.
	// This route does none of that, so it must not be a second write path.
	if sectionName == opsettings.ChatRetentionSectionName {
		writeError(w, http.StatusBadRequest, "validation_failed",
			"use PUT /api/v1/admin/chat-retention with explicit nulls to reset its fields", nil)
		return
	}
	if sectionName == opsettings.DecisionRetentionSectionName {
		writeError(w, http.StatusBadRequest, "validation_failed",
			"use PUT /api/v1/admin/decision-retention with explicit nulls to reset its fields", nil)
		return
	}
	if sectionName == opsettings.VoiceSectionName {
		writeError(w, http.StatusBadRequest, "validation_failed",
			"use DELETE /api/v1/admin/voice to reset voice settings", nil)
		return
	}
	// Likewise "scim": PUT /api/v1/admin/scim/config is its only write
	// path (rejectSCIMSettingsWrite).
	if sectionName == opsettings.SCIMSectionName {
		writeError(w, http.StatusBadRequest, "validation_failed",
			"use PUT /api/v1/admin/scim/config", nil)
		return
	}
	// While the test admin tier is on, federation settings are refused on
	// every write path, resets included (G8).
	if sectionName == "federation" && s.testAdminTierOn() {
		writeFederationRefused(w, errTestAdminFederationRefused.Error())
		return
	}

	sec := opsettings.SectionByName(sectionName)
	if sec == nil {
		writeError(w, http.StatusNotFound, ErrCodeNotFound,
			"Unknown section: "+sectionName, nil)
		return
	}

	// Resetting access returns it to the bootstrap values; like a save, it
	// may not leave access settings that refuse sign-in for the account
	// making it (ptone/scion#6000).
	if sectionName == "access" && s.rejectAccessResetLockout(r.Context(), w, ops) {
		return
	}

	// Resetting the GCP permission-check section returns both keys to their
	// deploy-time values: the same transition rule and audit record as a
	// PUT apply.
	var gcpIAMCur, gcpIAMNext gcpIAMSettings
	gcpIAMChange := false
	if sectionName == gcpIAMSection {
		if !s.requireGCPIAMHubAdmin(w, r.Context()) {
			return
		}
		gcpIAMCur = s.currentGCPIAMSettings()
		gcpIAMNext = s.gcpIAMEffectiveFor(nil)
		if gcpIAMChange = gcpIAMCur != gcpIAMNext; gcpIAMChange {
			if err := s.checkGCPIAMTransition(r.Context(), gcpIAMCur, gcpIAMNext, false); err != nil {
				writeGCPIAMTransitionError(w, err)
				return
			}
			if err := s.auditGCPIAMChange(r.Context(), gcpIAMSurfaceReset, gcpIAMCur, gcpIAMNext); err != nil {
				slog.Error("Failed to record GCP permission-check change", "error", err)
				writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
					"Failed to reset section", nil)
				return
			}
			s.approveGCPIAMTransition(gcpIAMTransition{From: gcpIAMCur, To: gcpIAMNext})
		}
	}

	// Resetting the endpoints section clears a saved public URL: recorded
	// before the reset like a GCP permission-check change, and the reset is
	// not made if the record cannot be written. A seeded row holds no saved
	// value, so resetting it records nothing.
	// A failure records every change already recorded as not applied
	// (endpointURLAudits).
	endpointAudits := &endpointURLAudits{s: s, ctx: r.Context(), surface: gcpIAMSurfaceReset}
	if sectionName == "endpoints" {
		if publicURLBefore := storedManagedPublicURL(ops); publicURLBefore != "" {
			if err := endpointAudits.record(config.PublicURLKey, endpointURLForAudit(publicURLBefore), ""); err != nil {
				slog.Error("Failed to record public URL change", "error", err)
				writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
					"Failed to reset section", nil)
				return
			}
		}
	}

	// It changes the content host in effect when the row sets one other
	// than the bootstrap value: recorded before the reset in the same way
	// (ptone/scion#7107 phase A).
	if sectionName == "endpoints" {
		contentURLBefore, contentURLAfter := ops.Snapshot().ContentURL, ops.bootstrapContentURL()
		if contentURLBefore != contentURLAfter {
			if err := endpointAudits.record(config.ContentURLKey, contentURLForAudit(contentURLBefore), contentURLForAudit(contentURLAfter)); err != nil {
				slog.Error("Failed to record content URL change", "error", err)
				writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
					"Failed to reset section", nil)
				return
			}
		}
	}

	// So does a change to the same-site override in effect (phase B item 1).
	if sectionName == "endpoints" {
		allowSameSiteBefore := strconv.FormatBool(ops.Snapshot().ContentURLAllowSameSite)
		allowSameSiteAfter := strconv.FormatBool(ops.bootstrapContentURLAllowSameSite())
		if allowSameSiteBefore != allowSameSiteAfter {
			if err := endpointAudits.record(config.ContentURLAllowSameSiteKey, allowSameSiteBefore, allowSameSiteAfter); err != nil {
				slog.Error("Failed to record content URL same-site override change", "error", err)
				writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
					"Failed to reset section", nil)
				return
			}
		}
	}

	prevAllowSelfServiceMerge := true
	if sectionName == "access" {
		prevAllowSelfServiceMerge = readLiveAllowSelfServiceMergeBestEffort(r.Context(), ops.store)
	}

	var err error
	if sectionName == "runtimes" || sectionName == "profiles" {
		// The pair the reset leaves is validated and the delete guarded
		// (resetPlacementSection); it writes its own error responses.
		if !s.resetPlacementSection(r.Context(), w, ops, sectionName) {
			return
		}
	} else {
		err = ops.DeleteSection(r.Context(), sectionName)
	}
	if err == nil && sectionName == "access" {
		emitSelfServiceMergeSettingAudit(r.Context(), s, r, "reset", prevAllowSelfServiceMerge, true)
	}
	if err != nil {
		endpointAudits.notApplied(err)
	}
	if gcpIAMChange {
		// The approval covers only this reset's own self-apply.
		s.clearGCPIAMApproval()
		if err != nil {
			s.auditGCPIAMNotApplied(r.Context(), gcpIAMCur, gcpIAMNext, err)
		}
	}
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, ErrCodeNotFound,
				"Section not found in database: "+sectionName, nil)
			return
		}
		slog.Error("Failed to reset section", "section", sectionName, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Failed to reset section", nil)
		return
	}

	slog.Info("Section reset to bootstrap", "section", sectionName, "by", user.Email())
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"reset":   true,
		"section": sectionName,
	})
}

// handleGetServerConfig reads and returns the global settings.yaml.
func (s *Server) handleGetServerConfig(w http.ResponseWriter) {
	resp, err := buildServerConfigFileResponse(s.config.StartupServerSettings)
	if err != nil {
		var ue *serverConfigReadError
		if errors.As(err, &ue) {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, ue.userMsg, nil)
			return
		}
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to read settings", nil)
		return
	}
	resp.StorageOverrideErrors = s.removedStorageOverrideErrors()
	s.populateDefaultUserRoleView(context.Background(), resp)
	writeJSON(w, http.StatusOK, resp)
}

// buildServerConfigFileResponse builds the file-mode GET
// /api/v1/admin/server-config body (sensitive fields masked). The file-mode
// PUT also uses it as the reference view for echo detection. startup is
// ServerConfig.StartupServerSettings (nil when unset), which env_values
// compares environment values with for the keys start-up overrides.
func buildServerConfigFileResponse(startup *config.V1ServerConfig) (*ServerConfigResponse, error) {
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return nil, &serverConfigReadError{"Failed to resolve settings directory", err}
	}

	settingsPath := filepath.Join(globalDir, "settings.yaml")
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		if os.IsNotExist(err) {
			resp := ServerConfigResponse{
				ScionVersion:   version.Short(),
				ScionCommit:    version.GetCommit(),
				ScionBuildTime: version.GetBuildTime(),
				SettingsTier:   "file",
				SchemaVersion:  "1",
			}
			envK := config.LoadEnvKoanf()
			if envOverrides := withoutNeverAPIWritableKeys(opsettings.DetectLayer0EnvOverrides(envK)); len(envOverrides) > 0 {
				sort.Strings(envOverrides)
				resp.EnvOverrides = envOverrides
			}
			resp.EnvValues = fileTierEnvValues(envK, resp.EnvOverrides, startup, nil)
			resp.RunningValues = startupRunningValues(envK, startup, &resp)
			return &resp, nil
		}
		return nil, &serverConfigReadError{"Failed to read settings file", err}
	}

	var vs config.VersionedSettings
	if err := yamlv3.Unmarshal(data, &vs); err != nil {
		return nil, &serverConfigReadError{"Failed to parse settings file", err}
	}

	// The stored values, for env_values' saved_differs (taken before the
	// view below hides or masks anything; never returned).
	stored := fileStoredValues(&vs)

	// Mask sensitive fields before sending to the client
	resp := serverConfigResponseFromSettings(&vs)
	resp.ScionVersion = version.Short()
	resp.ScionCommit = version.GetCommit()
	resp.ScionBuildTime = version.GetBuildTime()
	resp.SettingsTier = "file"
	hideNeverShownServerKeys(resp.Server)

	// Env overrides — detect SCION_SERVER_* env vars so the admin UI can
	// show env-pinned fields in file mode too (H1), with their values.
	envK := config.LoadEnvKoanf()
	if envOverrides := withoutNeverAPIWritableKeys(opsettings.DetectLayer0EnvOverrides(envK)); len(envOverrides) > 0 {
		sort.Strings(envOverrides)
		resp.EnvOverrides = envOverrides
	}
	resp.EnvValues = fileTierEnvValues(envK, resp.EnvOverrides, startup, stored)
	// Compared with the unmasked view, so before the masking below.
	resp.RunningValues = startupRunningValues(envK, startup, &resp)

	maskSensitiveFields(&resp)
	return &resp, nil
}

// validateDefaultTimezone checks an agent_defaults.default_timezone
// candidate against the rule design.md §3 A (d) also uses for the per-user
// display-timezone preference: it must be a real IANA time zone name, and
// nonPortableTimezoneNames is rejected even though time.LoadLocation accepts
// those names. An empty string means UTC and is always valid.
//
// Delegates to validateIANATimezone (timezone_validate.go), shared with the
// per-user display-timezone preference validator (handlers_users_core.go's
// validateUserTimezone), so the two can't drift. Unlike validateUserTimezone,
// this one adds no wrapping of its own: errNonPortableTimezone's own text
// ("not an IANA time zone name") already says everything "default_timezone"
// needs — there is no "Auto" concept to mention here, which is the only
// reason validateUserTimezone's wording has to differ from the sentinel's.
func validateDefaultTimezone(tz string) error {
	if tz == "" {
		return nil
	}
	return validateIANATimezone(tz)
}

// handlePutServerConfig updates the global settings.yaml.
func (s *Server) handlePutServerConfig(w http.ResponseWriter, r *http.Request) {
	rawBody, err := readRawBody(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Invalid request body", nil)
		return
	}
	if rejectRepeatedJSONMembers(w, rawBody) {
		return
	}
	// Gate-protected keys (server.hub.class always; federation while the
	// test admin tier is on) are refused before anything is decoded.
	// An empty relay-peer secret is ignored; any other value is refused.
	rawBody = dropEmptySecretSettings(rawBody)
	if s.rejectGateProtectedSettingsKeys(w, rawBody) {
		return
	}
	// Test identities with admin roles write no settings (test-admin
	// policy; settings.yaml has no write guard of its own).
	if s.rejectTestAdminSettingsWrite(w, r, settingsBodyKeys(rawBody), nil) {
		return
	}
	var req ServerConfigUpdateRequest
	if err := json.Unmarshal(rawBody, &req); err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Invalid request body", nil)
		return
	}
	// The typed decode above silently drops a removed profiles.<name>.timezone
	// key, so check the raw body before settings.yaml is touched.
	if rejectRemovedProfileTimezone(w, rawBody) {
		return
	}
	// Likewise the retired server.hub.async_agent_launch (ptone/scion#4991).
	if rejectRetiredAsyncAgentLaunch(w, rawBody) {
		return
	}
	// A user access token writes configuration keys only.
	if writeTokenRefusedSettingsKeys(w, r.Context(), tokenRefusedServerConfigKeys(rawBody)) {
		return
	}
	// The scim section has its own write path (PUT /api/v1/admin/scim/config).
	if rejectSCIMSettingsWrite(w, rawBody) {
		return
	}
	// server.broker.instances: presence comes from the raw body (the typed
	// decode cannot tell an absent key from []); an explicit value is
	// validated before anything is written.
	instancesPresent, instances, err := brokerInstancesInBody(rawBody)
	if err != nil {
		writeServerConfigFileError(w, err)
		return
	}
	// Any other key the typed decode drops (unknown, misspelt, or a flat
	// dotted "server.hub.x" key) is rejected with 422 before anything is
	// written, unless it echoes the GET view (ptone/scion#3463). A key
	// inside server.broker.instances was already decoded strictly above.
	if s.rejectUnknownFileConfigKeys(r.Context(), w, rawBody) {
		return
	}
	if req.DefaultHarnessConfig != nil &&
		rejectInvalidDefaultHarnessConfig(w, "default_harness_config", *req.DefaultHarnessConfig) {
		return
	}
	if rejectInvalidThinkingLevel(w, req.DefaultThinkingLevel) {
		return
	}
	if !validateAndNormalizeDefaultRuntimeBroker(r.Context(), w, s, req.DefaultRuntimeBroker) {
		return
	}
	if req.DefaultMaxDuration != nil {
		if err := api.ValidateDurationLimit("default_max_duration", *req.DefaultMaxDuration); err != nil {
			writeSettingsFieldError(w, "default_max_duration", err.Error())
			return
		}
	}
	if rejectNullFederation(w, rawBody) {
		return
	}

	// server.hub.agent_endpoint has no live-reload path (like public_url, it
	// only takes effect at the next restart), so a malformed value written
	// here would otherwise only surface as a startup failure later. Reject it
	// at write time with the same validator the Hub uses at startup, and
	// persist the normalized form so the written value never diverges from
	// what the Hub will actually stamp into agents once it restarts.
	if req.Server != nil && req.Server.Hub != nil && req.Server.Hub.AgentEndpoint != "" {
		normalized, err := config.ValidateAgentEndpoint(req.Server.Hub.AgentEndpoint)
		if err != nil {
			writeSettingsFieldError(w, "server.hub.agent_endpoint", err.Error())
			return
		}
		req.Server.Hub.AgentEndpoint = normalized
	}

	// The monitoring dashboard link must be an absolute http(s) URL; the
	// same check as the DB path.
	if !validateMonitoringDashboardURLRequest(w, &req) {
		return
	}
	// The content host: the same check as the DB path, against the running
	// agent endpoint and the one this save sends (S2).
	if !validateContentURLRequest(w, &req, s.HubEndpoints().Public, contentURLAllowSameSiteAfter(&req, s.contentURLAllowSameSiteLiveValue()), s.config.PublicIngress.URL, s.config.AgentEndpoint, requestAgentEndpoint(&req)) {
		return
	}

	// shared_dir_size on runtime and profile entries must be a Kubernetes
	// quantity; reject a bad value here, naming its key, rather than writing
	// it to settings.yaml where it would fail every agent start.
	if errs := config.ValidateSharedDirSizes(req.Runtimes, req.Profiles); len(errs) > 0 {
		writeSettingsValidationErrors(w, errs)
		return
	}

	// The per-runtime and per-profile storage overrides are removed
	// (server.project_storage decides storage; volumes: replaces node-local
	// overrides). Storage blocks under server are validated after the deep
	// merge (validateMergedServerSections) so partial-section updates are
	// checked against the merged result.
	if errs := config.RemovedStorageOverrideErrors(req.Runtimes, req.Profiles, nil); len(errs) > 0 {
		writeSettingsValidationErrors(w, errs)
		return
	}

	// Resource quantities (ptone/scion#6581): a value that is not a
	// Kubernetes quantity, memory or disk below 1Mi ("16" is 16 bytes) or a
	// request above its limit is rejected, naming its key; a unitless byte
	// count or low memory is accepted with a warning.
	qErrs, qWarnings := config.ValidateResourceQuantities(req.DefaultResources, req.Profiles)
	if len(qErrs) > 0 {
		writeSettingsValidationErrors(w, qErrs)
		return
	}

	// A save that sends authorized_domains or admin_emails may not leave
	// access settings that refuse sign-in for the saving account
	// (ptone/scion#6000). In file mode (one node) a domain list
	// SCION_SERVER_* sets stays in effect after the reload, so sending it
	// alone is not checked.
	accessLockoutWarning, accessRefused := s.rejectFileAccessLockout(w, r, rawBody, &req)
	if accessRefused {
		return
	}

	globalDir, err := config.GetGlobalDir()
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to resolve settings directory", nil)
		return
	}

	settingsPath := filepath.Join(globalDir, "settings.yaml")

	// Hold the settings lock from the read below to the write, so a
	// concurrent settings write (in this process or another, such as a CLI
	// command) is not lost. Released right after the write, before the
	// reload.
	settingsLock, err := config.LockSettingsDir(globalDir)
	if err != nil {
		slog.Error("Failed to lock settings file", "error", err)
		if errors.Is(err, config.ErrSettingsLockTimeout) {
			writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, "Settings are being written; try again", nil)
			return
		}
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to lock settings file", nil)
		return
	}
	defer settingsLock.Unlock()

	// Load existing settings to merge with updates
	var raw map[string]interface{}
	// The stored runtimes and profiles, typed, for the placement and
	// identity save checks below (RuntimeSaveChecks).
	var stored struct {
		Runtimes map[string]config.V1RuntimeConfig `yaml:"runtimes"`
		Profiles map[string]config.V1ProfileConfig `yaml:"profiles"`
		Server   *struct {
			Auth *struct {
				DefaultUserRole string `yaml:"default_user_role"`
			} `yaml:"auth"`
			Hub *struct {
				AutoShutoffEnabled        *bool    `yaml:"auto_shutoff_enabled"`
				AutoShutoffTime           string   `yaml:"auto_shutoff_time"`
				AutoShutoffTimezone       string   `yaml:"auto_shutoff_timezone"`
				AutoShutoffExemptProjects []string `yaml:"auto_shutoff_exempt_projects"`
			} `yaml:"hub"`
		} `yaml:"server"`
		BrokerPolicy *config.BrokerPolicySettings `yaml:"broker_policy"`
	}
	// The file as read, before the merge: the content URL audit below
	// compares its content_url with the merged file's (S1).
	var settingsBefore []byte
	if data, err := os.ReadFile(settingsPath); err == nil {
		settingsBefore = data
		if err := yamlv3.Unmarshal(data, &raw); err != nil {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to parse existing settings", nil)
			return
		}
		_ = yamlv3.Unmarshal(data, &stored)
	}
	if raw == nil {
		raw = make(map[string]interface{})
	}

	// image_tag is refused while its experiment is off, as on the database
	// path: a save that sets or changes a profile's image_tag against the
	// stored settings.yaml gets 412 experiment_disabled (ptone/scion#6625).
	// An echo of the stored value, or a clear, passes.
	if req.Profiles != nil && !s.experimentEnabled(experiments.ImageTagSetting) && profileMapsSetImageTag(req.Profiles, stored.Profiles) {
		writeImageTagExperimentDisabled(w)
		return
	}

	// server.auth.default_user_role: built-in values ("", "member", "viewer")
	// and echoes of an already-stored custom value always pass; setting or
	// changing to a custom role requires hub.custom_default_user_role,
	// eligibility validation, and CanDelegate (ptone/scion#8288).
	if req.Server != nil && req.Server.Auth != nil && req.Server.Auth.DefaultUserRole != "" {
		storedRole := ""
		if stored.Server != nil && stored.Server.Auth != nil {
			storedRole = stored.Server.Auth.DefaultUserRole
		}
		if !s.validateDefaultUserRoleSave(w, r, req.Server.Auth.DefaultUserRole, storedRole) {
			return
		}
	}

	// broker_policy.admin_managed_only=true requires hub.admin_managed_brokers
	// (ptone/scion#7829). Echoing an already-stored true value or clearing it
	// passes so other settings on the page can still be saved.
	if req.BrokerPolicy != nil && req.BrokerPolicy.AdminManagedOnly != nil && *req.BrokerPolicy.AdminManagedOnly && !s.experimentEnabled(experiments.AdminManagedBrokers) {
		storedEnabled := stored.BrokerPolicy != nil && stored.BrokerPolicy.AdminManagedOnly != nil && *stored.BrokerPolicy.AdminManagedOnly
		if !storedEnabled {
			writeBrokerPolicyExperimentDisabled(w)
			return
		}
	}

	// telemetry.enforced is opsettings-only (database-backed hubs) and gated by
	// experiment agent_policy.telemetry_enforcement (ptone/scion#9370).
	if req.Telemetry != nil && req.Telemetry.Enforced {
		if !s.experimentEnabled(experiments.AgentPolicyTelemetryEnforcement) {
			writeTelemetryEnforcementExperimentDisabled(w)
			return
		}
		writeSettingsFieldError(w, "telemetry.enforced", "telemetry.enforced is only supported on database-backed hubs")
		return
	}

	// telemetry.trajectory.allow_project_opt_out is opsettings-only
	// (database-backed hubs) and gated by experiment
	// tokenomics.trajectory_capture (ptone/scion#9250).
	if req.Telemetry != nil && req.Telemetry.Trajectory != nil && req.Telemetry.Trajectory.AllowProjectOptOut != nil {
		if !s.experimentEnabled(experiments.TokenomicsTrajectoryCapture) {
			writeTrajectoryCaptureExperimentDisabled(w, "telemetry.trajectory.allow_project_opt_out")
			return
		}
		writeSettingsFieldError(w, "telemetry.trajectory.allow_project_opt_out", "telemetry.trajectory.allow_project_opt_out is only supported on database-backed hubs")
		return
	}

	rawServer := rawServerObject(rawBody)
	// GET masks secrets and clients send the GET body back on save: restore
	// every still-masked field before anything is written. The stored view
	// is decoded from the same read that is merged and written below, so the
	// restore and the write see the same file contents. Because server
	// sections are deep-merged, a masked placeholder sent in a partial
	// section is checked against the merged block rather than the partial
	// request alone.
	var prevBranding *config.BrandingConfig
	if req.Server != nil {
		stored, err := serverConfigFromRaw(raw)
		if err != nil {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to parse existing settings", nil)
			return
		}
		if stored != nil && stored.Hub != nil {
			prevBranding = stored.Hub.Branding.Clone()
		}
		if err := restoreMaskedServerSecretsFile(req.Server, stored, rawServer); err != nil {
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, err.Error(), nil)
			return
		}
	}
	// telemetry.cloud.headers and telemetry.cloud.logs.headers values are
	// masked in GET too: a masked echo keeps the stored header.
	if req.Telemetry != nil && len(maskedTelemetryHeaderNames(&req.Telemetry.V1TelemetryConfig)) > 0 {
		stored, err := telemetryConfigFromRaw(raw)
		if err != nil {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to parse existing settings", nil)
			return
		}
		unchanged := telemetryCloudUnchangedFile(raw, &req.Telemetry.V1TelemetryConfig, rawRequestObject(rawBody, "Telemetry"), stored)
		if err := restoreMaskedTelemetryHeaders(&req.Telemetry.V1TelemetryConfig, stored, unchanged); err != nil {
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, err.Error(), nil)
			return
		}
	}

	// Apply updates by marshaling the request fields and merging. The raw
	// server object tells the merge which server fields were sent.
	// server.broker.instances is kept unless the body set it explicitly.
	storedInstances := storedBrokerInstances(raw)
	storedSecretNames := storedSystemOneSecretNames(raw)
	runtimeMergeWarnings := applySettingsUpdatesFromBody(raw, &req, rawBody)
	carryOverBrokerInstances(raw, storedInstances, instancesPresent, instances)
	carryOverSystemOneSecretNames(raw, storedSecretNames)
	// default_thinking_level and default_runtime_broker are cleared by an
	// explicit null, which the typed decode leaves as a nil pointer
	// (indistinguishable from an omitted key).
	if top, err := parseFieldPresence(rawBody); err == nil {
		if v, sent := top.sentFold("default_thinking_level"); sent && isJSONNull(v) {
			delete(raw, "default_thinking_level")
		}
		if v, sent := top.sentFold("default_runtime_broker"); sent && isJSONNull(v) {
			delete(raw, "default_runtime_broker")
		}
	}

	// The server section is deep-merged, so a section the request changes
	// only in part is validated again as merged with the stored fields.
	if req.Server != nil {
		if err := validateMergedServerSections(raw, rawServer); err != nil {
			if errors.Is(err, errServerSectionUnreadable) {
				writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, err.Error(), nil)
				return
			}
			var fieldErr *serverConfigFileFieldError
			if errors.As(err, &fieldErr) {
				writeSettingsFieldError(w, fieldErr.field, fieldErr.Error())
				return
			}
			writeSettingsValidation(w, err.Error(), projectStorageEntries(err), nil)
			return
		}
		if len(sectionBodyPresence(opsettings.BrandingSectionName, rawBody).sentKeys()) > 0 {
			if !validateFileModeMergedBranding(w, raw, prevBranding) {
				return
			}
		}
		if req.Server.Jira != nil {
			jiraDoc, mErr := json.Marshal(req.Server.Jira)
			if mErr != nil {
				writeSettingsFieldError(w, "server.jira", fmt.Sprintf("invalid jira settings: %v", mErr))
				return
			}
			if errs := opsettings.Validate("jira", jiraDoc); len(errs) > 0 {
				writeSettingsValidation(w, "", sectionValidationEntries("jira", errs), nil)
				return
			}
		}
	}

	// telemetry.cloud.tls unit rule, same as the DB-mode handler: checked
	// only when the save sends tls (telemetryTLSTouched). A save replaces
	// telemetry whole, so the file never keeps a tls the request left out.
	if req.Telemetry != nil && telemetryTLSTouched(rawBody) {
		var tls *config.V1TelemetryTLSConfig
		if req.Telemetry.Cloud != nil {
			tls = req.Telemetry.Cloud.TLS
		}
		if err := config.ValidateV1TelemetryTLS(tls); err != nil {
			writeSettingsFieldError(w, "telemetry.cloud.tls", err.Error())
			return
		}
	}
	if req.Telemetry != nil && req.Telemetry.Retention != nil {
		if err := config.ValidateV1TelemetryRetentionWithExport(req.Telemetry.Retention, s.experimentEnabled(experiments.TokenomicsAnalyticsExport)); err != nil {
			writeSettingsFieldError(w, "telemetry.retention", err.Error())
			return
		}
	}

	// Start-claim timing (server.hub.start_*): the same check, ranges and 422
	// as the DB-mode handler (validateStartClaimSettingStrings, against the
	// startup value), on the merged settings.yaml values, whenever the save
	// sends any of the keys. Without it an out-of-range value would be
	// written and listed as applied while the hub keeps the default
	// (ptone/scion#3925).
	if startClaimKeysSent(rawBody) {
		if err := validateStartClaimSettingStrings(s.config.StartClaim, fileStartClaimLifecycle(raw)); err != nil {
			writeSettingsFieldError(w, startClaimErrorField(err), err.Error())
			return
		}
	}
	if autoShutoffKeysSent(rawBody) {
		if !s.experimentEnabled(experiments.AutoShutoff) {
			var storedLC opsettings.LifecycleSettings
			if stored.Server != nil && stored.Server.Hub != nil {
				storedLC.AutoShutoffEnabled = stored.Server.Hub.AutoShutoffEnabled
				storedLC.AutoShutoffTime = stored.Server.Hub.AutoShutoffTime
				storedLC.AutoShutoffTimezone = stored.Server.Hub.AutoShutoffTimezone
				storedLC.AutoShutoffExemptProjects = stored.Server.Hub.AutoShutoffExemptProjects
			}
			if autoShutoffSaveSetsValue(fileAutoShutoffLifecycle(raw), storedLC) {
				writeAutoShutoffExperimentDisabled(w)
				return
			}
		}
		if errs := fileAutoShutoffLifecycle(raw).ValidateAutoShutoff(); len(errs) > 0 {
			writeSettingsValidation(w, "", sectionValidationEntries("lifecycle", errs), nil)
			return
		}
		normalizeAutoShutoffExemptInRaw(raw)
	}

	// Validate the effective hub default GCP identity: the merged result, so
	// a PUT that changes only one of the pair is checked against the other's
	// stored value (ptone/scion#3071). Same checks as the DB-mode handler.
	if req.DefaultGCPIdentityMode != nil || req.DefaultGCPIdentityServiceAccountID != nil {
		if !s.validateHubDefaultGCPIdentity(w, r.Context(), effectiveFileGCPIdentity(raw)) {
			return
		}
	}

	// Validate the hub default timezone (IANA name check) before writing.
	// Same rule, same 422, as the DB-mode handler (admin_settings_db.go) —
	// without this, an invalid name is written to settings.yaml silently and
	// never rejected in file mode.
	if req.DefaultTimezone != nil {
		tz := *req.DefaultTimezone
		if err := validateDefaultTimezone(tz); err != nil {
			writeSettingsFieldError(w, "default_timezone",
				fmt.Sprintf("invalid default_timezone %q: %v", tz, err))
			return
		}
	}

	// Ensure schema_version is set
	if _, ok := raw["schema_version"]; !ok {
		raw["schema_version"] = "1"
	}

	newData, err := yamlv3.Marshal(raw)
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to marshal settings", nil)
		return
	}

	// safe_to_evict on a non-Kubernetes runtime is saved and ignored, with
	// the same warning as config validate. Checked on the merged file so a
	// profile is matched against a runtime saved earlier.
	var saveWarnings []string
	if req.Runtimes != nil || req.Profiles != nil {
		var merged struct {
			Runtimes map[string]config.V1RuntimeConfig `yaml:"runtimes"`
			Profiles map[string]config.V1ProfileConfig `yaml:"profiles"`
		}
		if yamlv3.Unmarshal(newData, &merged) == nil {
			saveWarnings = safeToEvictSaveWarnings(merged.Runtimes, merged.Profiles)
			// Kubernetes placement and identity fields (ptone/scion#6580):
			// a problem this save causes is refused, nothing is written; one
			// already stored that the save does not touch is a warning.
			pErrs, pWarnings := config.RuntimeSaveChecks(stored.Runtimes, merged.Runtimes, stored.Profiles, merged.Profiles)
			if len(pErrs) > 0 {
				writeSettingsValidationErrors(w, pErrs)
				return
			}
			saveWarnings = append(saveWarnings, resourceQuantityWarnings(pWarnings)...)
			saveWarnings = append(saveWarnings, config.PlacementIgnoredWarnings(merged.Runtimes, merged.Profiles)...)
			saveWarnings = append(saveWarnings, config.PlacementSettingsWarnings(merged.Runtimes, merged.Profiles)...)
		}
	}
	if req.Runtimes != nil {
		runtimesDoc, mErr := json.Marshal(raw["runtimes"])
		if mErr != nil {
			writeSettingsFieldError(w, "runtimes", fmt.Sprintf("invalid runtimes settings: %v", mErr))
			return
		}
		if errs := opsettings.Validate("runtimes", runtimesDoc); len(errs) > 0 {
			writeSettingsValidation(w, "", sectionValidationEntries("runtimes", errs), nil)
			return
		}
	}
	if req.HarnessConfigs != nil {
		saveWarnings = append(saveWarnings, harnessArgsIgnoredSaveWarnings(req.HarnessConfigs)...)
	}
	if req.HarnessConfigs != nil || req.Profiles != nil {
		saveWarnings = append(saveWarnings, shellHarnessIgnoredSaveWarnings(req.HarnessConfigs, req.Profiles)...)
	}
	saveWarnings = append(saveWarnings, resourceQuantityWarnings(qWarnings)...)
	saveWarnings = append(saveWarnings, runtimeMergeWarnings...)
	if accessLockoutWarning != "" {
		saveWarnings = append(saveWarnings, accessLockoutWarning)
	}

	// A change to the content host in effect is recorded before the write,
	// as in database mode; if the record cannot be written, nothing is
	// written (ptone/scion#7107 phase A, SEC-A1).
	// The values compared are the file's content_url before the merge and
	// the merged file's, so a clear through null or a "hub": null is
	// recorded too, whatever the request names (SEC-A2), and a value that
	// comes only from the environment never looks like a change (S1).
	// A failure records every change already recorded as not applied
	// (endpointURLAudits).
	fileAudits := &endpointURLAudits{s: s, ctx: r.Context(), surface: gcpIAMSurfaceSave}
	fileContentURLBefore, fileContentURLAfter := contentURLFileChange(settingsBefore, newData)
	if fileContentURLBefore != fileContentURLAfter {
		if err := fileAudits.record(config.ContentURLKey, contentURLForAudit(fileContentURLBefore), contentURLForAudit(fileContentURLAfter)); err != nil {
			slog.Error("PUT server-config: failed to record content URL change", "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to write settings file", nil)
			return
		}
	}

	// And the same-site override, compared in the file the same way.
	fileAllowSameSiteBefore, fileAllowSameSiteAfter := fileContentURLAllowSameSite(settingsBefore), fileContentURLAllowSameSite(newData)
	if fileAllowSameSiteBefore != fileAllowSameSiteAfter {
		if err := fileAudits.record(config.ContentURLAllowSameSiteKey, fileAllowSameSiteBefore, fileAllowSameSiteAfter); err != nil {
			slog.Error("PUT server-config: failed to record content URL same-site override change", "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to write settings file", nil)
			return
		}
	}

	if err := config.WriteSettingsFileLocked(settingsLock, settingsPath, newData); err != nil {
		fileAudits.notApplied(err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to write settings file", nil)
		return
	}
	settingsLock.Unlock()

	slog.Info("Server config updated via admin API",
		"user", user(GetUserIdentityFromContext(r.Context())),
	)

	// Attempt to reload applicable runtime settings (ApplySnapshot also
	// reconciles the hub-members binding for server.auth.default_user_role).
	reloadResults := s.reloadSettings()

	resp := map[string]interface{}{
		"status": "saved",
		"reload": reloadResults,
	}
	if len(saveWarnings) > 0 {
		resp["warnings"] = saveWarnings
	}
	writeJSON(w, http.StatusOK, resp)
}

// safeToEvictSaveWarnings returns, and logs, a warning for each runtime or
// profile that sets safe_to_evict on a non-Kubernetes runtime. The value is
// saved and ignored at agent start; this is the same rule as config
// validate. Used by both the file-mode and DB-mode PUT handlers.
func safeToEvictSaveWarnings(runtimes map[string]config.V1RuntimeConfig, profiles map[string]config.V1ProfileConfig) []string {
	warnings := config.SafeToEvictIgnoredWarnings(runtimes, profiles)
	for _, msg := range warnings {
		slog.Warn("Server config saved with an ignored setting", "warning", msg)
	}
	return warnings
}

// harnessArgsIgnoredSaveWarnings returns, and logs, a warning for each
// harness_configs entry that sets args for a harness type that ignores
// settings-level args. The value is saved and ignored at agent start; this is
// the same rule as config validate and settings load (ptone/scion#8532). Used
// by both the file-mode and DB-mode PUT handlers.
func harnessArgsIgnoredSaveWarnings(harnessConfigs map[string]config.HarnessConfigEntry) []string {
	warnings := config.HarnessArgsIgnoredWarnings(harnessConfigs)
	for _, msg := range warnings {
		slog.Warn("Server config saved with an ignored setting", "warning", msg)
	}
	return warnings
}

// shellHarnessIgnoredSaveWarnings returns, and logs, a warning for any
// harness_configs.shell or profiles.<name>.harness_overrides.shell entry. The
// entry is saved and ignored at agent start; this is the same rule as config
// validate and settings load. Used by both the file-mode and DB-mode PUT
// handlers.
func shellHarnessIgnoredSaveWarnings(harnessConfigs map[string]config.HarnessConfigEntry, profiles map[string]config.V1ProfileConfig) []string {
	warnings := config.ShellHarnessIgnoredWarnings(harnessConfigs, profiles)
	for _, msg := range warnings {
		slog.Warn("Server config saved with an ignored setting", "warning", msg)
	}
	return warnings
}

// reloadSettings re-reads the settings file and applies runtime-changeable values.
// Returns a summary of what was reloaded and what requires a restart.
//
// This is the file-mode path: it loads GlobalConfig from settings.yaml,
// builds a Layer1Snapshot, and delegates to applySnapshot. It is used only by
// a hub without OperationalSettings; with it (any DB driver) the service
// provides the snapshot instead.
func (s *Server) reloadSettings() map[string]interface{} {
	results := map[string]interface{}{
		"applied":          []string{},
		"requires_restart": []string{},
	}

	gc, err := config.LoadGlobalConfig(s.config.ConfigPath)
	if err != nil {
		slog.Error("Failed to reload global config", "error", err)
		results["error"] = err.Error()
		return results
	}

	snap := BuildLayer1SnapshotFromFile(gc)
	results = ApplySnapshot(s, snap)

	// Log level is a Layer-0 setting (per design §3.1): the server applies
	// it at startup, and live changes come only in file mode via
	// reloadSettings, not through OperationalSettings. It is applied even
	// when empty so that clearing it reverts to the default.
	applySnapshotLogLevel(gc.LogLevel)
	if gc.LogLevel != "" {
		applied := results["applied"].([]string)
		applied = append(applied, "log_level")
		results["applied"] = applied
	}

	// Detect container runtime changes and reload the co-located broker.
	// This covers the onboarding wizard flow where the user selects a
	// different runtime (e.g. podman) after the server auto-detected one
	// at startup. Without this, the broker continues using the stale
	// runtime until a manual server restart.
	s.mu.RLock()
	reloadFn := s.runtimeReloadFunc
	s.mu.RUnlock()
	if reloadFn != nil {
		if reloaded := reloadFn(); reloaded {
			applied := results["applied"].([]string)
			applied = append(applied, "broker_runtime")
			results["applied"] = applied
		}
	}

	return results
}

// setOrDeleteString applies an optional string update to the raw settings
// map: nil leaves the key untouched, "" deletes it, anything else sets it.
func setOrDeleteString(raw map[string]interface{}, key string, v *string) {
	if v == nil {
		return
	}
	if *v == "" {
		delete(raw, key)
		return
	}
	raw[key] = *v
}

// applySettingsUpdates merges the update request into the raw settings map.
// It is used only by tests of the non-server settings; the PUT handler
// uses applySettingsUpdatesFromBody. The two differ for the server
// section: here it is deep-merged from the typed request alone, so a zero
// value in req.Server cannot be told apart from an omitted field and keeps
// the stored value, while the PUT handler passes the request body so that
// an explicit null, or the zero value of a non-pointer field, clears a
// server field (see mergeServerSettings). Tests that
// assert on server fields must use applySettingsUpdatesFromBody with a
// real body.
func applySettingsUpdates(raw map[string]interface{}, req *ServerConfigUpdateRequest) {
	applySettingsUpdatesFromBody(raw, req, nil)
}

// applySettingsUpdatesFromBody is applySettingsUpdates with the raw PUT
// body, whose struct-typed section objects ("server", "telemetry",
// "auto_expose_ports", "quotas", "agent_secrets", "broker_policy", and
// "federation") tell mergeServerSettings and mergeSettingsSection which
// fields the client sent. A nil rawBody derives that from the typed
// request structs. It returns the warnings of the runtimes merge
// (mergeRuntimeEntries).
func applySettingsUpdatesFromBody(raw map[string]interface{}, req *ServerConfigUpdateRequest, rawBody []byte) []string {
	if req.SchemaVersion != nil {
		raw["schema_version"] = *req.SchemaVersion
	}
	// Top-level string settings: an explicit "" deletes the key from
	// settings.yaml; a nil pointer (key omitted) means "no change".
	setOrDeleteString(raw, "active_profile", req.ActiveProfile)
	setOrDeleteString(raw, "default_template", req.DefaultTemplate)
	setOrDeleteString(raw, "default_harness_config", req.DefaultHarnessConfig)
	setOrDeleteString(raw, "image_registry", req.ImageRegistry)
	setOrDeleteString(raw, "workspace_path", req.WorkspacePath)

	if req.Server != nil {
		mergeServerSettings(raw, req.Server, rawServerObject(rawBody))
	}
	// telemetry is deep-merged, as in DB mode (ptone/scion#4047): clients
	// send only part of it (the settings page leaves out filter, resource
	// and cloud headers, tls and batch), and the rest must be kept.
	if req.Telemetry != nil {
		mergeSettingsSection(raw, "telemetry", &req.Telemetry.V1TelemetryConfig, rawRequestObject(rawBody, "Telemetry"))
	}
	// runtimes: each sent entry is merged key by key on the stored one, so
	// a stored key the body leaves out is kept (ptone/scion#6580;
	// mergeRuntimeEntries). An entry the body leaves out is deleted.
	var runtimeMergeWarnings []string
	if req.Runtimes != nil {
		raw["runtimes"], runtimeMergeWarnings = mergeRuntimesFile(raw["runtimes"], req.Runtimes, sentRuntimesObject(rawBody))
	}
	if req.HarnessConfigs != nil {
		raw["harness_configs"] = marshalToMap(req.HarnessConfigs)
	}
	if req.Profiles != nil {
		raw["profiles"] = marshalToMap(req.Profiles)
	}

	if req.DefaultMaxTurns != nil {
		if *req.DefaultMaxTurns > 0 {
			raw["default_max_turns"] = *req.DefaultMaxTurns
		} else {
			delete(raw, "default_max_turns")
		}
	}
	if req.DefaultMaxModelCalls != nil {
		if *req.DefaultMaxModelCalls > 0 {
			raw["default_max_model_calls"] = *req.DefaultMaxModelCalls
		} else {
			delete(raw, "default_max_model_calls")
		}
	}
	if req.DefaultMaxDuration != nil {
		if *req.DefaultMaxDuration != "" {
			raw["default_max_duration"] = *req.DefaultMaxDuration
		} else {
			delete(raw, "default_max_duration")
		}
	}
	if req.DefaultResources != nil {
		raw["default_resources"] = marshalToMap(req.DefaultResources)
	}
	if req.DefaultModel != nil {
		if *req.DefaultModel != "" {
			raw["default_model"] = *req.DefaultModel
		} else {
			delete(raw, "default_model")
		}
	}
	// An explicit null clears default_thinking_level (handlePutServerConfig
	// sees it in the body); 0 is rejected before this runs
	// (rejectInvalidThinkingLevel), so it is never a silent clear.
	if req.DefaultThinkingLevel != nil {
		raw["default_thinking_level"] = *req.DefaultThinkingLevel
	}
	setOrDeleteString(raw, "default_max_agent_role", req.DefaultMaxAgentRole)
	setOrDeleteString(raw, "default_agent_role", req.DefaultAgentRole)
	setOrDeleteString(raw, "default_installation_agent_role", req.DefaultInstallationAgentRole)
	setOrDeleteString(raw, "default_runtime_broker", req.DefaultRuntimeBroker)
	if req.DefaultTimezone != nil {
		if *req.DefaultTimezone != "" {
			raw["default_timezone"] = *req.DefaultTimezone
		} else {
			delete(raw, "default_timezone")
		}
	}
	if req.DefaultGCPIdentityMode != nil {
		if *req.DefaultGCPIdentityMode != "" {
			raw["default_gcp_identity_mode"] = *req.DefaultGCPIdentityMode
		} else {
			delete(raw, "default_gcp_identity_mode")
		}
	}
	if req.DefaultGCPIdentityServiceAccountID != nil {
		if *req.DefaultGCPIdentityServiceAccountID != "" {
			raw["default_gcp_identity_service_account_id"] = *req.DefaultGCPIdentityServiceAccountID
		} else {
			delete(raw, "default_gcp_identity_service_account_id")
		}
	}
	if req.AutoInjectGcloudADC != nil {
		if *req.AutoInjectGcloudADC {
			raw["auto_inject_gcloud_adc"] = true
		} else {
			delete(raw, "auto_inject_gcloud_adc")
		}
	}
	// Single-field sections merge field by field like DB mode: {} keeps the
	// stored value, and an explicit null clears the field (removing the
	// section when nothing remains).
	if req.AutoExposePorts != nil {
		mergeSettingsSection(raw, "auto_expose_ports", req.AutoExposePorts, rawRequestObject(rawBody, "AutoExposePorts"))
	}
	if req.Quotas != nil {
		mergeSettingsSection(raw, "quotas", req.Quotas, rawRequestObject(rawBody, "Quotas"))
	}
	if req.AgentSecrets != nil {
		mergeSettingsSection(raw, "agent_secrets", req.AgentSecrets, rawRequestObject(rawBody, "AgentSecrets"))
	}
	if req.BrokerPolicy != nil {
		mergeSettingsSection(raw, "broker_policy", req.BrokerPolicy, rawRequestObject(rawBody, "BrokerPolicy"))
	}
	if req.Federation != nil {
		serverMap, ok := raw["server"].(map[string]interface{})
		if !ok {
			serverMap = make(map[string]interface{})
			raw["server"] = serverMap
		}
		// Merged field by field like telemetry, so a key the body omits
		// keeps its stored value (the DB-mode merge does the same; the
		// Federation page sends only the fields that changed). Lists such
		// as trusted_issuers are replaced as a whole; null or a zero value
		// clears a key.
		mergeSettingsSection(serverMap, "federation", req.Federation, rawRequestObject(rawBody, "Federation"))
		if len(serverMap) == 0 {
			delete(raw, "server")
		}
	}
	return runtimeMergeWarnings
}

// marshalToMap converts a struct to a map[string]interface{} via YAML round-trip.
func marshalToMap(v interface{}) interface{} {
	data, err := yamlv3.Marshal(v)
	if err != nil {
		return v
	}
	var m interface{}
	if err := yamlv3.Unmarshal(data, &m); err != nil {
		return v
	}
	return m
}

// user returns the email or ID string for logging purposes.
func user(u UserIdentity) string {
	if u == nil {
		return "unknown"
	}
	return u.Email()
}

// rejectInvalidThinkingLevel writes a 422 and returns true when a PUT sends
// a default_thinking_level outside 1-100 (the settings schema range). An
// explicit null, not 0, clears the level; 0 is rejected rather than treated
// as a clear, so a client that sends 0 for "unset" learns of it instead of
// clearing the value by accident (ptone/scion#3898). Shared by the DB-backed
// and file-mode server-config PUT handlers.
func rejectInvalidThinkingLevel(w http.ResponseWriter, level *int) bool {
	return rejectInvalidDefaultThinkingLevel(w, "default_thinking_level", level)
}

// validateAndNormalizeDefaultRuntimeBroker validates a non-empty
// agent_defaults.default_runtime_broker value against registered brokers and
// normalizes it in place to the matched broker's canonical ID. Clearing
// (nil, "", or whitespace-only) is always permitted without a broker lookup.
// Flat brokers with a gated runtime target type (e.g. cloudrun while
// hub.flat_cloudrun_target is off) are refused with their runtime-target
// refusal (412/422). Shared by the DB-backed and file-mode PUT handlers.
func validateAndNormalizeDefaultRuntimeBroker(ctx context.Context, w http.ResponseWriter, s *Server, val *string) bool {
	if val == nil {
		return true
	}
	trimmed := strings.TrimSpace(*val)
	if trimmed == "" {
		*val = ""
		return true
	}
	if s == nil || s.store == nil {
		slog.Error("PUT server-config: cannot validate default_runtime_broker without store", "broker", trimmed)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to validate default_runtime_broker", nil)
		return false
	}
	broker, err := s.findBrokerByIDOrSlug(ctx, trimmed)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeSettingsFieldError(w, "default_runtime_broker", fmt.Sprintf("runtime broker %q not found", trimmed))
			return false
		}
		slog.Error("PUT server-config: failed to look up default_runtime_broker", "broker", trimmed, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to validate default_runtime_broker", nil)
		return false
	}
	if broker.IsFlat() && broker.RuntimeTarget != nil {
		if refusal := s.flatTargetTypeRefusal(broker.RuntimeTarget.Type); refusal != nil {
			writeRuntimeTargetRefusal(w, refusal)
			return false
		}
	}
	*val = broker.ID
	return true
}

// defaultRuntimeBrokerEnvLocked reports whether agent_defaults.default_runtime_broker
// is pinned by an environment variable (SCION_SERVER_* or SCION_SEED_*).
func defaultRuntimeBrokerEnvLocked(ops *OperationalSettings) bool {
	if ops != nil {
		for _, k := range ops.EnvOverriddenKeys() {
			if k == "default_runtime_broker" {
				return true
			}
		}
	}
	if strings.TrimSpace(config.LoadSeedEnvKoanf().String("default_runtime_broker")) != "" {
		return true
	}
	if strings.TrimSpace(config.LoadEnvKoanf().String("default_runtime_broker")) != "" {
		return true
	}
	for _, e := range config.ServerEnvEntries() {
		if e.Path != "default_runtime_broker" {
			continue
		}
		if strings.TrimSpace(os.Getenv(e.Canonical)) != "" {
			return true
		}
		for _, alias := range e.Aliases {
			if strings.TrimSpace(os.Getenv(alias)) != "" {
				return true
			}
		}
	}
	return false
}

// clearDeletedBrokerFromHubDefault checks whether the deleted broker is
// currently referenced by agent_defaults.default_runtime_broker. In writable
// DB or file mode it clears the setting, refreshes the in-memory operational
// settings snapshot, and records an info log + audit event. When the setting
// is env-locked or clearing fails, it logs a warning without failing broker
// deletion.
func clearDeletedBrokerFromHubDefault(
	ctx context.Context,
	s *Server,
	broker *store.RuntimeBroker,
	actorID, clientIP string,
	credentialDetails map[string]string,
) {
	if s == nil || broker == nil {
		return
	}
	hubDefault := strings.TrimSpace(s.hubAgentDefaults().DefaultRuntimeBroker)
	if hubDefault == "" {
		return
	}
	matches := hubDefault == broker.ID ||
		(broker.Name != "" && strings.EqualFold(hubDefault, broker.Name)) ||
		(broker.Slug != "" && strings.EqualFold(hubDefault, broker.Slug))
	if !matches {
		return
	}

	ops := s.GetOperationalSettings()
	if defaultRuntimeBrokerEnvLocked(ops) {
		slog.Warn("Deleted runtime broker is still referenced by env-locked agent_defaults.default_runtime_broker",
			"broker_id", broker.ID,
			"broker_name", broker.Name,
			"default_runtime_broker", hubDefault,
		)
		return
	}

	if ops != nil {
		updatedBy := actorID
		if u := GetUserIdentityFromContext(ctx); u != nil && u.Email() != "" {
			updatedBy = u.Email()
		}
		row, err := ops.store.GetHubSetting(ctx, "agent_defaults")
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			slog.Warn("Failed to read agent_defaults while clearing deleted default_runtime_broker",
				"broker_id", broker.ID,
				"broker_name", broker.Name,
				"error", err,
			)
			return
		}
		if row != nil && row.Origin != "" && row.Origin != "managed" && row.Origin != "seeded" {
			slog.Warn("Deleted runtime broker is still referenced by non-writable agent_defaults.default_runtime_broker",
				"broker_id", broker.ID,
				"broker_name", broker.Name,
				"origin", row.Origin,
				"default_runtime_broker", hubDefault,
			)
			return
		}

		docMap := make(map[string]json.RawMessage)
		if row != nil && len(row.Value) > 0 {
			if err := json.Unmarshal(row.Value, &docMap); err != nil {
				slog.Warn("Failed to decode agent_defaults while clearing deleted default_runtime_broker",
					"broker_id", broker.ID,
					"broker_name", broker.Name,
					"error", err,
				)
				return
			}
		} else if ops.bootstrapKoanf != nil {
			if baseDoc, err := opsettings.ExtractSectionFromKoanf(ops.bootstrapKoanf, "agent_defaults"); err == nil && len(baseDoc) > 0 {
				_ = json.Unmarshal(baseDoc, &docMap)
			}
		}
		delete(docMap, "default_runtime_broker")
		newDoc, err := json.Marshal(docMap)
		if err != nil {
			slog.Warn("Failed to encode agent_defaults while clearing deleted default_runtime_broker",
				"broker_id", broker.ID,
				"broker_name", broker.Name,
				"error", err,
			)
			return
		}
		var expectedRev int64
		if row != nil {
			expectedRev = row.Revision
		}
		if _, err := ops.Update(ctx, "agent_defaults", newDoc, updatedBy, expectedRev, "managed"); err != nil {
			slog.Warn("Failed to clear agent_defaults.default_runtime_broker after deleting runtime broker",
				"broker_id", broker.ID,
				"broker_name", broker.Name,
				"error", err,
			)
			return
		}
		ApplySnapshot(s, ops.Snapshot())
	} else {
		settingsDir := s.config.ConfigPath
		if settingsDir == "" {
			var err error
			settingsDir, err = config.GetGlobalDir()
			if err != nil {
				slog.Warn("Failed to resolve settings directory while clearing deleted default_runtime_broker",
					"broker_id", broker.ID,
					"broker_name", broker.Name,
					"error", err,
				)
				return
			}
		}
		settingsPath := filepath.Join(settingsDir, "settings.yaml")
		settingsLock, err := config.LockSettingsDir(settingsDir)
		if err != nil {
			slog.Warn("Failed to lock settings directory while clearing deleted default_runtime_broker",
				"broker_id", broker.ID,
				"broker_name", broker.Name,
				"error", err,
			)
			return
		}
		dir, err := scionfs.Open(settingsDir, scionfs.Options{Policy: scionfs.PolicyPrivateState})
		if err != nil {
			settingsLock.Unlock()
			slog.Warn("Failed to open settings directory while clearing deleted default_runtime_broker",
				"broker_id", broker.ID,
				"broker_name", broker.Name,
				"error", err,
			)
			return
		}
		data, err := dir.ReadFile("settings.yaml")
		_ = dir.Close()
		if err != nil {
			settingsLock.Unlock()
			slog.Warn("Failed to read settings.yaml while clearing deleted default_runtime_broker",
				"broker_id", broker.ID,
				"broker_name", broker.Name,
				"error", err,
			)
			return
		}
		var raw map[string]interface{}
		if err := yamlv3.Unmarshal(data, &raw); err != nil {
			settingsLock.Unlock()
			slog.Warn("Failed to parse settings.yaml while clearing deleted default_runtime_broker",
				"broker_id", broker.ID,
				"broker_name", broker.Name,
				"error", err,
			)
			return
		}
		if raw == nil {
			raw = make(map[string]interface{})
		}
		delete(raw, "default_runtime_broker")
		newData, err := yamlv3.Marshal(raw)
		if err != nil {
			settingsLock.Unlock()
			slog.Warn("Failed to marshal settings.yaml while clearing deleted default_runtime_broker",
				"broker_id", broker.ID,
				"broker_name", broker.Name,
				"error", err,
			)
			return
		}
		if err := config.WriteSettingsFileLocked(settingsLock, settingsPath, newData); err != nil {
			settingsLock.Unlock()
			slog.Warn("Failed to write settings.yaml while clearing deleted default_runtime_broker",
				"broker_id", broker.ID,
				"broker_name", broker.Name,
				"error", err,
			)
			return
		}
		settingsLock.Unlock()
		s.reloadSettings()
	}

	slog.Info("Cleared agent_defaults.default_runtime_broker because its runtime broker was deleted",
		"broker_id", broker.ID,
		"broker_name", broker.Name,
		"previous_value", hubDefault,
		"actor_id", actorID,
	)
	LogBrokerSettingsEvent(ctx, s.auditLogger, broker.ID, broker.Name, actorID, clientIP,
		mergeBrokerAuditDetails(credentialDetails,
			"setting", "agent_defaults.default_runtime_broker",
			"action", "cleared",
			"previous_value", sanitizeForLog(hubDefault, 256),
			"reason", "runtime_broker_deleted",
		),
	)
}

// rejectInvalidDefaultThinkingLevel is the default thinking level check
// shared by the server-config PUT and the project settings PUT
// (ptone/scion#4052): one rule for every settings default, 1-100, with an
// explicit null as the only clear. field is the request key named in the
// message and in details.field.
func rejectInvalidDefaultThinkingLevel(w http.ResponseWriter, field string, level *int) bool {
	if level == nil || validDefaultThinkingLevel(*level) {
		return false
	}
	writeSettingsFieldError(w, field,
		fmt.Sprintf("invalid %s %d: must be between 1 and 100; send null to clear it", field, *level))
	return true
}

// rejectNullFederation writes a 422 and returns true when a server-config
// PUT sends the top-level federation member as null. A null section used to
// answer 200 and change nothing (ptone/scion#4326). It is refused rather
// than read as a clear because a clear is ambiguous (an empty section, or
// back to the bootstrap value); the section reset route restores the
// bootstrap value, and explicit field values (false, [], "") clear fields.
// Shared by the DB-backed and file-mode server-config PUT handlers.
func rejectNullFederation(w http.ResponseWriter, rawBody []byte) bool {
	top, err := parseFieldPresence(rawBody)
	if err != nil {
		return false // the typed decode reports malformed bodies
	}
	if v, sent := top.sentFold("federation"); !sent || !isJSONNull(v) {
		return false
	}
	writeFederationRefused(w,
		"federation cannot be null: to restore the bootstrap federation settings use "+
			"DELETE /api/v1/admin/server-config/sections/federation (database-backed hubs); "+
			"to clear individual fields send them explicitly (false, [] or \"\")")
	return true
}

// validDefaultThinkingLevel reports whether n is in the range a settings
// default thinking level may hold (1-100). An agent's own thinking_level
// also accepts 0; a default does not, because 0 used to be sent for "unset".
func validDefaultThinkingLevel(n int) bool {
	return n >= 1 && n <= 100
}

// validateFileModeMergedBranding validates the merged server.hub.branding map
// in file-mode handlePutServerConfig, failing closed (HTTP 422) if any parent
// map is malformed or the merged branding value cannot be JSON-encoded.
func validateFileModeMergedBranding(w http.ResponseWriter, raw map[string]interface{}, prevBranding *config.BrandingConfig) bool {
	srvRaw, exists := raw["server"]
	if !exists || srvRaw == nil {
		return true
	}
	srvMap, ok := srvRaw.(map[string]interface{})
	if !ok {
		writeSettingsFieldError(w, "server", "server section in settings.yaml is not an object")
		return false
	}
	hubRaw, exists := srvMap["hub"]
	if !exists || hubRaw == nil {
		return true
	}
	hubMap, ok := hubRaw.(map[string]interface{})
	if !ok {
		writeSettingsFieldError(w, "server.hub", "server.hub section in settings.yaml is not an object")
		return false
	}
	brandRaw, exists := hubMap["branding"]
	if !exists || brandRaw == nil {
		return true
	}
	brandDoc, mErr := json.Marshal(brandRaw)
	if mErr != nil {
		writeSettingsFieldError(w, config.BrandingSectionKey, fmt.Sprintf("invalid branding settings in settings.yaml: %v", mErr))
		return false
	}
	var brandCfg config.BrandingConfig
	if uErr := json.Unmarshal(brandDoc, &brandCfg); uErr != nil {
		writeSettingsFieldError(w, config.BrandingSectionKey, fmt.Sprintf("invalid branding settings in settings.yaml: %v", uErr))
		return false
	}
	if normErrs := config.NormalizeBrandingAssetsWithPrev(&brandCfg, prevBranding); len(normErrs) > 0 {
		prefix := config.BrandingSectionKey + "."
		for i := range normErrs {
			normErrs[i].Path = strings.TrimPrefix(normErrs[i].Path, prefix)
		}
		writeSettingsValidation(w, "", sectionValidationEntries(opsettings.BrandingSectionName, normErrs), nil)
		return false
	}
	normalizedDoc, nmErr := json.Marshal(&brandCfg)
	if nmErr != nil {
		writeSettingsFieldError(w, config.BrandingSectionKey, fmt.Sprintf("failed to encode normalised branding settings: %v", nmErr))
		return false
	}
	var normalizedMap map[string]interface{}
	if uErr2 := json.Unmarshal(normalizedDoc, &normalizedMap); uErr2 != nil {
		writeSettingsFieldError(w, config.BrandingSectionKey, fmt.Sprintf("failed to decode normalised branding settings: %v", uErr2))
		return false
	}
	hubMap["branding"] = normalizedMap
	brandDoc = normalizedDoc
	if errs := opsettings.Validate(opsettings.BrandingSectionName, brandDoc); len(errs) > 0 {
		writeSettingsValidation(w, "", sectionValidationEntries(opsettings.BrandingSectionName, errs), nil)
		return false
	}
	return true
}

// serverHarnessIconsBackend implements hubbranding.HarnessIconsBackend against
// the Server's live operational settings (DB mode) or settings.yaml (file mode).
type serverHarnessIconsBackend struct {
	s *Server
}

func (b serverHarnessIconsBackend) GetHarnessIconsState(_ context.Context) (*hubbranding.HarnessIconsCollectionResponse, error) {
	b.s.mu.RLock()
	brandingCfg := b.s.config.Branding.Clone()
	pkgDefaults := make(map[string]packageHarnessIconDefault, len(b.s.packageHarnessIcons))
	for k, v := range b.s.packageHarnessIcons {
		pkgDefaults[k] = v
	}
	b.s.mu.RUnlock()

	resolved := b.s.ResolvedBranding()

	overrides := make(map[string]hubbranding.HarnessIconOverride)
	if brandingCfg != nil {
		for k, raw := range brandingCfg.HarnessIcons {
			u, mt, nbytes, _, err := config.BrandHarnessDataURIInfo(raw, k)
			if err != nil {
				continue
			}
			overrides[k] = hubbranding.HarnessIconOverride{
				DataURL:   raw,
				MediaType: mt,
				Bytes:     nbytes,
				URL:       u,
			}
		}
	}

	defaults := make(map[string]hubbranding.PackageHarnessIconDefault, len(pkgDefaults))
	for k, v := range pkgDefaults {
		defaults[k] = hubbranding.PackageHarnessIconDefault{
			URL:        v.ServingURL,
			ConfigID:   v.ConfigID,
			ConfigName: v.ConfigName,
			ConfigSlug: v.ConfigSlug,
			LogoPath:   v.LogoPath,
		}
	}

	usedBytes := 0
	for _, a := range resolved.Assets {
		usedBytes += len(a.Data)
	}
	for _, a := range resolved.HarnessAssets {
		usedBytes += len(a.Data)
	}

	return &hubbranding.HarnessIconsCollectionResponse{
		Overrides:       overrides,
		PackageDefaults: defaults,
		Budget: hubbranding.HarnessIconsBudget{
			UsedBytes: usedBytes,
			MaxBytes:  config.MaxBrandTotalBytes,
			UsedCount: len(resolved.HarnessIcons),
			MaxCount:  config.MaxBrandHarnessIcons,
		},
	}, nil
}

func (b serverHarnessIconsBackend) PutHarnessIconOverride(ctx context.Context, key, dataURL, updatedBy string) (*hubbranding.HarnessIconByKeyResponse, error) {
	if err := b.mutateBrandingHarnessIcon(ctx, key, dataURL, false, updatedBy); err != nil {
		return nil, err
	}
	state, err := b.GetHarnessIconsState(ctx)
	if err != nil {
		return nil, err
	}
	return hubbranding.BuildHarnessIconByKeyResponse(key, state), nil
}

func (b serverHarnessIconsBackend) DeleteHarnessIconOverride(ctx context.Context, key, updatedBy string) (*hubbranding.HarnessIconByKeyResponse, error) {
	if err := b.mutateBrandingHarnessIcon(ctx, key, "", true, updatedBy); err != nil {
		return nil, err
	}
	state, err := b.GetHarnessIconsState(ctx)
	if err != nil {
		return nil, err
	}
	return hubbranding.BuildHarnessIconByKeyResponse(key, state), nil
}

func (b serverHarnessIconsBackend) mutateBrandingHarnessIcon(ctx context.Context, key, dataURL string, remove bool, updatedBy string) error {
	applyMutation := func(prev *config.BrandingConfig) (*config.BrandingConfig, json.RawMessage, error) {
		next := prev.Clone()
		if next == nil {
			next = &config.BrandingConfig{}
		}
		if remove {
			if len(next.HarnessIcons) > 0 {
				delete(next.HarnessIcons, key)
				if len(next.HarnessIcons) == 0 {
					next.HarnessIcons = nil
				}
			}
		} else {
			if next.HarnessIcons == nil {
				next.HarnessIcons = make(map[string]string)
			}
			next.HarnessIcons[key] = dataURL
		}

		if normErrs := config.NormalizeBrandingAssetsWithPrev(next, prev); len(normErrs) > 0 {
			return nil, nil, &hubbranding.ValidationError{Message: normErrs[0].Message}
		}
		bs := opsettings.BrandingSettings{BrandingConfig: *next}
		doc, err := json.Marshal(bs)
		if err != nil {
			return nil, nil, fmt.Errorf("encode branding settings: %w", err)
		}
		if valErrs := opsettings.Validate(opsettings.BrandingSectionName, doc); len(valErrs) > 0 {
			return nil, nil, &hubbranding.ValidationError{Message: valErrs[0].Message}
		}
		return next, doc, nil
	}

	if ops := b.s.operationalSettings.Load(); ops != nil {
		for attempt := 0; attempt < maxBrandingHarnessIconCASAttempts; attempt++ {
			prev, expectedRev, readErr := readBrandingSectionForCAS(ctx, ops)
			if readErr != nil {
				return readErr
			}
			_, doc, err := applyMutation(prev)
			if err != nil {
				return err
			}
			if hook := testHookBeforeBrandingIconUpsert; hook != nil {
				hook(attempt)
			}
			_, _, err = ops.updateInternalWithTxHook(ctx, opsettings.BrandingSectionName, doc, updatedBy, expectedRev, "managed", false, nil)
			if errors.Is(err, store.ErrRevisionConflict) {
				continue
			}
			if err != nil {
				return err
			}
			ApplySnapshot(b.s, ops.Snapshot())
			return nil
		}
		return &hubbranding.ConflictError{Message: "branding settings were modified concurrently; retry the request"}
	}

	if b.s.config.ConfigPath != "" {
		globalDir := b.s.config.ConfigPath
		settingsPath := config.GetSettingsPath(globalDir)
		settingsLock, err := config.LockSettingsDir(globalDir)
		if err != nil {
			return err
		}
		defer settingsLock.Unlock()

		var raw map[string]interface{}
		if data, readErr := os.ReadFile(settingsPath); readErr == nil {
			if uErr := yamlv3.Unmarshal(data, &raw); uErr != nil {
				return fmt.Errorf("parse settings.yaml: %w", uErr)
			}
		}
		if raw == nil {
			raw = make(map[string]interface{})
		}

		b.s.mu.RLock()
		prev := b.s.config.Branding.Clone()
		b.s.mu.RUnlock()

		_, doc, err := applyMutation(prev)
		if err != nil {
			return err
		}
		var brandMap map[string]interface{}
		if err := json.Unmarshal(doc, &brandMap); err != nil {
			return err
		}

		serverMap, _ := raw["server"].(map[string]interface{})
		if serverMap == nil {
			serverMap = make(map[string]interface{})
			raw["server"] = serverMap
		}
		hubMap, _ := serverMap["hub"].(map[string]interface{})
		if hubMap == nil {
			hubMap = make(map[string]interface{})
			serverMap["hub"] = hubMap
		}
		hubMap["branding"] = brandMap

		newData, err := yamlv3.Marshal(raw)
		if err != nil {
			return err
		}
		if err := config.WriteSettingsFileLocked(settingsLock, settingsPath, newData); err != nil {
			return err
		}
		settingsLock.Unlock()
		b.s.reloadSettings()
		return nil
	}

	// In-memory fallback (unit tests without OperationalSettings or ConfigPath).
	b.s.mu.Lock()
	defer b.s.mu.Unlock()
	next, _, err := applyMutation(b.s.config.Branding)
	if err != nil {
		return err
	}
	b.s.applyBrandingLocked(next)
	return nil
}

const maxBrandingHarnessIconCASAttempts = 4

// testHookBeforeBrandingIconUpsert is an optional test hook invoked between
// reading the branding section revision and calling updateInternalWithTxHook.
var testHookBeforeBrandingIconUpsert func(attempt int)

// readBrandingSectionForCAS reads the branding section and its exact DB
// revision together so single-key harness-icon mutations use compare-and-swap
// instead of last-writer-wins.
func readBrandingSectionForCAS(ctx context.Context, ops *OperationalSettings) (*config.BrandingConfig, int64, error) {
	if ops.store != nil {
		row, err := ops.store.GetHubSetting(ctx, opsettings.BrandingSectionName)
		if err == nil {
			var bs opsettings.BrandingSettings
			if len(row.Value) > 0 {
				if uErr := json.Unmarshal(row.Value, &bs); uErr != nil {
					return nil, 0, fmt.Errorf("decode stored branding section: %w", uErr)
				}
			}
			return &bs.BrandingConfig, row.Revision, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return nil, 0, err
		}
		// Section does not exist in DB yet: start from startup/bootstrap
		// branding with expectedRevision 0 (create-only CAS).
		return ops.Snapshot().Branding.Clone(), 0, nil
	}
	return ops.Snapshot().Branding.Clone(), ops.SectionRevision(opsettings.BrandingSectionName), nil
}
