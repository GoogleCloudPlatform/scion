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
 * Offline guest RFB-to-browser framing contract (ptone/scion#13143).
 *
 * `DesktopRfbClient` reads a MESSAGE contract: each binary WebSocket message is
 * exactly one RFB 3.8 handshake step or one whole FramebufferUpdate, as the
 * desktop multiplexer writes them (`pkg/desktop/multiplexer.go`). A guest watch
 * stream is a BYTE stream with arbitrary chunk boundaries. Restoring message
 * boundaries is the Hub's job, not the browser's.
 *
 * The "raw chunk" tests therefore pin what the reader does when that contract
 * is broken. They describe the boundary; they are not behaviour to rely on.
 *
 * Everything here is synthetic: no WebSocket server, Hub, mux or session.
 */

import { afterEach, describe, expect, it } from 'vitest';
import {
  DesktopRfbClient,
  RFB_ENCODING_DESKTOP_SIZE,
  RFB_ENCODING_RAW,
  RFB_VERSION_38,
  copyRfbRectToRgba,
  type ParsedRfbFrame,
} from './rfb-client.js';

class FakeWebSocket {
  static readonly OPEN = 1;
  readyState = FakeWebSocket.OPEN;
  binaryType: BinaryType = 'arraybuffer';
  sent: Uint8Array[] = [];
  closeCode: number | undefined;
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;

  send(data: Uint8Array): void {
    this.sent.push(data.slice());
  }

  close(code?: number): void {
    this.closeCode = code;
    this.readyState = 3;
  }

  emitBinary(bytes: Uint8Array): void {
    this.onmessage?.(new MessageEvent('message', { data: bytes.slice().buffer }));
  }

  emitText(text: string): void {
    this.onmessage?.(new MessageEvent('message', { data: text }));
  }
}

// ---------------------------------------------------------------------------
// Server-side wire fixtures
// ---------------------------------------------------------------------------

function concat(...parts: Uint8Array[]): Uint8Array {
  const out = new Uint8Array(parts.reduce((n, p) => n + p.length, 0));
  let offset = 0;
  for (const part of parts) {
    out.set(part, offset);
    offset += part.length;
  }
  return out;
}

function rectHeader(x: number, y: number, w: number, h: number, encoding: number): Uint8Array {
  const buf = new Uint8Array(12);
  const view = new DataView(buf.buffer);
  view.setUint16(0, x);
  view.setUint16(2, y);
  view.setUint16(4, w);
  view.setUint16(6, h);
  view.setInt32(8, encoding);
  return buf;
}

/** RGBX pixels whose bytes depend on position and `seed`; no byte is zero. */
function pixels(w: number, h: number, seed: number): Uint8Array {
  return Uint8Array.from({ length: w * h * 4 }, (_, i) => ((i * 7 + seed) % 255) + 1);
}

function rawRect(x: number, y: number, w: number, h: number, px: Uint8Array): Uint8Array {
  return concat(rectHeader(x, y, w, h, RFB_ENCODING_RAW), px);
}

function desktopSizeRect(w: number, h: number): Uint8Array {
  return rectHeader(0, 0, w, h, RFB_ENCODING_DESKTOP_SIZE);
}

function update(...rects: Uint8Array[]): Uint8Array {
  return concat(new Uint8Array([0, 0, rects.length >> 8, rects.length & 0xff]), ...rects);
}

function fullFrame(w: number, h: number, seed: number): Uint8Array {
  return update(rawRect(0, 0, w, h, pixels(w, h, seed)));
}

function serverInit(w: number, h: number, name: string): Uint8Array {
  const nameBytes = new TextEncoder().encode(name);
  const head = new Uint8Array(24);
  const view = new DataView(head.buffer);
  view.setUint16(0, w);
  view.setUint16(2, h);
  view.setUint32(20, nameBytes.length);
  return concat(head, nameBytes);
}

const VERSION = new TextEncoder().encode(RFB_VERSION_38);
const SECURITY_TYPES = new Uint8Array([1, 1]);
const SECURITY_OK = new Uint8Array([0, 0, 0, 0]);

/** The four server handshake messages, in the shape the mux writes them. */
function handshake(w: number, h: number): Uint8Array[] {
  return [VERSION, SECURITY_TYPES, SECURITY_OK, serverInit(w, h, 'guest')];
}

function marker(seq: number, width: number, height: number): string {
  return JSON.stringify({
    type: 'scion.observation_marker',
    allocation_id: 'alloc-1',
    connection_id: 'v-1',
    observation_seq: seq,
    session_generation: 1,
    control_generation: 1,
    width,
    height,
    correlation_token: `tok-${seq}`,
  });
}

// ---------------------------------------------------------------------------
// FIXTURE-ONLY framing. Nothing below exists in production code.
// ---------------------------------------------------------------------------

/** FIXTURE-ONLY: cuts a byte stream into chunks of `size`. */
function chunk(bytes: Uint8Array, size: number): Uint8Array[] {
  const out: Uint8Array[] = [];
  for (let i = 0; i < bytes.length; i += size) {
    out.push(bytes.subarray(i, i + size));
  }
  return out;
}

/**
 * FIXTURE-ONLY: stands in for Hub-side framing. It is told each message length
 * in advance, so it parses no RFB and says nothing about how a Hub reframer
 * should work. It emits each message once all of its bytes have arrived.
 */
function fixtureReframe(
  chunks: Uint8Array[],
  lengths: number[],
  emit: (message: Uint8Array, index: number) => void
): void {
  let pending = new Uint8Array(0);
  let next = 0;
  for (const part of chunks) {
    pending = new Uint8Array(concat(pending, part));
    while (next < lengths.length && pending.length >= lengths[next]) {
      emit(pending.slice(0, lengths[next]), next);
      pending = pending.slice(lengths[next]);
      next += 1;
    }
  }
  expect(next).toBe(lengths.length);
  expect(pending).toHaveLength(0);
}

// ---------------------------------------------------------------------------
// Outbound (browser-to-server) contract
// ---------------------------------------------------------------------------

/**
 * FIXTURE-ONLY: a hand copy of the allow-list in
 * `pkg/desktop/guestwatch/rfb_filter.go`, restricted to what this client may
 * send. It is not run against the Go code. Each send must be exactly one
 * message, and SetEncodings is narrowed to Raw and DesktopSize.
 */
function expectWatchOnlyOutbound(sent: Uint8Array[]): void {
  sent.forEach((msg, i) => {
    if (i === 0) {
      expect(new TextDecoder().decode(msg)).toBe(RFB_VERSION_38);
    } else if (i === 1 || i === 2) {
      // Security type None, then ClientInit shared=1.
      expect(Array.from(msg)).toEqual([1]);
    } else if (msg[0] === 2) {
      const view = new DataView(msg.buffer, msg.byteOffset, msg.byteLength);
      const count = view.getUint16(2);
      expect(msg).toHaveLength(4 + 4 * count);
      for (let e = 0; e < count; e++) {
        expect([RFB_ENCODING_RAW, RFB_ENCODING_DESKTOP_SIZE]).toContain(view.getInt32(4 + 4 * e));
      }
    } else {
      // Only FramebufferUpdateRequest is left: no KeyEvent (4), PointerEvent
      // (5), ClientCutText (6), SetDesktopSize (251) or anything else.
      expect(msg[0]).toBe(3);
      expect(msg).toHaveLength(10);
    }
  });
}

const HANDSHAKE_SENDS = [
  Array.from(VERSION),
  [1],
  [1],
  [2, 0, 0, 2, 0, 0, 0, 0, 0xff, 0xff, 0xff, 0x21],
];

const sentBytes = (ws: FakeWebSocket): number[][] => ws.sent.map((m) => Array.from(m));

// ---------------------------------------------------------------------------
// Harness
// ---------------------------------------------------------------------------

interface Harness {
  ws: FakeWebSocket;
  client: DesktopRfbClient;
  events: string[];
  frames: ParsedRfbFrame[];
  paired: Array<{ seq: number; frame: ParsedRfbFrame }>;
  names: string[];
  details: string[];
}

const sockets: FakeWebSocket[] = [];

afterEach(() => {
  // Applies to every scenario in this file, including the broken-framing ones.
  for (const ws of sockets.splice(0)) {
    expectWatchOnlyOutbound(ws.sent);
  }
});

function open(): Harness {
  const ws = new FakeWebSocket();
  sockets.push(ws);
  const events: string[] = [];
  const frames: ParsedRfbFrame[] = [];
  const paired: Array<{ seq: number; frame: ParsedRfbFrame }> = [];
  const names: string[] = [];
  const details: string[] = [];
  const client = new DesktopRfbClient(
    {
      onStateChange: (_state, detail): void => {
        if (detail) details.push(detail);
      },
      onServerInit: (init): void => {
        names.push(init.name);
      },
      onGeometryChange: (w, h): void => {
        events.push(`geometry ${w}x${h}`);
      },
      onFrameDecoded: (frame): void => {
        events.push(`frame ${frame.width}x${frame.height}`);
        frames.push(frame);
      },
      onCorrelatedRefresh: (frame, m): void => {
        paired.push({ seq: m.observation_seq, frame });
      },
    },
    (): WebSocket => ws as unknown as WebSocket
  );
  client.connect('ws://guest.invalid/stream?scion_obs_marker=1');
  ws.onopen?.(new Event('open'));
  return { ws, client, events, frames, paired, names, details };
}

function connected(w: number, h: number): Harness {
  const harness = open();
  for (const message of handshake(w, h)) harness.ws.emitBinary(message);
  expect(harness.client.getState()).toBe('connected');
  return harness;
}

/** Asserts a decoded rect's geometry and exact RGBA bytes (alpha forced to 255). */
function expectRect(
  frame: ParsedRfbFrame,
  index: number,
  [x, y, w, h]: [number, number, number, number],
  source: Uint8Array
): void {
  const rect = frame.rects[index];
  expect([rect.x, rect.y, rect.width, rect.height]).toEqual([x, y, w, h]);
  const rgba = new Uint8ClampedArray(rect.rawPixels.length);
  copyRfbRectToRgba(rect.rawPixels, rgba);
  const expected = Uint8ClampedArray.from(source, (v, i) => (i % 4 === 3 ? 255 : v));
  expect(rgba).toEqual(expected);
}

describe('framed (mux-shaped) delivery: one RFB message per WebSocket message', () => {
  it('completes the handshake with exactly four watch-safe sends', () => {
    const { ws, names } = connected(4, 2);
    expect(names).toEqual(['guest']);
    expect(sentBytes(ws)).toEqual(HANDSHAKE_SENDS);
  });

  it('delivers distinct updates A then B in order, each paired with its own marker', () => {
    const { ws, frames, paired } = connected(4, 2);
    ws.emitBinary(fullFrame(4, 2, 10));
    ws.emitText(marker(1, 4, 2));
    ws.emitBinary(fullFrame(4, 2, 90));
    ws.emitText(marker(2, 4, 2));

    expect(frames).toHaveLength(2);
    expectRect(frames[0], 0, [0, 0, 4, 2], pixels(4, 2, 10));
    expectRect(frames[1], 0, [0, 0, 4, 2], pixels(4, 2, 90));
    expect(paired.map((p) => p.seq)).toEqual([1, 2]);
    expect(paired[0].frame).toBe(frames[0]);
    expect(paired[1].frame).toBe(frames[1]);
  });

  it('lets one marker consume one frame, so a later marker cannot pair it again', () => {
    const { ws, frames, paired } = connected(16, 12);
    ws.emitBinary(fullFrame(16, 12, 10));
    ws.emitText(marker(1, 16, 12));
    ws.emitText(marker(2, 16, 12));
    // A partial next update (raw framing) does not make A available again.
    ws.emitBinary(fullFrame(16, 12, 90).subarray(0, 100));
    ws.emitText(marker(3, 16, 12));

    expect(frames).toHaveLength(1);
    expect(paired.map((p) => p.seq)).toEqual([1]);
    expect(paired[0].frame).toBe(frames[0]);
  });

  it('applies DesktopSize shrink and grow with exact pixels, geometry first', () => {
    const { ws, events, frames } = connected(8, 6);
    ws.emitBinary(fullFrame(8, 6, 1));
    ws.emitBinary(
      update(
        desktopSizeRect(4, 2),
        rawRect(0, 0, 2, 2, pixels(2, 2, 20)),
        rawRect(2, 0, 2, 2, pixels(2, 2, 40))
      )
    );
    ws.emitBinary(update(desktopSizeRect(10, 4), rawRect(0, 0, 10, 4, pixels(10, 4, 60))));

    expect(events).toEqual([
      'frame 8x6',
      'geometry 4x2',
      'frame 4x2',
      'geometry 10x4',
      'frame 10x4',
    ]);
    expect(frames[1].desktopSize).toBe(true);
    expectRect(frames[1], 0, [0, 0, 2, 2], pixels(2, 2, 20));
    expectRect(frames[1], 1, [2, 0, 2, 2], pixels(2, 2, 40));
    expectRect(frames[2], 0, [0, 0, 10, 4], pixels(10, 4, 60));
  });
});

describe('byte stream restored to messages by FIXTURE-ONLY framing', () => {
  // The chunk sizes exercise only the fixture's accumulator. In every case
  // `rfb-client.ts` receives the same framed messages, so these are one piece
  // of evidence about the reader, not five.
  // 128x96 RGBX is 49 152 pixel bytes, so one update spans two 32 KiB reads.
  const messages = [
    ...handshake(128, 96),
    fullFrame(128, 96, 5),
    update(desktopSizeRect(16, 12), rawRect(0, 0, 16, 12, pixels(16, 12, 33))),
    fullFrame(16, 12, 77),
  ];
  const stream = concat(...messages);

  it.each([
    ['1-byte chunks', 1],
    ['mid-header chunks', 3],
    ['mid-rect chunks', 13],
    ['32 KiB Conduit-sized chunks', 32 * 1024],
    ['everything coalesced', stream.length],
  ])(
    'feeds the reader identical framed messages after the fixture accumulates %s',
    (_name, size) => {
      const { ws, events, frames, paired } = open();
      let seq = 0;
      fixtureReframe(
        chunk(stream, size),
        messages.map((m) => m.length),
        (message, index) => {
          ws.emitBinary(message);
          // FIXTURE-ONLY: a raw guest stream carries no observation markers.
          // The fixture adds one after each update, as the mux would.
          if (index >= 4) {
            const last = frames[frames.length - 1];
            ws.emitText(marker(++seq, last.width, last.height));
          }
        }
      );

      expect(events).toEqual(['frame 128x96', 'geometry 16x12', 'frame 16x12', 'frame 16x12']);
      expectRect(frames[0], 0, [0, 0, 128, 96], pixels(128, 96, 5));
      expectRect(frames[1], 0, [0, 0, 16, 12], pixels(16, 12, 33));
      expectRect(frames[2], 0, [0, 0, 16, 12], pixels(16, 12, 77));
      expect(paired.map((p) => p.seq)).toEqual([1, 2, 3]);
      paired.forEach((p, i) => expect(p.frame).toBe(frames[i]));
      expect(sentBytes(ws)).toEqual(HANDSHAKE_SENDS);
    }
  );
});

describe('raw chunks straight to the reader: concatenated handshake messages', () => {
  it('consumes only the version from version+security and then waits', () => {
    const { ws, client } = open();
    ws.emitBinary(concat(VERSION, SECURITY_TYPES));
    expect(client.getState()).toBe('handshaking');
    expect(sentBytes(ws)).toEqual(HANDSHAKE_SENDS.slice(0, 1));
  });

  it('drops a ServerInit concatenated after SecurityResult and then waits', () => {
    const { ws, client, names } = open();
    ws.emitBinary(VERSION);
    ws.emitBinary(SECURITY_TYPES);
    ws.emitBinary(concat(SECURITY_OK, serverInit(4, 2, 'guest')));
    expect(client.getState()).toBe('handshaking');
    expect(names).toEqual([]);
    expect(sentBytes(ws)).toEqual(HANDSHAKE_SENDS.slice(0, 3));
  });

  it('drops an update concatenated after ServerInit', () => {
    const { ws, client, frames } = open();
    const [version, security, result, init] = handshake(4, 2);
    ws.emitBinary(version);
    ws.emitBinary(security);
    ws.emitBinary(result);
    ws.emitBinary(concat(init, fullFrame(4, 2, 10)));
    expect(client.getState()).toBe('connected');
    expect(frames).toHaveLength(0);
  });
});

describe('raw chunks straight to the reader: fragmented handshake messages', () => {
  it.each([
    ['version', 0, 'Invalid RFB server version', 0],
    ['security types', 1, 'Invalid RFB security types', 1],
    ['SecurityResult', 2, 'Invalid RFB SecurityResult', 2],
    ['ServerInit header', 3, 'Invalid RFB ServerInit', 3],
  ])('fails closed on a 1-byte fragment of the %s', (_name, step, reason, sends) => {
    const { ws, client, details } = open();
    const messages = handshake(4, 2);
    for (const message of messages.slice(0, step)) ws.emitBinary(message);
    ws.emitBinary(messages[step].subarray(0, 1));
    expect(client.getState()).toBe('error');
    expect(details).toEqual([reason]);
    expect(ws.closeCode).toBe(1002);
    expect(sentBytes(ws)).toEqual(HANDSHAKE_SENDS.slice(0, sends));
  });

  it('connects with a truncated name when only the ServerInit name is split', () => {
    const { ws, client, names, frames } = open();
    const [version, security, result, init] = handshake(4, 2);
    for (const message of [version, security, result]) ws.emitBinary(message);
    ws.emitBinary(init.subarray(0, 26));
    ws.emitBinary(init.subarray(26));
    expect(client.getState()).toBe('connected');
    expect(names).toEqual(['gu']);
    expect(frames).toHaveLength(0);
  });
});

describe('raw chunks straight to the reader: concatenated updates', () => {
  it('delivers only A from A+B sent as one message, and pairs the next marker with A', () => {
    const { ws, frames, paired } = connected(4, 2);
    ws.emitBinary(concat(fullFrame(4, 2, 10), fullFrame(4, 2, 90)));

    expect(frames).toHaveLength(1);
    expectRect(frames[0], 0, [0, 0, 4, 2], pixels(4, 2, 10));
    // A marker meant for B is accepted for A: the geometry check cannot tell
    // them apart. Framing must be correct before markers can be trusted.
    ws.emitText(marker(1, 4, 2));
    expect(paired).toHaveLength(1);
    expect(paired[0].frame).toBe(frames[0]);
  });

  it('loses a DesktopSize change carried by B and rejects the marker for its geometry', () => {
    const { ws, events, paired } = connected(4, 2);
    ws.emitBinary(
      concat(
        fullFrame(4, 2, 10),
        update(desktopSizeRect(2, 2), rawRect(0, 0, 2, 2, pixels(2, 2, 90)))
      )
    );
    ws.emitText(marker(1, 2, 2));

    expect(events).toEqual(['frame 4x2']);
    expect(paired).toHaveLength(0);
  });
});

describe('raw chunks straight to the reader: fragmented updates', () => {
  const single = fullFrame(16, 12, 10);
  const large = fullFrame(128, 96, 5);

  // Silence here depends on the bytes: `pixels()` never yields zero, so no
  // continuation chunk looks like an update header. It is not a guarantee.
  it.each([
    ['1-byte chunks', single, 1],
    ['a split update header', single, 3],
    ['a split pixel payload', single, 300],
    ['32 KiB Conduit-sized chunks', large, 32 * 1024],
  ])('decodes nothing and stays connected across %s', (_name, message, size) => {
    const { ws, client, events } = connected(16, 12);
    for (const part of chunk(message, size)) ws.emitBinary(part);
    expect(events).toEqual([]);
    expect(client.getState()).toBe('connected');
  });

  it.each([
    ['a split inside a rect header', fullFrame(16, 12, 10), 10],
    [
      'a split after a DesktopSize rect, which also loses the resize',
      update(desktopSizeRect(8, 6), rawRect(0, 0, 8, 6, pixels(8, 6, 40))),
      16,
    ],
  ])('emits a spurious empty frame on %s', (_name, message, size) => {
    // The second chunk starts 00 ?? 00 00, which reads as "FramebufferUpdate
    // with zero rectangles".
    const { ws, events, frames } = connected(16, 12);
    for (const part of chunk(message, size)) ws.emitBinary(part);
    expect(events).toEqual(['frame 16x12']);
    expect(frames[0].rects).toHaveLength(0);
  });

  it('pairs a marker with the previous frame while the next update is partial', () => {
    const { ws, frames, paired } = connected(16, 12);
    ws.emitBinary(fullFrame(16, 12, 10));
    ws.emitBinary(fullFrame(16, 12, 90).subarray(0, 100));
    ws.emitText(marker(1, 16, 12));
    expect(frames).toHaveLength(1);
    expect(paired[0].frame).toBe(frames[0]);
  });

  it('mistakes a zero-leading pixel continuation for an empty update', () => {
    // Black pixels reach the same misreading from inside the payload.
    const black = update(rawRect(0, 0, 16, 12, new Uint8Array(16 * 12 * 4)));
    const { ws, frames, paired } = connected(16, 12);
    ws.emitBinary(black.subarray(0, 100));
    ws.emitBinary(black.subarray(100, 200));
    ws.emitText(marker(1, 16, 12));

    expect(frames).toHaveLength(1);
    expect(frames[0].rects).toHaveLength(0);
    expect(paired[0].frame).toBe(frames[0]);
  });
});

describe('zero input transmission', () => {
  it('refuses key and pointer input until the handshake completes', () => {
    const { ws, client } = open();
    const messages = handshake(4, 2);
    for (const [step, message] of messages.entries()) {
      expect(client.sendKeyEvent(true, 0x61)).toBe(false);
      expect(client.sendPointerEvent(1, 1, 1)).toBe(false);
      client.requestFullRefresh();
      expect(sentBytes(ws)).toEqual(HANDSHAKE_SENDS.slice(0, step));
      ws.emitBinary(message);
    }
    expect(sentBytes(ws)).toEqual(HANDSHAKE_SENDS);
  });

  it('sends nothing on frames, geometry changes, markers or ignored server messages', () => {
    const { ws } = connected(4, 2);
    ws.emitBinary(fullFrame(4, 2, 10));
    ws.emitText(marker(1, 4, 2));
    ws.emitBinary(update(desktopSizeRect(2, 2), rawRect(0, 0, 2, 2, pixels(2, 2, 40))));
    // ServerCutText "hi": the reader ignores it and echoes no clipboard.
    ws.emitBinary(new Uint8Array([3, 0, 0, 0, 0, 0, 0, 2, 0x68, 0x69]));
    ws.emitBinary(new Uint8Array([2])); // Bell
    expect(sentBytes(ws)).toEqual(HANDSHAKE_SENDS);
  });

  it('adds only a non-incremental FramebufferUpdateRequest on an explicit refresh', () => {
    const { ws, client } = connected(4, 2);
    client.requestFullRefresh();
    expect(sentBytes(ws)).toEqual([...HANDSHAKE_SENDS, [3, 0, 0, 0, 0, 0, 0, 4, 0, 2]]);
  });

  it('has no read-only mode of its own: an explicit input call does send', () => {
    // Watch-only therefore rests on the viewer gating these calls while
    // watching, and on server-side input denial (guest filter, Hub input gate).
    const { ws, client } = connected(4, 2);
    expect(client.sendKeyEvent(true, 0x61)).toBe(true);
    expect(client.sendPointerEvent(1, 1, 1)).toBe(true);
    expect(ws.sent.slice(HANDSHAKE_SENDS.length).map((m) => m[0])).toEqual([4, 5]);
    ws.sent.length = HANDSHAKE_SENDS.length;
  });
});
