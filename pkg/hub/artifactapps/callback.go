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

package artifactapps

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/router"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// CallbackDeps supplies the Hub seams needed by HandleDeliverAppReference
// without importing pkg/hub.
type CallbackDeps struct {
	FeatureEnabled        func() bool
	ConduitEnabled        func() bool
	AuthenticatedBrokerID func(ctx context.Context) string
	ArtifactStore         func() artifacts.Store
	GetAgent              func(ctx context.Context, agentID string) (*store.Agent, error)
	PrepareAppDispatch    func(ctx context.Context, agentID, projectID string) (store.PrepareAppDispatchResult, error)
	RevalidateViewer      func(ctx context.Context, projectID, ownerAgentID string, snap artifacts.AppAuthoritySnapshot) (allowed bool, temporaryErr error)
	CallAgentControl      func(ctx context.Context, agentID, route string, payload []byte, timeout time.Duration) (status int, body []byte, err error)
	IsNotAdvertised       func(err error) bool
	OnRequestChanged      func(requestID string)
	Now                   func() time.Time
}

func writeCallbackOutcome(w http.ResponseWriter, status int, outcome string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(agentcontrol.AppReferenceResponse{Outcome: outcome})
}

// HandleDeliverAppReference serves the Conduit-only Runtime Broker callback:
// POST /api/v1/runtime-brokers/{brokerID}/agents/{agentID}/deliver-app-reference.
//
// It requires both hub.artifacts_apps and Conduit delivery enabled, authenticates
// the path broker identity and current agent assignment, validates every supplied
// field against authoritative storage, rechecks original viewer authority, owner,
// live run, hold, and lease deadline, atomically reserves relay_lease_id via
// Store.ReserveAppRequestRelay, and invokes the dedicated deliver-app-reference
// control RPC on the agent's Conduit session.
//
// It NEVER calls BindMessageDelivery, FinishMessageDelivery, UnbindMessageDelivery,
// chat ACK, creates a messages row, or sends a chat notification.
func HandleDeliverAppReference(w http.ResponseWriter, r *http.Request, brokerID, agentID string, deps CallbackDeps) {
	ctx := r.Context()
	now := time.Now().UTC()
	if deps.Now != nil {
		now = deps.Now().UTC()
	}

	// Require both hub.artifacts_apps and Conduit delivery enabled.
	if deps.FeatureEnabled == nil || !deps.FeatureEnabled() || deps.ConduitEnabled == nil || !deps.ConduitEnabled() {
		writeCallbackOutcome(w, http.StatusNotFound, agentcontrol.AppOutcomeInvalid)
		return
	}

	// Authenticate path broker identity.
	if deps.AuthenticatedBrokerID == nil || deps.AuthenticatedBrokerID(ctx) != brokerID || brokerID == "" {
		writeCallbackOutcome(w, http.StatusForbidden, agentcontrol.AppOutcomeInvalid)
		return
	}

	// Resolve agent and verify current broker assignment.
	if deps.GetAgent == nil || deps.ArtifactStore == nil || deps.ArtifactStore() == nil {
		writeCallbackOutcome(w, http.StatusServiceUnavailable, agentcontrol.AppOutcomeDeferred)
		return
	}
	agent, err := deps.GetAgent(ctx, agentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeCallbackOutcome(w, http.StatusNotFound, agentcontrol.AppOutcomePermanentFailure)
			return
		}
		writeCallbackOutcome(w, http.StatusServiceUnavailable, agentcontrol.AppOutcomeDeferred)
		return
	}
	if agent.RuntimeBrokerID != brokerID {
		writeCallbackOutcome(w, http.StatusForbidden, agentcontrol.AppOutcomeInvalid)
		return
	}

	// Strictly decode <= 4 KiB typed body.
	if r.Body == nil {
		writeCallbackOutcome(w, http.StatusBadRequest, agentcontrol.AppOutcomeInvalid)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, agentcontrol.MaxAppReferenceRequestBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeCallbackOutcome(w, http.StatusRequestEntityTooLarge, agentcontrol.AppOutcomeInvalid)
			return
		}
		writeCallbackOutcome(w, http.StatusBadRequest, agentcontrol.AppOutcomeInvalid)
		return
	}
	req, err := agentcontrol.DecodeBrokerAppReferenceRequest(body)
	if err == nil {
		err = req.Validate()
	}
	if err != nil {
		var se *agentcontrol.SizeError
		if errors.As(err, &se) {
			writeCallbackOutcome(w, http.StatusRequestEntityTooLarge, agentcontrol.AppOutcomeInvalid)
			return
		}
		writeCallbackOutcome(w, http.StatusBadRequest, agentcontrol.AppOutcomeInvalid)
		return
	}

	// Compare agent/project/run identity against authoritative agent record.
	if req.AgentID != agent.ID || req.ProjectID != agent.ProjectID {
		writeCallbackOutcome(w, http.StatusBadRequest, agentcontrol.AppOutcomeInvalid)
		return
	}
	if agent.Phase != "running" {
		writeCallbackOutcome(w, http.StatusNotFound, agentcontrol.AppOutcomePermanentFailure)
		return
	}
	if agent.RunID == "" || req.RunID != agent.RunID {
		writeCallbackOutcome(w, http.StatusConflict, agentcontrol.AppOutcomeDeferred)
		return
	}
	if !req.ExpiresAt.After(now) {
		writeCallbackOutcome(w, http.StatusRequestTimeout, agentcontrol.AppOutcomeDeferred)
		return
	}

	// Resolve request and version from authoritative artifact store.
	st := deps.ArtifactStore()
	appReq, err := st.GetAppRequest(ctx, req.ArtifactID, req.RequestID)
	if err != nil {
		if errors.Is(err, artifacts.ErrNotFound) {
			writeCallbackOutcome(w, http.StatusNotFound, agentcontrol.AppOutcomeInvalid)
			return
		}
		writeCallbackOutcome(w, http.StatusServiceUnavailable, agentcontrol.AppOutcomeDeferred)
		return
	}
	appVer, err := st.GetAppVersionByID(ctx, appReq.VersionID)
	if err != nil {
		if errors.Is(err, artifacts.ErrNotFound) {
			writeCallbackOutcome(w, http.StatusNotFound, agentcontrol.AppOutcomeInvalid)
			return
		}
		writeCallbackOutcome(w, http.StatusServiceUnavailable, agentcontrol.AppOutcomeDeferred)
		return
	}

	// Compare every supplied field against authoritative state.
	if appVer.DisabledAt != nil || appVer.ProjectID != req.ProjectID || appVer.OwnerAgentID != agent.ID {
		writeCallbackOutcome(w, http.StatusForbidden, agentcontrol.AppOutcomeInvalid)
		return
	}
	if appReq.TargetAgentID != agent.ID || appReq.ArtifactID != req.ArtifactID ||
		appReq.ID != req.RequestID || appReq.DeliveryID != req.DeliveryID {
		writeCallbackOutcome(w, http.StatusConflict, agentcontrol.AppOutcomeInvalid)
		return
	}
	if !appReq.Deadline.After(now) {
		writeCallbackOutcome(w, http.StatusGone, agentcontrol.AppOutcomePermanentFailure)
		return
	}
	if req.ExpiresAt.After(appReq.Deadline.Add(time.Second)) {
		writeCallbackOutcome(w, http.StatusBadRequest, agentcontrol.AppOutcomeInvalid)
		return
	}

	// Recheck original viewer authority under current policy before either
	// returning already-sent 200 or relaying to the harness.
	var snap artifacts.AppAuthoritySnapshot
	if appReq.AuthoritySnapshot == "" || json.Unmarshal([]byte(appReq.AuthoritySnapshot), &snap) != nil {
		writeCallbackOutcome(w, http.StatusForbidden, agentcontrol.AppOutcomeInvalid)
		return
	}
	if deps.RevalidateViewer != nil {
		allowed, tempErr := deps.RevalidateViewer(ctx, appVer.ProjectID, agent.ID, snap)
		if tempErr != nil {
			writeCallbackOutcome(w, http.StatusServiceUnavailable, agentcontrol.AppOutcomeDeferred)
			return
		}
		if !allowed {
			writeCallbackOutcome(w, http.StatusForbidden, agentcontrol.AppOutcomeInvalid)
			return
		}
	}

	// Recheck active hold, drain, idle suspension, and live run under the
	// atomic lockAgentForHold -> lockHoldMarker store seam.
	if deps.PrepareAppDispatch != nil {
		prep, perr := deps.PrepareAppDispatch(ctx, agent.ID, appVer.ProjectID)
		if perr != nil {
			if errors.Is(perr, store.ErrNotFound) {
				writeCallbackOutcome(w, http.StatusNotFound, agentcontrol.AppOutcomePermanentFailure)
				return
			}
			writeCallbackOutcome(w, http.StatusServiceUnavailable, agentcontrol.AppOutcomeDeferred)
			return
		}
		if !prep.Running {
			writeCallbackOutcome(w, http.StatusNotFound, agentcontrol.AppOutcomePermanentFailure)
			return
		}
		if prep.Held || !prep.Ready || prep.RunID != req.RunID || prep.RuntimeBrokerID != brokerID {
			writeCallbackOutcome(w, http.StatusServiceUnavailable, agentcontrol.AppOutcomeDeferred)
			return
		}
	}

	// Atomically reserve relay_lease_id under revision, claimed-state,
	// assignment, and unexpired predicates.
	alreadySent, newRev, rerr := st.ReserveAppRequestRelay(ctx, appReq.ID, req.DeliveryID, req.LeaseID, brokerID, req.RunID, now)
	switch {
	case errors.Is(rerr, artifacts.ErrAppRelayInFlight):
		writeCallbackOutcome(w, http.StatusConflict, agentcontrol.AppOutcomeInFlight)
		return
	case errors.Is(rerr, artifacts.ErrAppRequestExpired):
		writeCallbackOutcome(w, http.StatusGone, agentcontrol.AppOutcomePermanentFailure)
		return
	case errors.Is(rerr, artifacts.ErrNotFound):
		writeCallbackOutcome(w, http.StatusNotFound, agentcontrol.AppOutcomeInvalid)
		return
	case errors.Is(rerr, artifacts.ErrConflict):
		writeCallbackOutcome(w, http.StatusConflict, agentcontrol.AppOutcomeInvalid)
		return
	case rerr != nil:
		writeCallbackOutcome(w, http.StatusServiceUnavailable, agentcontrol.AppOutcomeDeferred)
		return
	case alreadySent:
		// Identical delivery already sent or answered under current authority.
		writeCallbackOutcome(w, http.StatusOK, agentcontrol.AppOutcomeAccepted)
		return
	}

	// Construct the dedicated deliver-app-reference RPC strictly from the
	// authoritative stored row. No lease or viewer fields enter the harness.
	notAfter := now.Add(agentcontrol.AppReferenceHubTimeout)
	if appReq.Deadline.Before(notAfter) {
		notAfter = appReq.Deadline
	}
	if appReq.LeaseUntil != nil && appReq.LeaseUntil.Before(notAfter) {
		notAfter = *appReq.LeaseUntil
	}
	if req.ExpiresAt.Before(notAfter) {
		notAfter = req.ExpiresAt
	}
	rpcReq := agentcontrol.DeliverAppReferenceRequest{
		V:              agentcontrol.AppReferenceVersion,
		BrokerID:       brokerID,
		RunID:          agent.RunID,
		ArtifactID:     appReq.ArtifactID,
		RequestID:      appReq.ID,
		DeliveryID:     appReq.DeliveryID,
		NotAfterUnixMS: notAfter.UnixMilli(),
	}
	payload, err := json.Marshal(rpcReq)
	if err != nil {
		writeCallbackOutcome(w, http.StatusInternalServerError, agentcontrol.AppOutcomeInvalid)
		return
	}

	if deps.CallAgentControl == nil {
		writeCallbackOutcome(w, http.StatusServiceUnavailable, agentcontrol.AppOutcomeDeferred)
		return
	}
	rpcStatus, rpcBody, rpcErr := deps.CallAgentControl(ctx, agent.ID, agentcontrol.RouteDeliverAppReference, payload, agentcontrol.AppReferenceHubTimeout)
	if rpcErr != nil {
		if errors.Is(rpcErr, router.ErrNoSession) || (deps.IsNotAdvertised != nil && deps.IsNotAdvertised(rpcErr)) {
			// Proven pre-send: no eligible Conduit session or route not advertised.
			writeCallbackOutcome(w, http.StatusServiceUnavailable, agentcontrol.AppOutcomeDeferred)
			return
		}
		// Post-send timeout or transport drop: ambiguous.
		writeCallbackOutcome(w, http.StatusGatewayTimeout, agentcontrol.AppOutcomeAmbiguous)
		return
	}

	agentResp, derr := agentcontrol.DecodeAppReferenceResponse(rpcBody)
	if derr != nil {
		writeCallbackOutcome(w, http.StatusBadGateway, agentcontrol.AppOutcomeAmbiguous)
		return
	}

	switch {
	case rpcStatus == http.StatusOK && agentResp.Outcome == agentcontrol.AppOutcomeAccepted:
		finishNow := time.Now().UTC()
		if deps.Now != nil {
			finishNow = deps.Now().UTC()
		}
		if updated, _ := st.MarkAppRequestSent(ctx, appReq.ID, req.LeaseID, newRev, finishNow); updated {
			if deps.OnRequestChanged != nil {
				deps.OnRequestChanged(appReq.ID)
			}
		}
		writeCallbackOutcome(w, http.StatusOK, agentcontrol.AppOutcomeAccepted)
	case rpcStatus == http.StatusUnprocessableEntity && agentResp.Outcome == agentcontrol.AppOutcomeNotReady:
		writeCallbackOutcome(w, http.StatusUnprocessableEntity, agentcontrol.AppOutcomeNotReady)
	case rpcStatus == http.StatusConflict && agentResp.Outcome == agentcontrol.AppOutcomeBusy:
		writeCallbackOutcome(w, http.StatusConflict, agentcontrol.AppOutcomeBusy)
	case rpcStatus == http.StatusConflict && agentResp.Outcome == agentcontrol.AppOutcomeInFlight:
		writeCallbackOutcome(w, http.StatusConflict, agentcontrol.AppOutcomeInFlight)
	case agentResp.Outcome == agentcontrol.AppOutcomeDeferred:
		writeCallbackOutcome(w, http.StatusServiceUnavailable, agentcontrol.AppOutcomeDeferred)
	case agentResp.Outcome == agentcontrol.AppOutcomeInvalid:
		writeCallbackOutcome(w, http.StatusConflict, agentcontrol.AppOutcomeInvalid)
	default:
		writeCallbackOutcome(w, http.StatusGatewayTimeout, agentcontrol.AppOutcomeAmbiguous)
	}
}
