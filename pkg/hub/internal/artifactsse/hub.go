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

// Package artifactsse provides the shared SSE watcher, per-principal
// connection cap pool, keepalive heartbeat, jittered max-connection-age
// lifecycle, and live-reauthorization loop used by artifact SSE streams
// (/api/v1/artifacts/{id}/changes and /html-discussion/changes).
package artifactsse

import (
	"context"
	"encoding/json"
	"fmt"
	mathrand "math/rand/v2"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

const (
	// DefaultPollInterval is how often an active SSE watcher polls storage to
	// pick up cross-replica updates.
	DefaultPollInterval = 1 * time.Second

	// DefaultReauthInterval is how often an idle SSE watcher rechecks read
	// authorization, credential validity, and experiment enablement.
	DefaultReauthInterval = 15 * time.Second

	// DefaultHeartbeatInterval is how often an open SSE stream emits a
	// keepalive comment so idle connections are not dropped by proxies.
	DefaultHeartbeatInterval = 30 * time.Second

	// DefaultMaxConnectionAge is the fallback base lifetime for an SSE stream
	// before per-stream +/-20% jitter when no MaxConnectionAge provider is set.
	DefaultMaxConnectionAge = config.SSEDefaultMaxConnectionAge

	// MaxStreamsPerPrincipal caps concurrent artifact SSE streams per
	// authenticated principal per Hub replica across all artifact stream
	// endpoints sharing a Hub.
	MaxStreamsPerPrincipal = 6
)

// Hub manages local per-artifact wake-up notifications and a shared
// per-principal concurrent stream-slot pool.
type Hub struct {
	pollInterval       time.Duration
	reauthInterval     time.Duration
	heartbeatInterval  time.Duration
	maxConnectionAgeFn func() time.Duration

	mu               sync.Mutex
	watchers         map[string]map[chan struct{}]struct{}
	principalStreams map[string]int
}

// NewHub constructs a Hub with default intervals and optional per-stream
// maximum connection age provider.
func NewHub(maxConnectionAgeFn func() time.Duration) *Hub {
	return &Hub{
		pollInterval:       DefaultPollInterval,
		reauthInterval:     DefaultReauthInterval,
		heartbeatInterval:  DefaultHeartbeatInterval,
		maxConnectionAgeFn: maxConnectionAgeFn,
		watchers:           make(map[string]map[chan struct{}]struct{}),
		principalStreams:   make(map[string]int),
	}
}

// SetMaxConnectionAge installs a per-stream maximum connection age provider.
// Passing nil restores the default jittered config.SSEDefaultMaxConnectionAge.
func (h *Hub) SetMaxConnectionAge(fn func() time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.maxConnectionAgeFn = fn
}

// SetIntervals overrides the poll and reauthorization intervals (for tests).
func (h *Hub) SetIntervals(poll, reauth time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if poll > 0 {
		h.pollInterval = poll
	}
	if reauth > 0 {
		h.reauthInterval = reauth
	}
}

// SetHeartbeatInterval overrides the keepalive comment interval (for tests).
func (h *Hub) SetHeartbeatInterval(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if d > 0 {
		h.heartbeatInterval = d
	}
}

// ActiveStreams returns the current number of open streams tracked for
// principalKey on this Hub replica.
func (h *Hub) ActiveStreams(principalKey string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.principalStreams[principalKey]
}

func (h *Hub) nextMaxConnectionAge() time.Duration {
	h.mu.Lock()
	fn := h.maxConnectionAgeFn
	h.mu.Unlock()
	if fn != nil {
		if d := fn(); d > 0 {
			return d
		}
	}
	return config.JitterLifetime(DefaultMaxConnectionAge, 1, mathrand.Float64())
}

// NotifyArtifact wakes all local SSE watchers subscribed to artifactID.
func (h *Hub) NotifyArtifact(artifactID string) {
	h.mu.Lock()
	subs := h.watchers[artifactID]
	for ch := range subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	h.mu.Unlock()
}

// Subscribe registers a local wake-up channel for artifactID and returns an
// unsubscribe function that must be called when the stream exits.
func (h *Hub) Subscribe(artifactID string) (chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	if h.watchers[artifactID] == nil {
		h.watchers[artifactID] = make(map[chan struct{}]struct{})
	}
	h.watchers[artifactID][ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		if subs := h.watchers[artifactID]; subs != nil {
			delete(subs, ch)
			if len(subs) == 0 {
				delete(h.watchers, artifactID)
			}
		}
		h.mu.Unlock()
	}
}

func (h *Hub) acquireStreamSlot(principalKey string) bool {
	if principalKey == "" {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.principalStreams[principalKey] >= MaxStreamsPerPrincipal {
		return false
	}
	h.principalStreams[principalKey]++
	return true
}

func (h *Hub) releaseStreamSlot(principalKey string) {
	if principalKey == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.principalStreams[principalKey] <= 1 {
		delete(h.principalStreams, principalKey)
	} else {
		h.principalStreams[principalKey]--
	}
}

// Emitter writes SSE events and comments to an active stream response.
type Emitter struct {
	w       http.ResponseWriter
	flusher http.Flusher
}

// WriteEvent marshals payload as JSON and writes one SSE event frame,
// optionally prefixed with an id line when id is non-empty.
func (e Emitter) WriteEvent(event, id string, payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if id != "" {
		if _, err := fmt.Fprintf(e.w, "id: %s\n", id); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(e.w, "event: %s\ndata: %s\n\n", event, b); err != nil {
		return err
	}
	e.flusher.Flush()
	return nil
}

// WriteComment writes an SSE comment frame (such as ": keepalive\n\n") and
// flushes the response.
func (e Emitter) WriteComment(comment string) error {
	if _, err := fmt.Fprintf(e.w, ": %s\n\n", comment); err != nil {
		return err
	}
	e.flusher.Flush()
	return nil
}

// StreamSpec parameterizes one SSE stream served by Hub.Serve.
type StreamSpec struct {
	ArtifactID       string
	PrincipalKey     string
	RateLimitMessage string
	Reauthorize      func(context.Context) (bool, error)
	OnConnect        func(emit Emitter) error
	OnCheck          func(ctx context.Context, emit Emitter) bool
}

// Serve runs the hardened SSE lifecycle for one HTTP request: flusher check,
// shared per-principal slot acquisition, write-deadline clearing, no-store SSE
// headers, OnConnect initial framing, local-signal + DB-poll fallback,
// keepalive heartbeat, jittered max-connection-age reconnect, and periodic
// reauthorization.
func (h *Hub) Serve(w http.ResponseWriter, r *http.Request, spec StreamSpec) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}
	if !h.acquireStreamSlot(spec.PrincipalKey) {
		msg := spec.RateLimitMessage
		if msg == "" {
			msg = "too many concurrent artifact streams"
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "private, no-store")
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]string{
				"code":    "rate_limited",
				"message": msg,
			},
		})
		return
	}
	defer h.releaseStreamSlot(spec.PrincipalKey)

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	emit := Emitter{w: w, flusher: flusher}
	if spec.OnConnect != nil {
		if err := spec.OnConnect(emit); err != nil {
			return
		}
	}

	ctx := r.Context()
	sigCh, unsub := h.Subscribe(spec.ArtifactID)
	defer unsub()

	h.mu.Lock()
	pollDur := h.pollInterval
	reauthDur := h.reauthInterval
	heartbeatDur := h.heartbeatInterval
	h.mu.Unlock()
	if heartbeatDur <= 0 {
		heartbeatDur = DefaultHeartbeatInterval
	}
	maxAge := h.nextMaxConnectionAge()

	pollTicker := time.NewTicker(pollDur)
	defer pollTicker.Stop()
	reauthTicker := time.NewTicker(reauthDur)
	defer reauthTicker.Stop()
	heartbeatTicker := time.NewTicker(heartbeatDur)
	defer heartbeatTicker.Stop()
	ageTimer := time.NewTimer(maxAge)
	defer ageTimer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-sigCh:
			if spec.OnCheck != nil && !spec.OnCheck(ctx, emit) {
				return
			}
		case <-pollTicker.C:
			if spec.OnCheck != nil && !spec.OnCheck(ctx, emit) {
				return
			}
		case <-heartbeatTicker.C:
			if err := emit.WriteComment("keepalive"); err != nil {
				return
			}
		case <-ageTimer.C:
			_ = emit.WriteEvent("reconnect", "", map[string]string{"reason": "max_age"})
			return
		case <-reauthTicker.C:
			if spec.Reauthorize == nil {
				_ = emit.WriteEvent("revoked", "", map[string]string{"reason": "unauthorized"})
				return
			}
			allowed, err := spec.Reauthorize(ctx)
			if err != nil || !allowed {
				_ = emit.WriteEvent("revoked", "", map[string]string{"reason": "unauthorized"})
				return
			}
		}
	}
}

type versionChangePayload struct {
	CurrentSeq int `json:"currentSeq"`
}

// VersionStreamRequest carries the validated parameters for
// GET /api/v1/artifacts/{id}/changes.
type VersionStreamRequest struct {
	ArtifactID     string
	PrincipalKey   string
	AfterSeq       int
	InitialSeq     int
	Reauthorize    func(context.Context) (bool, error)
	ReadCurrentSeq func(context.Context) (int, error)
}

// ServeVersionChanges implements the SSE stream for
// GET /api/v1/artifacts/{id}/changes?afterSeq=N. Payloads carry only
// {"currentSeq": N} (no titles, notes, paths, actors, or content).
func (h *Hub) ServeVersionChanges(w http.ResponseWriter, r *http.Request, req VersionStreamRequest) {
	lastSeq := req.AfterSeq
	h.Serve(w, r, StreamSpec{
		ArtifactID:       req.ArtifactID,
		PrincipalKey:     req.PrincipalKey,
		RateLimitMessage: "too many concurrent artifact change streams",
		Reauthorize:      req.Reauthorize,
		OnConnect: func(emit Emitter) error {
			initID := strconv.Itoa(req.InitialSeq)
			if err := emit.WriteEvent("init", initID, versionChangePayload{
				CurrentSeq: req.InitialSeq,
			}); err != nil {
				return err
			}
			if req.InitialSeq > lastSeq {
				lastSeq = req.InitialSeq
				if err := emit.WriteEvent("version", strconv.Itoa(lastSeq), versionChangePayload{
					CurrentSeq: lastSeq,
				}); err != nil {
					return err
				}
			}
			return nil
		},
		OnCheck: func(ctx context.Context, emit Emitter) bool {
			curSeq, err := req.ReadCurrentSeq(ctx)
			if err != nil {
				_ = emit.WriteEvent("revoked", "", map[string]string{"reason": "unavailable"})
				return false
			}
			if curSeq <= lastSeq {
				return true
			}
			if req.Reauthorize == nil {
				_ = emit.WriteEvent("revoked", "", map[string]string{"reason": "unauthorized"})
				return false
			}
			allowed, err := req.Reauthorize(ctx)
			if err != nil || !allowed {
				_ = emit.WriteEvent("revoked", "", map[string]string{"reason": "unauthorized"})
				return false
			}
			lastSeq = curSeq
			if err := emit.WriteEvent("version", strconv.Itoa(curSeq), versionChangePayload{
				CurrentSeq: curSeq,
			}); err != nil {
				return false
			}
			return true
		},
	})
}
