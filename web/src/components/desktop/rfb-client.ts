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
 * Minimal, self-contained RFB 3.8 WebSocket client (RFC 6143) with Scion
 * correlated observation marker support (`scion_obs_marker=1`).
 *
 * Protocol invariants:
 * - Connects ONLY to the authenticated same-origin Scion WebSocket route.
 * - Preserves stock binary RFB 3.8 framing on binary WebSocket frames.
 * - Parses `scion.observation_marker` JSON text frames paired with the
 *   immediately preceding decoded binary RFB `FramebufferUpdate`.
 * - NEVER sends observation acknowledgments upon WebSocket receipt; instead it
 *   hands `(frame, marker, renderEpoch)` to the viewer so the viewer paints
 *   the exact refresh to `<canvas>` first and only then acknowledges if
 *   `renderEpoch` is still current.
 */

import type { ObservationMarker } from './types.js';

export const RFB_VERSION_38 = 'RFB 003.008\n';
export const RFB_SECURITY_NONE = 1;
export const RFB_MSG_FRAMEBUFFER_UPDATE = 0;
export const RFB_MSG_FRAMEBUFFER_UPDATE_REQUEST = 3;
export const RFB_MSG_KEY_EVENT = 4;
export const RFB_MSG_POINTER_EVENT = 5;
export const RFB_MSG_SET_ENCODINGS = 2;
export const RFB_ENCODING_RAW = 0;
export const RFB_ENCODING_DESKTOP_SIZE = -223;

export type RfbConnectionState =
  | 'disconnected'
  | 'connecting'
  | 'handshaking'
  | 'connected'
  | 'error';

export interface RfbRect {
  x: number;
  y: number;
  width: number;
  height: number;
  /** Tightly packed RGBA pixel bytes (width * height * 4), alpha forced to 255. */
  rgba: Uint8ClampedArray;
}

export interface RawRfbRect {
  x: number;
  y: number;
  width: number;
  height: number;
  /** Zero-copy view into the RFB WebSocket ArrayBuffer (RGBX/RGBA bytes). */
  rawPixels: Uint8Array;
}

export interface DecodedRfbFrame {
  width: number;
  height: number;
  rects: RfbRect[];
  receivedAt: number;
}

export interface ParsedRfbFrame {
  /** Authoritative framebuffer width after this update. */
  width: number;
  /** Authoritative framebuffer height after this update. */
  height: number;
  /** True when the update carried a DesktopSize pseudo-rectangle. */
  desktopSize?: boolean;
  rects: RawRfbRect[];
  receivedAt: number;
}

export interface RfbServerInit {
  width: number;
  height: number;
  name: string;
}

export interface RfbClientCallbacks {
  onStateChange?: (state: RfbConnectionState, detail?: string) => void;
  onServerInit?: (init: RfbServerInit) => void;
  /**
   * Called synchronously, before `onFrameDecoded`, when an update changes the
   * authoritative framebuffer geometry (grow or shrink). The viewer MUST drop
   * every pixel and queued paint of the old geometry and hold reveal until a
   * full frame at the new geometry is painted.
   */
  onGeometryChange?: (width: number, height: number) => void;
  /**
   * Called when a binary RFB `FramebufferUpdate` header is parsed (without
   * eagerly copying/decoding pixel bytes so coalesced frames avoid main-thread
   * work). If a paired `scion.observation_marker` text frame follows,
   * `onCorrelatedRefresh` is called with the exact frame, marker, and
   * monotonic `renderEpoch`.
   */
  onFrameDecoded?: (frame: ParsedRfbFrame, renderEpoch: number) => void;
  /**
   * Called when a `scion.observation_marker` JSON text frame arrives paired
   * with the preceding binary refresh. The viewer MUST decode/paint `frame`
   * onto `<canvas>` before acknowledging `marker`, and MUST skip
   * acknowledgment if `client.isRenderEpochCurrent(renderEpoch)` is false.
   */
  onCorrelatedRefresh?: (
    frame: ParsedRfbFrame,
    marker: ObservationMarker,
    renderEpoch: number
  ) => void;
  onConnectionId?: (connectionId: string) => void;
}

type HandshakeStage =
  | 'await-version'
  | 'await-security'
  | 'await-security-result'
  | 'await-server-init'
  | 'ready';

const textEncoder = new TextEncoder();
const textDecoder = new TextDecoder();
const IS_LITTLE_ENDIAN = new Uint8Array(new Uint32Array([0x01020304]).buffer)[0] === 0x04;

/**
 * Copies Raw 32-bpp RGBX/RGBA pixel bytes into a destination RGBA buffer and
 * forces alpha to 255. Uses a native bulk copy plus a 32-bit alpha pass on
 * aligned little-endian buffers to minimize main-thread work.
 */
export function copyRfbRectToRgba(rawPixels: Uint8Array, dest: Uint8ClampedArray): void {
  dest.set(rawPixels);
  if (IS_LITTLE_ENDIAN && (dest.byteOffset & 3) === 0 && (dest.byteLength & 3) === 0) {
    const u32 = new Uint32Array(dest.buffer, dest.byteOffset, dest.byteLength >>> 2);
    for (let i = 0; i < u32.length; i++) {
      u32[i] |= 0xff000000;
    }
    return;
  }
  for (let p = 3; p < dest.length; p += 4) {
    dest[p] = 255;
  }
}

/** Encodes an RFB 3.8 KeyEvent (8 bytes). */
export function encodeRfbKeyEvent(down: boolean, keysym: number): Uint8Array {
  const buf = new Uint8Array(8);
  const view = new DataView(buf.buffer);
  buf[0] = RFB_MSG_KEY_EVENT;
  buf[1] = down ? 1 : 0;
  view.setUint32(4, keysym >>> 0, false);
  return buf;
}

/** Encodes an RFB 3.8 PointerEvent (6 bytes). */
export function encodeRfbPointerEvent(buttonMask: number, x: number, y: number): Uint8Array {
  const buf = new Uint8Array(6);
  const view = new DataView(buf.buffer);
  buf[0] = RFB_MSG_POINTER_EVENT;
  buf[1] = buttonMask & 0xff;
  view.setUint16(2, Math.max(0, Math.min(0xffff, Math.round(x))), false);
  view.setUint16(4, Math.max(0, Math.min(0xffff, Math.round(y))), false);
  return buf;
}

/** Encodes an RFB 3.8 FramebufferUpdateRequest (10 bytes). */
export function encodeRfbFramebufferUpdateRequest(
  incremental: boolean,
  x: number,
  y: number,
  width: number,
  height: number
): Uint8Array {
  const buf = new Uint8Array(10);
  const view = new DataView(buf.buffer);
  buf[0] = RFB_MSG_FRAMEBUFFER_UPDATE_REQUEST;
  buf[1] = incremental ? 1 : 0;
  view.setUint16(2, x & 0xffff, false);
  view.setUint16(4, y & 0xffff, false);
  view.setUint16(6, width & 0xffff, false);
  view.setUint16(8, height & 0xffff, false);
  return buf;
}

/** Encodes an RFB 3.8 SetEncodings message. */
export function encodeRfbSetEncodings(encodings: number[]): Uint8Array {
  const buf = new Uint8Array(4 + encodings.length * 4);
  const view = new DataView(buf.buffer);
  buf[0] = RFB_MSG_SET_ENCODINGS;
  view.setUint16(2, encodings.length, false);
  encodings.forEach((enc, i) => view.setInt32(4 + i * 4, enc, false));
  return buf;
}

/**
 * Parses a Raw 32-bpp RFB FramebufferUpdate header and returns zero-copy views
 * into the pixel payload without allocating or decoding pixel bytes.
 */
export function parseRfbFramebufferUpdate(
  bytes: Uint8Array,
  fbWidth: number,
  fbHeight: number
): ParsedRfbFrame | null {
  if (bytes.length < 4 || bytes[0] !== RFB_MSG_FRAMEBUFFER_UPDATE) {
    return null;
  }
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const numRects = view.getUint16(2, false);
  const rects: RawRfbRect[] = [];
  let offset = 4;
  let maxW = fbWidth;
  let maxH = fbHeight;
  let desktopSize = false;

  for (let i = 0; i < numRects; i++) {
    if (offset + 12 > bytes.length) {
      return null;
    }
    const x = view.getUint16(offset, false);
    const y = view.getUint16(offset + 2, false);
    const w = view.getUint16(offset + 4, false);
    const h = view.getUint16(offset + 6, false);
    const encoding = view.getInt32(offset + 8, false);
    offset += 12;

    if (encoding === RFB_ENCODING_DESKTOP_SIZE) {
      // The rectangle's size is the new framebuffer size; there is no payload.
      // It is authoritative for both growing and shrinking.
      if (w === 0 || h === 0) {
        return null;
      }
      desktopSize = true;
      maxW = w;
      maxH = h;
      continue;
    }
    if (encoding !== RFB_ENCODING_RAW) {
      return null;
    }
    const pixelBytes = w * h * 4;
    if (offset + pixelBytes > bytes.length) {
      return null;
    }
    const rawPixels = bytes.subarray(offset, offset + pixelBytes);
    offset += pixelBytes;
    if (desktopSize && (x + w > maxW || y + h > maxH)) {
      return null;
    }
    rects.push({ x, y, width: w, height: h, rawPixels });
    if (x + w > maxW) maxW = x + w;
    if (y + h > maxH) maxH = y + h;
  }

  return {
    width: maxW,
    height: maxH,
    desktopSize,
    rects,
    receivedAt: Date.now(),
  };
}

/** Decodes a Raw 32-bpp RGBX/RGBA RFB FramebufferUpdate binary message. */
export function decodeRfbFramebufferUpdate(
  bytes: Uint8Array,
  fbWidth: number,
  fbHeight: number
): DecodedRfbFrame | null {
  const parsed = parseRfbFramebufferUpdate(bytes, fbWidth, fbHeight);
  if (!parsed) {
    return null;
  }
  const rects: RfbRect[] = parsed.rects.map((rect) => {
    const rgba = new Uint8ClampedArray(rect.rawPixels.length);
    copyRfbRectToRgba(rect.rawPixels, rgba);
    return {
      x: rect.x,
      y: rect.y,
      width: rect.width,
      height: rect.height,
      rgba,
    };
  });
  return {
    width: parsed.width,
    height: parsed.height,
    rects,
    receivedAt: parsed.receivedAt,
  };
}

/** Parses and validates a `scion.observation_marker` JSON text frame. */
export function parseObservationMarker(raw: string): ObservationMarker | null {
  try {
    const parsed: unknown = JSON.parse(raw);
    if (!parsed || typeof parsed !== 'object') return null;
    const obj = parsed as Record<string, unknown>;
    if (obj.type !== 'scion.observation_marker') return null;
    if (
      typeof obj.connection_id !== 'string' ||
      !obj.connection_id ||
      typeof obj.correlation_token !== 'string' ||
      !obj.correlation_token ||
      typeof obj.allocation_id !== 'string' ||
      typeof obj.observation_seq !== 'number' ||
      typeof obj.session_generation !== 'number' ||
      typeof obj.control_generation !== 'number' ||
      typeof obj.width !== 'number' ||
      typeof obj.height !== 'number'
    ) {
      return null;
    }
    return {
      type: 'scion.observation_marker',
      allocation_id: obj.allocation_id,
      connection_id: obj.connection_id,
      observation_seq: obj.observation_seq,
      session_generation: obj.session_generation,
      control_generation: obj.control_generation,
      width: obj.width,
      height: obj.height,
      correlation_token: obj.correlation_token,
    };
  } catch {
    return null;
  }
}

export type WebSocketFactory = (url: string, protocols: string[]) => WebSocket;

export class DesktopRfbClient {
  private ws: WebSocket | null = null;
  private state: RfbConnectionState = 'disconnected';
  private stage: HandshakeStage = 'await-version';
  private fbWidth = 0;
  private fbHeight = 0;
  private connectionId: string | null = null;
  private renderEpoch = 0;
  private frameEpoch = 0;
  private lastObservationSeq = 0;
  private lastDecodedFrame: ParsedRfbFrame | null = null;
  private lastDecodedEpoch = 0;
  private readonly callbacks: RfbClientCallbacks;
  private readonly wsFactory: WebSocketFactory;

  constructor(callbacks: RfbClientCallbacks, wsFactory?: WebSocketFactory) {
    this.callbacks = callbacks;
    this.wsFactory = wsFactory ?? ((url, protocols): WebSocket => new WebSocket(url, protocols));
  }

  getState(): RfbConnectionState {
    return this.state;
  }

  getConnectionId(): string | null {
    return this.connectionId;
  }

  getRenderEpoch(): number {
    return this.renderEpoch;
  }

  /**
   * Returns true only while `epoch` is still the active correlated observation
   * epoch (not superseded by a newer correlated `scion.observation_marker`,
   * framebuffer geometry change, explicit reset, or disconnect).
   */
  isRenderEpochCurrent(epoch: number): boolean {
    return epoch > 0 && epoch === this.renderEpoch && this.state === 'connected';
  }

  /**
   * Returns true only while `epoch` is still the latest decoded binary RFB
   * frame epoch on an active connection.
   */
  isFrameEpochCurrent(epoch: number): boolean {
    return epoch > 0 && epoch === this.frameEpoch && this.state === 'connected';
  }

  /**
   * Invalidates any in-flight delayed render so a stale completion cannot
   * acknowledge a superseded or reset refresh.
   */
  invalidatePendingRender(): void {
    this.renderEpoch += 1;
    this.frameEpoch += 1;
    this.lastDecodedFrame = null;
    this.lastDecodedEpoch = 0;
  }

  connect(streamUrl: string): void {
    this.disconnect();
    this.renderEpoch += 1;
    this.frameEpoch += 1;
    this.stage = 'await-version';
    this.fbWidth = 0;
    this.fbHeight = 0;
    this.connectionId = null;
    this.lastObservationSeq = 0;
    this.lastDecodedFrame = null;
    this.lastDecodedEpoch = 0;
    this.setState('connecting');

    const ws = this.wsFactory(streamUrl, ['binary']);
    ws.binaryType = 'arraybuffer';
    this.ws = ws;

    ws.onopen = (): void => {
      if (this.ws !== ws) return;
      this.setState('handshaking');
    };

    ws.onmessage = (event: MessageEvent): void => {
      if (this.ws !== ws) return;
      if (typeof event.data === 'string') {
        this.handleTextMessage(event.data);
        return;
      }
      if (event.data instanceof ArrayBuffer) {
        this.handleBinaryMessage(new Uint8Array(event.data));
        return;
      }
      if (event.data instanceof Blob) {
        void event.data.arrayBuffer().then((buf) => {
          if (this.ws !== ws) return;
          this.handleBinaryMessage(new Uint8Array(buf));
        });
      }
    };

    ws.onerror = (): void => {
      if (this.ws !== ws) return;
      this.setState('error', 'WebSocket stream error');
    };

    ws.onclose = (event: CloseEvent): void => {
      if (this.ws !== ws) return;
      this.ws = null;
      this.renderEpoch += 1;
      this.frameEpoch += 1;
      this.lastObservationSeq = 0;
      this.lastDecodedFrame = null;
      this.lastDecodedEpoch = 0;
      if (this.state !== 'disconnected') {
        const detail = event.reason || (event.code !== 1000 ? `Closed (${event.code})` : undefined);
        this.setState('disconnected', detail);
      }
    };
  }

  disconnect(): void {
    const existing = this.ws;
    this.ws = null;
    this.renderEpoch += 1;
    this.frameEpoch += 1;
    this.connectionId = null;
    this.lastObservationSeq = 0;
    this.lastDecodedFrame = null;
    this.lastDecodedEpoch = 0;
    if (existing) {
      existing.onopen = null;
      existing.onmessage = null;
      existing.onerror = null;
      existing.onclose = null;
      try {
        existing.close(1000, 'client disconnect');
      } catch {
        // Ignore close errors on already-closed sockets.
      }
    }
    if (this.state !== 'disconnected') {
      this.setState('disconnected');
    }
  }

  requestFullRefresh(): void {
    if (this.state !== 'connected' || !this.ws || this.ws.readyState !== WebSocket.OPEN) {
      return;
    }
    const w = this.fbWidth || 1024;
    const h = this.fbHeight || 768;
    this.ws.send(encodeRfbFramebufferUpdateRequest(false, 0, 0, w, h));
  }

  sendKeyEvent(down: boolean, keysym: number): boolean {
    if (this.state !== 'connected' || !this.ws || this.ws.readyState !== WebSocket.OPEN) {
      return false;
    }
    this.ws.send(encodeRfbKeyEvent(down, keysym));
    return true;
  }

  sendPointerEvent(buttonMask: number, x: number, y: number): boolean {
    if (this.state !== 'connected' || !this.ws || this.ws.readyState !== WebSocket.OPEN) {
      return false;
    }
    this.ws.send(encodeRfbPointerEvent(buttonMask, x, y));
    return true;
  }

  private setState(next: RfbConnectionState, detail?: string): void {
    this.state = next;
    this.callbacks.onStateChange?.(next, detail);
  }

  private handleBinaryMessage(bytes: Uint8Array): void {
    if (!this.ws || this.ws.readyState !== WebSocket.OPEN) return;

    switch (this.stage) {
      case 'await-version': {
        if (bytes.length < 12) {
          this.failHandshake('Invalid RFB server version');
          return;
        }
        this.stage = 'await-security';
        this.ws.send(textEncoder.encode(RFB_VERSION_38));
        return;
      }
      case 'await-security': {
        if (bytes.length < 2) {
          this.failHandshake('Invalid RFB security types');
          return;
        }
        const count = bytes[0];
        let hasNone = false;
        for (let i = 0; i < count && 1 + i < bytes.length; i++) {
          if (bytes[1 + i] === RFB_SECURITY_NONE) {
            hasNone = true;
            break;
          }
        }
        if (!hasNone) {
          this.failHandshake('Server did not offer RFB SecurityType None');
          return;
        }
        this.stage = 'await-security-result';
        this.ws.send(new Uint8Array([RFB_SECURITY_NONE]));
        return;
      }
      case 'await-security-result': {
        if (bytes.length < 4) {
          this.failHandshake('Invalid RFB SecurityResult');
          return;
        }
        const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
        const result = view.getUint32(0, false);
        if (result !== 0) {
          this.failHandshake(`RFB SecurityResult failed (${result})`);
          return;
        }
        // ClientInit: shared-flag = 1
        this.stage = 'await-server-init';
        this.ws.send(new Uint8Array([1]));
        return;
      }
      case 'await-server-init': {
        if (bytes.length < 24) {
          this.failHandshake('Invalid RFB ServerInit');
          return;
        }
        const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
        const width = view.getUint16(0, false);
        const height = view.getUint16(2, false);
        const nameLen = view.getUint32(20, false);
        const nameEnd = Math.min(bytes.length, 24 + nameLen);
        const name = textDecoder.decode(bytes.subarray(24, nameEnd));
        this.fbWidth = width;
        this.fbHeight = height;
        this.stage = 'ready';
        // Ask for Raw plus DesktopSize so the server announces authoritative
        // geometry changes to this already-connected viewer.
        this.ws.send(encodeRfbSetEncodings([RFB_ENCODING_RAW, RFB_ENCODING_DESKTOP_SIZE]));
        this.setState('connected');
        this.callbacks.onServerInit?.({ width, height, name });
        return;
      }
      case 'ready': {
        if (bytes.length === 0) return;
        if (bytes[0] === RFB_MSG_FRAMEBUFFER_UPDATE) {
          const prevWidth = this.fbWidth;
          const prevHeight = this.fbHeight;
          const parsed = parseRfbFramebufferUpdate(bytes, this.fbWidth, this.fbHeight);
          if (!parsed) return;
          const geometryChanged =
            prevWidth > 0 &&
            prevHeight > 0 &&
            (parsed.width !== prevWidth || parsed.height !== prevHeight);
          this.fbWidth = parsed.width;
          this.fbHeight = parsed.height;
          if (geometryChanged) {
            // Geometry change invalidates any in-flight correlated observation
            // for the prior dimensions (fail-closed). The viewer drops old
            // pixels before this update's own epoch is assigned below.
            this.renderEpoch += 1;
            this.callbacks.onGeometryChange?.(parsed.width, parsed.height);
          }
          this.frameEpoch += 1;
          const frameEpoch = this.frameEpoch;
          this.lastDecodedFrame = parsed;
          this.lastDecodedEpoch = frameEpoch;
          this.callbacks.onFrameDecoded?.(parsed, frameEpoch);
        }
      }
    }
  }

  private handleTextMessage(raw: string): void {
    const marker = parseObservationMarker(raw);
    if (!marker) return;

    if (marker.connection_id && marker.connection_id !== this.connectionId) {
      this.connectionId = marker.connection_id;
      this.lastObservationSeq = 0;
      this.callbacks.onConnectionId?.(marker.connection_id);
    }

    if (marker.observation_seq <= this.lastObservationSeq) {
      // Stale or duplicate observation sequence on this connection; ignore.
      return;
    }

    const frame = this.lastDecodedFrame;
    const frameEpoch = this.lastDecodedEpoch;
    if (!frame || frameEpoch !== this.frameEpoch) {
      // No matching decoded binary frame for this marker; do not acknowledge.
      return;
    }
    if (frame.width !== marker.width || frame.height !== marker.height) {
      // Geometry mismatch between decoded frame and marker; fail closed.
      return;
    }
    this.lastObservationSeq = marker.observation_seq;
    this.lastDecodedFrame = null;
    this.lastDecodedEpoch = 0;
    this.renderEpoch += 1;
    const correlatedEpoch = this.renderEpoch;
    this.callbacks.onCorrelatedRefresh?.(frame, marker, correlatedEpoch);
  }

  private failHandshake(reason: string): void {
    this.setState('error', reason);
    const existing = this.ws;
    this.ws = null;
    if (existing) {
      existing.onclose = null;
      try {
        existing.close(1002, reason);
      } catch {
        // Ignore close errors.
      }
    }
  }
}
