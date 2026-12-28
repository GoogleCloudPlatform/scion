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
import { clearAdminStatus } from '../../client/admin-status.js';
import type { ScionPageDesktopViewer } from './desktop-viewer.js';

vi.mock('../../utils/toast.js', () => ({
  showToast: vi.fn(),
}));

describe('scion-page-desktop-viewer', () => {
  beforeAll(async () => {
    await import('./desktop-viewer.js');
  });

  beforeEach(() => {
    vi.restoreAllMocks();
    setFeatureFlag(DESKTOPS_FLAG, false);
  });

  afterEach(() => {
    document.body.innerHTML = '';
    setFeatureFlag(DESKTOPS_FLAG, false);
  });

  it('renders 404 and makes zero API calls when hub.desktops is off', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch');
    const el = document.createElement('scion-page-desktop-viewer') as ScionPageDesktopViewer;
    el.projectId = 'proj-1';
    el.desktopId = 'desk-1';
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('scion-page-404')).not.toBeNull();
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('renders gray-screen / capture unready state clearly and blocks input', async () => {
    setFeatureFlag(DESKTOPS_FLAG, true);
    const OrigWS = globalThis.WebSocket;
    const enc = new TextEncoder();
    class StubWS {
      static readonly OPEN = 1;
      readyState = 1;
      binaryType = 'arraybuffer';
      onopen: (() => void) | null = null;
      onmessage: ((ev: MessageEvent) => void) | null = null;
      onerror: (() => void) | null = null;
      onclose: (() => void) | null = null;
      private step = 0;
      constructor() {
        queueMicrotask(() => {
          this.onopen?.();
          this.emit(enc.encode('RFB 003.008\n'));
        });
      }
      private emit(bytes: Uint8Array): void {
        const ab = bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength);
        this.onmessage?.(new MessageEvent('message', { data: ab }));
      }
      close(): void {
        this.readyState = 3;
      }
      send(): void {
        this.step += 1;
        if (this.step === 1) {
          this.emit(new Uint8Array([1, 1]));
        } else if (this.step === 2) {
          this.emit(new Uint8Array([0, 0, 0, 0]));
        } else if (this.step === 3) {
          const init = new Uint8Array(24);
          const v = new DataView(init.buffer);
          v.setUint16(0, 320, false);
          v.setUint16(2, 200, false);
          this.emit(init);
        }
      }
    }
    vi.stubGlobal('WebSocket', StubWS);

    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/api/v1/desktops/desk-gray')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              id: 'desk-gray',
              project_id: 'proj-1',
              name: 'Gray Control Desktop',
              status: 'paused',
              control_state: 'paused',
              session_generation: 1,
              control_generation: 1,
              control_paused: true,
              frame_ready: false,
              gray_screen_detected: true,
              viewer_count: 1,
              stream_path: '/api/v1/desktops/desk-gray/stream',
              participants: [
                { principal_id: 'user-a', principal_kind: 'human', role: 'owner' },
                { principal_id: 'user-b', principal_kind: 'human', role: 'viewer' },
              ],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(
        new Response(JSON.stringify({ id: 'proj-1', name: 'Demo' }), { status: 200 })
      );
    });

    const el = document.createElement('scion-page-desktop-viewer') as ScionPageDesktopViewer;
    el.projectId = 'proj-1';
    el.desktopId = 'desk-gray';
    el.pageData = {
      path: '/projects/proj-1/desktops/desk-gray',
      title: 'Desktop',
      user: { id: 'user-a', email: 'a@example.com', name: 'User A' },
    };
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="desktop-canvas-overlay"]')?.textContent
      ).toContain('Capture unready / gray screen');
    });

    const canvas = el.shadowRoot?.querySelector('[data-testid="desktop-canvas"]');
    expect(canvas?.getAttribute('data-input-state')).toBe('blocked');
    expect(el.shadowRoot?.querySelectorAll('[data-testid="desktop-participant-row"]').length).toBe(
      2
    );

    vi.stubGlobal('WebSocket', OrigWS);
  });

  it('does not open a WebSocket or start polling when unmounted while initial load is in flight', async () => {
    vi.useFakeTimers();
    setFeatureFlag(DESKTOPS_FLAG, true);
    const OrigWS = globalThis.WebSocket;
    const wsCtor = vi.fn();
    vi.stubGlobal('WebSocket', wsCtor);

    let resolveFetch: ((res: Response) => void) | null = null;
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(
      () =>
        new Promise<Response>((resolve) => {
          resolveFetch = resolve;
        })
    );

    try {
      const el = document.createElement('scion-page-desktop-viewer') as ScionPageDesktopViewer;
      el.projectId = 'proj-1';
      el.desktopId = 'desk-unmount';
      document.body.appendChild(el);
      await vi.advanceTimersByTimeAsync(0);

      expect(fetchSpy).toHaveBeenCalledTimes(1);
      expect(resolveFetch).not.toBeNull();

      // Unmount while the initial GET /api/v1/desktops/{id} request is still pending.
      el.remove();

      resolveFetch!(
        new Response(
          JSON.stringify({
            id: 'desk-unmount',
            project_id: 'proj-1',
            name: 'Unmounted Desktop',
            status: 'paused',
            control_state: 'paused',
            session_generation: 1,
            control_generation: 1,
            control_paused: true,
            frame_ready: true,
            gray_screen_detected: false,
            viewer_count: 0,
            stream_path: '/api/v1/desktops/desk-unmount/stream',
            participants: [],
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );

      // Flush the full apiFetch -> res.json() -> loadDesktop -> bootWhenEnabled chain.
      for (let i = 0; i < 10; i++) {
        await vi.advanceTimersByTimeAsync(0);
      }
      await el.updateComplete;

      expect(wsCtor).not.toHaveBeenCalled();
      expect(vi.getTimerCount()).toBe(0);
    } finally {
      vi.stubGlobal('WebSocket', OrigWS);
      vi.useRealTimers();
    }
  });

  it('does not open a WebSocket or start polling when hub.desktops turns off mid-load', async () => {
    vi.useFakeTimers();
    setFeatureFlag(DESKTOPS_FLAG, true);
    const OrigWS = globalThis.WebSocket;
    const wsCtor = vi.fn();
    vi.stubGlobal('WebSocket', wsCtor);

    let resolveFetch: ((res: Response) => void) | null = null;
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(
      () =>
        new Promise<Response>((resolve) => {
          resolveFetch = resolve;
        })
    );

    try {
      const el = document.createElement('scion-page-desktop-viewer') as ScionPageDesktopViewer;
      el.projectId = 'proj-1';
      el.desktopId = 'desk-flag-off';
      document.body.appendChild(el);
      await vi.advanceTimersByTimeAsync(0);

      expect(fetchSpy).toHaveBeenCalledTimes(1);
      expect(resolveFetch).not.toBeNull();

      // Disable hub.desktops while the initial desktop fetch is in flight.
      setFeatureFlag(DESKTOPS_FLAG, false);

      resolveFetch!(
        new Response(
          JSON.stringify({
            id: 'desk-flag-off',
            project_id: 'proj-1',
            name: 'Flagged Off Desktop',
            status: 'paused',
            control_state: 'paused',
            session_generation: 1,
            control_generation: 1,
            control_paused: true,
            frame_ready: true,
            gray_screen_detected: false,
            viewer_count: 0,
            stream_path: '/api/v1/desktops/desk-flag-off/stream',
            participants: [],
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );

      // Flush the full apiFetch -> res.json() -> loadDesktop -> bootWhenEnabled chain.
      for (let i = 0; i < 10; i++) {
        await vi.advanceTimersByTimeAsync(0);
      }
      await el.updateComplete;

      expect(wsCtor).not.toHaveBeenCalled();
      expect(vi.getTimerCount()).toBe(0);
      expect(el.shadowRoot?.querySelector('scion-page-404')).not.toBeNull();
    } finally {
      vi.stubGlobal('WebSocket', OrigWS);
      vi.useRealTimers();
    }
  });

  it('acknowledges post-Take correlated refresh when incremental unmarked RFB updates arrive during held beforeCanvasPaintHook', async () => {
    setFeatureFlag(DESKTOPS_FLAG, true);
    const OrigWS = globalThis.WebSocket;
    const enc = new TextEncoder();

    const makeRawFrame = (
      x: number,
      y: number,
      w: number,
      h: number,
      markerR: number
    ): Uint8Array => {
      const buf = new Uint8Array(16 + w * h * 4);
      const view = new DataView(buf.buffer);
      buf[0] = 0; // FramebufferUpdate
      view.setUint16(2, 1, false);
      view.setUint16(4, x, false);
      view.setUint16(6, y, false);
      view.setUint16(8, w, false);
      view.setUint16(10, h, false);
      view.setInt32(12, 0, false); // Raw encoding
      for (let i = 16; i < buf.length; i += 4) {
        buf[i] = markerR;
        buf[i + 1] = 0xee;
        buf[i + 2] = 0x11;
        buf[i + 3] = 0x00;
      }
      return buf;
    };

    let activeWs: ControllableWS | null = null;
    class ControllableWS {
      static readonly OPEN = 1;
      readyState = 1;
      binaryType = 'arraybuffer';
      onopen: (() => void) | null = null;
      onmessage: ((ev: MessageEvent) => void) | null = null;
      onerror: (() => void) | null = null;
      onclose: (() => void) | null = null;
      private step = 0;
      constructor() {
        // eslint-disable-next-line @typescript-eslint/no-this-alias
        activeWs = this;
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
      close(): void {
        this.readyState = 3;
      }
      send(): void {
        this.step += 1;
        if (this.step === 1) {
          this.emitBinary(new Uint8Array([1, 1]));
        } else if (this.step === 2) {
          this.emitBinary(new Uint8Array([0, 0, 0, 0]));
        } else if (this.step === 3) {
          const init = new Uint8Array(24);
          const v = new DataView(init.buffer);
          v.setUint16(0, 16, false);
          v.setUint16(2, 12, false);
          this.emitBinary(init);
        }
      }
    }
    vi.stubGlobal('WebSocket', ControllableWS);

    let currentControlGen = 10;
    let currentControlState: 'paused' | 'active' = 'paused';
    const ackPayloads: Array<{ observation_seq: number; control_generation: number }> = [];

    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/control/ack-observation')) {
        const body = JSON.parse(typeof init?.body === 'string' ? init.body : '{}') as {
          observation_seq: number;
          control_generation: number;
        };
        ackPayloads.push(body);
        return Promise.resolve(
          new Response(
            JSON.stringify({
              acknowledged: true,
              is_driving_connection: body.control_generation === 11,
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      if (url.includes('/api/v1/desktops/desk-ack-recovery')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              id: 'desk-ack-recovery',
              project_id: 'proj-1',
              name: 'Ack Recovery Desktop',
              status: currentControlState,
              control_state: currentControlState,
              active_operator_id: currentControlState === 'active' ? 'user-a' : undefined,
              session_generation: 1,
              control_generation: currentControlGen,
              control_paused: currentControlState !== 'active',
              frame_ready: true,
              gray_screen_detected: false,
              viewer_count: 1,
              stream_path: '/api/v1/desktops/desk-ack-recovery/stream',
              participants: [{ principal_id: 'user-a', principal_kind: 'human', role: 'owner' }],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(
        new Response(JSON.stringify({ id: 'proj-1', name: 'Demo' }), { status: 200 })
      );
    });

    try {
      const el = document.createElement('scion-page-desktop-viewer') as ScionPageDesktopViewer;
      el.projectId = 'proj-1';
      el.desktopId = 'desk-ack-recovery';
      el.pageData = {
        path: '/projects/proj-1/desktops/desk-ack-recovery',
        title: 'Desktop',
        user: { id: 'user-a', email: 'a@example.com', name: 'User A' },
      };
      document.body.appendChild(el);

      await vi.waitFor(() => {
        expect(activeWs).not.toBeNull();
      });

      // Baseline correlated refresh (Gen 10, seq 2) paints and acks cleanly.
      activeWs!.emitBinary(makeRawFrame(0, 0, 16, 12, 0x42));
      activeWs!.emitText(
        JSON.stringify({
          type: 'scion.observation_marker',
          allocation_id: 'alloc-1',
          connection_id: 'v-1',
          observation_seq: 2,
          session_generation: 1,
          control_generation: 10,
          width: 16,
          height: 12,
          correlation_token: 'tok-gen10',
        })
      );

      await vi.waitFor(() => {
        expect(ackPayloads).toHaveLength(1);
        expect(
          el.shadowRoot
            ?.querySelector('[data-testid="desktop-canvas"]')
            ?.getAttribute('data-last-painted-seq')
        ).toBe('2');
      });

      // Install beforeCanvasPaintHook with a release barrier.
      let hookEntered = false;
      let releaseHook: (() => void) | null = null;
      el.setBeforeCanvasPaintHook(() => {
        hookEntered = true;
        return new Promise<void>((resolve) => {
          releaseHook = resolve;
        });
      });

      // Simulate Take control -> Gen 11 active, server sends correlated full refresh (seq 3).
      currentControlGen = 11;
      currentControlState = 'active';
      await el.refreshStatus();

      activeWs!.emitBinary(makeRawFrame(0, 0, 16, 12, 0x51));
      activeWs!.emitText(
        JSON.stringify({
          type: 'scion.observation_marker',
          allocation_id: 'alloc-1',
          connection_id: 'v-1',
          observation_seq: 3,
          session_generation: 1,
          control_generation: 11,
          width: 16,
          height: 12,
          correlation_token: 'tok-gen11',
        })
      );

      await vi.waitFor(() => {
        expect(hookEntered).toBe(true);
      });

      // While hook is held: live WayVNC delivers unmarked incremental RFB updates!
      activeWs!.emitBinary(makeRawFrame(2, 2, 4, 4, 0x62));
      activeWs!.emitBinary(makeRawFrame(0, 0, 16, 12, 0x73));
      await new Promise((r) => setTimeout(r, 20));

      // Still held: zero Gen 11 ack sent, lastPaintedSeq still 2, input blocked.
      expect(ackPayloads).toHaveLength(1);
      const canvas = el.shadowRoot?.querySelector('[data-testid="desktop-canvas"]');
      expect(canvas?.getAttribute('data-last-painted-seq')).toBe('2');
      expect(canvas?.getAttribute('data-input-state')).toBe('blocked');

      // Release barrier and clear hook.
      el.setBeforeCanvasPaintHook(null);
      releaseHook!();

      // Must paint correlated refresh, send Gen 11 ack, advance lastPaintedSeq to 3, and enable input!
      await vi.waitFor(() => {
        expect(ackPayloads).toHaveLength(2);
        expect(ackPayloads[1]).toMatchObject({ observation_seq: 3, control_generation: 11 });
        expect(canvas?.getAttribute('data-last-painted-seq')).toBe('3');
        expect(canvas?.getAttribute('data-acked-seq')).toBe('3');
        expect(canvas?.getAttribute('data-input-state')).toBe('enabled');
      });
    } finally {
      vi.stubGlobal('WebSocket', OrigWS);
    }
  });

  it('drops a held correlated marker when superseded by a newer correlated observation_marker', async () => {
    setFeatureFlag(DESKTOPS_FLAG, true);
    const OrigWS = globalThis.WebSocket;
    const enc = new TextEncoder();

    const makeRawFrame = (w: number, h: number, markerR: number): Uint8Array => {
      const buf = new Uint8Array(16 + w * h * 4);
      const view = new DataView(buf.buffer);
      buf[0] = 0;
      view.setUint16(2, 1, false);
      view.setUint16(4, 0, false);
      view.setUint16(6, 0, false);
      view.setUint16(8, w, false);
      view.setUint16(10, h, false);
      view.setInt32(12, 0, false);
      for (let i = 16; i < buf.length; i += 4) {
        buf[i] = markerR;
        buf[i + 1] = 0xee;
        buf[i + 2] = 0x11;
        buf[i + 3] = 0x00;
      }
      return buf;
    };

    let activeWs: ControllableWS | null = null;
    class ControllableWS {
      static readonly OPEN = 1;
      readyState = 1;
      binaryType = 'arraybuffer';
      onopen: (() => void) | null = null;
      onmessage: ((ev: MessageEvent) => void) | null = null;
      onerror: (() => void) | null = null;
      onclose: (() => void) | null = null;
      private step = 0;
      constructor() {
        // eslint-disable-next-line @typescript-eslint/no-this-alias
        activeWs = this;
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
      close(): void {
        this.readyState = 3;
      }
      send(): void {
        this.step += 1;
        if (this.step === 1) {
          this.emitBinary(new Uint8Array([1, 1]));
        } else if (this.step === 2) {
          this.emitBinary(new Uint8Array([0, 0, 0, 0]));
        } else if (this.step === 3) {
          const init = new Uint8Array(24);
          const v = new DataView(init.buffer);
          v.setUint16(0, 16, false);
          v.setUint16(2, 12, false);
          this.emitBinary(init);
        }
      }
    }
    vi.stubGlobal('WebSocket', ControllableWS);

    const ackSeqs: number[] = [];
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/control/ack-observation')) {
        const body = JSON.parse(typeof init?.body === 'string' ? init.body : '{}') as {
          observation_seq: number;
        };
        ackSeqs.push(body.observation_seq);
        return Promise.resolve(
          new Response(JSON.stringify({ acknowledged: true, is_driving_connection: true }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (url.includes('/api/v1/desktops/desk-supersede')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              id: 'desk-supersede',
              project_id: 'proj-1',
              name: 'Supersede Desktop',
              status: 'active',
              control_state: 'active',
              active_operator_id: 'user-a',
              session_generation: 1,
              control_generation: 12,
              control_paused: false,
              frame_ready: true,
              gray_screen_detected: false,
              viewer_count: 1,
              stream_path: '/api/v1/desktops/desk-supersede/stream',
              participants: [{ principal_id: 'user-a', principal_kind: 'human', role: 'owner' }],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(
        new Response(JSON.stringify({ id: 'proj-1', name: 'Demo' }), { status: 200 })
      );
    });

    try {
      const el = document.createElement('scion-page-desktop-viewer') as ScionPageDesktopViewer;
      el.projectId = 'proj-1';
      el.desktopId = 'desk-supersede';
      el.pageData = {
        path: '/projects/proj-1/desktops/desk-supersede',
        title: 'Desktop',
        user: { id: 'user-a', email: 'a@example.com', name: 'User A' },
      };
      document.body.appendChild(el);

      await vi.waitFor(() => {
        expect(activeWs).not.toBeNull();
      });

      const resolvers = new Map<number, () => void>();
      el.setBeforeCanvasPaintHook((marker) => {
        return new Promise<void>((resolve) => {
          resolvers.set(marker.observation_seq, resolve);
        });
      });

      // Emit seq 1 (held), then supersede with seq 2 (held).
      activeWs!.emitBinary(makeRawFrame(16, 12, 0x31));
      activeWs!.emitText(
        JSON.stringify({
          type: 'scion.observation_marker',
          allocation_id: 'alloc-1',
          connection_id: 'v-1',
          observation_seq: 1,
          session_generation: 1,
          control_generation: 11,
          width: 16,
          height: 12,
          correlation_token: 'tok-1',
        })
      );
      await vi.waitFor(() => expect(resolvers.has(1)).toBe(true));

      activeWs!.emitBinary(makeRawFrame(16, 12, 0x32));
      activeWs!.emitText(
        JSON.stringify({
          type: 'scion.observation_marker',
          allocation_id: 'alloc-1',
          connection_id: 'v-1',
          observation_seq: 2,
          session_generation: 1,
          control_generation: 12,
          width: 16,
          height: 12,
          correlation_token: 'tok-2',
        })
      );
      await vi.waitFor(() => expect(resolvers.has(2)).toBe(true));

      // Release superseded seq 1 first -> must NOT send ack for seq 1!
      resolvers.get(1)!();
      await new Promise((r) => setTimeout(r, 20));
      expect(ackSeqs).toEqual([]);

      // Release current seq 2 -> acks seq 2 only.
      el.setBeforeCanvasPaintHook(null);
      resolvers.get(2)!();
      await vi.waitFor(() => {
        expect(ackSeqs).toEqual([2]);
      });
    } finally {
      vi.stubGlobal('WebSocket', OrigWS);
    }
  });

  it('tracks physical keys by code for Shift+a release order, suppresses event.repeat, and preserves keyup during awaitingObservationAck', async () => {
    setFeatureFlag(DESKTOPS_FLAG, true);
    const OrigWS = globalThis.WebSocket;
    const enc = new TextEncoder();

    const makeRawFrame = (w: number, h: number, markerR: number): Uint8Array => {
      const buf = new Uint8Array(16 + w * h * 4);
      const view = new DataView(buf.buffer);
      buf[0] = 0;
      view.setUint16(2, 1, false);
      view.setUint16(4, 0, false);
      view.setUint16(6, 0, false);
      view.setUint16(8, w, false);
      view.setUint16(10, h, false);
      view.setInt32(12, 0, false);
      for (let i = 16; i < buf.length; i += 4) {
        buf[i] = markerR;
        buf[i + 1] = 0xee;
        buf[i + 2] = 0x11;
        buf[i + 3] = 0x00;
      }
      return buf;
    };

    const sentKeyEvents: Array<{ down: boolean; keysym: number }> = [];
    let activeWs: KeyTestWS | null = null;
    class KeyTestWS {
      static readonly OPEN = 1;
      readyState = 1;
      binaryType = 'arraybuffer';
      onopen: (() => void) | null = null;
      onmessage: ((ev: MessageEvent) => void) | null = null;
      onerror: (() => void) | null = null;
      onclose: (() => void) | null = null;
      private step = 0;
      constructor() {
        // eslint-disable-next-line @typescript-eslint/no-this-alias
        activeWs = this;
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
      close(): void {
        this.readyState = 3;
      }
      send(data: Uint8Array): void {
        if (data instanceof Uint8Array && data.length === 8 && data[0] === 4) {
          const v = new DataView(data.buffer, data.byteOffset, data.byteLength);
          sentKeyEvents.push({ down: data[1] === 1, keysym: v.getUint32(4, false) });
          return;
        }
        this.step += 1;
        if (this.step === 1) {
          this.emitBinary(new Uint8Array([1, 1]));
        } else if (this.step === 2) {
          this.emitBinary(new Uint8Array([0, 0, 0, 0]));
        } else if (this.step === 3) {
          const init = new Uint8Array(24);
          const v = new DataView(init.buffer);
          v.setUint16(0, 16, false);
          v.setUint16(2, 12, false);
          this.emitBinary(init);
        }
      }
    }
    vi.stubGlobal('WebSocket', KeyTestWS);

    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/control/ack-observation')) {
        return Promise.resolve(
          new Response(JSON.stringify({ acknowledged: true, is_driving_connection: true }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (url.includes('/api/v1/desktops/desk-keys')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              id: 'desk-keys',
              project_id: 'proj-1',
              name: 'Key State Desktop',
              status: 'active',
              control_state: 'active',
              active_operator_id: 'user-a',
              session_generation: 1,
              control_generation: 5,
              control_paused: false,
              frame_ready: true,
              gray_screen_detected: false,
              viewer_count: 1,
              stream_path: '/api/v1/desktops/desk-keys/stream',
              participants: [{ principal_id: 'user-a', principal_kind: 'human', role: 'owner' }],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(
        new Response(JSON.stringify({ id: 'proj-1', name: 'Demo' }), { status: 200 })
      );
    });

    try {
      const el = document.createElement('scion-page-desktop-viewer') as ScionPageDesktopViewer;
      el.projectId = 'proj-1';
      el.desktopId = 'desk-keys';
      el.pageData = {
        path: '/projects/proj-1/desktops/desk-keys',
        title: 'Desktop',
        user: { id: 'user-a', email: 'a@example.com', name: 'User A' },
      };
      document.body.appendChild(el);

      await vi.waitFor(() => expect(activeWs).not.toBeNull());
      activeWs!.emitBinary(makeRawFrame(16, 12, 0x42));
      activeWs!.emitText(
        JSON.stringify({
          type: 'scion.observation_marker',
          allocation_id: 'alloc-1',
          connection_id: 'v-1',
          observation_seq: 1,
          session_generation: 1,
          control_generation: 5,
          width: 16,
          height: 12,
          correlation_token: 'tok-1',
        })
      );

      const canvas = el.shadowRoot?.querySelector(
        '[data-testid="desktop-canvas"]'
      ) as HTMLCanvasElement;
      await vi.waitFor(() => {
        expect(canvas?.getAttribute('data-input-state')).toBe('enabled');
      });

      // 1. Shift + A -> release Shift -> release a (key='a', code='KeyA'):
      // MUST release original keysym 0x41 ('A'), not 0x61 ('a').
      canvas.dispatchEvent(
        new KeyboardEvent('keydown', { key: 'Shift', code: 'ShiftLeft', cancelable: true })
      );
      canvas.dispatchEvent(
        new KeyboardEvent('keydown', { key: 'A', code: 'KeyA', cancelable: true })
      );
      canvas.dispatchEvent(
        new KeyboardEvent('keyup', { key: 'Shift', code: 'ShiftLeft', cancelable: true })
      );
      canvas.dispatchEvent(
        new KeyboardEvent('keyup', { key: 'a', code: 'KeyA', cancelable: true })
      );

      expect(sentKeyEvents).toEqual([
        { down: true, keysym: 0xffe1 },
        { down: true, keysym: 0x41 },
        { down: false, keysym: 0xffe1 },
        { down: false, keysym: 0x41 },
      ]);

      // 2. event.repeat === true is suppressed while deliberate hold keydown->keyup succeeds.
      sentKeyEvents.length = 0;
      canvas.dispatchEvent(
        new KeyboardEvent('keydown', { key: 'x', code: 'KeyX', repeat: false, cancelable: true })
      );
      canvas.dispatchEvent(
        new KeyboardEvent('keydown', { key: 'x', code: 'KeyX', repeat: true, cancelable: true })
      );
      canvas.dispatchEvent(
        new KeyboardEvent('keydown', { key: 'x', code: 'KeyX', repeat: true, cancelable: true })
      );
      canvas.dispatchEvent(
        new KeyboardEvent('keyup', { key: 'x', code: 'KeyX', cancelable: true })
      );
      expect(sentKeyEvents).toEqual([
        { down: true, keysym: 0x78 },
        { down: false, keysym: 0x78 },
      ]);

      // 3. keyup while awaitingObservationAck momentarily toggles true on the SAME generation
      // MUST still send keyup for an already-pressed key.
      sentKeyEvents.length = 0;
      let releaseHook: (() => void) | null = null;
      el.setBeforeCanvasPaintHook(
        () =>
          new Promise<void>((resolve) => {
            releaseHook = resolve;
          })
      );
      canvas.dispatchEvent(
        new KeyboardEvent('keydown', { key: 'k', code: 'KeyK', cancelable: true })
      );
      activeWs!.emitBinary(makeRawFrame(16, 12, 0x43));
      activeWs!.emitText(
        JSON.stringify({
          type: 'scion.observation_marker',
          allocation_id: 'alloc-1',
          connection_id: 'v-1',
          observation_seq: 2,
          session_generation: 1,
          control_generation: 5,
          width: 16,
          height: 12,
          correlation_token: 'tok-2',
        })
      );
      await vi.waitFor(() => expect(releaseHook).not.toBeNull());
      canvas.dispatchEvent(
        new KeyboardEvent('keyup', { key: 'k', code: 'KeyK', cancelable: true })
      );
      expect(sentKeyEvents).toEqual([
        { down: true, keysym: 0x6b },
        { down: false, keysym: 0x6b },
      ]);
      el.setBeforeCanvasPaintHook(null);
      releaseHook!();
    } finally {
      vi.stubGlobal('WebSocket', OrigWS);
    }
  });

  it('releases held keys on blur, document.hidden, and lost readiness, and never sends stale releases across a new control_generation', async () => {
    setFeatureFlag(DESKTOPS_FLAG, true);
    const OrigWS = globalThis.WebSocket;
    const enc = new TextEncoder();

    const makeRawFrame = (w: number, h: number, markerR: number): Uint8Array => {
      const buf = new Uint8Array(16 + w * h * 4);
      const view = new DataView(buf.buffer);
      buf[0] = 0;
      view.setUint16(2, 1, false);
      view.setUint16(4, 0, false);
      view.setUint16(6, 0, false);
      view.setUint16(8, w, false);
      view.setUint16(10, h, false);
      view.setInt32(12, 0, false);
      for (let i = 16; i < buf.length; i += 4) {
        buf[i] = markerR;
        buf[i + 1] = 0xee;
        buf[i + 2] = 0x11;
        buf[i + 3] = 0x00;
      }
      return buf;
    };

    const sentKeyEvents: Array<{ down: boolean; keysym: number }> = [];
    let activeWs: ReleaseTestWS | null = null;
    class ReleaseTestWS {
      static readonly OPEN = 1;
      readyState = 1;
      binaryType = 'arraybuffer';
      onopen: (() => void) | null = null;
      onmessage: ((ev: MessageEvent) => void) | null = null;
      onerror: (() => void) | null = null;
      onclose: (() => void) | null = null;
      private step = 0;
      constructor() {
        // eslint-disable-next-line @typescript-eslint/no-this-alias
        activeWs = this;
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
      close(): void {
        this.readyState = 3;
      }
      send(data: Uint8Array): void {
        if (data instanceof Uint8Array && data.length === 8 && data[0] === 4) {
          const v = new DataView(data.buffer, data.byteOffset, data.byteLength);
          sentKeyEvents.push({ down: data[1] === 1, keysym: v.getUint32(4, false) });
          return;
        }
        this.step += 1;
        if (this.step === 1) {
          this.emitBinary(new Uint8Array([1, 1]));
        } else if (this.step === 2) {
          this.emitBinary(new Uint8Array([0, 0, 0, 0]));
        } else if (this.step === 3) {
          const init = new Uint8Array(24);
          const v = new DataView(init.buffer);
          v.setUint16(0, 16, false);
          v.setUint16(2, 12, false);
          this.emitBinary(init);
        }
      }
    }
    vi.stubGlobal('WebSocket', ReleaseTestWS);

    let controlGen = 7;
    let frameReady = true;
    let controlPaused = false;
    let controlState: 'active' | 'paused' = 'active';

    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/control/ack-observation')) {
        return Promise.resolve(
          new Response(JSON.stringify({ acknowledged: true, is_driving_connection: true }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (url.includes('/api/v1/desktops/desk-release')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              id: 'desk-release',
              project_id: 'proj-1',
              name: 'Release Desktop',
              status: controlState,
              control_state: controlState,
              active_operator_id: controlState === 'active' ? 'user-a' : undefined,
              session_generation: 1,
              control_generation: controlGen,
              control_paused: controlPaused,
              frame_ready: frameReady,
              gray_screen_detected: false,
              viewer_count: 1,
              stream_path: '/api/v1/desktops/desk-release/stream',
              participants: [{ principal_id: 'user-a', principal_kind: 'human', role: 'owner' }],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(
        new Response(JSON.stringify({ id: 'proj-1', name: 'Demo' }), { status: 200 })
      );
    });

    const origHiddenDesc = Object.getOwnPropertyDescriptor(Document.prototype, 'hidden');
    let hiddenValue = false;
    Object.defineProperty(document, 'hidden', {
      configurable: true,
      get: () => hiddenValue,
    });

    try {
      const el = document.createElement('scion-page-desktop-viewer') as ScionPageDesktopViewer;
      el.projectId = 'proj-1';
      el.desktopId = 'desk-release';
      el.pageData = {
        path: '/projects/proj-1/desktops/desk-release',
        title: 'Desktop',
        user: { id: 'user-a', email: 'a@example.com', name: 'User A' },
      };
      document.body.appendChild(el);

      await vi.waitFor(() => expect(activeWs).not.toBeNull());
      activeWs!.emitBinary(makeRawFrame(16, 12, 0x42));
      activeWs!.emitText(
        JSON.stringify({
          type: 'scion.observation_marker',
          allocation_id: 'alloc-1',
          connection_id: 'v-1',
          observation_seq: 1,
          session_generation: 1,
          control_generation: 7,
          width: 16,
          height: 12,
          correlation_token: 'tok-7',
        })
      );

      const canvas = el.shadowRoot?.querySelector(
        '[data-testid="desktop-canvas"]'
      ) as HTMLCanvasElement;
      await vi.waitFor(() => expect(canvas?.getAttribute('data-input-state')).toBe('enabled'));

      // 1. Canvas blur releases held keys.
      canvas.dispatchEvent(
        new KeyboardEvent('keydown', { key: 'Shift', code: 'ShiftLeft', cancelable: true })
      );
      canvas.dispatchEvent(
        new KeyboardEvent('keydown', { key: 'B', code: 'KeyB', cancelable: true })
      );
      canvas.dispatchEvent(new FocusEvent('blur'));
      expect(sentKeyEvents).toEqual([
        { down: true, keysym: 0xffe1 },
        { down: true, keysym: 0x42 },
        { down: false, keysym: 0xffe1 },
        { down: false, keysym: 0x42 },
      ]);

      // 2. document.hidden visibilitychange releases held keys.
      sentKeyEvents.length = 0;
      canvas.dispatchEvent(
        new KeyboardEvent('keydown', { key: 'm', code: 'KeyM', cancelable: true })
      );
      hiddenValue = true;
      document.dispatchEvent(new Event('visibilitychange'));
      hiddenValue = false;
      expect(sentKeyEvents).toEqual([
        { down: true, keysym: 0x6d },
        { down: false, keysym: 0x6d },
      ]);

      // 3. Lost readiness on same generation (frame_ready -> false) releases held keys.
      sentKeyEvents.length = 0;
      canvas.dispatchEvent(
        new KeyboardEvent('keydown', { key: 'p', code: 'KeyP', cancelable: true })
      );
      frameReady = false;
      await el.refreshStatus();
      expect(sentKeyEvents).toEqual([
        { down: true, keysym: 0x70 },
        { down: false, keysym: 0x70 },
      ]);

      // Recover readiness on Gen 7.
      frameReady = true;
      await el.refreshStatus();
      // The surface was cleared when capture went unready, so input stays
      // blocked until a fresh full frame is painted and acknowledged.
      expect(canvas?.getAttribute('data-input-state')).toBe('blocked');
      activeWs!.emitBinary(makeRawFrame(16, 12, 0x43));
      activeWs!.emitText(
        JSON.stringify({
          type: 'scion.observation_marker',
          allocation_id: 'alloc-1',
          connection_id: 'v-1',
          observation_seq: 2,
          session_generation: 1,
          control_generation: 7,
          width: 16,
          height: 12,
          correlation_token: 'tok-7b',
        })
      );
      await vi.waitFor(() => expect(canvas?.getAttribute('data-input-state')).toBe('enabled'));

      // 4. Generation advance (7 -> 8) clears local pressedKeys WITHOUT sending stale cross-gen keyup!
      sentKeyEvents.length = 0;
      canvas.dispatchEvent(
        new KeyboardEvent('keydown', { key: 'q', code: 'KeyQ', cancelable: true })
      );
      expect(sentKeyEvents).toEqual([{ down: true, keysym: 0x71 }]);
      controlGen = 8;
      controlPaused = true;
      controlState = 'paused';
      await el.refreshStatus();
      // Subsequent blur or keyup must NOT send a stale release across Gen 8.
      canvas.dispatchEvent(new FocusEvent('blur'));
      canvas.dispatchEvent(
        new KeyboardEvent('keyup', { key: 'q', code: 'KeyQ', cancelable: true })
      );
      expect(sentKeyEvents).toEqual([{ down: true, keysym: 0x71 }]);
    } finally {
      if (origHiddenDesc) {
        Object.defineProperty(document, 'hidden', origHiddenDesc);
      } else {
        delete (document as unknown as { hidden?: boolean }).hidden;
      }
      vi.stubGlobal('WebSocket', OrigWS);
    }
  });

  it('coalesces unmarked full frames into a single rAF paint pass without per-frame Lit re-renders and never acks skipped paints', async () => {
    setFeatureFlag(DESKTOPS_FLAG, true);
    const OrigWS = globalThis.WebSocket;
    const OrigRAF = globalThis.requestAnimationFrame;
    const OrigCancelRAF = globalThis.cancelAnimationFrame;
    const enc = new TextEncoder();

    const makeRawFrame = (w: number, h: number, markerR: number): Uint8Array => {
      const buf = new Uint8Array(16 + w * h * 4);
      const view = new DataView(buf.buffer);
      buf[0] = 0;
      view.setUint16(2, 1, false);
      view.setUint16(4, 0, false);
      view.setUint16(6, 0, false);
      view.setUint16(8, w, false);
      view.setUint16(10, h, false);
      view.setInt32(12, 0, false);
      for (let i = 16; i < buf.length; i += 4) {
        buf[i] = markerR;
        buf[i + 1] = 0xee;
        buf[i + 2] = 0x11;
        buf[i + 3] = 0x00;
      }
      return buf;
    };

    const rafQueue = new Map<number, FrameRequestCallback>();
    let nextRafId = 1;
    vi.stubGlobal('requestAnimationFrame', (cb: FrameRequestCallback): number => {
      const id = nextRafId++;
      rafQueue.set(id, cb);
      return id;
    });
    vi.stubGlobal('cancelAnimationFrame', (id: number): void => {
      rafQueue.delete(id);
    });

    let activeWs: CoalesceWS | null = null;
    class CoalesceWS {
      static readonly OPEN = 1;
      readyState = 1;
      binaryType = 'arraybuffer';
      onopen: (() => void) | null = null;
      onmessage: ((ev: MessageEvent) => void) | null = null;
      onerror: (() => void) | null = null;
      onclose: (() => void) | null = null;
      private step = 0;
      constructor() {
        // eslint-disable-next-line @typescript-eslint/no-this-alias
        activeWs = this;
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
      close(): void {
        this.readyState = 3;
      }
      send(): void {
        this.step += 1;
        if (this.step === 1) {
          this.emitBinary(new Uint8Array([1, 1]));
        } else if (this.step === 2) {
          this.emitBinary(new Uint8Array([0, 0, 0, 0]));
        } else if (this.step === 3) {
          const init = new Uint8Array(24);
          const v = new DataView(init.buffer);
          v.setUint16(0, 16, false);
          v.setUint16(2, 12, false);
          this.emitBinary(init);
        }
      }
    }
    vi.stubGlobal('WebSocket', CoalesceWS);

    const ackSeqs: number[] = [];
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/control/ack-observation')) {
        const body = JSON.parse(typeof init?.body === 'string' ? init.body : '{}') as {
          observation_seq: number;
        };
        ackSeqs.push(body.observation_seq);
        return Promise.resolve(
          new Response(JSON.stringify({ acknowledged: true, is_driving_connection: true }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (url.includes('/api/v1/desktops/desk-coalesce')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              id: 'desk-coalesce',
              project_id: 'proj-1',
              name: 'Coalesce Desktop',
              status: 'active',
              control_state: 'active',
              active_operator_id: 'user-a',
              session_generation: 1,
              control_generation: 3,
              control_paused: false,
              frame_ready: true,
              gray_screen_detected: false,
              viewer_count: 1,
              stream_path: '/api/v1/desktops/desk-coalesce/stream',
              participants: [{ principal_id: 'user-a', principal_kind: 'human', role: 'owner' }],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(
        new Response(JSON.stringify({ id: 'proj-1', name: 'Demo' }), { status: 200 })
      );
    });

    try {
      const el = document.createElement('scion-page-desktop-viewer') as ScionPageDesktopViewer;
      el.projectId = 'proj-1';
      el.desktopId = 'desk-coalesce';
      el.pageData = {
        path: '/projects/proj-1/desktops/desk-coalesce',
        title: 'Desktop',
        user: { id: 'user-a', email: 'a@example.com', name: 'User A' },
      };
      document.body.appendChild(el);

      await vi.waitFor(() => expect(activeWs).not.toBeNull());
      await el.updateComplete;

      const canvas = el.shadowRoot?.querySelector(
        '[data-testid="desktop-canvas"]'
      ) as HTMLCanvasElement;
      const paintedMarkerBytes: number[] = [];
      vi.spyOn(canvas, 'getContext').mockReturnValue({
        createImageData: (w: number, h: number) => ({
          width: w,
          height: h,
          data: new Uint8ClampedArray(w * h * 4),
        }),
        clearRect: () => undefined,
        putImageData: (img: ImageData) => {
          paintedMarkerBytes.push(img.data[0]);
        },
      } as unknown as CanvasRenderingContext2D);

      const renderSpy = vi.spyOn(el, 'render');

      // Send 5 back-to-back unmarked full frames before rAF fires -> must coalesce to 1 paint!
      activeWs!.emitBinary(makeRawFrame(16, 12, 0x11));
      activeWs!.emitBinary(makeRawFrame(16, 12, 0x22));
      activeWs!.emitBinary(makeRawFrame(16, 12, 0x33));
      activeWs!.emitBinary(makeRawFrame(16, 12, 0x44));
      activeWs!.emitBinary(makeRawFrame(16, 12, 0x55));

      expect(rafQueue.size).toBe(1);
      expect(paintedMarkerBytes).toEqual([]);

      // Flush the single rAF -> only latest frame (0x55) paints, zero Lit re-renders, zero acks!
      const cbs = Array.from(rafQueue.values());
      rafQueue.clear();
      for (const cb of cbs) cb(16);

      expect(paintedMarkerBytes).toEqual([0x55]);
      expect(renderSpy).not.toHaveBeenCalled();
      expect(ackSeqs).toEqual([]);
      expect(
        el.shadowRoot?.querySelector('[data-testid="desktop-frame-counter"]')?.textContent
      ).toContain('Frames painted: 1');

      // Now send a correlated refresh -> paints the exact correlated frame (0x77) before acking!
      activeWs!.emitBinary(makeRawFrame(16, 12, 0x77));
      activeWs!.emitText(
        JSON.stringify({
          type: 'scion.observation_marker',
          allocation_id: 'alloc-1',
          connection_id: 'v-1',
          observation_seq: 1,
          session_generation: 1,
          control_generation: 3,
          width: 16,
          height: 12,
          correlation_token: 'tok-3',
        })
      );
      await vi.waitFor(() => {
        expect(ackSeqs).toEqual([1]);
      });
      expect(paintedMarkerBytes).toEqual([0x55, 0x77]);
      expect(canvas.getAttribute('data-last-painted-seq')).toBe('1');
    } finally {
      vi.stubGlobal('WebSocket', OrigWS);
      vi.stubGlobal('requestAnimationFrame', OrigRAF);
      vi.stubGlobal('cancelAnimationFrame', OrigCancelRAF);
    }
  });
});

describe('scion-page-desktop-viewer Delete visibility', () => {
  beforeAll(async () => {
    await import('./desktop-viewer.js');
  });

  beforeEach(() => {
    vi.restoreAllMocks();
    clearAdminStatus();
    setFeatureFlag(DESKTOPS_FLAG, true);
    class IdleWS {
      static readonly OPEN = 1;
      readyState = 0;
      binaryType = 'arraybuffer';
      close(): void {
        this.readyState = 3;
      }
      send(): void {}
    }
    vi.stubGlobal('WebSocket', IdleWS);
  });

  afterEach(() => {
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
    clearAdminStatus();
    setFeatureFlag(DESKTOPS_FLAG, false);
  });

  async function mount(
    userId: string | null,
    opts: { isAdmin?: boolean; adminStatusFails?: boolean } = {}
  ): Promise<ScionPageDesktopViewer> {
    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/auth/admin-status')) {
        if (opts.adminStatusFails) return Promise.resolve(new Response('{}', { status: 500 }));
        return Promise.resolve(
          new Response(
            JSON.stringify({
              isAdmin: opts.isAdmin === true,
              isSuperAdmin: false,
              permissions: [],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      if (url.includes('/api/v1/desktops/desk-1')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              id: 'desk-1',
              project_id: 'proj-1',
              name: 'Shared Desktop',
              status: 'paused',
              control_state: 'paused',
              session_generation: 1,
              control_generation: 1,
              control_paused: true,
              frame_ready: false,
              gray_screen_detected: false,
              viewer_count: 1,
              stream_path: '/api/v1/desktops/desk-1/stream',
              participants: [
                { principal_id: 'owner-1', principal_kind: 'human', role: 'owner' },
                { principal_id: 'op-1', principal_kind: 'human', role: 'operator' },
                { principal_id: 'viewer-1', principal_kind: 'human', role: 'viewer' },
              ],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(
        new Response(JSON.stringify({ id: 'proj-1', name: 'Demo' }), { status: 200 })
      );
    });
    const el = document.createElement('scion-page-desktop-viewer') as ScionPageDesktopViewer;
    el.projectId = 'proj-1';
    el.desktopId = 'desk-1';
    el.pageData = {
      path: '/projects/proj-1/desktops/desk-1',
      title: 'Desktop',
      ...(userId ? { user: { id: userId, email: 'u@example.com', name: 'U' } } : {}),
    };
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="desktop-participant-row"]')
      ).not.toBeNull();
    });
    // Let the admin-status lookup settle.
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;
    return el;
  }

  const deleteBtn = (el: ScionPageDesktopViewer): Element | null | undefined =>
    el.shadowRoot?.querySelector('[data-testid="desktop-delete-btn"]');

  it('shows Delete to the desktop owner', async () => {
    expect(deleteBtn(await mount('owner-1'))).not.toBeNull();
  });

  it('shows Delete to a hub admin who is only a viewer participant', async () => {
    expect(deleteBtn(await mount('viewer-1', { isAdmin: true }))).not.toBeNull();
  });

  it('hides Delete from an ordinary viewer', async () => {
    expect(deleteBtn(await mount('viewer-1'))).toBeNull();
  });

  it('hides Delete from an operator', async () => {
    expect(deleteBtn(await mount('op-1'))).toBeNull();
  });

  it('hides Delete when the user is unknown or admin status cannot be loaded', async () => {
    expect(deleteBtn(await mount(null))).toBeNull();
    document.body.innerHTML = '';
    clearAdminStatus();
    expect(deleteBtn(await mount('viewer-1', { adminStatusFails: true }))).toBeNull();
  });
});

describe('scion-page-desktop-viewer Slice 3A states, display names, Manage access, and full screen', () => {
  const OWNER_UUID = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
  const VIEWER_UUID = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb';

  let OrigWS: typeof WebSocket;

  beforeAll(async () => {
    await import('./desktop-viewer.js');
  });

  beforeEach(() => {
    OrigWS = globalThis.WebSocket;
    vi.restoreAllMocks();
    clearAdminStatus();
    setFeatureFlag(DESKTOPS_FLAG, true);
  });

  afterEach(() => {
    document.body.innerHTML = '';
    setFeatureFlag(DESKTOPS_FLAG, false);
    vi.stubGlobal('WebSocket', OrigWS);
  });

  function installMockWS() {
    const enc = new TextEncoder();
    const sent: Array<Uint8Array | string> = [];
    const sockets: MockWS[] = [];
    class MockWS {
      static readonly OPEN = 1;
      readyState = 1;
      binaryType = 'arraybuffer';
      onopen: (() => void) | null = null;
      onmessage: ((ev: MessageEvent) => void) | null = null;
      onerror: (() => void) | null = null;
      onclose: (() => void) | null = null;
      private step = 0;
      constructor() {
        sockets.push(this);
        queueMicrotask(() => {
          this.onopen?.();
          this.emitBytes(enc.encode('RFB 003.008\n'));
        });
      }
      emitBytes(bytes: Uint8Array): void {
        const ab = bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength);
        this.onmessage?.(new MessageEvent('message', { data: ab }));
      }
      emitText(text: string): void {
        this.onmessage?.(new MessageEvent('message', { data: text }));
      }
      close(): void {
        this.readyState = 3;
      }
      send(data: Uint8Array | string): void {
        sent.push(data);
        this.step += 1;
        if (this.step === 1) {
          this.emitBytes(new Uint8Array([1, 1]));
        } else if (this.step === 2) {
          this.emitBytes(new Uint8Array([0, 0, 0, 0]));
        } else if (this.step === 3) {
          const init = new Uint8Array(24);
          const v = new DataView(init.buffer);
          v.setUint16(0, 16, false);
          v.setUint16(2, 12, false);
          this.emitBytes(init);
          this.emitText(
            JSON.stringify({
              type: 'scion.observation_marker',
              allocation_id: 'alloc-1',
              connection_id: `conn-${sockets.length}`,
              observation_seq: 0,
              session_generation: 1,
              control_generation: 1,
              width: 16,
              height: 12,
              correlation_token: `tok-init-${sockets.length}`,
            })
          );
        }
      }
    }
    vi.stubGlobal('WebSocket', MockWS);
    return { sockets, sent };
  }

  function fullFramePacket(w: number, h: number): Uint8Array {
    const out = new Uint8Array(4 + 12 + w * h * 4);
    const v = new DataView(out.buffer);
    v.setUint16(2, 1, false);
    v.setUint16(8, w, false);
    v.setUint16(10, h, false);
    for (let i = 16; i < out.length; i += 4) {
      out[i] = 0x42;
      out[i + 1] = 0xaa;
      out[i + 2] = 0x11;
      out[i + 3] = 0;
    }
    return out;
  }

  it('separates Connected/Disconnected from Observing/Operating, toggles inset outline, and supports Release Control, Disconnect, and Reconnect', async () => {
    const { sockets } = installMockWS();
    let controlState: 'active' | 'paused' = 'active';
    let controlPaused = false;
    let activeOpId: string | undefined = OWNER_UUID;
    let pauseCalls = 0;

    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/api/v1/auth/admin-status')) {
        return Promise.resolve(
          new Response(JSON.stringify({ isAdmin: false }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (url.endsWith('/control/ack-observation')) {
        return Promise.resolve(
          new Response(JSON.stringify({ is_driving_connection: !controlPaused }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (url.endsWith('/control/pause') && init?.method === 'POST') {
        pauseCalls += 1;
        controlState = 'paused';
        controlPaused = true;
        activeOpId = undefined;
      }
      if (url.includes('/api/v1/desktops/desk-3a')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              id: 'desk-3a',
              project_id: 'proj-1',
              name: 'Slice 3A Desktop',
              status: controlState,
              control_state: controlState,
              session_generation: 1,
              control_generation: 2,
              active_operator_id: activeOpId,
              active_operator_kind: activeOpId ? 'human' : undefined,
              active_operator_display_name: activeOpId ? 'Alice Owner' : undefined,
              control_paused: controlPaused,
              frame_ready: true,
              gray_screen_detected: false,
              watch_only: false,
              viewer_count: 1,
              stream_path: '/api/v1/desktops/desk-3a/stream',
              participants: [
                {
                  principal_id: OWNER_UUID,
                  principal_kind: 'human',
                  display_name: 'Alice Owner',
                  role: 'owner',
                },
                {
                  principal_id: VIEWER_UUID,
                  principal_kind: 'human',
                  role: 'viewer',
                },
              ],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });

    const el = document.createElement('scion-page-desktop-viewer') as ScionPageDesktopViewer;
    el.projectId = 'proj-1';
    el.desktopId = 'desk-3a';
    el.pageData = {
      path: '/projects/proj-1/desktops/desk-3a',
      title: 'Desktop',
      user: { id: OWNER_UUID, email: 'alice@example.com', name: 'Alice Owner' },
    };
    document.body.appendChild(el);
    await vi.waitFor(() => expect(sockets.length).toBe(1));
    await vi.waitFor(() => expect(el.getConnectionId()).toBe('conn-1'));

    // Before ack: Connected + Observing, NO operating inset outline.
    expect(
      el.shadowRoot?.querySelector('[data-testid="desktop-connection-state"]')?.textContent?.trim()
    ).toBe('Connected');
    expect(
      el.shadowRoot?.querySelector('[data-testid="desktop-tab-status"]')?.textContent?.trim()
    ).toBe('Observing');
    expect(
      el.shadowRoot
        ?.querySelector('[data-testid="desktop-canvas-shell"]')
        ?.getAttribute('data-operating')
    ).toBe('false');

    // Zero raw UUIDs rendered in visible text!
    expect(el.shadowRoot?.textContent).not.toContain(OWNER_UUID);
    expect(el.shadowRoot?.textContent).not.toContain(VIEWER_UUID);
    expect(el.shadowRoot?.textContent).toContain('Alice Owner');

    // Manage access sits beside Participants (NOT inside desktop-toolbar).
    expect(
      el.shadowRoot?.querySelector(
        '[data-testid="desktop-participants"] [data-testid="desktop-manage-access-btn"]'
      )
    ).not.toBeNull();
    expect(
      el.shadowRoot?.querySelector(
        '[data-testid="desktop-toolbar"] [data-testid="desktop-manage-access-btn"]'
      )
    ).toBeNull();

    // Paint & ack -> Operating + high-contrast inset outline.
    sockets[0].emitBytes(fullFramePacket(16, 12));
    sockets[0].emitText(
      JSON.stringify({
        type: 'scion.observation_marker',
        allocation_id: 'alloc-1',
        connection_id: 'conn-1',
        observation_seq: 1,
        session_generation: 1,
        control_generation: 2,
        width: 16,
        height: 12,
        correlation_token: 'tok-1',
      })
    );
    await vi.waitFor(() =>
      expect(
        el.shadowRoot?.querySelector('[data-testid="desktop-tab-status"]')?.textContent?.trim()
      ).toBe('Operating')
    );
    expect(
      el.shadowRoot
        ?.querySelector('[data-testid="desktop-canvas-shell"]')
        ?.getAttribute('data-operating')
    ).toBe('true');

    // Release Control pauses input and keeps the viewer Connected as Observing.
    (
      el.shadowRoot?.querySelector('[data-testid="desktop-pause-control-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => expect(pauseCalls).toBe(1));
    await vi.waitFor(() =>
      expect(
        el.shadowRoot?.querySelector('[data-testid="desktop-tab-status"]')?.textContent?.trim()
      ).toBe('Observing')
    );
    expect(
      el.shadowRoot?.querySelector('[data-testid="desktop-connection-state"]')?.textContent?.trim()
    ).toBe('Connected');
    expect(
      el.shadowRoot
        ?.querySelector('[data-testid="desktop-canvas-shell"]')
        ?.getAttribute('data-operating')
    ).toBe('false');

    // Disconnect clears pixels (opaque privacy mask) and offers Reconnect.
    await vi.waitFor(() => {
      const btn = el.shadowRoot?.querySelector('[data-testid="desktop-disconnect-btn"]');
      expect(btn).not.toBeNull();
      expect(btn?.hasAttribute('disabled')).toBe(false);
    });
    (el.shadowRoot?.querySelector('[data-testid="desktop-disconnect-btn"]') as HTMLElement).click();
    await vi.waitFor(() =>
      expect(
        el.shadowRoot
          ?.querySelector('[data-testid="desktop-connection-state"]')
          ?.textContent?.trim()
      ).toBe('Disconnected')
    );
    expect(el.shadowRoot?.querySelector('[data-testid="desktop-canvas-overlay"]')).not.toBeNull();
    expect(el.shadowRoot?.querySelector('[data-testid="desktop-reconnect-btn"]')).not.toBeNull();

    // Reconnect rejoins strictly as Observing (never auto-operating).
    (el.shadowRoot?.querySelector('[data-testid="desktop-reconnect-btn"]') as HTMLElement).click();
    await vi.waitFor(() => expect(sockets.length).toBe(2));
    await vi.waitFor(() => expect(el.getConnectionId()).toBe('conn-2'));
    expect(
      el.shadowRoot?.querySelector('[data-testid="desktop-tab-status"]')?.textContent?.trim()
    ).toBe('Observing');
  });

  it('offers Return to Desktops (not Reconnect) when grant is revoked (403)', async () => {
    installMockWS();
    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/api/v1/desktops/desk-revoked')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({ error: { code: 'forbidden', message: 'access revoked' } }),
            {
              status: 403,
              headers: { 'Content-Type': 'application/json' },
            }
          )
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });

    const el = document.createElement('scion-page-desktop-viewer') as ScionPageDesktopViewer;
    el.projectId = 'proj-1';
    el.desktopId = 'desk-revoked';
    el.pageData = {
      path: '/projects/proj-1/desktops/desk-revoked',
      title: 'Desktop',
      user: { id: VIEWER_UUID, email: 'bob@example.com', name: 'Bob' },
    };
    document.body.appendChild(el);

    await vi.waitFor(() =>
      expect(
        el.shadowRoot?.querySelector('[data-testid="desktop-return-to-desktops"]')
      ).not.toBeNull()
    );
    expect(el.shadowRoot?.querySelector('[data-testid="desktop-reconnect-btn"]')).toBeNull();
    expect(
      el.shadowRoot
        ?.querySelector('[data-testid="desktop-return-to-desktops"]')
        ?.getAttribute('href')
    ).toBe('/projects/proj-1/desktops');
  });

  it('supports expanded in-page full-screen fallback, exits locally on Escape without sending RFB Escape, and keeps privacy mask in full screen', async () => {
    const { sockets, sent } = installMockWS();
    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/api/v1/auth/admin-status')) {
        return Promise.resolve(
          new Response(JSON.stringify({ isAdmin: false }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (url.includes('/api/v1/desktops/desk-fs')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              id: 'desk-fs',
              project_id: 'proj-1',
              name: 'Fullscreen Desktop',
              status: 'paused',
              control_state: 'paused',
              session_generation: 1,
              control_generation: 1,
              control_paused: true,
              frame_ready: true,
              gray_screen_detected: false,
              watch_only: false,
              viewer_count: 1,
              stream_path: '/api/v1/desktops/desk-fs/stream',
              participants: [
                {
                  principal_id: OWNER_UUID,
                  principal_kind: 'human',
                  display_name: 'Alice Owner',
                  role: 'owner',
                },
              ],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });

    const el = document.createElement('scion-page-desktop-viewer') as ScionPageDesktopViewer;
    el.projectId = 'proj-1';
    el.desktopId = 'desk-fs';
    el.pageData = {
      path: '/projects/proj-1/desktops/desk-fs',
      title: 'Desktop',
      user: { id: OWNER_UUID, email: 'alice@example.com', name: 'Alice Owner' },
    };
    document.body.appendChild(el);
    await vi.waitFor(() => expect(sockets.length).toBe(1));
    await vi.waitFor(() => expect(el.getConnectionId()).toBe('conn-1'));

    // Enter full screen (HappyDOM has no native requestFullscreen -> expanded fallback).
    (el.shadowRoot?.querySelector('[data-testid="desktop-fullscreen-btn"]') as HTMLElement).click();
    await vi.waitFor(() =>
      expect(
        el.shadowRoot
          ?.querySelector('[data-testid="desktop-viewer-stage"]')
          ?.getAttribute('data-fullscreen')
      ).toBe('expanded')
    );

    // Privacy mask stays inside the full-screen stage container when disconnected.
    expect(
      el.shadowRoot?.querySelector(
        '[data-testid="desktop-viewer-stage"] [data-testid="desktop-canvas-overlay"]'
      )
    ).not.toBeNull();

    // Pressing Escape exits full screen locally without sending RFB KeyEvent (0xff1b).
    const sentBefore = sent.length;
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    await vi.waitFor(() =>
      expect(
        el.shadowRoot
          ?.querySelector('[data-testid="desktop-viewer-stage"]')
          ?.getAttribute('data-fullscreen')
      ).toBe('none')
    );
    expect(sent.length).toBe(sentBefore);
  });
});
