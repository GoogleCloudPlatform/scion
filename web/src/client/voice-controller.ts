/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

/**
 * App-shell singleton Voice Mode capture controller.
 *
 * Survives <scion-app> <-> <scion-chat-shell> <-> <scion-profile-shell> <->
 * #terminal-workspace DOM teardown so active toggle-talk turns, pending reply
 * cards, dispatch receipts, captions, and active playback persist across views,
 * while immediately releasing all MediaStreamTracks on every stop/cancel/
 * mode-change/permission-loss/Hub-disable/account-teardown trigger.
 */

import { apiFetch } from './api.js';
import { ACCOUNT_TEARDOWN_EVENT } from '../utils/auth.js';
import {
  VoiceDiagnosticsStore,
  type DiagPlaybackKind,
  type VoiceDiagnosticsSnapshot,
} from './voice-diagnostics.js';
import { stateManager } from './state.js';
import {
  createVoiceMemory,
  isVoiceMemoryApiError,
  type VoiceMemoryEntry,
} from './voice-memory-api.js';
import {
  VOICE_CAPABILITIES_CHANGED_EVENT,
  VOICE_EXPERIMENT_CHANGED_EVENT,
  VOICE_PREFERENCES_CHANGED_EVENT,
  VOICE_REQUEST_MIC_OFF_EVENT,
  getEffectiveVoiceMode,
  getVoicePreferences,
  getVoiceTurnDetection,
  publishVoiceChromeSnapshot,
  type VoiceConnectionState,
  type VoiceExperimentChangedDetail,
  type VoiceMicState,
  type VoiceTurnPhase,
} from './voice-events.js';
import { loadVoiceHotwordEngine } from './voice-hotword-loader.js';
import {
  HOTWORD_NO_SPEECH_COPY,
  resolveHotwordPhraseState,
  type HotwordUiState,
} from './voice-hotword-phrases.js';
import type {
  HotwordDetection,
  HotwordDetector,
  HotwordDetectorFactory,
  HotwordLockManagerLike,
  HotwordRingBuffer,
  HotwordSensitivity,
  HotwordSuppressionGate,
  HotwordTabFence,
  PcmTo16kDownsampler,
} from './voice-hotword-engine.js';
import { voiceDebugTranscriptEnabled, voiceModeEnabled } from '../utils/feature-flags.js';
import { VoiceEndpointer, type EndpointerEvent } from './voice-endpointer.js';
import { getVoiceProactiveStore, type VoiceProactiveStore } from './voice-proactive.js';
import {
  AUDIO_UNLOCK_FAILED_COPY,
  hasValidManualPlayBinding,
  LEASE_CHANGED_STILL_OWNER_COPY,
  MANUAL_PLAY_UNLOCK_TIMEOUT_MS,
  manualPlayBindingsMatch,
  type ManualPlayOutputReadyResult,
  type VoiceManualPlayBinding,
} from './voice-manual-play.js';
import {
  UtteranceGate,
  VoiceOutbox,
  type GateSource,
  type OutboxOp,
} from './voice-utterance-gate.js';
import {
  registerVoiceTeardownHandler,
  type VoiceTeardownReason,
} from './voice-controller-loader.js';
import {
  BrowserVoiceAudioEngine,
  PLAYBACK_RESUME_TIMEOUT_MS,
  VoiceAudioError,
  VoicePlaybackFrameCounter,
  type VoiceAudioCaptureSession,
  type VoiceAudioEngine,
  type VoicePlaybackPcmFrameCounters,
  type VoicePlaybackRenderedMeta,
} from './voice-audio.js';
import {
  VoiceInputMeter,
  INPUT_METER_REFRESH_MS,
  smoothLevel,
  type VoiceInputDiagnostics,
  type VoiceInputMeterView,
} from './voice-input-meter.js';
import {
  VoiceWSClient,
  formatSessionErrorMessage,
  hasMatchingCommittedReceipt,
  type VoiceCloseInfo,
  type VoiceWSClientOptions,
} from './voice-ws-client.js';
import {
  VoiceContinuityStorage,
  type VoiceContinuityStorageOptions,
} from './voice-continuity-storage.js';
import {
  normalizeSourceRef,
  toSourceRefWire,
  type AckReplyResponse,
  AnswerSourceMessage,
  AudioFrame,
  BulkDismissRepliesRequest,
  BulkDismissRepliesResponse,
  CaptionUpdateMessage,
  ClearPlayedRepliesRequest,
  ClearPlayedRepliesResponse,
  CompletedReplyView,
  ContinuityStatusResponse,
  InputDisposition,
  InputEndReason,
  InputTrigger,
  ListInteractionsResponse,
  ListRepliesResponse,
  OfferKind,
  MemoryInvalidatedMessage,
  MemoryProposalMessage,
  MemoryStatusMessage,
  MemoryStatusState,
  PendingReplyParentView,
  PendingReplyView,
  PlaybackCursor,
  PlaybackEndMessage,
  PlaybackLeaseMessage,
  PlaybackStartMessage,
  ProactiveCardMessage,
  ProactiveDigestMessage,
  RecapStatus,
  RenditionKind,
  ReplyBatchMode,
  ReplyCardMessage,
  ReplyStateChangedKind,
  ReplyStateChangedMessage,
  ServerVoiceMessage,
  SessionHelpPayload,
  SessionReadyMessage,
  SilenceScope,
  ToolResultMessage,
  TurnCommittedMessage,
  UnresolvedIntentSummary,
  VoiceSessionCapability,
} from './voice-protocol.js';
import { FrameFlags, VOICE_WS_RECALL_SUBPROTOCOL } from './voice-protocol.js';
import {
  RECONNECT_PREFLIGHT_COPY,
  createReconnectPreflight,
  type ReconnectPreflight,
} from './voice-reconnect-preflight.js';
import {
  DebugTranscriptWire,
  debugReportingGateOpen,
  notifyDebugSessionLost,
  onDebugExplicitStart,
} from './voice-debug-transcript-wire.js';
import type {
  DebugPlaybackReason,
  DebugPlaybackStatusInput,
} from './voice-debug-transcript-contract.js';
import {
  buildVoiceFeed,
  splitVoiceReplyLists,
  type VoiceAnswerSourceRecord,
  type VoiceCaptionEntry,
  type VoiceCaptionMeta,
  type VoiceDispatchGroupItem,
  type VoiceFeedItem,
  type VoiceFeedLinkedQuestion,
  type VoiceFeedMemoryUsedEntry,
  type VoiceFeedReplyEntry,
  type VoiceReceiptRecord,
  type VoiceReceiptWarning,
  type VoiceReplyMeta,
  type VoiceStandaloneReplyItem,
  type VoiceStandaloneTurnItem,
} from './voice-feed.js';

export type {
  VoiceAnswerSourceRecord,
  VoiceCaptionEntry,
  VoiceDispatchGroupItem,
  VoiceFeedItem,
  VoiceFeedLinkedQuestion,
  VoiceFeedMemoryUsedEntry,
  VoiceFeedReplyEntry,
  VoiceReceiptWarning,
  VoiceStandaloneReplyItem,
  VoiceStandaloneTurnItem,
};

export interface VoiceMemoryStatusView {
  readonly state: MemoryStatusState;
  readonly memoryVersion: number;
  readonly loadedCount: number;
  readonly savedCount: number;
  readonly retrying: boolean;
}

export type VoiceMemoryProposalStatus =
  | 'pending'
  | 'saving'
  | 'saved'
  | 'canceled'
  | 'expired'
  | 'paused'
  | 'error';

export interface VoiceMemoryProposalView {
  readonly proposal: MemoryProposalMessage;
  readonly selectedScope: 'global' | 'project';
  readonly status: VoiceMemoryProposalStatus;
  readonly statusMessage?: string | undefined;
  readonly savedEntryId?: string | undefined;
  readonly limitCandidates?: readonly VoiceMemoryEntry[] | undefined;
}

export const VOICE_REPLY_STATE_CHANNEL = 'scion-voice-reply-state';

export interface VoiceBulkDismissScope {
  readonly actionId: string;
  readonly mode: ReplyBatchMode;
  readonly asOfRevision: number;
  readonly knownReplyIds: readonly string[];
  readonly knownMessageIds: readonly string[];
  readonly explicitReplyIds?: readonly string[];
}

export interface VoiceBulkDismissState {
  readonly inFlight: boolean;
  readonly statusMessage: string | null;
  readonly unconfirmedCount: number;
  readonly canRetry: boolean;
  readonly retryScope: VoiceBulkDismissScope | null;
}

export interface VoiceClearPlayedScope {
  readonly actionId: string;
  readonly mode: ReplyBatchMode;
  readonly asOfRevision: number;
  readonly knownReplyIds: readonly string[];
  readonly explicitReplyIds?: readonly string[];
}

export interface VoiceClearPlayedState {
  readonly inFlight: boolean;
  readonly statusMessage: string | null;
  readonly unconfirmedCount: number;
  readonly canRetry: boolean;
  readonly retryScope: VoiceClearPlayedScope | null;
}

export interface VoiceReplyListAnnouncement {
  readonly seq: number;
  readonly text: string;
}

interface ReplyStateBroadcastMessage {
  readonly sourceTabId: string;
  readonly delegateId?: string | null;
  readonly revision: number;
  readonly kind: ReplyStateChangedKind;
  readonly dismissedMessageIds?: readonly string[];
  readonly completedMessageIds?: readonly string[];
  readonly clearedPlayedMessageIds?: readonly string[];
}

const MAX_REPLY_BATCH_IDS = 200;

const EMPTY_BULK_DISMISS_STATE: VoiceBulkDismissState = {
  inFlight: false,
  statusMessage: null,
  unconfirmedCount: 0,
  canRetry: false,
  retryScope: null,
};

const EMPTY_CLEAR_PLAYED_STATE: VoiceClearPlayedState = {
  inFlight: false,
  statusMessage: null,
  unconfirmedCount: 0,
  canRetry: false,
  retryScope: null,
};
export type VoiceErrorKind =
  | 'permission_denied'
  | 'unsupported_hardware'
  | 'transport'
  | 'protocol';

export type CardPlayPhase =
  | 'idle'
  | 'preparing'
  | 'playing'
  | 'failed'
  | 'refused_capture'
  | 'refused_away'
  | 'refused_unavailable'
  | 'refused_forbidden'
  | 'disconnected'
  | 'interrupted';

export interface VoiceCardPlayState {
  readonly phase: CardPlayPhase;
  readonly attemptId: string | null;
  readonly attemptSeq: number;
  readonly failureCount: number;
  readonly message: string | null;
  readonly canRetry: boolean;
  /** Active or last requested rendition for this card ('summary' | 'full' | null). */
  readonly rendition: RenditionKind | null;
}

export interface VoiceCardPlayAnnouncement {
  readonly seq: number;
  readonly text: string;
  readonly phase?: CardPlayPhase;
}

export const CARD_PLAY_TIMEOUT_MS = 35_000;
/** Phase 2 post-generated drain grace above outstanding playable audio. */
export const PLAYBACK_WATCHDOG_DRAIN_GRACE_MS = 5_000;
/** Phase 1a pre-generated local buffer stall grace above buffered playable audio. */
export const PLAYBACK_WATCHDOG_LOCAL_GRACE_MS = 5_000;
/** Phase 1b pre-generated network stall grace when no unrendered frames are buffered. */
export const PLAYBACK_WATCHDOG_NET_GRACE_MS = 10_000;

interface PlaybackWatchdogScope {
  readonly sessionId: string | null;
  readonly epoch: number;
  readonly playbackId: string;
  readonly generation: number;
  readonly attemptToken: number;
  readonly attemptId: string | null;
}
export const CARD_PLAY_PREPARING_COPY = 'Preparing audio…';
export const CARD_PLAY_FAILED_COPY = 'Audio still unavailable. You can read the reply here.';
export const CARD_PLAY_DISCONNECTED_COPY = 'Voice disconnected. Reconnect to play this reply.';
export const CARD_PLAY_CAPTURE_ACTIVE_COPY = 'Finish speaking, then try again.';
export const CARD_PLAY_AWAY_COPY = 'Return to Live, then try again.';
export const CARD_PLAY_UNAVAILABLE_COPY = 'This reply is no longer available to play.';
/**
 * Truthful, content-free notice when the connected Hub did not grant
 * spoken_confirm_v1. Such a Hub may dispatch speech without readback, so the
 * browser never opens a send-capable input stream to it.
 */
export const SPOKEN_UNSUPPORTED_COPY =
  "This Hub can't confirm spoken sends with this app version. Live won't listen, and nothing was sent.";

/**
 * Text-only notice shown once per ready epoch when the Hub explicitly reports
 * that spoken sends cannot be verified for the provider. Never spoken.
 */
export const SPOKEN_SEND_UNAVAILABLE_COPY =
  'You can’t send messages by voice with this provider. Use Chat to send a message.';

export const CARD_PLAY_FORBIDDEN_COPY =
  'Audio unavailable for this reply. You can read the reply here.';

export interface VoiceErrorBanner {
  readonly kind: VoiceErrorKind;
  readonly message: string;
  readonly recoverable: boolean;
  readonly providerUnconfigured?: boolean;
}

export interface VoiceOfferNotice {
  readonly kind: OfferKind;
  readonly messageIds: readonly string[];
  readonly text: string;
  readonly audioSuppressed: boolean;
  readonly seq: number;
}

export interface VoiceCatchupRecap {
  readonly recapId: string;
  readonly messageIds: readonly string[];
  readonly text: string;
  readonly status: RecapStatus;
  readonly audioSuppressed: boolean;
  readonly epoch?: number;
  readonly playbackId?: string;
  readonly generation?: number;
}

/** Content-free measured playback buffering metrics; integers (or null when unobserved) only. */
export interface VoicePlaybackMetrics {
  /** Counted mid-speech gaps (same value as midSpeechUnderruns). */
  readonly gapCount: number;
  readonly gapTotalMs: number;
  readonly gapMaxMs: number;
  readonly negotiatedWindow: number;
  readonly ackBatchSize: number;
  /** Lowest worklet queue depth seen after a frame rendered mid-stream; null if none yet. */
  readonly minQueueDepthFrames: number | null;
  readonly workletQueueDrops: number;
  /** Content-free count of fully rendered wire PCM16 frames for the last non-cue attempt. */
  readonly renderedPcmFrames?: number | undefined;
  /** Content-free count of rendered wire PCM16 frames with >= 1 nonzero post-resample sample. */
  readonly renderedNonzeroPcmFrames?: number | undefined;
}

export interface VoiceControllerState {
  readonly micState: VoiceMicState;
  readonly connectionState: VoiceConnectionState;
  readonly localListening: boolean;
  readonly hotwordState: HotwordUiState;
  readonly hotwordArmed: boolean;
  readonly hotwordSensitivity: HotwordSensitivity;
  readonly hotwordNotice: string | null;
  readonly activeTrigger: InputTrigger | null;
  readonly sessionId: string | null;
  readonly epoch: number;
  readonly playbackActive: boolean;
  /** True only after actual audio output progress (first rendered playback frame accepted). */
  readonly playbackProgressActive?: boolean;
  /** Id of the stream currently playing, or null. Lets a caption show Playing only for its own stream. */
  readonly activePlaybackId?: string | null;
  /** Reply message_ids currently playing when playbackActive && activePlaybackKind === 'reply'. */
  readonly activeReplyPlaybackMessageIds?: readonly string[];
  /** Proactive update IDs currently playing when playbackActive && activePlaybackKind === 'proactive_update'. */
  readonly activeProactivePlaybackUpdateIds?: readonly string[];
  /** Latest spoken caption for each proactive Update, keyed strictly by source updateId (replays replace in place). */
  readonly proactiveUpdateCaptions?: Readonly<Record<string, VoiceCaptionEntry>>;
  /** Latest spoken caption for each proactive Digest offer, keyed strictly by digestId (replays replace in place). */
  readonly proactiveDigestCaptions?: Readonly<Record<string, VoiceCaptionEntry>>;
  readonly error: VoiceErrorBanner | null;
  /** True after a 4401 close until the next session.ready; Reconnect must check access first. */
  readonly reconnectNeedsAccessCheck: boolean;
  readonly replyCards: readonly ReplyCardMessage[];
  /** Pending-backlog hydration status: distinguishes loading / true empty / error. */
  readonly hydration: VoiceHydrationState;
  /** Bounded interaction-history hydration status (independent of pending replies). */
  readonly historyHydration: VoiceHydrationState;
  readonly receipts: readonly ToolResultMessage[];
  readonly captions: readonly VoiceCaptionEntry[];
  readonly receiptWarnings: Readonly<Record<string, VoiceReceiptWarning>>;
  readonly playbackMessageIds: Readonly<Record<string, readonly string[]>>;
  readonly catchupNotice: VoiceOfferNotice | null;
  readonly remainderNotices: Readonly<Record<string, VoiceOfferNotice>>;
  readonly catchupRecap: VoiceCatchupRecap | null;
  readonly visibilityRevision?: number;
  readonly feedItems: readonly VoiceFeedItem[];
  /** Pending replies (first individual playback not yet completed). */
  readonly pendingItems: readonly VoiceFeedReplyEntry[];
  /** Previously played replies (immutable persistent first completion). */
  readonly previouslyPlayedItems: readonly VoiceFeedReplyEntry[];
  /** Non-reply activity items (send warnings, non-accepted dispatches, standalone recall turns). */
  readonly activityItems: readonly VoiceFeedItem[];
  /** Authorized total pending count (includes offscreen/paginated pending items when known). */
  readonly pendingCount: number;
  /** False while initial pending count is loading or failed; UI avoids guessing a count. */
  readonly pendingCountKnown: boolean;
  /** Monotonic per-delegate reply state revision observed by this tab. */
  readonly maxSeenRevision: number;
  /** True when active playback is a replay-only stream (or pending count is 0 / unknown). */
  readonly activeReplayOnly: boolean;
  /** Message IDs currently awaiting HTTP dismissal ack. */
  readonly dismissingMessageIds: readonly string[];
  /** Per-card inline dismissal errors keyed by message_id. */
  readonly cardDismissErrors: Readonly<Record<string, string>>;
  /** Bulk "Silence & dismiss all pending" lifecycle and exact-scope retry state. */
  readonly bulkDismissState: VoiceBulkDismissState;
  /** Separate "Clear played" lifecycle and exact-scope retry state. */
  readonly clearPlayedState: VoiceClearPlayedState;
  /** Monotonic polite live-region announcement for silence, dismiss, and clear actions. */
  readonly replyListAnnouncement: VoiceReplyListAnnouncement | null;
  /** True when the recall subprotocol is negotiated on the live connection. */
  readonly recallNegotiated: boolean;
  /** True when the Hub echoed recall_focus_v1 in session.ready.capabilities on the live connection. */
  readonly recallFocusGranted: boolean;
  /** True when reply_renderer_v1 is negotiated on the live connection. */
  readonly replyRendererNegotiated: boolean;
  /** True when the Hub granted the direct_answers capability for the active session. */
  readonly directAnswersNegotiated?: boolean;
  readonly replyStateV1Granted: boolean;
  /** True when the Hub granted the help_catalog_v1 capability for the active session. */
  readonly helpCatalogGranted?: boolean;
  /** Hub-owned session capability disclosure for /voice "What can I ask?". */
  readonly sessionHelp?: SessionHelpPayload | null;
  /** Message id the user deliberately focused with "Discuss this" (never set by restore). */
  readonly focusedMessageId: string | null;
  /** Set when the Hub could not resolve the requested focus. */
  readonly focusNotice: string | null;
  /** Integer count of mid-speech playback underruns (no audio or content). */
  readonly midSpeechUnderruns: number;
  /** Content-free measured playback buffering metrics (integers only). */
  readonly playbackMetrics: VoicePlaybackMetrics;
  /** Browser-local input meter; null unless a capture is active. Never sent off-device. */
  readonly inputMeter: VoiceInputMeterView | null;
  /** Hands-free listening phase (`idle` outside automatic turn detection). */
  readonly turnPhase: VoiceTurnPhase;
  /** Committed turns that have not produced a receipt yet. */
  readonly pendingTurns: number;
  /** Why the microphone stopped on its own; null when the user stopped it or it is on. */
  readonly micOffReason: string | null;
  /** True while a long uninterrupted message approaches the recording limit. */
  readonly longMessageWarning: boolean;
  /** Per-card Play/Try again lifecycle state keyed by reply message_id. */
  readonly cardPlayStates: Readonly<Record<string, VoiceCardPlayState>>;
  /** Monotonic polite live-region trigger for card play progress and outcomes. */
  readonly cardPlayAnnouncement: VoiceCardPlayAnnouncement | null;
  /** Bounded, content-free diagnostics snapshot (tab memory only). */
  readonly diagnostics: VoiceDiagnosticsSnapshot;
  /**
   * True only when the Hub granted spoken_confirm_v1 for the current session.
   * Without it spoken sends are unavailable and capture is never started.
   */
  readonly spokenConfirmGranted: boolean;
  /** Content-free, truthful notice shown while spoken sends are unsupported by the Hub. */
  readonly spokenUnsupportedNotice: string | null;
  /** Inline notice when the Hub explicitly reports spoken sends cannot be verified; null otherwise. */
  readonly spokenSendUnavailableNotice: string | null;
  /** Personal memory session status (null when hub.voice_mode is inactive). */
  readonly memoryStatus: VoiceMemoryStatusView | null;
  /** Voice-initiated save preview cards (`memory.proposal`). */
  readonly memoryProposals: readonly VoiceMemoryProposalView[];
  /** Polite screen-reader announcement for memory actions. */
  readonly memoryAnnouncement: string;
  /** True only when the Hub granted the "continuity" capability for the current session. */
  readonly continuityGranted: boolean;
  /** True when continuity DB storage is unavailable (send & auto-playback paused). */
  readonly continuityDegraded: boolean;
  /** True when the tab's continuation token was verified by the Hub. */
  readonly continuationVerified: boolean;
  /** True when this tab owns automatic audio playback (defaults to true on legacy sessions). */
  readonly playbackOwner: boolean;
  /** True when another tab or device currently holds the active playback lease. */
  readonly playbackActiveElsewhere: boolean;
  /** Monotonic playback lease generation from the Hub (0 when unavailable). */
  readonly playbackLeaseGeneration: number;
  /** Polite screen-reader announcement for playback ownership changes. */
  readonly playbackLeaseAnnouncement: string;
  /** Unresolved or unconfirmed send intents tracked for continuity reconciliation. */
  readonly unresolvedIntents: readonly UnresolvedIntentSummary[];
  /** Reply message IDs interrupted mid-playback before ack that offer "Play again". */
  readonly replayOfferedReplyIds: readonly string[];
  /** True when an unconfirmed send exists within the 5-minute duplicate-send lookback. */
  readonly duplicateSendWarning: boolean;
}

export type VoiceHydrationState = 'idle' | 'loading' | 'ready' | 'error';

function createdAtMs(r: { createdAt?: string }): number {
  const ms = Date.parse(r.createdAt ?? '');
  return Number.isFinite(ms) ? ms : 0;
}

function formatCatchupNoticeText(count: number): string {
  return count === 1
    ? 'You have 1 reply waiting. Select a reply to play it.'
    : `You have ${count} replies waiting. Select a reply to play it.`;
}

const DEFAULT_REMAINDER_NOTICE_TEXT = 'Playback paused. Select Play to hear the reply again.';

export type VoiceControllerListener = (state: VoiceControllerState) => void;

export interface VoiceControllerOptions {
  readonly audioEngine?: VoiceAudioEngine;
  readonly wsOptions?: VoiceWSClientOptions;
  /** Whether hands-free turn detection may be requested; defaults to the experiment surface. */
  readonly autoTurnsEnabled?: () => boolean;
  /** Client safety timeout (ms) for an unsettled card play attempt; defaults to 35s. */
  readonly cardPlayTimeoutMs?: number;
  /** Whether personal voice memory capability may be requested; defaults to hub.voice_mode. */
  readonly memoryEnabled?: () => boolean;
  /** Optional injected continuity storage (primarily for unit tests). */
  readonly continuityStorage?: VoiceContinuityStorage;
  /** Optional options when constructing the default VoiceContinuityStorage. */
  readonly continuityStorageOptions?: VoiceContinuityStorageOptions;
  /** Optional injected hotword detector factory (used in offline tests & loopback shell). */
  readonly hotwordDetectorFactory?: HotwordDetectorFactory;
  /** Optional injected Web Locks provider (defaults to navigator.locks; null tests fail-closed). */
  readonly hotwordLocks?: HotwordLockManagerLike | null;
  /** Initial hotword sensitivity threshold profile; defaults to 'standard'. */
  readonly hotwordSensitivity?: HotwordSensitivity;
  /** Optional injected proactive store (primarily for multi-tab unit tests). */
  readonly proactiveStore?: VoiceProactiveStore;
  /** Optional content-free hotword trace callback (timing & sample counts only). */
  readonly onHotwordTrace?: (event: VoiceHotwordTraceEvent) => void;
}

/** Content-free trace event emitted for offline hotword timing & D-09 audits. */
export interface VoiceHotwordTraceEvent {
  readonly kind:
    | 'armed'
    | 'disarmed'
    | 'wake'
    | 'chime'
    | 'first_outbound'
    | 'turn_commit'
    | 'turn_discard'
    | 'suppressed'
    | 'frames_dropped';
  readonly atMs: number;
  /** Capture-aligned 16 kHz sample index normalized across detection windows. */
  readonly sampleIndex?: number | undefined;
  /** Capture-aligned source sample index on the single source sample clock (e.g. 24 kHz). */
  readonly sourceSampleIndex?: number | undefined;
  /** Raw detector-reported 16 kHz sample index (window-relative when detector resets). */
  readonly detectorSampleIndex?: number | undefined;
  /** Validated phrase-end boundary mapped onto the single source sample clock. */
  readonly phraseEndSourceSample?: number | undefined;
  /** Number of 16 kHz samples dropped during the current detection window. */
  readonly droppedSamples16k?: number | undefined;
  /** Source capture sample rate in Hz (e.g. 24000). */
  readonly sourceSampleRateHz?: number | undefined;
  /** Detector sample rate in Hz (16000). */
  readonly detectorSampleRateHz?: number | undefined;
  readonly phrase?: string | undefined;
  readonly reason?: string | undefined;
  readonly framesSent?: number | undefined;
}

export const CONTINUITY_RECONCILE_WINDOW_MS = 30_000;
export const CONTINUITY_DUPLICATE_WARNING_LOOKBACK_MS = 5 * 60_000;
export const CONTINUITY_CHECKING_COPY = 'Still checking delivery';
export const CONTINUITY_UNCONFIRMED_COPY =
  'Delivery unconfirmed. It may or may not have been sent. Check the conversation before sending again.';
export const CONTINUITY_DUPLICATE_WARNING_COPY =
  'A previous message may have already been sent. Check the conversation to avoid duplicates.';
export const CONTINUITY_STORAGE_UNAVAILABLE_COPY =
  'Voice continuity storage is temporarily unavailable. Sending messages and automatic audio playback are paused until storage recovers.';

/** Listening with no speech at all for this long turns the microphone off. */
const SILENT_LISTENING_LIMIT_MS = 5 * 60_000;
/** Recording of one uninterrupted message: warn, then stop unsent below the Hub cap. */
const LONG_MESSAGE_WARN_MS = 90_000;
const LONG_MESSAGE_STOP_MS = 110_000;
/** Longest the keepalive runs for pending turns once the mic is off. */
const PENDING_ONLY_HEARTBEAT_MAX_MS = 2 * LONG_MESSAGE_STOP_MS;
const DEFAULT_IDLE_TIMEOUT_MS = 300_000;
const MAX_UNSENT_IDS = 30;

const MIC_OFF_REASON_TEXT: Partial<Record<GateSource, string>> = {
  hidden: 'Microphone stopped because the tab was hidden. Select the microphone to listen again.',
  idle: 'Microphone turned off after 5 minutes of silence. Select the microphone to listen again.',
  too_long: 'Stopped: the message was too long, so nothing was sent.',
  transport_lost:
    'Microphone stopped because the voice connection was lost. Select the microphone to listen again.',
  backlog_overflow:
    'Microphone stopped because audio could not be sent fast enough. The last message was not sent.',
};

const IDLE_TIMEOUT_RECONNECT_TEXT =
  'Voice session timed out while idle. Select the microphone to reconnect.';
const MAX_CAPTIONS = 30;
const MAX_ANSWER_SOURCES = 30;
/** A read faster than this never shows "Checking the Hub". */
export const CHECKING_DEBOUNCE_MS = 300;
/** A pending ask with no receipt this long becomes unknown (disabled, never resent). */
export const FOCUS_UNAVAILABLE_NOTICE = "Couldn't use this reply.";
const MAX_RECEIPTS = 30;
const MAX_PLAYBACK_MESSAGE_IDS = 100;
/** Bounded local PCM ring buffer (~5s at 20ms/frame) during WS connect setup. */
const MAX_PRECONNECT_FRAMES = 250;
/** Input meter re-evaluation cadence (only notifies when the visible view changes). */

const READINESS_RENEWAL_INTERVAL_MS = 5000;

export class VoiceController {
  private readonly audioEngine: VoiceAudioEngine;
  private readonly wsClient: VoiceWSClient;
  private readonly listeners = new Set<VoiceControllerListener>();

  private micState: VoiceMicState = 'mic_off';
  private connectionState: VoiceConnectionState = 'disconnected';
  /** Incremented by explicit disconnect() so pending connect() attempts end silently. */
  private explicitDisconnectEpoch = 0;
  /** True after a 4401 close until session.ready; direct socket-opening gestures are refused. */
  private reconnectNeedsPreflight = false;
  /** True from the spent preflight permit until session.ready or close. */
  private reconnectHandshakeOpen = false;
  /** Cancels the in-flight reconnect preflight; non-null only while one is running. */
  private reconnectPreflightAbort: AbortController | null = null;
  private readonly reconnectPreflight: ReconnectPreflight = createReconnectPreflight();
  private localListening = false;
  private hotwordState: HotwordUiState = 'disarmed';
  private hotwordArmed = false;
  private hotwordNotice: string | null = null;
  private hotwordLocalReplayActive = false;
  private hotwordGeneration = 0;
  private hotwordSensitivity: HotwordSensitivity = 'standard';
  private hotwordDetectorFactory: HotwordDetectorFactory | null = null;
  private readonly hotwordLocks: HotwordLockManagerLike | null | undefined;
  private onHotwordTrace: ((event: VoiceHotwordTraceEvent) => void) | null = null;
  private hotwordDetector: HotwordDetector | null = null;
  private hotwordDownsampler: PcmTo16kDownsampler | null = null;
  private hotwordRingBuffer: HotwordRingBuffer | null = null;
  private hotwordSuppressionGate: HotwordSuppressionGate | null = null;
  private hotwordTabFence: HotwordTabFence | null = null;
  private hotwordEndpointer: VoiceEndpointer | null = null;
  private hotwordCaptureSamples = 0;
  /** Capture sample index when the current local detection window began (D-09 floor). */
  private hotwordWindowStartSample = 0;
  /** Total 16 kHz samples dropped by the detector in the current detection window. */
  private hotwordWindowDroppedSamples = 0;
  private hotwordPostWakeBuffer: Uint8Array[] = [];
  private hotwordRequestElapsedMs = 0;
  private hotwordSpeechSeen = false;
  private hotwordFramesSent = 0;
  private hotwordFirstOutboundLogged = false;
  private hotwordWasSuppressed = false;
  private hotwordProcessChain: Promise<void> = Promise.resolve();
  private activeTrigger: InputTrigger | null = null;
  private playbackActive = false;
  private error: VoiceErrorBanner | null = null;
  private errorIsTransientPlayback = false;

  private replyCards: ReplyCardMessage[] = [];
  private hydration: VoiceHydrationState = 'idle';
  private historyHydration: VoiceHydrationState = 'idle';
  /** Invalidates in-flight hydration on account change or experiment disable. */
  private hydrationToken = 0;
  private historyHydrationToken = 0;
  private providerHydrationToken = 0;
  private providerHydrationInFlight = false;
  /** Message ids completed or dismissed since the in-flight hydration began. */
  private settledDuringHydration = new Set<string>();
  /** Message ids explicitly dismissed during this session (never resurrected by late HTTP or WS). */
  private dismissedCardIds = new Set<string>();
  /** Message ids known to be completed (never regressed by late HTTP or WS). */
  private completedCardIds = new Set<string>();
  /** Message ids restored as read-only completed history (never sent to WS or counted as pending). */
  private hydratedHistoryReplyIds = new Set<string>();
  /** Message ids hidden from Voice history via Clear played (never resurrected by stale hydration). */
  private clearedPlayedMessageIds = new Set<string>();
  /** Monotonic per-delegate state revision observed via HTTP, WS, or BroadcastChannel. */
  private maxSeenRevision = 0;
  private delegateId: string | null = null;
  private pendingCountKnown = false;
  private offscreenPendingCount = 0;
  private hasHydratedOnce = false;
  private pendingHydrationStaleRetryRev = -1;
  private historyHydrationStaleRetryRev = -1;
  private replyIdByMessageId = new Map<string, string>();
  private messageIdByReplyId = new Map<string, string>();
  private dismissingMessageIds = new Set<string>();
  private cardDismissErrors: Record<string, string> = {};
  private bulkDismissState: VoiceBulkDismissState = EMPTY_BULK_DISMISS_STATE;
  private clearPlayedState: VoiceClearPlayedState = EMPTY_CLEAR_PLAYED_STATE;
  private replyListAnnouncement: VoiceReplyListAnnouncement | null = null;
  private nextReplyListAnnouncementSeq = 1;
  private actionIdCounter = 1;
  private readonly tabId =
    typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function'
      ? crypto.randomUUID()
      : `tab-${Date.now()}-${Math.random().toString(36).slice(2, 10)}`;
  private replyStateChannel: BroadcastChannel | null = null;
  private displayedCardIds = new Set<string>();
  private receipts: ToolResultMessage[] = [];
  // Committed utterances still awaiting a tool.result receipt (delivery unknown).
  private uncertainUtteranceIds: string[] = [];
  private newestCommittedUtteranceId: string | null = null;
  private lastTurnAccepted = false;
  private receiptRecords: VoiceReceiptRecord[] = [];
  private hydratedParents: Record<string, PendingReplyParentView> = {};
  private hydratedDispatches: PendingReplyParentView[] = [];
  private replyMeta: Record<string, VoiceReplyMeta> = {};
  private captionMeta: Record<string, VoiceCaptionMeta> = {};
  private playbackMessageIds: Record<string, readonly string[]> = {};
  private offerPlaybackMeta: Record<string, { kind: OfferKind; messageIds: readonly string[] }> =
    {};
  private playbackProactiveMeta: Record<
    string,
    {
      readonly kind: 'proactive_update' | 'proactive_digest';
      readonly targetId: string;
      readonly epoch: number;
      readonly generation: number;
      readonly rendition?: RenditionKind;
      readonly suppressed?: boolean;
    }
  > = {};
  private currentProactivePlaybackByTarget: Record<
    string,
    {
      readonly playbackId: string;
      readonly epoch: number;
      readonly generation: number;
    }
  > = {};
  /** Highest (epoch, generation) evicted from playbackProactiveMeta so late captions fail closed. */
  private evictedProactiveHighWatermark: {
    readonly epoch: number;
    readonly generation: number;
  } | null = null;
  private proactiveUpdateCaptions: Record<string, VoiceCaptionEntry> = {};
  private proactiveDigestCaptions: Record<string, VoiceCaptionEntry> = {};
  private catchupNotice: VoiceOfferNotice | null = null;
  private remainderNotices: Record<string, VoiceOfferNotice> = {};
  private offerNoticeSeq = 1;
  private receiptWarnings: Record<string, VoiceReceiptWarning> = {};
  private catchupRecap: VoiceCatchupRecap | null = null;
  /** Recap IDs locally dismissed, hidden, or invalidated so late captions cannot resurrect them. */
  private clearedRecapIds = new Set<string>();
  /** Recap IDs explicitly stopped so late playing/completed captions cannot regress or mark cards summarized. */
  private stoppedRecapIds = new Set<string>();
  /** Content-free `(epoch:recapId:playbackId:generation)` tuples already acknowledged via `recap.presented`. */
  private presentedRecapKeys = new Set<string>();
  /** Latest foreground visibility value already transmitted to the Hub on the active socket. */
  private lastSentVisible = false;
  /** Monotonic counter bumped after sending a foreground activity.update so mounted views re-check presentation. */
  private visibilityRevision = 0;
  private feedOrderCounter = 1;
  private captions: VoiceCaptionEntry[] = [];
  private answerSources: Record<string, VoiceAnswerSourceRecord> = {};
  private checkingTimers = new Map<string, ReturnType<typeof setTimeout>>();
  /** Utterance IDs whose in-flight checking lookups were superseded by user interruption. */
  private supersededLookupUtteranceIds = new Set<string>();
  private focusedMessageId: string | null = null;
  private focusNotice: string | null = null;

  // Capture tracking
  private captureToken = 0;
  private acquiringMic = false;
  private activeStream: MediaStream | null = null;
  private detachTrackEndedListeners: Array<() => void> = [];
  private activeCaptureSession: VoiceAudioCaptureSession | null = null;
  // Local-only input meter (observes the active track and converted frames; never gates sends).
  private readonly inputMeter = new VoiceInputMeter();
  private inputMeterView: VoiceInputMeterView | null = null;
  private inputMeterTimer: ReturnType<typeof setInterval> | null = null;
  private preConnectBuffer: Uint8Array[] = [];
  private activeUtteranceId: string | null = null;
  private activeInputStreamId = 0;
  private nextStreamId = 1;
  private nextUtteranceCounter = 1;
  private inputSequence = 0;
  private inputStartSent = false;

  // Hands-free turn detection (listening lifetime is separate from each utterance).
  private readonly autoTurnsEnabled: () => boolean;
  private readonly memoryEnabled: () => boolean;
  private autoListening = false;

  // Voice memory state (ptone/scion#12551)
  private memoryStatus: VoiceMemoryStatusView | null = null;
  private memoryProposals: VoiceMemoryProposalView[] = [];
  private memoryAnnouncement = '';
  private invalidatedMemoryEntryIds = new Set<string>();
  private autoSession = false;
  private endpointer: VoiceEndpointer | null = null;
  private lastUserHesitating = false;
  private proactiveCards: ProactiveCardMessage[] = [];
  private lastProactiveDigest: ProactiveDigestMessage | null = null;
  private gate: UtteranceGate | null = null;
  private outbox: VoiceOutbox | null = null;
  private heartbeatTimer: ReturnType<typeof setInterval> | null = null;
  private drainTimer: ReturnType<typeof setTimeout> | null = null;
  private silentListeningTimer: ReturnType<typeof setTimeout> | null = null;
  private idleTimeoutMs = DEFAULT_IDLE_TIMEOUT_MS;
  private micOffReason: string | null = null;
  private spokenUnsupportedNotice: string | null = null;
  private micOffNoticePending = false;
  private pendingOnlySince: number | null = null;
  private longMessageWarning = false;
  private segmentWallStartMs = 0;
  private lastTurnPhase: VoiceTurnPhase = 'idle';
  private awayWhileHidden = false;
  private unsentUtteranceIds: string[] = [];

  // Playback cursor tracking
  private lastReadySessionId: string | null = null;
  private sessionHelp: SessionHelpPayload | null = null;
  private activePlaybackId: string | null = null;
  /** Ready epoch under which the active playback started; never report it under another. */
  private activePlaybackEpoch = 0;
  /** Capture generation authorized when the active playback started; 0 when none was. */
  private activePlaybackCaptureGen = 0;
  /** WS-side debug transcript lease (ptone/scion#12597 S2b); fenced on any malformed frame. */
  private readonly debugWire = new DebugTranscriptWire();
  private readonly unsubscribeDebugExplicitStart = onDebugExplicitStart(() =>
    this.debugWire.markExplicitStart()
  );
  private activePlaybackGeneration = 0;
  private lastAckedSeq = -1;
  private committedSeq = -1;
  private bufferedSeq = -1;
  private playbackEndReceived = false;
  private playbackLastSentSeq = -1;
  private completedPlaybackIds: string[] = [];
  private supersededPlaybackIds: string[] = [];

  private globalListenersAttached = false;
  private midSpeechUnderruns = 0;
  private gapTotalMs = 0;
  private gapMaxMs = 0;
  // True while a counted mid-speech underrun is waiting for audio to resume.
  private openGapCounted = false;
  private minQueueDepthFrames: number | null = null;
  private workletQueueDrops = 0;
  private playbackAttemptToken = 0;
  private settledPlaybackAttemptToken = -1;
  private playbackWatchdogTimer: ReturnType<typeof setTimeout> | null = null;
  private playbackStartedAtMs = 0;
  private playbackEndReceivedAtMs = 0;
  private playbackLastInboundAtMs = 0;
  private playbackBufferNonEmptySinceMs = 0;
  private playbackLastRealProgressAtMs = 0;
  private readonly playbackFrameCounter = new VoicePlaybackFrameCounter();
  // Generation of a cue whose playback.end(generated) arrived and whose queued audio
  // must keep draining if the next reply's playback.start follows immediately.
  private cueDrainGeneration = 0;
  private activePlaybackKind: string | null = null;
  private activePlaybackAutoMutedEligible = false;
  private activePlaybackMessageIds: readonly string[] = [];
  private activeProactivePlaybackUpdateIds: readonly string[] = [];
  private activePlaybackAttemptId: string | null = null;
  private activePlaybackRendition: RenditionKind | null = null;
  private activePlaybackFirstFrameAccepted = false;
  private playbackRenditions: Record<string, RenditionKind> = {};
  private playbackAttemptIds: Record<string, string> = {};
  private supersededAttemptIds = new Set<string>();
  private failedAttemptIds = new Set<string>();
  private rejectedUnnegotiatedRecapAttempts: Array<{
    epoch: number;
    playbackId: string;
    generation: number;
  }> = [];

  // Per-card Play/Try again attempt state
  private readonly cardPlayTimeoutMs: number;
  private cardPlayStates: Record<string, VoiceCardPlayState> = {};
  private cardPlayTimers = new Map<string, ReturnType<typeof setTimeout>>();
  private cardPlayAnnouncement: VoiceCardPlayAnnouncement | null = null;
  private nextCardPlayAttemptCounter = 1;
  private nextCardPlayAnnouncementSeq = 1;

  // Bounded content-free diagnostics store (tab memory only).
  private readonly diagnosticsStore = new VoiceDiagnosticsStore();
  private playbackFirstFrameRecorded = false;

  // Continuity state (ptone/scion#12550)
  private readonly continuityStorage: VoiceContinuityStorage;
  private lastSessionContinuityActive = false;
  private continuityDegraded = false;
  private continuationVerified = false;
  private playbackOwner = true;
  private playbackActiveElsewhere = false;
  /** Bumped on every accepted ownership change from the socket; invalidates in-flight status fetches. */
  private playbackLeaseSeq = 0;
  /** A loss was reported but a current holder is not yet confirmed by a status check. */
  private playbackMovePending = false;
  private playbackLeaseGeneration = 0;
  private playbackLeaseAnnouncement = '';
  private unresolvedIntents: UnresolvedIntentSummary[] = [];
  private replayOfferedReplyIds = new Set<string>();
  private nextConnectClaimPlayback = false;
  /** Whether the currently in-flight connect attempt requested playback ownership. */
  private connectAttemptClaimPlayback = false;
  /** Monotonic sequence identifying the latest connect attempt for safe finally cleanup. */
  private connectAttemptSeq = 0;
  /** In-flight openConnection promise for single-flight deduping while connecting. */
  private connectInFlight: Promise<void> | null = null;
  /** Monotonic counter incremented on every output interruption (tracks interruptions during preflight). */
  private outputInterruptionSeq = 0;
  /** Output interruption sequence captured when the current session.hello was sent. */
  private connectHelloInterruptionSeq: number | null = null;
  /** Whether the current session.hello advertised audio_ready: true. */
  private connectHelloSentAudioReady = false;
  private readonly injectedProactiveStore?: VoiceProactiveStore | undefined;
  private audioReadyValue = false;
  private readinessTimer: ReturnType<typeof setInterval> | null = null;
  /** Set when output was interrupted; cleared only by verified output recovery. */
  private outputInterrupted = false;
  /** True after output loss cleared Hub `s.audioReady` until `activity.update(audio_ready: true)` re-arms it. */
  private hubAudioReadySyncNeeded = false;
  /** Monotonic token invalidating any late-settling manual-Play output unlock. */
  private manualPlayUnlockSeq = 0;
  /** Monotonic token invalidating any late-settling gesture output verification. */
  private outputVerifySeq = 0;
  /**
   * Tracks an explicit Connect / Listen-here gesture whose `AudioContext.resume()`
   * was still pending when the gesture ran. Coordinates deferred ownership claims
   * and one-shot sibling handoffs whether `resume()` settles between `hello` and
   * `ready` or after `ready`.
   */
  private pendingGestureClaim: {
    attemptId: number;
    verifySeq: number;
    interruptionSeq: number;
    outputVerified: boolean;
    readySeen: boolean;
    claimSent: boolean;
  } | null = null;

  private get audioReady(): boolean {
    if (!this.audioReadyValue) return false;
    if (typeof this.audioEngine.isOutputRunning === 'function') {
      return this.audioEngine.isOutputRunning() === true;
    }
    return true;
  }

  private set audioReady(value: boolean) {
    if (!value) {
      this.outputInterrupted = false;
      this.audioReadyValue = false;
      return;
    }
    if (
      typeof this.audioEngine.isOutputRunning === 'function' &&
      this.audioEngine.isOutputRunning() !== true
    ) {
      this.audioReadyValue = false;
      this.outputInterrupted = true;
      return;
    }
    this.outputInterrupted = false;
    const rising = !this.audioReadyValue;
    this.audioReadyValue = true;
    if (rising) this.sendReadiness();
  }
  private reconcileDeadlineTimer: ReturnType<typeof setTimeout> | null = null;
  private continuityFetchToken = 0;

  constructor(options: VoiceControllerOptions = {}) {
    this.audioEngine = options.audioEngine ?? new BrowserVoiceAudioEngine();
    this.autoTurnsEnabled = options.autoTurnsEnabled ?? voiceModeEnabled;
    this.cardPlayTimeoutMs = options.cardPlayTimeoutMs ?? CARD_PLAY_TIMEOUT_MS;
    this.memoryEnabled = options.memoryEnabled ?? voiceModeEnabled;
    this.continuityStorage =
      options.continuityStorage ?? new VoiceContinuityStorage(options.continuityStorageOptions);
    this.hotwordDetectorFactory = options.hotwordDetectorFactory ?? null;
    this.hotwordLocks = options.hotwordLocks;
    this.hotwordSensitivity = options.hotwordSensitivity ?? 'standard';
    this.onHotwordTrace = options.onHotwordTrace ?? null;
    this.injectedProactiveStore = options.proactiveStore;
    this.wsClient = new VoiceWSClient(
      {
        onStateChange: (state) => {
          this.connectionState = state;
          this.notify();
        },
        onConnectAttempt: ({ resumed, requestedCapabilities }) => {
          const autoRequested = requestedCapabilities.includes('auto_turns');
          const offered = this.autoTurnsEnabled() ? 'yes' : 'no';
          this.diagnosticsStore.beginConnect({
            resumed,
            autoTurnsRequested: autoRequested,
            autoTurnsOffered: offered,
            activationMode: this.isAutoTurnMode() ? 'hands_free' : 'manual',
          });
          this.notify();
        },
        onHelloSent: ({ subprotocol, requestedCapabilities }) => {
          this.diagnosticsStore.recordHelloSent({
            subprotocol,
            autoTurnsRequested: requestedCapabilities.includes('auto_turns'),
          });
          this.notify();
        },
        onReady: (ready) => {
          this.reconnectNeedsPreflight = false;
          this.reconnectHandshakeOpen = false;
          this.connectInFlight = null;
          const claimedForConnect = this.connectAttemptClaimPlayback;
          const helloInterruptionSeq = this.connectHelloInterruptionSeq;
          const helloSentAudioReady = this.connectHelloSentAudioReady;
          this.connectAttemptClaimPlayback = false;
          this.nextConnectClaimPlayback = false;
          this.connectHelloInterruptionSeq = null;
          this.connectHelloSentAudioReady = false;
          const interruptedSinceHello =
            helloInterruptionSeq !== null && this.outputInterruptionSeq !== helloInterruptionSeq;
          const visibleNow =
            typeof document === 'undefined' || document.visibilityState === 'visible';
          const readinessLostSinceHello = interruptedSinceHello || !visibleNow;
          this.debugWire.resetForNewSession();
          if (!this.wsClient.debugTranscriptGranted) this.debugWire.fence();
          const resumed =
            this.lastReadySessionId !== null && ready.session_id === this.lastReadySessionId;
          if (this.lastReadySessionId !== null && ready.session_id !== this.lastReadySessionId) {
            this.resetPlaybackTracking();
            this.audioEngine.resetPlaybackSession?.();
          }
          this.lastReadySessionId = ready.session_id;
          this.sessionHelp = ready.help ?? null;
          if (Number.isFinite(ready.idle_timeout_ms) && ready.idle_timeout_ms >= 1000) {
            this.idleTimeoutMs = ready.idle_timeout_ms;
          }
          this.diagnosticsStore.recordReady({
            diagV1: ready.diag_v1 === true,
            supportRef: ready.support_ref,
            autoTurnsGranted: ready.auto_turns === true,
            resumed,
          });
          const playbackClaimGranted = this.handleContinuityReady(ready);
          let handedOffToSiblings = false;
          if (claimedForConnect && playbackClaimGranted && !readinessLostSinceHello) {
            this.proactiveStore().claimListenHere(false);
            handedOffToSiblings = true;
          }
          this.startReadinessRenewal();
          const pendingClaim = this.pendingGestureClaim;
          if (pendingClaim && pendingClaim.attemptId === this.connectAttemptSeq) {
            const gestureStillValid =
              visibleNow &&
              !this.awayWhileHidden &&
              this.outputInterruptionSeq === pendingClaim.interruptionSeq;
            if (handedOffToSiblings || !gestureStillValid) {
              this.pendingGestureClaim = null;
            } else if (pendingClaim.outputVerified && this.audioReady) {
              // Timing 1: deferred resume() resolved between session.hello and session.ready.
              this.wsClient.sendActivityUpdate('active', this.micState, this.currentRoutePath(), {
                visible: true,
                audio_ready: true,
                user_hesitating: this.micState === 'mic_off' ? false : this.lastUserHesitating,
              });
              this.hubAudioReadySyncNeeded = false;
              this.sendReadiness();
              if (playbackClaimGranted) {
                this.pendingGestureClaim = null;
                this.proactiveStore().claimListenHere(false);
              } else if (this.wsClient.continuityGranted && !this.continuityDegraded) {
                pendingClaim.readySeen = true;
                pendingClaim.claimSent = true;
                this.wsClient.sendPlaybackClaim('claim');
              } else {
                this.pendingGestureClaim = null;
              }
            } else {
              // Timing 2: deferred resume() is still pending; let it claim once it resolves.
              pendingClaim.readySeen = true;
            }
          }
          if (helloSentAudioReady && readinessLostSinceHello) {
            if (interruptedSinceHello) {
              this.audioReadyValue = false;
              this.hubAudioReadySyncNeeded = true;
              this.outputInterrupted = visibleNow && !this.awayWhileHidden;
              this.wsClient.sendAppReadiness(visibleNow, false, this.micState);
            }
            if (!visibleNow) {
              this.wsClient.sendActivityUpdate(
                this.awayWhileHidden ? 'away' : 'background',
                this.micState,
                this.currentRoutePath(),
                {
                  visible: false,
                  audio_ready: false,
                  user_hesitating: false,
                }
              );
              if (!interruptedSinceHello) {
                this.wsClient.sendAppReadiness(false, false, this.micState);
              }
            }
          }
          if (
            ready.proactive_pending_count !== undefined ||
            ready.device_announcements_allowed !== undefined ||
            ready.device_muted !== undefined
          ) {
            this.proactiveStore().applySessionReadyProactive({
              ...(ready.device_announcements_allowed !== undefined
                ? { deviceAnnouncementsAllowed: ready.device_announcements_allowed }
                : {}),
              ...(ready.device_muted !== undefined ? { deviceMuted: ready.device_muted } : {}),
              ...(ready.proactive_pending_count !== undefined
                ? { pendingCount: ready.proactive_pending_count }
                : {}),
            });
          }
          // Wake mounted Updates panels on session.ready (even when badge count
          // is unchanged) so updates missed while SSE was disconnected reconcile.
          // Unmounted sessions already applied ready.proactive_pending_count above.
          this.notifyProactiveUpdateWake(undefined, { hydrateWhenUnmounted: false });
          const savedSink = this.proactiveStore().getState().selectedOutputSinkId;
          if (savedSink) {
            void this.setOutputSink(savedSink);
          }
          this.error = null;
          this.errorIsTransientPlayback = false;
          // Focus belongs to one connection epoch: the Hub does not carry it
          // across session.ready, even when recall_focus_v1 is granted again.
          this.focusedMessageId = null;
          this.focusNotice = null;
          this.clearOfferNotices();
          this.clearDisconnectedCardPlayStates();
          this.applySpokenSupport();
          this.notify();
          if (this.hasHydratedOnce) {
            void this.hydratePendingReplies();
            void this.hydrateInteractionHistory();
          }
        },
        getTurnState: () => ({
          uncertainCommit: this.uncertainUtteranceIds.length > 0,
          unsentCapture:
            (this.inputStartSent && this.activeUtteranceId !== null) ||
            (this.gate?.isOpen ?? false),
          acceptedReceipt: this.lastTurnAccepted,
          continuityActive: this.wsClient.continuityGranted && !this.continuityDegraded,
        }),
        onControlMessage: (msg) => this.handleControlMessage(msg),
        onPlaybackFrame: (frame) => this.handlePlaybackFrame(frame),
        onClose: (info) => this.handleTransportClose(info),
        onDebugTranscriptState: (raw, granted, readyEpoch) => {
          // Synchronous: a malformed or ungranted frame fences before anything else runs.
          if (!granted) {
            this.debugWire.fence();
            return;
          }
          this.debugWire.onFrame(raw, readyEpoch);
        },
        onProtocolError: (err) => {
          this.error = {
            kind: 'protocol',
            message: err.message,
            recoverable: true,
          };
          this.errorIsTransientPlayback = false;
          this.notify();
        },
      },
      {
        ...options.wsOptions,
        getCapabilities:
          options.wsOptions?.getCapabilities ??
          (() => {
            const caps: VoiceSessionCapability[] = [
              'continuity',
              'spoken_confirm_v1',
              'direct_answers',
              'offer_status_v1',
              'play_retry_v1',
              'diag_v1',
              'catchup_recap_v1',
              'recap_present_ack_v1',
              'recall',
              'recall_focus_v1',
              'reply_renderer_v1',
              'reply_state_v1',
              'help_catalog_v1',
              'inbox_read_v1',
              'proactive',
              'proactive_catchup_recap_v1',
              'app_readiness_v1',
              'app_readiness_ack_v1',
            ];
            if (this.autoTurnsEnabled()) {
              caps.push('auto_turns');
            }
            if (this.memoryEnabled()) {
              caps.push('memory');
            }
            if (voiceDebugTranscriptEnabled()) {
              caps.push('debug_transcript_v1');
            }
            return caps;
          }),
        getContinuityHello: () => {
          const custom = options.wsOptions?.getContinuityHello;
          if (custom) {
            const res = custom();
            this.lastSentVisible = res?.visible === true;
            return res;
          }
          const visible =
            typeof document !== 'undefined' ? document.visibilityState === 'visible' : true;
          this.lastSentVisible = visible;
          const requestedClaim = this.nextConnectClaimPlayback;
          this.nextConnectClaimPlayback = false;
          const audioReady = visible && this.audioReady;
          const claimPlayback = requestedClaim && audioReady;
          this.connectHelloInterruptionSeq = this.outputInterruptionSeq;
          this.connectHelloSentAudioReady = audioReady;
          if (!claimPlayback) {
            this.connectAttemptClaimPlayback = false;
          }
          return {
            continuation_id: this.continuityStorage.getContinuationId() ?? undefined,
            device_id: this.continuityStorage.getDeviceId(),
            installation_id: this.continuityStorage.getInstallationId(),
            claim_playback: claimPlayback,
            visible,
            audio_ready: audioReady,
          };
        },
      }
    );
    this.audioEngine.setOutputInterruptionListener?.(() => {
      // Output suspended or interrupted: frames still queued were not played.
      // Interrupt (no completion ack, queue flushed) so nothing renders or is
      // acknowledged after the context resumes.
      if (this.playbackActive) this.interruptPlayback('audio_interrupted');
      this.invalidateReadinessOnOutputLoss();
    });
    this.audioEngine.setUnderrunListener?.((generation) => this.handlePlaybackUnderrun(generation));
    this.audioEngine.setGapListener?.((durationMs, generation) =>
      this.handlePlaybackGap(durationMs, generation)
    );
    this.audioEngine.setQueueDropListener?.((total) => {
      this.workletQueueDrops = total;
    });
    this.diagnosticsStore.setActivationMode(this.isAutoTurnMode() ? 'hands_free' : 'manual');
    this.attachGlobalListeners();
    this.attachReplyStateChannel();
  }

  /**
   * Count of mid-speech playback underruns this session (an integer only; no audio
   * or content). Excludes startup, normal end, interruption and flushed playback.
   */
  get midSpeechUnderrunCount(): number {
    return this.midSpeechUnderruns;
  }

  /**
   * Content-free rendered PCM16 wire-frame counters for the current or most
   * recent non-cue playback attempt (wire frames, never WebAudio quanta).
   * Zero audio, waveform, text, or IDs.
   */
  playbackFrameCountersSnapshot(): VoicePlaybackPcmFrameCounters {
    return this.playbackFrameCounter.snapshot();
  }

  /**
   * Measured playback buffering metrics (content-free integers). Credit-starved vs
   * network-starved causes are deliberately not derived: the browser cannot know the
   * Hub's last-sent seq and the next frame may already be in flight.
   */
  playbackMetricsSnapshot(): VoicePlaybackMetrics {
    const frameCounters = this.playbackFrameCountersSnapshot();
    return {
      gapCount: this.midSpeechUnderruns,
      gapTotalMs: this.gapTotalMs,
      gapMaxMs: this.gapMaxMs,
      negotiatedWindow: this.wsClient.creditWindow,
      ackBatchSize: this.wsClient.ackBatchSize,
      minQueueDepthFrames: this.minQueueDepthFrames,
      workletQueueDrops: this.workletQueueDrops,
      renderedPcmFrames: frameCounters.renderedPcmFrames,
      renderedNonzeroPcmFrames: frameCounters.renderedNonzeroPcmFrames,
    };
  }

  getState(): VoiceControllerState {
    const feedItems = buildVoiceFeed({
      receipts: this.receiptRecords,
      hydratedParents: this.hydratedParents,
      hydratedDispatches: this.hydratedDispatches,
      replyCards: this.replyCards,
      historyReplyIds: this.hydratedHistoryReplyIds,
      completedReplyIds: this.completedCardIds,
      replyMeta: this.replyMeta,
      captions: this.captions,
      captionMeta: this.captionMeta,
      playbackMessageIds: this.playbackMessageIds,
      receiptWarnings: this.receiptWarnings,
      answerSources: this.answerSources,
      invalidatedMemoryEntryIds: this.invalidatedMemoryEntryIds,
      completedPlaybackIds: new Set(this.completedPlaybackIds),
    });
    const { pendingItems, previouslyPlayedItems, activityItems } = splitVoiceReplyLists(
      feedItems,
      this.replyMeta,
      this.completedCardIds
    );
    const pendingCount = this.pendingCountKnown
      ? pendingItems.length + this.offscreenPendingCount
      : 0;
    const isReplayingCompleted =
      this.activePlaybackKind === 'reply' &&
      this.activePlaybackMessageIds.length > 0 &&
      this.activePlaybackMessageIds.every((id) => this.isMessageCompleted(id));
    const activeReplayOnly =
      this.playbackActive &&
      (!this.pendingCountKnown || pendingCount === 0 || isReplayingCompleted);

    return {
      micState: this.micState,
      connectionState: this.connectionState,
      localListening: this.localListening,
      hotwordState: this.hotwordState,
      hotwordArmed: this.hotwordArmed,
      hotwordSensitivity: this.hotwordSensitivity,
      hotwordNotice: this.hotwordNotice,
      activeTrigger: this.activeTrigger,
      sessionId: this.wsClient.currentSessionId,
      epoch: this.wsClient.currentEpoch,
      playbackActive: this.playbackActive,
      playbackProgressActive: this.playbackActive && this.activePlaybackFirstFrameAccepted,
      activePlaybackId: this.playbackActive ? this.activePlaybackId : null,
      activeReplyPlaybackMessageIds:
        this.playbackActive && this.activePlaybackKind === 'reply'
          ? this.activePlaybackMessageIds
          : [],
      activeProactivePlaybackUpdateIds:
        this.playbackActive && this.activePlaybackKind === 'proactive_update'
          ? this.activeProactivePlaybackUpdateIds
          : [],
      proactiveUpdateCaptions: this.proactiveUpdateCaptions,
      proactiveDigestCaptions: this.proactiveDigestCaptions,
      midSpeechUnderruns: this.midSpeechUnderruns,
      playbackMetrics: this.playbackMetricsSnapshot(),
      inputMeter: this.inputMeterView,
      turnPhase: this.currentTurnPhase(),
      pendingTurns: this.pendingTurnCount(),
      micOffReason: this.micOffReason,
      longMessageWarning: this.longMessageWarning,
      spokenConfirmGranted: this.wsClient.spokenConfirmGranted,
      spokenUnsupportedNotice: this.spokenUnsupportedNotice,
      spokenSendUnavailableNotice: this.spokenSendUnavailableNoticeText(),
      memoryStatus: this.memoryStatus,
      memoryProposals: this.memoryProposals,
      memoryAnnouncement: this.memoryAnnouncement,
      continuityGranted: this.wsClient.continuityGranted,
      continuityDegraded: this.continuityDegraded,
      continuationVerified: this.continuationVerified,
      playbackOwner: this.playbackOwner,
      playbackActiveElsewhere: this.playbackActiveElsewhere,
      playbackLeaseGeneration: this.playbackLeaseGeneration,
      playbackLeaseAnnouncement: this.playbackLeaseAnnouncement,
      unresolvedIntents: this.unresolvedIntents,
      replayOfferedReplyIds: Array.from(this.replayOfferedReplyIds),
      duplicateSendWarning: this.hasRecentUnconfirmedIntent(),
      error: this.error,
      reconnectNeedsAccessCheck: this.reconnectNeedsPreflight,
      replyCards: this.replyCards,
      hydration: this.hydration,
      historyHydration: this.historyHydration,
      receipts: this.receipts,
      captions: this.captions,
      receiptWarnings: this.receiptWarnings,
      playbackMessageIds: this.playbackMessageIds,
      catchupNotice: this.catchupNotice,
      remainderNotices: this.remainderNotices,
      catchupRecap: this.catchupRecap,
      visibilityRevision: this.visibilityRevision,
      feedItems,
      pendingItems,
      previouslyPlayedItems,
      activityItems,
      pendingCount,
      pendingCountKnown: this.pendingCountKnown,
      maxSeenRevision: this.maxSeenRevision,
      activeReplayOnly,
      dismissingMessageIds: Array.from(this.dismissingMessageIds),
      cardDismissErrors: this.cardDismissErrors,
      bulkDismissState: this.bulkDismissState,
      clearPlayedState: this.clearPlayedState,
      replyListAnnouncement: this.replyListAnnouncement,
      recallNegotiated: this.recallNegotiated(),
      recallFocusGranted: this.recallFocusNegotiated(),
      replyRendererNegotiated: this.wsClient.replyRendererNegotiated,
      directAnswersNegotiated: this.wsClient.directAnswersGranted,
      replyStateV1Granted: this.wsClient.replyStateV1Granted,
      helpCatalogGranted: this.wsClient.helpCatalogGranted,
      sessionHelp: this.sessionHelp,
      focusedMessageId: this.recallFocusNegotiated() ? this.focusedMessageId : null,
      focusNotice: this.recallFocusNegotiated() ? this.focusNotice : null,
      cardPlayStates: this.cardPlayStates,
      cardPlayAnnouncement: this.cardPlayAnnouncement,
      diagnostics: this.diagnosticsStore.snapshot(),
    };
  }

  /** Content-free diagnostics snapshot (tab memory only; zero side effects). */
  get diagnosticsSnapshot(): VoiceDiagnosticsSnapshot {
    return this.diagnosticsStore.snapshot();
  }

  /**
   * Silently hydrates the active voice provider family from GET /api/v1/voice/voices
   * for content-free diagnostics. Never touches the microphone, AudioContext, or WebSocket.
   */
  async hydrateVoiceProvider(): Promise<void> {
    if (this.providerHydrationInFlight) return;
    this.providerHydrationInFlight = true;
    const token = ++this.providerHydrationToken;
    try {
      const res = await apiFetch('/api/v1/voice/voices', { suppressAccessDeniedToast: true });
      if (token !== this.providerHydrationToken || !res.ok) return;
      const body = (await res.json()) as { provider?: unknown } | null;
      if (token !== this.providerHydrationToken) return;
      if (body && typeof body.provider === 'string') {
        const trimmed = body.provider.trim();
        this.diagnosticsStore.setProviderFamily(trimmed === '' ? 'none' : trimmed);
        this.notify();
      }
    } catch {
      // Best-effort diagnostics metadata; keep 'unknown' on fetch failure.
    } finally {
      this.providerHydrationInFlight = false;
    }
  }

  /** Clears bounded tab diagnostics on account change / sign-out. */
  clearDiagnosticsForAccountChange(): void {
    this.connectAttemptSeq++;
    this.outputVerifySeq++;
    this.pendingGestureClaim = null;
    this.nextConnectClaimPlayback = false;
    this.connectAttemptClaimPlayback = false;
    this.connectHelloInterruptionSeq = null;
    this.connectHelloSentAudioReady = false;
    this.cancelReconnectPreflight();
    notifyVoiceAccountTeardownListeners();
    this.providerHydrationToken++;
    this.diagnosticsStore.clear();
    this.diagnosticsStore.setProviderFamily('unknown');
    this.notify();
  }

  private recallNegotiated(): boolean {
    return (
      this.connectionState === 'connected' &&
      (this.wsClient.subprotocol === VOICE_WS_RECALL_SUBPROTOCOL || this.wsClient.recallGranted)
    );
  }

  private recallFocusNegotiated(): boolean {
    return this.connectionState === 'connected' && this.wsClient.recallFocusGranted;
  }

  /**
   * Deliberate focus on a card ("Discuss this"). Silent: no playback, no ack.
   * Restoring, hydrating or receiving a card never calls this.
   */
  focusCard(messageId: string): void {
    if (!this.recallFocusNegotiated()) return;
    if (!this.wsClient.sendFocus(messageId)) return;
    this.focusedMessageId = messageId;
    this.focusNotice = null;
    this.notify();
  }

  clearFocus(): void {
    this.focusNotice = null;
    if (this.focusedMessageId !== null && this.recallFocusNegotiated()) {
      this.wsClient.sendClearFocus();
    }
    this.focusedMessageId = null;
    this.notify();
  }

  private handleAnswerSource(msg: AnswerSourceMessage): void {
    // Discard late checking or terminal updates for lookups superseded by user interruption.
    if (this.supersededLookupUtteranceIds.has(msg.utterance_id)) {
      return;
    }
    const existing = this.answerSources[msg.utterance_id];
    // A terminal state is final per utterance; a late checking or repeat is stale.
    // The one exception is access_changed, which fails closed: it replaces an
    // earlier terminal state so stale source details and answer text are withdrawn.
    if (
      existing &&
      existing.message.state !== 'checking' &&
      !(msg.state === 'access_changed' && existing.message.state !== 'access_changed')
    ) {
      return;
    }
    if (existing && msg.state === 'checking') return;
    const prevTimer = this.checkingTimers.get(msg.utterance_id);
    if (prevTimer) {
      clearTimeout(prevTimer);
      this.checkingTimers.delete(msg.utterance_id);
    }
    this.answerSources = {
      ...this.answerSources,
      [msg.utterance_id]: {
        utteranceId: msg.utterance_id,
        message: msg,
        checkingVisible: false,
        receivedAtMs: existing?.receivedAtMs ?? Date.now(),
        orderSeq: existing?.orderSeq ?? this.feedOrderCounter++,
      },
    };
    const ids = Object.keys(this.answerSources);
    if (ids.length > MAX_ANSWER_SOURCES) {
      const keep: Record<string, VoiceAnswerSourceRecord> = {};
      for (const id of ids.slice(-MAX_ANSWER_SOURCES)) keep[id] = this.answerSources[id]!;
      this.answerSources = keep;
    }
    if (msg.state === 'access_changed') {
      // Hub clears recall focus unconditionally on access_changed without a
      // separate wire frame; drop local focus and notice to stay in sync.
      this.focusedMessageId = null;
      this.focusNotice = null;
    }
    if (msg.state === 'checking') {
      this.checkingTimers.set(
        msg.utterance_id,
        setTimeout(() => {
          this.checkingTimers.delete(msg.utterance_id);
          const cur = this.answerSources[msg.utterance_id];
          if (!cur || cur.message.state !== 'checking') return;
          this.answerSources = {
            ...this.answerSources,
            [msg.utterance_id]: { ...cur, checkingVisible: true },
          };
          this.notify();
        }, CHECKING_DEBOUNCE_MS)
      );
    }
    this.notify();
  }

  /**
   * Cancels any in-flight `checking` lookups when the user interrupts or starts
   * a new turn so stale "Checking projects…" / "Checking the Hub…" indicators
   * clear immediately and late results for the superseded utterance are ignored.
   */
  private supersedeCheckingLookups(): boolean {
    let changed = false;
    const next: Record<string, VoiceAnswerSourceRecord> = {};
    for (const [id, rec] of Object.entries(this.answerSources)) {
      if (rec.message.state === 'checking') {
        const timer = this.checkingTimers.get(id);
        if (timer) {
          clearTimeout(timer);
          this.checkingTimers.delete(id);
        }
        this.supersededLookupUtteranceIds.add(id);
        if (this.supersededLookupUtteranceIds.size > 64) {
          for (const oldest of this.supersededLookupUtteranceIds) {
            this.supersededLookupUtteranceIds.delete(oldest);
            break;
          }
        }
        changed = true;
      } else {
        next[id] = rec;
      }
    }
    if (changed) {
      this.answerSources = next;
    }
    return changed;
  }

  /**
   * Drops the Inbox figures of an answered turn once its card was cleared by
   * lost access or an account change, so re-entering the page cannot bring
   * them back. The turn itself and its caption are left as delivered.
   */
  withdrawInboxFigures(utteranceId: string): void {
    const rec = this.answerSources[utteranceId];
    if (!rec || !rec.message.inbox) return;
    const { inbox: _figures, ...rest } = rec.message;
    void _figures;
    this.answerSources = {
      ...this.answerSources,
      [utteranceId]: { ...rec, message: rest },
    };
    this.notify();
  }

  private resetRecallState(): void {
    for (const t of this.checkingTimers.values()) clearTimeout(t);
    this.checkingTimers.clear();
    this.supersededLookupUtteranceIds.clear();
    this.answerSources = {};
    this.focusedMessageId = null;
    this.focusNotice = null;
  }

  subscribe(listener: VoiceControllerListener): () => void {
    this.listeners.add(listener);
    listener(this.getState());
    return () => {
      this.listeners.delete(listener);
    };
  }

  /**
   * Silently loads the caller's pending reply backlog from the Hub. Never
   * touches the microphone, WebSocket, playback, or completion acks. Cards
   * merge by message id; live WS cards win over hydrated ones. Stale responses
   * (`revision < maxSeenRevision`) are ignored so dismissed or cleared items
   * can never resurrect.
   */
  async hydratePendingReplies(): Promise<void> {
    if (this.hydration === 'loading') return;
    const token = ++this.hydrationToken;
    this.hasHydratedOnce = true;
    this.settledDuringHydration = new Set();
    // Re-entry with an already-loaded list refreshes without flashing "loading".
    if (this.hydration !== 'ready') {
      this.hydration = 'loading';
      this.notify();
    }
    let body: ListRepliesResponse | null = null;
    try {
      // Default auth handling stays on: a 401 redirects to login and a suspended 403 reloads.
      const res = await apiFetch('/api/v1/delegate/replies', {
        suppressAccessDeniedToast: true,
      });
      if (res.ok) {
        body = (await res.json()) as ListRepliesResponse;
      }
    } catch {
      body = null;
    }
    if (token !== this.hydrationToken) return;
    if (body === null) {
      this.hydration = this.hydration === 'ready' ? 'ready' : 'error';
      this.notify();
      return;
    }
    const responseRevision =
      typeof body.revision === 'number' && Number.isFinite(body.revision)
        ? body.revision
        : undefined;
    if (responseRevision !== undefined && responseRevision < this.maxSeenRevision) {
      if (this.pendingHydrationStaleRetryRev < this.maxSeenRevision) {
        this.pendingHydrationStaleRetryRev = this.maxSeenRevision;
        if (this.hydration === 'loading') {
          this.hydration = 'idle';
        }
        void this.hydratePendingReplies();
        return;
      }
      if (this.hydration === 'loading') {
        this.hydration = 'ready';
        this.notify();
      }
      return;
    }
    this.pendingHydrationStaleRetryRev = -1;
    if (responseRevision !== undefined && responseRevision > this.maxSeenRevision) {
      this.maxSeenRevision = responseRevision;
    }
    if (typeof body.delegateId === 'string' && body.delegateId.trim().length > 0) {
      this.delegateId = body.delegateId.trim();
    }

    const replies: PendingReplyView[] = Array.isArray(body.replies) ? body.replies : [];
    const settled = this.settledDuringHydration;

    // Record reply IDs, revisions, and verified parent dispatch metadata for all
    // non-dismissed replies (including replies already received over WS).
    const nextParents: Record<string, PendingReplyParentView> = { ...this.hydratedParents };
    const returnedPendingMsgIds = new Set<string>();
    for (const r of replies) {
      if (!r?.messageId) continue;
      if (r.id) {
        this.recordReplyIdMapping(r.messageId, r.id);
      }
      if (this.dismissedCardIds.has(r.messageId)) {
        continue;
      }
      if (this.isMessageCompleted(r.messageId)) {
        // A verified full original completion survives stale pending snapshots.
        // Only a strictly newer pending revision (created_revision > updatedRevision)
        // on a hydrated history entry may supersede it.
        const prevMeta = this.replyMeta[r.messageId];
        const pendingRev = typeof r.created_revision === 'number' ? r.created_revision : undefined;
        const completedRev = prevMeta?.updatedRevision;
        const strictlyNewerPending =
          pendingRev !== undefined && completedRev !== undefined && pendingRev > completedRev;
        if (
          this.hydratedHistoryReplyIds.has(r.messageId) &&
          !settled.has(r.messageId) &&
          strictlyNewerPending
        ) {
          this.hydratedHistoryReplyIds.delete(r.messageId);
          this.completedCardIds.delete(r.messageId);
          if (prevMeta?.firstCompletedAt) {
            const { firstCompletedAt: _dropped, ...restMeta } = prevMeta;
            this.replyMeta[r.messageId] = restMeta;
          }
          this.replyCards = this.replyCards.map((c) =>
            c.message_id === r.messageId
              ? { ...c, playback_state: r.state === 'presented' ? 'interrupted' : 'pending' }
              : c
          );
        } else {
          continue;
        }
      }
      returnedPendingMsgIds.add(r.messageId);
      const existingMeta = this.replyMeta[r.messageId];
      if (existingMeta) {
        this.replyMeta[r.messageId] = {
          ...existingMeta,
          ...(r.id ? { replyId: r.id } : {}),
          ...(r.createdAt && !existingMeta.createdAt ? { createdAt: r.createdAt } : {}),
          ...(typeof r.created_revision === 'number'
            ? { createdRevision: r.created_revision }
            : {}),
          ...(typeof r.updated_revision === 'number'
            ? { updatedRevision: r.updated_revision }
            : {}),
        };
      }
      if (r.parent && r.parent.accepted === true && r.parent.messageId) {
        if (!r.replyToMessageId || r.replyToMessageId === r.parent.messageId) {
          nextParents[r.parent.messageId] = r.parent;
        }
      }
      // Keep source_ref in sync on already-known reply cards when authoritative
      // HTTP hydration refreshes them (clearing stale links if revoked).
      const normalizedRef = toSourceRefWire(normalizeSourceRef(r.sourceRef));
      this.replyCards = this.replyCards.map((c) => {
        if (c.message_id !== r.messageId) return c;
        if (normalizedRef) {
          return { ...c, source_ref: normalizedRef };
        }
        if (c.source_ref) {
          const { source_ref: _dropped, ...rest } = c;
          return rest;
        }
        return c;
      });
    }
    this.hydratedParents = nextParents;

    // When the Hub returns a revisioned authoritative snapshot, remove any stale
    // pending cards created at or before that revision that are no longer pending.
    if (responseRevision !== undefined) {
      this.replyCards = this.replyCards.filter((c) => {
        if (this.isMessageCompleted(c.message_id)) return true;
        if (returnedPendingMsgIds.has(c.message_id)) return true;
        const meta = this.replyMeta[c.message_id];
        if (meta?.createdRevision !== undefined && meta.createdRevision <= responseRevision) {
          return false;
        }
        return true;
      });
    }

    const known = new Set(this.replyCards.map((c) => c.message_id));
    const hydrated: ReplyCardMessage[] = replies
      .filter(
        (r) =>
          r?.messageId &&
          !known.has(r.messageId) &&
          !settled.has(r.messageId) &&
          !this.dismissedCardIds.has(r.messageId) &&
          !this.isMessageCompleted(r.messageId)
      )
      .sort((a, b) => createdAtMs(a) - createdAtMs(b))
      .map((r, i, all) => {
        const replyTo = r.replyToMessageId?.trim() || undefined;
        const sourceRefWire = toSourceRefWire(normalizeSourceRef(r.sourceRef));
        if (!this.replyMeta[r.messageId]) {
          this.replyMeta[r.messageId] = {
            receivedAtMs: createdAtMs(r),
            ...(r.createdAt ? { createdAt: r.createdAt } : {}),
            ...(r.id ? { replyId: r.id } : {}),
            ...(typeof r.created_revision === 'number'
              ? { createdRevision: r.created_revision }
              : {}),
            ...(typeof r.updated_revision === 'number'
              ? { updatedRevision: r.updated_revision }
              : {}),
            orderSeq: i - all.length,
          };
        }
        return {
          v: 1,
          type: 'reply.card',
          epoch: 0,
          message_id: r.messageId,
          ...(replyTo ? { reply_to_message_id: replyTo } : {}),
          sender: r.senderAgentSlug || r.senderAgentId || 'agent',
          project: r.projectSlug || r.projectId || '',
          summary: r.body ?? '',
          ...(sourceRefWire ? { source_ref: sourceRefWire } : {}),
          // Negative so the older backlog always sorts before live cards (server seqs are >= 1).
          arrival_seq: i - all.length,
          // A presented-but-unacknowledged reply was interrupted before completion.
          playback_state: r.state === 'presented' ? 'interrupted' : 'pending',
          ...(r.recapOutcome === 'completed' || r.recapOutcome === 'stopped'
            ? { recap_outcome: r.recapOutcome }
            : {}),
          ...(typeof r.created_revision === 'number'
            ? { created_revision: r.created_revision }
            : {}),
        };
      });
    this.replyCards = [...this.replyCards, ...hydrated].sort(
      (a, b) => a.arrival_seq - b.arrival_seq
    );
    this.pendingCountKnown = true;
    this.offscreenPendingCount =
      typeof body.total_pending_count === 'number' && Number.isFinite(body.total_pending_count)
        ? Math.max(0, body.total_pending_count - replies.length)
        : 0;
    this.reconcileBulkDismissRetryScope(replies);
    this.hydration = 'ready';
    this.notify();
  }

  /**
   * Silently loads bounded 7-day reload history (recent accepted dispatches and
   * explicitly completed replies) from GET /api/v1/delegate/interactions.
   * Runs independently of hydratePendingReplies so a history failure cannot hide
   * pending work (and vice versa). Rejects stale responses (`revision < maxSeenRevision`).
   */
  async hydrateInteractionHistory(): Promise<void> {
    if (this.historyHydration === 'loading') return;
    const token = ++this.historyHydrationToken;
    this.hasHydratedOnce = true;
    if (this.historyHydration !== 'ready') {
      this.historyHydration = 'loading';
      this.notify();
    }
    let body: ListInteractionsResponse | null = null;
    try {
      const res = await apiFetch('/api/v1/delegate/interactions', {
        suppressAccessDeniedToast: true,
      });
      if (res.ok) {
        body = (await res.json()) as ListInteractionsResponse;
      }
    } catch {
      body = null;
    }
    if (token !== this.historyHydrationToken) return;
    if (body === null) {
      this.historyHydration = this.historyHydration === 'ready' ? 'ready' : 'error';
      this.notify();
      return;
    }

    const responseRevision =
      typeof body.revision === 'number' && Number.isFinite(body.revision)
        ? body.revision
        : undefined;
    if (responseRevision !== undefined && responseRevision < this.maxSeenRevision) {
      if (this.historyHydrationStaleRetryRev < this.maxSeenRevision) {
        this.historyHydrationStaleRetryRev = this.maxSeenRevision;
        if (this.historyHydration === 'loading') {
          this.historyHydration = 'idle';
        }
        void this.hydrateInteractionHistory();
        return;
      }
      if (this.historyHydration === 'loading') {
        this.historyHydration = 'ready';
        this.notify();
      }
      return;
    }
    this.historyHydrationStaleRetryRev = -1;
    if (responseRevision !== undefined && responseRevision > this.maxSeenRevision) {
      this.maxSeenRevision = responseRevision;
    }
    if (typeof body.delegateId === 'string' && body.delegateId.trim().length > 0) {
      this.delegateId = body.delegateId.trim();
    }

    const rawDispatches = Array.isArray(body.dispatches) ? body.dispatches : [];
    const rawCompleted = Array.isArray(body.completedReplies) ? body.completedReplies : [];

    // Deduplicate accepted dispatches by messageId (preserving newest-first server order).
    const seenDispatchIds = new Set<string>();
    const nextDispatches: PendingReplyParentView[] = [];
    const nextParents: Record<string, PendingReplyParentView> = { ...this.hydratedParents };
    for (const d of rawDispatches) {
      if (!d || d.accepted !== true || !d.messageId || seenDispatchIds.has(d.messageId)) continue;
      seenDispatchIds.add(d.messageId);
      nextDispatches.push(d);
      nextParents[d.messageId] = d;
    }

    const returnedCompletedMsgIds = new Set<string>();
    // Record verified parent dispatch metadata and reply IDs for completed replies.
    for (const r of rawCompleted) {
      if (
        !r?.messageId ||
        r.ackReason !== 'completed' ||
        this.dismissedCardIds.has(r.messageId) ||
        this.clearedPlayedMessageIds.has(r.messageId)
      ) {
        continue;
      }
      const existingCard = this.replyCards.find((c) => c.message_id === r.messageId);
      const existingPendingMeta = this.replyMeta[r.messageId];
      const existingPendingRev = existingPendingMeta?.createdRevision;
      const completedRev = typeof r.updated_revision === 'number' ? r.updated_revision : undefined;
      const pendingIsStrictlyNewer =
        existingPendingRev !== undefined &&
        completedRev !== undefined &&
        existingPendingRev > completedRev;
      if (
        existingCard &&
        existingCard.playback_state !== 'completed' &&
        !this.completedCardIds.has(r.messageId) &&
        pendingIsStrictlyNewer
      ) {
        // A strictly newer pending revision supersedes an older completed history snapshot,
        // whereas a verified full completion (>= pending revision) survives stale pending snapshots.
        continue;
      }
      if (existingCard && existingCard.playback_state !== 'completed' && !pendingIsStrictlyNewer) {
        // Verified full original completion survives a stale pending snapshot.
        this.completedCardIds.add(r.messageId);
        this.replyCards = this.replyCards.map((c) =>
          c.message_id === r.messageId ? { ...c, playback_state: 'completed' } : c
        );
      }
      returnedCompletedMsgIds.add(r.messageId);
      if (r.id) {
        this.recordReplyIdMapping(r.messageId, r.id);
      }
      const firstCompleted = r.first_completed_at || r.acknowledgedAt || r.createdAt;
      const existingMeta = this.replyMeta[r.messageId];
      if (existingMeta) {
        this.replyMeta[r.messageId] = {
          ...existingMeta,
          ...(r.id ? { replyId: r.id } : {}),
          ...(firstCompleted && !existingMeta.firstCompletedAt
            ? { firstCompletedAt: firstCompleted }
            : {}),
          ...(typeof r.updated_revision === 'number'
            ? { updatedRevision: r.updated_revision }
            : {}),
        };
      }
      if (r.parent && r.parent.accepted === true && r.parent.messageId) {
        if (!r.replyToMessageId || r.replyToMessageId === r.parent.messageId) {
          nextParents[r.parent.messageId] = r.parent;
        }
      }
    }
    this.hydratedDispatches = nextDispatches;
    this.hydratedParents = nextParents;

    // When revisioned, reconcile cleared played cards that are no longer returned.
    if (responseRevision !== undefined) {
      this.replyCards = this.replyCards.filter((c) => {
        if (!this.isMessageCompleted(c.message_id)) return true;
        if (returnedCompletedMsgIds.has(c.message_id)) return true;
        const meta = this.replyMeta[c.message_id];
        if (
          this.hydratedHistoryReplyIds.has(c.message_id) ||
          (meta?.updatedRevision !== undefined && meta.updatedRevision <= responseRevision)
        ) {
          return false;
        }
        return true;
      });
    }

    const known = new Set(this.replyCards.map((c) => c.message_id));
    const filteredCompleted: CompletedReplyView[] = rawCompleted
      .filter(
        (r) =>
          Boolean(r?.messageId) &&
          r.ackReason === 'completed' &&
          !known.has(r.messageId) &&
          !this.dismissedCardIds.has(r.messageId) &&
          !this.clearedPlayedMessageIds.has(r.messageId)
      )
      .sort((a, b) => createdAtMs(a) - createdAtMs(b));

    const hydratedCompleted: ReplyCardMessage[] = filteredCompleted.map((r, i, all) => {
      const replyTo = r.replyToMessageId?.trim() || undefined;
      const sourceRefWire = toSourceRefWire(normalizeSourceRef(r.sourceRef));
      // Place restored history before both pending backlog (negative) and live WS cards (>= 1).
      const seq = -10000 + (i - all.length);
      this.hydratedHistoryReplyIds.add(r.messageId);
      this.completedCardIds.add(r.messageId);
      const firstCompleted = r.first_completed_at || r.acknowledgedAt || r.createdAt;
      if (!this.replyMeta[r.messageId]) {
        this.replyMeta[r.messageId] = {
          receivedAtMs: createdAtMs(r),
          ...(r.createdAt ? { createdAt: r.createdAt } : {}),
          ...(r.id ? { replyId: r.id } : {}),
          ...(firstCompleted ? { firstCompletedAt: firstCompleted } : {}),
          ...(typeof r.updated_revision === 'number'
            ? { updatedRevision: r.updated_revision }
            : {}),
          orderSeq: seq,
        };
      }
      return {
        v: 1,
        type: 'reply.card',
        epoch: 0,
        message_id: r.messageId,
        ...(replyTo ? { reply_to_message_id: replyTo } : {}),
        sender: r.senderAgentSlug || r.senderAgentId || 'agent',
        project: r.projectSlug || r.projectId || '',
        summary: r.body ?? '',
        ...(sourceRefWire ? { source_ref: sourceRefWire } : {}),
        arrival_seq: seq,
        playback_state: 'completed',
      };
    });

    if (hydratedCompleted.length > 0) {
      this.replyCards = [...this.replyCards, ...hydratedCompleted].sort(
        (a, b) => a.arrival_seq - b.arrival_seq
      );
    }
    this.historyHydration = 'ready';
    this.notify();
  }

  /**
   * Clears a stale cross-conversation source_ref from any cached reply cards
   * matching `liveMessageId` (e.g. after a 404 from GET /api/v1/voice/source-ref/{id}).
   */
  clearSourceRef(liveMessageId: string): void {
    const id = liveMessageId.trim();
    if (!id) return;
    let changed = false;
    this.replyCards = this.replyCards.map((c) => {
      if (c.message_id !== id || !c.source_ref) return c;
      changed = true;
      const { source_ref: _dropped, ...rest } = c;
      return rest;
    });
    if (changed) {
      this.notify();
    }
  }

  /** Connects (or reconnects) the WebSocket without starting microphone capture. */
  async connect(opts: { claimPlayback?: boolean } = {}): Promise<void> {
    if (this.refuseWhileAccessCheckNeeded()) return;
    await this.openConnection(opts);
  }

  /**
   * After a 4401 no gesture may open a socket directly: shows the opaque copy (pointing to
   * Reconnect) and returns true. Never acquires the microphone, sends input or claims playback.
   */
  private refuseWhileAccessCheckNeeded(): boolean {
    if (!this.reconnectNeedsPreflight) return false;
    this.showReconnectPreflightCopy();
    return true;
  }

  private proactiveStore(): VoiceProactiveStore {
    return this.injectedProactiveStore ?? getVoiceProactiveStore();
  }

  private async openConnection(
    opts: { claimPlayback?: boolean; skipUnlock?: boolean } = {}
  ): Promise<void> {
    if (this.connectionState === 'connecting' && this.connectInFlight) {
      return this.connectInFlight;
    }
    if (this.connectionState === 'connected') {
      return;
    }
    const attemptId = ++this.connectAttemptSeq;
    this.outputVerifySeq++;
    this.pendingGestureClaim = null;
    const claimPlayback = Boolean(opts.claimPlayback);
    this.nextConnectClaimPlayback = claimPlayback;
    this.connectAttemptClaimPlayback = claimPlayback;
    if (claimPlayback) {
      if (!opts.skipUnlock) {
        this.audioEngine.unlockPlayback?.();
      }
      this.audioReady = true;
      if (!this.audioReady && typeof this.audioEngine.resumePlaybackOutput === 'function') {
        const pending = {
          attemptId,
          verifySeq: ++this.outputVerifySeq,
          interruptionSeq: this.outputInterruptionSeq,
          outputVerified: false,
          readySeen: false,
          claimSent: false,
        };
        this.pendingGestureClaim = pending;
        this.verifyOutputRunningAfterGesture(pending);
      }
    }
    this.error = null;
    this.errorIsTransientPlayback = false;
    this.notify();
    const disconnectEpoch = this.explicitDisconnectEpoch;
    let attempt: Promise<void> | null = null;
    attempt = (async () => {
      try {
        await this.wsClient.connect(this.buildPlaybackCursor());
      } catch (err) {
        // An explicit Disconnect while this attempt was pending is not a failure.
        if (disconnectEpoch !== this.explicitDisconnectEpoch) return;
        if (!this.error) {
          this.error = {
            kind: 'transport',
            message: err instanceof Error ? err.message : 'Unable to connect to Voice Mode.',
            recoverable: true,
          };
          this.errorIsTransientPlayback = false;
          this.notify();
        }
      } finally {
        if (this.connectAttemptSeq === attemptId) {
          this.nextConnectClaimPlayback = false;
          this.connectAttemptClaimPlayback = false;
          this.connectHelloInterruptionSeq = null;
          this.connectHelloSentAudioReady = false;
          if (
            this.connectionState !== 'connected' &&
            this.pendingGestureClaim?.attemptId === attemptId
          ) {
            this.pendingGestureClaim = null;
          }
        }
        if (this.connectInFlight === attempt) {
          this.connectInFlight = null;
        }
      }
    })();
    this.connectInFlight = attempt;
    await attempt;
  }

  /** True when the next explicit Reconnect must pass the same-user preflight first. */
  get reconnectRequiresPreflight(): boolean {
    return this.reconnectNeedsPreflight;
  }

  /**
   * User-initiated Reconnect after a 4401 close. Runs a fresh same-user `/auth/me` preflight and
   * only on success opens exactly one fresh handshake. Any failure or cancellation opens no
   * socket and shows the same opaque copy. Never starts the microphone or replays anything.
   */
  async reconnectAfterPreflight(
    expectedUserId: string | null,
    opts: { claimPlayback?: boolean } = {}
  ): Promise<void> {
    if (this.reconnectPreflightAbort || this.reconnectHandshakeOpen || this.connectInFlight) {
      return; // single flight
    }
    const claimPlayback = Boolean(opts.claimPlayback);
    if (claimPlayback) {
      // Unlock playback synchronously within the explicit user gesture before
      // awaiting /auth/me; never opens a socket or broadcasts takeover before authorization.
      this.audioEngine.unlockPlayback?.();
    }
    const interruptionSeqAtGesture = this.outputInterruptionSeq;
    const abort = new AbortController();
    this.reconnectPreflightAbort = abort;
    const epoch = this.explicitDisconnectEpoch;
    this.error = null;
    this.errorIsTransientPlayback = false;
    this.notify();
    try {
      const result = await this.reconnectPreflight.run(expectedUserId ?? '', abort.signal);
      const cancelled = abort.signal.aborted || epoch !== this.explicitDisconnectEpoch;
      if (!result.ok || cancelled || !result.consumeHandshake()) {
        if (!cancelled) this.showReconnectPreflightCopy();
        return;
      }
      this.reconnectHandshakeOpen = true;
    } finally {
      if (this.reconnectPreflightAbort === abort) this.reconnectPreflightAbort = null;
    }
    const interruptedDuringPreflight = this.outputInterruptionSeq !== interruptionSeqAtGesture;
    const effectiveClaimPlayback = claimPlayback && !interruptedDuringPreflight;
    await this.openConnection({ claimPlayback: effectiveClaimPlayback, skipUnlock: claimPlayback });
  }

  private showReconnectPreflightCopy(): void {
    this.error = { kind: 'transport', message: RECONNECT_PREFLIGHT_COPY, recoverable: false };
    this.errorIsTransientPlayback = false;
    this.notify();
  }

  private cancelReconnectPreflight(): void {
    this.connectAttemptSeq++;
    this.outputVerifySeq++;
    this.pendingGestureClaim = null;
    this.nextConnectClaimPlayback = false;
    this.connectAttemptClaimPlayback = false;
    this.connectHelloInterruptionSeq = null;
    this.connectHelloSentAudioReady = false;
    this.reconnectPreflightAbort?.abort();
    this.reconnectPreflightAbort = null;
    if (this.reconnectHandshakeOpen) {
      // The permitted handshake never reached session.ready: abandon it, gate stays closed.
      this.reconnectHandshakeOpen = false;
      this.wsClient.close('client_exit', 'account_teardown');
    }
  }

  /**
   * Explicit Disconnect: ends Voice in this tab. Stops capture, local listening
   * and playback, discards uncommitted speech, and closes the transport even
   * with the microphone off. Keeps card history, diagnostics and uncertain
   * delivery warnings. Never prompts for the microphone, sends, replays or
   * reconnects; a connect attempt still pending is abandoned silently.
   */
  disconnect(): void {
    this.explicitDisconnectEpoch++;
    this.connectAttemptSeq++;
    this.outputVerifySeq++;
    this.pendingGestureClaim = null;
    this.nextConnectClaimPlayback = false;
    this.connectAttemptClaimPlayback = false;
    this.connectHelloInterruptionSeq = null;
    this.connectHelloSentAudioReady = false;
    this.connectInFlight = null;
    this.cancelReconnectPreflight();
    this.sessionHelp = null;
    this.endLocalSessionActivity();
    this.micOffNoticePending = false;
    this.wsClient.close('client_exit', 'user_disconnect');
    this.diagnosticsStore.recordClose({
      code: 1000,
      closeReason: undefined,
      errorCode: undefined,
      protocolCode: 'client_exit',
      reason: 'user_disconnect',
      supportRef: this.wsClient.currentSupportRef ?? undefined,
      initiatingSide: 'client',
      ordinaryIdle: false,
    });
    this.notify();
  }

  /**
   * Deliberate handoff to Chat. Stops capture and local listening, closes the
   * transport (the Hub invalidates any pending approval when the session ends)
   * and clears sensitive captions before the page navigates. Never carries
   * text anywhere and never reconnects.
   */
  prepareChatHandoff(): void {
    this.disconnect();
    this.captions = [];
    this.playbackProactiveMeta = {};
    this.currentProactivePlaybackByTarget = {};
    this.evictedProactiveHighWatermark = null;
    this.proactiveUpdateCaptions = {};
    this.proactiveDigestCaptions = {};
    this.notify();
  }

  /**
   * Clears cached spoken captions for redacted, revoked, or removed proactive
   * Update cards and suppresses any still-in-flight captions for those cards so
   * sensitive text cannot redisplay or fall through to Requests.
   */
  clearProactiveUpdateCaptions(updateIds: readonly string[]): void {
    const idSet = new Set(updateIds.map((id) => id.trim()).filter((id) => id.length > 0));
    if (idSet.size === 0) return;

    let captionsChanged = false;
    const nextCaptions: Record<string, VoiceCaptionEntry> = { ...this.proactiveUpdateCaptions };
    for (const id of idSet) {
      if (id in nextCaptions) {
        delete nextCaptions[id];
        captionsChanged = true;
      }
    }
    if (captionsChanged) {
      this.proactiveUpdateCaptions = nextCaptions;
    }

    let metaChanged = false;
    const nextMeta = { ...this.playbackProactiveMeta };
    for (const [playbackId, meta] of Object.entries(nextMeta)) {
      if (meta.kind === 'proactive_update' && idSet.has(meta.targetId) && !meta.suppressed) {
        nextMeta[playbackId] = { ...meta, suppressed: true };
        metaChanged = true;
      }
    }
    if (metaChanged) {
      this.playbackProactiveMeta = nextMeta;
    }

    if (captionsChanged) {
      this.notify();
    }
  }

  /**
   * Explicitly claims single-device playback ownership for this tab ("Listen here").
   * Never steals focus on remote tabs; if disconnected, opens a session claiming playback.
   */
  claimPlayback(): void {
    if (this.connectionState !== 'connected' && this.refuseWhileAccessCheckNeeded()) return;
    this.audioEngine.unlockPlayback?.();
    const outputRunning =
      typeof this.audioEngine.isOutputRunning !== 'function' ||
      this.audioEngine.isOutputRunning() === true;
    if (this.connectionState === 'connected') {
      const visible = typeof document === 'undefined' || document.visibilityState === 'visible';
      if (this.micState === 'mic_off') {
        this.lastUserHesitating = false;
      }
      if (!outputRunning) {
        this.audioReady = false;
        this.outputInterrupted = visible && !this.awayWhileHidden;
        this.hubAudioReadySyncNeeded = true;
        this.wsClient.sendActivityUpdate(
          visible ? 'active' : 'background',
          this.micState,
          this.currentRoutePath(),
          {
            visible,
            audio_ready: false,
            user_hesitating: this.micState === 'mic_off' ? false : this.lastUserHesitating,
          }
        );
        if (typeof this.audioEngine.resumePlaybackOutput === 'function') {
          const pending = {
            attemptId: this.connectAttemptSeq,
            verifySeq: ++this.outputVerifySeq,
            interruptionSeq: this.outputInterruptionSeq,
            outputVerified: false,
            readySeen: true,
            claimSent: false,
          };
          this.pendingGestureClaim = pending;
          this.verifyOutputRunningAfterGesture(pending);
        }
        return;
      }
      this.wsClient.sendActivityUpdate(
        visible ? 'active' : 'background',
        this.micState,
        this.currentRoutePath(),
        {
          visible,
          audio_ready: visible,
          user_hesitating: this.micState === 'mic_off' ? false : this.lastUserHesitating,
        }
      );
      if (visible) {
        this.hubAudioReadySyncNeeded = false;
      }
      this.audioReady = true;
      if (this.wsClient.continuityGranted) {
        this.wsClient.sendPlaybackClaim('claim');
      }
      return;
    }
    this.audioReady = true;
    if (this.connectionState === 'disconnected') {
      if (this.refuseWhileAccessCheckNeeded()) return;
      void this.connect({ claimPlayback: true });
    } else if (!outputRunning && typeof this.audioEngine.resumePlaybackOutput === 'function') {
      const pending = {
        attemptId: this.connectAttemptSeq,
        verifySeq: ++this.outputVerifySeq,
        interruptionSeq: this.outputInterruptionSeq,
        outputVerified: false,
        readySeen: false,
        claimSent: false,
      };
      this.pendingGestureClaim = pending;
      this.verifyOutputRunningAfterGesture(pending);
    }
  }

  /**
   * Verifies that a playback `AudioContext` that was still suspended after
   * synchronous `unlockPlayback()` actually reaches `'running'` within a
   * bounded timeout before marking `audioReady = true`, claiming playback
   * ownership, or yielding sibling tabs.
   */
  private verifyOutputRunningAfterGesture(pending: {
    attemptId: number;
    verifySeq: number;
    interruptionSeq: number;
    outputVerified: boolean;
    readySeen: boolean;
    claimSent: boolean;
  }): void {
    if (typeof this.audioEngine.resumePlaybackOutput !== 'function') return;
    const disconnectEpoch = this.explicitDisconnectEpoch;
    let timer: ReturnType<typeof setTimeout> | null = null;
    let timedOut = false;
    const resumePromise = Promise.resolve(this.audioEngine.resumePlaybackOutput()).catch(
      () => false
    );
    const bounded = new Promise<boolean>((resolve) => {
      timer = setTimeout(() => {
        timedOut = true;
        timer = null;
        resolve(false);
      }, PLAYBACK_RESUME_TIMEOUT_MS);
      void resumePromise.then((ok) => {
        if (timer !== null) {
          clearTimeout(timer);
          timer = null;
        }
        if (!timedOut) resolve(Boolean(ok));
      });
    });

    void bounded.then((resumed) => {
      if (
        this.pendingGestureClaim !== pending ||
        pending.verifySeq !== this.outputVerifySeq ||
        pending.attemptId !== this.connectAttemptSeq ||
        disconnectEpoch !== this.explicitDisconnectEpoch ||
        this.outputInterruptionSeq !== pending.interruptionSeq
      ) {
        return;
      }
      const running =
        resumed &&
        (typeof this.audioEngine.isOutputRunning !== 'function' ||
          this.audioEngine.isOutputRunning() === true);
      if (!running) {
        this.pendingGestureClaim = null;
        this.audioReady = false;
        if (this.connectionState === 'connected') {
          const visible = typeof document === 'undefined' || document.visibilityState === 'visible';
          this.hubAudioReadySyncNeeded = true;
          this.wsClient.sendActivityUpdate(
            visible ? 'active' : 'background',
            this.micState,
            this.currentRoutePath(),
            {
              visible,
              audio_ready: false,
              user_hesitating: this.micState === 'mic_off' ? false : this.lastUserHesitating,
            }
          );
          if (this.wsClient.appReadinessGranted) {
            this.wsClient.sendAppReadiness(visible, false, this.micState);
          }
        }
        return;
      }
      const visible = typeof document === 'undefined' || document.visibilityState === 'visible';
      if (!visible || this.awayWhileHidden) {
        this.pendingGestureClaim = null;
        return;
      }
      pending.outputVerified = true;
      this.audioReady = true;
      if (this.connectionState !== 'connected') {
        // Timing 1: session.ready has not arrived yet; onReady will complete the claim/handoff.
        return;
      }
      // Timing 2: session.ready already arrived while resume() was pending.
      this.wsClient.sendActivityUpdate('active', this.micState, this.currentRoutePath(), {
        visible: true,
        audio_ready: true,
        user_hesitating: this.micState === 'mic_off' ? false : this.lastUserHesitating,
      });
      this.hubAudioReadySyncNeeded = false;
      this.sendReadiness();
      if (!this.wsClient.continuityGranted || this.continuityDegraded) {
        this.pendingGestureClaim = null;
        return;
      }
      pending.claimSent = true;
      this.wsClient.sendPlaybackClaim('claim');
    });
  }

  /** Alias for claimPlayback() used by unified Listen here controls. */
  claimPlaybackHere(): void {
    this.claimPlayback();
  }

  /** Applies the selected audio output sink when supported; falls back cleanly to system default. */
  async setOutputSink(sinkId: string): Promise<boolean> {
    if (!this.audioEngine.setOutputSink) return false;
    return this.audioEngine.setOutputSink(sinkId);
  }

  /** Returns live proactive.card frames received over WebSocket in this session. */
  getProactiveCards(): readonly ProactiveCardMessage[] {
    return this.proactiveCards;
  }

  /** Returns the latest proactive.digest frame received over WebSocket, if any. */
  getLastProactiveDigest(): ProactiveDigestMessage | null {
    return this.lastProactiveDigest;
  }

  /** Explicitly releases single-device playback ownership and stops local audio. */
  releasePlayback(): void {
    if (this.playbackActive) {
      this.interruptPlayback('playback_lease_released', false);
    }
    if (this.connectionState === 'connected' && this.wsClient.continuityGranted) {
      this.wsClient.sendPlaybackClaim('release');
    }
    this.notify();
  }

  /**
   * Fetches continuity status from GET /api/v1/voice/continuity (with optional
   * X-Voice-Continuation and X-Voice-Device-ID headers). Safe to call on /voice
   * load/reload and immediately after unexpected WS disconnect.
   */
  async refreshContinuityStatus(): Promise<void> {
    const token = ++this.continuityFetchToken;
    const leaseSeq = this.playbackLeaseSeq;
    const headers: Record<string, string> = {};
    const contId = this.continuityStorage.getContinuationId();
    const deviceId = this.continuityStorage.getDeviceId();
    if (contId) headers['X-Voice-Continuation'] = contId;
    if (deviceId) headers['X-Voice-Device-ID'] = deviceId;
    try {
      const res = await apiFetch('/api/v1/voice/continuity', {
        method: 'GET',
        headers,
        suppressAccessDeniedToast: true,
      });
      if (token !== this.continuityFetchToken) return;
      if (res.status === 503) {
        // An ownership message or reconnect that landed during the request is
        // newer than this failure; only a current 503 fails closed.
        if (leaseSeq !== this.playbackLeaseSeq) return;
        this.markPlaybackDegraded();
        this.notify();
        return;
      }
      if (!res.ok) return;
      const body = (await res.json()) as ContinuityStatusResponse | null;
      if (token !== this.continuityFetchToken || !body || typeof body !== 'object') return;
      // An ownership message that landed while this request was in flight
      // is newer than the response's lease snapshot.
      this.applyContinuityStatusResponse(body, leaseSeq === this.playbackLeaseSeq);
    } catch {
      // Best-effort status check; never crash Voice Mode on transient fetch failure.
    }
  }

  /**
   * Starts push-to-talk capture after explicit user activation (pointer hold
   * or focused button Space/Enter). Transitions Mic off -> On device -> Sending.
   */
  async beginPushToTalk(): Promise<void> {
    await this.beginCapture('ptt');
  }

  /** Ends an active push-to-talk hold with an explicit commit or discard disposition. */
  endPushToTalk(reason: InputEndReason, disposition: InputDisposition): void {
    this.stopCapture(reason, disposition);
  }

  /** Starts toggle-talk capture after explicit user activation. */
  async beginToggleTalk(): Promise<void> {
    if (this.isAutoTurnMode()) {
      await this.beginListening();
      return;
    }
    await this.beginCapture('toggle');
  }

  /** Ends an active toggle-talk turn with an explicit commit or discard disposition. */
  endToggleTalk(reason: InputEndReason = 'stop', disposition: InputDisposition = 'commit'): void {
    this.stopCapture(reason, disposition);
  }

  /**
   * Toggles voice capture on or off.
   * - When idle, starts toggle-talk capture (auto-connecting with pre-connect audio buffer).
   * - When active and sending a toggle turn, stops and commits.
   * - When still connecting / acquiring mic, cancels and discards incomplete input.
   */
  async toggleTalk(): Promise<void> {
    if (this.autoListening) {
      // Hands-free: a click while listening finishes the current speech and stops.
      if (this.acquiringMic) this.stopListening('cancel');
      else this.finishListening();
      return;
    }
    if (this.micState !== 'mic_off' || this.acquiringMic) {
      if (this.activeTrigger === 'toggle' && this.inputStartSent) {
        this.stopCapture('stop', 'commit');
      } else {
        this.stopCapture('cancel', 'discard');
      }
      return;
    }
    await this.beginToggleTalk();
  }

  /**
   * Updates the local hotword listening flag (VM-3C seam).
   * Never opens the microphone on its own.
   */
  setLocalListening(active: boolean): void {
    if (this.localListening === active) return;
    this.localListening = active;
    this.notify();
  }

  /** Configures a detector factory at runtime (used by the isolated loopback test shell). */
  setHotwordDetectorFactory(factory: HotwordDetectorFactory | null): void {
    this.hotwordDetectorFactory = factory;
  }

  /** Configures the hotword sensitivity profile ('standard' | 'sensitive' | 'strict'). */
  setHotwordSensitivity(sensitivity: HotwordSensitivity): void {
    if (this.hotwordSensitivity === sensitivity) return;
    this.hotwordSensitivity = sensitivity;
    if (this.hotwordArmed && this.hotwordState === 'waiting' && this.hotwordDetector) {
      // Purge ring/downsampler and advance the window floor atomically with the
      // detector reset so post-switch relative offsets can never map onto stale audio.
      this.rearmDetectionWindow(this.hotwordGeneration);
    }
    this.notify();
  }

  /**
   * Suppresses local hotword detection while an in-page local test replay is
   * playing (+ acoustic tail), purging any locally buffered pre-roll frames.
   */
  setHotwordLocalReplayActive(active: boolean): void {
    if (this.hotwordLocalReplayActive === active) return;
    this.hotwordLocalReplayActive = active;
    const nowMs = Date.now();
    this.hotwordSuppressionGate?.setLocalReplayActive(active, nowMs);
    if (active) {
      this.hotwordRingBuffer?.purge();
      this.hotwordDownsampler?.reset();
    }
  }

  /**
   * Shared hotword toggle invoked by both Live ("Enable hotword on this device" / Stop)
   * and the global toolbar mic button when hotword mode is active.
   */
  async toggleHotword(): Promise<void> {
    if (
      this.hotwordArmed ||
      this.hotwordState === 'preparing' ||
      this.localListening ||
      this.micState !== 'mic_off' ||
      this.acquiringMic
    ) {
      this.disarmHotword('stop');
      return;
    }
    await this.armHotword();
  }

  /**
   * Explicitly arms local hotword detection on this device.
   *
   * Lazy-loads voice-hotword-engine.ts only when invoked, checks exclusive lock
   * support and detector readiness BEFORE requesting microphone permission,
   * acquires one shared microphone stream, and stays strictly local (0 outbound
   * audio frames) until a validated wake fires.
   */
  async armHotword(): Promise<void> {
    if (getEffectiveVoiceMode() !== 'hotword') return;
    if (this.spokenSendsBlocked()) return;
    const phraseState = resolveHotwordPhraseState(getVoicePreferences().hotwordPhrases);
    if (!phraseState.supported) {
      this.hotwordState = 'unavailable';
      this.hotwordArmed = false;
      this.localListening = false;
      this.notify();
      return;
    }
    if (this.hotwordArmed || this.micState !== 'mic_off' || this.acquiringMic) return;
    if (this.refuseWhileAccessCheckNeeded()) return;

    const gen = ++this.hotwordGeneration;
    const token = ++this.captureToken;
    this.acquiringMic = true;
    this.hotwordState = 'preparing';
    this.hotwordNotice = null;
    this.error = null;
    this.micOffReason = null;
    this.errorIsTransientPlayback = false;
    this.activeTrigger = 'hotword';
    this.notify();

    // 1. Lazy-load hotword engine module on first explicit arm.
    let engineMod: Awaited<ReturnType<typeof loadVoiceHotwordEngine>>;
    try {
      engineMod = await loadVoiceHotwordEngine();
    } catch {
      if (gen !== this.hotwordGeneration || token !== this.captureToken) return;
      this.acquiringMic = false;
      this.activeTrigger = null;
      this.hotwordState = 'unavailable';
      this.error = {
        kind: 'unsupported_hardware',
        message: 'Local hotword detector is unavailable in this browser.',
        recoverable: true,
      };
      this.notify();
      return;
    }

    if (gen !== this.hotwordGeneration || token !== this.captureToken) return;

    const factory = this.hotwordDetectorFactory ?? engineMod.getDefaultHotwordDetectorFactory();
    if (!factory) {
      this.acquiringMic = false;
      this.activeTrigger = null;
      this.hotwordState = 'unavailable';
      this.error = {
        kind: 'unsupported_hardware',
        message: 'Local hotword detector is unavailable in this browser.',
        recoverable: true,
      };
      this.notify();
      return;
    }

    // Fail closed BEFORE initializing detector or acquiring the microphone when
    // exclusive cross-tab ownership (Web Locks) cannot be guaranteed.
    const tabFence = new engineMod.HotwordTabFence(
      1500,
      this.hotwordLocks !== undefined ? { locks: this.hotwordLocks } : {}
    );
    if (!tabFence.isSupported) {
      tabFence.dispose();
      this.acquiringMic = false;
      this.activeTrigger = null;
      this.hotwordState = 'unavailable';
      this.error = {
        kind: 'unsupported_hardware',
        message:
          'Local hotword requires browser Web Locks to prevent duplicate tab capture. Use manual activation instead.',
        recoverable: true,
      };
      this.notify();
      return;
    }

    // 2. Initialize detector before opening the mic.
    const detector = factory();
    try {
      await detector.init({
        phrase: phraseState.activePhrase,
        sensitivity: this.hotwordSensitivity,
      });
    } catch (err) {
      tabFence.dispose();
      detector.dispose();
      if (gen !== this.hotwordGeneration || token !== this.captureToken) return;
      this.acquiringMic = false;
      this.activeTrigger = null;
      this.hotwordState = 'unavailable';
      this.error = {
        kind: 'unsupported_hardware',
        message:
          err instanceof Error ? err.message : 'Local hotword detector could not be initialized.',
        recoverable: true,
      };
      this.notify();
      return;
    }

    if (gen !== this.hotwordGeneration || token !== this.captureToken) {
      tabFence.dispose();
      detector.dispose();
      return;
    }

    // 3. Acquire a single shared microphone stream.
    let stream: MediaStream;
    try {
      stream = await this.audioEngine.acquireMicrophone();
    } catch (err) {
      tabFence.dispose();
      detector.dispose();
      if (gen !== this.hotwordGeneration || token !== this.captureToken) return;
      this.acquiringMic = false;
      this.activeTrigger = null;
      const audioErr =
        err instanceof VoiceAudioError
          ? err
          : new VoiceAudioError('unsupported_hardware', String(err));
      this.hotwordState = 'unavailable';
      this.error = {
        kind: audioErr.code === 'permission_denied' ? 'permission_denied' : 'unsupported_hardware',
        message: audioErr.message,
        recoverable: true,
      };
      this.micState = 'mic_off';
      this.notify();
      return;
    }

    if (gen !== this.hotwordGeneration || token !== this.captureToken) {
      tabFence.dispose();
      detector.dispose();
      this.audioEngine.stopMediaStream(stream);
      return;
    }

    // 4. Start one capture worklet feeding the local detector (zero outbound frames).
    const format = this.wsClient.audioFormat;
    const downsampler = new engineMod.PcmTo16kDownsampler(format.sample_rate_hz);
    const ringBuffer = new engineMod.HotwordRingBuffer(25);
    const suppressionGate = new engineMod.HotwordSuppressionGate(400);
    if (this.hotwordLocalReplayActive) {
      suppressionGate.setLocalReplayActive(true, Date.now());
    }

    this.hotwordDetector = detector;
    this.hotwordDownsampler = downsampler;
    this.hotwordRingBuffer = ringBuffer;
    this.hotwordSuppressionGate = suppressionGate;
    this.hotwordTabFence = tabFence;
    this.hotwordCaptureSamples = 0;
    this.hotwordWindowStartSample = 0;
    this.hotwordWindowDroppedSamples = 0;
    this.hotwordPostWakeBuffer = [];
    this.hotwordWasSuppressed = false;
    this.hotwordProcessChain = Promise.resolve();
    this.activeStream = stream;
    this.attachTrackEndedListeners(stream, token);

    let captureSession: VoiceAudioCaptureSession;
    try {
      captureSession = await this.audioEngine.startCaptureWorklet(stream, format, (pcm, meta) => {
        if (gen !== this.hotwordGeneration || token !== this.captureToken) return;
        this.inputMeter.onFrame(pcm, meta?.sourcePeak);
        this.processHotwordFrame(pcm, gen, token, engineMod);
      });
    } catch (err) {
      detector.dispose();
      tabFence.dispose();
      ringBuffer.purge();
      this.audioEngine.stopMediaStream(stream);
      // Check staleness BEFORE clearing instance fields so a late failure from a
      // superseded arm cannot clobber a newer arm's live detector/fence/ring state.
      if (gen !== this.hotwordGeneration || token !== this.captureToken) {
        return;
      }
      if (this.hotwordDetector === detector) this.hotwordDetector = null;
      if (this.hotwordDownsampler === downsampler) this.hotwordDownsampler = null;
      if (this.hotwordRingBuffer === ringBuffer) this.hotwordRingBuffer = null;
      if (this.hotwordSuppressionGate === suppressionGate) this.hotwordSuppressionGate = null;
      if (this.hotwordTabFence === tabFence) this.hotwordTabFence = null;
      this.acquiringMic = false;
      this.activeStream = null;
      this.activeTrigger = null;
      this.hotwordState = 'unavailable';
      this.error = {
        kind: 'unsupported_hardware',
        message: err instanceof Error ? err.message : 'Failed to initialize audio capture.',
        recoverable: true,
      };
      this.notify();
      return;
    }

    if (gen !== this.hotwordGeneration || token !== this.captureToken) {
      captureSession.stop();
      detector.dispose();
      tabFence.dispose();
      ringBuffer.purge();
      return;
    }

    this.acquiringMic = false;
    this.activeCaptureSession = captureSession;
    this.hotwordArmed = true;
    this.hotwordState = 'waiting';
    this.localListening = true;
    this.micState = 'on_device';
    this.startInputMeter(stream, token);
    this.onHotwordTrace?.({
      kind: 'armed',
      atMs: Date.now(),
      phrase: phraseState.activePhrase,
    });
    this.notify();
  }

  /**
   * Synchronously disarms local hotword detection, cancels any in-flight
   * hotword request, purges all local ring buffers, invalidates pending async
   * work via `hotwordGeneration++`, and stops all MediaStreamTracks.
   */
  disarmHotword(
    reason:
      | 'stop'
      | 'mic_off'
      | 'hidden'
      | 'transport_lost'
      | 'mode_change'
      | 'teardown'
      | 'permission_loss'
      | 'unavailable' = 'stop'
  ): void {
    const wasPreparing = this.hotwordState === 'preparing';
    const wasActive =
      this.hotwordArmed ||
      this.localListening ||
      wasPreparing ||
      this.hotwordState === 'waiting' ||
      this.hotwordState === 'listening' ||
      (this.acquiringMic && this.activeTrigger === 'hotword');

    // Invalidate all pending async loads, worker detections, and connects first.
    this.hotwordGeneration++;
    this.captureToken++;
    this.acquiringMic = false;
    this.hotwordNotice = null;
    this.clearTrackEndedListeners();
    this.clearInputMeter();

    this.hotwordRingBuffer?.purge();
    this.hotwordRingBuffer = null;
    this.hotwordPostWakeBuffer.length = 0;
    this.hotwordDownsampler?.reset();
    this.hotwordDownsampler = null;
    this.hotwordSuppressionGate?.reset();
    this.hotwordSuppressionGate = null;
    this.hotwordTabFence?.dispose();
    this.hotwordTabFence = null;
    this.hotwordEndpointer = null;
    this.hotwordDetector?.dispose();
    this.hotwordDetector = null;
    this.hotwordProcessChain = Promise.resolve();

    const captureSession = this.activeCaptureSession;
    const stream = this.activeStream;
    const utteranceId = this.activeUtteranceId;
    const streamId = this.activeInputStreamId;
    const inputStarted = this.inputStartSent;

    this.activeCaptureSession = null;
    this.activeStream = null;
    this.activeUtteranceId = null;
    this.activeInputStreamId = 0;
    this.inputSequence = 0;
    this.inputStartSent = false;
    this.activeTrigger = null;

    if (captureSession) {
      captureSession.stop();
    } else if (stream) {
      this.audioEngine.stopMediaStream(stream);
    }

    if (inputStarted && utteranceId && streamId >= 1 && reason !== 'transport_lost') {
      this.wsClient.sendInputEnd(utteranceId, streamId, 'discard', 'cancel');
    }

    this.hotwordArmed = false;
    this.localListening = false;
    this.micState = 'mic_off';
    this.lastUserHesitating = false;
    this.hotwordState =
      reason === 'unavailable'
        ? 'unavailable'
        : wasPreparing && reason === 'stop'
          ? 'disarmed'
          : wasActive || reason === 'stop' || reason === 'mic_off' || reason === 'permission_loss'
            ? 'stopped'
            : this.hotwordState === 'unavailable'
              ? 'unavailable'
              : 'disarmed';

    if (reason === 'hidden') {
      this.micOffReason = MIC_OFF_REASON_TEXT.hidden ?? null;
    } else if (reason === 'transport_lost') {
      this.micOffReason = MIC_OFF_REASON_TEXT.transport_lost ?? null;
    }

    if (wasActive) {
      this.onHotwordTrace?.({ kind: 'disarmed', atMs: Date.now(), reason });
      if (this.connectionState === 'connected' && reason !== 'transport_lost') {
        this.wsClient.sendActivityUpdate(
          reason === 'hidden' ? 'away' : 'active',
          'mic_off',
          this.currentRoutePath(),
          { user_hesitating: false }
        );
      }
      this.notify();
    }
  }

  private processHotwordFrame(
    pcm: Uint8Array,
    gen: number,
    token: number,
    engineMod: Awaited<ReturnType<typeof loadVoiceHotwordEngine>>
  ): void {
    if (gen !== this.hotwordGeneration || token !== this.captureToken || !this.hotwordArmed) return;
    const sampleCount = pcm.byteLength >> 1;
    const frameStartSample = this.hotwordCaptureSamples;
    this.hotwordCaptureSamples += sampleCount;

    const nowMs = Date.now();
    this.hotwordSuppressionGate?.setPlaybackActive(this.playbackActive, nowMs);

    if (this.hotwordState === 'listening') {
      this.processHotwordListeningFrame(pcm, sampleCount, gen, token);
      return;
    }

    if (this.hotwordState !== 'waiting') return;

    // Suppress detection during assistant playback (+ hangover), chime, or refractory window.
    if (this.hotwordSuppressionGate?.isSuppressed(nowMs)) {
      if (!this.hotwordWasSuppressed) {
        this.hotwordWasSuppressed = true;
        this.hotwordRingBuffer?.purge();
        this.hotwordDownsampler?.reset();
        this.onHotwordTrace?.({ kind: 'suppressed', atMs: nowMs, reason: 'playback_or_chime' });
      }
      return;
    }

    if (this.hotwordWasSuppressed) {
      this.hotwordWasSuppressed = false;
      this.rearmDetectionWindow(gen);
    }

    // Store strictly locally in the bounded D-09 ring buffer (never sent unless post-phrase).
    this.hotwordRingBuffer?.push(pcm, frameStartSample, sampleCount);

    const samples16k = this.hotwordDownsampler?.processPcm16(pcm);
    if (!samples16k || samples16k.length === 0 || !this.hotwordDetector) return;

    const detector = this.hotwordDetector;
    let result: Promise<HotwordDetection | null> | HotwordDetection | null;
    try {
      result = detector.process(samples16k);
    } catch {
      if (gen === this.hotwordGeneration && token === this.captureToken) {
        this.disarmHotword('unavailable');
      }
      return;
    }
    this.recordDetectorDroppedSamples(detector, nowMs);
    if (result && typeof (result as Promise<HotwordDetection | null>).then === 'function') {
      this.hotwordProcessChain = this.hotwordProcessChain
        .then(async () => {
          const hit = await result;
          if (
            hit &&
            gen === this.hotwordGeneration &&
            token === this.captureToken &&
            this.hotwordArmed &&
            this.hotwordState === 'waiting'
          ) {
            await this.handleHotwordDetected(hit, gen, token, engineMod);
          }
        })
        .catch(() => {
          if (gen === this.hotwordGeneration && token === this.captureToken) {
            this.disarmHotword('unavailable');
          }
        });
    } else if (result) {
      const syncHit = result as HotwordDetection;
      this.hotwordProcessChain = this.hotwordProcessChain
        .then(async () => {
          if (
            gen === this.hotwordGeneration &&
            token === this.captureToken &&
            this.hotwordArmed &&
            this.hotwordState === 'waiting'
          ) {
            await this.handleHotwordDetected(syncHit, gen, token, engineMod);
          }
        })
        .catch(() => {
          if (gen === this.hotwordGeneration && token === this.captureToken) {
            this.disarmHotword('unavailable');
          }
        });
    }
  }

  private recordDetectorDroppedSamples(detector: HotwordDetector, nowMs: number): void {
    const dropped = detector.consumeDroppedSamples?.() ?? 0;
    if (dropped > 0) {
      this.hotwordWindowDroppedSamples += dropped;
      this.onHotwordTrace?.({
        kind: 'frames_dropped',
        atMs: nowMs,
        droppedSamples16k: dropped,
        sourceSampleIndex: this.hotwordCaptureSamples,
        sourceSampleRateHz: this.wsClient.audioFormat.sample_rate_hz,
        detectorSampleRateHz: 16000,
      });
    }
  }

  /**
   * Purges local pre-roll buffers, advances the D-09 window floor to the
   * current capture position, resets the downsampler, and resets the detector
   * stream so subsequent wakes can fire cleanly.
   */
  private rearmDetectionWindow(gen: number): void {
    this.hotwordRingBuffer?.purge();
    this.hotwordDownsampler?.reset();
    this.hotwordWindowStartSample = this.hotwordCaptureSamples;
    this.hotwordWindowDroppedSamples = 0;
    const phrase = resolveHotwordPhraseState(getVoicePreferences().hotwordPhrases).activePhrase;
    void this.hotwordDetector?.reset({ phrase, sensitivity: this.hotwordSensitivity }).catch(() => {
      if (gen === this.hotwordGeneration) this.disarmHotword('unavailable');
    });
  }

  private async handleHotwordDetected(
    hit: HotwordDetection,
    gen: number,
    token: number,
    engineMod: Awaited<ReturnType<typeof loadVoiceHotwordEngine>>
  ): Promise<void> {
    if (
      gen !== this.hotwordGeneration ||
      token !== this.captureToken ||
      !this.hotwordArmed ||
      this.hotwordState !== 'waiting'
    ) {
      return;
    }
    if (this.reconnectNeedsPreflight) {
      // A wake must not open a socket after 4401: stop listening and point to Reconnect.
      this.disarmHotword('transport_lost');
      this.refuseWhileAccessCheckNeeded();
      return;
    }

    const nowMs = Date.now();
    // Re-check suppression before acquiring cross-tab exclusive ownership;
    // reset the detector stream so a dropped wake does not leave it inert.
    if (this.hotwordSuppressionGate?.isSuppressed(nowMs)) {
      this.rearmDetectionWindow(gen);
      return;
    }

    // Capture fence locally before await so disarm during grant cannot deref null.
    const fence = this.hotwordTabFence;
    if (!fence || !fence.isSupported) {
      this.rearmDetectionWindow(gen);
      return;
    }

    const claimed = await fence.tryAcquireExclusive(nowMs);
    if (
      !claimed ||
      gen !== this.hotwordGeneration ||
      token !== this.captureToken ||
      !this.hotwordArmed ||
      this.hotwordState !== 'waiting'
    ) {
      if (claimed) fence.release();
      if (!claimed) {
        this.onHotwordTrace?.({
          kind: 'suppressed',
          atMs: Date.now(),
          reason: 'cross_tab_fence',
        });
        if (
          gen === this.hotwordGeneration &&
          token === this.captureToken &&
          this.hotwordArmed &&
          this.hotwordState === 'waiting'
        ) {
          this.rearmDetectionWindow(gen);
        }
      }
      return;
    }

    // Transition immediately to Listening + play one short non-blocking local chime together.
    this.hotwordProcessChain = Promise.resolve();
    this.hotwordState = 'listening';
    this.hotwordNotice = null;
    this.localListening = false;
    this.micState = 'sending';
    this.hotwordRequestElapsedMs = 0;
    this.hotwordSpeechSeen = false;
    this.hotwordFramesSent = 0;
    this.hotwordFirstOutboundLogged = false;
    this.hotwordPostWakeBuffer.length = 0;

    const chime = engineMod.playHotwordChime(nowMs);
    this.hotwordSuppressionGate?.markChime(chime.suppressUntilMs);
    this.hotwordSuppressionGate?.markWake(nowMs, 600);

    // Map detector-reported 16 kHz offsets onto the single capture source sample
    // clock (e.g. 24 kHz). Window-relative detectors add `hotwordWindowStartSample`;
    // capture-absolute detectors are still clamped by `hotwordWindowStartSample`.
    // Fail closed to "now" whenever any frames were dropped in this window so
    // shifted detector offsets can never flush pre-phrase or wake-phrase audio.
    if (this.hotwordDetector) {
      this.recordDetectorDroppedSamples(this.hotwordDetector, nowMs);
    }
    const sourceRateHz = this.wsClient.audioFormat.sample_rate_hz;
    const detectorRateHz = 16000;
    const rateRatio = sourceRateHz / detectorRateHz;
    const baseOffset = hit.sampleClock === 'window_relative' ? this.hotwordWindowStartSample : 0;
    const alignmentReliable = this.hotwordWindowDroppedSamples === 0;

    const rawFloorSample =
      alignmentReliable && hit.phraseStartSample !== undefined
        ? baseOffset + Math.round(hit.phraseStartSample * rateRatio)
        : this.hotwordCaptureSamples;
    const floorSample = Math.max(this.hotwordWindowStartSample, rawFloorSample);
    const rawTargetSample =
      alignmentReliable && hit.phraseEndSample !== undefined
        ? baseOffset + Math.round(hit.phraseEndSample * rateRatio)
        : this.hotwordCaptureSamples;
    // Boundary-safe local ring-buffer slice: NEVER earlier than floorSample
    // (n_phrase_start / window start) and NEVER later than current capture.
    const targetSample = Math.min(
      this.hotwordCaptureSamples,
      Math.max(floorSample, rawTargetSample)
    );

    const wakeSourceSample =
      hit.sampleIndex !== undefined
        ? Math.max(
            this.hotwordWindowStartSample,
            baseOffset + Math.round(hit.sampleIndex * rateRatio)
          )
        : this.hotwordCaptureSamples;
    const normalizedSampleIndex16k = Math.round(wakeSourceSample / rateRatio);

    this.onHotwordTrace?.({
      kind: 'wake',
      atMs: nowMs,
      sampleIndex: normalizedSampleIndex16k,
      sourceSampleIndex: wakeSourceSample,
      detectorSampleIndex: hit.sampleIndex,
      phraseEndSourceSample: targetSample,
      sourceSampleRateHz: sourceRateHz,
      detectorSampleRateHz: detectorRateHz,
      phrase: hit.keyword,
    });
    this.onHotwordTrace?.({
      kind: 'chime',
      atMs: chime.startedAtMs,
      sourceSampleIndex: this.hotwordCaptureSamples,
      sourceSampleRateHz: sourceRateHz,
    });

    const boundaryFrames =
      this.hotwordRingBuffer?.sliceFromBoundary(targetSample, floorSample) ?? [];
    this.hotwordRingBuffer?.purge();

    // Fresh VoiceEndpointer for normal Live end-of-speech completion (NO 3-second truncation).
    this.hotwordEndpointer = new VoiceEndpointer({
      sampleRateHz: this.wsClient.audioFormat.sample_rate_hz,
      ambientCalibrationMs: 0,
      endSilenceMs: 1200,
      minVoicedMs: 300,
      warnMs: LONG_MESSAGE_WARN_MS,
      stopMs: LONG_MESSAGE_STOP_MS,
    });

    this.notify();

    // Open single Live request with trigger: 'hotword'.
    const utteranceId = `utt_${Date.now().toString(36)}_${this.nextUtteranceCounter++}`;
    const streamId = this.nextStreamId++;
    this.activeUtteranceId = utteranceId;
    this.activeInputStreamId = streamId;
    this.inputSequence = 0;
    this.inputStartSent = false;

    const sendBoundaryFrames = (): void => {
      for (const f of boundaryFrames) {
        if (gen !== this.hotwordGeneration || token !== this.captureToken) return;
        this.sendHotwordOutboundFrame(f, streamId);
      }
      const queued = this.hotwordPostWakeBuffer.splice(0, this.hotwordPostWakeBuffer.length);
      for (const f of queued) {
        if (gen !== this.hotwordGeneration || token !== this.captureToken) return;
        this.sendHotwordOutboundFrame(f, streamId);
      }
    };

    if (this.connectionState === 'connected') {
      const started = this.wsClient.sendInputStart(utteranceId, streamId, 'hotword');
      if (!started) {
        this.disarmHotword('transport_lost');
        return;
      }
      this.inputStartSent = true;
      this.wsClient.sendActivityUpdate('talking', 'sending', this.currentRoutePath());
      sendBoundaryFrames();
      return;
    }

    // Buffer post-wake frames only while establishing WS connection.
    for (const f of boundaryFrames) {
      this.hotwordPostWakeBuffer.push(f);
    }
    void this.wsClient
      .connect(this.buildPlaybackCursor())
      .then(() => {
        if (
          gen !== this.hotwordGeneration ||
          token !== this.captureToken ||
          !this.hotwordArmed ||
          this.hotwordState !== 'listening' ||
          this.activeUtteranceId !== utteranceId
        ) {
          this.hotwordPostWakeBuffer.length = 0;
          return;
        }
        const started = this.wsClient.sendInputStart(utteranceId, streamId, 'hotword');
        if (!started) {
          this.disarmHotword('transport_lost');
          return;
        }
        this.inputStartSent = true;
        this.wsClient.sendActivityUpdate('talking', 'sending', this.currentRoutePath());
        sendBoundaryFrames();
      })
      .catch(() => {
        if (gen === this.hotwordGeneration && token === this.captureToken) {
          this.disarmHotword('transport_lost');
        }
      });
  }

  private sendHotwordOutboundFrame(pcm: Uint8Array, streamId: number): boolean {
    if (!this.hotwordFirstOutboundLogged) {
      this.hotwordFirstOutboundLogged = true;
      const sourceRateHz = this.wsClient.audioFormat.sample_rate_hz;
      this.onHotwordTrace?.({
        kind: 'first_outbound',
        atMs: Date.now(),
        sampleIndex: Math.round((this.hotwordCaptureSamples * 16000) / sourceRateHz),
        sourceSampleIndex: this.hotwordCaptureSamples,
        sourceSampleRateHz: sourceRateHz,
        detectorSampleRateHz: 16000,
      });
    }
    const ok = this.wsClient.sendInputFrame(streamId, this.inputSequence++, pcm, false);
    if (ok) {
      this.hotwordFramesSent++;
    } else {
      this.disarmHotword('transport_lost');
    }
    return ok;
  }

  private processHotwordListeningFrame(
    pcm: Uint8Array,
    sampleCount: number,
    gen: number,
    token: number
  ): void {
    const frameMs = (sampleCount * 1000) / this.wsClient.audioFormat.sample_rate_hz;
    this.hotwordRequestElapsedMs += frameMs;

    if (this.inputStartSent && this.activeInputStreamId >= 1) {
      if (!this.sendHotwordOutboundFrame(pcm, this.activeInputStreamId)) return;
    } else {
      if (this.hotwordPostWakeBuffer.length >= MAX_PRECONNECT_FRAMES) {
        this.hotwordPostWakeBuffer.shift();
      }
      this.hotwordPostWakeBuffer.push(pcm.slice());
    }

    const endpointer = this.hotwordEndpointer;
    if (!endpointer) return;
    endpointer.setPlaybackActive(this.playbackActive);
    const events = endpointer.push(pcm);
    for (const ev of events) {
      if (ev.type === 'speech_start') {
        this.hotwordSpeechSeen = true;
      } else if (ev.type === 'speech_end') {
        if (ev.tooShort) {
          this.hotwordNotice = HOTWORD_NO_SPEECH_COPY;
          this.completeHotwordTurn('discard', 'cancel', gen, token);
        } else {
          this.completeHotwordTurn('commit', 'eof', gen, token);
        }
        return;
      } else if (ev.type === 'too_long') {
        this.completeHotwordTurn('discard', 'cancel', gen, token);
        return;
      }
    }

    // Wake alone (silence only) cannot issue a task.
    const HOTWORD_NO_SPEECH_TIMEOUT_MS = 2500;
    if (!this.hotwordSpeechSeen && this.hotwordRequestElapsedMs >= HOTWORD_NO_SPEECH_TIMEOUT_MS) {
      this.hotwordNotice = HOTWORD_NO_SPEECH_COPY;
      this.completeHotwordTurn('discard', 'cancel', gen, token);
    }
  }

  private completeHotwordTurn(
    disposition: InputDisposition,
    reason: InputEndReason,
    gen: number,
    token: number
  ): void {
    if (gen !== this.hotwordGeneration || token !== this.captureToken) return;
    const utteranceId = this.activeUtteranceId;
    const streamId = this.activeInputStreamId;
    const inputStarted = this.inputStartSent;
    const framesSent = this.hotwordFramesSent;

    this.activeUtteranceId = null;
    this.activeInputStreamId = 0;
    this.inputSequence = 0;
    this.inputStartSent = false;
    this.hotwordEndpointer = null;
    this.hotwordPostWakeBuffer.length = 0;

    if (inputStarted && utteranceId && streamId >= 1) {
      const sent = this.wsClient.sendInputEnd(utteranceId, streamId, disposition, reason);
      if (sent && disposition === 'commit') {
        this.diagnosticsStore.recordCaptureCommit();
        this.uncertainUtteranceIds = [...this.uncertainUtteranceIds, utteranceId].slice(
          -MAX_RECEIPTS
        );
        this.newestCommittedUtteranceId = utteranceId;
        this.lastTurnAccepted = false;
      }
    }

    this.onHotwordTrace?.({
      kind: disposition === 'commit' ? 'turn_commit' : 'turn_discard',
      atMs: Date.now(),
      reason,
      framesSent,
    });

    // Return to continuous on-device waiting on the SAME mic stream while armed.
    this.hotwordTabFence?.release();
    if (this.hotwordArmed) {
      this.rearmDetectionWindow(gen);
      this.hotwordState = 'waiting';
      this.localListening = true;
      this.micState = 'on_device';
      if (this.connectionState === 'connected') {
        this.wsClient.sendActivityUpdate('active', 'on_device', this.currentRoutePath());
      }
      this.notify();
    }
  }

  /** Cancels any active capture (e.g. blur, visibility loss, Escape). */
  cancelActiveInput(reason: InputEndReason = 'focus_lost'): void {
    this.stopCapture(reason, 'discard');
  }

  /** Explicit Mic off action: stops capture & local listening while preserving pending replies/cards. */
  micOff(): void {
    if (this.hotwordArmed || (this.acquiringMic && this.activeTrigger === 'hotword')) {
      this.disarmHotword('mic_off');
      const clearedLookup = this.supersedeCheckingLookups();
      if (this.playbackActive) {
        this.interruptPlayback('mic_off');
      } else if (clearedLookup) {
        this.notify();
      }
      return;
    }
    const hadLocal = this.localListening;
    this.localListening = false;
    this.stopCapture('stop', 'discard');
    const clearedLookup = this.supersedeCheckingLookups();
    if (this.playbackActive) {
      this.interruptPlayback('mic_off');
    } else if (hadLocal || clearedLookup) {
      this.notify();
    }
  }

  /** Stops any active audio playback immediately without altering microphone state. */
  stopPlayback(reason = 'user_stop'): void {
    this.manualPlayUnlockSeq++;
    this.wsClient.cancelPendingReadinessAcks();
    if (!this.playbackActive) return;
    this.interruptPlayback(reason);
  }

  /**
   * Interrupts in-flight card playback and aborts any pending recall "checking"
   * reads via session.cancel. Never opens or activates the microphone.
   */
  stopAllCardAndCheckingActivity(reason = 'user_stop', playbackWasStopped = false): void {
    let changed = false;
    if (this.interruptActiveCardPlays()) {
      changed = true;
    }
    if (this.supersedeCheckingLookups()) {
      if (!playbackWasStopped && !this.playbackActive && this.connectionState === 'connected') {
        this.wsClient.sendSessionCancel(Math.max(1, this.activePlaybackGeneration), reason);
      }
      changed = true;
    }
    if (changed) {
      this.notify();
    }
  }

  /**
   * Card-local Stop: interrupts ONLY this reply card's active reply playback.
   * Never interrupts unrelated playback, never dismisses queued cards, never aborts
   * unrelated recall lookups, and never changes microphone state.
   */
  stopCardPlayback(messageId: string, reason = 'user_stop'): void {
    let changed = false;
    if (
      this.playbackActive &&
      this.activePlaybackKind === 'reply' &&
      this.activePlaybackMessageIds.includes(messageId)
    ) {
      this.interruptPlayback(reason, false);
      changed = true;
    }
    const prev = this.cardPlayStates[messageId];
    if (prev && (prev.phase === 'preparing' || prev.phase === 'playing')) {
      this.markAttemptSuperseded(prev.attemptId);
      this.clearCardPlayTimer(messageId);
      this.setCardPlayState(messageId, {
        phase: 'interrupted',
        attemptId: null,
        failureCount: prev.failureCount,
        message: null,
        canRetry: true,
      });
      changed = true;
    }
    if (changed) {
      this.notify();
    }
  }

  /**
   * Derived from the current ready epoch only: explicit false from the Hub
   * while connected and spoken_confirm_v1 is granted. Absent/true yields null,
   * and the legacy unsupported notice takes precedence (not granted).
   */
  private spokenSendUnavailableNoticeText(): string | null {
    if (this.connectionState !== 'connected') return null;
    if (!this.wsClient.spokenConfirmGranted) return null;
    return this.wsClient.spokenSendVerificationReported === false
      ? SPOKEN_SEND_UNAVAILABLE_COPY
      : null;
  }

  /** True once a ready session lacks spoken_confirm_v1: no send-capable input may start. */
  private spokenSendsBlocked(): boolean {
    return this.connectionState === 'connected' && !this.wsClient.spokenConfirmGranted;
  }

  /**
   * Applies the negotiated spoken_confirm_v1 outcome after session.ready. On a
   * Hub without it, stops any capture or wake listening already opened (no
   * restart, no input.start was sent) and shows a truthful notice.
   */
  private applySpokenSupport(): void {
    if (this.wsClient.spokenConfirmGranted) {
      this.spokenUnsupportedNotice = null;
      return;
    }
    this.spokenUnsupportedNotice = SPOKEN_UNSUPPORTED_COPY;
    if (this.hotwordArmed || this.localListening || this.hotwordState === 'preparing') {
      this.disarmHotword('stop');
    }
    if (this.micState !== 'mic_off' || this.acquiringMic) {
      this.stopCapture('cancel', 'discard');
    }
  }

  private async beginCapture(trigger: InputTrigger): Promise<void> {
    // Block activation when the saved mode is currently unavailable (e.g. hotword without detector).
    if (getEffectiveVoiceMode() === null) return;
    if (this.micState !== 'mic_off' || this.acquiringMic) return;
    if (this.spokenSendsBlocked()) return;
    if (this.refuseWhileAccessCheckNeeded()) return;

    const token = ++this.captureToken;
    this.audioReady = true;
    this.nextConnectClaimPlayback = true;
    const hadError = this.error !== null;
    this.error = null;
    this.micOffReason = null;
    this.errorIsTransientPlayback = false;
    this.acquiringMic = true;
    this.activeTrigger = trigger;

    // Barge-in: flush active playback immediately on user activation.
    const interruptedCards = this.interruptActiveCardPlays();
    const clearedLookup = this.supersedeCheckingLookups();
    if (this.playbackActive && this.activePlaybackGeneration >= 1) {
      this.interruptPlayback(trigger === 'toggle' ? 'user_toggle_barge_in' : 'user_ptt_barge_in');
    } else if (hadError || interruptedCards || clearedLookup) {
      this.notify();
    }

    // 1. Acquire microphone locally first -> On device (no outbound frames yet).
    let stream: MediaStream;
    try {
      stream = await this.audioEngine.acquireMicrophone();
    } catch (err) {
      if (token !== this.captureToken) return;
      this.acquiringMic = false;
      const audioErr =
        err instanceof VoiceAudioError
          ? err
          : new VoiceAudioError('unsupported_hardware', String(err));
      this.error = {
        kind: audioErr.code === 'permission_denied' ? 'permission_denied' : 'unsupported_hardware',
        message: audioErr.message,
        recoverable: true,
      };
      this.activeTrigger = null;
      this.micState = 'mic_off';
      this.notify();
      return;
    }

    // Guard against cancellation/release/blur while getUserMedia was pending
    // BEFORE clearing acquiringMic, so a stale callback cannot clear the lock
    // held by a newer activation's in-flight getUserMedia.
    if (token !== this.captureToken) {
      this.audioEngine.stopMediaStream(stream);
      return;
    }

    this.acquiringMic = false;

    this.activeStream = stream;
    this.attachTrackEndedListeners(stream, token);
    this.micState = 'on_device';
    this.diagnosticsStore.recordMicGesture();
    this.notify();

    // 2. Start capture worklet (buffering into bounded local PCM ring buffer)
    //    concurrently with wsClient.connect() so the start of speech is preserved
    //    while connection setup is in flight.
    const preConnectBuffer: Uint8Array[] = [];
    this.preConnectBuffer = preConnectBuffer;

    const connectPromise = this.wsClient.connect(this.buildPlaybackCursor());
    // Prevent unhandled rejections if worklet fails or capture is cancelled before connect settles.
    connectPromise.catch(() => {});

    this.startInputMeter(stream, token);

    let captureSession: VoiceAudioCaptureSession;
    try {
      captureSession = await this.audioEngine.startCaptureWorklet(
        stream,
        this.wsClient.audioFormat,
        (pcm, meta) => {
          if (token !== this.captureToken) return;
          this.diagnosticsStore.recordFirstCaptureFrame();
          this.inputMeter.onFrame(pcm, meta?.sourcePeak);
          if (this.micState === 'sending' && this.inputStartSent) {
            const sent = this.wsClient.sendInputFrame(
              this.activeInputStreamId,
              this.inputSequence++,
              pcm,
              false
            );
            if (!sent) {
              this.stopCapture('transport_lost', 'discard');
            }
          } else if (this.micState === 'on_device') {
            if (preConnectBuffer.length >= MAX_PRECONNECT_FRAMES) {
              preConnectBuffer.shift();
            }
            preConnectBuffer.push(pcm.slice());
          }
        }
      );

      if (token !== this.captureToken) {
        captureSession.stop();
        preConnectBuffer.length = 0;
        return;
      }

      this.activeCaptureSession = captureSession;
    } catch (err) {
      preConnectBuffer.length = 0;
      if (token !== this.captureToken) {
        this.audioEngine.stopMediaStream(stream);
        return;
      }
      this.stopCapture('cancel', 'discard');
      this.error = {
        kind: 'unsupported_hardware',
        message: err instanceof Error ? err.message : 'Failed to initialize audio capture.',
        recoverable: true,
      };
      this.notify();
      return;
    }

    // 3. Await WebSocket session ready.
    try {
      await connectPromise;
    } catch (err) {
      preConnectBuffer.length = 0;
      if (token !== this.captureToken) {
        return;
      }
      this.stopCapture('transport_lost', 'discard');
      if (!this.error) {
        this.error = {
          kind: 'transport',
          message: err instanceof Error ? err.message : 'Voice connection unavailable.',
          recoverable: true,
        };
        this.notify();
      }
      return;
    }

    // Guard against release/cancel while WS connect was in flight.
    if (token !== this.captureToken) {
      preConnectBuffer.length = 0;
      return;
    }

    // 4. Send input.start with the active trigger, flush pre-connect buffer, and enter Sending.
    const utteranceId = `utt_${Date.now().toString(36)}_${this.nextUtteranceCounter++}`;
    const streamId = this.nextStreamId++;
    this.activeUtteranceId = utteranceId;
    this.activeInputStreamId = streamId;
    this.inputSequence = 0;
    this.inputStartSent = false;

    const started = this.wsClient.sendInputStart(utteranceId, streamId, trigger);
    if (!started) {
      preConnectBuffer.length = 0;
      this.stopCapture('transport_lost', 'discard');
      return;
    }

    this.inputStartSent = true;
    this.micState = 'sending';

    const buffered = preConnectBuffer.splice(0, preConnectBuffer.length);
    for (const frame of buffered) {
      if (token !== this.captureToken) return;
      const sent = this.wsClient.sendInputFrame(streamId, this.inputSequence++, frame, false);
      if (!sent) {
        this.stopCapture('transport_lost', 'discard');
        return;
      }
    }

    this.wsClient.sendActivityUpdate('talking', 'sending', this.currentRoutePath());
    this.notify();
  }

  /**
   * Single idempotent teardown path for all stop/cancel/interrupt triggers.
   * Synchronously transitions micState -> mic_off, discards any pre-connect
   * buffered audio, and releases all MediaStreamTracks.
   */
  stopCapture(reason: InputEndReason, disposition: InputDisposition): void {
    if (this.hotwordArmed || (this.acquiringMic && this.activeTrigger === 'hotword')) {
      this.disarmHotword(reason === 'transport_lost' ? 'transport_lost' : 'stop');
      return;
    }
    if (this.autoListening) {
      if (disposition === 'commit' && reason !== 'cancel' && reason !== 'transport_lost') {
        this.finishListening();
      } else {
        this.stopListening(
          reason === 'transport_lost' ? 'transport_lost' : reason === 'stop' ? 'mic_off' : 'cancel'
        );
      }
      return;
    }
    const hadActivity =
      this.micState !== 'mic_off' ||
      this.acquiringMic ||
      this.activeCaptureSession !== null ||
      this.activeStream !== null;

    // Advance token first so any in-flight getUserMedia/worklet/connect promise discards its work.
    this.captureToken++;
    this.acquiringMic = false;
    this.clearTrackEndedListeners();
    this.clearInputMeter();
    this.preConnectBuffer.length = 0;

    const captureSession = this.activeCaptureSession;
    const stream = this.activeStream;
    const utteranceId = this.activeUtteranceId;
    const streamId = this.activeInputStreamId;
    const inputStarted = this.inputStartSent;

    this.activeCaptureSession = null;
    this.activeStream = null;
    this.activeUtteranceId = null;
    this.activeInputStreamId = 0;
    this.inputSequence = 0;
    this.inputStartSent = false;
    this.activeTrigger = null;
    this.micState = 'mic_off';
    this.lastUserHesitating = false;

    // Immediately stop every MediaStreamTrack and disconnect worklet nodes.
    if (captureSession) {
      captureSession.stop();
    } else if (stream) {
      this.audioEngine.stopMediaStream(stream);
    }

    // Send input.end + activity.update when the transport is still open.
    if (inputStarted && utteranceId && streamId >= 1 && reason !== 'transport_lost') {
      const effectiveDisposition: InputDisposition = reason === 'cancel' ? 'discard' : disposition;
      const sent = this.wsClient.sendInputEnd(utteranceId, streamId, effectiveDisposition, reason);
      if (sent && effectiveDisposition === 'commit') {
        this.diagnosticsStore.recordCaptureCommit();
        this.uncertainUtteranceIds = [...this.uncertainUtteranceIds, utteranceId].slice(
          -MAX_RECEIPTS
        );
        this.newestCommittedUtteranceId = utteranceId;
        this.lastTurnAccepted = false;
      }
      this.wsClient.sendActivityUpdate(
        this.awayWhileHidden ? 'away' : 'active',
        'mic_off',
        this.currentRoutePath(),
        { user_hesitating: false }
      );
    }

    if (hadActivity) {
      this.notify();
    }
  }

  // ---------------------------------------------------------------------------
  // Hands-free turn detection: one listening session, many utterances.
  // ---------------------------------------------------------------------------

  /** Automatic turn boundaries apply only to toggle-talk with the preference and experiment on. */
  private isAutoTurnMode(): boolean {
    return (
      getEffectiveVoiceMode() === 'toggle_talk' &&
      getVoiceTurnDetection() === 'auto' &&
      this.autoTurnsEnabled()
    );
  }

  private currentTurnPhase(): VoiceTurnPhase {
    if (!this.autoListening || this.acquiringMic) return 'idle';
    if (this.gate?.isOpen) {
      return (this.endpointer?.trailingSilenceMs ?? 0) > 0 ? 'finalizing' : 'hearing';
    }
    return 'listening';
  }

  private pendingTurnCount(): number {
    return this.uncertainUtteranceIds.length + (this.outbox?.pendingCommits ?? 0);
  }

  /** Committed utterances without a receipt whose delivery cannot be ruled out. */
  get unknownUtteranceIds(): readonly string[] {
    return this.uncertainUtteranceIds;
  }

  /** Utterances known not to have been delivered (discarded locally or rejected by the Hub). */
  get notSentUtteranceIds(): readonly string[] {
    return this.unsentUtteranceIds;
  }

  private markUnsent(utteranceId: string): void {
    this.uncertainUtteranceIds = this.uncertainUtteranceIds.filter((id) => id !== utteranceId);
    if (!this.unsentUtteranceIds.includes(utteranceId)) {
      this.unsentUtteranceIds = [...this.unsentUtteranceIds, utteranceId].slice(-MAX_UNSENT_IDS);
    }
  }

  private ensureOutbox(): VoiceOutbox {
    if (this.outbox && this.gate) return this.outbox;
    const outbox = new VoiceOutbox(
      {
        start: (utteranceId, streamId) =>
          this.wsClient.sendInputStart(utteranceId, streamId, 'toggle'),
        frame: (streamId, sequence, pcm) =>
          this.wsClient.sendInputFrame(streamId, sequence, pcm, false),
        end: (utteranceId, streamId, disposition, reason) =>
          this.wsClient.sendInputEnd(utteranceId, streamId, disposition, reason),
      },
      { now: () => Date.now() }
    );
    outbox.onSent = (op) => this.handleOutboxSent(op);
    outbox.onSendFailure = () => this.handleAutoTransportLoss();
    this.outbox = outbox;
    this.gate = new UtteranceGate(outbox, () => ({
      utteranceId: `utt_${Date.now().toString(36)}_${this.nextUtteranceCounter++}`,
      streamId: this.nextStreamId++,
    }));
    return outbox;
  }

  private handleOutboxSent(op: OutboxOp): void {
    if (op.kind === 'end' && op.disposition === 'commit') {
      this.uncertainUtteranceIds = [...this.uncertainUtteranceIds, op.utteranceId].slice(
        -MAX_RECEIPTS
      );
      this.newestCommittedUtteranceId = op.utteranceId;
      this.lastTurnAccepted = false;
      this.notify();
    }
  }

  /** Re-arms or clears the drain timer, mic-off notice and heartbeat for the current needs. */
  private syncAutoSession(): void {
    const outbox = this.outbox;
    if (outbox && !outbox.isEmpty) {
      const delay = outbox.nextDrainDelayMs();
      if (delay !== null && this.drainTimer === null) {
        this.drainTimer = setTimeout(
          () => {
            this.drainTimer = null;
            outbox.drain();
            this.syncAutoSession();
          },
          Math.max(1, delay)
        );
      }
    } else if (this.drainTimer !== null) {
      clearTimeout(this.drainTimer);
      this.drainTimer = null;
    }

    // The Hub is told the mic is off only after every committed turn has been written.
    if (this.micOffNoticePending && !this.autoListening && (outbox?.isEmpty ?? true)) {
      this.micOffNoticePending = false;
      this.wsClient.sendActivityUpdate(
        this.awayWhileHidden ? 'away' : 'active',
        'mic_off',
        this.currentRoutePath(),
        { user_hesitating: false }
      );
    }

    const needed =
      this.autoSession &&
      (this.autoListening || this.uncertainUtteranceIds.length > 0 || !(outbox?.isEmpty ?? true));
    if (needed && !this.autoListening) {
      this.pendingOnlySince ??= Date.now();
    } else {
      this.pendingOnlySince = null;
    }
    if (!needed) {
      this.autoSession = false;
      if (this.heartbeatTimer !== null) {
        clearInterval(this.heartbeatTimer);
        this.heartbeatTimer = null;
      }
      return;
    }
    if (this.heartbeatTimer === null && this.outbox?.isReady) {
      this.heartbeatTimer = setInterval(
        () => this.sendHeartbeat(),
        Math.max(1000, Math.floor(this.idleTimeoutMs / 3))
      );
    }
  }

  private sendHeartbeat(): void {
    // Pending work alone (mic off) is only worth a bounded keepalive.
    if (
      !this.autoListening &&
      this.pendingOnlySince !== null &&
      Date.now() - this.pendingOnlySince >= PENDING_ONLY_HEARTBEAT_MAX_MS
    ) {
      if (this.heartbeatTimer !== null) clearInterval(this.heartbeatTimer);
      this.heartbeatTimer = null;
      return;
    }
    const micOffOrAway = this.awayWhileHidden || this.micState === 'mic_off';
    if (micOffOrAway) {
      this.lastUserHesitating = false;
    }
    const ok = this.wsClient.sendActivityUpdate(
      this.awayWhileHidden ? 'away' : this.micState === 'sending' ? 'talking' : 'active',
      this.micState,
      this.currentRoutePath(),
      micOffOrAway ? { user_hesitating: false } : undefined
    );
    if (!ok) this.handleAutoTransportLoss();
  }

  private armSilentListeningTimer(): void {
    this.clearSilentListeningTimer();
    this.silentListeningTimer = setTimeout(() => {
      this.silentListeningTimer = null;
      this.stopListening('idle');
    }, SILENT_LISTENING_LIMIT_MS);
  }

  private clearSilentListeningTimer(): void {
    if (this.silentListeningTimer !== null) {
      clearTimeout(this.silentListeningTimer);
      this.silentListeningTimer = null;
    }
  }

  /**
   * Starts one hands-free listening session after an explicit user gesture.
   * The microphone stays open across utterances until Finish, Cancel, or an
   * automatic stop (hidden tab, silence limit, connection loss, overlong message).
   */
  private async beginListening(): Promise<void> {
    if (this.spokenSendsBlocked()) return;
    if (getEffectiveVoiceMode() === null) return;
    if (this.micState !== 'mic_off' || this.acquiringMic || this.autoListening) return;
    if (this.refuseWhileAccessCheckNeeded()) return;

    const token = ++this.captureToken;
    this.audioReady = true;
    this.nextConnectClaimPlayback = true;
    const hadError = this.error !== null;
    this.error = null;
    this.errorIsTransientPlayback = false;
    this.micOffReason = null;
    this.longMessageWarning = false;
    this.acquiringMic = true;
    this.autoListening = true;
    this.autoSession = true;
    this.activeTrigger = 'toggle';
    const outbox = this.ensureOutbox();
    outbox.setReady(false);

    const interruptedCards = this.interruptActiveCardPlays();
    const clearedLookup = this.supersedeCheckingLookups();
    if (this.playbackActive && this.activePlaybackGeneration >= 1) {
      this.interruptPlayback('user_toggle_barge_in');
    } else if (hadError || interruptedCards || clearedLookup) {
      this.notify();
    }

    let stream: MediaStream;
    try {
      stream = await this.audioEngine.acquireMicrophone();
    } catch (err) {
      if (token !== this.captureToken) return;
      this.acquiringMic = false;
      this.autoListening = false;
      const audioErr =
        err instanceof VoiceAudioError
          ? err
          : new VoiceAudioError('unsupported_hardware', String(err));
      this.error = {
        kind: audioErr.code === 'permission_denied' ? 'permission_denied' : 'unsupported_hardware',
        message: audioErr.message,
        recoverable: true,
      };
      this.activeTrigger = null;
      this.micState = 'mic_off';
      this.syncAutoSession();
      this.notify();
      return;
    }

    // A stop that happened while permission was pending releases the device at once.
    if (token !== this.captureToken) {
      this.audioEngine.stopMediaStream(stream);
      return;
    }
    this.acquiringMic = false;
    this.activeStream = stream;
    this.attachTrackEndedListeners(stream, token);
    this.micState = 'on_device';
    this.endpointer = new VoiceEndpointer({
      sampleRateHz: this.wsClient.audioFormat.sample_rate_hz,
      warnMs: LONG_MESSAGE_WARN_MS,
      stopMs: LONG_MESSAGE_STOP_MS,
    });
    this.lastTurnPhase = 'listening';
    this.notify();

    const connectPromise = this.wsClient.connect(this.buildPlaybackCursor());
    connectPromise.catch(() => {});
    this.startInputMeter(stream, token);

    let captureSession: VoiceAudioCaptureSession;
    try {
      captureSession = await this.audioEngine.startCaptureWorklet(
        stream,
        this.wsClient.audioFormat,
        (pcm, meta) => {
          if (token !== this.captureToken) return;
          this.diagnosticsStore.recordFirstCaptureFrame();
          this.inputMeter.onFrame(pcm, meta?.sourcePeak);
          this.processListeningFrame(pcm, token);
        }
      );
      if (token !== this.captureToken) {
        captureSession.stop();
        return;
      }
      this.activeCaptureSession = captureSession;
    } catch (err) {
      if (token !== this.captureToken) {
        this.audioEngine.stopMediaStream(stream);
        return;
      }
      this.stopListening('cancel');
      this.error = {
        kind: 'unsupported_hardware',
        message: err instanceof Error ? err.message : 'Failed to initialize audio capture.',
        recoverable: true,
      };
      this.notify();
      return;
    }
    this.armSilentListeningTimer();

    try {
      await connectPromise;
    } catch (err) {
      if (token !== this.captureToken) return;
      this.stopListening('transport_lost');
      if (!this.error) {
        this.error = {
          kind: 'transport',
          message: err instanceof Error ? err.message : 'Voice connection unavailable.',
          recoverable: true,
        };
        this.notify();
      }
      return;
    }
    if (token !== this.captureToken) return;

    if (!this.wsClient.autoTurnsGranted) {
      // The Hub decides whether automatic turns are allowed; never grant it locally.
      this.stopListening('cancel');
      this.error = {
        kind: 'protocol',
        message: 'Hands-free turn detection is not available on this Hub.',
        recoverable: true,
      };
      this.notify();
      return;
    }
    outbox.setReady(true);
    this.syncAutoSession();
    this.notify();
  }

  /** Runs one captured frame through the endpointer and the single commit authority. */
  private processListeningFrame(pcm: Uint8Array, token = this.captureToken): void {
    const endpointer = this.endpointer;
    const gate = this.gate;
    const outbox = this.outbox;
    if (
      token !== this.captureToken ||
      !endpointer ||
      !gate ||
      !outbox ||
      !this.autoListening ||
      this.micState === 'mic_off'
    ) {
      return;
    }

    endpointer.setPlaybackActive(this.playbackActive);
    const events = endpointer.push(pcm);
    let startedThisFrame = false;
    for (const ev of events) {
      if (ev.type === 'speech_start') {
        startedThisFrame = true;
        this.handleSpeechStart(ev);
      }
    }
    if (!startedThisFrame && gate.isOpen && !gate.append(pcm)) {
      this.failOpenUtterance('backlog_overflow');
      return;
    }
    for (const ev of events) {
      if (ev.type === 'speech_end') {
        this.handleSpeechEnd(ev.tooShort);
      } else if (ev.type === 'long_warning') {
        this.longMessageWarning = true;
        this.notify();
      } else if (ev.type === 'too_long') {
        this.failOpenUtterance('too_long');
        return;
      }
    }
    if (gate.isOpen && this.checkWallClockLength()) return;
    if (token !== this.captureToken || !this.autoListening) return;
    const hesitating = gate.isOpen || (endpointer.currentSegmentMs ?? 0) > 0;
    if (hesitating !== this.lastUserHesitating) {
      this.lastUserHesitating = hesitating;
      const visible =
        typeof document !== 'undefined' ? document.visibilityState === 'visible' : true;
      this.wsClient.sendActivityUpdate(
        hesitating ? 'talking' : 'active',
        this.micState,
        this.currentRoutePath(),
        {
          visible,
          audio_ready: visible && this.audioReady,
          user_hesitating: hesitating,
        }
      );
    }
    const phase = this.currentTurnPhase();
    if (phase !== this.lastTurnPhase) {
      this.lastTurnPhase = phase;
      this.notify();
    }
  }

  private handleSpeechStart(ev: Extract<EndpointerEvent, { type: 'speech_start' }>): void {
    const gate = this.gate;
    if (!gate || gate.isOpen) return;
    this.clearSilentListeningTimer();
    this.interruptActiveCardPlays();
    this.supersedeCheckingLookups();
    if (this.playbackActive && this.activePlaybackGeneration >= 1) {
      this.interruptPlayback('user_barge_in');
    }
    gate.begin(ev.frames);
    this.segmentWallStartMs = Date.now();
    this.longMessageWarning = false;
    this.micState = 'sending';
    this.lastTurnPhase = this.currentTurnPhase();
    this.notify();
    if (this.outbox && this.outbox.pendingFrames >= 500) {
      this.failOpenUtterance('backlog_overflow');
    }
  }

  private handleSpeechEnd(tooShort: boolean): void {
    const gate = this.gate;
    if (!gate || !gate.isOpen) return;
    if (tooShort) {
      this.recordDiscard(gate.discard('too_short'));
    } else {
      gate.commit('endpoint');
    }
    this.endUtteranceUi();
  }

  private endUtteranceUi(): void {
    this.micState = 'on_device';
    this.longMessageWarning = false;
    this.lastTurnPhase = this.currentTurnPhase();
    this.armSilentListeningTimer();
    this.syncAutoSession();
    this.notify();
  }

  private recordDiscard(result: { utteranceId: string; source: GateSource } | null): void {
    if (result && result.source !== 'too_short') this.markUnsent(result.utteranceId);
  }

  /** Overlong or unsendable audio: discard it unsent and stop listening with a visible reason. */
  private failOpenUtterance(source: 'too_long' | 'backlog_overflow'): void {
    this.stopListening(source);
  }

  /** Wall clock, buffered audio and transport delay all count against the recording limit. */
  private checkWallClockLength(): boolean {
    const media = (this.endpointer?.currentSegmentMs ?? 0) + (this.outbox?.pendingBacklogMs ?? 0);
    const elapsed = Math.max(Date.now() - this.segmentWallStartMs, media);
    if (elapsed >= LONG_MESSAGE_STOP_MS) {
      this.failOpenUtterance('too_long');
      return true;
    }
    if (elapsed >= LONG_MESSAGE_WARN_MS && !this.longMessageWarning) {
      this.longMessageWarning = true;
      this.notify();
    }
    return false;
  }

  /**
   * Finish and stop: commits the current speech exactly once (when it holds
   * enough voiced audio) and then turns the microphone off.
   */
  finishListening(): void {
    const gate = this.gate;
    if (!this.autoListening) return;
    // Audio still held for ambient calibration is classified like any other speech.
    for (const ev of this.endpointer?.flush() ?? []) {
      if (ev.type === 'speech_start') this.handleSpeechStart(ev);
    }
    if (gate?.isOpen) {
      const voicedMs = this.endpointer?.currentVoicedMs ?? 0;
      if (voicedMs >= (this.endpointer?.minVoicedMs ?? 0)) {
        gate.commit('stop');
      } else {
        this.recordDiscard(gate.discard('too_short'));
      }
    }
    this.stopListening('stop', true);
  }

  /**
   * Single teardown for a hands-free listening session. Uncommitted audio is
   * discarded and every pending callback is invalidated; already committed
   * turns keep draining so they are not lost.
   */
  private stopListening(source: GateSource, afterFinish = false): void {
    if (!this.autoListening) return;
    this.captureToken++;
    this.acquiringMic = false;
    this.clearTrackEndedListeners();
    this.clearInputMeter();
    this.clearSilentListeningTimer();

    const captureSession = this.activeCaptureSession;
    const stream = this.activeStream;
    this.activeCaptureSession = null;
    this.activeStream = null;
    if (captureSession) {
      captureSession.stop();
    } else if (stream) {
      this.audioEngine.stopMediaStream(stream);
    }

    if (!afterFinish) {
      this.recordDiscard(this.gate?.discard(source) ?? null);
    }
    // Before the Hub connection is ready nothing queued has been written, and a
    // later session must never inherit it: settle those commits as not sent.
    if (source === 'transport_lost' || (this.outbox && !this.outbox.isReady)) {
      this.dropUnwrittenWork();
    }

    this.autoListening = false;
    this.activeTrigger = null;
    this.micState = 'mic_off';
    this.lastUserHesitating = false;
    this.endpointer = null;
    this.longMessageWarning = false;
    this.lastTurnPhase = 'idle';
    this.micOffReason = MIC_OFF_REASON_TEXT[source] ?? null;
    this.micOffNoticePending = source !== 'transport_lost';
    this.syncAutoSession();
    this.notify();
  }

  /** After transport loss nothing can be written: unwritten commits were provably not sent. */
  private dropUnwrittenWork(): void {
    const outbox = this.outbox;
    if (!outbox) return;
    for (const id of outbox.pendingCommitIds()) this.markUnsent(id);
    outbox.clear();
    this.micOffNoticePending = false;
  }

  /** Connection lost or a write failed: stop visibly, never resume without a new gesture. */
  private handleAutoTransportLoss(): void {
    if (this.autoListening) {
      this.stopListening('transport_lost');
    } else {
      this.dropUnwrittenWork();
      this.syncAutoSession();
      this.notify();
    }
  }

  private resetAutoState(): void {
    this.outbox?.clear();
    this.outbox = null;
    this.gate = null;
    this.endpointer = null;
    this.autoListening = false;
    this.autoSession = false;
    this.lastUserHesitating = false;
    this.micOffNoticePending = false;
    this.longMessageWarning = false;
    this.unsentUtteranceIds = [];
    if (this.drainTimer !== null) clearTimeout(this.drainTimer);
    this.drainTimer = null;
    if (this.heartbeatTimer !== null) clearInterval(this.heartbeatTimer);
    this.heartbeatTimer = null;
    this.clearSilentListeningTimer();
  }

  /** Marks a reply card as displayed once when rendered by <scion-page-voice>. */
  markCardDisplayed(messageId: string): void {
    // Never send displayed frames for read-only hydrated history cards.
    if (this.hydratedHistoryReplyIds.has(messageId)) return;
    if (this.displayedCardIds.has(messageId)) return;
    // Only remember the card once the Hub accepted it; a disconnected page retries on connect.
    if (this.wsClient.sendCardAction(messageId, 'displayed')) {
      this.displayedCardIds.add(messageId);
      this.diagnosticsStore.recordReplyCardRendered();
    }
  }

  /**
   * Selects a reply card for playback:
   * - Guards repeat taps while preparing and enforces active-capture vs idle-mic rules.
   * - Immediately transitions the card to "Preparing audio…" with a polite announcement.
   * - Supersedes any other in-flight card play and flushes stale local playback.
   * - Handles disconnected / write-false states promptly without activating the mic.
   */
  selectCard(messageId: string, rendition?: RenditionKind): void {
    if (this.hydratedHistoryReplyIds.has(messageId)) return;
    if (this.dismissedCardIds.has(messageId)) return;

    const card = this.replyCards.find((c) => c.message_id === messageId);
    const requestedRendition: RenditionKind | null =
      this.wsClient.replyRendererNegotiated && (rendition === 'summary' || rendition === 'full')
        ? rendition
        : null;

    const existing = this.cardPlayStates[messageId];
    if (existing?.phase === 'preparing') {
      // Guard repeat taps on the same rendition; allow switching renditions immediately.
      if (requestedRendition === null || requestedRendition === existing.rendition) {
        return;
      }
    }
    if (existing?.phase === 'refused_forbidden' || existing?.phase === 'refused_unavailable') {
      return;
    }

    if (this.catchupRecap?.status === 'playing') {
      this.clearedRecapIds.add(this.catchupRecap.recapId);
      this.catchupRecap = null;
    }

    this.removeCardFromOfferNotices(messageId);

    // Mic-off replay has no capture path that created the AudioContext inside this
    // gesture; unlock it now, before the reply frames arrive seconds later.
    this.audioReady = true;
    this.audioEngine.unlockPlayback?.();
    if (
      this.connectionState === 'connected' &&
      this.wsClient.continuityGranted &&
      !this.playbackOwner
    ) {
      this.wsClient.sendPlaybackClaim('claim');
    }

    if (this.isCaptureBlockingPlayback()) {
      this.setCardPlayState(messageId, {
        phase: 'refused_capture',
        attemptId: null,
        failureCount: existing?.failureCount ?? 0,
        message: CARD_PLAY_CAPTURE_ACTIVE_COPY,
        canRetry: true,
        rendition: requestedRendition ?? existing?.rendition ?? null,
        announce: CARD_PLAY_CAPTURE_ACTIVE_COPY,
      });
      this.notify();
      return;
    }

    if (this.connectionState !== 'connected') {
      this.setCardPlayState(messageId, {
        phase: 'disconnected',
        attemptId: null,
        failureCount: existing?.failureCount ?? 0,
        message: CARD_PLAY_DISCONNECTED_COPY,
        canRetry: false,
        rendition: requestedRendition ?? existing?.rendition ?? null,
        announce: CARD_PLAY_DISCONNECTED_COPY,
      });
      this.notify();
      return;
    }

    // Mark any prior attempt on this same card superseded (e.g. switching summary <-> full).
    if (existing?.attemptId) {
      this.markAttemptSuperseded(existing.attemptId);
    }

    this.interruptActiveCardPlays(messageId);
    if (this.playbackActive && this.activePlaybackGeneration >= 1) {
      this.interruptPlayback('card_selected', false);
    }

    const attemptId = `pa-${this.nextCardPlayAttemptCounter++}`;
    const sent = this.wsClient.sendCardAction(
      messageId,
      'selected',
      attemptId,
      requestedRendition ?? undefined
    );
    this.diagnosticsStore.recordPlayActionWritten(sent ? 'ok' : 'failed');
    if (!sent) {
      this.setCardPlayState(messageId, {
        phase: 'disconnected',
        attemptId: null,
        failureCount: existing?.failureCount ?? 0,
        message: CARD_PLAY_DISCONNECTED_COPY,
        canRetry: false,
        rendition: requestedRendition ?? existing?.rendition ?? null,
        announce: CARD_PLAY_DISCONNECTED_COPY,
      });
      this.notify();
      return;
    }

    const announceText =
      requestedRendition && card?.has_summary && card.sender
        ? requestedRendition === 'summary'
          ? `Preparing summary from ${card.sender}`
          : `Preparing full reply from ${card.sender}`
        : CARD_PLAY_PREPARING_COPY;

    this.setCardPlayState(messageId, {
      phase: 'preparing',
      attemptId,
      failureCount: existing?.failureCount ?? 0,
      message: CARD_PLAY_PREPARING_COPY,
      canRetry: false,
      rendition: requestedRendition,
      announce: announceText,
    });
    this.armCardPlayTimer(messageId, attemptId);
    this.notify();
  }

  /**
   * Explicitly stops an active grouped catch-up recap via session.cancel.
   * Transitions the recap banner to "stopped" (never "paused") so Hide becomes
   * available only once audio has stopped.
   */
  stopCatchupRecap(): void {
    if (!this.catchupRecap) return;
    this.stoppedRecapIds.add(this.catchupRecap.recapId);
    if (
      this.playbackActive &&
      this.activePlaybackKind === 'catchup_recap' &&
      this.activePlaybackGeneration >= 1
    ) {
      this.catchupRecap = {
        ...this.catchupRecap,
        status: 'stopped',
      };
      this.interruptPlayback('recap_explicit_stop');
      return;
    }
    if (this.catchupRecap.status === 'playing') {
      this.catchupRecap = {
        ...this.catchupRecap,
        status: 'stopped',
      };
      this.notify();
    }
  }

  /**
   * Hides the visual catch-up recap banner locally once audio is no longer
   * playing. Never dismisses or acknowledges underlying source cards.
   */
  hideCatchupRecap(): void {
    if (!this.catchupRecap || this.catchupRecap.status === 'playing') return;
    this.clearedRecapIds.add(this.catchupRecap.recapId);
    this.catchupRecap = null;
    this.notify();
  }

  /**
   * Confirms rendered availability of a playing catch-up recap after the
   * mounted visible Voice page has committed `.catchup-recap-body` to the DOM.
   * Re-verifies capability negotiation, active epoch, foreground visibility sync,
   * and exact `(epoch, recapId, playbackId, generation)` identity match against
   * live controller state before emitting `recap.presented` at most once.
   */
  confirmCatchupRecapPresented(rendered: {
    readonly epoch: number;
    readonly recapId: string;
    readonly playbackId: string;
    readonly generation: number;
    readonly renderedText: string;
  }): boolean {
    if (!this.wsClient.recapPresentAckGranted) return false;
    const liveEpoch = this.wsClient.currentEpoch;
    if (
      this.connectionState !== 'connected' ||
      liveEpoch < 1 ||
      !Number.isInteger(rendered.epoch) ||
      rendered.epoch !== liveEpoch
    ) {
      return false;
    }
    if (typeof document !== 'undefined' && document.visibilityState !== 'visible') {
      return false;
    }
    if (!this.lastSentVisible) {
      return false;
    }
    const recap = this.catchupRecap;
    if (!recap || recap.status !== 'playing') return false;
    if (this.clearedRecapIds.has(recap.recapId) || this.stoppedRecapIds.has(recap.recapId)) {
      return false;
    }
    const renderedTrimmed = rendered.renderedText.trim();
    const expectedTrimmed = recap.text.trim();
    if (!renderedTrimmed || !expectedTrimmed || renderedTrimmed !== expectedTrimmed) {
      return false;
    }
    if (
      recap.epoch === undefined ||
      recap.epoch !== rendered.epoch ||
      recap.recapId !== rendered.recapId ||
      !recap.playbackId ||
      recap.playbackId !== rendered.playbackId ||
      recap.generation === undefined ||
      recap.generation !== rendered.generation
    ) {
      return false;
    }
    if (
      !this.playbackActive ||
      this.activePlaybackKind !== 'catchup_recap' ||
      this.activePlaybackEpoch !== rendered.epoch ||
      this.activePlaybackId !== rendered.playbackId ||
      this.activePlaybackGeneration !== rendered.generation
    ) {
      return false;
    }
    const key = `${rendered.epoch}:${rendered.recapId}:${rendered.playbackId}:${rendered.generation}`;
    if (this.presentedRecapKeys.has(key)) return false;
    const sent = this.wsClient.sendRecapPresented(
      rendered.epoch,
      rendered.recapId,
      rendered.playbackId,
      rendered.generation
    );
    if (sent) {
      this.presentedRecapKeys.add(key);
    }
    return sent;
  }

  /**
   * Stops active local audio immediately (0 ms, works offline) without dismissing
   * any pending replies and without queuing a bulk dismissal on reconnect.
   */
  silenceAudioOnly(): void {
    this.silenceLocalAudio('audio_only');
    this.announceReplyList('Audio stopped.');
    this.notify();
  }

  /**
   * Stops all active Voice readback locally in 0 ms (even offline), cancels
   * pending synthesis/queued auto-play, clears catch-up prompts, and submits a
   * snapshot-scoped bulk dismissal for all authorized pending items as of tap time.
   * Never commits draft input, sends a message, or changes mic/socket state.
   */
  async silenceAndDismissAllPending(): Promise<void> {
    this.silenceLocalAudio('all_pending');
    if (this.bulkDismissState.inFlight) return;

    const pendingCards = this.replyCards.filter((c) => !this.isMessageCompleted(c.message_id));
    const knownReplyIds: string[] = [];
    const knownMessageIds: string[] = [];
    for (const card of pendingCards) {
      knownMessageIds.push(card.message_id);
      const replyId = this.replyIdByMessageId.get(card.message_id);
      if (replyId) knownReplyIds.push(replyId);
    }

    const scope: VoiceBulkDismissScope = {
      actionId: this.generateActionId(),
      mode: 'snapshot',
      asOfRevision: this.maxSeenRevision,
      knownReplyIds,
      knownMessageIds,
    };

    this.bulkDismissState = {
      inFlight: true,
      statusMessage: null,
      unconfirmedCount: 0,
      canRetry: false,
      retryScope: scope,
    };
    this.notify();

    await this.executeBulkDismiss(scope, true);
  }

  /** Retries only the frozen unresolved original scope from a failed or partial bulk dismiss. */
  async retryBulkDismiss(): Promise<void> {
    const scope = this.bulkDismissState.retryScope;
    if (!scope || this.bulkDismissState.inFlight) return;
    this.bulkDismissState = {
      ...this.bulkDismissState,
      inFlight: true,
    };
    this.notify();
    await this.executeBulkDismiss(scope, false);
  }

  /**
   * Hides previously played reply cards from Voice history via
   * POST /api/v1/delegate/interactions/clear-played. Preserves pending replies,
   * original conversations, and Recall completion records.
   */
  async clearPlayed(): Promise<void> {
    if (this.clearPlayedState.inFlight) return;
    const playedCards = this.replyCards.filter((c) => this.isMessageCompleted(c.message_id));
    const knownReplyIds: string[] = [];
    for (const card of playedCards) {
      const replyId = this.replyIdByMessageId.get(card.message_id);
      if (replyId) knownReplyIds.push(replyId);
    }
    const scope: VoiceClearPlayedScope = {
      actionId: this.generateActionId(),
      mode: 'snapshot',
      asOfRevision: this.maxSeenRevision,
      knownReplyIds,
    };
    this.clearPlayedState = {
      inFlight: true,
      statusMessage: null,
      unconfirmedCount: 0,
      canRetry: false,
      retryScope: scope,
    };
    this.notify();
    await this.executeClearPlayed(scope);
  }

  /** Retries only the frozen unresolved original scope from a failed Clear played attempt. */
  async retryClearPlayed(): Promise<void> {
    const scope = this.clearPlayedState.retryScope;
    if (!scope || this.clearPlayedState.inFlight) return;
    this.clearPlayedState = {
      ...this.clearPlayedState,
      inFlight: true,
    };
    this.notify();
    await this.executeClearPlayed(scope);
  }

  /**
   * Dismisses a single pending reply card via HTTP-acked POST /api/v1/delegate/replies/{id}/ack.
   * Never optimistically removes the card on ws.send(); preserves already-completed cards.
   */
  async dismissCard(messageId: string): Promise<void> {
    this.replayOfferedReplyIds.delete(messageId);
    if (this.isMessageCompleted(messageId)) return;
    if (this.dismissingMessageIds.has(messageId)) return;

    const playState = this.cardPlayStates[messageId];
    const isCardPlayingOrPreparing =
      playState?.phase === 'preparing' ||
      playState?.phase === 'playing' ||
      (this.playbackActive &&
        this.activePlaybackKind === 'reply' &&
        this.activePlaybackMessageIds.includes(messageId));
    if (isCardPlayingOrPreparing) {
      this.silenceLocalAudio('audio_only');
    }

    this.dismissingMessageIds.add(messageId);
    if (this.cardDismissErrors[messageId]) {
      const nextErrors = { ...this.cardDismissErrors };
      delete nextErrors[messageId];
      this.cardDismissErrors = nextErrors;
    }
    this.notify();

    let replyId = this.replyIdByMessageId.get(messageId);
    if (!replyId) {
      replyId = await this.resolveReplyIdFromHub(messageId);
    }
    if (!replyId) {
      this.dismissingMessageIds.delete(messageId);
      const errMsg = "Couldn't dismiss reply. Try again.";
      this.cardDismissErrors = { ...this.cardDismissErrors, [messageId]: errMsg };
      this.announceReplyList(errMsg);
      this.notify();
      return;
    }

    try {
      const res = await apiFetch(`/api/v1/delegate/replies/${encodeURIComponent(replyId)}/ack`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ action: 'acknowledged', reason: 'dismissed' }),
        suppressAccessDeniedToast: true,
      });
      if (!res.ok) {
        throw new Error(`ack failed with status ${res.status}`);
      }
      const resp = (await res.json()) as AckReplyResponse;
      this.dismissingMessageIds.delete(messageId);
      const rev =
        typeof resp.revision === 'number' && Number.isFinite(resp.revision)
          ? resp.revision
          : this.maxSeenRevision;
      if (resp.outcome === 'already_completed') {
        const completedAt = resp.first_completed_at || new Date().toISOString();
        this.markMessageFirstCompleted(messageId, completedAt, rev);
        this.announceReplyList('Reply was already played and moved to Previously played.');
        this.applyReplyStateChange({
          revision: rev,
          kind: 'completed',
          completedMessageIds: [messageId],
        });
        this.broadcastReplyStateChange({
          revision: rev,
          kind: 'completed',
          completedMessageIds: [messageId],
        });
      } else {
        this.announceReplyList('Reply dismissed.');
        this.applyReplyStateChange({
          revision: rev,
          kind: 'dismissed',
          dismissedMessageIds: [messageId],
        });
        this.broadcastReplyStateChange({
          revision: rev,
          kind: 'dismissed',
          dismissedMessageIds: [messageId],
        });
      }
    } catch {
      this.dismissingMessageIds.delete(messageId);
      const errMsg = "Couldn't dismiss reply. Try again.";
      this.cardDismissErrors = { ...this.cardDismissErrors, [messageId]: errMsg };
      this.announceReplyList(errMsg);
      this.notify();
    }
  }

  private silenceLocalAudio(scope: SilenceScope): void {
    this.manualPlayUnlockSeq++;
    this.wsClient.cancelPendingReadinessAcks();
    const nextMinGen = this.activePlaybackGeneration + 1;
    this.activePlaybackGeneration = nextMinGen;
    this.audioEngine.flushPlayback(nextMinGen);
    this.wsClient.fencePlaybackGeneration(nextMinGen);

    const prevPlaybackId = this.activePlaybackId;
    const prevPlaybackKind = this.activePlaybackKind;
    const prevPlaybackMessageIds = [...this.activePlaybackMessageIds];
    const wasPlaying = this.playbackActive;

    this.clearPlaybackWatchdog();
    this.playbackActive = false;
    this.cueDrainGeneration = 0;

    if (wasPlaying && prevPlaybackId && !this.supersededPlaybackIds.includes(prevPlaybackId)) {
      this.supersededPlaybackIds.push(prevPlaybackId);
    }

    if (prevPlaybackKind === 'reply') {
      for (const msgId of prevPlaybackMessageIds) {
        this.clearCardPlayTimer(msgId);
        const prev = this.cardPlayStates[msgId];
        if (scope === 'audio_only') {
          this.setCardPlayState(msgId, {
            phase: 'interrupted',
            attemptId: null,
            failureCount: prev?.failureCount ?? 0,
            message: null,
            canRetry: true,
          });
        }
      }
    }
    this.interruptActiveCardPlays();

    if (this.catchupRecap) {
      this.stoppedRecapIds.add(this.catchupRecap.recapId);
      if (scope === 'all_pending') {
        this.clearedRecapIds.add(this.catchupRecap.recapId);
        this.catchupRecap = null;
      } else if (this.catchupRecap.status === 'playing') {
        this.catchupRecap = { ...this.catchupRecap, status: 'stopped' };
      }
    }

    if (scope === 'all_pending') {
      this.catchupNotice = null;
      this.remainderNotices = {};
    }

    if (this.connectionState === 'connected') {
      if (this.wsClient.replyStateV1Granted) {
        this.wsClient.sendSessionSilence(scope);
      } else if (wasPlaying) {
        this.wsClient.sendSessionCancel(nextMinGen, 'user_cancel', prevPlaybackId ?? undefined);
      }
    }
  }

  private async executeBulkDismiss(
    scope: VoiceBulkDismissScope,
    audioWasStopped: boolean
  ): Promise<void> {
    const reqBody: BulkDismissRepliesRequest =
      scope.mode === 'explicit_ids'
        ? {
            action_id: scope.actionId,
            mode: 'explicit_ids',
            as_of_revision: scope.asOfRevision,
            reply_ids: [...(scope.explicitReplyIds ?? [])],
          }
        : {
            action_id: scope.actionId,
            mode: 'snapshot',
            as_of_revision: scope.asOfRevision,
            known_reply_ids: [...scope.knownReplyIds],
          };

    try {
      const res = await apiFetch('/api/v1/delegate/replies/bulk-dismiss', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(reqBody),
        suppressAccessDeniedToast: true,
      });
      if (!res.ok) {
        throw new Error(`bulk-dismiss failed with status ${res.status}`);
      }
      const resp = (await res.json()) as BulkDismissRepliesResponse;
      const rev =
        typeof resp.revision === 'number' && Number.isFinite(resp.revision)
          ? resp.revision
          : this.maxSeenRevision;

      const dismissedMsgIds = new Set<string>(resp.dismissed_message_ids ?? []);
      for (const id of [...(resp.dismissed_ids ?? []), ...(resp.already_dismissed_ids ?? [])]) {
        const msgId = this.messageIdByReplyId.get(id);
        if (msgId) dismissedMsgIds.add(msgId);
      }

      const completedMsgIds = new Set<string>(resp.already_completed_message_ids ?? []);
      for (const id of resp.already_completed_ids ?? []) {
        const msgId = this.messageIdByReplyId.get(id);
        if (msgId) completedMsgIds.add(msgId);
      }

      const dismissedList = Array.from(dismissedMsgIds);
      const completedList = Array.from(completedMsgIds);

      this.applyReplyStateChange({
        revision: rev,
        kind: 'bulk_dismissed',
        dismissedMessageIds: dismissedList,
        completedMessageIds: completedList,
      });
      this.broadcastReplyStateChange({
        revision: rev,
        kind: 'bulk_dismissed',
        dismissedMessageIds: dismissedList,
        completedMessageIds: completedList,
      });

      const unconfirmedIds = Array.isArray(resp.unconfirmed_ids) ? resp.unconfirmed_ids : [];
      const dismissedCount = Math.max(
        (resp.dismissed_ids?.length ?? 0) + (resp.already_dismissed_ids?.length ?? 0),
        dismissedList.length
      );

      if (unconfirmedIds.length > 0) {
        const narrowedScope: VoiceBulkDismissScope = {
          actionId: scope.actionId,
          mode: 'explicit_ids',
          asOfRevision: scope.asOfRevision,
          knownReplyIds: scope.knownReplyIds,
          knownMessageIds: scope.knownMessageIds,
          explicitReplyIds: [...unconfirmedIds],
        };
        const prefix = audioWasStopped ? 'Audio stopped. ' : '';
        const noun = unconfirmedIds.length === 1 ? 'dismissal' : 'dismissals';
        const statusMessage = `${prefix}${dismissedCount} dismissed. ${unconfirmedIds.length} ${noun} unconfirmed.`;
        this.bulkDismissState = {
          inFlight: false,
          statusMessage,
          unconfirmedCount: unconfirmedIds.length,
          canRetry: true,
          retryScope: narrowedScope,
        };
        this.announceReplyList(statusMessage);
      } else {
        if (scope.mode === 'snapshot') {
          this.offscreenPendingCount = 0;
        }
        const prefix = audioWasStopped ? 'Audio stopped. ' : '';
        const replyNoun = dismissedCount === 1 ? 'reply' : 'replies';
        const announcement =
          dismissedCount > 0
            ? `${prefix}${dismissedCount} pending ${replyNoun} dismissed.`
            : audioWasStopped
              ? 'Audio stopped.'
              : 'No pending replies to dismiss.';
        this.bulkDismissState = EMPTY_BULK_DISMISS_STATE;
        this.announceReplyList(announcement);
      }
      this.notify();
    } catch {
      const isOffline =
        this.connectionState !== 'connected' ||
        (typeof navigator !== 'undefined' && navigator.onLine === false);
      const statusMessage = isOffline
        ? audioWasStopped
          ? 'Audio stopped. Offline — pending items were not dismissed.'
          : 'Offline — pending items were not dismissed.'
        : audioWasStopped
          ? 'Audio stopped. Pending dismissals not confirmed.'
          : 'Pending dismissals not confirmed.';
      const unconfirmedCount =
        scope.mode === 'explicit_ids'
          ? (scope.explicitReplyIds?.length ?? 0)
          : Math.max(scope.knownMessageIds.length, scope.knownReplyIds.length);
      this.bulkDismissState = {
        inFlight: false,
        statusMessage,
        unconfirmedCount,
        canRetry: true,
        retryScope: scope,
      };
      this.announceReplyList(statusMessage);
      this.notify();
    }
  }

  private async executeClearPlayed(scope: VoiceClearPlayedScope): Promise<void> {
    const sourceIds =
      scope.mode === 'explicit_ids'
        ? [...(scope.explicitReplyIds ?? [])]
        : [...scope.knownReplyIds];
    const chunks: string[][] = [];
    if (sourceIds.length === 0) {
      chunks.push([]);
    } else {
      for (let i = 0; i < sourceIds.length; i += MAX_REPLY_BATCH_IDS) {
        chunks.push(sourceIds.slice(i, i + MAX_REPLY_BATCH_IDS));
      }
    }

    const allClearedIds: string[] = [];
    const allClearedMsgIds = new Set<string>();
    const allUnconfirmedIds: string[] = [];
    let latestRev = this.maxSeenRevision;

    for (let idx = 0; idx < chunks.length; idx++) {
      const chunk = chunks[idx];
      const reqBody: ClearPlayedRepliesRequest =
        scope.mode === 'explicit_ids'
          ? {
              action_id: scope.actionId,
              mode: 'explicit_ids',
              as_of_revision: scope.asOfRevision,
              reply_ids: chunk,
            }
          : {
              action_id: scope.actionId,
              mode: 'snapshot',
              as_of_revision: scope.asOfRevision,
              known_reply_ids: chunk,
            };

      try {
        const res = await apiFetch('/api/v1/delegate/interactions/clear-played', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(reqBody),
          suppressAccessDeniedToast: true,
        });
        if (!res.ok) {
          throw new Error(`clear-played failed with status ${res.status}`);
        }
        const resp = (await res.json()) as ClearPlayedRepliesResponse;
        if (typeof resp.revision === 'number' && Number.isFinite(resp.revision)) {
          latestRev = Math.max(latestRev, resp.revision);
        }
        for (const id of resp.cleared_ids ?? []) {
          allClearedIds.push(id);
          const msgId = this.messageIdByReplyId.get(id);
          if (msgId) allClearedMsgIds.add(msgId);
        }
        for (const msgId of resp.cleared_message_ids ?? []) {
          allClearedMsgIds.add(msgId);
        }
        for (const id of resp.unconfirmed_ids ?? []) {
          allUnconfirmedIds.push(id);
        }
      } catch {
        const remainingFailedIds = [...allUnconfirmedIds, ...chunks.slice(idx).flat()];
        if (allClearedMsgIds.size > 0) {
          const partialCleared = Array.from(allClearedMsgIds);
          this.applyReplyStateChange({
            revision: latestRev,
            kind: 'played_cleared',
            clearedPlayedMessageIds: partialCleared,
          });
          this.broadcastReplyStateChange({
            revision: latestRev,
            kind: 'played_cleared',
            clearedPlayedMessageIds: partialCleared,
          });
        }
        const statusMessage = "Couldn't clear previously played replies.";
        const retryScope: VoiceClearPlayedScope =
          remainingFailedIds.length > 0 && idx > 0
            ? {
                actionId: scope.actionId,
                mode: 'explicit_ids',
                asOfRevision: scope.asOfRevision,
                knownReplyIds: scope.knownReplyIds,
                explicitReplyIds: remainingFailedIds,
              }
            : scope;
        this.clearPlayedState = {
          inFlight: false,
          statusMessage,
          unconfirmedCount:
            retryScope.mode === 'explicit_ids'
              ? (retryScope.explicitReplyIds?.length ?? 0)
              : retryScope.knownReplyIds.length,
          canRetry: true,
          retryScope,
        };
        this.announceReplyList(statusMessage);
        this.notify();
        return;
      }
    }

    const clearedList = Array.from(allClearedMsgIds);
    this.applyReplyStateChange({
      revision: latestRev,
      kind: 'played_cleared',
      clearedPlayedMessageIds: clearedList,
    });
    this.broadcastReplyStateChange({
      revision: latestRev,
      kind: 'played_cleared',
      clearedPlayedMessageIds: clearedList,
    });

    const clearedCount = Math.max(allClearedIds.length, clearedList.length);
    if (allUnconfirmedIds.length > 0) {
      const narrowedScope: VoiceClearPlayedScope = {
        actionId: scope.actionId,
        mode: 'explicit_ids',
        asOfRevision: scope.asOfRevision,
        knownReplyIds: scope.knownReplyIds,
        explicitReplyIds: [...allUnconfirmedIds],
      };
      const statusMessage = `${clearedCount} cleared. ${allUnconfirmedIds.length} unconfirmed.`;
      this.clearPlayedState = {
        inFlight: false,
        statusMessage,
        unconfirmedCount: allUnconfirmedIds.length,
        canRetry: true,
        retryScope: narrowedScope,
      };
      this.announceReplyList(statusMessage);
    } else {
      const noun = clearedCount === 1 ? 'reply' : 'replies';
      const announcement =
        clearedCount > 0
          ? `${clearedCount} previously played ${noun} cleared.`
          : 'Previously played replies cleared.';
      this.clearPlayedState = EMPTY_CLEAR_PLAYED_STATE;
      this.announceReplyList(announcement);
    }
    this.notify();
  }

  private async resolveReplyIdFromHub(messageId: string): Promise<string | undefined> {
    try {
      const res = await apiFetch('/api/v1/delegate/replies', {
        suppressAccessDeniedToast: true,
      });
      if (!res.ok) return undefined;
      const body = (await res.json()) as ListRepliesResponse;
      if (typeof body.revision === 'number' && body.revision > this.maxSeenRevision) {
        this.maxSeenRevision = body.revision;
      }
      const replies = Array.isArray(body.replies) ? body.replies : [];
      for (const r of replies) {
        if (r?.messageId && r.id) {
          this.recordReplyIdMapping(r.messageId, r.id);
        }
      }
      return this.replyIdByMessageId.get(messageId);
    } catch {
      return undefined;
    }
  }

  private recordReplyIdMapping(messageId: string, replyId: string): void {
    this.replyIdByMessageId.set(messageId, replyId);
    this.messageIdByReplyId.set(replyId, messageId);
  }

  private isMessageCompleted(messageId: string): boolean {
    return (
      this.completedCardIds.has(messageId) || Boolean(this.replyMeta[messageId]?.firstCompletedAt)
    );
  }

  private markMessageFirstCompleted(
    messageId: string,
    completedAtIso?: string,
    revision?: number
  ): void {
    this.settledDuringHydration.add(messageId);
    this.completedCardIds.add(messageId);
    const prev = this.replyMeta[messageId];
    const timestamp = prev?.firstCompletedAt ?? completedAtIso ?? new Date().toISOString();
    this.replyMeta[messageId] = {
      receivedAtMs: prev?.receivedAtMs ?? Date.now(),
      ...(prev?.createdAt ? { createdAt: prev.createdAt } : {}),
      ...(prev?.replyId ? { replyId: prev.replyId } : {}),
      ...(prev?.createdRevision !== undefined ? { createdRevision: prev.createdRevision } : {}),
      orderSeq: prev?.orderSeq ?? this.feedOrderCounter++,
      firstCompletedAt: timestamp,
      ...(revision !== undefined
        ? { updatedRevision: Math.max(prev?.updatedRevision ?? 0, revision) }
        : prev?.updatedRevision !== undefined
          ? { updatedRevision: prev.updatedRevision }
          : {}),
    };
  }

  private announceReplyList(text: string): void {
    this.replyListAnnouncement = {
      seq: this.nextReplyListAnnouncementSeq++,
      text,
    };
  }

  private generateActionId(): string {
    if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
      return crypto.randomUUID();
    }
    return `act-${Date.now()}-${this.actionIdCounter++}`;
  }

  private attachReplyStateChannel(): void {
    if (this.replyStateChannel || typeof BroadcastChannel === 'undefined') return;
    try {
      const ch = new BroadcastChannel(VOICE_REPLY_STATE_CHANNEL);
      ch.onmessage = (event: MessageEvent) => {
        const data = event.data as ReplyStateBroadcastMessage | null;
        if (!data || typeof data !== 'object') return;
        if (data.sourceTabId === this.tabId) return;
        if (this.delegateId && data.delegateId && data.delegateId !== this.delegateId) return;
        this.applyReplyStateChange({
          revision: typeof data.revision === 'number' ? data.revision : 0,
          kind: data.kind,
          dismissedMessageIds: data.dismissedMessageIds,
          completedMessageIds: data.completedMessageIds,
          clearedPlayedMessageIds: data.clearedPlayedMessageIds,
        });
      };
      this.replyStateChannel = ch;
    } catch {
      this.replyStateChannel = null;
    }
  }

  private broadcastReplyStateChange(change: {
    revision: number;
    kind: ReplyStateChangedKind;
    dismissedMessageIds?: readonly string[];
    completedMessageIds?: readonly string[];
    clearedPlayedMessageIds?: readonly string[];
  }): void {
    if (!this.replyStateChannel) return;
    const payload: ReplyStateBroadcastMessage = {
      sourceTabId: this.tabId,
      delegateId: this.delegateId,
      revision: change.revision,
      kind: change.kind,
      ...(change.dismissedMessageIds && change.dismissedMessageIds.length > 0
        ? { dismissedMessageIds: [...change.dismissedMessageIds] }
        : {}),
      ...(change.completedMessageIds && change.completedMessageIds.length > 0
        ? { completedMessageIds: [...change.completedMessageIds] }
        : {}),
      ...(change.clearedPlayedMessageIds && change.clearedPlayedMessageIds.length > 0
        ? { clearedPlayedMessageIds: [...change.clearedPlayedMessageIds] }
        : {}),
    };
    try {
      this.replyStateChannel.postMessage(payload);
    } catch {
      // Ignore closed channel errors.
    }
  }

  private applyReplyStateChange(change: {
    revision: number;
    kind: ReplyStateChangedKind;
    dismissedMessageIds?: readonly string[] | undefined;
    completedMessageIds?: readonly string[] | undefined;
    clearedPlayedMessageIds?: readonly string[] | undefined;
  }): void {
    if (typeof change.revision === 'number' && change.revision > this.maxSeenRevision) {
      this.maxSeenRevision = change.revision;
    }

    const dismissedSet = new Set(change.dismissedMessageIds ?? []);
    const completedSet = new Set(change.completedMessageIds ?? []);
    const clearedSet = new Set(change.clearedPlayedMessageIds ?? []);

    // 1. Apply first completions (write-once; never overwritten by dismissal).
    for (const msgId of completedSet) {
      this.markMessageFirstCompleted(msgId, undefined, change.revision);
      this.dismissingMessageIds.delete(msgId);
      this.removeCardFromOfferNotices(msgId);
      this.replyCards = this.replyCards.map((c) =>
        c.message_id === msgId ? { ...c, playback_state: 'completed' } : c
      );
      if (
        this.playbackActive &&
        this.activePlaybackKind === 'reply' &&
        this.activePlaybackMessageIds.includes(msgId)
      ) {
        const nextMinGen = this.activePlaybackGeneration + 1;
        this.activePlaybackGeneration = nextMinGen;
        this.audioEngine.flushPlayback(nextMinGen);
        this.wsClient.fencePlaybackGeneration(nextMinGen);
        this.clearPlaybackWatchdog();
        this.playbackActive = false;
      }
    }

    // 2. Apply dismissals (never touch already-completed cards).
    if (dismissedSet.size > 0) {
      const activeDismissed =
        this.playbackActive &&
        this.activePlaybackKind === 'reply' &&
        this.activePlaybackMessageIds.some(
          (id) => dismissedSet.has(id) && !this.isMessageCompleted(id)
        );
      if (activeDismissed) {
        const nextMinGen = this.activePlaybackGeneration + 1;
        this.activePlaybackGeneration = nextMinGen;
        this.audioEngine.flushPlayback(nextMinGen);
        this.wsClient.fencePlaybackGeneration(nextMinGen);
        this.clearPlaybackWatchdog();
        this.playbackActive = false;
      }

      const nextCardPlayStates = { ...this.cardPlayStates };
      let playStatesChanged = false;
      const nextDismissErrors = { ...this.cardDismissErrors };
      let errorsChanged = false;

      for (const msgId of dismissedSet) {
        if (this.isMessageCompleted(msgId)) continue;
        this.settledDuringHydration.add(msgId);
        this.dismissedCardIds.add(msgId);
        this.dismissingMessageIds.delete(msgId);
        this.clearCardPlayTimer(msgId);
        if (nextCardPlayStates[msgId]) {
          delete nextCardPlayStates[msgId];
          playStatesChanged = true;
        }
        if (nextDismissErrors[msgId]) {
          delete nextDismissErrors[msgId];
          errorsChanged = true;
        }
        this.removeCardFromOfferNotices(msgId);
        if (this.catchupRecap && this.catchupRecap.messageIds.includes(msgId)) {
          if (
            this.playbackActive &&
            this.activePlaybackKind === 'catchup_recap' &&
            this.activePlaybackGeneration >= 1
          ) {
            const nextMinGen = this.activePlaybackGeneration + 1;
            this.activePlaybackGeneration = nextMinGen;
            this.audioEngine.flushPlayback(nextMinGen);
            this.wsClient.fencePlaybackGeneration(nextMinGen);
            this.clearPlaybackWatchdog();
            this.playbackActive = false;
          }
          this.clearedRecapIds.add(this.catchupRecap.recapId);
          this.catchupRecap = null;
        }
      }

      if (playStatesChanged) this.cardPlayStates = nextCardPlayStates;
      if (errorsChanged) this.cardDismissErrors = nextDismissErrors;
      this.replyCards = this.replyCards.filter(
        (c) => !dismissedSet.has(c.message_id) || this.isMessageCompleted(c.message_id)
      );
    }

    // 3. Apply Clear played (only hides already-completed cards; never touches pending cards).
    if (clearedSet.size > 0) {
      const clearedParentIds = new Set<string>();
      for (const c of this.replyCards) {
        if (clearedSet.has(c.message_id) && this.isMessageCompleted(c.message_id)) {
          const pid = c.reply_to_message_id?.trim();
          if (pid) clearedParentIds.add(pid);
        }
      }
      for (const msgId of clearedSet) {
        if (!this.isMessageCompleted(msgId)) continue;
        this.clearedPlayedMessageIds.add(msgId);
        this.clearCardPlayTimer(msgId);
      }
      this.replyCards = this.replyCards.filter(
        (c) => !(clearedSet.has(c.message_id) && this.isMessageCompleted(c.message_id))
      );
      // Prune hydrated dispatch wrappers whose played replies were all cleared.
      const remainingParentIds = new Set(
        this.replyCards
          .map((c) => c.reply_to_message_id?.trim())
          .filter((id): id is string => Boolean(id))
      );
      this.hydratedDispatches = this.hydratedDispatches.filter(
        (d) => !clearedParentIds.has(d.messageId) || remainingParentIds.has(d.messageId)
      );
    }

    // 4. Narrow any active bulkDismiss retryScope if items settled via another tab / WS.
    if (this.bulkDismissState.retryScope && !this.bulkDismissState.inFlight) {
      const scope = this.bulkDismissState.retryScope;
      if (scope.mode === 'explicit_ids' && scope.explicitReplyIds) {
        const remaining = scope.explicitReplyIds.filter((rid) => {
          const mid = this.messageIdByReplyId.get(rid);
          return !mid || (!this.dismissedCardIds.has(mid) && !this.isMessageCompleted(mid));
        });
        if (remaining.length === 0) {
          this.bulkDismissState = EMPTY_BULK_DISMISS_STATE;
        } else if (remaining.length !== scope.explicitReplyIds.length) {
          this.bulkDismissState = {
            ...this.bulkDismissState,
            unconfirmedCount: remaining.length,
            retryScope: { ...scope, explicitReplyIds: remaining },
          };
        }
      }
    }

    this.notify();
  }

  private reconcileBulkDismissRetryScope(serverReplies: readonly PendingReplyView[]): void {
    const scope = this.bulkDismissState.retryScope;
    if (!scope || this.bulkDismissState.inFlight) return;

    const knownIdSet = new Set(scope.knownReplyIds);
    const knownMsgSet = new Set(scope.knownMessageIds);
    const explicitSet = new Set(scope.explicitReplyIds ?? []);

    const remainingIds: string[] = [];
    for (const r of serverReplies) {
      if (!r?.id || !r.messageId) continue;
      if (scope.mode === 'explicit_ids') {
        if (explicitSet.has(r.id)) remainingIds.push(r.id);
      } else {
        const inSnapshot =
          (typeof r.created_revision === 'number' && r.created_revision <= scope.asOfRevision) ||
          knownIdSet.has(r.id) ||
          knownMsgSet.has(r.messageId);
        if (inSnapshot) remainingIds.push(r.id);
      }
    }

    if (remainingIds.length === 0) {
      this.bulkDismissState = EMPTY_BULK_DISMISS_STATE;
    } else {
      this.bulkDismissState = {
        ...this.bulkDismissState,
        unconfirmedCount: remainingIds.length,
        retryScope: {
          ...scope,
          mode: 'explicit_ids',
          explicitReplyIds: remainingIds,
        },
      };
    }
  }

  private isCaptureBlockingPlayback(): boolean {
    return this.micState === 'sending' || this.inputStartSent || (this.gate?.isOpen ?? false);
  }

  private clearCardPlayTimer(messageId: string): void {
    const timer = this.cardPlayTimers.get(messageId);
    if (timer !== undefined) {
      clearTimeout(timer);
      this.cardPlayTimers.delete(messageId);
    }
  }

  private clearAllCardPlayTimers(): void {
    for (const timer of this.cardPlayTimers.values()) {
      clearTimeout(timer);
    }
    this.cardPlayTimers.clear();
  }

  private markAttemptSuperseded(attemptId: string | null | undefined): void {
    if (!attemptId) return;
    this.supersededAttemptIds.add(attemptId);
    if (this.supersededAttemptIds.size > 128) {
      const first = this.supersededAttemptIds.values().next();
      if (!first.done) this.supersededAttemptIds.delete(first.value);
    }
  }

  private markAttemptFailed(attemptId: string | null | undefined): void {
    if (!attemptId) return;
    this.failedAttemptIds.add(attemptId);
    if (this.failedAttemptIds.size > 128) {
      const first = this.failedAttemptIds.values().next();
      if (!first.done) this.failedAttemptIds.delete(first.value);
    }
    // Never present failed audio as heard: remove any caption bound to this failed attempt.
    if (this.captions.some((c) => c.attemptId === attemptId)) {
      this.captions = this.captions.filter((c) => c.attemptId !== attemptId);
    }
  }

  private armCardPlayTimer(messageId: string, attemptId: string): void {
    this.clearCardPlayTimer(messageId);
    const timer = setTimeout(() => {
      this.cardPlayTimers.delete(messageId);
      const current = this.cardPlayStates[messageId];
      if (!current || current.phase !== 'preparing' || current.attemptId !== attemptId) return;
      this.markAttemptFailed(attemptId);
      this.setCardPlayState(messageId, {
        phase: 'failed',
        attemptId: null,
        failureCount: current.failureCount + 1,
        message: CARD_PLAY_FAILED_COPY,
        canRetry: true,
        announce: CARD_PLAY_FAILED_COPY,
      });
      this.notify();
    }, this.cardPlayTimeoutMs);
    this.cardPlayTimers.set(messageId, timer);
  }

  private setCardPlayState(
    messageId: string,
    next: Omit<VoiceCardPlayState, 'attemptSeq' | 'rendition'> & {
      rendition?: RenditionKind | null;
      announce?: string | null;
    }
  ): void {
    const prev = this.cardPlayStates[messageId];
    const nextEntry: VoiceCardPlayState = {
      phase: next.phase,
      attemptId: next.attemptId,
      attemptSeq: (prev?.attemptSeq ?? 0) + 1,
      failureCount: next.failureCount,
      message: next.message,
      canRetry: next.canRetry,
      rendition: next.rendition !== undefined ? next.rendition : (prev?.rendition ?? null),
    };
    this.cardPlayStates = {
      ...this.cardPlayStates,
      [messageId]: nextEntry,
    };
    if (next.announce) {
      this.cardPlayAnnouncement = {
        seq: this.nextCardPlayAnnouncementSeq++,
        text: next.announce,
        phase: next.phase,
      };
    }
  }

  private interruptActiveCardPlays(excludeMessageId?: string): boolean {
    let changed = false;
    for (const [id, state] of Object.entries(this.cardPlayStates)) {
      if (id === excludeMessageId) continue;
      if (state.phase === 'preparing' || state.phase === 'playing') {
        this.markAttemptSuperseded(state.attemptId);
        this.clearCardPlayTimer(id);
        this.setCardPlayState(id, {
          phase: 'interrupted',
          attemptId: null,
          failureCount: state.failureCount,
          message: null,
          canRetry: true,
        });
        changed = true;
      }
    }
    return changed;
  }

  private clearDisconnectedCardPlayStates(): void {
    for (const [id, state] of Object.entries(this.cardPlayStates)) {
      if (state.phase === 'disconnected') {
        this.clearCardPlayTimer(id);
        this.setCardPlayState(id, {
          phase: 'idle',
          attemptId: null,
          failureCount: state.failureCount,
          message: null,
          canRetry: true,
        });
      }
    }
  }

  private findSinglePreparingCardId(): string | null {
    const preparing = Object.entries(this.cardPlayStates).filter(
      ([, state]) => state.phase === 'preparing'
    );
    return preparing.length === 1 ? preparing[0][0] : null;
  }

  private settleCardPlayPlayingFromReplyStream(): boolean {
    if (this.activePlaybackKind !== 'reply' || this.activePlaybackFirstFrameAccepted) {
      return false;
    }
    this.activePlaybackFirstFrameAccepted = true;
    let changed = false;
    if (this.errorIsTransientPlayback) {
      this.error = null;
      this.errorIsTransientPlayback = false;
      changed = true;
    }
    for (const msgId of this.activePlaybackMessageIds) {
      if (this.dismissedCardIds.has(msgId)) continue;
      const prev = this.cardPlayStates[msgId];
      if (
        this.activePlaybackAttemptId &&
        prev?.attemptId &&
        prev.attemptId !== this.activePlaybackAttemptId
      ) {
        continue;
      }
      const resolvedRendition = this.activePlaybackRendition ?? prev?.rendition ?? null;
      const card = this.replyCards.find((c) => c.message_id === msgId);
      const announceText =
        this.wsClient.replyRendererNegotiated &&
        card?.has_summary &&
        resolvedRendition &&
        card.sender
          ? resolvedRendition === 'summary'
            ? `Playing summary from ${card.sender}`
            : `Playing full reply from ${card.sender}`
          : null;
      this.clearCardPlayTimer(msgId);
      this.setCardPlayState(msgId, {
        phase: 'playing',
        attemptId: prev?.attemptId ?? this.activePlaybackAttemptId,
        failureCount: prev?.failureCount ?? 0,
        message: null,
        canRetry: true,
        rendition: resolvedRendition,
        announce: announceText,
      });
      changed = true;
    }
    return changed;
  }

  private handlePlaybackEnqueueRejected(
    attemptToken: number,
    playbackId: string,
    generation: number,
    err?: unknown
  ): void {
    if (
      !this.playbackActive ||
      attemptToken !== this.playbackAttemptToken ||
      playbackId !== this.activePlaybackId ||
      generation < this.activePlaybackGeneration ||
      this.settledPlaybackAttemptToken === attemptToken
    ) {
      return;
    }
    this.clearPlaybackWatchdog();
    this.settledPlaybackAttemptToken = attemptToken;
    const targetIds = this.activePlaybackKind === 'reply' ? [...this.activePlaybackMessageIds] : [];
    const diagKind = toDiagPlaybackKind(this.activePlaybackKind);
    this.diagnosticsStore.recordPlaybackEnded(diagKind, 'failed');
    this.reportDebugPlayback(diagKind, 'failed', classifyDebugPlaybackEnqueueReason(err));
    if (diagKind !== 'cue' && diagKind !== 'none') {
      this.diagnosticsStore.recordSpeechFailed('browser_playback_failed', 'browser');
    }
    const nextMinGen = generation + 1;
    this.flushPlaybackOutput(nextMinGen);
    this.playbackActive = false;

    const outputSuspended =
      (err instanceof VoiceAudioError && err.code === 'output_suspended') ||
      (typeof this.audioEngine.isOutputRunning === 'function' &&
        this.audioEngine.isOutputRunning() !== true);
    if (outputSuspended) {
      this.pendingGestureClaim = null;
      this.audioReady = false;
      this.hubAudioReadySyncNeeded = true;
      if (this.connectionState === 'connected') {
        const visible = typeof document === 'undefined' || document.visibilityState === 'visible';
        this.wsClient.sendActivityUpdate(
          visible ? 'active' : 'background',
          this.micState,
          this.currentRoutePath(),
          {
            visible,
            audio_ready: false,
            user_hesitating: this.micState === 'mic_off' ? false : this.lastUserHesitating,
          }
        );
        if (this.wsClient.appReadinessGranted) {
          this.wsClient.sendAppReadiness(visible, false, this.micState);
        }
      }
    }

    this.wsClient.ackPlayback(playbackId, generation, this.lastAckedSeq, 'interrupted', 0);
    this.wsClient.sendSessionCancel(generation, 'playback_error', playbackId);
    this.wsClient.fencePlaybackGeneration(nextMinGen);
    if (!this.supersededPlaybackIds.includes(playbackId)) {
      this.supersededPlaybackIds.push(playbackId);
    }

    for (const msgId of targetIds) {
      if (this.dismissedCardIds.has(msgId)) continue;
      const prev = this.cardPlayStates[msgId];
      this.markAttemptFailed(prev?.attemptId ?? this.activePlaybackAttemptId);
      this.clearCardPlayTimer(msgId);
      this.setCardPlayState(msgId, {
        phase: 'failed',
        attemptId: null,
        failureCount: (prev?.failureCount ?? 0) + 1,
        message: CARD_PLAY_FAILED_COPY,
        canRetry: true,
        announce: CARD_PLAY_FAILED_COPY,
      });
    }
    this.notify();
  }

  /** Tears down controller on logout/auth-expiry or tab unload. */
  teardown(reason: VoiceTeardownReason): void {
    this.outputVerifySeq++;
    this.pendingGestureClaim = null;
    if (this.hotwordArmed || (this.acquiringMic && this.activeTrigger === 'hotword')) {
      this.disarmHotword('teardown');
    }
    this.localListening = false;
    this.stopCapture('stop', 'discard');
    this.resetAutoState();
    this.clearPlaybackWatchdog();
    this.flushPlaybackOutput(this.activePlaybackGeneration + 1);
    this.playbackActive = false;

    if (reason === 'account_teardown') {
      this.cancelReconnectPreflight();
      this.debugWire.fence();
      notifyVoiceAccountTeardownListeners();
      this.hydrationToken++;
      this.historyHydrationToken++;
      this.providerHydrationToken++;
      this.hydration = 'idle';
      this.historyHydration = 'idle';
      this.settledDuringHydration.clear();
      this.dismissedCardIds.clear();
      this.completedCardIds.clear();
      this.hydratedHistoryReplyIds.clear();
      this.clearedPlayedMessageIds.clear();
      this.maxSeenRevision = 0;
      this.delegateId = null;
      this.pendingCountKnown = false;
      this.offscreenPendingCount = 0;
      this.hasHydratedOnce = false;
      this.pendingHydrationStaleRetryRev = -1;
      this.historyHydrationStaleRetryRev = -1;
      this.replyIdByMessageId.clear();
      this.messageIdByReplyId.clear();
      this.dismissingMessageIds.clear();
      this.cardDismissErrors = {};
      this.bulkDismissState = EMPTY_BULK_DISMISS_STATE;
      this.clearPlayedState = EMPTY_CLEAR_PLAYED_STATE;
      this.replyListAnnouncement = null;
      this.stopReadinessRenewal();
      this.wsClient.resetSession();
      this.audioEngine.dispose();
      this.replyCards = [];
      this.displayedCardIds.clear();
      this.receipts = [];
      this.uncertainUtteranceIds = [];
      this.newestCommittedUtteranceId = null;
      this.lastTurnAccepted = false;
      this.receiptRecords = [];
      this.hydratedParents = {};
      this.hydratedDispatches = [];
      this.replyMeta = {};
      this.captionMeta = {};
      this.playbackMessageIds = {};
      this.playbackRenditions = {};
      this.playbackAttemptIds = {};
      this.playbackProactiveMeta = {};
      this.currentProactivePlaybackByTarget = {};
      this.evictedProactiveHighWatermark = null;
      this.proactiveUpdateCaptions = {};
      this.proactiveDigestCaptions = {};
      this.supersededAttemptIds.clear();
      this.failedAttemptIds.clear();
      this.clearOfferNotices();
      this.receiptWarnings = {};
      this.catchupRecap = null;
      this.clearedRecapIds.clear();
      this.stoppedRecapIds.clear();
      this.presentedRecapKeys.clear();
      this.captions = [];
      this.resetRecallState();
      this.clearAllCardPlayTimers();
      this.cardPlayStates = {};
      this.cardPlayAnnouncement = null;
      this.memoryStatus = null;
      this.memoryProposals = [];
      this.memoryAnnouncement = '';
      this.invalidatedMemoryEntryIds.clear();
      this.continuityStorage.clearContinuationId();
      this.lastSessionContinuityActive = false;
      this.continuityDegraded = false;
      this.continuationVerified = false;
      this.playbackOwner = true;
      this.playbackActiveElsewhere = false;
      this.playbackLeaseGeneration = 0;
      this.playbackLeaseAnnouncement = '';
      this.playbackMovePending = false;
      this.playbackLeaseSeq++;
      this.unresolvedIntents = [];
      this.replayOfferedReplyIds.clear();
      this.connectAttemptSeq++;
      this.nextConnectClaimPlayback = false;
      this.connectAttemptClaimPlayback = false;
      this.connectHelloInterruptionSeq = null;
      this.connectHelloSentAudioReady = false;
      this.audioReady = false;
      this.continuityFetchToken++;
      this.clearReconcileDeadlineTimer();
      this.error = null;
      this.errorIsTransientPlayback = false;
      this.lastReadySessionId = null;
      this.diagnosticsStore.clear();
      this.diagnosticsStore.setProviderFamily('unknown');
      this.resetPlaybackTracking();
      this.notify();
    } else {
      this.wsClient.close('client_exit', 'unload');
      this.audioEngine.dispose();
      this.playbackAttemptToken++;
      this.playbackFrameCounter.reset();
      this.replyStateChannel?.close();
      this.replyStateChannel = null;
    }
  }

  /** Updates the selected scope on a pending voice save preview card before Save. */
  setMemoryProposalScope(proposalId: string, scope: 'global' | 'project'): void {
    const idx = this.memoryProposals.findIndex((p) => p.proposal.proposal_id === proposalId);
    if (idx < 0) return;
    const target = this.memoryProposals[idx];
    if (target.status !== 'pending' && target.status !== 'error') return;
    const next = [...this.memoryProposals];
    next[idx] = { ...target, selectedScope: scope };
    this.memoryProposals = next;
    this.notify();
  }

  /** Cancels a pending voice save preview card without performing any REST write. */
  cancelMemoryProposal(proposalId: string): void {
    const idx = this.memoryProposals.findIndex((p) => p.proposal.proposal_id === proposalId);
    if (idx < 0) return;
    this.wsClient.sendCancelMemory(proposalId);
    const next = [...this.memoryProposals];
    next[idx] = {
      ...next[idx],
      status: 'canceled',
      statusMessage: 'Not saved — canceled.',
      limitCandidates: undefined,
    };
    this.memoryProposals = next;
    this.notify();
  }

  /**
   * Saves a voice-initiated memory proposal via POST /api/v1/voice/memory.
   * Never falls back to a manual Profile save without `proposal_id` when the
   * server returns `409 proposal_invalidated` or `409 memory_paused`.
   */
  async saveMemoryProposal(
    proposalId: string,
    replaceTarget?: { id: string; revision: number }
  ): Promise<void> {
    const idx = this.memoryProposals.findIndex((p) => p.proposal.proposal_id === proposalId);
    if (idx < 0) return;
    const current = this.memoryProposals[idx];
    if (
      current.status === 'saving' ||
      current.status === 'saved' ||
      current.status === 'canceled'
    ) {
      return;
    }

    this.updateProposal(proposalId, { status: 'saving', statusMessage: undefined });

    const scope = current.selectedScope;
    const p = current.proposal;
    try {
      const resp = await createVoiceMemory({
        kind: p.kind,
        key: p.key,
        value: p.value,
        display_text: p.display_text,
        scope,
        ...(scope === 'project' && p.project_id ? { project_id: p.project_id } : {}),
        proposal_id: p.proposal_id,
        proposal_memory_version: p.proposal_memory_version,
        ...(replaceTarget
          ? { replace_entry_id: replaceTarget.id, replace_revision: replaceTarget.revision }
          : {}),
      });
      this.updateProposal(proposalId, {
        status: 'saved',
        savedEntryId: resp.entry.id,
        statusMessage: undefined,
        limitCandidates: undefined,
      });
      if (this.memoryStatus && resp.memory_version >= this.memoryStatus.memoryVersion) {
        this.memoryStatus = {
          ...this.memoryStatus,
          memoryVersion: resp.memory_version,
        };
      }
      this.memoryAnnouncement = 'Saved to personal memory.';
      this.notify();
    } catch (err) {
      if (isVoiceMemoryApiError(err)) {
        if (err.code === 'proposal_invalidated') {
          // NEVER fall back to a manual Profile save (zero fallback writes).
          this.updateProposal(proposalId, {
            status: 'expired',
            statusMessage: 'This preview expired. Ask Voice to remember it again.',
            limitCandidates: undefined,
          });
          return;
        }
        if (err.code === 'memory_paused') {
          this.updateProposal(proposalId, {
            status: 'paused',
            statusMessage:
              'Memory is paused. Resume it in Profile → Voice → Memory to save new memories.',
            limitCandidates: undefined,
          });
          this.applyPausedPrecedence(this.memoryStatus?.memoryVersion ?? 0);
          return;
        }
        if (err.code === 'memory_limit_reached') {
          this.updateProposal(proposalId, {
            status: 'pending',
            statusMessage:
              "You've reached the 20-memory limit. Choose an entry to replace, or cancel.",
            limitCandidates: err.entries ?? [],
          });
          return;
        }
        if (err.code === 'version_conflict' || err.code === 'replace_target_not_found') {
          this.updateProposal(proposalId, {
            status: 'pending',
            statusMessage: err.message,
            limitCandidates: err.entries ?? current.limitCandidates,
          });
          return;
        }
        this.updateProposal(proposalId, {
          status: 'error',
          statusMessage: err.message,
        });
        return;
      }
      this.updateProposal(proposalId, {
        status: 'error',
        statusMessage: 'Unable to save memory right now.',
      });
    }
  }

  /**
   * Triggers in-session memory re-hydration when `degraded_slow`.
   * Never replays a request or activates the microphone. If memory is already
   * paused, preserves the paused state.
   */
  retryMemory(): void {
    if (this.memoryStatus?.state === 'paused') {
      return;
    }
    if (!this.wsClient.sendRetryMemory()) {
      return;
    }
    if (this.memoryStatus) {
      this.memoryStatus = { ...this.memoryStatus, retrying: true };
      this.notify();
    }
  }

  private updateProposal(proposalId: string, patch: Partial<VoiceMemoryProposalView>): void {
    const idx = this.memoryProposals.findIndex((p) => p.proposal.proposal_id === proposalId);
    if (idx < 0) return;
    const next = [...this.memoryProposals];
    next[idx] = { ...next[idx], ...patch };
    this.memoryProposals = next;
    this.notify();
  }

  private applyPausedPrecedence(version: number): void {
    const nextVersion = Math.max(this.memoryStatus?.memoryVersion ?? 0, version);
    this.memoryStatus = {
      state: 'paused',
      memoryVersion: nextVersion,
      loadedCount: 0,
      savedCount: this.memoryStatus?.savedCount ?? 0,
      retrying: false,
    };
    this.markPendingProposals(
      'paused',
      'Memory is paused. Resume it in Profile → Voice → Memory to save new memories.'
    );
    this.notify();
  }

  private markPendingProposals(status: 'expired' | 'paused', message: string): void {
    let changed = false;
    const next = this.memoryProposals.map((item) => {
      if (item.status === 'pending') {
        changed = true;
        return { ...item, status, statusMessage: message, limitCandidates: undefined };
      }
      return item;
    });
    if (changed) {
      this.memoryProposals = next;
    }
  }

  private invalidateAllVisibleMemoryChips(): void {
    for (const rec of Object.values(this.answerSources)) {
      const used = rec.message.memory_used;
      if (!used) continue;
      for (const ref of used) {
        this.invalidatedMemoryEntryIds.add(ref.entry_id);
      }
    }
  }

  private handleMemoryStatus(msg: MemoryStatusMessage): void {
    if (msg.invalidated_entry_ids) {
      for (const id of msg.invalidated_entry_ids) {
        this.invalidatedMemoryEntryIds.add(id);
      }
    }
    // Monotonic memory_version + paused-precedence ordering:
    // discard stale responses with a lower version, and discard non-paused
    // responses at equal version when Pause has already won.
    if (this.memoryStatus !== null) {
      if (msg.memory_version < this.memoryStatus.memoryVersion) {
        this.notify();
        return;
      }
      if (
        msg.memory_version === this.memoryStatus.memoryVersion &&
        this.memoryStatus.state === 'paused' &&
        msg.state !== 'paused'
      ) {
        this.notify();
        return;
      }
    }
    this.memoryStatus = {
      state: msg.state,
      memoryVersion: msg.memory_version,
      loadedCount: msg.loaded_count,
      savedCount: msg.saved_count,
      retrying: false,
    };
    if (msg.state === 'paused') {
      this.markPendingProposals(
        'paused',
        'Memory is paused. Resume it in Profile → Voice → Memory to save new memories.'
      );
    }
    this.notify();
  }

  private handleMemoryProposal(msg: MemoryProposalMessage): void {
    this.markPendingProposals('expired', 'This preview expired. Ask Voice to remember it again.');
    const view: VoiceMemoryProposalView = {
      proposal: msg,
      selectedScope: msg.scope,
      status: 'pending',
    };
    this.memoryProposals = [view, ...this.memoryProposals].slice(0, 10);
    this.notify();
  }

  private handleMemoryInvalidated(msg: MemoryInvalidatedMessage): void {
    if (msg.invalidated_entry_ids) {
      for (const id of msg.invalidated_entry_ids) {
        this.invalidatedMemoryEntryIds.add(id);
      }
    }
    if (msg.reason === 'cleared') {
      this.invalidateAllVisibleMemoryChips();
    }
    const currentVersion = this.memoryStatus?.memoryVersion ?? 0;
    if (msg.memory_version >= currentVersion) {
      if (msg.reason === 'paused') {
        this.applyPausedPrecedence(msg.memory_version);
        return;
      }
      if (this.memoryStatus) {
        this.memoryStatus = {
          ...this.memoryStatus,
          memoryVersion: msg.memory_version,
        };
      }
      this.markPendingProposals('expired', 'This preview expired. Ask Voice to remember it again.');
    }
    this.notify();
  }

  private readonly handleSseVoiceMemoryUpdated = (e: Event): void => {
    const rawDetail = (e as CustomEvent<Record<string, unknown>>).detail;
    if (!rawDetail || typeof rawDetail !== 'object') return;
    const payload =
      rawDetail.data && typeof rawDetail.data === 'object'
        ? (rawDetail.data as Record<string, unknown>)
        : rawDetail;
    const version = typeof payload.memory_version === 'number' ? payload.memory_version : 0;
    const reason = typeof payload.reason === 'string' ? payload.reason : '';

    if (reason === 'paused') {
      if (this.memoryStatus === null || version < this.memoryStatus.memoryVersion) {
        return;
      }
      this.applyPausedPrecedence(version);
      return;
    }

    if (
      reason === 'forgotten' ||
      reason === 'deleted' ||
      reason === 'updated' ||
      reason === 'access_changed' ||
      reason === 'cleared'
    ) {
      this.invalidateAllVisibleMemoryChips();
      this.notify();
    }
  };

  /** Removes global window/document listeners (used in unit tests). */
  destroyForTests(): void {
    this.teardown('account_teardown');
    this.unsubscribeDebugExplicitStart();
    this.continuityStorage.destroy();
    this.detachGlobalListeners();
    this.replyStateChannel?.close();
    this.replyStateChannel = null;
  }

  private currentRoutePath(): string {
    if (typeof window !== 'undefined' && window.location?.pathname) {
      return window.location.pathname;
    }
    return '/voice';
  }

  /** Settles the committed turn a receipt belongs to; the oldest pending turn when it names none. */
  private resolveCommittedTurn(msg: ToolResultMessage): void {
    // C3 post-W6 guard: non-speech receipts (manual dispatches
    // carrying action_id or drf_/cmp_req_ request_id) must never pop an
    // unrelated speech utterance from uncertainUtteranceIds when utterance_id is absent.
    if (!msg.utterance_id) {
      if (
        msg.action_id ||
        msg.request_id.startsWith('drf_') ||
        msg.request_id.startsWith('cmp_req_')
      ) {
        return;
      }
    }
    const idx = msg.utterance_id ? this.uncertainUtteranceIds.indexOf(msg.utterance_id) : 0;
    if (idx < 0 || this.uncertainUtteranceIds.length === 0) return;
    const settledId = this.uncertainUtteranceIds[idx];
    this.uncertainUtteranceIds = this.uncertainUtteranceIds.filter((_, i) => i !== idx);
    this.syncAutoSession();
    // Only a receipt for the newest committed turn can speak for "the last message".
    if (settledId === this.newestCommittedUtteranceId) {
      this.lastTurnAccepted = hasMatchingCommittedReceipt(msg.request_id, [msg]);
    }
  }

  private interruptPlayback(reason: string, shouldNotify = true): void {
    this.clearPlaybackWatchdog();
    if (
      !this.playbackActive ||
      (this.playbackAttemptToken > 0 &&
        this.settledPlaybackAttemptToken === this.playbackAttemptToken)
    ) {
      return;
    }
    if (this.playbackAttemptToken > 0) {
      this.settledPlaybackAttemptToken = this.playbackAttemptToken;
    }
    const gen = this.activePlaybackGeneration;
    const playbackId = this.activePlaybackId;
    const playbackKind = this.activePlaybackKind;
    const diagKind =
      playbackKind === 'cue' || playbackKind === 'reply' || playbackKind === 'receipt'
        ? playbackKind
        : 'none';
    const nextMinGen = gen + 1;

    this.flushPlaybackOutput(nextMinGen);
    this.playbackActive = false;

    if (playbackId && gen >= 1) {
      this.reportDebugPlayback(diagKind, 'interrupted', classifyDebugInterruptReason(reason));
      // Explicit Stop on an active grouped catch-up recap sends session.cancel
      // only so the Hub settles RecapOutcomeStopped instead of clearing
      // activePlayback via playback.ack(interrupted) first (and without a
      // trailing stale_generation error).
      const cancelOnlyCatchupRecapStop =
        playbackKind === 'catchup_recap' &&
        (reason === 'recap_explicit_stop' || reason === 'user_stop');
      if (!cancelOnlyCatchupRecapStop) {
        // Acknowledge before fencing: the fence raises the local generation floor
        // and would otherwise drop the interrupted ack for the very generation
        // being interrupted.
        this.wsClient.ackPlayback(playbackId, gen, this.lastAckedSeq, 'interrupted', 0);
      }
      this.wsClient.sendSessionCancel(gen, reason, playbackId);
      if (!this.supersededPlaybackIds.includes(playbackId)) {
        this.supersededPlaybackIds.push(playbackId);
      }
    }
    this.wsClient.fencePlaybackGeneration(nextMinGen);
    if (shouldNotify) {
      this.notify();
    }
  }

  private notifyProactiveUpdateWake(
    updateId?: string,
    options?: { hydrateWhenUnmounted?: boolean }
  ): void {
    if (this.wsClient.connectionState !== 'connected' || !this.wsClient.proactiveGranted) {
      return;
    }
    this.proactiveStore().notifyLiveUpdateWake(updateId, options);
  }

  private handleControlMessage(msg: ServerVoiceMessage): void {
    switch (msg.type) {
      case 'session.help': {
        if (this.sessionHelp === null || msg.help.revision > this.sessionHelp.revision) {
          this.sessionHelp = msg.help;
          this.notify();
        }
        break;
      }

      case 'turn.committed': {
        this.handleTurnCommitted(msg);
        this.notify();
        break;
      }

      case 'playback.lease': {
        this.handlePlaybackLease(msg);
        this.proactiveStore().setPlaybackOwnerElsewhere(!this.playbackOwner);
        this.notify();
        break;
      }

      case 'proactive.card': {
        this.proactiveCards = [
          ...this.proactiveCards.filter((c) => c.update_id !== msg.update_id),
          msg,
        ];
        if (
          !msg.summary?.trim() ||
          msg.delivery_status === 'dismissed' ||
          msg.delivery_status === 'superseded' ||
          msg.delivery_status === 'expired'
        ) {
          this.clearProactiveUpdateCaptions([msg.update_id]);
        }
        this.notifyProactiveUpdateWake(msg.update_id);
        this.notify();
        break;
      }

      case 'proactive.digest': {
        this.lastProactiveDigest = msg;
        this.notifyProactiveUpdateWake();
        this.notify();
        break;
      }

      case 'tool.result': {
        const matchedIntent = this.findUnresolvedIntent(msg.request_id, msg.utterance_id);
        const existingIdx = this.receiptRecords.findIndex(
          (r) => r.receipt.request_id === msg.request_id
        );
        if (existingIdx >= 0) {
          const nextRecords = [...this.receiptRecords];
          nextRecords[existingIdx] = {
            ...nextRecords[existingIdx],
            receipt: msg,
          };
          this.receiptRecords = nextRecords;
        } else {
          const now = Date.now();
          const dispatchedAt =
            matchedIntent?.created_at && Number.isFinite(Date.parse(matchedIntent.created_at))
              ? matchedIntent.created_at
              : new Date(now).toISOString();
          const record: VoiceReceiptRecord = {
            receipt: msg,
            receivedAtMs: now,
            dispatchedAt,
            orderSeq: this.feedOrderCounter++,
          };
          this.receiptRecords = [record, ...this.receiptRecords].slice(0, MAX_RECEIPTS);
        }
        this.receipts = this.receiptRecords.map((r) => r.receipt);
        this.settleUnresolvedIntentFromToolResult(msg);
        this.resolveCommittedTurn(msg);
        this.notify();
        break;
      }

      case 'draft.update': {
        break;
      }

      case 'reply.card': {
        const cardRevision =
          this.wsClient.replyStateV1Granted && typeof msg.revision === 'number'
            ? msg.revision
            : undefined;
        const cardCreatedRevision =
          this.wsClient.replyStateV1Granted && typeof msg.created_revision === 'number'
            ? msg.created_revision
            : undefined;
        if (cardRevision !== undefined && cardRevision > this.maxSeenRevision) {
          this.maxSeenRevision = cardRevision;
        }
        if (cardCreatedRevision !== undefined && cardCreatedRevision > this.maxSeenRevision) {
          this.maxSeenRevision = cardCreatedRevision;
        }
        // Never resurrect a dismissed or cleared-played card.
        if (this.dismissedCardIds.has(msg.message_id)) {
          break;
        }
        if (this.clearedPlayedMessageIds.has(msg.message_id)) {
          break;
        }
        const playState = this.cardPlayStates[msg.message_id];
        const activeAttemptOnCard =
          playState?.phase === 'preparing' || playState?.phase === 'playing';
        if (this.hydratedHistoryReplyIds.has(msg.message_id) && !activeAttemptOnCard) {
          break;
        }
        // Never regress an already-completed card on unprompted WS resume,
        // while still allowing explicit live replay attempts (Phase 1 Option 1).
        if (
          this.isMessageCompleted(msg.message_id) &&
          msg.playback_state !== 'completed' &&
          !activeAttemptOnCard
        ) {
          break;
        }

        const isStaleAttempt =
          Boolean(msg.attempt_id) &&
          (this.supersededAttemptIds.has(msg.attempt_id!) ||
            !playState ||
            playState.attemptId !== msg.attempt_id);

        if (!isStaleAttempt && playState) {
          if (msg.playback_state === 'speech_failed' && playState.phase === 'preparing') {
            this.markAttemptFailed(msg.attempt_id ?? playState.attemptId);
            this.clearCardPlayTimer(msg.message_id);
            this.setCardPlayState(msg.message_id, {
              phase: 'failed',
              attemptId: null,
              failureCount: playState.failureCount + 1,
              message: CARD_PLAY_FAILED_COPY,
              canRetry: true,
              announce: CARD_PLAY_FAILED_COPY,
            });
          } else if (
            msg.playback_state === 'completed' &&
            (playState.phase === 'playing' || playState.phase === 'preparing')
          ) {
            this.clearCardPlayTimer(msg.message_id);
            this.setCardPlayState(msg.message_id, {
              phase: 'idle',
              attemptId: null,
              failureCount: playState.failureCount,
              message: null,
              canRetry: true,
            });
          } else if (
            msg.playback_state === 'interrupted' &&
            (playState.phase === 'playing' || playState.phase === 'preparing')
          ) {
            this.clearCardPlayTimer(msg.message_id);
            this.setCardPlayState(msg.message_id, {
              phase: 'interrupted',
              attemptId: null,
              failureCount: playState.failureCount,
              message: null,
              canRetry: true,
            });
          }
        }

        if (isStaleAttempt && activeAttemptOnCard) {
          // Do not clobber a newer active attempt's card state with a late outcome.
          break;
        }

        if (msg.replay_offered === true) {
          this.replayOfferedReplyIds.add(msg.message_id);
        }
        if (msg.playback_state === 'completed') {
          this.replayOfferedReplyIds.delete(msg.message_id);
          this.markMessageFirstCompleted(msg.message_id, undefined, cardRevision);
          this.removeCardFromOfferNotices(msg.message_id);
          if (this.errorIsTransientPlayback) {
            this.error = null;
            this.errorIsTransientPlayback = false;
          }
        } else if (msg.playback_state === 'speech_failed' && this.errorIsTransientPlayback) {
          // Reply speech failure is scoped to the reply card itself; do not leave a stale global banner.
          this.error = null;
          this.errorIsTransientPlayback = false;
        }
        const existingMeta = this.replyMeta[msg.message_id];
        if (!existingMeta) {
          const nowMs = Date.now();
          this.replyMeta[msg.message_id] = {
            receivedAtMs: nowMs,
            createdAt: new Date(nowMs).toISOString(),
            orderSeq: this.feedOrderCounter++,
            ...(cardCreatedRevision !== undefined ? { createdRevision: cardCreatedRevision } : {}),
            ...(cardRevision !== undefined ? { updatedRevision: cardRevision } : {}),
          };
        } else if (cardCreatedRevision !== undefined || cardRevision !== undefined) {
          this.replyMeta[msg.message_id] = {
            ...existingMeta,
            ...(cardCreatedRevision !== undefined ? { createdRevision: cardCreatedRevision } : {}),
            ...(cardRevision !== undefined
              ? { updatedRevision: Math.max(existingMeta.updatedRevision ?? 0, cardRevision) }
              : {}),
          };
        }
        const existingIdx = this.replyCards.findIndex((c) => c.message_id === msg.message_id);
        const next = [...this.replyCards];
        if (existingIdx >= 0) {
          const prevCard = next[existingIdx];
          next[existingIdx] =
            this.wsClient.replyRendererNegotiated &&
            msg.has_summary === undefined &&
            prevCard.has_summary
              ? { ...msg, has_summary: prevCard.has_summary }
              : msg;
        } else {
          next.push(msg);
        }
        next.sort((a, b) => a.arrival_seq - b.arrival_seq);
        this.replyCards = next;
        this.diagnosticsStore.recordReplyCardReceived(
          msg.playback_state === 'speech_failed'
            ? (msg.speech_failed_reason ?? 'unknown')
            : undefined
        );
        this.notify();
        break;
      }

      case 'reply.state_changed':
        if (this.wsClient.replyStateV1Granted) {
          this.handleReplyStateChanged(msg);
        }
        break;

      case 'playback.start':
        this.handlePlaybackStart(msg);
        break;

      case 'playback.end':
        this.handlePlaybackEnd(msg);
        break;

      case 'caption.update':
        this.handleCaptionUpdate(msg);
        break;

      case 'memory.status':
        this.handleMemoryStatus(msg);
        break;

      case 'memory.proposal':
        this.handleMemoryProposal(msg);
        break;

      case 'memory.invalidated':
        this.handleMemoryInvalidated(msg);
        break;
      case 'answer.source':
        this.handleAnswerSource(msg);
        break;

      case 'session.error': {
        if (msg.recoverable) {
          this.diagnosticsStore.recordRecoverableError({
            code: msg.code,
            supportRef: msg.support_ref,
            speechFailedReason: msg.speech_failed_reason,
          });
        } else if (msg.code === 'speech_failed' || msg.speech_failed_reason) {
          this.diagnosticsStore.recordSpeechFailed(msg.speech_failed_reason ?? 'unknown', 'hub');
        }
        if (msg.code === 'focus_unavailable') {
          // Focus request refused: nothing is focused and nothing else is affected.
          this.focusedMessageId = null;
          this.focusNotice = FOCUS_UNAVAILABLE_NOTICE;
          this.notify();
          break;
        }
        if (this.wsClient.replyStateV1Granted && msg.code === 'ack_failed' && msg.message_id) {
          this.dismissingMessageIds.delete(msg.message_id);
          const errMsg = "Couldn't save reply dismissal. Try again.";
          this.cardDismissErrors = { ...this.cardDismissErrors, [msg.message_id]: errMsg };
          this.announceReplyList(errMsg);
          this.notify();
          break;
        }
        const preReady = this.connectionState !== 'connected';

        // Card-scoped errors (play_retry_v1): route directly to cardPlayStates without
        // polluting the global error banner.
        if (!preReady && msg.message_id) {
          if (this.dismissedCardIds.has(msg.message_id)) {
            break;
          }
          if (msg.stage === 'card_play_busy') {
            // Server deduped a duplicate tap while the original attempt is still running.
            break;
          }
          const playState = this.cardPlayStates[msg.message_id];
          if (msg.attempt_id) {
            if (
              !playState ||
              (playState.phase !== 'preparing' && playState.phase !== 'playing') ||
              playState.attemptId !== msg.attempt_id
            ) {
              // Late/stale error for a superseded or timed-out attempt.
              break;
            }
          }
          this.clearCardPlayTimer(msg.message_id);
          const prevFailures = playState?.failureCount ?? 0;
          if (msg.stage === 'card_play_capture_active') {
            this.setCardPlayState(msg.message_id, {
              phase: 'refused_capture',
              attemptId: null,
              failureCount: prevFailures,
              message: CARD_PLAY_CAPTURE_ACTIVE_COPY,
              canRetry: true,
              announce: CARD_PLAY_CAPTURE_ACTIVE_COPY,
            });
          } else if (msg.stage === 'card_play_away') {
            this.setCardPlayState(msg.message_id, {
              phase: 'refused_away',
              attemptId: null,
              failureCount: prevFailures,
              message: CARD_PLAY_AWAY_COPY,
              canRetry: true,
              announce: CARD_PLAY_AWAY_COPY,
            });
          } else if (msg.stage === 'card_play_unavailable') {
            this.setCardPlayState(msg.message_id, {
              phase: 'refused_unavailable',
              attemptId: null,
              failureCount: prevFailures,
              message: CARD_PLAY_UNAVAILABLE_COPY,
              canRetry: false,
              announce: CARD_PLAY_UNAVAILABLE_COPY,
            });
          } else if (msg.stage === 'card_play_forbidden' || msg.code === 'forbidden') {
            this.setCardPlayState(msg.message_id, {
              phase: 'refused_forbidden',
              attemptId: null,
              failureCount: prevFailures,
              message: CARD_PLAY_FORBIDDEN_COPY,
              canRetry: false,
              announce: CARD_PLAY_FORBIDDEN_COPY,
            });
          } else {
            this.markAttemptFailed(msg.attempt_id ?? playState?.attemptId);
            this.setCardPlayState(msg.message_id, {
              phase: 'failed',
              attemptId: null,
              failureCount: prevFailures + 1,
              message: CARD_PLAY_FAILED_COPY,
              canRetry: true,
              announce: CARD_PLAY_FAILED_COPY,
            });
          }
          this.notify();
          break;
        }

        // Older-peer fallback (no play_retry_v1): settle a single preparing card on
        // speech_failed, invalid_message, or forbidden without leaving it stuck.
        if (!preReady && !this.wsClient.playRetryNegotiated) {
          const preparingId = this.findSinglePreparingCardId();
          if (preparingId) {
            const playState = this.cardPlayStates[preparingId];
            if (msg.code === 'speech_failed') {
              this.clearCardPlayTimer(preparingId);
              this.setCardPlayState(preparingId, {
                phase: 'failed',
                attemptId: null,
                failureCount: (playState?.failureCount ?? 0) + 1,
                message: CARD_PLAY_FAILED_COPY,
                canRetry: true,
                announce: CARD_PLAY_FAILED_COPY,
              });
              this.notify();
              break;
            }
            if (msg.code === 'forbidden') {
              this.clearCardPlayTimer(preparingId);
              this.setCardPlayState(preparingId, {
                phase: 'refused_forbidden',
                attemptId: null,
                failureCount: playState?.failureCount ?? 0,
                message: CARD_PLAY_FORBIDDEN_COPY,
                canRetry: false,
                announce: CARD_PLAY_FORBIDDEN_COPY,
              });
              this.notify();
              break;
            }
            if (msg.code === 'invalid_message') {
              this.clearCardPlayTimer(preparingId);
              this.setCardPlayState(preparingId, {
                phase: 'failed',
                attemptId: null,
                failureCount: (playState?.failureCount ?? 0) + 1,
                message: CARD_PLAY_FAILED_COPY,
                canRetry: true,
                announce: CARD_PLAY_FAILED_COPY,
              });
              this.notify();
              break;
            }
          }
        }

        const isReceiptWarningStage =
          !preReady &&
          msg.code === 'provider_error' &&
          (msg.stage === 'receipt_response' || msg.stage === 'speech_synthesis');

        if (
          isReceiptWarningStage &&
          msg.request_id &&
          this.receipts.some((r) => r.request_id === msg.request_id)
        ) {
          const committed = hasMatchingCommittedReceipt(msg.request_id, this.receipts);
          const message = formatSessionErrorMessage(msg.code, {
            preReady: false,
            stage: msg.stage,
            hasCommittedReceipt: committed,
          });
          this.receiptWarnings = {
            ...this.receiptWarnings,
            [msg.request_id]: {
              requestId: msg.request_id,
              stage: msg.stage!,
              message,
              committed,
            },
          };
          this.notify();
          break;
        }

        if (msg.code === 'storage_unavailable') {
          this.continuityDegraded = true;
          this.playbackOwner = false;
          if (msg.stage === 'commit' && msg.utterance_id) {
            this.markUnsent(msg.utterance_id);
            this.syncAutoSession();
          }
        } else if (msg.code === 'playback_lease_lost') {
          // The error carries no holder evidence: revoke local ownership and
          // stay neutral until a fresh status check confirms a holder.
          this.playbackOwner = false;
          this.playbackActiveElsewhere = false;
          this.playbackLeaseAnnouncement = '';
          this.playbackMovePending = true;
          this.playbackLeaseSeq++;
          void this.refreshContinuityStatus();
          if (this.playbackActive) {
            this.interruptPlayback('playback_lease_lost', false);
          }
        }

        if (msg.utterance_id) {
          if (
            msg.stage === 'commit' ||
            msg.stage === 'turn_busy' ||
            msg.stage === 'turn_not_executed' ||
            msg.stage === 'planning'
          ) {
            // The Hub refused or failed the turn before dispatching it: known not to be sent.
            this.markUnsent(msg.utterance_id);
          } else {
            // A later stage failed: the turn is over, so it no longer counts as pending.
            this.uncertainUtteranceIds = this.uncertainUtteranceIds.filter(
              (id) => id !== msg.utterance_id
            );
          }
          this.syncAutoSession();
        }

        if (
          msg.code === 'idle_timeout' &&
          !msg.utterance_id &&
          this.uncertainUtteranceIds.length === 0
        ) {
          // Ordinary idle expiry is not an error; the close shows reconnect guidance.
          break;
        }

        const providerUnconfigured = preReady && msg.code === 'provider_error';
        this.error = {
          kind: 'protocol',
          message: formatSessionErrorMessage(msg.code, {
            preReady,
            stage: msg.stage,
            hasCommittedReceipt: hasMatchingCommittedReceipt(msg.request_id, this.receipts),
            uncertainCommit: this.uncertainUtteranceIds.length > 0,
          }),
          recoverable: msg.recoverable,
          ...(providerUnconfigured ? { providerUnconfigured: true } : {}),
        };
        this.errorIsTransientPlayback = msg.code === 'speech_failed' || isReceiptWarningStage;
        this.notify();
        break;
      }

      default:
        break;
    }
  }

  private handleReplyStateChanged(msg: ReplyStateChangedMessage): void {
    this.applyReplyStateChange({
      revision: msg.revision,
      kind: msg.kind,
      dismissedMessageIds: msg.dismissed_message_ids,
      completedMessageIds: msg.completed_message_ids,
      clearedPlayedMessageIds: msg.cleared_played_message_ids,
    });
  }

  /**
   * Returns a read-only snapshot of live binding state for proactive manual Play.
   * Reads the existing `continuityStorage` without constructing a second storage
   * instance or triggering tab-clone regeneration.
   */
  getManualPlayBinding(): VoiceManualPlayBinding {
    return Object.freeze({
      connected: this.connectionState === 'connected',
      playbackOwner: this.playbackOwner,
      installationId: this.continuityStorage.getInstallationId(),
      deviceId: this.continuityStorage.getDeviceId(),
      sessionId: this.wsClient.currentSessionId,
      sessionEpoch: this.wsClient.currentEpoch,
      leaseGeneration: this.playbackLeaseGeneration,
    });
  }

  /**
   * Returns true iff explicit manual Play must run `prepareManualPlayOutput()`
   * before issuing the HTTP Play POST (suspended/interrupted output, ordered
   * `app_readiness_ack_v1` WS readiness barrier, pending Hub `audio_ready` sync,
   * 4401 access-check gate, or hidden/away tab). Minimal engines without
   * `isOutputRunning` or sessions without `app_readiness_ack_v1` take the
   * synchronous fast-path when output is already running.
   */
  needsManualPlayOutputUnlock(): boolean {
    if (this.reconnectNeedsPreflight || this.awayWhileHidden || !this.wsClient.proactiveGranted) {
      return true;
    }
    if (typeof document !== 'undefined' && document.visibilityState !== 'visible') return true;
    if (typeof this.audioEngine.isOutputRunning !== 'function') {
      return typeof this.audioEngine.resumePlaybackOutput === 'function';
    }
    if (this.wsClient.appReadinessAckGranted && this.micState === 'mic_off') {
      return true;
    }
    return (
      this.audioEngine.isOutputRunning() !== true ||
      !this.audioReadyValue ||
      this.outputInterrupted ||
      this.hubAudioReadySyncNeeded
    );
  }

  /**
   * Owner-only pre-Play output recovery for explicit Updates panel Play taps.
   * Resumes a suspended/interrupted playback `AudioContext` strictly for the
   * current authorized playback owner (without touching microphone capture,
   * claiming playback, or reconnecting), bounds never-resolving resumes, and
   * re-verifies full binding, visibility, authorization, and running output
   * before syncing Hub readiness (`activity.update` before `app.readiness`).
   */
  async prepareManualPlayOutput(options?: {
    timeoutMs?: number;
    isStillCurrent?: () => boolean;
  }): Promise<ManualPlayOutputReadyResult> {
    if (this.reconnectNeedsPreflight) {
      return {
        ok: false,
        reason: 'access_check_needed',
        feedback: RECONNECT_PREFLIGHT_COPY,
      };
    }

    const preBinding = this.getManualPlayBinding();
    if (preBinding.connected !== true) {
      return {
        ok: false,
        reason: 'disconnected',
        feedback: 'Connect Voice to play this update.',
      };
    }
    if (preBinding.playbackOwner !== true) {
      return {
        ok: false,
        reason: 'not_playback_owner',
        feedback:
          'This tab does not currently control Voice audio. Select Listen here, then try again.',
      };
    }
    if (!hasValidManualPlayBinding(preBinding)) {
      return {
        ok: false,
        reason: 'invalid_binding',
        feedback: 'Could not start audio in this tab. Try again.',
      };
    }
    if (!this.wsClient.proactiveGranted) {
      return {
        ok: false,
        reason: 'proactive_not_granted',
        feedback: 'Proactive voice playback is not enabled for this account.',
      };
    }
    if (typeof document !== 'undefined' && document.visibilityState !== 'visible') {
      return {
        ok: false,
        reason: 'not_visible',
        feedback: 'Keep this tab open and audio ready, then try again.',
      };
    }
    if (this.awayWhileHidden) {
      return {
        ok: false,
        reason: 'away',
        feedback: 'Return to Live, then try again.',
      };
    }

    const hasOutputStateCheck = typeof this.audioEngine.isOutputRunning === 'function';
    const hasResumeOutput = typeof this.audioEngine.resumePlaybackOutput === 'function';
    if (!hasOutputStateCheck && !hasResumeOutput) {
      this.audioEngine.unlockPlayback?.();
      if (options?.isStillCurrent && !options.isStillCurrent()) {
        return {
          ok: false,
          reason: 'aborted',
          feedback: '',
        };
      }
      return {
        ok: true,
        binding: this.getManualPlayBinding(),
        unlocked: false,
      };
    }

    const alreadyRunning = hasOutputStateCheck && this.audioEngine.isOutputRunning?.() === true;
    const unlockSeq = ++this.manualPlayUnlockSeq;
    const effectiveTimeoutMs =
      options?.timeoutMs !== undefined && options.timeoutMs > 0
        ? options.timeoutMs
        : MANUAL_PLAY_UNLOCK_TIMEOUT_MS;
    const startedAt = Date.now();

    if (!alreadyRunning) {
      let timedOut = false;
      let timer: ReturnType<typeof setTimeout> | null = null;
      const resumePromise = this.audioEngine.resumePlaybackOutput
        ? Promise.resolve(this.audioEngine.resumePlaybackOutput()).catch(() => false)
        : (() => {
            this.audioEngine.unlockPlayback?.();
            return Promise.resolve(this.audioEngine.isOutputRunning?.() === true);
          })();

      const resumed = await new Promise<boolean>((resolve) => {
        timer = setTimeout(() => {
          timedOut = true;
          timer = null;
          resolve(false);
        }, effectiveTimeoutMs);
        void resumePromise.then(
          (ok) => {
            if (timer !== null) {
              clearTimeout(timer);
              timer = null;
            }
            if (!timedOut) {
              resolve(Boolean(ok));
            }
          },
          () => {
            if (timer !== null) {
              clearTimeout(timer);
              timer = null;
            }
            if (!timedOut) {
              resolve(false);
            }
          }
        );
      });

      if (timedOut) {
        return {
          ok: false,
          reason: 'audio_unlock_timed_out',
          feedback: AUDIO_UNLOCK_FAILED_COPY,
        };
      }
      if (this.reconnectNeedsPreflight) {
        return {
          ok: false,
          reason: 'access_check_needed',
          feedback: RECONNECT_PREFLIGHT_COPY,
        };
      }

      const postBinding = this.getManualPlayBinding();
      if (postBinding.connected !== true) {
        return {
          ok: false,
          reason: 'disconnected',
          feedback: 'Connect Voice to play this update.',
        };
      }
      if (postBinding.playbackOwner !== true) {
        return {
          ok: false,
          reason: 'lease_changed_during_resume',
          feedback: 'Voice audio control changed for this tab. Select Listen here, then try again.',
        };
      }
      if (!manualPlayBindingsMatch(preBinding, postBinding)) {
        return {
          ok: false,
          reason: 'lease_changed_during_resume',
          feedback: LEASE_CHANGED_STILL_OWNER_COPY,
        };
      }
      if (unlockSeq !== this.manualPlayUnlockSeq) {
        return {
          ok: false,
          reason: 'aborted',
          feedback: '',
        };
      }
      if (!this.wsClient.proactiveGranted) {
        return {
          ok: false,
          reason: 'proactive_not_granted',
          feedback: 'Proactive voice playback is not enabled for this account.',
        };
      }
      if (typeof document !== 'undefined' && document.visibilityState !== 'visible') {
        return {
          ok: false,
          reason: 'not_visible',
          feedback: 'Keep this tab open and audio ready, then try again.',
        };
      }
      if (this.awayWhileHidden) {
        return {
          ok: false,
          reason: 'away',
          feedback: 'Return to Live, then try again.',
        };
      }
      if (!resumed || (hasOutputStateCheck && this.audioEngine.isOutputRunning?.() !== true)) {
        return {
          ok: false,
          reason: 'audio_unlock_failed',
          feedback: AUDIO_UNLOCK_FAILED_COPY,
        };
      }
    }

    if (options?.isStillCurrent && !options.isStillCurrent()) {
      return {
        ok: false,
        reason: 'aborted',
        feedback: '',
      };
    }

    const needsHubAudioReady =
      !this.audioReadyValue || this.outputInterrupted || this.hubAudioReadySyncNeeded;
    if (needsHubAudioReady) {
      if (this.micState === 'mic_off') {
        this.lastUserHesitating = false;
      }
      this.wsClient.sendActivityUpdate(
        this.micState === 'sending' ? 'talking' : 'active',
        this.micState,
        this.currentRoutePath(),
        {
          visible: true,
          audio_ready: true,
          user_hesitating: this.micState === 'mic_off' ? false : this.lastUserHesitating,
        }
      );
      this.outputInterrupted = false;
      this.hubAudioReadySyncNeeded = false;
      this.audioReadyValue = true;
    }
    if (this.wsClient.appReadinessAckGranted && this.micState === 'mic_off') {
      const elapsedMs = Math.max(0, Date.now() - startedAt);
      const remainingTimeoutMs = Math.max(1, effectiveTimeoutMs - elapsedMs);
      const acked = await this.wsClient.sendAppReadinessWithAck(
        true,
        true,
        'mic_off',
        remainingTimeoutMs
      );

      if (this.reconnectNeedsPreflight) {
        return {
          ok: false,
          reason: 'access_check_needed',
          feedback: RECONNECT_PREFLIGHT_COPY,
        };
      }
      const liveBinding = this.getManualPlayBinding();
      if (liveBinding.connected !== true) {
        return {
          ok: false,
          reason: 'disconnected',
          feedback: 'Connect Voice to play this update.',
        };
      }
      if (liveBinding.playbackOwner !== true) {
        return {
          ok: false,
          reason: 'lease_changed_during_resume',
          feedback: 'Voice audio control changed for this tab. Select Listen here, then try again.',
        };
      }
      if (!manualPlayBindingsMatch(preBinding, liveBinding)) {
        return {
          ok: false,
          reason: 'lease_changed_during_resume',
          feedback: LEASE_CHANGED_STILL_OWNER_COPY,
        };
      }
      if (unlockSeq !== this.manualPlayUnlockSeq) {
        return {
          ok: false,
          reason: 'aborted',
          feedback: '',
        };
      }
      if (!this.wsClient.proactiveGranted) {
        return {
          ok: false,
          reason: 'proactive_not_granted',
          feedback: 'Proactive voice playback is not enabled for this account.',
        };
      }
      if (typeof document !== 'undefined' && document.visibilityState !== 'visible') {
        return {
          ok: false,
          reason: 'not_visible',
          feedback: 'Keep this tab open and audio ready, then try again.',
        };
      }
      if (this.awayWhileHidden) {
        return {
          ok: false,
          reason: 'away',
          feedback: 'Return to Live, then try again.',
        };
      }
      if (hasOutputStateCheck && this.audioEngine.isOutputRunning?.() !== true) {
        return {
          ok: false,
          reason: 'audio_unlock_failed',
          feedback: AUDIO_UNLOCK_FAILED_COPY,
        };
      }
      if (options?.isStillCurrent && !options.isStillCurrent()) {
        return {
          ok: false,
          reason: 'aborted',
          feedback: '',
        };
      }
      if (!acked) {
        return {
          ok: false,
          reason: 'audio_unlock_failed',
          feedback: AUDIO_UNLOCK_FAILED_COPY,
        };
      }
    } else if (!alreadyRunning || needsHubAudioReady) {
      this.sendReadiness();
    }

    return {
      ok: true,
      binding: this.getManualPlayBinding(),
      unlocked: !alreadyRunning,
    };
  }

  private handlePlaybackStart(msg: PlaybackStartMessage): void {
    if (msg.generation < this.activePlaybackGeneration) {
      if (
        (msg.kind === 'proactive_update' || msg.kind === 'proactive_digest') &&
        Array.isArray(msg.message_ids) &&
        typeof msg.message_ids[0] === 'string' &&
        msg.message_ids[0].trim().length > 0
      ) {
        this.recordPlaybackProactiveMeta(msg.playback_id, {
          kind: msg.kind,
          targetId: msg.message_ids[0].trim(),
          epoch: msg.epoch,
          generation: msg.generation,
          suppressed: true,
        });
      }
      return;
    }
    if (msg.kind === 'reply' && msg.attempt_id) {
      if (
        this.supersededAttemptIds.has(msg.attempt_id) ||
        this.failedAttemptIds.has(msg.attempt_id)
      ) {
        return;
      }
      if (Array.isArray(msg.message_ids)) {
        for (const msgId of msg.message_ids) {
          const playState = this.cardPlayStates[msgId];
          if (
            playState &&
            (playState.phase === 'preparing' || playState.phase === 'playing') &&
            playState.attemptId &&
            playState.attemptId !== msg.attempt_id
          ) {
            return;
          }
        }
      }
    }
    if (msg.kind === 'proactive_catchup_recap' && !this.wsClient.proactiveCatchupRecapGranted) {
      this.recordRejectedUnnegotiatedRecapAttempt(msg.epoch, msg.playback_id, msg.generation);
      this.flushPlaybackOutput(msg.generation + 1);
      this.wsClient.sendSessionCancel(msg.generation, 'unsupported_capability', msg.playback_id);
      this.wsClient.fencePlaybackGeneration(msg.generation + 1);
      return;
    }
    const autoMutedEligible = this.isAutomaticMutedPlaybackStart(msg);
    if (autoMutedEligible && this.proactiveStore().getState().muted) {
      if (msg.kind === 'proactive_update' || msg.kind === 'proactive_digest') {
        const mutedTargetId =
          Array.isArray(msg.message_ids) && typeof msg.message_ids[0] === 'string'
            ? msg.message_ids[0].trim()
            : '';
        this.recordPlaybackProactiveMeta(msg.playback_id, {
          kind: msg.kind,
          targetId: mutedTargetId,
          epoch: msg.epoch,
          generation: msg.generation,
          suppressed: true,
        });
      }
      this.flushPlaybackOutput(msg.generation + 1);
      this.wsClient.sendSessionCancel(msg.generation, 'device_muted', msg.playback_id);
      this.wsClient.fencePlaybackGeneration(msg.generation + 1);
      return;
    }
    if (msg.generation > this.activePlaybackGeneration) {
      // A cue that ended normally keeps its queued audio: only superseded or
      // cancelled playback needs the generation flush (frames of the cue's older
      // generation still render; the new generation is above the worklet floor).
      const cueStillDraining =
        this.cueDrainGeneration !== 0 && this.cueDrainGeneration === this.activePlaybackGeneration;
      if (!cueStillDraining) {
        this.flushPlaybackOutput(msg.generation);
      }
      // When cueStillDraining is true, the prior cue audio is left to finish draining;
      // cue frames are excluded from speech counters so beginAttempt below cleanly binds msg.generation.
    }
    if (msg.kind !== 'cue') {
      this.playbackFrameCounter.beginAttempt(msg.generation, { isCue: false });
      this.audioEngine.beginPlaybackAttempt?.(msg.generation, { isCue: false });
    }
    this.clearPlaybackWatchdog();
    this.cueDrainGeneration = 0;
    this.playbackAttemptToken++;
    const startedAtMs = Date.now();
    this.playbackStartedAtMs = startedAtMs;
    this.playbackEndReceivedAtMs = 0;
    this.playbackLastInboundAtMs = startedAtMs;
    this.playbackBufferNonEmptySinceMs = 0;
    this.playbackLastRealProgressAtMs = 0;
    this.activePlaybackKind = msg.kind;
    this.activePlaybackAutoMutedEligible = autoMutedEligible;
    this.activePlaybackMessageIds =
      msg.kind === 'reply' && Array.isArray(msg.message_ids) ? [...msg.message_ids] : [];
    this.activeProactivePlaybackUpdateIds =
      msg.kind === 'proactive_update' && Array.isArray(msg.message_ids) ? [...msg.message_ids] : [];
    this.activePlaybackAttemptId = msg.kind === 'reply' ? (msg.attempt_id ?? null) : null;
    this.activePlaybackRendition = msg.kind === 'reply' ? (msg.rendition ?? null) : null;
    this.activePlaybackFirstFrameAccepted = false;
    if (msg.kind === 'reply' && Array.isArray(msg.message_ids) && msg.message_ids.length > 0) {
      const nextMap: Record<string, readonly string[]> = {
        ...this.playbackMessageIds,
        [msg.playback_id]: [...msg.message_ids],
      };
      const keys = Object.keys(nextMap);
      if (keys.length > MAX_PLAYBACK_MESSAGE_IDS) {
        delete nextMap[keys[0]];
      }
      this.playbackMessageIds = nextMap;
      if (msg.rendition) {
        const nextRenditions: Record<string, RenditionKind> = {
          ...this.playbackRenditions,
          [msg.playback_id]: msg.rendition,
        };
        const rKeys = Object.keys(nextRenditions);
        if (rKeys.length > MAX_PLAYBACK_MESSAGE_IDS) {
          delete nextRenditions[rKeys[0]];
        }
        this.playbackRenditions = nextRenditions;
      }
      if (msg.attempt_id) {
        const nextAttempts: Record<string, string> = {
          ...this.playbackAttemptIds,
          [msg.playback_id]: msg.attempt_id,
        };
        const aKeys = Object.keys(nextAttempts);
        if (aKeys.length > MAX_PLAYBACK_MESSAGE_IDS) {
          delete nextAttempts[aKeys[0]];
        }
        this.playbackAttemptIds = nextAttempts;
      }
    } else if (msg.kind === 'catchup_offer' || msg.kind === 'remainder_offer') {
      const nextMeta: Record<string, { kind: OfferKind; messageIds: readonly string[] }> = {
        ...this.offerPlaybackMeta,
        [msg.playback_id]: {
          kind: msg.kind,
          messageIds: Array.isArray(msg.message_ids) ? [...msg.message_ids] : [],
        },
      };
      const keys = Object.keys(nextMeta);
      if (keys.length > MAX_PLAYBACK_MESSAGE_IDS) {
        delete nextMeta[keys[0]];
      }
      this.offerPlaybackMeta = nextMeta;
    } else if (
      (msg.kind === 'proactive_update' || msg.kind === 'proactive_digest') &&
      Array.isArray(msg.message_ids) &&
      typeof msg.message_ids[0] === 'string' &&
      msg.message_ids[0].trim().length > 0
    ) {
      const targetId = msg.message_ids[0].trim();
      const targetKey = `${msg.kind}:${targetId}`;
      const prevFence = this.currentProactivePlaybackByTarget[targetKey];
      const isStaleStart =
        prevFence !== undefined &&
        (msg.epoch < prevFence.epoch ||
          (msg.epoch === prevFence.epoch && msg.generation < prevFence.generation));
      if (isStaleStart) {
        this.recordPlaybackProactiveMeta(msg.playback_id, {
          kind: msg.kind,
          targetId,
          epoch: msg.epoch,
          generation: msg.generation,
          suppressed: true,
        });
      } else {
        this.recordCurrentProactiveTargetPlayback(targetKey, {
          playbackId: msg.playback_id,
          epoch: msg.epoch,
          generation: msg.generation,
        });
        this.recordPlaybackProactiveMeta(msg.playback_id, {
          kind: msg.kind,
          targetId,
          epoch: msg.epoch,
          generation: msg.generation,
          ...(msg.rendition !== undefined ? { rendition: msg.rendition } : {}),
        });
      }
    }
    // Never clear transient playback errors on a cue alone; for replies, wait until
    // the first reply audio frame is actually accepted/rendered.
    if (this.errorIsTransientPlayback && msg.kind !== 'cue' && msg.kind !== 'reply') {
      this.error = null;
      this.errorIsTransientPlayback = false;
    }
    this.activePlaybackId = msg.playback_id;
    this.activePlaybackEpoch = this.wsClient.currentEpoch;
    this.activePlaybackCaptureGen = debugReportingGateOpen()
      ? this.debugWire.captureGeneration(Date.now())
      : 0;
    this.activePlaybackGeneration = msg.generation;
    this.lastAckedSeq = msg.start_seq - 1;
    this.committedSeq = msg.start_seq - 1;
    this.bufferedSeq = msg.start_seq - 1;
    this.playbackEndReceived = false;
    this.openGapCounted = false;
    this.playbackLastSentSeq = -1;
    this.playbackActive = true;
    this.playbackFirstFrameRecorded = false;
    const diagKind = toDiagPlaybackKind(msg.kind);
    this.diagnosticsStore.recordPlaybackStarted(diagKind);
    this.schedulePlaybackWatchdog(startedAtMs);
    this.notify();
  }

  private isProactivePlaybackKind(kind: string | null): boolean {
    return (
      kind === 'proactive_update' ||
      kind === 'proactive_digest' ||
      kind === 'proactive_catchup_recap'
    );
  }

  private isPositivelyCorrelatedManualReplyStart(msg: PlaybackStartMessage): boolean {
    if (msg.kind !== 'reply') return false;
    const msgAttemptId =
      typeof msg.attempt_id === 'string' && msg.attempt_id.trim().length > 0
        ? msg.attempt_id.trim()
        : null;
    if (
      msgAttemptId !== null &&
      (this.supersededAttemptIds.has(msgAttemptId) || this.failedAttemptIds.has(msgAttemptId))
    ) {
      return false;
    }
    if (msgAttemptId !== null && Array.isArray(msg.message_ids) && msg.message_ids.length > 0) {
      for (const msgId of msg.message_ids) {
        const playState = this.cardPlayStates[msgId];
        if (
          playState &&
          (playState.phase === 'preparing' || playState.phase === 'playing') &&
          playState.attemptId !== null &&
          playState.attemptId === msgAttemptId
        ) {
          return true;
        }
      }
    }
    return msg.user_initiated === true;
  }

  private isAutomaticMutedPlaybackStart(msg: PlaybackStartMessage): boolean {
    if (this.isProactivePlaybackKind(msg.kind)) {
      return true;
    }
    if (msg.kind === 'reply') {
      return !this.isPositivelyCorrelatedManualReplyStart(msg);
    }
    if (msg.kind === 'catchup_recap') {
      return msg.user_initiated !== true;
    }
    return false;
  }

  private handlePlaybackFrame(frame: AudioFrame): void {
    if (frame.generation < this.activePlaybackGeneration) return;
    // Nothing is played while the tab is hidden in hands-free mode.
    if (this.awayWhileHidden) return;
    if (this.activePlaybackAutoMutedEligible && this.proactiveStore().getState().muted) {
      this.interruptPlayback('device_muted');
      return;
    }
    if (frame.sequence > this.bufferedSeq) {
      const now = Date.now();
      const wasEmpty = this.bufferedSeq <= this.lastAckedSeq;
      this.bufferedSeq = frame.sequence;
      this.playbackLastInboundAtMs = now;
      if (wasEmpty) {
        this.playbackBufferNonEmptySinceMs = now;
      }
      this.schedulePlaybackWatchdog(now);
    }
    const playbackId = this.activePlaybackId;
    if (!playbackId) return;
    if (!this.playbackFirstFrameRecorded) {
      this.playbackFirstFrameRecorded = true;
      const diagKind = toDiagPlaybackKind(this.activePlaybackKind);
      this.diagnosticsStore.recordPlaybackFirstFrame(diagKind);
    }

    const generation = frame.generation;
    const attemptToken = this.playbackAttemptToken;
    const isCue = this.activePlaybackKind === 'cue' || (frame.flags & FrameFlags.Cue) !== 0;
    let enqueueResult: Promise<void>;
    try {
      enqueueResult = this.audioEngine.enqueuePlaybackFrame(
        generation,
        frame.sequence,
        frame.payload,
        this.wsClient.audioFormat,
        (renderedGen, renderedSeq, queueDepth, meta) =>
          this.handleFrameRendered(
            attemptToken,
            playbackId,
            renderedGen,
            renderedSeq,
            queueDepth,
            meta
          ),
        isCue ? { isCue: true } : undefined
      );
    } catch (err) {
      this.handlePlaybackEnqueueRejected(attemptToken, playbackId, generation, err);
      return;
    }
    enqueueResult
      .then(() => {
        if (
          !this.playbackActive ||
          attemptToken !== this.playbackAttemptToken ||
          playbackId !== this.activePlaybackId ||
          generation < this.activePlaybackGeneration
        ) {
          return;
        }
        if (this.activePlaybackKind === 'reply' && !this.activePlaybackFirstFrameAccepted) {
          if (this.settleCardPlayPlayingFromReplyStream()) {
            this.notify();
          }
        }
      })
      .catch((err) => {
        this.handlePlaybackEnqueueRejected(attemptToken, playbackId, generation, err);
      });
  }

  private handlePlaybackEnd(msg: PlaybackEndMessage): void {
    if (
      !this.playbackActive ||
      !this.activePlaybackId ||
      msg.playback_id !== this.activePlaybackId ||
      msg.generation !== this.activePlaybackGeneration ||
      msg.epoch !== this.activePlaybackEpoch
    ) {
      return;
    }
    if (
      this.playbackAttemptToken > 0 &&
      this.settledPlaybackAttemptToken === this.playbackAttemptToken
    ) {
      return;
    }

    if (msg.reason === 'generated') {
      if (this.playbackEndReceived) {
        return;
      }
      this.playbackEndReceived = true;
      this.playbackLastSentSeq = msg.last_sent_seq;
      this.cueDrainGeneration = this.activePlaybackKind === 'cue' ? msg.generation : 0;
      const endReceivedAtMs = Date.now();
      this.playbackEndReceivedAtMs = endReceivedAtMs;

      // If all frames were already rendered (or 0 frames), emit completed ack now.
      if (this.lastAckedSeq >= msg.last_sent_seq) {
        this.completePlayback(msg.playback_id, msg.generation, msg.last_sent_seq);
        return;
      }
      this.schedulePlaybackWatchdog(endReceivedAtMs);
      return;
    }

    this.playbackEndReceived = true;
    this.playbackLastSentSeq = msg.last_sent_seq;
    this.cueDrainGeneration = 0;
    this.clearPlaybackWatchdog();
    if (this.playbackAttemptToken > 0) {
      this.settledPlaybackAttemptToken = this.playbackAttemptToken;
    }
    this.flushPlaybackOutput(msg.generation + 1);
    this.playbackActive = false;
    const diagKind = toDiagPlaybackKind(this.activePlaybackKind);
    this.diagnosticsStore.recordPlaybackEnded(
      diagKind,
      msg.reason === 'error' ? 'failed' : 'interrupted'
    );
    this.reportDebugPlayback(
      diagKind,
      msg.reason === 'error' ? 'failed' : 'interrupted',
      msg.reason === 'cancelled' ? 'interrupted' : undefined
    );
    if (this.activePlaybackKind === 'reply') {
      for (const msgId of this.activePlaybackMessageIds) {
        const prev = this.cardPlayStates[msgId];
        if (!prev || (prev.phase !== 'preparing' && prev.phase !== 'playing')) continue;
        this.clearCardPlayTimer(msgId);
        if (msg.reason === 'error') {
          this.markAttemptFailed(prev.attemptId ?? this.activePlaybackAttemptId);
          this.setCardPlayState(msgId, {
            phase: 'failed',
            attemptId: null,
            failureCount: prev.failureCount + 1,
            message: CARD_PLAY_FAILED_COPY,
            canRetry: true,
            announce: CARD_PLAY_FAILED_COPY,
          });
        } else {
          this.setCardPlayState(msgId, {
            phase: 'interrupted',
            attemptId: null,
            failureCount: prev.failureCount,
            message: null,
            canRetry: true,
          });
        }
      }
    }
    this.notify();
  }

  private handleFrameRendered(
    attemptToken: number,
    playbackId: string,
    generation: number,
    seq: number,
    queueDepth?: number,
    meta?: VoicePlaybackRenderedMeta
  ): void {
    if (
      !this.playbackActive ||
      attemptToken !== this.playbackAttemptToken ||
      playbackId !== this.activePlaybackId ||
      generation < this.activePlaybackGeneration ||
      this.settledPlaybackAttemptToken === attemptToken
    ) {
      return;
    }
    if (meta && this.activePlaybackKind !== 'cue') {
      this.playbackFrameCounter.recordRendered(generation, seq, meta);
    }
    // Cushion actually achieved while the Hub is still streaming; the natural drain
    // after end-of-stream is excluded so the minimum stays meaningful.
    if (queueDepth !== undefined && !this.playbackEndReceived) {
      this.minQueueDepthFrames =
        this.minQueueDepthFrames === null
          ? queueDepth
          : Math.min(this.minQueueDepthFrames, queueDepth);
    }
    if (this.activePlaybackKind === 'reply' && !this.activePlaybackFirstFrameAccepted) {
      if (this.settleCardPlayPlayingFromReplyStream()) {
        this.notify();
      }
    }
    const advanced = seq > this.lastAckedSeq;
    if (seq > this.committedSeq) this.committedSeq = seq;
    if (advanced) {
      this.lastAckedSeq = seq;
      this.playbackLastRealProgressAtMs = Date.now();
    }

    if (this.playbackEndReceived && seq >= this.playbackLastSentSeq) {
      this.completePlayback(playbackId, generation, seq);
      return;
    }

    if (advanced) {
      this.schedulePlaybackWatchdog(this.playbackLastRealProgressAtMs);
    }

    this.wsClient.ackPlayback(playbackId, generation, seq, 'progress', 1);
  }

  /**
   * The worklet queue ran dry after audio was playing. Startup never reports (nothing
   * rendered yet) and flushes (interruption, supersede) reset the worklet, so what is
   * left to exclude is stale-generation signals and the normal end: end received and every sent frame rendered.
   */
  private handlePlaybackUnderrun(generation?: number): void {
    if (!this.playbackActive || !this.activePlaybackId) return;
    // A signal from an older generation can land after a newer playback.start.
    if (generation !== undefined && generation !== this.activePlaybackGeneration) return;
    if (this.playbackEndReceived && this.committedSeq >= this.playbackLastSentSeq) return;
    this.midSpeechUnderruns++;
    this.openGapCounted = true;
    this.notify();
  }

  /** Audio resumed after an underrun; records the measured silent duration of counted gaps. */
  private handlePlaybackGap(durationMs: number, generation?: number): void {
    if (!this.openGapCounted) return;
    if (!this.playbackActive) return;
    // A stale or out-of-order gap must not consume the open gap of the active generation.
    if (generation !== undefined && generation !== this.activePlaybackGeneration) return;
    this.openGapCounted = false;
    const ms = Math.max(0, Math.round(durationMs));
    this.gapTotalMs += ms;
    if (ms > this.gapMaxMs) this.gapMaxMs = ms;
    this.notify();
  }

  /**
   * Reports a content-free playback outcome for the debug transcript lease.
   * Requires both the WS lease and the debug controller gate; otherwise a no-op.
   */
  private reportDebugPlayback(
    kind: DiagPlaybackKind,
    outcome: 'ok' | 'interrupted' | 'failed',
    reason?: DebugPlaybackReason
  ): void {
    if (kind !== 'cue' && kind !== 'reply') return;
    if (!this.activePlaybackId) return;
    if (this.activePlaybackEpoch !== this.wsClient.currentEpoch) return;
    // Bind to the capture lease that was authorized when playback started.
    if (
      this.activePlaybackCaptureGen === 0 ||
      this.activePlaybackCaptureGen !== this.debugWire.captureGeneration(Date.now())
    ) {
      return;
    }
    if (!this.debugWire.isAuthorized(Date.now()) || !debugReportingGateOpen()) return;
    const input: DebugPlaybackStatusInput = {
      playbackId: this.activePlaybackId,
      generation: this.activePlaybackGeneration,
      ...(kind === 'cue' ? { cue: outcome === 'ok' ? 'ok' : 'failed' } : { speech: outcome }),
      ...(reason ? { reason } : {}),
    };
    const frame = this.debugWire.buildPlaybackStatus(Date.now(), input);
    if (frame) this.wsClient.sendDebugPlaybackStatus(frame);
  }

  private completePlayback(playbackId: string, generation: number, seq: number): void {
    this.clearPlaybackWatchdog();
    if (
      this.playbackAttemptToken > 0 &&
      this.settledPlaybackAttemptToken === this.playbackAttemptToken
    ) {
      return;
    }
    if (this.playbackAttemptToken > 0) {
      this.settledPlaybackAttemptToken = this.playbackAttemptToken;
    }
    const acked = this.wsClient.ackPlayback(playbackId, generation, seq, 'completed', 1);
    if (acked) {
      if (!this.completedPlaybackIds.includes(playbackId)) {
        this.completedPlaybackIds.push(playbackId);
      }
      this.markProactiveCaptionCompleted(playbackId);
    }
    if (this.activePlaybackKind !== 'cue') {
      this.playbackFrameCounter.endAttempt(generation);
      this.audioEngine.endPlaybackAttempt?.(generation);
    }
    this.playbackActive = false;
    const diagKind = toDiagPlaybackKind(this.activePlaybackKind);
    this.diagnosticsStore.recordPlaybackEnded(diagKind, 'ok');
    this.reportDebugPlayback(diagKind, 'ok');
    if (this.activePlaybackKind === 'reply') {
      for (const msgId of this.activePlaybackMessageIds) {
        this.markMessageFirstCompleted(msgId);
        this.replyCards = this.replyCards.map((c) =>
          c.message_id === msgId ? { ...c, playback_state: 'completed' } : c
        );
        const prev = this.cardPlayStates[msgId];
        if (prev && (prev.phase === 'playing' || prev.phase === 'preparing')) {
          this.clearCardPlayTimer(msgId);
          this.setCardPlayState(msgId, {
            phase: 'idle',
            attemptId: null,
            failureCount: prev.failureCount,
            message: null,
            canRetry: true,
          });
        }
      }
    }
    if (this.errorIsTransientPlayback) {
      this.error = null;
      this.errorIsTransientPlayback = false;
    }
    this.notify();
  }

  private clearPlaybackWatchdog(): void {
    if (this.playbackWatchdogTimer !== null) {
      clearTimeout(this.playbackWatchdogTimer);
      this.playbackWatchdogTimer = null;
    }
  }

  private schedulePlaybackWatchdog(now = Date.now()): void {
    this.clearPlaybackWatchdog();
    if (
      !this.playbackActive ||
      !this.activePlaybackId ||
      this.activePlaybackGeneration < 1 ||
      this.settledPlaybackAttemptToken === this.playbackAttemptToken
    ) {
      return;
    }

    const frameDurationMs = Math.max(1, this.wsClient.audioFormat?.frame_duration_ms || 20);
    let deadlineMs: number;
    if (this.playbackEndReceived) {
      // Phase 2: post-generated drain stall.
      const remainingFrames = Math.max(0, this.playbackLastSentSeq - this.lastAckedSeq);
      const outstandingMs = remainingFrames * frameDurationMs;
      const anchor = Math.max(this.playbackEndReceivedAtMs, this.playbackLastRealProgressAtMs);
      deadlineMs = anchor + outstandingMs + PLAYBACK_WATCHDOG_DRAIN_GRACE_MS;
    } else if (this.bufferedSeq > this.lastAckedSeq) {
      // Phase 1a: pre-generated local buffer stall.
      const remainingFrames = this.bufferedSeq - this.lastAckedSeq;
      const outstandingMs = remainingFrames * frameDurationMs;
      const anchor = Math.max(
        this.playbackStartedAtMs,
        this.playbackBufferNonEmptySinceMs,
        this.playbackLastRealProgressAtMs
      );
      deadlineMs = anchor + outstandingMs + PLAYBACK_WATCHDOG_LOCAL_GRACE_MS;
    } else {
      // Phase 1b: pre-generated network stall.
      const anchor = Math.max(
        this.playbackStartedAtMs,
        this.playbackLastInboundAtMs,
        this.playbackLastRealProgressAtMs
      );
      deadlineMs = anchor + PLAYBACK_WATCHDOG_NET_GRACE_MS;
    }

    const delayMs = Math.max(0, deadlineMs - now);
    const scope: PlaybackWatchdogScope = {
      sessionId: this.wsClient.currentSessionId,
      epoch: this.activePlaybackEpoch,
      playbackId: this.activePlaybackId,
      generation: this.activePlaybackGeneration,
      attemptToken: this.playbackAttemptToken,
      attemptId: this.activePlaybackAttemptId,
    };
    this.playbackWatchdogTimer = setTimeout(() => {
      this.handlePlaybackWatchdogTimeout(scope);
    }, delayMs);
  }

  private handlePlaybackWatchdogTimeout(scope: PlaybackWatchdogScope): void {
    this.playbackWatchdogTimer = null;
    if (
      !this.playbackActive ||
      this.wsClient.currentSessionId !== scope.sessionId ||
      this.activePlaybackEpoch !== scope.epoch ||
      this.wsClient.currentEpoch !== scope.epoch ||
      this.activePlaybackId !== scope.playbackId ||
      this.activePlaybackGeneration !== scope.generation ||
      this.playbackAttemptToken !== scope.attemptToken ||
      this.activePlaybackAttemptId !== scope.attemptId ||
      this.settledPlaybackAttemptToken === scope.attemptToken
    ) {
      return;
    }
    const reason = this.playbackEndReceived ? 'playback_stalled' : 'playback_send_stalled';
    const isReply = this.activePlaybackKind === 'reply';
    const replyMessageIds = isReply ? [...this.activePlaybackMessageIds] : [];
    this.interruptPlayback(reason, false);
    if (isReply) {
      for (const msgId of replyMessageIds) {
        const prev = this.cardPlayStates[msgId];
        if (!prev || (prev.phase !== 'preparing' && prev.phase !== 'playing')) continue;
        this.clearCardPlayTimer(msgId);
        this.setCardPlayState(msgId, {
          phase: 'interrupted',
          attemptId: null,
          failureCount: prev.failureCount,
          message: null,
          canRetry: true,
        });
      }
    }
    this.notify();
  }

  private flushPlaybackOutput(minGeneration: number): void {
    this.playbackFrameCounter.flush(minGeneration);
    this.audioEngine.flushPlayback(minGeneration);
  }

  private resetPlaybackTracking(): void {
    this.clearPlaybackWatchdog();
    this.playbackAttemptToken++;
    this.settledPlaybackAttemptToken = -1;
    this.playbackStartedAtMs = 0;
    this.playbackEndReceivedAtMs = 0;
    this.playbackLastInboundAtMs = 0;
    this.playbackBufferNonEmptySinceMs = 0;
    this.playbackLastRealProgressAtMs = 0;
    this.playbackFrameCounter.reset();
    this.cueDrainGeneration = 0;
    this.activePlaybackKind = null;
    this.activePlaybackAutoMutedEligible = false;
    this.activePlaybackMessageIds = [];
    this.activeProactivePlaybackUpdateIds = [];
    this.activePlaybackAttemptId = null;
    this.activePlaybackRendition = null;
    this.activePlaybackFirstFrameAccepted = false;
    this.activePlaybackId = null;
    this.activePlaybackEpoch = 0;
    this.activePlaybackGeneration = 0;
    this.lastAckedSeq = -1;
    this.committedSeq = -1;
    this.bufferedSeq = -1;
    this.playbackEndReceived = false;
    this.playbackLastSentSeq = -1;
    this.completedPlaybackIds = [];
    this.supersededPlaybackIds = [];
    this.rejectedUnnegotiatedRecapAttempts = [];
  }

  private transitionPlayingReplyCards(nextState: 'interrupted' | 'pending'): boolean {
    let changed = false;
    const next = this.replyCards.map((card) => {
      if (card.playback_state !== 'playing') return card;
      changed = true;
      return { ...card, playback_state: nextState };
    });
    if (changed) {
      this.replyCards = next;
    }
    return changed;
  }

  private filterLiveOfferMessageIds(messageIds: readonly string[]): string[] {
    const seen = new Set<string>();
    const live: string[] = [];
    for (const id of messageIds) {
      if (
        !id ||
        seen.has(id) ||
        this.dismissedCardIds.has(id) ||
        this.completedCardIds.has(id) ||
        this.hydratedHistoryReplyIds.has(id)
      ) {
        continue;
      }
      const card = this.replyCards.find((c) => c.message_id === id);
      if (!card || card.playback_state === 'completed') {
        continue;
      }
      seen.add(id);
      live.push(id);
    }
    return live;
  }

  private clearOfferNotices(): boolean {
    const hadAny =
      this.catchupNotice !== null ||
      Object.keys(this.remainderNotices).length > 0 ||
      Object.keys(this.offerPlaybackMeta).length > 0;
    this.catchupNotice = null;
    this.remainderNotices = {};
    this.offerPlaybackMeta = {};
    return hadAny;
  }

  private removeCardFromOfferNotices(messageId: string): boolean {
    let changed = false;
    if (this.remainderNotices[messageId]) {
      const nextRemainder = { ...this.remainderNotices };
      delete nextRemainder[messageId];
      this.remainderNotices = nextRemainder;
      changed = true;
    }
    if (this.catchupNotice && this.catchupNotice.messageIds.includes(messageId)) {
      const remaining = this.filterLiveOfferMessageIds(
        this.catchupNotice.messageIds.filter((id) => id !== messageId)
      );
      if (remaining.length === 0) {
        this.catchupNotice = null;
      } else {
        this.catchupNotice = {
          ...this.catchupNotice,
          messageIds: remaining,
          text: formatCatchupNoticeText(remaining.length),
          seq: this.offerNoticeSeq++,
        };
      }
      changed = true;
    }
    return changed;
  }

  private applyOfferNotice(
    kind: OfferKind,
    rawMessageIds: readonly string[],
    text: string,
    audioSuppressed: boolean
  ): boolean {
    const liveIds = this.filterLiveOfferMessageIds(rawMessageIds);
    if (liveIds.length === 0) {
      return false;
    }
    if (kind === 'catchup_offer') {
      this.catchupNotice = {
        kind: 'catchup_offer',
        messageIds: liveIds,
        text: formatCatchupNoticeText(liveIds.length),
        audioSuppressed,
        seq: this.offerNoticeSeq++,
      };
      return true;
    }
    const nextRemainder = { ...this.remainderNotices };
    const displayText = text.trim() || DEFAULT_REMAINDER_NOTICE_TEXT;
    for (const id of liveIds) {
      nextRemainder[id] = {
        kind: 'remainder_offer',
        messageIds: [id],
        text: displayText,
        audioSuppressed,
        seq: this.offerNoticeSeq++,
      };
    }
    this.remainderNotices = nextRemainder;
    return true;
  }

  private recordRejectedUnnegotiatedRecapAttempt(
    epoch: number,
    playbackId: string,
    generation: number
  ): void {
    const exists = this.rejectedUnnegotiatedRecapAttempts.some(
      (r) => r.epoch === epoch && r.playbackId === playbackId && r.generation === generation
    );
    if (exists) return;
    this.rejectedUnnegotiatedRecapAttempts.push({ epoch, playbackId, generation });
    if (this.rejectedUnnegotiatedRecapAttempts.length > MAX_PLAYBACK_MESSAGE_IDS) {
      this.rejectedUnnegotiatedRecapAttempts =
        this.rejectedUnnegotiatedRecapAttempts.slice(-MAX_PLAYBACK_MESSAGE_IDS);
    }
  }

  private isRejectedUnnegotiatedRecapCaption(msg: CaptionUpdateMessage): boolean {
    if (msg.speaker !== 'assistant' || this.rejectedUnnegotiatedRecapAttempts.length === 0) {
      return false;
    }
    if (msg.playback_id === undefined && msg.generation === undefined) {
      return false;
    }
    return this.rejectedUnnegotiatedRecapAttempts.some((r) => {
      if (r.epoch !== msg.epoch) return false;
      if (msg.playback_id !== undefined && msg.generation !== undefined) {
        return r.playbackId === msg.playback_id && r.generation === msg.generation;
      }
      if (msg.playback_id !== undefined) {
        return r.playbackId === msg.playback_id;
      }
      return r.generation === msg.generation;
    });
  }

  private recordPlaybackProactiveMeta(
    playbackId: string,
    meta: {
      readonly kind: 'proactive_update' | 'proactive_digest';
      readonly targetId: string;
      readonly epoch: number;
      readonly generation: number;
      readonly rendition?: RenditionKind;
      readonly suppressed?: boolean;
    }
  ): void {
    const nextMeta = {
      ...this.playbackProactiveMeta,
      [playbackId]: meta,
    };
    const keys = Object.keys(nextMeta);
    if (keys.length > MAX_PLAYBACK_MESSAGE_IDS) {
      const evicted = nextMeta[keys[0]];
      if (evicted) {
        const prevWm = this.evictedProactiveHighWatermark;
        if (
          !prevWm ||
          evicted.epoch > prevWm.epoch ||
          (evicted.epoch === prevWm.epoch && evicted.generation > prevWm.generation)
        ) {
          this.evictedProactiveHighWatermark = {
            epoch: evicted.epoch,
            generation: evicted.generation,
          };
        }
      }
      delete nextMeta[keys[0]];
    }
    this.playbackProactiveMeta = nextMeta;
  }

  private recordCurrentProactiveTargetPlayback(
    targetKey: string,
    fence: {
      readonly playbackId: string;
      readonly epoch: number;
      readonly generation: number;
    }
  ): void {
    const nextFences = { ...this.currentProactivePlaybackByTarget };
    if (targetKey in nextFences) {
      delete nextFences[targetKey];
    }
    nextFences[targetKey] = fence;
    const keys = Object.keys(nextFences);
    if (keys.length > MAX_PLAYBACK_MESSAGE_IDS) {
      delete nextFences[keys[0]];
    }
    this.currentProactivePlaybackByTarget = nextFences;
  }

  private setBoundedProactiveCaption(
    kind: 'proactive_update' | 'proactive_digest',
    targetId: string,
    entry: VoiceCaptionEntry
  ): void {
    const prev =
      kind === 'proactive_update' ? this.proactiveUpdateCaptions : this.proactiveDigestCaptions;
    const next: Record<string, VoiceCaptionEntry> = { ...prev };
    // Re-insert so the most recently spoken target stays newest for bounded eviction.
    if (targetId in next) {
      delete next[targetId];
    }
    next[targetId] = entry;
    const keys = Object.keys(next);
    if (keys.length > MAX_PLAYBACK_MESSAGE_IDS) {
      delete next[keys[0]];
    }
    if (kind === 'proactive_update') {
      this.proactiveUpdateCaptions = next;
    } else {
      this.proactiveDigestCaptions = next;
    }
  }

  private markProactiveCaptionCompleted(playbackId: string): void {
    const meta = this.playbackProactiveMeta[playbackId];
    if (!meta || meta.suppressed || !meta.targetId) return;
    const fence = this.currentProactivePlaybackByTarget[`${meta.kind}:${meta.targetId}`];
    if (fence && fence.playbackId !== playbackId) {
      return;
    }
    const map =
      meta.kind === 'proactive_update'
        ? this.proactiveUpdateCaptions
        : this.proactiveDigestCaptions;
    const existing = map[meta.targetId];
    if (
      !existing ||
      existing.playbackId !== playbackId ||
      existing.interrupted ||
      existing.playbackCompleted
    ) {
      return;
    }
    this.setBoundedProactiveCaption(meta.kind, meta.targetId, {
      ...existing,
      playbackCompleted: true,
    });
  }

  private handleCaptionUpdate(msg: CaptionUpdateMessage): void {
    if (this.isRejectedUnnegotiatedRecapCaption(msg)) {
      return;
    }
    if (msg.recap_id !== undefined || msg.recap_status !== undefined) {
      this.handleRecapCaptionUpdate(msg);
      return;
    }

    const proactiveMeta = msg.playback_id ? this.playbackProactiveMeta[msg.playback_id] : undefined;
    if (proactiveMeta && !msg.utterance_id && !msg.request_id) {
      if (proactiveMeta.suppressed || !proactiveMeta.targetId) {
        return;
      }
      const targetKey = `${proactiveMeta.kind}:${proactiveMeta.targetId}`;
      const fence = this.currentProactivePlaybackByTarget[targetKey];
      const msgGeneration = msg.generation ?? proactiveMeta.generation;
      if (fence) {
        if (msg.playback_id !== fence.playbackId) {
          return;
        }
        if (
          msg.epoch < fence.epoch ||
          (msg.epoch === fence.epoch && msgGeneration < fence.generation)
        ) {
          return;
        }
      }
      const currentMap =
        proactiveMeta.kind === 'proactive_update'
          ? this.proactiveUpdateCaptions
          : this.proactiveDigestCaptions;
      const existing = currentMap[proactiveMeta.targetId];
      if (existing) {
        if (msg.epoch < existing.epoch) {
          return;
        }
        if (
          msg.epoch === existing.epoch &&
          existing.generation !== undefined &&
          msgGeneration < existing.generation
        ) {
          return;
        }
        if (existing.playbackId === msg.playback_id) {
          if (msg.seq < existing.seq) {
            return;
          }
          if (existing.final && !msg.final) {
            return;
          }
        }
      }
      const resolvedProactiveRendition = msg.rendition ?? proactiveMeta.rendition;
      const playbackCompleted =
        Boolean(
          (msg.playback_id && this.completedPlaybackIds.includes(msg.playback_id)) ||
          (existing?.playbackId === msg.playback_id && existing.playbackCompleted)
        ) && !msg.interrupted;
      const entry: VoiceCaptionEntry = {
        epoch: msg.epoch,
        spanId: msg.span_id,
        speaker: msg.speaker,
        text: msg.text,
        final: msg.final,
        interrupted: Boolean(msg.interrupted),
        seq: msg.seq,
        ...(msg.playback_id !== undefined ? { playbackId: msg.playback_id } : {}),
        generation: msgGeneration,
        ...(resolvedProactiveRendition !== undefined
          ? { rendition: resolvedProactiveRendition }
          : {}),
        ...(playbackCompleted ? { playbackCompleted: true } : {}),
      };
      this.setBoundedProactiveCaption(proactiveMeta.kind, proactiveMeta.targetId, entry);
      this.notify();
      return;
    }

    const meta = msg.playback_id ? this.offerPlaybackMeta[msg.playback_id] : undefined;
    const offerKind: OfferKind | undefined = msg.offer_kind ?? meta?.kind;
    if (offerKind) {
      const rawIds =
        Array.isArray(msg.message_ids) && msg.message_ids.length > 0
          ? msg.message_ids
          : (meta?.messageIds ?? []);
      const audioSuppressed = !msg.playback_id;
      if (this.applyOfferNotice(offerKind, rawIds, msg.text, audioSuppressed)) {
        this.notify();
      }
      return;
    }
    const resolvedRendition =
      msg.rendition ?? (msg.playback_id ? this.playbackRenditions[msg.playback_id] : undefined);
    const resolvedAttemptId =
      msg.attempt_id ?? (msg.playback_id ? this.playbackAttemptIds[msg.playback_id] : undefined);

    if (
      resolvedAttemptId &&
      (this.supersededAttemptIds.has(resolvedAttemptId) ||
        this.failedAttemptIds.has(resolvedAttemptId))
    ) {
      return;
    }

    if (msg.playback_id) {
      const boundMsgIds = this.playbackMessageIds[msg.playback_id];
      if (boundMsgIds && boundMsgIds.length > 0) {
        if (boundMsgIds.every((id) => this.dismissedCardIds.has(id))) {
          return;
        }
        for (const id of boundMsgIds) {
          const playState = this.cardPlayStates[id];
          if (playState && (playState.phase === 'preparing' || playState.phase === 'playing')) {
            if (
              resolvedAttemptId &&
              playState.attemptId &&
              playState.attemptId !== resolvedAttemptId
            ) {
              return;
            }
            if (
              resolvedRendition &&
              playState.rendition &&
              playState.rendition !== resolvedRendition
            ) {
              return;
            }
          }
        }
      } else if (
        msg.speaker === 'assistant' &&
        !msg.utterance_id &&
        !msg.request_id &&
        msg.playback_id !== this.activePlaybackId
      ) {
        // Fail closed on stale unrecognized playback-bound assistant captions
        // (for example a redacted or superseded proactive playback_id evicted
        // from the bounded playbackProactiveMeta map).
        const wm = this.evictedProactiveHighWatermark;
        const staleByEviction =
          wm !== null &&
          (msg.epoch < wm.epoch ||
            (msg.epoch === wm.epoch &&
              (msg.generation === undefined || msg.generation <= wm.generation)));
        const staleByActiveGeneration =
          msg.generation !== undefined &&
          this.activePlaybackGeneration > 0 &&
          (msg.epoch < this.activePlaybackEpoch || msg.generation < this.activePlaybackGeneration);
        if (staleByEviction || staleByActiveGeneration) {
          return;
        }
      }
    }
    const idx = this.captions.findIndex((c) => c.spanId === msg.span_id);
    const prev = idx >= 0 ? this.captions[idx] : undefined;
    if (!this.captionMeta[msg.span_id]) {
      this.captionMeta[msg.span_id] = {
        receivedAtMs: Date.now(),
        orderSeq: this.feedOrderCounter++,
      };
    }
    const outcomeKind = msg.outcome_kind ?? prev?.outcomeKind;
    const turnRef = msg.turn_ref ?? prev?.turnRef;
    const entry: VoiceCaptionEntry = {
      epoch: msg.epoch,
      spanId: msg.span_id,
      speaker: msg.speaker,
      text: msg.text,
      final: msg.final,
      interrupted: Boolean(msg.interrupted),
      seq: msg.seq,
      ...(msg.playback_id !== undefined ? { playbackId: msg.playback_id } : {}),
      ...(msg.generation !== undefined ? { generation: msg.generation } : {}),
      ...(msg.request_id !== undefined ? { requestId: msg.request_id } : {}),
      ...(msg.utterance_id !== undefined ? { utteranceId: msg.utterance_id } : {}),
      ...(resolvedRendition !== undefined ? { rendition: resolvedRendition } : {}),
      ...(resolvedAttemptId !== undefined ? { attemptId: resolvedAttemptId } : {}),
      ...(outcomeKind !== undefined ? { outcomeKind } : {}),
      ...(turnRef !== undefined ? { turnRef } : {}),
    };
    const next = [...this.captions];
    if (idx >= 0) {
      next[idx] = entry;
    } else {
      next.push(entry);
    }
    this.captions = next.slice(-MAX_CAPTIONS);
    this.notify();
  }

  private handleRecapCaptionUpdate(msg: CaptionUpdateMessage): void {
    const status = msg.recap_status;
    if (!status) return;
    const recapId = msg.recap_id ?? this.catchupRecap?.recapId ?? msg.span_id;
    if (this.clearedRecapIds.has(recapId)) {
      return;
    }
    const text = msg.text.trim();
    if (status === 'interrupted' && text.length === 0) {
      // Mid-playback dismissal, access loss, or involuntary interruption:
      // clear stale combined recap text completely with no automatic retry.
      this.clearedRecapIds.add(recapId);
      if (
        this.playbackActive &&
        this.activePlaybackKind === 'catchup_recap' &&
        this.activePlaybackGeneration >= 1
      ) {
        const nextMinGen = this.activePlaybackGeneration + 1;
        this.clearPlaybackWatchdog();
        this.flushPlaybackOutput(nextMinGen);
        this.wsClient.fencePlaybackGeneration(nextMinGen);
        this.playbackActive = false;
      }
      this.catchupRecap = null;
      this.notify();
      return;
    }

    if (this.stoppedRecapIds.has(recapId) && (status === 'playing' || status === 'completed')) {
      return;
    }

    const rawMessageIds = Array.isArray(msg.message_ids)
      ? msg.message_ids
      : this.catchupRecap && this.catchupRecap.recapId === recapId
        ? [...this.catchupRecap.messageIds]
        : [];
    // Never render combined recap prose that covered a dismissed item or has no live items.
    if (rawMessageIds.length === 0 || rawMessageIds.some((id) => this.dismissedCardIds.has(id))) {
      this.clearedRecapIds.add(recapId);
      if (this.catchupRecap?.recapId === recapId) {
        this.catchupRecap = null;
        this.notify();
      }
      return;
    }

    if (status === 'stopped') {
      this.stoppedRecapIds.add(recapId);
    }

    const messageIds = [...rawMessageIds];
    const resolvedText =
      status === 'playing'
        ? text
        : text || (this.catchupRecap?.recapId === recapId ? this.catchupRecap.text : '');

    // Never inherit missing playback tuple fields from sameRecap; presentation
    // confirmation requires explicit (epoch, recap_id, playback_id, generation).
    const explicitEpoch =
      typeof msg.epoch === 'number' && Number.isInteger(msg.epoch) && msg.epoch >= 1
        ? msg.epoch
        : undefined;
    const explicitPlaybackId =
      typeof msg.playback_id === 'string' && msg.playback_id.trim().length > 0
        ? msg.playback_id.trim()
        : undefined;
    const explicitGeneration =
      typeof msg.generation === 'number' && Number.isInteger(msg.generation) && msg.generation >= 1
        ? msg.generation
        : undefined;

    this.catchupRecap = {
      recapId,
      messageIds,
      text: resolvedText,
      status,
      audioSuppressed: status === 'count_only',
      ...(explicitEpoch !== undefined ? { epoch: explicitEpoch } : {}),
      ...(explicitPlaybackId !== undefined ? { playbackId: explicitPlaybackId } : {}),
      ...(explicitGeneration !== undefined ? { generation: explicitGeneration } : {}),
    };

    if (status === 'completed' && messageIds.length > 0) {
      const idSet = new Set(messageIds);
      let cardsChanged = false;
      const nextCards = this.replyCards.map((card) => {
        if (
          idSet.has(card.message_id) &&
          card.playback_state !== 'completed' &&
          card.recap_outcome !== 'completed'
        ) {
          cardsChanged = true;
          return { ...card, recap_outcome: 'completed' as const };
        }
        return card;
      });
      if (cardsChanged) {
        this.replyCards = nextCards;
      }
    }

    this.notify();
  }

  /**
   * Shared by transport loss and explicit Disconnect: stops capture & local
   * listening immediately, discards outbound audio, preserves pending
   * replies/cards (clearing stale 'playing' state), and never auto-restarts.
   */
  private endLocalSessionActivity(): void {
    this.manualPlayUnlockSeq++;
    if (this.hotwordArmed || (this.acquiringMic && this.activeTrigger === 'hotword')) {
      this.disarmHotword('transport_lost');
    }
    this.localListening = false;
    this.stopCapture('transport_lost', 'discard');
    this.handleAutoTransportLoss();
    if (this.playbackActive) {
      this.clearPlaybackWatchdog();
      this.flushPlaybackOutput(this.activePlaybackGeneration + 1);
      this.playbackActive = false;
    }
    this.playbackEndReceived = false;
    this.clearOfferNotices();
    if (this.catchupRecap) {
      this.clearedRecapIds.add(this.catchupRecap.recapId);
      this.catchupRecap = null;
    }
    this.presentedRecapKeys.clear();
    this.lastSentVisible = false;
    this.transitionPlayingReplyCards('interrupted');
    // End any in-flight card play attempts promptly on disconnect.
    for (const [id, state] of Object.entries(this.cardPlayStates)) {
      if (state.phase === 'preparing') {
        this.clearCardPlayTimer(id);
        this.setCardPlayState(id, {
          phase: 'disconnected',
          attemptId: null,
          failureCount: state.failureCount,
          message: CARD_PLAY_DISCONNECTED_COPY,
          canRetry: false,
          announce: CARD_PLAY_DISCONNECTED_COPY,
        });
      } else if (state.phase === 'playing') {
        this.clearCardPlayTimer(id);
        this.setCardPlayState(id, {
          phase: 'interrupted',
          attemptId: null,
          failureCount: state.failureCount,
          message: null,
          canRetry: true,
        });
      }
    }
    // The Hub-side focus is not assumed to survive.
    this.focusedMessageId = null;
    this.focusNotice = null;
  }

  private handleTransportClose(info: VoiceCloseInfo): void {
    this.outputVerifySeq++;
    this.pendingGestureClaim = null;
    this.nextConnectClaimPlayback = false;
    this.connectAttemptClaimPlayback = false;
    this.connectHelloInterruptionSeq = null;
    this.connectHelloSentAudioReady = false;
    this.connectInFlight = null;
    notifyDebugSessionLost();
    this.debugWire.onSessionLost();
    const wire = this.debugWire.getState();
    if (wire.active || wire.explicitStartPending) this.debugWire.fence();
    this.stopReadinessRenewal();
    this.sessionHelp = null;
    this.endLocalSessionActivity();
    if (info.ordinaryIdle) {
      // Neutral mic-off with reconnect guidance. An error already on screen
      // (for example one that preceded this close) stays visible.
      if (!this.error) this.micOffReason = IDLE_TIMEOUT_RECONNECT_TEXT;
      this.micOffNoticePending = false;
    } else if (info.protocolCode !== 'client_exit') {
      const providerUnconfigured = info.errorCode === 'provider_error' && info.terminal;
      if (info.code === 4401) this.reconnectNeedsPreflight = true;
      this.error = {
        kind: 'transport',
        // 4401 is opaque: no inference of expiry or revocation is shown.
        message: info.code === 4401 ? RECONNECT_PREFLIGHT_COPY : info.userMessage,
        recoverable: !info.terminal,
        ...(providerUnconfigured ? { providerUnconfigured: true } : {}),
      };
      this.errorIsTransientPlayback = false;
    }
    if (info.errorCode === 'voice_config_changed') {
      this.diagnosticsStore.setProviderFamily('unknown');
    }
    if (
      info.protocolCode !== 'client_exit' &&
      !info.terminal &&
      (this.lastSessionContinuityActive || this.unresolvedIntents.length > 0) &&
      (this.uncertainUtteranceIds.length > 0 || this.unresolvedIntents.length > 0)
    ) {
      void this.refreshContinuityStatus();
    }
    this.diagnosticsStore.recordClose({
      code: info.code,
      closeReason: info.closeReason,
      errorCode: info.errorCode,
      protocolCode: info.protocolCode,
      reason: info.reason,
      supportRef: info.supportRef,
      initiatingSide: info.initiatingSide,
      ordinaryIdle: info.ordinaryIdle,
    });
    this.notify();
  }

  private buildPlaybackCursor(): PlaybackCursor | undefined {
    if (!this.wsClient.currentSessionId) return undefined;
    return {
      ...(this.activePlaybackId ? { playback_id: this.activePlaybackId } : {}),
      ...(this.activePlaybackGeneration >= 1 ? { generation: this.activePlaybackGeneration } : {}),
      last_acked_seq: this.lastAckedSeq,
      committed_seq: Math.max(this.lastAckedSeq, this.committedSeq),
      buffered_seq: Math.max(this.lastAckedSeq, this.committedSeq, this.bufferedSeq),
      ...(this.completedPlaybackIds.length > 0
        ? { completed_ids: [...this.completedPlaybackIds] }
        : {}),
      ...(this.supersededPlaybackIds.length > 0
        ? { superseded_ids: [...this.supersededPlaybackIds] }
        : {}),
    };
  }

  private notify(): void {
    const snapshot = this.getState();
    const pendingReplyCount = snapshot.replyCards.filter(
      (c) => !this.hydratedHistoryReplyIds.has(c.message_id) && c.playback_state !== 'completed'
    ).length;
    publishVoiceChromeSnapshot({
      micState: snapshot.micState,
      connectionState: snapshot.connectionState,
      localListening: snapshot.localListening,
      pendingReplyCount,
      playbackActive: snapshot.playbackActive,
      errorMessage: snapshot.error?.message ?? null,
      inputMeter: snapshot.inputMeter,
      turnPhase: snapshot.turnPhase,
      pendingTurns: snapshot.pendingTurns,
      micOffReason: snapshot.micOffReason,
      longMessageWarning: snapshot.longMessageWarning,
    });
    for (const listener of this.listeners) {
      listener(snapshot);
    }
  }

  private readonly handleWindowBlur = (): void => {
    // Hold-to-talk cancels on blur; active toggle-talk survives focus changes.
    if ((this.micState !== 'mic_off' || this.acquiringMic) && this.activeTrigger === 'ptt') {
      this.stopCapture('focus_lost', 'discard');
    }
  };

  private readonly handleVisibilityChange = (): void => {
    const hidden = typeof document !== 'undefined' && document.visibilityState === 'hidden';
    const visible = !hidden;
    if (hidden) {
      this.outputInterrupted = false;
      this.lastUserHesitating = false;
    }
    if (this.autoListening || this.isAutoTurnMode() || this.awayWhileHidden) {
      if (hidden) {
        // Hands-free: leaving the tab ends capture at once and withholds playback.
        this.awayWhileHidden = true;
        if (this.playbackActive) this.interruptPlayback('page_hidden');
        this.stopListening('hidden');
        this.wsClient.sendActivityUpdate('away', 'mic_off', this.currentRoutePath(), {
          visible: false,
          audio_ready: false,
          user_hesitating: false,
        });
        this.lastSentVisible = false;
      } else if (this.awayWhileHidden) {
        this.awayWhileHidden = false;
        if (this.micState === 'mic_off') {
          this.lastUserHesitating = false;
        }
        this.wsClient.sendActivityUpdate('active', this.micState, this.currentRoutePath(), {
          visible: true,
          audio_ready: this.audioReady,
          user_hesitating: this.micState === 'mic_off' ? false : this.lastUserHesitating,
        });
        this.lastSentVisible = true;
        // Foreground state is restored; give the Hub fresh proof right away.
        this.syncReadinessAfterVisibility(true);
        this.visibilityRevision++;
        this.notify();
      }
      return;
    }
    if (this.micState === 'mic_off') {
      this.lastUserHesitating = false;
    }
    this.wsClient.sendActivityUpdate(
      visible ? 'active' : 'background',
      this.micState,
      this.currentRoutePath(),
      {
        visible,
        audio_ready: visible && this.audioReady,
        user_hesitating: this.micState === 'mic_off' ? false : this.lastUserHesitating,
      }
    );
    this.lastSentVisible = visible;
    this.syncReadinessAfterVisibility(visible);
    if (visible) {
      this.visibilityRevision++;
      this.notify();
    }
    if (hidden) {
      if (this.hotwordArmed || (this.acquiringMic && this.activeTrigger === 'hotword')) {
        this.disarmHotword('hidden');
      } else if (this.micState !== 'mic_off' || this.acquiringMic) {
        this.stopCapture('focus_lost', 'discard');
      }
    }
  };

  /**
   * Quiet mic-off readiness renewal. Runs on its own timer, never on the
   * heartbeat, so it cannot start capture, send activity.update, or reset the
   * idle clock. Sends nothing unless the Hub granted app_readiness_v1.
   */
  private startReadinessRenewal(): void {
    this.stopReadinessRenewal();
    if (!this.wsClient.appReadinessGranted) return;
    this.readinessTimer = setInterval(() => this.sendReadiness(), READINESS_RENEWAL_INTERVAL_MS);
    this.sendReadiness();
  }

  private stopReadinessRenewal(): void {
    this.outputInterrupted = false;
    this.hubAudioReadySyncNeeded = false;
    if (this.readinessTimer !== null) {
      clearInterval(this.readinessTimer);
      this.readinessTimer = null;
    }
  }

  /**
   * Output suspension while quiet: mark output not-ready locally and tell the
   * Hub immediately so it stops treating this tab as playable. Renewal resumes
   * only after the output context is verifiably running again.
   */
  private invalidateReadinessOnOutputLoss(): void {
    this.outputInterruptionSeq++;
    this.pendingGestureClaim = null;
    // Only an already-armed, renewing tab may auto-rearm after the context
    // recovers; a stale interruption must never arm anything else.
    const visible = typeof document === 'undefined' || document.visibilityState === 'visible';
    this.outputInterrupted =
      this.readinessTimer !== null && this.audioReadyValue && visible && !this.awayWhileHidden;
    this.audioReadyValue = false;
    if (this.readinessTimer === null) return;
    this.hubAudioReadySyncNeeded = true;
    this.wsClient.sendAppReadiness(visible, false, this.micState);
  }

  private syncReadinessAfterVisibility(visible: boolean): void {
    if (visible) this.sendReadiness();
  }

  /** Sends one readiness frame iff foreground, audio-ready, mic-off and granted. */
  private sendReadiness(): void {
    if (this.readinessTimer === null) return;
    if (typeof document !== 'undefined' && document.visibilityState !== 'visible') return;
    if (this.awayWhileHidden) return;
    if (this.outputInterrupted && this.audioEngine.isOutputRunning?.() === true) {
      // Output recovered on its own after an interruption of an armed tab.
      // `hubAudioReadySyncNeeded` intentionally remains true until an explicit
      // `activity.update(audio_ready: true)` re-arms Hub `s.audioReady`.
      this.outputInterrupted = false;
      this.audioReadyValue = true;
    }
    if (!this.audioReadyValue) return;
    // Fail closed: every positive frame needs a verifiably running output
    // context. An engine that cannot report it never renews.
    if (this.audioEngine.isOutputRunning?.() !== true) return;
    if (this.micState !== 'mic_off' || this.acquiringMic || this.autoListening) return;
    this.wsClient.sendAppReadiness(true, true, 'mic_off');
  }

  private readonly handlePageHide = (): void => {
    if (
      this.hotwordArmed ||
      this.hotwordState === 'preparing' ||
      (this.acquiringMic && this.activeTrigger === 'hotword')
    ) {
      this.disarmHotword('teardown');
    }
  };

  private readonly handleRequestMicOff = (): void => {
    this.micOff();
  };

  private readonly handleWindowKeyDown = (e: KeyboardEvent): void => {
    if (
      e.key === 'Escape' &&
      (this.micState !== 'mic_off' || this.acquiringMic || this.hotwordArmed)
    ) {
      if (this.hotwordArmed || (this.acquiringMic && this.activeTrigger === 'hotword')) {
        this.disarmHotword('stop');
      } else {
        this.stopCapture('cancel', 'discard');
      }
    }
  };

  private readonly handlePreferencesChanged = (): void => {
    // Switching activation mode stops active capture and local detection,
    // discards unsent input, releases the device, and never auto-restarts.
    this.diagnosticsStore.setActivationMode(this.isAutoTurnMode() ? 'hands_free' : 'manual');
    if (this.hotwordArmed || (this.acquiringMic && this.activeTrigger === 'hotword')) {
      this.disarmHotword('mode_change');
      this.notify();
      return;
    }
    const hadLocal = this.localListening;
    this.localListening = false;
    if (this.hotwordState !== 'disarmed') {
      this.hotwordState = 'disarmed';
    }
    const wasActive = this.micState !== 'mic_off' || this.acquiringMic;
    this.stopCapture('stop', 'discard');
    if (hadLocal && !wasActive) {
      this.notify();
    } else if (!wasActive) {
      this.notify();
    }
  };

  private readonly handleCapabilitiesChanged = (): void => {
    // If the saved mode became unavailable, stop capture & local detection.
    // Restoring a capability must NEVER start capture or arm the microphone.
    if (getEffectiveVoiceMode() === null) {
      if (this.hotwordArmed || (this.acquiringMic && this.activeTrigger === 'hotword')) {
        this.disarmHotword('unavailable');
        return;
      }
      const hadLocal = this.localListening;
      this.localListening = false;
      const wasActive = this.micState !== 'mic_off' || this.acquiringMic;
      this.stopCapture('stop', 'discard');
      if (hadLocal && !wasActive) {
        this.notify();
      }
    }
  };

  private readonly handleExperimentChanged = (event: Event): void => {
    const enabled = (event as CustomEvent<VoiceExperimentChangedDetail>).detail?.enabled;
    if (enabled === false) {
      this.hydrationToken++;
      this.historyHydrationToken++;
      const hydrationWasLoading =
        this.hydration === 'loading' || this.historyHydration === 'loading';
      if (this.hydration === 'loading') {
        this.hydration = 'idle';
      }
      if (this.historyHydration === 'loading') {
        this.historyHydration = 'idle';
      }
      if (hydrationWasLoading) {
        this.notify();
      }
      const hadLocal = this.localListening;
      const hadPlayback = this.playbackActive;
      this.localListening = false;
      this.stopCapture('transport_lost', 'discard');
      if (hadPlayback) {
        this.clearPlaybackWatchdog();
        this.flushPlaybackOutput(this.activePlaybackGeneration + 1);
        this.playbackActive = false;
      }
      this.playbackEndReceived = false;
      const clearedOffers = this.clearOfferNotices();
      const hadRecap = this.catchupRecap !== null;
      if (this.catchupRecap) {
        this.clearedRecapIds.add(this.catchupRecap.recapId);
        this.catchupRecap = null;
      }
      const clearedCards = this.transitionPlayingReplyCards('interrupted');
      this.wsClient.close('client_exit', 'experiment_disabled');
      if (hadLocal || hadPlayback || clearedCards || clearedOffers || hadRecap) {
        this.notify();
      }
    }
  };

  private attachTrackEndedListeners(stream: MediaStream, token: number): void {
    this.clearTrackEndedListeners();
    const tracks =
      typeof stream.getAudioTracks === 'function'
        ? stream.getAudioTracks()
        : typeof stream.getTracks === 'function'
          ? stream.getTracks()
          : [];
    for (const track of tracks) {
      if (typeof track.addEventListener !== 'function') continue;
      const onEnded = (): void => {
        if (token === this.captureToken && this.micState !== 'mic_off') {
          if (this.hotwordArmed || this.activeTrigger === 'hotword') {
            this.disarmHotword('permission_loss');
          } else {
            this.localListening = false;
            this.cancelActiveInput('focus_lost');
          }
        }
      };
      track.addEventListener('ended', onEnded);
      this.detachTrackEndedListeners.push(() => {
        track.removeEventListener?.('ended', onEnded);
      });
    }
  }

  /** Content-free local readback of source vs converted levels (diagnostics only). */
  get inputDiagnostics(): VoiceInputDiagnostics | null {
    return this.inputMeter.diagnostics();
  }

  private startInputMeter(stream: MediaStream, token: number): void {
    this.clearInputMeter();
    const track =
      typeof stream.getAudioTracks === 'function' ? (stream.getAudioTracks()[0] ?? null) : null;
    this.inputMeter.start(track);
    this.inputMeterView = this.inputMeter.view();
    // Re-evaluate on a timer so warm-up expiry and mute changes surface without frames.
    this.inputMeterTimer = setInterval(() => {
      if (token !== this.captureToken) return;
      this.refreshInputMeter();
    }, INPUT_METER_REFRESH_MS);
    if (track && typeof track.addEventListener === 'function') {
      const refresh = (): void => {
        if (token === this.captureToken) this.refreshInputMeter();
      };
      track.addEventListener('mute', refresh);
      track.addEventListener('unmute', refresh);
      this.detachTrackEndedListeners.push(() => {
        track.removeEventListener?.('mute', refresh);
        track.removeEventListener?.('unmute', refresh);
      });
    }
  }

  /** Publishes the meter view only when something visible changed. */
  private refreshInputMeter(): void {
    const raw = this.inputMeter.view();
    const prev = this.inputMeterView;
    const next = raw ? { ...raw, level: smoothLevel(prev?.level ?? 0, raw.level) } : null;
    if (
      next?.status === prev?.status &&
      next?.bucket === prev?.bucket &&
      next?.level === prev?.level &&
      next?.deviceLabel === prev?.deviceLabel &&
      next?.warmingUp === prev?.warmingUp
    ) {
      return;
    }
    this.inputMeterView = next;
    this.notify();
  }

  /** Clears level and warnings immediately; the caller notifies. */
  private clearInputMeter(): void {
    if (this.inputMeterTimer !== null) {
      clearInterval(this.inputMeterTimer);
      this.inputMeterTimer = null;
    }
    this.inputMeter.stop();
    this.inputMeterView = null;
  }

  private clearTrackEndedListeners(): void {
    for (const detach of this.detachTrackEndedListeners) {
      detach();
    }
    this.detachTrackEndedListeners = [];
  }

  private readonly handleAccountTeardownEvent = (): void => {
    if (
      this.hotwordArmed ||
      this.hotwordState === 'preparing' ||
      (this.acquiringMic && this.activeTrigger === 'hotword')
    ) {
      this.disarmHotword('teardown');
    }
    this.providerHydrationToken++;
    this.diagnosticsStore.clear();
    this.diagnosticsStore.setProviderFamily('unknown');
    this.notify();
  };

  private attachGlobalListeners(): void {
    if (this.globalListenersAttached || typeof window === 'undefined') return;
    this.globalListenersAttached = true;
    window.addEventListener('blur', this.handleWindowBlur);
    window.addEventListener('keydown', this.handleWindowKeyDown);
    window.addEventListener('pagehide', this.handlePageHide);
    window.addEventListener(VOICE_REQUEST_MIC_OFF_EVENT, this.handleRequestMicOff);
    window.addEventListener(VOICE_PREFERENCES_CHANGED_EVENT, this.handlePreferencesChanged);
    window.addEventListener(VOICE_CAPABILITIES_CHANGED_EVENT, this.handleCapabilitiesChanged);
    window.addEventListener(VOICE_EXPERIMENT_CHANGED_EVENT, this.handleExperimentChanged);
    window.addEventListener(ACCOUNT_TEARDOWN_EVENT, this.handleAccountTeardownEvent);
    stateManager.addEventListener('voice-memory-updated', this.handleSseVoiceMemoryUpdated);
    if (typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', this.handleVisibilityChange);
    }
  }

  private handleContinuityReady(ready: SessionReadyMessage): boolean {
    if (ready.continuation_id) {
      this.continuityStorage.setContinuationId(ready.continuation_id);
    }
    this.continuationVerified = ready.continuation_verified === true;
    this.continuityDegraded = ready.continuity_degraded === true;

    let playbackClaimGranted = false;
    if (this.wsClient.continuityGranted) {
      this.lastSessionContinuityActive = !this.continuityDegraded;
      const prevGen = this.playbackLeaseGeneration;
      const incomingGen = ready.playback_lease_generation;
      this.playbackOwner =
        typeof ready.playback_owner === 'boolean' ? ready.playback_owner : !this.continuityDegraded;
      // session.ready carries no holder evidence: a non-owner is "unknown",
      // never "elsewhere". Positive evidence arrives via playback.lease or
      // the continuity status fetch.
      this.playbackActiveElsewhere = false;
      this.playbackLeaseAnnouncement = '';
      this.playbackMovePending = false;
      this.playbackLeaseSeq++;
      this.playbackLeaseGeneration = incomingGen ?? 0;
      const isCurrentGen =
        typeof incomingGen === 'number' && incomingGen > 0 && incomingGen >= prevGen;
      // Require explicit positive ownership evidence from a current, non-degraded
      // continuity-enabled session before notifying sibling tabs; local compatibility
      // defaults (absent playback_owner, unnegotiated continuity, or regressed generation)
      // never trigger sibling takeover.
      playbackClaimGranted =
        ready.playback_owner === true && !this.continuityDegraded && isCurrentGen;
    } else {
      this.playbackOwner = true;
      this.playbackActiveElsewhere = false;
      this.playbackLeaseGeneration = 0;
    }

    if (Array.isArray(ready.unresolved_intents)) {
      this.applyUnresolvedIntents(ready.unresolved_intents);
    }
    return playbackClaimGranted;
  }

  private handleTurnCommitted(msg: TurnCommittedMessage): void {
    const createdMs = Date.parse(msg.created_at);
    const deadlineMs = Number.isFinite(createdMs)
      ? createdMs + CONTINUITY_RECONCILE_WINDOW_MS
      : Date.now() + CONTINUITY_RECONCILE_WINDOW_MS;
    const summary: UnresolvedIntentSummary = {
      request_id: msg.request_id,
      ...(msg.utterance_id ? { utterance_id: msg.utterance_id } : {}),
      stage: msg.stage,
      created_at: msg.created_at,
      reconcile_deadline_at: new Date(deadlineMs).toISOString(),
    };
    const existingIdx = this.unresolvedIntents.findIndex((i) => i.request_id === msg.request_id);
    if (existingIdx >= 0) {
      const next = [...this.unresolvedIntents];
      next[existingIdx] = { ...next[existingIdx], ...summary };
      this.unresolvedIntents = next;
    } else {
      this.unresolvedIntents = [summary, ...this.unresolvedIntents].slice(0, MAX_RECEIPTS);
    }
    this.scheduleReconcileDeadlineTimer();
  }

  private handlePlaybackLease(msg: PlaybackLeaseMessage): void {
    // A lease message for an older generation than the one already seen is
    // stale; it must not mutate ownership.
    if (msg.generation < this.playbackLeaseGeneration) {
      return;
    }
    const wasOwner = this.playbackOwner;
    this.playbackOwner = msg.owner;
    this.playbackLeaseGeneration = msg.generation;
    this.playbackLeaseSeq++;
    // Reason strings and holder labels are ambiguous (the Hub can report
    // taken_over or active_elsewhere with no live holder), so they are never
    // proof of another holder. Stay neutral until a status check confirms.
    this.playbackActiveElsewhere = false;
    if (!msg.owner) {
      if (this.playbackActive) {
        this.interruptPlayback('playback_lease_lost', false);
      }
      this.playbackLeaseAnnouncement = '';
      this.playbackMovePending = wasOwner || msg.reason === 'taken_over';
      void this.refreshContinuityStatus();
    } else {
      this.playbackMovePending = false;
      if (!wasOwner || msg.reason === 'claimed') {
        this.playbackLeaseAnnouncement = 'Audio active on this tab.';
      } else {
        this.playbackLeaseAnnouncement = '';
      }
    }
    if (this.pendingGestureClaim?.claimSent) {
      const pending = this.pendingGestureClaim;
      this.pendingGestureClaim = null;
      const visible = typeof document === 'undefined' || document.visibilityState === 'visible';
      if (
        msg.owner === true &&
        msg.generation > 0 &&
        this.wsClient.continuityGranted &&
        !this.continuityDegraded &&
        this.outputInterruptionSeq === pending.interruptionSeq &&
        this.audioReady &&
        visible &&
        !this.awayWhileHidden
      ) {
        this.proactiveStore().claimListenHere(false);
      }
    }
  }

  /** Fail-closed ownership state for degraded continuity; drops stale holder evidence. */
  private markPlaybackDegraded(): void {
    this.continuityDegraded = true;
    this.playbackOwner = false;
    this.playbackActiveElsewhere = false;
    this.playbackLeaseAnnouncement = '';
    this.playbackMovePending = false;
  }

  private applyContinuityStatusResponse(body: ContinuityStatusResponse, applyLease = true): void {
    const lease = applyLease ? body.playback_lease : undefined;
    const staleGeneration =
      lease != null &&
      typeof lease.generation === 'number' &&
      lease.generation < this.playbackLeaseGeneration;
    // A response overtaken by a socket ownership message or a newer generation
    // must not mutate ownership or degradation state.
    const current = applyLease && !staleGeneration;
    if (current) {
      if (body.degraded === true) {
        this.markPlaybackDegraded();
      } else {
        this.continuityDegraded = false;
      }
      this.continuationVerified = body.continuation_verified === true;
    }
    if (current && lease && typeof lease.generation === 'number' && body.degraded !== true) {
      this.playbackLeaseGeneration = lease.generation;
      this.playbackOwner = lease.owner === true;
      this.playbackActiveElsewhere = lease.active_elsewhere === true;
      if (this.playbackActiveElsewhere) {
        if (this.playbackMovePending) {
          this.playbackLeaseAnnouncement = 'Another tab or device has audio control.';
        } else if (this.playbackLeaseAnnouncement === 'Audio active on this tab.') {
          this.playbackLeaseAnnouncement = '';
        }
      } else if (this.playbackOwner) {
        // Local ownership now holds: drop a holder announcement that no longer does.
        if (this.playbackLeaseAnnouncement === 'Another tab or device has audio control.') {
          this.playbackLeaseAnnouncement = '';
        }
      } else {
        // No confirmed holder and not the owner: neither message holds.
        this.playbackLeaseAnnouncement = '';
      }
      this.playbackMovePending = false;
    }
    if (Array.isArray(body.unresolved_intents)) {
      this.applyUnresolvedIntents(body.unresolved_intents);
    }
    if (Array.isArray(body.replay_offered_reply_ids)) {
      const nextSet = new Set(this.replayOfferedReplyIds);
      for (const id of body.replay_offered_reply_ids) {
        if (typeof id === 'string' && id && !this.dismissedCardIds.has(id)) {
          nextSet.add(id);
        }
      }
      this.replayOfferedReplyIds = nextSet;
      if (nextSet.size > 0 && this.replyCards.length > 0) {
        let changed = false;
        const nextCards = this.replyCards.map((c) => {
          if (nextSet.has(c.message_id) && !c.replay_offered) {
            changed = true;
            return { ...c, replay_offered: true, prior_attempt: true };
          }
          return c;
        });
        if (changed) this.replyCards = nextCards;
      }
    }
    this.notify();
  }

  private applyUnresolvedIntents(intents: readonly UnresolvedIntentSummary[]): void {
    const now = Date.now();
    const active: UnresolvedIntentSummary[] = [];
    for (const item of intents) {
      if (!item || !item.request_id) continue;
      if (item.stage === 'accepted' || item.stage === 'failed' || item.stage === 'denied') {
        // Reconciled terminal intent: surface receipt if not already present and settle pending turn.
        const outcome: ToolResultMessage['outcome'] =
          item.stage === 'accepted' ? 'accepted' : 'denied';
        const synthReceipt: ToolResultMessage = {
          v: 1,
          type: 'tool.result',
          epoch: Math.max(1, this.wsClient.currentEpoch),
          request_id: item.request_id,
          ...(item.utterance_id ? { utterance_id: item.utterance_id } : {}),
          outcome,
          ...(item.message_id ? { message_id: item.message_id } : {}),
          ...(item.target_agent_slug ? { recipient: item.target_agent_slug } : {}),
          ...(item.target_project_slug ? { project: item.target_project_slug } : {}),
        };
        const existingIdx = this.receiptRecords.findIndex(
          (r) => r.receipt.request_id === item.request_id
        );
        if (existingIdx >= 0) {
          const nextRecords = [...this.receiptRecords];
          nextRecords[existingIdx] = {
            ...nextRecords[existingIdx],
            receipt: synthReceipt,
          };
          this.receiptRecords = nextRecords;
        } else {
          const dispatchedAt =
            item.created_at && Number.isFinite(Date.parse(item.created_at))
              ? item.created_at
              : new Date(now).toISOString();
          this.receiptRecords = [
            {
              receipt: synthReceipt,
              receivedAtMs: now,
              dispatchedAt,
              orderSeq: this.feedOrderCounter++,
            },
            ...this.receiptRecords,
          ].slice(0, MAX_RECEIPTS);
        }
        this.receipts = this.receiptRecords.map((r) => r.receipt);
        this.resolveCommittedTurn(synthReceipt);
        continue;
      }

      const deadlineMs = Date.parse(item.reconcile_deadline_at);
      const effectiveStage =
        (item.stage === 'committed' || item.stage === 'dispatching') &&
        Number.isFinite(deadlineMs) &&
        now >= deadlineMs
          ? 'unconfirmed'
          : item.stage;
      active.push({ ...item, stage: effectiveStage });
    }
    this.unresolvedIntents = active.slice(0, MAX_RECEIPTS);
    this.scheduleReconcileDeadlineTimer();
  }

  private findUnresolvedIntent(
    requestId: string,
    utteranceId?: string
  ): UnresolvedIntentSummary | undefined {
    return this.unresolvedIntents.find(
      (i) => i.request_id === requestId || (Boolean(utteranceId) && i.utterance_id === utteranceId)
    );
  }

  private settleUnresolvedIntentFromToolResult(msg: ToolResultMessage): void {
    if (msg.outcome === 'accepted' || msg.outcome === 'denied') {
      const next = this.unresolvedIntents.filter(
        (i) =>
          i.request_id !== msg.request_id &&
          !(msg.utterance_id && i.utterance_id === msg.utterance_id)
      );
      if (next.length !== this.unresolvedIntents.length) {
        this.unresolvedIntents = next;
        this.scheduleReconcileDeadlineTimer();
      }
      return;
    }
    if (msg.outcome === 'unknown') {
      const now = Date.now();
      let changed = false;
      const next = this.unresolvedIntents.map((i) => {
        if (
          i.request_id === msg.request_id ||
          (msg.utterance_id && i.utterance_id === msg.utterance_id)
        ) {
          const deadlineMs = Date.parse(i.reconcile_deadline_at);
          if (Number.isFinite(deadlineMs) && now >= deadlineMs && i.stage !== 'unconfirmed') {
            changed = true;
            return { ...i, stage: 'unconfirmed' };
          }
        }
        return i;
      });
      if (changed) {
        this.unresolvedIntents = next;
      }
    }
  }

  private hasRecentUnconfirmedIntent(nowMs = Date.now()): boolean {
    for (const intent of this.unresolvedIntents) {
      if (intent.stage !== 'unconfirmed') continue;
      const createdMs = Date.parse(intent.created_at);
      if (
        !Number.isFinite(createdMs) ||
        nowMs - createdMs <= CONTINUITY_DUPLICATE_WARNING_LOOKBACK_MS
      ) {
        return true;
      }
    }
    return false;
  }

  private clearReconcileDeadlineTimer(): void {
    if (this.reconcileDeadlineTimer !== null) {
      clearTimeout(this.reconcileDeadlineTimer);
      this.reconcileDeadlineTimer = null;
    }
  }

  private scheduleReconcileDeadlineTimer(): void {
    this.clearReconcileDeadlineTimer();
    const now = Date.now();
    let earliestMs = Infinity;
    for (const intent of this.unresolvedIntents) {
      if (intent.stage !== 'committed' && intent.stage !== 'dispatching') continue;
      const deadlineMs = Date.parse(intent.reconcile_deadline_at);
      if (Number.isFinite(deadlineMs) && deadlineMs < earliestMs) {
        earliestMs = deadlineMs;
      }
    }
    if (!Number.isFinite(earliestMs)) return;
    const delay = Math.max(0, earliestMs - now + 20);
    this.reconcileDeadlineTimer = setTimeout(() => {
      this.reconcileDeadlineTimer = null;
      const currentNow = Date.now();
      let changed = false;
      this.unresolvedIntents = this.unresolvedIntents.map((intent) => {
        if (intent.stage !== 'committed' && intent.stage !== 'dispatching') return intent;
        const deadlineMs = Date.parse(intent.reconcile_deadline_at);
        if (Number.isFinite(deadlineMs) && currentNow >= deadlineMs) {
          changed = true;
          return { ...intent, stage: 'unconfirmed' };
        }
        return intent;
      });
      if (changed) {
        this.notify();
      }
      this.scheduleReconcileDeadlineTimer();
    }, delay);
  }

  private detachGlobalListeners(): void {
    if (!this.globalListenersAttached || typeof window === 'undefined') return;
    this.globalListenersAttached = false;
    window.removeEventListener('blur', this.handleWindowBlur);
    window.removeEventListener('keydown', this.handleWindowKeyDown);
    window.removeEventListener('pagehide', this.handlePageHide);
    window.removeEventListener(VOICE_REQUEST_MIC_OFF_EVENT, this.handleRequestMicOff);
    window.removeEventListener(VOICE_PREFERENCES_CHANGED_EVENT, this.handlePreferencesChanged);
    window.removeEventListener(VOICE_CAPABILITIES_CHANGED_EVENT, this.handleCapabilitiesChanged);
    window.removeEventListener(VOICE_EXPERIMENT_CHANGED_EVENT, this.handleExperimentChanged);
    window.removeEventListener(ACCOUNT_TEARDOWN_EVENT, this.handleAccountTeardownEvent);
    stateManager.removeEventListener('voice-memory-updated', this.handleSseVoiceMemoryUpdated);
    if (typeof document !== 'undefined') {
      document.removeEventListener('visibilitychange', this.handleVisibilityChange);
    }
  }
}

let singletonController: VoiceController | null = null;

/** Returns the app-shell singleton VoiceController (created lazily on first access). */
export function getVoiceController(options?: VoiceControllerOptions): VoiceController {
  if (!singletonController) {
    singletonController = new VoiceController(options);
  }
  registerVoiceTeardownHandler(teardownVoiceController);
  return singletonController;
}

/** Synchronously tears down the singleton controller (called via voice-controller-loader.ts). */
export function teardownVoiceController(reason: VoiceTeardownReason): void {
  if (!singletonController) return;
  singletonController.teardown(reason);
  if (reason === 'account_teardown') {
    singletonController.destroyForTests();
    singletonController = null;
  }
}

registerVoiceTeardownHandler(teardownVoiceController);

const accountTeardownListeners = new Set<() => void>();

/** Registers a listener invoked synchronously during VoiceController account teardown. */
export function onVoiceAccountTeardown(listener: () => void): () => void {
  accountTeardownListeners.add(listener);
  return () => {
    accountTeardownListeners.delete(listener);
  };
}

function toDiagPlaybackKind(kind: string | null | undefined): DiagPlaybackKind {
  switch (kind) {
    case 'cue':
    case 'reply':
    case 'receipt':
    case 'catchup_recap':
    case 'proactive_digest':
    case 'proactive_update':
    case 'proactive_catchup_recap':
      return kind;
    default:
      return 'none';
  }
}

function classifyDebugPlaybackEnqueueReason(err: unknown): DebugPlaybackReason | undefined {
  if (err instanceof VoiceAudioError && err.code === 'worklet_failed') {
    return 'worklet_failed';
  }
  return undefined;
}

function classifyDebugInterruptReason(reason: string): DebugPlaybackReason | undefined {
  switch (reason) {
    case 'page_hidden':
      return 'away_while_hidden';
    case 'card_selected':
      return 'superseded';
    case 'audio_interrupted':
    case 'user_stop':
    case 'user_barge_in':
    case 'user_toggle_barge_in':
    case 'user_ptt_barge_in':
    case 'mic_off':
    case 'playback_lease_lost':
    case 'playback_lease_released':
    case 'playback_stalled':
    case 'playback_send_stalled':
      return 'interrupted';
    default:
      return undefined;
  }
}

function notifyVoiceAccountTeardownListeners(): void {
  for (const listener of accountTeardownListeners) {
    try {
      listener();
    } catch {
      // Ignore teardown listener failures so remaining cleanup still runs.
    }
  }
}
