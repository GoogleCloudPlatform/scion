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
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// listenNotifierEventPublisher wraps ChannelEventPublisher to also implement
// conduitListenNotifier so tests can simulate PostgreSQL LISTEN reconnects.
type listenNotifierEventPublisher struct {
	*ChannelEventPublisher
	mu        sync.Mutex
	listeners map[int]func()
	nextID    int
}

func newListenNotifierEventPublisher() *listenNotifierEventPublisher {
	return &listenNotifierEventPublisher{
		ChannelEventPublisher: NewChannelEventPublisher(),
		listeners:             make(map[int]func()),
	}
}

func (p *listenNotifierEventPublisher) AddOnListen(fn func()) func() {
	p.mu.Lock()
	id := p.nextID
	p.nextID++
	p.listeners[id] = fn
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		delete(p.listeners, id)
		p.mu.Unlock()
	}
}

func (p *listenNotifierEventPublisher) triggerListenReconnect() {
	p.mu.Lock()
	fns := make([]func(), 0, len(p.listeners))
	for _, fn := range p.listeners {
		fns = append(fns, fn)
	}
	p.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

func TestProxyUserCache_NormalizationAndMethods(t *testing.T) {
	c := NewProxyUserCache()
	alice := NewAuthenticatedUser("u-alice", "alice@example.com", "Alice", "member", string(ClientTypeWeb))
	bob := NewAuthenticatedUser("u-bob", "bob@example.com", "Bob", "member", string(ClientTypeWeb))

	c.Set("  Alice@Example.COM  ", alice)
	c.Set("bob@example.com", bob)

	got, ok := c.Get("alice@example.com")
	require.True(t, ok)
	assert.Equal(t, "u-alice", got.ID())

	got, ok = c.Get("ALICE@EXAMPLE.COM")
	require.True(t, ok)
	assert.Equal(t, "u-alice", got.ID())

	// InvalidateEmail normalizes case and whitespace and preserves other keys.
	c.InvalidateEmail("  ALICE@example.com ")
	_, ok = c.Get("alice@example.com")
	assert.False(t, ok)
	_, ok = c.Get("bob@example.com")
	assert.True(t, ok)

	// Clear evicts everything.
	c.Clear()
	_, ok = c.Get("bob@example.com")
	assert.False(t, ok)
}

func TestProxyUserCache_CrossReplicaInvalidationAndReconnectClear(t *testing.T) {
	pub := newListenNotifierEventPublisher()
	defer pub.Close()

	srvA := &Server{proxyUserCache: NewProxyUserCache()}
	srvB := &Server{proxyUserCache: NewProxyUserCache()}
	srvA.SetEventPublisher(pub)
	srvB.SetEventPublisher(pub)
	defer srvA.unbindProxyUserCacheInvalidationEvents()
	defer srvB.unbindProxyUserCacheInvalidationEvents()

	alice := NewAuthenticatedUser("u-alice", "alice@example.com", "Alice", "member", string(ClientTypeWeb))
	bob := NewAuthenticatedUser("u-bob", "bob@example.com", "Bob", "member", string(ClientTypeWeb))
	carol := NewAuthenticatedUser("u-carol", "carol@example.com", "Carol", "member", string(ClientTypeWeb))

	srvA.proxyUserCache.Set("alice@example.com", alice)
	srvB.proxyUserCache.Set("ALICE@EXAMPLE.COM", alice)
	srvB.proxyUserCache.Set("bob@example.com", bob)

	// 1. Single-email invalidation on Hub A propagates to Hub B without evicting bob.
	srvA.InvalidateProxyUserCache("Alice@Example.com")
	_, okA := srvA.proxyUserCache.Get("alice@example.com")
	assert.False(t, okA)
	require.Eventually(t, func() bool {
		_, ok := srvB.proxyUserCache.Get("alice@example.com")
		return !ok
	}, 2*time.Second, 10*time.Millisecond, "Hub B should evict alice@example.com via s.events")
	_, okBob := srvB.proxyUserCache.Get("bob@example.com")
	assert.True(t, okBob, "unrelated user bob@example.com must remain cached on Hub B")

	// 2. Dual-email invalidation (email rename) evicts BOTH old and new emails on Hub B.
	srvB.proxyUserCache.Set("old@example.com", alice)
	srvB.proxyUserCache.Set("new@example.com", alice)
	srvB.proxyUserCache.Set("carol@example.com", carol)
	srvA.InvalidateProxyUserCache("OLD@example.com", "NEW@example.com")
	require.Eventually(t, func() bool {
		_, okOld := srvB.proxyUserCache.Get("old@example.com")
		_, okNew := srvB.proxyUserCache.Get("new@example.com")
		return !okOld && !okNew
	}, 2*time.Second, 10*time.Millisecond, "Hub B should evict both old and new emails on rename")
	_, okCarol := srvB.proxyUserCache.Get("carol@example.com")
	assert.True(t, okCarol)

	// 3. Empty/malformed payload clears Hub B's cache fail-safe.
	srvB.proxyUserCache.Set("bob@example.com", bob)
	pub.PublishRaw(proxyUserCacheInvalidateSubject, map[string]any{})
	require.Eventually(t, func() bool {
		_, okB := srvB.proxyUserCache.Get("bob@example.com")
		_, okC := srvB.proxyUserCache.Get("carol@example.com")
		return !okB && !okC
	}, 2*time.Second, 10*time.Millisecond, "empty invalidation payload must Clear() cache fail-safe")

	// 4. Malformed JSON directly handled by applyProxyUserCacheInvalidationEvent clears cache.
	srvB.proxyUserCache.Set("bob@example.com", bob)
	srvB.applyProxyUserCacheInvalidationEvent([]byte("{not-json"))
	_, okBob = srvB.proxyUserCache.Get("bob@example.com")
	assert.False(t, okBob, "malformed payload must Clear() cache fail-safe")

	// 5. PostgreSQL LISTEN reconnect hook clears cache on Hub B.
	srvB.proxyUserCache.Set("bob@example.com", bob)
	srvB.proxyUserCache.Set("carol@example.com", carol)
	pub.triggerListenReconnect()
	_, okBob = srvB.proxyUserCache.Get("bob@example.com")
	_, okCarol = srvB.proxyUserCache.Get("carol@example.com")
	assert.False(t, okBob, "LISTEN reconnect must Clear() ProxyUserCache")
	assert.False(t, okCarol, "LISTEN reconnect must Clear() ProxyUserCache")
}

func TestProxyUserCache_EpochPreventsWriteAfterInvalidate(t *testing.T) {
	c := NewProxyUserCache()
	alice := NewAuthenticatedUser("u-alice", "alice@example.com", "Alice", "member", string(ClientTypeWeb))
	bob := NewAuthenticatedUser("u-bob", "bob@example.com", "Bob", "member", string(ClientTypeWeb))

	// Initial miss captures epoch 0; matching epoch stores cleanly.
	_, epoch0, ok := c.GetWithEpoch("alice@example.com")
	require.False(t, ok)
	assert.Equal(t, uint64(0), epoch0)
	assert.True(t, c.SetIfEpoch("alice@example.com", alice, epoch0))
	got, epochHit, ok := c.GetWithEpoch("alice@example.com")
	require.True(t, ok)
	assert.Equal(t, "u-alice", got.ID())
	assert.Equal(t, epoch0, epochHit)

	// Interleaved InvalidateEmail while an uncached lookup is in flight bumps
	// the epoch and rejects the stale SetIfEpoch.
	_, bobEpoch, ok := c.GetWithEpoch("bob@example.com")
	require.False(t, ok)
	c.InvalidateEmail("bob@example.com")
	assert.Greater(t, c.Epoch(), bobEpoch)
	assert.False(t, c.SetIfEpoch("bob@example.com", bob, bobEpoch), "stale SetIfEpoch after InvalidateEmail must be rejected")
	_, ok = c.Get("bob@example.com")
	assert.False(t, ok, "rejected stale entry must not be present in cache")

	// Interleaved Clear also bumps the epoch and rejects stale SetIfEpoch.
	_, bobEpoch2, ok := c.GetWithEpoch("bob@example.com")
	require.False(t, ok)
	c.Clear()
	assert.Greater(t, c.Epoch(), bobEpoch2)
	assert.False(t, c.SetIfEpoch("bob@example.com", bob, bobEpoch2), "stale SetIfEpoch after Clear must be rejected")
	_, ok = c.Get("bob@example.com")
	assert.False(t, ok)

	// Subsequent fresh lookup observes the new epoch and populates the cache.
	_, bobEpoch3, ok := c.GetWithEpoch("bob@example.com")
	require.False(t, ok)
	assert.True(t, c.SetIfEpoch("bob@example.com", bob, bobEpoch3))
	gotBob, ok := c.Get("bob@example.com")
	require.True(t, ok)
	assert.Equal(t, "u-bob", gotBob.ID())

	// Concurrent stress test for race detector safety.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_, ep, _ := c.GetWithEpoch("alice@example.com")
				c.SetIfEpoch("alice@example.com", alice, ep)
				if j%10 == 0 {
					c.InvalidateEmail("alice@example.com")
				}
				if j%37 == 0 {
					c.Clear()
				}
			}
		}()
	}
	wg.Wait()
}
