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

package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

const (
	streamBackoffInitial                = 250 * time.Millisecond
	streamBackoffMax                    = 10 * time.Second
	maxConsecutiveExperimentCheckErrors = 3
)

type rawJSONRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type eventsStreamParams struct {
	Name        string         `json:"name"`
	Arguments   map[string]any `json:"arguments,omitempty"`
	Cursor      *string        `json:"cursor,omitempty"`
	MaxAgeMs    *int64         `json:"maxAgeMs,omitempty"`
	HeartbeatMs int64          `json:"heartbeatMs,omitempty"`
}

// dispatchMCP sits behind frontDoor and routes POST requests with
// method == "events/stream" to the HTTP/SSE events stream handler while
// passing all other MCP traffic to go-sdk's StreamableHTTPHandler.
//
// Why HTTP/SSE-level inside pkg/mcpserver: go-sdk v1.8.0's ServerSession
// cannot send custom notification method names (notifications/events/*).
// Routing inside frontDoor preserves the exact same shutdown refusal,
// experiment check, Origin allowlist, credential validation, principal
// resolution, and audit logging.
func (s *Server) dispatchMCP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Body == nil {
			next.ServeHTTP(w, r)
			return
		}

		body, err := io.ReadAll(io.LimitReader(r.Body, MaxRequestBodyBytes+1))
		if err != nil {
			auth, _ := requestAuthFromContext(r.Context())
			s.auditEventCall(nil, auth, "", "", "read_error", http.StatusBadRequest, 0)
			writeJSONRPCErrorResponse(w, http.StatusBadRequest, nil, newJSONRPCError(jsonrpc.CodeParseError, "failed to read request body", nil))
			return
		}
		if int64(len(body)) > MaxRequestBodyBytes {
			auth, _ := requestAuthFromContext(r.Context())
			s.auditEventCall(nil, auth, "", "", "payload_too_large", http.StatusRequestEntityTooLarge, 0)
			writeJSONRPCErrorResponse(w, http.StatusRequestEntityTooLarge, nil, newJSONRPCError(jsonrpc.CodeInvalidRequest, "request body exceeds maximum allowed size", nil))
			return
		}

		trimmedBody := bytes.TrimSpace(body)
		if len(trimmedBody) > 0 {
			if trimmedBody[0] == '[' {
				var rawBatch []json.RawMessage
				if err := json.Unmarshal(trimmedBody, &rawBatch); err != nil {
					auth, _ := requestAuthFromContext(r.Context())
					s.auditEventCall(nil, auth, "", "", "parse_error", http.StatusBadRequest, 0)
					writeJSONRPCErrorResponse(w, http.StatusBadRequest, nil, newJSONRPCError(jsonrpc.CodeParseError, "invalid JSON-RPC batch body", nil))
					return
				}
				for _, rawItem := range rawBatch {
					item, hasCaseDup, decErr := decodeRawJSONRPC(rawItem)
					if decErr != nil {
						auth, _ := requestAuthFromContext(r.Context())
						s.auditEventCall(nil, auth, "", "", "parse_error", http.StatusBadRequest, 0)
						writeJSONRPCErrorResponse(w, http.StatusBadRequest, nil, newJSONRPCError(jsonrpc.CodeParseError, "invalid JSON-RPC batch element", nil))
						return
					}
					if hasCaseDup {
						auth, _ := requestAuthFromContext(r.Context())
						s.auditEventCall(nil, auth, item.Method, "", "invalid_request", http.StatusBadRequest, 0)
						writeJSONRPCErrorResponse(w, http.StatusBadRequest, item.ID, newJSONRPCError(jsonrpc.CodeInvalidRequest, "ambiguous case-variant JSON-RPC keys are not allowed", nil))
						return
					}
					if strings.HasPrefix(item.Method, "events/") {
						auth, _ := requestAuthFromContext(r.Context())
						s.auditEventCall(nil, auth, item.Method, "", "invalid_request", http.StatusBadRequest, 0)
						writeJSONRPCErrorResponse(w, http.StatusBadRequest, item.ID, newJSONRPCError(jsonrpc.CodeInvalidRequest, "JSON-RPC batch requests are not supported for events/* methods", nil))
						return
					}
					if auth, ok := requestAuthFromContext(r.Context()); ok {
						if missingScope := s.missingOAuthScopeForRPC(r.Context(), auth, item); missingScope != "" {
							w.Header().Set("WWW-Authenticate", s.buildWWWAuthenticate(r.Context(), auth.Credential, "insufficient_scope", missingScope))
							writeJSONError(w, http.StatusForbidden, "insufficient_scope", fmt.Sprintf("OAuth access token lacks required scope %s", missingScope))
							return
						}
					}
				}
			} else {
				rpcReq, hasCaseDup, decErr := decodeRawJSONRPC(trimmedBody)
				if decErr != nil {
					auth, _ := requestAuthFromContext(r.Context())
					s.auditEventCall(nil, auth, "", "", "parse_error", http.StatusBadRequest, 0)
					writeJSONRPCErrorResponse(w, http.StatusBadRequest, nil, newJSONRPCError(jsonrpc.CodeParseError, "invalid JSON-RPC request body", nil))
					return
				}
				if hasCaseDup {
					auth, _ := requestAuthFromContext(r.Context())
					s.auditEventCall(nil, auth, rpcReq.Method, "", "invalid_request", http.StatusBadRequest, 0)
					writeJSONRPCErrorResponse(w, http.StatusBadRequest, rpcReq.ID, newJSONRPCError(jsonrpc.CodeInvalidRequest, "ambiguous case-variant JSON-RPC keys are not allowed", nil))
					return
				}
				if auth, ok := requestAuthFromContext(r.Context()); ok {
					if missingScope := s.missingOAuthScopeForRPC(r.Context(), auth, rpcReq); missingScope != "" {
						w.Header().Set("WWW-Authenticate", s.buildWWWAuthenticate(r.Context(), auth.Credential, "insufficient_scope", missingScope))
						writeJSONError(w, http.StatusForbidden, "insufficient_scope", fmt.Sprintf("OAuth access token lacks required scope %s", missingScope))
						return
					}
				}
				if strings.HasPrefix(rpcReq.Method, "events/") {
					if !s.validateEventsRoutingHeaders(w, r, rpcReq) {
						return
					}
					if rpcReq.Method == "events/stream" {
						s.handleEventsStream(w, r, rpcReq)
						return
					}
				}
			}
		}

		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r)
	})
}

// decodeRawJSONRPC decodes a single JSON-RPC object using exact case-sensitive
// key lookups (matching go-sdk's parser) so case-variant duplicates such as
// {"method":"events/poll","Method":"tools/list"} cannot create a parser
// differential between dispatchMCP and go-sdk (P3 audit L1).
func decodeRawJSONRPC(b []byte) (req rawJSONRPCRequest, hasCaseVariantDup bool, err error) {
	var m map[string]json.RawMessage
	if err = json.Unmarshal(b, &m); err != nil {
		return rawJSONRPCRequest{}, false, err
	}
	for k := range m {
		switch {
		case strings.EqualFold(k, "jsonrpc") && k != "jsonrpc":
			hasCaseVariantDup = true
		case strings.EqualFold(k, "id") && k != "id":
			hasCaseVariantDup = true
		case strings.EqualFold(k, "method") && k != "method":
			hasCaseVariantDup = true
		case strings.EqualFold(k, "params") && k != "params":
			hasCaseVariantDup = true
		}
	}
	if v, ok := m["jsonrpc"]; ok {
		_ = json.Unmarshal(v, &req.JSONRPC)
	}
	if v, ok := m["method"]; ok {
		_ = json.Unmarshal(v, &req.Method)
	}
	req.ID = m["id"]
	req.Params = m["params"]
	return req, hasCaseVariantDup, nil
}

// missingOAuthScopeForRPC returns the required OAuth scope when an OAuth 2.1
// access token demonstrably lacks the scope needed for rpcReq at the HTTP
// transport boundary, enabling a 403 insufficient_scope challenge without
// conflating scope absence with per-resource ACL denials.
func (s *Server) missingOAuthScopeForRPC(ctx context.Context, auth requestAuth, rpcReq rawJSONRPCRequest) string {
	if auth.Principal.CredentialKind != "oauth" || len(auth.Principal.OAuthScopes) == 0 {
		return ""
	}
	scopes := auth.Principal.OAuthScopes
	switch rpcReq.Method {
	case "tools/call":
		var params struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(rpcReq.Params, &params); err != nil {
			return ""
		}
		switch params.Name {
		case "open_app", "open_app_in_panel", "open_app_fullscreen", "scion_apps", "app_select", "find_app":
			if s.artifactsAppsEnabled(ctx, auth.Credential) && !slices.Contains(scopes, oauthScopeArtifactRead) {
				return oauthScopeArtifactRead
			}
		case "app_load", "app_action", "app_recent_checks", "app_wait":
			if s.artifactsAppsEnabled(ctx, auth.Credential) && (!slices.Contains(scopes, oauthScopeArtifactRead) || !slices.Contains(scopes, oauthScopeArtifactInvoke)) {
				return oauthScopeArtifactInteract
			}
		case "send_message":
			if !slices.Contains(scopes, oauthScopeMessaging) {
				return oauthScopeMessaging
			}
		case "list_agents", "list_conversations", "read_messages", "wait_for_messages":
			if !hasAnyOAuthScope(scopes, oauthScopeMessagingRead, oauthScopeMessaging) {
				return oauthScopeMessagingRead
			}
		}
	case "resources/read":
		var params struct {
			URI string `json:"uri"`
		}
		if err := json.Unmarshal(rpcReq.Params, &params); err != nil {
			return ""
		}
		if strings.HasPrefix(params.URI, "scion://conversations/") && !hasAnyOAuthScope(scopes, oauthScopeMessagingRead, oauthScopeMessaging) {
			return oauthScopeMessagingRead
		}
	default:
		if strings.HasPrefix(rpcReq.Method, "events/") && !hasAnyOAuthScope(scopes, oauthScopeMessagingRead, oauthScopeMessaging) {
			return oauthScopeMessagingRead
		}
	}
	return ""
}

func hasAnyOAuthScope(have []string, want ...string) bool {
	for _, w := range want {
		if slices.Contains(have, w) {
			return true
		}
	}
	return false
}

// validateEventsRoutingHeaders enforces SEP-2243 Mcp-Method and Mcp-Name
// routing header consistency on every events/* method. Missing headers are
// accepted leniently; a present header that does not match the request method
// or params.name is rejected with HTTP 400 and JSON-RPC -32020.
func (s *Server) validateEventsRoutingHeaders(w http.ResponseWriter, r *http.Request, rpcReq rawJSONRPCRequest) bool {
	auth, _ := requestAuthFromContext(r.Context())
	if hdrMethod := strings.TrimSpace(r.Header.Get("Mcp-Method")); hdrMethod != "" && hdrMethod != rpcReq.Method {
		s.auditEventCall(nil, auth, rpcReq.Method, "", "header_mismatch", http.StatusBadRequest, 0)
		writeJSONRPCErrorResponse(w, http.StatusBadRequest, rpcReq.ID, newJSONRPCError(codeHeaderMismatch, "Mcp-Method header does not match request method", nil))
		return false
	}
	if hdrName := strings.TrimSpace(r.Header.Get("Mcp-Name")); hdrName != "" {
		var paramName string
		if len(rpcReq.Params) > 0 {
			var pm map[string]json.RawMessage
			if json.Unmarshal(rpcReq.Params, &pm) == nil {
				if rawName, ok := pm["name"]; ok {
					_ = json.Unmarshal(rawName, &paramName)
				}
			}
		}
		if hdrName != strings.TrimSpace(paramName) {
			s.auditEventCall(nil, auth, rpcReq.Method, "", "header_mismatch", http.StatusBadRequest, 0)
			writeJSONRPCErrorResponse(w, http.StatusBadRequest, rpcReq.ID, newJSONRPCError(codeHeaderMismatch, "Mcp-Name header does not match params.name", nil))
			return false
		}
	}
	return true
}

func (s *Server) handleEventsStream(w http.ResponseWriter, r *http.Request, rpcReq rawJSONRPCRequest) {
	start := time.Now()
	auth, ok := requestAuthFromContext(r.Context())
	if !ok {
		writeJSONRPCErrorResponse(w, http.StatusInternalServerError, rpcReq.ID, newJSONRPCError(jsonrpc.CodeInternalError, "missing request authentication context", nil))
		return
	}

	// Per SEP-3415, events/stream is a standard JSON-RPC 2.0 request with a non-null id.
	trimmedID := bytes.TrimSpace(rpcReq.ID)
	if rpcReq.JSONRPC != "2.0" || len(trimmedID) == 0 || bytes.Equal(trimmedID, []byte("null")) {
		s.auditEventCall(nil, auth, "events/stream", "", "invalid_request", http.StatusBadRequest, time.Since(start))
		writeJSONRPCErrorResponse(w, http.StatusOK, rpcReq.ID, newJSONRPCError(jsonrpc.CodeInvalidRequest, "events/stream requires jsonrpc \"2.0\" and a non-null id", nil))
		return
	}

	// Validate SEP-2243 Mcp-Method header when present.
	if hdrMethod := strings.TrimSpace(r.Header.Get("Mcp-Method")); hdrMethod != "" && hdrMethod != "events/stream" {
		s.auditEventCall(nil, auth, "events/stream", "", "header_mismatch", http.StatusBadRequest, time.Since(start))
		writeJSONRPCErrorResponse(w, http.StatusBadRequest, rpcReq.ID, newJSONRPCError(codeHeaderMismatch, "Mcp-Method header does not match request method", nil))
		return
	}

	var params eventsStreamParams
	if len(rpcReq.Params) > 0 {
		if err := json.Unmarshal(rpcReq.Params, &params); err != nil {
			s.auditEventCall(nil, auth, "events/stream", "", "invalid_input", http.StatusBadRequest, time.Since(start))
			writeJSONRPCErrorResponse(w, http.StatusOK, rpcReq.ID, newJSONRPCError(jsonrpc.CodeInvalidParams, "invalid params JSON", nil))
			return
		}
	}

	// Validate SEP-2243 Mcp-Name header when present.
	if hdrName := strings.TrimSpace(r.Header.Get("Mcp-Name")); hdrName != "" && hdrName != strings.TrimSpace(params.Name) {
		s.auditEventCall(nil, auth, "events/stream", "", "header_mismatch", http.StatusBadRequest, time.Since(start))
		writeJSONRPCErrorResponse(w, http.StatusBadRequest, rpcReq.ID, newJSONRPCError(codeHeaderMismatch, "Mcp-Name header does not match params.name", nil))
		return
	}

	eventName, convID, filter, rpcErr := parseEventArgs(params.Name, params.Arguments)
	if rpcErr != nil {
		s.auditEventCall(nil, auth, "events/stream", convID, "invalid_input", http.StatusBadRequest, time.Since(start))
		writeJSONRPCErrorResponse(w, http.StatusOK, rpcReq.ID, rpcErr)
		return
	}

	if params.MaxAgeMs != nil && *params.MaxAgeMs < 0 {
		s.auditEventCall(nil, auth, "events/stream", convID, "invalid_input", http.StatusBadRequest, time.Since(start))
		writeJSONRPCErrorResponse(w, http.StatusOK, rpcReq.ID, newJSONRPCError(jsonrpc.CodeInvalidParams, "maxAgeMs must be non-negative", nil))
		return
	}

	// Enforce max_streams_per_principal via the shared StreamLimiter (§4.5).
	principalKey := auth.Principal.ID
	if principalKey == "" {
		principalKey = auth.Credential.Hash()
	}
	releaseStream, err := s.AcquireStream(principalKey)
	if err != nil {
		s.auditEventCall(nil, auth, "events/stream", convID, "resource_exhausted", http.StatusTooManyRequests, time.Since(start))
		var capErr *jsonrpc.Error
		if !errors.As(err, &capErr) {
			capErr = newJSONRPCError(CodeResourceExhausted, err.Error(), nil)
		}
		writeJSONRPCErrorResponse(w, http.StatusOK, rpcReq.ID, capErr)
		return
	}
	defer releaseStream()

	flusher, ok := w.(http.Flusher)
	if !ok {
		s.auditEventCall(nil, auth, "events/stream", convID, "error", http.StatusInternalServerError, time.Since(start))
		writeJSONRPCErrorResponse(w, http.StatusInternalServerError, rpcReq.ID, newJSONRPCError(jsonrpc.CodeInternalError, "streaming not supported", nil))
		return
	}

	// Derive a stream context cancelled on either client disconnect or server BeginShutdown.
	streamCtx, cancelStream := context.WithCancel(r.Context())
	defer cancelStream()
	stopShutdownWatch := make(chan struct{})
	defer close(stopShutdownWatch)
	go func() {
		select {
		case <-s.shutdownCh:
			cancelStream()
		case <-streamCtx.Done():
		case <-stopShutdownWatch:
		}
	}()

	wait := s.streamWait
	if params.HeartbeatMs > 0 {
		requested := time.Duration(params.HeartbeatMs) * time.Millisecond
		minWait := time.Second
		if s.streamWait < minWait {
			minWait = s.streamWait
		}
		if requested < minWait {
			requested = minWait
		}
		if requested > s.streamWait {
			requested = s.streamWait
		}
		wait = requested
	}

	cursor, curErr := validateMCPCursor(params.Cursor)
	if curErr != nil {
		s.auditEventCall(nil, auth, "events/stream", convID, "invalid_input", http.StatusBadRequest, time.Since(start))
		writeJSONRPCErrorResponse(w, http.StatusOK, rpcReq.ID, curErr)
		return
	}

	var minTime time.Time
	if cursor != "" && params.MaxAgeMs != nil {
		minTime = time.Now().Add(-time.Duration(*params.MaxAgeMs) * time.Millisecond)
	}

	subID := decodeSubID(rpcReq.ID)

	if eventName == EventNameInboxMessageCreated {
		s.serveInboxEventsStream(w, r, rpcReq, auth, streamCtx, flusher, start, wait, cursor, subID)
		return
	}

	// Open the initial upstream Hub connection BEFORE flushing SSE headers so
	// synchronous errors (400 invalid cursor, 401/403, 404) return a JSON-RPC
	// error response immediately per SEP-3415.
	useSSE := true
	var (
		initialStream    *hubclient.WatchStream
		initialPollRes   *hubclient.WatchResult
		initialExpired   bool
		initialTransient error
	)

	openOpts := hubclient.WatchOptions{
		Cursor: cursor,
		Filter: filter,
		Limit:  defaultReadLimit,
		Wait:   wait,
	}
	if cursor == "" {
		openOpts.Start = "head"
	}

	ws, err := s.backend.WatchStream(streamCtx, auth.Credential, convID, openOpts)
	if err != nil {
		switch {
		case errors.Is(err, hubclient.ErrWatchStreamUnsupported):
			useSSE = false
			// Fall back to long-poll: run an immediate poll to validate before opening SSE.
			pollOpts := openOpts
			pollOpts.Immediate = true
			pollOpts.Wait = 0
			pRes, pErr := s.backend.Watch(streamCtx, auth.Credential, convID, pollOpts)
			if pErr != nil {
				switch {
				case isCursorExpiredErr(pErr):
					initialExpired = true
				case isInvalidCursorErr(pErr) || isAuthOrNotFoundHubErr(pErr):
					s.auditEventCall(nil, auth, "events/stream", convID, "error", hubStatusCode(pErr), time.Since(start))
					writeJSONRPCErrorResponse(w, http.StatusOK, rpcReq.ID, mapHubErrorToJSONRPC(pErr))
					return
				default:
					initialTransient = pErr
				}
			} else {
				initialPollRes = pRes
			}
		case isCursorExpiredErr(err):
			initialExpired = true
		case isInvalidCursorErr(err) || isAuthOrNotFoundHubErr(err):
			s.auditEventCall(nil, auth, "events/stream", convID, "error", hubStatusCode(err), time.Since(start))
			writeJSONRPCErrorResponse(w, http.StatusOK, rpcReq.ID, mapHubErrorToJSONRPC(err))
			return
		default:
			initialTransient = err
		}
	} else {
		initialStream = ws
	}

	// Commit SSE response headers.
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	writeSSEJSON := func(v any) error {
		b, mErr := json.Marshal(v)
		if mErr != nil {
			return mErr
		}
		if _, wErr := fmt.Fprintf(w, "data: %s\n\n", b); wErr != nil {
			return wErr
		}
		flusher.Flush()
		return nil
	}

	sendNotification := func(method string, notifParams any) error {
		return writeSSEJSON(map[string]any{
			"jsonrpc": "2.0",
			"method":  method,
			"params":  notifParams,
		})
	}

	sendActive := func(cur string, truncated bool) error {
		var curVal any
		if cur != "" {
			curVal = cur
		}
		return sendNotification("notifications/events/active", map[string]any{
			"cursor":      curVal,
			"truncated":   truncated,
			"heartbeatMs": wait.Milliseconds(),
			"_meta":       map[string]any{SubscriptionIDMetaKey: subID},
		})
	}

	sendHeartbeat := func(cur string) error {
		var curVal any
		if cur != "" {
			curVal = cur
		}
		return sendNotification("notifications/events/heartbeat", map[string]any{
			"cursor": curVal,
			"_meta":  map[string]any{SubscriptionIDMetaKey: subID},
		})
	}

	sendEvent := func(ev hubclient.WatchEvent) error {
		return sendNotification("notifications/events/event", projectEventOccurrence(ev, subID, true))
	}

	sendError := func(code int64, msg string, data map[string]any) error {
		errObj := map[string]any{
			"code":    code,
			"message": msg,
		}
		if len(data) > 0 {
			errObj["data"] = data
		}
		return sendNotification("notifications/events/error", map[string]any{
			"error": errObj,
			"_meta": map[string]any{SubscriptionIDMetaKey: subID},
		})
	}

	sendTerminated := func(code int64, msg, reason, detail string, extraData map[string]any) {
		data := make(map[string]any, len(extraData)+2)
		for k, v := range extraData {
			data[k] = v
		}
		if reason != "" {
			data["reason"] = reason
		}
		if detail != "" {
			data["detail"] = detail
		}
		_ = sendNotification("notifications/events/terminated", map[string]any{
			"reason": reason,
			"error": map[string]any{
				"code":    code,
				"message": msg,
				"data":    data,
			},
			"_meta": map[string]any{SubscriptionIDMetaKey: subID},
		})
	}

	sendFinalResult := func() {
		if len(rpcReq.ID) == 0 {
			return
		}
		_ = writeSSEJSON(map[string]any{
			"jsonrpc": "2.0",
			"id":      json.RawMessage(rpcReq.ID),
			"result": map[string]any{
				"resultType": "complete",
				"_meta":      map[string]any{SubscriptionIDMetaKey: subID},
			},
		})
	}

	resultLabel := "ok"
	finalHubStatus := http.StatusOK
	defer func() {
		s.auditEventCall(nil, auth, "events/stream", convID, resultLabel, finalHubStatus, time.Since(start))
	}()

	var consecutiveExpErrors int
	checkExperimentEnabled := func() bool {
		enabled, expErr := s.backend.ExperimentEnabled(streamCtx, auth.Credential, experiments.MCPServer)
		if expErr != nil {
			if streamCtx.Err() != nil {
				return true
			}
			consecutiveExpErrors++
			s.logger.Warn("MCP experiment re-check failed on active stream", "error", expErr, "consecutive_errors", consecutiveExpErrors)
			if consecutiveExpErrors >= maxConsecutiveExperimentCheckErrors {
				resultLabel = "experiment_check_failed"
				finalHubStatus = http.StatusServiceUnavailable
				sendTerminated(jsonrpc.CodeInternalError, "unable to verify MCP server experiment status", "experiment_check_failed", "experiment status check failed repeatedly", nil)
				sendFinalResult()
				return false
			}
			return true
		}
		consecutiveExpErrors = 0
		if !enabled {
			resultLabel = "experiment_disabled"
			finalHubStatus = http.StatusNotFound
			sendTerminated(codeNotFound, "MCP server experiment is not enabled", "experiment_disabled", "", map[string]any{"kind": "event"})
			sendFinalResult()
			return false
		}
		return true
	}

	var (
		sentActive       bool
		pendingTruncated bool
		backoff          = streamBackoffInitial
	)

	if initialExpired {
		// Per SEP-3415 ("Cursor Lifecycle"): a gap is not an error; reset to
		// head and signal via notifications/events/active with truncated: true.
		cursor = ""
		pendingTruncated = true
	}
	if initialTransient != nil {
		// Per SEP-3415, notifications/events/active must be sent before any
		// notifications/events/error even on a degraded open.
		if !sentActive {
			if err := sendActive(cursor, pendingTruncated); err != nil {
				return
			}
			sentActive = true
			pendingTruncated = false
		}
		if err := sendError(jsonrpc.CodeInternalError, formatHubToolError(initialTransient), map[string]any{"reason": "upstream_error"}); err != nil {
			return
		}
		if !sleepWithContext(streamCtx, backoff) {
			if s.shuttingDown.Load() {
				resultLabel = "shutdown"
				sendFinalResult()
			}
			return
		}
		backoff = nextBackoff(backoff)
	}

	if initialPollRes != nil {
		truncated := initialPollRes.Truncated || pendingTruncated
		pendingTruncated = false
		activeCur := initialPollRes.NextCursor
		if len(initialPollRes.Events) > 0 {
			activeCur = cursor
		}
		filtered := make([]hubclient.WatchEvent, 0, len(initialPollRes.Events))
		for _, ev := range initialPollRes.Events {
			if !minTime.IsZero() && !ev.OccurredAt.IsZero() && ev.OccurredAt.Before(minTime) {
				truncated = true
				continue
			}
			filtered = append(filtered, ev)
		}
		if err := sendActive(activeCur, truncated); err != nil {
			return
		}
		sentActive = true
		for _, ev := range filtered {
			if err := sendEvent(ev); err != nil {
				return
			}
			if ev.Cursor != "" {
				cursor = ev.Cursor
			}
		}
		if initialPollRes.NextCursor != "" {
			cursor = initialPollRes.NextCursor
		}
		minTime = time.Time{}
	}

	for {
		if streamCtx.Err() != nil {
			if s.shuttingDown.Load() {
				resultLabel = "shutdown"
				sendFinalResult()
			}
			return
		}

		if useSSE {
			curStream := initialStream
			initialStream = nil

			if curStream == nil {
				if !checkExperimentEnabled() {
					return
				}
				opts := hubclient.WatchOptions{
					Cursor: cursor,
					Filter: filter,
					Limit:  defaultReadLimit,
					Wait:   wait,
				}
				if cursor == "" {
					opts.Start = "head"
				}
				var openErr error
				curStream, openErr = s.backend.WatchStream(streamCtx, auth.Credential, convID, opts)
				if openErr != nil {
					if streamCtx.Err() != nil {
						if s.shuttingDown.Load() {
							resultLabel = "shutdown"
							sendFinalResult()
						}
						return
					}
					if errors.Is(openErr, hubclient.ErrWatchStreamUnsupported) {
						if !checkExperimentEnabled() {
							return
						}
						useSSE = false
						continue
					}
					if action := handleStreamHubError(openErr, "conversation", &cursor, &pendingTruncated, &finalHubStatus, &resultLabel, sendError, sendTerminated, sendFinalResult); action == streamActionStop {
						return
					} else if action == streamActionRetryImmediate {
						continue
					}
					if !sleepWithContext(streamCtx, backoff) {
						if s.shuttingDown.Load() {
							resultLabel = "shutdown"
							sendFinalResult()
						}
						return
					}
					backoff = nextBackoff(backoff)
					continue
				}
			}

			// Ensure streamCtx cancellation closes curStream so Next() unblocks immediately.
			stopClose := context.AfterFunc(streamCtx, func() {
				_ = curStream.Close()
			})

			streamGotFrame := false
			droppedByMaxAge := false
			for {
				frame, readErr := curStream.Next()
				if readErr != nil {
					break
				}
				streamGotFrame = true
				backoff = streamBackoffInitial

				switch frame.Kind {
				case "active":
					if frame.Cursor != "" && cursor == "" {
						cursor = frame.Cursor
					}
					trunc := frame.Truncated || pendingTruncated
					pendingTruncated = false
					if !sentActive || trunc {
						if err := sendActive(frame.Cursor, trunc); err != nil {
							stopClose()
							_ = curStream.Close()
							return
						}
						sentActive = true
					}
				case "message":
					if frame.Event != nil {
						if !minTime.IsZero() && !frame.Event.OccurredAt.IsZero() && frame.Event.OccurredAt.Before(minTime) {
							if frame.Event.Cursor != "" {
								cursor = frame.Event.Cursor
							}
							droppedByMaxAge = true
							continue
						}
						if droppedByMaxAge {
							if err := sendActive(cursor, true); err != nil {
								stopClose()
								_ = curStream.Close()
								return
							}
							droppedByMaxAge = false
							minTime = time.Time{}
						}
						if err := sendEvent(*frame.Event); err != nil {
							stopClose()
							_ = curStream.Close()
							return
						}
						if frame.Event.Cursor != "" {
							cursor = frame.Event.Cursor
						}
					} else if frame.Cursor != "" {
						cursor = frame.Cursor
					}
				case "heartbeat":
					if !checkExperimentEnabled() {
						stopClose()
						_ = curStream.Close()
						return
					}
					if frame.Cursor != "" {
						cursor = frame.Cursor
					}
					if droppedByMaxAge {
						if err := sendActive(cursor, true); err != nil {
							stopClose()
							_ = curStream.Close()
							return
						}
						droppedByMaxAge = false
						minTime = time.Time{}
					}
					if err := sendHeartbeat(cursor); err != nil {
						stopClose()
						_ = curStream.Close()
						return
					}
				case "error":
					// Hub signaled credential end; break to reconnect so Hub
					// returns 401/403 and we emit notifications/events/terminated.
					stopClose()
					_ = curStream.Close()
					curStream = nil
				}
				if curStream == nil {
					break
				}
			}

			stopClose()
			if curStream != nil {
				_ = curStream.Close()
			}
			if droppedByMaxAge {
				pendingTruncated = true
			}
			minTime = time.Time{}

			if streamCtx.Err() != nil {
				if s.shuttingDown.Load() {
					resultLabel = "shutdown"
					sendFinalResult()
				}
				return
			}
			if !streamGotFrame {
				// Avoid tight reconnect spin if the upstream closed immediately without frames.
				if !sleepWithContext(streamCtx, backoff) {
					if s.shuttingDown.Load() {
						resultLabel = "shutdown"
						sendFinalResult()
					}
					return
				}
				backoff = nextBackoff(backoff)
			}
			continue
		}

		// Long-poll fallback mode.
		if !checkExperimentEnabled() {
			return
		}
		pollOpts := hubclient.WatchOptions{
			Cursor: cursor,
			Filter: filter,
			Limit:  defaultReadLimit,
			Wait:   wait,
		}
		if !sentActive {
			// Emit initial notifications/events/active (e.g. truncated:true after
			// an expired initial cursor) immediately without blocking for Wait.
			pollOpts.Immediate = true
			pollOpts.Wait = 0
		}
		if cursor == "" {
			pollOpts.Start = "head"
		}
		res, pollErr := s.backend.Watch(streamCtx, auth.Credential, convID, pollOpts)
		if pollErr != nil {
			if streamCtx.Err() != nil {
				if s.shuttingDown.Load() {
					resultLabel = "shutdown"
					sendFinalResult()
				}
				return
			}
			if action := handleStreamHubError(pollErr, "conversation", &cursor, &pendingTruncated, &finalHubStatus, &resultLabel, sendError, sendTerminated, sendFinalResult); action == streamActionStop {
				return
			} else if action == streamActionRetryImmediate {
				continue
			}
			if !sleepWithContext(streamCtx, backoff) {
				if s.shuttingDown.Load() {
					resultLabel = "shutdown"
					sendFinalResult()
				}
				return
			}
			backoff = nextBackoff(backoff)
			continue
		}

		if !checkExperimentEnabled() {
			return
		}
		backoff = streamBackoffInitial
		if !sentActive || pendingTruncated || res.Truncated {
			trunc := res.Truncated || pendingTruncated
			pendingTruncated = false
			activeCur := res.NextCursor
			if len(res.Events) > 0 {
				activeCur = cursor
			}
			if err := sendActive(activeCur, trunc); err != nil {
				return
			}
			sentActive = true
		}

		for _, ev := range res.Events {
			if err := sendEvent(ev); err != nil {
				return
			}
			if ev.Cursor != "" {
				cursor = ev.Cursor
			}
		}
		if res.NextCursor != "" {
			cursor = res.NextCursor
		}
		if len(res.Events) == 0 && res.TimedOut {
			if err := sendHeartbeat(cursor); err != nil {
				return
			}
		}
		if res.RetryAfter > 0 {
			if !sleepWithContext(streamCtx, res.RetryAfter) {
				if s.shuttingDown.Load() {
					resultLabel = "shutdown"
					sendFinalResult()
				}
				return
			}
		}
	}
}

type streamErrorAction int

const (
	streamActionBackoff streamErrorAction = iota
	streamActionRetryImmediate
	streamActionStop
)

func handleStreamHubError(
	err error,
	notFoundKind string,
	cursor *string,
	pendingTruncated *bool,
	finalHubStatus *int,
	resultLabel *string,
	sendError func(code int64, msg string, data map[string]any) error,
	sendTerminated func(code int64, msg, reason, detail string, extraData map[string]any),
	sendFinalResult func(),
) streamErrorAction {
	if isCursorExpiredErr(err) {
		// Per SEP-3415 ("Cursor Lifecycle"): a gap is not an error; reset to
		// head and signal via a fresh notifications/events/active with truncated: true.
		*cursor = ""
		*pendingTruncated = true
		return streamActionRetryImmediate
	}

	if isUpstreamProxyAuthError(err) {
		*finalHubStatus = hubStatusCode(err)
		*resultLabel = "terminated_upstream_auth_failed"
		sendTerminated(jsonrpc.CodeInternalError, "Upstream authentication failed", "upstream_auth_failed", formatHubToolError(err), nil)
		sendFinalResult()
		return streamActionStop
	}

	var apiErr *apiclient.APIError
	if errors.As(err, &apiErr) {
		detail := redactedHubDetail(apiErr)
		switch apiErr.StatusCode {
		case http.StatusUnauthorized:
			*finalHubStatus = http.StatusUnauthorized
			*resultLabel = "terminated_unauthorized"
			sendTerminated(codeForbidden, "Unauthorized", "unauthorized", detail, nil)
			sendFinalResult()
			return streamActionStop
		case http.StatusForbidden:
			*finalHubStatus = http.StatusForbidden
			*resultLabel = "terminated_forbidden"
			sendTerminated(codeForbidden, "Forbidden", "forbidden", detail, nil)
			sendFinalResult()
			return streamActionStop
		case http.StatusNotFound:
			*finalHubStatus = http.StatusNotFound
			*resultLabel = "terminated_not_found"
			sendTerminated(codeNotFound, "NotFound", "not_found", detail, map[string]any{"kind": notFoundKind})
			sendFinalResult()
			return streamActionStop
		case http.StatusBadRequest:
			*finalHubStatus = http.StatusBadRequest
			*resultLabel = "invalid_cursor"
			sendTerminated(jsonrpc.CodeInvalidParams, "Invalid params", "invalid_cursor", detail, nil)
			sendFinalResult()
			return streamActionStop
		}
	}

	*finalHubStatus = hubStatusCode(err)
	if wErr := sendError(jsonrpc.CodeInternalError, formatHubToolError(err), map[string]any{"reason": "upstream_error"}); wErr != nil {
		return streamActionStop
	}
	return streamActionBackoff
}

func isAuthOrNotFoundHubErr(err error) bool {
	var apiErr *apiclient.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.StatusCode == http.StatusUnauthorized ||
		apiErr.StatusCode == http.StatusForbidden ||
		apiErr.StatusCode == http.StatusNotFound
}

func nextBackoff(cur time.Duration) time.Duration {
	if cur <= 0 {
		return streamBackoffInitial
	}
	next := cur * 2
	if next > streamBackoffMax {
		return streamBackoffMax
	}
	return next
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func decodeSubID(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	return v
}

func writeJSONRPCErrorResponse(w http.ResponseWriter, httpStatus int, id json.RawMessage, rpcErr *jsonrpc.Error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(httpStatus)
	resp := map[string]any{
		"jsonrpc": "2.0",
		"error":   rpcErr,
	}
	if len(id) > 0 {
		resp["id"] = json.RawMessage(id)
	} else {
		resp["id"] = nil
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// serveInboxEventsStream serves events/stream for inbox.message.created
// (design §12.2(2), ptone/scion#9665). It streams best-effort inbox messages
// from GET /api/v1/users/me/messages/stream with cursor: null on active,
// event, and heartbeat notifications, while each event occurrence carries
// data.conversation_id and data.conversation_cursor for reconciliation via
// read_messages / wait_for_messages.
func (s *Server) serveInboxEventsStream(
	w http.ResponseWriter,
	r *http.Request,
	rpcReq rawJSONRPCRequest,
	auth requestAuth,
	streamCtx context.Context,
	flusher http.Flusher,
	start time.Time,
	wait time.Duration,
	initialCursor string,
	subID any,
) {
	// Open the initial upstream Hub inbox stream BEFORE flushing SSE headers
	// so synchronous errors (401/403, 404 experiment off, 501) return a
	// JSON-RPC error response immediately per SEP-3415.
	var (
		initialStream    *hubclient.UserMessageStream
		initialTransient error
	)
	st, err := s.backend.InboxStream(streamCtx, auth.Credential)
	if err != nil {
		if isAuthOrNotFoundHubErr(err) || isInvalidCursorErr(err) {
			s.auditEventCall(nil, auth, "events/stream", "", "error", hubStatusCode(err), time.Since(start))
			writeJSONRPCErrorResponse(w, http.StatusOK, rpcReq.ID, mapHubErrorToJSONRPC(err))
			return
		}
		initialTransient = err
	} else {
		initialStream = st
	}

	// Commit SSE response headers.
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	writeSSEJSON := func(v any) error {
		b, mErr := json.Marshal(v)
		if mErr != nil {
			return mErr
		}
		if _, wErr := fmt.Fprintf(w, "data: %s\n\n", b); wErr != nil {
			return wErr
		}
		flusher.Flush()
		return nil
	}

	sendNotification := func(method string, notifParams any) error {
		return writeSSEJSON(map[string]any{
			"jsonrpc": "2.0",
			"method":  method,
			"params":  notifParams,
		})
	}

	sendActive := func(truncated bool) error {
		return sendNotification("notifications/events/active", map[string]any{
			"cursor":      nil,
			"truncated":   truncated,
			"heartbeatMs": wait.Milliseconds(),
			"_meta":       map[string]any{SubscriptionIDMetaKey: subID},
		})
	}

	sendHeartbeat := func() error {
		return sendNotification("notifications/events/heartbeat", map[string]any{
			"cursor": nil,
			"_meta":  map[string]any{SubscriptionIDMetaKey: subID},
		})
	}

	sendInboxEvent := func(msg *hubclient.UserMessageStreamEvent) error {
		return sendNotification("notifications/events/event", projectInboxEventOccurrence(msg, subID))
	}

	sendError := func(code int64, msg string, data map[string]any) error {
		errObj := map[string]any{
			"code":    code,
			"message": msg,
		}
		if len(data) > 0 {
			errObj["data"] = data
		}
		return sendNotification("notifications/events/error", map[string]any{
			"error": errObj,
			"_meta": map[string]any{SubscriptionIDMetaKey: subID},
		})
	}

	sendTerminated := func(code int64, msg, reason, detail string, extraData map[string]any) {
		data := make(map[string]any, len(extraData)+2)
		for k, v := range extraData {
			data[k] = v
		}
		if reason != "" {
			data["reason"] = reason
		}
		if detail != "" {
			data["detail"] = detail
		}
		_ = sendNotification("notifications/events/terminated", map[string]any{
			"reason": reason,
			"error": map[string]any{
				"code":    code,
				"message": msg,
				"data":    data,
			},
			"_meta": map[string]any{SubscriptionIDMetaKey: subID},
		})
	}

	sendFinalResult := func() {
		if len(rpcReq.ID) == 0 {
			return
		}
		_ = writeSSEJSON(map[string]any{
			"jsonrpc": "2.0",
			"id":      json.RawMessage(rpcReq.ID),
			"result": map[string]any{
				"resultType": "complete",
				"_meta":      map[string]any{SubscriptionIDMetaKey: subID},
			},
		})
	}

	resultLabel := "ok"
	finalHubStatus := http.StatusOK
	defer func() {
		s.auditEventCall(nil, auth, "events/stream", "", resultLabel, finalHubStatus, time.Since(start))
	}()

	var consecutiveExpErrors int
	checkExperimentEnabled := func() bool {
		enabled, expErr := s.backend.ExperimentEnabled(streamCtx, auth.Credential, experiments.MCPServer)
		if expErr != nil {
			if streamCtx.Err() != nil {
				return true
			}
			consecutiveExpErrors++
			s.logger.Warn("MCP experiment re-check failed on active inbox stream", "error", expErr, "consecutive_errors", consecutiveExpErrors)
			if consecutiveExpErrors >= maxConsecutiveExperimentCheckErrors {
				resultLabel = "experiment_check_failed"
				finalHubStatus = http.StatusServiceUnavailable
				sendTerminated(jsonrpc.CodeInternalError, "unable to verify MCP server experiment status", "experiment_check_failed", "experiment status check failed repeatedly", nil)
				sendFinalResult()
				return false
			}
			return true
		}
		consecutiveExpErrors = 0
		if !enabled {
			resultLabel = "experiment_disabled"
			finalHubStatus = http.StatusNotFound
			sendTerminated(codeNotFound, "MCP server experiment is not enabled", "experiment_disabled", "", map[string]any{"kind": "event"})
			sendFinalResult()
			return false
		}
		return true
	}

	// Per SEP-3415, emit notifications/events/active immediately with
	// cursor: null. If the caller supplied a non-empty cursor, set
	// truncated: true to signal that inbox replay is not supported.
	if err := sendActive(initialCursor != ""); err != nil {
		if initialStream != nil {
			_ = initialStream.Close()
		}
		return
	}

	backoff := streamBackoffInitial
	if initialTransient != nil {
		if err := sendError(jsonrpc.CodeInternalError, formatHubToolError(initialTransient), map[string]any{"reason": "upstream_error"}); err != nil {
			return
		}
		if !sleepWithContext(streamCtx, backoff) {
			if s.shuttingDown.Load() {
				resultLabel = "shutdown"
				sendFinalResult()
			}
			return
		}
		backoff = nextBackoff(backoff)
	}

	type inboxReadResult struct {
		frame *hubclient.UserMessageStreamFrame
		err   error
	}

	heartbeatTicker := time.NewTicker(wait)
	defer heartbeatTicker.Stop()

	var dummyCursor string
	var dummyTruncated bool
	reconnecting := initialTransient != nil

	for {
		if streamCtx.Err() != nil {
			if initialStream != nil {
				_ = initialStream.Close()
				initialStream = nil
			}
			if s.shuttingDown.Load() {
				resultLabel = "shutdown"
				sendFinalResult()
			}
			return
		}

		curStream := initialStream
		initialStream = nil
		if curStream == nil {
			if !checkExperimentEnabled() {
				return
			}
			var openErr error
			curStream, openErr = s.backend.InboxStream(streamCtx, auth.Credential)
			if openErr != nil {
				if streamCtx.Err() != nil {
					if s.shuttingDown.Load() {
						resultLabel = "shutdown"
						sendFinalResult()
					}
					return
				}
				if action := handleStreamHubError(openErr, "event", &dummyCursor, &dummyTruncated, &finalHubStatus, &resultLabel, sendError, sendTerminated, sendFinalResult); action == streamActionStop {
					return
				} else if action == streamActionRetryImmediate {
					continue
				}
				if !sleepWithContext(streamCtx, backoff) {
					if s.shuttingDown.Load() {
						resultLabel = "shutdown"
						sendFinalResult()
					}
					return
				}
				backoff = nextBackoff(backoff)
				continue
			}
			if reconnecting {
				// Signal a potential gap across the upstream reconnect (e.g.
				// Hub max-age timeout or transient drop) so best-effort
				// clients reconcile via per-conversation cursors.
				if err := sendActive(true); err != nil {
					_ = curStream.Close()
					return
				}
			}
		}

		stopClose := context.AfterFunc(streamCtx, func() {
			_ = curStream.Close()
		})

		readCh := make(chan inboxReadResult, 1)
		readDone := make(chan struct{})
		readerExited := make(chan struct{})
		go func(st *hubclient.UserMessageStream) {
			defer close(readerExited)
			defer close(readCh)
			for {
				fr, rErr := st.Next()
				if rErr != nil {
					select {
					case readCh <- inboxReadResult{err: rErr}:
					case <-readDone:
					case <-streamCtx.Done():
					}
					return
				}
				select {
				case readCh <- inboxReadResult{frame: fr}:
				case <-readDone:
					return
				case <-streamCtx.Done():
					return
				}
			}
		}(curStream)

		closeReader := func() {
			close(readDone)
			stopClose()
			_ = curStream.Close()
			<-readerExited
		}

		streamGotFrame := false
		shouldReconnectImmediately := false
	readLoop:
		for {
			select {
			case <-streamCtx.Done():
				break readLoop
			case <-heartbeatTicker.C:
				if !checkExperimentEnabled() {
					closeReader()
					return
				}
				if err := sendHeartbeat(); err != nil {
					closeReader()
					return
				}
			case rr, ok := <-readCh:
				if !ok || rr.err != nil {
					break readLoop
				}
				streamGotFrame = true
				backoff = streamBackoffInitial
				switch rr.frame.Kind {
				case "message":
					if rr.frame.Message != nil {
						if err := sendInboxEvent(rr.frame.Message); err != nil {
							closeReader()
							return
						}
					}
				case "heartbeat":
					if !checkExperimentEnabled() {
						closeReader()
						return
					}
					if err := sendHeartbeat(); err != nil {
						closeReader()
						return
					}
					heartbeatTicker.Reset(wait)
				case "error", "timeout":
					// Hub signaled credential/membership end ("error") or max
					// stream age ("timeout"); break and reconnect immediately
					// so 401/403 maps cleanly to notifications/events/terminated
					// and timeout resumes with active{truncated:true}.
					shouldReconnectImmediately = true
					break readLoop
				}
			}
		}

		closeReader()
		reconnecting = true

		if streamCtx.Err() != nil {
			if s.shuttingDown.Load() {
				resultLabel = "shutdown"
				sendFinalResult()
			}
			return
		}
		if !streamGotFrame && !shouldReconnectImmediately {
			if !sleepWithContext(streamCtx, backoff) {
				if s.shuttingDown.Load() {
					resultLabel = "shutdown"
					sendFinalResult()
				}
				return
			}
			backoff = nextBackoff(backoff)
		}
	}
}
