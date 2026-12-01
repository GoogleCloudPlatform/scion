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

//go:build !no_sqlite

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMessageBrokerProxy_DirectMessage(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	setupBrokerTestAgent(t, s, projectID, "test-agent", "running")

	events := NewChannelEventPublisher()
	defer events.Close()

	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()

	dispatcher := &brokerMockDispatcher{}

	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	proxy.Start()
	defer proxy.Stop()

	proxy.subscribeAgent(projectID, "test-agent")

	msg := messages.NewInstruction("user:alice", "agent:test-agent", "hello agent")
	if err := proxy.PublishMessage(context.Background(), projectID, msg); err != nil {
		t.Fatal(err)
	}

	time.Sleep(100 * time.Millisecond)

	dispatched := dispatcher.getMessages()
	if len(dispatched) != 1 {
		t.Fatalf("expected 1 dispatched message, got %d", len(dispatched))
	}
	if dispatched[0].agentSlug != "test-agent" {
		t.Errorf("expected agent slug 'test-agent', got %q", dispatched[0].agentSlug)
	}
	if dispatched[0].msg != "hello agent" {
		t.Errorf("expected message 'hello agent', got %q", dispatched[0].msg)
	}
}

func TestMessageBrokerProxy_InterruptPrefix(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	setupBrokerTestAgent(t, s, projectID, "test-agent", "running")

	events := NewChannelEventPublisher()
	defer events.Close()

	b := eventbus.NewInProcessEventBus(slog.Default())
	t.Cleanup(func() { _ = b.Close() })

	dispatcher := &brokerMockDispatcher{}

	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	proxy.Start()
	defer proxy.Stop()

	proxy.subscribeAgent(projectID, "test-agent")

	msg := messages.NewInstruction("user:alice", "agent:test-agent", "!restart now")
	if err := proxy.PublishMessage(context.Background(), projectID, msg); err != nil {
		t.Fatal(err)
	}

	time.Sleep(100 * time.Millisecond)

	dispatched := dispatcher.getMessages()
	if len(dispatched) != 1 {
		t.Fatalf("expected 1 dispatched message, got %d", len(dispatched))
	}
	if dispatched[0].msg != "restart now" {
		t.Errorf("expected message 'restart now' (! stripped), got %q", dispatched[0].msg)
	}
	if !dispatched[0].interrupt {
		t.Error("expected interrupt=true for !-prefixed message")
	}
	if !dispatched[0].structured.Urgent {
		t.Error("expected structured message Urgent=true for !-prefixed message")
	}
}

func TestMessageBrokerProxy_InterruptPrefixNotStrippedWithoutBang(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	setupBrokerTestAgent(t, s, projectID, "test-agent", "running")

	events := NewChannelEventPublisher()
	defer events.Close()

	b := eventbus.NewInProcessEventBus(slog.Default())
	t.Cleanup(func() { _ = b.Close() })

	dispatcher := &brokerMockDispatcher{}

	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	proxy.Start()
	defer proxy.Stop()

	proxy.subscribeAgent(projectID, "test-agent")

	msg := messages.NewInstruction("user:alice", "agent:test-agent", "hello agent")
	if err := proxy.PublishMessage(context.Background(), projectID, msg); err != nil {
		t.Fatal(err)
	}

	time.Sleep(100 * time.Millisecond)

	dispatched := dispatcher.getMessages()
	if len(dispatched) != 1 {
		t.Fatalf("expected 1 dispatched message, got %d", len(dispatched))
	}
	if dispatched[0].msg != "hello agent" {
		t.Errorf("expected message 'hello agent' unchanged, got %q", dispatched[0].msg)
	}
	if dispatched[0].interrupt {
		t.Error("expected interrupt=false for non-!-prefixed message")
	}
}

func TestMessageBrokerProxy_InterruptPrefixEdgeCases(t *testing.T) {
	tests := []struct {
		name          string
		input         string
		wantMsg       string
		wantInterrupt bool
		wantUrgent    bool
	}{
		{"bare bang", "!", "interrupt", true, true},
		{"bang with trailing spaces", "!   ", "interrupt", true, true},
		{"leading whitespace before bang", "  !restart", "restart", true, true},
		{"whitespace between bang and content", "!  restart", "restart", true, true},
		{"leading and inner whitespace", "  !  restart now  ", "restart now", true, true},
		{"normal message no prefix", "hello", "hello", false, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newBrokerTestStore(t)
			projectID := setupBrokerTestProject(t, s)
			setupBrokerTestAgent(t, s, projectID, "test-agent", "running")

			events := NewChannelEventPublisher()
			defer events.Close()

			bus := eventbus.NewInProcessEventBus(slog.Default())
			t.Cleanup(func() { _ = bus.Close() })

			dispatcher := &brokerMockDispatcher{}

			proxy := NewMessageBrokerProxy(bus, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
			proxy.Start()
			defer proxy.Stop()

			proxy.subscribeAgent(projectID, "test-agent")

			msg := messages.NewInstruction("user:alice", "agent:test-agent", tt.input)
			if err := proxy.PublishMessage(context.Background(), projectID, msg); err != nil {
				t.Fatal(err)
			}

			time.Sleep(100 * time.Millisecond)

			dispatched := dispatcher.getMessages()
			if len(dispatched) != 1 {
				t.Fatalf("expected 1 dispatched message, got %d", len(dispatched))
			}
			if dispatched[0].msg != tt.wantMsg {
				t.Errorf("msg = %q, want %q", dispatched[0].msg, tt.wantMsg)
			}
			if dispatched[0].interrupt != tt.wantInterrupt {
				t.Errorf("interrupt = %v, want %v", dispatched[0].interrupt, tt.wantInterrupt)
			}
			if dispatched[0].structured.Urgent != tt.wantUrgent {
				t.Errorf("Urgent = %v, want %v", dispatched[0].structured.Urgent, tt.wantUrgent)
			}
		})
	}
}

func TestMessageBrokerProxy_InterruptPrefixPersistence(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	agent := setupBrokerTestAgent(t, s, projectID, "persist-agent", "running")

	events := NewChannelEventPublisher()
	defer events.Close()

	b := eventbus.NewInProcessEventBus(slog.Default())
	t.Cleanup(func() { _ = b.Close() })

	dispatcher := &brokerMockDispatcher{}

	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	proxy.Start()
	defer proxy.Stop()

	proxy.subscribeAgent(projectID, "persist-agent")

	msg := messages.NewInstruction("user:alice", "agent:persist-agent", "!urgent task")
	msg.SenderID = tid("user-alice")
	msg.RecipientID = agent.ID
	if err := proxy.PublishMessage(context.Background(), projectID, msg); err != nil {
		t.Fatal(err)
	}

	time.Sleep(100 * time.Millisecond)

	// Verify the persisted message has the stripped content and urgent flag
	ctx := context.Background()
	result, err := s.ListMessages(ctx, store.MessageFilter{AgentID: agent.ID}, store.ListOptions{})
	if err != nil {
		t.Fatalf("failed to list messages: %v", err)
	}
	if len(result.Items) != 1 {
		t.Fatalf("expected 1 persisted message, got %d", len(result.Items))
	}
	if result.Items[0].Msg != "urgent task" {
		t.Errorf("expected persisted msg 'urgent task', got %q", result.Items[0].Msg)
	}
	if !result.Items[0].Urgent {
		t.Error("expected persisted message Urgent=true")
	}
}

func TestMessageBrokerProxy_ProjectBroadcast(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	setupBrokerTestAgent(t, s, projectID, "agent-a", "running")
	setupBrokerTestAgent(t, s, projectID, "agent-b", "running")

	events := NewChannelEventPublisher()
	defer events.Close()

	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()

	dispatcher := &brokerMockDispatcher{}

	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	proxy.Start()
	defer proxy.Stop()

	proxy.subscribeProjectBroadcast(projectID)

	msg := messages.NewInstruction("user:alice", "project:test-project", "hello everyone")
	msg.Broadcasted = true
	if err := proxy.PublishBroadcast(context.Background(), projectID, msg); err != nil {
		t.Fatal(err)
	}

	time.Sleep(100 * time.Millisecond)

	dispatched := dispatcher.getMessages()
	if len(dispatched) != 2 {
		t.Fatalf("expected 2 dispatched messages (fan-out), got %d", len(dispatched))
	}

	slugs := map[string]bool{}
	for _, d := range dispatched {
		slugs[d.agentSlug] = true
	}
	if !slugs["agent-a"] || !slugs["agent-b"] {
		t.Errorf("expected both agent-a and agent-b to receive broadcast, got %v", slugs)
	}
}

func TestMessageBrokerProxy_BroadcastSkipsSender(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	senderAgent := setupBrokerTestAgent(t, s, projectID, "sender-agent", "running")
	setupBrokerTestAgent(t, s, projectID, tid("other-agent"), "running")

	events := NewChannelEventPublisher()
	defer events.Close()

	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()

	dispatcher := &brokerMockDispatcher{}

	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	proxy.Start()
	defer proxy.Stop()

	proxy.subscribeProjectBroadcast(projectID)

	msg := messages.NewInstruction("agent:sender-agent", "project:test-project", "any updates?")
	msg.Broadcasted = true
	// R3: production now always sets SenderID from auth (B5 override at
	// handleProjectBroadcast:1261-1270). The fan-out self-skip relies on
	// SenderID, not the display-label Sender field.
	msg.SenderID = senderAgent.ID
	_ = proxy.PublishBroadcast(context.Background(), projectID, msg)

	time.Sleep(100 * time.Millisecond)

	dispatched := dispatcher.getMessages()
	if len(dispatched) != 1 {
		t.Fatalf("expected 1 message (sender excluded), got %d", len(dispatched))
	}
	if dispatched[0].agentSlug != tid("other-agent") {
		t.Errorf("expected message delivered to 'other-agent', got %q", dispatched[0].agentSlug)
	}
}

func TestMessageBrokerProxy_EnsureProjectSubscriptions(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	setupBrokerTestAgent(t, s, projectID, "running-agent", "running")
	setupBrokerTestAgent(t, s, projectID, "stopped-agent", "stopped")

	events := NewChannelEventPublisher()
	defer events.Close()

	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()

	dispatcher := &brokerMockDispatcher{}

	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	proxy.Start()
	defer proxy.Stop()

	if err := proxy.EnsureProjectSubscriptions(context.Background(), projectID); err != nil {
		t.Fatal(err)
	}

	msg := messages.NewInstruction("user:alice", "agent:running-agent", "hello")
	_ = proxy.PublishMessage(context.Background(), projectID, msg)

	time.Sleep(100 * time.Millisecond)

	dispatched := dispatcher.getMessages()
	if len(dispatched) != 1 {
		t.Fatalf("expected 1 dispatched message, got %d", len(dispatched))
	}
}

func TestMessageBrokerProxy_DeliverToAgentPersistence(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	agent := setupBrokerTestAgent(t, s, projectID, "persist-agent", "running")

	events := NewChannelEventPublisher()
	defer events.Close()

	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()

	dispatcher := &brokerMockDispatcher{}

	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	proxy.Start()
	defer proxy.Stop()

	proxy.subscribeAgent(projectID, "persist-agent")

	msg := messages.NewInstruction("user:alice", "agent:persist-agent", "persist this")
	msg.SenderID = tid("user-alice")
	msg.RecipientID = agent.ID
	if err := proxy.PublishMessage(context.Background(), projectID, msg); err != nil {
		t.Fatal(err)
	}

	time.Sleep(100 * time.Millisecond)

	// Verify message was dispatched
	dispatched := dispatcher.getMessages()
	if len(dispatched) != 1 {
		t.Fatalf("expected 1 dispatched message, got %d", len(dispatched))
	}

	// Verify message was persisted to store
	ctx := context.Background()
	result, err := s.ListMessages(ctx, store.MessageFilter{AgentID: agent.ID}, store.ListOptions{})
	if err != nil {
		t.Fatalf("failed to list messages: %v", err)
	}
	if len(result.Items) != 1 {
		t.Fatalf("expected 1 persisted message, got %d", len(result.Items))
	}
	if result.Items[0].Msg != "persist this" {
		t.Errorf("expected msg 'persist this', got %q", result.Items[0].Msg)
	}
	if result.Items[0].AgentID != agent.ID {
		t.Errorf("expected agentID %q, got %q", agent.ID, result.Items[0].AgentID)
	}
}

func TestMessageBrokerProxy_UserMessageDelivery(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	setupBrokerTestAgent(t, s, projectID, "sending-agent", "running")

	events := NewChannelEventPublisher()
	defer events.Close()

	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()

	dispatcher := &brokerMockDispatcher{}

	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	proxy.Start()
	defer proxy.Stop()

	// Subscribe to user messages for this project (as EnsureProjectSubscriptions would do)
	proxy.subscribeProjectUserMessages(projectID)

	userID := tid("user-bob")
	// Subscribe to SSE user.message events to verify delivery
	sseEvents, unsub := events.Subscribe("user."+userID+".message", "project.*.user.message")
	defer unsub()

	msg := messages.NewInstruction("agent:sending-agent", "user:bob", "question for you")
	msg.SenderID = tid("agent-sending")
	msg.RecipientID = userID

	if err := proxy.PublishUserMessage(context.Background(), projectID, userID, msg); err != nil {
		t.Fatal(err)
	}

	time.Sleep(100 * time.Millisecond)

	// Verify message was persisted to store
	ctx := context.Background()
	result, err := s.ListMessages(ctx, store.MessageFilter{RecipientID: userID}, store.ListOptions{})
	if err != nil {
		t.Fatalf("failed to list messages: %v", err)
	}
	if len(result.Items) != 1 {
		t.Fatalf("expected 1 persisted user message, got %d", len(result.Items))
	}
	if result.Items[0].Msg != "question for you" {
		t.Errorf("expected msg 'question for you', got %q", result.Items[0].Msg)
	}
	if result.Items[0].RecipientID != userID {
		t.Errorf("expected recipientID %q, got %q", userID, result.Items[0].RecipientID)
	}

	// Verify SSE event was published
	select {
	case evt := <-sseEvents:
		if evt.Subject != "user."+userID+".message" && !containsSuffix(evt.Subject, ".user.message") {
			t.Errorf("unexpected SSE event subject: %q", evt.Subject)
		}
	case <-time.After(500 * time.Millisecond):
		t.Error("expected SSE user.message event, got none")
	}
}

func TestMessageBrokerProxy_EnsureProjectSubscriptionsIncludesUserMessages(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	setupBrokerTestAgent(t, s, projectID, "some-agent", "running")

	events := NewChannelEventPublisher()
	defer events.Close()

	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()

	dispatcher := &brokerMockDispatcher{}

	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	proxy.Start()
	defer proxy.Stop()

	// EnsureProjectSubscriptions should also set up user message subscriptions
	if err := proxy.EnsureProjectSubscriptions(context.Background(), projectID); err != nil {
		t.Fatal(err)
	}

	userID := tid("user-carol")
	msg := messages.NewInstruction("agent:some-agent", "user:carol", "auto-subscribed?")
	msg.RecipientID = userID

	if err := proxy.PublishUserMessage(context.Background(), projectID, userID, msg); err != nil {
		t.Fatal(err)
	}

	time.Sleep(100 * time.Millisecond)

	// Verify message was persisted via the auto-subscribed user topic
	ctx := context.Background()
	result, err := s.ListMessages(ctx, store.MessageFilter{RecipientID: userID}, store.ListOptions{})
	if err != nil {
		t.Fatalf("failed to list messages: %v", err)
	}
	if len(result.Items) != 1 {
		t.Fatalf("expected 1 persisted user message after EnsureProjectSubscriptions, got %d", len(result.Items))
	}
}

func TestMessageBrokerProxy_PluginSubscription(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	setupBrokerTestAgent(t, s, projectID, "agent-x", "running")

	events := NewChannelEventPublisher()
	defer events.Close()

	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()

	dispatcher := &brokerMockDispatcher{}

	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	proxy.Start()
	defer proxy.Stop()

	// Plugin requests a subscription for the project
	pattern := eventbus.TopicAgentMessages(projectID, "*")
	if err := proxy.RequestSubscription(pattern); err != nil {
		t.Fatalf("RequestSubscription failed: %v", err)
	}

	// Verify the subscription was tracked
	proxy.mu.Lock()
	_, exists := proxy.pluginSubscriptions[pattern]
	proxy.mu.Unlock()
	if !exists {
		t.Fatal("expected plugin subscription to be tracked")
	}
}

func TestMessageBrokerProxy_PluginSubscriptionDedup(t *testing.T) {
	s := newBrokerTestStore(t)
	_ = setupBrokerTestProject(t, s)

	events := NewChannelEventPublisher()
	defer events.Close()

	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()

	dispatcher := &brokerMockDispatcher{}

	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	proxy.Start()
	defer proxy.Stop()

	pattern := "scion.project.test.>"
	if err := proxy.RequestSubscription(pattern); err != nil {
		t.Fatalf("first RequestSubscription failed: %v", err)
	}

	// Second request for the same pattern should be a no-op
	if err := proxy.RequestSubscription(pattern); err != nil {
		t.Fatalf("duplicate RequestSubscription failed: %v", err)
	}

	proxy.mu.Lock()
	count := len(proxy.pluginSubscriptions)
	proxy.mu.Unlock()
	if count != 1 {
		t.Fatalf("expected 1 plugin subscription, got %d", count)
	}
}

func TestMessageBrokerProxy_PluginSubscriptionCancel(t *testing.T) {
	s := newBrokerTestStore(t)
	_ = setupBrokerTestProject(t, s)

	events := NewChannelEventPublisher()
	defer events.Close()

	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()

	dispatcher := &brokerMockDispatcher{}

	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	proxy.Start()
	defer proxy.Stop()

	pattern := "scion.project.test.>"
	if err := proxy.RequestSubscription(pattern); err != nil {
		t.Fatalf("RequestSubscription failed: %v", err)
	}

	if err := proxy.CancelSubscription(pattern); err != nil {
		t.Fatalf("CancelSubscription failed: %v", err)
	}

	proxy.mu.Lock()
	_, exists := proxy.pluginSubscriptions[pattern]
	proxy.mu.Unlock()
	if exists {
		t.Fatal("expected plugin subscription to be removed after cancel")
	}

	// Cancelling a non-existent pattern should be a no-op
	if err := proxy.CancelSubscription("nonexistent.>"); err != nil {
		t.Fatalf("CancelSubscription of nonexistent pattern should not error: %v", err)
	}
}

func TestMessageBrokerProxy_PluginSubscriptionCleanupOnStop(t *testing.T) {
	s := newBrokerTestStore(t)
	_ = setupBrokerTestProject(t, s)

	events := NewChannelEventPublisher()
	defer events.Close()

	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()

	dispatcher := &brokerMockDispatcher{}

	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	proxy.Start()

	if err := proxy.RequestSubscription("scion.project.a.>"); err != nil {
		t.Fatal(err)
	}
	if err := proxy.RequestSubscription("scion.project.b.>"); err != nil {
		t.Fatal(err)
	}

	proxy.Stop()

	proxy.mu.Lock()
	count := len(proxy.pluginSubscriptions)
	proxy.mu.Unlock()
	if count != 0 {
		t.Fatalf("expected 0 plugin subscriptions after stop, got %d", count)
	}
}

func TestMessageBrokerProxy_StartBootstrapsExistingProjects(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	setupBrokerTestAgent(t, s, projectID, "pre-existing-agent", "running")

	events := NewChannelEventPublisher()
	defer events.Close()

	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()

	dispatcher := &brokerMockDispatcher{}

	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())

	userID := tid("user-dave")
	// Subscribe to SSE events before Start() so we can verify delivery
	sseEvents, unsub := events.Subscribe("user."+userID+".message", "project.*.user.message")
	defer unsub()

	// Start() should bootstrap subscriptions for the pre-existing project
	proxy.Start()
	defer proxy.Stop()

	// Publish a user message — should be received because Start() bootstrapped
	// the project's user message subscription
	msg := messages.NewInstruction("agent:pre-existing-agent", "user:dave", "bootstrap test")
	msg.SenderID = tid("agent-pre-existing")
	msg.RecipientID = userID

	if err := proxy.PublishUserMessage(context.Background(), projectID, userID, msg); err != nil {
		t.Fatal(err)
	}

	time.Sleep(100 * time.Millisecond)

	// Verify message was persisted
	result, err := s.ListMessages(context.Background(), store.MessageFilter{RecipientID: userID}, store.ListOptions{})
	if err != nil {
		t.Fatalf("failed to list messages: %v", err)
	}
	if len(result.Items) != 1 {
		t.Fatalf("expected 1 persisted message from bootstrapped subscription, got %d", len(result.Items))
	}
	if result.Items[0].Msg != "bootstrap test" {
		t.Errorf("expected msg 'bootstrap test', got %q", result.Items[0].Msg)
	}

	// Verify SSE event was published
	select {
	case <-sseEvents:
		// ok
	case <-time.After(500 * time.Millisecond):
		t.Error("expected SSE user.message event from bootstrapped subscription, got none")
	}
}

func TestMessageBrokerProxy_ProjectSubscriptionDedup(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	setupBrokerTestAgent(t, s, projectID, "dedup-agent", "running")

	events := NewChannelEventPublisher()
	defer events.Close()

	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()

	dispatcher := &brokerMockDispatcher{}

	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	proxy.Start()
	defer proxy.Stop()

	// Call EnsureProjectSubscriptions twice — second call should be a no-op
	if err := proxy.EnsureProjectSubscriptions(context.Background(), projectID); err != nil {
		t.Fatal(err)
	}
	if err := proxy.EnsureProjectSubscriptions(context.Background(), projectID); err != nil {
		t.Fatal(err)
	}

	// Publish a user message — should be received exactly once
	userID := tid("user-dedup")
	msg := messages.NewInstruction("agent:dedup-agent", "user:dedup", "dedup test")
	msg.RecipientID = userID

	if err := proxy.PublishUserMessage(context.Background(), projectID, userID, msg); err != nil {
		t.Fatal(err)
	}

	time.Sleep(100 * time.Millisecond)

	result, err := s.ListMessages(context.Background(), store.MessageFilter{RecipientID: userID}, store.ListOptions{})
	if err != nil {
		t.Fatalf("failed to list messages: %v", err)
	}
	if len(result.Items) != 1 {
		t.Fatalf("expected exactly 1 persisted message, got %d", len(result.Items))
	}
}

func TestMessageBrokerProxy_PublishToGroup(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	setupBrokerTestAgent(t, s, projectID, "group-agent-a", "running")
	setupBrokerTestAgent(t, s, projectID, "group-agent-b", "running")

	events := NewChannelEventPublisher()
	defer events.Close()

	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()

	dispatcher := &brokerMockDispatcher{}

	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	proxy.Start()
	defer proxy.Stop()

	proxy.subscribeAgent(projectID, "group-agent-a")
	proxy.subscribeAgent(projectID, "group-agent-b")

	msg := messages.NewInstruction("user:alice", "", "hello group")

	recipients := []messages.GroupRecipient{
		{Kind: messages.RecipientAgent, Name: "group-agent-a"},
		{Kind: messages.RecipientAgent, Name: "group-agent-b"},
	}

	errs := proxy.PublishToGroup(context.Background(), projectID, recipients, msg)
	for k, err := range errs {
		if err != nil {
			t.Errorf("PublishToGroup error for %s: %v", k, err)
		}
	}

	time.Sleep(100 * time.Millisecond)

	dispatched := dispatcher.getMessages()
	if len(dispatched) != 2 {
		t.Fatalf("expected 2 dispatched messages from PublishToGroup, got %d", len(dispatched))
	}

	slugs := map[string]bool{}
	for _, d := range dispatched {
		slugs[d.agentSlug] = true
		if d.msg != "hello group" {
			t.Errorf("expected msg 'hello group', got %q", d.msg)
		}
	}
	if !slugs["group-agent-a"] || !slugs["group-agent-b"] {
		t.Errorf("expected both group-agent-a and group-agent-b to receive messages, got %v", slugs)
	}
}

func TestRecipientSlug(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"agent:code-reviewer", "code-reviewer"},
		{"user:alice", "alice"},
		{"no-prefix", "no-prefix"},
	}
	for _, tt := range tests {
		got := recipientSlug(tt.input)
		if got != tt.expected {
			t.Errorf("recipientSlug(%q) = %q, want %q", tt.input, got, tt.expected)
		}
	}
}

func TestContainsSuffix(t *testing.T) {
	tests := []struct {
		subject string
		suffix  string
		match   bool
	}{
		{"project.g1.agent.created", ".agent.created", true},
		{"project.g1.agent.status", ".agent.status", true},
		{"project.g1.agent.deleted", ".agent.deleted", true},
		{"project.g1.agent.status", ".agent.created", false},
		{"short", ".agent.created", false},
	}
	for _, tt := range tests {
		got := containsSuffix(tt.subject, tt.suffix)
		if got != tt.match {
			t.Errorf("containsSuffix(%q, %q) = %v, want %v", tt.subject, tt.suffix, got, tt.match)
		}
	}
}

// An agent's attachments are recorded before the message is published; the
// broker path is where they gain the message ID that ties them to a thread.
func TestMessageBrokerProxy_UserMessageLinksAttachments(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	ctx := context.Background()

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}

	meta := AttachmentMeta{
		ID:         api.NewUUID(),
		ProjectID:  projectID,
		Filename:   "shot.png",
		MimeType:   "image/png",
		Size:       12,
		UploadedBy: tid("agent-sending"),
		CreatedAt:  time.Now().UTC(),
	}
	if err := wcs.CreateAttachment(ctx, meta); err != nil {
		t.Fatalf("CreateAttachment: %v", err)
	}
	encoded, ok := attachmentRefsMetadata([]AttachmentRef{{
		ID: meta.ID, Name: meta.Filename, MimeType: meta.MimeType, Size: meta.Size,
	}})
	if !ok {
		t.Fatal("expected refs to encode")
	}

	events := NewChannelEventPublisher()
	defer events.Close()
	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()

	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return &brokerMockDispatcher{} }, slog.Default())
	proxy.webChatStore = wcs
	// A message log, so the logging branch of the delivery runs too.
	proxy.messageLog, _ = newCapturingMessageLogger()
	published, unsubscribe := events.Subscribe("user." + tid("user-bob") + ".message")
	defer unsubscribe()
	// The member fan-out gets the same refs as the live event.
	var fanouts [][]AttachmentRef
	proxy.memberFanout = func(_ context.Context, _ *store.Message, attachments []AttachmentRef, _ []artifacts.MessageRef, _ ...ChatEventOption) {
		fanouts = append(fanouts, attachments)
	}

	msg := messages.NewInstruction("agent:sending-agent", "user:bob", "here is the screenshot")
	msg.SenderID = tid("agent-sending")
	msg.RecipientID = tid("user-bob")
	msg.Metadata = map[string]string{attachmentsMetadataKey: encoded}
	before := *msg
	before.Metadata = maps.Clone(msg.Metadata)

	proxy.deliverToUser(ctx, projectID, "project."+projectID+".user.message", msg)

	// msg is shared with the bus's other subscribers: delivery leaves it,
	// its metadata included, unchanged.
	if !reflect.DeepEqual(*msg, before) {
		t.Fatalf("delivery changed the shared message:\n got %+v\nwant %+v", *msg, before)
	}

	result, err := s.ListMessages(ctx, store.MessageFilter{RecipientID: tid("user-bob")}, store.ListOptions{})
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(result.Items) != 1 {
		t.Fatalf("expected 1 persisted message, got %d", len(result.Items))
	}

	linked, err := wcs.GetAttachmentsByMessage(ctx, result.Items[0].ID)
	if err != nil {
		t.Fatalf("GetAttachmentsByMessage: %v", err)
	}
	if len(linked) != 1 || linked[0].ID != meta.ID {
		t.Fatalf("expected the attachment to be linked to the delivered message, got %+v", linked)
	}

	// The live event carries the linked attachment, so an open thread shows
	// its preview without refetching history (ptone/scion#5504).
	evts := collectEvents(published)
	if len(evts) != 1 {
		t.Fatalf("expected 1 published user message event, got %d", len(evts))
	}
	var payload UserMessageEvent
	if err := json.Unmarshal(evts[0].Data, &payload); err != nil {
		t.Fatalf("decode event: %v", err)
	}
	want := []AttachmentRef{{ID: meta.ID, Name: meta.Filename, MimeType: meta.MimeType, Size: meta.Size}}
	if payload.ID != result.Items[0].ID || !reflect.DeepEqual(payload.Attachments, want) {
		t.Fatalf("event for message %s carries attachments %+v, want %+v on %s",
			payload.ID, payload.Attachments, want, result.Items[0].ID)
	}
	if len(fanouts) != 1 || !reflect.DeepEqual(fanouts[0], want) {
		t.Fatalf("member fan-out got attachments %+v, want one call with %+v", fanouts, want)
	}
}

// TestDEF20_NativeTopicUsesTopicConversation verifies that when a message is
// sent through the MessageBrokerProxy with a ThreadID matching a native webchat
// topic, the persisted message carries the topic's pre-existing conversation_id
// rather than a newly minted one. This is the production-path integration test
// for DEF-20.
func TestDEF20_NativeTopicUsesTopicConversation(t *testing.T) {
	// 1. Create test store and webchat store sharing the same *sql.DB.
	// The Ent migrations create the conversations table; sharing the DB lets
	// the webchat store's CreateTopic dual-write into it.
	s := newBrokerTestStore(t)
	cs, ok := s.(*entadapter.CompositeStore)
	if !ok {
		t.Fatal("expected *entadapter.CompositeStore from newBrokerTestStore")
	}
	rawDB := cs.DB()
	if rawDB == nil {
		t.Fatal("CompositeStore.DB() returned nil")
	}

	wcs := NewWebChatStore(rawDB, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("webchat store Init: %v", err)
	}

	// 2. Set up project and agent.
	ctx := context.Background()
	projectID := setupBrokerTestProject(t, s)
	agent := setupBrokerTestAgent(t, s, projectID, "test-agent", "running")

	// 3. Create a topic with a known conversation_id. CreateTopic atomically
	// inserts both the topic row and a conversations row.
	topicID := "topic-" + api.NewUUID()[:8]
	convID := api.NewUUID()
	topic := WebChatTopic{
		ID:             topicID,
		ProjectID:      projectID,
		Name:           "test-topic",
		ConversationID: convID,
		CreatedBy:      "user-1",
		CreatedAt:      time.Now().UTC(),
	}
	if err := wcs.CreateTopic(ctx, topic); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}

	// 4. Create proxy with webchat store wired in.
	events := NewChannelEventPublisher()
	defer events.Close()

	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()

	dispatcher := &brokerMockDispatcher{}
	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	proxy.webChatStore = wcs
	proxy.Start()
	defer proxy.Stop()
	proxy.subscribeAgent(projectID, "test-agent")

	// 5. Send a message with ThreadID = topicID. The proxy's deliverToAgent
	// should resolve the topic's conversation_id via WithTopicLookup.
	msg := messages.NewInstruction("user:alice", "agent:test-agent", "hello via topic")
	msg.SenderID = tid("user-alice")
	msg.RecipientID = agent.ID
	msg.ThreadID = topicID
	if err := proxy.PublishMessage(ctx, projectID, msg); err != nil {
		t.Fatal(err)
	}

	// 6. Wait for async delivery.
	time.Sleep(200 * time.Millisecond)

	// 7. Verify the dispatched message reached the agent.
	dispatched := dispatcher.getMessages()
	if len(dispatched) != 1 {
		t.Fatalf("expected 1 dispatched message, got %d", len(dispatched))
	}
	if dispatched[0].msg != "hello via topic" {
		t.Errorf("expected dispatched msg 'hello via topic', got %q", dispatched[0].msg)
	}

	// 8. Verify the persisted message has the topic's conversation_id.
	result, err := s.ListMessages(ctx, store.MessageFilter{AgentID: agent.ID}, store.ListOptions{})
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(result.Items) != 1 {
		t.Fatalf("expected 1 persisted message, got %d", len(result.Items))
	}
	if result.Items[0].ConversationID != convID {
		t.Errorf("expected conversation_id %q (from topic), got %q",
			convID, result.Items[0].ConversationID)
	}
}

// logSpy is a slog.Handler that captures log records for test assertions.
// It passes all records through to a wrapped handler and records them.
type logSpy struct {
	slog.Handler
	mu      sync.Mutex
	records []slog.Record
}

func newLogSpy(inner slog.Handler) *logSpy {
	return &logSpy{Handler: inner}
}

func (s *logSpy) Handle(ctx context.Context, r slog.Record) error {
	s.mu.Lock()
	s.records = append(s.records, r)
	s.mu.Unlock()
	return s.Handler.Handle(ctx, r)
}

// containsMessage returns true if any captured record contains the substring.
func (s *logSpy) containsMessage(substr string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.records {
		if strings.Contains(r.Message, substr) {
			return true
		}
	}
	return false
}

// TestEmptySenderID_DeliverToUser_SkipsDMResolution verifies that an empty
// SenderID prevents DM conversation resolution in the deliverToUser path.
//
// The DM key IS the ACL: a conversation resolved with an empty sender ID
// produces a key that names the wrong participant set. The SenderID != ""
// conjunct at messagebroker.go deliverToUser ensures this cannot happen.
//
// The test asserts TWO things:
//  1. No conversation_id is stamped on the persisted message.
//  2. ResolveOrCreateDMConversation is never CALLED — the messagebroker guard
//     prevents the resolution path from being entered at all, rather than
//     relying on the downstream function's own empty-ID check.
//
// POSITIVE CONTROL: remove the msg.SenderID != "" conjunct from deliverToUser's
// else-if (the DM resolution branch), re-run this test, and verify it FAILS.
// The downstream function logs "skipping conversation resolution: missing
// sender or recipient ID" — that log appearing means the guard was bypassed.
func TestEmptySenderID_DeliverToUser_SkipsDMResolution(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	ctx := context.Background()

	events := NewChannelEventPublisher()
	defer events.Close()

	spy := newLogSpy(slog.Default().Handler())
	log := slog.New(spy)

	b := eventbus.NewInProcessEventBus(log)
	defer func() { _ = b.Close() }()

	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return &brokerMockDispatcher{} }, log)

	// Message has a valid RecipientID but empty SenderID — the guard must
	// prevent DM resolution despite having a non-empty recipient.
	msg := messages.NewInstruction("agent:some-agent", "user:bob", "should not resolve DM")
	msg.SenderID = "" // deliberately empty
	msg.RecipientID = api.NewUUID()

	proxy.deliverToUser(ctx, projectID, "project."+projectID+".user.message", msg)

	// Assert 1: no conversation_id on the persisted message.
	result, err := s.ListMessages(ctx, store.MessageFilter{RecipientID: msg.RecipientID}, store.ListOptions{})
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(result.Items) != 1 {
		t.Fatalf("expected 1 persisted message, got %d", len(result.Items))
	}
	if result.Items[0].ConversationID != "" {
		t.Fatalf("SECURITY: empty SenderID must not resolve a DM conversation, "+
			"but got conversation_id %q — the SenderID guard is broken",
			result.Items[0].ConversationID)
	}

	// Assert 2: the resolution function was never entered. If it was called,
	// it logs "skipping conversation resolution: missing sender or recipient ID".
	// That log appearing means the messagebroker guard was bypassed and we are
	// relying on defense-in-depth rather than the gate itself.
	if spy.containsMessage("skipping conversation resolution: missing sender or recipient ID") {
		t.Fatal("SECURITY: ResolveOrCreateDMConversation was called with empty SenderID — " +
			"the messagebroker guard (msg.SenderID != \"\") was bypassed. " +
			"The downstream function rejected it, but the guard should have prevented the call entirely.")
	}
}

// TestEmptySenderID_DeliverToAgent_SkipsDMResolution verifies that an empty
// SenderID prevents DM conversation resolution in the deliverToAgent path.
//
// Same security property as the deliverToUser variant: the DM key names
// participants, and an empty sender ID would produce a malformed key that
// resolves to the wrong participant set.
//
// POSITIVE CONTROL: remove the msg.SenderID != "" conjunct from deliverToAgent's
// else-if (the DM resolution branch), re-run this test, and verify it FAILS.
// The downstream function logs "skipping conversation resolution: missing
// sender or recipient ID" — that log appearing means the guard was bypassed.
func TestEmptySenderID_DeliverToAgent_SkipsDMResolution(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	agent := setupBrokerTestAgent(t, s, projectID, "target-agent", "running")

	events := NewChannelEventPublisher()
	defer events.Close()

	spy := newLogSpy(slog.Default().Handler())
	log := slog.New(spy)

	b := eventbus.NewInProcessEventBus(log)
	defer func() { _ = b.Close() }()

	dispatcher := &brokerMockDispatcher{}
	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, log)
	proxy.Start()
	defer proxy.Stop()

	proxy.subscribeAgent(projectID, "target-agent")

	// Message has a valid agent target but empty SenderID — the guard must
	// prevent DM resolution despite having a known agent.ID.
	msg := messages.NewInstruction("user:alice", "agent:target-agent", "should not resolve DM")
	msg.SenderID = "" // deliberately empty
	msg.RecipientID = agent.ID

	if err := proxy.PublishMessage(context.Background(), projectID, msg); err != nil {
		t.Fatal(err)
	}

	time.Sleep(100 * time.Millisecond)

	// Assert 1: the message was dispatched (delivery works regardless).
	dispatched := dispatcher.getMessages()
	if len(dispatched) != 1 {
		t.Fatalf("expected 1 dispatched message, got %d", len(dispatched))
	}

	// Assert 2: no conversation_id on the persisted message.
	result, err := s.ListMessages(context.Background(), store.MessageFilter{AgentID: agent.ID}, store.ListOptions{})
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(result.Items) != 1 {
		t.Fatalf("expected 1 persisted message, got %d", len(result.Items))
	}
	if result.Items[0].ConversationID != "" {
		t.Fatalf("SECURITY: empty SenderID must not resolve a DM conversation, "+
			"but got conversation_id %q — the SenderID guard is broken",
			result.Items[0].ConversationID)
	}

	// Assert 3: the resolution function was never entered.
	if spy.containsMessage("skipping conversation resolution: missing sender or recipient ID") {
		t.Fatal("SECURITY: ResolveOrCreateDMConversation was called with empty SenderID — " +
			"the messagebroker guard (msg.SenderID != \"\") was bypassed. " +
			"The downstream function rejected it, but the guard should have prevented the call entirely.")
	}
}

// TestResolveDMConversation_BroadcastSkipped verifies that the helper returns
// nil and does not create a conversation when msg.Broadcasted is true. The
// helper itself does not check Broadcasted — the guard lives in the callers —
// so this test checks the callers' guards indirectly by exercising deliverToUser
// and verifying no conversation_id is set on the persisted message.
func TestResolveDMConversation_BroadcastSkipped(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	log := slog.Default()
	ctx := context.Background()

	events := NewChannelEventPublisher()
	defer events.Close()

	b := eventbus.NewInProcessEventBus(log)
	defer func() { _ = b.Close() }()

	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return &brokerMockDispatcher{} }, log)

	msg := messages.NewInstruction("agent:sender-bot", "user:bob", "broadcast hello")
	msg.SenderID = api.NewUUID()
	msg.RecipientID = api.NewUUID()
	msg.Broadcasted = true

	proxy.deliverToUser(ctx, projectID, "project."+projectID+".user.message", msg)

	result, err := s.ListMessages(ctx, store.MessageFilter{RecipientID: msg.RecipientID}, store.ListOptions{})
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(result.Items) != 1 {
		t.Fatalf("expected 1 persisted message, got %d", len(result.Items))
	}
	if result.Items[0].ConversationID != "" {
		t.Fatalf("expected empty ConversationID for broadcast, got %q", result.Items[0].ConversationID)
	}
}

// ---------------------------------------------------------------------------
// TypeMention guard regression test (R-1, commit 55c85c76)
// ---------------------------------------------------------------------------

// TestDeliverToUser_MentionExcludedFromDMActivity verifies that a message with
// Type=TypeMention does NOT trigger cross-channel DM detection (no phantom DM
// rows), while an otherwise-identical message with Type=TypeInstruction DOES
// create DM activity rows.
func TestDeliverToUser_MentionExcludedFromDMActivity(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	ctx := context.Background()

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	if err := wcs.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}

	events := NewChannelEventPublisher()
	defer events.Close()
	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()

	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return &brokerMockDispatcher{} }, slog.Default())
	proxy.webChatStore = wcs

	senderID := tid("sender-alice")
	recipientID := tid("recipient-bob")
	topic := "project." + projectID + ".user.message"

	// --- Case 1: TypeMention should NOT create DM activity rows.
	mention := messages.NewMention("user:alice", "user:bob", "you were mentioned", "agent:primary-dev")
	mention.SenderID = senderID
	mention.RecipientID = recipientID
	mention.ThreadID = "space-thread-1" // non-dm ThreadID

	proxy.deliverToUser(ctx, projectID, topic, mention)

	// Verify no DM rows were created for either participant.
	dms, _ := wcs.ListDMs(ctx, senderID)
	if len(dms) != 0 {
		t.Errorf("TypeMention: expected 0 DM rows for sender, got %d", len(dms))
	}
	dms, _ = wcs.ListDMs(ctx, recipientID)
	if len(dms) != 0 {
		t.Errorf("TypeMention: expected 0 DM rows for recipient, got %d", len(dms))
	}

	// --- Case 2: TypeInstruction with same shape SHOULD create DM activity rows.
	instruction := messages.NewInstruction("user:alice", "user:bob", "direct message")
	instruction.SenderID = senderID
	instruction.RecipientID = recipientID
	instruction.ThreadID = "space-thread-2" // non-dm ThreadID

	proxy.deliverToUser(ctx, projectID, topic, instruction)

	// Verify DM rows WERE created for both participants.
	dms, _ = wcs.ListDMs(ctx, senderID)
	if len(dms) != 1 {
		t.Fatalf("TypeInstruction: expected 1 DM row for sender, got %d", len(dms))
	}
	dms, _ = wcs.ListDMs(ctx, recipientID)
	if len(dms) != 1 {
		t.Fatalf("TypeInstruction: expected 1 DM row for recipient, got %d", len(dms))
	}
}

// TestMessageBrokerProxy_SubscribesAgentResumedAfterStart: an agent that is
// not running when the proxy starts (a hub restart while it was stopped) gets
// the project subscriptions when it later reports running, so its replies to
// users are delivered instead of silently dropped.
func TestMessageBrokerProxy_SubscribesAgentResumedAfterStart(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	agent := setupBrokerTestAgent(t, s, projectID, "resumed-agent", "stopped")

	events := NewChannelEventPublisher()
	defer events.Close()

	b := eventbus.NewInProcessEventBus(slog.Default())
	t.Cleanup(func() { _ = b.Close() })

	dispatcher := &brokerMockDispatcher{}
	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	proxy.Start()
	defer proxy.Stop()

	userTopic := eventbus.TopicAllUserMessages(projectID)
	agentTopic := eventbus.TopicAgentMessages(projectID, "resumed-agent")
	subscribed := func(topic string) bool {
		proxy.mu.Lock()
		defer proxy.mu.Unlock()
		return proxy.subscribedTopics[topic]
	}
	if subscribed(userTopic) {
		t.Fatal("user-message topic subscribed before any agent was running")
	}

	agent.Phase = "running"
	if err := s.UpdateAgent(context.Background(), agent); err != nil {
		t.Fatal(err)
	}
	events.PublishAgentStatus(context.Background(), agent)

	deadline := time.Now().Add(2 * time.Second)
	for !(subscribed(userTopic) && subscribed(agentTopic)) {
		if time.Now().After(deadline) {
			t.Fatalf("after a running status: user topic %v, agent topic %v; want both subscribed",
				subscribed(userTopic), subscribed(agentTopic))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A stale agent.created for an agent that was deleted (hard, soft, or
// delete-claimed) must not subscribe its slug (ptone/scion#3056). The
// control shows a live agent still subscribes on created.
func TestMessageBrokerProxy_CreatedForDeletedAgentDoesNotSubscribe(t *testing.T) {
	cases := []struct {
		name      string
		prepare   func(t *testing.T, s store.Store, a *store.Agent)
		subscribe bool
	}{
		{"live", func(*testing.T, store.Store, *store.Agent) {}, true},
		{"hard-deleted", func(t *testing.T, s store.Store, a *store.Agent) {
			require.NoError(t, s.DeleteAgent(context.Background(), a.ID))
		}, false},
		{"soft-deleted", func(t *testing.T, s store.Store, a *store.Agent) {
			markAgentSoftDeletedAt(t, context.Background(), s, a.ID, time.Now())
		}, false},
		{"delete-claimed", func(t *testing.T, s store.Store, a *store.Agent) {
			lease := time.Now().Add(time.Minute)
			deleting := store.DeletionStateDeleting
			n, err := s.UpdateAgentDeletion(context.Background(), a.ID,
				store.DeletionPredicate{States: []string{""}, DeletedAtNull: true},
				store.DeletionFields{State: &deleting, LeaseAt: &lease})
			require.NoError(t, err)
			require.Equal(t, 1, n)
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newBrokerTestStore(t)
			projectID := setupBrokerTestProject(t, s)
			slug := "created-" + tc.name
			agent := setupBrokerTestAgent(t, s, projectID, slug, "created")

			events := NewChannelEventPublisher()
			defer events.Close()
			b := eventbus.NewInProcessEventBus(slog.Default())
			t.Cleanup(func() { _ = b.Close() })
			proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return &brokerMockDispatcher{} }, slog.Default())
			proxy.Start()
			defer proxy.Stop()

			tc.prepare(t, s, agent)
			data, err := json.Marshal(AgentCreatedEvent{AgentID: agent.ID, ProjectID: projectID, Name: slug, Slug: slug})
			require.NoError(t, err)
			proxy.handleLifecycleEvent(Event{Subject: "project." + projectID + ".agent.created", Data: data})

			proxy.mu.Lock()
			got := proxy.subscribedTopics[eventbus.TopicAgentMessages(projectID, slug)]
			proxy.mu.Unlock()
			assert.Equal(t, tc.subscribe, got)
		})
	}
}

type captureEventBus struct {
	mu        sync.Mutex
	published []*messages.StructuredMessage
}

func (c *captureEventBus) Publish(_ context.Context, _ string, msg *messages.StructuredMessage) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.published = append(c.published, msg)
	return nil
}

func (c *captureEventBus) Subscribe(string, eventbus.EventHandler) (eventbus.Subscription, error) {
	return &noopBrokerSub{}, nil
}

func (c *captureEventBus) Close() error { return nil }

type noopBrokerSub struct{}

func (*noopBrokerSub) Unsubscribe() error { return nil }

func TestMessageBrokerProxy_EnrichConversationDualPopulatesLegacyFields(t *testing.T) {
	s := newBrokerTestStore(t)
	ctx := context.Background()
	projectID := setupBrokerTestProject(t, s)

	conv, err := s.UpsertConversationByExternalRef(ctx, &store.Conversation{
		ProjectID:   &projectID,
		Kind:        "group",
		Surface:     "slack",
		ExternalRef: "C0123ABC:1700000000.000100",
		ParentRef:   "C0123ABC",
		DisplayName: "#engineering",
		DriftState:  "active",
	})
	require.NoError(t, err)

	capBus := &captureEventBus{}
	events := NewChannelEventPublisher()
	defer events.Close()
	proxy := NewMessageBrokerProxy(capBus, s, events, func() AgentDispatcher { return &brokerMockDispatcher{} }, slog.Default())

	orig := &messages.StructuredMessage{
		Version:        messages.Version,
		Timestamp:      time.Now().UTC().Format(time.RFC3339),
		Sender:         "agent:coder",
		SenderID:       "agent-1",
		Recipient:      "user:alice",
		RecipientID:    "user-1",
		Msg:            "build succeeded",
		Type:           messages.TypeInstruction,
		Channel:        "slack",
		ThreadID:       "C0123ABC:1700000000.000100",
		ConversationID: conv.ID,
	}

	require.NoError(t, proxy.PublishUserMessage(ctx, projectID, "user-1", orig))
	require.NoError(t, proxy.PublishMessage(ctx, projectID, orig))

	// Defense-in-depth: even if a caller passes a pre-populated/spoofed
	// Conversation alongside ConversationID, enrichConversation must overwrite
	// it from the authoritative conversations row.
	spoofed := *orig
	spoofed.Conversation = &messages.Conversation{
		Surface:     "discord",
		ExternalRef: "spoofed-ref",
	}
	require.NoError(t, proxy.PublishUserMessage(ctx, projectID, "user-1", &spoofed))

	// Caller's struct must not be mutated.
	assert.Nil(t, orig.Conversation)

	capBus.mu.Lock()
	defer capBus.mu.Unlock()
	require.Len(t, capBus.published, 3)
	for i, got := range capBus.published[:2] {
		require.NotNil(t, got.Conversation, "publish %d must carry Conversation", i)
		assert.Equal(t, "slack", got.Conversation.Surface)
		assert.Equal(t, "C0123ABC:1700000000.000100", got.Conversation.ExternalRef)
		assert.Equal(t, "C0123ABC", got.Conversation.ParentRef)
		assert.Equal(t, "#engineering", got.Conversation.DisplayName)
		assert.Equal(t, "group", got.Conversation.Kind)
		// Legacy fields must remain populated alongside Conversation (P4 dual-population).
		assert.Equal(t, "slack", got.Channel)
		assert.Equal(t, "C0123ABC:1700000000.000100", got.ThreadID)
		assert.Equal(t, conv.ID, got.ConversationID)
	}
	gotSpoofed := capBus.published[2]
	require.NotNil(t, gotSpoofed.Conversation)
	assert.Equal(t, "slack", gotSpoofed.Conversation.Surface)
	assert.Equal(t, "C0123ABC:1700000000.000100", gotSpoofed.Conversation.ExternalRef)
	assert.Equal(t, "C0123ABC", gotSpoofed.Conversation.ParentRef)
	assert.Equal(t, "#engineering", gotSpoofed.Conversation.DisplayName)
	assert.Equal(t, "group", gotSpoofed.Conversation.Kind)
}

func TestTranslateConversationForBroker(t *testing.T) {
	tests := []struct {
		name string
		conv *store.Conversation
		want *messages.Conversation
	}{
		{
			name: "nil conversation",
			conv: nil,
			want: nil,
		},
		{
			name: "slack thread key translated to native channel:ts",
			conv: &store.Conversation{
				Kind:        "group",
				Surface:     "slack",
				ExternalRef: "thread:proj-1:C0123ABC:1700000000.000100",
				ParentRef:   "C0123ABC",
				DisplayName: "#engineering",
			},
			want: &messages.Conversation{
				Surface:     "slack",
				ExternalRef: "C0123ABC:1700000000.000100",
				ParentRef:   "C0123ABC",
				DisplayName: "#engineering",
				Kind:        "group",
			},
		},
		{
			name: "discord thread key translated to native snowflake",
			conv: &store.Conversation{
				Kind:        "group",
				Surface:     "discord",
				ExternalRef: "thread:proj-1:777777777777777777",
				ParentRef:   "200000000000000001",
			},
			want: &messages.Conversation{
				Surface:     "discord",
				ExternalRef: "777777777777777777",
				ParentRef:   "200000000000000001",
				Kind:        "group",
			},
		},
		{
			name: "telegram forum topic key translated to native chat:thread",
			conv: &store.Conversation{
				Kind:        "group",
				Surface:     "telegram",
				ExternalRef: "thread:proj-1:-100123456:42",
				ParentRef:   "-100123456",
			},
			want: &messages.Conversation{
				Surface:     "telegram",
				ExternalRef: "-100123456:42",
				ParentRef:   "-100123456",
				Kind:        "group",
			},
		},
		{
			name: "teams thread key translated to native conversation id",
			conv: &store.Conversation{
				Kind:        "group",
				Surface:     "teams",
				ExternalRef: "thread:proj-1:19:chan-1@thread.tacv2;messageid=100",
				ParentRef:   "19:chan-1@thread.tacv2",
			},
			want: &messages.Conversation{
				Surface:     "teams",
				ExternalRef: "19:chan-1@thread.tacv2;messageid=100",
				ParentRef:   "19:chan-1@thread.tacv2",
				Kind:        "group",
			},
		},
		{
			name: "gchat thread key translated to native thread resource",
			conv: &store.Conversation{
				Kind:        "group",
				Surface:     "gchat",
				ExternalRef: "thread:proj-1:spaces/AAQAx/threads/t1",
				ParentRef:   "spaces/AAQAx",
			},
			want: &messages.Conversation{
				Surface:     "gchat",
				ExternalRef: "spaces/AAQAx/threads/t1",
				ParentRef:   "spaces/AAQAx",
				Kind:        "group",
			},
		},
		{
			name: "native surface emits native with empty refs",
			conv: &store.Conversation{
				Kind:        "group",
				Surface:     "native",
				ExternalRef: "thread:proj-1:topic-1",
				DisplayName: "Design Discussion",
			},
			want: &messages.Conversation{
				Surface:     "native",
				DisplayName: "Design Discussion",
				Kind:        "group",
			},
		},
		{
			name: "empty surface emits native with empty refs",
			conv: &store.Conversation{
				Kind:        "group",
				Surface:     "",
				ExternalRef: "thread:proj-1:topic-1",
			},
			want: &messages.Conversation{
				Surface: "native",
				Kind:    "group",
			},
		},
		{
			name: "direct DM on native surface emits native direct with empty refs",
			conv: &store.Conversation{
				Kind:        "direct",
				Surface:     "native",
				ExternalRef: "dm:agent:a1:user:u1",
				DisplayName: "Direct Message",
			},
			want: &messages.Conversation{
				Surface:     "native",
				DisplayName: "Direct Message",
				Kind:        "direct",
			},
		},
		{
			name: "direct kind emits native direct even on external surface",
			conv: &store.Conversation{
				Kind:        "direct",
				Surface:     "slack",
				ExternalRef: "D0123ABC",
			},
			want: &messages.Conversation{
				Surface: "native",
				Kind:    "direct",
			},
		},
		{
			name: "dm-prefixed ref emits native with empty refs even if kind is group",
			conv: &store.Conversation{
				Kind:        "group",
				Surface:     "slack",
				ExternalRef: "dm:agent:a1:user:u1",
			},
			want: &messages.Conversation{
				Surface: "native",
				Kind:    "group",
			},
		},
		{
			name: "empty external_ref emits native with empty refs",
			conv: &store.Conversation{
				Kind:        "group",
				Surface:     "slack",
				ExternalRef: "",
			},
			want: &messages.Conversation{
				Surface: "native",
				Kind:    "group",
			},
		},
		{
			name: "malformed thread ref without project emits native with empty refs",
			conv: &store.Conversation{
				Kind:        "group",
				Surface:     "slack",
				ExternalRef: "thread::C0123ABC",
			},
			want: &messages.Conversation{
				Surface: "native",
				Kind:    "group",
			},
		},
		{
			name: "malformed thread ref without native id emits native with empty refs",
			conv: &store.Conversation{
				Kind:        "group",
				Surface:     "slack",
				ExternalRef: "thread:proj-1:",
			},
			want: &messages.Conversation{
				Surface: "native",
				Kind:    "group",
			},
		},
		{
			name: "malformed thread ref wrapping dm key emits native with empty refs",
			conv: &store.Conversation{
				Kind:        "group",
				Surface:     "slack",
				ExternalRef: "thread:proj-1:dm:agent:a1:user:u1",
			},
			want: &messages.Conversation{
				Surface: "native",
				Kind:    "group",
			},
		},
		{
			name: "already surface-native ref on external surface passed through",
			conv: &store.Conversation{
				Kind:        "group",
				Surface:     "slack",
				ExternalRef: "C0123ABC:1700000000.000100",
				ParentRef:   "C0123ABC",
			},
			want: &messages.Conversation{
				Surface:     "slack",
				ExternalRef: "C0123ABC:1700000000.000100",
				ParentRef:   "C0123ABC",
				Kind:        "group",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := translateConversationForBroker(tt.conv)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestMessageBrokerProxy_EnrichConversation_RealOutboundAndDMRows(t *testing.T) {
	s := newBrokerTestStore(t)
	ctx := context.Background()
	projectID := setupBrokerTestProject(t, s)
	agent := setupBrokerTestAgent(t, s, projectID, "coder", "running")
	userID := api.NewUUID()

	capBus := &captureEventBus{}
	events := NewChannelEventPublisher()
	defer events.Close()
	proxy := NewMessageBrokerProxy(capBus, s, events, func() AgentDispatcher { return &brokerMockDispatcher{} }, slog.Default())

	// 1. Real outbound thread rows for all 5 external channels, created via the
	// same DeriveConversationKey + outboundThreadSurface + ResolveOrCreateConversationByKey
	// path as `scion message --channel <ch> --thread-id <native id>`.
	threadCases := []struct {
		channel  string
		surface  string
		threadID string
	}{
		{"slack", "slack", "C0123ABC:1700000000.000100"},
		{"discord", "discord", "777777777777777777"},
		{"telegram", "telegram", "-100123456:42"},
		{"teams", "teams", "19:chan-1@thread.tacv2;messageid=100"},
		{"gchat", "gchat", "spaces/AAQAx/threads/thread-1"},
	}

	for _, tc := range threadCases {
		extRef, kind, projID, err := messaging.DeriveConversationKey(messaging.KeyInputs{
			ThreadID:  tc.threadID,
			ProjectID: projectID,
		})
		require.NoError(t, err)
		require.Equal(t, "group", kind)
		surface := outboundThreadSurface(kind, tc.channel)
		require.Equal(t, tc.surface, surface)

		convRes, err := messaging.ResolveOrCreateConversationByKey(
			ctx, s, slog.Default(), extRef, kind, projID, messaging.WithSurface(surface))
		require.NoError(t, err)

		msg := &messages.StructuredMessage{
			Version:        messages.Version,
			Timestamp:      time.Now().UTC().Format(time.RFC3339),
			Sender:         "agent:coder",
			SenderID:       agent.ID,
			Recipient:      "user:alice",
			RecipientID:    userID,
			Msg:            "reply on " + tc.channel,
			Type:           messages.TypeInstruction,
			Channel:        tc.channel,
			ThreadID:       tc.threadID,
			ConversationID: convRes.ConversationID,
		}
		require.NoError(t, proxy.PublishUserMessage(ctx, projectID, userID, msg))
	}

	// 2. Real DM row created via DeriveConversationKey (empty ThreadID -> direct dm:).
	dmRef, dmKind, dmProjID, err := messaging.DeriveConversationKey(messaging.KeyInputs{
		SenderKind:    "agent",
		SenderID:      agent.ID,
		RecipientKind: "user",
		RecipientID:   userID,
	})
	require.NoError(t, err)
	require.Equal(t, "direct", dmKind)
	dmConvRes, err := messaging.ResolveOrCreateConversationByKey(ctx, s, slog.Default(), dmRef, dmKind, dmProjID)
	require.NoError(t, err)

	dmMsg := &messages.StructuredMessage{
		Version:        messages.Version,
		Timestamp:      time.Now().UTC().Format(time.RFC3339),
		Sender:         "agent:coder",
		SenderID:       agent.ID,
		Recipient:      "user:alice",
		RecipientID:    userID,
		Msg:            "dm reply with affinity",
		Type:           messages.TypeInstruction,
		Channel:        "discord",
		ThreadID:       dmRef,
		ConversationID: dmConvRes.ConversationID,
		// Even a pre-existing Conversation must be cleared to nil for DM rows.
		Conversation: &messages.Conversation{Surface: "discord", ExternalRef: "spoofed"},
	}
	require.NoError(t, proxy.PublishUserMessage(ctx, projectID, userID, dmMsg))

	// 3. Real native thread row (surface="native", kind="group").
	nativeConv, err := s.UpsertConversationByExternalRef(ctx, &store.Conversation{
		ProjectID:   &projectID,
		Kind:        "group",
		Surface:     "native",
		ExternalRef: "thread:" + projectID + ":native-topic-1",
		DisplayName: "Architecture",
		DriftState:  "active",
	})
	require.NoError(t, err)
	nativeMsg := &messages.StructuredMessage{
		Version:        messages.Version,
		Timestamp:      time.Now().UTC().Format(time.RFC3339),
		Sender:         "agent:coder",
		SenderID:       agent.ID,
		Recipient:      "user:alice",
		RecipientID:    userID,
		Msg:            "native thread reply",
		Type:           messages.TypeInstruction,
		Channel:        "web",
		ConversationID: nativeConv.ID,
	}
	require.NoError(t, proxy.PublishUserMessage(ctx, projectID, userID, nativeMsg))

	// 4. Empty ConversationID with a pre-set Conversation must clear it (item 6).
	emptyIDMsg := &messages.StructuredMessage{
		Version:      messages.Version,
		Timestamp:    time.Now().UTC().Format(time.RFC3339),
		Sender:       "agent:coder",
		Recipient:    "user:alice",
		Msg:          "no conversation id",
		Type:         messages.TypeInstruction,
		Conversation: &messages.Conversation{Surface: "slack", ExternalRef: "C_STALE:1.0", Kind: "group"},
	}
	require.NoError(t, proxy.PublishUserMessage(ctx, projectID, userID, emptyIDMsg))
	// Caller's struct must not be mutated.
	require.NotNil(t, emptyIDMsg.Conversation)

	// 5. Missing/unknown ConversationID with a pre-set Conversation must clear it (item 6).
	missingIDMsg := &messages.StructuredMessage{
		Version:        messages.Version,
		Timestamp:      time.Now().UTC().Format(time.RFC3339),
		Sender:         "agent:coder",
		Recipient:      "user:alice",
		Msg:            "unknown conversation id",
		Type:           messages.TypeInstruction,
		ConversationID: "conv-does-not-exist",
		Conversation:   &messages.Conversation{Surface: "discord", ExternalRef: "12345", Kind: "group"},
	}
	require.NoError(t, proxy.PublishUserMessage(ctx, projectID, userID, missingIDMsg))
	require.NotNil(t, missingIDMsg.Conversation)

	capBus.mu.Lock()
	defer capBus.mu.Unlock()
	require.Len(t, capBus.published, len(threadCases)+4)

	for i, tc := range threadCases {
		got := capBus.published[i]
		require.NotNil(t, got.Conversation, "channel %s must emit translated Conversation", tc.channel)
		assert.Equal(t, tc.surface, got.Conversation.Surface)
		assert.Equal(t, tc.threadID, got.Conversation.ExternalRef, "channel %s must strip thread:<proj>: prefix", tc.channel)
		assert.Equal(t, "group", got.Conversation.Kind)
		assert.Equal(t, tc.channel, got.Channel)
		assert.Equal(t, tc.threadID, got.ThreadID)
		assert.NotEmpty(t, got.ConversationID)
	}

	gotDM := capBus.published[len(threadCases)]
	require.NotNil(t, gotDM.Conversation, "DM conversation must emit native Conversation with kind=direct")
	assert.Equal(t, "native", gotDM.Conversation.Surface)
	assert.Equal(t, "direct", gotDM.Conversation.Kind)
	assert.Empty(t, gotDM.Conversation.ExternalRef, "DM conversation must never emit hub key as ExternalRef")
	assert.Empty(t, gotDM.Conversation.ParentRef)
	assert.Equal(t, dmConvRes.ConversationID, gotDM.ConversationID)
	assert.Equal(t, "discord", gotDM.Channel)
	assert.Equal(t, dmRef, gotDM.ThreadID)

	gotNative := capBus.published[len(threadCases)+1]
	require.NotNil(t, gotNative.Conversation)
	assert.Equal(t, "native", gotNative.Conversation.Surface)
	assert.Equal(t, "group", gotNative.Conversation.Kind)
	assert.Equal(t, "Architecture", gotNative.Conversation.DisplayName)
	assert.Empty(t, gotNative.Conversation.ExternalRef)
	assert.Empty(t, gotNative.Conversation.ParentRef)

	gotEmptyID := capBus.published[len(threadCases)+2]
	assert.Nil(t, gotEmptyID.Conversation, "empty ConversationID must clear pre-set Conversation")

	gotMissingID := capBus.published[len(threadCases)+3]
	assert.Nil(t, gotMissingID.Conversation, "failed lookup must clear pre-set Conversation")
}

// TestDeliverToAgent_DoesNotMutateSharedMessageConversationID guards
// deliverToAgent's entry-copy invariant: deliverToAgent copies msg on entry so
// setting ConversationID on the private copy for the delivery log never
// mutates the caller's or event bus's shared *messages.StructuredMessage
// (ptone/scion#5509).
func TestDeliverToAgent_DoesNotMutateSharedMessageConversationID(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	setupBrokerTestAgent(t, s, projectID, "test-agent", "running")

	events := NewChannelEventPublisher()
	defer events.Close()

	b := eventbus.NewInProcessEventBus(slog.Default())
	defer func() { _ = b.Close() }()

	dispatcher := &brokerMockDispatcher{}
	var logBuf bytes.Buffer
	msgLogger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	proxy := NewMessageBrokerProxy(b, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	proxy.messageLog = msgLogger

	msg := messages.NewInstruction("user:alice", "agent:test-agent", "hello agent")
	msg.ThreadID = "test-thread-1"
	require.Empty(t, msg.ConversationID, "precondition: shared message starts without ConversationID")

	proxy.deliverToAgent(context.Background(), projectID, "test-agent", msg)

	assert.Empty(t, msg.ConversationID, "deliverToAgent must not mutate ConversationID on the shared message")

	var deliveredLine string
	for _, line := range strings.Split(logBuf.String(), "\n") {
		if strings.Contains(line, "broker message delivered") {
			deliveredLine = line
		}
	}
	require.NotEmpty(t, deliveredLine, "expected 'broker message delivered' log line, got:\n%s", logBuf.String())
	assert.Contains(t, deliveredLine, "conversation_id=", "delivery log line must still record the resolved conversation_id")
}
