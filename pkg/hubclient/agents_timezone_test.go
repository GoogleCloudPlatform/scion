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

package hubclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

func TestSendStructuredMessageWithOptions_ClientTimezone(t *testing.T) {
	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { _ = r.Body.Close() }()
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"message_id":"m1","status":"delivered"}`))
	}))
	defer srv.Close()

	client, err := New(srv.URL)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	msg := messages.NewInstruction("user:alice", "agent:dev", "hi")
	_, err = client.Agents().SendStructuredMessageWithOptions(context.Background(), "dev", msg, SendMessageOptions{
		ClientTimezone: "America/Los_Angeles",
	})
	if err != nil {
		t.Fatalf("SendStructuredMessageWithOptions: %v", err)
	}
	if got := captured["client_timezone"]; got != "America/Los_Angeles" {
		t.Errorf("client_timezone = %v, want America/Los_Angeles", got)
	}

	captured = nil
	_, err = client.Agents().SendStructuredMessageWithOptions(context.Background(), "dev", msg, SendMessageOptions{})
	if err != nil {
		t.Fatalf("SendStructuredMessageWithOptions empty: %v", err)
	}
	if _, present := captured["client_timezone"]; present {
		t.Errorf("expected client_timezone omitted when empty, got %v", captured["client_timezone"])
	}
}

func TestBroadcastMessageWithOptions_ClientTimezone(t *testing.T) {
	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { _ = r.Body.Close() }()
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"status":"accepted","total":1,"targeted":1}`))
	}))
	defer srv.Close()

	client, err := New(srv.URL)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	msg := messages.NewInstruction("user:alice", "", "hi all")
	msg.Broadcasted = true
	_, err = client.ProjectAgents("proj-1").BroadcastMessageWithOptions(context.Background(), msg, BroadcastOptions{
		ClientTimezone: "Europe/Berlin",
	})
	if err != nil {
		t.Fatalf("BroadcastMessageWithOptions: %v", err)
	}
	if got := captured["client_timezone"]; got != "Europe/Berlin" {
		t.Errorf("client_timezone = %v, want Europe/Berlin", got)
	}
}
