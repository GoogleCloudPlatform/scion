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

// Package voiceproto defines the versioned v1 Voice Mode session protocol,
// binary audio frame codec, deterministic provider simulator, and delayed-reply
// test harness.
package voiceproto

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

const (
	// ProtocolVersion is the current Voice Mode control and media protocol version.
	ProtocolVersion = 1

	// DefaultCreditWindowFrames is the initial bounded playback credit window
	// (12 frames = 240ms at 20ms/frame).
	DefaultCreditWindowFrames = 12
	// MinCreditWindowFrames is the smallest valid playback credit window.
	MinCreditWindowFrames = 1
	// MaxCreditWindowFrames is the largest valid playback credit window.
	MaxCreditWindowFrames = 64

	// DefaultFrameDurationMs is the default audio frame duration in milliseconds.
	DefaultFrameDurationMs = 20
	// MinFrameDurationMs is the smallest negotiable frame duration.
	MinFrameDurationMs = 10
	// MaxFrameDurationMs is the largest negotiable frame duration.
	MaxFrameDurationMs = 60

	// DefaultSampleRateHz is the default PCM16 sample rate.
	DefaultSampleRateHz = 24000
	// DefaultChannels is mono audio.
	DefaultChannels = 1

	// DefaultIdleTimeoutMs is the default bounded session idle timeout (5m).
	DefaultIdleTimeoutMs = 300000
	// MinIdleTimeoutMs is the shortest valid idle timeout.
	MinIdleTimeoutMs = 1000
	// MaxIdleTimeoutMs is the longest valid idle timeout (10m).
	MaxIdleTimeoutMs = 600000
	// IdlePlaybackGraceMs bounds how long reply playback that started before
	// the idle deadline may outlast it. It never extends authorization or
	// session expiry, which are enforced independently of the idle timeout.
	IdlePlaybackGraceMs = 5000

	// MaxCursorIDs bounds the number of IDs in PlaybackCursor slices.
	MaxCursorIDs = 256
	// MaxIdentifierLen bounds protocol identifier and view string lengths.
	MaxIdentifierLen = 128
	// MaxReasonLen bounds client-supplied close/cancel reason lengths.
	MaxReasonLen = 512
	// MaxDraftBodyBytes bounds user-edited or user-composed draft message bodies.
	MaxDraftBodyBytes = 4096
	// MaxDraftActions bounds the actions list in draft.update.
	MaxDraftActions = 8
)

// MessageType identifies a v1 control envelope on the Voice Mode WebSocket.
type MessageType string

const (
	// Client -> Hub control messages.
	TypeSessionHello   MessageType = "session.hello"
	TypeInputStart     MessageType = "input.start"
	TypeInputEnd       MessageType = "input.end"
	TypePlaybackAck    MessageType = "playback.ack"
	TypePlaybackClaim  MessageType = "playback.claim"
	TypeCardAction     MessageType = "card.action"
	TypeDraftAction    MessageType = "draft.action"
	TypeActivityUpdate MessageType = "activity.update"
	TypeAppReadiness   MessageType = "app.readiness"
	TypeRecapPresented MessageType = "recap.presented"
	TypeSessionCancel  MessageType = "session.cancel"
	TypeSessionSilence MessageType = "session.silence"

	// Bidirectional control messages.
	TypeSessionClose MessageType = "session.close"

	// Hub -> Client control messages.
	TypeSessionReady      MessageType = "session.ready"
	TypeSessionHelp       MessageType = "session.help"
	TypeTurnCommitted     MessageType = "turn.committed"
	TypeToolResult        MessageType = "tool.result"
	TypeReplyCard         MessageType = "reply.card"
	TypeDraftUpdate       MessageType = "draft.update"
	TypeReplyStateChanged MessageType = "reply.state_changed"
	TypePlaybackStart     MessageType = "playback.start"
	TypePlaybackEnd       MessageType = "playback.end"
	TypePlaybackLease     MessageType = "playback.lease"
	TypeCaptionUpdate     MessageType = "caption.update"
	TypeSessionError      MessageType = "session.error"
	TypeMemoryStatus      MessageType = "memory.status"
	TypeMemoryProposal    MessageType = "memory.proposal"
	TypeMemoryInvalidated MessageType = "memory.invalidated"
	TypeProactiveCard     MessageType = "proactive.card"
	TypeProactiveDigest   MessageType = "proactive.digest"
	TypeAppReadinessAck   MessageType = "app.readiness.ack"
)

// ClientKind identifies the connecting client surface.
type ClientKind string

const (
	ClientKindWeb ClientKind = "web"
	ClientKindCLI ClientKind = "cli"
)

// AudioEncoding identifies the wire audio encoding.
type AudioEncoding string

const (
	AudioEncodingPCM16 AudioEncoding = "pcm16"
)

// AudioFormat describes negotiated audio parameters.
type AudioFormat struct {
	Encoding        AudioEncoding `json:"encoding"`
	SampleRateHz    int           `json:"sample_rate_hz"`
	Channels        int           `json:"channels"`
	FrameDurationMs int           `json:"frame_duration_ms"`
}

// Validate checks that AudioFormat fields are within supported v1 bounds.
func (f AudioFormat) Validate() error {
	if f.Encoding != AudioEncodingPCM16 {
		return fmt.Errorf("unsupported audio encoding %q", f.Encoding)
	}
	if f.SampleRateHz != 16000 && f.SampleRateHz != 24000 && f.SampleRateHz != 48000 {
		return fmt.Errorf("unsupported sample_rate_hz %d", f.SampleRateHz)
	}
	if f.Channels != 1 {
		return fmt.Errorf("unsupported channels %d (must be 1)", f.Channels)
	}
	if f.FrameDurationMs < MinFrameDurationMs || f.FrameDurationMs > MaxFrameDurationMs {
		return fmt.Errorf("frame_duration_ms %d out of range [%d,%d]", f.FrameDurationMs, MinFrameDurationMs, MaxFrameDurationMs)
	}
	return nil
}

// SamplesPerFrame returns the number of PCM samples in a single frame.
func (f AudioFormat) SamplesPerFrame() int {
	return (f.SampleRateHz * f.FrameDurationMs) / 1000
}

// BytesPerFrame returns the byte length of one PCM16 frame.
func (f AudioFormat) BytesPerFrame() int {
	return f.SamplesPerFrame() * f.Channels * 2
}

// DefaultAudioFormat returns the standard v1 audio format (24kHz mono PCM16, 20ms).
func DefaultAudioFormat() AudioFormat {
	return AudioFormat{
		Encoding:        AudioEncodingPCM16,
		SampleRateHz:    DefaultSampleRateHz,
		Channels:        DefaultChannels,
		FrameDurationMs: DefaultFrameDurationMs,
	}
}

// PlaybackCursor reports the client's playback position on reconnect so the Hub
// can reconcile without duplicating or skipping frames.
type PlaybackCursor struct {
	PlaybackID    string   `json:"playback_id,omitempty"`
	Generation    uint64   `json:"generation,omitempty"`
	LastAckedSeq  int64    `json:"last_acked_seq"`
	CommittedSeq  int64    `json:"committed_seq"`
	BufferedSeq   int64    `json:"buffered_seq"`
	CompletedIDs  []string `json:"completed_ids,omitempty"`
	SupersededIDs []string `json:"superseded_ids,omitempty"`
}

// Validate checks cursor invariants.
func (c PlaybackCursor) Validate() error {
	if len(c.PlaybackID) > MaxIdentifierLen {
		return fmt.Errorf("playback_id exceeds max length %d", MaxIdentifierLen)
	}
	if c.LastAckedSeq < -1 || c.CommittedSeq < -1 || c.BufferedSeq < -1 {
		return errors.New("playback cursor sequences must be >= -1")
	}
	if c.CommittedSeq < c.LastAckedSeq {
		return fmt.Errorf("committed_seq (%d) cannot be less than last_acked_seq (%d)", c.CommittedSeq, c.LastAckedSeq)
	}
	if c.BufferedSeq < c.CommittedSeq {
		return fmt.Errorf("buffered_seq (%d) cannot be less than committed_seq (%d)", c.BufferedSeq, c.CommittedSeq)
	}
	if len(c.CompletedIDs) > MaxCursorIDs {
		return fmt.Errorf("completed_ids length %d exceeds max %d", len(c.CompletedIDs), MaxCursorIDs)
	}
	for i, id := range c.CompletedIDs {
		if id == "" || len(id) > MaxIdentifierLen {
			return fmt.Errorf("completed_ids[%d] must be non-empty and <= %d bytes", i, MaxIdentifierLen)
		}
	}
	if len(c.SupersededIDs) > MaxCursorIDs {
		return fmt.Errorf("superseded_ids length %d exceeds max %d", len(c.SupersededIDs), MaxCursorIDs)
	}
	for i, id := range c.SupersededIDs {
		if id == "" || len(id) > MaxIdentifierLen {
			return fmt.Errorf("superseded_ids[%d] must be non-empty and <= %d bytes", i, MaxIdentifierLen)
		}
	}
	return nil
}

// HighestKnownSeq returns the highest frame sequence already rendered, committed,
// or buffered on the client.
func (c PlaybackCursor) HighestKnownSeq() int64 {
	best := c.LastAckedSeq
	if c.CommittedSeq > best {
		best = c.CommittedSeq
	}
	if c.BufferedSeq > best {
		best = c.BufferedSeq
	}
	return best
}

// InputTrigger identifies how a voice turn was initiated.
type InputTrigger string

const (
	TriggerPTT     InputTrigger = "ptt"
	TriggerToggle  InputTrigger = "toggle"
	TriggerHotword InputTrigger = "hotword"
)

// InputDisposition explicitly declares whether ended input should be committed
// for processing or discarded.
type InputDisposition string

const (
	InputDispositionCommit  InputDisposition = "commit"
	InputDispositionDiscard InputDisposition = "discard"
)

// InputEndReason explains why input capture stopped.
type InputEndReason string

const (
	InputEndRelease       InputEndReason = "release"
	InputEndStop          InputEndReason = "stop"
	InputEndCancel        InputEndReason = "cancel"
	InputEndFocusLost     InputEndReason = "focus_lost"
	InputEndEOF           InputEndReason = "eof"
	InputEndTransportLost InputEndReason = "transport_lost"
)

// PlaybackAckStatus reports client-side playback progress.
type PlaybackAckStatus string

const (
	PlaybackAckProgress    PlaybackAckStatus = "progress"
	PlaybackAckCompleted   PlaybackAckStatus = "completed"
	PlaybackAckInterrupted PlaybackAckStatus = "interrupted"
)

// CardActionKind reports user or UI interactions on a reply card.
// CardActionDisplayed never implies playback completion.
type CardActionKind string

const (
	CardActionDisplayed    CardActionKind = "displayed"
	CardActionSelected     CardActionKind = "selected"
	CardActionDismissed    CardActionKind = "dismissed"
	CardActionAskUpdate    CardActionKind = "ask_update"
	CardActionCancelMemory CardActionKind = "cancel_memory"
	CardActionRetryMemory  CardActionKind = "retry_memory"
	CardActionFocus        CardActionKind = "focus"
	CardActionClearFocus   CardActionKind = "clear_focus"
)

// PresenceState represents client activity/presence for delayed-reply gating.
type PresenceState string

const (
	PresenceActive     PresenceState = "active"
	PresenceTalking    PresenceState = "talking"
	PresenceAway       PresenceState = "away"
	PresenceBackground PresenceState = "background"
)

// MicState uses the canonical three-state privacy labels.
type MicState string

const (
	MicStateOff      MicState = "mic_off"
	MicStateOnDevice MicState = "on_device"
	MicStateSending  MicState = "sending"
)

// ToolOutcome classifies the Hub's authoritative result for a routing/send action.
// Ambiguity is distinct from send outcomes and never carries a message_id.
type ToolOutcome string

const (
	ToolOutcomeAccepted  ToolOutcome = "accepted"
	ToolOutcomeDenied    ToolOutcome = "denied"
	ToolOutcomeUnknown   ToolOutcome = "unknown"
	ToolOutcomeAmbiguous ToolOutcome = "ambiguous"
)

// RecipientCandidate describes one candidate when ToolOutcome is ambiguous.
type RecipientCandidate struct {
	AgentID     string `json:"agent_id"`
	Project     string `json:"project"`
	DisplayName string `json:"display_name,omitempty"`
}

// CardPlaybackState tracks spoken playback state independently of card visibility.
type CardPlaybackState string

const (
	CardPlaybackPending      CardPlaybackState = "pending"
	CardPlaybackQueued       CardPlaybackState = "queued"
	CardPlaybackPlaying      CardPlaybackState = "playing"
	CardPlaybackInterrupted  CardPlaybackState = "interrupted"
	CardPlaybackCompleted    CardPlaybackState = "completed"
	CardPlaybackSpeechFailed CardPlaybackState = "speech_failed"
)

// PlaybackKind describes the semantic purpose of a playback stream.
type PlaybackKind string

const (
	PlaybackKindReply           PlaybackKind = "reply"
	PlaybackKindClarification   PlaybackKind = "clarification"
	PlaybackKindReceipt         PlaybackKind = "receipt"
	PlaybackKindCue             PlaybackKind = "cue"
	PlaybackKindCatchupOffer    PlaybackKind = "catchup_offer"
	PlaybackKindRemainderOffer  PlaybackKind = "remainder_offer"
	PlaybackKindCatchupRecap    PlaybackKind = "catchup_recap"
	PlaybackKindProactiveUpdate PlaybackKind = "proactive_update"
	PlaybackKindProactiveDigest PlaybackKind = "proactive_digest"
)

// RecapStatus classifies the lifecycle state of a grouped catch-up recap
// emitted on caption.update when catchup_recap_v1 is negotiated.
const (
	RecapStatusPlaying     = "playing"
	RecapStatusCompleted   = "completed"
	RecapStatusStopped     = "stopped"
	RecapStatusInterrupted = "interrupted"
	RecapStatusCountOnly   = "count_only"
)

// RecapOutcome classifies the durable recap settlement of a pending reply.
const (
	RecapOutcomeCompleted = "completed"
	RecapOutcomeStopped   = "stopped"
)

// PlaybackEndReason explains why the Hub stopped generating/sending playback frames.
// PlaybackEndGenerated never equals client PlaybackAckCompleted.
type PlaybackEndReason string

const (
	PlaybackEndGenerated PlaybackEndReason = "generated"
	PlaybackEndCancelled PlaybackEndReason = "cancelled"
	PlaybackEndError     PlaybackEndReason = "error"
)

// CaptionSpeaker identifies who spoke a caption span.
type CaptionSpeaker string

const (
	CaptionSpeakerUser      CaptionSpeaker = "user"
	CaptionSpeakerAssistant CaptionSpeaker = "assistant"
)

// CloseCode classifies why a session closed.
type CloseCode string

const (
	CloseCodeNormal      CloseCode = "normal"
	CloseCodeIdleTimeout CloseCode = "idle_timeout"
	CloseCodeSuperseded  CloseCode = "superseded"
	CloseCodeClientExit  CloseCode = "client_exit"
	CloseCodeError       CloseCode = "error"
)

// ErrorCode classifies protocol and session errors.
type ErrorCode string

const (
	ErrCodeUnsupportedVersion ErrorCode = "unsupported_version"
	ErrCodeInvalidMessage     ErrorCode = "invalid_message"
	ErrCodeStaleEpoch         ErrorCode = "stale_epoch"
	ErrCodeStaleGeneration    ErrorCode = "stale_generation"
	ErrCodeNotReconciled      ErrorCode = "not_reconciled"
	ErrCodeCreditExceeded     ErrorCode = "credit_exceeded"
	ErrCodeIdleTimeout        ErrorCode = "idle_timeout"
	ErrCodeProviderError      ErrorCode = "provider_error"
	ErrCodeConfigChanged      ErrorCode = "voice_config_changed"
	ErrCodeSpeechFailed       ErrorCode = "speech_failed"
	ErrCodeSessionNotFound    ErrorCode = "session_not_found"
	ErrCodePolicyViolation    ErrorCode = "policy_violation"
	ErrCodeUnauthorized       ErrorCode = "unauthorized"
	ErrCodeForbidden          ErrorCode = "forbidden"
	ErrCodeExperimentDisabled ErrorCode = "experiment_disabled"
	ErrCodeStorageUnavailable ErrorCode = "storage_unavailable"
	ErrCodePlaybackLeaseLost  ErrorCode = "playback_lease_lost"
	ErrCodeAckFailed          ErrorCode = "ack_failed"
	ErrCodeFocusUnavailable   ErrorCode = "focus_unavailable"
)

// ErrorStage classifies the allowlisted processing stage where a post-ready
// provider_error occurred. Values are strictly bounded to known stages so raw
// provider text or payloads can never enter wire envelopes or Hub logs.
type ErrorStage string

const (
	ErrorStageCommit          ErrorStage = "commit"
	ErrorStagePlanning        ErrorStage = "planning"
	ErrorStageDispatch        ErrorStage = "dispatch"
	ErrorStageReceiptResponse ErrorStage = "receipt_response"
	ErrorStageSpeechSynthesis ErrorStage = "speech_synthesis"
	ErrorStageTurnBusy        ErrorStage = "turn_busy"
	// ErrorStageTurnNotExecuted marks an admitted turn that was dropped before
	// planning or dispatch because execution-time checks no longer allowed it.
	ErrorStageTurnNotExecuted ErrorStage = "turn_not_executed"
	// Card-play refusal stages (emitted only when play_retry_v1 is negotiated).
	ErrorStageCardPlayCaptureActive ErrorStage = "card_play_capture_active"
	ErrorStageCardPlayAway          ErrorStage = "card_play_away"
	ErrorStageCardPlayBusy          ErrorStage = "card_play_busy"
	ErrorStageCardPlayUnavailable   ErrorStage = "card_play_unavailable"
	ErrorStageCardPlayForbidden     ErrorStage = "card_play_forbidden"
)

// Valid reports whether s is a recognized allowlisted ErrorStage.
func (s ErrorStage) Valid() bool {
	switch s {
	case ErrorStageCommit,
		ErrorStagePlanning,
		ErrorStageDispatch,
		ErrorStageReceiptResponse,
		ErrorStageSpeechSynthesis,
		ErrorStageTurnBusy,
		ErrorStageTurnNotExecuted,
		ErrorStageCardPlayCaptureActive,
		ErrorStageCardPlayAway,
		ErrorStageCardPlayBusy,
		ErrorStageCardPlayUnavailable,
		ErrorStageCardPlayForbidden:
		return true
	default:
		return false
	}
}

// Sentinel errors for structured provider_error cause classification.
var (
	ErrProviderUnavailable     = errors.New("voice provider unavailable")
	ErrInvalidProviderResponse = errors.New("invalid voice provider response")

	// ErrReadDisabled marks a read_context call (or a kind) the session did not
	// declare: stale instructions, or a feature disabled mid-session. It is not
	// an invalid provider response and is classified separately.
	ErrReadDisabled = errors.New("voice read is not enabled for this session")

	// ErrSpeechUnavailable marks a recoverable no-speech outcome: no usable
	// audio could be produced for text the Hub already has.
	ErrSpeechUnavailable = errors.New("voice speech unavailable")
	// ErrUnexpectedToolCall marks a provider tool call during a turn that
	// forbids tool invocation (for example a receipt response).
	ErrUnexpectedToolCall = errors.New("voice provider unexpected tool call")
	// ErrEmptyReceiptResponse marks a receipt response with no spoken text.
	ErrEmptyReceiptResponse = errors.New("voice provider empty receipt response")
)

// PlanPhase is a closed, content-free enum naming the provider I/O phase in
// which a planning failure occurred.
type PlanPhase string

const (
	// PlanPhaseSetup covers credential lookup, dial, and the setup handshake.
	PlanPhaseSetup PlanPhase = "setup"
	// PlanPhaseAudioWrite covers sending the utterance audio frames.
	PlanPhaseAudioWrite PlanPhase = "audio_write"
	// PlanPhaseTextWrite covers sending a transcript-only utterance turn.
	PlanPhaseTextWrite PlanPhase = "text_write"
	// PlanPhaseFirstRead is waiting for the first provider envelope.
	PlanPhaseFirstRead PlanPhase = "first_read"
	// PlanPhaseLaterRead is waiting after at least one envelope arrived.
	PlanPhaseLaterRead PlanPhase = "later_read"
)

// Valid reports whether p is an allowlisted PlanPhase.
func (p PlanPhase) Valid() bool {
	switch p {
	case PlanPhaseSetup, PlanPhaseAudioWrite, PlanPhaseTextWrite, PlanPhaseFirstRead, PlanPhaseLaterRead:
		return true
	}
	return false
}

// EnvelopeKind is a closed, content-free classification of one decoded
// provider envelope, derived only from which known top-level fields were
// present. Provider key names and values are never carried.
type EnvelopeKind string

const (
	EnvelopeKindServerContent           EnvelopeKind = "server_content"
	EnvelopeKindToolCall                EnvelopeKind = "tool_call"
	EnvelopeKindToolCallCancellation    EnvelopeKind = "tool_call_cancellation"
	EnvelopeKindGoAway                  EnvelopeKind = "go_away"
	EnvelopeKindUsageMetadata           EnvelopeKind = "usage_metadata"
	EnvelopeKindSessionResumptionUpdate EnvelopeKind = "session_resumption_update"
	EnvelopeKindSetupComplete           EnvelopeKind = "setup_complete"
	EnvelopeKindError                   EnvelopeKind = "error"
	EnvelopeKindResponseDone            EnvelopeKind = "response_done"
	EnvelopeKindInputCommitted          EnvelopeKind = "input_committed"
	EnvelopeKindMixed                   EnvelopeKind = "mixed"
	EnvelopeKindUnknown                 EnvelopeKind = "unknown"
	EnvelopeKindEmpty                   EnvelopeKind = "empty"
)

// Valid reports whether k is empty (no envelope) or an allowlisted kind.
func (k EnvelopeKind) Valid() bool {
	switch k {
	case "", EnvelopeKindServerContent, EnvelopeKindToolCall, EnvelopeKindToolCallCancellation,
		EnvelopeKindGoAway, EnvelopeKindUsageMetadata, EnvelopeKindSessionResumptionUpdate,
		EnvelopeKindSetupComplete, EnvelopeKindError, EnvelopeKindResponseDone,
		EnvelopeKindInputCommitted, EnvelopeKindMixed, EnvelopeKindUnknown, EnvelopeKindEmpty:
		return true
	}
	return false
}

// EnvelopeDiagnostics is content-free telemetry about the envelopes decoded by
// one PlanUtterance after setupComplete.
type EnvelopeDiagnostics struct {
	// Count is the number of decoded envelopes.
	Count int
	// First and Last classify the first and last decoded envelope; empty when
	// Count is zero.
	First, Last EnvelopeKind
	// FirstAfterActivityEndMS is the delay from the activityEnd local socket
	// write completing to decoding the first envelope. Nil when the turn was
	// text-only or no envelope was decoded. A near-zero value cannot prove the
	// envelope arrived before the write: it may have been queued earlier.
	FirstAfterActivityEndMS *int64
	// SawModelContent, SawInterrupted and SawGenerationComplete are true if ANY
	// decoded envelope (including mixed ones) carried that signal.
	SawModelContent       bool
	SawInterrupted        bool
	SawGenerationComplete bool
}

// TimeoutSource is a closed, content-free enum naming what ended a provider
// I/O operation. The empty value means the failure was not a timeout or cancel.
type TimeoutSource string

const (
	// TimeoutSourceOpDeadline is the adapter's per-operation I/O deadline.
	TimeoutSourceOpDeadline TimeoutSource = "op_deadline"
	// TimeoutSourceParentDeadline is a deadline inherited from the caller context.
	TimeoutSourceParentDeadline TimeoutSource = "parent_deadline"
	// TimeoutSourceParentCanceled is cancellation of the caller context
	// (session close, idle timeout, superseding turn, or connection loss).
	TimeoutSourceParentCanceled TimeoutSource = "parent_canceled"
)

// Valid reports whether s is empty or an allowlisted TimeoutSource.
func (s TimeoutSource) Valid() bool {
	switch s {
	case "", TimeoutSourceOpDeadline, TimeoutSourceParentDeadline, TimeoutSourceParentCanceled:
		return true
	}
	return false
}

// PlanPhaseError tags a planning failure with its phase, what ended the
// operation, and the effective per-operation deadline. Error text is that of
// the wrapped error unchanged; Unwrap preserves the cause chain.
type PlanPhaseError struct {
	Phase  PlanPhase
	Source TimeoutSource
	// DeadlineMS is the effective deadline (milliseconds) of the failing I/O
	// operation, or 0 when unknown.
	DeadlineMS int64
	// Envelope carries content-free telemetry about provider envelopes decoded
	// during the failing planning turn. Nil unless a read phase failed.
	Envelope *EnvelopeDiagnostics
	Err      error
}

func (e *PlanPhaseError) Error() string {
	if e == nil || e.Err == nil {
		return "plan phase error"
	}
	return e.Err.Error()
}

func (e *PlanPhaseError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ProviderStageError wraps an underlying error with the allowlisted ErrorStage
// where a post-ready provider_error occurred. Callers (such as Hub logging)
// can extract Stage and inspect Unwrap() to classify a sanitized cause category
// without logging raw provider error text.
type ProviderStageError struct {
	Stage ErrorStage
	Err   error
	// Handled is true when the session recovered with a user-visible fallback
	// and emitted no provider_error frame. It exists only so the Hub can log
	// which trigger fired.
	Handled bool
	// ElapsedSinceInputEnd is the time from input.end handling to this error.
	// Set only for planning failures.
	ElapsedSinceInputEnd time.Duration
	// InputEndReason is the closed-enum reason of the triggering input.end.
	InputEndReason InputEndReason
}

func (e *ProviderStageError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err == nil {
		return string(e.Stage)
	}
	return fmt.Sprintf("voice %s: %v", e.Stage, e.Err)
}

func (e *ProviderStageError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Message is implemented by every v1 control envelope.
type Message interface {
	MessageType() MessageType
	Version() int
	Validate() error
}

// EnvelopeHeader is the common prefix on every JSON control envelope.
type EnvelopeHeader struct {
	V    int         `json:"v"`
	Type MessageType `json:"type"`
}

// SessionHelloMessage is sent by the client to negotiate parameters and reconcile
// any prior playback cursor before audio is admitted.
type SessionHelloMessage struct {
	V                     int             `json:"v"`
	Type                  MessageType     `json:"type"`
	SessionID             string          `json:"session_id,omitempty"`
	ClientKind            ClientKind      `json:"client_kind"`
	Audio                 AudioFormat     `json:"audio"`
	RequestedCreditWindow int             `json:"requested_credit_window,omitempty"`
	Cursor                *PlaybackCursor `json:"cursor,omitempty"`
	// Capabilities lists optional session capabilities the client requests.
	// Unknown values are ignored by the Hub.
	Capabilities []string `json:"capabilities,omitempty"`
	// TimeZone is the browser's IANA zone. It is additive: Hubs that predate
	// it reject the unknown field, so a client must send it only after a
	// subprotocol satisfying SubprotocolSupportsTimeZone was negotiated, and the
	// Hub rejects it from a peer that did not negotiate it.
	TimeZone string `json:"time_zone,omitempty"`
	// Continuity and playback-lease fields are additive under SubprotocolV1Ext
	// ("scion.voice.v1.ext"). The Hub rejects them if SubprotocolV1Ext was not
	// negotiated so strict legacy peers never see unknown fields.
	ContinuationID string `json:"continuation_id,omitempty"`
	DeviceID       string `json:"device_id,omitempty"`
	InstallationID string `json:"installation_id,omitempty"`
	ClaimPlayback  bool   `json:"claim_playback,omitempty"`
	Visible        bool   `json:"visible,omitempty"`
	AudioReady     bool   `json:"audio_ready,omitempty"`
}

// SubprotocolV1 is the base v1 Voice Mode WebSocket subprotocol.
const SubprotocolV1 = "scion.voice.v1"

// SubprotocolV1Feed enables additive feed-correlation fields.
const SubprotocolV1Feed = "scion.voice.v1.feed"

// SubprotocolV1FeedTimeZone is the WebSocket subprotocol a client advertises
// (ahead of "scion.voice.v1.feed" and "scion.voice.v1") to signal that it can
// send the optional session.hello time_zone field and accepts the additive
// feed-correlation fields. A Hub that does not know it selects an older
// subprotocol, and the client then omits time_zone.
const SubprotocolV1FeedTimeZone = "scion.voice.v1.feed.tz"

// SubprotocolV1Ext is the single shared additive WebSocket subprotocol for
// composable session capabilities (such as "continuity", "recall", "draft",
// "memory", "auto_turns", "diag_v1", "play_retry_v1", "catchup_recap_v1").
// It implies both feed-correlation and time_zone support.
const SubprotocolV1Ext = "scion.voice.v1.ext"

// SubprotocolSupportsFeed reports whether subprotocol includes additive
// feed-correlation fields.
func SubprotocolSupportsFeed(subprotocol string) bool {
	switch subprotocol {
	case SubprotocolV1Feed, SubprotocolV1FeedTimeZone, SubprotocolV1Recall, SubprotocolV1Ext:
		return true
	default:
		return false
	}
}

// SubprotocolSupportsTimeZone reports whether subprotocol permits the optional
// session.hello time_zone field.
func SubprotocolSupportsTimeZone(subprotocol string) bool {
	switch subprotocol {
	case SubprotocolV1FeedTimeZone, SubprotocolV1Recall, SubprotocolV1Ext:
		return true
	default:
		return false
	}
}

// HasExtFields reports whether the hello carries any additive field that
// requires SubprotocolV1Ext ("scion.voice.v1.ext").
func (m SessionHelloMessage) HasExtFields() bool {
	return m.ContinuationID != "" ||
		m.DeviceID != "" ||
		m.InstallationID != "" ||
		m.ClaimPlayback ||
		m.Visible ||
		m.AudioReady
}

// WithNegotiatedTimeZone returns a copy of the hello carrying zone only when
// the connection's negotiated WebSocket subprotocol satisfies
// SubprotocolSupportsTimeZone; otherwise the field stays empty so peers that
// did not negotiate it never see an unknown JSON field.
func (m SessionHelloMessage) WithNegotiatedTimeZone(negotiatedSubprotocol, zone string) SessionHelloMessage {
	if SubprotocolSupportsTimeZone(negotiatedSubprotocol) {
		m.TimeZone = zone
	}
	return m
}

// CapabilityAutoTurns is the session capability that lets a client commit
// several turns over one listening session (automatic turn boundaries).
const CapabilityAutoTurns = "auto_turns"

// CapabilityOfferStatusV1 is the session capability that enables additive
// offer_kind and message_ids fields on caption.update for catch-up and
// remainder offers.
const CapabilityOfferStatusV1 = "offer_status_v1"

// CapabilityDiagnosticsV1 is the additive session capability that opts a client
// into content-free diagnostic correlation fields (support_ref, close_reason,
// speech_failed_reason) on Hub control envelopes.
const CapabilityDiagnosticsV1 = "diag_v1"

// CapabilityPlayRetryV1 is the session capability that enables attempt_id
// correlation, card-scoped message_id, and card_play_* error stages for
// explicit reply-card playback attempts.
const CapabilityPlayRetryV1 = "play_retry_v1"

// CapabilityCatchupRecapV1 is the session capability that enables grouped
// spoken catch-up recaps (playback kind catchup_recap, recap_id/recap_status on
// caption.update, and recap_outcome on reply.card).
const CapabilityCatchupRecapV1 = "catchup_recap_v1"

// CapabilityRecapPresentAckV1 is the additive session capability that enables
// client-to-Hub recap.presented confirmation for grouped catch-up recaps over
// SubprotocolV1Ext. It requires CapabilityCatchupRecapV1 and is renegotiated
// on every connection epoch.
const CapabilityRecapPresentAckV1 = "recap_present_ack_v1"

// CapabilityReplyStateV1 is the session capability that opts a client into
// reply.state_changed frames, session.error(ack_failed) and reply.card
// revision/created_revision fields. Clients that do not negotiate it never see
// these wire additions; server-side reply state handling is unaffected.
const CapabilityReplyStateV1 = "reply_state_v1"

// CapabilityDraft is the independent session capability (O5) that negotiates
// server-authoritative draft.update / draft.action envelopes and the
// user-initiated blank composer path.
const CapabilityDraft = "draft"

// CapabilitySpokenConfirmV1 is advertised by clients that understand the
// spoken-confirmation send flow (no composer, no Send button). A Hub never
// dispatches a spoken send to a session that has not negotiated it, in either
// confirmation mode; it speaks a truthful unsupported answer instead.
const CapabilitySpokenConfirmV1 = "spoken_confirm_v1"

// CapabilityContinuity is the session capability that enables DB-backed voice
// continuity envelopes (turn.committed, playback.lease, playback.claim,
// session.ready continuity fields, and reply.card replay_offered/prior_attempt)
// over SubprotocolV1Ext.
const CapabilityContinuity = "continuity"

// CapabilityProactive is the session capability that enables proactive update
// frames (proactive.card, proactive.digest), session.ready proactive status
// projections, and additive activity.update visibility/audio_ready/hesitation
// signals over SubprotocolV1Ext (ptone/scion#12549).
const CapabilityProactive = "proactive"

// CapabilityAppReadinessV1 is the session capability that lets a foreground
// client renew quiet mic-off proactive playback readiness with app.readiness.
// It requires SubprotocolV1Ext and a granted CapabilityProactive: the Hub echoes
// it only when the hello offered it, the ext subprotocol was selected, and the
// proactive capability was granted. Clients must send no app.readiness frame
// unless it is echoed in session.ready.capabilities.
const CapabilityAppReadinessV1 = "app_readiness_v1"

// CapabilityAppReadinessAckV1 is the additive session capability that enables
// sequenced app.readiness(seq) barriers and server app.readiness.ack responses
// over SubprotocolV1Ext. It requires CapabilityAppReadinessV1 (which itself
// requires SubprotocolV1Ext and CapabilityProactive) and is renegotiated on
// every connection with no sticky grant across reconnect. Clients must never
// send seq on app.readiness unless app_readiness_ack_v1 is echoed in
// session.ready.capabilities.
const CapabilityAppReadinessAckV1 = "app_readiness_ack_v1"

// CapabilityProactiveCatchupRecapV1 is the composable session capability that
// opts a client into grouped proactive catch-up recap speech. It requires
// SubprotocolV1Ext and a granted CapabilityProactive: the Hub echoes it in
// session.ready.capabilities only when the hello requested it, the ext
// subprotocol was selected, and proactive was granted. It is renegotiated on
// every connection with no sticky grant across reconnect or resume.
const CapabilityProactiveCatchupRecapV1 = "proactive_catchup_recap_v1"

// CapabilityRecall is the independent session capability for voice recall
// controls, negotiated orthogonally to auto_turns, draft, and continuity.
const CapabilityRecall = "recall"

// CapabilityRecallFocusV1 is the positive session capability echoed by a Hub
// in session.ready.capabilities when the client requested it in session.hello,
// recall is negotiated, and the Hub handles card.action focus/clear_focus
// without closing the WebSocket.
const CapabilityRecallFocusV1 = "recall_focus_v1"

// CapabilityDirectAnswers is the session capability that enables structured
// direct-answer, clarification, and truthful-limitation outcome metadata on
// caption.update and assistant/hub answer.source frames.
const CapabilityDirectAnswers = "direct_answers"

// CapabilityInboxReadV1 is the session capability that lets the Hub declare the
// closed inbox kind of read_context and send answer_kind "inbox" answer.source
// frames. It requires SubprotocolV1Ext; it is never echoed on other
// subprotocols.
const CapabilityInboxReadV1 = "inbox_read_v1"

// CapabilityHelpCatalogV1 is the session capability that enables the Hub-owned
// session.ready.help payload, mid-session session.help refresh frames, and
// refined 6-way outcome states.
const CapabilityHelpCatalogV1 = "help_catalog_v1"

// CapabilityMemory is the session capability that enables Voice Mode personal
// memory envelopes (memory.status, memory.proposal, memory.invalidated, and
// memory card actions) under SubprotocolV1Ext.
const CapabilityMemory = "memory"

// DirectOutcomeKind classifies a non-dispatch assistant caption outcome.
type DirectOutcomeKind string

const (
	DirectOutcomeNone          DirectOutcomeKind = ""
	DirectOutcomeAnswer        DirectOutcomeKind = "direct_answer"
	DirectOutcomeClarification DirectOutcomeKind = "clarification"
	DirectOutcomeLimitation    DirectOutcomeKind = "limitation"
	DirectOutcomeUnsupported   DirectOutcomeKind = "unsupported"
	DirectOutcomeUnavailable   DirectOutcomeKind = "unavailable_here"
	DirectOutcomeUnverifiable  DirectOutcomeKind = "unverifiable"
)

// CapabilityReplyRendererV1 is the session capability that enables additive
// single-reply summary vs full-read rendition fields (has_summary,
// active_rendition, rendition) when hub.voice_mode is enabled.
const CapabilityReplyRendererV1 = "reply_renderer_v1"

// RenditionKind identifies whether a spoken reply playback or caption is a
// question-aware summary or a sanitized full read.
type RenditionKind string

const (
	RenditionSummary RenditionKind = "summary"
	RenditionFull    RenditionKind = "full"
)

func validRenditionKind(r RenditionKind) bool {
	return r == "" || r == RenditionSummary || r == RenditionFull
}

// MaxHelloCapabilities and MaxCapabilityLen bound session.hello capabilities.
const (
	MaxHelloCapabilities = 24
	MaxCapabilityLen     = 32
)

func (m SessionHelloMessage) MessageType() MessageType { return TypeSessionHello }
func (m SessionHelloMessage) Version() int             { return m.V }

func (m SessionHelloMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeSessionHello); err != nil {
		return err
	}
	if len(m.SessionID) > MaxIdentifierLen {
		return fmt.Errorf("session_id exceeds max length %d", MaxIdentifierLen)
	}
	if m.ClientKind != ClientKindWeb && m.ClientKind != ClientKindCLI {
		return fmt.Errorf("invalid client_kind %q", m.ClientKind)
	}
	if err := m.Audio.Validate(); err != nil {
		return fmt.Errorf("audio: %w", err)
	}
	if m.RequestedCreditWindow < 0 || m.RequestedCreditWindow > MaxCreditWindowFrames {
		return fmt.Errorf("requested_credit_window %d out of range [0,%d]", m.RequestedCreditWindow, MaxCreditWindowFrames)
	}
	if m.Cursor != nil {
		if err := m.Cursor.Validate(); err != nil {
			return fmt.Errorf("cursor: %w", err)
		}
	}
	if len(m.Capabilities) > MaxHelloCapabilities {
		return fmt.Errorf("capabilities exceeds max count %d", MaxHelloCapabilities)
	}
	for _, c := range m.Capabilities {
		if c == "" || len(c) > MaxCapabilityLen {
			return fmt.Errorf("capability must be 1-%d bytes", MaxCapabilityLen)
		}
	}
	// The zone name is validated at use (speech.ValidZone); an unusable name
	// is ignored rather than failing the whole session.
	if len(m.TimeZone) > speech.MaxTimeZoneLen {
		return fmt.Errorf("time_zone exceeds max length %d", speech.MaxTimeZoneLen)
	}
	if err := validateSafeWireIdentifier("continuation_id", m.ContinuationID); err != nil {
		return err
	}
	if err := validateSafeWireIdentifier("device_id", m.DeviceID); err != nil {
		return err
	}
	if err := validateSafeWireIdentifier("installation_id", m.InstallationID); err != nil {
		return err
	}
	return nil
}

func validateSafeWireIdentifier(field, value string) error {
	if len(value) > MaxIdentifierLen {
		return fmt.Errorf("%s exceeds max length %d", field, MaxIdentifierLen)
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] == 0x7f {
			return fmt.Errorf("%s contains invalid control character", field)
		}
	}
	return nil
}

// HasCapability reports whether the hello requested the named capability.
func (m SessionHelloMessage) HasCapability(name string) bool {
	return slices.Contains(m.Capabilities, name)
}

// UnresolvedIntentSummary summarizes one unresolved or recently reconciled
// voice send intent on session.ready and GET /api/v1/voice/continuity.
type UnresolvedIntentSummary struct {
	RequestID           string `json:"request_id"`
	UtteranceID         string `json:"utterance_id,omitempty"`
	Stage               string `json:"stage"`
	TargetAgentSlug     string `json:"target_agent_slug,omitempty"`
	TargetProjectSlug   string `json:"target_project_slug,omitempty"`
	MessageID           string `json:"message_id,omitempty"`
	CreatedAt           string `json:"created_at"`
	ReconcileDeadlineAt string `json:"reconcile_deadline_at"`
}

// SessionReadyMessage is sent by the Hub after reconciling session.hello.
// It issues the authoritative session/ownership epoch and negotiated parameters.
type SessionReadyMessage struct {
	V                  int         `json:"v"`
	Type               MessageType `json:"type"`
	SessionID          string      `json:"session_id"`
	Epoch              uint64      `json:"epoch"`
	Audio              AudioFormat `json:"audio"`
	CreditWindowFrames int         `json:"credit_window_frames"`
	IdleTimeoutMs      int         `json:"idle_timeout_ms"`
	PendingCount       int         `json:"pending_count"`
	Reconciled         bool        `json:"reconciled"`
	ResumeFromSeq      int64       `json:"resume_from_seq,omitempty"`
	// AutoTurns is true only when the client requested and the Hub granted the
	// auto_turns capability for this session epoch.
	AutoTurns bool `json:"auto_turns,omitempty"`
	// OfferStatusV1 is true only when the client requested the offer_status_v1
	// capability for this session epoch.
	OfferStatusV1 bool `json:"offer_status_v1,omitempty"`
	// DiagV1 and SupportRef are additive diagnostic fields populated only when
	// the client advertised diag_v1 in session.hello.capabilities.
	DiagV1     bool   `json:"diag_v1,omitempty"`
	SupportRef string `json:"support_ref,omitempty"`
	// PlayRetryV1 is true only when the client requested the play_retry_v1
	// capability for this session epoch.
	PlayRetryV1 bool `json:"play_retry_v1,omitempty"`
	// CatchupRecapV1 is true only when the client requested the catchup_recap_v1
	// capability for this session epoch.
	CatchupRecapV1 bool `json:"catchup_recap_v1,omitempty"`
	// Draft is true only when the client requested and the Hub granted the
	// draft capability for this session epoch (O5).
	Draft bool `json:"draft,omitempty"`
	// Recall is true only when the client requested and the Hub granted the
	// recall capability for this session epoch.
	Recall bool `json:"recall,omitempty"`
	// Capabilities optionally lists granted session capability names (including
	// under SubprotocolV1Ext). Omitted unless populated so strict legacy v1
	// decoders never see unknown fields.
	Capabilities []string `json:"capabilities,omitempty"`
	// ReplyRendererV1 is true only when the client requested reply_renderer_v1
	// and the Hub experiment hub.voice_mode is enabled.
	ReplyRendererV1 bool `json:"reply_renderer_v1,omitempty"`
	// SpokenSendVerification reports, only when spoken_confirm_v1 is negotiated
	// and the provider's capability is authoritatively known, whether spoken
	// sends can be verified. An explicit false must survive serialization;
	// nil (omitted) means unknown.
	SpokenSendVerification *bool `json:"spoken_send_verification,omitempty"`
	// Continuity fields are populated only when SubprotocolV1Ext and the
	// "continuity" capability are negotiated.
	ContinuationID          string                    `json:"continuation_id,omitempty"`
	ContinuationVerified    bool                      `json:"continuation_verified,omitempty"`
	PlaybackOwner           *bool                     `json:"playback_owner,omitempty"`
	PlaybackLeaseGeneration int64                     `json:"playback_lease_generation,omitempty"`
	UnresolvedIntents       []UnresolvedIntentSummary `json:"unresolved_intents,omitempty"`
	ContinuityDegraded      bool                      `json:"continuity_degraded,omitempty"`
	// Proactive fields are populated only when SubprotocolV1Ext and the
	// "proactive" capability are negotiated.
	ProactiveAccountEnabled    *bool  `json:"proactive_account_enabled,omitempty"`
	ProactiveDeliveryMode      string `json:"proactive_delivery_mode,omitempty"`
	DeviceAnnouncementsAllowed *bool  `json:"device_announcements_allowed,omitempty"`
	DeviceMuted                *bool  `json:"device_muted,omitempty"`
	ProactivePendingCount      *int   `json:"proactive_pending_count,omitempty"`
	// DebugTranscriptV1 is true only when the client requested and the Hub
	// granted the debug_transcript_v1 capability for this session epoch.
	DebugTranscriptV1 bool `json:"debug_transcript_v1,omitempty"`
	// Help carries the Hub-owned session capability disclosure for /voice
	// "What can I ask?". Populated ONLY when help_catalog_v1 is negotiated.
	Help *SessionHelpPayload `json:"help,omitempty"`
}

// SessionHelpItem is one sanitized, text-only task example in session.ready.help
// and session.help frames.
type SessionHelpItem struct {
	TaskID     string `json:"task_id"`
	Label      string `json:"label"`
	ExampleAsk string `json:"example_ask"`
}

// SessionHelpPayload is the Hub-derived capability disclosure projected to
// clients that negotiated help_catalog_v1.
type SessionHelpPayload struct {
	Revision uint64            `json:"revision"`
	Status   string            `json:"status"` // "ready" | "limited"
	Items    []SessionHelpItem `json:"items,omitempty"`
	Boundary string            `json:"boundary,omitempty"`
}

// Validate checks bounds on SessionHelpPayload.
func (p SessionHelpPayload) Validate() error {
	if p.Status != "ready" && p.Status != "limited" {
		return fmt.Errorf("invalid help status %q", p.Status)
	}
	if len(p.Items) > 8 {
		return fmt.Errorf("help items exceeds max 8")
	}
	for i, it := range p.Items {
		if it.TaskID == "" || len(it.TaskID) > MaxCapabilityLen {
			return fmt.Errorf("help items[%d] invalid task_id", i)
		}
		if it.Label == "" || len(it.Label) > 160 {
			return fmt.Errorf("help items[%d] invalid label", i)
		}
		if it.ExampleAsk == "" || len(it.ExampleAsk) > 200 {
			return fmt.Errorf("help items[%d] invalid example_ask", i)
		}
	}
	if len(p.Boundary) > 240 {
		return errors.New("help boundary exceeds max length 240")
	}
	return nil
}

// SessionHelpMessage pushes a refreshed SessionHelpPayload to clients that
// negotiated help_catalog_v1 whenever session capabilities change mid-session.
type SessionHelpMessage struct {
	V     int                `json:"v"`
	Type  MessageType        `json:"type"`
	Epoch uint64             `json:"epoch"`
	Help  SessionHelpPayload `json:"help"`
}

func (m SessionHelpMessage) MessageType() MessageType { return TypeSessionHelp }
func (m SessionHelpMessage) Version() int             { return m.V }

func (m SessionHelpMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeSessionHelp); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	return m.Help.Validate()
}

// HasCapability reports whether the Hub granted the named capability.
func (m SessionReadyMessage) HasCapability(name string) bool {
	return slices.Contains(m.Capabilities, name)
}

func (m SessionReadyMessage) MessageType() MessageType { return TypeSessionReady }
func (m SessionReadyMessage) Version() int             { return m.V }

func (m SessionReadyMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeSessionReady); err != nil {
		return err
	}
	if m.SessionID == "" {
		return errors.New("session_id is required")
	}
	if len(m.SessionID) > MaxIdentifierLen {
		return fmt.Errorf("session_id exceeds max length %d", MaxIdentifierLen)
	}
	if len(m.SupportRef) > MaxIdentifierLen {
		return fmt.Errorf("support_ref exceeds max length %d", MaxIdentifierLen)
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if err := m.Audio.Validate(); err != nil {
		return fmt.Errorf("audio: %w", err)
	}
	if m.CreditWindowFrames < MinCreditWindowFrames || m.CreditWindowFrames > MaxCreditWindowFrames {
		return fmt.Errorf("credit_window_frames %d out of range [%d,%d]", m.CreditWindowFrames, MinCreditWindowFrames, MaxCreditWindowFrames)
	}
	if m.IdleTimeoutMs < MinIdleTimeoutMs || m.IdleTimeoutMs > MaxIdleTimeoutMs {
		return fmt.Errorf("idle_timeout_ms %d out of range [%d,%d]", m.IdleTimeoutMs, MinIdleTimeoutMs, MaxIdleTimeoutMs)
	}
	if m.PendingCount < 0 {
		return errors.New("pending_count must be >= 0")
	}
	if m.ResumeFromSeq < 0 {
		return errors.New("resume_from_seq must be >= 0")
	}
	if len(m.Capabilities) > MaxHelloCapabilities {
		return fmt.Errorf("capabilities exceeds max count %d", MaxHelloCapabilities)
	}
	for _, c := range m.Capabilities {
		if c == "" || len(c) > MaxCapabilityLen {
			return fmt.Errorf("capability must be 1-%d bytes", MaxCapabilityLen)
		}
	}
	if m.Help != nil {
		if err := m.Help.Validate(); err != nil {
			return fmt.Errorf("help: %w", err)
		}
	}
	return nil
}

// InputStartMessage opens a new user audio utterance stream.
type InputStartMessage struct {
	V           int          `json:"v"`
	Type        MessageType  `json:"type"`
	Epoch       uint64       `json:"epoch"`
	UtteranceID string       `json:"utterance_id"`
	StreamID    uint32       `json:"stream_id"`
	Trigger     InputTrigger `json:"trigger"`
	Audio       AudioFormat  `json:"audio"`
}

func (m InputStartMessage) MessageType() MessageType { return TypeInputStart }
func (m InputStartMessage) Version() int             { return m.V }

func (m InputStartMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeInputStart); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if m.UtteranceID == "" {
		return errors.New("utterance_id is required")
	}
	if len(m.UtteranceID) > MaxIdentifierLen {
		return fmt.Errorf("utterance_id exceeds max length %d", MaxIdentifierLen)
	}
	if m.StreamID == 0 {
		return errors.New("stream_id must be >= 1")
	}
	switch m.Trigger {
	case TriggerPTT, TriggerToggle, TriggerHotword:
	default:
		return fmt.Errorf("invalid trigger %q", m.Trigger)
	}
	if err := m.Audio.Validate(); err != nil {
		return fmt.Errorf("audio: %w", err)
	}
	return nil
}

// InputEndMessage closes a user utterance stream with an explicit commit or discard
// disposition.
type InputEndMessage struct {
	V           int              `json:"v"`
	Type        MessageType      `json:"type"`
	Epoch       uint64           `json:"epoch"`
	UtteranceID string           `json:"utterance_id"`
	StreamID    uint32           `json:"stream_id"`
	Disposition InputDisposition `json:"disposition"`
	Reason      InputEndReason   `json:"reason"`
}

func (m InputEndMessage) MessageType() MessageType { return TypeInputEnd }
func (m InputEndMessage) Version() int             { return m.V }

func (m InputEndMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeInputEnd); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if m.UtteranceID == "" {
		return errors.New("utterance_id is required")
	}
	if len(m.UtteranceID) > MaxIdentifierLen {
		return fmt.Errorf("utterance_id exceeds max length %d", MaxIdentifierLen)
	}
	if m.StreamID == 0 {
		return errors.New("stream_id must be >= 1")
	}
	switch m.Disposition {
	case InputDispositionCommit, InputDispositionDiscard:
	default:
		return fmt.Errorf("invalid disposition %q", m.Disposition)
	}
	switch m.Reason {
	case InputEndRelease, InputEndStop, InputEndCancel, InputEndFocusLost, InputEndEOF, InputEndTransportLost:
	default:
		return fmt.Errorf("invalid input end reason %q", m.Reason)
	}
	if m.Disposition == InputDispositionCommit && (m.Reason == InputEndCancel || m.Reason == InputEndTransportLost) {
		return fmt.Errorf("reason %q requires discard disposition", m.Reason)
	}
	return nil
}

// PlaybackAckMessage is sent by the client to acknowledge rendered audio frames
// and advance the bounded pacing window.
type PlaybackAckMessage struct {
	V           int               `json:"v"`
	Type        MessageType       `json:"type"`
	Epoch       uint64            `json:"epoch"`
	PlaybackID  string            `json:"playback_id"`
	Generation  uint64            `json:"generation"`
	Seq         int64             `json:"seq"`
	Status      PlaybackAckStatus `json:"status"`
	CreditGrant int               `json:"credit_grant,omitempty"`
}

func (m PlaybackAckMessage) MessageType() MessageType { return TypePlaybackAck }
func (m PlaybackAckMessage) Version() int             { return m.V }

func (m PlaybackAckMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypePlaybackAck); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if m.PlaybackID == "" {
		return errors.New("playback_id is required")
	}
	if len(m.PlaybackID) > MaxIdentifierLen {
		return fmt.Errorf("playback_id exceeds max length %d", MaxIdentifierLen)
	}
	if m.Generation == 0 {
		return errors.New("generation must be >= 1")
	}
	if m.Seq < -1 {
		return errors.New("seq must be >= -1")
	}
	switch m.Status {
	case PlaybackAckProgress, PlaybackAckCompleted, PlaybackAckInterrupted:
	default:
		return fmt.Errorf("invalid playback ack status %q", m.Status)
	}
	if m.CreditGrant < 0 || m.CreditGrant > MaxCreditWindowFrames {
		return fmt.Errorf("credit_grant %d out of range [0,%d]", m.CreditGrant, MaxCreditWindowFrames)
	}
	return nil
}

// CardActionMessage reports UI state changes on a reply card, triggers a
// server-held answer action (ask_update), or acts on a memory card.
// Displaying a card is strictly separate from playback completion.
// For ask_update, the client sends only action_id (never message_id or any
// destination); the Hub resolves the destination from its own AnswerRecord.
type CardActionMessage struct {
	V          int            `json:"v"`
	Type       MessageType    `json:"type"`
	Epoch      uint64         `json:"epoch"`
	MessageID  string         `json:"message_id,omitempty"`
	ProposalID string         `json:"proposal_id,omitempty"`
	Action     CardActionKind `json:"action"`
	// AttemptID is an opaque client-generated token correlating a
	// card.action("selected") attempt to its outcome frames. Sent only when
	// play_retry_v1 was negotiated.
	AttemptID string        `json:"attempt_id,omitempty"`
	ActionID  string        `json:"action_id,omitempty"`
	Rendition RenditionKind `json:"rendition,omitempty"`
}

func (m CardActionMessage) MessageType() MessageType { return TypeCardAction }
func (m CardActionMessage) Version() int             { return m.V }

func (m CardActionMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeCardAction); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	switch m.Action {
	case CardActionDisplayed, CardActionSelected, CardActionDismissed:
		if m.MessageID == "" {
			return errors.New("message_id is required")
		}
		if len(m.MessageID) > MaxIdentifierLen {
			return fmt.Errorf("message_id exceeds max length %d", MaxIdentifierLen)
		}
		if m.ActionID != "" {
			return fmt.Errorf("action_id is not allowed for card action %q", m.Action)
		}
		if m.ProposalID != "" {
			return errors.New("proposal_id is only valid for cancel_memory card action")
		}
	case CardActionAskUpdate:
		if m.ActionID == "" {
			return errors.New("action_id is required for ask_update")
		}
		if len(m.ActionID) > MaxIdentifierLen {
			return fmt.Errorf("action_id exceeds max length %d", MaxIdentifierLen)
		}
		if m.MessageID != "" {
			return errors.New("message_id is not allowed for ask_update")
		}
		if m.ProposalID != "" {
			return errors.New("proposal_id is only valid for cancel_memory card action")
		}
	case CardActionCancelMemory:
		if m.ProposalID == "" {
			return errors.New("proposal_id is required for cancel_memory")
		}
		if len(m.ProposalID) > MaxIdentifierLen {
			return fmt.Errorf("proposal_id exceeds max length %d", MaxIdentifierLen)
		}
		if m.MessageID != "" {
			return errors.New("message_id must be empty for cancel_memory")
		}
		if m.ActionID != "" {
			return fmt.Errorf("action_id is not allowed for card action %q", m.Action)
		}
	case CardActionRetryMemory:
		if m.MessageID != "" || m.ProposalID != "" || m.ActionID != "" {
			return errors.New("message_id, proposal_id, and action_id must be empty for retry_memory")
		}
	case CardActionFocus:
		if m.MessageID == "" {
			return errors.New("message_id is required for focus")
		}
		if len(m.MessageID) > MaxIdentifierLen {
			return fmt.Errorf("message_id exceeds max length %d", MaxIdentifierLen)
		}
		if m.ActionID != "" {
			return errors.New("action_id is not allowed for focus")
		}
		if m.ProposalID != "" {
			return errors.New("proposal_id is only valid for cancel_memory card action")
		}
	case CardActionClearFocus:
		if m.MessageID != "" {
			return errors.New("message_id is not allowed for clear_focus")
		}
		if m.ActionID != "" {
			return errors.New("action_id is not allowed for clear_focus")
		}
		if m.ProposalID != "" {
			return errors.New("proposal_id is only valid for cancel_memory card action")
		}
	default:
		return fmt.Errorf("invalid card action %q", m.Action)
	}
	if m.AttemptID != "" {
		if m.Action != CardActionSelected {
			return errors.New("attempt_id is only valid for selected card actions")
		}
		if err := validateAttemptID(m.AttemptID); err != nil {
			return err
		}
	}
	if !validRenditionKind(m.Rendition) {
		return fmt.Errorf("invalid rendition %q", m.Rendition)
	}
	if m.Rendition != "" && m.Action != CardActionSelected {
		return fmt.Errorf("rendition is only valid for selected card actions")
	}
	return nil
}

// ActivityUpdateMessage reports client presence and mic privacy state.
type ActivityUpdateMessage struct {
	V              int           `json:"v"`
	Type           MessageType   `json:"type"`
	Epoch          uint64        `json:"epoch"`
	Presence       PresenceState `json:"presence"`
	ActiveView     string        `json:"active_view,omitempty"`
	MicState       MicState      `json:"mic_state,omitempty"`
	Visible        *bool         `json:"visible,omitempty"`
	AudioReady     *bool         `json:"audio_ready,omitempty"`
	UserHesitating *bool         `json:"user_hesitating,omitempty"`
}

// HasExtFields reports whether any scion.voice.v1.ext-only fields are set on
// the activity.update message.
func (m ActivityUpdateMessage) HasExtFields() bool {
	return m.Visible != nil || m.AudioReady != nil || m.UserHesitating != nil
}

func (m ActivityUpdateMessage) MessageType() MessageType { return TypeActivityUpdate }
func (m ActivityUpdateMessage) Version() int             { return m.V }

func (m ActivityUpdateMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeActivityUpdate); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if len(m.ActiveView) > MaxIdentifierLen {
		return fmt.Errorf("active_view exceeds max length %d", MaxIdentifierLen)
	}
	switch m.Presence {
	case PresenceActive, PresenceTalking, PresenceAway, PresenceBackground:
	default:
		return fmt.Errorf("invalid presence %q", m.Presence)
	}
	if m.MicState != "" {
		switch m.MicState {
		case MicStateOff, MicStateOnDevice, MicStateSending:
		default:
			return fmt.Errorf("invalid mic_state %q", m.MicState)
		}
	}
	return nil
}

// AppReadinessMessage is the periodic foreground-readiness signal a client
// sends under CapabilityAppReadinessV1. A valid positive signal (visible,
// audio_ready, mic_state "mic_off") renews the Hub's proactive-readiness
// receipt for the current epoch only. It never counts as user activity and
// never changes the idle clock. A negative signal withdraws eligibility.
type AppReadinessMessage struct {
	V          int         `json:"v"`
	Type       MessageType `json:"type"`
	Epoch      uint64      `json:"epoch"`
	Seq        uint64      `json:"seq,omitempty"`
	Visible    *bool       `json:"visible"`
	AudioReady *bool       `json:"audio_ready"`
	MicState   MicState    `json:"mic_state"`
}

func (m AppReadinessMessage) MessageType() MessageType { return TypeAppReadiness }
func (m AppReadinessMessage) Version() int             { return m.V }

// Positive reports whether the signal asserts a quiet, foreground, audio-ready,
// mic-off client.
func (m AppReadinessMessage) Positive() bool {
	return m.Visible != nil && *m.Visible && m.AudioReady != nil && *m.AudioReady && m.MicState == MicStateOff
}

func (m AppReadinessMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeAppReadiness); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if m.Visible == nil || m.AudioReady == nil {
		return errors.New("visible and audio_ready are required")
	}
	switch m.MicState {
	case MicStateOff, MicStateOnDevice, MicStateSending:
	default:
		return fmt.Errorf("invalid mic_state %q", m.MicState)
	}
	return nil
}

// RecapPresentedMessage confirms that the foreground client visibly rendered
// the active grouped catch-up recap identified by (epoch, recap_id,
// playback_id, generation). It carries no client-supplied source IDs.
type RecapPresentedMessage struct {
	V          int         `json:"v"`
	Type       MessageType `json:"type"`
	Epoch      uint64      `json:"epoch"`
	RecapID    string      `json:"recap_id"`
	PlaybackID string      `json:"playback_id"`
	Generation uint64      `json:"generation"`
}

func (m RecapPresentedMessage) MessageType() MessageType { return TypeRecapPresented }
func (m RecapPresentedMessage) Version() int             { return m.V }

func (m RecapPresentedMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeRecapPresented); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if m.RecapID == "" || len(m.RecapID) > MaxIdentifierLen {
		return fmt.Errorf("recap_id must be 1-%d bytes", MaxIdentifierLen)
	}
	if m.PlaybackID == "" || len(m.PlaybackID) > MaxIdentifierLen {
		return fmt.Errorf("playback_id must be 1-%d bytes", MaxIdentifierLen)
	}
	if m.Generation == 0 {
		return errors.New("generation must be >= 1")
	}
	return nil
}

// AppReadinessAckMessage acknowledges an explicit app.readiness barrier
// carrying seq > 0 under CapabilityAppReadinessAckV1. Ready reports whether the
// session's foreground readiness is active and fresh on the Hub.
type AppReadinessAckMessage struct {
	V     int         `json:"v"`
	Type  MessageType `json:"type"`
	Epoch uint64      `json:"epoch"`
	Seq   uint64      `json:"seq"`
	Ready bool        `json:"ready"`
}

func (m AppReadinessAckMessage) MessageType() MessageType { return TypeAppReadinessAck }
func (m AppReadinessAckMessage) Version() int             { return m.V }

func (m AppReadinessAckMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeAppReadinessAck); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if m.Seq == 0 {
		return errors.New("seq must be >= 1")
	}
	return nil
}

// SessionCancelMessage cancels an active playback generation.
type SessionCancelMessage struct {
	V          int         `json:"v"`
	Type       MessageType `json:"type"`
	Epoch      uint64      `json:"epoch"`
	Generation uint64      `json:"generation"`
	PlaybackID string      `json:"playback_id,omitempty"`
	Reason     string      `json:"reason"`
}

func (m SessionCancelMessage) MessageType() MessageType { return TypeSessionCancel }
func (m SessionCancelMessage) Version() int             { return m.V }

func (m SessionCancelMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeSessionCancel); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if m.Generation == 0 {
		return errors.New("generation must be >= 1")
	}
	if len(m.PlaybackID) > MaxIdentifierLen {
		return fmt.Errorf("playback_id exceeds max length %d", MaxIdentifierLen)
	}
	if m.Reason == "" {
		return errors.New("reason is required")
	}
	if len(m.Reason) > MaxReasonLen {
		return fmt.Errorf("reason exceeds max length %d", MaxReasonLen)
	}
	return nil
}

// SessionCloseMessage cleanly terminates a session from either side.
type SessionCloseMessage struct {
	V      int         `json:"v"`
	Type   MessageType `json:"type"`
	Epoch  uint64      `json:"epoch,omitempty"`
	Code   CloseCode   `json:"code"`
	Reason string      `json:"reason,omitempty"`
}

func (m SessionCloseMessage) MessageType() MessageType { return TypeSessionClose }
func (m SessionCloseMessage) Version() int             { return m.V }

func (m SessionCloseMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeSessionClose); err != nil {
		return err
	}
	switch m.Code {
	case CloseCodeNormal, CloseCodeIdleTimeout, CloseCodeSuperseded, CloseCodeClientExit, CloseCodeError:
	default:
		return fmt.Errorf("invalid close code %q", m.Code)
	}
	if len(m.Reason) > MaxReasonLen {
		return fmt.Errorf("reason exceeds max length %d", MaxReasonLen)
	}
	return nil
}

// ToolResultMessage conveys the Hub's authoritative routing/send outcome.
// Provider-internal tool call IDs are intentionally kept inside the Hub boundary
// and omitted from this client-facing envelope.
type ToolResultMessage struct {
	V           int                  `json:"v"`
	Type        MessageType          `json:"type"`
	Epoch       uint64               `json:"epoch"`
	RequestID   string               `json:"request_id"`
	UtteranceID string               `json:"utterance_id,omitempty"`
	ActionID    string               `json:"action_id,omitempty"`
	Outcome     ToolOutcome          `json:"outcome"`
	MessageID   string               `json:"message_id,omitempty"`
	Recipient   string               `json:"recipient,omitempty"`
	Project     string               `json:"project,omitempty"`
	Candidates  []RecipientCandidate `json:"candidates,omitempty"`
	Reason      string               `json:"reason,omitempty"`
	// TurnRef is the opaque diagnostics reference of the turn that produced
	// this receipt. Hub-set only for diag_v1 clients; it never grants access.
	TurnRef string `json:"turn_ref,omitempty"`
}

func (m ToolResultMessage) MessageType() MessageType { return TypeToolResult }
func (m ToolResultMessage) Version() int             { return m.V }

func (m ToolResultMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeToolResult); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if m.RequestID == "" {
		return errors.New("request_id is required")
	}
	if len(m.RequestID) > MaxIdentifierLen {
		return fmt.Errorf("request_id exceeds max length %d", MaxIdentifierLen)
	}
	if len(m.UtteranceID) > MaxIdentifierLen {
		return fmt.Errorf("utterance_id exceeds max length %d", MaxIdentifierLen)
	}
	if len(m.ActionID) > MaxIdentifierLen {
		return fmt.Errorf("action_id exceeds max length %d", MaxIdentifierLen)
	}
	if len(m.MessageID) > MaxIdentifierLen {
		return fmt.Errorf("message_id exceeds max length %d", MaxIdentifierLen)
	}
	switch m.Outcome {
	case ToolOutcomeAccepted:
		if m.MessageID == "" {
			return errors.New("accepted tool.result requires non-empty message_id")
		}
		if m.Recipient == "" {
			return errors.New("accepted tool.result requires non-empty recipient")
		}
	case ToolOutcomeAmbiguous:
		if m.MessageID != "" {
			return errors.New("ambiguous tool.result must have empty message_id")
		}
		if len(m.Candidates) < 2 {
			return errors.New("ambiguous tool.result requires at least 2 candidates")
		}
	case ToolOutcomeDenied:
		if m.MessageID != "" {
			return errors.New("denied tool.result must have empty message_id")
		}
	case ToolOutcomeUnknown:
		if m.MessageID != "" {
			return errors.New("unknown tool.result must have empty message_id")
		}
	default:
		return fmt.Errorf("invalid tool outcome %q", m.Outcome)
	}
	return nil
}

// SourceRefView carries a Hub-authorized cross-conversation source reference
// attached to a Live WebSocket reply.card or proactive.card (ptone/scion#13359).
type SourceRefView struct {
	ConversationID   string `json:"conversation_id"`
	MessageID        string `json:"message_id"`
	ConversationKind string `json:"conversation_kind"`
	ConversationKey  string `json:"conversation_key"`
	ProjectID        string `json:"project_id,omitempty"`
	ProjectSlug      string `json:"project_slug,omitempty"`
	ConversationName string `json:"conversation_name"`
	SenderName       string `json:"sender_name"`
	CreatedAt        string `json:"created_at"`
	Permalink        string `json:"permalink"`
	Excerpt          string `json:"excerpt,omitempty"`
}

func (sr *SourceRefView) validate() error {
	if sr == nil {
		return nil
	}
	if sr.ConversationID == "" || len(sr.ConversationID) > MaxIdentifierLen {
		return fmt.Errorf("source_ref.conversation_id must be 1-%d bytes", MaxIdentifierLen)
	}
	if sr.MessageID == "" || len(sr.MessageID) > MaxIdentifierLen {
		return fmt.Errorf("source_ref.message_id must be 1-%d bytes", MaxIdentifierLen)
	}
	if sr.ConversationKind != "thread" && sr.ConversationKind != "dm" {
		return fmt.Errorf("source_ref.conversation_kind must be thread or dm")
	}
	if sr.ConversationKey == "" || len(sr.ConversationKey) > MaxIdentifierLen {
		return fmt.Errorf("source_ref.conversation_key must be 1-%d bytes", MaxIdentifierLen)
	}
	if sr.Permalink == "" || len(sr.Permalink) > MaxReasonLen {
		return fmt.Errorf("source_ref.permalink must be 1-%d bytes", MaxReasonLen)
	}
	return nil
}

// ReplyCardMessage delivers a visual reply card for a delayed or attributed agent reply.
type ReplyCardMessage struct {
	V                int               `json:"v"`
	Type             MessageType       `json:"type"`
	Epoch            uint64            `json:"epoch"`
	MessageID        string            `json:"message_id"`
	ReplyToMessageID string            `json:"reply_to_message_id,omitempty"`
	Sender           string            `json:"sender"`
	Project          string            `json:"project"`
	Summary          string            `json:"summary"`
	Link             string            `json:"link,omitempty"`
	SourceRef        *SourceRefView    `json:"source_ref,omitempty"`
	ArrivalSeq       uint64            `json:"arrival_seq"`
	PlaybackState    CardPlaybackState `json:"playback_state"`
	HasRemainder     bool              `json:"has_remainder,omitempty"`
	// SpeechFailedReason is an additive diagnostic enum populated only when
	// PlaybackState is speech_failed and the client advertised diag_v1.
	SpeechFailedReason string `json:"speech_failed_reason,omitempty"`
	// AttemptID echoes the CardActionMessage.AttemptID whose synthesis or
	// playback produced this card update. Emitted only when play_retry_v1 is
	// negotiated.
	AttemptID       string        `json:"attempt_id,omitempty"`
	RecapOutcome    string        `json:"recap_outcome,omitempty"`
	HasSummary      bool          `json:"has_summary,omitempty"`
	ActiveRendition RenditionKind `json:"active_rendition,omitempty"`
	// ReplayOffered and PriorAttempt are additive continuity fields populated
	// only when the "continuity" capability is negotiated on SubprotocolV1Ext.
	ReplayOffered   bool  `json:"replay_offered,omitempty"`
	PriorAttempt    bool  `json:"prior_attempt,omitempty"`
	Revision        int64 `json:"revision,omitempty"`
	CreatedRevision int64 `json:"created_revision,omitempty"`
	// ReplyRef, LinkedTurnRef and PlayRef are opaque diagnostics references,
	// Hub-set only for diag_v1 clients and never granting access. ReplyRef is the
	// stable source reference of the reply; LinkedTurnRef is the originating turn
	// (omitted for an unsolicited reply); PlayRef is the active play attempt.
	ReplyRef      string `json:"reply_ref,omitempty"`
	LinkedTurnRef string `json:"linked_turn_ref,omitempty"`
	PlayRef       string `json:"play_ref,omitempty"`
}

func (m ReplyCardMessage) MessageType() MessageType { return TypeReplyCard }
func (m ReplyCardMessage) Version() int             { return m.V }

func (m ReplyCardMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeReplyCard); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if m.MessageID == "" {
		return errors.New("message_id is required")
	}
	if len(m.MessageID) > MaxIdentifierLen {
		return fmt.Errorf("message_id exceeds max length %d", MaxIdentifierLen)
	}
	if len(m.ReplyToMessageID) > MaxIdentifierLen {
		return fmt.Errorf("reply_to_message_id exceeds max length %d", MaxIdentifierLen)
	}
	if len(m.SpeechFailedReason) > MaxIdentifierLen {
		return fmt.Errorf("speech_failed_reason exceeds max length %d", MaxIdentifierLen)
	}
	if err := m.SourceRef.validate(); err != nil {
		return err
	}
	if m.Sender == "" {
		return errors.New("sender is required")
	}
	if m.Project == "" {
		return errors.New("project is required")
	}
	if m.Summary == "" {
		return errors.New("summary is required")
	}
	if m.ArrivalSeq == 0 {
		return errors.New("arrival_seq must be >= 1")
	}
	switch m.PlaybackState {
	case CardPlaybackPending, CardPlaybackQueued, CardPlaybackPlaying, CardPlaybackInterrupted, CardPlaybackCompleted, CardPlaybackSpeechFailed:
	default:
		return fmt.Errorf("invalid playback_state %q", m.PlaybackState)
	}
	if m.AttemptID != "" {
		if err := validateAttemptID(m.AttemptID); err != nil {
			return err
		}
	}
	switch m.RecapOutcome {
	case "", RecapOutcomeCompleted, RecapOutcomeStopped:
	default:
		return fmt.Errorf("invalid recap_outcome %q", m.RecapOutcome)
	}
	if !validRenditionKind(m.ActiveRendition) {
		return fmt.Errorf("invalid active_rendition %q", m.ActiveRendition)
	}
	return nil
}

// PlaybackStartMessage announces a new generation-fenced outbound audio playback stream.
type PlaybackStartMessage struct {
	V           int          `json:"v"`
	Type        MessageType  `json:"type"`
	Epoch       uint64       `json:"epoch"`
	PlaybackID  string       `json:"playback_id"`
	StreamID    uint32       `json:"stream_id"`
	Generation  uint64       `json:"generation"`
	MessageIDs  []string     `json:"message_ids,omitempty"`
	Kind        PlaybackKind `json:"kind"`
	Audio       AudioFormat  `json:"audio"`
	TotalFrames int          `json:"total_frames,omitempty"`
	StartSeq    int64        `json:"start_seq"`
	// AttemptID echoes the CardActionMessage.AttemptID that initiated this
	// reply playback stream. Emitted only when play_retry_v1 is negotiated.
	AttemptID string        `json:"attempt_id,omitempty"`
	Rendition RenditionKind `json:"rendition,omitempty"`
	// UserInitiated marks a PlaybackKindReply or PlaybackKindCatchupRecap stream
	// explicitly initiated by user action (card Play, spoken Play, or foreground
	// recap request) rather than automatic delivery. Emitted only on
	// scion.voice.v1.ext so legacy strict v1 clients never see an unknown field.
	UserInitiated bool `json:"user_initiated,omitempty"`
}

func (m PlaybackStartMessage) MessageType() MessageType { return TypePlaybackStart }
func (m PlaybackStartMessage) Version() int             { return m.V }

func (m PlaybackStartMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypePlaybackStart); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if m.PlaybackID == "" {
		return errors.New("playback_id is required")
	}
	if len(m.PlaybackID) > MaxIdentifierLen {
		return fmt.Errorf("playback_id exceeds max length %d", MaxIdentifierLen)
	}
	if m.StreamID == 0 {
		return errors.New("stream_id must be >= 1")
	}
	if m.Generation == 0 {
		return errors.New("generation must be >= 1")
	}
	switch m.Kind {
	case PlaybackKindReply, PlaybackKindClarification, PlaybackKindReceipt, PlaybackKindCue, PlaybackKindCatchupOffer, PlaybackKindRemainderOffer, PlaybackKindCatchupRecap, PlaybackKindProactiveUpdate, PlaybackKindProactiveDigest:
	default:
		return fmt.Errorf("invalid playback kind %q", m.Kind)
	}
	if err := m.Audio.Validate(); err != nil {
		return fmt.Errorf("audio: %w", err)
	}
	if m.TotalFrames < 0 {
		return errors.New("total_frames must be >= 0")
	}
	if m.StartSeq < 0 {
		return errors.New("start_seq must be >= 0")
	}
	if m.AttemptID != "" {
		if err := validateAttemptID(m.AttemptID); err != nil {
			return err
		}
	}
	if !validRenditionKind(m.Rendition) {
		return fmt.Errorf("invalid rendition %q", m.Rendition)
	}
	return nil
}

// PlaybackEndMessage signals that the Hub finished generating or cancelled audio
// for a playback stream. PlaybackEndGenerated does NOT mark the reply completed;
// only a valid client playback.ack(completed) does.
type PlaybackEndMessage struct {
	V           int               `json:"v"`
	Type        MessageType       `json:"type"`
	Epoch       uint64            `json:"epoch"`
	PlaybackID  string            `json:"playback_id"`
	Generation  uint64            `json:"generation"`
	Reason      PlaybackEndReason `json:"reason"`
	LastSentSeq int64             `json:"last_sent_seq"`
	Message     string            `json:"message,omitempty"`
}

func (m PlaybackEndMessage) MessageType() MessageType { return TypePlaybackEnd }
func (m PlaybackEndMessage) Version() int             { return m.V }

func (m PlaybackEndMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypePlaybackEnd); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if m.PlaybackID == "" {
		return errors.New("playback_id is required")
	}
	if len(m.PlaybackID) > MaxIdentifierLen {
		return fmt.Errorf("playback_id exceeds max length %d", MaxIdentifierLen)
	}
	if m.Generation == 0 {
		return errors.New("generation must be >= 1")
	}
	switch m.Reason {
	case PlaybackEndGenerated, PlaybackEndCancelled, PlaybackEndError:
	default:
		return fmt.Errorf("invalid playback end reason %q", m.Reason)
	}
	if m.LastSentSeq < -1 {
		return errors.New("last_sent_seq must be >= -1")
	}
	return nil
}

// CaptionUpdateMessage streams live transcript captions.
// Captions are informational only and never prove Hub message dispatch.
type CaptionUpdateMessage struct {
	V           int               `json:"v"`
	Type        MessageType       `json:"type"`
	Epoch       uint64            `json:"epoch"`
	Speaker     CaptionSpeaker    `json:"speaker"`
	SpanID      string            `json:"span_id"`
	Seq         uint64            `json:"seq"`
	Text        string            `json:"text"`
	Final       bool              `json:"final"`
	Interrupted bool              `json:"interrupted,omitempty"`
	PlaybackID  string            `json:"playback_id,omitempty"`
	Generation  uint64            `json:"generation,omitempty"`
	RequestID   string            `json:"request_id,omitempty"`
	UtteranceID string            `json:"utterance_id,omitempty"`
	OfferKind   PlaybackKind      `json:"offer_kind,omitempty"`
	MessageIDs  []string          `json:"message_ids,omitempty"`
	RecapID     string            `json:"recap_id,omitempty"`
	RecapStatus string            `json:"recap_status,omitempty"`
	OutcomeKind DirectOutcomeKind `json:"outcome_kind,omitempty"`
	Rendition   RenditionKind     `json:"rendition,omitempty"`
	AttemptID   string            `json:"attempt_id,omitempty"`
	// TurnRef is the opaque diagnostics reference of the turn this caption
	// belongs to. Hub-set only for diag_v1 clients; it never grants access.
	TurnRef string `json:"turn_ref,omitempty"`
}

func (m CaptionUpdateMessage) MessageType() MessageType { return TypeCaptionUpdate }
func (m CaptionUpdateMessage) Version() int             { return m.V }

func (m CaptionUpdateMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeCaptionUpdate); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if m.Speaker != CaptionSpeakerUser && m.Speaker != CaptionSpeakerAssistant {
		return fmt.Errorf("invalid speaker %q", m.Speaker)
	}
	if m.SpanID == "" {
		return errors.New("span_id is required")
	}
	if len(m.RequestID) > MaxIdentifierLen {
		return fmt.Errorf("request_id exceeds max length %d", MaxIdentifierLen)
	}
	if len(m.UtteranceID) > MaxIdentifierLen {
		return fmt.Errorf("utterance_id exceeds max length %d", MaxIdentifierLen)
	}
	if !validRenditionKind(m.Rendition) {
		return fmt.Errorf("invalid rendition %q", m.Rendition)
	}
	if len(m.AttemptID) > MaxIdentifierLen {
		return fmt.Errorf("attempt_id exceeds max length %d", MaxIdentifierLen)
	}
	switch m.OfferKind {
	case "", PlaybackKindCatchupOffer, PlaybackKindRemainderOffer:
	default:
		return fmt.Errorf("invalid offer_kind %q", m.OfferKind)
	}
	if len(m.RecapID) > MaxIdentifierLen {
		return fmt.Errorf("recap_id exceeds max length %d", MaxIdentifierLen)
	}
	switch m.RecapStatus {
	case "", RecapStatusPlaying, RecapStatusCompleted, RecapStatusStopped, RecapStatusInterrupted, RecapStatusCountOnly:
	default:
		return fmt.Errorf("invalid recap_status %q", m.RecapStatus)
	}
	switch m.OutcomeKind {
	case DirectOutcomeNone, DirectOutcomeAnswer, DirectOutcomeClarification, DirectOutcomeLimitation,
		DirectOutcomeUnsupported, DirectOutcomeUnavailable, DirectOutcomeUnverifiable:
	default:
		return fmt.Errorf("invalid outcome_kind %q", m.OutcomeKind)
	}
	if len(m.MessageIDs) > MaxCursorIDs {
		return fmt.Errorf("message_ids length %d exceeds max %d", len(m.MessageIDs), MaxCursorIDs)
	}
	for i, id := range m.MessageIDs {
		if id == "" || len(id) > MaxIdentifierLen {
			return fmt.Errorf("message_ids[%d] must be non-empty and <= %d bytes", i, MaxIdentifierLen)
		}
	}
	return nil
}

// SessionErrorMessage reports a protocol or runtime error to the client.
type SessionErrorMessage struct {
	V           int         `json:"v"`
	Type        MessageType `json:"type"`
	Epoch       uint64      `json:"epoch,omitempty"`
	Code        ErrorCode   `json:"code"`
	Stage       ErrorStage  `json:"stage,omitempty"`
	Message     string      `json:"message"`
	Recoverable bool        `json:"recoverable"`
	RequestID   string      `json:"request_id,omitempty"`
	// UtteranceID correlates turn-scoped errors to the client's utterance. It
	// is emitted only on sessions that negotiated auto_turns.
	UtteranceID string `json:"utterance_id,omitempty"`
	// SupportRef, CloseReason, and SpeechFailedReason are additive diagnostic
	// fields populated only when the client advertised diag_v1.
	SupportRef         string `json:"support_ref,omitempty"`
	CloseReason        string `json:"close_reason,omitempty"`
	SpeechFailedReason string `json:"speech_failed_reason,omitempty"`
	// MessageID correlates card-scoped errors to a reply card. Emitted only on
	// sessions that negotiated play_retry_v1.
	MessageID string `json:"message_id,omitempty"`
	// AttemptID echoes the CardActionMessage.AttemptID that triggered this
	// error. Emitted only on sessions that negotiated play_retry_v1.
	AttemptID string `json:"attempt_id,omitempty"`
	// TurnRef is the opaque diagnostics reference of the admitted turn the
	// error belongs to. Hub-set only for diag_v1 clients; it never grants access.
	TurnRef string `json:"turn_ref,omitempty"`
}

func (m SessionErrorMessage) MessageType() MessageType { return TypeSessionError }
func (m SessionErrorMessage) Version() int             { return m.V }

func (m SessionErrorMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeSessionError); err != nil {
		return err
	}
	if m.Code == "" {
		return errors.New("code is required")
	}
	if m.Stage != "" && !m.Stage.Valid() {
		return fmt.Errorf("invalid error stage %q", m.Stage)
	}
	if m.Message == "" {
		return errors.New("message is required")
	}
	if len(m.RequestID) > MaxIdentifierLen {
		return fmt.Errorf("request_id exceeds max length %d", MaxIdentifierLen)
	}
	if len(m.UtteranceID) > MaxIdentifierLen {
		return fmt.Errorf("utterance_id exceeds max length %d", MaxIdentifierLen)
	}
	if len(m.SupportRef) > MaxIdentifierLen {
		return fmt.Errorf("support_ref exceeds max length %d", MaxIdentifierLen)
	}
	if len(m.CloseReason) > MaxIdentifierLen {
		return fmt.Errorf("close_reason exceeds max length %d", MaxIdentifierLen)
	}
	if len(m.SpeechFailedReason) > MaxIdentifierLen {
		return fmt.Errorf("speech_failed_reason exceeds max length %d", MaxIdentifierLen)
	}
	if len(m.MessageID) > MaxIdentifierLen {
		return fmt.Errorf("message_id exceeds max length %d", MaxIdentifierLen)
	}
	if m.AttemptID != "" {
		if err := validateAttemptID(m.AttemptID); err != nil {
			return err
		}
	}
	return nil
}

// PlaybackClaimAction identifies the action requested by playback.claim.
type PlaybackClaimAction string

const (
	PlaybackClaimActionClaim   PlaybackClaimAction = "claim"
	PlaybackClaimActionRelease PlaybackClaimAction = "release"
)

// PlaybackClaimMessage is sent by the client to explicitly claim (take over)
// or release the per-user playback ownership lease.
type PlaybackClaimMessage struct {
	V      int                 `json:"v"`
	Type   MessageType         `json:"type"`
	Epoch  uint64              `json:"epoch"`
	Action PlaybackClaimAction `json:"action"`
}

func (m PlaybackClaimMessage) MessageType() MessageType { return TypePlaybackClaim }
func (m PlaybackClaimMessage) Version() int             { return m.V }

func (m PlaybackClaimMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypePlaybackClaim); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	switch m.Action {
	case PlaybackClaimActionClaim, PlaybackClaimActionRelease:
		return nil
	default:
		return fmt.Errorf("invalid playback claim action %q", m.Action)
	}
}

// PlaybackLeaseMessage notifies the client of a change in single-device
// playback ownership for this session.
type PlaybackLeaseMessage struct {
	V           int         `json:"v"`
	Type        MessageType `json:"type"`
	Epoch       uint64      `json:"epoch"`
	Owner       bool        `json:"owner"`
	Generation  int64       `json:"generation"`
	Reason      string      `json:"reason,omitempty"`
	HolderLabel string      `json:"holder_label,omitempty"`
}

func (m PlaybackLeaseMessage) MessageType() MessageType { return TypePlaybackLease }
func (m PlaybackLeaseMessage) Version() int             { return m.V }

func (m PlaybackLeaseMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypePlaybackLease); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if m.Generation < 0 {
		return errors.New("generation must be >= 0")
	}
	if len(m.Reason) > MaxIdentifierLen {
		return fmt.Errorf("reason exceeds max length %d", MaxIdentifierLen)
	}
	if len(m.HolderLabel) > MaxIdentifierLen {
		return fmt.Errorf("holder_label exceeds max length %d", MaxIdentifierLen)
	}
	return nil
}

// TurnCommittedMessage is emitted by the Hub immediately after persisting a
// pre-dispatch voice_send_intents row so the client can correlate request_id
// and utterance_id before tool.result arrives.
type TurnCommittedMessage struct {
	V           int         `json:"v"`
	Type        MessageType `json:"type"`
	Epoch       uint64      `json:"epoch"`
	RequestID   string      `json:"request_id"`
	UtteranceID string      `json:"utterance_id,omitempty"`
	Stage       string      `json:"stage"`
	CreatedAt   string      `json:"created_at"`
}

func (m TurnCommittedMessage) MessageType() MessageType { return TypeTurnCommitted }
func (m TurnCommittedMessage) Version() int             { return m.V }

func (m TurnCommittedMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeTurnCommitted); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if m.RequestID == "" || len(m.RequestID) > MaxIdentifierLen {
		return fmt.Errorf("request_id must be 1-%d bytes", MaxIdentifierLen)
	}
	if len(m.UtteranceID) > MaxIdentifierLen {
		return fmt.Errorf("utterance_id exceeds max length %d", MaxIdentifierLen)
	}
	if m.Stage == "" || len(m.Stage) > MaxIdentifierLen {
		return fmt.Errorf("stage must be 1-%d bytes", MaxIdentifierLen)
	}
	if m.CreatedAt == "" {
		return errors.New("created_at is required")
	}
	return nil
}

// ProactiveCardMessage pushes a proactive update card projection to the client
// under SubprotocolV1Ext with CapabilityProactive.
type ProactiveCardMessage struct {
	V               int            `json:"v"`
	Type            MessageType    `json:"type"`
	Epoch           uint64         `json:"epoch"`
	UpdateID        string         `json:"update_id"`
	SourceMessageID string         `json:"source_message_id,omitempty"`
	CursorSeq       int64          `json:"cursor_seq"`
	Revision        int64          `json:"revision"`
	Sender          string         `json:"sender"`
	Project         string         `json:"project"`
	Category        string         `json:"category"`
	Topic           string         `json:"topic,omitempty"`
	TopicRevision   int64          `json:"topic_revision,omitempty"`
	TopicState      string         `json:"topic_state"`
	DeliveryStatus  string         `json:"delivery_status"`
	AttemptState    string         `json:"attempt_state,omitempty"`
	Summary         string         `json:"summary"`
	DecisionID      string         `json:"decision_id,omitempty"`
	SourceRef       *SourceRefView `json:"source_ref,omitempty"`
	ReplayOffered   bool           `json:"replay_offered,omitempty"`
	CreatedAt       string         `json:"created_at"`
}

func (m ProactiveCardMessage) MessageType() MessageType { return TypeProactiveCard }
func (m ProactiveCardMessage) Version() int             { return m.V }

func (m ProactiveCardMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeProactiveCard); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if m.UpdateID == "" || len(m.UpdateID) > MaxIdentifierLen {
		return fmt.Errorf("update_id must be 1-%d bytes", MaxIdentifierLen)
	}
	if len(m.SourceMessageID) > MaxIdentifierLen {
		return fmt.Errorf("source_message_id exceeds max length %d", MaxIdentifierLen)
	}
	if err := m.SourceRef.validate(); err != nil {
		return err
	}
	if m.CursorSeq < 0 {
		return errors.New("cursor_seq must be >= 0")
	}
	if m.Revision < 1 {
		return errors.New("revision must be >= 1")
	}
	if m.Sender == "" || len(m.Sender) > MaxIdentifierLen {
		return fmt.Errorf("sender must be 1-%d bytes", MaxIdentifierLen)
	}
	if m.Project == "" || len(m.Project) > MaxIdentifierLen {
		return fmt.Errorf("project must be 1-%d bytes", MaxIdentifierLen)
	}
	if m.Category == "" || len(m.Category) > MaxIdentifierLen {
		return fmt.Errorf("category must be 1-%d bytes", MaxIdentifierLen)
	}
	if m.TopicState == "" || len(m.TopicState) > MaxIdentifierLen {
		return fmt.Errorf("topic_state must be 1-%d bytes", MaxIdentifierLen)
	}
	if m.DeliveryStatus == "" || len(m.DeliveryStatus) > MaxIdentifierLen {
		return fmt.Errorf("delivery_status must be 1-%d bytes", MaxIdentifierLen)
	}
	if m.CreatedAt == "" {
		return errors.New("created_at is required")
	}
	return nil
}

// ProactiveDigestMessage notifies the client of a grouped proactive catch-up
// digest offer under SubprotocolV1Ext with CapabilityProactive.
type ProactiveDigestMessage struct {
	V            int         `json:"v"`
	Type         MessageType `json:"type"`
	Epoch        uint64      `json:"epoch"`
	DigestID     string      `json:"digest_id"`
	UpdateIDs    []string    `json:"update_ids"`
	UpdateCount  int         `json:"update_count"`
	ProjectCount int         `json:"project_count"`
	Prompt       string      `json:"prompt"`
}

func (m ProactiveDigestMessage) MessageType() MessageType { return TypeProactiveDigest }
func (m ProactiveDigestMessage) Version() int             { return m.V }

func (m ProactiveDigestMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeProactiveDigest); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if m.DigestID == "" || len(m.DigestID) > MaxIdentifierLen {
		return fmt.Errorf("digest_id must be 1-%d bytes", MaxIdentifierLen)
	}
	if len(m.UpdateIDs) == 0 || len(m.UpdateIDs) > MaxCursorIDs {
		return fmt.Errorf("update_ids must contain 1-%d entries", MaxCursorIDs)
	}
	if m.UpdateCount <= 0 {
		return errors.New("update_count must be >= 1")
	}
	if m.ProjectCount < 0 {
		return errors.New("project_count must be >= 0")
	}
	if m.Prompt == "" {
		return errors.New("prompt is required")
	}
	return nil
}

func validateAttemptID(id string) error {
	if len(id) > MaxIdentifierLen {
		return fmt.Errorf("attempt_id exceeds max length %d", MaxIdentifierLen)
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isAlphaNum := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '_' && c != '-' {
			return fmt.Errorf("attempt_id contains invalid character %q", c)
		}
	}
	return nil
}

func validateHeader(v int, got, want MessageType) error {
	if v != ProtocolVersion {
		return fmt.Errorf("unsupported protocol version %d (want %d)", v, ProtocolVersion)
	}
	if got != want {
		return fmt.Errorf("message type %q does not match %q", got, want)
	}
	return nil
}

// MemoryStatusMessage reports the current personal memory state for the
// session epoch (emitted immediately after session.ready and after re-hydration
// or invalidation when the "memory" capability is negotiated).
type MemoryStatusMessage struct {
	V                   int                `json:"v"`
	Type                MessageType        `json:"type"`
	Epoch               uint64             `json:"epoch"`
	State               memory.MemoryState `json:"state"`
	MemoryVersion       int64              `json:"memory_version"`
	LoadedCount         int                `json:"loaded_count"`
	SavedCount          int                `json:"saved_count"`
	InvalidatedEntryIDs []string           `json:"invalidated_entry_ids,omitempty"`
}

func (m MemoryStatusMessage) MessageType() MessageType { return TypeMemoryStatus }
func (m MemoryStatusMessage) Version() int             { return m.V }

func (m MemoryStatusMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeMemoryStatus); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if !m.State.Valid() {
		return fmt.Errorf("invalid memory state %q", m.State)
	}
	if m.MemoryVersion < 0 {
		return errors.New("memory_version must be >= 0")
	}
	if m.LoadedCount < 0 {
		return errors.New("loaded_count must be >= 0")
	}
	if m.SavedCount < 0 {
		return errors.New("saved_count must be >= 0")
	}
	if len(m.InvalidatedEntryIDs) > MaxCursorIDs {
		return fmt.Errorf("invalidated_entry_ids exceeds max count %d", MaxCursorIDs)
	}
	for i, id := range m.InvalidatedEntryIDs {
		if id == "" || len(id) > MaxIdentifierLen {
			return fmt.Errorf("invalidated_entry_ids[%d] must be non-empty and <= %d bytes", i, MaxIdentifierLen)
		}
	}
	return nil
}

// MemoryProposalMessage delivers a server-held confirmation preview card for a
// voice-initiated propose_memory tool call. Zero DB writes occur until the user
// explicitly confirms via POST /api/v1/voice/memory.
type MemoryProposalMessage struct {
	V                     int         `json:"v"`
	Type                  MessageType `json:"type"`
	Epoch                 uint64      `json:"epoch"`
	UtteranceID           string      `json:"utterance_id"`
	ProposalID            string      `json:"proposal_id"`
	ProposalMemoryVersion int64       `json:"proposal_memory_version"`
	Kind                  string      `json:"kind"`
	Key                   string      `json:"key"`
	Value                 string      `json:"value"`
	DisplayText           string      `json:"display_text"`
	Scope                 string      `json:"scope"`
	ProjectID             string      `json:"project_id,omitempty"`
	ProjectLabel          string      `json:"project_label,omitempty"`
	AtLimit               bool        `json:"at_limit"`
	ConflictExistingID    string      `json:"conflict_existing_id,omitempty"`
}

func (m MemoryProposalMessage) MessageType() MessageType { return TypeMemoryProposal }
func (m MemoryProposalMessage) Version() int             { return m.V }

func (m MemoryProposalMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeMemoryProposal); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if m.UtteranceID == "" || len(m.UtteranceID) > MaxIdentifierLen {
		return fmt.Errorf("utterance_id must be non-empty and <= %d bytes", MaxIdentifierLen)
	}
	if m.ProposalID == "" || len(m.ProposalID) > MaxIdentifierLen {
		return fmt.Errorf("proposal_id must be non-empty and <= %d bytes", MaxIdentifierLen)
	}
	if m.ProposalMemoryVersion < 0 {
		return errors.New("proposal_memory_version must be >= 0")
	}
	switch m.Kind {
	case "alias", "preference", "fact":
	default:
		return fmt.Errorf("invalid memory proposal kind %q", m.Kind)
	}
	if m.Key == "" || m.Value == "" || m.DisplayText == "" {
		return errors.New("key, value, and display_text are required")
	}
	switch m.Scope {
	case "global":
		if m.ProjectID != "" {
			return errors.New("project_id must be empty when scope is global")
		}
	case "project":
		if m.ProjectID == "" || len(m.ProjectID) > MaxIdentifierLen {
			return fmt.Errorf("project_id must be non-empty and <= %d bytes when scope is project", MaxIdentifierLen)
		}
	default:
		return fmt.Errorf("invalid memory proposal scope %q", m.Scope)
	}
	if len(m.ConflictExistingID) > MaxIdentifierLen {
		return fmt.Errorf("conflict_existing_id exceeds max length %d", MaxIdentifierLen)
	}
	return nil
}

// MemoryInvalidatedReason classifies why active memory context was invalidated.
type MemoryInvalidatedReason string

const (
	MemoryInvalidatedUpdated       MemoryInvalidatedReason = "updated"
	MemoryInvalidatedForgotten     MemoryInvalidatedReason = "forgotten"
	MemoryInvalidatedPaused        MemoryInvalidatedReason = "paused"
	MemoryInvalidatedCleared       MemoryInvalidatedReason = "cleared"
	MemoryInvalidatedAccessChanged MemoryInvalidatedReason = "access_changed"
)

// MemoryInvalidatedMessage notifies the client that saved memory or project
// access changed, discarding any stale in-flight turn or invalidating visible
// memory chips.
type MemoryInvalidatedMessage struct {
	V                   int                     `json:"v"`
	Type                MessageType             `json:"type"`
	Epoch               uint64                  `json:"epoch"`
	UtteranceID         string                  `json:"utterance_id,omitempty"`
	MemoryVersion       int64                   `json:"memory_version"`
	InvalidatedEntryIDs []string                `json:"invalidated_entry_ids,omitempty"`
	Reason              MemoryInvalidatedReason `json:"reason"`
}

func (m MemoryInvalidatedMessage) MessageType() MessageType { return TypeMemoryInvalidated }
func (m MemoryInvalidatedMessage) Version() int             { return m.V }

func (m MemoryInvalidatedMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeMemoryInvalidated); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if len(m.UtteranceID) > MaxIdentifierLen {
		return fmt.Errorf("utterance_id exceeds max length %d", MaxIdentifierLen)
	}
	if m.MemoryVersion < 0 {
		return errors.New("memory_version must be >= 0")
	}
	if len(m.InvalidatedEntryIDs) > MaxCursorIDs {
		return fmt.Errorf("invalidated_entry_ids exceeds max count %d", MaxCursorIDs)
	}
	for i, id := range m.InvalidatedEntryIDs {
		if id == "" || len(id) > MaxIdentifierLen {
			return fmt.Errorf("invalidated_entry_ids[%d] must be non-empty and <= %d bytes", i, MaxIdentifierLen)
		}
	}
	switch m.Reason {
	case MemoryInvalidatedUpdated, MemoryInvalidatedForgotten, MemoryInvalidatedPaused, MemoryInvalidatedCleared, MemoryInvalidatedAccessChanged:
	default:
		return fmt.Errorf("invalid memory invalidated reason %q", m.Reason)
	}
	return nil
}

// SilenceScope selects whether session.silence stops only active audio or also
// suppresses queued pending auto-play while a bulk dismissal is in flight.
type SilenceScope string

const (
	SilenceScopeAudioOnly  SilenceScope = "audio_only"
	SilenceScopeAllPending SilenceScope = "all_pending"
)

// SessionSilenceMessage requests immediate server-side silence of active
// playback, cues, synthesis, and (when scope is all_pending) pending queue
// auto-advancement.
type SessionSilenceMessage struct {
	V     int          `json:"v"`
	Type  MessageType  `json:"type"`
	Epoch uint64       `json:"epoch"`
	Scope SilenceScope `json:"scope"`
}

func (m SessionSilenceMessage) MessageType() MessageType { return TypeSessionSilence }
func (m SessionSilenceMessage) Version() int             { return m.V }

func (m SessionSilenceMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeSessionSilence); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	switch m.Scope {
	case SilenceScopeAudioOnly, SilenceScopeAllPending:
		return nil
	default:
		return fmt.Errorf("invalid silence scope %q", m.Scope)
	}
}

// ReplyStateChangedKind classifies a durable reply state transition fanned out
// to connected Voice Mode sessions.
const (
	ReplyStateChangedDismissed     = "dismissed"
	ReplyStateChangedBulkDismissed = "bulk_dismissed"
	ReplyStateChangedCompleted     = "completed"
	ReplyStateChangedPlayedCleared = "played_cleared"
)

// ReplyStateChangedMessage notifies connected clients of a durable reply state
// transition (dismissal, bulk dismissal, first completion, or Clear played).
type ReplyStateChangedMessage struct {
	V                       int         `json:"v"`
	Type                    MessageType `json:"type"`
	Epoch                   uint64      `json:"epoch"`
	Revision                int64       `json:"revision"`
	Kind                    string      `json:"kind"`
	DismissedMessageIDs     []string    `json:"dismissed_message_ids,omitempty"`
	CompletedMessageIDs     []string    `json:"completed_message_ids,omitempty"`
	ClearedPlayedMessageIDs []string    `json:"cleared_played_message_ids,omitempty"`
}

func (m ReplyStateChangedMessage) MessageType() MessageType { return TypeReplyStateChanged }
func (m ReplyStateChangedMessage) Version() int             { return m.V }

func (m ReplyStateChangedMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeReplyStateChanged); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if m.Revision < 0 {
		return errors.New("revision must be >= 0")
	}
	switch m.Kind {
	case ReplyStateChangedDismissed, ReplyStateChangedBulkDismissed, ReplyStateChangedCompleted, ReplyStateChangedPlayedCleared:
	default:
		return fmt.Errorf("invalid reply state change kind %q", m.Kind)
	}
	for _, list := range []struct {
		name string
		ids  []string
	}{
		{"dismissed_message_ids", m.DismissedMessageIDs},
		{"completed_message_ids", m.CompletedMessageIDs},
		{"cleared_played_message_ids", m.ClearedPlayedMessageIDs},
	} {
		if len(list.ids) > MaxCursorIDs {
			return fmt.Errorf("%s length %d exceeds max %d", list.name, len(list.ids), MaxCursorIDs)
		}
		for i, id := range list.ids {
			if id == "" || len(id) > MaxIdentifierLen {
				return fmt.Errorf("%s[%d] must be non-empty and <= %d bytes", list.name, i, MaxIdentifierLen)
			}
		}
	}
	return nil
}

// ReadDisabledError wraps ErrReadDisabled with the kind the model asked for,
// when known. It is content-free.
type ReadDisabledError struct {
	Kind recall.Kind
}

func (e *ReadDisabledError) Error() string { return ErrReadDisabled.Error() }
func (e *ReadDisabledError) Unwrap() error { return ErrReadDisabled }
