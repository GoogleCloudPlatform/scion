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

package eventbus

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

func newTestEventBus() *InProcessEventBus {
	return NewInProcessEventBus(slog.Default())
}

func TestInProcessEventBus_PublishSubscribe(t *testing.T) {
	b := newTestEventBus()
	defer func() { _ = b.Close() }()

	var received *messages.StructuredMessage
	var receivedTopic string
	var wg sync.WaitGroup
	wg.Add(1)

	_, err := b.Subscribe("scion.project.g1.agent.myagent.messages", func(ctx context.Context, topic string, msg *messages.StructuredMessage) {
		receivedTopic = topic
		received = msg
		wg.Done()
	})
	if err != nil {
		t.Fatal(err)
	}

	msg := messages.NewInstruction("user:alice", "agent:myagent", "hello")
	err = b.Publish(context.Background(), "scion.project.g1.agent.myagent.messages", msg)
	if err != nil {
		t.Fatal(err)
	}

	wg.Wait()

	if received == nil {
		t.Fatal("expected message to be received")
	}
	if received.Msg != "hello" {
		t.Errorf("expected msg 'hello', got %q", received.Msg)
	}
	if receivedTopic != "scion.project.g1.agent.myagent.messages" {
		t.Errorf("expected topic 'scion.project.g1.agent.myagent.messages', got %q", receivedTopic)
	}
}

func TestInProcessEventBus_WildcardSubscribe(t *testing.T) {
	b := newTestEventBus()
	defer func() { _ = b.Close() }()

	var mu sync.Mutex
	var received []string

	// Subscribe with wildcard — match all agent messages in project g1
	_, err := b.Subscribe("scion.project.g1.agent.*.messages", func(ctx context.Context, topic string, msg *messages.StructuredMessage) {
		mu.Lock()
		received = append(received, msg.Msg)
		mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	msg1 := messages.NewInstruction("user:alice", "agent:a1", "msg1")
	msg2 := messages.NewInstruction("user:alice", "agent:a2", "msg2")

	_ = b.Publish(ctx, "scion.project.g1.agent.a1.messages", msg1)
	_ = b.Publish(ctx, "scion.project.g1.agent.a2.messages", msg2)

	// Should NOT match a different project
	msg3 := messages.NewInstruction("user:alice", "agent:a3", "msg3")
	_ = b.Publish(ctx, "scion.project.g2.agent.a3.messages", msg3)

	// Wait for delivery
	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 2 {
		t.Fatalf("expected 2 messages, got %d: %v", len(received), received)
	}
}

func TestInProcessEventBus_GreaterThanWildcard(t *testing.T) {
	b := newTestEventBus()
	defer func() { _ = b.Close() }()

	var mu sync.Mutex
	var received []string

	// Subscribe with > wildcard — match everything under project g1
	_, err := b.Subscribe("scion.project.g1.>", func(ctx context.Context, topic string, msg *messages.StructuredMessage) {
		mu.Lock()
		received = append(received, topic)
		mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	_ = b.Publish(ctx, "scion.project.g1.agent.a1.messages", messages.NewInstruction("u:a", "a:b", "m1"))
	_ = b.Publish(ctx, "scion.project.g1.broadcast", messages.NewInstruction("u:a", "project:g1", "m2"))
	_ = b.Publish(ctx, "scion.project.g2.broadcast", messages.NewInstruction("u:a", "project:g2", "m3")) // should NOT match

	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 2 {
		t.Fatalf("expected 2 messages, got %d: %v", len(received), received)
	}
}

func TestInProcessEventBus_BroadcastTopic(t *testing.T) {
	b := newTestEventBus()
	defer func() { _ = b.Close() }()

	var wg sync.WaitGroup
	wg.Add(2)

	// Two subscribers listening to the project broadcast topic
	for i := 0; i < 2; i++ {
		_, err := b.Subscribe("scion.project.g1.broadcast", func(ctx context.Context, topic string, msg *messages.StructuredMessage) {
			wg.Done()
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	msg := messages.NewInstruction("agent:lead", "project:g1", "hello all")
	msg.Broadcasted = true
	_ = b.Publish(context.Background(), "scion.project.g1.broadcast", msg)

	wg.Wait()
}

// TestInProcessEventBus_PropagatesPublisherContext verifies that the context
// passed to Publish is delivered to the subscriber handler. Regression for a
// bug where the dispatcher replaced the real ctx with context.Background(),
// preventing handlers from honoring cancellation or carrying publisher values.
func TestInProcessEventBus_PropagatesPublisherContext(t *testing.T) {
	b := newTestEventBus()
	defer func() { _ = b.Close() }()

	type ctxKey string
	const key ctxKey = "trace"

	got := make(chan string, 1)
	_, err := b.Subscribe("scion.project.g1.broadcast", func(ctx context.Context, topic string, msg *messages.StructuredMessage) {
		v, _ := ctx.Value(key).(string)
		got <- v
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.WithValue(context.Background(), key, "abc123")
	msg := messages.NewInstruction("u:a", "project:g1", "hi")
	if err := b.Publish(ctx, "scion.project.g1.broadcast", msg); err != nil {
		t.Fatal(err)
	}

	select {
	case v := <-got:
		if v != "abc123" {
			t.Fatalf("handler got ctx value %q, want %q — publisher ctx was not propagated", v, "abc123")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for handler")
	}
}

func TestInProcessEventBus_Unsubscribe(t *testing.T) {
	b := newTestEventBus()
	defer func() { _ = b.Close() }()

	var callCount atomic.Int32
	sub, err := b.Subscribe("scion.project.g1.broadcast", func(ctx context.Context, topic string, msg *messages.StructuredMessage) {
		callCount.Add(1)
	})
	if err != nil {
		t.Fatal(err)
	}

	msg := messages.NewInstruction("u:a", "g:g1", "m1")
	_ = b.Publish(context.Background(), "scion.project.g1.broadcast", msg)
	time.Sleep(50 * time.Millisecond)

	if callCount.Load() != 1 {
		t.Fatalf("expected 1 call before unsubscribe, got %d", callCount.Load())
	}

	_ = sub.Unsubscribe()

	_ = b.Publish(context.Background(), "scion.project.g1.broadcast", msg)
	time.Sleep(50 * time.Millisecond)

	if callCount.Load() != 1 {
		t.Fatalf("expected no additional calls after unsubscribe, got %d", callCount.Load())
	}
}

func TestInProcessEventBus_CloseStopsDelivery(t *testing.T) {
	b := newTestEventBus()

	callCount := 0
	_, err := b.Subscribe("scion.>", func(ctx context.Context, topic string, msg *messages.StructuredMessage) {
		callCount++
	})
	if err != nil {
		t.Fatal(err)
	}

	_ = b.Close()

	err = b.Publish(context.Background(), "scion.project.g1.broadcast",
		messages.NewInstruction("u:a", "g:g1", "after close"))
	if err != ErrEventBusClosed {
		t.Fatalf("expected ErrEventBusClosed, got %v", err)
	}

	_, err = b.Subscribe("scion.>", func(ctx context.Context, topic string, msg *messages.StructuredMessage) {})
	if err != ErrEventBusClosed {
		t.Fatalf("expected ErrEventBusClosed on Subscribe after Close, got %v", err)
	}
}

func TestInProcessEventBus_NoMatchNoDelivery(t *testing.T) {
	b := newTestEventBus()
	defer func() { _ = b.Close() }()

	callCount := 0
	_, err := b.Subscribe("scion.project.g1.agent.specific.messages", func(ctx context.Context, topic string, msg *messages.StructuredMessage) {
		callCount++
	})
	if err != nil {
		t.Fatal(err)
	}

	_ = b.Publish(context.Background(), "scion.project.g1.agent.other.messages",
		messages.NewInstruction("u:a", "a:other", "should not match"))
	time.Sleep(50 * time.Millisecond)

	if callCount != 0 {
		t.Fatalf("expected 0 calls for non-matching topic, got %d", callCount)
	}
}

// TestInProcessEventBus_UserTopicBufferFullReturnsError is a regression test
// for ptone/scion#2311: a user-message publish that cannot be queued because
// the matching subscriber's buffer is full must be reported to the caller
// instead of silently dropped.
func TestInProcessEventBus_UserTopicBufferFullReturnsError(t *testing.T) {
	topic := "scion.project.g1.user.alice.messages"
	msg := messages.NewInstruction("agent:a", "user:alice", "hi")
	b := newSaturatedSubscriberInproc(t, "scion.project.g1.user.*.messages", topic, msg)

	// The buffer is now full: the next publish must be dropped and reported.
	if err := b.Publish(context.Background(), topic, msg); !errors.Is(err, ErrSubscriberBufferFull) {
		t.Fatalf("expected ErrSubscriberBufferFull, got %v", err)
	}
}

// TestInProcessEventBus_NonUserTopicBufferFullStaysFireAndForget guards the
// size-gated scope of the ptone/scion#2311 fix: every topic other than
// user-messages keeps the historical fire-and-forget behaviour — the drop is
// logged but Publish still returns nil.
func TestInProcessEventBus_NonUserTopicBufferFullStaysFireAndForget(t *testing.T) {
	topic := "scion.project.g1.agent.myagent.messages"
	msg := messages.NewInstruction("user:alice", "agent:myagent", "hi")
	b := newSaturatedSubscriberInproc(t, "scion.project.g1.agent.*.messages", topic, msg)

	if err := b.Publish(context.Background(), topic, msg); err != nil {
		t.Fatalf("expected nil error for non-user-message topic drop (fire-and-forget unchanged), got %v", err)
	}
}

func TestTopicHelpers(t *testing.T) {
	tests := []struct {
		name     string
		got      string
		expected string
	}{
		{"agent messages", TopicAgentMessages("g1", "myagent"), "scion.project.g1.agent.myagent.messages"},
		{"project broadcast", TopicProjectBroadcast("g1"), "scion.project.g1.broadcast"},
		{"global broadcast", TopicGlobalBroadcast(), "scion.global.broadcast"},
		{"all agent messages", TopicAllAgentMessages("g1"), "scion.project.g1.agent.*.messages"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.got != tt.expected {
				t.Errorf("expected %q, got %q", tt.expected, tt.got)
			}
		})
	}
}

func TestSubjectMatchesPattern(t *testing.T) {
	tests := []struct {
		pattern string
		subject string
		match   bool
	}{
		{"a.b.c", "a.b.c", true},
		{"a.b.c", "a.b.d", false},
		{"a.*.c", "a.b.c", true},
		{"a.*.c", "a.x.c", true},
		{"a.*.c", "a.b.d", false},
		{"a.>", "a.b", true},
		{"a.>", "a.b.c", true},
		{"a.>", "a.b.c.d", true},
		{"a.>", "b.c", false},
		{"scion.project.*.broadcast", "scion.project.g1.broadcast", true},
		{"scion.project.g1.agent.*.messages", "scion.project.g1.agent.myagent.messages", true},
		{"scion.project.g1.agent.*.messages", "scion.project.g2.agent.myagent.messages", false},
	}
	for _, tt := range tests {
		t.Run(tt.pattern+"_"+tt.subject, func(t *testing.T) {
			got := subjectMatchesPattern(tt.pattern, tt.subject)
			if got != tt.match {
				t.Errorf("subjectMatchesPattern(%q, %q) = %v, want %v", tt.pattern, tt.subject, got, tt.match)
			}
		})
	}
}

func TestInProcessEventBus_SubscribeNilHandler(t *testing.T) {
	b := newTestEventBus()
	defer func() { _ = b.Close() }()

	sub, err := b.Subscribe("test.>", nil)
	if !errors.Is(err, ErrNilHandler) {
		t.Fatalf("Subscribe(nil) error = %v, want ErrNilHandler", err)
	}
	if sub != nil {
		t.Fatalf("Subscribe(nil) returned a non-nil subscription")
	}

	// The rejected subscription must not have been registered: a publish to a
	// matching topic must neither panic nor report a delivery problem.
	if err := b.Publish(context.Background(), "test.topic", &messages.StructuredMessage{}); err != nil {
		t.Fatalf("Publish after rejected Subscribe: %v", err)
	}
}

// TestInProcessEventBus_PublishDetachesHandlerContext is a regression test for
// D1 (ptone/scion#10602): InProcessEventBus.Publish is enqueue-only, so
// cancelling the publish context after Publish returns must not cancel the
// asynchronously executed handler, while still preserving context values.
func TestInProcessEventBus_PublishDetachesHandlerContext(t *testing.T) {
	b := newTestEventBus()
	defer func() { _ = b.Close() }()

	type ctxKey string
	const key ctxKey = "trace"

	allowHandler := make(chan struct{})
	type result struct {
		err error
		val string
	}
	got := make(chan result, 1)

	_, err := b.Subscribe("scion.project.g1.broadcast", func(ctx context.Context, _ string, _ *messages.StructuredMessage) {
		<-allowHandler
		v, _ := ctx.Value(key).(string)
		got <- result{err: ctx.Err(), val: v}
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), key, "trace-1"))
	if err := b.Publish(ctx, "scion.project.g1.broadcast", messages.NewInstruction("u:a", "project:g1", "hi")); err != nil {
		t.Fatal(err)
	}
	cancel()
	close(allowHandler)

	select {
	case res := <-got:
		if res.err != nil {
			t.Fatalf("handler saw ctx.Err() = %v, want nil", res.err)
		}
		if res.val != "trace-1" {
			t.Fatalf("handler saw ctx value %q, want %q", res.val, "trace-1")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for handler")
	}
}

// TestInProcessEventBus_CloseNoDeadlockWhenHandlerCallsBusMethods is a
// regression test for D2 (ptone/scion#10602): Close() must not hold b.mu while
// waiting on subscriber goroutines, or an active handler calling Publish,
// Subscribe, or Unsubscribe deadlocks Close() permanently.
func TestInProcessEventBus_CloseNoDeadlockWhenHandlerCallsBusMethods(t *testing.T) {
	cases := []struct {
		name   string
		action func(b *InProcessEventBus, selfSub Subscription)
	}{
		{
			name: "Publish",
			action: func(b *InProcessEventBus, _ Subscription) {
				_ = b.Publish(context.Background(), "scion.project.g1.broadcast",
					messages.NewInstruction("u:a", "project:g1", "nested"))
			},
		},
		{
			name: "Subscribe",
			action: func(b *InProcessEventBus, _ Subscription) {
				_, _ = b.Subscribe("scion.project.g1.other", func(context.Context, string, *messages.StructuredMessage) {})
			},
		},
		{
			name: "Unsubscribe",
			action: func(_ *InProcessEventBus, selfSub Subscription) {
				_ = selfSub.Unsubscribe()
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestEventBus()

			inHandler := make(chan struct{})
			proceed := make(chan struct{})
			var subMu sync.Mutex
			var sub Subscription

			s, err := b.Subscribe("scion.project.g1.broadcast", func(_ context.Context, _ string, _ *messages.StructuredMessage) {
				close(inHandler)
				<-proceed
				subMu.Lock()
				self := sub
				subMu.Unlock()
				tc.action(b, self)
			})
			if err != nil {
				t.Fatal(err)
			}
			subMu.Lock()
			sub = s
			subMu.Unlock()

			if err := b.Publish(context.Background(), "scion.project.g1.broadcast",
				messages.NewInstruction("u:a", "project:g1", "trigger")); err != nil {
				t.Fatal(err)
			}

			<-inHandler

			closeDone := make(chan error, 1)
			go func() {
				closeDone <- b.Close()
			}()

			// Give Close() a brief moment to acquire b.mu and reach <-sub.done.
			time.Sleep(20 * time.Millisecond)
			close(proceed)

			select {
			case err := <-closeDone:
				if err != nil {
					t.Fatalf("Close() returned unexpected error: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("Close() deadlocked when active handler called %s", tc.name)
			}
		})
	}
}
