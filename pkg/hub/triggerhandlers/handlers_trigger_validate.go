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
	"errors"
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
)

// ValidateTriggerMatchRequest is the request body for
// POST /api/v1/projects/{projectId}/triggers/validate (ptone/scion#11604).
type ValidateTriggerMatchRequest struct {
	Match              *TriggerMatchSpec `json:"match,omitempty"`
	SourceKind         string            `json:"sourceKind,omitempty"`
	MaxEventAgeSeconds *int              `json:"maxEventAgeSeconds,omitempty"`
}

// ValidateTriggerMatchResponse is the closed-shape, content-free 200 OK body
// for POST /api/v1/projects/{projectId}/triggers/validate.
type ValidateTriggerMatchResponse struct {
	Valid     bool                 `json:"valid"`
	RuleCount int                  `json:"ruleCount"`
	Warnings  []TriggerLintWarning `json:"warnings,omitempty"`
}

// ValidateTriggerMatch handles POST /api/v1/projects/{projectId}/triggers/validate.
//
// Security invariant (dry-run side-effect-free):
//   - Requires trigger.read on the project (enforced by HandleTriggers).
//   - Request body is capped by MaxTriggerRequestBodyBytes.
//   - Shares the dry-run rate limiter with simulate
//     (AllowTriggerSimulate: 1 request per 250ms per (project, principal)
//     plus a 10-request per-project fixed-window ceiling per replica).
//   - Zero side effects: never writes to the store, never creates proposals,
//     decision cards, or triggers, never emits audit records, never invalidates
//     or populates the runtime compile cache (CELDialect.Compile bypasses the
//     LRU cache; System One validation is pure spec/declared-field checking),
//     and never performs DialectFor/instance lookups, authority/D1/D2 checks,
//     or provider I/O.
//   - Error responses never echo submitted input bytes.
//   - Calls ValidateTriggerMatchSubmissionOnly verbatim so dry-run and
//     proposal submission cannot drift.
func (svc Service) ValidateTriggerMatch(w http.ResponseWriter, r *http.Request, projectID string) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}

	if !svc.allowTriggerSimulate(r.Context(), projectID) {
		w.Header().Set("Retry-After", "1")
		apierr.WriteError(w, http.StatusTooManyRequests, apierr.ErrCodeRateLimited,
			"trigger validate rate limit exceeded (1 request per 250ms per caller, 10 per 250ms per project)", nil)
		return
	}

	var req ValidateTriggerMatchRequest
	r.Body = http.MaxBytesReader(w, r.Body, MaxTriggerRequestBodyBytes)
	if err := apierr.ReadJSON(r, &req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			apierr.WriteError(w, http.StatusRequestEntityTooLarge, apierr.ErrCodeInvalidRequest, "request body exceeds maximum size", nil)
			return
		}
		apierr.ValidationError(w, "invalid JSON request body", nil)
		return
	}

	sourceKind := strings.TrimSpace(req.SourceKind)
	if sourceKind != "" {
		sourcePolicy, ok := trigger.LookupSourceKind(sourceKind)
		if !ok || !sourcePolicy.AuthoringSupported {
			UnsupportedTriggerSourceKindError(w, sourceKind)
			return
		}
	}

	if req.MaxEventAgeSeconds != nil {
		if err := ValidateTriggerMaxEventAge(*req.MaxEventAgeSeconds); err != nil {
			apierr.ValidationError(w, err.Error(), map[string]any{"field": "maxEventAgeSeconds"})
			return
		}
	}

	defaultType := DefaultMatchTypeForSourceKind(sourceKind)
	if sourceKind == "" {
		defaultType = DefaultWebhookMatchType
	}
	ruleCount, ok := svc.ValidateTriggerMatchSubmissionOnly(w, r.Context(), req.Match, sourceKind, defaultType)
	if !ok {
		return
	}

	var warnings []TriggerLintWarning
	if sourceKind != "" {
		var resolvedTypes []string
		if req.Match != nil && len(req.Match.Types) > 0 {
			resolvedTypes = req.Match.Types
		} else if trimmedDefault := strings.TrimSpace(defaultType); trimmedDefault != "" {
			resolvedTypes = []string{trimmedDefault}
		}
		warnings = svc.d.TriggerSourceAuthoringWarnings(sourceKind, resolvedTypes)
	}

	apierr.WriteJSON(w, http.StatusOK, ValidateTriggerMatchResponse{
		Valid:     true,
		RuleCount: ruleCount,
		Warnings:  warnings,
	})
}
