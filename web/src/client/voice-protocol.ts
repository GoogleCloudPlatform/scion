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

export const VOICE_PROTOCOL_VERSION = 1;
export const VOICE_WS_SUBPROTOCOL = 'scion.voice.v1';
export const VOICE_WS_FEED_SUBPROTOCOL = 'scion.voice.v1.feed';
export const VOICE_WS_SUBPROTOCOLS = [VOICE_WS_FEED_SUBPROTOCOL, VOICE_WS_SUBPROTOCOL] as const;

export const BINARY_FRAME_HEADER_SIZE = 36;
export const MAX_AUDIO_FRAME_PAYLOAD_BYTES = 64 * 1024;
export const MAX_CURSOR_IDS = 256;
export const MAX_ID_LENGTH = 128;
export const MAX_REASON_LENGTH = 512;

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
export type CardActionKind = 'displayed' | 'selected' | 'dismissed';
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
  | 'remainder_offer';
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
  | 'experiment_disabled';

export type SessionErrorStage =
  | 'planning'
  | 'dispatch'
  | 'receipt_response'
  | 'speech_synthesis'
  | 'turn_busy'
  | 'turn_not_executed';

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
  /** Optional session capabilities; only sent when the Hub advertises support. */
  capabilities?: VoiceSessionCapability[];
}

/** Session capabilities a client may request in session.hello. */
export type VoiceSessionCapability = 'auto_turns';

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
  message_id: string;
  action: CardActionKind;
}

export interface ActivityUpdateMessage {
  v: 1;
  type: 'activity.update';
  epoch: number;
  presence: PresenceState;
  active_view?: string;
  mic_state?: VoiceMicState;
}

export interface SessionCancelMessage {
  v: 1;
  type: 'session.cancel';
  epoch: number;
  generation: number;
  playback_id?: string;
  reason: string;
}

export interface SessionCloseMessage {
  v: 1;
  type: 'session.close';
  epoch?: number;
  code: SessionCloseCode;
  reason?: string;
}

export type ClientVoiceMessage =
  | SessionHelloMessage
  | InputStartMessage
  | InputEndMessage
  | PlaybackAckMessage
  | CardActionMessage
  | ActivityUpdateMessage
  | SessionCancelMessage
  | SessionCloseMessage;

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
}

export interface ToolResultMessage {
  v: 1;
  type: 'tool.result';
  epoch: number;
  request_id: string;
  utterance_id?: string;
  outcome: ToolOutcome;
  message_id?: string;
  recipient?: string;
  project?: string;
  candidates?: RecipientCandidate[];
  reason?: string;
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
  arrival_seq: number;
  playback_state: CardPlaybackState;
  has_remainder?: boolean;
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
  replyToMessageId?: string;
  parent?: PendingReplyParentView;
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
  replyToMessageId?: string;
  parent?: PendingReplyParentView;
}

/** Response returned by GET /api/v1/delegate/interactions. */
export interface ListInteractionsResponse {
  delegateId?: string;
  dispatches?: PendingReplyParentView[] | null;
  completedReplies?: CompletedReplyView[] | null;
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
}

export type ServerVoiceMessage =
  | SessionReadyMessage
  | ToolResultMessage
  | ReplyCardMessage
  | PlaybackStartMessage
  | PlaybackEndMessage
  | CaptionUpdateMessage
  | SessionErrorMessage
  | SessionCloseMessage;

function trimId(id: string): string {
  return id.length > MAX_ID_LENGTH ? id.slice(0, MAX_ID_LENGTH) : id;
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
        out.capabilities = msg.capabilities.filter((c) => c === 'auto_turns');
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
    case 'card.action': {
      if (msg.epoch < 1 || !msg.message_id) {
        throw new Error('Invalid card.action parameters');
      }
      const out: CardActionMessage = {
        v: VOICE_PROTOCOL_VERSION,
        type: 'card.action',
        epoch: msg.epoch,
        message_id: trimId(msg.message_id),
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

const KNOWN_SERVER_TYPES = new Set<string>([
  'session.ready',
  'tool.result',
  'reply.card',
  'playback.start',
  'playback.end',
  'caption.update',
  'session.error',
  'session.close',
]);

/** Parses and validates a Hub -> Client v1 JSON control envelope. */
export function decodeServerMessage(raw: string): ServerVoiceMessage {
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
      if (
        typeof m.credit_window_frames !== 'number' ||
        m.credit_window_frames < MIN_CREDIT_WINDOW_FRAMES ||
        m.credit_window_frames > MAX_CREDIT_WINDOW_FRAMES
      ) {
        throw new Error('session.ready invalid credit_window_frames');
      }
      return m;
    }
    case 'tool.result': {
      const m = obj as unknown as ToolResultMessage;
      if (typeof m.request_id !== 'string' || !m.request_id) {
        throw new Error('tool.result missing request_id');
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
      return m;
    }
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
      return m;
    }
    case 'session.close': {
      const m = obj as unknown as SessionCloseMessage;
      if (typeof m.code !== 'string' || !m.code) {
        throw new Error('session.close missing code');
      }
      return m;
    }
    default:
      throw new Error(`Unhandled voice control message type: ${String(obj.type)}`);
  }
}
