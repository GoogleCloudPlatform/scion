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
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
)

func writeAppReferenceOutcome(w http.ResponseWriter, status int, outcome string) {
	writeJSON(w, status, agentcontrol.AppReferenceResponse{Outcome: outcome})
}

// resolveOriginatingHubConnForAppReference resolves the single originating Hub
// connection for an inbound app-reference request. It rejects ambiguous Hub
// ownership (multiple connections with no identifying header or HMAC auth) and
// never fans out.
func (s *Server) resolveOriginatingHubConnForAppReference(r *http.Request) (*HubConnection, bool) {
	s.hubMu.RLock()
	defer s.hubMu.RUnlock()

	// 1. Enforce consistency between HMAC-authenticated Hub identity and the
	// X-Scion-Hub-Connection header so a compromised Hub cannot direct a
	// multi-Hub broker to invoke another Hub's callback.
	authName := authenticatingHubConnFromContext(r.Context())
	headerName := r.Header.Get("X-Scion-Hub-Connection")
	if authName != "" && headerName != "" && authName != headerName {
		return nil, false
	}
	connName := authName
	if connName == "" {
		// When HMAC broker auth is active (even in permissive mode), never
		// let an unauthenticated request pick a Hub connection via the
		// X-Scion-Hub-Connection header on a multi-Hub broker.
		if s.loadBrokerMiddleware() != nil && len(s.hubConnections) > 1 && headerName != "" {
			return nil, false
		}
		connName = headerName
	}
	if connName != "" {
		conn, ok := s.hubConnections[connName]
		if !ok || conn == nil || conn.HubClient == nil || conn.BrokerID == "" {
			return nil, false
		}
		return conn, true
	}

	// 2. Single-Hub broker: unambiguous only when exactly one connection has a
	// HubClient and BrokerID.
	var only *HubConnection
	count := 0
	for _, conn := range s.hubConnections {
		if conn == nil || conn.HubClient == nil || conn.BrokerID == "" {
			continue
		}
		only = conn
		count++
		if count > 1 {
			return nil, false
		}
	}
	if count == 1 {
		return only, true
	}
	return nil, false
}

// deliverAppReference handles POST /api/v1/agents/{agent}/app-reference.
//
// It strictly validates the 4 KiB typed payload (rejecting any unknown or mixed
// fields), verifies originating Hub ownership (rejecting ambiguity), enforces
// unverified-mount refusal, validates placement, run, and expiry, and relays
// exclusively through the Conduit-only Hub callback on the originating Hub
// connection. It NEVER mixes chat and app batches and NEVER falls back from
// Conduit to exec on any outcome.
func (s *Server) deliverAppReference(w http.ResponseWriter, r *http.Request, id, projectID string) {
	ctx := r.Context()

	if r.Body == nil {
		writeAppReferenceOutcome(w, http.StatusBadRequest, agentcontrol.AppOutcomeInvalid)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, agentcontrol.MaxAppReferenceRequestBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		if isMaxBytesError(err) {
			writeAppReferenceOutcome(w, http.StatusRequestEntityTooLarge, agentcontrol.AppOutcomeInvalid)
			return
		}
		writeAppReferenceOutcome(w, http.StatusBadRequest, agentcontrol.AppOutcomeInvalid)
		return
	}

	req, err := agentcontrol.DecodeBrokerAppReferenceRequest(body)
	if err == nil {
		err = req.Validate()
	}
	if err != nil {
		var se *agentcontrol.SizeError
		if errors.As(err, &se) {
			writeAppReferenceOutcome(w, http.StatusRequestEntityTooLarge, agentcontrol.AppOutcomeInvalid)
			return
		}
		writeAppReferenceOutcome(w, http.StatusBadRequest, agentcontrol.AppOutcomeInvalid)
		return
	}

	// Query projectId, if supplied, must match the typed body project_id.
	if projectID != "" && projectID != req.ProjectID {
		writeAppReferenceOutcome(w, http.StatusBadRequest, agentcontrol.AppOutcomeInvalid)
		return
	}

	// Enforce expiry before touching runtime or calling back into the Hub.
	now := time.Now().UTC()
	if !req.ExpiresAt.After(now) {
		writeAppReferenceOutcome(w, http.StatusRequestTimeout, agentcontrol.AppOutcomeDeferred)
		return
	}

	// Resolve unambiguous originating Hub connection; reject ambiguous ownership.
	hubConn, ok := s.resolveOriginatingHubConnForAppReference(r)
	if !ok {
		writeAppReferenceOutcome(w, http.StatusForbidden, agentcontrol.AppOutcomeInvalid)
		return
	}

	// Enforce unverified host bind-mount hold refusal.
	if s.unverifiedMountTracker().HasAny() {
		if entry, held := s.unverifiedMountTracker().CheckAgent(id, req.ProjectID); held {
			s.logUnverifiedMountRefusal("app-reference", id, req.ProjectID, entry)
			writeAppReferenceOutcome(w, http.StatusServiceUnavailable, agentcontrol.AppOutcomeDeferred)
			return
		}
	}

	// Validate placement and run against the live runtime.
	m, lookupErr := s.lookupAgentMatchForRun(ctx, id, req.ProjectID, req.RunID)
	if lookupErr != nil {
		var mismatch *otherRunsHoldNameError
		switch {
		case errors.As(lookupErr, &mismatch):
			// Stale run: another run holds this agent name.
			writeAppReferenceOutcome(w, http.StatusConflict, agentcontrol.AppOutcomeDeferred)
		case errors.Is(lookupErr, ErrAgentNotFound):
			writeAppReferenceOutcome(w, http.StatusNotFound, agentcontrol.AppOutcomePermanentFailure)
		case errors.Is(lookupErr, ErrAgentListUnavailable):
			writeAppReferenceOutcome(w, http.StatusServiceUnavailable, agentcontrol.AppOutcomeDeferred)
		default:
			writeAppReferenceOutcome(w, http.StatusServiceUnavailable, agentcontrol.AppOutcomeDeferred)
		}
		return
	}

	if s.unverifiedMountTracker().HasAny() && m.runtime != nil && m.containerID != "" {
		if entry, held := s.unverifiedMountTracker().CheckContainer(m.runtime.Name(), m.containerID); held {
			s.logUnverifiedMountRefusal("app-reference", id, req.ProjectID, entry)
			writeAppReferenceOutcome(w, http.StatusServiceUnavailable, agentcontrol.AppOutcomeDeferred)
			return
		}
	}

	// Check container/agent running status when reported by the runtime.
	if status := strings.ToLower(strings.TrimSpace(m.entry.ContainerStatus)); status != "" {
		if strings.HasPrefix(status, "exited") || status == "stopped" || status == "dead" {
			writeAppReferenceOutcome(w, http.StatusNotFound, agentcontrol.AppOutcomePermanentFailure)
			return
		}
	}
	if m.entry.RunID != "" && m.entry.RunID != req.RunID {
		writeAppReferenceOutcome(w, http.StatusConflict, agentcontrol.AppOutcomeDeferred)
		return
	}

	// Pick negotiated delivery mode once: Conduit-only callback on the
	// originating Hub connection. NEVER fall back to exec on any outcome.
	cbStatus, cbResp, cbErr := hubConn.HubClient.RuntimeBrokers().DeliverAppReference(ctx, hubConn.BrokerID, req.AgentID, req)
	if cbErr != nil {
		if notSent(cbErr) {
			writeAppReferenceOutcome(w, http.StatusServiceUnavailable, agentcontrol.AppOutcomeDeferred)
			return
		}
		writeAppReferenceOutcome(w, http.StatusGatewayTimeout, agentcontrol.AppOutcomeAmbiguous)
		return
	}

	if cbResp.Outcome != "" {
		writeAppReferenceOutcome(w, cbStatus, cbResp.Outcome)
		return
	}

	switch {
	case cbStatus == http.StatusServiceUnavailable || cbStatus == http.StatusNotFound:
		writeAppReferenceOutcome(w, http.StatusServiceUnavailable, agentcontrol.AppOutcomeDeferred)
	case cbStatus == http.StatusConflict:
		writeAppReferenceOutcome(w, http.StatusConflict, agentcontrol.AppOutcomeInFlight)
	case cbStatus >= 500:
		writeAppReferenceOutcome(w, http.StatusGatewayTimeout, agentcontrol.AppOutcomeAmbiguous)
	default:
		writeAppReferenceOutcome(w, http.StatusBadGateway, agentcontrol.AppOutcomeAmbiguous)
	}
}
