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
	"encoding/base32"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
	"github.com/gorilla/websocket"
)

// VoiceRefHeader is the HTTP response header carrying the server-allocated
// opaque connection reference on pre-upgrade rejections and 101 upgrades.
const VoiceRefHeader = "X-Scion-Voice-Ref"

// crockfordBase32Encoding is unpadded lowercase Crockford Base32 (32 unambiguous
// symbols; omits i, l, o, u).
var crockfordBase32Encoding = base32.NewEncoding("0123456789abcdefghjkmnpqrstvwxyz").WithPadding(base32.NoPadding)

// newOpaqueRef generates a short-lived, cryptographically random 128-bit
// Crockford Base32 reference (16 random bytes -> 26 unpadded lowercase chars)
// with the given prefix (e.g. "vref-", "vt-", "vr-", "vp-"). It embeds no
// user ID, session ID, timestamp, or sequence.
func newOpaqueRef(prefix string) string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return prefix + strings.Repeat("0", 26)
	}
	return prefix + crockfordBase32Encoding.EncodeToString(raw[:])
}

func newConnRef() string  { return newOpaqueRef("vref-") }
func newTurnRef() string  { return newOpaqueRef("vt-") }
func newReplyRef() string { return newOpaqueRef("vr-") }
func newPlayRef() string  { return newOpaqueRef("vp-") }

// CloseReason is a closed-set, content-free reason enum for Voice Mode HTTP
// rejections and WebSocket closes.
//
// For the consolidated Voice Mode content-free diagnostics vocabulary across
// Hub, wire protocol, and browser — including lifecycle, observation points,
// counting units, and accessibility — see docs-repo/agents/voice-diagnostics.md.
// Related closed vocabularies that intentionally stay separate from
// connDiagTracker slog emission:
//   - ProactiveGateReason (proactive_gate.go): internal-only per-scheduler
//     gate/post-gate counters (GateReasonCounts has no slog emission or UI
//     projection; aggregate counts cannot explain a specific card).
//   - ProactiveMetrics (proactive_metrics.go): internal-only downstream claim
//     refusal, speech outcome, ack outcome, interruption, and hold-time
//     counters (not emitted to slog or projected to UI).
//   - pkg/voiceproto debug reasons (debug_transcript.go): DebugReason*,
//     DebugPlaybackStatusReason, and DebugTranscriptStopReason for opt-in
//     debug transcript capture.
type CloseReason string

const (
	// 1008 policy violation split reasons.
	CloseReasonResumeMissing       CloseReason = "resume_missing"
	CloseReasonProviderUnavailable CloseReason = "provider_unavailable"
	CloseReasonInputRateLimit      CloseReason = "input_rate_limit"
	CloseReasonControlRateLimit    CloseReason = "control_rate_limit"
	CloseReasonDurationLimit       CloseReason = "duration_limit"
	CloseReasonSizeLimit           CloseReason = "size_limit"

	// 4401 internal standing reasons (all map to "unauthorized" externally).
	CloseReasonExpired                 CloseReason = "expired"
	CloseReasonRevoked                 CloseReason = "revoked"
	CloseReasonVerificationUnavailable CloseReason = "verification_unavailable"

	// Other standing reasons.
	CloseReasonForbidden          CloseReason = "forbidden"
	CloseReasonExperimentDisabled CloseReason = "experiment_disabled"

	// Lifecycle / normal / going away reasons.
	CloseReasonHelloTimeout            CloseReason = "hello_timeout"
	CloseReasonSuperseded              CloseReason = "superseded"
	CloseReasonIdleTimeout             CloseReason = "idle_timeout"
	CloseReasonIdleTimeoutInFlightTurn CloseReason = "idle_timeout_in_flight_turn"
	CloseReasonClientClose             CloseReason = "client_close"
	CloseReasonConfigChanged           CloseReason = "config_changed"
	CloseReasonServerShutdown          CloseReason = "server_shutdown"

	// Protocol / limits / internal reasons.
	CloseReasonProtocolError CloseReason = "protocol_error"
	CloseReasonMessageTooBig CloseReason = "message_too_big"
	CloseReasonInternalError CloseReason = "internal_error"

	// Pre-upgrade HTTP rejection reasons.
	CloseReasonHTTPMethodNotAllowed       CloseReason = "http_method_not_allowed"
	CloseReasonHTTPExperimentDisabled     CloseReason = "http_experiment_disabled"
	CloseReasonHTTPQueryRejected          CloseReason = "http_query_rejected"
	CloseReasonHTTPOriginRejected         CloseReason = "http_origin_rejected"
	CloseReasonHTTPUnauthorized           CloseReason = "http_unauthorized"
	CloseReasonHTTPForbidden              CloseReason = "http_forbidden"
	CloseReasonHTTPUpgradeRequired        CloseReason = "http_upgrade_required"
	CloseReasonHTTPSubprotocolUnsupported CloseReason = "http_subprotocol_unsupported"
	CloseReasonHTTPConcurrencyLimit       CloseReason = "http_concurrency_limit"
	CloseReasonHTTPUpgradeFailed          CloseReason = "http_upgrade_failed"

	// Transport / peer reasons.
	CloseReasonClientWSClose  CloseReason = "client_ws_close"
	CloseReasonTransportEOF   CloseReason = "transport_eof"
	CloseReasonTransportError CloseReason = "transport_error"
	CloseReasonUnknown        CloseReason = "unknown"
)

// SanitizeCloseReason returns r if it is in the closed CloseReason allowlist,
// and CloseReasonUnknown otherwise.
func SanitizeCloseReason(r CloseReason) CloseReason {
	switch r {
	case CloseReasonResumeMissing,
		CloseReasonProviderUnavailable,
		CloseReasonInputRateLimit,
		CloseReasonControlRateLimit,
		CloseReasonDurationLimit,
		CloseReasonSizeLimit,
		CloseReasonExpired,
		CloseReasonRevoked,
		CloseReasonVerificationUnavailable,
		CloseReasonForbidden,
		CloseReasonExperimentDisabled,
		CloseReasonHelloTimeout,
		CloseReasonSuperseded,
		CloseReasonIdleTimeout,
		CloseReasonIdleTimeoutInFlightTurn,
		CloseReasonClientClose,
		CloseReasonConfigChanged,
		CloseReasonServerShutdown,
		CloseReasonProtocolError,
		CloseReasonMessageTooBig,
		CloseReasonInternalError,
		CloseReasonHTTPMethodNotAllowed,
		CloseReasonHTTPExperimentDisabled,
		CloseReasonHTTPQueryRejected,
		CloseReasonHTTPOriginRejected,
		CloseReasonHTTPUnauthorized,
		CloseReasonHTTPForbidden,
		CloseReasonHTTPUpgradeRequired,
		CloseReasonHTTPSubprotocolUnsupported,
		CloseReasonHTTPConcurrencyLimit,
		CloseReasonHTTPUpgradeFailed,
		CloseReasonClientWSClose,
		CloseReasonTransportEOF,
		CloseReasonTransportError,
		CloseReasonUnknown:
		return r
	default:
		return CloseReasonUnknown
	}
}

// ExternalCloseReason maps an internal Hub CloseReason onto the wire/UI-safe
// external vocabulary. All three 4401 standing details (expired, revoked,
// verification_unavailable) collapse to "unauthorized" so private account
// standing details are never exposed externally.
func ExternalCloseReason(r CloseReason) string {
	switch SanitizeCloseReason(r) {
	case CloseReasonExpired, CloseReasonRevoked, CloseReasonVerificationUnavailable:
		return "unauthorized"
	case CloseReasonResumeMissing,
		CloseReasonProviderUnavailable,
		CloseReasonInputRateLimit,
		CloseReasonControlRateLimit,
		CloseReasonDurationLimit,
		CloseReasonSizeLimit,
		CloseReasonForbidden,
		CloseReasonExperimentDisabled,
		CloseReasonHelloTimeout,
		CloseReasonSuperseded,
		CloseReasonIdleTimeout,
		CloseReasonIdleTimeoutInFlightTurn,
		CloseReasonClientClose,
		CloseReasonConfigChanged,
		CloseReasonServerShutdown,
		CloseReasonProtocolError,
		CloseReasonMessageTooBig,
		CloseReasonInternalError:
		return string(r)
	case CloseReasonClientWSClose, CloseReasonTransportEOF, CloseReasonTransportError:
		return "network_close"
	default:
		return string(CloseReasonUnknown)
	}
}

// InitiatingSide identifies which party initiated a Voice Mode disconnect.
type InitiatingSide string

const (
	InitiatingSideServer  InitiatingSide = "server"
	InitiatingSideClient  InitiatingSide = "client"
	InitiatingSideNetwork InitiatingSide = "network"
	InitiatingSideUnknown InitiatingSide = "unknown"
)

// SanitizeInitiatingSide returns s if it is allowlisted, else InitiatingSideUnknown.
func SanitizeInitiatingSide(s InitiatingSide) InitiatingSide {
	switch s {
	case InitiatingSideServer, InitiatingSideClient, InitiatingSideNetwork, InitiatingSideUnknown:
		return s
	default:
		return InitiatingSideUnknown
	}
}

// DiagStage identifies a lifecycle stage in Voice Mode diagnostics.
type DiagStage string

const (
	DiagStageHTTPAdmit              DiagStage = "http.admit"
	DiagStageWSUpgrade              DiagStage = "ws.upgrade"
	DiagStageWSHelloRead            DiagStage = "ws.hello_read"
	DiagStageWSHelloValidate        DiagStage = "ws.hello_validate"
	DiagStageWSStandingCheck        DiagStage = "ws.standing_check"
	DiagStageWSSessionAttach        DiagStage = "ws.session_attach"
	DiagStageWSReadySent            DiagStage = "ws.ready_sent"
	DiagStageWSRecoverableError     DiagStage = "ws.recoverable_error"
	DiagStageWSClosed               DiagStage = "ws.closed"
	DiagStageCaptureAdmitted        DiagStage = "capture.admitted"
	DiagStageTurnProviderPlan       DiagStage = "turn.provider_plan"
	DiagStageTurnGrounding          DiagStage = "turn.grounding_verdict"
	DiagStageTurnDispatch           DiagStage = "turn.dispatch_outcome"
	DiagStageTurnComplete           DiagStage = "turn.complete"
	DiagStageReplyWakeReceived      DiagStage = "reply.wake_received"
	DiagStageReplyCatchupLoaded     DiagStage = "reply.catchup_loaded"
	DiagStageReplyResolved          DiagStage = "reply.resolved"
	DiagStageReplyQueuedOrHeld      DiagStage = "reply.queued_or_held"
	DiagStageReplyCardEnqueued      DiagStage = "reply.card_enqueued"
	DiagStageReplyCardWritten       DiagStage = "reply.card_written"
	DiagStageReplyPresentedWritten  DiagStage = "reply.presented_written"
	DiagStageReplyCueSynth          DiagStage = "reply.cue_synth"
	DiagStageReplyCueEmitted        DiagStage = "reply.cue_emitted"
	DiagStageReplyRender            DiagStage = "reply.render"
	DiagStageReplySpeechSynth       DiagStage = "reply.speech_synth"
	DiagStageReplyTranscriptVerify  DiagStage = "reply.transcript_verify"
	DiagStageReplyPlaybackStart     DiagStage = "reply.playback_start"
	DiagStageReplyFirstFrameSent    DiagStage = "reply.first_frame_sent"
	DiagStageReplyAcknowledged      DiagStage = "reply.acknowledged"
	DiagStageReplyPlayActionWritten DiagStage = "reply.play_action_written"
	DiagStageReplyPlayEligibility   DiagStage = "reply.play_eligibility"
	DiagStageReplyPlayResynth       DiagStage = "reply.play_resynth"
	DiagStageReplyPlayVerify        DiagStage = "reply.play_verify"
	DiagStageReplyPlayPlaybackStart DiagStage = "reply.play_playback_start"
	DiagStageReplyPlayTerminal      DiagStage = "reply.play_terminal"
	// DiagStageReplySpeechFeedback is emitted once the speech-failed error and
	// card have been written after a verification rejection; its duration is the
	// elapsed time from the rejection to that feedback.
	DiagStageReplySpeechFeedback DiagStage = "reply.speech_feedback"
	DiagStageUnknown             DiagStage = "unknown"
)

// SanitizeDiagStage returns s if it is allowlisted, else DiagStageUnknown.
func SanitizeDiagStage(s DiagStage) DiagStage {
	switch s {
	case DiagStageHTTPAdmit,
		DiagStageWSUpgrade,
		DiagStageWSHelloRead,
		DiagStageWSHelloValidate,
		DiagStageWSStandingCheck,
		DiagStageWSSessionAttach,
		DiagStageWSReadySent,
		DiagStageWSRecoverableError,
		DiagStageWSClosed,
		DiagStageCaptureAdmitted,
		DiagStageTurnProviderPlan,
		DiagStageTurnGrounding,
		DiagStageTurnDispatch,
		DiagStageTurnComplete,
		DiagStageReplyWakeReceived,
		DiagStageReplyCatchupLoaded,
		DiagStageReplyResolved,
		DiagStageReplyQueuedOrHeld,
		DiagStageReplyCardEnqueued,
		DiagStageReplyCardWritten,
		DiagStageReplyPresentedWritten,
		DiagStageReplyCueSynth,
		DiagStageReplyCueEmitted,
		DiagStageReplyRender,
		DiagStageReplySpeechSynth,
		DiagStageReplyTranscriptVerify,
		DiagStageReplyPlaybackStart,
		DiagStageReplyFirstFrameSent,
		DiagStageReplyAcknowledged,
		DiagStageReplyPlayActionWritten,
		DiagStageReplyPlayEligibility,
		DiagStageReplyPlayResynth,
		DiagStageReplyPlayVerify,
		DiagStageReplyPlayPlaybackStart,
		DiagStageReplyPlayTerminal,
		DiagStageReplySpeechFeedback,
		DiagStageUnknown:
		return s
	default:
		return DiagStageUnknown
	}
}

// SanitizeRenderOutcome returns outcome if it is one of the closed
// replyrender.Outcome categories, and "unknown" otherwise so free-form text can
// never enter Hub structured logs.
func SanitizeRenderOutcome(outcome string) string {
	switch replyrender.Outcome(outcome) {
	case replyrender.OutcomeSummarized,
		replyrender.OutcomeBypassedMissingLink,
		replyrender.OutcomeBypassedFullRead,
		replyrender.OutcomeBypassedVerbatimAsk,
		replyrender.OutcomeBypassedShortReply,
		replyrender.OutcomeFallbackUnconfigured,
		replyrender.OutcomeFallbackTimeout,
		replyrender.OutcomeFallbackRateLimited,
		replyrender.OutcomeFallbackBudgetCap,
		replyrender.OutcomeFallbackProviderErr,
		replyrender.OutcomeFallbackUnsafeOutput,
		replyrender.OutcomeFallbackExactTooLong:
		return outcome
	default:
		return "unknown"
	}
}

// DiagOutcome identifies the bounded outcome of a diagnostic stage event.
type DiagOutcome string

const (
	DiagOutcomeOK           DiagOutcome = "ok"
	DiagOutcomeRejected     DiagOutcome = "rejected"
	DiagOutcomeFailed       DiagOutcome = "failed"
	DiagOutcomeTimeout      DiagOutcome = "timeout"
	DiagOutcomeClosed       DiagOutcome = "closed"
	DiagOutcomeSkipped      DiagOutcome = "skipped"
	DiagOutcomeSuperseded   DiagOutcome = "superseded"
	DiagOutcomeRefused      DiagOutcome = "refused"
	DiagOutcomeSpeechFailed DiagOutcome = "speech_failed"
	DiagOutcomeDisconnected DiagOutcome = "disconnected"
	DiagOutcomeUnknown      DiagOutcome = "unknown"
)

// SanitizeDiagOutcome returns o if it is allowlisted, else DiagOutcomeUnknown.
func SanitizeDiagOutcome(o DiagOutcome) DiagOutcome {
	switch o {
	case DiagOutcomeOK,
		DiagOutcomeRejected,
		DiagOutcomeFailed,
		DiagOutcomeTimeout,
		DiagOutcomeClosed,
		DiagOutcomeSkipped,
		DiagOutcomeSuperseded,
		DiagOutcomeRefused,
		DiagOutcomeSpeechFailed,
		DiagOutcomeDisconnected,
		DiagOutcomeUnknown:
		return o
	default:
		return DiagOutcomeUnknown
	}
}

// DeliveryTrigger identifies how a reply delivery or playback attempt started.
type DeliveryTrigger string

const (
	DeliveryTriggerCatchup    DeliveryTrigger = "catchup"
	DeliveryTriggerLiveWake   DeliveryTrigger = "live_wake"
	DeliveryTriggerManualPlay DeliveryTrigger = "manual_play"
	DeliveryTriggerUnknown    DeliveryTrigger = "unknown"
)

// SanitizeDeliveryTrigger returns t if it is allowlisted, else DeliveryTriggerUnknown.
func SanitizeDeliveryTrigger(t DeliveryTrigger) DeliveryTrigger {
	switch t {
	case DeliveryTriggerCatchup, DeliveryTriggerLiveWake, DeliveryTriggerManualPlay, DeliveryTriggerUnknown:
		return t
	default:
		return DeliveryTriggerUnknown
	}
}

// HoldReason identifies why a delayed reply was held or queued on arrival.
type HoldReason string

const (
	HoldReasonNone           HoldReason = "none"
	HoldReasonAway           HoldReason = "away"
	HoldReasonUserSpeaking   HoldReason = "user_speaking"
	HoldReasonPlaybackActive HoldReason = "playback_active"
	HoldReasonTurnInFlight   HoldReason = "turn_in_flight"
	HoldReasonSynthActive    HoldReason = "synth_active"
	HoldReasonAwaitSelection HoldReason = "await_selection"
	HoldReasonUnknown        HoldReason = "unknown"
)

// SanitizeHoldReason returns r if it is allowlisted, else HoldReasonUnknown.
func SanitizeHoldReason(r HoldReason) HoldReason {
	switch r {
	case HoldReasonNone,
		HoldReasonAway,
		HoldReasonUserSpeaking,
		HoldReasonPlaybackActive,
		HoldReasonTurnInFlight,
		HoldReasonSynthActive,
		HoldReasonAwaitSelection,
		HoldReasonUnknown:
		return r
	default:
		return HoldReasonUnknown
	}
}

// PlaybackKindDiag distinguishes cue vs spoken reply playback in diagnostics.
type PlaybackKindDiag string

const (
	PlaybackKindDiagCue     PlaybackKindDiag = "cue"
	PlaybackKindDiagReply   PlaybackKindDiag = "reply"
	PlaybackKindDiagReceipt PlaybackKindDiag = "receipt"
	PlaybackKindDiagNone    PlaybackKindDiag = "none"
	PlaybackKindDiagUnknown PlaybackKindDiag = "unknown"
)

// SanitizePlaybackKindDiag returns k if allowlisted, else PlaybackKindDiagUnknown.
func SanitizePlaybackKindDiag(k PlaybackKindDiag) PlaybackKindDiag {
	switch k {
	case PlaybackKindDiagCue, PlaybackKindDiagReply, PlaybackKindDiagReceipt, PlaybackKindDiagNone, PlaybackKindDiagUnknown:
		return k
	default:
		return PlaybackKindDiagUnknown
	}
}

// PlayRefusalReason identifies why an explicit Play gesture was refused.
type PlayRefusalReason string

const (
	PlayRefusalNone             PlayRefusalReason = "none"
	PlayRefusalActiveInput      PlayRefusalReason = "active_input"
	PlayRefusalActivePlayback   PlayRefusalReason = "active_playback"
	PlayRefusalActiveSynth      PlayRefusalReason = "active_synth"
	PlayRefusalDisconnected     PlayRefusalReason = "disconnected"
	PlayRefusalNotReconciled    PlayRefusalReason = "not_reconciled"
	PlayRefusalStandingDenied   PlayRefusalReason = "standing_denied"
	PlayRefusalReplyNotFound    PlayRefusalReason = "reply_not_found"
	PlayRefusalAlreadyCompleted PlayRefusalReason = "already_completed"
	PlayRefusalUnknown          PlayRefusalReason = "unknown"
)

// SanitizePlayRefusalReason returns r if allowlisted, else PlayRefusalUnknown.
func SanitizePlayRefusalReason(r PlayRefusalReason) PlayRefusalReason {
	switch r {
	case PlayRefusalNone,
		PlayRefusalActiveInput,
		PlayRefusalActivePlayback,
		PlayRefusalActiveSynth,
		PlayRefusalDisconnected,
		PlayRefusalNotReconciled,
		PlayRefusalStandingDenied,
		PlayRefusalReplyNotFound,
		PlayRefusalAlreadyCompleted,
		PlayRefusalUnknown:
		return r
	default:
		return PlayRefusalUnknown
	}
}

// ReplyAckOutcome identifies whether a reply acknowledgment was observed.
type ReplyAckOutcome string

const (
	ReplyAckOutcomeOK      ReplyAckOutcome = "ok"
	ReplyAckOutcomeUnknown ReplyAckOutcome = "unknown"
)

// SanitizeErrorCode maps a voiceproto.ErrorCode onto the closed-set safe code
// vocabulary, returning "unknown" for unmapped values.
func SanitizeErrorCode(code voiceproto.ErrorCode) string {
	switch code {
	case voiceproto.ErrCodeInvalidMessage,
		voiceproto.ErrCodeStaleEpoch,
		voiceproto.ErrCodeStaleGeneration,
		voiceproto.ErrCodeNotReconciled,
		voiceproto.ErrCodeCreditExceeded,
		voiceproto.ErrCodeProviderError,
		voiceproto.ErrCodeSpeechFailed,
		voiceproto.ErrCodeSessionNotFound,
		voiceproto.ErrCodePolicyViolation,
		voiceproto.ErrCodeUnauthorized,
		voiceproto.ErrCodeForbidden,
		voiceproto.ErrCodeExperimentDisabled,
		voiceproto.ErrCodeConfigChanged:
		return string(code)
	default:
		return "unknown"
	}
}

// SanitizeErrorStage maps a voiceproto.ErrorStage onto the closed-set safe
// stage vocabulary, returning "unknown" when empty or unmapped.
func SanitizeErrorStage(stage voiceproto.ErrorStage) string {
	switch stage {
	case voiceproto.ErrorStagePlanning,
		voiceproto.ErrorStageDispatch,
		voiceproto.ErrorStageReceiptResponse,
		voiceproto.ErrorStageSpeechSynthesis,
		voiceproto.ErrorStageTurnBusy,
		voiceproto.ErrorStageTurnNotExecuted:
		return string(stage)
	default:
		return "unknown"
	}
}

// SanitizeCardPlaybackState maps a CardPlaybackState onto the closed-set safe
// playback state vocabulary.
func SanitizeCardPlaybackState(state voiceproto.CardPlaybackState) string {
	switch state {
	case voiceproto.CardPlaybackPending,
		voiceproto.CardPlaybackQueued,
		voiceproto.CardPlaybackPlaying,
		voiceproto.CardPlaybackInterrupted,
		voiceproto.CardPlaybackCompleted,
		voiceproto.CardPlaybackSpeechFailed:
		return string(state)
	default:
		return "unknown"
	}
}

// SpeechFailedReason is the closed-set reason enum for speech_failed outcomes.
type SpeechFailedReason string

const (
	SpeechFailedSynthesisFailed       SpeechFailedReason = "synthesis_failed"
	SpeechFailedTranscriptMissing     SpeechFailedReason = "transcript_missing"
	SpeechFailedTranscriptPartial     SpeechFailedReason = "transcript_partial"
	SpeechFailedTranscriptDense       SpeechFailedReason = "transcript_dense"
	SpeechFailedTranscriptMismatch    SpeechFailedReason = "transcript_mismatch"
	SpeechFailedPlaybackStartFailed   SpeechFailedReason = "playback_start_failed"
	SpeechFailedBrowserPlaybackFailed SpeechFailedReason = "browser_playback_failed"
	SpeechFailedUnknown               SpeechFailedReason = "unknown"
)

// SanitizeMismatchSubreason returns the closed-set content-free mismatch
// subreason, or "unknown" for anything else.
func SanitizeMismatchSubreason(r string) string {
	switch speech.MismatchSubreason(r) {
	case speech.MismatchApprovedEmpty, speech.MismatchNumbers, speech.MismatchPolarity,
		speech.MismatchMarker, speech.MismatchAttributionPrefix, speech.MismatchExtraTrailing,
		speech.MismatchSymbols, speech.MismatchSegmentation, speech.MismatchLength,
		speech.MismatchDivergent, speech.MismatchOther,
		speech.PartialTailMissing, speech.PartialHeadMissing, speech.PartialLeadingExtra, speech.PartialEndsDiffer:
		return r
	default:
		return "unknown"
	}
}

// SanitizeSpeechFailedReason returns r if it is allowlisted, else SpeechFailedUnknown.
func SanitizeSpeechFailedReason(r SpeechFailedReason) SpeechFailedReason {
	switch r {
	case SpeechFailedSynthesisFailed,
		SpeechFailedTranscriptMissing,
		SpeechFailedTranscriptPartial,
		SpeechFailedTranscriptDense,
		SpeechFailedTranscriptMismatch,
		SpeechFailedPlaybackStartFailed,
		SpeechFailedBrowserPlaybackFailed,
		SpeechFailedUnknown:
		return r
	default:
		return SpeechFailedUnknown
	}
}

// classifyReadClose maps a WebSocket read or transport error to a safe
// (wsCode, CloseReason, InitiatingSide) tuple without ever inspecting or
// emitting raw error strings.
func classifyReadClose(err error) (int, CloseReason, InitiatingSide) {
	if err == nil {
		return 0, CloseReasonUnknown, InitiatingSideUnknown
	}
	if errors.Is(err, websocket.ErrReadLimit) {
		return websocket.CloseMessageTooBig, CloseReasonMessageTooBig, InitiatingSideServer
	}
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		if closeErr.Code == websocket.CloseAbnormalClosure {
			return websocket.CloseAbnormalClosure, CloseReasonTransportEOF, InitiatingSideNetwork
		}
		return closeErr.Code, CloseReasonClientWSClose, InitiatingSideClient
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return websocket.CloseAbnormalClosure, CloseReasonTransportEOF, InitiatingSideNetwork
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return websocket.CloseAbnormalClosure, CloseReasonTransportError, InitiatingSideNetwork
	}
	return 0, CloseReasonUnknown, InitiatingSideUnknown
}

func diagBuildID() string {
	commit := strings.TrimSpace(version.GetCommit())
	if commit != "" && commit != "unknown" {
		if len(commit) > 8 {
			return commit[:8]
		}
		return commit
	}
	short := strings.TrimSpace(version.Short())
	if short != "" && short != "dev" {
		return short
	}
	return "unknown"
}

// connDiagTracker maintains per-connection content-free diagnostic state and
// emits structured slog events for a single WebSocket upgrade attempt.
type connDiagTracker struct {
	mu sync.Mutex
	// emitMu makes seq/timestamp allocation and the log write one critical
	// section so lines reach the logger in seq order. Acquired before mu.
	emitMu       sync.Mutex
	logger       *slog.Logger
	connRef      string
	build        string
	connStart    time.Time
	clock        func() time.Time
	seq          atomic.Uint64
	userID       string
	sessionID    string
	priorConnRef string
	clientKind   string
	subprotocol  string
	diagV1       bool
	stage        DiagStage

	closeRecorded  bool
	closeLogged    bool
	wsCloseCode    int
	closeReason    CloseReason
	initiatingSide InitiatingSide
	closedByServer bool
	cleanClose     bool
	closeStage     DiagStage

	replyTriggers        map[string]DeliveryTrigger
	activePlayRef        map[string]string
	activePlayTermLogged map[string]bool
}

func newConnDiagTracker(logger *slog.Logger, clock func() time.Time) *connDiagTracker {
	if logger == nil {
		logger = slog.Default()
	}
	if clock == nil {
		clock = time.Now
	}
	return &connDiagTracker{
		logger:    logger,
		connRef:   newConnRef(),
		build:     diagBuildID(),
		connStart: clock(),
		clock:     clock,
		userID:    "unauthenticated",
		stage:     DiagStageHTTPAdmit,
	}
}

func (d *connDiagTracker) ConnRef() string { return d.connRef }

func (d *connDiagTracker) nextSeq() uint64 { return d.seq.Add(1) }

func (d *connDiagTracker) elapsedMs() int64 {
	ms := d.clock().Sub(d.connStart).Milliseconds()
	if ms < 0 {
		return 0
	}
	return ms
}

func (d *connDiagTracker) SetUserID(userID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if strings.TrimSpace(userID) != "" {
		d.userID = userID
	}
}

func (d *connDiagTracker) SetSubprotocol(subprotocol string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.subprotocol = subprotocol
}

func (d *connDiagTracker) SetStage(stage DiagStage) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stage = SanitizeDiagStage(stage)
}

func (d *connDiagTracker) Stage() DiagStage {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stage
}

func (d *connDiagTracker) SetHello(clientKind string, diagV1 bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.clientKind = clientKind
	d.diagV1 = diagV1
}

func (d *connDiagTracker) DiagV1() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.diagV1
}

func (d *connDiagTracker) SetSession(sessionID, priorConnRef string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sessionID = sessionID
	d.priorConnRef = priorConnRef
}

// RecordClose records the first close cause observed for this connection.
// Subsequent calls are ignored so teardown errors never overwrite the root cause.
func (d *connDiagTracker) RecordClose(stage DiagStage, wsCode int, reason CloseReason, side InitiatingSide, closedByServer, cleanClose bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closeRecorded {
		return
	}
	d.closeRecorded = true
	if stage != "" {
		d.closeStage = SanitizeDiagStage(stage)
	} else {
		d.closeStage = d.stage
	}
	d.wsCloseCode = wsCode
	d.closeReason = SanitizeCloseReason(reason)
	d.initiatingSide = SanitizeInitiatingSide(side)
	d.closedByServer = closedByServer
	d.cleanClose = cleanClose
}

// LogHTTPRejected emits a structured content-free log for a pre-upgrade HTTP
// rejection or failed WebSocket upgrade.
func (d *connDiagTracker) LogHTTPRejected(stage DiagStage, httpStatus int, reason CloseReason) {
	d.mu.Lock()
	userID := d.userID
	d.mu.Unlock()

	outcome := DiagOutcomeRejected
	if stage == DiagStageWSUpgrade {
		outcome = DiagOutcomeFailed
	}

	httpStatusAttr := any("unknown")
	if httpStatus > 0 {
		httpStatusAttr = httpStatus
	}

	d.emitMu.Lock()
	defer d.emitMu.Unlock()
	d.logger.Info("voice.http.rejected",
		"schema_version", 1,
		"source", "hub",
		"seq", d.nextSeq(),
		"component", "voice.handler",
		"build", d.build,
		"conn_ref", d.connRef,
		"ts_utc", d.clock().UTC().Format(time.RFC3339Nano),
		"elapsed_ms", d.elapsedMs(),
		"user_id", userID,
		"stage", string(SanitizeDiagStage(stage)),
		"outcome", string(outcome),
		"http_status", httpStatusAttr,
		"close_reason", string(SanitizeCloseReason(reason)),
		"initiating_side", string(InitiatingSideServer),
	)
}

// LogReady emits a structured content-free log once session.ready is flushed.
func (d *connDiagTracker) LogReady(epoch uint64, resumed bool) {
	d.mu.Lock()
	userID := d.userID
	sessionID := d.sessionID
	priorConnRef := d.priorConnRef
	clientKind := d.clientKind
	subprotocol := d.subprotocol
	diagV1 := d.diagV1
	d.stage = DiagStageWSReadySent
	d.mu.Unlock()

	d.emitMu.Lock()
	defer d.emitMu.Unlock()
	attrs := []any{
		"schema_version", 1,
		"source", "hub",
		"seq", d.nextSeq(),
		"component", "voice.handler",
		"build", d.build,
		"conn_ref", d.connRef,
		"ts_utc", d.clock().UTC().Format(time.RFC3339Nano),
		"elapsed_ms", d.elapsedMs(),
		"user_id", userID,
		"session_id", sessionID,
		"stage", string(DiagStageWSReadySent),
		"outcome", string(DiagOutcomeOK),
		"client_kind", clientKind,
		"epoch", epoch,
		"subprotocol", subprotocol,
		"diag_v1", diagV1,
		"resumed", resumed,
	}
	if priorConnRef != "" {
		attrs = append(attrs, "prior_conn_ref", priorConnRef)
	}
	d.logger.Info("voice.conn.ready", attrs...)
}

// LogClose emits the single terminal structured content-free close event for
// this connection (pre-hello, pre-attach, or post-ready).
func (d *connDiagTracker) LogClose() {
	d.mu.Lock()
	if d.closeLogged {
		d.mu.Unlock()
		return
	}
	d.closeLogged = true
	userID := d.userID
	sessionID := d.sessionID
	priorConnRef := d.priorConnRef
	clientKind := d.clientKind
	subprotocol := d.subprotocol
	diagV1 := d.diagV1
	stage := d.stage
	wsCode := d.wsCloseCode
	reason := d.closeReason
	side := d.initiatingSide
	closedByServer := d.closedByServer
	cleanClose := d.cleanClose
	if d.closeRecorded {
		stage = d.closeStage
	} else {
		reason = CloseReasonUnknown
		side = InitiatingSideUnknown
	}
	d.mu.Unlock()

	outcome := DiagOutcomeClosed
	switch reason {
	case CloseReasonHelloTimeout, CloseReasonIdleTimeout, CloseReasonIdleTimeoutInFlightTurn:
		outcome = DiagOutcomeTimeout
	}

	d.emitMu.Lock()
	defer d.emitMu.Unlock()
	attrs := []any{
		"schema_version", 1,
		"source", "hub",
		"seq", d.nextSeq(),
		"component", "voice.handler",
		"build", d.build,
		"conn_ref", d.connRef,
		"ts_utc", d.clock().UTC().Format(time.RFC3339Nano),
		"elapsed_ms", d.elapsedMs(),
		"user_id", userID,
		"stage", string(SanitizeDiagStage(stage)),
		"outcome", string(outcome),
		"ws_close_code", wsCode,
		"close_reason", string(SanitizeCloseReason(reason)),
		"initiating_side", string(SanitizeInitiatingSide(side)),
		"closed_by_server", closedByServer,
		"clean_close", cleanClose,
		"diag_v1", diagV1,
	}
	if sessionID != "" {
		attrs = append(attrs, "session_id", sessionID)
	}
	if priorConnRef != "" {
		attrs = append(attrs, "prior_conn_ref", priorConnRef)
	}
	if clientKind != "" {
		attrs = append(attrs, "client_kind", clientKind)
	}
	if subprotocol != "" {
		attrs = append(attrs, "subprotocol", subprotocol)
	}
	d.logger.Info("voice.conn.closed", attrs...)
}

func (d *connDiagTracker) SetReplyTrigger(messageID string, trigger DeliveryTrigger) {
	if messageID == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.replyTriggers == nil {
		d.replyTriggers = make(map[string]DeliveryTrigger)
	}
	d.replyTriggers[messageID] = SanitizeDeliveryTrigger(trigger)
}

func (d *connDiagTracker) ReplyTrigger(messageID string) DeliveryTrigger {
	d.mu.Lock()
	defer d.mu.Unlock()
	if t, ok := d.replyTriggers[messageID]; ok {
		return t
	}
	return DeliveryTriggerUnknown
}

func (d *connDiagTracker) BeginPlay(messageID, playRef string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.activePlayRef == nil {
		d.activePlayRef = make(map[string]string)
	}
	if d.activePlayTermLogged == nil {
		d.activePlayTermLogged = make(map[string]bool)
	}
	d.activePlayRef[messageID] = playRef
	d.activePlayTermLogged[messageID] = false
	if d.replyTriggers == nil {
		d.replyTriggers = make(map[string]DeliveryTrigger)
	}
	d.replyTriggers[messageID] = DeliveryTriggerManualPlay
}

func (d *connDiagTracker) HasActivePlay(messageID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.activePlayRef[messageID]
	return ok
}

func (d *connDiagTracker) EndPlay(messageID string) (playRef string, terminalLogged bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	playRef = d.activePlayRef[messageID]
	terminalLogged = d.activePlayTermLogged[messageID]
	delete(d.activePlayRef, messageID)
	delete(d.activePlayTermLogged, messageID)
	return playRef, terminalLogged
}

func (d *connDiagTracker) baseAttrs(component string, stage DiagStage, outcome DiagOutcome) []any {
	d.mu.Lock()
	userID := d.userID
	sessionID := d.sessionID
	priorConnRef := d.priorConnRef
	d.mu.Unlock()

	attrs := []any{
		"schema_version", 1,
		"source", "hub",
		"seq", d.nextSeq(),
		"component", component,
		"build", d.build,
		"conn_ref", d.connRef,
		"ts_utc", d.clock().UTC().Format(time.RFC3339Nano),
		"elapsed_ms", d.elapsedMs(),
		"user_id", userID,
		"stage", string(SanitizeDiagStage(stage)),
		"outcome", string(SanitizeDiagOutcome(outcome)),
	}
	if sessionID != "" {
		attrs = append(attrs, "session_id", sessionID)
	}
	if priorConnRef != "" {
		attrs = append(attrs, "prior_conn_ref", priorConnRef)
	}
	return attrs
}

// LogTurnAdmitted emits a structured content-free event when InputStartMessage
// is admitted with a newly allocated 128-bit turn_ref.
func (d *connDiagTracker) LogTurnAdmitted(turnRef string) {
	d.LogTurnAdmittedLinked(turnRef, "")
}

// LogTurnAdmittedLinked is LogTurnAdmitted for a turn that answers an open
// clarification: linkedTurnRef is the turn_ref of the request that started it.
func (d *connDiagTracker) LogTurnAdmittedLinked(turnRef, linkedTurnRef string) {
	d.emitMu.Lock()
	defer d.emitMu.Unlock()
	attrs := d.baseAttrs("voice.handler", DiagStageCaptureAdmitted, DiagOutcomeOK)
	attrs = append(attrs, "turn_ref", turnRef)
	if linkedTurnRef != "" {
		attrs = append(attrs, "linked_turn_ref", linkedTurnRef)
	}
	d.logger.Info("voice.turn.admitted", attrs...)
}

// ActivePlayRef returns the in-flight play attempt reference for messageID, or "".
func (d *connDiagTracker) ActivePlayRef(messageID string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.activePlayRef[messageID]
}

// LogTurnDiag emits one strictly content-free per-turn diagnostic event. Every
// attribute value is a member of a closed enum; turnRef is the opaque reference
// joining it to the turn's capture, response, caption and error events.
func (d *connDiagTracker) LogTurnDiag(turnRef string, ev voiceproto.TurnDiagEvent) {
	stage := DiagStageTurnComplete
	switch ev.Stage {
	case voiceproto.TurnDiagStageProviderPlan:
		stage = DiagStageTurnProviderPlan
	case voiceproto.TurnDiagStageGrounding:
		stage = DiagStageTurnGrounding
	case voiceproto.TurnDiagStageDispatch:
		stage = DiagStageTurnDispatch
	}
	d.emitMu.Lock()
	defer d.emitMu.Unlock()
	attrs := d.baseAttrs("voice.session", stage, DiagOutcomeOK)
	if turnRef != "" {
		attrs = append(attrs, "turn_ref", turnRef)
	}
	attrs = append(attrs,
		"provider", string(voiceproto.SanitizeTurnDiagProvider(string(ev.Provider))),
		"input_category", string(sanitizeTurnInputCategory(ev.InputCategory)),
		"proposed_op", string(sanitizeTurnOp(ev.ProposedOp)),
	)
	if g := ev.Grounding; g != nil {
		attrs = append(attrs,
			"ground_intent", string(sanitizeGroundCheck(g.Intent)),
			"ground_recipient", string(sanitizeGroundCheck(g.Recipient)),
			"ground_body", string(sanitizeGroundCheck(g.Body)),
			"ground_evidence", string(sanitizeGroundCheck(g.Evidence)),
			"ground_denial", string(sanitizeGroundDenial(g.Denial)),
		)
	}
	switch ev.Stage {
	case voiceproto.TurnDiagStageDispatch:
		attrs = append(attrs, "dispatch_outcome", string(sanitizeDispatchOutcome(ev.DispatchOutcome)))
		if ev.Receipt != "" {
			attrs = append(attrs, "receipt_class", string(sanitizeReceiptClass(ev.Receipt)))
		}
	case voiceproto.TurnDiagStageComplete:
		attrs = append(attrs,
			"executed_op", string(sanitizeTurnOp(ev.ExecutedOp)),
			"turn_status", string(sanitizeTurnStatus(ev.Status)),
		)
		if ev.DispatchOutcome != "" {
			attrs = append(attrs, "dispatch_outcome", string(sanitizeDispatchOutcome(ev.DispatchOutcome)))
		}
		if ev.Receipt != "" {
			attrs = append(attrs, "receipt_class", string(sanitizeReceiptClass(ev.Receipt)))
		}
	}
	d.logger.Info("voice.turn.diag", attrs...)
}

// LogCatchupLoaded emits a structured content-free event after initial pending
// replies are loaded on connect/reconnect.
func (d *connDiagTracker) LogCatchupLoaded(pendingCount int) {
	d.emitMu.Lock()
	defer d.emitMu.Unlock()
	attrs := d.baseAttrs("voice.handler", DiagStageReplyCatchupLoaded, DiagOutcomeOK)
	attrs = append(attrs,
		"delivery_trigger", string(DeliveryTriggerCatchup),
		"pending_count_state", "ok",
		"pending_count", pendingCount,
	)
	d.logger.Info("voice.reply.event", attrs...)
}

// LogReplyWakeReceived emits a structured content-free event when a live wake
// arrives on replyWakeCh.
func (d *connDiagTracker) LogReplyWakeReceived(replyRef string) {
	d.emitMu.Lock()
	defer d.emitMu.Unlock()
	attrs := d.baseAttrs("voice.handler", DiagStageReplyWakeReceived, DiagOutcomeOK)
	attrs = append(attrs,
		"delivery_trigger", string(DeliveryTriggerLiveWake),
		"reply_ref", replyRef,
	)
	d.logger.Info("voice.reply.event", attrs...)
}

// LogReplyStage emits a structured content-free reply lifecycle event.
func (d *connDiagTracker) LogReplyStage(
	component string,
	stage DiagStage,
	outcome DiagOutcome,
	trigger DeliveryTrigger,
	replyRef string,
	linkedTurnRef string,
	playRef string,
	extra ...any,
) {
	d.emitMu.Lock()
	defer d.emitMu.Unlock()
	attrs := d.baseAttrs(component, stage, outcome)
	attrs = append(attrs, "delivery_trigger", string(SanitizeDeliveryTrigger(trigger)))
	if replyRef != "" {
		attrs = append(attrs, "reply_ref", replyRef)
	}
	if linkedTurnRef != "" {
		attrs = append(attrs, "linked_turn_ref", linkedTurnRef)
	}
	if playRef != "" {
		attrs = append(attrs, "play_ref", playRef)
	}
	attrs = append(attrs, extra...)
	d.logger.Info("voice.reply.event", attrs...)
}

// LogSessionReplyEvent translates an observational voiceproto.ReplyDiagEvent
// into a strictly sanitized, content-free Hub structured log entry.
func (d *connDiagTracker) LogSessionReplyEvent(ev voiceproto.ReplyDiagEvent, replyRef, linkedTurnRef string) {
	stage := SanitizeDiagStage(DiagStage(ev.Stage))
	outcome := SanitizeDiagOutcome(DiagOutcome(ev.Outcome))

	d.mu.Lock()
	trigger := DeliveryTriggerUnknown
	if ev.ManualPlay {
		trigger = DeliveryTriggerManualPlay
	} else if t, ok := d.replyTriggers[ev.MessageID]; ok {
		trigger = t
	}
	playRef := ""
	if ev.ManualPlay {
		playRef = d.activePlayRef[ev.MessageID]
		if stage == DiagStageReplyPlayTerminal {
			delete(d.activePlayRef, ev.MessageID)
			delete(d.activePlayTermLogged, ev.MessageID)
		}
	}
	d.mu.Unlock()

	var extra []any
	if ev.HoldReason != "" {
		extra = append(extra, "hold_reason", string(SanitizeHoldReason(HoldReason(ev.HoldReason))))
	}
	if ev.PlaybackKind != "" {
		extra = append(extra, "playback_kind", string(SanitizePlaybackKindDiag(PlaybackKindDiag(ev.PlaybackKind))))
	}
	if ev.SpeechFailedReason != "" {
		extra = append(extra, "speech_failed_reason", string(SanitizeSpeechFailedReason(SpeechFailedReason(ev.SpeechFailedReason))))
	}
	if ev.MismatchSubreason != "" {
		extra = append(extra, "mismatch_subreason", string(SanitizeMismatchSubreason(ev.MismatchSubreason)))
	}
	if sh := ev.TranscriptShape; sh != nil {
		extra = append(extra,
			"transcript_deltas", sh.Deltas,
			"transcript_late_deltas", sh.LateDeltas,
			"transcript_spaced_deltas", sh.SpacedDeltas,
			"transcript_tight_boundaries", sh.TightBoundaries,
		)
	}
	if ev.PlayRefusalReason != "" {
		extra = append(extra, "play_refusal_reason", string(SanitizePlayRefusalReason(PlayRefusalReason(ev.PlayRefusalReason))))
	}
	if stage == DiagStageReplyRender {
		extra = append(extra,
			"render_outcome", SanitizeRenderOutcome(ev.RenderOutcome),
			"model_invoked", ev.RenderModelInvoked,
			"prompt_tokens", ev.RenderPromptTokens,
			"output_tokens", ev.RenderOutputTokens,
			"total_tokens", ev.RenderTotalTokens,
			"estimated_cost_micro_usd", ev.RenderEstimatedCostMicroUSD,
		)
	}
	switch ev.DurationState {
	case "ok":
		extra = append(extra, "stage_duration_state", "ok", "stage_duration_ms", ev.DurationMs)
	case "skipped":
		extra = append(extra, "stage_duration_state", "skipped")
	case "unknown":
		extra = append(extra, "stage_duration_state", "unknown")
	}
	if stage == DiagStageReplyPlayTerminal {
		ack := ReplyAckOutcomeUnknown
		if outcome == DiagOutcomeOK {
			// Playback has started; terminal ack arrives asynchronously via playback.ack.
			ack = ReplyAckOutcomeUnknown
		}
		extra = append(extra, "reply_ack", string(ack))
	}

	d.LogReplyStage("voice.session", stage, outcome, trigger, replyRef, linkedTurnRef, playRef, extra...)
}

// LogRecoverableError emits a structured content-free log for any recoverable
// session.error written while the WebSocket remains open (ws_closed=false).
func (d *connDiagTracker) LogRecoverableError(
	code voiceproto.ErrorCode,
	errStage voiceproto.ErrorStage,
	sfReason SpeechFailedReason,
	turnRef string,
	replyRef string,
) {
	d.emitMu.Lock()
	defer d.emitMu.Unlock()
	attrs := d.baseAttrs("voice.handler", DiagStageWSRecoverableError, DiagOutcomeFailed)
	attrs = append(attrs,
		"ws_closed", false,
		"recoverable", true,
		"error_code", SanitizeErrorCode(code),
		"error_stage", SanitizeErrorStage(errStage),
	)
	if code == voiceproto.ErrCodeSpeechFailed {
		attrs = append(attrs, "speech_failed_reason", string(SanitizeSpeechFailedReason(sfReason)))
	} else {
		attrs = append(attrs, "root_cause", "unknown")
	}
	if turnRef != "" {
		attrs = append(attrs, "turn_ref", turnRef)
	}
	if replyRef != "" {
		attrs = append(attrs, "reply_ref", replyRef)
	}
	d.logger.Info("voice.ws.recoverable_error", attrs...)
}
