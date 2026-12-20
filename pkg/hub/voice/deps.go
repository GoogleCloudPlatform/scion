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

// Package voice implements the shared Hub WebSocket endpoint for Voice Mode
// (/api/v1/voice/ws), enforcing human-only authentication, strict same-origin
// validation, per-user session ownership, live standing and experiment
// rechecks, resource/rate limits, and deterministic simulator wiring.
package voice

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// SubprotocolV1 is the negotiated WebSocket subprotocol for Voice Mode v1.
const SubprotocolV1 = "scion.voice.v1"

// Application-level WebSocket close codes for Voice Mode.
const (
	WSCloseUnauthorized  = 4401
	WSCloseForbidden     = 4403
	WSCloseExperimentOff = 4404
)

// StandingResult classifies the outcome of a live user standing and experiment
// recheck on an active Voice Mode session.
type StandingResult int

const (
	StandingAllowed StandingResult = iota
	StandingExperimentDisabled
	StandingTokenExpired
	StandingRevoked
	StandingForbidden
	StandingError
)

// AuthSnapshot captures the authenticated caller's live standing metadata at
// WebSocket upgrade time. Identity holds the live hub.Identity verbatim so
// downstream delegate dispatch preserves caller caveats (such as view-as-member)
// without reconstructing synthetic identities.
type AuthSnapshot struct {
	UserID               string
	Identity             any
	IsDevUser            bool
	HasSessionGeneration bool
	SessionGeneration    int64
	HasTokenExpiry       bool
	TokenExpiry          time.Time
}

// AdmitResult is returned by Deps.AdmitRequest during pre-upgrade validation.
type AdmitResult struct {
	Status   int
	Code     string
	Message  string
	Snapshot AuthSnapshot
}

// Deps supplies Hub-owned dependencies to the voice subpackage without
// creating an import cycle back to pkg/hub.
type Deps interface {
	ExperimentEnabled() bool
	CheckOrigin(r *http.Request) bool
	AdmitRequest(r *http.Request) AdmitResult
	RecheckStanding(ctx context.Context, snap AuthSnapshot) StandingResult
	Logger() *slog.Logger
}

// Config configures transport, rate, concurrency, and memory bounds for the
// Voice Mode WebSocket handler. Zero values fall back to DefaultConfig().
type Config struct {
	MaxWSReadBytes              int64
	HelloTimeout                time.Duration
	PingInterval                time.Duration
	PongWait                    time.Duration
	WriteWait                   time.Duration
	IdleTimeout                 time.Duration
	RecheckInterval             time.Duration
	MaxConcurrentConnsPerUser   int
	MaxRetainedSessionsPerUser  int
	DisconnectedSessionTTL      time.Duration
	MaxInputFramesPerSecond     float64
	MaxInputFramesBurst         float64
	MaxControlMessagesPerSecond float64
	MaxControlMessagesBurst     float64
	MaxUtteranceDuration        time.Duration
	MaxUtteranceBytes           int64
	MaxTimelineEvents           int
	MaxRetainedReplies          int
	Clock                       func() time.Time
	SessionFactory              func(sessionID string, cfg voiceproto.SessionConfig) *voiceproto.Session
}

// DefaultConfig returns the locked Phase 1 production bounds.
func DefaultConfig() Config {
	return Config{
		MaxWSReadBytes:              128 * 1024,
		HelloTimeout:                10 * time.Second,
		PingInterval:                30 * time.Second,
		PongWait:                    60 * time.Second,
		WriteWait:                   10 * time.Second,
		IdleTimeout:                 60 * time.Second,
		RecheckInterval:             15 * time.Second,
		MaxConcurrentConnsPerUser:   3,
		MaxRetainedSessionsPerUser:  4,
		DisconnectedSessionTTL:      5 * time.Minute,
		MaxInputFramesPerSecond:     125,
		MaxInputFramesBurst:         50,
		MaxControlMessagesPerSecond: 30,
		MaxControlMessagesBurst:     20,
		MaxUtteranceDuration:        120 * time.Second,
		MaxUtteranceBytes:           12 * 1024 * 1024,
		MaxTimelineEvents:           256,
		MaxRetainedReplies:          128,
		Clock:                       time.Now,
		SessionFactory:              NewDefaultSimSession,
	}
}

func (c Config) withDefaults() Config {
	d := DefaultConfig()
	if c.MaxWSReadBytes <= 0 {
		c.MaxWSReadBytes = d.MaxWSReadBytes
	}
	if c.HelloTimeout <= 0 {
		c.HelloTimeout = d.HelloTimeout
	}
	if c.PingInterval <= 0 {
		c.PingInterval = d.PingInterval
	}
	if c.PongWait <= 0 {
		c.PongWait = d.PongWait
	}
	if c.WriteWait <= 0 {
		c.WriteWait = d.WriteWait
	}
	if c.IdleTimeout <= 0 {
		c.IdleTimeout = d.IdleTimeout
	}
	if minIdle := time.Duration(voiceproto.MinIdleTimeoutMs) * time.Millisecond; c.IdleTimeout < minIdle {
		c.IdleTimeout = minIdle
	}
	if maxIdle := time.Duration(voiceproto.MaxIdleTimeoutMs) * time.Millisecond; c.IdleTimeout > maxIdle {
		c.IdleTimeout = maxIdle
	}
	if c.RecheckInterval <= 0 {
		c.RecheckInterval = d.RecheckInterval
	}
	if c.MaxConcurrentConnsPerUser <= 0 {
		c.MaxConcurrentConnsPerUser = d.MaxConcurrentConnsPerUser
	}
	if c.MaxRetainedSessionsPerUser <= 0 {
		c.MaxRetainedSessionsPerUser = d.MaxRetainedSessionsPerUser
	}
	if c.DisconnectedSessionTTL <= 0 {
		c.DisconnectedSessionTTL = d.DisconnectedSessionTTL
	}
	if c.MaxInputFramesPerSecond <= 0 {
		c.MaxInputFramesPerSecond = d.MaxInputFramesPerSecond
	}
	if c.MaxInputFramesBurst <= 0 {
		c.MaxInputFramesBurst = d.MaxInputFramesBurst
	}
	if c.MaxControlMessagesPerSecond <= 0 {
		c.MaxControlMessagesPerSecond = d.MaxControlMessagesPerSecond
	}
	if c.MaxControlMessagesBurst <= 0 {
		c.MaxControlMessagesBurst = d.MaxControlMessagesBurst
	}
	if c.MaxUtteranceDuration <= 0 {
		c.MaxUtteranceDuration = d.MaxUtteranceDuration
	}
	if c.MaxUtteranceBytes <= 0 {
		c.MaxUtteranceBytes = d.MaxUtteranceBytes
	}
	if c.MaxTimelineEvents <= 0 {
		c.MaxTimelineEvents = d.MaxTimelineEvents
	}
	if c.MaxRetainedReplies <= 0 {
		c.MaxRetainedReplies = d.MaxRetainedReplies
	}
	if c.Clock == nil {
		c.Clock = d.Clock
	}
	if c.SessionFactory == nil {
		c.SessionFactory = d.SessionFactory
	}
	return c
}
