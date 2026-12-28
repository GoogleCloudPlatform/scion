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
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// Voice debug transcript capture (ptone/scion#12597, Slice 1).
//
// The store is private to each owning user, bounded in lifetime, entry count
// and field size, and held in Hub process memory only: nothing is written to
// disk, logs, metrics or telemetry, and a Hub restart discards every capture.
// Raw audio never reaches it (TurnCaptureEvent has no audio fields).

// Stop reasons reported on a capture session.
const (
	DebugStopUser           = "user_stop"
	DebugStopCaptureExpired = "capture_expired"
	DebugStopRevoked        = "revoked"
)

// Default bounds for DebugCaptureStore.
const (
	DefaultDebugCaptureWindow   = 15 * time.Minute
	DefaultDebugRetention       = 60 * time.Minute
	DefaultDebugMaxEntries      = 200
	DefaultDebugMaxSessions     = 3
	DefaultDebugMaxOwners       = 256
	DefaultDebugMaxFieldBytes   = 4096
	debugCaptureWindowLabel     = "Capture stops automatically after the shown time."
	debugCaptureRetentionLabel  = "Entries are deleted from the Hub at the shown time."
	debugLogSessionIDRandomBits = 12 // bytes
)

var (
	// ErrDebugNotFound reports a missing, expired or deleted capture session or
	// entry. Callers must not distinguish "not yours" from "does not exist".
	ErrDebugNotFound = errors.New("debug transcript not found")
	// ErrDebugSessionLimit reports that the owner already holds the maximum
	// number of retained capture sessions.
	ErrDebugSessionLimit = errors.New("debug transcript session limit reached")
	// ErrDebugStoreFull reports that the store holds the maximum number of owners.
	ErrDebugStoreFull = errors.New("debug transcript store is full")
	// ErrDebugGateClosed reports that capture is not currently permitted.
	ErrDebugGateClosed = errors.New("debug transcript capture is not permitted")
)

// DebugCaptureConfig bounds a DebugCaptureStore. Zero fields take defaults.
type DebugCaptureConfig struct {
	CaptureWindow    time.Duration
	Retention        time.Duration // retained after the capture window closes
	MaxEntries       int           // per capture session
	MaxSessions      int           // retained per owner
	MaxOwners        int
	MaxFieldBytes    int
	Clock            func() time.Time
	NewSessionIDFunc func() string // test seam
	// Gate reports whether capture is currently permitted and an opaque token
	// that changes whenever the gate configuration changes. A capture session
	// is bound to the token in force at Start: a closed gate or a changed
	// token revokes it permanently, so re-enabling the gate never resumes it.
	// Nil means always open with a constant token.
	Gate func() (open bool, token int64)
}

func (c DebugCaptureConfig) withDefaults() DebugCaptureConfig {
	if c.CaptureWindow <= 0 {
		c.CaptureWindow = DefaultDebugCaptureWindow
	}
	if c.Retention <= 0 {
		c.Retention = DefaultDebugRetention
	}
	if c.MaxEntries <= 0 {
		c.MaxEntries = DefaultDebugMaxEntries
	}
	if c.MaxSessions <= 0 {
		c.MaxSessions = DefaultDebugMaxSessions
	}
	if c.MaxOwners <= 0 {
		c.MaxOwners = DefaultDebugMaxOwners
	}
	if c.MaxFieldBytes <= 0 {
		c.MaxFieldBytes = DefaultDebugMaxFieldBytes
	}
	if c.Clock == nil {
		c.Clock = time.Now
	}
	if c.NewSessionIDFunc == nil {
		c.NewSessionIDFunc = randomDebugSessionID
	}
	return c
}

func randomDebugSessionID() string {
	b := make([]byte, debugLogSessionIDRandomBits)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failure is unrecoverable; fall back to a time-derived id
		// so capture still never collides within one process.
		return "dbg_" + hex.EncodeToString([]byte(time.Now().UTC().Format("150405.000000000")))
	}
	return "dbg_" + hex.EncodeToString(b)
}

// DebugTranscriptStatus is the owner-visible lifecycle snapshot of the latest
// capture session. The JSON shape matches the web controller contract.
type DebugTranscriptStatus struct {
	Active              bool    `json:"active"`
	LogSessionID        *string `json:"log_session_id"`
	StartedAt           *string `json:"started_at"`
	CaptureExpiresAt    *string `json:"capture_expires_at"`
	ExpiresAt           *string `json:"expires_at"`
	StoppedAt           *string `json:"stopped_at"`
	StopReason          *string `json:"stop_reason"`
	EntryCount          int     `json:"entry_count"`
	StorageCapReached   bool    `json:"storage_cap_reached"`
	CaptureWindowLabel  string  `json:"capture_window_label,omitempty"`
	RetentionWindowText string  `json:"retention_window_label,omitempty"`
}

// DebugTranscriptEntry is the owner-visible record of one captured turn
// attempt. It deliberately omits Hub request/message identifiers.
type DebugTranscriptEntry struct {
	EntryID      string `json:"entry_id"`
	LogSessionID string `json:"log_session_id"`
	TurnGroupKey string `json:"turn_group_key"`
	AttemptSeq   int    `json:"attempt_seq"`
	EntryKind    string `json:"entry_kind"`
	CreatedAt    string `json:"created_at"`
	ExpiresAt    string `json:"expires_at"`
	ConnRef      string `json:"conn_ref,omitempty"`
	TurnRef      string `json:"turn_ref,omitempty"`
	ReplyRef     string `json:"reply_ref,omitempty"`
	PlayRef      string `json:"play_ref,omitempty"`

	UserInputTranscription   voiceproto.TaggedText                    `json:"user_input_transcription"`
	Translation              voiceproto.TranslationField              `json:"translation"`
	IntendedSpeech           voiceproto.IntendedSpeechField           `json:"intended_speech"`
	ProviderOutputTranscript voiceproto.ProviderOutputTranscriptField `json:"provider_output_transcript"`
	BrowserPlaybackStatus    voiceproto.PlaybackStatus                `json:"browser_playback_status"`
}

type debugSession struct {
	id         string
	gen        uint64 // store-unique, never reused; identifies this capture
	gateToken  int64
	timers     []*time.Timer
	startedAt  time.Time
	captureEnd time.Time
	expiresAt  time.Time
	stoppedAt  time.Time // zero while active
	stopReason string
	// stopWire is the closed WebSocket stop reason for the stop, distinct from
	// the HTTP stopReason: a generic revoke never implies standing loss.
	stopWire   voiceproto.DebugTranscriptStopReason
	capReached bool
	entries    []*DebugTranscriptEntry
	byPlayback map[string]*DebugTranscriptEntry
	nextEntry  int
}

func (s *debugSession) active() bool { return s.stoppedAt.IsZero() }

func (s *debugSession) stopTimers() {
	for _, t := range s.timers {
		t.Stop()
	}
	s.timers = nil
}

// DebugCaptureStore is the bounded, owner-partitioned, in-memory store behind
// the debug transcript lifecycle endpoints and the Session capture sink.
type DebugCaptureStore struct {
	cfg DebugCaptureConfig

	mu      sync.Mutex
	owners  map[string][]*debugSession // oldest first
	current map[string]string          // owner -> id of the most recently started log
	nextGen uint64

	subs    map[string]map[uint64]*DebugStateSub // owner -> lifecycle subscribers
	nextSub uint64
}

// NewDebugCaptureStore constructs an empty store.
func NewDebugCaptureStore(cfg DebugCaptureConfig) *DebugCaptureStore {
	return &DebugCaptureStore{cfg: cfg.withDefaults(), owners: make(map[string][]*debugSession), current: make(map[string]string), subs: make(map[string]map[uint64]*DebugStateSub)}
}

// DebugStateEvent is one capture lifecycle transition for an owner, captured
// at the moment it happened. Active events carry the capture cutoff and no
// reason; inactive events carry the closed wire reason (empty when unknown).
type DebugStateEvent struct {
	Active           bool
	CaptureExpiresAt string
	StopReason       voiceproto.DebugTranscriptStopReason
}

// maxDebugStateQueue bounds a subscriber's undelivered events.
const maxDebugStateQueue = 16

// DebugStateSub is an ordered, bounded queue of lifecycle events for one
// owner. Events are never merged, so a Stop followed by a Start before the
// consumer runs still yields the inactive event ahead of the new active one.
type DebugStateSub struct {
	ch chan struct{}
	mu sync.Mutex
	q  []DebugStateEvent
}

// Signal fires (coalesced) when events are pending; call Drain after it.
func (d *DebugStateSub) Signal() <-chan struct{} { return d.ch }

// Drain returns and clears the pending events in order.
func (d *DebugStateSub) Drain() []DebugStateEvent {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.q
	d.q = nil
	return out
}

func (d *DebugStateSub) push(ev DebugStateEvent) {
	d.mu.Lock()
	if len(d.q) >= maxDebugStateQueue {
		// Overflow: keep an inactive fence followed by the newest event so the
		// consumer still sees the replacement of one capture by another.
		d.q = append(d.q[:0], DebugStateEvent{})
	}
	d.q = append(d.q, ev)
	d.mu.Unlock()
	select {
	case d.ch <- struct{}{}:
	default:
	}
}

// SubscribeState subscribes to the owner's capture lifecycle events and
// returns, atomically with the registration, the owner's baseline state. Every
// transition after the baseline is queued on the subscription, so the baseline
// followed by the drained events is a gap-free, ordered stream. The store never
// blocks on a subscriber.
func (st *DebugCaptureStore) SubscribeState(owner string) (*DebugStateSub, DebugStateEvent, func()) {
	sub := &DebugStateSub{ch: make(chan struct{}, 1)}
	st.mu.Lock()
	defer st.mu.Unlock()
	var baseline DebugStateEvent
	if s := st.latestLocked(owner, st.now()); s != nil {
		baseline = debugStateEventOf(s)
	}
	st.nextSub++
	id := st.nextSub
	if st.subs[owner] == nil {
		st.subs[owner] = make(map[uint64]*DebugStateSub)
	}
	st.subs[owner][id] = sub
	return sub, baseline, func() {
		st.mu.Lock()
		defer st.mu.Unlock()
		delete(st.subs[owner], id)
		if len(st.subs[owner]) == 0 {
			delete(st.subs, owner)
		}
	}
}

func debugStateEventOf(s *debugSession) DebugStateEvent {
	if s.active() {
		return DebugStateEvent{Active: true, CaptureExpiresAt: s.captureEnd.UTC().Format(time.RFC3339Nano)}
	}
	return DebugStateEvent{StopReason: s.stopWire}
}

// notifyLocked publishes the state of s, a session that just changed, to the
// owner's subscribers.
func (st *DebugCaptureStore) notifyLocked(owner string, s *debugSession) {
	if len(st.subs[owner]) == 0 {
		return
	}
	ev := debugStateEventOf(s)
	for _, sub := range st.subs[owner] {
		sub.push(ev)
	}
}

// StopWireReason returns the closed WebSocket stop reason of the owner's
// latest capture, or "" when it is active or none is retained.
func (st *DebugCaptureStore) StopWireReason(owner string) voiceproto.DebugTranscriptStopReason {
	st.mu.Lock()
	defer st.mu.Unlock()
	if s := st.latestLocked(owner, st.now()); s != nil && !s.active() {
		return s.stopWire
	}
	return voiceproto.DebugStopReasonNone
}

func (st *DebugCaptureStore) now() time.Time { return st.cfg.Clock().UTC() }

// sweepLocked applies expiry for one owner: it stops sessions whose capture
// window closed and deletes sessions past retention. Returns the live list.
func (st *DebugCaptureStore) sweepLocked(owner string, now time.Time) []*debugSession {
	list := st.owners[owner]
	if len(list) == 0 {
		return nil
	}
	gateOpen, gateToken := true, int64(0)
	if st.cfg.Gate != nil {
		gateOpen, gateToken = st.cfg.Gate()
	}
	kept := list[:0]
	for _, s := range list {
		if !now.Before(s.expiresAt) {
			s.stopTimers()
			continue // retention elapsed: delete
		}
		if s.active() && (!gateOpen || gateToken != s.gateToken) {
			s.stoppedAt = now
			s.stopReason = DebugStopRevoked
			s.stopWire = voiceproto.DebugStopReasonExperimentDisabled
			st.notifyLocked(owner, s)
		}
		if s.active() && !now.Before(s.captureEnd) {
			s.stoppedAt = s.captureEnd
			s.stopReason = DebugStopCaptureExpired
			s.stopWire = voiceproto.DebugStopReasonCaptureExpired
			st.notifyLocked(owner, s)
		}
		kept = append(kept, s)
	}
	for i := len(kept); i < len(list); i++ {
		list[i] = nil
	}
	if len(kept) == 0 {
		st.dropOwnerLocked(owner)
		return nil
	}
	st.owners[owner] = kept
	return kept
}

func (st *DebugCaptureStore) activeLocked(owner string, now time.Time) *debugSession {
	for _, s := range st.sweepLocked(owner, now) {
		if s.active() {
			return s
		}
	}
	return nil
}

func fmtTS(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	v := t.UTC().Format(time.RFC3339Nano)
	return &v
}

func (st *DebugCaptureStore) statusOf(s *debugSession) DebugTranscriptStatus {
	if s == nil {
		return DebugTranscriptStatus{}
	}
	id := s.id
	return DebugTranscriptStatus{
		Active:              s.active(),
		LogSessionID:        &id,
		StartedAt:           fmtTS(s.startedAt),
		CaptureExpiresAt:    fmtTS(s.captureEnd),
		ExpiresAt:           fmtTS(s.expiresAt),
		StoppedAt:           fmtTS(s.stoppedAt),
		StopReason:          optString(s.stopReason),
		EntryCount:          len(s.entries),
		StorageCapReached:   s.capReached,
		CaptureWindowLabel:  debugCaptureWindowLabel,
		RetentionWindowText: debugCaptureRetentionLabel,
	}
}

func optString(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// Start begins a capture session for owner from now (no backfill). Starting
// while a capture is already active returns it unchanged; the window is never
// extended.
func (st *DebugCaptureStore) Start(owner string) (DebugTranscriptStatus, error) {
	if owner == "" {
		return DebugTranscriptStatus{}, ErrDebugNotFound
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.now()
	if s := st.activeLocked(owner, now); s != nil {
		return st.statusOf(s), nil
	}
	list := st.owners[owner]
	if len(list) >= st.cfg.MaxSessions {
		return DebugTranscriptStatus{}, ErrDebugSessionLimit
	}
	if len(list) == 0 {
		st.sweepAllLocked(now)
		if len(st.owners) >= st.cfg.MaxOwners {
			return DebugTranscriptStatus{}, ErrDebugStoreFull
		}
	}
	var gateToken int64
	if st.cfg.Gate != nil {
		open, tok := st.cfg.Gate()
		if !open {
			return DebugTranscriptStatus{}, ErrDebugGateClosed
		}
		gateToken = tok
	}
	st.nextGen++
	s := &debugSession{
		gen:        st.nextGen,
		gateToken:  gateToken,
		id:         st.cfg.NewSessionIDFunc(),
		startedAt:  now,
		captureEnd: now.Add(st.cfg.CaptureWindow),
		expiresAt:  now.Add(st.cfg.CaptureWindow + st.cfg.Retention),
		byPlayback: make(map[string]*DebugTranscriptEntry),
	}
	st.owners[owner] = append(list, s)
	st.current[owner] = s.id
	st.notifyLocked(owner, s)
	// Idle cleanup: expire and delete this owner's data at the advertised
	// times even if the owner never makes another request.
	for _, d := range []time.Duration{st.cfg.CaptureWindow, st.cfg.CaptureWindow + st.cfg.Retention} {
		s.timers = append(s.timers, time.AfterFunc(d+time.Millisecond, func() { st.sweepOwner(owner) }))
	}
	return st.statusOf(s), nil
}

func (st *DebugCaptureStore) sweepOwner(owner string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.sweepLocked(owner, st.now())
}

// heldOwners reports how many owners still hold data (test seam).
func (st *DebugCaptureStore) heldOwners() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	return len(st.owners)
}

func (st *DebugCaptureStore) sweepAllLocked(now time.Time) {
	for owner := range st.owners {
		st.sweepLocked(owner, now)
	}
}

func (st *DebugCaptureStore) dropOwnerLocked(owner string) {
	delete(st.owners, owner)
	delete(st.current, owner)
}

// latestLocked returns the owner's most recently started log, or nil when it
// is gone (stopped logs stay; deleted or expired ones do not). It never falls
// back to an older log: those are reachable only by explicit id.
func (st *DebugCaptureStore) latestLocked(owner string, now time.Time) *debugSession {
	id := st.current[owner]
	for _, s := range st.sweepLocked(owner, now) {
		if s.id == id {
			return s
		}
	}
	return nil
}

// Status reports the owner's latest capture session, or the zero (inactive)
// status when none is retained.
func (st *DebugCaptureStore) Status(owner string) DebugTranscriptStatus {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.statusOf(st.latestLocked(owner, st.now()))
}

// Stop ends the owner's active capture and returns the latest status. Stopping
// with nothing active is a no-op that returns the latest status.
func (st *DebugCaptureStore) Stop(owner string) DebugTranscriptStatus {
	return st.stop(owner, DebugStopUser, voiceproto.DebugStopReasonUserStopped)
}

// Revoke ends the owner's active capture because authorization was lost. It
// is terminal: a later recovery of standing never resumes it, the owner must
// Start a new capture.
//
// Revoke is generic (the owner's gate or eligibility closed), so its wire
// reason is experiment_disabled; RevokeStanding is the only path that reports
// standing_revoked.
func (st *DebugCaptureStore) Revoke(owner string) DebugTranscriptStatus {
	return st.stop(owner, DebugStopRevoked, voiceproto.DebugStopReasonExperimentDisabled)
}

// RevokeWithReason ends the owner's active capture with an explicit closed
// wire reason; an empty reason makes no claim about why (inactive, no reason).
func (st *DebugCaptureStore) RevokeWithReason(owner string, wire voiceproto.DebugTranscriptStopReason) DebugTranscriptStatus {
	return st.stop(owner, DebugStopRevoked, wire)
}

// RevokeStanding ends the owner's active capture after a proven loss of
// authorization standing. Over HTTP it is the same generic revoked status.
func (st *DebugCaptureStore) RevokeStanding(owner string) DebugTranscriptStatus {
	return st.stop(owner, DebugStopRevoked, voiceproto.DebugStopReasonStandingRevoked)
}

func (st *DebugCaptureStore) stop(owner, reason string, wire voiceproto.DebugTranscriptStopReason) DebugTranscriptStatus {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.now()
	if s := st.activeLocked(owner, now); s != nil {
		s.stoppedAt = now
		s.stopReason = reason
		s.stopWire = wire
		st.notifyLocked(owner, s)
	}
	return st.statusOf(st.latestLocked(owner, now))
}

// Entries returns a copy of the entries of the owner's latest capture session
// (or of the session named by sessionID when non-empty).
func (st *DebugCaptureStore) Entries(owner, sessionID string) (DebugTranscriptStatus, []DebugTranscriptEntry, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.now()
	list := st.sweepLocked(owner, now)
	var s *debugSession
	if sessionID == "" {
		s = st.latestLocked(owner, now)
	} else {
		for _, c := range list {
			if c.id == sessionID {
				s = c
			}
		}
	}
	if s == nil {
		return DebugTranscriptStatus{}, nil, ErrDebugNotFound
	}
	out := make([]DebugTranscriptEntry, len(s.entries))
	for i, e := range s.entries {
		out[i] = *e
	}
	return st.statusOf(s), out, nil
}

// DeleteSession removes one capture session (stopping it first) and returns
// the number of entries deleted.
func (st *DebugCaptureStore) DeleteSession(owner, sessionID string) (int, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	list := st.sweepLocked(owner, st.now())
	for i, s := range list {
		if s.id != sessionID {
			continue
		}
		n := len(s.entries)
		wasActive := s.active()
		s.stopTimers()
		s.stoppedAt, s.entries, s.byPlayback = st.now(), nil, nil
		if wasActive {
			s.stopWire = voiceproto.DebugStopReasonDeleted
			st.notifyLocked(owner, s)
		}
		st.owners[owner] = append(list[:i:i], list[i+1:]...)
		if len(st.owners[owner]) == 0 {
			st.dropOwnerLocked(owner)
		}
		return n, nil
	}
	return 0, ErrDebugNotFound
}

// DeleteAll removes every capture session the owner holds.
func (st *DebugCaptureStore) DeleteAll(owner string) int {
	st.mu.Lock()
	defer st.mu.Unlock()
	n := 0
	for _, s := range st.sweepLocked(owner, st.now()) {
		n += len(s.entries)
		wasActive := s.active()
		s.stopTimers()
		s.stoppedAt, s.entries, s.byPlayback = st.now(), nil, nil
		if wasActive {
			s.stopWire = voiceproto.DebugStopReasonDeleted
			st.notifyLocked(owner, s)
		}
	}
	st.dropOwnerLocked(owner)
	return n
}

// EntriesByID returns copies of the requested entries from the owner's live
// sessions. Any unknown id fails the whole call so nothing is partially
// exported.
func (st *DebugCaptureStore) EntriesByID(owner string, ids []string) ([]DebugTranscriptEntry, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	index := make(map[string]*DebugTranscriptEntry)
	for _, s := range st.sweepLocked(owner, st.now()) {
		for _, e := range s.entries {
			index[e.EntryID] = e
		}
	}
	out := make([]DebugTranscriptEntry, 0, len(ids))
	for _, id := range ids {
		e, ok := index[id]
		if !ok {
			return nil, ErrDebugNotFound
		}
		out = append(out, *e)
	}
	return out, nil
}

// Sink returns a voiceproto.DebugTranscriptSink writing to owner's active
// capture. eligible is re-evaluated on every Active, RecordTurn and
// UpdatePlaybackStatus call so a revoked gate or account drops writes
// immediately; a nil eligible denies everything.
func (st *DebugCaptureStore) Sink(owner string, eligible func() bool) voiceproto.DebugTranscriptSink {
	return &debugSink{st: st, owner: owner, eligible: eligible}
}

type debugSink struct {
	st       *DebugCaptureStore
	owner    string
	eligible func() bool
}

// ok reports whether the sink may act. Ineligibility (a closed gate or lost
// authorization) permanently revokes the owner's active capture rather than
// merely pausing it, so a later recovery cannot silently resume capture.
func (k *debugSink) ok() bool {
	if k.eligible == nil {
		return false
	}
	if k.eligible() {
		return true
	}
	k.st.Revoke(k.owner)
	return false
}

// CaptureGeneration implements voiceproto.DebugGenerationReporter.
func (k *debugSink) CaptureGeneration() uint64 {
	if !k.ok() {
		return 0
	}
	k.st.mu.Lock()
	defer k.st.mu.Unlock()
	if s := k.st.activeLocked(k.owner, k.st.now()); s != nil {
		return s.gen
	}
	return 0
}

func (k *debugSink) Active() bool {
	if !k.ok() {
		return false
	}
	k.st.mu.Lock()
	defer k.st.mu.Unlock()
	return k.st.activeLocked(k.owner, k.st.now()) != nil
}

func (k *debugSink) RecordTurn(ev voiceproto.TurnCaptureEvent) {
	if !k.ok() {
		return
	}
	k.st.mu.Lock()
	defer k.st.mu.Unlock()
	now := k.st.now()
	s := k.st.activeLocked(k.owner, now)
	// The event must belong to a turn admitted under this very capture: a turn
	// begun before Start (no backfill) or under an earlier capture is dropped.
	if s == nil || ev.CaptureGen == 0 || ev.CaptureGen != s.gen {
		return
	}
	if len(s.entries) >= k.st.cfg.MaxEntries {
		s.capReached = true
		return
	}
	max := k.st.cfg.MaxFieldBytes
	s.nextEntry++
	e := &DebugTranscriptEntry{
		EntryID:      s.id + "_" + strconv.Itoa(s.nextEntry),
		LogSessionID: s.id,
		TurnGroupKey: ev.TurnGroupKey,
		AttemptSeq:   ev.AttemptSeq,
		EntryKind:    string(ev.EntryKind),
		CreatedAt:    now.UTC().Format(time.RFC3339Nano),
		ExpiresAt:    s.expiresAt.UTC().Format(time.RFC3339Nano),
		ConnRef:      ev.ConnRef,
		TurnRef:      ev.TurnRef,
		ReplyRef:     ev.ReplyRef,
		PlayRef:      ev.PlayRef,

		UserInputTranscription:   voiceproto.ApplyMaxBytes(ev.UserInputTranscription, max),
		Translation:              ev.Translation,
		IntendedSpeech:           ev.IntendedSpeech,
		ProviderOutputTranscript: ev.ProviderOutputTranscript,
		BrowserPlaybackStatus:    ev.BrowserPlaybackStatus,
	}
	e.Translation.TaggedText = voiceproto.ApplyMaxBytes(e.Translation.TaggedText, max)
	e.IntendedSpeech.TaggedText = voiceproto.ApplyMaxBytes(e.IntendedSpeech.TaggedText, max)
	e.ProviderOutputTranscript.TaggedText = voiceproto.ApplyMaxBytes(e.ProviderOutputTranscript.TaggedText, max)
	s.entries = append(s.entries, e)
	if ev.PlaybackID != "" {
		s.byPlayback[ev.PlaybackID] = e
	}
}

func (k *debugSink) UpdatePlaybackStatus(playbackID string, status voiceproto.PlaybackStatus) {
	if playbackID == "" || !k.ok() {
		return
	}
	k.st.mu.Lock()
	defer k.st.mu.Unlock()
	s := k.st.activeLocked(k.owner, k.st.now())
	if s == nil {
		return
	}
	if e := s.byPlayback[playbackID]; e != nil {
		mergePlaybackStatus(&e.BrowserPlaybackStatus, status)
	}
}

func mergePlaybackStatus(dst *voiceproto.PlaybackStatus, src voiceproto.PlaybackStatus) {
	if src.PlaybackAckReceived {
		dst.PlaybackAckReceived = true
	}
	if src.CuePlayback.Status != "" {
		mergePlaybackOutcome(&dst.CuePlayback, src.CuePlayback)
	}
	if src.SpeechPlayback.Status != "" {
		mergePlaybackOutcome(&dst.SpeechPlayback, src.SpeechPlayback)
	}
}

func playbackOutcomeRank(o voiceproto.PlaybackOutcome) int {
	switch o.Status {
	case "":
		return 0
	case voiceproto.PlaybackStatusUnavailable:
		return 1
	case voiceproto.PlaybackStatusSkipped:
		return 2
	case voiceproto.PlaybackStatusOK:
		if o.Reason == voiceproto.DebugReasonPendingAck {
			return 3
		}
		return 4
	case voiceproto.PlaybackStatusPartial:
		return 5
	case voiceproto.PlaybackStatusInterrupted:
		return 6
	case voiceproto.PlaybackStatusFailed:
		return 7
	default:
		return 0
	}
}

// playbackReasonRank orders closed playback reasons by specificity within the
// same PlaybackOutcomeStatus: empty/pending_ack (0) < client_cancelled (1) <
// client_interrupted (2) < other non-browser reasons (3) < generic browser
// interrupted (4) < specific observed browser causes (audio_context_failed,
// worklet_failed, away_while_hidden, superseded) (5).
//
// Equal-specificity ties keep the first recorded reason (dst) so duplicates
// remain idempotent without adding wire fields.
func playbackReasonRank(reason string) int {
	switch {
	case reason == "", reason == voiceproto.DebugReasonPendingAck:
		return 0
	case reason == voiceproto.DebugReasonClientCancelled:
		return 1
	case reason == voiceproto.DebugReasonClientInterrupted:
		return 2
	case reason == voiceproto.DebugReasonInterrupted:
		return 4
	case voiceproto.DebugPlaybackStatusReason(reason).Valid():
		return 5
	default:
		return 3
	}
}

func mergePlaybackOutcome(dst *voiceproto.PlaybackOutcome, src voiceproto.PlaybackOutcome) {
	dstRank := playbackOutcomeRank(*dst)
	srcRank := playbackOutcomeRank(src)
	if srcRank > dstRank {
		*dst = src
		return
	}
	if srcRank < dstRank {
		return
	}
	if playbackReasonRank(src.Reason) > playbackReasonRank(dst.Reason) {
		*dst = src
	}
}
