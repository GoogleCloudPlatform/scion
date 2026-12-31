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
 * WebSocket transport client for GET /api/v1/voice/ws (ptone/scion#12199).
 *
 * Handles same-origin URL construction (zero query parameters), subprotocol
 * negotiation (['scion.voice.v1.feed', 'scion.voice.v1']), v1 handshake
 * (session.hello -> session.ready),
 * epoch/generation fencing, credit-window playback.ack pacing, and close-code
 * classification. Never silently reconnects or restarts microphone capture.
 */

import { browserPath } from './navigation.js';
import {
  DEBUG_TRANSCRIPT_CAPABILITY,
  DEBUG_TRANSCRIPT_STATE_TYPE,
  type DebugPlaybackStatusFrame,
} from './voice-debug-transcript-contract.js';
import {
  DEFAULT_CREDIT_WINDOW_FRAMES,
  FrameFlags,
  FrameKind,
  VOICE_PROTOCOL_VERSION,
  VOICE_WS_EXT_SUBPROTOCOL,
  VOICE_WS_EXT_SUBPROTOCOLS,
  VOICE_WS_SUBPROTOCOLS,
  decodeAudioFrame,
  decodeServerMessage,
  defaultAudioFormat,
  encodeAudioFrame,
  encodeClientMessage,
  type AudioFormat,
  type AudioFrame,
  type CardActionKind,
  type ClientVoiceMessage,
  type InputDisposition,
  type InputEndReason,
  type InputTrigger,
  type PlaybackAckStatus,
  type PlaybackClaimAction,
  type PlaybackCursor,
  type PresenceState,
  type RenditionKind,
  type ServerVoiceMessage,
  type SessionCloseCode,
  type SessionErrorCode,
  type SessionReadyMessage,
  type SilenceScope,
  type ToolResultMessage,
  type VoiceSessionCapability,
} from './voice-protocol.js';
import type { VoiceConnectionState, VoiceMicState } from './voice-events.js';

export type { VoiceConnectionState };

export interface VoiceCloseErrorContext {
  readonly code: SessionErrorCode;
  readonly preReady: boolean;
}

export interface VoiceCloseInfo {
  readonly code: number;
  readonly reason: string;
  readonly protocolCode?: SessionCloseCode | undefined;
  readonly errorCode?: SessionErrorCode | undefined;
  readonly terminal: boolean;
  readonly userMessage: string;
  /**
   * True only for an idle_timeout close that interrupted no work: no in-flight
   * turn, no uncertain delivery and no unsent capture. An error already shown
   * by the controller is kept regardless.
   */
  readonly ordinaryIdle?: boolean;
  /** Optional additive support_ref observed before close (diag_v1). */
  readonly supportRef?: string | undefined;
  /** Optional additive safe close_reason enum observed before close (diag_v1). */
  readonly closeReason?: string | undefined;
  /** Best-effort initiating side attribution for diagnostics. */
  readonly initiatingSide?: 'server' | 'client' | 'network' | 'unknown' | undefined;
}

/**
 * Outbound turn state at the moment the transport closed. Precedence when
 * several apply: uncertain, then unsent, then accepted, then idle.
 */
export interface VoiceTurnState {
  /** A committed turn has no tool.result receipt yet; delivery is unknown. */
  readonly uncertainCommit: boolean;
  /** Active, uncommitted outbound capture that never reached the server. */
  readonly unsentCapture: boolean;
  /** The most recent committed turn has an accepted receipt. */
  readonly acceptedReceipt: boolean;
  /** True only when the "continuity" capability was active and not degraded (C2). */
  readonly continuityActive?: boolean;
}

export interface VoiceWSClientCallbacks {
  getTurnState?: () => VoiceTurnState;
  onStateChange?: (state: VoiceConnectionState) => void;
  onConnectAttempt?: (meta: {
    resumed: boolean;
    requestedCapabilities: readonly VoiceSessionCapability[];
  }) => void;
  onHelloSent?: (meta: {
    subprotocol: string;
    resumed: boolean;
    requestedCapabilities: readonly VoiceSessionCapability[];
  }) => void;
  onReady?: (ready: SessionReadyMessage) => void;
  onControlMessage?: (msg: ServerVoiceMessage) => void;
  onPlaybackFrame?: (frame: AudioFrame) => void;
  onClose?: (info: VoiceCloseInfo) => void;
  onProtocolError?: (error: Error) => void;
  /**
   * Raw, unvalidated `debug.transcript.state` payload, delivered before generic
   * validation. `granted` is false when debug_transcript_v1 was not negotiated.
   */
  onDebugTranscriptState?: (raw: unknown, granted: boolean, readyEpoch: number) => void;
}

export type WebSocketFactory = (url: string, protocols: string[]) => WebSocket;

export interface ContinuityHelloParams {
  readonly continuation_id?: string | undefined;
  readonly device_id?: string | undefined;
  readonly installation_id?: string | undefined;
  readonly claim_playback?: boolean | undefined;
  readonly visible?: boolean | undefined;
  readonly audio_ready?: boolean | undefined;
}

export interface VoiceWSClientOptions {
  readonly wsFactory?: WebSocketFactory;
  readonly url?: string;
  readonly requestedCreditWindow?: number;
  readonly preferredAudio?: AudioFormat;
  /** Session capabilities to request in session.hello; evaluated at each connect. */
  readonly getCapabilities?: () => VoiceSessionCapability[];
  /** Additive continuity hello fields evaluated on open when scion.voice.v1.ext is negotiated. */
  readonly getContinuityHello?: () => ContinuityHelloParams | undefined;
}

/** Builds the same-origin WebSocket URL for GET /api/v1/voice/ws with zero query params. */
export function buildVoiceWebSocketUrl(origin?: string): string {
  const baseOrigin =
    origin ?? (typeof window !== 'undefined' ? window.location.origin : 'http://localhost');
  const url = new URL(browserPath('/api/v1/voice/ws'), baseOrigin);
  url.protocol = url.protocol === 'https:' ? 'wss:' : 'ws:';
  url.search = '';
  url.hash = '';
  return url.toString();
}

const POLICY_CLOSE_FALLBACK_MESSAGE = 'Voice connection closed by server policy.';
const PROVIDER_UNCONFIGURED_MESSAGE =
  'Voice Mode is not configured on this server. Ask an administrator to configure a voice provider.';
const CONFIG_CHANGED_MESSAGE = 'Voice settings changed. Select the microphone to reconnect.';
const CONFIG_CHANGED_UNCERTAIN_MESSAGE =
  'Voice settings changed. Select the microphone to reconnect. Check the receipt panel before retrying.';
const GENERIC_GOING_AWAY_IDLE_MESSAGE =
  'Voice session disconnected. Select the microphone to reconnect.';
const SESSION_NOT_FOUND_MESSAGE =
  'Your previous voice session expired. Use the toolbar microphone to start a new session.';
export const IDLE_TIMEOUT_IN_FLIGHT_TURN_REASON = 'idle_timeout_in_flight_turn';
const IDLE_TIMEOUT_IN_FLIGHT_TURN_MESSAGE =
  'Voice session timed out while a request was still in progress. Check the receipt before retrying; use the toolbar microphone to start again.';

const CONNECTION_LOST_UNCERTAIN_MESSAGE =
  'Voice connection lost while a message was being sent. Check the receipt panel to confirm delivery before trying again.';
const CONNECTION_LOST_UNCERTAIN_CONTINUITY_MESSAGE =
  'Voice connection lost while a message was being sent. Checking delivery…';
const CONNECTION_LOST_UNSENT_MESSAGE =
  'Voice connection lost. Pending outbound audio was discarded. Use the toolbar microphone to try again.';
const CONNECTION_LOST_ACCEPTED_MESSAGE =
  'Voice connection lost. Your last message was already sent and its receipt is kept; there is no need to resend. Use the toolbar microphone to talk again.';
export const CONNECTION_LOST_IDLE_MESSAGE =
  'Voice connection lost. Use the toolbar microphone to talk again.';
/**
 * Idle connection-lost copy for surfaces that render a Reconnect control
 * (/voice). Surfaces without one keep CONNECTION_LOST_IDLE_MESSAGE.
 */
export const CONNECTION_LOST_RECONNECT_MESSAGE =
  'Voice connection lost. Select Reconnect to receive replies with the mic off.';

function formatConnectionLostMessage(turn: VoiceTurnState | undefined): string {
  if (turn?.uncertainCommit) {
    return turn.continuityActive
      ? CONNECTION_LOST_UNCERTAIN_CONTINUITY_MESSAGE
      : CONNECTION_LOST_UNCERTAIN_MESSAGE;
  }
  if (turn?.unsentCapture) return CONNECTION_LOST_UNSENT_MESSAGE;
  if (turn?.acceptedReceipt) return CONNECTION_LOST_ACCEPTED_MESSAGE;
  return CONNECTION_LOST_IDLE_MESSAGE;
}

export interface FormatSessionErrorOptions {
  readonly preReady?: boolean;
  readonly stage?: string | undefined;
  readonly hasCommittedReceipt?: boolean;
  readonly uncertainCommit?: boolean;
}

/**
 * Reports whether an authoritative committed (outcome === 'accepted' with a
 * non-empty message_id) tool.result receipt exists for the given request_id.
 */
export function hasMatchingCommittedReceipt(
  requestId: string | undefined,
  receipts: readonly ToolResultMessage[] | undefined
): boolean {
  if (!requestId || !receipts || receipts.length === 0) {
    return false;
  }
  return receipts.some(
    (r) =>
      r.request_id === requestId &&
      r.outcome === 'accepted' &&
      typeof r.message_id === 'string' &&
      r.message_id.trim().length > 0
  );
}

function formatPostReadyProviderErrorMessage(
  stage: string | undefined,
  hasCommittedReceipt: boolean
): string {
  switch (stage) {
    case 'commit':
      return 'Voice continuity storage is temporarily unavailable. Nothing was sent; please try again once storage recovers.';
    case 'planning':
      return "Couldn't process your voice request. Nothing was sent; please try again.";
    case 'dispatch':
      return "Couldn't confirm message delivery. Check the receipt panel before trying again.";
    case 'receipt_response':
      return hasCommittedReceipt
        ? "Your message was already sent, but the voice confirmation couldn't be generated. Check the receipt panel for details."
        : "Couldn't generate the voice confirmation. Check the receipt panel for the delivery outcome.";
    case 'speech_synthesis':
      return hasCommittedReceipt
        ? 'Your message was already sent, but audio playback failed. Check the receipt panel for details.'
        : 'Unable to play the voice response. Check the receipt or reply panel instead.';
    case 'turn_busy':
      return 'Another voice request is already in progress. Wait a moment and try again.';
    default:
      return 'Voice provider encountered an error. Please try again.';
  }
}

/** Maps a protocol session.error code to a safe, concise user-facing message without exposing raw server details. */
export function formatSessionErrorMessage(
  code: SessionErrorCode,
  options: FormatSessionErrorOptions = {}
): string {
  switch (code) {
    case 'provider_error':
      return options.preReady
        ? PROVIDER_UNCONFIGURED_MESSAGE
        : formatPostReadyProviderErrorMessage(options.stage, Boolean(options.hasCommittedReceipt));
    case 'voice_config_changed':
      return options.uncertainCommit ? CONFIG_CHANGED_UNCERTAIN_MESSAGE : CONFIG_CHANGED_MESSAGE;
    case 'session_not_found':
      return SESSION_NOT_FOUND_MESSAGE;
    case 'experiment_disabled':
      return 'Voice Mode is currently disabled by your administrator.';
    case 'forbidden':
      return 'Voice Mode is unavailable for this account.';
    case 'unauthorized':
      return 'Your session expired or was revoked. Sign in again to use Voice Mode.';
    case 'speech_failed':
      return 'Unable to play the voice response. Check the text reply card instead.';
    case 'storage_unavailable':
      return 'Voice continuity storage is temporarily unavailable. Sending messages and automatic audio playback are paused until storage recovers.';
    case 'playback_lease_lost':
      return 'Audio playback stopped on this tab.';
    case 'ack_failed':
      return 'Unable to save reply dismissal. Please try again.';
    case 'idle_timeout':
      return 'Voice session timed out while idle. Use the toolbar microphone to talk again.';
    case 'policy_violation':
      return POLICY_CLOSE_FALLBACK_MESSAGE;
    case 'unsupported_version':
      return 'Voice Mode protocol version is not supported by this server. Refresh the page and try again.';
    case 'invalid_message':
    case 'stale_epoch':
    case 'stale_generation':
    case 'not_reconciled':
    case 'credit_exceeded':
      return 'Voice session encountered a protocol error. Use the toolbar microphone to try again.';
    default:
      return 'Voice Mode encountered an error. Please try again.';
  }
}

function parseKnownPolicyCloseReason(reason: string): SessionErrorCode | undefined {
  switch (reason) {
    case 'provider_error':
    case 'session_not_found':
      return reason;
    default:
      return undefined;
  }
}

/** Classifies a WebSocket close code and optional protocol close or setup error context. */
export function classifyVoiceClose(
  code: number,
  reason: string,
  protocolCode?: SessionCloseCode,
  errorContext?: VoiceCloseErrorContext,
  protocolReason?: string,
  turnState?: VoiceTurnState
): VoiceCloseInfo {
  switch (code) {
    case 4401:
      return {
        code,
        reason,
        protocolCode,
        terminal: true,
        userMessage: 'Your session expired or was revoked. Sign in again to use Voice Mode.',
      };
    case 4403:
      return {
        code,
        reason,
        protocolCode,
        terminal: true,
        userMessage: 'Voice Mode is unavailable for this account.',
      };
    case 4404:
      return {
        code,
        reason,
        protocolCode,
        terminal: true,
        userMessage: 'Voice Mode is currently disabled by your administrator.',
      };
    case 1001: {
      if (errorContext?.code === 'voice_config_changed' || reason === 'voice_config_changed') {
        return {
          code,
          reason,
          protocolCode,
          errorCode: 'voice_config_changed',
          terminal: false,
          userMessage: turnState?.uncertainCommit
            ? CONFIG_CHANGED_UNCERTAIN_MESSAGE
            : CONFIG_CHANGED_MESSAGE,
        };
      }
      const hasInFlightTurn = Boolean(
        turnState?.uncertainCommit || turnState?.unsentCapture || turnState?.acceptedReceipt
      );
      return {
        code,
        reason,
        protocolCode,
        terminal: false,
        userMessage: hasInFlightTurn
          ? formatConnectionLostMessage(turnState)
          : GENERIC_GOING_AWAY_IDLE_MESSAGE,
      };
    }
    case 1002:
      return {
        code,
        reason,
        protocolCode,
        terminal: true,
        userMessage: 'Voice connection closed due to a protocol error.',
      };
    case 1008: {
      const effectiveErrorCode = errorContext?.code ?? parseKnownPolicyCloseReason(reason);
      if (effectiveErrorCode === 'provider_error' && (errorContext?.preReady ?? true)) {
        return {
          code,
          reason,
          protocolCode,
          errorCode: effectiveErrorCode,
          terminal: true,
          userMessage: PROVIDER_UNCONFIGURED_MESSAGE,
        };
      }
      if (effectiveErrorCode === 'session_not_found') {
        return {
          code,
          reason,
          protocolCode,
          errorCode: effectiveErrorCode,
          terminal: false,
          userMessage: SESSION_NOT_FOUND_MESSAGE,
        };
      }
      return {
        code,
        reason,
        protocolCode,
        ...(effectiveErrorCode ? { errorCode: effectiveErrorCode } : {}),
        terminal: true,
        userMessage: POLICY_CLOSE_FALLBACK_MESSAGE,
      };
    }
    case 1009:
      return {
        code,
        reason,
        protocolCode,
        terminal: true,
        userMessage: 'Voice connection closed because a message exceeded the size limit.',
      };
    case 1000:
      if (protocolCode === 'superseded') {
        return {
          code,
          reason,
          protocolCode,
          terminal: true,
          userMessage: 'Voice session was taken over by another tab or device.',
        };
      }
      if (protocolCode === 'client_exit' || protocolCode === 'normal') {
        return {
          code,
          reason,
          protocolCode,
          terminal: true,
          userMessage: 'Voice session disconnected.',
        };
      }
      if (protocolCode === 'idle_timeout' || reason === IDLE_TIMEOUT_IN_FLIGHT_TURN_REASON) {
        const uncertainOrUnsent = Boolean(turnState?.uncertainCommit || turnState?.unsentCapture);
        const interruptedInFlightTurn =
          protocolReason === IDLE_TIMEOUT_IN_FLIGHT_TURN_REASON ||
          reason === IDLE_TIMEOUT_IN_FLIGHT_TURN_REASON;
        return {
          code,
          reason,
          protocolCode: protocolCode ?? 'idle_timeout',
          terminal: false,
          userMessage: interruptedInFlightTurn
            ? IDLE_TIMEOUT_IN_FLIGHT_TURN_MESSAGE
            : uncertainOrUnsent
              ? formatConnectionLostMessage(turnState)
              : 'Voice session timed out while idle. Use the toolbar microphone to talk again.',
          ...(!interruptedInFlightTurn && !uncertainOrUnsent ? { ordinaryIdle: true } : {}),
        };
      }
      return {
        code,
        reason,
        protocolCode,
        terminal: false,
        userMessage: 'Voice session closed. Use the toolbar microphone to talk again.',
      };
    default:
      return {
        code,
        reason,
        protocolCode,
        terminal: false,
        userMessage: formatConnectionLostMessage(turnState),
      };
  }
}

const MAX_CREDIT_BATCH = 4;

/**
 * Progress-ack batch size for a negotiated credit window W: clamp(floor(W/2), 1, 4).
 * A fixed batch of 4 never fires for W < 4 (the Hub stops sending after W frames and
 * no progress ack frees credit), so small grants shrink the batch instead of deadlocking.
 */
export function ackBatchSizeForWindow(window: number): number {
  const w = Number.isFinite(window) ? Math.floor(window) : 0;
  return Math.min(MAX_CREDIT_BATCH, Math.max(1, Math.floor(w / 2)));
}

/**
 * Requested playback credit window. Acks are batched every
 * ackBatchSizeForWindow(window) rendered frames, so when an ack leaves the browser
 * (window - batch) frames remain queued: 8 frames (160 ms) at the Hub default of 12,
 * 60 frames (1.2 s) at 64 (the Hub maximum). Playback still starts immediately.
 */
export const PREFERRED_CREDIT_WINDOW_FRAMES = 64;

/** Cheap pre-validation peek: true only for JSON objects typed `debug.transcript.state`. */
function peekDebugTranscriptState(data: string): { matched: boolean; raw?: unknown } {
  if (!data.includes(DEBUG_TRANSCRIPT_STATE_TYPE)) return { matched: false };
  try {
    const raw: unknown = JSON.parse(data);
    if (
      typeof raw === 'object' &&
      raw !== null &&
      (raw as Record<string, unknown>).type === DEBUG_TRANSCRIPT_STATE_TYPE
    ) {
      return { matched: true, raw };
    }
  } catch {
    // Not JSON: the generic decoder reports the protocol error.
  }
  return { matched: false };
}

export class VoiceWSClient {
  private readonly callbacks: VoiceWSClientCallbacks;
  private readonly wsFactory: WebSocketFactory;
  private readonly explicitUrl?: string | undefined;
  private readonly requestedCreditWindow: number;
  private readonly preferredAudio: AudioFormat;

  private ws: WebSocket | null = null;
  private state: VoiceConnectionState = 'disconnected';
  private negotiatedSubprotocol = '';
  private sessionId: string | null = null;
  private epoch = 0;
  private negotiatedAudio: AudioFormat = defaultAudioFormat();
  private creditWindowFrames = DEFAULT_CREDIT_WINDOW_FRAMES;

  private activePlaybackId: string | null = null;
  private activePlaybackGeneration = 0;
  private pendingCreditGrant = 0;
  private lastCloseProtocolCode: SessionCloseCode | undefined;
  private lastCloseProtocolReason: string | undefined;
  private lastFatalError: VoiceCloseErrorContext | undefined;

  private readonly getCapabilities: () => VoiceSessionCapability[];
  private readonly getContinuityHello?: (() => ContinuityHelloParams | undefined) | undefined;
  private autoTurns = false;
  private continuity = false;
  private continuityDegraded = false;
  private offerStatusV1 = false;
  private playRetryV1 = false;
  private diagV1 = false;
  private catchupRecapV1 = false;
  private recapPresentAckV1 = false;
  private replyRendererV1 = false;
  private replyStateV1 = false;
  private spokenConfirm = false;
  private spokenSendVerification: boolean | null = null;
  private recall = false;
  private directAnswers = false;
  private helpCatalogV1 = false;
  private supportRef: string | null = null;
  private lastCloseReason: string | undefined;
  private clientInitiatedClose = false;
  private grantedCapabilities: string[] = [];

  private readyPromise: Promise<SessionReadyMessage> | null = null;
  private resolveReady: ((ready: SessionReadyMessage) => void) | null = null;
  private rejectReady: ((err: Error) => void) | null = null;

  private appReadinessAckSeq = 0;
  private pendingReadinessAcks = new Map<
    string,
    { resolve: (ready: boolean) => void; timer: ReturnType<typeof setTimeout> | null }
  >();

  constructor(callbacks: VoiceWSClientCallbacks, options: VoiceWSClientOptions = {}) {
    this.callbacks = callbacks;
    this.wsFactory = options.wsFactory ?? ((url, protocols) => new WebSocket(url, protocols));
    this.explicitUrl = options.url;
    this.requestedCreditWindow = options.requestedCreditWindow ?? PREFERRED_CREDIT_WINDOW_FRAMES;
    this.preferredAudio = options.preferredAudio ?? defaultAudioFormat();
    this.getCapabilities = options.getCapabilities ?? (() => ['offer_status_v1', 'diag_v1']);
    this.getContinuityHello = options.getContinuityHello;
  }

  /** True only when the Hub echoed the automatic-turns capability for the current session. */
  get autoTurnsGranted(): boolean {
    return this.autoTurns;
  }

  /** True only when the Hub echoed the continuity capability for the current session. */
  get continuityGranted(): boolean {
    return this.continuity;
  }

  /** True when the Hub reported continuity_degraded on session.ready. */
  get isContinuityDegraded(): boolean {
    return this.continuityDegraded;
  }

  /** True only when the Hub echoed the offer_status_v1 capability for the current session. */
  get offerStatusV1Granted(): boolean {
    return this.offerStatusV1;
  }

  /** True only when the Hub echoed the play_retry_v1 capability for the current session. */
  get playRetryNegotiated(): boolean {
    return this.playRetryV1;
  }

  /** True only when the Hub echoed the diag_v1 capability for the current session. */
  get diagV1Granted(): boolean {
    return this.diagV1;
  }

  /** True only when the Hub echoed the catchup_recap_v1 capability for this session. */
  get catchupRecapGranted(): boolean {
    return this.catchupRecapV1;
  }

  /** True only when the Hub granted recap_present_ack_v1 for the current epoch on ext subprotocol. */
  get recapPresentAckGranted(): boolean {
    return (
      this.recapPresentAckV1 &&
      this.catchupRecapV1 &&
      this.negotiatedSubprotocol === VOICE_WS_EXT_SUBPROTOCOL
    );
  }

  /** True only when the Hub echoed the reply_renderer_v1 capability for this session. */
  get replyRendererNegotiated(): boolean {
    return this.replyRendererV1;
  }

  /** True only when the Hub echoed reply_state_v1 in session.ready.capabilities for this session. */
  get replyStateV1Granted(): boolean {
    return this.replyStateV1;
  }

  /** True only when the Hub granted spoken_confirm_v1 for the current session. */
  get spokenConfirmGranted(): boolean {
    return this.spokenConfirm;
  }

  /** Explicit Hub report for spoken-send verification; null means unknown or not negotiated. */
  get spokenSendVerificationReported(): boolean | null {
    return this.spokenSendVerification;
  }

  /** True only when the Hub granted the recall capability for the current session. */
  get recallGranted(): boolean {
    return this.recall;
  }

  /** True only when the Hub granted the direct_answers capability for the current session. */
  get directAnswersGranted(): boolean {
    return this.directAnswers;
  }

  /** True only when the Hub granted the help_catalog_v1 capability for the current session. */
  get helpCatalogGranted(): boolean {
    return this.helpCatalogV1;
  }

  /** Opaque support reference received from the Hub (vref-...), or null if unavailable. */
  get currentSupportRef(): string | null {
    return this.supportRef;
  }

  /** True only when the Hub echoed the memory capability in session.ready.capabilities. */
  get memoryGranted(): boolean {
    return this.grantedCapabilities.includes('memory');
  }

  /** True only when the Hub echoed the recall_focus_v1 capability in session.ready.capabilities. */
  get recallFocusGranted(): boolean {
    return this.grantedCapabilities.includes('recall_focus_v1');
  }

  /** True only when the Hub echoed the proactive capability in session.ready.capabilities. */
  get proactiveGranted(): boolean {
    return this.grantedCapabilities.includes('proactive');
  }

  /**
   * True only on scion.voice.v1.ext when the Hub echoed both proactive and
   * app_readiness_v1 for this session. No app.readiness is sent otherwise.
   */
  get appReadinessGranted(): boolean {
    return (
      this.negotiatedSubprotocol === VOICE_WS_EXT_SUBPROTOCOL &&
      this.grantedCapabilities.includes('proactive') &&
      this.grantedCapabilities.includes('app_readiness_v1')
    );
  }

  /**
   * True only on scion.voice.v1.ext when the Hub echoed proactive,
   * app_readiness_v1, and app_readiness_ack_v1 for this connection.
   * Renegotiated on every connection; seq is never sent without this grant.
   */
  get appReadinessAckGranted(): boolean {
    return this.appReadinessGranted && this.grantedCapabilities.includes('app_readiness_ack_v1');
  }

  /**
   * True only on scion.voice.v1.ext when the Hub echoed both proactive and
   * proactive_catchup_recap_v1 for this session. Renegotiated on every connection.
   */
  get proactiveCatchupRecapGranted(): boolean {
    return (
      this.negotiatedSubprotocol === VOICE_WS_EXT_SUBPROTOCOL &&
      this.grantedCapabilities.includes('proactive') &&
      this.grantedCapabilities.includes('proactive_catchup_recap_v1')
    );
  }

  /** True only on scion.voice.v1.ext when the Hub echoed debug_transcript_v1 for this session. */
  get debugTranscriptGranted(): boolean {
    return (
      this.negotiatedSubprotocol === VOICE_WS_EXT_SUBPROTOCOL &&
      this.grantedCapabilities.includes(DEBUG_TRANSCRIPT_CAPABILITY)
    );
  }

  get connectionState(): VoiceConnectionState {
    return this.state;
  }

  get currentSessionId(): string | null {
    return this.sessionId;
  }

  get currentEpoch(): number {
    return this.epoch;
  }

  get audioFormat(): AudioFormat {
    return this.negotiatedAudio;
  }

  /** Rendered-frame count that triggers a progress ack at the negotiated window. */
  get ackBatchSize(): number {
    return ackBatchSizeForWindow(this.creditWindowFrames);
  }

  get creditWindow(): number {
    return this.creditWindowFrames;
  }

  get subprotocol(): string {
    return this.negotiatedSubprotocol;
  }

  /**
   * Opens the WebSocket and completes the v1 session.hello -> session.ready handshake.
   * Reuses an in-flight connection or already-ready session.
   */
  connect(cursor?: PlaybackCursor): Promise<SessionReadyMessage> {
    if (this.state === 'connected' && this.ws?.readyState === WebSocket.OPEN && this.epoch >= 1) {
      return Promise.resolve({
        v: VOICE_PROTOCOL_VERSION,
        type: 'session.ready',
        session_id: this.sessionId ?? '',
        epoch: this.epoch,
        audio: this.negotiatedAudio,
        credit_window_frames: this.creditWindowFrames,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        ...(this.autoTurns ? { auto_turns: true } : {}),
        ...(this.playRetryV1 ? { play_retry_v1: true } : {}),
        ...(this.diagV1 ? { diag_v1: true } : {}),
        ...(this.catchupRecapV1 ? { catchup_recap_v1: true } : {}),
        ...(this.replyRendererV1 ? { reply_renderer_v1: true } : {}),
        ...(this.supportRef ? { support_ref: this.supportRef } : {}),
        ...(this.grantedCapabilities.length > 0
          ? { capabilities: [...this.grantedCapabilities] }
          : {}),
      });
    }
    if (this.readyPromise) {
      return this.readyPromise;
    }

    this.lastCloseProtocolCode = undefined;
    this.lastCloseProtocolReason = undefined;
    this.lastFatalError = undefined;
    this.lastCloseReason = undefined;
    this.diagV1 = false;
    this.recapPresentAckV1 = false;
    this.supportRef = null;
    this.clientInitiatedClose = false;
    const requestedCapabilities = this.getCapabilities();
    const resumed = Boolean(this.sessionId);
    this.callbacks.onConnectAttempt?.({ resumed, requestedCapabilities });
    this.setState('connecting');

    const readyPromise = new Promise<SessionReadyMessage>((resolve, reject) => {
      this.resolveReady = resolve;
      this.rejectReady = reject;
    });
    this.readyPromise = readyPromise;

    const url = this.explicitUrl ?? buildVoiceWebSocketUrl();
    const requestedCaps = this.getCapabilities();
    const subprotocols =
      requestedCaps.includes('memory') ||
      requestedCaps.includes('continuity') ||
      requestedCaps.includes(DEBUG_TRANSCRIPT_CAPABILITY) ||
      requestedCaps.includes('proactive_catchup_recap_v1') ||
      requestedCaps.includes('app_readiness_ack_v1') ||
      requestedCaps.includes('recap_present_ack_v1')
        ? [...VOICE_WS_EXT_SUBPROTOCOLS]
        : [...VOICE_WS_SUBPROTOCOLS];
    let socket: WebSocket;
    try {
      socket = this.wsFactory(url, subprotocols);
    } catch (err) {
      const error = err instanceof Error ? err : new Error(String(err));
      this.failPendingReady(error);
      this.setState('disconnected');
      return readyPromise;
    }

    socket.binaryType = 'arraybuffer';
    this.ws = socket;
    this.negotiatedSubprotocol = '';

    socket.onopen = () => {
      if (this.ws !== socket) return;
      this.negotiatedSubprotocol = typeof socket.protocol === 'string' ? socket.protocol : '';
      const rawCapabilities = this.getCapabilities();
      const isExtSubprotocol = this.negotiatedSubprotocol === VOICE_WS_EXT_SUBPROTOCOL;
      const hasProactive = rawCapabilities.includes('proactive');
      const hasAppReadiness = rawCapabilities.includes('app_readiness_v1');
      // Extension-only capabilities are never requested without scion.voice.v1.ext
      // (proactive_catchup_recap_v1 requires proactive; app_readiness_ack_v1 also requires app_readiness_v1).
      const capabilities = rawCapabilities.filter((c) => {
        if (c === DEBUG_TRANSCRIPT_CAPABILITY) return isExtSubprotocol;
        if (c === 'recap_present_ack_v1') {
          return isExtSubprotocol && rawCapabilities.includes('catchup_recap_v1');
        }
        if (c === 'proactive_catchup_recap_v1') return isExtSubprotocol && hasProactive;
        if (c === 'app_readiness_ack_v1') {
          return isExtSubprotocol && hasProactive && hasAppReadiness;
        }
        return true;
      });
      const continuityHello =
        this.negotiatedSubprotocol === VOICE_WS_EXT_SUBPROTOCOL
          ? this.getContinuityHello?.()
          : undefined;
      const hello: ClientVoiceMessage = {
        v: VOICE_PROTOCOL_VERSION,
        type: 'session.hello',
        client_kind: 'web',
        audio: this.preferredAudio,
        requested_credit_window: this.requestedCreditWindow,
        ...(this.sessionId ? { session_id: this.sessionId } : {}),
        ...(cursor ? { cursor } : {}),
        ...(capabilities.length > 0 ? { capabilities } : {}),
        ...(continuityHello?.continuation_id
          ? { continuation_id: continuityHello.continuation_id }
          : {}),
        ...(continuityHello?.device_id ? { device_id: continuityHello.device_id } : {}),
        ...(continuityHello?.installation_id
          ? { installation_id: continuityHello.installation_id }
          : {}),
        ...(continuityHello?.claim_playback ? { claim_playback: true } : {}),
        ...(continuityHello?.visible ? { visible: true } : {}),
        ...(continuityHello?.audio_ready ? { audio_ready: true } : {}),
      };
      this.sendRawControl(hello);
      this.callbacks.onHelloSent?.({
        subprotocol: this.negotiatedSubprotocol,
        resumed: Boolean(this.sessionId),
        requestedCapabilities: capabilities,
      });
    };

    socket.onmessage = (event: MessageEvent) => {
      if (this.ws !== socket) return;
      this.handleMessage(event.data);
    };

    socket.onerror = () => {
      if (this.ws !== socket) return;
      this.failPendingReady(new Error('Voice WebSocket connection error'));
    };

    socket.onclose = (event: CloseEvent) => {
      if (this.ws !== socket) return;
      this.ws = null;
      const baseInfo = classifyVoiceClose(
        event.code,
        event.reason ?? '',
        this.lastCloseProtocolCode,
        this.lastFatalError,
        this.lastCloseProtocolReason,
        this.callbacks.getTurnState?.()
      );
      const initiatingSide: 'server' | 'client' | 'network' | 'unknown' = this.clientInitiatedClose
        ? 'client'
        : this.lastCloseProtocolCode !== undefined ||
            this.lastFatalError !== undefined ||
            event.code === 4401 ||
            event.code === 4403 ||
            event.code === 4404 ||
            event.code === 1008 ||
            event.code === 1002 ||
            event.code === 1009 ||
            event.code === 1011 ||
            event.code === 1001 ||
            (event.code === 1000 && Boolean(event.reason))
          ? 'server'
          : 'unknown';
      const info: VoiceCloseInfo = {
        ...baseInfo,
        ...(this.supportRef ? { supportRef: this.supportRef } : {}),
        ...(this.lastCloseReason ? { closeReason: this.lastCloseReason } : {}),
        initiatingSide,
      };
      this.lastCloseProtocolCode = undefined;
      this.lastCloseProtocolReason = undefined;
      this.lastFatalError = undefined;
      this.lastCloseReason = undefined;
      this.clientInitiatedClose = false;
      if (
        info.errorCode === 'session_not_found' ||
        info.errorCode === 'voice_config_changed' ||
        // Standing closes (expired/revoked/forbidden/experiment off) evict the
        // server session, so a retained id would only yield 1008 resume_missing.
        event.code === 4401 ||
        event.code === 4403 ||
        event.code === 4404 ||
        event.code === 1001
      ) {
        this.sessionId = null;
        this.epoch = 0;
        this.activePlaybackId = null;
        this.activePlaybackGeneration = 0;
      }
      this.pendingCreditGrant = 0;
      this.autoTurns = false;
      this.continuity = false;
      this.continuityDegraded = false;
      this.spokenConfirm = false;
      this.spokenSendVerification = null;
      this.recall = false;
      this.directAnswers = false;
      this.playRetryV1 = false;
      this.replyRendererV1 = false;
      this.replyStateV1 = false;
      this.diagV1 = false;
      this.recapPresentAckV1 = false;
      this.supportRef = null;
      this.grantedCapabilities = [];
      this.settleAllPendingReadinessAcks(false);
      this.setState('disconnected');
      this.failPendingReady(new Error(info.userMessage));
      this.callbacks.onClose?.(info);
    };

    return this.readyPromise;
  }

  /** Cleanly closes the WebSocket with session.close(code). */
  close(code: SessionCloseCode = 'client_exit', reason?: string): void {
    const socket = this.ws;
    if (!socket) {
      this.setState('disconnected');
      return;
    }
    this.lastCloseProtocolCode = code;
    this.lastCloseProtocolReason = reason;
    this.clientInitiatedClose = true;
    if (socket.readyState === WebSocket.OPEN) {
      try {
        this.sendRawControl({
          v: VOICE_PROTOCOL_VERSION,
          type: 'session.close',
          ...(this.epoch >= 1 ? { epoch: this.epoch } : {}),
          code,
          ...(reason ? { reason } : {}),
        });
      } catch {
        // Best-effort close envelope before closing transport.
      }
    }
    this.ws = null;
    this.lastFatalError = undefined;
    this.pendingCreditGrant = 0;
    this.autoTurns = false;
    this.continuity = false;
    this.continuityDegraded = false;
    this.spokenConfirm = false;
    this.spokenSendVerification = null;
    this.recall = false;
    this.directAnswers = false;
    this.replyStateV1 = false;
    this.grantedCapabilities = [];
    this.settleAllPendingReadinessAcks(false);
    this.setState('disconnected');
    this.failPendingReady(new Error('Voice session closed'));
    try {
      socket.close(1000, code);
    } catch {
      // Ignore already-closed sockets.
    }
  }

  /** Resets session identity (used on account teardown). */
  resetSession(): void {
    this.close('client_exit', 'account_teardown');
    this.sessionId = null;
    this.epoch = 0;
    this.activePlaybackId = null;
    this.activePlaybackGeneration = 0;
    this.playRetryV1 = false;
    this.replyRendererV1 = false;
    this.replyStateV1 = false;
    this.diagV1 = false;
    this.recapPresentAckV1 = false;
    this.supportRef = null;
    this.lastCloseReason = undefined;
    this.clientInitiatedClose = false;
    this.grantedCapabilities = [];
    this.settleAllPendingReadinessAcks(false);
  }

  sendInputStart(utteranceId: string, streamId: number, trigger: InputTrigger = 'ptt'): boolean {
    if (!this.isReady()) return false;
    // A Hub that did not grant spoken_confirm_v1 may still dispatch a speech
    // send without readback, so no capture is ever announced to it.
    if (!this.spokenConfirm) return false;
    return this.sendRawControl({
      v: VOICE_PROTOCOL_VERSION,
      type: 'input.start',
      epoch: this.epoch,
      utterance_id: utteranceId,
      stream_id: streamId,
      trigger,
      audio: this.negotiatedAudio,
    });
  }

  sendInputFrame(
    streamId: number,
    sequence: number,
    pcmPayload: Uint8Array,
    endOfStream = false
  ): boolean {
    if (!this.isReady() || !this.ws || this.ws.readyState !== WebSocket.OPEN) return false;
    const encoded = encodeAudioFrame({
      version: VOICE_PROTOCOL_VERSION,
      kind: FrameKind.Input,
      flags: endOfStream ? FrameFlags.EndOfStream : FrameFlags.None,
      streamId,
      epoch: this.epoch,
      generation: 0,
      sequence,
      payload: pcmPayload,
    });
    this.ws.send(encoded);
    return true;
  }

  sendInputEnd(
    utteranceId: string,
    streamId: number,
    disposition: InputDisposition,
    reason: InputEndReason
  ): boolean {
    if (!this.isReady()) return false;
    return this.sendRawControl({
      v: VOICE_PROTOCOL_VERSION,
      type: 'input.end',
      epoch: this.epoch,
      utterance_id: utteranceId,
      stream_id: streamId,
      disposition,
      reason,
    });
  }

  sendActivityUpdate(
    presence: PresenceState,
    micState: VoiceMicState,
    activeView?: string,
    ext?: {
      visible?: boolean;
      audio_ready?: boolean;
      user_hesitating?: boolean;
    }
  ): boolean {
    if (!this.isReady()) return false;
    const includeExt = this.negotiatedSubprotocol === VOICE_WS_EXT_SUBPROTOCOL && ext !== undefined;
    return this.sendRawControl({
      v: VOICE_PROTOCOL_VERSION,
      type: 'activity.update',
      epoch: this.epoch,
      presence,
      mic_state: micState,
      ...(activeView ? { active_view: activeView } : {}),
      ...(includeExt && typeof ext.visible === 'boolean' ? { visible: ext.visible } : {}),
      ...(includeExt && typeof ext.audio_ready === 'boolean'
        ? { audio_ready: ext.audio_ready }
        : {}),
      ...(includeExt && typeof ext.user_hesitating === 'boolean'
        ? { user_hesitating: ext.user_hesitating }
        : {}),
    });
  }

  /** Sends a current-epoch app.readiness frame; a no-op unless granted. */
  sendAppReadiness(visible: boolean, audioReady: boolean, micState: VoiceMicState): boolean {
    if (!this.isReady() || !this.appReadinessGranted) return false;
    return this.sendRawControl({
      v: VOICE_PROTOCOL_VERSION,
      type: 'app.readiness',
      epoch: this.epoch,
      visible,
      audio_ready: audioReady,
      mic_state: micState,
    });
  }

  /**
   * Sends a sequenced current-epoch app.readiness barrier and waits for the
   * Hub's ordered app.readiness.ack(epoch, seq, ready) on the same WebSocket.
   * Resolves false immediately on close, epoch change, revocation, or timeout.
   */
  sendAppReadinessWithAck(
    visible: boolean,
    audioReady: boolean,
    micState: VoiceMicState,
    timeoutMs?: number
  ): Promise<boolean> {
    if (!this.isReady() || !this.appReadinessAckGranted) {
      return Promise.resolve(false);
    }
    const epoch = this.epoch;
    const seq = ++this.appReadinessAckSeq;
    const key = `${epoch}:${seq}`;

    return new Promise<boolean>((resolve) => {
      let timer: ReturnType<typeof setTimeout> | null = null;
      if (timeoutMs !== undefined && timeoutMs > 0) {
        timer = setTimeout(() => {
          const entry = this.pendingReadinessAcks.get(key);
          if (!entry) return;
          this.pendingReadinessAcks.delete(key);
          entry.resolve(false);
        }, timeoutMs);
      }

      this.pendingReadinessAcks.set(key, { resolve, timer });

      let sent: boolean;
      try {
        sent = this.sendRawControl({
          v: VOICE_PROTOCOL_VERSION,
          type: 'app.readiness',
          epoch,
          seq,
          visible,
          audio_ready: audioReady,
          mic_state: micState,
        });
      } catch {
        sent = false;
      }

      if (!sent) {
        const entry = this.pendingReadinessAcks.get(key);
        if (entry) {
          this.pendingReadinessAcks.delete(key);
          if (entry.timer !== null) clearTimeout(entry.timer);
          entry.resolve(false);
        }
      }
    });
  }

  /** Cancels any pending app.readiness.ack barriers immediately (e.g., on user Stop). */
  cancelPendingReadinessAcks(): void {
    this.settleAllPendingReadinessAcks(false);
  }

  /** Sends a content-free debug.playback.status frame; a no-op unless granted and current-epoch. */
  sendDebugPlaybackStatus(frame: DebugPlaybackStatusFrame): boolean {
    if (!this.isReady() || !this.debugTranscriptGranted || frame.epoch !== this.epoch) {
      return false;
    }
    return this.sendRawControl(frame);
  }

  sendPlaybackClaim(action: PlaybackClaimAction): boolean {
    if (!this.isReady() || !this.continuity) return false;
    return this.sendRawControl({
      v: VOICE_PROTOCOL_VERSION,
      type: 'playback.claim',
      epoch: this.epoch,
      action,
    });
  }

  sendCardAction(
    messageId: string,
    action: CardActionKind,
    attemptId?: string,
    rendition?: RenditionKind
  ): boolean {
    if (!this.isReady()) return false;
    const includeAttempt =
      action === 'selected' &&
      this.playRetryV1 &&
      typeof attemptId === 'string' &&
      attemptId.length > 0;
    const includeRendition =
      action === 'selected' &&
      this.replyRendererV1 &&
      (rendition === 'summary' || rendition === 'full');
    return this.sendRawControl({
      v: VOICE_PROTOCOL_VERSION,
      type: 'card.action',
      epoch: this.epoch,
      message_id: messageId,
      action,
      ...(includeAttempt ? { attempt_id: attemptId } : {}),
      ...(includeRendition ? { rendition } : {}),
    });
  }

  /** Recall subprotocol: deliberate focus on a card (Hub resolves and authorizes the id). */
  sendFocus(messageId: string): boolean {
    if (!this.isReady() || !this.recallFocusGranted) return false;
    return this.sendRawControl({
      v: VOICE_PROTOCOL_VERSION,
      type: 'card.action',
      epoch: this.epoch,
      message_id: messageId,
      action: 'focus',
    });
  }

  sendClearFocus(): boolean {
    if (!this.isReady() || !this.recallFocusGranted) return false;
    return this.sendRawControl({
      v: VOICE_PROTOCOL_VERSION,
      type: 'card.action',
      epoch: this.epoch,
      action: 'clear_focus',
    });
  }

  sendCancelMemory(proposalId: string): boolean {
    if (!this.isReady() || !proposalId) return false;
    return this.sendRawControl({
      v: VOICE_PROTOCOL_VERSION,
      type: 'card.action',
      epoch: this.epoch,
      proposal_id: proposalId,
      action: 'cancel_memory',
    });
  }

  sendRetryMemory(): boolean {
    if (!this.isReady()) return false;
    return this.sendRawControl({
      v: VOICE_PROTOCOL_VERSION,
      type: 'card.action',
      epoch: this.epoch,
      action: 'retry_memory',
    });
  }

  sendSessionCancel(generation: number, reason: string, playbackId?: string): boolean {
    if (!this.isReady() || generation < 1) return false;
    if (generation >= this.activePlaybackGeneration) {
      this.activePlaybackGeneration = generation;
      this.pendingCreditGrant = 0;
    }
    return this.sendRawControl({
      v: VOICE_PROTOCOL_VERSION,
      type: 'session.cancel',
      epoch: this.epoch,
      generation,
      reason,
      ...(playbackId ? { playback_id: playbackId } : {}),
    });
  }

  sendSessionSilence(scope: SilenceScope): boolean {
    if (!this.isReady() || !this.replyStateV1) return false;
    return this.sendRawControl({
      v: VOICE_PROTOCOL_VERSION,
      type: 'session.silence',
      epoch: this.epoch,
      scope,
    });
  }

  /**
   * Confirms that the active mounted visible Voice page committed the matching
   * playing catch-up recap banner to the DOM. Strictly content-free and gated
   * on per-epoch `recap_present_ack_v1` negotiation.
   */
  sendRecapPresented(
    epoch: number,
    recapId: string,
    playbackId: string,
    generation: number
  ): boolean {
    if (!this.isReady() || !this.recapPresentAckGranted) return false;
    if (!Number.isInteger(epoch) || epoch < 1 || epoch !== this.epoch) return false;
    if (!recapId || !playbackId || !Number.isInteger(generation) || generation < 1) return false;
    if (generation < this.activePlaybackGeneration) return false;
    return this.sendRawControl({
      v: VOICE_PROTOCOL_VERSION,
      type: 'recap.presented',
      epoch,
      recap_id: recapId,
      playback_id: playbackId,
      generation,
    });
  }

  /**
   * Records a rendered playback frame and sends batched playback.ack progress
   * messages (or immediate completion/interruption acks) to pace the Hub's
   * bounded credit window.
   */
  ackPlayback(
    playbackId: string,
    generation: number,
    seq: number,
    status: PlaybackAckStatus,
    creditDelta = 1
  ): boolean {
    if (!this.isReady()) return false;
    if (generation < this.activePlaybackGeneration) return false;

    this.pendingCreditGrant += Math.max(0, creditDelta);

    if (status === 'progress' && this.pendingCreditGrant < this.ackBatchSize) {
      return true;
    }

    const grant = Math.min(this.creditWindowFrames, this.pendingCreditGrant);
    this.pendingCreditGrant = 0;

    return this.sendRawControl({
      v: VOICE_PROTOCOL_VERSION,
      type: 'playback.ack',
      epoch: this.epoch,
      playback_id: playbackId,
      generation,
      seq,
      status,
      ...(grant > 0 ? { credit_grant: grant } : {}),
    });
  }

  /** Advances the local playback generation floor so stale frames are dropped silently. */
  fencePlaybackGeneration(minGeneration: number): void {
    if (minGeneration > this.activePlaybackGeneration) {
      this.activePlaybackGeneration = minGeneration;
      this.pendingCreditGrant = 0;
    }
  }

  private isReady(): boolean {
    return this.state === 'connected' && this.ws?.readyState === WebSocket.OPEN && this.epoch >= 1;
  }

  private sendRawControl(msg: ClientVoiceMessage): boolean {
    if (!this.ws || this.ws.readyState !== WebSocket.OPEN) return false;
    const payload = encodeClientMessage(msg);
    this.ws.send(payload);
    return true;
  }

  private handleMessage(data: unknown): void {
    if (typeof data === 'string') {
      // Debug lease frames are routed before generic validation so a malformed
      // one still reaches the fence instead of being dropped as a protocol error.
      const debugRaw = peekDebugTranscriptState(data);
      if (debugRaw.matched) {
        this.callbacks.onDebugTranscriptState?.(
          debugRaw.raw,
          this.debugTranscriptGranted,
          this.state === 'connected' ? this.epoch : 0
        );
        return;
      }
      let msg: ServerVoiceMessage;
      try {
        msg = decodeServerMessage(data, { draftGranted: false });
      } catch (err) {
        this.callbacks.onProtocolError?.(err instanceof Error ? err : new Error(String(err)));
        return;
      }
      this.handleControlMessage(msg);
      return;
    }

    if (data instanceof ArrayBuffer || data instanceof Uint8Array) {
      let frame: AudioFrame;
      try {
        frame = decodeAudioFrame(data);
      } catch (err) {
        this.callbacks.onProtocolError?.(err instanceof Error ? err : new Error(String(err)));
        return;
      }
      // Epoch and generation fencing: silently drop stale playback frames.
      if (frame.kind !== FrameKind.Playback) return;
      if (frame.epoch !== this.epoch) return;
      if (frame.generation < this.activePlaybackGeneration) return;
      this.callbacks.onPlaybackFrame?.(frame);
    }
  }

  private handleControlMessage(msg: ServerVoiceMessage): void {
    if (msg.type === 'session.ready') {
      // Once connected on this socket, drop stale/duplicate session.ready frames
      // and unauthorized session identity changes before any side effect, while
      // preserving legitimate same-session epoch advancement (e.g. 1 -> 2).
      if (
        this.state === 'connected' &&
        (msg.session_id !== this.sessionId || msg.epoch <= this.epoch)
      ) {
        return;
      }
      this.settleAllPendingReadinessAcks(false);
      if (this.sessionId && msg.session_id !== this.sessionId) {
        this.activePlaybackId = null;
        this.activePlaybackGeneration = 0;
      }
      this.sessionId = msg.session_id;
      this.epoch = msg.epoch;
      this.negotiatedAudio = msg.audio;
      this.creditWindowFrames = msg.credit_window_frames;
      const grantedCaps = Array.isArray(msg.capabilities) ? msg.capabilities : [];
      this.autoTurns = msg.auto_turns === true || grantedCaps.includes('auto_turns');
      this.continuity = grantedCaps.includes('continuity');
      this.continuityDegraded = msg.continuity_degraded === true;
      this.offerStatusV1 = msg.offer_status_v1 === true;
      this.playRetryV1 = msg.play_retry_v1 === true;
      this.diagV1 = msg.diag_v1 === true;
      this.catchupRecapV1 = msg.catchup_recap_v1 === true;
      this.recapPresentAckV1 =
        this.negotiatedSubprotocol === VOICE_WS_EXT_SUBPROTOCOL &&
        this.catchupRecapV1 &&
        grantedCaps.includes('recap_present_ack_v1');
      this.replyRendererV1 =
        msg.reply_renderer_v1 === true || grantedCaps.includes('reply_renderer_v1');
      this.replyStateV1 = grantedCaps.includes('reply_state_v1');
      this.spokenConfirm = grantedCaps.includes('spoken_confirm_v1');
      this.spokenSendVerification =
        this.spokenConfirm && typeof msg.spoken_send_verification === 'boolean'
          ? msg.spoken_send_verification
          : null;
      this.recall = msg.recall === true || grantedCaps.includes('recall');
      this.directAnswers = grantedCaps.includes('direct_answers');
      this.helpCatalogV1 = grantedCaps.includes('help_catalog_v1');
      this.supportRef =
        typeof msg.support_ref === 'string' && msg.support_ref.length > 0 ? msg.support_ref : null;
      this.grantedCapabilities = Array.isArray(msg.capabilities) ? [...msg.capabilities] : [];
      this.lastFatalError = undefined;
      this.setState('connected');
      const resolve = this.resolveReady;
      this.readyPromise = null;
      this.resolveReady = null;
      this.rejectReady = null;
      resolve?.(msg);
      this.callbacks.onReady?.(msg);
      this.callbacks.onControlMessage?.(msg);
      return;
    }

    if (msg.type === 'session.close') {
      this.settleAllPendingReadinessAcks(false);
      this.lastCloseProtocolCode = msg.code;
      this.lastCloseProtocolReason = msg.reason;
      this.callbacks.onControlMessage?.(msg);
      return;
    }

    // Drop stale-epoch messages once ready.
    if (
      this.state === 'connected' &&
      msg.epoch !== undefined &&
      this.epoch >= 1 &&
      msg.epoch !== this.epoch
    ) {
      return;
    }

    if (msg.type === 'app.readiness.ack') {
      const key = `${msg.epoch}:${msg.seq}`;
      const pending = this.pendingReadinessAcks.get(key);
      if (pending) {
        this.pendingReadinessAcks.delete(key);
        if (pending.timer !== null) clearTimeout(pending.timer);
        pending.resolve(msg.ready === true);
      }
      this.callbacks.onControlMessage?.(msg);
      return;
    }

    if (msg.type === 'session.error') {
      if (typeof msg.support_ref === 'string' && msg.support_ref.length > 0) {
        this.supportRef = msg.support_ref;
      }
      if (typeof msg.close_reason === 'string' && msg.close_reason.length > 0) {
        this.lastCloseReason = msg.close_reason;
      }
      const preReady = this.state !== 'connected';
      if (!msg.recoverable || preReady) {
        this.lastFatalError = { code: msg.code, preReady };
      }
      if (msg.code === 'session_not_found' || msg.code === 'voice_config_changed') {
        this.sessionId = null;
        this.epoch = 0;
        this.activePlaybackId = null;
        this.activePlaybackGeneration = 0;
      }
    }

    if (msg.type === 'playback.start') {
      if (msg.generation < this.activePlaybackGeneration) {
        return;
      }
      this.activePlaybackId = msg.playback_id;
      this.activePlaybackGeneration = msg.generation;
      this.pendingCreditGrant = 0;
    } else if (msg.type === 'playback.end') {
      if (msg.generation < this.activePlaybackGeneration) {
        return;
      }
      if (this.activePlaybackId === msg.playback_id && msg.reason !== 'generated') {
        this.pendingCreditGrant = 0;
      }
    }

    this.callbacks.onControlMessage?.(msg);
  }

  private setState(next: VoiceConnectionState): void {
    if (this.state === next) return;
    this.state = next;
    this.callbacks.onStateChange?.(next);
  }

  private failPendingReady(err: Error): void {
    const reject = this.rejectReady;
    this.readyPromise = null;
    this.resolveReady = null;
    this.rejectReady = null;
    reject?.(err);
  }

  private settleAllPendingReadinessAcks(ready: boolean): void {
    if (this.pendingReadinessAcks.size === 0) return;
    const entries = [...this.pendingReadinessAcks.values()];
    this.pendingReadinessAcks.clear();
    for (const entry of entries) {
      if (entry.timer !== null) clearTimeout(entry.timer);
      entry.resolve(ready);
    }
  }
}
