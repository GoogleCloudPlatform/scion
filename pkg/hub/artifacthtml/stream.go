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
	"net/http"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/artifactsse"
)

const (
	// DefaultPollInterval is how often an active SSE watcher polls the stored
	// revision counter and currentSeq to pick up cross-replica commits or new
	// publications.
	DefaultPollInterval = artifactsse.DefaultPollInterval

	// DefaultReauthInterval is how often an idle SSE watcher rechecks read
	// authorization and experiment enablement.
	DefaultReauthInterval = artifactsse.DefaultReauthInterval

	// DefaultMaxConnectionAge is the fallback base lifetime for an SSE stream
	// before per-stream +/-20% jitter when no MaxConnectionAge provider is set.
	DefaultMaxConnectionAge = artifactsse.DefaultMaxConnectionAge

	// MaxStreamsPerPrincipal caps concurrent artifact SSE streams per
	// authenticated principal per Hub replica.
	MaxStreamsPerPrincipal = artifactsse.MaxStreamsPerPrincipal

	// DefaultNoticeDrainInterval is how often the background notice worker
	// polls for due or lease-expired HTML discussion owner notices.
	DefaultNoticeDrainInterval = 15 * time.Second
)

// Coordinator coalesces per-artifact live SSE watchers and dispatches owner
// notices after HTML discussion commits.
type Coordinator struct {
	deps   NoticeDeps
	sseHub *artifactsse.Hub
	nowFn  func() time.Time

	mu sync.Mutex
}

// NewCoordinator constructs a Coordinator with default intervals.
func NewCoordinator(deps NoticeDeps) *Coordinator {
	hub := deps.SSEHub
	if hub == nil {
		hub = artifactsse.NewHub(deps.MaxConnectionAge)
	}
	return &Coordinator{
		deps:   deps,
		sseHub: hub,
		nowFn:  time.Now,
	}
}

// SetMaxConnectionAge installs a per-stream maximum connection age provider.
// Each new SSE stream calls fn once to obtain its (jittered) lifetime. Passing
// nil restores the default jittered config.SSEDefaultMaxConnectionAge.
func (c *Coordinator) SetMaxConnectionAge(fn func() time.Duration) {
	c.sseHub.SetMaxConnectionAge(fn)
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
	c.sseHub.SetIntervals(poll, reauth)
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
	c.sseHub.NotifyArtifact(artifactID)
}

type sseChangePayload struct {
	Revision   int64 `json:"revision"`
	CurrentSeq int   `json:"currentSeq"`
}

// ServeChanges implements GET /api/v1/artifacts/{id}/html-discussion/changes?after=R.
func (c *Coordinator) ServeChanges(w http.ResponseWriter, r *http.Request, req artifacts.HTMLChangesStreamRequest) {
	lastRev := req.AfterRevision
	lastSeq := req.InitialSeq

	c.sseHub.Serve(w, r, artifactsse.StreamSpec{
		ArtifactID:       req.Artifact.ID,
		PrincipalKey:     req.PrincipalKey,
		RateLimitMessage: "too many concurrent HTML discussion streams",
		Reauthorize:      req.Reauthorize,
		OnConnect: func(emit artifactsse.Emitter) error {
			// Always emit initial snapshot state on connect.
			if err := emit.WriteEvent("init", "", sseChangePayload{
				Revision:   req.InitialRev,
				CurrentSeq: req.InitialSeq,
			}); err != nil {
				return err
			}
			// Close the snapshot-to-stream gap immediately if durable revision > after.
			if req.InitialRev > lastRev {
				lastRev = req.InitialRev
				if err := emit.WriteEvent("revision", "", sseChangePayload{
					Revision:   lastRev,
					CurrentSeq: lastSeq,
				}); err != nil {
					return err
				}
			}
			return nil
		},
		OnCheck: func(ctx context.Context, emit artifactsse.Emitter) bool {
			curRev, curSeq, err := req.ReadRevision(ctx)
			if err != nil {
				_ = emit.WriteEvent("revoked", "", map[string]string{"reason": "unavailable"})
				return false
			}
			if curSeq == lastSeq && curRev <= lastRev {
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
			if curSeq != lastSeq {
				lastSeq = curSeq
				if err := emit.WriteEvent("publication", "", sseChangePayload{
					Revision:   curRev,
					CurrentSeq: curSeq,
				}); err != nil {
					return false
				}
			}
			if curRev > lastRev {
				lastRev = curRev
				if err := emit.WriteEvent("revision", "", sseChangePayload{
					Revision:   curRev,
					CurrentSeq: curSeq,
				}); err != nil {
					return false
				}
			}
			return true
		},
	})
}
