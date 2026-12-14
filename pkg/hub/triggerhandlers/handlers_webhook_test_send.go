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
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// MaxTestSendRequestBodyBytes bounds the outer HTTP JSON body for
// POST /webhook-endpoints/{id}/test-send so endpoints configured up to
// MaxEndpointBodyBytes (1 MiB) fit cleanly while oversized requests fail with
// 413 Request Entity Too Large (test-events-and-simulate-design §3.3).
const MaxTestSendRequestBodyBytes = trigger.MaxEndpointBodyBytes + 16*1024

// TestSendWebhookEndpointRequest is the request body for
// POST /api/v1/projects/{projectId}/webhook-endpoints/{id}/test-send.
type TestSendWebhookEndpointRequest struct {
	Sample  string          `json:"sample,omitempty"`
	Type    string          `json:"type,omitempty"`
	Subject string          `json:"subject,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
	Confirm bool            `json:"confirm"`
}

// TestSendWebhookEndpoint handles
// POST /api/v1/projects/{projectId}/webhook-endpoints/{id}/test-send
// (catalog op webhookendpoint.testsend, BasePermission webhook_endpoint.send).
func (svc Service) TestSendWebhookEndpoint(w http.ResponseWriter, r *http.Request, projectID, endpointID string) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return
	}
	st := svc.d.Store()
	if st == nil {
		apierr.InternalError(w)
		return
	}
	ctx := r.Context()

	ep, err := st.GetWebhookEndpoint(ctx, endpointID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			apierr.NotFound(w, "Webhook endpoint")
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	if ep == nil || ep.ProjectID != projectID {
		apierr.NotFound(w, "Webhook endpoint")
		return
	}

	if !svc.d.AuthorizeWebhookEndpointRow(w, r, projectID, authzkernel.ActionSend, ep) {
		return
	}

	var req TestSendWebhookEndpointRequest
	limited := http.MaxBytesReader(w, r.Body, MaxTestSendRequestBodyBytes)
	dec := json.NewDecoder(limited)
	if err := dec.Decode(&req); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			apierr.WriteError(w, http.StatusRequestEntityTooLarge, apierr.ErrCodeInvalidRequest, "request body exceeds maximum size", nil)
			return
		}
		if errors.Is(err, io.EOF) {
			apierr.WriteError(w, http.StatusBadRequest, "confirmation_required", "confirm: true is required to send a live test event", nil)
			return
		}
		apierr.ValidationError(w, "invalid JSON request body", nil)
		return
	}
	if !req.Confirm {
		apierr.WriteError(w, http.StatusBadRequest, "confirmation_required", "confirm: true is required to send a live test event", nil)
		return
	}
	if ep.Status != store.WebhookEndpointStatusActive {
		apierr.WriteError(w, http.StatusConflict, "endpoint_disabled", "webhook endpoint is disabled", nil)
		return
	}

	maxBody := trigger.EffectiveMaxBodyBytes(ep.MaxBodyBytes)
	body, eventHdr, subjectHdr, resolveErr := trigger.ResolveWebhookTestInput(ep, source.Sample{
		Name:    req.Sample,
		Type:    req.Type,
		Subject: req.Subject,
		Payload: req.Payload,
	}, maxBody)
	if resolveErr != nil {
		switch {
		case errors.Is(resolveErr, trigger.ErrSimulatePayloadTooLarge):
			apierr.WriteError(w, http.StatusRequestEntityTooLarge, apierr.ErrCodeInvalidRequest, "payload too large", nil)
		case errors.Is(resolveErr, trigger.ErrSimulateInvalidPayload):
			apierr.WriteError(w, http.StatusBadRequest, "invalid_payload", resolveErr.Error(), nil)
		default:
			apierr.ValidationError(w, resolveErr.Error(), nil)
		}
		return
	}

	actorKind, actorID := svc.d.AuditActorPrincipal(ctx)
	testBy := ""
	if actorKind != "" && actorID != "" {
		testBy = actorKind + ":" + actorID
	} else if id := svc.identityFromContext(ctx); id != nil {
		testBy = id.Type() + ":" + id.ID()
	}

	res, dErr := svc.d.SendWebhookTest(ctx, trigger.TestSendRequest{
		Endpoint:      ep,
		Body:          body,
		EventHeader:   eventHdr,
		SubjectHeader: subjectHdr,
		TestBy:        testBy,
	})
	if dErr != nil {
		if dErr.RetryAfter != "" {
			w.Header().Set("Retry-After", dErr.RetryAfter)
		}
		apierr.WriteError(w, dErr.Status, dErr.Code, dErr.Message, nil)
		return
	}

	apierr.WriteJSON(w, http.StatusAccepted, trigger.IngressAcceptedResponse{
		EventID: res.EventID,
		Status:  res.Status,
	})
}
