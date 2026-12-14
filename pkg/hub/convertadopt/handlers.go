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

// Package convertadopt implements the Hub HTTP handlers for journaled in-place
// adoption of suspended agents during `scion runtime-broker convert`
// (ptone/scion#11760).
package convertadopt

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Deps are the Hub server capabilities required by the conversion adoption
// handlers.
type Deps interface {
	Store() store.Store
	// RequireSessionCredential enforces interactive session / dev-token
	// authentication (rejecting unauthenticated callers with 401 and agents,
	// brokers, or UATs with 403) and returns the authenticated user's ID.
	RequireSessionCredential(w http.ResponseWriter, r *http.Request) (actorID string, ok bool)
	// TestAdminPolicyRefuses reports whether the caller is a test-admin who
	// may not act on a broker created by another user.
	TestAdminPolicyRefuses(ctx context.Context, site string) bool
	// AuthorizeBrokerUpdate enforces broker.update on broker, writing 403 on
	// denial.
	AuthorizeBrokerUpdate(w http.ResponseWriter, r *http.Request, broker *store.RuntimeBroker) bool
}

// Request is the JSON payload for both conversion-adoption/apply and
// conversion-adoption/rollback.
type Request struct {
	FlatBrokerID          string   `json:"flatBrokerId"`
	FlatRuntimeTargetID   string   `json:"flatRuntimeTargetId"`
	FlatRuntimeTargetType string   `json:"flatRuntimeTargetType"`
	AgentIDs              []string `json:"agentIds"`
}

// ApplyResponse is returned by POST .../conversion-adoption/apply.
type ApplyResponse struct {
	Adopted       []string `json:"adopted"`
	AlreadyPinned []string `json:"alreadyPinned"`
}

// RollbackResponse is returned by POST .../conversion-adoption/rollback.
type RollbackResponse struct {
	Reverted        []string `json:"reverted"`
	AlreadyUnpinned []string `json:"alreadyUnpinned"`
}

// Handlers serves conversion-adoption apply and rollback endpoints.
type Handlers struct {
	deps Deps
}

// NewHandlers constructs conversion-adoption handlers backed by deps.
func NewHandlers(deps Deps) *Handlers {
	return &Handlers{deps: deps}
}

// HandleApply serves POST /api/v1/runtime-brokers/{id}/conversion-adoption/apply.
// It atomically CAS-repins each requested suspended agent from unpinned
// legacyBrokerID to pinned (flatBrokerID, flatRuntimeTargetID, flatRuntimeTargetType).
// Retries are idempotent when an agent is already pinned to the exact target.
func (h *Handlers) HandleApply(w http.ResponseWriter, r *http.Request, legacyBrokerID string) {
	if r.Method != http.MethodPost {
		apierr.MethodNotAllowed(w, http.MethodPost)
		return
	}
	req, agentIDs, ok := h.validateAndAuthorize(w, r, legacyBrokerID, "convertadopt:HandleApply")
	if !ok {
		return
	}

	ctx := r.Context()
	st := h.deps.Store()
	target := store.PinnedPlacement{
		RuntimeBrokerID:   req.FlatBrokerID,
		RuntimeTargetID:   req.FlatRuntimeTargetID,
		RuntimeTargetType: req.FlatRuntimeTargetType,
	}
	expectedLegacy := store.PinnedPlacement{
		RuntimeBrokerID: legacyBrokerID,
	}

	// Pre-validate every requested agent before mutating so an invalid batch
	// fails cleanly without partial mutations where avoidable.
	agents := make([]*store.Agent, 0, len(agentIDs))
	alreadyPinned := make([]string, 0)
	toAdopt := make([]string, 0, len(agentIDs))

	for _, agentID := range agentIDs {
		ag, err := st.GetAgent(ctx, agentID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				apierr.NotFound(w, "Agent")
				return
			}
			apierr.WriteErrorFromErr(w, err, "")
			return
		}
		if err := validateAgentAdoptable(ag); err != nil {
			apierr.Conflict(w, fmt.Sprintf("agent %s cannot be adopted: %s", agentID, err.Error()))
			return
		}
		if isPinnedToTarget(ag, target) {
			alreadyPinned = append(alreadyPinned, agentID)
			continue
		}
		if !isUnpinnedOnBroker(ag, legacyBrokerID) {
			apierr.Conflict(w, fmt.Sprintf("agent %s is not unpinned on legacy Runtime Broker %s", agentID, legacyBrokerID))
			return
		}
		agents = append(agents, ag)
		toAdopt = append(toAdopt, agentID)
	}
	_ = agents

	adopted := make([]string, 0, len(toAdopt))
	for _, agentID := range toAdopt {
		_, err := st.SetAgentPinnedRuntimeTarget(ctx, agentID, expectedLegacy, target)
		if err != nil {
			if errors.Is(err, store.ErrPinnedPlacementChanged) {
				// Re-check for idempotent concurrent retry.
				ag, gerr := st.GetAgent(ctx, agentID)
				if gerr == nil && validateAgentAdoptable(ag) == nil && isPinnedToTarget(ag, target) {
					alreadyPinned = append(alreadyPinned, agentID)
					continue
				}
				apierr.Conflict(w, fmt.Sprintf("agent %s placement changed concurrently", agentID))
				return
			}
			if errors.Is(err, store.ErrNotFound) {
				apierr.NotFound(w, "Agent")
				return
			}
			apierr.WriteErrorFromErr(w, err, "")
			return
		}
		adopted = append(adopted, agentID)
	}

	apierr.WriteJSON(w, http.StatusOK, ApplyResponse{
		Adopted:       adopted,
		AlreadyPinned: alreadyPinned,
	})
}

// HandleRollback serves POST /api/v1/runtime-brokers/{id}/conversion-adoption/rollback.
// It atomically CAS-reverts each requested suspended agent from pinned
// (flatBrokerID, flatRuntimeTargetID, flatRuntimeTargetType) back to unpinned
// legacyBrokerID. Retries are idempotent when an agent is already unpinned on
// legacyBrokerID.
func (h *Handlers) HandleRollback(w http.ResponseWriter, r *http.Request, legacyBrokerID string) {
	if r.Method != http.MethodPost {
		apierr.MethodNotAllowed(w, http.MethodPost)
		return
	}
	req, agentIDs, ok := h.validateAndAuthorize(w, r, legacyBrokerID, "convertadopt:HandleRollback")
	if !ok {
		return
	}

	ctx := r.Context()
	st := h.deps.Store()
	expectedFlat := store.PinnedPlacement{
		RuntimeBrokerID:   req.FlatBrokerID,
		RuntimeTargetID:   req.FlatRuntimeTargetID,
		RuntimeTargetType: req.FlatRuntimeTargetType,
	}

	alreadyUnpinned := make([]string, 0)
	toRevert := make([]string, 0, len(agentIDs))

	for _, agentID := range agentIDs {
		ag, err := st.GetAgent(ctx, agentID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				apierr.NotFound(w, "Agent")
				return
			}
			apierr.WriteErrorFromErr(w, err, "")
			return
		}
		if err := validateAgentAdoptable(ag); err != nil {
			apierr.Conflict(w, fmt.Sprintf("agent %s cannot be reverted: %s", agentID, err.Error()))
			return
		}
		if isUnpinnedOnBroker(ag, legacyBrokerID) {
			alreadyUnpinned = append(alreadyUnpinned, agentID)
			continue
		}
		if !isPinnedToTarget(ag, expectedFlat) {
			apierr.Conflict(w, fmt.Sprintf("agent %s is not pinned to expected flat Runtime Broker %s target %s (%s)",
				agentID, req.FlatBrokerID, req.FlatRuntimeTargetID, req.FlatRuntimeTargetType))
			return
		}
		toRevert = append(toRevert, agentID)
	}

	reverted := make([]string, 0, len(toRevert))
	for _, agentID := range toRevert {
		_, err := st.RestoreUnpinnedAgentPlacement(ctx, agentID, expectedFlat, legacyBrokerID)
		if err != nil {
			if errors.Is(err, store.ErrPinnedPlacementChanged) {
				ag, gerr := st.GetAgent(ctx, agentID)
				if gerr == nil && validateAgentAdoptable(ag) == nil && isUnpinnedOnBroker(ag, legacyBrokerID) {
					alreadyUnpinned = append(alreadyUnpinned, agentID)
					continue
				}
				apierr.Conflict(w, fmt.Sprintf("agent %s placement changed concurrently", agentID))
				return
			}
			if errors.Is(err, store.ErrNotFound) {
				apierr.NotFound(w, "Agent")
				return
			}
			apierr.WriteErrorFromErr(w, err, "")
			return
		}
		reverted = append(reverted, agentID)
	}

	apierr.WriteJSON(w, http.StatusOK, RollbackResponse{
		Reverted:        reverted,
		AlreadyUnpinned: alreadyUnpinned,
	})
}

func (h *Handlers) validateAndAuthorize(w http.ResponseWriter, r *http.Request, legacyBrokerID, site string) (Request, []string, bool) {
	actorID, ok := h.deps.RequireSessionCredential(w, r)
	if !ok {
		return Request{}, nil, false
	}

	var req Request
	if !apierr.DecodeJSON(w, r, &req) {
		return Request{}, nil, false
	}

	legacyBrokerID = strings.TrimSpace(legacyBrokerID)
	req.FlatBrokerID = strings.TrimSpace(req.FlatBrokerID)
	req.FlatRuntimeTargetID = strings.TrimSpace(req.FlatRuntimeTargetID)
	req.FlatRuntimeTargetType = strings.TrimSpace(req.FlatRuntimeTargetType)

	if legacyBrokerID == "" {
		apierr.BadRequest(w, "legacy broker ID is required")
		return Request{}, nil, false
	}
	if req.FlatBrokerID == "" || req.FlatRuntimeTargetID == "" || req.FlatRuntimeTargetType == "" {
		apierr.BadRequest(w, "flatBrokerId, flatRuntimeTargetId, and flatRuntimeTargetType are required")
		return Request{}, nil, false
	}
	if req.FlatBrokerID == legacyBrokerID {
		apierr.BadRequest(w, "flatBrokerId must differ from legacy broker ID")
		return Request{}, nil, false
	}
	if len(req.AgentIDs) == 0 {
		apierr.BadRequest(w, "agentIds must be non-empty")
		return Request{}, nil, false
	}

	seen := make(map[string]bool, len(req.AgentIDs))
	agentIDs := make([]string, 0, len(req.AgentIDs))
	for _, raw := range req.AgentIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			apierr.BadRequest(w, "agentIds must not contain empty values")
			return Request{}, nil, false
		}
		if !seen[id] {
			seen[id] = true
			agentIDs = append(agentIDs, id)
		}
	}

	ctx := r.Context()
	st := h.deps.Store()

	legacyBroker, err := st.GetRuntimeBroker(ctx, legacyBrokerID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.NotFound(w, "RuntimeBroker")
			return Request{}, nil, false
		}
		apierr.WriteErrorFromErr(w, err, "")
		return Request{}, nil, false
	}
	flatBroker, err := st.GetRuntimeBroker(ctx, req.FlatBrokerID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.NotFound(w, "RuntimeBroker")
			return Request{}, nil, false
		}
		apierr.WriteErrorFromErr(w, err, "")
		return Request{}, nil, false
	}

	// Enforce test-admin ownership constraint and broker.update on BOTH brokers.
	for _, b := range []*store.RuntimeBroker{legacyBroker, flatBroker} {
		if b.CreatedBy != actorID && h.deps.TestAdminPolicyRefuses(ctx, site) {
			apierr.Forbidden(w)
			return Request{}, nil, false
		}
		if !h.deps.AuthorizeBrokerUpdate(w, r, b) {
			return Request{}, nil, false
		}
	}

	if legacyBroker.RuntimeTarget != nil {
		apierr.Conflict(w, fmt.Sprintf("source Runtime Broker %s is already a flat Runtime Broker", legacyBrokerID))
		return Request{}, nil, false
	}
	if flatBroker.RuntimeTarget == nil {
		apierr.Conflict(w, fmt.Sprintf("target Runtime Broker %s is not a flat Runtime Broker", req.FlatBrokerID))
		return Request{}, nil, false
	}
	if flatBroker.RuntimeTarget.ID != req.FlatRuntimeTargetID || flatBroker.RuntimeTarget.Type != req.FlatRuntimeTargetType {
		apierr.Conflict(w, fmt.Sprintf("target Runtime Broker %s runtime target (%s, %s) does not match requested (%s, %s)",
			req.FlatBrokerID, flatBroker.RuntimeTarget.ID, flatBroker.RuntimeTarget.Type,
			req.FlatRuntimeTargetID, req.FlatRuntimeTargetType))
		return Request{}, nil, false
	}

	return req, agentIDs, true
}

func validateAgentAdoptable(ag *store.Agent) error {
	if ag == nil {
		return errors.New("agent not found")
	}
	if state.Phase(ag.Phase) != state.PhaseSuspended {
		return fmt.Errorf("agent phase is %q, must be %q", ag.Phase, state.PhaseSuspended)
	}
	if ag.StartClaimID != "" {
		return errors.New("agent holds an active start claim")
	}
	if ag.DeletionState != "" {
		return fmt.Errorf("agent holds an active deletion state (%s)", ag.DeletionState)
	}
	return nil
}

func isPinnedToTarget(ag *store.Agent, target store.PinnedPlacement) bool {
	return ag.RuntimeBrokerID == target.RuntimeBrokerID &&
		ag.PinnedRuntimeBrokerID == target.RuntimeBrokerID &&
		ag.PinnedRuntimeTargetID == target.RuntimeTargetID &&
		ag.PinnedRuntimeTargetType == target.RuntimeTargetType
}

func isUnpinnedOnBroker(ag *store.Agent, brokerID string) bool {
	return ag.RuntimeBrokerID == brokerID &&
		ag.PinnedRuntimeBrokerID == "" &&
		ag.PinnedRuntimeTargetID == ""
}
