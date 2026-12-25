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
});
