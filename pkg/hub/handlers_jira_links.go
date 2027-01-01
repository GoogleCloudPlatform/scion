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
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/jiraapp"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// jiraProjectAssignPermission is the hub-admin session-only permission required
// to assign or unassign an Atlassian service account on a Scion project
// (PUT/DELETE /api/v1/projects/{id}/jira) and to compute can_assign on the
// project read model.
var jiraProjectAssignPermission = RouteMetadata{
	RouteID:     "projects.jira.assign",
	Permission:  "hub.jira.update",
	Resource:    "hub",
	Action:      "update",
	SessionOnly: authzop.ReasonCredentialManagement,
}

// JiraProjectLinkAssignRequest is the request body for PUT /api/v1/projects/{id}/jira.
type JiraProjectLinkAssignRequest struct {
	ServiceAccountID string `json:"service_account_id"`
	AccessLevel      string `json:"access_level"`
	// Updated is an optional RFC3339 timestamp from a prior GET /api/v1/projects/{id}/jira
	// for optimistic concurrency when updating an existing link. Ignored on first assign.
	Updated *time.Time `json:"updated,omitempty"`
}

// JiraProjectBindingCreateRequest is the request body for POST /api/v1/projects/{id}/jira/bindings.
type JiraProjectBindingCreateRequest struct {
	JiraProjectKey string `json:"jira_project_key"`
}

// JiraProjectBindingCreateResponse is the response body for POST /api/v1/projects/{id}/jira/bindings.
// HTTP status is 201 Created when Created is true, or 200 OK when deduplicated
// against an existing same-cloud row (Created=false, Updated=false) or when an
// old-cloud binding was re-proved and updated in place (Created=false, Updated=true).
type JiraProjectBindingCreateResponse struct {
	Binding jiraapp.ProjectBindingView  `json:"binding"`
	Created bool                        `json:"created"`
	Updated bool                        `json:"updated"`
	Status  store.JiraProjectLinkStatus `json:"status"`
}

// handleDeleteJira handles DELETE /api/v1/jira[?force=true].
// Disconnects the Hub's Jira Cloud site configuration (both DB opsettings and
// YAML mode). Returns 409 jira_site_has_links while Scion projects hold Jira
// links unless ?force=true; force persists the disconnected config only and
// writes no link or binding state (site_mismatch is derived at read time).
func (s *Server) handleDeleteJira(w http.ResponseWriter, r *http.Request) {
	force := false
	if rawForce := r.URL.Query().Get("force"); rawForce != "" {
		parsed, err := strconv.ParseBool(rawForce)
		if err != nil {
			ValidationError(w, "invalid force query parameter: must be a boolean", map[string]interface{}{
				"field": "force",
			})
			return
		}
		force = parsed
	}

	ctx := r.Context()
	userID := ""
	updatedBy := ""
	if user := GetUserIdentityFromContext(ctx); user != nil {
		userID = user.ID()
		updatedBy = user.Email()
	}

	prevCfg := s.authoritativeJiraConfig(ctx)

	blockingProjects, err := s.DisconnectJiraSite(ctx, force, updatedBy)
	if err != nil {
		var cleanupErr *jiraWebhookSecretCleanupError
		if errors.As(err, &cleanupErr) {
			s.syncJiraHealthCheckSchedule()
			beforeSummary, _ := json.Marshal(map[string]any{
				"site_url": prevCfg.SiteURL,
				"cloud_id": prevCfg.CloudID,
				"force":    force,
			})
			s.emitMutationAudit(ctx, &store.MutationAuditRecord{
				MutationType:  "jira.site.disconnect",
				TargetType:    "jira_site",
				TargetID:      s.hubID,
				BeforeSummary: string(beforeSummary),
			})
			retryTarget := "DELETE /api/v1/jira"
			if force {
				retryTarget = "DELETE /api/v1/jira?force=true"
			}
			slog.Error("Jira Cloud site disconnected, but failed to delete webhook secrets; retry "+retryTarget+" to clean up",
				"user", userID,
				"force", force,
				"error", cleanupErr.err,
			)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Jira Cloud site was disconnected, but failed to delete stored webhook secrets; retry "+retryTarget+" to clean up", nil)
			return
		}
		if errors.Is(err, ErrJiraSiteHasLinks) {
			writeError(w, http.StatusConflict, ErrCodeJiraSiteHasLinks,
				"disconnecting the Jira Cloud site while Scion projects are linked requires ?force=true",
				map[string]interface{}{
					"linked_project_count": len(blockingProjects),
					"linked_projects":      blockingProjects,
				})
			return
		}
		if errors.Is(err, store.ErrRevisionConflict) || errors.Is(err, store.ErrVersionConflict) {
			writeError(w, http.StatusConflict, ErrCodeJiraASAVersionConflict,
				"Jira site configuration was modified concurrently; refresh and retry", nil)
			return
		}
		if errors.Is(err, ErrSectionValidation) {
			writeError(w, http.StatusUnprocessableEntity, ErrCodeValidationError, err.Error(), nil)
			return
		}
		slog.Error("Failed to disconnect Jira Cloud site", "user", userID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Failed to disconnect Jira Cloud site", nil)
		return
	}

	s.syncJiraHealthCheckSchedule()

	beforeSummary, _ := json.Marshal(map[string]any{
		"site_url": prevCfg.SiteURL,
		"cloud_id": prevCfg.CloudID,
		"force":    force,
	})
	s.emitMutationAudit(ctx, &store.MutationAuditRecord{
		MutationType:  "jira.site.disconnect",
		TargetType:    "jira_site",
		TargetID:      s.hubID,
		BeforeSummary: string(beforeSummary),
	})

	slog.Info("Jira Cloud site disconnected via admin API",
		"user", userID,
		"force", force,
	)
	w.WriteHeader(http.StatusNoContent)
}

// handleListJiraLinks handles GET /api/v1/jira/links (hub.jira.read).
// Returns the admin overview of every Jira-linked Scion project with its
// assigned ASA, access level, bindings, and status.
func (s *Server) handleListJiraLinks(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable", nil)
		return
	}
	overview, err := s.JiraLinkService().BuildAdminLinksOverview(r.Context())
	if err != nil {
		slog.Error("Failed to build Jira links admin overview", "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to list Jira project links", nil)
		return
	}
	writeJSON(w, http.StatusOK, overview)
}

// handleProjectJiraRoutes dispatches /api/v1/projects/{id}/jira... subroutes.
// All routes are gated by hub.jira_integration (404 when off).
func (s *Server) handleProjectJiraRoutes(w http.ResponseWriter, r *http.Request, projectID, subPath string) {
	s.requireExperiment(experiments.JiraIntegration, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case subPath == "jira":
			switch r.Method {
			case http.MethodGet:
				s.handleGetProjectJira(w, r, projectID)
			case http.MethodPut:
				s.handlePutProjectJira(w, r, projectID)
			case http.MethodDelete:
				s.handleDeleteProjectJira(w, r, projectID)
			default:
				MethodNotAllowed(w, http.MethodGet, http.MethodPut, http.MethodDelete)
			}
		case subPath == "jira/bindings":
			if r.Method != http.MethodPost {
				MethodNotAllowed(w, http.MethodPost)
				return
			}
			s.handleCreateProjectJiraBinding(w, r, projectID)
		case strings.HasPrefix(subPath, "jira/bindings/"):
			jiraProjectID := strings.TrimPrefix(subPath, "jira/bindings/")
			if jiraProjectID == "" || strings.Contains(jiraProjectID, "/") {
				NotFound(w, "Project resource")
				return
			}
			if r.Method != http.MethodDelete {
				MethodNotAllowed(w, http.MethodDelete)
				return
			}
			s.handleDeleteProjectJiraBinding(w, r, projectID, jiraProjectID)
		case subPath == "jira/verify":
			if r.Method != http.MethodPost {
				MethodNotAllowed(w, http.MethodPost)
				return
			}
			s.handleVerifyProjectJira(w, r, projectID)
		default:
			NotFound(w, "Project resource")
		}
	})(w, r)
}

func (s *Server) buildProjectJiraReadModelForRequest(r *http.Request, project *store.Project) (*jiraapp.ProjectJiraReadModel, error) {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)

	canAssign := s.routePermissionDecision(r, jiraProjectAssignPermission).outcome == routePermissionAllowed
	canBind := false
	if GetAgentIdentityFromContext(ctx) == nil && GetUserIdentityFromContext(ctx) != nil && sessionCredentialAllowed(ctx) {
		if canAssign {
			canBind = true
		} else if s.authzService != nil && identity != nil {
			canBind = s.authzService.CheckAccess(ctx, identity, projectResource(project), ActionUpdate).Allowed
		}
	}

	canReadPeer := func(peerProjectID string) bool {
		if s.authzService == nil || identity == nil || s.store == nil {
			return false
		}
		peer, err := s.store.GetProject(ctx, peerProjectID)
		if err != nil || peer == nil {
			return false
		}
		return s.authzService.CheckAccess(ctx, identity, projectResource(peer), ActionRead).Allowed
	}

	return s.JiraLinkService().BuildProjectJiraReadModel(ctx, project.ID, jiraapp.ProjectReadModelOptions{
		CanReadProject: canReadPeer,
		CanBind:        canBind,
		CanAssign:      canAssign,
	})
}

// handleGetProjectJira handles GET /api/v1/projects/{id}/jira (project.read; agents allowed).
func (s *Server) handleGetProjectJira(w http.ResponseWriter, r *http.Request, projectID string) {
	if s.store == nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable", nil)
		return
	}
	project, err := s.store.GetProject(r.Context(), projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Project")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	// SECURITY-GATE: CheckAccess — project read permission (agents may read).
	if !s.authorize(w, r, projectResource(project), ActionRead) {
		return
	}

	model, err := s.buildProjectJiraReadModelForRequest(r, project)
	if err != nil {
		slog.Error("Failed to build project Jira read model", "project_id", project.ID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to load project Jira status", nil)
		return
	}
	writeJSON(w, http.StatusOK, model)
}

// handlePutProjectJira handles PUT /api/v1/projects/{id}/jira (hub.jira.update, session-only).
func (s *Server) handlePutProjectJira(w http.ResponseWriter, r *http.Request, projectID string) {
	if !s.enforceRoutePermission(w, r, jiraProjectAssignPermission) {
		return
	}
	if s.store == nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable", nil)
		return
	}

	var req JiraProjectLinkAssignRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid request body", nil)
		return
	}

	ctx := r.Context()
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Project")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	userID := ""
	if user := GetUserIdentityFromContext(ctx); user != nil {
		userID = user.ID()
	}

	prevLink, _ := s.store.GetJiraProjectLink(ctx, project.ID)

	assignedLink, err := s.JiraLinkService().AssignLink(ctx, jiraapp.AssignLinkInput{
		ProjectID:        project.ID,
		ServiceAccountID: req.ServiceAccountID,
		AccessLevel:      req.AccessLevel,
		CreatedBy:        userID,
		ExpectedUpdated:  req.Updated,
	})
	if err != nil {
		s.writeJiraLinkServiceError(w, err, "assign Jira Atlassian service account to project")
		return
	}

	action := "assign"
	beforeMap := map[string]any{
		"project_id":         project.ID,
		"service_account_id": "",
		"access_level":       "",
	}
	if prevLink != nil {
		action = "reassign"
		beforeMap["service_account_id"] = prevLink.ServiceAccountID
		beforeMap["access_level"] = prevLink.AccessLevel
	}
	afterMap := map[string]any{
		"action":             action,
		"project_id":         project.ID,
		"service_account_id": assignedLink.ServiceAccountID,
		"access_level":       assignedLink.AccessLevel,
	}
	beforeSummary, _ := json.Marshal(beforeMap)
	afterSummary, _ := json.Marshal(afterMap)
	s.emitMutationAudit(ctx, &store.MutationAuditRecord{
		MutationType:  "jira.project_link.assign",
		TargetType:    "jira_project_link",
		TargetID:      project.ID,
		BeforeSummary: string(beforeSummary),
		AfterSummary:  string(afterSummary),
	})
	slog.Info("Assigned Jira Atlassian service account to project",
		"user", userID,
		"action", action,
		"project_id", project.ID,
		"service_account_id", assignedLink.ServiceAccountID,
		"access_level", assignedLink.AccessLevel,
	)

	model, err := s.buildProjectJiraReadModelForRequest(r, project)
	if err != nil {
		slog.Error("Failed to build project Jira read model after assign", "project_id", project.ID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to load updated project Jira status", nil)
		return
	}
	writeJSON(w, http.StatusOK, model)
}

// handleDeleteProjectJira handles DELETE /api/v1/projects/{id}/jira (hub.jira.update, session-only).
func (s *Server) handleDeleteProjectJira(w http.ResponseWriter, r *http.Request, projectID string) {
	if !s.enforceRoutePermission(w, r, jiraProjectAssignPermission) {
		return
	}
	if s.store == nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable", nil)
		return
	}

	ctx := r.Context()
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Project")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	userID := ""
	if user := GetUserIdentityFromContext(ctx); user != nil {
		userID = user.ID()
	}
	prevLink, _ := s.store.GetJiraProjectLink(ctx, project.ID)

	if err := s.JiraLinkService().UnassignLink(ctx, project.ID); err != nil {
		s.writeJiraLinkServiceError(w, err, "unassign Jira link from project")
		return
	}

	beforeMap := map[string]any{
		"action":             "unassign",
		"project_id":         project.ID,
		"service_account_id": "",
		"access_level":       "",
	}
	if prevLink != nil {
		beforeMap["service_account_id"] = prevLink.ServiceAccountID
		beforeMap["access_level"] = prevLink.AccessLevel
	}
	afterMap := map[string]any{
		"action":             "unassign",
		"project_id":         project.ID,
		"service_account_id": "",
		"access_level":       "",
	}
	beforeSummary, _ := json.Marshal(beforeMap)
	afterSummary, _ := json.Marshal(afterMap)
	s.emitMutationAudit(ctx, &store.MutationAuditRecord{
		MutationType:  "jira.project_link.assign",
		TargetType:    "jira_project_link",
		TargetID:      project.ID,
		BeforeSummary: string(beforeSummary),
		AfterSummary:  string(afterSummary),
	})
	slog.Info("Unassigned Jira link from project",
		"user", userID,
		"project_id", project.ID,
	)
	w.WriteHeader(http.StatusNoContent)
}

// authorizeProjectJiraBindingWrite enforces session-only + (hub.jira.update OR project.update).
func (s *Server) authorizeProjectJiraBindingWrite(w http.ResponseWriter, r *http.Request, projectID string) (UserIdentity, *store.Project, bool) {
	actor, ok := s.requireSessionCredentialFor(w, r.Context(), authzop.ReasonCredentialManagement)
	if !ok {
		return nil, nil, false
	}
	if s.store == nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable", nil)
		return nil, nil, false
	}
	project, err := s.store.GetProject(r.Context(), projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Project")
			return nil, nil, false
		}
		writeErrorFromErr(w, err, "")
		return nil, nil, false
	}

	// Admit hub admins with hub.jira.update even if they are not project members;
	// otherwise require project.update on the target project.
	if s.routePermissionDecision(r, jiraProjectAssignPermission).outcome != routePermissionAllowed {
		if !s.authorize(w, r, projectResource(project), ActionUpdate) {
			return nil, nil, false
		}
	}
	return actor, project, true
}

// handleCreateProjectJiraBinding handles POST /api/v1/projects/{id}/jira/bindings
// (project.update or hub.jira.update, session-only).
func (s *Server) handleCreateProjectJiraBinding(w http.ResponseWriter, r *http.Request, projectID string) {
	actor, project, ok := s.authorizeProjectJiraBindingWrite(w, r, projectID)
	if !ok {
		return
	}

	var req JiraProjectBindingCreateRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid request body", nil)
		return
	}

	res, err := s.JiraLinkService().BindProject(r.Context(), jiraapp.BindProjectInput{
		ProjectID:      project.ID,
		JiraProjectKey: req.JiraProjectKey,
		CreatedBy:      actor.ID(),
	})
	if err != nil {
		s.writeJiraLinkServiceError(w, err, "bind Jira project")
		return
	}

	afterSummary, _ := json.Marshal(map[string]any{
		"action":           "bind",
		"project_id":       project.ID,
		"jira_project_id":  res.Binding.JiraProjectID,
		"jira_project_key": res.Binding.JiraProjectKey,
		"created":          res.Created,
		"updated":          res.Updated,
	})
	s.emitMutationAudit(r.Context(), &store.MutationAuditRecord{
		MutationType: "project.jira.binding.write",
		TargetType:   "jira_project_binding",
		TargetID:     project.ID,
		AfterSummary: string(afterSummary),
	})
	slog.Info("Bound Jira project to Scion project",
		"user", actor.ID(),
		"project_id", project.ID,
		"jira_project_id", res.Binding.JiraProjectID,
		"jira_project_key", res.Binding.JiraProjectKey,
		"binding_created", res.Created,
		"binding_updated", res.Updated,
	)

	linkStatus := res.DerivedStatus
	if linkStatus.State == "" && res.Link != nil {
		linkStatus = res.Link.Status
	}
	view := jiraapp.ProjectBindingView{
		ID:                       res.Binding.ID,
		CloudID:                  res.Binding.CloudID,
		JiraProjectID:            res.Binding.JiraProjectID,
		JiraProjectKey:           res.Binding.JiraProjectKey,
		VerifiedAt:               res.Binding.VerifiedAt,
		VerifiedServiceAccountID: res.Binding.VerifiedServiceAccountID,
		CheckedAt:                res.Binding.CheckedAt,
		State:                    jiraapp.DerivedBindingStateOK,
		LastErrorCode:            res.Binding.LastErrorCode,
		ErrorCode:                res.Binding.LastErrorCode,
	}
	statusCode := http.StatusOK
	if res.Created {
		statusCode = http.StatusCreated
	}
	writeJSON(w, statusCode, JiraProjectBindingCreateResponse{
		Binding: view,
		Created: res.Created,
		Updated: res.Updated,
		Status:  linkStatus,
	})
}

// handleDeleteProjectJiraBinding handles DELETE /api/v1/projects/{id}/jira/bindings/{jira_project_id}
// (project.update or hub.jira.update, session-only).
func (s *Server) handleDeleteProjectJiraBinding(w http.ResponseWriter, r *http.Request, projectID, jiraProjectID string) {
	actor, project, ok := s.authorizeProjectJiraBindingWrite(w, r, projectID)
	if !ok {
		return
	}

	ctx := r.Context()
	prevBinding, _ := s.store.GetJiraProjectBinding(ctx, project.ID, jiraProjectID)

	if _, err := s.JiraLinkService().UnbindProject(ctx, project.ID, jiraProjectID); err != nil {
		s.writeJiraLinkServiceError(w, err, "unbind Jira project")
		return
	}

	jiraProjectKey := ""
	if prevBinding != nil {
		jiraProjectKey = prevBinding.JiraProjectKey
	}
	beforeSummary, _ := json.Marshal(map[string]any{
		"action":           "unbind",
		"project_id":       project.ID,
		"jira_project_id":  jiraProjectID,
		"jira_project_key": jiraProjectKey,
	})
	s.emitMutationAudit(ctx, &store.MutationAuditRecord{
		MutationType:  "project.jira.binding.write",
		TargetType:    "jira_project_binding",
		TargetID:      project.ID,
		BeforeSummary: string(beforeSummary),
	})
	slog.Info("Unbound Jira project from Scion project",
		"user", actor.ID(),
		"project_id", project.ID,
		"jira_project_id", jiraProjectID,
		"jira_project_key", jiraProjectKey,
	)
	w.WriteHeader(http.StatusNoContent)
}

// handleVerifyProjectJira handles POST /api/v1/projects/{id}/jira/verify
// (project.update or hub.jira.update, session-only).
func (s *Server) handleVerifyProjectJira(w http.ResponseWriter, r *http.Request, projectID string) {
	actor, project, ok := s.authorizeProjectJiraBindingWrite(w, r, projectID)
	if !ok {
		return
	}

	if _, err := s.JiraLinkService().VerifyProject(r.Context(), project.ID); err != nil {
		s.writeJiraLinkServiceError(w, err, "verify project Jira bindings")
		return
	}

	model, err := s.buildProjectJiraReadModelForRequest(r, project)
	if err != nil {
		slog.Error("Failed to build project Jira read model after verify", "project_id", project.ID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to load verified project Jira status", nil)
		return
	}

	bindingSummaries := make([]map[string]string, 0, len(model.Bindings))
	for _, b := range model.Bindings {
		entry := map[string]string{
			"jira_project_id": b.JiraProjectID,
			"state":           b.State,
		}
		if b.ErrorCode != "" {
			entry["last_error_code"] = b.ErrorCode
		}
		bindingSummaries = append(bindingSummaries, entry)
	}
	afterSummary, _ := json.Marshal(map[string]any{
		"action":     "verify",
		"project_id": project.ID,
		"bindings":   bindingSummaries,
	})
	s.emitMutationAudit(r.Context(), &store.MutationAuditRecord{
		MutationType: "project.jira.binding.verify",
		TargetType:   "jira_project_binding",
		TargetID:     project.ID,
		AfterSummary: string(afterSummary),
	})
	slog.Info("Verified project Jira bindings",
		"user", actor.ID(),
		"project_id", project.ID,
	)
	writeJSON(w, http.StatusOK, model)
}

// writeJiraLinkServiceError maps LinkService and store errors to the Phase A3
// HTTP status codes and stable error codes without leaking secrets or tokens.
func (s *Server) writeJiraLinkServiceError(w http.ResponseWriter, err error, op string) {
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, ErrCodeNotFound, "resource not found", nil)
		return
	}
	var prevSiteConflict *store.JiraPreviousSiteBindingConflictError
	if errors.As(err, &prevSiteConflict) {
		writeError(w, http.StatusConflict, "previous_site_binding_conflict",
			fmt.Sprintf("Jira project %s has the same project ID (%s) as %s, which was bound on the previous Jira site (%s). Unbind %s first, then bind %s.",
				prevSiteConflict.RequestedKey,
				prevSiteConflict.JiraProjectID,
				prevSiteConflict.ExistingKey,
				prevSiteConflict.ExistingCloudID,
				prevSiteConflict.ExistingKey,
				prevSiteConflict.RequestedKey,
			),
			map[string]interface{}{
				"existing_jira_project_key":  prevSiteConflict.ExistingKey,
				"jira_project_key":           prevSiteConflict.ExistingKey,
				"cloud_id":                   prevSiteConflict.ExistingCloudID,
				"jira_project_id":            prevSiteConflict.JiraProjectID,
				"requested_jira_project_key": prevSiteConflict.RequestedKey,
			})
		return
	}
	if errors.Is(err, store.ErrJiraSiteChanged) {
		writeError(w, http.StatusConflict, "site_changed",
			"Jira Cloud site changed while proving project access; retry the request", nil)
		return
	}
	if errors.Is(err, store.ErrVersionConflict) {
		writeError(w, http.StatusConflict, ErrCodeJiraASAVersionConflict,
			"project Jira link was modified concurrently; refresh and retry", nil)
		return
	}
	if errors.Is(err, store.ErrJiraProjectLinkExists) {
		writeError(w, http.StatusConflict, ErrCodeConflict,
			"project Jira link already exists; retry the request", nil)
		return
	}

	var je *jiraapp.Error
	if errors.As(err, &je) {
		switch je.Code {
		case jiraapp.ErrCodeInvalidProjectKey:
			writeError(w, http.StatusBadRequest, je.Code, je.Message, map[string]interface{}{"field": "jira_project_key"})
			return
		case jiraapp.ErrCodeInvalidConfig:
			ValidationError(w, je.Message, nil)
			return
		case jiraapp.ErrCodeSiteNotConfigured,
			jiraapp.ErrCodeAccessLevelNotAllowed,
			jiraapp.ErrCodeLinkNotAssigned,
			jiraapp.ErrCodeASANotFound,
			jiraapp.ErrCodeProjectNotVisible,
			jiraapp.ErrCodeASAAuthFailed,
			jiraapp.ErrCodeInvalidScope,
			jiraapp.ErrCodeTimeout,
			jiraapp.ErrCodeNetwork,
			jiraapp.ErrCodeUpstreamError:
			writeError(w, http.StatusUnprocessableEntity, je.Code, je.Message, nil)
			return
		}
	}

	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		writeError(w, http.StatusUnprocessableEntity, jiraapp.ErrCodeTimeout, "request timed out", nil)
		return
	}

	slog.Error("Jira link operation failed", "op", op, "error", err)
	writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to "+op, nil)
}
