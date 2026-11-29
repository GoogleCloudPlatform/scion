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
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// handleProjectSystemOneEvaluate handles POST
// /api/v1/projects/{projectId}/system-one/evaluations (ptone/scion#10138).
//
// S1a foundation stub: enforces the hub.system_one + hub.system_one_evaluate
// experiment gates, method dispatch, project isolation for agent callers, and
// the system_one.evaluate permission, then answers 501 Not Implemented until
// S1b wires request decoding, limits, evaluation, and audit.
func (s *Server) handleProjectSystemOneEvaluate(w http.ResponseWriter, r *http.Request, projectID string) {
	if !s.experimentEnabled(experiments.SystemOne) || !s.experimentEnabled(experiments.SystemOneEvaluate) {
		NotFound(w, "Endpoint")
		return
	}
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if isNilIdentity(identity) {
		Unauthorized(w)
		return
	}

	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		if err == store.ErrNotFound {
			NotFound(w, "Project")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	// Project isolation runs before the authorization check so a cross-project
	// agent caller gets 404 and is not told the project exists (design §4.6).
	if agentIdent := GetAgentIdentityFromContext(ctx); agentIdent != nil {
		if project.ID != agentIdent.ProjectID() {
			NotFound(w, "Project")
			return
		}
	}

	if !s.authorize(w, r, projectResource(project), ActionEvaluate) {
		return
	}

	writeError(w, http.StatusNotImplemented, ErrCodeNotImplemented,
		"standalone System One evaluation handler is not yet implemented", nil)
}
