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
	"net/http"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
)

const (
	// DefaultPollInterval is how often an active SSE watcher polls the stored
	// revision counter and currentSeq to pick up cross-replica commits or new
	// publications.
	DefaultPollInterval = 1 * time.Second

	// DefaultReauthInterval is how often an idle SSE watcher rechecks read
	// authorization and experiment enablement.
	DefaultReauthInterval = 15 * time.Second
)

// Coordinator coalesces per-artifact live SSE watchers and dispatches owner
// notices after HTML discussion commits.
type Coordinator struct {
	deps           NoticeDeps
	pollInterval   time.Duration
	reauthInterval time.Duration

	mu       sync.Mutex
	watchers map[string]map[chan struct{}]struct{}
}

// NewCoordinator constructs a Coordinator with default intervals.
func NewCoordinator(deps NoticeDeps) *Coordinator {
	return &Coordinator{
		deps:           deps,
		pollInterval:   DefaultPollInterval,
		reauthInterval: DefaultReauthInterval,
		watchers:       make(map[string]map[chan struct{}]struct{}),
	}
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

// ServeChanges implements GET /api/v1/artifacts/{id}/html-discussion/changes?after=R.
func (c *Coordinator) ServeChanges(w http.ResponseWriter, r *http.Request, req artifacts.HTMLChangesStreamRequest) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-store")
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

	pollTicker := time.NewTicker(pollDur)
	defer pollTicker.Stop()
	reauthTicker := time.NewTicker(reauthDur)
	defer reauthTicker.Stop()

	checkAndEmit := func() bool {
		allowed, err := req.Reauthorize(ctx)
		if err != nil || !allowed {
			_ = writeEvent("revoked", map[string]string{"reason": "unauthorized"})
			return false
		}
		curRev, curSeq, err := req.ReadRevision(ctx)
		if err != nil {
			_ = writeEvent("revoked", map[string]string{"reason": "unavailable"})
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
		case <-reauthTicker.C:
			allowed, err := req.Reauthorize(ctx)
			if err != nil || !allowed {
				_ = writeEvent("revoked", map[string]string{"reason": "unauthorized"})
				return
			}
		}
	}
}
