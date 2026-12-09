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

package hub

import (
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestSubjectMatchesPattern(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		subject string
		want    bool
	}{
		{"exact match", "agent.123.status", "agent.123.status", true},
		{"no match different token", "agent.123.status", "agent.456.status", false},
		{"no match extra tokens", "agent.123", "agent.123.status", false},
		{"no match fewer tokens", "agent.123.status", "agent.123", false},
		{"star matches single token", "agent.*.status", "agent.123.status", true},
		{"star matches single token middle", "project.*.agent.status", "project.g1.agent.status", true},
		{"star does not match multiple tokens", "agent.*.status", "agent.123.456.status", false},
		{"gt matches remainder", "project.>", "project.g1.agent.status", true},
		{"gt matches single remaining", "project.>", "project.g1", true},
		{"gt does not match zero remaining", "project.>", "project", false},
		{"gt at start matches all", ">", "agent.123.status", true},
		{"empty pattern empty subject", "", "", true},
		{"combined star and literal", "agent.*.created", "agent.abc.created", true},
		{"combined star and literal no match", "agent.*.created", "agent.abc.deleted", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := subjectMatchesPattern(tt.pattern, tt.subject)
			if got != tt.want {
				t.Errorf("subjectMatchesPattern(%q, %q) = %v, want %v", tt.pattern, tt.subject, got, tt.want)
			}
		})
	}
}

func TestChannelEventPublisher_PublishAgentStatus(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	// Subscribe to agent-specific and project-scoped subjects
	agentCh, unsub1 := pub.Subscribe("agent.a1.status")
	defer unsub1()
	projectCh, unsub2 := pub.Subscribe("project.g1.agent.status")
	defer unsub2()

	agent := &store.Agent{
		ID:        "a1",
		ProjectID: "g1",
		Phase:     "running",
	}

	pub.PublishAgentStatus(context.Background(), agent)

	// Verify agent-specific event
	select {
	case evt := <-agentCh:
		if evt.Subject != "agent.a1.status" {
			t.Errorf("got subject %q, want %q", evt.Subject, "agent.a1.status")
		}
		var data AgentStatusEvent
		if err := json.Unmarshal(evt.Data, &data); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if data.AgentID != "a1" || data.Phase != "running" || data.ProjectID != "g1" {
			t.Errorf("unexpected event data: %+v", data)
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for agent event")
	}

	// Verify project-scoped event
	select {
	case evt := <-projectCh:
		if evt.Subject != "project.g1.agent.status" {
			t.Errorf("got subject %q, want %q", evt.Subject, "project.g1.agent.status")
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for project event")
	}
}

func TestChannelEventPublisher_PublishAgentStatus_IncludesTurnCounts(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	ch, unsub := pub.Subscribe("agent.a1.status")
	defer unsub()

	agent := &store.Agent{
		ID:                "a1",
		ProjectID:         "g1",
		Phase:             "running",
		Activity:          "thinking",
		CurrentTurns:      5,
		CurrentModelCalls: 12,
		StartedAt:         time.Date(2026, 3, 7, 10, 0, 0, 0, time.UTC),
	}

	pub.PublishAgentStatus(context.Background(), agent)

	select {
	case evt := <-ch:
		var data AgentStatusEvent
		if err := json.Unmarshal(evt.Data, &data); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if data.Detail == nil {
			t.Fatal("expected detail to be set")
		}
		if data.Detail.CurrentTurns != 5 {
			t.Errorf("got currentTurns=%d, want 5", data.Detail.CurrentTurns)
		}
		if data.Detail.CurrentModelCalls != 12 {
			t.Errorf("got currentModelCalls=%d, want 12", data.Detail.CurrentModelCalls)
		}
		if data.Detail.StartedAt == "" {
			t.Error("expected startedAt to be set")
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for agent event")
	}
}

// TestChannelEventPublisher_PublishAgentStatus_ClearedMessage checks that a
// cleared status message is sent as an explicit "" under an always-present
// detail (ptone/scion#4415), so the web's delta merge clears it.
func TestChannelEventPublisher_PublishAgentStatus_ClearedMessage(t *testing.T) {
	tests := []struct {
		name  string
		agent *store.Agent
	}{
		{
			// Every detail field is zero, as during provisioning and clone.
			name:  "before StartedAt",
			agent: &store.Agent{ID: "a1", ProjectID: "g1", Phase: "provisioning"},
		},
		{
			name: "after StartedAt",
			agent: &store.Agent{
				ID:           "a1",
				ProjectID:    "g1",
				Phase:        "running",
				CurrentTurns: 3,
				StartedAt:    time.Date(2026, 3, 7, 10, 0, 0, 0, time.UTC),
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pub := NewChannelEventPublisher()
			defer pub.Close()

			ch, unsub := pub.Subscribe("agent.a1.status")
			defer unsub()

			pub.PublishAgentStatus(context.Background(), tc.agent)

			select {
			case evt := <-ch:
				var raw map[string]json.RawMessage
				if err := json.Unmarshal(evt.Data, &raw); err != nil {
					t.Fatalf("unmarshal: %v", err)
				}
				detailJSON, ok := raw["detail"]
				if !ok || string(detailJSON) == "null" {
					t.Fatalf("detail missing or null in %s", evt.Data)
				}
				var detail map[string]json.RawMessage
				if err := json.Unmarshal(detailJSON, &detail); err != nil {
					t.Fatalf("unmarshal detail: %v", err)
				}
				msg, ok := detail["message"]
				if !ok {
					t.Fatalf("detail.message missing in %s", detailJSON)
				}
				if string(msg) != `""` {
					t.Errorf("detail.message = %s, want \"\"", msg)
				}
			case <-time.After(time.Second):
				t.Fatal("timeout waiting for agent event")
			}
		})
	}
}

func TestChannelEventPublisher_PublishAgentCreated(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	agentCh, unsub1 := pub.Subscribe("agent.a1.created")
	defer unsub1()
	projectCh, unsub2 := pub.Subscribe("project.g1.agent.created")
	defer unsub2()

	agent := &store.Agent{
		ID:              "a1",
		ProjectID:       "g1",
		ProjectSlug:     "my-project",
		Name:            "test-agent",
		Slug:            "test-agent",
		Template:        "claude",
		Phase:           "created",
		Activity:        "working",
		ContainerStatus: "running",
		Image:           "scion-claude:latest",
		Runtime:         "docker",
		RuntimeBrokerID: "b1",
		CreatedBy:       "user1",
	}

	pub.PublishAgentCreated(context.Background(), agent)

	select {
	case evt := <-agentCh:
		var data AgentCreatedEvent
		if err := json.Unmarshal(evt.Data, &data); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if data.AgentID != "a1" || data.ProjectSlug != "my-project" || data.Name != "test-agent" || data.Template != "claude" {
			t.Errorf("unexpected identity data: %+v", data)
		}
		if data.Phase != "created" || data.Activity != "working" || data.ContainerStatus != "running" {
			t.Errorf("unexpected status data: %+v", data)
		}
		if data.Image != "scion-claude:latest" || data.Runtime != "docker" || data.RuntimeBrokerID != "b1" {
			t.Errorf("unexpected runtime data: %+v", data)
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for agent created event")
	}

	select {
	case evt := <-projectCh:
		if evt.Subject != "project.g1.agent.created" {
			t.Errorf("got subject %q, want %q", evt.Subject, "project.g1.agent.created")
		}
		var data AgentCreatedEvent
		if err := json.Unmarshal(evt.Data, &data); err != nil {
			t.Fatalf("unmarshal project event: %v", err)
		}
		if data.ProjectSlug != "my-project" {
			t.Errorf("got projectSlug %q, want %q", data.ProjectSlug, "my-project")
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for project agent created event")
	}
}

// TestChannelEventPublisher_LaunchSnapshotAtPublishTime covers design §6
// H-4: "the event snapshot carries the values at publish time" --
// PublishAgentStatus and PublishAgentCreated compute Launch from the
// *store.Agent passed to them, not from some later read, so a caller that
// mutates its copy afterward cannot retroactively change what subscribers
// already received. Proven below by mutating agent.LaunchStep after both
// publish calls and asserting the already-received events still show the
// pre-mutation value.
func TestChannelEventPublisher_LaunchSnapshotAtPublishTime(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	statusCh, unsub1 := pub.Subscribe("agent.a1.status")
	defer unsub1()
	createdCh, unsub2 := pub.Subscribe("agent.a1.created")
	defer unsub2()

	deadline := time.Now().Add(90 * time.Second)
	agent := &store.Agent{
		ID: "a1", ProjectID: "g1", Phase: "provisioning",
		LaunchID: "L1", LaunchState: store.LaunchStateActive, LaunchKind: store.LaunchKindCreate,
		LaunchStep: "cloning", LaunchDeadline: deadline,
	}

	pub.PublishAgentStatus(context.Background(), agent)
	pub.PublishAgentCreated(context.Background(), agent)

	// Mutate the caller's copy after both publish calls. Since publish
	// marshals synchronously before returning (ChannelEventPublisher.publish),
	// this must have no effect on what was already sent to subscribers.
	agent.LaunchStep = "mutated-after-publish"

	select {
	case evt := <-statusCh:
		var data AgentStatusEvent
		if err := json.Unmarshal(evt.Data, &data); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if data.Launch == nil {
			t.Fatal("expected a launch snapshot on the status event")
		}
		if data.Launch.ID != "L1" || !data.Launch.Active || data.Launch.Step != "cloning" {
			t.Errorf("unexpected launch snapshot: %+v", data.Launch)
		}
		if data.Launch.Step == "mutated-after-publish" {
			t.Error("status event reflects a mutation made after PublishAgentStatus returned; snapshot isolation is broken")
		}
		if data.Launch.RemainingSeconds == nil || *data.Launch.RemainingSeconds <= 0 {
			t.Errorf("expected a positive remainingSeconds snapshot, got %v", data.Launch.RemainingSeconds)
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for agent status event")
	}

	select {
	case evt := <-createdCh:
		var data AgentCreatedEvent
		if err := json.Unmarshal(evt.Data, &data); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if data.Launch == nil || data.Launch.ID != "L1" {
			t.Errorf("expected a launch snapshot on the created event, got %+v", data.Launch)
		}
		if data.Launch != nil && data.Launch.Step == "mutated-after-publish" {
			t.Error("created event reflects a mutation made after PublishAgentCreated returned; snapshot isolation is broken")
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for agent created event")
	}
}

// TestChannelEventPublisher_NoLaunchOmitsLaunchField covers the "absent when
// there is no launch" half of H-4.
func TestChannelEventPublisher_NoLaunchOmitsLaunchField(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	statusCh, unsub := pub.Subscribe("agent.a1.status")
	defer unsub()

	pub.PublishAgentStatus(context.Background(), &store.Agent{ID: "a1", Phase: "running"})

	select {
	case evt := <-statusCh:
		if strings.Contains(string(evt.Data), `"launch"`) {
			t.Errorf("expected no launch field in the wire payload, got %s", evt.Data)
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for agent status event")
	}
}

func TestChannelEventPublisher_PublishAgentDeleted(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	agentCh, unsub1 := pub.Subscribe("agent.a1.deleted")
	defer unsub1()
	projectCh, unsub2 := pub.Subscribe("project.g1.agent.deleted")
	defer unsub2()

	pub.PublishAgentDeleted(context.Background(), "a1", "g1")

	select {
	case evt := <-agentCh:
		var data AgentDeletedEvent
		if err := json.Unmarshal(evt.Data, &data); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if data.AgentID != "a1" || data.ProjectID != "g1" {
			t.Errorf("unexpected event data: %+v", data)
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for agent deleted event")
	}

	select {
	case evt := <-projectCh:
		if evt.Subject != "project.g1.agent.deleted" {
			t.Errorf("got subject %q, want %q", evt.Subject, "project.g1.agent.deleted")
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for project agent deleted event")
	}
}

func TestChannelEventPublisher_PublishProjectCreated(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	ch, unsub := pub.Subscribe("project.g1.created")
	defer unsub()

	project := &store.Project{
		ID:   "g1",
		Name: "My Project",
		Slug: "my-project",
	}

	pub.PublishProjectCreated(context.Background(), project)

	select {
	case evt := <-ch:
		if evt.Subject != "project.g1.created" {
			t.Errorf("got subject %q, want %q", evt.Subject, "project.g1.created")
		}
		var data ProjectCreatedEvent
		if err := json.Unmarshal(evt.Data, &data); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if data.ProjectID != "g1" || data.Name != "My Project" || data.Slug != "my-project" {
			t.Errorf("unexpected event data: %+v", data)
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for project created event")
	}
}

func TestChannelEventPublisher_PublishUserMessage_FanOut(t *testing.T) {
	// Verify a single PublishUserMessage call fans out to all three
	// subjects: user.<recipient>.message, project.<project>.user.message,
	// and agent.<agent>.message (the last one is what the per-agent
	// Messages tab stream subscribes to).
	pub := NewChannelEventPublisher()
	defer pub.Close()

	userCh, unsubUser := pub.Subscribe("user.u1.message")
	defer unsubUser()
	projectCh, unsubProject := pub.Subscribe("project.g1.user.message")
	defer unsubProject()
	agentCh, unsubAgent := pub.Subscribe("agent.a1.message")
	defer unsubAgent()

	msg := &store.Message{
		ID:          "m1",
		ProjectID:   "g1",
		Sender:      "agent:coder",
		SenderID:    "a1",
		Recipient:   "user:alice",
		RecipientID: "u1",
		Msg:         "All done.",
		Type:        "assistant-reply",
		AgentID:     "a1",
		CreatedAt:   time.Now().UTC(),
	}

	pub.PublishUserMessage(context.Background(), msg, nil, nil)

	for name, ch := range map[string]<-chan Event{
		"user":    userCh,
		"project": projectCh,
		"agent":   agentCh,
	} {
		select {
		case evt := <-ch:
			var payload UserMessageEvent
			if err := json.Unmarshal(evt.Data, &payload); err != nil {
				t.Fatalf("%s: unmarshal: %v", name, err)
			}
			if payload.ID != "m1" || payload.AgentID != "a1" ||
				payload.RecipientID != "u1" || payload.Msg != "All done." {
				t.Errorf("%s: unexpected payload: %+v", name, payload)
			}
		case <-time.After(time.Second):
			t.Fatalf("%s: timeout waiting for user message event", name)
		}
	}
}

func TestChannelEventPublisher_PublishUserMessage_UserToAgent(t *testing.T) {
	// When the message direction is user→agent, only the per-agent
	// subject should fire. The user-inbox and project-level subjects
	// should NOT receive events because the recipient is an agent.
	pub := NewChannelEventPublisher()
	defer pub.Close()

	userCh, unsubUser := pub.Subscribe("user.a1.message")
	defer unsubUser()
	projectCh, unsubProject := pub.Subscribe("project.g1.user.message")
	defer unsubProject()
	agentCh, unsubAgent := pub.Subscribe("agent.a1.message")
	defer unsubAgent()

	msg := &store.Message{
		ID:          "m2",
		ProjectID:   "g1",
		Sender:      "user:alice",
		SenderID:    "u1",
		Recipient:   "agent:coder",
		RecipientID: "a1",
		Msg:         "Please fix the tests.",
		Type:        "instruction",
		AgentID:     "a1",
		CreatedAt:   time.Now().UTC(),
	}

	pub.PublishUserMessage(context.Background(), msg, nil, nil)

	// Agent channel should receive the event.
	select {
	case evt := <-agentCh:
		var payload UserMessageEvent
		if err := json.Unmarshal(evt.Data, &payload); err != nil {
			t.Fatalf("agent: unmarshal: %v", err)
		}
		if payload.ID != "m2" || payload.SenderID != "u1" || payload.Msg != "Please fix the tests." {
			t.Errorf("agent: unexpected payload: %+v", payload)
		}
	case <-time.After(time.Second):
		t.Fatal("agent: timeout waiting for user message event")
	}

	// User-inbox and project channels should NOT receive anything.
	select {
	case evt := <-userCh:
		t.Errorf("user channel should not receive user→agent messages, got: %s", evt.Data)
	case <-time.After(100 * time.Millisecond):
		// expected
	}
	select {
	case evt := <-projectCh:
		t.Errorf("project channel should not receive user→agent messages, got: %s", evt.Data)
	case <-time.After(100 * time.Millisecond):
		// expected
	}
}

func TestChannelEventPublisher_PublishUserMessage_AgentDM_FansOutToRecipientAndSender(t *testing.T) {
	// On agent-to-agent DMs, ExecuteAgentDM sets AgentID to the sender while
	// RecipientID holds the recipient. PublishUserMessage must fan out to both
	// agent.<sender>.message and agent.<recipient>.message without firing user
	// or project user-message subjects.
	pub := NewChannelEventPublisher()
	defer pub.Close()

	senderCh, unsubSender := pub.Subscribe("agent.a-sender.message")
	defer unsubSender()
	recipientCh, unsubRecipient := pub.Subscribe("agent.a-recipient.message")
	defer unsubRecipient()
	projectCh, unsubProject := pub.Subscribe("project.g1.user.message")
	defer unsubProject()

	msg := &store.Message{
		ID:          "m-dm",
		ProjectID:   "g1",
		Sender:      "agent:coord",
		SenderID:    "a-sender",
		Recipient:   "agent:worker",
		RecipientID: "a-recipient",
		Msg:         "please check status",
		Type:        "instruction",
		AgentID:     "a-sender",
		CreatedAt:   time.Now().UTC(),
	}

	pub.PublishUserMessage(context.Background(), msg, nil, nil)

	for name, ch := range map[string]<-chan Event{
		"sender":    senderCh,
		"recipient": recipientCh,
	} {
		select {
		case evt := <-ch:
			var payload UserMessageEvent
			if err := json.Unmarshal(evt.Data, &payload); err != nil {
				t.Fatalf("%s: unmarshal: %v", name, err)
			}
			if payload.ID != "m-dm" || payload.SenderID != "a-sender" || payload.RecipientID != "a-recipient" {
				t.Errorf("%s: unexpected payload: %+v", name, payload)
			}
		case <-time.After(time.Second):
			t.Fatalf("%s: timeout waiting for DM event", name)
		}
	}

	select {
	case evt := <-projectCh:
		t.Errorf("project user channel should not receive agent→agent DMs, got: %s", evt.Data)
	case <-time.After(100 * time.Millisecond):
		// expected
	}
}

func TestChannelEventPublisher_PublishUserMessage_Broadcasted(t *testing.T) {
	// Verify the Broadcasted field is carried through to the event payload.
	pub := NewChannelEventPublisher()
	defer pub.Close()

	ch, unsub := pub.Subscribe("agent.a1.message")
	defer unsub()

	msg := &store.Message{
		ID:          "m3",
		ProjectID:   "g1",
		Sender:      "user:alice",
		SenderID:    "u1",
		Recipient:   "agent:coder",
		RecipientID: "a1",
		Msg:         "Broadcast msg",
		Type:        "instruction",
		Broadcasted: true,
		AgentID:     "a1",
		CreatedAt:   time.Now().UTC(),
	}

	pub.PublishUserMessage(context.Background(), msg, nil, nil)

	select {
	case evt := <-ch:
		var payload UserMessageEvent
		if err := json.Unmarshal(evt.Data, &payload); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !payload.Broadcasted {
			t.Error("expected Broadcasted to be true in event payload")
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for event")
	}
}

func TestChannelEventPublisher_PublishBrokerConnected(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	ch1, unsub1 := pub.Subscribe("project.g1.broker.status")
	defer unsub1()
	ch2, unsub2 := pub.Subscribe("project.g2.broker.status")
	defer unsub2()

	pub.PublishBrokerConnected(context.Background(), "b1", "broker-1", []string{"g1", "g2"})

	for _, tc := range []struct {
		ch        <-chan Event
		projectID string
	}{
		{ch1, "g1"},
		{ch2, "g2"},
	} {
		select {
		case evt := <-tc.ch:
			var data BrokerProjectEvent
			if err := json.Unmarshal(evt.Data, &data); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if data.BrokerID != "b1" || data.ProjectID != tc.projectID || data.Status != "online" || data.BrokerName != "broker-1" {
				t.Errorf("unexpected event data for project %s: %+v", tc.projectID, data)
			}
		case <-time.After(time.Second):
			t.Fatalf("timeout waiting for broker connected event for project %s", tc.projectID)
		}
	}
}

func TestChannelEventPublisher_Backpressure(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	ch, unsub := pub.Subscribe("agent.>")
	defer unsub()

	agent := &store.Agent{
		ID:        "a1",
		ProjectID: "g1",
		Phase:     "running",
	}

	// Fill the buffer (capacity 64) and then some
	for i := 0; i < 100; i++ {
		pub.PublishAgentStatus(context.Background(), agent)
	}

	// Should not block — drain what we can
	count := 0
	for {
		select {
		case <-ch:
			count++
		default:
			goto done
		}
	}
done:
	// Buffer is 64, so we should get at most 64 events (only agent.a1.status matches)
	if count == 0 {
		t.Error("expected some events to be received")
	}
	if count > 64 {
		t.Errorf("received more events than buffer allows: %d", count)
	}
	// We sent 100 but buffer is 64, so some should have been dropped
	if count == 100 {
		t.Error("expected some events to be dropped due to backpressure")
	}
}

func TestChannelEventPublisher_SubscribeUnsubscribe(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	ch, unsub := pub.Subscribe("agent.a1.status")

	agent := &store.Agent{
		ID:        "a1",
		ProjectID: "g1",
		Phase:     "running",
	}

	// Should receive before unsub
	pub.PublishAgentStatus(context.Background(), agent)
	select {
	case <-ch:
		// ok
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for event before unsub")
	}

	// Unsubscribe
	unsub()

	// Should NOT receive after unsub
	pub.PublishAgentStatus(context.Background(), agent)

	select {
	case _, ok := <-ch:
		if ok {
			t.Error("received event after unsubscribe")
		}
	case <-time.After(100 * time.Millisecond):
		// Expected: no event received
	}
}

func TestChannelEventPublisher_Close(t *testing.T) {
	pub := NewChannelEventPublisher()

	ch, _ := pub.Subscribe("agent.>")

	pub.Close()

	// Channel should be closed
	_, ok := <-ch
	if ok {
		t.Error("expected channel to be closed after Close()")
	}

	// Double close should not panic
	pub.Close()
}

func TestChannelEventPublisher_SubscribeAfterClose(t *testing.T) {
	pub := NewChannelEventPublisher()
	pub.Close()

	ch, unsub := pub.Subscribe("agent.>")
	defer unsub()

	// Calling Close() again is a no-op because p.closed is already true.
	pub.Close()

	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("expected closed channel from Subscribe after Close()")
		}
	default:
		t.Fatal("Subscribe after Close() returned an open channel that would block readers")
	}

	// Unsubscribe must be a safe no-op and no subscriber should remain registered.
	unsub()
	pub.mu.RLock()
	remaining := len(pub.subscribers["agent.>"])
	pub.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("expected 0 registered subscribers after Close(), got %d", remaining)
	}
}

func TestChannelEventPublisher_SubscribeConcurrentWithClose(t *testing.T) {
	const workers = 16
	pub := NewChannelEventPublisher()

	start := make(chan struct{})
	chs := make([]<-chan Event, workers)
	unsubs := make([]func(), workers)

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			chs[idx], unsubs[idx] = pub.Subscribe("agent.>")
		}(i)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		pub.Close()
	}()

	close(start)
	wg.Wait()

	for i, ch := range chs {
		select {
		case _, ok := <-ch:
			if ok {
				t.Fatalf("subscriber %d channel still open with value after Close()", i)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("subscriber %d channel was not closed after Close()", i)
		}
		unsubs[i]()
	}
}

func TestChannelEventPublisher_WildcardSubscription(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	// Subscribe to all project events with >
	ch, unsub := pub.Subscribe("project.>")
	defer unsub()

	project := &store.Project{
		ID:   "g1",
		Name: "Test",
		Slug: "test",
	}

	pub.PublishProjectCreated(context.Background(), project)

	select {
	case evt := <-ch:
		if evt.Subject != "project.g1.created" {
			t.Errorf("got subject %q, want %q", evt.Subject, "project.g1.created")
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for wildcard event")
	}
}

func TestChannelEventPublisher_PublishNotification(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	userCh, unsubUser := pub.Subscribe("user.u1.notification")
	defer unsubUser()
	broadcastCh, unsubBroadcast := pub.Subscribe("notification.>", "project.g1.notification")
	defer unsubBroadcast()

	notif := &store.Notification{
		ID:           "n1",
		AgentID:      "a1",
		ProjectID:    "g1",
		SubscriberID: "u1",
		Status:       "COMPLETED",
		Message:      "test-agent has reached a state of COMPLETED",
		CreatedAt:    time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC),
	}

	pub.PublishNotification(context.Background(), notif)

	// Notifications without a SubscriberID are dropped.
	unaddressed := *notif
	unaddressed.SubscriberID = ""
	pub.PublishNotification(context.Background(), &unaddressed)

	select {
	case evt := <-userCh:
		if evt.Subject != "user.u1.notification" {
			t.Errorf("got subject %q, want %q", evt.Subject, "user.u1.notification")
		}
		var data UserNotificationEvent
		if err := json.Unmarshal(evt.Data, &data); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if data.ID != "n1" {
			t.Errorf("got ID %q, want %q", data.ID, "n1")
		}
		if data.AgentID != "a1" {
			t.Errorf("got AgentID %q, want %q", data.AgentID, "a1")
		}
		if data.ProjectID != "g1" {
			t.Errorf("got ProjectID %q, want %q", data.ProjectID, "g1")
		}
		if data.SubscriberID != "u1" {
			t.Errorf("got SubscriberID %q, want %q", data.SubscriberID, "u1")
		}
		if data.Status != "COMPLETED" {
			t.Errorf("got Status %q, want %q", data.Status, "COMPLETED")
		}
		if data.Message != "test-agent has reached a state of COMPLETED" {
			t.Errorf("got Message %q, want expected message", data.Message)
		}
		if data.CreatedAt != "2026-03-01T12:00:00.000Z" {
			t.Errorf("got CreatedAt %q, want %q", data.CreatedAt, "2026-03-01T12:00:00.000Z")
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for notification event")
	}

	select {
	case evt := <-broadcastCh:
		t.Fatalf("unexpected event on %q", evt.Subject)
	case <-time.After(100 * time.Millisecond):
	}
}

// TestChannelEventPublisher_NoLegacyGroveSubjects guards a cross-project SSE
// invariant: grove.<projectId>.* must never be published. That subject would
// duplicate the authorized project.<projectId>.* subjects without SSE
// subject authorization covering the "grove" namespace, so anything sent
// there is readable by any authenticated session regardless of project
// membership (default-deny authorization for unrecognized namespaces is
// covered separately in pkg/hub/sse_default_deny_test.go). This test
// subscribes to the wildcard grove.> pattern and asserts nothing is ever
// delivered there, across every event type a project can publish.
func TestChannelEventPublisher_NoLegacyGroveSubjects(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	groveCh, unsub := pub.Subscribe("grove.>")
	defer unsub()

	ctx := context.Background()
	pub.PublishAgentStatus(ctx, &store.Agent{ID: "a1", ProjectID: "g1", Phase: "running"})
	pub.PublishAgentCreated(ctx, &store.Agent{ID: "a1", ProjectID: "g1"})
	pub.PublishAgentDeleted(ctx, "a1", "g1")
	pub.PublishAgentPorts(ctx, &store.Agent{ID: "a1", ProjectID: "g1"})
	pub.PublishProjectCreated(ctx, &store.Project{ID: "g1", Name: "Project"})
	pub.PublishProjectUpdated(ctx, &store.Project{ID: "g1", Name: "Project"})
	pub.PublishProjectDeleted(ctx, "g1")
	pub.PublishBrokerConnected(ctx, "b1", "broker-one", []string{"g1"})
	pub.PublishBrokerDisconnected(ctx, "b1", []string{"g1"})
	pub.PublishNotification(ctx, &store.Notification{ID: "n1", ProjectID: "g1", Status: "COMPLETED"})
	pub.PublishUserMessage(ctx, &store.Message{
		ID: "m1", ProjectID: "g1", Sender: "agent:a1", SenderID: "a1",
		Recipient: "user:alice", RecipientID: "u1", Msg: "secret", Type: "assistant-reply",
		CreatedAt: time.Now().UTC(),
	}, nil, nil)

	select {
	case evt := <-groveCh:
		t.Fatalf("legacy grove.* subject must not be published, got %q", evt.Subject)
	default:
		// Expected: nothing was published on grove.>.
	}
}

// TestChannelEventPublisher_PayloadsCarryProjectIDNotGroveID verifies every
// event payload struct that identifies a project marshals it as "projectId"
// and never emits a "groveId" key.
func TestChannelEventPublisher_PayloadsCarryProjectIDNotGroveID(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	ch, unsub := pub.Subscribe(">")
	defer unsub()

	ctx := context.Background()
	pub.PublishAgentStatus(ctx, &store.Agent{ID: "a1", ProjectID: "p1", Phase: "running"})
	pub.PublishAgentCreated(ctx, &store.Agent{ID: "a1", ProjectID: "p1"})
	pub.PublishAgentDeleted(ctx, "a1", "p1")
	pub.PublishAgentPorts(ctx, &store.Agent{ID: "a1", ProjectID: "p1"})
	pub.PublishProjectCreated(ctx, &store.Project{ID: "p1", Name: "Project"})
	pub.PublishProjectUpdated(ctx, &store.Project{ID: "p1", Name: "Project"})
	pub.PublishProjectDeleted(ctx, "p1")
	pub.PublishBrokerConnected(ctx, "b1", "broker-one", []string{"p1"})
	pub.PublishBrokerDisconnected(ctx, "b1", []string{"p1"})
	pub.PublishNotification(ctx, &store.Notification{ID: "n1", ProjectID: "p1", SubscriberID: "u1", Status: "COMPLETED"})
	pub.PublishUserMessage(ctx, &store.Message{
		ID: "m1", ProjectID: "p1", Sender: "agent:a1", SenderID: "a1",
		Recipient: "user:alice", RecipientID: "u1", Msg: "hi", Type: "assistant-reply",
		CreatedAt: time.Now().UTC(),
	}, nil, nil)

	drain := func() []Event {
		var got []Event
		for {
			select {
			case evt := <-ch:
				got = append(got, evt)
			case <-time.After(100 * time.Millisecond):
				return got
			}
		}
	}

	// Every one of the calls above carries a project identity, so every
	// resulting event must carry "projectId" — there is no payload above
	// that legitimately omits it. Asserting the exact subject multiset
	// means a dropped publish can't hide behind another one that still
	// lands.
	wantSubjects := []string{
		"agent.a1.status", "project.p1.agent.status",
		"agent.a1.created", "project.p1.agent.created",
		"agent.a1.deleted", "project.p1.agent.deleted",
		"agent.a1.ports", "project.p1.agent.ports",
		"project.p1.created",
		"project.p1.updated",
		"project.p1.deleted",
		"project.p1.broker.status", "project.p1.broker.status",
		"user.u1.notification",
		"agent.a1.message", "user.u1.message", "project.p1.user.message",
	}

	events := drain()
	gotSubjects := make([]string, len(events))
	for i, evt := range events {
		gotSubjects[i] = evt.Subject
	}
	sort.Strings(gotSubjects)
	wantSorted := append([]string(nil), wantSubjects...)
	sort.Strings(wantSorted)
	if !reflect.DeepEqual(gotSubjects, wantSorted) {
		t.Fatalf("published subjects = %v, want %v", gotSubjects, wantSorted)
	}

	for _, evt := range events {
		var m map[string]interface{}
		if err := json.Unmarshal(evt.Data, &m); err != nil {
			t.Fatalf("%s: unmarshal: %v", evt.Subject, err)
		}
		if _, ok := m["groveId"]; ok {
			t.Errorf("%s: payload must not contain groveId, got %s", evt.Subject, evt.Data)
		}
		got, ok := m["projectId"]
		if !ok {
			t.Errorf("%s: payload must contain projectId, got %s", evt.Subject, evt.Data)
			continue
		}
		if got != "p1" {
			t.Errorf("%s: projectId = %v, want %q", evt.Subject, got, "p1")
		}
	}
}

func TestNoopEventPublisher(t *testing.T) {
	var pub noopEventPublisher
	ctx := context.Background()

	// None of these should panic
	pub.PublishAgentStatus(ctx, &store.Agent{})
	pub.PublishAgentCreated(ctx, &store.Agent{})
	pub.PublishAgentDeleted(ctx, "", "")
	pub.PublishProjectCreated(ctx, &store.Project{})
	pub.PublishProjectUpdated(ctx, &store.Project{})
	pub.PublishProjectDeleted(ctx, "")
	pub.PublishBrokerConnected(ctx, "", "", nil)
	pub.PublishBrokerDisconnected(ctx, "", nil)
	pub.PublishBrokerStatus(ctx, "", "")
	pub.PublishNotification(ctx, &store.Notification{})
	pub.PublishChatTopicEvent(ctx, "proj1", "created", WebChatTopic{})
	pub.Close()
}

// --- Wave-2: PublishUserMessage chat subject fan-out ---

func TestPublishUserMessage_ChatMessageSubject(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	// Subscribe to the project chat.message subject.
	ch, unsub := pub.Subscribe("project.proj1.chat.message")
	defer unsub()

	topicUUID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	msg := &store.Message{
		ID:             "msg-1",
		ProjectID:      "proj1",
		Sender:         "agent:coder",
		SenderID:       "agent-uuid-1",
		Recipient:      "user:alice",
		RecipientID:    "user-uuid-1",
		Msg:            "hello from agent",
		Type:           "assistant-reply",
		Channel:        "web",
		ConversationID: "conv-topic-1",
		CreatedAt:      time.Now(),
	}
	pub.SetConversationResolver(func(_ context.Context, _ string) (string, string) {
		return "group", topicUUID
	})

	pub.PublishUserMessage(context.Background(), msg, nil, nil)

	// Should receive on project.proj1.chat.message
	select {
	case evt := <-ch:
		if evt.Subject != "project.proj1.chat.message" {
			t.Errorf("expected subject project.proj1.chat.message, got %s", evt.Subject)
		}
		var payload UserMessageEvent
		if err := json.Unmarshal(evt.Data, &payload); err != nil {
			t.Fatalf("failed to unmarshal event: %v", err)
		}
		if payload.ThreadID != topicUUID {
			t.Errorf("expected threadId %s, got %s", topicUUID, payload.ThreadID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for chat.message event")
	}
}

func TestPublishUserMessage_NoChatMessageForDM(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	ch, unsub := pub.Subscribe("project.proj1.chat.message")
	defer unsub()

	// DM thread_id should NOT produce a project.*.chat.message event.
	msg := &store.Message{
		ID:             "msg-2",
		ProjectID:      "proj1",
		Sender:         "agent:coder",
		SenderID:       "agent-uuid-1",
		Recipient:      "user:alice",
		RecipientID:    "user-uuid-1",
		Msg:            "DM message",
		Type:           "assistant-reply",
		Channel:        "web",
		ConversationID: "conv-dm-1",
		CreatedAt:      time.Now(),
	}
	pub.SetConversationResolver(func(_ context.Context, _ string) (string, string) {
		return "direct", "dm:agent:agent-uuid-1:user:user-uuid-1"
	})

	pub.PublishUserMessage(context.Background(), msg, nil, nil, WithChatConversationKind("direct"))

	select {
	case evt := <-ch:
		t.Fatalf("DM should not produce chat.message event, got: %s", evt.Subject)
	case <-time.After(100 * time.Millisecond):
		// Expected: no event.
	}
}

func TestPublishUserMessage_NoChatMessageForLegacyThread(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	ch, unsub := pub.Subscribe("project.proj1.chat.message")
	defer unsub()

	// Legacy agent:<slug> thread_id should NOT produce chat.message.
	msg := &store.Message{
		ID:             "msg-3",
		ProjectID:      "proj1",
		Sender:         "agent:coder",
		SenderID:       "agent-uuid-1",
		Recipient:      "user:alice",
		RecipientID:    "user-uuid-1",
		Msg:            "legacy",
		Type:           "assistant-reply",
		Channel:        "web",
		ConversationID: "conv-legacy-1",
		CreatedAt:      time.Now(),
	}
	pub.SetConversationResolver(func(_ context.Context, _ string) (string, string) {
		return "group", "agent:coder"
	})

	pub.PublishUserMessage(context.Background(), msg, nil, nil)

	select {
	case evt := <-ch:
		t.Fatalf("legacy thread_id should not produce chat.message event, got: %s", evt.Subject)
	case <-time.After(100 * time.Millisecond):
		// Expected: no event.
	}
}

func TestPublishUserMessage_NoChatMessageForNonWebChannel(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	ch, unsub := pub.Subscribe("project.proj1.chat.message")
	defer unsub()

	msg := &store.Message{
		ID:             "msg-4",
		ProjectID:      "proj1",
		Sender:         "agent:coder",
		SenderID:       "agent-uuid-1",
		Recipient:      "user:alice",
		RecipientID:    "user-uuid-1",
		Msg:            "discord message",
		Type:           "assistant-reply",
		Channel:        "discord",
		ConversationID: "conv-discord-1",
		CreatedAt:      time.Now(),
	}
	pub.SetConversationResolver(func(_ context.Context, _ string) (string, string) {
		return "group", "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	})

	pub.PublishUserMessage(context.Background(), msg, nil, nil)

	select {
	case evt := <-ch:
		t.Fatalf("non-web channel should not produce chat.message event, got: %s", evt.Subject)
	case <-time.After(100 * time.Millisecond):
		// Expected: no event.
	}
}

// TestPublishUserMessage_DispatchFailureFields covers nc-delivery-unreachable
// review R2 Consider 1: PublishUserMessage must populate
// DispatchFailureReason/DispatchFailureCode on the event for a failed row
// with the agent_unreachable reason prefix, and must omit both for a
// dispatched row. Without this, dropping the four lines in
// PublishUserMessage or renaming the "Agent unreachable" prefix would leave
// every other test green.
func TestPublishUserMessage_DispatchFailureFields(t *testing.T) {
	unreachableReason := "Agent unreachable"
	deletedReason := agentDeletedReason
	// Round 4, item 5: a stale reason left over from a prior failed attempt
	// (e.g. a retried row that later dispatched). If PublishUserMessage
	// dropped its `DispatchState == failed` gate and instead populated the
	// event fields whenever DispatchFailureReason is non-nil, this case would
	// still pass with a nil reason. A stale non-nil reason on a dispatched
	// row proves the state check — not just a nil check — gates the fields.
	staleReason := "Agent unreachable (suspended)"

	tests := []struct {
		name          string
		dispatchState string
		failureReason *string
		wantReason    string
		wantCode      string
	}{
		{
			name:          "failed row with agent_unreachable reason",
			dispatchState: store.MessageDispatchFailed,
			failureReason: &unreachableReason,
			wantReason:    unreachableReason,
			wantCode:      dispatchFailureCodeAgentUnreachable,
		},
		{
			name:          "failed row with deleted agent reason",
			dispatchState: store.MessageDispatchFailed,
			failureReason: &deletedReason,
			wantReason:    deletedReason,
			wantCode:      dispatchFailureCodeAgentUnreachable,
		},
		{
			name:          "dispatched row omits both fields despite a stale failure reason",
			dispatchState: store.MessageDispatchDispatched,
			failureReason: &staleReason,
			wantReason:    "",
			wantCode:      "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pub := NewChannelEventPublisher()
			defer pub.Close()

			ch, unsub := pub.Subscribe("agent.agent-uuid-1.message")
			defer unsub()

			msg := &store.Message{
				ID:                    "msg-dispatch-fields",
				ProjectID:             "proj1",
				Sender:                "user:alice",
				SenderID:              "user-uuid-1",
				Recipient:             "agent:coder",
				RecipientID:           "agent-uuid-1",
				AgentID:               "agent-uuid-1",
				Msg:                   "hello",
				Type:                  "chat",
				Channel:               "web",
				ConversationID:        "conv-fail-1",
				CreatedAt:             time.Now(),
				DispatchState:         tt.dispatchState,
				DispatchFailureReason: tt.failureReason,
			}
			pub.SetConversationResolver(func(_ context.Context, _ string) (string, string) {
				return "group", "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
			})

			pub.PublishUserMessage(context.Background(), msg, nil, nil)

			select {
			case evt := <-ch:
				var payload UserMessageEvent
				if err := json.Unmarshal(evt.Data, &payload); err != nil {
					t.Fatalf("failed to unmarshal event: %v", err)
				}
				if payload.DispatchFailureReason != tt.wantReason {
					t.Errorf("DispatchFailureReason = %q, want %q", payload.DispatchFailureReason, tt.wantReason)
				}
				if payload.DispatchFailureCode != tt.wantCode {
					t.Errorf("DispatchFailureCode = %q, want %q", payload.DispatchFailureCode, tt.wantCode)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for agent.message event")
			}
		})
	}
}

// --- Wave-2: PublishChatTopicEvent ---

func TestPublishChatTopicEvent(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	ch, unsub := pub.Subscribe("project.proj1.chat.topic")
	defer unsub()

	topic := WebChatTopic{
		ID:        "topic-1",
		ProjectID: "proj1",
		Name:      "general",
		IsGeneral: true,
		CreatedBy: "user1",
		CreatedAt: time.Now(),
	}

	pub.PublishChatTopicEvent(context.Background(), "proj1", "created", topic)

	select {
	case evt := <-ch:
		if evt.Subject != "project.proj1.chat.topic" {
			t.Errorf("expected subject project.proj1.chat.topic, got %s", evt.Subject)
		}
		var payload TopicEvent
		if err := json.Unmarshal(evt.Data, &payload); err != nil {
			t.Fatalf("failed to unmarshal event: %v", err)
		}
		if payload.Action != "created" {
			t.Errorf("expected action created, got %s", payload.Action)
		}
		if payload.Topic.ID != "topic-1" {
			t.Errorf("expected topic ID topic-1, got %s", payload.Topic.ID)
		}
		if payload.ActorKind != "" || payload.ActorID != "" {
			t.Errorf("expected empty actor for background ctx, got kind=%q id=%q", payload.ActorKind, payload.ActorID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for chat.topic event")
	}
}

func TestPublishChatTopicEvent_ActorFromContext(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	ch, unsub := pub.Subscribe("project.proj1.chat.topic")
	defer unsub()

	topic := WebChatTopic{
		ID:        "topic-1",
		ProjectID: "proj1",
		Name:      "general",
	}

	// 1. Authenticated user identity in context populates actorKind/actorId.
	userCtx := contextWithIdentity(context.Background(), NewAuthenticatedUser("user-42", "u@example.com", "User 42", "member", "web"))
	pub.PublishChatTopicEvent(userCtx, "proj1", "updated", topic)

	select {
	case evt := <-ch:
		var payload TopicEvent
		if err := json.Unmarshal(evt.Data, &payload); err != nil {
			t.Fatalf("failed to unmarshal event: %v", err)
		}
		if payload.ActorKind != "user" || payload.ActorID != "user-42" {
			t.Errorf("expected user/user-42, got %q/%q", payload.ActorKind, payload.ActorID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for user-attributed chat.topic event")
	}

	// 2. Explicit system actor override takes precedence over ambient identity.
	sysCtx := withTopicEventActor(userCtx, "system", defaultAgentSystemActorAgentDeleted)
	pub.PublishChatTopicEvent(sysCtx, "proj1", "updated", topic)

	select {
	case evt := <-ch:
		var payload TopicEvent
		if err := json.Unmarshal(evt.Data, &payload); err != nil {
			t.Fatalf("failed to unmarshal event: %v", err)
		}
		if payload.ActorKind != "system" || payload.ActorID != defaultAgentSystemActorAgentDeleted {
			t.Errorf("expected system/%s, got %q/%q", defaultAgentSystemActorAgentDeleted, payload.ActorKind, payload.ActorID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for system-attributed chat.topic event")
	}
}

// --- Wave-2 W4: DM SSE subject publish ---

func TestPublishUserMessage_DMChatSubject(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	agentUUID := "aaaaaaaa-1111-2222-3333-444444444444"
	userUUID := "bbbbbbbb-5555-6666-7777-888888888888"
	dmKey := "dm:agent:" + agentUUID + ":user:" + userUUID

	// Subscribe to both participants' DM subjects.
	chAgent, unsubA := pub.Subscribe("user." + agentUUID + ".chat.dm")
	defer unsubA()
	chUser, unsubU := pub.Subscribe("user." + userUUID + ".chat.dm")
	defer unsubU()

	// Should NOT produce a project.*.chat.message event for DMs.
	chProject, unsubP := pub.Subscribe("project.proj1.chat.message")
	defer unsubP()

	msg := &store.Message{
		ID:             "dm-msg-1",
		ProjectID:      "proj1",
		Sender:         "user:alice@example.com",
		SenderID:       userUUID,
		Recipient:      "agent:coder",
		RecipientID:    agentUUID,
		Msg:            "hello agent",
		Type:           "instruction",
		Channel:        "web",
		ConversationID: "conv-agent-dm-1",
		CreatedAt:      time.Now(),
	}
	pub.SetConversationResolver(func(_ context.Context, _ string) (string, string) {
		return "direct", dmKey
	})

	pub.PublishUserMessage(context.Background(), msg, nil, nil, WithChatConversationKind("direct"))

	// Should receive on user.{agentUUID}.chat.dm
	select {
	case evt := <-chAgent:
		if evt.Subject != "user."+agentUUID+".chat.dm" {
			t.Errorf("expected subject user.%s.chat.dm, got %s", agentUUID, evt.Subject)
		}
		var payload UserMessageEvent
		if err := json.Unmarshal(evt.Data, &payload); err != nil {
			t.Fatalf("failed to unmarshal agent-side DM event: %v", err)
		}
		if payload.ThreadID != dmKey {
			t.Errorf("expected threadId %s, got %s", dmKey, payload.ThreadID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for agent-side DM event")
	}

	// Should receive on user.{userUUID}.chat.dm
	select {
	case evt := <-chUser:
		if evt.Subject != "user."+userUUID+".chat.dm" {
			t.Errorf("expected subject user.%s.chat.dm, got %s", userUUID, evt.Subject)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for user-side DM event")
	}

	// Should NOT produce a project-scoped chat.message event for DMs.
	select {
	case evt := <-chProject:
		t.Fatalf("DM should not produce project.*.chat.message event, got: %s", evt.Subject)
	case <-time.After(100 * time.Millisecond):
		// Expected: no event.
	}
}

func TestPublishUserMessage_UserDM_BothSidesReceive(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	user1 := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	user2 := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	dmKey := "dm:user:" + user1 + ":user:" + user2

	ch1, unsub1 := pub.Subscribe("user." + user1 + ".chat.dm")
	defer unsub1()
	ch2, unsub2 := pub.Subscribe("user." + user2 + ".chat.dm")
	defer unsub2()

	msg := &store.Message{
		ID:             "dm-msg-2",
		ProjectID:      "",
		Sender:         "user:alice@example.com",
		SenderID:       user1,
		Recipient:      "user:bob@example.com",
		RecipientID:    user2,
		Msg:            "hey bob",
		Type:           "chat",
		Channel:        "web",
		ConversationID: "conv-user-dm-1",
		CreatedAt:      time.Now(),
	}
	pub.SetConversationResolver(func(_ context.Context, _ string) (string, string) {
		return "direct", dmKey
	})

	pub.PublishUserMessage(context.Background(), msg, nil, nil, WithChatConversationKind("direct"))

	// Both users should receive the DM event.
	for _, ch := range []<-chan Event{ch1, ch2} {
		select {
		case <-ch:
			// OK
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for user DM event")
		}
	}
}

// --- R17: DM read receipts ---

func TestPublishChatReadStateEvent_ReachesPeerOnly(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	reader := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	peer := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	dmKey := "dm:user:" + reader + ":user:" + peer

	chPeer, unsubPeer := pub.Subscribe("user." + peer + ".chat.read-state")
	defer unsubPeer()
	chSelf, unsubSelf := pub.Subscribe("user." + reader + ".chat.read-state")
	defer unsubSelf()

	pub.PublishChatReadStateEvent(context.Background(), dmKey, reader, "msg-7")

	select {
	case evt := <-chPeer:
		if evt.Subject != "user."+peer+".chat.read-state" {
			t.Errorf("expected subject user.%s.chat.read-state, got %s", peer, evt.Subject)
		}
		var payload ChatReadStateEvent
		if err := json.Unmarshal(evt.Data, &payload); err != nil {
			t.Fatalf("failed to unmarshal read-state event: %v", err)
		}
		if payload.ConversationKey != dmKey {
			t.Errorf("expected conversationKey %s, got %s", dmKey, payload.ConversationKey)
		}
		if payload.UserID != reader {
			t.Errorf("expected userId %s, got %s", reader, payload.UserID)
		}
		if payload.MessageID != "msg-7" {
			t.Errorf("expected messageId msg-7, got %s", payload.MessageID)
		}
		if payload.ReadAt == "" {
			t.Error("expected readAt to be populated")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for read-state event")
	}

	// The reader learns nothing from their own watermark.
	select {
	case evt := <-chSelf:
		t.Fatalf("reader should not receive their own read-state event, got %s", evt.Subject)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestPublishChatReadStateEvent_IgnoresTopics(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	// A topic watermark is per-user state; nothing should be broadcast.
	ch, unsub := pub.Subscribe(">")
	defer unsub()

	pub.PublishChatReadStateEvent(context.Background(), "topic-uuid-1", "user-1", "msg-1")

	select {
	case evt := <-ch:
		t.Fatalf("topic read state should not publish, got %s", evt.Subject)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestChannelEventPublisher_PublishAgentStatus_InboxHintGate(t *testing.T) {
	pub := NewChannelEventPublisher()
	defer pub.Close()

	ownerCh, unsubOwner := pub.Subscribe("user.owner-1.inbox")
	defer unsubOwner()
	otherCh, unsubOther := pub.Subscribe("user.owner-2.inbox")
	defer unsubOther()

	assertNoEvent := func(ch <-chan Event, label string) {
		t.Helper()
		select {
		case evt := <-ch:
			t.Fatalf("%s: unexpected event on %s: %s", label, evt.Subject, string(evt.Data))
		case <-time.After(50 * time.Millisecond):
		}
	}

	expectHint := func(wantAgentID, wantActivity string) {
		t.Helper()
		select {
		case evt := <-ownerCh:
			if evt.Subject != "user.owner-1.inbox" {
				t.Fatalf("subject = %q, want user.owner-1.inbox", evt.Subject)
			}
			var hint InboxHint
			if err := json.Unmarshal(evt.Data, &hint); err != nil {
				t.Fatalf("unmarshal hint: %v", err)
			}
			if hint.Category != InboxCategoryWaiting || hint.AgentID != wantAgentID || hint.Activity != wantActivity {
				t.Fatalf("hint = %+v, want {Category:%q AgentID:%q Activity:%q}", hint, InboxCategoryWaiting, wantAgentID, wantActivity)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for inbox hint (%s, %s)", wantAgentID, wantActivity)
		}
	}

	ctx := context.Background()
	agent := &store.Agent{
		ID:        "agent-1",
		ProjectID: "proj-1",
		OwnerID:   "owner-1",
		Phase:     "running",
		Activity:  "waiting_for_input",
	}

	// Gate unset (nil): no inbox hint.
	pub.PublishAgentStatus(ctx, agent)
	assertNoEvent(ownerCh, "nil gate")

	// Gate returns false: no inbox hint.
	enabled := false
	pub.SetInboxHintEnabled(func() bool { return enabled })
	pub.PublishAgentStatus(ctx, agent)
	assertNoEvent(ownerCh, "gate false")

	// Gate returns true: emits to owner only, for entering and leaving waiting_for_input.
	enabled = true
	pub.PublishAgentStatus(ctx, agent)
	expectHint("agent-1", "waiting_for_input")
	assertNoEvent(otherCh, "non-owner on enter")

	agent.Activity = "thinking"
	pub.PublishAgentStatus(ctx, agent)
	expectHint("agent-1", "thinking")
	assertNoEvent(otherCh, "non-owner on leave")

	// Agent with empty OwnerID emits no inbox hint.
	pub.PublishAgentStatus(ctx, &store.Agent{ID: "agent-unowned", ProjectID: "proj-1", Phase: "running", Activity: "waiting_for_input"})
	assertNoEvent(ownerCh, "empty owner")
	assertNoEvent(otherCh, "empty owner other")

	// PublishAgentDeleted emits no inbox hint.
	pub.PublishAgentDeleted(ctx, "agent-1", "proj-1")
	assertNoEvent(ownerCh, "agent deleted")
}
