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
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

// unsubNotifyingBus wraps an EventBus and invokes onUnsubscribe(pattern)
// immediately before delegating Subscription.Unsubscribe to the inner bus.
type unsubNotifyingBus struct {
	eventbus.EventBus
	onUnsubscribe func(pattern string)
}

func (b *unsubNotifyingBus) Subscribe(pattern string, h eventbus.EventHandler) (eventbus.Subscription, error) {
	sub, err := b.EventBus.Subscribe(pattern, h)
	if err != nil {
		return nil, err
	}
	return &unsubNotifyingSub{
		Subscription:  sub,
		pattern:       pattern,
		onUnsubscribe: b.onUnsubscribe,
	}, nil
}

type unsubNotifyingSub struct {
	eventbus.Subscription
	pattern       string
	onUnsubscribe func(pattern string)
}

func (s *unsubNotifyingSub) Unsubscribe() error {
	if s.onUnsubscribe != nil {
		s.onUnsubscribe(s.pattern)
	}
	return s.Subscription.Unsubscribe()
}

// TestMessageBrokerProxy_StopDoesNotDeadlockWithInFlightDelivery reproduces
// ptone/scion#9767: MessageBrokerProxy.Stop used to hold p.mu while calling
// sub.Unsubscribe(), which waits for the in-process subscriber queue to drain.
// An in-flight delivery calling idleSuspendGateActive() also takes p.mu,
// causing Stop and the delivery goroutine to deadlock.
func TestMessageBrokerProxy_StopDoesNotDeadlockWithInFlightDelivery(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	setupBrokerTestAgent(t, s, projectID, "test-agent", "running")

	events := NewChannelEventPublisher()
	t.Cleanup(events.Close)

	inproc := eventbus.NewInProcessEventBus(slog.Default())
	t.Cleanup(func() { _ = inproc.Close() })

	agentTopic := eventbus.TopicAgentMessages(projectID, "test-agent")
	unsubEntered := make(chan struct{})
	var unsubOnce sync.Once
	bus := &unsubNotifyingBus{
		EventBus: inproc,
		onUnsubscribe: func(pattern string) {
			if pattern == agentTopic {
				unsubOnce.Do(func() { close(unsubEntered) })
			}
		},
	}

	dispatcher := &brokerMockDispatcher{}
	proxy := NewMessageBrokerProxy(bus, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	proxy.SetIdleSuspendGate(func() bool { return false })

	inDelivery := make(chan struct{})
	releaseDelivery := make(chan struct{})
	proxy.holdOrDispatch = func(_ context.Context, _ *store.Agent, _ string, _ *store.Message, dispatchFn func() error) (bool, error) {
		close(inDelivery)
		<-releaseDelivery
		return false, dispatchFn()
	}

	proxy.Start()
	proxy.subscribeAgent(projectID, "test-agent")

	msg := messages.NewInstruction("user:alice", "agent:test-agent", "hello during stop")
	require.NoError(t, proxy.PublishMessage(context.Background(), projectID, msg))

	select {
	case <-inDelivery:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for delivery handler to start")
	}

	stopDone := make(chan struct{})
	go func() {
		proxy.Stop()
		close(stopDone)
	}()

	select {
	case <-unsubEntered:
	case <-time.After(5 * time.Second):
		close(releaseDelivery)
		t.Fatal("timed out waiting for Stop to begin unsubscribing agent topic")
	}

	// Unblock the in-flight delivery so it proceeds into dispatchWithBrokerRetry
	// -> idleSuspendGateActive() (which acquires p.mu).
	close(releaseDelivery)

	select {
	case <-stopDone:
	case <-time.After(5 * time.Second):
		t.Fatal("MessageBrokerProxy.Stop deadlocked with in-flight delivery")
	}

	require.Len(t, dispatcher.getMessages(), 1, "in-flight delivery should complete cleanly during Stop")
}

// TestMessageBrokerProxy_StopConcurrentSubscribeAndIdempotency verifies that:
//   - concurrent Stop calls are idempotent and race-free;
//   - concurrent subscribe / RequestSubscription / CancelSubscription calls
//     racing with Stop cannot leak subscriptions on the bus;
//   - subscriptions requested after Stop are rejected/cleaned up without leaking.
func TestMessageBrokerProxy_StopConcurrentSubscribeAndIdempotency(t *testing.T) {
	s := newBrokerTestStore(t)
	projectID := setupBrokerTestProject(t, s)
	setupBrokerTestAgent(t, s, projectID, "agent-a", "running")

	events := NewChannelEventPublisher()
	t.Cleanup(events.Close)

	inproc := eventbus.NewInProcessEventBus(slog.Default())
	t.Cleanup(func() { _ = inproc.Close() })

	var liveMu sync.Mutex
	liveCount := 0
	bus := &countingSubEventBus{
		EventBus: inproc,
		onDelta: func(d int) {
			liveMu.Lock()
			liveCount += d
			liveMu.Unlock()
		},
	}

	dispatcher := &brokerMockDispatcher{}
	proxy := NewMessageBrokerProxy(bus, s, events, func() AgentDispatcher { return dispatcher }, slog.Default())
	proxy.Start()

	var wg sync.WaitGroup
	// Concurrent Stop callers (idempotency).
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			proxy.Stop()
		}()
	}

	// Concurrent subscribe / plugin-subscribe / cancel callers racing with Stop.
	wg.Add(4)
	go func() {
		defer wg.Done()
		proxy.subscribeAgent(projectID, "agent-a")
	}()
	go func() {
		defer wg.Done()
		proxy.subscribeProjectBroadcast(projectID)
	}()
	go func() {
		defer wg.Done()
		_ = proxy.subscribeProjectUserMessages(projectID)
	}()
	go func() {
		defer wg.Done()
		_ = proxy.RequestSubscription("scion.project.race.>")
		_ = proxy.CancelSubscription("scion.project.race.>")
	}()

	wg.Wait()

	// Post-Stop calls must not leak subscriptions or panic.
	proxy.Stop()
	proxy.subscribeAgent(projectID, "agent-after-stop")
	proxy.subscribeProjectBroadcast(projectID)
	require.False(t, proxy.subscribeProjectUserMessages(projectID))
	require.ErrorIs(t, proxy.RequestSubscription("scion.project.after.>"), eventbus.ErrEventBusClosed)

	liveMu.Lock()
	remaining := liveCount
	liveMu.Unlock()
	require.Equal(t, 0, remaining, "all bus subscriptions must be unsubscribed after Stop")
}

// TestMessageBrokerProxy_CancelSubscriptionDoesNotHoldLockDuringUnsubscribe
// verifies that CancelSubscription releases p.mu before calling sub.Unsubscribe.
func TestMessageBrokerProxy_CancelSubscriptionDoesNotHoldLockDuringUnsubscribe(t *testing.T) {
	s := newBrokerTestStore(t)
	events := NewChannelEventPublisher()
	t.Cleanup(events.Close)

	inproc := eventbus.NewInProcessEventBus(slog.Default())
	t.Cleanup(func() { _ = inproc.Close() })

	unsubEntered := make(chan struct{})
	unsubRelease := make(chan struct{})
	pattern := "scion.project.plugin.>"
	bus := &unsubNotifyingBus{
		EventBus: inproc,
		onUnsubscribe: func(p string) {
			if p == pattern {
				close(unsubEntered)
				<-unsubRelease
			}
		},
	}

	proxy := NewMessageBrokerProxy(bus, s, events, func() AgentDispatcher { return &brokerMockDispatcher{} }, slog.Default())
	proxy.Start()
	t.Cleanup(proxy.Stop)

	require.NoError(t, proxy.RequestSubscription(pattern))

	cancelDone := make(chan error, 1)
	go func() {
		cancelDone <- proxy.CancelSubscription(pattern)
	}()

	select {
	case <-unsubEntered:
	case <-time.After(5 * time.Second):
		close(unsubRelease)
		t.Fatal("timed out waiting for CancelSubscription to call Unsubscribe")
	}

	// Taking p.mu via idleSuspendGateActive while Unsubscribe is blocked must
	// succeed immediately if p.mu was released before Unsubscribe.
	gateDone := make(chan struct{})
	go func() {
		_ = proxy.idleSuspendGateActive()
		close(gateDone)
	}()

	select {
	case <-gateDone:
	case <-time.After(2 * time.Second):
		close(unsubRelease)
		t.Fatal("CancelSubscription held p.mu across sub.Unsubscribe()")
	}

	close(unsubRelease)
	select {
	case err := <-cancelDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for CancelSubscription to finish")
	}
}

type countingSubEventBus struct {
	eventbus.EventBus
	onDelta func(int)
}

func (b *countingSubEventBus) Subscribe(pattern string, h eventbus.EventHandler) (eventbus.Subscription, error) {
	sub, err := b.EventBus.Subscribe(pattern, h)
	if err != nil {
		return nil, err
	}
	b.onDelta(1)
	return &countingSub{Subscription: sub, onDelta: b.onDelta}, nil
}

type countingSub struct {
	eventbus.Subscription
	onDelta func(int)
	once    sync.Once
}

func (s *countingSub) Unsubscribe() error {
	s.once.Do(func() { s.onDelta(-1) })
	return s.Subscription.Unsubscribe()
}
