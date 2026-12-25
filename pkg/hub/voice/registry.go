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
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/google/uuid"
)

var _ ProposalVerifier = (*SessionRegistry)(nil)

var (
	// ErrSessionNotFound is returned uniformly when a requested session_id does
	// not exist or belongs to a different user (no cross-user existence oracle).
	ErrSessionNotFound = errors.New("voice session not found")
	// ErrConcurrencyLimit is returned when a user exceeds MaxConcurrentConnsPerUser.
	ErrConcurrencyLimit = errors.New("per-user concurrent voice connection limit exceeded")
)

type closeSignal struct {
	wsCode  int
	errCode string
	errMsg  string
}

type connHandle struct {
	supersedeOnce sync.Once
	supersedeCh   chan struct{}

	closeOnce sync.Once
	closeCh   chan struct{}
	closeMu   sync.Mutex
	closeSig  closeSignal
}

func newConnHandle() *connHandle {
	return &connHandle{
		supersedeCh: make(chan struct{}),
		closeCh:     make(chan struct{}),
	}
}

func (c *connHandle) triggerSupersede() {
	c.supersedeOnce.Do(func() {
		close(c.supersedeCh)
	})
}

func (c *connHandle) triggerClose(wsCode int, errCode, errMsg string) {
	c.closeOnce.Do(func() {
		c.closeMu.Lock()
		c.closeSig = closeSignal{wsCode: wsCode, errCode: errCode, errMsg: errMsg}
		c.closeMu.Unlock()
		close(c.closeCh)
	})
}

func (c *connHandle) closeReason() closeSignal {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	return c.closeSig
}

// authSnapshotBox stores the latest live AuthSnapshot for a retained voice
// session so per-session dispatchers observe refreshed token expiry, session
// generation, and identity caveats across same-user reconnects.
type authSnapshotBox struct {
	mu   sync.RWMutex
	snap AuthSnapshot
}

func newAuthSnapshotBox(snap AuthSnapshot) *authSnapshotBox {
	return &authSnapshotBox{snap: snap}
}

func (b *authSnapshotBox) Get() AuthSnapshot {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.snap
}

func (b *authSnapshotBox) Set(snap AuthSnapshot) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.snap = snap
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
	// OnClose tears down per-session upstream provider connections and state.
	OnClose func()

	authSnap           *authSnapshotBox
	continuityMu       sync.Mutex
	continuity         *continuityState
	replyMetaMu        sync.Mutex
	replyIDByMsgID     map[string]string
	senderAgentByMsgID map[string]string
	replyToByMsgID     map[string]string
	replyRefByMsgID    map[string]string
	replyRefOrder      []string
	turnRefByReqID     map[string]string
	turnRefReqOrder    []string
	turnRefByMsgID     map[string]string
	clarifyOriginRef   string
	turnRefMsgOrder    []string
	lastConnRef        string
}

const maxDiagCorrEntries = 256

func (r *SessionRecord) bindContinuity(c *continuityState) *continuityState {
	r.continuityMu.Lock()
	defer r.continuityMu.Unlock()
	if r.continuity == nil {
		if c != nil {
			r.continuity = c
		} else {
			r.continuity = &continuityState{}
		}
	}
	return r.continuity
}

func (r *SessionRecord) continuityState() *continuityState {
	return r.bindContinuity(nil)
}

// SetAuthSnapshot updates the live AuthSnapshot observed by the session's
// dispatcher on reconnect.
func (r *SessionRecord) SetAuthSnapshot(snap AuthSnapshot) {
	if r.authSnap != nil {
		r.authSnap.Set(snap)
	}
}

// CurrentAuthSnapshot returns the latest AuthSnapshot bound to this session.
func (r *SessionRecord) CurrentAuthSnapshot() AuthSnapshot {
	if r.authSnap == nil {
		return AuthSnapshot{UserID: r.OwnerUserID, Identity: r.Identity}
	}
	return r.authSnap.Get()
}

// TrackReplyMeta records the durable reply ID and sender agent ID for a
// delivered message ID so presentation, terminal acks, and card replay can
// resolve durable state and live target authorization.
func (r *SessionRecord) TrackReplyMeta(messageID, replyID, senderAgentID string) {
	r.replyMetaMu.Lock()
	defer r.replyMetaMu.Unlock()
	if r.replyIDByMsgID == nil {
		r.replyIDByMsgID = make(map[string]string)
	}
	if r.senderAgentByMsgID == nil {
		r.senderAgentByMsgID = make(map[string]string)
	}
	if replyID != "" {
		r.replyIDByMsgID[messageID] = replyID
	}
	if senderAgentID != "" {
		r.senderAgentByMsgID[messageID] = senderAgentID
	}
}

// ReplyMeta returns the tracked durable reply ID and sender agent ID for messageID.
func (r *SessionRecord) ReplyMeta(messageID string) (replyID string, senderAgentID string, ok bool) {
	r.replyMetaMu.Lock()
	defer r.replyMetaMu.Unlock()
	rid, hasRID := r.replyIDByMsgID[messageID]
	sid, hasSID := r.senderAgentByMsgID[messageID]
	return rid, sid, hasRID || hasSID
}

// SwapConnRef records the current connection's opaque diagnostic reference on
// the session and returns the previous connection's reference (empty on the
// initial attach).
func (r *SessionRecord) SwapConnRef(connRef string) string {
	r.replyMetaMu.Lock()
	defer r.replyMetaMu.Unlock()
	prior := r.lastConnRef
	r.lastConnRef = connRef
	return prior
}

// EnsureReplyRef returns the stable 128-bit opaque reply_ref ("vr-...") for
// messageID, allocating and storing a new one if not already tracked.
func (r *SessionRecord) EnsureReplyRef(messageID string) string {
	if messageID == "" {
		return ""
	}
	r.replyMetaMu.Lock()
	defer r.replyMetaMu.Unlock()
	if r.replyRefByMsgID == nil {
		r.replyRefByMsgID = make(map[string]string)
	}
	if existing, ok := r.replyRefByMsgID[messageID]; ok {
		return existing
	}
	ref := newReplyRef()
	r.replyRefByMsgID[messageID] = ref
	r.replyRefOrder = append(r.replyRefOrder, messageID)
	for len(r.replyRefOrder) > maxDiagCorrEntries {
		oldest := r.replyRefOrder[0]
		r.replyRefOrder = r.replyRefOrder[1:]
		delete(r.replyRefByMsgID, oldest)
		delete(r.replyToByMsgID, oldest)
	}
	return ref
}

// ReplyRef returns the tracked reply_ref for messageID, or empty if unknown.
func (r *SessionRecord) ReplyRef(messageID string) string {
	r.replyMetaMu.Lock()
	defer r.replyMetaMu.Unlock()
	return r.replyRefByMsgID[messageID]
}

// TrackReplyLink associates a reply messageID with its authorized parent
// dispatch message ID (reply_to_message_id) for linked_turn_ref correlation.
func (r *SessionRecord) TrackReplyLink(messageID, replyToMessageID string) {
	if messageID == "" || replyToMessageID == "" {
		return
	}
	r.replyMetaMu.Lock()
	defer r.replyMetaMu.Unlock()
	if r.replyToByMsgID == nil {
		r.replyToByMsgID = make(map[string]string)
	}
	r.replyToByMsgID[messageID] = replyToMessageID
}

// TrackTurnRef records request_id -> turn_ref ("vt-...") with bounded retention.
func (r *SessionRecord) TrackTurnRef(requestID, turnRef string) {
	if requestID == "" || turnRef == "" {
		return
	}
	r.replyMetaMu.Lock()
	defer r.replyMetaMu.Unlock()
	if r.turnRefByReqID == nil {
		r.turnRefByReqID = make(map[string]string)
	}
	if _, exists := r.turnRefByReqID[requestID]; !exists {
		r.turnRefReqOrder = append(r.turnRefReqOrder, requestID)
	}
	r.turnRefByReqID[requestID] = turnRef
	for len(r.turnRefReqOrder) > maxDiagCorrEntries {
		oldest := r.turnRefReqOrder[0]
		r.turnRefReqOrder = r.turnRefReqOrder[1:]
		delete(r.turnRefByReqID, oldest)
	}
}

// TurnRefForRequest returns the tracked turn_ref for requestID, or empty.
func (r *SessionRecord) TurnRefForRequest(requestID string) string {
	if requestID == "" {
		return ""
	}
	r.replyMetaMu.Lock()
	defer r.replyMetaMu.Unlock()
	return r.turnRefByReqID[requestID]
}

// LinkDispatchMessage correlates a Hub-accepted dispatch message_id to the
// turn_ref of the originating requestID so delayed replies with
// reply_to_message_id can resolve linked_turn_ref.
func (r *SessionRecord) LinkDispatchMessage(requestID, dispatchMessageID string) {
	if requestID == "" || dispatchMessageID == "" {
		return
	}
	r.replyMetaMu.Lock()
	defer r.replyMetaMu.Unlock()
	turnRef, ok := r.turnRefByReqID[requestID]
	if !ok || turnRef == "" {
		return
	}
	if r.turnRefByMsgID == nil {
		r.turnRefByMsgID = make(map[string]string)
	}
	if _, exists := r.turnRefByMsgID[dispatchMessageID]; !exists {
		r.turnRefMsgOrder = append(r.turnRefMsgOrder, dispatchMessageID)
	}
	r.turnRefByMsgID[dispatchMessageID] = turnRef
	for len(r.turnRefMsgOrder) > maxDiagCorrEntries {
		oldest := r.turnRefMsgOrder[0]
		r.turnRefMsgOrder = r.turnRefMsgOrder[1:]
		delete(r.turnRefByMsgID, oldest)
	}
}

// LinkedTurnRefForReply returns the originating turn_ref for reply messageID
// via its authorized reply_to_message_id, or "unknown" when unlinked.
func (r *SessionRecord) LinkedTurnRefForReply(messageID string) string {
	r.replyMetaMu.Lock()
	defer r.replyMetaMu.Unlock()
	parentID := r.replyToByMsgID[messageID]
	if parentID == "" {
		return "unknown"
	}
	if ref := r.turnRefByMsgID[parentID]; ref != "" {
		return ref
	}
	return "unknown"
}

// SessionRegistry tracks per-user active WebSocket connections, per-user
// provider-turn rate limiters, and retained in-memory voice sessions under a
// single mutex.
type SessionRegistry struct {
	mu                         sync.Mutex
	bySessionID                map[string]*SessionRecord
	byUserID                   map[string][]*SessionRecord
	activeConnsByUser          map[string]int
	providerBucketsByUser      map[string]*tokenBucket
	recapClaimByUser           map[string]string
	providerTurnRatePerSec     float64
	providerTurnBurst          float64
	providerTurnSem            chan struct{}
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
		providerBucketsByUser:      make(map[string]*tokenBucket),
		recapClaimByUser:           make(map[string]string),
		providerTurnRatePerSec:     cfg.MaxProviderTurnsPerMinute / 60.0,
		providerTurnBurst:          cfg.MaxProviderTurnsBurst,
		providerTurnSem:            make(chan struct{}, cfg.MaxConcurrentProviderTurns),
		maxConcurrentConnsPerUser:  cfg.MaxConcurrentConnsPerUser,
		maxRetainedSessionsPerUser: cfg.MaxRetainedSessionsPerUser,
		disconnectedTTL:            cfg.DisconnectedSessionTTL,
		clock:                      cfg.Clock,
	}
}

// AllowProviderTurn enforces the per-user provider-turn rate limit across all
// concurrent sockets owned by userID.
func (r *SessionRegistry) AllowProviderTurn(userID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.clock()
	b, ok := r.providerBucketsByUser[userID]
	if !ok {
		b = newTokenBucket(r.providerTurnRatePerSec, r.providerTurnBurst, now)
		r.providerBucketsByUser[userID] = b
	}
	return b.Allow(now)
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

// TryClaimRecap acquires an exclusive per-user grouped catch-up recap claim
// for sessionID within this single Hub process so simultaneous tabs never
// double-speak the same pending replies. Callers MUST hold the returned
// release function through durable MarkDelegateRepliesRecapped completion (or
// cancel/disconnect) and recheck persisted store state after acquiring.
//
// Single-Hub limitation (pre-ptone/scion#12550): this guard enforces exclusion
// within one Hub replica only. Cross-replica multi-Hub exclusion requires
// #12550's DB-backed ContinuityStore.VerifyLeaseInTx + voice_playback_attempts.
func (r *SessionRegistry) TryClaimRecap(userID, sessionID string) (release func(), ok bool) {
	if userID == "" || sessionID == "" {
		return nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.recapClaimByUser == nil {
		r.recapClaimByUser = make(map[string]string)
	}
	if existing, busy := r.recapClaimByUser[userID]; busy && existing != "" {
		return nil, false
	}
	r.recapClaimByUser[userID] = sessionID
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.recapClaimByUser[userID] == sessionID {
				delete(r.recapClaimByUser, userID)
			}
		})
	}, true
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
	newSession func(sessionID string, snapBox *authSnapshotBox) (*voiceproto.Session, func(), error),
) (rec *SessionRecord, prevSupersede func(), err error) {
	var closers []func()
	defer func() {
		for _, fn := range closers {
			if fn != nil {
				fn()
			}
		}
	}()

	r.mu.Lock()
	now := r.clock()
	closers = append(closers, r.reapExpiredLocked(now)...)

	if requestedSessionID != "" {
		existing, ok := r.bySessionID[requestedSessionID]
		if !ok || existing.OwnerUserID != ownerUserID {
			r.mu.Unlock()
			return nil, nil, ErrSessionNotFound
		}
		if existing.ActiveConn != nil && existing.ActiveConn != conn {
			prev := existing.ActiveConn
			prevSupersede = prev.triggerSupersede
		}
		existing.ActiveConn = conn
		existing.Identity = liveIdentity
		existing.DisconnectedAt = time.Time{}
		r.mu.Unlock()
		return existing, prevSupersede, nil
	}

	closers = append(closers, r.evictOldestDisconnectedLocked(ownerUserID)...)
	sid := "vs_" + uuid.NewString()
	r.mu.Unlock()

	snapBox := newAuthSnapshotBox(AuthSnapshot{UserID: ownerUserID, Identity: liveIdentity})
	// Construct per-session provider/dispatcher outside the registry lock so
	// directory lookup or credential validation never blocks other users.
	sess, onClose, createErr := newSession(sid, snapBox)
	if createErr != nil {
		return nil, nil, createErr
	}

	r.mu.Lock()
	rec = &SessionRecord{
		SessionID:   sid,
		OwnerUserID: ownerUserID,
		Identity:    liveIdentity,
		Session:     sess,
		ActiveConn:  conn,
		CreatedAt:   now,
		OnClose:     onClose,
		authSnap:    snapBox,
	}
	r.bySessionID[sid] = rec
	r.byUserID[ownerUserID] = append(r.byUserID[ownerUserID], rec)
	r.mu.Unlock()
	return rec, nil, nil
}

// Evict immediately removes sessionID from the registry (bypassing
// DisconnectedSessionTTL) and runs its teardown hook outside the registry lock.
func (r *SessionRegistry) Evict(sessionID string) bool {
	r.mu.Lock()
	rec, ok := r.bySessionID[sessionID]
	if !ok {
		r.mu.Unlock()
		return false
	}
	onClose := rec.OnClose
	rec.OnClose = nil
	r.removeRecordLocked(sessionID, rec.OwnerUserID)
	r.mu.Unlock()
	if onClose != nil {
		onClose()
	}
	return true
}

// CloseAndEvictAll immediately evicts every active and disconnected voice
// session from the registry, signals every active connection to close with
// (wsCode, errCode, errMsg), and invokes all teardown hooks outside the lock.
func (r *SessionRegistry) CloseAndEvictAll(wsCode int, errCode, errMsg string) int {
	r.mu.Lock()
	count := len(r.bySessionID)
	if count == 0 {
		r.mu.Unlock()
		return 0
	}
	activeConns := make([]*connHandle, 0, count)
	closers := make([]func(), 0, count)
	for _, rec := range r.bySessionID {
		if rec.ActiveConn != nil {
			activeConns = append(activeConns, rec.ActiveConn)
			rec.ActiveConn = nil
		}
		if rec.OnClose != nil {
			closers = append(closers, rec.OnClose)
			rec.OnClose = nil
		}
	}
	r.bySessionID = make(map[string]*SessionRecord)
	r.byUserID = make(map[string][]*SessionRecord)
	r.mu.Unlock()

	for _, c := range activeConns {
		c.triggerClose(wsCode, errCode, errMsg)
	}
	for _, fn := range closers {
		fn()
	}
	return count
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

// ReapExpired removes disconnected sessions older than DisconnectedSessionTTL
// and runs their teardown hooks outside the registry lock.
func (r *SessionRegistry) ReapExpired() int {
	r.mu.Lock()
	closers := r.reapExpiredLocked(r.clock())
	r.mu.Unlock()
	for _, fn := range closers {
		if fn != nil {
			fn()
		}
	}
	return len(closers)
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

// ForEachUserSession invokes fn for every retained SessionRecord owned by
// userID with r.mu released so callbacks may safely acquire session or provider
// locks without lock inversion.
func (r *SessionRegistry) ForEachUserSession(userID string, fn func(*SessionRecord)) {
	if fn == nil || userID == "" {
		return
	}
	r.mu.Lock()
	list := make([]*SessionRecord, len(r.byUserID[userID]))
	copy(list, r.byUserID[userID])
	r.mu.Unlock()

	for _, rec := range list {
		if rec != nil {
			fn(rec)
		}
	}
}

// BeginSave implements ProposalVerifier against active sessions held on this Hub,
// atomically transitioning pending -> saving so concurrent requests with the
// same proposal_id cannot both commit. Cross-Hub requests where no local
// session holds req.ProposalID return ProposalInvalidated (fail-closed, zero
// writes, no web_manual fallback).
func (r *SessionRegistry) BeginSave(_ context.Context, req ProposalVerifyRequest) ProposalVerifyOutcome {
	if req.OwnerUserID == "" || req.ProposalID == "" {
		return ProposalInvalidated
	}
	outcome := ProposalInvalidated
	r.ForEachUserSession(req.OwnerUserID, func(rec *SessionRecord) {
		if outcome == ProposalValid || rec.Session == nil {
			return
		}
		switch rec.Session.BeginProposalSave(req.ProposalID, req.ProposalMemoryVersion, req.CurrentMemoryVersion, req.Paused) {
		case voiceproto.ProposalCheckValid:
			outcome = ProposalValid
		case voiceproto.ProposalCheckPaused:
			if outcome == ProposalInvalidated {
				outcome = ProposalPaused
			}
		}
	})
	return outcome
}

// ReleaseSave implements ProposalVerifier, reverting a reserved proposal from
// saving -> pending on retryable at-limit/replace errors (unless it was
// canceled, superseded, paused, or expired in the meantime).
func (r *SessionRegistry) ReleaseSave(_ context.Context, ownerUserID, proposalID string) {
	if ownerUserID == "" || proposalID == "" {
		return
	}
	r.ForEachUserSession(ownerUserID, func(rec *SessionRecord) {
		if rec.Session != nil {
			rec.Session.ReleaseProposalSave(proposalID)
		}
	})
}

// MarkSaved implements ProposalVerifier, consuming the proposal strictly after
// POST /api/v1/voice/memory persists the entry (201 Created).
func (r *SessionRegistry) MarkSaved(_ context.Context, ownerUserID, proposalID string) {
	if ownerUserID == "" || proposalID == "" {
		return
	}
	r.ForEachUserSession(ownerUserID, func(rec *SessionRecord) {
		if rec.Session != nil {
			rec.Session.MarkProposalSaved(proposalID)
		}
	})
}

func (r *SessionRegistry) reapExpiredLocked(now time.Time) []func() {
	if r.disconnectedTTL <= 0 {
		return nil
	}
	var closers []func()
	for sid, rec := range r.bySessionID {
		if rec.ActiveConn != nil || rec.DisconnectedAt.IsZero() {
			continue
		}
		if now.Sub(rec.DisconnectedAt) >= r.disconnectedTTL {
			fn := rec.OnClose
			rec.OnClose = nil
			r.removeRecordLocked(sid, rec.OwnerUserID)
			closers = append(closers, fn)
		}
	}
	return closers
}

func (r *SessionRegistry) evictOldestDisconnectedLocked(userID string) []func() {
	var closers []func()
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
		fn := victim.OnClose
		victim.OnClose = nil
		r.removeRecordLocked(victim.SessionID, userID)
		closers = append(closers, fn)
		list = r.byUserID[userID]
	}
	return closers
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

// SetClarifyOrigin records the turn_ref of a turn that ended by asking the user
// a clarification, so the next admitted turn can link back to it.
func (r *SessionRecord) SetClarifyOrigin(turnRef string) {
	r.replyMetaMu.Lock()
	defer r.replyMetaMu.Unlock()
	r.clarifyOriginRef = turnRef
}

// TakeClarifyOrigin returns and clears the open clarification's originating
// turn_ref, or "" when none is open.
func (r *SessionRecord) TakeClarifyOrigin() string {
	r.replyMetaMu.Lock()
	defer r.replyMetaMu.Unlock()
	ref := r.clarifyOriginRef
	r.clarifyOriginRef = ""
	return ref
}
