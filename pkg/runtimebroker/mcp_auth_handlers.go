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

package runtimebroker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
)

func (s *Server) mcpAuthManager() *MCPAuthManager {
	s.mcpAuthOnce.Do(func() {
		if s.mcpAuth == nil {
			s.mcpAuth = NewMCPAuthManager()
		}
	})
	return s.mcpAuth
}

// SetMCPAuthManager overrides the server's MCPAuthManager (tests only).
func (s *Server) SetMCPAuthManager(m *MCPAuthManager) {
	s.mcpAuth = m
}

// handleMCPAuth routes internal Hub-to-broker MCP client auth operations under
// /api/v1/agents/{id}/mcp-auth/...:
//
//	POST   /api/v1/agents/{id}/mcp-auth/attempts
//	GET    /api/v1/agents/{id}/mcp-auth/attempts/{attempt}
//	POST   /api/v1/agents/{id}/mcp-auth/attempts/{attempt}/authorization-link
//	POST   /api/v1/agents/{id}/mcp-auth/attempts/{attempt}/check
//	DELETE /api/v1/agents/{id}/mcp-auth/attempts/{attempt}
func (s *Server) handleMCPAuth(w http.ResponseWriter, r *http.Request, agentSlug, projectID, subaction string) {
	if subaction == "attempts" {
		if r.Method != http.MethodPost {
			MethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleMCPAuthStart(w, r, agentSlug, projectID)
		return
	}

	rest, ok := strings.CutPrefix(subaction, "attempts/")
	if !ok || rest == "" {
		NotFound(w, "MCP auth endpoint")
		return
	}
	attemptID, op, hasOp := strings.Cut(rest, "/")
	if attemptID == "" || !isSingleCleanPathElement(attemptID) {
		BadRequest(w, "invalid attempt id")
		return
	}
	if !hasOp || op == "" {
		switch r.Method {
		case http.MethodGet:
			s.handleMCPAuthGet(w, r, agentSlug, projectID, attemptID)
		case http.MethodDelete:
			s.handleMCPAuthCancel(w, r, agentSlug, projectID, attemptID)
		default:
			MethodNotAllowed(w, http.MethodGet, http.MethodDelete)
		}
		return
	}
	if strings.Contains(op, "/") {
		NotFound(w, "MCP auth endpoint")
		return
	}
	switch op {
	case "authorization-link":
		if r.Method != http.MethodPost {
			MethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleMCPAuthLink(w, r, agentSlug, projectID, attemptID)
	case "check":
		if r.Method != http.MethodPost {
			MethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleMCPAuthCheck(w, r, agentSlug, projectID, attemptID)
	default:
		NotFound(w, "MCP auth endpoint")
	}
}

func (s *Server) resolveMCPAuthTarget(ctx context.Context, agentSlug, projectID string) (mcpAuthTarget, error) {
	result, err := s.LookupAgent(ctx, agentSlug, projectID)
	if err != nil {
		if errors.Is(err, ErrAgentListUnavailable) {
			return mcpAuthTarget{}, &mcpauth.BrokerError{
				StatusCode: http.StatusServiceUnavailable,
				ErrorCode:  mcpauth.ErrUnsupportedRuntime,
				Message:    "container runtime unavailable",
			}
		}
		return mcpAuthTarget{}, &mcpauth.BrokerError{
			StatusCode: http.StatusConflict,
			ErrorCode:  mcpauth.ErrPlacementChanged,
			Message:    "agent container not found on broker",
		}
	}
	if result == nil || result.ContainerID == "" {
		return mcpAuthTarget{}, &mcpauth.BrokerError{
			StatusCode: http.StatusConflict,
			ErrorCode:  mcpauth.ErrPlacementChanged,
			Message:    "agent container placement unavailable",
		}
	}
	runtimeCmd := ""
	if result.Runtime != nil {
		runtimeCmd = result.Runtime.Name()
	}
	if runtimeCmd == "" {
		runtimeCmd = result.RuntimeName
	}
	if !isDockerCompatibleRuntime(runtimeCmd) {
		return mcpAuthTarget{}, &mcpauth.BrokerError{
			StatusCode: http.StatusUnprocessableEntity,
			ErrorCode:  mcpauth.ErrUnsupportedRuntime,
			Message:    "MCP client auth requires Docker runtime",
		}
	}
	return mcpAuthTarget{
		RuntimeCmd:  runtimeCmd,
		ContainerID: result.ContainerID,
		RunID:       result.RunID,
		AgentID:     result.AgentID,
		ExecUser:    sanitizeExecUser(result.ExecUser),
		WorkDir:     "/workspace",
	}, nil
}

func writeMCPAuthBrokerError(w http.ResponseWriter, err error) {
	var be *mcpauth.BrokerError
	if errors.As(err, &be) {
		status := be.StatusCode
		if status == 0 {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, be)
		return
	}
	writeJSON(w, http.StatusInternalServerError, &mcpauth.BrokerError{
		StatusCode: http.StatusInternalServerError,
		ErrorCode:  mcpauth.ErrLoginFailed,
		Message:    "internal MCP auth error",
	})
}

func (s *Server) handleMCPAuthStart(w http.ResponseWriter, r *http.Request, agentSlug, projectID string) {
	var req mcpauth.BrokerStartRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&req); err != nil {
		writeMCPAuthBrokerError(w, &mcpauth.BrokerError{
			StatusCode: http.StatusBadRequest,
			ErrorCode:  mcpauth.ErrConfigurationMismatch,
			Message:    "invalid request body",
		})
		return
	}
	if projectID != "" && req.Binding.ProjectID != "" && req.Binding.ProjectID != projectID {
		writeMCPAuthBrokerError(w, &mcpauth.BrokerError{
			StatusCode: http.StatusConflict,
			ErrorCode:  mcpauth.ErrPlacementChanged,
			Message:    "project binding mismatch",
		})
		return
	}
	if projectID == "" {
		projectID = req.Binding.ProjectID
	}

	target, err := s.resolveMCPAuthTarget(r.Context(), agentSlug, projectID)
	if err != nil {
		writeMCPAuthBrokerError(w, err)
		return
	}
	receipt, err := s.mcpAuthManager().Start(r.Context(), target, req)
	if err != nil {
		writeMCPAuthBrokerError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, receipt)
}

func (s *Server) handleMCPAuthGet(w http.ResponseWriter, r *http.Request, agentSlug, projectID, attemptID string) {
	q := r.URL.Query()
	gen, _ := strconv.Atoi(q.Get("agentGeneration"))
	binding := mcpauth.BrokerBinding{
		HubID:           q.Get("hubId"),
		ProjectID:       projectID,
		AgentID:         q.Get("agentId"),
		AgentSlug:       agentSlug,
		ContainerID:     q.Get("containerId"),
		AgentRunID:      q.Get("agentRunId"),
		AgentGeneration: gen,
		ConfigSHA256:    q.Get("configSha256"),
		AttemptID:       attemptID,
		ProcessNonce:    q.Get("processNonce"),
		ServerName:      q.Get("serverName"),
	}
	receipt, err := s.mcpAuthManager().GetStatus(binding)
	if err != nil {
		writeMCPAuthBrokerError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, receipt)
}

func (s *Server) handleMCPAuthLink(w http.ResponseWriter, r *http.Request, agentSlug, projectID, attemptID string) {
	var req mcpauth.BrokerAuthLinkRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&req); err != nil {
		writeMCPAuthBrokerError(w, &mcpauth.BrokerError{
			StatusCode: http.StatusBadRequest,
			ErrorCode:  mcpauth.ErrConfigurationMismatch,
			Message:    "invalid request body",
		})
		return
	}
	if req.Binding.AttemptID == "" {
		req.Binding.AttemptID = attemptID
	}
	if req.Binding.AttemptID != attemptID || (projectID != "" && req.Binding.ProjectID != "" && req.Binding.ProjectID != projectID) {
		writeMCPAuthBrokerError(w, &mcpauth.BrokerError{
			StatusCode: http.StatusConflict,
			ErrorCode:  mcpauth.ErrPlacementChanged,
			Message:    "attempt binding mismatch",
		})
		return
	}
	req.Binding.AgentSlug = agentSlug

	link, err := s.mcpAuthManager().GetAuthorizationLink(req.Binding)
	if err != nil {
		writeMCPAuthBrokerError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	writeJSON(w, http.StatusOK, link)
}

func (s *Server) handleMCPAuthCheck(w http.ResponseWriter, r *http.Request, agentSlug, projectID, attemptID string) {
	var req mcpauth.BrokerCheckRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&req); err != nil {
		writeMCPAuthBrokerError(w, &mcpauth.BrokerError{
			StatusCode: http.StatusBadRequest,
			ErrorCode:  mcpauth.ErrConfigurationMismatch,
			Message:    "invalid request body",
		})
		return
	}
	if req.Binding.AttemptID == "" {
		req.Binding.AttemptID = attemptID
	}
	if req.Binding.AttemptID != attemptID || (projectID != "" && req.Binding.ProjectID != "" && req.Binding.ProjectID != projectID) {
		writeMCPAuthBrokerError(w, &mcpauth.BrokerError{
			StatusCode: http.StatusConflict,
			ErrorCode:  mcpauth.ErrPlacementChanged,
			Message:    "attempt binding mismatch",
		})
		return
	}
	req.Binding.AgentSlug = agentSlug

	receipt, err := s.mcpAuthManager().TriggerCheck(req)
	if err != nil {
		writeMCPAuthBrokerError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusAccepted, receipt)
}

func (s *Server) handleMCPAuthCancel(w http.ResponseWriter, r *http.Request, agentSlug, projectID, attemptID string) {
	var req mcpauth.BrokerCancelRequest
	if r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&req)
	}
	if req.Binding.AttemptID == "" {
		q := r.URL.Query()
		gen, _ := strconv.Atoi(q.Get("agentGeneration"))
		req.Binding = mcpauth.BrokerBinding{
			HubID:           q.Get("hubId"),
			ProjectID:       projectID,
			AgentID:         q.Get("agentId"),
			AgentSlug:       agentSlug,
			ContainerID:     q.Get("containerId"),
			AgentRunID:      q.Get("agentRunId"),
			AgentGeneration: gen,
			ConfigSHA256:    q.Get("configSha256"),
			AttemptID:       attemptID,
			ProcessNonce:    q.Get("processNonce"),
			ServerName:      q.Get("serverName"),
		}
	}
	if req.Binding.AttemptID != attemptID || (projectID != "" && req.Binding.ProjectID != "" && req.Binding.ProjectID != projectID) {
		writeMCPAuthBrokerError(w, &mcpauth.BrokerError{
			StatusCode: http.StatusConflict,
			ErrorCode:  mcpauth.ErrPlacementChanged,
			Message:    "attempt binding mismatch",
		})
		return
	}

	receipt, err := s.mcpAuthManager().Cancel(req.Binding)
	if err != nil {
		writeMCPAuthBrokerError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, receipt)
}
