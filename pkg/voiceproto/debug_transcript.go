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

package voiceproto

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

// CapabilityDebugTranscriptV1 is the additive session.hello capability that
// enables Hub-authoritative debug.transcript.state frames and client-to-Hub
// content-free debug.playback.status frames when both hub.voice_mode and
// hub.voice_debug_transcript are enabled.
const CapabilityDebugTranscriptV1 = "debug_transcript_v1"

const (
	// TypeDebugTranscriptState is a Hub -> Client control message conveying
	// Hub-authoritative opt-in debug transcript lease state. Emitted only when
	// debug_transcript_v1 was negotiated.
	TypeDebugTranscriptState MessageType = "debug.transcript.state"

	// TypeDebugPlaybackStatus is a Client -> Hub content-free control message
	// reporting browser-side cue/speech playback outcomes (e.g. AudioContext or
	// worklet failures, away_while_hidden drops) while a debug transcript lease
	// is active. Accepted only when debug_transcript_v1 was negotiated.
	TypeDebugPlaybackStatus MessageType = "debug.playback.status"
)

// TaggedStatus is the explicit status of a captured debug transcript field.
// Callers must never collapse unavailable, empty, skipped, or partial states
// into an untagged empty string.
type TaggedStatus string

const (
	TaggedStatusOK          TaggedStatus = "ok"
	TaggedStatusPartial     TaggedStatus = "partial"
	TaggedStatusEmpty       TaggedStatus = "empty"
	TaggedStatusSkipped     TaggedStatus = "skipped"
	TaggedStatusUnavailable TaggedStatus = "unavailable"
)

// Valid reports whether s is an allowlisted TaggedStatus.
func (s TaggedStatus) Valid() bool {
	switch s {
	case TaggedStatusOK, TaggedStatusPartial, TaggedStatusEmpty, TaggedStatusSkipped, TaggedStatusUnavailable:
		return true
	}
	return false
}

// Closed-set reason tokens for TaggedText and PlaybackOutcome fields.
const (
	DebugReasonTruncatedMaxBytes     = "truncated_max_bytes"
	DebugReasonStreamInterrupted     = "stream_interrupted"
	DebugReasonProviderEmpty         = "provider_empty"
	DebugReasonASREmpty              = "asr_empty"
	DebugReasonTextOnlyFallback      = "text_only_fallback"
	DebugReasonVerifyRejected        = "verify_rejected"
	DebugReasonSuperseded            = "superseded"
	DebugReasonAwayWhileHidden       = "away_while_hidden"
	DebugReasonNotApplicable         = "not_applicable"
	DebugReasonNotEnabled            = "not_enabled"
	DebugReasonNotSupported          = "not_supported"
	DebugReasonProviderUnsupported   = "provider_unsupported"
	DebugReasonDisconnectedBeforeAck = "disconnected_before_ack"
	DebugReasonNonVerbalCue          = "non_verbal_cue"
	DebugReasonAudioContextFailed    = "audio_context_failed"
	DebugReasonWorkletFailed         = "worklet_failed"
	DebugReasonSynthesisFailed       = "synthesis_failed"
	DebugReasonLocalCue              = "local_cue"
	DebugReasonCanonicalFallback     = "canonical_fallback"
	DebugReasonTranscriptPartial     = "transcript_partial"
	DebugReasonInterrupted           = "interrupted"
	DebugReasonClientInterrupted     = "client_interrupted"
	DebugReasonClientCancelled       = "client_cancelled"
	DebugReasonPlaybackStartFailed   = "playback_start_failed"
	DebugReasonNoCueEmitted          = "no_cue_emitted"
	DebugReasonPendingAck            = "pending_ack"
	DebugReasonNoAudio               = "no_audio"
)

// TaggedText represents a single captured text field with explicit status,
// optional closed-enum reason, nullable text, and truncation marker.
type TaggedText struct {
	Status    TaggedStatus `json:"status"`
	Reason    string       `json:"reason,omitempty"`
	Text      *string      `json:"text"`
	Truncated bool         `json:"truncated"`
}

// NewTaggedTextOK constructs a complete, observed TaggedText value.
func NewTaggedTextOK(text string) TaggedText {
	t := text
	return TaggedText{Status: TaggedStatusOK, Text: &t}
}

// NewTaggedTextPartial constructs a partial TaggedText value.
func NewTaggedTextPartial(text, reason string, truncated bool) TaggedText {
	t := text
	return TaggedText{Status: TaggedStatusPartial, Reason: reason, Text: &t, Truncated: truncated}
}

// NewTaggedTextEmpty constructs a TaggedText value when the pipeline ran and
// returned zero text.
func NewTaggedTextEmpty(reason string) TaggedText {
	return TaggedText{Status: TaggedStatusEmpty, Reason: reason}
}

// NewTaggedTextSkipped constructs a TaggedText value for an intentionally
// bypassed stage.
func NewTaggedTextSkipped(reason string) TaggedText {
	return TaggedText{Status: TaggedStatusSkipped, Reason: reason}
}

// NewTaggedTextUnavailable constructs a TaggedText value when the pipeline is
// disabled, unsupported, or evidence was lost.
func NewTaggedTextUnavailable(reason string) TaggedText {
	return TaggedText{Status: TaggedStatusUnavailable, Reason: reason}
}

// DefaultUserInputTranscriptionV1 returns the v1 default user input
// transcription field (unavailable / not_enabled at $0 incremental cost).
func DefaultUserInputTranscriptionV1() TaggedText {
	return NewTaggedTextUnavailable(DebugReasonNotEnabled)
}

// TruncateUTF8 deterministically truncates s so its byte length is at most
// maxBytes without splitting a multi-byte UTF-8 rune. If maxBytes <= 0 or
// len(s) <= maxBytes, s is returned unchanged with truncated=false.
func TruncateUTF8(s string, maxBytes int) (out string, truncated bool) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false
	}
	cut := 0
	for cut < len(s) {
		_, size := utf8.DecodeRuneInString(s[cut:])
		if cut+size > maxBytes {
			break
		}
		cut += size
	}
	return s[:cut], true
}

// ApplyMaxBytes enforces a caller-supplied UTF-8 byte ceiling on t. When
// truncated, Status becomes "partial", Reason becomes "truncated_max_bytes",
// and Truncated becomes true.
func ApplyMaxBytes(t TaggedText, maxBytes int) TaggedText {
	if maxBytes <= 0 || t.Text == nil {
		return t
	}
	out, truncated := TruncateUTF8(*t.Text, maxBytes)
	if !truncated {
		return t
	}
	t.Status = TaggedStatusPartial
	t.Reason = DebugReasonTruncatedMaxBytes
	t.Text = &out
	t.Truncated = true
	return t
}

// TranslationField captures field #2 (any translation step).
type TranslationField struct {
	TaggedText
	SourceLang string `json:"source_lang,omitempty"`
	TargetLang string `json:"target_lang,omitempty"`
}

// DefaultTranslationUnavailable returns the default translation slot when no
// translation pipeline exists.
func DefaultTranslationUnavailable() TranslationField {
	return TranslationField{
		TaggedText: NewTaggedTextUnavailable(DebugReasonNotSupported),
	}
}

// IntendedSpeechSource identifies how field #3 (intended_speech) was produced.
type IntendedSpeechSource string

const (
	IntendedSourceSynthesisInput IntendedSpeechSource = "synthesis_input"
	IntendedSourceCaptionOnly    IntendedSpeechSource = "caption_only"
	IntendedSourceNonVerbalCue   IntendedSpeechSource = "non_verbal_cue"
)

// IntendedSpeechField captures field #3 (exact text submitted for synthesis or
// text-only caption). It is never used to infer provider_output_transcript.
type IntendedSpeechField struct {
	TaggedText
	Source IntendedSpeechSource `json:"source"`
}

// VerifyOutcome is the closed-set transcript verification verdict recorded on
// field #4 (provider_output_transcript).
type VerifyOutcome string

const (
	VerifyOutcomeOK          VerifyOutcome = "ok"
	VerifyOutcomeMissing     VerifyOutcome = "transcript_missing"
	VerifyOutcomePartial     VerifyOutcome = "transcript_partial"
	VerifyOutcomeDense       VerifyOutcome = "transcript_dense"
	VerifyOutcomeMismatch    VerifyOutcome = "transcript_mismatch"
	VerifyOutcomeSkipped     VerifyOutcome = "skipped"
	VerifyOutcomeUnavailable VerifyOutcome = "unavailable"
)

// VerifyOutcomeFromReason maps speech.VerifyReason to VerifyOutcome.
func VerifyOutcomeFromReason(r speech.VerifyReason) VerifyOutcome {
	switch r {
	case speech.VerifyOK:
		return VerifyOutcomeOK
	case speech.VerifyMissing:
		return VerifyOutcomeMissing
	case speech.VerifyPartial:
		return VerifyOutcomePartial
	case speech.VerifyDense:
		return VerifyOutcomeDense
	case speech.VerifyMismatch:
		return VerifyOutcomeMismatch
	default:
		return VerifyOutcomeUnavailable
	}
}

// InvariantOverrideState reports whether a receipt invariant overrode the
// provider's raw output transcript with a safe canonical receipt text.
type InvariantOverrideState string

const (
	InvariantOverrideNone       InvariantOverrideState = "none"
	InvariantOverrideOverridden InvariantOverrideState = "overridden"
)

// ProviderOutputTranscriptField captures field #4 (raw provider output-audio
// transcript plus verification and override metadata).
type ProviderOutputTranscriptField struct {
	TaggedText
	VerifyOutcome     VerifyOutcome          `json:"verify_outcome"`
	InvariantOverride InvariantOverrideState `json:"invariant_override"`
	ProviderFamily    string                 `json:"provider_family,omitempty"`
}

// BuildProviderOutputTranscript constructs field #4 strictly from the raw
// provider output-audio transcript. It intentionally does NOT accept
// intended_speech or CaptionUpdateMessage.Text so spoken audio can never be
// inferred from UI captions or synthesis inputs.
func BuildProviderOutputTranscript(
	rawTranscript string,
	hasTranscriptSupport bool,
	verifyOutcome VerifyOutcome,
	override InvariantOverrideState,
	providerFamily string,
	unavailableReason string,
) ProviderOutputTranscriptField {
	if override == "" {
		override = InvariantOverrideNone
	}
	if verifyOutcome == "" {
		verifyOutcome = VerifyOutcomeUnavailable
	}
	field := ProviderOutputTranscriptField{
		VerifyOutcome:     verifyOutcome,
		InvariantOverride: override,
		ProviderFamily:    providerFamily,
	}
	if !hasTranscriptSupport {
		reason := unavailableReason
		if reason == "" {
			reason = DebugReasonProviderUnsupported
		}
		field.TaggedText = NewTaggedTextUnavailable(reason)
		return field
	}
	trimmed := strings.TrimSpace(rawTranscript)
	if trimmed == "" {
		field.TaggedText = NewTaggedTextEmpty(DebugReasonProviderEmpty)
		return field
	}
	if verifyOutcome == VerifyOutcomePartial {
		field.TaggedText = NewTaggedTextPartial(trimmed, DebugReasonTranscriptPartial, false)
		return field
	}
	field.TaggedText = NewTaggedTextOK(trimmed)
	return field
}

// PlaybackOutcomeStatus is the closed-set status of cue or spoken playback.
type PlaybackOutcomeStatus string

const (
	PlaybackStatusOK          PlaybackOutcomeStatus = "ok"
	PlaybackStatusPartial     PlaybackOutcomeStatus = "partial"
	PlaybackStatusInterrupted PlaybackOutcomeStatus = "interrupted"
	PlaybackStatusFailed      PlaybackOutcomeStatus = "failed"
	PlaybackStatusSkipped     PlaybackOutcomeStatus = "skipped"
	PlaybackStatusUnavailable PlaybackOutcomeStatus = "unavailable"
)

// ValidCue reports whether s is a valid status for cue_playback.
func (s PlaybackOutcomeStatus) ValidCue() bool {
	switch s {
	case PlaybackStatusOK, PlaybackStatusFailed, PlaybackStatusSkipped, PlaybackStatusUnavailable:
		return true
	}
	return false
}

// ValidSpeech reports whether s is a valid status for speech_playback.
func (s PlaybackOutcomeStatus) ValidSpeech() bool {
	switch s {
	case PlaybackStatusOK, PlaybackStatusPartial, PlaybackStatusInterrupted, PlaybackStatusFailed, PlaybackStatusSkipped, PlaybackStatusUnavailable:
		return true
	}
	return false
}

// PlaybackOutcome records the status and optional closed-set reason for either
// cue playback or spoken speech playback.
type PlaybackOutcome struct {
	Status PlaybackOutcomeStatus `json:"status"`
	Reason string                `json:"reason,omitempty"`
}

// PlaybackStatus captures field #5 (browser_playback_status), strictly
// separating cue playback from spoken reply/turn playback.
type PlaybackStatus struct {
	CuePlayback         PlaybackOutcome `json:"cue_playback"`
	SpeechPlayback      PlaybackOutcome `json:"speech_playback"`
	PlaybackAckReceived bool            `json:"playback_ack_received"`
}

// DebugEntryKind classifies the kind of Voice Mode turn or playback attempt.
type DebugEntryKind string

const (
	DebugEntryOrdinaryTurn        DebugEntryKind = "ordinary_turn"
	DebugEntryDirectClarification DebugEntryKind = "direct_clarification"
	DebugEntryRecallTurn          DebugEntryKind = "recall_turn"
	DebugEntryDelayedReply        DebugEntryKind = "delayed_reply"
	DebugEntryCatchupOffer        DebugEntryKind = "catchup_offer"
	DebugEntryRemainderOffer      DebugEntryKind = "remainder_offer"
	DebugEntryPlayRetry           DebugEntryKind = "play_retry"
	DebugEntryReconnectResume     DebugEntryKind = "reconnect_resume"
)

// TurnCaptureEvent (also aliased as VoiceDebugTranscriptEntry) is the
// five-field per-turn / per-attempt debug transcript record emitted to a
// DebugTranscriptSink when opt-in capture is active.
//
// It intentionally contains zero raw audio byte fields (no PCM16 or audio
// frames) and stores #12589 opaque support refs strictly as secondary
// non-bearer correlation metadata.
type TurnCaptureEvent struct {
	EntryKind    DebugEntryKind `json:"entry_kind"`
	SessionID    string         `json:"session_id,omitempty"`
	TurnID       uint64         `json:"turn_id,omitempty"`
	TurnGroupKey string         `json:"turn_group_key,omitempty"`
	AttemptSeq   int            `json:"attempt_seq"`
	PlaybackID   string         `json:"playback_id,omitempty"`
	Generation   uint64         `json:"generation,omitempty"`
	MessageID    string         `json:"message_id,omitempty"`
	RequestID    string         `json:"request_id,omitempty"`
	UtteranceID  string         `json:"utterance_id,omitempty"`

	// Non-bearer #12589 correlation references (never grant access on their own).
	ConnRef  string `json:"conn_ref,omitempty"`
	TurnRef  string `json:"turn_ref,omitempty"`
	ReplyRef string `json:"reply_ref,omitempty"`
	PlayRef  string `json:"play_ref,omitempty"`

	CapturedAt time.Time `json:"captured_at"`

	// CaptureGen is the capture generation that was active when the owning
	// turn began (0 when none was). It is set by Session for sinks implementing
	// DebugGenerationReporter and is never serialized.
	CaptureGen uint64 `json:"-"`

	// Five distinct per-turn fields.
	UserInputTranscription   TaggedText                    `json:"user_input_transcription"`
	Translation              TranslationField              `json:"translation"`
	IntendedSpeech           IntendedSpeechField           `json:"intended_speech"`
	ProviderOutputTranscript ProviderOutputTranscriptField `json:"provider_output_transcript"`
	BrowserPlaybackStatus    PlaybackStatus                `json:"browser_playback_status"`
}

// VoiceDebugTranscriptEntry is an alias for TurnCaptureEvent.
type VoiceDebugTranscriptEntry = TurnCaptureEvent

// DebugTranscriptRefs holds optional non-bearer #12589 correlation refs
// supplied by the Hub/caller for a turn or reply attempt.
type DebugTranscriptRefs struct {
	ConnRef  string
	TurnRef  string
	ReplyRef string
	PlayRef  string
}

// DebugTranscriptRefResolver resolves optional #12589 correlation references
// for a turn/reply without coupling voiceproto to Hub diagnostics internals.
//
// Implementations are invoked synchronously while Session's internal mutex is
// held; they MUST be non-blocking, MUST NOT call back into Session, and MUST
// never write transcript text to slog, metrics, or #12589 telemetry.
type DebugTranscriptRefResolver func(requestID, messageID string) DebugTranscriptRefs

// DebugTranscriptSink receives per-turn debug transcript events while opt-in
// capture is active.
//
// All methods are invoked synchronously while Session's internal mutex is held.
// Implementations MUST be non-blocking (for example, enqueueing onto a bounded
// in-memory queue or channel rather than performing blocking I/O), MUST NOT
// call back into Session (matching SetOnReplyDiag to avoid self-deadlock),
// MUST enforce immediate stop cutoff (dropping late callbacks arriving after
// Stop), and MUST never write transcript text to slog, metrics, or #12589
// telemetry.
type DebugTranscriptSink interface {
	// Active reports whether opt-in capture is currently active. Invoked while
	// Session's internal mutex is held; MUST be non-blocking and MUST NOT call
	// back into Session.
	Active() bool
	// RecordTurn records a captured turn/attempt event. Invoked while Session's
	// internal mutex is held; MUST be non-blocking, MUST NOT call back into
	// Session, MUST re-check active/stopped state atomically and drop late
	// events after Stop, and MUST never write transcript text to slog, metrics,
	// or #12589 telemetry.
	RecordTurn(event TurnCaptureEvent)
	// UpdatePlaybackStatus updates browser playback status for a previously
	// captured playback_id (e.g. on playback.ack, session.cancel, or
	// debug.playback.status). Invoked while Session's internal mutex is held;
	// MUST be non-blocking, MUST NOT call back into Session, MUST drop late
	// updates after Stop, and MUST never write transcript text to slog,
	// metrics, or #12589 telemetry.
	UpdatePlaybackStatus(playbackID string, status PlaybackStatus)
}

// DebugGenerationReporter is an optional DebugTranscriptSink extension. A sink
// that implements it receives events stamped with the capture generation that
// was active when the originating turn was admitted, so results of a turn that
// began before capture started, or under an earlier capture, can be rejected.
// CaptureGeneration reports the current generation, or 0 when capture is not
// active. Invoked with Session's internal mutex held; MUST be non-blocking and
// MUST NOT call back into Session.
type DebugGenerationReporter interface {
	CaptureGeneration() uint64
}

// NoopDebugTranscriptSink is a default-off sink that never captures anything.
type NoopDebugTranscriptSink struct{}

func (NoopDebugTranscriptSink) Active() bool                                { return false }
func (NoopDebugTranscriptSink) RecordTurn(TurnCaptureEvent)                 {}
func (NoopDebugTranscriptSink) UpdatePlaybackStatus(string, PlaybackStatus) {}

// ProviderFamilyReporter is an optional Provider interface reporting a closed
// provider family name ("gemini", "openai", "simulator") for debug transcript
// metadata.
type ProviderFamilyReporter interface {
	ProviderFamily() string
}

// DebugTranscriptStopReason is the closed-set reason explaining why opt-in
// debug transcript capture stopped.
type DebugTranscriptStopReason string

const (
	DebugStopReasonNone               DebugTranscriptStopReason = ""
	DebugStopReasonUserStopped        DebugTranscriptStopReason = "user_stopped"
	DebugStopReasonCaptureExpired     DebugTranscriptStopReason = "capture_expired"
	DebugStopReasonStorageCapReached  DebugTranscriptStopReason = "storage_cap_reached"
	DebugStopReasonDeleted            DebugTranscriptStopReason = "deleted"
	DebugStopReasonStandingRevoked    DebugTranscriptStopReason = "standing_revoked"
	DebugStopReasonDisconnected       DebugTranscriptStopReason = "disconnected"
	DebugStopReasonAccountChanged     DebugTranscriptStopReason = "account_changed"
	DebugStopReasonExperimentDisabled DebugTranscriptStopReason = "experiment_disabled"
)

// Valid reports whether r is an allowlisted DebugTranscriptStopReason.
func (r DebugTranscriptStopReason) Valid() bool {
	switch r {
	case DebugStopReasonNone,
		DebugStopReasonUserStopped,
		DebugStopReasonCaptureExpired,
		DebugStopReasonStorageCapReached,
		DebugStopReasonDeleted,
		DebugStopReasonStandingRevoked,
		DebugStopReasonDisconnected,
		DebugStopReasonAccountChanged,
		DebugStopReasonExperimentDisabled:
		return true
	}
	return false
}

// DebugTranscriptStateMessage is sent by the Hub to a debug_transcript_v1 peer
// to keep the browser's active capture indicator Hub-authoritative.
type DebugTranscriptStateMessage struct {
	V                int                       `json:"v"`
	Type             MessageType               `json:"type"`
	Epoch            uint64                    `json:"epoch"`
	Active           bool                      `json:"active"`
	CaptureExpiresAt string                    `json:"capture_expires_at,omitempty"`
	ExpiresAt        string                    `json:"expires_at,omitempty"`
	StopReason       DebugTranscriptStopReason `json:"stop_reason,omitempty"`
}

func (m DebugTranscriptStateMessage) MessageType() MessageType { return TypeDebugTranscriptState }
func (m DebugTranscriptStateMessage) Version() int             { return m.V }

func (m DebugTranscriptStateMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeDebugTranscriptState); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if !m.StopReason.Valid() {
		return fmt.Errorf("invalid stop_reason %q", m.StopReason)
	}
	if m.CaptureExpiresAt != "" {
		if _, err := time.Parse(time.RFC3339Nano, m.CaptureExpiresAt); err != nil {
			return fmt.Errorf("invalid capture_expires_at: %w", err)
		}
	}
	if m.ExpiresAt != "" {
		if _, err := time.Parse(time.RFC3339Nano, m.ExpiresAt); err != nil {
			return fmt.Errorf("invalid expires_at: %w", err)
		}
	}
	return nil
}

// DebugPlaybackStatusReason is the closed-set content-free reason carried on
// debug.playback.status frames from the browser.
type DebugPlaybackStatusReason string

const (
	DebugPlaybackReasonNone               DebugPlaybackStatusReason = ""
	DebugPlaybackReasonAudioContextFailed DebugPlaybackStatusReason = "audio_context_failed"
	DebugPlaybackReasonWorkletFailed      DebugPlaybackStatusReason = "worklet_failed"
	DebugPlaybackReasonAwayWhileHidden    DebugPlaybackStatusReason = "away_while_hidden"
	DebugPlaybackReasonInterrupted        DebugPlaybackStatusReason = "interrupted"
	DebugPlaybackReasonSuperseded         DebugPlaybackStatusReason = "superseded"
)

// Valid reports whether r is an allowlisted DebugPlaybackStatusReason.
func (r DebugPlaybackStatusReason) Valid() bool {
	switch r {
	case DebugPlaybackReasonNone,
		DebugPlaybackReasonAudioContextFailed,
		DebugPlaybackReasonWorkletFailed,
		DebugPlaybackReasonAwayWhileHidden,
		DebugPlaybackReasonInterrupted,
		DebugPlaybackReasonSuperseded:
		return true
	}
	return false
}

// DebugPlaybackStatusMessage is sent by a debug_transcript_v1 client while an
// opt-in debug transcript lease is active to report browser-side playback
// failures or drops that Hub cannot observe from playback.ack alone. It is
// strictly content-free (closed enums only).
type DebugPlaybackStatusMessage struct {
	V              int                       `json:"v"`
	Type           MessageType               `json:"type"`
	Epoch          uint64                    `json:"epoch"`
	PlaybackID     string                    `json:"playback_id,omitempty"`
	Generation     uint64                    `json:"generation,omitempty"`
	CuePlayback    PlaybackOutcomeStatus     `json:"cue_playback,omitempty"`
	SpeechPlayback PlaybackOutcomeStatus     `json:"speech_playback,omitempty"`
	Reason         DebugPlaybackStatusReason `json:"reason,omitempty"`
}

func (m DebugPlaybackStatusMessage) MessageType() MessageType { return TypeDebugPlaybackStatus }
func (m DebugPlaybackStatusMessage) Version() int             { return m.V }

func (m DebugPlaybackStatusMessage) Validate() error {
	if err := validateHeader(m.V, m.Type, TypeDebugPlaybackStatus); err != nil {
		return err
	}
	if m.Epoch == 0 {
		return errors.New("epoch must be >= 1")
	}
	if len(m.PlaybackID) > MaxIdentifierLen {
		return fmt.Errorf("playback_id exceeds max length %d", MaxIdentifierLen)
	}
	if m.CuePlayback == "" && m.SpeechPlayback == "" {
		return errors.New("at least one of cue_playback or speech_playback is required")
	}
	if m.CuePlayback != "" && !m.CuePlayback.ValidCue() {
		return fmt.Errorf("invalid cue_playback status %q", m.CuePlayback)
	}
	if m.SpeechPlayback != "" && !m.SpeechPlayback.ValidSpeech() {
		return fmt.Errorf("invalid speech_playback status %q", m.SpeechPlayback)
	}
	if !m.Reason.Valid() {
		return fmt.Errorf("invalid debug playback status reason %q", m.Reason)
	}
	return nil
}
