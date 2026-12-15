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

package triggerhandlers

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// AnnotationGitHubTriggersPrefix guards all project annotations written by
	// /api/v1/projects/{id}/trigger-sources/github from generic project PATCH
	// writes (§8.3).
	AnnotationGitHubTriggersPrefix = "scion.dev/github-triggers."

	// AnnotationGitHubTriggersUnmatchedReply stores whether the hub posts a
	// fallback reply when a /command mention matches no trigger rule (§8.3).
	AnnotationGitHubTriggersUnmatchedReply = AnnotationGitHubTriggersPrefix + "unmatched-command-reply"

	// AnnotationGitHubTriggersUnmatchedText stores the optional custom suffix
	// appended to the unmatched-command reply (§8.3).
	AnnotationGitHubTriggersUnmatchedText = AnnotationGitHubTriggersPrefix + "unmatched-command-text"

	// AnnotationGitHubTriggersUpdatedBy records the user principal ID of the
	// last editor who configured the project's GitHub trigger source settings,
	// so downstream unmatched-command replies can attribute their audit actor
	// without scanning mutation logs (§8.3).
	AnnotationGitHubTriggersUpdatedBy = AnnotationGitHubTriggersPrefix + "updated-by"

	// MaxGitHubTriggersUnmatchedTextBytes bounds custom unmatched-command text.
	MaxGitHubTriggersUnmatchedTextBytes = 1024

	// WarningGitHubTriggersMultiProjectRepo is returned on GET/PUT trigger
	// source settings when multiple candidate projects share the repository and
	// no active primary project is configured (§8.4).
	WarningGitHubTriggersMultiProjectRepo = "multi_project_repo"

	GithubTriggerSettingsAuditMutation = "project.github_trigger_settings.update"
	githubTriggerSettingsAuditTarget   = "project"
)

// ProjectGitHubTriggerPrimaryRef identifies the active primary project for a
// shared repository (§8.4).
type ProjectGitHubTriggerPrimaryRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ProjectGitHubTriggerRoutingView is the project-scoped view of repository
// routing returned by GET/PUT /api/v1/projects/{id}/trigger-sources/github (§8.4).
type ProjectGitHubTriggerRoutingView struct {
	PrimaryProject *ProjectGitHubTriggerPrimaryRef `json:"primary_project"`
	IsPrimary      bool                            `json:"is_primary"`
	OtherProjects  []string                        `json:"other_projects"`
	Status         string                          `json:"status,omitempty"`
	Redacted       bool                            `json:"redacted,omitempty"`
}

// isNonUserIdentity reports whether id is a non-nil authenticated identity
// that does not implement principal.UserIdentity (covering
// principal.AgentIdentity, *authz.DelegatedAgentIdentity, broker/service
// identities, and any future non-user principal kind). A nil identity returns
// false so unauthenticated callers still receive 401 from Authorize.
func isNonUserIdentity(id principal.Identity) bool {
	if principal.IsNilIdentity(id) {
		return false
	}
	_, isUser := id.(principal.UserIdentity)
	return !isUser
}

// shouldRedactGitHubTriggerRouting reports whether cross-project routing
// identifiers must be redacted for id. Fails closed: redact iff id is NOT a
// non-nil principal.UserIdentity.
func shouldRedactGitHubTriggerRouting(id principal.Identity) bool {
	if principal.IsNilIdentity(id) {
		return true
	}
	_, isUser := id.(principal.UserIdentity)
	return !isUser
}

// redactGitHubTriggerRoutingForAgent strips cross-project identifiers
// (primary_project and other_projects) uniformly to nil and marks
// redacted=true for non-user callers while preserving own-project routing
// state (is_primary, status). Returns a fresh value without mutating v.
func redactGitHubTriggerRoutingForAgent(v ProjectGitHubTriggerRoutingView) ProjectGitHubTriggerRoutingView {
	return ProjectGitHubTriggerRoutingView{
		PrimaryProject: nil,
		IsPrimary:      v.IsPrimary,
		OtherProjects:  nil,
		Status:         v.Status,
		Redacted:       true,
	}
}

// ProjectGitHubTriggerSettingsResponse is the response payload for
// GET/PUT /api/v1/projects/{id}/trigger-sources/github (§8.3, §8.4, §10.2).
type ProjectGitHubTriggerSettingsResponse struct {
	UnmatchedCommandReply bool                                       `json:"unmatched_command_reply"`
	UnmatchedCommandText  string                                     `json:"unmatched_command_text"`
	Readiness             firepayload.GitHubTriggersProjectReadiness `json:"readiness"`
	Routing               ProjectGitHubTriggerRoutingView            `json:"routing"`
	Warnings              []string                                   `json:"warnings,omitempty"`
	Cap                   *authz.Capabilities                        `json:"_capabilities,omitempty"`
}

// ProjectGitHubTriggerSettingsUpdateRequest is the request body for
// PUT /api/v1/projects/{id}/trigger-sources/github (§8.3).
type ProjectGitHubTriggerSettingsUpdateRequest struct {
	UnmatchedCommandReply bool   `json:"unmatched_command_reply"`
	UnmatchedCommandText  string `json:"unmatched_command_text"`
}

func GithubTriggerResource(project *store.Project) authzkernel.Resource {
	return authzkernel.Resource{
		Type:       permissions.ResourceGitHubTrigger,
		ID:         project.ID,
		ParentType: permissions.ResourceProject,
		ParentID:   project.ID,
	}
}

// ChangesGitHubTriggerAnnotations reports whether replacing stored annotations
// with patched adds, removes, or changes any key under
// AnnotationGitHubTriggersPrefix (§8.3).
func ChangesGitHubTriggerAnnotations(stored, patched map[string]string) bool {
	for k, sv := range stored {
		if !strings.HasPrefix(k, AnnotationGitHubTriggersPrefix) {
			continue
		}
		if pv, ok := patched[k]; !ok || pv != sv {
			return true
		}
	}
	for k, pv := range patched {
		if !strings.HasPrefix(k, AnnotationGitHubTriggersPrefix) {
			continue
		}
		if sv, ok := stored[k]; !ok || sv != pv {
			return true
		}
	}
	return false
}

func ReadProjectGitHubTriggerSettings(annotations map[string]string) (reply bool, text string) {
	if annotations == nil {
		return false, ""
	}
	return annotations[AnnotationGitHubTriggersUnmatchedReply] == "true",
		annotations[AnnotationGitHubTriggersUnmatchedText]
}

func ValidateUnmatchedCommandText(text string) error {
	if !utf8.ValidString(text) {
		return fmt.Errorf("unmatched_command_text must be valid UTF-8")
	}
	if strings.ContainsRune(text, 0) {
		return fmt.Errorf("unmatched_command_text must not contain NUL bytes")
	}
	if len(text) > MaxGitHubTriggersUnmatchedTextBytes {
		return fmt.Errorf("unmatched_command_text must be at most %d bytes", MaxGitHubTriggersUnmatchedTextBytes)
	}
	return nil
}

func formatGitHubTriggerSettingsAuditSummary(reply bool, textBytes int) string {
	return fmt.Sprintf("unmatched_command_reply=%t,unmatched_command_text_bytes=%d", reply, textBytes)
}

func (svc Service) newGitHubTriggerSettingsAuditRecord(
	ctx context.Context,
	projectID string,
	beforeReply bool,
	beforeTextBytes int,
	afterReply bool,
	afterTextBytes int,
) *store.MutationAuditRecord {
	rec := &store.MutationAuditRecord{
		Timestamp:     svc.d.Now().UTC(),
		MutationType:  GithubTriggerSettingsAuditMutation,
		TargetType:    githubTriggerSettingsAuditTarget,
		TargetID:      projectID,
		BeforeSummary: formatGitHubTriggerSettingsAuditSummary(beforeReply, beforeTextBytes),
		AfterSummary:  formatGitHubTriggerSettingsAuditSummary(afterReply, afterTextBytes),
	}
	svc.d.ApplyAuditActor(ctx, rec)
	return rec
}

// HandleProjectGitHubTriggerSettings handles GET and PUT
// /api/v1/projects/{id}/trigger-sources/github.
func (svc Service) HandleProjectGitHubTriggerSettings(w http.ResponseWriter, r *http.Request, projectID string) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodPut:
	default:
		apierr.MethodNotAllowed(w, http.MethodGet, http.MethodPut)
		return
	}

	ctx := r.Context()
	if r.Method == http.MethodPut && isNonUserIdentity(svc.identityFromContext(ctx)) {
		apierr.Forbidden(w)
		return
	}
	if r.Method == http.MethodGet {
		if !svc.checkAgentReadScope(w, r) {
			return
		}
		if agent := svc.agentIdentityFromContext(ctx); agent != nil && agent.ProjectID() != projectID {
			apierr.Forbidden(w)
			return
		}
	}
	if svc.d.RefuseVisitor(w, svc.identityFromContext(ctx)) {
		return
	}

	st := svc.d.Store()
	if st == nil {
		apierr.InternalError(w)
		return
	}

	project, err := st.GetProject(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.NotFound(w, "Project")
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	switch r.Method {
	case http.MethodGet:
		svc.HandleGetProjectGitHubTriggerSettings(w, r, project)
	case http.MethodPut:
		svc.HandlePutProjectGitHubTriggerSettings(w, r, project)
	}
}

func (svc Service) HandleGetProjectGitHubTriggerSettings(w http.ResponseWriter, r *http.Request, project *store.Project) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	if !svc.checkAgentReadScope(w, r) {
		return
	}
	if !svc.d.Authorize(w, r, authz.ProjectResource(project), authzkernel.ActionRead) {
		return
	}
	resp, err := svc.BuildProjectGitHubTriggerSettingsResponse(r.Context(), project)
	if err != nil {
		apierr.InternalError(w)
		return
	}
	if shouldRedactGitHubTriggerRouting(svc.identityFromContext(r.Context())) {
		resp.Routing = redactGitHubTriggerRoutingForAgent(resp.Routing)
	}
	apierr.WriteJSON(w, http.StatusOK, resp)
}

func (svc Service) HandlePutProjectGitHubTriggerSettings(w http.ResponseWriter, r *http.Request, project *store.Project) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	if isNonUserIdentity(svc.identityFromContext(r.Context())) {
		apierr.Forbidden(w)
		return
	}
	if !svc.d.Authorize(w, r, GithubTriggerResource(project), authzkernel.Action(permissions.ActionConfigure)) {
		return
	}

	var req ProjectGitHubTriggerSettingsUpdateRequest
	if err := apierr.ReadJSON(r, &req); err != nil {
		apierr.ValidationError(w, "invalid request body: "+err.Error(), nil)
		return
	}
	if err := ValidateUnmatchedCommandText(req.UnmatchedCommandText); err != nil {
		apierr.ValidationError(w, err.Error(), map[string]interface{}{"field": "unmatched_command_text"})
		return
	}

	svc.PersistProjectGitHubTriggerSettings(w, r, project, req)
}

func (svc Service) PersistProjectGitHubTriggerSettings(
	w http.ResponseWriter,
	r *http.Request,
	project *store.Project,
	req ProjectGitHubTriggerSettingsUpdateRequest,
) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	st := svc.d.Store()
	if st == nil {
		apierr.InternalError(w)
		return
	}
	ctx := r.Context()
	actorKind, actorID := svc.d.AuditActorPrincipal(ctx)
	actorID = strings.TrimSpace(actorID)
	if strings.TrimSpace(actorKind) == "" || actorID == "" {
		apierr.InternalError(w)
		return
	}

	var updated *store.Project
	err := st.WithTx(ctx, func(tx store.Store) error {
		cur, txErr := tx.GetProject(ctx, project.ID)
		if txErr != nil {
			return txErr
		}
		beforeReply, beforeText := ReadProjectGitHubTriggerSettings(cur.Annotations)

		nextAnnotations := maps.Clone(cur.Annotations)
		if nextAnnotations == nil {
			nextAnnotations = make(map[string]string, 3)
		}
		nextAnnotations[AnnotationGitHubTriggersUnmatchedReply] = strconv.FormatBool(req.UnmatchedCommandReply)
		if req.UnmatchedCommandText == "" {
			delete(nextAnnotations, AnnotationGitHubTriggersUnmatchedText)
		} else {
			nextAnnotations[AnnotationGitHubTriggersUnmatchedText] = req.UnmatchedCommandText
		}
		nextAnnotations[AnnotationGitHubTriggersUpdatedBy] = actorID
		cur.Annotations = nextAnnotations

		if txErr := tx.UpdateProject(ctx, cur); txErr != nil {
			return txErr
		}
		rec := svc.newGitHubTriggerSettingsAuditRecord(
			ctx,
			cur.ID,
			beforeReply,
			len(beforeText),
			req.UnmatchedCommandReply,
			len(req.UnmatchedCommandText),
		)
		if txErr := tx.CreateMutationAudit(ctx, rec); txErr != nil {
			return txErr
		}
		updated = cur
		return nil
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.NotFound(w, "Project")
			return
		}
		apierr.InternalError(w)
		return
	}

	if events := svc.d.Events(); events != nil {
		events.PublishProjectUpdated(ctx, updated)
	}

	resp, err := svc.BuildProjectGitHubTriggerSettingsResponse(ctx, updated)
	if err != nil {
		apierr.InternalError(w)
		return
	}
	apierr.WriteJSON(w, http.StatusOK, resp)
}

func (svc Service) BuildProjectGitHubTriggerSettingsResponse(
	ctx context.Context,
	project *store.Project,
) (ProjectGitHubTriggerSettingsResponse, error) {
	if svc.d == nil {
		return ProjectGitHubTriggerSettingsResponse{}, errors.New("trigger service unavailable")
	}
	reply, text := ReadProjectGitHubTriggerSettings(project.Annotations)
	readiness := svc.d.GitHubTriggersProjectReadiness(ctx)
	routing, warnings, err := svc.ProjectGitHubTriggerRoutingView(ctx, project)
	if err != nil {
		return ProjectGitHubTriggerSettingsResponse{}, err
	}
	var caps *authz.Capabilities
	if identity := svc.identityFromContext(ctx); identity != nil {
		if authz := svc.d.Authz(); authz != nil {
			caps = authz.ComputeCapabilities(ctx, identity, GithubTriggerResource(project))
		}
	}
	return ProjectGitHubTriggerSettingsResponse{
		UnmatchedCommandReply: reply,
		UnmatchedCommandText:  text,
		Readiness:             readiness,
		Routing:               routing,
		Warnings:              warnings,
		Cap:                   caps,
	}, nil
}

const githubTriggerRoutingCandidatePageSize = 500

// ProjectGitHubTriggerRoutingView derives the project-scoped routing card view
// directly for this project's installation and repository (§4.2, §8.4) without
// triggering a hub-wide GitHub association report build.
func (svc Service) ProjectGitHubTriggerRoutingView(
	ctx context.Context,
	project *store.Project,
) (ProjectGitHubTriggerRoutingView, []string, error) {
	empty := ProjectGitHubTriggerRoutingView{OtherProjects: []string{}}
	if svc.d == nil || project == nil || project.GitHubInstallationID == nil || *project.GitHubInstallationID <= 0 {
		return empty, nil, nil
	}
	ownerRepo := strings.ToLower(strings.TrimSpace(svc.d.GitHubOwnerRepo(project.GitRemote)))
	if !svc.d.IsGitHubTriggerCandidate(*project.GitHubInstallationID, project, ownerRepo) {
		return empty, nil, nil
	}

	st := svc.d.Store()
	if st == nil {
		return empty, nil, errors.New("trigger store unavailable")
	}

	inst, err := st.GetGitHubInstallation(ctx, *project.GitHubInstallationID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return empty, nil, nil
		}
		return empty, nil, err
	}

	instID := inst.InstallationID
	var candidates []store.Project
	seenTarget := false
	cursor := ""
	for {
		page, listErr := st.ListProjects(ctx, store.ProjectFilter{
			GitHubInstallationID: &instID,
		}, store.ListOptions{
			Limit:          githubTriggerRoutingCandidatePageSize,
			Cursor:         cursor,
			SkipTotalCount: true,
		})
		if listErr != nil {
			return empty, nil, listErr
		}
		for i := range page.Items {
			p := page.Items[i]
			if p.ID == project.ID {
				p = *project
				seenTarget = true
			}
			if svc.d.IsGitHubTriggerCandidate(instID, &p, ownerRepo) {
				candidates = append(candidates, p)
			}
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if !seenTarget && svc.d.IsGitHubTriggerCandidate(instID, project, ownerRepo) {
		candidates = append(candidates, *project)
	}
	if len(candidates) == 0 {
		return empty, nil, nil
	}

	selected, _, status, isOK := svc.d.ApplyGitHubPrimaryRouting(candidates, inst.TriggerRouting, ownerRepo)
	var activePrimary *ProjectGitHubTriggerPrimaryRef
	if isOK && len(selected) == 1 {
		activePrimary = &ProjectGitHubTriggerPrimaryRef{
			ID:   selected[0].ID,
			Name: selected[0].Name,
		}
	}

	otherProjects := make([]string, 0, len(candidates)-1)
	for i := range candidates {
		if candidates[i].ID == project.ID {
			continue
		}
		name := candidates[i].Name
		if name == "" {
			name = candidates[i].ID
		}
		otherProjects = append(otherProjects, name)
	}
	sort.Strings(otherProjects)

	view := ProjectGitHubTriggerRoutingView{
		PrimaryProject: activePrimary,
		IsPrimary:      activePrimary != nil && activePrimary.ID == project.ID,
		OtherProjects:  otherProjects,
		Status:         status,
	}
	var warnings []string
	if len(otherProjects) > 0 && activePrimary == nil {
		warnings = []string{WarningGitHubTriggersMultiProjectRepo}
	}
	return view, warnings, nil
}
