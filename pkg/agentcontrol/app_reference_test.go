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

package agentcontrol

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestBrokerAppReferenceRequest_StrictSchema(t *testing.T) {
	valid := BrokerAppReferenceRequest{
		V:          AppReferenceVersion,
		ProjectID:  "proj-1",
		AgentID:    "agent-1",
		RunID:      "run-1",
		ArtifactID: "11111111-1111-4111-8111-111111111111",
		RequestID:  "22222222-2222-4222-8222-222222222222",
		DeliveryID: "del-1",
		LeaseID:    "lease-1",
		ExpiresAt:  time.Now().UTC().Add(time.Minute),
	}
	raw, err := json.Marshal(valid)
	if err != nil {
		t.Fatalf("marshal valid: %v", err)
	}
	decoded, err := DecodeBrokerAppReferenceRequest(raw)
	if err != nil {
		t.Fatalf("decode valid: %v", err)
	}
	if err := decoded.Validate(); err != nil {
		t.Fatalf("validate valid: %v", err)
	}

	// Reject oversized (>4 KiB).
	big := make([]byte, MaxAppReferenceRequestBytes+1)
	for i := range big {
		big[i] = ' '
	}
	var se *SizeError
	if _, err := DecodeBrokerAppReferenceRequest(big); !errors.As(err, &se) {
		t.Fatalf("expected SizeError for >4 KiB body, got %v", err)
	}

	// Reject unknown/mixed fields (text, keys, message_id, message_ids, url, op, route, operation).
	forbiddenFields := []string{"text", "keys", "message_id", "message_ids", "url", "op", "route", "operation", "viewer_id"}
	for _, field := range forbiddenFields {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		m[field] = "forbidden"
		b, _ := json.Marshal(m)
		if _, err := DecodeBrokerAppReferenceRequest(b); err == nil {
			t.Errorf("expected decode error for forbidden field %q", field)
		}
	}

	// Reject trailing JSON.
	if _, err := DecodeBrokerAppReferenceRequest(append(raw, []byte(`{}`)...)); err == nil {
		t.Fatal("expected error on trailing JSON value")
	}

	// Reject invalid version or non-UUID artifact/request IDs.
	bad := valid
	bad.V = 2
	if err := bad.Validate(); err == nil {
		t.Fatal("expected error on v=2")
	}
	bad = valid
	bad.ArtifactID = "not-a-uuid"
	if err := bad.Validate(); err == nil {
		t.Fatal("expected error on non-UUID artifact_id")
	}
	bad = valid
	bad.RequestID = "UPPERCASE-1111-4111-8111-111111111111"
	if err := bad.Validate(); err == nil {
		t.Fatal("expected error on non-canonical request_id")
	}
	bad = valid
	bad.ExpiresAt = time.Time{}
	if err := bad.Validate(); err == nil {
		t.Fatal("expected error on missing expires_at")
	}
}

func TestDeliverAppReferenceRequest_StrictSchemaAndNoLeaseOrViewer(t *testing.T) {
	valid := DeliverAppReferenceRequest{
		V:              AppReferenceVersion,
		BrokerID:       "broker-1",
		RunID:          "run-1",
		ArtifactID:     "11111111-1111-4111-8111-111111111111",
		RequestID:      "22222222-2222-4222-8222-222222222222",
		DeliveryID:     "del-1",
		NotAfterUnixMS: time.Now().Add(time.Minute).UnixMilli(),
	}
	raw, err := json.Marshal(valid)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeDeliverAppReferenceRequest(raw)
	if err != nil {
		t.Fatalf("decode valid: %v", err)
	}
	if err := decoded.Validate(); err != nil {
		t.Fatalf("validate valid: %v", err)
	}

	// Lease and viewer fields must never be accepted into the harness RPC.
	for _, field := range []string{"lease_id", "viewer_id", "text", "message_ids", "op"} {
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		m[field] = "x"
		b, _ := json.Marshal(m)
		if _, err := DecodeDeliverAppReferenceRequest(b); err == nil {
			t.Errorf("expected decode error for forbidden RPC field %q", field)
		}
	}
}

func TestAppReferenceResponse_OutcomeOnly(t *testing.T) {
	resp, err := DecodeAppReferenceResponse([]byte(`{"outcome":"accepted"}`))
	if err != nil || resp.Outcome != AppOutcomeAccepted {
		t.Fatalf("got (%+v, %v), want accepted", resp, err)
	}
	if _, err := DecodeAppReferenceResponse([]byte(`{"outcome":"accepted","extra":"nope"}`)); err == nil {
		t.Fatal("expected error for extra field in AppReferenceResponse")
	}
	if _, err := DecodeAppReferenceResponse([]byte(`{}`)); err == nil {
		t.Fatal("expected error for missing outcome")
	}
}

func TestRenderAppReferenceInstruction(t *testing.T) {
	artID := "11111111-1111-4111-8111-111111111111"
	reqID := "22222222-2222-4222-8222-222222222222"
	got, err := RenderAppReferenceInstruction(artID, reqID)
	if err != nil {
		t.Fatalf("RenderAppReferenceInstruction: %v", err)
	}
	wantCmd := "scion artifact app get " + artID + " " + reqID
	if !strings.Contains(got, wantCmd) {
		t.Fatalf("rendered instruction %q missing fetch command %q", got, wantCmd)
	}
	if _, err := RenderAppReferenceInstruction("bad;rm -rf /", reqID); err == nil {
		t.Fatal("expected error for non-UUID artifactID")
	}
	if _, err := RenderAppReferenceInstruction(artID, "bad"); err == nil {
		t.Fatal("expected error for non-UUID requestID")
	}
}

func TestOrdinaryChatDeliverRequest_StillRejectsMissingMessageIDs(t *testing.T) {
	text := "hello"
	req := DeliverRequest{
		V:          DeliverVersion,
		DeliveryID: "del-1",
		MessageIDs: nil,
		Op:         OpPaste,
		Text:       &text,
		DeadlineMS: 5000,
		SubmitKeys: []string{"Enter"},
	}
	var fe *FieldError
	if err := req.ValidateFromBroker(); !errors.As(err, &fe) || fe.Field != FieldMessageIDs {
		t.Fatalf("ordinary chat ValidateFromBroker must still reject missing MessageIDs, got %v", err)
	}
}
