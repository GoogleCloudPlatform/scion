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
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/jiraapp"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// ErrCodeJiraNotLinked is returned (HTTP 409) when authoring a Jira trigger
	// or updating Jira trigger settings on a project without a ready Jira link.
	ErrCodeJiraNotLinked = "jira_not_linked"

	jiraTriggerSettingsAuditMutation = "project.jira_trigger_settings.update"
	jiraTriggerSettingsAuditTarget   = "project"
)

// ProjectJiraTriggerSettingsResponse is the response payload for
// GET/PUT /api/v1/projects/{id}/trigger-sources/jira.
type ProjectJiraTriggerSettingsResponse struct {
	TriggersEnabled bool     `json:"triggers_enabled"`
	Linked          bool     `json:"linked"`
	Warnings        []string `json:"warnings,omitempty"`
}

// ProjectJiraTriggerSettingsUpdateRequest is the request body for
// PUT /api/v1/projects/{id}/trigger-sources/jira.
type ProjectJiraTriggerSettingsUpdateRequest struct {
	TriggersEnabled *bool `json:"triggers_enabled"`
}

func init() {
	registerJiraTriggerSource()
}

// registerJiraTriggerSource registers Jira's SourceKindPolicy and hub-layer
// sibling hooks. Called once from init() so both production startup and unit
// tests observe the sole Jira registration. Every hook is a top-level package
// function so idempotent re-registration compares equal by code pointer.
func registerJiraTriggerSource() {
	trigger.RegisterSourceKind(store.TriggerSourceKindJira, trigger.SourceKindPolicy{
		ExperimentName:            experiments.JiraTriggers,
		RequiredExperiments:       []string{experiments.Triggers, experiments.JiraIntegration, experiments.JiraTriggers},
		RequiresAssociationAuth:   true,
		MatchesAnySourceID:        true,
		ReplayProtected:           true,
		VerifiedLabel:             jiraVerifiedLabel,
		MetricsLabel:              store.TriggerSourceKindJira,
		AuthoringSupported:        true,
		DisplayName:               "Jira",
		FrameSourceLabel:          "Jira Cloud",
		AgentCallerSelfTargetOnly: true,
	})

	RegisterTriggerSourceHub(store.TriggerSourceKindJira, TriggerSourceHubRegistration{
		Authorizer: authorizeJiraEventSource,
		Authoring: &TriggerSourceAuthoringHooks{
			ValidateCreate:             validateJiraTriggerCreate,
			AuthorizeCreate:            authorizeJiraTriggerCreate,
			ValidateAndAuthorizeUpdate: validateAndAuthorizeJiraTriggerUpdate,
			ReauthorizeStored:          reauthorizeJiraTriggerStored,
			AuthorizeResume:            authorizeJiraTriggerResume,
			SourceLimitMessage:         jiraTriggerSourceLimitMessage,
		},
		Presets:         newJiraPresetProvider(),
		Tester:          newJiraTesterProvider(),
		SettingsHandler: handleJiraTriggerSourceSettings,
	})
}

func jiraVerifiedLabel(_ *hubfire.FireEvent) string {
	return messaging.ExternalVerifiedJiraHMACSHA256
}

func (s *Server) jiraTriggersEnabled() bool {
	return s != nil &&
		s.experimentEnabled(experiments.Triggers) &&
		s.experimentEnabled(experiments.JiraIntegration) &&
		s.experimentEnabled(experiments.JiraTriggers)
}

// isJiraBindingEligibleForTriggers is the single shared predicate used by both
// webhook ingress fan-out (jiraInstallationResolver.Targets, indexed and
// key-fallback paths) and fire-time authorization (authorizeJiraEventSource).
//
// Eligibility requires:
//  1. currentCloudID is non-empty.
//  2. link is non-nil and has TriggersEnabled == true.
//  3. asa is non-nil and has Status.State == "ok".
//  4. jiraapp.DeriveBindingState(binding, link.ServiceAccountID, currentCloudID) == "ok"
//     (matching current cloud_id, verified with link's current ASA, and no recorded error).
func isJiraBindingEligibleForTriggers(
	binding store.JiraProjectBinding,
	link *store.JiraProjectLink,
	asa *store.JiraServiceAccount,
	currentCloudID string,
) bool {
	currentCloudID = strings.TrimSpace(currentCloudID)
	if currentCloudID == "" || link == nil || !link.TriggersEnabled || asa == nil {
		return false
	}
	if asa.Status.State != store.JiraASAStateOK {
		return false
	}
	return jiraapp.DeriveBindingState(binding, link.ServiceAccountID, currentCloudID) == jiraapp.DerivedBindingStateOK
}

// authorizeJiraEventSource performs fire-time association authorization for a
// Jira trigger event. Strictly read-only (no DB writes, no network calls;
// identical in live dispatch and dry-run simulate).
func authorizeJiraEventSource(ctx context.Context, srv *Server, ev *store.TriggerEvent) (bool, error) {
	if ev == nil || ev.SourceKind != store.TriggerSourceKindJira {
		return true, nil
	}
	if srv == nil || srv.store == nil {
		return false, nil
	}
	cfg, _, err := srv.authoritativeJiraConfigWithRevision(ctx)
	if err != nil {
		return false, err
	}
	currentCloudID := strings.TrimSpace(cfg.CloudID)
	if currentCloudID == "" || strings.TrimSpace(ev.SourceID) != currentCloudID {
		return false, nil
	}

	link, err := srv.store.GetJiraProjectLink(ctx, ev.ProjectID)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			return false, nil
		}
		return false, err
	}
	if link == nil {
		return false, nil
	}

	asa, err := srv.store.GetJiraServiceAccount(ctx, link.ServiceAccountID)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			return false, nil
		}
		return false, err
	}

	jiraProjectID := strings.TrimSpace(ev.Attributes["project_id"])
	if jiraProjectID == "" {
		return false, nil
	}
	binding, err := srv.store.GetJiraProjectBinding(ctx, ev.ProjectID, jiraProjectID)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			return false, nil
		}
		return false, err
	}
	if binding == nil {
		return false, nil
	}
	return isJiraBindingEligibleForTriggers(*binding, link, asa, currentCloudID), nil
}

func validateJiraTriggerCreate(w http.ResponseWriter, _ *http.Request, _ *Server, reqSourceID string) bool {
	if reqSourceID != "" {
		ValidationError(w, "source.id must be empty for jira triggers", nil)
		return false
	}
	return true
}

func authorizeJiraTriggerCreate(w http.ResponseWriter, r *http.Request, srv *Server, project *store.Project, reqSourceID string) (string, bool) {
	if !srv.authorizeJiraTriggerSource(w, r, project, reqSourceID) {
		return "", false
	}
	return "", true
}

func validateAndAuthorizeJiraTriggerUpdate(
	w http.ResponseWriter,
	r *http.Request,
	srv *Server,
	projectID, oldSourceKind, reqSourceID string,
	matchTypesProvided bool,
) (string, bool) {
	if reqSourceID != "" {
		ValidationError(w, "source.id must be empty for jira triggers", nil)
		return "", false
	}
	if oldSourceKind != store.TriggerSourceKindJira && !matchTypesProvided {
		ValidationError(w, "match.types is required when changing source.kind to jira", nil)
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
	if !srv.authorizeJiraTriggerSource(w, r, project, reqSourceID) {
		return "", false
	}
	return "", true
}

func reauthorizeJiraTriggerStored(w http.ResponseWriter, r *http.Request, srv *Server, projectID string, tr *store.Trigger) bool {
	project, pErr := srv.store.GetProject(r.Context(), projectID)
	if pErr != nil {
		if errors.Is(pErr, store.ErrNotFound) || errors.Is(pErr, store.ErrInvalidInput) {
			NotFound(w, "Project")
			return false
		}
		writeErrorFromErr(w, pErr, "")
		return false
	}
	return srv.authorizeJiraTriggerSource(w, r, project, tr.SourceID)
}

func authorizeJiraTriggerResume(w http.ResponseWriter, r *http.Request, srv *Server, projectID string, tr *store.Trigger) bool {
	project, pErr := srv.store.GetProject(r.Context(), projectID)
	if pErr != nil {
		if errors.Is(pErr, store.ErrNotFound) || errors.Is(pErr, store.ErrInvalidInput) {
			NotFound(w, "Project")
			return false
		}
		writeErrorFromErr(w, pErr, "")
		return false
	}
	return srv.authorizeJiraTriggerSource(w, r, project, tr.SourceID)
}

func jiraTriggerSourceLimitMessage() string {
	return fmt.Sprintf("Jira trigger source has reached the maximum of %d active triggers", store.MaxActiveTriggersPerSource)
}

// authorizeJiraTriggerSource validates Jira trigger authoring requirements
// without making any outbound network call: hub.jira_triggers (plus hub.triggers
// and hub.jira_integration) must be enabled (400 experiment_disabled),
// source.id must be "" (400), and the project must have a Jira project link
// whose assigned Atlassian service account is ok and has at least one derived-ok
// binding on the current site (409 jira_not_linked).
func (s *Server) authorizeJiraTriggerSource(w http.ResponseWriter, r *http.Request, project *store.Project, rawSourceID string) bool {
	if !s.jiraTriggersEnabled() {
		writeError(w, http.StatusBadRequest, ErrCodeExperimentDisabled,
			"Jira triggers require the hub.jira_triggers experiment to be enabled", nil)
		return false
	}
	if rawSourceID != "" {
		ValidationError(w, "source.id must be empty for jira triggers", nil)
		return false
	}
	if project == nil || s.store == nil {
		writeError(w, http.StatusConflict, ErrCodeJiraNotLinked,
			"project does not have an active Jira project link", nil)
		return false
	}

	ctx := r.Context()
	cfg, _, err := s.authoritativeJiraConfigWithRevision(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			writeErrorFromErr(w, err, "")
			return false
		}
		slog.ErrorContext(ctx, "Failed to read Jira site configuration for trigger authoring",
			"project_id", project.ID, "error", err)
		InternalError(w)
		return false
	}
	currentCloudID := strings.TrimSpace(cfg.CloudID)
	if currentCloudID == "" {
		writeError(w, http.StatusConflict, ErrCodeJiraNotLinked,
			"Jira Cloud site is not configured", nil)
		return false
	}

	link, err := s.store.GetJiraProjectLink(ctx, project.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			writeError(w, http.StatusConflict, ErrCodeJiraNotLinked,
				"project does not have an active Jira project link", nil)
			return false
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			writeErrorFromErr(w, err, "")
			return false
		}
		slog.ErrorContext(ctx, "Failed to check Jira project link for trigger authoring",
			"project_id", project.ID, "error", err)
		InternalError(w)
		return false
	}

	asa, err := s.store.GetJiraServiceAccount(ctx, link.ServiceAccountID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			writeError(w, http.StatusConflict, ErrCodeJiraNotLinked,
				"project's assigned Atlassian service account is not available", nil)
			return false
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			writeErrorFromErr(w, err, "")
			return false
		}
		slog.ErrorContext(ctx, "Failed to check Atlassian service account for trigger authoring",
			"project_id", project.ID, "error", err)
		InternalError(w)
		return false
	}
	if asa == nil || asa.Status.State != store.JiraASAStateOK {
		writeError(w, http.StatusConflict, ErrCodeJiraNotLinked,
			"project's assigned Atlassian service account is not in ok state", nil)
		return false
	}

	bindings, err := s.store.ListJiraProjectBindings(ctx, project.ID)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			writeErrorFromErr(w, err, "")
			return false
		}
		slog.ErrorContext(ctx, "Failed to list Jira project bindings for trigger authoring",
			"project_id", project.ID, "error", err)
		InternalError(w)
		return false
	}
	hasOKBinding := false
	for _, b := range bindings {
		if jiraapp.DeriveBindingState(b, link.ServiceAccountID, currentCloudID) == jiraapp.DerivedBindingStateOK {
			hasOKBinding = true
			break
		}
	}
	if !hasOKBinding {
		writeError(w, http.StatusConflict, ErrCodeJiraNotLinked,
			"project has no verified Jira project binding for the current site", nil)
		return false
	}
	return true
}

func handleJiraTriggerSourceSettings(srv *Server, w http.ResponseWriter, r *http.Request, projectID string) {
	srv.handleProjectJiraTriggerSettings(w, r, projectID)
}

// handleProjectJiraTriggerSettings handles GET and PUT
// /api/v1/projects/{id}/trigger-sources/jira.
func (s *Server) handleProjectJiraTriggerSettings(w http.ResponseWriter, r *http.Request, projectID string) {
	switch r.Method {
	case http.MethodGet, http.MethodPut:
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPut)
		return
	}

	ctx := r.Context()
	if GetAgentIdentityFromContext(ctx) != nil {
		Forbidden(w)
		return
	}
	if isVisitorIdentity(GetIdentityFromContext(ctx)) {
		writeVisitorRefusal(w)
		return
	}

	if s.store == nil {
		InternalError(w)
		return
	}

	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Project")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	switch r.Method {
	case http.MethodGet:
		s.handleGetProjectJiraTriggerSettings(w, r, project)
	case http.MethodPut:
		s.handlePutProjectJiraTriggerSettings(w, r, project)
	}
}

func (s *Server) handleGetProjectJiraTriggerSettings(w http.ResponseWriter, r *http.Request, project *store.Project) {
	if !s.authorize(w, r, projectResource(project), ActionRead) {
		return
	}
	ctx := r.Context()
	link, err := s.store.GetJiraProjectLink(ctx, project.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusOK, ProjectJiraTriggerSettingsResponse{
				TriggersEnabled: false,
				Linked:          false,
			})
			return
		}
		InternalError(w)
		return
	}
	warnings := s.collectJiraStaleMentionWarnings(ctx, project.ID, link)
	writeJSON(w, http.StatusOK, ProjectJiraTriggerSettingsResponse{
		TriggersEnabled: link.TriggersEnabled,
		Linked:          true,
		Warnings:        warnings,
	})
}

func (s *Server) handlePutProjectJiraTriggerSettings(w http.ResponseWriter, r *http.Request, project *store.Project) {
	if !s.authorize(w, r, projectResource(project), ActionUpdate) {
		return
	}

	var req ProjectJiraTriggerSettingsUpdateRequest
	if err := readJSON(r, &req); err != nil {
		ValidationError(w, "invalid request body: "+err.Error(), nil)
		return
	}
	if req.TriggersEnabled == nil {
		ValidationError(w, "triggers_enabled is required", map[string]interface{}{"field": "triggers_enabled"})
		return
	}

	ctx := r.Context()
	var res *store.JiraProjectLinkMutationResult
	err := s.store.WithTx(ctx, func(tx store.Store) error {
		mutRes, txErr := tx.MutateJiraProjectLink(ctx, project.ID, store.JiraProjectLinkMutation{
			Kind:            store.JiraLinkMutationSetTriggersEnabled,
			TriggersEnabled: *req.TriggersEnabled,
		})
		if txErr != nil {
			return txErr
		}
		rec := &store.MutationAuditRecord{
			Timestamp:     timeNow().UTC(),
			MutationType:  jiraTriggerSettingsAuditMutation,
			TargetType:    jiraTriggerSettingsAuditTarget,
			TargetID:      project.ID,
			BeforeSummary: fmt.Sprintf("triggers_enabled=%t", mutRes.PreviousTriggersEnabled),
			AfterSummary:  fmt.Sprintf("triggers_enabled=%t", mutRes.Link.TriggersEnabled),
		}
		auditActorFromContext(ctx).ApplyActor(rec)
		if auditErr := tx.CreateMutationAudit(ctx, rec); auditErr != nil {
			return auditErr
		}
		res = mutRes
		return nil
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusConflict, ErrCodeJiraNotLinked,
				"project must be linked to Jira before configuring Jira triggers", nil)
			return
		}
		InternalError(w)
		return
	}

	writeJSON(w, http.StatusOK, ProjectJiraTriggerSettingsResponse{
		TriggersEnabled: res.Link.TriggersEnabled,
		Linked:          true,
		Warnings:        s.collectJiraStaleMentionWarnings(ctx, project.ID, res.Link),
	})
}
