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
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/ground"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

// TimelineEventKind classifies structured events recorded by a Session for
// deterministic verification and 1D delayed-reply timeline audits.
type TimelineEventKind string

const (
	TimelineArrival            TimelineEventKind = "arrival"
	TimelineCardEmitted        TimelineEventKind = "card_emitted"
	TimelineCueEmitted         TimelineEventKind = "cue_emitted"
	TimelineFirstPlayableAudio TimelineEventKind = "first_playable_audio"
	TimelineStop               TimelineEventKind = "stop"
	TimelineCompletion         TimelineEventKind = "completion"
	TimelineToolResult         TimelineEventKind = "tool_result"
	TimelineNoDispatch         TimelineEventKind = "no_dispatch"
	TimelineSpeechFailed       TimelineEventKind = "speech_failed"
	TimelineStaleRejected      TimelineEventKind = "stale_rejected"
	TimelineReconciled         TimelineEventKind = "reconciled"
	TimelineSessionClosed      TimelineEventKind = "session_closed"
	TimelineReadDisabled       TimelineEventKind = "read_disabled"
	TimelineModelRejected      TimelineEventKind = "model_response_rejected"
	TimelineSourceMismatch     TimelineEventKind = "source_mismatch"
	TimelineReadFailed         TimelineEventKind = "read_failed"
	TimelineHelpAnswered       TimelineEventKind = "help_answered"
	TimelineSpokenPlay         TimelineEventKind = "spoken_play"
)

// TimelineEvent is a single structured log entry in a session's timeline.
type TimelineEvent struct {
	At         time.Time         `json:"at"`
	OffsetMs   int64             `json:"offset_ms"`
	Kind       TimelineEventKind `json:"kind"`
	Epoch      uint64            `json:"epoch"`
	Generation uint64            `json:"generation,omitempty"`
	MessageID  string            `json:"message_id,omitempty"`
	PlaybackID string            `json:"playback_id,omitempty"`
	Detail     string            `json:"detail,omitempty"`
}

// IncomingReply represents a delayed agent reply arriving at the Hub for a user's
// voice session.
type IncomingReply struct {
	MessageID        string
	SourceKey        string
	ReplyToMessageID string
	// ParentQuestion carries an authorized, bounded, ID-scrubbed snippet of
	// the originating user question in-memory from Hub to Session only.
	// It is NEVER serialized onto ReplyCardMessage or HTTP history responses.
	ParentQuestion string
	Sender         string
	Project        string
	Summary        string
	// RecapPreview carries an explicit Hub-authorized bounded recap
	// representation (<= replyrender.MaxLinkedRecapItemBodyRunes) linked to
	// this reply's canonical MessageID/SourceKey. When non-empty, grouped
	// catch-up uses RecapPreview instead of Summary; when empty, Summary is
	// passed unchanged (preserving over-limit exclusion for unqualified
	// >400-rune summaries).
	RecapPreview string
	// PreviewOnly marks a reply whose Summary holds only a bounded preview
	// (e.g., 33 runes) rather than the complete original, requiring live-
	// authorized exact-ID retrieval via FullOriginalLoader for RenditionFull.
	PreviewOnly    bool
	Link           string
	FrameCount     int
	SenderAgentID  string
	ProjectID      string
	ParentVerified bool
	ParentLabel    string
	// Sensitive marks a reply whose content must never be summarized by a text
	// model in grouped catch-up recaps.
	Sensitive bool
	// SensitivityChecked is an explicit positive signal from the Hub loader
	// confirming sensitivity was evaluated for this reply. A zero-value
	// (SensitivityChecked == false, Sensitive == false) fails closed for
	// grouped catch-up summarization.
	SensitivityChecked bool
	// Proactive marks a message with trusted proactive provenance (e.g. a
	// confirmed unsolicited agent update, never inferred from a missing or
	// unauthorized parent link alone).
	Proactive bool
	// OrdinaryLiveAuthorized is an explicit positive Hub-side provenance signal
	// confirming #13355 ordinary-message Live authorization (canonical
	// (conversation_id, message_id) in an authorized Live conversation with
	// live source rights). It allows parentless ordinary messages into grouped
	// catch-up without ever fabricating ParentVerified.
	OrdinaryLiveAuthorized bool
	CreatedAt              time.Time
	Recapped               bool
	RecapOutcome           string
	ReplayOffered          bool
	PriorAttempt           bool
	Revision               int64
	CreatedRevision        int64
}

// ReplyRecord tracks the durable state of a reply within the session.
type ReplyRecord struct {
	IncomingReply
	ArrivalSeq             uint64
	PlaybackState          CardPlaybackState
	SpeechFailedReason     string
	CardDisplayed          bool
	CardPreserved          bool
	HasRemainder           bool
	AwaitExplicitSelection bool
	Completed              bool
	Dismissed              bool
	IsBacklog              bool
	Recapped               bool
	RecapOutcome           string
	RecapAttempted         bool

	// Ephemeral in-memory rendition state (never persisted; Summary is immutable).
	CachedSummary    string
	SummaryAttempted bool
	SummaryOmitted   bool
	ActiveRendition  RenditionKind

	// FreshProactive marks a live-arrival delivery whose first automatic read
	// may use the proactive intro copy. It is consumed by the first play attempt.
	FreshProactive bool
	introStyle     introStyle
}

// isConfirmedProactive reports whether rec carries trusted proactive provenance
// (explicitly marked proactive and not linked to a parent message). It is never
// inferred from a missing parent link alone.
func (rec *ReplyRecord) isConfirmedProactive() bool {
	return rec != nil && rec.Proactive && rec.ReplyToMessageID == "" && strings.TrimSpace(rec.ParentQuestion) == ""
}

// DefaultMaxUtteranceBytes is the default in-memory PCM16 buffer cap per
// active utterance when SessionConfig.MaxUtteranceBytes is unset.
const DefaultMaxUtteranceBytes int64 = 12 * 1024 * 1024

// NoDispatchOutcomeText is the canonical assistant caption emitted when a
// committed voice turn completes with neither a tool call nor an allowed
// clarification question. It intentionally omits any dispatch receipt or
// "sent" wording.
const NoDispatchOutcomeText = "No message was dispatched. Say which agent or project to message and try again."

// CloseReasonIdleTimeoutInFlightTurn is the sanitized SessionCloseMessage.Reason
// emitted when idle timeout interrupts an in-flight committed voice turn.
const CloseReasonIdleTimeoutInFlightTurn = "idle_timeout_in_flight_turn"

// ErrUnmatchedInputEnd is returned by HandleInputEnd when the input.end
// utterance_id and stream_id do not match any active input utterance.
var ErrUnmatchedInputEnd = errors.New("no matching active input utterance")

// IsUnmatchedInputEnd reports whether err indicates an unmatched input.end.
func IsUnmatchedInputEnd(err error) bool {
	return errors.Is(err, ErrUnmatchedInputEnd)
}

// IdleTimeoutOutcome describes the result of evaluating a session's idle timeout.
type IdleTimeoutOutcome struct {
	TimedOut                bool
	InterruptedInFlightTurn bool
}

// ReplyAckAction classifies a terminal reply acknowledgment produced by Session.
type ReplyAckAction string

const (
	ReplyAckCompleted ReplyAckAction = "completed"
	ReplyAckDismissed ReplyAckAction = "dismissed"
)

// ReplyAckEvent records a validated terminal reply completion or explicit
// dismissal ready to be persisted by the Hub.
type ReplyAckEvent struct {
	MessageID string
	Action    ReplyAckAction
}

// ReplyDiagEvent is a strictly content-free observational event emitted by
// Session during delayed-reply delivery and explicit Play handling. Callbacks
// receive events synchronously under Session.mu and must not call back into
// Session.
type ReplyDiagEvent struct {
	Stage              string
	Outcome            string
	MessageID          string
	HoldReason         string
	PlaybackKind       string
	SpeechFailedReason string
	// MismatchSubreason is a fixed content-free code (speech.MismatchSubreason)
	// set only when SpeechFailedReason is transcript_mismatch or transcript_partial.
	MismatchSubreason string
	// TranscriptShape is the content-free delta shape of the provider
	// transcript (counts only), set on transcript verification stages when
	// the provider reports it.
	TranscriptShape   *TranscriptShape
	PlayRefusalReason string
	DurationMs        int64
	DurationState     string
	ManualPlay        bool

	// Content-free single-reply renderer metrics (populated only on Stage "reply.render").
	// Never carries reply text, question text, or raw IDs.
	RenderOutcome               string
	RenderModelInvoked          bool
	RenderPromptTokens          int
	RenderOutputTokens          int
	RenderTotalTokens           int
	RenderEstimatedCostMicroUSD int64
}

// SessionConfig configures a deterministic Hub Voice Session.
type SessionConfig struct {
	// DiagProvider is the bounded provider name ("openai" or "gemini") reported
	// in per-turn diagnostics; any other value is reported as "unknown".
	DiagProvider       string
	SessionID          string
	UserID             string
	ConversationID     string
	CreditWindowFrames int
	IdleTimeout        time.Duration
	Clock              func() time.Time
	// MaxTimelineEvents caps the in-memory timeline ring when > 0 (0 = unlimited).
	MaxTimelineEvents int
	// MaxRetainedReplies caps retained replies when > 0, pruning oldest
	// completed or dismissed replies first (0 = unlimited).
	MaxRetainedReplies int
	// MaxUtteranceBytes caps bounded in-memory PCM16 buffering per active
	// utterance (<= 0 defaults to DefaultMaxUtteranceBytes).
	MaxUtteranceBytes int64
	// FeedCorrelation enables additive v1 feed-correlation fields on Hub->Client
	// envelopes (reply_to_message_id on reply.card; request_id/utterance_id on
	// caption.update). Must stay false for strict unupgraded v1 clients so
	// DisallowUnknownFields decoders never reject Hub emissions.
	FeedCorrelation bool
	// MaxQueuedTurns and MaxQueuedTurnBytes bound the committed-turn queue of a
	// session that negotiated auto_turns (<= 0 selects the defaults).
	// Sessions that did not negotiate keep a single pending slot.
	MaxQueuedTurns     int
	MaxQueuedTurnBytes int64
	// EvidenceObserver, when set, receives the sealed per-turn input evidence
	// snapshot before it is zeroed at the end of RunCommittedTurn.
	EvidenceObserver EvidenceObserver
	// EnforcePreSendGround enables pre-send grounding enforcement inside
	// Session.guardedSend for speech-origin sends (ptone/scion#12555, O2 staging).
	// Production Hub wiring keeps this OFF in G3b until the web draft card +
	// blank composer slice (G6) is merged and owner confirms the flip.
	EnforcePreSendGround bool
	// SpokenConfirm, when non-nil, switches speech sends to the spoken
	// confirmation flow (ptone/scion#12763): exact readback, a separate
	// verified spoken confirmation, and atomic mode/revision rechecks. Obsolete
	// manual and draft send frames are rejected while it is set.
	SpokenConfirm *SpokenConfirmConfig
	// DraftSink optionally overrides the built-in in-memory session draft store
	// when receiving grounded Draft verdicts from Session.guardedSend.
	DraftSink DraftSink
	// ReadKinds is the set of read_context kinds the Hub declares to the
	// provider adapter for the connection that created the session (nil: the
	// four legacy kinds when recall is negotiated). Read gating inside the
	// Session is set with SetReadKinds, which also replaces it on reattach.
	ReadKinds []recall.Kind
	// DraftTTL overrides DefaultDraftTTL (120s) for server-authoritative draft
	// expiry (useful for deterministic expiry tests).
	DraftTTL time.Duration
	// DraftAllowed optionally overrides whether the session grants the
	// independent "draft" capability (nil defaults to true per O10).
	DraftAllowed *bool
	// RecallAllowed controls whether the session grants the independent
	// "recall" capability when requested in session.hello.
	RecallAllowed bool
	// Directory optionally supplies the session's authorized agent directory
	// for ground.Decide cross-project and prefix-collision checks.
	Directory []DirectoryAgent
	// CatalogFacts optionally seeds the Hub-owned session capability inventory.
	// When non-nil, prepared help, filtered read_context enforcement, and
	// /voice disclosure derive strictly from catalog.Resolve(*CatalogFacts).
	CatalogFacts *catalog.SessionFacts
}

type captionCorrelation struct {
	RequestID         string
	UtteranceID       string
	OutcomeKind       DirectOutcomeKind
	Rendition         RenditionKind
	AttemptID         string
	VisibleKind       VisibleAnswerKind
	SkipVisibleRecord bool
}

type activeInputState struct {
	UtteranceID string
	StreamID    uint32
	Trigger     InputTrigger
	Transcript  string
	RequestID   string
	AudioFormat AudioFormat
	AudioBuf    []byte
	NextSeq     uint64
	FrameCount  int
	ByteCount   int64
	// StartedAt is when the Hub accepted input.start, used to check capture
	// boundaries against playback windows.
	StartedAt time.Time
	// WindowChallenge is the spoken-confirmation window challenge that was
	// open when this stream started ("" when none was). FirstSeq is the
	// sequence number of the first audio frame actually received.
	WindowChallenge string
	FirstSeq        uint64
	// CaptureGen is the debug capture generation in force when input.start
	// was accepted. It is carried through commit so a capture started or
	// replaced mid-utterance never claims the turn.
	CaptureGen uint64
}

// maxPendingCues bounds how many unacked cue streams are remembered.
const maxPendingCues = 4

// cueStreamState identifies an emitted cue stream awaiting its client ack.
type cueStreamState struct {
	Epoch      uint64
	PlaybackID string
	Generation uint64
	// LastSeq is the sequence of the cue's final frame (0 for a single-frame
	// cue). Client acks for any sequence up to it are consumed quietly.
	LastSeq int64
	// Cancelled marks a multi-frame cue the Hub already ended with
	// playback.end(cancelled); late client acks are still consumed quietly.
	Cancelled bool
}

type activePlaybackState struct {
	PlaybackID    string
	StreamID      uint32
	Epoch         uint64
	Generation    uint64
	AttemptID     string
	Kind          PlaybackKind
	Automatic     bool
	MessageIDs    []string
	Frames        [][]byte
	StartSeq      int64
	LastSentSeq   int64
	LastAckedSeq  int64
	GeneratedSent bool
	FirstAudioLog bool
	CaptionText   string
	CaptionSpanID string
	CaptionCorr   captionCorrelation
	RecapID       string
	// RecapPresented is true once this grouped catch-up recap's presentation
	// order has been committed via foreground recap.presented or validated
	// playback.ack(completed) at EOF.
	RecapPresented bool
	// RecapSuperseded is true if an explicit focus choice, clear, refusal, or
	// newer recall answer superseded this uncommitted recap during playback.
	RecapSuperseded bool
	// RecapSources freezes the presented order of a grouped catch-up recap at
	// playback start so removing/dismissing an entry before commit keeps its
	// unavailable position instead of shifting later ordinals.
	RecapSources []focusedSourceRef
	// OrderedSlotsUnambiguous is true only when the Hub verified a complete
	// caption for the presented set with exactly one item per group in matching
	// bound order and provenance, and no dropped or merged slots.
	OrderedSlotsUnambiguous bool
	// SummarySourcesCommitted is true once the unordered summarySources ledger
	// has been committed for this recap via foreground recap.presented or EOF.
	SummarySourcesCommitted bool
	// StartedAt is when this playback began, used to bound the idle grace and
	// Phase 1 pre-generated watchdog window.
	StartedAt time.Time
	// GeneratedSentAt is when playback.end(generated) was emitted for this
	// attempt, anchoring the Phase 2 post-generated drain watchdog window.
	GeneratedSentAt time.Time
	// LastProgressAckAt is when LastAckedSeq last strictly advanced via real
	// forward client progress; duplicate or out-of-order acks never update it.
	LastProgressAckAt time.Time
	// SpokenReadback marks a spoken-confirmation readback stream whose
	// emission and acknowledgements feed the playback fence.
	SpokenReadback bool
	// RecallAccess is set only on a receipt playback of a recall answer with
	// cited sources; RevalidateRecallPlayback re-authorizes those sources.
	RecallAccess *recallPlaybackAccess
}

// PlaybackFrameCounters is a content-free, Session-local snapshot of Hub-side
// queued wire PCM16 playback frames for the active or most recent non-cue
// playback attempt.
//
// Each unit is one successfully queued non-empty wire PCM16 frame (at least
// one complete 16-bit sample, len(Payload) >= 2) measured on the Hub before
// transport. Neither counter proves client delivery, playback, or audibility.
//
// Counters carry no IDs, text, raw audio, or waveforms. Totals from the last
// non-cue attempt remain readable after completion or interruption until the
// next accepted non-cue playback start/resume or session teardown (Close). Cue
// streams neither clear nor increment these counters.
type PlaybackFrameCounters struct {
	EmittedPCMFrames        uint64
	EmittedNonzeroPCMFrames uint64
}

// playbackFrameCounterState tracks Session-local Hub queueing counters for a
// single non-cue playback attempt. Owned by Session.mu.
type playbackFrameCounterState struct {
	attemptPlaybackID string
	attemptGeneration uint64
	hasCounted        bool
	lastCountedSeq    uint64
	counts            PlaybackFrameCounters
}

type stopPlaybackOptions struct {
	emitCancel        bool
	cancelMessage     string
	timelineDetail    string
	replyState        CardPlaybackState
	hasRemainder      bool
	emitCard          bool
	skipMessageID     string
	recordInterrupted bool
}

// Session implements the Hub-side v1 voice session state machine, enforcing
// epoch/generation fencing, reconnect reconciliation, bounded credit pacing,
// idle timeout, receipt ordering, presence-vs-view separation, single playback
// ownership, and the 1D delayed-reply matrix.
//
// Independent state dimensions:
//   - Transport: connected, reconciled, epoch, lastActivity.
//   - User presence: userPresent (confirmed via PresenceActive or validated
//     input.start; removed via PresenceAway; preserved across transport
//     reconnect and view changes).
//   - View: inBackground, activeView (PresenceBackground changes view only and
//     never alters userPresent).
//   - Input: talking, activeInput (talking or live capture inhibits output;
//     PresenceActive cannot clear live capture; a later PresenceAway takes
//     priority over an old input ending).
//   - Output: at most one activePlayback bound to epoch, playback_id,
//     generation, and stream_id; every interruption routes through
//     stopActivePlaybackLocked; every audio emission passes canEmitAudioLocked.
type Session struct {
	mu                        sync.Mutex
	sessionID                 string
	userID                    string
	conversationID            string
	provider                  Provider
	dispatcher                Dispatcher
	clock                     func() time.Time
	startedAt                 time.Time
	lastActivity              time.Time
	idleTimeout               time.Duration
	creditWindowFrames        int
	audioFormat               AudioFormat
	maxTimelineEvents         int
	maxRetainedReplies        int
	maxUtteranceBytes         int64
	feedCorrelation           bool
	diagV1                    bool
	directAnswers             bool
	browserTimeZone           string
	recall                    recallState
	visibleAnswers            []VisibleAnswerRecord
	nextVisibleAnswerSeq      uint64
	debugTranscriptAllowed    bool
	debugTranscriptNegotiated bool
	debugSink                 DebugTranscriptSink
	debugRefResolver          DebugTranscriptRefResolver
	debugAttemptSeq           map[string]int
	debugTurnGen              map[uint64]uint64
	debugPlaybackGen          map[string]uint64

	// Committed-turn queue (see turn_queue.go). Owned by s.mu.
	turnQueue         []*CommittedTurn
	queuedBytes       int64
	admittedKeys      []turnKey
	turnNotify        chan struct{}
	maxQueuedTurns    int
	maxQueuedBytes    int64
	autoTurns         bool
	autoTurnsAllowed  bool
	offerStatusV1     bool
	catchupRecapV1    bool
	recapPresentAckV1 bool
	replyStateV1      bool
	draftAllowed      bool
	draftNegotiated   bool
	// spokenNegotiated records that the client advertised
	// CapabilitySpokenConfirmV1 and this Hub runs spoken confirmation.
	spokenNegotiated bool
	recallAllowed    bool
	recallNegotiated bool
	recallFocusV1    bool
	draftTTL         time.Duration
	drafts           *draftStore
	// onBeforeConsumeDraft is an optional test-only synchronization hook
	// invoked right before ConsumeDraft acquires s.mu. Nil in production.
	onBeforeConsumeDraft      func()
	replyRenderer             replyrender.ReplyRenderer
	replyRendererUserID       string
	replyRendererAllowed      bool
	replyRendererV1           bool
	lastLinkedRecapProvenance []replyrender.LinkedRecapProvenance
	memoryAllowed             bool
	memoryNegotiated          bool
	memoryVersion             int64
	inFlightTurnMemoryVersion int64
	memorySnapshot            memory.MemorySnapshot
	memoryHooks               MemorySessionHooks
	proposals                 map[string]*ServerProposal
	nextProposalSeq           uint64
	runnerActive              bool
	runnerEpoch               uint64
	runnerToken               uint64
	runnerSeq                 uint64

	// Single-slot explicit card-play worker (see card_play.go). Owned by s.mu.
	playRetryV1          bool
	pendingCardPlay      *PendingCardPlay
	activeCardPlay       *PendingCardPlay
	cardPlayNotify       chan struct{}
	cardPlayRunnerActive bool
	cardPlayRunnerEpoch  uint64
	cardPlayRunnerToken  uint64
	cardPlayRunnerSeq    uint64

	// Single-slot automatic delayed-reply playback worker (see reply_play.go). Owned by s.mu.
	pendingReplyPlay      *PendingReplyPlay
	activeReplyPlay       *PendingReplyPlay
	replyPlayNotify       chan struct{}
	replyPlayRunnerActive bool
	replyPlayRunnerEpoch  uint64
	replyPlayRunnerToken  uint64
	replyPlayRunnerSeq    uint64

	epoch          uint64
	generation     uint64
	outputFence    uint64
	cancelSeq      uint64
	turnSeq        uint64
	inFlightTurnID uint64
	// runningRequestID/runningUtteranceID identify the turn the serial runner
	// is executing so its stage errors can carry the utterance on negotiated
	// sessions.
	runningRequestID           string
	runningUtteranceID         string
	inFlightCancel             context.CancelFunc
	nextSynthID                uint64
	activeSynthID              uint64
	activeSynthMessageID       string
	activeSynthRefID           string
	advanceAfterCardPlayCancel bool
	inFlightSynthCancel        context.CancelFunc
	nextStreamID               uint32
	nextPlaybackID             uint64
	nextArrivalSeq             uint64
	nextCaptionSeq             uint64

	// Transport state.
	connected  bool
	reconciled bool

	// Independent user presence, view, and input state.
	userPresent  bool
	inBackground bool
	activeView   string
	talking      bool
	activeInput  *activeInputState

	// Single playback owner and reconnect retention.
	activePlayback *activePlaybackState
	// recallAccessCancelled fences the playback last cancelled on recall
	// access loss so its late client acks are consumed quietly.
	recallAccessCancelled recallPlaybackFence
	// recallCheckSeq numbers recall playback re-authorization checks so a
	// result applies only to the check it belongs to.
	recallCheckSeq uint64
	// recallCheckTimeout bounds one recall playback re-authorization check;
	// zero means DefaultRecallPlaybackCheckTimeout.
	recallCheckTimeout time.Duration
	// unackedPlayback retains an active playback across transport disconnect
	// until the client reconciles or completes it.
	unackedPlayback *activePlaybackState
	// pendingCues lists recently emitted local cue streams (oldest first)
	// whose client ack has not arrived. Cue streams never become
	// activePlayback, but clients ack them like any other playback; this lets
	// a matching ack be consumed quietly. Bounded by maxPendingCues.
	pendingCues []cueStreamState
	// playbackFrameCounters holds content-free Hub-side PCM16 frame queueing
	// totals for the active or most recent non-cue playback attempt.
	playbackFrameCounters playbackFrameCounterState

	replies                map[string]*ReplyRecord
	sentRequests           []sentRequest
	unknownSends           []unknownSendRecord
	pendingOrder           []string
	interruptedReplyID     string
	returnedWithPending    bool
	returnCuePending       bool
	catchupAfterNextTurn   bool
	catchupOffered         bool
	inFlightReceiptRequest string

	outboundMessages []Message
	outboundFrames   []AudioFrame
	// outboundOrder records the emit order of outboundMessages and
	// outboundFrames: true marks a binary frame, false a control message.
	outboundOrder        []bool
	pendingReplyAcks     []ReplyAckEvent
	pendingRecapAcks     []ReplyRecapAckEvent
	timeline             []TimelineEvent
	outboundHookID       uint64
	onOutboundReady      func()
	evidenceObserver     EvidenceObserver
	enforcePreSendGround bool
	spokenConfirm        *spokenConfirmState
	agentOffer           *agentOfferState
	draftSink            DraftSink
	directory            []DirectoryAgent
	withdrawnTurns       map[EvidenceTurnKey]struct{}
	withdrawnOrder       []EvidenceTurnKey
	sendingRequests      map[string]struct{}
	replyDiagHookID      uint64
	onReplyDiag          func(ReplyDiagEvent)
	turnDiagMu           sync.RWMutex
	onTurnDiag           func(TurnDiagEvent)
	turnDiagHookID       uint64
	diagProvider         string
	playbackStartCheck   func(PlaybackKind, []string) error
	extSubprotocol       bool
	inboxReadV1          bool
	continuity           bool
	playbackGate         func(ctx context.Context) bool
	autoPlaybackGate     func(ctx context.Context) bool
	activeSynthAutomatic bool

	// Grouped catch-up recap hooks and active claim ownership.
	accessChecker           func(ctx context.Context, senderAgentID string) bool
	recapClaimer            func(ctx context.Context, messageIDs []string) ([]string, func(), bool)
	activeRecapRelease      func()
	activeRecapClaimSynthID uint64
	activeRecapSynthIDs     []string

	proactiveAllowed        bool
	proactiveNegotiated     bool
	appReadinessV1          bool
	appReadinessAckV1       bool
	proactiveCatchupRecapV1 bool
	// lastReadiness is the Hub receipt time of the latest valid positive
	// app.readiness for the current epoch. It is independent of lastActivity
	// (the idle clock) and is written only by HandleAppReadiness.
	lastReadiness time.Time
	// micState is the client-reported mic state; mic_off until reported.
	micState             MicState
	activeProactiveSynth bool
	lastProactive        *lastProactiveRead
	visible              bool
	audioReady           bool
	userHesitating       bool
	foregroundClearAt    time.Time
	pendingProactiveAcks []ProactiveAckEvent

	// Hub-owned session capability inventory and content-free diagnostics.
	hasCatalog    bool
	catalogFacts  catalog.SessionFacts
	catalog       catalog.Snapshot
	helpCatalogV1 bool
	catalogDiag   CatalogDiagnostics

	// Spoken playback of pending replies (ptone/scion#12738) and read-only
	// Updates navigation routing (ptone/scion#13182).
	spokenPlayAllowed      bool
	spokenPresented        spokenPresentation
	summarySources         summarySourcesState
	summaryClarify         summaryClarifyState
	staleSummaryClarify    summaryClarifyState
	deferredGroupedCatchup bool
	userLocation           *time.Location
	unreadUpdatesCounter   UnreadUpdatesCounter

	// Stage 3 hands-free proactive triage focus isolation (ptone/scion#12549):
	// primaryFocus holds the user's original conversation focus (e.g. Design /
	// mockup) completely separate from activeUpdateRef, which is set ONLY when
	// a proactive update was spoken or explicitly presented/opened in this
	// session (never for unheard background updates).
	primaryFocus           *PrimaryFocusRef
	activeUpdateRef        *ProactiveUpdateRef
	presentedUpdates       []ProactiveUpdateRef
	activeDigestOffer      *ProactiveDigestOfferRef
	proactiveTriager       ProactiveTriager
	onDigestHighlightsRead func()
	onDigestDeferred       func()

	// Exact-ID full-original loader for preview-only replies on RenditionFull.
	fullOriginalLoader FullOriginalLoader
}

// NewSession constructs a Hub voice session wired to a Provider and Dispatcher.
// For the deterministic simulator, a newly created foreground session begins
// with confirmed user presence.
func NewSession(provider Provider, dispatcher Dispatcher, cfg SessionConfig) *Session {
	clk := cfg.Clock
	if clk == nil {
		clk = time.Now
	}
	sid := cfg.SessionID
	if sid == "" {
		sid = "vs_sim_0001"
	}
	cw := cfg.CreditWindowFrames
	if cw <= 0 {
		cw = DefaultCreditWindowFrames
	}
	if cw > MaxCreditWindowFrames {
		cw = MaxCreditWindowFrames
	}
	idle := cfg.IdleTimeout
	if idle <= 0 {
		idle = time.Duration(DefaultIdleTimeoutMs) * time.Millisecond
	}
	maxUtteranceBytes := cfg.MaxUtteranceBytes
	if maxUtteranceBytes <= 0 {
		maxUtteranceBytes = DefaultMaxUtteranceBytes
	}
	now := clk()
	draftAllowed := cfg.EnforcePreSendGround
	if cfg.DraftAllowed != nil {
		draftAllowed = *cfg.DraftAllowed
	}
	draftTTL := cfg.DraftTTL
	if draftTTL <= 0 {
		draftTTL = DefaultDraftTTL
	}
	dir := slices.Clone(cfg.Directory)
	if len(dir) == 0 {
		if dp, ok := dispatcher.(interface{ Directory() []DirectoryAgent }); ok {
			dir = dp.Directory()
		}
	}
	sess := &Session{
		sessionID:            sid,
		diagProvider:         cfg.DiagProvider,
		userID:               cfg.UserID,
		conversationID:       cfg.ConversationID,
		provider:             provider,
		dispatcher:           dispatcher,
		clock:                clk,
		startedAt:            now,
		lastActivity:         now,
		idleTimeout:          idle,
		creditWindowFrames:   cw,
		audioFormat:          DefaultAudioFormat(),
		maxTimelineEvents:    cfg.MaxTimelineEvents,
		maxRetainedReplies:   cfg.MaxRetainedReplies,
		maxUtteranceBytes:    maxUtteranceBytes,
		feedCorrelation:      cfg.FeedCorrelation,
		turnNotify:           make(chan struct{}, 1),
		cardPlayNotify:       make(chan struct{}, 1),
		replyPlayNotify:      make(chan struct{}, 1),
		maxQueuedTurns:       cfg.MaxQueuedTurns,
		maxQueuedBytes:       cfg.MaxQueuedTurnBytes,
		draftAllowed:         draftAllowed,
		recallAllowed:        cfg.RecallAllowed,
		draftTTL:             draftTTL,
		drafts:               newDraftStore(now),
		evidenceObserver:     cfg.EvidenceObserver,
		enforcePreSendGround: cfg.EnforcePreSendGround,
		draftSink:            cfg.DraftSink,
		directory:            dir,
		withdrawnTurns:       make(map[EvidenceTurnKey]struct{}),
		sendingRequests:      make(map[string]struct{}),
		userPresent:          true,
		replies:              make(map[string]*ReplyRecord),
	}
	if cfg.SpokenConfirm != nil {
		sess.spokenConfirm = newSpokenConfirmState(*cfg.SpokenConfirm)
		sess.enforcePreSendGround = true
	}
	if cfg.CatalogFacts != nil {
		facts := *cfg.CatalogFacts
		if facts.Revision == 0 {
			facts.Revision = 1
		}
		sess.hasCatalog = true
		sess.catalogFacts = facts
		sess.catalog = catalog.Resolve(facts)
	}
	return sess
}

// SetFeedCorrelation toggles emission of additive v1 feed-correlation fields
// (negotiated via the scion.voice.v1.feed WebSocket subprotocol).
func (s *Session) SetFeedCorrelation(enabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.feedCorrelation = enabled
}

// SetExtSubprotocol records whether the connection negotiated the shared
// additive subprotocol SubprotocolV1Ext ("scion.voice.v1.ext").
func (s *Session) SetExtSubprotocol(enabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.extSubprotocol = enabled
}

// ContinuityNegotiated reports whether the "continuity" capability was granted
// for the current session epoch over SubprotocolV1Ext.
func (s *Session) ContinuityNegotiated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.continuity
}

// SetPlaybackGate registers an optional callback consulted before automatic
// playback synthesis begins. When fn returns false, automatic playback is
// skipped (text cards only) without emitting speech_failed.
func (s *Session) SetPlaybackGate(fn func(ctx context.Context) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.playbackGate = fn
}

// SetAutoPlaybackGate registers an optional callback consulted before synthesis
// and again before output emission for automatic PlaybackKindReply and
// PlaybackKindCatchupRecap streams (e.g. device muted, quiet hours, or
// allow_announcements=false). Intentional manual playback and foreground
// dialogue do not consult this gate.
func (s *Session) SetAutoPlaybackGate(fn func(ctx context.Context) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.autoPlaybackGate = fn
}

// HasActiveAutomaticPlayback reports whether an automatic reply/recap playback
// or automatic synthesis is currently active.
func (s *Session) HasActiveAutomaticPlayback() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return (s.activePlayback != nil && s.activePlayback.Automatic) ||
		s.activeReplyPlay != nil ||
		(s.activeSynthID != 0 && s.activeSynthAutomatic)
}

// IsAutomaticPlaybackGeneration reports whether generation gen belongs to the
// currently active automatic playback stream (or an automatic cue preceding it).
func (s *Session) IsAutomaticPlaybackGeneration(gen uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activePlayback != nil && s.activePlayback.Automatic && s.activePlayback.Generation == gen {
		return true
	}
	if s.activeReplyPlay != nil || (s.activeSynthID != 0 && s.activeSynthAutomatic) {
		for _, c := range s.pendingCues {
			if c.Generation == gen {
				return true
			}
		}
	}
	return false
}

// InterruptActiveAutomaticPlayback cancels any in-flight automatic reply/recap
// synthesis and stops any active automatic PlaybackKindReply or
// PlaybackKindCatchupRecap stream without affecting intentional manual playback
// or foreground dialogue. Returns true if an automatic stream or synthesis was
// interrupted.
func (s *Session) InterruptActiveAutomaticPlayback(reason string) bool {
	s.mu.Lock()
	hasAutoPB := s.activePlayback != nil && s.activePlayback.Automatic
	hasAutoSynth := s.activeSynthID != 0 && s.activeSynthAutomatic
	hasAutoReply := s.pendingReplyPlay != nil || s.activeReplyPlay != nil
	if !hasAutoPB && !hasAutoSynth && !hasAutoReply {
		s.mu.Unlock()
		return false
	}
	s.outputFence++
	if hasAutoSynth {
		s.cancelInFlightSynthLocked()
	}
	if hasAutoReply {
		s.cancelReplyPlayForStopLocked()
	}
	if hasAutoPB || hasAutoSynth || hasAutoReply {
		s.cancelPendingCuesLocked(reason)
	}
	if hasAutoPB {
		s.stopActivePlaybackLocked(stopPlaybackOptions{
			emitCancel:     true,
			cancelMessage:  reason,
			timelineDetail: reason,
			replyState:     CardPlaybackInterrupted,
			hasRemainder:   true,
			emitCard:       true,
		})
	}
	notify := s.onOutboundReady
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	return true
}

// InterruptActivePlayback cancels any in-flight speech synthesis and stops
// active playback (emitting playback.end with reason "cancelled") when the
// session loses or releases its playback ownership lease.
func (s *Session) InterruptActivePlayback(reason string) {
	s.mu.Lock()
	s.outputFence++
	s.cancelInFlightSynthLocked()
	s.cancelPendingCuesLocked(reason)
	if s.activePlayback != nil {
		s.stopActivePlaybackLocked(stopPlaybackOptions{
			emitCancel:     true,
			cancelMessage:  reason,
			timelineDetail: reason,
			replyState:     CardPlaybackInterrupted,
			hasRemainder:   true,
			emitCard:       true,
		})
	}
	notify := s.onOutboundReady
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
}

// SetBrowserTimeZone records the validated browser IANA zone from a hello that
// negotiated time zone support. An invalid or empty name clears it.
func (s *Session) SetBrowserTimeZone(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := speech.ValidZone(name); !ok {
		name = ""
	}
	s.browserTimeZone = name
}

// ListenerContext returns the speech context for playback now: the saved
// preference zone wins, then the browser zone, otherwise no zone.
func (s *Session) ListenerContext(preference string) speech.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	return speech.NewContext(s.clock, preference, s.browserTimeZone)
}

// Epoch returns the current server-issued session/ownership epoch.
func (s *Session) Epoch() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.epoch
}

// Generation returns the latest playback generation fence.
func (s *Session) Generation() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.generation
}

// HasActiveInput reports whether an input utterance stream is currently open.
func (s *Session) HasActiveInput() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeInput != nil
}

// MatchesActiveInput reports whether an open input utterance stream matches
// the given utterance_id and stream_id.
func (s *Session) MatchesActiveInput(utteranceID string, streamID uint32) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeInput != nil && s.activeInput.UtteranceID == utteranceID && s.activeInput.StreamID == streamID
}

// ActiveInputRequestID returns the request_id of the currently open input
// utterance stream, or "" if no input stream is open.
func (s *Session) ActiveInputRequestID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeInput == nil {
		return ""
	}
	return s.activeInput.RequestID
}

// DiscardActiveInput immediately zeroes and drops any buffered PCM16 audio
// for an open input stream and releases active capture state.
func (s *Session) DiscardActiveInput() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearActiveInputLocked()
	s.talking = false
}

// OutboundMessages returns a snapshot of all control messages emitted by the Hub.
func (s *Session) OutboundMessages() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Message, len(s.outboundMessages))
	copy(out, s.outboundMessages)
	return out
}

// OutboundFrames returns a snapshot of all binary audio frames emitted by the Hub.
func (s *Session) OutboundFrames() []AudioFrame {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]AudioFrame, len(s.outboundFrames))
	copy(out, s.outboundFrames)
	return out
}

// DrainOutbound atomically removes and returns all queued outbound control
// messages and binary audio frames. It discards their relative emit order; use
// DrainOutboundOrdered for wire writes.
func (s *Session) DrainOutbound() ([]Message, []AudioFrame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	msgs := s.outboundMessages
	frames := s.outboundFrames
	s.outboundMessages = nil
	s.outboundFrames = nil
	s.outboundOrder = nil
	return msgs, frames
}

// OutboundItem is one queued outbound wire item: a control message (Frame is
// nil) or a binary audio frame (Frame is non-nil).
type OutboundItem struct {
	Message Message
	Frame   *AudioFrame
}

// DrainOutboundOrdered atomically removes all queued outbound items and
// returns them in the order the session emitted them, so control messages and
// binary frames stay interleaved exactly as produced.
func (s *Session) DrainOutboundOrdered() []OutboundItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.drainOutboundOrderedLocked()
}

// DrainOutboundOrderedIfEpoch atomically removes and returns all queued
// outbound items only while the session is still at epoch. A superseded
// connection's flush path uses it so a successor that already completed
// session.hello (and so advanced the epoch) never has its outbound messages
// stolen and written to the predecessor's socket. It reports whether the drain
// ran.
func (s *Session) DrainOutboundOrderedIfEpoch(epoch uint64) ([]OutboundItem, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.epoch != epoch {
		return nil, false
	}
	return s.drainOutboundOrderedLocked(), true
}

func (s *Session) drainOutboundOrderedLocked() []OutboundItem {
	items := make([]OutboundItem, 0, len(s.outboundOrder))
	mi, fi := 0, 0
	for _, isFrame := range s.outboundOrder {
		if isFrame {
			// The backing array is handed to the caller below (the session slices
			// are reset to nil), so the item may point into it without aliasing.
			items = append(items, OutboundItem{Frame: &s.outboundFrames[fi]})
			fi++
		} else {
			items = append(items, OutboundItem{Message: s.outboundMessages[mi]})
			mi++
		}
	}
	s.outboundMessages = nil
	s.outboundFrames = nil
	s.outboundOrder = nil
	return items
}

// SetOnOutboundReady registers an optional callback invoked with s.mu released
// whenever a mid-turn authoritative message (such as tool.result) is queued and
// should be flushed promptly to the transport without waiting for downstream
// provider speech synthesis. It returns an unregister function that clears only
// this registration, making it safe across reconnects and supersession.
func (s *Session) SetOnOutboundReady(fn func()) func() {
	s.mu.Lock()
	s.outboundHookID++
	id := s.outboundHookID
	s.onOutboundReady = fn
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		if s.outboundHookID == id {
			s.onOutboundReady = nil
		}
		s.mu.Unlock()
	}
}

// SetOnReplyDiag registers an observational callback invoked synchronously
// with strictly content-free ReplyDiagEvents during delayed-reply delivery and
// explicit Play handling. The callback must not call back into Session.
// Calling the returned unregister function clears the hook only if no newer
// registration superseded it.
func (s *Session) SetOnReplyDiag(fn func(ReplyDiagEvent)) func() {
	s.mu.Lock()
	s.replyDiagHookID++
	id := s.replyDiagHookID
	s.onReplyDiag = fn
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		if s.replyDiagHookID == id {
			s.onReplyDiag = nil
		}
		s.mu.Unlock()
	}
}

// SetPlaybackStartCheck installs an optional pre-check invoked inside
// beginPlaybackWithFramesLocked before emitting playback.start. Passing nil
// clears the check.
func (s *Session) SetPlaybackStartCheck(fn func(PlaybackKind, []string) error) {
	s.mu.Lock()
	s.playbackStartCheck = fn
	s.mu.Unlock()
}

func (s *Session) emitReplyDiagLocked(ev ReplyDiagEvent) {
	if s.onReplyDiag != nil {
		s.onReplyDiag(ev)
	}
}

// DrainReplyAcks atomically removes and returns all validated terminal reply
// completion or dismissal events accumulated since the last drain.
func (s *Session) DrainReplyAcks() []ReplyAckEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	acks := s.pendingReplyAcks
	s.pendingReplyAcks = nil
	return acks
}

// Close tears down the session immediately, cancelling any in-flight provider
// turn, zeroing any buffered input audio, stopping active playback, and
// clearing retained transport state.
func (s *Session) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelInFlightTurnLocked()
	s.cancelInFlightSynthLocked()
	s.releaseRecapClaimLocked()
	for _, ev := range s.pendingRecapAcks {
		if ev.Release != nil {
			ev.Release()
		}
	}
	s.pendingRecapAcks = nil
	s.activeRecapSynthIDs = nil
	s.clearActiveInputLocked()
	s.clearTurnQueueLocked()
	s.clearPendingInboxConfirmLocked()
	s.clearActiveDraftsOnReconnectLocked()
	s.supersedePendingProposalsLocked(ProposalStateSuperseded)
	if s.activePlayback != nil {
		s.recordTimelineLocked(TimelineStop, s.activePlayback.Generation, firstID(s.activePlayback.MessageIDs), s.activePlayback.PlaybackID, "session_closed")
		s.activePlayback = nil
	}
	s.unackedPlayback = nil
	s.pendingCues = nil
	s.playbackFrameCounters = playbackFrameCounterState{}
	s.visibleAnswers = nil
	s.debugAttemptSeq = nil
	s.debugTurnGen = nil
	s.debugPlaybackGen = nil
	s.onOutboundReady = nil
	s.onReplyDiag = nil
	s.talking = false
	s.connected = false
	s.reconciled = false
	s.appReadinessAckV1 = false
	s.proactiveCatchupRecapV1 = false
}

// Timeline returns a snapshot of the session's structured timeline log.
func (s *Session) Timeline() []TimelineEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]TimelineEvent, len(s.timeline))
	copy(out, s.timeline)
	return out
}

// Reply returns a copy of the tracked ReplyRecord for messageID, if present.
func (s *Session) Reply(messageID string) (ReplyRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.replies[messageID]
	if !ok {
		return ReplyRecord{}, false
	}
	return *rec, true
}

// PendingReplyIDs returns the current uncompleted, undismissed reply IDs in arrival order.
func (s *Session) PendingReplyIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.pendingOrder))
	for _, id := range s.pendingOrder {
		if rec, ok := s.replies[id]; ok && !rec.Completed && !rec.Dismissed {
			out = append(out, id)
		}
	}
	return out
}

// BeginTransportConnect simulates accepting a new WebSocket connection prior to
// receiving session.hello. Outbound audio is strictly gated until HandleHello
// reconciles, and lastActivity is reset so the new transport gets a full bounded
// idleTimeout window.
func (s *Session) BeginTransportConnect() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pendingCues = nil
	if s.activePlayback != nil {
		s.unackedPlayback = s.activePlayback
		s.activePlayback = nil
	}
	s.connected = true
	s.reconciled = false
	s.lastActivity = s.clock()
	s.lastReadiness = time.Time{}
}

// Disconnect simulates an abrupt transport drop before playback completion.
// Outbound audio is suppressed immediately and any unacked playback is retained
// for reconnect reconciliation. Confirmed user presence is preserved across the
// transport drop.
func (s *Session) Disconnect() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.disconnectLocked()
}

// DisconnectIfEpoch runs Disconnect only while the session is still at epoch.
// A superseded connection's teardown uses it so a successor that already
// completed session.hello (and so advanced the epoch) is not torn down by the
// predecessor's late cleanup. The epoch check and the disconnect are atomic.
// It reports whether the disconnect ran.
func (s *Session) DisconnectIfEpoch(epoch uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.epoch != epoch {
		return false
	}
	s.disconnectLocked()
	return true
}

func (s *Session) disconnectLocked() {
	s.pendingCues = nil
	s.cancelInFlightTurnLocked()
	s.cancelInFlightSynthLocked()
	s.clearCardPlayLocked("disconnected")
	s.clearReplyPlayLocked()
	s.releaseRecapClaimLocked()
	s.activeRecapSynthIDs = nil
	s.clearActiveInputLocked()
	s.clearTurnQueueLocked()
	s.clearPendingInboxConfirmLocked()
	s.clearActiveDraftsOnReconnectLocked()
	s.supersedePendingProposalsLocked(ProposalStateSuperseded)
	if s.activePlayback != nil {
		s.recordTimelineLocked(TimelineStop, s.activePlayback.Generation, firstID(s.activePlayback.MessageIDs), s.activePlayback.PlaybackID, "transport_disconnect")
		s.unackedPlayback = s.activePlayback
		s.activePlayback = nil
	}
	s.talking = false
	s.connected = false
	s.reconciled = false
	s.appReadinessAckV1 = false
	s.proactiveCatchupRecapV1 = false
}

// HandleHello processes client session.hello, issues a new monotonic epoch,
// negotiates format/credit window, reconciles playback cursors, and emits
// session.ready. Reconnect preserves prior confirmed user presence and never
// infers return from hello or pending count alone.
func (s *Session) HandleHello(ctx context.Context, hello SessionHelloMessage) (SessionReadyMessage, error) {
	if err := hello.Validate(); err != nil {
		return SessionReadyMessage{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// If a second session.hello arrives on a still-connected session without an
	// intervening Disconnect/BeginTransportConnect, transition any live playback
	// into unackedPlayback and clear activeInput so cursor reconciliation runs
	// cleanly instead of wedging the playback queue.
	if s.activePlayback != nil {
		s.recordTimelineLocked(TimelineStop, s.activePlayback.Generation, firstID(s.activePlayback.MessageIDs), s.activePlayback.PlaybackID, "session_takeover")
		s.unackedPlayback = s.activePlayback
		s.activePlayback = nil
	}
	s.cancelInFlightTurnLocked()
	s.cancelInFlightSynthLocked()
	s.clearCardPlayLocked("superseded")
	s.clearReplyPlayLocked()
	s.clearActiveInputLocked()
	s.clearTurnQueueLocked()
	s.admittedKeys = nil
	s.talking = false
	// Discard any unflushed outbound items queued under the prior epoch so a
	// superseded connection's late emits (for example debug.transcript.state or
	// binary audio frames) never leak onto the successor socket ahead of the
	// new epoch's session.ready.
	s.outboundMessages = nil
	s.outboundFrames = nil
	s.outboundOrder = nil

	s.epoch++
	// Implicit and explicit recall focus belong to the connection that heard
	// them: a new epoch starts with no focus and no refused selection.
	s.recall.focus = nil
	s.recall.focusRefusedEpoch = 0
	s.recall.incompleteRecapEpoch = 0
	s.clearActiveDraftsOnReconnectLocked()
	s.autoTurns = s.autoTurnsAllowed && hello.HasCapability(CapabilityAutoTurns)
	s.offerStatusV1 = hello.HasCapability(CapabilityOfferStatusV1)
	s.diagV1 = hello.HasCapability(CapabilityDiagnosticsV1)
	s.playRetryV1 = hello.HasCapability(CapabilityPlayRetryV1)
	s.catchupRecapV1 = hello.HasCapability(CapabilityCatchupRecapV1)
	s.recapPresentAckV1 = s.extSubprotocol && s.catchupRecapV1 && hello.HasCapability(CapabilityRecapPresentAckV1)
	s.replyStateV1 = hello.HasCapability(CapabilityReplyStateV1)
	// Align negotiated draft capability with runtime EnforcePreSendGround:
	// never promise draft/confirmation flows on a Hub that is not enforcing,
	// while preserving O5 independent hello/ready negotiation for old peers.
	s.draftNegotiated = s.enforcePreSendGround && s.draftAllowed && hello.HasCapability(CapabilityDraft)
	s.spokenNegotiated = s.spokenConfirm != nil && hello.HasCapability(CapabilitySpokenConfirmV1)
	s.recallNegotiated = s.recallAllowed && hello.HasCapability(CapabilityRecall)
	s.recallFocusV1 = s.recall.enabled && hello.HasCapability(CapabilityRecallFocusV1)
	s.directAnswers = hello.HasCapability(CapabilityDirectAnswers)
	s.helpCatalogV1 = hello.HasCapability(CapabilityHelpCatalogV1)
	s.replyRendererV1 = s.replyRendererAllowed && hello.HasCapability(CapabilityReplyRendererV1)
	s.continuity = s.extSubprotocol && hello.HasCapability(CapabilityContinuity)
	s.memoryNegotiated = s.extSubprotocol && s.memoryAllowed && hello.HasCapability(CapabilityMemory)
	s.proactiveNegotiated = s.extSubprotocol && s.proactiveAllowed && hello.HasCapability(CapabilityProactive)
	s.appReadinessV1 = s.proactiveNegotiated && hello.HasCapability(CapabilityAppReadinessV1)
	s.appReadinessAckV1 = s.appReadinessV1 && hello.HasCapability(CapabilityAppReadinessAckV1)
	s.proactiveCatchupRecapV1 = s.proactiveNegotiated && hello.HasCapability(CapabilityProactiveCatchupRecapV1)
	s.lastReadiness = time.Time{}
	s.micState = MicStateOff
	s.debugTranscriptNegotiated = s.debugTranscriptAllowed && hello.HasCapability(CapabilityDebugTranscriptV1)
	if s.extSubprotocol {
		s.visible = hello.Visible
		s.audioReady = hello.AudioReady
	} else {
		s.visible = true
		s.audioReady = true
	}
	s.userHesitating = false
	// inbox_read_v1 needs the ext subprotocol, the Hub enabling the inbox kind
	// for this session, and the client asking for it. Never on other
	// subprotocols.
	s.inboxReadV1 = s.extSubprotocol && s.recall.enabled && recall.HasKind(s.recall.kinds, recall.KindInbox) &&
		hello.HasCapability(CapabilityInboxReadV1)
	s.connected = true
	s.reconciled = true
	s.lastActivity = s.clock()
	s.refreshForegroundClearLocked()
	s.audioFormat = hello.Audio

	if hello.RequestedCreditWindow > 0 {
		cw := hello.RequestedCreditWindow
		if cw > MaxCreditWindowFrames {
			cw = MaxCreditWindowFrames
		}
		s.creditWindowFrames = cw
	}

	var resumeFromSeq int64
	var playbackToResume *activePlaybackState

	if s.unackedPlayback != nil {
		upb := s.unackedPlayback
		s.unackedPlayback = nil

		if upb.Kind != PlaybackKindReply {
			// Offer/cue/receipt streams never consume underlying pending replies on reconnect.
			if (upb.Kind == PlaybackKindReceipt || upb.Kind == PlaybackKindClarification) && upb.LastAckedSeq >= 0 {
				s.markVisibleAnswerInterruptedLocked(upb.PlaybackID)
			}
			if s.pendingCountLocked() > 0 {
				s.returnedWithPending = true
			}
		} else if hello.Cursor != nil &&
			hello.Cursor.PlaybackID == upb.PlaybackID &&
			hello.Cursor.Generation == upb.Generation &&
			hello.Cursor.LastAckedSeq <= upb.LastSentSeq &&
			hello.Cursor.CommittedSeq <= upb.LastSentSeq &&
			hello.Cursor.BufferedSeq <= upb.LastSentSeq {
			lastFrameIdx := int64(len(upb.Frames) - 1)
			// Require explicit matching completion evidence (all reply IDs present in
			// CompletedIDs alongside a matching playback/generation and final-frame ack).
			// A progress ack at EOF alone does not prove completion.
			allCompletedInCursor := upb.GeneratedSent &&
				hello.Cursor.LastAckedSeq == lastFrameIdx &&
				len(upb.MessageIDs) > 0 &&
				len(hello.Cursor.CompletedIDs) > 0
			if allCompletedInCursor {
				for _, mid := range upb.MessageIDs {
					if !slices.Contains(hello.Cursor.CompletedIDs, mid) {
						allCompletedInCursor = false
						break
					}
				}
			}

			switch {
			case slices.Contains(hello.Cursor.SupersededIDs, upb.PlaybackID):
				// Explicitly superseded on client; keep reply recoverable and wait for explicit selection.
				s.transitionIncompleteReplyLocked(upb, CardPlaybackPending, false, false, "", false)
				s.returnedWithPending = true
			case allCompletedInCursor:
				for _, mid := range upb.MessageIDs {
					if rec, ok := s.replies[mid]; ok && !rec.Completed {
						rec.Completed = true
						rec.HasRemainder = false
						rec.AwaitExplicitSelection = false
						rec.PlaybackState = CardPlaybackCompleted
						s.removePendingLocked(mid)
						s.pendingReplyAcks = append(s.pendingReplyAcks, ReplyAckEvent{
							MessageID: mid,
							Action:    ReplyAckCompleted,
						})
						s.recordTimelineLocked(TimelineCompletion, upb.Generation, mid, upb.PlaybackID, "reconciled_via_hello_acked_eof")
					}
				}
				s.pruneRetainedRepliesLocked()
			default:
				nextSeq := hello.Cursor.HighestKnownSeq() + 1
				if nextSeq >= 0 && nextSeq < int64(len(upb.Frames)) && s.canEmitAudioLocked() {
					// Valid partial continuation where client buffer survives and user is still present.
					resumeFromSeq = nextSeq
					playbackToResume = upb
				} else {
					// Final frame was buffered/committed, only progress-acked without
					// explicit completion evidence, or user is not present: retain
					// recoverability and hold for replay offer / explicit user selection.
					s.transitionIncompleteReplyLocked(upb, CardPlaybackPending, false, false, "", false)
					s.returnedWithPending = true
				}
			}
		} else {
			// Missing cursor, mismatched playback_id/generation, or out-of-range seq:
			// preserve recoverability and hold for replay offer / explicit selection.
			s.transitionIncompleteReplyLocked(upb, CardPlaybackPending, false, false, "", false)
			s.returnedWithPending = true
		}
	}

	var grantedCaps []string
	if s.spokenNegotiated {
		grantedCaps = append(grantedCaps, CapabilitySpokenConfirmV1)
	}
	if s.directAnswers {
		grantedCaps = append(grantedCaps, CapabilityDirectAnswers)
	}
	if s.helpCatalogV1 {
		grantedCaps = append(grantedCaps, CapabilityHelpCatalogV1)
	}
	if s.recallFocusV1 {
		grantedCaps = append(grantedCaps, CapabilityRecallFocusV1)
	}
	if s.replyStateV1 {
		grantedCaps = append(grantedCaps, CapabilityReplyStateV1)
	}
	catalogSnap := s.resolveCatalogLocked()
	var helpPayload *SessionHelpPayload
	if s.helpCatalogV1 {
		p := sessionHelpPayloadFromSnapshot(catalogSnap)
		helpPayload = &p
	}
	pendingCount := s.pendingCountLocked()
	ready := SessionReadyMessage{
		V:                  ProtocolVersion,
		Type:               TypeSessionReady,
		SessionID:          s.sessionID,
		Epoch:              s.epoch,
		Audio:              s.audioFormat,
		CreditWindowFrames: s.creditWindowFrames,
		IdleTimeoutMs:      int(s.idleTimeout.Milliseconds()),
		PendingCount:       pendingCount,
		Reconciled:         true,
		ResumeFromSeq:      resumeFromSeq,
		AutoTurns:          s.autoTurns,
		OfferStatusV1:      s.offerStatusV1,
		PlayRetryV1:        s.playRetryV1,
		CatchupRecapV1:     s.catchupRecapV1,
		Draft:              s.draftNegotiated,
		Recall:             s.recallNegotiated,
		Capabilities:       grantedCaps,
		ReplyRendererV1:    s.replyRendererV1,
		DebugTranscriptV1:  s.debugTranscriptNegotiated,
		Help:               helpPayload,
	}
	if s.spokenNegotiated {
		ready.SpokenSendVerification = s.spokenSendVerificationLocked()
	}
	if s.extSubprotocol {
		var granted []string
		if s.autoTurns {
			granted = append(granted, CapabilityAutoTurns)
		}
		if s.offerStatusV1 {
			granted = append(granted, CapabilityOfferStatusV1)
		}
		if s.diagV1 {
			granted = append(granted, CapabilityDiagnosticsV1)
		}
		if s.playRetryV1 {
			granted = append(granted, CapabilityPlayRetryV1)
		}
		if s.catchupRecapV1 {
			granted = append(granted, CapabilityCatchupRecapV1)
		}
		if s.recapPresentAckV1 {
			granted = append(granted, CapabilityRecapPresentAckV1)
		}
		if s.replyStateV1 {
			granted = append(granted, CapabilityReplyStateV1)
		}
		if s.spokenNegotiated {
			granted = append(granted, CapabilitySpokenConfirmV1)
		}
		if s.draftNegotiated {
			granted = append(granted, CapabilityDraft)
		}
		if s.directAnswers {
			granted = append(granted, CapabilityDirectAnswers)
		}
		if s.helpCatalogV1 {
			granted = append(granted, CapabilityHelpCatalogV1)
		}
		if s.replyRendererV1 {
			granted = append(granted, CapabilityReplyRendererV1)
		}
		if s.continuity {
			granted = append(granted, CapabilityContinuity)
		}
		if s.proactiveNegotiated {
			granted = append(granted, CapabilityProactive)
		}
		if s.appReadinessV1 {
			granted = append(granted, CapabilityAppReadinessV1)
		}
		if s.appReadinessAckV1 {
			granted = append(granted, CapabilityAppReadinessAckV1)
		}
		if s.proactiveCatchupRecapV1 {
			granted = append(granted, CapabilityProactiveCatchupRecapV1)
		}
		if s.recall.enabled || s.recallNegotiated {
			granted = append(granted, CapabilityRecall)
		}
		if s.memoryNegotiated {
			granted = append(granted, CapabilityMemory)
		}
		if s.recallFocusV1 {
			granted = append(granted, CapabilityRecallFocusV1)
		}
		if s.inboxReadV1 {
			granted = append(granted, CapabilityInboxReadV1)
		}
		if s.debugTranscriptNegotiated {
			granted = append(granted, CapabilityDebugTranscriptV1)
		}
		ready.Capabilities = granted
	}
	if err := s.emitMessageLocked(ready); err != nil {
		return SessionReadyMessage{}, err
	}
	if s.memoryNegotiated {
		if err := s.emitMemoryStatusLocked(nil); err != nil {
			return SessionReadyMessage{}, err
		}
	}
	s.recordTimelineLocked(TimelineReconciled, s.generation, "", "", fmt.Sprintf("epoch=%d pending=%d resume_from=%d", s.epoch, pendingCount, resumeFromSeq))

	// Re-emit cards for all pending replies so reconnecting clients can render
	// and explicitly select recovered items. Cards are visual only (zero audio).
	s.emitPendingCardsLocked()

	// Resume unacked playback under a fresh generation fence if eligible, or run
	// return handling only when confirmed user presence is already active.
	if playbackToResume != nil {
		if err := s.resumePlaybackLocked(playbackToResume, resumeFromSeq); err == nil {
			s.recordDebugReconnectResumeLocked(s.activePlayback)
		}
	} else if s.returnedWithPending && pendingCount > 0 && s.canEmitAudioLocked() {
		s.handleReturnIfPendingLocked(ctx, false)
	}

	return ready, nil
}

// cancelProactiveIfIneligibleLocked cancels in-flight synthesis and any live
// proactive playback once the device is no longer visible or audio-ready.
func (s *Session) cancelProactiveIfIneligibleLocked() {
	if s.visible && s.audioReady {
		return
	}
	s.cancelInFlightSynthLocked()
	if s.activePlayback != nil && (s.activePlayback.Kind == PlaybackKindProactiveUpdate || s.activePlayback.Kind == PlaybackKindProactiveDigest) {
		s.stopActivePlaybackLocked(stopPlaybackOptions{
			emitCancel:     true,
			cancelMessage:  "stopped because device became ineligible",
			timelineDetail: "proactive_ineligible",
			replyState:     CardPlaybackInterrupted,
			hasRemainder:   false,
			emitCard:       false,
		})
	}
}

// invalidateReadinessIfIneligibleLocked drops the readiness receipt whenever the
// session stops being a quiet, visible, audio-ready, mic-off, present foreground,
// so returning to eligibility requires fresh proof from the client.
func (s *Session) invalidateReadinessIfIneligibleLocked() {
	if !s.visible || !s.audioReady || !s.userPresent || s.inBackground || s.micState != MicStateOff {
		s.lastReadiness = time.Time{}
	}
}

// HandleAppReadiness processes a current-epoch app.readiness signal. A valid
// positive signal on an otherwise eligible session stamps lastReadiness with the
// Hub clock. A negative signal withdraws eligibility. Neither touches
// lastActivity, presence, or any other state that feeds the idle clock.
func (s *Session) HandleAppReadiness(msg AppReadinessMessage) error {
	if err := msg.Validate(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.refreshForegroundClearLocked()

	if err := s.requireEpochAndReconciledLocked(msg.Epoch); err != nil {
		return err
	}
	if !s.appReadinessV1 {
		return ErrAppReadinessNotNegotiated
	}
	if msg.Seq > 0 && !s.appReadinessAckV1 {
		return ErrAppReadinessAckNotNegotiated
	}
	s.micState = msg.MicState
	if msg.MicState == MicStateOff && s.activeInput == nil {
		s.userHesitating = false
		s.talking = false
	}
	if !*msg.Visible {
		s.visible = false
	}
	if !*msg.AudioReady {
		s.audioReady = false
	}
	s.cancelProactiveIfIneligibleLocked()
	s.invalidateReadinessIfIneligibleLocked()
	if msg.Positive() && s.visible && s.audioReady && s.userPresent && !s.inBackground {
		s.lastReadiness = s.clock()
	}
	return nil
}

// RecapPresentAckNegotiated reports whether the current connection epoch
// negotiated recap_present_ack_v1 (requires SubprotocolV1Ext and
// catchup_recap_v1).
func (s *Session) RecapPresentAckNegotiated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recapPresentAckV1
}

// HandleRecapPresented processes a client-to-Hub recap.presented confirmation
// for the currently active grouped catch-up recap. It commits the frozen
// presentation order at most once from a valid foreground signal matching
// (epoch, recap_id, playback_id, generation), never accepts client-supplied
// source IDs, and rejects stale, hidden, duplicate, or superseded signals
// without side effects.
func (s *Session) HandleRecapPresented(msg RecapPresentedMessage) error {
	if err := msg.Validate(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.requireEpochAndReconciledLocked(msg.Epoch); err != nil {
		return err
	}
	if !s.recapPresentAckV1 {
		return ErrRecapPresentAckNotNegotiated
	}
	pb := s.activePlayback
	if pb == nil || pb.Kind != PlaybackKindCatchupRecap ||
		pb.RecapID != msg.RecapID || pb.PlaybackID != msg.PlaybackID || pb.Generation != msg.Generation {
		s.recordTimelineLocked(TimelineStaleRejected, msg.Generation, "", msg.PlaybackID, "stale_recap_presented")
		return nil
	}
	if !s.visible || s.inBackground {
		s.recordTimelineLocked(TimelineStaleRejected, msg.Generation, firstID(pb.MessageIDs), msg.PlaybackID, "hidden_recap_presented")
		return nil
	}
	if pb.RecapSuperseded {
		s.recordTimelineLocked(TimelineStaleRejected, msg.Generation, firstID(pb.MessageIDs), msg.PlaybackID, "superseded_recap_presented")
		return nil
	}
	if !pb.SummarySourcesCommitted {
		pb.SummarySourcesCommitted = true
		s.commitSummarySourcesLocked(pb.RecapID, pb.MessageIDs)
	}
	if !pb.OrderedSlotsUnambiguous {
		s.recordTimelineLocked(TimelineStaleRejected, msg.Generation, firstID(pb.MessageIDs), msg.PlaybackID, "recap_slots_ambiguous")
		return nil
	}
	if pb.RecapPresented {
		return nil
	}
	pb.RecapPresented = true
	s.recall.incompleteRecapEpoch = 0
	s.commitRecapSourcesLocked(pb.RecapSources)
	return nil
}

// HandleActivityUpdate updates client presence, view, and talking state while
// keeping confirmed user presence strictly independent from view state.
func (s *Session) HandleActivityUpdate(ctx context.Context, msg ActivityUpdateMessage) error {
	if err := msg.Validate(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.refreshForegroundClearLocked()
	defer s.invalidateReadinessIfIneligibleLocked()

	if err := s.requireEpochAndReconciledLocked(msg.Epoch); err != nil {
		return err
	}
	s.lastActivity = s.clock()
	if msg.ActiveView != "" {
		s.activeView = msg.ActiveView
	}
	if msg.Visible != nil {
		s.visible = *msg.Visible
	}
	if msg.AudioReady != nil {
		s.audioReady = *msg.AudioReady
	}
	if msg.UserHesitating != nil {
		s.userHesitating = *msg.UserHesitating
	}
	if msg.MicState != "" {
		s.micState = msg.MicState
	}
	if msg.MicState == MicStateOff && s.activeInput == nil {
		s.userHesitating = false
	}
	s.cancelProactiveIfIneligibleLocked()
	s.invalidateReadinessIfIneligibleLocked()

	switch msg.Presence {
	case PresenceAway:
		s.userPresent = false
		s.talking = false
		s.userHesitating = false
		// Away never cancels a committed turn: queued and running turns are
		// untouched. It stops speech and gates output until the user returns.
		s.dropPendingCardPlayLocked("superseded")
		s.cancelInFlightSynthLocked()
		s.stopActivePlaybackLocked(stopPlaybackOptions{
			emitCancel:     true,
			cancelMessage:  "stopped because client presence became away",
			timelineDetail: "presence_away",
			replyState:     CardPlaybackPending,
			hasRemainder:   false,
			emitCard:       true,
		})
		if s.unackedPlayback != nil {
			s.transitionIncompleteReplyLocked(s.unackedPlayback, CardPlaybackPending, false, true, "", false)
			s.unackedPlayback = nil
		}
		if s.pendingCountLocked() > 0 {
			s.markPendingAwaitSelectionLocked()
			s.returnedWithPending = true
		}
		return nil

	case PresenceBackground:
		// View change only: preserve last confirmed userPresent, talking, and activeInput,
		// except an explicit mic_off without live capture clears stale talking.
		s.inBackground = true
		s.visible = false
		if msg.MicState == MicStateOff && s.activeInput == nil {
			s.talking = false
		}
		if s.activePlayback != nil && (s.activePlayback.Kind == PlaybackKindProactiveUpdate || s.activePlayback.Kind == PlaybackKindProactiveDigest) {
			s.cancelInFlightSynthLocked()
			s.stopActivePlaybackLocked(stopPlaybackOptions{
				emitCancel:     true,
				cancelMessage:  "stopped because tab moved to background",
				timelineDetail: "page_hidden",
				replyState:     CardPlaybackInterrupted,
				hasRemainder:   false,
				emitCard:       false,
			})
		}
		return nil

	case PresenceTalking:
		// Talking inhibits playback without falsely confirming presence if away,
		// unless the client explicitly reports mic_off with no active capture.
		if msg.MicState == MicStateOff && s.activeInput == nil {
			s.talking = false
			return nil
		}
		s.talking = true
		s.dropPendingCardPlayLocked("superseded")
		s.cancelInFlightSynthLocked()
		return nil

	case PresenceActive:
		wasTalking := s.talking
		s.userPresent = true
		s.inBackground = false
		// An active update cannot clear a live capture.
		if s.activeInput == nil {
			s.talking = false
		}
		if s.handleReturnIfPendingLocked(ctx, true) {
			return nil
		}
		if wasTalking && s.canEmitAudioLocked() {
			if s.activePlayback != nil {
				s.pumpPlaybackFramesLocked()
			} else {
				s.maybeStartNextPendingReplyLocked(ctx)
			}
		}
		return nil
	}

	return nil
}

// HandleInputStart opens a validated user utterance turn. Validated input.start
// is direct evidence of user return and interrupts any live playback stream
// before planning, dispatch, or synthesis (even without a preceding session.cancel).
func (s *Session) HandleInputStart(msg InputStartMessage, requestID string, transcript string) error {
	if err := msg.Validate(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.requireEpochAndReconciledLocked(msg.Epoch); err != nil {
		return err
	}
	s.lastActivity = s.clock()

	// Route barge-in through the single stop operation before capturing or planning.
	// If session.cancel already stopped the stream, this is a no-op.
	// Committed turns are owned by the turn queue and the runner; a new input
	// only supersedes speech output and any still-open uncommitted capture.
	s.dropPendingCardPlayLocked("superseded")
	s.cancelInFlightSynthLocked()
	s.clearActiveInputLocked()
	s.stopActivePlaybackLocked(stopPlaybackOptions{
		emitCancel:     true,
		cancelMessage:  "superseded by user input start",
		timelineDetail: "input_start_barge_in",
		replyState:     CardPlaybackPending,
		hasRemainder:   true,
		emitCard:       true,
	})

	inAudio := msg.Audio
	if inAudio == (AudioFormat{}) {
		inAudio = s.audioFormat
	}
	s.userPresent = true
	s.talking = true
	s.activeInput = &activeInputState{
		UtteranceID: msg.UtteranceID,
		StreamID:    msg.StreamID,
		Trigger:     msg.Trigger,
		Transcript:  transcript,
		RequestID:   requestID,
		AudioFormat: inAudio,
		StartedAt:   s.clock(),
		CaptureGen:  s.debugGenerationLocked(),
	}
	s.spokenBindInputStartLocked(s.activeInput)
	return nil
}

// HandleInputFrame validates an inbound client binary audio frame against the
// active input stream, updates frame/byte accounting, and buffers bounded
// PCM16 payload bytes strictly in memory until commit, discard, cancel,
// disconnect, or close.
func (s *Session) HandleInputFrame(frame AudioFrame) error {
	if err := frame.Validate(); err != nil {
		return err
	}
	if frame.Kind != FrameKindInput {
		return fmt.Errorf("expected input frame kind %d, got %d", FrameKindInput, frame.Kind)
	}
	if frame.Generation != 0 {
		return fmt.Errorf("input frame generation must be 0, got %d", frame.Generation)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.requireEpochAndReconciledLocked(frame.Epoch); err != nil {
		return err
	}
	if s.activeInput == nil {
		return errors.New("no active input stream for binary audio frame")
	}
	if frame.StreamID != s.activeInput.StreamID {
		return fmt.Errorf("input frame stream_id %d does not match active stream %d", frame.StreamID, s.activeInput.StreamID)
	}
	if frame.Sequence < s.activeInput.NextSeq {
		return fmt.Errorf("input frame sequence %d is not monotonic (want >= %d)", frame.Sequence, s.activeInput.NextSeq)
	}
	if s.maxUtteranceBytes > 0 && s.activeInput.ByteCount+int64(len(frame.Payload)) > s.maxUtteranceBytes {
		s.clearActiveInputLocked()
		s.talking = false
		return errors.New("input utterance audio buffer limit exceeded")
	}

	s.lastActivity = s.clock()
	if s.activeInput.FrameCount == 0 {
		s.activeInput.FirstSeq = frame.Sequence
	}
	s.activeInput.NextSeq = frame.Sequence + 1
	s.activeInput.FrameCount++
	s.activeInput.ByteCount += int64(len(frame.Payload))
	if len(frame.Payload) > 0 {
		s.activeInput.AudioBuf = append(s.activeInput.AudioBuf, frame.Payload...)
	}
	return nil
}

// HandleInputEnd closes the active input turn with an explicit commit or
// discard. It is AdmitCommit followed by draining the turn queue inline, for
// callers that have no dedicated worker. A later PresenceAway signal takes
// priority over an old input ending, so ending input never overrides
// userPresent back to true.
func (s *Session) HandleInputEnd(ctx context.Context, msg InputEndMessage) error {
	res, err := s.AdmitCommit(ctx, msg)
	if err != nil {
		return err
	}
	switch res.Outcome {
	case AdmitRejectedBusy:
		s.mu.Lock()
		s.emitTurnErrorLocked(ErrCodeProviderError, ErrorStageTurnBusy, "voice turn already in progress", res.RequestID, res.UtteranceID)
		s.mu.Unlock()
		return nil
	case AdmitAdmitted:
	default:
		return nil
	}
	var runErr error
	s.RunQueuedTurns(ctx, nil, func(t *CommittedTurn, err error) {
		if t.UtteranceID == msg.UtteranceID && t.StreamID == msg.StreamID {
			runErr = err
		}
	})
	return runErr
}

// RunCommittedTurn executes one admitted turn: planning, dispatch and receipt
// on the turn's own PCM and identifiers. The runner is serial, so no other
// turn is in flight. gate, when non-nil, is consulted before planning and
// immediately before dispatch.
//
// Provider and dispatcher I/O run with s.mu released under a cancellable turn
// reservation so concurrent reads, delayed replies, cancellation, and idle
// checks remain responsive without blocking behind slow upstream turns.
func (s *Session) RunCommittedTurn(ctx context.Context, t *CommittedTurn, gate ExecGate) error {
	dg := s.newTurnDiag(t.RequestID)
	err := s.runCommittedTurn(ctx, t, gate, dg)
	dg.finish(err)
	return err
}

func (s *Session) runCommittedTurn(ctx context.Context, t *CommittedTurn, gate ExecGate, dg *turnDiag) error {
	in := t
	pcm := t.PCM
	t.PCM = nil
	defer clear(pcm)
	inputEndAt := t.AdmittedAt

	s.mu.Lock()
	s.runningRequestID, s.runningUtteranceID = t.RequestID, t.UtteranceID
	defer func() {
		s.mu.Lock()
		s.runningRequestID, s.runningUtteranceID = "", ""
		s.mu.Unlock()
	}()
	if !s.connected || !s.reconciled || s.epoch != t.Epoch {
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_turn_epoch")
		s.trimAdmittedKeysLocked()
		s.mu.Unlock()
		return nil
	}
	if s.provider == nil {
		err := fmt.Errorf("%w: voice provider is not configured", ErrProviderUnavailable)
		s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStagePlanning, "voice provider is not configured", true, in.RequestID)
		s.mu.Unlock()
		return &ProviderStageError{Stage: ErrorStagePlanning, Err: err}
	}

	// Reserve a cancellable turn and snapshot state before releasing s.mu.
	// The runner is serial, so a previous turn's reservation is already gone.
	turnID := t.TurnID
	turnEpoch := s.epoch
	turnCtx, cancelTurn := context.WithCancel(ctx)
	s.inFlightTurnID = turnID
	s.inFlightCancel = cancelTurn
	provider := s.provider
	sessionID := s.sessionID
	activeView := s.activeView
	audioFormat := in.AudioFormat
	priorSnap := s.snapshotPriorAnswersLocked()
	hasRecentReply, recentReplyLabel := s.hasRecentAgentReplyLocked()
	s.mu.Unlock()

	defer func() {
		cancelTurn()
		s.mu.Lock()
		if s.inFlightTurnID == turnID {
			s.inFlightTurnID = 0
			s.inFlightCancel = nil
		}
		s.trimAdmittedKeysLocked()
		s.mu.Unlock()
	}()

	if gate != nil {
		if gerr := gate(turnCtx, t); gerr != nil {
			return s.rejectTurnNotExecuted(turnCtx, t, gerr)
		}
	}

	// Snapshot memory version/snapshot after execGate so Layer 2 pre-turn DB
	// refresh is captured for this turn.
	s.mu.Lock()
	turnMemoryVersion := s.memoryVersion
	s.inFlightTurnMemoryVersion = turnMemoryVersion
	turnMemorySnap := s.memorySnapshot.Clone()

	// Pending Inbox confirmation bound to the immediately preceding prompt.
	if handled, confirmErr := s.tryHandlePendingInboxConfirmFastPathLocked(turnCtx, provider, in, turnEpoch, turnID, dg); handled {
		clear(pcm)
		return confirmErr
	}

	// Bounded fast path: when a trusted user transcript asks for capabilities
	// or limits ("What can you help me with?" / "What can't you do?"), answer
	// directly from the Hub's session catalog with zero model planning round
	// trips, zero reads, zero sends, and zero drafts.
	if s.hasCatalog && in.Transcript != "" {
		if matched, negative := catalog.MatchHelpIntent(in.Transcript); matched {
			dg.fastPath(TurnOpHelp, inputCategoryFor(in.Transcript, nil))
			clear(pcm)
			return s.handleHelpIntentLocked(turnCtx, provider, in, turnEpoch, turnID, negative)
		}
	}
	// Trusted-transcript fast path for Updates navigation and voice selection /
	// playback of pending replies: zero planning turns, zero reads, zero sends.
	// Quoted phrases and audio-only turns never match.
	if s.spokenPlayAllowed && in.Transcript != "" {
		if intent, ok := MatchSpokenPlayIntent(in.Transcript); ok {
			dg.fastPath(TurnOpSpokenPlay, inputCategoryFor(in.Transcript, nil))
			clear(pcm)
			return s.handleSpokenPlayLocked(turnCtx, provider, in, turnEpoch, turnID, intent, true)
		}
		if handled, err := s.tryHandleSummaryClarifyLocked(turnCtx, provider, in, turnEpoch, turnID); handled {
			dg.fastPath(TurnOpSpokenPlay, inputCategoryFor(in.Transcript, nil))
			clear(pcm)
			return err
		}
		// An unrelated turn ends any open summary clarification exchange.
		if s.summaryClarify.Epoch == s.epoch && len(s.summaryClarify.Entries) > 0 {
			s.staleSummaryClarify = s.summaryClarify
		}
		s.summaryClarify = summaryClarifyState{}
	}
	s.mu.Unlock()

	// Committed turn: run provider planning with s.mu released.
	plan, err := provider.PlanUtterance(turnCtx, UtteranceRequest{
		SessionID:             sessionID,
		UtteranceID:           in.UtteranceID,
		RequestID:             in.RequestID,
		Transcript:            in.Transcript,
		AudioPCM16:            pcm,
		AudioFormat:           audioFormat,
		ActiveView:            activeView,
		PriorAnswers:          priorSnap,
		HasRecentAgentReply:   hasRecentReply,
		RecentAgentReplyLabel: recentReplyLabel,
	})
	clear(pcm)

	// Seal any collected input evidence into a per-turn bucket and zero it
	// before RunCommittedTurn returns (design §2.2/§2.4). Evidence is available
	// to Session/observers here without enforcing dispatch until G3a lands.
	evKey := EvidenceTurnKey{
		Epoch:       in.Epoch,
		UtteranceID: in.UtteranceID,
		StreamID:    in.StreamID,
	}
	var sealedEv *SealedEvidence
	if plan.Evidence != nil {
		snap := SealedEvidence{
			TurnKey:             evKey,
			ItemID:              plan.Evidence.ItemID,
			Source:              plan.Evidence.Source,
			Text:                plan.Evidence.Text,
			Final:               plan.Evidence.Final && !plan.Evidence.Conflicting && !plan.Evidence.Unavailable,
			Conflicting:         plan.Evidence.Conflicting,
			Unavailable:         plan.Evidence.Unavailable,
			SealedAt:            s.clock(),
			ProposalToFinalWait: plan.Evidence.ProposalToFinalWait,
			Dropped:             plan.Evidence.Dropped,
		}
		sealedEv = &snap
		defer func() {
			plan.Evidence.Clear()
			sealedEv.Clear()
		}()
	}

	dg.planned(plan, err, in.Transcript, sealedEv)

	s.mu.Lock()
	evObserver := s.evidenceObserver
	if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
		discardLocalSpeech(provider, in.UtteranceID)
		s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_plan_utterance")
		s.mu.Unlock()
		return nil
	}
	if evObserver != nil && sealedEv != nil {
		s.mu.Unlock()
		evObserver(evKey, sealedEv)
		s.mu.Lock()
		if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
			s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_plan_utterance")
			s.mu.Unlock()
			return nil
		}
	}
	if err != nil && errors.Is(err, ErrReadDisabled) && s.recall.enabled {
		// The model called a read the session did not enable. Answer with the
		// fixed unavailable outcome; nothing is read.
		reqID := in.RequestID
		out := recallOutcome{state: AnswerSourceUnavailable, text: RecallUnavailableText, asOf: s.clock().UTC()}
		var rd *ReadDisabledError
		if errors.As(err, &rd) && rd.Kind == recall.KindInbox {
			out.answerKind, out.reason, out.text = AnswerKindInbox, AnswerReasonUnavailableHere, InboxUnavailableHereText
		}
		out = s.legacyShapedOutcomeLocked(out)
		s.emitAnswerSourceLocked(in.UtteranceID, reqID, out)
		s.emitTextReceiptWithVisibleKindLocked("", in.UtteranceID, out.text, DirectOutcomeNone, VisibleAnswerRecall)
		notify := s.onOutboundReady
		s.mu.Unlock()
		if notify != nil {
			notify()
		}
		return &ProviderStageError{Stage: ErrorStagePlanning, Err: err, Handled: true}
	}
	if err != nil && errors.Is(err, ErrTurnBudgetExhausted) {
		return s.finishBudgetPlanningRefusalLocked(in, err, s.clock().Sub(inputEndAt), t.Reason)
	}
	if err != nil {
		s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStagePlanning, "voice provider failed to plan utterance", true, in.RequestID)
		elapsed := s.clock().Sub(inputEndAt)
		s.mu.Unlock()
		return &ProviderStageError{
			Stage:                ErrorStagePlanning,
			Err:                  err,
			ElapsedSinceInputEnd: elapsed,
			InputEndReason:       t.Reason,
		}
	}
	if err := plan.Validate(); err != nil {
		s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStagePlanning, "voice provider returned mutually exclusive tool calls", true, in.RequestID)
		s.mu.Unlock()
		return &ProviderStageError{Stage: ErrorStagePlanning, Err: err}
	}

	// Spoken send confirmation (ptone/scion#12763): the turn after a readback
	// is evaluated against the pending request before any other handling.
	if handled, spokenErr := s.tryHandleSpokenConfirmAfterPlanLocked(turnCtx, provider, in, turnEpoch, turnID, plan, sealedEv); handled {
		return spokenErr
	}

	// Audio-only response to an active Inbox confirmation (using sealed input
	// evidence). Every turn consumes the pending confirmation; confirmation
	// never sends a message.
	if handled, confirmErr := s.tryHandlePendingInboxConfirmAfterPlanLocked(turnCtx, provider, in, turnEpoch, turnID, plan, dg); handled {
		return confirmErr
	}

	// A spoken "ask an agent?" offer is answered before any planned tool call
	// can run; the answer never sends.
	if handled, offerErr := s.tryHandleAgentOfferAfterPlanLocked(turnCtx, provider, in, turnEpoch, turnID, sealedEv); handled {
		return offerErr
	}

	// Stage 3 hands-free proactive triage: when an active proactive update was
	// spoken or explicitly presented in this session, intercept hands-free
	// triage intents ("What failed?", "Later", "Dismiss that update", "Back to
	// the mockup", decision-approval refusal, and follow-up sends routed
	// exclusively through #12555 guardedSend / draft.update). Proactive turns
	// never write #12551 personal memory and never approve decisions.
	if s.activeDigestOffer != nil || s.activeUpdateRef != nil {
		if handled, triageErr := s.tryHandleProactiveTriageLocked(turnCtx, in, turnEpoch, turnID, plan, sealedEv, evKey, gate); handled {
			return triageErr
		}
	}

	// Explicit Updates requests on verified provider input route to
	// navigation-only guidance before reply selection or other planned calls.
	if s.spokenPlayAllowed && s.providerCanVerifySpokenAnswerLocked() && sealedEv != nil && sealedEv.Final && !sealedEv.Unavailable && !sealedEv.Conflicting && !sealedEv.Canceled {
		if intent, ok := MatchSpokenPlayIntent(sealedEv.Text); ok && intent.Kind == SpokenPlayUpdatesNav {
			return s.handleSpokenPlayLocked(turnCtx, provider, in, turnEpoch, turnID, intent, true)
		}
	}

	if plan.PendingReplyCall != nil {
		return s.handlePendingReplyCallLocked(turnCtx, provider, in, turnEpoch, turnID, plan.PendingReplyCall, sealedEv)
	}

	if plan.RequestHelpCall != nil {
		return s.handleHelpIntentLocked(turnCtx, provider, in, turnEpoch, turnID, plan.RequestHelpCall.Negative)
	}

	if plan.ProposeMemoryCall != nil {
		if s.hasCatalog && !s.effectiveCatalogLocked().AllowsMemoryPropose() {
			s.catalogDiag.RejectedModelResponses++
			s.recordTimelineLocked(TimelineModelRejected, s.generation, "", "", "propose_memory_unavailable")
			return s.emitLocalDirectOutcomeLocked(
				turnCtx,
				provider,
				in,
				turnEpoch,
				turnID,
				DirectOutcome{Kind: DirectOutcomeUnavailable, Text: "I can’t save memories from here."},
				true,
			)
		}
		return s.handleProposeMemoryTurnLocked(turnCtx, turnEpoch, turnID, turnMemoryVersion, in.UtteranceID, *plan.ProposeMemoryCall)
	}

	// Speech withdrawal cancels any active draft even when the provider does
	// not emit a tool call (design §4.4, O12 fail-safe direction).
	if sealedEv != nil && sealedEv.Final && !sealedEv.Unavailable && !sealedEv.Conflicting && !sealedEv.Canceled && ground.IsWithdrawal(sealedEv.Text) {
		if s.cancelActiveDraftWithdrawnLocked() {
			if notify := s.onOutboundReady; notify != nil {
				s.mu.Unlock()
				notify()
				s.mu.Lock()
			}
		}
	}

	if plan.ListMemoryCall != nil {
		return s.handleListMemoryTurnLocked(turnCtx, turnEpoch, turnID, turnMemoryVersion, in.UtteranceID, in.RequestID, *plan.ListMemoryCall)
	}

	if plan.ReadCall != nil {
		// Read-only recall: never combined with a send. runRecallTurnLocked
		// releases s.mu.
		return s.runRecallTurnLocked(withTurnDiag(turnCtx, dg), in, turnEpoch, turnID, turnMemoryVersion, turnMemorySnap, plan)
	}

	if plan.ToolCall != nil {
		tc := plan.ToolCall
		reqID := tc.RequestID
		if reqID == "" {
			reqID = in.RequestID
		}
		groundingRan := s.enforcePreSendGround
		s.mu.Unlock()

		var gateErr error
		var execGate func(context.Context) error
		if gate != nil {
			execGate = func(gctx context.Context) error {
				if err := gate(gctx, t); err != nil {
					gateErr = err
					return err
				}
				return nil
			}
		}

		deliberateCommit := in.Trigger == TriggerPTT || in.Reason == InputEndStop || in.Reason == InputEndRelease
		outcome, sendErr := s.guardedSend(turnCtx, SendInput{
			Origin:           ground.OriginSpeech,
			CaptureStart:     in.InputStartedAt,
			TurnEpoch:        turnEpoch,
			TurnID:           turnID,
			TurnKey:          evKey,
			RequestID:        reqID,
			UtteranceID:      in.UtteranceID,
			Call:             ground.ProposedCall{TargetHint: tc.TargetHint, ProjectHint: tc.ProjectHint, Body: tc.Body},
			Evidence:         sealedEv,
			DeliberateCommit: deliberateCommit,
			ExecGate:         execGate,
			SpeakSafeCaption: true,
		})
		if gateErr != nil {
			return s.rejectTurnNotExecuted(turnCtx, t, gateErr)
		}
		dg.sendResolved(outcome, sendErr, groundingRan)
		if sendErr != nil {
			return sendErr
		}
		if outcome.ToolResult == nil {
			// Blocked, drafted, quiet, notice-nothing-sent, or open
			// clarification: zero dispatch and no tool.result to narrate.
			if outcome.SpokenText != "" {
				s.mu.Lock()
				if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
					s.mu.Unlock()
					return nil
				}
				kind := DirectOutcomeLimitation
				if outcome.SpokenReadback {
					kind = DirectOutcomeClarification
				}
				return s.speakSpokenLocked(turnCtx, provider, in, turnEpoch, turnID, outcome.SpokenText, kind, outcome.SpokenReadback)
			}
			if cat, line, speak := classifySendOutcome(outcome); speak {
				// A verdict that is not an intentional silence (such as a
				// withdrawal) must not leave the turn silent.
				s.mu.Lock()
				if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
					s.mu.Unlock()
					return nil
				}
				return s.emitNoDispatchLimitationLocked(turnCtx, provider, in, turnEpoch, turnID, cat, line, noPlanTurnText(in.Transcript, sealedEv), repliesRecognizable(noPlanTurnText(in.Transcript, sealedEv), sealedEv))
			}
			return nil
		}

		toolMsg := *outcome.ToolResult
		var rec DispatchReceipt
		if outcome.Receipt != nil {
			rec = *outcome.Receipt
		} else {
			rec = DispatchReceipt{
				RequestID:  toolMsg.RequestID,
				Outcome:    toolMsg.Outcome,
				MessageID:  toolMsg.MessageID,
				Recipient:  toolMsg.Recipient,
				Project:    toolMsg.Project,
				Candidates: toolMsg.Candidates,
				Reason:     toolMsg.Reason,
			}
		}

		s.mu.Lock()
		if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
			s.mu.Unlock()
			return nil
		}
		s.mu.Unlock()

		spoken, err := provider.RespondToReceipt(turnCtx, tc.ProviderToolCallID, toolMsg)

		if err == nil && !s.checkMemoryBeforeEmit(turnCtx, turnMemoryVersion, turnMemorySnap) {
			discardLocalSpeech(provider, reqID)
			return nil
		}

		s.mu.Lock()
		if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
			discardLocalSpeech(provider, reqID)
			s.recordTimelineLocked(TimelineStaleRejected, s.generation, rec.MessageID, "", "stale_receipt_response")
			s.mu.Unlock()
			return nil
		}
		if err != nil {
			// The send already happened (or was denied or is unknown): show the
			// canonical committed outcome with the status, never retry.
			if handled, herr := s.finishReceiptProviderFailureLocked(turnCtx, turnID, rec.Outcome, receiptPlaybackKind(rec.Outcome), reqID, in.UtteranceID, ErrorStageReceiptResponse, err); handled {
				return herr
			}
			s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStageReceiptResponse, "voice provider failed to generate receipt response", true, reqID)
			s.mu.Unlock()
			return &ProviderStageError{Stage: ErrorStageReceiptResponse, Err: err}
		}
		if strings.TrimSpace(spoken.Text) == "" {
			err := fmt.Errorf("%w: %w: provider returned empty spoken receipt text", ErrInvalidProviderResponse, ErrEmptyReceiptResponse)
			if handled, herr := s.finishReceiptProviderFailureLocked(turnCtx, turnID, rec.Outcome, receiptPlaybackKind(rec.Outcome), reqID, in.UtteranceID, ErrorStageReceiptResponse, err); handled {
				return herr
			}
			s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStageReceiptResponse, "voice provider returned an empty receipt response", true, reqID)
			s.mu.Unlock()
			return &ProviderStageError{Stage: ErrorStageReceiptResponse, Err: err}
		}

		kind := receiptPlaybackKind(rec.Outcome)
		if !s.speechAllowedForTurnLocked() {
			// Speech is gated (user speaking, away, or another turn queued):
			// invalidate any unused cached receipt audio immediately and
			// surface the outcome as text; never queue a spoken confirmation.
			discardLocalSpeech(provider, reqID)
			s.inFlightReceiptRequest = ""
			s.emitTextReceiptLocked(reqID, in.UtteranceID, spoken.Text)
			s.recordDebugTextTurnLocked(DebugEntryOrdinaryTurn, turnID, reqID, in.UtteranceID, spoken.Text, spoken.RawProviderTranscript, spoken.InvariantOverridden, DebugReasonTextOnlyFallback)
			s.mu.Unlock()
			return nil
		}
		s.inFlightReceiptRequest = reqID
		receiptCtx := WithSynthesisPurpose(turnCtx, SynthesisPurposeReceipt)
		if err := s.startPlaybackWithDebugLocked(receiptCtx, kind, nil, reqID, spoken.Text, spoken.FrameCount, captionCorrelation{
			RequestID:   reqID,
			UtteranceID: in.UtteranceID,
		}, debugPlaybackMeta{
			entryKind:             DebugEntryOrdinaryTurn,
			turnID:                turnID,
			rawProviderTranscript: spoken.RawProviderTranscript,
			invariantOverridden:   spoken.InvariantOverridden,
			hasRawTranscript:      spoken.RawProviderTranscript != "" || spoken.InvariantOverridden,
		}); err != nil {
			discardLocalSpeech(provider, reqID)
			if errors.Is(err, errPlaybackGateDenied) && s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) && s.canEmitAudioLocked() {
				// A lease or gate denial on an otherwise eligible turn: show the
				// receipt as text once with the display-only status. Deliberate
				// stale, away, barge-in or revoked turns fall through to the
				// quiet supersession branch below.
				if s.inFlightReceiptRequest == reqID {
					s.inFlightReceiptRequest = ""
				}
				s.recordTimelineLocked(TimelineSpeechFailed, s.generation, "", "", "receipt_playback_gate")
				s.emitTextReceiptLocked(reqID, in.UtteranceID, spoken.Text)
				s.emitAudioUnavailableStatusLocked(reqID, in.UtteranceID)
				s.recordDebugTextTurnLocked(DebugEntryOrdinaryTurn, turnID, reqID, in.UtteranceID, spoken.Text, spoken.RawProviderTranscript, spoken.InvariantOverridden, DebugReasonTextOnlyFallback)
				s.drainQueuedRepliesAfterTextReceiptLocked(turnCtx, turnID)
				s.mu.Unlock()
				return nil
			}
			if errors.Is(err, errPlaybackSuperseded) {
				if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
					if s.inFlightReceiptRequest == reqID {
						s.inFlightReceiptRequest = ""
					}
					s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_superseded_receipt_caption")
					s.mu.Unlock()
					return nil
				}
				// Speech was pre-empted (for example by new user input) while
				// synthesizing: keep the outcome visible as text.
				if s.inFlightReceiptRequest == reqID {
					s.inFlightReceiptRequest = ""
				}
				s.emitTextReceiptLocked(reqID, in.UtteranceID, spoken.Text)
				s.recordDebugTextTurnLocked(DebugEntryOrdinaryTurn, turnID, reqID, in.UtteranceID, spoken.Text, spoken.RawProviderTranscript, spoken.InvariantOverridden, DebugReasonSuperseded)
				s.mu.Unlock()
				return nil
			}
			// Any other synthesis failure (suppressed output, transport error,
			// exhausted budget) keeps the canonical committed outcome with the
			// status, with no retry and no generic error.
			if handled, herr := s.finishReceiptProviderFailureLocked(turnCtx, turnID, rec.Outcome, kind, reqID, in.UtteranceID, ErrorStageSpeechSynthesis, err); handled {
				return herr
			}
			s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStageSpeechSynthesis, "speech synthesis failed", true, reqID)
			s.mu.Unlock()
			return &ProviderStageError{Stage: ErrorStageSpeechSynthesis, Err: err}
		}
		s.mu.Unlock()
		return nil
	}

	// A whole-queue pending ask with no tool call is still answered aloud: the
	// plural pending-messages recap, or the bare "pending" clarification.
	if ask := s.pendingQueueAskLocked(in, plan); ask != catalog.PendingQueueNone {
		s.recordTimelineLocked(TimelineSourceMismatch, s.generation, "", "", pendingQueueDetailNoTool)
		return s.handlePendingQueueAskLocked(turnCtx, provider, in, turnEpoch, turnID, in.RequestID, ask, false)
	}

	var (
		direct     DirectOutcome
		citedRec   *VisibleAnswerRecord
		skipRecord bool
		ok         bool
	)
	if priorOut, rec, handled := s.enforcePriorAnswerOutcomeLocked(plan, in.Transcript, priorSnap); handled {
		// Prior-answer restatements, ambiguity clarifications, and unavailable
		// limitations are meta-turns and must not re-enter visibleAnswers.
		direct, citedRec, skipRecord, ok = priorOut, rec, true, true
	} else {
		var catPtr *catalog.Snapshot
		if s.hasCatalog {
			snap := s.effectiveCatalogLocked()
			catPtr = &snap
		}
		var rejected bool
		direct, ok, rejected = resolveDirectOutcomeWithCatalog(plan, in.Transcript, s.directory, catPtr)
		if rejected {
			s.catalogDiag.RejectedModelResponses++
			s.recordTimelineLocked(TimelineModelRejected, s.generation, "", "", in.UtteranceID)
		}
	}
	if ok {
		s.mu.Unlock()
		if !s.checkMemoryBeforeEmit(turnCtx, turnMemoryVersion, turnMemorySnap) {
			discardLocalSpeech(provider, in.UtteranceID)
			return nil
		}
		s.mu.Lock()
		if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
			discardLocalSpeech(provider, in.UtteranceID)
			s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_direct_reply")
			s.mu.Unlock()
			return nil
		}
		pbKind := PlaybackKindReceipt
		if direct.Kind == DirectOutcomeClarification {
			pbKind = PlaybackKindClarification
		}
		if !s.speechAllowedForTurnLocked() {
			discardLocalSpeech(provider, in.UtteranceID)
			s.emitAssistantAnswerSourceLocked(in.UtteranceID, in.RequestID, citedRec)
			s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, direct.Text, direct.Kind, visibleAnswerKindForOutcome(direct.Kind), skipRecord)
			s.recordDebugTextTurnLocked(DebugEntryDirectClarification, turnID, in.RequestID, in.UtteranceID, direct.Text, "", false, DebugReasonTextOnlyFallback)
			s.mu.Unlock()
			return nil
		}
		clarifyCtx := WithSynthesisPurpose(turnCtx, SynthesisPurposeClarification)
		verifyExact := requiresExactDirectVerification(direct.Kind)
		frames, directTranscript, checked, synthErr := s.synthesizeVerifiedLocked(clarifyCtx, in.UtteranceID, direct.Text, 4, verifyExact)
		if synthErr != nil {
			discardLocalSpeech(provider, in.UtteranceID)
			if verifyExact && errors.Is(synthErr, errPlaybackGateDenied) {
				if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
					s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_superseded_direct_caption")
					s.mu.Unlock()
					return nil
				}
				s.emitAssistantAnswerSourceLocked(in.UtteranceID, in.RequestID, citedRec)
				s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, direct.Text, direct.Kind, visibleAnswerKindForOutcome(direct.Kind), skipRecord)
				if s.canEmitAudioLocked() && s.activePlayback == nil {
					s.recordTimelineLocked(TimelineSpeechFailed, s.generation, "", "", "direct_playback_gate")
					s.emitAudioUnavailableStatusLocked("", in.UtteranceID)
				}
				s.recordDebugTextTurnLocked(DebugEntryDirectClarification, turnID, in.RequestID, in.UtteranceID, direct.Text, "", false, DebugReasonTextOnlyFallback)
				s.mu.Unlock()
				return nil
			}
			if errors.Is(synthErr, errPlaybackSuperseded) {
				if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
					s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_superseded_direct_caption")
					s.mu.Unlock()
					return nil
				}
				s.emitAssistantAnswerSourceLocked(in.UtteranceID, in.RequestID, citedRec)
				s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, direct.Text, direct.Kind, visibleAnswerKindForOutcome(direct.Kind), skipRecord)
				s.recordDebugTextTurnLocked(DebugEntryDirectClarification, turnID, in.RequestID, in.UtteranceID, direct.Text, "", false, DebugReasonSuperseded)
				s.mu.Unlock()
				return nil
			}
			if errors.Is(synthErr, ErrTurnBudgetExhausted) {
				return s.finishBudgetSynthesisRefusalLocked(in, citedRec, direct, skipRecord, synthErr)
			}
			if verifyExact {
				if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
					s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_direct_synthesis")
					s.mu.Unlock()
					return nil
				}
				s.emitAssistantAnswerSourceLocked(in.UtteranceID, in.RequestID, citedRec)
				s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, direct.Text, direct.Kind, visibleAnswerKindForOutcome(direct.Kind), skipRecord)
				if s.canEmitAudioLocked() && s.activePlayback == nil {
					s.recordTimelineLocked(TimelineSpeechFailed, s.generation, "", "", "direct_synthesis_failed")
					s.emitAudioUnavailableStatusLocked("", in.UtteranceID)
				}
				s.recordDebugTextTurnLocked(DebugEntryDirectClarification, turnID, in.RequestID, in.UtteranceID, direct.Text, "", false, DebugReasonTextOnlyFallback)
				s.mu.Unlock()
				return &ProviderStageError{Stage: ErrorStageSpeechSynthesis, Err: synthErr, Handled: true}
			}
			s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStageSpeechSynthesis, "speech synthesis failed", true, in.RequestID)
			s.mu.Unlock()
			return &ProviderStageError{Stage: ErrorStageSpeechSynthesis, Err: synthErr}
		}
		if !s.isTurnCurrentLocked(turnEpoch, turnID, turnCtx) {
			discardLocalSpeech(provider, in.UtteranceID)
			s.recordTimelineLocked(TimelineStaleRejected, s.generation, "", "", "stale_direct_synthesis")
			s.mu.Unlock()
			return nil
		}
		s.emitAssistantAnswerSourceLocked(in.UtteranceID, in.RequestID, citedRec)
		if !s.canEmitAudioLocked() || s.activePlayback != nil {
			discardLocalSpeech(provider, in.UtteranceID)
			s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, direct.Text, direct.Kind, visibleAnswerKindForOutcome(direct.Kind), skipRecord)
			s.recordDebugTextTurnLocked(DebugEntryDirectClarification, turnID, in.RequestID, in.UtteranceID, direct.Text, directTranscript, false, DebugReasonTextOnlyFallback)
			s.mu.Unlock()
			return nil
		}
		if verifyExact && (!checked || speech.VerifyExactTranscript(direct.Text, directTranscript) != speech.VerifyOK) {
			discardLocalSpeech(provider, in.UtteranceID)
			s.recordTimelineLocked(TimelineSpeechFailed, s.generation, "", "", "direct_speech_unverified")
			s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, direct.Text, direct.Kind, visibleAnswerKindForOutcome(direct.Kind), skipRecord)
			s.emitAudioUnavailableStatusLocked("", in.UtteranceID)
			s.recordDebugTextTurnLocked(DebugEntryDirectClarification, turnID, in.RequestID, in.UtteranceID, direct.Text, directTranscript, false, DebugReasonTextOnlyFallback)
			s.mu.Unlock()
			return nil
		}
		directCorr := captionCorrelation{
			UtteranceID:       in.UtteranceID,
			OutcomeKind:       direct.Kind,
			SkipVisibleRecord: skipRecord,
		}
		if err := s.beginPlaybackWithFramesLocked(pbKind, nil, direct.Text, frames, directCorr); err != nil {
			discardLocalSpeech(provider, in.UtteranceID)
			if verifyExact {
				s.emitTextReceiptWithOptionsLocked("", in.UtteranceID, direct.Text, direct.Kind, visibleAnswerKindForOutcome(direct.Kind), skipRecord)
				if s.canEmitAudioLocked() && s.activePlayback == nil {
					s.recordTimelineLocked(TimelineSpeechFailed, s.generation, "", "", "direct_playback_failed")
					s.emitAudioUnavailableStatusLocked("", in.UtteranceID)
				}
				s.recordDebugTextTurnLocked(DebugEntryDirectClarification, turnID, in.RequestID, in.UtteranceID, direct.Text, directTranscript, false, DebugReasonTextOnlyFallback)
				s.mu.Unlock()
				return &ProviderStageError{Stage: ErrorStageSpeechSynthesis, Err: err, Handled: true}
			}
			s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStageSpeechSynthesis, "speech synthesis failed", true, in.RequestID)
			s.mu.Unlock()
			return &ProviderStageError{Stage: ErrorStageSpeechSynthesis, Err: err}
		}
		directCorr.RequestID = in.RequestID
		s.recordDebugPlaybackStartedLocked(pbKind, nil, direct.Text, directTranscript, directCorr, debugPlaybackMeta{
			entryKind:             DebugEntryDirectClarification,
			turnID:                turnID,
			rawProviderTranscript: directTranscript,
			hasRawTranscript:      directTranscript != "",
		})
		s.mu.Unlock()
		return nil
	}

	// Committed turn finished with neither a tool call nor a direct outcome:
	// speak one fixed, truthful limitation that matches its caption (caption
	// only when muted, away or unverified), with zero dispatch receipt and zero
	// auto-retry, before draining any queued pending replies.
	words := noPlanTurnText(in.Transcript, sealedEv)
	speakErr := s.emitNoDispatchLimitationLocked(turnCtx, provider, in, turnEpoch, turnID, classifyNoPlanTurn(words, sealedEv), "", words, repliesRecognizable(words, sealedEv))

	// Clear in-flight turn marker before draining queued pending replies.
	s.mu.Lock()
	if s.inFlightTurnID == turnID {
		s.inFlightTurnID = 0
		s.inFlightCancel = nil
	}
	if s.canEmitAudioLocked() && s.activePlayback == nil {
		s.drainOrOfferCatchupLocked(turnCtx)
	}
	s.mu.Unlock()
	return speakErr
}

// ReconcileUnknown reconciles a previously unknown delivery without blind retry
// and emits the updated tool.result to the client.
func (s *Session) ReconcileUnknown(ctx context.Context, requestID string) (ToolResultMessage, error) {
	return s.ReconcileUnknownWithUtterance(ctx, requestID, "")
}

// ReconcileUnknownWithUtterance reconciles a previously unknown delivery
// without blind retry and emits the updated tool.result to the client,
// preserving utteranceID correlation when known.
func (s *Session) ReconcileUnknownWithUtterance(ctx context.Context, requestID, utteranceID string) (ToolResultMessage, error) {
	s.mu.Lock()
	dispatcher := s.dispatcher
	if dispatcher == nil {
		s.mu.Unlock()
		return ToolResultMessage{}, errors.New("voice dispatcher is not configured")
	}
	s.mu.Unlock()

	rec, err := dispatcher.Reconcile(ctx, requestID)
	if err != nil {
		return ToolResultMessage{}, err
	}
	if rec.RequestID == "" {
		rec.RequestID = requestID
	}

	var notify func()
	s.mu.Lock()
	toolMsg := ToolResultMessage{
		V:           ProtocolVersion,
		Type:        TypeToolResult,
		Epoch:       s.epoch,
		RequestID:   rec.RequestID,
		UtteranceID: utteranceID,
		Outcome:     rec.Outcome,
		MessageID:   rec.MessageID,
		Recipient:   rec.Recipient,
		Project:     rec.Project,
		Candidates:  rec.Candidates,
		Reason:      rec.Reason,
	}
	if s.connected && s.reconciled {
		if err := toolMsg.Validate(); err != nil {
			wrapped := fmt.Errorf("%w: invalid reconciled receipt: %w", ErrInvalidProviderResponse, err)
			s.emitErrorWithStageLocked(ErrCodeProviderError, ErrorStageDispatch, "voice dispatcher returned an invalid reconciled receipt", true, requestID)
			s.mu.Unlock()
			return ToolResultMessage{}, &ProviderStageError{Stage: ErrorStageDispatch, Err: wrapped}
		}
		if err := s.emitMessageLocked(toolMsg); err != nil {
			s.mu.Unlock()
			return ToolResultMessage{}, err
		}
		s.recordTimelineLocked(TimelineToolResult, s.generation, rec.MessageID, "", "reconciled:"+string(rec.Outcome))
		notify = s.onOutboundReady
	}
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	return toolMsg, nil
}

// DeliverDelayedReply injects an asynchronous delayed reply from a project agent.
// Delayed replies never trigger new provider tool calls.
//
// It admits the reply via AdmitDelayedReply, flushes the outbound card via
// onOutboundReady when configured, and synchronously drains RunPendingReplyPlay
// for direct callers. Transport handlers that must keep their monitor loop
// non-blocking should call AdmitDelayedReply and drain RunPendingReplyPlay from
// a bounded worker goroutine.
func (s *Session) DeliverDelayedReply(ctx context.Context, reply IncomingReply) error {
	admitted, err := s.admitDelayedReply(reply, false)
	if err != nil {
		return err
	}
	if !admitted {
		return nil
	}
	s.mu.Lock()
	notify := s.onOutboundReady
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	s.RunPendingReplyPlay(ctx, nil, nil)
	return nil
}

// HandleCardAction handles client card.action events (displayed, selected,
// dismissed, ask_update). For card.action("selected"), it admits the request
// via AdmitCardAction and synchronously drains RunPendingCardPlay for direct
// callers. Transport handlers that must keep their read loop non-blocking
// should call AdmitCardAction and drain RunPendingCardPlay from a worker
// goroutine.
func (s *Session) HandleCardAction(ctx context.Context, msg CardActionMessage) error {
	if msg.Action == CardActionAskUpdate {
		if err := msg.Validate(); err != nil {
			return err
		}
		return s.handleAskUpdateAction(ctx, msg)
	}
	if msg.Action == CardActionCancelMemory || msg.Action == CardActionRetryMemory {
		return s.HandleMemoryCardAction(ctx, msg)
	}
	if msg.Action == CardActionFocus || msg.Action == CardActionClearFocus {
		if err := msg.Validate(); err != nil {
			return err
		}
		return s.HandleFocusCardAction(ctx, msg)
	}
	admitted, err := s.AdmitCardAction(msg)
	if err != nil {
		return err
	}
	if admitted {
		s.RunPendingCardPlay(ctx, nil, nil)
	}
	return nil
}

// HandleSessionCancel stops active playback if epoch, generation, and optional
// playback_id match.
func (s *Session) HandleSessionCancel(msg SessionCancelMessage) error {
	_, _, err := s.HandleSessionCancelWithScope(msg)
	return err
}

// HandleSessionCancelWithScope stops active playback if epoch, generation, and
// optional playback_id match, atomically returning the settled active playback
// scope under the session mutex so callers can bind downstream settlement side
// effects (such as playback lease attempts) without a pre-capture race.
func (s *Session) HandleSessionCancelWithScope(msg SessionCancelMessage) (scope PlaybackWatchdogScope, settled bool, err error) {
	if err := msg.Validate(); err != nil {
		return PlaybackWatchdogScope{}, false, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.requireEpochAndReconciledLocked(msg.Epoch); err != nil {
		return PlaybackWatchdogScope{}, false, err
	}
	s.lastActivity = s.clock()

	if msg.PlaybackID != "" {
		if s.cancelPendingCueLocked(msg.PlaybackID, msg.Generation, "cancelled by client") {
			return PlaybackWatchdogScope{}, false, nil
		}
		if s.activePlayback == nil {
			return PlaybackWatchdogScope{}, false, nil
		}
		if msg.Generation != s.activePlayback.Generation || msg.PlaybackID != s.activePlayback.PlaybackID {
			s.recordTimelineLocked(TimelineStaleRejected, msg.Generation, "", msg.PlaybackID, "stale_generation_cancel")
			s.emitErrorLocked(ErrCodeStaleGeneration, fmt.Sprintf("cancel generation %d / playback %q does not match active %d / %q", msg.Generation, msg.PlaybackID, s.activePlayback.Generation, s.activePlayback.PlaybackID), true, "")
			return PlaybackWatchdogScope{}, false, fmt.Errorf("stale generation %d", msg.Generation)
		}
	} else if s.activePlayback != nil && msg.Generation != s.activePlayback.Generation {
		s.recordTimelineLocked(TimelineStaleRejected, msg.Generation, "", msg.PlaybackID, "stale_generation_cancel")
		s.emitErrorLocked(ErrCodeStaleGeneration, fmt.Sprintf("cancel generation %d / playback %q does not match active %d / %q", msg.Generation, msg.PlaybackID, s.activePlayback.Generation, s.activePlayback.PlaybackID), true, "")
		return PlaybackWatchdogScope{}, false, fmt.Errorf("stale generation %d", msg.Generation)
	}

	s.cancelPendingCuesLocked("cancelled by client")
	s.clearPendingInboxConfirmLocked()
	validStop := (msg.PlaybackID != "" && s.activePlayback != nil) || (msg.PlaybackID == "" && msg.Generation >= s.generation)
	if validStop {
		hadActiveChoiceOrDeferred := s.hasActiveSummaryClarifyLocked() || s.deferredGroupedCatchup
		s.deferredGroupedCatchup = false
		s.summaryClarify = summaryClarifyState{}
		s.cancelReplyPlayForStopLocked()
		for _, mid := range s.pendingOrder {
			if r, ok := s.replies[mid]; ok && !r.Completed && !r.Dismissed {
				if hadActiveChoiceOrDeferred {
					r.AwaitExplicitSelection = true
				}
				if r.IsBacklog && !r.Recapped {
					r.RecapAttempted = true
				}
			}
		}
	}
	if msg.PlaybackID == "" && msg.Generation >= s.generation {
		s.cancelSeq++
		if s.activeSynthID != 0 {
			s.cancelInFlightSynthLocked()
		}
	}
	if s.activePlayback == nil {
		return PlaybackWatchdogScope{}, false, nil
	}

	settledScope := PlaybackWatchdogScope{
		SessionID:  s.sessionID,
		Epoch:      s.activePlayback.Epoch,
		PlaybackID: s.activePlayback.PlaybackID,
		Generation: s.activePlayback.Generation,
		AttemptID:  s.activePlayback.AttemptID,
	}

	if s.activePlayback.Kind == PlaybackKindCatchupRecap {
		pb := s.activePlayback
		recapID := pb.RecapID
		msgIDs := slices.Clone(pb.MessageIDs)
		captionText := pb.CaptionText
		s.stopActivePlaybackLocked(stopPlaybackOptions{
			emitCancel:     true,
			cancelMessage:  msg.Reason,
			timelineDetail: "recap_explicit_stop",
			replyState:     CardPlaybackPending,
			hasRemainder:   true,
			emitCard:       true,
		})
		for _, mid := range msgIDs {
			if rec, ok := s.replies[mid]; ok && !rec.Completed && !rec.Dismissed {
				rec.Recapped = true
				rec.RecapOutcome = RecapOutcomeStopped
				rec.RecapAttempted = true
			}
		}
		s.emitRecapStatusCaptionLocked(recapID, RecapStatusStopped, msgIDs, captionText, true)
		s.pendingRecapAcks = append(s.pendingRecapAcks, ReplyRecapAckEvent{
			MessageIDs: msgIDs,
			Outcome:    RecapOutcomeStopped,
			Release:    s.takeRecapClaimLocked(),
		})
		return settledScope, true, nil
	}

	canceledPBID := s.activePlayback.PlaybackID
	s.stopActivePlaybackLocked(stopPlaybackOptions{
		emitCancel:     true,
		cancelMessage:  msg.Reason,
		timelineDetail: msg.Reason,
		replyState:     CardPlaybackPending,
		hasRemainder:   true,
		emitCard:       true,
	})
	s.recordDebugPlaybackAckLocked(canceledPBID, PlaybackStatusInterrupted, DebugReasonClientCancelled, false)
	return settledScope, true, nil
}

// HandlePlaybackAck processes client playback progress/completion/interruption.
// Stale epoch or stale generation acknowledgments are rejected and cannot
// consume cards, advance cursors, or complete replies.
func (s *Session) HandlePlaybackAck(ctx context.Context, ack PlaybackAckMessage) error {
	if err := ack.Validate(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.requireEpochAndReconciledLocked(ack.Epoch); err != nil {
		return err
	}
	s.lastActivity = s.clock()

	if s.consumeCueAckLocked(ack) {
		return nil
	}
	if s.consumeRecallAccessCancelledAckLocked(ack) {
		return nil
	}

	pb := s.activePlayback
	if pb == nil {
		s.recordTimelineLocked(TimelineStaleRejected, ack.Generation, "", ack.PlaybackID, "no_active_playback")
		s.emitErrorLocked(ErrCodeStaleGeneration, "no active playback for ack", true, "")
		return errors.New("no active playback")
	}
	if ack.Generation != pb.Generation || ack.PlaybackID != pb.PlaybackID {
		s.recordTimelineLocked(TimelineStaleRejected, ack.Generation, "", ack.PlaybackID, "stale_generation_ack")
		s.emitErrorLocked(ErrCodeStaleGeneration, fmt.Sprintf("ack generation %d does not match active %d", ack.Generation, pb.Generation), true, "")
		return fmt.Errorf("stale generation %d (active %d)", ack.Generation, pb.Generation)
	}

	if ack.Seq > pb.LastSentSeq {
		s.recordTimelineLocked(TimelineStaleRejected, ack.Generation, firstID(pb.MessageIDs), ack.PlaybackID, fmt.Sprintf("ack_seq_%d_exceeds_sent_%d", ack.Seq, pb.LastSentSeq))
		s.emitErrorLocked(ErrCodeInvalidMessage, fmt.Sprintf("ack seq %d exceeds last sent seq %d", ack.Seq, pb.LastSentSeq), true, "")
		return fmt.Errorf("ack seq %d exceeds last sent seq %d", ack.Seq, pb.LastSentSeq)
	}

	switch ack.Status {
	case PlaybackAckProgress:
		if ack.Seq > pb.LastAckedSeq {
			pb.LastAckedSeq = ack.Seq
			pb.LastProgressAckAt = s.clock()
		}
		s.spokenNoteAckLocked(pb, ack.Seq, false)
		if pb.Kind == PlaybackKindReply && s.accessChecker != nil {
			if rec, ok := s.replies[firstID(pb.MessageIDs)]; ok {
				senderAgentID := rec.SenderAgentID
				pbEpoch, pbGen, pbID := s.epoch, pb.Generation, pb.PlaybackID
				allowed := s.accessAllowedWithUnlockLocked(ctx, senderAgentID)
				if s.activePlayback != pb || s.epoch != pbEpoch || pb.Generation != pbGen || pb.PlaybackID != pbID {
					return nil
				}
				if !allowed {
					if r, exists := s.replies[firstID(pb.MessageIDs)]; exists && !r.Completed && !r.Dismissed {
						r.AwaitExplicitSelection = true
					}
					s.stopActivePlaybackLocked(stopPlaybackOptions{
						emitCancel:     true,
						cancelMessage:  "access to replying agent revoked",
						timelineDetail: "reply_access_revoked",
						replyState:     CardPlaybackPending,
						hasRemainder:   true,
						emitCard:       false,
					})
					if senderAgentID != "" {
						s.pruneFocusedAgentsLocked(s.epoch, map[string]bool{senderAgentID: true})
					}
					return nil
				}
			}
		}
		s.pumpPlaybackFramesLocked()
		return nil

	case PlaybackAckInterrupted:
		if ack.Seq > pb.LastAckedSeq {
			pb.LastAckedSeq = ack.Seq
		}
		interruptedPBID := pb.PlaybackID
		s.stopActivePlaybackLocked(stopPlaybackOptions{
			emitCancel:     false,
			timelineDetail: "client_interrupted",
			replyState:     CardPlaybackPending,
			hasRemainder:   true,
			emitCard:       true,
		})
		s.recordDebugPlaybackAckLocked(interruptedPBID, PlaybackStatusInterrupted, DebugReasonClientInterrupted, true)
		return nil

	case PlaybackAckCompleted:
		lastFrameIdx := int64(len(pb.Frames) - 1)
		if !pb.GeneratedSent || ack.Seq != lastFrameIdx {
			s.recordTimelineLocked(TimelineStaleRejected, ack.Generation, firstID(pb.MessageIDs), ack.PlaybackID, fmt.Sprintf("early_completion_seq_%d_want_%d", ack.Seq, lastFrameIdx))
			s.emitErrorLocked(ErrCodeInvalidMessage, fmt.Sprintf("completed ack seq %d requires final emitted frame seq %d", ack.Seq, lastFrameIdx), true, "")
			return fmt.Errorf("completed ack seq %d requires final emitted frame seq %d (generated=%t)", ack.Seq, lastFrameIdx, pb.GeneratedSent)
		}
		if pb.Kind == PlaybackKindReply && s.accessChecker != nil {
			if rec, ok := s.replies[firstID(pb.MessageIDs)]; ok {
				senderAgentID := rec.SenderAgentID
				pbEpoch, pbGen, pbID := s.epoch, pb.Generation, pb.PlaybackID
				allowed := s.accessAllowedWithUnlockLocked(ctx, senderAgentID)
				if s.activePlayback != pb || s.epoch != pbEpoch || pb.Generation != pbGen || pb.PlaybackID != pbID {
					return nil
				}
				if !allowed {
					if r, exists := s.replies[firstID(pb.MessageIDs)]; exists && !r.Completed && !r.Dismissed {
						r.AwaitExplicitSelection = true
					}
					s.stopActivePlaybackLocked(stopPlaybackOptions{
						emitCancel:     true,
						cancelMessage:  "access to replying agent revoked",
						timelineDetail: "reply_access_revoked",
						replyState:     CardPlaybackPending,
						hasRemainder:   true,
						emitCard:       false,
					})
					if senderAgentID != "" {
						s.pruneFocusedAgentsLocked(s.epoch, map[string]bool{senderAgentID: true})
					}
					return nil
				}
			}
		}
		if ack.Seq > pb.LastAckedSeq {
			pb.LastAckedSeq = ack.Seq
		}
		s.spokenNoteAckLocked(pb, ack.Seq, true)
		s.recordTimelineLocked(TimelineCompletion, pb.Generation, firstID(pb.MessageIDs), pb.PlaybackID, "client_playback_completed")
		s.recordDebugPlaybackAckLocked(pb.PlaybackID, PlaybackStatusOK, "", true)
		finishedKind := pb.Kind
		finishedPlaybackID := pb.PlaybackID
		finishedMsgIDs := pb.MessageIDs
		finishedRecapID := pb.RecapID
		finishedCaptionText := pb.CaptionText
		finishedRecapPresented := pb.RecapPresented
		finishedRecapSuperseded := pb.RecapSuperseded
		finishedRecapSources := pb.RecapSources
		finishedOrderedSlotsUnambiguous := pb.OrderedSlotsUnambiguous
		finishedSummaryCommitted := pb.SummarySourcesCommitted
		s.activePlayback = nil

		if finishedKind == PlaybackKindReceipt || finishedKind == PlaybackKindClarification {
			s.markVisibleAnswerPlaybackCompletedLocked(finishedPlaybackID)
		}

		// Only genuine completion of a reply's own playback consumes the reply card.
		// Offer/cue/receipt/catchup_recap streams reference replies without marking them heard.
		if finishedKind == PlaybackKindReply {
			for _, mid := range finishedMsgIDs {
				if rec, ok := s.replies[mid]; ok {
					rec.Completed = true
					rec.HasRemainder = false
					rec.PlaybackState = CardPlaybackCompleted
					s.removePendingLocked(mid)
					s.pendingReplyAcks = append(s.pendingReplyAcks, ReplyAckEvent{
						MessageID: mid,
						Action:    ReplyAckCompleted,
					})
					s.emitReplyCardLocked(rec)
				}
			}
			s.pruneRetainedRepliesLocked()
		} else if finishedKind == PlaybackKindCatchupRecap {
			if !finishedSummaryCommitted && !finishedRecapSuperseded {
				s.commitSummarySourcesLocked(finishedRecapID, finishedMsgIDs)
			}
			if !finishedRecapPresented && !finishedRecapSuperseded && finishedOrderedSlotsUnambiguous {
				s.recall.incompleteRecapEpoch = 0
				s.commitRecapSourcesLocked(finishedRecapSources)
			}
			liveIDs := make([]string, 0, len(finishedMsgIDs))
			for _, mid := range finishedMsgIDs {
				if rec, ok := s.replies[mid]; ok && !rec.Completed && !rec.Dismissed {
					rec.Recapped = true
					rec.RecapOutcome = RecapOutcomeCompleted
					rec.RecapAttempted = true
					liveIDs = append(liveIDs, mid)
					s.emitReplyCardLocked(rec)
				}
			}
			s.emitRecapStatusCaptionLocked(finishedRecapID, RecapStatusCompleted, liveIDs, finishedCaptionText, false)
			s.pendingRecapAcks = append(s.pendingRecapAcks, ReplyRecapAckEvent{
				MessageIDs: liveIDs,
				Outcome:    RecapOutcomeCompleted,
				Release:    s.takeRecapClaimLocked(),
			})
		} else if finishedKind == PlaybackKindProactiveUpdate || finishedKind == PlaybackKindProactiveDigest {
			for _, uid := range finishedMsgIDs {
				s.pendingProactiveAcks = append(s.pendingProactiveAcks, ProactiveAckEvent{
					UpdateID: uid,
					Kind:     finishedKind,
					Status:   PlaybackAckCompleted,
				})
			}
		}
		s.refreshForegroundClearLocked()
		if s.returnCuePending && s.canEmitAudioLocked() {
			s.returnCuePending = false
			_ = s.emitCueLocked(ctx, "return_catchup_cue")
		}

		// After a selected reply completes, offer remainder of interrupted reply if any.
		if finishedKind == PlaybackKindReply && s.interruptedReplyID != "" && s.canEmitAudioLocked() {
			intID := s.interruptedReplyID
			s.interruptedReplyID = ""
			if intRec, ok := s.replies[intID]; ok && !intRec.Completed && !intRec.Dismissed {
				intRec.AwaitExplicitSelection = true
				offer := formatRemainderOfferText(intRec)
				s.startOfferLocked(ctx, PlaybackKindRemainderOffer, []string{intID}, "remainder_"+intID, offer, 4)
				return nil
			}
		}

		// Prioritize eligible fresh replies over optional catch-up offers, and
		// drain eligible fresh replies after offer completion as well (backlog
		// items remain held by AwaitExplicitSelection).
		if s.canEmitAudioLocked() {
			if finishedKind == PlaybackKindReceipt || finishedKind == PlaybackKindReply {
				s.drainOrOfferCatchupLocked(ctx)
				return nil
			}
			if s.deferredGroupedCatchup && s.catchupRecapV1 &&
				!s.autoReplyDeferredLocked() &&
				s.pendingReplyPlay == nil && s.activeReplyPlay == nil &&
				s.nextPlayableReplyLocked() == nil {
				s.deferredGroupedCatchup = false
				s.startGroupedCatchupLocked(ctx)
				return nil
			}
			s.maybeStartNextPendingReplyLocked(ctx)
		}
		return nil
	}
	return nil
}

// CheckIdleTimeout enforces the bounded idle/session timeout, including stalled
// active playback or input streams that stop receiving client activity/acks.
// If idle duration >= idleTimeout, emits session.close(idle_timeout), disconnects,
// transitions any unfinished reply playback back to pending/recoverable, and
// suppresses further audio.
func (s *Session) CheckIdleTimeout() bool {
	return s.CheckIdleTimeoutOutcome().TimedOut
}

// idleExpiredLocked reports whether the idle deadline has passed on a
// connected session.
func (s *Session) idleExpiredLocked(now time.Time) bool {
	return s.connected && now.Sub(s.lastActivity) >= s.idleTimeout
}

// idleGraceAppliesLocked reports whether the idle timeout is deferred for
// reply playback that began before the idle deadline. The deferral is bounded
// by IdlePlaybackGraceMs from playback start and only delays the idle close;
// authorization and session expiry are enforced elsewhere and are unaffected.
func (s *Session) idleGraceAppliesLocked(now time.Time) bool {
	pb := s.activePlayback
	if pb == nil || pb.Kind != PlaybackKindReply || pb.StartedAt.IsZero() {
		return false
	}
	if !pb.StartedAt.Before(s.lastActivity.Add(s.idleTimeout)) {
		return false
	}
	return now.Sub(pb.StartedAt) < time.Duration(IdlePlaybackGraceMs)*time.Millisecond
}

// CheckIdleTimeoutOutcome evaluates the bounded idle/session timeout and reports
// whether an in-flight committed turn was interrupted before cancellation.
func (s *Session) CheckIdleTimeoutOutcome() IdleTimeoutOutcome {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.connected {
		return IdleTimeoutOutcome{}
	}
	now := s.clock()
	if now.Sub(s.lastActivity) < s.idleTimeout {
		return IdleTimeoutOutcome{}
	}
	if s.idleGraceAppliesLocked(now) {
		return IdleTimeoutOutcome{}
	}

	interruptedInFlightTurn := s.inFlightTurnID != 0 || s.inFlightCancel != nil || len(s.turnQueue) > 0

	s.cancelInFlightTurnLocked()
	s.cancelInFlightSynthLocked()
	s.clearCardPlayLocked("disconnected")
	s.clearReplyPlayLocked()
	s.clearActiveInputLocked()
	s.clearTurnQueueLocked()
	s.clearPendingInboxConfirmLocked()
	s.stopActivePlaybackLocked(stopPlaybackOptions{
		emitCancel:     false,
		timelineDetail: "idle_timeout",
		replyState:     CardPlaybackPending,
		hasRemainder:   false,
		emitCard:       false,
	})
	if s.unackedPlayback != nil {
		s.transitionIncompleteReplyLocked(s.unackedPlayback, CardPlaybackPending, false, false, "", false)
		s.unackedPlayback = nil
	}
	s.talking = false

	closeReason := "session idle timeout exceeded"
	timelineDetail := string(CloseCodeIdleTimeout)
	if interruptedInFlightTurn {
		closeReason = CloseReasonIdleTimeoutInFlightTurn
		timelineDetail = CloseReasonIdleTimeoutInFlightTurn
	}

	_ = s.emitMessageLocked(SessionCloseMessage{
		V:      ProtocolVersion,
		Type:   TypeSessionClose,
		Epoch:  s.epoch,
		Code:   CloseCodeIdleTimeout,
		Reason: closeReason,
	})
	s.recordTimelineLocked(TimelineSessionClosed, s.generation, "", "", timelineDetail)
	s.connected = false
	s.reconciled = false
	s.returnedWithPending = s.pendingCountLocked() > 0
	return IdleTimeoutOutcome{
		TimedOut:                true,
		InterruptedInFlightTurn: interruptedInFlightTurn,
	}
}

// HandleClose processes a client-initiated session.close, preserving any
// unfinished reply playback as pending/recoverable for the next reconnect.
func (s *Session) HandleClose(msg SessionCloseMessage) error {
	if err := msg.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if msg.Epoch != 0 && s.connected && msg.Epoch != s.epoch {
		s.recordTimelineLocked(TimelineStaleRejected, 0, "", "", fmt.Sprintf("stale_epoch_close_%d_want_%d", msg.Epoch, s.epoch))
		s.emitErrorLocked(ErrCodeStaleEpoch, fmt.Sprintf("close epoch %d does not match active epoch %d", msg.Epoch, s.epoch), true, "")
		return fmt.Errorf("stale close epoch %d (active %d)", msg.Epoch, s.epoch)
	}
	s.cancelInFlightTurnLocked()
	s.cancelInFlightSynthLocked()
	s.clearCardPlayLocked("disconnected")
	s.clearReplyPlayLocked()
	s.clearActiveInputLocked()
	s.clearTurnQueueLocked()
	s.clearPendingInboxConfirmLocked()
	s.supersedePendingProposalsLocked(ProposalStateSuperseded)
	s.stopActivePlaybackLocked(stopPlaybackOptions{
		emitCancel:     false,
		timelineDetail: "session_close",
		replyState:     CardPlaybackPending,
		hasRemainder:   false,
		emitCard:       false,
	})
	if s.unackedPlayback != nil {
		s.transitionIncompleteReplyLocked(s.unackedPlayback, CardPlaybackPending, false, false, "", false)
		s.unackedPlayback = nil
	}
	s.talking = false
	s.connected = false
	s.reconciled = false
	s.appReadinessAckV1 = false
	s.proactiveCatchupRecapV1 = false
	s.returnedWithPending = s.pendingCountLocked() > 0
	s.recordTimelineLocked(TimelineSessionClosed, s.generation, "", "", string(msg.Code))
	return nil
}

// --- Internal helpers (caller must hold s.mu) ---

func (s *Session) clearActiveInputLocked() {
	if s.activeInput != nil {
		clear(s.activeInput.AudioBuf)
		s.activeInput.AudioBuf = nil
		s.activeInput = nil
	}
}

func (s *Session) cancelInFlightTurnLocked() {
	if s.inFlightCancel != nil {
		s.inFlightCancel()
		s.inFlightCancel = nil
	}
	s.inFlightTurnID = 0
}

func (s *Session) cancelInFlightSynthLocked() {
	s.outputFence++
	s.activeSynthID = 0
	s.activeSynthAutomatic = false
	s.activeSynthMessageID = ""
	s.activeSynthRefID = ""
	s.activeReplyPlay = nil
	if s.inFlightSynthCancel != nil {
		s.inFlightSynthCancel()
		s.inFlightSynthCancel = nil
	}
}

func (s *Session) isTurnCurrentLocked(turnEpoch, turnID uint64, turnCtx context.Context) bool {
	return s.connected && s.reconciled && s.epoch == turnEpoch && s.inFlightTurnID == turnID && s.memoryVersion == s.inFlightTurnMemoryVersion && turnCtx.Err() == nil
}

// canEmitAudioLocked is the single shared output eligibility check required
// before cue generation, speech synthesis, resume, queue drain, and
// credit-driven frame emission.
func (s *Session) canEmitAudioLocked() bool {
	return s.connected && s.reconciled && s.userPresent && !s.talking && s.activeInput == nil
}

// ErrAppReadinessNotNegotiated reports an app.readiness frame on a session that
// was not granted CapabilityAppReadinessV1.
var ErrAppReadinessNotNegotiated = errors.New("app_readiness_v1 not negotiated")

// ErrAppReadinessAckNotNegotiated reports a sequenced app.readiness frame
// (seq > 0) on a session that was not granted CapabilityAppReadinessAckV1.
var ErrAppReadinessAckNotNegotiated = errors.New("app_readiness_ack_v1 not negotiated")

// ErrRecapPresentAckNotNegotiated reports a recap.presented frame on a session
// that was not granted CapabilityRecapPresentAckV1.
var ErrRecapPresentAckNotNegotiated = errors.New("recap_present_ack_v1 not negotiated")

func (s *Session) requireEpochAndReconciledLocked(epoch uint64) error {
	if !s.connected || !s.reconciled {
		s.recordTimelineLocked(TimelineStaleRejected, 0, "", "", "not_reconciled")
		s.emitErrorLocked(ErrCodeNotReconciled, "session not reconciled; send session.hello first", true, "")
		return errors.New("session not reconciled")
	}
	if epoch != s.epoch {
		s.recordTimelineLocked(TimelineStaleRejected, 0, "", "", fmt.Sprintf("stale_epoch_%d_want_%d", epoch, s.epoch))
		s.emitErrorLocked(ErrCodeStaleEpoch, fmt.Sprintf("epoch %d does not match active epoch %d", epoch, s.epoch), true, "")
		return fmt.Errorf("stale epoch %d (active %d)", epoch, s.epoch)
	}
	return nil
}

// stopActivePlaybackLocked is the single interruption operation for any live
// playback stream. If no playback is active, it is a no-op (preventing duplicate
// cancellations after an explicit session.cancel).
func (s *Session) stopActivePlaybackLocked(opts stopPlaybackOptions) {
	if opts.emitCancel {
		s.cancelPendingCuesLocked(opts.cancelMessage)
	}
	pb := s.activePlayback
	if pb == nil {
		return
	}
	s.activePlayback = nil
	s.spokenNotePlaybackStoppedLocked()
	s.spokenReadbackStoppedLocked(pb)

	if opts.emitCancel && s.connected && s.reconciled {
		_ = s.emitMessageLocked(PlaybackEndMessage{
			V:           ProtocolVersion,
			Type:        TypePlaybackEnd,
			Epoch:       s.epoch,
			PlaybackID:  pb.PlaybackID,
			Generation:  pb.Generation,
			Reason:      PlaybackEndCancelled,
			LastSentSeq: pb.LastSentSeq,
			Message:     opts.cancelMessage,
		})
	}
	s.recordTimelineLocked(TimelineStop, pb.Generation, firstID(pb.MessageIDs), pb.PlaybackID, opts.timelineDetail)
	if (pb.Kind == PlaybackKindReceipt || pb.Kind == PlaybackKindClarification) && pb.LastAckedSeq >= 0 {
		s.markVisibleAnswerInterruptedLocked(pb.PlaybackID)
		if s.directAnswers && s.connected && s.reconciled && pb.CaptionSpanID != "" {
			s.nextCaptionSeq++
			intMsg := CaptionUpdateMessage{
				V:           ProtocolVersion,
				Type:        TypeCaptionUpdate,
				Epoch:       s.epoch,
				Speaker:     CaptionSpeakerAssistant,
				SpanID:      pb.CaptionSpanID,
				Seq:         s.nextCaptionSeq,
				Text:        pb.CaptionText,
				Final:       true,
				Interrupted: true,
				PlaybackID:  pb.PlaybackID,
				Generation:  pb.Generation,
			}
			if s.feedCorrelation {
				intMsg.RequestID = pb.CaptionCorr.RequestID
				intMsg.UtteranceID = pb.CaptionCorr.UtteranceID
			}
			if pb.CaptionCorr.OutcomeKind != DirectOutcomeNone {
				intMsg.OutcomeKind = pb.CaptionCorr.OutcomeKind
			}
			_ = s.emitMessageLocked(intMsg)
		}
	}
	if pb.Kind == PlaybackKindCatchupRecap {
		if opts.timelineDetail != "recap_item_dismissed" && opts.timelineDetail != "recap_access_revoked" {
			for _, mid := range pb.MessageIDs {
				if rec, ok := s.replies[mid]; ok && !rec.Completed && !rec.Dismissed {
					rec.AwaitExplicitSelection = true
					rec.RecapAttempted = true
				}
			}
		}
		if opts.timelineDetail != "recap_explicit_stop" && opts.timelineDetail != "recap_item_dismissed" && opts.timelineDetail != "recap_access_revoked" {
			s.releaseRecapClaimLocked()
			s.emitRecapStatusCaptionLocked(pb.RecapID, RecapStatusInterrupted, nil, "", true)
		}
	}
	if pb.Kind == PlaybackKindProactiveUpdate || pb.Kind == PlaybackKindProactiveDigest {
		for _, uid := range pb.MessageIDs {
			s.pendingProactiveAcks = append(s.pendingProactiveAcks, ProactiveAckEvent{
				UpdateID: uid,
				Kind:     pb.Kind,
				Status:   PlaybackAckInterrupted,
				Reason:   opts.timelineDetail,
			})
		}
	}
	s.refreshForegroundClearLocked()
	state := opts.replyState
	if state == "" {
		state = CardPlaybackPending
	}
	s.transitionIncompleteReplyLocked(pb, state, opts.hasRemainder, opts.emitCard, opts.skipMessageID, opts.recordInterrupted)
}

// transitionIncompleteReplyLocked transitions any reply referenced by an
// unfinished playback stream out of "playing" into a recoverable non-playing
// state held for explicit user selection.
func (s *Session) transitionIncompleteReplyLocked(pb *activePlaybackState, state CardPlaybackState, hasRemainder bool, emitCard bool, skipMessageID string, recordInterrupted bool) {
	if pb == nil || pb.Kind != PlaybackKindReply {
		return
	}
	for _, mid := range pb.MessageIDs {
		if mid == skipMessageID {
			continue
		}
		if rec, ok := s.replies[mid]; ok && !rec.Completed && !rec.Dismissed {
			rec.PlaybackState = state
			rec.AwaitExplicitSelection = true
			if hasRemainder {
				rec.HasRemainder = true
			}
			if recordInterrupted {
				s.interruptedReplyID = mid
			}
			if emitCard && s.connected && s.reconciled {
				s.emitReplyCardLocked(rec)
			}
		}
	}
}

func validateSynthesizedFrames(frames [][]byte) error {
	if len(frames) == 0 {
		return errors.New("provider synthesized zero audio frames")
	}
	for i, payload := range frames {
		if len(payload) > MaxAudioFramePayloadBytes {
			return fmt.Errorf("provider synthesized frame %d exceeding max payload (%d > %d)", i, len(payload), MaxAudioFramePayloadBytes)
		}
	}
	return nil
}

// TranscriptSynthesizer is an optional Provider capability: a synthesizer that
// also reports the transcript of the audio it produced. When the session's
// provider implements it, delayed-reply audio is withheld unless the transcript
// verifies against the approved spoken text (see speech.VerifyTranscript).
// Providers that do not implement it are not checked.
type TranscriptSynthesizer interface {
	SynthesizeSpeechWithTranscript(ctx context.Context, refID string, text string, format AudioFormat, frameCount int) (frames [][]byte, transcript string, err error)
}

func (s *Session) synthesizeLocked(ctx context.Context, refID, text string, frameCount int) ([][]byte, error) {
	frames, _, _, err := s.synthesizeVerifiedLocked(ctx, refID, text, frameCount, false)
	return frames, err
}

// synthesizeVerifiedLocked synthesizes speech; when verify is set and the
// provider reports transcripts, it also returns the transcript. checked
// reports whether the provider returned a transcript to verify.
func (s *Session) synthesizeVerifiedLocked(ctx context.Context, refID, text string, frameCount int, verify bool) (frames [][]byte, transcript string, checked bool, err error) {
	if !s.canEmitAudioLocked() {
		return nil, "", false, errPlaybackSuperseded
	}
	if s.provider == nil {
		return nil, "", false, errors.New("voice provider is not configured")
	}
	provider := s.provider
	gate := s.playbackGate
	format := s.audioFormat
	startEpoch := s.epoch
	startFence := s.outputFence
	captureTranscript := s.debugCaptureActiveLocked() && SynthesisPurposeFromContext(ctx) != SynthesisPurposeCue
	s.nextSynthID++
	mySynthID := s.nextSynthID
	synthCtx, cancelSynth := context.WithCancel(ctx)
	s.activeSynthID = mySynthID
	s.activeSynthRefID = refID
	s.inFlightSynthCancel = cancelSynth
	s.mu.Unlock()

	if gate != nil && !gate(synthCtx) {
		s.mu.Lock()
		cancelSynth()
		if s.activeSynthID == mySynthID {
			s.activeSynthID = 0
			s.inFlightSynthCancel = nil
		}
		return nil, "", false, errPlaybackGateDenied
	}

	if ts, ok := provider.(TranscriptSynthesizer); ok && (verify || captureTranscript) {
		checked = verify
		frames, transcript, err = ts.SynthesizeSpeechWithTranscript(synthCtx, refID, text, format, frameCount)
	} else {
		frames, err = provider.SynthesizeSpeech(synthCtx, refID, text, format, frameCount)
	}

	s.mu.Lock()
	cancelSynth()
	if s.activeSynthID == mySynthID {
		s.activeSynthID = 0
		s.activeSynthRefID = ""
		s.inFlightSynthCancel = nil
	}
	if !s.canEmitAudioLocked() || s.epoch != startEpoch || s.outputFence != startFence || s.activePlayback != nil {
		return nil, "", false, errPlaybackSuperseded
	}
	if err != nil {
		return nil, "", false, err
	}
	if err := validateSynthesizedFrames(frames); err != nil {
		return nil, "", false, err
	}
	return frames, transcript, checked, nil
}

func (s *Session) emitCueLocked(ctx context.Context, refID string) error {
	frames, err := s.synthesizeLocked(WithSynthesisPurpose(ctx, SynthesisPurposeCue), refID, "cue", 1)
	if err != nil {
		return err
	}
	return s.emitCueFramesLocked(refID, frames)
}

// consumeCueAckLocked quietly accepts a client ack for a recently emitted cue
// stream, whether or not newer speech is active. It never touches
// activePlayback. Progress acks leave the cue pending; completed and
// interrupted acks consume it, so a duplicate is rejected as stale.
func (s *Session) consumeCueAckLocked(ack PlaybackAckMessage) bool {
	for i, c := range s.pendingCues {
		if ack.Epoch != c.Epoch || ack.PlaybackID != c.PlaybackID || ack.Generation != c.Generation || ack.Seq < 0 || ack.Seq > c.LastSeq {
			continue
		}
		if ack.Status != PlaybackAckProgress {
			s.pendingCues = append(s.pendingCues[:i:i], s.pendingCues[i+1:]...)
		}
		return true
	}
	return false
}

// emitCueFramesLocked emits a cue as its own stream: every frame is sent at
// once (a cue is short and bounded, so no credit pacing is needed) followed by
// playback.end(generated). A multi-frame cue replaces any multi-frame cue still
// playing (whatever the newer cue's length), so cues never stack.
func (s *Session) emitCueFramesLocked(refID string, frames [][]byte) error {
	if len(frames) == 0 {
		return errors.New("cue has no frames")
	}
	// Cancel before this stream's playback.start: the client ignores a cancel
	// for an older generation once a newer stream has started.
	s.cancelPendingCuesLocked("superseded by a newer cue")
	last := len(frames) - 1
	s.generation++
	s.nextStreamID++
	s.nextPlaybackID++
	pbID := fmt.Sprintf("pb_cue_%04d", s.nextPlaybackID)
	if err := s.emitMessageLocked(PlaybackStartMessage{
		V:           ProtocolVersion,
		Type:        TypePlaybackStart,
		Epoch:       s.epoch,
		PlaybackID:  pbID,
		StreamID:    s.nextStreamID,
		Generation:  s.generation,
		Kind:        PlaybackKindCue,
		Audio:       s.audioFormat,
		TotalFrames: len(frames),
		StartSeq:    0,
	}); err != nil {
		return err
	}
	for i, payload := range frames {
		flags := FrameFlagCue
		if i == last {
			flags |= FrameFlagEndOfStream
		}
		if err := s.emitFrameLocked(AudioFrame{
			Version:    ProtocolVersion,
			Kind:       FrameKindPlayback,
			Flags:      flags,
			StreamID:   s.nextStreamID,
			Epoch:      s.epoch,
			Generation: s.generation,
			Sequence:   uint64(i),
			Payload:    payload,
		}); err != nil {
			return err
		}
	}
	if err := s.emitMessageLocked(PlaybackEndMessage{
		V:           ProtocolVersion,
		Type:        TypePlaybackEnd,
		Epoch:       s.epoch,
		PlaybackID:  pbID,
		Generation:  s.generation,
		Reason:      PlaybackEndGenerated,
		LastSentSeq: int64(last),
	}); err != nil {
		return err
	}
	s.pendingCues = append(s.pendingCues, cueStreamState{Epoch: s.epoch, PlaybackID: pbID, Generation: s.generation, LastSeq: int64(last)})
	if len(s.pendingCues) > maxPendingCues {
		s.pendingCues = s.pendingCues[len(s.pendingCues)-maxPendingCues:]
	}
	s.recordTimelineLocked(TimelineCueEmitted, s.generation, "", pbID, refID)
	return nil
}

// cancelPendingCuesLocked ends every multi-frame cue still awaiting its
// completion ack with playback.end(cancelled) so the client drops the unplayed
// tail at once (barge-in, stop, a new reply or a newer cue). Single-frame cues
// are left alone. The cue stays pending so the client's late ack is consumed
// quietly.
func (s *Session) cancelPendingCueLocked(playbackID string, generation uint64, message string) bool {
	if !s.connected || !s.reconciled || playbackID == "" {
		return false
	}
	for i := range s.pendingCues {
		c := &s.pendingCues[i]
		if c.LastSeq == 0 || c.Cancelled || c.Epoch != s.epoch {
			continue
		}
		if c.PlaybackID != playbackID || c.Generation != generation {
			continue
		}
		c.Cancelled = true
		_ = s.emitMessageLocked(PlaybackEndMessage{
			V:           ProtocolVersion,
			Type:        TypePlaybackEnd,
			Epoch:       s.epoch,
			PlaybackID:  c.PlaybackID,
			Generation:  c.Generation,
			Reason:      PlaybackEndCancelled,
			LastSentSeq: c.LastSeq,
			Message:     message,
		})
		return true
	}
	return false
}

func (s *Session) cancelPendingCuesLocked(message string) {
	if !s.connected || !s.reconciled {
		return
	}
	for i := range s.pendingCues {
		c := &s.pendingCues[i]
		if c.LastSeq == 0 || c.Cancelled || c.Epoch != s.epoch {
			continue
		}
		c.Cancelled = true
		_ = s.emitMessageLocked(PlaybackEndMessage{
			V:           ProtocolVersion,
			Type:        TypePlaybackEnd,
			Epoch:       s.epoch,
			PlaybackID:  c.PlaybackID,
			Generation:  c.Generation,
			Reason:      PlaybackEndCancelled,
			LastSentSeq: c.LastSeq,
			Message:     message,
		})
	}
}

func (s *Session) emitSpeechUnavailableCueLocked(cueRefID, messageID string, manualPlay bool) bool {
	cueEmitted := false
	debugCueEmitted := false
	if cueRefID != "" {
		// Unavailable delayed speech: a soft local blown-bottle cue
		// replaces the provider cue (already synthesized above and discarded).
		if bottle := speechUnavailableCueFrames(s.audioFormat); len(bottle) > 0 {
			debugCueEmitted = s.emitCueFramesLocked(cueRefID, bottle) == nil
			cueEmitted = true
			s.emitReplyDiagLocked(ReplyDiagEvent{
				Stage:        "reply.cue_emitted",
				Outcome:      "ok",
				MessageID:    messageID,
				PlaybackKind: "cue",
				ManualPlay:   manualPlay,
			})
		}
	}
	if !cueEmitted && !manualPlay {
		s.emitReplyDiagLocked(ReplyDiagEvent{
			Stage:         "reply.cue_emitted",
			Outcome:       "skipped",
			MessageID:     messageID,
			PlaybackKind:  "cue",
			DurationState: "skipped",
			ManualPlay:    false,
		})
	}
	return debugCueEmitted
}

func (s *Session) playReplyWithCueLocked(ctx context.Context, rec *ReplyRecord, cueRefID string, attemptID string, manualPlay bool) {
	s.playReplyWithOptionsLocked(ctx, rec, cueRefID, attemptID, manualPlay, "")
}

func (s *Session) playReplyWithOptionsLocked(ctx context.Context, rec *ReplyRecord, cueRefID string, attemptID string, manualPlay bool, requestedRendition RenditionKind) {
	opGen := s.debugGenerationLocked() // bound at operation start, before any synthesis
	entryKind := DebugEntryDelayedReply
	if manualPlay {
		entryKind = DebugEntryPlayRetry
	}
	if !s.canEmitAudioLocked() || s.activePlayback != nil || s.activeSynthID != 0 {
		if manualPlay {
			refusal := "unknown"
			switch {
			case !s.connected:
				refusal = "disconnected"
			case !s.reconciled:
				refusal = "not_reconciled"
			case s.talking || s.activeInput != nil:
				refusal = "active_input"
			case s.activePlayback != nil:
				refusal = "active_playback"
			case s.activeSynthID != 0:
				refusal = "active_synth"
			}
			s.emitReplyDiagLocked(ReplyDiagEvent{
				Stage:             "reply.play_terminal",
				Outcome:           "refused",
				MessageID:         rec.MessageID,
				PlayRefusalReason: refusal,
				ManualPlay:        true,
			})
		}
		return
	}
	synthStage := "reply.speech_synth"
	verifyStage := "reply.transcript_verify"
	playStartStage := "reply.playback_start"
	if manualPlay {
		synthStage = "reply.play_resynth"
		verifyStage = "reply.play_verify"
		playStartStage = "reply.play_playback_start"
	}

	prevState := rec.PlaybackState
	restoreSuperseded := func() {
		if rec.Dismissed || rec.Completed {
			return
		}
		// Preserve speech_failed or interrupted state so automatic queue drains
		// never silently retry a failed card after supersession.
		if prevState == CardPlaybackSpeechFailed || prevState == CardPlaybackInterrupted {
			rec.PlaybackState = prevState
			return
		}
		rec.PlaybackState = CardPlaybackQueued
		rec.SpeechFailedReason = ""
	}
	if !manualPlay {
		if ag := s.autoPlaybackGate; ag != nil {
			preSynthEpoch := s.epoch
			preSynthFence := s.outputFence
			s.mu.Unlock()
			allowed := ag(ctx)
			s.mu.Lock()
			if s.epoch != preSynthEpoch || s.outputFence != preSynthFence {
				return
			}
			if !allowed {
				if !rec.Completed && !rec.Dismissed && rec.PlaybackState == prevState && s.activeCardPlay == nil && s.pendingCardPlay == nil {
					rec.AwaitExplicitSelection = true
					if prevState == CardPlaybackSpeechFailed || prevState == CardPlaybackInterrupted {
						rec.PlaybackState = prevState
					} else {
						rec.PlaybackState = CardPlaybackPending
					}
				}
				return
			}
			if rec.Dismissed || rec.Completed || rec.AwaitExplicitSelection || !s.canEmitAudioLocked() || s.activePlayback != nil || s.activeSynthID != 0 {
				return
			}
		}
		s.activeSynthAutomatic = true
		defer func() { s.activeSynthAutomatic = false }()
	}
	var cueFrames [][]byte
	if cueRefID != "" {
		cueStart := time.Now()
		cf, cerr := s.synthesizeLocked(WithSynthesisPurpose(ctx, SynthesisPurposeCue), cueRefID, "cue", 1)
		cueDurMs := max(time.Since(cueStart).Milliseconds(), 0)
		if cerr != nil {
			if errors.Is(cerr, errPlaybackSuperseded) {
				s.emitReplyDiagLocked(ReplyDiagEvent{
					Stage:         "reply.cue_synth",
					Outcome:       "superseded",
					MessageID:     rec.MessageID,
					PlaybackKind:  "cue",
					DurationMs:    cueDurMs,
					DurationState: "ok",
					ManualPlay:    manualPlay,
				})
				restoreSuperseded()
				return
			}
			s.emitReplyDiagLocked(ReplyDiagEvent{
				Stage:         "reply.cue_synth",
				Outcome:       "failed",
				MessageID:     rec.MessageID,
				PlaybackKind:  "cue",
				DurationMs:    cueDurMs,
				DurationState: "ok",
				ManualPlay:    manualPlay,
			})
		} else {
			s.emitReplyDiagLocked(ReplyDiagEvent{
				Stage:         "reply.cue_synth",
				Outcome:       "ok",
				MessageID:     rec.MessageID,
				PlaybackKind:  "cue",
				DurationMs:    cueDurMs,
				DurationState: "ok",
				ManualPlay:    manualPlay,
			})
			cueFrames = cf
		}
	} else if !manualPlay {
		s.emitReplyDiagLocked(ReplyDiagEvent{
			Stage:         "reply.cue_synth",
			Outcome:       "skipped",
			MessageID:     rec.MessageID,
			PlaybackKind:  "cue",
			DurationState: "skipped",
			ManualPlay:    false,
		})
	}
	// Spoken rendition and caption only; rec.Summary (the written card) is untouched.
	renderStart := time.Now()
	s.decideProactiveIntroLocked(rec, manualPlay)
	summaryText, rendition, rerr := s.resolveReplySpeechLocked(ctx, rec, requestedRendition, manualPlay)
	if rerr != nil {
		if errors.Is(rerr, errPlaybackSuperseded) {
			renderDurMs := max(time.Since(renderStart).Milliseconds(), 0)
			s.emitReplyDiagLocked(ReplyDiagEvent{
				Stage:         synthStage,
				Outcome:       "superseded",
				MessageID:     rec.MessageID,
				PlaybackKind:  "reply",
				DurationMs:    renderDurMs,
				DurationState: "ok",
				ManualPlay:    manualPlay,
			})
			restoreSuperseded()
			if manualPlay {
				termOutcome := "superseded"
				if ctx.Err() != nil || !s.connected {
					termOutcome = "disconnected"
				}
				s.emitReplyDiagLocked(ReplyDiagEvent{
					Stage:      "reply.play_terminal",
					Outcome:    termOutcome,
					MessageID:  rec.MessageID,
					ManualPlay: true,
				})
			}
			return
		}
		if errors.Is(rerr, errFullOriginalUnavailable) || rec.PreviewOnly {
			restoreSuperseded()
			if manualPlay {
				s.emitReplyDiagLocked(ReplyDiagEvent{
					Stage:             "reply.play_terminal",
					Outcome:           "refused",
					MessageID:         rec.MessageID,
					PlayRefusalReason: "reply_not_found",
					ManualPlay:        true,
				})
				s.emitCardPlayErrorLocked(ErrCodeInvalidMessage, ErrorStageCardPlayUnavailable, "full original is unavailable", rec.MessageID, attemptID)
			}
			s.recordTimelineLocked(TimelineSpeechFailed, s.generation, rec.MessageID, "", "full_original_unavailable")
			return
		}
		spokenBody, _ := speech.CompactBody(rec.Summary)
		summaryText = s.replyIntroLocked(rec) + spokenBody
		rendition = RenditionFull
	}
	frameCount := rec.FrameCount
	if frameCount <= 0 {
		frameCount = 16
	}
	synthStart := time.Now()
	var shape TranscriptShape
	replyFrames, transcript, checked, err := s.synthesizeVerifiedLocked(WithTranscriptShapeSink(WithSynthesisPurpose(ctx, SynthesisPurposeDelayedReply), &shape), rec.MessageID, summaryText, frameCount, true)
	synthDurMs := max(time.Since(synthStart).Milliseconds(), 0)
	if err != nil {
		if errors.Is(err, errPlaybackSuperseded) {
			s.emitReplyDiagLocked(ReplyDiagEvent{
				Stage:         synthStage,
				Outcome:       "superseded",
				MessageID:     rec.MessageID,
				PlaybackKind:  "reply",
				DurationMs:    synthDurMs,
				DurationState: "ok",
				ManualPlay:    manualPlay,
			})
			restoreSuperseded()
			if manualPlay {
				termOutcome := "superseded"
				if ctx.Err() != nil || !s.connected {
					termOutcome = "disconnected"
				}
				s.emitReplyDiagLocked(ReplyDiagEvent{
					Stage:      "reply.play_terminal",
					Outcome:    termOutcome,
					MessageID:  rec.MessageID,
					ManualPlay: true,
				})
			}
			return
		}
		if rec.Dismissed {
			return
		}
		s.emitReplyDiagLocked(ReplyDiagEvent{
			Stage:              synthStage,
			Outcome:            "failed",
			MessageID:          rec.MessageID,
			PlaybackKind:       "reply",
			SpeechFailedReason: "synthesis_failed",
			DurationMs:         synthDurMs,
			DurationState:      "ok",
			ManualPlay:         manualPlay,
		})
		debugCueEmitted := s.emitSpeechUnavailableCueLocked(cueRefID, rec.MessageID, manualPlay)
		// Card MUST be preserved if speech synthesis fails.
		rec.PlaybackState = CardPlaybackSpeechFailed
		rec.SpeechFailedReason = "synthesis_failed"
		rec.CardPreserved = true
		if rendition != "" {
			rec.ActiveRendition = rendition
		}
		if manualPlay {
			s.emitCardPlaySpeechFailedErrorLocked("speech synthesis failed", "synthesis_failed", rec.MessageID, attemptID)
			s.emitReplyCardWithAttemptLocked(rec, attemptID)
		} else {
			s.emitSpeechFailedErrorLocked("speech synthesis failed", "synthesis_failed")
			s.emitReplyCardLocked(rec)
		}
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, rec.MessageID, "", "speech_synthesis_failed")
		if manualPlay {
			termOutcome := "speech_failed"
			if ctx.Err() != nil || !s.connected {
				termOutcome = "disconnected"
			}
			s.emitReplyDiagLocked(ReplyDiagEvent{
				Stage:              "reply.play_terminal",
				Outcome:            termOutcome,
				MessageID:          rec.MessageID,
				SpeechFailedReason: "synthesis_failed",
				ManualPlay:         true,
			})
		}
		s.recordDebugReplyOutcomeLocked(entryKind, rec, summaryText, "", false, VerifyOutcomeUnavailable, debugCueEmitted, PlaybackOutcome{Status: PlaybackStatusFailed, Reason: DebugReasonSynthesisFailed}, "", 0, opGen)
		s.advanceAfterSpeechFailureLocked(ctx)
		return
	}
	s.emitReplyDiagLocked(ReplyDiagEvent{
		Stage:         synthStage,
		Outcome:       "ok",
		MessageID:     rec.MessageID,
		PlaybackKind:  "reply",
		DurationMs:    synthDurMs,
		DurationState: "ok",
		ManualPlay:    manualPlay,
	})
	if rec.Dismissed {
		return
	}
	// Fail closed: never release buffered speech (or emit the prior arrival cue)
	// when the transcript is missing, partial, dense or mismatched. No retry and
	// no further provider call; the already-buffered frames are dropped, the
	// local speech-unavailable cue replaces any arrival cue on automatic delayed
	// speech, session.error(speech_failed) is emitted, and the written card
	// remains. The reason is a fixed code; transcript text is never logged.
	if checked {
		verifyStart := time.Now()
		reason := speech.VerifyTranscript(summaryText, transcript)
		verifyDurMs := max(time.Since(verifyStart).Milliseconds(), 0)
		if reason != speech.VerifyOK {
			rejectedAt := time.Now()
			var subreason string
			if reason == speech.VerifyMismatch || reason == speech.VerifyPartial {
				// Diagnostic only: never feeds back into the verdict.
				subreason = string(speech.ClassifyRejection(summaryText, transcript))
			}
			s.emitReplyDiagLocked(ReplyDiagEvent{
				Stage:              verifyStage,
				Outcome:            "failed",
				MessageID:          rec.MessageID,
				PlaybackKind:       "reply",
				SpeechFailedReason: string(reason),
				MismatchSubreason:  subreason,
				TranscriptShape:    shapeForDiag(shape),
				DurationMs:         verifyDurMs,
				DurationState:      "ok",
				ManualPlay:         manualPlay,
			})
			debugCueEmitted := s.emitSpeechUnavailableCueLocked(cueRefID, rec.MessageID, manualPlay)
			rec.PlaybackState = CardPlaybackSpeechFailed
			rec.SpeechFailedReason = string(reason)
			rec.CardPreserved = true
			if rendition != "" {
				rec.ActiveRendition = rendition
			}
			if manualPlay {
				s.emitCardPlaySpeechFailedErrorLocked("speech synthesis failed", string(reason), rec.MessageID, attemptID)
				s.emitReplyCardWithAttemptLocked(rec, attemptID)
			} else {
				s.emitSpeechFailedErrorLocked("speech synthesis failed", string(reason))
				s.emitReplyCardLocked(rec)
			}
			s.emitReplyDiagLocked(ReplyDiagEvent{
				Stage:              "reply.speech_feedback",
				Outcome:            "ok",
				MessageID:          rec.MessageID,
				PlaybackKind:       "reply",
				SpeechFailedReason: string(reason),
				MismatchSubreason:  subreason,
				DurationMs:         max(time.Since(rejectedAt).Milliseconds(), 0),
				DurationState:      "ok",
				ManualPlay:         manualPlay,
			})
			s.recordTimelineLocked(TimelineSpeechFailed, s.generation, rec.MessageID, "", string(reason))
			if manualPlay {
				s.emitReplyDiagLocked(ReplyDiagEvent{
					Stage:              "reply.play_terminal",
					Outcome:            "speech_failed",
					MessageID:          rec.MessageID,
					SpeechFailedReason: string(reason),
					ManualPlay:         true,
				})
			}
			s.recordDebugReplyOutcomeLocked(entryKind, rec, summaryText, transcript, true, VerifyOutcomeFromReason(reason), debugCueEmitted, PlaybackOutcome{Status: PlaybackStatusSkipped, Reason: DebugReasonVerifyRejected}, "", 0, opGen)
			s.advanceAfterSpeechFailureLocked(ctx)
			return
		}
		s.emitReplyDiagLocked(ReplyDiagEvent{
			Stage:         verifyStage,
			Outcome:       "ok",
			MessageID:     rec.MessageID,
			PlaybackKind:  "reply",
			DurationMs:    verifyDurMs,
			DurationState: "ok",
			ManualPlay:    manualPlay,
		})
	} else {
		s.emitReplyDiagLocked(ReplyDiagEvent{
			Stage:         verifyStage,
			Outcome:       "skipped",
			MessageID:     rec.MessageID,
			PlaybackKind:  "reply",
			DurationState: "skipped",
			ManualPlay:    manualPlay,
		})
	}
	// Revalidate live access, playback gate, and session liveness right before
	// emitting cue or reply audio frames so a revocation, mute, or epoch change
	// during stalled synthesis stops audio output before any frame is written.
	preEmitEpoch := s.epoch
	preEmitFence := s.outputFence
	if rec.SenderAgentID != "" && !s.accessAllowedWithUnlockLocked(ctx, rec.SenderAgentID) {
		if s.epoch != preEmitEpoch || s.outputFence != preEmitFence {
			restoreSuperseded()
			return
		}
		if !rec.Completed && !rec.Dismissed {
			rec.AwaitExplicitSelection = true
			if prevState == CardPlaybackSpeechFailed || prevState == CardPlaybackInterrupted {
				rec.PlaybackState = prevState
			} else {
				rec.PlaybackState = CardPlaybackPending
			}
		}
		if manualPlay {
			s.emitReplyDiagLocked(ReplyDiagEvent{
				Stage:             "reply.play_terminal",
				Outcome:           "refused",
				MessageID:         rec.MessageID,
				PlayRefusalReason: "standing_denied",
				ManualPlay:        true,
			})
		}
		return
	}
	if gate := s.playbackGate; gate != nil {
		s.mu.Unlock()
		owned := gate(ctx)
		s.mu.Lock()
		if s.epoch != preEmitEpoch || s.outputFence != preEmitFence {
			restoreSuperseded()
			return
		}
		if !owned {
			if !rec.Completed && !rec.Dismissed {
				rec.AwaitExplicitSelection = true
				restoreSuperseded()
			}
			return
		}
	}
	if !manualPlay {
		if ag := s.autoPlaybackGate; ag != nil {
			s.mu.Unlock()
			allowed := ag(ctx)
			s.mu.Lock()
			if s.epoch != preEmitEpoch || s.outputFence != preEmitFence {
				restoreSuperseded()
				return
			}
			if !allowed {
				if !rec.Completed && !rec.Dismissed && rec.PlaybackState == prevState && s.activeCardPlay == nil && s.pendingCardPlay == nil {
					rec.AwaitExplicitSelection = true
					if prevState == CardPlaybackSpeechFailed || prevState == CardPlaybackInterrupted {
						rec.PlaybackState = prevState
					} else {
						rec.PlaybackState = CardPlaybackPending
					}
				}
				return
			}
		}
	}
	if rec.Dismissed || (!manualPlay && rec.Completed) || !s.canEmitAudioLocked() ||
		s.epoch != preEmitEpoch || s.outputFence != preEmitFence ||
		s.activePlayback != nil || s.activeSynthID != 0 ||
		(!manualPlay && (s.inFlightTurnID != 0 || len(s.turnQueue) > 0 || s.hasActiveConfirmationLocked())) {
		restoreSuperseded()
		return
	}
	debugCueEmitted := false
	if len(cueFrames) > 0 {
		debugCueEmitted = s.emitCueFramesLocked(cueRefID, cueFrames) == nil
		s.emitReplyDiagLocked(ReplyDiagEvent{
			Stage:        "reply.cue_emitted",
			Outcome:      "ok",
			MessageID:    rec.MessageID,
			PlaybackKind: "cue",
			ManualPlay:   manualPlay,
		})
	} else if !manualPlay {
		s.emitReplyDiagLocked(ReplyDiagEvent{
			Stage:         "reply.cue_emitted",
			Outcome:       "skipped",
			MessageID:     rec.MessageID,
			PlaybackKind:  "cue",
			DurationState: "skipped",
			ManualPlay:    false,
		})
	}
	corr := captionCorrelation{
		Rendition: rendition,
		AttemptID: attemptID,
	}
	if err := s.beginPlaybackWithFramesFullLocked(PlaybackKindReply, []string{rec.MessageID}, summaryText, replyFrames, corr, attemptID, !manualPlay); err != nil {
		s.emitReplyDiagLocked(ReplyDiagEvent{
			Stage:              playStartStage,
			Outcome:            "failed",
			MessageID:          rec.MessageID,
			PlaybackKind:       "reply",
			SpeechFailedReason: "playback_start_failed",
			ManualPlay:         manualPlay,
		})
		rec.PlaybackState = CardPlaybackSpeechFailed
		rec.SpeechFailedReason = "playback_start_failed"
		rec.CardPreserved = true
		if rendition != "" {
			rec.ActiveRendition = rendition
		}
		if manualPlay {
			s.emitCardPlaySpeechFailedErrorLocked("speech synthesis failed", "playback_start_failed", rec.MessageID, attemptID)
			s.emitReplyCardWithAttemptLocked(rec, attemptID)
		} else {
			s.emitSpeechFailedErrorLocked("speech synthesis failed", "playback_start_failed")
			s.emitReplyCardLocked(rec)
		}
		s.recordTimelineLocked(TimelineSpeechFailed, s.generation, rec.MessageID, "", "speech_synthesis_failed")
		if manualPlay {
			s.emitReplyDiagLocked(ReplyDiagEvent{
				Stage:              "reply.play_terminal",
				Outcome:            "speech_failed",
				MessageID:          rec.MessageID,
				SpeechFailedReason: "playback_start_failed",
				ManualPlay:         true,
			})
		}
		verifyOutcome := VerifyOutcomeSkipped
		if checked {
			verifyOutcome = VerifyOutcomeOK
		}
		s.recordDebugReplyOutcomeLocked(entryKind, rec, summaryText, transcript, checked, verifyOutcome, debugCueEmitted, PlaybackOutcome{Status: PlaybackStatusFailed, Reason: DebugReasonPlaybackStartFailed}, "", 0, opGen)
		s.advanceAfterSpeechFailureLocked(ctx)
		return
	}
	s.emitReplyDiagLocked(ReplyDiagEvent{
		Stage:        playStartStage,
		Outcome:      "ok",
		MessageID:    rec.MessageID,
		PlaybackKind: "reply",
		ManualPlay:   manualPlay,
	})
	if s.activePlayback != nil && s.activePlayback.FirstAudioLog {
		s.emitReplyDiagLocked(ReplyDiagEvent{
			Stage:        "reply.first_frame_sent",
			Outcome:      "ok",
			MessageID:    rec.MessageID,
			PlaybackKind: "reply",
			ManualPlay:   manualPlay,
		})
	}
	if rendition != "" {
		rec.ActiveRendition = rendition
	}
	verifyOutcome := VerifyOutcomeSkipped
	if checked {
		verifyOutcome = VerifyOutcomeOK
	}
	var pbID string
	var gen uint64
	if s.activePlayback != nil {
		pbID = s.activePlayback.PlaybackID
		gen = s.activePlayback.Generation
	}
	s.recordDebugReplyOutcomeLocked(entryKind, rec, summaryText, transcript, checked, verifyOutcome, debugCueEmitted, PlaybackOutcome{Status: PlaybackStatusOK, Reason: DebugReasonPendingAck}, pbID, gen, opGen)
	rec.PlaybackState = CardPlaybackPlaying
	rec.SpeechFailedReason = ""
	s.emitReplyCardWithAttemptLocked(rec, attemptID)
	if manualPlay {
		s.emitReplyDiagLocked(ReplyDiagEvent{
			Stage:        "reply.play_terminal",
			Outcome:      "ok",
			MessageID:    rec.MessageID,
			PlaybackKind: "reply",
			ManualPlay:   true,
		})
	}
}

func (s *Session) playReplyLocked(ctx context.Context, rec *ReplyRecord) {
	s.playReplyWithCueLocked(ctx, rec, "", "", false)
}

// advanceAfterSpeechFailureLocked runs once a reply's speech attempt has
// terminally failed (synthesis, transcript verification or playback start).
// The failed card is skipped by nextPlayableReplyLocked and is never retried
// here; held (AwaitExplicitSelection) replies are not drained. Any reply that
// arrived while the failed attempt owned the synth slot is queued with nothing
// else scheduled to start it, so advance to the next eligible reply.
func (s *Session) advanceAfterSpeechFailureLocked(ctx context.Context) {
	s.maybeTriggerDeferredCatchupLocked(ctx)
	// A cancelled context would fail the next synthesis immediately and
	// cascade speech_failed across the queue; leave replies queued instead.
	if ctx.Err() != nil {
		return
	}
	s.maybeStartNextPendingReplyLocked(ctx)
}

func (s *Session) maybeStartNextPendingReplyLocked(ctx context.Context) {
	if !s.canEmitAudioLocked() || s.autoReplyDeferredLocked() ||
		s.pendingReplyPlay != nil || s.activeReplyPlay != nil {
		return
	}
	if !s.returnCuePending && s.nextPlayableReplyLocked() == nil {
		return
	}
	if ag := s.autoPlaybackGate; ag != nil {
		preEpoch := s.epoch
		preFence := s.outputFence
		s.mu.Unlock()
		allowed := ag(ctx)
		s.mu.Lock()
		if !allowed || s.epoch != preEpoch || s.outputFence != preFence || !s.canEmitAudioLocked() || s.activePlayback != nil || s.activeSynthID != 0 ||
			s.pendingCardPlay != nil || s.activeCardPlay != nil ||
			s.pendingReplyPlay != nil || s.activeReplyPlay != nil {
			return
		}
	}
	if s.returnCuePending {
		s.returnCuePending = false
		_ = s.emitCueLocked(ctx, "return_catchup_cue")
	}
	for {
		if ctx.Err() != nil || !s.canEmitAudioLocked() || s.autoReplyDeferredLocked() ||
			s.pendingReplyPlay != nil || s.activeReplyPlay != nil {
			return
		}
		rec := s.nextPlayableReplyLocked()
		if rec == nil {
			return
		}
		res := &PendingReplyPlay{
			Epoch:     s.epoch,
			MessageID: rec.MessageID,
			CueRefID:  "queued_cue_" + rec.MessageID,
		}
		s.activeReplyPlay = res
		preEpoch := s.epoch
		preFence := s.outputFence
		preCancelSeq := s.cancelSeq
		allowed := s.accessAllowedWithUnlockLocked(ctx, rec.SenderAgentID)
		if s.activeReplyPlay != res || s.epoch != preEpoch || s.outputFence != preFence || s.cancelSeq != preCancelSeq {
			if s.activeReplyPlay == res {
				s.activeReplyPlay = nil
			}
			return
		}
		if ctx.Err() != nil {
			s.activeReplyPlay = nil
			return
		}
		if !allowed {
			s.activeReplyPlay = nil
			if !rec.Completed && !rec.Dismissed {
				rec.AwaitExplicitSelection = true
			}
			continue
		}
		if rec.Completed || rec.Dismissed || rec.AwaitExplicitSelection {
			s.activeReplyPlay = nil
			continue
		}
		if !s.canEmitAudioLocked() || s.autoReplyDeferredLocked() || s.pendingReplyPlay != nil {
			s.activeReplyPlay = nil
			return
		}
		s.playReplyWithCueLocked(ctx, rec, res.CueRefID, "", false)
		ownedAfter := s.activeReplyPlay == res
		if ownedAfter {
			s.activeReplyPlay = nil
		}
		if !ownedAfter || s.activePlayback != nil || s.epoch != preEpoch || s.outputFence != preFence || s.cancelSeq != preCancelSeq {
			return
		}
		if rec.PlaybackState == CardPlaybackSpeechFailed || rec.AwaitExplicitSelection || rec.Dismissed || rec.Completed {
			continue
		}
		return
	}
}

func (s *Session) nextPlayableReplyLocked() *ReplyRecord {
	for _, id := range s.pendingOrder {
		rec, ok := s.replies[id]
		if !ok || rec.Completed || rec.Dismissed || rec.AwaitExplicitSelection || rec.PlaybackState == CardPlaybackSpeechFailed {
			continue
		}
		return rec
	}
	return nil
}

var errPlaybackSuperseded = errors.New("playback superseded during speech synthesis")

// errPlaybackGateDenied is returned when the playback gate (for example a lost
// playback lease) refuses synthesis. It wraps errPlaybackSuperseded so existing
// callers keep treating it as a skipped playback; callers that must tell the
// user speech is unavailable can match it first.
var errPlaybackGateDenied = fmt.Errorf("%w: playback gate denied", errPlaybackSuperseded)

func (s *Session) startPlaybackLocked(ctx context.Context, kind PlaybackKind, messageIDs []string, refID string, text string, frameCount int) error {
	return s.startPlaybackWithCorrelationLocked(ctx, kind, messageIDs, refID, text, frameCount, captionCorrelation{})
}

func (s *Session) startPlaybackWithCorrelationLocked(ctx context.Context, kind PlaybackKind, messageIDs []string, refID string, text string, frameCount int, corr captionCorrelation) error {
	return s.startPlaybackWithDebugLocked(ctx, kind, messageIDs, refID, text, frameCount, corr, debugPlaybackMeta{})
}

func (s *Session) startPlaybackWithDebugLocked(ctx context.Context, kind PlaybackKind, messageIDs []string, refID string, text string, frameCount int, corr captionCorrelation, meta debugPlaybackMeta) error {
	if !s.canEmitAudioLocked() {
		return errors.New("session not eligible for audio output")
	}
	meta.captureGen = s.debugGenerationLocked() // bound at operation start, before synthesis
	if s.activePlayback != nil {
		return fmt.Errorf("active playback %s (generation %d) must be stopped before starting new playback", s.activePlayback.PlaybackID, s.activePlayback.Generation)
	}
	if SynthesisPurposeFromContext(ctx) == SynthesisPurposeUnspecified {
		switch kind {
		case PlaybackKindReply:
			ctx = WithSynthesisPurpose(ctx, SynthesisPurposeDelayedReply)
		case PlaybackKindCue:
			ctx = WithSynthesisPurpose(ctx, SynthesisPurposeCue)
		case PlaybackKindCatchupOffer, PlaybackKindRemainderOffer:
			ctx = WithSynthesisPurpose(ctx, SynthesisPurposeOffer)
		case PlaybackKindClarification:
			ctx = WithSynthesisPurpose(ctx, SynthesisPurposeClarification)
		case PlaybackKindReceipt:
			ctx = WithSynthesisPurpose(ctx, SynthesisPurposeReceipt)
		}
	}
	if s.provider == nil {
		return errors.New("voice provider is not configured")
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("playback caption text is required")
	}
	frames, transcript, _, err := s.synthesizeVerifiedLocked(ctx, refID, text, frameCount, false)
	if err != nil {
		return err
	}
	if err := s.beginPlaybackWithFramesLocked(kind, messageIDs, text, frames, corr); err != nil {
		return err
	}
	s.recordDebugPlaybackStartedLocked(kind, messageIDs, text, transcript, corr, meta)
	return nil
}

func (s *Session) beginPlaybackWithFramesLocked(kind PlaybackKind, messageIDs []string, text string, frames [][]byte, corr captionCorrelation) error {
	return s.beginPlaybackWithFramesWithAttemptLocked(kind, messageIDs, text, frames, corr, "")
}

func (s *Session) beginPlaybackWithFramesWithAttemptLocked(kind PlaybackKind, messageIDs []string, text string, frames [][]byte, corr captionCorrelation, attemptID string) error {
	return s.beginPlaybackWithFramesFullLocked(kind, messageIDs, text, frames, corr, attemptID, false)
}

func (s *Session) beginPlaybackWithFramesFullLocked(kind PlaybackKind, messageIDs []string, text string, frames [][]byte, corr captionCorrelation, attemptID string, automatic bool) error {
	if s.playbackStartCheck != nil {
		if err := s.playbackStartCheck(kind, messageIDs); err != nil {
			return err
		}
	}
	// A new stream cuts off any long cue's remaining tail.
	s.cancelPendingCuesLocked("superseded by new playback")

	s.generation++
	s.nextStreamID++
	s.nextPlaybackID++
	pbID := fmt.Sprintf("pb_%04d", s.nextPlaybackID)

	pb := &activePlaybackState{
		PlaybackID:   pbID,
		StreamID:     s.nextStreamID,
		Epoch:        s.epoch,
		Generation:   s.generation,
		AttemptID:    attemptID,
		Kind:         kind,
		Automatic:    automatic,
		MessageIDs:   slices.Clone(messageIDs),
		Frames:       frames,
		StartSeq:     0,
		LastSentSeq:  -1,
		LastAckedSeq: -1,
		CaptionText:  text,
	}
	s.spokenBeginReadbackPlaybackLocked(pb)

	startMsg := PlaybackStartMessage{
		V:           ProtocolVersion,
		Type:        TypePlaybackStart,
		Epoch:       s.epoch,
		PlaybackID:  pb.PlaybackID,
		StreamID:    pb.StreamID,
		Generation:  pb.Generation,
		MessageIDs:  slices.Clone(pb.MessageIDs),
		Kind:        pb.Kind,
		Audio:       s.audioFormat,
		TotalFrames: len(pb.Frames),
		StartSeq:    0,
	}
	if s.playRetryV1 && attemptID != "" {
		startMsg.AttemptID = attemptID
	}
	if s.replyRendererV1 && kind == PlaybackKindReply {
		startMsg.Rendition = corr.Rendition
	}
	if s.extSubprotocol && kind == PlaybackKindReply && !automatic {
		startMsg.UserInitiated = true
	}
	if err := s.emitMessageLocked(startMsg); err != nil {
		return err
	}

	s.nextCaptionSeq++
	captionMsg := CaptionUpdateMessage{
		V:          ProtocolVersion,
		Type:       TypeCaptionUpdate,
		Epoch:      s.epoch,
		Speaker:    CaptionSpeakerAssistant,
		SpanID:     fmt.Sprintf("cap_%04d", s.nextCaptionSeq),
		Seq:        s.nextCaptionSeq,
		Text:       text,
		Final:      true,
		PlaybackID: pb.PlaybackID,
		Generation: pb.Generation,
	}
	if s.feedCorrelation {
		captionMsg.RequestID = corr.RequestID
		captionMsg.UtteranceID = corr.UtteranceID
	}
	if s.offerStatusV1 && (kind == PlaybackKindCatchupOffer || kind == PlaybackKindRemainderOffer) {
		captionMsg.OfferKind = kind
		captionMsg.MessageIDs = slices.Clone(pb.MessageIDs)
	}
	if s.directAnswers && corr.OutcomeKind != DirectOutcomeNone {
		captionMsg.OutcomeKind = corr.OutcomeKind
	}
	if s.replyRendererV1 && kind == PlaybackKindReply {
		captionMsg.Rendition = corr.Rendition
	}
	if s.playRetryV1 && kind == PlaybackKindReply && attemptID != "" {
		captionMsg.AttemptID = attemptID
	}
	if err := s.emitMessageLocked(captionMsg); err != nil {
		return err
	}
	pb.CaptionSpanID = captionMsg.SpanID
	pb.CaptionCorr = corr
	if !corr.SkipVisibleRecord && (kind == PlaybackKindReceipt || kind == PlaybackKindClarification) {
		s.recordVisibleAnswerLocked(corr.UtteranceID, captionMsg.SpanID, pb.PlaybackID, text, visibleAnswerKindForPlayback(kind, corr))
	}

	pb.StartedAt = s.clock()
	s.activePlayback = pb
	s.resetPlaybackFrameCountersLocked(pb)
	s.pumpPlaybackFramesLocked()
	return nil
}

func (s *Session) resumePlaybackLocked(prev *activePlaybackState, resumeFromSeq int64) error {
	if !s.canEmitAudioLocked() {
		return errors.New("session not eligible for audio output")
	}
	if s.activePlayback != nil {
		return fmt.Errorf("active playback %s (generation %d) must be stopped before resuming", s.activePlayback.PlaybackID, s.activePlayback.Generation)
	}
	if prev == nil || resumeFromSeq < 0 || int(resumeFromSeq) >= len(prev.Frames) {
		return errors.New("invalid resume cursor")
	}

	s.generation++
	s.nextStreamID++
	pb := &activePlaybackState{
		PlaybackID:    prev.PlaybackID,
		StreamID:      s.nextStreamID,
		Epoch:         s.epoch,
		Generation:    s.generation,
		AttemptID:     prev.AttemptID,
		Kind:          prev.Kind,
		MessageIDs:    slices.Clone(prev.MessageIDs),
		Frames:        prev.Frames,
		StartSeq:      resumeFromSeq,
		LastSentSeq:   resumeFromSeq - 1,
		LastAckedSeq:  resumeFromSeq - 1,
		CaptionText:   prev.CaptionText,
		CaptionSpanID: prev.CaptionSpanID,
		CaptionCorr:   prev.CaptionCorr,
		StartedAt:     s.clock(),
	}

	if err := s.emitMessageLocked(PlaybackStartMessage{
		V:           ProtocolVersion,
		Type:        TypePlaybackStart,
		Epoch:       s.epoch,
		PlaybackID:  pb.PlaybackID,
		StreamID:    pb.StreamID,
		Generation:  pb.Generation,
		MessageIDs:  slices.Clone(pb.MessageIDs),
		Kind:        pb.Kind,
		Audio:       s.audioFormat,
		TotalFrames: len(pb.Frames),
		StartSeq:    resumeFromSeq,
	}); err != nil {
		return err
	}

	s.activePlayback = pb
	s.resetPlaybackFrameCountersLocked(pb)
	s.pumpPlaybackFramesLocked()
	return nil
}

// PlaybackFrameCounters returns a point-in-time, content-free snapshot of the
// Hub-side queued wire PCM16 playback frame counters for the active or most
// recent non-cue playback attempt. Neither count proves delivery or audibility.
func (s *Session) PlaybackFrameCounters() PlaybackFrameCounters {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.playbackFrameCounters.counts
}

// resetPlaybackFrameCountersLocked resets the Hub-side PCM frame counters for
// an accepted non-cue playback start or resume. Cue playbacks neither clear
// nor bind the counters. Caller holds s.mu.
func (s *Session) resetPlaybackFrameCountersLocked(pb *activePlaybackState) {
	if pb == nil || pb.Kind == PlaybackKindCue {
		return
	}
	s.playbackFrameCounters = playbackFrameCounterState{
		attemptPlaybackID: pb.PlaybackID,
		attemptGeneration: pb.Generation,
	}
}

// recordPlaybackFrameQueuedLocked accounts for a single wire PCM16 playback
// frame after emitFrameLocked has successfully queued it on the Hub.
//
// Invariants enforced:
//   - Cue streams (PlaybackKindCue or FrameFlagCue) never increment or clear.
//   - Only frames matching the exact active non-cue attempt and generation are
//     counted (stale and future generations are excluded).
//   - Each sequence >= pb.StartSeq is counted at most once (duplicates ignored).
//   - Empty (0-byte) and 1-byte payloads are excluded without altering wire
//     sequencing or playback.ack behavior.
//   - Nonzero requires at least one complete non-zero little-endian PCM16
//     sample (trailing odd byte ignored).
//
// Caller holds s.mu.
func (s *Session) recordPlaybackFrameQueuedLocked(pb *activePlaybackState, frame AudioFrame) {
	if pb == nil || pb.Kind == PlaybackKindCue || frame.Flags&FrameFlagCue != 0 {
		return
	}
	if frame.Kind != FrameKindPlayback {
		return
	}
	if s.activePlayback != pb || frame.Generation != pb.Generation {
		return
	}
	st := &s.playbackFrameCounters
	if st.attemptPlaybackID != pb.PlaybackID || st.attemptGeneration != pb.Generation {
		return
	}
	if pb.StartSeq < 0 || frame.Sequence < uint64(pb.StartSeq) {
		return
	}
	if st.hasCounted && frame.Sequence <= st.lastCountedSeq {
		return
	}
	st.hasCounted = true
	st.lastCountedSeq = frame.Sequence
	if len(frame.Payload) < 2 {
		return
	}
	st.counts.EmittedPCMFrames++
	if pcm16HasNonzeroSample(frame.Payload) {
		st.counts.EmittedNonzeroPCMFrames++
	}
}

// pcm16HasNonzeroSample reports whether payload contains at least one complete
// 16-bit PCM sample with a non-zero value. Any trailing odd byte is ignored.
func pcm16HasNonzeroSample(payload []byte) bool {
	n := len(payload) &^ 1
	for i := 0; i < n; i += 2 {
		if payload[i] != 0 || payload[i+1] != 0 {
			return true
		}
	}
	return false
}

// pumpPlaybackFramesLocked emits outbound binary audio frames up to the bounded
// credit pacing window (default 12 frames ahead of LastAckedSeq).
func (s *Session) pumpPlaybackFramesLocked() {
	pb := s.activePlayback
	if pb == nil || !s.canEmitAudioLocked() {
		return
	}
	if recallRefillHeldLocked(pb) {
		// Cited sources are being re-authorized: credit waits for a
		// completed affirmative result.
		return
	}
	if pb.Kind != PlaybackKindCue &&
		(s.playbackFrameCounters.attemptPlaybackID != pb.PlaybackID ||
			s.playbackFrameCounters.attemptGeneration != pb.Generation) {
		s.resetPlaybackFrameCountersLocked(pb)
	}

	maxAllowedSeq := pb.LastAckedSeq + int64(s.creditWindowFrames)
	lastFrameIdx := int64(len(pb.Frames) - 1)
	if maxAllowedSeq > lastFrameIdx {
		maxAllowedSeq = lastFrameIdx
	}

	for pb.LastSentSeq < maxAllowedSeq {
		nextSeq := pb.LastSentSeq + 1
		var flags FrameFlags
		if nextSeq == lastFrameIdx {
			flags |= FrameFlagEndOfStream
		}
		frame := AudioFrame{
			Version:    ProtocolVersion,
			Kind:       FrameKindPlayback,
			Flags:      flags,
			StreamID:   pb.StreamID,
			Epoch:      s.epoch,
			Generation: pb.Generation,
			Sequence:   uint64(nextSeq),
			Payload:    pb.Frames[nextSeq],
		}
		if err := s.emitFrameLocked(frame); err != nil {
			s.emitSpeechFailedErrorLocked("failed to encode audio frame", "playback_start_failed")
			return
		}
		s.recordPlaybackFrameQueuedLocked(pb, frame)
		pb.LastSentSeq = nextSeq
		s.spokenNoteAudioEmittedLocked(pb, int(nextSeq))
		s.spokenNoteFrameEmittedLocked(pb, int(nextSeq), lastFrameIdx == nextSeq)
		if !pb.FirstAudioLog {
			pb.FirstAudioLog = true
			s.recordTimelineLocked(TimelineFirstPlayableAudio, pb.Generation, firstID(pb.MessageIDs), pb.PlaybackID, fmt.Sprintf("seq=%d", nextSeq))
		}
	}

	// Emit playback.end(generated) once all frames have been transmitted.
	// Strict invariant: this does NOT mark the reply completed!
	if pb.LastSentSeq == lastFrameIdx && !pb.GeneratedSent {
		pb.GeneratedSent = true
		pb.GeneratedSentAt = s.clock()
		_ = s.emitMessageLocked(PlaybackEndMessage{
			V:           ProtocolVersion,
			Type:        TypePlaybackEnd,
			Epoch:       s.epoch,
			PlaybackID:  pb.PlaybackID,
			Generation:  pb.Generation,
			Reason:      PlaybackEndGenerated,
			LastSentSeq: pb.LastSentSeq,
		})
	}
}

func (s *Session) emitReplyCardLocked(rec *ReplyRecord) {
	s.emitReplyCardWithAttemptLocked(rec, "")
}

func (s *Session) emitReplyCardWithAttemptLocked(rec *ReplyRecord, attemptID string) {
	var replyTo string
	if s.feedCorrelation {
		replyTo = rec.ReplyToMessageID
	}
	var speechFailedReason string
	if s.diagV1 && rec.PlaybackState == CardPlaybackSpeechFailed {
		speechFailedReason = rec.SpeechFailedReason
	}
	var recapOutcome string
	if s.catchupRecapV1 {
		recapOutcome = rec.RecapOutcome
	}
	msg := ReplyCardMessage{
		V:                  ProtocolVersion,
		Type:               TypeReplyCard,
		Epoch:              s.epoch,
		MessageID:          rec.MessageID,
		ReplyToMessageID:   replyTo,
		Sender:             rec.Sender,
		Project:            rec.Project,
		Summary:            rec.Summary,
		Link:               rec.Link,
		ArrivalSeq:         rec.ArrivalSeq,
		PlaybackState:      rec.PlaybackState,
		HasRemainder:       rec.HasRemainder,
		SpeechFailedReason: speechFailedReason,
		RecapOutcome:       recapOutcome,
	}
	if s.continuity {
		msg.ReplayOffered = rec.ReplayOffered
		msg.PriorAttempt = rec.PriorAttempt
	}
	if s.feedCorrelation && s.replyStateV1 {
		msg.Revision = rec.Revision
		msg.CreatedRevision = rec.CreatedRevision
	}
	if s.playRetryV1 && attemptID != "" {
		msg.AttemptID = attemptID
	}
	if s.replyRendererV1 {
		msg.HasSummary = rec.CachedSummary != ""
		msg.ActiveRendition = rec.ActiveRendition
	}
	_ = s.emitMessageLocked(msg)
	s.recordTimelineLocked(TimelineCardEmitted, s.generation, rec.MessageID, "", string(rec.PlaybackState))
}

func (s *Session) emitPendingCardsLocked() {
	for _, id := range s.pendingOrder {
		if rec, ok := s.replies[id]; ok && !rec.Completed && !rec.Dismissed {
			s.emitReplyCardLocked(rec)
		}
	}
}

// ReceiptFallbackCaption is the fixed, Hub-authored caption shown when an
// accepted receipt cannot be spoken. It never contains provider text.
const ReceiptFallbackCaption = "Message sent."

// emitAudioUnavailableStatusLocked shows the display-only "Audio unavailable."
// status once, as its own final span with no playback ID. It is never
// synthesized, recorded as a visible answer or spoken text, or acknowledged.
func (s *Session) emitAudioUnavailableStatusLocked(reqID, utteranceID string) {
	s.emitTextReceiptWithOptionsLocked(reqID, utteranceID, AudioUnavailableText, DirectOutcomeNone, VisibleAnswerReceipt, true)
}

// receiptPlaybackKind is the playback kind a receipt outcome would use.
func receiptPlaybackKind(outcome ToolOutcome) PlaybackKind {
	if outcome == ToolOutcomeAmbiguous {
		return PlaybackKindClarification
	}
	return PlaybackKindReceipt
}

// finishReceiptProviderFailureLocked handles a provider failure after a
// receipt exists: the canonical caption for the committed outcome plus the
// status when eligible, never a retry or a generic session.error. handled is
// false only for an outcome with no canonical caption, which keeps the generic
// error path. When handled, s.mu is released.
func (s *Session) finishReceiptProviderFailureLocked(ctx context.Context, turnID uint64, outcome ToolOutcome, kind PlaybackKind, reqID, utteranceID string, stage ErrorStage, cause error) (bool, error) {
	if outcome == ToolOutcomeAccepted {
		return true, s.finishReceiptFallbackLocked(ctx, turnID, reqID, utteranceID, stage, cause)
	}
	if text, ok := nonAcceptedReceiptFallback(outcome); ok {
		return true, s.finishNonAcceptedReceiptFallbackLocked(ctx, turnID, kind, reqID, utteranceID, text, stage, cause)
	}
	return false, nil
}

// receiptSpeechEligibleLocked reports whether a receipt whose speech failed
// was otherwise eligible to speak. It is stricter than canEmitAudioLocked: it
// also requires that no later turn is queued and no playback is active, so
// the status is only shown when the selected provider was really expected to
// speak. A deliberately silent turn (away, muted, user speaking, another turn
// queued) shows the outcome without the status.
func (s *Session) receiptSpeechEligibleLocked() bool {
	return s.speechAllowedForTurnLocked() && s.activePlayback == nil
}

// emitReceiptCaptionLocked shows a receipt outcome as a single final caption
// and, when speech was eligible, the display-only status once.
func (s *Session) emitReceiptCaptionLocked(ctx context.Context, turnID uint64, reqID, utteranceID, text string, kind VisibleAnswerKind, eligible bool) {
	s.nextCaptionSeq++
	captionMsg := CaptionUpdateMessage{
		V:       ProtocolVersion,
		Type:    TypeCaptionUpdate,
		Epoch:   s.epoch,
		Speaker: CaptionSpeakerAssistant,
		SpanID:  fmt.Sprintf("cap_%04d", s.nextCaptionSeq),
		Seq:     s.nextCaptionSeq,
		Text:    text,
		Final:   true,
	}
	if s.feedCorrelation {
		captionMsg.RequestID = reqID
		captionMsg.UtteranceID = utteranceID
	}
	if err := s.emitMessageLocked(captionMsg); err == nil {
		s.recordVisibleAnswerLocked(utteranceID, captionMsg.SpanID, "", text, kind)
	}
	if eligible {
		s.emitAudioUnavailableStatusLocked(reqID, utteranceID)
		// No receipt playback will complete to advance the queue, so let any
		// replies that arrived during the turn play now.
		s.drainQueuedRepliesAfterTextReceiptLocked(ctx, turnID)
	}
}

// drainQueuedRepliesAfterTextReceiptLocked starts queued replies after a
// receipt that was shown as text because its speech failed. Clear both
// inFlightTurnID and inFlightCancel only for the finishing turnID (matching
// normal turn completion) so a newer turn is never disturbed and idle timeout
// never sees a stale inFlightCancel; deferred cancelTurn() still runs on turn
// unwind, and any subsequent queued human turn in turnQueue still defers
// automatic speech.
func (s *Session) drainQueuedRepliesAfterTextReceiptLocked(ctx context.Context, turnID uint64) {
	if turnID != 0 && s.inFlightTurnID == turnID {
		s.inFlightTurnID = 0
		s.inFlightCancel = nil
	}
	if s.canEmitAudioLocked() && s.activePlayback == nil && s.activeSynthID == 0 {
		s.drainOrOfferCatchupLocked(ctx)
	}
}

// finishReceiptFallbackLocked recovers an accepted receipt whose provider
// spoken confirmation is unavailable. Only the selected provider ever speaks a
// receipt: this shows the truthful accepted caption and, when speech was
// eligible, the display-only "Audio unavailable." status once. It never emits
// audio, a cue, a provider_error frame, a provider call, or a dispatch retry.
// Only verified accepted receipts reach this path. The returned error is
// marked Handled so the Hub can still log the sanitized trigger. s.mu is held
// on entry and released before return.
func (s *Session) finishReceiptFallbackLocked(ctx context.Context, turnID uint64, reqID, utteranceID string, stage ErrorStage, cause error) error {
	if s.inFlightReceiptRequest == reqID {
		s.inFlightReceiptRequest = ""
	}
	s.emitReceiptCaptionLocked(ctx, turnID, reqID, utteranceID, ReceiptFallbackCaption, VisibleAnswerReceipt, s.receiptSpeechEligibleLocked())
	s.mu.Unlock()
	return &ProviderStageError{Stage: stage, Err: cause, Handled: true}
}

// finishNonAcceptedReceiptFallbackLocked recovers a denied, ambiguous, or
// unknown receipt whose provider speech was suppressed by the receipt
// invariant or could not be synthesized. It shows the canonical caption for
// the actual outcome and, when speech was eligible, the display-only "Audio
// unavailable." status once. It never emits audio, a session.error frame,
// provider call, or dispatch retry. The returned error is marked Handled so
// the Hub still logs the sanitized diagnostic. s.mu is held on entry and
// released before return.
func (s *Session) finishNonAcceptedReceiptFallbackLocked(ctx context.Context, turnID uint64, kind PlaybackKind, reqID, utteranceID, text string, stage ErrorStage, cause error) error {
	if s.inFlightReceiptRequest == reqID {
		s.inFlightReceiptRequest = ""
	}
	corr := captionCorrelation{RequestID: reqID, UtteranceID: utteranceID}
	s.emitReceiptCaptionLocked(ctx, turnID, reqID, utteranceID, text, visibleAnswerKindForPlayback(kind, corr), s.receiptSpeechEligibleLocked())
	s.mu.Unlock()
	return &ProviderStageError{Stage: stage, Err: cause, Handled: true}
}

// resolveDirectOutcome validates and normalizes a ProviderPlan's structured
// Direct outcome (or legacy DirectReply) at the Session boundary.
//
// Zero model prose passes through on clarifications: candidate-backed
// clarifications (len(Candidates) >= 2) always render Hub-authored
// CanonicalClarificationText, and all other direct text is validated through
// ValidateDirectAnswer (which Hub-renders canonical clarifications or degrades
// rejected text to the deterministic truthful limitation with zero dispatches).
func resolveDirectOutcome(plan ProviderPlan, transcript string, directory []DirectoryAgent) (DirectOutcome, bool) {
	out, ok, _ := resolveDirectOutcomeWithCatalog(plan, transcript, directory, nil)
	return out, ok
}

func resolveDirectOutcomeWithCatalog(plan ProviderPlan, transcript string, directory []DirectoryAgent, cat *catalog.Snapshot) (DirectOutcome, bool, bool) {
	if plan.Direct != nil {
		out := *plan.Direct
		text := strings.TrimSpace(out.Text)
		if out.Kind == DirectOutcomeClarification && len(out.Candidates) >= 2 {
			if authCands, ok := authorizeClarificationCandidates(out.Candidates, directory); ok {
				out.Candidates = authCands
				out.Text = CanonicalClarificationText(authCands)
				out.CitedAnswerID = ""
				return out, true, false
			}
			if isProjectCountQuery(transcript) {
				return DirectOutcome{Kind: DirectOutcomeLimitation, Text: ProjectCountUnavailableText}, true, true
			}
			return DirectOutcome{Kind: DirectOutcomeLimitation, Text: DirectLimitationText}, true, true
		}
		validated, ok := ValidateDirectAnswer(text, DirectAnswerCheckContext{
			Transcript: transcript,
			Directory:  directory,
			Catalog:    cat,
		})
		if ok && validated.Kind == DirectOutcomeAnswer {
			validated.CitedAnswerID = out.CitedAnswerID
		}
		return validated, true, !ok
	}
	if text := strings.TrimSpace(plan.DirectReply); text != "" {
		validated, ok := ValidateDirectAnswer(text, DirectAnswerCheckContext{
			Transcript: transcript,
			Directory:  directory,
			Catalog:    cat,
		})
		return validated, true, !ok
	}
	return DirectOutcome{}, false, false
}

func (s *Session) emitErrorLocked(code ErrorCode, message string, recoverable bool, requestID string) {
	s.emitErrorWithStageLocked(code, "", message, recoverable, requestID)
}

func (s *Session) emitSpeechFailedErrorLocked(message, speechFailedReason string) {
	if s.epoch == 0 {
		return
	}
	msg := SessionErrorMessage{
		V:           ProtocolVersion,
		Type:        TypeSessionError,
		Epoch:       s.epoch,
		Code:        ErrCodeSpeechFailed,
		Message:     message,
		Recoverable: true,
	}
	if s.diagV1 {
		msg.SpeechFailedReason = speechFailedReason
	}
	_ = s.emitMessageLocked(msg)
}

func (s *Session) emitErrorWithStageLocked(code ErrorCode, stage ErrorStage, message string, recoverable bool, requestID string) {
	if s.epoch == 0 {
		return
	}
	msg := SessionErrorMessage{
		V:           ProtocolVersion,
		Type:        TypeSessionError,
		Epoch:       s.epoch,
		Code:        code,
		Stage:       stage,
		Message:     message,
		Recoverable: recoverable,
		RequestID:   requestID,
	}
	// Stage errors of the running turn carry its utterance, only on sessions
	// that negotiated auto_turns, so the client can settle that turn.
	if s.autoTurns && stage != "" && s.runningRequestID != "" && (requestID == "" || requestID == s.runningRequestID) {
		msg.UtteranceID = s.runningUtteranceID
	}
	_ = s.emitMessageLocked(msg)
}

func (s *Session) emitMessageLocked(msg Message) error {
	// Validate every emitted message through the strict v1 codec so invalid wire
	// envelopes cannot escape the session engine without panicking.
	if _, err := MarshalMessage(msg); err != nil {
		return fmt.Errorf("invalid %s message: %w", msg.MessageType(), err)
	}
	s.outboundMessages = append(s.outboundMessages, msg)
	s.outboundOrder = append(s.outboundOrder, false)
	return nil
}

func (s *Session) emitFrameLocked(frame AudioFrame) error {
	if _, err := EncodeAudioFrame(frame); err != nil {
		return fmt.Errorf("invalid binary frame: %w", err)
	}
	s.outboundFrames = append(s.outboundFrames, frame)
	s.outboundOrder = append(s.outboundOrder, true)
	return nil
}

func (s *Session) recordTimelineLocked(kind TimelineEventKind, gen uint64, msgID, pbID, detail string) {
	now := s.clock()
	s.timeline = append(s.timeline, TimelineEvent{
		At:         now,
		OffsetMs:   now.Sub(s.startedAt).Milliseconds(),
		Kind:       kind,
		Epoch:      s.epoch,
		Generation: gen,
		MessageID:  msgID,
		PlaybackID: pbID,
		Detail:     detail,
	})
	if s.maxTimelineEvents > 0 && len(s.timeline) > s.maxTimelineEvents {
		drop := len(s.timeline) - s.maxTimelineEvents
		copy(s.timeline, s.timeline[drop:])
		s.timeline = s.timeline[:s.maxTimelineEvents]
	}
}

func (s *Session) pruneRetainedRepliesLocked() {
	if s.maxRetainedReplies <= 0 || len(s.replies) <= s.maxRetainedReplies {
		return
	}
	for len(s.replies) > s.maxRetainedReplies {
		var oldestID string
		var oldestSeq uint64
		for id, rec := range s.replies {
			if !rec.Completed && !rec.Dismissed {
				continue
			}
			if oldestID == "" || rec.ArrivalSeq < oldestSeq {
				oldestID = id
				oldestSeq = rec.ArrivalSeq
			}
		}
		if oldestID == "" {
			break
		}
		delete(s.replies, oldestID)
	}
}

func (s *Session) pendingCountLocked() int {
	n := 0
	for _, id := range s.pendingOrder {
		if rec, ok := s.replies[id]; ok && !rec.Completed && !rec.Dismissed {
			n++
		}
	}
	return n
}

func (s *Session) removePendingLocked(messageID string) {
	s.pendingOrder = slices.DeleteFunc(s.pendingOrder, func(id string) bool {
		return id == messageID
	})
}

func (s *Session) markPendingAwaitSelectionLocked() {
	for _, id := range s.pendingOrder {
		if rec, ok := s.replies[id]; ok && !rec.Completed && !rec.Dismissed {
			rec.AwaitExplicitSelection = true
		}
	}
}

// handleReturnIfPendingLocked is the single shared return-from-away/offline
// transition used by HandleHello, HandleActivityUpdate, and HandleInputEnd.
// It consumes returnedWithPending at most once (preventing duplicate cues on
// repeated activity updates), keeps backlog items held until explicit choice,
// optionally re-emits pending cards, chimes once when safe (deferring via
// returnCuePending if output is busy), and arms catchupAfterNextTurn so the
// user's request goes first.
func (s *Session) handleReturnIfPendingLocked(ctx context.Context, reemitCards bool) bool {
	if !s.canEmitAudioLocked() || !s.returnedWithPending || s.pendingCountLocked() == 0 {
		return false
	}
	s.markPendingAwaitSelectionLocked()
	s.returnedWithPending = false
	s.catchupAfterNextTurn = true
	if reemitCards {
		s.emitPendingCardsLocked()
	}
	if s.activePlayback == nil {
		s.returnCuePending = false
		_ = s.emitCueLocked(ctx, "return_catchup_cue")
	} else {
		s.returnCuePending = true
	}
	return true
}

func firstID(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

// shapeForDiag returns a pointer to sh, or nil when the provider reported no
// transcript deltas.
func shapeForDiag(sh TranscriptShape) *TranscriptShape {
	if sh.Deltas == 0 {
		return nil
	}
	return &sh
}
