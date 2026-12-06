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
	"strings"
	"sync"
)

// proxyUserCacheInvalidateSubject is published over s.events (PostgreSQL
// LISTEN/NOTIFY in HA deployments) whenever a user is suspended, deleted, or
// has their email renamed so every replica immediately drops cached proxy-auth
// resolutions for those email addresses. It is a non-project subject, so SSE
// clients cannot subscribe to it.
const proxyUserCacheInvalidateSubject = "proxy.user_cache.invalidate"

type proxyUserCacheInvalidateEvent struct {
	Email  string   `json:"email,omitempty"`
	Emails []string `json:"emails,omitempty"`
}

func (s *Server) ensureProxyUserCache() *ProxyUserCache {
	if s == nil {
		return NewProxyUserCache()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.proxyUserCache == nil {
		s.proxyUserCache = NewProxyUserCache()
	}
	return s.proxyUserCache
}

// clearProxyUserCache empties this replica's ProxyUserCache. Used on
// PostgreSQL LISTEN (re)connect and when an invalidation event carries an
// empty or malformed payload (fail-safe).
func (s *Server) clearProxyUserCache() {
	if s == nil {
		return
	}
	s.mu.RLock()
	cache := s.proxyUserCache
	s.mu.RUnlock()
	if cache != nil {
		cache.Clear()
	}
}

// InvalidateProxyUserCache invalidates the given email address(es) in this
// replica's ProxyUserCache and broadcasts the invalidation across replicas via
// s.events. Passing no emails clears the entire cache locally and broadcasts a
// clear signal.
func (s *Server) InvalidateProxyUserCache(emails ...string) {
	if s == nil {
		return
	}
	s.mu.RLock()
	cache := s.proxyUserCache
	events := s.events
	s.mu.RUnlock()

	normalized := make([]string, 0, len(emails))
	seen := make(map[string]struct{}, len(emails))
	for _, raw := range emails {
		norm := normalizeProxyUserCacheKey(raw)
		if norm == "" {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		normalized = append(normalized, norm)
	}

	if cache != nil {
		if len(normalized) == 0 {
			cache.Clear()
		} else {
			for _, em := range normalized {
				cache.InvalidateEmail(em)
			}
		}
	}

	if events != nil {
		evt := proxyUserCacheInvalidateEvent{Emails: normalized}
		if len(normalized) == 1 {
			evt.Email = normalized[0]
		}
		events.PublishRaw(proxyUserCacheInvalidateSubject, evt)
	}
}

// bindProxyUserCacheInvalidationEvents (re)binds this replica's ProxyUserCache
// to cross-replica invalidations on s.events and registers a LISTEN reconnect
// hook that clears the cache whenever the Postgres LISTEN channel reconnects
// (mirroring bindConduitGrantKeyEvents). Any previous binding is released first.
func (s *Server) bindProxyUserCacheInvalidationEvents() {
	if s == nil {
		return
	}
	s.proxyCacheBindMu.Lock()
	if s.proxyCacheUnbind != nil {
		s.proxyCacheUnbind()
		s.proxyCacheUnbind = nil
	}
	s.mu.RLock()
	events := s.events
	stopped := s.cleanupStarted
	s.mu.RUnlock()
	if events == nil || stopped {
		s.proxyCacheBindMu.Unlock()
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	var removeListen func()
	if ln, ok := events.(conduitListenNotifier); ok {
		removeListen = ln.AddOnListen(s.clearProxyUserCache)
	}
	ch, unsubscribe := events.Subscribe(proxyUserCacheInvalidateSubject)
	var once sync.Once
	release := func() {
		once.Do(func() {
			cancel()
			if removeListen != nil {
				removeListen()
			}
			if unsubscribe != nil {
				unsubscribe()
			}
		})
	}
	s.proxyCacheUnbind = release
	s.proxyCacheBindMu.Unlock()

	if ch != nil {
		go s.receiveProxyUserCacheInvalidations(ctx, ch)
	}
}

// unbindProxyUserCacheInvalidationEvents releases any active cross-replica
// ProxyUserCache invalidation subscription and LISTEN hook.
func (s *Server) unbindProxyUserCacheInvalidationEvents() {
	if s == nil {
		return
	}
	s.proxyCacheBindMu.Lock()
	unbind := s.proxyCacheUnbind
	s.proxyCacheUnbind = nil
	s.proxyCacheBindMu.Unlock()
	if unbind != nil {
		unbind()
	}
}

func (s *Server) receiveProxyUserCacheInvalidations(ctx context.Context, ch <-chan Event) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			s.applyProxyUserCacheInvalidationEvent(ev.Data)
		}
	}
}

func (s *Server) applyProxyUserCacheInvalidationEvent(data []byte) {
	if s == nil {
		return
	}
	s.mu.RLock()
	cache := s.proxyUserCache
	s.mu.RUnlock()
	if cache == nil {
		return
	}
	var payload proxyUserCacheInvalidateEvent
	if err := json.Unmarshal(data, &payload); err != nil {
		cache.Clear()
		return
	}
	invalidated := 0
	if em := strings.TrimSpace(payload.Email); em != "" {
		cache.InvalidateEmail(em)
		invalidated++
	}
	for _, em := range payload.Emails {
		if strings.TrimSpace(em) != "" {
			cache.InvalidateEmail(em)
			invalidated++
		}
	}
	if invalidated == 0 {
		cache.Clear()
	}
}
