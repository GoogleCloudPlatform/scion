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
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/google/uuid"
)

const (
	maxAppHandlerBodyBytes = agentcontrol.MaxExecArgvBytes + 4*1024

	// AppCredentialKindSelfTest identifies an ephemeral owner-initiated
	// deterministic handler self-test request (ptone/scion#12748).
	AppCredentialKindSelfTest = "self_test"

	// AppSelfTestViewerPrefix prefixes synthetic ViewerID values for owner
	// self-test requests so they never match real human viewers or viewer history.
	AppSelfTestViewerPrefix = "self-test:"
)

var (
	appSelfTestWaitGrace    = 15 * time.Second
	appSelfTestPollInterval = 100 * time.Millisecond
)

// IsAppSelfTestViewer reports whether viewerID belongs to an ephemeral owner
// self-test request rather than a human viewer.
func IsAppSelfTestViewer(viewerID string) bool {
	return strings.HasPrefix(viewerID, AppSelfTestViewerPrefix)
}

type appSelfTestError struct {
	code       string
	detail     string
	recordedAt time.Time
}

const appSelfTestErrorMaxAge = time.Duration(MaxAppHandlerTimeoutS)*time.Second + 30*time.Second

func (s *Service) recordAppSelfTestError(requestID, code, detail string) {
	now := time.Now().UTC()
	s.appSelfTestMu.Lock()
	defer s.appSelfTestMu.Unlock()
	if s.appSelfTestErrors == nil {
		s.appSelfTestErrors = make(map[string]appSelfTestError)
	}
	cutoff := now.Add(-appSelfTestErrorMaxAge)
	for id, entry := range s.appSelfTestErrors {
		if entry.recordedAt.Before(cutoff) {
			delete(s.appSelfTestErrors, id)
		}
	}
	s.appSelfTestErrors[requestID] = appSelfTestError{code: code, detail: detail, recordedAt: now}
}

func (s *Service) consumeAppSelfTestError(requestID string) (appSelfTestError, bool) {
	s.appSelfTestMu.Lock()
	defer s.appSelfTestMu.Unlock()
	if s.appSelfTestErrors == nil {
		return appSelfTestError{}, false
	}
	e, ok := s.appSelfTestErrors[requestID]
	delete(s.appSelfTestErrors, requestID)
	return e, ok
}

func (s *Service) clearAppSelfTestError(requestID string) {
	s.appSelfTestMu.Lock()
	defer s.appSelfTestMu.Unlock()
	delete(s.appSelfTestErrors, requestID)
}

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

type appHandlerTestResponse struct {
	RequestID  string          `json:"requestId"`
	ArtifactID string          `json:"artifactId"`
	Seq        int             `json:"seq"`
	Action     string          `json:"action"`
	ArgvDigest string          `json:"argvDigest"`
	State      string          `json:"state"`
	Result     json.RawMessage `json:"result,omitempty"`
	Error      string          `json:"error,omitempty"`
	Detail     string          `json:"detail,omitempty"`
	DurationMS int64           `json:"durationMs"`
}

func (s *Service) handleAppTestHandler(w http.ResponseWriter, r *http.Request, id, kind, ref, homeScope string) {
	ctx := r.Context()
	b, a, ok := s.authorizeAppHandlerOwner(w, r, id, kind, ref, homeScope)
	if !ok {
		return
	}

	raw, ok := readBoundedBody(w, r, maxAppReqBodyBytes)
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
		case "action", "input":
		default:
			writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("unknown field %q", k))
			return
		}
	}

	actionName, ok := obj["action"].(string)
	if !ok || actionName == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "action is required")
		return
	}

	inputObj := map[string]any{}
	if rawInput, exists := obj["input"]; exists && rawInput != nil {
		m, ok := rawInput.(map[string]any)
		if !ok {
			writeError(w, http.StatusBadRequest, "bad_request", "input must be a JSON object")
			return
		}
		inputObj = m
	}

	if a.CurrentSeq <= 0 {
		writeError(w, http.StatusConflict, "app_disabled", "artifact has no ready app version")
		return
	}
	appVer, err := b.store.GetAppVersion(ctx, a.ID, a.CurrentSeq)
	if errors.Is(err, ErrNotFound) || (err == nil && (appVer.DisabledAt != nil || appVer.OwnerAgentID != ref || appVer.ProjectID != a.ScopeRef)) {
		writeError(w, http.StatusConflict, "app_disabled", "artifact has no enabled interactive app version")
		return
	}
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: handler test get app version failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read app version")
		return
	}

	contract, err := appVer.ParseContract()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "stored app contract is invalid")
		return
	}
	action, ok := contract.ActionByName(actionName)
	if !ok {
		writeError(w, http.StatusBadRequest, "unknown_action", fmt.Sprintf("action %q is not declared in this app version", actionName))
		return
	}
	canonicalInput, _, err := ValidateAppPayloadMap(inputObj, action.Input)
	if err != nil {
		if errors.Is(err, ErrAppPayloadTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "action input exceeds size limit")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}

	execHandler, herr := b.store.ResolveAppHandler(ctx, a.ID, actionName)
	if errors.Is(herr, ErrNotFound) {
		writeError(w, http.StatusNotFound, "handler_not_found", fmt.Sprintf("no deterministic handler registered for action %q", actionName))
		return
	}
	if herr != nil {
		slog.ErrorContext(ctx, "artifacts: handler test resolve handler failed", "error", herr)
		writeError(w, http.StatusInternalServerError, "internal", "could not resolve app handler")
		return
	}
	if execHandler.OwnerAgentID != ref || execHandler.ProjectID != a.ScopeRef {
		writeError(w, http.StatusConflict, "app_disabled", "app handler ownership is invalid")
		return
	}

	if checker, ok := s.appHost.(AppExecAdmissionChecker); ok {
		if eerr := checker.CheckExecTargetReady(ctx, a.ScopeRef, ref); eerr != nil {
			if errors.Is(eerr, ErrAppAgentTemporarilyUnavailable) {
				writeError(w, http.StatusServiceUnavailable, "agent_temporarily_unavailable", "owning agent is not ready for deterministic handler execution")
				return
			}
			slog.ErrorContext(ctx, "artifacts: handler test exec target check failed", "error", eerr)
			writeError(w, http.StatusInternalServerError, "internal", "could not verify exec handler target")
			return
		}
	}

	selfViewerID := AppSelfTestViewerPrefix + ref
	snap := AppAuthoritySnapshot{
		PrincipalKind:  PrincipalKindAgent,
		PrincipalID:    ref,
		CredentialKind: AppCredentialKindSelfTest,
		ProjectID:      a.ScopeRef,
	}
	snapBytes, err := json.Marshal(snap)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not encode self-test authority snapshot")
		return
	}

	opID := uuid.NewString()
	intentDigest := ComputeAppIntentDigest(appVer.VersionID, appVer.OwnerAgentID, appVer.ManifestDigest, actionName, canonicalInput)
	startedAt := time.Now().UTC()

	admitted, _, err := b.store.AdmitAppRequest(ctx, AdmitAppRequestInput{
		ArtifactID:        a.ID,
		VersionID:         appVer.VersionID,
		Seq:               appVer.Seq,
		ProjectID:         a.ScopeRef,
		ViewerID:          selfViewerID,
		TargetAgentID:     ref,
		ManifestDigest:    appVer.ManifestDigest,
		AuthoritySnapshot: string(snapBytes),
		OperationID:       opID,
		IntentDigest:      intentDigest,
		Action:            actionName,
		InputJSON:         canonicalInput,
		Now:               startedAt,
	})
	switch {
	case errors.Is(err, ErrNotFound):
		writeNotFound(w)
		return
	case errors.Is(err, ErrAppVersionStale):
		writeError(w, http.StatusConflict, "stale_version", "a newer version of this artifact has been published")
		return
	case errors.Is(err, ErrAppVersionDisabled):
		writeError(w, http.StatusConflict, "app_disabled", "app version is disabled")
		return
	case errors.Is(err, ErrAppQuotaExceeded):
		writeError(w, http.StatusTooManyRequests, "quota_exceeded", "too many concurrent self-test requests for this artifact")
		return
	case err != nil:
		slog.ErrorContext(ctx, "artifacts: handler test admit request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not start handler self-test")
		return
	}

	// Always clean up the ephemeral self-test request row and any captured
	// response validation error so self-tests leave zero DB/history/quota residue.
	defer func() {
		s.clearAppSelfTestError(admitted.ID)
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = b.store.DeleteSelfTestAppRequest(cleanupCtx, a.ID, admitted.ID, selfViewerID)
	}()

	if s.appWaits == nil {
		s.appWaits = newAppWaitTracker()
	}
	release, wakeCh, acquired := s.appWaits.acquire(selfViewerID, admitted.ID)
	if acquired {
		defer release()
	}

	s.appHost.NotifyAppRequestAdmitted(ref)

	timeoutS := execHandler.TimeoutS
	if timeoutS <= 0 {
		timeoutS = DefaultAppHandlerTimeoutS
	}
	waitTimeout := time.Duration(timeoutS)*time.Second + appSelfTestWaitGrace
	timer := time.NewTimer(waitTimeout)
	defer timer.Stop()
	ticker := time.NewTicker(appSelfTestPollInterval)
	defer ticker.Stop()

	buildResponse := func(cur *AppRequest) appHandlerTestResponse {
		resp := appHandlerTestResponse{
			RequestID:  cur.ID,
			ArtifactID: a.ID,
			Seq:        cur.Seq,
			Action:     cur.Action,
			ArgvDigest: execHandler.ArgvDigest,
			State:      cur.State,
			Error:      cur.ErrorCode,
			DurationMS: time.Since(startedAt).Milliseconds(),
		}
		if cur.State == AppRequestStateCompleted && cur.ResultJSON != "" {
			resp.Result = json.RawMessage(cur.ResultJSON)
		}
		if cur.State != AppRequestStateCompleted {
			if stErr, ok := s.consumeAppSelfTestError(cur.ID); ok {
				resp.Error = stErr.code
				resp.Detail = stErr.detail
			} else if cur.ErrorCode == AppErrorCannotAnswer {
				resp.Detail = "handler exited without submitting a valid response or returned cannot_answer"
			}
		}
		return resp
	}

	for {
		cur, gerr := b.store.GetAppRequest(ctx, a.ID, admitted.ID)
		if gerr != nil {
			if ctx.Err() != nil {
				return
			}
			slog.ErrorContext(ctx, "artifacts: handler test poll request failed", "error", gerr)
			writeError(w, http.StatusInternalServerError, "internal", "could not read self-test request status")
			return
		}
		if IsTerminalAppRequestState(cur.State) {
			writeJSON(w, http.StatusOK, buildResponse(cur))
			return
		}

		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			_, _ = b.store.FailOrCancelAppRequest(ctx, admitted.ID, 0, AppRequestStateExpired, AppErrorExpired, time.Now().UTC())
			resp := appHandlerTestResponse{
				RequestID:  admitted.ID,
				ArtifactID: a.ID,
				Seq:        appVer.Seq,
				Action:     actionName,
				ArgvDigest: execHandler.ArgvDigest,
				State:      AppRequestStateExpired,
				Error:      AppErrorExpired,
				Detail:     "handler did not complete before timeout",
				DurationMS: time.Since(startedAt).Milliseconds(),
			}
			if stErr, ok := s.consumeAppSelfTestError(admitted.ID); ok {
				resp.Error = stErr.code
				resp.Detail = stErr.detail
			}
			writeJSON(w, http.StatusOK, resp)
			return
		case <-wakeCh:
		case <-ticker.C:
		}
	}
}
