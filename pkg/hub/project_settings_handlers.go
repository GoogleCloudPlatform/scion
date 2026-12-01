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
	"io"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// Annotation keys for project settings stored in project annotations.
//
// When adding a key here, add it to projectSettingKeys below as well.
// TestProjectSettingKeys_NoDrift enforces this.
const (
	projectSettingDefaultTemplate        = "scion.io/default-template"
	projectSettingDefaultHarnessConfig   = "scion.io/default-harness-config"
	projectSettingDefaultHarnessAuth     = "scion.io/default-harness-auth"
	projectSettingDefaultModel           = "scion.io/default-model"
	projectSettingDefaultThinkingLevel   = "scion.io/default-thinking-level"
	projectSettingTelemetryEnabled       = "scion.io/telemetry-enabled"
	projectSettingTrajectoryCapture      = "scion.io/trajectory-capture"
	projectSettingAutoExposePortsEnabled = "scion.io/auto-expose-ports-enabled"
	projectSettingActiveProfile          = "scion.io/active-profile"

	// Default agent limits
	projectSettingDefaultMaxTurns      = "scion.io/default-max-turns"
	projectSettingDefaultMaxModelCalls = "scion.io/default-max-model-calls"
	projectSettingDefaultMaxDuration   = "scion.io/default-max-duration"

	// Default GCP identity
	projectSettingDefaultGCPIdentityMode = "scion.io/default-gcp-identity-mode"
	projectSettingDefaultGCPIdentitySAID = "scion.io/default-gcp-identity-service-account-id"
	// JSON object: broker profile name -> registered SA ID.
	projectSettingDefaultGCPIdentitySAIDByProfile = "scion.io/default-gcp-identity-service-account-id-by-profile"
	// JSON object: flat Runtime Broker ID -> registered SA ID.
	projectSettingDefaultGCPIdentitySAIDByBroker = "scion.io/default-gcp-identity-service-account-id-by-broker"

	// Default resource spec (flat keys)
	projectSettingDefaultResourcesCPUReq = "scion.io/default-resources-cpu-request"
	projectSettingDefaultResourcesMemReq = "scion.io/default-resources-memory-request"
	projectSettingDefaultResourcesCPULim = "scion.io/default-resources-cpu-limit"
	projectSettingDefaultResourcesMemLim = "scion.io/default-resources-memory-limit"
	projectSettingDefaultResourcesDisk   = "scion.io/default-resources-disk"

	// Agent authorization
	projectSettingMaxAgentRole                 = "scion.io/max-agent-role"
	projectSettingDefaultAgentRole             = "scion.io/default-agent-role"
	projectSettingDefaultInstallationAgentRole = "scion.io/default-installation-agent-role"

	// Usage / token budget policy
	projectSettingUsageUnmeasuredPolicy = "scion.io/usage-unmeasured-policy"

	// Standalone System One evaluation opt-in (ptone/scion#10138)
	projectSettingSystemOneEvaluation                = "scion.io/system-one-evaluation"
	projectSettingSystemOneEvaluationInstances       = "scion.io/system-one-evaluation-instances"
	projectSettingSystemOneEvaluationDefaultInstance = "scion.io/system-one-evaluation-default-instance"
)

// Valid values for projectSettingSystemOneEvaluation (design §4.6).
const (
	SystemOneEvaluationModeOff            = "off"
	SystemOneEvaluationModeUsers          = "users"
	SystemOneEvaluationModeUsersAndAgents = "users_and_agents"
)

// Valid values for projectSettingUsageUnmeasuredPolicy (usage.unmeasured_policy).
// When set to "deny" and an active non-zero raw-token cap applies, launches
// whose harness reports no live token counts (unmeasured, unknown, or
// calls_only per usage.yaml) are refused with 403 budget_unmeasured.
const (
	UsageUnmeasuredPolicyAllow = "allow"
	UsageUnmeasuredPolicyDeny  = "deny"
)

// projectSettingKeys is the authoritative list of scion.io/* annotation keys
// that constitute project settings. Anything not in this list is not a project
// setting: it will not be copied by clone, nor reported by the resolved
// settings endpoint.
//
// No production code reads this list yet. The intended consumers are the
// project clone endpoint and the resolved-settings endpoint, which land in
// later phases of this workstream; the list is introduced ahead of them so that
// "copy the project settings" has one precise definition rather than three
// approximate ones. Until those land, the registry's working value is
// TestProjectSettingKeys_NoDrift below, which fails the build when a new
// projectSetting* constant is not registered. Registry and guard are a single
// executable invariant and should stay together — the list without the test is
// merely an unused variable, and is reported as one by the linter.
//
// This is the single source of truth for "what is a project setting". A key
// omitted here would be silently dropped when a project is cloned; a key
// wrongly added here would be exposed in API responses and propagated into
// clones. Errors in both directions are user-visible bugs, so treat edits to
// this list as a change to the project-settings contract rather than as a list
// edit.
//
// Two properties are maintained deliberately and are enforced by
// TestProjectSettingKeys_NoDrift:
//
//  1. Every projectSetting* constant declared above appears here exactly once.
//     A new setting that is not registered fails the build's tests rather than
//     going unnoticed until someone loses it on clone.
//  2. The order matches the constant declaration order above, which in turn
//     matches the table in .design/project-templates.md §3.1, so all three can
//     be diffed by eye.
//
// Note the scope: these are keys in project.Annotations. project.Labels is a
// separate map that also carries scion.io/* keys — scion.io/system and
// scion.io/global, set on the Global project at cmd/server_broker.go. Those are
// system markers rather than project settings, so they do not belong here.
// (Other scion.io/* keys such as scion.io/plugin, scion.io/broker-type and
// scion.io/broker-role are RuntimeBroker labels and never appear on a project
// at all.)
//
// Phase 4 (clone) label policy, recorded here because this comment is the
// nearest thing to a spec for it: clone copies scion.dev/* labels and drops the
// scion.io/* prefix entirely — a prefix rule rather than a two-key denylist, so
// that a future system marker is not silently propagated into clones.
//
// One scion.dev/ label is excluded: store.LabelWorkspaceMode
// ("scion.dev/workspace-mode") is NOT copied raw. deriveCloneWorkspaceMode
// (project_workspace_mode.go) re-derives it from the source's label: the mode
// is kept only when store.ValidateWorkspaceMode accepts it for the clone's
// git-ness (after any gitRemote override) and dropped otherwise, so a non-git
// per-agent template stays empty-per-agent and becomes clone-per-agent with a
// git remote, while e.g. worktree-per-agent on a non-git clone is dropped. A
// legacy raw "empty-per-agent" label is normalised to "per-agent" only on a
// non-git source. Copying it raw would let a clone carry a workspace mode
// inconsistent with its own remote, which SharingMode() and its callers would
// then evaluate against mismatched state.
//
// Finally, do not try to "complete" this list from the settings endpoint's
// keys. It also knows bucket, runtimes, harnesses and profiles, which it
// refuses on PUT (projectSettingsNotStoredFields) and never returns on GET
// (hubclient.ProjectSettings no longer has fields for them,
// ptone/scion#5360). They are not annotation-backed, so their absence here is
// correct and loses nothing on clone.
var projectSettingKeys = []string{
	projectSettingDefaultTemplate,
	projectSettingDefaultHarnessConfig,
	projectSettingDefaultHarnessAuth,
	projectSettingDefaultModel,
	projectSettingDefaultThinkingLevel,
	projectSettingTelemetryEnabled,
	projectSettingTrajectoryCapture,
	projectSettingAutoExposePortsEnabled,
	projectSettingActiveProfile,

	// Default agent limits
	projectSettingDefaultMaxTurns,
	projectSettingDefaultMaxModelCalls,
	projectSettingDefaultMaxDuration,

	// Default GCP identity
	projectSettingDefaultGCPIdentityMode,
	projectSettingDefaultGCPIdentitySAID,
	projectSettingDefaultGCPIdentitySAIDByProfile,
	projectSettingDefaultGCPIdentitySAIDByBroker,

	// Default resource spec (flat keys)
	projectSettingDefaultResourcesCPUReq,
	projectSettingDefaultResourcesMemReq,
	projectSettingDefaultResourcesCPULim,
	projectSettingDefaultResourcesMemLim,
	projectSettingDefaultResourcesDisk,

	// Agent authorization
	projectSettingMaxAgentRole,
	projectSettingDefaultAgentRole,
	projectSettingDefaultInstallationAgentRole,

	// Usage / token budget policy
	projectSettingUsageUnmeasuredPolicy,

	// Standalone System One evaluation opt-in
	projectSettingSystemOneEvaluation,
	projectSettingSystemOneEvaluationInstances,
	projectSettingSystemOneEvaluationDefaultInstance,
}

// handleProjectSettings handles GET/PUT on /api/v1/projects/{projectId}/settings.
func (s *Server) handleProjectSettings(w http.ResponseWriter, r *http.Request, projectID string) {
	ctx := r.Context()

	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		if err == store.ErrNotFound {
			NotFound(w, "Project")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return
	}

	switch r.Method {
	case http.MethodGet:
		// Project isolation runs before the authorization check so a cross-project
		// agent caller keeps its 404 and is not told the project exists.
		if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil {
			if project.ID != agentIdent.ProjectID() {
				NotFound(w, "Project")
				return
			}
		}
		if !s.authorize(w, r, Resource{
			Type:    "project",
			ID:      project.ID,
			OwnerID: project.OwnerID,
		}, ActionRead) {
			return
		}

		resp := projectSettingsWithWarnings{
			ProjectSettings: s.projectSettingsForResponse(project),
			Revision:        project.SettingsRevision,
		}
		if s.experimentEnabled(experiments.TokenomicsTrajectoryCapture) {
			status := s.resolveTrajectoryCapturePolicy(ctx, project)
			resp.TrajectoryCapture = &status
		}
		writeJSON(w, http.StatusOK, resp)

	case http.MethodPut:
		if userIdent, ok := identity.(UserIdentity); ok {
			decision := s.authzService.CheckAccess(ctx, userIdent, Resource{
				Type:    "project",
				ID:      project.ID,
				OwnerID: project.OwnerID,
			}, ActionUpdate)
			if !decision.Allowed {
				Forbidden(w)
				return
			}
		} else {
			Forbidden(w)
			return
		}

		if r.Body == nil {
			BadRequest(w, "Invalid request body: empty request body")
			return
		}
		// Read whole because it is decoded twice (mergeProjectSettingsPut).
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSettingsBodySize))
		if err != nil {
			BadRequest(w, "Invalid request body: "+err.Error())
			return
		}
		// Refused before anything is merged or stored: these fields decode
		// but are never stored at the project layer.
		if msg := projectSettingsNotStoredFieldError(body); msg != "" {
			BadRequest(w, msg)
			return
		}
		var revReq struct {
			ExpectedRevision *int64 `json:"expected_revision"`
		}
		if err := json.Unmarshal(body, &revReq); err != nil {
			BadRequest(w, "Invalid request body: "+err.Error())
			return
		}
		stored := projectSettingsFromAnnotations(project)
		merged, present, err := mergeProjectSettingsPut(stored, body)
		if err != nil {
			BadRequest(w, "Invalid request body: "+err.Error())
			return
		}

		// Validation runs on the merged result. A field the request does
		// not carry keeps its stored value and is not re-validated, so a
		// stored value that has since gone stale does not block an
		// unrelated partial update.
		// The hub server-config rule (ptone/scion#4052): 1-100, and null
		// (not 0) clears.
		if present[projectSettingsFieldThinkingLevel] &&
			rejectInvalidDefaultThinkingLevel(w, projectSettingsFieldThinkingLevel, merged.DefaultThinkingLevel) {
			return
		}

		// A count limit is 0 (Unlimited) or more; null clears it
		// (ptone/scion#3925).
		for _, f := range []struct {
			name  string
			value *int
		}{
			{projectSettingsFieldMaxTurns, merged.DefaultMaxTurns},
			{projectSettingsFieldMaxModelCalls, merged.DefaultMaxModelCalls},
		} {
			if present[f.name] && f.value != nil && *f.value < 0 {
				writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError,
					fmt.Sprintf("invalid %s %d: must be 0 (Unlimited) or more; send null to clear it", f.name, *f.value),
					map[string]interface{}{"field": f.name})
				return
			}
		}
		if present[projectSettingsFieldMaxDuration] {
			if err := api.ValidateDurationLimit(projectSettingsFieldMaxDuration, merged.DefaultMaxDuration); err != nil {
				writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError,
					err.Error(),
					map[string]interface{}{"field": projectSettingsFieldMaxDuration})
				return
			}
		}

		if ceilings := s.agentLimitCeilings(); !ceilings.IsEmpty() {
			var turns, calls *int
			var dur string
			if present[projectSettingsFieldMaxTurns] {
				turns = merged.DefaultMaxTurns
			}
			if present[projectSettingsFieldMaxModelCalls] {
				calls = merged.DefaultMaxModelCalls
			}
			if present[projectSettingsFieldMaxDuration] {
				dur = merged.DefaultMaxDuration
			}
			if v := validateLimitsAgainstCeilings(
				projectSettingsFieldMaxTurns, turns,
				projectSettingsFieldMaxModelCalls, calls,
				projectSettingsFieldMaxDuration, dur,
				ceilings,
			); v != nil {
				writeLimitCeilingRefusal(w, v)
				return
			}
		}

		if present[projectSettingsFieldMaxAgentRole] && merged.MaxAgentRole != "" && !ValidAgentRole(AgentRole(merged.MaxAgentRole)) {
			BadRequest(w, "maxAgentRole must be one of none, readonly, baseline, full")
			return
		}

		if present[projectSettingsFieldDefaultAgentRole] && merged.DefaultAgentRole != "" && !ValidAgentRole(AgentRole(merged.DefaultAgentRole)) {
			BadRequest(w, "defaultAgentRole must be one of none, readonly, baseline, full")
			return
		}

		if present[projectSettingsFieldDefaultInstallationAgentRole] && merged.DefaultInstallationAgentRole != "" && !ValidAgentRole(AgentRole(merged.DefaultInstallationAgentRole)) {
			BadRequest(w, "defaultInstallationAgentRole must be one of none, readonly, baseline, full")
			return
		}

		if present[projectSettingsFieldUsageUnmeasuredPolicy] {
			storedPolicy := ""
			if stored != nil {
				storedPolicy = stored.UsageUnmeasuredPolicy
			}
			if !s.tokenBudgetsEnabled() {
				if merged.UsageUnmeasuredPolicy != storedPolicy {
					writeRuntimeTargetRefusal(w, experimentDisabledRefusal(experiments.TokenomicsTokenBudgets))
					return
				}
			} else if merged.UsageUnmeasuredPolicy != "" &&
				merged.UsageUnmeasuredPolicy != UsageUnmeasuredPolicyAllow &&
				merged.UsageUnmeasuredPolicy != UsageUnmeasuredPolicyDeny {
				BadRequest(w, "usageUnmeasuredPolicy must be one of allow, deny")
				return
			}
		}

		alreadyStoredFalse := stored != nil && stored.TelemetryEnabled != nil && !*stored.TelemetryEnabled
		if present[projectSettingsFieldTelemetryEnabled] && merged.TelemetryEnabled != nil && !*merged.TelemetryEnabled && !alreadyStoredFalse && s.telemetryEnforced() {
			writeError(w, http.StatusConflict, ErrCodeTelemetryEnforcedByHub,
				"telemetry is enforced by the hub operator and cannot be disabled at the project level",
				map[string]interface{}{"field": projectSettingsFieldTelemetryEnabled})
			return
		}

		if present[projectSettingsFieldTrajectoryCapture] {
			if !s.experimentEnabled(experiments.TokenomicsTrajectoryCapture) {
				writeTrajectoryCaptureExperimentDisabled(w, projectSettingsFieldTrajectoryCapture)
				return
			}
			if merged.TrajectoryCapture != "" && !telemetrycontract.IsValidTrajectoryCapturePolicy(merged.TrajectoryCapture) {
				BadRequest(w, "trajectoryCapture must be one of full, metadata_only, off")
				return
			}
			alreadyStoredSame := stored != nil && stored.TrajectoryCapture == merged.TrajectoryCapture
			if (merged.TrajectoryCapture == telemetrycontract.TrajectoryCapturePolicyMetadataOnly ||
				merged.TrajectoryCapture == telemetrycontract.TrajectoryCapturePolicyOff) &&
				!alreadyStoredSame &&
				!s.trajectoryAllowProjectOptOut() {
				writeError(w, http.StatusForbidden, telemetrycontract.TrajectoryErrCaptureOptOutDisallowed,
					"trajectory capture opt-out is disallowed by Hub policy",
					map[string]interface{}{"field": projectSettingsFieldTrajectoryCapture})
				return
			}
		}

		// changedProfileDefaults holds the per-profile entries this request
		// adds or changes: the entries that were validated, and the only
		// ones warned about after the save.
		changedProfileDefaults, ok := s.validateDefaultGCPIdentity(w, ctx, project, merged, present)
		if !ok {
			return
		}

		if !s.validateSystemOneEvaluationSettings(w, ctx, identity, project, merged, present) {
			return
		}

		applyProjectSettingsToAnnotations(project, merged)

		updated, err := s.store.UpdateProjectSettings(ctx, project.ID, project.Annotations, revReq.ExpectedRevision)
		if err != nil {
			if errors.Is(err, store.ErrRevisionConflict) {
				currentRev := project.SettingsRevision
				if fresh, getErr := s.store.GetProject(ctx, project.ID); getErr == nil && fresh != nil {
					currentRev = fresh.SettingsRevision
				}
				var expectedRev int64
				if revReq.ExpectedRevision != nil {
					expectedRev = *revReq.ExpectedRevision
				}
				writeSettingsRevisionConflict(w,
					"Project settings changed concurrently; reload and save again.",
					[]map[string]interface{}{settingsConflictEntry("project_settings", expectedRev, currentRev)},
					nil)
				return
			}
			writeErrorFromErr(w, err, "")
			return
		}
		project = updated

		s.events.PublishProjectUpdated(ctx, project)
		if present[projectSettingsFieldActiveProfile] {
			s.onProjectActiveProfileSaved(ctx, project)
		}
		unlimitedSet := s.recordProjectUnlimitedLimits(ctx, project, stored, merged)
		warnings := s.profileDefaultSAWarnings(ctx, project.ID, changedProfileDefaults)
		warnings = append(warnings, s.projectUnlimitedBrokerWarnings(ctx, project.ID, unlimitedSet)...)
		resp := projectSettingsWithWarnings{
			ProjectSettings: s.projectSettingsForResponse(project),
			Revision:        project.SettingsRevision,
			Warnings:        warnings,
		}
		if s.experimentEnabled(experiments.TokenomicsTrajectoryCapture) {
			status := s.resolveTrajectoryCapturePolicy(ctx, project)
			resp.TrajectoryCapture = &status
		}
		writeJSON(w, http.StatusOK, resp)

	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPut)
	}
}

// validateDefaultGCPIdentity rejects a default GCP identity that agent creation
// would later refuse to apply. It writes the error response itself and returns
// ok false when the caller must stop. changedProfileDefaults holds the
// per-profile default entries the request adds or changes, which are the
// ones it validated (validateProfileDefaultSAIDs); it is empty when the
// request does not carry the per-profile map.
//
// Without this, the PUT stored the service account ID unvalidated and returned
// 200, while createAgentInProject silently fell back to metadataMode=block for
// every agent created afterwards. The operator saw a saved setting that did
// nothing, with no error at any layer. The three checks below are exactly the
// three conditions that path tests, so a 200 here means the setting will apply.
//
// Verified is checked at write time and can go stale afterwards: the service
// account may later be deleted or un-verified, which puts a validly-saved
// default back into the silent-block path. That residue is deliberately not
// handled here — it is tracked separately against the consumption site, because
// no amount of write-time validation can subsume it.
func (s *Server) validateDefaultGCPIdentity(w http.ResponseWriter, ctx context.Context, project *store.Project, merged *hubclient.ProjectSettings, present map[string]bool) (changedProfileDefaults map[string]string, ok bool) {
	// block is accepted as a default for every project, including one bound
	// to Kubernetes brokers: those brokers run a block agent as the
	// configured block KSA, or the namespace default KSA, with no GCP
	// identity granted by Scion (ptone/scion#4067). A broker older than that
	// support still refuses block at dispatch; the docs tell operators to
	// upgrade brokers before setting a block default, rather than the hub
	// gating on a broker version it does not track.

	// The per-profile map is validated only when the request replaces it;
	// a kept map was validated when it was saved.
	if present[projectSettingsFieldGCPIdentitySAIDByProfile] {
		changedProfileDefaults, ok = s.validateProfileDefaultSAIDs(w, ctx, project, merged.DefaultGCPIdentityServiceAccountIDByProfile)
		if !ok {
			return nil, false
		}
	}

	// The per-broker map is likewise validated only when the request
	// replaces it. Writes are gated on hub.flat_runtime_brokers.
	if present[projectSettingsFieldGCPIdentitySAIDByBroker] {
		if !s.validateBrokerDefaultSAIDs(w, ctx, project, merged.DefaultGCPIdentityServiceAccountIDByBroker) {
			return nil, false
		}
	}

	// The project-wide mode and service account are checked together, on
	// their merged values, whenever the request changes either one: a
	// request that sets only the mode is checked against the stored
	// service account, and one that clears only the service account is
	// checked against the stored mode. A request that touches neither
	// leaves the stored pair as it is and does not re-validate it.
	if !present[projectSettingsFieldGCPIdentityMode] && !present[projectSettingsFieldGCPIdentitySAID] {
		return changedProfileDefaults, true
	}

	// Setting a passthrough default needs the setter's own passthrough
	// authority. Agent create and scheduled dispatch re-check it for the
	// agent's creator (projectDefaultPassthroughAllowed), but a project
	// owner must not be able to save a default that hands out a broker
	// identity they could not use themselves.
	if present[projectSettingsFieldGCPIdentityMode] &&
		merged.DefaultGCPIdentityMode == store.GCPMetadataModePassthrough &&
		!s.authorizeProjectDefaultPassthrough(w, ctx, project) {
		return nil, false
	}

	// mode=assign with no service account is the same defect wearing different
	// clothes: the consumption path falls straight through to block.
	if merged.DefaultGCPIdentityMode == store.GCPMetadataModeAssign && merged.DefaultGCPIdentityServiceAccountID == "" {
		BadRequest(w, "default GCP identity mode 'assign' requires a service account; set defaultGCPIdentityServiceAccountID or choose another mode")
		return nil, false
	}

	// Empty means clear. Clearing must always be permitted — it is the
	// operator's only escape from a value that has since gone bad.
	if merged.DefaultGCPIdentityServiceAccountID == "" {
		return changedProfileDefaults, true
	}

	// The service account itself is checked only when this request sets
	// it, or selects assign, which is what makes it apply. A request that
	// moves the mode away from assign (or clears it) leaves the stored
	// account unused, so a stored account that has since gone bad must not
	// block that escape either.
	if !present[projectSettingsFieldGCPIdentitySAID] &&
		merged.DefaultGCPIdentityMode != store.GCPMetadataModeAssign {
		return changedProfileDefaults, true
	}

	// Deliberately identical to the not-reachable message below. Distinguishing
	// them would make this endpoint an existence oracle: a project owner could
	// enumerate other projects' service account IDs by watching which ones fail
	// differently. "Does not exist" and "exists but is not yours" are one answer.
	//
	// The check itself lives in validateProjectDefaultSAID, shared with the
	// per-profile map.
	if !s.validateProjectDefaultSAID(w, ctx, project, merged.DefaultGCPIdentityServiceAccountID, "the project default") {
		return nil, false
	}
	return changedProfileDefaults, true
}

// authorizeProjectDefaultPassthrough checks the caller on ctx may set a
// passthrough project default. A project default only ever grants
// passthrough on the hub's embedded broker (hubDefaultPassthroughAllowed), so
// the caller's passthrough authority (evaluatePassthroughIdentity) is checked
// against that broker. A hub without exactly one embedded broker cannot apply
// the default at all, and refuses it. It writes the error response itself and
// returns false when the caller must stop.
func (s *Server) authorizeProjectDefaultPassthrough(w http.ResponseWriter, ctx context.Context, project *store.Project) bool {
	state := s.waitForEmbeddedBroker(ctx)
	if state.id == "" {
		BadRequest(w, "default GCP identity mode 'passthrough' is only available on a hub with an embedded broker; choose another mode")
		return false
	}
	broker, err := s.store.GetRuntimeBroker(ctx, state.id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return false
	}
	if broker == nil {
		BadRequest(w, "default GCP identity mode 'passthrough' is only available on a hub with an embedded broker; choose another mode")
		return false
	}
	projectID := ""
	if project != nil {
		projectID = project.ID
	}
	if d := s.evaluatePassthroughIdentity(ctx, nil, broker, projectID, SurfacePassthroughProjectDefault); d != nil {
		slog.InfoContext(ctx, "project-default GCP passthrough refused at save: caller lacks passthrough authority",
			"surface", SurfacePassthroughProjectDefault, "project_id", project.ID, "broker", broker.ID)
		d.write(w)
		return false
	}
	return true
}

// validateProjectDefaultSAID checks that saID names a service account that
// is reachable from project and verified: the same conditions the create
// path's default rungs (resolveDefaultSAAssignmentCore) test, so a saved
// default applies. what names the setting in the not-verified message. It
// writes the error response itself and returns false when the caller must
// stop.
func (s *Server) validateProjectDefaultSAID(w http.ResponseWriter, ctx context.Context, project *store.Project, saID, what string) bool {
	// See validateDefaultGCPIdentity: not-found and not-reachable share one
	// message so the endpoint is not an existence oracle.
	//
	// This helper shares the msgSANotAvailableInProject literal with the agent
	// create and PATCH paths, so the project default, each per-profile default,
	// agent create and agent PATCH all give the same message text. Separate
	// copies of a string whose entire value is that they match would be
	// separate chances to stop matching.
	const notAvailable = msgSANotAvailableInProject

	sa, err := s.store.GetGCPServiceAccount(ctx, saID)
	if err != nil {
		// errors.Is, as on agent create and PATCH: a wrapped ErrNotFound must
		// get the same answer as the not-reachable case below, not a 404.
		if errors.Is(err, store.ErrNotFound) {
			BadRequest(w, notAvailable)
			return false
		}
		writeErrorFromErr(w, err, "")
		return false
	}

	if !sa.ReachableFromProject(project.ID) {
		BadRequest(w, notAvailable)
		return false
	}

	// Safe to be specific: this service account is already readable by this
	// caller, so naming its state discloses nothing they cannot already see.
	if !gcpServiceAccountVerified(sa) {
		writeError(w, http.StatusBadRequest, ErrCodeIdentityNotVerified,
			"GCP service account is not verified; verify it before setting it as "+what+". "+
				identityVerifyRemedy(sa.Scope), nil)
		return false
	}

	if saReferencePreconditions(sa) != nil {
		BadRequest(w, saAssignTranslationRecordMsg)
		return false
	}

	return true
}

// Bounds on the per-profile default service account map. Profile names are
// not checked against the profiles brokers report (a broker may be offline
// when the setting is saved); they only have to look like a profile name.
const (
	maxProfileDefaultSAEntries = 64
	maxProfileDefaultNameLen   = 63
)

// profileDefaultNamePattern is the accepted profile-name charset: letters,
// digits, '-' and '_', starting with a letter or digit, at most
// maxProfileDefaultNameLen characters. Dots are excluded because settings
// loading splits dotted profile names.
var profileDefaultNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)

// validateProfileDefaultSAIDs checks the per-profile default service account
// map a request sets against the stored one: at most
// maxProfileDefaultSAEntries entries, and for each added or changed entry a
// profile name matching profileDefaultNamePattern and a service account
// that passes validateProjectDefaultSAID. A nil or empty map is always
// accepted (nil keeps the stored map, empty clears it). It returns the
// added or changed entries, and ok false when it wrote an error response
// and the caller must stop.
//
// Only added or changed entries are checked (changedProfileDefaultSAIDs).
// The map is replaced as a whole, so a request that sets or removes one
// profile resends the others; an entry kept as stored was validated when it
// was saved, and re-checking it would let a stored entry that has since gone
// stale (its account deleted or un-verified) block an unrelated change. For
// the same reason removing an entry is always allowed: it is the operator's
// escape from an entry that has gone bad, as clearing the project default is.
func (s *Server) validateProfileDefaultSAIDs(w http.ResponseWriter, ctx context.Context, project *store.Project, byProfile map[string]string) (changed map[string]string, ok bool) {
	stored := profileDefaultSAIDsFromAnnotations(project.Annotations)
	// A map over the bound is accepted only when it adds no profile to the
	// stored map (its profiles are a subset of the stored ones), so a
	// stored map already over the bound, written directly or saved before
	// the bound was lowered, can still shrink or have entries changed but
	// never gain a profile.
	if len(byProfile) > maxProfileDefaultSAEntries && !profileKeysSubset(byProfile, stored) {
		BadRequest(w, fmt.Sprintf("defaultGCPIdentityServiceAccountIDByProfile: at most %d entries are allowed", maxProfileDefaultSAEntries))
		return nil, false
	}
	changed = changedProfileDefaultSAIDs(stored, byProfile)
	// Sorted so the first reported error is deterministic.
	for _, profile := range slices.Sorted(maps.Keys(changed)) {
		saID := changed[profile]
		if !profileDefaultNamePattern.MatchString(profile) {
			BadRequest(w, fmt.Sprintf("defaultGCPIdentityServiceAccountIDByProfile: profile name %q is invalid; use 1-%d letters, digits, '-' or '_', starting with a letter or digit", profile, maxProfileDefaultNameLen))
			return nil, false
		}
		if saID == "" {
			BadRequest(w, fmt.Sprintf("defaultGCPIdentityServiceAccountIDByProfile[%s]: a service account ID is required; remove the entry to clear it", profile))
			return nil, false
		}
		if !s.validateProjectDefaultSAID(w, ctx, project, saID, fmt.Sprintf("the default for profile %q", profile)) {
			return nil, false
		}
	}
	return changed, true
}

// profileKeysSubset reports whether every profile in next is also in stored.
func profileKeysSubset(next, stored map[string]string) bool {
	for profile := range next {
		if _, ok := stored[profile]; !ok {
			return false
		}
	}
	return true
}

// changedProfileDefaultSAIDs returns the entries of next that are not in
// stored with the same service account ID: the entries a per-profile
// default PUT adds or changes. Removed entries are not included.
func changedProfileDefaultSAIDs(stored, next map[string]string) map[string]string {
	changed := make(map[string]string, len(next))
	for profile, saID := range next {
		if old, ok := stored[profile]; ok && old == saID {
			continue
		}
		changed[profile] = saID
	}
	return changed
}

// profileDefaultSAIDsFromAnnotations decodes the per-profile default service
// account annotation. A missing, empty or malformed value yields nil (the
// annotation is written only by setProfileDefaultSAIDsAnnotation, so a
// malformed value means a hand edit; it is logged and ignored).
func profileDefaultSAIDsFromAnnotations(annotations map[string]string) map[string]string {
	raw := annotations[projectSettingDefaultGCPIdentitySAIDByProfile]
	if raw == "" {
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		slog.Warn("ignoring malformed per-profile default GCP service account annotation",
			"annotation", projectSettingDefaultGCPIdentitySAIDByProfile, "error", err)
		return nil
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// setProfileDefaultSAIDsAnnotation stores m as the per-profile default
// service account annotation, or deletes the annotation when m is empty.
func setProfileDefaultSAIDsAnnotation(annotations map[string]string, m map[string]string) {
	if annotations == nil {
		// Callers initialize the map; nothing can be stored without one.
		return
	}
	if len(m) == 0 {
		delete(annotations, projectSettingDefaultGCPIdentitySAIDByProfile)
		return
	}
	// encoding/json sorts map keys, so the stored value is stable.
	b, err := json.Marshal(m)
	if err != nil {
		// A map[string]string always marshals; keep the stored value rather
		// than writing a partial one.
		return
	}
	annotations[projectSettingDefaultGCPIdentitySAIDByProfile] = string(b)
}

const maxBrokerDefaultSAEntries = maxProfileDefaultSAEntries

func defaultBrokerLabel(broker *store.RuntimeBroker) string {
	if broker == nil {
		return ""
	}
	if name := strings.TrimSpace(broker.Name); name != "" {
		return name
	}
	return broker.ID
}

// validateBrokerDefaultSAIDs checks the per-broker default service account map
// a request sets against the stored one. Writes that set or modify the map are
// gated on experiments.FlatRuntimeBrokers (412 experiment_disabled). Added or
// changed entries must name an existing flat Runtime Broker and a verified
// service account reachable from the project; unchanged and removed entries
// (including stale entries for since-deleted brokers) are always allowed.
func (s *Server) validateBrokerDefaultSAIDs(w http.ResponseWriter, ctx context.Context, project *store.Project, byBroker map[string]string) bool {
	stored := brokerDefaultSAIDsFromAnnotations(project.Annotations)
	if !s.experimentEnabled(experiments.FlatRuntimeBrokers) {
		if !maps.Equal(stored, byBroker) {
			writeRuntimeTargetRefusal(w, experimentDisabledRefusal(experiments.FlatRuntimeBrokers))
			return false
		}
		return true
	}
	if len(byBroker) > maxBrokerDefaultSAEntries && !profileKeysSubset(byBroker, stored) {
		BadRequest(w, fmt.Sprintf("defaultGCPIdentityServiceAccountIDByBroker: at most %d entries are allowed", maxBrokerDefaultSAEntries))
		return false
	}
	changed := changedProfileDefaultSAIDs(stored, byBroker)
	for _, brokerID := range slices.Sorted(maps.Keys(changed)) {
		saID := strings.TrimSpace(changed[brokerID])
		trimmedID := strings.TrimSpace(brokerID)
		if trimmedID == "" || trimmedID != brokerID {
			BadRequest(w, fmt.Sprintf("defaultGCPIdentityServiceAccountIDByBroker: Runtime Broker ID %q is invalid", brokerID))
			return false
		}
		if saID == "" {
			BadRequest(w, fmt.Sprintf("defaultGCPIdentityServiceAccountIDByBroker[%s]: a service account ID is required; remove the entry to clear it", brokerID))
			return false
		}
		broker, err := s.store.GetRuntimeBroker(ctx, brokerID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				BadRequest(w, fmt.Sprintf("defaultGCPIdentityServiceAccountIDByBroker[%s]: Runtime Broker %q not found", brokerID, brokerID))
				return false
			}
			writeErrorFromErr(w, err, "")
			return false
		}
		if broker == nil {
			BadRequest(w, fmt.Sprintf("defaultGCPIdentityServiceAccountIDByBroker[%s]: Runtime Broker %q not found", brokerID, brokerID))
			return false
		}
		if !broker.IsFlat() {
			BadRequest(w, fmt.Sprintf("defaultGCPIdentityServiceAccountIDByBroker[%s]: Runtime Broker %q is a profile-based Runtime Broker; per-broker defaults apply only to flat Runtime Brokers (use defaultGCPIdentityServiceAccountIDByProfile for profile-based brokers)", brokerID, defaultBrokerLabel(broker)))
			return false
		}
		if !s.validateProjectDefaultSAID(w, ctx, project, saID, fmt.Sprintf("the default for Runtime Broker %q", defaultBrokerLabel(broker))) {
			return false
		}
		// Normalize any whitespace around saID before persisting.
		byBroker[brokerID] = saID
	}
	return true
}

// brokerDefaultSAIDsFromAnnotations decodes the per-broker default service
// account annotation. A missing, empty or malformed value yields nil.
func brokerDefaultSAIDsFromAnnotations(annotations map[string]string) map[string]string {
	raw := annotations[projectSettingDefaultGCPIdentitySAIDByBroker]
	if raw == "" {
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		slog.Warn("ignoring malformed per-broker default GCP service account annotation",
			"annotation", projectSettingDefaultGCPIdentitySAIDByBroker, "error", err)
		return nil
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// setBrokerDefaultSAIDsAnnotation stores m as the per-broker default service
// account annotation, or deletes the annotation when m is empty.
func setBrokerDefaultSAIDsAnnotation(annotations map[string]string, m map[string]string) {
	if annotations == nil {
		return
	}
	if len(m) == 0 {
		delete(annotations, projectSettingDefaultGCPIdentitySAIDByBroker)
		return
	}
	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	annotations[projectSettingDefaultGCPIdentitySAIDByBroker] = string(b)
}

// isKubernetesRuntimeType reports whether a BrokerProfile.Type names the
// Kubernetes runtime, under any spelling the runtime factory accepts
// (pkg/runtime/factory.go): "kubernetes" itself, the "k8s" alias, and
// "remote" (normalized to "kubernetes" before dispatch). Phase 1
// (pkg/runtimebroker/start_context.go, ptone/scion#2338) classifies by this
// same string set, checked against the resolved runtime's Name() rather than
// a stored profile field, so the two cannot drift on which spellings count.
//
// A profile's Type is the profile's resolved runtime type: the explicit
// `type:` of the runtime entry the profile's `runtime:` field references,
// else that entry's key (cmd/broker.go buildBrokerProfiles and
// cmd/server_broker.go buildStoreBrokerProfiles, the same rule as the
// broker's /info in pkg/runtimebroker/handlers.go). So `runtimes.gke-prod:
// {type: kubernetes}` referenced by `runtime: gke-prod` reports Type
// "kubernetes", and a key spelled "docker" with `type: kubernetes` reports
// "kubernetes" too. Profile names are never inspected. A record registered
// by an older broker, or by a broker that could not load its settings,
// still carries the runtime key as Type and is classified by that key, as
// before, until the broker registers again.
func isKubernetesRuntimeType(t string) bool {
	switch t {
	case "kubernetes", "k8s", "remote":
		return true
	default:
		return false
	}
}

// JSON field names of hubclient.ProjectSettings that the PUT handler refers
// to by name. TestMergeProjectSettingsPut_EveryField checks them against the
// struct tags.
const (
	projectSettingsFieldThinkingLevel                = "defaultThinkingLevel"
	projectSettingsFieldMaxTurns                     = "defaultMaxTurns"
	projectSettingsFieldMaxModelCalls                = "defaultMaxModelCalls"
	projectSettingsFieldMaxDuration                  = "defaultMaxDuration"
	projectSettingsFieldTelemetryEnabled             = "telemetryEnabled"
	projectSettingsFieldTrajectoryCapture            = "trajectoryCapture"
	projectSettingsFieldAutoExposePortsEnabled       = "autoExposePortsEnabled"
	projectSettingsFieldMaxAgentRole                 = "maxAgentRole"
	projectSettingsFieldDefaultAgentRole             = "defaultAgentRole"
	projectSettingsFieldDefaultInstallationAgentRole = "defaultInstallationAgentRole"
	projectSettingsFieldUsageUnmeasuredPolicy        = "usageUnmeasuredPolicy"
	projectSettingsFieldGCPIdentityMode              = "defaultGCPIdentityMode"
	projectSettingsFieldGCPIdentitySAID              = "defaultGCPIdentityServiceAccountID"
	projectSettingsFieldGCPIdentitySAIDByProfile     = "defaultGCPIdentityServiceAccountIDByProfile"
	projectSettingsFieldGCPIdentitySAIDByBroker      = "defaultGCPIdentityServiceAccountIDByBroker"
	projectSettingsFieldActiveProfile                = "activeProfile"
	projectSettingsFieldSystemOneEvaluation          = "systemOneEvaluation"
	projectSettingsFieldSystemOneEvalInstances       = "systemOneEvaluationInstances"
	projectSettingsFieldSystemOneEvalDefaultInst     = "systemOneEvaluationDefaultInstance"
)

// projectSettingsNullClearsFields are the fields for which JSON null clears
// the stored value instead of keeping it. Each is tri-state: false is a real
// stored value for the switches, unset means "inherit the hub default", and
// there is no empty value that could express the reset. The thinking level
// has no empty value either: 0 is refused (1-100, ptone/scion#4052).
var projectSettingsNullClearsFields = map[string]bool{
	projectSettingsFieldThinkingLevel:          true,
	projectSettingsFieldTelemetryEnabled:       true,
	projectSettingsFieldAutoExposePortsEnabled: true,
	// The count limits are tri-state too: 0 is Unlimited, so only null can
	// express "inherit" (ptone/scion#3925).
	projectSettingsFieldMaxTurns:      true,
	projectSettingsFieldMaxModelCalls: true,
}

// projectSettingsNotStoredFields are the request keys the project settings
// endpoint does not store (hubclient.ProjectSettings has no fields for them,
// ptone/scion#5360): bucket, runtimes, harnesses and profiles are read from
// server and Runtime Broker settings, never from a project's settings. A PUT carrying one of them with a value is
// refused (projectSettingsNotStoredFieldError) instead of being accepted
// and dropped.
var projectSettingsNotStoredFields = []string{"bucket", "runtimes", "harnesses", "profiles"}

// projectSettingsNotStoredFieldError returns the 400 message for a PUT body
// that carries a projectSettingsNotStoredFields field with a non-null
// value, or "" when it carries none. Keys match as encoding/json matches
// them (projectSettingsFieldIndex: exact, else Unicode case folding), so
// no spelling the decoder accepts gets through. A null value is allowed:
// on this endpoint null means "keep", so it asks for no change. A body
// that is not a JSON object is left to mergeProjectSettingsPut, which
// reports it. The message names the field and never echoes its value.
func projectSettingsNotStoredFieldError(body []byte) string {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return ""
	}
	var found []string
	for _, k := range slices.Sorted(maps.Keys(raw)) {
		if isJSONNull(raw[k]) {
			continue
		}
		if i := projectSettingsFieldIndex(projectSettingsNotStoredFields, k); i >= 0 {
			found = append(found, projectSettingsNotStoredFields[i])
		}
	}
	if len(found) == 0 {
		return ""
	}
	slices.Sort(found)
	found = slices.Compact(found)
	return fmt.Sprintf("%s: not a project setting; bucket, runtimes, harnesses and profiles are not stored at the project layer and are configured in server or Runtime Broker settings",
		strings.Join(quoteFieldNames(found), ", "))
}

func quoteFieldNames(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = strconv.Quote(s)
	}
	return out
}

// mergeProjectSettingsPut applies a project settings PUT body to the stored
// settings and returns the merged result, plus the set of fields (by JSON
// name) the body replaced.
//
// The PUT has merge semantics, field by field:
//
//   - A field absent from the body keeps its stored value.
//   - A field set to JSON null also keeps its stored value, except the
//     tri-state fields in projectSettingsNullClearsFields, where null clears.
//   - A field set to its empty value clears it: "" for strings, {} for
//     defaultGCPIdentityServiceAccountIDByProfile and defaultResources.
//     defaultMaxTurns and defaultMaxModelCalls are tri-state: null clears
//     them and 0 is Unlimited (ptone/scion#3925).
//   - Any other value replaces the stored value. Object-valued fields
//     (defaultResources, the per-profile map) are replaced as a whole, not
//     merged key by key.
//
// Field names are matched as encoding/json matches them when it decodes the
// same body into the struct: exactly, or else under Unicode case folding.
// Two keys that name the same field are rejected. The merge walks the struct by
// reflection, so a field added to hubclient.ProjectSettings gets the same
// rule without further code here.
func mergeProjectSettingsPut(stored *hubclient.ProjectSettings, body []byte) (*hubclient.ProjectSettings, map[string]bool, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, nil, err
	}
	var req hubclient.ProjectSettings
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, nil, err
	}
	merged := *stored
	mv := reflect.ValueOf(&merged).Elem()
	rv := reflect.ValueOf(req)
	t := mv.Type()
	names := make([]string, t.NumField())
	for i := range names {
		names[i] = serializedJSONFieldName(t.Field(i))
	}

	// Map each body key to the field encoding/json decodes it into. Keys
	// are visited in sorted order so a duplicate is reported the same way
	// every time. Two keys naming one field would make the result depend
	// on map iteration order, so they are refused. Unknown keys are
	// ignored, as the decoder ignores them.
	byField := make(map[int]string, len(raw))
	for _, k := range slices.Sorted(maps.Keys(raw)) {
		i := projectSettingsFieldIndex(names, k)
		if i < 0 {
			continue
		}
		if prev, dup := byField[i]; dup {
			return nil, nil, fmt.Errorf("duplicate field %q: keys %q and %q both name it", names[i], prev, k)
		}
		byField[i] = k
	}

	present := make(map[string]bool, len(byField))
	for i, k := range byField {
		// encoding/json stores map values without surrounding whitespace,
		// so the shared isJSONNull literal check is exact here.
		if isJSONNull(raw[k]) {
			if !projectSettingsNullClearsFields[names[i]] {
				continue
			}
			mv.Field(i).Set(reflect.Zero(t.Field(i).Type))
		} else {
			mv.Field(i).Set(rv.Field(i))
		}
		present[names[i]] = true
	}
	return &merged, present, nil
}

// projectSettingsFieldIndex returns the index in names of the field a body
// key decodes into, or -1 for an unknown key. Like encoding/json, it
// prefers an exact match and otherwise matches under Unicode case folding
// (strings.EqualFold), so a key such as "defaultMaxTurn\u017f" (long s)
// names defaultMaxTurns here exactly as it does for the decoder.
func projectSettingsFieldIndex(names []string, key string) int {
	for i, name := range names {
		if name != "" && name == key {
			return i
		}
	}
	for i, name := range names {
		if name != "" && strings.EqualFold(name, key) {
			return i
		}
	}
	return -1
}

// serializedJSONFieldName returns the JSON name of an exported struct field, or ""
// when the field is not serialized.
func serializedJSONFieldName(f reflect.StructField) string {
	if !f.IsExported() {
		return ""
	}
	tag := f.Tag.Get("json")
	if tag == "-" {
		return ""
	}
	if name, _, _ := strings.Cut(tag, ","); name != "" {
		return name
	}
	return f.Name
}

// projectSettingsForResponse returns projectSettingsFromAnnotations(project)
// with experiment-gated fields blanked when their experiment is disabled, so
// GET /settings, PUT /settings, and GET /settings/resolved all stay
// byte-for-byte unchanged while the experiment is off.
func (s *Server) projectSettingsForResponse(project *store.Project) *hubclient.ProjectSettings {
	settings := projectSettingsFromAnnotations(project)
	if !s.tokenBudgetsEnabled() {
		settings.UsageUnmeasuredPolicy = ""
	}
	if s == nil || !s.experimentEnabled(experiments.TokenomicsTrajectoryCapture) {
		settings.TrajectoryCapture = ""
	}
	return settings
}

// projectSettingsFromAnnotations reads project settings from the project's annotations map.
func projectSettingsFromAnnotations(project *store.Project) *hubclient.ProjectSettings {
	settings := &hubclient.ProjectSettings{}
	if project.Annotations == nil {
		return settings
	}

	settings.DefaultTemplate = project.Annotations[projectSettingDefaultTemplate]
	settings.DefaultHarnessConfig = project.Annotations[projectSettingDefaultHarnessConfig]
	settings.DefaultHarnessAuth = project.Annotations[projectSettingDefaultHarnessAuth]
	settings.DefaultModel = project.Annotations[projectSettingDefaultModel]
	// A stored level outside 1-100 reads as unset (inherit). Before
	// ptone/scion#4052 the PUT accepted 0, meant as a clear; such a value is
	// neither reported nor applied to new agents, and the next save of any
	// field removes it.
	if val, ok := project.Annotations[projectSettingDefaultThinkingLevel]; ok {
		if n, err := strconv.Atoi(val); err == nil && validDefaultThinkingLevel(n) {
			settings.DefaultThinkingLevel = &n
		}
	}
	if v := project.Annotations[projectSettingActiveProfile]; v != "" {
		settings.ActiveProfile = &v
	}

	if val, ok := project.Annotations[projectSettingTelemetryEnabled]; ok {
		if b, err := strconv.ParseBool(val); err == nil {
			settings.TelemetryEnabled = &b
		}
	}

	if val := strings.TrimSpace(project.Annotations[projectSettingTrajectoryCapture]); telemetrycontract.IsValidTrajectoryCapturePolicy(val) {
		settings.TrajectoryCapture = val
	}

	if val, ok := project.Annotations[projectSettingAutoExposePortsEnabled]; ok {
		if b, err := strconv.ParseBool(val); err == nil {
			settings.AutoExposePortsEnabled = &b
		}
	}

	// Default agent limits
	settings.DefaultMaxTurns = countLimitAnnotation(project.Annotations, projectSettingDefaultMaxTurns)
	settings.DefaultMaxModelCalls = countLimitAnnotation(project.Annotations, projectSettingDefaultMaxModelCalls)
	settings.DefaultMaxDuration = project.Annotations[projectSettingDefaultMaxDuration]

	// Default GCP identity
	settings.DefaultGCPIdentityMode = project.Annotations[projectSettingDefaultGCPIdentityMode]
	settings.DefaultGCPIdentityServiceAccountID = project.Annotations[projectSettingDefaultGCPIdentitySAID]
	settings.DefaultGCPIdentityServiceAccountIDByProfile = profileDefaultSAIDsFromAnnotations(project.Annotations)
	settings.DefaultGCPIdentityServiceAccountIDByBroker = brokerDefaultSAIDsFromAnnotations(project.Annotations)

	// Default resources (flat annotation keys)
	res := projectResourcesFromAnnotations(project.Annotations)
	if res != nil {
		settings.DefaultResources = res
	}

	// Agent authorization
	settings.MaxAgentRole = project.Annotations[projectSettingMaxAgentRole]
	settings.DefaultAgentRole = project.Annotations[projectSettingDefaultAgentRole]
	settings.DefaultInstallationAgentRole = project.Annotations[projectSettingDefaultInstallationAgentRole]

	// Usage / token budget policy
	settings.UsageUnmeasuredPolicy = project.Annotations[projectSettingUsageUnmeasuredPolicy]

	// Standalone System One evaluation opt-in
	settings.SystemOneEvaluation = project.Annotations[projectSettingSystemOneEvaluation]
	settings.SystemOneEvaluationInstances = systemOneEvaluationInstancesFromAnnotations(project.Annotations)
	settings.SystemOneEvaluationDefaultInstance = project.Annotations[projectSettingSystemOneEvaluationDefaultInstance]

	return settings
}

// projectResourcesFromAnnotations reads the flat resource annotation keys into a ProjectResourceSpec.
// Returns nil if no resource annotations are set.
func projectResourcesFromAnnotations(annotations map[string]string) *hubclient.ProjectResourceSpec {
	cpuReq := annotations[projectSettingDefaultResourcesCPUReq]
	memReq := annotations[projectSettingDefaultResourcesMemReq]
	cpuLim := annotations[projectSettingDefaultResourcesCPULim]
	memLim := annotations[projectSettingDefaultResourcesMemLim]
	disk := annotations[projectSettingDefaultResourcesDisk]

	if cpuReq == "" && memReq == "" && cpuLim == "" && memLim == "" && disk == "" {
		return nil
	}

	res := &hubclient.ProjectResourceSpec{Disk: disk}
	if cpuReq != "" || memReq != "" {
		res.Requests = &hubclient.ProjectResourceList{CPU: cpuReq, Memory: memReq}
	}
	if cpuLim != "" || memLim != "" {
		res.Limits = &hubclient.ProjectResourceList{CPU: cpuLim, Memory: memLim}
	}
	return res
}

// applyProjectSettingsToAnnotations writes project settings into the
// project's annotations map. settings is the complete desired state (the PUT
// handler passes the result of mergeProjectSettingsPut): an empty value
// deletes the annotation. The active profile and the per-profile service
// account map are the exceptions, kept when nil.
func applyProjectSettingsToAnnotations(project *store.Project, settings *hubclient.ProjectSettings) {
	if project.Annotations == nil {
		project.Annotations = make(map[string]string)
	}

	setOrDelete(project.Annotations, projectSettingDefaultTemplate, settings.DefaultTemplate)
	setOrDelete(project.Annotations, projectSettingDefaultHarnessConfig, settings.DefaultHarnessConfig)
	setOrDelete(project.Annotations, projectSettingDefaultHarnessAuth, settings.DefaultHarnessAuth)
	setOrDelete(project.Annotations, projectSettingDefaultModel, settings.DefaultModel)
	if settings.DefaultThinkingLevel != nil {
		project.Annotations[projectSettingDefaultThinkingLevel] = strconv.Itoa(*settings.DefaultThinkingLevel)
	} else {
		delete(project.Annotations, projectSettingDefaultThinkingLevel)
	}
	// The active profile is kept when nil: the web settings page does not
	// send it, and a save there must not wipe it (ptone/scion#3383). An
	// explicit empty string clears it.
	if settings.ActiveProfile != nil {
		setOrDelete(project.Annotations, projectSettingActiveProfile, *settings.ActiveProfile)
	}

	if settings.TelemetryEnabled != nil {
		project.Annotations[projectSettingTelemetryEnabled] = strconv.FormatBool(*settings.TelemetryEnabled)
	} else {
		delete(project.Annotations, projectSettingTelemetryEnabled)
	}

	setOrDelete(project.Annotations, projectSettingTrajectoryCapture, settings.TrajectoryCapture)

	if settings.AutoExposePortsEnabled != nil {
		project.Annotations[projectSettingAutoExposePortsEnabled] = strconv.FormatBool(*settings.AutoExposePortsEnabled)
	} else {
		delete(project.Annotations, projectSettingAutoExposePortsEnabled)
	}

	// Default GCP identity
	setOrDelete(project.Annotations, projectSettingDefaultGCPIdentityMode, settings.DefaultGCPIdentityMode)
	setOrDelete(project.Annotations, projectSettingDefaultGCPIdentitySAID, settings.DefaultGCPIdentityServiceAccountID)
	// The per-profile and per-broker maps are kept when nil: partial PUTs do
	// not send them, and a save there must not wipe them. An empty object
	// clears the corresponding map.
	if settings.DefaultGCPIdentityServiceAccountIDByProfile != nil {
		setProfileDefaultSAIDsAnnotation(project.Annotations, settings.DefaultGCPIdentityServiceAccountIDByProfile)
	}
	if settings.DefaultGCPIdentityServiceAccountIDByBroker != nil {
		setBrokerDefaultSAIDsAnnotation(project.Annotations, settings.DefaultGCPIdentityServiceAccountIDByBroker)
	}

	// Default agent limits
	setOrDeleteCountLimit(project.Annotations, projectSettingDefaultMaxTurns, settings.DefaultMaxTurns)
	setOrDeleteCountLimit(project.Annotations, projectSettingDefaultMaxModelCalls, settings.DefaultMaxModelCalls)
	setOrDelete(project.Annotations, projectSettingDefaultMaxDuration, settings.DefaultMaxDuration)

	// Agent authorization
	setOrDelete(project.Annotations, projectSettingMaxAgentRole, settings.MaxAgentRole)
	setOrDelete(project.Annotations, projectSettingDefaultAgentRole, settings.DefaultAgentRole)
	setOrDelete(project.Annotations, projectSettingDefaultInstallationAgentRole, settings.DefaultInstallationAgentRole)

	// Usage / token budget policy
	setOrDelete(project.Annotations, projectSettingUsageUnmeasuredPolicy, settings.UsageUnmeasuredPolicy)

	// Standalone System One evaluation opt-in
	setOrDelete(project.Annotations, projectSettingSystemOneEvaluation, settings.SystemOneEvaluation)
	setSystemOneEvaluationInstancesAnnotation(project.Annotations, settings.SystemOneEvaluationInstances)
	setOrDelete(project.Annotations, projectSettingSystemOneEvaluationDefaultInstance, settings.SystemOneEvaluationDefaultInstance)

	// Default resources (flat keys)
	if settings.DefaultResources != nil {
		res := settings.DefaultResources
		if res.Requests != nil {
			setOrDelete(project.Annotations, projectSettingDefaultResourcesCPUReq, res.Requests.CPU)
			setOrDelete(project.Annotations, projectSettingDefaultResourcesMemReq, res.Requests.Memory)
		} else {
			delete(project.Annotations, projectSettingDefaultResourcesCPUReq)
			delete(project.Annotations, projectSettingDefaultResourcesMemReq)
		}
		if res.Limits != nil {
			setOrDelete(project.Annotations, projectSettingDefaultResourcesCPULim, res.Limits.CPU)
			setOrDelete(project.Annotations, projectSettingDefaultResourcesMemLim, res.Limits.Memory)
		} else {
			delete(project.Annotations, projectSettingDefaultResourcesCPULim)
			delete(project.Annotations, projectSettingDefaultResourcesMemLim)
		}
		setOrDelete(project.Annotations, projectSettingDefaultResourcesDisk, res.Disk)
	} else {
		delete(project.Annotations, projectSettingDefaultResourcesCPUReq)
		delete(project.Annotations, projectSettingDefaultResourcesMemReq)
		delete(project.Annotations, projectSettingDefaultResourcesCPULim)
		delete(project.Annotations, projectSettingDefaultResourcesMemLim)
		delete(project.Annotations, projectSettingDefaultResourcesDisk)
	}
}

// countLimitAnnotation reads a project count-limit annotation: absent gives
// nil (inherit), "0" gives 0 (Unlimited) and "n" a limit n. A malformed or
// negative value reads as unset, as an absent one does (ptone/scion#3925).
func countLimitAnnotation(m map[string]string, key string) *int {
	val, ok := m[key]
	if !ok {
		return nil
	}
	n, err := strconv.Atoi(val)
	if err != nil || n < 0 {
		return nil
	}
	return &n
}

// setOrDeleteCountLimit stores a project count limit: nil deletes the
// annotation (inherit), and any other value is stored as written, so 0
// (Unlimited) is kept rather than read back as a clear (ptone/scion#3925).
func setOrDeleteCountLimit(m map[string]string, key string, n *int) {
	if n == nil {
		delete(m, key)
		return
	}
	m[key] = strconv.Itoa(*n)
}

// setOrDelete sets an annotation key to value, or deletes it if value is empty.
func setOrDelete(m map[string]string, key, value string) {
	if value == "" {
		delete(m, key)
	} else {
		m[key] = value
	}
}

// applyProjectDefaults applies project-level defaults from annotations to the agent's
// AppliedConfig and InlineConfig. Only fills in values that are not already set
// (0 or empty), so explicit agent/template-level values are preserved.
func applyProjectDefaults(ac *store.AgentAppliedConfig, project *store.Project) {
	if ac == nil || project == nil || project.Annotations == nil {
		return
	}

	settings := projectSettingsFromAnnotations(project)

	// Apply default harness config (only if not already set, and only a
	// harness-config name: deriveAgentConfig drops any other value with a
	// warning before this runs, and this fill must not put it back).
	if ac.HarnessConfig == "" && settings.DefaultHarnessConfig != "" && harnessConfigNameAllowed(settings.DefaultHarnessConfig) {
		ac.HarnessConfig = settings.DefaultHarnessConfig
	}

	// Apply default harness auth (only if not already set)
	if ac.HarnessAuth == "" && settings.DefaultHarnessAuth != "" {
		ac.HarnessAuth = settings.DefaultHarnessAuth
	}

	// Apply default model (only if not already set by agent/template/CLI)
	if ac.Model == "" && settings.DefaultModel != "" {
		ac.Model = settings.DefaultModel
	}

	// Apply default thinking level (only if not already set)
	if ac.ThinkingLevel == nil && settings.DefaultThinkingLevel != nil {
		ac.ThinkingLevel = settings.DefaultThinkingLevel
	}

	// Apply the project's active profile (only if not already set by
	// agent/CLI). The guard is load-bearing: the request tier already works —
	// handlers_agent_create_helpers.go stamps AppliedConfig.Profile from
	// req.Profile — so an unconditional write here would clobber an explicit
	// user choice. Only the project tier was missing: scion.io/active-profile
	// was parsed and persisted but never applied to any agent.
	//
	// Second precedence edge, less obvious than request-over-project: this also
	// places the project above the broker's own active profile. The broker fell
	// back to its local settings.ActiveProfile when the hub sent nothing — in
	// extractRequiredEnvKeys, and again inside ResolveRuntime, which treats an
	// empty profile as "use vs.ActiveProfile". A project value now pre-empts
	// both, so this affects harness-config resolution and env/secret extraction
	// as well as runtime selection. Intended — hub configuration should outrank
	// broker-local defaults for a hub-created agent. A stale annotation is
	// handled per broker: on a co-located broker the hub's stored profiles
	// are authoritative, so a profile they lack is refused at dispatch with
	// a clear, retryable runtime_unavailable error naming the available
	// profiles; a standalone broker still falls back to its default runtime.
	if ac.Profile == "" && settings.ActiveProfile != nil && *settings.ActiveProfile != "" {
		ac.Profile = *settings.ActiveProfile
	}

	// Check if there are any project limit/resource defaults to apply
	hasLimits := settings.DefaultMaxTurns != nil || settings.DefaultMaxModelCalls != nil || settings.DefaultMaxDuration != ""
	hasResources := settings.DefaultResources != nil
	if !hasLimits && !hasResources {
		return
	}

	// Ensure InlineConfig exists
	if ac.InlineConfig == nil {
		ac.InlineConfig = &api.ScionConfig{}
	}

	// Apply limit defaults (only if not already set). A count limit is
	// unset only when nil: an explicit 0 ("no limit", ptone/scion#5605) is
	// the request's own value and is kept. A project 0 (Unlimited,
	// ptone/scion#3925) is stamped as an inline 0, with the same precedence
	// as a project limit.
	if ac.InlineConfig.MaxTurns == nil && settings.DefaultMaxTurns != nil {
		ac.InlineConfig.MaxTurns = api.CloneIntPtr(settings.DefaultMaxTurns)
	}
	if ac.InlineConfig.MaxModelCalls == nil && settings.DefaultMaxModelCalls != nil {
		ac.InlineConfig.MaxModelCalls = api.CloneIntPtr(settings.DefaultMaxModelCalls)
	}
	if ac.InlineConfig.MaxDuration == "" && settings.DefaultMaxDuration != "" {
		ac.InlineConfig.MaxDuration = settings.DefaultMaxDuration
	}

	// Apply resource defaults, field by field.
	//
	// This used to be all-or-nothing: the project's whole ResourceSpec was
	// installed if InlineConfig.Resources was nil and discarded entirely
	// otherwise. That made a template setting a single field — say a memory
	// limit — silently drop every unrelated project default, including the
	// disk size and both CPU values. It was also inconsistent with the three
	// limits stamped immediately above (MaxTurns, MaxModelCalls, MaxDuration),
	// which have always merged per field.
	//
	// MergeResourceSpec(base, override) is the canonical per-field merge and is
	// what the neighbouring template path already uses
	// (pkg/config/settings.go:234, called from pkg/config/templates.go:744).
	// The project is the base and the existing agent/template value is the
	// override, so a field set at agent/template level still wins and only
	// unset fields fall through to the project — the same precedence as
	// before, applied at field granularity instead of struct granularity.
	//
	// That equivalence holds *within this function*. Downstream it does shift
	// something: what changes is the set of fields left empty for lower tiers
	// to fill. A project cpu-limit that used to be discarded here arrived at
	// the broker empty and was supplied by the profile tier, the broker's local
	// settings.DefaultResources, or finally BuiltinDefaultResources
	// (pkg/agent/provision.go). It now arrives populated, so those tiers no
	// longer fire for that field. That is the intended direction — an explicit
	// project setting should outrank a broker built-in — but it means the
	// effective value can change for a deployment that was relying on a broker
	// default to fill a gap this function was creating.
	if hasResources {
		if projectRes := projectResourceSpecToAPI(settings.DefaultResources); projectRes != nil {
			ac.InlineConfig.Resources = config.MergeResourceSpec(projectRes, ac.InlineConfig.Resources)
		}
	}
}

// projectResourceSpecToAPI converts a ProjectResourceSpec to an api.ResourceSpec.
func projectResourceSpecToAPI(grs *hubclient.ProjectResourceSpec) *api.ResourceSpec {
	if grs == nil {
		return nil
	}
	res := &api.ResourceSpec{Disk: grs.Disk}
	if grs.Requests != nil {
		res.Requests = api.ResourceList{CPU: grs.Requests.CPU, Memory: grs.Requests.Memory}
	}
	if grs.Limits != nil {
		res.Limits = api.ResourceList{CPU: grs.Limits.CPU, Memory: grs.Limits.Memory}
	}
	return res
}
