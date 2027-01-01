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
 * Voice Mode conversation page (<scion-page-voice>).
 *
 * View-only subscriber to the app-shell VoiceController singleton:
 * - Displays live voice status, page-wide transport/session errors, and a
 *   single unified interaction feed combining dispatch receipts, live
 *   captions, correlated reply groups, and standalone turns/replies.
 * - Microphone activation and connection status live in the single global
 *   toolbar control (<scion-header> / narrow phoneChrome); unmounting this
 *   view does not cancel an active toggle-talk turn.
 */

import { LitElement, html, css, nothing, type PropertyValues, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { keyed } from 'lit/directives/keyed.js';
import { repeat } from 'lit/directives/repeat.js';
import type { PageData } from '../../shared/types.js';
import {
  getEffectiveVoiceMode,
  getVoiceCapabilities,
  getVoicePreferences,
  setVoicePreferences,
  voiceMicStateLabel,
  VOICE_CAPABILITIES_CHANGED_EVENT,
  VOICE_PREFERENCES_CHANGED_EVENT,
  type VoiceActivationMode,
  type VoiceChromeSnapshot,
} from '../../client/voice-events.js';
import {
  HOTWORD_ENABLE_BUTTON_COPY,
  HOTWORD_SENSITIVE_HINT,
  hotwordDisarmedExplanationCopy,
  hotwordExplanationCopy,
  hotwordWaitingCopy,
  resolveHotwordPhraseState,
} from '../../client/voice-hotword-phrases.js';
import type { HotwordSensitivity } from '../../client/voice-hotword-engine.js';
import { RECONNECT_PREFLIGHT_COPY } from '../../client/voice-reconnect-preflight.js';
import { apiFetch, extractApiError } from '../../client/api.js';
import {
  getVoiceProviderStatus,
  VOICE_PROVIDER_STATUS_CHANGED_EVENT,
} from '../../client/voice-provider-status.js';
import {
  getVoiceToolbarPresentation,
  VOICE_DOT_LEGEND,
  VOICE_NO_PROVIDER_TEXT,
} from '../shared/voice-mic-button.js';
import {
  CONTINUITY_CHECKING_COPY,
  CONTINUITY_DUPLICATE_WARNING_COPY,
  CONTINUITY_STORAGE_UNAVAILABLE_COPY,
  CONTINUITY_UNCONFIRMED_COPY,
  getVoiceController,
  type VoiceCaptionEntry,
  type VoiceCardPlayState,
  type VoiceCatchupRecap,
  type VoiceController,
  type VoiceControllerState,
  type VoicePlaybackMetrics,
  type VoiceDispatchGroupItem,
  type VoiceFeedItem,
  type VoiceFeedMemoryUsedEntry,
  type VoiceFeedReplyEntry,
  type VoiceMemoryProposalView,
  type VoiceStandaloneReplyItem,
  type VoiceStandaloneTurnItem,
} from '../../client/voice-controller.js';
import {
  formatDiagTiming,
  formatVoiceDiagnosticsText,
  sanitizeVoiceInputDiagnostics,
  type SanitizedVoiceInputDiagnostics,
  type VoiceDiagnosticsAttempt,
  type VoiceDiagnosticsSnapshot,
} from '../../client/voice-diagnostics.js';
import {
  interactionRefSuffix,
  replyInteractionRef,
  validInteractionRef,
} from '../../client/voice-interaction-ref.js';
import {
  isValidAuthorizedSourceRefPermalink,
  normalizeSourceRef,
  type AnswerSourceEntry,
  type AnswerSourceMessage,
  type AuthorizedSourceRef,
  type ReplyCardMessage,
  type UnresolvedIntentSummary,
} from '../../client/voice-protocol.js';
import { formatSourceExactTime, formatSourceTime } from '../../client/voice-time.js';
import { hasRenderedCaptionSpan } from '../../client/voice-feed.js';
import {
  clearedHistoryStorageKey,
  historyReceiptTokens,
  loadClearedHistoryReceipts,
  projectFeedPresentation,
  saveClearedHistoryReceipts,
  type VoiceFeedHistoryEntry,
} from '../../client/voice-feed-classify.js';
import { navigateTo } from '../../client/navigation.js';
import { trustedChatHandoffPath } from '../../client/voice-chat-handoff.js';
import { stateManager } from '../../client/state.js';
import {
  buildUnifiedInteractions,
  isSpokenTextMateriallyDifferent,
  type UnifiedInteractionItem,
  type UnifiedProactiveInteraction,
  type UnifiedReplyInteraction,
  type UnifiedSentInteraction,
} from '../../client/voice-interactions.js';
import {
  AUDIO_UNLOCK_FAILED_COPY,
  hasValidManualPlayBinding,
  isBusyRefusalReason,
  LEASE_CHANGED_STILL_OWNER_COPY,
  manualPlayBindingsMatch,
  resolveManualPlayBusyRecovery,
  VoiceManualPlayTracker,
  type ManualPlayBusyRecovery,
  type ManualPlayOutputReadyResult,
  type ManualPlayRefusedReason,
  type VoiceManualPlayBinding,
} from '../../client/voice-manual-play.js';
import {
  countUnreadPendingUpdates,
  fetchAllProactiveUpdates,
  fetchProactivePreferences,
  getVoiceProactiveStore,
  postProactiveUpdateAction,
  reconcileFullProactiveSnapshot,
  reconcileProactiveUpdates,
  VoiceProactiveApiError,
  type ProactiveLaterMode,
  type VoiceProactiveChromeState,
  type VoiceProactiveDeliveryMode,
  type VoiceProactiveStore,
  type VoiceProactiveUpdate,
} from '../../client/voice-proactive.js';
import {
  buildUpdateDecisionHref,
  buildUpdateThreadHref,
  formatMuteSourceCopy,
  formatUpdateSpokenCaptionMeta,
  getUpdateStatusBadge,
  type PendingReasonEvidence,
} from '../shared/voice-updates-panel.js';
import {
  classifyReplyCardCaptions,
  classifyStandaloneTurnRead,
} from '../../client/voice-recall-presentation.js';
import {
  fetchDelegateSource,
  type DelegateSourceErrorKind,
  type DelegateSourceFetcher,
  type DelegateSourceResponse,
} from '../../client/voice-source-api.js';
import {
  FEATURE_FLAGS_CHANGED_EVENT,
  voiceDebugTranscriptEnabled,
  voiceModeEnabled,
} from '../../utils/feature-flags.js';
import { formatInstant } from '../../utils/time.js';
import {
  CONNECTION_LOST_IDLE_MESSAGE,
  CONNECTION_LOST_RECONNECT_MESSAGE,
} from '../../client/voice-ws-client.js';
import '../shared/voice-updates-panel.js';

/** Content-free local readback: integer counters and sanitized diagnostics only (deviceLabel excluded). */
interface VoiceStats {
  midSpeechUnderruns: number;
  playbackMetrics: VoicePlaybackMetrics;
  inputMeter: SanitizedVoiceInputDiagnostics | null;
  diagnostics: VoiceDiagnosticsSnapshot;
}

const EMPTY_DIAGNOSTICS: VoiceDiagnosticsSnapshot = {
  schema_version: 1,
  build: 'unknown',
  provider_family: 'unknown',
  activation_mode: 'manual',
  currentAttempt: null,
  lastFailedAttempt: null,
  attempts: [],
  totalAttemptCount: 0,
};

const MODE_LABELS: Readonly<Record<VoiceActivationMode, string>> = {
  push_to_talk: 'Press-to-talk',
  toggle_talk: 'Press-to-toggle',
  hotword: 'Hotword',
};

declare global {
  interface Window {
    /** Content-free voice diagnostics readback (integer counters only). */
    __scionVoiceStats?: () => VoiceStats;
  }
}

@customElement('scion-page-voice')
export class ScionPageVoice extends LitElement {
  @property({ type: Object })
  pageData: PageData | null = null;

  /** Injectable controller seam for unit tests; defaults to app-shell singleton. */
  @property({ attribute: false })
  controller: VoiceController | null = null;

  /** Injectable proactive store seam for unit tests; defaults to app singleton. */
  @property({ attribute: false })
  proactiveStore: VoiceProactiveStore | null = null;

  /** Auto-clear duration (ms) for transient notices; overridable in tests. */
  @property({ attribute: false })
  transientToastDurationMs = 6000;

  /** Currently displayed transient toast message (auto-clears and can recur on new occurrence). */
  @state()
  private activeTransientToast: string | null = null;

  private lastObservedMicOffReason: string | null = null;
  private transientToastTimer: ReturnType<typeof setTimeout> | null = null;

  /** Inline confirmation before leaving an active Live session for a chat source link. */
  @state()
  private pendingChatNavConfirm: {
    readonly href: string;
    readonly openerSelector: string;
    readonly liveMessageId?: string;
    readonly fallbackFocusSelector?: string;
  } | null = null;

  /** Live message IDs whose cross-conversation source_ref was cleared after 404/revocation. */
  @state()
  private clearedSourceRefIds: ReadonlySet<string> = new Set();

  /** Accessible status notice when a cross-conversation source ref is no longer available. */
  @state()
  private sourceRefUnavailableNotice: string | null = null;

  /** Pending Live row ID to scroll and focus on Back navigation from chat without reconnecting. */
  private pendingSourceRefReturnId: string | null = null;

  /** Legacy ?tab=updates deep-link: focus/scroll the unified Interactions heading once after mount. */
  private legacyTabUpdatesPendingFocus = false;
  /** Cycling cursor for the header pending-count jump chip. */
  private pendingJumpIndex = 0;

  @state()
  private proactiveState: VoiceProactiveChromeState = getVoiceProactiveStore().getState();

  @state() private proactiveUpdates: VoiceProactiveUpdate[] = [];
  @state() private proactiveCursor = 0;
  @state() private proactiveLoading = false;
  @state() private proactiveRefreshing = false;
  @state() private proactiveStaleError: string | null = null;
  @state() private proactiveActionBusyId: string | null = null;
  @state() private proactiveOpenLaterMenuId: string | null = null;
  @state() private proactiveDismissedUndo: {
    id: string;
    revision: number;
    sender: string;
  } | null = null;
  @state() private proactiveMutedNotice: string | null = null;
  @state() private proactiveConflictNotice: string | null = null;
  @state() private proactivePlayNotices: Readonly<
    Record<
      string,
      {
        readonly message: string;
        readonly reason?: ManualPlayRefusedReason | undefined;
        readonly recovery?: ManualPlayBusyRecovery | undefined;
        readonly sessionId?: string | null | undefined;
        readonly sessionEpoch?: number | undefined;
      }
    >
  > = {};
  @state() private proactiveDeliveryMode: VoiceProactiveDeliveryMode | null = null;
  @state() private proactiveManualPlayRevision = 0;
  @state() private proactiveLiveAnnouncement = '';
  @state() private proactiveLiveAnnouncementSeq = 0;

  private proactiveKnownUpdateIds = new Set<string>();
  private proactiveHasInitialLoad = false;
  private unsubscribeProactiveWake: (() => void) | null = null;
  private proactiveManualPlayTracker: VoiceManualPlayTracker | null = null;
  private proactiveUnlockingPlayUpdateId: string | null = null;
  private proactiveUnlockingPlayToken = 0;
  private proactiveLatestPlayAttemptId = new Map<string, string>();
  private proactiveEarlyRefusedAttemptId = new Map<string, string>();
  private proactiveDeliveryModeSeq = 0;
  private proactiveDeliveryModeLoading = false;
  private proactiveMarkingSeenIds = new Set<string>();
  private proactiveMarkSeenConflictRevisions = new Map<string, number>();
  private proactiveRefreshInFlight = false;
  private proactiveRefreshQueued = false;
  private proactiveRefreshQueuedFull = false;
  private proactiveLastBindingSessionKey: string | null = null;
  private proactiveVisibilityObserver: IntersectionObserver | null = null;
  private proactiveIntersectingIds = new Set<string>();
  private readonly onProactiveVisibilityChange = (): void => {
    if (typeof document !== 'undefined' && document.visibilityState === 'visible') {
      this.syncProactiveVisibilityObserver();
    }
  };

  private unsubscribeProactive: (() => void) | null = null;

  /** Injectable S7 source fetcher seam for unit tests; defaults to apiFetch via voice-source-api. */
  @property({ attribute: false })
  sourceFetcher: DelegateSourceFetcher | null = null;

  /** When true (isolated mock test shell only), avoids claiming audio is sent to Live. */
  @property({ type: Boolean, attribute: 'hotword-test-mode' })
  hotwordTestMode = false;

  @state()
  private voiceState: VoiceControllerState = {
    micState: 'mic_off',
    reconnectNeedsAccessCheck: false,
    connectionState: 'disconnected',
    localListening: false,
    hotwordState: 'disarmed',
    hotwordArmed: false,
    hotwordSensitivity: 'standard',
    hotwordNotice: null,
    activeTrigger: null,
    sessionId: null,
    epoch: 0,
    playbackActive: false,
    activeReplyPlaybackMessageIds: [],
    error: null,
    replyCards: [],
    hydration: 'idle',
    historyHydration: 'idle',
    receipts: [],
    captions: [],
    receiptWarnings: {},
    playbackMessageIds: {},
    catchupNotice: null,
    remainderNotices: {},
    catchupRecap: null,
    feedItems: [],
    pendingItems: [],
    previouslyPlayedItems: [],
    activityItems: [],
    pendingCount: 0,
    pendingCountKnown: false,
    maxSeenRevision: 0,
    activeReplayOnly: false,
    dismissingMessageIds: [],
    cardDismissErrors: {},
    bulkDismissState: {
      inFlight: false,
      statusMessage: null,
      unconfirmedCount: 0,
      canRetry: false,
      retryScope: null,
    },
    clearPlayedState: {
      inFlight: false,
      statusMessage: null,
      unconfirmedCount: 0,
      canRetry: false,
      retryScope: null,
    },
    replyListAnnouncement: null,
    recallNegotiated: false,
    recallFocusGranted: false,
    replyRendererNegotiated: false,
    directAnswersNegotiated: false,
    replyStateV1Granted: false,
    focusedMessageId: null,
    focusNotice: null,
    midSpeechUnderruns: 0,
    playbackMetrics: {
      gapCount: 0,
      gapTotalMs: 0,
      gapMaxMs: 0,
      negotiatedWindow: 0,
      ackBatchSize: 0,
      minQueueDepthFrames: null,
      workletQueueDrops: 0,
    },
    inputMeter: null,
    turnPhase: 'idle',
    pendingTurns: 0,
    micOffReason: null,
    longMessageWarning: false,
    cardPlayStates: {},
    cardPlayAnnouncement: null,
    diagnostics: {
      schema_version: 1,
      build: 'unknown',
      provider_family: 'unknown',
      activation_mode: 'manual',
      currentAttempt: null,
      lastFailedAttempt: null,
      attempts: [],
      totalAttemptCount: 0,
    },
    spokenConfirmGranted: false,
    spokenUnsupportedNotice: null,
    spokenSendUnavailableNotice: null,
    memoryStatus: null,
    memoryProposals: [],
    memoryAnnouncement: '',
    continuityGranted: false,
    continuityDegraded: false,
    continuationVerified: false,
    playbackOwner: true,
    playbackActiveElsewhere: false,
    playbackLeaseGeneration: 0,
    playbackLeaseAnnouncement: '',
    unresolvedIntents: [],
    replayOfferedReplyIds: [],
    duplicateSendWarning: false,
  };

  @state()
  private replaceSelections: Record<string, string> = {};

  /** Text of the single polite live region (answers and the debounced checking state). */
  @state()
  private announcement = '';

  /** Text of the dedicated polite live region for card Play/Try again outcomes. */
  @state()
  private cardPlayLiveText = '';

  /** Text of the dedicated polite live region for diagnostics copy feedback. */
  @state()
  private diagLiveText = '';

  /** Complete reference whose Copy interaction ID button just succeeded (brief feedback). */
  @state()
  private copiedInteractionRef: string | null = null;

  /** Reference whose latest Copy interaction ID attempt was rejected. */
  @state()
  private failedInteractionRef: string | null = null;

  /** Brief visual confirmation state on the Copy diagnostics button. */
  @state()
  private copyFeedback: 'idle' | 'copied' = 'idle';

  /** Populated when navigator.clipboard.writeText is unavailable or rejects. */
  @state()
  private clipboardFallbackText: string | null = null;

  /** Activation mode shown in the selector (saved value, or the one being saved). */
  @state()
  private modeSelection: VoiceActivationMode = getVoicePreferences().mode;

  @state()
  private modeSaving = false;

  @state()
  private modeError: string | null = null;

  /** Polite status text for mode save results; changes only on a settled outcome. */
  @state()
  private modeLiveText = '';

  /** Bumped when preferences, capabilities or provider status change outside this page's state. */
  @state()
  private controlsRevision = 0;

  private modeQueued: VoiceActivationMode | null = null;
  private modeSaveRunning = false;
  private modeSaveEpoch = 0;

  private readonly onVoiceSettingsChanged = (): void => {
    if (!this.modeSaving) this.modeSelection = getVoicePreferences().mode;
    this.controlsRevision++;
  };

  private copyFeedbackTimer: ReturnType<typeof setTimeout> | null = null;
  private lastPageUserId: string | null | undefined = undefined;

  @state()
  private debugTranscriptEnabled = voiceDebugTranscriptEnabled();

  @state()
  private debugTranscriptPanelLoaded = false;

  @state()
  private openDisclosure: {
    readonly openerKey: string;
    readonly utteranceId: string;
    readonly messageId: string;
    readonly status: 'loading' | 'loaded' | 'error';
    readonly source?: DelegateSourceResponse;
    readonly errorKind?: DelegateSourceErrorKind;
    readonly errorMessage?: string;
  } | null = null;

  @state()
  private highlightedOriginalCardId: string | null = null;

  private highlightedOriginalOpenerKey: string | null = null;
  private disclosureAbort: AbortController | null = null;
  private disclosureRequestSeq = 0;

  private readonly onFeatureFlagsChanged = (): void => {
    this.debugTranscriptEnabled = voiceDebugTranscriptEnabled();
    if (this.debugTranscriptEnabled) {
      this.ensureDebugTranscriptPanelLoaded();
    }
  };

  private ensureDebugTranscriptPanelLoaded(): void {
    if (this.debugTranscriptPanelLoaded) return;
    void import('../voice/voice-debug-transcript-panel.js').then(() => {
      this.debugTranscriptPanelLoaded = true;
    });
  }

  /** Utterances already announced; seeded on mount so restored answers stay silent. */
  private announcedAnswers = new Map<string, string>();
  private announcedChecking = new Set<string>();
  private announcedCaptionSpans = new Set<string>();
  private firstSnapshot = true;
  private lastCardPlayAnnouncementSeq = 0;
  @state()
  private highlightedSpanId: string | null = null;
  /** History entry keys already present; a new live receipt is announced once. */
  private announcedHistoryIds = new Set<string>();
  private historySeeded = false;
  /** History entry key that held focus before an update, to restore it afterwards. */
  private focusedHistory: { request: string } | { outer: true } | null = null;
  @state() private historyAnnouncement = '';
  /** Device-local opaque receipt tokens hidden from completed History. */
  @state() private clearedHistoryKeys: ReadonlySet<string> = new Set();
  private clearedHistoryScopeKey: string | null = null;
  private clearedHistoryScopeInitialized = false;
  private highlightTimer: ReturnType<typeof setTimeout> | null = null;
  private lastReplyListAnnouncementSeq = 0;
  private unsubscribe: (() => void) | null = null;
  private statsFn: (() => VoiceStats) | null = null;

  static override styles = css`
    :host {
      display: block;
      max-width: 960px;
      margin: 0 auto;
      padding: 1.5rem;
      color: var(--scion-text);
    }

    .voice-layout {
      display: grid;
      grid-template-columns: minmax(0, 1fr);
      gap: 1.25rem;
    }

    .voice-card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      padding: 1.25rem;
      min-width: 0;
      max-width: 100%;
      box-sizing: border-box;
    }

    .controls-row {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
    }

    .connection-control {
      display: inline-flex;
      align-items: center;
      gap: 0.5rem;
    }

    .conn-sep {
      color: var(--scion-text-muted);
    }

    .conn-pill {
      font-weight: 600;
      color: var(--scion-text);
    }

    .mode-control {
      display: inline-flex;
      align-items: center;
      gap: 0.5rem;
      font-size: 0.875rem;
      color: var(--scion-text);
    }

    .mode-select {
      min-height: 2.25rem;
      padding: 0.25rem 0.5rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font: inherit;
    }

    .mode-note,
    .mode-error {
      margin: 0.5rem 0 0;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .mode-error {
      color: var(--scion-danger-600);
    }

    .dot-key {
      list-style: none;
      margin: 0.75rem 0;
      padding: 0;
      display: grid;
      grid-template-columns: repeat(4, minmax(0, 1fr));
      gap: 0.5rem;
    }

    .dot-key-item {
      min-width: 0;
      display: flex;
      align-items: center;
      gap: 0.375rem;
      padding: 0.25rem 0.5rem;
      border: 1px solid transparent;
      border-radius: var(--scion-radius);
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .dot-key-item[data-current='true'] {
      border-color: var(--scion-text);
      color: var(--scion-text);
      font-weight: 600;
    }

    .key-label {
      min-width: 0;
      overflow-wrap: anywhere;
    }

    .key-marker {
      margin-left: auto;
      flex-shrink: 0;
    }

    .voice-help-disclosure {
      margin: 0.5rem 0 0.75rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-surface);
    }

    .voice-help-summary {
      cursor: pointer;
      padding: 0.5rem 0.75rem;
      font-size: 0.875rem;
      font-weight: 500;
      color: var(--scion-text);
      list-style-position: inside;
    }

    .voice-help-body {
      padding: 0 0.75rem 0.75rem;
      font-size: 0.875rem;
      color: var(--scion-text);
    }

    .voice-help-note,
    .voice-help-boundary {
      margin: 0.25rem 0 0;
      color: var(--scion-text-muted);
      overflow-wrap: anywhere;
    }

    .voice-help-list {
      list-style: none;
      margin: 0.25rem 0 0.5rem;
      padding: 0;
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
    }

    .voice-help-item {
      display: flex;
      flex-wrap: wrap;
      gap: 0.25rem 0.5rem;
      min-width: 0;
    }

    .voice-help-label {
      font-weight: 500;
      color: var(--scion-text);
      overflow-wrap: anywhere;
    }

    .voice-help-example {
      color: var(--scion-text-muted);
      overflow-wrap: anywhere;
    }

    .key-dot {
      display: inline-block;
      width: 0.625rem;
      height: 0.625rem;
      box-sizing: border-box;
      border-radius: var(--scion-radius-full);
      background: var(--scion-text-muted);
      flex-shrink: 0;
    }

    .key-dot[data-dot-state='connected'] {
      background: var(--scion-success-500);
    }

    .key-dot[data-dot-state='waiting'] {
      background: transparent;
      border: 2px solid var(--scion-warning-500);
    }

    .key-dot[data-dot-state='capturing'] {
      background: var(--scion-danger-500);
    }

    @media (max-width: 480px) {
      .controls-row {
        display: grid;
        grid-template-columns: auto minmax(0, 1fr);
        align-items: center;
      }

      .connection-control {
        justify-content: flex-end;
        flex-wrap: wrap;
        gap: 0.25rem 0.375rem;
        font-size: 0.8125rem;
      }

      .connection-control .secondary-button {
        padding: 0.375rem 0.625rem;
        font-size: 0.8125rem;
      }

      .mode-control {
        grid-column: 1 / -1;
        display: flex;
        flex-direction: column;
        align-items: stretch;
      }

      .mode-select {
        width: 100%;
      }
    }

    @media (max-width: 360px) {
      .controls-row {
        grid-template-columns: minmax(0, 1fr);
      }

      .connection-control {
        justify-content: flex-start;
      }
    }

    @media (max-width: 480px) {
      .dot-key {
        grid-template-columns: repeat(2, minmax(0, 1fr));
      }

      /* Reserve room for the current-state check inside its outline. */
      .dot-key-item {
        gap: 0.25rem;
        padding: 0.25rem 0.375rem;
        font-size: 0.75rem;
      }
    }

    .status-bar {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
    }

    .status-pills {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
    }

    .status-actions {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
    }

    .playback-pill {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      padding: 0.25rem 0.625rem;
      border-radius: var(--scion-radius-full);
      font-size: 0.8125rem;
      font-weight: 500;
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      color: var(--scion-text);
    }

    .playback-pill[data-playback-owner='true'][data-playback-muted='false'] {
      border-color: var(--scion-success-500);
    }

    .playback-pill[data-playback-owner='false'],
    .playback-pill[data-playback-muted='true'] {
      border-color: var(--scion-warning-500);
    }

    .continuity-intent-list {
      list-style: none;
      margin: 0 0 1rem;
      padding: 0;
      display: grid;
      gap: 0.75rem;
    }

    .continuity-intent-card {
      padding: 0.875rem 1rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      display: grid;
      gap: 0.375rem;
    }

    .continuity-intent-card[data-intent-stage='unconfirmed'] {
      border-color: var(--scion-danger-500);
    }

    .continuity-checking-indicator {
      display: inline-block;
      width: 0.625rem;
      height: 0.625rem;
      border-radius: var(--scion-radius-full);
      border: 2px solid var(--scion-primary);
      border-top-color: transparent;
      animation: continuity-spin 0.9s linear infinite;
      flex-shrink: 0;
    }

    @keyframes continuity-spin {
      to {
        transform: rotate(360deg);
      }
    }

    @media (prefers-reduced-motion: reduce) {
      .continuity-checking-indicator {
        animation: none;
        border-top-color: var(--scion-primary);
      }
    }

    @media (hover: none) and (pointer: coarse) {
      .status-actions button,
      .card-actions button,
      .card-actions a {
        min-height: 44px;
        min-width: 44px;
      }
    }

    .state-pill {
      display: inline-flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.375rem;
      padding: 0.25rem 0.75rem;
      max-width: 100%;
      box-sizing: border-box;
      border-radius: var(--scion-radius-full);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      color: var(--scion-text);
      font-size: 0.875rem;
      font-weight: 600;
    }

    .state-pill[data-state='on_device'] {
      border-color: var(--scion-warning-500);
      color: var(--scion-warning-600);
    }

    .state-pill[data-state='sending'] {
      border-color: var(--scion-danger-500);
      color: var(--scion-danger-600);
    }

    .hotword-panel {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      margin-top: 0.75rem;
      padding: 0.75rem 1rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-surface);
    }

    .hotword-panel[data-hotword-state='waiting'] {
      border-color: var(--scion-success-500);
      background: var(--scion-bg-subtle);
    }

    .hotword-panel[data-hotword-state='listening'] {
      border-color: var(--scion-danger-500);
      background: var(--scion-danger-50);
    }

    .hotword-panel[data-hotword-state='unavailable'] {
      border-color: var(--scion-warning-500);
    }

    .hotword-copy {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
      min-width: 0;
      flex: 1 1 14rem;
    }

    .hotword-status-line {
      display: inline-flex;
      align-items: center;
      gap: 0.5rem;
      font-size: 0.9375rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0;
    }

    .hotword-status-line[data-hotword-state='listening'] {
      color: var(--scion-danger-600);
    }

    .hotword-indicator {
      display: inline-block;
      width: 0.625rem;
      height: 0.625rem;
      border-radius: var(--scion-radius-full);
      background: var(--scion-text-muted);
      flex-shrink: 0;
    }

    .hotword-indicator[data-hotword-state='waiting'] {
      background: var(--scion-success-500);
    }

    .hotword-indicator[data-hotword-state='listening'] {
      background: var(--scion-danger-500);
      box-shadow: 0 0 0 2px color-mix(in srgb, var(--scion-danger-500) 35%, transparent);
      animation: scion-hotword-listening-pulse 1.1s ease-in-out infinite;
    }

    @keyframes scion-hotword-listening-pulse {
      0%,
      100% {
        transform: scale(1);
        opacity: 1;
      }
      50% {
        transform: scale(1.25);
        opacity: 0.72;
      }
    }

    @media (prefers-reduced-motion: reduce) {
      .hotword-indicator[data-hotword-state='listening'] {
        animation: none;
        transform: none;
        opacity: 1;
        box-shadow: 0 0 0 3px color-mix(in srgb, var(--scion-danger-500) 45%, transparent);
      }
    }

    .hotword-explanation {
      margin: 0;
      font-size: 0.875rem;
      color: var(--scion-text-muted);
      line-height: 1.45;
    }

    .hotword-actions {
      display: inline-flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
    }

    .hotword-sensitivity {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
      margin-top: 0.375rem;
    }

    .hotword-sensitivity-row {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      flex-wrap: wrap;
    }

    .hotword-sensitivity-btn {
      padding: 0.25rem 0.625rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: 0.75rem;
      font-weight: 500;
      cursor: pointer;
    }

    .hotword-sensitivity-btn[aria-pressed='true'] {
      border-color: var(--scion-primary);
      background: color-mix(in srgb, var(--scion-primary) 12%, transparent);
      color: var(--scion-primary);
      font-weight: 600;
    }

    .hotword-sensitivity-hint,
    .hotword-notice {
      margin: 0;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .hotword-primary-btn {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      gap: 0.375rem;
      padding: 0.5rem 0.875rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-primary);
      background: var(--scion-primary);
      color: var(--scion-surface);
      font-size: 0.875rem;
      font-weight: 600;
      cursor: pointer;
    }

    .hotword-stop-btn {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      gap: 0.375rem;
      padding: 0.5rem 0.875rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-danger-500);
      background: var(--scion-surface);
      color: var(--scion-danger-600);
      font-size: 0.875rem;
      font-weight: 600;
      cursor: pointer;
    }

    @media (hover: none) and (pointer: coarse) {
      .hotword-primary-btn,
      .hotword-stop-btn {
        min-height: 44px;
        min-width: 44px;
      }
    }

    .secondary-button {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      gap: 0.375rem;
      padding: 0.5rem 0.875rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: 0.875rem;
      font-weight: 500;
      text-decoration: none;
      box-sizing: border-box;
      cursor: pointer;
    }

    .secondary-button:focus-visible {
      outline: 2px solid var(--scion-primary);
      outline-offset: 2px;
    }

    .secondary-button:disabled {
      opacity: 0.5;
      cursor: not-allowed;
    }

    .secondary-button[aria-disabled='true'][aria-busy='true'] {
      opacity: 0.7;
      cursor: progress;
    }

    .sr-only {
      position: absolute;
      width: 1px;
      height: 1px;
      padding: 0;
      margin: -1px;
      overflow: hidden;
      clip: rect(0, 0, 0, 0);
      white-space: nowrap;
      border: 0;
    }

    .reply-section-header {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      margin-bottom: 0.75rem;
    }

    .reply-section-header .section-heading {
      margin: 0;
    }

    .reply-section-divider {
      border-top: 1px solid var(--scion-border);
      padding-top: 1.25rem;
      margin-top: 1.25rem;
    }

    .pending-section {
      margin-top: 1.25rem;
    }

    .reply-list {
      list-style: none;
      padding: 0;
      margin: 0;
      display: grid;
      gap: 0.75rem;
    }

    .reply-list-btn {
      min-height: 44px;
      min-width: 44px;
    }

    .reply-status-label {
      font-weight: 500;
      color: var(--scion-text-muted);
      overflow-wrap: anywhere;
    }

    .reply-status-label[data-status-tone='accent'] {
      color: var(--scion-primary);
      font-weight: 600;
    }

    .reply-status-label[data-status-tone='warning'] {
      color: var(--scion-warning-600);
      font-weight: 600;
    }

    .linked-question {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin: 0 0 0.375rem;
      overflow-wrap: anywhere;
    }

    .source-ref-row {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin: 0 0 0.375rem;
      overflow-wrap: anywhere;
    }

    .source-ref-meta {
      color: var(--scion-text-muted);
    }

    .bulk-status-banner {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      padding: 0.75rem;
      margin-bottom: 0.75rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-warning-500);
      background: var(--scion-bg-subtle);
      color: var(--scion-text);
      font-size: 0.875rem;
    }

    @media (max-width: 480px) {
      :host {
        padding: 0.75rem;
      }

      .voice-card {
        padding: 1rem;
      }

      .reply-section-header {
        flex-direction: column;
        align-items: flex-start;
      }

      .reply-section-header button,
      .card-actions button {
        min-height: 44px;
        min-width: 44px;
      }

      .feed-history-toolbar {
        flex-direction: column;
        align-items: stretch;
      }

      .feed-history-clear-btn {
        width: 100%;
      }
    }

    @media (prefers-reduced-motion: reduce) {
      *,
      *::before,
      *::after {
        animation: none !important;
        transition: none !important;
      }
    }

    .catchup-recap {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      margin-bottom: 0.875rem;
      padding: 0.875rem 1rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border-active);
      background: var(--scion-primary-tint);
      color: var(--scion-text);
      min-width: 0;
      overflow-wrap: break-word;
    }

    .catchup-recap[data-recap-status='count_only'] {
      border-color: var(--scion-border);
      background: var(--scion-bg-subtle);
    }

    .catchup-recap-header {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
    }

    .catchup-recap-title {
      margin: 0;
      font-size: 0.875rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .recap-status-pill {
      display: inline-flex;
      align-items: center;
      padding: 0.125rem 0.625rem;
      border-radius: var(--scion-radius-full);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: 0.75rem;
      font-weight: 600;
    }

    .recap-status-pill[data-recap-status-pill='playing'] {
      border-color: var(--scion-primary-500);
      color: var(--scion-primary-600);
    }

    .recap-status-pill[data-recap-status-pill='completed'] {
      border-color: var(--scion-success-500);
    }

    .recap-status-pill[data-recap-status-pill='stopped'],
    .recap-status-pill[data-recap-status-pill='interrupted'] {
      border-color: var(--scion-warning-500);
      color: var(--scion-warning-600);
    }

    .catchup-recap-body {
      margin: 0;
      font-size: 0.875rem;
      line-height: 1.45;
      color: var(--scion-text);
      overflow-wrap: break-word;
    }

    .catchup-recap-scope {
      margin: 0;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      overflow-wrap: break-word;
    }

    .catchup-recap-actions {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
      margin-top: 0.125rem;
    }

    .recap-badge {
      display: inline-flex;
      align-items: center;
      padding: 0.0625rem 0.5rem;
      border-radius: var(--scion-radius-full);
      border: 1px solid var(--scion-border);
      background: var(--scion-badge-primary-bg);
      color: var(--scion-badge-primary-text);
      font-size: 0.6875rem;
      font-weight: 600;
    }

    .diag-copy-button {
      flex-shrink: 0;
    }

    .diag-failed-warning {
      margin-top: 0.75rem;
    }

    .diag-disclosure {
      margin-top: 0.75rem;
      border-top: 1px solid var(--scion-border);
      padding-top: 0.625rem;
      font-size: 0.8125rem;
    }

    .diag-disclosure > summary {
      cursor: pointer;
      font-weight: 600;
      color: var(--scion-text);
      list-style-position: inside;
      padding: 0.25rem 0;
    }

    .diag-details-body {
      margin-top: 0.5rem;
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      min-width: 0;
    }

    .diag-summary-line {
      margin: 0;
      color: var(--scion-text);
      overflow-wrap: anywhere;
    }

    .diag-grid {
      display: grid;
      grid-template-columns: auto minmax(0, 1fr);
      gap: 0.25rem 0.75rem;
      margin: 0;
    }

    .diag-grid dt {
      font-weight: 600;
      color: var(--scion-text-muted);
    }

    .diag-grid dd {
      margin: 0;
      color: var(--scion-text);
      overflow-wrap: anywhere;
    }

    .diag-last-failed {
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      overflow-wrap: anywhere;
    }

    .diag-fallback-panel {
      margin-top: 0.75rem;
      padding: 0.75rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }

    .diag-fallback-header {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      font-size: 0.8125rem;
      font-weight: 600;
    }

    .diag-fallback-textarea {
      width: 100%;
      box-sizing: border-box;
      padding: 0.5rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-family: var(--scion-font-mono);
      font-size: 0.75rem;
      line-height: 1.4;
      resize: vertical;
    }

    @media (prefers-reduced-motion: reduce) {
      .diag-copy-button {
        transition: none;
      }
    }

    .hint-text {
      margin: 0.75rem 0 0;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .error-banner {
      display: flex;
      flex-wrap: wrap;
      align-items: flex-start;
      justify-content: space-between;
      gap: 0.75rem;
      padding: 0.875rem 1rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-error-border);
      background: var(--scion-error-bg);
      color: var(--scion-error-text);
      font-size: 0.875rem;
      overflow-wrap: break-word;
    }

    .notice-banner {
      padding: 0.75rem 1rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      color: var(--scion-text);
      font-size: 0.875rem;
      overflow-wrap: break-word;
    }

    .offer-status {
      padding: 0.625rem 0.875rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      color: var(--scion-text);
      font-size: 0.8125rem;
      line-height: 1.4;
      overflow-wrap: break-word;
    }

    .offer-status--catchup {
      margin-bottom: 0.75rem;
    }

    .offer-status--remainder {
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius-sm);
    }

    @media (max-width: 480px) {
      :host {
        padding: 0.75rem;
      }

      .voice-card {
        padding: 1rem;
      }

      .secondary-button,
      .card-actions .secondary-button,
      .diag-copy-button,
      .diag-fallback-panel .secondary-button {
        min-height: 44px;
        min-width: 44px;
      }

      .diag-grid {
        grid-template-columns: minmax(0, 1fr);
        gap: 0.125rem;
      }

      .diag-grid dd {
        margin-bottom: 0.375rem;
      }
    }

    @media (prefers-reduced-motion: reduce) {
      *,
      *::before,
      *::after {
        animation: none !important;
        transition: none !important;
        scroll-behavior: auto !important;
      }
    }

    .section-heading {
      margin: 0 0 0.75rem;
      font-size: 0.9375rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .section-heading:focus {
      outline: 2px solid var(--scion-primary);
      outline-offset: 2px;
      border-radius: var(--scion-radius-sm);
    }

    .section-note {
      font-size: 0.75rem;
      font-weight: 400;
      color: var(--scion-text-muted);
      margin-left: 0.375rem;
    }

    .feed-list {
      display: flex;
      flex-direction: column;
      gap: 0.875rem;
      list-style: none;
      margin: 0;
      padding: 0;
    }

    .interaction-diag {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .interaction-diag code {
      font-family: var(--scion-font-mono, monospace);
    }

    .feed-caption-turn {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      min-width: 0;
      max-width: 100%;
    }

    .feed-history > summary,
    .history-entry summary {
      cursor: pointer;
      min-height: 2.75rem;
      display: list-item;
      line-height: 2.75rem;
      font-weight: 600;
    }

    .feed-history-toolbar {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem 0.75rem;
      margin: 0.25rem 0 0.75rem;
    }

    .feed-history-scope-note {
      margin: 0;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      flex: 1 1 12rem;
      min-width: 0;
      overflow-wrap: anywhere;
    }

    .feed-history-clear-btn {
      flex: 0 0 auto;
      white-space: normal;
      text-align: center;
    }

    .history-entry summary {
      font-weight: 400;
      font-size: 0.875rem;
    }

    .history-entry {
      border-left: 2px solid var(--scion-border);
      padding-left: 0.75rem;
      min-width: 0;
    }

    .history-detail {
      font-size: 0.875rem;
      margin: 0;
      padding-left: 1.25rem;
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
      overflow-wrap: anywhere;
    }

    .feed-group,
    .feed-standalone {
      padding: 0.875rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      display: flex;
      flex-direction: column;
      gap: 0.625rem;
      min-width: 0;
      max-width: 100%;
    }

    .dispatch-header {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .item-meta {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .meta-left {
      display: inline-flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.375rem;
    }

    .outcome-badge {
      display: inline-flex;
      align-items: center;
      padding: 0.125rem 0.5rem;
      border-radius: var(--scion-radius-full);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: 0.6875rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.02em;
    }

    .outcome-badge[data-outcome='accepted'] {
      border-color: var(--scion-success-500);
    }

    .outcome-badge[data-outcome='ambiguous'] {
      border-color: var(--scion-warning-500);
      color: var(--scion-warning-600);
    }

    .outcome-badge[data-outcome='denied'],
    .outcome-badge[data-outcome='unknown'] {
      border-color: var(--scion-danger-500);
      color: var(--scion-danger-600);
    }

    .item-body {
      margin: 0;
      font-size: 0.875rem;
      color: var(--scion-text);
      overflow-wrap: anywhere;
      word-break: break-word;
    }

    .scoped-warning {
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-warning-500);
      background: var(--scion-surface);
      color: var(--scion-warning-600);
      font-size: 0.8125rem;
      overflow-wrap: break-word;
    }

    .play-status-inline {
      display: inline-flex;
      align-items: center;
      gap: 0.5rem;
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      color: var(--scion-text);
      font-size: 0.8125rem;
      overflow-wrap: break-word;
    }

    .play-progress-indicator {
      display: inline-block;
      width: 0.625rem;
      height: 0.625rem;
      border-radius: var(--scion-radius-full);
      background: var(--scion-primary);
      flex-shrink: 0;
    }

    @media (prefers-reduced-motion: no-preference) {
      .play-progress-indicator {
        background: transparent;
        border: 2px solid var(--scion-border);
        border-top-color: var(--scion-primary);
        width: 0.75rem;
        height: 0.75rem;
        animation: answer-spin 0.9s linear infinite;
      }
    }

    .offline-feed-notice {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      margin: 0 0 0.75rem;
      padding: 0.75rem 1rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      color: var(--scion-text);
      font-size: 0.8125rem;
      overflow-wrap: break-word;
    }

    .chat-handoff {
      display: flex;
      flex-direction: column;
      align-items: flex-start;
      gap: 0.5rem;
    }

    .caption-list {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
      list-style: none;
      margin: 0;
      padding: 0;
    }

    .caption-item {
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius-sm);
      border-left: 2px solid var(--scion-border);
      background: var(--scion-surface);
      min-width: 0;
      max-width: 100%;
      transition:
        background-color 0.2s ease,
        border-color 0.2s ease;
    }

    .caption-item[data-highlighted='true'] {
      border-left-color: var(--scion-primary);
      background: var(--scion-primary-tint);
      outline: 2px solid var(--scion-primary);
      outline-offset: 2px;
    }

    .caption-item--summary {
      border: 1px solid var(--scion-border);
      border-left: 3px solid var(--scion-primary);
      background: var(--scion-bg-subtle);
    }

    .caption-item--full {
      border: 1px solid var(--scion-border);
      border-left: 3px solid var(--scion-text-muted);
      background: var(--scion-bg-subtle);
    }

    .caption-rendition-badge {
      display: inline-flex;
      align-items: center;
      padding: 0.125rem 0.5rem;
      border-radius: var(--scion-radius-full);
      border: 1px solid var(--scion-primary);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: 0.6875rem;
      font-weight: 600;
    }

    .caption-rendition-badge--full {
      border-color: var(--scion-border);
    }

    .reply-sublist {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      list-style: none;
      margin: 0;
      padding: 0 0 0 0.875rem;
      border-left: 2px solid var(--scion-border);
    }

    .reply-card {
      padding: 0.75rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
      min-width: 0;
      overflow-wrap: break-word;
    }

    .card-actions {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
      margin-top: 0.25rem;
    }

    .card-link {
      font-size: 0.8125rem;
      color: var(--scion-primary);
      text-decoration: none;
    }

    .sr-only {
      position: absolute;
      width: 1px;
      height: 1px;
      margin: -1px;
      padding: 0;
      overflow: hidden;
      clip: rect(0, 0, 0, 0);
      white-space: nowrap;
      border: 0;
    }

    .answer-block {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
      padding: 0.625rem 0.75rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      font-size: 0.8125rem;
      min-width: 0;
    }

    .answer-block p,
    .answer-block li {
      margin: 0;
      overflow-wrap: anywhere;
    }

    .answer-actions {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
    }

    .source-list {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      list-style: none;
      margin: 0;
      padding: 0;
    }

    .source-line {
      font-weight: 600;
      overflow-wrap: anywhere;
      word-break: break-word;
    }

    .source-link-btn {
      display: inline-flex;
      align-items: center;
      min-height: 44px;
      max-width: 100%;
      padding: 0.375rem 0.625rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      color: var(--scion-primary);
      font-family: inherit;
      font-size: 0.8125rem;
      font-weight: 600;
      text-align: left;
      white-space: normal;
      overflow-wrap: anywhere;
      word-break: break-word;
      cursor: pointer;
    }

    .source-link-btn:focus-visible {
      outline: 2px solid var(--scion-primary);
      outline-offset: 2px;
    }

    .muted {
      color: var(--scion-text-muted);
    }

    .answer-badge {
      display: inline-block;
      width: fit-content;
      padding: 0.125rem 0.5rem;
      border-radius: var(--scion-radius-full);
      border: 1px solid var(--scion-warning-500);
      color: var(--scion-warning-600);
      font-size: 0.6875rem;
      font-weight: 600;
    }

    .checking-spinner {
      display: none;
    }

    @media (prefers-reduced-motion: no-preference) {
      .checking-spinner {
        display: inline-block;
        width: 0.75rem;
        height: 0.75rem;
        margin-right: 0.375rem;
        border: 2px solid var(--scion-border);
        border-top-color: var(--scion-primary);
        border-radius: 50%;
        animation: answer-spin 0.9s linear infinite;
      }
    }

    @keyframes answer-spin {
      to {
        transform: rotate(360deg);
      }
    }

    .answer-actions {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
    }

    .source-disclosure {
      margin-top: 0.5rem;
      padding: 0.75rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border-active);
      background: var(--scion-surface);
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      min-width: 0;
      overflow-wrap: anywhere;
    }

    .source-disclosure:focus {
      outline: 2px solid var(--scion-primary);
      outline-offset: 2px;
    }

    .source-disclosure-header {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
    }

    .source-disclosure-meta {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.375rem;
      font-size: 0.8125rem;
      font-weight: 600;
      color: var(--scion-text);
      min-width: 0;
    }

    .source-disclosure-body {
      margin: 0;
      padding: 0.625rem 0.75rem;
      border-left: 2px solid var(--scion-primary);
      border-radius: var(--scion-radius-sm);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: 0.875rem;
      line-height: 1.5;
      white-space: pre-wrap;
      overflow-wrap: anywhere;
    }

    .source-disclosure-error {
      margin: 0;
      font-size: 0.875rem;
      color: var(--scion-text);
      overflow-wrap: anywhere;
    }

    .original-marker,
    .transcript-badge {
      display: inline-flex;
      align-items: center;
      padding: 0.0625rem 0.5rem;
      border-radius: var(--scion-radius-full);
      border: 1px solid var(--scion-primary);
      background: var(--scion-badge-primary-bg);
      color: var(--scion-badge-primary-text);
      font-size: 0.6875rem;
      font-weight: 600;
    }

    .transcript-indicator {
      margin: 0;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      overflow-wrap: anywhere;
    }

    .reply-card[data-original-highlighted] {
      border-color: var(--scion-border-active);
      background: var(--scion-primary-tint);
    }

    .reply-card [data-reply-card-heading]:focus {
      outline: 2px solid var(--scion-primary);
      outline-offset: 2px;
      border-radius: var(--scion-radius-sm);
    }

    .checking-row {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
    }

    .answer-block .secondary-button,
    .card-actions .secondary-button {
      min-height: 44px;
      min-width: 44px;
      max-width: 100%;
      text-align: left;
    }

    .focus-chip {
      font-size: 0.75rem;
      font-weight: 600;
    }

    .focus-bar {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
      font-size: 0.8125rem;
    }

    .empty-note {
      margin: 0;
      font-size: 0.875rem;
      color: var(--scion-text-muted);
    }

    @media (max-width: 600px) {
      :host {
        padding: 0.75rem;
      }

      .status-bar {
        flex-direction: column;
        align-items: stretch;
      }

      .secondary-button {
        min-height: 44px;
        justify-content: center;
      }
    }

    .memory-pill {
      display: inline-flex;
      align-items: center;
      padding: 0.25rem 0.625rem;
      border-radius: var(--scion-radius-full);
      border: 1px solid var(--scion-warning-500);
      background: var(--scion-badge-warning-bg);
      color: var(--scion-badge-warning-text);
      font-size: 0.75rem;
      font-weight: 600;
    }

    .memory-banner {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      padding: 0.875rem 1rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-warning-500);
      background: var(--scion-badge-warning-bg);
      color: var(--scion-badge-warning-text);
      font-size: 0.875rem;
      overflow-wrap: break-word;
    }

    .memory-proposal-list {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
    }

    .memory-proposal-card {
      padding: 1rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      display: flex;
      flex-direction: column;
      gap: 0.625rem;
    }

    .memory-proposal-title {
      margin: 0;
      font-size: 0.9375rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .memory-proposal-meta {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .memory-btn {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      min-height: 44px;
      padding: 0.5rem 0.875rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: 0.875rem;
      font-weight: 500;
      font-family: inherit;
      cursor: pointer;
    }

    .memory-btn.primary {
      background: var(--scion-primary);
      border-color: var(--scion-primary);
      color: var(--scion-primary-text);
    }

    .memory-btn:disabled {
      opacity: 0.55;
      cursor: not-allowed;
    }

    .memory-btn:focus-visible,
    .memory-chip:focus-visible {
      outline: 2px solid var(--scion-primary);
      outline-offset: 2px;
    }

    .memory-used-block {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
    }

    .memory-chip {
      display: inline-flex;
      align-items: center;
      min-height: 44px;
      padding: 0.375rem 0.75rem;
      border-radius: var(--scion-radius-full);
      border: 1px solid var(--scion-primary);
      background: var(--scion-primary-tint);
      color: var(--scion-text);
      font-size: 0.8125rem;
      font-weight: 500;
      text-decoration: none;
      overflow-wrap: anywhere;
    }

    .memory-chip.invalidated {
      border-color: var(--scion-border);
      background: var(--scion-bg-subtle);
      color: var(--scion-text-muted);
    }

    .answer-source-block {
      padding: 0.625rem 0.75rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
      font-size: 0.8125rem;
    }

    .replace-radio-list {
      list-style: none;
      margin: 0.5rem 0 0 0;
      padding: 0;
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }

    .replace-radio-option {
      display: flex;
      align-items: flex-start;
      gap: 0.5rem;
      padding: 0.5rem 0.75rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm);
      background: var(--scion-bg-subtle);
      min-height: 44px;
      box-sizing: border-box;
      cursor: pointer;
    }

    .sr-only {
      position: absolute;
      width: 1px;
      height: 1px;
      padding: 0;
      margin: -1px;
      overflow: hidden;
      clip: rect(0, 0, 0, 0);
      white-space: nowrap;
      border: 0;
    }

    @media (prefers-reduced-motion: reduce) {
      *,
      *::before,
      *::after {
        animation-duration: 0.01ms !important;
        animation-iteration-count: 1 !important;
        transition: none !important;
      }
    }

    .voice-toolbar-strip {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
      margin-top: 0.875rem;
      padding-top: 0.875rem;
      border-top: 1px solid var(--scion-border);
      min-width: 0;
    }

    .toolbar-badge {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
      padding: 0.25rem 0.625rem;
      border-radius: var(--scion-radius-full);
      border: 1px solid var(--scion-primary);
      background: var(--scion-badge-primary-bg);
      color: var(--scion-badge-primary-text);
      font-size: 0.8125rem;
      font-weight: 600;
      text-decoration: none;
    }

    .toolbar-badge:hover {
      background: var(--scion-bg-subtle);
    }

    .output-select-wrap {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      min-width: 0;
      max-width: 100%;
    }

    .output-select {
      min-height: 2.25rem;
      max-width: 14rem;
      padding: 0.25rem 0.5rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: 0.8125rem;
    }

    .output-select:disabled {
      opacity: 0.7;
      cursor: not-allowed;
    }

    .secondary-button[aria-pressed='true'] {
      border-color: var(--scion-warning-500);
      color: var(--scion-warning-600);
    }

    .retry-sync-button {
      border-color: var(--scion-warning-500);
      color: var(--scion-warning-600);
    }

    .stop-button {
      border-color: var(--scion-danger-500);
      color: var(--scion-danger-600);
      font-weight: 600;
      margin-left: auto;
    }

    .interactions-header {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      margin-bottom: 0.75rem;
    }

    .interactions-header-left {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
    }

    .interactions-header-actions {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
    }

    .pending-jump-btn {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      padding: 0.25rem 0.625rem;
      border-radius: var(--scion-radius-full);
      border: 1px solid var(--scion-primary);
      background: var(--scion-badge-primary-bg);
      color: var(--scion-badge-primary-text);
      font-size: 0.75rem;
      font-weight: 600;
      cursor: pointer;
    }

    .interactions-list {
      list-style: none;
      margin: 0;
      padding: 0;
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
    }

    .interaction-row {
      min-width: 0;
    }

    .interaction-time {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      white-space: nowrap;
      flex-shrink: 0;
    }

    .interaction-footer {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      margin-top: 0.25rem;
    }

    .interaction-status-group {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.375rem;
    }

    .unread-badge {
      display: inline-flex;
      align-items: center;
      padding: 0.125rem 0.5rem;
      border-radius: var(--scion-radius-full);
      border: 1px solid var(--scion-primary);
      background: var(--scion-badge-primary-bg);
      color: var(--scion-badge-primary-text);
      font-size: 0.75rem;
      font-weight: 600;
    }

    .spoken-disclosure {
      margin: 0.25rem 0;
      padding: 0.375rem 0.625rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      font-size: 0.8125rem;
    }

    .spoken-disclosure > summary {
      cursor: pointer;
      font-weight: 600;
      color: var(--scion-text-muted);
    }

    .spoken-disclosure-body {
      margin: 0.375rem 0 0;
      color: var(--scion-text);
      line-height: 1.45;
      overflow-wrap: anywhere;
    }

    .playback-unavailable-note {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .legacy-preview-label {
      margin: 0;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    /* Sticky offsets count from inside the app-shell .content scroll padding
       (1.5rem desktop, 1rem at max-width: 640px), so the strip meets the top
       edge without letting scrolled history peek above it. */
    .voice-card--compact {
      position: sticky;
      top: -1.5rem;
      z-index: 10;
      padding: 0.75rem 1rem;
      background: var(--scion-surface);
    }

    .interaction-row,
    .interaction-row :is(button, a, summary, sl-button) {
      scroll-margin-top: 7.5rem;
    }

    .live-compact-bar {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
      min-width: 0;
    }

    .live-compact-bar > * {
      min-width: 0;
      max-width: 100%;
      box-sizing: border-box;
    }

    .voice-menu-disclosure {
      position: relative;
      display: inline-block;
    }

    .voice-menu-disclosure[open] {
      width: 100%;
    }

    .voice-menu-disclosure > summary {
      list-style: none;
      cursor: pointer;
    }

    .voice-menu-disclosure > summary::-webkit-details-marker {
      display: none;
    }

    .voice-options-panel {
      margin-top: 0.625rem;
      padding: 0.75rem;
      max-width: 100%;
      box-sizing: border-box;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      display: flex;
      flex-direction: column;
      gap: 0.625rem;
    }

    .voice-options-panel .mode-control,
    .voice-options-panel .output-select-wrap,
    .voice-options-panel .mode-select,
    .voice-options-panel .output-select {
      min-width: 0;
      max-width: 100%;
      box-sizing: border-box;
    }

    .voice-options-row {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
    }

    .history-options-panel,
    .row-more-panel {
      margin-top: 0.375rem;
      padding: 0.5rem 0.625rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      display: flex;
      flex-direction: column;
      align-items: flex-start;
      gap: 0.375rem;
      min-width: 12rem;
    }

    .chat-nav-confirm {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      margin-top: 0.5rem;
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-warning-500);
      background: var(--scion-bg-subtle);
      font-size: 0.8125rem;
    }

    .chat-nav-confirm-actions {
      display: flex;
      flex-wrap: wrap;
      gap: 0.5rem;
    }

    .voice-transient-toast {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: 0.8125rem;
    }

    .later-wrapper {
      position: relative;
      display: inline-flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.375rem;
    }

    .later-menu {
      display: inline-flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.375rem;
      padding: 0.25rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
    }

    .card-action-scope {
      margin: 0;
      font-size: 0.75rem;
      line-height: 1.4;
      color: var(--scion-text-muted);
      overflow-wrap: anywhere;
    }

    @media (max-width: 640px) {
      .voice-card--compact {
        top: -1rem;
      }

      .interaction-row,
      .interaction-row :is(button, a, summary, sl-button) {
        scroll-margin-top: 14rem;
      }

      .voice-toolbar-strip .secondary-button,
      .voice-toolbar-strip .toolbar-badge,
      .voice-toolbar-strip .output-select,
      .pending-jump-btn {
        min-height: 44px;
        min-width: 44px;
      }

      .output-select {
        max-width: 100%;
      }
    }
  `;

  private activeController(): VoiceController {
    return this.controller ?? getVoiceController();
  }

  private activeProactiveStore(): VoiceProactiveStore {
    return this.proactiveStore ?? getVoiceProactiveStore();
  }

  override connectedCallback(): void {
    super.connectedCallback();
    if (typeof window !== 'undefined') {
      const params = new URLSearchParams(window.location.search);
      if (params.get('tab') === 'updates') {
        this.legacyTabUpdatesPendingFocus = true;
      }
      try {
        const returnId = window.sessionStorage?.getItem('scion:voice:source-ref-return-id')?.trim();
        if (returnId) {
          this.pendingSourceRefReturnId = returnId;
          window.sessionStorage.removeItem('scion:voice:source-ref-return-id');
        }
      } catch {
        // Ignore storage errors in restricted environments.
      }
    }
    const pStore = this.activeProactiveStore();
    this.unsubscribeProactive = pStore.subscribe((next) => {
      this.proactiveState = next;
    });
    this.ensureProactiveManualPlayTracker();
    this.unsubscribeProactiveWake = pStore.subscribeWake((detail) => {
      if (detail.kind === 'update_changed' && detail.action === 'play_refused') {
        const res = this.ensureProactiveManualPlayTracker().handleWake(detail);
        if (res.matched) {
          this.proactiveEarlyRefusedAttemptId.set(res.updateId, res.attemptId);
          this.proactiveManualPlayRevision++;
          this.applyProactivePlayRefusal(res);
        }
        return;
      }
      if (detail.kind === 'prefs_changed' || detail.kind === 'visibility') {
        void this.refreshProactiveDeliveryMode();
      }
      if (detail.kind !== 'device_changed') {
        void this.loadProactiveUpdates(true);
      }
    });
    if (voiceModeEnabled()) {
      const uid = this.pageData?.user?.id;
      stateManager.setScope(uid ? { type: 'profile', userId: uid } : { type: 'profile' });
      void pStore.hydrateDevicePermission();
      void pStore.refreshOutputDevices();
      void this.loadProactiveUpdates(false);
    } else if (this.proactiveStore) {
      void this.loadProactiveUpdates(false);
    }
    const ctrl = this.activeController();
    this.unsubscribe = ctrl.subscribe((next) => {
      const focusedCtx = this.captureFocusedCardContext();
      const clearFocusCtx = this.captureClearFocusControlContext();
      this.voiceState = next;
      this.syncTransientToast(next.micOffReason);
      this.syncProactiveManualPlayWithController(next);
      this.updateAnnouncement(next);
      for (const card of next.replyCards) {
        if (card.playback_state !== 'completed') {
          ctrl.markCardDisplayed(card.message_id);
        }
      }
      let listFocusRestored = false;
      if (focusedCtx) {
        const stillPresent =
          focusedCtx.kind === 'reply'
            ? next.pendingItems.some((e) => e.card.message_id === focusedCtx.id) ||
              next.previouslyPlayedItems.some((e) => e.card.message_id === focusedCtx.id)
            : this.proactiveUpdates.some(
                (u) => u.id === focusedCtx.id && u.delivery_status !== 'dismissed'
              );
        if (!stillPresent) {
          listFocusRestored = true;
          void this.updateComplete.then(() => {
            const restored = this.restoreFocusInInteractions(focusedCtx.nextKey);
            if (!restored && clearFocusCtx) {
              this.restoreFocusFromRemovedClearControl(
                clearFocusCtx.control,
                clearFocusCtx.focusedMessageId
              );
            }
          });
        }
      }
      if (
        clearFocusCtx &&
        !listFocusRestored &&
        (!next.recallFocusGranted || next.focusedMessageId !== clearFocusCtx.focusedMessageId)
      ) {
        void this.updateComplete.then(() => {
          this.restoreFocusFromRemovedClearControl(
            clearFocusCtx.control,
            clearFocusCtx.focusedMessageId
          );
        });
      }
    });
    void ctrl.hydratePendingReplies();
    void ctrl.hydrateInteractionHistory();
    void ctrl.hydrateVoiceProvider?.();
    void ctrl.refreshContinuityStatus?.();
    // Content-free readback for diagnostics: window.__scionVoiceStats?.().midSpeechUnderruns
    this.statsFn = () => ({
      midSpeechUnderruns: ctrl.midSpeechUnderrunCount,
      playbackMetrics: ctrl.playbackMetricsSnapshot(),
      inputMeter: sanitizeVoiceInputDiagnostics(ctrl.inputDiagnostics),
      diagnostics: ctrl.diagnosticsSnapshot,
    });
    window.__scionVoiceStats = this.statsFn;
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.onFeatureFlagsChanged);
    window.addEventListener(VOICE_PREFERENCES_CHANGED_EVENT, this.onVoiceSettingsChanged);
    window.addEventListener(VOICE_CAPABILITIES_CHANGED_EVENT, this.onVoiceSettingsChanged);
    window.addEventListener(VOICE_PROVIDER_STATUS_CHANGED_EVENT, this.onVoiceSettingsChanged);
    window.addEventListener('storage', this.onClearedHistoryStorage);
    if (typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', this.onProactiveVisibilityChange);
    }
    this.modeSelection = getVoicePreferences().mode;
    this.debugTranscriptEnabled = voiceDebugTranscriptEnabled();
    if (this.debugTranscriptEnabled) {
      this.ensureDebugTranscriptPanelLoaded();
    }
  }

  override willUpdate(changed: PropertyValues<this>): void {
    this.syncClearedHistoryScope();
    this.trackFeedHistory();
    if (changed.has('pageData')) {
      const nextUserId = this.pageData?.user?.id ?? null;
      if (this.lastPageUserId && this.lastPageUserId !== nextUserId) {
        this.activeController().clearDiagnosticsForAccountChange();
        this.clipboardFallbackText = null;
        this.copyFeedback = 'idle';
        // Abandon any mode save for the previous account; its result must not apply here.
        this.modeSaveEpoch++;
        this.modeQueued = null;
        this.modeSaveRunning = false;
        this.modeSaving = false;
        this.modeError = null;
        this.modeLiveText = '';
        this.modeSelection = getVoicePreferences().mode;
      }
      this.lastPageUserId = nextUserId;
    }
  }

  override disconnectedCallback(): void {
    this.disclosureAbort?.abort();
    this.disclosureAbort = null;
    if (this.copyFeedbackTimer !== null) {
      clearTimeout(this.copyFeedbackTimer);
      this.copyFeedbackTimer = null;
    }
    if (this.highlightTimer !== null) {
      clearTimeout(this.highlightTimer);
      this.highlightTimer = null;
    }
    if (this.transientToastTimer !== null) {
      clearTimeout(this.transientToastTimer);
      this.transientToastTimer = null;
    }
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.onFeatureFlagsChanged);
    window.removeEventListener(VOICE_PREFERENCES_CHANGED_EVENT, this.onVoiceSettingsChanged);
    window.removeEventListener(VOICE_CAPABILITIES_CHANGED_EVENT, this.onVoiceSettingsChanged);
    window.removeEventListener(VOICE_PROVIDER_STATUS_CHANGED_EVENT, this.onVoiceSettingsChanged);
    window.removeEventListener('storage', this.onClearedHistoryStorage);
    if (typeof document !== 'undefined') {
      document.removeEventListener('visibilitychange', this.onProactiveVisibilityChange);
    }
    this.proactiveVisibilityObserver?.disconnect();
    this.proactiveVisibilityObserver = null;
    this.proactiveIntersectingIds.clear();
    this.unsubscribe?.();
    this.unsubscribe = null;
    this.unsubscribeProactive?.();
    this.unsubscribeProactive = null;
    this.unsubscribeProactiveWake?.();
    this.unsubscribeProactiveWake = null;
    this.proactiveUnlockingPlayUpdateId = null;
    this.proactiveUnlockingPlayToken++;
    this.proactiveDeliveryModeSeq++;
    this.proactiveDeliveryMode = null;
    this.proactiveDeliveryModeLoading = false;
    this.proactiveManualPlayTracker?.dispose();
    this.proactiveManualPlayTracker = null;
    this.proactiveLatestPlayAttemptId.clear();
    this.proactiveEarlyRefusedAttemptId.clear();
    this.proactiveMarkSeenConflictRevisions.clear();
    this.proactiveLastBindingSessionKey = null;
    // A newer page may already have replaced the hook; only remove our own.
    if (window.__scionVoiceStats === this.statsFn) delete window.__scionVoiceStats;
    this.statsFn = null;
    super.disconnectedCallback();
  }

  private focusLabel(): string {
    const id = this.voiceState.focusedMessageId;
    const card = this.voiceState.replyCards.find((c) => c.message_id === id);
    return card
      ? `Using this reply: ${[card.sender, card.project].filter(Boolean).join(' · ')}`
      : 'Using this reply';
  }

  /**
   * The connection control swaps elements as the state changes (Connect,
   * Connecting, Disconnect). A keyboard activation keeps focus on the control.
   */
  private keepConnectionFocus = 0;

  private currentHubOrigin(): string {
    return typeof window !== 'undefined' && window.location?.origin
      ? window.location.origin
      : 'http://localhost';
  }

  private syncClearedHistoryScope(): void {
    const origin = this.currentHubOrigin();
    const userId = this.pageData?.user?.id ?? null;
    const nextScopeKey = clearedHistoryStorageKey(origin, userId);
    if (this.clearedHistoryScopeInitialized && nextScopeKey === this.clearedHistoryScopeKey) {
      return;
    }
    const scopeChanged = this.clearedHistoryScopeInitialized;
    this.clearedHistoryScopeInitialized = true;
    this.clearedHistoryScopeKey = nextScopeKey;
    this.clearedHistoryKeys = nextScopeKey
      ? loadClearedHistoryReceipts(origin, userId)
      : new Set<string>();
    if (scopeChanged) {
      this.announcedHistoryIds.clear();
      this.historySeeded = false;
      this.historyAnnouncement = '';
    }
  }

  private onClearedHistoryStorage = (event: StorageEvent): void => {
    if (!this.clearedHistoryScopeKey) return;
    if (event.key !== null && event.key !== this.clearedHistoryScopeKey) return;
    this.clearedHistoryKeys = loadClearedHistoryReceipts(
      this.currentHubOrigin(),
      this.pageData?.user?.id ?? null
    );
  };

  private handleClearHistory(entries: readonly VoiceFeedHistoryEntry[]): void {
    if (entries.length === 0) return;
    const next = new Set(this.clearedHistoryKeys);
    for (const entry of entries) {
      for (const token of historyReceiptTokens(entry.item)) {
        next.add(token);
      }
    }
    this.clearedHistoryKeys = next;
    saveClearedHistoryReceipts(this.currentHubOrigin(), this.pageData?.user?.id ?? null, next);
    this.historyAnnouncement = 'Cleared completed history on this device.';
  }

  /**
   * Announces each newly recorded live routine receipt once through the History
   * live region. Hydrated entries and initial mount seeding stay silent; leaving
   * History (for example a warning arrives) forgets the key.
   */
  private trackFeedHistory(): void {
    const items = this.voiceState.activityItems ?? this.voiceState.feedItems ?? [];
    const entries = projectFeedPresentation(items, this.clearedHistoryKeys).historyEntries;
    const present = new Set(entries.map((e) => e.key));
    for (const id of this.announcedHistoryIds) {
      if (!present.has(id)) this.announcedHistoryIds.delete(id);
    }
    const fresh = entries.filter((e) => !this.announcedHistoryIds.has(e.key));
    for (const e of fresh) this.announcedHistoryIds.add(e.key);
    const freshLive = fresh.filter((e) => e.item.source === 'live');
    if (this.historySeeded && freshLive.length > 0) {
      const names = freshLive.map((e) => e.item.recipient ?? 'agent');
      this.historyAnnouncement =
        freshLive.length === 1
          ? `Sent to ${names[0]}. Added to history (${entries.length}).`
          : `${freshLive.length} requests sent. Added to history (${entries.length}).`;
    }
    this.historySeeded = true;
    const active = this.activeElementInRoot();
    const request = active
      ?.closest('[data-feed-history-request]')
      ?.getAttribute('data-feed-history-request');
    this.focusedHistory = request
      ? { request }
      : active?.hasAttribute('data-feed-history-summary') ||
          active?.hasAttribute('data-feed-history-clear')
        ? { outer: true }
        : null;
  }

  /**
   * When the focused History entry (or the History summary itself) leaves the
   * page, move focus to the item it became, else History, else a stable
   * heading. Focus that is already somewhere else is never taken.
   */
  private activeElementInRoot(): Element | null {
    try {
      return (this.renderRoot as ShadowRoot | undefined)?.activeElement ?? null;
    } catch {
      // A root that is not attached yet has no focused element.
      return null;
    }
  }

  private restoreHistoryFocus(): void {
    const was = this.focusedHistory;
    if (!was) return;
    this.focusedHistory = null;
    const root = this.renderRoot;
    if (this.activeElementInRoot()) return;
    const outer = root.querySelector<HTMLElement>('[data-feed-history-summary]');
    const heading = (): HTMLElement | null =>
      root.querySelector<HTMLElement>('[data-interactions-heading]');
    let target: HTMLElement | null;
    if ('request' in was) {
      const present = [...root.querySelectorAll('[data-feed-history-request]')].some(
        (el) => el.getAttribute('data-feed-history-request') === was.request
      );
      if (present) return;
      const item = [
        ...root.querySelectorAll<HTMLElement>('[data-voice-feed] [data-dispatch-id]'),
      ].find((el) => el.getAttribute('data-dispatch-id') === was.request);
      target = item ?? outer ?? heading();
    } else {
      target = outer ?? heading();
    }
    target?.focus();
  }

  override updated(): void {
    this.restoreHistoryFocus();
    this.maybeConfirmCatchupRecapPresented();
    this.syncProactiveVisibilityObserver();
    if (this.pendingSourceRefReturnId) {
      const id = this.pendingSourceRefReturnId;
      const target =
        this.renderRoot.querySelector<HTMLElement>(
          `[data-interaction-heading="msg:${CSS.escape(id)}"]`
        ) ??
        this.renderRoot.querySelector<HTMLElement>(`[data-reply-card-heading="${CSS.escape(id)}"]`);
      if (target) {
        this.pendingSourceRefReturnId = null;
        target.scrollIntoView?.({ block: 'nearest' });
        target.focus();
      }
    }
    if (this.legacyTabUpdatesPendingFocus) {
      const heading = this.renderRoot.querySelector<HTMLElement>('[data-interactions-heading]');
      if (heading) {
        this.legacyTabUpdatesPendingFocus = false;
        heading.scrollIntoView?.({ block: 'nearest' });
        heading.focus();
      }
    }
    if (!this.keepConnectionFocus) return;
    if (performance.now() - this.keepConnectionFocus > 10_000) {
      this.keepConnectionFocus = 0;
      return;
    }
    const btn = this.renderRoot.querySelector<HTMLButtonElement>(
      '[data-voice-connection-action]:not([disabled])'
    );
    if (!btn) return;
    this.keepConnectionFocus = 0;
    btn.focus();
  }

  private isElementAndAncestorsVisible(el: HTMLElement): boolean {
    if (!el.isConnected) return false;
    let current: Node | null = el;
    while (current) {
      if (current instanceof HTMLElement) {
        if (current.hidden || current.hasAttribute('hidden') || current.hasAttribute('inert')) {
          return false;
        }
        if (typeof window !== 'undefined' && typeof window.getComputedStyle === 'function') {
          const style = window.getComputedStyle(current);
          if (
            style.display === 'none' ||
            style.visibility === 'hidden' ||
            style.visibility === 'collapse' ||
            style.opacity === '0' ||
            style.getPropertyValue('content-visibility') === 'hidden'
          ) {
            return false;
          }
        } else {
          const inline = current.style;
          if (
            inline.display === 'none' ||
            inline.visibility === 'hidden' ||
            inline.visibility === 'collapse' ||
            inline.opacity === '0'
          ) {
            return false;
          }
        }
      }
      const parent: Node | null = current.parentNode;
      if (parent && parent instanceof ShadowRoot) {
        current = parent.host;
      } else {
        current = parent;
      }
    }
    return true;
  }

  private maybeConfirmCatchupRecapPresented(): void {
    if (!this.isConnected) return;
    if (typeof document !== 'undefined' && document.visibilityState !== 'visible') return;
    const recap = this.voiceState.catchupRecap;
    if (!recap || recap.status !== 'playing') return;
    if (!recap.epoch || !recap.playbackId || !recap.generation) return;
    const expectedText = recap.text.trim();
    if (!expectedText) return;
    const section = this.renderRoot.querySelector<HTMLElement>('[data-catchup-recap]');
    if (!section) return;
    if (
      section.dataset.recapStatus !== 'playing' ||
      section.dataset.recapId !== recap.recapId ||
      section.dataset.recapEpoch !== String(recap.epoch) ||
      section.dataset.recapPlaybackId !== recap.playbackId ||
      section.dataset.recapGeneration !== String(recap.generation)
    ) {
      return;
    }
    const bodyEl = section.querySelector<HTMLElement>('.catchup-recap-body');
    if (!bodyEl) return;
    if (!this.isElementAndAncestorsVisible(bodyEl)) return;
    const renderedText = bodyEl.textContent?.trim() ?? '';
    if (!renderedText || renderedText !== expectedText) return;
    this.activeController().confirmCatchupRecapPresented({
      epoch: recap.epoch,
      recapId: recap.recapId,
      playbackId: recap.playbackId,
      generation: recap.generation,
      renderedText,
    });
  }

  private handleConnectClick(): void {
    this.keepConnectionFocus = performance.now();
    const ctrl = this.activeController();
    if (ctrl.reconnectRequiresPreflight) {
      void ctrl.reconnectAfterPreflight(this.pageData?.user?.id ?? null, { claimPlayback: true });
      return;
    }
    void ctrl.connect({ claimPlayback: true });
  }

  private handleDisconnectClick(): void {
    this.keepConnectionFocus = performance.now();
    this.activeController().disconnect();
  }

  private handleModeChange(e: Event): void {
    const value = (e.target as HTMLSelectElement).value;
    if (value !== 'push_to_talk' && value !== 'toggle_talk' && value !== 'hotword') return;
    this.modeError = null;
    this.modeLiveText = '';
    this.modeSelection = value;
    this.modeQueued = value;
    this.modeSaving = true;
    void this.runModeSaves();
  }

  /**
   * Saves activation mode requests one at a time so the server ends on the last
   * choice; a request made mid-save replaces any earlier queued one. Only the
   * `voiceMode` preference is sent: the Profile page's phrases, hands-free
   * setting and presets are never written from here. Saving never touches the
   * microphone or the connection.
   */
  private async runModeSaves(): Promise<void> {
    if (this.modeSaveRunning) return;
    this.modeSaveRunning = true;
    const epoch = this.modeSaveEpoch;
    const userId = this.pageData?.user?.id ?? null;
    try {
      while (this.modeQueued !== null && epoch === this.modeSaveEpoch) {
        const mode = this.modeQueued;
        this.modeQueued = null;
        if (!userId) {
          this.modeError = 'Sign in again to change the activation mode.';
          continue;
        }
        if (mode === getVoicePreferences().mode) {
          this.modeError = null;
          continue;
        }
        let failure: string | null = null;
        try {
          const res = await apiFetch(`/api/v1/users/${encodeURIComponent(userId)}`, {
            method: 'PATCH',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ preferences: { voiceMode: mode } }),
          });
          if (epoch !== this.modeSaveEpoch) return;
          if (!res.ok) {
            failure = await extractApiError(res, 'Failed to save the activation mode.');
          }
        } catch (err) {
          if (epoch !== this.modeSaveEpoch) return;
          failure = err instanceof Error ? err.message : 'Failed to save the activation mode.';
        }
        if (epoch !== this.modeSaveEpoch) return;
        if (failure === null) {
          setVoicePreferences({ mode });
          this.modeError = null;
          if (this.modeQueued === null) {
            this.modeLiveText = `Activation mode saved: ${MODE_LABELS[mode]}.`;
          }
        } else {
          this.modeError = `Activation mode not saved: ${failure}`;
        }
      }
    } finally {
      // A run abandoned by an account switch must not touch state the new
      // account's run owns (the switch already reset it).
      if (epoch === this.modeSaveEpoch) {
        this.modeSaveRunning = false;
        this.modeSaving = false;
        // Show what is actually saved (reverts the selector after a failure).
        this.modeSelection = getVoicePreferences().mode;
      }
    }
  }

  private currentChromeSnapshot(): VoiceChromeSnapshot {
    const s = this.voiceState;
    return {
      micState: s.micState,
      connectionState: s.connectionState,
      localListening: s.localListening,
      pendingReplyCount: 0,
      playbackActive: s.playbackActive,
      errorMessage: s.error?.message ?? null,
      inputMeter: s.inputMeter,
      turnPhase: s.turnPhase,
      micOffReason: s.micOffReason,
      longMessageWarning: s.longMessageWarning,
    };
  }

  private renderModeLimit(): TemplateResult | typeof nothing {
    const saved = getVoicePreferences().mode;
    if (getEffectiveVoiceMode() !== null) return nothing;
    const label = MODE_LABELS[saved];
    return html`<p class="mode-note" data-mode-limit>
      ${label} is unavailable in this browser. Your choice is saved and the microphone stays off.
    </p>`;
  }

  /** Live (not history-only) replies are waiting, so a dropped connection needs recovery. */
  /** True after a 4401 close while disconnected: one opaque status and Reconnect are shown. */
  private accessCheckNeeded(): boolean {
    return (
      this.voiceState.reconnectNeedsAccessCheck === true &&
      this.voiceState.connectionState !== 'connected'
    );
  }

  /** True while the top control is labelled Reconnect (see render of the connection action). */
  private reconnectControlShown(): boolean {
    return (
      this.voiceState.connectionState !== 'connected' &&
      (this.accessCheckNeeded() ||
        this.hasActionableReplies() ||
        this.liveDisconnectedAttempt() !== null)
    );
  }

  /** True when the attempt had received session.ready (even without diag_v1 or a support ref). */
  private wasEstablishedSession(attempt: VoiceDiagnosticsAttempt): boolean {
    // timings.connect is set by recordReady and, unlike stages, is never evicted by the stage cap.
    return attempt.timings.connect.state === 'ok';
  }

  /**
   * The most recent attempt when it was an established session that dropped and the page is
   * still disconnected; null for initial connect failures, after a reconnect starts, or while
   * connected. Makes no claim about the cause of the drop.
   */
  private liveDisconnectedAttempt(): VoiceDiagnosticsAttempt | null {
    if (this.voiceState.connectionState === 'connected') return null;
    const snapshot = this.voiceState.diagnostics ?? EMPTY_DIAGNOSTICS;
    const failed = snapshot.lastFailedAttempt;
    const cur = snapshot.currentAttempt;
    if (!failed || !cur || cur.attempt_index !== failed.attempt_index) return null;
    return this.wasEstablishedSession(failed) ? failed : null;
  }

  private hasActionableReplies(): boolean {
    return (
      this.voiceState.feedItems?.some((item) => {
        if (item.kind === 'standalone_reply') return !item.reply.historyOnly;
        if (item.kind === 'dispatch') return item.replies.some((r) => !r.historyOnly);
        return false;
      }) ?? false
    );
  }

  private readonly handleHotwordArmClick = (): void => {
    void this.activeController().armHotword();
  };

  private readonly handleHotwordStopClick = (): void => {
    this.activeController().disarmHotword('stop');
  };

  private readonly handleHotwordSensitivityClick = (sensitivity: HotwordSensitivity): void => {
    this.activeController().setHotwordSensitivity(sensitivity);
  };

  private renderHotwordSensitivityControl(): TemplateResult {
    const current = this.voiceState.hotwordSensitivity;
    return html`
      <div
        class="hotword-sensitivity"
        data-voice-hotword-sensitivity
        role="group"
        aria-label="Hotword sensitivity"
      >
        <div class="hotword-sensitivity-row">
          <button
            type="button"
            class="hotword-sensitivity-btn"
            data-hotword-sensitivity="standard"
            aria-pressed=${current === 'standard' ? 'true' : 'false'}
            @click=${() => this.handleHotwordSensitivityClick('standard')}
          >
            Standard
          </button>
          <button
            type="button"
            class="hotword-sensitivity-btn"
            data-hotword-sensitivity="sensitive"
            aria-pressed=${current === 'sensitive' ? 'true' : 'false'}
            @click=${() => this.handleHotwordSensitivityClick('sensitive')}
          >
            Sensitive
          </button>
        </div>
        <p class="hotword-sensitivity-hint" data-voice-hotword-sensitivity-hint>
          ${HOTWORD_SENSITIVE_HINT}
        </p>
      </div>
    `;
  }

  private readonly handleUseManualActivationClick = (): void => {
    this.modeSelection = 'push_to_talk';
    setVoicePreferences({ mode: 'push_to_talk' });
    this.requestUpdate();
  };

  private renderHotwordPanel(): TemplateResult | typeof nothing {
    if (this.modeSelection !== 'hotword') return nothing;
    const caps = getVoiceCapabilities();
    const prefs = getVoicePreferences();
    const phraseState = resolveHotwordPhraseState(prefs.hotwordPhrases);
    const hwState =
      !caps.hotwordAvailable || !phraseState.supported
        ? 'unavailable'
        : this.voiceState.hotwordState;
    const activePhrase = phraseState.activePhrase;

    if (hwState === 'unavailable') {
      const customReason = !phraseState.supported
        ? `Saved phrase '${activePhrase}' is unavailable in this lab. Hotword stays disarmed.`
        : this.voiceState.error?.message ||
          'Hotword is unavailable in this browser. Your choice is saved and the microphone stays off.';
      return html`
        <section
          class="hotword-panel"
          data-voice-hotword-panel
          data-hotword-state="unavailable"
          aria-label="Hotword status"
        >
          <div class="hotword-copy">
            <p class="hotword-status-line" data-voice-hotword-status="unavailable">
              <span
                class="hotword-indicator"
                data-hotword-state="unavailable"
                aria-hidden="true"
              ></span>
              Hotword unavailable
            </p>
            <p class="hotword-explanation">${customReason}</p>
          </div>
          <div class="hotword-actions">
            <button
              type="button"
              class="secondary-button"
              data-voice-hotword-manual
              @click=${this.handleUseManualActivationClick}
            >
              Use manual activation
            </button>
          </div>
        </section>
      `;
    }

    if (hwState === 'preparing') {
      return html`
        <section
          class="hotword-panel"
          data-voice-hotword-panel
          data-hotword-state="preparing"
          aria-label="Hotword status"
        >
          <div class="hotword-copy">
            <p
              class="hotword-status-line"
              data-voice-hotword-status="preparing"
              role="status"
              aria-live="polite"
            >
              <span
                class="hotword-indicator"
                data-hotword-state="preparing"
                aria-hidden="true"
              ></span>
              Preparing…
            </p>
            <p class="hotword-explanation">
              Checking local detector and device readiness before opening the microphone.
            </p>
          </div>
          <div class="hotword-actions">
            <button
              type="button"
              class="hotword-stop-btn"
              data-voice-hotword-cancel
              aria-label="Cancel hotword setup"
              @click=${this.handleHotwordStopClick}
            >
              Cancel
            </button>
          </div>
        </section>
      `;
    }

    if (hwState === 'waiting') {
      return html`
        <section
          class="hotword-panel"
          data-voice-hotword-panel
          data-hotword-state="waiting"
          aria-label="Hotword status"
        >
          <div class="hotword-copy">
            <p
              class="hotword-status-line"
              data-voice-hotword-status="waiting"
              role="status"
              aria-live="polite"
            >
              <span
                class="hotword-indicator"
                data-hotword-state="waiting"
                aria-hidden="true"
              ></span>
              ${hotwordWaitingCopy(activePhrase)}
            </p>
            <p class="hotword-explanation">
              ${this.hotwordTestMode
                ? `Listening locally for '${activePhrase}'. No audio leaves this browser.`
                : hotwordExplanationCopy(activePhrase)}
            </p>
            ${this.voiceState.hotwordNotice
              ? html`<p class="hotword-notice" data-voice-hotword-notice role="status">
                  ${this.voiceState.hotwordNotice}
                </p>`
              : nothing}
            ${this.renderHotwordSensitivityControl()}
          </div>
          <div class="hotword-actions">
            <button
              type="button"
              class="hotword-stop-btn"
              data-voice-hotword-stop
              aria-label=${`Stop listening for '${activePhrase}'`}
              @click=${this.handleHotwordStopClick}
            >
              <sl-icon name="stop-circle" aria-hidden="true"></sl-icon>
              Stop
            </button>
          </div>
        </section>
      `;
    }

    if (hwState === 'listening') {
      return html`
        <section
          class="hotword-panel"
          data-voice-hotword-panel
          data-hotword-state="listening"
          aria-label="Hotword status"
        >
          <div class="hotword-copy">
            <p
              class="hotword-status-line"
              data-voice-hotword-status="listening"
              data-hotword-state="listening"
              role="status"
              aria-live="polite"
            >
              <span
                class="hotword-indicator"
                data-hotword-state="listening"
                aria-hidden="true"
              ></span>
              Listening
            </p>
            <p class="hotword-explanation">
              ${this.hotwordTestMode
                ? 'Pause when finished or select Stop.'
                : 'Sending your request to Live. Pause when finished or select Stop.'}
            </p>
          </div>
          <div class="hotword-actions">
            <button
              type="button"
              class="hotword-stop-btn"
              data-voice-hotword-stop
              aria-label="Stop listening"
              @click=${this.handleHotwordStopClick}
            >
              <sl-icon name="stop-circle" aria-hidden="true"></sl-icon>
              Stop
            </button>
          </div>
        </section>
      `;
    }

    const isStopped = hwState === 'stopped';
    return html`
      <section
        class="hotword-panel"
        data-voice-hotword-panel
        data-hotword-state=${isStopped ? 'stopped' : 'disarmed'}
        aria-label="Hotword status"
      >
        <div class="hotword-copy">
          ${isStopped
            ? html`<p
                class="hotword-status-line"
                data-voice-hotword-status="stopped"
                role="status"
                aria-live="polite"
              >
                <span
                  class="hotword-indicator"
                  data-hotword-state="stopped"
                  aria-hidden="true"
                ></span>
                Stopped
              </p>`
            : nothing}
          <p class="hotword-explanation" data-voice-hotword-explanation>
            ${this.hotwordTestMode
              ? `This test listens for '${activePhrase}' on this device. No audio leaves this browser. Nothing will be sent.`
              : hotwordDisarmedExplanationCopy(activePhrase)}
          </p>
          ${this.renderHotwordSensitivityControl()}
        </div>
        <div class="hotword-actions">
          <button
            type="button"
            class="hotword-primary-btn"
            data-voice-hotword-arm
            @click=${this.handleHotwordArmClick}
          >
            <sl-icon name="mic" aria-hidden="true"></sl-icon>
            ${HOTWORD_ENABLE_BUTTON_COPY}
          </button>
        </div>
      </section>
    `;
  }

  private syncTransientToast(nextReason: string | null): void {
    const prev = this.lastObservedMicOffReason;
    this.lastObservedMicOffReason = nextReason;
    if (!nextReason) {
      this.clearTransientToast();
      return;
    }
    // Show on fresh arrival or recurrence after clearing (even with identical text).
    if (nextReason !== prev) {
      this.activeTransientToast = nextReason;
      if (this.transientToastTimer !== null) {
        clearTimeout(this.transientToastTimer);
      }
      if (this.transientToastDurationMs > 0) {
        this.transientToastTimer = setTimeout(() => {
          this.transientToastTimer = null;
          this.activeTransientToast = null;
        }, this.transientToastDurationMs);
      }
    }
  }

  private clearTransientToast(): void {
    if (this.transientToastTimer !== null) {
      clearTimeout(this.transientToastTimer);
      this.transientToastTimer = null;
    }
    this.activeTransientToast = null;
  }

  private readonly handleMenuDisclosureKeyDown = (e: KeyboardEvent): void => {
    if (e.key !== 'Escape') return;
    const details = e.currentTarget as HTMLDetailsElement | null;
    if (!details || !details.open) return;
    e.preventDefault();
    e.stopPropagation();
    details.open = false;
    details.querySelector<HTMLElement>('summary')?.focus();
  };

  private handleSourceChatLinkClick(e: MouseEvent, href: string, openerSelector: string): void {
    if (this.voiceState.connectionState !== 'connected') {
      return;
    }
    e.preventDefault();
    this.pendingChatNavConfirm = { href, openerSelector };
  }

  private handleSourceRefLinkClick(
    e: MouseEvent,
    liveMessageId: string,
    href: string,
    openerSelector: string,
    fallbackFocusSelector: string
  ): void {
    e.preventDefault();
    this.sourceRefUnavailableNotice = null;
    if (this.voiceState.connectionState === 'connected') {
      this.pendingChatNavConfirm = {
        href,
        openerSelector,
        liveMessageId,
        fallbackFocusSelector,
      };
      return;
    }
    void this.reauthorizeAndNavigateSourceRef(liveMessageId, fallbackFocusSelector, false);
  }

  private clearStaleSourceRefAcrossCopies(liveMessageId: string): void {
    const id = liveMessageId.trim();
    if (!id) return;
    const next = new Set(this.clearedSourceRefIds);
    next.add(id);
    this.clearedSourceRefIds = next;
    this.activeController().clearSourceRef(id);
    let updatesChanged = false;
    const cleanedUpdates = this.proactiveUpdates.map((u) => {
      if (u.source_message_id === id && u.source_ref) {
        updatesChanged = true;
        const { source_ref: _dropped, ...rest } = u;
        return rest;
      }
      return u;
    });
    if (updatesChanged) {
      this.proactiveUpdates = cleanedUpdates;
    }
  }

  private async reauthorizeAndNavigateSourceRef(
    liveMessageId: string,
    fallbackFocusSelector: string | undefined,
    disconnectOnSuccess: boolean
  ): Promise<void> {
    try {
      const res = await apiFetch(`/api/v1/voice/source-ref/${encodeURIComponent(liveMessageId)}`, {
        method: 'GET',
        cache: 'no-store',
      });
      if (res.ok) {
        const body = (await res.json()) as AuthorizedSourceRef;
        const ref = normalizeSourceRef(body);
        if (ref && isValidAuthorizedSourceRefPermalink(ref)) {
          try {
            window.sessionStorage?.setItem('scion:voice:source-ref-return-id', liveMessageId);
          } catch {
            // Ignore storage errors in restricted environments.
          }
          if (disconnectOnSuccess) {
            this.activeController().disconnect();
          }
          navigateTo(ref.permalink);
          return;
        }
      }
    } catch {
      // Network or parse failure fails closed: stay in Live and clear stale link.
    }

    // Fail closed on 404/error/invalid route: stay in Live (do not disconnect),
    // clear stale links across all coalesced copies, announce unavailability,
    // and recover focus to the originating Live row.
    this.clearStaleSourceRefAcrossCopies(liveMessageId);
    this.sourceRefUnavailableNotice = 'Original message is no longer available.';
    if (fallbackFocusSelector) {
      void this.updateComplete.then(() => {
        this.renderRoot.querySelector<HTMLElement>(fallbackFocusSelector)?.focus();
      });
    }
  }

  private cancelChatNavConfirm(): void {
    const opener = this.pendingChatNavConfirm?.openerSelector ?? null;
    this.pendingChatNavConfirm = null;
    if (opener) {
      void this.updateComplete.then(() => {
        this.renderRoot.querySelector<HTMLElement>(opener)?.focus();
      });
    }
  }

  private confirmChatNav(): void {
    const pending = this.pendingChatNavConfirm;
    this.pendingChatNavConfirm = null;
    if (!pending) return;
    if (pending.liveMessageId) {
      void this.reauthorizeAndNavigateSourceRef(
        pending.liveMessageId,
        pending.fallbackFocusSelector,
        true
      );
      return;
    }
    if (!pending.href) return;
    this.activeController().disconnect();
    navigateTo(pending.href);
  }

  private hasPreparingPlayback(): boolean {
    if (this.proactiveUnlockingPlayUpdateId !== null) return true;
    const states = this.voiceState.cardPlayStates;
    if (!states) return false;
    return Object.values(states).some((s) => s.phase === 'preparing');
  }

  private renderControls(
    showListenHere = false,
    diagnostics: VoiceDiagnosticsSnapshot = EMPTY_DIAGNOSTICS
  ): TemplateResult {
    const { micState, connectionState, localListening } = this.voiceState;
    const isMicActive = micState !== 'mic_off' || localListening;
    const stateLabel =
      this.modeSelection === 'hotword' && this.voiceState.hotwordState === 'listening'
        ? 'Listening'
        : this.modeSelection === 'hotword' && this.voiceState.hotwordState === 'waiting'
          ? 'On device'
          : voiceMicStateLabel(micState, this.voiceState.turnPhase);
    const providerStatus = getVoiceProviderStatus();
    const caps = getVoiceCapabilities();
    const present = getVoiceToolbarPresentation(
      this.currentChromeSnapshot(),
      getVoicePreferences(),
      getEffectiveVoiceMode(),
      providerStatus
    );
    const noProvider = providerStatus === 'unconfigured' && connectionState !== 'connected';
    const connecting = connectionState === 'connecting';
    const connected = connectionState === 'connected';
    const recovering = this.reconnectControlShown();
    const proactive = this.proactiveState;
    const showStop = this.voiceState.playbackActive || this.hasPreparingPlayback();
    const unavailable = (mode: VoiceActivationMode): boolean =>
      (mode === 'hotword' && !caps.hotwordAvailable) ||
      (mode === 'toggle_talk' && !caps.toggleTalkAvailable);
    const modeLabel = (mode: VoiceActivationMode): string =>
      unavailable(mode) ? `${MODE_LABELS[mode]} (unavailable)` : MODE_LABELS[mode];

    return html`
      <div class="live-compact-bar" data-voice-controls data-voice-toolbar-strip>
        <span
          class="state-pill"
          data-state=${micState !== 'mic_off' && this.voiceState.turnPhase !== 'idle'
            ? 'on_device'
            : micState}
          role="status"
          aria-live="polite"
        >
          <sl-icon name=${isMicActive ? 'mic' : 'mic-mute'} aria-hidden="true"></sl-icon>
          <span>${stateLabel}</span>
          <span class="conn-sep" aria-hidden="true">·</span>
          <span data-connection=${connectionState}>${this.renderConnectionLabel()}</span>
        </span>

        ${connecting
          ? html`<button
              type="button"
              class="secondary-button"
              data-voice-connection-action
              disabled
            >
              Connecting…
            </button>`
          : connected
            ? html`<button
                type="button"
                class="secondary-button"
                data-voice-connection-action="disconnect"
                @click=${this.handleDisconnectClick}
              >
                Disconnect
              </button>`
            : html`<button
                type="button"
                class="secondary-button"
                data-voice-connection-action="connect"
                data-voice-reconnect=${recovering ? '' : nothing}
                ?disabled=${noProvider}
                aria-describedby=${noProvider ? 'voice-connect-note' : nothing}
                @click=${this.handleConnectClick}
              >
                ${recovering ? 'Reconnect' : 'Connect'}
              </button>`}
        ${showListenHere
          ? html`
              <button
                type="button"
                class="secondary-button"
                data-listen-here
                @click=${this.handleListenHere}
              >
                <sl-icon name="volume-up" aria-hidden="true"></sl-icon>
                Listen here
              </button>
            `
          : nothing}

        <button
          type="button"
          class="secondary-button"
          data-voice-strip-mute
          aria-pressed=${proactive.muted ? 'true' : 'false'}
          title="Mutes audio on this browser/device only."
          @click=${(): void => void this.activeProactiveStore().toggleLocalMute()}
        >
          <sl-icon
            name=${proactive.muted ? 'volume-mute' : 'volume-up'}
            aria-hidden="true"
          ></sl-icon>
          ${proactive.muted ? 'Unmute this device' : 'Mute this device'}
        </button>

        ${proactive.muteSyncFailed
          ? html`
              <button
                type="button"
                class="secondary-button retry-sync-button"
                data-voice-strip-retry-sync
                @click=${(): void => void this.activeProactiveStore().retryMuteSync()}
              >
                Muted here · Retry sync
              </button>
            `
          : nothing}
        ${showStop
          ? html`
              <button
                type="button"
                class="secondary-button stop-button"
                data-voice-strip-stop
                @click=${(e: Event): void => void this.handleToolbarStop(e)}
              >
                <sl-icon name="stop-circle" aria-hidden="true"></sl-icon>
                Stop playback
              </button>
            `
          : nothing}

        <details
          class="voice-menu-disclosure"
          data-voice-options
          @keydown=${this.handleMenuDisclosureKeyDown}
        >
          <summary class="secondary-button" data-voice-options-toggle>Options</summary>
          <div class="voice-options-panel" data-voice-options-panel>
            <div class="voice-options-row">
              <label class="mode-control">
                <span class="mode-label">Activation mode</span>
                <select
                  class="mode-select"
                  data-voice-mode-select
                  aria-busy=${this.modeSaving ? 'true' : 'false'}
                  .value=${this.modeSelection}
                  @change=${this.handleModeChange}
                >
                  ${(['push_to_talk', 'toggle_talk', 'hotword'] as const).map(
                    (m) =>
                      html`<option value=${m} ?selected=${this.modeSelection === m}>
                        ${modeLabel(m)}
                      </option>`
                  )}
                </select>
              </label>

              <label class="output-select-wrap">
                <span>Speaker</span>
                ${proactive.setSinkIdSupported
                  ? html`
                      <select
                        class="output-select"
                        aria-label="Output device"
                        data-voice-output-select
                        .value=${proactive.selectedOutputSinkId}
                        @change=${(e: Event): void =>
                          this.activeProactiveStore().selectOutputSink(
                            (e.target as HTMLSelectElement).value
                          )}
                      >
                        <option value="">System default output</option>
                        ${proactive.outputDevices
                          .filter((d) => d.deviceId !== 'default')
                          .map(
                            (d) =>
                              html`<option
                                value=${d.deviceId}
                                ?selected=${proactive.selectedOutputSinkId === d.deviceId}
                              >
                                ${d.label}
                              </option>`
                          )}
                      </select>
                    `
                  : html`
                      <select
                        class="output-select"
                        aria-label="Output device"
                        data-voice-output-select
                        disabled
                        title="This browser does not support selecting an audio output device."
                      >
                        <option value="">System default output</option>
                      </select>
                    `}
              </label>
            </div>

            <ul class="dot-key" aria-label="Voice status key" data-voice-key>
              ${VOICE_DOT_LEGEND.map((entry) => {
                const current = entry.state === present.dotState;
                return html`<li
                  class="dot-key-item"
                  data-dot-state=${entry.state}
                  data-current=${current ? 'true' : 'false'}
                  aria-current=${current ? 'true' : nothing}
                >
                  <span class="key-dot" data-dot-state=${entry.state} aria-hidden="true"></span>
                  <span class="key-label">${entry.label}</span>
                  ${current
                    ? html`<sl-icon name="check-lg" class="key-marker" aria-hidden="true"></sl-icon
                        ><span class="sr-only"> (current)</span>`
                    : nothing}
                </li>`;
              })}
            </ul>

            ${this.renderHelpDisclosure()}

            <div class="voice-options-row">
              <button
                type="button"
                class="secondary-button diag-copy-button"
                data-copy-diagnostics
                @click=${this.handleCopyDiagnostics}
              >
                <sl-icon
                  name=${this.copyFeedback === 'copied' ? 'check' : 'clipboard'}
                  aria-hidden="true"
                ></sl-icon>
                ${this.copyFeedback === 'copied' ? 'Copied' : 'Copy diagnostics'}
              </button>
              <button
                type="button"
                class="secondary-button"
                data-open-chat
                @click=${(): void => this.openChat()}
              >
                Open Chat
              </button>
            </div>
            <p class="hint-text" data-chat-handoff-hint>
              Use Chat to write or edit messages. Opening Chat stops Live and clears these captions.
            </p>
            ${this.renderDiagnosticsDisclosure(diagnostics)}
          </div>
        </details>
      </div>

      ${noProvider
        ? html`<p class="mode-note" id="voice-connect-note" data-no-provider-note>
            ${VOICE_NO_PROVIDER_TEXT}
          </p>`
        : nothing}
      ${this.renderModeLimit()} ${this.renderHotwordPanel()}
      ${this.modeError
        ? html`<p class="mode-error" role="alert" data-mode-error>${this.modeError}</p>`
        : nothing}

      <div class="sr-only" role="status" aria-live="polite" aria-atomic="true" data-mode-announcer>
        ${this.modeLiveText}
      </div>
    `;
  }

  private renderHelpDisclosure(): TemplateResult {
    const connected = this.voiceState.connectionState === 'connected';
    const helpCatalogGranted = this.voiceState.helpCatalogGranted === true;
    const help = this.voiceState.sessionHelp ?? null;

    return html`
      <details class="voice-help-disclosure" data-voice-help>
        <summary class="voice-help-summary" data-voice-help-toggle>What can I ask?</summary>
        <div class="voice-help-body" data-voice-help-body>
          ${!connected
            ? html`<p class="voice-help-note" data-voice-help-state="disconnected">
                Connect to see what’s available.
              </p>`
            : !helpCatalogGranted || !help
              ? html`<p class="voice-help-note" data-voice-help-state="unsupported_hub">
                  This Hub doesn’t provide a list of voice commands.
                </p>`
              : html`
                  ${help.items && help.items.length > 0
                    ? html`<ul class="voice-help-list" data-voice-help-list>
                        ${help.items.map(
                          (item) =>
                            html`<li class="voice-help-item" data-task-id=${item.task_id}>
                              <span class="voice-help-label">${item.label}</span>
                              <span class="voice-help-example">“${item.example_ask}”</span>
                            </li>`
                        )}
                      </ul>`
                    : nothing}
                  ${help.boundary
                    ? html`<p class="voice-help-boundary" data-voice-help-boundary>
                        ${help.boundary}
                      </p>`
                    : nothing}
                `}
        </div>
      </details>
    `;
  }

  private renderConnectionLabel(): string {
    switch (this.voiceState.connectionState) {
      case 'connected':
        return 'Connected';
      case 'connecting':
        return 'Connecting…';
      default:
        return 'Disconnected';
    }
  }

  private isSafeInAppLink(link: string | undefined): link is string {
    if (!link || !link.startsWith('/') || link.startsWith('//') || link.startsWith('/\\')) {
      return false;
    }
    try {
      const base =
        typeof window !== 'undefined' && window.location.origin !== 'null'
          ? window.location.origin
          : 'https://scion.local';
      return new URL(link, base).origin === base;
    } catch {
      return false;
    }
  }

  /**
   * Announces each live answer once. Answers present when the page mounts
   * (navigation back to the page) are recorded as already announced.
   */
  private updateAnnouncement(next: VoiceControllerState): void {
    for (const item of next.feedItems) {
      if (item.kind !== 'standalone_turn') continue;
      if (!item.answer) {
        for (const c of item.captions) {
          if (c.speaker !== 'assistant' || !c.final) continue;
          const text = c.text.trim();
          if (!text) continue;
          if (this.firstSnapshot) {
            this.announcedCaptionSpans.add(c.spanId);
            continue;
          }
          if (!this.announcedCaptionSpans.has(c.spanId)) {
            this.announcedCaptionSpans.add(c.spanId);
            this.announcement = text;
          }
        }
        continue;
      }
      const id = item.answer.utteranceId;
      const msg = item.answer.message;
      if (this.firstSnapshot) {
        if (msg.state !== 'checking') this.announcedAnswers.set(id, msg.state);
        else this.announcedChecking.add(id);
        continue;
      }
      if (msg.state === 'checking') {
        if (item.answer.checkingVisible && !this.announcedChecking.has(id)) {
          this.announcedChecking.add(id);
          this.announcement =
            msg.answer_kind === 'projects' ? 'Checking projects' : 'Checking the Hub';
        }
        continue;
      }
      if (msg.state === 'access_changed') {
        if (this.openDisclosure?.utteranceId === id) {
          this.disclosureAbort?.abort();
          this.disclosureAbort = null;
          this.openDisclosure = null;
        }
      }
      if (this.announcedAnswers.has(id)) {
        // Access withdrawn after an announcement: replace the stale text.
        if (msg.state === 'access_changed' && this.announcedAnswers.get(id) !== 'access_changed') {
          this.announcedAnswers.set(id, 'access_changed');
          this.announcement = this.stateCopy(msg);
        }
        continue;
      }
      const readMode = classifyStandaloneTurnRead(item, next.replyCards, next.playbackActive, {
        allowStreamingPrefix: false,
      });
      if (readMode.kind === 'full_read_in_feed') {
        this.announcedAnswers.set(id, msg.state);
        this.announcement = `Reading full reply from ${readMode.source.label}.`;
        continue;
      }
      const caption = this.answerCaptionText(item.captions, msg);
      const copy = this.stateCopy(msg);
      if (caption === null && !copy) continue;
      this.announcedAnswers.set(id, msg.state);
      const sources = (msg.sources ?? []).map((src) => this.sourceSummary(src)).filter(Boolean);
      const parts = [
        caption ? `Answer: ${caption}.` : '',
        sources.length > 0 ? `Source: ${sources.join('; ')}.` : copy,
      ];
      this.announcement = parts.filter(Boolean).join(' ');
    }
    if (next.cardPlayAnnouncement) {
      if (this.firstSnapshot) {
        this.lastCardPlayAnnouncementSeq = next.cardPlayAnnouncement.seq;
      } else if (next.cardPlayAnnouncement.seq !== this.lastCardPlayAnnouncementSeq) {
        const { seq, text, phase } = next.cardPlayAnnouncement;
        this.lastCardPlayAnnouncementSeq = seq;
        // Single-owner announcement boundary: [data-card-play-announcer] announces
        // only start/playing state (preparing/playing); inline [data-reply-play-status]
        // elements own failure/refusal/disconnected copy via role="status".
        if (phase === 'preparing' || phase === 'playing') {
          this.cardPlayLiveText = '';
          void this.updateComplete.then(() => {
            if (this.lastCardPlayAnnouncementSeq === seq) {
              this.cardPlayLiveText = text;
            }
          });
        }
      }
    }
    if (next.replyListAnnouncement) {
      if (this.firstSnapshot) {
        this.lastReplyListAnnouncementSeq = next.replyListAnnouncement.seq;
      } else if (next.replyListAnnouncement.seq !== this.lastReplyListAnnouncementSeq) {
        const { seq, text } = next.replyListAnnouncement;
        this.lastReplyListAnnouncementSeq = seq;
        this.announcement = '';
        void this.updateComplete.then(() => {
          if (this.lastReplyListAnnouncementSeq === seq) {
            this.announcement = text;
          }
        });
      }
    }
    this.firstSnapshot = false;
  }

  /** Final assistant caption text for a turn; never shown when access changed. */
  private answerCaptionText(
    captions: readonly VoiceCaptionEntry[],
    msg: AnswerSourceMessage
  ): string | null {
    if (msg.state === 'access_changed') return null;
    const final = captions.filter((c) => c.speaker === 'assistant' && c.final);
    return final.length > 0 ? final.map((c) => c.text).join(' ') : null;
  }

  private stateCopy(msg: AnswerSourceMessage): string {
    switch (msg.state) {
      case 'access_changed':
        return 'That source is no longer available to you.';
      case 'lookup_timeout':
        return "Couldn't check the Hub right now.";
      case 'unavailable':
        // Reason copy only for a confirmed Inbox answer; never inferred from a generic event.
        if (msg.answer_kind === 'inbox') {
          if (msg.reason === 'unavailable_here') return "I can't access your Scion Inbox here.";
          if (msg.reason === 'read_failed') return "I couldn't load your Inbox just now.";
          if (msg.reason === 'ambiguous') return 'Your Scion Inbox or unplayed Voice replies?';
        }
        return 'No source you can view is available for this answer.';
      default:
        return '';
    }
  }

  private sourceSummary(src: AnswerSourceEntry): string {
    const when = src.recorded_at ? formatSourceTime(src.recorded_at) : '';
    return [src.label, when].filter(Boolean).join(', ');
  }

  private formatAssistantSourceLine(src: AnswerSourceEntry): string {
    const when = src.recorded_at ? formatSourceTime(src.recorded_at) : '';
    const formattedWhen = when ? when.charAt(0).toUpperCase() + when.slice(1) : '';
    return [src.label || 'Assistant', formattedWhen].filter(Boolean).join(' · ');
  }

  private formatHubSourceLine(src: AnswerSourceEntry, msg: AnswerSourceMessage): string {
    const obsIso = src.recorded_at ?? msg.as_of ?? '';
    const when = obsIso ? formatSourceTime(obsIso) : '';
    const checked = when
      ? when.startsWith('today at ')
        ? `Checked at ${when.slice('today at '.length)}`
        : `Checked ${when}`
      : '';
    return [src.label || 'Hub', checked].filter(Boolean).join(' · ');
  }

  private navigateToCaptionSpan(spanId: string): void {
    // Recheck presence in both authoritative feed state and rendered DOM before scrolling.
    if (!hasRenderedCaptionSpan(this.voiceState.feedItems, spanId)) {
      this.announcement = 'That earlier answer is no longer available in this view.';
      return;
    }
    const target = this.renderRoot.querySelector<HTMLElement>(
      `[data-caption-span="${CSS.escape(spanId)}"]`
    );
    if (!target) {
      this.announcement = 'That earlier answer is no longer available in this view.';
      return;
    }
    const reduce = window.matchMedia?.('(prefers-reduced-motion: reduce)').matches;
    target.scrollIntoView({ behavior: reduce ? 'auto' : 'smooth', block: 'center' });
    this.highlightedSpanId = spanId;
    if (this.highlightTimer !== null) {
      clearTimeout(this.highlightTimer);
    }
    this.highlightTimer = setTimeout(() => {
      this.highlightTimer = null;
      if (this.highlightedSpanId === spanId) {
        this.highlightedSpanId = null;
      }
    }, 2500);
    this.announcement = 'Jumped to earlier answer.';
  }

  private async handleReadFullReply(
    utteranceId: string,
    src: AnswerSourceEntry,
    openerKey: string
  ): Promise<void> {
    const messageId = src.card_ref?.message_id?.trim();
    if (!messageId) return;

    if (this.openDisclosure?.openerKey === openerKey) {
      await this.closeSourceDisclosure();
      return;
    }

    const selector =
      src.card_ref?.kind === 'sent'
        ? `[data-dispatch-message-id="${CSS.escape(messageId)}"]`
        : `[data-reply-card="${CSS.escape(messageId)}"]`;
    const existingCard = this.renderRoot.querySelector<HTMLElement>(selector);
    if (existingCard) {
      this.disclosureAbort?.abort();
      this.disclosureAbort = null;
      this.openDisclosure = null;
      this.highlightedOriginalCardId = messageId;
      this.highlightedOriginalOpenerKey = openerKey;
      await this.updateComplete;
      const reduce = window.matchMedia?.('(prefers-reduced-motion: reduce)').matches;
      existingCard.scrollIntoView({ behavior: reduce ? 'auto' : 'smooth', block: 'center' });
      const heading =
        existingCard.querySelector<HTMLElement>(
          `[data-reply-card-heading="${CSS.escape(messageId)}"]`
        ) ?? existingCard;
      if (!heading.hasAttribute('tabindex')) heading.setAttribute('tabindex', '-1');
      heading.focus({ preventScroll: true });
      return;
    }

    this.disclosureAbort?.abort();
    const ac = new AbortController();
    this.disclosureAbort = ac;
    const seq = ++this.disclosureRequestSeq;
    this.highlightedOriginalCardId = null;
    this.highlightedOriginalOpenerKey = null;
    this.openDisclosure = {
      openerKey,
      utteranceId,
      messageId,
      status: 'loading',
    };

    try {
      const result = await fetchDelegateSource(messageId, {
        signal: ac.signal,
        ...(this.sourceFetcher ? { fetcher: this.sourceFetcher } : {}),
      });
      if (seq !== this.disclosureRequestSeq || ac.signal.aborted) return;
      if (result.ok) {
        this.openDisclosure = {
          openerKey,
          utteranceId,
          messageId,
          status: 'loaded',
          source: result.source,
        };
      } else {
        this.openDisclosure = {
          openerKey,
          utteranceId,
          messageId,
          status: 'error',
          errorKind: result.kind,
          errorMessage: result.message,
        };
      }
      await this.updateComplete;
      const closeBtn = this.renderRoot.querySelector<HTMLElement>('[data-source-disclosure-close]');
      closeBtn?.focus();
    } catch (err) {
      if (err instanceof DOMException && err.name === 'AbortError') return;
      if (seq !== this.disclosureRequestSeq) return;
      this.openDisclosure = {
        openerKey,
        utteranceId,
        messageId,
        status: 'error',
        errorKind: 'lookup_failed',
        errorMessage: "Couldn't check the Hub right now.",
      };
      await this.updateComplete;
      const closeBtn = this.renderRoot.querySelector<HTMLElement>('[data-source-disclosure-close]');
      closeBtn?.focus();
    }
  }

  private async closeSourceDisclosure(): Promise<void> {
    this.disclosureAbort?.abort();
    this.disclosureAbort = null;
    const openerKey = this.openDisclosure?.openerKey ?? null;
    this.openDisclosure = null;
    await this.updateComplete;
    if (openerKey) {
      this.renderRoot
        .querySelector<HTMLElement>(`[data-source-opener="${CSS.escape(openerKey)}"]`)
        ?.focus();
    }
  }

  private async clearHighlightedOriginal(): Promise<void> {
    const openerKey = this.highlightedOriginalOpenerKey;
    this.highlightedOriginalCardId = null;
    this.highlightedOriginalOpenerKey = null;
    await this.updateComplete;
    if (openerKey) {
      this.renderRoot
        .querySelector<HTMLElement>(`[data-source-opener="${CSS.escape(openerKey)}"]`)
        ?.focus();
    }
  }

  private async handleStopReplyCard(messageId: string): Promise<void> {
    const activeRendition = this.voiceState.cardPlayStates?.[messageId]?.rendition ?? null;
    this.activeController().stopCardPlayback(messageId, 'user_stop');
    await this.updateComplete;
    const escapedId = CSS.escape(messageId);
    const focusTarget =
      (activeRendition === 'full'
        ? this.renderRoot.querySelector<HTMLElement>(`[data-reply-read-full-button="${escapedId}"]`)
        : null) ??
      this.renderRoot.querySelector<HTMLElement>(`[data-reply-play-button="${escapedId}"]`) ??
      this.renderRoot.querySelector<HTMLElement>(`[data-reply-card-heading="${escapedId}"]`);
    focusTarget?.focus();
  }

  private async restoreFocusAfterStop(
    btn: HTMLElement,
    fallbackSelector: '[data-voice-strip-mute]' | '[data-voice-feed-heading]'
  ): Promise<void> {
    await this.updateComplete;
    const activeAfter = this.shadowRoot?.activeElement;
    if (activeAfter && activeAfter !== btn && activeAfter.isConnected) {
      return;
    }
    const target =
      this.renderRoot.querySelector<HTMLElement>(fallbackSelector) ??
      this.renderRoot.querySelector<HTMLElement>('[data-voice-feed-heading]');
    target?.focus();
  }

  private async handleCheckingStop(event: Event): Promise<void> {
    const btn = event.currentTarget instanceof HTMLElement ? event.currentTarget : null;
    const hadFocus =
      btn !== null && (this.shadowRoot?.activeElement === btn || document.activeElement === btn);
    const ctrl = this.activeController();
    const hadPlayback = this.voiceState.playbackActive;
    ctrl.stopPlayback('user_stop');
    ctrl.stopAllCardAndCheckingActivity('user_stop', hadPlayback);
    if (hadFocus && btn) {
      await this.restoreFocusAfterStop(btn, '[data-voice-feed-heading]');
    }
  }

  private renderSourceDisclosure(
    disclosure: NonNullable<ScionPageVoice['openDisclosure']>
  ): TemplateResult {
    const src = disclosure.source;
    const stateAttr =
      disclosure.status === 'error' ? (disclosure.errorKind ?? 'lookup_failed') : disclosure.status;
    const when = src?.recordedAt ? formatSourceTime(src.recordedAt) : '';
    const attribution = src
      ? [src.kind === 'sent' ? 'You asked' : src.speaker, src.projectSlug || '', when]
          .filter(Boolean)
          .join(' · ')
      : 'Original reply';
    const isRevokedRow = Boolean(
      src &&
      (src.revoked === true || src.replyState === 'revoked' || src.heard === 'expired_unheard')
    );
    const isMissingParent = Boolean(
      src &&
      src.kind === 'reply' &&
      (src.verifiedLink === false ||
        src.parentStatus === 'missing_parent' ||
        src.parentStatus === 'unlinked')
    );

    return html`
      <section
        class="source-disclosure"
        role="region"
        aria-label="Original reply"
        tabindex="-1"
        data-source-disclosure=${disclosure.messageId}
        data-source-disclosure-state=${stateAttr}
        @keydown=${(e: KeyboardEvent): void => {
          if (e.key === 'Escape') {
            e.preventDefault();
            void this.closeSourceDisclosure();
          }
        }}
      >
        <div class="source-disclosure-header">
          <span class="source-disclosure-meta" data-source-disclosure-attribution
            >${attribution}</span
          >
          <button
            type="button"
            class="secondary-button"
            data-source-disclosure-close
            @click=${(): void => {
              void this.closeSourceDisclosure();
            }}
          >
            Close
          </button>
        </div>
        ${disclosure.status === 'loading'
          ? html`<p class="muted" role="status">Loading original reply…</p>`
          : disclosure.status === 'error'
            ? html`<p class="source-disclosure-error" role="status" data-source-disclosure-error>
                ${disclosure.errorMessage}
              </p>`
            : src
              ? html`
                  ${src.recordedAt
                    ? html`<p class="muted">
                        Exact time:
                        <time datetime=${src.recordedAt}
                          >${formatSourceExactTime(src.recordedAt)}</time
                        >
                      </p>`
                    : nothing}
                  ${isRevokedRow
                    ? html`<span class="answer-badge" data-source-disclosure-revoked
                        >Expired before you heard it</span
                      >`
                    : nothing}
                  ${isMissingParent
                    ? html`<span class="answer-badge" data-source-disclosure-missing-parent
                        >Not linked to a request</span
                      >`
                    : nothing}
                  ${src.body.length > 0
                    ? html`<blockquote
                        class="source-disclosure-body"
                        data-source-disclosure-body
                        .textContent=${src.body}
                      ></blockquote>`
                    : html`<p class="muted">No original text available.</p>`}
                `
              : nothing}
      </section>
    `;
  }

  private renderSource(
    utteranceId: string,
    src: AnswerSourceEntry,
    msg: AnswerSourceMessage
  ): TemplateResult {
    if (src.kind === 'assistant') {
      const line = this.formatAssistantSourceLine(src);
      const spanId = src.card_ref?.span_id ?? '';
      const isRendered = Boolean(
        spanId && hasRenderedCaptionSpan(this.voiceState.feedItems, spanId)
      );
      return html`
        <li data-answer-source=${src.ref} data-source-kind=${src.kind}>
          ${isRendered
            ? html`<button
                type="button"
                class="source-link-btn"
                data-source-span-link=${spanId}
                @click=${(): void => this.navigateToCaptionSpan(spanId)}
              >
                ${line}
              </button>`
            : html`<p class="muted" data-source-unavailable-link>
                Earlier answer is not available in this view.
              </p>`}
          ${src.recorded_at
            ? html`<p class="muted" data-source-exact-time>
                Exact time:
                <time datetime=${src.recorded_at}>${formatSourceExactTime(src.recorded_at)}</time>
              </p>`
            : nothing}
        </li>
      `;
    }

    if (src.kind === 'hub') {
      const obsIso = src.recorded_at ?? msg.as_of ?? '';
      const line = this.formatHubSourceLine(src, msg);
      return html`
        <li data-answer-source=${src.ref} data-source-kind=${src.kind}>
          <p class="source-line">${line}</p>
          ${obsIso
            ? html`<p class="muted" data-source-exact-time>
                Exact time:
                <time datetime=${obsIso}>${formatSourceExactTime(obsIso)}</time>
              </p>`
            : nothing}
        </li>
      `;
    }
    const when = src.recorded_at ? formatSourceTime(src.recorded_at) : '';
    const prefix = src.kind === 'sent' ? 'You asked' : src.kind === 'lifecycle' ? 'Hub status' : '';
    const line = [prefix, src.label, when].filter(Boolean).join(' · ');
    const heard =
      src.heard === 'played'
        ? 'Heard'
        : src.heard === 'unheard'
          ? 'Not heard yet'
          : src.heard === 'dismissed'
            ? 'Dismissed'
            : src.heard === 'expired_unheard'
              ? 'Expired before you heard it'
              : '';
    const delivery =
      src.delivery === 'failed'
        ? 'Not delivered'
        : src.delivery === 'pending'
          ? 'Delivery pending'
          : src.delivery === 'unknown_no_receipt'
            ? 'No confirmation it was sent'
            : '';
    const cardRefId = src.card_ref?.message_id?.trim() || '';
    const openerKey = `${utteranceId}:${src.ref}`;
    const isDisclosureOpen = this.openDisclosure?.openerKey === openerKey;
    const readControlLabel =
      src.kind === 'sent' || src.card_ref?.kind === 'sent'
        ? 'Show what you sent'
        : 'Read full reply';
    return html`
      <li data-answer-source=${src.ref} data-source-kind=${src.kind}>
        <p class="source-line">${line}</p>
        ${src.recorded_at
          ? html`<p class="muted" data-source-exact-time>
              Exact time:
              <time datetime=${src.recorded_at}>${formatSourceExactTime(src.recorded_at)}</time>
            </p>`
          : nothing}
        ${src.mentions && src.mentions.length > 0
          ? html`<p data-source-mentions>
              Mentions: ${src.mentions.map((m) => html`“${m}” `)}
              <span class="muted">(their words, not checked)</span>
            </p>`
          : nothing}
        ${src.lifecycle
          ? html`<p data-source-lifecycle>
                ${[src.lifecycle.phase, src.lifecycle.activity].filter(Boolean).join(' · ')}
                ${src.lifecycle.stale
                  ? html`<span class="muted">(may be out of date)</span>`
                  : nothing}
              </p>
              <p class="muted">This says nothing about whether the work is done.</p>`
          : nothing}
        ${heard || delivery
          ? html`<p class="muted">${[heard, delivery].filter(Boolean).join(' · ')}</p>`
          : nothing}
        ${src.kind === 'reply' && src.verified_link === false
          ? html`<span class="answer-badge">Not linked to a request</span>`
          : nothing}
        ${cardRefId
          ? html`<div class="answer-actions">
              <button
                type="button"
                class="secondary-button"
                data-read-full-reply=${cardRefId}
                data-source-opener=${openerKey}
                aria-expanded=${isDisclosureOpen ? 'true' : 'false'}
                @click=${(): void => {
                  void this.handleReadFullReply(utteranceId, src, openerKey);
                }}
              >
                ${readControlLabel}
              </button>
            </div>`
          : nothing}
        ${isDisclosureOpen && this.openDisclosure
          ? this.renderSourceDisclosure(this.openDisclosure)
          : nothing}
      </li>
    `;
  }

  /** Deliberate Chat handoff: Live stops and clears sensitive captions, then navigates. */
  private openChat(): void {
    this.activeController().prepareChatHandoff();
    navigateTo(trustedChatHandoffPath());
  }

  private renderAnswerBlock(item: VoiceStandaloneTurnItem): TemplateResult | typeof nothing {
    const answer = item.answer;
    if (!answer) return nothing;
    const msg = answer.message;
    if (msg.state === 'checking') {
      if (!answer.checkingVisible) return nothing;
      const checkingCopy =
        msg.answer_kind === 'projects' ? 'Checking projects…' : 'Checking the Hub…';
      return html`<div class="answer-block" data-answer-state="checking">
        <div class="checking-row">
          <p><span class="checking-spinner" aria-hidden="true"></span>${checkingCopy}</p>
          <button
            type="button"
            class="secondary-button"
            data-voice-stop
            @click=${(e: Event): void => {
              void this.handleCheckingStop(e);
            }}
          >
            Stop checking
          </button>
        </div>
      </div>`;
    }
    const sources = msg.sources ?? [];
    // Only states that actually performed a source read may claim a "Checked" timestamp;
    // ambiguous / unopened / unavailable / failed / timeout answers never read a source.
    const hasSourceRead = msg.state === 'verified' || msg.state === 'unverified_fallback';
    // The card owns the single checked time; it stays (as unavailable) after figures are withdrawn.
    const isInboxCard = msg.answer_kind === 'inbox' && hasSourceRead;
    // Render an explicit user-gesture link only for the authorized structured Inbox signal.
    // Never match English captions, never treat generic ambiguous recall as Inbox, and never auto-open.
    const showOpenInboxAction = msg.state === 'ambiguous' && msg.answer_kind === 'inbox';
    const showCheckedAsOf = Boolean(msg.as_of) && !isInboxCard && hasSourceRead;
    // A visible Hub caption already carries the reason; do not repeat it as a generic line.
    const inboxReasonSpoken =
      msg.answer_kind === 'inbox' &&
      msg.reason !== undefined &&
      this.answerCaptionText(item.captions, msg) !== null;
    const copy = inboxReasonSpoken ? '' : this.stateCopy(msg);
    const hasBody =
      isInboxCard ||
      showOpenInboxAction ||
      sources.length > 0 ||
      msg.state === 'verified' ||
      msg.state === 'unverified_fallback' ||
      copy !== '';
    if (!hasBody && !showCheckedAsOf) return nothing;
    return html`
      <div
        class="answer-block"
        role="group"
        aria-label="Answer source"
        data-answer-state=${msg.state}
      >
        ${msg.state === 'unverified_fallback'
          ? html`<span class="answer-badge">Summary unavailable</span>`
          : nothing}
        ${isInboxCard
          ? (this.ensureInboxCardLoaded(),
            html`<scion-voice-inbox-card
              .inbox=${msg.inbox}
              .accountId=${this.pageData?.user?.id ?? null}
              @inbox-withdrawn=${(): void =>
                this.activeController().withdrawInboxFigures(msg.utterance_id)}
            ></scion-voice-inbox-card>`)
          : sources.length > 0
            ? html`<ul class="source-list">
                ${sources.map((src) => this.renderSource(answer.utteranceId, src, msg))}
              </ul>`
            : msg.state === 'verified'
              ? html`<p class="muted">No saved source for this answer.</p>`
              : copy
                ? html`<p data-answer-copy>${copy}</p>`
                : nothing}
        ${showOpenInboxAction
          ? html`<div class="answer-actions">
              <a class="secondary-button" href="/profile/inbox" data-open-inbox-link
                >Open Scion Inbox</a
              >
            </div>`
          : nothing}
        ${showCheckedAsOf && msg.as_of
          ? html`<p class="muted" data-answer-as-of>
              Checked <time datetime=${msg.as_of}>${formatSourceTime(msg.as_of)}</time>
            </p>`
          : nothing}
      </div>
    `;
  }

  private renderRecapStatusLabel(status: VoiceCatchupRecap['status']): string {
    switch (status) {
      case 'playing':
        return 'Playing';
      case 'completed':
        return 'Summary complete';
      case 'stopped':
        return 'Stopped';
      case 'interrupted':
        return 'Interrupted';
      case 'count_only':
        return 'Replies waiting';
    }
  }

  private renderRecapLiveAnnouncement(status: VoiceCatchupRecap['status']): string {
    switch (status) {
      case 'playing':
        return 'Catch-up summary playing';
      case 'completed':
        return 'Catch-up summary complete';
      case 'stopped':
        return 'Catch-up summary stopped';
      case 'interrupted':
        return 'Catch-up summary interrupted';
      case 'count_only':
        return 'Replies waiting';
    }
  }

  private formatRecapScope(recap: VoiceCatchupRecap): string {
    const idSet = new Set(recap.messageIds);
    const includedCards = this.voiceState.replyCards.filter((c) => idSet.has(c.message_id));
    const count = recap.messageIds.length || includedCards.length;
    const noun = count === 1 ? 'reply' : 'replies';

    if (recap.status === 'count_only') {
      return count > 0
        ? `${count} ${noun} waiting below. Select a reply to play it.`
        : 'Select a reply below to play it.';
    }

    if (includedCards.length > 0) {
      const senderProjects = new Set<string>();
      const senders = new Set<string>();
      let singleSender = '';
      let singleProject = '';
      for (const card of includedCards) {
        senders.add(card.sender);
        senderProjects.add(`${card.sender}::${card.project}`);
        singleSender = card.sender;
        singleProject = card.project;
      }
      if (senderProjects.size === 1 && singleSender) {
        const projectSuffix = singleProject ? ` (${singleProject})` : '';
        return `Covers ${count} ${noun} from ${singleSender}${projectSuffix}. Full replies remain unplayed below.`;
      }
      return `Covers ${count} ${noun} from ${Array.from(senders).join(', ')}. Full replies remain unplayed below.`;
    }

    return count > 0
      ? `Covers ${count} ${noun}. Full replies remain unplayed below.`
      : 'Full replies remain unplayed below.';
  }

  private async handleStopRecap(): Promise<void> {
    this.activeController().stopCatchupRecap();
    await this.updateComplete;
    const hideBtn = this.renderRoot.querySelector<HTMLElement>('[data-recap-hide]');
    hideBtn?.focus();
  }

  private async handleHideRecap(): Promise<void> {
    this.activeController().hideCatchupRecap();
    await this.updateComplete;
    const firstCardBtn =
      this.renderRoot.querySelector<HTMLElement>(
        '[data-reply-card] .card-actions button:not(:disabled)'
      ) ?? this.renderRoot.querySelector<HTMLElement>('[data-feed-heading]');
    firstCardBtn?.focus();
  }

  private async handleDismissCard(messageId: string): Promise<void> {
    const list = this.renderRoot.querySelector<HTMLElement>('[data-interactions-list]');
    const rowKeys = list
      ? Array.from(list.querySelectorAll<HTMLElement>('[data-interaction-key]')).map(
          (el) => el.dataset.interactionKey ?? ''
        )
      : [];
    const currentKey = `msg:${messageId}`;
    const idx = rowKeys.indexOf(currentKey);
    const nextTargetKey = idx >= 0 ? (rowKeys[idx + 1] ?? rowKeys[idx - 1] ?? null) : null;

    await this.activeController().dismissCard(messageId);
    await this.updateComplete;

    // Only restore focus if the dismissed card was actually removed from Interactions.
    const currentList = this.renderRoot.querySelector<HTMLElement>('[data-interactions-list]');
    const stillPresent = currentList?.querySelector<HTMLElement>(
      `[data-reply-card="${CSS.escape(messageId)}"]`
    );
    if (stillPresent) return;

    this.restoreFocusInInteractions(nextTargetKey);
  }

  private restoreFocusInInteractions(preferredKey: string | null): boolean {
    if (!this.isConnected) return false;
    const root = this.renderRoot as ShadowRoot;
    let innerActive: Element | null;
    try {
      innerActive = root.activeElement ?? null;
    } catch {
      return false;
    }
    const docActive = typeof document !== 'undefined' ? document.activeElement : null;
    if (innerActive !== null) return true;
    if (docActive !== null && docActive !== document.body && docActive !== this) return true;

    const tryFocus = (candidate: HTMLElement | null | undefined): boolean => {
      if (!candidate) return false;
      candidate.focus();
      try {
        return root.activeElement === candidate;
      } catch {
        return false;
      }
    };

    const listRoot = this.renderRoot.querySelector<HTMLElement>('[data-interactions-list]');
    if (preferredKey && listRoot) {
      const escapedKey = CSS.escape(preferredKey);
      const targetRow = listRoot.querySelector<HTMLElement>(
        `[data-interaction-key="${escapedKey}"]`
      );
      if (
        tryFocus(targetRow?.querySelector<HTMLElement>('.card-actions button:not(:disabled)')) ||
        tryFocus(targetRow?.querySelector<HTMLElement>('[data-interaction-heading]'))
      ) {
        return true;
      }
    }
    if (listRoot) {
      if (
        tryFocus(
          listRoot.querySelector<HTMLElement>(
            '[data-interaction-key] .card-actions button:not(:disabled)'
          )
        ) ||
        tryFocus(
          listRoot.querySelector<HTMLElement>('[data-interaction-key] [data-interaction-heading]')
        )
      ) {
        return true;
      }
    }
    const fallbackSelectors: string[] = [
      '[data-interactions-heading]',
      '[data-voice-feed-heading]',
      '[data-voice-strip-mute]:not(:disabled)',
    ];
    for (const selector of fallbackSelectors) {
      if (tryFocus(this.renderRoot.querySelector<HTMLElement>(selector))) {
        return true;
      }
    }
    return false;
  }

  private captureFocusedCardContext(): {
    kind: 'reply' | 'proactive';
    id: string;
    key: string;
    nextKey: string | null;
  } | null {
    if (!this.isConnected) return null;
    const root = this.renderRoot as ShadowRoot;
    let active: HTMLElement | null;
    try {
      active = (root.activeElement ?? null) as HTMLElement | null;
    } catch {
      return null;
    }
    if (!active) return null;
    const rowEl = active.closest<HTMLElement>('[data-interaction-key]');
    const key = rowEl?.dataset.interactionKey;
    if (!rowEl || !key) return null;
    const listEl = rowEl.closest<HTMLElement>('[data-interactions-list]');
    if (!listEl) return null;
    const rowKeys = Array.from(listEl.querySelectorAll<HTMLElement>('[data-interaction-key]')).map(
      (el) => el.dataset.interactionKey ?? ''
    );
    const idx = rowKeys.indexOf(key);
    const nextKey = idx >= 0 ? (rowKeys[idx + 1] ?? rowKeys[idx - 1] ?? null) : null;
    const replyCardEl = rowEl.querySelector<HTMLElement>('[data-reply-card]');
    if (replyCardEl?.dataset.replyCard) {
      return { kind: 'reply', id: replyCardEl.dataset.replyCard, key, nextKey };
    }
    const updateCardEl = rowEl.querySelector<HTMLElement>('[data-update-card]');
    if (updateCardEl?.dataset.updateCard) {
      return { kind: 'proactive', id: updateCardEl.dataset.updateCard, key, nextKey };
    }
    return null;
  }

  private captureClearFocusControlContext(): {
    control: 'bar' | 'inline';
    focusedMessageId: string;
  } | null {
    if (!this.isConnected || !this.voiceState.focusedMessageId) return null;
    const root = this.renderRoot as ShadowRoot;
    let active: HTMLElement | null;
    try {
      active = (root.activeElement ?? null) as HTMLElement | null;
    } catch {
      return null;
    }
    if (!active) return null;
    if (active.hasAttribute('data-clear-focus-bar')) {
      return { control: 'bar', focusedMessageId: this.voiceState.focusedMessageId };
    }
    if (active.hasAttribute('data-clear-focus')) {
      return { control: 'inline', focusedMessageId: this.voiceState.focusedMessageId };
    }
    return null;
  }

  private restoreFocusFromRemovedClearControl(
    control: 'bar' | 'inline',
    previousMessageId: string
  ): void {
    if (!this.isConnected) return;
    const root = this.renderRoot as ShadowRoot;
    let innerActive: Element | null;
    try {
      innerActive = root.activeElement ?? null;
    } catch {
      return;
    }
    const docActive = typeof document !== 'undefined' ? document.activeElement : null;
    if (innerActive !== null) return;
    if (docActive !== null && docActive !== document.body && docActive !== this) return;

    const escapedId = CSS.escape(previousMessageId);
    const selectors: string[] = [
      ...(control === 'bar' ? ['[data-dismiss-focus-notice]:not(:disabled)'] : []),
      `[data-discuss="${escapedId}"]:not(:disabled)`,
      `[data-reply-card-heading="${escapedId}"]`,
      '[data-interactions-heading]',
      '[data-voice-feed-heading]',
      '[data-voice-strip-mute]:not(:disabled)',
    ];
    for (const selector of selectors) {
      const candidate = this.renderRoot.querySelector<HTMLElement>(selector);
      if (!candidate) continue;
      candidate.focus();
      try {
        if (root.activeElement === candidate) return;
      } catch {
        return;
      }
    }
  }

  private renderCatchupRecap(recap: VoiceCatchupRecap): TemplateResult {
    const isCountOnly = recap.status === 'count_only';
    const isPlaying = recap.status === 'playing';
    const count = recap.messageIds.length;
    const noun = count === 1 ? 'reply' : 'replies';
    const titlePrefix = isCountOnly ? 'Replies waiting' : 'Catch-up summary';
    const title = count > 0 ? `${titlePrefix} · ${count} ${noun}` : titlePrefix;
    const statusLabel = this.renderRecapStatusLabel(recap.status);
    const liveAnnouncement = this.renderRecapLiveAnnouncement(recap.status);
    const scopeLine = this.formatRecapScope(recap);

    return html`
      <section
        class="catchup-recap"
        aria-label=${titlePrefix}
        data-catchup-recap
        data-recap-id=${recap.recapId}
        data-recap-status=${recap.status}
        data-recap-epoch=${recap.epoch ?? ''}
        data-recap-playback-id=${recap.playbackId ?? ''}
        data-recap-generation=${recap.generation ?? ''}
      >
        <div class="catchup-recap-header">
          <h3 class="catchup-recap-title">${title}</h3>
          <span class="recap-status-pill" data-recap-status-pill=${recap.status}>
            ${statusLabel}
          </span>
          <span
            class="sr-only"
            role="status"
            aria-live="polite"
            aria-atomic="true"
            data-recap-live-status
          >
            ${liveAnnouncement}
          </span>
        </div>
        ${recap.text ? html`<p class="catchup-recap-body">${recap.text}</p>` : nothing}
        <p class="catchup-recap-scope" data-catchup-recap-scope>${scopeLine}</p>
        <div class="catchup-recap-actions">
          ${isPlaying
            ? html`
                <button
                  type="button"
                  class="secondary-button"
                  data-recap-stop
                  @click=${(): void => {
                    void this.handleStopRecap();
                  }}
                >
                  Stop
                </button>
              `
            : html`
                <button
                  type="button"
                  class="secondary-button"
                  data-recap-hide
                  @click=${(): void => {
                    void this.handleHideRecap();
                  }}
                >
                  Hide
                </button>
              `}
        </div>
      </section>
    `;
  }

  private renderCardStatusInfo(
    card: ReplyCardMessage,
    isPlayed: boolean,
    isConnected: boolean,
    playState?: VoiceCardPlayState
  ): { label: string; tone: 'neutral' | 'accent' | 'warning' } {
    if (isPlayed) {
      if (playState) {
        switch (playState.phase) {
          case 'preparing':
            return { label: 'Played · Preparing audio…', tone: 'neutral' };
          case 'playing':
            return isConnected
              ? { label: 'Played · Playing', tone: 'accent' }
              : { label: 'Played · Replay interrupted', tone: 'neutral' };
          case 'interrupted':
            return { label: 'Played · Replay interrupted', tone: 'neutral' };
          case 'failed':
          case 'refused_forbidden':
            return { label: 'Played · Audio unavailable', tone: 'neutral' };
          default:
            break;
        }
      }
      return { label: 'Played', tone: 'neutral' };
    }

    if (playState) {
      switch (playState.phase) {
        case 'preparing':
          return { label: 'Pending · Preparing audio…', tone: 'neutral' };
        case 'playing':
          return isConnected
            ? { label: 'Playing', tone: 'accent' }
            : { label: 'Pending · Interrupted', tone: 'warning' };
        case 'disconnected':
          return { label: 'Pending', tone: 'neutral' };
        case 'interrupted':
          return { label: 'Pending · Interrupted', tone: 'warning' };
        case 'failed':
        case 'refused_forbidden':
          return { label: 'Pending · Audio unavailable', tone: 'warning' };
        default:
          break;
      }
    }
    switch (card.playback_state) {
      case 'playing':
        return isConnected
          ? { label: 'Playing', tone: 'accent' }
          : { label: 'Pending · Interrupted', tone: 'warning' };
      case 'interrupted':
        return { label: 'Pending · Interrupted', tone: 'warning' };
      case 'speech_failed':
        return { label: 'Pending · Audio unavailable', tone: 'warning' };
      case 'queued':
        return isConnected
          ? { label: 'Pending · Queued', tone: 'neutral' }
          : { label: 'Pending', tone: 'neutral' };
      case 'pending':
      default:
        if (!isConnected) return { label: 'Pending', tone: 'neutral' };
        if (card.recap_outcome === 'completed') {
          return { label: 'Pending · Summarized', tone: 'neutral' };
        }
        return { label: 'Pending', tone: 'neutral' };
    }
  }

  private captionStatusLabel(
    c: VoiceCaptionEntry,
    isActivePlaying = false,
    isAnswerTurn = false
  ): string {
    if (c.interrupted) return 'Interrupted';
    if (!c.final) return isActivePlaying ? 'Playing' : 'Live';
    if (c.speaker === 'assistant' && isAnswerTurn) {
      // A stream id proves neither completion nor summary content: report what
      // the client actually acknowledged.
      if (!c.playbackId) return 'Caption only';
      if (c.playbackCompleted) return 'Completed';
      return isActivePlaying ? 'Playing' : 'Playback unconfirmed';
    }
    if (c.speaker === 'assistant' && c.outcomeKind) {
      if (!c.playbackId) return 'Written';
      if (c.playbackCompleted) return 'Spoken';
    }
    return 'Final';
  }

  /** True only when this caption's own stream was acknowledged completed and not interrupted. */
  private isCompletedSpoken(c: VoiceCaptionEntry): boolean {
    return !!c.playbackId && c.playbackCompleted === true && !c.interrupted;
  }

  private renderCaptionItem(
    c: VoiceCaptionEntry,
    assistantLabel = 'Assistant',
    isActivePlaying = false,
    isAnswerTurn = false
  ): TemplateResult {
    const statusLabel = this.captionStatusLabel(c, isActivePlaying, isAnswerTurn);
    if (
      assistantLabel === 'Spoken summary' &&
      c.speaker === 'assistant' &&
      !this.isCompletedSpoken(c)
    ) {
      // Only a stream the client acknowledged as completed, without
      // interruption, was spoken.
      assistantLabel = 'Assistant';
    }
    if (c.rendition === 'summary' || c.rendition === 'full') {
      const isSummary = c.rendition === 'summary';
      const spokenSummary = isSummary && this.isCompletedSpoken(c);
      const label = isSummary
        ? spokenSummary
          ? 'Spoken summary'
          : 'Summary caption'
        : 'Full reply caption';
      return html`
        <li
          class="caption-item ${isSummary ? 'caption-item--summary' : 'caption-item--full'}"
          data-caption-span=${c.spanId}
          data-caption-rendition=${c.rendition}
          data-caption-attempt=${c.attemptId ?? ''}
          ?data-spoken-summary=${spokenSummary}
        >
          <div class="item-meta">
            <span
              class="caption-rendition-badge ${isSummary ? '' : 'caption-rendition-badge--full'}"
              data-caption-rendition-label=${c.rendition}
              >${label}</span
            >
            <span data-caption-status=${c.spanId}>${statusLabel}</span>
          </div>
          <p class="item-body" data-caption-text=${c.spanId}>${c.text}</p>
        </li>
      `;
    }
    const isSpokenSummary = c.speaker === 'assistant' && assistantLabel === 'Spoken summary';
    return html`
      <li
        class="caption-item"
        data-caption-span=${c.spanId}
        data-caption-status=${statusLabel.toLowerCase()}
        data-outcome-kind=${c.outcomeKind ?? ''}
        ?data-highlighted=${this.highlightedSpanId === c.spanId}
        ?data-spoken-summary=${isSpokenSummary}
      >
        <div class="item-meta">
          <strong>${c.speaker === 'user' ? 'You' : assistantLabel}</strong>
          <span>${statusLabel}</span>
        </div>
        <p class="item-body">${c.text}</p>
      </li>
    `;
  }

  private selectVisibleReplyCaptions(
    captions: readonly VoiceCaptionEntry[],
    card: ReplyCardMessage,
    playState: VoiceCardPlayState | undefined
  ): readonly VoiceCaptionEntry[] {
    if (captions.length === 0) {
      return captions;
    }
    const renditionCaptions = captions.filter((c) => c.rendition !== undefined);
    if (renditionCaptions.length === 0) {
      return captions;
    }

    if (playState?.phase === 'preparing' || playState?.phase === 'playing') {
      if (playState.attemptId) {
        const forAttempt = renditionCaptions.filter((c) => c.attemptId === playState.attemptId);
        if (forAttempt.length > 0) {
          return [forAttempt[forAttempt.length - 1]];
        }
        // While preparing a switched rendition whose caption has not arrived yet,
        // avoid showing the other rendition's caption as if it belonged to this attempt.
        if (playState.phase === 'preparing') {
          const sameRendition = playState.rendition
            ? renditionCaptions.filter((c) => c.rendition === playState.rendition)
            : [];
          return sameRendition.length > 0 ? [sameRendition[sameRendition.length - 1]] : [];
        }
      }
      const target = playState.rendition ?? card.active_rendition;
      if (target) {
        const matching = renditionCaptions.filter((c) => c.rendition === target);
        return matching.length > 0 ? [matching[matching.length - 1]] : [];
      }
    }

    const preferredRendition =
      playState?.rendition ??
      card.active_rendition ??
      renditionCaptions[renditionCaptions.length - 1].rendition;
    const preferred = renditionCaptions.filter((c) => c.rendition === preferredRendition);
    if (preferred.length > 0) {
      return [preferred[preferred.length - 1]];
    }
    // If the preferred rendition failed (and its caption was excluded), keep any
    // previously heard spoken summary visible beside the written reply.
    const fallbackSummary = renditionCaptions.filter((c) => c.rendition === 'summary');
    if (fallbackSummary.length > 0) {
      return [fallbackSummary[fallbackSummary.length - 1]];
    }
    return [renditionCaptions[renditionCaptions.length - 1]];
  }

  private getCardPlayPhase(messageId: string): string | undefined {
    const playStates = (
      this.voiceState as { cardPlayStates?: Readonly<Record<string, { phase?: string }>> }
    ).cardPlayStates;
    return playStates?.[messageId]?.phase;
  }

  private isCardBlockedForRemainderNotice(messageId: string): boolean {
    const phase = this.getCardPlayPhase(messageId);
    return (
      phase === 'preparing' ||
      phase === 'playing' ||
      phase === 'refused_forbidden' ||
      phase === 'refused_unavailable' ||
      phase === 'disconnected'
    );
  }

  private isCardPlayableForCatchupNotice(messageId: string): boolean {
    const card = this.voiceState.replyCards.find((c) => c.message_id === messageId);
    if (!card || card.playback_state === 'completed') {
      return false;
    }
    const phase = this.getCardPlayPhase(messageId);
    return (
      phase !== 'refused_forbidden' && phase !== 'refused_unavailable' && phase !== 'disconnected'
    );
  }

  private readonly handleListenHere = async (): Promise<void> => {
    this.activeProactiveStore().claimListenHere(false);
    this.activeController().claimPlaybackHere();
    await this.updateComplete;
    const pill = this.renderRoot.querySelector<HTMLElement>('[data-playback-pill]');
    pill?.focus();
  };

  private renderContinuityIntents(): TemplateResult | typeof nothing {
    const intents = this.voiceState.unresolvedIntents ?? [];
    if (intents.length === 0) return nothing;
    const continuityActive =
      this.voiceState.continuityGranted && !this.voiceState.continuityDegraded;
    return html`
      <ul
        class="continuity-intent-list"
        aria-label="Pending message delivery checks"
        data-continuity-intent-list
      >
        ${intents.map((intent: UnresolvedIntentSummary) => {
          const isUnconfirmed = intent.stage === 'unconfirmed';
          const timeLabel = intent.created_at ? formatInstant(intent.created_at, 'time') : '';
          const bodyText = isUnconfirmed
            ? CONTINUITY_UNCONFIRMED_COPY
            : continuityActive
              ? CONTINUITY_CHECKING_COPY
              : 'Delivery unconfirmed. It may or may not have been sent.';
          return html`
            <li
              class="continuity-intent-card"
              data-continuity-intent=${intent.request_id}
              data-intent-stage=${intent.stage}
              role=${isUnconfirmed ? 'alert' : 'status'}
              aria-live=${isUnconfirmed ? 'assertive' : 'polite'}
            >
              <div class="item-meta">
                <span class="meta-left">
                  ${!isUnconfirmed && continuityActive
                    ? html`<span class="continuity-checking-indicator" aria-hidden="true"></span>`
                    : html`<sl-icon name="exclamation-triangle" aria-hidden="true"></sl-icon>`}
                  <span
                    class="outcome-badge"
                    data-outcome=${isUnconfirmed ? 'unknown' : 'checking'}
                  >
                    ${isUnconfirmed ? 'UNCONFIRMED' : 'Checking delivery'}
                  </span>
                  ${intent.target_agent_slug
                    ? html`<strong>${intent.target_agent_slug}</strong>`
                    : nothing}
                  ${intent.target_project_slug
                    ? html`<span>${intent.target_project_slug}</span>`
                    : nothing}
                </span>
                ${timeLabel ? html`<span>${timeLabel}</span>` : nothing}
              </div>
              <p class="item-body">${bodyText}</p>
            </li>
          `;
        })}
      </ul>
    `;
  }
  private renderSourceRefLink(
    liveMessageId: string | undefined,
    sourceRef: AuthorizedSourceRef | undefined,
    rowHeadingKey: string
  ): TemplateResult | typeof nothing {
    if (!liveMessageId || !sourceRef || this.clearedSourceRefIds.has(liveMessageId)) {
      return nothing;
    }
    const metaParts = [sourceRef.conversationName, sourceRef.senderName].filter(Boolean);
    const metaLabel = metaParts.join(' · ');
    return html`
      <p class="source-ref-row" data-source-ref-row=${liveMessageId}>
        <a
          class="card-link source-ref-link"
          href=${sourceRef.permalink}
          data-source-ref-link=${liveMessageId}
          @click=${(e: MouseEvent): void =>
            this.handleSourceRefLinkClick(
              e,
              liveMessageId,
              sourceRef.permalink,
              `[data-source-ref-link="${CSS.escape(liveMessageId)}"]`,
              `[data-interaction-heading="${CSS.escape(rowHeadingKey)}"]`
            )}
          >In reply to</a
        >${metaLabel
          ? html`<span class="source-ref-meta" data-source-ref-meta=${liveMessageId}>
              · ${metaLabel}</span
            >`
          : nothing}
      </p>
    `;
  }

  private renderReplyCardBody(
    entry: VoiceFeedReplyEntry,
    standalone: boolean,
    section: 'pending' | 'played' = 'pending',
    coalescedUpdate?: VoiceProactiveUpdate,
    isUnread = false,
    sourceRef?: AuthorizedSourceRef
  ): TemplateResult {
    const { card, captions, linkedQuestion, historyOnly } = entry;
    const isPlayed = section === 'played';
    const safeLink = this.isSafeInAppLink(card.link) ? card.link : null;
    const isConnected = this.voiceState.connectionState === 'connected';
    const playState = this.voiceState.cardPlayStates[card.message_id];
    const isReplayOffered =
      !isPlayed &&
      (card.replay_offered === true ||
        (this.voiceState.replayOfferedReplyIds ?? []).includes(card.message_id));
    const statusInfo =
      isReplayOffered &&
      playState?.phase !== 'preparing' &&
      playState?.phase !== 'playing' &&
      card.playback_state !== 'playing'
        ? { label: 'Pending · Interrupted', tone: 'warning' as const }
        : this.renderCardStatusInfo(card, isPlayed, isConnected, playState);
    const isDismissing = this.voiceState.dismissingMessageIds.includes(card.message_id);
    const dismissError = this.voiceState.cardDismissErrors[card.message_id];
    const isPlayingNow =
      (playState?.phase === 'playing' || (!isPlayed && card.playback_state === 'playing')) &&
      isConnected;
    const showSummarizedBadge = !isPlayed && card.recap_outcome === 'completed';
    const remainderNotice =
      isConnected && !isPlayed && !this.isCardBlockedForRemainderNotice(card.message_id)
        ? this.voiceState.remainderNotices[card.message_id]
        : undefined;
    const isPreparing = playState?.phase === 'preparing';
    const isPlayingCard = playState?.phase === 'playing' || card.playback_state === 'playing';
    const isHardDisabled =
      !isConnected ||
      playState?.phase === 'refused_forbidden' ||
      playState?.phase === 'refused_unavailable';
    const isRetryPhase =
      playState?.phase === 'failed' ||
      playState?.phase === 'refused_capture' ||
      playState?.phase === 'refused_away';
    const senderLabel = card.sender.trim() || 'agent';
    const hasSummaryRendition = Boolean(card.has_summary);
    const isPreparingSummary =
      isPreparing && (playState?.rendition === 'summary' || playState?.rendition === null);
    const isPreparingFull = isPreparing && playState?.rendition === 'full';
    const isRetrySummary = isRetryPhase && playState?.rendition === 'summary';
    const isRetryFull = isRetryPhase && playState?.rendition === 'full';
    const playButtonLabel = isPreparing
      ? 'Preparing…'
      : isRetryPhase
        ? 'Try again'
        : isReplayOffered
          ? 'Play again'
          : 'Play';
    const playSummaryLabel = isPreparingSummary
      ? 'Preparing…'
      : isRetrySummary
        ? 'Try again'
        : 'Play summary';
    const readFullLabel = isPreparingFull
      ? 'Preparing…'
      : isRetryFull
        ? 'Try again'
        : 'Read full reply';
    const selectedCaptions = this.selectVisibleReplyCaptions(captions, card, playState);
    const statusId = `reply-play-status-${card.message_id}`;
    const hasInlineStatus =
      isPreparing ||
      Boolean(playState?.message) ||
      Boolean(dismissError) ||
      (!isPlayed && card.playback_state === 'speech_failed');
    const linkedTime = linkedQuestion?.dispatchedAt
      ? formatInstant(linkedQuestion.dispatchedAt, 'time')
      : '';
    const isCardPlaying = Boolean(
      this.voiceState.playbackActive &&
      this.voiceState.activeReplyPlaybackMessageIds?.includes(card.message_id)
    );
    const isFullReadTarget = this.voiceState.feedItems.some((item) => {
      if (item.kind !== 'standalone_turn' || !item.answer) return false;
      const mode = classifyStandaloneTurnRead(
        item,
        this.voiceState.replyCards,
        this.voiceState.playbackActive
      );
      return mode.kind === 'full_read_in_feed' && mode.cardMessageId === card.message_id;
    });
    const isExplicitSummary =
      selectedCaptions.length > 0 && selectedCaptions.every((c) => c.rendition === 'summary');
    const captionPres = isExplicitSummary
      ? { useSourceAsTranscript: false, visibleCaptions: selectedCaptions }
      : classifyReplyCardCaptions(card.summary, selectedCaptions, isCardPlaying, {
          sender: card.sender,
          project: card.project,
        });
    const useSourceAsTranscript = captionPres.useSourceAsTranscript || isFullReadTarget;
    const isHighlightedOriginal = this.highlightedOriginalCardId === card.message_id;
    const eventTimeLabel =
      entry.createdAt || entry.firstCompletedAt
        ? formatInstant(entry.createdAt ?? entry.firstCompletedAt ?? '', 'time')
        : '';
    const materiallyDifferentCaptions = captionPres.visibleCaptions.filter(
      (c) => c.rendition === 'summary' || isSpokenTextMateriallyDifferent(card.summary, c.text)
    );
    return html`
      <div
        class="reply-card"
        data-reply-card=${card.message_id}
        data-reply-section=${section}
        data-playback-state=${card.playback_state}
        data-play-phase=${playState?.phase ?? 'idle'}
        ?data-replay-offered=${isReplayOffered}
        ?data-has-summary=${hasSummaryRendition}
        ?data-standalone-reply=${standalone}
        ?data-history-readonly=${Boolean(historyOnly)}
        ?data-original-highlighted=${isHighlightedOriginal}
        ?data-source-transcript-active=${useSourceAsTranscript}
        @keydown=${(e: KeyboardEvent): void => {
          if (isHighlightedOriginal && e.key === 'Escape') {
            e.preventDefault();
            void this.clearHighlightedOriginal();
          }
        }}
      >
        <div class="item-meta">
          <span class="meta-left">
            <strong
              tabindex="-1"
              data-interaction-heading=${`msg:${card.message_id}`}
              data-reply-card-heading=${card.message_id}
              >${card.sender}</strong
            >
            ${card.project ? html`<span>· ${card.project}</span>` : nothing}
            ${isHighlightedOriginal
              ? html`<span class="original-marker" data-original-marker>Original</span>`
              : nothing}
            ${useSourceAsTranscript
              ? html`<span class="transcript-badge" data-playback-transcript="source">
                  Original transcript
                </span>`
              : nothing}
            ${showSummarizedBadge
              ? html`<span class="recap-badge" data-recap-badge="summarized">Summarized</span>`
              : nothing}
          </span>
          ${eventTimeLabel
            ? html`<time class="interaction-time" data-interaction-time=${card.message_id}
                >${eventTimeLabel}</time
              >`
            : nothing}
        </div>
        ${linkedQuestion
          ? html`
              <p
                class="linked-question"
                data-linked-question=${linkedQuestion.messageId ?? ''}
                data-dispatch-message-id=${linkedQuestion.messageId ?? nothing}
              >
                Linked question · Sent to
                ${linkedQuestion.recipient}${linkedQuestion.project
                  ? ` (${linkedQuestion.project})`
                  : ''}${linkedTime ? ` · ${linkedTime}` : ''}
              </p>
            `
          : nothing}
        ${this.renderSourceRefLink(card.message_id, sourceRef, `msg:${card.message_id}`)}
        <p
          class="item-body"
          data-reply-body=${card.message_id}
          data-reply-original-body=${card.message_id}
          .textContent=${card.summary}
        ></p>
        ${isPreparing
          ? html`
              <span
                id=${statusId}
                class="sr-only"
                data-reply-play-status=${card.message_id}
                data-play-phase="preparing"
                data-play-attempt-seq=${playState.attemptSeq}
                >${playState.message}</span
              >
            `
          : playState?.message
            ? html`
                <div
                  id=${statusId}
                  class="scoped-warning"
                  role="status"
                  data-reply-play-status=${card.message_id}
                  data-play-phase=${playState.phase}
                  data-play-attempt-seq=${playState.attemptSeq}
                  ?data-reply-speech-failed=${card.playback_state === 'speech_failed' ||
                  playState.phase === 'failed'}
                >
                  ${playState.message}
                </div>
              `
            : !isPlayed && card.playback_state === 'speech_failed'
              ? html`
                  <div
                    id=${statusId}
                    class="scoped-warning"
                    role="status"
                    data-reply-play-status=${card.message_id}
                    data-play-phase="idle"
                    data-reply-speech-failed=${card.message_id}
                  >
                    Unable to play audio for this reply. Text summary is preserved above.
                  </div>
                `
              : nothing}
        ${dismissError
          ? html`
              <div class="scoped-warning" role="status" data-reply-dismiss-error=${card.message_id}>
                ${dismissError}
              </div>
            `
          : nothing}
        ${materiallyDifferentCaptions.length > 0
          ? html`
              <details class="spoken-disclosure" data-spoken-disclosure=${card.message_id}>
                <summary>Spoken text</summary>
                <ul class="caption-list" aria-label="Reply captions">
                  ${materiallyDifferentCaptions.map((c) =>
                    this.renderCaptionItem(c, 'Spoken summary', isPlayingCard)
                  )}
                </ul>
              </details>
            `
          : nothing}
        ${remainderNotice
          ? html`
              <div
                class="offer-status offer-status--remainder"
                role="status"
                aria-live="polite"
                aria-atomic="true"
                data-offer-kind="remainder_offer"
                data-offer-message-id=${card.message_id}
                data-offer-audio-suppressed=${remainderNotice.audioSuppressed ? 'true' : 'false'}
              >
                ${remainderNotice.text}
              </div>
            `
          : nothing}
        <div class="interaction-footer">
          <span class="interaction-status-group">
            <span
              class="reply-status-label"
              data-reply-status=${card.message_id}
              data-interaction-status=${`msg:${card.message_id}`}
              data-status-tone=${section === 'pending' && statusInfo.label === 'Played'
                ? 'info'
                : statusInfo.tone}
              >${section === 'pending' && statusInfo.label === 'Played'
                ? 'Pending'
                : statusInfo.label}</span
            >
            ${isUnread && coalescedUpdate
              ? html`<span class="unread-badge" data-interaction-unread=${coalescedUpdate.id}
                  >Unread</span
                >`
              : nothing}
            ${historyOnly
              ? html`<span
                  class="playback-unavailable-note"
                  data-playback-unavailable=${card.message_id}
                  >Audio replay unavailable for archived history</span
                >`
              : nothing}
          </span>
        </div>
        <div class="card-actions">
          ${!isPlayingNow && !historyOnly
            ? hasSummaryRendition
              ? html`
                  <button
                    type="button"
                    class="secondary-button reply-list-btn"
                    data-reply-play-button=${card.message_id}
                    data-reply-play-summary-button=${card.message_id}
                    data-play-phase=${isPreparingSummary
                      ? 'preparing'
                      : (playState?.phase ?? 'idle')}
                    aria-label=${isPreparingSummary
                      ? `Preparing summary from ${senderLabel}`
                      : isRetrySummary
                        ? `Try playing summary from ${senderLabel} again`
                        : `Play summary from ${senderLabel}`}
                    aria-disabled=${isPreparingSummary || isHardDisabled ? 'true' : 'false'}
                    aria-busy=${isPreparingSummary ? 'true' : 'false'}
                    aria-describedby=${hasInlineStatus ? statusId : nothing}
                    ?disabled=${isHardDisabled}
                    @click=${(): void => {
                      if (!isPreparingSummary && !isHardDisabled) {
                        this.activeController().selectCard(card.message_id, 'summary');
                      }
                    }}
                  >
                    ${playSummaryLabel}
                  </button>
                  <button
                    type="button"
                    class="secondary-button reply-list-btn"
                    data-reply-read-full-button=${card.message_id}
                    data-play-phase=${isPreparingFull ? 'preparing' : (playState?.phase ?? 'idle')}
                    aria-label=${isPreparingFull
                      ? `Preparing full reply from ${senderLabel}`
                      : isRetryFull
                        ? `Try reading full reply from ${senderLabel} again`
                        : `Read full reply from ${senderLabel}`}
                    aria-disabled=${isPreparingFull || isHardDisabled ? 'true' : 'false'}
                    aria-busy=${isPreparingFull ? 'true' : 'false'}
                    aria-describedby=${hasInlineStatus ? statusId : nothing}
                    ?disabled=${isHardDisabled}
                    @click=${(): void => {
                      if (!isPreparingFull && !isHardDisabled) {
                        this.activeController().selectCard(card.message_id, 'full');
                      }
                    }}
                  >
                    ${readFullLabel}
                  </button>
                `
              : html`
                  <button
                    type="button"
                    class="secondary-button reply-list-btn"
                    data-reply-play-button=${card.message_id}
                    data-play-phase=${playState?.phase ?? 'idle'}
                    aria-label=${isPreparing
                      ? `Preparing reply from ${senderLabel}`
                      : isRetryPhase
                        ? `Try playing reply from ${senderLabel} again`
                        : `${playButtonLabel} reply from ${senderLabel}`}
                    aria-disabled=${isPreparing || isHardDisabled ? 'true' : 'false'}
                    aria-busy=${isPreparing ? 'true' : 'false'}
                    aria-describedby=${hasInlineStatus ? statusId : nothing}
                    ?disabled=${isHardDisabled}
                    @click=${(): void => {
                      if (!isPreparing && !isHardDisabled) {
                        this.activeController().selectCard(card.message_id);
                      }
                    }}
                  >
                    ${playButtonLabel}
                  </button>
                `
            : nothing}
          ${isCardPlaying
            ? html`
                <button
                  type="button"
                  class="secondary-button reply-list-btn"
                  data-reply-stop-button=${card.message_id}
                  @click=${(): void => {
                    void this.handleStopReplyCard(card.message_id);
                  }}
                >
                  Stop playback
                </button>
              `
            : nothing}
          ${(() => {
            const genericThreadHref = safeLink
              ? safeLink
              : coalescedUpdate
                ? buildUpdateThreadHref(coalescedUpdate, '/voice')
                : null;
            return html`
              ${coalescedUpdate?.decision_id
                ? html`<a
                    class="card-link"
                    href=${buildUpdateDecisionHref(coalescedUpdate, '/voice')}
                    data-review-decision=${coalescedUpdate.id}
                    >Review decision</a
                  >`
                : nothing}
              ${!isPlayed ||
              this.voiceState.recallFocusGranted ||
              Boolean(coalescedUpdate) ||
              Boolean(genericThreadHref) ||
              Boolean(validInteractionRef(replyInteractionRef(card)))
                ? html`
                    <details
                      class="voice-menu-disclosure"
                      data-row-more=${card.message_id}
                      @keydown=${this.handleMenuDisclosureKeyDown}
                    >
                      <summary
                        class="secondary-button reply-list-btn"
                        data-row-more-toggle=${card.message_id}
                      >
                        More
                      </summary>
                      <div class="row-more-panel" data-row-more-menu=${card.message_id}>
                        ${genericThreadHref
                          ? html`<a
                              class="card-link"
                              href=${genericThreadHref}
                              data-open-thread=${coalescedUpdate?.id ?? card.message_id}
                              @click=${(e: MouseEvent): void =>
                                this.handleSourceChatLinkClick(
                                  e,
                                  genericThreadHref,
                                  `[data-open-thread="${CSS.escape(
                                    coalescedUpdate?.id ?? card.message_id
                                  )}"]`
                                )}
                              >Open conversation</a
                            >`
                          : nothing}
                        ${this.renderDiscussButton(card.message_id)}
                        ${!isPlayed
                          ? html`
                              <button
                                type="button"
                                class="secondary-button reply-list-btn"
                                data-reply-dismiss-button=${card.message_id}
                                aria-label=${`Dismiss reply from ${senderLabel}`}
                                aria-busy=${isDismissing ? 'true' : 'false'}
                                ?disabled=${isDismissing}
                                @click=${(): void => {
                                  void this.handleDismissCard(card.message_id);
                                }}
                              >
                                ${isDismissing ? 'Dismissing…' : 'Dismiss'}
                              </button>
                            `
                          : nothing}
                        ${coalescedUpdate
                          ? this.renderCoalescedUpdateControls(coalescedUpdate)
                          : nothing}
                        ${this.renderInteractionDiag(replyInteractionRef(card))}
                      </div>
                    </details>
                  `
                : nothing}
            `;
          })()}
        </div>
      </div>
    `;
  }

  private renderCoalescedUpdateControls(update: VoiceProactiveUpdate): TemplateResult {
    const stale = Boolean(this.proactiveStaleError);
    const busy = this.proactiveActionBusyId === update.id;
    const actionable = this.isProactiveActionable(update);
    const disableFresh = stale || busy || !actionable;
    const laterOpen = this.proactiveOpenLaterMenuId === update.id;
    const muteCopy = formatMuteSourceCopy(update.sender_agent_slug, update.project_slug);
    const senderTarget = update.sender_agent_slug?.trim() || 'this agent';
    const scopeHintId = `coalesced-mute-scope-${update.id}`;

    return html`
      ${actionable
        ? html`
            <span
              class="later-wrapper"
              @keydown=${(e: KeyboardEvent): void => this.handleProactiveLaterKeyDown(e, update.id)}
            >
              <button
                type="button"
                class="secondary-button reply-list-btn"
                data-later-trigger=${update.id}
                aria-expanded=${laterOpen ? 'true' : 'false'}
                ?disabled=${disableFresh}
                @click=${(): void => {
                  this.proactiveOpenLaterMenuId = laterOpen ? null : update.id;
                }}
              >
                Later
              </button>
              ${laterOpen
                ? html`
                    <span class="later-menu" role="group" aria-label="Snooze options">
                      <button
                        type="button"
                        class="secondary-button reply-list-btn"
                        data-later-1h=${update.id}
                        ?disabled=${disableFresh}
                        @click=${(): void =>
                          void this.runProactiveCardAction(update, 'later', '1h')}
                      >
                        1 hour
                      </button>
                      <button
                        type="button"
                        class="secondary-button reply-list-btn"
                        data-later-next-session=${update.id}
                        ?disabled=${disableFresh}
                        @click=${(): void =>
                          void this.runProactiveCardAction(update, 'later', 'next_session')}
                      >
                        Next session
                      </button>
                    </span>
                  `
                : nothing}
            </span>
          `
        : nothing}
      <button
        type="button"
        class="secondary-button reply-list-btn"
        data-action-mute-source=${update.id}
        aria-label=${muteCopy.buttonAriaLabel}
        aria-describedby=${scopeHintId}
        title=${muteCopy.buttonAriaLabel}
        ?disabled=${stale || busy}
        @click=${(): void => void this.runProactiveCardAction(update, 'mute_source')}
      >
        Mute ${senderTarget} (all devices)
      </button>
      <p class="card-action-scope" id=${scopeHintId} data-card-action-scope=${update.id}>
        Mutes future messages from ${senderTarget} on all your devices (separate from “Mute this
        device” above).
      </p>
    `;
  }

  /**
   * Diagnostics row for one Live activity item: short suffix plus a plain button
   * that copies the item's own complete reference. Renders nothing when the Hub
   * sent no (valid) reference, e.g. a legacy session without diag_v1.
   */
  private renderInteractionDiag(rawRef: string | undefined): TemplateResult | typeof nothing {
    const ref = validInteractionRef(rawRef);
    if (!ref) return nothing;
    const copied = this.copiedInteractionRef === ref;
    const failed = this.failedInteractionRef === ref;
    return html`
      <div class="interaction-diag" data-interaction-diag>
        <span>Diagnostics</span>
        <code data-interaction-suffix title="Interaction ID ending"
          >…${interactionRefSuffix(ref)}</code
        >
        <button
          type="button"
          class="secondary-button"
          data-copy-interaction-id=${ref}
          @click=${(): void => {
            void this.handleCopyInteractionId(ref);
          }}
        >
          ${copied ? 'Copied' : 'Copy interaction ID'}
        </button>
        ${failed ? html`<span data-copy-interaction-failed>Couldn’t copy ID</span>` : nothing}
      </div>
    `;
  }

  private async handleCopyInteractionId(ref: string): Promise<void> {
    const clipboard =
      typeof navigator !== 'undefined' && navigator.clipboard ? navigator.clipboard : null;
    try {
      if (!clipboard || typeof clipboard.writeText !== 'function') throw new Error('no clipboard');
      await clipboard.writeText(ref);
    } catch {
      // A failed retry must not keep showing the earlier "Copied" state.
      this.copiedInteractionRef = null;
      this.failedInteractionRef = ref;
      this.diagLiveText = 'Couldn’t copy ID. Clipboard unavailable.';
      return;
    }
    this.failedInteractionRef = null;
    this.copiedInteractionRef = ref;
    this.diagLiveText = 'Interaction ID copied.';
    setTimeout(() => {
      if (this.copiedInteractionRef === ref) this.copiedInteractionRef = null;
    }, 2000);
  }

  private renderDiscussButton(messageId: string): TemplateResult | typeof nothing {
    if (!this.voiceState.recallFocusGranted) return nothing;
    const focused = this.voiceState.focusedMessageId === messageId;
    return html`
      <button
        type="button"
        class="secondary-button"
        aria-pressed=${focused ? 'true' : 'false'}
        data-discuss=${messageId}
        @click=${(): void => {
          const ctrl = this.activeController();
          if (focused) ctrl.clearFocus();
          else ctrl.focusCard(messageId);
        }}
      >
        Use for follow-up
      </button>
      ${focused
        ? html`<span class="focus-chip" data-in-focus>Using this reply</span>
            <button
              type="button"
              class="secondary-button"
              data-clear-focus
              @click=${(): void => this.activeController().clearFocus()}
            >
              Clear
            </button>`
        : nothing}
    `;
  }

  private inboxCardRequested = false;

  /** Lazy-loads <scion-voice-inbox-card>; the element upgrades in place when ready. */
  private ensureInboxCardLoaded(): void {
    if (this.inboxCardRequested) return;
    this.inboxCardRequested = true;
    void import('../shared/voice-inbox-card.js').catch(() => {
      this.inboxCardRequested = false;
    });
  }

  private renderDispatchGroup(item: VoiceDispatchGroupItem): TemplateResult {
    const timeLabel = item.dispatchedAt ? formatInstant(item.dispatchedAt, 'time') : '';
    const outcomeBadgeLabel =
      item.outcome === 'unknown' ? 'Delivery unconfirmed' : item.outcome.toUpperCase();
    return html`
      <li
        class="feed-group"
        tabindex="-1"
        data-feed-item="dispatch"
        data-dispatch-id=${item.id}
        data-dispatch-message-id=${item.messageId ?? ''}
        data-receipt-outcome=${item.outcome}
      >
        <div class="dispatch-header">
          <div class="item-meta">
            <span class="meta-left">
              <span class="outcome-badge" data-outcome=${item.outcome}> ${outcomeBadgeLabel} </span>
              ${item.recipient ? html`<strong>${item.recipient}</strong>` : nothing}
              ${item.project ? html`<span>${item.project}</span>` : nothing}
            </span>
            ${timeLabel ? html`<span>${timeLabel}</span>` : nothing}
          </div>
          <p class="item-body">
            ${item.outcome === 'accepted'
              ? html`Sent to <strong>${item.recipient ?? 'agent'}</strong>`
              : item.outcome === 'ambiguous'
                ? html`Multiple candidates:
                  ${(item.candidates ?? [])
                    .map((c) => c.display_name || `${c.agent_id} (${c.project})`)
                    .join(', ')}`
                : item.outcome === 'unknown'
                  ? item.reason ||
                    (this.voiceState.continuityGranted && !this.voiceState.continuityDegraded
                      ? CONTINUITY_UNCONFIRMED_COPY
                      : 'Delivery unconfirmed. It may or may not have been sent.')
                  : item.reason || `Dispatch ${item.outcome}`}
          </p>
        </div>
        ${this.renderInteractionDiag(item.interactionRef)}
        ${item.warning
          ? html`
              <div
                class="scoped-warning"
                role="status"
                data-receipt-warning=${item.warning.requestId}
              >
                ${item.warning.message}
              </div>
            `
          : nothing}
        ${item.captions.length > 0
          ? html`
              <ul class="caption-list" aria-label="Receipt captions">
                ${item.captions.map((c) => this.renderCaptionItem(c))}
              </ul>
            `
          : nothing}
        ${item.replies.length > 0
          ? html`
              <ul class="reply-sublist" aria-label="Correlated replies">
                ${item.replies.map(
                  (entry) => html`<li>${this.renderReplyCardBody(entry, false)}</li>`
                )}
              </ul>
            `
          : nothing}
      </li>
    `;
  }

  private renderStandaloneReply(item: VoiceStandaloneReplyItem): TemplateResult {
    return html`
      <li class="feed-standalone" data-feed-item="standalone-reply">
        ${this.renderReplyCardBody(item.reply, true)}
      </li>
    `;
  }

  private renderMemoryUsedBlock(entries: readonly VoiceFeedMemoryUsedEntry[]): TemplateResult {
    return html`
      <div class="memory-used-block" data-used-memory-block>
        ${entries.map((entry) =>
          entry.invalidated
            ? html`
                <span
                  class="memory-chip invalidated"
                  data-used-memory-chip=${entry.ref.entry_id}
                  data-used-memory-invalidated="true"
                >
                  Memory no longer available
                </span>
              `
            : html`
                <a
                  class="memory-chip"
                  data-used-memory-chip=${entry.ref.entry_id}
                  href=${`/profile/voice?tab=memory&entry=${encodeURIComponent(entry.ref.entry_id)}`}
                  aria-label=${`Used memory: ${entry.ref.key} means ${entry.ref.value}. Edit in Profile.`}
                >
                  Used memory · ${entry.ref.display_label}
                </a>
              `
        )}
      </div>
    `;
  }

  private renderMemoryProposalCard(view: VoiceMemoryProposalView): TemplateResult {
    const p = view.proposal;
    const scopeLabel =
      view.selectedScope === 'project' ? `Project · ${p.project_label || 'Project'}` : 'Global';
    const canSwitchScope =
      Boolean(p.project_id) && (view.status === 'pending' || view.status === 'error');
    const selectedReplaceId = this.replaceSelections[p.proposal_id] ?? '';

    return html`
      <div
        class="memory-proposal-card"
        data-memory-proposal=${p.proposal_id}
        data-proposal-status=${view.status}
      >
        <p class="memory-proposal-title">Remember ‘${p.key}’ as ${p.value}?</p>

        ${view.status === 'saved'
          ? html`
              <p class="item-body" data-proposal-saved>
                Saved · ${p.key} → ${p.value} (${scopeLabel})
              </p>
              <div class="card-actions">
                <a
                  class="card-link"
                  data-proposal-edit-link
                  href=${view.savedEntryId
                    ? `/profile/voice?tab=memory&entry=${encodeURIComponent(view.savedEntryId)}`
                    : '/profile/voice?tab=memory'}
                >
                  Edit in Profile
                </a>
              </div>
            `
          : view.status === 'canceled'
            ? html`<p class="empty-note" data-proposal-canceled>Not saved — canceled.</p>`
            : view.status === 'expired'
              ? html`
                  <div class="error-banner" role="alert" data-proposal-expired>
                    ${view.statusMessage || 'This preview expired. Ask Voice to remember it again.'}
                  </div>
                `
              : view.status === 'paused'
                ? html`
                    <div class="notice-banner" role="status" data-proposal-paused>
                      ${view.statusMessage ||
                      'Memory is paused. Resume it in Profile → Voice → Memory to save new memories.'}
                    </div>
                  `
                : html`
                    <div class="memory-proposal-meta">
                      <span data-proposal-scope>Scope: ${scopeLabel}</span>
                      ${canSwitchScope
                        ? html`
                            <button
                              type="button"
                              class="memory-btn"
                              data-proposal-scope-switch
                              @click=${(): void => {
                                this.activeController().setMemoryProposalScope(
                                  p.proposal_id,
                                  view.selectedScope === 'project' ? 'global' : 'project'
                                );
                              }}
                            >
                              ${view.selectedScope === 'project'
                                ? 'Change to: Global'
                                : `Change to: Project · ${p.project_label || 'Project'}`}
                            </button>
                          `
                        : nothing}
                      <span>Source: Voice confirmation · Not saved yet</span>
                    </div>

                    ${view.statusMessage
                      ? html`<div class="error-banner" role="alert">${view.statusMessage}</div>`
                      : nothing}
                    ${view.limitCandidates && view.limitCandidates.length > 0
                      ? html`
                          <div data-proposal-limit-replace>
                            <ul class="replace-radio-list">
                              ${view.limitCandidates.map(
                                (c) => html`
                                  <li>
                                    <label class="replace-radio-option">
                                      <input
                                        type="radio"
                                        name=${`replace-${p.proposal_id}`}
                                        .value=${c.id}
                                        .checked=${selectedReplaceId === c.id}
                                        @change=${(): void => {
                                          this.replaceSelections = {
                                            ...this.replaceSelections,
                                            [p.proposal_id]: c.id,
                                          };
                                        }}
                                      />
                                      <span>
                                        <strong>${c.key} → ${c.value}</strong>
                                        ${c.pinned ? html` <span>(Pinned)</span>` : nothing}
                                      </span>
                                    </label>
                                  </li>
                                `
                              )}
                            </ul>
                            <div class="card-actions">
                              <button
                                type="button"
                                class="memory-btn"
                                data-proposal-cancel
                                @click=${(): void =>
                                  this.activeController().cancelMemoryProposal(p.proposal_id)}
                              >
                                Cancel
                              </button>
                              <button
                                type="button"
                                class="memory-btn primary"
                                data-proposal-replace-confirm
                                ?disabled=${!selectedReplaceId || view.status === 'saving'}
                                @click=${(): void => {
                                  const target = view.limitCandidates?.find(
                                    (c) => c.id === selectedReplaceId
                                  );
                                  if (target) {
                                    void this.activeController().saveMemoryProposal(p.proposal_id, {
                                      id: target.id,
                                      revision: target.revision,
                                    });
                                  }
                                }}
                              >
                                ${view.status === 'saving' ? 'Saving…' : 'Replace selected'}
                              </button>
                            </div>
                          </div>
                        `
                      : html`
                          <div class="card-actions">
                            <button
                              type="button"
                              class="memory-btn"
                              data-proposal-cancel
                              ?disabled=${view.status === 'saving'}
                              @click=${(): void =>
                                this.activeController().cancelMemoryProposal(p.proposal_id)}
                            >
                              Cancel
                            </button>
                            <button
                              type="button"
                              class="memory-btn primary"
                              data-proposal-save
                              ?disabled=${view.status === 'saving'}
                              @click=${(): void => {
                                void this.activeController().saveMemoryProposal(p.proposal_id);
                              }}
                            >
                              ${view.status === 'saving' ? 'Saving…' : 'Save memory'}
                            </button>
                          </div>
                        `}
                  `}
      </div>
    `;
  }

  private renderStandaloneTurn(
    item: VoiceStandaloneTurnItem,
    presentation: 'caption' | 'card' = 'card'
  ): TemplateResult {
    // Once access changed, the assistant's answer text is withheld with its source.
    const withheld = item.answer?.message.state === 'access_changed';
    const readMode = classifyStandaloneTurnRead(
      item,
      this.voiceState.replyCards,
      this.voiceState.playbackActive
    );
    const visibleCaptions = withheld
      ? item.captions.filter((c) => c.speaker !== 'assistant')
      : readMode.kind === 'full_read_in_feed'
        ? item.captions.filter((c) => c.speaker !== 'assistant')
        : item.captions;
    // Labels are per caption: "Spoken summary" needs a verified answer whose
    // caption came with its own playback stream. Recovery wording (clarification,
    // unverified fallback, unavailable) is plain "Assistant", whatever played.
    const answerVerified = item.answer?.message.state === 'verified';
    const labelFor = (c: VoiceCaptionEntry): string =>
      readMode.kind === 'spoken_summary' && answerVerified && this.isCompletedSpoken(c)
        ? 'Spoken summary'
        : 'Assistant';
    return html`
      <li
        class=${presentation === 'caption' ? 'feed-caption-turn' : 'feed-standalone'}
        data-feed-item="standalone-turn"
        data-feed-presentation=${presentation}
        data-utterance-id=${item.utteranceId ?? ''}
        data-outcome-kind=${item.outcomeKind ?? ''}
      >
        ${visibleCaptions.length > 0
          ? html`<ul class="caption-list" aria-label="Turn captions">
              ${visibleCaptions.map((c) =>
                this.renderCaptionItem(
                  c,
                  labelFor(c),
                  !!c.playbackId && c.playbackId === this.voiceState.activePlaybackId,
                  item.answer !== undefined
                )
              )}
            </ul>`
          : nothing}
        ${readMode.kind === 'full_read_in_feed'
          ? html`<p class="transcript-indicator" data-full-read-indicator=${readMode.cardMessageId}>
              Read full reply from ${readMode.source.label} — shown on the reply card below.
            </p>`
          : nothing}
        ${item.memoryUsed && item.memoryUsed.length > 0
          ? this.renderMemoryUsedBlock(item.memoryUsed)
          : nothing}
        ${this.renderAnswerBlock(item)} ${this.renderInteractionDiag(item.interactionRef)}
      </li>
    `;
  }

  private renderHistoryEntry(entry: VoiceFeedHistoryEntry, ordinal?: number): TemplateResult {
    const item = entry.item;
    const time = item.dispatchedAt ? formatInstant(item.dispatchedAt, 'time') : '';
    const recipient = item.recipient ?? 'agent';
    return html`
      <li class="history-entry" data-feed-item="dispatch" data-feed-presentation="history">
        <details data-feed-history-request=${entry.key}>
          <summary data-feed-history-request-summary>
            Sent to <strong>${recipient}</strong>${time ? html` · ${time}` : nothing}${ordinal
              ? html` · #${ordinal}`
              : nothing}
          </summary>
          <ol class="history-detail" data-feed-history-detail aria-label="Details in time order">
            <li data-dispatch-id=${item.id} data-receipt-outcome=${item.outcome}>
              Request accepted${item.project ? html` · ${item.project}` : nothing}
            </li>
            ${item.captions.map((c) => this.renderCaptionItem(c))}
          </ol>
          ${this.renderInteractionDiag(item.interactionRef)}
        </details>
      </li>
    `;
  }

  /**
   * Entries that would read the same (recipient and minute) get a short ordinal,
   * oldest first, so each disclosure has a unique accessible name. It uses the
   * arrival order only, never message text or ids.
   */
  private historyOrdinals(entries: readonly VoiceFeedHistoryEntry[]): Map<string, number> {
    const labelOf = (e: VoiceFeedHistoryEntry): string =>
      `${e.item.recipient ?? ''}|${e.item.dispatchedAt ? formatInstant(e.item.dispatchedAt, 'time') : ''}`;
    const groups = new Map<string, VoiceFeedHistoryEntry[]>();
    for (const e of entries) {
      const list = groups.get(labelOf(e)) ?? [];
      list.push(e);
      groups.set(labelOf(e), list);
    }
    const ordinals = new Map<string, number>();
    for (const list of groups.values()) {
      if (list.length < 2) continue;
      [...list]
        .sort((a, b) => a.item.sortOrderSeq - b.item.sortOrderSeq)
        .forEach((e, i) => ordinals.set(e.key, i + 1));
    }
    return ordinals;
  }

  private renderFeedHistory(entries: readonly VoiceFeedHistoryEntry[]): TemplateResult {
    const ordinals = this.historyOrdinals(entries);
    return html`
      <div
        class="sr-only"
        role="status"
        aria-live="polite"
        aria-atomic="true"
        data-feed-history-announcer
      >
        ${this.historyAnnouncement}
      </div>
      ${entries.length > 0
        ? html`
            <details class="feed-history reply-section-divider" data-feed-history>
              <summary data-feed-history-summary>History (${entries.length})</summary>
              <div class="feed-history-toolbar" data-feed-history-toolbar>
                <p class="feed-history-scope-note" data-feed-history-scope-note>
                  Hides completed receipts on this device only. Original records stay intact.
                </p>
                <button
                  type="button"
                  class="secondary-button reply-list-btn feed-history-clear-btn"
                  data-feed-history-clear
                  @click=${() => this.handleClearHistory(entries)}
                >
                  Clear history (this device)
                </button>
              </div>
              <ul class="feed-list" data-feed-history-list>
                ${repeat(
                  entries,
                  (e) => e.key,
                  (e) => this.renderHistoryEntry(e, ordinals.get(e.key))
                )}
              </ul>
            </details>
          `
        : nothing}
    `;
  }

  private renderFeedItem(item: VoiceFeedItem): TemplateResult {
    switch (item.kind) {
      case 'dispatch':
        return this.renderDispatchGroup(item);
      case 'standalone_reply':
        return this.renderStandaloneReply(item);
      case 'standalone_turn':
        return this.renderStandaloneTurn(item);
    }
  }

  private ensureProactiveManualPlayTracker(): VoiceManualPlayTracker {
    if (!this.proactiveManualPlayTracker) {
      this.proactiveManualPlayTracker = new VoiceManualPlayTracker({
        onTimeout: (ev) => {
          if (!this.isConnected) return;
          this.proactiveManualPlayRevision++;
          this.setProactivePlayNotice(ev.updateId, ev.feedback);
          this.announceProactiveStatus(ev.feedback);
          if (ev.shouldRefetch) {
            void this.loadProactiveUpdates(true);
          }
        },
      });
    }
    return this.proactiveManualPlayTracker;
  }

  private announceProactiveStatus(message: string): void {
    const trimmed = message.trim();
    if (!trimmed) return;
    this.proactiveLiveAnnouncementSeq++;
    this.proactiveLiveAnnouncement = trimmed;
  }

  private setProactivePlayNotice(
    updateId: string,
    message: string,
    extra?: {
      reason?: ManualPlayRefusedReason | undefined;
      recovery?: ManualPlayBusyRecovery | undefined;
      sessionId?: string | null | undefined;
      sessionEpoch?: number | undefined;
    }
  ): void {
    this.proactivePlayNotices = {
      ...this.proactivePlayNotices,
      [updateId]: {
        message,
        ...(extra?.reason ? { reason: extra.reason } : {}),
        ...(extra?.recovery ? { recovery: extra.recovery } : {}),
        ...(extra?.sessionId !== undefined ? { sessionId: extra.sessionId } : {}),
        ...(extra?.sessionEpoch !== undefined ? { sessionEpoch: extra.sessionEpoch } : {}),
      },
    };
  }

  private clearProactivePlayNotice(updateId: string): void {
    if (!(updateId in this.proactivePlayNotices)) return;
    const next = { ...this.proactivePlayNotices };
    delete next[updateId];
    this.proactivePlayNotices = next;
  }

  private applyProactivePlayRefusal(res: {
    updateId: string;
    feedback?: string | undefined;
    reason?: ManualPlayRefusedReason | undefined;
    sessionId?: string | null | undefined;
    sessionEpoch?: number | undefined;
  }): void {
    if (!res.feedback) return;
    const ctrl = this.activeController();
    const binding =
      typeof ctrl.getManualPlayBinding === 'function' ? ctrl.getManualPlayBinding() : null;
    const playbackId =
      typeof this.voiceState.activePlaybackId === 'string'
        ? this.voiceState.activePlaybackId.trim() || null
        : null;
    const recovery =
      res.reason && isBusyRefusalReason(res.reason)
        ? resolveManualPlayBusyRecovery({
            binding,
            playbackActive: this.voiceState.playbackActive,
            activePlaybackId: playbackId,
            canStopPlayback: typeof ctrl.stopPlayback === 'function',
          })
        : undefined;
    const message = recovery?.feedback ?? res.feedback;
    this.setProactivePlayNotice(res.updateId, message, {
      reason: res.reason,
      recovery,
      sessionId: binding?.sessionId ?? null,
      sessionEpoch: binding?.sessionEpoch,
    });
    this.announceProactiveStatus(message);
  }

  private syncProactiveManualPlayWithController(state: VoiceControllerState): void {
    const tracker = this.proactiveManualPlayTracker;
    if (!tracker) return;
    const ctrl = this.activeController();
    if (typeof ctrl.getManualPlayBinding !== 'function') return;
    const binding = ctrl.getManualPlayBinding();
    const sessionKey = `${binding.sessionId ?? ''}:${binding.sessionEpoch}:${binding.connected ? '1' : '0'}`;
    if (
      this.proactiveLastBindingSessionKey !== null &&
      this.proactiveLastBindingSessionKey !== sessionKey
    ) {
      this.proactiveManualPlayRevision++;
    }
    this.proactiveLastBindingSessionKey = sessionKey;

    const cancelled = tracker.handleBindingChange(binding);
    if (cancelled.length > 0) {
      this.proactiveManualPlayRevision++;
      for (const ev of cancelled) {
        this.setProactivePlayNotice(ev.updateId, ev.feedback);
        this.announceProactiveStatus(ev.feedback);
      }
    }

    const activeIds = state.activeProactivePlaybackUpdateIds ?? [];
    if (activeIds.length > 0) {
      let changed = false;
      for (const id of activeIds) {
        if (tracker.recordLocalPlaybackStarted(id, binding)) {
          this.clearProactivePlayNotice(id);
          changed = true;
        }
      }
      if (changed) {
        this.proactiveManualPlayRevision++;
      }
    }
  }

  private async refreshProactiveDeliveryMode(): Promise<void> {
    this.proactiveDeliveryMode = null;
    await this.loadProactiveDeliveryMode();
  }

  private async loadProactiveDeliveryMode(): Promise<void> {
    const seq = ++this.proactiveDeliveryModeSeq;
    this.proactiveDeliveryModeLoading = true;
    let mode: VoiceProactiveDeliveryMode | null;
    try {
      mode = (await fetchProactivePreferences()).delivery_mode;
    } catch {
      mode = null;
    }
    if (seq !== this.proactiveDeliveryModeSeq) return;
    this.proactiveDeliveryModeLoading = false;
    if (!this.isConnected) return;
    this.proactiveDeliveryMode = mode;
  }

  private currentProactiveEvidence(): PendingReasonEvidence {
    const s = this.proactiveState;
    const loaded = Boolean(s.deviceLoaded);
    return {
      deliveryMode: this.proactiveDeliveryMode ?? undefined,
      deviceMuted: loaded ? s.muted : undefined,
      announcementsOff: loaded ? s.allowAnnouncements === false : undefined,
    };
  }

  private isProactiveActionable(update: VoiceProactiveUpdate): boolean {
    if (update.topic_state !== 'open') return false;
    switch (update.delivery_status) {
      case 'pending':
      case 'claiming':
      case 'catch_up':
      case 'card_only':
      case 'snoozed':
      case 'spoken':
      case 'interrupted':
        return true;
      default:
        return false;
    }
  }

  private isProactiveCaptionWithheld(update: VoiceProactiveUpdate): boolean {
    return (
      !update.summary?.trim() ||
      update.delivery_status === 'dismissed' ||
      update.delivery_status === 'superseded' ||
      update.delivery_status === 'expired'
    );
  }

  async loadProactiveUpdates(isDelta = false): Promise<void> {
    if (this.proactiveRefreshInFlight) {
      this.proactiveRefreshQueued = true;
      if (!isDelta) this.proactiveRefreshQueuedFull = true;
      return;
    }
    this.proactiveRefreshInFlight = true;
    if (isDelta) {
      this.proactiveRefreshing = true;
    } else if (!this.proactiveHasInitialLoad) {
      this.proactiveLoading = true;
    } else {
      this.proactiveRefreshing = true;
    }

    try {
      const useCursor = isDelta && this.proactiveCursor > 0 ? this.proactiveCursor : 0;
      const res = await fetchAllProactiveUpdates({
        cursor: useCursor,
        limit: 50,
        includeArchived: useCursor > 0,
      });
      if (!this.isConnected) return;

      const isCompleteFullSnapshot = useCursor === 0 && !res.truncated;
      const merged = isCompleteFullSnapshot
        ? reconcileFullProactiveSnapshot(this.proactiveUpdates, res.updates)
        : reconcileProactiveUpdates(this.proactiveUpdates, res.updates);

      let newCount = 0;
      for (const item of merged) {
        if (!this.proactiveKnownUpdateIds.has(item.id)) {
          this.proactiveKnownUpdateIds.add(item.id);
          if (this.proactiveHasInitialLoad && item.delivery_status !== 'dismissed') {
            newCount++;
          }
        }
      }
      if (newCount > 0) {
        this.announceProactiveStatus(
          newCount === 1 ? '1 new interaction' : `${newCount} new interactions`
        );
      }

      this.proactiveUpdates = merged;
      this.proactiveCursor =
        useCursor > 0 ? Math.max(this.proactiveCursor, res.next_cursor) : res.next_cursor;
      this.proactiveStaleError = null;
      this.proactiveHasInitialLoad = true;

      if (this.proactiveManualPlayTracker) {
        let trackerChanged = false;
        for (const item of merged) {
          const reconciled = this.proactiveManualPlayTracker.reconcileDeliveryStatus(
            item.id,
            item.delivery_status,
            item.revision
          );
          if (reconciled.outcome === 'claiming' || reconciled.clearedPending) {
            trackerChanged = true;
          }
          if (
            reconciled.outcome === 'claiming' ||
            reconciled.settledAsPlayed ||
            !this.isProactiveActionable(item)
          ) {
            this.clearProactivePlayNotice(item.id);
          }
        }
        if (trackerChanged) {
          this.proactiveManualPlayRevision++;
        }
      }

      this.activeProactiveStore().setUnreadPendingCount(countUnreadPendingUpdates(merged), true);
      // Do NOT call mark_seen eagerly on fetch: wait until the rendered row is
      // confirmed visible in the viewport with visible ancestors.
      void this.updateComplete.then(() => {
        this.syncProactiveVisibilityObserver();
      });

      if (
        this.isConnected &&
        this.proactiveDeliveryMode === null &&
        !this.proactiveDeliveryModeLoading &&
        merged.some((u) => u.delivery_status === 'pending')
      ) {
        void this.loadProactiveDeliveryMode();
      }
    } catch (err) {
      if (!this.isConnected) return;
      this.proactiveStaleError =
        err instanceof Error ? err.message : 'Unable to refresh agent messages.';
    } finally {
      this.proactiveLoading = false;
      this.proactiveRefreshing = false;
      this.proactiveRefreshInFlight = false;
      if (this.proactiveRefreshQueued && this.isConnected) {
        const queuedIsDelta = !this.proactiveRefreshQueuedFull;
        this.proactiveRefreshQueued = false;
        this.proactiveRefreshQueuedFull = false;
        void this.loadProactiveUpdates(queuedIsDelta);
      }
    }
  }

  private isElementInViewport(el: HTMLElement): boolean {
    if (!this.isElementAndAncestorsVisible(el)) return false;
    if (typeof window === 'undefined' || typeof el.getBoundingClientRect !== 'function') {
      return false;
    }
    const rect = el.getBoundingClientRect();
    if (rect.width <= 0 || rect.height <= 0) return false;
    const vw = window.innerWidth || document.documentElement?.clientWidth || 0;
    const vh = window.innerHeight || document.documentElement?.clientHeight || 0;
    if (vw <= 0 || vh <= 0) return false;
    return rect.bottom > 0 && rect.top < vh && rect.right > 0 && rect.left < vw;
  }

  private syncProactiveVisibilityObserver(): void {
    if (!this.isConnected) return;
    const rows = Array.from(
      this.renderRoot.querySelectorAll<HTMLElement>(
        '[data-interactions-list] [data-proactive-unseen-id]'
      )
    );
    if (rows.length === 0) {
      this.proactiveVisibilityObserver?.disconnect();
      this.proactiveIntersectingIds.clear();
      return;
    }
    if (typeof IntersectionObserver === 'function') {
      this.proactiveVisibilityObserver?.disconnect();
      this.proactiveIntersectingIds.clear();
      this.proactiveVisibilityObserver = new IntersectionObserver(
        (entries) => {
          for (const entry of entries) {
            const target = entry.target as HTMLElement;
            const id = target.dataset.proactiveUnseenId;
            if (!id) continue;
            if (entry.isIntersecting && entry.intersectionRatio > 0) {
              this.proactiveIntersectingIds.add(id);
            } else {
              this.proactiveIntersectingIds.delete(id);
            }
          }
          void this.markViewportVisibleUnseenProactiveCards();
        },
        { threshold: 0.1 }
      );
      for (const row of rows) {
        this.proactiveVisibilityObserver.observe(row);
      }
    }
    void this.markViewportVisibleUnseenProactiveCards();
  }

  private async markViewportVisibleUnseenProactiveCards(): Promise<void> {
    if (!this.isConnected) return;
    if (typeof document !== 'undefined' && document.visibilityState !== 'visible') return;
    const items = this.proactiveUpdates;
    const itemsById = new Map(items.map((u) => [u.id, u]));
    for (const [id, conflictedRev] of this.proactiveMarkSeenConflictRevisions) {
      const current = itemsById.get(id);
      if (!current || Boolean(current.seen_at) || current.revision !== conflictedRev) {
        this.proactiveMarkSeenConflictRevisions.delete(id);
      }
    }
    const candidates = items.filter((u) => {
      if (
        u.seen_at ||
        (u.delivery_status !== 'pending' &&
          u.delivery_status !== 'card_only' &&
          u.delivery_status !== 'catch_up') ||
        this.proactiveMarkingSeenIds.has(u.id) ||
        this.proactiveMarkSeenConflictRevisions.get(u.id) === u.revision
      ) {
        return false;
      }
      const rowEl = this.renderRoot.querySelector<HTMLElement>(
        `[data-interactions-list] [data-proactive-unseen-id="${CSS.escape(u.id)}"]`
      );
      if (!rowEl) return false;
      if (this.proactiveVisibilityObserver && !this.proactiveIntersectingIds.has(u.id)) {
        return false;
      }
      return this.isElementInViewport(rowEl);
    });
    if (candidates.length === 0) return;

    let needsRefetch = false;
    const results = await Promise.all(
      candidates.map(async (item) => {
        this.proactiveMarkingSeenIds.add(item.id);
        try {
          const res = await postProactiveUpdateAction(item.id, {
            action: 'mark_seen',
            expected_revision: item.revision,
          });
          this.proactiveMarkSeenConflictRevisions.delete(item.id);
          return res.update;
        } catch (err) {
          if (err instanceof VoiceProactiveApiError && err.isConflict) {
            this.proactiveMarkSeenConflictRevisions.set(item.id, item.revision);
            needsRefetch = true;
          }
          return null;
        } finally {
          this.proactiveMarkingSeenIds.delete(item.id);
        }
      })
    );
    if (!this.isConnected) return;
    const successful = results.filter((u): u is VoiceProactiveUpdate => u !== null);
    if (successful.length > 0) {
      this.proactiveUpdates = reconcileProactiveUpdates(this.proactiveUpdates, successful);
      this.activeProactiveStore().setUnreadPendingCount(
        countUnreadPendingUpdates(this.proactiveUpdates),
        true
      );
    }
    if (needsRefetch && this.isConnected) {
      void this.loadProactiveUpdates(true);
    }
  }

  private async runProactiveManualPlay(update: VoiceProactiveUpdate): Promise<void> {
    if (this.proactiveStaleError || !this.isProactiveActionable(update)) return;
    if (this.proactiveUnlockingPlayUpdateId !== null) return;
    const tracker = this.ensureProactiveManualPlayTracker();
    if (tracker.isInFlight(update.id)) return;

    const ctrl = this.activeController();
    let deviceMuted = Boolean(this.proactiveState.muted);
    let binding: VoiceManualPlayBinding | null =
      typeof ctrl.getManualPlayBinding === 'function' ? ctrl.getManualPlayBinding() : null;

    this.proactiveConflictNotice = null;
    this.clearProactivePlayNotice(update.id);

    const shouldPrepareOutput =
      !deviceMuted &&
      Boolean(ctrl.prepareManualPlayOutput) &&
      (hasValidManualPlayBinding(binding) || Boolean(this.voiceState.reconnectNeedsAccessCheck)) &&
      (ctrl.needsManualPlayOutputUnlock ? ctrl.needsManualPlayOutputUnlock() : true);

    if (shouldPrepareOutput && ctrl.prepareManualPlayOutput) {
      const unlockToken = ++this.proactiveUnlockingPlayToken;
      this.proactiveUnlockingPlayUpdateId = update.id;
      this.proactiveManualPlayRevision++;
      let prep: ManualPlayOutputReadyResult;
      try {
        prep = await ctrl.prepareManualPlayOutput({
          isStillCurrent: () =>
            this.isConnected &&
            !this.proactiveStaleError &&
            this.proactiveManualPlayTracker === tracker &&
            this.proactiveUnlockingPlayToken === unlockToken &&
            !this.proactiveState.muted,
        });
      } catch {
        prep = { ok: false, reason: 'audio_unlock_failed', feedback: AUDIO_UNLOCK_FAILED_COPY };
      } finally {
        if (this.proactiveUnlockingPlayToken === unlockToken) {
          this.proactiveUnlockingPlayUpdateId = null;
          this.proactiveManualPlayRevision++;
        }
      }
      if (!this.isConnected || this.proactiveStaleError) return;
      if (this.proactiveManualPlayTracker !== tracker) return;
      if (this.proactiveUnlockingPlayToken !== unlockToken) return;
      deviceMuted = Boolean(this.proactiveState.muted);
      if (deviceMuted || !prep.ok) {
        if (!prep.ok && prep.feedback) {
          this.setProactivePlayNotice(update.id, prep.feedback);
          this.announceProactiveStatus(prep.feedback);
        }
        return;
      }
      const liveBinding = ctrl.getManualPlayBinding();
      if (!manualPlayBindingsMatch(prep.binding, liveBinding)) {
        const driftFeedback =
          liveBinding.playbackOwner === true
            ? LEASE_CHANGED_STILL_OWNER_COPY
            : 'Voice audio control changed for this tab. Select Listen here, then try again.';
        this.setProactivePlayNotice(update.id, driftFeedback);
        this.announceProactiveStatus(driftFeedback);
        return;
      }
      binding = prep.binding;
    }

    const begun = tracker.beginPlay({
      updateId: update.id,
      expectedRevision: update.revision,
      deviceMuted,
      binding,
    });
    if (!begun.ok) {
      if (begun.reason !== 'already_in_flight' && begun.feedback) {
        this.setProactivePlayNotice(update.id, begun.feedback);
        this.announceProactiveStatus(begun.feedback);
      }
      return;
    }

    this.proactiveLatestPlayAttemptId.set(update.id, begun.attemptId);
    this.proactiveEarlyRefusedAttemptId.delete(update.id);
    this.proactiveManualPlayRevision++;

    const isCurrentAttempt = (): boolean =>
      this.isConnected &&
      this.proactiveManualPlayTracker === tracker &&
      this.proactiveLatestPlayAttemptId.get(update.id) === begun.attemptId;

    try {
      const res = await postProactiveUpdateAction(update.id, begun.request);
      if (!isCurrentAttempt()) return;
      const accepted = tracker.recordHttpAccepted(
        update.id,
        begun.attemptId,
        res.update.revision,
        res.update.delivery_status
      );
      const settledByEarlyRefusal =
        !accepted.accepted &&
        this.proactiveEarlyRefusedAttemptId.get(update.id) === begun.attemptId;
      if (!accepted.accepted && !settledByEarlyRefusal) return;
      if (settledByEarlyRefusal) {
        this.proactiveEarlyRefusedAttemptId.delete(update.id);
      }
      this.proactiveUpdates = reconcileProactiveUpdates(this.proactiveUpdates, [res.update]);
      this.activeProactiveStore().setUnreadPendingCount(
        countUnreadPendingUpdates(this.proactiveUpdates),
        true
      );
      if (!accepted.accepted) return;
      this.proactiveManualPlayRevision++;
      if (accepted.earlyRefusal) {
        this.applyProactivePlayRefusal(accepted.earlyRefusal);
      }
      if (
        accepted.earlySettlement?.outcome === 'claiming' ||
        accepted.earlySettlement?.settledAsPlayed
      ) {
        this.clearProactivePlayNotice(update.id);
      }
    } catch (err) {
      if (!this.isConnected || this.proactiveManualPlayTracker !== tracker) return;
      const failedCurrent = tracker.recordHttpFailed(update.id, begun.attemptId);
      if (!failedCurrent || !isCurrentAttempt()) return;
      this.proactiveManualPlayRevision++;
      if (
        err instanceof VoiceProactiveApiError &&
        (err.isConflict || err.status === 404 || err.code === 'not_found')
      ) {
        await this.handleProactiveConflictRefetch(update.id);
      } else {
        this.setProactivePlayNotice(
          update.id,
          err instanceof Error ? err.message : 'Could not play this message. Try again.'
        );
      }
    }
  }

  private async runProactiveCardAction(
    update: VoiceProactiveUpdate,
    action: 'play' | 'later' | 'dismiss' | 'mute_source',
    laterMode?: ProactiveLaterMode
  ): Promise<void> {
    if (action === 'play') {
      await this.runProactiveManualPlay(update);
      return;
    }
    if (this.proactiveActionBusyId || this.proactiveStaleError) return;
    const focusedCtx = action === 'dismiss' ? this.captureFocusedCardContext() : null;
    this.proactiveActionBusyId = update.id;
    this.proactiveConflictNotice = null;
    if (action === 'later') this.proactiveOpenLaterMenuId = null;
    if (action === 'mute_source') this.proactiveMutedNotice = null;

    try {
      const res = await postProactiveUpdateAction(update.id, {
        action,
        ...(laterMode ? { later_mode: laterMode } : {}),
        expected_revision: update.revision,
      });
      this.proactiveUpdates = reconcileProactiveUpdates(this.proactiveUpdates, [res.update]);
      if (action === 'dismiss') {
        this.activeController().clearProactiveUpdateCaptions?.([update.id]);
        this.proactiveDismissedUndo = {
          id: res.update.id,
          revision: res.update.revision,
          sender: res.update.sender_agent_slug || 'Agent',
        };
      } else if (action === 'mute_source') {
        const muteCopy = formatMuteSourceCopy(
          res.update.sender_agent_slug ?? update.sender_agent_slug,
          res.update.project_slug ?? update.project_slug
        );
        this.proactiveMutedNotice = muteCopy.successNotice;
        this.announceProactiveStatus(muteCopy.successNotice);
      }
      this.activeProactiveStore().setUnreadPendingCount(
        countUnreadPendingUpdates(this.proactiveUpdates),
        true
      );
      if (action === 'dismiss' && focusedCtx) {
        await this.updateComplete;
        this.restoreFocusInInteractions(focusedCtx.nextKey);
      }
    } catch (err) {
      if (
        err instanceof VoiceProactiveApiError &&
        (err.isConflict || err.status === 404 || err.code === 'not_found')
      ) {
        await this.handleProactiveConflictRefetch(update.id);
      } else {
        this.proactiveConflictNotice =
          err instanceof Error ? err.message : 'Could not update this item. Try again.';
      }
    } finally {
      this.proactiveActionBusyId = null;
    }
  }

  private async handleProactiveUndoDismiss(): Promise<void> {
    const rec = this.proactiveDismissedUndo;
    if (!rec || this.proactiveActionBusyId) return;
    this.proactiveActionBusyId = rec.id;
    this.proactiveConflictNotice = null;
    try {
      const res = await postProactiveUpdateAction(rec.id, {
        action: 'undo_dismiss',
        expected_revision: rec.revision,
      });
      this.proactiveUpdates = reconcileProactiveUpdates(this.proactiveUpdates, [res.update]);
      this.proactiveDismissedUndo = null;
      this.activeProactiveStore().setUnreadPendingCount(
        countUnreadPendingUpdates(this.proactiveUpdates),
        true
      );
    } catch (err) {
      if (err instanceof VoiceProactiveApiError && err.isConflict) {
        this.proactiveDismissedUndo = null;
        await this.handleProactiveConflictRefetch(rec.id);
      } else {
        this.proactiveConflictNotice =
          err instanceof Error ? err.message : 'Could not restore dismissed item.';
      }
    } finally {
      this.proactiveActionBusyId = null;
    }
  }

  private async handleProactiveConflictRefetch(updateId: string): Promise<void> {
    try {
      const res = await fetchAllProactiveUpdates({ cursor: 0, limit: 50, includeArchived: true });
      if (!this.isConnected) return;
      this.proactiveUpdates = res.truncated
        ? reconcileProactiveUpdates(this.proactiveUpdates, res.updates)
        : reconcileFullProactiveSnapshot(this.proactiveUpdates, res.updates);
      this.proactiveCursor = res.next_cursor;
      this.proactiveStaleError = null;
      this.activeProactiveStore().setUnreadPendingCount(
        countUnreadPendingUpdates(this.proactiveUpdates),
        true
      );
      const refreshed = res.updates.find((u) => u.id === updateId);
      if (refreshed) {
        const badge = getUpdateStatusBadge(refreshed.delivery_status);
        this.proactiveConflictNotice = `Item state changed: ${badge.label}.`;
      } else {
        this.proactiveConflictNotice = 'Item is no longer available and was refreshed.';
      }
    } catch {
      if (!this.isConnected) return;
      this.proactiveStaleError = 'Could not refresh updated state.';
    }
  }

  private handleJumpToNextPending(pendingKeys: readonly string[]): void {
    if (pendingKeys.length === 0) return;
    const key = pendingKeys[this.pendingJumpIndex % pendingKeys.length];
    this.pendingJumpIndex = (this.pendingJumpIndex + 1) % pendingKeys.length;
    const row = this.renderRoot.querySelector<HTMLElement>(
      `[data-interactions-list] [data-interaction-key="${CSS.escape(key)}"]`
    );
    if (!row) return;
    row.scrollIntoView?.({ block: 'nearest' });
    const target =
      row.querySelector<HTMLElement>('.card-actions button:not(:disabled)') ??
      row.querySelector<HTMLElement>('[data-interaction-heading]');
    target?.focus();
  }

  private handleProactiveLaterKeyDown(e: KeyboardEvent, updateId: string): void {
    if (e.key === 'Escape' && this.proactiveOpenLaterMenuId === updateId) {
      e.preventDefault();
      this.proactiveOpenLaterMenuId = null;
      this.renderRoot
        .querySelector<HTMLButtonElement>(`[data-later-trigger="${CSS.escape(updateId)}"]`)
        ?.focus();
    }
  }

  private renderProactiveInteractionRow(item: UnifiedProactiveInteraction): TemplateResult {
    const update = item.update;
    const sender = update.sender_agent_slug || 'Agent';
    const project = update.project_slug || '';
    const timeLabel = update.created_at ? formatInstant(update.created_at, 'time') : '';
    const rawBadge = getUpdateStatusBadge(update.delivery_status, this.currentProactiveEvidence());
    // Distinguish legacy preview playback from verified full original playback.
    const badge =
      update.delivery_status === 'spoken' ? { ...rawBadge, label: 'Preview played' } : rawBadge;
    const summaryText = update.summary?.trim() || 'There is a new message to review.';
    void this.proactiveManualPlayRevision;
    const playInFlight = Boolean(this.proactiveManualPlayTracker?.isInFlight(update.id));
    const unlockingThis = this.proactiveUnlockingPlayUpdateId === update.id;
    const unlockingAny = this.proactiveUnlockingPlayUpdateId !== null;
    const busy = this.proactiveActionBusyId === update.id || playInFlight || unlockingThis;
    const playNotice = this.proactivePlayNotices[update.id] ?? null;
    const stale = Boolean(this.proactiveStaleError);
    const actionable = this.isProactiveActionable(update);
    const disableFreshActions = stale || busy || !actionable;
    const disablePlayAction = disableFreshActions || unlockingAny;
    const playLabel =
      update.delivery_status === 'spoken' || update.delivery_status === 'interrupted'
        ? 'Play again'
        : 'Play';
    const laterOpen = this.proactiveOpenLaterMenuId === update.id;
    const threadHref = buildUpdateThreadHref(update, '/voice');
    // Preserve existing decision links without exposing old category labels.
    const decisionHref = update.decision_id ? buildUpdateDecisionHref(update, '/voice') : null;
    const muteCopy = formatMuteSourceCopy(update.sender_agent_slug, update.project_slug);
    const scopeHintId = `interaction-action-scope-${update.id}`;
    const rawSpokenCaption = this.isProactiveCaptionWithheld(update)
      ? undefined
      : this.voiceState.proactiveUpdateCaptions?.[update.id];
    const spokenCaption =
      rawSpokenCaption && rawSpokenCaption.text.trim().length > 0 ? rawSpokenCaption : null;
    const spokenCaptionMeta = spokenCaption
      ? formatUpdateSpokenCaptionMeta(
          spokenCaption,
          Boolean(
            spokenCaption.playbackId &&
            this.voiceState.activePlaybackId === spokenCaption.playbackId
          )
        )
      : null;
    const showSpokenDisclosure = Boolean(
      spokenCaption &&
      spokenCaptionMeta &&
      isSpokenTextMateriallyDifferent(summaryText, spokenCaption.text)
    );
    const playbackUnavailableReason = !actionable
      ? `Playback unavailable (${badge.label.toLowerCase()})`
      : this.proactiveState.muted
        ? 'Muted on this device'
        : null;

    return html`
      <div
        class="reply-card"
        data-update-card=${update.id}
        data-delivery-status=${update.delivery_status}
      >
        <div class="item-meta">
          <span class="meta-left">
            <strong tabindex="-1" data-interaction-heading=${item.key}>${sender}</strong>
            ${project ? html`<span>· ${project}</span>` : nothing}
          </span>
          ${timeLabel
            ? html`<time class="interaction-time" data-interaction-time=${update.id}
                >${timeLabel}</time
              >`
            : nothing}
        </div>

        <p class="legacy-preview-label" data-legacy-preview-label=${update.id}>
          Preview · Full message in thread
        </p>
        ${this.renderSourceRefLink(item.liveMessageId, item.sourceRef, item.key)}
        <p class="item-body" data-update-body=${update.id} .textContent=${summaryText}></p>

        ${showSpokenDisclosure && spokenCaption && spokenCaptionMeta
          ? html`
              <details
                class="spoken-disclosure"
                data-spoken-disclosure=${update.id}
                data-update-spoken-caption=${update.id}
              >
                <summary>${spokenCaptionMeta.label} · ${spokenCaptionMeta.statusLabel}</summary>
                <p class="spoken-disclosure-body" data-update-spoken-caption-text=${update.id}>
                  ${spokenCaption.text}
                </p>
              </details>
            `
          : nothing}

        <div class="interaction-footer">
          <span class="interaction-status-group">
            <span
              class="reply-status-label"
              data-update-status-badge
              data-interaction-status=${item.key}
              data-status-tone=${badge.tone}
              data-status=${update.delivery_status}
              >${badge.label}</span
            >
            ${item.isUnread
              ? html`<span class="unread-badge" data-interaction-unread=${update.id}>Unread</span>`
              : nothing}
            ${playbackUnavailableReason
              ? html`<span class="playback-unavailable-note" data-playback-unavailable=${update.id}
                  >${playbackUnavailableReason}</span
                >`
              : nothing}
          </span>
        </div>

        <div class="card-actions">
          <button
            type="button"
            class="secondary-button reply-list-btn"
            data-action-play=${update.id}
            ?disabled=${disablePlayAction}
            @click=${(): void => void this.runProactiveCardAction(update, 'play')}
          >
            ${playLabel}
          </button>

          ${decisionHref
            ? html`
                <a class="card-link" href=${decisionHref} data-review-decision=${update.id}>
                  Review decision
                </a>
              `
            : nothing}

          <details
            class="voice-menu-disclosure"
            data-row-more=${update.id}
            @keydown=${this.handleMenuDisclosureKeyDown}
          >
            <summary class="secondary-button reply-list-btn" data-row-more-toggle=${update.id}>
              More
            </summary>
            <div class="row-more-panel" data-row-more-menu=${update.id}>
              <a
                class="card-link"
                href=${threadHref}
                data-open-thread=${update.id}
                @click=${(e: MouseEvent): void =>
                  this.handleSourceChatLinkClick(
                    e,
                    threadHref,
                    `[data-open-thread="${CSS.escape(update.id)}"]`
                  )}
                >Open conversation</a
              >
              <span
                class="later-wrapper"
                @keydown=${(e: KeyboardEvent): void =>
                  this.handleProactiveLaterKeyDown(e, update.id)}
              >
                <button
                  type="button"
                  class="secondary-button reply-list-btn"
                  data-later-trigger=${update.id}
                  aria-expanded=${laterOpen ? 'true' : 'false'}
                  ?disabled=${disableFreshActions}
                  @click=${(): void => {
                    this.proactiveOpenLaterMenuId = laterOpen ? null : update.id;
                  }}
                >
                  Later
                </button>
                ${laterOpen
                  ? html`
                      <span class="later-menu" role="group" aria-label="Snooze options">
                        <button
                          type="button"
                          class="secondary-button reply-list-btn"
                          data-later-1h=${update.id}
                          ?disabled=${disableFreshActions}
                          @click=${(): void =>
                            void this.runProactiveCardAction(update, 'later', '1h')}
                        >
                          1 hour
                        </button>
                        <button
                          type="button"
                          class="secondary-button reply-list-btn"
                          data-later-next-session=${update.id}
                          ?disabled=${disableFreshActions}
                          @click=${(): void =>
                            void this.runProactiveCardAction(update, 'later', 'next_session')}
                        >
                          Next session
                        </button>
                      </span>
                    `
                  : nothing}
              </span>

              <button
                type="button"
                class="secondary-button reply-list-btn"
                data-action-dismiss=${update.id}
                aria-describedby=${scopeHintId}
                ?disabled=${disableFreshActions}
                @click=${(): void => void this.runProactiveCardAction(update, 'dismiss')}
              >
                Dismiss
              </button>

              <button
                type="button"
                class="secondary-button reply-list-btn"
                data-action-mute-source=${update.id}
                aria-label=${muteCopy.buttonAriaLabel}
                aria-describedby=${scopeHintId}
                title=${muteCopy.buttonAriaLabel}
                ?disabled=${stale || busy}
                @click=${(): void => void this.runProactiveCardAction(update, 'mute_source')}
              >
                Mute ${sender} (all devices)
              </button>

              <p class="card-action-scope" id=${scopeHintId} data-card-action-scope=${update.id}>
                Dismiss hides just this item. Muting ${sender} stops future messages on all your
                devices (separate from “Mute this device” above).
              </p>
            </div>
          </details>
        </div>

        ${playNotice
          ? html`
              <div class="scoped-warning" role="status" data-play-notice-container=${update.id}>
                <span data-play-notice=${update.id}>${playNotice.message}</span>
                ${playNotice.recovery?.kind === 'stop_playback'
                  ? html`
                      <button
                        type="button"
                        class="secondary-button reply-list-btn"
                        data-busy-stop-playback=${update.id}
                        @click=${(): void => {
                          this.activeController().stopPlayback('user_stop');
                          this.clearProactivePlayNotice(update.id);
                        }}
                      >
                        Stop playback
                      </button>
                    `
                  : nothing}
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private renderSentInteractionRow(item: UnifiedSentInteraction): TemplateResult {
    const dispatch = item.entry.item;
    const recipient = dispatch.recipient ?? 'agent';
    const project = dispatch.project ?? '';
    const timeLabel = item.eventTimeIso ? formatInstant(item.eventTimeIso, 'time') : '';

    // Metadata-only sent row: never render receipt/confirmation captions or filler
    // text as an outgoing message body, and avoid repeating "Sent".
    return html`
      <div class="reply-card" data-sent-card=${item.entry.key}>
        <div class="item-meta">
          <span class="meta-left">
            <strong tabindex="-1" data-interaction-heading=${item.key}>Sent to ${recipient}</strong>
            ${project ? html`<span>· ${project}</span>` : nothing}
          </span>
          ${timeLabel
            ? html`<time class="interaction-time" data-interaction-time=${item.entry.key}
                >${timeLabel}</time
              >`
            : nothing}
        </div>
      </div>
    `;
  }

  private renderUnifiedInteractionRow(item: UnifiedInteractionItem): TemplateResult {
    if (item.kind === 'sent') {
      return html`
        <li class="interaction-row" data-interaction-key=${item.key} data-interaction-source="sent">
          ${this.renderSentInteractionRow(item)}
        </li>
      `;
    }
    if (item.kind === 'proactive') {
      return html`
        <li
          class="interaction-row"
          data-interaction-key=${item.key}
          data-interaction-source="proactive"
          ?data-interaction-pending=${item.isPending}
          data-proactive-unseen-id=${item.isUnread ? item.update.id : nothing}
        >
          ${this.renderProactiveInteractionRow(item)}
        </li>
      `;
    }
    const replyItem: UnifiedReplyInteraction = item;
    return html`
      <li
        class="interaction-row"
        data-interaction-key=${replyItem.key}
        data-interaction-source="reply"
        ?data-interaction-pending=${replyItem.isPending}
        data-proactive-unseen-id=${replyItem.isUnread && replyItem.coalescedUpdate
          ? replyItem.coalescedUpdate.id
          : nothing}
      >
        ${this.renderReplyCardBody(
          replyItem.entry,
          !replyItem.entry.linkedQuestion,
          replyItem.section,
          replyItem.coalescedUpdate,
          replyItem.isUnread,
          replyItem.sourceRef
        )}
      </li>
    `;
  }

  private renderInteractionsSection(): TemplateResult {
    const {
      hydration,
      historyHydration = 'idle',
      connectionState,
      playbackActive,
      pendingItems = [],
      previouslyPlayedItems = [],
      activityItems: rawActivityItems,
      feedItems = [],
      pendingCount = 0,
      pendingCountKnown = false,
      activeReplayOnly = false,
      bulkDismissState = {
        inFlight: false,
        statusMessage: null,
        unconfirmedCount: 0,
        canRetry: false,
        retryScope: null,
      },
      clearPlayedState = {
        inFlight: false,
        statusMessage: null,
        unconfirmedCount: 0,
        canRetry: false,
        retryScope: null,
      },
      catchupRecap,
    } = this.voiceState;

    const projection = projectFeedPresentation(
      rawActivityItems ?? feedItems,
      this.clearedHistoryKeys
    );
    const activityItems = projection.cardItems;

    const unified = buildUnifiedInteractions({
      pendingReplies: pendingItems,
      playedReplies: previouslyPlayedItems,
      replyMeta: {},
      proactiveUpdates: this.proactiveUpdates,
      sentDispatches: projection.historyEntries,
      clearedSourceRefIds: this.clearedSourceRefIds,
    });
    const totalPendingCount = Math.max(
      unified.pendingCount,
      pendingCountKnown
        ? pendingCount + unified.items.filter((i) => i.kind === 'proactive' && i.isPending).length
        : unified.pendingCount
    );

    const showBulkSilenceDismiss = pendingCountKnown && pendingCount > 0 && !activeReplayOnly;
    const showSilenceOnly = activeReplayOnly || (!showBulkSilenceDismiss && playbackActive);

    const catchupNotice =
      connectionState === 'connected' &&
      this.voiceState.catchupNotice &&
      this.voiceState.catchupNotice.messageIds.some((id) => this.isCardPlayableForCatchupNotice(id))
        ? this.voiceState.catchupNotice
        : null;

    const anyLoading =
      hydration === 'loading' || historyHydration === 'loading' || this.proactiveLoading;

    return html`
      ${projection.captionTurns.length > 0
        ? html`
            <section aria-labelledby="voice-captions-heading" data-caption-section>
              <h2 id="voice-captions-heading" class="section-heading">Captions</h2>
              <ul class="feed-list feed-caption-stream" data-voice-caption-stream>
                ${repeat(
                  projection.captionTurns,
                  (item) => item.id,
                  (item) => this.renderStandaloneTurn(item, 'caption')
                )}
              </ul>
            </section>
          `
        : nothing}
      ${this.renderContinuityIntents()}
      ${activityItems.length > 0
        ? html`
            <section
              class="reply-section-divider"
              aria-labelledby="voice-activity-heading"
              data-activity-section
            >
              <h2 id="voice-activity-heading" class="section-heading">
                Needs attention
                <span class="section-note">Warnings, questions, and answers with sources</span>
              </h2>
              <ul class="feed-list" data-voice-feed>
                ${repeat(
                  activityItems,
                  (item) => item.id,
                  (item) => this.renderFeedItem(item)
                )}
              </ul>
            </section>
          `
        : nothing}
      ${catchupNotice
        ? html`
            <div
              class="offer-status offer-status--catchup"
              role="status"
              aria-live="polite"
              aria-atomic="true"
              data-offer-kind="catchup_offer"
              data-offer-audio-suppressed=${catchupNotice.audioSuppressed ? 'true' : 'false'}
            >
              ${catchupNotice.text}
            </div>
          `
        : nothing}
      ${catchupRecap ? this.renderCatchupRecap(catchupRecap) : nothing}
      ${pendingItems.length > 0 &&
      connectionState !== 'connected' &&
      !(
        this.voiceState.error?.message === CONNECTION_LOST_IDLE_MESSAGE &&
        this.reconnectControlShown()
      )
        ? html`
            <div class="offline-feed-notice" data-pending-hint="offline" role="status">
              <span
                >Voice disconnected. Connect to play audio; you can still dismiss pending
                items.</span
              >
            </div>
          `
        : nothing}

      <section
        class="pending-section"
        aria-labelledby="voice-interactions-heading"
        data-interactions-section
      >
        <div
          class="sr-only"
          role="status"
          aria-live="polite"
          aria-atomic="true"
          data-updates-live-region
          data-announcement-seq=${this.proactiveLiveAnnouncementSeq}
        >
          ${this.proactiveLiveAnnouncement
            ? keyed(
                this.proactiveLiveAnnouncementSeq,
                html`<span>${this.proactiveLiveAnnouncement}</span>`
              )
            : nothing}
        </div>

        <div class="interactions-header">
          <div class="interactions-header-left">
            <h2
              id="voice-interactions-heading"
              class="section-heading"
              tabindex="-1"
              data-interactions-heading
              data-feed-heading
              data-voice-feed-heading
            >
              Interactions
            </h2>
            ${totalPendingCount > 0
              ? html`
                  <button
                    type="button"
                    class="pending-jump-btn"
                    data-interactions-pending-jump
                    data-pending-count=${totalPendingCount}
                    @click=${(): void => this.handleJumpToNextPending(unified.pendingKeys)}
                  >
                    ${totalPendingCount} pending
                  </button>
                `
              : nothing}
          </div>

          <div class="interactions-header-actions">
            ${showSilenceOnly
              ? html`
                  <button
                    type="button"
                    class="secondary-button reply-list-btn"
                    data-silence-only
                    @click=${(): void => {
                      this.activeController().silenceAudioOnly();
                    }}
                  >
                    Silence
                  </button>
                `
              : nothing}
            <details
              class="voice-menu-disclosure"
              data-history-options
              @keydown=${this.handleMenuDisclosureKeyDown}
            >
              <summary class="secondary-button reply-list-btn" data-history-options-toggle>
                History options
              </summary>
              <div class="history-options-panel" data-history-options-panel>
                ${showBulkSilenceDismiss
                  ? html`
                      <button
                        type="button"
                        class="secondary-button reply-list-btn"
                        data-silence-dismiss-all
                        aria-busy=${bulkDismissState.inFlight ? 'true' : 'false'}
                        ?disabled=${bulkDismissState.inFlight}
                        @click=${(): void => {
                          void this.activeController().silenceAndDismissAllPending();
                        }}
                      >
                        ${`Silence & dismiss all pending (${pendingCount})`}
                      </button>
                    `
                  : nothing}
                ${previouslyPlayedItems.length > 0
                  ? html`
                      <button
                        type="button"
                        class="secondary-button reply-list-btn"
                        data-clear-played
                        aria-busy=${clearPlayedState.inFlight ? 'true' : 'false'}
                        ?disabled=${clearPlayedState.inFlight}
                        title="Clears previously played replies only. Does not delete pending items, Inbox, or other messages."
                        @click=${(): void => {
                          void this.activeController().clearPlayed();
                        }}
                      >
                        Clear played replies (${previouslyPlayedItems.length})
                      </button>
                    `
                  : nothing}
                <button
                  type="button"
                  class="secondary-button reply-list-btn"
                  data-updates-refresh
                  aria-disabled=${this.proactiveRefreshing || this.proactiveLoading
                    ? 'true'
                    : 'false'}
                  @click=${(): void => {
                    if (!this.proactiveRefreshing && !this.proactiveLoading) {
                      void this.loadProactiveUpdates(false);
                    }
                  }}
                >
                  ${this.proactiveRefreshing ? 'Refreshing…' : 'Refresh'}
                </button>
              </div>
            </details>
          </div>
        </div>

        ${bulkDismissState.statusMessage
          ? html`
              <div class="bulk-status-banner" role="status" data-bulk-dismiss-status>
                <span>${bulkDismissState.statusMessage}</span>
                ${bulkDismissState.canRetry
                  ? html`
                      <button
                        type="button"
                        class="secondary-button reply-list-btn"
                        data-bulk-dismiss-retry
                        ?disabled=${bulkDismissState.inFlight}
                        @click=${(): void => {
                          void this.activeController().retryBulkDismiss();
                        }}
                      >
                        ${bulkDismissState.unconfirmedCount > 0
                          ? `Retry unconfirmed (${bulkDismissState.unconfirmedCount})`
                          : 'Retry'}
                      </button>
                    `
                  : nothing}
              </div>
            `
          : nothing}
        ${clearPlayedState.statusMessage
          ? html`
              <div class="bulk-status-banner" role="status" data-clear-played-status>
                <span>${clearPlayedState.statusMessage}</span>
                ${clearPlayedState.canRetry
                  ? html`
                      <button
                        type="button"
                        class="secondary-button reply-list-btn"
                        data-clear-played-retry
                        ?disabled=${clearPlayedState.inFlight}
                        @click=${(): void => {
                          void this.activeController().retryClearPlayed();
                        }}
                      >
                        Retry
                      </button>
                    `
                  : nothing}
              </div>
            `
          : nothing}
        ${hydration === 'error'
          ? html`
              <div class="bulk-status-banner" role="alert" data-pending-state="error">
                <span>Couldn't load pending replies.</span>
                <button
                  type="button"
                  class="secondary-button reply-list-btn"
                  @click=${(): void => {
                    void this.activeController().hydratePendingReplies();
                  }}
                >
                  Try again
                </button>
              </div>
            `
          : nothing}
        ${historyHydration === 'error'
          ? html`
              <div class="bulk-status-banner" role="alert" data-played-state="error">
                <span>Couldn't load previously played replies.</span>
                <button
                  type="button"
                  class="secondary-button reply-list-btn"
                  @click=${(): void => {
                    void this.activeController().hydrateInteractionHistory();
                  }}
                >
                  Try again
                </button>
              </div>
            `
          : nothing}
        ${this.proactiveStaleError
          ? html`
              <div class="bulk-status-banner" role="alert" data-updates-stale-banner>
                <span>Stale · Could not refresh messages. Showing available interactions.</span>
                <button
                  type="button"
                  class="secondary-button reply-list-btn"
                  data-updates-stale-retry
                  @click=${(): void => void this.loadProactiveUpdates(this.proactiveCursor > 0)}
                >
                  Retry
                </button>
              </div>
            `
          : nothing}
        ${this.proactiveConflictNotice
          ? html`
              <div class="bulk-status-banner" role="alert" data-updates-conflict-notice>
                <span>${this.proactiveConflictNotice}</span>
              </div>
            `
          : nothing}
        ${this.proactiveDismissedUndo
          ? html`
              <div class="bulk-status-banner" data-dismiss-toast>
                <span>Item dismissed (this item only)</span>
                <button
                  type="button"
                  class="secondary-button reply-list-btn"
                  data-undo-dismiss
                  ?disabled=${Boolean(this.proactiveActionBusyId)}
                  @click=${(): void => void this.handleProactiveUndoDismiss()}
                >
                  Undo
                </button>
              </div>
            `
          : nothing}
        ${this.proactiveMutedNotice
          ? html`
              <div class="bulk-status-banner" data-mute-source-notice>
                <span>${this.proactiveMutedNotice}</span>
                <a class="card-link" href="/profile/voice" data-mute-manage-link>
                  Manage in Profile → Voice
                </a>
              </div>
            `
          : nothing}
        ${unified.items.length > 0
          ? html`
              <ul class="interactions-list" data-interactions-list>
                ${repeat(
                  unified.items,
                  (item) => item.key,
                  (item) => this.renderUnifiedInteractionRow(item)
                )}
              </ul>
            `
          : anyLoading
            ? html`<p class="empty-note" data-interactions-state="loading" role="status">
                Loading interactions…
              </p>`
            : !catchupRecap &&
                hydration !== 'error' &&
                historyHydration !== 'error' &&
                !this.proactiveStaleError
              ? html`<p class="empty-note" data-interactions-state="empty">No interactions yet.</p>`
              : nothing}
      </section>

      ${this.renderFeedHistory(projection.historyEntries)}
    `;
  }

  private formatModeLabel(mode: string): string {
    if (mode === 'hands_free') return 'Hands-free';
    if (mode === 'manual') return 'Manual';
    return 'Unknown';
  }

  private diagCopyAnnouncement(snapshot: VoiceDiagnosticsSnapshot): string {
    const cur = snapshot.currentAttempt;
    const failed = snapshot.lastFailedAttempt;
    if (!cur) {
      return 'Copied diagnostics (no voice connection yet).';
    }
    if (cur.status === 'ready') {
      if (failed && failed.attempt_index !== cur.attempt_index) {
        return this.wasEstablishedSession(failed)
          ? 'Diagnostics copied (includes current session and previous live disconnect).'
          : 'Diagnostics copied (includes current session and last failed attempt).';
      }
      if (cur.support_ref !== 'unknown') {
        return `Diagnostics copied. Support reference ${cur.support_ref}.`;
      }
      return 'Diagnostics copied. Support reference unavailable.';
    }
    if (cur.status === 'failed' && this.wasEstablishedSession(cur)) {
      return cur.support_ref === 'unknown'
        ? 'Diagnostics copied. The previous live session disconnected; no server reference was received.'
        : `Diagnostics copied for the previous live disconnect (${cur.support_ref}).`;
    }
    if (cur.support_ref === 'unknown') {
      return 'Diagnostics copied. No server reference was received before disconnect.';
    }
    return `Diagnostics copied for last failed attempt (${cur.support_ref}).`;
  }

  private readonly handleCopyDiagnostics = async (): Promise<void> => {
    const snapshot = this.voiceState.diagnostics ?? EMPTY_DIAGNOSTICS;
    const text = formatVoiceDiagnosticsText(snapshot, this.voiceState.playbackMetrics);
    const clipboard =
      typeof navigator !== 'undefined' && navigator.clipboard ? navigator.clipboard : null;

    if (clipboard && typeof clipboard.writeText === 'function') {
      try {
        await clipboard.writeText(text);
        this.clipboardFallbackText = null;
        this.copyFeedback = 'copied';
        this.diagLiveText = this.diagCopyAnnouncement(snapshot);
        if (this.copyFeedbackTimer !== null) clearTimeout(this.copyFeedbackTimer);
        this.copyFeedbackTimer = setTimeout(() => {
          this.copyFeedback = 'idle';
          this.copyFeedbackTimer = null;
        }, 2000);
        return;
      } catch {
        // Fall through to manual-copy recovery panel.
      }
    }

    this.copyFeedback = 'idle';
    this.clipboardFallbackText = text;
    this.diagLiveText =
      'Clipboard unavailable. Diagnostics text is selected below for manual copy.';
    await this.updateComplete;
    const textarea = this.renderRoot.querySelector<HTMLTextAreaElement>(
      '[data-diag-fallback-textarea]'
    );
    if (textarea) {
      textarea.focus();
      textarea.select();
    }
  };

  private readonly closeClipboardFallback = async (): Promise<void> => {
    if (this.clipboardFallbackText === null) return;
    this.clipboardFallbackText = null;
    await this.updateComplete;
    const btn = this.renderRoot.querySelector<HTMLButtonElement>('[data-copy-diagnostics]');
    btn?.focus();
  };

  private readonly handleFallbackKeydown = (e: KeyboardEvent): void => {
    if (e.key === 'Escape') {
      e.preventDefault();
      void this.closeClipboardFallback();
    }
  };

  private renderDiagSummaryLine(snapshot: VoiceDiagnosticsSnapshot): string {
    const cur = snapshot.currentAttempt;
    if (!cur) {
      return `Ref: none yet · Mode: ${this.formatModeLabel(snapshot.activation_mode)} · Status: Idle`;
    }
    if (cur.status === 'ready') {
      const refText = cur.support_ref !== 'unknown' ? cur.support_ref : 'unavailable';
      return `Ref: ${refText} · Mode: ${this.formatModeLabel(cur.activation_mode)} · Status: Connected`;
    }
    if (cur.status === 'connecting') {
      return `Ref: pending · Mode: ${this.formatModeLabel(cur.activation_mode)} · Status: Connecting`;
    }
    if (cur.status === 'failed' && this.wasEstablishedSession(cur)) {
      const ref = cur.support_ref !== 'unknown' ? cur.support_ref : 'unavailable';
      return `Ref: ${ref} · Disconnected after session was ready: ${cur.close_reason ?? 'unknown'} (code ${cur.ws_close_code ?? 'unknown'})`;
    }
    if (cur.support_ref === 'unknown') {
      return `Ref: unavailable (disconnected before ready) · Code: ${cur.ws_close_code ?? 'unknown'} · Side: ${cur.initiating_side ?? 'unknown'}`;
    }
    if (cur.status === 'failed') {
      return `Ref: ${cur.support_ref} · Last failure: ${cur.close_reason ?? 'unknown'} (code ${cur.ws_close_code ?? 'unknown'})`;
    }
    return `Ref: ${cur.support_ref} · Mode: ${this.formatModeLabel(cur.activation_mode)} · Status: Disconnected`;
  }

  private renderLastFailedSummary(failed: VoiceDiagnosticsAttempt): string {
    const refText = failed.support_ref !== 'unknown' ? failed.support_ref : 'unavailable';
    const parts = [
      `Ref: ${refText}`,
      `Reason: ${failed.close_reason ?? 'unknown'}`,
      `Code: ${failed.ws_close_code ?? 'unknown'}`,
      `Side: ${failed.initiating_side ?? 'unknown'}`,
    ];
    if (failed.latest_stage) {
      parts.push(`Stage: ${failed.latest_stage.stage} (${failed.latest_stage.elapsed_ms}ms)`);
    }
    return parts.join(' · ');
  }

  private renderDiagnosticsDisclosure(snapshot: VoiceDiagnosticsSnapshot): TemplateResult {
    const cur = snapshot.currentAttempt;
    const failed = snapshot.lastFailedAttempt;
    const showSeparateLastFailed =
      failed !== null && (cur === null || failed.attempt_index !== cur.attempt_index);

    return html`
      <details class="diag-disclosure" data-diag-disclosure>
        <summary>Diagnostics details</summary>
        <div class="diag-details-body">
          <p class="diag-summary-line" data-diag-summary>${this.renderDiagSummaryLine(snapshot)}</p>
          ${cur
            ? html`
                <dl class="diag-grid">
                  <dt>Support ref</dt>
                  <dd data-diag-ref>
                    ${cur.support_ref !== 'unknown'
                      ? cur.support_ref
                      : 'unavailable (early disconnect or older server)'}
                  </dd>
                  <dt>Provider</dt>
                  <dd>${cur.provider_family}</dd>
                  <dt>Mode</dt>
                  <dd>
                    ${this.formatModeLabel(cur.activation_mode)} (auto-turns:
                    req=${cur.auto_turns.requested}, off=${cur.auto_turns.offered},
                    grant=${cur.auto_turns.granted})
                  </dd>
                  <dt>Latest stage</dt>
                  <dd>
                    ${cur.latest_stage
                      ? `${cur.latest_stage.stage} (${cur.latest_stage.outcome}, ${cur.latest_stage.elapsed_ms}ms)`
                      : 'none'}
                  </dd>
                  <dt>Timings (ms)</dt>
                  <dd>
                    connect=${formatDiagTiming(cur.timings.connect)},
                    mic_to_frame=${formatDiagTiming(cur.timings.mic_to_frame)},
                    card_render=${formatDiagTiming(cur.timings.card_render)}
                  </dd>
                  <dt>Playback</dt>
                  <dd>Cue: ${cur.browser_cue_playback} · Reply: ${cur.browser_reply_playback}</dd>
                  ${cur.speech_failed_reason
                    ? html`
                        <dt>Speech failed</dt>
                        <dd>${cur.speech_failed_reason}</dd>
                      `
                    : nothing}
                  ${cur.recoverable_errors.length > 0
                    ? html`
                        <dt>Recoverable errors</dt>
                        <dd>
                          ${cur.recoverable_errors
                            .map((e) => `${e.error_code} (ws_closed=false, ${e.elapsed_ms}ms)`)
                            .join(', ')}
                        </dd>
                      `
                    : nothing}
                  ${cur.approx_client_utc
                    ? html`
                        <dt>Approx UTC</dt>
                        <dd>${cur.approx_client_utc} (approx_for_log_search_only)</dd>
                      `
                    : nothing}
                </dl>
              `
            : nothing}
          ${showSeparateLastFailed
            ? html`
                <div class="diag-last-failed" data-diag-last-failed>
                  <strong
                    >${this.wasEstablishedSession(failed)
                      ? 'Last disconnect (after session was ready):'
                      : 'Last failed attempt:'}</strong
                  >
                  ${this.renderLastFailedSummary(failed)}
                </div>
              `
            : nothing}
        </div>
      </details>
    `;
  }

  private async handleToolbarStop(event?: Event): Promise<void> {
    const btn = event?.currentTarget instanceof HTMLElement ? event.currentTarget : null;
    const hadFocus =
      btn !== null && (this.shadowRoot?.activeElement === btn || document.activeElement === btn);
    const ctrl = this.activeController();
    const hadPlayback = this.voiceState.playbackActive;
    ctrl.stopPlayback('user_stop');
    ctrl.stopAllCardAndCheckingActivity('user_stop', hadPlayback);
    if (hadFocus && btn) {
      await this.restoreFocusAfterStop(btn, '[data-voice-strip-mute]');
    }
  }

  override render(): TemplateResult {
    const { error, connectionState, memoryStatus, memoryProposals, memoryAnnouncement } =
      this.voiceState;
    const diagnostics = this.voiceState.diagnostics ?? EMPTY_DIAGNOSTICS;
    const failedAttempt = diagnostics.lastFailedAttempt;
    const liveDisconnected = this.liveDisconnectedAttempt();
    const currentFailed =
      connectionState !== 'connected' &&
      failedAttempt !== null &&
      diagnostics.currentAttempt?.attempt_index === failedAttempt.attempt_index;
    const continuityDegraded = this.voiceState.continuityDegraded === true;
    const playbackOwner = this.voiceState.playbackOwner !== false;
    const playbackActiveElsewhere = this.voiceState.playbackActiveElsewhere === true;
    const deviceMuted = this.proactiveState.muted === true;
    const showPlaybackPill =
      !continuityDegraded &&
      ((connectionState === 'connected' && this.voiceState.continuityGranted) ||
        playbackActiveElsewhere);
    const showListenHere =
      (showPlaybackPill && !playbackOwner) ||
      (connectionState === 'connected' &&
        this.proactiveState.allowAnnouncements &&
        !this.proactiveState.muted &&
        this.proactiveState.playbackOwnerElsewhere);

    return html`
      <div class="sr-only" role="status" aria-live="polite" data-voice-memory-live-region>
        ${memoryAnnouncement}
      </div>
      <div
        class="sr-only"
        role="status"
        aria-live="polite"
        aria-atomic="true"
        data-playback-lease-announcer
      >
        ${this.voiceState.playbackLeaseAnnouncement ?? ''}
      </div>

      <div class="voice-layout" data-mid-speech-underruns=${this.voiceState.midSpeechUnderruns}>
        <section class="voice-card voice-card--compact" aria-label="Voice status">
          ${this.renderControls(showListenHere, diagnostics)}
          ${showPlaybackPill || memoryStatus?.state === 'paused'
            ? html`
                <div class="status-pills" style="margin-top: 0.5rem;">
                  ${showPlaybackPill
                    ? html`
                        <span
                          class="playback-pill"
                          data-playback-pill
                          data-playback-owner=${playbackOwner ? 'true' : 'false'}
                          data-playback-elsewhere=${playbackActiveElsewhere ? 'true' : 'false'}
                          data-playback-muted=${deviceMuted ? 'true' : 'false'}
                          tabindex="-1"
                        >
                          <sl-icon
                            name=${playbackOwner && !deviceMuted ? 'volume-up' : 'volume-mute'}
                            aria-hidden="true"
                          ></sl-icon>
                          ${playbackOwner
                            ? deviceMuted
                              ? 'Auto-play muted · Play available'
                              : 'Audio active on this tab'
                            : playbackActiveElsewhere
                              ? 'Another tab or device has audio control'
                              : 'Audio not active on this tab'}
                        </span>
                      `
                    : nothing}
                  ${memoryStatus?.state === 'paused'
                    ? html`<span class="memory-pill" data-memory-status="paused"
                        >Memory paused</span
                      >`
                    : nothing}
                </div>
              `
            : nothing}
          ${this.voiceState.spokenUnsupportedNotice
            ? html`
                <p class="scoped-warning" data-spoken-unsupported-notice role="status">
                  ${this.voiceState.spokenUnsupportedNotice}
                </p>
              `
            : nothing}
          ${this.voiceState.spokenSendUnavailableNotice
            ? html`
                <p class="scoped-warning" data-spoken-send-unavailable-notice role="status">
                  ${this.voiceState.spokenSendUnavailableNotice}
                </p>
              `
            : nothing}
          ${this.sourceRefUnavailableNotice
            ? html`
                <p class="scoped-warning" data-source-ref-unavailable-notice role="status">
                  ${this.sourceRefUnavailableNotice}
                </p>
              `
            : nothing}
          ${this.pendingChatNavConfirm
            ? html`
                <div
                  class="chat-nav-confirm"
                  role="alertdialog"
                  aria-label="Leave Live for chat"
                  data-chat-nav-confirm
                  @keydown=${(e: KeyboardEvent): void => {
                    if (e.key === 'Escape') {
                      e.preventDefault();
                      this.cancelChatNavConfirm();
                    }
                  }}
                >
                  <span>Opening chat stops Live and clears these captions.</span>
                  <div class="chat-nav-confirm-actions">
                    <button
                      type="button"
                      class="secondary-button"
                      data-chat-nav-continue
                      @click=${(): void => this.confirmChatNav()}
                    >
                      Continue to chat
                    </button>
                    <button
                      type="button"
                      class="secondary-button"
                      data-chat-nav-cancel
                      @click=${(): void => this.cancelChatNavConfirm()}
                    >
                      Stay in Live
                    </button>
                  </div>
                </div>
              `
            : nothing}
          ${this.accessCheckNeeded()
            ? html`
                <div
                  class="scoped-warning diag-failed-warning"
                  role="status"
                  data-live-disconnected
                  data-access-check
                >
                  ${RECONNECT_PREFLIGHT_COPY}
                </div>
              `
            : liveDisconnected
              ? html`
                  <div
                    class="scoped-warning diag-failed-warning"
                    role="status"
                    data-live-disconnected
                    data-attempt-index=${liveDisconnected.attempt_index}
                  >
                    Live disconnected. Use Reconnect when you are ready; details are in Options →
                    Diagnostics.
                  </div>
                `
              : failedAttempt && currentFailed && !this.wasEstablishedSession(failedAttempt)
                ? html`
                    <div
                      class="scoped-warning diag-failed-warning"
                      role="status"
                      data-diag-failed-warning
                      data-attempt-index=${failedAttempt.attempt_index}
                    >
                      Last failed attempt: ${failedAttempt.close_reason ?? 'unknown'} (code
                      ${failedAttempt.ws_close_code ?? 'unknown'}) ·
                      ${failedAttempt.support_ref !== 'unknown'
                        ? `Ref: ${failedAttempt.support_ref}`
                        : 'Ref: unavailable'}
                    </div>
                  `
                : nothing}
          ${this.clipboardFallbackText !== null
            ? html`
                <div
                  class="diag-fallback-panel"
                  role="region"
                  aria-label="Diagnostics text"
                  data-diag-fallback
                  @keydown=${this.handleFallbackKeydown}
                >
                  <div class="diag-fallback-header">
                    <span>Clipboard unavailable. Copy diagnostics text below:</span>
                    <button
                      type="button"
                      class="secondary-button"
                      data-diag-fallback-close
                      @click=${this.closeClipboardFallback}
                    >
                      Close
                    </button>
                  </div>
                  <textarea
                    class="diag-fallback-textarea"
                    readonly
                    rows="6"
                    aria-label="Diagnostics text"
                    data-diag-fallback-textarea
                    .value=${this.clipboardFallbackText}
                  ></textarea>
                </div>
              `
            : nothing}

          <div
            class="sr-only"
            role="status"
            aria-live="polite"
            aria-atomic="true"
            data-diag-announcer
          >
            ${this.diagLiveText}
          </div>
          ${this.debugTranscriptEnabled && this.debugTranscriptPanelLoaded
            ? html`
                <scion-voice-debug-transcript-panel
                  .voiceController=${this.activeController()}
                  .voiceState=${this.voiceState}
                ></scion-voice-debug-transcript-panel>
              `
            : nothing}
        </section>

        ${memoryStatus?.state === 'unavailable'
          ? html`
              <div class="error-banner" role="alert" data-memory-status="unavailable">
                <span>
                  Saved memory is unavailable right now. This session is running without saved
                  memory.
                </span>
              </div>
            `
          : memoryStatus?.state === 'degraded_slow'
            ? html`
                <div class="memory-banner" role="status" data-memory-status="degraded_slow">
                  <span>
                    Memory took too long to load. This session is running without saved memory.
                  </span>
                  <button
                    type="button"
                    class="memory-btn"
                    data-retry-memory
                    ?disabled=${memoryStatus.retrying}
                    @click=${(): void => this.activeController().retryMemory()}
                  >
                    ${memoryStatus.retrying ? 'Retrying…' : 'Retry memory'}
                  </button>
                </div>
              `
            : nothing}
        ${memoryProposals.length > 0
          ? html`
              <section class="voice-card" aria-label="Memory save previews">
                <div class="memory-proposal-list">
                  ${memoryProposals.map((view) => this.renderMemoryProposalCard(view))}
                </div>
              </section>
            `
          : nothing}
        ${continuityDegraded
          ? html`
              <div class="error-banner" role="alert" data-continuity-degraded="true">
                <sl-icon name="exclamation-triangle" aria-hidden="true"></sl-icon>
                <span>${CONTINUITY_STORAGE_UNAVAILABLE_COPY}</span>
              </div>
            `
          : nothing}
        ${this.voiceState.duplicateSendWarning
          ? html`
              <div
                class="scoped-warning continuity-dup-warning"
                role="alert"
                data-duplicate-send-warning="true"
              >
                <sl-icon name="exclamation-triangle" aria-hidden="true"></sl-icon>
                <span>${CONTINUITY_DUPLICATE_WARNING_COPY}</span>
              </div>
            `
          : nothing}
        ${error &&
        !(continuityDegraded && error.message === CONTINUITY_STORAGE_UNAVAILABLE_COPY) &&
        !(liveDisconnected && error.message === CONNECTION_LOST_IDLE_MESSAGE) &&
        !(this.accessCheckNeeded() && error.message === RECONNECT_PREFLIGHT_COPY)
          ? html`
              <div class="error-banner" role="alert" data-error-kind=${error.kind}>
                <span
                  >${error.message === CONNECTION_LOST_IDLE_MESSAGE && this.reconnectControlShown()
                    ? CONNECTION_LOST_RECONNECT_MESSAGE
                    : error.message}</span
                >
                ${error.providerUnconfigured && this.pageData?.user?.role === 'admin'
                  ? html`<a class="card-link" href="/admin/voice" data-admin-voice-link
                      >Open Voice settings</a
                    >`
                  : nothing}
              </div>
            `
          : !continuityDegraded && this.activeTransientToast
            ? html`
                <div class="voice-transient-toast" data-voice-transient-toast>
                  <span role="status" aria-live="polite" data-mic-off-notice
                    >${this.activeTransientToast}</span
                  >
                  <button
                    type="button"
                    class="secondary-button reply-list-btn"
                    data-dismiss-transient-toast
                    @click=${(): void => this.clearTransientToast()}
                  >
                    Dismiss
                  </button>
                </div>
              `
            : nothing}
        ${this.voiceState.recallFocusGranted &&
        (this.voiceState.focusedMessageId || this.voiceState.focusNotice)
          ? html`<div class="focus-bar" data-focus-bar>
              ${this.voiceState.focusedMessageId
                ? html`<span>${this.focusLabel()}</span>
                    <button
                      type="button"
                      class="secondary-button"
                      data-clear-focus-bar
                      @click=${(): void => this.activeController().clearFocus()}
                    >
                      Clear
                    </button>`
                : html`<span role="status" aria-live="polite">${this.voiceState.focusNotice}</span>
                    <button
                      type="button"
                      class="secondary-button"
                      data-dismiss-focus-notice
                      @click=${(): void => this.activeController().clearFocus()}
                    >
                      Dismiss
                    </button>`}
            </div>`
          : nothing}
        <div
          class="sr-only"
          role="status"
          aria-live="polite"
          aria-atomic="true"
          data-voice-announcer
        >
          ${this.announcement}
        </div>

        <div
          class="sr-only"
          role="status"
          aria-live="polite"
          aria-atomic="true"
          data-card-play-announcer
        >
          ${this.cardPlayLiveText}
        </div>

        <div class="voice-card">${this.renderInteractionsSection()}</div>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-voice': ScionPageVoice;
  }
}
