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

package voice

import (
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/google/uuid"
)

var (
	// ErrSessionNotFound is returned uniformly when a requested session_id does
	// not exist or belongs to a different user (no cross-user existence oracle).
	ErrSessionNotFound = errors.New("voice session not found")
	// ErrConcurrencyLimit is returned when a user exceeds MaxConcurrentConnsPerUser.
	ErrConcurrencyLimit = errors.New("per-user concurrent voice connection limit exceeded")
)

type connHandle struct {
	supersedeOnce sync.Once
	supersedeCh   chan struct{}
}

func newConnHandle() *connHandle {
	return &connHandle{
		supersedeCh: make(chan struct{}),
	}
}

func (c *connHandle) triggerSupersede() {
	c.supersedeOnce.Do(func() {
		close(c.supersedeCh)
	})
}

// SessionRecord binds an in-memory voiceproto.Session to its owning user and
// preserves the caller's live Identity verbatim for downstream authorization.
type SessionRecord struct {
	SessionID      string
	OwnerUserID    string
	Identity       any
	Session        *voiceproto.Session
	ActiveConn     *connHandle
	CreatedAt      time.Time
	DisconnectedAt time.Time
}

// SessionRegistry tracks per-user active WebSocket connections and retained
// in-memory voice sessions under a single mutex.
type SessionRegistry struct {
	mu                         sync.Mutex
	bySessionID                map[string]*SessionRecord
	byUserID                   map[string][]*SessionRecord
	activeConnsByUser          map[string]int
	maxConcurrentConnsPerUser  int
	maxRetainedSessionsPerUser int
	disconnectedTTL            time.Duration
	clock                      func() time.Time
}

// NewSessionRegistry constructs a bounded per-user SessionRegistry.
func NewSessionRegistry(cfg Config) *SessionRegistry {
	cfg = cfg.withDefaults()
	return &SessionRegistry{
		bySessionID:                make(map[string]*SessionRecord),
		byUserID:                   make(map[string][]*SessionRecord),
		activeConnsByUser:          make(map[string]int),
		maxConcurrentConnsPerUser:  cfg.MaxConcurrentConnsPerUser,
		maxRetainedSessionsPerUser: cfg.MaxRetainedSessionsPerUser,
		disconnectedTTL:            cfg.DisconnectedSessionTTL,
		clock:                      cfg.Clock,
	}
}

// AcquireConn reserves a per-user concurrent WebSocket slot before upgrade.
func (r *SessionRegistry) AcquireConn(userID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.activeConnsByUser[userID] >= r.maxConcurrentConnsPerUser {
		return ErrConcurrencyLimit
	}
	r.activeConnsByUser[userID]++
	return nil
}

// ReleaseConn releases a per-user concurrent WebSocket slot on disconnect.
func (r *SessionRegistry) ReleaseConn(userID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n := r.activeConnsByUser[userID]; n <= 1 {
		delete(r.activeConnsByUser, userID)
	} else {
		r.activeConnsByUser[userID] = n - 1
	}
}

// AttachOrCreate attaches conn to an existing session owned by ownerUserID
// (superseding any prior active connection) or creates a new session when
// requestedSessionID is empty.
//
// If a prior connection was superseded, prevSupersede is non-nil and MUST be
// invoked by the caller outside the registry lock.
func (r *SessionRegistry) AttachOrCreate(
	ownerUserID string,
	liveIdentity any,
	requestedSessionID string,
	conn *connHandle,
	newSession func(sessionID string) *voiceproto.Session,
) (rec *SessionRecord, prevSupersede func(), err error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.clock()
	r.reapExpiredLocked(now)

	if requestedSessionID != "" {
		existing, ok := r.bySessionID[requestedSessionID]
		if !ok || existing.OwnerUserID != ownerUserID {
			return nil, nil, ErrSessionNotFound
		}
		if existing.ActiveConn != nil && existing.ActiveConn != conn {
			prev := existing.ActiveConn
			prevSupersede = prev.triggerSupersede
		}
		existing.ActiveConn = conn
		existing.Identity = liveIdentity
		existing.DisconnectedAt = time.Time{}
		return existing, prevSupersede, nil
	}

	r.evictOldestDisconnectedLocked(ownerUserID)

	sid := "vs_" + uuid.NewString()
	sess := newSession(sid)
	rec = &SessionRecord{
		SessionID:   sid,
		OwnerUserID: ownerUserID,
		Identity:    liveIdentity,
		Session:     sess,
		ActiveConn:  conn,
		CreatedAt:   now,
	}
	r.bySessionID[sid] = rec
	r.byUserID[ownerUserID] = append(r.byUserID[ownerUserID], rec)
	return rec, nil, nil
}

// Detach clears rec.ActiveConn only if it still points to conn, preventing a
// superseded connection's teardown from clobbering the replacement connection.
func (r *SessionRegistry) Detach(sessionID string, conn *connHandle) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	rec, ok := r.bySessionID[sessionID]
	if !ok || rec.ActiveConn != conn {
		return false
	}
	rec.ActiveConn = nil
	rec.DisconnectedAt = r.clock()
	return true
}

// ReapExpired removes disconnected sessions older than DisconnectedSessionTTL.
func (r *SessionRegistry) ReapExpired() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reapExpiredLocked(r.clock())
}

// SessionIdentity returns the live Identity stored on sessionID, if present.
func (r *SessionRegistry) SessionIdentity(sessionID string) (any, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.bySessionID[sessionID]
	if !ok {
		return nil, false
	}
	return rec.Identity, true
}

// SessionCountForUser returns the number of retained sessions for userID.
func (r *SessionRegistry) SessionCountForUser(userID string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.byUserID[userID])
}

func (r *SessionRegistry) reapExpiredLocked(now time.Time) int {
	if r.disconnectedTTL <= 0 {
		return 0
	}
	removed := 0
	for sid, rec := range r.bySessionID {
		if rec.ActiveConn != nil || rec.DisconnectedAt.IsZero() {
			continue
		}
		if now.Sub(rec.DisconnectedAt) >= r.disconnectedTTL {
			r.removeRecordLocked(sid, rec.OwnerUserID)
			removed++
		}
	}
	return removed
}

func (r *SessionRegistry) evictOldestDisconnectedLocked(userID string) {
	list := r.byUserID[userID]
	for len(list) >= r.maxRetainedSessionsPerUser {
		oldestIdx := -1
		for i, rec := range list {
			if rec.ActiveConn != nil {
				continue
			}
			if oldestIdx == -1 || rec.DisconnectedAt.Before(list[oldestIdx].DisconnectedAt) {
				oldestIdx = i
			}
		}
		if oldestIdx == -1 {
			break
		}
		victim := list[oldestIdx]
		r.removeRecordLocked(victim.SessionID, userID)
		list = r.byUserID[userID]
	}
}

func (r *SessionRegistry) removeRecordLocked(sessionID, ownerUserID string) {
	delete(r.bySessionID, sessionID)
	list := r.byUserID[ownerUserID]
	list = slices.DeleteFunc(list, func(rec *SessionRecord) bool {
		return rec.SessionID == sessionID
	})
	if len(list) == 0 {
		delete(r.byUserID, ownerUserID)
	} else {
		r.byUserID[ownerUserID] = list
	}
}
