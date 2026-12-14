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
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	triggithub "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/github"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

func init() {
	registerGitHubTriggerSource()
}

// registerGitHubTriggerSource registers GitHub's SourceKindPolicy and
// hub-layer sibling hooks. Called once from init() so both production startup
// and unit tests that exercise trigger helpers without constructing a full
// Server observe the sole GitHub registration.
func registerGitHubTriggerSource() {
	trigger.RegisterSourceKind(store.TriggerSourceKindGitHub, trigger.SourceKindPolicy{
		ExperimentName:            experiments.GitHubTriggers,
		RequiredExperiments:       []string{experiments.Triggers, experiments.GitHubTriggers},
		RequiresAssociationAuth:   true,
		MatchesAnySourceID:        true,
		ReplayProtected:           true,
		VerifiedLabel:             githubVerifiedLabel,
		MetricsLabel:              store.TriggerSourceKindGitHub,
		AuthoringSupported:        true,
		DisplayName:               "GitHub",
		FrameSourceLabel:          "GitHub App",
		AgentCallerSelfTargetOnly: true,
	})

	RegisterTriggerSourceHub(store.TriggerSourceKindGitHub, TriggerSourceHubRegistration{
		Authorizer:      authorizeGitHubEventSource,
		PostEvalHook:    handleGitHubPostEvalUnmatched,
		PostEnqueueHook: handleGitHubPostEnqueue,
		Authoring: &TriggerSourceAuthoringHooks{
			ValidateCreate:                     validateGitHubTriggerCreate,
			AuthorizeCreate:                    authorizeGitHubTriggerCreate,
			ValidateAndAuthorizeUpdate:         validateAndAuthorizeGitHubTriggerUpdate,
			ReauthorizeStored:                  reauthorizeGitHubTriggerStored,
			ValidateSourceChangeWithoutActions: validateGitHubTriggerSourceChangeWithoutActions,
			AuthorizeResume:                    authorizeGitHubTriggerResume,
			SourceLimitMessage:                 githubTriggerSourceLimitMessage,
			AuthoringWarnings:                  githubTriggerAuthoringWarnings,
		},
		AckComment: &TriggerSourceAckCommentHook{
			ParsePayload:       parseGitHubAckCommentPayload,
			AuthorizeAuthoring: authorizeGitHubAckCommentAuthoring,
			AfterRecord:        githubDispatchAgentAckAfterRecord,
		},
		Dispatch: &TriggerSourceDispatchHooks{
			DefaultCredentialModeOnAuthoring: DispatchAgentGitHubTokenInstallation,
			DefaultCredentialModeAtRuntime:   DispatchAgentGitHubTokenInstallation,
		},
		Presets: &TriggerSourcePresetProvider{
			Catalog: &triggithub.PresetCatalog{},
			Compile: compileGitHubTriggerPreset,
		},
		SettingsHandler: handleGitHubTriggerSourceSettings,
	})
}

func githubVerifiedLabel(_ *hubfire.FireEvent) string {
	return messaging.ExternalVerifiedGitHubHMACSHA256Projected
}

func handleGitHubPostEvalUnmatched(ctx context.Context, srv *Server, ev *store.TriggerEvent, attempts int) {
	if srv == nil {
		return
	}
	srv.handleUnmatchedGitHubCommand(ctx, ev, attempts)
}

// handleGitHubPostEnqueue runs post-commit side effects for freshly queued
// GitHub trigger events (outside the enqueue transaction). On pull_request
// closed, it pauses per-PR github.ci_completed preset triggers in the target
// project with status reason pr_closed. On pull_request reopened, it resumes
// only triggers paused with status reason pr_closed.
func handleGitHubPostEnqueue(ctx context.Context, srv *Server, ev *store.TriggerEvent) {
	if srv == nil || ev == nil || ev.ProjectID == "" {
		return
	}
	const (
		prClosedType   = store.TriggerSourceKindGitHub + "." + triggithub.EventPullRequest + ".closed"
		prReopenedType = store.TriggerSourceKindGitHub + "." + triggithub.EventPullRequest + ".reopened"
	)
	var isReopen bool
	switch {
	case ev.Type == prClosedType && ev.Attributes["action"] == "closed":
		isReopen = false
	case ev.Type == prReopenedType && ev.Attributes["action"] == "reopened":
		isReopen = true
	default:
		return
	}
	prRef, ok := deriveGitHubPRRefFromAttributes(ev.Attributes)
	if !ok {
		slog.Debug("Skipping PR lifecycle trigger status update: invalid normalised PR attributes",
			"project_id", ev.ProjectID,
			"source_id", ev.SourceID,
			"action", ev.Attributes["action"],
		)
		return
	}
	if isReopen {
		srv.triggerSvc().ResumeCIPresetTriggersForReopenedPR(
			ctx,
			ev.ProjectID,
			ev.SourceKind,
			ev.SourceID,
			triggithub.PresetCICompleted,
			prRef,
		)
		return
	}
	srv.triggerSvc().PauseCIPresetTriggersForClosedPR(
		ctx,
		ev.ProjectID,
		ev.SourceKind,
		ev.SourceID,
		triggithub.PresetCICompleted,
		prRef,
	)
}

// deriveGitHubPRRefFromAttributes builds "<owner>/<repo>#<number>" strictly
// from the normalised repo and number attributes (never from Subject or raw
// payload). Any missing or malformed value returns ("", false).
func deriveGitHubPRRefFromAttributes(attrs map[string]string) (string, bool) {
	if len(attrs) == 0 {
		return "", false
	}
	repo := attrs["repo"]
	numStr := attrs["number"]
	if repo == "" || numStr == "" || strings.TrimSpace(repo) != repo || strings.TrimSpace(numStr) != numStr {
		return "", false
	}
	if strings.ContainsAny(repo, " \t\r\n#") || strings.ContainsAny(numStr, " \t\r\n#") {
		return "", false
	}
	slashIdx := strings.IndexByte(repo, '/')
	if slashIdx <= 0 || slashIdx == len(repo)-1 || strings.IndexByte(repo[slashIdx+1:], '/') >= 0 {
		return "", false
	}
	n, err := strconv.ParseInt(numStr, 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != numStr {
		return "", false
	}
	return repo + "#" + numStr, true
}

func authorizeGitHubEventSource(ctx context.Context, srv *Server, ev *store.TriggerEvent) (bool, error) {
	if srv == nil {
		return false, nil
	}
	return srv.authorizeGitHubEventSource(ctx, ev, !isDryRunPreview(ctx))
}

// authorizeGitHubEventSource checks whether a github event's installation
// association is authorized on its project. The registry hook derives
// persistStatus from !isDryRunPreview(ctx): when true (live dispatch),
// definitive/inconclusive failures update project.GitHubAppStatus and successes
// clear prior error status; when false (dry-run simulate), the check is
// strictly read-only.
func (s *Server) authorizeGitHubEventSource(ctx context.Context, ev *store.TriggerEvent, persistStatus bool) (bool, error) {
	if ev == nil || ev.SourceKind != store.TriggerSourceKindGitHub {
		return true, nil
	}
	if s == nil || s.store == nil {
		return false, nil
	}
	instID, err := strconv.ParseInt(strings.TrimSpace(ev.SourceID), 10, 64)
	if err != nil || instID <= 0 {
		return false, nil
	}
	project, err := s.store.GetProject(ctx, ev.ProjectID)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			return false, nil
		}
		return false, err
	}
	if project == nil || project.GitHubInstallationID == nil || *project.GitHubInstallationID != instID {
		return false, nil
	}
	if _, authzErr := s.authorizeGitHubAppAssociation(ctx, project, instID); authzErr != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if persistStatus {
			errCode := githubAssociationErrorCode(authzErr)
			s.updateProjectGitHubAppStatus(ctx, project, store.GitHubAppStateError,
				errCode, githubAppStatusMessage(errCode))
		}
		if errors.Is(authzErr, errGitHubAssociationCheckFailed) {
			if persistStatus {
				slog.WarnContext(ctx, "GitHub trigger fire deferred: installation association check inconclusive; will retry",
					"project_id", project.ID, "installation_id", instID, "event_id", ev.ID, "error", authzErr)
			}
			return false, authzErr
		}
		if persistStatus {
			slog.WarnContext(ctx, "GitHub trigger fire refused: installation association not authorized",
				"project_id", project.ID, "installation_id", instID, "event_id", ev.ID, "error", authzErr)
		}
		return false, nil
	}
	if persistStatus {
		s.clearProjectGitHubAssociationErrorStatus(ctx, project)
	}
	return true, nil
}

func validateGitHubTriggerCreate(w http.ResponseWriter, _ *http.Request, _ *Server, reqSourceID string) bool {
	if reqSourceID != "" {
		ValidationError(w, "source.id must be empty for github triggers", nil)
		return false
	}
	return true
}

func authorizeGitHubTriggerCreate(w http.ResponseWriter, r *http.Request, srv *Server, project *store.Project, reqSourceID string) (string, bool) {
	if !srv.authorizeGitHubTriggerSource(w, r, project, reqSourceID) {
		return "", false
	}
	return "", true
}

func validateAndAuthorizeGitHubTriggerUpdate(
	w http.ResponseWriter,
	r *http.Request,
	srv *Server,
	projectID, oldSourceKind, reqSourceID string,
	matchTypesProvided bool,
) (string, bool) {
	if reqSourceID != "" {
		ValidationError(w, "source.id must be empty for github triggers", nil)
		return "", false
	}
	if oldSourceKind != store.TriggerSourceKindGitHub && !matchTypesProvided {
		ValidationError(w, "match.types is required when changing source.kind to github", nil)
		return "", false
	}
	project, pErr := srv.store.GetProject(r.Context(), projectID)
	if pErr != nil {
		if errors.Is(pErr, store.ErrNotFound) || errors.Is(pErr, store.ErrInvalidInput) {
			NotFound(w, "Project")
			return "", false
		}
		writeErrorFromErr(w, pErr, "")
		return "", false
	}
	if !srv.authorizeGitHubTriggerSource(w, r, project, reqSourceID) {
		return "", false
	}
	return "", true
}

func reauthorizeGitHubTriggerStored(w http.ResponseWriter, r *http.Request, srv *Server, projectID string, tr *store.Trigger) bool {
	project, pErr := srv.store.GetProject(r.Context(), projectID)
	if pErr != nil {
		if errors.Is(pErr, store.ErrNotFound) || errors.Is(pErr, store.ErrInvalidInput) {
			NotFound(w, "Project")
			return false
		}
		writeErrorFromErr(w, pErr, "")
		return false
	}
	return srv.authorizeGitHubTriggerSource(w, r, project, tr.SourceID)
}

func validateGitHubTriggerSourceChangeWithoutActions(
	w http.ResponseWriter,
	_ *http.Request,
	oldSourceKind string,
	tr *store.Trigger,
	oldActions []store.TriggerAction,
) bool {
	if oldSourceKind != store.TriggerSourceKindGitHub &&
		tr.SourceKind == store.TriggerSourceKindGitHub &&
		trigger.ActionsHaveDispatchClass(oldActions) {
		writeError(w, http.StatusBadRequest, "github_token_required",
			"set action.githubToken explicitly to installation or user_preferred when changing a dispatch_agent trigger source to github without an action payload",
			map[string]any{"field": "action.githubToken"})
		return false
	}
	return true
}

func authorizeGitHubTriggerResume(w http.ResponseWriter, r *http.Request, srv *Server, projectID string, tr *store.Trigger) bool {
	project, pErr := srv.store.GetProject(r.Context(), projectID)
	if pErr != nil {
		if errors.Is(pErr, store.ErrNotFound) || errors.Is(pErr, store.ErrInvalidInput) {
			NotFound(w, "Project")
			return false
		}
		writeErrorFromErr(w, pErr, "")
		return false
	}
	if !srv.authorizeGitHubTriggerSource(w, r, project, tr.SourceID) {
		return false
	}
	if tr.StatusReason == store.TriggerStatusReasonSourceDeleted && !srv.requireGitHubInstallationHasRepo(w, r, project) {
		return false
	}
	return true
}

func githubTriggerSourceLimitMessage() string {
	return fmt.Sprintf("GitHub trigger source has reached the maximum of %d active triggers", store.MaxActiveTriggersPerSource)
}

// matchTypesTargetGitHubFamily reports whether any pattern in matchTypes can
// match events belonging to the given GitHub webhook event family (for example
// "push" or "check_suite"), using triggerrule.MatchTypes for both exact/prefix
// patterns (e.g. "github.push", "github.*") and sub-action patterns (e.g.
// "github.push.*", "github.check_suite.completed").
func matchTypesTargetGitHubFamily(matchTypes []string, family string) bool {
	eventType := store.TriggerSourceKindGitHub + "." + family
	if triggerrule.MatchTypes(matchTypes, eventType) {
		return true
	}
	familyWildcard := []string{eventType + ".*"}
	for _, p := range matchTypes {
		if triggerrule.MatchTypes(familyWildcard, p) {
			return true
		}
	}
	return false
}

// githubTriggerAuthoringWarnings emits non-blocking advisory warnings when a
// GitHub trigger's match.types target an optional webhook event family (push or
// check_suite) whose event subscription or paired permission (checks:read) is
// absent from the Hub's cached GitHub App identity. It reads ONLY the in-memory
// identity snapshot and never triggers a synchronous GET /app; when the cache
// is empty or errored, no warning is emitted.
func githubTriggerAuthoringWarnings(srv *Server, matchTypes []string) []TriggerLintWarning {
	if srv == nil || len(matchTypes) == 0 {
		return nil
	}
	srv.mu.RLock()
	appID := srv.config.GitHubAppConfig.AppID
	srv.mu.RUnlock()
	if appID == 0 {
		return nil
	}
	id, _, lastErr := srv.githubAppIdentity.snapshot(appID)
	if id == nil || lastErr != "" {
		return nil
	}

	optMissingEvents, optMissingPerms := computeGitHubOptionalMissing(id)
	if len(optMissingEvents) == 0 && len(optMissingPerms) == 0 {
		return nil
	}

	var warnings []TriggerLintWarning
	if matchTypesTargetGitHubFamily(matchTypes, triggithub.EventPush) && slices.Contains(optMissingEvents, triggithub.EventPush) {
		warnings = append(warnings, TriggerLintWarning{
			Slot:    "match",
			Code:    "optional_event_unsubscribed",
			Message: `GitHub App is not subscribed to optional webhook event "push"; triggers matching github.push* will not receive deliveries until Push events are subscribed on the App.`,
		})
	}
	if matchTypesTargetGitHubFamily(matchTypes, triggithub.EventCheckSuite) {
		if slices.Contains(optMissingEvents, triggithub.EventCheckSuite) {
			warnings = append(warnings, TriggerLintWarning{
				Slot:    "match",
				Code:    "optional_event_unsubscribed",
				Message: `GitHub App is not subscribed to optional webhook event "check_suite"; triggers matching github.check_suite* (including ci_completed) will not receive deliveries until Check suites events are subscribed on the App.`,
			})
		}
		if slices.Contains(optMissingPerms, "checks:read") {
			warnings = append(warnings, TriggerLintWarning{
				Slot:    "match",
				Code:    "optional_permission_missing",
				Message: `GitHub App is missing optional permission "checks:read"; triggers matching github.check_suite* (including ci_completed) will not receive deliveries until Checks: read permission is granted on the App.`,
			})
		}
	}
	return warnings
}

func authorizeGitHubAckCommentAuthoring(w http.ResponseWriter, r *http.Request, srv *Server, projectID string) bool {
	return srv.authorizeGitHubCommentAuthoringPermission(w, r, projectID)
}

func githubDispatchAgentAckAfterRecord(srv *Server, req hubfire.FireRequest, da *dispatchAgentAuthorized, createdAgent *store.Agent) func(context.Context) {
	if srv == nil || da == nil || da.payload.AckComment == nil || !srv.githubTriggersEnabled() {
		return nil
	}
	return func(postCtx context.Context) {
		ackCtx, cancel := context.WithTimeout(postCtx, srv.ackCommentTimeout())
		defer cancel()
		srv.postDispatchAgentAckComment(ackCtx, req, da, createdAgent)
	}
}

func compileGitHubTriggerPreset(presetID string, fields map[string]any) (any, *TriggerPresetCompileError) {
	compiled, err := triggithub.CompilePreset(triggithub.CompilePresetRequest{
		Preset: presetID,
		Fields: fields,
	})
	if err != nil {
		var cErr *triggithub.PresetCompileError
		if errors.As(err, &cErr) {
			fieldErrs := make([]TriggerPresetFieldError, len(cErr.Fields))
			for i, f := range cErr.Fields {
				fieldErrs[i] = TriggerPresetFieldError{
					Field:   f.Field,
					Code:    f.Code,
					Message: f.Message,
				}
			}
			return nil, &TriggerPresetCompileError{
				Message: cErr.Message,
				Fields:  fieldErrs,
			}
		}
		return nil, &TriggerPresetCompileError{
			Message: "preset compilation failed",
		}
	}
	return compiled, nil
}

func handleGitHubTriggerSourceSettings(srv *Server, w http.ResponseWriter, r *http.Request, projectID string) {
	srv.handleProjectGitHubTriggerSettings(w, r, projectID)
}

// authorizeGitHubTriggerSource validates Stage 3 §4.2 / §8.2 GitHub trigger
// authoring requirements without making any outbound GitHub HTTP call:
// hub.github_triggers must be enabled (400 experiment_disabled), source.id must
// be "" (400), and the project must have an authorized GitHub App association
// (409 github_not_associated).
func (s *Server) authorizeGitHubTriggerSource(w http.ResponseWriter, r *http.Request, project *store.Project, rawSourceID string) bool {
	if !s.githubTriggersEnabled() {
		writeError(w, http.StatusBadRequest, ErrCodeExperimentDisabled,
			"GitHub triggers require the hub.github_triggers experiment to be enabled", nil)
		return false
	}
	if rawSourceID != "" {
		ValidationError(w, "source.id must be empty for github triggers", nil)
		return false
	}
	authorized, err := s.hasAuthorizedGitHubAssociationCached(r.Context(), project)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			writeErrorFromErr(w, err, "")
			return false
		}
		slog.ErrorContext(r.Context(), "Failed to check GitHub App association for trigger authoring",
			"project_id", project.ID, "error", err)
		InternalError(w)
		return false
	}
	if !authorized {
		writeError(w, http.StatusConflict, ErrCodeGitHubNotAssociated,
			"project does not have an authorized GitHub App association", nil)
		return false
	}
	return true
}
