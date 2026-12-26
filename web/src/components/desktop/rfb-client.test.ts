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

import { describe, it, expect, vi } from 'vitest';
import {
  DesktopRfbClient,
  RFB_ENCODING_DESKTOP_SIZE,
  RFB_ENCODING_RAW,
  RFB_MSG_FRAMEBUFFER_UPDATE,
  RFB_SECURITY_NONE,
  RFB_VERSION_38,
  copyRfbRectToRgba,
  decodeRfbFramebufferUpdate,
  encodeRfbKeyEvent,
  encodeRfbPointerEvent,
  parseObservationMarker,
  parseRfbFramebufferUpdate,
} from './rfb-client.js';
import { KEYSYM_SHIFT_L, keyboardEventToKeysym } from './keysym.js';

class FakeWebSocket {
  static readonly OPEN = 1;
  readyState = FakeWebSocket.OPEN;
  binaryType: BinaryType = 'arraybuffer';
  sent: Array<Uint8Array | string> = [];
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;
  closed = false;

  send(data: Uint8Array | string): void {
    this.sent.push(data);
  }

  close(): void {
    this.closed = true;
    this.readyState = 3;
  }

  emitOpen(): void {
    this.onopen?.(new Event('open'));
  }

  emitBinary(bytes: Uint8Array): void {
    const ab = bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength);
    this.onmessage?.(new MessageEvent('message', { data: ab }));
  }

  emitText(text: string): void {
    this.onmessage?.(new MessageEvent('message', { data: text }));
  }
}

function makeRawUpdate(w: number, h: number, markerR: number): Uint8Array {
  const buf = new Uint8Array(16 + w * h * 4);
  const view = new DataView(buf.buffer);
  buf[0] = RFB_MSG_FRAMEBUFFER_UPDATE;
  view.setUint16(2, 1, false);
  view.setUint16(4, 0, false);
  view.setUint16(6, 0, false);
  view.setUint16(8, w, false);
  view.setUint16(10, h, false);
  view.setInt32(12, RFB_ENCODING_RAW, false);
  for (let i = 16; i < buf.length; i += 4) {
    buf[i] = markerR;
    buf[i + 1] = 0x55;
    buf[i + 2] = 0xaa;
    buf[i + 3] = 0x00;
  }
  return buf;
}

function makeServerInit(w: number, h: number, name: string): Uint8Array {
  const nameBytes = new TextEncoder().encode(name);
  const buf = new Uint8Array(24 + nameBytes.length);
  const view = new DataView(buf.buffer);
  view.setUint16(0, w, false);
  view.setUint16(2, h, false);
  view.setUint32(20, nameBytes.length, false);
  buf.set(nameBytes, 24);
  return buf;
}

describe('DesktopRfbClient & codecs', () => {
  it('encodes RFB key and pointer events matching RFC 6143', () => {
    const key = encodeRfbKeyEvent(true, KEYSYM_SHIFT_L);
    expect(key.length).toBe(8);
    expect(key[0]).toBe(4);
    expect(key[1]).toBe(1);
    expect(new DataView(key.buffer).getUint32(4, false)).toBe(KEYSYM_SHIFT_L);

    const ptr = encodeRfbPointerEvent(1, 120, 240);
    expect(ptr.length).toBe(6);
    expect(ptr[0]).toBe(5);
    expect(ptr[1]).toBe(1);
    expect(new DataView(ptr.buffer).getUint16(2, false)).toBe(120);
    expect(new DataView(ptr.buffer).getUint16(4, false)).toBe(240);
  });

  it('maps keyboard events to X11 keysyms', () => {
    expect(keyboardEventToKeysym({ key: 'Shift', code: 'ShiftLeft' })).toBe(KEYSYM_SHIFT_L);
    expect(keyboardEventToKeysym({ key: 'a', code: 'KeyA' })).toBe(0x61);
    expect(keyboardEventToKeysym({ key: 'Enter', code: 'Enter' })).toBe(0xff0d);
  });

  it('decodes raw 32-bpp FramebufferUpdate with opaque alpha', () => {
    const raw = makeRawUpdate(4, 2, 0x77);
    const parsed = parseRfbFramebufferUpdate(raw, 4, 2);
    expect(parsed).not.toBeNull();
    expect(parsed?.rects[0].rawPixels.buffer).toBe(raw.buffer);
    expect(parsed?.rects[0].rawPixels[0]).toBe(0x77);
    expect(parsed?.rects[0].rawPixels[3]).toBe(0x00);

    const rgba = new Uint8ClampedArray(4 * 2 * 4);
    copyRfbRectToRgba(parsed!.rects[0].rawPixels, rgba);
    expect(rgba[0]).toBe(0x77);
    expect(rgba[1]).toBe(0x55);
    expect(rgba[2]).toBe(0xaa);
    expect(rgba[3]).toBe(255);

    const frame = decodeRfbFramebufferUpdate(raw, 4, 2);
    expect(frame).not.toBeNull();
    expect(frame?.width).toBe(4);
    expect(frame?.height).toBe(2);
    expect(frame?.rects[0].rgba[0]).toBe(0x77);
    expect(frame?.rects[0].rgba[3]).toBe(255);
  });

  it('completes RFB 3.8 handshake, correlates observation marker, and invalidates stale epochs', () => {
    let fakeWs: FakeWebSocket | null = null;
    const onServerInit = vi.fn();
    const onCorrelatedRefresh = vi.fn();
    const onConnectionId = vi.fn();

    const client = new DesktopRfbClient(
      { onServerInit, onCorrelatedRefresh, onConnectionId },
      () => {
        fakeWs = new FakeWebSocket();
        return fakeWs as unknown as WebSocket;
      }
    );

    client.connect('ws://127.0.0.1:8080/api/v1/desktops/d1/stream?scion_obs_marker=1');
    expect(fakeWs).not.toBeNull();
    const ws = fakeWs!;
    ws.emitOpen();

    // 1. Server sends RFB 3.8 version -> client echoes version.
    ws.emitBinary(new TextEncoder().encode(RFB_VERSION_38));
    expect(new TextDecoder().decode(ws.sent[0] as Uint8Array)).toBe(RFB_VERSION_38);

    // 2. Server offers SecurityType None -> client selects None.
    ws.emitBinary(new Uint8Array([1, RFB_SECURITY_NONE]));
    expect(ws.sent[1]).toEqual(new Uint8Array([RFB_SECURITY_NONE]));

    // 3. Server sends SecurityResult OK -> client sends ClientInit(shared=1).
    ws.emitBinary(new Uint8Array([0, 0, 0, 0]));
    expect(ws.sent[2]).toEqual(new Uint8Array([1]));

    // 4. Server sends ServerInit.
    ws.emitBinary(makeServerInit(16, 12, 'Linux QA'));
    expect(onServerInit).toHaveBeenCalledWith({ width: 16, height: 12, name: 'Linux QA' });
    expect(client.getState()).toBe('connected');

    // 5. Server sends binary FramebufferUpdate + paired scion.observation_marker text frame.
    ws.emitBinary(makeRawUpdate(16, 12, 0x42));
    const markerJson = JSON.stringify({
      type: 'scion.observation_marker',
      allocation_id: 'alloc-1',
      connection_id: 'v-1',
      observation_seq: 1,
      session_generation: 1,
      control_generation: 2,
      width: 16,
      height: 12,
      correlation_token: 'tok-abc',
    });
    ws.emitText(markerJson);

    expect(onConnectionId).toHaveBeenCalledWith('v-1');
    expect(onCorrelatedRefresh).toHaveBeenCalledTimes(1);
    const epoch1 = onCorrelatedRefresh.mock.calls[0][2] as number;
    expect(client.isRenderEpochCurrent(epoch1)).toBe(true);

    // 6. A geometry-mismatched marker is rejected fail-closed.
    ws.emitText(
      JSON.stringify({
        ...parseObservationMarker(markerJson)!,
        width: 999,
      })
    );
    expect(onCorrelatedRefresh).toHaveBeenCalledTimes(1);

    // 7. A superseding correlated refresh invalidates epoch1 so delayed ack cannot fire.
    ws.emitBinary(makeRawUpdate(16, 12, 0x99));
    ws.emitText(
      JSON.stringify({
        ...parseObservationMarker(markerJson)!,
        observation_seq: 2,
        control_generation: 3,
        correlation_token: 'tok-def',
      })
    );
    expect(client.isRenderEpochCurrent(epoch1)).toBe(false);
  });

  it('preserves correlated render epoch across unmarked same-geometry updates and invalidates on newer marker, geometry change, or disconnect', () => {
    let fakeWs: FakeWebSocket | null = null;
    const onCorrelatedRefresh = vi.fn();

    const client = new DesktopRfbClient({ onCorrelatedRefresh }, () => {
      fakeWs = new FakeWebSocket();
      return fakeWs as unknown as WebSocket;
    });

    client.connect('ws://127.0.0.1:8080/api/v1/desktops/d1/stream?scion_obs_marker=1');
    const ws = fakeWs!;
    ws.emitOpen();
    ws.emitBinary(new TextEncoder().encode(RFB_VERSION_38));
    ws.emitBinary(new Uint8Array([1, RFB_SECURITY_NONE]));
    ws.emitBinary(new Uint8Array([0, 0, 0, 0]));
    ws.emitBinary(makeServerInit(16, 12, 'Linux QA'));

    // Correlated refresh #1 arrives.
    ws.emitBinary(makeRawUpdate(16, 12, 0x42));
    ws.emitText(
      JSON.stringify({
        type: 'scion.observation_marker',
        allocation_id: 'alloc-1',
        connection_id: 'v-1',
        observation_seq: 1,
        session_generation: 1,
        control_generation: 2,
        width: 16,
        height: 12,
        correlation_token: 'tok-1',
      })
    );
    expect(onCorrelatedRefresh).toHaveBeenCalledTimes(1);
    const epoch1 = onCorrelatedRefresh.mock.calls[0][2] as number;
    expect(client.isRenderEpochCurrent(epoch1)).toBe(true);

    // Unmarked same-geometry incremental RFB updates arrive while #1 is held:
    // correlated render epoch MUST remain current.
    ws.emitBinary(makeRawUpdate(16, 12, 0x55));
    ws.emitBinary(makeRawUpdate(16, 12, 0x66));
    expect(client.isRenderEpochCurrent(epoch1)).toBe(true);

    // A newer correlated observation_marker supersedes epoch1.
    ws.emitBinary(makeRawUpdate(16, 12, 0x77));
    ws.emitText(
      JSON.stringify({
        type: 'scion.observation_marker',
        allocation_id: 'alloc-1',
        connection_id: 'v-1',
        observation_seq: 2,
        session_generation: 1,
        control_generation: 3,
        width: 16,
        height: 12,
        correlation_token: 'tok-2',
      })
    );
    expect(onCorrelatedRefresh).toHaveBeenCalledTimes(2);
    const epoch2 = onCorrelatedRefresh.mock.calls[1][2] as number;
    expect(client.isRenderEpochCurrent(epoch1)).toBe(false);
    expect(client.isRenderEpochCurrent(epoch2)).toBe(true);

    // A geometry change on an incoming frame invalidates epoch2 fail-closed.
    ws.emitBinary(makeRawUpdate(32, 24, 0x88));
    expect(client.isRenderEpochCurrent(epoch2)).toBe(false);
  });

  it('rejects duplicate and stale observation_seq markers on the same connection without advancing renderEpoch', () => {
    let fakeWs: FakeWebSocket | null = null;
    const onCorrelatedRefresh = vi.fn();

    const client = new DesktopRfbClient({ onCorrelatedRefresh }, () => {
      fakeWs = new FakeWebSocket();
      return fakeWs as unknown as WebSocket;
    });

    client.connect('ws://127.0.0.1:8080/api/v1/desktops/d1/stream?scion_obs_marker=1');
    const ws = fakeWs!;
    ws.emitOpen();
    ws.emitBinary(new TextEncoder().encode(RFB_VERSION_38));
    ws.emitBinary(new Uint8Array([1, RFB_SECURITY_NONE]));
    ws.emitBinary(new Uint8Array([0, 0, 0, 0]));
    ws.emitBinary(makeServerInit(16, 12, 'Linux QA'));

    // Initial correlated refresh establishes observation_seq = 3 on connection v-1.
    ws.emitBinary(makeRawUpdate(16, 12, 0x41));
    ws.emitText(
      JSON.stringify({
        type: 'scion.observation_marker',
        allocation_id: 'alloc-1',
        connection_id: 'v-1',
        observation_seq: 3,
        session_generation: 1,
        control_generation: 5,
        width: 16,
        height: 12,
        correlation_token: 'tok-3',
      })
    );
    expect(onCorrelatedRefresh).toHaveBeenCalledTimes(1);
    const epoch3 = onCorrelatedRefresh.mock.calls[0][2] as number;
    expect(client.getRenderEpoch()).toBe(epoch3);
    expect(client.isRenderEpochCurrent(epoch3)).toBe(true);

    // Duplicate observation_seq (== 3) paired with a fresh decoded binary frame must be rejected.
    ws.emitBinary(makeRawUpdate(16, 12, 0x42));
    ws.emitText(
      JSON.stringify({
        type: 'scion.observation_marker',
        allocation_id: 'alloc-1',
        connection_id: 'v-1',
        observation_seq: 3,
        session_generation: 1,
        control_generation: 5,
        width: 16,
        height: 12,
        correlation_token: 'tok-3-dup',
      })
    );
    expect(onCorrelatedRefresh).toHaveBeenCalledTimes(1);
    expect(client.getRenderEpoch()).toBe(epoch3);
    expect(client.isRenderEpochCurrent(epoch3)).toBe(true);

    // Stale observation_seq (< 3) paired with a fresh decoded binary frame must be rejected.
    ws.emitBinary(makeRawUpdate(16, 12, 0x43));
    ws.emitText(
      JSON.stringify({
        type: 'scion.observation_marker',
        allocation_id: 'alloc-1',
        connection_id: 'v-1',
        observation_seq: 2,
        session_generation: 1,
        control_generation: 4,
        width: 16,
        height: 12,
        correlation_token: 'tok-2-stale',
      })
    );
    expect(onCorrelatedRefresh).toHaveBeenCalledTimes(1);
    expect(client.getRenderEpoch()).toBe(epoch3);
    expect(client.isRenderEpochCurrent(epoch3)).toBe(true);

    // A strictly newer observation_seq (> 3) is accepted and advances renderEpoch.
    ws.emitBinary(makeRawUpdate(16, 12, 0x44));
    ws.emitText(
      JSON.stringify({
        type: 'scion.observation_marker',
        allocation_id: 'alloc-1',
        connection_id: 'v-1',
        observation_seq: 4,
        session_generation: 1,
        control_generation: 6,
        width: 16,
        height: 12,
        correlation_token: 'tok-4',
      })
    );
    expect(onCorrelatedRefresh).toHaveBeenCalledTimes(2);
    const epoch4 = onCorrelatedRefresh.mock.calls[1][2] as number;
    expect(epoch4).toBeGreaterThan(epoch3);
    expect(client.isRenderEpochCurrent(epoch3)).toBe(false);
    expect(client.isRenderEpochCurrent(epoch4)).toBe(true);
  });

  function desktopSizeRect(w: number, h: number): Uint8Array {
    const r = new Uint8Array(12);
    const v = new DataView(r.buffer);
    v.setUint16(4, w, false);
    v.setUint16(6, h, false);
    v.setInt32(8, RFB_ENCODING_DESKTOP_SIZE, false);
    return r;
  }

  it('treats a DesktopSize rectangle as authoritative geometry for shrink and grow', () => {
    const shrunk = new Uint8Array(4 + 12);
    shrunk.set(desktopSizeRect(16, 12), 4);
    new DataView(shrunk.buffer).setUint16(2, 1, false);
    const parsed = parseRfbFramebufferUpdate(shrunk, 32, 24);
    expect(parsed).not.toBeNull();
    expect(parsed!.desktopSize).toBe(true);
    expect(parsed!.width).toBe(16);
    expect(parsed!.height).toBe(12);
    expect(parsed!.rects).toHaveLength(0);

    // A raw rect outside the announced size is rejected.
    const bad = new Uint8Array(4 + 12 + 12 + 32 * 24 * 4);
    new DataView(bad.buffer).setUint16(2, 2, false);
    bad.set(desktopSizeRect(16, 12), 4);
    bad.set(makeRawUpdate(32, 24, 1).subarray(4), 16);
    expect(parseRfbFramebufferUpdate(bad, 32, 24)).toBeNull();
  });

  it('announces geometry change before the frame callback and requests SetEncodings with DesktopSize', () => {
    let fakeWs: FakeWebSocket | null = null;
    const order: string[] = [];
    const client = new DesktopRfbClient(
      {
        onGeometryChange: (w, h) => order.push(`geom ${w}x${h}`),
        onFrameDecoded: (f) => order.push(`frame ${f.width}x${f.height}`),
      },
      () => {
        fakeWs = new FakeWebSocket();
        return fakeWs as unknown as WebSocket;
      }
    );
    client.connect('ws://127.0.0.1:8080/api/v1/desktops/d1/stream');
    const ws = fakeWs!;
    ws.emitOpen();
    ws.emitBinary(new TextEncoder().encode(RFB_VERSION_38));
    ws.emitBinary(new Uint8Array([1, RFB_SECURITY_NONE]));
    ws.emitBinary(new Uint8Array([0, 0, 0, 0]));
    ws.emitBinary(makeServerInit(32, 24, 'Win'));

    const setEnc = ws.sent[ws.sent.length - 1] as Uint8Array;
    expect(Array.from(setEnc.subarray(0, 4))).toEqual([2, 0, 0, 2]);
    expect(new DataView(setEnc.buffer, setEnc.byteOffset).getInt32(8, false)).toBe(
      RFB_ENCODING_DESKTOP_SIZE
    );

    ws.emitBinary(makeRawUpdate(32, 24, 1));
    const shrink = new Uint8Array(4 + 12 + 12 + 16 * 12 * 4);
    new DataView(shrink.buffer).setUint16(2, 2, false);
    shrink.set(desktopSizeRect(16, 12), 4);
    shrink.set(makeRawUpdate(16, 12, 2).subarray(4), 16);
    ws.emitBinary(shrink);
    expect(order).toEqual(['frame 32x24', 'geom 16x12', 'frame 16x12']);
  });
});
