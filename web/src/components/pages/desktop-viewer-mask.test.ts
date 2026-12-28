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

import { describe, it, expect, beforeAll, beforeEach, afterEach, vi } from 'vitest';
import { DESKTOPS_FLAG, setFeatureFlag } from '../../utils/feature-flags.js';
import type { ScionPageDesktopViewer } from './desktop-viewer.js';

vi.mock('../../utils/toast.js', () => ({
  showToast: vi.fn(),
}));

const enc = new TextEncoder();

/** Tracks a real RGBA bitmap per canvas so tests can inspect actual pixels. */
class BitmapContexts {
  private readonly maps = new WeakMap<
    HTMLCanvasElement,
    { w: number; h: number; data: Uint8ClampedArray }
  >();

  bitmap(canvas: HTMLCanvasElement): Uint8ClampedArray {
    const cur = this.maps.get(canvas);
    if (cur && cur.w === canvas.width && cur.h === canvas.height) return cur.data;
    // Changing a canvas dimension resets its bitmap, as in a browser.
    const next = {
      w: canvas.width,
      h: canvas.height,
      data: new Uint8ClampedArray(canvas.width * canvas.height * 4),
    };
    this.maps.set(canvas, next);
    return next.data;
  }

  install(): void {
    // eslint-disable-next-line @typescript-eslint/no-this-alias
    const self = this;
    vi.spyOn(HTMLCanvasElement.prototype, 'getContext').mockImplementation(function (
      this: HTMLCanvasElement
    ) {
      // eslint-disable-next-line @typescript-eslint/no-this-alias
      const canvas = this;
      return {
        createImageData: (w: number, h: number) => ({
          width: w,
          height: h,
          data: new Uint8ClampedArray(w * h * 4),
        }),
        putImageData: (img: ImageData, dx: number, dy: number) => {
          const data = self.bitmap(canvas);
          for (let row = 0; row < img.height; row++) {
            const src = img.data.subarray(row * img.width * 4, (row + 1) * img.width * 4);
            data.set(src, ((dy + row) * canvas.width + dx) * 4);
          }
        },
        clearRect: (x: number, y: number, w: number, h: number) => {
          const data = self.bitmap(canvas);
          for (let row = y; row < y + h; row++) {
            data.fill(0, (row * canvas.width + x) * 4, (row * canvas.width + x + w) * 4);
          }
        },
      } as unknown as CanvasRenderingContext2D;
    } as unknown as typeof HTMLCanvasElement.prototype.getContext);
  }
}

function rawRect(x: number, y: number, w: number, h: number, red: number): Uint8Array {
  const px = new Uint8Array(12 + w * h * 4);
  const v = new DataView(px.buffer);
  v.setUint16(0, x, false);
  v.setUint16(2, y, false);
  v.setUint16(4, w, false);
  v.setUint16(6, h, false);
  v.setInt32(8, 0, false);
  for (let i = 12; i < px.length; i += 4) {
    px[i] = red;
    px[i + 1] = 0xee;
    px[i + 2] = 0x11;
    px[i + 3] = 0;
  }
  return px;
}

function update(rects: Uint8Array[]): Uint8Array {
  const total = 4 + rects.reduce((n, r) => n + r.length, 0);
  const buf = new Uint8Array(total);
  new DataView(buf.buffer).setUint16(2, rects.length, false);
  let off = 4;
  for (const r of rects) {
    buf.set(r, off);
    off += r.length;
  }
  return buf;
}

const fullFrame = (w: number, h: number, red: number): Uint8Array =>
  update([rawRect(0, 0, w, h, red)]);

function desktopSizeRect(w: number, h: number): Uint8Array {
  const r = new Uint8Array(12);
  const v = new DataView(r.buffer);
  v.setUint16(4, w, false);
  v.setUint16(6, h, false);
  v.setInt32(8, -223, false);
  return r;
}

function marker(seq: number, w: number, h: number, token: string, conn = 'v-1'): string {
  return JSON.stringify({
    type: 'scion.observation_marker',
    allocation_id: 'alloc-1',
    connection_id: conn,
    observation_seq: seq,
    session_generation: 1,
    control_generation: 3,
    width: w,
    height: h,
    correlation_token: token,
  });
}

describe('scion-page-desktop-viewer surface masking and resize', () => {
  const bitmaps = new BitmapContexts();
  const sockets: FakeWS[] = [];
  let initW = 16;
  let initH = 12;
  let desktopBody: Record<string, unknown>;
  let desktopStatus = 200;
  let acks: number[] = [];
  let rafQueue = new Map<number, FrameRequestCallback>();
  let nextRaf = 1;
  let OrigWS: typeof WebSocket;

  class FakeWS {
    static readonly OPEN = 1;
    readyState = 1;
    binaryType = 'arraybuffer';
    onopen: (() => void) | null = null;
    onmessage: ((ev: MessageEvent) => void) | null = null;
    onerror: (() => void) | null = null;
    onclose: ((ev: CloseEvent) => void) | null = null;
    private step = 0;
    constructor() {
      sockets.push(this);
      queueMicrotask(() => {
        this.onopen?.();
        this.emitBinary(enc.encode('RFB 003.008\n'));
      });
    }
    emitBinary(bytes: Uint8Array): void {
      const ab = bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength);
      this.onmessage?.(new MessageEvent('message', { data: ab }));
    }
    emitText(text: string): void {
      this.onmessage?.(new MessageEvent('message', { data: text }));
    }
    drop(): void {
      this.readyState = 3;
      this.onclose?.({ code: 1006, reason: '' } as CloseEvent);
    }
    close(): void {
      this.readyState = 3;
    }
    send(): void {
      this.step += 1;
      if (this.step === 1) this.emitBinary(new Uint8Array([1, 1]));
      else if (this.step === 2) this.emitBinary(new Uint8Array([0, 0, 0, 0]));
      else if (this.step === 3) {
        const init = new Uint8Array(24);
        const v = new DataView(init.buffer);
        v.setUint16(0, initW, false);
        v.setUint16(2, initH, false);
        this.emitBinary(init);
      }
    }
  }

  const ws = (): FakeWS => sockets[sockets.length - 1];
  const flushRaf = (): void => {
    const cbs = [...rafQueue.values()];
    rafQueue = new Map();
    for (const cb of cbs) cb(0);
  };

  const summary = (over: Record<string, unknown> = {}): Record<string, unknown> => ({
    id: 'desk-1',
    project_id: 'proj-1',
    name: 'Desk',
    status: 'active',
    control_state: 'active',
    active_operator_id: 'user-a',
    session_generation: 1,
    control_generation: 3,
    control_paused: false,
    frame_ready: true,
    gray_screen_detected: false,
    viewer_count: 1,
    stream_path: '/api/v1/desktops/desk-1/stream',
    participants: [{ principal_id: 'user-a', principal_kind: 'human', role: 'owner' }],
    ...over,
  });

  async function mount(): Promise<{ el: ScionPageDesktopViewer; canvas: HTMLCanvasElement }> {
    const el = document.createElement('scion-page-desktop-viewer') as ScionPageDesktopViewer;
    el.projectId = 'proj-1';
    el.desktopId = 'desk-1';
    el.pageData = {
      path: '/projects/proj-1/desktops/desk-1',
      title: 'Desktop',
      user: { id: 'user-a', email: 'a@example.com', name: 'User A' },
    };
    document.body.appendChild(el);
    await vi.waitFor(() => expect(sockets.length).toBeGreaterThan(0));
    await vi.waitFor(() =>
      expect(el.shadowRoot?.querySelector('[data-testid="desktop-canvas"]')).not.toBeNull()
    );
    const canvas = el.shadowRoot!.querySelector(
      '[data-testid="desktop-canvas"]'
    ) as HTMLCanvasElement;
    return { el, canvas };
  }

  const overlay = (el: ScionPageDesktopViewer): HTMLElement | null =>
    el.shadowRoot?.querySelector('[data-testid="desktop-canvas-overlay"]') as HTMLElement | null;
  const nonZero = (canvas: HTMLCanvasElement): number =>
    bitmaps.bitmap(canvas).reduce((n, b) => n + (b !== 0 ? 1 : 0), 0);
  const redAt = (canvas: HTMLCanvasElement, x: number, y: number): number =>
    bitmaps.bitmap(canvas)[(y * canvas.width + x) * 4];

  /** Paints a first acknowledged full frame so the driver is unblocked. */
  async function paintInitial(
    el: ScionPageDesktopViewer,
    canvas: HTMLCanvasElement
  ): Promise<void> {
    ws().emitBinary(fullFrame(initW, initH, 0x42));
    ws().emitText(marker(1, initW, initH, 'tok-1'));
    await vi.waitFor(() => expect(canvas.getAttribute('data-input-state')).toBe('enabled'));
    expect(redAt(canvas, 0, 0)).toBe(0x42);
    expect(overlay(el)).toBeNull();
    flushRaf();
  }

  beforeAll(async () => {
    await import('./desktop-viewer.js');
  });

  beforeEach(() => {
    vi.restoreAllMocks();
    setFeatureFlag(DESKTOPS_FLAG, true);
    sockets.length = 0;
    initW = 16;
    initH = 12;
    desktopBody = summary();
    desktopStatus = 200;
    acks = [];
    rafQueue = new Map();
    nextRaf = 1;
    OrigWS = globalThis.WebSocket;
    vi.stubGlobal('WebSocket', FakeWS);
    vi.stubGlobal('requestAnimationFrame', (cb: FrameRequestCallback): number => {
      const id = nextRaf++;
      rafQueue.set(id, cb);
      return id;
    });
    // Cancellation is deliberately a no-op: the paint is already "in flight".
    vi.stubGlobal('cancelAnimationFrame', (): void => undefined);
    bitmaps.install();
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/control/ack-observation')) {
        acks.push(JSON.parse(init?.body as string).observation_seq as number);
        return Promise.resolve(
          new Response(JSON.stringify({ is_driving_connection: true }), { status: 200 })
        );
      }
      if (url.includes('/api/v1/desktops/desk-1')) {
        return Promise.resolve(
          new Response(JSON.stringify(desktopBody), { status: desktopStatus })
        );
      }
      return Promise.resolve(
        new Response(JSON.stringify({ id: 'proj-1', name: 'Demo' }), { status: 200 })
      );
    });
  });

  afterEach(() => {
    document.body.innerHTML = '';
    setFeatureFlag(DESKTOPS_FLAG, false);
    vi.stubGlobal('WebSocket', OrigWS);
    vi.unstubAllGlobals();
  });

  it('masks opaquely and clears pixels on tunnel loss; a delayed paint cannot repaint, even after reconnect', async () => {
    const { el, canvas } = await mount();
    let release: () => void = () => undefined;
    let hold = false;
    el.setBeforeCanvasPaintHook(async (m) => {
      if (hold && m.observation_seq === 2) {
        await new Promise<void>((r) => (release = r));
      }
    });
    await paintInitial(el, canvas);

    hold = true;
    ws().emitBinary(fullFrame(16, 12, 0x77));
    ws().emitText(marker(2, 16, 12, 'tok-2'));
    await new Promise((r) => setTimeout(r, 0));
    expect(redAt(canvas, 0, 0)).toBe(0x42);

    ws().drop();
    await vi.waitFor(() => expect(overlay(el)).not.toBeNull());
    expect(overlay(el)!.getAttribute('data-mask-reason')).toBe('disconnected');
    expect(canvas.getAttribute('data-surface-masked')).toBe('true');
    expect(nonZero(canvas)).toBe(0);
    expect(getComputedStyle(overlay(el)!).opacity).not.toBe('0.92');

    release();
    await new Promise((r) => setTimeout(r, 10));
    expect(nonZero(canvas)).toBe(0);
    expect(acks).toEqual([1]);

    // Recovery: reconnect; the fresh observation unblocks the driver, and the
    // old delayed paint (released above) never shows.
    hold = false;
    (el.shadowRoot!.querySelector('[data-testid="desktop-reconnect-btn"]') as HTMLElement).click();
    await vi.waitFor(() => expect(sockets.length).toBe(2));
    await vi.waitFor(() => expect(ws().readyState).toBe(1));
    ws().emitBinary(fullFrame(16, 12, 0xc1));
    ws().emitText(marker(1, 16, 12, 'tok-new', 'v-2'));
    await vi.waitFor(() => expect(canvas.getAttribute('data-input-state')).toBe('enabled'));
    expect(redAt(canvas, 0, 0)).toBe(0xc1);
    expect(acks).toEqual([1, 1]);
    expect(overlay(el)).toBeNull();
  });

  it('drops a delayed paint that was already in flight on the old connection when a new one is up', async () => {
    const { el, canvas } = await mount();
    let release: () => void = () => undefined;
    el.setBeforeCanvasPaintHook(async (m) => {
      if (m.correlation_token === 'tok-old') {
        await new Promise<void>((r) => (release = r));
      }
    });
    ws().emitBinary(fullFrame(16, 12, 0x99));
    ws().emitText(marker(1, 16, 12, 'tok-old'));
    await new Promise((r) => setTimeout(r, 0));

    (el.shadowRoot!.querySelector('[data-testid="desktop-disconnect-btn"]') as HTMLElement).click();
    await vi.waitFor(() =>
      expect(el.shadowRoot!.querySelector('[data-testid="desktop-reconnect-btn"]')).not.toBeNull()
    );
    (el.shadowRoot!.querySelector('[data-testid="desktop-reconnect-btn"]') as HTMLElement).click();
    await vi.waitFor(() => expect(sockets.length).toBe(2));
    await vi.waitFor(() => expect(ws().readyState).toBe(1));
    ws().emitBinary(fullFrame(16, 12, 0xc1));
    ws().emitText(marker(1, 16, 12, 'tok-new', 'v-2'));
    await vi.waitFor(() => expect(redAt(canvas, 0, 0)).toBe(0xc1));

    release();
    await new Promise((r) => setTimeout(r, 10));
    expect(redAt(canvas, 0, 0)).toBe(0xc1);
    expect(acks).toEqual([1]);
  });

  it('invalidates a queued rAF paint on loss', async () => {
    const { el, canvas } = await mount();
    await paintInitial(el, canvas);
    ws().emitBinary(fullFrame(16, 12, 0x55));
    expect(rafQueue.size).toBeGreaterThan(0);
    ws().drop();
    await vi.waitFor(() => expect(overlay(el)).not.toBeNull());
    flushRaf();
    expect(nonZero(canvas)).toBe(0);
  });

  it('masks and clears when capture goes unready, ignores a delayed paint, and reveals only on a fresh full frame', async () => {
    const { el, canvas } = await mount();
    let release: () => void = () => undefined;
    let hold = false;
    el.setBeforeCanvasPaintHook(async (m) => {
      if (hold && m.observation_seq === 2) {
        await new Promise<void>((r) => (release = r));
      }
    });
    await paintInitial(el, canvas);
    hold = true;
    ws().emitBinary(fullFrame(16, 12, 0x77));
    ws().emitText(marker(2, 16, 12, 'tok-2'));
    await new Promise((r) => setTimeout(r, 0));

    desktopBody = summary({ frame_ready: false });
    await el.refreshStatus();
    await vi.waitFor(() => expect(overlay(el)).not.toBeNull());
    expect(overlay(el)!.getAttribute('data-mask-reason')).toBe('unready');
    expect(nonZero(canvas)).toBe(0);

    release();
    await new Promise((r) => setTimeout(r, 10));
    expect(nonZero(canvas)).toBe(0);
    expect(acks).toEqual([1]);

    // Capture recovers: still masked until a fresh full frame is painted.
    hold = false;
    desktopBody = summary({ frame_ready: true });
    await el.refreshStatus();
    await el.updateComplete;
    expect(overlay(el)).not.toBeNull();
    expect(nonZero(canvas)).toBe(0);

    // A partial update cannot reveal a half-painted surface.
    ws().emitBinary(update([rawRect(2, 2, 4, 4, 0x31)]));
    flushRaf();
    await el.updateComplete;
    expect(nonZero(canvas)).toBe(0);
    expect(overlay(el)).not.toBeNull();

    ws().emitBinary(fullFrame(16, 12, 0x61));
    ws().emitText(marker(3, 16, 12, 'tok-3'));
    await vi.waitFor(() => expect(canvas.getAttribute('data-input-state')).toBe('enabled'));
    expect(redAt(canvas, 0, 0)).toBe(0x61);
    expect(overlay(el)).toBeNull();
    expect(acks).toEqual([1, 3]);
  });

  it('masks and clears an open viewer when the record becomes an unverified fixed-console source, and a late paint or reconnect cannot repaint', async () => {
    const { el, canvas } = await mount();
    await paintInitial(el, canvas);
    expect(nonZero(canvas)).toBeGreaterThan(0);
    ws().emitBinary(fullFrame(16, 12, 0x55));
    expect(rafQueue.size).toBeGreaterThan(0);

    // The masked projection carries no broker, allocation or stream path.
    desktopBody = summary({
      status: 'unavailable',
      control_state: 'unavailable',
      frame_ready: false,
      gray_screen_detected: true,
      watch_only: true,
      source_unverified: true,
      broker_id: undefined,
      target_id: undefined,
      allocation_id: undefined,
      stream_path: '',
    });
    await el.refreshStatus();
    await vi.waitFor(() => expect(overlay(el)).not.toBeNull());
    expect(nonZero(canvas)).toBe(0);

    // A queued paint and a late frame on the old socket cannot repaint.
    flushRaf();
    expect(nonZero(canvas)).toBe(0);
    ws().emitBinary(fullFrame(16, 12, 0x66));
    ws().emitText(marker(2, 16, 12, 'tok-late'));
    flushRaf();
    await new Promise((r) => setTimeout(r, 10));
    expect(nonZero(canvas)).toBe(0);
    expect(acks).toEqual([1]);

    // Stream loss (the server refuses reopen) keeps the surface masked.
    ws().drop();
    await el.updateComplete;
    expect(nonZero(canvas)).toBe(0);
    expect(overlay(el)).not.toBeNull();
  });

  it.each([
    ['revoked', 403],
    ['deleted', 404],
  ])('clears the canvas immediately when the desktop is %s (%i)', async (_name, status) => {
    const { el, canvas } = await mount();
    await paintInitial(el, canvas);
    ws().emitBinary(fullFrame(16, 12, 0x55));
    expect(rafQueue.size).toBeGreaterThan(0);

    desktopStatus = status;
    desktopBody = { error: { code: 'gone', message: 'gone' } };
    await el.refreshStatus();
    expect(nonZero(canvas)).toBe(0);
    flushRaf();
    expect(nonZero(canvas)).toBe(0);
    await vi.waitFor(() =>
      expect(el.shadowRoot?.querySelector('[data-testid="desktop-viewer-error"]')).not.toBeNull()
    );
  });

  it('shrink: DesktopSize clears old extents, holds reveal for the full frame, leaves no old pixels', async () => {
    initW = 32;
    initH = 24;
    const { el, canvas } = await mount();
    ws().emitBinary(
      update([rawRect(0, 0, 32, 24, 0x42)]) // large frame, red=0x42 everywhere incl. bottom/right
    );
    ws().emitText(marker(1, 32, 24, 'tok-1'));
    await vi.waitFor(() => expect(canvas.getAttribute('data-input-state')).toBe('enabled'));
    expect(redAt(canvas, 31, 23)).toBe(0x42);

    // DesktopSize-only update (no pixels yet).
    ws().emitBinary(update([desktopSizeRect(16, 12)]));
    await vi.waitFor(() => expect(canvas.width).toBe(16));
    expect(canvas.height).toBe(12);
    expect(nonZero(canvas)).toBe(0);
    expect(overlay(el)).not.toBeNull();
    expect(canvas.getAttribute('data-input-state')).toBe('blocked');

    // Fresh full frame at the new geometry.
    ws().emitBinary(update([desktopSizeRect(16, 12), rawRect(0, 0, 16, 12, 0x24)]));
    ws().emitText(marker(2, 16, 12, 'tok-2'));
    await vi.waitFor(() => expect(acks).toEqual([1, 2]));
    await vi.waitFor(() => expect(canvas.getAttribute('data-input-state')).toBe('enabled'));
    const px = bitmaps.bitmap(canvas);
    expect(px.length).toBe(16 * 12 * 4);
    for (let i = 0; i < px.length; i += 4) {
      expect(px[i]).toBe(0x24);
    }
    expect(overlay(el)).toBeNull();
  });

  it('grow: clears the old surface and paints the new full frame at the larger size', async () => {
    const { el, canvas } = await mount();
    await paintInitial(el, canvas);
    ws().emitBinary(update([desktopSizeRect(32, 24), rawRect(0, 0, 32, 24, 0x24)]));
    ws().emitText(marker(2, 32, 24, 'tok-2'));
    await vi.waitFor(() => expect(acks).toEqual([1, 2]));
    await vi.waitFor(() => expect(canvas.getAttribute('data-input-state')).toBe('enabled'));
    expect(canvas.width).toBe(32);
    expect(canvas.height).toBe(24);
    expect(redAt(canvas, 0, 0)).toBe(0x24);
    expect(redAt(canvas, 31, 23)).toBe(0x24);
    expect(acks).toEqual([1, 2]);
  });

  it('omits Take/Pause control and shows a Watch only indicator when watch_only is true', async () => {
    desktopBody = summary({ watch_only: true });
    const { el } = await mount();
    const q = (id: string): Element | null => el.shadowRoot!.querySelector(`[data-testid="${id}"]`);
    expect(q('desktop-take-control-btn')).toBeNull();
    expect(q('desktop-pause-control-btn')).toBeNull();
    expect(q('desktop-watch-only-indicator')).not.toBeNull();
    expect(el.shadowRoot!.textContent).not.toContain('Take control');
  });

  it('keeps the control buttons when watch_only is false or absent', async () => {
    const { el } = await mount();
    const q = (id: string): Element | null => el.shadowRoot!.querySelector(`[data-testid="${id}"]`);
    expect(q('desktop-take-control-btn')).not.toBeNull();
    expect(q('desktop-pause-control-btn')).not.toBeNull();
    expect(q('desktop-watch-only-indicator')).toBeNull();
  });
});
