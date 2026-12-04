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
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
)

const (
	maxTriggerPresetCompileBodyBytes = 64 * 1024
	maxTriggerPresetSourceBytes      = 32
)

type compileTriggerPresetRequest struct {
	Preset string         `json:"preset"`
	Fields map[string]any `json:"fields,omitempty"`
}

// handleListTriggerPresets handles GET /api/v1/trigger-presets?source=<kind> (§9.2).
//
// Both trigger-presets routes are classified RouteAuthenticated behind
// requireGitHubTriggers (404 while hub.github_triggers is off): listing static
// preset field schemas and compiling form inputs into CEL + suggested actions
// read no tenant records and mutate no server state, so any authenticated user
// or agent identity may call them.
func (s *Server) handleListTriggerPresets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	sourceKind := strings.TrimSpace(r.URL.Query().Get("source"))
	if sourceKind != "" && !isValidTriggerPresetSourceIdent(sourceKind) {
		ValidationError(w, "invalid source query parameter", nil)
		return
	}

	ctx := r.Context()
	presets := make([]source.Preset, 0)
	if sourceKind != "" {
		if policy, hasPolicy := trigger.LookupSourceKind(sourceKind); hasPolicy && s.sourceKindPolicyEnabled(ctx, policy) {
			if reg, ok := LookupTriggerSourceHub(sourceKind); ok && reg.Presets != nil && reg.Presets.Catalog != nil {
				presets = append(presets, reg.Presets.Catalog.List()...)
			}
		}
	} else {
		for _, kind := range registeredTriggerSourcePresetKinds() {
			if policy, hasPolicy := trigger.LookupSourceKind(kind); !hasPolicy || !s.sourceKindPolicyEnabled(ctx, policy) {
				continue
			}
			if reg, ok := LookupTriggerSourceHub(kind); ok && reg.Presets != nil && reg.Presets.Catalog != nil {
				presets = append(presets, reg.Presets.Catalog.List()...)
			}
		}
	}
	writeJSON(w, http.StatusOK, presets)
}

// handleCompileTriggerPreset handles POST /api/v1/trigger-presets/compile (§9.2).
func (s *Server) handleCompileTriggerPreset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	if r.Body == nil {
		ValidationError(w, "request body is required", nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxTriggerPresetCompileBodyBytes)

	var req compileTriggerPresetRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeError(w, http.StatusRequestEntityTooLarge, ErrCodeInvalidRequest, "request body exceeds 64 KiB limit", nil)
			return
		}
		ValidationError(w, "invalid JSON request body", nil)
		return
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeError(w, http.StatusRequestEntityTooLarge, ErrCodeInvalidRequest, "request body exceeds 64 KiB limit", nil)
			return
		}
		ValidationError(w, "invalid JSON request body", nil)
		return
	}

	presetID := strings.TrimSpace(req.Preset)
	if presetID == "" {
		ValidationError(w, "preset validation failed", map[string]any{
			"fields": []TriggerPresetFieldError{{
				Field:   "preset",
				Code:    "required",
				Message: "preset identifier is required",
			}},
		})
		return
	}

	ctx := r.Context()
	kind, _, hasDot := strings.Cut(presetID, ".")
	var compiled any
	var cErr *TriggerPresetCompileError
	unknownPresetErr := func() *TriggerPresetCompileError {
		return &TriggerPresetCompileError{
			Message: "preset validation failed",
			Fields: []TriggerPresetFieldError{{
				Field:   "preset",
				Code:    "unknown_preset",
				Message: "unknown trigger preset",
			}},
		}
	}
	if hasDot {
		policy, hasPolicy := trigger.LookupSourceKind(kind)
		if !hasPolicy || !s.sourceKindPolicyEnabled(ctx, policy) {
			cErr = unknownPresetErr()
		} else if reg, ok := LookupTriggerSourceHub(kind); ok && reg.Presets != nil && reg.Presets.Compile != nil {
			compiled, cErr = reg.Presets.Compile(presetID, req.Fields)
		} else {
			cErr = unknownPresetErr()
		}
	} else {
		cErr = unknownPresetErr()
	}
	if cErr != nil {
		ValidationError(w, cErr.Message, map[string]any{
			"fields": cErr.Fields,
		})
		return
	}

	writeJSON(w, http.StatusOK, compiled)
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
