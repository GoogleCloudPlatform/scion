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

package artifacts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
)

const maxAppHandlerBodyBytes = agentcontrol.MaxExecArgvBytes + 4*1024

// AppExecAdmissionChecker is optionally implemented by AppHost so request
// admission can verify that the owning agent's Conduit session supports
// deterministic exec routing (RouteExecStart, RouteExecStatus,
// FeatureExecContextV1, FeatureExecWorkdir, non-shell container) before
// admitting a handled action.
type AppExecAdmissionChecker interface {
	CheckExecTargetReady(ctx context.Context, projectID, ownerAgentID string) error
}

// appHandlerSummary is the safe DTO returned by PUT and GET /app/handlers.
// It intentionally omits raw argv (only exposing argvDigest).
type appHandlerSummary struct {
	Action     string `json:"action"`
	ArgvDigest string `json:"argvDigest"`
	Workdir    string `json:"workdir"`
	TimeoutS   int    `json:"timeoutS"`
	UpdatedAt  string `json:"updatedAt"`
}

type appHandlersListResponse struct {
	Handlers []appHandlerSummary `json:"handlers"`
}

type appHandlerDeleteResponse struct {
	Deleted bool   `json:"deleted"`
	Action  string `json:"action"`
}

func toAppHandlerSummary(h *AppHandler) appHandlerSummary {
	return appHandlerSummary{
		Action:     h.Action,
		ArgvDigest: h.ArgvDigest,
		Workdir:    h.Workdir,
		TimeoutS:   h.TimeoutS,
		UpdatedAt:  h.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

func (s *Service) authorizeAppHandlerOwner(w http.ResponseWriter, r *http.Request, id, kind, ref, homeScope string) (backend, *Artifact, bool) {
	if kind != PrincipalKindAgent {
		writeError(w, http.StatusForbidden, "forbidden", "only the owning agent may manage app handlers")
		return backend{}, nil, false
	}
	b, a, ok := s.authorizeAppOwnerAgent(w, r, id, ref, homeScope)
	if !ok {
		return backend{}, nil, false
	}
	if !s.host.Authorize(r.Context(), a.ScopeRef, PermissionAppPublish) {
		writeError(w, http.StatusForbidden, "forbidden", "missing project:artifact:app:publish scope")
		return backend{}, nil, false
	}
	return b, a, true
}

func (s *Service) auditAppHandler(ctx context.Context, agentID, artifactID, action, argvDigest string, timeoutS int, disposition string) {
	log := s.decisionLogger()
	// Content-free audit: never log raw argv.
	log.InfoContext(ctx, "artifact_app_handler_audit",
		"principal", agentID,
		"artifact_id", artifactID,
		"action", action,
		"argv_digest", argvDigest,
		"timeout_s", timeoutS,
		"disposition", disposition,
	)
}

func (s *Service) handleAppUpsertHandler(w http.ResponseWriter, r *http.Request, id, kind, ref, homeScope string) {
	ctx := r.Context()
	b, a, ok := s.authorizeAppHandlerOwner(w, r, id, kind, ref, homeScope)
	if !ok {
		return
	}

	raw, ok := readBoundedBody(w, r, maxAppHandlerBodyBytes)
	if !ok {
		return
	}
	obj, err := decodeStrictJSONObject(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid request body")
		return
	}
	for k := range obj {
		switch k {
		case "action", "argv", "workdir", "timeoutS":
		default:
			writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("unknown field %q", k))
			return
		}
	}

	action, ok := obj["action"].(string)
	if !ok || action == "" || (action != AppHandlerWildcardAction && !appIdentifierPattern.MatchString(action)) {
		writeError(w, http.StatusBadRequest, "bad_request", "action must be a valid action identifier or '*'")
		return
	}

	rawArgv, ok := obj["argv"].([]any)
	if !ok || len(rawArgv) == 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "argv must be a non-empty array of strings")
		return
	}
	argv := make([]string, len(rawArgv))
	for i, item := range rawArgv {
		sv, ok := item.(string)
		if !ok {
			writeError(w, http.StatusBadRequest, "bad_request", "argv elements must be strings")
			return
		}
		argv[i] = sv
	}
	if err := agentcontrol.ValidateExecArgv(argv); err != nil {
		// Never echo raw argv in error responses.
		writeError(w, http.StatusBadRequest, "bad_request", "argv failed validation")
		return
	}

	workdir := DefaultAppHandlerWorkdir
	if rawWorkdir, exists := obj["workdir"]; exists && rawWorkdir != nil {
		wd, ok := rawWorkdir.(string)
		if !ok {
			writeError(w, http.StatusBadRequest, "bad_request", "workdir must be a string")
			return
		}
		if wd != "" {
			workdir = wd
		}
	}
	if err := agentcontrol.ValidateExecWorkdir(workdir); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "workdir must be '~' or an absolute path")
		return
	}

	timeoutS := DefaultAppHandlerTimeoutS
	if rawTimeout, exists := obj["timeoutS"]; exists && rawTimeout != nil {
		num, ok := rawTimeout.(json.Number)
		if !ok {
			writeError(w, http.StatusBadRequest, "bad_request", "timeoutS must be an integer")
			return
		}
		n, err := num.Int64()
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "timeoutS must be an integer")
			return
		}
		if n != 0 {
			if n < MinAppHandlerTimeoutS || n > MaxAppHandlerTimeoutS {
				writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("timeoutS must be between %d and %d", MinAppHandlerTimeoutS, MaxAppHandlerTimeoutS))
				return
			}
			timeoutS = int(n)
		}
	}

	argvDigest := agentcontrol.ExecArgvDigest(argv)
	h, err := b.store.UpsertAppHandler(ctx, UpsertAppHandlerInput{
		ArtifactID:   a.ID,
		Action:       action,
		OwnerAgentID: ref,
		ProjectID:    a.ScopeRef,
		Argv:         argv,
		ArgvDigest:   argvDigest,
		Workdir:      workdir,
		TimeoutS:     timeoutS,
		Now:          time.Now().UTC(),
	})
	switch {
	case errors.Is(err, ErrNotFound):
		writeNotFound(w)
		return
	case errors.Is(err, ErrAppVersionDisabled):
		writeError(w, http.StatusConflict, "app_disabled", "artifact has no enabled interactive app version")
		return
	case errors.Is(err, ErrAppUnknownAction):
		writeError(w, http.StatusBadRequest, "unknown_action", "action is not declared in the current app version")
		return
	case errors.Is(err, ErrAppHandlerCapExceeded):
		writeError(w, http.StatusConflict, "handler_limit_exceeded", fmt.Sprintf("at most %d handlers may be registered per artifact", MaxAppHandlersPerArtifact))
		return
	case err != nil:
		slog.ErrorContext(ctx, "artifacts: upsert app handler failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not register app handler")
		return
	}

	s.auditAppHandler(ctx, ref, a.ID, h.Action, h.ArgvDigest, h.TimeoutS, "set")
	writeJSON(w, http.StatusOK, toAppHandlerSummary(h))
}

func (s *Service) handleAppListHandlers(w http.ResponseWriter, r *http.Request, id, kind, ref, homeScope string) {
	ctx := r.Context()
	b, a, ok := s.authorizeAppHandlerOwner(w, r, id, kind, ref, homeScope)
	if !ok {
		return
	}

	handlers, err := b.store.ListAppHandlers(ctx, a.ID)
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: list app handlers failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not list app handlers")
		return
	}
	out := make([]appHandlerSummary, 0, len(handlers))
	for i := range handlers {
		out = append(out, toAppHandlerSummary(&handlers[i]))
	}
	writeJSON(w, http.StatusOK, appHandlersListResponse{Handlers: out})
}

func (s *Service) handleAppDeleteHandler(w http.ResponseWriter, r *http.Request, id, action, kind, ref, homeScope string) {
	ctx := r.Context()
	b, a, ok := s.authorizeAppHandlerOwner(w, r, id, kind, ref, homeScope)
	if !ok {
		return
	}
	if action == "" || (action != AppHandlerWildcardAction && !appIdentifierPattern.MatchString(action)) {
		writeError(w, http.StatusBadRequest, "bad_request", "action must be a valid action identifier or '*'")
		return
	}

	deleted, err := b.store.DeleteAppHandler(ctx, a.ID, action)
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: delete app handler failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not delete app handler")
		return
	}
	if !deleted {
		writeNotFound(w)
		return
	}
	s.auditAppHandler(ctx, ref, a.ID, action, "", 0, "deleted")
	writeJSON(w, http.StatusOK, appHandlerDeleteResponse{Deleted: true, Action: action})
}
