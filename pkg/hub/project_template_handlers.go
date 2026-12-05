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
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// SetTemplateRequest is the request body for POST /api/v1/projects/{id}/set-template.
type SetTemplateRequest struct {
	IsTemplate bool `json:"isTemplate"`
}

// handleSetTemplate marks or unmarks a project as a template.
// POST /api/v1/projects/{id}/set-template
//
// Marking a project as a template changes the project and makes it a clone
// source, so the caller needs both project.update and project.clone on the
// project itself. Only user identities may call it.
func (s *Server) handleSetTemplate(w http.ResponseWriter, r *http.Request, projectID string) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		Unauthorized(w)
		return
	}
	if _, ok := identity.(UserIdentity); !ok {
		Forbidden(w)
		return
	}

	project, err := s.store.GetProject(r.Context(), projectID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	target := projectResource(project)
	if !s.authorize(w, r, target, ActionUpdate) {
		return
	}
	if !s.authorize(w, r, target, ActionClone) {
		return
	}
	if s.applicationsEnabled() {
		if _, bindErr := s.store.GetProjectAppBinding(r.Context(), project.ID); bindErr == nil {
			if refuseAppManaged(w, store.ManagedByApp) {
				return
			}
		}
	}

	r.Body = http.MaxBytesReader(w, r.Body, apierr.DefaultMaxJSONBodyBytes)
	var req SetTemplateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		if apierr.IsMaxBytesError(err) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum size", nil)
			return
		}
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid request body", nil)
		return
	}

	if req.IsTemplate {
		// Check for existing agents before marking as template
		agentResult, err := s.store.ListAgents(r.Context(), store.AgentFilter{ProjectID: project.ID}, store.ListOptions{Limit: 1})
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		if len(agentResult.Items) > 0 {
			writeError(w, http.StatusConflict, ErrCodeConflict, "cannot mark project as template while agents exist", nil)
			return
		}

		// Set template label
		if project.Labels == nil {
			project.Labels = make(map[string]string)
		}
		project.Labels[store.LabelTemplate] = "true"
	} else {
		// Remove template label
		delete(project.Labels, store.LabelTemplate)
	}

	if err := s.store.UpdateProject(r.Context(), project); err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	writeJSON(w, http.StatusOK, project)
}
