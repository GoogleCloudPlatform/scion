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
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/stretchr/testify/require"
)

// failOnceSubBus wraps an EventBus and injects a single transient error on
// the first Subscribe call matching each configured pattern, while counting
// all Subscribe attempts per pattern.
type failOnceSubBus struct {
	eventbus.EventBus
	mu          sync.Mutex
	failOnce    map[string]bool
	subAttempts map[string]int
}

func newFailOnceSubBus(inner eventbus.EventBus, patterns ...string) *failOnceSubBus {
	m := make(map[string]bool, len(patterns))
	for _, p := range patterns {
		m[p] = true
	}
	return &failOnceSubBus{
		EventBus:    inner,
		failOnce:    m,
		subAttempts: make(map[string]int),
	}
}

func (b *failOnceSubBus) Subscribe(pattern string, h eventbus.EventHandler) (eventbus.Subscription, error) {
	b.mu.Lock()
	b.subAttempts[pattern]++
	shouldFail := b.failOnce[pattern]
	if shouldFail {
		delete(b.failOnce, pattern)
	}
	b.mu.Unlock()
	if shouldFail {
		return nil, errors.New("transient spoke subscribe RPC failure")
	}
	return b.EventBus.Subscribe(pattern, h)
}

func (b *failOnceSubBus) attempts(pattern string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.subAttempts[pattern]
}

// gatedSubBus pauses the first Subscribe matching gatedPattern until release
// is closed, while counting all Subscribe attempts per pattern.
type gatedSubBus struct {
	eventbus.EventBus
	gatedPattern string
	entered      chan struct{}
	release      chan struct{}
	once         sync.Once
	relOnce      sync.Once

	mu          sync.Mutex
	subAttempts map[string]int
}

func (b *gatedSubBus) unlock() {
	b.relOnce.Do(func() { close(b.release) })
}

func newGatedSubBus(inner eventbus.EventBus, gatedPattern string) *gatedSubBus {
	return &gatedSubBus{
		EventBus:     inner,
		gatedPattern: gatedPattern,
		entered:      make(chan struct{}),
		release:      make(chan struct{}),
		subAttempts:  make(map[string]int),
	}
}

func (b *gatedSubBus) Subscribe(pattern string, h eventbus.EventHandler) (eventbus.Subscription, error) {
	b.mu.Lock()
	b.subAttempts[pattern]++
	b.mu.Unlock()
	if pattern == b.gatedPattern {
		b.once.Do(func() {
			close(b.entered)
			<-b.release
		})
	}
	return b.EventBus.Subscribe(pattern, h)
}

func (b *gatedSubBus) attempts(pattern string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.subAttempts[pattern]
}

func waitBrokerSubSignal(t *testing.T, ch <-chan struct{}, d time.Duration, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(d):
		t.Fatalf("timed out after %s waiting for %s", d, desc)
	}
}

// TestMessageBrokerProxy_SubscriptionStateRecoveryAndSerialization verifies
// regression coverage for ptone/scion#10603 (TLA+ finding D5):
//
//   - D5a: transient Subscribe errors in subscribeAgent and
//     subscribeProjectBroadcast must not poison subscribedTopics; subsequent
//     calls retry and deliver messages.
//   - D5b: concurrent callers for the same agent or broadcast topic wait until
//     bus.Subscribe completes rather than returning early and dropping
//     messages, and must not double-subscribe.
//   - D5c: ensureSubscriptionsForRunningAgent must not set runningSeen when
//     any of its subscriptions fail, so a subsequent running status retries.
func TestMessageBrokerProxy_SubscriptionStateRecoveryAndSerialization(t *testing.T) {
	t.Run("D5a_TransientSubscribeErrorRetriesAndDelivers", func(t *testing.T) {
		s := newBrokerTestStore(t)
		projectID := setupBrokerTestProject(t, s)
		setupBrokerTestAgent(t, s, projectID, "worker-1", "running")

		events := NewChannelEventPublisher()
		t.Cleanup(events.Close)
		inproc := eventbus.NewInProcessEventBus(slog.Default())
		t.Cleanup(func() { _ = inproc.Close() })

		agentTopic := eventbus.TopicAgentMessages(projectID, "worker-1")
		bcastTopic := eventbus.TopicProjectBroadcast(projectID)
		bus := newFailOnceSubBus(inproc, agentTopic, bcastTopic)

		dispatcher := &brokerMockDispatcher{}
		proxy := NewMessageBrokerProxy(bus, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
		t.Cleanup(proxy.Stop)

		// First call hits transient Subscribe error on agentTopic and bcastTopic.
		require.NoError(t, proxy.EnsureProjectSubscriptions(context.Background(), projectID))
		require.Equal(t, 1, bus.attempts(agentTopic))
		require.Equal(t, 1, bus.attempts(bcastTopic))

		// Second call after transient error clears must retry both topics.
		require.NoError(t, proxy.EnsureProjectSubscriptions(context.Background(), projectID))
		require.Equal(t, 2, bus.attempts(agentTopic), "agentTopic should be retried after transient error")
		require.Equal(t, 2, bus.attempts(bcastTopic), "bcastTopic should be retried after transient error")

		// Publishing to the agent and project broadcast must now be delivered.
		require.NoError(t, proxy.PublishMessage(context.Background(), projectID,
			messages.NewInstruction("user:alice", "agent:worker-1", "delivered-after-retry")))
		require.NoError(t, proxy.PublishBroadcast(context.Background(), projectID,
			messages.NewInstruction("user:alice", "project:"+projectID, "bcast-delivered-after-retry")))

		require.Eventually(t, func() bool {
			return len(dispatcher.getMessages()) >= 2
		}, 2*time.Second, 20*time.Millisecond, "expected both direct and broadcast messages to be delivered after retry")
	})

	t.Run("D5b_ConcurrentAgentSubscribeWaitsAndDoesNotDoubleSubscribe", func(t *testing.T) {
		s := newBrokerTestStore(t)
		projectID := setupBrokerTestProject(t, s)
		setupBrokerTestAgent(t, s, projectID, "worker-2", "running")

		events := NewChannelEventPublisher()
		t.Cleanup(events.Close)
		inproc := eventbus.NewInProcessEventBus(slog.Default())
		t.Cleanup(func() { _ = inproc.Close() })

		agentTopic := eventbus.TopicAgentMessages(projectID, "worker-2")
		bus := newGatedSubBus(inproc, agentTopic)
		t.Cleanup(bus.unlock)

		dispatcher := &brokerMockDispatcher{}
		proxy := NewMessageBrokerProxy(bus, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
		t.Cleanup(proxy.Stop)

		// Goroutine 1 starts subscribing agentTopic and pauses inside p.bus.Subscribe.
		sub1Done := make(chan struct{})
		go func() {
			proxy.subscribeAgent(projectID, "worker-2")
			close(sub1Done)
		}()
		waitBrokerSubSignal(t, bus.entered, 5*time.Second, "subscribeAgent to enter bus.Subscribe")

		// Goroutine 2 calls EnsureProjectSubscriptions concurrently; it must wait
		// until Goroutine 1's Subscribe completes rather than returning early.
		ensureDone := make(chan error, 1)
		go func() {
			ensureDone <- proxy.EnsureProjectSubscriptions(context.Background(), projectID)
		}()

		select {
		case err := <-ensureDone:
			t.Fatalf("EnsureProjectSubscriptions returned early (err=%v) before bus.Subscribe completed", err)
		case <-time.After(50 * time.Millisecond):
			// Expected: blocked waiting for in-flight Subscribe.
		}

		// Release Goroutine 1 and confirm both callers complete cleanly.
		bus.unlock()
		waitBrokerSubSignal(t, sub1Done, 5*time.Second, "subscribeAgent to finish")
		select {
		case err := <-ensureDone:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for EnsureProjectSubscriptions to finish")
		}
		require.Equal(t, 1, bus.attempts(agentTopic), "concurrent callers must not double-subscribe")

		// Publishing immediately after EnsureProjectSubscriptions returns must be delivered.
		require.NoError(t, proxy.PublishMessage(context.Background(), projectID,
			messages.NewInstruction("user:alice", "agent:worker-2", "delivered-after-wait")))

		require.Eventually(t, func() bool {
			return len(dispatcher.getMessages()) == 1
		}, 2*time.Second, 20*time.Millisecond, "message published after EnsureProjectSubscriptions must be delivered")
	})

	t.Run("D5b_ConcurrentBroadcastSubscribeWaitsAndDoesNotDoubleSubscribe", func(t *testing.T) {
		s := newBrokerTestStore(t)
		projectID := setupBrokerTestProject(t, s)
		setupBrokerTestAgent(t, s, projectID, "worker-2b", "running")

		events := NewChannelEventPublisher()
		t.Cleanup(events.Close)
		inproc := eventbus.NewInProcessEventBus(slog.Default())
		t.Cleanup(func() { _ = inproc.Close() })

		bcastTopic := eventbus.TopicProjectBroadcast(projectID)
		bus := newGatedSubBus(inproc, bcastTopic)
		t.Cleanup(bus.unlock)

		dispatcher := &brokerMockDispatcher{}
		proxy := NewMessageBrokerProxy(bus, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
		t.Cleanup(proxy.Stop)

		sub1Done := make(chan struct{})
		go func() {
			proxy.subscribeProjectBroadcast(projectID)
			close(sub1Done)
		}()
		waitBrokerSubSignal(t, bus.entered, 5*time.Second, "subscribeProjectBroadcast to enter bus.Subscribe")

		sub2Done := make(chan struct{})
		go func() {
			proxy.subscribeProjectBroadcast(projectID)
			close(sub2Done)
		}()

		select {
		case <-sub2Done:
			t.Fatalf("second subscribeProjectBroadcast returned early before bus.Subscribe completed")
		case <-time.After(50 * time.Millisecond):
		}

		bus.unlock()
		waitBrokerSubSignal(t, sub1Done, 5*time.Second, "first subscribeProjectBroadcast to finish")
		waitBrokerSubSignal(t, sub2Done, 5*time.Second, "second subscribeProjectBroadcast to finish")
		require.Equal(t, 1, bus.attempts(bcastTopic), "concurrent broadcast callers must not double-subscribe")

		require.NoError(t, proxy.PublishBroadcast(context.Background(), projectID,
			messages.NewInstruction("user:alice", "project:"+projectID, "bcast-delivered-after-wait")))

		require.Eventually(t, func() bool {
			return len(dispatcher.getMessages()) == 1
		}, 2*time.Second, 20*time.Millisecond, "broadcast published after subscribeProjectBroadcast must be delivered")
	})

	t.Run("D5c_RunningSeenNotPoisonedWhenSubscribeFails", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			failPattern func(projectID, slug string) string
		}{
			{
				name:        "userMessagesFailure",
				failPattern: func(projectID, _ string) string { return eventbus.TopicAllUserMessages(projectID) },
			},
			{
				name:        "agentTopicFailure",
				failPattern: func(projectID, slug string) string { return eventbus.TopicAgentMessages(projectID, slug) },
			},
			{
				name:        "broadcastTopicFailure",
				failPattern: func(projectID, _ string) string { return eventbus.TopicProjectBroadcast(projectID) },
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := newBrokerTestStore(t)
				projectID := setupBrokerTestProject(t, s)
				agent := setupBrokerTestAgent(t, s, projectID, "worker-3", "running")

				events := NewChannelEventPublisher()
				t.Cleanup(events.Close)
				inproc := eventbus.NewInProcessEventBus(slog.Default())
				t.Cleanup(func() { _ = inproc.Close() })

				allTopics := []string{
					eventbus.TopicAgentMessages(projectID, agent.Slug),
					eventbus.TopicProjectBroadcast(projectID),
					eventbus.TopicAllUserMessages(projectID),
				}
				targetTopic := tc.failPattern(projectID, agent.Slug)
				bus := newFailOnceSubBus(inproc, targetTopic)

				dispatcher := &brokerMockDispatcher{}
				proxy := NewMessageBrokerProxy(bus, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
				t.Cleanup(proxy.Stop)

				// First running status event: targetTopic fails transiently, so runningSeen must not be set.
				proxy.ensureSubscriptionsForRunningAgent(projectID, agent.ID)
				require.Equal(t, 1, bus.attempts(targetTopic))
				for _, topic := range allTopics {
					if topic != targetTopic {
						require.Equal(t, 1, bus.attempts(topic), "sibling topic %s should subscribe once on first call", topic)
					}
				}

				// Second running status event: must retry targetTopic and succeed without re-subscribing siblings.
				proxy.ensureSubscriptionsForRunningAgent(projectID, agent.ID)
				require.Equal(t, 2, bus.attempts(targetTopic), "runningSeen should not suppress retry after failed subscribe")
				for _, topic := range allTopics {
					if topic != targetTopic {
						require.Equal(t, 1, bus.attempts(topic), "sibling topic %s must stay at 1 attempt on retry", topic)
					}
				}

				// Third running status event: all subscriptions succeeded, so runningSeen short-circuits.
				proxy.ensureSubscriptionsForRunningAgent(projectID, agent.ID)
				require.Equal(t, 2, bus.attempts(targetTopic))
				for _, topic := range allTopics {
					if topic != targetTopic {
						require.Equal(t, 1, bus.attempts(topic), "sibling topic %s must stay at 1 attempt after runningSeen", topic)
					}
				}
			})
		}
	})
}
