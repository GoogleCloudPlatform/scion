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

// Package artifacthtml implements live SSE invalidation and owner notice
// delivery for interactive HTML artifact discussions (ptone/scion#11659).
package artifacthtml

import (
	"context"
	"encoding/json"
	"fmt"
	mathrand "math/rand/v2"
	"net/http"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

const (
	// DefaultPollInterval is how often an active SSE watcher polls the stored
	// revision counter and currentSeq to pick up cross-replica commits or new
	// publications.
	DefaultPollInterval = 1 * time.Second

	// DefaultReauthInterval is how often an idle SSE watcher rechecks read
	// authorization and experiment enablement.
	DefaultReauthInterval = 15 * time.Second

	// DefaultMaxConnectionAge is the fallback base lifetime for an SSE stream
	// before per-stream +/-20% jitter when no MaxConnectionAge provider is set.
	DefaultMaxConnectionAge = config.SSEDefaultMaxConnectionAge

	// MaxStreamsPerPrincipal caps concurrent GET /html-discussion/changes SSE
	// streams per authenticated principal per Hub replica.
	MaxStreamsPerPrincipal = 6

	// DefaultNoticeDrainInterval is how often the background notice worker
	// polls for due or lease-expired HTML discussion owner notices.
	DefaultNoticeDrainInterval = 15 * time.Second
)

// Coordinator coalesces per-artifact live SSE watchers and dispatches owner
// notices after HTML discussion commits.
type Coordinator struct {
	deps               NoticeDeps
	pollInterval       time.Duration
	reauthInterval     time.Duration
	maxConnectionAgeFn func() time.Duration
	nowFn              func() time.Time

	mu               sync.Mutex
	watchers         map[string]map[chan struct{}]struct{}
	principalStreams map[string]int
}

// NewCoordinator constructs a Coordinator with default intervals.
func NewCoordinator(deps NoticeDeps) *Coordinator {
	return &Coordinator{
		deps:               deps,
		pollInterval:       DefaultPollInterval,
		reauthInterval:     DefaultReauthInterval,
		maxConnectionAgeFn: deps.MaxConnectionAge,
		nowFn:              time.Now,
		watchers:           make(map[string]map[chan struct{}]struct{}),
		principalStreams:   make(map[string]int),
	}
}

// SetMaxConnectionAge installs a per-stream maximum connection age provider.
// Each new SSE stream calls fn once to obtain its (jittered) lifetime. Passing
// nil restores the default jittered config.SSEDefaultMaxConnectionAge.
func (c *Coordinator) SetMaxConnectionAge(fn func() time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.maxConnectionAgeFn = fn
}

func (c *Coordinator) nextMaxConnectionAge() time.Duration {
	c.mu.Lock()
	fn := c.maxConnectionAgeFn
	c.mu.Unlock()
	if fn != nil {
		if d := fn(); d > 0 {
			return d
		}
	}
	return config.JitterLifetime(DefaultMaxConnectionAge, 1, mathrand.Float64())
}

// SetClock overrides the clock used for notice claiming and retry scheduling
// (for tests).
func (c *Coordinator) SetClock(fn func() time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if fn != nil {
		c.nowFn = fn
	} else {
		c.nowFn = time.Now
	}
}

func (c *Coordinator) now() time.Time {
	c.mu.Lock()
	fn := c.nowFn
	c.mu.Unlock()
	if fn == nil {
		return time.Now().UTC()
	}
	return fn().UTC()
}

// SetIntervals overrides the poll and reauthorization intervals (for tests).
func (c *Coordinator) SetIntervals(poll, reauth time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if poll > 0 {
		c.pollInterval = poll
	}
	if reauth > 0 {
		c.reauthInterval = reauth
	}
}

// OnCommit is wired to artifacts.Service.SetHTMLDiscussionCommitHook: it wakes
// local SSE watchers immediately and kicks off asynchronous owner notice
// delivery when a notice was queued.
func (c *Coordinator) OnCommit(ctx context.Context, ev artifacts.HTMLDiscussionCommitEvent) {
	c.NotifyArtifact(ev.ArtifactID)
	if ev.NoticeQueued {
		go func() {
			dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			c.DrainNotices(dctx)
		}()
	}
}

// NotifyArtifact wakes all local SSE watchers subscribed to artifactID.
func (c *Coordinator) NotifyArtifact(artifactID string) {
	c.mu.Lock()
	subs := c.watchers[artifactID]
	for ch := range subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	c.mu.Unlock()
}

func (c *Coordinator) subscribe(artifactID string) (chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	c.mu.Lock()
	if c.watchers[artifactID] == nil {
		c.watchers[artifactID] = make(map[chan struct{}]struct{})
	}
	c.watchers[artifactID][ch] = struct{}{}
	c.mu.Unlock()
	return ch, func() {
		c.mu.Lock()
		if subs := c.watchers[artifactID]; subs != nil {
			delete(subs, ch)
			if len(subs) == 0 {
				delete(c.watchers, artifactID)
			}
		}
		c.mu.Unlock()
	}
}

type sseChangePayload struct {
	Revision   int64 `json:"revision"`
	CurrentSeq int   `json:"currentSeq"`
}

func (c *Coordinator) acquireStreamSlot(principalKey string) bool {
	if principalKey == "" {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.principalStreams[principalKey] >= MaxStreamsPerPrincipal {
		return false
	}
	c.principalStreams[principalKey]++
	return true
}

func (c *Coordinator) releaseStreamSlot(principalKey string) {
	if principalKey == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.principalStreams[principalKey] <= 1 {
		delete(c.principalStreams, principalKey)
	} else {
		c.principalStreams[principalKey]--
	}
}

// ServeChanges implements GET /api/v1/artifacts/{id}/html-discussion/changes?after=R.
func (c *Coordinator) ServeChanges(w http.ResponseWriter, r *http.Request, req artifacts.HTMLChangesStreamRequest) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}
	if !c.acquireStreamSlot(req.PrincipalKey) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "private, no-store")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"code":"rate_limited","message":"too many concurrent HTML discussion streams"}}`))
		return
	}
	defer c.releaseStreamSlot(req.PrincipalKey)

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	writeEvent := func(event string, payload any) error {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	}

	lastRev := req.AfterRevision
	lastSeq := req.InitialSeq

	// Always emit initial snapshot state on connect.
	if err := writeEvent("init", sseChangePayload{
		Revision:   req.InitialRev,
		CurrentSeq: req.InitialSeq,
	}); err != nil {
		return
	}
	// Close the snapshot-to-stream gap immediately if durable revision > after.
	if req.InitialRev > lastRev {
		lastRev = req.InitialRev
		if err := writeEvent("revision", sseChangePayload{
			Revision:   lastRev,
			CurrentSeq: lastSeq,
		}); err != nil {
			return
		}
	}

	ctx := r.Context()
	sigCh, unsub := c.subscribe(req.Artifact.ID)
	defer unsub()

	c.mu.Lock()
	pollDur := c.pollInterval
	reauthDur := c.reauthInterval
	c.mu.Unlock()
	maxAge := c.nextMaxConnectionAge()

	pollTicker := time.NewTicker(pollDur)
	defer pollTicker.Stop()
	reauthTicker := time.NewTicker(reauthDur)
	defer reauthTicker.Stop()
	ageTimer := time.NewTimer(maxAge)
	defer ageTimer.Stop()

	checkAndEmit := func() bool {
		curRev, curSeq, err := req.ReadRevision(ctx)
		if err != nil {
			_ = writeEvent("revoked", map[string]string{"reason": "unavailable"})
			return false
		}
		if curSeq == lastSeq && curRev <= lastRev {
			return true
		}
		allowed, err := req.Reauthorize(ctx)
		if err != nil || !allowed {
			_ = writeEvent("revoked", map[string]string{"reason": "unauthorized"})
			return false
		}
		if curSeq != lastSeq {
			lastSeq = curSeq
			if err := writeEvent("publication", sseChangePayload{
				Revision:   curRev,
				CurrentSeq: curSeq,
			}); err != nil {
				return false
			}
		}
		if curRev > lastRev {
			lastRev = curRev
			if err := writeEvent("revision", sseChangePayload{
				Revision:   curRev,
				CurrentSeq: curSeq,
			}); err != nil {
				return false
			}
		}
		return true
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-sigCh:
			if !checkAndEmit() {
				return
			}
		case <-pollTicker.C:
			if !checkAndEmit() {
				return
			}
		case <-ageTimer.C:
			_ = writeEvent("reconnect", map[string]string{"reason": "max_age"})
			return
		case <-reauthTicker.C:
			allowed, err := req.Reauthorize(ctx)
			if err != nil || !allowed {
				_ = writeEvent("revoked", map[string]string{"reason": "unauthorized"})
				return
			}
		}
	}
}
