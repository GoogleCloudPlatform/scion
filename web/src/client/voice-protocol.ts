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
 * Pure TypeScript codec for the v1 Voice Mode protocol (pkg/voiceproto).
 *
 * Matches pkg/voiceproto/frame.go (36-byte big-endian binary audio frames) and
 * pkg/voiceproto/protocol.go (strict v1 JSON control envelopes) byte-for-byte.
 */

import type { VoiceMicState } from './voice-events.js';
import {
  DEBUG_TRANSCRIPT_CAPABILITY,
  type DebugPlaybackStatusFrame,
} from './voice-debug-transcript-contract.js';

export const VOICE_PROTOCOL_VERSION = 1;
export const VOICE_WS_SUBPROTOCOL = 'scion.voice.v1';
export const VOICE_WS_FEED_SUBPROTOCOL = 'scion.voice.v1.feed';
export const VOICE_WS_RECALL_SUBPROTOCOL = 'scion.voice.v1.recall';
export const VOICE_WS_EXT_SUBPROTOCOL = 'scion.voice.v1.ext';
export const VOICE_WS_SUBPROTOCOLS = [
  VOICE_WS_RECALL_SUBPROTOCOL,
  VOICE_WS_FEED_SUBPROTOCOL,
  VOICE_WS_SUBPROTOCOL,
] as const;
export const VOICE_WS_EXT_SUBPROTOCOLS = [
  VOICE_WS_EXT_SUBPROTOCOL,
  VOICE_WS_RECALL_SUBPROTOCOL,
  VOICE_WS_FEED_SUBPROTOCOL,
  VOICE_WS_SUBPROTOCOL,
] as const;

export const BINARY_FRAME_HEADER_SIZE = 36;
export const MAX_AUDIO_FRAME_PAYLOAD_BYTES = 64 * 1024;
export const MAX_CURSOR_IDS = 256;
export const MAX_ID_LENGTH = 128;
export const MAX_REASON_LENGTH = 512;
export const MAX_HELLO_CAPABILITIES = 24;
export const MAX_CAPABILITY_LENGTH = 32;
/** Matches the Hub wire contract maximum body size in UTF-8 bytes. */
export const MAX_DRAFT_BODY_BYTES = 4096;

const utf8Encoder = new TextEncoder();

/** Returns the UTF-8 byte length of a string (matching Hub byte-limit validation). */
export function utf8ByteLength(text: string): number {
  return utf8Encoder.encode(text).byteLength;
}

export const DEFAULT_CREDIT_WINDOW_FRAMES = 12;
export const MIN_CREDIT_WINDOW_FRAMES = 1;
export const MAX_CREDIT_WINDOW_FRAMES = 64;

export const DEFAULT_SAMPLE_RATE_HZ = 24000;
export const DEFAULT_CHANNELS = 1;
export const DEFAULT_FRAME_DURATION_MS = 20;
export const MIN_FRAME_DURATION_MS = 10;
export const MAX_FRAME_DURATION_MS = 60;

const FRAME_MAGIC_0 = 0x56; // 'V'
const FRAME_MAGIC_1 = 0x4d; // 'M'
const FRAME_KIND_MASK = 0x03;
const FRAME_FLAG_MASK = 0x0c;
const FRAME_RESERVED_MASK = 0xf0;

export const FrameKind = {
  Input: 1,
  Playback: 2,
} as const;
export type FrameKindValue = (typeof FrameKind)[keyof typeof FrameKind];

export const FrameFlags = {
  None: 0x00,
  EndOfStream: 0x04,
  Cue: 0x08,
} as const;

export interface AudioFormat {
  encoding: 'pcm16';
  sample_rate_hz: 16000 | 24000 | 48000;
  channels: 1;
  frame_duration_ms: number;
}

export function defaultAudioFormat(): AudioFormat {
  return {
    encoding: 'pcm16',
    sample_rate_hz: DEFAULT_SAMPLE_RATE_HZ,
    channels: DEFAULT_CHANNELS,
    frame_duration_ms: DEFAULT_FRAME_DURATION_MS,
  };
}

export function samplesPerFrame(format: AudioFormat): number {
  return Math.floor((format.sample_rate_hz * format.frame_duration_ms) / 1000);
}

export function bytesPerFrame(format: AudioFormat): number {
  return samplesPerFrame(format) * format.channels * 2;
}

export function validateAudioFormat(format: AudioFormat): void {
  if (format.encoding !== 'pcm16') {
    throw new Error(`Unsupported audio encoding: ${String(format.encoding)}`);
  }
  if (
    format.sample_rate_hz !== 16000 &&
    format.sample_rate_hz !== 24000 &&
    format.sample_rate_hz !== 48000
  ) {
    throw new Error(`Unsupported sample_rate_hz: ${String(format.sample_rate_hz)}`);
  }
  if (format.channels !== 1) {
    throw new Error(`Unsupported channels: ${String(format.channels)}`);
  }
  if (
    !Number.isInteger(format.frame_duration_ms) ||
    format.frame_duration_ms < MIN_FRAME_DURATION_MS ||
    format.frame_duration_ms > MAX_FRAME_DURATION_MS
  ) {
    throw new Error(`Invalid frame_duration_ms: ${format.frame_duration_ms}`);
  }
}

export interface AudioFrame {
  version: number;
  kind: FrameKindValue;
  flags: number;
  streamId: number;
  epoch: number;
  generation: number;
  sequence: number;
  payload: Uint8Array;
}

function assertNonNegativeSafeInt(value: number, field: string): void {
  if (!Number.isSafeInteger(value) || value < 0) {
    throw new Error(`Invalid ${field}: ${value}`);
  }
}

function assertUint32(value: number, field: string): void {
  if (!Number.isInteger(value) || value < 0 || value > 0xffffffff) {
    throw new Error(`Invalid uint32 ${field}: ${value}`);
  }
}

export function validateAudioFrame(frame: AudioFrame): void {
  if (frame.version !== VOICE_PROTOCOL_VERSION) {
    throw new Error(`Unsupported binary frame version: ${frame.version}`);
  }
  if (frame.kind === FrameKind.Input) {
    if (frame.generation !== 0) {
      throw new Error(`Input audio frame must have generation 0 (got ${frame.generation})`);
    }
    if ((frame.flags & FrameFlags.Cue) !== 0) {
      throw new Error('Input audio frame cannot set cue flag');
    }
  } else if (frame.kind === FrameKind.Playback) {
    if (!Number.isSafeInteger(frame.generation) || frame.generation < 1) {
      throw new Error(`Playback audio frame requires generation >= 1 (got ${frame.generation})`);
    }
  } else {
    throw new Error(`Invalid frame kind: ${String(frame.kind)}`);
  }
  if ((frame.flags & ~FRAME_FLAG_MASK) !== 0) {
    throw new Error(`Invalid frame flags: 0x${frame.flags.toString(16)}`);
  }
  assertUint32(frame.streamId, 'streamId');
  if (frame.streamId < 1) {
    throw new Error('Binary frame streamId must be >= 1');
  }
  assertNonNegativeSafeInt(frame.epoch, 'epoch');
  if (frame.epoch < 1) {
    throw new Error('Binary frame epoch must be >= 1');
  }
  assertNonNegativeSafeInt(frame.generation, 'generation');
  assertNonNegativeSafeInt(frame.sequence, 'sequence');
  if (frame.payload.byteLength > MAX_AUDIO_FRAME_PAYLOAD_BYTES) {
    throw new Error(
      `Binary frame payload length ${frame.payload.byteLength} exceeds max ${MAX_AUDIO_FRAME_PAYLOAD_BYTES}`
    );
  }
}

/** Validates and encodes a v1 binary audio frame into a 36-byte header + payload ArrayBuffer. */
export function encodeAudioFrame(frame: AudioFrame): ArrayBuffer {
  validateAudioFrame(frame);
  const payloadLen = frame.payload.byteLength;
  const buf = new ArrayBuffer(BINARY_FRAME_HEADER_SIZE + payloadLen);
  const bytes = new Uint8Array(buf);
  const view = new DataView(buf);

  bytes[0] = FRAME_MAGIC_0;
  bytes[1] = FRAME_MAGIC_1;
  bytes[2] = frame.version;
  bytes[3] = (frame.kind & FRAME_KIND_MASK) | (frame.flags & FRAME_FLAG_MASK);
  view.setUint32(4, frame.streamId, false);
  view.setBigUint64(8, BigInt(frame.epoch), false);
  view.setBigUint64(16, BigInt(frame.generation), false);
  view.setBigUint64(24, BigInt(frame.sequence), false);
  view.setUint32(32, payloadLen, false);
  bytes.set(frame.payload, BINARY_FRAME_HEADER_SIZE);

  return buf;
}

function bigUint64ToSafeNumber(value: bigint, field: string): number {
  if (value > BigInt(Number.MAX_SAFE_INTEGER)) {
    throw new Error(`Binary frame ${field} exceeds MAX_SAFE_INTEGER`);
  }
  return Number(value);
}

/** Decodes and validates a v1 binary audio frame, copying payload bytes out of the input buffer. */
export function decodeAudioFrame(data: ArrayBuffer | Uint8Array): AudioFrame {
  const bytes = data instanceof Uint8Array ? data : new Uint8Array(data);
  if (bytes.byteLength < BINARY_FRAME_HEADER_SIZE) {
    throw new Error(
      `Binary frame too short: ${bytes.byteLength} bytes (need at least ${BINARY_FRAME_HEADER_SIZE})`
    );
  }
  if (bytes[0] !== FRAME_MAGIC_0 || bytes[1] !== FRAME_MAGIC_1) {
    throw new Error(
      `Invalid binary frame magic: 0x${bytes[0].toString(16)} 0x${bytes[1].toString(16)}`
    );
  }
  if ((bytes[3] & FRAME_RESERVED_MASK) !== 0) {
    throw new Error(`Non-zero reserved header bits: 0x${bytes[3].toString(16)}`);
  }

  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const payloadLen = view.getUint32(32, false);
  if (payloadLen > MAX_AUDIO_FRAME_PAYLOAD_BYTES) {
    throw new Error(
      `Binary frame declared payload length ${payloadLen} exceeds max ${MAX_AUDIO_FRAME_PAYLOAD_BYTES}`
    );
  }
  if (bytes.byteLength !== BINARY_FRAME_HEADER_SIZE + payloadLen) {
    throw new Error(
      `Binary frame length mismatch: got ${bytes.byteLength} bytes, header declares ${payloadLen} payload bytes`
    );
  }

  const payload = new Uint8Array(payloadLen);
  payload.set(bytes.subarray(BINARY_FRAME_HEADER_SIZE, BINARY_FRAME_HEADER_SIZE + payloadLen));

  const frame: AudioFrame = {
    version: bytes[2],
    kind: (bytes[3] & FRAME_KIND_MASK) as FrameKindValue,
    flags: bytes[3] & FRAME_FLAG_MASK,
    streamId: view.getUint32(4, false),
    epoch: bigUint64ToSafeNumber(view.getBigUint64(8, false), 'epoch'),
    generation: bigUint64ToSafeNumber(view.getBigUint64(16, false), 'generation'),
    sequence: bigUint64ToSafeNumber(view.getBigUint64(24, false), 'sequence'),
    payload,
  };
  validateAudioFrame(frame);
  return frame;
}

// =========================================================================
// JSON Control Envelopes (strict v1 schema matching pkg/voiceproto/protocol.go)
// =========================================================================

export type InputTrigger = 'ptt' | 'toggle' | 'hotword';
export type InputDisposition = 'commit' | 'discard';
export type InputEndReason =
  | 'release'
  | 'stop'
  | 'cancel'
  | 'focus_lost'
  | 'eof'
  | 'transport_lost';
export type PlaybackAckStatus = 'progress' | 'completed' | 'interrupted';
export type CardActionKind =
  | 'displayed'
  | 'selected'
  | 'dismissed'
  /** Recall subprotocol only: set or clear deliberate Hub-side focus (no playback, no ack). */
  | 'focus'
  | 'clear_focus'
  /** Recall subprotocol only: ask for an update; the Hub holds the destination. */
  | 'ask_update'
  | 'cancel_memory'
  | 'retry_memory';
export type MemoryStatusState = 'active' | 'paused' | 'empty' | 'degraded_slow' | 'unavailable';
export type MemoryInvalidatedReason =
  | 'updated'
  | 'forgotten'
  | 'paused'
  | 'cleared'
  | 'access_changed';
export type MemoryEntryKind = 'alias' | 'preference' | 'fact';
export type MemoryEntryScope = 'global' | 'project';
export type PresenceState = 'active' | 'talking' | 'away' | 'background';
export type ToolOutcome = 'accepted' | 'denied' | 'unknown' | 'ambiguous';
export type CardPlaybackState =
  | 'pending'
  | 'queued'
  | 'playing'
  | 'interrupted'
  | 'completed'
  | 'speech_failed';
export type PlaybackKind =
  | 'reply'
  | 'clarification'
  | 'receipt'
  | 'cue'
  | 'catchup_offer'
  | 'remainder_offer'
  | 'catchup_recap'
  | 'proactive_update'
  | 'proactive_digest'
  | 'proactive_catchup_recap';
export type RecapStatus = 'playing' | 'completed' | 'stopped' | 'interrupted' | 'count_only';
export type RecapOutcome = 'completed' | 'stopped';
export type PlaybackEndReason = 'generated' | 'cancelled' | 'error';
export type CaptionSpeaker = 'user' | 'assistant';
export type SessionCloseCode = 'normal' | 'idle_timeout' | 'superseded' | 'client_exit' | 'error';
export type SessionErrorCode =
  | 'unsupported_version'
  | 'invalid_message'
  | 'stale_epoch'
  | 'stale_generation'
  | 'not_reconciled'
  | 'credit_exceeded'
  | 'idle_timeout'
  | 'provider_error'
  | 'voice_config_changed'
  | 'speech_failed'
  | 'session_not_found'
  | 'policy_violation'
  | 'unauthorized'
  | 'forbidden'
  | 'experiment_disabled'
  | 'focus_unavailable'
  | 'storage_unavailable'
  | 'playback_lease_lost'
  | 'ack_failed';

export type SilenceScope = 'audio_only' | 'all_pending';
export type ReplyStateChangedKind = 'dismissed' | 'bulk_dismissed' | 'completed' | 'played_cleared';

export type SessionErrorStage =
  | 'commit'
  | 'planning'
  | 'dispatch'
  | 'receipt_response'
  | 'speech_synthesis'
  | 'turn_busy'
  | 'turn_not_executed'
  | 'card_play_capture_active'
  | 'card_play_away'
  | 'card_play_busy'
  | 'card_play_unavailable'
  | 'card_play_forbidden';

export interface PlaybackCursor {
  playback_id?: string;
  generation?: number;
  last_acked_seq: number;
  committed_seq: number;
  buffered_seq: number;
  completed_ids?: string[];
  superseded_ids?: string[];
}

export interface RecipientCandidate {
  agent_id: string;
  project: string;
  display_name?: string;
}

// Client -> Hub envelopes
export interface SessionHelloMessage {
  v: 1;
  type: 'session.hello';
  session_id?: string;
  client_kind: 'web';
  audio: AudioFormat;
  requested_credit_window?: number;
  cursor?: PlaybackCursor;
  /** Optional session capabilities requested independently by the client (O5). */
  capabilities?: VoiceSessionCapability[];
  /** Optional IANA time zone when negotiated over the feed+tz subprotocol. */
  time_zone?: string;
  /** Additive continuity and playback-lease fields (only under scion.voice.v1.ext). */
  continuation_id?: string;
  device_id?: string;
  installation_id?: string;
  claim_playback?: boolean;
  visible?: boolean;
  audio_ready?: boolean;
}

/** Session capabilities a client may request in session.hello. */
export type VoiceSessionCapability =
  | 'auto_turns'
  | 'continuity'
  | 'draft'
  | 'spoken_confirm_v1'
  | 'recall'
  | 'recall_focus_v1'
  | 'direct_answers'
  | 'offer_status_v1'
  | 'play_retry_v1'
  | 'diag_v1'
  | 'catchup_recap_v1'
  | 'recap_present_ack_v1'
  | 'memory'
  | 'reply_renderer_v1'
  | 'reply_state_v1'
  | 'help_catalog_v1'
  | 'inbox_read_v1'
  | 'proactive'
  | 'proactive_catchup_recap_v1'
  | 'app_readiness_v1'
  | 'app_readiness_ack_v1'
  | 'debug_transcript_v1';

/** Spoken rendition kind for single-reply playback and captions (reply_renderer_v1). */
export type RenditionKind = 'summary' | 'full';

export const KNOWN_SESSION_CAPABILITIES: ReadonlySet<VoiceSessionCapability> = new Set([
  'auto_turns',
  'continuity',
  'draft',
  'spoken_confirm_v1',
  'recall',
  'recall_focus_v1',
  'direct_answers',
  'offer_status_v1',
  'play_retry_v1',
  'diag_v1',
  'catchup_recap_v1',
  'recap_present_ack_v1',
  'memory',
  'reply_renderer_v1',
  'reply_state_v1',
  'help_catalog_v1',
  'inbox_read_v1',
  'proactive',
  'proactive_catchup_recap_v1',
  'app_readiness_v1',
  'app_readiness_ack_v1',
  DEBUG_TRANSCRIPT_CAPABILITY,
]);

/** Non-dispatch assistant caption outcome classification when direct_answers is negotiated. */
export type DirectOutcomeKind =
  | 'direct_answer'
  | 'clarification'
  | 'limitation'
  | 'unsupported'
  | 'unavailable_here'
  | 'unverifiable';

/** Offer playback kinds that may attach to caption.update under offer_status_v1. */
export type OfferKind = 'catchup_offer' | 'remainder_offer';

export type DraftState =
  | 'draft'
  | 'composer'
  | 'sending'
  | 'accepted'
  | 'delivery_unconfirmed'
  | 'failed'
  | 'canceled'
  | 'expired';

export type DraftActionKind = 'send' | 'edit' | 'cancel' | 'check_status' | 'dismiss' | 'compose';

/** Subset of draft actions the client is permitted to emit. */
export type ClientDraftActionKind =
  | 'send'
  | 'edit'
  | 'cancel'
  | 'check_status'
  | 'dismiss'
  | 'compose';

export type DraftFailureCode = 'unavailable' | 'rate_limited' | 'stale_destination' | 'denied';

export type DraftCancelReason = 'user' | 'superseded' | 'withdrawn';

export type DraftActionRejectionCode =
  | 'stale_revision'
  | 'unknown_draft'
  | 'expired'
  | 'already_sending'
  | 'already_terminal'
  | 'not_allowed'
  | 'invalid_body'
  | 'rate_limited';

export interface DraftLastAction {
  action_id: string;
  outcome: 'ok' | 'rejected';
  code?: string;
}

export interface DraftActionMessage {
  v: 1;
  type: 'draft.action';
  epoch: number;
  draft_id?: string;
  revision?: number;
  token?: string;
  action_id: string;
  action: ClientDraftActionKind;
  body?: string;
  agent_id?: string;
}

export interface InputStartMessage {
  v: 1;
  type: 'input.start';
  epoch: number;
  utterance_id: string;
  stream_id: number;
  trigger: InputTrigger;
  audio: AudioFormat;
}

export interface InputEndMessage {
  v: 1;
  type: 'input.end';
  epoch: number;
  utterance_id: string;
  stream_id: number;
  disposition: InputDisposition;
  reason: InputEndReason;
}

export interface PlaybackAckMessage {
  v: 1;
  type: 'playback.ack';
  epoch: number;
  playback_id: string;
  generation: number;
  seq: number;
  status: PlaybackAckStatus;
  credit_grant?: number;
}

export interface CardActionMessage {
  v: 1;
  type: 'card.action';
  epoch: number;
  /** Absent for clear_focus, ask_update, cancel_memory, and retry_memory. */
  message_id?: string;
  proposal_id?: string;
  action: CardActionKind;
  /** ask_update only; never carries a destination. */
  action_id?: string;
  /** Opaque attempt correlation token; sent only for selected when play_retry_v1 is negotiated. */
  attempt_id?: string;
  /** Requested rendition ('summary' | 'full'); sent only for selected when reply_renderer_v1 is negotiated. */
  rendition?: RenditionKind;
}

export interface ActivityUpdateMessage {
  v: 1;
  type: 'activity.update';
  epoch: number;
  presence: PresenceState;
  active_view?: string;
  mic_state?: VoiceMicState;
  /** Additive proactive/continuity fields under scion.voice.v1.ext. */
  visible?: boolean;
  audio_ready?: boolean;
  user_hesitating?: boolean;
}

/**
 * Quiet foreground readiness renewal. Sent only when the Hub echoed
 * app_readiness_v1 on scion.voice.v1.ext. It is not user activity.
 */
export interface AppReadinessMessage {
  v: 1;
  type: 'app.readiness';
  epoch: number;
  seq?: number;
  visible: boolean;
  audio_ready: boolean;
  mic_state: VoiceMicState;
}

export interface SessionCancelMessage {
  v: 1;
  type: 'session.cancel';
  epoch: number;
  generation: number;
  playback_id?: string;
  reason: string;
}

export interface SessionSilenceMessage {
  v: 1;
  type: 'session.silence';
  epoch: number;
  scope: SilenceScope;
}

export interface SessionCloseMessage {
  v: 1;
  type: 'session.close';
  epoch?: number;
  code: SessionCloseCode;
  reason?: string;
}

export type PlaybackClaimAction = 'claim' | 'release';

export interface PlaybackClaimMessage {
  v: 1;
  type: 'playback.claim';
  epoch: number;
  action: PlaybackClaimAction;
}

export interface RecapPresentedMessage {
  v: 1;
  type: 'recap.presented';
  epoch: number;
  recap_id: string;
  playback_id: string;
  generation: number;
}

export type ClientVoiceMessage =
  | SessionHelloMessage
  | InputStartMessage
  | InputEndMessage
  | PlaybackAckMessage
  | PlaybackClaimMessage
  | RecapPresentedMessage
  | CardActionMessage
  | DraftActionMessage
  | ActivityUpdateMessage
  | AppReadinessMessage
  | SessionCancelMessage
  | SessionSilenceMessage
  | SessionCloseMessage
  | DebugPlaybackStatusFrame;

export interface UnresolvedIntentSummary {
  request_id: string;
  utterance_id?: string;
  stage: string;
  target_agent_slug?: string;
  target_project_slug?: string;
  message_id?: string;
  created_at: string;
  reconcile_deadline_at: string;
}

export interface ContinuityPlaybackLeaseStatus {
  owner: boolean;
  active_elsewhere: boolean;
  generation: number;
}

export interface ContinuityStatusResponse {
  degraded: boolean;
  continuation_verified: boolean;
  playback_lease: ContinuityPlaybackLeaseStatus;
  unresolved_intents: UnresolvedIntentSummary[];
  replay_offered_reply_ids: string[];
}

export interface SessionHelpItem {
  task_id: string;
  label: string;
  example_ask: string;
}

export interface SessionHelpPayload {
  revision: number;
  status: 'ready' | 'limited';
  items?: SessionHelpItem[];
  boundary?: string;
}

export interface SessionHelpMessage {
  v: 1;
  type: 'session.help';
  epoch: number;
  help: SessionHelpPayload;
}

// Hub -> Client envelopes
export interface SessionReadyMessage {
  v: 1;
  type: 'session.ready';
  session_id: string;
  epoch: number;
  audio: AudioFormat;
  credit_window_frames: number;
  idle_timeout_ms: number;
  pending_count: number;
  reconciled: boolean;
  resume_from_seq?: number;
  /** True only when the Hub granted the automatic-turns capability for this session. */
  auto_turns?: boolean;
  /** True only when the Hub granted the offer_status_v1 capability for this session. */
  offer_status_v1?: boolean;
  /** True only when the Hub granted the play_retry_v1 capability for this session. */
  play_retry_v1?: boolean;
  /** True only when the Hub granted the diag_v1 capability for this session. */
  diag_v1?: boolean;
  /** Short-lived opaque support reference (vref-...) when diag_v1 is negotiated. */
  support_ref?: string;
  /** True only when the Hub granted the catchup_recap_v1 capability for this session. */
  catchup_recap_v1?: boolean;
  /** True only when the Hub granted the reply_renderer_v1 capability for this session. */
  reply_renderer_v1?: boolean;
  /** Present only with spoken_confirm_v1; explicit false means spoken sends cannot be verified. Absent means unknown. */
  spoken_send_verification?: boolean;
  /** True only when the Hub granted the draft capability for this session. */
  draft?: boolean;
  /** True only when the Hub granted the recall capability for this session. */
  recall?: boolean;
  /** Optional list of granted capabilities echoed by the Hub under scion.voice.v1.ext. */
  capabilities?: string[];
  /** Continuity fields populated when scion.voice.v1.ext and "continuity" are negotiated. */
  continuation_id?: string;
  continuation_verified?: boolean;
  playback_owner?: boolean;
  playback_lease_generation?: number;
  unresolved_intents?: UnresolvedIntentSummary[];
  continuity_degraded?: boolean;
  /** Hub-owned session capability disclosure, sent only when help_catalog_v1 is granted. */
  help?: SessionHelpPayload;
  /** Proactive fields populated when scion.voice.v1.ext and "proactive" are negotiated. */
  proactive_account_enabled?: boolean;
  proactive_delivery_mode?: string;
  device_announcements_allowed?: boolean;
  device_muted?: boolean;
  proactive_pending_count?: number;
}

export interface TurnCommittedMessage {
  v: 1;
  type: 'turn.committed';
  epoch: number;
  request_id: string;
  utterance_id?: string;
  stage: string;
  created_at: string;
}

export interface PlaybackLeaseMessage {
  v: 1;
  type: 'playback.lease';
  epoch: number;
  owner: boolean;
  generation: number;
  reason?: string;
  holder_label?: string;
}

export interface DraftUpdateMessage {
  v: 1;
  type: 'draft.update';
  epoch: number;
  draft_id: string;
  revision: number;
  seq: number;
  state: DraftState;
  recipient_label: string;
  project_label: string;
  body: string;
  reason_category?: string;
  expires_at?: string;
  actions: DraftActionKind[];
  token: string;
  request_id: string;
  message_id?: string;
  failure_code?: DraftFailureCode;
  cancel_reason?: DraftCancelReason;
  last_action?: DraftLastAction;
}

export interface ToolResultMessage {
  v: 1;
  type: 'tool.result';
  epoch: number;
  request_id: string;
  utterance_id?: string;
  action_id?: string;
  outcome: ToolOutcome;
  message_id?: string;
  recipient?: string;
  project?: string;
  candidates?: RecipientCandidate[];
  reason?: string;
  /** Opaque diagnostics reference of the producing turn (diag_v1 only). */
  turn_ref?: string;
}

/** Hub-authorized cross-conversation source reference (camelCase HTTP form). */
export interface AuthorizedSourceRef {
  conversationId: string;
  messageId: string;
  conversationKind: 'thread' | 'dm';
  conversationKey: string;
  projectId?: string;
  projectSlug?: string;
  conversationName: string;
  senderName: string;
  createdAt: string;
  permalink: string;
  excerpt?: string;
}

/** Hub-authorized cross-conversation source reference (snake_case WS / updates HTTP form). */
export interface SourceRefWire {
  conversation_id: string;
  message_id: string;
  conversation_kind: 'thread' | 'dm';
  conversation_key: string;
  project_id?: string;
  project_slug?: string;
  conversation_name: string;
  sender_name: string;
  created_at: string;
  permalink: string;
  excerpt?: string;
}

/**
 * Normalizes either camelCase (`AuthorizedSourceRef`) or snake_case (`SourceRefWire`)
 * Hub-resolved source reference metadata into canonical `AuthorizedSourceRef`.
 * Returns `undefined` when required fields are missing or malformed.
 */
export function normalizeSourceRef(
  raw: AuthorizedSourceRef | SourceRefWire | null | undefined
): AuthorizedSourceRef | undefined {
  if (!raw || typeof raw !== 'object') return undefined;
  const r = raw as unknown as Record<string, unknown>;
  const conversationId =
    typeof r.conversationId === 'string'
      ? r.conversationId.trim()
      : typeof r.conversation_id === 'string'
        ? r.conversation_id.trim()
        : '';
  const messageId =
    typeof r.messageId === 'string'
      ? r.messageId.trim()
      : typeof r.message_id === 'string'
        ? r.message_id.trim()
        : '';
  const rawKind =
    typeof r.conversationKind === 'string'
      ? r.conversationKind
      : typeof r.conversation_kind === 'string'
        ? r.conversation_kind
        : '';
  const conversationKey =
    typeof r.conversationKey === 'string'
      ? r.conversationKey.trim()
      : typeof r.conversation_key === 'string'
        ? r.conversation_key.trim()
        : '';
  const permalink = typeof r.permalink === 'string' ? r.permalink.trim() : '';
  if (
    !conversationId ||
    !messageId ||
    (rawKind !== 'thread' && rawKind !== 'dm') ||
    !conversationKey ||
    !permalink
  ) {
    return undefined;
  }
  const projectId =
    typeof r.projectId === 'string'
      ? r.projectId.trim()
      : typeof r.project_id === 'string'
        ? r.project_id.trim()
        : '';
  const projectSlug =
    typeof r.projectSlug === 'string'
      ? r.projectSlug.trim()
      : typeof r.project_slug === 'string'
        ? r.project_slug.trim()
        : '';
  const conversationName =
    typeof r.conversationName === 'string'
      ? r.conversationName.trim()
      : typeof r.conversation_name === 'string'
        ? r.conversation_name.trim()
        : '';
  const senderName =
    typeof r.senderName === 'string'
      ? r.senderName.trim()
      : typeof r.sender_name === 'string'
        ? r.sender_name.trim()
        : '';
  const createdAt =
    typeof r.createdAt === 'string'
      ? r.createdAt.trim()
      : typeof r.created_at === 'string'
        ? r.created_at.trim()
        : '';
  const excerpt = typeof r.excerpt === 'string' ? r.excerpt.trim() : '';
  return {
    conversationId,
    messageId,
    conversationKind: rawKind,
    conversationKey,
    ...(projectId ? { projectId } : {}),
    ...(projectSlug ? { projectSlug } : {}),
    conversationName,
    senderName,
    createdAt,
    permalink,
    ...(excerpt ? { excerpt } : {}),
  };
}

/** Converts a normalized `AuthorizedSourceRef` to snake_case wire form. */
export function toSourceRefWire(
  ref: AuthorizedSourceRef | null | undefined
): SourceRefWire | undefined {
  if (!ref) return undefined;
  return {
    conversation_id: ref.conversationId,
    message_id: ref.messageId,
    conversation_kind: ref.conversationKind,
    conversation_key: ref.conversationKey,
    ...(ref.projectId ? { project_id: ref.projectId } : {}),
    ...(ref.projectSlug ? { project_slug: ref.projectSlug } : {}),
    conversation_name: ref.conversationName,
    sender_name: ref.senderName,
    created_at: ref.createdAt,
    permalink: ref.permalink,
    ...(ref.excerpt ? { excerpt: ref.excerpt } : {}),
  };
}

/**
 * Builds the exact expected canonical relative chat route for an
 * `AuthorizedSourceRef`, or `null` if required fields are missing.
 */
export function canonicalSourceRefPermalink(ref: AuthorizedSourceRef): string | null {
  if (!ref.messageId || !ref.conversationKey) return null;
  if (ref.conversationKind === 'thread') {
    if (!ref.projectId) return null;
    return `/chat/space/${encodeURIComponent(ref.projectId)}/thread/${encodeURIComponent(ref.conversationKey)}#msg-${encodeURIComponent(ref.messageId)}`;
  }
  if (ref.conversationKind === 'dm') {
    return `/chat/dm/${encodeURIComponent(ref.conversationKey)}#msg-${encodeURIComponent(ref.messageId)}`;
  }
  return null;
}

/**
 * Validates that `ref.permalink` matches the exact canonical route and `#msg-<id>`
 * fragment derived from `ref`'s re-authorized fields.
 */
export function isValidAuthorizedSourceRefPermalink(ref: AuthorizedSourceRef): boolean {
  const expected = canonicalSourceRefPermalink(ref);
  return expected !== null && ref.permalink === expected;
}

export interface ReplyCardMessage {
  v: 1;
  type: 'reply.card';
  epoch: number;
  message_id: string;
  reply_to_message_id?: string;
  sender: string;
  project: string;
  summary: string;
  link?: string;
  source_ref?: SourceRefWire;
  arrival_seq: number;
  playback_state: CardPlaybackState;
  has_remainder?: boolean;
  /** Echoes CardActionMessage.attempt_id when play_retry_v1 is negotiated. */
  attempt_id?: string;
  /** Closed-set diagnostic reason when playback_state is speech_failed and diag_v1 is negotiated. */
  speech_failed_reason?: string;
  recap_outcome?: RecapOutcome;
  /** Additive continuity fields populated when "continuity" is negotiated on scion.voice.v1.ext. */
  replay_offered?: boolean;
  prior_attempt?: boolean;
  /** True once an approved spoken summary rendition exists for this reply (reply_renderer_v1). */
  has_summary?: boolean;
  /** Rendition associated with the current playback_state (reply_renderer_v1). */
  active_rendition?: RenditionKind;
  /** Monotonic per-delegate revision when emitted on scion.voice.v1.feed or newer with reply_state_v1. */
  revision?: number;
  /** Per-delegate revision at which this pending reply was created. */
  created_revision?: number;
  /** Opaque diagnostics references (diag_v1 only); never grant access. */
  reply_ref?: string;
  linked_turn_ref?: string;
  play_ref?: string;
}

export interface ReplyStateChangedMessage {
  v: 1;
  type: 'reply.state_changed';
  epoch: number;
  revision: number;
  kind: ReplyStateChangedKind;
  dismissed_message_ids?: string[];
  completed_message_ids?: string[];
  cleared_played_message_ids?: string[];
}

/** Authorized parent dispatch metadata returned by GET /api/v1/delegate/replies. */
export interface PendingReplyParentView {
  messageId: string;
  dispatchedAt: string;
  recipientSlug: string;
  projectId?: string;
  projectSlug?: string;
  accepted: boolean;
}

/** One element of GET /api/v1/delegate/replies (pkg/hub/delegate PendingReplyView). */
export interface PendingReplyView {
  id?: string;
  delegateId?: string;
  conversationId?: string;
  messageId: string;
  senderAgentId?: string;
  senderAgentSlug?: string;
  projectId?: string;
  projectSlug?: string;
  body?: string;
  state?: 'pending' | 'presented';
  createdAt?: string;
  presentedAt?: string;
  recappedAt?: string;
  recapOutcome?: RecapOutcome;
  created_revision?: number;
  updated_revision?: number;
  replyToMessageId?: string;
  parent?: PendingReplyParentView;
  sourceRef?: AuthorizedSourceRef;
}

/** Response returned by GET /api/v1/delegate/replies. */
export interface ListRepliesResponse {
  delegateId?: string;
  revision?: number;
  total_pending_count?: number;
  replies?: PendingReplyView[] | null;
}

/** One element of GET /api/v1/delegate/interactions completedReplies. */
export interface CompletedReplyView {
  id?: string;
  delegateId?: string;
  conversationId?: string;
  messageId: string;
  senderAgentId?: string;
  senderAgentSlug?: string;
  projectId?: string;
  projectSlug?: string;
  body?: string;
  state?: 'acknowledged';
  ackReason?: 'completed';
  createdAt?: string;
  acknowledgedAt?: string;
  first_completed_at?: string;
  updated_revision?: number;
  replyToMessageId?: string;
  parent?: PendingReplyParentView;
  sourceRef?: AuthorizedSourceRef;
}

/** Response returned by GET /api/v1/delegate/interactions. */
export interface ListInteractionsResponse {
  delegateId?: string;
  revision?: number;
  dispatches?: PendingReplyParentView[] | null;
  completedReplies?: CompletedReplyView[] | null;
}

export type AckReplyOutcome = 'dismissed' | 'already_completed' | 'already_dismissed' | 'completed';

/** Response returned by POST /api/v1/delegate/replies/{id}/ack. */
export interface AckReplyResponse {
  id: string;
  message_id?: string;
  state: string;
  outcome?: AckReplyOutcome;
  first_completed_at?: string;
  revision?: number;
}

export type ReplyBatchMode = 'snapshot' | 'explicit_ids';

/** Request payload for POST /api/v1/delegate/replies/bulk-dismiss. */
export interface BulkDismissRepliesRequest {
  action_id?: string;
  mode: ReplyBatchMode;
  as_of_revision: number;
  known_reply_ids?: string[];
  reply_ids?: string[];
}

/** Response returned by POST /api/v1/delegate/replies/bulk-dismiss. */
export interface BulkDismissRepliesResponse {
  action_id?: string;
  revision: number;
  dismissed_ids: string[];
  dismissed_message_ids: string[];
  already_completed_ids: string[];
  already_completed_message_ids: string[];
  already_dismissed_ids: string[];
  unconfirmed_ids: string[];
}

/** Request payload for POST /api/v1/delegate/interactions/clear-played. */
export interface ClearPlayedRepliesRequest {
  action_id?: string;
  mode: ReplyBatchMode;
  as_of_revision: number;
  known_reply_ids?: string[];
  reply_ids?: string[];
}

/** Response returned by POST /api/v1/delegate/interactions/clear-played. */
export interface ClearPlayedRepliesResponse {
  action_id?: string;
  revision: number;
  cleared_ids: string[];
  cleared_message_ids: string[];
  unconfirmed_ids: string[];
}

export interface PlaybackStartMessage {
  v: 1;
  type: 'playback.start';
  epoch: number;
  playback_id: string;
  stream_id: number;
  generation: number;
  message_ids?: string[];
  kind: PlaybackKind;
  audio: AudioFormat;
  total_frames?: number;
  start_seq: number;
  /** Echoes CardActionMessage.attempt_id when play_retry_v1 is negotiated. */
  attempt_id?: string;
  /** Closed-set diagnostic reason when playback_state is speech_failed and diag_v1 is negotiated. */
  speech_failed_reason?: string;
  /** Spoken rendition for reply playback (reply_renderer_v1). */
  rendition?: RenditionKind;
  /** Hub-asserted positive signal that a reply or catchup_recap stream was explicitly user-initiated (ext subprotocol). */
  user_initiated?: boolean;
}

export interface PlaybackEndMessage {
  v: 1;
  type: 'playback.end';
  epoch: number;
  playback_id: string;
  generation: number;
  reason: PlaybackEndReason;
  last_sent_seq: number;
  message?: string;
}

export interface CaptionUpdateMessage {
  v: 1;
  type: 'caption.update';
  epoch: number;
  speaker: CaptionSpeaker;
  span_id: string;
  seq: number;
  text: string;
  final: boolean;
  interrupted?: boolean;
  playback_id?: string;
  generation?: number;
  request_id?: string;
  utterance_id?: string;
  /** Present only when offer_status_v1 is negotiated and the caption is a catch-up or remainder offer. */
  offer_kind?: OfferKind;
  /** Live pending reply IDs referenced by an offer or recap caption. */
  message_ids?: string[];
  recap_id?: string;
  recap_status?: RecapStatus;
  /** Spoken rendition for reply captions (reply_renderer_v1). */
  rendition?: RenditionKind;
  /** Echoes CardActionMessage.attempt_id for reply captions (reply_renderer_v1). */
  attempt_id?: string;
  /** Present only when direct_answers is negotiated on non-dispatch assistant captions. */
  outcome_kind?: DirectOutcomeKind;
  /** Opaque diagnostics reference of the turn this caption belongs to (diag_v1 only). */
  turn_ref?: string;
}

export interface SessionErrorMessage {
  v: 1;
  type: 'session.error';
  epoch?: number;
  code: SessionErrorCode;
  stage?: SessionErrorStage;
  message: string;
  recoverable: boolean;
  request_id?: string;
  /** Present only on sessions that negotiated automatic turns. */
  utterance_id?: string;
  /** Card-scoped reply message_id; emitted only when play_retry_v1 is negotiated. */
  message_id?: string;
  /** Echoes CardActionMessage.attempt_id; emitted only when play_retry_v1 is negotiated. */
  attempt_id?: string;
  /** Opaque diagnostics reference of the admitted turn (diag_v1 only). */
  turn_ref?: string;
  /** Short-lived opaque support reference; emitted only when diag_v1 is negotiated. */
  support_ref?: string;
  /** External safe close_reason enum; emitted only when diag_v1 is negotiated. */
  close_reason?: string;
  /** Closed-set speech_failed_reason enum; emitted only when diag_v1 is negotiated. */
  speech_failed_reason?: string;
}

export type AnswerSourceState =
  | 'checking'
  | 'verified'
  | 'unverified_fallback'
  | 'unavailable'
  | 'unavailable_here'
  | 'read_failed'
  | 'ambiguous'
  | 'access_changed'
  | 'lookup_timeout';
export type AnswerKind = 'recall' | 'status' | 'mixed' | 'direct' | 'projects' | 'inbox';
/** Closed refinement of an unavailable answer.source (inbox_read_v1). */
export type AnswerReason = 'unavailable_here' | 'read_failed' | 'ambiguous';
export type InboxGroupId =
  | 'decisions'
  | 'reviews_to_address'
  | 'reviews_requested'
  | 'agent_questions'
  | 'agent_secrets'
  | 'pending_secrets'
  | 'agent_commands'
  | 'unread_conversations';
export type InboxGroupState = 'ok' | 'not_enabled' | 'unavailable' | 'timed_out' | 'failed';
export interface InboxGroupCount {
  id: InboxGroupId;
  state: InboxGroupState;
  count: number;
  capped: boolean;
}
/** Closed Inbox projection carried by answer.source (answer_kind "inbox"). */
export interface AnswerInbox {
  generated_at: string;
  partial: boolean;
  complete: boolean;
  total: number;
  total_capped: boolean;
  href: '/profile/inbox';
  groups: InboxGroupCount[];
}
export type AnswerSourceKind = 'reply' | 'sent' | 'lifecycle' | 'assistant' | 'hub';
export type AnswerHeard = 'played' | 'unheard' | 'dismissed' | 'expired_unheard';
export type AnswerDelivery = 'sent' | 'failed' | 'pending' | 'unknown_no_receipt';

export interface AnswerSourceLifecycle {
  phase: string;
  activity?: string;
  observed_at?: string;
  stale?: boolean;
}

export interface AnswerSourceCardRef {
  message_id?: string;
  span_id?: string;
  kind: 'reply' | 'sent' | 'assistant';
}

export interface AnswerSourceEntry {
  ref: string;
  kind: AnswerSourceKind;
  label: string;
  agent?: string;
  project?: string;
  recorded_at?: string;
  mentions?: string[];
  lifecycle?: AnswerSourceLifecycle;
  delivery?: AnswerDelivery;
  heard?: AnswerHeard;
  verified_link?: boolean;
  card_ref?: AnswerSourceCardRef;
}

export interface AnswerSourceMessage {
  v: 1;
  type: 'answer.source';
  epoch: number;
  utterance_id: string;
  request_id?: string;
  state: AnswerSourceState;
  answer_kind?: AnswerKind;
  sources?: AnswerSourceEntry[];
  ask_update?: { action_id: string; label: string };
  as_of?: string;
  memory_used?: MemoryUsedRef[];
  reason?: AnswerReason;
  inbox?: AnswerInbox;
}

export interface MemoryStatusMessage {
  v: 1;
  type: 'memory.status';
  epoch: number;
  state: MemoryStatusState;
  memory_version: number;
  loaded_count: number;
  saved_count: number;
  invalidated_entry_ids?: string[];
}

export interface MemoryProposalMessage {
  v: 1;
  type: 'memory.proposal';
  epoch: number;
  utterance_id?: string;
  proposal_id: string;
  proposal_memory_version: number;
  kind: MemoryEntryKind;
  key: string;
  value: string;
  display_text: string;
  scope: MemoryEntryScope;
  project_id?: string;
  project_label?: string;
  at_limit: boolean;
  conflict_existing_id?: string;
}

export interface MemoryInvalidatedMessage {
  v: 1;
  type: 'memory.invalidated';
  epoch: number;
  utterance_id?: string;
  memory_version: number;
  invalidated_entry_ids?: string[];
  reason: MemoryInvalidatedReason;
}

export interface MemoryUsedRef {
  entry_id: string;
  kind: MemoryEntryKind;
  key: string;
  value: string;
  scope: MemoryEntryScope;
  scope_label: string;
  display_label: string;
}

export interface ProactiveCardMessage {
  v: 1;
  type: 'proactive.card';
  epoch: number;
  update_id: string;
  source_message_id?: string;
  cursor_seq: number;
  revision: number;
  sender: string;
  project: string;
  category: string;
  topic?: string;
  topic_revision?: number;
  topic_state: string;
  delivery_status: string;
  attempt_state?: string;
  summary: string;
  decision_id?: string;
  source_ref?: SourceRefWire;
  replay_offered?: boolean;
  created_at: string;
}

export interface ProactiveDigestMessage {
  v: 1;
  type: 'proactive.digest';
  epoch: number;
  digest_id: string;
  update_ids: string[];
  update_count: number;
  project_count: number;
  prompt: string;
}

export interface AppReadinessAckMessage {
  v: 1;
  type: 'app.readiness.ack';
  epoch: number;
  seq: number;
  ready: boolean;
}

export type ServerVoiceMessage =
  | AnswerSourceMessage
  | SessionReadyMessage
  | SessionHelpMessage
  | TurnCommittedMessage
  | ToolResultMessage
  | DraftUpdateMessage
  | ReplyCardMessage
  | ReplyStateChangedMessage
  | ProactiveCardMessage
  | ProactiveDigestMessage
  | AppReadinessAckMessage
  | PlaybackStartMessage
  | PlaybackEndMessage
  | PlaybackLeaseMessage
  | CaptionUpdateMessage
  | SessionErrorMessage
  | SessionCloseMessage
  | MemoryStatusMessage
  | MemoryProposalMessage
  | MemoryInvalidatedMessage;

function trimId(id: string): string {
  let clean = '';
  for (let i = 0; i < id.length && clean.length < MAX_ID_LENGTH; i++) {
    const code = id.charCodeAt(i);
    if (code >= 0x20 && code !== 0x7f) {
      clean += id[i];
    }
  }
  return clean;
}

function trimReason(reason: string): string {
  return reason.length > MAX_REASON_LENGTH ? reason.slice(0, MAX_REASON_LENGTH) : reason;
}

function sanitizeCursor(cursor: PlaybackCursor): PlaybackCursor {
  if (
    cursor.last_acked_seq < -1 ||
    cursor.committed_seq < cursor.last_acked_seq ||
    cursor.buffered_seq < cursor.committed_seq
  ) {
    throw new Error('Invalid playback cursor sequence ordering');
  }
  const out: PlaybackCursor = {
    last_acked_seq: cursor.last_acked_seq,
    committed_seq: cursor.committed_seq,
    buffered_seq: cursor.buffered_seq,
  };
  if (cursor.playback_id) out.playback_id = trimId(cursor.playback_id);
  if (cursor.generation && cursor.generation >= 1) out.generation = cursor.generation;
  if (cursor.completed_ids && cursor.completed_ids.length > 0) {
    out.completed_ids = cursor.completed_ids.slice(-MAX_CURSOR_IDS).map(trimId);
  }
  if (cursor.superseded_ids && cursor.superseded_ids.length > 0) {
    out.superseded_ids = cursor.superseded_ids.slice(-MAX_CURSOR_IDS).map(trimId);
  }
  return out;
}

/**
 * Serializes a client control envelope into strict v1 JSON (zero extra fields,
 * bounded IDs/reasons/cursor arrays).
 */
export function encodeClientMessage(msg: ClientVoiceMessage): string {
  switch (msg.type) {
    case 'session.hello': {
      validateAudioFormat(msg.audio);
      const out: SessionHelloMessage = {
        v: VOICE_PROTOCOL_VERSION,
        type: 'session.hello',
        client_kind: 'web',
        audio: {
          encoding: msg.audio.encoding,
          sample_rate_hz: msg.audio.sample_rate_hz,
          channels: msg.audio.channels,
          frame_duration_ms: msg.audio.frame_duration_ms,
        },
      };
      if (msg.session_id) out.session_id = trimId(msg.session_id);
      if (msg.requested_credit_window !== undefined) {
        if (
          !Number.isInteger(msg.requested_credit_window) ||
          msg.requested_credit_window < MIN_CREDIT_WINDOW_FRAMES ||
          msg.requested_credit_window > MAX_CREDIT_WINDOW_FRAMES
        ) {
          throw new Error(`Invalid requested_credit_window: ${msg.requested_credit_window}`);
        }
        out.requested_credit_window = msg.requested_credit_window;
      }
      if (msg.cursor) out.cursor = sanitizeCursor(msg.cursor);
      if (msg.capabilities && msg.capabilities.length > 0) {
        const filtered: VoiceSessionCapability[] = [];
        for (const c of msg.capabilities) {
          if (
            KNOWN_SESSION_CAPABILITIES.has(c) &&
            c.length <= MAX_CAPABILITY_LENGTH &&
            !filtered.includes(c)
          ) {
            filtered.push(c);
          }
          if (filtered.length >= MAX_HELLO_CAPABILITIES) break;
        }
        if (filtered.length > 0) {
          out.capabilities = filtered;
        }
      }
      if (typeof msg.time_zone === 'string' && msg.time_zone.trim().length > 0) {
        out.time_zone = msg.time_zone.trim().slice(0, MAX_ID_LENGTH);
      }
      if (typeof msg.continuation_id === 'string' && msg.continuation_id.trim().length > 0) {
        const clean = trimId(msg.continuation_id.trim());
        if (clean) out.continuation_id = clean;
      }
      if (typeof msg.device_id === 'string' && msg.device_id.trim().length > 0) {
        const clean = trimId(msg.device_id.trim());
        if (clean) out.device_id = clean;
      }
      if (typeof msg.installation_id === 'string' && msg.installation_id.trim().length > 0) {
        const clean = trimId(msg.installation_id.trim());
        if (clean) out.installation_id = clean;
      }
      if (msg.claim_playback === true) {
        out.claim_playback = true;
      }
      if (msg.visible === true) {
        out.visible = true;
      }
      if (msg.audio_ready === true) {
        out.audio_ready = true;
      }
      return JSON.stringify(out);
    }
    case 'input.start': {
      validateAudioFormat(msg.audio);
      if (msg.epoch < 1 || msg.stream_id < 1 || !msg.utterance_id) {
        throw new Error('Invalid input.start parameters');
      }
      const out: InputStartMessage = {
        v: VOICE_PROTOCOL_VERSION,
        type: 'input.start',
        epoch: msg.epoch,
        utterance_id: trimId(msg.utterance_id),
        stream_id: msg.stream_id,
        trigger: msg.trigger,
        audio: {
          encoding: msg.audio.encoding,
          sample_rate_hz: msg.audio.sample_rate_hz,
          channels: msg.audio.channels,
          frame_duration_ms: msg.audio.frame_duration_ms,
        },
      };
      return JSON.stringify(out);
    }
    case 'input.end': {
      if (msg.epoch < 1 || msg.stream_id < 1 || !msg.utterance_id) {
        throw new Error('Invalid input.end parameters');
      }
      if (
        msg.disposition === 'commit' &&
        (msg.reason === 'cancel' || msg.reason === 'transport_lost')
      ) {
        throw new Error(`Input end reason "${msg.reason}" requires discard disposition`);
      }
      const out: InputEndMessage = {
        v: VOICE_PROTOCOL_VERSION,
        type: 'input.end',
        epoch: msg.epoch,
        utterance_id: trimId(msg.utterance_id),
        stream_id: msg.stream_id,
        disposition: msg.disposition,
        reason: msg.reason,
      };
      return JSON.stringify(out);
    }
    case 'playback.ack': {
      if (msg.epoch < 1 || !msg.playback_id || msg.generation < 1 || msg.seq < -1) {
        throw new Error('Invalid playback.ack parameters');
      }
      const out: PlaybackAckMessage = {
        v: VOICE_PROTOCOL_VERSION,
        type: 'playback.ack',
        epoch: msg.epoch,
        playback_id: trimId(msg.playback_id),
        generation: msg.generation,
        seq: msg.seq,
        status: msg.status,
      };
      if (msg.credit_grant !== undefined && msg.credit_grant > 0) {
        out.credit_grant = Math.min(MAX_CREDIT_WINDOW_FRAMES, Math.floor(msg.credit_grant));
      }
      return JSON.stringify(out);
    }
    case 'recap.presented': {
      const recapId = trimId(msg.recap_id);
      const playbackId = trimId(msg.playback_id);
      if (
        !Number.isInteger(msg.epoch) ||
        msg.epoch < 1 ||
        !recapId ||
        !playbackId ||
        !Number.isInteger(msg.generation) ||
        msg.generation < 1
      ) {
        throw new Error('Invalid recap.presented parameters');
      }
      const out: RecapPresentedMessage = {
        v: VOICE_PROTOCOL_VERSION,
        type: 'recap.presented',
        epoch: msg.epoch,
        recap_id: recapId,
        playback_id: playbackId,
        generation: msg.generation,
      };
      return JSON.stringify(out);
    }
    case 'playback.claim': {
      if (msg.epoch < 1 || (msg.action !== 'claim' && msg.action !== 'release')) {
        throw new Error('Invalid playback.claim parameters');
      }
      const out: PlaybackClaimMessage = {
        v: VOICE_PROTOCOL_VERSION,
        type: 'playback.claim',
        epoch: msg.epoch,
        action: msg.action,
      };
      return JSON.stringify(out);
    }
    case 'card.action': {
      if (msg.epoch < 1) {
        throw new Error('Invalid card.action parameters');
      }
      if (msg.action === 'ask_update') {
        if (msg.epoch < 1 || !msg.action_id || msg.message_id) {
          throw new Error('Invalid card.action parameters');
        }
        return JSON.stringify({
          v: VOICE_PROTOCOL_VERSION,
          type: 'card.action',
          epoch: msg.epoch,
          action: 'ask_update',
          action_id: trimId(msg.action_id),
        } satisfies CardActionMessage);
      }
      if (msg.action === 'clear_focus') {
        return JSON.stringify({
          v: VOICE_PROTOCOL_VERSION,
          type: 'card.action',
          epoch: msg.epoch,
          action: 'clear_focus',
        } satisfies CardActionMessage);
      }
      if (msg.action === 'cancel_memory') {
        if (!msg.proposal_id) {
          throw new Error('card.action cancel_memory requires proposal_id');
        }
        const out: CardActionMessage = {
          v: VOICE_PROTOCOL_VERSION,
          type: 'card.action',
          epoch: msg.epoch,
          proposal_id: trimId(msg.proposal_id),
          action: msg.action,
        };
        return JSON.stringify(out);
      }
      if (msg.action === 'retry_memory') {
        const out: CardActionMessage = {
          v: VOICE_PROTOCOL_VERSION,
          type: 'card.action',
          epoch: msg.epoch,
          action: msg.action,
        };
        return JSON.stringify(out);
      }
      if (!msg.message_id) {
        throw new Error('Invalid card.action parameters');
      }
      const out: CardActionMessage = {
        v: VOICE_PROTOCOL_VERSION,
        type: 'card.action',
        epoch: msg.epoch,
        message_id: trimId(msg.message_id),
        action: msg.action,
      };
      if (msg.attempt_id !== undefined && msg.attempt_id !== '') {
        if (msg.action !== 'selected') {
          throw new Error('attempt_id is only valid for selected card actions');
        }
        if (msg.attempt_id.length > MAX_ID_LENGTH || !/^[A-Za-z0-9_-]+$/.test(msg.attempt_id)) {
          throw new Error('Invalid card.action attempt_id');
        }
        out.attempt_id = msg.attempt_id;
      }
      if (msg.rendition !== undefined) {
        if (msg.action !== 'selected') {
          throw new Error('rendition is only valid for selected card actions');
        }
        if (msg.rendition !== 'summary' && msg.rendition !== 'full') {
          throw new Error(`Invalid card.action rendition: ${String(msg.rendition)}`);
        }
        out.rendition = msg.rendition;
      }
      return JSON.stringify(out);
    }
    case 'draft.action': {
      if (msg.epoch < 1 || !msg.action_id) {
        throw new Error('Invalid draft.action parameters');
      }
      if (!CLIENT_EMITTABLE_DRAFT_ACTIONS.has(msg.action)) {
        throw new Error(`Unsupported client draft.action kind: ${String(msg.action)}`);
      }
      if (msg.action === 'compose') {
        if (msg.token) {
          throw new Error('draft.action compose must not carry token');
        }
        const agentId = msg.agent_id?.trim() ?? '';
        const body = msg.body ?? '';
        if (!agentId) {
          throw new Error('draft.action compose requires non-empty agent_id');
        }
        if (!body.trim()) {
          throw new Error('draft.action compose requires non-empty body');
        }
        if (utf8ByteLength(body) > MAX_DRAFT_BODY_BYTES) {
          throw new Error(`draft.action compose body exceeds ${MAX_DRAFT_BODY_BYTES} UTF-8 bytes`);
        }
        const optionalDraftId = msg.draft_id?.trim() ?? '';
        const out: DraftActionMessage = {
          v: VOICE_PROTOCOL_VERSION,
          type: 'draft.action',
          epoch: msg.epoch,
          ...(optionalDraftId ? { draft_id: trimId(optionalDraftId) } : {}),
          action_id: trimId(msg.action_id),
          action: 'compose',
          agent_id: trimId(agentId),
          body,
        };
        return JSON.stringify(out);
      }
      if (msg.action === 'edit') {
        if (msg.agent_id !== undefined) {
          throw new Error('draft.action edit must not carry agent_id');
        }
        if (
          !msg.draft_id ||
          typeof msg.revision !== 'number' ||
          !Number.isInteger(msg.revision) ||
          msg.revision < 1
        ) {
          throw new Error('Invalid draft.action parameters');
        }
        if (!msg.token) {
          throw new Error('draft.action edit requires non-empty token');
        }
        const body = msg.body ?? '';
        if (!body.trim()) {
          throw new Error('draft.action edit requires non-empty body');
        }
        if (utf8ByteLength(body) > MAX_DRAFT_BODY_BYTES) {
          throw new Error(`draft.action edit body exceeds ${MAX_DRAFT_BODY_BYTES} UTF-8 bytes`);
        }
        const out: DraftActionMessage = {
          v: VOICE_PROTOCOL_VERSION,
          type: 'draft.action',
          epoch: msg.epoch,
          draft_id: trimId(msg.draft_id),
          revision: msg.revision,
          token: trimId(msg.token),
          action_id: trimId(msg.action_id),
          action: 'edit',
          body,
        };
        return JSON.stringify(out);
      }
      if (msg.agent_id !== undefined || msg.body !== undefined) {
        throw new Error(`draft.action ${msg.action} must not carry agent_id or body`);
      }
      if (
        !msg.draft_id ||
        typeof msg.revision !== 'number' ||
        !Number.isInteger(msg.revision) ||
        msg.revision < 1
      ) {
        throw new Error('Invalid draft.action parameters');
      }
      if ((msg.action === 'send' || msg.action === 'cancel') && !msg.token) {
        throw new Error(`draft.action ${msg.action} requires non-empty token`);
      }
      const out: DraftActionMessage = {
        v: VOICE_PROTOCOL_VERSION,
        type: 'draft.action',
        epoch: msg.epoch,
        draft_id: trimId(msg.draft_id),
        revision: msg.revision,
        ...((msg.action === 'send' || msg.action === 'cancel') && msg.token
          ? { token: trimId(msg.token) }
          : {}),
        action_id: trimId(msg.action_id),
        action: msg.action,
      };
      return JSON.stringify(out);
    }
    case 'activity.update': {
      if (msg.epoch < 1) {
        throw new Error('Invalid activity.update epoch');
      }
      const out: ActivityUpdateMessage = {
        v: VOICE_PROTOCOL_VERSION,
        type: 'activity.update',
        epoch: msg.epoch,
        presence: msg.presence,
      };
      if (msg.active_view) out.active_view = trimId(msg.active_view);
      if (msg.mic_state) out.mic_state = msg.mic_state;
      if (typeof msg.visible === 'boolean') out.visible = msg.visible;
      if (typeof msg.audio_ready === 'boolean') out.audio_ready = msg.audio_ready;
      if (typeof msg.user_hesitating === 'boolean') out.user_hesitating = msg.user_hesitating;
      return JSON.stringify(out);
    }
    case 'debug.playback.status': {
      // Frames are built and validated by buildDebugPlaybackStatusFrame; only
      // fence a bad epoch here and serialize the closed field set.
      if (!Number.isSafeInteger(msg.epoch) || msg.epoch < 1) {
        throw new Error('Invalid debug.playback.status epoch');
      }
      return JSON.stringify(msg);
    }
    case 'app.readiness': {
      if (msg.epoch < 1) {
        throw new Error('Invalid app.readiness epoch');
      }
      if (msg.seq !== undefined && (!Number.isSafeInteger(msg.seq) || msg.seq < 1)) {
        throw new Error('Invalid app.readiness seq');
      }
      const out: AppReadinessMessage = {
        v: VOICE_PROTOCOL_VERSION,
        type: 'app.readiness',
        epoch: msg.epoch,
        ...(msg.seq !== undefined ? { seq: msg.seq } : {}),
        visible: msg.visible === true,
        audio_ready: msg.audio_ready === true,
        mic_state: msg.mic_state,
      };
      return JSON.stringify(out);
    }
    case 'session.cancel': {
      if (msg.epoch < 1 || msg.generation < 1 || !msg.reason) {
        throw new Error('Invalid session.cancel parameters');
      }
      const out: SessionCancelMessage = {
        v: VOICE_PROTOCOL_VERSION,
        type: 'session.cancel',
        epoch: msg.epoch,
        generation: msg.generation,
        reason: trimReason(msg.reason),
      };
      if (msg.playback_id) out.playback_id = trimId(msg.playback_id);
      return JSON.stringify(out);
    }
    case 'session.silence': {
      if (msg.epoch < 1) {
        throw new Error('Invalid session.silence epoch');
      }
      if (msg.scope !== 'audio_only' && msg.scope !== 'all_pending') {
        throw new Error(`Invalid session.silence scope: ${String(msg.scope)}`);
      }
      const out: SessionSilenceMessage = {
        v: VOICE_PROTOCOL_VERSION,
        type: 'session.silence',
        epoch: msg.epoch,
        scope: msg.scope,
      };
      return JSON.stringify(out);
    }
    case 'session.close': {
      const out: SessionCloseMessage = {
        v: VOICE_PROTOCOL_VERSION,
        type: 'session.close',
        code: msg.code,
      };
      if (msg.epoch !== undefined && msg.epoch >= 1) out.epoch = msg.epoch;
      if (msg.reason) out.reason = trimReason(msg.reason);
      return JSON.stringify(out);
    }
  }
}

const VALID_DRAFT_STATES = new Set<string>([
  'draft',
  'composer',
  'sending',
  'accepted',
  'delivery_unconfirmed',
  'failed',
  'canceled',
  'expired',
]);

const VALID_DRAFT_ACTIONS = new Set<string>([
  'send',
  'edit',
  'cancel',
  'check_status',
  'dismiss',
  'compose',
]);

const CLIENT_EMITTABLE_DRAFT_ACTIONS = new Set<string>([
  'send',
  'edit',
  'cancel',
  'check_status',
  'dismiss',
  'compose',
]);

const VALID_DRAFT_FAILURE_CODES = new Set<string>([
  'unavailable',
  'rate_limited',
  'stale_destination',
  'denied',
]);

const VALID_DRAFT_CANCEL_REASONS = new Set<string>(['user', 'superseded', 'withdrawn']);

const KNOWN_SERVER_TYPES = new Set<string>([
  'session.ready',
  'session.help',
  'turn.committed',
  'tool.result',
  'draft.update',
  'reply.card',
  'reply.state_changed',
  'playback.start',
  'playback.end',
  'playback.lease',
  'caption.update',
  'answer.source',
  'session.error',
  'session.close',
  'memory.status',
  'memory.proposal',
  'memory.invalidated',
  'proactive.card',
  'proactive.digest',
  'app.readiness.ack',
]);

const VALID_MEMORY_STATUS_STATES = new Set<string>([
  'active',
  'paused',
  'empty',
  'degraded_slow',
  'unavailable',
]);

const VALID_MEMORY_KINDS = new Set<string>(['alias', 'preference', 'fact']);
const VALID_MEMORY_SCOPES = new Set<string>(['global', 'project']);
const VALID_MEMORY_INVALIDATED_REASONS = new Set<string>([
  'updated',
  'forgotten',
  'paused',
  'cleared',
  'access_changed',
]);

export interface DecodeServerMessageOptions {
  /** Whether the Hub granted the draft capability; when false, draft.update is rejected as unknown. */
  readonly draftGranted?: boolean;
}

/** Parses and validates a Hub -> Client v1 JSON control envelope. */
export function decodeServerMessage(
  raw: string,
  options: DecodeServerMessageOptions = {}
): ServerVoiceMessage {
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    throw new Error('Invalid JSON in voice control message');
  }
  if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
    throw new Error('Voice control message must be a JSON object');
  }
  const obj = parsed as Record<string, unknown>;
  if (obj.v !== VOICE_PROTOCOL_VERSION) {
    throw new Error(`Unsupported voice protocol version: ${String(obj.v)}`);
  }
  if (typeof obj.type !== 'string' || !KNOWN_SERVER_TYPES.has(obj.type)) {
    throw new Error(`Unknown voice control message type: ${String(obj.type)}`);
  }
  if (obj.type === 'draft.update' && options.draftGranted === false) {
    throw new Error('Unknown voice control message type: draft.update');
  }

  switch (obj.type) {
    case 'session.ready': {
      const m = obj as unknown as SessionReadyMessage;
      if (typeof m.session_id !== 'string' || !m.session_id) {
        throw new Error('session.ready missing session_id');
      }
      if (typeof m.epoch !== 'number' || m.epoch < 1) {
        throw new Error('session.ready invalid epoch');
      }
      validateAudioFormat(m.audio);
      if (m.auto_turns !== undefined && typeof m.auto_turns !== 'boolean') {
        throw new Error('session.ready invalid auto_turns');
      }
      if (m.offer_status_v1 !== undefined && typeof m.offer_status_v1 !== 'boolean') {
        throw new Error('session.ready invalid offer_status_v1');
      }
      if (m.play_retry_v1 !== undefined && typeof m.play_retry_v1 !== 'boolean') {
        throw new Error('session.ready invalid play_retry_v1');
      }
      if (m.diag_v1 !== undefined && typeof m.diag_v1 !== 'boolean') {
        throw new Error('session.ready invalid diag_v1');
      }
      if (
        m.support_ref !== undefined &&
        (typeof m.support_ref !== 'string' || m.support_ref.length > MAX_ID_LENGTH)
      ) {
        throw new Error('session.ready invalid support_ref');
      }
      if (m.catchup_recap_v1 !== undefined && typeof m.catchup_recap_v1 !== 'boolean') {
        throw new Error('session.ready invalid catchup_recap_v1');
      }
      if (m.reply_renderer_v1 !== undefined && typeof m.reply_renderer_v1 !== 'boolean') {
        throw new Error('session.ready invalid reply_renderer_v1');
      }
      if (
        m.spoken_send_verification !== undefined &&
        typeof m.spoken_send_verification !== 'boolean'
      ) {
        throw new Error('session.ready invalid spoken_send_verification');
      }
      if (m.draft !== undefined && typeof m.draft !== 'boolean') {
        throw new Error('session.ready invalid draft');
      }
      if (m.recall !== undefined && typeof m.recall !== 'boolean') {
        throw new Error('session.ready invalid recall');
      }
      if (
        m.capabilities !== undefined &&
        (!Array.isArray(m.capabilities) || !m.capabilities.every((c) => typeof c === 'string'))
      ) {
        throw new Error('session.ready invalid capabilities');
      }
      if (
        m.continuation_id !== undefined &&
        (typeof m.continuation_id !== 'string' || m.continuation_id.length > MAX_ID_LENGTH)
      ) {
        throw new Error('session.ready invalid continuation_id');
      }
      if (m.continuation_verified !== undefined && typeof m.continuation_verified !== 'boolean') {
        throw new Error('session.ready invalid continuation_verified');
      }
      if (m.playback_owner !== undefined && typeof m.playback_owner !== 'boolean') {
        throw new Error('session.ready invalid playback_owner');
      }
      if (
        m.playback_lease_generation !== undefined &&
        (typeof m.playback_lease_generation !== 'number' || m.playback_lease_generation < 0)
      ) {
        throw new Error('session.ready invalid playback_lease_generation');
      }
      if (m.continuity_degraded !== undefined && typeof m.continuity_degraded !== 'boolean') {
        throw new Error('session.ready invalid continuity_degraded');
      }
      if (m.unresolved_intents !== undefined) {
        if (!Array.isArray(m.unresolved_intents)) {
          throw new Error('session.ready invalid unresolved_intents');
        }
        for (const intent of m.unresolved_intents) {
          if (
            !intent ||
            typeof intent !== 'object' ||
            typeof intent.request_id !== 'string' ||
            !intent.request_id ||
            typeof intent.stage !== 'string' ||
            !intent.stage ||
            typeof intent.created_at !== 'string' ||
            typeof intent.reconcile_deadline_at !== 'string'
          ) {
            throw new Error('session.ready invalid unresolved_intents entry');
          }
        }
      }
      if (m.help !== undefined) {
        validateSessionHelpPayload(m.help, 'session.ready');
      }
      if (
        typeof m.credit_window_frames !== 'number' ||
        m.credit_window_frames < MIN_CREDIT_WINDOW_FRAMES ||
        m.credit_window_frames > MAX_CREDIT_WINDOW_FRAMES
      ) {
        throw new Error('session.ready invalid credit_window_frames');
      }
      return m;
    }
    case 'session.help': {
      const m = obj as unknown as SessionHelpMessage;
      if (typeof m.epoch !== 'number' || !Number.isInteger(m.epoch) || m.epoch < 1) {
        throw new Error('session.help invalid epoch');
      }
      validateSessionHelpPayload(m.help, 'session.help');
      return m;
    }
    case 'turn.committed': {
      const m = obj as unknown as TurnCommittedMessage;
      if (
        typeof m.epoch !== 'number' ||
        m.epoch < 1 ||
        typeof m.request_id !== 'string' ||
        !m.request_id ||
        m.request_id.length > MAX_ID_LENGTH ||
        typeof m.stage !== 'string' ||
        !m.stage ||
        typeof m.created_at !== 'string' ||
        !m.created_at
      ) {
        throw new Error('turn.committed missing or invalid required fields');
      }
      if (
        obj.utterance_id !== undefined &&
        (typeof obj.utterance_id !== 'string' || obj.utterance_id.length > MAX_ID_LENGTH)
      ) {
        throw new Error('turn.committed invalid utterance_id');
      }
      return m;
    }
    case 'playback.lease': {
      const m = obj as unknown as PlaybackLeaseMessage;
      if (
        typeof m.epoch !== 'number' ||
        m.epoch < 1 ||
        typeof m.owner !== 'boolean' ||
        typeof m.generation !== 'number' ||
        m.generation < 0
      ) {
        throw new Error('playback.lease missing or invalid required fields');
      }
      if (
        obj.reason !== undefined &&
        (typeof obj.reason !== 'string' || obj.reason.length > MAX_ID_LENGTH)
      ) {
        throw new Error('playback.lease invalid reason');
      }
      if (
        obj.holder_label !== undefined &&
        (typeof obj.holder_label !== 'string' || obj.holder_label.length > MAX_ID_LENGTH)
      ) {
        throw new Error('playback.lease invalid holder_label');
      }
      return m;
    }
    case 'draft.update': {
      const m = obj as unknown as DraftUpdateMessage;
      const strOrUndef = (v: unknown): boolean => v === undefined || typeof v === 'string';
      if (
        typeof m.draft_id !== 'string' ||
        !m.draft_id ||
        typeof m.revision !== 'number' ||
        !Number.isInteger(m.revision) ||
        m.revision < 1 ||
        typeof m.seq !== 'number' ||
        !Number.isInteger(m.seq) ||
        m.seq < 1 ||
        typeof m.state !== 'string' ||
        !VALID_DRAFT_STATES.has(m.state) ||
        !strOrUndef(m.recipient_label) ||
        !strOrUndef(m.project_label) ||
        !strOrUndef(m.body) ||
        !strOrUndef(m.token) ||
        !strOrUndef(m.request_id) ||
        !strOrUndef(m.reason_category) ||
        !strOrUndef(m.expires_at) ||
        !strOrUndef(m.message_id) ||
        (m.actions !== undefined &&
          (!Array.isArray(m.actions) ||
            !m.actions.every((a) => typeof a === 'string' && VALID_DRAFT_ACTIONS.has(a))))
      ) {
        throw new Error('draft.update missing or invalid required fields');
      }
      if (m.state === 'draft' && (!m.token || !m.recipient_label || !m.body)) {
        throw new Error('draft.update in draft state requires recipient_label, body, and token');
      }
      if (m.failure_code !== undefined && !VALID_DRAFT_FAILURE_CODES.has(m.failure_code)) {
        throw new Error(`draft.update invalid failure_code: ${String(m.failure_code)}`);
      }
      if (m.cancel_reason !== undefined && !VALID_DRAFT_CANCEL_REASONS.has(m.cancel_reason)) {
        throw new Error(`draft.update invalid cancel_reason: ${String(m.cancel_reason)}`);
      }
      if (m.last_action !== undefined) {
        if (
          !m.last_action ||
          typeof m.last_action !== 'object' ||
          typeof m.last_action.action_id !== 'string' ||
          (m.last_action.outcome !== 'ok' && m.last_action.outcome !== 'rejected') ||
          !strOrUndef(m.last_action.code)
        ) {
          throw new Error('draft.update invalid last_action');
        }
      }
      return {
        ...m,
        recipient_label: m.recipient_label ?? '',
        project_label: m.project_label ?? '',
        body: m.body ?? '',
        token: m.token ?? '',
        request_id: m.request_id ?? '',
        actions: m.actions ?? [],
      };
    }
    case 'tool.result': {
      const m = obj as unknown as ToolResultMessage;
      if (typeof m.request_id !== 'string' || !m.request_id) {
        throw new Error('tool.result missing request_id');
      }
      if (obj.action_id !== undefined && typeof obj.action_id !== 'string') {
        throw new Error('tool.result invalid action_id');
      }
      if (
        obj.action_id !== undefined &&
        (typeof obj.action_id !== 'string' ||
          obj.action_id.length === 0 ||
          obj.action_id.length > MAX_ID_LENGTH)
      ) {
        throw new Error('tool.result invalid action_id');
      }
      if (
        m.outcome !== 'accepted' &&
        m.outcome !== 'denied' &&
        m.outcome !== 'unknown' &&
        m.outcome !== 'ambiguous'
      ) {
        throw new Error(`tool.result invalid outcome: ${String(m.outcome)}`);
      }
      return m;
    }
    case 'reply.card': {
      const m = obj as unknown as ReplyCardMessage;
      if (
        typeof m.message_id !== 'string' ||
        !m.message_id ||
        typeof m.sender !== 'string' ||
        typeof m.project !== 'string' ||
        typeof m.summary !== 'string' ||
        typeof m.arrival_seq !== 'number' ||
        m.arrival_seq < 1
      ) {
        throw new Error('reply.card missing required fields');
      }
      if (obj.reply_to_message_id !== undefined && typeof obj.reply_to_message_id !== 'string') {
        throw new Error('reply.card invalid reply_to_message_id');
      }
      if (obj.attempt_id !== undefined && typeof obj.attempt_id !== 'string') {
        throw new Error('reply.card invalid attempt_id');
      }
      if (
        obj.speech_failed_reason !== undefined &&
        (typeof obj.speech_failed_reason !== 'string' ||
          obj.speech_failed_reason.length > MAX_ID_LENGTH)
      ) {
        throw new Error('reply.card invalid speech_failed_reason');
      }
      if (
        obj.recap_outcome !== undefined &&
        obj.recap_outcome !== 'completed' &&
        obj.recap_outcome !== 'stopped'
      ) {
        throw new Error('reply.card invalid recap_outcome');
      }
      if (obj.replay_offered !== undefined && typeof obj.replay_offered !== 'boolean') {
        throw new Error('reply.card invalid replay_offered');
      }
      if (obj.prior_attempt !== undefined && typeof obj.prior_attempt !== 'boolean') {
        throw new Error('reply.card invalid prior_attempt');
      }
      if (obj.has_summary !== undefined && typeof obj.has_summary !== 'boolean') {
        throw new Error('reply.card invalid has_summary');
      }
      if (
        obj.active_rendition !== undefined &&
        obj.active_rendition !== 'summary' &&
        obj.active_rendition !== 'full'
      ) {
        throw new Error('reply.card invalid active_rendition');
      }
      if (
        obj.revision !== undefined &&
        (typeof obj.revision !== 'number' || !Number.isInteger(obj.revision) || obj.revision < 0)
      ) {
        throw new Error('reply.card invalid revision');
      }
      if (
        obj.created_revision !== undefined &&
        (typeof obj.created_revision !== 'number' ||
          !Number.isInteger(obj.created_revision) ||
          obj.created_revision < 0)
      ) {
        throw new Error('reply.card invalid created_revision');
      }
      if (obj.source_ref !== undefined && !normalizeSourceRef(obj.source_ref as SourceRefWire)) {
        throw new Error('reply.card invalid source_ref');
      }
      return m;
    }
    case 'reply.state_changed': {
      const m = obj as unknown as ReplyStateChangedMessage;
      if (typeof m.epoch !== 'number' || !Number.isInteger(m.epoch) || m.epoch < 1) {
        throw new Error('reply.state_changed invalid epoch');
      }
      if (typeof m.revision !== 'number' || !Number.isInteger(m.revision) || m.revision < 0) {
        throw new Error('reply.state_changed invalid revision');
      }
      if (
        m.kind !== 'dismissed' &&
        m.kind !== 'bulk_dismissed' &&
        m.kind !== 'completed' &&
        m.kind !== 'played_cleared'
      ) {
        throw new Error(`reply.state_changed invalid kind: ${String(m.kind)}`);
      }
      for (const field of [
        'dismissed_message_ids',
        'completed_message_ids',
        'cleared_played_message_ids',
      ] as const) {
        const list = obj[field];
        if (list !== undefined) {
          if (!Array.isArray(list) || list.length > MAX_CURSOR_IDS) {
            throw new Error(`reply.state_changed invalid ${field}`);
          }
          for (const id of list) {
            if (typeof id !== 'string' || id.length === 0 || id.length > MAX_ID_LENGTH) {
              throw new Error(`reply.state_changed invalid ${field} entry`);
            }
          }
        }
      }
      return m;
    }
    case 'playback.start': {
      const m = obj as unknown as PlaybackStartMessage;
      if (
        typeof m.playback_id !== 'string' ||
        !m.playback_id ||
        typeof m.stream_id !== 'number' ||
        m.stream_id < 1 ||
        typeof m.generation !== 'number' ||
        m.generation < 1
      ) {
        throw new Error('playback.start missing required fields');
      }
      validateAudioFormat(m.audio);
      if (obj.attempt_id !== undefined && typeof obj.attempt_id !== 'string') {
        throw new Error('playback.start invalid attempt_id');
      }
      if (obj.rendition !== undefined && obj.rendition !== 'summary' && obj.rendition !== 'full') {
        throw new Error('playback.start invalid rendition');
      }
      if (obj.user_initiated !== undefined && typeof obj.user_initiated !== 'boolean') {
        throw new Error('playback.start invalid user_initiated');
      }
      return m;
    }
    case 'playback.end': {
      const m = obj as unknown as PlaybackEndMessage;
      if (
        typeof m.playback_id !== 'string' ||
        !m.playback_id ||
        typeof m.generation !== 'number' ||
        m.generation < 1
      ) {
        throw new Error('playback.end missing required fields');
      }
      return m;
    }
    case 'caption.update': {
      const m = obj as unknown as CaptionUpdateMessage;
      if (
        (m.speaker !== 'user' && m.speaker !== 'assistant') ||
        typeof m.span_id !== 'string' ||
        !m.span_id ||
        typeof m.text !== 'string'
      ) {
        throw new Error('caption.update missing required fields');
      }
      if (obj.request_id !== undefined && typeof obj.request_id !== 'string') {
        throw new Error('caption.update invalid request_id');
      }
      if (obj.utterance_id !== undefined && typeof obj.utterance_id !== 'string') {
        throw new Error('caption.update invalid utterance_id');
      }
      if (
        obj.offer_kind !== undefined &&
        obj.offer_kind !== 'catchup_offer' &&
        obj.offer_kind !== 'remainder_offer'
      ) {
        throw new Error('caption.update invalid offer_kind');
      }
      if (obj.recap_id !== undefined && typeof obj.recap_id !== 'string') {
        throw new Error('caption.update invalid recap_id');
      }
      if (
        obj.recap_status !== undefined &&
        obj.recap_status !== 'playing' &&
        obj.recap_status !== 'completed' &&
        obj.recap_status !== 'stopped' &&
        obj.recap_status !== 'interrupted' &&
        obj.recap_status !== 'count_only'
      ) {
        throw new Error('caption.update invalid recap_status');
      }
      if (
        obj.outcome_kind !== undefined &&
        obj.outcome_kind !== 'direct_answer' &&
        obj.outcome_kind !== 'clarification' &&
        obj.outcome_kind !== 'limitation' &&
        obj.outcome_kind !== 'unsupported' &&
        obj.outcome_kind !== 'unavailable_here' &&
        obj.outcome_kind !== 'unverifiable'
      ) {
        throw new Error('caption.update invalid outcome_kind');
      }
      if (obj.message_ids !== undefined) {
        if (!Array.isArray(obj.message_ids) || obj.message_ids.length > MAX_CURSOR_IDS) {
          throw new Error('caption.update invalid message_ids');
        }
        for (const id of obj.message_ids) {
          if (typeof id !== 'string' || id.length === 0 || id.length > MAX_ID_LENGTH) {
            throw new Error('caption.update invalid message_ids entry');
          }
        }
      }
      if (obj.rendition !== undefined && obj.rendition !== 'summary' && obj.rendition !== 'full') {
        throw new Error('caption.update invalid rendition');
      }
      if (
        obj.attempt_id !== undefined &&
        (typeof obj.attempt_id !== 'string' || obj.attempt_id.length > MAX_ID_LENGTH)
      ) {
        throw new Error('caption.update invalid attempt_id');
      }
      return m;
    }
    case 'answer.source':
      return decodeAnswerSource(obj);
    case 'session.error': {
      const m = obj as unknown as SessionErrorMessage;
      if (typeof m.code !== 'string' || !m.code || typeof m.message !== 'string') {
        throw new Error('session.error missing required fields');
      }
      if (obj.stage !== undefined && typeof obj.stage !== 'string') {
        throw new Error('session.error invalid stage');
      }
      if (obj.utterance_id !== undefined && typeof obj.utterance_id !== 'string') {
        throw new Error('session.error invalid utterance_id');
      }
      if (obj.message_id !== undefined && typeof obj.message_id !== 'string') {
        throw new Error('session.error invalid message_id');
      }
      if (obj.attempt_id !== undefined && typeof obj.attempt_id !== 'string') {
        throw new Error('session.error invalid attempt_id');
      }
      if (
        obj.support_ref !== undefined &&
        (typeof obj.support_ref !== 'string' || obj.support_ref.length > MAX_ID_LENGTH)
      ) {
        throw new Error('session.error invalid support_ref');
      }
      if (
        obj.close_reason !== undefined &&
        (typeof obj.close_reason !== 'string' || obj.close_reason.length > MAX_ID_LENGTH)
      ) {
        throw new Error('session.error invalid close_reason');
      }
      if (
        obj.speech_failed_reason !== undefined &&
        (typeof obj.speech_failed_reason !== 'string' ||
          obj.speech_failed_reason.length > MAX_ID_LENGTH)
      ) {
        throw new Error('session.error invalid speech_failed_reason');
      }
      return m;
    }
    case 'session.close': {
      const m = obj as unknown as SessionCloseMessage;
      if (typeof m.code !== 'string' || !m.code) {
        throw new Error('session.close missing code');
      }
      return m;
    }
    case 'proactive.card': {
      const m = obj as unknown as ProactiveCardMessage;
      if (
        typeof m.update_id !== 'string' ||
        !m.update_id ||
        typeof m.revision !== 'number' ||
        m.revision < 1 ||
        typeof m.sender !== 'string' ||
        !m.sender ||
        typeof m.project !== 'string' ||
        !m.project ||
        typeof m.category !== 'string' ||
        !m.category ||
        typeof m.topic_state !== 'string' ||
        !m.topic_state ||
        typeof m.delivery_status !== 'string' ||
        !m.delivery_status ||
        typeof m.created_at !== 'string' ||
        !m.created_at
      ) {
        throw new Error('proactive.card missing required fields');
      }
      if (
        obj.source_message_id !== undefined &&
        (typeof obj.source_message_id !== 'string' || obj.source_message_id.length > MAX_ID_LENGTH)
      ) {
        throw new Error('proactive.card invalid source_message_id');
      }
      if (obj.source_ref !== undefined && !normalizeSourceRef(obj.source_ref as SourceRefWire)) {
        throw new Error('proactive.card invalid source_ref');
      }
      return m;
    }
    case 'proactive.digest': {
      const m = obj as unknown as ProactiveDigestMessage;
      if (
        typeof m.digest_id !== 'string' ||
        !m.digest_id ||
        !Array.isArray(m.update_ids) ||
        m.update_ids.length === 0 ||
        typeof m.update_count !== 'number' ||
        m.update_count < 1 ||
        typeof m.prompt !== 'string' ||
        !m.prompt
      ) {
        throw new Error('proactive.digest missing required fields');
      }
      return m;
    }
    case 'memory.status': {
      const m = obj as unknown as MemoryStatusMessage;
      if (
        typeof m.state !== 'string' ||
        !VALID_MEMORY_STATUS_STATES.has(m.state) ||
        typeof m.memory_version !== 'number' ||
        m.memory_version < 0 ||
        typeof m.loaded_count !== 'number' ||
        typeof m.saved_count !== 'number'
      ) {
        throw new Error('memory.status missing or invalid required fields');
      }
      if (
        m.invalidated_entry_ids !== undefined &&
        (!Array.isArray(m.invalidated_entry_ids) ||
          !m.invalidated_entry_ids.every((id) => typeof id === 'string'))
      ) {
        throw new Error('memory.status invalid invalidated_entry_ids');
      }
      return m;
    }
    case 'memory.proposal': {
      const m = obj as unknown as MemoryProposalMessage;
      if (
        typeof m.proposal_id !== 'string' ||
        !m.proposal_id ||
        typeof m.proposal_memory_version !== 'number' ||
        !VALID_MEMORY_KINDS.has(m.kind) ||
        typeof m.key !== 'string' ||
        !m.key ||
        typeof m.value !== 'string' ||
        !m.value ||
        typeof m.display_text !== 'string' ||
        !VALID_MEMORY_SCOPES.has(m.scope) ||
        typeof m.at_limit !== 'boolean'
      ) {
        throw new Error('memory.proposal missing or invalid required fields');
      }
      return m;
    }
    case 'memory.invalidated': {
      const m = obj as unknown as MemoryInvalidatedMessage;
      if (
        typeof m.memory_version !== 'number' ||
        m.memory_version < 0 ||
        typeof m.reason !== 'string' ||
        !VALID_MEMORY_INVALIDATED_REASONS.has(m.reason)
      ) {
        throw new Error('memory.invalidated missing or invalid required fields');
      }
      if (
        m.invalidated_entry_ids !== undefined &&
        (!Array.isArray(m.invalidated_entry_ids) ||
          !m.invalidated_entry_ids.every((id) => typeof id === 'string'))
      ) {
        throw new Error('memory.invalidated invalid invalidated_entry_ids');
      }
      return m;
    }
    case 'app.readiness.ack': {
      allowKeys(obj, ['v', 'type', 'epoch', 'seq', 'ready'], 'app.readiness.ack');
      const m = obj as unknown as AppReadinessAckMessage;
      if (
        typeof m.epoch !== 'number' ||
        !Number.isSafeInteger(m.epoch) ||
        m.epoch < 1 ||
        typeof m.seq !== 'number' ||
        !Number.isSafeInteger(m.seq) ||
        m.seq < 1 ||
        typeof m.ready !== 'boolean'
      ) {
        throw new Error('app.readiness.ack missing or invalid required fields');
      }
      return m;
    }
    default:
      throw new Error(`Unhandled voice control message type: ${String(obj.type)}`);
  }
}

function validateSessionHelpPayload(raw: unknown, ctx: string): void {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) {
    throw new Error(`${ctx} invalid help payload`);
  }
  const p = raw as Record<string, unknown>;
  if (typeof p.revision !== 'number' || !Number.isInteger(p.revision) || p.revision < 0) {
    throw new Error(`${ctx} invalid help.revision`);
  }
  if (p.status !== 'ready' && p.status !== 'limited') {
    throw new Error(`${ctx} invalid help.status`);
  }
  if (p.items !== undefined) {
    if (!Array.isArray(p.items) || p.items.length > 8) {
      throw new Error(`${ctx} invalid help.items`);
    }
    for (const item of p.items) {
      if (!item || typeof item !== 'object' || Array.isArray(item)) {
        throw new Error(`${ctx} invalid help.items entry`);
      }
      const it = item as Record<string, unknown>;
      if (
        typeof it.task_id !== 'string' ||
        !it.task_id ||
        it.task_id.length > MAX_CAPABILITY_LENGTH ||
        typeof it.label !== 'string' ||
        !it.label ||
        it.label.length > 160 ||
        typeof it.example_ask !== 'string' ||
        !it.example_ask ||
        it.example_ask.length > 200
      ) {
        throw new Error(`${ctx} invalid help.items entry`);
      }
    }
  }
  if (p.boundary !== undefined && (typeof p.boundary !== 'string' || p.boundary.length > 240)) {
    throw new Error(`${ctx} invalid help.boundary`);
  }
}

const ANSWER_SOURCE_STATES: ReadonlySet<string> = new Set([
  'checking',
  'verified',
  'unverified_fallback',
  'unavailable',
  'unavailable_here',
  'read_failed',
  'ambiguous',
  'access_changed',
  'lookup_timeout',
]);
const ANSWER_KINDS: ReadonlySet<string> = new Set([
  'recall',
  'status',
  'mixed',
  'direct',
  'projects',
  'inbox',
]);
const ANSWER_REASONS: ReadonlySet<string> = new Set([
  'unavailable_here',
  'read_failed',
  'ambiguous',
]);
export const INBOX_GROUP_IDS: readonly InboxGroupId[] = [
  'decisions',
  'reviews_to_address',
  'reviews_requested',
  'agent_questions',
  'agent_secrets',
  'pending_secrets',
  'agent_commands',
  'unread_conversations',
];
const INBOX_GROUP_STATES: ReadonlySet<string> = new Set([
  'ok',
  'not_enabled',
  'unavailable',
  'timed_out',
  'failed',
]);
const MAX_INBOX_COUNT = 1_000_000;
const INBOX_HREF = '/profile/inbox';
const ANSWER_SOURCE_KINDS: ReadonlySet<string> = new Set([
  'reply',
  'sent',
  'lifecycle',
  'assistant',
  'hub',
]);
const ANSWER_HEARD: ReadonlySet<string> = new Set([
  'played',
  'unheard',
  'dismissed',
  'expired_unheard',
]);
const ANSWER_DELIVERY: ReadonlySet<string> = new Set([
  'sent',
  'failed',
  'pending',
  'unknown_no_receipt',
]);

const MAX_ANSWER_SOURCES = 5;
const MAX_SOURCE_LABEL_LEN = 200;
const MAX_SOURCE_MENTIONS = 8;
const MAX_SOURCE_MENTION_LEN = 80;
const MAX_SOURCE_LIFECYCLE_LEN = 64;
const MAX_SOURCE_REF_LEN = 32;
const MAX_SOURCE_NAME_LEN = 128;

function allowKeys(obj: Record<string, unknown>, allowed: readonly string[], what: string): void {
  for (const key of Object.keys(obj)) {
    if (!allowed.includes(key)) throw new Error(`${what} has unknown field: ${key}`);
  }
}

function optString(v: unknown, what: string, max: number): string | undefined {
  if (v === undefined) return undefined;
  if (typeof v !== 'string' || v.length > max) throw new Error(`${what} invalid`);
  return v;
}

function reqString(v: unknown, what: string, max: number): string {
  if (typeof v !== 'string' || !v || v.length > max) throw new Error(`${what} invalid`);
  return v;
}

function optTime(v: unknown, what: string): string | undefined {
  if (v === undefined) return undefined;
  if (typeof v !== 'string' || !Number.isFinite(Date.parse(v))) {
    throw new Error(`${what} invalid`);
  }
  return v;
}

function asRecord(v: unknown, what: string): Record<string, unknown> {
  if (!v || typeof v !== 'object' || Array.isArray(v)) throw new Error(`${what} invalid`);
  return v as Record<string, unknown>;
}

function decodeAnswerSourceEntry(raw: unknown): AnswerSourceEntry {
  const o = asRecord(raw, 'answer.source source');
  allowKeys(
    o,
    [
      'ref',
      'kind',
      'label',
      'agent',
      'project',
      'recorded_at',
      'mentions',
      'lifecycle',
      'delivery',
      'heard',
      'verified_link',
      'card_ref',
    ],
    'answer.source source'
  );
  const ref = reqString(o.ref, 'answer.source source ref', MAX_SOURCE_REF_LEN);
  if (typeof o.kind !== 'string' || !ANSWER_SOURCE_KINDS.has(o.kind)) {
    throw new Error('answer.source source kind invalid');
  }
  const kind = o.kind as AnswerSourceKind;
  const label = reqString(o.label, 'answer.source source label', MAX_SOURCE_LABEL_LEN);
  const out: AnswerSourceEntry = { ref, kind, label };
  const agent = optString(o.agent, 'answer.source source agent', MAX_SOURCE_NAME_LEN);
  if (agent) out.agent = agent;
  const project = optString(o.project, 'answer.source source project', MAX_SOURCE_NAME_LEN);
  if (project) out.project = project;
  const recordedAt = optTime(o.recorded_at, 'answer.source source recorded_at');
  if ((kind === 'reply' || kind === 'sent' || kind === 'assistant') && !recordedAt) {
    throw new Error('answer.source source recorded_at required for reply, sent, and assistant');
  }
  if (recordedAt) out.recorded_at = recordedAt;
  if (o.mentions !== undefined) {
    if (!Array.isArray(o.mentions) || o.mentions.length > MAX_SOURCE_MENTIONS) {
      throw new Error('answer.source source mentions invalid');
    }
    out.mentions = o.mentions.map((m) =>
      reqString(m, 'answer.source source mention', MAX_SOURCE_MENTION_LEN)
    );
  }
  if ((kind === 'lifecycle') !== (o.lifecycle !== undefined)) {
    throw new Error('answer.source lifecycle is required for, and only for, lifecycle sources');
  }
  if (o.lifecycle !== undefined) {
    const l = asRecord(o.lifecycle, 'answer.source lifecycle');
    allowKeys(l, ['phase', 'activity', 'observed_at', 'stale'], 'answer.source lifecycle');
    const lifecycle: AnswerSourceLifecycle = {
      phase: reqString(l.phase, 'answer.source lifecycle phase', MAX_SOURCE_LIFECYCLE_LEN),
    };
    const activity = optString(
      l.activity,
      'answer.source lifecycle activity',
      MAX_SOURCE_LIFECYCLE_LEN
    );
    if (activity) lifecycle.activity = activity;
    const observedAt = optTime(l.observed_at, 'answer.source lifecycle observed_at');
    if (observedAt) lifecycle.observed_at = observedAt;
    if (l.stale !== undefined) {
      if (typeof l.stale !== 'boolean') throw new Error('answer.source lifecycle stale invalid');
      lifecycle.stale = l.stale;
    }
    out.lifecycle = lifecycle;
  }
  if (o.heard !== undefined) {
    if (typeof o.heard !== 'string' || !ANSWER_HEARD.has(o.heard) || kind !== 'reply') {
      throw new Error('answer.source source heard invalid');
    }
    out.heard = o.heard as AnswerHeard;
  }
  if (o.delivery !== undefined) {
    if (typeof o.delivery !== 'string' || !ANSWER_DELIVERY.has(o.delivery) || kind !== 'sent') {
      throw new Error('answer.source source delivery invalid');
    }
    out.delivery = o.delivery as AnswerDelivery;
  }
  if (o.verified_link !== undefined) {
    if (typeof o.verified_link !== 'boolean' || (o.verified_link && kind !== 'reply')) {
      throw new Error('answer.source source verified_link invalid');
    }
    out.verified_link = o.verified_link;
  }
  if (o.card_ref !== undefined) {
    const c = asRecord(o.card_ref, 'answer.source card_ref');
    allowKeys(c, ['message_id', 'span_id', 'kind'], 'answer.source card_ref');
    if (c.kind === 'assistant') {
      const spanId = reqString(c.span_id, 'answer.source card_ref span_id', MAX_ID_LENGTH);
      const messageId = optString(c.message_id, 'answer.source card_ref message_id', MAX_ID_LENGTH);
      out.card_ref = {
        kind: 'assistant',
        span_id: spanId,
        ...(messageId ? { message_id: messageId } : {}),
      };
    } else if (c.kind === 'reply' || c.kind === 'sent') {
      const messageId = reqString(c.message_id, 'answer.source card_ref message_id', MAX_ID_LENGTH);
      const spanId = optString(c.span_id, 'answer.source card_ref span_id', MAX_ID_LENGTH);
      out.card_ref = {
        kind: c.kind,
        message_id: messageId,
        ...(spanId ? { span_id: spanId } : {}),
      };
    } else {
      throw new Error('answer.source card_ref kind invalid');
    }
  }
  return out;
}

/** Strict decoder for the closed Inbox object (Go: voiceproto AnswerInbox.validate). */
function decodeAnswerInbox(raw: unknown): AnswerInbox {
  const o = asRecord(raw, 'answer.source inbox');
  allowKeys(
    o,
    ['generated_at', 'partial', 'complete', 'total', 'total_capped', 'href', 'groups'],
    'answer.source inbox'
  );
  const generatedAt = optTime(o.generated_at, 'answer.source inbox generated_at');
  if (!generatedAt) throw new Error('answer.source inbox generated_at required');
  if (typeof o.partial !== 'boolean' || typeof o.complete !== 'boolean') {
    throw new Error('answer.source inbox invalid flags');
  }
  if (typeof o.total_capped !== 'boolean')
    throw new Error('answer.source inbox invalid total_capped');
  if (!isInboxCount(o.total)) throw new Error('answer.source inbox total out of range');
  if (o.href !== INBOX_HREF) throw new Error('answer.source inbox invalid href');
  if (!Array.isArray(o.groups) || o.groups.length !== INBOX_GROUP_IDS.length) {
    throw new Error('answer.source inbox groups must hold exactly 8 entries');
  }
  const groups = o.groups.map((raw, i): InboxGroupCount => {
    const g = asRecord(raw, 'answer.source inbox group');
    allowKeys(g, ['id', 'state', 'count', 'capped'], 'answer.source inbox group');
    if (g.id !== INBOX_GROUP_IDS[i]) throw new Error('answer.source inbox group unexpected id');
    if (typeof g.state !== 'string' || !INBOX_GROUP_STATES.has(g.state)) {
      throw new Error('answer.source inbox group invalid state');
    }
    if (!isInboxCount(g.count)) throw new Error('answer.source inbox group count out of range');
    if (typeof g.capped !== 'boolean') throw new Error('answer.source inbox group invalid capped');
    if (g.state !== 'ok' && (g.count !== 0 || g.capped)) {
      throw new Error('answer.source inbox group that was not checked carries no count');
    }
    return {
      id: g.id as InboxGroupId,
      state: g.state as InboxGroupState,
      count: g.count,
      capped: g.capped,
    };
  });
  return {
    generated_at: generatedAt,
    partial: o.partial,
    complete: o.complete,
    total: o.total,
    total_capped: o.total_capped,
    href: INBOX_HREF,
    groups,
  };
}

function isInboxCount(v: unknown): v is number {
  return typeof v === 'number' && Number.isInteger(v) && v >= 0 && v <= MAX_INBOX_COUNT;
}

/**
 * Strict decoder for the frozen answer.source envelope (Go: voiceproto
 * AnswerSourceMessage.Validate). Unknown fields are rejected, only verified
 * and unverified_fallback may carry sources, terminal states require as_of,
 * and ask_update is never allowed while checking.
 */
function decodeAnswerSource(obj: Record<string, unknown>): AnswerSourceMessage {
  allowKeys(
    obj,
    [
      'v',
      'type',
      'epoch',
      'utterance_id',
      'request_id',
      'state',
      'answer_kind',
      'sources',
      'ask_update',
      'as_of',
      'memory_used',
      'reason',
      'inbox',
    ],
    'answer.source'
  );
  if (typeof obj.epoch !== 'number' || !Number.isInteger(obj.epoch) || obj.epoch < 1) {
    throw new Error('answer.source invalid epoch');
  }
  const utteranceId = reqString(obj.utterance_id, 'answer.source utterance_id', MAX_ID_LENGTH);
  if (typeof obj.state !== 'string' || !ANSWER_SOURCE_STATES.has(obj.state)) {
    throw new Error('answer.source invalid state');
  }
  const state = obj.state as AnswerSourceState;
  const out: AnswerSourceMessage = {
    v: VOICE_PROTOCOL_VERSION,
    type: 'answer.source',
    epoch: obj.epoch,
    utterance_id: utteranceId,
    state,
  };
  const requestId = optString(obj.request_id, 'answer.source request_id', MAX_ID_LENGTH);
  if (requestId) out.request_id = requestId;
  if (obj.answer_kind !== undefined) {
    if (typeof obj.answer_kind !== 'string' || !ANSWER_KINDS.has(obj.answer_kind)) {
      throw new Error('answer.source invalid answer_kind');
    }
    out.answer_kind = obj.answer_kind as AnswerKind;
  }
  if (obj.reason !== undefined) {
    if (typeof obj.reason !== 'string' || !ANSWER_REASONS.has(obj.reason)) {
      throw new Error('answer.source invalid reason');
    }
    if (state !== 'unavailable')
      throw new Error(`answer.source state ${state} must not carry a reason`);
    out.reason = obj.reason as AnswerReason;
  }
  if (obj.inbox !== undefined) {
    if (out.answer_kind !== 'inbox' || (state !== 'verified' && state !== 'unverified_fallback')) {
      throw new Error('answer.source inbox is only valid for a verified inbox answer');
    }
    out.inbox = decodeAnswerInbox(obj.inbox);
  } else if (
    out.answer_kind === 'inbox' &&
    (state === 'verified' || state === 'unverified_fallback')
  ) {
    throw new Error('answer.source inbox answer requires an inbox object');
  }
  const asOf = optTime(obj.as_of, 'answer.source as_of');
  if (state !== 'checking' && !asOf) throw new Error('answer.source as_of required');
  if (asOf) out.as_of = asOf;
  if (obj.sources !== undefined) {
    if (!Array.isArray(obj.sources) || obj.sources.length > MAX_ANSWER_SOURCES) {
      throw new Error('answer.source invalid sources');
    }
    if (obj.sources.length > 0 && state !== 'verified' && state !== 'unverified_fallback') {
      throw new Error(`answer.source state ${state} must not carry sources`);
    }
    const seen = new Set<string>();
    out.sources = obj.sources.map((raw) => {
      const entry = decodeAnswerSourceEntry(raw);
      if (seen.has(entry.ref)) throw new Error('answer.source duplicate source ref');
      seen.add(entry.ref);
      return entry;
    });
  }
  if (obj.ask_update !== undefined) {
    if (state === 'checking')
      throw new Error('answer.source ask_update not allowed while checking');
    const a = asRecord(obj.ask_update, 'answer.source ask_update');
    allowKeys(a, ['action_id', 'label'], 'answer.source ask_update');
    out.ask_update = {
      action_id: reqString(a.action_id, 'answer.source ask_update action_id', MAX_ID_LENGTH),
      label: reqString(a.label, 'answer.source ask_update label', MAX_SOURCE_LABEL_LEN),
    };
  }
  if (obj.memory_used !== undefined) {
    if (
      !Array.isArray(obj.memory_used) ||
      !obj.memory_used.every(
        (u) =>
          u &&
          typeof u === 'object' &&
          typeof (u as Record<string, unknown>).entry_id === 'string' &&
          typeof (u as Record<string, unknown>).key === 'string' &&
          typeof (u as Record<string, unknown>).value === 'string' &&
          typeof (u as Record<string, unknown>).display_label === 'string'
      )
    ) {
      throw new Error('answer.source invalid memory_used');
    }
    out.memory_used = obj.memory_used as MemoryUsedRef[];
  }
  return out;
}
