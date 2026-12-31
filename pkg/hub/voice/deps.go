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
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/openai"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
)

// ProviderMode explicitly selects the Hub's Voice Mode session backend.
// Empty/unconfigured fails voice session creation closed.
type ProviderMode string

const (
	// ProviderModeUnconfigured fails voice session creation closed.
	ProviderModeUnconfigured ProviderMode = ""
	// ProviderModeGemini wires each voice session to a fresh per-session
	// gemini.Adapter and the live-authorized personal delegate dispatcher.
	ProviderModeGemini ProviderMode = "gemini"
	// ProviderModeOpenAI wires each voice session to a fresh per-session
	// openai.Adapter and the live-authorized personal delegate dispatcher.
	ProviderModeOpenAI ProviderMode = "openai"
	// ProviderModeSimulator explicitly selects the deterministic offline
	// simulator (synthetic dispatch and data only).
	ProviderModeSimulator ProviderMode = "simulator"
)

// ErrProviderNotConfigured is returned when voice session creation is attempted
// without an explicit valid ProviderMode or required server credentials.
var ErrProviderNotConfigured = errors.New("voice provider is not configured")

// ReplyWake is the content-free wake-up signal delivered on the owning user's
// delegate reply event subject.
type ReplyWake struct {
	ReplyID         string
	DelegateID      string
	ConversationID  string
	MessageID       string
	SenderAgentID   string
	SenderAgentSlug string
}

// ReplyStateChanged is the content-free fan-out signal delivered on the owning
// user's delegate reply_state subject after durable reply mutations.
type ReplyStateChanged struct {
	DelegateID              string
	Revision                int64
	Kind                    string
	DismissedMessageIDs     []string
	CompletedMessageIDs     []string
	ClearedPlayedMessageIDs []string
}

// ResolvedReply binds a live-authorized pending delegate reply to its
// voiceproto.IncomingReply presentation payload.
type ResolvedReply struct {
	ReplyID       string
	DelegateID    string
	SenderAgentID string
	Incoming      voiceproto.IncomingReply
}

// GeminiProviderConfig carries operator-only Gemini Live provider settings.
type GeminiProviderConfig struct {
	EndpointURL      string
	Model            string
	VoiceName        string
	ThinkingLevel    string
	CredentialLookup gemini.CredentialLookup
	// AllowInsecureLoopbackWS permits ws:// loopback endpoints strictly for
	// offline integration tests. Production Hub wiring leaves this false.
	AllowInsecureLoopbackWS bool
	TurnTimeout             time.Duration
}

// OpenAIProviderConfig carries operator-only OpenAI Realtime provider settings.
type OpenAIProviderConfig struct {
	EndpointURL      string
	Model            string
	VoiceName        string
	CredentialLookup openai.CredentialLookup
	// AllowInsecureLoopbackWS permits ws:// loopback endpoints strictly for
	// offline integration tests. Production Hub wiring leaves this false.
	AllowInsecureLoopbackWS bool
	TurnTimeout             time.Duration
}

// ProviderSelectionConfig carries the resolved effective Voice Mode provider
// mode and per-provider configuration for a single session.
type ProviderSelectionConfig struct {
	Mode   ProviderMode
	Gemini GeminiProviderConfig
	OpenAI OpenAIProviderConfig
}

// SubprotocolV1 is the negotiated WebSocket subprotocol for Voice Mode v1.
const SubprotocolV1 = "scion.voice.v1"

// SubprotocolV1Feed is the negotiated WebSocket subprotocol for Voice Mode v1
// clients that accept additive feed-correlation fields (reply_to_message_id on
// reply.card and request_id/utterance_id on caption.update). Clients advertise
// ["scion.voice.v1.feed", "scion.voice.v1"] so an older Hub cleanly falls back
// to scion.voice.v1 and a newer Hub omits additive fields for strict v1 clients.
const SubprotocolV1Feed = "scion.voice.v1.feed"

// SubprotocolV1FeedTimeZone is the negotiated WebSocket subprotocol for clients
// that additionally send the optional session.hello time_zone field. It
// implies the feed-correlation fields of SubprotocolV1Feed.
const SubprotocolV1FeedTimeZone = voiceproto.SubprotocolV1FeedTimeZone

// SubprotocolV1Recall is the negotiated WebSocket subprotocol for clients that
// accept answer.source and let the Hub declare the read-only recall tool. It
// implies everything SubprotocolV1FeedTimeZone implies. The Hub grants it only
// while hub.voice_mode is enabled and the provider supports recall.
const SubprotocolV1Recall = voiceproto.SubprotocolV1Recall

// SubprotocolV1Ext is the single shared additive WebSocket subprotocol for
// composable session capabilities ("continuity", "memory", "recall",
// "auto_turns", "diag_v1", "play_retry_v1", "catchup_recap_v1", etc.). It
// implies both feed-correlation and time_zone support.
const SubprotocolV1Ext = voiceproto.SubprotocolV1Ext

// ContinuityHint is a small content-free cross-Hub notification published on
// user.<id>.voice.continuity. Consumers treat hints as fast preemption cues
// and always verify authoritative state against the database.
type ContinuityHint struct {
	Kind           string `json:"kind"`
	Generation     int64  `json:"generation,omitempty"`
	RequestID      string `json:"request_id,omitempty"`
	Revision       int64  `json:"revision,omitempty"`
	TransportEpoch int64  `json:"transport_epoch,omitempty"`
}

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
	UserID   string
	Identity any
	// CredentialKind is the kind of credential that authenticated the upgrade,
	// recorded once by AdmitRequest. The zero value denies the Inbox read: it
	// is never derived from the identity.
	CredentialKind       CredentialKind
	IsDevUser            bool
	HasSessionGeneration bool
	SessionGeneration    int64
	HasTokenExpiry       bool
	TokenExpiry          time.Time
}

// CredentialKind classifies the credential that authenticated a voice
// connection. Only interactive and dev sessions may read the Inbox.
type CredentialKind string

// Credential kinds a voice snapshot may carry.
const (
	CredentialKindInteractive CredentialKind = "interactive"
	CredentialKindDev         CredentialKind = "dev"
)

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
	// AutoTurnsEnabled reports whether the auto_turns session capability may be
	// granted (governed by hub.voice_mode).
	AutoTurnsEnabled() bool
	CheckOrigin(r *http.Request) bool
	AdmitRequest(r *http.Request) AdmitResult
	RecheckStanding(ctx context.Context, snap AuthSnapshot) StandingResult
	Logger() *slog.Logger

	// Delegate directory, live-authorized resolve/send/reconcile, and delayed-reply
	// wake/presentation/ack seams implemented by pkg/hub/deps_voice.go.
	ListAuthorizedDirectory(ctx context.Context, snap AuthSnapshot) ([]voiceproto.DirectoryAgent, error)
	ResolveDelegateTarget(ctx context.Context, snap AuthSnapshot, req voiceproto.ResolveTargetRequest) (voiceproto.ResolveTargetResult, error)
	DispatchDelegate(ctx context.Context, snap AuthSnapshot, req voiceproto.DispatchRequest) (voiceproto.DispatchReceipt, error)
	ReconcileDelegate(ctx context.Context, snap AuthSnapshot, requestID string) (voiceproto.DispatchReceipt, error)
	SubscribeReplyWakes(ownerUserID string) (<-chan ReplyWake, func())
	SubscribeReplyStateChanges(ownerUserID string) (<-chan ReplyStateChanged, func())
	ListPendingReplies(ctx context.Context, snap AuthSnapshot) ([]ResolvedReply, error)
	ResolvePendingReply(ctx context.Context, snap AuthSnapshot, replyID string) (*ResolvedReply, bool, error)
	CheckReplyAccess(ctx context.Context, snap AuthSnapshot, senderAgentID string) bool
	AckPendingReply(ctx context.Context, snap AuthSnapshot, replyID string, action string, detail string) error
	MarkRepliesRecapped(ctx context.Context, snap AuthSnapshot, replyIDs []string, outcome string) error

	// RecallEnabled reports whether hub.voice_mode allows the recall
	// subprotocol, tool declaration and read seam.
	RecallEnabled() bool
	// ReadRecall builds read-only facts from durable records for the caller,
	// re-authorized per item. It never writes.
	ReadRecall(ctx context.Context, snap AuthSnapshot, q recall.Query) (recall.Facts, error)
	// ReplyRendererEnabled reports whether hub.voice_mode allows single-reply
	// summary rendering and reply_renderer_v1.
	ReplyRendererEnabled() bool
}

// InboxDeps is an optional extension of Deps implemented by Hub voiceDeps for
// the closed inbox read kind. It is separate so non-inbox test fakes need not
// implement it; a Deps without it never enables inbox.
type InboxDeps interface {
	// InboxReadAllowed is the single per-read predicate: live standing, human
	// identity type, credential kind, hub.voice_mode and web.inbox_dashboard.
	// Both the read and the pre-playback access check call it.
	InboxReadAllowed(ctx context.Context, snap AuthSnapshot) bool
}

// MemoryWake is the content-free invalidation signal delivered on
// user.<uid>.voice.memory over Hub events.
type MemoryWake struct {
	OwnerUserID   string
	MemoryVersion int64
	Reason        string
}

// MemoryDeps is an optional extension of Deps implemented by Hub voiceDeps to
// supply personal memory store access, live project/agent authorization, and
// cross-Hub invalidation subscriptions without requiring non-memory test fakes
// to implement memory methods.
type MemoryDeps interface {
	MemoryExperimentEnabled() bool
	MemoryStore() MemoryStore
	CheckMemoryProjectRead(ctx context.Context, snap AuthSnapshot, projectID string) (allowed bool, label string)
	CheckMemoryAgentRead(ctx context.Context, snap AuthSnapshot, agentID string) (allowed bool, label string)
	SubscribeMemoryInvalidations(ownerUserID string) (<-chan MemoryWake, func())
}

// Config configures transport, rate, concurrency, provider mode, and memory
// bounds for the Voice Mode WebSocket handler. Zero values fall back to
// DefaultConfig().
type Config struct {
	ProviderMode ProviderMode
	Gemini       GeminiProviderConfig
	OpenAI       OpenAIProviderConfig
	// ProviderConfig, when non-nil, resolves the live effective provider
	// selection for each new session instead of freezing the startup snapshot.
	ProviderConfig func() ProviderSelectionConfig
	// ReplyRenderer, when non-nil, injects a prebuilt ReplyRenderer (primarily
	// for offline tests). Never invoked unless Deps.ReplyRendererEnabled() is true.
	ReplyRenderer replyrender.ReplyRenderer
	// ReplyRendererConfig, when non-nil, resolves the live effective isolated
	// ReplyRenderer configuration when Deps.ReplyRendererEnabled() is true.
	ReplyRendererConfig func() ReplyRendererConfig
	// ResolveEffectiveVoice, when non-nil, resolves the effective preset voice
	// for userID once at session creation without blocking on upstream fetches.
	ResolveEffectiveVoice       func(ctx context.Context, userID string, provider ProviderMode, model string) EffectiveVoiceResolution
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
	MaxProviderTurnsPerMinute   float64
	MaxProviderTurnsBurst       float64
	MaxConcurrentProviderTurns  int
	MaxUtteranceDuration        time.Duration
	MaxUtteranceBytes           int64
	// MaxQueuedTurns and MaxQueuedTurnBytes bound committed turns waiting
	// behind the running turn on a session that negotiated auto_turns.
	MaxQueuedTurns     int
	MaxQueuedTurnBytes int64
	MaxTimelineEvents  int
	MaxRetainedReplies int
	MemoryConfig       memory.MemoryConfig
	Clock              func() time.Time
	SessionFactory     func(sessionID string, cfg voiceproto.SessionConfig) *voiceproto.Session
	// EnforcePreSendGround enables pre-send grounding enforcement inside
	// Session.guardedSend (ptone/scion#12555, design §6.4 G4/G5, O2).
	// DefaultConfig() sets this to true.
	EnforcePreSendGround bool
	// DraftSink optionally receives grounded Draft verdicts when
	// EnforcePreSendGround is true (G3b implements this seam).
	DraftSink voiceproto.DraftSink
	// SpokenConfirm enables spoken readback and confirmation for speech sends
	// (ptone/scion#12763). The Hub wiring always sets it.
	SpokenConfirm *voiceproto.SpokenConfirmConfig
	// ContinuityStore, when non-nil, enables DB-backed voice continuity
	// (pre-dispatch send-intent persistence, CAS dispatch fencing, and
	// reconnect reconciliation).
	ContinuityStore            ContinuityStore
	HubInstanceID              string
	ReconcileWindow            time.Duration
	ContinuationTTL            time.Duration
	PlaybackLeaseTTL           time.Duration
	PlaybackLeaseRenewInterval time.Duration
	// PublishContinuityHint and SubscribeContinuityHints wire optional
	// content-free cross-Hub hints on user.<id>.voice.continuity.
	PublishContinuityHint    func(ownerUserID string, hint ContinuityHint)
	SubscribeContinuityHints func(ownerUserID string) (<-chan ContinuityHint, func())
	// DeferSpeechCommitIntent skips pre-dispatch intent insertion at
	// input.end(commit) for speech turns when pre-send grounding drafts speech
	// turns instead of dispatching directly (ptone/scion#12555 Amendment 1).
	DeferSpeechCommitIntent bool
	// RecallPlaybackRevalidateInterval bounds how often a client ack may
	// re-authorize the cited sources of a playing recall answer before the
	// Hub sends more frames: at most one check per interval per session.
	// Zero means DefaultRecallPlaybackRevalidateInterval.
	RecallPlaybackRevalidateInterval time.Duration
	// RecallPlaybackCheckTimeout bounds one re-authorization check of a
	// playing recall answer; a check that does not finish in time cancels the
	// playback. Zero means voiceproto.DefaultRecallPlaybackCheckTimeout.
	RecallPlaybackCheckTimeout time.Duration

	// Stage 2 proactive speech scheduling configuration (ptone/scion#12549).
	ProactiveStore              ProactiveStore
	ProactiveUpdatesEnabled     func() bool
	VerifyProactiveSourceAccess func(ctx context.Context, snap AuthSnapshot, u *store.VoiceProactiveUpdate) (SourceAccessResult, error)
	SubscribeProactiveWakes     func(ownerUserID string) (<-chan ProactiveWakeEvent, func())
	PublishProactiveWake        func(ctx context.Context, ownerUserID string, evt ProactiveWakeEvent)
	ProactiveQuietGate          time.Duration
	ProactiveCatchUpWindow      time.Duration
	ProactivePollInterval       time.Duration
}

// DefaultRecallPlaybackRevalidateInterval is the default minimum spacing of
// ack-driven re-authorization checks during recall answer playback.
const DefaultRecallPlaybackRevalidateInterval = time.Second

// DefaultConfig returns the locked Phase 1 production bounds.
// ProviderMode defaults to ProviderModeUnconfigured (fail-closed) until
// explicitly configured by the operator.
func DefaultConfig() Config {
	return Config{
		ProviderMode:                ProviderModeUnconfigured,
		MaxWSReadBytes:              128 * 1024,
		HelloTimeout:                10 * time.Second,
		PingInterval:                30 * time.Second,
		PongWait:                    60 * time.Second,
		WriteWait:                   10 * time.Second,
		IdleTimeout:                 5 * time.Minute,
		RecheckInterval:             15 * time.Second,
		MaxConcurrentConnsPerUser:   3,
		MaxRetainedSessionsPerUser:  4,
		DisconnectedSessionTTL:      5 * time.Minute,
		MaxInputFramesPerSecond:     125,
		MaxInputFramesBurst:         50,
		MaxControlMessagesPerSecond: 30,
		MaxControlMessagesBurst:     20,
		MaxProviderTurnsPerMinute:   20,
		MaxProviderTurnsBurst:       6,
		MaxConcurrentProviderTurns:  16,
		MaxUtteranceDuration:        120 * time.Second,
		MaxUtteranceBytes:           12 * 1024 * 1024,
		MaxQueuedTurns:              voiceproto.DefaultMaxQueuedTurns,
		MaxQueuedTurnBytes:          voiceproto.DefaultMaxQueuedTurnBytes,
		MaxTimelineEvents:           256,
		MaxRetainedReplies:          128,
		Clock:                       time.Now,
		ReconcileWindow:             DefaultReconcileWindow,
		ContinuationTTL:             DefaultContinuationTTL,
		PlaybackLeaseTTL:            DefaultPlaybackLeaseTTL,
		PlaybackLeaseRenewInterval:  DefaultPlaybackLeaseRenewInterval,
		EnforcePreSendGround:        true,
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
	if c.RecallPlaybackRevalidateInterval <= 0 {
		c.RecallPlaybackRevalidateInterval = DefaultRecallPlaybackRevalidateInterval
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
	if c.MaxProviderTurnsPerMinute <= 0 {
		c.MaxProviderTurnsPerMinute = d.MaxProviderTurnsPerMinute
	}
	if c.MaxProviderTurnsBurst <= 0 {
		c.MaxProviderTurnsBurst = d.MaxProviderTurnsBurst
	}
	if c.MaxConcurrentProviderTurns <= 0 {
		c.MaxConcurrentProviderTurns = d.MaxConcurrentProviderTurns
	}
	if c.MaxUtteranceDuration <= 0 {
		c.MaxUtteranceDuration = d.MaxUtteranceDuration
	}
	if c.MaxUtteranceBytes <= 0 {
		c.MaxUtteranceBytes = d.MaxUtteranceBytes
	}
	if c.MaxQueuedTurns <= 0 {
		c.MaxQueuedTurns = d.MaxQueuedTurns
	}
	if c.MaxQueuedTurnBytes <= 0 {
		c.MaxQueuedTurnBytes = d.MaxQueuedTurnBytes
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
	if c.ReconcileWindow <= 0 {
		c.ReconcileWindow = d.ReconcileWindow
	}
	if c.ContinuationTTL <= 0 {
		c.ContinuationTTL = d.ContinuationTTL
	}
	if c.PlaybackLeaseTTL <= 0 {
		c.PlaybackLeaseTTL = d.PlaybackLeaseTTL
	}
	if c.PlaybackLeaseRenewInterval <= 0 {
		c.PlaybackLeaseRenewInterval = d.PlaybackLeaseRenewInterval
	}
	return c
}
