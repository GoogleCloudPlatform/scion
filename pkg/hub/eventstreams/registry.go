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

// Package eventstreams tracks the browser events streams (the hub's /events
// Server-Sent Events endpoint) open on one hub instance
// (ptone/scion#5227), feeds the scion.hub.sse.* metrics from them
// (ptone/scion#5228), and classifies published events for
// scion.hub.events.published. Phase 0 of ptone/scion#5219 added it to
// observe; phase 1 records each stream's jittered maximum age on it
// (ptone/scion#5230), supersedes earlier streams with the same
// (user, browser, tab, kind) key (ptone/scion#5231), and enforces the
// per-user concurrent stream cap (ptone/scion#5232).
//
// The package has no dependency on pkg/hub; the hub's events handler
// registers each stream after it subscribes and closes it on every exit
// path.
package eventstreams

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/observability/ssemetrics"
)

// Kind classifies a stream by what the web client opened it for. The
// client names it with the KindParam query parameter; anything else
// (including no parameter, which is every stream until the client sends
// one) is KindOther.
type Kind string

const (
	KindView             Kind = "view"
	KindAgentFeed        Kind = "agent-feed"
	KindTerminalMetadata Kind = "terminal-metadata"
	KindOther            Kind = "other"
)

// ParseKind maps a kind query parameter to a known Kind.
func ParseKind(s string) Kind {
	switch k := Kind(s); k {
	case KindView, KindAgentFeed, KindTerminalMetadata:
		return k
	}
	return KindOther
}

// CloseReason says why a stream ended. It is the reason attribute of
// scion.hub.sse.closes and the reason field of the close log line.
type CloseReason string

const (
	// CloseClient: the client went away (its request context ended).
	CloseClient CloseReason = "client"
	// CloseMaxAge: the stream reached its maximum age and the server sent a
	// reconnect hint.
	CloseMaxAge CloseReason = "max_age"
	// CloseSuperseded: a newer stream with the same (user, browser, tab, kind)
	// key replaced it (ptone/scion#5231).
	CloseSuperseded CloseReason = "superseded"
	// CloseCap: the user reached the per-instance stream cap (ptone/scion#5232).
	CloseCap CloseReason = "cap"
	// ClosePublisher: the event publisher closed the subscription.
	ClosePublisher CloseReason = "publisher"
	// CloseEvicted: the event publisher evicted this stalled subscriber
	// because its buffer remained full past backpressure thresholds.
	CloseEvicted CloseReason = "evicted"
	// CloseShutdown: the server began shutting down.
	CloseShutdown CloseReason = "shutdown"
	// CloseSessionEnded: the test identity web session behind the stream
	// ended or stopped being valid.
	CloseSessionEnded CloseReason = "session_ended"
	// CloseAccessChanged: a membership change of the stream's user left a
	// subscribed subject unauthorized (or could not be re-checked); the
	// server sent a reconnect hint.
	CloseAccessChanged CloseReason = "access_changed"
)

// Query parameters that identify a stream. The web client sends them from
// phase 1 of ptone/scion#5219; until then they are absent and the stream is
// identified by its connection id.
const (
	BrowserParam = "browser"
	TabParam     = "tab"
	KindParam    = "kind"
)

// MaxClientIDLen bounds a client-supplied browser or tab id.
const MaxClientIDLen = 64

// SanitizeClientID returns s if it is a plausible client id (1 to
// MaxClientIDLen letters, digits, '-' or '_'), and "" otherwise, so a client
// value never reaches a log line or a map key unbounded. A dropped id does
// not refuse the stream; it falls back to its connection id.
func SanitizeClientID(s string) string {
	if s == "" || len(s) > MaxClientIDLen {
		return ""
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return ""
		}
	}
	return s
}

// NewConnID returns a random 16-hex-digit connection id.
func NewConnID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Key identifies a stream. ConnID is always set and unique to the
// connection; BrowserID and TabID are the client's ids, empty until the
// client sends them, in which case ConnID is the stream's identity.
type Key struct {
	UserID    string
	BrowserID string
	TabID     string
	Kind      Kind
	ConnID    string
}

// HasClientIDs reports whether the client identified the stream with both a
// browser id and a tab id (the supersede key of phase 1).
func (k Key) HasClientIDs() bool {
	return k.BrowserID != "" && k.TabID != ""
}

// Info is a point-in-time view of one open stream.
type Info struct {
	Key         Key
	ConnectedAt time.Time
	// MaxAge is the stream's maximum age after jitter (0 until
	// Stream.SetMaxAge; ptone/scion#5230).
	MaxAge        time.Duration
	Subjects      int
	EventsWritten int64
	BytesWritten  int64
}

// Stream is one open stream in a Registry. The handler serving it records
// its writes on it and closes it when the stream ends.
type Stream struct {
	reg         *Registry
	key         Key
	connectedAt time.Time
	subjects    int

	// evictCh receives CloseSuperseded or CloseCap when the registry closes
	// this stream in favor of a newer one. Buffered (size 1) so signaling
	// never blocks under Registry.mu.
	evictCh  chan CloseReason
	evicting bool // guarded by reg.mu

	maxAge atomic.Int64 // time.Duration; 0 until SetMaxAge
	events atomic.Int64
	bytes  atomic.Int64
	closed atomic.Bool
}

// Evicted returns a channel that receives CloseSuperseded or CloseCap when
// the registry closes this stream because a newer stream superseded it or
// the user exceeded the per-instance stream cap.
func (s *Stream) Evicted() <-chan CloseReason { return s.evictCh }

// signalEvictLocked marks s as evicting and sends reason on evictCh.
// Caller must hold s.reg.mu.Lock().
func (s *Stream) signalEvictLocked(reason CloseReason) bool {
	if s.evicting {
		return false
	}
	s.evicting = true
	select {
	case s.evictCh <- reason:
	default:
	}
	return true
}

// SetMaxAge records the stream's maximum age (after jitter), so Info and
// the close log line report it (ptone/scion#5230).
func (s *Stream) SetMaxAge(d time.Duration) { s.maxAge.Store(int64(d)) }

// MaxAge returns the maximum age recorded by SetMaxAge, or 0.
func (s *Stream) MaxAge() time.Duration { return time.Duration(s.maxAge.Load()) }

// Key returns the stream's key.
func (s *Stream) Key() Key { return s.key }

// ConnectedAt returns when the stream was registered.
func (s *Stream) ConnectedAt() time.Time { return s.connectedAt }

// RecordEvent counts one update event of n bytes written to the stream.
func (s *Stream) RecordEvent(n int) {
	s.events.Add(1)
	s.bytes.Add(int64(n))
	m := s.reg.recorder()
	m.AddEventsWritten(context.Background(), string(s.key.Kind), 1)
	m.AddBytesWritten(context.Background(), string(s.key.Kind), int64(n))
}

// RecordBytes counts n bytes written to the stream that are not an update
// event (a heartbeat or a reconnect hint).
func (s *Stream) RecordBytes(n int) {
	s.bytes.Add(int64(n))
	s.reg.recorder().AddBytesWritten(context.Background(), string(s.key.Kind), int64(n))
}

// Info returns the stream's current view.
func (s *Stream) Info() Info {
	return Info{
		Key:           s.key,
		ConnectedAt:   s.connectedAt,
		MaxAge:        s.MaxAge(),
		Subjects:      s.subjects,
		EventsWritten: s.events.Load(),
		BytesWritten:  s.bytes.Load(),
	}
}

// Close removes the stream from its registry, records the close metrics
// and writes one Info close log line to logger (slog.Default() if nil),
// whatever the perf-trace setting. Only the first call has any effect.
func (s *Stream) Close(reason CloseReason, logger *slog.Logger) {
	if !s.closed.CompareAndSwap(false, true) {
		return
	}
	s.reg.remove(s)
	lifetime := s.reg.now().Sub(s.connectedAt)
	s.reg.recorder().RecordClose(context.Background(), string(s.key.Kind), string(reason), lifetime)
	if logger == nil {
		logger = slog.Default()
	}
	logger.Info("events stream closed",
		slog.String("conn_id", s.key.ConnID),
		slog.String("user_id", s.key.UserID),
		slog.String("browser_id", s.key.BrowserID),
		slog.String("tab_id", s.key.TabID),
		slog.String("kind", string(s.key.Kind)),
		slog.Int("subjects", s.subjects),
		slog.Int64("duration_ms", lifetime.Milliseconds()),
		slog.Int64("max_age_ms", s.MaxAge().Milliseconds()),
		slog.Int64("events_written", s.events.Load()),
		slog.Int64("bytes_written", s.bytes.Load()),
		slog.String("reason", string(reason)),
	)
}

// Registry tracks the streams open on this hub instance. The zero value is
// ready to use, with metrics disabled and no per-user cap.
type Registry struct {
	mu         sync.Mutex
	streams    map[*Stream]struct{}
	perKind    map[Kind]int
	perUser    map[string]int
	maxPerUser int

	metrics atomic.Pointer[recorderBox]
	// clock, when set, replaces time.Now. Tests only.
	clock func() time.Time
}

// SetMaxStreamsPerUser sets the maximum concurrent active streams one user may
// hold on this hub instance. Values <= 0 disable the cap.
func (r *Registry) SetMaxStreamsPerUser(n int) {
	r.mu.Lock()
	r.maxPerUser = n
	r.mu.Unlock()
}

// MaxStreamsPerUser returns the configured per-user cap (<= 0 means uncapped).
func (r *Registry) MaxStreamsPerUser() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.maxPerUser
}

// recorderBox lets an interface value sit in an atomic.Pointer.
type recorderBox struct{ rec ssemetrics.Recorder }

// disabledRecorder is the recorder used until SetMetrics.
var disabledRecorder = ssemetrics.NewDisabled()

// SetMetrics wires the scion.hub.sse.* recorder. Nil disables it.
func (r *Registry) SetMetrics(rec ssemetrics.Recorder) {
	if rec == nil {
		r.metrics.Store(nil)
		return
	}
	r.metrics.Store(&recorderBox{rec: rec})
}

func (r *Registry) recorder() ssemetrics.Recorder {
	if b := r.metrics.Load(); b != nil {
		return b.rec
	}
	return disabledRecorder
}

func (r *Registry) now() time.Time {
	if r.clock != nil {
		return r.clock()
	}
	return time.Now()
}

// capHit records one stream evicted due to the per-user cap so the metric
// and Warn log can be emitted after releasing r.mu.
type capHit struct {
	victim         Key
	currentStreams int
	cap            int
}

// Register adds a stream with the given key and subject count and returns
// it. An empty Kind is KindOther. The caller must Close the stream on every
// exit path.
func (r *Registry) Register(key Key, subjects int) *Stream {
	return r.RegisterWithLogger(key, subjects, nil)
}

// RegisterWithLogger adds a stream with the given key and subject count,
// superseding any active stream with the same (UserID, BrowserID, TabID, Kind)
// key and evicting the oldest stream(s) of UserID if the per-user cap is
// exceeded. Cap hits are logged at Warn to logger (slog.Default() if nil) and
// counted on scion.hub.sse.cap_reached.
func (r *Registry) RegisterWithLogger(key Key, subjects int, logger *slog.Logger) *Stream {
	if key.Kind == "" {
		key.Kind = KindOther
	}
	s := &Stream{
		reg:         r,
		key:         key,
		connectedAt: r.now(),
		subjects:    subjects,
		evictCh:     make(chan CloseReason, 1),
	}
	m := r.recorder()
	ctx := context.Background()

	var hits []capHit

	r.mu.Lock()
	if r.streams == nil {
		r.streams = make(map[*Stream]struct{})
		r.perKind = make(map[Kind]int)
		r.perUser = make(map[string]int)
	}

	// Step 1: supersede any active stream with the same (user, browser, tab, kind).
	// Scoped strictly under UserID so one user can never close another user's stream.
	// Evaluated before the per-user cap so navigating within a tab at the cap
	// replaces that tab's own stream instead of evicting another open tab.
	if key.UserID != "" && key.HasClientIDs() {
		for existing := range r.streams {
			if existing.evicting {
				continue
			}
			if existing.key.UserID == key.UserID &&
				existing.key.BrowserID == key.BrowserID &&
				existing.key.TabID == key.TabID &&
				existing.key.Kind == key.Kind {
				existing.signalEvictLocked(CloseSuperseded)
			}
		}
	}

	// Step 2: register the new stream and update gauges.
	r.streams[s] = struct{}{}
	r.perKind[key.Kind]++
	r.perUser[key.UserID]++
	// The gauges are recorded under the lock, so the last value recorded
	// is the current one.
	m.RecordStreams(ctx, string(key.Kind), int64(r.perKind[key.Kind]))
	m.RecordUsers(ctx, int64(len(r.perUser)))

	// Step 3: enforce per-user cap by evicting the oldest active stream(s)
	// of this user (excluding the newly registered stream).
	if r.maxPerUser > 0 && key.UserID != "" {
		var candidates []*Stream
		activeCount := 0
		for existing := range r.streams {
			if existing.evicting || existing.key.UserID != key.UserID {
				continue
			}
			activeCount++
			if existing != s {
				candidates = append(candidates, existing)
			}
		}
		if activeCount > r.maxPerUser && len(candidates) > 0 {
			sort.Slice(candidates, func(i, j int) bool {
				if !candidates[i].connectedAt.Equal(candidates[j].connectedAt) {
					return candidates[i].connectedAt.Before(candidates[j].connectedAt)
				}
				return candidates[i].key.ConnID < candidates[j].key.ConnID
			})
			for _, victim := range candidates {
				if activeCount <= r.maxPerUser {
					break
				}
				if victim.signalEvictLocked(CloseCap) {
					hits = append(hits, capHit{
						victim:         victim.key,
						currentStreams: activeCount,
						cap:            r.maxPerUser,
					})
					activeCount--
				}
			}
		}
	}
	r.mu.Unlock()

	m.IncConnects(ctx, string(key.Kind))
	for _, hit := range hits {
		m.IncCapReached(ctx, string(hit.victim.Kind))
		log := logger
		if log == nil {
			log = slog.Default()
		}
		log.Warn("sse cap reached",
			slog.String("user_id", hit.victim.UserID),
			slog.String("browser_id", hit.victim.BrowserID),
			slog.String("tab_id", hit.victim.TabID),
			slog.String("kind", string(hit.victim.Kind)),
			slog.String("conn_id", hit.victim.ConnID),
			slog.Int("current_streams", hit.currentStreams),
			slog.Int("cap", hit.cap),
		)
	}
	return s
}

// remove deletes s from the registry and updates the gauges.
func (r *Registry) remove(s *Stream) {
	m := r.recorder()
	ctx := context.Background()
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.streams[s]; !ok {
		return
	}
	delete(r.streams, s)
	if r.perKind[s.key.Kind]--; r.perKind[s.key.Kind] <= 0 {
		delete(r.perKind, s.key.Kind)
	}
	if r.perUser[s.key.UserID]--; r.perUser[s.key.UserID] <= 0 {
		delete(r.perUser, s.key.UserID)
	}
	m.RecordStreams(ctx, string(s.key.Kind), int64(r.perKind[s.key.Kind]))
	m.RecordUsers(ctx, int64(len(r.perUser)))
}

// Count returns the number of open streams.
func (r *Registry) Count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.streams)
}

// CountByKind returns the number of open streams of each kind that has at
// least one.
func (r *Registry) CountByKind() map[Kind]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[Kind]int, len(r.perKind))
	for k, n := range r.perKind {
		out[k] = n
	}
	return out
}

// Users returns the number of distinct users with an open stream.
func (r *Registry) Users() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.perUser)
}

// Snapshot returns every open stream, oldest first.
func (r *Registry) Snapshot() []Info {
	return r.collect(func(*Stream) bool { return true })
}

// UserStreams returns the open streams of one user, oldest first.
func (r *Registry) UserStreams(userID string) []Info {
	return r.collect(func(s *Stream) bool { return s.key.UserID == userID })
}

func (r *Registry) collect(keep func(*Stream) bool) []Info {
	r.mu.Lock()
	out := make([]Info, 0, len(r.streams))
	for s := range r.streams {
		if keep(s) {
			out = append(out, s.Info())
		}
	}
	r.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ConnectedAt.Equal(out[j].ConnectedAt) {
			return out[i].ConnectedAt.Before(out[j].ConnectedAt)
		}
		return out[i].Key.ConnID < out[j].Key.ConnID
	})
	return out
}
