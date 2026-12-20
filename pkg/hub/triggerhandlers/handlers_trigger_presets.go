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
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

const (
	maxTriggerPresetCompileBodyBytes = 64 * 1024
	maxTriggerPresetSourceBytes      = 32
)

type compileTriggerPresetRequest struct {
	Preset    string         `json:"preset"`
	Fields    map[string]any `json:"fields,omitempty"`
	ProjectID string         `json:"project_id,omitempty"`
}

// HandleListTriggerPresets handles GET /api/v1/trigger-presets?source=<kind> (§9.2).
//
// Both trigger-presets routes are classified RouteAuthenticated behind
// requireAnyTriggerPresets (404 while no registered preset provider's
// source-kind policy is enabled): listing static preset field schemas and
// stateless compilation read no tenant records and mutate no server state, so
// any authenticated user or agent identity may call them. When compile receives
// an optional project_id, it authorizes ActionRead on that project before any
// provider hook or project lookup.
func (svc Service) HandleListTriggerPresets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		apierr.MethodNotAllowed(w, http.MethodGet)
		return
	}
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}

	sourceKind := strings.TrimSpace(r.URL.Query().Get("source"))
	if sourceKind != "" && !isValidTriggerPresetSourceIdent(sourceKind) {
		apierr.ValidationError(w, "invalid source query parameter", nil)
		return
	}

	ctx := r.Context()
	presets := make([]source.Preset, 0)
	if sourceKind != "" {
		if policy, hasPolicy := trigger.LookupSourceKind(sourceKind); hasPolicy && svc.d.SourceKindPolicyEnabled(ctx, policy) {
			if catalog := svc.d.LookupTriggerPresetCatalog(sourceKind); catalog != nil {
				presets = append(presets, catalog.List()...)
			}
		}
	} else {
		for _, kind := range svc.d.RegisteredTriggerSourcePresetKinds() {
			if policy, hasPolicy := trigger.LookupSourceKind(kind); !hasPolicy || !svc.d.SourceKindPolicyEnabled(ctx, policy) {
				continue
			}
			if catalog := svc.d.LookupTriggerPresetCatalog(kind); catalog != nil {
				presets = append(presets, catalog.List()...)
			}
		}
	}
	apierr.WriteJSON(w, http.StatusOK, presets)
}

// HandleCompileTriggerPreset handles POST /api/v1/trigger-presets/compile (§9.2).
func (svc Service) HandleCompileTriggerPreset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		apierr.MethodNotAllowed(w, http.MethodPost)
		return
	}
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}

	if r.Body == nil {
		apierr.ValidationError(w, "request body is required", nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxTriggerPresetCompileBodyBytes)

	var req compileTriggerPresetRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			apierr.WriteError(w, http.StatusRequestEntityTooLarge, apierr.ErrCodeInvalidRequest, "request body exceeds 64 KiB limit", nil)
			return
		}
		apierr.ValidationError(w, "invalid JSON request body", nil)
		return
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			apierr.WriteError(w, http.StatusRequestEntityTooLarge, apierr.ErrCodeInvalidRequest, "request body exceeds 64 KiB limit", nil)
			return
		}
		apierr.ValidationError(w, "invalid JSON request body", nil)
		return
	}

	presetID := strings.TrimSpace(req.Preset)
	if presetID == "" {
		apierr.ValidationError(w, "preset validation failed", map[string]any{
			"fields": []TriggerPresetFieldErrorView{{
				Field:   "preset",
				Code:    "required",
				Message: "preset identifier is required",
			}},
		})
		return
	}

	ctx := r.Context()
	projectID := strings.TrimSpace(req.ProjectID)
	if projectID != "" {
		// Authorize project read BEFORE any provider call or store lookup.
		// Cross-project agent identities are refused before GetProject so they
		// cannot probe project existence across projects.
		canonicalProjectID := projectID
		if parsed, err := uuid.Parse(projectID); err == nil {
			canonicalProjectID = parsed.String()
		}
		if agentIdent := svc.agentIdentityFromContext(ctx); agentIdent != nil && agentIdent.ProjectID() != canonicalProjectID {
			apierr.Forbidden(w)
			return
		}
		if svc.d.RefuseVisitor(w, svc.identityFromContext(ctx)) {
			return
		}
		// An agent token without project:read is refused before any lookup.
		if !svc.checkAgentReadScope(w, r) {
			return
		}
		st := svc.d.Store()
		if st == nil {
			apierr.InternalError(w)
			return
		}
		project, err := st.GetProject(ctx, projectID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
				apierr.NotFound(w, "Project")
				return
			}
			apierr.WriteErrorFromErr(w, err, "")
			return
		}
		// An unreadable project answers exactly like a nonexistent one (404,
		// same body) so project existence cannot be probed, except for a
		// scoped user token already bound to the requested project that lacks
		// project:read.
		identity := svc.identityFromContext(ctx)
		if identity == nil {
			apierr.NotFound(w, "Project")
			return
		}
		authzSvc := svc.d.Authz()
		if authzSvc == nil {
			apierr.NotFound(w, "Project")
			return
		}
		// SECURITY-GATE: CheckAccess — verify read access to the project
		if decision := authzSvc.CheckAccess(ctx, identity, authz.ProjectResource(project), authzkernel.ActionRead); !decision.Allowed {
			if scoped, ok := identity.(*principal.ScopedUserIdentity); ok && scoped != nil {
				if b := scoped.Boundary(); b.Kind == principal.BoundaryKindProject && b.ProjectID == project.ID && !scoped.HasScope("project:read") {
					apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden,
						"Missing required scope: project:read", nil)
					return
				}
			}
			apierr.NotFound(w, "Project")
			return
		}
	}

	kind, _, hasDot := strings.Cut(presetID, ".")
	var compiled any
	var cErr *TriggerPresetCompileErrorView
	unknownPresetErr := func() *TriggerPresetCompileErrorView {
		return &TriggerPresetCompileErrorView{
			Message: "preset validation failed",
			Fields: []TriggerPresetFieldErrorView{{
				Field:   "preset",
				Code:    "unknown_preset",
				Message: "unknown trigger preset",
			}},
		}
	}
	if hasDot {
		policy, hasPolicy := trigger.LookupSourceKind(kind)
		if !hasPolicy || !svc.d.SourceKindPolicyEnabled(ctx, policy) {
			cErr = unknownPresetErr()
		} else {
			var found bool
			var resolveErr error
			compiled, cErr, found, resolveErr = svc.d.CompileTriggerPreset(ctx, kind, projectID, presetID, req.Fields)
			if resolveErr != nil {
				// Never log field values.
				slog.WarnContext(ctx, "trigger preset field resolution failed",
					"source_kind", kind, "preset", presetID, "project_id", projectID, "error", resolveErr)
				apierr.WriteErrorFromErr(w, resolveErr, "")
				return
			}
			if !found {
				cErr = unknownPresetErr()
			}
		}
	} else {
		cErr = unknownPresetErr()
	}
	if cErr != nil {
		apierr.ValidationError(w, cErr.Message, map[string]any{
			"fields": cErr.Fields,
		})
		return
	}

	apierr.WriteJSON(w, http.StatusOK, compiled)
}

func isValidTriggerPresetSourceIdent(s string) bool {
	if len(s) == 0 || len(s) > maxTriggerPresetSourceBytes {
		return false
	}
	if s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}
